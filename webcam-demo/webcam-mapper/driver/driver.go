package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"k8s.io/klog/v2"

	"github.com/kubeedge/mapper-framework/pkg/common"
)

const (
	cacheTTL       = 500 * time.Millisecond
	keepAliveEvery = 5 * time.Second // adapter lease is 30 s
)

// ParseProtocolConfig decodes Device.spec.protocol. Depending on the
// framework version PProtocol.ConfigData is either the whole
// {protocolName, configData} object or just the configData object, so both
// shapes are accepted.
func ParseProtocolConfig(raw []byte) (ProtocolConfig, error) {
	var p ProtocolConfig
	if len(raw) == 0 {
		return p, errors.New("empty protocol configData")
	}
	if err := json.Unmarshal(raw, &p); err == nil && p.DevicePath != "" {
		return p, nil
	}
	p = ProtocolConfig{}
	var cd ConfigData
	if err := json.Unmarshal(raw, &cd); err != nil {
		return p, fmt.Errorf("decode protocol configData: %v", err)
	}
	if cd.DevicePath == "" {
		return p, errors.New("protocol configData.devicePath is required")
	}
	p.ProtocolName = "v4l2"
	p.ConfigData = cd
	return p, nil
}

func NewClient(protocol ProtocolConfig, namespace, name string) (*CustomizedClient, error) {
	if protocol.DevicePath == "" {
		return nil, errors.New("devicePath is required")
	}
	if protocol.Width <= 0 {
		protocol.Width = 640
	}
	if protocol.Height <= 0 {
		protocol.Height = 480
	}
	if protocol.FPS <= 0 {
		protocol.FPS = 5
	}
	if protocol.AdapterURL == "" {
		protocol.AdapterURL = "http://127.0.0.1:8765"
	}
	if protocol.DetectorURL == "" {
		protocol.DetectorURL = "http://127.0.0.1:8766"
	}
	if protocol.RTSPBase == "" {
		protocol.RTSPBase = "rtsp://127.0.0.1:8554"
	}
	protocol.AdapterURL = strings.TrimRight(protocol.AdapterURL, "/")
	protocol.DetectorURL = strings.TrimRight(protocol.DetectorURL, "/")
	protocol.RTSPBase = strings.TrimRight(protocol.RTSPBase, "/")
	return &CustomizedClient{
		ProtocolConfig: protocol,
		Namespace:      namespace,
		Name:           name,
		http:           &http.Client{},
		wantControl:    StateIdle,
	}, nil
}

func (c *CustomizedClient) InitDevice() error {
	klog.V(2).Infof("webcam %s/%s: device %s, adapter %s, detector %s",
		c.Namespace, c.Name, c.DevicePath, c.AdapterURL, c.DetectorURL)
	return nil
}

// ---------- reading ----------

// GetDeviceData serves every property; visitor.Kind selects which one.
func (c *CustomizedClient) GetDeviceData(visitor *VisitorConfig) (interface{}, error) {
	switch visitor.Kind {
	case KindFaces:
		return strconv.Itoa(c.detector().Faces), nil
	case KindPresence:
		return c.detector().Presence, nil
	case KindEvents:
		return c.events()
	case KindControl:
		if c.Recording() {
			return StateRecording, nil
		}
		return StateIdle, nil
	case KindStream:
		return c.streamState(), nil
	case KindSnap:
		return c.RTSPBase + "/" + c.Name + "-snap", nil
	case KindVideo:
		return c.RTSPBase + "/" + c.Name, nil
	}
	return nil, fmt.Errorf("unknown visitor kind %q", visitor.Kind)
}

// Recording reports whether the webcam is granted recording and its stream is up.
func (c *CustomizedClient) Recording() bool {
	c.mu.Lock()
	ok := c.wantStream && c.wantControl == StateRecording
	c.mu.Unlock()
	return ok && c.adapter().Running
}

// streamState returns the reported "stream" value. While the stream is
// desired on, it also sends the keep-alive (at most every keepAliveEvery) that
// renews the adapter's lease and restarts ffmpeg if it died (e.g. the webcam
// was unplugged).
func (c *CustomizedClient) streamState() string {
	c.mu.Lock()
	due := c.wantStream && time.Since(c.lastKeep) >= keepAliveEvery
	if due {
		c.lastKeep = time.Now()
	}
	c.mu.Unlock()
	if due {
		if err := c.startStream(); err != nil {
			klog.V(2).Infof("webcam %s: stream keep-alive failed: %v", c.Name, err)
		}
	}
	if c.adapter().Running {
		return StateOn
	}
	return StateOff
}

// maxEventsValue keeps the twin value well under 512 characters. Twin values
// are validated on the edge, so the value is short and uses only letters,
// digits and "-_.,:/" (no JSON).
const maxEventsValue = 480

// events returns the "events" twin value:
//
//	<node>/<id>,<ms>,<type>,<faces_before>,<faces>/<id>,<ms>,...
//
// ms is the detection time in Unix milliseconds. The newest event is last; the
// oldest ones are dropped if the value would exceed maxEventsValue. With no
// events the value is just the node name. The JPEG is at events/<id>.jpg
// relative to the detector's record directory on that node.
func (c *CustomizedClient) events() (string, error) {
	st := c.detector()
	node := nodeName()
	if node == "" {
		node = "unknown"
	}
	parts := make([]string, 0, len(st.Events))
	for _, e := range st.Events {
		var ms int64
		if t, err := time.Parse("2006-01-02T15:04:05.000Z", e.TS); err == nil {
			ms = t.UnixMilli()
		}
		parts = append(parts, fmt.Sprintf("%s,%d,%s,%d,%d", e.EventID, ms, e.Type, e.FacesBefore, e.Faces))
	}
	for len(parts) > 0 && len(node)+1+len(strings.Join(parts, "/")) > maxEventsValue {
		parts = parts[1:]
	}
	if len(parts) == 0 {
		return node, nil
	}
	return node + "/" + strings.Join(parts, "/"), nil
}

