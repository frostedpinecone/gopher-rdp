package urbdrc

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"time"
)

// TS_URB function codes (MS-RDPEUSB 2.2.10).
const (
	tsURBSelectConfiguration            uint16 = 0x0000
	tsURBSelectInterface                uint16 = 0x0001
	tsURBPipeRequest                    uint16 = 0x0002
	tsURBGetCurrentFrameNumber          uint16 = 0x0007
	tsURBControlTransfer                uint16 = 0x0008
	tsURBBulkOrInterruptTransfer        uint16 = 0x0009
	tsURBIsochTransfer                  uint16 = 0x000A
	tsURBGetDescriptorFromDevice        uint16 = 0x000B
	tsURBSetDescriptorToDevice          uint16 = 0x000C
	tsURBSetFeatureToDevice             uint16 = 0x000D
	tsURBSetFeatureToInterface          uint16 = 0x000E
	tsURBSetFeatureToEndpoint           uint16 = 0x000F
	tsURBClearFeatureToDevice           uint16 = 0x0010
	tsURBClearFeatureToInterface        uint16 = 0x0011
	tsURBClearFeatureToEndpoint         uint16 = 0x0012
	tsURBGetStatusFromDevice            uint16 = 0x0013
	tsURBGetStatusFromInterface         uint16 = 0x0014
	tsURBGetStatusFromEndpoint          uint16 = 0x0015
	tsURBVendorDevice                   uint16 = 0x0017
	tsURBVendorInterface                uint16 = 0x0018
	tsURBVendorEndpoint                 uint16 = 0x0019
	tsURBClassDevice                    uint16 = 0x001A
	tsURBClassInterface                 uint16 = 0x001B
	tsURBClassEndpoint                  uint16 = 0x001C
	tsURBSyncResetPipeAndClearStall     uint16 = 0x001E
	tsURBClassOther                     uint16 = 0x001F
	tsURBVendorOther                    uint16 = 0x0020
	tsURBGetStatusFromOther             uint16 = 0x0021
	tsURBClearFeatureToOther            uint16 = 0x0022
	tsURBSetFeatureToOther              uint16 = 0x0023
	tsURBGetDescriptorFromEndpoint      uint16 = 0x0024
	tsURBSetDescriptorToEndpoint        uint16 = 0x0025
	tsURBControlGetConfigurationRequest uint16 = 0x0026
	tsURBControlGetInterfaceRequest     uint16 = 0x0027
	tsURBGetDescriptorFromInterface     uint16 = 0x0028
	tsURBSetDescriptorToInterface       uint16 = 0x0029
	tsURBGetOSFeatureDescriptorRequest  uint16 = 0x002A
	tsURBSyncResetPipe                  uint16 = 0x0030
	tsURBSyncClearStall                 uint16 = 0x0031
	tsURBControlTransferEX              uint16 = 0x0032
)

// USBD status codes (MS-RDPEUSB 2.2.10.1.1).
const (
	usbdStatusSuccess          uint32 = 0x00000000
	usbdStatusPending          uint32 = 0x40000000
	usbdStatusCanceled         uint32 = 0xC0010000
	usbdStatusStallPID         uint32 = 0xC0000004
	usbdStatusDevNotResponding uint32 = 0xC0000005
	usbdStatusNotSupported     uint32 = 0xC0000E00
	usbdStatusInvalidURBFunc   uint32 = 0x80000200
	usbdStatusInvalidParameter uint32 = 0x80000300
	usbdStatusRequestFailed    uint32 = 0x80000500
)

// USB transfer flags.
const (
	usbdTransferDirection    uint32 = 0x00000001 // 1=IN (device→host)
	usbdShortTransferOK      uint32 = 0x00000002
	usbdStartIsoTransferASAP uint32 = 0x00000004
	usbdDefaultPipeTransfer  uint32 = 0x00000008
)

// USB standard request codes.
const (
	usbRequestGetStatus        uint8 = 0x00
	usbRequestClearFeature     uint8 = 0x01
	usbRequestSetFeature       uint8 = 0x03
	usbRequestGetDescriptor    uint8 = 0x06
	usbRequestSetDescriptor    uint8 = 0x07
	usbRequestGetConfiguration uint8 = 0x08
	usbRequestGetInterface     uint8 = 0x0A
)

