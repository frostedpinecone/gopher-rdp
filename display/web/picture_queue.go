package web

import (
	"image"
	"math"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
)

// Bound the rectangle metadata as well as payloads. Keep the existing
// 64-frame video limit across all outstanding paints on the tab.
const (
	maxQueuedRects = 4096
	maxQueuedVideo = 64
	snapshotHeader = 10 + 9 // WebSocket and rectangle headers
)

// visible locates the borrowed pixels to charge and copy for a tab.
func (m bitmapMsg) visible(mon MonitorRect) image.Rectangle {
	if m.Width <= 0 || m.Height <= 0 || m.Width > 32768 || m.Height > 32768 {
		return image.Rectangle{}
	}
	r := image.Rect(m.X, m.Y, m.X+m.Width, m.Y+m.Height)
	return r.Intersect(image.Rect(mon.X, mon.Y, mon.X+mon.Width, mon.Y+mon.Height))
}

// beginPaint collects updates until the end of the paint.
func (s *monitorSession) beginPaint() {
	s.paintMu.Lock()
	s.painting = true
	s.paintMu.Unlock()
}

// endPaint publishes the whole paint or a single redraw request.
func (s *monitorSession) endPaint(start time.Time, timed bool) {
	s.paintMu.Lock()
	defer s.paintMu.Unlock()
	s.painting = false
	if s.wake {
		s.wake = false
		s.bitmapCh <- nil
	} else {
		s.publish(start, timed)
	}
}

// accepting reports whether an update is still useful. A closed or
// replaced tab never starts another paint, even from a late callback.
func (s *monitorSession) accepting() bool {
	select {
	case <-s.conn.done:
		return false
	default:
		return !s.gap
	}
}

// queueBitmaps takes the whole drawing for a standalone tab.
func (s *monitorSession) queueBitmaps(batch []bitmapMsg) {
	s.addBitmaps(batch, MonitorRect{Width: math.MaxUint16, Height: math.MaxUint16})
}

// addBitmaps admits only the part of each rectangle on this monitor.
func (s *monitorSession) addBitmaps(batch []bitmapMsg, part MonitorRect) {
	s.paintMu.Lock()
	defer s.paintMu.Unlock()
	for _, msg := range batch {
		if !s.accepting() {
			return
		}
		s.addBitmap(msg, part)
	}
	if !s.painting {
		s.publish(time.Time{}, false)
	}
}

// addBitmap budgets the clipped source and its encoded RGBA copy. Use
// the dimensions only after checking that the products fit the budget.
func (s *monitorSession) addBitmap(msg bitmapMsg, part MonitorRect) {
	area := msg.visible(part)
	bpp := msg.pixelBytes()
	if area.Empty() || bpp == 0 {
		return
	}
	header := 9
	if len(s.current.batch) == 0 {
		header += 10
	}
	size := s.pictures.Size(area.Dx(), area.Dy(), header, bpp+4)
	if s.rects >= maxQueuedRects || !s.pictures.Take(size) {
		s.overflow()
		return
	}
	clipped, ok := clipBitmapToMonitor(msg, part)
	if !ok {
		s.pictures.Used -= size
		return
	}
	s.current.batch = append(s.current.batch, clipped)
	s.current.bytes += size
	s.current.wire += header + area.Dx()*area.Dy()*4
	s.rects++
}

// queueVideo reserves space before copying NAL units. Missing pictures
// invalidate later video even if those later frames would fit.
func (s *monitorSession) queueVideo(f *egfx.H264Frame) {
	size := h264Size(f)
	s.paintMu.Lock()
	defer s.paintMu.Unlock()
	if !s.accepting() {
		return
	}
	if s.frames >= maxQueuedVideo || !s.pictures.Take(size) {
		s.overflow()
		return
	}
	frame := h264Frame(f)
	if frame == nil {
		s.pictures.Used -= size
		s.log.Warn("H.264 frame metadata out of range")
		return
	}
	s.current.frames = append(s.current.frames, frame)
	s.current.bytes += size
	s.frames++
	if !s.painting {
		s.publish(time.Time{}, false)
	}
}

// publish transfers the completed paint and its reservation to the
// sender. All producers take paintMu, so a free slot stays free.
func (s *monitorSession) publish(start time.Time, timed bool) {
	if s.current.bytes == 0 {
		return
	}
	if len(s.bitmapCh) == cap(s.bitmapCh) {
		s.overflow()
		return
	}
	if timed {
		const request = 10 + frameRequestSize
		if len(s.current.frames) != 0 && s.frames >= maxQueuedVideo || !s.pictures.Take(request) {
			s.overflow()
			return
		}
		s.current.bytes += request
		if len(s.current.frames) != 0 {
			s.frames++
		}
	}
	s.current.finish(start, timed)
	paint := s.current
	s.current = paintQueue{}
	s.bitmapCh <- &paint
}

// release returns the storage reserved for one paint under paintMu.
func (s *monitorSession) release(q *paintQueue) {
	s.pictures.Used -= q.bytes
	s.rects -= len(q.batch)
	s.frames -= len(q.frames)
}

// discardPictures drops all waiting data under paintMu. A sender
// already writing keeps its own reservation until the write returns.
func (s *monitorSession) discardPictures() {
	s.release(&s.current)
	s.current = paintQueue{}
	for {
		select {
		case q := <-s.bitmapCh:
			if q != nil {
				s.release(q)
			}
		default:
			return
		}
	}
}

// overflow replaces a gap in either stream with one redraw marker.
// Never ask the client to restart graphics from its drawing callback.
func (s *monitorSession) overflow() {
	s.gap = true
	before := s.rects + s.frames
	s.discardPictures()
	lost := 1 + before - s.rects - s.frames
	s.dropped += lost
	if s.dropped%100 < lost {
		s.log.Warn("dropped picture updates", "count", s.dropped)
	}
	if s.painting {
		s.wake = true
	} else {
		s.bitmapCh <- nil
	}
}

// retirePictures releases both completed and partly assembled paints.
func (s *monitorSession) retirePictures() {
	s.paintMu.Lock()
	defer s.paintMu.Unlock()
	s.wake = false
	s.discardPictures()
}

// recoverPicture lets the host check ownership before requesting a
// snapshot and, for forwarded video, a fresh graphics stream.
func (s *monitorSession) recoverPicture() {
	s.paintMu.Lock()
	s.gap = false
	open := s.accepting()
	s.paintMu.Unlock()
	if open {
		s.host.redraw(s)
	}
}

// queueDesktop orders a snapshot ahead of later paints. The sender
// reads just the visible monitor, in pieces that fit the reservation.
// Return the current desktop size, or zeroes between connections.
func (s *monitorSession) queueDesktop(client *rdp.Client, part *MonitorRect) (width, height int) {
	source := client.Done()
	s.paintMu.Lock()
	defer s.paintMu.Unlock()
	width, height = client.FramebufferDims()
	view := image.Rect(0, 0, width, height)
	if part != nil {
		view = view.Intersect(image.Rect(part.X, part.Y, part.X+part.Width, part.Y+part.Height))
	}
	if view.Empty() || !s.accepting() {
		return width, height
	}
	if len(s.bitmapCh) == cap(s.bitmapCh) {
		s.overflow()
		return width, height
	}
	n := s.pictures.ReserveTile(s.pictures.Size(view.Dx(), view.Dy(), snapshotHeader, 4))
	if n == 0 {
		s.overflow()
		return width, height
	}
	s.bitmapCh <- &paintQueue{source: source, view: view, bytes: n}
	return width, height
}
