package clearcodec

import (
	"bytes"
	"encoding/binary"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
)

// clearPacket adds layer lengths after the flags and optional glyph index.
func clearPacket(prefix, residual, bands, sub []byte) []byte {
	var lengths [12]byte
	binary.LittleEndian.PutUint32(lengths[:], uint32(len(residual)))
	binary.LittleEndian.PutUint32(lengths[4:], uint32(len(bands)))
	binary.LittleEndian.PutUint32(lengths[8:], uint32(len(sub)))
	return slices.Concat(prefix, lengths[:], residual, bands, sub)
}

// TestDecodeResidualSolidColor checks a four-pixel fill.
func TestDecodeResidualSolidColor(t *testing.T) {
	d := New(slog.New(slog.DiscardHandler))

	src := clearPacket([]byte{0, 0}, []byte{0, 0, 255, 4}, nil, nil)
	got, err := d.Decompress(nil, 2, 2, src)
	if err != nil {
		t.Fatalf("Decompress error: %v", err)
	}

	if len(got) != 16 {
		t.Fatalf("output size = %d, want 16", len(got))
	}

	// Check all 4 pixels are red (R=0xFF, G=0, B=0, A=0xFF)
	for px := range 4 {
		off := px * 4
		if got[off] != 0xFF || got[off+1] != 0x00 || got[off+2] != 0x00 || got[off+3] != 0xFF {
			t.Fatalf("pixel[%d] = (%d,%d,%d,%d), want (255,0,0,255)",
				px, got[off], got[off+1], got[off+2], got[off+3])
		}
	}
}

// TestDecodeResidualCascadeRunLength checks a 16-bit count.
func TestDecodeResidualCascadeRunLength(t *testing.T) {
	d := New(slog.New(slog.DiscardHandler))

	// The 16-bit count replaces the 0xff marker.
	src := clearPacket([]byte{0, 0}, []byte{0xaa, 0xbb, 0xcc, 0xff, 0x2c, 1}, nil, nil)

	// 300 pixels → 20x15
	got, err := d.Decompress(nil, 20, 15, src)
	if err != nil {
		t.Fatalf("Decompress error: %v", err)
	}

	// Check first and last pixel (RGBA order: R=0xCC, G=0xBB, B=0xAA)
	if got[0] != 0xCC || got[1] != 0xBB || got[2] != 0xAA {
		t.Fatalf("first pixel wrong: (%d,%d,%d)", got[0], got[1], got[2])
	}
	lastOff := 299 * 4
	if got[lastOff] != 0xCC || got[lastOff+1] != 0xBB || got[lastOff+2] != 0xAA {
		t.Fatalf("last pixel wrong: (%d,%d,%d)", got[lastOff], got[lastOff+1], got[lastOff+2])
	}
}

// TestDecodeSubcodecRawBGR checks BGR to RGBA conversion.
func TestDecodeSubcodecRawBGR(t *testing.T) {
	d := New(slog.New(slog.DiscardHandler))

	sub := []byte{
		0, 0, 0, 0, 2, 0, 1, 0, 6, 0, 0, 0, 0,
		255, 0, 0, 0, 255, 0, // Blue, green.
	}
	src := clearPacket([]byte{0, 0}, nil, nil, sub)

	got, err := d.Decompress(nil, 2, 1, src)
	if err != nil {
		t.Fatalf("Decompress error: %v", err)
	}

	// Wire pixel 0: B=0xFF,G=0,R=0 (blue) → RGBA: R=0,G=0,B=0xFF,A=0xFF
	if got[0] != 0x00 || got[1] != 0x00 || got[2] != 0xFF || got[3] != 0xFF {
		t.Fatalf("pixel[0] = (%d,%d,%d,%d), want (0,0,255,255)",
			got[0], got[1], got[2], got[3])
	}
	// Wire pixel 1: B=0,G=0xFF,R=0 (green) → RGBA: R=0,G=0xFF,B=0,A=0xFF
	if got[4] != 0x00 || got[5] != 0xFF || got[6] != 0x00 || got[7] != 0xFF {
		t.Fatalf("pixel[1] = (%d,%d,%d,%d), want (0,255,0,255)",
			got[4], got[5], got[6], got[7])
	}
}

