package rdp

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/caps"
	"github.com/frostedpinecone/gopher-rdp/protocol/orders"
)

// reviewSecondary encodes the signed length relative to the 13-byte base.
func reviewSecondary(kind byte, flags uint16, body []byte) []byte {
	header := binary.LittleEndian.AppendUint16([]byte{3}, uint16(len(body)-7))
	header = binary.LittleEndian.AppendUint16(header, flags)
	return append(append(header, kind), body...)
}

// reviewDraw sends a complete fast-path order batch through the client.
func reviewDraw(t *testing.T, c *Client, batch ...[]byte) {
	t.Helper()
	c.logFp = discardLogger
	packet := binary.LittleEndian.AppendUint16(nil, uint16(len(batch)))
	c.handleOrders(append(packet, slices.Concat(batch...)...), true)
	if c.orderState.DebugBailReason != "" {
		t.Fatal(c.orderState.DebugBailReason)
	}
}

// reviewCopy selects a rectangle from bitmap 0 of cache 0 with SRCCOPY.
func reviewCopy(kind, palette, height, sourceY byte) []byte {
	header := []byte{9, 13, 0xff, 1}
	if kind == 14 {
		header = []byte{0x49, 14, 0xff, 0x80}
	}
	return append(header, 0, palette, 0, 0, 0, 0, 4, 0, height, 0, 0xcc, 0, 0, sourceY, 0, 0, 0)
}

// TestReviewOrdersSourceY checks the inverted source Y of MS-RDPEGDI
// 2.2.2.2.1.1.2.9 and 2.2.2.2.1.1.2.10 before any clipping.
func TestReviewOrdersSourceY(t *testing.T) {
	bottom, top := [4]byte{51, 52, 53, 255}, [4]byte{21, 22, 23, 255}
	body := slices.Concat([]byte{4, 2, 24, 0}, bytes.Repeat([]byte{53, 52, 51}, 4), bytes.Repeat([]byte{23, 22, 21}, 4))
	for _, kind := range []byte{13, 14} {
		f := newDrawFixture(t, 4, 2)
		reviewDraw(t, f.c, reviewSecondary(4, 0x28, body), reviewCopy(kind, 0, 2, 0))
		f.expectUpdate([4]int{0, 0, 4, 2})
		if f.pixel(0, 0) != top || f.pixel(0, 1) != bottom {
			t.Fatalf("order %d full copy: %v %v", kind, f.pixel(0, 0), f.pixel(0, 1))
		}
		for y, want := range [][4]byte{bottom, top} {
			f.updates = nil
			reviewDraw(t, f.c, reviewCopy(kind, 0, 1, byte(y)))
			f.expectUpdate([4]int{0, 0, 4, 1})
			if got := f.pixel(0, 0); got != want {
				t.Errorf("order %d source Y %d: %v, want %v", kind, y, got, want)
			}
		}
	}
}

// TestReviewOrdersColorTable draws one indexed bitmap with two different
// cached tables. Both entries differ from the current screen palette.
func TestReviewOrdersColorTable(t *testing.T) {
	f := newDrawFixture(t, 4, 1)
	f.c.serverBpp = 8
	f.c.framebuf.Palette[7] = rgb{11, 12, 13}
	table := func(id, gray byte) []byte {
		body := make([]byte, 3+256*4)
		body[0], body[2] = id, 1
		copy(body[3+7*4:], []byte{gray, gray, gray, 0})
		return reviewSecondary(1, 0, body)
	}
	reviewDraw(t, f.c, table(1, 70), table(5, 90), reviewSecondary(4, 0x18, []byte{4, 1, 4, 0, 7, 7, 7, 7}))
	if entry := f.c.bitmapCache.Get(0, 0); entry == nil || entry.Width != 4 || entry.Height != 1 {
		t.Fatal("indexed bitmap missing")
	}
	for _, kind := range []byte{13, 14} {
		for _, tc := range [][2]byte{{1, 70}, {5, 90}} {
			f.updates = nil
			reviewDraw(t, f.c, reviewCopy(kind, tc[0], 1, 0))
			f.expectUpdate([4]int{0, 0, 4, 1})
			want := [4]byte{tc[1], tc[1], tc[1], 255}
			if got := f.pixel(0, 0); got != want {
				t.Errorf("order %d palette %d: %v, want %v", kind, tc[0], got, want)
			}
		}
	}
}

