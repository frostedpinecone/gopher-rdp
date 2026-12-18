package rfx

import (
	"encoding/binary"
	"log/slog"
	"slices"
	"testing"
)

// FuzzProgressive checks that a message with an incomplete final block
// leaves the decoder unchanged. The size cap bounds decoded tile storage.
func FuzzProgressive(f *testing.F) {
	f.Add(testRegion(testTile(blockTileSimple, 0, 0, 0x88)))
	f.Add(testRegion(testTile(blockTileFirst, 1, 1, 0xa0)))
	f.Add(testRegion())
	f.Add(testBlock(blockSync, []byte{0xca, 0xac, 0xcc, 0xca, 0, 1}))
	f.Add([]byte{0xc4, 0xcc, 0xff, 0xff, 0xff, 0xff})
	d := NewDecoder(slog.New(slog.DiscardHandler))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1024 {
			return
		}
		d.ClearContext(1)
		regions, err := d.Decode(data, 1)
		if err != nil {
			if len(regions) != 0 || len(d.contexts) != 0 {
				t.Fatal("invalid packet changed tile history")
			}
			return
		}
		for _, r := range regions {
			for _, tile := range r.Tiles {
				if len(tile.Data) != tileSize*tileSize*4 {
					t.Fatalf("unexpected tile size %d", len(tile.Data))
				}
				ReleaseTileBuffer(tile.Data)
			}
		}
		d.ClearContext(1)
		broken := binary.LittleEndian.AppendUint16(slices.Clone(data), blockRegion)
		_, err = d.Decode(broken, 1)
		if err == nil || len(d.contexts) != 0 {
			t.Fatal("accepted a partial trailing block or retained its preceding tiles")
		}
	})
}

// FuzzRLGR checks that a shorter output is the matching prefix of a
// full decode. Neither mode may touch samples outside the output slice.
func FuzzRLGR(f *testing.F) {
	f.Add([]byte{0x86, 0x40}, uint8(2))
	f.Add([]byte{0xa0}, uint8(1))
	f.Add([]byte{0xff, 0xff}, uint8(0))
	f.Add([]byte{0x00, 0x00, 0x01, 0x80}, uint8(126))
	f.Fuzz(func(t *testing.T, data []byte, size uint8) {
		if len(data) > 4096 {
			return
		}
		for _, mode := range []rlgrMode{rlgr1, rlgr3} {
			var full, short [257]int16
			for i := range short {
				short[i] = 1234
			}
			rlgrDecode(full[:], data, mode)
			n := int(size)
			rlgrDecode(short[:n], data, mode)
			if short[n] != 1234 || !slices.Equal(full[:n], short[:n]) {
				t.Fatalf("RLGR%d output changed at length %d", mode, n)
			}
		}
	})
}
