# KubeEdge webcam demo (v1): V4L2 webcams, RTSP, face-count events

Manages USB webcams on edge nodes through KubeEdge **DMI**. A Go Mapper built on
**Mapper-Framework** handles the device side. Streaming, recording and face detection run in
small node-local helper services. Face-count events reach the cloud through the normal
**DMI twin path** (`reportToCloud`). Each event's screenshot is uploaded by the detector to the
cloud's **webcam-web** module, which also provides a web UI (stream on/off, event list,
screenshots). Recordings (`saveFrame` / `saveVideo`) are saved locally on the edge node by the
framework's **stream handler**. View stream on cloud node through **EdgeMesh**.

```
                    edge node                                  |            cloud
 ┌───────────────────────────────────────────────────────────┐ | ┌──────────────────────────┐
 │ /dev/video*                                               | | | webcam-web (Go)          │
 │   │                             EdgeMesh tunnel ──────────┼─┼──► UI: stream on/off,      │
 │   │ ffmpeg (x264 ultrafast)        hls: 8888         ┌────┼─┼──► event list, screenshots │
 │   ▼                                    |         NodePort | | │  patches Device CR,      │
 │ webcam-rtsp (py) ── rtsp://127.0.0.1:8554/         30081  | | │  reads events from alert │
 |   ▲                                    | <cam>       |    | | |                          |
 │   │ PUT/DELETE /v1/streams/<cam>       │ <cam>-snap  |    │ | │ webcam-controller (Go)   │
 │   │                                    ▼             |    │ | │  watch Device/Status,    │
 │ webcam-mapper (Go) ◄───────────┐     webcam-detector (py) │ | │  write desired.control   │
 │   ▲                            |       │ YuNet (CPU)      │ | |                          |
 |   | GET /v1/webcams/<cam>      |       | PUT (HTTP)       | | │ webcam-alert (Go)        │
 │   │                            └───────┘ event JPEG       │ | |  watch DeviceStatus,     │
 |   | twins:                                                | | │  record events           |
 │   │  faces, presence, control, stream, events             │ | |     ▲   └─► events.jsonl |
 │   | stream handler (RTSP):                                │ | |     |                    |
 |   |  saveFrame/saveVideo ─► local files                   | | |     | DeviceStatus CRs   |
 | EdgeCore                                                  | | | CloudCore                |
 │   └─────────────── DMI (gRPC over unix socket) ───────────┼─┼─┼─────┘ cloud-edge tunnel  |
 └───────────────────────────────────────────────────────────┘ | └──────────────────────────┘
```

## Components

| Dir | Language | Where | Role |
|---|---|---|---|
| `webcam-mapper/` | Go | edge DaemonSet | DMI Mapper, a standalone Go module built on Mapper-Framework (no scaffold or KubeEdge source tree needed). Starts/stops the RTSP stream, reads detector state, reports twins, and runs the framework's `saveFrame` / `saveVideo` while the webcam is granted recording. |
| `webcam-rtsp/` | Python + MediaMTX + ffmpeg | edge DaemonSet (privileged) | Publishes each webcam as RTSP: `<cam>` at full rate and `<cam>-snap` at 1 fps. Leased streams. Control API on `127.0.0.1:8765`. Also serves the streams as HLS (port 8888) for the live view. Deployed **per edge node** (`rtsp-node.yaml.tmpl`). |
| `webcam-detector/` | Python + OpenCV | edge DaemonSet | YuNet face detection with temporal smoothing. Writes event JPEGs, uploads them to `webcam-web` and deletes them locally. Loopback HTTP API on `127.0.0.1:8766`. |
| `webcam-controller/` | Go | cloud Deployment | Decides which webcam records (one per node, or one per cluster). |
| `webcam-alert/` | Go | cloud Deployment | Records the `events` twin from DeviceStatus CRs into `events.jsonl`; `GET /events`. |
| `webcam-web/` | Go (UI embedded) | cloud Deployment | Web UI: stream on/off and **live view** per webcam, event list per webcam, screenshot viewer. Stores the event screenshots uploaded by the detectors. Proxies the live view to the edge node. |
| `example-crds/` | YAML | | One `DeviceModel` (`usb-webcam`) and two example `Device`s (`edge1-cam-usb1`, `edge1-cam-usb2`). |

