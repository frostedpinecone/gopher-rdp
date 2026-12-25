package rdp

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/frostedpinecone/gopher-rdp/protocol/rle"
)

// BitmapUpdate represents a screen update from the server
type BitmapUpdate struct {
	X            int    // X position
	Y            int    // Y position
	Width        int    // Bitmap width
	Height       int    // Bitmap height
	BitsPerPixel int    // Color depth
	IsCompressed bool   // Whether Data is RLE-compressed
	TopDown      bool   // True for EGFX (top-down); false for legacy (bottom-up)
	Data         []byte // Raw pixel data (may be RLE-compressed)
}

// handleFastPathBitmap decodes a fast-path bitmap update and delivers rects.
func (c *Client) handleFastPathBitmap(data []byte) {
	rects, err := pdu.DecodeFastPathBitmapUpdate(data)
	if err != nil {
		c.logFp.LogAttrs(context.Background(), slog.LevelError, "fast-path bitmap decode error", slog.Any("err", err))
		return
	}
	c.processBitmapRects(rects)
}

// processBitmapRects draws the rectangles of a slow-path or fast-path
// bitmap update into the framebuffer, also without a bitmap callback,
// and sends each to the display when there is one. The callback
// receives one reused BitmapUpdate, since it runs synchronously.
func (c *Client) processBitmapRects(rects []pdu.BitmapData) {
	onBitmapFn := loadCallback(c, &c.onBitmap)

	// Bracket bitmap batch with beginPaint/endPaint so the display renders
	// only after all rects are applied (prevents flicker during FullWindowDrag).
	c.beginPaint()
	defer c.endPaint()

	ctx := context.Background()
	trace := bitmapTrace{on: c.logFp.Enabled(ctx, LevelTrace)}
	start := trace.now()
	var update BitmapUpdate
	for i := range rects {
		c.drawBitmap(i, &rects[i], &update, onBitmapFn, &trace)
		c.stats.drew = true
	}
	if trace.on {
		c.logFp.LogAttrs(ctx, LevelTrace, "bitmap batch",
			slog.Int("rects", len(rects)),
			slog.Duration("decompress", trace.decompress),
			slog.Duration("framebuf", trace.framebuf),
			slog.Duration("callback", trace.callback),
			slog.Duration("total", time.Since(start)))
	}
}

// bitmapTrace adds up where a bitmap batch spends its time while trace
// logging is enabled.
type bitmapTrace struct {
	on                             bool
	decompress, framebuf, callback time.Duration
}

// now returns the current time while tracing, or the zero time.
func (t *bitmapTrace) now() time.Time {
	if t.on {
		return time.Now()
	}
	return time.Time{}
}

// add adds the time since start to *d while tracing.
func (t *bitmapTrace) add(d *time.Duration, start time.Time) {
	if t.on {
		*d += time.Since(start)
	}
}

// drawBitmap decodes one rectangle and draws the part of its image
// that the destination covers, starting at the image's top-left pixel
// (MS-RDPBCGR 2.2.9.1.1.3.1.2.2). 8 bpp pixels reach the display as
// RGBA from the framebuffer; other depths keep their wire format.
func (c *Client) drawBitmap(i int, r *pdu.BitmapData, update *BitmapUpdate, onBitmapFn func(*BitmapUpdate), trace *bitmapTrace) {
	ctx := context.Background()
	bpp := int(r.BitsPerPixel)
	c.logFp.LogAttrs(ctx, slog.LevelDebug, "bitmap rect",
		slog.Int("i", i),
		slog.Int("destL", int(r.DestLeft)), slog.Int("destT", int(r.DestTop)),
		slog.Int("destR", int(r.DestRight)), slog.Int("destB", int(r.DestBottom)),
		slog.Int("W", int(r.Width)), slog.Int("H", int(r.Height)),
		slog.Int("bpp", bpp), slog.Int("flags", int(r.Flags)),
		slog.Int("dataLen", len(r.Data)))

	t := trace.now()
	data, err := c.bitmapPixels(r)
	trace.add(&trace.decompress, t)
	if err != nil {
		c.logFp.LogAttrs(ctx, slog.LevelError, "bitmap decoding failed", slog.Any("err", err))
		return
	}
	w, h := int(r.Width), int(r.Height)
	cx := min(int(r.DestRight)-int(r.DestLeft)+1, w)
	cy := min(int(r.DestBottom)-int(r.DestTop)+1, h)
	if cx <= 0 || cy <= 0 {
		return
	}
	data = cropBitmap(data, w, h, cx, cy, bppToBytes(bpp))
	x, y := int(r.DestLeft), int(r.DestTop)
	if c.framebuf != nil {
		t = trace.now()
		c.framebufMu.Lock()
		c.framebuf.WriteRectBpp(x, y, cx, cy, bpp, cx, data)
		c.framebufMu.Unlock()
		trace.add(&trace.framebuf, t)
	}

	t = trace.now()
	if bpp == 8 && c.framebuf != nil {
		c.emitDirtyRect(x, y, cx, cy)
	} else if onBitmapFn != nil {
		*update = BitmapUpdate{X: x, Y: y, Width: cx, Height: cy, BitsPerPixel: bpp, Data: data}
		onBitmapFn(update)
	}
	trace.add(&trace.callback, t)
}

