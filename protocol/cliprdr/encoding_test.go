package cliprdr

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
)

// TestEncodeDecodeUTF16LE round-trips text including surrogate pairs.
func TestEncodeDecodeUTF16LE(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"ASCII", "hello"},
		{"CJK", "\u4f60\u597d"}, // 你好
		{"emoji", "\U0001F600"}, // 😀 (surrogate pair)
		{"mixed", "Hi 你好 \U0001F600"},
		{"empty", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			encoded := encodeUTF16LE(tt.input)
			decoded := decodeUTF16LE(encoded)
			if decoded != tt.input {
				t.Errorf("round-trip failed: got %q, want %q", decoded, tt.input)
			}
		})
	}
}

// TestDecodeUTF16LE_TrailingNulls strips repeated terminators.
func TestDecodeUTF16LE_TrailingNulls(t *testing.T) {
	// "AB" in UTF-16LE + 2 null code units
	data := []byte{0x41, 0x00, 0x42, 0x00, 0x00, 0x00, 0x00, 0x00}
	got := decodeUTF16LE(data)
	if got != "AB" {
		t.Errorf("got %q, want %q", got, "AB")
	}
}

// TestDecodeUTF16LE_OddLength ignores an incomplete final code unit.
func TestDecodeUTF16LE_OddLength(t *testing.T) {
	// 5 bytes — last byte should be dropped
	data := []byte{0x41, 0x00, 0x42, 0x00, 0xFF}
	got := decodeUTF16LE(data)
	if got != "AB" {
		t.Errorf("got %q, want %q", got, "AB")
	}
}

// TestDecodeUTF16LE_TooShort handles fewer than two input bytes.
func TestDecodeUTF16LE_TooShort(t *testing.T) {
	if got := decodeUTF16LE(nil); got != "" {
		t.Errorf("nil: got %q, want empty", got)
	}
	if got := decodeUTF16LE([]byte{0x41}); got != "" {
		t.Errorf("1 byte: got %q, want empty", got)
	}
}

// TestTextToWire checks CRLF expansion and the UTF-16 terminator.
func TestTextToWire(t *testing.T) {
	// "a\nb" should become "a\r\nb" in UTF-16LE with null terminator
	wire := textToWire("a\nb")
	// Expected: 'a'(2) + CR(2) + LF(2) + 'b'(2) + null(2) = 10 bytes
	want := []byte{
		0x61, 0x00, // a
		0x0D, 0x00, // CR
		0x0A, 0x00, // LF
		0x62, 0x00, // b
		0x00, 0x00, // null
	}
	if !bytes.Equal(wire, want) {
		t.Errorf("textToWire(\"a\\nb\"):\n  got  %v\n  want %v", wire, want)
	}
}

// TestTextToWire_ExistingCRLF preserves an existing line ending.
func TestTextToWire_ExistingCRLF(t *testing.T) {
	// Already-normalized CR-LF should not be doubled
	wire := textToWire("a\r\nb")
	want := []byte{
		0x61, 0x00,
		0x0D, 0x00,
		0x0A, 0x00,
		0x62, 0x00,
		0x00, 0x00,
	}
	if !bytes.Equal(wire, want) {
		t.Errorf("textToWire(\"a\\r\\nb\"):\n  got  %v\n  want %v", wire, want)
	}
}

// TestTextFromWire restores LF and removes the null terminator.
func TestTextFromWire(t *testing.T) {
	// "a\r\nb" in UTF-16LE with null terminator
	wire := []byte{
		0x61, 0x00,
		0x0D, 0x00,
		0x0A, 0x00,
		0x62, 0x00,
		0x00, 0x00,
	}
	got := textFromWire(wire)
	if got != "a\nb" {
		t.Errorf("got %q, want %q", got, "a\nb")
	}
	// An application's larger buffer can hold other text after the null.
	if got := textFromWire([]byte{0x61, 0, 0, 0, 0x7a, 0, 0x7a, 0}); got != "a" {
		t.Errorf("text with bytes after its null = %q, want %q", got, "a")
	}
}

// TestLineEndingRoundTrip covers empty and multiline text.
func TestLineEndingRoundTrip(t *testing.T) {
	tests := []string{
		"hello\nworld",
		"line1\nline2\nline3",
		"no newlines",
		"",
		"trailing\n",
	}
	for _, s := range tests {
		wire := textToWire(s)
		got := textFromWire(wire)
		if got != s {
			t.Errorf("round-trip %q: got %q", s, got)
		}
	}
}

// --- DIB ↔ PNG conversion tests ---

