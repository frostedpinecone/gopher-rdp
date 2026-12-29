package web

import (
	"encoding/binary"
	"io"
	"math"
	"slices"
	"time"

	"github.com/frostedpinecone/gopher-rdp/display"
)

// bitmapMsg borrows decoder pixels until clipping gives the tab a
// packed copy. A nonzero stride belongs to an RGBA surface.
type bitmapMsg struct {
	X, Y          int
	Width, Height int
	BitsPerPixel  int
	TopDown       bool
	Data          []byte
	stride        int
	Frame         time.Time // when the first packet of its frame arrived, if measured
}

// bitmapBuffer holds one monitor's reusable WebSocket frame.
type bitmapBuffer []byte

// writeBatch sends all complete rectangles in one frame so the viewer
// paints them together. The first ten bytes reserve the WebSocket header.
func (b *bitmapBuffer) writeBatch(w io.Writer, batch []bitmapMsg) error {
	buf := slices.Grow((*b)[:0], 10)[:10]
	for _, msg := range batch {
		buf = msg.appendBitmap(buf)
	}
	*b = buf
	if len(buf) == 10 {
		return nil
	}
	if _, err := w.Write(binaryFrame(buf)); err != nil {
		return err
	}
	if start := batch[len(batch)-1].Frame; !start.IsZero() {
		_, err := w.Write(frameRequest(frameBitmaps, start))
		return err
	}
	return nil
}

// pixelBytes returns the storage per pixel, or zero for unsupported
// formats and incomplete source rows. RGB555 occupies two bytes.
func (m bitmapMsg) pixelBytes() int {
	switch m.BitsPerPixel {
	case 15, 16, 24, 32:
	default:
		return 0
	}
	n := (m.BitsPerPixel + 7) / 8
	if m.Width <= 0 || m.Height <= 0 || m.Width > len(m.Data)/n/m.Height {
		return 0
	}
	return n
}

// appendBitmap appends a viewer rectangle header and its RGBA pixels.
func (m bitmapMsg) appendBitmap(buf []byte) []byte {
	if m.pixelBytes() == 0 || m.Width > (math.MaxInt-len(buf)-9)/4/m.Height {
		return buf
	}
	start := len(buf)
	buf = m.appendHeader(buf)
	if len(buf) == start {
		return buf
	}
	size := m.Width * m.Height * 4
	buf = slices.Grow(buf, size)
	if m.BitsPerPixel == 32 && m.TopDown {
		return append(buf, m.Data[:size]...)
	}
	end := len(buf) + size
	display.ConvertToRGBA(buf[len(buf):end], m.Data, m.Width, m.Height, m.BitsPerPixel, m.TopDown)
	return buf[:end]
}

// appendHeader writes a rectangle in monitor coordinates. Leave the
// buffer untouched if the rectangle would wrap on the wire.
func (m bitmapMsg) appendHeader(buf []byte) []byte {
	if m.X < 0 || m.X > math.MaxUint16 || m.Y < 0 || m.Y > math.MaxUint16 {
		return buf
	}
	if m.Width <= 0 || m.Width > 32768 || m.Height <= 0 || m.Height > 32768 {
		return buf
	}
	buf = append(buf, wsMsgBitmap)
	buf = binary.LittleEndian.AppendUint16(buf, uint16(m.X))
	buf = binary.LittleEndian.AppendUint16(buf, uint16(m.Y))
	buf = binary.LittleEndian.AppendUint16(buf, uint16(m.Width))
	return binary.LittleEndian.AppendUint16(buf, uint16(m.Height))
}
