package device

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"k8s.io/klog/v2"

	"webcam-demo/webcam-mapper/driver"

	dmiapi "github.com/kubeedge/api/apis/dmi/v1beta1"
	"github.com/kubeedge/mapper-framework/pkg/common"
	"github.com/kubeedge/mapper-framework/pkg/grpcclient"
	"github.com/kubeedge/mapper-framework/pkg/util/parse"
)

const (
	// heartbeat: resend all twins this often even if nothing changed.
	reportHeartbeat = 30 * time.Second
	// minReportCycle: never poll (and therefore never report) faster than this.
	// EdgeCore rejects ReportDeviceStatus calls for one device that come too
	// often ("too many request").
	minReportCycle = time.Second
)

// batchReporter replaces the framework's one-goroutine-per-property
// TwinData.Run. All reportable twins of one webcam are read together and sent
// in a single ReportDeviceStatus request, and only when at least one value
// changed (or on the heartbeat). That keeps the request rate per device low and
// reports faces / presence / events consistently.
type batchReporter struct {
	device *driver.CustomizedDev
	twins  []*TwinData
	cycle  time.Duration

	last     map[string]string // property -> value in the last successful report
	lastSent time.Time
}

func newBatchReporter(dev *driver.CustomizedDev, twins []*TwinData) *batchReporter {
	var cycle time.Duration
	for _, t := range twins {
		if t.CollectCycle > 0 && (cycle == 0 || t.CollectCycle < cycle) {
			cycle = t.CollectCycle
		}
	}
	if cycle == 0 {
		cycle = common.DefaultCollectCycle
	}
	if cycle < minReportCycle {
		cycle = minReportCycle
	}
	return &batchReporter{device: dev, twins: twins, cycle: cycle, last: map[string]string{}}
}

func (b *batchReporter) Run(ctx context.Context) {
	b.push()
	t := time.NewTicker(b.cycle)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			b.push()
		}
	}
}

func (b *batchReporter) push() {
	var all []*dmiapi.Twin
	values := map[string]string{}
	changed := false

	for _, td := range b.twins {
		payload, err := td.GetPayLoad()
		if err != nil {
			klog.Errorf("webcam %s: read %s failed: %v", td.DeviceName, td.Name, err)
			continue
		}
		var msg common.DeviceTwinUpdate
		if err := json.Unmarshal(payload, &msg); err != nil {
			klog.Errorf("webcam %s: twin %s decode failed: %v", td.DeviceName, td.Name, err)
			continue
		}
		all = append(all, parse.ConvMsgTwinToGrpc(msg.Twin)...)
		v := fmt.Sprint(td.Results)
		values[td.Name] = v
		if prev, ok := b.last[td.Name]; !ok || prev != v {
			changed = true
		}
	}
	if len(all) == 0 {
		return
	}
	if !changed && time.Since(b.lastSent) < reportHeartbeat {
		return
	}

	req := &dmiapi.ReportDeviceStatusRequest{
		DeviceName:      b.device.Instance.Name,
		DeviceNamespace: b.device.Instance.Namespace,
		ReportedDevice:  &dmiapi.DeviceStatus{Twins: all},
	}
	if err := grpcclient.ReportDeviceStatus(req); err != nil {
		// keep b.last unchanged so the same values are retried on the next tick
		klog.Errorf("fail to report device status of %s with err: %+v", req.DeviceName, err)
		return
	}
	for k, v := range values {
		b.last[k] = v
	}
	b.lastSent = time.Now()
}