// bitmapPixels decodes a rectangle into bottom-up rows of Width pixels,
// RGBA at 32 bpp and the wire format otherwise. Compressed data is
// interleaved RLE, or RDP 6.0 planar at 32 bpp.
func (c *Client) bitmapPixels(r *pdu.BitmapData) ([]byte, error) {
	w, h, bpp := int(r.Width), int(r.Height), int(r.BitsPerPixel)
	var pixels []byte
	var err error
	switch {
	case r.Flags&pdu.BitmapCompression == 0:
		pixels, err = uncompressedRows(c.decompBuf, w, h, bpp, r.Data)
	case bpp == 32:
		// Planar data carries no TS_CD_HEADER.
		pixels, err = rle.DecompressPlanar(c.decompBuf, w, h, r.Data)
	default:
		pixels, err = rle.DecompressInto(c.decompBuf, w, h, bpp, interleavedData(r))
	}
	if err != nil {
		return nil, err
	}
	c.decompBuf = pixels
	return pixels, nil
}

// interleavedData strips the TS_CD_HEADER unless the flags omit it, and
// keeps no more than the compressed size it declares.
func interleavedData(r *pdu.BitmapData) []byte {
	data := r.Data
	if r.Flags&pdu.NoBitmapCompressionHdr != 0 || len(data) <= 8 {
		return data
	}
	size := int(binary.LittleEndian.Uint16(data[2:4]))
	data = data[8:]
	if size > 0 && size < len(data) {
		data = data[:size]
	}
	return data
}

// uncompressedRows copies uncompressed rows into dst without their
// padding and converts 32 bpp pixels to RGBA. Rows arrive bottom-up,
// packed or padded to a multiple of four bytes; any other length is
// rejected.
func uncompressedRows(dst []byte, w, h, bpp int, data []byte) ([]byte, error) {
	size := bppToBytes(bpp)
	row := w * size
	if row <= 0 || h <= 0 {
		return nil, fmt.Errorf("%w: %dx%d at %d bpp", errBitmapFormat, w, h, bpp)
	}
	if (row+3)&^3 > math.MaxInt/h {
		return nil, fmt.Errorf("%w: %dx%d at %d bpp", errBitmapFormat, w, h, bpp)
	}
	stride := row
	if len(data) != row*h {
		stride = (row + 3) &^ 3
		if len(data) != stride*h {
			return nil, fmt.Errorf("%w: %d bytes for %dx%d at %d bpp", errBitmapFormat, len(data), w, h, bpp)
		}
	}
	dst = slices.Grow(dst[:0], row*h)[:row*h]
	for y := range h {
		out, in := dst[y*row:(y+1)*row], data[y*stride:y*stride+row]
		if bpp == 32 {
			bgrxRow(out, in)
		} else {
			copy(out, in)
		}
	}
	return dst, nil
}

// cropBitmap keeps the top-left w×h pixels of a bottom-up image whose
// rows hold width pixels of size bytes, compacting the rows in place.
func cropBitmap(data []byte, width, height, w, h, size int) []byte {
	stride, row := width*size, w*size
	data = data[(height-h)*stride:]
	if row == stride {
		return data[:h*row]
	}
	for y := 1; y < h; y++ {
		copy(data[y*row:(y+1)*row], data[y*stride:y*stride+row])
	}
	return data[:h*row]
}
