package util

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// TestWritePPM checks the P6 header and top-down RGB output without alpha.
func TestWritePPM(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frame.ppm")
	pix := []byte{1, 2, 3, 0, 4, 5, 6, 255, 7, 8, 9, 127, 10, 11, 12, 42}
	if err := WritePPM(path, pix, 2, 2); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte("P6\n2 2\n255\n\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c")
	if !bytes.Equal(got, want) {
		t.Fatalf("PPM bytes = %x, want %x", got, want)
	}
}

// ppmOutput injects write and close failures independently.
type ppmOutput struct {
	failAt   int
	errClose error
	writes   int
	closes   int
}

// Write fails on the selected call, counting any subsequent attempts.
func (out *ppmOutput) Write(p []byte) (int, error) {
	out.writes++
	if out.writes == out.failAt {
		return 0, io.ErrShortWrite
	}
	return len(p), nil
}

// Close records cleanup even when it fails.
func (out *ppmOutput) Close() error {
	out.closes++
	return out.errClose
}

// TestPPMOutputErrors verifies that writing stops at the first failure
// and the output is always closed exactly once.
func TestPPMOutputErrors(t *testing.T) {
	tests := []struct {
		name       string
		failAt     int
		errClose   error
		wantWrites int
	}{
		{"header", 1, nil, 1},
		{"row", 2, nil, 2},
		{"close", 0, io.ErrClosedPipe, 3},
		{"row and close", 2, io.ErrClosedPipe, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := &ppmOutput{failAt: tt.failAt, errClose: tt.errClose}
			err := writePPM(out, make([]byte, 8), 1, 2)
			if out.writes != tt.wantWrites || out.closes != 1 {
				t.Fatalf("writes = %d, closes = %d, want %d and 1", out.writes, out.closes, tt.wantWrites)
			}
			if errors.Is(err, io.ErrShortWrite) != (tt.failAt != 0) ||
				errors.Is(err, io.ErrClosedPipe) != (tt.errClose != nil) {
				t.Fatalf("unexpected error for %s failure: %v", tt.name, err)
			}
		})
	}
}