## Data flows

**Stream control.** The Device CR's `stream` property has desired value `"on"`. When the Mapper
starts the device it calls `PUT /v1/streams/<cam>` on the RTSP adapter, then repeats the PUT
every 5 s as a keep-alive (sent while the `stream` twin is read). If the Mapper dies, the adapter
stops ffmpeg after the 30 s lease and the webcam is released. If ffmpeg dies (for example the
webcam is unplugged), the next keep-alive restarts it. The adapter allows one stream per device
path and answers 409 if a second stream asks for the same `/dev/video*`.

**Detection and events.** The detector polls the adapter's `/v1/streams` every 2 s, starts one
worker per running stream, reads each over RTSP and counts faces. The reported ("stable") count
changes only when the same raw count wins at least `--confirm` of the last `--window` processed
frames and at least `--min-interval` seconds have passed since the previous event. Every change
is an event: a JPEG with boxes is written to `<record-dir>/events/<event_id>.jpg`, and the event
is kept in a small ring (last `--recent`, default 5). If the stream is lost the history is reset
without emitting an event. The Mapper polls `GET /v1/webcams/<cam>` and reports these twins:

- `faces`, `presence` (`present` / `absent`), read by the controller and the web UI.
- `events`: the last events in a compact text value (below). The alert service de-duplicates by
  `event_id`.

The `events` value avoids JSON and stays under 480 characters, because twin values are validated
on the edge (letters, digits and `-_.,:/` only, short). Format (`ms` = detection time in Unix
milliseconds, newest event last, oldest dropped if too long, just the node name if there are none):

```
<node>/<event_id>,<ms>,<type>,<faces_before>,<faces>/<event_id>,<ms>,...
```

for example

```
edge-node-1/edge1-cam-usb1-20261202T031500123Z,1764644100123,appear,0,2/edge1-cam-usb1-20261202T031507456Z,1764644107456,change,2,1
```

`type` is `appear` (0 → n), `disappear` (n → 0) or `change`. The alert service expands each event
to the record it writes to `events.jsonl`:

```json
{"event_id":"edge1-cam-usb1-20261202T031500123Z","ts":"2026-12-02T03:15:00.123Z",
 "type":"appear","faces_before":0,"faces":2,"image":"events/edge1-cam-usb1-20261202T031500123Z.jpg",
 "webcam":"default/edge1-cam-usb1","node":"edge-node-1","received_at":"..."}
```

**Screenshots.** The detector writes the JPEG to `<record-dir>/events/<event_id>.jpg` on the edge
node and queues it for upload:
`PUT <upload-url>/ingest/images/<event_id>.jpg` with `Authorization: Bearer <upload-token>`.
Once `webcam-web` has stored it, the detector deletes the local copy, so the edge directory is only
a spool.

- Failed uploads are retried with backoff (1 s up to 60 s).
- Files left over from before a restart are queued again at start-up.
- A file the cloud rejects as invalid (HTTP 400/413/415) is renamed to `<name>.jpg.bad` and
  skipped.
- If `--upload-url` is not set, JPEGs simply stay on the edge node.

The event text arrives through the twin and the screenshot through the upload, so an event can show
up a moment before its image. The UI then shows "Screenshot not uploaded yet, retrying…" and
retries (every 2 s, up to 15 times).

**Web UI.** `webcam-web` lists the Device and DeviceStatus CRs of the webcam model and shows stream
state, presence, face count and recording state per webcam.

- Flipping a switch patches `spec.properties[stream].desired.value` on the Device CR, using the
  same optimistic-concurrency patch as the controller (which owns `control`).
- A switch shows "applying" until the Mapper's reported `stream` matches. The Mapper restarts the
  device to apply it, so this takes a few seconds.
