package rle

import (
	"bytes"
	"testing"
)

// FuzzDecompressPlanar checks frame size, opacity and buffer reuse.
func FuzzDecompressPlanar(f *testing.F) {
	f.Add(byte(8), byte(8), []byte{0x10})
	f.Add(byte(1), byte(0), []byte{0x20, 1, 2, 3, 4, 5, 6})
	f.Add(byte(1), byte(1), []byte{0x39, 0x20, 42, 63, 0x20, 7, 9, 0x10, 11, 0x10, 13})
	f.Fuzz(func(t *testing.T, w, h uint8, src []byte) {
		width, height := int(w%64)+1, int(h%64)+1
		size := width * height * 4
		got, err := DecompressPlanar(nil, width, height, src)
		if err != nil {
			if got != nil {
				t.Fatal("returned partial planar bitmap")
			}
			return
		}
		if len(got) != size {
			t.Fatalf("got %d bytes, want %d", len(got), size)
		}
		for i := 3; i < size; i += 4 {
			if got[i] != 255 {
				t.Fatalf("pixel %d has alpha %d", i/4, got[i])
			}
		}
		reused, err := DecompressPlanar(bytes.Repeat([]byte{0x55}, size), width, height, src)
		if err != nil || !bytes.Equal(reused, got) {
			t.Fatalf("planar pixels depend on previous contents, error %v", err)
		}
	})
}
