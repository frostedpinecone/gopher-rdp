package nscodec

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"
)

// TestDecodePlaneRLE_Run checks a short repeat and its literal tail.
func TestDecodePlaneRLE_Run(t *testing.T) {
	// RLE: value=0x42, duplicate=0x42, factor=3 → run of 5 (3+2)
	// EndData: 0xAA 0xBB 0xCC 0xDD
	src := []byte{0x42, 0x42, 3, 0xAA, 0xBB, 0xCC, 0xDD}
	dstSize := 9 // 5 run + 4 enddata
	dst := make([]byte, dstSize)
	if err := decodePlaneRLE(dst, src); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if dst[i] != 0x42 {
			t.Errorf("dst[%d] = 0x%02X, want 0x42", i, dst[i])
		}
	}
	if dst[5] != 0xAA || dst[6] != 0xBB || dst[7] != 0xCC || dst[8] != 0xDD {
		t.Errorf("EndData = %v, want [AA BB CC DD]", dst[5:9])
	}
}

// TestDecodePlaneRLE_LongRun checks the extended run count.
func TestDecodePlaneRLE_LongRun(t *testing.T) {
	// Long run: value=0x10, dup=0x10, factor=0xFF, count(u32)=300
	src := []byte{0x10, 0x10, 0xff, 0x2c, 1, 0, 0, 1, 2, 3, 4}

	dstSize := 304 // 300 run + 4 enddata
	dst := make([]byte, dstSize)
	if err := decodePlaneRLE(dst, src); err != nil {
		t.Fatal(err)
	}
	for i := range 300 {
		if dst[i] != 0x10 {
			t.Fatalf("dst[%d] = 0x%02X, want 0x10", i, dst[i])
		}
	}
	if dst[300] != 0x01 || dst[301] != 0x02 || dst[302] != 0x03 || dst[303] != 0x04 {
		t.Errorf("EndData = %v", dst[300:304])
	}
}

// TestDecodePlaneRLE_Literal checks a plane of distinct bytes.
func TestDecodePlaneRLE_Literal(t *testing.T) {
	// All distinct bytes — each is a literal
	// Need dstSize = 8 (4 literals + 4 enddata)
	src := []byte{0x01, 0x02, 0x03, 0x04, 0xE1, 0xE2, 0xE3, 0xE4}
	dstSize := 8
	dst := make([]byte, dstSize)
	if err := decodePlaneRLE(dst, src); err != nil {
		t.Fatal(err)
	}
	want := []byte{0x01, 0x02, 0x03, 0x04, 0xE1, 0xE2, 0xE3, 0xE4}
	for i, b := range want {
		if dst[i] != b {
			t.Errorf("dst[%d] = 0x%02X, want 0x%02X", i, dst[i], b)
		}
	}
}

// TestDecodePlaneRLE_EndData checks an uncompressed five-byte plane.
func TestDecodePlaneRLE_EndData(t *testing.T) {
	// One literal + 4 enddata
	src := []byte{0xFF, 0xDE, 0xAD, 0xBE, 0xEF}
	dstSize := 5
	dst := make([]byte, dstSize)
	if err := decodePlaneRLE(dst, src); err != nil {
		t.Fatal(err)
	}
	if dst[0] != 0xFF {
		t.Errorf("dst[0] = 0x%02X, want 0xFF", dst[0])
	}
	if dst[1] != 0xDE || dst[2] != 0xAD || dst[3] != 0xBE || dst[4] != 0xEF {
		t.Errorf("EndData = %v, want [DE AD BE EF]", dst[1:5])
	}
}

// TestDecodePlane_Uncompressed checks a raw plane.
func TestDecodePlane_Uncompressed(t *testing.T) {
	// When srcLen == dstSize, raw copy
	src := []byte{10, 20, 30, 40, 50}
	dst := make([]byte, 5)
	if err := decodePlaneRLE(dst, src); err != nil {
		t.Fatal(err)
	}
	for i, b := range src {
		if dst[i] != b {
			t.Errorf("dst[%d] = %d, want %d", i, dst[i], b)
		}
	}
}

