// Package disp implements the MS-RDPEDISP (Display Update Virtual Channel
// Extension) protocol for dynamic session resize.
//
// The server opens the display control channel over DRDYNVC. The client
// sends monitor layouts to request a resize. The server then deactivates
// and reactivates the session at the new resolution.
package disp

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"

	"github.com/frostedpinecone/gopher-rdp/util"
)

// ChannelName identifies the dynamic channel for display control.
const ChannelName = "Microsoft::Windows::RDS::DisplayControl"

// PDU type constants.
const (
	TypeCaps          uint32 = 0x00000005
	TypeMonitorLayout uint32 = 0x00000002
)

// CapsPDU represents the server's DISPLAYCONTROL_CAPS_PDU.
type CapsPDU struct {
	MaxNumMonitors uint32
	// MaxMonitorAreaSize is the total pixel limit across all monitors.
	// Larger offers saturate at MaxUint32, above any RDP desktop size.
	MaxMonitorAreaSize uint32
}

// MonitorLayout represents a single monitor in DISPLAYCONTROL_MONITOR_LAYOUT.
type MonitorLayout struct {
	Flags              uint32 // 0x01 = primary
	Left               int32
	Top                int32
	Width              uint32
	Height             uint32
	PhysicalWidth      uint32 // mm
	PhysicalHeight     uint32 // mm
	Orientation        uint32 // 0, 90, 180, 270
	DesktopScaleFactor uint32 // 100-500
	DeviceScaleFactor  uint32 // 100, 140, 180
}

// monitorLayoutSize is the wire size of each monitor entry (40 bytes).
const monitorLayoutSize = 40

// DecodeCaps parses a DISPLAYCONTROL_CAPS_PDU from channel data.
// The eight-byte header precedes the monitor count and two area factors.
func DecodeCaps(data []byte) (*CapsPDU, error) {
	if len(data) < 20 {
		return nil, fmt.Errorf("disp caps PDU too short: %d bytes", len(data))
	}
	pduType := binary.LittleEndian.Uint32(data[0:4])
	if pduType != TypeCaps {
		return nil, fmt.Errorf("disp: expected caps type 0x%08X, got 0x%08X", TypeCaps, pduType)
	}
	length := binary.LittleEndian.Uint32(data[4:8])
	if length < 20 || uint64(length) > uint64(len(data)) {
		return nil, fmt.Errorf("disp: invalid caps length %d for %d bytes", length, len(data))
	}
	count := binary.LittleEndian.Uint32(data[8:12])
	a := binary.LittleEndian.Uint32(data[12:16])
	b := binary.LittleEndian.Uint32(data[16:20])
	// All three fields are 32-bit. Limit the intermediate product
	// before multiplying by the last factor, which can also be zero.
	area := min(uint64(count)*uint64(a), math.MaxUint32) * uint64(b)
	return &CapsPDU{MaxNumMonitors: count, MaxMonitorAreaSize: uint32(min(area, math.MaxUint32))}, nil
}

// newLayout reserves one header and a fixed-size record per monitor.
// The byte count must fit both the wire field and the local slice length.
func newLayout(count int) []byte {
	const maxCount = (min(math.MaxInt, math.MaxUint32) - 16) / monitorLayoutSize
	if count < 0 || count > maxCount {
		return nil
	}
	n := uint32(count)
	size := 16 + n*monitorLayoutSize
	buf := make([]byte, size)
	binary.LittleEndian.PutUint32(buf[0:4], TypeMonitorLayout)
	binary.LittleEndian.PutUint32(buf[4:8], size)
	binary.LittleEndian.PutUint32(buf[8:12], monitorLayoutSize)
	binary.LittleEndian.PutUint32(buf[12:16], n)
	return buf
}

// EncodeMonitorLayout encodes the supplied fields without normalization.
// It returns nil if the layout is too large to represent.
func EncodeMonitorLayout(monitors []MonitorLayout) []byte {
	buf := newLayout(len(monitors))
	if buf == nil {
		return nil
	}
	for i := range monitors {
		monitors[i].encode(buf[16+i*monitorLayoutSize:])
	}
	return buf
}