// TestGlyphCacheHit checks stored pixel ownership and reshaping.
func TestGlyphCacheHit(t *testing.T) {
	d := New(slog.New(slog.DiscardHandler))

	// Store two pixels at the highest valid index and reshape on replay.
	src := clearPacket([]byte{1, 0, 0x9f, 15}, []byte{1, 2, 3, 1, 4, 5, 6, 1}, nil, nil)
	got, err := d.Decompress(nil, 2, 1, src)
	want := []byte{3, 2, 1, 255, 6, 5, 4, 255}
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("glyph store: %x, %v", got, err)
	}
	clear(got)
	got, err = d.Decompress(got, 1, 2, []byte{3, 1, 0x9f, 15})
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("reshaped glyph: %x, %v", got, err)
	}
	if _, err := d.Decompress(got, 1, 1, []byte{3, 2, 0x9f, 15}); err == nil || !bytes.Equal(got, want) {
		t.Errorf("partial glyph: %x, %v", got, err)
	}
}

// TestCacheReset checks both column cache cursors.
func TestCacheReset(t *testing.T) {
	d := New(slog.New(slog.DiscardHandler))
	d.vbarCursor = 100
	d.shortVBarCursor = 50

	src := clearPacket([]byte{flagCacheReset, 0x00}, nil, nil, nil)

	_, err := d.Decompress(nil, 1, 1, src)
	if err != nil {
		t.Fatalf("Decompress error: %v", err)
	}

	if d.vbarCursor != 0 || d.shortVBarCursor != 0 {
		t.Fatalf("cursors not reset: vbar=%d, short=%d", d.vbarCursor, d.shortVBarCursor)
	}
}

// TestSequenceNumberMismatch checks the diagnostic and recovery.
func TestSequenceNumberMismatch(t *testing.T) {
	// Abort on mismatch (matching FreeRDP), but advance seqNumber so
	// subsequent tiles can re-sync.
	d := New(slog.New(slog.DiscardHandler))
	d.seqNumber = 5 // expect seq=5

	src := clearPacket([]byte{0x00, 0x03}, nil, nil, nil)

	_, err := d.Decompress(nil, 1, 1, src)
	if err == nil || !strings.Contains(err.Error(), "expected 5, got 3") {
		t.Fatalf("sequence mismatch: %v", err)
	}
	// seqNumber should advance past the mismatch so later tiles can re-sync
	if d.seqNumber != 4 {
		t.Fatalf("expected seqNumber=4 after processing seq=3, got %d", d.seqNumber)
	}
}

// TestGlyphHitWithoutIndex rejects a hit with no cache slot.
func TestGlyphHitWithoutIndex(t *testing.T) {
	d := New(slog.New(slog.DiscardHandler))

	src := clearPacket([]byte{flagGlyphHit, 0x00}, nil, nil, nil)

	_, err := d.Decompress(nil, 1, 1, src)
	if !errors.Is(err, errBadGlyphFlags) {
		t.Fatalf("expected bad glyph flags error, got %v", err)
	}
}

// TestBufferReuse checks the decoder reuses the supplied buffer.
func TestBufferReuse(t *testing.T) {
	d := New(slog.New(slog.DiscardHandler))

	src := clearPacket([]byte{0x00, 0x00}, nil, nil, nil)

	dst := make([]byte, 0, 100)
	got, err := d.Decompress(dst, 1, 1, src)
	if err != nil {
		t.Fatalf("Decompress error: %v", err)
	}
	if len(got) != 4 || &got[0] != &dst[:1][0] {
		t.Fatalf("buffer not reused: cap=%d, want 100", cap(got))
	}
}

// TestTileLimits checks invalid headers before a reused tile is cleared.
func TestTileLimits(t *testing.T) {
	d := New(nil)
	valid := clearPacket([]byte{1, 0, 5, 0}, []byte{3, 2, 1, 255, 0, 4}, nil, nil)
	pixels, err := d.Decompress(nil, 32, 32, valid)
	if err != nil || len(pixels) != 4096 || !bytes.Equal(pixels[4092:], []byte{1, 2, 3, 255}) {
		t.Fatalf("maximum glyph: %d bytes, %v", len(pixels), err)
	}
	for _, tc := range []struct {
		w, h   int
		packet []byte
		want   error
	}{
		{0, 1, clearPacket([]byte{0, 0}, nil, nil, nil), errDimensions},
		{1, 1, clearPacket([]byte{1, 0, 0xa0, 15}, nil, nil, nil), errBadGlyph},
		{41, 25, clearPacket([]byte{1, 0, 5, 0}, nil, nil, nil), errBadGlyph},
		{1, 1, []byte{0, 0, 0, 0, 0, 0, 0xff, 0xff, 0xff, 0xff, 1, 0, 0, 0}, errTruncated},
	} {
		d.ResetState()
		dst := []byte{1, 2, 3, 4}
		got, err := d.Decompress(dst, tc.w, tc.h, tc.packet)
		if !errors.Is(err, tc.want) || !bytes.Equal(got, []byte{1, 2, 3, 4}) {
			t.Errorf("%dx%d packet %x: %v, %d bytes starting with %x", tc.w, tc.h, tc.packet, err, len(got), got[:min(len(got), 4)])
		}
	}
}

