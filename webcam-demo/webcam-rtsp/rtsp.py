#!/usr/bin/env python3
"""
Webcam RTSP adapter (edge node).

Turns local V4L2 webcams into RTSP streams served by a node-local MediaMTX,
and exposes a small HTTP control API that the Mapper calls.

For every webcam <name> two RTSP paths are published by ONE ffmpeg process
(the device is opened once):
    rtsp://127.0.0.1:8554/<name>        full rate (--fps), used by the detector
                                        and by the framework's saveVideo
    rtsp://127.0.0.1:8554/<name>-snap   1 fps, all-intra, used by the
                                        framework's saveFrame (it saves every
                                        frame it reads, so a 1 fps path gives
                                        one JPEG per second)

Streams are leased: a stream that is not renewed by PUT within --lease seconds
is stopped, which releases /dev/video* if the Mapper dies.

Live view: MediaMTX also serves every path as HLS (--hls-listen, default
127.0.0.1:8888, read-only), e.g. http://<node>:8888/<n>/index.m3u8. A browser
cannot play RTSP; webcam-web fetches this HLS through EdgeMesh and re-serves it.
Bind --hls-listen to the node address (0.0.0.0:8888) for that, see README.

HTTP API (all JSON, loopback only):
  PUT    /v1/streams/<name>  {"device","width","height","fps","input_format"?}
                             start (or renew) the stream; returns when the
                             RTSP paths are ready (200) or after
                             --ready-timeout (504)
  GET    /v1/streams/<name>  {"running": bool, "rtsp": url, "snap": url}
  DELETE /v1/streams/<name>  stop it
  GET    /v1/streams         {"streams": [{"name", "running", "rtsp", "snap"}]}
  GET    /healthz            200 when MediaMTX is alive
"""
import argparse
import json
import logging
import os
import re
import signal
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse

log = logging.getLogger("webcam-rtsp")

NAME_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$")
FMT_RE = re.compile(r"^[a-z0-9_]{1,16}$")

MEDIAMTX_CONF = """\
logLevel: warn
rtsp: yes
rtspAddress: 127.0.0.1:{rtsp_port}
protocols: [tcp]
rtmp: no
hls: yes
hlsAddress: {hls_listen}
hlsVariant: mpegts
hlsSegmentCount: {hls_segments}
hlsSegmentDuration: {hls_segment_duration}s
webrtc: no
srt: no
api: yes
apiAddress: 127.0.0.1:{api_port}
paths:
  all_others:
"""


class Stream:
    def __init__(self, name, params, proc, lease):
        self.name = name
        self.params = params
        self.proc = proc
        self.expires = time.monotonic() + lease
 
    def alive(self):
        return self.proc.poll() is None


