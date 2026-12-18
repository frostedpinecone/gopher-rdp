package orders

import "encoding/binary"

// primary decodes only the selected order's state. Each reader starts
// with its previous values, consumes one flag per field and publishes
// the result only when all selected fields fit. FastGlyph and FastIndex
// share a layout but have independent histories.
func (r *fieldReader) primary(kind byte, state *DecoderState) {
	switch kind {
	case OrderDstBlt:
		r.dstBlt(&state.DstBlt)
	case OrderPatBlt:
		r.patBlt(&state.PatBlt)
	case OrderScrBlt:
		r.scrBlt(&state.ScrBlt)
	case OrderOpaqueRect:
		r.opaqueRect(&state.OpaqueRect)
	case OrderMemBlt:
		r.memBlt(&state.MemBlt)
	case OrderMem3Blt:
		r.mem3Blt(&state.Mem3Blt)
	case OrderGlyphIndex:
		r.glyphIndex(&state.GlyphIndex)
	case OrderFastIndex:
		r.fastIndex(&state.FastIndex)
	case OrderFastGlyph:
		r.fastIndex(&state.FastGlyph)
	case OrderLineTo:
		r.lineTo(&state.LineTo)
	case OrderPolyline:
		r.polyline(&state.Polyline)
	case OrderPolygonSC:
		r.polygonSC(&state.PolygonSC)
	case OrderPolygonCB:
		r.polygonCB(&state.PolygonCB)
	case OrderEllipseSC:
		r.ellipseSC(&state.EllipseSC)
	case OrderEllipseCB:
		r.ellipseCB(&state.EllipseCB)
	case OrderSaveBitmap:
		r.saveBitmap(&state.SaveBitmap)
	default:
		r.failed = true
	}
}

// dstBlt reads the DstBlt fields in wire order.
func (r *fieldReader) dstBlt(dst *DstBltState) {
	s := *dst
	r.rectangle(&s.Left, &s.Top, &s.Width, &s.Height)
	r.u8(&s.Rop)
	if !r.failed {
		*dst = s
	}
}

// patBlt reads the PatBlt fields in wire order.
func (r *fieldReader) patBlt(dst *PatBltState) {
	s := *dst
	r.rectangle(&s.Left, &s.Top, &s.Width, &s.Height)
	r.u8(&s.Rop)
	r.color(&s.BackColor)
	r.color(&s.ForeColor)
	r.brush(&s.BrushOrgX, &s.BrushOrgY, &s.BrushStyle, &s.BrushHatch, &s.BrushExtra)
	if !r.failed {
		*dst = s
	}
}

// scrBlt reads the ScrBlt fields in wire order.
func (r *fieldReader) scrBlt(dst *ScrBltState) {
	s := *dst
	r.rectangle(&s.Left, &s.Top, &s.Width, &s.Height)
	r.u8(&s.Rop)
	r.coord(&s.SrcLeft)
	r.coord(&s.SrcTop)
	if !r.failed {
		*dst = s
	}
}

// opaqueRect reads the OpaqueRect fields in wire order.
func (r *fieldReader) opaqueRect(dst *OpaqueRectState) {
	s := *dst
	r.rectangle(&s.Left, &s.Top, &s.Width, &s.Height)
	r.u8(&s.ColorR)
	r.u8(&s.ColorG)
	r.u8(&s.ColorB)
	if !r.failed {
		*dst = s
	}
}

// memBlt reads the MemBlt fields in wire order.
func (r *fieldReader) memBlt(dst *MemBltState) {
	s := *dst
	r.u16(&s.CacheID)
	r.rectangle(&s.Left, &s.Top, &s.Width, &s.Height)
	r.u8(&s.Rop)
	r.coord(&s.SrcLeft)
	r.coord(&s.SrcTop)
	r.u16(&s.CacheIndex)
	if !r.failed {
		*dst = s
	}
}

// mem3Blt reads the Mem3Blt fields in wire order.
func (r *fieldReader) mem3Blt(dst *Mem3BltState) {
	s := *dst
	r.u16(&s.CacheID)
	r.rectangle(&s.Left, &s.Top, &s.Width, &s.Height)
	r.u8(&s.Rop)
	r.coord(&s.SrcLeft)
	r.coord(&s.SrcTop)
	r.color(&s.BackColor)
	r.color(&s.ForeColor)
	r.brush(&s.BrushOrgX, &s.BrushOrgY, &s.BrushStyle, &s.BrushHatch, &s.BrushExtra)
	r.u16(&s.CacheIndex)
	if !r.failed {
		*dst = s
	}
}

// textRun handles a new list of glyphs at an optional new position.
// When the style and rectangles are unchanged, only the cache ID, X,
// Y and final byte list can change. Check the length before writing
// directly to the saved list to avoid copying the 256-byte buffer twice.
func (r *fieldReader) textRun(xBit int, id *byte, x, y *int16, list *[256]byte, size *byte) bool {
	if r.flags&^(1|7<<xBit) != 0 {
		return false
	}
	cache, left, top := *id, *x, *y
	r.u8(&cache)
	r.flags >>= xBit - 1
	if r.flags&3 == 0 {
		r.flags >>= 2
	} else {
		r.coord(&left)
		r.coord(&top)
	}
	r.variable(list, size)
	if !r.failed {
		*id, *x, *y = cache, left, top
	}
	return true
}

