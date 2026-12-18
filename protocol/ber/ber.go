// Package ber implements ASN.1 BER (Basic Encoding Rules) encoding and decoding
// for the subset used by the MCS protocol in RDP.
//
// BER is a tag-length-value encoding:
//
//	+-------+--------+---------+
//	|  Tag  | Length |  Value  |
//	+-------+--------+---------+
//
// Tags identify the type (INTEGER, OCTET STRING, SEQUENCE, APPLICATION, etc.).
// Length can be short form (1 byte, 0-127) or long form (multi-byte, 128+).
package ber

import (
	"fmt"
	"io"
	"math"
	"strconv"
)

// Tag classes (bits 7-6 of the tag byte)
const (
	ClassUniversal   = 0x00
	ClassApplication = 0x40
	ClassContext     = 0x80
	ClassPrivate     = 0xC0
)

// Constructed flag (bit 5 of the tag byte)
const (
	Primitive   = 0x00
	Constructed = 0x20
)

// Universal tag numbers
const (
	TagBoolean     = 0x01
	TagInteger     = 0x02
	TagBitString   = 0x03
	TagOctetString = 0x04
	TagNull        = 0x05
	TagOID         = 0x06
	TagEnumerated  = 0x0A
	TagSequence    = 0x10
	TagSet         = 0x11
)

// writeByte writes a single byte to w without allocating a slice.
func writeByte(w io.Writer, b byte) error {
	if bw, ok := w.(io.ByteWriter); ok {
		return bw.WriteByte(b)
	}
	var buf [1]byte
	buf[0] = b
	_, err := w.Write(buf[:])
	return err
}

// WriteTag writes a BER tag to w.
// For tag numbers 0-30, a single byte is written.
// For tag numbers >= 31, the long form (multi-byte) is used.
func WriteTag(w io.Writer, class, constructed byte, tag int) error {
	if tag < 0 {
		return fmt.Errorf("negative BER tag: %d", tag)
	}
	if tag < 31 {
		return writeByte(w, class|constructed|byte(tag))
	}
	// Long form: first byte has tag bits set to 11111
	if err := writeByte(w, class|constructed|0x1F); err != nil {
		return err
	}
	return writeTagNumber(w, tag)
}

// writeTagNumber writes a non-negative tag in base 128, most significant
// digit first. Only the last digit has its continuation bit clear.
func writeTagNumber(w io.Writer, tag int) error {
	var buf [(strconv.IntSize + 6) / 7]byte
	i := len(buf) - 1
	buf[i] = byte(tag & 0x7f)
	for tag >>= 7; tag > 0; tag >>= 7 {
		i--
		buf[i] = 0x80 | byte(tag&0x7f)
	}
	_, err := w.Write(buf[i:])
	return err
}

// WriteLength writes a definite BER length using up to four value bytes.
func WriteLength(w io.Writer, length int) error {
	if length < 0 || length > min(math.MaxInt, math.MaxUint32) {
		return fmt.Errorf("unsupported BER length: %d", length)
	}
	if length < 0x80 {
		return writeByte(w, byte(length))
	}
	var buf [5]byte
	n := byte(0)
	for length > 0 {
		n++
		buf[5-n] = byte(length & 0xff)
		length >>= 8
	}
	buf[4-n] = 0x80 | n
	_, err := w.Write(buf[4-n:])
	return err
}

// WriteInteger writes a BER INTEGER (tag + length + value).
func WriteInteger(w io.Writer, value int) error {
	return writeNumber(w, TagInteger, value)
}

// WriteEnumerated writes a BER ENUMERATED with a signed integer value.
func WriteEnumerated(w io.Writer, value int) error {
	return writeNumber(w, TagEnumerated, value)
}

// writeNumber writes a complete primitive numeric value in one call.
func writeNumber(w io.Writer, tag byte, value int) error {
	var buf [2 + strconv.IntSize/8]byte
	n := putNumber(buf[:], tag, value)
	_, err := w.Write(buf[:n])
	return err
}

