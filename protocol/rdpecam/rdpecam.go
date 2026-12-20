// Package rdpecam implements the MS-RDPECAM webcam redirection protocol.
//
// The protocol uses two DVC channel types:
//   - Enumeration channel ("RDCamera_Device_Enumerator"): version
//     negotiation and device announcements
//   - Per-device channel (deviceId as name): stream negotiation and
//     H.264 sample delivery
//
// This implementation is web-only: the browser captures webcam frames via
// getUserMedia, encodes them as H.264 with WebCodecs VideoEncoder, and sends
// raw NAL units to Go which forwards them as SampleResponse PDUs.
package rdpecam

import (
	"context"
	"encoding/binary"
	"log/slog"
	"sync"
	"unicode/utf16"
)

// EnumChannelName is the channel name of the camera device enumerator.
const EnumChannelName = "RDCamera_Device_Enumerator"

// protoVersion is the MS-RDPECAM version the client speaks.
const protoVersion = 0x02

// maxPendingSamples limits the sample requests waiting for a frame at
// once. Each waits in its own goroutine; without a limit, a server that
// keeps asking while the browser sends no frames would add one per
// request until the handler stops.
const maxPendingSamples = 32

// Message IDs (MS-RDPECAM 2.2).
const (
	msgSuccessResponse       = 0x01
	msgErrorResponse         = 0x02
	msgSelectVersionRequest  = 0x03
	msgSelectVersionResponse = 0x04
	msgDeviceAddedNotify     = 0x05
	msgDeviceRemovedNotify   = 0x06
	msgActivateDeviceRequest = 0x07
	msgDeactivateDeviceReq   = 0x08
	msgStreamListRequest     = 0x09
	msgStreamListResponse    = 0x0A
	msgMediaTypeListRequest  = 0x0B
	msgMediaTypeListResponse = 0x0C
	msgCurrentMediaTypeReq   = 0x0D
	msgCurrentMediaTypeResp  = 0x0E
	msgStartStreamsRequest   = 0x0F
	msgStopStreamsRequest    = 0x10
	msgSampleRequest         = 0x11
	msgSampleResponse        = 0x12
	msgSampleErrorResponse   = 0x13
	msgPropertyListRequest   = 0x14
	msgPropertyListResponse  = 0x15
)

// Media formats.
const (
	FormatH264 = 0x01
)

// Stream source types and categories.
const (
	frameSourceColor   = 0x0001
	streamCategoryCapt = 0x01
)

// MediaType describes an offered camera media type (26 bytes on wire).
type MediaType struct {
	Format   byte
	Width    uint32
	Height   uint32
	FPSNum   uint32
	FPSDenom uint32
	PARNum   uint32
	PARDenom uint32
	Flags    byte // bit0=DecodingRequired
}

// marshal writes the 26-byte wire form of m into buf.
func (m *MediaType) marshal(buf []byte) {
	buf[0] = m.Format
	binary.LittleEndian.PutUint32(buf[1:], m.Width)
	binary.LittleEndian.PutUint32(buf[5:], m.Height)
	binary.LittleEndian.PutUint32(buf[9:], m.FPSNum)
	binary.LittleEndian.PutUint32(buf[13:], m.FPSDenom)
	binary.LittleEndian.PutUint32(buf[17:], m.PARNum)
	binary.LittleEndian.PutUint32(buf[21:], m.PARDenom)
	buf[25] = m.Flags
}

// unmarshalMediaType reads a media type from its 26-byte wire form.
func unmarshalMediaType(data []byte) MediaType {
	return MediaType{
		Format:   data[0],
		Width:    binary.LittleEndian.Uint32(data[1:]),
		Height:   binary.LittleEndian.Uint32(data[5:]),
		FPSNum:   binary.LittleEndian.Uint32(data[9:]),
		FPSDenom: binary.LittleEndian.Uint32(data[13:]),
		PARNum:   binary.LittleEndian.Uint32(data[17:]),
		PARDenom: binary.LittleEndian.Uint32(data[21:]),
		Flags:    data[25],
	}
}

