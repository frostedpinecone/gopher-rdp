package orders

import (
	"bytes"
	"testing"
)

// TestGlyphCacheSetGet checks glyph metadata and bitmap storage.
func TestGlyphCacheSetGet(t *testing.T) {
	var cache GlyphCache

	g := CachedGlyph{
		X: -1, Y: -5, CX: 8, CY: 10,
		Data: make([]byte, 10), // 8px wide = 1 byte/row * 10 rows
	}
	g.Data[0] = 0xFF // top row all set

	cache.Set(0, 42, &g)

	got := cache.Get(0, 42)
	if got == nil {
		t.Fatal("Get returned nil")
	}
	if got.X != -1 || got.Y != -5 || got.CX != 8 || got.CY != 10 {
		t.Errorf("fields mismatch: X=%d Y=%d CX=%d CY=%d", got.X, got.Y, got.CX, got.CY)
	}
	if got.Data[0] != 0xFF {
		t.Errorf("data[0] = 0x%02X, want 0xFF", got.Data[0])
	}
}

// TestGlyphCacheGetInvalid checks index and cache bounds.
func TestGlyphCacheGetInvalid(t *testing.T) {
	var cache GlyphCache
	if cache.Get(0, 0) != nil {
		t.Error("expected nil for unset entry")
	}
	if cache.Get(10, 0) != nil {
		t.Error("expected nil for out-of-range cacheID")
	}
	if cache.Get(0, 254) != nil {
		t.Error("expected nil for out-of-range index")
	}
}

// TestGlyphCacheOverwrite checks slot replacement.
func TestGlyphCacheOverwrite(t *testing.T) {
	var cache GlyphCache

	g1 := CachedGlyph{CX: 8, CY: 1, Data: []byte{0xAA}}
	cache.Set(0, 0, &g1)

	g2 := CachedGlyph{CX: 8, CY: 1, Data: []byte{0x55}}
	cache.Set(0, 0, &g2)

	got := cache.Get(0, 0)
	if got == nil {
		t.Fatal("Get returned nil")
	}
	if got.Data[0] != 0x55 {
		t.Errorf("data[0] = 0x%02X, want 0x55 after overwrite", got.Data[0])
	}
}

// TestDecodeCacheGlyph checks signed origins and record padding.
func TestDecodeCacheGlyph(t *testing.T) {
	buf := []byte{
		2, 2, // cache ID and count
		5, 0, 0, 0, 0xfd, 0xff, 8, 0, 2, 0, 0xff, 0x80, 0, 0,
		10, 0, 1, 0, 0xfe, 0xff, 4, 0, 1, 0, 0xf0, 0, 0, 0,
	}

	var cache GlyphCache
	DecodeCacheGlyph(&cache, buf)

	g0 := cache.Get(2, 5)
	if g0 == nil {
		t.Fatal("glyph 0 not cached")
	}
	if g0.CX != 8 || g0.CY != 2 || g0.Y != -3 {
		t.Errorf("glyph 0: CX=%d CY=%d Y=%d", g0.CX, g0.CY, g0.Y)
	}
	if g0.Data[0] != 0xFF || g0.Data[1] != 0x80 {
		t.Errorf("glyph 0 data: %v", g0.Data)
	}

	g1 := cache.Get(2, 10)
	if g1 == nil {
		t.Fatal("glyph 1 not cached")
	}
	if g1.CX != 4 || g1.CY != 1 || g1.X != 1 || g1.Y != -2 {
		t.Errorf("glyph 1: CX=%d CY=%d X=%d Y=%d", g1.CX, g1.CY, g1.X, g1.Y)
	}
	if g1.Data[0] != 0xF0 {
		t.Errorf("glyph 1 data[0] = 0x%02X", g1.Data[0])
	}
}

// TestDecodeCacheGlyphTruncated checks a bad final glyph cannot replace
// an earlier entry. Include a complete bitmap with missing padding.
func TestDecodeCacheGlyphTruncated(t *testing.T) {
	var cache GlyphCache
	packet := []byte{
		0, 2,
		5, 0, 0, 0, 0, 0, 8, 0, 1, 0, 0x40, 0, 0, 0,
		6, 0, 0, 0, 0, 0, 8, 0, 1, 0, 0x80, 0, 0, 0,
	}
	DecodeCacheGlyph(&cache, packet)
	a, b := cache.Get(0, 5), cache.Get(0, 6)
	if a == nil || b == nil || a.Data[0] != 0x40 || b.Data[0] != 0x80 {
		t.Fatal("missing initial glyphs")
	}
	packet[12], packet[26] = 0x10, 0x20
	for n := range packet {
		DecodeCacheGlyph(&cache, packet[:n])
		if a.Data[0] != 0x40 || b.Data[0] != 0x80 {
			t.Fatalf("prefix of length %d overwrote glyphs: %x %x", n, a.Data, b.Data)
		}
	}
	// Index 262 has the same low byte as index 6.
	packet[17] = 1
	DecodeCacheGlyph(&cache, packet)
	if a.Data[0] != 0x40 || b.Data[0] != 0x80 {
		t.Fatalf("out-of-range glyph overwrote entries: %x %x", a.Data, b.Data)
	}
}

// TestFullFragment checks the full 256-byte slot and shorter replacement.
func TestFullFragment(t *testing.T) {
	var cache GlyphCache
	data := make([]byte, 256)
	data[0], data[255] = 1, 2
	want := bytes.Clone(data)
	cache.SetFragment(255, data)
	clear(data)
	if got := cache.GetFragment(255); !bytes.Equal(got, want) {
		t.Fatalf("full fragment has length %d or lost its data", len(got))
	}
	cache.SetFragment(255, []byte{3})
	if got := cache.GetFragment(255); !bytes.Equal(got, []byte{3}) {
		t.Fatalf("replacement fragment = %x", got)
	}
}
