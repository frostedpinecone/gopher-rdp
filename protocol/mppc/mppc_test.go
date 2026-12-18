package mppc

import (
	"bytes"
	"testing"
)

// TestDecompress_NotCompressed checks uncompressed bytes.
func TestDecompress_NotCompressed(t *testing.T) {
	d := &Decompressor{}
	input := []byte{0x41, 0x42, 0x43}  // "ABC"
	out, err := d.Decompress(input, 0) // no flags
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !bytes.Equal(out, input) {
		t.Fatalf("got %v, want %v", out, input)
	}
}

// TestDecompress_FlushResetsHistory checks both flush effects.
func TestDecompress_FlushResetsHistory(t *testing.T) {
	d := &Decompressor{}
	d.hist[0] = 0xFF
	d.off = 100

	input := []byte{0x41}
	_, _ = d.Decompress(input, FlagFlush)

	if d.off != 0 {
		t.Fatalf("expected off=0 after flush, got %d", d.off)
	}
	if d.hist[0] != 0 {
		t.Fatal("expected history zeroed after flush")
	}
}

// TestDecompress_EmptyCompressed allows empty packets.
func TestDecompress_EmptyCompressed(t *testing.T) {
	d := &Decompressor{}
	out, err := d.Decompress(nil, FlagCompressed|FlagFlush)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("expected empty output, got %d bytes", len(out))
	}
}

// TestDecompress_ResetOnly checks cursor reset on raw packets.
func TestDecompress_ResetOnly(t *testing.T) {
	d := &Decompressor{}
	d.off = 500
	input := []byte{0x01, 0x02}
	out, err := d.Decompress(input, FlagReset)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !bytes.Equal(out, input) {
		t.Fatalf("got %v, want %v", out, input)
	}
	if d.off != 0 {
		t.Fatalf("expected off=0 after reset, got %d", d.off)
	}
}

// TestPacketHistory checks MPPC literal packing, overlap and ownership.
func TestPacketHistory(t *testing.T) {
	var d Decompressor
	// Two high literals enclose one low literal, leaving six pad bits.
	first, err := d.Decompress([]byte{0xb3, 0xa0, 0xdf, 0xc0}, 0x20)
	want := []byte{0xe7, 'A', 0xff}
	if err != nil || !bytes.Equal(first, want) {
		t.Fatalf("literals: got %x, %v", first, err)
	}
	second, err := d.Decompress([]byte{0xf0, 0xe8}, 0x20) // distance 3, length 6
	if err != nil || !bytes.Equal(second, bytes.Repeat(want, 2)) || d.off != 9 {
		t.Fatalf("match: got %x, %v, cursor %d", second, err, d.off)
	}
	// A zero offset after moving to the front reads the old bytes there.
	front, err := d.Decompress([]byte{0xf0, 0}, 0x60)
	if err != nil || !bytes.Equal(front, want) || d.off != 3 {
		t.Fatalf("at front: got %x, %v, cursor %d", front, err, d.off)
	}
	zero, err := d.Decompress([]byte{0xf0, 0}, 0xa0)
	if err != nil || !bytes.Equal(zero, []byte{0, 0, 0}) || d.off != 3 {
		t.Fatalf("flushed: got %x, %v, cursor %d", zero, err, d.off)
	}
	if !bytes.Equal(first, want) || !bytes.Equal(second, bytes.Repeat(want, 2)) {
		t.Fatal("later packets overwrote returned bytes")
	}
}

// TestOffsetRanges checks each prefix against a known three-byte match.
func TestOffsetRanges(t *testing.T) {
	for _, tc := range []struct {
		flags          byte
		size, distance int
		src            []byte
	}{
		{0x20, 8192, 9, []byte{0xf2, 0x40}},
		{0x20, 8192, 78, []byte{0xe0, 0xe0}},
		{0x20, 8192, 654, []byte{0xc1, 0x4e, 0}},
		{0x20, 8192, 8191, []byte{0xde, 0xbf, 0}},
		{0x21, 65536, 9, []byte{0xf9, 0x20}},
		{0x21, 65536, 78, []byte{0xf0, 0x70}},
		{0x21, 65536, 654, []byte{0xe2, 0x9c}},
		{0x21, 65536, 4318, []byte{0xc0, 0xf3, 0xc0}},
		{0x21, 65536, 65535, []byte{0xde, 0xd7, 0xe0}},
	} {
		var d Decompressor
		copy(d.hist[tc.size-tc.distance:], "XYZ")
		got, err := d.Decompress(tc.src, tc.flags)
		if err != nil || string(got) != "XYZ" {
			t.Fatalf("window %d distance %d: got %x, %v", tc.size, tc.distance, got, err)
		}
	}
}

