package rdp

import (
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"log/slog"
	"strconv"

	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/frostedpinecone/gopher-rdp/util"
)

// handlePaletteUpdate processes a palette update, TS_UPDATE_PALETTE_DATA
// (MS-RDPBCGR 2.2.9.1.1.3.1.1): pad(2), numColors(u16), pad(2), then
// three bytes of red, green and blue per entry.
func (c *Client) handlePaletteUpdate(data []byte) {
	if len(data) < 6 {
		return
	}
	nColors := int(binary.LittleEndian.Uint16(data[2:4]))
	off := 6
	if off+nColors*3 > len(data) {
		nColors = (len(data) - off) / 3
	}
	if c.framebuf != nil {
		for i := 0; i < nColors && i < 256; i++ {
			c.framebuf.Palette[i] = [3]byte{data[off], data[off+1], data[off+2]}
			off += 3
		}
		c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "palette update", slog.Int("colors", nColors))
	}
}

// RefreshRect requests the server to redraw the specified screen area.
// Coordinates outside the 16-bit range stop at its nearest edge.
func (c *Client) RefreshRect(x, y, width, height int) error {
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	// RefreshRect coordinates are inclusive: a w×h rect at (x,y) spans
	// (x,y)..(x+w-1,y+h-1). A zero/negative size underflows x+width-1 to 0xFFFF,
	// turning an "empty" request (e.g. the keepalive's RefreshRect(0,0,0,0)) into a
	// full-screen refresh — which forces the server to repaint the whole desktop.
	// Clamp to a minimal 1×1 so an empty request stays a single pixel.
	if width < 1 {
		width = 1
	}
	if height < 1 {
		height = 1
	}
	return c.sendDataPDU(pdu.PDUType2RefreshRect,
		pdu.EncodeRefreshRect(clampUint16(x), clampUint16(y), clampUint16(x+width-1), clampUint16(y+height-1)))
}

// FramebufferTopDown copies the framebuffer into a top-down RGBA slice.
// It returns nil and zero dimensions if no framebuffer exists. Updates
// reach the framebuffer with or without an OnBitmap callback.
func (c *Client) FramebufferTopDown() (pix []byte, w, h int) {
	c.framebufMu.RLock()
	defer c.framebufMu.RUnlock()
	if c.framebuf == nil {
		return nil, 0, 0
	}
	w, h = c.framebuf.Width, c.framebuf.Height
	stride := c.framebuf.Stride
	dstStride := w * 4
	pix = make([]byte, w*h*4)
	for y := range h {
		srcOff := (h - 1 - y) * stride
		dstOff := y * dstStride
		copy(pix[dstOff:dstOff+dstStride], c.framebuf.Pixels[srcOff:srcOff+dstStride])
	}
	return pix, w, h
}

// ReadFramebuffer calls fn with a copy of the framebuffer as top-down RGBA
// pixels, between two updates: later ones are neither drawn nor delivered
// to the callbacks until fn returns. A viewer that joins a running session
// can thus take this picture and then the updates, once its callbacks are
// set. Without a framebuffer fn is not called. The client's callbacks must
// not call ReadFramebuffer or wait for a goroutine that does.
func (c *Client) ReadFramebuffer(fn func(pixels []byte, width, height int)) {
	c.drawMu.Lock()
	defer c.drawMu.Unlock()
	if pixels, w, h := c.FramebufferTopDown(); pixels != nil {
		fn(pixels, w, h)
	}
}

// palette returns a pointer to the framebuffer palette for 8bpp color lookup.
func (c *Client) palette() *[256][3]byte {
	if c.framebuf != nil {
		return &c.framebuf.Palette
	}
	return nil
}

// FramebufferDims returns the current framebuffer width and height.
// Returns (0, 0) if no framebuffer is allocated.
func (c *Client) FramebufferDims() (int, int) {
	c.framebufMu.RLock()
	defer c.framebufMu.RUnlock()
	if c.framebuf == nil {
		return 0, 0
	}
	return c.framebuf.Width, c.framebuf.Height
}