// Handler manages the RDPECAM protocol for a single virtual webcam.
// It handles both the enumeration channel and per-device channel.
type Handler struct {
	log *slog.Logger
	mu  sync.Mutex

	// Enumeration channel
	enumSendFn func([]byte) error
	version    byte

	// Per-device channel
	devSendFns   map[uint32]func([]byte) error // per DVC channel ID
	devWaiters   map[uint32]*waiters           // sample requests waiting on each device channel
	streamChID   uint32                        // DVC channel ID used for streaming (SampleRequest/Response)
	deviceID     string                        // ASCII device identifier (also used as DVC channel name)
	deviceName   string                        // human-readable UTF-16 name
	streaming    bool
	currentMedia MediaType

	// Callbacks
	onStartCapture func(width, height, fps int) // notify browser to start capture
	onStopCapture  func()                       // notify browser to stop capture

	// Camera data from browser
	sampleCh chan *deviceMessage
	pending  chan struct{} // one token per sample request waiting for a frame
	done     chan struct{}
	doneOnce sync.Once
}

// NewHandler creates an RDPECAM handler for a virtual webcam.
// deviceName is the human-readable name shown in Windows (e.g.
// "gopher-rdp Camera").
func NewHandler(log *slog.Logger, deviceName string) *Handler {
	return &Handler{
		log:        log,
		deviceID:   "gopher-rdp-cam0",
		deviceName: deviceName,
		devSendFns: make(map[uint32]func([]byte) error),
		devWaiters: make(map[uint32]*waiters),
		sampleCh:   make(chan *deviceMessage, 8),
		pending:    make(chan struct{}, maxPendingSamples),
		done:       make(chan struct{}),
		currentMedia: MediaType{
			Format:   FormatH264,
			Width:    1280,
			Height:   720,
			FPSNum:   30,
			FPSDenom: 1,
			PARNum:   1,
			PARDenom: 1,
			Flags:    0x01, // DecodingRequired
		},
	}
}

// OnStartCapture sets the callback invoked when the server starts streaming.
func (h *Handler) OnStartCapture(fn func(width, height, fps int)) {
	h.onStartCapture = fn
}

// OnStopCapture sets the callback invoked when the server stops streaming.
func (h *Handler) OnStopCapture(fn func()) {
	h.onStopCapture = fn
}

// DeviceID returns the DVC channel name for the per-device channel.
func (h *Handler) DeviceID() string {
	return h.deviceID
}

// SetEnumSendFn sets the send function for the enumeration channel.
func (h *Handler) SetEnumSendFn(fn func([]byte) error) {
	h.enumSendFn = fn
}

// waiters tracks the sample requests waiting on one device channel.
type waiters struct {
	cancel chan struct{} // closed when the channel closes
	wg     sync.WaitGroup
}

// SetDevSendFn registers a send function for a per-device DVC channel.
// Multiple device channels can be open simultaneously for the same device.
func (h *Handler) SetDevSendFn(chID uint32, fn func([]byte) error) {
	h.mu.Lock()
	h.devSendFns[chID] = fn
	if h.devWaiters[chID] == nil {
		h.devWaiters[chID] = &waiters{cancel: make(chan struct{})}
	}
	h.mu.Unlock()
}

// DevChannelClosed retires a device channel the server closed: it drops
// the channel's send function, ends its waiting sample requests before
// returning, so none takes a later frame, and when the channel was
// streaming, drops the queued frames and stops capture. Other device
// channels keep working.
func (h *Handler) DevChannelClosed(chID uint32) {
	h.mu.Lock()
	delete(h.devSendFns, chID)
	w := h.devWaiters[chID]
	delete(h.devWaiters, chID)
	stopped := h.streaming && h.streamChID == chID
	if stopped {
		h.streaming = false
	}
	h.mu.Unlock()
	if w != nil {
		close(w.cancel)
		w.wg.Wait()
	}
	if !stopped {
		return
	}
	h.dropQueuedFrames()
	h.log.LogAttrs(context.Background(), slog.LevelInfo, "RDPECAM streaming channel closed", slog.Int("chId", int(chID)))
	if h.onStopCapture != nil {
		h.onStopCapture()
	}
}

