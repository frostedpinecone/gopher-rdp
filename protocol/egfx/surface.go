package egfx

import (
	"encoding/binary"
	"image"
	"slices"

	"github.com/frostedpinecone/gopher-rdp/protocol/internal/bitmap"
)

// readPoint decodes a four-byte point in surface coordinates.
func readPoint(data []byte) image.Point {
	return image.Pt(int(binary.LittleEndian.Uint16(data)), int(binary.LittleEndian.Uint16(data[2:])))
}

// readRect preserves reversed endpoints so an invalid rectangle stays empty.
func readRect(data []byte) image.Rectangle {
	return image.Rectangle{Min: readPoint(data), Max: readPoint(data[4:])}
}

// bounds returns the drawable area in surface coordinates.
func (s *Surface) bounds() image.Rectangle {
	return image.Rect(0, 0, int(s.Width), int(s.Height))
}

// contains checks both dimensions before any pixel offset is computed.
func (s *Surface) contains(rect image.Rectangle) bool {
	return !rect.Empty() && rect.In(s.bounds())
}

// pixelsAt returns the pixels starting at a point inside the surface.
// Successive rows retain the full surface stride.
func (s *Surface) pixelsAt(p image.Point) []byte {
	return s.Data[(p.Y*int(s.Width)+p.X)*4:]
}

// copyRows copies a validated RGBA rectangle between disjoint buffers.
// Each slice starts at the first pixel of the rectangle.
func copyRows(dst []byte, dstStride int, src []byte, srcStride int, size image.Point) {
	rowBytes := size.X * 4
	for y := range size.Y {
		d, s := y*dstStride, y*srcStride
		copy(dst[d:d+rowBytes], src[s:s+rowBytes])
	}
}

// handleSolidFill paints the complete rectangles in a SolidFill command.
func (h *Handler) handleSolidFill(data []byte) {
	if len(data) < 8 {
		return
	}
	surf := h.surfaces[binary.LittleEndian.Uint16(data)]
	count := int(binary.LittleEndian.Uint16(data[6:8]))
	if surf == nil || count > len(data[8:])/8 {
		return
	}
	color := [4]byte{data[4], data[3], data[2], 0xff}
	h.log.Debug("SolidFill", "surfaceId", surf.ID, "b", data[2], "g", data[3], "r", data[4], "rectCount", count)
	for raw := range slices.Chunk(data[8:8+8*count], 8) {
		rect := readRect(raw)
		if !surf.contains(rect) {
			continue
		}
		h.log.Debug("SolidFill rect", "left", rect.Min.X, "top", rect.Min.Y,
			"right", rect.Max.X, "bottom", rect.Max.Y)
		h.surfaceMu.Lock()
		surf.fill(rect, color)
		h.surfaceMu.Unlock()
		h.notifyBitmap(surf.ID, rect)
	}
}

// fill writes an opaque RGBA color to a validated rectangle.
func (s *Surface) fill(rect image.Rectangle, color [4]byte) {
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		row := s.pixelsAt(image.Pt(rect.Min.X, y))[:rect.Dx()*4]
		for len(row) >= 4 {
			copy(row[:4], color[:])
			row = row[4:]
		}
	}
}

// destinationPoints returns the declared point list only if it is complete.
func destinationPoints(data []byte) []byte {
	count := int(binary.LittleEndian.Uint16(data))
	points := data[2:]
	if count > len(points)/4 {
		return nil
	}
	return points[:4*count]
}

// copyToPoints paints each destination that fits the surface. Checking
// the flat buffer length alone would allow a row to spill into the next.
func (h *Handler) copyToPoints(dst *Surface, points, pixels []byte, stride int, size image.Point) {
	for raw := range slices.Chunk(points, 4) {
		p := readPoint(raw)
		rect := image.Rectangle{Min: p, Max: p.Add(size)}
		if !dst.contains(rect) {
			continue
		}
		h.log.Debug("copy destination", "surfaceId", dst.ID, "dstX", p.X, "dstY", p.Y,
			"dstRight", rect.Max.X, "dstBottom", rect.Max.Y)
		h.surfaceMu.Lock()
		copyRows(dst.pixelsAt(p), int(dst.Width)*4, pixels, stride, size)
		h.surfaceMu.Unlock()
		h.notifyBitmap(dst.ID, rect)
	}
}

