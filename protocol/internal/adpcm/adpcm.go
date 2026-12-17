// Package adpcm shares block validation and sample prediction between
// microphone capture and audio playback.
package adpcm

import (
	"encoding/binary"
	"math"
)

// WAVE format tags for the two supported ADPCM variants.
const (
	TagMS  = 0x0002
	TagIMA = 0x0011
)

// ValidFormat checks the compressed layout and resulting PCM byte rate.
func ValidFormat(tag, channels, align, bits uint16, rate uint32, extra []byte) bool {
	return bits == 4 && rate > 0 && uint64(rate)*uint64(channels)*2 <= math.MaxUint32 &&
		SamplesPerBlock(tag, int(align), int(channels), extra) > 0
}

// SamplesPerBlock returns the negotiated frame count, or zero if invalid.
// A missing count means the block is packed to capacity. An explicit
// smaller count leaves room for padding at the end of the block.
func SamplesPerBlock(tag uint16, align, channels int, extra []byte) int {
	if len(extra) == 0 {
		return capacity(tag, align, channels)
	}
	if len(extra) < 2 {
		return 0
	}
	frames := int(binary.LittleEndian.Uint16(extra))
	if !ValidBlock(tag, align, channels, frames) {
		return 0
	}
	return frames
}

// ValidBlock checks a frame count against the header and payload sizes.
func ValidBlock(tag uint16, align, channels, frames int) bool {
	return frames > 0 && (tag != TagMS || frames >= 2) && frames <= capacity(tag, align, channels)
}

// capacity counts header samples and complete groups of packed nibbles.
func capacity(tag uint16, align, channels int) int {
	if channels < 1 || channels > 2 || align <= 0 || align > math.MaxUint16 {
		return 0
	}
	switch {
	case tag == TagIMA && align >= 4*channels:
		if channels == 1 {
			return 1 + (align-4)*2
		}
		// Stereo stores eight frames as four bytes per channel.
		return 1 + (align-8)/8*8
	case tag == TagMS && align >= 7*channels:
		return 2 + (align-7*channels)*2/channels
	default:
		return 0
	}
}

// ReadSample reads a signed little-endian PCM sample.
func ReadSample(src []byte) int16 {
	v := binary.LittleEndian.Uint16(src)
	if v&0x8000 != 0 {
		return math.MinInt16 + int16(v&math.MaxInt16)
	}
	return int16(v & math.MaxInt16)
}

// PutSample writes the two's complement representation of a PCM sample.
func PutSample(dst []byte, sample int16) {
	binary.LittleEndian.PutUint16(dst, uint16(int32(sample)&math.MaxUint16))
}

// clamp saturates the predictor to the signed 16-bit PCM range.
func clamp(v int32) int16 {
	if v > math.MaxInt16 {
		return math.MaxInt16
	}
	if v < math.MinInt16 {
		return math.MinInt16
	}
	return int16(v)
}

// Steps maps each IMA index to its quantization step.
var Steps = [89]int16{
	7, 8, 9, 10, 11, 12, 13, 14,
	16, 17, 19, 21, 23, 25, 28, 31,
	34, 37, 41, 45, 50, 55, 60, 66,
	73, 80, 88, 97, 106, 117, 128, 141,
	155, 170, 187, 206, 226, 249, 274, 301,
	331, 364, 400, 440, 484, 532, 585, 643,
	707, 777, 854, 938, 1031, 1132, 1245, 1368,
	1503, 1652, 1816, 1996, 2195, 2414, 2655, 2919,
	3210, 3530, 3882, 4266, 4691, 5158, 5674, 6244,
	6867, 7551, 8301, 9126, 10033, 11030, 12124, 13327,
	14654, 16109, 17710, 19467, 21399, 23525, 25867, 28437,
	31266,
}

// IndexAdjust gives the IMA step index change for each nibble.
var IndexAdjust = [16]int8{
	-1, -1, -1, -1, 2, 4, 6, 8,
	-1, -1, -1, -1, 2, 4, 6, 8,
}

// Coefficients holds the seven standard MS-ADPCM predictor pairs.
var Coefficients = [7][2]int32{
	{256, 0},
	{512, -256},
	{0, 0},
	{192, 64},
	{240, 0},
	{460, -208},
	{392, -232},
}

// Adapt holds MS-ADPCM delta multipliers scaled by 256.
var Adapt = [16]int32{
	230, 230, 230, 230, 307, 409, 512, 614,
	768, 614, 512, 409, 307, 230, 230, 230,
}

// IMAOffset maps a channel's nibble pair to its byte in the payload.
func IMAOffset(pair, channel, channels int) int {
	if channels == 1 {
		return pair
	}
	return pair/4*8 + channel*4 + pair%4
}

// IMA tracks the predictor and quantization step for one channel.
type IMA struct {
	Predictor int16
	Index     int
}

// imaDeltas preserves IMA's separate rounding for each magnitude bit.
var imaDeltas = func() [89][16]int32 {
	var deltas [89][16]int32
	for i, step := range Steps {
		for code := range 8 {
			d := int32(step >> 3)
			for bit := range 3 {
				if code&(4>>bit) != 0 {
					d += int32(step >> bit)
				}
			}
			deltas[i][code] = d
			deltas[i][code+8] = -d
		}
	}
	return deltas
}()

// Decode advances an IMA channel by one four-bit code.
func (s *IMA) Decode(code byte) int16 {
	s.Predictor = clamp(int32(s.Predictor) + imaDeltas[s.Index][code])
	index := s.Index + int(IndexAdjust[code])
	s.Index = max(0, min(len(Steps)-1, index))
	return s.Predictor
}

// Encode quantizes a sample and follows the decoder's reconstructed state.
func (s *IMA) Encode(sample int16) byte {
	diff := int(sample) - int(s.Predictor)
	var code byte
	if diff < 0 {
		code = 8
		diff = -diff
	}
	step := int(Steps[s.Index])
	if diff >= step {
		code |= 4
		diff -= step
	}
	if diff >= step>>1 {
		code |= 2
		diff -= step >> 1
	}
	if diff >= step>>2 {
		code |= 1
	}
	s.Decode(code)
	return code
}

// MS tracks the two most recent samples of one MS-ADPCM channel.
type MS struct {
	Coeff [2]int32
	Delta int32
	Newer int16
	Older int16
}

// predict extrapolates the next sample from the previous two.
func (s *MS) predict() int32 {
	return (int32(s.Newer)*s.Coeff[0] + int32(s.Older)*s.Coeff[1]) >> 8
}

// advance reconstructs a sample and bounds the next quantization step.
func (s *MS) advance(prediction, diff int32, code byte) int16 {
	s.Older, s.Newer = s.Newer, clamp(prediction+diff*s.Delta)
	// The largest adaptation multiplier is 768. Keep the next product
	// representable even after a long run of maximum residuals.
	const maxDelta = math.MaxInt32 / 768
	s.Delta = max(16, min(maxDelta, s.Delta*Adapt[code]>>8))
	return s.Newer
}

// Decode sign-extends the four-bit residual and updates the predictor.
func (s *MS) Decode(code byte) int16 {
	return s.advance(s.predict(), int32(code^8)-8, code)
}

// Encode chooses the nearest residual towards zero in the range -8 to 7.
func (s *MS) Encode(sample int16) byte {
	prediction := s.predict()
	diff := max(-8, min(7, (int32(sample)-prediction)/s.Delta))
	code := byte(diff & 15)
	s.advance(prediction, diff, code)
	return code
}
