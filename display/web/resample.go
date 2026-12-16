package web

import (
	"encoding/binary"
	"math"
)

// PCMFormat describes an interleaved PCM audio buffer.
type PCMFormat struct {
	Rate     uint32 // sample rate in Hz (8000–192000)
	Channels uint16 // channel count (1–8)
	Bits     uint16 // bits per sample: 8, 16, or 24
}

// bytesPerFrame returns the byte size of one interleaved frame.
func (f PCMFormat) bytesPerFrame() int { return int(f.Channels) * int(f.Bits) / 8 }

// valid reports whether the rate, channel count and depth are supported.
func (f PCMFormat) valid() bool {
	return f.Rate >= 8000 && f.Rate <= 192000 && f.Channels >= 1 && f.Channels <= 8 &&
		(f.Bits == 8 || f.Bits == 16 || f.Bits == 24)
}

// ResamplePCM converts interleaved unsigned 8-bit or signed little-endian
// 16/24-bit PCM using Catmull-Rom interpolation. It averages stereo for
// mono output, drops extra channels and fills missing channels from the
// first input channel. It ignores a trailing partial frame and returns
// nil for unsupported formats or insufficient data.
func ResamplePCM(src []byte, srcFmt, dstFmt PCMFormat) []byte {
	if !srcFmt.valid() || !dstFmt.valid() {
		return nil
	}
	return convertPCM(src, srcFmt, dstFmt, math.MaxInt)
}

// convertPCM converts validated formats within the caller's byte budget.
func convertPCM(src []byte, from, to PCMFormat, limit int) []byte {
	n := len(src) / from.bytesPerFrame()
	if int64(n) > math.MaxInt64/int64(to.Rate) {
		return nil
	}
	frames := int64(n) * int64(to.Rate) / int64(from.Rate)
	if frames < 1 || frames > int64(limit/to.bytesPerFrame()) {
		return nil
	}

	out := make([]byte, int(frames)*to.bytesPerFrame())
	ratio := float64(from.Rate) / float64(to.Rate)
	stereoToMono := from.Channels == 2 && to.Channels == 1
	for i := range int(frames) {
		pos := float64(i) * ratio
		idx := min(int(pos), n-1)
		for ch := range to.Channels {
			v := from.sample(src, idx, ch, stereoToMono)
			if from.Rate != to.Rate {
				prev := from.sample(src, max(idx-1, 0), ch, stereoToMono)
				next := from.sample(src, min(idx+1, n-1), ch, stereoToMono)
				last := from.sample(src, min(idx+2, n-1), ch, stereoToMono)
				v = cubicInterp(prev, v, next, last, pos-float64(idx))
			}
			to.writeSample(out, i, ch, v)
		}
	}
	return out
}

// sample maps one destination channel to normalized source samples.
func (f PCMFormat) sample(data []byte, frame int, ch uint16, stereoToMono bool) float64 {
	if ch >= f.Channels {
		ch = 0
	}
	off := frame*f.bytesPerFrame() + int(ch)*int(f.Bits/8)
	v := f.readSample(data[off:])
	if stereoToMono {
		return (v + f.readSample(data[off+int(f.Bits/8):])) / 2
	}
	return v
}

// readSample normalizes the signed amplitude to [-1, 1). Flipping the
// sign bit and subtracting the bias decodes two's complement in an int.
func (f PCMFormat) readSample(data []byte) float64 {
	if f.Bits == 8 {
		return float64(int(data[0])-128) / 128
	}
	v := int(binary.LittleEndian.Uint16(data))
	if f.Bits == 24 {
		v |= int(data[2]) << 16
	}
	bias := 1 << (f.Bits - 1)
	return float64((v^bias)-bias) / float64(bias)
}

// writeSample scales the amplitude and clips any interpolation overshoot.
func (f PCMFormat) writeSample(data []byte, frame int, ch uint16, value float64) {
	bias := 1 << (f.Bits - 1)
	v := min(max(int(math.Round(value*float64(bias))), -bias), bias-1)
	if f.Bits == 8 {
		v += 128
	}
	width := int(f.Bits / 8)
	off := frame*f.bytesPerFrame() + int(ch)*width
	for i := range width {
		data[off+i] = byte(v & 0xff)
		v >>= 8
	}
}

// cubicInterp performs Catmull-Rom interpolation between p1 and p2.
// t is the fractional position [0,1).
func cubicInterp(p0, p1, p2, p3, t float64) float64 {
	t2 := t * t
	t3 := t2 * t
	return 0.5 * ((2 * p1) +
		(-p0+p2)*t +
		(2*p0-5*p1+4*p2-p3)*t2 +
		(-p0+3*p1-3*p2+p3)*t3)
}
