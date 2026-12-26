// Package cliprdr implements the MS-RDPECLIP (Remote Desktop Protocol:
// Clipboard Virtual Channel Extension) for bidirectional clipboard
// support over the "cliprdr" static virtual channel.
//
// Supports CF_UNICODETEXT (format ID 13), CF_DIB (format ID 8) and
// optional local file offers over the file stream protocol.
package cliprdr

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/frostedpinecone/gopher-rdp/util"
)

// ErrClosed is returned by WaitFormatList when the handler is closed.
var ErrClosed = errors.New("cliprdr: handler closed")

// PDU message types (MS-RDPECLIP 2.2.1).
const (
	CBMonitorReady         uint16 = 0x0001
	CBFormatList           uint16 = 0x0002
	CBFormatListResponse   uint16 = 0x0003
	CBFormatDataRequest    uint16 = 0x0004
	CBFormatDataResponse   uint16 = 0x0005
	CBTempDirectory        uint16 = 0x0006
	CBClipCaps             uint16 = 0x0007
	CBFileContentsRequest  uint16 = 0x0008
	CBFileContentsResponse uint16 = 0x0009
	CBLockClipData         uint16 = 0x000A
	CBUnlockClipData       uint16 = 0x000B
)

// PDU flags.
const (
	CBResponseOK   uint16 = 0x0001
	CBResponseFail uint16 = 0x0002
)

// Capability set constants (MS-RDPECLIP 2.2.2.2.1).
const (
	CBCapsGeneral            uint16 = 0x0001
	CBCapsVersion2           uint32 = 0x00000002
	CBUseLongFormatNames     uint32 = 0x00000002
	CBStreamFileclipEnabled  uint32 = 0x00000004
	CBFileclipNoFilePaths    uint32 = 0x00000008
	CBCanLockClipData        uint32 = 0x00000010
	CBHugeFileSupportEnabled uint32 = 0x00000020
)

// Standard clipboard format IDs (MS-RDPECLIP 2.2.3.1).
const (
	CFDIB         uint32 = 8
	CFUnicodeText uint32 = 13
)

// pduHeaderSize covers the type, flags and payload length.
const pduHeaderSize = 8

// shortFormatEntrySize includes a format ID and its 32-byte name.
const shortFormatEntrySize = 36

// FormatListEntry represents one clipboard format in a CB_FORMAT_LIST PDU.
type FormatListEntry struct {
	FormatID   uint32
	FormatName string
}

// encodePDU builds a cliprdr PDU: 8-byte header + payload.
func encodePDU(msgType, msgFlags uint16, payload []byte) []byte {
	// Both the channel length and the allocation include this header.
	n := len(payload)
	if n > math.MaxInt-pduHeaderSize || int64(n) > math.MaxUint32-pduHeaderSize {
		return nil
	}
	buf := make([]byte, pduHeaderSize+n)
	binary.LittleEndian.PutUint16(buf[0:2], msgType)
	binary.LittleEndian.PutUint16(buf[2:4], msgFlags)
	binary.LittleEndian.PutUint32(buf[4:8], uint32(n))
	copy(buf[pduHeaderSize:], payload)
	return buf
}

// decodePDU parses a cliprdr PDU header and returns the payload slice.
func decodePDU(data []byte) (msgType, msgFlags uint16, payload []byte, err error) {
	if len(data) < pduHeaderSize {
		return 0, 0, nil, fmt.Errorf("cliprdr: PDU too short (%d bytes)", len(data))
	}
	msgType = binary.LittleEndian.Uint16(data[0:2])
	msgFlags = binary.LittleEndian.Uint16(data[2:4])
	dataLen := binary.LittleEndian.Uint32(data[4:8])
	// Clamp to the available bytes before indexing, even on 32-bit hosts.
	payload = data[pduHeaderSize:]
	if uint64(dataLen) < uint64(len(payload)) {
		payload = payload[:dataLen]
	}
	return msgType, msgFlags, payload, nil
}

