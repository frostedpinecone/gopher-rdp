package rfx

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"math"
	"slices"
	"testing"
)

// testBlock wraps a small fixture in the progressive block header.
func testBlock(kind uint16, body []byte) []byte {
	header := binary.LittleEndian.AppendUint16(nil, kind)
	header = binary.LittleEndian.AppendUint32(header, uint32(len(body)+6))
	return append(header, body...)
}

// testTile encodes a single luma code in a simple or first tile.
func testTile(kind uint16, x, flags, code byte) []byte {
	body := []byte{0, 0, 0, x, 0, 0, 0, flags}
	if kind == blockTileFirst {
		body = append(body, 0xff)
	}
	body = append(body, 1, 0, 0, 0, 0, 0, 0, 0, code)
	return testBlock(kind, body)
}

// testRegion covers four adjacent tiles using a six-bit quantizer.
func testRegion(tiles ...[]byte) []byte {
	payload := bytes.Join(tiles, nil)
	body := []byte{64, 1, 0, 1, 0, 0}
	body = binary.LittleEndian.AppendUint16(body, uint16(len(tiles)))
	body = binary.LittleEndian.AppendUint32(body, uint32(len(payload)))
	body = append(body, 0, 0, 0, 0, 0, 1, 64, 0, 0x66, 0x66, 0x66, 0x66, 0x66)
	return testBlock(blockRegion, append(body, payload...))
}

// decodeTestRegion retains independent display buffers until test cleanup.
func decodeTestRegion(t *testing.T, d *Decoder, data []byte) Region {
	t.Helper()
	regions, err := d.Decode(data, 7)
	if err != nil || len(regions) != 1 {
		t.Fatalf("got %d regions: %v", len(regions), err)
	}
	for _, tile := range regions[0].Tiles {
		t.Cleanup(func() { ReleaseTileBuffer(tile.Data) })
	}
	return regions[0]
}

// TestTileDifferences checks the cache, sign routing and display snapshots.
func TestTileDifferences(t *testing.T) {
	for _, kind := range []uint16{blockTileSimple, blockTileFirst} {
		d := NewDecoder(slog.New(slog.DiscardHandler))
		// In the first run, 0x88 encodes +2 and 0xa0 encodes -1.
		base := decodeTestRegion(t, d, testRegion(testTile(kind, 0, 0, 0x88)))
		if len(base.Tiles) != 1 || d.contexts[7][[2]int{}].components[0].values[0] != 64 {
			t.Fatalf("tile %#x did not establish the +64 base", kind)
		}
		before := bytes.Clone(base.Tiles[0].Data)
		delta := decodeTestRegion(t, d, testRegion(testTile(kind, 0, 1, 0xa0)))
		c := &d.contexts[7][[2]int{}].components[0]
		if len(delta.Tiles) != 1 || c.values[0] != 32 || c.signs[0] != -1 {
			t.Fatalf("tile %#x: accumulated coefficient %d, sign %d, want 32 and -1", kind, c.values[0], c.signs[0])
		}
		if !bytes.Equal(before, base.Tiles[0].Data) || bytes.Equal(before, delta.Tiles[0].Data) {
			t.Fatal("expected separate pixel snapshots before and after the delta")
		}
		// Lower just the HL1 quantizer, then supply one RAW refinement bit.
		upgrade := testBlock(blockTileUpgr, []byte{
			1, 0, 0, 0, 0, 0, 0, 0xff,
			3, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0,
			0, 0, 0, 0x80,
		})
		packet := testRegion(upgrade)
		packet[9] = 2
		packet = slices.Insert(packet, 31, 0x66, 0x66, 0x66, 0x56, 0x66)
		binary.LittleEndian.PutUint32(packet[2:], uint32(len(packet)))
		refined := decodeTestRegion(t, d, packet)
		if len(refined.Tiles) != 1 || c.values[0] != 16 || c.bitPos[7] != 5 {
			t.Fatalf("tile %#x: upgraded coefficient %d, bit position %d, want 16 and 5", kind, c.values[0], c.bitPos[7])
		}
	}
}

