// Package bulk reads MSB-first fields shared by RDP bulk compression codecs.
package bulk

import (
	"encoding/binary"
	"math"
	"math/bits"
)

// Reader tracks the next bit and the end of the meaningful input.
type Reader struct {
	src      []byte
	pos, end int
}

// NewReader excludes the unused low bits of the final byte. Reject lengths
// that cannot be represented in bits on the current architecture.
func NewReader(src []byte, padding byte) (Reader, bool) {
	if padding > 7 || len(src) > math.MaxInt/8 || (len(src) == 0 && padding != 0) {
		return Reader{}, false
	}
	return Reader{src: src, end: len(src)*8 - int(padding)}, true
}

// Remaining returns the number of bits before the end padding.
func (r *Reader) Remaining() int {
	return r.end - r.pos
}

// Peek places the next bits in the high end of a word. Fields can cross
// byte boundaries. Callers must check [Reader.Advance] before using them.
func (r *Reader) Peek() uint32 {
	src := r.src[r.pos/8:]
	shift := r.pos % 8
	if len(src) >= 8 {
		return uint32(binary.BigEndian.Uint64(src) << shift >> 32)
	}
	var tail [8]byte
	copy(tail[:], src)
	return uint32(binary.BigEndian.Uint64(tail[:]) << shift >> 32)
}

// Advance consumes n bits only if the entire field is available.
func (r *Reader) Advance(n int) bool {
	if n < 0 || n > r.Remaining() {
		return false
	}
	r.pos += n
	return true
}

// MatchLength reads the MPPC and ZGFX length code. A zero bit means three
// bytes. Otherwise a prefix of k-1 ones and a zero precedes k low bits of
// the length. The largest supported length is 65535.
func (r *Reader) MatchLength() (int, bool) {
	word := r.Peek()
	k := bits.LeadingZeros32(^word) + 1
	if k == 1 {
		return 3, r.Advance(1)
	}
	if k > 15 || !r.Advance(2*k) {
		return 0, false
	}
	return 1<<k | int(word<<k>>(32-k)), true
}

// AlignedBytes skips to the next byte boundary and consumes a raw run.
// A truncated run leaves the reader unchanged.
func (r *Reader) AlignedBytes(n int) ([]byte, bool) {
	skip := -r.pos & 7
	if n < 0 || skip > r.Remaining() || n > (r.Remaining()-skip)/8 {
		return nil, false
	}
	start := (r.pos + skip) / 8
	r.pos = (start + n) * 8
	return r.src[start : start+n], true
}
