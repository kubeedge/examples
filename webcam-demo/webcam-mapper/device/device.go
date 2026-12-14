package device

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"k8s.io/klog/v2"

	"webcam-demo/webcam-mapper/driver"
	"webcam-demo/webcam-mapper/stream"

	dmiapi "github.com/kubeedge/api/apis/dmi/v1beta1"
	"github.com/kubeedge/mapper-framework/pkg/common"
	"github.com/kubeedge/mapper-framework/pkg/util/parse"
)

type DevPanel struct {
	deviceMuxs   map[string]context.CancelFunc
	devices      map[string]*driver.CustomizedDev
	models       map[string]common.DeviceModel
	wg           sync.WaitGroup
	serviceMutex sync.Mutex
	quitChan     chan os.Signal
}

var (
	devPanel *DevPanel
	once     sync.Once
)

var ErrEmptyData = errors.New("device or device model list is empty")

// NewDevPanel init and return devPanel
func NewDevPanel() *DevPanel {
	once.Do(func() {
		devPanel = &DevPanel{
			deviceMuxs:   make(map[string]context.CancelFunc),
			devices:      make(map[string]*driver.CustomizedDev),
			models:       make(map[string]common.DeviceModel),
			wg:           sync.WaitGroup{},
			serviceMutex: sync.Mutex{},
			quitChan:     make(chan os.Signal, 1),
		}
	})
	return devPanel
}

// DevStart start all devices.
func (d *DevPanel) DevStart() {
	for id, dev := range d.devices {
		klog.V(4).Info("Dev: ", id, dev)
		ctx, cancel := context.WithCancel(context.Background())
		d.deviceMuxs[id] = cancel
		d.wg.Add(1)
		go d.start(ctx, dev)
	}
	signal.Notify(d.quitChan, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-d.quitChan
		for id, device := range d.devices {
			err := device.CustomizedClient.StopDevice()
			if err != nil {
				klog.Errorf("Service has stopped but failed to stop %s:%v", id, err)
			}
		}
		klog.V(1).Info("Exit mapper")
		os.Exit(1)
	}()
	d.wg.Wait()
}

// start the device
func (d *DevPanel) start(ctx context.Context, dev *driver.CustomizedDev) {
	defer d.wg.Done()

	protocolConfig, err := driver.ParseProtocolConfig(dev.Instance.PProtocol.ConfigData)
	if err != nil {
		klog.Errorf("Unmarshal ProtocolConfigs error: %v", err)
		return
	}
	client, err := driver.NewClient(protocolConfig, dev.Instance.Namespace, dev.Instance.Name)
	if err != nil {
		klog.Errorf("Init dev %s error: %v", dev.Instance.Name, err)
		return
	}
	dev.CustomizedClient = client
	err = dev.CustomizedClient.InitDevice()
	if err != nil {
		klog.Errorf("Init device %s error: %v", dev.Instance.ID, err)
		return
	}
	go dataHandler(ctx, dev)
	<-ctx.Done()
}