// handleSurfaceToSurface copies a source rectangle to one or more points.
func (h *Handler) handleSurfaceToSurface(data []byte) {
	if len(data) < 14 {
		return
	}
	src := h.surfaces[binary.LittleEndian.Uint16(data)]
	dst := h.surfaces[binary.LittleEndian.Uint16(data[2:4])]
	rect := readRect(data[4:12])
	points := destinationPoints(data[12:])
	if src == nil || dst == nil || !src.contains(rect) || len(points) == 0 {
		return
	}
	h.log.Debug("SurfaceToSurface", "srcSurf", src.ID, "dstSurf", dst.ID,
		"srcLeft", rect.Min.X, "srcTop", rect.Min.Y, "srcRight", rect.Max.X,
		"srcBottom", rect.Max.Y, "destPtsCount", len(points)/4)

	pixels := src.pixelsAt(rect.Min)
	stride := int(src.Width) * 4
	if src == dst {
		// Snapshot once. The first destination may overwrite the source
		// pixels needed for a later destination in the same command.
		rowBytes := rect.Dx() * 4
		h.blitTmpBuf = bitmap.Resize(h.blitTmpBuf, rowBytes*rect.Dy())
		copyRows(h.blitTmpBuf, rowBytes, pixels, stride, rect.Size())
		pixels, stride = h.blitTmpBuf, rowBytes
	}
	h.copyToPoints(dst, points, pixels, stride, rect.Size())
}

// handleSurfaceToCache saves a packed copy of a surface rectangle.
func (h *Handler) handleSurfaceToCache(data []byte) {
	if len(data) < 20 {
		return
	}
	surf := h.surfaces[binary.LittleEndian.Uint16(data)]
	// The eight-byte cache key precedes the slot used for lookups.
	slot := binary.LittleEndian.Uint16(data[10:12])
	rect := readRect(data[12:20])
	if surf == nil || !surf.contains(rect) {
		return
	}
	need := rect.Dx() * rect.Dy() * 4
	oldSize := 0
	if old := h.cache[slot]; old != nil {
		oldSize = len(old.data)
	}
	if need > maxGraphicsBytes-h.pixelBytes+oldSize {
		h.log.Warn("bitmap cache exceeds pixel memory limit")
		return
	}
	const maxCacheEntries = 8192
	if h.cache[slot] == nil && len(h.cache) >= maxCacheEntries {
		h.log.Warn("cache limit reached, evicting an entry", "limit", maxCacheEntries)
		for k, entry := range h.cache {
			h.pixelBytes -= len(entry.data)
			delete(h.cache, k)
			break
		}
	}
	pixels := make([]byte, need)
	copyRows(pixels, rect.Dx()*4, surf.pixelsAt(rect.Min), int(surf.Width)*4, rect.Size())
	h.cache[slot] = &cacheEntry{data: pixels, width: rect.Dx(), height: rect.Dy()}
	h.pixelBytes += need - oldSize
	h.log.Debug("SurfaceToCache", "surfaceId", surf.ID, "cacheSlot", slot,
		"left", rect.Min.X, "top", rect.Min.Y, "right", rect.Max.X, "bottom", rect.Max.Y)
}

// handleCacheToSurface restores a packed bitmap at each destination.
func (h *Handler) handleCacheToSurface(data []byte) {
	if len(data) < 6 {
		return
	}
	slot := binary.LittleEndian.Uint16(data)
	surfID := binary.LittleEndian.Uint16(data[2:4])
	entry := h.cache[slot]
	if entry == nil {
		h.log.Warn("CacheToSurface cache slot is nil", "cacheSlot", slot)
		return
	}
	surf := h.surfaces[surfID]
	if surf == nil {
		h.log.Warn("CacheToSurface surface not found", "surfaceId", surfID)
		return
	}
	points := destinationPoints(data[4:])
	h.log.Debug("CacheToSurface", "surfaceId", surfID, "cacheSlot", slot,
		"width", entry.width, "height", entry.height, "destPtsCount", len(points)/4)
	h.copyToPoints(surf, points, entry.data, entry.width*4, image.Pt(entry.width, entry.height))
}