- Turning a stream off stops ffmpeg, so detection and recording for that webcam stop too.
- Events of the selected webcam come from the alert service (`GET /events?limit=1000`, filtered by
  webcam, newest first). The list is shown in pages of 20 with « ‹ › » buttons under the table; the
  screenshot viewer's ↑ / ↓ continue onto the neighbouring page. The page comes from
  `GET /api/webcams/<ns>/<n>/events?limit=20&offset=0`, which answers
  `{"total": N, "offset": 0, "limit": 20, "events": [...]}`. Stored screenshots are served from
  `/api/images/<event_id>.jpg`.
- The UI refreshes every 3 s (polling, no push).

**Live view.** A browser cannot play RTSP, so the MediaMTX inside `webcam-rtsp` also serves each
stream as HLS (MPEG-TS segments, 2 s each, 3 in the playlist, so expect roughly 5–10 s of delay).
Only `webcam-web` talks to it:

1. The **▶ View** button of a webcam (enabled while the stream is `on`) opens a player that loads
   `/api/webcams/<ns>/<cam>/hls/index.m3u8` from `webcam-web`. The player is hls.js, or the
   browser's native HLS in Safari.
2. `webcam-web` looks up the webcam's `spec.nodeName` and proxies the request to
   `http://webcam-hls-<node>.default.svc.cluster.local:8888/<cam>/…` (`--hls-url`). Only plain file
   names are accepted, and the UI's basic-auth credentials are not forwarded to the edge.
3. That name is a per-node Service, carried to the edge node by **EdgeMesh**, where MediaMTX
   answers. The playlists use relative URLs, so segments come back through the same route.

The first request makes MediaMTX start its HLS muxer, so the first picture takes a few seconds. The
muxer stops again when nobody watches. Turning the stream off ends the live view as well.

**Recording.** The controller grants recording by writing `desired.control = recording` on one
webcam per node (`--scope=node`, the default) or one in the cluster. Policy:

- No owner and some webcam is `present`: grant it (most faces first, then the one present longest).
- The owner has been `absent` for longer than `--idle`: revoke it (not before `--min-hold`).
- The owner is `absent` and another webcam is present: hand over.
- With `--preempt`, a webcam with strictly more faces than the owner takes over.
- A grant the Mapper does not confirm within `--grant-timeout` is given up.
- If the Mapper reports `control = idle` after having confirmed recording (stream lost), the owner
  is treated as released.
- After a controller restart, an existing recording owner is adopted and extra owners are set to
  idle.

The Mapper restarts the device on every desired change, applies the value and reports
`control = recording` once the stream is up. While recording, the framework's stream handler is run
in a loop:

- `saveFrame` writes a JPEG per second from the `<cam>-snap` path.
- `saveVideo` writes 300-frame MP4 segments from `<cam>`.
- Both write under `/var/lib/kubeedge/face-detect/{frames,videos}/<cam>` and are pruned after
  `keepSeconds`.
- Revoking stops `saveFrame` within a frame and `saveVideo` at the end of the current segment.

## Build

All images are built from the module directory itself; the Dockerfiles are named `<name>.dockerfile`,
so pass `-f`. Run from this directory:

```bash
docker build -f webcam-mapper/mapper.dockerfile         -t <registry>/webcam-mapper:v1     webcam-mapper
docker build -f webcam-rtsp/rtsp.dockerfile             -t <registry>/webcam-rtsp:v1       webcam-rtsp
docker build -f webcam-detector/detector.dockerfile     -t <registry>/webcam-detector:v1   webcam-detector
docker build -f webcam-controller/controller.dockerfile -t <registry>/webcam-controller:v1 webcam-controller
docker build -f webcam-alert/alert.dockerfile           -t <registry>/webcam-alert:v1      webcam-alert
docker build -f webcam-web/web.dockerfile               -t <registry>/webcam-web:v1        webcam-web
```

