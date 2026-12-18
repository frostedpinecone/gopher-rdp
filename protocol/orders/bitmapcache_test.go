package orders

import (
	"bytes"
	"slices"
	"testing"
)

// TestBitmapCacheSetGet checks slot and cell selection.
func TestBitmapCacheSetGet(t *testing.T) {
	var bc BitmapCache
	bc.Init([NumBitmapCaches]int{10, 10, 10})

	data := make([]byte, 4*4*4) // 4x4 RGBA
	for i := range data {
		data[i] = byte(i)
	}

	bc.Set(0, 5, 4, 4, data)

	entry := bc.Get(0, 5)
	if entry == nil {
		t.Fatal("expected non-nil entry")
	}
	if entry.Width != 4 || entry.Height != 4 {
		t.Fatalf("got %dx%d, want 4x4", entry.Width, entry.Height)
	}
	if !bytes.Equal(entry.Data, data) {
		t.Fatal("pixel data mismatch")
	}

	// Different cache
	if bc.Get(1, 5) != nil {
		t.Fatal("expected nil for different cache")
	}
	// Out of range
	if bc.Get(0, 99) != nil {
		t.Fatal("expected nil for out of range index")
	}
}

// TestBitmapCacheOverwrite checks replacement at the same index.
func TestBitmapCacheOverwrite(t *testing.T) {
	var bc BitmapCache
	bc.Init([NumBitmapCaches]int{5, 5, 5})

	data1 := make([]byte, 2*2*4)
	for i := range data1 {
		data1[i] = 0xAA
	}
	bc.Set(0, 0, 2, 2, data1)

	data2 := make([]byte, 2*2*4)
	for i := range data2 {
		data2[i] = 0xBB
	}
	bc.Set(0, 0, 2, 2, data2)

	entry := bc.Get(0, 0)
	if entry == nil {
		t.Fatal("expected non-nil")
	}
	if !bytes.Equal(entry.Data, data2) {
		t.Fatal("expected overwritten data")
	}
}

// TestBitmapCacheWaitingList checks the reserved waiting list slot.
func TestBitmapCacheWaitingList(t *testing.T) {
	var bc BitmapCache
	bc.Init([NumBitmapCaches]int{10, 10, 10, 10, 10})

	data := make([]byte, 2*2*4)
	for i := range data {
		data[i] = 0xDD
	}

	// Store at waiting list index
	bc.Set(0, WaitingListIndex, 2, 2, data)

	// Retrieve via waiting list index
	entry := bc.Get(0, WaitingListIndex)
	if entry == nil {
		t.Fatal("expected non-nil entry at waiting list slot")
	}
	if !bytes.Equal(entry.Data, data) {
		t.Fatal("waiting list pixel data mismatch")
	}

	// Regular slot 0 is unaffected
	if bc.Get(0, 0) != nil {
		t.Fatal("regular slot 0 should be nil")
	}
}

// TestBitmapCacheFiveCaches checks the last supported cache ID.
func TestBitmapCacheFiveCaches(t *testing.T) {
	var bc BitmapCache
	bc.Init([NumBitmapCaches]int{10, 10, 10, 10, 10})

	data := make([]byte, 2*2*4)
	for i := range data {
		data[i] = 0xEE
	}

	// Store in cache 4 (the 5th cache)
	bc.Set(4, 7, 2, 2, data)
	entry := bc.Get(4, 7)
	if entry == nil {
		t.Fatal("expected non-nil entry in cache 4")
	}
	if !bytes.Equal(entry.Data, data) {
		t.Fatal("cache 4 pixel data mismatch")
	}

	// Cache 5 (out of range) should be rejected
	bc.Set(5, 0, 2, 2, data)
	if bc.Get(5, 0) != nil {
		t.Fatal("cache 5 should be out of range")
	}
}