// TestDecompress_NoSubsampling checks full-sized color planes.
func TestDecompress_NoSubsampling(t *testing.T) {
	// 2x2 image, no subsampling, colorLossLevel=1 (shift=0)
	width, height := 2, 2
	pixelCount := width * height

	// Planes: all uncompressed (srcLen == dstSize)
	luma := []byte{128, 128, 128, 128}
	co := []byte{0, 0, 0, 0} // co=0 after int8 cast
	cg := []byte{0, 0, 0, 0} // cg=0 after int8 cast
	alpha := []byte{255, 255, 255, 255}

	// Header: lumaLen(4) + coLen(4) + cgLen(4) + alphaLen(4) + colorLossLevel(1) + chromaSubLevel(1) + reserved(2)
	hdr := make([]byte, headerSize)
	binary.LittleEndian.PutUint32(hdr[0:], uint32(len(luma)))
	binary.LittleEndian.PutUint32(hdr[4:], uint32(len(co)))
	binary.LittleEndian.PutUint32(hdr[8:], uint32(len(cg)))
	binary.LittleEndian.PutUint32(hdr[12:], uint32(len(alpha)))
	hdr[16] = 1 // colorLossLevel
	hdr[17] = 0 // chromaSubLevel (no subsampling)
	src := slices.Concat(hdr, luma, co, cg, alpha)

	dst, _, err := Decompress(nil, nil, width, height, src, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(dst) != pixelCount*4 {
		t.Fatalf("dst len = %d, want %d", len(dst), pixelCount*4)
	}

	// Y=128, Co=0, Cg=0 → R=128, G=128, B=128
	for i := range pixelCount {
		off := i * 4
		if dst[off] != 128 || dst[off+1] != 128 || dst[off+2] != 128 {
			t.Errorf("pixel %d: R=%d G=%d B=%d, want 128/128/128", i, dst[off], dst[off+1], dst[off+2])
		}
		if dst[off+3] != 255 {
			t.Errorf("pixel %d: A=%d, want 255", i, dst[off+3])
		}
	}
}

// TestDecompress_WithSubsampling checks compact chroma planes.
func TestDecompress_WithSubsampling(t *testing.T) {
	// 4x4 image, chromaSub=1 → chroma is 2x2
	width, height := 4, 4
	pixelCount := width * height
	chromaW := (width + 1) / 2
	chromaH := (height + 1) / 2
	chromaSize := chromaW * chromaH // 4

	luma := make([]byte, pixelCount)
	for i := range luma {
		luma[i] = 128
	}
	co := make([]byte, chromaSize) // all zeros
	cg := make([]byte, chromaSize) // all zeros
	alpha := make([]byte, pixelCount)
	for i := range alpha {
		alpha[i] = 200
	}

	hdr := make([]byte, headerSize)
	binary.LittleEndian.PutUint32(hdr[0:], uint32(len(luma)))
	binary.LittleEndian.PutUint32(hdr[4:], uint32(len(co)))
	binary.LittleEndian.PutUint32(hdr[8:], uint32(len(cg)))
	binary.LittleEndian.PutUint32(hdr[12:], uint32(len(alpha)))
	hdr[16] = 1 // colorLossLevel
	hdr[17] = 1 // chromaSubLevel
	src := slices.Concat(hdr, luma, co, cg, alpha)

	dst, _, err := Decompress(nil, nil, width, height, src, nil)
	if err != nil {
		t.Fatal(err)
	}

	for i := range pixelCount {
		off := i * 4
		if dst[off] != 128 || dst[off+1] != 128 || dst[off+2] != 128 {
			t.Errorf("pixel %d: R=%d G=%d B=%d, want 128/128/128", i, dst[off], dst[off+1], dst[off+2])
		}
		if dst[off+3] != 200 {
			t.Errorf("pixel %d: A=%d, want 200", i, dst[off+3])
		}
	}
}

// TestDecompress_ColorLoss checks chroma scaling.
func TestDecompress_ColorLoss(t *testing.T) {
	// colorLossLevel=3 → shift=2
	// co=0x10 → int8(0x10 << 2) = int8(0x40) = 64
	// cg=0x08 → int8(0x08 << 2) = int8(0x20) = 32
	// Y=128: R=128+64-32=160, G=128+32=160, B=128-64-32=32
	width, height := 1, 1

	luma := []byte{128}
	co := []byte{0x10}
	cg := []byte{0x08}
	alpha := []byte{255}

	hdr := make([]byte, headerSize)
	binary.LittleEndian.PutUint32(hdr[0:], 1)
	binary.LittleEndian.PutUint32(hdr[4:], 1)
	binary.LittleEndian.PutUint32(hdr[8:], 1)
	binary.LittleEndian.PutUint32(hdr[12:], 1)
	hdr[16] = 3 // colorLossLevel
	hdr[17] = 0 // no subsampling
	src := slices.Concat(hdr, luma, co, cg, alpha)

	dst, _, err := Decompress(nil, nil, width, height, src, nil)
	if err != nil {
		t.Fatal(err)
	}

	r, g, b, a := dst[0], dst[1], dst[2], dst[3]
	if r != 160 || g != 160 || b != 32 || a != 255 {
		t.Errorf("RGBA = %d/%d/%d/%d, want 160/160/32/255", r, g, b, a)
	}
}

// TestDecompress_Clamp checks positive color saturation.
func TestDecompress_Clamp(t *testing.T) {
	// Test clamping: Y=250, co=0x40→int8(0x40<<0)=64, cg=0
	// R = 250+64-0 = 314 → clamp to 255
	// G = 250+0 = 250
	// B = 250-64-0 = 186
	width, height := 1, 1

	luma := []byte{250}
	co := []byte{0x40} // int8(0x40) = 64
	cg := []byte{0}
	alpha := []byte{255}

	hdr := make([]byte, headerSize)
	binary.LittleEndian.PutUint32(hdr[0:], 1)
	binary.LittleEndian.PutUint32(hdr[4:], 1)
	binary.LittleEndian.PutUint32(hdr[8:], 1)
	binary.LittleEndian.PutUint32(hdr[12:], 1)
	hdr[16] = 1 // colorLossLevel (shift=0)
	hdr[17] = 0
	src := slices.Concat(hdr, luma, co, cg, alpha)

	dst, _, err := Decompress(nil, nil, width, height, src, nil)
	if err != nil {
		t.Fatal(err)
	}

	r, g, b := dst[0], dst[1], dst[2]
	if r != 255 { // clamped
		t.Errorf("R = %d, want 255 (clamped)", r)
	}
	if g != 250 {
		t.Errorf("G = %d, want 250", g)
	}
	if b != 186 {
		t.Errorf("B = %d, want 186", b)
	}
}

// TestDecompress_ClampNegative checks negative color saturation.
func TestDecompress_ClampNegative(t *testing.T) {
	// Test negative clamping: Y=10, co=0xC0→int8(0xC0)=-64, cg=0
	// R = 10+(-64)-0 = -54 → clamp to 0
	// G = 10+0 = 10
	// B = 10-(-64)-0 = 74
	width, height := 1, 1

	luma := []byte{10}
	co := []byte{0xC0} // int8(0xC0) = -64
	cg := []byte{0}
	alpha := []byte{255}

	hdr := make([]byte, headerSize)
	binary.LittleEndian.PutUint32(hdr[0:], 1)
	binary.LittleEndian.PutUint32(hdr[4:], 1)
	binary.LittleEndian.PutUint32(hdr[8:], 1)
	binary.LittleEndian.PutUint32(hdr[12:], 1)
	hdr[16] = 1
	hdr[17] = 0
	src := slices.Concat(hdr, luma, co, cg, alpha)

	dst, _, err := Decompress(nil, nil, width, height, src, nil)
	if err != nil {
		t.Fatal(err)
	}

	r, g, b := dst[0], dst[1], dst[2]
	if r != 0 { // clamped
		t.Errorf("R = %d, want 0 (clamped)", r)
	}
	if g != 10 {
		t.Errorf("G = %d, want 10", g)
	}
	if b != 74 {
		t.Errorf("B = %d, want 74", b)
	}
}

// TestDecompress_BufferReuse checks both returned backing arrays.
func TestDecompress_BufferReuse(t *testing.T) {
	width, height := 2, 2

	buildSrc := func(y byte) []byte {
		luma := []byte{y, y, y, y}
		co := []byte{0, 0, 0, 0}
		cg := []byte{0, 0, 0, 0}
		alpha := []byte{255, 255, 255, 255}

		hdr := make([]byte, headerSize)
		binary.LittleEndian.PutUint32(hdr[0:], 4)
		binary.LittleEndian.PutUint32(hdr[4:], 4)
		binary.LittleEndian.PutUint32(hdr[8:], 4)
		binary.LittleEndian.PutUint32(hdr[12:], 4)
		hdr[16] = 1
		hdr[17] = 0
		return slices.Concat(hdr, luma, co, cg, alpha)
	}

	// First call — allocates
	dst, planes, err := Decompress(nil, nil, width, height, buildSrc(100), nil)
	if err != nil {
		t.Fatal(err)
	}
	if dst[0] != 100 {
		t.Fatalf("first call: R = %d, want 100", dst[0])
	}

	// Second call — reuses buffers
	dst2, planes2, err := Decompress(dst, planes, width, height, buildSrc(200), nil)
	if err != nil {
		t.Fatal(err)
	}
	if dst2[0] != 200 {
		t.Fatalf("second call: R = %d, want 200", dst2[0])
	}
	// Verify it actually reused the slice backing arrays
	if &dst2[0] != &dst[0] {
		t.Errorf("dst buffer was reallocated (cap %d vs %d)", cap(dst2), cap(dst))
	}
	if &planes2[0] != &planes[0] {
		t.Errorf("planes buffer was reallocated (cap %d vs %d)", cap(planes2), cap(planes))
	}
}

// TestDecompress_ShortHeader checks a truncated plane header.
func TestDecompress_ShortHeader(t *testing.T) {
	_, _, err := Decompress(nil, nil, 1, 1, make([]byte, 19), nil)
	if err == nil {
		t.Fatal("expected error for short header")
	}
}

// TestPlaneLengths checks the boundaries before either buffer grows.
func TestPlaneLengths(t *testing.T) {
	header := make([]byte, 20)
	header[16] = 1
	dst, scratch := []byte{77}, []byte{66}
	_, _, err := Decompress(dst, scratch, 0, 3, header, nil)
	if !errors.Is(err, errDimensions) {
		t.Errorf("empty bitmap: %v", err)
	}
	header[0], header[4] = 1, 1
	pixels, planesBuf, err := Decompress(dst, scratch, 3, 3, slices.Concat(header, []byte{42}), nil)
	if !errors.Is(err, errTruncatedPayload) || len(pixels) != 1 || len(planesBuf) != 1 ||
		&pixels[0] != &dst[0] || &planesBuf[0] != &scratch[0] || dst[0] != 77 || scratch[0] != 66 {
		t.Errorf("short payload: %v, pixels %x, planes %x", err, pixels, planesBuf)
	}
}

// TestPaddedPlanes checks row padding, signed chroma and packed alpha.
func TestPaddedPlanes(t *testing.T) {
	// Two rows of three pixels, each padded to eight luma bytes.
	packet := []byte{
		16, 0, 0, 0, 4, 0, 0, 0, 4, 0, 0, 0, 6, 0, 0, 0, 2, 1, 0, 0,
		100, 110, 120, 1, 2, 3, 4, 5, 130, 140, 150, 6, 7, 8, 9, 10,
		0xfe, 3, 0, 0, 1, 0xff, 0, 0,
		1, 2, 3, 4, 5, 6,
	}
	want := []byte{
		94, 102, 102, 1, 104, 112, 112, 2, 128, 118, 116, 3,
		124, 132, 132, 4, 134, 142, 142, 5, 158, 148, 146, 6,
	}
	got, _, err := Decompress(nil, nil, 3, 2, packet, nil)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("padded rows = %v, %v, want %v", got, err, want)
	}
}

