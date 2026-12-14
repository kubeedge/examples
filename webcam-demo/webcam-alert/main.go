// Webcam alert receiver (cloud node).
//
// The edge Mapper reports an "events" twin (the latest face-count events, in a
// compact text format, see parseEvents) for every webcam through the normal
// DMI twin path.
// CloudCore turns it into DeviceStatus CRs; this service lists/watches them,
// records every new event (de-duplicated by event_id) as a JSON line in
// <data-dir>/events.jsonl and keeps the most recent ones in memory (reloaded
// from the file at start-up).
//
// Event fields:
//
//	event_id      unique id, also the JPEG file name on the edge node
//	ts            detection time (UTC, millisecond precision)
//	webcam        Device CR key (<namespace>/<name>)
//	node          edge node holding the JPEG
//	type          appear | change | disappear
//	faces_before  previous face count
//	faces         new face count
//	image         JPEG path relative to the detector's record dir;
//	              the file is at <record-dir>/<image> on the edge node
//	received_at   added here
//
// Endpoints:
//
//	GET /events?limit=N   most recent N events (default 50, max 1000)
//	GET /healthz          liveness
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

var statusGVR = schema.GroupVersionResource{Group: "devices.kubeedge.io", Version: "v1beta1", Resource: "devicestatuses"}

type entry map[string]interface{}

type store struct {
	mu    sync.Mutex
	path  string
	limit int
	mem   []entry
	seen  map[string]struct{}
}

func newStore(dir string, limit int) (*store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &store{path: filepath.Join(dir, "events.jsonl"), limit: limit, seen: map[string]struct{}{}}
	s.load()
	return s, nil
}

func (s *store) load() {
	f, err := os.Open(s.path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var e entry
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		s.remember(e)
	}
	slog.Info("loaded previous events", "count", len(s.mem), "file", s.path)
}

// remember adds e to the in-memory window (caller holds the lock or is single-threaded).
func (s *store) remember(e entry) {
	s.mem = append(s.mem, e)
	if id, ok := e["event_id"].(string); ok {
		s.seen[id] = struct{}{}
	}
	for len(s.mem) > s.limit {
		if id, ok := s.mem[0]["event_id"].(string); ok {
			delete(s.seen, id)
		}
		s.mem = s.mem[1:]
	}
}

// add records e unless its event_id was already seen. Returns true if it was new.
func (s *store) add(e entry) bool {
	id, _ := e["event_id"].(string)
	if id == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, dup := s.seen[id]; dup {
		return false
	}
	e["received_at"] = time.Now().UTC().Format("2006-01-02T15:04:05Z")
	line, err := json.Marshal(e)
	if err != nil {
		return false
	}
	f, err := os.OpenFile(s.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		slog.Error("cannot write events file", "err", err)
		return false
	}
	_, err = f.Write(append(line, '\n'))
	f.Close()
	if err != nil {
		slog.Error("cannot write events file", "err", err)
		return false
	}
	s.remember(e)
	return true
}

func (s *store) recent(n int) []entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n > len(s.mem) {
		n = len(s.mem)
	}
	out := make([]entry, n)
	copy(out, s.mem[len(s.mem)-n:])
	return out
}

// ---------- DeviceStatus -> events ----------

func objKey(u *unstructured.Unstructured) string {
	ns := u.GetNamespace()
	if ns == "" {
		ns = "default"
	}
	return ns + "/" + u.GetName()
}

func isProperty(m map[string]interface{}, property string) bool {
	n, _ := m["name"].(string)
	pn, _ := m["propertyName"].(string)
	return n == property || pn == property
}

func hasProperty(u *unstructured.Unstructured, property string) bool {
	twins, _, _ := unstructured.NestedSlice(u.Object, "status", "twins")
	for _, t := range twins {
		if m, ok := t.(map[string]interface{}); ok && isProperty(m, property) {
			return true
		}
	}
	return false
}