// Pipe operations.
const (
	pipeCancel = 0
	pipeReset  = 1
)

// Transfer limits and timeouts.
const (
	// maxControlTransfer is the most a control transfer can move: USB
	// gives its length in the 16-bit wLength.
	maxControlTransfer = math.MaxUint16
	// maxBulkTransfer is the MaximumTransferSize the client advertises
	// for every pipe.
	maxBulkTransfer = 4 << 20
	// isochResultHeader is the size of a TS_URB_ISOCH_TRANSFER_RESULT
	// before its packet descriptors.
	isochResultHeader = 20
	// isoPacketSize is the size of a USBD_ISO_PACKET_DESCRIPTOR.
	isoPacketSize = 12
	// maxIsochPackets is the most packets whose result still fits the
	// 16-bit size of a TS_URB_RESULT_HEADER.
	maxIsochPackets = (math.MaxUint16 - isochResultHeader) / isoPacketSize
	// controlTimeout is a control transfer's timeout, in milliseconds,
	// when the request gives none.
	controlTimeout = 2000
	// bulkTimeout is the timeout of bulk and interrupt transfers.
	bulkTimeout = 10000
	// isochTimeout is the timeout of isochronous transfers.
	isochTimeout = 5000
)

// urbRequest is the TS_URB of a TRANSFER_IN_REQUEST or
// TRANSFER_OUT_REQUEST (MS-RDPEUSB 2.2.6.7 and 2.2.6.8) with what its
// handler needs to answer it.
type urbRequest struct {
	channelID uint32
	messageID uint32
	requestID uint32
	ds        *deviceState
	noAck     bool   // the server wants no completion
	in        bool   // a TRANSFER_IN_REQUEST
	function  uint16 // the TS_URB function
	// fields are the TS_URB after its 8-byte TS_URB_HEADER.
	fields []byte
	// outputSize is OutputBufferSize: the most bytes an IN request may
	// return, or the size of an OUT request's data.
	outputSize uint32
	// output is an OUT request's OutputBuffer.
	output []byte
	// malformed marks a request without OutputBufferSize, or whose
	// OutputBufferSize runs past its data.
	malformed bool
}

// parseTransferRequest reads a transfer request after its shared
// header: CbTsUrb, the TS_URB, OutputBufferSize and an OUT request's
// OutputBuffer, which follows OutputBufferSize rather than including
// it. It returns false when CbTsUrb does not describe the data.
func parseTransferRequest(body []byte, in bool) (urbRequest, bool) {
	r := urbRequest{in: in}
	if len(body) < 4 {
		return r, false
	}
	cb := binary.LittleEndian.Uint32(body)
	// Compare in 64 bits: on 32-bit builds an int holds no CbTsUrb from
	// 2^31 up.
	if cb < 8 || int64(cb) > int64(len(body)-4) {
		return r, false
	}
	urb, rest := body[4:4+cb], body[4+cb:]
	r.function = binary.LittleEndian.Uint16(urb[2:4])
	requestField := binary.LittleEndian.Uint32(urb[4:8])
	r.noAck, r.requestID = requestField&0x80000000 != 0, requestField&0x7FFFFFFF
	r.fields = urb[8:]
	if len(rest) < 4 {
		r.malformed = true
		return r, true
	}
	r.outputSize = binary.LittleEndian.Uint32(rest)
	data := rest[4:]
	switch {
	case in: // An IN request carries no data.
	case int64(r.outputSize) > int64(len(data)):
		r.malformed = true
	default:
		r.output = data[:r.outputSize]
	}
	return r, true
}

