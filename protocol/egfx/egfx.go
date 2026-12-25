// Package egfx implements the RDPGFX Graphics Pipeline Extension (MS-RDPEGFX).
//
// RDPGFX provides modern display codec support over a dynamic virtual channel,
// including ClearCodec, Planar, and Uncompressed pixel formats. All server data
// arrives wrapped in ZGFX compression.
package egfx

import (
	"context"
	"encoding/binary"
	"image"
	"log/slog"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/internal/bitmap"
	"github.com/frostedpinecone/gopher-rdp/protocol/rfx"
	"github.com/frostedpinecone/gopher-rdp/protocol/zgfx"
	sloghex "github.com/frostedpinecone/gopher-rdp/util"
)

// levelTrace is a custom log level below Debug for very verbose diagnostics.
const levelTrace = slog.LevelDebug - 4

// maxGraphicsBytes bounds combined surface and bitmap cache storage.
const maxGraphicsBytes = 512 * 1024 * 1024

// ChannelName is the dynamic virtual channel name for RDPGFX.
const ChannelName = "Microsoft::Windows::RDS::Graphics"

// PDU command IDs (MS-RDPEGFX 2.2.2).
const (
	CmdWireToSurface1           = 0x0001
	CmdWireToSurface2           = 0x0002
	CmdDeleteEncodingCtx        = 0x0003
	CmdSolidFill                = 0x0004
	CmdSurfaceToSurface         = 0x0005
	CmdSurfaceToCache           = 0x0006
	CmdCacheToSurface           = 0x0007
	CmdEvictCacheEntry          = 0x0008
	CmdCreateSurface            = 0x0009
	CmdDeleteSurface            = 0x000A
	CmdStartFrame               = 0x000B
	CmdEndFrame                 = 0x000C
	CmdFrameAcknowledge         = 0x000D
	CmdResetGraphics            = 0x000E
	CmdMapSurfaceToOutput       = 0x000F
	CmdCapsAdvertise            = 0x0012
	CmdCapsConfirm              = 0x0013
	CmdMapSurfaceToWindow       = 0x0015
	CmdQoEFrameAcknowledge      = 0x0016 // MS-RDPEGFX 2.2.3.2 (v10+)
	CmdMapSurfaceToScaledOutput = 0x0017
)

// Codec IDs (MS-RDPEGFX 2.2.2.1).
const (
	CodecUncompressed = 0x0000
	CodecRemoteFX     = 0x0003 // CAVIDEO
	CodecClearCodec   = 0x0008
	CodecProgressive  = 0x0009 // CAPROGRESSIVE (RemoteFX Progressive, v8.1+)
	CodecPlanar       = 0x000A
	CodecAVC420       = 0x000B
	CodecAlpha        = 0x000C
	CodecAVC444       = 0x000E
	CodecAVC444v2     = 0x000F
)

// Pixel formats.
const (
	PixelFormatXRGB8888 = 0x20
	PixelFormatARGB8888 = 0x21
)

// Capability versions.
const (
	CapVersion8   = 0x00080004
	CapVersion81  = 0x00080105
	CapVersion10  = 0x000A0002
	CapVersion101 = 0x000A0100
	CapVersion102 = 0x000A0200
	CapVersion103 = 0x000A0301
	CapVersion104 = 0x000A0400
	CapVersion105 = 0x000A0502
	CapVersion106 = 0x000A0600
	CapVersion107 = 0x000A0701
)

// Capability flags.
const (
	FlagThinsClient   = 0x00000001
	FlagSmallCache    = 0x00000002
	FlagAVC420Enabled = 0x00000010 // v8.1: enable AVC420
	FlagAVCDisabled   = 0x00000020
	FlagAVCThinclient = 0x00000040 // v10.3+: thin client AVC
)

// ClearCodecDecoder is the interface for a ClearCodec decoder.
type ClearCodecDecoder interface {
	Decompress(dst []byte, width, height int, src []byte) ([]byte, error)
	ResetState() // reset sequence number on ResetGraphics (MS-RDPEGFX 3.1.8.1.1)
}

// H264Region describes an H.264 quality region (MS-RDPEGFX 2.2.4.4).
type H264Region struct {
	Left, Top, Right, Bottom uint16
	QPVal, QualityVal        byte
}

// H264Frame carries H.264 NAL data and metadata for decoding.
type H264Frame struct {
	SurfaceID                    uint16
	CodecMode                    byte // 0=AVC420, 1=AVC444-luma, 2=AVC444-chroma
	AVC444v2                     bool // true when codec is RDPGFX_CODECID_AVC444v2 (chroma packing differs)
	Left, Top, Right, Bottom     int  // destRect from WireToSurface1
	OutputOriginX, OutputOriginY int  // screen-space origin from MapSurfaceToOutput
	Regions                      []H264Region
	NALData                      []byte
}