// encodeCapsPDU builds the version 2 general capability set.
func encodeCapsPDU(flags uint32) []byte {
	var payload [16]byte
	binary.LittleEndian.PutUint16(payload[0:2], 1) // cCapabilitiesSets
	// payload[2:4] = pad (zero)
	binary.LittleEndian.PutUint16(payload[4:6], CBCapsGeneral) // capType
	binary.LittleEndian.PutUint16(payload[6:8], 12)            // length (capType+length+version+flags)
	binary.LittleEndian.PutUint32(payload[8:12], CBCapsVersion2)
	binary.LittleEndian.PutUint32(payload[12:16], flags)
	return encodePDU(CBClipCaps, 0, payload[:])
}

// decodeCapsPDU parses the payload of a CB_CLIP_CAPS PDU.
func decodeCapsPDU(payload []byte) (version, flags uint32, err error) {
	if len(payload) < 16 {
		return 0, 0, fmt.Errorf("cliprdr: caps payload too short (%d bytes)", len(payload))
	}
	version = binary.LittleEndian.Uint32(payload[8:12])
	flags = binary.LittleEndian.Uint32(payload[12:16])
	return version, flags, nil
}

// encodeFormatListLong builds a CB_FORMAT_LIST PDU using long format names.
// Each entry: formatId(4) + wszFormatName(null-terminated UTF-16LE).
// Standard formats with no custom name use just 2 null bytes for the name.
func encodeFormatListLong(formats []FormatListEntry) []byte {
	// Calculate payload size
	size := 0
	for _, f := range formats {
		size += 4 // formatId
		if f.FormatName == "" {
			size += 2 // empty null-terminated UTF-16LE
		} else {
			size += len(encodeUTF16LE(f.FormatName)) + 2 // name + null terminator
		}
	}
	payload := make([]byte, size)
	off := 0
	for _, f := range formats {
		binary.LittleEndian.PutUint32(payload[off:], f.FormatID)
		off += 4
		if f.FormatName == "" {
			// 2 null bytes (empty null-terminated UTF-16LE string)
			off += 2
		} else {
			nameBytes := encodeUTF16LE(f.FormatName)
			copy(payload[off:], nameBytes)
			off += len(nameBytes) + 2 // +2 for null terminator (already zero)
		}
	}
	return encodePDU(CBFormatList, 0, payload)
}

// encodeFormatListShort builds a CB_FORMAT_LIST PDU using short format names.
// Each entry: formatId(4) + formatName[32] = 36 bytes fixed.
// Used when the peers have not negotiated long format names.
func encodeFormatListShort(formats []FormatListEntry) []byte {
	payload := make([]byte, shortFormatEntrySize*len(formats))
	for i, f := range formats {
		off := i * shortFormatEntrySize
		binary.LittleEndian.PutUint32(payload[off:], f.FormatID)
		copy(payload[off+4:off+shortFormatEntrySize], f.FormatName)
	}
	return encodePDU(CBFormatList, 0, payload)
}

// decodeFormatListLong parses a CB_FORMAT_LIST payload (long format names).
func decodeFormatListLong(payload []byte) []FormatListEntry {
	var entries []FormatListEntry
	off := 0
	for off+4 <= len(payload) {
		formatID := binary.LittleEndian.Uint32(payload[off:])
		off += 4
		// Find null terminator (2 zero bytes on u16 boundary)
		nameStart := off
		for off+1 < len(payload) {
			if payload[off] == 0 && payload[off+1] == 0 {
				break
			}
			off += 2
		}
		name := decodeUTF16LE(payload[nameStart:off])
		off += 2 // skip null terminator
		entries = append(entries, FormatListEntry{FormatID: formatID, FormatName: name})
	}
	return entries
}

// decodeFormatListShort parses a CB_FORMAT_LIST payload (short format names).
// Each entry: formatId(4) + formatName[32] = 36 bytes fixed.
func decodeFormatListShort(payload []byte) []FormatListEntry {
	var entries []FormatListEntry
	for off := 0; off+shortFormatEntrySize <= len(payload); off += shortFormatEntrySize {
		formatID := binary.LittleEndian.Uint32(payload[off:])
		// formatName is 32 bytes of null-padded ASCII
		nameBytes := payload[off+4 : off+shortFormatEntrySize]
		// Trim trailing nulls
		end := 0
		for end < len(nameBytes) && nameBytes[end] != 0 {
			end++
		}
		name := string(nameBytes[:end])
		entries = append(entries, FormatListEntry{FormatID: formatID, FormatName: name})
	}
	return entries
}