// reviewPattern selects brush 5 with the given wire format.
func reviewPattern(style byte) []byte {
	return []byte{9, 1, 0xff, 7, 0, 0, 0, 0, 2, 0, 1, 0, 0xf0, 1, 2, 3, 4, 5, 6, 0, 0, style, 5}
}

// TestReviewOrdersBrushSlots checks both insertion orders and confirms
// that the first brush draws correctly before the other cache is filled.
func TestReviewOrdersBrushSlots(t *testing.T) {
	mono := reviewSecondary(7, 0, append([]byte{5, 1, 8, 8, 0, 8}, bytes.Repeat([]byte{0xaa}, 8)...))
	color := reviewSecondary(7, 0, slices.Concat([]byte{5, 5, 8, 8, 0, 28}, make([]byte, 16),
		[]byte{7, 7, 7, 1, 1, 1, 2, 2, 2, 3, 3, 3}))
	for _, tc := range []struct {
		first, second []byte
		style         byte
		want          [4]byte
	}{
		{mono, color, 0x81, [4]byte{4, 5, 6, 255}},
		{color, mono, 0x85, [4]byte{7, 7, 7, 255}},
	} {
		f := newDrawFixture(t, 2, 1)
		for i, packet := range [][]byte{tc.first, tc.second} {
			f.updates = nil
			reviewDraw(t, f.c, packet, reviewPattern(tc.style))
			f.expectUpdate([4]int{0, 0, 2, 1})
			if got := f.pixel(1, 0); got != tc.want {
				if i == 0 {
					t.Fatalf("style %#x alone: %v, want %v", tc.style, got, tc.want)
				}
				t.Errorf("style %#x after other format: %v, want %v", tc.style, got, tc.want)
			}
		}
	}
}

// TestReviewOrdersBrushDepth compares red in RGB565 and RGB555 using
// format 4 in the four-entry translation table.
func TestReviewOrdersBrushDepth(t *testing.T) {
	for _, depth := range []int{16, 15} {
		f := newDrawFixture(t, 2, 1)
		f.c.serverBpp = depth
		high := byte(0xf8)
		if depth == 15 {
			high = 0x7c
		}
		body := slices.Concat([]byte{5, 4, 8, 8, 0, 24}, make([]byte, 16), []byte{0, high, 1, 0, 2, 0, 3, 0})
		reviewDraw(t, f.c, reviewSecondary(7, 0, body), reviewPattern(0x84))
		f.expectUpdate([4]int{0, 0, 2, 1})
		if got := f.pixel(0, 0); got != [4]byte{255, 0, 0, 255} {
			t.Errorf("%d bpp red = %v", depth, got)
		}
	}
}

// TestReviewOrdersBounds uses identical bounds for a tiled rectangle
// and a line drawn directly on the framebuffer.
func TestReviewOrdersBounds(t *testing.T) {
	bounds := []byte{15, 1, 0, 0, 0, 2, 0, 0, 0}
	rect := slices.Concat([]byte{13, 10, 0x7f}, bounds, []byte{0, 0, 0, 0, 5, 0, 1, 0, 255, 0, 0})
	line := slices.Concat([]byte{13, 9, 0xff, 3}, bounds, []byte{
		1, 0, 0, 0, 0, 0, 4, 0, 0, 0, 0, 0, 0, 13, 0, 1, 255, 0, 0,
	})
	for _, packet := range [][]byte{rect, line} {
		f := newDrawFixture(t, 5, 1)
		reviewDraw(t, f.c, packet)
		if f.c.orderState.Bounds != (orders.Bounds{Left: 1, Right: 2}) || len(f.updates) != 1 {
			t.Fatalf("order %d bounds %+v, updates %d", packet[1], f.c.orderState.Bounds, len(f.updates))
		}
		for _, x := range []int{1, 2} {
			if f.pixel(x, 0) != [4]byte{255, 0, 0, 255} {
				t.Fatalf("order %d missed interior pixel %d", packet[1], x)
			}
		}
		edge := f.pixel(0, 0)
		if got, want := rgb(edge[:3]), startColor(0, 0); got != want {
			t.Errorf("order %d painted x=0: %v, want %v", packet[1], got, want)
		}
		f.expectUpdate([4]int{1, 0, 2, 1})
	}
}