// Surface represents an RDPGFX surface (top-down RGBA 32bpp).
type Surface struct {
	ID     uint16
	Width  uint16
	Height uint16
	Data   []byte // top-down RGBA 32bpp pixel buffer
}

// cacheEntry stores a cached bitmap for SurfaceToCache/CacheToSurface.
type cacheEntry struct {
	data   []byte // top-down RGBA pixels
	width  int
	height int
}

// dirtyRect represents a single dirty rectangle on a surface.
type dirtyRect struct {
	surfID uint16
	rect   image.Rectangle
}

// Handler manages RDPGFX protocol state.
type Handler struct {
	log             *slog.Logger
	sendFn          func([]byte) error
	zgfx            zgfx.Decompressor
	clearcodec      ClearCodecDecoder
	surfaceMu       sync.Mutex // excludes snapshots during map and pixel writes, never held in callbacks
	surfaces        map[uint16]*Surface
	outputMap       map[uint16][2]int      // surfaceID → (screenX, screenY)
	cache           map[uint16]*cacheEntry // slot → cached bitmap
	pixelBytes      int                    // bytes held by surfaces and cached bitmaps
	framesDecoded   uint32
	curFrameID      uint32
	onBitmap        func(surfID uint16, x, y, w, h int, data []byte)
	onStridedBitmap func(surfID uint16, x, y, w, h int, data []byte, stride int) // strided surface data
	onResetGraphics func(w, h int)
	onBeginPaint    func()           // called before EndFrame flush loop
	onEndPaint      func()           // called after EndFrame flush loop
	onH264Frame     func(*H264Frame) // H.264 pass-through callback
	progressive     *rfx.Decoder     // RemoteFX Progressive codec decoder
	avcEnabled      bool             // advertise AVC support in CAPS_ADVERTISE
	newH264         func() (H264Decoder, error)
	h264            map[uint16]H264Decoder // surfaceID → the decoder of its stream

	// offerMu guards the fields below, which Restart uses on its caller's
	// goroutine. Only ProcessPDU's goroutine writes negotiatedCapVersion.
	offerMu    sync.Mutex
	offered    bool     // the last CAPS_ADVERTISE allowed H.264
	unanswered bool     // it awaits its CAPS_CONFIRM
	passes     bool     // H.264 goes to onH264Frame
	restart    *restart // not finished, or nil
	// Negotiated cap version from CAPS_CONFIRM. Used to gate v10+ features
	// like RDPGFX_QOE_FRAME_ACKNOWLEDGE_PDU. Zero until caps are confirmed.
	negotiatedCapVersion uint32

	passed   atomic.Bool // onH264Frame got H.264 since the last CAPS_CONFIRM
	needsKey bool        // the next H.264 must be a key picture
	// Wall-clock millisecond timestamp captured at handleStartFrame. Used
	// as the timestamp field of the QoE ack and to compute timeDiffSE.
	frameStartMs int64

	// Frame batching: accumulate individual dirty rects during
	// StartFrame..EndFrame and emit each independently at EndFrame.
	// Per-rect (not bounding-box) tracking prevents inflation when
	// unrelated regions are updated in the same frame.
	inFrame         bool
	frameDirtyRects []dirtyRect
	frameH264       [][]*H264Frame // keep the streams of each AVC command together

	// One writer preserves order across both kinds of acknowledgement.
	processMu  sync.Mutex // joins the last ProcessPDU before cleanup
	ackCh      chan []byte
	onAckError func(error)
	done       chan struct{} // closed on shutdown or a failed write
	closeOnce  sync.Once
	stopped    chan struct{} // closed after worker cleanup

	// Reusable buffers
	decompBuf   []byte // ZGFX decompression output
	codecBuf    []byte // codec decompression output
	blitTmpBuf  []byte // temporary buffer for overlap-safe surface-to-surface blit
	callbackBuf []byte // reusable buffer for onBitmap callback data
}

// NewHandler creates an RDPGFX handler.
// sendFn is called to write data on the RDPGFX dynamic virtual channel.
func NewHandler(sendFn func([]byte) error, log *slog.Logger) *Handler {
	h := &Handler{
		log:         log,
		sendFn:      sendFn,
		surfaces:    make(map[uint16]*Surface),
		outputMap:   make(map[uint16][2]int),
		cache:       make(map[uint16]*cacheEntry),
		h264:        make(map[uint16]H264Decoder),
		progressive: rfx.NewDecoder(log),
		ackCh:       make(chan []byte, 32),
		done:        make(chan struct{}),
		stopped:     make(chan struct{}),
	}
	go h.ackWorker()
	return h
}

