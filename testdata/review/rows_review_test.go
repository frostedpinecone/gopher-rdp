package rdp

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/protocol/orders"
)

// TestReviewCachedRows compares both primary orders with FreeRDP's
// bitmap decoder and the gdi_BitBlt call its MemBlt and Mem3Blt
// handlers make. Every source interval of a four-row tile is copied
// without bounds and with each inclusive range of bounded rows.
func TestReviewCachedRows(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, key := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, filepath.Join(home, key))
	}
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/dev/null")

	var tile [48]byte
	for y, red := range [...]byte{111, 81, 51, 21} {
		for x := range 4 {
			copy(tile[y*12+x*3:], []byte{6, 12, red})
		}
	}
	ref, err := openRowsReference(tile)
	if err != nil {
		t.Fatal(err)
	}
	defer ref.close()
	cache := reviewSecondary(4, 0x28, append([]byte{4, 4, 48, 0}, tile[:]...))
	for _, kind := range []byte{orders.OrderMemBlt, orders.OrderMem3Blt} {
		count := 0
		for h := 4; h >= 1; h-- {
			for sy := 0; sy+h <= 4; sy++ {
				c := rowCopy{kind: kind, sy: sy, height: h}
				c.check(t, ref, cache, -1, 3)
				count++
				for top := range 4 {
					for bottom := top; bottom < 4; bottom++ {
						c.check(t, ref, cache, top, bottom)
						count++
					}
				}
			}
		}
		t.Logf("order %d matched FreeRDP in %d copies", kind, count)
	}
}

// rowCopy describes a full-width SRCCOPY to the top of the display.
type rowCopy struct {
	kind       byte
	sy, height int
}

// check uses the complete source interval before trimming the output.
// In a bottom-up buffer its first storage row is 4 - height - sy.
func (c rowCopy) check(t *testing.T, ref *rowsReference, cache []byte, top, bottom int) {
	t.Helper()
	red, err := ref.draw(c.sy, c.height, top, bottom)
	if err != nil {
		t.Fatalf("%+v clip %d..%d: %v", c, top, bottom, err)
	}
	order := reviewCopy(c.kind, 0, byte(c.height), byte(c.sy))
	if top >= 0 {
		order[0] |= orders.TSBounds
		order = slices.Insert(order, 4, 15, 0, 0, byte(top), 0, 3, 0, byte(bottom), 0)
	}
	f := newDrawFixture(t, 4, 4)
	reviewDraw(t, f.c, cache, order)
	first, end := max(top, 0), min(bottom+1, c.height)
	var update [4]int
	if end > first {
		update = [4]int{0, first, 4, end - first}
	}
	f.expectUpdate(update)
	for y := range 4 {
		for x := range 4 {
			want := startColor(x, y)
			var marker byte
			if first <= y && y < end {
				marker = [4]byte{21, 51, 81, 111}[c.sy+y]
				want = rgb{marker, 12, 6}
			}
			got := f.pixel(x, y)
			if red[y*4+x] != marker || got != [4]byte{want[0], want[1], want[2], 255} {
				t.Fatalf("%+v clip %d..%d at (%d,%d): FreeRDP red %d want %d, Go %v want %v",
					c, top, bottom, x, y, red[y*4+x], marker, got, want)
			}
		}
	}
}