// TestLiteralLimit checks the window limit independently of match codes.
func TestLiteralLimit(t *testing.T) {
	var d Decompressor
	d.off = 8191
	d.hist[8192] = 0x77
	got, err := d.Decompress([]byte{'a'}, 0x20)
	if err != nil || string(got) != "a" || d.off != 8192 {
		t.Fatalf("last small-window byte %q, %v, cursor %d", got, err, d.off)
	}
	out, err := d.Decompress([]byte{'b'}, 0x20)
	if err == nil || out != nil || d.off != 8192 || d.hist[8192] != 0x77 {
		t.Fatalf("wrote past the small window: %q, %v, cursor %d", out, err, d.off)
	}
}

// TestWindowEnd checks the last writable byte in both history sizes.
func TestWindowEnd(t *testing.T) {
	for _, tc := range []struct {
		flags       byte
		size        int
		full, match []byte
	}{
		{0x20, 8192, []byte{'X', 0xf0, 0x7f, 0xfb, 0xff, 0xc0}, []byte{0xf0, 0x40}},
		{0x21, 65536, []byte{'X', 0xf8, 0x3f, 0xff, 0xbf, 0xff, 0x80}, []byte{0xf8, 0x20}},
	} {
		var d Decompressor
		got, err := d.Decompress(tc.full, tc.flags)
		if err != nil || d.off != tc.size || !bytes.Equal(got, bytes.Repeat([]byte{'X'}, tc.size)) {
			t.Fatalf("window %d filled to %d: %v", tc.size, d.off, err)
		}
		if out, err := d.Decompress([]byte{'Y'}, tc.flags); err == nil || out != nil || d.off != tc.size {
			t.Fatalf("window %d accepted a literal past the end", tc.size)
		}
		d.off = tc.size - 2
		d.hist[d.off] = 0x77
		out, err := d.Decompress(tc.match, tc.flags)
		if err == nil || out != nil || d.off != tc.size-2 || d.hist[d.off] != 0x77 {
			t.Fatalf("window %d: overlong match changed output or history", tc.size)
		}
	}
}

// TestInvalidPacket checks unsupported types and incomplete tokens.
func TestInvalidPacket(t *testing.T) {
	for _, tc := range []struct {
		flags byte
		src   []byte
	}{
		{0x22, []byte{'X'}},
		{0x23, []byte{'Y'}},
		{0x20, []byte{0x80}},                         // high literal missing one bit
		{0x20, []byte{0xb3, 0x81}},                   // nonzero padding
		{0x20, []byte{0xde, 0xc0, 0}},                // distance 8192
		{0x21, []byte{0xde, 0xd8, 0}},                // distance 65536
		{0x20, []byte{0xf0, 0x7f, 0xfc, 0, 0}},       // length 8192
		{0x21, []byte{0xf8, 0x3f, 0xff, 0xc0, 0, 0}}, // length 65536
		{0x21, []byte{0xc0, 0}},                      // incomplete long offset
		{0x20, []byte{0xc0, 0}},                      // missing length
		{0x20, []byte{0xf0, 0x7f}},                   // incomplete length
	} {
		var d Decompressor
		got, err := d.Decompress(tc.src, tc.flags)
		if err == nil || got != nil || d.off != 0 {
			t.Fatalf("type %x packet %x: got %d bytes, %v, cursor %d", tc.flags, tc.src, len(got), err, d.off)
		}
	}
}

// BenchmarkDecompress measures literal and overlapping MPPC packets.
func BenchmarkDecompress(b *testing.B) {
	for _, tc := range []struct {
		name string
		src  []byte
	}{
		{"literals", bytes.Repeat([]byte("abcd"), 1024)},
		{"match", []byte{'a', 0xf0, 0x7f, 0xf7, 0xff}}, // distance 1, length 4095
	} {
		b.Run(tc.name, func(b *testing.B) {
			var d Decompressor
			b.SetBytes(4096)
			b.ReportAllocs()
			for b.Loop() {
				got, err := d.Decompress(tc.src, FlagCompressed|FlagReset)
				if err != nil || len(got) != 4096 {
					b.Fatalf("got %d bytes, %v", len(got), err)
				}
			}
		})
	}
}