// ackWorker writes queued acknowledgements until Close or a failed write.
func (h *Handler) ackWorker() {
	defer h.finish()
	for {
		select {
		case buf := <-h.ackCh:
			select {
			case <-h.done:
				return
			default:
			}
			if err := h.sendFn(buf); err != nil {
				h.stop(err)
				return
			}
		case <-h.done:
			return
		}
	}
}

// stop wakes a producer waiting on a full queue before notifying the owner.
func (h *Handler) stop(err error) {
	h.closeOnce.Do(func() {
		close(h.done)
		if err == nil {
			return
		}
		if h.onAckError != nil {
			h.onAckError(err)
		} else {
			h.log.Error("failed to send frame ack", "err", err)
		}
	})
}

// finish releases the backlog and decoders after the last producer exits.
func (h *Handler) finish() {
	h.processMu.Lock()
	for len(h.ackCh) > 0 {
		<-h.ackCh
	}
	h.closeH264()
	h.processMu.Unlock()
	close(h.stopped)
}

// Close cancels pending acknowledgements and waits for the current write,
// command and decoder cleanup. Do not call it from a handler callback.
func (h *Handler) Close() {
	h.stop(nil)
	<-h.stopped
}

// OnAckError sets the callback for a terminal acknowledgement write error.
// Set it before processing frames. It runs on the writer and must not wait
// for Close or for a receive callback.
func (h *Handler) OnAckError(fn func(error)) {
	h.onAckError = fn
}

// SetClearCodecDecoder sets the decoder for CodecClearCodec payloads.
func (h *Handler) SetClearCodecDecoder(d ClearCodecDecoder) {
	h.clearcodec = d
}

// OnBitmap sets the callback for bitmap updates.
// Data is top-down RGBA 32bpp for the given surface rectangle.
func (h *Handler) OnBitmap(fn func(surfID uint16, x, y, w, h int, data []byte)) {
	h.onBitmap = fn
}

// OnStridedBitmap sets the callback for strided bitmap updates.
// Data points into the surface buffer. The stride is in bytes per row.
// This avoids an intermediate copy compared to OnBitmap.
func (h *Handler) OnStridedBitmap(fn func(surfID uint16, x, y, w, h int, data []byte, stride int)) {
	h.onStridedBitmap = fn
}

// OnResetGraphics sets the callback for graphics reset (resolution change).
func (h *Handler) OnResetGraphics(fn func(w, h int)) {
	h.onResetGraphics = fn
}

// OnBeginPaint sets the callback invoked before the EndFrame flush loop.
// The display can use this to acquire a lock so all per-rect emissions
// within a single frame are applied atomically.
func (h *Handler) OnBeginPaint(fn func()) {
	h.onBeginPaint = fn
}

// OnEndPaint sets the callback invoked after the EndFrame flush loop.
func (h *Handler) OnEndPaint(fn func()) {
	h.onEndPaint = fn
}

// OnH264Frame sets the callback for H.264 pass-through frames.
// The handler forwards raw AVC420 and AVC444 NAL units to this callback.
func (h *Handler) OnH264Frame(fn func(*H264Frame)) {
	h.onH264Frame = fn
	h.offerMu.Lock()
	h.passes = fn != nil
	h.offerMu.Unlock()
}

// SetAVCEnabled controls whether the client advertises AVC support.
func (h *Handler) SetAVCEnabled(v bool) {
	h.avcEnabled = v
}

// notifyBitmap queues each update separately so disjoint updates in a
// frame never repaint the pixels between them. Outside a frame, deliver
// the update immediately.
func (h *Handler) notifyBitmap(surfID uint16, rect image.Rectangle) {
	if h.onBitmap == nil && h.onStridedBitmap == nil {
		return
	}
	if !h.inFrame {
		h.emitBitmapRect(surfID, rect)
		return
	}
	h.frameDirtyRects = append(h.frameDirtyRects, dirtyRect{surfID, rect})
}

