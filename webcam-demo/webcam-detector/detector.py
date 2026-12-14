#!/usr/bin/env python3
"""
Webcam face detector (edge node).

Discovers the active webcam streams from the RTSP adapter, reads each one
over RTSP, counts faces with YuNet (a small CNN made for CPUs, via OpenCV's
FaceDetectorYN) and exposes the result to the Mapper over loopback HTTP.

To stop the count from flickering, the reported ("stable") count only changes
when the same raw count wins at least --confirm of the last --window
processed frames. Every change of the stable count is an event; its JPEG, with
boxes drawn, is written to <record-dir>/events/<event_id>.jpg. With --upload-url the
JPEG is then uploaded to the cloud (webcam-web) and deleted locally; failed uploads
are retried with backoff and re-queued after a restart, so <record-dir>/events
is only a spool.

HTTP API:
  GET /v1/webcams/<name>  {"running", "presence": present|absent, "faces": N,
                           "events": [last --recent events, oldest first]}
      event = {"event_id","ts","type": appear|change|disappear,
               "faces_before","faces","image"}   image is relative to --record-dir
  GET /healthz
"""
import argparse
import collections
import json
import logging
import os
import queue
import re
import signal
import threading
import time
import urllib.error
import urllib.request
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse

os.environ.setdefault("OPENCV_FFMPEG_CAPTURE_OPTIONS", "rtsp_transport;tcp")
import cv2  # noqa: E402

log = logging.getLogger("webcam-detector")
UPLOADER = None   # set in main() when --upload-url is given
NAME_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$")


class Hub:
    """Shared per-webcam state read by the HTTP handler."""

    def __init__(self, recent):
        self.lock = threading.Lock()
        self.cams = {}
        self.recent = recent

    def _cam(self, name):
        return self.cams.setdefault(name, {
            "running": False, "presence": "absent", "faces": 0,
            "events": collections.deque(maxlen=self.recent)})

    def update(self, name, **kw):
        event = kw.pop("event", None)
        with self.lock:
            c = self._cam(name)
            c.update(kw)
            if event:
                c["events"].append(event)

    def get(self, name):
        with self.lock:
            c = self.cams.get(name)
            if not c:
                return {"running": False, "presence": "absent", "faces": 0, "events": []}
            return {"running": c["running"], "presence": c["presence"],
                    "faces": c["faces"], "events": list(c["events"])}


