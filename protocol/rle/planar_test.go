package rle

import (
	"bytes"
	"errors"
	"testing"
)

// TestDecodePlaneRLE_SingleRowAbsolute checks raw bytes.
func TestDecodePlaneRLE_SingleRowAbsolute(t *testing.T) {
	// 4-pixel wide, 1 row. Control: 0 run, 4 raw bytes.
	width, height := 4, 1
	src := []byte{
		0x40, // run=0, raw=4
		0xAA, 0xBB, 0xCC, 0xDD,
	}
	dst := make([]byte, width*height)
	consumed, err := decodePlaneRLEStrided(dst, src, width, height, 1)
	if err != nil {
		t.Fatal(err)
	}
	if consumed != len(src) {
		t.Errorf("consumed=%d, want %d", consumed, len(src))
	}
	want := []byte{0xAA, 0xBB, 0xCC, 0xDD}
	if !bytes.Equal(dst, want) {
		t.Errorf("got %X, want %X", dst, want)
	}
}

// TestDecodePlaneRLE_RunOnly checks the initial value.
func TestDecodePlaneRLE_RunOnly(t *testing.T) {
	// 8-pixel wide, 1 row. Control: 8 run, 0 raw → pixel stays 0.
	width, height := 8, 1
	src := []byte{
		0x08, // run=8, raw=0
	}
	dst := make([]byte, width*height)
	consumed, err := decodePlaneRLEStrided(dst, src, width, height, 1)
	if err != nil {
		t.Fatal(err)
	}
	if consumed != 1 {
		t.Errorf("consumed=%d, want 1", consumed)
	}
	want := make([]byte, 8) // all zeros (pixel starts at 0)
	if !bytes.Equal(dst, want) {
		t.Errorf("got %X, want %X", dst, want)
	}
}

// TestDecodePlaneRLE_RawThenRun checks the last raw value.
func TestDecodePlaneRLE_RawThenRun(t *testing.T) {
	// 6-pixel wide, 1 row. raw=2 (set pixel), run=4 (repeat last).
	width, height := 6, 1
	src := []byte{
		0x24,       // run=4, raw=2
		0x11, 0x22, // raw bytes; pixel becomes 0x22
	}
	dst := make([]byte, width*height)
	consumed, err := decodePlaneRLEStrided(dst, src, width, height, 1)
	if err != nil {
		t.Fatal(err)
	}
	if consumed != 3 {
		t.Errorf("consumed=%d, want 3", consumed)
	}
	// raw: 0x11, 0x22; run: 4 copies of 0x22
	want := []byte{0x11, 0x22, 0x22, 0x22, 0x22, 0x22}
	if !bytes.Equal(dst, want) {
		t.Errorf("got %X, want %X", dst, want)
	}
}

// TestDecodePlaneRLE_SpecialRun1 checks the 16-pixel bias.
func TestDecodePlaneRLE_SpecialRun1(t *testing.T) {
	// nRunLength=1 is special: actual = cRawBytes + 16, cRawBytes = 0.
	// ctrl = 0x31: low=1, high=3 → actual run = 3 + 16 = 19.
	width, height := 19, 1
	src := []byte{
		0x31, // 0x31: special run = 3+16=19
	}
	dst := make([]byte, width*height)
	consumed, err := decodePlaneRLEStrided(dst, src, width, height, 1)
	if err != nil {
		t.Fatal(err)
	}
	if consumed != 1 {
		t.Errorf("consumed=%d, want 1", consumed)
	}
	want := make([]byte, 19) // all zeros
	if !bytes.Equal(dst, want) {
		t.Errorf("got %X, want %X", dst, want)
	}
}

// TestDecodePlaneRLE_SpecialRun2 checks the 32-pixel bias.
func TestDecodePlaneRLE_SpecialRun2(t *testing.T) {
	// nRunLength=2 is special: actual = cRawBytes + 32, cRawBytes = 0.
	// ctrl = 0x52: low=2, high=5 → actual run = 5 + 32 = 37.
	width, height := 37, 1
	src := []byte{
		0x52, // 0x52: special run = 5+32=37
	}
	dst := make([]byte, width*height)
	consumed, err := decodePlaneRLEStrided(dst, src, width, height, 1)
	if err != nil {
		t.Fatal(err)
	}
	if consumed != 1 {
		t.Errorf("consumed=%d, want 1", consumed)
	}
	want := make([]byte, 37)
	if !bytes.Equal(dst, want) {
		t.Errorf("got %X, want %X", dst, want)
	}
}

