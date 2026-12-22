package egfx

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"log/slog"
	"slices"
	"testing"
)

// fakeH264 returns the pictures a test queued, and records its input.
type fakeH264 struct {
	pics   []*H264Picture
	errs   []error
	inputs [][]byte
	closed int
}

// Decode returns the next queued picture and error.
func (f *fakeH264) Decode(nal []byte) (*H264Picture, error) {
	i := len(f.inputs)
	f.inputs = append(f.inputs, slices.Clone(nal))
	if i < len(f.errs) && f.errs[i] != nil {
		return nil, f.errs[i]
	}
	return f.pics[min(i, len(f.pics)-1)], nil
}

// Close counts the calls.
func (f *fakeH264) Close() { f.closed++ }

// flatPicture is a picture of one colour with padded rows.
func flatPicture(w, h int, y, u, v byte) *H264Picture {
	cw, ch := (w+1)/2, (h+1)/2
	return &H264Picture{
		Width: w, Height: h, YStride: w + 3, UVStride: cw + 1,
		Y: bytes.Repeat([]byte{y}, (w+3)*(h-1)+w),
		U: bytes.Repeat([]byte{u}, (cw+1)*(ch-1)+cw),
		V: bytes.Repeat([]byte{v}, (cw+1)*(ch-1)+cw),
	}
}

// avcUpdate is a WireToSurface1 body for surface 1 with one H.264 update
// for rect.
func avcUpdate(codec uint16, rect image.Rectangle, payload []byte) []byte {
	le := binary.LittleEndian
	b := le.AppendUint16([]byte{1, 0}, codec)
	b = append(b, PixelFormatXRGB8888)
	b = append(b, rectBytes(rect)...)
	return append(le.AppendUint32(b, uint32(len(payload))), payload...)
}

// rectBytes encodes a rectangle's left, top, right and bottom.
func rectBytes(r image.Rectangle) []byte {
	var b []byte
	for _, v := range []int{r.Min.X, r.Min.Y, r.Max.X, r.Max.Y} {
		b = binary.LittleEndian.AppendUint16(b, uint16(v))
	}
	return b
}

// avc420 is an AVC420 payload with the given regions and one NAL byte.
func avc420(nal byte, regions ...image.Rectangle) []byte {
	b := binary.LittleEndian.AppendUint32(nil, uint32(len(regions)))
	for _, r := range regions {
		b = append(b, rectBytes(r)...)
	}
	b = append(b, make([]byte, 2*len(regions))...)
	return append(b, nal)
}

// Colours of the test pictures.
var (
	red   = [4]byte{252, 0, 0, 255} // V stops at 255, just short of full red
	white = [4]byte{255, 255, 255, 255}
	green = [4]byte{0, 255, 0, 255}
)

// pixel returns a pixel of surface 1.
func pixel(h *Handler, x, y int) [4]byte {
	return [4]byte(h.surfaces[1].pixelsAt(image.Pt(x, y)))
}

