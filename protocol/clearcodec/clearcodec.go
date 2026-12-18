// Package clearcodec decodes ClearCodec bitmaps (MS-RDPEGFX 2.2.4).
// Residual colors, vertical bands and subrectangles are composited
// into a top-down RGBA buffer.
package clearcodec

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math/bits"

	"github.com/frostedpinecone/gopher-rdp/protocol/internal/bitmap"
	"github.com/frostedpinecone/gopher-rdp/protocol/nscodec"
)

// levelTrace logs layer sizes below debug level.
const levelTrace = slog.LevelDebug - 4

// Glyph and cache flags.
const (
	flagGlyphIndex = 0x01
	flagGlyphHit   = 0x02
	flagCacheReset = 0x04
)

// Cache limits from MS-RDPEGFX 2.2.4.1.
const (
	vbarCacheSize      = 32768
	shortVBarCacheSize = 16384
	glyphCacheSize     = 4000
	maxGlyphPixels     = 1024
	maxVBarHeight      = 52
)

// Decoder maintains ClearCodec sequence numbers and cached RGBA pixels.
type Decoder struct {
	log              *slog.Logger
	seqNumber        byte
	vbarStorage      [vbarCacheSize][]byte
	vbarCursor       int
	shortVBarStorage [shortVBarCacheSize][]byte
	shortVBarCursor  int
	glyphCache       [glyphCacheSize][]byte
	nscBuf           []byte
	nscPlanesBuf     []byte
}

// New creates a ClearCodec decoder with the given logger.
func New(log *slog.Logger) *Decoder {
	return &Decoder{log: log}
}

// ResetState resets the sequence number on ResetGraphics.
func (d *Decoder) ResetState() {
	d.seqNumber = 0
}

// Decompress decodes a top-down RGBA bitmap, reusing dst when possible.
func (d *Decoder) Decompress(dst []byte, width, height int, src []byte) ([]byte, error) {
	if len(src) < 2 {
		return dst, errShortHeader
	}
	size := bitmap.RGBABytes(width, height)
	if size == 0 {
		return dst, errDimensions
	}
	flags, seq := src[0], src[1]
	src = src[2:]
	var index uint16
	if flags&flagGlyphIndex != 0 {
		if len(src) < 2 {
			return dst, errShortHeader
		}
		index = binary.LittleEndian.Uint16(src)
		src = src[2:]
		if index >= glyphCacheSize || size > maxGlyphPixels*4 {
			return dst, errBadGlyph
		}
	}

	// Advance even after a mismatch so the next tile can resynchronize.
	expected := d.seqNumber
	d.seqNumber = seq + 1
	if expected != 0 && seq != expected {
		return dst, fmt.Errorf("clearcodec: sequence number mismatch (expected %d, got %d)", expected, seq)
	}
	if flags&flagCacheReset != 0 {
		d.vbarCursor = 0
		d.shortVBarCursor = 0
	}
	if flags&flagGlyphHit != 0 {
		return d.loadGlyph(dst, flags, index, size)
	}

	dst, err := d.decodeLayers(dst, width, height, size, src)
	if err == nil && flags&flagGlyphIndex != 0 {
		d.glyphCache[index] = append(d.glyphCache[index][:0], dst...)
	}
	return dst, err
}

// loadGlyph copies a cached linear pixel stream into a new rectangle.
func (d *Decoder) loadGlyph(dst []byte, flags byte, index uint16, size int) ([]byte, error) {
	if flags&flagGlyphIndex == 0 {
		return dst, errBadGlyphFlags
	}
	// Glyphs can be reshaped, but all their pixels must be used.
	glyph := d.glyphCache[index]
	if len(glyph) != size {
		return dst, fmt.Errorf("clearcodec: no matching glyph at index %d", index)
	}
	dst = bitmap.Resize(dst, size)
	copy(dst, glyph)
	return dst, nil
}

// decodeLayers checks the composition header before allocating the tile.
// Each successive layer can overwrite pixels painted by the previous one.
func (d *Decoder) decodeLayers(dst []byte, width, height, size int, src []byte) ([]byte, error) {
	if len(src) < 12 {
		return dst, errShortHeader
	}
	var layers [3][]byte
	if !bitmap.SplitPayload(src[:12], src[12:], layers[:]) {
		return dst, errTruncated
	}
	if d.log != nil {
		d.log.Log(context.Background(), levelTrace, "decompress",
			"width", width, "height", height, "residual", len(layers[0]),
			"bands", len(layers[1]), "subcodec", len(layers[2]))
	}
	dst = bitmap.Resize(dst, size)
	clear(dst)
	if err := decodeResidual(dst, layers[0]); err != nil {
		return dst, err
	}
	if err := d.decodeBands(dst, width, height, layers[1]); err != nil {
		return dst, err
	}
	return dst, d.decodeSubcodec(dst, width, height, layers[2])
}

