package rle

import (
	"errors"

	"github.com/frostedpinecone/gopher-rdp/protocol/internal/bitmap"
)

// Planar format header flags (MS-RDPEGDI 2.2.2.5.1).
const (
	planarCLLMask = 0x07 // Color loss level, zero for RGB.
	planarCS      = 0x08 // Subsample Co and Cg in 2x2 blocks.
	planarRLE     = 0x10 // Per-plane RLE.
	planarNA      = 0x20 // No alpha plane.
)

// Planar bitmap errors.
var (
	errPlanarShort   = errors.New("planar: data too short")
	errPlanarOverrun = errors.New("planar: scanline overrun")
	errPlanarFormat  = errors.New("planar: chroma subsampling requires YCoCg")
)

// planarFormat describes the full-sized luma or red plane and the two
// remaining color planes, which can be smaller for subsampled images.
type planarFormat struct {
	header                    byte
	width, height             int
	chromaWidth, chromaHeight int
}

// DecompressPlanar decodes RDP 6.0 RGB or YCoCg planes into opaque RGBA.
// It preserves the stream's row order and reuses dst when possible.
func DecompressPlanar(dst []byte, width, height int, src []byte) ([]byte, error) {
	if len(src) == 0 {
		return nil, errPlanarShort
	}
	size := bitmap.RGBABytes(width, height)
	if size == 0 {
		return nil, errDimensions
	}
	p := planarFormat{
		header: src[0], width: width, height: height,
		chromaWidth: width, chromaHeight: height,
	}
	if p.header&planarCS != 0 {
		if p.header&planarCLLMask == 0 {
			return nil, errPlanarFormat
		}
		p.chromaWidth, p.chromaHeight = (width+1)/2, (height+1)/2
	}
	src = src[1:]
	if p.header&planarRLE == 0 {
		return p.raw(dst, src)
	}
	if p.header&planarNA == 0 {
		n, err := decodePlaneRLEStrided(nil, src, width, height, 4)
		if err != nil {
			return nil, err
		}
		src = src[n:]
	}
	dst = bitmap.Resize(dst, size)
	if err := p.compressed(dst, src); err != nil {
		return nil, err
	}
	return dst, nil
}

// compressed decodes each plane directly into its RGBA channel.
func (p planarFormat) compressed(dst, src []byte) error {
	for plane := range 3 {
		w, h := p.chromaWidth, p.chromaHeight
		if plane == 0 {
			w, h = p.width, p.height
		}
		n, err := decodePlaneRLEStrided(dst[plane:], src, w, h, 4)
		if err != nil {
			return err
		}
		src = src[n:]
	}
	if p.header&planarCLLMask != 0 {
		p.convert(dst, dst, dst[1:], dst[2:], 4)
	} else {
		// Desktop alpha is opaque even when the server sends zeroes.
		for i := 3; i < len(dst); i += 4 {
			dst[i] = 0xff
		}
	}
	return nil
}

// raw interleaves uncompressed planes, ignoring optional end padding.
func (p planarFormat) raw(dst, src []byte) ([]byte, error) {
	n, chroma := p.width*p.height, p.chromaWidth*p.chromaHeight
	if p.header&planarNA == 0 {
		if len(src) < n {
			return nil, errPlanarShort
		}
		src = src[n:]
	}
	if len(src) < n+2*chroma {
		return nil, errPlanarShort
	}

	dst = bitmap.Resize(dst, n*4)
	first, second, third := src[:n], src[n:n+chroma], src[n+chroma:n+2*chroma]
	if p.header&planarCLLMask != 0 {
		p.convert(dst, first, second, third, 1)
		return dst, nil
	}
	for i, r := range first {
		pixel := dst[i*4 : i*4+4]
		pixel[0], pixel[1], pixel[2], pixel[3] = r, second[i], third[i], 0xff
	}
	return dst, nil
}

// convert expands YCoCg from contiguous or interleaved planes. With RLE,
// each chroma sample is at or before its output pixel in the same buffer.
// Walking backwards preserves the samples needed by earlier pixels.
func (p planarFormat) convert(dst, luma, orange, green []byte, stride int) {
	scale := int16(1) << ((p.header & planarCLLMask) - 1)
	for row := p.height - 1; row >= 0; row-- {
		for col := p.width - 1; col >= 0; col-- {
			i := row*p.width + col
			chroma := i
			if p.header&planarCS != 0 {
				chroma = row/2*p.chromaWidth + col/2
			}
			y := int16(luma[i*stride])
			co := bitmap.SignedChroma(orange[chroma*stride], scale)
			cg := bitmap.SignedChroma(green[chroma*stride], scale)
			dst[i*4] = bitmap.ClampByte(y + co - cg)
			dst[i*4+1] = bitmap.ClampByte(y + cg)
			dst[i*4+2] = bitmap.ClampByte(y - co - cg)
			dst[i*4+3] = 0xff
		}
	}
}

// decodePlaneRLEStrided writes a plane at dst[0], dst[stride], etc.
// A nil destination validates and skips the alpha plane. The returned
// count locates the next plane, including after an empty control byte.
func decodePlaneRLEStrided(dst, src []byte, width, height, stride int) (int, error) {
	start := len(src)
	offset := 0
	for range height {
		var last byte
		for left := width; left > 0; {
			if len(src) == 0 {
				return 0, errPlanarShort
			}
			raw, run := segmentLengths(src[0])
			src = src[1:]
			if raw+run > left {
				return 0, errPlanarOverrun
			}
			if raw > len(src) {
				return 0, errPlanarShort
			}
			if dst != nil {
				last = writeSegment(dst, src[:raw], offset, stride, width*stride, run, last)
				offset += (raw + run) * stride
			}
			src = src[raw:]
			left -= raw + run
		}
	}
	return start - len(src), nil
}

// segmentLengths decodes a literal count and repeat count. Low nibbles
// 1 and 2 repurpose the high nibble for runs of 16 to 47 pixels.
func segmentLengths(control byte) (int, int) {
	raw, run := int(control>>4), int(control&15)
	if run == 1 || run == 2 {
		return 0, run*16 + raw
	}
	return raw, run
}

// writeSegment repeats the last value within one scanline. After the
// absolute first row, each value is a zigzag delta from the prior row.
func writeSegment(dst, raw []byte, offset, stride, rowBytes, run int, last byte) byte {
	if offset < rowBytes {
		for _, v := range raw {
			last = v
			dst[offset] = last
			offset += stride
		}
		for range run {
			dst[offset] = last
			offset += stride
		}
		return last
	}

	for _, v := range raw {
		last = v>>1 ^ -(v & 1)
		dst[offset] = dst[offset-rowBytes] + last
		offset += stride
	}
	for range run {
		dst[offset] = dst[offset-rowBytes] + last
		offset += stride
	}
	return last
}
