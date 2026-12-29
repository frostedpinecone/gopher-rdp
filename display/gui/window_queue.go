//go:build gui

package gui

import (
	"encoding/binary"
	"image"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display/internal/picture"
)

// bitmapRect borrows the client's current framebuffer or the rows of
// an RGBA surface until queueBitmap returns.
type bitmapRect struct {
	X, Y          int
	Width, Height int
	Data          []byte
	stride        int
	client        *rdp.Client
}

// bounds places the monitor in the virtual desktop.
func (m MonitorInfo) bounds() image.Rectangle {
	return image.Rect(m.X, m.Y, m.X+m.Width, m.Y+m.Height)
}

// visible returns the rectangle to copy in desktop coordinates.
func (r bitmapRect) visible(mon MonitorInfo) image.Rectangle {
	if r.Width <= 0 || r.Height <= 0 {
		return image.Rectangle{}
	}
	return image.Rect(r.X, r.Y, r.X+r.Width, r.Y+r.Height).Intersect(mon.bounds())
}

// copyTo fills a pipe frame directly, before the decoder reuses its
// pixels. Only the visible part of the last row need be present.
func (r bitmapRect) copyTo(dst []byte, area image.Rectangle) bool {
	if r.client != nil {
		return r.client.FramebufferWriteRectTopDown(dst, area) == area
	}
	stride := r.stride
	if stride == 0 {
		stride = r.Width * 4
	}
	if stride < r.Width*4 || len(r.Data) < r.Width*4 || r.Height-1 > (len(r.Data)-r.Width*4)/stride {
		return false
	}
	row := area.Dx() * 4
	src := (area.Min.Y-r.Y)*stride + (area.Min.X-r.X)*4
	for y := range area.Dy() {
		copy(dst[y*row:], r.Data[src:src+row])
		src += stride
	}
	return true
}

// bitmapHeader includes the pipe's size, type and rectangle fields.
const bitmapHeader = 5 + 8

// putBitmapHeader completes a bitmap frame in monitor coordinates.
func putBitmapHeader(data []byte, r image.Rectangle) {
	binary.LittleEndian.PutUint32(data, clampU32(len(data)-4))
	data[4] = MsgBitmap
	EncodeBitmapInto(data[5:], clampU16(r.Min.X), clampU16(r.Min.Y), clampU16(r.Dx()), clampU16(r.Dy()), nil)
}

// stopped checks for an exit under queueMu, including the interval
// between closing the pipe and the writer finishing.
func (c *childProc) stopped() bool {
	select {
	case <-c.done:
		return true
	default:
		return c.retired
	}
}

// beginPaint collects this window's messages until the end of the paint.
func (c *childProc) beginPaint() {
	c.queueMu.Lock()
	c.painting = true
	c.queueMu.Unlock()
}

// endPaint delivers the batch as a unit or asks for a fresh picture.
// Control messages may have taken a slot during the paint.
func (c *childProc) endPaint() {
	c.queueMu.Lock()
	defer c.queueMu.Unlock()
	c.painting = false
	switch {
	case c.stopped():
		c.discardBatch()
		return
	case len(c.batch) > cap(c.writeCh)-len(c.writeCh):
		c.deferWindow()
	default:
		for _, data := range c.batch {
			c.writeCh <- data
		}
		clear(c.batch)
		c.batch = c.batch[:0]
	}
	c.wakeWriter()
}

// discardBatch releases all not-yet-published pipe frames under queueMu.
func (c *childProc) discardBatch() {
	for _, data := range c.batch {
		c.pictures.Used -= len(data)
	}
	clear(c.batch)
	c.batch = c.batch[:0]
}

// deferWindow coalesces later messages until the writer catches up.
// Once a picture is missing, the rest of the paint goes with it.
func (c *childProc) deferWindow() {
	if c.pending == nil {
		c.pending = &windowBacklog{}
	}
	if len(c.batch) > 0 {
		c.discardBatch()
		c.pending.repaint = true
	}
}

// wakeWriter schedules a redraw even for an oversized first update,
// when the writer has no older message to wake it. A nil slice stays
// inside the broker.
func (c *childProc) wakeWriter() {
	if c.pending != nil && !c.painting && len(c.writeCh) == 0 {
		select {
		case c.writeCh <- nil:
		default:
		}
	}
}

// queueBitmap charges the final pipe frame before copying any pixels.
// A full window has no effect on a second one showing the same update.
func (c *childProc) queueBitmap(mon MonitorInfo, rect bitmapRect) {
	area := rect.visible(mon)
	if area.Empty() {
		return
	}
	c.queueMu.Lock()
	defer c.queueMu.Unlock()
	if c.stopped() {
		return
	}
	size := c.pictures.Size(area.Dx(), area.Dy(), bitmapHeader, 4)
	if c.pending != nil || len(c.batch)+len(c.writeCh) >= cap(c.writeCh) || !c.pictures.Take(size) {
		c.deferWindow()
		c.pending.repaint = true
		c.wakeWriter()
		return
	}
	data := make([]byte, size)
	putBitmapHeader(data, area.Sub(mon.bounds().Min))
	if !rect.copyTo(data[bitmapHeader:], area) {
		c.pictures.Used -= size
		return
	}
	if c.painting {
		c.batch = append(c.batch, data)
	} else {
		c.writeCh <- data
	}
}

// releasePicture returns a reservation after a write, including a
// failed write. No queue lock is held during the write itself.
func (c *childProc) releasePicture(n int) {
	c.queueMu.Lock()
	c.pictures.Used -= n
	c.queueMu.Unlock()
}

// retire releases a departed writer's messages even while the other
// monitors continue displaying the session.
func (c *childProc) retire() {
	c.queueMu.Lock()
	defer c.queueMu.Unlock()
	c.retired = true
	c.pending = nil
	c.discardBatch()
	for len(c.writeCh) > 0 {
		<-c.writeCh
	}
	c.pictures.Used = 0
}

// redrawWindow streams the latest monitor pixels in bounded pieces.
// No other goroutine writes the pipe. New changes queue after the
// redraw, including changes to an area already sent.
func (s *brokerState) redrawWindow(idx, limit int) error {
	s.mu.Lock()
	child, mon, client := s.children[idx], s.monitors[idx], s.current()
	active := !child.exited && client != nil
	s.mu.Unlock()
	if !active {
		return nil
	}
	return picture.Stream(client, mon.bounds(), limit, bitmapHeader, client.Done(), func(r image.Rectangle, data []byte) error {
		putBitmapHeader(data, r)
		_, err := child.stdin.Write(data)
		return err
	})
}
