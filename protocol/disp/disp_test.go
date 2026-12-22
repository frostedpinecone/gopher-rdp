package disp

import (
	"encoding/binary"
	"log/slog"
	"math"
	"slices"
	"testing"
)

// testLogger captures protocol diagnostics during layout tests.
var testLogger = slog.Default()

// capsOffer builds a complete offer with both area factors.
func capsOffer(count, a, b uint32) []byte {
	var data []byte
	for _, v := range []uint32{TypeCaps, 20, count, a, b} {
		data = binary.LittleEndian.AppendUint32(data, v)
	}
	return data
}

// TestDecodeCaps checks the monitor count and area fields.
func TestDecodeCaps(t *testing.T) {
	for _, tc := range []struct{ count, a, b, want uint32 }{
		{2, 800, 600, 960000},
		{1, 65536, 65536, math.MaxUint32},
		{1 << 30, 1 << 20, 1 << 20, math.MaxUint32},
		{2, 800, 0, 0},
	} {
		caps, err := DecodeCaps(capsOffer(tc.count, tc.a, tc.b))
		if err != nil || caps.MaxNumMonitors != tc.count || caps.MaxMonitorAreaSize != tc.want {
			t.Errorf("offer %+v: caps %+v, error %v", tc, caps, err)
		}
	}
}

// TestDecodeCapsTooShort rejects a partial capability record.
func TestDecodeCapsTooShort(t *testing.T) {
	_, err := DecodeCaps([]byte{0, 0, 0})
	if err == nil {
		t.Error("expected error for short data")
	}
}

// TestDecodeCapsWrongType rejects an unexpected message type.
func TestDecodeCapsWrongType(t *testing.T) {
	data := make([]byte, 20)
	binary.LittleEndian.PutUint32(data[0:4], 0x99)
	_, err := DecodeCaps(data)
	if err == nil {
		t.Error("expected error for wrong type")
	}
}

// TestEncodeMonitorLayout checks the header and a monitor record.
func TestEncodeMonitorLayout(t *testing.T) {
	monitors := []MonitorLayout{
		{
			Flags:              0x01,
			Left:               0,
			Top:                0,
			Width:              1920,
			Height:             1080,
			PhysicalWidth:      530,
			PhysicalHeight:     300,
			Orientation:        0,
			DesktopScaleFactor: 100,
			DeviceScaleFactor:  100,
		},
	}

	data := EncodeMonitorLayout(monitors)

	// Check header
	pduType := binary.LittleEndian.Uint32(data[0:4])
	if pduType != TypeMonitorLayout {
		t.Errorf("type = 0x%08X, want 0x%08X", pduType, TypeMonitorLayout)
	}

	totalLen := binary.LittleEndian.Uint32(data[4:8])
	expectedLen := uint32(16 + monitorLayoutSize)
	if totalLen != expectedLen {
		t.Errorf("totalLen = %d, want %d", totalLen, expectedLen)
	}

	layoutSize := binary.LittleEndian.Uint32(data[8:12])
	if layoutSize != monitorLayoutSize {
		t.Errorf("layoutSize = %d, want %d", layoutSize, monitorLayoutSize)
	}

	numMonitors := binary.LittleEndian.Uint32(data[12:16])
	if numMonitors != 1 {
		t.Errorf("numMonitors = %d, want 1", numMonitors)
	}

	// Check first monitor
	off := 16
	flags := binary.LittleEndian.Uint32(data[off:])
	if flags != 0x01 {
		t.Errorf("flags = 0x%08X, want 0x01", flags)
	}
	w := binary.LittleEndian.Uint32(data[off+12:])
	if w != 1920 {
		t.Errorf("width = %d, want 1920", w)
	}
	h := binary.LittleEndian.Uint32(data[off+16:])
	if h != 1080 {
		t.Errorf("height = %d, want 1080", h)
	}
	dScale := binary.LittleEndian.Uint32(data[off+32:])
	if dScale != 100 {
		t.Errorf("desktopScaleFactor = %d, want 100", dScale)
	}
}

// TestEncodeMonitorLayoutMultiple checks the size of a display pair.
func TestEncodeMonitorLayoutMultiple(t *testing.T) {
	monitors := []MonitorLayout{
		{Flags: 0x01, Width: 1920, Height: 1080},
		{Flags: 0x00, Left: 1920, Width: 1920, Height: 1080},
	}
	data := EncodeMonitorLayout(monitors)
	expectedLen := 16 + 2*monitorLayoutSize
	if len(data) != expectedLen {
		t.Errorf("length = %d, want %d", len(data), expectedLen)
	}
	numMonitors := binary.LittleEndian.Uint32(data[12:16])
	if numMonitors != 2 {
		t.Errorf("numMonitors = %d, want 2", numMonitors)
	}
}

