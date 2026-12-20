// Package pointer decodes RDP pointer (cursor) update PDUs and converts
// AND/XOR mask data into top-down RGBA pixel buffers.
//
// It reads the pointer data of fast-path updates, whose codes package
// fastpath defines, and of slow-path pointer PDUs, whose message types
// are below (MS-RDPBCGR 2.2.9.1.1.4).
package pointer

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
)

// Slow-path pointer message types (TS_POINTER_PDU messageType field,
// MS-RDPBCGR 2.2.9.1.1.4). The fast-path update codes are in package
// fastpath.
const (
	// MsgPtrSystem is TS_PTRMSGTYPE_SYSTEM, a system pointer update.
	MsgPtrSystem uint16 = 0x0001
	// MsgPtrPosition is TS_PTRMSGTYPE_POSITION, a pointer position
	// update.
	MsgPtrPosition uint16 = 0x0003
	// MsgPtrColor is TS_PTRMSGTYPE_COLOR, a 24-bit color pointer update.
	MsgPtrColor uint16 = 0x0006
	// MsgPtrCached is TS_PTRMSGTYPE_CACHED, a cached pointer update.
	MsgPtrCached uint16 = 0x0007
	// MsgPtrNew is TS_PTRMSGTYPE_POINTER, a new pointer update.
	MsgPtrNew uint16 = 0x0008
	// MsgPtrLarge is a large pointer update. MS-RDPBCGR's table of
	// slow-path types leaves it out; FreeRDP reads it with this value.
	MsgPtrLarge uint16 = 0x0009
)

// System pointer types.
const (
	SystemPtrNull    uint32 = 0x00000000
	SystemPtrDefault uint32 = 0x00007F00
)

// Pointer size limits (MS-RDPBCGR 2.2.9.1.1.4.4 and 2.2.9.1.2.1.11).
const (
	// maxPointerSize is the largest width and height of a color or new
	// pointer: 96 pixels with LARGE_POINTER_FLAG_96x96, which the client
	// advertises when the server supports large pointers, else 32.
	maxPointerSize = 96
	// maxLargePointerSize is the largest width and height of a large
	// pointer.
	maxLargePointerSize = 384
)

var (
	// errShort reports pointer data that ends before its fields do.
	errShort = errors.New("pointer data too short")
	// errTooLarge reports a pointer wider or taller than MS-RDPBCGR
	// allows.
	errTooLarge = errors.New("pointer larger than MS-RDPBCGR allows")
)

// Update holds the decoded cursor shape after AND/XOR → RGBA conversion.
type Update struct {
	CacheIndex uint16
	HotSpotX   uint16
	HotSpotY   uint16
	Width      uint16
	Height     uint16
	Data       []byte // top-down RGBA, Width*Height*4 bytes
}

// DecodeSystem decodes a TS_SYSTEMPOINTERATTRIBUTE, the 4-byte system
// pointer type.
func DecodeSystem(data []byte) (uint32, error) {
	if len(data) < 4 {
		return 0, errShort
	}
	return binary.LittleEndian.Uint32(data[:4]), nil
}

// DecodeCached decodes a TS_CACHEDPOINTERATTRIBUTE (2-byte cache index).
func DecodeCached(data []byte) (uint16, error) {
	if len(data) < 2 {
		return 0, errShort
	}
	return binary.LittleEndian.Uint16(data[:2]), nil
}

// DecodeColorPointer decodes a TS_COLORPOINTERATTRIBUTE (24bpp fixed).
// buf is a reusable RGBA buffer; the returned []byte is the (possibly
// grown) buf.
func DecodeColorPointer(log *slog.Logger, buf, data []byte) (Update, []byte, error) {
	return decodeColorFields(log, buf, data, 24, false)
}

// DecodeNewPointer decodes a TS_POINTERATTRIBUTE: an xorBpp(u16) prefix
// and the color pointer fields.
func DecodeNewPointer(log *slog.Logger, buf, data []byte) (Update, []byte, error) {
	if len(data) < 2 {
		return Update{}, buf, errShort
	}
	xorBpp := int(binary.LittleEndian.Uint16(data[:2]))
	return decodeColorFields(log, buf, data[2:], xorBpp, false)
}