// TestH264Surface decodes updates onto a white surface: only the listed
// regions change, clipped to the update's rectangle and to a picture
// smaller than the surface, in order with a fill in the same frame.
func TestH264Surface(t *testing.T) {
	h := drawingHandler(t, 8, 8)
	dec := &fakeH264{pics: []*H264Picture{flatPicture(7, 6, 53, 99, 255)}}
	h.SetH264Decoder(func() (H264Decoder, error) { return dec, nil })
	var painted []image.Rectangle
	h.OnBitmap(func(_ uint16, x, y, w, hh int, data []byte) {
		painted = append(painted, image.Rect(x, y, x+w, y+hh))
		if len(data) < 4 {
			t.Errorf("no pixels for %v", painted)
		}
	})
	h.handleStartFrame([]byte{0, 0, 0, 0, 3, 0, 0, 0})
	h.handleWireToSurface1(avcUpdate(CodecAVC420, image.Rect(0, 0, 6, 8),
		avc420(9, image.Rect(1, 1, 3, 3), image.Rect(5, 4, 8, 8), image.Rect(4, 4, 4, 4))))
	h.handleSolidFill(append([]byte{1, 0, 0, 255, 0, 255, 1, 0}, rectBytes(image.Rect(2, 2, 3, 3))...))
	if len(painted) != 0 {
		t.Fatalf("painted %v before the frame ended", painted)
	}
	h.handleEndFrame([]byte{3, 0, 0, 0})
	want := []image.Rectangle{image.Rect(1, 1, 3, 3), image.Rect(5, 4, 6, 6), image.Rect(2, 2, 3, 3)}
	if !slices.Equal(painted, want) {
		t.Errorf("painted %v, want %v", painted, want)
	}
	for _, p := range []struct {
		x, y int
		want [4]byte
	}{
		{0, 0, white}, {1, 1, red}, {2, 1, red}, {2, 2, green}, {3, 3, white}, {5, 4, red}, {5, 5, red}, {6, 5, white}, {5, 6, white},
	} {
		if got := pixel(h, p.x, p.y); got != p.want {
			t.Errorf("pixel (%d,%d) is %v, want %v", p.x, p.y, got, p.want)
		}
	}
}

// TestH264Chroma decodes both pictures of an AVC444 update with the same
// decoder, in order, and shows only the first.
func TestH264Chroma(t *testing.T) {
	h := drawingHandler(t, 4, 4)
	dec := &fakeH264{pics: []*H264Picture{flatPicture(4, 4, 53, 99, 255), flatPicture(4, 4, 0, 0, 0)}}
	h.SetH264Decoder(func() (H264Decoder, error) { return dec, nil })
	whole := image.Rect(0, 0, 4, 4)
	luma := avc420(7, whole)
	payload := append(binary.LittleEndian.AppendUint32(nil, uint32(len(luma))), luma...)
	h.handleWireToSurface1(avcUpdate(CodecAVC444, whole, append(payload, avc420(8, whole)...)))
	if len(dec.inputs) != 2 || dec.inputs[0][0] != 7 || dec.inputs[1][0] != 8 {
		t.Fatalf("the decoder got %v, want both pictures in order", dec.inputs)
	}
	if got := pixel(h, 3, 3); got != red {
		t.Errorf("the surface shows %v, want the first picture's %v", got, red)
	}
}

// TestH264Errors skips a picture that fails, completes nothing, or lacks
// samples, and paints the next one.
func TestH264Errors(t *testing.T) {
	h := drawingHandler(t, 4, 4)
	short := flatPicture(4, 4, 53, 99, 255)
	short.V = short.V[:len(short.V)-1]
	good := flatPicture(4, 4, 53, 99, 255)
	dec := &fakeH264{pics: []*H264Picture{good, good, short, good}, errs: []error{errors.New("damaged"), ErrNoPicture}}
	h.SetH264Decoder(func() (H264Decoder, error) { return dec, nil })
	whole := image.Rect(0, 0, 4, 4)
	for i, want := range [][4]byte{white, white, white, red} {
		h.handleWireToSurface1(avcUpdate(CodecAVC420, whole, avc420(1, whole)))
		if got := pixel(h, 0, 0); got != want {
			t.Errorf("after update %d the surface shows %v, want %v", i, got, want)
		}
	}
}