// TestHandlerProcessCaps checks readiness after capability exchange.
func TestHandlerProcessCaps(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, testLogger)
	if h.Ready() {
		t.Error("should not be ready before caps")
	}

	h.ProcessPDU(capsOffer(4, 1920, 1080))

	if !h.Ready() {
		t.Error("should be ready after caps")
	}
	if h.Caps().MaxNumMonitors != 4 {
		t.Errorf("maxMonitors = %d, want 4", h.Caps().MaxNumMonitors)
	}
}

// TestHandlerResizeMulti checks positions and physical dimensions.
func TestHandlerResizeMulti(t *testing.T) {
	var sent []byte
	h := NewHandler(func(data []byte) error {
		sent = make([]byte, len(data))
		copy(sent, data)
		return nil
	}, testLogger)

	h.ProcessPDU(capsOffer(16, 1920, 1080))

	monitors := []MonitorLayout{
		{Flags: MonitorLayoutPrimary, Width: 1920, Height: 1080},
		{Flags: 0, Left: 1920, Width: 1920, Height: 1080},
	}
	if err := h.ResizeMulti(monitors); err != nil {
		t.Fatalf("ResizeMulti error: %v", err)
	}
	if sent == nil {
		t.Fatal("no PDU sent")
	}

	numMonitors := binary.LittleEndian.Uint32(sent[12:16])
	if numMonitors != 2 {
		t.Errorf("numMonitors = %d, want 2", numMonitors)
	}

	// Check first monitor width (forced even)
	off := 16
	w1 := binary.LittleEndian.Uint32(sent[off+12:])
	if w1 != 1920 {
		t.Errorf("monitor1 width = %d, want 1920", w1)
	}

	// Check second monitor position
	off2 := 16 + monitorLayoutSize
	left2 := int32(binary.LittleEndian.Uint32(sent[off2+4:]))
	if left2 != 1920 {
		t.Errorf("monitor2 left = %d, want 1920", left2)
	}

	// Physical dimensions should be auto-computed (non-zero)
	physW := binary.LittleEndian.Uint32(sent[off+20:])
	if physW == 0 {
		t.Error("monitor1 physicalWidth should be non-zero")
	}
}

// TestHandlerResizeMultiNoPrimary requires a primary monitor.
func TestHandlerResizeMultiNoPrimary(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, testLogger)

	h.ProcessPDU(capsOffer(16, 1920, 1080))

	monitors := []MonitorLayout{
		{Flags: 0, Width: 1920, Height: 1080},
		{Flags: 0, Left: 1920, Width: 1920, Height: 1080},
	}
	if err := h.ResizeMulti(monitors); err == nil {
		t.Error("expected error when no primary monitor")
	}
}

// TestHandlerResizeMultiConstraints checks even width and height limits.
func TestHandlerResizeMultiConstraints(t *testing.T) {
	var sent []byte
	h := NewHandler(func(data []byte) error {
		sent = make([]byte, len(data))
		copy(sent, data)
		return nil
	}, testLogger)

	h.ProcessPDU(capsOffer(16, 1920, 1080))

	// Odd width and out-of-range dimensions
	monitors := []MonitorLayout{
		{Flags: MonitorLayoutPrimary, Width: 1921, Height: 100}, // odd width, too small height
	}
	if err := h.ResizeMulti(monitors); err != nil {
		t.Fatalf("ResizeMulti error: %v", err)
	}

	off := 16
	w := binary.LittleEndian.Uint32(sent[off+12:])
	if w != 1920 { // 1921 forced even → 1920
		t.Errorf("width = %d, want 1920 (forced even)", w)
	}
	hh := binary.LittleEndian.Uint32(sent[off+16:])
	if hh != 200 { // 100 clamped to 200
		t.Errorf("height = %d, want 200 (clamped)", hh)
	}
}

// TestHandlerResize checks readiness and a single-monitor request.
func TestHandlerResize(t *testing.T) {
	var sent []byte
	h := NewHandler(func(data []byte) error {
		sent = make([]byte, len(data))
		copy(sent, data)
		return nil
	}, testLogger)

	// Should fail before caps
	if err := h.Resize(1920, 1080); err == nil {
		t.Error("expected error before caps received")
	}

	h.ProcessPDU(capsOffer(16, 1920, 1080))

	if err := h.Resize(2560, 1440); err != nil {
		t.Fatalf("Resize error: %v", err)
	}
	if sent == nil {
		t.Fatal("no PDU sent")
	}

	pduType := binary.LittleEndian.Uint32(sent[0:4])
	if pduType != TypeMonitorLayout {
		t.Errorf("type = 0x%08X, want MonitorLayout", pduType)
	}
	off := 16
	w := binary.LittleEndian.Uint32(sent[off+12:])
	if w != 2560 {
		t.Errorf("width = %d, want 2560", w)
	}
	hh := binary.LittleEndian.Uint32(sent[off+16:])
	if hh != 1440 {
		t.Errorf("height = %d, want 1440", hh)
	}
}