Then push the images and replace the `<registry>` image references in the YAML files with your
registry name.

**Mapper.** `webcam-mapper/` is a self-contained Go module (`webcam-demo/webcam-mapper`) that
requires the released `github.com/kubeedge/api` and `github.com/kubeedge/mapper-framework` modules
(`v1.23.0` in `go.mod`), so it builds without the KubeEdge source tree. Check that the tags exist
and match your KubeEdge release:

```bash
go list -m -versions github.com/kubeedge/api github.com/kubeedge/mapper-framework
```

If `go mod tidy` cannot resolve them, `go.mod` has a commented `replace` block for building against
a checkout of the same KubeEdge release instead. The Mapper code uses the framework packages
`grpcclient`, `grpcserver`, `httpserver`, `config`, `common` and `util/parse` as in the v1.23.x
scaffold; a different version may need small changes.

The Mapper's built-in stream handler links FFmpeg 4.x through goav (cgo), so its image is
glibc-based: the build stage compiles FFmpeg 4.1.6 (`--build-arg FFMPEG_VERSION=...`) and the
runtime stage (`debian:bookworm-slim`) copies the binary's shared libraries from the builder.
This build takes a while.

**Others.** The Go images (Mapper included) run `go mod tidy` during the build (needs network), so
no `go.sum` is shipped; commit the generated one. Use `--build-arg GOPROXY=...` and
`--build-arg GO_VERSION=...` (default 1.25) to adapt. The detector build downloads the YuNet model
into the image; set `--build-arg YUNET_URL=...` for a mirror. The web build downloads `hls.js`
(`--build-arg HLSJS_URL=...`, default hls.js 1.5.8 from jsDelivr) into `webcam-web/static/` unless
`static/hls.min.js` is already there, so for an offline build put the file there first. The RTSP
image is `bluenviron/mediamtx:1.9.3-ffmpeg` plus Python.

## Deploy

KubeEdge needs DMI enabled in EdgeCore. The demo itself needs neither MetaServer nor CloudCore
`dynamicController`. The **live view** needs **EdgeMesh**, which in turn needs MetaServer on the
edge nodes: see "Live view with EdgeMesh" below. Without EdgeMesh everything else works; the View
button just has nothing to connect to (remove `--hls-url` from `web.yaml` to hide it).

Before applying, edit:

- `webcam-web/web.yaml`: the Secret values (`upload-token`, `ui-user`, `ui-password`).
- `webcam-detector/detector.yaml`: `--upload-url` must point at the cloud node's IP and the ingest
  NodePort (`http://<cloud-node-ip>:30081`).
- `example-crds/webcam-instance.yaml`: `nodeName` and each `devicePath` (a stable
  `/dev/v4l/by-path/...` path is recommended).
- The image names in all YAML files (also in `webcam-rtsp/rtsp-node.yaml.tmpl`).

```bash
kubectl apply -f webcam-web/web.yaml                  # also creates the Secret the detector reads
kubectl apply -f example-crds/webcam-model.yaml
./webcam-rtsp/apply-nodes.sh                          # one webcam-rtsp DaemonSet + webcam-hls-<node> Service per edge node
kubectl apply -f webcam-detector/detector.yaml
kubectl apply -f webcam-mapper/mapper.yaml
kubectl apply -f example-crds/webcam-instance.yaml
kubectl apply -f webcam-controller/controller.yaml
kubectl apply -f webcam-alert/alert.yaml
```

The cloud-side Deployments (`webcam-controller`, `webcam-alert`, `webcam-web`) are pinned by node
affinity to nodes without the `node-role.kubernetes.io/edge` label. The edge DaemonSets run only on
nodes labelled `node-role.kubernetes.io/edge`.

Check it:

```bash
# on an edge node
curl -s localhost:8765/v1/streams                      # RTSP adapter: running streams
curl -s localhost:8766/v1/webcams/edge1-cam-usb1       # detector: faces, presence, events
ffprobe rtsp://127.0.0.1:8554/edge1-cam-usb1           # the stream itself
# in the cloud
kubectl get devicestatuses.devices.kubeedge.io -o yaml # twins incl. events
kubectl port-forward svc/webcam-alert 8080 & sleep 1 && curl -s 'localhost:8080/events?limit=5'
# web UI: http://<cloud-node-ip>:30080 (basic auth from the Secret), or
kubectl port-forward svc/webcam-web 8088:8080          # then open http://localhost:8088
```

```
# kubectl get pod -A
NAMESPACE            NAME                                     READY   STATUS    RESTARTS   AGE
default              webcam-alert-55c6ddc7d7-hgpgc            1/1     Running   0          49m
default              webcam-controller-555d96c7db-hqf6d       1/1     Running   0          49m
default              webcam-detector-lh2sq                    1/1     Running   0          49m
default              webcam-mapper-kqq6p                      1/1     Running   0          49m
default              webcam-rtsp-anode-ultraman-bxxv7         1/1     Running   0          49m
default              webcam-web-996f64cd7-2zhpv               1/1     Running   0          49m
kube-system          coredns-668d6bf9bc-m4s22                 1/1     Running   0          31h
kube-system          coredns-668d6bf9bc-rhlnw                 1/1     Running   0          31h
kube-system          etcd-master                              1/1     Running   4          31h
kube-system          kube-apiserver-master                    1/1     Running   0          31h
kube-system          kube-controller-manager-master           1/1     Running   0          31h
kube-system          kube-proxy-b7lsf                         1/1     Running   0          31h
kube-system          kube-proxy-tfmpg                         1/1     Running   0          31h
kube-system          kube-scheduler-master                    1/1     Running   0          31h
kubeedge             cloud-iptables-manager-vrr2x             1/1     Running   0          31h
kubeedge             cloudcore-5558d5f7d7-gwpsj               1/1     Running   0          31h
kubeedge             edge-eclipse-mosquitto-9q5v7             1/1     Running   0          31h
kubeedge             edgemesh-agent-4wj6b                     1/1     Running   0          49m
kubeedge             edgemesh-agent-dsh5z                     1/1     Running   0          49m
```

```
# kubectl get service -A
NAMESPACE     NAME                        TYPE        CLUSTER-IP       EXTERNAL-IP   PORT(S)                                             AGE
default       kubernetes                  ClusterIP   10.96.0.1        <none>        443/TCP                                             31h
default       webcam-alert                ClusterIP   10.99.192.21     <none>        8080/TCP                                            50m
default       webcam-hls-anode-ultraman   ClusterIP   10.105.235.217   <none>        8888/TCP                                            50m
default       webcam-web                  NodePort    10.103.243.166   <none>        8080:30080/TCP                                      50m
default       webcam-web-ingest           NodePort    10.106.175.249   <none>        8081:30081/TCP                                      50m
kube-system   kube-dns                    ClusterIP   10.96.0.10       <none>        53/UDP,53/TCP,9153/TCP                              31h
kubeedge      cloudcore                   ClusterIP   10.108.30.111    <none>        10000/TCP,10001/UDP,10002/TCP,10003/TCP,10004/TCP   31h
```

## Live view with EdgeMesh