// SendSample queues a copy of an H.264 NAL unit for the next request.
// The browser reader can reuse its buffer as soon as this returns.
func (h *Handler) SendSample(nalData []byte) {
	if len(nalData) == 0 {
		return
	}
	// Reserve the stream index until we know which request gets this frame.
	msg := newDeviceMessage(msgSampleResponse, []byte{0}, nalData)
	select {
	case h.sampleCh <- msg:
	default:
		// Drop the frame if the queue is full.
		sendBufPool.Put(msg)
	}
}

// ProcessEnumPDU handles data on the enumeration channel.
func (h *Handler) ProcessEnumPDU(data []byte) {
	if len(data) < 2 {
		return
	}
	h.version = data[0]
	msgID := data[1]

	h.log.LogAttrs(context.Background(), slog.LevelDebug, "RDPECAM enum PDU",
		slog.Int("version", int(h.version)), slog.Int("msgId", int(msgID)))

	if msgID == msgSelectVersionResponse {
		h.handleSelectVersionResponse()
	}
}

// ProcessDevPDU handles data on a per-device channel identified by chID.
func (h *Handler) ProcessDevPDU(chID uint32, data []byte) {
	if len(data) < 2 {
		return
	}
	// version := data[0]
	msgID := data[1]

	h.log.LogAttrs(context.Background(), slog.LevelDebug, "RDPECAM dev PDU",
		slog.Int("chId", int(chID)), slog.Int("msgId", int(msgID)), slog.Int("len", len(data)))

	switch msgID {
	case msgActivateDeviceRequest:
		h.sendDevMsg(chID, newDeviceMessage(msgSuccessResponse))
	case msgDeactivateDeviceReq:
		h.handleDeactivate(chID)
	case msgStreamListRequest:
		h.handleStreamListRequest(chID)
	case msgMediaTypeListRequest:
		h.handleMediaTypeListRequest(chID)
	case msgCurrentMediaTypeReq:
		h.handleCurrentMediaTypeRequest(chID)
	case msgStartStreamsRequest:
		h.handleStartStreams(chID, data)
	case msgStopStreamsRequest:
		h.handleStopStreams(chID)
	case msgSampleRequest:
		h.handleSampleRequest(chID, data)
	case msgPropertyListRequest:
		h.sendDevMsg(chID, newDeviceMessage(msgPropertyListResponse))
	}
}

// EnumChannelOpened should be called when the enumeration DVC opens.
// It sends the SelectVersionRequest and device announcement.
func (h *Handler) EnumChannelOpened() {
	h.sendEnumMsg(msgSelectVersionRequest, nil)
}

// DevChannelOpened should be called when the per-device DVC opens.
func (h *Handler) DevChannelOpened(chID uint32) {
	h.log.LogAttrs(context.Background(), slog.LevelInfo, "RDPECAM device channel opened",
		slog.String("deviceId", h.deviceID), slog.Int("chId", int(chID)))
}

// --- Enumeration channel handlers ---

// handleSelectVersionResponse announces the virtual camera once the
// server has chosen a version.
func (h *Handler) handleSelectVersionResponse() {
	h.log.LogAttrs(context.Background(), slog.LevelInfo, "RDPECAM version negotiated",
		slog.Int("version", int(h.version)))

	// Send DeviceAddedNotification: DeviceName(UTF-16LE null-term) + VirtualChannelName(ASCII null-term)
	nameUTF16 := utf16.Encode([]rune(h.deviceName))
	nameBytes := make([]byte, (len(nameUTF16)+1)*2) // +1 for null terminator
	for i, c := range nameUTF16 {
		binary.LittleEndian.PutUint16(nameBytes[i*2:], c)
	}
	// null terminator already zero

	chanName := []byte(h.deviceID)
	chanName = append(chanName, 0) // null-terminate

	payload := make([]byte, len(nameBytes)+len(chanName))
	copy(payload, nameBytes)
	copy(payload[len(nameBytes):], chanName)

	h.sendEnumMsg(msgDeviceAddedNotify, payload)
	h.log.LogAttrs(context.Background(), slog.LevelInfo, "RDPECAM device added",
		slog.String("name", h.deviceName), slog.String("channelName", h.deviceID))
}

