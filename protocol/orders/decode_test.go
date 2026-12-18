package orders

import (
	"bytes"
	"slices"
	"testing"
)

// completePrimaryOrders supplies one fully populated order for each
// supported primary type. Keep wire flags independent of the decoder.
func completePrimaryOrders() [][]byte {
	xy := []byte{1, 0, 2, 0}
	rect := []byte{1, 0, 2, 0, 3, 0, 4, 0}
	colors := []byte{5, 6, 7, 8, 9, 10}
	brush := []byte{11, 12, 3, 14, 15, 16, 17, 18, 19, 20, 21}
	blt := slices.Concat(rect, []byte{0xcc, 8, 0, 9, 0})
	text := slices.Concat([]byte{1, 4, 2}, colors, rect, rect, xy, []byte{2, 7, 8})
	points := []byte{1, 3, 0, 5, 6}
	return [][]byte{
		slices.Concat([]byte{9, 0, 0x1f}, rect, []byte{0xcc}),
		slices.Concat([]byte{9, 1, 0xff, 0x0f}, rect, []byte{0xcc}, colors, brush),
		slices.Concat([]byte{9, 2, 0x7f}, blt),
		slices.Concat([]byte{9, 9, 0xff, 3, 1, 0}, rect, colors[:3], []byte{13, 0, 1}, colors[3:]),
		slices.Concat([]byte{9, 10, 0x7f}, rect, colors[:3]),
		slices.Concat([]byte{9, 11, 0x3f, 4, 3, 2, 1}, rect, []byte{1}),
		slices.Concat([]byte{9, 13, 0xff, 1, 2, 0}, blt, []byte{23, 1}),
		slices.Concat([]byte{9, 14, 0xff, 0xff, 0, 2, 0}, blt, colors, brush, []byte{23, 1}),
		slices.Concat([]byte{9, 19, 0xff, 0x7f}, text),
		slices.Concat([]byte{9, 20, 0x7f}, xy, []byte{13, 1}, colors[:3], points),
		slices.Concat([]byte{9, 21, 0xff, 0x1f}, xy, []byte{13, 1}, colors, brush, points),
		slices.Concat([]byte{9, 22, 0x7f}, xy, []byte{13, 1, 0}, colors[:3], points),
		slices.Concat([]byte{9, 24, 0xff, 0x7f}, text),
		slices.Concat([]byte{9, 25, 0x7f}, rect, []byte{13, 1}, colors[:3]),
		slices.Concat([]byte{9, 26, 0xff, 0x1f}, rect, []byte{13, 1}, colors, brush),
		slices.Concat([]byte{9, 27, 0xff, 0xff, 0x3f, 1, 2, 4, 1}, colors, rect, rect, brush, xy, []byte{2, 7, 8}),
	}
}

// decodeBatch records order metadata before the decoder reuses it.
// The caller keeps the backing input alive throughout each test.
func decodeBatch(t *testing.T, state *DecoderState, data []byte, count int) []Order {
	t.Helper()
	seen := make([]Order, 0, count)
	DecodeOrders(state, data, count, func(_ *DecoderState, o *Order) {
		if cap(o.SecData) != len(o.SecData) {
			t.Fatalf("secondary payload exposes %d bytes past its end", cap(o.SecData)-len(o.SecData))
		}
		seen = append(seen, *o)
	})
	return seen
}

// checkRejectedOrder checks both the callback and the saved history.
func checkRejectedOrder(t *testing.T, data []byte) {
	t.Helper()
	state := InitialState()
	state.Bounds.Left = 11
	before := state
	if got := decodeBatch(t, &state, data, 1); len(got) != 0 || state.DebugBailReason == "" {
		t.Fatalf("expected rejection of %x, got %v and %q", data, got, state.DebugBailReason)
	}
	state.DebugBailReason = ""
	if state != before {
		t.Fatalf("incomplete order %x changed the saved state", data)
	}
}

// TestPrimaryOrderLengths checks alignment with the next order and
// rejects every proper prefix, including partial multibyte fields.
func TestPrimaryOrderLengths(t *testing.T) {
	for _, packet := range completePrimaryOrders() {
		state := InitialState()
		data := slices.Concat(packet, []byte{9, 0, 0x10, 0x55})
		seen := decodeBatch(t, &state, data, 2)
		if len(seen) != 2 || seen[0].Type != packet[1] || seen[1].Type != 0 || state.DstBlt.Rop != 0x55 {
			t.Fatalf("lost order boundary after %x, got %v and %q", packet, seen, state.DebugBailReason)
		}
		for i := range packet {
			checkRejectedOrder(t, packet[:i])
		}
	}
}