// encode writes a monitor record, retaining signed coordinate bit patterns.
func (m *MonitorLayout) encode(buf []byte) {
	binary.LittleEndian.PutUint32(buf, m.Flags)
	binary.LittleEndian.PutUint32(buf[4:], uint32(int64(m.Left)&math.MaxUint32))
	binary.LittleEndian.PutUint32(buf[8:], uint32(int64(m.Top)&math.MaxUint32))
	binary.LittleEndian.PutUint32(buf[12:], m.Width)
	binary.LittleEndian.PutUint32(buf[16:], m.Height)
	binary.LittleEndian.PutUint32(buf[20:], m.PhysicalWidth)
	binary.LittleEndian.PutUint32(buf[24:], m.PhysicalHeight)
	binary.LittleEndian.PutUint32(buf[28:], m.Orientation)
	binary.LittleEndian.PutUint32(buf[32:], m.DesktopScaleFactor)
	binary.LittleEndian.PutUint32(buf[36:], m.DeviceScaleFactor)
}

// Handler manages the RDPEDISP protocol over a dynamic virtual channel.
type Handler struct {
	sendFn  func([]byte) error // sends on the RDPEDISP dynamic channel
	log     *slog.Logger
	mu      sync.Mutex
	caps    *CapsPDU
	onReady func() // called once when caps are received
}

// NewHandler creates an RDPEDISP handler.
// sendFn writes data to the display control dynamic channel.
func NewHandler(sendFn func([]byte) error, log *slog.Logger) *Handler {
	return &Handler{sendFn: sendFn, log: log}
}

// ProcessPDU handles data received on the display control dynamic channel.
func (h *Handler) ProcessPDU(data []byte) {
	if len(data) < 4 {
		return
	}
	pduType := binary.LittleEndian.Uint32(data[0:4])
	switch pduType {
	case TypeCaps:
		caps, err := DecodeCaps(data)
		if err != nil {
			h.log.LogAttrs(context.Background(), slog.LevelError, "caps decode error", slog.Any("err", err))
			return
		}
		h.mu.Lock()
		h.caps = caps
		onReady := h.onReady
		h.onReady = nil
		h.mu.Unlock()
		h.log.LogAttrs(context.Background(), slog.LevelInfo, "server caps", slog.Uint64("maxMonitors", uint64(caps.MaxNumMonitors)), slog.Uint64("maxArea", uint64(caps.MaxMonitorAreaSize)))
		if onReady != nil {
			onReady()
		}
	default:
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "unknown PDU type", util.Hex8("type", pduType))
	}
}

