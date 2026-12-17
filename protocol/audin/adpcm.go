package audin

import (
	"encoding/binary"
	"math"
	"slices"

	"github.com/frostedpinecone/gopher-rdp/protocol/internal/adpcm"
)

// IMAEncState carries the step size between blocks of the same stream.
type IMAEncState struct {
	stepIndex [2]byte
}

// EncodeIMAADPCM encodes one block of interleaved signed PCM samples.
// A nil state starts at the smallest step. Short input is zero-padded.
// The returned slice reuses dst when possible.
func EncodeIMAADPCM(samples []int16, channels, samplesPerBlock int, dst []byte, state *IMAEncState) []byte {
	if samplesPerBlock < 1 || samplesPerBlock > 1+2*(math.MaxUint16-4) {
		return dst[:0]
	}
	size := 4 + samplesPerBlock/2
	if channels == 2 {
		size = 8 + (samplesPerBlock-1+7)/8*8
	}
	if !adpcm.ValidBlock(adpcm.TagIMA, size, channels, samplesPerBlock) {
		return dst[:0]
	}
	dst = slices.Grow(dst[:0], size)[:size]
	clear(dst)
	if state == nil {
		state = &IMAEncState{}
	}
	for ch := range channels {
		enc := adpcm.IMA{Predictor: sampleAt(samples, ch), Index: int(state.stepIndex[ch])}
		adpcm.PutSample(dst[4*ch:], enc.Predictor)
		dst[4*ch+2] = state.stepIndex[ch]
		data := dst[4*channels:]
		for frame := 1; frame < samplesPerBlock; frame += 2 {
			i := frame*channels + ch
			pair := enc.Encode(sampleAt(samples, i))
			if frame+1 < samplesPerBlock {
				pair |= enc.Encode(sampleAt(samples, i+channels)) << 4
			}
			data[adpcm.IMAOffset(frame/2, ch, channels)] = pair
		}
		state.stepIndex[ch] = byte(enc.Index & math.MaxUint8)
	}
	return dst
}

// sampleAt supplies silence beyond the end of a short input block.
func sampleAt(samples []int16, i int) int16 {
	if i >= len(samples) {
		return 0
	}
	return samples[i]
}

// chooseMSCoefficient picks the best coefficient pair index (0..6) for
// a block of interleaved int16 samples on one channel.
func chooseMSCoefficient(samples []int16, offset int, stride int, count int) byte {
	if count < 3 {
		return 0
	}

	var bestIdx byte
	bestErr := int64(1<<62 - 1)

	for ci := range byte(len(adpcm.Coefficients)) {
		c0, c1 := adpcm.Coefficients[ci][0], adpcm.Coefficients[ci][1]
		var totalErr int64
		for i := 2; i < count && i < 10; i++ {
			predicted := (int64(samples[offset+(i-1)*stride])*int64(c0) + int64(samples[offset+(i-2)*stride])*int64(c1)) >> 8
			diff := int64(samples[offset+i*stride]) - predicted
			totalErr += diff * diff
			if totalErr >= bestErr {
				break
			}
		}
		if totalErr < bestErr {
			bestErr = totalErr
			bestIdx = ci
		}
	}
	return bestIdx
}

// computeInitialDelta returns a reasonable starting delta for MS-ADPCM encoding
// by looking at sample magnitudes.
func computeInitialDelta(samples []int16, offset int, stride int, count int) int32 {
	if count < 2 {
		return 16
	}
	var maxDiff int32
	for i := 1; i < count && i < 32; i++ {
		d := int32(samples[offset+i*stride]) - int32(samples[offset+(i-1)*stride])
		if d < 0 {
			d = -d
		}
		if d > maxDiff {
			maxDiff = d
		}
	}
	// delta ≈ maxDiff / 4, but at least 16.
	return max(maxDiff/4, 16)
}

// encodeMSADPCM encodes one block with the negotiated padding.
func encodeMSADPCM(samples []int16, channels, samplesPerBlock, blockAlign int, dst []byte) []byte {
	if !adpcm.ValidBlock(adpcm.TagMS, blockAlign, channels, samplesPerBlock) {
		return dst[:0]
	}
	dst = slices.Grow(dst[:0], blockAlign)[:blockAlign]
	clear(dst)
	var enc [2]adpcm.MS
	count := min(len(samples)/channels, samplesPerBlock)
	for ch := range channels {
		ci := chooseMSCoefficient(samples, ch, channels, count)
		delta := computeInitialDelta(samples, ch, channels, count)
		older := sampleAt(samples, ch)
		newer := older
		if count > 1 {
			newer = samples[channels+ch]
		}
		enc[ch] = adpcm.MS{Coeff: adpcm.Coefficients[ci], Delta: delta, Newer: newer, Older: older}
		dst[ch] = ci
		binary.LittleEndian.PutUint16(dst[channels+2*ch:], uint16(delta&math.MaxInt16))
		adpcm.PutSample(dst[3*channels+2*ch:], newer)
		adpcm.PutSample(dst[5*channels+2*ch:], older)
	}

	// Pack high nibble first. Stereo pairs left and right in one byte.
	data := dst[7*channels:]
	for i := range (samplesPerBlock - 2) * channels {
		code := enc[i%channels].Encode(sampleAt(samples, 2*channels+i))
		if i%2 == 0 {
			data[i/2] = code << 4
		} else {
			data[i/2] |= code
		}
	}
	return dst
}