class Manager:
    def __init__(self, a):
        self.a = a
        self.lock = threading.Lock()
        self.streams = {}
        self.mtx = None
        self.mtx_died = False

    # ---------- MediaMTX ----------
    def start_mediamtx(self):
        conf = "/tmp/mediamtx.yml"
        with open(conf, "w") as f:
            f.write(MEDIAMTX_CONF.format(rtsp_port=self.a.rtsp_port, api_port=self.a.api_port,
                                         hls_listen=self.a.hls_listen,
                                         hls_segments=self.a.hls_segments,
                                         hls_segment_duration=self.a.hls_segment_duration))
        self.mtx = subprocess.Popen([self.a.mediamtx, conf])
        log.info("mediamtx started (pid %d)", self.mtx.pid)

    def mtx_alive(self):
        return self.mtx is not None and self.mtx.poll() is None
 
    def url(self, path):
        return f"rtsp://127.0.0.1:{self.a.rtsp_port}/{path}"

    def path_ready(self, path):
        try:
            u = f"http://127.0.0.1:{self.a.api_port}/v3/paths/get/{path}"
            with urllib.request.urlopen(u, timeout=1) as r:
                return bool(json.load(r).get("ready"))
        except (urllib.error.URLError, OSError, ValueError):
            return False

    # ---------- ffmpeg ----------
    def ffmpeg_cmd(self, name, p):
        fps = p["fps"]
        cmd = ["ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "warning",
               "-f", "v4l2"]
        if p.get("input_format"):
            cmd += ["-input_format", p["input_format"]]
        cmd += ["-use_wallclock_as_timestamps", "1",
                "-video_size", f'{p["width"]}x{p["height"]}',
                "-framerate", str(fps),
                "-i", p["device"],
                "-filter_complex", "[0:v]split=2[a][b];[b]fps=1[s]",
                # full-rate path
                "-map", "[a]", "-c:v", "libx264", "-preset", "ultrafast",
                "-tune", "zerolatency", "-pix_fmt", "yuv420p",
                "-g", str(fps * 2), "-bf", "0",
                "-f", "rtsp", "-rtsp_transport", "tcp", self.url(name),
                # 1 fps all-intra path
                "-map", "[s]", "-c:v", "libx264", "-preset", "ultrafast",
                "-tune", "zerolatency", "-pix_fmt", "yuv420p",
                "-g", "1", "-bf", "0",
                "-f", "rtsp", "-rtsp_transport", "tcp", self.url(name + "-snap")]
        return cmd

    @staticmethod
    def kill(proc):
        if proc.poll() is not None:
            return
        proc.terminate()
        try:
            proc.wait(3)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()

    # ---------- operations ----------
    def ensure(self, name, params):
        """Start or renew a stream. Returns (http_status, body)."""
        with self.lock:
            s = self.streams.get(name)
            if s and s.alive() and s.params == params:
                s.expires = time.monotonic() + self.a.lease
                fresh = False
            else:
                if s:
                    self.kill(s.proc)
                    del self.streams[name]
                if not self.mtx_alive():
                    return 503, {"error": "mediamtx is not running"}
                for other in self.streams.values():
                    if other.params["device"] == params["device"] and other.alive():
                        return 409, {"error": f'device already used by stream {other.name}'}
                log.info("starting stream %s (%s %sx%s@%s)", name, params["device"],
                         params["width"], params["height"], params["fps"])
                proc = subprocess.Popen(self.ffmpeg_cmd(name, params))
                s = Stream(name, params, proc, self.a.lease)
                self.streams[name] = s
                fresh = True
        if fresh:
            deadline = time.monotonic() + self.a.ready_timeout
            while time.monotonic() < deadline:
                if not s.alive():
                    return 502, {"error": "ffmpeg exited (webcam busy or format unsupported?)"}
                if self.path_ready(name) and self.path_ready(name + "-snap"):
                    break
                time.sleep(0.3)
            else:
                return 504, {"error": "stream did not become ready in time"}
        return 200, self.describe(name)

    def stop(self, name):
        with self.lock:
            s = self.streams.pop(name, None)
        if s:
            log.info("stopping stream %s", name)
            self.kill(s.proc)
            return True
        return False

    def describe(self, name):
        with self.lock:
            s = self.streams.get(name)
            running = bool(s and s.alive())
        return {"name": name, "running": running,
                "rtsp": self.url(name), "snap": self.url(name + "-snap")}

    def list(self):
        with self.lock:
            names = list(self.streams)
        return [self.describe(n) for n in names]

    def reaper(self, stop_evt):
        while not stop_evt.wait(2):
            now = time.monotonic()
            with self.lock:
                dead = [n for n, s in self.streams.items()
                        if now > s.expires or not s.alive()]
            for n in dead:
                with self.lock:
                    s = self.streams.get(n)
                    still = s and (time.monotonic() > s.expires or not s.alive())
                if still:
                    log.info("stream %s expired or ffmpeg exited, cleaning up", n)
                    self.stop(n)

    def shutdown(self):
        for n in list(self.streams):
            self.stop(n)
        if self.mtx:
            self.kill(self.mtx)


def parse_params(body):
    try:
        device = str(body["device"])
        width = int(body.get("width", 640))
        height = int(body.get("height", 480))
        fps = int(body.get("fps", 5))
        fmt = body.get("input_format") or ""
    except (KeyError, TypeError, ValueError):
        return None, "need device (string), width, height, fps (integers)"
    if not device.startswith("/dev/") or ".." in device:
        return None, "device must be an absolute /dev path"
    if not (16 <= width <= 4096 and 16 <= height <= 4096 and 1 <= fps <= 60):
        return None, "width/height/fps out of range"
    if fmt and not FMT_RE.match(str(fmt)):
        return None, "bad input_format"
    return {"device": device, "width": width, "height": height, "fps": fps,
            "input_format": str(fmt)}, None


