// Package zgfx decompresses RDP 8.0 bulk data (MS-RDPEGFX 3.1.9.1).
package zgfx

import (
	"context"
	"encoding/binary"
	"log/slog"
	"slices"

	"github.com/frostedpinecone/gopher-rdp/protocol/internal/bulk"
)

// historySize is the maximum RDP 8.0 match distance.
const historySize = 2_500_000

// maxSegmentSize bounds one decoded segment (MS-RDPEGFX 3.1.9.1.2).
const maxSegmentSize = 65535

// maxDecompressedSize caps the combined output of one graphics message.
const maxDecompressedSize = 64 << 20

// Decompressor keeps a circular history across segments and messages.
type Decompressor struct {
	history    [historySize]byte
	historyIdx int
	needsReset bool
	log        *slog.Logger
}

// Reset clears the history for a new compression stream. Only reset when
// the sender also starts with an empty history, such as on a new channel.
func (d *Decompressor) Reset() {
	clear(d.history[:])
	d.historyIdx = 0
	d.needsReset = false
}

// SetLogger sets the logger for debug output.
func (d *Decompressor) SetLogger(log *slog.Logger) { d.log = log }

// Decompress expands one RDP_SEGMENTED_DATA message, reusing dst's storage.
// On error, discard the possibly partial output. Further calls fail until
// [Decompressor.Reset] because a later match could refer to rejected data.
func (d *Decompressor) Decompress(dst, src []byte) ([]byte, error) {
	dst = dst[:0]
	if d.needsReset {
		return dst, errNeedsReset
	}

	var err error
	switch {
	case len(src) == 0:
		err = errShortInput
	case src[0] == 0xe0:
		if d.log != nil {
			d.log.LogAttrs(context.Background(), slog.LevelDebug, "zgfx decompress single", slog.Int("srcLen", len(src)))
		}
		dst, err = d.decompressSegment(dst, src[1:], maxSegmentSize)
	case src[0] == 0xe1:
		dst, err = d.multipart(dst, src)
	default:
		err = errBadDescriptor
	}
	d.needsReset = err != nil
	return dst, err
}

// multipart checks the envelope, limiting growth to actual output.
// Each length includes the segment header but excludes the length itself.
func (d *Decompressor) multipart(dst, src []byte) ([]byte, error) {
	if len(src) < 7 {
		return dst, errShortInput
	}
	count := int(binary.LittleEndian.Uint16(src[1:]))
	size := binary.LittleEndian.Uint32(src[3:])
	if count == 0 || count > (len(src)-7)/5 || size > maxDecompressedSize {
		return dst, errOutputSize
	}
	if d.log != nil {
		d.log.LogAttrs(context.Background(), slog.LevelDebug, "zgfx decompress multi",
			slog.Int("segments", count), slog.Int("uncompSize", int(size)), slog.Int("srcLen", len(src)))
	}
	src = src[7:]
	for range count {
		if len(src) < 4 {
			return dst, errTruncated
		}
		n := binary.LittleEndian.Uint32(src)
		src = src[4:]
		if uint64(n) > uint64(len(src)) {
			return dst, errTruncated
		}
		var err error
		limit := min(len(dst)+maxSegmentSize, int(size))
		dst, err = d.decompressSegment(dst, src[:n], limit)
		if err != nil {
			return dst, err
		}
		src = src[n:]
	}
	if len(dst) != int(size) || len(src) != 0 {
		return dst, errOutputSize
	}
	return dst, nil
}

// decompressSegment appends a segment without exceeding the caller's
// cumulative byte limit. The final compressed byte counts padding bits.
func (d *Decompressor) decompressSegment(dst, seg []byte, limit int) ([]byte, error) {
	if len(seg) == 0 {
		return dst, errShortInput
	}
	// Each segment names the RDP 8.0 package (MS-RDPEGFX 2.2.5.3).
	if seg[0]&0x0f != 4 {
		return dst, errBadPackage
	}
	if seg[0]&0x20 == 0 {
		if len(seg)-1 > limit-len(dst) {
			return dst, errOutputSize
		}
		d.historyWrite(seg[1:])
		return append(dst, seg[1:]...), nil
	}
	if len(seg) < 2 {
		return dst, errShortInput
	}
	last := len(seg) - 1
	r, ok := bulk.NewReader(seg[1:last], seg[last])
	if !ok {
		return dst, errBadPadding
	}
	for r.Remaining() > 0 {
		var err error
		dst, err = d.decodeToken(dst, &r, limit-len(dst))
		if err != nil {
			return dst, err
		}
	}
	return dst, nil
}

// decodeToken expands one literal, byte-aligned raw run or history match.
func (d *Decompressor) decodeToken(dst []byte, r *bulk.Reader, remaining int) ([]byte, error) {
	token := prefixLookup[r.Peek()>>23]
	if token.prefixBits == 0 {
		return dst, errBadToken
	}
	if !r.Advance(int(token.prefixBits)) {
		return dst, errBitsExhausted
	}
	value := token.valueBase
	if token.valueBits != 0 {
		extra := r.Peek() >> (32 - token.valueBits)
		if !r.Advance(int(token.valueBits)) {
			return dst, errBitsExhausted
		}
		value += extra
	}

	switch {
	case token.tokenType == 0:
		if remaining == 0 {
			return dst, errOutputSize
		}
		// Literal tokens encode either a fixed byte or eight extra bits.
		b := byte(value & 0xff)
		d.history[d.historyIdx] = b
		d.historyIdx = (d.historyIdx + 1) % historySize
		return append(dst, b), nil
	case value == 0:
		return d.rawRun(dst, r, remaining)
	case value > historySize:
		return dst, errBadDistance
	default:
		n, ok := r.MatchLength()
		if !ok {
			return dst, errBadLength
		}
		if n > remaining {
			return dst, errOutputSize
		}
		return d.match(dst, int(value), n), nil
	}
}

