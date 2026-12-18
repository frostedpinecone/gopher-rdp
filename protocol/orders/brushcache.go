package orders

// HatchPatterns contains the 6 built-in hatch patterns (MS-RDPEGDI).
// Each pattern is 8 rows of 8 bits, MSB-first.
var HatchPatterns = [6][8]byte{
	{0x00, 0x00, 0x00, 0xFF, 0x00, 0x00, 0x00, 0x00}, // HS_HORIZONTAL
	{0x08, 0x08, 0x08, 0x08, 0x08, 0x08, 0x08, 0x08}, // HS_VERTICAL
	{0x80, 0x40, 0x20, 0x10, 0x08, 0x04, 0x02, 0x01}, // HS_FDIAGONAL
	{0x01, 0x02, 0x04, 0x08, 0x10, 0x20, 0x40, 0x80}, // HS_BDIAGONAL
	{0x08, 0x08, 0x08, 0xFF, 0x08, 0x08, 0x08, 0x08}, // HS_CROSS
	{0x81, 0x42, 0x24, 0x18, 0x18, 0x24, 0x42, 0x81}, // HS_DIAGCROSS
}

// CachedBrush stores a single cached brush entry.
type CachedBrush struct {
	Mono     bool      // true = 1bpp monochrome
	MonoData [8]byte   // 8 rows, top-down, MSB-first (only if Mono)
	Data     [256]byte // 8x8 RGBA pixels (only if !Mono)
}

// BrushCache holds up to 64 cached brush entries.
type BrushCache struct {
	entries [64]CachedBrush
	valid   [64]bool
}

// Set stores a brush in the cache.
func (bc *BrushCache) Set(index uint8, brush *CachedBrush) {
	if index >= 64 {
		return
	}
	bc.entries[index] = *brush
	bc.valid[index] = true
}

// Get returns a pointer to a cached brush, or nil if not valid.
func (bc *BrushCache) Get(index uint8) *CachedBrush {
	if index >= 64 {
		return nil
	}
	if !bc.valid[index] {
		return nil
	}
	return &bc.entries[index]
}

// Reset clears all entries.
func (bc *BrushCache) Reset() {
	bc.valid = [64]bool{}
}

// DecodeCacheBrush decodes a brush without a session palette.
// Indexed colors default to grayscale.
func DecodeCacheBrush(cache *BrushCache, data []byte) {
	cache.Decode(data, nil)
}

// Decode caches an 8x8 brush. Indexed pixels and the four colors of a
// compressed brush both use the current session palette.
func (bc *BrushCache) Decode(data []byte, pal *[256][3]byte) {
	if len(data) < 6 || data[2] != 8 || data[3] != 8 {
		return
	}
	index, format := data[0], data[1]
	size := int(data[5])
	data = data[6:]
	if size != len(data) {
		return
	}
	var brush CachedBrush
	if format == 1 {
		if size != 8 {
			return
		}
		brush.Mono = true
		for i, bits := range data {
			brush.MonoData[7-i] = bits
		}
	} else if !brush.decodeColor(data, bppFromID(format), pal) {
		return
	}
	bc.Set(index, &brush)
}

// decodeColor distinguishes raw pixels from a packed four-color brush
// by the exact size for the selected format.
func (b *CachedBrush) decodeColor(data []byte, bpp int, pal *[256][3]byte) bool {
	if bpp == 0 {
		return false
	}
	step := bpp / 8
	switch len(data) {
	case 64 * step:
		convertRow(b.Data[:], data, bpp, pal)
	case 16 + 4*step:
		var colors [16]byte
		convertRow(colors[:], data[16:], bpp, pal)
		for i := range 64 {
			// Each byte holds four indices, most significant first.
			index := (data[i/4] >> (6 - 2*(i%4))) & 3
			copy(b.Data[i*4:i*4+4], colors[index*4:index*4+4])
		}
	default:
		return false
	}
	return true
}
