package web

import (
	"encoding/binary"
	"log/slog"
	"math"
	"slices"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
)

// paintQueue collects a whole paint before queuing it. Updates outside a
// paint are delivered immediately. The client's receive goroutine, which
// runs every drawing callback, is its only user.
type paintQueue struct {
	client *rdp.Client
	send   func([]bitmapMsg)
	video  chan<- []byte
	log    *slog.Logger

	inPaint bool
	batch   []bitmapMsg
	frames  [][]byte
}

// registerPaint sends what the client draws to a viewer. Only standalone
// viewers use WebCodecs, and only with a page that decodes H.264: video is
// nil without.
func registerPaint(client *rdp.Client, send func([]bitmapMsg), video chan<- []byte, log *slog.Logger) {
	q := &paintQueue{client: client, send: send, video: video, log: log}
	client.OnPaint(q.begin, q.end)
	registerBitmaps(client, q.bitmap)
	if video == nil {
		client.OnH264Frame(nil) // an earlier tab may have taken it
		return
	}
	client.OnH264Frame(q.h264)
}

// begin starts a paint.
func (q *paintQueue) begin() {
	q.inPaint = true
	q.batch = nil
	q.frames = q.frames[:0]
}

// end queues a paint's bitmaps and H.264, and asks the page when it has
// shown them if someone wants the times.
func (q *paintQueue) end() {
	q.inPaint = false
	start, timed := q.client.FrameStart()
	if timed && len(q.frames) == 0 {
		for i := range q.batch {
			q.batch[i].Frame = start
		}
	}
	if len(q.batch) > 0 {
		q.send(q.batch)
		q.batch = nil
	}
	if timed && len(q.frames) > 0 {
		q.frames = append(q.frames, frameRequest(frameH264, start))
	}
	for _, frame := range q.frames {
		q.queueVideo(frame)
	}
	clear(q.frames)
	q.frames = q.frames[:0]
}

// bitmap adds a rectangle to the paint.
func (q *paintQueue) bitmap(msg bitmapMsg) {
	if q.inPaint {
		q.batch = append(q.batch, msg)
	} else {
		q.send([]bitmapMsg{msg})
	}
}

// h264 adds an H.264 picture to the paint.
func (q *paintQueue) h264(f *egfx.H264Frame) {
	frame := h264Frame(f)
	if frame == nil {
		q.log.Warn("H.264 frame metadata out of range")
		return
	}
	if q.inPaint {
		q.frames = append(q.frames, frame)
	} else {
		q.queueVideo(frame)
	}
}

// queueVideo queues a WebSocket frame unless the viewer has fallen behind.
func (q *paintQueue) queueVideo(frame []byte) {
	select {
	case q.video <- frame:
	default:
		q.log.Debug("H.264 frame dropped, channel full")
	}
}

// registerBitmaps copies decoder-owned pixels before the next update.
func registerBitmaps(client *rdp.Client, emit func(bitmapMsg)) {
	client.OnStridedBitmap(func(x, y, w, h int, data []byte, stride int) {
		if pixels := copyStridedPixels(w, h, data, stride); pixels != nil {
			emit(bitmapMsg{
				X: x, Y: y, Width: w, Height: h,
				BitsPerPixel: 32, TopDown: true, Data: pixels,
			})
		}
	})
	client.OnBitmap(func(u *rdp.BitmapUpdate) {
		emit(bitmapMsg{
			X: u.X, Y: u.Y, Width: u.Width, Height: u.Height,
			BitsPerPixel: u.BitsPerPixel, TopDown: u.TopDown, Data: slices.Clone(u.Data),
		})
	})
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

// h264Frame packs the destination rectangle, region table and NAL units
// into an owned WebSocket frame. All coordinates and counts are 16-bit.
func h264Frame(f *egfx.H264Frame) []byte {
	regions := len(f.Regions)
	if f.Left < 0 || f.Left > math.MaxUint16 || f.Top < 0 || f.Top > math.MaxUint16 ||
		f.Right < 0 || f.Right > math.MaxUint16 || f.Bottom < 0 || f.Bottom > math.MaxUint16 ||
		regions > math.MaxUint16 {
		return nil
	}
	size := 10 + 14 + 10*regions
	if len(f.NALData) > math.MaxInt-size {
		return nil
	}
	buf := make([]byte, 10, size+len(f.NALData))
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