// TestDibToPNG_24bit checks BGR order, row padding and vertical order.
func TestDibToPNG_24bit(t *testing.T) {
	// 2x2 bottom-up 24-bit DIB: row stride = (2*3 + 3) &^ 3 = 8
	w, h := 2, 2
	rowBytes := 8
	dib := make([]byte, bihSize+rowBytes*h)
	binary.LittleEndian.PutUint32(dib[0:4], bihSize)
	binary.LittleEndian.PutUint32(dib[4:8], uint32(w))
	binary.LittleEndian.PutUint32(dib[8:12], uint32(h)) // positive = bottom-up
	binary.LittleEndian.PutUint16(dib[12:14], 1)
	binary.LittleEndian.PutUint16(dib[14:16], 24)

	// Bottom row (y=1 in image) first, then top row (y=0 in image).
	// Row 0 in DIB (bottom of image): blue, green
	off := bihSize
	dib[off], dib[off+1], dib[off+2] = 0xFF, 0x00, 0x00   // pixel(0,1) = B=FF, G=00, R=00 → blue
	dib[off+3], dib[off+4], dib[off+5] = 0x00, 0xFF, 0x00 // pixel(1,1) = B=00, G=FF, R=00 → green
	// Row 1 in DIB (top of image): red, white
	off = bihSize + rowBytes
	dib[off], dib[off+1], dib[off+2] = 0x00, 0x00, 0xFF   // pixel(0,0) = B=00, G=00, R=FF → red
	dib[off+3], dib[off+4], dib[off+5] = 0xFF, 0xFF, 0xFF // pixel(1,0) = white

	pngData, err := dibToPNG(dib)
	if err != nil {
		t.Fatalf("dibToPNG: %v", err)
	}

	// Decode the PNG and verify pixels
	img, err := png.Decode(bytes.NewReader(pngData))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	bounds := img.Bounds()
	if bounds.Dx() != w || bounds.Dy() != h {
		t.Fatalf("image = %dx%d, want %dx%d", bounds.Dx(), bounds.Dy(), w, h)
	}

	// Top-left (0,0) should be red
	r, g, b, a := img.At(0, 0).RGBA()
	if r>>8 != 0xFF || g>>8 != 0x00 || b>>8 != 0x00 || a>>8 != 0xFF {
		t.Errorf("pixel(0,0) = (%d,%d,%d,%d), want (255,0,0,255)", r>>8, g>>8, b>>8, a>>8)
	}
	// Bottom-left (0,1) should be blue
	r, g, b, a = img.At(0, 1).RGBA()
	if r>>8 != 0x00 || g>>8 != 0x00 || b>>8 != 0xFF || a>>8 != 0xFF {
		t.Errorf("pixel(0,1) = (%d,%d,%d,%d), want (0,0,255,255)", r>>8, g>>8, b>>8, a>>8)
	}
}

// TestDibToPNG_32bit preserves an explicit alpha channel.
func TestDibToPNG_32bit(t *testing.T) {
	// 1x1 32-bit BGRA bottom-up
	w, h := 1, 1
	rowBytes := 4
	dib := make([]byte, bihSize+rowBytes*h)
	binary.LittleEndian.PutUint32(dib[0:4], bihSize)
	binary.LittleEndian.PutUint32(dib[4:8], uint32(w))
	binary.LittleEndian.PutUint32(dib[8:12], uint32(h))
	binary.LittleEndian.PutUint16(dib[12:14], 1)
	binary.LittleEndian.PutUint16(dib[14:16], 32)

	off := bihSize
	dib[off] = 0x00   // B
	dib[off+1] = 0xFF // G
	dib[off+2] = 0x00 // R
	dib[off+3] = 0x80 // A = 128

	pngData, err := dibToPNG(dib)
	if err != nil {
		t.Fatalf("dibToPNG: %v", err)
	}

	img, err := png.Decode(bytes.NewReader(pngData))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	// NRGBA pixel: R=0, G=255, B=0, A=128.
	// img.At().RGBA() returns premultiplied values scaled to 0..65535,
	// so verify via the underlying NRGBA model directly.
	decoded, ok := img.(*image.NRGBA)
	if !ok {
		t.Fatalf("decoded a %T, want *image.NRGBA", img)
	}
	nrgba := decoded.NRGBAAt(0, 0)
	if nrgba.G != 0xFF || nrgba.A != 0x80 {
		t.Errorf("pixel = NRGBA(%d,%d,%d,%d), want G=255,A=128", nrgba.R, nrgba.G, nrgba.B, nrgba.A)
	}
}