// --- Per-device channel handlers ---

// handleStreamListRequest offers one color capture stream.
func (h *Handler) handleStreamListRequest(chID uint32) {
	// One stream: Color capture, selected, not shared.
	// No count byte — server derives count from payload_length / 5.
	// StreamDescription: FrameSourceTypes(2) + StreamCategory(1) + Selected(1) + CanBeShared(1) = 5 bytes
	var payload [5]byte
	binary.LittleEndian.PutUint16(payload[0:], frameSourceColor)
	payload[2] = streamCategoryCapt
	payload[3] = 1 // Selected
	payload[4] = 0 // CanBeShared

	h.sendDevMsg(chID, newDeviceMessage(msgStreamListResponse, payload[:]))
}

// handleMediaTypeListRequest offers the current media type, the only
// one the camera has.
func (h *Handler) handleMediaTypeListRequest(chID uint32) {
	var buf [26]byte
	h.currentMedia.marshal(buf[:])
	h.sendDevMsg(chID, newDeviceMessage(msgMediaTypeListResponse, buf[:]))
}

// handleCurrentMediaTypeRequest reports the current media type.
func (h *Handler) handleCurrentMediaTypeRequest(chID uint32) {
	var buf [26]byte
	h.currentMedia.marshal(buf[:])
	h.sendDevMsg(chID, newDeviceMessage(msgCurrentMediaTypeResp, buf[:]))
}

// handleStartStreams takes the media type the server chose and asks
// the browser to start capturing.
func (h *Handler) handleStartStreams(chID uint32, data []byte) {
	// Format: [version(1)][msgId(1)][StreamIndex(1)][MediaTypeDescription(26)]
	// No N_Infos byte — count is payload_length / 27.
	if len(data) < 2+1+26 {
		h.sendDevMsg(chID, newDeviceMessage(msgSuccessResponse))
		return
	}
	// streamIdx := data[2]
	mt := unmarshalMediaType(data[3:29])
	h.mu.Lock()
	h.currentMedia = mt
	h.streaming = true
	h.streamChID = chID // remember which channel handles streaming
	h.mu.Unlock()

	fps := 30
	if mt.FPSDenom > 0 {
		fps = int(mt.FPSNum / mt.FPSDenom)
	}
	if fps <= 0 {
		fps = 30
	}

	h.log.LogAttrs(context.Background(), slog.LevelInfo, "RDPECAM start streams",
		slog.Int("width", int(mt.Width)), slog.Int("height", int(mt.Height)),
		slog.Int("fps", fps), slog.Int("format", int(mt.Format)))

	h.sendDevMsg(chID, newDeviceMessage(msgSuccessResponse))

	if h.onStartCapture != nil {
		h.onStartCapture(int(mt.Width), int(mt.Height), fps)
	}
}

// handleStopStreams drops queued frames and asks the browser to stop
// capturing.
func (h *Handler) handleStopStreams(chID uint32) {
	h.mu.Lock()
	h.streaming = false
	h.mu.Unlock()
	h.dropQueuedFrames()

	h.log.LogAttrs(context.Background(), slog.LevelInfo, "RDPECAM stop streams")
	h.sendDevMsg(chID, newDeviceMessage(msgSuccessResponse))

	if h.onStopCapture != nil {
		h.onStopCapture()
	}
}

// dropQueuedFrames returns the frames no request has taken to the pool.
func (h *Handler) dropQueuedFrames() {
	for {
		select {
		case msg := <-h.sampleCh:
			sendBufPool.Put(msg)
		default:
			return
		}
	}
}