// TestPlaneRuns checks literals next to runs and the four-byte trailer.
func TestPlaneRuns(t *testing.T) {
	dst := make([]byte, 12)
	src := []byte{1, 2, 2, 4, 3, 4, 5, 6, 7}
	want := []byte{1, 2, 2, 2, 2, 2, 2, 3, 4, 5, 6, 7}
	if err := decodePlaneRLE(dst, src); err != nil || !bytes.Equal(dst, want) {
		t.Fatalf("mixed run = %x, %v", dst, err)
	}
	for _, tc := range []struct {
		prefix []byte
		want   error
	}{
		{[]byte{2, 2}, errTruncatedRLE},
		{[]byte{2, 2, 255, 1, 2, 3}, errTruncatedRLE},
		{[]byte{2, 2, 5}, errTruncatedRLE},
		{[]byte{2, 2, 7}, errPlaneSize},
		{[]byte{2, 2, 255, 255, 255, 255, 255}, errPlaneSize},
	} {
		clear(dst)
		err := decodePlaneRLE(dst, slices.Concat(tc.prefix, []byte{4, 5, 6, 7}))
		if !errors.Is(err, tc.want) || !bytes.Equal(dst[8:], []byte{0, 0, 0, 0}) {
			t.Errorf("prefix %x: %v, trailer %x", tc.prefix, err, dst[8:])
		}
	}
}