// TestBitmapCacheReset checks invalidation across cells.
func TestBitmapCacheReset(t *testing.T) {
	var bc BitmapCache
	bc.Init([NumBitmapCaches]int{5, 5, 5})

	data := make([]byte, 2*2*4)
	bc.Set(0, 0, 2, 2, data)
	bc.Set(1, 3, 2, 2, data)

	bc.Reset()

	if bc.Get(0, 0) != nil {
		t.Fatal("expected nil after reset")
	}
	if bc.Get(1, 3) != nil {
		t.Fatal("expected nil after reset")
	}
}

// TestReadVar2 checks short and long unsigned fields.
func TestReadVar2(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		val  uint16
		off  int
	}{
		{"1-byte form", []byte{0x05}, 5, 1},            // bit 7 clear → value = 5
		{"2-byte form", []byte{0x85, 0x03}, 0x0503, 2}, // bit 7 set → ((0x05)<<8)|0x03
		{"2-byte zero", []byte{0x80, 0x00}, 0, 2},      // bit 7 set, value = 0
		{"1-byte zero", []byte{0x00}, 0, 1},            // single byte zero
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, off := readVar2(tt.data, 0)
			if v != tt.val || off != tt.off {
				t.Fatalf("readVar2(%x) = (%d, %d), want (%d, %d)", tt.data, v, off, tt.val, tt.off)
			}
		})
	}
}

// TestReadVar2_Truncated checks missing first and second bytes.
func TestReadVar2_Truncated(t *testing.T) {
	// Empty data
	_, off := readVar2(nil, 0)
	if off != -1 {
		t.Fatal("expected -1 for empty data")
	}
	// 2-byte form but only 1 byte available
	_, off = readVar2([]byte{0x85}, 0)
	if off != -1 {
		t.Fatal("expected -1 for truncated 2-byte form")
	}
}

// TestReadVar4 checks all four length encodings.
func TestReadVar4(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		val  uint32
		off  int
	}{
		{"0 extra bytes", []byte{0x05}, 5, 1},                            // top 2 bits = 00, value = 0x05
		{"1 extra byte", []byte{0x45, 0x03}, 0x0503, 2},                  // top 2 bits = 01
		{"2 extra bytes", []byte{0x85, 0x03, 0x07}, 0x050307, 3},         // top 2 bits = 10
		{"3 extra bytes", []byte{0xC5, 0x03, 0x07, 0x09}, 0x05030709, 4}, // top 2 bits = 11
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, off := readVar4(tt.data, 0)
			if v != tt.val || off != tt.off {
				t.Fatalf("readVar4(%x) = (0x%X, %d), want (0x%X, %d)", tt.data, v, off, tt.val, tt.off)
			}
		})
	}
}

// TestDecodeCacheBitmapV2_Uncompressed32bpp checks row and channel order.
func TestDecodeCacheBitmapV2_Uncompressed32bpp(t *testing.T) {
	var bc BitmapCache
	bc.Init([NumBitmapCaches]int{0, 4})
	// Cell 1, 32 bpp, two bottom-up rows. The length occupies one byte.
	packet := []byte{2, 2, 16, 3,
		1, 2, 3, 0, 4, 5, 6, 0,
		7, 8, 9, 0, 10, 11, 12, 0,
	}
	DecodeCacheBitmapV2(&bc, 0x31, packet, false, nil, nil)
	clear(packet)
	want := []byte{3, 2, 1, 255, 6, 5, 4, 255, 9, 8, 7, 255, 12, 11, 10, 255}
	entry := bc.Get(1, 3)
	if entry == nil || entry.Width != 2 || entry.Height != 2 || !bytes.Equal(entry.Data, want) {
		t.Fatalf("bottom-up RGBA tile = %v, want %v", entry, want)
	}
}

// TestDecodeCacheBitmapV2_HeightSameAsWidth checks a square waiting tile.
func TestDecodeCacheBitmapV2_HeightSameAsWidth(t *testing.T) {
	var bc BitmapCache
	bc.Init([NumBitmapCaches]int{2})
	// No height, a two-byte length and the reserved wire index 32767.
	packet := []byte{1, 0x40, 4, 0xff, 0xff, 4, 5, 6, 0}
	DecodeCacheBitmapV2(&bc, 0x08b0, packet, false, nil, nil)
	entry := bc.Get(0, 32767)
	if entry == nil || entry.Width != 1 || entry.Height != 1 || !bytes.Equal(entry.Data, []byte{6, 5, 4, 255}) {
		t.Fatalf("square waiting tile = %v", entry)
	}
	if bc.Get(0, 2) != nil {
		t.Fatal("regular index 2 aliases the waiting slot")
	}
	bc.Set(0, 2, 1, 1, []byte{10, 11, 12, 255})
	if entry.Data[0] != 6 {
		t.Fatal("out-of-range write replaced the waiting tile")
	}
}

