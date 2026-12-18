// Package rfx implements the RemoteFX Progressive graphics codec.
package rfx

import (
	"math"
	"math/bits"
)

// rlgrMode controls whether a Golomb-Rice code represents one or two values.
type rlgrMode int

const (
	// rlgr1 encodes individual coefficients.
	rlgr1 rlgrMode = 1
	// rlgr3 splits a sum into two coefficients.
	rlgr3 rlgrMode = 3
	// lsgr is the number of fractional bits in each adaptive parameter.
	lsgr = 3
	// kpmax limits the Rice and run-length parameters to ten whole bits.
	kpmax = 80
)

// bitReader holds the next bits at the high end of acc. The unused low
// bits are zero. Tile component lengths are 16-bit byte counts.
type bitReader struct {
	data []byte
	pos  int
	bits int
	acc  uint64
}

// remaining counts bits in the accumulator and unread bytes.
func (r *bitReader) remaining() int {
	return (len(r.data)-r.pos)*8 + r.bits
}

// refill loads as many whole bytes as fit in the accumulator.
func (r *bitReader) refill() {
	for r.bits <= 56 && r.pos < len(r.data) {
		r.acc |= uint64(r.data[r.pos]) << (56 - r.bits)
		r.pos++
		r.bits += 8
	}
}

// readBits reads up to 30 bits, padding incomplete upgrade fields with
// zeroes. RLGR checks that the full field is present before reading it.
func (r *bitReader) readBits(n int) int {
	if n == 0 {
		return 0
	}
	if r.bits < n {
		r.refill()
	}
	value := int(r.acc >> (64 - n) & math.MaxInt32)
	r.acc <<= n
	r.bits = max(0, r.bits-n)
	return value
}

// unary counts equal bits and consumes the opposite terminator. Invert
// the accumulator with an all-ones mask to count leading ones.
func (r *bitReader) unary(mask uint64) (int, bool) {
	count := 0
	for {
		if r.bits == 0 {
			r.refill()
			if r.bits == 0 {
				return count, false
			}
		}
		n := bits.LeadingZeros64(r.acc ^ mask)
		if n < r.bits {
			r.acc <<= n + 1
			r.bits -= n + 1
			return count + n, true
		}
		count += r.bits
		r.bits, r.acc = 0, 0
	}
}

// rlgrState adapts the run length and Rice divisor independently.
type rlgrState struct {
	reader  bitReader
	kp, krp int
}

// rice reads a unary quotient and its remainder, then adapts the divisor.
func (s *rlgrState) rice() (int, bool) {
	q, ok := s.reader.unary(math.MaxUint64)
	kr := s.krp >> lsgr
	if !ok || s.reader.remaining() < kr || q > (2*math.MaxUint16)>>kr {
		return 0, false
	}
	code := q<<kr | s.reader.readBits(kr)
	switch q {
	case 0:
		s.krp = max(0, s.krp-2)
	case 1:
		// The divisor stays unchanged.
	default:
		s.krp = min(kpmax, s.krp+q)
	}
	return code, true
}

// run reads a zero run and a signed nonzero coefficient. A run that
// fills the output needs no following value.
func (s *rlgrState) run(dst []int16) int {
	zeros, ok := s.reader.unary(0)
	if !ok {
		return len(dst)
	}
	n := 0
	for range zeros {
		n += 1 << (s.kp >> lsgr)
		if n >= len(dst) {
			return len(dst)
		}
		s.kp = min(kpmax, s.kp+4)
	}
	k := s.kp >> lsgr
	if s.reader.remaining() < k+1 {
		return len(dst)
	}
	n += s.reader.readBits(k)
	if n >= len(dst) {
		return len(dst)
	}
	sign := s.reader.readBits(1)
	code, ok := s.rice()
	if !ok {
		return len(dst)
	}
	value := code + 1
	if sign != 0 {
		value = -value
	}
	if value < math.MinInt16 || value > math.MaxInt16 {
		return len(dst)
	}
	dst[n] = int16(value)
	s.kp = max(0, s.kp-6)
	return n + 1
}

// signedCode maps the interleaved unsigned codes to 0, -1, 1, -2, 2, ...
func signedCode(code int) int16 {
	value := int16((code >> 1) & math.MaxInt16)
	if code&1 != 0 {
		return ^value
	}
	return value
}

// pair splits a Rice sum using its bit length, even when only one output
// slot remains. Mixed pairs leave the run parameter unchanged.
func (s *rlgrState) pair(dst []int16, sum int) int {
	width := bits.Len(uint(sum))
	if s.reader.remaining() < width {
		return len(dst)
	}
	a := s.reader.readBits(width)
	b := sum - a
	if a > math.MaxUint16 || b < 0 || b > math.MaxUint16 {
		return len(dst)
	}
	if sum == 0 {
		s.kp = min(kpmax, s.kp+6)
	} else if a != 0 && b != 0 {
		s.kp = max(0, s.kp-6)
	}
	dst[0] = signedCode(a)
	if len(dst) == 1 {
		return 1
	}
	dst[1] = signedCode(b)
	return 2
}

// rlgrDecode expands a component into dst. The zeroed tail represents
// trailing runs and prevents an incomplete code from reusing old pixels.
func rlgrDecode(dst []int16, data []byte, mode rlgrMode) []int16 {
	clear(dst)
	s := rlgrState{reader: bitReader{data: data}, kp: 1 << lsgr, krp: 1 << lsgr}
	for i := 0; i < len(dst) && s.reader.remaining() > 0; {
		if s.kp>>lsgr != 0 {
			i += s.run(dst[i:])
			continue
		}
		code, ok := s.rice()
		if !ok {
			break
		}
		if mode == rlgr3 {
			i += s.pair(dst[i:], code)
			continue
		}
		if code > math.MaxUint16 {
			break
		}
		if code == 0 {
			s.kp = min(kpmax, s.kp+3)
		} else {
			s.kp = max(0, s.kp-3)
		}
		dst[i] = signedCode(code)
		i++
	}
	return dst
}