class Worker(threading.Thread):
    def __init__(self, name, url, a, hub):
        super().__init__(daemon=True, name=f"cam-{name}")
        self.cam, self.url, self.a, self.hub = name, url, a, hub
        self.stop_evt = threading.Event()
        self.det = None
        self.size = None
        self.window = collections.deque(maxlen=a.window)
        self.stable = 0
        self.last_event = 0.0
        self.by_count = collections.OrderedDict()   # raw count -> (frame, boxes)

    def stop(self):
        self.stop_evt.set()

    # ---------- main loop ----------
    def run(self):
        a = self.a
        self.det = cv2.FaceDetectorYN.create(a.model, "", (a.proc_width, a.proc_width * 3 // 4),
                                             a.score, a.nms, a.top_k)
        self.hub.update(self.cam, running=True)
        log.info("%s: worker started (%s)", self.cam, self.url)
        while not self.stop_evt.is_set():
            cap = cv2.VideoCapture(self.url, cv2.CAP_FFMPEG,
                                   [cv2.CAP_PROP_OPEN_TIMEOUT_MSEC, 5000,
                                    cv2.CAP_PROP_READ_TIMEOUT_MSEC, 5000])
            if not cap.isOpened():
                cap.release()
                self.stop_evt.wait(2)
                continue
            last = 0.0
            while not self.stop_evt.is_set():
                if not cap.grab():
                    break
                now = time.monotonic()
                if now - last < 1.0 / a.fps:
                    continue
                ok, frame = cap.retrieve()
                if not ok:
                    break
                last = now
                try:
                    self.process(frame, now)
                except Exception:
                    log.exception("%s: processing failed", self.cam)
            cap.release()
            self.reset()
            self.stop_evt.wait(1)
        self.hub.update(self.cam, running=False, presence="absent", faces=0)
        log.info("%s: worker stopped", self.cam)

    def reset(self):
        """Stream lost: forget the history; no event is emitted for it."""
        self.window.clear()
        self.by_count.clear()
        self.stable = 0
        self.hub.update(self.cam, presence="absent", faces=0)

    # ---------- detection ----------
    def detect(self, frame):
        a = self.a
        h, w = frame.shape[:2]
        pw = min(a.proc_width, w)
        scale = w / pw
        ph = max(1, round(h / scale))
        small = cv2.resize(frame, (pw, ph), interpolation=cv2.INTER_AREA)
        if self.size != (pw, ph):
            self.det.setInputSize((pw, ph))
            self.size = (pw, ph)
        _, res = self.det.detect(small)
        boxes = []
        if res is not None:
            for r in res:
                bw, bh = float(r[2]), float(r[3])
                if bw < a.min_face or bh < a.min_face:
                    continue
                boxes.append((int(r[0] * scale), int(r[1] * scale),
                              int(bw * scale), int(bh * scale), float(r[14])))
        return boxes

    def process(self, frame, now):
        a = self.a
        boxes = self.detect(frame)
        n = len(boxes)
        self.window.append(n)
        self.by_count.pop(n, None)
        self.by_count[n] = (frame, boxes)
        while len(self.by_count) > 8:
            self.by_count.popitem(last=False)

        cnt, freq = collections.Counter(self.window).most_common(1)[0]
        if cnt == self.stable or freq < a.confirm:
            return
        if now - self.last_event < a.min_interval:
            return                                   # try again on a later frame
        self.last_event = now
        prev, self.stable = self.stable, cnt
        ev_frame, ev_boxes = self.by_count.get(cnt, (frame, boxes))
        ev = self.save_event(prev, cnt, ev_frame, ev_boxes)
        self.hub.update(self.cam, presence="present" if cnt else "absent",
                        faces=cnt, event=ev)
        log.info("%s: %d -> %d (%s) %s", self.cam, prev, cnt, ev["type"], ev["image"])

    def save_event(self, prev, cnt, frame, boxes):
        a = self.a
        ts = datetime.now(timezone.utc)
        ms = ts.microsecond // 1000
        event_id = f"{self.cam}-{ts.strftime('%Y%m%dT%H%M%S')}{ms:03d}Z"
        rel = f"events/{event_id}.jpg"
        path = os.path.join(a.record_dir, rel)
        img = frame.copy()
        for (x, y, w, h, score) in boxes:
            cv2.rectangle(img, (x, y), (x + w, y + h), (0, 255, 0), 2)
            cv2.putText(img, f"{score:.2f}", (x, max(12, y - 4)),
                        cv2.FONT_HERSHEY_SIMPLEX, 0.5, (0, 255, 0), 1, cv2.LINE_AA)
        try:
            os.makedirs(os.path.dirname(path), exist_ok=True)
            tmp = path[:-4] + ".part.jpg"
            cv2.imwrite(tmp, img, [cv2.IMWRITE_JPEG_QUALITY, 85])
            os.replace(tmp, path)
            if UPLOADER is not None:
                UPLOADER.submit(path)
        except OSError as e:
            log.error("%s: cannot write %s: %s", self.cam, path, e)
        typ = "appear" if prev == 0 else ("disappear" if cnt == 0 else "change")
        return {"event_id": event_id,
                "ts": ts.strftime("%Y-%m-%dT%H:%M:%S.") + f"{ms:03d}Z",
                "type": typ, "faces_before": prev, "faces": cnt, "image": rel}


# ---------- supervisor: follow the adapter's active streams ----------
def active_streams(a):
    try:
        with urllib.request.urlopen(a.adapter.rstrip("/") + "/v1/streams", timeout=3) as r:
            return {s["name"] for s in json.load(r).get("streams", [])
                    if s.get("running") and NAME_RE.match(s.get("name", ""))}
    except (urllib.error.URLError, OSError, ValueError, KeyError):
        return None


def supervisor(a, hub, stop_evt):
    workers = {}
    while not stop_evt.is_set():
        names = active_streams(a)
        if names is not None:
            for n in names:
                w = workers.get(n)
                if w is None or not w.is_alive():
                    w = Worker(n, f"{a.rtsp_base.rstrip('/')}/{n}", a, hub)
                    workers[n] = w
                    w.start()
            for n in list(workers):
                if n not in names:
                    workers.pop(n).stop()
        stop_evt.wait(2)
    for w in workers.values():
        w.stop()


def pruner(a, stop_evt):
    d = os.path.join(a.record_dir, "events")
    while not stop_evt.wait(60):
        if a.event_keep <= 0:
            continue
        cutoff = time.time() - a.event_keep
        try:
            for f in os.scandir(d):
                if f.is_file() and f.stat().st_mtime < cutoff:
                    os.remove(f.path)
        except OSError:
            pass


class Uploader(threading.Thread):
    """Uploads event JPEGs to webcam-web (PUT /ingest/images/<name>.jpg) and
    deletes the local file once the cloud has stored it. Retries forever with
    backoff (cloud unreachable, wrong token); a file the cloud rejects as
    invalid (400/413/415) is renamed to <name>.jpg.bad and skipped."""

    def __init__(self, a, stop_evt):
        super().__init__(daemon=True, name="uploader")
        self.a = a
        self.stop_evt = stop_evt
        self.q = queue.Queue()
        self.queued = set()
        self.lock = threading.Lock()

    def submit(self, path):
        with self.lock:
            if path in self.queued:
                return
            self.queued.add(path)
        self.q.put(path)

    def scan(self):
        """Queue JPEGs left over from earlier runs (oldest first)."""
        d = os.path.join(self.a.record_dir, "events")
        try:
            names = sorted(n for n in os.listdir(d)
                           if n.endswith(".jpg") and not n.endswith(".part.jpg"))
        except OSError:
            return
        for n in names:
            self.submit(os.path.join(d, n))
        if names:
            log.info("uploader: %d event JPEG(s) from earlier runs queued", len(names))

    def put(self, path):
        """Returns 'ok', 'gone', 'bad' or 'retry'."""
        try:
            with open(path, "rb") as f:
                data = f.read()
        except FileNotFoundError:
            return "gone"
        except OSError as e:
            log.warning("uploader: cannot read %s: %s", path, e)
            return "retry"
        url = f"{self.a.upload_url.rstrip('/')}/ingest/images/{os.path.basename(path)}"
        req = urllib.request.Request(url, data=data, method="PUT", headers={
            "Authorization": f"Bearer {self.a.upload_token}",
            "Content-Type": "image/jpeg"})
        try:
            with urllib.request.urlopen(req, timeout=self.a.upload_timeout):
                pass
        except urllib.error.HTTPError as e:
            if e.code in (400, 413, 415):
                log.error("uploader: %s rejected (HTTP %d), keeping it as .bad", path, e.code)
                try:
                    os.replace(path, path + ".bad")
                except OSError:
                    pass
                return "bad"
            log.warning("uploader: %s -> HTTP %d%s", os.path.basename(path), e.code,
                        " (check --upload-token)" if e.code in (401, 403) else "")
            return "retry"
        except (urllib.error.URLError, OSError) as e:
            log.warning("uploader: %s failed: %s", os.path.basename(path), e)
            return "retry"
        try:
            os.remove(path)
        except OSError:
            pass
        return "ok"

    def run(self):
        self.scan()
        backoff = 1.0
        while not self.stop_evt.is_set():
            try:
                path = self.q.get(timeout=1)
            except queue.Empty:
                continue
            while not self.stop_evt.is_set():
                res = self.put(path)
                if res != "retry":
                    if res == "ok":
                        backoff = 1.0
                        log.info("uploader: uploaded %s", os.path.basename(path))
                    break
                self.stop_evt.wait(backoff)
                backoff = min(backoff * 2, 60.0)
            with self.lock:
                self.queued.discard(path)


class Handler(BaseHTTPRequestHandler):
    hub = None

    def _json(self, code, obj):
        body = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        parts = urlparse(self.path).path.strip("/").split("/")
        if parts == ["healthz"]:
            self._json(200, {"status": "ok"})
        elif len(parts) == 3 and parts[:2] == ["v1", "webcams"] and NAME_RE.match(parts[2]):
            self._json(200, self.hub.get(parts[2]))
        else:
            self._json(404, {"error": "not found"})

    def log_message(self, fmt, *args):
        pass


def main():
    global UPLOADER
    p = argparse.ArgumentParser(description=__doc__,
                                formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--listen", default="127.0.0.1:8766")
    p.add_argument("--adapter", default="http://127.0.0.1:8765")
    p.add_argument("--rtsp-base", default="rtsp://127.0.0.1:8554")
    p.add_argument("--record-dir", default="/var/lib/kubeedge/face-detect")
    p.add_argument("--model", default="/app/yunet.onnx")
    p.add_argument("--fps", type=float, default=5.0, help="frames analysed per second per webcam")
    p.add_argument("--proc-width", type=int, default=320, help="frames are downscaled to this width")
    p.add_argument("--score", type=float, default=0.85, help="YuNet score threshold")
    p.add_argument("--nms", type=float, default=0.3)
    p.add_argument("--top-k", type=int, default=20)
    p.add_argument("--min-face", type=float, default=16.0,
                   help="ignore faces smaller than this (pixels, in the downscaled frame)")
    p.add_argument("--window", type=int, default=7, help="smoothing window (frames)")
    p.add_argument("--confirm", type=int, default=4, help="frames of the window that must agree")
    p.add_argument("--min-interval", type=float, default=1.0, help="minimum seconds between events")
    p.add_argument("--recent", type=int, default=5, help="events kept for the Mapper to pick up")
    p.add_argument("--event-keep", type=float, default=86400.0,
                   help="delete event JPEGs older than this many seconds (0 = keep)")
    p.add_argument("--threads", type=int, default=2, help="OpenCV threads")
    p.add_argument("--upload-url", default=os.environ.get("UPLOAD_URL", ""),
                   help="base URL of webcam-web's ingest port, e.g. http://<cloud-node>:30081; "
                        "event JPEGs are uploaded there and deleted locally (env UPLOAD_URL)")
    p.add_argument("--upload-token", default=os.environ.get("UPLOAD_TOKEN", ""),
                   help="bearer token for --upload-url (env UPLOAD_TOKEN)")
    p.add_argument("--upload-timeout", type=float, default=10.0, help="seconds per upload request")
    a = p.parse_args()
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(name)s %(message)s")
    cv2.setNumThreads(a.threads)

    hub = Hub(a.recent)
    Handler.hub = hub
    stop_evt = threading.Event()
    if a.upload_url:
        if not a.upload_token:
            p.error("--upload-url needs --upload-token (or the UPLOAD_TOKEN environment variable)")
        UPLOADER = Uploader(a, stop_evt)
        UPLOADER.start()
        log.info("event JPEGs are uploaded to %s and deleted locally afterwards", a.upload_url)
    else:
        log.info("no --upload-url: event JPEGs stay in %s/events", a.record_dir)
    threading.Thread(target=supervisor, args=(a, hub, stop_evt), daemon=True).start()
    threading.Thread(target=pruner, args=(a, stop_evt), daemon=True).start()

    host, port = a.listen.rsplit(":", 1)
    srv = ThreadingHTTPServer((host, int(port)), Handler)

    def term(*_):
        stop_evt.set()
        threading.Thread(target=srv.shutdown, daemon=True).start()
    signal.signal(signal.SIGTERM, term)
    signal.signal(signal.SIGINT, term)
    log.info("listening on %s, events in %s/events", a.listen, a.record_dir)
    srv.serve_forever()


if __name__ == "__main__":
    main()