// readRun decodes the cascading 8-, 16- or 32-bit run length used by
// both the residual layer and the RLEX subcodec.
func readRun(src []byte) (uint32, []byte, error) {
	if len(src) < 1 {
		return 0, nil, errTruncated
	}
	if src[0] != 0xff {
		return uint32(src[0]), src[1:], nil
	}
	if len(src) < 3 {
		return 0, nil, errTruncated
	}
	if n := binary.LittleEndian.Uint16(src[1:]); n != 0xffff {
		return uint32(n), src[3:], nil
	}
	if len(src) < 7 {
		return 0, nil, errTruncated
	}
	return binary.LittleEndian.Uint32(src[3:]), src[7:], nil
}

// decodeResidual paints runs of a single BGR color.
func decodeResidual(dst, src []byte) error {
	for len(src) > 0 {
		if len(src) < 4 {
			return errTruncated
		}
		color := [4]byte{src[2], src[1], src[0], 0xff}
		n, rest, err := readRun(src[3:])
		if err != nil {
			return err
		}
		if uint64(n) > uint64(len(dst)/4) {
			return errOverflow
		}
		for range n {
			copy(dst[:4], color[:])
			dst = dst[4:]
		}
		src = rest
	}
	return nil
}

// decodeBands reads inclusive band coordinates and paints each column.
// Clipping affects only the output, so later references see full columns.
func (d *Decoder) decodeBands(dst []byte, width, height int, src []byte) error {
	le := binary.LittleEndian
	for len(src) > 0 {
		if len(src) < 11 {
			return errTruncated
		}
		left, right := int(le.Uint16(src)), int(le.Uint16(src[2:]))
		top, bottom := int(le.Uint16(src[4:])), int(le.Uint16(src[6:]))
		background := [4]byte{src[10], src[9], src[8], 0xff}
		src = src[11:]
		if left > right || top > bottom {
			return errBadBandRect
		}
		rows := bottom - top + 1
		if rows > maxVBarHeight {
			return errBadVBarHeight
		}
		for x := left; x <= right; x++ {
			column, rest, err := d.readColumn(src, rows, background)
			if err != nil {
				return err
			}
			src = rest
			paintColumn(dst, width, height, x, top, rows, column)
		}
	}
	return nil
}

// paintColumn clips a cached column without changing its stored height.
func paintColumn(dst []byte, width, height, x, top, rows int, column []byte) {
	if x >= width {
		return
	}
	count := min(rows, len(column)/4, height-top)
	for y := range count {
		off := ((top+y)*width + x) * 4
		copy(dst[off:off+4], column[y*4:y*4+4])
	}
}

// readColumn retrieves a full column or constructs one in the next cache
// slot by overlaying a short column on the band's background color.
func (d *Decoder) readColumn(src []byte, height int, background [4]byte) ([]byte, []byte, error) {
	if len(src) < 2 {
		return nil, nil, errTruncated
	}
	header := binary.LittleEndian.Uint16(src)
	src = src[2:]
	if header&0x8000 != 0 {
		idx := header & 0x7fff
		if d.vbarStorage[idx] == nil {
			// Preserve the transparent fallback for an empty cache slot.
			d.vbarStorage[idx] = make([]byte, height*4)
		}
		return d.vbarStorage[idx], src, nil
	}

	short, y, rest, err := d.readShortColumn(header, src)
	if err != nil {
		return nil, nil, err
	}
	column := bitmap.Resize(d.vbarStorage[d.vbarCursor], height*4)
	for row := range height {
		copy(column[row*4:], background[:])
	}
	copy(column[min(y, height)*4:], short)
	d.vbarStorage[d.vbarCursor] = column
	d.vbarCursor = (d.vbarCursor + 1) % vbarCacheSize
	return column, rest, nil
}

// readShortColumn returns the foreground pixels, their vertical offset
// and the bytes following the column.
func (d *Decoder) readShortColumn(header uint16, src []byte) ([]byte, int, []byte, error) {
	if header&0x4000 != 0 {
		if len(src) == 0 {
			return nil, 0, nil, errTruncated
		}
		return d.shortVBarStorage[header&0x3fff], int(src[0]), src[1:], nil
	}

	start, end := int(header&0xff), int(header>>8)
	count := end - start
	switch {
	case count < 0:
		return nil, 0, nil, errBadVBarYOff
	case count > maxVBarHeight:
		return nil, 0, nil, errBadVBarHeight
	case count*3 > len(src):
		return nil, 0, nil, errTruncated
	}

	short := bitmap.Resize(d.shortVBarStorage[d.shortVBarCursor], count*4)
	putBGR(short, src[:count*3])
	d.shortVBarStorage[d.shortVBarCursor] = short
	d.shortVBarCursor = (d.shortVBarCursor + 1) % shortVBarCacheSize
	return short, start, src[count*3:], nil
}

// putBGR expands a row or column of BGR triples to opaque RGBA.
func putBGR(dst, src []byte) {
	for len(src) >= 3 {
		dst[0], dst[1], dst[2], dst[3] = src[2], src[1], src[0], 0xff
		dst, src = dst[4:], src[3:]
	}
}