// emitBitmapRect sends a rectangle of surface pixels to the display.
func (h *Handler) emitBitmapRect(surfID uint16, rect image.Rectangle) {
	surf := h.surfaces[surfID]
	if surf == nil {
		return
	}
	// A surface can change size between queuing and flushing a frame.
	rect = rect.Intersect(surf.bounds())
	if rect.Empty() {
		return
	}
	origin, mapped := h.outputMap[surfID]
	if !mapped {
		return // an offscreen source is visible only through a copy
	}
	x, y := origin[0]+rect.Min.X, origin[1]+rect.Min.Y
	w, height := rect.Dx(), rect.Dy()
	pixels := surf.pixelsAt(rect.Min)
	stride := int(surf.Width) * 4
	if h.onStridedBitmap != nil {
		h.onStridedBitmap(surfID, x, y, w, height, pixels, stride)
	}
	if h.onBitmap != nil {
		h.callbackBuf = bitmap.Resize(h.callbackBuf, w*height*4)
		copyRows(h.callbackBuf, w*4, pixels, stride, rect.Size())
		h.onBitmap(surfID, x, y, w, height, h.callbackBuf)
	}
}

// Capability flags (MS-RDPEGFX 2.2.3).
const (
	CapsFlagAVCDisabled = 0x00000020 // No H.264 support (v10.0+)
)

// SendCapsAdvertise offers RDPGFX versions from 10.7 down to 8.0.
// Enabling AVC clears AVC_DISABLED for v10 and sets AVC420_ENABLED for v8.1.
func (h *Handler) SendCapsAdvertise() error {
	h.offerMu.Lock()
	defer h.offerMu.Unlock()
	return h.sendOffer(h.avcEnabled)
}

// sendOffer sends a CAPS_ADVERTISE that allows H.264 or not. The caller
// holds offerMu.
func (h *Handler) sendOffer(h264 bool) error {
	type capEntry struct {
		version uint32
		flags   uint32
	}

	v10flags := uint32(CapsFlagAVCDisabled)
	v81flags := uint32(0)
	if h264 {
		v10flags = 0 // omit AVC_DISABLED → server may send H.264
		v81flags = FlagAVC420Enabled
	}

	caps := [...]capEntry{
		{CapVersion107, v10flags},
		{CapVersion106, v10flags},
		{CapVersion105, v10flags},
		{CapVersion104, v10flags},
		{CapVersion103, v10flags},
		{CapVersion102, v10flags},
		{CapVersion10, v10flags},
		{CapVersion81, v81flags},
		{CapVersion8, 0},
	}

	const capsetSize = 12 // version(4) + capsDataLength(4) + flags(4)
	pduLen := uint32(8 + 2 + len(caps)*capsetSize)
	buf := make([]byte, pduLen)
	binary.LittleEndian.PutUint16(buf[0:2], CmdCapsAdvertise)
	binary.LittleEndian.PutUint32(buf[4:8], pduLen)
	binary.LittleEndian.PutUint16(buf[8:10], uint16(len(caps)))
	off := 10
	for _, c := range caps {
		binary.LittleEndian.PutUint32(buf[off:], c.version)
		binary.LittleEndian.PutUint32(buf[off+4:], 4)
		binary.LittleEndian.PutUint32(buf[off+8:], c.flags)
		off += capsetSize
	}
	if err := h.sendFn(buf); err != nil {
		return err
	}
	h.offered, h.unanswered = h264, true
	return nil
}

// ProcessPDU handles raw data received on the RDPGFX DVC channel.
// The data is first decompressed via ZGFX, then parsed as RDPGFX PDUs.
// Runs synchronously on the receive goroutine so TCP backpressure naturally
// throttles the server when the client can't keep up.
func (h *Handler) ProcessPDU(data []byte) {
	h.processMu.Lock()
	defer h.processMu.Unlock()
	select {
	case <-h.done:
		return
	default:
	}
	var err error
	h.decompBuf, err = h.zgfx.Decompress(h.decompBuf[:0], data)
	if err != nil {
		h.log.LogAttrs(context.Background(), slog.LevelError, "ZGFX decompress error", slog.Any("err", err))
		return
	}

	// Parse one or more RDPGFX PDUs from the decompressed buffer
	buf := h.decompBuf
	for len(buf) >= 8 {
		select {
		case <-h.done:
			return
		default:
		}
		cmdID := binary.LittleEndian.Uint16(buf[0:2])
		// flags := binary.LittleEndian.Uint16(buf[2:4])
		pduLen := binary.LittleEndian.Uint32(buf[4:8])
		if pduLen < 8 || uint64(pduLen) > uint64(len(buf)) {
			h.log.LogAttrs(context.Background(), slog.LevelWarn, "PDU length invalid", slog.Uint64("pduLen", uint64(pduLen)), slog.Int("bufLen", len(buf)))
			break
		}
		pduData := buf[8:pduLen:pduLen] // payload after 8-byte header
		h.handleCommand(cmdID, pduData)
		buf = buf[pduLen:]
	}
}