Do this once per cluster, before relying on the View button. The steps below follow the EdgeMesh
install guide (<https://edgemesh.netlify.app>); check it for the exact settings of your KubeEdge
and EdgeMesh versions.

1. **Edge nodes: enable MetaServer and the EdgeMesh DNS.** In `/etc/kubeedge/config/edgecore.yaml`:

   ```yaml
   modules:
     metaManager:
       metaServer:
         enable: true
     edged:
       tailoredKubeletConfig:
         clusterDNS:
         - 169.254.96.16
   ```

   then `systemctl restart edgecore`. Newer KubeEdge releases may also want
   `featureGates: requireAuthorization: true`; see the EdgeMesh guide.
2. **Install EdgeMesh** (Helm). `<relay-node-name>` is the Kubernetes node that acts as the relay
   (`kubectl get nodes`), usually the cloud master, and `<relay-ip>` is an address every node can
   reach. Use a values file: `advertiseAddress` must be a *list*, and a `--set` with `[0]` and `{}`
   breaks easily (zsh "no matches found", or Helm "range can't iterate over ...").
 
```bash
PSK=$(openssl rand -base64 32)
cat > edgemesh-values.yaml <<EOF
agent:
  psk: "$PSK"
  relayNodes:
  - nodeName: <relay-node-name>
    advertiseAddress:
    - <relay-ip>
EOF
helm install edgemesh --namespace kubeedge -f edgemesh-values.yaml \
  https://raw.githubusercontent.com/kubeedge/edgemesh/main/build/helm/edgemesh.tgz
kubectl -n kubeedge get pods -o wide | grep edgemesh   # an agent on every edge node AND on the cloud node running webcam-web
```

   `edgemesh-values.yaml` holds the PSK: keep it private and reuse it for upgrades, since all
   agents must share one PSK. Add `--create-namespace` if the `kubeedge` namespace does not exist,
   and run `helm` as the user that has the kubeconfig (not `sudo`, unless root has one).
3. **Deploy the per-node Services** with `./webcam-rtsp/apply-nodes.sh` (already in the Deploy
   list).
   Remove them again with `./webcam-rtsp/apply-nodes.sh delete [node ...]` (name a node explicitly
   if it has left the cluster). Delete an old `webcam-rtsp` DaemonSet first if you had one. Each
   node gets a DaemonSet `webcam-rtsp-<node>` and a ClusterIP Service `webcam-hls-<node>` whose
   port is *named* `http-hls` (EdgeMesh reads the protocol from the port name). Node names are
   lower-cased with `.` replaced by `-`.
   Do not put the label `service.edgemesh.kubeedge.io/service-proxy-name` on these Services: it
   tells EdgeMesh to ignore them.
4. **Test:**

   ```bash
   # edge node: HLS itself (stream must be on)
   curl -s http://127.0.0.1:8888/edge1-cam-usb1/index.m3u8
   # cloud: through EdgeMesh, from a pod on the cloud node
   kubectl run hls-test --rm -it --restart=Never --image=curlimages/curl \
     --overrides='{"spec":{"nodeName":"<cloud-node>"}}' -- \
     -s -m 20 http://webcam-hls-<node>.default.svc.cluster.local:8888/edge1-cam-usb1/index.m3u8
   ```

   If the second command hangs while the first works, the problem is EdgeMesh (agents, relay, PSK,
   `ClusterIP` interception), not this demo. Then open the web UI and press **▶ View**.

## Configuration

**Device CR** (`example-crds/webcam-instance.yaml`). Every property carries
`visitors[].configData.kind` (`faces`, `presence`, `events`, `stream`, `control`, `snap`, `video`);
the Mapper uses it to tell the properties apart.

- `protocol.configData`: `devicePath`, `width`, `height`, `fps`, optional `inputFormat` (e.g.
  `mjpeg`), and `adapterUrl`, `detectorUrl`, `rtspBase` if you move the helpers off the defaults
  (`http://127.0.0.1:8765`, `http://127.0.0.1:8766`, `rtsp://127.0.0.1:8554`).
- Desired values: `stream` (`on` | `off`) and `control` (`idle` | `recording`). `control` is
  written by the controller; `stream` can be changed by hand or through the UI.
- Stream properties (`saveFrame`, `saveVideo`, DeviceModel type `STREAM`, `reportToCloud: false`)
  take the framework's fields (`format`, `outputDir`, `frameCount`, `frameInterval` in
  **nanoseconds**, `videoNum`) plus `keepSeconds` for pruning old files.
