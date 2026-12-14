// Webcam web UI (cloud node).
//
// Two listeners:
//
//	--ui-port      (8080) the UI and its API. Optional basic auth (UI_USER / UI_PASSWORD).
//	--ingest-port  (8081) receives event screenshots from the edge detectors.
//	               Needs "Authorization: Bearer <UPLOAD_TOKEN>"; exposed as a NodePort.
//
// UI API:
//
//	GET /api/webcams                         webcams with desired/reported stream, presence, faces, recording
//	PUT /api/webcams/<ns>/<name>/stream      {"value":"on"|"off"}  patches the Device CR's stream desired value
//	GET /api/webcams/<ns>/<name>/events      one page of a webcam's events, newest first (from the alert service):
//	                                         ?limit=N (default 100, max 1000) &offset=M, answer {total, offset, limit, events}
//	GET /api/images/<event_id>.jpg           a stored screenshot
//	GET /api/webcams/<ns>/<n>/hls/<path>     live view: HLS of that webcam, proxied to the HLS server of
//	                                         the webcam's edge node (through EdgeMesh, see --hls-url)
//
// Ingest API:
//
//	PUT /ingest/images/<event_id>.jpg        JPEG body, stored under <data-dir>/images
package main

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

//go:embed static
var staticFiles embed.FS

var (
	deviceGVR = schema.GroupVersionResource{Group: "devices.kubeedge.io", Version: "v1beta1", Resource: "devices"}
	statusGVR = schema.GroupVersionResource{Group: "devices.kubeedge.io", Version: "v1beta1", Resource: "devicestatuses"}

	nameRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)
	idRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	fileRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}\.jpg$`)
	hlsRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./-]{0,200}$`)

	errNoStream = errors.New("device has no 'stream' property")
	errNotOurs  = errors.New("not a webcam managed here")
)

type options struct {
	uiPort, ingestPort int
	dataDir            string
	alertURL           string
	model              string
	namespace          string
	uploadToken        string
	uiUser, uiPassword string
	maxImage           int64
	imageKeep          time.Duration
	hlsURL             string // HLS server of a node, {node} = node name (lower case, "." -> "-"); "" = no live view
}

type server struct {
	o      options
	dyn    dynamic.Interface
	hc     *http.Client
	imgDir string

	hlsRT   http.RoundTripper // transport for the live-view proxy
	nodeMu  sync.Mutex
	nodeMap map[string]nodeEntry // "<ns>/<n>" -> node name (cached)
}

type nodeEntry struct {
	node string
	at   time.Time
}

type webcam struct {
	ID              string `json:"id"`
	Namespace       string `json:"namespace"`
	Name            string `json:"name"`
	Node            string `json:"node"`
	StreamDesired   string `json:"stream_desired"`
	StreamReported  string `json:"stream_reported"`
	ControlDesired  string `json:"control_desired"`
	ControlReported string `json:"control_reported"`
	Presence        string `json:"presence"`
	Faces           int    `json:"faces"`
	LiveView        bool   `json:"live_view"` // the server was started with --hls-url
}

// ---------- helpers ----------

func objKey(u *unstructured.Unstructured) string {
	ns := u.GetNamespace()
	if ns == "" {
		ns = "default"
	}
	return ns + "/" + u.GetName()
}

