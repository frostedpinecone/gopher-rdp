package orders

import (
	"encoding/binary"
	"fmt"
)

// DecodeOrders calls fn for each complete primary or secondary order.
// Start a new session with [InitialState]. A malformed order stops the
// batch and leaves the last complete order's fields available for reuse.
func DecodeOrders(state *DecoderState, data []byte, numOrders int, fn OrderCallback) {
	state.DebugBailReason = ""
	var ord Order
	for i := range numOrders {
		if len(data) == 0 {
			state.DebugBailReason = "missing order control flags"
			return
		}
		control := data[0]
		data = data[1:]
		var ok bool
		switch control & (TSStandard | TSSecondary) {
		case TSStandard:
			data, ok = decodePrimary(data, control, state, &ord)
		case TSStandard | TSSecondary:
			data, ok = decodeSecondary(data, &ord)
		case TSSecondary:
			data, ok = skipAlternate(data, control>>2)
			if ok {
				continue
			}
		}
		if !ok {
			state.DebugBailReason = fmt.Sprintf("invalid or unsupported order %d (control %#x)", i, control)
			return
		}
		fn(state, &ord)
	}
}

// skipAlternate consumes frame markers and switches to the main screen.
// Alternate orders have no common size field. Stop at an unsupported
// type or surface instead of interpreting its payload as more orders.
func skipAlternate(data []byte, kind byte) ([]byte, bool) {
	switch kind {
	case 0x00: // Switch Surface
		if len(data) >= 2 && binary.LittleEndian.Uint16(data) == 0xffff {
			return data[2:], true
		}
	case 0x0d: // Frame Marker
		if len(data) >= 4 {
			return data[4:], true
		}
	}
	return nil, false
}

// decodeSecondary adjusts the signed wire length by 13 bytes. The
// control byte and five remaining header bytes are part of that total.
func decodeSecondary(data []byte, ord *Order) ([]byte, bool) {
	if len(data) < 5 {
		return nil, false
	}
	n := int(signed16(data)) + 7
	if n < 0 || n > len(data)-5 {
		return nil, false
	}
	*ord = Order{
		IsSecondary: true, SecondaryType: data[4],
		ExtraFlags: binary.LittleEndian.Uint16(data[2:]),
		SecData:    data[5 : 5+n : 5+n],
	}
	return data[5+n:], true
}

// decodePrimary keeps the type and clipping bounds local until the
// order-specific reader has consumed every field selected by the flags.
func decodePrimary(data []byte, control byte, state *DecoderState, ord *Order) ([]byte, bool) {
	kind := state.LastOrderType
	if control&TSTypeChange != 0 {
		if len(data) == 0 {
			return nil, false
		}
		kind, data = data[0], data[1:]
	}
	if int(kind) >= len(orderFieldCount) || orderFieldCount[kind] == 0 {
		return nil, false
	}
	// The encoding reserves one additional flag bit. Mem3Blt therefore
	// uses three bytes for its 16 fields, before trailing zero removal.
	count := orderFieldCount[kind]
	n := int(count)/8 + 1 - int(control>>6)
	if n < 0 || n > len(data) {
		return nil, false
	}
	var flags uint32
	for i, v := range data[:n] {
		flags |= uint32(v) << (8 * i)
	}
	if flags>>count != 0 {
		return nil, false
	}
	bounds := state.Bounds
	r := fieldReader{data: data[n:], flags: flags, delta: control&TSDeltaCoordinates != 0}
	if control&(TSBounds|TSZeroBoundsDelta) == TSBounds {
		r.bounds(&bounds)
		if r.failed {
			return nil, false
		}
	}
	r.primary(kind, state)
	if r.failed {
		return nil, false
	}
	state.LastOrderType, state.Bounds = kind, bounds
	*ord = Order{Type: kind, FieldFlags: flags, HasBounds: control&TSBounds != 0}
	return r.data, true
}

// fieldReader consumes one presence bit per field, in wire order.
// Omitted fields keep their saved values. A short read invalidates the
// entire order and prevents subsequent reads from consuming more bytes.
type fieldReader struct {
	data   []byte
	flags  uint32
	delta  bool
	failed bool
}

