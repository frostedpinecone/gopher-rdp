package bitmap

import (
	"bytes"
	"testing"
)

// TestRGBABytes checks the size limit without allocating a surface.
func TestRGBABytes(t *testing.T) {
	for _, tc := range []struct {
		w, h, want int
	}{
		{8192, 8192, 256 << 20},
		{8192, 8193, 0},
		{65535, 1, 262140},
		{65536, 1, 0},
		{1, 65536, 0},
		{65535, 65535, 0},
		{-1, 1, 0},
		{1, -1, 0},
		{0, 7, 0},
		{7, 0, 0},
	} {
		if got := RGBABytes(tc.w, tc.h); got != tc.want {
			t.Errorf("%d x %d: got %d bytes, want %d", tc.w, tc.h, got, tc.want)
		}
	}
}

// TestSplitPayload checks exact boundaries and incomplete byte counts.
func TestSplitPayload(t *testing.T) {
	var parts [2][]byte
	payload := []byte{1, 2, 3}
	sizes := []byte{2, 0, 0, 0, 1, 0, 0, 0}
	if !SplitPayload(sizes, payload, parts[:]) || !bytes.Equal(parts[0], []byte{1, 2}) ||
		!bytes.Equal(parts[1], []byte{3}) || cap(parts[0]) != 2 {
		t.Fatalf("split payload = %v, first capacity %d", parts, cap(parts[0]))
	}
	if SplitPayload(sizes[:7], payload, parts[:]) {
		t.Error("accepted a partial byte count")
	}
	if SplitPayload(sizes, payload[:2], parts[:]) {
		t.Error("accepted a missing final byte")
	}
	sizes[0], sizes[1], sizes[2], sizes[3] = 255, 255, 255, 255
	if SplitPayload(sizes, payload, parts[:]) {
		t.Error("accepted counts summing to 2^32")
	}
}