// egfxCmdName returns a human-readable name for an RDPGFX command ID.
func egfxCmdName(cmdID uint16) string {
	switch cmdID {
	case CmdWireToSurface1:
		return "WireToSurface1"
	case CmdWireToSurface2:
		return "WireToSurface2"
	case CmdDeleteEncodingCtx:
		return "DeleteEncodingCtx"
	case CmdSolidFill:
		return "SolidFill"
	case CmdSurfaceToSurface:
		return "SurfaceToSurface"
	case CmdSurfaceToCache:
		return "SurfaceToCache"
	case CmdCacheToSurface:
		return "CacheToSurface"
	case CmdEvictCacheEntry:
		return "EvictCacheEntry"
	case CmdCreateSurface:
		return "CreateSurface"
	case CmdDeleteSurface:
		return "DeleteSurface"
	case CmdStartFrame:
		return "StartFrame"
	case CmdEndFrame:
		return "EndFrame"
	case CmdFrameAcknowledge:
		return "FrameAcknowledge"
	case CmdResetGraphics:
		return "ResetGraphics"
	case CmdMapSurfaceToOutput:
		return "MapSurfaceToOutput"
	case CmdCapsAdvertise:
		return "CapsAdvertise"
	case CmdCapsConfirm:
		return "CapsConfirm"
	case CmdMapSurfaceToWindow:
		return "MapSurfaceToWindow"
	case CmdQoEFrameAcknowledge:
		return "QoEFrameAcknowledge"
	case CmdMapSurfaceToScaledOutput:
		return "MapSurfaceToScaledOutput"
	default:
		return "Unknown"
	}
}

// handleCommand dispatches one complete RDPGFX command.
func (h *Handler) handleCommand(cmdID uint16, data []byte) {
	h.log.LogAttrs(context.Background(), slog.LevelDebug, "command received", slog.String("cmd", egfxCmdName(cmdID)), sloghex.Hex4("cmdId", cmdID), slog.Int("len", len(data)))
	switch cmdID {
	case CmdCreateSurface:
		h.handleCreateSurface(data)
	case CmdDeleteSurface:
		h.handleDeleteSurface(data)
	case CmdMapSurfaceToOutput:
		h.handleMapSurfaceToOutput(data)
	case CmdMapSurfaceToScaledOutput:
		h.handleMapSurfaceToScaledOutput(data)
	case CmdStartFrame:
		h.handleStartFrame(data)
	case CmdEndFrame:
		h.handleEndFrame(data)
	case CmdWireToSurface1:
		h.handleWireToSurface1(data)
	case CmdResetGraphics:
		h.handleResetGraphics(data)
	case CmdCapsConfirm:
		h.handleCapsConfirm(data)
	case CmdSolidFill:
		h.handleSolidFill(data)
	case CmdSurfaceToSurface:
		h.handleSurfaceToSurface(data)
	case CmdCacheToSurface:
		h.handleCacheToSurface(data)
	case CmdSurfaceToCache:
		h.handleSurfaceToCache(data)
	case CmdEvictCacheEntry:
		h.handleEvictCacheEntry(data)
	case CmdWireToSurface2:
		h.handleWireToSurface2(data)
	case CmdDeleteEncodingCtx:
		h.handleDeleteEncodingCtx(data)
	default:
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "unhandled command", sloghex.Hex4("cmdId", cmdID), slog.Int("len", len(data)))
	}
}

// handleCreateSurface allocates or replaces a surface within both limits.
func (h *Handler) handleCreateSurface(data []byte) {
	if len(data) < 7 {
		return
	}
	surfID := binary.LittleEndian.Uint16(data[0:2])
	w := binary.LittleEndian.Uint16(data[2:4])
	hh := binary.LittleEndian.Uint16(data[4:6])
	// pixFmt := data[6]
	size := bitmap.RGBABytes(int(w), int(hh))
	oldSize := 0
	if old := h.surfaces[surfID]; old != nil {
		oldSize = len(old.Data)
	}
	if size == 0 || size > maxGraphicsBytes-h.pixelBytes+oldSize {
		h.log.Warn("surface exceeds pixel memory limit", "width", w, "height", hh)
		return
	}

	// Cap surface count to prevent unbounded memory growth.
	const maxSurfaces = 256
	if _, exists := h.surfaces[surfID]; !exists && len(h.surfaces) >= maxSurfaces {
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "surface limit reached, ignoring create",
			slog.Int("limit", maxSurfaces), slog.Int("surfaceId", int(surfID)))
		return
	}

	pixBuf := make([]byte, size)
	h.pixelBytes += len(pixBuf) - oldSize
	// Fill with 0xFF (opaque white) per MS-RDPEGFX 3.3.5.2.
	// Ensures no pixel has alpha=0, which would cause transparency artifacts
	// if the framebuffer is blitted to the screen before every pixel is painted.
	for i := range pixBuf {
		pixBuf[i] = 0xFF
	}
	if h.surfaces[surfID] != nil {
		h.discardOutput(surfID)
	}
	h.dropH264(surfID)
	h.surfaceMu.Lock()
	h.surfaces[surfID] = &Surface{
		ID:     surfID,
		Width:  w,
		Height: hh,
		Data:   pixBuf,
	}
	h.surfaceMu.Unlock()
	h.log.LogAttrs(context.Background(), slog.LevelInfo, "surface created", slog.Int("surfaceId", int(surfID)), slog.Int("width", int(w)), slog.Int("height", int(hh)))
}