// twinValue finds the item matched on name or propertyName and returns item[field].value.
func twinValue(items []interface{}, name, field string) (string, bool) {
	for _, it := range items {
		m, ok := it.(map[string]interface{})
		if !ok {
			continue
		}
		n, _ := m["name"].(string)
		pn, _ := m["propertyName"].(string)
		if n != name && pn != name {
			continue
		}
		sub, _ := m[field].(map[string]interface{})
		v, ok := sub["value"].(string)
		return v, ok
	}
	return "", false
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func (s *server) resource(gvr schema.GroupVersionResource) dynamic.ResourceInterface {
	if s.o.namespace != "" {
		return s.dyn.Resource(gvr).Namespace(s.o.namespace)
	}
	return s.dyn.Resource(gvr)
}

// ---------- webcams ----------

func (s *server) listWebcams(ctx context.Context) ([]webcam, error) {
	devs, err := s.resource(deviceGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list devices: %w", err)
	}
	sts, err := s.resource(statusGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list devicestatuses: %w", err)
	}
	status := map[string]*unstructured.Unstructured{}
	for i := range sts.Items {
		status[objKey(&sts.Items[i])] = &sts.Items[i]
	}

	out := []webcam{}
	for i := range devs.Items {
		d := &devs.Items[i]
		model, _, _ := unstructured.NestedString(d.Object, "spec", "deviceModelRef", "name")
		if s.o.model != "" && model != s.o.model {
			continue
		}
		node, _, _ := unstructured.NestedString(d.Object, "spec", "nodeName")
		ns := d.GetNamespace()
		if ns == "" {
			ns = "default"
		}
		w := webcam{ID: objKey(d), Namespace: ns, Name: d.GetName(), Node: node, Presence: "absent", LiveView: s.o.hlsURL != ""}
		props, _, _ := unstructured.NestedSlice(d.Object, "spec", "properties")
		w.StreamDesired, _ = twinValue(props, "stream", "desired")
		w.ControlDesired, _ = twinValue(props, "control", "desired")
		if st := status[w.ID]; st != nil {
			twins, _, _ := unstructured.NestedSlice(st.Object, "status", "twins")
			w.StreamReported, _ = twinValue(twins, "stream", "reported")
			w.ControlReported, _ = twinValue(twins, "control", "reported")
			if v, ok := twinValue(twins, "presence", "reported"); ok && v != "" {
				w.Presence = v
			}
			fc, _ := twinValue(twins, "faces", "reported")
			w.Faces, _ = strconv.Atoi(fc)
		}
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// setStream writes spec.properties[stream].desired.value on the Device CR. The
// controller writes the "control" property of the same CR, so the patch carries
// the resourceVersion and is retried on conflict.
func (s *server) setStream(ctx context.Context, ns, name, value string) error {
	ri := s.dyn.Resource(deviceGVR).Namespace(ns)
	for i := 0; i < 3; i++ {
		obj, err := ri.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		model, _, _ := unstructured.NestedString(obj.Object, "spec", "deviceModelRef", "name")
		if s.o.model != "" && model != s.o.model {
			return errNotOurs
		}
		props, _, _ := unstructured.NestedSlice(obj.Object, "spec", "properties")
		hit := false
		for _, p := range props {
			m, ok := p.(map[string]interface{})
			if !ok {
				continue
			}
			n, _ := m["name"].(string)
			pn, _ := m["propertyName"].(string)
			if n == "stream" || pn == "stream" {
				des, _ := m["desired"].(map[string]interface{})
				if des == nil {
					des = map[string]interface{}{}
				}
				des["value"] = value
				m["desired"] = des
				hit = true
			}
		}
		if !hit {
			return errNoStream
		}
		body, _ := json.Marshal(map[string]interface{}{
			"metadata": map[string]interface{}{"resourceVersion": obj.GetResourceVersion()},
			"spec":     map[string]interface{}{"properties": props},
		})
		_, err = ri.Patch(ctx, name, types.MergePatchType, body, metav1.PatchOptions{})
		if err == nil {
			return nil
		}
		if apierrors.IsConflict(err) {
			continue
		}
		return err
	}
	return errors.New("too many write conflicts, try again")
}

// ---------- UI handlers ----------

func (s *server) handleList(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	list, err := s.listWebcams(ctx)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *server) handleStream(w http.ResponseWriter, r *http.Request) {
	ns, name := r.PathValue("ns"), r.PathValue("name")
	if !nameRe.MatchString(ns) || !nameRe.MatchString(name) {
		writeErr(w, http.StatusBadRequest, "bad namespace or name")
		return
	}
	// a JSON content type cannot be sent cross-site without a CORS preflight
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		writeErr(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	var body struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body); err != nil ||
		(body.Value != "on" && body.Value != "off") {
		writeErr(w, http.StatusBadRequest, `body must be {"value":"on"} or {"value":"off"}`)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	err := s.setStream(ctx, ns, name, body.Value)
	switch {
	case err == nil:
		slog.Info("stream desired changed", "webcam", ns+"/"+name, "value", body.Value)
		writeJSON(w, http.StatusOK, map[string]string{"id": ns + "/" + name, "stream_desired": body.Value})
	case apierrors.IsNotFound(err), errors.Is(err, errNotOurs):
		writeErr(w, http.StatusNotFound, "webcam not found")
	case errors.Is(err, errNoStream):
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
	default:
		slog.Error("stream patch failed", "webcam", ns+"/"+name, "err", err)
		writeErr(w, http.StatusBadGateway, err.Error())
	}
}

func (s *server) handleEvents(w http.ResponseWriter, r *http.Request) {
	ns, name := r.PathValue("ns"), r.PathValue("name")
	if !nameRe.MatchString(ns) || !nameRe.MatchString(name) {
		writeErr(w, http.StatusBadRequest, "bad namespace or name")
		return
	}
	id := ns + "/" + name
	limit := 100
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 {
		limit = v
	}
	if limit > 1000 {
		limit = 1000
	}
	offset := 0
	if v, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && v > 0 {
		offset = v
	}

	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.o.alertURL+"/events?limit=1000", nil)
	resp, err := s.hc.Do(req)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "alert service unreachable: "+err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		writeErr(w, http.StatusBadGateway, fmt.Sprintf("alert service returned HTTP %d", resp.StatusCode))
		return
	}
	var all []map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&all); err != nil {
		writeErr(w, http.StatusBadGateway, "bad response from alert service")
		return
	}

	matched := []map[string]interface{}{}
	for _, e := range all {
		if wc, _ := e["webcam"].(string); wc == id {
			matched = append(matched, e)
		}
	}
	sort.SliceStable(matched, func(i, j int) bool {
		a, _ := matched[i]["ts"].(string)
		b, _ := matched[j]["ts"].(string)
		return a > b // ISO timestamps sort as text; newest first
	})

	// one page; screenshots are only looked for on the events that are returned
	total := len(matched)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	out := matched[offset:end]
	for _, e := range out {
		eid, _ := e["event_id"].(string)
		ready := false
		if idRe.MatchString(eid) {
			if st, err := os.Stat(filepath.Join(s.imgDir, eid+".jpg")); err == nil && st.Mode().IsRegular() {
				ready = true
			}
			e["image_url"] = "/api/images/" + eid + ".jpg"
		}
		e["image_ready"] = ready
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"total": total, "offset": offset, "limit": limit, "events": out,
	})
}