// urbHandlers answers each TS_URB function the client supports
// (MS-RDPEUSB 2.2.9).
var urbHandlers = map[uint16]func(*Handler, *urbRequest){
	tsURBSelectConfiguration:            (*Handler).urbSelectConfiguration,
	tsURBSelectInterface:                (*Handler).urbSelectInterface,
	tsURBPipeRequest:                    pipeRequest(pipeCancel),
	tsURBGetCurrentFrameNumber:          (*Handler).urbGetCurrentFrameNumber,
	tsURBControlTransfer:                controlTransfer(false),
	tsURBControlTransferEX:              controlTransfer(true),
	tsURBBulkOrInterruptTransfer:        (*Handler).urbBulkOrInterruptTransfer,
	tsURBIsochTransfer:                  (*Handler).urbIsochTransfer,
	tsURBGetDescriptorFromDevice:        descriptorRequest(0x00, true),
	tsURBSetDescriptorToDevice:          descriptorRequest(0x00, false),
	tsURBGetDescriptorFromInterface:     descriptorRequest(0x01, true),
	tsURBSetDescriptorToInterface:       descriptorRequest(0x01, false),
	tsURBGetDescriptorFromEndpoint:      descriptorRequest(0x02, true),
	tsURBSetDescriptorToEndpoint:        descriptorRequest(0x02, false),
	tsURBSetFeatureToDevice:             featureRequest(0x00, false),
	tsURBSetFeatureToInterface:          featureRequest(0x01, false),
	tsURBSetFeatureToEndpoint:           featureRequest(0x02, false),
	tsURBSetFeatureToOther:              featureRequest(0x03, false),
	tsURBClearFeatureToDevice:           featureRequest(0x00, true),
	tsURBClearFeatureToInterface:        featureRequest(0x01, true),
	tsURBClearFeatureToEndpoint:         featureRequest(0x02, true),
	tsURBClearFeatureToOther:            featureRequest(0x03, true),
	tsURBGetStatusFromDevice:            statusRequest(0x00),
	tsURBGetStatusFromInterface:         statusRequest(0x01),
	tsURBGetStatusFromEndpoint:          statusRequest(0x02),
	tsURBGetStatusFromOther:             statusRequest(0x03),
	tsURBVendorDevice:                   vendorOrClassRequest(true, 0x00),
	tsURBVendorInterface:                vendorOrClassRequest(true, 0x01),
	tsURBVendorEndpoint:                 vendorOrClassRequest(true, 0x02),
	tsURBVendorOther:                    vendorOrClassRequest(true, 0x03),
	tsURBClassDevice:                    vendorOrClassRequest(false, 0x00),
	tsURBClassInterface:                 vendorOrClassRequest(false, 0x01),
	tsURBClassEndpoint:                  vendorOrClassRequest(false, 0x02),
	tsURBClassOther:                     vendorOrClassRequest(false, 0x03),
	tsURBSyncResetPipeAndClearStall:     pipeRequest(pipeReset),
	tsURBSyncResetPipe:                  pipeRequest(pipeReset),
	tsURBSyncClearStall:                 pipeRequest(pipeReset),
	tsURBControlGetConfigurationRequest: (*Handler).urbControlGetConfigurationRequest,
	tsURBControlGetInterfaceRequest:     (*Handler).urbControlGetInterfaceRequest,
	tsURBGetOSFeatureDescriptorRequest:  (*Handler).urbOSFeatureDescriptorRequest,
}

// handleTransferRequest dispatches TRANSFER_IN_REQUEST /
// TRANSFER_OUT_REQUEST.
func (h *Handler) handleTransferRequest(channelID uint32, ds *deviceState, messageID uint32, body []byte, isIn bool) {
	r, ok := parseTransferRequest(body, isIn)
	if !ok {
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "malformed transfer request", slog.Int("bodyLen", len(body)))
		return
	}
	r.channelID, r.ds, r.messageID = channelID, ds, messageID
	h.log.LogAttrs(context.Background(), slog.LevelDebug, "URB transfer",
		slog.String("function", fmt.Sprintf("%04x", r.function)),
		slog.Int("requestId", int(r.requestID)),
		slog.Bool("noAck", r.noAck),
		slog.Bool("in", r.in),
		slog.Int("fieldsLen", len(r.fields)),
		slog.Int("outputLen", len(r.output)))
	if r.malformed {
		h.sendURBResult(&r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	handle, ok := urbHandlers[r.function]
	if !ok {
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "unsupported URB function",
			slog.String("function", fmt.Sprintf("%04x", r.function)))
		h.sendURBResult(&r, usbdStatusInvalidURBFunc, nil, nil)
		return
	}
	handle(h, &r)
}