class Handler(BaseHTTPRequestHandler):
    mgr = None

    def _json(self, code, obj):
        body = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _name(self):
        parts = urlparse(self.path).path.strip("/").split("/")
        if len(parts) == 3 and parts[:2] == ["v1", "streams"] and NAME_RE.match(parts[2]):
            return parts[2]
        return None

    def do_GET(self):
        path = urlparse(self.path).path.rstrip("/")
        if path == "/healthz":
            self._json(200 if self.mgr.mtx_alive() else 503,
                       {"status": "ok" if self.mgr.mtx_alive() else "mediamtx down"})
        elif path == "/v1/streams":
            self._json(200, {"streams": self.mgr.list()})
        elif self._name():
            d = self.mgr.describe(self._name())
            self._json(200 if d["running"] else 404, d)
        else:
            self._json(404, {"error": "not found"})

    def do_PUT(self):
        name = self._name()
        if not name:
            self._json(404, {"error": "not found"})
            return
        try:
            n = int(self.headers.get("Content-Length", 0))
            body = json.loads(self.rfile.read(n) or b"{}")
        except (ValueError, OSError):
            self._json(400, {"error": "bad json"})
            return
        params, err = parse_params(body if isinstance(body, dict) else {})
        if err:
            self._json(400, {"error": err})
            return
        code, obj = self.mgr.ensure(name, params)
        self._json(code, obj)
 
    def do_DELETE(self):
        name = self._name()
        if not name:
            self._json(404, {"error": "not found"})
            return
        self._json(200 if self.mgr.stop(name) else 404, {"name": name, "running": False})

    def log_message(self, fmt, *args):
        pass


def main():
    p = argparse.ArgumentParser(description=__doc__,
                                formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--listen", default="127.0.0.1:8765")
    p.add_argument("--rtsp-port", type=int, default=8554)
    p.add_argument("--api-port", type=int, default=9997, help="MediaMTX API (loopback only)")
    p.add_argument("--hls-listen", default="127.0.0.1:8888",
                   help="MediaMTX HLS (live view) address; use 0.0.0.0:8888 so webcam-web can reach it "
                        "through EdgeMesh (read-only, unauthenticated: firewall it)")
    p.add_argument("--hls-segments", type=int, default=3, help="HLS segments kept in the playlist (min 3)")
    p.add_argument("--hls-segment-duration", type=int, default=2,
                   help="HLS segment length in seconds (the full-rate path has a keyframe every 2 s)")
    p.add_argument("--mediamtx", default="/mediamtx", help="MediaMTX binary")
    p.add_argument("--lease", type=float, default=30.0,
                   help="stop a stream not renewed for this many seconds")
    p.add_argument("--ready-timeout", type=float, default=10.0)
    a = p.parse_args()
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(name)s %(message)s")

    mgr = Manager(a)
    mgr.start_mediamtx()
    Handler.mgr = mgr
    host, port = a.listen.rsplit(":", 1)
    srv = ThreadingHTTPServer((host, int(port)), Handler)
    stop_evt = threading.Event()
    threading.Thread(target=mgr.reaper, args=(stop_evt,), daemon=True).start()

    def term(*_):
        stop_evt.set()
        threading.Thread(target=srv.shutdown, daemon=True).start()
    signal.signal(signal.SIGTERM, term)
    signal.signal(signal.SIGINT, term)

    def watch_mediamtx():
        # without MediaMTX nothing works: exit non-zero so the pod restarts and the error is visible
        mgr.mtx.wait()
        if not stop_evt.is_set():
            log.error("mediamtx exited with code %s, shutting down", mgr.mtx.returncode)
            mgr.mtx_died = True
            threading.Thread(target=srv.shutdown, daemon=True).start()
    threading.Thread(target=watch_mediamtx, daemon=True).start()

    log.info("listening on %s, RTSP on 127.0.0.1:%d", a.listen, a.rtsp_port)
    try:
        srv.serve_forever()
    finally:
        mgr.shutdown()
    sys.exit(1 if mgr.mtx_died else 0)


if __name__ == "__main__":
    main()
