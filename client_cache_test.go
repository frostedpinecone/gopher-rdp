package rdp

import (
	"bytes"
	"slices"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/protocol/orders"
)

// TestCacheOrders checks flag and palette delivery through the client.
func TestCacheOrders(t *testing.T) {
	c := &Client{logPdu: discardLogger, framebuf: NewFramebuffer(4, 1)}
	c.bitmapCache.Init([orders.NumBitmapCaches]int{2})
	c.framebuf.Palette[7] = [3]byte{13, 17, 19}

	// Revision 1, 8 bpp. The eight-byte compression header precedes
	// an interleaved run of four pixels that use palette index 7.
	packet := []byte{
		3, 12, 0, 0, 0, 2,
		0, 0, 4, 1, 8, 10, 0, 1, 0,
		0, 0, 2, 0, 4, 0, 4, 0, 0x64, 7,
	}
	orders.DecodeOrders(&c.orderState, packet, 1, c.executeOrder)
	entry := c.bitmapCache.Get(0, 1)
	if entry == nil || !bytes.Equal(entry.Data, bytes.Repeat([]byte{13, 17, 19, 255}, 4)) {
		t.Fatalf("compressed bitmap = %v", entry)
	}

	// Revision 2, square, one palette index with three padding bytes.
	orders.DecodeOrders(&c.orderState, []byte{3, 0, 0, 0x98, 0, 4, 1, 4, 0, 7, 1, 2, 3}, 1, c.executeOrder)
	if got := c.bitmapCache.Get(0, 0); got == nil || !bytes.Equal(got.Data, []byte{13, 17, 19, 255}) {
		t.Fatalf("indexed bitmap = %v", got)
	}

	// The same palette index must look identical in a cached brush.
	brush := slices.Concat([]byte{3, 63, 0, 0, 0, 7, 5, 3, 8, 8, 0, 64}, bytes.Repeat([]byte{7}, 64))
	orders.DecodeOrders(&c.orderState, brush, 1, c.executeOrder)
	if got := c.brushCache.Get(5); got == nil || !bytes.Equal(got.Data[:], bytes.Repeat([]byte{13, 17, 19, 255}, 64)) {
		t.Fatal("indexed brush lost the session palette")
	}
}