// encodeFormatDataRequest builds a CB_FORMAT_DATA_REQUEST PDU.
func encodeFormatDataRequest(formatID uint32) []byte {
	var payload [4]byte
	binary.LittleEndian.PutUint32(payload[:], formatID)
	return encodePDU(CBFormatDataRequest, 0, payload[:])
}

// encodeFormatDataResponse builds a CB_FORMAT_DATA_RESPONSE PDU.
func encodeFormatDataResponse(ok bool, data []byte) []byte {
	flags := CBResponseOK
	if !ok {
		flags = CBResponseFail
	}
	return encodePDU(CBFormatDataResponse, flags, data)
}

// State is the part of a handler that outlasts its connection: whether
// sharing is on and what the local clipboard holds. [Handler.State] and
// [Handler.Restore] carry it into the handler of a new connection.
type State struct {
	Disabled bool
	Text     string
	Image    []byte // PNG
}

// Handler manages clipboard exchange over the static cliprdr channel.
type Handler struct {
	sendFn func([]byte) error
	log    *slog.Logger

	// listMu orders format lists: it is held while one is built and sent,
	// so that the last list the server receives names what is held now,
	// and none goes out between the Monitor Ready reply's two PDUs.
	listMu sync.Mutex

	// Viewer calls can overlap the channel reader. Release mu before
	// sending a PDU, converting images or calling application code.
	mu                 sync.Mutex
	serverCaps         uint32
	useLongFormatNames bool
	ready              bool
	enabled            bool
	closed             bool
	localText          string
	localImage         []byte
	allowFiles         bool
	fileCaps           uint32
	fileEpoch          uint64
	files              *fileTransfer
	fileWorkers        int
	listSeq            uint64
	listAckedSeq       uint64
	listAckCh          chan struct{}
	pendingFormat      uint32
	discardPending     bool
	queued             []uint32
	// requestSeq numbers the request in flight; a reset or a new request
	// changes it, so that an earlier request's timeout does nothing.
	requestSeq   uint64
	onRemoteCopy func(hasText, hasImage bool)
	onTextData   func(text string)
	onImageData  func(pngData []byte)
}

// requestTimeout bounds the wait for the server's reply to a format data
// request, so that a server that never answers one does not hold every
// later request in the queue. A large image over a slow link needs a
// generous bound.
const requestTimeout = 30 * time.Second

// NewHandler creates a cliprdr handler.
// sendFn writes data to the "cliprdr" static virtual channel.
func NewHandler(sendFn func([]byte) error, log *slog.Logger) *Handler {
	return &Handler{sendFn: sendFn, log: log, enabled: true}
}

// SetEnabled toggles clipboard forwarding at runtime. When disabled the
// handler still ACKs format lists and rejects data requests (keeping the
// protocol valid) but suppresses all callbacks and outbound clipboard data.
// When re-enabled after being disabled, a fresh CB_FORMAT_LIST is sent to
// re-announce available formats.
func (h *Handler) SetEnabled(enabled bool) {
	h.mu.Lock()
	announce := enabled && !h.enabled && h.ready
	h.enabled = enabled
	if !enabled {
		h.queued = nil
		h.retireFilesLocked()
		h.discardPending = h.pendingFormat != 0
		h.wakeListWaitersLocked()
	}
	h.mu.Unlock()
	if announce {
		h.logAnnounce(h.announce())
	}
}

// Close marks the handler closed, wakes any WaitFormatList callers and
// stops waiting for a reply.
func (h *Handler) Close() {
	h.mu.Lock()
	h.closed = true
	h.retireFilesLocked()
	h.wakeListWaitersLocked()
	h.resetRequestsLocked()
	h.mu.Unlock()
}