// TestDecodePlaneRLE_64x64_F2_11_Pattern checks split runs.
func TestDecodePlaneRLE_64x64_F2_11_Pattern(t *testing.T) {
	// Real-world pattern: 64×64 plane encoded as repeating F2 11.
	// F2: low=2 (special), high=0x0F=15 → run = 15+32 = 47
	// 11: low=1 (special), high=1 → run = 1+16 = 17
	// Total per row: 47 + 17 = 64. All zeros (no raw bytes).
	width, height := 64, 64
	src := make([]byte, 0, height*2)
	for range height {
		src = append(src, 0xF2, 0x11)
	}
	dst := make([]byte, width*height)
	consumed, err := decodePlaneRLEStrided(dst, src, width, height, 1)
	if err != nil {
		t.Fatal(err)
	}
	if consumed != height*2 {
		t.Errorf("consumed=%d, want %d", consumed, height*2)
	}
	// All zeros: first row absolute=0, subsequent rows delta=0.
	for i, b := range dst {
		if b != 0 {
			t.Fatalf("dst[%d]=%d, want 0", i, b)
		}
	}
}

// TestDecodePlaneRLE_DeltaEncoding checks repeated deltas.
func TestDecodePlaneRLE_DeltaEncoding(t *testing.T) {
	// 4-pixel wide, 3 rows.
	// Row 0 (absolute): raw=4 → [10, 20, 30, 40]
	// Row 1 (delta): raw=1 (delta=+5 zigzag=10), run=3
	//   zigzag: +5 → encoded as 10 (5*2)
	//   pixel[0] = 10 + 5 = 15, run repeats delta=+5 for remaining
	//   pixel[1] = 20 + 5 = 25, pixel[2] = 30 + 5 = 35, pixel[3] = 40 + 5 = 45
	// Row 2 (delta): raw=0, run=4 (delta stays 0 from row init)
	//   pixel[0] = 15+0 = 15, etc.
	width, height := 4, 3
	src := []byte{
		// Row 0: 4 raw, 0 run
		0x40, 10, 20, 30, 40,
		// Row 1: 1 raw (zigzag +5 = 0x0A), 3 run
		0x13, 0x0A,
		// Row 2: 0 raw, 4 run (delta=0)
		0x04,
	}
	dst := make([]byte, width*height)
	consumed, err := decodePlaneRLEStrided(dst, src, width, height, 1)
	if err != nil {
		t.Fatal(err)
	}
	if consumed != len(src) {
		t.Errorf("consumed=%d, want %d", consumed, len(src))
	}
	want := []byte{
		10, 20, 30, 40, // row 0: absolute
		15, 25, 35, 45, // row 1: +5 delta
		15, 25, 35, 45, // row 2: +0 delta (same as row 1)
	}
	if !bytes.Equal(dst, want) {
		t.Errorf("got %v, want %v", dst, want)
	}
}

// TestDecodePlaneRLE_NegativeDelta checks odd delta codes.
func TestDecodePlaneRLE_NegativeDelta(t *testing.T) {
	// Zigzag encoding: odd byte = negative.
	// deltaValue=1 → -(1>>1) - 1 = -1
	// deltaValue=3 → -(3>>1) - 1 = -2
	width, height := 2, 2

	// Use non-special run lengths.
	src := []byte{
		// Row 0: raw=2 → [100, 200]
		0x20, 100, 200,
		// Row 1: raw=2 (delta -1, delta -2)
		// zigzag -1 = 1, zigzag -2 = 3
		0x20, 1, 3,
	}
	dst := make([]byte, width*height)
	consumed, err := decodePlaneRLEStrided(dst, src, width, height, 1)
	if err != nil {
		t.Fatal(err)
	}
	if consumed != len(src) {
		t.Errorf("consumed=%d, want %d", consumed, len(src))
	}
	want := []byte{
		100, 200, // row 0
		99, 198, // row 1: 100-1, 200-2
	}
	if !bytes.Equal(dst, want) {
		t.Errorf("got %v, want %v", dst, want)
	}
}