// TestWideBitmapFields checks a persistent key and multi-byte fields.
func TestWideBitmapFields(t *testing.T) {
	var bc BitmapCache
	bc.Init([NumBitmapCaches]int{0, 0, 130})
	// 128 by 2, 768 bytes, index 129. The key is unrelated to the index.
	header := []byte{2, 3, 4, 5, 6, 7, 8, 9, 0x80, 128, 0x80, 2, 0x43, 0, 0x80, 129}
	packet := slices.Concat(header, bytes.Repeat([]byte{7, 8, 9}, 256))
	DecodeCacheBitmapV2(&bc, 0x012a, packet, false, nil, nil)
	got := bc.Get(2, 129)
	want := bytes.Repeat([]byte{9, 8, 7, 255}, 256)
	if got == nil || got.Width != 128 || got.Height != 2 || !bytes.Equal(got.Data, want) {
		t.Fatal("wrong dimensions, slot or pixels for multi-byte fields")
	}
}

// TestDecodeCacheBitmapV2_Truncated checks every proper prefix and
// verifies that a bad declared length cannot publish complete pixels.
func TestDecodeCacheBitmapV2_Truncated(t *testing.T) {
	packet := []byte{0x80, 1, 1, 0x40, 4, 0x80, 0, 5, 6, 7, 0}
	var bc BitmapCache
	bc.Init([NumBitmapCaches]int{1})
	DecodeCacheBitmapV2(&bc, 0x30, packet, false, nil, nil)
	got := bc.Get(0, 0)
	if got == nil || !bytes.Equal(got.Data, []byte{7, 6, 5, 255}) {
		t.Fatal("missing initial tile")
	}
	packet[9] = 9
	for i := range packet {
		DecodeCacheBitmapV2(&bc, 0x30, packet[:i], false, nil, nil)
		if got.Data[0] != 7 {
			t.Fatalf("prefix of length %d replaced the tile", i)
		}
	}
	for _, size := range []byte{3, 5} {
		packet[4] = size
		DecodeCacheBitmapV2(&bc, 0x30, packet, false, nil, nil)
		if got.Data[0] != 7 {
			t.Fatalf("incorrect declared size %d replaced the tile", size)
		}
	}
}

// TestBitmapRows checks row padding, packed pixels and color expansion.
func TestBitmapRows(t *testing.T) {
	var pal [256][3]byte
	pal[2], pal[3] = [3]byte{9, 8, 7}, [3]byte{6, 5, 4}
	for _, tc := range []struct {
		bpp  byte
		data []byte
		want []byte
	}{
		{8, []byte{2, 0, 0, 0, 3, 0, 0, 0}, []byte{9, 8, 7, 255, 6, 5, 4, 255}},
		{15, []byte{0, 0x7c, 0xe0, 3}, []byte{255, 0, 0, 255, 0, 255, 0, 255}},
		{16, []byte{0, 0xf8, 0xe0, 7}, []byte{255, 0, 0, 255, 0, 255, 0, 255}},
		{24, []byte{1, 2, 3, 99, 4, 5, 6, 98}, []byte{3, 2, 1, 255, 6, 5, 4, 255}},
		{24, []byte{1, 2, 3, 4, 5, 6}, []byte{3, 2, 1, 255, 6, 5, 4, 255}},
	} {
		var bc BitmapCache
		bc.Init([NumBitmapCaches]int{1})
		packet := append([]byte{0, 0, 1, 2, tc.bpp, byte(len(tc.data)), 0, 0, 0}, tc.data...)
		DecodeCacheBitmapV1(&bc, packet, false, nil, &pal)
		got := bc.Get(0, 0)
		if got == nil || !bytes.Equal(got.Data, tc.want) {
			t.Fatalf("%d bpp tile = %v, want %v", tc.bpp, got, tc.want)
		}
	}
}