// TestOrderHistory exercises the implicit type, shared bounds, signed
// deltas, and zero, one and two omitted field flag bytes.
func TestOrderHistory(t *testing.T) {
	state := InitialState()
	first := []byte{0x45, 0x1f, 0x0f, 1, 0, 2, 0, 90, 0, 80, 0, 10, 0, 20, 0, 30, 0, 40, 0, 0xcc}
	seen := decodeBatch(t, &state, first, 1)
	if len(seen) != 1 || seen[0].Type != 1 || seen[0].FieldFlags != 31 || !seen[0].HasBounds ||
		state.Bounds != (Bounds{1, 2, 90, 80}) {
		t.Fatalf("first order = %v, bounds = %v", seen, state.Bounds)
	}
	for i := range first {
		checkRejectedOrder(t, first[:i])
	}

	// Left and right use deltas, top and bottom use absolute words.
	update := []byte{0x55, 3, 0x5a, 0xff, 0xfe, 0xff, 1, 70, 0, 0x80, 0x7f, 0xa5}
	seen = decodeBatch(t, &state, update, 2)
	want := PatBltState{Left: -118, Top: 147, Width: 30, Height: 40, Rop: 0xcc}
	if len(seen) != 2 || !seen[1].HasBounds || seen[1].FieldFlags != 0 ||
		state.Bounds != (Bounds{0, -2, 91, 70}) || state.PatBlt != want {
		t.Fatalf("updated orders = %v, bounds = %v, PatBlt = %+v", seen, state.Bounds, state.PatBlt)
	}

	// A delta takes precedence when both left bits are set. DstBlt
	// has type zero, which must remain valid for the next order.
	seen = decodeBatch(t, &state, []byte{0x4d, 0, 0x11, 5, 0x41}, 2)
	if len(seen) != 2 || seen[1].Type != 0 || seen[1].HasBounds || state.Bounds != (Bounds{5, -2, 91, 70}) {
		t.Fatalf("DstBlt orders = %v, bounds = %v", seen, state.Bounds)
	}
}

// TestMem3BltFields checks the last fields of a compressed Mem3Blt
// followed by an order omitting all three flag bytes.
func TestMem3BltFields(t *testing.T) {
	state := InitialState()
	state.Mem3Blt.Left = 10
	data := []byte{
		0x59, 14, 3, 0xc3, // cache ID, left, colors, brush extra, index
		2, 1, 0xfe, 1, 2, 3, 4, 5, 6, 11, 12, 13, 14, 15, 16, 17, 23, 1,
		0xc1,
	}
	seen := decodeBatch(t, &state, data, 2)
	want := Mem3BltState{
		CacheID: 0x102, Left: 8, BackColor: 0x030201, ForeColor: 0x060504,
		BrushExtra: [7]byte{11, 12, 13, 14, 15, 16, 17}, CacheIndex: 0x117,
	}
	if len(seen) != 2 || seen[0].FieldFlags != 0xc303 || seen[1].FieldFlags != 0 || state.Mem3Blt != want {
		t.Fatalf("Mem3Blt orders = %v, fields = %+v", seen, state.Mem3Blt)
	}
}

// TestTruncatedBatch checks recovery after a complete DstBlt followed
// by an OpaqueRect with new bounds and only half its top coordinate.
func TestTruncatedBatch(t *testing.T) {
	state := InitialState()
	data := []byte{9, 0, 1, 10, 0, 0x0d, 10, 3, 1, 3, 0, 7, 0, 0}
	seen := decodeBatch(t, &state, data, 2)
	if len(seen) != 1 || seen[0].Type != 0 || state.DebugBailReason == "" {
		t.Fatalf("orders = %v, reason = %q", seen, state.DebugBailReason)
	}
	state.DebugBailReason = ""
	want := DecoderState{DstBlt: DstBltState{Left: 10}}
	if state != want {
		t.Fatal("partial OpaqueRect changed the previous order, bounds or fields")
	}
	state.DebugBailReason = "previous failure"
	seen = decodeBatch(t, &state, []byte{0x11, 1, 0xff}, 1)
	if len(seen) != 1 || state.DstBlt.Left != 9 || state.DebugBailReason != "" {
		t.Fatalf("recovered left = %d, reason = %q", state.DstBlt.Left, state.DebugBailReason)
	}
}