// TestDecodePlaneRLE_DeltaWrap checks byte arithmetic.
func TestDecodePlaneRLE_DeltaWrap(t *testing.T) {
	// Delta that overflows/underflows wraps around mod 256 (not clamped).
	width, height := 2, 2
	src := []byte{
		// Row 0: raw=2 → [2, 254]
		0x20, 2, 254,
		// Row 1: raw=2, deltas: -5 (zigzag=9), +5 (zigzag=10)
		0x20, 9, 10,
	}
	dst := make([]byte, width*height)
	consumed, err := decodePlaneRLEStrided(dst, src, width, height, 1)
	if err != nil {
		t.Fatal(err)
	}
	if consumed != len(src) {
		t.Errorf("consumed=%d, want %d", consumed, len(src))
	}
	// 2 + (-5) = -3 → byte(-3) = 253 (wraps)
	// 254 + 5 = 259 → byte(259) = 3 (wraps)
	want := []byte{2, 254, 253, 3}
	if !bytes.Equal(dst, want) {
		t.Errorf("got %v, want %v", dst, want)
	}
}

// TestDecodePlaneRLEStrided_Stride4 checks interleaving.
func TestDecodePlaneRLEStrided_Stride4(t *testing.T) {
	// Verify strided decode writes at stride-4 intervals.
	// 3-pixel wide, 2 rows.
	width, height := 3, 2
	stride := 4
	dst := make([]byte, width*height*stride)
	src := []byte{
		// Row 0: raw=3 → [0xAA, 0xBB, 0xCC]
		0x30, 0xAA, 0xBB, 0xCC,
		// Row 1: raw=3, deltas: +1(zigzag=2), +2(zigzag=4), +3(zigzag=6)
		0x30, 0x02, 0x04, 0x06,
	}
	consumed, err := decodePlaneRLEStrided(dst, src, width, height, stride)
	if err != nil {
		t.Fatal(err)
	}
	if consumed != len(src) {
		t.Errorf("consumed=%d, want %d", consumed, len(src))
	}
	// Row 0: dst[0]=0xAA, dst[4]=0xBB, dst[8]=0xCC
	// Row 1: dst[12]=0xAA+1=0xAB, dst[16]=0xBB+2=0xBD, dst[20]=0xCC+3=0xCF
	want := make([]byte, width*height*stride)
	want[0] = 0xAA
	want[4] = 0xBB
	want[8] = 0xCC
	want[12] = 0xAB
	want[16] = 0xBD
	want[20] = 0xCF
	if !bytes.Equal(dst, want) {
		t.Errorf("got %X, want %X", dst, want)
	}
}

// TestDecompressPlanar_NoAlphaRLE checks three planes.
func TestDecompressPlanar_NoAlphaRLE(t *testing.T) {
	// Header: RLE + NA (no alpha) = 0x30.
	// 2×1 image, 3 planes (R, G, B), each 2 bytes.
	width, height := 2, 1
	hdr := byte(planarRLE | planarNA) // 0x30
	src := []byte{
		hdr,
		// Red plane: raw=2 → [0xAA, 0xBB]
		0x20, 0xAA, 0xBB,
		// Green plane: raw=2 → [0xCC, 0xDD]
		0x20, 0xCC, 0xDD,
		// Blue plane: raw=2 → [0xEE, 0xFF]
		0x20, 0xEE, 0xFF,
	}
	dst, err := DecompressPlanar(nil, width, height, src)
	if err != nil {
		t.Fatal(err)
	}
	// Output is bottom-up RGBA. 1 row = no flip needed (height=1, dstY=0).
	// Pixel 0: R=0xAA, G=0xCC, B=0xEE, A=0xFF
	// Pixel 1: R=0xBB, G=0xDD, B=0xFF, A=0xFF
	want := []byte{0xAA, 0xCC, 0xEE, 0xFF, 0xBB, 0xDD, 0xFF, 0xFF}
	if !bytes.Equal(dst, want) {
		t.Errorf("got %X, want %X", dst, want)
	}
}

