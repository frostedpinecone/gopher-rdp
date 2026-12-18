package orders

import (
	"image"
	"slices"
	"testing"
)

// buildPrimaryGlyphIndex sets only cache ID and variable data.
func buildPrimaryGlyphIndex(cacheID uint8, varData []byte) []byte {
	return slices.Concat([]byte{0x09, 0x1b, 1, 0, 0x20, cacheID, byte(len(varData))}, varData)
}

// TestDecodeOrdersSecondary checks a short signed order length.
func TestDecodeOrdersSecondary(t *testing.T) {
	// Eight bytes including the header give a signed length of -5.
	orderData := []byte{3, 0xfb, 0xff, 0, 0, 3, 0, 0}

	var state DecoderState
	var called int
	var gotOrd Order

	DecodeOrders(&state, orderData, 1, func(_ *DecoderState, ord *Order) {
		called++
		gotOrd = *ord
	})

	if called != 1 {
		t.Fatalf("callback called %d times, want 1", called)
	}
	if !gotOrd.IsSecondary {
		t.Error("expected IsSecondary=true")
	}
	if gotOrd.SecondaryType != SecondaryCacheGlyph {
		t.Errorf("SecondaryType = 0x%02X, want 0x%02X", gotOrd.SecondaryType, SecondaryCacheGlyph)
	}
}

// TestDecodeOrdersPrimaryGlyphIndex checks a three-byte field mask.
func TestDecodeOrdersPrimaryGlyphIndex(t *testing.T) {
	varData := []byte{0x05} // single glyph index 5
	orderData := buildPrimaryGlyphIndex(3, varData)

	var state DecoderState
	var called int

	DecodeOrders(&state, orderData, 1, func(s *DecoderState, ord *Order) {
		called++
		if ord.IsSecondary {
			t.Error("expected primary order")
		}
		if ord.Type != OrderGlyphIndex {
			t.Errorf("Type = 0x%02X, want 0x%02X", ord.Type, OrderGlyphIndex)
		}
		if s.GlyphIndex.CacheID != 3 {
			t.Errorf("CacheID = %d, want 3", s.GlyphIndex.CacheID)
		}
		if s.GlyphIndex.VarLen != 1 || s.GlyphIndex.VarBytes[0] != 0x05 {
			t.Errorf("VarBytes mismatch: len=%d data[0]=0x%02X",
				s.GlyphIndex.VarLen, s.GlyphIndex.VarBytes[0])
		}
	})

	if called != 1 {
		t.Fatalf("callback called %d times, want 1", called)
	}
}

// TestDecodeOrdersStateful checks omitted fields across two orders.
func TestDecodeOrdersStateful(t *testing.T) {
	// First order sets CacheID=3
	order1 := buildPrimaryGlyphIndex(3, []byte{0x01})

	// The second order reuses the type and changes only the glyph list.
	order2 := []byte{1, 0, 0, 0x20, 2, 0x0a, 0x0b}
	allData := slices.Concat(order1, order2)

	var state DecoderState
	calls := 0

	DecodeOrders(&state, allData, 2, func(s *DecoderState, _ *Order) {
		calls++
		if calls == 2 {
			// CacheID should still be 3 from the first order
			if s.GlyphIndex.CacheID != 3 {
				t.Errorf("order 2: CacheID = %d, want 3 (stateful)", s.GlyphIndex.CacheID)
			}
			if s.GlyphIndex.VarLen != 2 {
				t.Errorf("order 2: VarLen = %d, want 2", s.GlyphIndex.VarLen)
			}
		}
	})

	if calls != 2 {
		t.Fatalf("callback called %d times, want 2", calls)
	}
}

// TestDecodeOrdersEmptyData checks an empty batch.
func TestDecodeOrdersEmptyData(t *testing.T) {
	var state DecoderState
	called := 0
	DecodeOrders(&state, nil, 0, func(*DecoderState, *Order) {
		called++
	})
	if called != 0 {
		t.Errorf("callback called %d times on empty data", called)
	}
}

