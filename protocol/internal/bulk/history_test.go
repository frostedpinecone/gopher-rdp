package bulk

import (
	"bytes"
	"testing"
)

// TestCopyMatch compares wrapped and overlapping matches with one-byte
// ring updates. Check both separate storage and a destination in history.
func TestCopyMatch(t *testing.T) {
	history := []byte("ABCDEFGHIJKLM")
	size := len(history)
	for cursor := range size {
		for distance := 0; distance <= size; distance++ {
			for n := 1; n <= size; n++ {
				ring := bytes.Clone(history)
				want := make([]byte, n)
				for i := range want {
					want[i] = ring[(cursor+i+size-distance)%size]
					ring[(cursor+i)%size] = want[i]
				}
				got := make([]byte, n)
				CopyMatch(got, history, cursor, distance)
				if !bytes.Equal(got, want) {
					t.Fatalf("cursor %d distance %d: got %q, want %q", cursor, distance, got, want)
				}
				if cursor+n > size {
					continue
				}
				window := bytes.Clone(history)
				CopyMatch(window[cursor:cursor+n], window, cursor, distance)
				if !bytes.Equal(window, ring) {
					t.Fatalf("in place at %d distance %d: got %q, want %q", cursor, distance, window, ring)
				}
			}
		}
	}
}