// TestReviewOrdersLateGlyph compares the same later reference with
// and without a display callback during initial inline glyph storage.
func TestReviewOrdersLateGlyph(t *testing.T) {
	inline := []byte{
		9, 24, 0xff, 0x7f, 2, 0, 1, 1, 2, 3, 9, 8, 7,
		0, 0, 0, 0, 2, 0, 1, 0,
		0, 0, 15, 0, 0, 0, 0, 0x80,
		0, 0, 0, 0, 11, 42, 0, 0, 1, 1, 0x80, 0, 0, 0, 65, 0,
	}
	for _, early := range []bool{true, false} {
		f := newDrawFixture(t, 2, 1)
		fn := f.c.onBitmap
		if !early {
			f.c.OnBitmap(nil)
		}
		reviewDraw(t, f.c, inline)
		want := 0
		if early {
			want = 1
		}
		if f.c.orderState.FastGlyph.VarLen != 11 || len(f.updates) != want {
			t.Fatalf("early=%t: first glyph length %d, updates %d", early, f.c.orderState.FastGlyph.VarLen, len(f.updates))
		}
		f.c.OnBitmap(fn)
		f.updates = nil
		// Move to x=1 and reference the same glyph by index only.
		f.c.handleUpdatePDU([]byte{0, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0x50, 1, 0, 1, 42})
		if f.c.orderState.DebugBailReason != "" || f.c.orderState.FastGlyph.X != 1 || f.c.orderState.FastGlyph.VarLen != 1 {
			t.Fatal("slow-path glyph reference missing")
		}
		f.expectUpdate([4]int{0, 0, 2, 1})
		if got := f.pixel(1, 0); got != [4]byte{1, 2, 3, 255} {
			t.Errorf("early=%t: replay gave %v, glyph cached=%t", early, got, f.c.glyphCache.Get(2, 42) != nil)
		}
	}
}

// TestReviewOrdersCapabilities checks the last offered slot in each
// sample before trying the next slot, using the actual Confirm Active.
func TestReviewOrdersCapabilities(t *testing.T) {
	c, conn := connectedClient(t)
	c.logFp = discardLogger
	conn.input.Reset(slices.Concat(rdptest.DesktopDemandActive(640, 480, 16), rdptest.Synchronize(),
		rdptest.Cooperate(), rdptest.FontMap()))
	if err := c.handleCapabilitiesExchange(); err != nil {
		t.Fatal(err)
	}
	confirm := conn.packets[len(conn.packets)-1]
	bm, gc := caps.EncodeBitmapCacheV2(), caps.EncodeGlyphCache()
	if !bytes.Contains(confirm, bm) || !bytes.Contains(confirm, gc) ||
		bm[7] != 3 || binary.LittleEndian.Uint32(bm[8:]) != 120 ||
		binary.LittleEndian.Uint16(gc[40:]) != 64 || binary.LittleEndian.Uint16(gc[6:]) != 4 {
		t.Fatal("review the negotiated bitmap and glyph limits")
	}
	if err := c.finalizeConnection(); err != nil {
		t.Fatal(err)
	}
	bitmap := func(id, index byte) []byte {
		return reviewSecondary(4, 0x20|uint16(id), []byte{2, 1, 4, index, 0, 0xf8, 0xe0, 7})
	}
	glyph := func(id, index, rows byte) []byte {
		body := []byte{id, 1, index, 0, 0, 0, 0, 0, 8, 0, rows, 0}
		return reviewSecondary(3, 0, append(body, bytes.Repeat([]byte{0x80}, int(rows))...))
	}
	reviewDraw(t, c, bitmap(0, 119), bitmap(2, 0), glyph(9, 63, 4), glyph(0, 0, 4))
	if c.bitmapCache.Get(0, 119) == nil || c.bitmapCache.Get(2, 0) == nil ||
		c.glyphCache.Get(9, 63) == nil || c.glyphCache.Get(0, 0) == nil {
		t.Fatal("missing advertised entries")
	}
	reviewDraw(t, c, bitmap(0, 120), bitmap(3, 0), glyph(9, 64, 4), glyph(0, 0, 8))
	if c.bitmapCache.Get(0, 120) != nil {
		t.Error("stored bitmap index 120 in a 120-entry cache")
	}
	if c.bitmapCache.Get(3, 0) != nil {
		t.Error("stored bitmap in unadvertised cache 3")
	}
	if c.glyphCache.Get(9, 64) != nil {
		t.Error("stored glyph index 64 in a 64-entry cache")
	}
	if got := c.glyphCache.Get(0, 0); got == nil || len(got.Data) != 4 {
		t.Errorf("four-byte glyph replaced: %+v", got)
	}
}