// wakeListWaitersLocked unblocks goroutines waiting for a Format List
// reply. Caller holds h.mu.
func (h *Handler) wakeListWaitersLocked() {
	if h.listAckCh != nil {
		close(h.listAckCh)
		h.listAckCh = nil
	}
}

// Enabled returns the current enabled state.
func (h *Handler) Enabled() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.enabled
}

// OnRemoteCopy sets the callback invoked when the server's clipboard changes.
// hasText is true if CF_UNICODETEXT is among the advertised formats.
// hasImage is true if CF_DIB is among the advertised formats.
func (h *Handler) OnRemoteCopy(fn func(hasText, hasImage bool)) {
	h.mu.Lock()
	h.onRemoteCopy = fn
	h.mu.Unlock()
}

// OnTextData registers a callback for remote clipboard text.
func (h *Handler) OnTextData(fn func(text string)) {
	h.mu.Lock()
	h.onTextData = fn
	h.mu.Unlock()
}

// OnImageData sets the callback invoked when the server responds with
// clipboard image data. The pngData is PNG-encoded.
func (h *Handler) OnImageData(fn func(pngData []byte)) {
	h.mu.Lock()
	h.onImageData = fn
	h.mu.Unlock()
}

// ProcessPDU dispatches an incoming cliprdr PDU.
func (h *Handler) ProcessPDU(data []byte) {
	msgType, msgFlags, payload, err := decodePDU(data)
	if err != nil {
		h.log.LogAttrs(context.Background(), slog.LevelError, "failed to decode PDU", slog.Any("error", err))
		return
	}
	switch msgType {
	case CBClipCaps:
		h.handleCaps(payload)
	case CBMonitorReady:
		h.handleMonitorReady()
	case CBFormatList:
		h.handleFormatList(payload)
	case CBFormatListResponse:
		h.handleFormatListResponse(msgFlags)
	case CBFormatDataRequest:
		if len(payload) >= 4 && binary.LittleEndian.Uint32(payload) == fileListFormat {
			h.sendFileList(msgFlags == 0 && binary.LittleEndian.Uint32(data[4:]) == 4)
		} else {
			h.handleFormatDataRequest(payload)
		}
	case CBFormatDataResponse:
		h.handleFormatDataResponse(msgFlags, payload)
	case CBFileContentsRequest:
		h.handleFileRequest(payload, msgFlags == 0 && uint64(binary.LittleEndian.Uint32(data[4:])) == uint64(len(payload)))
	case CBLockClipData, CBUnlockClipData:
		var clipDataID uint32
		if len(payload) >= 4 {
			clipDataID = binary.LittleEndian.Uint32(payload)
		}
		h.log.Debug("clipboard lock update", "locked", msgType == CBLockClipData, "clipDataId", clipDataID)
	default:
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "unknown PDU type", util.Hex4("type", msgType))
	}
}

// handleCaps records the server flags for the monitor-ready handshake.
func (h *Handler) handleCaps(payload []byte) {
	version, flags, err := decodeCapsPDU(payload)
	if err != nil {
		h.log.LogAttrs(context.Background(), slog.LevelError, "failed to decode caps", slog.Any("error", err))
		return
	}
	h.mu.Lock()
	h.serverCaps = flags
	h.mu.Unlock()
	h.log.LogAttrs(context.Background(), slog.LevelDebug, "server caps", slog.Int("version", int(version)), util.Hex8("flags", flags))
}