// FramebufferWriteTopDown copies top-down RGBA pixels into dst and returns
// the dimensions. It returns (0, 0) if the framebuffer is missing or dst
// has fewer than width * height * 4 bytes.
func (c *Client) FramebufferWriteTopDown(dst []byte) (int, int) {
	c.framebufMu.RLock()
	defer c.framebufMu.RUnlock()
	if c.framebuf == nil {
		return 0, 0
	}
	w, h := c.framebuf.Width, c.framebuf.Height
	need := w * h * 4
	if len(dst) < need {
		return 0, 0
	}
	stride := c.framebuf.Stride
	dstStride := w * 4
	for y := range h {
		srcOff := (h - 1 - y) * stride
		dstOff := y * dstStride
		copy(dst[dstOff:dstOff+dstStride], c.framebuf.Pixels[srcOff:srcOff+dstStride])
	}
	return w, h
}

// FramebufferWriteRectTopDown copies the part of r that lies in the
// framebuffer into dst, as top-down RGBA rows without padding, and
// returns that part. It copies nothing and returns an empty rectangle
// if there is no framebuffer, r lies outside it, or dst has fewer than
// four bytes for each pixel of the part.
func (c *Client) FramebufferWriteRectTopDown(dst []byte, r image.Rectangle) image.Rectangle {
	c.framebufMu.RLock()
	defer c.framebufMu.RUnlock()
	fb := c.framebuf
	if fb == nil {
		return image.Rectangle{}
	}
	r = r.Intersect(image.Rect(0, 0, fb.Width, fb.Height)) // empty outside it
	row := r.Dx() * 4
	if len(dst) < row*r.Dy() {
		return image.Rectangle{}
	}
	for y := range r.Dy() {
		src := (fb.Height-1-r.Min.Y-y)*fb.Stride + r.Min.X*4
		copy(dst[y*row:(y+1)*row], fb.Pixels[src:src+row])
	}
	return r
}

// DumpFramebuffer writes a PPM snapshot in the working directory and
// returns its filename. Another dump at the same size replaces that file.
func (c *Client) DumpFramebuffer() (string, error) {
	c.framebufMu.RLock()
	if c.framebuf == nil {
		c.framebufMu.RUnlock()
		return "", fmt.Errorf("no framebuffer")
	}
	w, h := c.framebuf.Width, c.framebuf.Height

	// Convert bottom-up RGBA to top-down RGBA
	pix := make([]byte, w*h*4)
	stride := c.framebuf.Stride
	dstStride := w * 4
	for y := range h {
		srcOff := (h - 1 - y) * stride
		dstOff := y * dstStride
		copy(pix[dstOff:dstOff+dstStride], c.framebuf.Pixels[srcOff:srcOff+dstStride])
	}
	c.framebufMu.RUnlock()

	fname := "framebuf_" + strconv.Itoa(w) + "x" + strconv.Itoa(h) + ".ppm"
	if err := util.WritePPM(fname, pix, w, h); err != nil {
		return "", err
	}
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "framebuffer dumped", slog.String("file", fname))
	return fname, nil
}

// DumpEGFXSurfaces writes all EGFX surfaces as PPM files for debugging.
// Returns the list of filenames written.
func (c *Client) DumpEGFXSurfaces() []string {
	gfx := loadHandler(c, &c.egfxHandler)
	if gfx == nil {
		return nil
	}
	surfaces := gfx.DumpSurfaces()
	var files []string
	for id, surf := range surfaces {
		fname := "surface_" + strconv.Itoa(int(id)) + "_" + strconv.Itoa(surf.Width) + "x" + strconv.Itoa(surf.Height) + ".ppm"
		if err := util.WritePPM(fname, surf.Data, surf.Width, surf.Height); err != nil {
			c.log.LogAttrs(context.Background(), slog.LevelError, "surface dump failed", slog.Int("surfaceId", int(id)), slog.Any("error", err))
			continue
		}
		c.log.LogAttrs(context.Background(), slog.LevelInfo, "surface dumped", slog.String("file", fname), slog.Int("surfaceId", int(id)))
		files = append(files, fname)
	}
	return files
}