// TestDibToPNG_TopDown accepts a negative bitmap height.
func TestDibToPNG_TopDown(t *testing.T) {
	// Negative height = top-down
	w, h := 1, 1
	rowBytes := 4
	dib := make([]byte, bihSize+rowBytes*h)
	binary.LittleEndian.PutUint32(dib[0:4], bihSize)
	binary.LittleEndian.PutUint32(dib[4:8], uint32(w))
	binary.LittleEndian.PutUint32(dib[8:12], uint32(int32(-h))) // negative = top-down
	binary.LittleEndian.PutUint16(dib[12:14], 1)
	binary.LittleEndian.PutUint16(dib[14:16], 32)

	off := bihSize
	dib[off] = 0xFF   // B
	dib[off+1] = 0x00 // G
	dib[off+2] = 0x00 // R
	dib[off+3] = 0xFF // A

	pngData, err := dibToPNG(dib)
	if err != nil {
		t.Fatalf("dibToPNG: %v", err)
	}

	img, err := png.Decode(bytes.NewReader(pngData))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	r, g, b, _ := img.At(0, 0).RGBA()
	if r>>8 != 0 || g>>8 != 0 || b>>8 != 0xFF {
		t.Errorf("pixel = (%d,%d,%d), want (0,0,255)", r>>8, g>>8, b>>8)
	}
}

// TestDibToPNG_Errors rejects short headers and unsupported formats.
func TestDibToPNG_Errors(t *testing.T) {
	// Too short
	if _, err := dibToPNG([]byte{1, 2, 3}); err == nil {
		t.Error("expected error for short DIB")
	}

	// Zero width
	dib := make([]byte, bihSize)
	binary.LittleEndian.PutUint32(dib[0:4], bihSize)
	binary.LittleEndian.PutUint32(dib[8:12], 1) // height
	binary.LittleEndian.PutUint16(dib[14:16], 24)
	if _, err := dibToPNG(dib); err == nil {
		t.Error("expected error for zero-width DIB")
	}

	// Unsupported compression
	dib2 := make([]byte, bihSize)
	binary.LittleEndian.PutUint32(dib2[0:4], bihSize)
	binary.LittleEndian.PutUint32(dib2[4:8], 1)
	binary.LittleEndian.PutUint32(dib2[8:12], 1)
	binary.LittleEndian.PutUint16(dib2[14:16], 16) // 16-bit not supported
	binary.LittleEndian.PutUint32(dib2[16:20], biRGB)
	if _, err := dibToPNG(dib2); err == nil {
		t.Error("expected error for unsupported bit depth")
	}
}

// TestDibToPNG_SizeOverflow rejects images too large for their data.
func TestDibToPNG_SizeOverflow(t *testing.T) {
	for _, height := range []uint32{0x7fffffff, 0x80000000, 1} {
		for _, bpp := range []uint16{24, 32} {
			dib := make([]byte, bihSize)
			binary.LittleEndian.PutUint32(dib[0:4], bihSize)
			binary.LittleEndian.PutUint32(dib[4:8], 0x7fffffff)
			binary.LittleEndian.PutUint32(dib[8:12], height)
			binary.LittleEndian.PutUint16(dib[14:16], bpp)
			if _, err := dibToPNG(dib); err == nil {
				t.Fatalf("accepted width=INT32_MAX height=%x bpp=%d", height, bpp)
			}
		}
	}
}