// handleMonitorReady negotiates format names, sends the client's
// capabilities and then the format list for the local clipboard. Lists
// that the application announces before this wait for it. The list goes
// out even when it names no format: Windows announces what is copied in
// the session only once it has received the client's first list. An
// empty list also empties the session's clipboard, as it does when
// FreeRDP's client sends one, so a copy made in the session before the
// connection is lost. Windows sends
// Monitor Ready again on the same connection when its clipboard process
// restarts, after a lock screen or a UAC prompt; a request in flight
// then gets no reply, so the handler forgets it and the queue.
func (h *Handler) handleMonitorReady() {
	h.listMu.Lock()
	defer h.listMu.Unlock()
	h.mu.Lock()
	h.resetRequestsLocked()
	caps := h.serverCaps
	// A restarted clipboard process cannot answer the former lists.
	h.listAckedSeq = h.listSeq
	h.wakeListWaitersLocked()
	h.retireFilesLocked()
	h.fileCaps = h.negotiateFiles(caps)
	fileCaps := h.fileCaps
	h.useLongFormatNames = caps&CBUseLongFormatNames != 0
	h.mu.Unlock()
	h.log.LogAttrs(context.Background(), slog.LevelInfo, "monitor ready", util.Hex8("serverCaps", caps))

	// Send CB_CLIP_CAPS with our supported flags.
	clientFlags := CBUseLongFormatNames | fileCaps
	capsPDU := encodeCapsPDU(clientFlags)
	h.log.LogAttrs(context.Background(), slog.LevelDebug, "sending client caps", slog.Int("version", 2), util.Hex8("flags", clientFlags))
	if err := h.sendFn(capsPDU); err != nil {
		h.log.LogAttrs(context.Background(), slog.LevelError, "failed to send caps", slog.Any("error", err))
	}
	h.mu.Lock()
	h.ready = true
	h.mu.Unlock()
	list, _ := h.formatList()
	h.logAnnounce(h.sendFormatList(list))
}

// announce sends the format list for the local clipboard once the server
// is ready; before that, Monitor Ready's reply carries it.
func (h *Handler) announce() error {
	h.listMu.Lock()
	defer h.listMu.Unlock()
	list, ready := h.formatList()
	if !ready {
		return nil
	}
	return h.sendFormatList(list)
}

// sendFormatList writes a CB_FORMAT_LIST PDU and tracks its reply.
// Caller holds listMu.
func (h *Handler) sendFormatList(list []byte) error {
	h.mu.Lock()
	h.listSeq++
	seq := h.listSeq
	h.mu.Unlock()
	if err := h.sendFn(list); err != nil {
		h.mu.Lock()
		if h.listAckedSeq < seq {
			h.listAckedSeq = seq
			h.wakeListWaitersLocked()
		}
		h.mu.Unlock()
		return err
	}
	return nil
}

// logAnnounce reports a format list that could not be sent.
func (h *Handler) logAnnounce(err error) {
	if err != nil {
		h.log.Error("failed to send format list", "error", err)
	}
}

// formatList names the formats the local clipboard holds, none while
// sharing is off, in the negotiated encoding, and reports whether the
// server is ready for it.
func (h *Handler) formatList() ([]byte, bool) {
	var formats []FormatListEntry
	h.mu.Lock()
	if h.enabled && h.localText != "" {
		formats = append(formats, FormatListEntry{FormatID: CFUnicodeText})
	}
	if h.enabled && len(h.localImage) > 0 {
		formats = append(formats, FormatListEntry{FormatID: CFDIB})
	}
	longNames, ready := h.useLongFormatNames, h.ready
	h.mu.Unlock()
	if longNames {
		return encodeFormatListLong(formats), ready
	}
	return encodeFormatListShort(formats), ready
}

// handleFormatList acknowledges the list and reports supported formats.
// The remote copy replaces the shared clipboard, so the local data it
// held is no longer offered, nor carried into a new connection.
func (h *Handler) handleFormatList(payload []byte) {
	h.mu.Lock()
	h.retireFilesLocked()
	h.localText, h.localImage = "", nil
	h.mu.Unlock()
	// Always ACK the format list to keep the protocol valid.
	if err := h.sendFn(encodePDU(CBFormatListResponse, CBResponseOK, nil)); err != nil {
		h.log.LogAttrs(context.Background(), slog.LevelError, "failed to send format list response", slog.Any("error", err))
		return
	}

	h.mu.Lock()
	enabled, notify, longNames := h.enabled, h.onRemoteCopy, h.useLongFormatNames
	h.mu.Unlock()
	if !enabled || notify == nil {
		return
	}

	var formats []FormatListEntry
	if longNames {
		formats = decodeFormatListLong(payload)
	} else {
		formats = decodeFormatListShort(payload)
	}
	var hasText, hasImage bool
	for _, f := range formats {
		switch f.FormatID {
		case CFUnicodeText:
			hasText = true
		case CFDIB:
			hasImage = true
		}
	}
	notify(hasText, hasImage)
}