// DecodeLargePointer decodes a TS_LARGE_POINTER_ATTRIBUTE: an
// xorBpp(u16) prefix and the color pointer fields with u32 lengths.
func DecodeLargePointer(log *slog.Logger, buf, data []byte) (Update, []byte, error) {
	if len(data) < 2 {
		return Update{}, buf, errShort
	}
	xorBpp := int(binary.LittleEndian.Uint16(data[:2]))
	return decodeColorFields(log, buf, data[2:], xorBpp, true)
}

// decodeColorFields parses the common color pointer wire format:
//
//	cacheIndex(u16) hotX(u16) hotY(u16) w(u16) h(u16) andLen(u16/u32) xorLen(u16/u32) xorMask[] andMask[]
//
// It refuses a pointer larger than its format allows before reserving
// memory for its pixels.
func decodeColorFields(log *slog.Logger, buf, data []byte, xorBpp int, large bool) (Update, []byte, error) {
	limit, lengths := maxPointerSize, 4 // 2 × u16
	if large {
		limit, lengths = maxLargePointerSize, 8 // 2 × u32
	}
	if len(data) < 10+lengths {
		return Update{}, buf, errShort
	}

	pu := Update{
		CacheIndex: binary.LittleEndian.Uint16(data[0:2]),
		HotSpotX:   binary.LittleEndian.Uint16(data[2:4]),
		HotSpotY:   binary.LittleEndian.Uint16(data[4:6]),
		Width:      binary.LittleEndian.Uint16(data[6:8]),
		Height:     binary.LittleEndian.Uint16(data[8:10]),
	}
	if int(pu.Width) > limit || int(pu.Height) > limit {
		return Update{}, buf, fmt.Errorf("%w: %dx%d, at most %dx%d", errTooLarge, pu.Width, pu.Height, limit, limit)
	}
	// Clamp hotspot within cursor bounding box
	if pu.Width > 0 && pu.HotSpotX >= pu.Width {
		pu.HotSpotX = pu.Width - 1
	}
	if pu.Height > 0 && pu.HotSpotY >= pu.Height {
		pu.HotSpotY = pu.Height - 1
	}

	andLen, xorLen := maskLengths(data[10:], large)
	masks := data[10+lengths:]
	// 64-bit lengths: a 32-bit int holds no length from 2^31 up.
	if xorLen+andLen > uint64(len(masks)) {
		return Update{}, buf, errShort
	}
	xorMask := masks[:xorLen]
	andMask := masks[xorLen : xorLen+andLen]

	rgba, buf := convertMasksToRGBA(buf, int(pu.Width), int(pu.Height), xorBpp, xorMask, andMask)
	pu.Data = rgba
	log.LogAttrs(context.Background(), slog.LevelDebug, "pointer decoded", slog.Int("width", int(pu.Width)), slog.Int("height", int(pu.Height)), slog.Int("hotX", int(pu.HotSpotX)), slog.Int("hotY", int(pu.HotSpotY)), slog.Int("cacheIdx", int(pu.CacheIndex)))
	return pu, buf, nil
}

// maskLengths reads lengthAndMask and lengthXorMask: 16 bits each, or
// 32 for a large pointer.
func maskLengths(data []byte, large bool) (andLen, xorLen uint64) {
	if large {
		return uint64(binary.LittleEndian.Uint32(data[0:4])), uint64(binary.LittleEndian.Uint32(data[4:8]))
	}
	return uint64(binary.LittleEndian.Uint16(data[0:2])), uint64(binary.LittleEndian.Uint16(data[2:4]))
}

