package orders

import (
	"encoding/binary"
	"errors"

	"github.com/frostedpinecone/gopher-rdp/protocol/internal/bitmap"
	"github.com/frostedpinecone/gopher-rdp/protocol/rle"
)

// CachedBitmap stores a bottom-up RGBA tile for MemBlt and Mem3Blt.
type CachedBitmap struct {
	Width, Height int
	Data          []byte
}

// NumBitmapCaches is the maximum number of Revision 2 bitmap caches.
const NumBitmapCaches = 5

// WaitingListIndex is the special cache index used by the server when
// CBR2_DO_NOT_CACHE is set. The bitmap is parked here and only promoted
// to a real slot on second reference. Maps to the n+1 entry per cell.
const WaitingListIndex = 32767

// BitmapCache holds one additional waiting list slot per cell.
type BitmapCache struct {
	entries [NumBitmapCaches][]CachedBitmap
	valid   [NumBitmapCaches][]bool
}

// Init allocates the cache arrays with the given sizes per cache.
// Each cell gets size+1 entries to accommodate the waiting list slot.
func (bc *BitmapCache) Init(sizes [NumBitmapCaches]int) {
	for i, sz := range sizes {
		bc.entries[i] = make([]CachedBitmap, sz+1) // +1 for waiting list
		bc.valid[i] = make([]bool, sz+1)
	}
}

// slot resolves a wire index without exposing the extra slot as a
// regular index. An uninitialized cell has no waiting list either.
func (bc *BitmapCache) slot(cacheID, index int) int {
	if cacheID < 0 || cacheID >= NumBitmapCaches {
		return -1
	}
	n := len(bc.entries[cacheID]) - 1
	if index == WaitingListIndex {
		return n
	}
	if index < 0 || index >= n {
		return -1
	}
	return index
}

// Set copies a complete RGBA bitmap into the specified cache slot.
func (bc *BitmapCache) Set(cacheID, index, width, height int, data []byte) {
	slot := bc.slot(cacheID, index)
	need := bitmap.RGBABytes(width, height)
	if slot < 0 || need == 0 || need > len(data) {
		return
	}
	dst := &bc.entries[cacheID][slot]
	dst.Width, dst.Height = width, height
	dst.Data = bitmap.Resize(dst.Data, need)
	copy(dst.Data, data)
	bc.valid[cacheID][slot] = true
}

// Get returns a pointer to a cached bitmap, or nil if unavailable.
func (bc *BitmapCache) Get(cacheID, index int) *CachedBitmap {
	slot := bc.slot(cacheID, index)
	if slot < 0 || !bc.valid[cacheID][slot] {
		return nil
	}
	return &bc.entries[cacheID][slot]
}

// Reset clears all valid flags (entries are lazily overwritten).
func (bc *BitmapCache) Reset() {
	for i := range bc.valid {
		clear(bc.valid[i])
	}
}

// readVar2 reads a one- or two-byte unsigned integer. A negative
// offset signals a truncated field and propagates to subsequent reads.
func readVar2(data []byte, off int) (uint16, int) {
	if off < 0 || off >= len(data) {
		return 0, -1
	}
	b := data[off]
	if b&0x80 != 0 {
		if len(data)-off < 2 {
			return 0, -1
		}
		return uint16(b&0x7F)<<8 | uint16(data[off+1]), off + 2
	}
	return uint16(b), off + 1
}

// readVar4 reads a length using the top two bits as the count
// of additional big-endian bytes.
func readVar4(data []byte, off int) (uint32, int) {
	if off < 0 || off >= len(data) {
		return 0, -1
	}
	b := data[off]
	extra := int((b & 0xC0) >> 6)
	v := uint32(b & 0x3F)
	off++
	if extra > len(data)-off {
		return 0, -1
	}
	for range extra {
		v = (v << 8) | uint32(data[off])
		off++
	}
	return v, off
}

// bppFromID maps the shared bitmap and brush format IDs to color depths.
func bppFromID(id byte) int {
	switch id {
	case 3, 4, 5, 6:
		return (int(id) - 2) * 8
	default:
		return 0
	}
}

const (
	// sameHeight omits the height from a square Revision 2 bitmap.
	sameHeight = 0x0080
	// persistentKey adds an eight-byte cache key.
	persistentKey = 0x0100
	// noCompressionHeader omits the eight-byte header in either revision.
	noCompressionHeader = 0x0400
	// doNotCache selects the waiting list for a Revision 2 bitmap.
	doNotCache = 0x0800
)

// bitmapOrder describes a complete cache bitmap before decompression.
type bitmapOrder struct {
	cell, index   int
	width, height int
	bpp           int
}