// TestDecompressPlanar_WithAlphaRLE checks alpha skipping.
func TestDecompressPlanar_WithAlphaRLE(t *testing.T) {
	// Header: RLE only = 0x10. Alpha present.
	// 2×1 image, 4 planes (A, R, G, B), each 2 bytes.
	width, height := 2, 1
	hdr := byte(planarRLE) // 0x10
	src := []byte{
		hdr,
		// The desktop must stay opaque despite these alpha samples.
		0x20, 0, 0x7F,
		// Red plane: raw=2 → [0x11, 0x22]
		0x20, 0x11, 0x22,
		// Green plane: raw=2 → [0x33, 0x44]
		0x20, 0x33, 0x44,
		// Blue plane: raw=2 → [0x55, 0x66]
		0x20, 0x55, 0x66,
	}
	dst, err := DecompressPlanar(nil, width, height, src)
	if err != nil {
		t.Fatal(err)
	}
	// Pixel 0: R=0x11, G=0x33, B=0x55, A=0xFF (alpha forced)
	// Pixel 1: R=0x22, G=0x44, B=0x66, A=0xFF (alpha forced)
	want := []byte{0x11, 0x33, 0x55, 0xFF, 0x22, 0x44, 0x66, 0xFF}
	if !bytes.Equal(dst, want) {
		t.Errorf("got %X, want %X", dst, want)
	}
}

// TestDecompressPlanar_NoVerticalFlip checks wire row order.
func TestDecompressPlanar_NoVerticalFlip(t *testing.T) {
	// 1×2 image (1 wide, 2 tall), 3 planes (no alpha).
	// Planar stream is bottom-up (matching RDP convention), no flip needed.
	width, height := 1, 2
	hdr := byte(planarRLE | planarNA) // 0x30
	src := []byte{
		hdr,
		// Red plane: raw=1 (val=0xAA), run=0 for row 0; delta row 1
		0x10, 0xAA, // row 0: R=0xAA
		0x10, 0x04, // row 1: delta +2 (zigzag 4) → 0xAA+2=0xAC
		// Green plane:
		0x10, 0x10, // row 0: G=0x10
		0x10, 0x00, // row 1: delta 0 → 0x10
		// Blue plane:
		0x10, 0xFF, // row 0: B=0xFF
		0x10, 0x01, // row 1: delta -1 (zigzag 1) → 0xFE
	}
	dst, err := DecompressPlanar(nil, width, height, src)
	if err != nil {
		t.Fatal(err)
	}
	// Output preserves stream order (bottom-up RGBA): row 0 first, row 1 second.
	// Pixel at dst[0..3] = row 0: R=0xAA, G=0x10, B=0xFF, A=0xFF
	// Pixel at dst[4..7] = row 1: R=0xAC, G=0x10, B=0xFE, A=0xFF
	want := []byte{
		0xAA, 0x10, 0xFF, 0xFF, // row 0
		0xAC, 0x10, 0xFE, 0xFF, // row 1
	}
	if !bytes.Equal(dst, want) {
		t.Errorf("got %X, want %X", dst, want)
	}
}

// TestPlanarSubsampling checks partial 2x2 blocks at the image edges.
func TestPlanarSubsampling(t *testing.T) {
	// Y increases by one each row. Each pair of rows shares two Co/Cg
	// samples. Distinct signed values expose channel swaps and stale reads.
	raw := []byte{
		0x29,
		10, 20, 30, 11, 21, 31, 12, 22, 32,
		1, 254, 3, 252,
		5, 6, 249, 248,
		0xaa, // optional pad
	}
	compressed := []byte{
		0x19,
		3, 3, 3, // alpha
		0x30, 10, 20, 30, 0x30, 2, 2, 2, 0x30, 2, 2, 2,
		0x20, 1, 254, 0x20, 4, 3,
		0x20, 5, 6, 0x20, 23, 27,
	}
	want := []byte{
		6, 15, 4, 255, 16, 25, 14, 255, 22, 36, 26, 255,
		7, 16, 5, 255, 17, 26, 15, 255, 23, 37, 27, 255,
		22, 5, 16, 255, 32, 15, 26, 255, 36, 24, 44, 255,
	}
	for _, src := range [][]byte{raw, compressed} {
		buf := bytes.Repeat([]byte{0x77}, len(want)+1)
		got, err := DecompressPlanar(buf[:0], 3, 3, src)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("header %x: got %v, %v, want %v", src[0], got, err, want)
		}
		if &got[0] != &buf[0] || buf[len(got)] != 0x77 {
			t.Fatal("did not reuse the exact output region")
		}
	}
}

