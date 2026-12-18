package rle

import (
	"bytes"
	"testing"
)

// FuzzInterleaved checks output size and independence from earlier frames.
func FuzzInterleaved(f *testing.F) {
	f.Add(byte(1), byte(1), byte(2), []byte{0x82, 1, 2, 3, 4, 0x22})
	f.Add(byte(2), byte(2), byte(3), []byte{0xd0, 8, 1, 2, 3, 0x93, 1})
	f.Add(byte(1), byte(0), byte(1), []byte{0xe1, 1, 2, 3, 4})
	f.Add(byte(3), byte(2), byte(0), []byte{4, 4, 4})
	f.Add(byte(0), byte(0), byte(2), []byte{2})
	f.Fuzz(func(t *testing.T, w, h, format byte, src []byte) {
		width, height := int(w%64)+1, int(h%64)+1
		bpp := [...]int{8, 15, 16, 24}[format%4]
		size := width * height * ((bpp + 7) / 8)
		got, err := Decompress(width, height, bpp, src)
		if err != nil {
			if got != nil {
				t.Fatal("returned partial interleaved bitmap")
			}
			return
		}
		if len(got) != size {
			t.Fatalf("got %d bytes, want %d", len(got), size)
		}
		reused, err := DecompressInto(bytes.Repeat([]byte{0x55}, size), width, height, bpp, src)
		if err != nil || !bytes.Equal(reused, got) {
			t.Fatalf("interleaved pixels depend on previous contents, error %v", err)
		}
	})
}