// --- URB handlers ---

// pipeRequest returns the handler of a pipe cancel or reset request.
func pipeRequest(op int) func(*Handler, *urbRequest) {
	return func(h *Handler, r *urbRequest) { h.urbPipeRequest(r, op) }
}

// controlTransfer returns the handler of TS_URB_CONTROL_TRANSFER, or
// with ex of TS_URB_CONTROL_TRANSFER_EX.
func controlTransfer(ex bool) func(*Handler, *urbRequest) {
	return func(h *Handler, r *urbRequest) { h.urbControlTransfer(r, ex) }
}

// descriptorRequest returns the handler of a GET or SET descriptor
// request to recipient.
func descriptorRequest(recipient uint8, get bool) func(*Handler, *urbRequest) {
	return func(h *Handler, r *urbRequest) { h.urbControlDescriptorRequest(r, recipient, get) }
}

// featureRequest returns the handler of a SET or CLEAR feature request
// to recipient.
func featureRequest(recipient uint8, isClear bool) func(*Handler, *urbRequest) {
	return func(h *Handler, r *urbRequest) { h.urbControlFeatureRequest(r, recipient, isClear) }
}

// statusRequest returns the handler of a GET_STATUS request to
// recipient.
func statusRequest(recipient uint8) func(*Handler, *urbRequest) {
	return func(h *Handler, r *urbRequest) { h.urbControlGetStatusRequest(r, recipient) }
}

// vendorOrClassRequest returns the handler of a vendor or class request
// to recipient.
func vendorOrClassRequest(vendor bool, recipient uint8) func(*Handler, *urbRequest) {
	return func(h *Handler, r *urbRequest) { h.urbControlVendorOrClassRequest(r, vendor, recipient) }
}

