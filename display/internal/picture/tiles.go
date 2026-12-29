package picture

import (
	"image"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// ReserveTile reserves one reusable buffer, leaving room for further
// updates during a large redraw. A zero size requests the largest tile
// for a window whose geometry is still pending.
func (b *Budget) ReserveTile(size int) int {
	n := min(8<<20, b.Capacity())
	if size > 0 {
		n = min(n, size)
	}
	if !b.Take(n) {
		return 0
	}
	return n
}

// Stream writes the visible part of view in monitor coordinates. The
// writer can fill in header bytes before the RGBA data. All tiles share
// one buffer. Stop if the connection ends between tiles. Never hold a
// drawing or queue lock while writing to a peer.
func Stream(client *rdp.Client, view image.Rectangle, limit, header int, done <-chan struct{}, write func(image.Rectangle, []byte) error) error {
	w, h := client.FramebufferDims()
	area := view.Intersect(image.Rect(0, 0, w, h))
	pixels := (limit - header) / 4
	if area.Empty() || pixels < 1 {
		return nil
	}
	width := min(area.Dx(), pixels, 32768)
	height := min(area.Dy(), pixels/width, 32768)
	buf := make([]byte, header+width*height*4)
	for y := area.Min.Y; y < area.Max.Y; y += height {
		for x := area.Min.X; x < area.Max.X; x += width {
			tile := image.Rect(x, y, x+width, y+height).Intersect(area)
			if client.FramebufferWriteRectTopDown(buf[header:], tile) != tile {
				return nil // the geometry changed during the redraw
			}
			select {
			case <-done:
				return nil // even a replacement with the same size has different pixels
			default:
			}
			if err := write(tile.Sub(view.Min), buf[:header+tile.Dx()*tile.Dy()*4]); err != nil {
				return err
			}
		}
	}
	return nil
}
