package orders

import (
	"image"
	"math"
	"slices"
)

// fitsFrame checks the complete bottom-up RGBA buffer without multiplying
// dimensions that might overflow on a 32-bit host.
func fitsFrame(fb []byte, w, h int) bool {
	return w > 0 && h > 0 && w <= len(fb)/4/h
}

// DrawLineTo draws a line on a bottom-up RGBA framebuffer and returns
// its bounding rectangle.
func DrawLineTo(fb []byte, fbW, fbH int, s *LineToState, serverBpp int, pal *[256][3]byte) (int, int, int, int) {
	if !fitsFrame(fb, fbW, fbH) {
		return 0, 0, 0, 0
	}
	x0, y0 := int(s.StartX), int(s.StartY)
	x1, y1 := int(s.EndX), int(s.EndY)
	r, g, b := ColourToRGBA(s.PenColor, serverBpp, pal)
	bresenham(fb, fbW, fbH, x0, y0, x1, y1, r, g, b, s.Rop2, true)
	return min(x0, x1), min(y0, y1), max(x0, x1) - min(x0, x1) + 1, max(y0, y1) - min(y0, y1) + 1
}

// DrawPolyline draws a connected path, returning its bounding rectangle
// and reusable delta storage. A shared vertex receives the pen only once.
func DrawPolyline(fb []byte, fbW, fbH int, s *PolylineState, deltaBuf []int, serverBpp int, pal *[256][3]byte) (int, int, int, int, []int) {
	deltas, ok := pointDeltas(deltaBuf, s.VarBytes[:s.VarLen], s.NumDeltaEntries)
	if !ok || !fitsFrame(fb, fbW, fbH) {
		return 0, 0, 0, 0, deltas
	}
	r, g, b := ColourToRGBA(s.PenColor, serverBpp, pal)
	x, y := int(s.StartX), int(s.StartY)
	left, top, right, bottom := x, y, x, y
	for i := 0; i < len(deltas); i += 2 {
		nx, ny := x+deltas[i], y+deltas[i+1]
		bresenham(fb, fbW, fbH, x, y, nx, ny, r, g, b, s.Rop2, i+2 == len(deltas))
		left, top = min(left, nx), min(top, ny)
		right, bottom = max(right, nx), max(bottom, ny)
		x, y = nx, ny
	}
	return left, top, right - left + 1, bottom - top + 1, deltas
}

// pointDeltas reuses scratch space for two coordinates per point.
func pointDeltas(buf []int, data []byte, count byte) ([]int, bool) {
	if count == 0 {
		return buf, false
	}
	n := int(count) * 2
	if cap(buf) < n {
		buf = make([]int, n)
	} else {
		buf = buf[:n]
	}
	return buf, decodeDeltaPoints(data, buf)
}

// decodeDeltaPoints reads a DELTA_PTS_FIELD shared by lines and polygons.
// The primary order reader already consumed the byte count. One flag bit
// per coordinate indicates an omitted zero, starting with the high bit.
func decodeDeltaPoints(data []byte, dst []int) bool {
	n := (len(dst) + 7) / 8
	if len(data) < n {
		return false
	}
	flags, data := data[:n], data[n:]
	for i := range dst {
		if flags[i/8]&(0x80>>(i%8)) != 0 {
			dst[i] = 0
			continue
		}
		if len(data) == 0 {
			return false
		}
		first := data[0]
		data = data[1:]
		// Sign-extend the low seven bits before appending the low byte.
		v := int(first&0x3f) - int(first&0x40)
		if first&0x80 != 0 {
			if len(data) == 0 {
				return false
			}
			v = v<<8 | int(data[0])
			data = data[1:]
		}
		dst[i] = v
	}
	return len(data) == 0
}

// shapeBrush paints solid, monochrome or color spans. Brush origins
// are in screen coordinates, even when the shape is partly clipped.
type shapeBrush struct {
	fg, bg [3]byte
	mono   *[8]byte
	color  *[256]byte
	x, y   int
	rop    byte
}

// span paints one inclusive scanline on a visible row.
func (p *shapeBrush) span(fb []byte, w, h, left, right, y int) {
	left, right = max(left, 0), min(right, w-1)
	row := (h - 1 - y) * w * 4
	by := (y - p.y) & 7
	for x := left; x <= right; x++ {
		c := p.fg
		bx := (x - p.x) & 7
		if p.color != nil {
			i := by*32 + bx*4
			c = [3]byte(p.color[i : i+3])
		} else if p.mono != nil && p.mono[by]&(0x80>>bx) != 0 {
			c = p.bg
		}
		setPixelROP2(fb, row+x*4, c[0], c[1], c[2], p.rop)
	}
}

