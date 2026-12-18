package rdp

import "slices"

// Framebuffer holds the client-side screen buffer in bottom-up RGBA
// format, four bytes per pixel.
type Framebuffer struct {
	Width   int
	Height  int
	Stride  int          // bytes per row (Width * 4)
	Pixels  []byte       // bottom-up RGBA
	Palette [256][3]byte // 8bpp color palette (R, G, B)
}

// NewFramebuffer allocates a framebuffer of the given dimensions.
func NewFramebuffer(w, h int) *Framebuffer {
	stride := w * 4
	fb := &Framebuffer{
		Width:  w,
		Height: h,
		Stride: stride,
		Pixels: make([]byte, stride*h),
	}
	fb.fillAlpha()
	return fb
}

// Resize reallocates the framebuffer for new dimensions.
// Previous contents are discarded (server redraws after reactivation).
func (fb *Framebuffer) Resize(w, h int) {
	fb.Width = w
	fb.Height = h
	fb.Stride = w * 4
	need := fb.Stride * h
	if cap(fb.Pixels) >= need {
		fb.Pixels = fb.Pixels[:need]
		clear(fb.Pixels)
	} else {
		fb.Pixels = make([]byte, need)
	}
	fb.fillAlpha()
}

// fillAlpha sets the alpha byte of every pixel to 0xFF.
// The framebuffer is always fully opaque; stale alpha=0 from allocation
// or clear causes transparency artifacts when read back for the display.
func (fb *Framebuffer) fillAlpha() {
	for i := 3; i < len(fb.Pixels); i += 4 {
		fb.Pixels[i] = 0xFF
	}
}

// image returns the framebuffer as a rasterImage.
func (fb *Framebuffer) image() rasterImage {
	return rasterImage{fb.Pixels, fb.Width, fb.Height}
}

// clip trims r's destination to the framebuffer and moves its source
// by the pixels removed at the left and top. It reports whether any
// pixel remains.
func (fb *Framebuffer) clip(r *bltRect) bool {
	clipSpan(&r.dstX, &r.srcX, &r.w, 0, fb.Width)
	clipSpan(&r.dstY, &r.srcY, &r.h, 0, fb.Height)
	return r.w > 0 && r.h > 0
}

// rowSource locates the rows of a source rectangle: they lie stride
// bytes apart, from the bottom row up unless topDown is set, and each
// pixel takes size bytes.
type rowSource struct {
	pix          []byte
	stride, size int
	topDown      bool
}

// draw converts the visible part of a w×h source rectangle placed at
// (x, y), one framebuffer row at a time. Pixels keep their place in the
// rectangle when it extends past an edge. draw does nothing when the
// source cannot hold every row.
func (fb *Framebuffer) draw(x, y, w, h int, src rowSource, convert func(dst, src []byte)) {
	if w <= 0 || h <= 0 || src.stride < w*src.size || len(src.pix) < (h-1)*src.stride+w*src.size {
		return
	}
	r := bltRect{dstX: x, dstY: y, w: w, h: h}
	if !fb.clip(&r) {
		return
	}
	frame := fb.image()
	for i := range r.h {
		row := r.srcY + i
		if !src.topDown {
			row = h - 1 - row
		}
		off := row*src.stride + r.srcX*src.size
		convert(frame.row(r.dstX, r.dstY+i, r.w), src.pix[off:off+r.w*src.size])
	}
}

// copyRow copies RGBA pixels unchanged.
func copyRow(dst, src []byte) { copy(dst, src) }

// blendRow copies the RGBA pixels whose alpha is not zero.
func blendRow(dst, src []byte) {
	for i := 0; i < len(src); i += 4 {
		if src[i+3] != 0 {
			copy(dst[i:i+4], src[i:i+4])
		}
	}
}

// WriteRect copies bottom-up RGBA src data, h rows of w*4 bytes, into
// the framebuffer at (x, y). Pixels outside the framebuffer are
// clipped.
func (fb *Framebuffer) WriteRect(x, y, w, h int, src []byte) {
	fb.draw(x, y, w, h, rowSource{pix: src, stride: w * 4, size: 4}, copyRow)
}

// BlendRect copies bottom-up RGBA src data into the framebuffer at
// (x, y), skipping fully transparent pixels (alpha == 0). Use this for
// text rendering where background pixels should remain unchanged.
func (fb *Framebuffer) BlendRect(x, y, w, h int, src []byte) {
	fb.draw(x, y, w, h, rowSource{pix: src, stride: w * 4, size: 4}, blendRow)
}

// WriteRectBpp converts bottom-up src data of the given color depth to
// RGBA and writes w×h pixels of it at (x, y). srcW is the width of a
// source row in pixels; it may exceed w when the bitmap has alignment
// padding (MS-RDPBCGR 2.2.9.1.1.3.1.2.2). 32 bpp data is already RGBA.
func (fb *Framebuffer) WriteRectBpp(x, y, w, h, bpp, srcW int, src []byte) {
	size := bppToBytes(bpp)
	convert := fb.converter(bpp)
	if convert == nil {
		return
	}
	fb.draw(x, y, w, h, rowSource{pix: src, stride: max(srcW, w) * size, size: size}, convert)
}

// converter returns the row conversion to RGBA for a color depth, or
// nil for an unsupported depth.
func (fb *Framebuffer) converter(bpp int) func(dst, src []byte) {
	switch bpp {
	case 32:
		return copyRow
	case 24:
		return bgrRow
	case 16:
		return rgb565Row
	case 15:
		return rgb555Row
	case 8:
		return fb.paletteRow
	default:
		return nil
	}
}

