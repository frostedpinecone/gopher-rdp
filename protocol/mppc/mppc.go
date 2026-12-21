// Package mppc decompresses RDP 4.0 and 5.0 bulk data (MS-RDPBCGR 3.1.8.4).
package mppc

import (
	"encoding/binary"
	"errors"
	"slices"

	"github.com/frostedpinecone/gopher-rdp/protocol/internal/bulk"
)

// Compression types in the low nibble of compressedType.
const (
	// TypeRDP4 uses an 8 KiB history.
	TypeRDP4 = 0x00
	// TypeRDP5 uses a 64 KiB history.
	TypeRDP5 = 0x01
	// TypeRDP6 identifies unsupported RDP 6.0 compression.
	TypeRDP6 = 0x02
	// TypeRDP61 identifies unsupported RDP 6.1 compression.
	TypeRDP61 = 0x03
)

// Compression flags in the compressionFlags or compressedType byte.
const (
	// FlagBig selects RDP 5.0 offsets and the larger history.
	FlagBig = TypeRDP5
	// FlagCompressed indicates a compressed payload.
	FlagCompressed = 0x20
	// FlagReset moves the history cursor back to the start.
	FlagReset = 0x40
	// FlagFlush clears the history and resets the cursor.
	FlagFlush = 0x80
)

// dictSize is the largest MPPC history window.
const dictSize = 64 << 10

// errDecompress indicates invalid MPPC data or a history overflow.
var errDecompress = errors.New("mppc: decompression error")

// errNeedsFlush indicates that the peer's history is no longer known.
var errNeedsFlush = errors.New("mppc: waiting for a history flush")

// Decompressor maintains one MPPC history across successive packets.
type Decompressor struct {
	hist       [dictSize]byte
	off        int
	needsFlush bool
}

// Invalidate suspends compressed decoding after a lost packet. Raw packets
// can still be delivered. A cursor reset alone retains the old dictionary.
func (d *Decompressor) Invalidate() {
	d.needsFlush = true
}

// Decompress expands one MPPC packet according to its compression flags.
// An uncompressed payload is returned unchanged. Compressed output is a
// separate slice that remains valid after subsequent calls. After an error,
// compressed packets are rejected until a raw or compressed packet carries
// [FlagFlush].
func (d *Decompressor) Decompress(data []byte, ctype byte) ([]byte, error) {
	if ctype&FlagFlush != 0 {
		clear(d.hist[:])
		d.needsFlush = false
	}
	if ctype&(FlagReset|FlagFlush) != 0 {
		d.off = 0
	}
	if ctype&FlagCompressed == 0 {
		return data, nil
	}
	if d.needsFlush {
		return nil, errNeedsFlush
	}
	if ctype&0x0f > TypeRDP5 {
		d.Invalidate()
		return nil, errDecompress
	}
	if len(data) == 0 {
		return nil, nil
	}

	window := d.hist[:]
	if ctype&FlagBig == 0 {
		window = window[:8<<10]
	}
	if d.off > len(window) {
		d.Invalidate()
		return nil, errDecompress
	}
	start := d.off
	end, ok := decode(window, start, data)
	if !ok {
		// In-place decoding may have already overwritten earlier bytes.
		d.Invalidate()
		return nil, errDecompress
	}
	d.off = end
	return slices.Clone(window[start:end]), nil
}

// literalPrefix counts byte-aligned low literals up to the first high bit.
func literalPrefix(data []byte) int {
	n := 0
	for len(data)-n >= 8 && binary.LittleEndian.Uint64(data[n:])&0x8080808080808080 == 0 {
		n += 8
	}
	for n < len(data) && data[n] < 0x80 {
		n++
	}
	return n
}

// decode appends literals and matches without wrapping the write cursor.
// At most seven zero padding bits may follow the final token.
func decode(window []byte, pos int, data []byte) (int, bool) {
	// Leading low literals are already byte-aligned.
	n := literalPrefix(data[:min(len(data), len(window)-pos)])
	pos += copy(window[pos:], data[:n])
	r, ok := bulk.NewReader(data[n:], 0)
	if !ok {
		return 0, false
	}
	for r.Remaining() >= 8 {
		if pos >= len(window) {
			return 0, false
		}
		word := r.Peek()
		switch {
		case word>>31 == 0:
			window[pos] = byte(word >> 24)
			pos++
			r.Advance(8)
		case word>>30 == 2:
			if !r.Advance(9) {
				return 0, false
			}
			window[pos] = 0x80 | byte(word>>23&0x7f)
			pos++
		default:
			count, valid := copyMatch(window, pos, &r, word)
			if !valid {
				return 0, false
			}
			pos += count
		}
	}
	return pos, r.Remaining() == 0 || r.Peek() == 0
}

// copyMatch reads an offset and a length. Source bytes wrap inside the
// chosen dictionary, including matches that refer to their own output.
func copyMatch(window []byte, pos int, r *bulk.Reader, word uint32) (int, bool) {
	prefix, width, base := offsetCode(word, len(window) == dictSize)
	distance := base + int(word<<prefix>>(32-width))
	if distance >= len(window) || !r.Advance(prefix+width) {
		return 0, false
	}
	count, ok := r.MatchLength()
	if !ok || count >= len(window) || count > len(window)-pos {
		return 0, false
	}
	bulk.CopyMatch(window[pos:pos+count], window, pos, distance)
	return count, true
}

// offsetCode returns the prefix width, suffix width and offset bias.
// RDP 5.0 adds a fourth distance range (MS-RDPBCGR 3.1.8.4.2.2.1).
func offsetCode(word uint32, big bool) (int, int, int) {
	if big {
		switch {
		case word>>27 == 0b11111:
			return 5, 6, 0
		case word>>27 == 0b11110:
			return 5, 8, 64
		case word>>28 == 0b1110:
			return 4, 11, 320
		default:
			return 3, 16, 2368
		}
	}
	switch word >> 28 {
	case 0b1111:
		return 4, 6, 0
	case 0b1110:
		return 4, 8, 64
	default:
		return 3, 13, 320
	}
}
