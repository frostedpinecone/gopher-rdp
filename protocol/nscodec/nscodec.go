// Package nscodec implements the NSCodec bitmap codec decoder (MS-RDPNSC).
//
// NSCodec compresses bitmaps as 4 separate color planes (luma, chroma-orange,
// chroma-green, alpha) using per-plane RLE, with YCoCg color space transform
// and optional chroma subsampling.
package nscodec

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"

	"github.com/frostedpinecone/gopher-rdp/protocol/internal/bitmap"
)

// levelTrace logs per-plane sizes below debug level.
const levelTrace = slog.LevelDebug - 4

// CodecGUID is the NSCodec GUID used in TS_BITMAPCODEC capability sets.
var CodecGUID = [16]byte{
	0xB9, 0x1B, 0x8D, 0xCA, 0x0F, 0x00, 0x4F, 0x15,
	0x58, 0x9F, 0xAE, 0x2D, 0x1A, 0x87, 0xE2, 0xD6,
}

// headerSize includes four byte counts and four control bytes.
const headerSize = 20

// planes holds luma, orange chroma, green chroma and alpha in wire order.
type planes [4][]byte

// Decompress decodes a bitmap to RGBA in the original scanline order.
// The returned pixel and plane buffers can be reused by the next call.
func Decompress(dst, planesBuf []byte, width, height int, src []byte, log *slog.Logger) ([]byte, []byte, error) {
	if len(src) < headerSize {
		return dst, planesBuf, errShortHeader
	}
	size := bitmap.RGBABytes(width, height)
	if size == 0 {
		return dst, planesBuf, errDimensions
	}
	var encoded planes
	if !bitmap.SplitPayload(src[:16], src[headerSize:], encoded[:]) {
		return dst, planesBuf, errTruncatedPayload
	}
	colorLoss, subsampled := src[16], src[17] == 1
	if log != nil {
		log.Log(context.Background(), levelTrace, "decompress",
			"width", width, "height", height, "srcLen", len(src),
			"luma", len(encoded[0]), "co", len(encoded[1]), "cg", len(encoded[2]), "alpha", len(encoded[3]),
			"colorLoss", colorLoss, "chromaSub", src[17])
	}

	stride := width
	if subsampled {
		// Subsampled bitmaps may pad luma rows to eight pixels.
		// Chroma follows the padded width, while alpha stays packed.
		stride = (width + 7) &^ 7
	}
	decoded, planesBuf, err := encoded.decode(planesBuf, width, height, stride, subsampled)
	if err != nil && stride != width {
		// Retain support for tightly packed subsampled planes.
		stride = width
		decoded, planesBuf, err = encoded.decode(planesBuf, width, height, stride, true)
	}
	if err != nil {
		return dst, planesBuf, err
	}

	dst = bitmap.Resize(dst, size)
	if subsampled {
		convertSubsampled(dst, decoded[0], decoded[1], decoded[2], decoded[3], width, height, stride, colorLoss)
	} else {
		convertDirect(dst, decoded[0], decoded[1], decoded[2], decoded[3], width*height, colorLoss)
	}
	return dst, planesBuf, nil
}

// decode lays out all four planes in a single reusable buffer.
func (encoded planes) decode(buf []byte, width, height, stride int, subsampled bool) (planes, []byte, error) {
	luma := stride * height
	chroma := luma
	if subsampled {
		chroma = ((stride + 1) / 2) * ((height + 1) / 2)
	}
	buf = bitmap.Resize(buf, luma+2*chroma+width*height)
	decoded := planes{
		buf[:luma], buf[luma : luma+chroma],
		buf[luma+chroma : luma+2*chroma], buf[luma+2*chroma:],
	}
	for i, dst := range decoded {
		if i == 3 && len(encoded[i]) == 0 {
			for j := range dst {
				dst[j] = 0xff
			}
			continue
		}
		if err := decodePlaneRLE(dst, encoded[i]); err != nil {
			return planes{}, buf, err
		}
	}
	return decoded, buf, nil
}