// TestCapsLength checks readiness and callback timing for short records.
func TestCapsLength(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, testLogger)
	called := 0
	h.OnReady(func() {
		called++
		if !h.Ready() || h.Caps().MaxNumMonitors != 2 {
			t.Error("capabilities unavailable in callback")
		}
	})
	data := capsOffer(2, 800, 600)
	for _, length := range []uint32{16, 19, 21} {
		binary.LittleEndian.PutUint32(data[4:], length)
		h.ProcessPDU(data)
		if h.Ready() || called != 0 {
			t.Errorf("invalid length %d triggered readiness", length)
		}
	}
	binary.LittleEndian.PutUint32(data[4:], 20)
	h.ProcessPDU(data[:16])
	if h.Ready() || called != 0 {
		t.Error("missing area factor triggered readiness")
	}
	h.ProcessPDU(data)
	h.ProcessPDU(data)
	if !h.Ready() || called != 1 {
		t.Fatalf("ready %t, calls %d", h.Ready(), called)
	}
}

// TestLayoutBounds checks the count and signed coordinate boundaries.
func TestLayoutBounds(t *testing.T) {
	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		sent = append(sent, data)
		return nil
	}, testLogger)
	h.ProcessPDU(capsOffer(2, 1920, 1080))
	input := []MonitorLayout{
		{Flags: MonitorLayoutPrimary, Width: 801, Height: 600},
		{Left: -1024, Top: -50, Width: 1024, Height: 768},
	}
	before := slices.Clone(input)
	if err := h.ResizeMulti(input); err != nil || len(sent) != 1 {
		t.Fatalf("valid layout: writes %d, err %v", len(sent), err)
	}
	if !slices.Equal(input, before) || binary.LittleEndian.Uint32(sent[0][28:]) != 800 {
		t.Fatalf("width normalization changed input or missed output: %+v", input)
	}
	record := sent[0][16+monitorLayoutSize:]
	if binary.LittleEndian.Uint32(record[4:]) != 0xfffffc00 || binary.LittleEndian.Uint32(record[8:]) != 0xffffffce {
		t.Fatalf("negative coordinates encoded as %x", record[4:12])
	}
	caps := h.Caps()
	caps.MaxNumMonitors = 3
	if h.Caps().MaxNumMonitors != 2 {
		t.Fatal("editing the snapshot changed the negotiated monitor count")
	}
	three := []MonitorLayout{input[0], input[1], {Left: 800, Width: 1024, Height: 768}}
	if err := h.ResizeMulti(three); err == nil || len(sent) != 1 {
		t.Fatalf("above monitor limit: writes %d, err %v", len(sent), err)
	}
	for _, offset := range [][2]int32{{32, 0}, {0, -32}} {
		input[0].Left, input[0].Top = offset[0], offset[1]
		if err := h.ResizeMulti(input); err == nil || len(sent) != 1 {
			t.Errorf("primary at %v: writes %d, err %v", offset, len(sent), err)
		}
	}
	if buf := newLayout(math.MaxUint32/monitorLayoutSize + 1); buf != nil {
		t.Fatalf("oversized layout allocated %d bytes", len(buf))
	}
}

// TestLayoutArea checks the sum of normalized monitor areas. Each
// control fills the offer exactly, then two extra pixels of width exceed it.
func TestLayoutArea(t *testing.T) {
	for _, tc := range []struct {
		name string
		send func(*Handler, uint32) error
	}{
		{"single", func(h *Handler, w uint32) error { return h.Resize(w, 600) }},
		{"scaled", func(h *Handler, w uint32) error { return h.ResizeWithDPI(w, 600, 150, 140) }},
		{"pair", func(h *Handler, w uint32) error {
			return h.ResizeMulti([]MonitorLayout{
				{Flags: MonitorLayoutPrimary, Width: 200, Height: 600},
				{Left: 200, Width: w - 200, Height: 600},
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			h := NewHandler(func([]byte) error {
				writes++
				return nil
			}, testLogger)
			h.ProcessPDU(capsOffer(2, 400, 600))
			if err := tc.send(h, 801); err != nil || writes != 1 {
				t.Fatalf("at limit: writes %d, err %v", writes, err)
			}
			if err := tc.send(h, 802); err == nil || writes != 1 {
				t.Errorf("over limit: writes %d, err %v", writes, err)
			}
		})
	}
}

// TestMonitorSize checks both limits of each side and the even width.
func TestMonitorSize(t *testing.T) {
	for _, tc := range []struct {
		w, h         int64
		wantW, wantH uint16
	}{
		{199, 199, 200, 200},
		{200, 8192, 200, 8192},
		{201, 201, 200, 201},
		{8193, 8193, 8192, 8192},
		{-5, 1 << 40, 200, 8192},
	} {
		if w, h := MonitorSize(tc.w, tc.h); w != tc.wantW || h != tc.wantH {
			t.Errorf("MonitorSize(%d, %d) = %dx%d, want %dx%d", tc.w, tc.h, w, h, tc.wantW, tc.wantH)
		}
	}
}