// handleFormatListResponse records acknowledgement of our format list
// and reports rejection.
func (h *Handler) handleFormatListResponse(flags uint16) {
	if flags&CBResponseOK == 0 {
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "server rejected our format list")
	}
	h.mu.Lock()
	if h.listAckedSeq < h.listSeq {
		h.listAckedSeq++
		if f := h.files; f != nil && f.seq == h.listAckedSeq {
			if flags == CBResponseOK {
				f.accepted = true
				close(f.ready)
			} else {
				h.retireFilesLocked()
			}
		}
		h.wakeListWaitersLocked()
	}
	h.mu.Unlock()
}

// WaitFormatList waits until every CB_FORMAT_LIST sent before this call
// has been answered by CB_FORMAT_LIST_RESPONSE, sharing is disabled,
// the handler closes, or ctx ends.
func (h *Handler) WaitFormatList(ctx context.Context) error {
	h.mu.Lock()
	target := h.listSeq
	for h.listAckedSeq < target && h.enabled && !h.closed {
		if h.listAckCh == nil {
			h.listAckCh = make(chan struct{})
		}
		ch := h.listAckCh
		h.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
		h.mu.Lock()
	}
	closed := h.closed && h.listAckedSeq < target
	h.mu.Unlock()
	if closed {
		return ErrClosed
	}
	return nil
}

// handleFormatDataRequest answers each request with data or a failure.
func (h *Handler) handleFormatDataRequest(payload []byte) {
	if len(payload) < 4 {
		h.log.Warn("format data request too short")
		return
	}
	format := binary.LittleEndian.Uint32(payload)
	h.mu.Lock()
	enabled, text, image := h.enabled, h.localText, h.localImage
	h.mu.Unlock()

	var data []byte
	switch {
	case enabled && format == CFUnicodeText && text != "":
		data = textToWire(text)
	case enabled && format == CFDIB && len(image) > 0:
		dib, err := pngToDIB(image)
		if err != nil {
			h.log.Error("pngToDIB failed", "error", err)
		} else {
			data = dib
		}
	}
	response := encodeFormatDataResponse(data != nil, data)
	if response == nil {
		h.log.Warn("clipboard data exceeds channel length", "bytes", len(data))
		response = encodeFormatDataResponse(false, nil)
	}
	if err := h.sendFn(response); err != nil {
		h.log.Error("failed to send data response", "error", err)
	}
}

// handleFormatDataResponse dispatches the reply using the active format.
// The response itself carries no format ID, so one that answers no
// request is dropped.
func (h *Handler) handleFormatDataResponse(flags uint16, payload []byte) {
	h.mu.Lock()
	format := h.pendingFormat
	deliver := h.enabled && !h.discardPending
	text, image := h.onTextData, h.onImageData
	h.mu.Unlock()
	if format == 0 {
		h.log.Debug("dropped a format data response without a request")
		return
	}
	defer h.finishRequest()
	if flags&CBResponseOK == 0 {
		h.log.Warn("server returned format data error")
		return
	}
	if !deliver {
		return
	}
	if format == CFDIB {
		if image == nil {
			return
		}
		pngData, err := dibToPNG(payload)
		if err != nil {
			h.log.Error("dibToPNG failed", "error", err)
			return
		}
		image(pngData)
		return
	}
	if text != nil {
		text(textFromWire(payload))
	}
}

// SetLocalClipboard replaces the local clipboard with text and announces
// it to the server; an image set before is no longer offered.
func (h *Handler) SetLocalClipboard(text string) error {
	return h.setLocal(text, nil)
}

// SetLocalImage replaces the local clipboard with a PNG, converted to
// CF_DIB when the server asks for it; text set before is no longer
// offered. The caller must keep the bytes unchanged while they are
// advertised.
func (h *Handler) SetLocalImage(pngData []byte) error {
	return h.setLocal("", pngData)
}

// SetLocalData replaces the local clipboard with both the text and PNG
// image of one local clipboard snapshot, announcing whichever are
// non-empty. The caller must keep pngData unchanged while advertised.
func (h *Handler) SetLocalData(text string, pngData []byte) error {
	return h.setLocal(text, pngData)
}

