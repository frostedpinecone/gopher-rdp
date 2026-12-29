// Package pcm checks PCM layouts for capture and playback.
package pcm

// ValidFormat checks WAVEFORMATEX frame and byte rates before narrowing
// either product to the width of its wire field.
func ValidFormat(channels, bits, align uint16, rate, bytesPerSecond uint32) bool {
	if channels == 0 || bits == 0 || bits%8 != 0 || rate == 0 {
		return false
	}
	frame := uint64(channels) * uint64(bits/8)
	return frame == uint64(align) && frame*uint64(rate) == uint64(bytesPerSecond)
}