- The Mapper polls all reportable properties together every shortest `collectCycle` (minimum 1 s)
  and sends them in **one** `ReportDeviceStatus` request per webcam, only when a value changed,
  plus a 30 s heartbeat. Device state (`OK` / `Disconnected`, from the adapter's `/healthz`) is
  reported separately.

**Mapper** (`mapper.yaml` ConfigMap): `grpc_server.socket_path`, and under `common` the mapper
`name`, `version`, `api_version`, `protocol` (`v4l2`), `address`, and `edgecore_sock`
(`/etc/kubeedge/dmi.sock`). `/etc/kubeedge` is mounted from the host for the DMI sockets, and
`/var/lib/kubeedge/face-detect` for the recordings. The pod uses `hostNetwork` and `NODE_NAME`
(downward API) for the node name in `events`.

**RTSP adapter** (`rtsp.py` flags): `--listen` (`127.0.0.1:8765`), `--rtsp-port` (8554),
`--api-port` (MediaMTX API, 9997), `--lease` (30 s), `--ready-timeout` (10 s), `--hls-listen`
(`127.0.0.1:8888`, set to `0.0.0.0:8888` in `rtsp-node.yaml.tmpl` so that EdgeMesh can reach it),
`--hls-segments` (3), `--hls-segment-duration` (2 s). API: `PUT` / `GET` /
`DELETE /v1/streams/<name>`, `GET /v1/streams`, `GET /healthz`.

**Detector** (`detector.yaml` args): `--fps`, `--proc-width` (frames are downscaled; 320 is cheap),
`--score` (raise for fewer false positives), `--window` / `--confirm` (smoothing), `--min-face`,
`--min-interval`, `--recent`, `--event-keep` (seconds before leftover event files are deleted,
default 24 h), `--threads`, `--record-dir`, `--adapter`, `--rtsp-base`, `--listen`.

**Detector upload**: `--upload-url` (or env `UPLOAD_URL`), `--upload-token` (or env `UPLOAD_TOKEN`,
read from the `webcam-web` Secret), `--upload-timeout`.

**Web** (`web.yaml`): the Secret holds `upload-token` (shared with the detectors) and optional
`ui-user` / `ui-password` (basic auth; remove both keys for no auth). Flags: `--alert-url` (default
`http://webcam-alert:8080`), `--model` (webcams are the Devices of this DeviceModel),
`--namespace`, `--hls-url` (live view; `{node}` is replaced by the lower-cased node name,
`web.yaml` sets `http://webcam-hls-{node}.default.svc.cluster.local:8888`; empty hides the View
button), `--image-keep` (default 7 days, set to 168h in the YAML), `--max-image-bytes` (2 MiB),
`--ui-port` (8080) / `--ingest-port` (8081), `--data-dir`. Images are stored in
`/var/lib/kubeedge/webcam-images/images` on the node running `webcam-web` (hostPath), so it runs
as a single replica. Two NodePort Services expose it: the UI on **30080** and the screenshot
ingest on **30081**. The ingest port is the one the edge needs to reach, and it requires the
bearer token. Use HTTPS in front of both outside a lab network: the token and the basic-auth
password are sent in clear text otherwise.

**Alert** (`alert.yaml`): flags `--data-dir` (`events.jsonl` on the hostPath
`/var/lib/kubeedge/face-alerts`), `--property` (`events`), `--mem-limit` (events kept in memory,
default 10000, reloaded from the file at start-up), `--port`. The Service is ClusterIP; reach it
in-cluster or by port-forward. `GET /events?limit=N` (default 50, max 1000).

**Controller**: `--model`, `--namespace`, `--scope node|cluster`, `--idle`, `--min-hold`,
`--grant-timeout`, `--preempt`. It runs as a single replica without leader election.

**RBAC.** `webcam-controller`: get/list/watch/patch/update `devices`, get/list/watch
`devicestatuses`. `webcam-alert`: get/list/watch `devicestatuses`. `webcam-web`: get/list/patch
`devices`, get/list `devicestatuses`.

## Notes and limitations

- **Framework behaviour.**
  - The stream handler is bounded: it saves N frames / M segments and returns, so `runStream`
    re-runs it in a loop while recording.
  - Desired values are applied only when a device (re)starts, so every `control` or `stream` change
    restarts the device. If your KubeEdge delivers desired changes differently, recording will not
    start or stop.
  - The handler's FFmpeg code is adapted from the scaffold: the global options dictionary is
    replaced by a per-call one, and `ctx` cancellation is honoured between frames and segments.
- **`UpdateDevTwins`** in the original scaffold locked a mutex twice (deadlock); `device.go` fixes
  this.
- **Twin traffic.** The framework's own reporter sends one request per property per cycle;
  EdgeCore throttles that per device (`too many request`), so `device/batchreport.go` replaces it
  with one batched, change-driven request per webcam (at most one per second). If you still see the
  error, raise `collectCycle`.
- **Events.**
  - Only the latest `events` value survives a cloud disconnect, so a long outage can lose events.
    The detector keeps the last 5 and the twin value at most 480 characters.
  - The alert store is de-duplicated by `event_id` and appends to `events.jsonl`.
  - The web UI fetches the latest 1000 events across all webcams from the alert service and filters
    by webcam, so a busy webcam can push another one's older events out of its list.
- **Screenshots** need the edge node to reach the cloud node's port 30081 (use the cloud node's IP
  in `--upload-url`). While it is unreachable, JPEGs pile up in `<record-dir>/events` and are
  deleted after `--event-keep` (24 h). `saveFrame` / `saveVideo` files are never uploaded; they
  stay on the edge node.