// convertMasksToRGBA converts AND/XOR cursor masks to top-down RGBA.
//
// AND mask: 1bpp, MSB-first, rows 2-byte aligned.
// XOR mask: variable bpp, rows 2-byte aligned.
// bpp>=8: bottom-up (flip Y). bpp==1: top-down (no flip).
//
// AND=0 → opaque (alpha 0xFF).
// AND=1 + XOR=black → transparent (alpha 0x00).
// AND=1 + XOR=non-black → XOR-invert pixel. CSS cursors can't XOR with the
// screen, so we render these as opaque black and then paint a 1-pixel white
// halo into surrounding transparent pixels. This keeps cursors like the
// Windows I-beam visible on both light and dark backgrounds.
// 32bpp: a pointer with any non-zero alpha byte has an alpha channel, and
// its pixels take their alpha as given, so alpha 0 is transparent; in one
// whose alpha bytes are all 0, a pixel with AND=0 is opaque.
// Pixels past the end of a mask are transparent, but a pointer without
// an AND mask, as KRDP sends, has all its AND bits clear, as FreeRDP
// reads it.
func convertMasksToRGBA(buf []byte, w, h, bpp int, xorMask, andMask []byte) (rgba []byte, outBuf []byte) {
	needed := w * h * 4
	if cap(buf) < needed {
		buf = make([]byte, needed)
	}
	rgba = buf[:needed]

	// Track XOR-invert pixel positions so the halo pass can distinguish them
	// from legitimate opaque-black cursor pixels (e.g. the arrow outline).
	invertMask := make([]bool, w*h)
	hasInvert := false
	layout := newMaskLayout(w, h, bpp)
	alpha := bpp == 32 && hasAlpha(xorMask, w, h)
	missing := byte(1) // the AND bit past the end of the mask
	if len(andMask) == 0 {
		missing = 0
	}
	for y := range h {
		andRow, xorRow := layout.rows(y, andMask, xorMask)
		for x := range w {
			px, invert := convertPixel(bpp, xorRow, x, maskBit(andRow, x, missing), alpha)
			copy(rgba[(y*w+x)*4:], px[:])
			invertMask[y*w+x] = invert
			hasInvert = hasInvert || invert
		}
	}
	if hasInvert {
		addHalo(rgba, invertMask, w, h)
	}
	return rgba, buf
}

// hasAlpha reports whether a w×h 32-bit XOR mask has an alpha channel:
// whether any of its alpha bytes is not 0. Its rows need no padding.
func hasAlpha(xorMask []byte, w, h int) bool {
	n := min(len(xorMask), w*h*4)
	for i := 3; i < n; i += 4 {
		if xorMask[i] != 0 {
			return true
		}
	}
	return false
}

// maskLayout says where each screen row's mask data starts: the AND and
// XOR row lengths, padded to 2 bytes, and whether rows run bottom-up.
type maskLayout struct {
	h                    int
	andStride, xorStride int
	bottomUp             bool
}

// newMaskLayout returns the layout of a w×h pointer with bpp-bit XOR
// data. Masks of 8 bpp and more are bottom-up like a DIB; 1bpp ones
// are top-down.
func newMaskLayout(w, h, bpp int) maskLayout {
	l := maskLayout{h: h, andStride: monoStride(w), xorStride: monoStride(w), bottomUp: bpp >= 8}
	if bpp >= 8 {
		l.xorStride = (w*(bpp/8) + 1) &^ 1
	}
	return l
}

// monoStride is the length of a 1bpp row of w pixels, padded to 2 bytes.
func monoStride(w int) int {
	return ((w+7)/8 + 1) &^ 1
}

// rows returns the AND and XOR mask data from the start of screen row y,
// nil where a mask ends before it.
func (l maskLayout) rows(y int, andMask, xorMask []byte) (andRow, xorRow []byte) {
	src := y
	if l.bottomUp {
		src = l.h - 1 - y
	}
	return rowFrom(andMask, src*l.andStride), rowFrom(xorMask, src*l.xorStride)
}

// rowFrom returns mask from off on, or nil if the mask ends before off.
func rowFrom(mask []byte, off int) []byte {
	if off < len(mask) {
		return mask[off:]
	}
	return nil
}

