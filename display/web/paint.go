package web

import (
	"encoding/binary"
	"image"
	"io"
	"math"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display/internal/picture"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
)

// paintQueue belongs to a single tab. The budget covers the source
// data, encoding buffer, video and the tile buffer for a snapshot.
type paintQueue struct {
	batch  []bitmapMsg
	frames [][]byte
	bytes  int
	wire   int

	// Identify a snapshot by connection, without keeping the old
	// client and its framebuffer alive while the socket is blocked.
	source <-chan struct{}
	view   image.Rectangle
}

// registerPaint sends a standalone tab the desktop. Video is enabled
// only after the browser agrees to decode it.
func (s *monitorSession) registerPaint(client *rdp.Client) {
	client.OnPaint(s.beginPaint, func() { s.endPaint(client.FrameStart()) })
	registerBitmaps(client, s.queueBitmaps)
	if !s.video {
		client.OnH264Frame(nil) // an earlier tab may have taken it
		return
	}
	client.OnH264Frame(s.queueVideo)
}

// registerBitmaps borrows decoder rows only for the duration of emit.
// Each tab clips and checks its byte allowance before copying anything.
func registerBitmaps(client *rdp.Client, emit func([]bitmapMsg)) {
	client.OnStridedBitmap(func(x, y, w, h int, data []byte, stride int) {
		if stride > 0 {
			emit([]bitmapMsg{{
				X: x, Y: y, Width: w, Height: h,
				BitsPerPixel: 32, TopDown: true, Data: data, stride: stride,
			}})
		}
	})
	client.OnBitmap(func(u *rdp.BitmapUpdate) {
		emit([]bitmapMsg{{
			X: u.X, Y: u.Y, Width: u.Width, Height: u.Height,
			BitsPerPixel: u.BitsPerPixel, TopDown: u.TopDown, Data: u.Data,
		}})
	})
}

// finish requests a presentation time only after the corresponding
// pixels, including video if the paint contains both.
func (q *paintQueue) finish(start time.Time, timed bool) {
	if timed && len(q.frames) == 0 {
		for i := range q.batch {
			q.batch[i].Frame = start
		}
	}
	if timed && len(q.frames) > 0 {
		q.frames = append(q.frames, frameRequest(frameH264, start))
	}
}

// write keeps picture data charged until the whole paint has gone out.
// One socket write can stall without blocking the other tabs' callbacks.
func (q *paintQueue) write(w io.Writer, host sessionHost) error {
	if q.source != nil {
		client := host.currentClient()
		if client == nil || client.Done() != q.source {
			return nil
		}
		return picture.Stream(client, q.view, q.bytes, snapshotHeader, q.source, func(r image.Rectangle, data []byte) error {
			m := bitmapMsg{X: r.Min.X, Y: r.Min.Y, Width: r.Dx(), Height: r.Dy()}
			if len(m.appendHeader(data[:10])) != snapshotHeader {
				return image.ErrFormat
			}
			_, err := w.Write(binaryFrame(data))
			return err
		})
	}
	if len(q.batch) > 0 {
		buf := make(bitmapBuffer, 0, q.wire)
		if err := buf.writeBatch(w, q.batch); err != nil {
			return err
		}
	}
	for _, frame := range q.frames {
		if _, err := w.Write(frame); err != nil {
			return err
		}
	}
	return nil
}

// copyStridedPixels packs RGBA rows starting at a surface offset. Only
// the visible pixels of the last row need to be present in data.
func copyStridedPixels(width, height int, data []byte, stride int) []byte {
	if width <= 0 || height <= 0 || width > 32768 || height > 32768 {
		return nil
	}
	rowBytes := width * 4
	if stride < rowBytes || len(data) < rowBytes || height-1 > (len(data)-rowBytes)/stride {
		return nil
	}
	out := make([]byte, rowBytes*height)
	for row := range height {
		copy(out[row*rowBytes:], data[row*stride:row*stride+rowBytes])
	}
	return out
}

// h264Size counts the headers, ten bytes per region and the NAL units.
// Reject lengths whose sum would overflow before making a reservation.
func h264Size(f *egfx.H264Frame) int {
	const header = 10 + 14
	if len(f.NALData) > math.MaxInt-header || len(f.Regions) > (math.MaxInt-header-len(f.NALData))/10 {
		return 0
	}
	return header + 10*len(f.Regions) + len(f.NALData)
}

// h264Frame packs the destination rectangle, region table and NAL units
// into an owned WebSocket frame. All coordinates and counts are 16-bit.
func h264Frame(f *egfx.H264Frame) []byte {
	regions := len(f.Regions)
	if f.Left < 0 || f.Left > math.MaxUint16 || f.Top < 0 || f.Top > math.MaxUint16 ||
		f.Right < 0 || f.Right > math.MaxUint16 || f.Bottom < 0 || f.Bottom > math.MaxUint16 ||
		regions > math.MaxUint16 {
		return nil
	}
	size := h264Size(f)
	if size == 0 {
		return nil
	}
	buf := make([]byte, 10, size)
	buf = append(buf, wsMsgH264)
	buf = binary.LittleEndian.AppendUint16(buf, f.SurfaceID)
	buf = append(buf, f.CodecMode)
	buf = binary.LittleEndian.AppendUint16(buf, uint16(f.Left))
	buf = binary.LittleEndian.AppendUint16(buf, uint16(f.Top))
	buf = binary.LittleEndian.AppendUint16(buf, uint16(f.Right))
	buf = binary.LittleEndian.AppendUint16(buf, uint16(f.Bottom))
	buf = binary.LittleEndian.AppendUint16(buf, uint16(regions))
	for _, reg := range f.Regions {
		buf = binary.LittleEndian.AppendUint16(buf, reg.Left)
		buf = binary.LittleEndian.AppendUint16(buf, reg.Top)
		buf = binary.LittleEndian.AppendUint16(buf, reg.Right)
		buf = binary.LittleEndian.AppendUint16(buf, reg.Bottom)
		buf = append(buf, reg.QPVal, reg.QualityVal)
	}
	return binaryFrame(append(buf, f.NALData...))
}