// handleDeleteSurface releases pixels, mappings and tile state.
func (h *Handler) handleDeleteSurface(data []byte) {
	if len(data) < 2 {
		return
	}
	surfID := binary.LittleEndian.Uint16(data[0:2])
	if surf := h.surfaces[surfID]; surf != nil {
		h.pixelBytes -= len(surf.Data)
	}
	h.surfaceMu.Lock()
	delete(h.surfaces, surfID)
	h.surfaceMu.Unlock()
	h.discardOutput(surfID)
	h.dropH264(surfID)
	h.progressive.ClearContext(uint32(surfID))
	h.log.LogAttrs(context.Background(), slog.LevelInfo, "surface deleted", slog.Int("surfaceId", int(surfID)))
}

// discardOutput prevents a reused ID from inheriting its predecessor's
// mapping or any updates awaiting EndFrame.
func (h *Handler) discardOutput(id uint16) {
	delete(h.outputMap, id)
	h.frameDirtyRects = slices.DeleteFunc(h.frameDirtyRects, func(d dirtyRect) bool { return d.surfID == id })
	h.frameH264 = slices.DeleteFunc(h.frameH264, func(streams []*H264Frame) bool { return streams[0].SurfaceID == id })
}

// outputCoordinate sign-extends a 32-bit origin on both word sizes.
func outputCoordinate(data []byte) int {
	v := int64(binary.LittleEndian.Uint32(data))
	if v > math.MaxInt32 {
		v -= 1 << 32
	}
	return int(v)
}

// handleMapSurfaceToOutput records the screen origin of a surface.
func (h *Handler) handleMapSurfaceToOutput(data []byte) {
	if len(data) < 12 {
		return
	}
	surfID := binary.LittleEndian.Uint16(data)
	x, y := outputCoordinate(data[4:8]), outputCoordinate(data[8:12])
	h.outputMap[surfID] = [2]int{x, y}
	h.log.Debug("map surface to output", "surfaceId", surfID, "x", x, "y", y)
}

// handleMapSurfaceToScaledOutput reads the same origin and a target size.
// The display currently uses the surface's native resolution.
func (h *Handler) handleMapSurfaceToScaledOutput(data []byte) {
	if len(data) < 20 {
		return
	}
	h.handleMapSurfaceToOutput(data[:12])
	h.log.Debug("map surface to scaled output",
		"surfaceId", binary.LittleEndian.Uint16(data),
		"targetWidth", binary.LittleEndian.Uint32(data[12:16]),
		"targetHeight", binary.LittleEndian.Uint32(data[16:20]))
}

// handleStartFrame starts a new batch of display updates.
func (h *Handler) handleStartFrame(data []byte) {
	if len(data) < 8 {
		return
	}
	// timestamp := binary.LittleEndian.Uint32(data[0:4])
	h.curFrameID = binary.LittleEndian.Uint32(data[4:8])
	// Capture decode start for the QoE frame ack (MS-RDPEGFX 2.2.3.2). The
	// server uses (timeDiffSE, timeDiffEDR) to tune Progressive RFX quality.
	h.frameStartMs = time.Now().UnixMilli()
	h.inFrame = true
	h.frameDirtyRects = h.frameDirtyRects[:0]
	clear(h.frameH264)
	h.frameH264 = h.frameH264[:0]
}

// InFrame reports whether a frame has begun that has not ended. Call it
// from the goroutine that calls ProcessPDU.
func (h *Handler) InFrame() bool {
	return h.inFrame
}