// ---------- writing desired values ----------

// SetDeviceData applies a desired value (called when the device (re)starts).
func (c *CustomizedClient) SetDeviceData(data interface{}, visitor *VisitorConfig) error {
	s := ""
	if data != nil {
		s = strings.ToLower(strings.TrimSpace(fmt.Sprint(data)))
	}
	switch visitor.Kind {
	case KindStream:
		switch s {
		case StateOn:
			c.mu.Lock()
			c.wantStream = true
			c.mu.Unlock()
			return c.startStream() // failures are retried by the keep-alive
		case StateOff:
			c.mu.Lock()
			c.wantStream = false
			c.mu.Unlock()
			return c.stopStream()
		}
		return nil
	case KindControl:
		if s == StateIdle || s == StateRecording {
			c.mu.Lock()
			c.wantControl = s
			c.mu.Unlock()
		}
		return nil
	}
	return fmt.Errorf("property kind %q is not writable", visitor.Kind)
}

func (c *CustomizedClient) DeviceDataWrite(visitor *VisitorConfig, deviceMethodName string, propertyName string, data interface{}) error {
	return errors.New("device methods are not supported by the webcam mapper")
}

// StopDevice only drops idle connections. The RTSP stream is deliberately left
// running: the mapper restarts a device on every desired-value change, and the
// adapter's lease stops the webcam by itself if nobody renews it.
func (c *CustomizedClient) StopDevice() error {
	c.http.CloseIdleConnections()
	return nil
}

func (c *CustomizedClient) GetDeviceStates() (string, error) {
	code, err := c.call(http.MethodGet, c.AdapterURL+"/healthz", nil, nil, 3*time.Second)
	if err != nil || code/100 != 2 {
		return "Disconnected", nil
	}
	return common.DeviceStatusOK, nil
}

// ---------- adapter / detector clients ----------

func (c *CustomizedClient) streamURL() string {
	return c.AdapterURL + "/v1/streams/" + url.PathEscape(c.Name)
}

func (c *CustomizedClient) startStream() error {
	req := map[string]interface{}{
		"device": c.DevicePath,
		"width":  c.Width,
		"height": c.Height,
		"fps":    c.FPS,
	}
	if c.InputFormat != "" {
		req["input_format"] = c.InputFormat
	}
	code, err := c.call(http.MethodPut, c.streamURL(), req, nil, 20*time.Second)
	c.invalidate()
	if err != nil {
		return err
	}
	if code/100 != 2 {
		return fmt.Errorf("adapter PUT %s: HTTP %d", c.streamURL(), code)
	}
	return nil
}

func (c *CustomizedClient) stopStream() error {
	code, err := c.call(http.MethodDelete, c.streamURL(), nil, nil, 10*time.Second)
	c.invalidate()
	if err != nil {
		return err
	}
	if code/100 != 2 && code != http.StatusNotFound {
		return fmt.Errorf("adapter DELETE %s: HTTP %d", c.streamURL(), code)
	}
	return nil
}

func (c *CustomizedClient) invalidate() {
	c.mu.Lock()
	c.adapterAt = time.Time{}
	c.mu.Unlock()
}

func (c *CustomizedClient) adapter() adapterStatus {
	c.mu.Lock()
	if time.Since(c.adapterAt) < cacheTTL {
		st := c.adapterSt
		c.mu.Unlock()
		return st
	}
	c.mu.Unlock()

	var st adapterStatus
	code, err := c.call(http.MethodGet, c.streamURL(), nil, &st, 3*time.Second)
	if err != nil || code/100 != 2 {
		st = adapterStatus{}
	}
	c.mu.Lock()
	c.adapterSt, c.adapterAt = st, time.Now()
	c.mu.Unlock()
	return st
}

// detector returns the detector's view of this webcam; if the detector is
// unreachable the webcam is treated as "nobody there".
func (c *CustomizedClient) detector() detState {
	c.mu.Lock()
	if time.Since(c.detectAt) < cacheTTL {
		st := c.detectSt
		c.mu.Unlock()
		return st
	}
	c.mu.Unlock()

	var st detState
	u := c.DetectorURL + "/v1/webcams/" + url.PathEscape(c.Name)
	code, err := c.call(http.MethodGet, u, nil, &st, 3*time.Second)
	if err != nil || code/100 != 2 {
		klog.V(2).Infof("webcam %s: detector unavailable (%v, HTTP %d)", c.Name, err, code)
		st = detState{}
	}
	if st.Presence == "" {
		st.Presence = "absent"
	}
	c.mu.Lock()
	c.detectSt, c.detectAt = st, time.Now()
	c.mu.Unlock()
	return st
}

// call performs one JSON HTTP request and returns the status code.
func (c *CustomizedClient) call(method, u string, in, out interface{}, timeout time.Duration) (int, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return 0, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if out != nil && resp.StatusCode/100 == 2 {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return resp.StatusCode, err
		}
	} else {
		_, _ = io.Copy(io.Discard, resp.Body)
	}
	return resp.StatusCode, nil
}

func nodeName() string {
	if n := os.Getenv("NODE_NAME"); n != "" {
		return n
	}
	h, _ := os.Hostname()
	return h
}
