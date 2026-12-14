// Webcam controller (cloud side).
//
// Watches Device CRs (spec) and DeviceStatus CRs (reported twins) of the
// usb-webcam model. From the reported twins
//
//	presence: absent | present   (written by the Mapper)
//	faces   : number of faces    (written by the Mapper)
//	control : idle | recording   (written by the Mapper)
//
// it decides who records by writing spec.properties[control].desired.value.
//
// Policy, per scope (one recorder per edge node, or one in the whole cluster):
//   - no owner and some webcam is 'present'           -> grant it (most faces first)
//   - owner is 'absent' for > --idle seconds          -> revoke it
//   - owner is 'absent' and another webcam is present -> hand over (after --min-hold)
//   - --preempt: a webcam with strictly more faces than the owner takes over
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"sync"
	"syscall"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	idle      = "idle"
	recording = "recording"
	absent    = "absent"
	present   = "present"
)

var (
	deviceGVR = schema.GroupVersionResource{Group: "devices.kubeedge.io", Version: "v1beta1", Resource: "devices"}
	statusGVR = schema.GroupVersionResource{Group: "devices.kubeedge.io", Version: "v1beta1", Resource: "devicestatuses"}
)

type options struct {
	model        string
	namespace    string
	scope        string
	idle         time.Duration
	minHold      time.Duration
	grantTimeout time.Duration
	preempt      bool
}

type dev struct {
	key           string
	node          string
	presence      string
	faces         int
	presenceSince time.Time
	control       string // reported
	desired       string
	ready         bool // the Device CR (spec) has been seen
}

type scope struct {
	owner     string
	confirmed bool
	grantedAt time.Time
}

type controller struct {
	o      options
	dyn    dynamic.Interface
	mu     sync.Mutex
	devs   map[string]*dev
	scopes map[string]*scope
}

// ---------- helpers ----------

func objKey(u *unstructured.Unstructured) string {
	ns := u.GetNamespace()
	if ns == "" {
		ns = "default"
	}
	return ns + "/" + u.GetName()
}

// twinValue finds item (matched on name or propertyName) and returns item[field].value.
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

func (c *controller) scopeOf(d *dev) string {
	if c.o.scope == "node" {
		return d.node
	}
	return "cluster"
}

// ---------- cache (callers hold c.mu) ----------

func (c *controller) upsertDevice(u *unstructured.Unstructured) {
	model, _, _ := unstructured.NestedString(u.Object, "spec", "deviceModelRef", "name")
	if c.o.model != "" && model != c.o.model {
		return
	}
	key := objKey(u)
	d := c.devs[key]
	if d == nil {
		d = &dev{key: key, presence: absent, control: idle, presenceSince: time.Now()}
		c.devs[key] = d
	}
	d.ready = true
	d.node, _, _ = unstructured.NestedString(u.Object, "spec", "nodeName")
	props, _, _ := unstructured.NestedSlice(u.Object, "spec", "properties")
	d.desired, _ = twinValue(props, "control", "desired")
	c.evaluate()
}

func (c *controller) upsertStatus(u *unstructured.Unstructured) {
	key := objKey(u)
	d := c.devs[key]
	if d == nil {
		d = &dev{key: key, presence: absent, control: idle, presenceSince: time.Now()}
		c.devs[key] = d
	}
	twins, _, _ := unstructured.NestedSlice(u.Object, "status", "twins")
	pres, _ := twinValue(twins, "presence", "reported")
	if pres == "" {
		pres = absent
	}
	if pres != d.presence {
		d.presenceSince = time.Now()
	}
	d.presence = pres
	fs, _ := twinValue(twins, "faces", "reported")
	d.faces, _ = strconv.Atoi(fs)
	ctl, _ := twinValue(twins, "control", "reported")
	if ctl == "" {
		ctl = idle
	}
	d.control = ctl
	c.evaluate()
}

