package rle

import (
	"bytes"
	"errors"
	"testing"
)

// TestDecompressColorImage checks literal scanlines.
func TestDecompressColorImage(t *testing.T) {
	// 4x2 @ 8bpp, entire bitmap as COLOR_IMAGE
	pixels := []byte{
		0x01, 0x02, 0x03, 0x04, // row 0
		0x05, 0x06, 0x07, 0x08, // row 1
	}
	src := append([]byte{0x88}, pixels...)

	got, err := Decompress(4, 2, 8, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !bytes.Equal(got, pixels) {
		t.Errorf("got %X, want %X", got, pixels)
	}
}

// TestDecompressBgRunFirstLine checks initial black pixels.
func TestDecompressBgRunFirstLine(t *testing.T) {
	// 4x1 @ 8bpp: BG_RUN(4) → all black
	src := []byte{4}
	got, err := Decompress(4, 1, 8, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []byte{0, 0, 0, 0}
	if !bytes.Equal(got, want) {
		t.Errorf("got %X, want %X", got, want)
	}
}

// TestDecompressBgRunSecondLine checks row copying.
func TestDecompressBgRunSecondLine(t *testing.T) {
	// 4x2 @ 8bpp: Fill row 0 with COLOR_IMAGE, then BG_RUN(4) copies from above.
	row0 := []byte{0xAA, 0xBB, 0xCC, 0xDD}
	src := []byte{0x84, 0xAA, 0xBB, 0xCC, 0xDD, 4}

	got, err := Decompress(4, 2, 8, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := bytes.Repeat(row0, 2) // row 1 = copy of row 0
	if !bytes.Equal(got, want) {
		t.Errorf("got %X, want %X", got, want)
	}
}

// TestDecompressFgRunFirstLine checks initial white pixels.
func TestDecompressFgRunFirstLine(t *testing.T) {
	// 4x1 @ 8bpp: FG_RUN(4) → all white (fgPel=0xFF for 8bpp)
	src := []byte{0x24}
	got, err := Decompress(4, 1, 8, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []byte{0xFF, 0xFF, 0xFF, 0xFF}
	if !bytes.Equal(got, want) {
		t.Errorf("got %X, want %X", got, want)
	}
}

// TestDecompressFgRunSecondLine checks foreground XOR.
func TestDecompressFgRunSecondLine(t *testing.T) {
	// 4x2 @ 8bpp: Row 0 = [0x10, 0x20, 0x30, 0x40]
	// FG_RUN on row 1: XOR fgPel(0xFF) with above
	row0 := []byte{0x10, 0x20, 0x30, 0x40}
	src := []byte{0x84, 0x10, 0x20, 0x30, 0x40, 0x24}

	got, err := Decompress(4, 2, 8, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := make([]byte, 8)
	copy(want[:4], row0)
	for i := range 4 {
		want[4+i] = 0xFF ^ row0[i]
	}
	if !bytes.Equal(got, want) {
		t.Errorf("got %X, want %X", got, want)
	}
}

// TestDecompressColorRun checks repeated colors.
func TestDecompressColorRun(t *testing.T) {
	// 4x1 @ 8bpp: COLOR_RUN(4, 0x42)
	src := []byte{0x64, 0x42}
	got, err := Decompress(4, 1, 8, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []byte{0x42, 0x42, 0x42, 0x42}
	if !bytes.Equal(got, want) {
		t.Errorf("got %X, want %X", got, want)
	}
}

// TestDecompressFgBgImage checks mask bit order.
func TestDecompressFgBgImage(t *testing.T) {
	// 8x1 @ 8bpp: FGBG_IMAGE(8, mask=0xA5)
	// Mask 0xA5 = 10100101 → LSB first: bits 0,2,5,7 are set
	// bit set → fgPel (0xFF), bit clear → black (0x00)
	src := []byte{0x41, 0xA5}
	got, err := Decompress(8, 1, 8, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// LSB first: bit0=1, bit1=0, bit2=1, bit3=0, bit4=0, bit5=1, bit6=0, bit7=1
	want := []byte{0xFF, 0x00, 0xFF, 0x00, 0x00, 0xFF, 0x00, 0xFF}
	if !bytes.Equal(got, want) {
		t.Errorf("got %X, want %X", got, want)
	}
}

// TestDecompressDitheredRun checks color pairs.
func TestDecompressDitheredRun(t *testing.T) {
	// 6x1 @ 8bpp: DITHERED_RUN(3, 0xAA, 0x55) → 3 pairs = 6 pixels
	src := []byte{0xE3, 0xAA, 0x55}
	got, err := Decompress(6, 1, 8, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []byte{0xAA, 0x55, 0xAA, 0x55, 0xAA, 0x55}
	if !bytes.Equal(got, want) {
		t.Errorf("got %X, want %X", got, want)
	}
}

// TestDecompressSpecialOrders checks fixed masks and colors.
func TestDecompressSpecialOrders(t *testing.T) {
	t.Run("White", func(t *testing.T) {
		// 1x1 @ 8bpp
		src := []byte{0xFD}
		got, err := Decompress(1, 1, 8, src)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got[0] != 0xFF {
			t.Errorf("got %X, want FF", got[0])
		}
	})

	t.Run("Black", func(t *testing.T) {
		// 1x1 @ 8bpp
		src := []byte{0xFE}
		got, err := Decompress(1, 1, 8, src)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got[0] != 0x00 {
			t.Errorf("got %X, want 00", got[0])
		}
	})

	t.Run("SpecialFGBG1", func(t *testing.T) {
		// 8x1 @ 8bpp, mask=0x03 → bits 0,1 set
		src := []byte{0xF9}
		got, err := Decompress(8, 1, 8, src)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []byte{0xFF, 0xFF, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
		if !bytes.Equal(got, want) {
			t.Errorf("got %X, want %X", got, want)
		}
	})

	t.Run("SpecialFGBG2", func(t *testing.T) {
		// 8x1 @ 8bpp, mask=0x05 → bits 0,2 set
		src := []byte{0xFA}
		got, err := Decompress(8, 1, 8, src)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []byte{0xFF, 0x00, 0xFF, 0x00, 0x00, 0x00, 0x00, 0x00}
		if !bytes.Equal(got, want) {
			t.Errorf("got %X, want %X", got, want)
		}
	})
}

// TestDecompressFInsertFgPel checks consecutive runs.
func TestDecompressFInsertFgPel(t *testing.T) {
	// 8x1 @ 8bpp: BG_RUN(4) then BG_RUN(4)
	// First BG_RUN: 4 black pixels, sets fInsertFgPel=true
	// Second BG_RUN: fInsertFgPel → write 1 fg pixel (0xFF), then 3 bg pixels
	src := []byte{4, 4}
	got, err := Decompress(8, 1, 8, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []byte{0x00, 0x00, 0x00, 0x00, 0xFF, 0x00, 0x00, 0x00}
	if !bytes.Equal(got, want) {
		t.Errorf("got %X, want %X", got, want)
	}
}

// TestDecompressMultiBpp checks the default foreground.
func TestDecompressMultiBpp(t *testing.T) {
	tests := []struct {
		name     string
		bpp      int
		whitePel []byte
	}{
		{"8bpp", 8, []byte{0xFF}},
		{"16bpp", 16, []byte{0xFF, 0xFF}},
		{"24bpp", 24, []byte{0xFF, 0xFF, 0xFF}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// 1x1: FG_RUN(1) → white pixel
			src := []byte{0x21}
			got, err := Decompress(1, 1, tt.bpp, src)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !bytes.Equal(got, tt.whitePel) {
				t.Errorf("got %X, want %X", got, tt.whitePel)
			}
		})
	}
}

// TestDecompressErrors checks input validation.
func TestDecompressErrors(t *testing.T) {
	t.Run("UnsupportedBpp", func(t *testing.T) {
		_, err := Decompress(1, 1, 7, []byte{0xFD})
		if err == nil {
			t.Fatal("expected error for bpp=7")
		}
	})

	t.Run("TruncatedSource", func(t *testing.T) {
		// COLOR_RUN(1) but no pixel byte follows
		src := []byte{0x61} // code 3, runLength 1
		_, err := Decompress(1, 1, 8, src)
		if err == nil {
			t.Fatal("expected error for truncated source")
		}
	})

	t.Run("TruncatedMegaRunLength", func(t *testing.T) {
		// Mega opcode 0xF0 but only 1 byte for run length instead of 2
		src := []byte{0xF0, 0x04}
		_, err := Decompress(4, 1, 8, src)
		if err == nil {
			t.Fatal("expected error for truncated mega run length")
		}
	})
}

// TestDecompressSetFgFgRun checks foreground replacement.
func TestDecompressSetFgFgRun(t *testing.T) {
	// 4x1 @ 8bpp: SET_FG_FG_RUN with fg=0x42, run=4
	src := []byte{0xC4, 0x42}
	got, err := Decompress(4, 1, 8, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []byte{0x42, 0x42, 0x42, 0x42}
	if !bytes.Equal(got, want) {
		t.Errorf("got %X, want %X", got, want)
	}
}

// TestDecompressMegaOrders checks a long background order.
func TestDecompressMegaOrders(t *testing.T) {
	// 4x1 @ 8bpp: Mega BG_RUN(4) → all black
	src := []byte{0xF0, 4, 0}
	got, err := Decompress(4, 1, 8, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []byte{0, 0, 0, 0}
	if !bytes.Equal(got, want) {
		t.Errorf("got %X, want %X", got, want)
	}
}

// TestDecompressMegaColorImage checks a long literal order.
func TestDecompressMegaColorImage(t *testing.T) {
	pixels := []byte{0x11, 0x22, 0x33, 0x44}
	src := append([]byte{0xF4, 4, 0}, pixels...)
	got, err := Decompress(4, 1, 8, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !bytes.Equal(got, pixels) {
		t.Errorf("got %X, want %X", got, pixels)
	}
}

// TestDecompress15Bpp checks two-byte pixels.
func TestDecompress15Bpp(t *testing.T) {
	// 1x1 @ 15bpp: FG_RUN(1) → mix = 0xFFFF (same as 16bpp)
	src := []byte{0x21}
	got, err := Decompress(1, 1, 15, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []byte{0xFF, 0xFF}
	if !bytes.Equal(got, want) {
		t.Errorf("got %X, want %X", got, want)
	}
}

// TestDecompressMultiRow16bpp checks packed XOR.
func TestDecompressMultiRow16bpp(t *testing.T) {
	// 2x2 @ 16bpp: Row 0 = COLOR_IMAGE([0x34,0x12, 0x78,0x56])
	//              Row 1 = FG_RUN(2) → XOR 0xFFFF with above
	src := []byte{0x82, 0x34, 0x12, 0x78, 0x56, 0x22}

	got, err := Decompress(2, 2, 16, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Row 1: 0xFFFF ^ 0x1234 = 0xEDCB, 0xFFFF ^ 0x5678 = 0xA987
	want := []byte{0x34, 0x12, 0x78, 0x56, 0xCB, 0xED, 0x87, 0xA9}
	if !bytes.Equal(got, want) {
		t.Errorf("got %X, want %X", got, want)
	}
}

// TestDecompressFgBgImageExtended checks a partial mask.
func TestDecompressFgBgImageExtended(t *testing.T) {
	// Test FGBG_IMAGE with extended run length (next byte + 1).
	// 9 pixels can't be encoded embedded (9/8 = 1 remainder 1), use extended.
	// Encode: 0x40 (code=2, runLength=0), 0x08 (8 + 1 = 9), then 2 mask bytes.
	mask := []byte{0xFF, 0x01} // 8 fg + 1 fg = 9 fg pixels
	src := append([]byte{0x40, 0x08}, mask...)
	got, err := Decompress(9, 1, 8, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := bytes.Repeat([]byte{0xFF}, 9)
	if !bytes.Equal(got, want) {
		t.Errorf("got %X, want %X", got, want)
	}
}

// TestDecompressSetFgFgBgImageLite checks a lite mask.
func TestDecompressSetFgFgBgImageLite(t *testing.T) {
	// Test lite SET_FG_FGBG_IMAGE (code 0xD, high nibble of 0xD0-0xDF).
	// SET_FG_FGBG_IMAGE reads a fg pixel, then processes mask like FGBG_IMAGE.
	// Embedded: low 4 bits hold pixelCount/8, decoder multiplies by 8.
	// 0xD1 → code=0xD, embedded=1 → runLength = 1*8 = 8 pixels.
	fg := byte(0x42)
	mask := []byte{0xA5} // 10100101 → bits 0,2,5,7 set
	src := append([]byte{0xD1, fg}, mask...)
	got, err := Decompress(8, 1, 8, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// bit set → fg(0x42), bit clear → bg(0x00) on first line
	want := []byte{0x42, 0x00, 0x42, 0x00, 0x00, 0x42, 0x00, 0x42}
	if !bytes.Equal(got, want) {
		t.Errorf("got %X, want %X", got, want)
	}
}

// TestDecompressSetFgFgBgImageLiteExtended checks its count.
func TestDecompressSetFgFgBgImageLiteExtended(t *testing.T) {
	// Test lite SET_FG_FGBG_IMAGE with extended run length (next byte + 1).
	// 0xD0 → code=0xD, embedded=0 → read next byte + 1.
	// 0x07 → runLength = 7 + 1 = 8 pixels.
	fg := byte(0x42)
	mask := []byte{0xA5}
	src := append([]byte{0xD0, 0x07, fg}, mask...)
	got, err := Decompress(8, 1, 8, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []byte{0x42, 0x00, 0x42, 0x00, 0x00, 0x42, 0x00, 0x42}
	if !bytes.Equal(got, want) {
		t.Errorf("got %X, want %X", got, want)
	}
}

// TestDecompressExtendedRunLength checks the length bias.
func TestDecompressExtendedRunLength(t *testing.T) {
	// Test extended run length encoding: BG_RUN with runLength=0 in low bits
	// → next byte + 32
	// 40x1 @ 8bpp: BG_RUN(40) = [0x00, 0x08] (0 + 32 + 8 = 40)
	src := []byte{0, 8}
	got, err := Decompress(40, 1, 8, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := make([]byte, 40) // all zeros
	if !bytes.Equal(got, want) {
		t.Errorf("result doesn't match expected all-zeros for 40 pixels")
	}
}

// TestInterleavedScanlines checks state across order and row boundaries.
func TestInterleavedScanlines(t *testing.T) {
	for _, tc := range []struct {
		name               string
		width, height, bpp int
		src, want          []byte
	}{
		{"first crossing clears insertion", 2, 2, 8, []byte{3, 1}, []byte{0, 0, 0, 0}},
		{"later rows keep insertion", 2, 3, 8, []byte{2, 2, 2}, []byte{0, 0, 0, 0, 255, 0}},
		{"dither across odd rows", 3, 2, 15, []byte{0xe3, 1, 2, 3, 4},
			[]byte{1, 2, 3, 4, 1, 2, 3, 4, 1, 2, 3, 4}},
		{"persistent foreground", 2, 3, 16, []byte{0xc1, 1, 2, 0x21, 2, 2},
			[]byte{1, 2, 1, 2, 1, 2, 1, 2, 0, 0, 1, 2}},
		{"mask across rows", 3, 3, 24, []byte{0xd0, 8, 1, 2, 3, 0x93, 1},
			[]byte{1, 2, 3, 1, 2, 3, 0, 0, 0, 1, 2, 3, 0, 0, 0, 0, 0, 0, 1, 2, 3, 1, 2, 3, 1, 2, 3}},
		{"long mask counts pixels", 3, 1, 24, []byte{0xf7, 3, 0, 1, 2, 3, 5},
			[]byte{1, 2, 3, 0, 0, 0, 1, 2, 3}},
		{"extended lite run", 17, 1, 16, []byte{0xc0, 1, 9, 10}, bytes.Repeat([]byte{9, 10}, 17)},
		{"long color run", 258, 1, 24, []byte{0xf3, 2, 1, 7, 8, 9}, bytes.Repeat([]byte{7, 8, 9}, 258)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := bytes.Repeat([]byte{0x77}, len(tc.want)+1)
			got, err := DecompressInto(buf[:0], tc.width, tc.height, tc.bpp, tc.src)
			if err != nil || !bytes.Equal(got, tc.want) {
				t.Fatalf("got %x, %v, want %x", got, err, tc.want)
			}
			if &got[0] != &buf[0] || buf[len(got)] != 0x77 {
				t.Fatal("did not reuse the exact output region")
			}
		})
	}
}

// TestInterleavedSize checks one missing or excess pixel at each depth.
func TestInterleavedSize(t *testing.T) {
	for _, bpp := range []int{8, 15, 16, 24} {
		for _, src := range [][]byte{nil, {3}, {5}, {4, 0xfd}, {0xe3, 1, 2, 3, 4, 5, 6}} {
			buf := bytes.Repeat([]byte{0x77}, 4*((bpp+7)/8))
			got, err := DecompressInto(buf, 2, 2, bpp, src)
			if err == nil || got != nil {
				t.Fatalf("%d bpp: order %x returned %x, %v", bpp, src, got, err)
			}
			if len(src) > 0 && (src[0] == 5 || src[0] == 0xe3) && buf[0] != 0x77 {
				t.Fatalf("%d bpp: oversized order %x wrote pixels", bpp, src)
			}
		}
	}
}

// TestInterleavedOrders checks each prefix of complete order payloads.
func TestInterleavedOrders(t *testing.T) {
	for _, tc := range []struct {
		width int
		src   []byte
	}{
		{33, []byte{0, 1}},
		{2, []byte{0x82, 1, 2, 3, 4, 5, 6}},
		{3, []byte{0x63, 1, 2, 3}},
		{2, []byte{0xe1, 1, 2, 3, 4, 5, 6}},
		{1, []byte{0xc1, 1, 2, 3}},
		{9, []byte{0xd0, 8, 1, 2, 3, 0x93, 1}},
		{9, []byte{0xf2, 9, 0, 0x93, 1}},
	} {
		if _, err := Decompress(tc.width, 1, 24, tc.src); err != nil {
			t.Fatalf("complete order %x: %v", tc.src, err)
		}
		for n := range len(tc.src) {
			got, err := Decompress(tc.width, 1, 24, tc.src[:n])
			if err == nil || got != nil {
				t.Fatalf("accepted order %x truncated at %d", tc.src, n)
			}
		}
	}
}

// TestInvalidInterleaved checks invalid orders and image dimensions.
func TestInvalidInterleaved(t *testing.T) {
	for _, tc := range []struct {
		width, height int
		src           []byte
		want          error
	}{
		{1, 1, []byte{0xf0, 0, 0, 0xfd}, errDecompressFailed},
		{1, 1, []byte{0xa1}, errDecompressFailed},
		{1, 1, []byte{0xf5, 1, 0}, errDecompressFailed},
		{1, 1, []byte{0xff, 1, 0}, errDecompressFailed},
		{0, 1, []byte{1}, errDimensions},
		{1, -1, []byte{1}, errDimensions},
		{65536, 1, []byte{0xf0, 255, 255, 0xfd}, errDimensions},
		{8193, 8192, []byte{1}, errDimensions},
	} {
		got, err := Decompress(tc.width, tc.height, 8, tc.src)
		if got != nil || !errors.Is(err, tc.want) {
			t.Fatalf("%dx%d stream %x: got %d bytes, %v, want %v", tc.width, tc.height, tc.src, len(got), err, tc.want)
		}
	}
}

// BenchmarkInterleaved measures mixed orders with a reusable tile buffer.
func BenchmarkInterleaved(b *testing.B) {
	for _, tc := range []struct {
		name      string
		bpp, size int
	}{
		{"8bpp", 8, 1}, {"16bpp", 16, 2}, {"24bpp", 24, 3},
	} {
		b.Run(tc.name, func(b *testing.B) {
			pixel := []byte{0x11, 0x33, 0x55}[:tc.size]
			row := bytes.Repeat(pixel, 64)
			block := make([]byte, 0, len(row)+15)
			block = append(block, 0x80, 32) // 64 literal pixels.
			block = append(block, row...)
			block = append(block, 0, 32, 0x20, 32) // Copy the row, then XOR it.
			block = append(block, 0x48, 1, 2, 4, 8, 16, 32, 64, 128)
			src := bytes.Repeat(block, 16)
			dst := make([]byte, 64*64*tc.size)
			b.SetBytes(int64(len(dst)))
			b.ReportAllocs()
			for b.Loop() {
				var err error
				dst, err = DecompressInto(dst, 64, 64, tc.bpp, src)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
