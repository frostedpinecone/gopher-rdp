// Package picture bounds the pixel storage of one viewer output.
package picture

// Budget counts pictures being built, waiting and in flight. Its owner
// serializes changes with the output queue. Zero Limit allows one
// 3840×2160 RGBA frame and its headers.
type Budget struct {
	Limit int
	Used  int
}

// Capacity returns this output's byte limit.
func (b *Budget) Capacity() int {
	if b.Limit > 0 {
		return b.Limit
	}
	return 32 << 20
}

// Size counts the bytes for a rectangle, including its headers and
// any encoding buffer. Check the limit before multiplying on 32-bit
// systems. Take rejects the zero returned for an oversized rectangle.
func (b *Budget) Size(w, h, header, bytesPerPixel int) int {
	if w <= 0 || h <= 0 || w > (b.Capacity()-header)/bytesPerPixel/h {
		return 0
	}
	return header + w*h*bytesPerPixel
}

// Take reserves space before copying pixels or a video frame.
func (b *Budget) Take(n int) bool {
	if n <= 0 || n > b.Capacity()-b.Used {
		return false
	}
	b.Used += n
	return true
}