func (c *controller) resyncDevices(items []unstructured.Unstructured) {
	seen := map[string]bool{}
	for i := range items {
		c.upsertDevice(&items[i])
		seen[objKey(&items[i])] = true
	}
	for k, d := range c.devs {
		if !seen[k] && d.ready {
			delete(c.devs, k)
		}
	}
}

// ---------- writing desired state ----------

func (c *controller) setDesired(key, value string) bool {
	if d := c.devs[key]; d != nil && d.desired == value {
		return true
	}
	ns, name, _ := cutKey(key)
	ri := c.dyn.Resource(deviceGVR).Namespace(ns)
	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		obj, err := ri.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			cancel()
			slog.Error("get device failed", "device", key, "err", err)
			return false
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
			if n == "control" || pn == "control" {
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
			cancel()
			slog.Error("device has no 'control' property", "device", key)
			return false
		}
		body, _ := json.Marshal(map[string]interface{}{
			"metadata": map[string]interface{}{"resourceVersion": obj.GetResourceVersion()},
			"spec":     map[string]interface{}{"properties": props},
		})
		_, err = ri.Patch(ctx, name, types.MergePatchType, body, metav1.PatchOptions{})
		cancel()
		if err == nil {
			if d := c.devs[key]; d != nil {
				d.desired = value
			}
			slog.Info("desired.control set", "device", key, "value", value)
			return true
		}
		if apierrors.IsConflict(err) {
			continue // concurrent write, retry
		}
		slog.Error("patch failed", "device", key, "err", err)
		return false
	}
	return false
}

func cutKey(key string) (string, string, bool) {
	for i := 0; i < len(key); i++ {
		if key[i] == '/' {
			return key[:i], key[i+1:], true
		}
	}
	return "default", key, false
}

// ---------- policy ----------

func (c *controller) evaluate() {
	now := time.Now()
	byScope := map[string][]*dev{}
	for _, d := range c.devs {
		if d.ready && d.node != "" {
			s := c.scopeOf(d)
			byScope[s] = append(byScope[s], d)
		}
	}

	for s, members := range byScope {
		st := c.scopes[s]
		if st == nil {
			st = &scope{}
			c.scopes[s] = st
		}
		keys := map[string]bool{}
		for _, d := range members {
			keys[d.key] = true
		}
		if st.owner != "" && !keys[st.owner] {
			st.owner = ""
		}

		// adopt an existing owner (e.g. after a controller restart)
		if st.owner == "" {
			var live []*dev
			for _, d := range members {
				if d.control == recording && d.desired == recording {
					live = append(live, d)
				}
			}
			if len(live) > 0 {
				st.owner, st.confirmed, st.grantedAt = live[0].key, true, now
				for _, extra := range live[1:] {
					c.setDesired(extra.key, idle)
				}
			}
		}

		var owner *dev
		if st.owner != "" {
			owner = c.devs[st.owner]
		}
		if owner != nil {
			switch {
			case owner.control == recording:
				st.confirmed = true
			case st.confirmed: // the Mapper stopped it (stream lost / unplugged)
				slog.Info("owner released itself", "device", owner.key)
				st.owner, owner = "", nil
			case now.Sub(st.grantedAt) > c.o.grantTimeout:
				slog.Warn("grant not confirmed, giving up", "device", owner.key)
				c.setDesired(owner.key, idle)
				st.owner, owner = "", nil
			}
		}

		if owner != nil && st.confirmed && owner.presence == absent &&
			now.Sub(owner.presenceSince) > c.o.idle &&
			now.Sub(st.grantedAt) > c.o.minHold {
			slog.Info("owner sees nobody, revoking", "device", owner.key)
			c.setDesired(owner.key, idle)
			st.owner, owner = "", nil
		}

		// most faces first, then the webcam that became present earliest
		var cands []*dev
		for _, d := range members {
			if d.presence == present && d.key != st.owner {
				cands = append(cands, d)
			}
		}
		if len(cands) == 0 {
			continue
		}
		sort.Slice(cands, func(i, j int) bool {
			if cands[i].faces != cands[j].faces {
				return cands[i].faces > cands[j].faces
			}
			return cands[i].presenceSince.Before(cands[j].presenceSince)
		})
		best := cands[0]
		if owner == nil {
			c.grant(st, best, nil, now)
		} else if now.Sub(st.grantedAt) > c.o.minHold &&
			(owner.presence == absent || (c.o.preempt && best.faces > owner.faces)) {
			c.grant(st, best, owner, now)
		}
	}
}

