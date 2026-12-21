package zgfx

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

// TestDecompressOutputLimits checks segment and message limits.
func TestDecompressOutputLimits(t *testing.T) {
	for _, size := range []uint32{32 << 20, maxDecompressedSize + 1, 0xffffffff} {
		src := make([]byte, 12)
		src[0] = 0xe1
		src[1] = 1 // one empty segment
		src[7] = 1
		src[11] = 4
		binary.LittleEndian.PutUint32(src[3:7], size)
		var d Decompressor
		out, err := d.Decompress(nil, src)
		if err == nil || cap(out) != 0 {
			t.Fatalf("size=%d: allocated %d bytes, err=%v", size, cap(out), err)
		}
	}
	for _, size := range []int{maxSegmentSize, maxSegmentSize + 1} {
		src := make([]byte, 2+size)
		src[0] = 0xe0
		src[1] = 4
		var d Decompressor
		_, err := d.Decompress(nil, src)
		if (err != nil) != (size > maxSegmentSize) {
			t.Fatalf("segment size=%d: %v", size, err)
		}
	}
	// A distance-one match with an overflowing unary length must stop early.
	bits := "1000100001" + strings.Repeat("1", 70) + "0" + strings.Repeat("0", 72)
	src := []byte{0xe0, 0x24}
	for i := 0; i < len(bits); i += 8 {
		var b byte
		for j := 0; j < 8 && i+j < len(bits); j++ {
			b |= (bits[i+j] - '0') << (7 - j)
		}
		src = append(src, b)
	}
	src = append(src, byte((8-len(bits)%8)%8))
	var d Decompressor
	if out, err := d.Decompress(nil, src); err == nil || len(out) != 0 {
		t.Fatalf("accepted oversized match: len=%d err=%v", len(out), err)
	}
}

// TestDecompressUncompressedSingle checks raw history.
func TestDecompressUncompressedSingle(t *testing.T) {
	// Single segment, uncompressed RDP 8.0.
	payload := []byte{0x48, 0x65, 0x6C, 0x6C, 0x6F} // "Hello"
	src := make([]byte, 0, 1+1+len(payload))
	src = append(src, 0xE0) // single segment descriptor
	src = append(src, 0x04) // flags: not compressed
	src = append(src, payload...)

	d := &Decompressor{}
	got, err := d.Decompress(nil, src)
	if err != nil {
		t.Fatalf("Decompress error: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("got %x, want %x", got, payload)
	}

	// Verify history contains the data
	for i, b := range payload {
		if d.history[i] != b {
			t.Fatalf("history[%d] = %02x, want %02x", i, d.history[i], b)
		}
	}
}

// TestDecompressMultipartUncompressed joins raw segments.
func TestDecompressMultipartUncompressed(t *testing.T) {
	// Multipart with 2 uncompressed segments
	seg1 := []byte{0x04, 0x41, 0x42} // uncompressed "AB"
	seg2 := []byte{0x04, 0x43, 0x44} // uncompressed "CD"

	src := make([]byte, 0, 64)
	src = append(src, 0xE1) // multipart descriptor
	// segmentCount = 2 (LE u16)
	src = append(src, 0x02, 0x00)
	// uncompressedSize = 4 (LE u32)
	src = append(src, 0x04, 0x00, 0x00, 0x00)
	// segment 1: size=3 (LE u32) + data
	src = append(src, byte(len(seg1)), 0x00, 0x00, 0x00)
	src = append(src, seg1...)
	// segment 2: size=3 (LE u32) + data
	src = append(src, byte(len(seg2)), 0x00, 0x00, 0x00)
	src = append(src, seg2...)

	d := &Decompressor{}
	got, err := d.Decompress(nil, src)
	if err != nil {
		t.Fatalf("Decompress error: %v", err)
	}
	want := []byte{0x41, 0x42, 0x43, 0x44}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %x, want %x", got, want)
	}
}