// dataHandler initialize the timer to handle data plane and devicetwin.
func dataHandler(ctx context.Context, dev *driver.CustomizedDev) {
	// handle device status report
	getStates := &DeviceStates{
		Client:          dev.CustomizedClient,
		DeviceName:      dev.Instance.Name,
		DeviceNamespace: dev.Instance.Namespace,
		ReportToCloud:   dev.Instance.Status.ReportToCloud,
		ReportCycle:     time.Millisecond * time.Duration(dev.Instance.Status.ReportCycle),
	}
	go getStates.Run(ctx)

	type streamTwin struct {
		twin    common.Twin
		visitor driver.VisitorConfig
	}
	var streams []streamTwin
	var reportable []*TwinData

	// First pass: apply desired values and start the twin reporters. Stream
	// properties are only collected, so that every desired value (stream on,
	// control) is known before a recording job looks at it.
	for _, twin := range dev.Instance.Twins {
		twin.Property.PProperty.DataType = strings.ToLower(twin.Property.PProperty.DataType)
		var visitorConfig driver.VisitorConfig

		if err := json.Unmarshal(twin.Property.Visitors, &visitorConfig); err != nil {
			klog.Errorf("Unmarshal VisitorConfig error: %v", err)
			continue
		}
		visitorConfig.VisitorConfigData.DataType = strings.ToLower(visitorConfig.VisitorConfigData.DataType)
		if err := setVisitor(&visitorConfig, &twin, dev); err != nil {
			klog.Error(err)
			continue
		}

		if twin.Property.PProperty.DataType == "stream" {
			streams = append(streams, streamTwin{twin: twin, visitor: visitorConfig})
			continue
		}

		// twins reported to the cloud through the DMI twin path (batched, see batchreport.go)
		twinData := &TwinData{
			DeviceName:      dev.Instance.Name,
			DeviceNamespace: dev.Instance.Namespace,
			Client:          dev.CustomizedClient,
			Name:            twin.PropertyName,
			Type:            twin.ObservedDesired.Metadata.Type,
			ObservedDesired: twin.ObservedDesired,
			VisitorConfig:   &visitorConfig,
			Topic:           fmt.Sprintf(common.TopicTwinUpdate, dev.Instance.ID),
			CollectCycle:    time.Millisecond * time.Duration(twin.Property.CollectCycle),
			ReportToCloud:   twin.Property.ReportToCloud,
		}
		if twinData.ReportToCloud {
			reportable = append(reportable, twinData)
		}
	}
	if len(reportable) > 0 {
		go newBatchReporter(dev, reportable).Run(ctx)
	}

	// Second pass: streaming properties (saveFrame / saveVideo) are saved
	// locally by the framework's stream handler; nothing is pushed to the cloud.
	for _, s := range streams {
		go runStream(ctx, dev.CustomizedClient, s.twin, s.visitor)
	}
}