// subrect describes a validated rectangle within a larger RGBA tile.
type subrect struct {
	pixels        []byte
	stride        int
	width, height int
}

// decodeSubcodec validates each rectangle before selecting a decoder.
func (d *Decoder) decodeSubcodec(dst []byte, width, height int, src []byte) error {
	le := binary.LittleEndian
	for len(src) > 0 {
		if len(src) < 13 {
			return errTruncated
		}
		x, y := int(le.Uint16(src)), int(le.Uint16(src[2:]))
		w, h := int(le.Uint16(src[4:])), int(le.Uint16(src[6:]))
		size, codec := le.Uint32(src[8:]), src[12]
		src = src[13:]
		if uint64(size) > uint64(len(src)) {
			return errTruncated
		}
		if w == 0 || h == 0 || w > width-x || h > height-y {
			return errBadSubrect
		}
		rect := subrect{pixels: dst[(y*width+x)*4:], stride: width * 4, width: w, height: h}
		if err := d.decodeRect(rect, codec, src[:size]); err != nil {
			return err
		}
		src = src[size:]
	}
	return nil
}

// decodeRect paints a raw, NSCodec or RLEX rectangle in wire row order.
func (d *Decoder) decodeRect(rect subrect, codec byte, src []byte) error {
	rowBytes := rect.width * 4
	switch codec {
	case 0: // Raw BGR24.
		if len(src) < rect.width*rect.height*3 {
			return errTruncated
		}
		for row := range rect.height {
			putBGR(rect.pixels[row*rect.stride:], src[:rect.width*3])
			src = src[rect.width*3:]
		}
	case 1: // NSCodec data in ClearCodec is already top-down.
		var err error
		d.nscBuf, d.nscPlanesBuf, err = nscodec.Decompress(d.nscBuf, d.nscPlanesBuf, rect.width, rect.height, src, d.log)
		if err != nil {
			return fmt.Errorf("clearcodec: NSCodec subcodec: %w", err)
		}
		for row := range rect.height {
			copy(rect.pixels[row*rect.stride:], d.nscBuf[row*rowBytes:(row+1)*rowBytes])
		}
	case 2:
		return rect.decodeRLEX(src)
	default:
		// The payload length lets us skip unrecognized subcodecs.
	}
	return nil
}

// decodeRLEX reads the palette, then paints each run followed by an
// inclusive sweep through the specified range of palette entries.
func (r subrect) decodeRLEX(src []byte) error {
	if len(src) == 0 {
		return errTruncated
	}
	count := int(src[0])
	if count < 1 || count > 127 {
		return errBadPalette
	}
	if len(src) < 1+count*3 {
		return errTruncated
	}
	var palette [127 * 4]byte
	putBGR(palette[:], src[1:1+count*3])
	return r.paintRLEX(src[1+count*3:], palette[:count*4])
}

// paintRLEX advances over the row padding between palette runs.
func (r subrect) paintRLEX(src, palette []byte) error {
	count := len(palette) / 4
	indexBits := max(1, bits.Len(uint(count-1)))
	mask := (1 << indexBits) - 1
	remaining := r.width * r.height
	col := 0

	for len(src) > 0 {
		stop := int(src[0]) & mask
		start := stop - (int(src[0]) >> indexBits)
		if start < 0 || stop >= count {
			return errBadPalette
		}
		n, rest, err := readRun(src[1:])
		if err != nil {
			return err
		}
		src = rest
		sweep := stop - start + 1
		if int64(n)+int64(sweep) > int64(remaining) {
			return errOverflow
		}
		for i := range int(n) + sweep {
			idx := start + max(i-int(n), 0)
			copy(r.pixels[:4], palette[idx*4:idx*4+4])
			r.pixels = r.pixels[4:]
			col++
			remaining--
			if col == r.width && remaining > 0 {
				r.pixels = r.pixels[r.stride-r.width*4:]
				col = 0
			}
		}
	}
	if remaining != 0 {
		return errTruncated
	}
	return nil
}

// ClearCodec packet errors.
var (
	errShortHeader   = errors.New("clearcodec: header too short")
	errDimensions    = errors.New("clearcodec: invalid bitmap dimensions")
	errTruncated     = errors.New("clearcodec: data truncated")
	errBadVBarYOff   = errors.New("clearcodec: vBarYOff < vBarYOn")
	errBadVBarHeight = errors.New("clearcodec: vbar height exceeds limit")
	errBadBandRect   = errors.New("clearcodec: invalid band rectangle")
	errBadSubrect    = errors.New("clearcodec: invalid subcodec rectangle")
	errBadPalette    = errors.New("clearcodec: invalid RLEX palette or index")
	errBadGlyphFlags = errors.New("clearcodec: GLYPH_HIT without GLYPH_INDEX")
	errBadGlyph      = errors.New("clearcodec: invalid glyph index or size")
	errOverflow      = errors.New("clearcodec: pixel count overflow")
)
