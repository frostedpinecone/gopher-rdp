package rdp

import (
	"context"
	"encoding/binary"
	"log/slog"
	"slices"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/orders"
)

// handleOrders decodes drawing orders from a fast-path update, which
// starts with numOrders(2), or a slow-path update, which starts with
// updateType(2), pad(2), numOrders(2) and pad(2).
func (c *Client) handleOrders(data []byte, fastPath bool) {
	var numOrders int
	var orderData []byte
	if fastPath {
		if len(data) < 2 {
			return
		}
		numOrders = int(binary.LittleEndian.Uint16(data[0:2]))
		orderData = data[2:]
	} else {
		if len(data) < 8 {
			return
		}
		numOrders = int(binary.LittleEndian.Uint16(data[4:6]))
		orderData = data[8:]
	}

	// Bracket order batch with beginPaint/endPaint so the display renders
	// only after all orders are applied (prevents flicker during FullWindowDrag).
	c.beginPaint()
	defer c.endPaint()

	ctx := context.Background()
	var start time.Time
	if c.logFp.Enabled(ctx, LevelTrace) {
		start = time.Now()
	}
	c.logPdu.LogAttrs(ctx, slog.LevelDebug, "order batch", slog.Int("numOrders", numOrders), slog.Int("dataLen", len(orderData)))
	orders.DecodeOrders(&c.orderState, orderData, numOrders, c.executeOrder)
	if c.orderState.DebugBailReason != "" {
		c.logPdu.LogAttrs(ctx, slog.LevelWarn, "order decode bail", slog.String("reason", c.orderState.DebugBailReason), slog.Int("numOrders", numOrders))
	}
	if !start.IsZero() {
		c.logFp.LogAttrs(ctx, LevelTrace, "order batch",
			slog.Int("orders", numOrders),
			slog.Duration("total", time.Since(start)))
	}
}

// executeOrder draws a primary order or stores a secondary order in its
// cache. Primary orders need a framebuffer, which they draw into whether
// or not a bitmap callback is set, so that a viewer attaching later
// finds the screen and the glyphs and fragments the orders stored.
func (c *Client) executeOrder(state *orders.DecoderState, ord *orders.Order) {
	if ord.IsSecondary {
		c.executeSecondary(ord)
		return
	}
	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "primary order",
		slog.Int("type", int(ord.Type)),
		slog.Int("bL", int(state.Bounds.Left)), slog.Int("bT", int(state.Bounds.Top)),
		slog.Int("bR", int(state.Bounds.Right)), slog.Int("bB", int(state.Bounds.Bottom)))
	if c.framebuf == nil {
		return
	}
	c.clipActive = ord.HasBounds
	c.clipLeft, c.clipTop = int(state.Bounds.Left), int(state.Bounds.Top)
	c.clipRight, c.clipBottom = int(state.Bounds.Right), int(state.Bounds.Bottom)

	switch ord.Type {
	case orders.OrderGlyphIndex, orders.OrderFastIndex, orders.OrderFastGlyph:
		c.executeText(state, ord.Type)
	case orders.OrderOpaqueRect:
		c.executeOpaqueRect(&state.OpaqueRect)
	case orders.OrderPatBlt:
		c.executePatBlt(&state.PatBlt)
	case orders.OrderDstBlt:
		c.executeDstBlt(&state.DstBlt)
	case orders.OrderScrBlt:
		c.executeScrBlt(&state.ScrBlt)
	case orders.OrderMemBlt:
		c.executeMemBlt(&state.MemBlt)
	case orders.OrderMem3Blt:
		c.executeMem3Blt(&state.Mem3Blt)
	default:
		c.executeShape(state, ord.Type)
	}
}

// executeSecondary stores a glyph, bitmap or brush in its cache.
func (c *Client) executeSecondary(ord *orders.Order) {
	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "secondary order", slog.Int("type", int(ord.SecondaryType)), slog.Int("dataLen", len(ord.SecData)))
	switch ord.SecondaryType {
	case orders.SecondaryCacheGlyph:
		orders.DecodeCacheGlyph(&c.glyphCache, ord.SecData)
	case orders.SecondaryBitmapUncompressed, orders.SecondaryCacheBitmap,
		orders.SecondaryBitmapUncompV2, orders.SecondaryBitmapCompV2:
		c.decompBuf = c.bitmapCache.Decode(ord, c.decompBuf, c.palette())
	case orders.SecondaryCacheBrush:
		c.brushCache.Decode(ord.SecData, c.palette())
	default:
		c.logPdu.LogAttrs(context.Background(), slog.LevelWarn, "unhandled secondary order", slog.Int("type", int(ord.SecondaryType)))
	}
}