// TestDecompressCompressedLiteral checks a nine-bit literal.
func TestDecompressCompressedLiteral(t *testing.T) {
	// Compressed segment with a single literal byte 'A' (0x41).
	// Token 0: prefix=0 (1 bit), 8 extra bits for byte value
	// Binary: 0_01000001 = 9 bits = 0x41
	// Pad to 2 bytes: 0_0100000 1_0000000 → but we need MSB-first:
	// bits: 0 01000001 → byte1=0b00100000=0x20, byte2=0b10000000=0x80
	// Padding = 7 bits

	seg := []byte{
		0x24,       // flags: COMPRESSED (bit 5 set)
		0x20, 0x80, // compressed data: literal 'A' in 9 bits + 7 padding
		7, // padding bits
	}

	src := append([]byte{0xE0}, seg...)

	d := &Decompressor{}
	got, err := d.Decompress(nil, src)
	if err != nil {
		t.Fatalf("Decompress error: %v", err)
	}
	if !bytes.Equal(got, []byte{'A'}) {
		t.Fatalf("got %x, want %x", got, []byte{'A'})
	}
}

// TestDecompressCompressedShortcutLiteral checks a fixed byte.
func TestDecompressCompressedShortcutLiteral(t *testing.T) {
	// Test a shortcut literal: token 6 (prefix=11000, 5 bits) → literal 0x00
	// Binary: 11000 = 5 bits
	// Pad to 1 byte: 11000_000 → 0xC0
	// Padding = 3 bits

	seg := []byte{
		0x24, // flags: COMPRESSED
		0xC0, // compressed data: 11000 + 3 padding bits
		3,    // padding bits
	}

	src := append([]byte{0xE0}, seg...)

	d := &Decompressor{}
	got, err := d.Decompress(nil, src)
	if err != nil {
		t.Fatalf("Decompress error: %v", err)
	}
	if !bytes.Equal(got, []byte{0x00}) {
		t.Fatalf("got %x, want [00]", got)
	}
}

// TestDecompressBufferReuse checks caller storage.
func TestDecompressBufferReuse(t *testing.T) {
	seg := []byte{0x04, 0x48, 0x49} // uncompressed "HI"
	src := append([]byte{0xE0}, seg...)

	d := &Decompressor{}
	dst := make([]byte, 0, 100)
	got, err := d.Decompress(dst, src)
	if err != nil {
		t.Fatalf("Decompress error: %v", err)
	}
	if !bytes.Equal(got, []byte{0x48, 0x49}) {
		t.Fatalf("got %x, want %x", got, []byte{0x48, 0x49})
	}
	// Verify the returned slice reused the original backing array
	if cap(got) != cap(dst) || &got[0] != &dst[:1][0] {
		t.Fatal("decoder replaced the supplied output buffer")
	}
}

// TestSegmentPackage checks raw and compressed type tags at both positions
// of a multipart message as well as a single segment.
func TestSegmentPackage(t *testing.T) {
	for _, seg := range [][]byte{{4, 'f'}, {0x24, 0xff, 0}} {
		single := append([]byte{0xe0}, seg...)
		part := append([]byte{byte(len(seg)), 0, 0, 0}, seg...)
		multi := append([]byte{0xe1, 2, 0, 2, 0, 0, 0}, part...)
		multi = append(multi, part...)
		for _, tc := range []struct {
			packet []byte
			offset int
			want   string
			prefix string
		}{
			{single, 1, "f", ""},
			{multi, 11, "ff", ""},
			{multi, 11 + len(part), "ff", "f"},
		} {
			var d Decompressor
			got, err := d.Decompress(nil, tc.packet)
			if err != nil || string(got) != tc.want {
				t.Fatalf("RDP 8.0 packet %x returned %q, %v", tc.packet, got, err)
			}
			d.Reset()
			bad := bytes.Clone(tc.packet)
			bad[tc.offset] ^= 5 // RDP 8.0 (4) to RDP 5.0 (1)
			got, err = d.Decompress(nil, bad)
			if err == nil || string(got) != tc.prefix || d.historyIdx != len(tc.prefix) || d.history[d.historyIdx] != 0 {
				t.Errorf("packet %x returned %q, %v, cursor %d", bad, got, err, d.historyIdx)
			}
		}
	}
}

