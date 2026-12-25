package egfx

import (
	"bytes"
	"image"
	"log/slog"
	"slices"
	"sync"
	"testing"
)

// TestOffscreenSurface distinguishes a mapping at zero from no mapping.
// Stored pixels must still be available as the source of a later copy.
func TestOffscreenSurface(t *testing.T) {
	h := drawingHandler(t, 1, 1)
	h.handleCreateSurface([]byte{2, 0, 1, 0, 1, 0, 32})
	var packed, strided []byte
	h.OnBitmap(func(_ uint16, _, _, _, _ int, data []byte) { packed = append(packed, data[0]) })
	h.OnStridedBitmap(func(_ uint16, _, _, _, _ int, data []byte, _ int) { strided = append(strided, data[0]) })
	fill := func(id, red byte) {
		h.handleSolidFill([]byte{id, 0, 0, 0, red, 255, 1, 0, 0, 0, 0, 0, 1, 0, 1, 0})
	}
	fill(1, 11)
	fill(2, 22)
	if !bytes.Equal(packed, []byte{11}) || !bytes.Equal(strided, packed) {
		t.Errorf("before copy: packed %v, strided %v", packed, strided)
	}
	h.handleSurfaceToSurface([]byte{2, 0, 1, 0, 0, 0, 0, 0, 1, 0, 1, 0, 1, 0, 0, 0, 0, 0})
	if !bytes.Equal(packed, []byte{11, 22}) || !bytes.Equal(strided, packed) {
		t.Errorf("after copy: packed %v, strided %v", packed, strided)
	}
}

// TestDeferredOutput follows the mapping at presentation and discards
// pending output when the surface is deleted and its ID reused.
func TestDeferredOutput(t *testing.T) {
	h := drawingHandler(t, 1, 1)
	var bitmaps, video []int
	h.OnBitmap(func(_ uint16, x, _, _, _ int, _ []byte) { bitmaps = append(bitmaps, x) })
	h.OnH264Frame(func(f *H264Frame) { video = append(video, f.OutputOriginX) })
	mapTo := func(x byte) { h.handleMapSurfaceToOutput([]byte{1, 0, 0, 0, x, 0, 0, 0, 0, 0, 0, 0}) }
	draw := func() {
		h.handleSolidFill([]byte{1, 0, 0, 0, 22, 255, 1, 0, 0, 0, 0, 0, 1, 0, 1, 0})
		h.handleAVC(1, CodecAVC420, image.Rect(0, 0, 1, 1), []byte{0, 0, 0, 0, 0x65})
	}
	h.handleDeleteSurface([]byte{1, 0})
	h.handleCreateSurface([]byte{1, 0, 1, 0, 1, 0, 32})
	draw()
	mapTo(0)
	draw()
	mapTo(3)
	h.handleStartFrame([]byte{0, 0, 0, 0, 1, 0, 0, 0})
	draw()
	mapTo(5)
	h.handleEndFrame([]byte{1, 0, 0, 0})
	h.handleStartFrame([]byte{0, 0, 0, 0, 2, 0, 0, 0})
	draw()
	h.handleDeleteSurface([]byte{1, 0})
	h.handleCreateSurface([]byte{1, 0, 1, 0, 1, 0, 32})
	mapTo(7)
	h.handleEndFrame([]byte{2, 0, 0, 0})
	draw()
	if !slices.Equal(bitmaps, []int{0, 5, 7}) || !slices.Equal(video, bitmaps) {
		t.Fatalf("bitmap origins %v, video origins %v, want [0 5 7]", bitmaps, video)
	}
}

// TestSurfaceSnapshot checks pixel and map changes against concurrent
// dumps. A paint callback may itself inspect the updated surface.
func TestSurfaceSnapshot(t *testing.T) {
	h := drawingHandler(t, 2, 1)
	want := bytes.Repeat([]byte{1, 2, 3, 255}, 2)
	white := bytes.Repeat([]byte{255}, 8)
	var painted []byte
	h.OnBitmap(func(_ uint16, _, _, _, _ int, _ []byte) { painted = h.DumpSurfaces()[1].Data })
	var wg sync.WaitGroup
	wg.Go(func() {
		h.handleSolidFill([]byte{1, 0, 3, 2, 1, 255, 1, 0, 0, 0, 0, 0, 2, 0, 1, 0})
	})
	got := h.DumpSurfaces()[1].Data
	wg.Wait()
	if !bytes.Equal(painted, want) || !bytes.Equal(got, white) && !bytes.Equal(got, want) {
		t.Fatalf("snapshot %x, callback %x", got, painted)
	}
	wg.Go(func() {
		h.handleDeleteSurface([]byte{1, 0})
		h.handleCreateSurface([]byte{1, 0, 1, 0, 1, 0, 32})
		h.handleResetGraphics([]byte{4, 0, 0, 0, 4, 0, 0, 0, 0, 0, 0, 0})
	})
	s, ok := h.DumpSurfaces()[1]
	wg.Wait()
	if ok && !bytes.Equal(s.Data, want) && !bytes.Equal(s.Data, white[:4]) {
		t.Fatalf("unexpected replacement %x", s.Data)
	}
	if len(h.DumpSurfaces()) != 0 || !bytes.Equal(painted, want) {
		t.Fatalf("reset left surfaces or changed saved pixels %x", painted)
	}
}

// drawingHandler maps a white surface in slot 1 and stops ACKs on exit.
func drawingHandler(t *testing.T, width, height byte) *Handler {
	t.Helper()
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler))
	t.Cleanup(h.Close)
	h.handleCreateSurface([]byte{1, 0, width, 0, height, 0, PixelFormatXRGB8888})
	h.handleMapSurfaceToOutput([]byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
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