// rawRun reads a 15-bit byte count followed by byte-aligned data.
func (d *Decompressor) rawRun(dst []byte, r *bulk.Reader, remaining int) ([]byte, error) {
	n := int(r.Peek() >> 17)
	if !r.Advance(15) {
		return dst, errBitsExhausted
	}
	if n > remaining {
		return dst, errOutputSize
	}
	data, ok := r.AlignedBytes(n)
	if !ok {
		return dst, errBitsExhausted
	}
	d.historyWrite(data)
	return append(dst, data...), nil
}

// match expands a history reference before recording the new bytes.
func (d *Decompressor) match(dst []byte, distance, n int) []byte {
	dst = slices.Grow(dst, n)
	out := dst[len(dst) : len(dst)+n]
	bulk.CopyMatch(out, d.history[:], d.historyIdx, distance)
	d.historyWrite(out)
	return dst[:len(dst)+n]
}

// historyWrite adds at most one segment to the history ring.
func (d *Decompressor) historyWrite(data []byte) {
	n := copy(d.history[d.historyIdx:], data)
	copy(d.history[:], data[n:])
	d.historyIdx = (d.historyIdx + len(data)) % historySize
}

// zgfxToken describes a prefix and the field immediately after it.
type zgfxToken struct {
	code       uint16
	prefixBits uint8
	tokenType  uint8 // 0 for literal, 1 for match
	valueBase  uint32
	valueBits  uint8
}

// tokenTable lists the RDP 8.0 literal and distance codes. The final two
// fields specify the base value and the number of additional bits.
var tokenTable = [...]zgfxToken{
	{0b0, 1, 0, 0x00, 8},
	{0b10001, 5, 1, 0, 5},
	{0b10010, 5, 1, 32, 7},
	{0b10011, 5, 1, 160, 9},
	{0b10100, 5, 1, 672, 10},
	{0b10101, 5, 1, 1696, 12},
	{0b11000, 5, 0, 0x00, 0},
	{0b11001, 5, 0, 0x01, 0},
	{0b101100, 6, 1, 5792, 14},
	{0b101101, 6, 1, 22176, 15},
	{0b110100, 6, 0, 0x02, 0},
	{0b110101, 6, 0, 0x03, 0},
	{0b110110, 6, 0, 0xFF, 0},
	{0b1011100, 7, 1, 54944, 18},
	{0b1011101, 7, 1, 317088, 20},
	{0b1101110, 7, 0, 0x04, 0},
	{0b1101111, 7, 0, 0x05, 0},
	{0b1110000, 7, 0, 0x06, 0},
	{0b1110001, 7, 0, 0x07, 0},
	{0b1110010, 7, 0, 0x08, 0},
	{0b1110011, 7, 0, 0x09, 0},
	{0b1110100, 7, 0, 0x0A, 0},
	{0b1110101, 7, 0, 0x0B, 0},
	{0b1110110, 7, 0, 0x3A, 0},
	{0b1110111, 7, 0, 0x3B, 0},
	{0b1111000, 7, 0, 0x3C, 0},
	{0b1111001, 7, 0, 0x3D, 0},
	{0b1111010, 7, 0, 0x3E, 0},
	{0b1111011, 7, 0, 0x3F, 0},
	{0b1111100, 7, 0, 0x40, 0},
	{0b1111101, 7, 0, 0x80, 0},
	{0b10111100, 8, 1, 1365664, 20},
	{0b10111101, 8, 1, 2414240, 21},
	{0b11111100, 8, 0, 0x0C, 0},
	{0b11111101, 8, 0, 0x38, 0},
	{0b11111110, 8, 0, 0x39, 0},
	{0b11111111, 8, 0, 0x66, 0},
	{0b101111100, 9, 1, 4511392, 22},
	{0b101111101, 9, 1, 8705696, 23},
	{0b101111110, 9, 1, 17094304, 24},
}

// prefixLookup is a 512-entry table for O(1) Huffman prefix lookup.
// Indexed by the first 9 bits of the stream (MSB-first, left-justified).
var prefixLookup [512]zgfxToken

// init fills all nine-bit lookahead values for each prefix.
func init() {
	for _, tk := range tokenTable {
		padBits := 9 - int(tk.prefixBits)
		base := int(tk.code) << padBits
		count := 1 << padBits
		for j := range count {
			prefixLookup[base+j] = tk
		}
	}
}

// Error sentinels
var (
	errShortInput    = zgfxError("zgfx: input too short")
	errTruncated     = zgfxError("zgfx: truncated data")
	errBadDescriptor = zgfxError("zgfx: invalid descriptor byte")
	errBadPackage    = zgfxError("zgfx: expected RDP 8.0 compression")
	errNeedsReset    = zgfxError("zgfx: waiting for a new compression stream")
	errBitsExhausted = zgfxError("zgfx: bits exhausted")
	errBadToken      = zgfxError("zgfx: invalid Huffman token")
	errBadPadding    = zgfxError("zgfx: invalid segment padding")
	errBadLength     = zgfxError("zgfx: invalid match length")
	errBadDistance   = zgfxError("zgfx: match distance exceeds history")
	errOutputSize    = zgfxError("zgfx: invalid or excessive decompressed size")
)

// zgfxError is a comparable decoder error.
type zgfxError string

// Error describes the failed ZGFX operation.
func (e zgfxError) Error() string { return string(e) }