// maskBit returns bit x of a 1bpp row, most significant bit first, or
// missing if the row ends before it.
func maskBit(row []byte, x int, missing byte) byte {
	if x/8 >= len(row) {
		return missing
	}
	return (row[x/8] >> (7 - uint(x%8))) & 1
}

// convertPixel returns the RGBA color of pixel x of an XOR row and
// whether it is an XOR-invert pixel; alpha says whether a 32-bit
// pointer has an alpha channel. Depths other than 1, 16, 24 and 32, and
// pixels past the end of the row, are transparent.
func convertPixel(bpp int, xorRow []byte, x int, andBit byte, alpha bool) (rgba [4]byte, invert bool) {
	switch {
	case bpp == 32 && x*4+3 < len(xorRow):
		return pixel32(xorRow[x*4:x*4+4], andBit, alpha), false
	case bpp == 24 && x*3+2 < len(xorRow):
		r, g, b := xorRow[x*3+2], xorRow[x*3+1], xorRow[x*3]
		return maskedPixel(r, g, b, r == 0 && g == 0 && b == 0, andBit)
	case bpp == 16 && x*2+1 < len(xorRow):
		return pixel16(uint16(xorRow[x*2])|uint16(xorRow[x*2+1])<<8, andBit)
	case bpp == 1:
		v := 0xFF * maskBit(xorRow, x, 0)
		return maskedPixel(v, v, v, v == 0, andBit)
	default:
		return [4]byte{}, false
	}
}

// pixel32 converts a BGRA pixel. With the AND bit clear it takes the
// pixel's alpha, or opaque when that is 0 in a pointer without an alpha
// channel; with the bit set the pixel keeps its color but is
// transparent.
func pixel32(bgra []byte, andBit byte, alpha bool) [4]byte {
	a := byte(0)
	if andBit == 0 {
		a = bgra[3]
		if a == 0 && !alpha {
			a = 0xFF
		}
	}
	return [4]byte{bgra[2], bgra[1], bgra[0], a}
}

// pixel16 converts an RGB565 pixel, expanding each channel to 8 bits.
func pixel16(pixel uint16, andBit byte) ([4]byte, bool) {
	r5 := byte((pixel >> 11) & 0x1F)
	g6 := byte((pixel >> 5) & 0x3F)
	b5 := byte(pixel & 0x1F)
	return maskedPixel((r5<<3)|(r5>>2), (g6<<2)|(g6>>4), (b5<<3)|(b5>>2), pixel == 0, andBit)
}

// maskedPixel applies the AND bit to a color: opaque when the bit is
// clear; transparent over black when it is set; otherwise an XOR-invert
// pixel, drawn opaque black.
func maskedPixel(r, g, b byte, black bool, andBit byte) ([4]byte, bool) {
	switch {
	case andBit == 0:
		return [4]byte{r, g, b, 0xFF}, false
	case black:
		return [4]byte{}, false
	default:
		return [4]byte{0, 0, 0, 0xFF}, true
	}
}

// addHalo paints a 1-pixel opaque-white outline into transparent pixels
// next to an XOR-invert pixel. This makes the cursor visible on both
// light and dark backgrounds (real XOR-with-screen isn't possible for a
// static CSS cursor image).
func addHalo(rgba []byte, invertMask []bool, w, h int) {
	for y := range h {
		for x := range w {
			di := (y*w + x) * 4
			// Opaque pixels keep the cursor's own content.
			if rgba[di+3] == 0 && nearInvert(invertMask, w, h, x, y) {
				copy(rgba[di:di+4], []byte{0xFF, 0xFF, 0xFF, 0xFF})
			}
		}
	}
}

// nearInvert reports whether one of the up to 8 neighbors of (x, y) is
// an XOR-invert pixel. The pixel itself is never one: those are opaque.
func nearInvert(invertMask []bool, w, h, x, y int) bool {
	for ny := max(y-1, 0); ny <= min(y+1, h-1); ny++ {
		for nx := max(x-1, 0); nx <= min(x+1, w-1); nx++ {
			if invertMask[ny*w+nx] {
				return true
			}
		}
	}
	return false
}