// OnReady sets a one-shot callback for server capabilities.
// If caps were already received, fn is called immediately.
func (h *Handler) OnReady(fn func()) {
	h.mu.Lock()
	if h.caps == nil {
		h.onReady = fn
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// Ready returns true after the server has sent its capabilities.
func (h *Handler) Ready() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.caps != nil
}

// Caps returns a snapshot of the server capabilities, or nil before setup.
func (h *Handler) Caps() *CapsPDU {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.caps == nil {
		return nil
	}
	caps := *h.caps
	return &caps
}

// Resize sends a monitor layout PDU requesting a single-monitor resize.
// Width is forced to even (per MS-RDPEDISP requirement) and both
// dimensions are clamped to [200, 8192]. Physical dimensions are computed
// assuming 75 DPI.
func (h *Handler) Resize(width, height uint32) error {
	return h.ResizeMulti([]MonitorLayout{{Flags: MonitorLayoutPrimary, Width: width, Height: height}})
}

// Monitor sizes a layout may request (MS-RDPEDISP 2.2.2.2.1).
const (
	minMonitorSize = 200  // smallest width or height in pixels
	maxMonitorSize = 8192 // largest width or height in pixels
)

// MonitorSize returns the size a layout requests for a monitor of
// width×height pixels: each side clamped to [200, 8192] and the width
// rounded down to an even number. A client that tracks the desktop size
// must store these values, not the ones it asked for.
func MonitorSize(width, height int64) (uint16, uint16) {
	return monitorSide(width) &^ 1, monitorSide(height)
}

// monitorSide clamps one side of a monitor to the permitted range.
func monitorSide(v int64) uint16 {
	if v < minMonitorSize {
		return minMonitorSize
	}
	if v > maxMonitorSize {
		return maxMonitorSize
	}
	return uint16(v)
}

// MonitorLayoutPrimary is the flag for the primary monitor.
const MonitorLayoutPrimary uint32 = 0x01

// Primary monitor errors apply even before the server offers display control.
var (
	ErrPrimaryCount    = errors.New("exactly one primary monitor required")
	ErrPrimaryPosition = errors.New("primary monitor must be at position (0,0)")
)

// ValidatePrimary checks that all coordinates are relative to one
// primary monitor at the origin.
func ValidatePrimary(monitors []MonitorLayout) error {
	found := false
	for _, m := range monitors {
		if m.Flags&MonitorLayoutPrimary == 0 {
			continue
		}
		if found {
			return ErrPrimaryCount
		}
		if m.Left != 0 || m.Top != 0 {
			return ErrPrimaryPosition
		}
		found = true
	}
	if !found {
		return ErrPrimaryCount
	}
	return nil
}

// normalize applies the display channel's dimension and scale defaults.
func (m *MonitorLayout) normalize() {
	w, h := MonitorSize(int64(m.Width), int64(m.Height))
	m.Width, m.Height = uint32(w), uint32(h)

	// Physical dimensions from 75 DPI: px * 25.4 / 75 = px * 254 / 750
	if m.PhysicalWidth == 0 {
		m.PhysicalWidth = (m.Width*254 + 375) / 750
	}
	if m.PhysicalHeight == 0 {
		m.PhysicalHeight = (m.Height*254 + 375) / 750
	}
	if m.DesktopScaleFactor == 0 {
		m.DesktopScaleFactor = 100
	}
	if m.DeviceScaleFactor == 0 {
		m.DeviceScaleFactor = 100
	}
}

// ValidateLayout checks the monitor count, primary position and
// combined pixel area at the dimensions display control will send.
func (caps *CapsPDU) ValidateLayout(monitors []MonitorLayout) error {
	if uint64(len(monitors)) > uint64(caps.MaxNumMonitors) {
		return fmt.Errorf("disp: requested %d monitors, server supports %d", len(monitors), caps.MaxNumMonitors)
	}
	if err := ValidatePrimary(monitors); err != nil {
		return err
	}
	var area uint64
	for _, m := range monitors {
		w, h := MonitorSize(int64(m.Width), int64(m.Height))
		area += uint64(w) * uint64(h)
		if area > uint64(caps.MaxMonitorAreaSize) {
			return fmt.Errorf("disp: layout exceeds the server limit of %d pixels", caps.MaxMonitorAreaSize)
		}
	}
	return nil
}

// ResizeMulti sends a monitor layout PDU for multiple monitors.
// The primary monitor must be at (0,0). Each width is forced even,
// dimensions are clamped to [200, 8192], and physical dimensions are
// computed from 75 DPI when missing. The input is unchanged.
func (h *Handler) ResizeMulti(monitors []MonitorLayout) error {
	caps := h.Caps()
	if caps == nil {
		return fmt.Errorf("disp: not ready (no server caps received)")
	}
	if err := caps.ValidateLayout(monitors); err != nil {
		return err
	}
	data := newLayout(len(monitors))
	if data == nil {
		return fmt.Errorf("disp: layout too large for %d monitors", len(monitors))
	}
	for i, m := range monitors {
		m.normalize()
		m.encode(data[16+i*monitorLayoutSize:])
	}

	h.log.LogAttrs(context.Background(), slog.LevelDebug, "sending monitor layout", slog.Int("monitors", len(monitors)))
	return h.sendFn(data)
}

// ResizeWithDPI sends a monitor layout PDU with DPI scale factors.
func (h *Handler) ResizeWithDPI(width, height, desktopScale, deviceScale uint32) error {
	if desktopScale == 0 {
		desktopScale = 100
	}
	if deviceScale == 0 {
		deviceScale = 100
	}
	sizeW, sizeH := MonitorSize(int64(width), int64(height))
	width, height = uint32(sizeW), uint32(sizeH)
	// Compute physical dimensions from DPI scale
	dpi := float64(96) * float64(desktopScale) / 100.0
	physW := uint32(math.Round(float64(width) * 25.4 / dpi))
	physH := uint32(math.Round(float64(height) * 25.4 / dpi))

	return h.ResizeMulti([]MonitorLayout{{
		Flags:              MonitorLayoutPrimary,
		Width:              width,
		Height:             height,
		PhysicalWidth:      physW,
		PhysicalHeight:     physH,
		DesktopScaleFactor: desktopScale,
		DeviceScaleFactor:  deviceScale,
	}})
}