// glyphIndex reads the GlyphIndex fields in wire order.
func (r *fieldReader) glyphIndex(dst *GlyphIndexState) {
	// GlyphIndex uses signed words for all its positions, even when
	// the control byte selects deltas for Coord fields.
	r.delta = false
	if r.textRun(19, &dst.CacheID, &dst.X, &dst.Y, &dst.VarBytes, &dst.VarLen) {
		return
	}
	s := *dst
	r.u8(&s.CacheID)
	r.u8(&s.FlAccel)
	r.u8(&s.UlCharInc)
	r.u8(&s.FOpRedundant)
	r.color(&s.BackColor)
	r.color(&s.ForeColor)
	r.rectangle(&s.BkLeft, &s.BkTop, &s.BkRight, &s.BkBottom)
	r.rectangle(&s.OpLeft, &s.OpTop, &s.OpRight, &s.OpBottom)
	r.brush(&s.BrushOrgX, &s.BrushOrgY, &s.BrushStyle, &s.BrushHatch, &s.BrushExtra)
	r.coord(&s.X)
	r.coord(&s.Y)
	r.variable(&s.VarBytes, &s.VarLen)
	if !r.failed {
		*dst = s
	}
}

// fastIndex reads the FastIndex fields in wire order.
func (r *fieldReader) fastIndex(dst *FastIndexState) {
	if r.textRun(12, &dst.CacheID, &dst.X, &dst.Y, &dst.VarBytes, &dst.VarLen) {
		return
	}
	s := *dst
	r.u8(&s.CacheID)
	r.u16(&s.FDrawing)
	r.color(&s.BackColor)
	r.color(&s.ForeColor)
	r.rectangle(&s.BkLeft, &s.BkTop, &s.BkRight, &s.BkBottom)
	r.rectangle(&s.OpLeft, &s.OpTop, &s.OpRight, &s.OpBottom)
	r.coord(&s.X)
	r.coord(&s.Y)
	r.variable(&s.VarBytes, &s.VarLen)
	if !r.failed {
		*dst = s
	}
}

// lineTo reads the LineTo fields in wire order.
func (r *fieldReader) lineTo(dst *LineToState) {
	s := *dst
	r.u16(&s.BackMode)
	r.coord(&s.StartX)
	r.coord(&s.StartY)
	r.coord(&s.EndX)
	r.coord(&s.EndY)
	r.color(&s.BackColor)
	r.u8(&s.Rop2)
	r.u8(&s.PenStyle)
	r.u8(&s.PenWidth)
	r.color(&s.PenColor)
	if !r.failed {
		*dst = s
	}
}

// polyline reads the Polyline fields in wire order.
func (r *fieldReader) polyline(dst *PolylineState) {
	s := *dst
	r.coord(&s.StartX)
	r.coord(&s.StartY)
	r.u8(&s.Rop2)
	r.u16(&s.BrushCacheEntry)
	r.color(&s.PenColor)
	r.u8(&s.NumDeltaEntries)
	r.variable(&s.VarBytes, &s.VarLen)
	if !r.failed {
		*dst = s
	}
}

// polygonSC reads the PolygonSC fields in wire order.
func (r *fieldReader) polygonSC(dst *PolygonSCState) {
	s := *dst
	r.coord(&s.X)
	r.coord(&s.Y)
	r.u8(&s.Rop2)
	r.u8(&s.FillMode)
	r.color(&s.Color)
	r.u8(&s.NumDeltaEntries)
	r.variable(&s.VarBytes, &s.VarLen)
	if !r.failed {
		*dst = s
	}
}

// polygonCB reads the PolygonCB fields in wire order.
func (r *fieldReader) polygonCB(dst *PolygonCBState) {
	s := *dst
	r.coord(&s.X)
	r.coord(&s.Y)
	r.u8(&s.Rop2)
	r.u8(&s.FillMode)
	r.color(&s.BackColor)
	r.color(&s.ForeColor)
	r.brush(&s.BrushOrgX, &s.BrushOrgY, &s.BrushStyle, &s.BrushHatch, &s.BrushExtra)
	r.u8(&s.NumDeltaEntries)
	r.variable(&s.VarBytes, &s.VarLen)
	if !r.failed {
		*dst = s
	}
}

// ellipseSC reads the EllipseSC fields in wire order.
func (r *fieldReader) ellipseSC(dst *EllipseSCState) {
	s := *dst
	r.rectangle(&s.Left, &s.Top, &s.Right, &s.Bottom)
	r.u8(&s.Rop2)
	r.u8(&s.FillMode)
	r.color(&s.Color)
	if !r.failed {
		*dst = s
	}
}

// ellipseCB reads the EllipseCB fields in wire order.
func (r *fieldReader) ellipseCB(dst *EllipseCBState) {
	s := *dst
	r.rectangle(&s.Left, &s.Top, &s.Right, &s.Bottom)
	r.u8(&s.Rop2)
	r.u8(&s.FillMode)
	r.color(&s.BackColor)
	r.color(&s.ForeColor)
	r.brush(&s.BrushOrgX, &s.BrushOrgY, &s.BrushStyle, &s.BrushHatch, &s.BrushExtra)
	if !r.failed {
		*dst = s
	}
}

// saveBitmap reads the SaveBitmap fields in wire order.
func (r *fieldReader) saveBitmap(dst *SaveBitmapState) {
	s := *dst
	if p := r.field(4); p != nil {
		s.Offset = binary.LittleEndian.Uint32(p)
	}
	r.rectangle(&s.Left, &s.Top, &s.Right, &s.Bottom)
	r.u8(&s.Action)
	if !r.failed {
		*dst = s
	}
}