// TestPngToDIB_RoundTrip checks bitmap headers and restored pixels.
func TestPngToDIB_RoundTrip(t *testing.T) {
	// Create a 3x2 NRGBA image
	img := image.NewNRGBA(image.Rect(0, 0, 3, 2))
	img.SetNRGBA(0, 0, color.NRGBA{R: 255, G: 0, B: 0, A: 255})
	img.SetNRGBA(1, 0, color.NRGBA{R: 0, G: 255, B: 0, A: 255})
	img.SetNRGBA(2, 0, color.NRGBA{R: 0, G: 0, B: 255, A: 255})
	img.SetNRGBA(0, 1, color.NRGBA{R: 255, G: 255, B: 0, A: 255})
	img.SetNRGBA(1, 1, color.NRGBA{R: 0, G: 255, B: 255, A: 255})
	img.SetNRGBA(2, 1, color.NRGBA{R: 255, G: 0, B: 255, A: 255})

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	pngData := buf.Bytes()

	// PNG → DIB → PNG round-trip
	dib, err := pngToDIB(pngData)
	if err != nil {
		t.Fatalf("pngToDIB: %v", err)
	}

	// Verify DIB header
	if binary.LittleEndian.Uint32(dib[0:4]) != bihSize {
		t.Error("biSize mismatch")
	}
	w := binary.LittleEndian.Uint32(dib[4:8])
	h := binary.LittleEndian.Uint32(dib[8:12])
	if w != 3 || h != 2 {
		t.Errorf("DIB dimensions = %dx%d, want 3x2", w, h)
	}
	bpp := binary.LittleEndian.Uint16(dib[14:16])
	if bpp != 32 {
		t.Errorf("bpp = %d, want 32", bpp)
	}

	// Convert back to PNG
	pngData2, err := dibToPNG(dib)
	if err != nil {
		t.Fatalf("dibToPNG: %v", err)
	}

	img2, err := png.Decode(bytes.NewReader(pngData2))
	if err != nil {
		t.Fatalf("png.Decode round-trip: %v", err)
	}

	// Verify top-left pixel is red
	r, g, b, a := img2.At(0, 0).RGBA()
	if r>>8 != 255 || g>>8 != 0 || b>>8 != 0 || a>>8 != 255 {
		t.Errorf("round-trip pixel(0,0) = (%d,%d,%d,%d), want (255,0,0,255)", r>>8, g>>8, b>>8, a>>8)
	}
}

// TestPngToDIB_Invalid rejects data without a PNG signature.
func TestPngToDIB_Invalid(t *testing.T) {
	if _, err := pngToDIB([]byte{1, 2, 3}); err == nil {
		t.Error("expected error for invalid PNG")
	}
}

