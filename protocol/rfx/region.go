package rfx

import (
	"encoding/binary"
	"fmt"
	"math"
)

// Block types from MS-RDPEGFX 2.2.4.2.1.
const (
	// blockSync carries the codec magic and version.
	blockSync = 0xCCC0
	// blockFrameBegin starts a progressive frame.
	blockFrameBegin = 0xCCC1
	// blockFrameEnd closes a progressive frame.
	blockFrameEnd = 0xCCC2
	// blockCtx describes the encoding context.
	blockCtx = 0xCCC3
	// blockRegion holds the rectangles, tables and tile array.
	blockRegion = 0xCCC4
	// blockTileSimple carries full-quality coefficients or differences.
	blockTileSimple = 0xCCC5
	// blockTileFirst starts a progressive tile at a given quality.
	blockTileFirst = 0xCCC6
	// blockTileUpgr refines a previously decoded tile.
	blockTileUpgr = 0xCCC7
)

// regionData holds the tables shared by every tile in a region.
type regionData struct {
	rects       [][4]uint16
	quants      [][10]uint8
	progressive []progQuantEntry
	extrapolate bool
	tiles       []tileJob
}

// progQuantEntry holds one progressive table for each color component.
type progQuantEntry struct {
	y, cb, cr [10]uint8
}

// tileJob borrows compressed component streams from the current packet.
// The decoder assigns the coefficient buffer before starting the workers.
type tileJob struct {
	kind       uint16
	key        [2]int
	quant      [3]byte
	quality    byte
	difference bool
	streams    [6][]byte
	tc         *tileCoeffs
}

// readBlock splits a six-byte header and its body from the next block.
// The 32-bit wire size includes the header. Check it before slicing.
func readBlock(data []byte) (kind uint16, body, rest []byte, err error) {
	if len(data) < 6 {
		return 0, nil, nil, fmt.Errorf("rfx: truncated block header")
	}
	size := binary.LittleEndian.Uint32(data[2:6])
	if size < 6 || uint64(size) > uint64(len(data)) {
		return 0, nil, nil, fmt.Errorf("rfx: invalid block size %d in %d bytes", size, len(data))
	}
	return binary.LittleEndian.Uint16(data), data[6:size:size], data[size:], nil
}

// parseRegions checks the whole message before updating the tile cache.
func parseRegions(data []byte) ([]regionData, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("rfx: empty message")
	}
	var regions []regionData
	for len(data) > 0 {
		kind, body, rest, err := readBlock(data)
		if err != nil {
			return nil, err
		}
		switch kind {
		case blockSync:
			if len(body) < 4 || binary.LittleEndian.Uint32(body) != 0xcaccacca {
				return nil, fmt.Errorf("rfx: invalid sync magic")
			}
		case blockRegion:
			region, err := parseRegion(body)
			if err != nil {
				return nil, fmt.Errorf("rfx: region %d: %w", len(regions), err)
			}
			regions = append(regions, region)
		case blockFrameBegin, blockFrameEnd, blockCtx:
			// EGFX supplies the surface context and owns frame boundaries.
		default:
			return nil, fmt.Errorf("rfx: unknown block type %#x", kind)
		}
		data = rest
	}
	return regions, nil
}

// parseRegion validates the complete table layout before allocating slices.
// All counts are at most 16 bits, including on 32-bit hosts.
func parseRegion(data []byte) (regionData, error) {
	var r regionData
	if len(data) < 12 || data[0] != tileSize {
		return r, fmt.Errorf("invalid region header")
	}
	rects := int(binary.LittleEndian.Uint16(data[1:3]))
	quants, progressive := int(data[3]), int(data[4])
	r.extrapolate = data[5]&1 != 0
	tiles := int(binary.LittleEndian.Uint16(data[6:8]))
	tileBytes := binary.LittleEndian.Uint32(data[8:12])
	data = data[12:]
	tables := rects*8 + quants*5 + progressive*16
	if rects == 0 || quants > 7 || tables > len(data) {
		return r, fmt.Errorf("invalid rectangle or quantization tables")
	}
	payload := data[tables:]
	if uint64(tileBytes) != uint64(len(payload)) || tiles > len(payload)/22 {
		return r, fmt.Errorf("invalid tile array: %d tiles in %d bytes", tiles, tileBytes)
	}
	r.rects = make([][4]uint16, rects)
	for i := range r.rects {
		x, y := binary.LittleEndian.Uint16(data), binary.LittleEndian.Uint16(data[2:])
		w, h := binary.LittleEndian.Uint16(data[4:]), binary.LittleEndian.Uint16(data[6:])
		if w > math.MaxUint16-x || h > math.MaxUint16-y {
			return r, fmt.Errorf("rectangle %d exceeds coordinate range", i)
		}
		r.rects[i] = [4]uint16{x, y, x + w, y + h}
		data = data[8:]
	}
	r.quants = make([][10]uint8, quants)
	for i := range r.quants {
		r.quants[i] = parseQuantValues(data)
		data = data[5:]
	}
	r.progressive = make([]progQuantEntry, progressive)
	for i := range r.progressive {
		// The first byte is a quality label. Tiles select tables by index.
		r.progressive[i] = progQuantEntry{
			y: parseQuantValues(data[1:]), cb: parseQuantValues(data[6:]), cr: parseQuantValues(data[11:]),
		}
		data = data[16:]
	}
	err := r.parseTiles(payload, tiles)
	return r, err
}

// parseTiles requires the declared tiles to consume the entire array.
func (r *regionData) parseTiles(data []byte, count int) error {
	r.tiles = make([]tileJob, count)
	for i := range r.tiles {
		kind, body, rest, err := readBlock(data)
		if err != nil {
			return fmt.Errorf("tile %d: %w", i, err)
		}
		if err := r.tiles[i].parse(kind, body); err != nil {
			return fmt.Errorf("tile %d: %w", i, err)
		}
		data = rest
	}
	if len(data) != 0 {
		return fmt.Errorf("unexpected %d bytes after tile array", len(data))
	}
	return nil
}

// parse splits a tile into its component streams. Simple and first tiles
// include a tail after Y, Cb and Cr. Upgrades have three SRL/RAW pairs.
func (t *tileJob) parse(kind uint16, data []byte) error {
	if len(data) < 8 {
		return fmt.Errorf("truncated tile header")
	}
	t.kind = kind
	t.quant = [3]byte(data[:3])
	t.key = [2]int{int(binary.LittleEndian.Uint16(data[3:])), int(binary.LittleEndian.Uint16(data[5:]))}
	count := 4
	switch kind {
	case blockTileSimple:
		t.difference = data[7]&1 != 0
		t.quality = 0xff
		data = data[8:]
	case blockTileFirst:
		if len(data) < 9 {
			return fmt.Errorf("missing tile quality")
		}
		t.difference = data[7]&1 != 0
		t.quality = data[8]
		data = data[9:]
	case blockTileUpgr:
		t.quality = data[7]
		count = 6
		data = data[8:]
	default:
		return fmt.Errorf("unknown tile type %#x", kind)
	}
	if len(data) < count*2 {
		return fmt.Errorf("truncated stream lengths")
	}
	payload := data[count*2:]
	for i := range count {
		n := int(binary.LittleEndian.Uint16(data[i*2:]))
		if n > len(payload) {
			return fmt.Errorf("truncated stream %d", i)
		}
		t.streams[i] = payload[:n:n]
		payload = payload[n:]
	}
	if len(payload) != 0 {
		return fmt.Errorf("unexpected %d bytes after tile streams", len(payload))
	}
	return nil
}