// executeShape draws lines, polygons, ellipses and desktop saves, which
// write the framebuffer directly and report the area they changed.
func (c *Client) executeShape(state *orders.DecoderState, typ byte) {
	switch typ {
	case orders.OrderLineTo:
		c.executeLineTo(&state.LineTo)
	case orders.OrderPolyline:
		c.executePolyline(&state.Polyline)
	case orders.OrderPolygonSC:
		c.executePolygonSC(&state.PolygonSC)
	case orders.OrderPolygonCB:
		c.executePolygonCB(&state.PolygonCB)
	case orders.OrderEllipseSC:
		c.executeEllipseSC(&state.EllipseSC)
	case orders.OrderEllipseCB:
		c.executeEllipseCB(&state.EllipseCB)
	case orders.OrderSaveBitmap:
		c.executeSaveBitmap(&state.SaveBitmap)
	}
}

// executeText draws a text order into a tile, or onto the framebuffer
// when the order has no text box (MS-RDPEGDI 2.2.2.2.1.1.2.13).
func (c *Client) executeText(state *orders.DecoderState, typ byte) {
	var pixels []byte
	var x, y, w, h int
	fb, cache, depth, pal := c.framebuf, &c.glyphCache, c.serverBpp, c.palette()
	c.framebufMu.Lock()
	switch typ {
	case orders.OrderGlyphIndex:
		pixels, x, y, w, h, c.glyphRenderBuf = orders.RenderGlyphIndex(c.glyphRenderBuf, &state.GlyphIndex, cache, depth, pal)
		if pixels == nil {
			x, y, w, h = orders.RenderGlyphIndexFB(fb.Pixels, fb.Width, fb.Height, &state.GlyphIndex, cache, depth, pal)
		}
	case orders.OrderFastIndex:
		pixels, x, y, w, h, c.glyphRenderBuf = orders.RenderFastIndex(c.glyphRenderBuf, &state.FastIndex, cache, depth, pal)
		if pixels == nil {
			x, y, w, h = orders.RenderFastIndexFB(fb.Pixels, fb.Width, fb.Height, &state.FastIndex, cache, depth, pal)
		}
	default:
		pixels, x, y, w, h, c.glyphRenderBuf = orders.RenderFastGlyph(c.glyphRenderBuf, &state.FastGlyph, cache, depth, pal)
		if pixels == nil {
			x, y, w, h = orders.RenderFastGlyphFB(fb.Pixels, fb.Width, fb.Height, &state.FastGlyph, cache, depth, pal)
		}
	}
	c.framebufMu.Unlock()
	if pixels == nil {
		c.emitDirtyRect(x, y, w, h)
		return
	}
	c.drawTile(pixels, x, y, w, h, true)
}

// executeOpaqueRect fills a rectangle with one color.
func (c *Client) executeOpaqueRect(s *orders.OpaqueRectState) {
	var pixels []byte
	var x, y, w, h int
	pixels, x, y, w, h, c.glyphRenderBuf = orders.RenderOpaqueRect(c.glyphRenderBuf, s, c.serverBpp, c.palette())
	if pixels != nil {
		c.drawTile(pixels, x, y, w, h, false)
	}
}

// logBlt records a raster operation after clipping.
func (c *Client) logBlt(name string, r *bltRect, rop byte) {
	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, name,
		slog.Int("x", r.dstX), slog.Int("y", r.dstY), slog.Int("w", r.w), slog.Int("h", r.h),
		slog.Int("sx", r.srcX), slog.Int("sy", r.srcY), slog.Int("rop", int(rop)))
}

// executeDstBlt applies a raster operation to the destination alone.
func (c *Client) executeDstBlt(s *orders.DstBltState) {
	r := bltRect{dstX: int(s.Left), dstY: int(s.Top), w: int(s.Width), h: int(s.Height)}
	if !c.clipBlt(&r, r.w, r.h) {
		return
	}
	c.logBlt("DstBlt", &r, s.Rop)
	c.blit(&r, s.Rop, &whitePattern, nil)
}

// executePatBlt combines a brush with the destination. A hollow brush
// draws nothing unless the operation ignores it.
func (c *Client) executePatBlt(s *orders.PatBltState) {
	if s.BrushStyle == brushNull && s.Rop != ropBlackness && s.Rop != ropWhiteness {
		return
	}
	r := bltRect{dstX: int(s.Left), dstY: int(s.Top), w: int(s.Width), h: int(s.Height)}
	if !c.clipBlt(&r, r.w, r.h) {
		return
	}
	fg := c.color(s.ForeColor)
	p := solidPattern(fg)
	if s.BrushStyle != brushSolid {
		b := c.resolveBrush(s.BrushStyle, s.BrushHatch, &s.BrushExtra)
		p = newPattern(&b, fg, c.color(s.BackColor), s.BrushOrgX, s.BrushOrgY)
	}
	c.logBlt("PatBlt", &r, s.Rop)
	c.blit(&r, s.Rop, &p, nil)
}

