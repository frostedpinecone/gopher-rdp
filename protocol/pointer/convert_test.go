package pointer

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"log/slog"
	"math/rand/v2"
	"runtime"
	"slices"
	"testing"
)

// goldenBpps are the XOR mask depths the golden test converts, the
// supported ones and some the converter treats as unknown.
var goldenBpps = []int{1, 4, 8, 15, 16, 24, 32}

// goldenMask returns n mask bytes, half of them zero so that black and
// transparent pixels occur often.
func goldenMask(rng *rand.Rand, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		if rng.IntN(2) == 1 {
			b[i] = byte(rng.Uint32())
		}
	}
	return b
}

// goldenDigest converts many random cursors of one depth, odd and even
// sizes with masks from empty to longer than needed, once into a fresh
// buffer and once into a reused one, and returns a hash of the results.
func goldenDigest(bpp int) string {
	rng := rand.New(rand.NewPCG(uint64(bpp), 7))
	sum := sha256.New()
	var buf []byte
	for w := 1; w <= 19; w += 3 {
		for h := 1; h <= 5; h += 2 {
			for range 4 {
				limit := (w*4+2)*h + 4
				xorMask := goldenMask(rng, rng.IntN(limit))
				andMask := goldenMask(rng, rng.IntN(limit))
				fresh, _ := convertMasksToRGBA(nil, w, h, bpp, xorMask, andMask)
				var reused []byte
				reused, buf = convertMasksToRGBA(buf, w, h, bpp, xorMask, andMask)
				sum.Write([]byte{byte(w), byte(h)})
				sum.Write(fresh)
				sum.Write(reused)
			}
		}
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// TestConvertMasksGolden pins convertMasksToRGBA's output for every
// depth to what the code produced on 2026-12-19 before it was split
// into steps. On 2026-12-20 alpha-0 pixels of 32-bit pointers with an
// alpha channel became transparent, and pointers without an AND mask
// read it as clear; applying the old rules to those gave the old
// digests back.
func TestConvertMasksGolden(t *testing.T) {
	want := map[int]string{
		1:  "6a75b5b86c9c38873e23ea4709d80177d812045685b453ad2427bd52e1ba08e1",
		4:  "34a8ee220915fa92335c3712ead72a320191fdd50557fcff3594b36507f649cd",
		8:  "34a8ee220915fa92335c3712ead72a320191fdd50557fcff3594b36507f649cd",
		15: "34a8ee220915fa92335c3712ead72a320191fdd50557fcff3594b36507f649cd",
		16: "994d5652603c719a13b6d1e8d0abdf0b6a6e85de45bca0cda688b785fa267c66",
		24: "9ffadf724fe9994a62a7b6b29e6b0b5804a6fb260a3816fbcc066adb804ba858",
		32: "2d8f331e154ccf70516e4c1038e5c71408ea6e0f699de2215679c0595a000ffd",
	}
	for _, bpp := range goldenBpps {
		if got := goldenDigest(bpp); got != want[bpp] {
			t.Errorf("%d bpp: digest %s, want %s", bpp, got, want[bpp])
		}
	}
}

// encodeColor builds a TS_COLORPOINTERATTRIBUTE of the given size.
func encodeColor(w, h uint16, xorMask, andMask []byte) []byte {
	b := binary.LittleEndian.AppendUint16(nil, 3) // cacheIndex
	b = binary.LittleEndian.AppendUint16(b, 0)    // hotSpot x
	b = binary.LittleEndian.AppendUint16(b, 0)    // hotSpot y
	b = binary.LittleEndian.AppendUint16(b, w)
	b = binary.LittleEndian.AppendUint16(b, h)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(andMask)))
	b = binary.LittleEndian.AppendUint16(b, uint16(len(xorMask)))
	return slices.Concat(b, xorMask, andMask)
}