// putNumber writes the shortest signed big-endian value with its tag and
// length. Stop when the remaining bits fit in one signed byte.
func putNumber(dst []byte, tag byte, value int) int {
	n := byte(1)
	for v := value; v < math.MinInt8 || v > math.MaxInt8; v >>= 8 {
		n++
	}
	dst[0], dst[1] = tag, n
	for i := 1 + int(n); i >= 2; i-- {
		dst[i] = byte(value & 0xff)
		value >>= 8
	}
	return 2 + int(n)
}

// WriteOctetString writes a BER OCTET STRING (tag + length + raw bytes).
func WriteOctetString(w io.Writer, data []byte) error {
	if err := WriteTag(w, ClassUniversal, Primitive, TagOctetString); err != nil {
		return err
	}
	if err := WriteLength(w, len(data)); err != nil {
		return err
	}
	_, err := w.Write(data)
	return err
}

// WriteBoolean writes a BER BOOLEAN.
func WriteBoolean(w io.Writer, value bool) error {
	if err := WriteTag(w, ClassUniversal, Primitive, TagBoolean); err != nil {
		return err
	}
	if err := WriteLength(w, 1); err != nil {
		return err
	}
	if value {
		return writeByte(w, 0xFF)
	}
	return writeByte(w, 0x00)
}

// DomainParameters represents the MCS DomainParameters SEQUENCE.
type DomainParameters struct {
	MaxChannelIDs   int
	MaxUserIDs      int
	MaxTokenIDs     int
	NumPriorities   int
	MinThroughput   int
	MaxHeight       int
	MaxMCSPDUSize   int
	ProtocolVersion int
}

// WriteDomainParameters writes an MCS DomainParameters as a BER SEQUENCE.
func WriteDomainParameters(w io.Writer, p DomainParameters) error {
	// Encode all 8 integers into a stack buffer.
	// Max per integer TLV: 1 tag + 1 length + 8 value = 10 bytes, x8 = 80 bytes max
	var buf [80]byte
	n := 0
	for _, v := range [8]int{
		p.MaxChannelIDs, p.MaxUserIDs, p.MaxTokenIDs,
		p.NumPriorities, p.MinThroughput, p.MaxHeight,
		p.MaxMCSPDUSize, p.ProtocolVersion,
	} {
		n += putNumber(buf[n:], TagInteger, v)
	}
	content := buf[:n]

	// Write SEQUENCE tag + length + content
	if err := WriteTag(w, ClassUniversal, Constructed, TagSequence); err != nil {
		return err
	}
	if err := WriteLength(w, len(content)); err != nil {
		return err
	}
	_, err := w.Write(content)
	return err
}

// ReadTag reads a BER tag from r.
// Returns the class, constructed flag, and tag number.
func ReadTag(r io.Reader) (class byte, constructed bool, tag int, err error) {
	var first [1]byte
	if _, err = io.ReadFull(r, first[:]); err != nil {
		return 0, false, 0, fmt.Errorf("reading tag: %w", err)
	}

	class = first[0] & 0xC0
	constructed = (first[0] & 0x20) != 0
	tag = int(first[0] & 0x1F)

	if tag == 0x1F {
		// Long form tag
		tag, err = readTagNumber(r)
		if err != nil {
			return 0, false, 0, err
		}
	}

	return class, constructed, tag, nil
}

// readTagNumber reads a multi-byte tag number (base-128).
func readTagNumber(r io.Reader) (int, error) {
	tag := 0
	var b [1]byte
	for {
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return 0, fmt.Errorf("reading tag number: %w", err)
		}
		if tag > math.MaxInt>>7 {
			return 0, fmt.Errorf("BER tag overflows int")
		}
		tag = (tag << 7) | int(b[0]&0x7F)
		if b[0]&0x80 == 0 {
			break
		}
	}
	return tag, nil
}

