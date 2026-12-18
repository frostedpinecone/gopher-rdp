// Package bitmap shares surface limits, packet checks and color math across
// the RDP graphics decoders.
package bitmap

import (
	"encoding/binary"
	"math"
)

// RGBABytes returns the size of one surface or zero for invalid dimensions.
// Limit each surface to 256 MiB, including on 32-bit hosts.
func RGBABytes(width, height int) int {
	const maxBytes = 256 << 20
	if width <= 0 || height <= 0 || width > math.MaxUint16 || height > math.MaxUint16 {
		return 0
	}
	if width > maxBytes/4/height {
		return 0
	}
	return width * height * 4
}

// SplitPayload splits a bitmap into planes or layers using the little-endian
// byte counts in lengths. Check each count against the remaining payload
// before indexing it, so the sum of the counts cannot overflow.
func SplitPayload(lengths, payload []byte, parts [][]byte) bool {
	if len(lengths)/4 < len(parts) {
		return false
	}
	for i := range parts {
		n := binary.LittleEndian.Uint32(lengths[i*4:])
		if uint64(n) > uint64(len(payload)) {
			return false
		}
		parts[i] = payload[:n:n]
		payload = payload[n:]
	}
	return true
}

// Resize reuses a pixel buffer when possible. The caller must overwrite
// the returned bytes, which may contain pixels from an earlier frame.
func Resize(buf []byte, size int) []byte {
	if cap(buf) < size {
		return make([]byte, size)
	}
	return buf[:size]
}

// SignedChroma recovers a signed Co/2 or Cg/2 sample for NSCodec and
// planar YCoCg. The scale is 1 << (color loss level - 1).
// Move the sign bit to bit 15, then sign-extend it back to bit 7.
func SignedChroma(sample byte, scale int16) int16 {
	return (int16(sample) * scale) << 8 >> 8
}

// ClampByte saturates a color component to the range [0, 255].
func ClampByte(v int16) byte {
	if v&^0xff == 0 {
		return byte(v & 0xff)
	}
	// The sign selects 0 for negative values and 255 for positive overflow.
	return byte(^(v >> 15) & 0xff)
}