// handleEndFrame copies the updates before acknowledging the frame
// (MS-RDPEGFX 3.3.5.12).
func (h *Handler) handleEndFrame(data []byte) {
	if len(data) < 4 {
		return
	}
	frameID := binary.LittleEndian.Uint32(data[0:4])
	h.framesDecoded++
	h.inFrame = false

	displayMs := h.flushFrame()
	// RDPGFX_FRAME_ACKNOWLEDGE_PDU: header(8) + queueDepth(4) + frameId(4) + totalDecoded(4) = 20
	ackBuf := make([]byte, 20)
	binary.LittleEndian.PutUint16(ackBuf[0:2], CmdFrameAcknowledge)
	binary.LittleEndian.PutUint32(ackBuf[4:8], 20) // pduLength
	// queueDepth = QUEUE_DEPTH_UNAVAILABLE (0x00000000): client decodes synchronously
	// so the queue depth is effectively zero on each ack. Sending 0xFFFFFFFF would
	// be SUSPEND_FRAME_ACKNOWLEDGEMENT, which disables server-side adaptive quality
	// throttling for Progressive RFX and other EGFX codecs.
	binary.LittleEndian.PutUint32(ackBuf[8:12], 0x00000000)
	binary.LittleEndian.PutUint32(ackBuf[12:16], frameID)
	binary.LittleEndian.PutUint32(ackBuf[16:20], h.framesDecoded)
	// Capture timings before either message can wait for queue space.
	var quality []byte
	if h.negotiatedCapVersion >= CapVersion10 && h.frameStartMs != 0 {
		quality = h.qoeFrameAck(frameID, displayMs)
	}
	if !h.queueAck(ackBuf) || quality != nil && !h.queueAck(quality) {
		return
	}
	h.frameShown()
}

// queueAck applies backpressure when the writer falls behind. Sending on
// the caller instead could overtake the acknowledgements in the queue.
func (h *Handler) queueAck(buf []byte) bool {
	select {
	case h.ackCh <- buf:
		return true
	case <-h.done:
		return false
	}
}

// flushFrame delivers the batch and measures display time without any
// wait for the acknowledgement writer.
func (h *Handler) flushFrame() int64 {
	displayStart := time.Now()
	if h.onBeginPaint != nil {
		h.onBeginPaint()
	}
	for _, dr := range h.frameDirtyRects {
		h.emitBitmapRect(dr.surfID, dr.rect)
	}
	for _, streams := range h.frameH264 {
		h.emitAVC(streams)
	}
	if h.onEndPaint != nil {
		h.onEndPaint()
	}
	displayMs := time.Since(displayStart).Milliseconds()
	h.frameDirtyRects = h.frameDirtyRects[:0]
	clear(h.frameH264)
	h.frameH264 = h.frameH264[:0]

	return displayMs
}

// qoeFrameAck builds an RDPGFX_QOE_FRAME_ACKNOWLEDGE_PDU.
// The eight-byte header and frame ID precede these timing fields.
//
//	timestamp:    low 32 bits of frameStartMs (matches FreeRDP semantics)
//	timeDiffSE:   total ms from handleStartFrame to now (decode + display)
//	timeDiffEDR:  ms spent in display callbacks (clamped to u16)
func (h *Handler) qoeFrameAck(frameID uint32, displayMs int64) []byte {
	diffSE := time.Now().UnixMilli() - h.frameStartMs
	if diffSE < 0 || diffSE > 65000 {
		diffSE = 0
	}
	if displayMs < 0 || displayMs > 65000 {
		displayMs = 0
	}
	qoeBuf := make([]byte, 20)
	binary.LittleEndian.PutUint16(qoeBuf[0:2], CmdQoEFrameAcknowledge)
	binary.LittleEndian.PutUint32(qoeBuf[4:8], 20) // pduLength
	binary.LittleEndian.PutUint32(qoeBuf[8:12], frameID)
	binary.LittleEndian.PutUint32(qoeBuf[12:16], uint32(h.frameStartMs&math.MaxUint32))
	binary.LittleEndian.PutUint16(qoeBuf[16:18], uint16(diffSE))
	binary.LittleEndian.PutUint16(qoeBuf[18:20], uint16(displayMs))
	h.log.LogAttrs(context.Background(), slog.LevelDebug, "QoE frame ack",
		slog.Int64("frameId", int64(frameID)),
		slog.Int64("timeDiffSE", diffSE),
		slog.Int64("timeDiffEDR", displayMs))
	return qoeBuf
}

