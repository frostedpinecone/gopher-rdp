package orders

import "encoding/binary"

// CachedGlyph stores a single cached glyph entry.
type CachedGlyph struct {
	X, Y   int16  // origin offset within glyph bitmap
	CX, CY uint16 // glyph bitmap dimensions
	Data   []byte // 1bpp bitmap, byte-aligned rows, MSB-first
}

// GlyphCache holds ten glyph caches and 256 replayable fragments.
type GlyphCache struct {
	caches   [10][254]CachedGlyph
	valid    [10][254]bool
	fragData [256][256]byte // fragment cache: 256 entries, up to 256 bytes each
	fragLen  [256]int       // length of each cached fragment
	fragSet  [256]bool      // whether fragment slot has been populated
}

// Set stores a glyph in the cache. It copies the data to avoid aliasing.
func (gc *GlyphCache) Set(cacheID, index uint8, g *CachedGlyph) {
	if cacheID >= 10 || index >= 254 {
		return
	}
	need := (int(g.CX) + 7) / 8 * int(g.CY)
	if len(g.Data) < need {
		return
	}
	dst := &gc.caches[cacheID][index]
	dst.X, dst.Y, dst.CX, dst.CY = g.X, g.Y, g.CX, g.CY
	dst.Data = append(dst.Data[:0], g.Data[:need]...)
	gc.valid[cacheID][index] = true
}

// Get returns a pointer to a cached glyph, or nil if not valid.
func (gc *GlyphCache) Get(cacheID, index uint8) *CachedGlyph {
	if cacheID >= 10 || index >= 254 {
		return nil
	}
	if !gc.valid[cacheID][index] {
		return nil
	}
	return &gc.caches[cacheID][index]
}

// SetFragment stores a glyph fragment in the fragment cache.
func (gc *GlyphCache) SetFragment(index uint8, data []byte) {
	gc.fragLen[index] = copy(gc.fragData[index][:], data)
	gc.fragSet[index] = true
}

// GetFragment returns the cached fragment data, or nil if not set.
func (gc *GlyphCache) GetFragment(index uint8) []byte {
	if !gc.fragSet[index] {
		return nil
	}
	return gc.fragData[index][:gc.fragLen[index]]
}

// DecodeCacheGlyph validates all Revision 1 records before replacing
// cached glyphs. Optional Unicode characters follow the last bitmap.
func DecodeCacheGlyph(cache *GlyphCache, data []byte) {
	if len(data) < 2 || data[0] >= 10 {
		return
	}
	id, count := data[0], int(data[1])
	data = data[2:]
	if count > len(data)/10 {
		return
	}
	type record struct {
		index uint8
		glyph CachedGlyph
	}
	records := make([]record, count)
	for i := range records {
		if len(data) < 10 {
			return
		}
		index := binary.LittleEndian.Uint16(data)
		if index >= 254 {
			return
		}
		g := CachedGlyph{
			X: signed16(data[2:]), Y: signed16(data[4:]),
			CX: binary.LittleEndian.Uint16(data[6:]), CY: binary.LittleEndian.Uint16(data[8:]),
		}
		data = data[10:]
		size := (int(g.CX) + 7) / 8 * int(g.CY)
		padded := (size + 3) &^ 3
		if padded > len(data) {
			return
		}
		g.Data = data[:size]
		records[i] = record{index: uint8(index), glyph: g}
		data = data[padded:]
	}
	for i := range records {
		cache.Set(id, records[i].index, &records[i].glyph)
	}
}

// signed16 reads a little-endian two's-complement coordinate.
func signed16(data []byte) int16 {
	return int16(data[0]) | int16(data[1])<<8
}