// TestClipboardAlpha checks the actual BGRA bytes before decoding again.
func TestClipboardAlpha(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 1, 2))
	img.SetNRGBA(0, 0, color.NRGBA{R: 202, G: 81, B: 36, A: 128})
	img.SetNRGBA(0, 1, color.NRGBA{R: 31, G: 42, B: 53, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	dib, err := pngToDIB(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{53, 42, 31, 255, 36, 81, 202, 128}
	if !bytes.Equal(dib[bihSize:], want) {
		t.Fatalf("bottom-up BGRA got %v, want %v", dib[bihSize:], want)
	}
}

// TestClipboardImageSize uses a valid PNG header without pixel data.
// At the limit the decoder reaches the missing data. Above it the size
// check must stop processing before decoding any pixels.
func TestClipboardImageSize(t *testing.T) {
	header := createTestPNG(t, 1, 1)[:33]
	for _, tt := range []struct {
		w, h uint32
		want string
	}{
		{maxDIBPixels / 2, 2, "PNG decode failed"},
		{maxDIBPixels/2 + 1, 2, "exceeds clipboard size limit"},
	} {
		binary.BigEndian.PutUint32(header[16:20], tt.w)
		binary.BigEndian.PutUint32(header[20:24], tt.h)
		binary.BigEndian.PutUint32(header[29:33], crc32.ChecksumIEEE(header[12:29]))
		cfg, err := png.DecodeConfig(bytes.NewReader(header))
		if err != nil || cfg.Width != int(tt.w) || cfg.Height != int(tt.h) {
			t.Fatalf("invalid header control %dx%d, err %v", cfg.Width, cfg.Height, err)
		}
		if dib, err := pngToDIB(header); dib != nil || err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%dx%d produced %d bytes, err %v, want %q", tt.w, tt.h, len(dib), err, tt.want)
		}
	}
}

// TestClipboardBitmapRows checks top-down rows and both locations of
// the channel masks in bitfield images.
func TestClipboardBitmapRows(t *testing.T) {
	for _, size := range []uint32{40, 108} {
		offset := max(bihSize+12, int(size))
		dib := make([]byte, offset+8)
		binary.LittleEndian.PutUint32(dib, size)
		binary.LittleEndian.PutUint32(dib[4:], 1)
		binary.LittleEndian.PutUint32(dib[8:], 0xfffffffe) // two top-down rows
		binary.LittleEndian.PutUint16(dib[12:], 1)
		binary.LittleEndian.PutUint16(dib[14:], 32)
		binary.LittleEndian.PutUint32(dib[16:], biBitfields)
		binary.LittleEndian.PutUint32(dib[40:], 0xff0000)
		binary.LittleEndian.PutUint32(dib[44:], 0x00ff00)
		binary.LittleEndian.PutUint32(dib[48:], 0x0000ff)
		copy(dib[offset:], []byte{1, 2, 3, 255, 4, 5, 6, 255})

		data, err := dibToPNG(dib)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		top := color.NRGBAModel.Convert(img.At(0, 0))
		bottom := color.NRGBAModel.Convert(img.At(0, 1))
		if top != (color.NRGBA{3, 2, 1, 255}) || bottom != (color.NRGBA{6, 5, 4, 255}) {
			t.Errorf("header %d produced rows %v, %v", size, top, bottom)
		}
		if layout, err := parseDIB(dib[:offset+7]); err == nil || layout.pixels != nil {
			t.Errorf("header %d admitted an incomplete last row", size)
		}
	}
}

// bitmap32 builds a one-row 32-bit DIB from four-byte pixels, with a
// header of size bytes. Bitfield masks follow at offset 40, the red,
// green and blue ones and, when given, an alpha mask at 52.
func bitmap32(size, compression uint32, masks []uint32, pixels ...[4]byte) []byte {
	offset := int(size)
	if compression == biBitfields {
		offset = max(offset, bihSize+4*len(masks))
	}
	dib := make([]byte, offset, offset+4*len(pixels))
	binary.LittleEndian.PutUint32(dib, size)
	binary.LittleEndian.PutUint32(dib[4:], uint32(len(pixels)))
	binary.LittleEndian.PutUint32(dib[8:], 1)
	binary.LittleEndian.PutUint16(dib[12:], 1)
	binary.LittleEndian.PutUint16(dib[14:], 32)
	binary.LittleEndian.PutUint32(dib[16:], compression)
	for i, m := range masks {
		binary.LittleEndian.PutUint32(dib[40+4*i:], m)
	}
	for _, p := range pixels {
		dib = append(dib, p[:]...)
	}
	return dib
}

// TestBitmapAlphaAndMasks converts 32-bit bitmaps whose fourth byte is
// unused, used or declared alpha, with the channels at the bytes their
// masks select, and refuses masks that do not select whole bytes.
func TestBitmapAlphaAndMasks(t *testing.T) {
	standard := []uint32{0xff0000, 0xff00, 0xff}
	for _, tc := range []struct {
		name string
		dib  []byte
		want []color.NRGBA
	}{
		{"BI_RGB with unused fourth bytes", bitmap32(40, biRGB, nil, [4]byte{10, 20, 30, 0}, [4]byte{40, 50, 60, 0}),
			[]color.NRGBA{{30, 20, 10, 255}, {60, 50, 40, 255}}},
		{"BI_RGB with alpha", bitmap32(40, biRGB, nil, [4]byte{10, 20, 30, 0}, [4]byte{40, 50, 60, 128}),
			[]color.NRGBA{{30, 20, 10, 0}, {60, 50, 40, 128}}},
		{"bitfields with unused fourth bytes", bitmap32(40, biBitfields, standard, [4]byte{10, 20, 30, 0}),
			[]color.NRGBA{{30, 20, 10, 255}}},
		{"V5 header with an alpha mask", bitmap32(124, biBitfields, append(standard, 0xff000000), [4]byte{10, 20, 30, 0}),
			[]color.NRGBA{{30, 20, 10, 0}}},
		{"V5 header with an alpha mask on a color", bitmap32(124, biBitfields, append(standard, 0xff), [4]byte{10, 20, 30, 0}),
			[]color.NRGBA{{30, 20, 10, 255}}},
		{"red in the first byte", bitmap32(40, biBitfields, []uint32{0xff, 0xff00, 0xff0000}, [4]byte{1, 2, 3, 0}),
			[]color.NRGBA{{1, 2, 3, 255}}},
		{"alpha in the first byte", bitmap32(40, biBitfields, []uint32{0xff000000, 0xff0000, 0xff00}, [4]byte{0x80, 0x10, 0x20, 0x30}),
			[]color.NRGBA{{0x30, 0x20, 0x10, 0x80}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := dibToPNG(tc.dib)
			if err != nil {
				t.Fatal(err)
			}
			img, err := png.Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			for x, want := range tc.want {
				if got := color.NRGBAModel.Convert(img.At(x, 0)); got != want {
					t.Errorf("pixel %d = %v, want %v", x, got, want)
				}
			}
		})
	}
	for _, masks := range [][]uint32{
		{0xf800, 0x07e0, 0x001f}, {0xff0000, 0xff00, 0x1f},
		{0xff0000, 0xff0000, 0xff}, {0xff0000, 0xff00, 0xff0000}, {0xff0000, 0xff00, 0xff00},
	} {
		if _, err := dibToPNG(bitmap32(40, biBitfields, masks, [4]byte{1, 2, 3, 4})); err == nil {
			t.Errorf("masks %#x were accepted", masks)
		}
	}
}