// FuzzNSCodec checks opaque grayscale runs with an arbitrary literal tail.
func FuzzNSCodec(f *testing.F) {
	f.Add(uint16(300), byte(77), uint32(0x04030201))
	f.Add(uint16(4), byte(99), uint32(0))
	f.Fuzz(func(t *testing.T, run uint16, value byte, tail uint32) {
		n := int(run%4096) + 4
		header := make([]byte, headerSize)
		header[16] = 1
		body := []byte{value, value}
		if n <= 256 {
			body = append(body, byte(n-2))
		} else {
			body = append(body, 255)
			body = binary.LittleEndian.AppendUint32(body, uint32(n))
		}
		body = binary.LittleEndian.AppendUint32(body, tail)
		binary.LittleEndian.PutUint32(header, uint32(len(body)))
		got, _, err := Decompress(nil, nil, n+4, 1, slices.Concat(header, body), nil)
		if err != nil || len(got) != (n+4)*4 {
			t.Fatalf("run %d: got %d bytes, %v", n, len(got), err)
		}
		for i := range n + 4 {
			want := value
			if i >= n {
				want = byte(tail >> (8 * (i - n)))
			}
			if !bytes.Equal(got[i*4:i*4+4], []byte{want, want, want, 255}) {
				t.Fatalf("pixel %d after run %d: %x", i, n, got[i*4:i*4+4])
			}
		}
	})
}