// TestBandCache checks short and full column reuse across band heights.
func TestBandCache(t *testing.T) {
	d := New(nil)
	d.shortVBarCursor, d.vbarCursor = 16383, 32767
	bands := []byte{
		0, 0, 1, 0, 0, 0, 2, 0, 3, 2, 1, // Two columns, three rows.
		1, 2, 6, 5, 4, // One foreground pixel in the middle.
		0xff, 0x7f, 0, // Reuse it at the top of the second column.
		2, 0, 2, 0, 0, 0, 0, 0, 0, 0, 0,
		0xff, 0xff, // First column clipped to a one-row band.
		3, 0, 3, 0, 0, 0, 2, 0, 0, 0, 0,
		0xff, 0xff, // Same full column again, still three rows.
	}
	got, err := d.Decompress(nil, 4, 3, clearPacket([]byte{0, 0}, nil, bands, nil))
	bg, fg, empty := []byte{1, 2, 3, 255}, []byte{4, 5, 6, 255}, []byte{0, 0, 0, 0}
	want := slices.Concat(bg, fg, bg, bg, fg, bg, empty, fg, bg, bg, empty, bg)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("cached columns = %x, %v, want %x", got, err, want)
	}
	if d.shortVBarCursor != 0 || d.vbarCursor != 1 {
		t.Errorf("cache cursors = %d, %d", d.shortVBarCursor, d.vbarCursor)
	}
}

// TestSubrectBounds checks row boundaries before a layer can paint.
func TestSubrectBounds(t *testing.T) {
	d := New(nil)
	for _, tc := range []struct {
		x, y, w, h, size byte
		want             error
	}{
		{1, 0, 2, 1, 6, errBadSubrect},
		{0, 1, 1, 2, 6, errBadSubrect},
		{0, 0, 0, 1, 6, errBadSubrect},
		{0, 0, 1, 0, 6, errBadSubrect},
		{0, 0, 2, 1, 5, errTruncated},
		{0, 0, 2, 1, 7, errTruncated},
	} {
		d.ResetState()
		sub := []byte{tc.x, 0, tc.y, 0, tc.w, 0, tc.h, 0, tc.size, 0, 0, 0, 0, 1, 2, 3, 4, 5, 6}
		// A stray byte would look like another incomplete rectangle header.
		sub = sub[:min(len(sub), 13+int(tc.size))]
		got, err := d.Decompress(nil, 2, 2, clearPacket([]byte{0, 0}, []byte{7, 8, 9, 4}, nil, sub))
		if !errors.Is(err, tc.want) || !bytes.Equal(got, bytes.Repeat([]byte{9, 8, 7, 255}, 4)) {
			t.Errorf("rectangle %x: %v, residual %x", sub, err, got)
		}
	}
}

// TestNSCodecRect checks top-down rows and an offset within the tile.
func TestNSCodecRect(t *testing.T) {
	sub := []byte{
		1, 0, 0, 0, 1, 0, 2, 0, 22, 0, 0, 0, 1,
		2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 17, 68,
	}
	d := New(nil)
	got, err := d.Decompress(nil, 2, 2, clearPacket([]byte{0, 0}, nil, nil, sub))
	want := []byte{0, 0, 0, 0, 17, 17, 17, 255, 0, 0, 0, 0, 68, 68, 68, 255}
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("NSCodec tile = %x, %v, want %x", got, err, want)
	}
}