// runStream drives the framework's built-in stream handler for one property.
// The handler records a bounded number of frames / segments and returns, so it
// is re-run in a loop for as long as the webcam is granted recording.
func runStream(ctx context.Context, client *driver.CustomizedClient, twin common.Twin, v driver.VisitorConfig) {
	cfg := v.VisitorConfigData
	if cfg.OutputDir == "" {
		klog.Errorf("stream property %s has no outputDir, skipped", twin.PropertyName)
		return
	}
	if err := os.MkdirAll(cfg.OutputDir, 0o755); err != nil {
		klog.Errorf("cannot create %s: %v", cfg.OutputDir, err)
		return
	}
	if cfg.KeepSeconds > 0 {
		go pruneDir(ctx, cfg.OutputDir, time.Duration(cfg.KeepSeconds)*time.Second)
	}
	for ctx.Err() == nil {
		wait := 2 * time.Second
		if client.Recording() {
			if err := stream.StreamHandler(ctx, &twin, client, &v); err != nil {
				if ctx.Err() != nil {
					return
				}
				klog.Errorf("processed streaming data by %s Error: %v", twin.PropertyName, err)
				wait = 3 * time.Second
			} else {
				wait = time.Second
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// pruneDir removes regular files older than keep from dir (not recursive).
func pruneDir(ctx context.Context, dir string, keep time.Duration) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		entries, err := os.ReadDir(dir)
		if err == nil {
			cutoff := time.Now().Add(-keep)
			for _, e := range entries {
				if !e.Type().IsRegular() {
					continue
				}
				info, err := e.Info()
				if err != nil || info.ModTime().After(cutoff) {
					continue
				}
				if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
					klog.V(2).Infof("prune %s: %v", e.Name(), err)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// setVisitor check if visitor property is readonly, if not then set it.
func setVisitor(visitorConfig *driver.VisitorConfig, twin *common.Twin, dev *driver.CustomizedDev) error {
	if twin.Property.PProperty.AccessMode == "ReadOnly" {
		klog.V(3).Infof("%s twin readonly property: %s", dev.Instance.Name, twin.PropertyName)
		return nil
	}
	klog.V(2).Infof("Convert type: %s, value: %s ", twin.Property.PProperty.DataType, twin.ObservedDesired.Value)
	var value interface{}
	if twin.ObservedDesired.Value != "" {
		convertedValue, err := common.Convert(twin.Property.PProperty.DataType, twin.ObservedDesired.Value)
		if err != nil {
			klog.Errorf("Failed to convert value as %s : %v", twin.Property.PProperty.DataType, err)
			return err
		}
		value = convertedValue
	} else {
		value = twin.ObservedDesired.Value
	}
	err := dev.CustomizedClient.SetDeviceData(value, visitorConfig)
	if err != nil {
		return fmt.Errorf("%s set device data error: %v", twin.PropertyName, err)
	}
	return nil
}

// DevInit initialize the device
func (d *DevPanel) DevInit(deviceList []*dmiapi.Device, deviceModelList []*dmiapi.DeviceModel) error {
	if len(deviceList) == 0 || len(deviceModelList) == 0 {
		return ErrEmptyData
	}

	for i := range deviceModelList {
		model := deviceModelList[i]
		cur := parse.GetDeviceModelFromGrpc(model)
		modelID := parse.GetResourceID(model.Namespace, model.Name)
		d.models[modelID] = cur
	}

	for i := range deviceList {
		device := deviceList[i]
		modelID := parse.GetResourceID(device.Namespace, device.Spec.DeviceModelReference)
		commonModel := d.models[modelID]
		protocol, err := parse.BuildProtocolFromGrpc(device)
		if err != nil {
			return err
		}
		instance, err := parse.GetDeviceFromGrpc(device, &commonModel)
		if err != nil {
			return err
		}
		instance.PProtocol = protocol

		cur := new(driver.CustomizedDev)
		cur.Instance = *instance
		d.devices[instance.ID] = cur
	}

	return nil
}

// UpdateDev stop old device, then update and start new device
func (d *DevPanel) UpdateDev(model *common.DeviceModel, device *common.DeviceInstance) {
	d.serviceMutex.Lock()
	defer d.serviceMutex.Unlock()
	d.updateDevLocked(model, device)
}

// updateDevLocked does the work of UpdateDev; the caller holds serviceMutex.
func (d *DevPanel) updateDevLocked(model *common.DeviceModel, device *common.DeviceInstance) {
	if oldDevice, ok := d.devices[device.ID]; ok {
		err := d.stopDev(oldDevice, device.ID)
		if err != nil {
			klog.Error(err)
		}
	}
	// start new device
	d.devices[device.ID] = new(driver.CustomizedDev)
	d.devices[device.ID].Instance = *device
	d.models[model.ID] = *model

	ctx, cancelFunc := context.WithCancel(context.Background())
	d.deviceMuxs[device.ID] = cancelFunc
	d.wg.Add(1)
	go d.start(ctx, d.devices[device.ID])
}

// UpdateDevTwins update device's twins
func (d *DevPanel) UpdateDevTwins(deviceID string, twins []common.Twin) error {
	d.serviceMutex.Lock()
	defer d.serviceMutex.Unlock()
	dev, ok := d.devices[deviceID]
	if !ok {
		return fmt.Errorf("device %s not found", deviceID)
	}
	dev.Instance.Twins = twins
	model := d.models[dev.Instance.Model]
	d.updateDevLocked(&model, &dev.Instance)

	return nil
}

// DealDeviceTwinGet get device's twin data
func (d *DevPanel) DealDeviceTwinGet(deviceID string, twinName string) (interface{}, error) {
	d.serviceMutex.Lock()
	defer d.serviceMutex.Unlock()
	dev, ok := d.devices[deviceID]
	if !ok {
		return nil, fmt.Errorf("not found device %s", deviceID)
	}
	var res []parse.TwinResultResponse
	for _, twin := range dev.Instance.Twins {
		if twinName != "" && twin.PropertyName != twinName {
			continue
		}
		payload, err := getTwinData(deviceID, twin, d.devices[deviceID])
		if err != nil {
			return nil, err
		}
		item := parse.TwinResultResponse{
			PropertyName: twinName,
			Payload:      payload,
		}
		res = append(res, item)
	}
	return json.Marshal(res)
}

// getTwinData get twin
func getTwinData(deviceID string, twin common.Twin, dev *driver.CustomizedDev) ([]byte, error) {
	var visitorConfig driver.VisitorConfig
	err := json.Unmarshal(twin.Property.Visitors, &visitorConfig)
	if err != nil {
		return nil, err
	}
	err = setVisitor(&visitorConfig, &twin, dev)
	if err != nil {
		return nil, err
	}
	twinData := &TwinData{
		DeviceName:    deviceID,
		Client:        dev.CustomizedClient,
		Name:          twin.PropertyName,
		Type:          twin.ObservedDesired.Metadata.Type,
		VisitorConfig: &visitorConfig,
		Topic:         fmt.Sprintf(common.TopicTwinUpdate, deviceID),
	}
	return twinData.GetPayLoad()
}

// GetDevice get device instance
func (d *DevPanel) GetDevice(deviceID string) (interface{}, error) {
	d.serviceMutex.Lock()
	defer d.serviceMutex.Unlock()
	found, ok := d.devices[deviceID]
	if !ok || found == nil {
		return nil, fmt.Errorf("device %s not found", deviceID)
	}

	// get the latest reported twin value
	for i, twin := range found.Instance.Twins {
		payload, err := getTwinData(deviceID, twin, found)
		if err != nil {
			return nil, err
		}
		found.Instance.Twins[i].Reported.Value = string(payload)
	}
	return found, nil
}

// RemoveDevice remove device instance
func (d *DevPanel) RemoveDevice(deviceID string) error {
	d.serviceMutex.Lock()
	defer d.serviceMutex.Unlock()
	dev := d.devices[deviceID]
	delete(d.devices, deviceID)
	err := d.stopDev(dev, deviceID)
	if err != nil {
		return err
	}
	return nil
}

// WriteDevice write value to the device
func (d *DevPanel) WriteDevice(deviceMethodName, deviceID, propertyName, data string) error {
	var dataType string
	var deviceproperty common.DeviceProperty
	d.serviceMutex.Lock()
	defer d.serviceMutex.Unlock()
	dev, ok := d.devices[deviceID]
	if !ok {
		return fmt.Errorf("not found device %s", deviceID)
	}

	deviceMethodMap := make(map[string][]string)

	// get all deviceMethod of the device
	for _, method := range dev.Instance.Methods {
		deviceMethodMap[method.Name] = append(deviceMethodMap[method.Name], method.PropertyNames...)
	}
	// Determine whether the called device method exists
	propertyNames, ok := deviceMethodMap[deviceMethodName]
	if !ok {
		return fmt.Errorf("deviceMethod name %s does not exist in device instance", deviceMethodName)
	}
	// Determine whether the device property to be written is in the list defined by the device method
	flag := false
	for _, name := range propertyNames {
		if name == propertyName {
			flag = true
			break
		}
	}
	if !flag {
		return fmt.Errorf("deviceProperty %s to be written is not in the list defined by devicemethod", propertyName)
	}
	// Determine whether the device property to be written is in the device instance
	flag = false
	for _, property := range dev.Instance.Properties {
		if property.PropertyName != propertyName {
			continue
		}
		dataType = property.PProperty.DataType
		deviceproperty = property
		flag = true
		break
	}
	if !flag {
		return fmt.Errorf("can't find device propertyName %s in device instance", propertyName)
	}
	klog.V(2).Infof("start writing values %v to device %s property %s", data, deviceID, propertyName)
	writeData, err := common.Convert(strings.ToLower(dataType), data)
	if err != nil {
		return fmt.Errorf("conversion data format failed, datatype is %s, data is %s", strings.ToLower(dataType), data)
	}
	var visitorConfig driver.VisitorConfig
	err = json.Unmarshal(deviceproperty.Visitors, &visitorConfig)
	if err != nil {
		return err
	}

	err = dev.CustomizedClient.DeviceDataWrite(&visitorConfig, deviceMethodName, propertyName, writeData)
	if err != nil {
		return err
	}
	return nil
}

// stopDev stop device and goroutine
func (d *DevPanel) stopDev(dev *driver.CustomizedDev, id string) error {
	cancelFunc, ok := d.deviceMuxs[id]
	if !ok {
		return fmt.Errorf("can not find device %s from device muxs", id)
	}

	err := dev.CustomizedClient.StopDevice()
	if err != nil {
		klog.Errorf("stop device %s error: %v", id, err)
	}
	cancelFunc()
	return nil
}

// GetModel if the model exists, return device model
func (d *DevPanel) GetModel(modelID string) (common.DeviceModel, error) {
	d.serviceMutex.Lock()
	defer d.serviceMutex.Unlock()
	if model, ok := d.models[modelID]; ok {
		return model, nil
	}
	return common.DeviceModel{}, fmt.Errorf("deviceModel %s not found", modelID)
}

// UpdateModel update device model
func (d *DevPanel) UpdateModel(model *common.DeviceModel) {
	d.serviceMutex.Lock()
	d.models[model.ID] = *model
	d.serviceMutex.Unlock()
}

// RemoveModel remove device model
func (d *DevPanel) RemoveModel(modelID string) {
	d.serviceMutex.Lock()
	delete(d.models, modelID)
	d.serviceMutex.Unlock()
}

// GetTwinResult Get twin's value and data type
func (d *DevPanel) GetTwinResult(deviceID string, twinName string) (string, string, error) {
	d.serviceMutex.Lock()
	defer d.serviceMutex.Unlock()
	dev, ok := d.devices[deviceID]
	if !ok {
		return "", "", fmt.Errorf("not found device %s", deviceID)
	}
	var res string
	var dataType string
	for _, twin := range dev.Instance.Twins {
		if twinName != "" && twin.PropertyName != twinName {
			continue
		}
		var visitorConfig driver.VisitorConfig
		err := json.Unmarshal(twin.Property.Visitors, &visitorConfig)
		if err != nil {
			return "", "", err
		}
		err = setVisitor(&visitorConfig, &twin, dev)

		data, err := dev.CustomizedClient.GetDeviceData(&visitorConfig)
		if err != nil {
			return "", "", fmt.Errorf("get device data failed: %v", err)
		}
		res, err = common.ConvertToString(data)
		if err != nil {
			return "", "", err
		}
		dataType = twin.Property.PProperty.DataType
	}
	return res, dataType, nil
}

// GetDeviceMethod get method and property dataType of device
func (d *DevPanel) GetDeviceMethod(deviceID string) (map[string][]string, map[string]string, error) {
	klog.V(2).Infof("starting get method and property dataType of device %s", deviceID)
	d.serviceMutex.Lock()
	defer d.serviceMutex.Unlock()
	found, ok := d.devices[deviceID]
	if !ok || found == nil {
		return nil, nil, fmt.Errorf("device %s not found", deviceID)
	}

	deviceMethodMap := make(map[string][]string)
	propertyTypeMap := make(map[string]string)

	// get all deviceMethod of the device
	for _, method := range found.Instance.Methods {
		deviceMethodMap[method.Name] = append(deviceMethodMap[method.Name], method.PropertyNames...)
	}

	// get all deviceProperty type of the device
	for _, property := range found.Instance.Properties {
		propertyTypeMap[property.Name] = strings.ToLower(property.PProperty.DataType) // The original data type is an uppercase form such as INT FLOAT and needs to be converted.
	}
	return deviceMethodMap, propertyTypeMap, nil
}
