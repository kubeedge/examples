package driver

import (
	"net/http"
	"sync"
	"time"

	"github.com/kubeedge/mapper-framework/pkg/common"
)

// Visitor kinds. Every property of a webcam Device CR carries one of them in
// visitors[].configData.kind, which is how GetDeviceData / SetDeviceData know
// which property they are serving (the framework does not pass the name).
const (
	KindFaces    = "faces"
	KindPresence = "presence"
	KindEvents   = "events"
	KindControl  = "control"
	KindStream   = "stream"
	KindSnap     = "snap"  // RTSP URL (1 fps path) for the built-in saveFrame
	KindVideo    = "video" // RTSP URL (full rate path) for the built-in saveVideo
)

const (
	StateIdle      = "idle"
	StateRecording = "recording"
	StateOn        = "on"
	StateOff       = "off"
)

// CustomizedDev is the customized device configuration and client information.
type CustomizedDev struct {
	Instance         common.DeviceInstance
	CustomizedClient *CustomizedClient
}

// CustomizedClient talks to the node-local RTSP adapter and face detector.
type CustomizedClient struct {
	ProtocolConfig
	Namespace string
	Name      string

	http *http.Client

	mu          sync.Mutex
	wantStream  bool      // desired "stream" == on
	wantControl string    // desired "control" (idle | recording)
	lastKeep    time.Time // last stream PUT (keep-alive)

	adapterAt time.Time
	adapterSt adapterStatus
	detectAt  time.Time
	detectSt  detState
}

type ProtocolConfig struct {
	ProtocolName string `json:"protocolName"`
	ConfigData   `json:"configData"`
}

// ConfigData is Device.spec.protocol.configData.
type ConfigData struct {
	DevicePath  string `json:"devicePath"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	FPS         int    `json:"fps"`
	InputFormat string `json:"inputFormat"` // optional v4l2 input format, e.g. mjpeg
	AdapterURL  string `json:"adapterUrl"`  // default http://127.0.0.1:8765
	DetectorURL string `json:"detectorUrl"` // default http://127.0.0.1:8766
	RTSPBase    string `json:"rtspBase"`    // default rtsp://127.0.0.1:8554
}

type VisitorConfig struct {
	ProtocolName      string `json:"protocolName"`
	VisitorConfigData `json:"configData"`
}

// VisitorConfigData is visitors[].configData. The stream fields are read by
// data/stream.StreamHandler (it re-marshals this struct into its StreamConfig).
type VisitorConfigData struct {
	DataType      string `json:"dataType"`
	Kind          string `json:"kind"`
	Format        string `json:"format"`
	OutputDir     string `json:"outputDir"`
	FrameCount    int    `json:"frameCount"`
	FrameInterval int    `json:"frameInterval"` // nanoseconds (the built-in handler sleeps this long)
	VideoNum      int    `json:"videoNum"`
	KeepSeconds   int    `json:"keepSeconds"` // prune files older than this in OutputDir (0 = keep)
}

type adapterStatus struct {
	Running bool `json:"running"`
}

type detEvent struct {
	EventID     string `json:"event_id"`
	TS          string `json:"ts"`
	Type        string `json:"type"`
	FacesBefore int    `json:"faces_before"`
	Faces       int    `json:"faces"`
	Image       string `json:"image"`
}

type detState struct {
	Running  bool       `json:"running"`
	Presence string     `json:"presence"`
	Faces    int        `json:"faces"`
	Events   []detEvent `json:"events"`
}