// executeScrBlt copies a screen rectangle with a raster operation. It
// reads the whole source first, so source and destination may overlap.
// Destination pixels whose source lies off the screen stay unchanged.
func (c *Client) executeScrBlt(s *orders.ScrBltState) {
	r := bltRect{dstX: int(s.Left), dstY: int(s.Top), srcX: int(s.SrcLeft), srcY: int(s.SrcTop), w: int(s.Width), h: int(s.Height)}
	if !c.clipBlt(&r, c.framebuf.Width, c.framebuf.Height) {
		return
	}
	c.logBlt("ScrBlt", &r, s.Rop)
	need := r.w * r.h * 4
	c.scrBltBuf = slices.Grow(c.scrBltBuf[:0], need)[:need]
	c.framebuf.ReadRect(c.scrBltBuf, r.srcX, r.srcY, r.w, r.h)
	if s.Rop == ropSrcCopy {
		c.framebufMu.Lock()
		c.framebuf.WriteRect(r.dstX, r.dstY, r.w, r.h, c.scrBltBuf)
		c.framebufMu.Unlock()
		c.emitPixels(r.dstX, r.dstY, r.w, r.h, c.scrBltBuf)
		return
	}
	r.srcX, r.srcY = 0, 0
	c.blit(&r, s.Rop, &whitePattern, &rasterImage{c.scrBltBuf, r.w, r.h})
}

// cachedBitmap returns the source of a MemBlt or Mem3Blt. The low byte
// of the cache ID selects the cache; the high byte is a palette index.
func (c *Client) cachedBitmap(name string, cacheID, index uint16) *orders.CachedBitmap {
	entry := c.bitmapCache.Get(int(cacheID&0xff), int(index))
	if entry == nil {
		c.logPdu.LogAttrs(context.Background(), slog.LevelWarn, name+" cache miss",
			slog.Int("cacheID", int(cacheID&0xff)), slog.Int("cacheIndex", int(index)))
	}
	return entry
}

// executeMemBlt draws a cached bitmap with a raster operation.
func (c *Client) executeMemBlt(s *orders.MemBltState) {
	entry := c.cachedBitmap("MemBlt", s.CacheID, s.CacheIndex)
	if entry == nil {
		return
	}
	r := bltRect{dstX: int(s.Left), dstY: int(s.Top), srcX: int(s.SrcLeft), srcY: int(s.SrcTop), w: int(s.Width), h: int(s.Height)}
	if !c.clipBlt(&r, entry.Width, entry.Height) {
		return
	}
	c.logBlt("MemBlt", &r, s.Rop)
	c.blit(&r, s.Rop, &whitePattern, &rasterImage{entry.Data, entry.Width, entry.Height})
}

// executeMem3Blt draws a cached bitmap combined with a brush. Solid,
// hollow and unresolved brushes have no set bits, so they use the
// foreground color.
func (c *Client) executeMem3Blt(s *orders.Mem3BltState) {
	entry := c.cachedBitmap("Mem3Blt", s.CacheID, s.CacheIndex)
	if entry == nil {
		return
	}
	r := bltRect{dstX: int(s.Left), dstY: int(s.Top), srcX: int(s.SrcLeft), srcY: int(s.SrcTop), w: int(s.Width), h: int(s.Height)}
	if !c.clipBlt(&r, entry.Width, entry.Height) {
		return
	}
	b, _ := c.lookupBrush(s.BrushStyle, s.BrushHatch, &s.BrushExtra)
	p := newPattern(&b, c.color(s.ForeColor), c.color(s.BackColor), s.BrushOrgX, s.BrushOrgY)
	c.logBlt("Mem3Blt", &r, s.Rop)
	c.blit(&r, s.Rop, &p, &rasterImage{entry.Data, entry.Width, entry.Height})
}

// executeLineTo draws a line directly into the framebuffer.
func (c *Client) executeLineTo(s *orders.LineToState) {
	c.framebufMu.Lock()
	x, y, w, h := orders.DrawLineTo(c.framebuf.Pixels, c.framebuf.Width, c.framebuf.Height, s, c.serverBpp, c.palette())
	c.framebufMu.Unlock()
	c.emitDirtyRect(x, y, w, h)
}