// take limits the returned view to the bytes consumed.
func (r *fieldReader) take(n int) []byte {
	if len(r.data) < n {
		r.failed = true
		r.data = nil
		return nil
	}
	data := r.data[:n]
	r.data = r.data[n:]
	return data
}

// field consumes the low flag bit and reads only present fields.
func (r *fieldReader) field(size int) []byte {
	present := r.flags&1 != 0
	r.flags >>= 1
	if !present {
		return nil
	}
	return r.take(size)
}

// signedDelta sign-extends the low eight bits of a coordinate delta.
func signedDelta(v byte) int16 {
	return int16(v) << 8 >> 8
}

// bounds reads absolute and relative edges independently of the order's
// coordinate mode. A delta takes precedence if both bits select an edge.
func (r *fieldReader) bounds(b *Bounds) {
	header := r.take(1)
	if header == nil {
		return
	}
	for i, edge := range [...]*int16{&b.Left, &b.Top, &b.Right, &b.Bottom} {
		switch {
		case header[0]&(0x10<<i) != 0:
			if p := r.take(1); p != nil {
				*edge += signedDelta(p[0])
			}
		case header[0]&(1<<i) != 0:
			if p := r.take(2); p != nil {
				*edge = signed16(p)
			}
		}
	}
}

// u8 reads an unsigned byte field.
func (r *fieldReader) u8(dst *uint8) {
	if p := r.field(1); p != nil {
		*dst = p[0]
	}
}

// u16 reads an unsigned little-endian word.
func (r *fieldReader) u16(dst *uint16) {
	if p := r.field(2); p != nil {
		*dst = binary.LittleEndian.Uint16(p)
	}
}

// coord reads an absolute word or adds a signed delta to a saved value.
func (r *fieldReader) coord(dst *int16) {
	if r.delta {
		if p := r.field(1); p != nil {
			*dst += signedDelta(p[0])
		}
	} else if p := r.field(2); p != nil {
		*dst = signed16(p)
	}
}

// color reads a three-byte order color, low byte first.
func (r *fieldReader) color(dst *uint32) {
	if p := r.field(3); p != nil {
		*dst = uint32(p[0]) | uint32(p[1])<<8 | uint32(p[2])<<16
	}
}

// variable copies the counted glyph or delta list into persistent state.
func (r *fieldReader) variable(dst *[256]byte, size *uint8) {
	if p := r.field(1); p != nil {
		list := r.take(int(p[0]))
		if !r.failed {
			*size = p[0]
			copy(dst[:], list)
		}
	}
}

// brush reads four independently selected bytes and one seven-byte field.
func (r *fieldReader) brush(x, y, style, hatch *byte, extra *[7]byte) {
	if r.flags&31 == 0 {
		r.flags >>= 5
		return
	}
	r.u8(x)
	r.u8(y)
	r.u8(style)
	r.u8(hatch)
	if p := r.field(7); p != nil {
		copy(extra[:], p)
	}
}

// rectangle reads four consecutive coordinates, which can describe
// edges or an origin followed by a width and height.
func (r *fieldReader) rectangle(left, top, third, fourth *int16) {
	if r.flags&15 == 0 {
		r.flags >>= 4
		return
	}
	r.coord(left)
	r.coord(top)
	r.coord(third)
	r.coord(fourth)
}

// ColourToRGBA expands an indexed, RGB555, RGB565 or RGB order color.
// Packed RGB colors replicate the high bits into the low end of each
// channel. With no palette, an index represents a grayscale value.
func ColourToRGBA(c uint32, serverBpp int, pal *[256][3]byte) (r, g, b uint8) {
	switch serverBpp {
	case 8:
		idx := byte(c & 0xff)
		if pal == nil {
			return idx, idx, idx
		}
		p := pal[idx]
		return p[0], p[1], p[2]
	case 15:
		return expand5(c >> 10), expand5(c >> 5), expand5(c)
	case 16:
		green := byte((c >> 5) & 63)
		return expand5(c >> 11), green<<2 | green>>4, expand5(c)
	default:
		return byte(c & 0xff), byte((c >> 8) & 0xff), byte((c >> 16) & 0xff)
	}
}

// expand5 scales the low five bits of a packed component to eight bits.
func expand5(c uint32) byte {
	v := byte(c & 31)
	return v<<3 | v>>2
}