// TestBitmapCompression checks both codecs, optional headers and reuse.
func TestBitmapCompression(t *testing.T) {
	var bc BitmapCache
	bc.Init([NumBitmapCaches]int{2})
	// One planar pixel with no alpha plane or compression header.
	scratch := DecodeCacheBitmapV2(&bc, 0x430, []byte{1, 1, 4, 0, 0x20, 7, 8, 9}, true, make([]byte, 0, 8), nil)
	first := bc.Get(0, 0)
	if first == nil || !bytes.Equal(first.Data, []byte{7, 8, 9, 255}) {
		t.Fatalf("planar tile = %v", first)
	}
	// Four RGB565 red pixels in one interleaved run with a header.
	packet := []byte{4, 1, 11, 1, 0, 0, 3, 0, 4, 0, 8, 0, 0x64, 0, 0xf8}
	scratch = DecodeCacheBitmapV2(&bc, 0x20, packet, true, scratch, nil)
	clear(scratch)
	second := bc.Get(0, 1)
	if second == nil || !bytes.Equal(second.Data, bytes.Repeat([]byte{255, 0, 0, 255}, 4)) {
		t.Fatalf("interleaved tile = %v", second)
	}
	if !bytes.Equal(first.Data, []byte{7, 8, 9, 255}) {
		t.Fatal("planar tile shared the decompression buffer")
	}
	packet[6], packet[14] = 4, 0
	DecodeCacheBitmapV2(&bc, 0x20, packet, true, scratch, nil)
	if second.Data[0] != 255 {
		t.Fatal("bad compression body length replaced the tile")
	}
}

// TestExtraFlagsThreaded checks flags on consecutive secondary orders.
func TestExtraFlagsThreaded(t *testing.T) {
	// The first total length is 8, giving a signed order length of -5.
	glyph := []byte{3, 0xfb, 0xff, 0x34, 0x12, 3, 0, 0}
	bitmap := []byte{3, 0, 0, 0x98, 0, 4, 1, 4, 0, 7, 1, 2, 3}
	var state DecoderState
	flags := make([]uint16, 0, 2)
	DecodeOrders(&state, slices.Concat(glyph, bitmap), 2, func(_ *DecoderState, ord *Order) {
		flags = append(flags, ord.ExtraFlags)
	})
	if !slices.Equal(flags, []uint16{0x1234, 0x98}) {
		t.Fatalf("secondary flags = %x, want 1234 then 98", flags)
	}
}

// TestCacheReplacement checks short writes through both public setters.
func TestCacheReplacement(t *testing.T) {
	var bc BitmapCache
	bc.Init([NumBitmapCaches]int{1})
	bc.Set(0, 0, 1, 1, []byte{4, 5, 6, 255})
	before := bc.Get(0, 0)
	if before == nil || !bytes.Equal(before.Data, []byte{4, 5, 6, 255}) {
		t.Fatal("missing initial bitmap")
	}
	bc.Set(0, 0, 1, 2, []byte{10, 11, 12, 255})
	if before.Height != 1 || !bytes.Equal(before.Data, []byte{4, 5, 6, 255}) {
		t.Fatal("short replacement damaged the bitmap")
	}
	var gc GlyphCache
	gc.Set(1, 1, &CachedGlyph{CX: 8, CY: 1, Data: []byte{0xab}})
	g := gc.Get(1, 1)
	if g == nil || !bytes.Equal(g.Data, []byte{0xab}) {
		t.Fatal("missing initial glyph")
	}
	gc.Set(1, 1, &CachedGlyph{CX: 9, CY: 1, Data: []byte{0xef}})
	if g.CX != 8 || !bytes.Equal(g.Data, []byte{0xab}) {
		t.Fatal("short replacement damaged the glyph")
	}
}