// executePolyline draws connected line segments directly into the framebuffer.
func (c *Client) executePolyline(s *orders.PolylineState) {
	var x, y, w, h int
	c.framebufMu.Lock()
	x, y, w, h, c.polyDeltaBuf = orders.DrawPolyline(
		c.framebuf.Pixels, c.framebuf.Width, c.framebuf.Height, s, c.polyDeltaBuf, c.serverBpp, c.palette())
	c.framebufMu.Unlock()
	c.emitDirtyRect(x, y, w, h)
}

// executeEllipseSC draws a solid-color ellipse directly into the framebuffer.
func (c *Client) executeEllipseSC(s *orders.EllipseSCState) {
	c.framebufMu.Lock()
	x, y, w, h := orders.DrawEllipseSC(c.framebuf.Pixels, c.framebuf.Width, c.framebuf.Height, s, c.serverBpp, c.palette())
	c.framebufMu.Unlock()
	c.emitDirtyRect(x, y, w, h)
}

// executePolygonSC fills a solid-color polygon directly in the
// framebuffer.
func (c *Client) executePolygonSC(s *orders.PolygonSCState) {
	var x, y, w, h int
	c.framebufMu.Lock()
	x, y, w, h, c.polyDeltaBuf = orders.DrawPolygonSC(
		c.framebuf.Pixels, c.framebuf.Width, c.framebuf.Height, s, c.polyDeltaBuf, c.serverBpp, c.palette())
	c.framebufMu.Unlock()
	c.emitDirtyRect(x, y, w, h)
}

// executePolygonCB draws a brush-filled polygon directly into the framebuffer.
func (c *Client) executePolygonCB(s *orders.PolygonCBState) {
	if s.BrushStyle == brushNull {
		return
	}
	fg, bg := c.color(s.ForeColor), c.color(s.BackColor)
	b := c.resolveBrush(s.BrushStyle, s.BrushHatch, &s.BrushExtra)
	var x, y, w, h int
	c.framebufMu.Lock()
	x, y, w, h, c.polyDeltaBuf = orders.DrawPolygonCB(
		c.framebuf.Pixels, c.framebuf.Width, c.framebuf.Height, s, c.polyDeltaBuf, c.serverBpp,
		b.mono, b.color, b.isColor,
		fg[0], fg[1], fg[2], bg[0], bg[1], bg[2],
		int(s.BrushOrgX), int(s.BrushOrgY), s.Rop2)
	c.framebufMu.Unlock()
	c.emitDirtyRect(x, y, w, h)
}

// executeEllipseCB draws a brush-filled ellipse directly into the framebuffer.
func (c *Client) executeEllipseCB(s *orders.EllipseCBState) {
	if s.BrushStyle == brushNull {
		return
	}
	fg, bg := c.color(s.ForeColor), c.color(s.BackColor)
	b := c.resolveBrush(s.BrushStyle, s.BrushHatch, &s.BrushExtra)
	c.framebufMu.Lock()
	x, y, w, h := orders.DrawEllipseCB(
		c.framebuf.Pixels, c.framebuf.Width, c.framebuf.Height, s, c.serverBpp,
		b.mono, b.color, b.isColor,
		fg[0], fg[1], fg[2], bg[0], bg[1], bg[2],
		int(s.BrushOrgX), int(s.BrushOrgY), s.Rop2)
	c.framebufMu.Unlock()
	c.emitDirtyRect(x, y, w, h)
}

// executeSaveBitmap handles the SaveBitmap/DesktopSave primary order.
// Action 0 saves a framebuffer rectangle to cache; action 1 restores it.
func (c *Client) executeSaveBitmap(s *orders.SaveBitmapState) {
	if c.desktopSaveBuf == nil {
		return
	}

	left := int(s.Left)
	top := int(s.Top)
	right := int(s.Right)
	bottom := int(s.Bottom)

	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "SaveBitmap",
		slog.Int("action", int(s.Action)), slog.Int("offset", int(s.Offset)),
		slog.Int("left", left), slog.Int("top", top),
		slog.Int("right", right), slog.Int("bottom", bottom))

	if s.Action == 0 {
		// Save: copy framebuffer region into desktop cache
		c.desktopSaveBuf.Save(s.Offset, left, top, right, bottom,
			c.framebuf.Pixels, c.framebuf.Width, c.framebuf.Height)
	} else {
		// Restore: copy desktop cache back into framebuffer
		c.framebufMu.Lock()
		x, y, w, h := c.desktopSaveBuf.Restore(s.Offset, left, top, right, bottom,
			c.framebuf.Pixels, c.framebuf.Width, c.framebuf.Height)
		c.framebufMu.Unlock()
		if w > 0 && h > 0 {
			c.emitDirtyRect(x, y, w, h)
		}
	}
}
