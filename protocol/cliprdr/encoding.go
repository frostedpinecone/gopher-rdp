package cliprdr

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"strings"
	"unicode/utf16"
)

// encodeUTF16LE encodes a string without a terminating null.
func encodeUTF16LE(s string) []byte {
	if s == "" {
		return nil
	}
	u16 := utf16.Encode([]rune(s))
	buf := make([]byte, len(u16)*2)
	for i, c := range u16 {
		binary.LittleEndian.PutUint16(buf[i*2:], c)
	}
	return buf
}

// decodeUTF16LE decodes complete code units and strips trailing nulls.
func decodeUTF16LE(data []byte) string {
	if len(data) < 2 {
		return ""
	}
	// Ensure even length
	n := len(data) &^ 1
	u16 := make([]uint16, n/2)
	for i := range u16 {
		u16[i] = binary.LittleEndian.Uint16(data[i*2:])
	}
	// Strip trailing null characters
	for len(u16) > 0 && u16[len(u16)-1] == 0 {
		u16 = u16[:len(u16)-1]
	}
	return string(utf16.Decode(u16))
}

// textToWire converts a Go string to RDP clipboard wire format:
// LF → CR-LF normalization, UTF-16LE encoding, null terminator appended.
func textToWire(text string) []byte {
	// Normalize: first collapse any existing CR-LF to LF, then LF to CR-LF
	s := strings.ReplaceAll(text, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\n", "\r\n")
	u16 := utf16.Encode([]rune(s))
	// +1 for null terminator
	buf := make([]byte, (len(u16)+1)*2)
	for i, c := range u16 {
		binary.LittleEndian.PutUint16(buf[i*2:], c)
	}
	// Last 2 bytes already zero (null terminator)
	return buf
}

// textFromWire converts RDP clipboard wire format to a Go string:
// UTF-16LE decode, end at the first null, CR-LF → LF normalization. An
// application can leave other bytes after the null in a larger buffer.
func textFromWire(data []byte) string {
	s := decodeUTF16LE(data)
	if end := strings.IndexByte(s, 0); end >= 0 {
		s = s[:end]
	}
	return strings.ReplaceAll(s, "\r\n", "\n")
}

// bihSize is the size of BITMAPINFOHEADER, excluding any color masks.
const bihSize = 40

// biRGB identifies uncompressed BGR or BGRA pixels.
const biRGB = 0

// biBitfields specifies explicit red, green and blue masks.
const biBitfields = 3

// maxDIBPixels keeps an outgoing 32-bit image and its headers within
// the client's 64 MiB virtual channel reassembly budget.
const maxDIBPixels = (64<<20 - pduHeaderSize - bihSize) / 4

// dibLayout describes the validated, padded scanlines in a CF_DIB payload.
type dibLayout struct {
	width, height    int
	stride, bpp      int
	topDown          bool
	pixels           []byte
	red, green, blue int  // byte offsets of the color channels in a pixel
	alpha            int  // byte offset of a 32-bit pixel's fourth byte, -1 at 24 bits
	alphaMask        bool // the header declares that byte as alpha
}

// maskByte returns which byte of a pixel an 8-bit channel mask selects.
func maskByte(mask uint32) (int, bool) {
	for i := range 4 {
		if mask == 0xff<<(8*i) {
			return i, true
		}
	}
	return 0, false
}

// setChannels records where each pixel keeps its channels: blue, green
// and red, then a fourth byte at 32 bits, unless bitfield masks say
// otherwise. The red, green and blue masks follow a 40-byte header and sit
// at the same offsets inside longer ones, which from 56 bytes on add an
// alpha mask.
func (d *dibLayout) setChannels(dib []byte, headerSize, compression uint32) error {
	d.red, d.green, d.blue, d.alpha = 2, 1, 0, -1
	if d.bpp == 4 {
		d.alpha = 3
	}
	if compression != biBitfields {
		return nil
	}
	var ok [3]bool
	d.red, ok[0] = maskByte(binary.LittleEndian.Uint32(dib[40:]))
	d.green, ok[1] = maskByte(binary.LittleEndian.Uint32(dib[44:]))
	d.blue, ok[2] = maskByte(binary.LittleEndian.Uint32(dib[48:]))
	if ok != [3]bool{true, true, true} || d.red == d.green || d.red == d.blue || d.green == d.blue {
		return fmt.Errorf("cliprdr: unsupported DIB channel masks")
	}
	d.alpha = 6 - d.red - d.green - d.blue // the byte the three channels leave
	if headerSize >= 56 {
		a, ok := maskByte(binary.LittleEndian.Uint32(dib[52:]))
		d.alphaMask = ok && a == d.alpha
	}
	return nil
}

// parseDIB checks dimensions and row storage before allocating an image.
func parseDIB(dib []byte) (dibLayout, error) {
	if len(dib) < bihSize {
		return dibLayout{}, fmt.Errorf("cliprdr: DIB too short (%d bytes)", len(dib))
	}
	var header struct {
		Size          uint32
		Width, Height int32
		Planes, Bits  uint16
		Compression   uint32
	}
	if _, err := binary.Decode(dib, binary.LittleEndian, &header); err != nil {
		return dibLayout{}, fmt.Errorf("cliprdr: DIB header: %w", err)
	}
	if header.Size < bihSize || uint64(header.Size) > uint64(len(dib)) {
		return dibLayout{}, fmt.Errorf("cliprdr: invalid DIB header size %d", header.Size)
	}
	if header.Width <= 0 || header.Height == 0 || header.Height == math.MinInt32 {
		return dibLayout{}, fmt.Errorf("cliprdr: invalid DIB dimensions %dx%d", header.Width, header.Height)
	}
	offset := int(header.Size)
	switch {
	case header.Compression == biRGB && (header.Bits == 24 || header.Bits == 32):
	case header.Compression == biBitfields && header.Bits == 32:
		// The three channel masks follow the 40-byte header. Extended
		// headers already include the masks in their declared size.
		offset = max(offset, bihSize+12)
	default:
		return dibLayout{}, fmt.Errorf("cliprdr: unsupported DIB compression %d at %d bits", header.Compression, header.Bits)
	}

	width, height := int(header.Width), int(header.Height)
	if height < 0 {
		height = -height
	}
	if width > math.MaxInt/4/height {
		return dibLayout{}, fmt.Errorf("cliprdr: DIB dimensions too large")
	}
	bpp := int(header.Bits / 8)
	stride := (width*bpp + 3) &^ 3
	if offset > len(dib) || stride > (len(dib)-offset)/height {
		return dibLayout{}, fmt.Errorf("cliprdr: DIB data truncated for %dx%d image", width, height)
	}
	d := dibLayout{
		width: width, height: height, bpp: bpp, stride: stride,
		topDown: header.Height < 0, pixels: dib[offset:],
	}
	if err := d.setChannels(dib, header.Size, header.Compression); err != nil {
		return dibLayout{}, err
	}
	return d, nil
}

// hasAlpha reports whether a 32-bit bitmap's fourth byte is alpha: when
// its header says so, or when some pixel's is not zero. Without an alpha
// mask the byte is documented as unused, and Windows leaves it zero; read
// as alpha, it would make the whole image transparent.
func (d *dibLayout) hasAlpha() bool {
	if d.alpha < 0 {
		return false
	}
	if d.alphaMask {
		return true
	}
	for y := range d.height {
		row := d.pixels[y*d.stride:]
		for x := range d.width {
			if row[x*d.bpp+d.alpha] != 0 {
				return true
			}
		}
	}
	return false
}

// dibToPNG converts padded BGR or BGRA rows to a top-down PNG.
func dibToPNG(dib []byte) ([]byte, error) {
	d, err := parseDIB(dib)
	if err != nil {
		return nil, err
	}
	img := image.NewNRGBA(image.Rect(0, 0, d.width, d.height))
	alpha := d.hasAlpha()
	for y := range d.height {
		srcY := y
		if !d.topDown {
			srcY = d.height - 1 - y
		}
		src := d.pixels[srcY*d.stride:]
		dst := img.Pix[y*img.Stride:]
		for x := range d.width {
			off := x * d.bpp
			a := byte(255)
			if alpha {
				a = src[off+d.alpha]
			}
			dst[4*x], dst[4*x+1], dst[4*x+2], dst[4*x+3] = src[off+d.red], src[off+d.green], src[off+d.blue], a
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, fmt.Errorf("cliprdr: PNG encode failed: %w", err)
	}
	return buf.Bytes(), nil
}

// pngToDIB checks the expanded size before decoding and writes bottom-up
// BGRA rows. The color channels must retain their unassociated values.
func pngToDIB(pngData []byte) ([]byte, error) {
	cfg, err := png.DecodeConfig(bytes.NewReader(pngData))
	if err != nil {
		return nil, fmt.Errorf("cliprdr: PNG header: %w", err)
	}
	w, h := cfg.Width, cfg.Height
	if w <= 0 || w > maxDIBPixels || h <= 0 || h > maxDIBPixels || w > maxDIBPixels/h {
		return nil, fmt.Errorf("cliprdr: image %dx%d exceeds clipboard size limit", w, h)
	}
	img, err := png.Decode(bytes.NewReader(pngData))
	if err != nil {
		return nil, fmt.Errorf("cliprdr: PNG decode failed: %w", err)
	}

	pixelSize := uint32(w) * uint32(h) * 4
	dib := make([]byte, bihSize+pixelSize)
	binary.LittleEndian.PutUint32(dib[0:4], bihSize)
	binary.LittleEndian.PutUint32(dib[4:8], uint32(w))
	binary.LittleEndian.PutUint32(dib[8:12], uint32(h))
	binary.LittleEndian.PutUint16(dib[12:14], 1)
	binary.LittleEndian.PutUint16(dib[14:16], 32)
	binary.LittleEndian.PutUint32(dib[16:20], biRGB)
	binary.LittleEndian.PutUint32(dib[20:24], pixelSize)

	for y := range h {
		dst := dib[bihSize+(h-1-y)*w*4:]
		for x := range w {
			// NRGBAModel always converts to color.NRGBA.
			c, _ := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
			dst[4*x], dst[4*x+1], dst[4*x+2], dst[4*x+3] = c.B, c.G, c.R, c.A
		}
	}
	return dib, nil
}
