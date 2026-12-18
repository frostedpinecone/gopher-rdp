package egfx

import (
	"bytes"
	"image"
	"log/slog"
	"slices"
	"testing"
)

// drawingHandler creates a white surface in slot 1 and stops ACKs on exit.
func drawingHandler(t *testing.T, width, height byte) *Handler {
	t.Helper()
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler))
	t.Cleanup(h.Close)
	h.handleCreateSurface([]byte{1, 0, width, 0, height, 0, PixelFormatXRGB8888})
	if h.surfaces[1] == nil {
		t.Fatal("missing drawing surface")
	}
	return h
}

// TestCopyDestinations checks row boundaries, strides and invalidations.
func TestCopyDestinations(t *testing.T) {
	for _, source := range []string{"surface", "cache"} {
		t.Run(source, func(t *testing.T) {
			h := drawingHandler(t, 4, 4)
			h.handleCreateSurface([]byte{2, 0, 3, 0, 3, 0, PixelFormatXRGB8888})
			// Crop a 2x2 square with a different value in every pixel.
			src := h.surfaces[2].Data
			copy(src[16:24], []byte{1, 2, 3, 4, 5, 6, 7, 8})
			copy(src[28:36], []byte{9, 10, 11, 12, 13, 14, 15, 16})
			want := bytes.Repeat([]byte{255}, 4*4*4)
			copy(want[40:48], src[16:24])
			copy(want[56:64], src[28:36])
			var updates []image.Rectangle
			h.OnBitmap(func(_ uint16, x, y, w, height int, _ []byte) {
				updates = append(updates, image.Rect(x, y, x+w, y+height))
			})

			// Cross the right edge, then the bottom, then fit exactly.
			points := []byte{3, 0, 3, 0, 0, 0, 0, 0, 3, 0, 2, 0, 2, 0}
			if source == "surface" {
				h.handleSurfaceToSurface(append([]byte{2, 0, 1, 0, 1, 0, 1, 0, 3, 0, 3, 0}, points...))
			} else {
				h.handleSurfaceToCache([]byte{2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 5, 0, 1, 0, 1, 0, 3, 0, 3, 0})
				clear(src)
				h.handleCacheToSurface(append([]byte{5, 0, 1, 0}, points...))
			}
			if got := h.surfaces[1].Data; !bytes.Equal(got, want) {
				t.Fatalf("destination pixels = %x, want %x", got, want)
			}
			if !slices.Equal(updates, []image.Rectangle{image.Rect(2, 2, 4, 4)}) {
				t.Fatalf("dirty rectangles = %v, want only the last destination", updates)
			}
		})
	}
}

// TestCopySnapshot checks that every point sees the original source.
func TestCopySnapshot(t *testing.T) {
	h := drawingHandler(t, 3, 2)
	pixels := h.surfaces[1].Data
	pixels[0], pixels[4], pixels[8] = 1, 2, 3
	h.handleSurfaceToSurface([]byte{
		1, 0, 1, 0, 0, 0, 0, 0, 2, 0, 1, 0,
		2, 0, 1, 0, 0, 0, 0, 0, 1, 0,
	})
	if got := [4]byte{pixels[4], pixels[8], pixels[12], pixels[16]}; got != [4]byte{1, 2, 1, 2} {
		t.Fatalf("overlapping destinations = %v, want both copies of [1 2]", got)
	}
}

// TestTruncatedDrawLists checks for writes before the last item arrives.
func TestTruncatedDrawLists(t *testing.T) {
	h := drawingHandler(t, 3, 1)
	pixels := h.surfaces[1].Data
	pixels[0] = 3
	h.handleSurfaceToCache([]byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 5, 0, 0, 0, 0, 0, 1, 0, 1, 0})
	before := bytes.Clone(pixels)
	calls := 0
	h.OnBitmap(func(uint16, int, int, int, int, []byte) { calls++ })
	for _, tc := range []struct {
		name string
		draw func([]byte)
		data []byte
	}{
		{"fill", h.handleSolidFill, []byte{
			1, 0, 1, 2, 3, 0, 2, 0, 1, 0, 0, 0, 2, 0, 1, 0, 2, 0, 0, 0, 3, 0, 1, 0,
		}},
		{"surface", h.handleSurfaceToSurface, []byte{
			1, 0, 1, 0, 0, 0, 0, 0, 1, 0, 1, 0, 2, 0, 1, 0, 0, 0, 2, 0, 0, 0,
		}},
		{"cache", h.handleCacheToSurface, []byte{
			5, 0, 1, 0, 2, 0, 1, 0, 0, 0, 2, 0, 0, 0,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copy(pixels, before)
			calls = 0
			tc.draw(tc.data)
			if calls != 2 || pixels[4] != 3 || pixels[8] != 3 {
				t.Fatalf("complete list drew %d updates, pixels %x", calls, pixels)
			}
			copy(pixels, before)
			calls = 0
			tc.draw(tc.data[:len(tc.data)-1])
			if calls != 0 || !bytes.Equal(pixels, before) {
				t.Fatalf("truncated list drew %d updates, pixels %x", calls, pixels)
			}
		})
	}
}