// DrawPolygonSC fills a solid polygon using the session color depth.
func DrawPolygonSC(fb []byte, fbW, fbH int, s *PolygonSCState, deltaBuf []int, serverBpp int, pal *[256][3]byte) (int, int, int, int, []int) {
	r, g, b := ColourToRGBA(s.Color, serverBpp, pal)
	p := shapeBrush{fg: [3]byte{r, g, b}, rop: s.Rop2}
	return p.polygon(fb, fbW, fbH, int(s.X), int(s.Y), s.VarBytes[:s.VarLen], s.NumDeltaEntries, deltaBuf)
}

// DrawPolygonCB fills a polygon using a previously resolved brush.
func DrawPolygonCB(fb []byte, fbW, fbH int, s *PolygonCBState, deltaBuf []int, _ int,
	brushMono [8]byte, brushColorData [256]byte, colorBrush bool,
	fgR, fgG, fgB, bgR, bgG, bgB uint8,
	brushOrgX, brushOrgY int, rop2 uint8) (int, int, int, int, []int) {
	p := shapeBrush{fg: [3]byte{fgR, fgG, fgB}, bg: [3]byte{bgR, bgG, bgB}, x: brushOrgX, y: brushOrgY, rop: rop2, mono: &brushMono}
	if colorBrush {
		p.color = &brushColorData
	}
	return p.polygon(fb, fbW, fbH, int(s.X), int(s.Y), s.VarBytes[:s.VarLen], s.NumDeltaEntries, deltaBuf)
}

// polygon accumulates relative points, then fills pairs of crossings
// using the even-odd rule. Only visible rows need intersections.
func (p *shapeBrush) polygon(fb []byte, w, h, x, y int, data []byte, count byte, buf []int) (int, int, int, int, []int) {
	deltas, ok := pointDeltas(buf, data, count)
	if !ok || count < 2 || !fitsFrame(fb, w, h) {
		return 0, 0, 0, 0, deltas
	}
	var points [256]image.Point
	points[0] = image.Pt(x, y)
	left, top, right, bottom := x, y, x, y
	for i := range int(count) {
		x, y = x+deltas[2*i], y+deltas[2*i+1]
		points[i+1] = image.Pt(x, y)
		left, top = min(left, x), min(top, y)
		right, bottom = max(right, x), max(bottom, y)
	}
	var xs [256]int
	for row := max(0, top); row < min(bottom, h); row++ {
		cuts := intersections(points[:int(count)+1], row, xs[:0])
		for i := 1; i < len(cuts); i += 2 {
			p.span(fb, w, h, cuts[i-1], cuts[i], row)
		}
	}
	return left, top, right - left + 1, bottom - top + 1, deltas
}

// intersections sorts the edge crossings for one scanline. An edge
// includes only its upper endpoint so adjoining edges share a vertex.
func intersections(points []image.Point, y int, xs []int) []int {
	prev := points[len(points)-1]
	for _, pt := range points {
		if (pt.Y <= y) != (prev.Y <= y) {
			dx := int64(y-pt.Y) * int64(prev.X-pt.X) / int64(prev.Y-pt.Y)
			xs = append(xs, pt.X+int(dx))
		}
		prev = pt
	}
	slices.Sort(xs)
	return xs
}

// DrawEllipseSC draws a solid-color ellipse inside inclusive bounds.
func DrawEllipseSC(fb []byte, fbW, fbH int, s *EllipseSCState, serverBpp int, pal *[256][3]byte) (int, int, int, int) {
	r, g, b := ColourToRGBA(s.Color, serverBpp, pal)
	p := shapeBrush{fg: [3]byte{r, g, b}, rop: s.Rop2}
	return p.ellipse(fb, fbW, fbH, int(s.Left), int(s.Top), int(s.Right), int(s.Bottom), s.FillMode != 0)
}

// DrawEllipseCB fills with the resolved brush or outlines with its pen.
func DrawEllipseCB(fb []byte, fbW, fbH int, s *EllipseCBState, _ int,
	brushMono [8]byte, brushColorData [256]byte, colorBrush bool,
	fgR, fgG, fgB, bgR, bgG, bgB uint8,
	brushOrgX, brushOrgY int, rop2 uint8) (int, int, int, int) {
	p := shapeBrush{fg: [3]byte{fgR, fgG, fgB}, bg: [3]byte{bgR, bgG, bgB}, x: brushOrgX, y: brushOrgY, rop: rop2}
	if s.FillMode != 0 {
		p.mono = &brushMono
		if colorBrush {
			p.color = &brushColorData
		}
	}
	return p.ellipse(fb, fbW, fbH, int(s.Left), int(s.Top), int(s.Right), int(s.Bottom), s.FillMode != 0)
}