// TestHistoryAfterError verifies the distance-44, length-13 example from
// MS-RDPEGFX 3.1.9.1.2.5 before and after a decoder reset.
func TestHistoryAfterError(t *testing.T) {
	var d Decompressor
	raw := append([]byte{0xe0, 4}, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQR"...)
	match := []byte{0xe0, 0x24, 0x90, 0xcd, 0x40, 6}
	for i := range 2 {
		got, err := d.Decompress(nil, raw)
		if err != nil || !bytes.Equal(got, raw[2:]) {
			t.Fatalf("setup %d returned %q, %v", i, got, err)
		}
		if got, err = d.Decompress(got, match); err != nil || string(got) != "abcdefghijklm" {
			t.Fatalf("distance 44 returned %q, %v", got, err)
		}
		// The message declares one byte beyond the limit but carries only A.
		bad := []byte{0xe1, 1, 0, 1, 0, 0, 4, 2, 0, 0, 0, 4, 'A'}
		at := d.historyIdx
		got, err = d.Decompress(got, bad)
		if err == nil || len(got) != 0 || d.historyIdx != at || d.history[at] != 0 {
			t.Fatalf("oversized declaration yielded %q, %v, cursor %d", got, err, d.historyIdx)
		}
		if got, err = d.Decompress(got, match); err == nil || len(got) != 0 || d.historyIdx != at {
			t.Fatalf("accepted match after error: %q, %v, cursor %d", got, err, d.historyIdx)
		}
		d.Reset()
	}
}

// TestDecompressErrors checks malformed headers.
func TestDecompressErrors(t *testing.T) {
	tests := []struct {
		name string
		src  []byte
	}{
		{"empty", nil},
		{"bad descriptor", []byte{0xFF}},
		{"short single", []byte{0xE0}},
		{"short multipart", []byte{0xE1, 0x00}},
	}
	for _, tt := range tests {
		var d Decompressor
		_, err := d.Decompress(nil, tt.src)
		if err == nil {
			t.Errorf("%s: expected error, got nil", tt.name)
		}
	}
}

// TestPrefixLookupTable checks short prefix coverage.
func TestPrefixLookupTable(t *testing.T) {
	// Verify token 0 (literal with 8 extra bits): prefix bit 0 → indices 0..255
	for i := range 256 {
		e := prefixLookup[i]
		if e.tokenType != 0 || e.prefixBits != 1 || e.valueBits != 8 {
			t.Fatalf("prefixLookup[%d] = {type=%d, bits=%d, vbits=%d}, want literal(1,8)",
				i, e.tokenType, e.prefixBits, e.valueBits)
		}
	}

	// Verify token 1 (match, prefix=10001): 10001_xxxx → indices 272..287
	for i := 272; i < 288; i++ {
		e := prefixLookup[i]
		if e.tokenType != 1 || e.valueBase != 0 || e.valueBits != 5 {
			t.Fatalf("prefixLookup[%d] = {type=%d, base=%d, vbits=%d}, want match(0,5)",
				i, e.tokenType, e.valueBase, e.valueBits)
		}
	}

	// Verify token 6 (literal 0x00, prefix=11000): 11000_xxxx → indices 384..399
	for i := 384; i < 400; i++ {
		e := prefixLookup[i]
		if e.tokenType != 0 || e.valueBase != 0x00 || e.valueBits != 0 {
			t.Fatalf("prefixLookup[%d] = {type=%d, base=0x%02x, vbits=%d}, want literal(0x00,0)",
				i, e.tokenType, e.valueBase, e.valueBits)
		}
	}

	// Verify token 7 (literal 0x01, prefix=11001): 11001_xxxx → indices 400..415
	for i := 400; i < 416; i++ {
		e := prefixLookup[i]
		if e.tokenType != 0 || e.valueBase != 0x01 || e.valueBits != 0 {
			t.Fatalf("prefixLookup[%d] = {type=%d, base=0x%02x, vbits=%d}, want literal(0x01,0)",
				i, e.tokenType, e.valueBase, e.valueBits)
		}
	}

	// Count populated entries — table has a few unused bit patterns
	populated := 0
	for i := range prefixLookup {
		if prefixLookup[i].prefixBits != 0 {
			populated++
		}
	}
	// 40 tokens cover most of the 512 space; a few 9-bit patterns are unused
	if populated < 480 {
		t.Fatalf("too few populated entries = %d, expected >= 480", populated)
	}
}

// TestWrappedHistory crosses the ring boundary in a raw run and then
// copies a match that wraps and repeats three times.
func TestWrappedHistory(t *testing.T) {
	var d Decompressor
	d.historyIdx = len(d.history) - 2
	src := []byte{
		0xe0, 0x24,
		0x88, 0, 1, 0x80, 'A', 'B', 'C', // raw run, 3 bytes
		0x88, 0xf1, 0, // distance 3, length 9, no padding
	}
	buf := bytes.Repeat([]byte{0x77}, 13)
	got, err := d.Decompress(buf, src)
	if err != nil || string(got) != "ABCABCABCABC" {
		t.Fatalf("wrapped match %q, %v", got, err)
	}
	if &got[0] != &buf[0] || buf[12] != 0x77 {
		t.Fatal("wrong output region")
	}
	if d.historyIdx != 10 || string(d.history[len(d.history)-2:]) != "AB" || string(d.history[:10]) != "CABCABCABC" {
		t.Fatalf("unexpected ring contents at %d", d.historyIdx)
	}
	d.Reset()
	if d.historyIdx != 0 || d.history[0] != 0 || d.history[len(d.history)-1] != 0 {
		t.Fatal("reset left history behind")
	}
}

// TestSegmentHistory checks that a later segment can use raw bytes from
// the previous one, and that the next message can use the match output.
func TestSegmentHistory(t *testing.T) {
	var d Decompressor
	src := []byte{
		0xe1, 2, 0, 8, 0, 0, 0,
		3, 0, 0, 0, 4, 'A', 'B',
		4, 0, 0, 0, 0x24, 0x88, 0xa8, 2, // distance 2, length 6
	}
	got, err := d.Decompress(nil, src)
	if err != nil || string(got) != "ABABABAB" || d.historyIdx != 8 {
		t.Fatalf("multipart %q, %v, cursor %d", got, err, d.historyIdx)
	}
	out, err := d.Decompress(got, []byte{0xe0, 0x24, 0x88, 0x80, 5})
	if err != nil || string(out) != "ABA" || d.historyIdx != 11 {
		t.Fatalf("next message %q, %v, cursor %d", out, err, d.historyIdx)
	}
}

// TestDistanceLimit checks both sides of the 2,500,000-byte limit.
func TestDistanceLimit(t *testing.T) {
	var d Decompressor
	copy(d.history[:], "XYZ")
	got, err := d.Decompress(nil, []byte{0xe0, 0x24, 0xbd, 0x0a, 0x78, 0, 2})
	if err != nil || string(got) != "XYZ" || d.historyIdx != 3 {
		t.Fatalf("maximum distance %q, %v, cursor %d", got, err, d.historyIdx)
	}
	out, err := d.Decompress(nil, []byte{0xe0, 0x24, 0xbd, 0x0a, 0x78, 8, 2})
	if !errors.Is(err, errBadDistance) || len(out) != 0 || d.historyIdx != 3 {
		t.Fatalf("excess distance %q, %v, cursor %d", out, err, d.historyIdx)
	}
}

// TestDeclaredLimit checks the multipart budget before the next write.
func TestDeclaredLimit(t *testing.T) {
	for _, tc := range []struct {
		seg  []byte
		size byte
		want string
	}{
		{[]byte{2, 0, 0, 0, 4, 'B'}, 2, "AB"},
		{[]byte{4, 0, 0, 0, 0x24, 0x21, 0, 7}, 2, "AB"},
		{[]byte{9, 0, 0, 0, 0x24, 0x88, 0, 1, 0x80, 'B', 'C', 'D', 0}, 4, "ABCD"},
		{[]byte{4, 0, 0, 0, 0x24, 0x88, 0x40, 5}, 4, "AAAA"},
	} {
		src := []byte{0xe1, 2, 0, tc.size, 0, 0, 0, 2, 0, 0, 0, 4, 'A'}
		src = append(src, tc.seg...)
		var d Decompressor
		got, err := d.Decompress(nil, src)
		if err != nil || string(got) != tc.want {
			t.Fatalf("complete packet %x: %q, %v", src, got, err)
		}
		d.Reset()
		src[3] = 1
		buf := []byte{0x77, 0x77, 0x77, 0x77}
		got, err = d.Decompress(buf[:0], src)
		if !errors.Is(err, errOutputSize) || string(got) != "A" || buf[1] != 0x77 || d.historyIdx != 1 || d.history[1] != 0 {
			t.Fatalf("segment %x: output %x, cursor %d, error %v", tc.seg, got, d.historyIdx, err)
		}
	}
}

// TestInvalidSegments checks truncated fields and invalid padding.
func TestInvalidSegments(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  []byte
		want error
	}{
		{"missing padding count", []byte{0xe0, 0x24}, errShortInput},
		{"whole byte of padding", []byte{0xe0, 0x24, 0, 8}, errBadPadding},
		{"short fixed prefix", []byte{0xe0, 0x24, 0xc0, 4}, errBitsExhausted},
		{"short literal", []byte{0xe0, 0x24, 0x20, 0}, errBitsExhausted},
		{"short match", []byte{0xe0, 0x24, 0x88, 0x40, 6}, errBadLength},
		{"short count", []byte{0xe0, 0x24, 0x88, 0, 0, 0}, errBitsExhausted},
		{"short raw run", []byte{0xe0, 0x24, 0x88, 0, 1, 0x80, 'A', 'B', 0}, errBitsExhausted},
		{"raw uses padding", []byte{0xe0, 0x24, 0x88, 0, 1, 0x80, 'A', 'B', 'C', 1}, errBitsExhausted},
		{"segment length", []byte{0xe1, 1, 0, 1, 0, 0, 0, 255, 255, 255, 255, 4}, errTruncated},
		{"trailing data", []byte{0xe1, 1, 0, 0, 0, 0, 0, 1, 0, 0, 0, 4, 0}, errOutputSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var d Decompressor
			got, err := d.Decompress(nil, tc.src)
			if !errors.Is(err, tc.want) || len(got) != 0 || d.historyIdx != 0 {
				t.Fatalf("got %x, %v, cursor %d, want %v", got, err, d.historyIdx, tc.want)
			}
		})
	}
}

// BenchmarkDecompress measures 4096-byte segments with a reusable buffer.
func BenchmarkDecompress(b *testing.B) {
	for _, tc := range []struct {
		name string
		src  []byte
	}{
		{"literals", append([]byte{0xe0, 0x24}, make([]byte, 4096*9/8+1)...)},
		{"match", []byte{0xe0, 0x24, 0x88, 0x7f, 0xf8, 0, 0, 6}}, // distance 1
		{"raw run", append([]byte{0xe0, 0x24, 0x88, 8, 0, 0}, make([]byte, 4097)...)},
		{"uncompressed", append([]byte{0xe0, 4}, make([]byte, 4096)...)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var d Decompressor
			dst := make([]byte, 0, 4096)
			b.SetBytes(4096)
			b.ReportAllocs()
			for b.Loop() {
				got, err := d.Decompress(dst[:0], tc.src)
				if err != nil || len(got) != 4096 {
					b.Fatalf("got %d bytes, %v", len(got), err)
				}
			}
		})
	}
}
