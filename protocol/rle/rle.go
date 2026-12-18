// Package rle implements RDP interleaved and planar bitmap decompression.
package rle

import (
	"encoding/binary"
	"errors"

	"github.com/frostedpinecone/gopher-rdp/protocol/internal/bitmap"
)

// Bitmap decoding errors.
var (
	errDimensions       = errors.New("rle: invalid bitmap dimensions")
	errDecompressFailed = errors.New("rle: bitmap decompression failed")
	errUnsupportedDepth = errors.New("rle: unsupported bpp (must be 8, 15, 16, or 24)")
)

// Interleaved order codes after removing the regular, lite or mega header.
const (
	background    = 0
	foreground    = 1
	masked        = 2
	colorRun      = 3
	colorImage    = 4
	setForeground = 6
	setMasked     = 7
	dithered      = 8
	mask03        = 9
	mask05        = 10
	white         = 13
	black         = 14
)

// interleaved tracks the previous scanline and the current foreground
// pixel. Pixels stay in wire order, including both bytes at 15 or 16 bpp.
type interleaved struct {
	dst, fg     []byte
	pos, stride int
	insert      bool
}

// Decompress decodes an interleaved bitmap in bottom-up scanline order.
// The result contains packed pixels at 8, 15, 16 or 24 bits per pixel.
func Decompress(width, height, bpp int, src []byte) ([]byte, error) {
	return DecompressInto(nil, width, height, bpp, src)
}

// DecompressInto decodes a bitmap like [Decompress], reusing dst if it fits.
// The stream must supply exactly width * height pixels.
func DecompressInto(dst []byte, width, height, bpp int, src []byte) ([]byte, error) {
	size := bppToBytes(bpp)
	if size == 0 {
		return nil, errUnsupportedDepth
	}
	n := bitmap.RGBABytes(width, height)
	if n == 0 {
		return nil, errDimensions
	}
	if len(src) == 0 {
		return nil, errDecompressFailed
	}

	dst = bitmap.Resize(dst, n/4*size)
	d := interleaved{
		dst:    dst,
		fg:     []byte{0xff, 0xff, 0xff}[:size],
		stride: width * size,
	}
	for len(src) > 0 {
		code, count, header := orderHeader(src)
		if code == dithered {
			count *= 2 // The wire count is in pairs.
		}
		if count == 0 || count > (len(d.dst)-d.pos)/size {
			return nil, errDecompressFailed
		}

		start := d.pos
		end := start + count*size
		consumed := d.draw(code, end, src[header:])
		if consumed < 0 {
			return nil, errDecompressFailed
		}
		// Crossing the first scanline resets foreground insertion.
		d.insert = code == background && (start >= d.stride || end < d.stride)
		d.pos = end
		src = src[header+consumed:]
	}
	if d.pos != len(d.dst) {
		return nil, errDecompressFailed
	}
	return dst, nil
}

// bppToBytes returns the packed pixel size or zero for unsupported depths.
func bppToBytes(bpp int) int {
	switch bpp {
	case 8:
		return 1
	case 15, 16:
		return 2
	case 24:
		return 3
	default:
		return 0
	}
}

// orderHeader reads a nonempty stream. It returns the order code, run
// length and header size. A zero run length signals a bad header.
func orderHeader(src []byte) (byte, int, int) {
	tag := src[0]
	if tag >= 0xf0 {
		return longOrSpecial(src)
	}
	code, count, base := tag>>5, int(tag&31), 32
	if tag >= 0xc0 {
		code, count, base = (tag>>4)-6, int(tag&15), 16
	}
	// A mask length counts groups of eight unless it is extended.
	if code == masked || code == setMasked {
		count *= 8
		base = 1
	}
	if count != 0 {
		return code, count, 1
	}
	if len(src) < 2 {
		return 0, 0, 0
	}
	return code, base + int(src[1]), 2
}

// longOrSpecial reads the 16-bit count or infers the special order size.
func longOrSpecial(src []byte) (byte, int, int) {
	code := src[0] & 15
	switch code {
	case mask03, mask05:
		return code, 8, 1
	case white, black:
		return code, 1, 1
	default:
		if code > dithered || len(src) < 3 {
			return 0, 0, 0
		}
		return code, int(binary.LittleEndian.Uint16(src[1:])), 3
	}
}

// draw writes one order and returns its payload size, or -1 on failure.
func (d *interleaved) draw(code byte, end int, src []byte) int {
	size := len(d.fg)
	consumed := 0
	if code == setForeground || code == setMasked {
		if len(src) < size {
			return -1
		}
		copy(d.fg, src[:size])
		src = src[size:]
		consumed = size
	}

	switch code {
	case background:
		pos := d.pos
		if d.insert {
			d.delta(pos, pos+size, nil)
			pos += size
		}
		for pos < end {
			pos += len(d.copyBackground(pos, end))
		}
	case foreground, setForeground:
		d.delta(d.pos, end, nil)
	case masked, setMasked:
		n := ((end-d.pos)/size + 7) / 8
		if len(src) < n {
			return -1
		}
		d.delta(d.pos, end, src[:n])
		consumed += n
	case mask03:
		d.delta(d.pos, end, []byte{3})
	case mask05:
		d.delta(d.pos, end, []byte{5})
	default:
		return drawColors(d.dst[d.pos:end], src, code, size)
	}
	return consumed
}

// copyBackground fills at most one scanline's worth of pixels. Later
// scanlines depend on the result after foreground pixels have been mixed.
func (d *interleaved) copyBackground(pos, end int) []byte {
	if pos < d.stride {
		row := d.dst[pos:min(end, d.stride)]
		clear(row)
		return row
	}
	row := d.dst[pos:min(end, pos+d.stride)]
	copy(row, d.dst[pos-d.stride:pos])
	return row
}

// delta XORs the foreground into selected pixels of the preceding row.
// Bits are consumed least significant first, across scanline boundaries.
// A nil mask selects every pixel.
func (d *interleaved) delta(pos, end int, mask []byte) {
	bit := 0
	for pos < end {
		row := d.copyBackground(pos, end)
		pos += len(row)
		for len(row) > 0 {
			if mask == nil || mask[bit/8]&(1<<(bit%8)) != 0 {
				for i, v := range d.fg {
					row[i] ^= v
				}
			}
			bit++
			row = row[len(d.fg):]
		}
	}
}

// drawColors writes literal pixels or repeats a single color or pair.
// It returns the number of source bytes consumed, or -1 on failure.
func drawColors(dst, src []byte, code byte, size int) int {
	switch code {
	case white:
		for i := range dst {
			dst[i] = 0xff
		}
		return 0
	case black:
		clear(dst)
		return 0
	case colorRun:
		// Repeat one packed pixel.
	case dithered:
		size *= 2
	case colorImage:
		size = len(dst)
	default:
		return -1
	}
	if len(src) < size {
		return -1
	}
	for n := copy(dst, src[:size]); n < len(dst); {
		n += copy(dst[n:], dst[:n])
	}
	return size
}