// handleDeactivate stops streaming when the server deactivates the
// device.
func (h *Handler) handleDeactivate(chID uint32) {
	h.handleStopStreams(chID)
}

// handleSampleRequest pairs one request with the next available frame.
func (h *Handler) handleSampleRequest(chID uint32, data []byte) {
	streamIdx := byte(0)
	if len(data) >= 3 {
		streamIdx = data[2]
	}

	// Wait for the next camera frame from the browser. The server expects
	// a SampleResponse (not an error) — sending SampleErrorResponse causes
	// the server to stop requesting samples entirely.
	// Run in a goroutine so we don't block the DVC receive loop.
	h.mu.Lock()
	w := h.devWaiters[chID]
	if w == nil {
		h.mu.Unlock()
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "RDPECAM sample request on a closed channel", slog.Int("chId", int(chID)))
		return
	}
	w.wg.Add(1)
	h.mu.Unlock()
	select {
	case h.pending <- struct{}{}:
	default:
		w.wg.Done()
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "RDPECAM dropped a sample request: too many waiting",
			slog.Int("limit", maxPendingSamples))
		return
	}
	go func() {
		defer w.wg.Done()
		defer func() { <-h.pending }()
		select {
		case msg := <-h.sampleCh:
			msg.data[2] = streamIdx
			h.sendDevMsg(chID, msg)
		case <-w.cancel:
		case <-h.done:
		}
	}()
}

// Stop halts streaming, unblocks pending goroutines, and cleans up.
func (h *Handler) Stop() {
	h.doneOnce.Do(func() { close(h.done) })

	h.mu.Lock()
	wasStreaming := h.streaming
	h.streaming = false
	clear(h.devSendFns)
	clear(h.devWaiters)
	h.mu.Unlock()

	if wasStreaming && h.onStopCapture != nil {
		h.onStopCapture()
	}
}

// --- Send helpers ---

// sendEnumMsg sends a message on the enumeration channel.
func (h *Handler) sendEnumMsg(msgID byte, payload []byte) {
	buf := make([]byte, 2+len(payload))
	buf[0] = protoVersion
	buf[1] = msgID
	copy(buf[2:], payload)
	if h.enumSendFn != nil {
		if err := h.enumSendFn(buf); err != nil {
			h.log.LogAttrs(context.Background(), slog.LevelError, "RDPECAM enum send error",
				slog.Any("err", err))
		}
	}
}

// deviceMessage owns the encoded bytes of one device channel response.
type deviceMessage struct {
	data []byte
}

// sendBufPool recycles messages after delivery or a dropped frame.
var sendBufPool = sync.Pool{New: func() any {
	return &deviceMessage{data: make([]byte, 0, 256)}
}}

// newDeviceMessage copies the header and payload into one pooled buffer.
func newDeviceMessage(msgID byte, parts ...[]byte) *deviceMessage {
	msg, ok := sendBufPool.Get().(*deviceMessage)
	if !ok {
		// The pool only holds messages; New makes one when it is empty.
		msg = new(deviceMessage)
	}
	msg.data = append(msg.data[:0], protoVersion, msgID)
	for _, part := range parts {
		msg.data = append(msg.data, part...)
	}
	return msg
}

// sendDevMsg holds the message until the send callback returns.
func (h *Handler) sendDevMsg(chID uint32, msg *deviceMessage) {
	h.log.LogAttrs(context.Background(), slog.LevelDebug, "RDPECAM dev send",
		slog.Int("chId", int(chID)), slog.Int("msgId", int(msg.data[1])), slog.Int("len", len(msg.data)))
	h.mu.Lock()
	fn := h.devSendFns[chID]
	h.mu.Unlock()
	if fn != nil {
		if err := fn(msg.data); err != nil {
			h.log.LogAttrs(context.Background(), slog.LevelError, "RDPECAM dev send error",
				slog.Any("err", err))
		}
	}
	sendBufPool.Put(msg)
}