// ellipse mirrors each visible scanline about the horizontal center.
// Sample the ellipse at the near and far edges of the pixel row to
// connect shallow curves. Never apply XOR twice where the sides meet.
func (p *shapeBrush) ellipse(fb []byte, w, h, left, top, right, bottom int, fill bool) (int, int, int, int) {
	if left > right || top > bottom || !fitsFrame(fb, w, h) {
		return 0, 0, 0, 0
	}
	dx, dy := right-left, bottom-top
	for y := max(0, top); y <= min(h-1, bottom); y++ {
		distance := 2*y - top - bottom
		if distance < 0 {
			distance = -distance
		}
		outer := ellipseInset(dx, dy, max(0, distance-1))
		inner := ellipseInset(dx, dy, distance+1)
		if fill || distance == dy || 2*inner >= dx {
			p.span(fb, w, h, left+outer, right-outer, y)
		} else {
			p.span(fb, w, h, left+outer, left+inner, y)
			p.span(fb, w, h, right-inner, right-outer, y)
		}
	}
	return left, top, dx + 1, dy + 1
}

// ellipseInset solves the ellipse equation for the horizontal inset.
// Distances use doubled coordinates to preserve half-pixel centers.
func ellipseInset(dx, dy, distance int) int {
	if distance == 0 {
		return 0
	}
	if distance >= dy {
		return dx / 2
	}
	t := float64(distance) / float64(dy)
	return min(dx/2, int(math.Round(float64(dx)/2*(1-math.Sqrt(1-t*t)))))
}

// bresenham steps toward the endpoint in every octant. Intermediate
// polyline segments leave their endpoint to the next segment.
func bresenham(fb []byte, fbW, fbH, x0, y0, x1, y1 int, r, g, b, rop byte, includeEnd bool) {
	dx, dy := x1-x0, y1-y0
	sx, sy := 1, 1
	if dx < 0 {
		dx, sx = -dx, -1
	}
	if dy < 0 {
		dy, sy = -dy, -1
	}
	err := dx - dy
	for x0 != x1 || y0 != y1 || includeEnd {
		if x0 >= 0 && x0 < fbW && y0 >= 0 && y0 < fbH {
			setPixelROP2(fb, ((fbH-1-y0)*fbW+x0)*4, r, g, b, rop)
		}
		if x0 == x1 && y0 == y1 {
			return
		}
		twice := 2 * err
		if twice > -dy {
			err -= dy
			x0 += sx
		}
		if twice < dx {
			err += dx
			y0 += sy
		}
	}
}

// setPixelROP2 applies the pen's raster operation to one RGBA pixel.
func setPixelROP2(fb []byte, off int, r, g, b, rop2 uint8) {
	switch rop2 {
	case 0x01: // R2_BLACK
		fb[off] = 0
		fb[off+1] = 0
		fb[off+2] = 0
		fb[off+3] = 0xFF
	case 0x10: // R2_WHITE
		fb[off] = 0xFF
		fb[off+1] = 0xFF
		fb[off+2] = 0xFF
		fb[off+3] = 0xFF
	case 0x06: // R2_NOT — invert destination
		fb[off] ^= 0xFF
		fb[off+1] ^= 0xFF
		fb[off+2] ^= 0xFF
	case 0x07: // R2_XORPEN
		fb[off] ^= r
		fb[off+1] ^= g
		fb[off+2] ^= b
	case 0x0B: // R2_NOP
		// do nothing
	case 0x0F: // R2_MERGEPEN — pen OR dest
		fb[off] |= r
		fb[off+1] |= g
		fb[off+2] |= b
	case 0x09: // R2_MASKPEN — pen AND dest
		fb[off] &= r
		fb[off+1] &= g
		fb[off+2] &= b
	default: // R2_COPYPEN
		fb[off] = r
		fb[off+1] = g
		fb[off+2] = b
		fb[off+3] = 0xFF
	}
}

// ApplyROP3 computes the ternary raster operation for one byte (branchless).
// The rop byte encodes a truth table indexed by (P<<2 | S<<1 | D).
func ApplyROP3(rop, pat, src, dst byte) byte {
	np, ns, nd := ^pat, ^src, ^dst
	// For each truth table entry, compute a mask that selects the bits matching
	// that (P,S,D) combination, then AND with 0xFF or 0x00 based on whether
	// the rop bit is set. Branchless: 0 - (rop>>N & 1) = 0xFF if set, 0x00 if not.
	return (np&ns&nd)&(0-rop&1) |
		(np&ns&dst)&(0-(rop>>1)&1) |
		(np&src&nd)&(0-(rop>>2)&1) |
		(np&src&dst)&(0-(rop>>3)&1) |
		(pat&ns&nd)&(0-(rop>>4)&1) |
		(pat&ns&dst)&(0-(rop>>5)&1) |
		(pat&src&nd)&(0-(rop>>6)&1) |
		(pat&src&dst)&(0-(rop>>7)&1)
}
