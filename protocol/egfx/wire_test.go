package egfx

import (
	"bytes"
	"encoding/binary"
	"image"
	"log/slog"
	"slices"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/protocol/clearcodec"
)

// FuzzWireBitmap checks raw updates against a pixel-by-pixel reference.
func FuzzWireBitmap(f *testing.F) {
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler))
	f.Cleanup(h.Close)
	h.handleCreateSurface([]byte{1, 0, 3, 0, 2, 0, PixelFormatXRGB8888})
	h.handleMapSurfaceToOutput([]byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	pixels := h.surfaces[1].Data
	var calls int
	h.OnBitmap(func(uint16, int, int, int, int, []byte) { calls++ })
	f.Add(uint16(1), uint16(0), uint16(2), uint16(2), uint32(8), []byte{1, 2, 3, 4, 5, 6, 7, 8})
	f.Add(uint16(2), uint16(1), uint16(3), uint16(2), uint32(3), []byte{1, 2, 3, 4})
	f.Add(uint16(3), uint16(0), uint16(4), uint16(1), uint32(4), []byte{1, 2, 3, 4})
	f.Add(uint16(0), uint16(0), uint16(1), uint16(1), ^uint32(0), []byte{1, 2, 3, 4})
	f.Fuzz(func(t *testing.T, left, top, right, bottom uint16, n uint32, data []byte) {
		clear(pixels)
		calls = 0
		wire := []byte{1, 0, CodecUncompressed, 0, PixelFormatXRGB8888}
		for _, v := range [...]uint16{left, top, right, bottom} {
			wire = binary.LittleEndian.AppendUint16(wire, v)
		}
		wire = binary.LittleEndian.AppendUint32(wire, n)
		h.handleWireToSurface1(append(wire, data...))

		want := make([]byte, 24)
		wantCalls := 0
		if left < right && top < bottom && right <= 3 && bottom <= 2 &&
			uint64(n) <= uint64(len(data)) && n >= uint32((right-left)*(bottom-top)*4) {
			wantCalls = 1
			for y := top; y < bottom; y++ {
				for x := left; x < right; x++ {
					copy(want[(3*y+x)*4:], []byte{data[2], data[1], data[0], 255})
					data = data[4:]
				}
			}
		}
		if calls != wantCalls || !bytes.Equal(pixels, want) {
			t.Fatalf("got %d updates %x, want %d updates %x", calls, pixels, wantCalls, want)
		}
	})
}

// TestProgressiveRegions checks fresh and cached tiles across contexts.
func TestProgressiveRegions(t *testing.T) {
	h := drawingHandler(t, 3, 2)
	var updates []image.Rectangle
	h.OnBitmap(func(_ uint16, x, y, w, height int, _ []byte) {
		updates = append(updates, image.Rect(x, y, x+w, y+height))
	})
	// One simple tile with zero coefficients yields neutral gray.
	h.handleWireToSurface2([]byte{
		1, 0, CodecProgressive, 0, 7, 0, 0, 0, PixelFormatXRGB8888, 48, 0, 0, 0,
		0xc4, 0xcc, 48, 0, 0, 0,
		64, 1, 0, 0, 0, 0, 1, 0, 22, 0, 0, 0,
		1, 0, 0, 0, 1, 0, 1, 0,
		0xc5, 0xcc, 22, 0, 0, 0,
		0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
	})
	// The next update reuses that tile for two disjoint pieces. The
	// second rectangle extends past both edges of the surface.
	h.handleWireToSurface2([]byte{
		1, 0, CodecProgressive, 0, 8, 0, 0, 0, PixelFormatXRGB8888, 34, 0, 0, 0,
		0xc4, 0xcc, 34, 0, 0, 0,
		64, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
		0, 0, 1, 0, 1, 0, 1, 0,
		2, 0, 1, 0, 4, 0, 3, 0,
	})
	want := []image.Rectangle{image.Rect(1, 0, 2, 1), image.Rect(0, 1, 1, 2), image.Rect(2, 1, 3, 2)}
	if !slices.Equal(updates, want) {
		t.Fatalf("progressive updates = %v, want %v", updates, want)
	}
	expected := bytes.Repeat([]byte{255}, 24)
	for _, i := range []int{1, 3, 5} {
		copy(expected[i*4:], []byte{128, 128, 128, 255})
	}
	if got := h.surfaces[1].Data; !bytes.Equal(got, expected) {
		t.Fatalf("progressive pixels = %x, want %x", got, expected)
	}
}

// TestCompressedRows checks packed and strided callbacks at the last pixel.
func TestCompressedRows(t *testing.T) {
	h := drawingHandler(t, 3, 2)
	h.SetClearCodecDecoder(clearcodec.New(h.log))
	var packed, strided [][]byte
	h.OnBitmap(func(_ uint16, _, _, _, _ int, data []byte) {
		packed = append(packed, bytes.Clone(data))
	})
	h.OnStridedBitmap(func(_ uint16, x, y, w, height int, data []byte, stride int) {
		if x != 2 || y != 0 || w != 1 || height != 2 || stride != 12 || len(data) < stride+4 {
			t.Fatalf("strided crop at (%d,%d), size %dx%d, stride %d, bytes %d", x, y, w, height, stride, len(data))
		}
		strided = append(strided, slices.Concat(data[:4], data[stride:stride+4]))
	})
	h.handleWireToSurface1([]byte{
		1, 0, CodecPlanar, 0, PixelFormatXRGB8888,
		2, 0, 0, 0, 3, 0, 2, 0, 7, 0, 0, 0,
		0x20, 1, 4, 2, 5, 3, 6,
	})
	h.handleWireToSurface1([]byte{
		1, 0, CodecClearCodec, 0, PixelFormatXRGB8888,
		2, 0, 0, 0, 3, 0, 2, 0, 18, 0, 0, 0,
		0, 0, 4, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 9, 8, 7, 2,
	})
	want := [][]byte{{1, 2, 3, 255, 4, 5, 6, 255}, {7, 8, 9, 255, 7, 8, 9, 255}}
	if !slices.EqualFunc(packed, want, bytes.Equal) || !slices.EqualFunc(strided, want, bytes.Equal) {
		t.Fatalf("packed %x, strided %x, want %x", packed, strided, want)
	}
}

// TestCommandLengths checks that an incomplete command stops dispatch.
func TestCommandLengths(t *testing.T) {
	h := drawingHandler(t, 1, 1)
	packet := []byte{
		0xe0, 0x04, // Single uncompressed ZGFX segment.
		CmdCreateSurface, 0, 0, 0, 15, 0, 0, 0, 2, 0, 2, 0, 1, 0, PixelFormatXRGB8888,
		CmdDeleteSurface, 0, 0, 0, 0xff, 0xff, 0xff, 0xff, 1, 0,
	}
	h.ProcessPDU(packet)
	if h.surfaces[2] == nil || h.surfaces[1] == nil {
		t.Fatal("expected creation before invalid length and no deletion")
	}
	binary.LittleEndian.PutUint32(packet[21:25], 10)
	h.ProcessPDU(packet)
	if h.surfaces[2] == nil || h.surfaces[1] != nil {
		t.Fatal("complete final command did not delete surface 1")
	}
}