// Decode handles a Revision 1 or 2 bitmap order, including optional
// compression headers. It returns reusable decompression storage.
func (bc *BitmapCache) Decode(o *Order, scratch []byte, pal *[256][3]byte) []byte {
	data := o.SecData
	switch o.SecondaryType {
	case SecondaryBitmapUncompV2, SecondaryBitmapCompV2:
		return DecodeCacheBitmapV2(bc, o.ExtraFlags, data, o.SecondaryType == SecondaryBitmapCompV2, scratch, pal)
	case SecondaryBitmapUncompressed, SecondaryCacheBitmap:
		if len(data) < 9 || data[0] > 2 {
			return scratch
		}
	default:
		return scratch
	}
	b := bitmapOrder{
		cell: int(data[0]), index: int(binary.LittleEndian.Uint16(data[7:])),
		width: int(data[2]), height: int(data[3]), bpp: int(data[4]),
	}
	length := int(binary.LittleEndian.Uint16(data[5:]))
	if length != len(data)-9 || b.index == WaitingListIndex {
		return scratch
	}
	return b.store(bc, data[9:], o.SecondaryType == SecondaryCacheBitmap, o.ExtraFlags, scratch, pal)
}

// DecodeCacheBitmapV1 decodes a Revision 1 payload without a compression
// header. Use [BitmapCache.Decode] when the order flags are available.
func DecodeCacheBitmapV1(cache *BitmapCache, data []byte, compressed bool,
	scratch []byte, pal *[256][3]byte) []byte {
	o := Order{SecondaryType: SecondaryBitmapUncompressed, SecData: data}
	if compressed {
		o.SecondaryType = SecondaryCacheBitmap
		o.ExtraFlags = noCompressionHeader
	}
	return cache.Decode(&o, scratch, pal)
}

// DecodeCacheBitmapV2 reads the optional key, variable-width dimensions,
// payload size and index before changing any cache entry.
func DecodeCacheBitmapV2(cache *BitmapCache, flags uint16, data []byte, compressed bool,
	scratch []byte, pal *[256][3]byte) []byte {
	off := 0
	if flags&persistentKey != 0 {
		off = 8
	}
	width, off := readVar2(data, off)
	height := width
	if flags&sameHeight == 0 {
		height, off = readVar2(data, off)
	}
	length, off := readVar4(data, off)
	index, off := readVar2(data, off)
	if off < 0 || int(length) != len(data)-off {
		return scratch
	}
	if flags&doNotCache != 0 {
		index = WaitingListIndex
	} else if index == WaitingListIndex {
		return scratch
	}
	b := bitmapOrder{
		cell: int(flags & 7), index: int(index), width: int(width), height: int(height),
		bpp: bppFromID(byte((flags >> 3) & 15)),
	}
	return b.store(cache, data[off:], compressed, flags, scratch, pal)
}

// store delays publication until every row is available. The decompressor
// and the raw bitmap stream both supply rows from bottom to top.
func (b bitmapOrder) store(cache *BitmapCache, data []byte, compressed bool, flags uint16,
	scratch []byte, pal *[256][3]byte) []byte {
	size := bitmap.RGBABytes(b.width, b.height)
	slot := cache.slot(b.cell, b.index)
	if size == 0 || slot < 0 {
		return scratch
	}
	switch b.bpp {
	case 8, 15, 16, 24, 32:
	default:
		return scratch
	}
	if compressed {
		pixels, err := b.decompress(scratch, data, flags)
		if err != nil {
			return scratch
		}
		scratch = pixels
		if b.bpp == 32 {
			cache.Set(b.cell, b.index, b.width, b.height, pixels)
			return scratch
		}
		data = pixels
	}

	row := b.width * ((b.bpp + 7) / 8)
	stride := row
	if len(data) != row*b.height {
		stride = (row + 3) &^ 3
		if len(data) != stride*b.height {
			return scratch
		}
	}
	dst := &cache.entries[b.cell][slot]
	dst.Data = bitmap.Resize(dst.Data, size)
	for y := range b.height {
		start := y * b.width * 4
		convertRow(dst.Data[start:start+b.width*4], data[y*stride:y*stride+row], b.bpp, pal)
	}
	dst.Width, dst.Height = b.width, b.height
	cache.valid[b.cell][slot] = true
	return scratch
}

// decompress accounts for the header included in the declared length.
// Planar data already decodes to RGBA. Interleaved RLE keeps its depth.
func (b bitmapOrder) decompress(scratch, data []byte, flags uint16) ([]byte, error) {
	if flags&noCompressionHeader == 0 {
		if len(data) < 8 || int(binary.LittleEndian.Uint16(data[2:])) != len(data)-8 {
			return nil, errors.New("invalid bitmap compression header")
		}
		data = data[8:]
	}
	if b.bpp == 32 {
		return rle.DecompressPlanar(scratch, b.width, b.height, data)
	}
	return rle.DecompressInto(scratch, b.width, b.height, b.bpp, data)
}

// convertRow expands one complete row of bitmap or brush pixels to RGBA.
// Color triplets and quads arrive blue first. Ignore the padding byte.
func convertRow(dst, src []byte, bpp int, pal *[256][3]byte) {
	step := (bpp + 7) / 8
	for len(dst) >= 4 {
		var r, g, b byte
		switch bpp {
		case 8:
			r, g, b = ColourToRGBA(uint32(src[0]), bpp, pal)
		case 15, 16:
			r, g, b = ColourToRGBA(uint32(binary.LittleEndian.Uint16(src)), bpp, pal)
		default:
			r, g, b = src[2], src[1], src[0]
		}
		dst[0], dst[1], dst[2], dst[3] = r, g, b, 0xff
		src, dst = src[step:], dst[4:]
	}
}