// TestTileDependencies checks which updates can safely run in parallel.
func TestTileDependencies(t *testing.T) {
	d := NewDecoder(slog.New(slog.DiscardHandler))
	ctx := make(contextState)
	r := regionData{tiles: []tileJob{
		{kind: blockTileUpgr},
		{kind: blockTileFirst},
		{kind: blockTileSimple, key: [2]int{0, 1}},
	}}
	if d.bindTiles(ctx, &r) || len(r.tiles) != 2 || r.tiles[0].kind != blockTileFirst {
		t.Fatal("orphan upgrade should leave two independent tiles")
	}
	r.tiles = append(r.tiles, tileJob{kind: blockTileUpgr})
	if !d.bindTiles(ctx, &r) || len(r.tiles) != 3 || r.tiles[0].tc != r.tiles[2].tc {
		t.Fatal("upgrade must wait for the base at the same coordinates")
	}
}

// TestTileOrder checks distinct parallel jobs and dependent updates.
func TestTileOrder(t *testing.T) {
	d := NewDecoder(slog.New(slog.DiscardHandler))
	d.pool = make([]tileWorkBuf, 2) // Exercise both workers even with GOMAXPROCS=1.
	tiles := [][]byte{
		testTile(blockTileSimple, 2, 0, 0x88),
		testTile(blockTileSimple, 0, 0, 0xa0),
		testTile(blockTileSimple, 3, 0, 0x80),
		testTile(blockTileSimple, 1, 0, 0xa0),
	}
	distinct := decodeTestRegion(t, d, testRegion(tiles...))
	if len(distinct.Tiles) != 4 {
		t.Fatalf("got %d distinct tiles", len(distinct.Tiles))
	}
	for i, x := range []int{128, 0, 192, 64} {
		if distinct.Tiles[i].X != x {
			t.Fatalf("tile %d at x=%d, want %d", i, distinct.Tiles[i].X, x)
		}
	}
	tiles[1] = testTile(blockTileFirst, 2, 1, 0x80)
	tiles[3] = testTile(blockTileSimple, 2, 1, 0x80)
	repeated := decodeTestRegion(t, d, testRegion(tiles...))
	if len(repeated.Tiles) != 4 {
		t.Fatalf("got %d updates for repeated coordinates", len(repeated.Tiles))
	}
	if got := d.contexts[7][[2]int{2, 0}].components[0].values[0]; got != 128 {
		t.Fatalf("repeated tile coefficient = %d, want 64 + 32 + 32", got)
	}
	cached := d.GetCachedTiles(7, 128, 0, 192, 64)
	last := repeated.Tiles[3].Data
	if len(cached) != 1 || !bytes.Equal(cached[0].Data, last) || &cached[0].Data[0] == &last[0] {
		t.Fatal("cache should own a copy of the final update")
	}
}

// TestRegionLengths checks that malformed arrays cannot change history.
func TestRegionLengths(t *testing.T) {
	tile := testTile(blockTileSimple, 0, 1, 0x80)
	packet := testRegion(tile)
	for _, tc := range []struct {
		name   string
		offset int
		value  uint32
	}{
		{"block", 2, math.MaxUint32},
		{"tile bytes", 14, 24},
		{"tile length", 33, math.MaxUint32},
		{"stream length", 45, 2},
		{"tail length", 51, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewDecoder(slog.New(slog.DiscardHandler))
			decodeTestRegion(t, d, packet)
			c := &d.contexts[7][[2]int{}].components[0]
			if c.values[0] != 32 {
				t.Fatal("missing initial tile")
			}
			bad := bytes.Clone(packet)
			if tc.offset >= 45 {
				binary.LittleEndian.PutUint16(bad[tc.offset:], uint16(tc.value))
			} else {
				binary.LittleEndian.PutUint32(bad[tc.offset:], tc.value)
			}
			_, err := d.Decode(slices.Concat(packet, bad), 7)
			if err == nil || c.values[0] != 32 {
				t.Fatalf("invalid %s: error %v, cached coefficient %d, want unchanged 32", tc.name, err, c.values[0])
			}
		})
	}
}