// bgrRow converts 24 bpp pixels, which arrive blue first.
func bgrRow(dst, src []byte) {
	for i := 0; i+2 < len(src); i += 3 {
		dst[0], dst[1], dst[2], dst[3] = src[i+2], src[i+1], src[i], 0xff
		dst = dst[4:]
	}
}

// bgrxRow converts 32 bpp pixels, which arrive blue first, to opaque
// RGBA.
func bgrxRow(dst, src []byte) {
	for i := 0; i+3 < len(src); i += 4 {
		dst[i], dst[i+1], dst[i+2], dst[i+3] = src[i+2], src[i+1], src[i], 0xff
	}
}

// expand5 scales a five-bit component to eight bits.
func expand5(v byte) byte { return v<<3 | v>>2 }

// rgb565Row converts little-endian 5-6-5 pixels.
func rgb565Row(dst, src []byte) {
	for i := 0; i+1 < len(src); i += 2 {
		lo, hi := src[i], src[i+1]
		g := (hi&7)<<3 | lo>>5
		dst[0], dst[1], dst[2], dst[3] = expand5(hi>>3), g<<2|g>>4, expand5(lo&31), 0xff
		dst = dst[4:]
	}
}

// rgb555Row converts little-endian 5-5-5 pixels.
func rgb555Row(dst, src []byte) {
	for i := 0; i+1 < len(src); i += 2 {
		lo, hi := src[i], src[i+1]
		dst[0], dst[1], dst[2], dst[3] = expand5(hi>>2&31), expand5((hi&3)<<3|lo>>5), expand5(lo&31), 0xff
		dst = dst[4:]
	}
}

// paletteRow looks 8 bpp indices up in the session palette.
func (fb *Framebuffer) paletteRow(dst, src []byte) {
	for _, index := range src {
		c := fb.Palette[index]
		dst[0], dst[1], dst[2], dst[3] = c[0], c[1], c[2], 0xff
		dst = dst[4:]
	}
}

// SetPalette updates the 8bpp color palette. Each entry is (R, G, B).
func (fb *Framebuffer) SetPalette(entries [][3]byte) {
	for i := 0; i < len(entries) && i < 256; i++ {
		fb.Palette[i] = entries[i]
	}
}

// WriteRectTopDown copies top-down RGBA src data, h rows of w*4 bytes,
// into the bottom-up framebuffer at (x, y).
func (fb *Framebuffer) WriteRectTopDown(x, y, w, h int, src []byte) {
	fb.draw(x, y, w, h, rowSource{pix: src, stride: w * 4, size: 4, topDown: true}, copyRow)
}

// WriteRectStridedTopDown copies top-down RGBA src data with an arbitrary
// stride into the framebuffer at (x, y). This avoids an intermediate copy when
// reading directly from a surface buffer that is wider than the update rect.
func (fb *Framebuffer) WriteRectStridedTopDown(x, y, w, h int, src []byte, srcStride int) {
	fb.draw(x, y, w, h, rowSource{pix: src, stride: srcStride, size: 4, topDown: true}, copyRow)
}

// ReadRect copies the visible part of a w×h rectangle at (x, y) into
// dst as bottom-up RGBA rows of w*4 bytes. Bytes for pixels outside the
// framebuffer stay unchanged. It returns the number of bytes copied, or
// 0 when dst is shorter than w*h*4 bytes.
func (fb *Framebuffer) ReadRect(dst []byte, x, y, w, h int) int {
	r := bltRect{dstX: x, dstY: y, w: w, h: h}
	if w <= 0 || h <= 0 || len(dst) < w*h*4 || !fb.clip(&r) {
		return 0
	}
	out, frame := rasterImage{dst, w, h}, fb.image()
	for i := range r.h {
		copy(out.row(r.srcX, r.srcY+i, r.w), frame.row(r.dstX, r.dstY+i, r.w))
	}
	return r.w * r.h * 4
}

// CopyRect performs a screen-to-screen copy (ScrBlt) through scratch,
// so the source and destination may overlap. Destination pixels whose
// source lies outside the framebuffer stay unchanged. scratch is grown
// if needed and returned for reuse (zero allocs in steady state).
func (fb *Framebuffer) CopyRect(dstX, dstY, srcX, srcY, w, h int, scratch []byte) []byte {
	r := bltRect{dstX: dstX, dstY: dstY, srcX: srcX, srcY: srcY, w: w, h: h}
	clipSpan(&r.srcX, &r.dstX, &r.w, 0, fb.Width)
	clipSpan(&r.srcY, &r.dstY, &r.h, 0, fb.Height)
	if !fb.clip(&r) {
		return scratch
	}
	need := r.w * r.h * 4
	scratch = slices.Grow(scratch[:0], need)[:need]
	fb.ReadRect(scratch, r.srcX, r.srcY, r.w, r.h)
	fb.WriteRect(r.dstX, r.dstY, r.w, r.h, scratch)
	return scratch
}

// bppToBytes returns the bytes per pixel of a color depth, or 0 for an
// unsupported depth.
func bppToBytes(bpp int) int {
	switch bpp {
	case 32:
		return 4
	case 24:
		return 3
	case 16, 15:
		return 2
	case 8:
		return 1
	default:
		return 0
	}
}