// TestRLEX checks palette runs and sweeps across a padded row boundary.
func TestRLEX(t *testing.T) {
	sub := []byte{
		1, 0, 0, 0, 2, 0, 2, 0, 14, 0, 0, 0, 2,
		3, 3, 2, 1, 6, 5, 4, 9, 8, 7,
		0, 0, // One pixel of palette entry zero.
		6, 1, // One repeat, then sweep entries one and two.
	}
	d := New(nil)
	got, err := d.Decompress(nil, 3, 2, clearPacket([]byte{0, 0}, nil, nil, sub))
	want := []byte{0, 0, 0, 0, 1, 2, 3, 255, 4, 5, 6, 255, 0, 0, 0, 0, 4, 5, 6, 255, 7, 8, 9, 255}
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("RLEX tile = %x, %v, want %x", got, err, want)
	}
}

// TestIncompleteRLEX rejects incomplete sweeps and invalid palette indices.
func TestIncompleteRLEX(t *testing.T) {
	rect := subrect{pixels: make([]byte, 8), stride: 8, width: 2, height: 1}
	for _, tc := range []struct {
		packet []byte
		want   error
	}{
		{[]byte{1, 1, 2, 3, 0, 0}, errTruncated},  // Only the first pixel.
		{[]byte{1, 1, 2, 3, 0}, errTruncated},     // Missing run count.
		{[]byte{1, 1, 2, 3, 1, 1}, errBadPalette}, // Stop beyond the palette.
		{[]byte{1, 1, 2, 3, 2, 1}, errBadPalette}, // Sweep starts below zero.
	} {
		clear(rect.pixels)
		if err := rect.decodeRLEX(tc.packet); !errors.Is(err, tc.want) {
			t.Errorf("RLEX %x: %v, want %v", tc.packet, err, tc.want)
		}
	}
}

// TestRunBounds checks extended counts and reserves room for a sweep.
func TestRunBounds(t *testing.T) {
	dst := make([]byte, 8)
	src := []byte{3, 2, 1, 255, 255, 255, 2, 0, 0, 0}
	if err := decodeResidual(dst, src); err != nil || !bytes.Equal(dst, []byte{1, 2, 3, 255, 1, 2, 3, 255}) {
		t.Fatalf("32-bit count: %x, %v", dst, err)
	}
	clear(dst)
	for _, n := range []int{4, 5, 6, 7, 8, 9} {
		if err := decodeResidual(dst, src[:n]); !errors.Is(err, errTruncated) {
			t.Errorf("accepted %d bytes: %v", n, err)
		}
	}
	binary.LittleEndian.PutUint32(src[6:], 0xffffffff)
	if err := decodeResidual(dst, src); !errors.Is(err, errOverflow) || !bytes.Equal(dst, make([]byte, 8)) {
		t.Errorf("oversized residual: %x, %v", dst, err)
	}
	rect := subrect{pixels: dst, stride: 8, width: 2, height: 1}
	for _, count := range []uint32{2, 0xffffffff} {
		clear(dst)
		payload := binary.LittleEndian.AppendUint32([]byte{1, 3, 2, 1, 0, 255, 255, 255}, count)
		if err := rect.decodeRLEX(payload); !errors.Is(err, errOverflow) || !bytes.Equal(dst, make([]byte, 8)) {
			t.Errorf("oversized RLEX count %d: %x, %v", count, dst, err)
		}
	}
}

// FuzzClearCodec checks composition order across all three layers.
func FuzzClearCodec(f *testing.F) {
	f.Add(byte(3), byte(1), byte(22), byte(44), byte(66))
	f.Add(byte(0), byte(0), byte(0), byte(1), byte(2))
	d := New(nil)
	var dst []byte
	f.Fuzz(func(t *testing.T, rows, position, base, column, overlay byte) {
		h := rows%52 + 1
		row := position % h
		residual := []byte{0, 0, base, 2 * h}
		bands := []byte{1, 0, 1, 0, 0, 0, h - 1, 0, 0, column, 0, 0, 0}
		sub := []byte{1, 0, row, 0, 1, 0, 1, 0, 3, 0, 0, 0, 0, overlay, 0, 0}
		packet := clearPacket([]byte{4, 0}, residual, bands, sub)
		d.ResetState()
		var err error
		dst, err = d.Decompress(dst, 2, int(h), packet)
		if err != nil || len(dst) != 8*int(h) {
			t.Fatalf("height %d: got %d bytes, %v", h, len(dst), err)
		}
		for i := range h {
			want := []byte{base, 0, 0, 255, 0, column, 0, 255}
			if i == row {
				want[5], want[6] = 0, overlay
			}
			if off := int(i) * 8; !bytes.Equal(dst[off:off+8], want) {
				t.Fatalf("row %d: got %x, want %x", i, dst[off:off+8], want)
			}
		}
	})
}