// TestBlitGlyph1bpp checks the glyph bitmap's row and bit order.
func TestBlitGlyph1bpp(t *testing.T) {
	// 4x2 glyph: row0=0xF0 (1111 0000), row1=0x50 (0101 0000)
	src := []byte{0xF0, 0x50}

	dstW, dstH := 8, 4
	dst := make([]byte, dstW*dstH*4)

	run := glyphRun{pixels: dst, bounds: image.Rect(0, 0, dstW, dstH), r: 255, g: 255, b: 255}
	run.blit(&CachedGlyph{Data: src, CX: 4, CY: 2})

	// Check row 0, col 0 (top-left logical → bottom-up buffer row dstH-1-0 = 3)
	// Pixel (0,0) → buffer row 3, col 0
	off := (dstH - 1) * dstW * 4
	if dst[off] != 0xFF || dst[off+1] != 0xFF || dst[off+2] != 0xFF {
		t.Errorf("pixel (0,0) = [%d,%d,%d], want [255,255,255]",
			dst[off], dst[off+1], dst[off+2])
	}

	// Check row 1, col 0 (logical row 1 → buffer row 2)
	off = (dstH - 1 - 1) * dstW * 4
	if dst[off] != 0 {
		t.Errorf("pixel (0,1) should be 0 (0101 pattern, bit 7=0)")
	}
	// row 1, col 1 should be set (bit 6=1)
	off += 4
	if dst[off] != 0xFF {
		t.Errorf("pixel (1,1) = %d, want 255 (0101 pattern, bit 6=1)", dst[off])
	}
}

// TestRenderGlyphIndexBasic checks a cached glyph in a text box.
func TestRenderGlyphIndexBasic(t *testing.T) {
	var cache GlyphCache

	// Cache a simple 4x1 glyph: all pixels set → 0xF0
	g := CachedGlyph{X: 0, Y: 0, CX: 4, CY: 1, Data: []byte{0xF0}}
	cache.Set(0, 5, &g)

	s := &GlyphIndexState{
		CacheID:   0,
		UlCharInc: 4,        // fixed-pitch
		BackColor: 0xFFFFFF, // wire field 4: actually the glyph/text colour
		ForeColor: 0x000000, // wire field 5: actually the background colour
		BkLeft:    0, BkTop: 0, BkRight: 8, BkBottom: 2,
		X: 0, Y: 0,
		VarLen: 1,
	}
	s.VarBytes[0] = 5 // glyph index 5

	pixels, x, y, w, h, _ := RenderGlyphIndex(nil, s, &cache, 24, nil)
	if x != 0 || y != 0 || w != 8 || h != 2 {
		t.Errorf("rect = (%d,%d,%d,%d), want (0,0,8,2)", x, y, w, h)
	}
	if len(pixels) != w*h*4 {
		t.Fatalf("pixels len = %d, want %d", len(pixels), w*h*4)
	}

	// Verify some foreground pixel is set (bottom-up row 1 = logical row 0)
	// Logical (0,0) → buffer row (h-1-0)=1, col 0
	off := (h - 1) * w * 4
	if pixels[off] != 0xFF || pixels[off+1] != 0xFF || pixels[off+2] != 0xFF {
		t.Errorf("glyph pixel (0,0) = [%d,%d,%d], want white",
			pixels[off], pixels[off+1], pixels[off+2])
	}
}

// BenchmarkDecodeOrders decodes ten GlyphIndex orders.
func BenchmarkDecodeOrders(b *testing.B) {
	// Build 10 GlyphIndex orders
	data := make([]byte, 0, 80)
	for i := range 10 {
		data = append(data, buildPrimaryGlyphIndex(0, []byte{byte(i)})...)
	}

	var state DecoderState
	noop := func(*DecoderState, *Order) {}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		state.LastOrderType = 0
		DecodeOrders(&state, data, 10, noop)
	}
}

// BenchmarkRenderGlyphIndex renders ten cached glyphs.
func BenchmarkRenderGlyphIndex(b *testing.B) {
	var cache GlyphCache
	g := CachedGlyph{X: 0, Y: 0, CX: 8, CY: 16, Data: make([]byte, 16)}
	for i := range g.Data {
		g.Data[i] = 0xFF
	}
	cache.Set(0, 0, &g)

	s := &GlyphIndexState{
		CacheID:   0,
		UlCharInc: 8,
		BackColor: 0xFFFFFF,
		ForeColor: 0,
		BkLeft:    0, BkTop: 0, BkRight: 80, BkBottom: 16,
		X: 0, Y: 0,
		VarLen: 10,
	}
	for i := range s.VarBytes[:10] {
		s.VarBytes[i] = 0
	}

	var buf []byte

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _, _, _, _, buf = RenderGlyphIndex(buf, s, &cache, 24, nil)
	}
}