// parseEvents decodes the "events" twin value written by the Mapper:
//
//	<node>/<id>,<ms>,<type>,<faces_before>,<faces>/<id>,<ms>,...
//
// ms is Unix milliseconds. The JPEG is at events/<id>.jpg on <node>.
// A value with only the node name means "no events".
func parseEvents(val, webcam string) []entry {
	parts := strings.Split(val, "/")
	node := parts[0]
	var out []entry
	for _, p := range parts[1:] {
		f := strings.Split(p, ",")
		if len(f) != 5 {
			slog.Warn("skipping malformed event", "webcam", webcam, "value", p)
			continue
		}
		ms, err1 := strconv.ParseInt(f[1], 10, 64)
		before, err2 := strconv.Atoi(f[3])
		faces, err3 := strconv.Atoi(f[4])
		if f[0] == "" || err1 != nil || err2 != nil || err3 != nil {
			slog.Warn("skipping malformed event", "webcam", webcam, "value", p)
			continue
		}
		out = append(out, entry{
			"event_id":     f[0],
			"ts":           time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z"),
			"webcam":       webcam,
			"node":         node,
			"type":         f[2],
			"faces_before": before,
			"faces":        faces,
			"image":        "events/" + f[0] + ".jpg",
		})
	}
	return out
}

func (s *store) handleStatus(u *unstructured.Unstructured, property string) {
	twins, _, _ := unstructured.NestedSlice(u.Object, "status", "twins")
	for _, t := range twins {
		m, ok := t.(map[string]interface{})
		if !ok {
			continue
		}
		if !isProperty(m, property) {
			continue
		}
		rep, _ := m["reported"].(map[string]interface{})
		val, _ := rep["value"].(string)
		if val == "" {
			return
		}
		for _, e := range parseEvents(val, objKey(u)) {
			if s.add(e) {
				slog.Info("event", "id", e["event_id"], "webcam", e["webcam"],
					"from", e["faces_before"], "to", e["faces"], "type", e["type"], "image", e["image"])
			}
		}
		return
	}
}

func watchStatuses(ctx context.Context, dyn dynamic.Interface, s *store, property string) {
	ri := dyn.Resource(statusGVR)
	for ctx.Err() == nil {
		if err := listWatch(ctx, ri, s, property); err != nil && ctx.Err() == nil {
			slog.Warn("devicestatus watch error, resyncing in 5s (RBAC or CRD missing?)", "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
		}
	}
}

func listWatch(ctx context.Context, ri dynamic.NamespaceableResourceInterface, s *store, property string) error {
	lst, err := ri.List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	withProp := 0
	for i := range lst.Items {
		s.handleStatus(&lst.Items[i], property)
		if hasProperty(&lst.Items[i], property) {
			withProp++
		}
	}
	slog.Info("devicestatus synced", "items", len(lst.Items), "with_"+property, withProp)
	timeout := int64(300)
	w, err := ri.Watch(ctx, metav1.ListOptions{ResourceVersion: lst.GetResourceVersion(), TimeoutSeconds: &timeout})
	if err != nil {
		return err
	}
	defer w.Stop()
	for ev := range w.ResultChan() {
		u, ok := ev.Object.(*unstructured.Unstructured)
		if !ok {
			if ev.Type == watch.Error {
				return fmt.Errorf("watch error: %v", ev.Object)
			}
			continue
		}
		if ev.Type == watch.Added || ev.Type == watch.Modified {
			s.handleStatus(u, property)
		}
	}
	return nil
}

// ---------- HTTP ----------

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func newMux(s *store) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, 405, map[string]string{"error": "GET only"})
			return
		}
		limit := 50
		if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil {
			limit = v
		}
		if limit < 1 {
			limit = 1
		}
		if limit > 1000 {
			limit = 1000
		}
		writeJSON(w, 200, s.recent(limit))
	})
	return mux
}

func restConfig() (*rest.Config, error) {
	if cfg, err := rest.InClusterConfig(); err == nil {
		return cfg, nil
	}
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{}).ClientConfig()
}

func main() {
	port := flag.Int("port", 8080, "HTTP port")
	dataDir := flag.String("data-dir", "/data", "where events.jsonl is written (hostPath in alert.yaml)")
	property := flag.String("property", "events", "twin property that carries the events")
	memLimit := flag.Int("mem-limit", 10000, "events kept in memory")
	flag.Parse()

	s, err := newStore(*dataDir, *memLimit)
	if err != nil {
		slog.Error("cannot open data dir", "err", err)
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

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go watchStatuses(ctx, dyn, s, *property)

	srv := &http.Server{Addr: fmt.Sprintf(":%d", *port), Handler: newMux(s)}
	go func() {
		<-ctx.Done()
		sc, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sc)
	}()
	slog.Info("listening", "port", *port, "data", *dataDir)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("server error", "err", err)
		os.Exit(1)
	}
}