// TestTextOrderFields distinguishes fixed-width GlyphIndex coordinates
// from the independent delta histories of FastIndex and FastGlyph.
func TestTextOrderFields(t *testing.T) {
	state := InitialState()
	state.FastIndex.X = 11
	state.FastGlyph.X = 21
	data := []byte{
		0x19, 0x1b, 1, 0, 0x38, 3, 0xfe, 0xff, 5, 0, 2, 7, 8,
		0x19, 0x13, 1, 0x70, 4, 0xff, 6, 1, 9,
		0x19, 0x18, 1, 0x70, 5, 1, 0xfe, 1, 10,
	}
	seen := decodeBatch(t, &state, data, 3)
	if len(seen) != 3 {
		t.Fatalf("text orders = %v, reason = %q", seen, state.DebugBailReason)
	}
	clear(data)
	if state.GlyphIndex != (GlyphIndexState{CacheID: 3, X: -2, Y: 5, VarLen: 2, VarBytes: [256]byte{7, 8}}) {
		t.Fatal("incorrect GlyphIndex position or list")
	}
	if state.FastIndex != (FastIndexState{CacheID: 4, X: 10, Y: 6, VarLen: 1, VarBytes: [256]byte{9}}) ||
		state.FastGlyph != (FastIndexState{CacheID: 5, X: 22, Y: -2, VarLen: 1, VarBytes: [256]byte{10}}) {
		t.Fatal("incorrect FastIndex or FastGlyph history")
	}

	before := state
	seen = decodeBatch(t, &state, []byte{0x11, 1, 0x70, 6, 1, 2, 3, 99}, 1)
	if len(seen) != 0 || state.DebugBailReason == "" {
		t.Fatal("accepted a truncated FastGlyph list")
	}
	state.DebugBailReason = ""
	if state != before {
		t.Fatal("a truncated list changed the cache ID, position or glyphs")
	}
}

// TestOrderFraming checks boundaries and callback fields across classes.
func TestOrderFraming(t *testing.T) {
	data := []byte{
		0x36, 0, 0, 0, 0, // frame start
		0x02, 0xff, 0xff, // screen surface
		0x45, 1, 1, 3, 0, 4, 0, // bounded PatBlt
		3, 0xfb, 0xff, 0x34, 0x12, 3, 7, 8, // short secondary order
		0x81, // reuse PatBlt
	}
	state := InitialState()
	seen := decodeBatch(t, &state, data, 5)
	if len(seen) != 3 || !seen[0].HasBounds || state.PatBlt.Left != 4 {
		t.Fatalf("orders = %v, reason = %q", seen, state.DebugBailReason)
	}
	if o := seen[1]; !o.IsSecondary || o.SecondaryType != 3 || o.ExtraFlags != 0x1234 ||
		!bytes.Equal(o.SecData, []byte{7, 8}) || o.HasBounds || o.FieldFlags != 0 || o.Type != 0 {
		t.Fatalf("secondary order = %+v", o)
	}
	if o := seen[2]; o.Type != 1 || o.IsSecondary || o.ExtraFlags != 0 || o.SecondaryType != 0 || o.SecData != nil {
		t.Fatalf("repeated primary order = %+v", o)
	}
}

// TestInvalidOrders rejects unsupported targets and impossible lengths.
func TestInvalidOrders(t *testing.T) {
	for _, data := range [][]byte{
		{0}, {0xfe, 0}, {2, 1, 0}, {2, 0xff}, {0x36, 1, 0, 0},
		{3, 0xf8, 0xff, 0, 0, 3}, {3, 0xfb, 0xff, 0, 0, 3, 7},
		{9, 3}, {9, 0xff}, {0x89, 0}, {9, 14, 0, 0, 1, 0, 0},
	} {
		checkRejectedOrder(t, data)
	}
}

// TestOrderColors checks channel expansion and indexed color fallback.
func TestOrderColors(t *testing.T) {
	palette := [256][3]byte{7: {31, 32, 33}}
	for _, tc := range []struct {
		depth   int
		color   uint32
		palette *[256][3]byte
		want    [3]byte
	}{
		{8, 0x107, &palette, [3]byte{31, 32, 33}},
		{8, 7, nil, [3]byte{7, 7, 7}},
		{15, 0x8000 | 17<<10 | 9<<5 | 5, nil, [3]byte{140, 74, 41}},
		{16, 17<<11 | 33<<5 | 5, nil, [3]byte{140, 134, 41}},
		{24, 0x123456, nil, [3]byte{86, 52, 18}},
	} {
		r, g, b := ColourToRGBA(tc.color, tc.depth, tc.palette)
		if got := [3]byte{r, g, b}; got != tc.want {
			t.Errorf("%d bpp color %#x = %v, want %v", tc.depth, tc.color, got, tc.want)
		}
	}
}