// setLocal replaces the local clipboard and announces it once the server
// is ready.
func (h *Handler) setLocal(text string, pngData []byte) error {
	h.mu.Lock()
	if !h.enabled {
		h.mu.Unlock()
		return nil
	}
	h.retireFilesLocked()
	h.localText, h.localImage = text, pngData
	// Remote data still on its way is older than this copy: drop it, so
	// that it does not overwrite the copy on the local clipboard.
	h.queued = nil
	h.discardPending = h.pendingFormat != 0
	h.mu.Unlock()
	return h.announce()
}

// State returns what the handler of a new connection needs to continue
// this one.
func (h *Handler) State() State {
	h.mu.Lock()
	defer h.mu.Unlock()
	return State{Disabled: !h.enabled, Text: h.localText, Image: h.localImage}
}

// Restore takes over the sharing setting and local clipboard of a
// previous connection's handler. Call it before the server's Monitor
// Ready, whose reply then announces the restored data.
func (h *Handler) Restore(s State) {
	h.mu.Lock()
	h.enabled = !s.Disabled
	h.localText, h.localImage = s.Text, s.Image
	h.mu.Unlock()
}

// RequestRemoteText requests Unicode text for the OnTextData callback.
func (h *Handler) RequestRemoteText() error {
	return h.requestFormat(CFUnicodeText)
}

// RequestRemoteImage requests a bitmap for the OnImageData callback.
func (h *Handler) RequestRemoteImage() error {
	return h.requestFormat(CFDIB)
}

// requestFormat allows only one unanswered request. Keep at most one
// follow-up per format, even if the clipboard changes during a transfer.
func (h *Handler) requestFormat(format uint32) error {
	h.mu.Lock()
	if !h.enabled {
		h.mu.Unlock()
		return nil
	}
	if h.pendingFormat != 0 {
		if !slices.Contains(h.queued, format) {
			h.queued = append(h.queued, format)
		}
		h.mu.Unlock()
		return nil
	}
	h.pendingFormat = format
	h.startRequestTimerLocked()
	h.mu.Unlock()
	if err := h.sendFn(encodeFormatDataRequest(format)); err != nil {
		h.finishRequest()
		return err
	}
	return nil
}

// startRequestTimerLocked numbers the request about to go out and starts
// its timeout. Caller holds h.mu.
func (h *Handler) startRequestTimerLocked() {
	h.requestSeq++
	seq := h.requestSeq
	time.AfterFunc(requestTimeout, func() { h.requestTimedOut(seq) })
}

// requestTimedOut gives up on request seq if the server has not answered
// it. A late reply could not be told from the next request's, which
// carries no format either, so the queued requests go too; the next
// remote copy requests its formats afresh.
func (h *Handler) requestTimedOut(seq uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if seq != h.requestSeq {
		return
	}
	h.log.LogAttrs(context.Background(), slog.LevelWarn, "the server did not answer a clipboard request",
		slog.Int("format", int(h.pendingFormat)), slog.Duration("after", requestTimeout))
	h.resetRequestsLocked()
}

// resetRequestsLocked forgets the request in flight, those queued behind
// it and its timeout. Caller holds h.mu.
func (h *Handler) resetRequestsLocked() {
	h.pendingFormat = 0
	h.discardPending = false
	h.queued = nil
	h.requestSeq++
}

// finishRequest advances the queue even after a failed response or send.
// Queued requests have already returned to their callers, so log errors.
func (h *Handler) finishRequest() {
	for {
		h.mu.Lock()
		h.discardPending = false
		if len(h.queued) == 0 {
			h.resetRequestsLocked()
			h.mu.Unlock()
			return
		}
		format := h.queued[0]
		h.queued = h.queued[1:]
		h.pendingFormat = format
		h.startRequestTimerLocked()
		h.mu.Unlock()

		if err := h.sendFn(encodeFormatDataRequest(format)); err != nil {
			h.log.Error("failed to request queued clipboard format", "format", format, "error", err)
			continue
		}
		return
	}
}
