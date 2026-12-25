package egfx

import (
	"context"
	"encoding/binary"
	"image"
	"log/slog"

	"github.com/frostedpinecone/gopher-rdp/protocol/rfx"
	"github.com/frostedpinecone/gopher-rdp/protocol/rle"
	sloghex "github.com/frostedpinecone/gopher-rdp/util"
)

// bitmapPayload reads the length and bitmap following a wire header.
func bitmapPayload(data []byte) ([]byte, bool) {
	size := binary.LittleEndian.Uint32(data)
	pixels := data[4:]
	if uint64(size) > uint64(len(pixels)) {
		return nil, false
	}
	return pixels[:size:size], true
}

// handleWireToSurface1 decodes a bitmap or forwards an H.264 stream.
func (h *Handler) handleWireToSurface1(data []byte) {
	if len(data) < 17 {
		return
	}
	surfID := binary.LittleEndian.Uint16(data)
	codecID := binary.LittleEndian.Uint16(data[2:4])
	rect := readRect(data[5:13])
	payload, ok := bitmapPayload(data[13:])
	if !ok {
		h.log.Warn("WireToSurface1 bitmap data truncated")
		return
	}
	surf := h.surfaces[surfID]
	if surf == nil {
		h.log.Warn("WireToSurface1 unknown surface", "surfaceId", surfID)
		return
	}
	if !surf.contains(rect) {
		return
	}
	h.log.Debug("WireToSurface1", slog.Int("surfaceId", int(surfID)), sloghex.Hex4("codecId", codecID),
		slog.Int("left", rect.Min.X), slog.Int("top", rect.Min.Y), slog.Int("right", rect.Max.X), slog.Int("bottom", rect.Max.Y),
		slog.Int("width", rect.Dx()), slog.Int("height", rect.Dy()), slog.Int("bitmapLen", len(payload)))

	switch codecID {
	case CodecAVC420, CodecAVC444, CodecAVC444v2:
		h.handleAVC(surfID, codecID, rect, payload)
		return
	case CodecUncompressed:
		if len(payload) < rect.Dx()*rect.Dy()*4 {
			return
		}
		h.surfaceMu.Lock()
		surf.writeBGRX(rect, payload)
		h.surfaceMu.Unlock()
	case CodecPlanar, CodecClearCodec:
		if !h.decodeBitmap(codecID, rect.Size(), payload) {
			return
		}
		h.surfaceMu.Lock()
		copyRows(surf.pixelsAt(rect.Min), int(surf.Width)*4, h.codecBuf, rect.Dx()*4, rect.Size())
		h.surfaceMu.Unlock()
	default:
		h.log.Warn("unsupported codec", sloghex.Hex4("codecId", codecID))
		return
	}
	h.notifyBitmap(surfID, rect)
}

// writeBGRX converts top-down wire pixels directly into surface rows.
// The caller checks the full payload before the first write.
func (s *Surface) writeBGRX(rect image.Rectangle, data []byte) {
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		row := s.pixelsAt(image.Pt(rect.Min.X, y))[:rect.Dx()*4]
		for len(row) >= 4 {
			row[0], row[1], row[2], row[3] = data[2], data[1], data[0], 0xff
			row, data = row[4:], data[4:]
		}
	}
}

// decodeBitmap fills the reusable buffer with top-down RGBA pixels.
func (h *Handler) decodeBitmap(codecID uint16, size image.Point, data []byte) bool {
	var err error
	if codecID == CodecPlanar {
		// EGFX planar data is already top-down, unlike legacy bitmaps.
		h.codecBuf, err = rle.DecompressPlanar(h.codecBuf[:0], size.X, size.Y, data)
	} else {
		if h.clearcodec == nil {
			h.log.Warn("ClearCodec data but no decoder set")
			return false
		}
		h.codecBuf, err = h.clearcodec.Decompress(h.codecBuf[:0], size.X, size.Y, data)
	}
	if err != nil {
		h.log.Error("bitmap decompress error", "codecId", codecID, "err", err)
		return false
	}
	if len(h.codecBuf) < size.X*size.Y*4 {
		return false
	}
	if codecID == CodecClearCodec && h.log.Enabled(context.Background(), levelTrace) {
		mid := h.codecBuf[(size.Y/2*size.X+size.X/2)*4:]
		h.log.Log(context.Background(), levelTrace, "ClearCodec output midPixel",
			"width", size.X, "height", size.Y, "r", mid[0], "g", mid[1], "b", mid[2], "a", mid[3])
	}
	return true
}