// TestPlanarColors checks opaque RGB, signed chroma and saturation.
func TestPlanarColors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		src, want []byte
	}{
		{"raw RGB with alpha and pad", []byte{0, 0, 1, 2, 3, 4, 5, 6, 7, 8}, []byte{2, 4, 6, 255, 3, 5, 7, 255}},
		{"raw color loss", []byte{0x22, 250, 5, 10, 250, 251, 4}, []byte{255, 240, 240, 255, 0, 13, 9, 255}},
		{"compressed color loss", []byte{0x32, 0x20, 250, 5, 0x20, 10, 250, 0x20, 251, 4},
			[]byte{255, 240, 240, 255, 0, 13, 9, 255}},
		{"maximum loss", []byte{0x27, 120, 255, 254}, []byte{184, 0, 255, 255}},
		{"empty control", []byte{0x30, 0, 0x10, 1, 0x10, 2, 0x10, 3}, []byte{1, 2, 3, 255}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecompressPlanar(nil, len(tc.want)/4, 1, tc.src)
			if err != nil || !bytes.Equal(got, tc.want) {
				t.Fatalf("got %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}

// TestPlanarErrors checks invalid metadata and incomplete scanlines.
func TestPlanarErrors(t *testing.T) {
	for _, tc := range []struct {
		name          string
		width, height int
		src           []byte
		want          error
	}{
		{"missing header", 1, 1, nil, errPlanarShort},
		{"zero width", 0, 1, []byte{0x20}, errDimensions},
		{"negative height", 1, -1, []byte{0x20}, errDimensions},
		{"wide", 65536, 1, []byte{0x20}, errDimensions},
		{"large", 8193, 8192, []byte{0x20}, errDimensions},
		{"subsampled RGB", 1, 1, []byte{0x28, 1, 2, 3}, errPlanarFormat},
		{"raw alpha", 2, 1, []byte{0, 1}, errPlanarShort},
		{"raw color", 2, 1, []byte{0x20, 1, 2, 3, 4, 5}, errPlanarShort},
		{"raw odd chroma", 3, 1, []byte{0x29, 1, 2, 3, 4, 5, 6}, errPlanarShort},
		{"alpha overrun", 2, 1, []byte{0x10, 3}, errPlanarOverrun},
		{"color overrun", 2, 2, []byte{0x30, 0x10, 1, 0x20, 2, 3}, errPlanarOverrun},
		{"delta overrun", 2, 2, []byte{0x30, 0x20, 1, 2, 3}, errPlanarOverrun},
		{"short segment", 2, 1, []byte{0x30, 0x20, 1}, errPlanarShort},
		{"missing delta", 2, 2, []byte{0x30, 0x20, 1, 2}, errPlanarShort},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecompressPlanar(nil, tc.width, tc.height, tc.src)
			if got != nil || !errors.Is(err, tc.want) {
				t.Fatalf("got %d bytes, %v, want no pixels and %v", len(got), err, tc.want)
			}
		})
	}
}

// BenchmarkDecompressPlanar_64x64 measures compressed tiles.
func BenchmarkDecompressPlanar_64x64(b *testing.B) {
	width, height := 64, 64
	// Build a valid planar RLE source: header + 3 planes (no alpha), each all-zeros.
	src := make([]byte, 0, 1+3*height*2)
	src = append(src, byte(planarRLE|planarNA)) // 0x30
	for range 3 {
		for range height {
			src = append(src, 0xF2, 0x11) // 47+17=64 run per row
		}
	}
	var dst []byte
	b.ResetTimer()
	b.ReportAllocs()
	for b.Loop() {
		var err error
		dst, err = DecompressPlanar(dst, width, height, src)
		if err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkDecompressPlanar_1920x1080 measures raw full HD frames.
func BenchmarkDecompressPlanar_1920x1080(b *testing.B) {
	width, height := 1920, 1080
	// Build an uncompressed planar source (no RLE) with no alpha.
	planeSize := width * height
	src := make([]byte, 1+3*planeSize)
	src[0] = byte(planarNA) // 0x20 (no RLE, no alpha)
	var dst []byte
	b.ResetTimer()
	b.ReportAllocs()
	for b.Loop() {
		var err error
		dst, err = DecompressPlanar(dst, width, height, src)
		if err != nil {
			b.Fatal(err)
		}
	}
}
