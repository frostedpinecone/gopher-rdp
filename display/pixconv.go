// Package display provides pixel format conversion, clipboard access,
// and shared utilities for RDP display frontends (gui, web).
package display

import (
	"encoding/binary"
)

// Lookup tables for 15bpp and 16bpp → RGBA conversion.
// Each entry is a packed uint32 in RGBA byte order (little-endian: 0xAABBGGRR).
// Computed once at init; 128KB + 256KB of static data.
var (
	lut15 [1 << 15]uint32 // 32K entries
	lut16 [1 << 16]uint32 // 64K entries
)

// init builds the RGB555 and RGB565 lookup tables once.
func init() {
	// 15bpp (5-5-5): 0RRRRRGGGGGBBBBB
	for pixel := range uint16(1 << 15) {
		r5 := byte((pixel >> 10) & 0x1F)
		g5 := byte((pixel >> 5) & 0x1F)
		b5 := byte(pixel & 0x1F)
		r8 := (r5 << 3) | (r5 >> 2)
		g8 := (g5 << 3) | (g5 >> 2)
		b8 := (b5 << 3) | (b5 >> 2)
		// Little-endian uint32: bytes [R, G, B, 0xFF] → value = 0xFF<<24 | B<<16 | G<<8 | R
		lut15[pixel] = 0xFF000000 | uint32(b8)<<16 | uint32(g8)<<8 | uint32(r8)
	}
	// 16bpp (5-6-5): RRRRRGGGGGGBBBBB
	for pixel := range uint32(1 << 16) {
		r5 := byte((pixel >> 11) & 0x1F)
		g6 := byte((pixel >> 5) & 0x3F)
		b5 := byte(pixel & 0x1F)
		r8 := (r5 << 3) | (r5 >> 2)
		g8 := (g6 << 2) | (g6 >> 4)
		b8 := (b5 << 3) | (b5 >> 2)
		lut16[pixel] = 0xFF000000 | uint32(b8)<<16 | uint32(g8)<<8 | uint32(r8)
	}
}

// srcRowY returns the source row index for output row y.
// Legacy RDP data is bottom-up, so source rows are read in reverse.
// EGFX data is top-down, so source rows are read in order.
func srcRowY(y, height int, topDown bool) int {
	if topDown {
		return y
	}
	return height - 1 - y
}

// ConvertToRGBA writes top-down RGBA pixels into dst and returns dst.
// Set topDown for EGFX surfaces. Legacy RDP rows arrive bottom-up.
// Unsupported formats and incomplete buffers leave dst unchanged.
//
// Supported formats:
//   - 15 bpp: little-endian RGB555 in two bytes
//   - 16 bpp: little-endian RGB565
//   - 24 bpp: BGR
//   - 32 bpp: RGBA with zero alpha treated as opaque
func ConvertToRGBA(dst, src []byte, width, height, bpp int, topDown ...bool) []byte {
	switch bpp {
	case 15, 16, 24, 32:
	default:
		return dst
	}
	pixelBytes := (bpp + 7) / 8
	if width <= 0 || height <= 0 || width > len(dst)/4/height || width > len(src)/pixelBytes/height {
		return dst
	}
	td := len(topDown) > 0 && topDown[0]
	stride := width * 4
	if bpp == 32 {
		copyRGBA(dst[:stride*height], src, stride, td)
		return dst
	}

	srcStride := width * pixelBytes
	for y := range height {
		start := srcRowY(y, height, td) * srcStride
		row := src[start : start+srcStride]
		out := dst[y*stride : (y+1)*stride]
		switch bpp {
		case 15:
			expandPackedRow(out, row, lut15[:])
		case 16:
			expandPackedRow(out, row, lut16[:])
		case 24:
			expandBGRRow(out, row)
		}
	}
	return dst
}

// expandPackedRow converts little-endian RGB555 or RGB565 pixels.
// The table size determines whether to ignore the high bit.
func expandPackedRow(dst, src []byte, table []uint32) {
	mask := len(table) - 1
	for x := range len(src) / 2 {
		pixel := binary.LittleEndian.Uint16(src[x*2:])
		binary.LittleEndian.PutUint32(dst[x*4:], table[int(pixel)&mask])
	}
}

// expandBGRRow swaps red and blue and adds an opaque alpha channel.
func expandBGRRow(dst, src []byte) {
	for x := range len(src) / 3 {
		si, di := x*3, x*4
		dst[di] = src[si+2]
		dst[di+1] = src[si+1]
		dst[di+2] = src[si]
		dst[di+3] = 0xFF
	}
}

// copyRGBA flips bottom-up rows and fills alpha left unset by the server.
func copyRGBA(dst, src []byte, stride int, topDown bool) {
	if topDown {
		copy(dst, src)
	} else {
		for off := 0; off < len(dst); off += stride {
			start := len(dst) - off - stride
			copy(dst[off:off+stride], src[start:start+stride])
		}
	}
	for i := 3; i < len(dst); i += 4 {
		if dst[i] == 0 {
			dst[i] = 0xFF
		}
	}
}