func (c *controller) grant(st *scope, next, old *dev, now time.Time) {
	prev := ""
	if old != nil {
		c.setDesired(old.key, idle)
		prev = old.key
	}
	slog.Info("granting recording", "device", next.key, "faces", next.faces, "previous_owner", prev)
	if c.setDesired(next.key, recording) {
		st.owner, st.confirmed, st.grantedAt = next.key, false, now
	}
}

// ---------- loops ----------

func (c *controller) ticker(ctx context.Context) {
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.mu.Lock()
			c.evaluate()
			c.mu.Unlock()
		}
	}
}

func (c *controller) resource(gvr schema.GroupVersionResource) dynamic.ResourceInterface {
	if c.o.namespace != "" {
		return c.dyn.Resource(gvr).Namespace(c.o.namespace)
	}
	return c.dyn.Resource(gvr)
}

func (c *controller) watchLoop(ctx context.Context, gvr schema.GroupVersionResource, isStatus bool) {
	ri := c.resource(gvr)
	for ctx.Err() == nil {
		if err := c.listWatch(ctx, ri, isStatus); err != nil && ctx.Err() == nil {
			slog.Error("watch loop error, resyncing", "resource", gvr.Resource, "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
			}
		}
	}
}

func (c *controller) listWatch(ctx context.Context, ri dynamic.ResourceInterface, isStatus bool) error {
	lst, err := ri.List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	c.mu.Lock()
	if isStatus {
		for i := range lst.Items {
			c.upsertStatus(&lst.Items[i])
		}
	} else {
		c.resyncDevices(lst.Items)
	}
	c.mu.Unlock()

	timeout := int64(300)
	w, err := ri.Watch(ctx, metav1.ListOptions{
		ResourceVersion: lst.GetResourceVersion(),
		TimeoutSeconds:  &timeout,
	})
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
		c.mu.Lock()
		switch ev.Type {
		case watch.Deleted:
			if !isStatus {
				delete(c.devs, objKey(u))
			}
			c.evaluate()
		case watch.Added, watch.Modified:
			if isStatus {
				c.upsertStatus(u)
			} else {
				c.upsertDevice(u)
			}
		}
		c.mu.Unlock()
	}
	return nil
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
	flag.StringVar(&o.model, "model", "usb-webcam", "DeviceModel name to manage ('' = all)")
	flag.StringVar(&o.namespace, "namespace", "", "limit to one namespace (default all)")
	flag.StringVar(&o.scope, "scope", "node", "node: one recording webcam per node, cluster: one in the whole cluster")
	flag.DurationVar(&o.idle, "idle", 3*time.Second, "owner sees nobody for this long -> revoke")
	flag.DurationVar(&o.minHold, "min-hold", 2*time.Second, "minimum ownership time")
	flag.DurationVar(&o.grantTimeout, "grant-timeout", 10*time.Second, "give up if a grant is not confirmed")
	flag.BoolVar(&o.preempt, "preempt", false, "allow takeover by a webcam with more faces than the owner")
	flag.Parse()
	if o.scope != "node" && o.scope != "cluster" {
		fmt.Fprintln(os.Stderr, "--scope must be node or cluster")
		os.Exit(2)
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

	c := &controller{o: o, dyn: dyn, devs: map[string]*dev{}, scopes: map[string]*scope{}}
	go c.ticker(ctx)
	go c.watchLoop(ctx, statusGVR, true)
	c.watchLoop(ctx, deviceGVR, false)
}