func (s *server) handleImage(w http.ResponseWriter, r *http.Request) {
	file := r.PathValue("file")
	if !fileRe.MatchString(file) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeFile(w, r, filepath.Join(s.imgDir, file))
}

// nodeSlug is the node part of the per-node Service name (webcam-hls-<slug>):
// lower case, "." -> "-" (see webcam-rtsp/apply-nodes.sh).
func nodeSlug(node string) string {
	return strings.ReplaceAll(strings.ToLower(node), ".", "-")
}

// webcamNode returns spec.nodeName of one webcam's Device CR. The answer is
// cached for a minute: an HLS player asks for a playlist or segment every
// second or so.
func (s *server) webcamNode(ctx context.Context, ns, name string) (string, error) {
	key := ns + "/" + name
	s.nodeMu.Lock()
	if e, ok := s.nodeMap[key]; ok && time.Since(e.at) < time.Minute {
		s.nodeMu.Unlock()
		return e.node, nil
	}
	s.nodeMu.Unlock()

	obj, err := s.dyn.Resource(deviceGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	model, _, _ := unstructured.NestedString(obj.Object, "spec", "deviceModelRef", "name")
	if s.o.model != "" && model != s.o.model {
		return "", errNotOurs
	}
	node, _, _ := unstructured.NestedString(obj.Object, "spec", "nodeName")
	if node == "" {
		return "", errors.New("webcam has no spec.nodeName")
	}
	s.nodeMu.Lock()
	s.nodeMap[key] = nodeEntry{node: node, at: time.Now()}
	s.nodeMu.Unlock()
	return node, nil
}

// handleHLS is the live view: it proxies GET /api/webcams/<ns>/<n>/hls/<path>
// to <hls server of the webcam's node>/<n>/<path>. MediaMTX publishes the
// webcam under its Device name; the playlists use relative URLs, so the
// segments come back through this same route.
func (s *server) handleHLS(w http.ResponseWriter, r *http.Request) {
	ns, name, rest := r.PathValue("ns"), r.PathValue("name"), r.PathValue("rest")
	if !nameRe.MatchString(ns) || !nameRe.MatchString(name) {
		writeErr(w, http.StatusBadRequest, "bad namespace or name")
		return
	}
	if !hlsRe.MatchString(rest) || strings.Contains(rest, "..") {
		writeErr(w, http.StatusBadRequest, "bad path")
		return
	}
	if s.o.hlsURL == "" {
		writeErr(w, http.StatusNotFound, "live view is not enabled (--hls-url)")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	node, err := s.webcamNode(ctx, ns, name)
	cancel()
	switch {
	case err == nil:
	case apierrors.IsNotFound(err), errors.Is(err, errNotOurs):
		writeErr(w, http.StatusNotFound, "webcam not found")
		return
	default:
		slog.Error("live view: cannot find the webcam's node", "webcam", ns+"/"+name, "err", err)
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	target, err := url.Parse(strings.ReplaceAll(s.o.hlsURL, "{node}", nodeSlug(node)))
	if err != nil || target.Host == "" {
		writeErr(w, http.StatusInternalServerError, "bad --hls-url")
		return
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.URL.Path = "/" + name + "/" + rest
			pr.Out.URL.RawPath = ""
			pr.Out.Header.Del("Authorization") // the UI's basic auth is not for the edge
			pr.Out.Header.Del("Cookie")
		},
		Transport: s.hlsRT,
		ModifyResponse: func(resp *http.Response) error {
			if strings.HasSuffix(rest, ".m3u8") {
				resp.Header.Set("Cache-Control", "no-store")
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Warn("live view: edge unreachable", "webcam", ns+"/"+name, "node", node,
				"target", target.Host, "err", err)
			writeErr(w, http.StatusBadGateway, "live view unavailable: "+err.Error())
		},
	}
	proxy.ServeHTTP(w, r)
}

func (s *server) uiMux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /api/webcams", s.handleList)
	mux.HandleFunc("PUT /api/webcams/{ns}/{name}/stream", s.handleStream)
	mux.HandleFunc("GET /api/webcams/{ns}/{name}/events", s.handleEvents)
	mux.HandleFunc("GET /api/webcams/{ns}/{name}/hls/{rest...}", s.handleHLS)
	mux.HandleFunc("GET /api/images/{file}", s.handleImage)
	sub, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic(err)
	}
	static := http.FileServer(http.FS(sub))
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		static.ServeHTTP(w, r)
	})
	return s.withAuth(mux)
}