// encodeLarge builds a TS_FP_LARGEPOINTERATTRIBUTE body of the given
// size whose 32-bit mask lengths may claim more than follows.
func encodeLarge(w, h uint16, andLen, xorLen uint32, masks []byte) []byte {
	b := binary.LittleEndian.AppendUint16(nil, 32) // xorBpp
	b = binary.LittleEndian.AppendUint16(b, 0)     // cacheIndex
	b = binary.LittleEndian.AppendUint32(b, 0)     // hotSpot
	b = binary.LittleEndian.AppendUint16(b, w)
	b = binary.LittleEndian.AppendUint16(b, h)
	b = binary.LittleEndian.AppendUint32(b, andLen)
	b = binary.LittleEndian.AppendUint32(b, xorLen)
	return append(b, masks...)
}

// TestDecodeSizeLimits checks the MS-RDPBCGR limits: color and new
// pointers up to 96x96, large pointers up to 384x384. A larger pointer,
// or mask lengths past the data, must be refused before pixel memory is
// reserved.
func TestDecodeSizeLimits(t *testing.T) {
	newPointer := func(w, h uint16) []byte {
		return slices.Concat([]byte{32, 0}, encodeColor(w, h, nil, nil))
	}
	tests := []struct {
		name   string
		decode func(buf, data []byte) (Update, []byte, error)
		data   []byte
		ok     bool
	}{
		{"color 96x96", decodeColor, encodeColor(96, 96, nil, nil), true},
		{"color 97x1", decodeColor, encodeColor(97, 1, nil, nil), false},
		{"color 1x97", decodeColor, encodeColor(1, 97, nil, nil), false},
		{"color 2000x2000", decodeColor, encodeColor(2000, 2000, nil, nil), false},
		{"new 96x96", decodeNew, newPointer(96, 96), true},
		{"new 97x96", decodeNew, newPointer(97, 96), false},
		{"large 384x384", decodeLarge, encodeLarge(384, 384, 0, 0, nil), true},
		{"large 385x1", decodeLarge, encodeLarge(385, 1, 0, 0, nil), false},
		{"large 1x385", decodeLarge, encodeLarge(1, 385, 0, 0, nil), false},
		{"large AND mask of 2^31 bytes", decodeLarge, encodeLarge(1, 1, 0x80000000, 0, make([]byte, 8)), false},
		{"large XOR mask of 2^32-1 bytes", decodeLarge, encodeLarge(1, 1, 0, 0xFFFFFFFF, make([]byte, 8)), false},
		{"large masks of 2^31 bytes each", decodeLarge, encodeLarge(1, 1, 0x80000000, 0x80000000, make([]byte, 8)), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			pu, _, err := tt.decode(nil, tt.data)
			runtime.ReadMemStats(&after)
			switch {
			case tt.ok && (err != nil || len(pu.Data) != int(pu.Width)*int(pu.Height)*4):
				t.Errorf("got %dx%d with %d bytes and %v", pu.Width, pu.Height, len(pu.Data), err)
			case !tt.ok && err == nil:
				t.Errorf("accepted %dx%d", pu.Width, pu.Height)
			case !tt.ok && after.TotalAlloc-before.TotalAlloc > 64<<10:
				t.Errorf("refusing it allocated %d bytes", after.TotalAlloc-before.TotalAlloc)
			}
		})
	}
}

// decodeColor, decodeNew and decodeLarge give the decoders one
// signature for table tests.
var (
	decodeColor = func(buf, data []byte) (Update, []byte, error) {
		return DecodeColorPointer(slog.Default(), buf, data)
	}
	decodeNew = func(buf, data []byte) (Update, []byte, error) {
		return DecodeNewPointer(slog.Default(), buf, data)
	}
	decodeLarge = func(buf, data []byte) (Update, []byte, error) {
		return DecodeLargePointer(slog.Default(), buf, data)
	}
)