// decodePlaneRLE expands one plane. Compressed planes end with four
// literal bytes that must never be consumed by a preceding run.
func decodePlaneRLE(dst, src []byte) error {
	switch {
	case len(src) == 0:
		clear(dst)
		return nil
	case len(src) == len(dst):
		copy(dst, src)
		return nil
	case len(src) > len(dst):
		return errPlaneSize
	case len(src) < 4:
		return errTruncatedRLE
	}

	tail := src[len(src)-4:]
	src = src[:len(src)-4]
	body := dst[:len(dst)-4]
	for len(src) != 0 {
		value := src[0]
		src = src[1:]
		count := uint32(1)
		if len(src) > 0 && value == src[0] {
			var err error
			count, src, err = runLength(src[1:])
			if err != nil {
				return err
			}
		}
		if count == 0 || uint64(count) > uint64(len(body)) {
			return errPlaneSize
		}
		run := body[:count]
		run[0] = value
		for filled := 1; filled < len(run); filled *= 2 {
			copy(run[filled:], run[:filled])
		}
		body = body[count:]
	}
	if len(body) != 0 {
		return errTruncatedRLE
	}
	copy(dst[len(dst)-4:], tail)
	return nil
}

// runLength reads the factor after two equal bytes or the extended count.
func runLength(src []byte) (uint32, []byte, error) {
	if len(src) == 0 {
		return 0, nil, errTruncatedRLE
	}
	if src[0] != 0xff {
		return uint32(src[0]) + 2, src[1:], nil
	}
	if len(src) < 5 {
		return 0, nil, errTruncatedRLE
	}
	return binary.LittleEndian.Uint32(src[1:]), src[5:], nil
}

// convertDirect converts YCoCg planes to RGBA without chroma subsampling.
func convertDirect(dst, luma, co, cg, alpha []byte, pixelCount int, colorLossLevel byte) {
	scale := int16(1) << (colorLossLevel - 1)
	// BCE: prove all plane indices and dst[i*4+3] are in-bounds.
	_ = luma[pixelCount-1]
	_ = co[pixelCount-1]
	_ = cg[pixelCount-1]
	_ = alpha[pixelCount-1]
	_ = dst[pixelCount*4-1]
	for i := range pixelCount {
		y := int16(luma[i])
		coVal := signedChroma(co[i], scale)
		cgVal := signedChroma(cg[i], scale)

		r := y + coVal - cgVal
		g := y + cgVal
		b := y - coVal - cgVal

		d := dst[:4]
		dst = dst[4:]
		d[0] = clampByte(r)
		d[1] = clampByte(g)
		d[2] = clampByte(b)
		d[3] = alpha[i]
	}
}

// convertSubsampled converts YCoCg planes to RGBA with 2x2 chroma subsampling.
func convertSubsampled(dst, luma, co, cg, alpha []byte, width, height, stride int, colorLossLevel byte) {
	scale := int16(1) << (colorLossLevel - 1)
	chromaW := (stride + 1) / 2
	// BCE: prove all plane and dst accesses are in-bounds.
	_ = luma[stride*height-1]
	_ = alpha[width*height-1]
	_ = co[((height-1)/2)*chromaW+(width-1)/2]
	_ = cg[((height-1)/2)*chromaW+(width-1)/2]
	_ = dst[width*height*4-1]
	pixel := 0
	for row := range height {
		chromaBase := (row / 2) * chromaW
		for col := range width {
			chromaIdx := chromaBase + col/2
			y := int16(luma[row*stride+col])
			coVal := signedChroma(co[chromaIdx], scale)
			cgVal := signedChroma(cg[chromaIdx], scale)

			d := dst[:4]
			dst = dst[4:]
			d[0] = clampByte(y + coVal - cgVal)
			d[1] = clampByte(y + cgVal)
			d[2] = clampByte(y - coVal - cgVal)
			d[3] = alpha[pixel]
			pixel++
		}
	}
}

// signedChroma restores the low byte of a shifted two's complement value.
// Move the sign bit to bit 15, then sign-extend it back to bit 7.
func signedChroma(sample byte, scale int16) int16 {
	return (int16(sample) * scale) << 8 >> 8
}

// clampByte saturates a color component to the range [0, 255].
func clampByte(v int16) byte {
	if v&^0xff == 0 {
		return byte(v & 0xff)
	}
	// The sign selects 0 for negative values and 255 for positive overflow.
	return byte(^(v >> 15) & 0xff)
}

// NSCodec packet errors.
var (
	errShortHeader      = errors.New("nscodec: header too short")
	errDimensions       = errors.New("nscodec: invalid bitmap dimensions")
	errTruncatedPayload = errors.New("nscodec: payload truncated")
	errTruncatedRLE     = errors.New("nscodec: truncated RLE data")
	errPlaneSize        = errors.New("nscodec: invalid decoded plane size")
)