// handleWireToSurface2 decodes a progressive update for one surface.
func (h *Handler) handleWireToSurface2(data []byte) {
	if len(data) < 13 {
		return
	}
	surfID := binary.LittleEndian.Uint16(data)
	codecID := binary.LittleEndian.Uint16(data[2:4])
	ctxID := binary.LittleEndian.Uint32(data[4:8])
	if codecID != CodecProgressive {
		h.log.Warn("WireToSurface2 unsupported codec", sloghex.Hex4("codecId", codecID),
			slog.Int("surfaceId", int(surfID)), slog.Uint64("ctxId", uint64(ctxID)))
		return
	}
	payload, ok := bitmapPayload(data[9:])
	if !ok {
		h.log.Warn("WireToSurface2 bitmap data truncated")
		return
	}
	surf := h.surfaces[surfID]
	if surf == nil {
		h.log.Warn("WireToSurface2 unknown surface", "surfaceId", surfID)
		return
	}

	// The encoding context can change between updates that share tile
	// coefficients. Keep progressive state keyed by surface.
	regions, err := h.progressive.Decode(payload, uint32(surfID))
	if err != nil {
		h.log.Error("progressive decode error", "surfaceId", surfID, "ctxId", ctxID, "err", err)
		return
	}
	for i, region := range regions {
		h.paintRegion(surf, i, region)
	}
}

// regionRect converts the decoder's left, top, right and bottom endpoints.
func regionRect(r [4]uint16) image.Rectangle {
	return image.Rectangle{Min: image.Pt(int(r[0]), int(r[1])), Max: image.Pt(int(r[2]), int(r[3]))}
}

// paintRegion also replays cached tiles for areas covered by later updates
// in the frame. Only newly decoded tiles belong to the caller's pool.
func (h *Handler) paintRegion(surf *Surface, index int, region rfx.Region) {
	debug := h.log.Enabled(context.Background(), slog.LevelDebug)
	var bounds image.Rectangle
	for _, r := range region.Rects {
		if debug {
			h.log.Debug("WireToSurface2 region rect", "surfaceId", surf.ID, "region", index,
				"left", r[0], "top", r[1], "right", r[2], "bottom", r[3])
		}
		bounds = bounds.Union(regionRect(r).Intersect(surf.bounds()))
	}
	decoded := make(map[image.Point]struct{}, len(region.Tiles))
	for _, tile := range region.Tiles {
		if debug {
			h.log.Debug("WireToSurface2 tile", "surfaceId", surf.ID, "region", index, "tileX", tile.X, "tileY", tile.Y)
		}
		decoded[image.Pt(tile.X, tile.Y)] = struct{}{}
		h.paintTile(surf, tile, region.Rects)
		rfx.ReleaseTileBuffer(tile.Data)
	}
	if bounds.Empty() {
		return
	}
	cached := h.progressive.GetCachedTiles(uint32(surf.ID), bounds.Min.X, bounds.Min.Y, bounds.Max.X, bounds.Max.Y)
	for _, tile := range cached {
		if _, ok := decoded[image.Pt(tile.X, tile.Y)]; !ok {
			h.paintTile(surf, tile, region.Rects)
		}
	}
}

// paintTile clips each update to the tile, surface and individual region
// rectangle. Painting the bounding box would overwrite unrelated pixels.
func (h *Handler) paintTile(surf *Surface, tile rfx.DecodedTile, rects [][4]uint16) {
	const side = 64
	if len(tile.Data) < side*side*4 {
		return
	}
	start := image.Pt(tile.X, tile.Y)
	bounds := image.Rect(0, 0, side, side).Add(start).Intersect(surf.bounds())
	for _, r := range rects {
		rect := regionRect(r).Intersect(bounds)
		if rect.Empty() {
			continue
		}
		offset := rect.Min.Sub(start)
		pixels := tile.Data[(offset.Y*side+offset.X)*4:]
		h.surfaceMu.Lock()
		copyRows(surf.pixelsAt(rect.Min), int(surf.Width)*4, pixels, side*4, rect.Size())
		h.surfaceMu.Unlock()
		h.notifyBitmap(surf.ID, rect)
	}
}
