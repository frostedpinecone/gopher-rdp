package egfx

import (
	"context"
	"errors"
	"image"
	"log/slog"
	"runtime"
	"sync"
)

// H264Picture is a decoded picture in planar YUV 4:2:0. The chroma planes
// have half the width and height, rounded up. The planes belong to the
// decoder and stay valid until its next call.
type H264Picture struct {
	Width, Height     int
	Y, U, V           []byte
	YStride, UVStride int // bytes per row
}

// valid reports whether the planes hold every sample of the picture.
func (p *H264Picture) valid() bool {
	if p.Width <= 0 || p.Height <= 0 {
		return false
	}
	cw, ch := (p.Width+1)/2, (p.Height+1)/2
	return p.YStride >= p.Width && p.UVStride >= cw &&
		len(p.Y) >= p.YStride*(p.Height-1)+p.Width &&
		min(len(p.U), len(p.V)) >= p.UVStride*(ch-1)+cw
}

// ErrNoPicture reports that NAL units were taken but completed no picture.
var ErrNoPicture = errors.New("no H.264 picture yet")

// H264Decoder decodes one H.264 stream. One goroutine at a time uses it.
type H264Decoder interface {
	// Decode takes the NAL units of one picture, each behind a start
	// code, and returns that picture, or [ErrNoPicture] when the units
	// complete none.
	Decode(nal []byte) (*H264Picture, error)
	// Close releases the decoder and its last picture.
	Close()
}

// SetH264Decoder makes the handler decode H.264 onto its surfaces, like
// the other codecs, instead of calling the OnH264Frame callback. It calls
// create for each surface that gets H.264, since each has its own stream.
func (h *Handler) SetH264Decoder(create func() (H264Decoder, error)) {
	h.newH264 = create
}

// dropH264 closes the decoder of a surface, if it has one.
func (h *Handler) dropH264(surfID uint16) {
	if dec := h.h264[surfID]; dec != nil {
		dec.Close()
		delete(h.h264, surfID)
	}
}

// closeH264 closes the decoders of every surface.
func (h *Handler) closeH264() {
	for _, dec := range h.h264 {
		dec.Close()
	}
	clear(h.h264)
}

// decodeH264 decodes the frames of one update and paints the regions they
// list, inside the update's rectangle. An AVC444 update's second picture
// holds extra chroma. It is decoded, since later pictures of the stream
// can refer to it, but not shown.
func (h *Handler) decodeH264(rect image.Rectangle, frames []*H264Frame) {
	for _, frame := range frames {
		dec := h.h264[frame.SurfaceID]
		if dec == nil {
			var err error
			if dec, err = h.newH264(); err != nil {
				h.log.LogAttrs(context.Background(), slog.LevelError, "cannot create an H.264 decoder", slog.Any("err", err))
				return
			}
			h.h264[frame.SurfaceID] = dec
		}
		pic, err := dec.Decode(frame.NALData)
		if errors.Is(err, ErrNoPicture) {
			continue
		}
		if err != nil {
			h.log.LogAttrs(context.Background(), slog.LevelError, "H.264 decode error", slog.Int("surfaceId", int(frame.SurfaceID)),
				slog.Int("codecMode", int(frame.CodecMode)), slog.Any("err", err))
			continue
		}
		if frame.CodecMode != 2 && pic.valid() {
			h.paintH264(rect, frame, pic)
		}
	}
}

// paintH264 paints the frame's regions from its decoded picture. The rest
// of the picture can be stale.
func (h *Handler) paintH264(rect image.Rectangle, frame *H264Frame, pic *H264Picture) {
	visible := rect.Intersect(image.Rect(0, 0, pic.Width, pic.Height))
	for _, r := range frame.Regions {
		region := image.Rectangle{
			Min: image.Pt(int(r.Left), int(r.Top)), Max: image.Pt(int(r.Right), int(r.Bottom)),
		}.Intersect(visible)
		if region.Empty() {
			continue
		}
		h.surfaceMu.Lock()
		h.surfaces[frame.SurfaceID].writeYUV(region, pic)
		h.surfaceMu.Unlock()
		h.notifyBitmap(frame.SurfaceID, region)
	}
}

// parallelPixels is the size from which a rectangle's colour conversion
// is worth sharing between goroutines.
const parallelPixels = 256 << 10

// writeYUV converts a rectangle of pic to opaque RGBA at the same place
// on the surface. The caller has clipped rect to both.
func (s *Surface) writeYUV(rect image.Rectangle, pic *H264Picture) {
	workers := 1
	if rect.Dx()*rect.Dy() >= parallelPixels {
		workers = min(runtime.GOMAXPROCS(0), 4)
	}
	if workers == 1 {
		s.writeYUVRows(rect, pic)
		return
	}
	var wg sync.WaitGroup
	for i := range workers {
		part := rect
		part.Min.Y = rect.Min.Y + rect.Dy()*i/workers
		part.Max.Y = rect.Min.Y + rect.Dy()*(i+1)/workers
		wg.Go(func() { s.writeYUVRows(part, pic) })
	}
	wg.Wait()
}

// writeYUVRows converts with the full-range BT.709 matrix that the
// protocol prescribes (MS-RDPEGFX 3.3.8.3.1), in units of 1/256.
func (s *Surface) writeYUVRows(rect image.Rectangle, pic *H264Picture) {
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		dst := s.pixelsAt(image.Pt(rect.Min.X, y))[:rect.Dx()*4]
		luma := pic.Y[y*pic.YStride+rect.Min.X:][:rect.Dx()]
		u, v := pic.U[y/2*pic.UVStride:], pic.V[y/2*pic.UVStride:]
		for i, sample := range luma {
			c := (rect.Min.X + i) / 2
			l, cb, cr := int32(sample)<<8, int32(u[c])-128, int32(v[c])-128
			px := dst[4*i:][:4]
			px[0] = clampByte((l + 403*cr) >> 8)
			px[1] = clampByte((l - 48*cb - 120*cr) >> 8)
			px[2] = clampByte((l + 475*cb) >> 8)
			px[3] = 0xff
		}
	}
}

// clampByte limits v to a byte.
func clampByte(v int32) byte {
	return byte(min(max(v, 0), 255))
}
