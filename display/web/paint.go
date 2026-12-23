package web

import (
	"encoding/binary"
	"log/slog"
	"math"
	"slices"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
)

// registerPaint collects a whole paint before queuing it. Updates outside
// a paint are delivered immediately. Only standalone viewers use WebCodecs,
// and only with a page that decodes H.264: video is nil without.
func registerPaint(client *rdp.Client, send func([]bitmapMsg), video chan<- []byte, log *slog.Logger) {
	var inPaint bool
	var batch []bitmapMsg
	var frames [][]byte
	queueVideo := func(frame []byte) {
		select {
		case video <- frame:
		default:
			log.Debug("H.264 frame dropped, channel full")
		}
	}
	client.OnPaint(func() {
		inPaint = true
		batch = nil
		frames = frames[:0]
	}, func() {
		inPaint = false
		if len(batch) > 0 {
			send(batch)
			batch = nil
		}
		for _, frame := range frames {
			queueVideo(frame)
		}
		clear(frames)
		frames = frames[:0]
	})

	registerBitmaps(client, func(msg bitmapMsg) {
		if inPaint {
			batch = append(batch, msg)
		} else {
			send([]bitmapMsg{msg})
		}
	})
	if video == nil {
		client.OnH264Frame(nil) // an earlier tab may have taken it
		return
	}
	client.OnH264Frame(func(f *egfx.H264Frame) {
		frame := h264Frame(f)
		if frame == nil {
			log.Warn("H.264 frame metadata out of range")
			return
		}
		if inPaint {
			frames = append(frames, frame)
		} else {
			queueVideo(frame)
		}
	})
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