// withAuth requires HTTP basic auth when UI_USER and UI_PASSWORD are set.
func (s *server) withAuth(next http.Handler) http.Handler {
	if s.o.uiUser == "" || s.o.uiPassword == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		u, p, ok := r.BasicAuth()
		okU := subtle.ConstantTimeCompare([]byte(u), []byte(s.o.uiUser)) == 1
		okP := subtle.ConstantTimeCompare([]byte(p), []byte(s.o.uiPassword)) == 1
		if !ok || !okU || !okP {
			w.Header().Set("WWW-Authenticate", `Basic realm="webcams"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---------- ingest ----------

func (s *server) handleIngest(w http.ResponseWriter, r *http.Request) {
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, prefix) ||
		subtle.ConstantTimeCompare([]byte(h[len(prefix):]), []byte(s.o.uploadToken)) != 1 {
		writeErr(w, http.StatusUnauthorized, "bad or missing bearer token")
		return
	}
	file := r.PathValue("file")
	if !fileRe.MatchString(file) {
		writeErr(w, http.StatusBadRequest, "file name must be <event_id>.jpg")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.o.maxImage))
	if err != nil {
		writeErr(w, http.StatusRequestEntityTooLarge, "image too large or unreadable")
		return
	}
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 || data[2] != 0xFF {
		writeErr(w, http.StatusUnsupportedMediaType, "not a JPEG")
		return
	}
	tmp := filepath.Join(s.imgDir, "."+file+".tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		slog.Error("cannot write image", "file", file, "err", err)
		writeErr(w, http.StatusInternalServerError, "cannot store image")
		return
	}
	if err := os.Rename(tmp, filepath.Join(s.imgDir, file)); err != nil {
		_ = os.Remove(tmp)
		slog.Error("cannot store image", "file", file, "err", err)
		writeErr(w, http.StatusInternalServerError, "cannot store image")
		return
	}
	slog.Info("image stored", "file", file, "bytes", len(data))
	writeJSON(w, http.StatusCreated, map[string]string{"status": "ok"})
}

func (s *server) ingestMux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("PUT /ingest/images/{file}", s.handleIngest)
	return mux
}

// pruneImages deletes stored images (and stray temp files) older than keep.
func (s *server) pruneImages(ctx context.Context) {
	if s.o.imageKeep <= 0 {
		return
	}
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		cutoff := time.Now().Add(-s.o.imageKeep)
		entries, err := os.ReadDir(s.imgDir)
		if err == nil {
			for _, e := range entries {
				info, err := e.Info()
				if err != nil || !info.Mode().IsRegular() || info.ModTime().After(cutoff) {
					continue
				}
				_ = os.Remove(filepath.Join(s.imgDir, e.Name()))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func restConfig() (*rest.Config, error) {
	if cfg, err := rest.InClusterConfig(); err == nil {
		return cfg, nil
	}
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{}).ClientConfig()
}

func main() {
	var o options
	flag.IntVar(&o.uiPort, "ui-port", 8080, "UI and API port")
	flag.IntVar(&o.ingestPort, "ingest-port", 8081, "screenshot ingest port (token protected)")
	flag.StringVar(&o.dataDir, "data-dir", "/data", "screenshots are stored in <data-dir>/images")
	flag.StringVar(&o.alertURL, "alert-url", "http://webcam-alert:8080", "base URL of the alert service (event list)")
	flag.StringVar(&o.model, "model", "usb-webcam", "DeviceModel name of the webcams ('' = all devices)")
	flag.StringVar(&o.namespace, "namespace", "", "limit to one namespace (default all)")
	flag.StringVar(&o.uploadToken, "upload-token", os.Getenv("UPLOAD_TOKEN"), "bearer token for the ingest port (env UPLOAD_TOKEN)")
	flag.StringVar(&o.uiUser, "ui-user", os.Getenv("UI_USER"), "basic auth user for the UI (env UI_USER; empty = no auth)")
	flag.StringVar(&o.uiPassword, "ui-password", os.Getenv("UI_PASSWORD"), "basic auth password for the UI (env UI_PASSWORD)")
	flag.Int64Var(&o.maxImage, "max-image-bytes", 2<<20, "largest accepted screenshot")
	flag.StringVar(&o.hlsURL, "hls-url", "", "live view: base URL of the HLS server of a webcam's edge node, {node} is replaced by the node name "+
		"(lower case, \".\" -> \"-\"), e.g. http://webcam-hls-{node}.default.svc.cluster.local:8888 (reached through EdgeMesh); empty = no live view")
	flag.DurationVar(&o.imageKeep, "image-keep", 7*24*time.Hour, "delete screenshots older than this (0 = keep)")
	flag.Parse()
	o.alertURL = strings.TrimRight(o.alertURL, "/")

	if o.uploadToken == "" {
		slog.Error("an upload token is required (--upload-token or UPLOAD_TOKEN)")
		os.Exit(2)
	}
	imgDir := filepath.Join(o.dataDir, "images")
	if err := os.MkdirAll(imgDir, 0o755); err != nil {
		slog.Error("cannot create image dir", "err", err)
		os.Exit(1)
	}
	cfg, err := restConfig()
	if err != nil {
		slog.Error("cannot build kubernetes config", "err", err)
		os.Exit(1)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		slog.Error("cannot create dynamic client", "err", err)
		os.Exit(1)
	}

	s := &server{o: o, dyn: dyn, hc: &http.Client{}, imgDir: imgDir,
		nodeMap: map[string]nodeEntry{},
		hlsRT: &http.Transport{ // Proxy is nil on purpose: HTTP_PROXY must not apply to the edge
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			ResponseHeaderTimeout: 25 * time.Second, // the first playlist waits for MediaMTX to cut segments
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       60 * time.Second,
		}}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go s.pruneImages(ctx)

	ui := &http.Server{Addr: fmt.Sprintf(":%d", o.uiPort), Handler: s.uiMux(), ReadHeaderTimeout: 10 * time.Second}
	ing := &http.Server{Addr: fmt.Sprintf(":%d", o.ingestPort), Handler: s.ingestMux(),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second}
	errCh := make(chan error, 2)
	go func() { errCh <- ui.ListenAndServe() }()
	go func() { errCh <- ing.ListenAndServe() }()
	slog.Info("listening", "ui", o.uiPort, "ingest", o.ingestPort, "images", imgDir,
		"auth", o.uiUser != "", "alert", o.alertURL, "hls", o.hlsURL)

	select {
	case <-ctx.Done():
	case err := <-errCh:
		slog.Error("server stopped", "err", err)
	}
	sc, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = ui.Shutdown(sc)
	_ = ing.Shutdown(sc)
}