// urbSelectConfiguration selects the configuration the server chose and
// answers with its interfaces and pipes as the backend completes them.
func (h *Handler) urbSelectConfiguration(r *urbRequest) {
	if !r.in || len(r.fields) < 8 {
		h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	result := make([]byte, 8) // no configuration: zero handle and interfaces
	status := usbdStatusSuccess
	if r.fields[0] != 0 { // ConfigurationDescriptorIsValid
		cfg, _ := ReadMSUSBConfig(r.fields[8:], binary.LittleEndian.Uint32(r.fields[4:8]))
		// The result's 16-bit size must hold every interface.
		if cfg == nil || !configFits(cfg) {
			h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
			return
		}
		if err := r.ds.dev.SelectConfiguration(cfg.BConfigurationValue); err != nil {
			h.log.LogAttrs(context.Background(), slog.LevelError, "SelectConfiguration failed",
				slog.Any("err", err))
			status = usbdStatusRequestFailed
		}
		cfg = r.ds.dev.CompleteConfig(cfg)
		if !configFits(cfg) {
			h.sendURBResult(r, usbdStatusRequestFailed, nil, nil)
			return
		}
		h.logConfig(cfg)
		result = WriteMSUSBConfig(cfg)
	}
	h.sendURBResult(r, status, result, nil)
}

// logConfig logs a completed configuration for diagnostics.
func (h *Handler) logConfig(cfg *MSUSBConfig) {
	ctx := context.Background()
	if !h.log.Enabled(ctx, slog.LevelDebug) {
		return
	}
	h.log.LogAttrs(ctx, slog.LevelDebug, "SELECT_CONFIGURATION result",
		slog.String("configHandle", fmt.Sprintf("%08x", cfg.ConfigurationHandle)),
		slog.Int("numInterfaces", int(cfg.NumInterfaces)),
		slog.Int("bConfigValue", int(cfg.BConfigurationValue)))
	for i, ifc := range cfg.Interfaces {
		h.log.LogAttrs(ctx, slog.LevelDebug, "  interface",
			slog.Int("idx", i),
			slog.Int("ifNum", int(ifc.InterfaceNumber)),
			slog.Int("alt", int(ifc.AlternateSetting)),
			slog.String("class", fmt.Sprintf("%02x/%02x/%02x", ifc.BInterfaceClass, ifc.BInterfaceSubClass, ifc.BInterfaceProtocol)),
			slog.String("ifHandle", fmt.Sprintf("%08x", ifc.InterfaceHandle)),
			slog.Int("pipes", len(ifc.Pipes)))
		for j, p := range ifc.Pipes {
			h.log.LogAttrs(ctx, slog.LevelDebug, "    pipe",
				slog.Int("idx", j),
				slog.String("ep", fmt.Sprintf("%02x", p.BEndpointAddress)),
				slog.Int("type", int(p.PipeType)),
				slog.String("handle", fmt.Sprintf("%08x", p.PipeHandle)),
				slog.Int("maxPkt", int(p.MaximumPacketSize)),
				slog.Int("maxXfer", int(p.MaximumTransferSize)))
		}
	}
}

// urbSelectInterface selects an alternate setting and answers with the
// interface as the active configuration describes it.
func (h *Handler) urbSelectInterface(r *urbRequest) {
	if len(r.fields) < 4 {
		h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	// After the ConfigurationHandle.
	iface, _ := readMSUSBInterface(r.fields[4:])
	if iface == nil {
		h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	status := usbdStatusSuccess
	if err := r.ds.dev.SelectInterface(iface.InterfaceNumber, iface.AlternateSetting); err != nil {
		h.log.LogAttrs(context.Background(), slog.LevelError, "SelectInterface failed",
			slog.Any("err", err))
		status = usbdStatusRequestFailed
	}
	fillInterface(iface, r.ds.dev.GetActiveConfig())
	if len(iface.Pipes) > maxPipes {
		h.sendURBResult(r, usbdStatusRequestFailed, nil, nil)
		return
	}
	h.sendURBResult(r, status, WriteMSUSBInterfaceResult(iface), nil)
}

// fillInterface copies the handle, class and pipes of iface from the
// same interface in the active configuration.
func fillInterface(iface *MSUSBInterface, active *MSUSBConfig) {
	ai := findInterface(active, iface.InterfaceNumber)
	if ai == nil {
		return
	}
	iface.InterfaceHandle = ai.InterfaceHandle
	iface.BInterfaceClass = ai.BInterfaceClass
	iface.BInterfaceSubClass = ai.BInterfaceSubClass
	iface.BInterfaceProtocol = ai.BInterfaceProtocol
	iface.Pipes = ai.Pipes
	iface.NumberOfPipes = ai.NumberOfPipes
}

// findInterface returns the first interface of cfg with the given
// number, or nil when cfg is nil or has none.
func findInterface(cfg *MSUSBConfig, number uint8) *MSUSBInterface {
	if cfg == nil {
		return nil
	}
	for _, iface := range cfg.Interfaces {
		if iface.InterfaceNumber == number {
			return iface
		}
	}
	return nil
}

// urbControlTransfer runs a TS_URB_CONTROL_TRANSFER, or with ex a
// TS_URB_CONTROL_TRANSFER_EX, which adds a timeout before the setup
// packet.
func (h *Handler) urbControlTransfer(r *urbRequest, ex bool) {
	setupAt := 8 // after PipeHandle and TransferFlags
	if ex {
		setupAt = 12
	}
	if len(r.fields) < setupAt+8 {
		h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	timeout := uint32(0)
	if ex {
		timeout = binary.LittleEndian.Uint32(r.fields[8:12])
	}
	if timeout == 0 {
		timeout = controlTimeout
	}
	setup := r.fields[setupAt : setupAt+8]
	value, index := binary.LittleEndian.Uint16(setup[2:4]), binary.LittleEndian.Uint16(setup[4:6])
	if binary.LittleEndian.Uint32(r.fields[4:8])&usbdTransferDirection != 0 {
		h.controlIn(r, setup[0], setup[1], value, index, timeout)
	} else {
		h.controlOut(r, setup[0], setup[1], value, index, timeout)
	}
}

// controlIn runs an IN control transfer of up to OutputBufferSize bytes,
// at most the 65535 that wLength can ask for, and answers with what the
// device returned.
func (h *Handler) controlIn(r *urbRequest, bm, request uint8, value, index uint16, timeout uint32) {
	if r.outputSize > maxControlTransfer {
		h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	buf := make([]byte, r.outputSize)
	n, status := r.ds.dev.ControlTransfer(bm, request, value, index, buf, timeout)
	h.sendURBResult(r, status, nil, buf[:min(max(n, 0), len(buf))])
}

// controlOut runs an OUT control transfer with the request's data and
// answers without data.
func (h *Handler) controlOut(r *urbRequest, bm, request uint8, value, index uint16, timeout uint32) {
	if len(r.output) > maxControlTransfer {
		h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	_, status := r.ds.dev.ControlTransfer(bm, request, value, index, r.output, timeout)
	h.sendURBResult(r, status, nil, nil)
}

// urbBulkOrInterruptTransfer runs a bulk or interrupt transfer of at
// most the advertised MaximumTransferSize in a goroutine, so that slow
// devices do not block the receive loop.
func (h *Handler) urbBulkOrInterruptTransfer(r *urbRequest) {
	if len(r.fields) < 8 {
		h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	endpoint := uint8(binary.LittleEndian.Uint32(r.fields[0:4]) & 0xFF)
	in := binary.LittleEndian.Uint32(r.fields[4:8])&usbdTransferDirection != 0
	var data []byte
	switch {
	case in && r.outputSize <= maxBulkTransfer:
		data = make([]byte, r.outputSize)
	case !in && len(r.output) <= maxBulkTransfer:
		// Copy: the caller can reuse the message once this returns.
		data = slices.Clone(r.output)
	default:
		h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	// The semaphore bounds the transfers in flight.
	select {
	case h.transferSem <- struct{}{}:
	default:
		h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	go func() {
		defer func() { <-h.transferSem }()
		n, status := r.ds.dev.BulkOrInterruptTransfer(endpoint, data, bulkTimeout)
		if !in {
			n = 0 // an OUT transfer's completion carries no data
		}
		h.sendURBResult(r, status, nil, data[:min(max(n, 0), len(data))])
	}()
}

// urbIsochTransfer runs an isochronous transfer. Its packet count is
// bounded by the descriptors present and by the result's 16-bit size
// before anything is reserved for it.
func (h *Handler) urbIsochTransfer(r *urbRequest) {
	if len(r.fields) < 20 {
		h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	endpoint := uint8(binary.LittleEndian.Uint32(r.fields[0:4]) & 0xFF)
	flags := binary.LittleEndian.Uint32(r.fields[4:8])
	startFrame := binary.LittleEndian.Uint32(r.fields[8:12])
	count := binary.LittleEndian.Uint32(r.fields[12:16])
	// ErrorCount at [16:20] belongs to the result.
	descriptors := r.fields[20:]
	if count > maxIsochPackets || uint64(count)*isoPacketSize > uint64(len(descriptors)) {
		h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	packets := make([]IsochPacket, count)
	for i := range packets {
		d := descriptors[i*isoPacketSize:]
		packets[i] = IsochPacket{
			Offset: binary.LittleEndian.Uint32(d[0:4]),
			Length: binary.LittleEndian.Uint32(d[4:8]),
			Status: binary.LittleEndian.Uint32(d[8:12]),
		}
	}
	results, outData, status := r.ds.dev.IsochTransfer(endpoint, flags, startFrame, packets, r.output, isochTimeout)
	h.sendIsochResult(r, status, startFrame, results, outData)
}

// urbPipeRequest cancels the transfers on a pipe or resets it.
func (h *Handler) urbPipeRequest(r *urbRequest, op int) {
	if len(r.fields) < 4 {
		h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	pipeHandle := binary.LittleEndian.Uint32(r.fields[0:4])
	switch op {
	case pipeCancel:
		r.ds.dev.CancelTransfer(0) // cancel all on this pipe
	case pipeReset:
		if err := r.ds.dev.ClearHalt(uint8(pipeHandle & 0xFF)); err != nil {
			h.log.LogAttrs(context.Background(), slog.LevelWarn, "ClearHalt failed",
				slog.Any("err", err))
		}
	}
	h.sendURBResult(r, usbdStatusSuccess, nil, nil)
}

// urbGetCurrentFrameNumber answers with the current frame number.
func (h *Handler) urbGetCurrentFrameNumber(r *urbRequest) {
	h.sendURBResult(r, usbdStatusSuccess, binary.LittleEndian.AppendUint32(nil, frameNumber()), nil)
}

// frameNumber returns the current time in milliseconds as a 32-bit
// frame number, which wraps like a USB frame counter.
func frameNumber() uint32 {
	return uint32(time.Now().UnixMilli() & math.MaxUint32)
}

// urbControlDescriptorRequest gets a descriptor from recipient, or with
// get false sets one.
func (h *Handler) urbControlDescriptorRequest(r *urbRequest, recipient uint8, get bool) {
	if len(r.fields) < 4 {
		h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	value := uint16(r.fields[1])<<8 | uint16(r.fields[0]) // type and index
	langID := binary.LittleEndian.Uint16(r.fields[2:4])
	if get {
		h.controlIn(r, 0x80|recipient, usbRequestGetDescriptor, value, langID, controlTimeout)
		return
	}
	h.controlOut(r, recipient, usbRequestSetDescriptor, value, langID, controlTimeout)
}

// urbControlGetStatusRequest reads the status of recipient.
func (h *Handler) urbControlGetStatusRequest(r *urbRequest, recipient uint8) {
	if len(r.fields) < 4 {
		h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	index := binary.LittleEndian.Uint16(r.fields[0:2])
	h.controlIn(r, 0x80|recipient, usbRequestGetStatus, 0, index, controlTimeout)
}

// urbControlFeatureRequest sets or clears a feature of recipient.
func (h *Handler) urbControlFeatureRequest(r *urbRequest, recipient uint8, isClear bool) {
	if len(r.fields) < 4 {
		h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	selector := binary.LittleEndian.Uint16(r.fields[0:2])
	index := binary.LittleEndian.Uint16(r.fields[2:4])
	request := usbRequestSetFeature
	if isClear {
		request = usbRequestClearFeature
	}
	h.controlOut(r, recipient, request, selector, index, controlTimeout)
}

// urbControlVendorOrClassRequest runs a vendor or class request to
// recipient in the direction its TransferFlags give.
func (h *Handler) urbControlVendorOrClassRequest(r *urbRequest, vendor bool, recipient uint8) {
	if len(r.fields) < 12 {
		h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	// ReqTypeReservedBits at [4] and padding at [10:12] are ignored.
	request := r.fields[5]
	value := binary.LittleEndian.Uint16(r.fields[6:8])
	index := binary.LittleEndian.Uint16(r.fields[8:10])
	bm := uint8(0x01<<5) | recipient // Class
	if vendor {
		bm = uint8(0x02<<5) | recipient
	}
	if binary.LittleEndian.Uint32(r.fields[0:4])&usbdTransferDirection != 0 {
		h.controlIn(r, 0x80|bm, request, value, index, controlTimeout)
		return
	}
	h.controlOut(r, bm, request, value, index, controlTimeout)
}

// urbControlGetConfigurationRequest reads the device's configuration.
func (h *Handler) urbControlGetConfigurationRequest(r *urbRequest) {
	h.controlIn(r, 0x80, usbRequestGetConfiguration, 0, 0, controlTimeout) // IN, Standard, Device
}

// urbControlGetInterfaceRequest reads an interface's alternate setting.
func (h *Handler) urbControlGetInterfaceRequest(r *urbRequest) {
	if len(r.fields) < 4 {
		h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	interfaceNr := binary.LittleEndian.Uint16(r.fields[0:2])
	h.controlIn(r, 0x80|0x01, usbRequestGetInterface, 0, interfaceNr, controlTimeout) // IN, Standard, Interface
}

// urbOSFeatureDescriptorRequest reads a Microsoft OS feature descriptor.
// It sends bRequest 0x01 rather than the device's MS vendor code.
func (h *Handler) urbOSFeatureDescriptorRequest(r *urbRequest) {
	if len(r.fields) < 8 {
		h.sendURBResult(r, usbdStatusInvalidParameter, nil, nil)
		return
	}
	recipient := r.fields[0] & 0x1F
	interfaceNumber, pageIndex := r.fields[1], r.fields[2]
	featureIndex := binary.LittleEndian.Uint16(r.fields[3:5])
	// Padding at [5:8].
	bm := uint8(0x80) | (0x02 << 5) | recipient // IN, Vendor
	h.controlIn(r, bm, 0x01, uint16(interfaceNumber)<<8|uint16(pageIndex), featureIndex, controlTimeout)
}

// --- Completion message builders ---

// sendURBResult answers r with URB_COMPLETION carrying output, or with
// URB_COMPLETION_NO_DATA when there is none (MS-RDPEUSB 2.2.7.2 and
// 2.2.7.3). result is the TS_URB result after its TS_URB_RESULT_HEADER.
func (h *Handler) sendURBResult(r *urbRequest, status uint32, result, output []byte) {
	if r.noAck {
		return
	}
	resultSize := uint64(8 + len(result))
	outputSize := uint64(len(output))
	if resultSize > math.MaxUint16 || outputSize > math.MaxUint32 {
		// Callers bound both far below this.
		h.log.LogAttrs(context.Background(), slog.LevelError, "URB result too large",
			slog.Int("resultLen", len(result)), slog.Int("outputLen", len(output)))
		h.sendURBResult(r, usbdStatusRequestFailed, nil, nil)
		return
	}
	fn := urbCompletionFn
	if len(output) == 0 {
		fn = urbCompletionNoDataFn
	}
	buf := make([]byte, 0, 28+len(result)+8+len(output))
	buf = binary.LittleEndian.AppendUint32(buf, streamIDProxy|r.ds.reqCompletion)
	buf = binary.LittleEndian.AppendUint32(buf, r.messageID)
	buf = binary.LittleEndian.AppendUint32(buf, fn)
	buf = binary.LittleEndian.AppendUint32(buf, r.requestID)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(resultSize)) // CbTsUrbResult
	// TS_URB_RESULT_HEADER: Size, Padding, UsbdStatus.
	buf = binary.LittleEndian.AppendUint16(buf, uint16(resultSize))
	buf = binary.LittleEndian.AppendUint16(buf, 0)
	buf = binary.LittleEndian.AppendUint32(buf, status)
	buf = append(buf, result...)
	buf = binary.LittleEndian.AppendUint32(buf, 0) // HResult
	buf = binary.LittleEndian.AppendUint32(buf, uint32(outputSize))
	buf = append(buf, output...)

	h.log.LogAttrs(context.Background(), slog.LevelDebug, "sending URB completion",
		slog.Int("requestId", int(r.requestID)),
		slog.String("usbdStatus", fmt.Sprintf("%08x", status)),
		slog.Int("resultLen", len(result)),
		slog.Int("outputLen", len(output)))
	if err := h.dvcSend(r.channelID, buf); err != nil {
		h.log.LogAttrs(context.Background(), slog.LevelError, "failed to send URB completion",
			slog.Any("err", err))
	}
}

// sendIsochResult answers an isochronous transfer with a
// TS_URB_ISOCH_TRANSFER_RESULT (MS-RDPEUSB 2.2.10.5): StartFrame,
// NumberOfPackets and ErrorCount, then each packet's Offset, Length and
// Status, whatever the status of the whole transfer.
func (h *Handler) sendIsochResult(r *urbRequest, status, startFrame uint32, results []IsochPacketResult, outData []byte) {
	count := uint64(len(results))
	if count > maxIsochPackets {
		// The backend answered more packets than the request had.
		h.sendURBResult(r, usbdStatusRequestFailed, nil, nil)
		return
	}
	errCount := uint32(0)
	for _, res := range results {
		if res.Status != usbdStatusSuccess {
			errCount++
		}
	}
	result := make([]byte, 0, 12+isoPacketSize*len(results))
	result = binary.LittleEndian.AppendUint32(result, startFrame)
	result = binary.LittleEndian.AppendUint32(result, uint32(count))
	result = binary.LittleEndian.AppendUint32(result, errCount)
	for _, res := range results {
		result = binary.LittleEndian.AppendUint32(result, res.Offset)
		result = binary.LittleEndian.AppendUint32(result, res.Length)
		result = binary.LittleEndian.AppendUint32(result, res.Status)
	}
	h.sendURBResult(r, status, result, outData)
}