// handleResetGraphics resets surfaces while keeping the bitmap cache.
func (h *Handler) handleResetGraphics(data []byte) {
	if len(data) < 12 {
		return
	}
	w := int(binary.LittleEndian.Uint32(data[0:4]))
	hh := int(binary.LittleEndian.Uint32(data[4:8]))
	if bitmap.RGBABytes(w, hh) == 0 {
		h.log.Warn("graphics reset dimensions exceed limit", "width", w, "height", hh)
		return
	}
	// monitorCount := binary.LittleEndian.Uint32(data[8:12])
	// followed by monitor definitions, pad to 340 bytes

	// Clear all surfaces, output maps, and progressive tile state.
	// NOTE: bitmap cache (h.cache) is NOT cleared — the server expects
	// cached bitmaps to survive ResetGraphics and uses CacheToSurface
	// immediately after creating the new surface.
	for _, surf := range h.surfaces {
		h.pixelBytes -= len(surf.Data)
	}
	h.surfaceMu.Lock()
	clear(h.surfaces)
	h.surfaceMu.Unlock()
	clear(h.outputMap)
	h.closeH264()
	h.progressive = rfx.NewDecoder(h.log)
	h.frameDirtyRects = h.frameDirtyRects[:0]
	clear(h.frameH264)
	h.frameH264 = h.frameH264[:0]
	h.inFrame = false
	// Reset ClearCodec sequence number per MS-RDPEGFX 3.1.8.1.1.
	// Required by MS-RDPEGFX 3.1.8.1.1 on graphics reset.
	if h.clearcodec != nil {
		h.clearcodec.ResetState()
	}

	h.log.LogAttrs(context.Background(), slog.LevelInfo, "graphics reset", slog.Int("width", w), slog.Int("height", hh))

	if h.onResetGraphics != nil {
		h.onResetGraphics(w, hh)
	}
}

// handleCapsConfirm records the negotiated protocol version and goes on
// with a restart.
func (h *Handler) handleCapsConfirm(data []byte) {
	if len(data) < 12 {
		return
	}
	version := binary.LittleEndian.Uint32(data[0:4])
	// capsDataLength := binary.LittleEndian.Uint32(data[4:8])
	// capsData/flags := binary.LittleEndian.Uint32(data[8:12])
	h.log.LogAttrs(context.Background(), slog.LevelInfo, "caps confirmed", sloghex.Hex8("version", version))
	h.offerMu.Lock()
	defer h.offerMu.Unlock()
	first := h.negotiatedCapVersion == 0
	h.negotiatedCapVersion, h.unanswered = version, false
	h.passed.Store(false)
	h.continueRestart(first)
}

// handleDeleteEncodingCtx retains coefficients shared by a surface.
func (h *Handler) handleDeleteEncodingCtx(data []byte) {
	// RDPGFX_DELETE_ENCODING_CONTEXT_PDU:
	//   surfaceId(2) + codecContextId(4)
	if len(data) < 6 {
		return
	}
	surfID := binary.LittleEndian.Uint16(data[0:2])
	ctxID := binary.LittleEndian.Uint32(data[2:6])
	// Progressive tile state is keyed by surfaceId; we cannot selectively
	// clear by codecContextId. This is intentionally a no-op to avoid
	// destroying tile coefficients needed by other encoding contexts.
	h.log.LogAttrs(context.Background(), slog.LevelDebug, "encoding context deleted",
		slog.Int("surfaceId", int(surfID)), slog.Uint64("ctxId", uint64(ctxID)))
}

// DumpSurfaces returns a snapshot of all surfaces as top-down RGBA pixel data.
// Each entry maps surfaceID to (width, height, []byte).
func (h *Handler) DumpSurfaces() map[uint16]struct {
	Width, Height int
	Data          []byte
} {
	h.surfaceMu.Lock()
	defer h.surfaceMu.Unlock()
	result := make(map[uint16]struct {
		Width, Height int
		Data          []byte
	}, len(h.surfaces))
	for id, surf := range h.surfaces {
		w := int(surf.Width)
		hh := int(surf.Height)
		snap := make([]byte, len(surf.Data))
		copy(snap, surf.Data)
		result[id] = struct {
			Width, Height int
			Data          []byte
		}{w, hh, snap}
	}
	return result
}

// handleEvictCacheEntry releases a cached bitmap and its budget.
func (h *Handler) handleEvictCacheEntry(data []byte) {
	if len(data) < 2 {
		return
	}
	cacheSlot := binary.LittleEndian.Uint16(data[0:2])
	if entry := h.cache[cacheSlot]; entry != nil {
		h.pixelBytes -= len(entry.data)
	}
	delete(h.cache, cacheSlot)
}