- **DeviceModel type `STREAM`** must be accepted by your DeviceModel CRD (v1.17+).
- **`PProtocol.ConfigData` shape** differs between framework versions; `ParseProtocolConfig`
  accepts both. If the Mapper logs a protocol decode error, start there.
- **FFmpeg / goav.** The built-in handler needs FFmpeg 4.x headers (the Dockerfile builds 4.1.6).
  If a shared library is missing at run time, `ldd /kubeedge/main` in the Mapper image shows which.
- **MediaMTX** is pinned to 1.9.3 and `rtsp.py` writes that version's config keys (it uses
  `protocols`; later releases renamed it `rtspTransports`). MediaMTX rejects unknown keys, so if
  you change the version, adjust `MEDIAMTX_CONF`. The adapter exits non-zero if MediaMTX dies, so a
  bad config shows up as a restarting pod.
- **CPU.** The detector uses the stock `opencv-python-headless` wheel, which also runs on CPUs
  without AVX2. One webcam costs roughly one x264 ultrafast encode (two outputs from one ffmpeg
  process) plus a 320-px YuNet pass at 5 fps. Measure, then tune `--fps` / `--proc-width`.
- **Live view.**
  - The EdgeMesh path: per-node ClusterIP Services over hostNetwork pods. MediaMTX 1.9.3 HLS keys:
    `hlsVariant`, `hlsSegmentCount`, `hlsSegmentDuration`. MediaMTX rejects unknown keys and the
    adapter then exits, so a wrong key shows up as a restarting `webcam-rtsp` pod.
  - HLS adds a delay of several seconds. WebRTC would be faster but needs UDP between browser and
    edge, which this path does not carry.
  - The HLS port is read-only but **unauthenticated** and serves every stream of the node
    (including `<cam>-snap`). Allow port 8888 only from the cluster / EdgeMesh network. The UI's
    basic auth protects the route in `webcam-web`, not the port on the node.
  - One DaemonSet and Service per edge node (rendered by `apply-nodes.sh`) is needed because
    EdgeMesh load-balances over all pods behind a Service. Add a node: run `apply-nodes.sh <node>`.
  - `hls.js` is downloaded at image build time; Safari does not need it.
- **Security.** The adapter and detector APIs are unauthenticated and bound to loopback, but the
  pods use `hostNetwork`, so any process on the node can call them. The RTSP adapter pod is
  privileged with `/dev` mounted. Fine for a demo.
- **Mapper HTTP port** is left at the scaffold default; with `hostNetwork` set `common.http_port`
  in the ConfigMap if it clashes.