// ReadLength reads a BER length from r.
func ReadLength(r io.Reader) (int, error) {
	var first [1]byte
	if _, err := io.ReadFull(r, first[:]); err != nil {
		return 0, fmt.Errorf("reading length: %w", err)
	}

	if first[0] < 0x80 {
		return int(first[0]), nil
	}

	// Long form
	numBytes := int(first[0] & 0x7F)
	if numBytes == 0 || numBytes > 4 {
		return 0, fmt.Errorf("unsupported length encoding: %d bytes", numBytes)
	}

	var buf [4]byte
	if _, err := io.ReadFull(r, buf[:numBytes]); err != nil {
		return 0, fmt.Errorf("reading length bytes: %w", err)
	}

	var length int64
	for _, b := range buf[:numBytes] {
		length = length<<8 | int64(b)
	}
	if length > math.MaxInt {
		return 0, fmt.Errorf("BER length overflows int: %d", length)
	}
	return int(length), nil
}

// ReadInteger reads a BER INTEGER, including its tag and length.
func ReadInteger(r io.Reader) (int, error) {
	return readNumber(r, TagInteger)
}

// ReadEnumerated reads a BER ENUMERATED from r.
func ReadEnumerated(r io.Reader) (int, error) {
	return readNumber(r, TagEnumerated)
}

// readNumber reads a primitive signed number that fits in an int.
func readNumber(r io.Reader, want int) (int, error) {
	class, constructed, tag, err := ReadTag(r)
	if err != nil {
		return 0, err
	}
	if class != ClassUniversal || constructed || tag != want {
		return 0, fmt.Errorf("expected primitive universal tag %d, got class=0x%02X constructed=%v tag=%d", want, class, constructed, tag)
	}
	length, err := ReadLength(r)
	if err != nil {
		return 0, err
	}
	var buf [strconv.IntSize / 8]byte
	if length < 1 || length > len(buf) {
		return 0, fmt.Errorf("invalid length %d for BER numeric tag %d", length, tag)
	}
	if _, err := io.ReadFull(r, buf[:length]); err != nil {
		return 0, fmt.Errorf("reading BER numeric value: %w", err)
	}

	// Sign-extend from the leading bit before shifting in each byte.
	value := -int(buf[0] >> 7)
	for _, b := range buf[:length] {
		value = value<<8 | int(b)
	}
	return value, nil
}

// ReadDomainParameters reads an MCS DomainParameters SEQUENCE from r.
func ReadDomainParameters(r io.Reader) (DomainParameters, error) {
	class, constructed, tag, err := ReadTag(r)
	if err != nil {
		return DomainParameters{}, err
	}
	if class != ClassUniversal || !constructed || tag != TagSequence {
		return DomainParameters{}, fmt.Errorf("expected SEQUENCE, got class=0x%02X constructed=%v tag=%d", class, constructed, tag)
	}

	length, err := ReadLength(r)
	if err != nil {
		return DomainParameters{}, err
	}

	seq := &io.LimitedReader{R: r, N: int64(length)}
	var p DomainParameters
	fields := [8]*int{
		&p.MaxChannelIDs, &p.MaxUserIDs, &p.MaxTokenIDs,
		&p.NumPriorities, &p.MinThroughput, &p.MaxHeight,
		&p.MaxMCSPDUSize, &p.ProtocolVersion,
	}
	for _, f := range fields {
		v, err := ReadInteger(seq)
		if err != nil {
			return DomainParameters{}, fmt.Errorf("reading domain parameter: %w", err)
		}
		*f = v
	}
	if seq.N != 0 {
		return DomainParameters{}, fmt.Errorf("unexpected %d bytes left in domain parameters", seq.N)
	}
	return p, nil
}

// LengthSize returns the number of bytes needed to encode a BER length value.
func LengthSize(length int) int {
	if length < 0x80 {
		return 1
	}
	if length < 0x100 {
		return 2
	}
	if length < 0x10000 {
		return 3
	}
	if length < 0x1000000 {
		return 4
	}
	return 5
}

// TagSize returns the number of bytes needed to encode a BER tag.
func TagSize(tag int) int {
	if tag < 31 {
		return 1
	}
	size := 1 // first byte with 0x1F
	for tag > 0 {
		size++
		tag >>= 7
	}
	return size
}