// TestH264Lifetime gives each surface its own decoder and closes it once,
// when the surface is replaced or deleted, on a graphics reset and with
// the handler.
func TestH264Lifetime(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler))
	defer h.Close()
	var made []*fakeH264
	h.SetH264Decoder(func() (H264Decoder, error) {
		made = append(made, &fakeH264{pics: []*H264Picture{flatPicture(4, 4, 0, 128, 128)}})
		return made[len(made)-1], nil
	})
	whole := image.Rect(0, 0, 4, 4)
	surface := func(id byte) { h.handleCreateSurface([]byte{id, 0, 4, 0, 4, 0, PixelFormatXRGB8888}) }
	update := func(id byte) {
		msg := avcUpdate(CodecAVC420, whole, avc420(1, whole))
		msg[0] = id
		h.handleWireToSurface1(msg)
	}
	surface(1)
	surface(2)
	for _, id := range []byte{1, 2, 1} {
		update(id)
	}
	if len(made) != 2 || len(made[0].inputs) != 2 || len(made[1].inputs) != 1 {
		t.Fatalf("%d decoders for two surfaces", len(made))
	}
	surface(1) // replaces the first
	h.handleDeleteSurface([]byte{2, 0})
	update(1)
	h.handleResetGraphics(make([]byte, 12))
	if made[2].closed != 0 {
		t.Error("a refused graphics reset closed the decoder")
	}
	h.handleResetGraphics([]byte{4, 0, 0, 0, 4, 0, 0, 0, 0, 0, 0, 0})
	if made[2].closed != 1 {
		t.Error("a graphics reset kept the decoder")
	}
	surface(1)
	update(1)
	h.Close()
	h.Close()
	if len(made) != 4 {
		t.Fatalf("made %d decoders, want 4", len(made))
	}
	for i, dec := range made {
		if dec.closed != 1 {
			t.Errorf("decoder %d was closed %d times, want once", i, dec.closed)
		}
	}
}

// TestH264NoDecoder leaves the surface alone when no decoder starts.
func TestH264NoDecoder(t *testing.T) {
	h := drawingHandler(t, 4, 4)
	h.SetH264Decoder(func() (H264Decoder, error) { return nil, errors.New("no memory") })
	h.handleWireToSurface1(avcUpdate(CodecAVC420, image.Rect(0, 0, 4, 4), avc420(1, image.Rect(0, 0, 4, 4))))
	if got := pixel(h, 0, 0); got != white || len(h.h264) != 0 {
		t.Errorf("the surface shows %v with %d decoders, want it unchanged", got, len(h.h264))
	}
}

// TestWriteYUVParallel converts a rectangle large enough for several
// goroutines and compares it with a conversion on one, at an odd offset.
func TestWriteYUVParallel(t *testing.T) {
	const w, height = 801, 603
	pic := flatPicture(w, height, 0, 0, 0)
	for i := range pic.Y {
		pic.Y[i] = byte(i * 7)
	}
	for i := range pic.U {
		pic.U[i], pic.V[i] = byte(i*5), byte(i*3)
	}
	rect := image.Rect(1, 1, w, height)
	if rect.Dx()*rect.Dy() < parallelPixels {
		t.Fatal("the rectangle is too small to share")
	}
	got := &Surface{Width: w, Height: height, Data: make([]byte, w*height*4)}
	want := &Surface{Width: w, Height: height, Data: make([]byte, w*height*4)}
	got.writeYUV(rect, pic)
	want.writeYUVRows(rect, pic)
	if !bytes.Equal(got.Data, want.Data) {
		t.Error("the shared conversion differs from one goroutine's")
	}
	if got.Data[0] != 0 || got.Data[(w+1)*4+3] != 255 {
		t.Error("the conversion missed its rectangle")
	}
}

// BenchmarkWriteYUV converts a full picture of each size.
func BenchmarkWriteYUV(b *testing.B) {
	for _, size := range []struct {
		name string
		w, h uint16
	}{{"1080p", 1920, 1080}, {"4K", 3840, 2160}} {
		b.Run(size.name, func(b *testing.B) {
			w, h := int(size.w), int(size.h)
			pic := flatPicture(w, h, 53, 99, 200)
			s := &Surface{Width: size.w, Height: size.h, Data: make([]byte, w*h*4)}
			b.SetBytes(int64(len(s.Data)))
			for b.Loop() {
				s.writeYUV(s.bounds(), pic)
			}
		})
	}
}