// TestHotSpotClamp checks that a hot spot outside the pointer moves to
// its last column or row, and that one inside, or on a pointer without
// pixels, stays.
func TestHotSpotClamp(t *testing.T) {
	tests := []struct {
		name         string
		w, h, hx, hy uint16
		wantX, wantY uint16
	}{
		{"inside", 3, 2, 2, 1, 2, 1},
		{"past the right", 3, 2, 3, 0, 2, 0},
		{"past the bottom", 3, 2, 0, 9, 0, 1},
		{"empty pointer", 0, 0, 5, 7, 5, 7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := encodeColor(tt.w, tt.h, nil, nil)
			binary.LittleEndian.PutUint16(data[2:], tt.hx)
			binary.LittleEndian.PutUint16(data[4:], tt.hy)
			pu, _, err := decodeColor(nil, data)
			if err != nil || pu.HotSpotX != tt.wantX || pu.HotSpotY != tt.wantY {
				t.Errorf("hot spot (%d, %d), %v; want (%d, %d)", pu.HotSpotX, pu.HotSpotY, err, tt.wantX, tt.wantY)
			}
		})
	}
}

// TestPointerAlphaChannel decodes two 3×1 32-bit new pointers. One has an
// alpha channel: its alpha-0 pixel is transparent and the others keep
// their alpha. The other has none, all its alpha bytes being 0: a pixel
// with the AND bit clear is opaque, and one with it set transparent.
func TestPointerAlphaChannel(t *testing.T) {
	for _, tc := range []struct {
		name string
		xor  []byte // BGRA
		and  byte   // the AND row's first byte, pixel 0 in its top bit
		want []byte // RGBA
	}{
		{
			"alpha channel", []byte{0x10, 0x20, 0x30, 0, 0, 0, 0xFF, 0xFF, 0, 0, 0, 0x80}, 0x00,
			[]byte{0x30, 0x20, 0x10, 0, 0xFF, 0, 0, 0xFF, 0, 0, 0, 0x80},
		},
		{
			"no alpha channel", []byte{0x10, 0x20, 0x30, 0, 0, 0, 0xFF, 0, 0, 0, 0, 0}, 0x20,
			[]byte{0x30, 0x20, 0x10, 0xFF, 0xFF, 0, 0, 0xFF, 0, 0, 0, 0},
		},
	} {
		data := slices.Concat([]byte{32, 0}, encodeColor(3, 1, tc.xor, []byte{tc.and, 0}))
		pu, _, err := DecodeNewPointer(slog.Default(), nil, data)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !slices.Equal(pu.Data, tc.want) {
			t.Errorf("%s: pixels %x, want %x", tc.name, pu.Data, tc.want)
		}
	}
}

// TestPointerWithoutAndMask decodes pointers without an AND mask, as
// KRDP sends them, whose AND bits read as clear: a 32-bit pointer keeps
// each pixel's alpha and a 24-bit one is opaque. A short AND mask still
// leaves the rows past its end transparent: here the 2×2 pointer's top
// row, which comes last in the bottom-up masks.
func TestPointerWithoutAndMask(t *testing.T) {
	white := []byte{0xFF, 0xFF, 0xFF, 0xFF}
	for _, tc := range []struct {
		name      string
		bpp, w, h uint16
		xor, and  []byte
		want      []byte // RGBA
	}{
		{
			"32-bit", 32, 4, 1,
			[]byte{0, 0, 0, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0, 0, 0, 0, 0, 0, 0, 0x80}, nil,
			[]byte{0, 0, 0, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0, 0, 0, 0, 0, 0, 0, 0x80},
		},
		{
			"24-bit", 24, 2, 1,
			[]byte{0, 0, 0, 0xFF, 0xFF, 0xFF}, nil,
			[]byte{0, 0, 0, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF},
		},
		{
			"short mask", 32, 2, 2,
			slices.Concat(white, white, white, white), []byte{0, 0},
			[]byte{0xFF, 0xFF, 0xFF, 0, 0xFF, 0xFF, 0xFF, 0, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF},
		},
	} {
		data := slices.Concat(binary.LittleEndian.AppendUint16(nil, tc.bpp), encodeColor(tc.w, tc.h, tc.xor, tc.and))
		pu, _, err := DecodeNewPointer(slog.Default(), nil, data)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !slices.Equal(pu.Data, tc.want) {
			t.Errorf("%s: pixels %x, want %x", tc.name, pu.Data, tc.want)
		}
	}
}
