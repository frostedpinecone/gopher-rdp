package bulk

import "testing"

// TestMatchLength checks the suffix and exact bit consumption at the
// short and long ends of the length code.
func TestMatchLength(t *testing.T) {
	for _, tc := range []struct {
		src              []byte
		pad              byte
		skip, want, left int
	}{
		{[]byte{0}, 7, 0, 3, 0},
		{[]byte{0x80}, 4, 0, 4, 0},
		{[]byte{0xdc}, 2, 0, 15, 0},
		{[]byte{0xaf, 0xff, 0x00, 0x0e}, 1, 5, 4097, 2},
		{[]byte{0xaf, 0xff, 0x00, 0x0e, 1, 2, 3, 4}, 1, 5, 4097, 34},
		{[]byte{0xff, 0xfd, 0xff, 0xfc}, 2, 0, 65535, 0},
	} {
		r, ok := NewReader(tc.src, tc.pad)
		if !ok || !r.Advance(tc.skip) {
			t.Fatalf("rejected setup %x", tc.src)
		}
		got, ok := r.MatchLength()
		if !ok || got != tc.want || r.Remaining() != tc.left {
			t.Fatalf("%x: length %d, ok %t, %d bits left", tc.src, got, ok, r.Remaining())
		}
	}
}

// TestBitBoundaries checks that partial fields leave the cursor in place.
func TestBitBoundaries(t *testing.T) {
	if _, ok := NewReader(nil, 1); ok {
		t.Fatal("accepted padding without any data")
	}
	if _, ok := NewReader([]byte{1, 2}, 8); ok {
		t.Fatal("accepted a full byte of padding")
	}
	r, ok := NewReader([]byte{0, 0x61, 0x62, 0x63}, 1)
	if !ok || !r.Advance(3) || r.Remaining() != 28 {
		t.Fatal("failed to position reader")
	}
	if r.Advance(-1) || r.Advance(29) || r.Remaining() != 28 {
		t.Fatal("invalid skip moved the cursor")
	}
	if _, ok := r.AlignedBytes(3); ok || r.Remaining() != 28 {
		t.Fatal("raw run used padding or moved the cursor")
	}
	got, ok := r.AlignedBytes(2)
	if !ok || string(got) != "ab" || r.Remaining() != 7 {
		t.Fatalf("raw run %q, ok %t, %d bits left", got, ok, r.Remaining())
	}
}

// TestShortLength checks the last missing bit and excessive prefix width.
func TestShortLength(t *testing.T) {
	for _, src := range [][]byte{nil, {0b11011100}, {0xff, 0xfe, 0, 0, 0}} {
		pad := byte(0)
		if len(src) == 1 {
			pad = 3
		}
		r, ok := NewReader(src, pad)
		if !ok {
			t.Fatalf("rejected setup %x", src)
		}
		before := r.Remaining()
		if _, ok := r.MatchLength(); ok || before != r.Remaining() {
			t.Fatalf("consumed invalid match length in %x", src)
		}
	}
}