// buildBenchSrc creates an NSCodec-encoded buffer for benchmarking.
// Uses uncompressed planes (srcLen == dstSize) for worst-case decode.
func buildBenchSrc(width, height int) []byte {
	pixelCount := width * height
	luma := make([]byte, pixelCount)
	co := make([]byte, pixelCount)
	cg := make([]byte, pixelCount)
	alpha := make([]byte, pixelCount)
	for i := range pixelCount {
		luma[i] = byte(i)
		co[i] = byte(i >> 1)
		cg[i] = byte(i >> 2)
		alpha[i] = 255
	}

	hdr := make([]byte, headerSize)
	binary.LittleEndian.PutUint32(hdr[0:], uint32(pixelCount))
	binary.LittleEndian.PutUint32(hdr[4:], uint32(pixelCount))
	binary.LittleEndian.PutUint32(hdr[8:], uint32(pixelCount))
	binary.LittleEndian.PutUint32(hdr[12:], uint32(pixelCount))
	hdr[16] = 1 // colorLossLevel
	hdr[17] = 0 // no subsampling

	return slices.Concat(hdr, luma, co, cg, alpha)
}

// BenchmarkDecompress_64x64 measures small tiles with reusable buffers.
func BenchmarkDecompress_64x64(b *testing.B) {
	src := buildBenchSrc(64, 64)
	var dst, planes []byte
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		var err error
		dst, planes, err = Decompress(dst, planes, 64, 64, src, nil)
		if err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkDecompress_1920x1080 measures a full HD frame.
func BenchmarkDecompress_1920x1080(b *testing.B) {
	src := buildBenchSrc(1920, 1080)
	var dst, planes []byte
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		var err error
		dst, planes, err = Decompress(dst, planes, 1920, 1080, src, nil)
		if err != nil {
			b.Fatal(err)
		}
	}
}
