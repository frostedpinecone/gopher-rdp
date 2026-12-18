package orders

import (
	"bytes"
	"testing"
)

// FuzzCacheOrders checks isolation of incomplete drawing orders. A
// bitmap or brush with one extra undeclared byte must leave no entry.
// Removing a complete glyph's final padding must also leave no entry.
func FuzzCacheOrders(f *testing.F) {
	// Appending one byte makes this packed row look padded. Its
	// declared length still must prevent publication.
	f.Add(byte(0), uint16(0), []byte{0, 0, 1, 1, 24, 3, 0, 0, 0, 3, 2, 1})
	f.Add(byte(2), uint16(0x400), []byte{0, 0, 1, 1, 16, 3, 0, 0, 0, 0x61, 0, 0xf8})
	f.Add(byte(4), uint16(0x30), []byte{1, 1, 4, 0, 5, 6, 7, 0})
	f.Add(byte(5), uint16(0x430), []byte{1, 1, 4, 0, 0x20, 1, 2, 3})
	f.Add(byte(7), uint16(0), []byte{2, 1, 8, 8, 0, 8, 1, 2, 3, 4, 5, 6, 7, 8})
	f.Add(byte(3), uint16(0), []byte{1, 1, 0, 0, 0, 0, 0, 0, 8, 0, 1, 0, 9, 0, 0, 0})
	f.Fuzz(func(t *testing.T, kind byte, flags uint16, data []byte) {
		if len(data) > 2048 {
			return
		}
		switch kind {
		case 3:
			checkGlyphOrder(t, data)
		case 7:
			var brushes BrushCache
			brushes.Decode(data, nil)
			if len(data) >= 6 && len(data)-6 == int(data[5]) && brushes.Get(data[0]) != nil {
				brushes.Reset()
				brushes.Decode(append(bytes.Clone(data), 0), nil)
				if brushes.Get(data[0]) != nil {
					t.Fatal("accepted extra brush data")
				}
			}
		case 0, 2, 4, 5:
			checkBitmapOrder(t, Order{SecondaryType: kind, ExtraFlags: flags, SecData: data})
		}
	})
}

// checkBitmapOrder bounds compressed dimensions during fuzzing. Raw
// orders are already bounded by their supplied pixels.
func checkBitmapOrder(t *testing.T, o Order) {
	t.Helper()
	if o.SecondaryType == 5 {
		off := 0
		if o.ExtraFlags&0x100 != 0 {
			off = 8
		}
		w, off := readVar2(o.SecData, off)
		h, _ := readVar2(o.SecData, off)
		if w > 256 || h > 256 {
			return
		}
	}
	var bc BitmapCache
	bc.Init([NumBitmapCaches]int{2, 2, 2, 2, 2})
	bc.Decode(&o, nil, nil)
	for id, cell := range bc.valid {
		for slot, valid := range cell {
			if !valid {
				continue
			}
			entry := bc.entries[id][slot]
			if entry.Width < 1 || entry.Height < 1 || len(entry.Data) != entry.Width*entry.Height*4 {
				t.Fatal("incomplete bitmap in cache")
			}
			bc.Reset()
			o.SecData = append(bytes.Clone(o.SecData), 0)
			bc.Decode(&o, nil, nil)
			if bc.valid[id][slot] {
				t.Fatal("accepted extra bitmap data")
			}
			return
		}
	}
}

// checkGlyphOrder checks all input lengths and removes the last byte
// only for a complete single glyph with no optional Unicode trailer.
func checkGlyphOrder(t *testing.T, data []byte) {
	t.Helper()
	var gc GlyphCache
	DecodeCacheGlyph(&gc, data)
	if len(data) < 12 || data[1] != 1 {
		return
	}
	g := gc.Get(data[0], data[2])
	if g == nil || len(data) != 12+(len(g.Data)+3)&^3 {
		return
	}
	gc = GlyphCache{}
	DecodeCacheGlyph(&gc, data[:len(data)-1])
	if gc.Get(data[0], data[2]) != nil {
		t.Fatal("accepted truncated glyph")
	}
}
