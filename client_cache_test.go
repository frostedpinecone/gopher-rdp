package rdp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
	"github.com/frostedpinecone/gopher-rdp/protocol/orders"
)

// TestInitialDrawingOrder checks the implicit order on fresh connections.
func TestInitialDrawingOrder(t *testing.T) {
	opts := DefaultOptions()
	opts.Host = "example.invalid"
	c, err := NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	if c.orderState.LastOrderType != 1 {
		t.Fatalf("new client's order type = %d, want PatBlt", c.orderState.LastOrderType)
	}
	c.orderState.LastOrderType = 0x1b
	c.orderState.PatBlt.Left = 23
	c.resetForReconnect()
	if c.orderState.LastOrderType != 1 || c.orderState.PatBlt.Left != 0 {
		t.Fatalf("reconnected with type %d and left %d", c.orderState.LastOrderType, c.orderState.PatBlt.Left)
	}
}

// TestDrawingOrderReactivation checks that a reactivation resets the
// drawing order state before it reads the server's offer, also when the
// exchange then fails: the empty in-memory connection ends it at EOF,
// and a failed exchange reports no resize.
func TestDrawingOrderReactivation(t *testing.T) {
	c, _ := captureClient()
	c.opts.AutoReconnect = false
	c.log, c.logPdu = discardLogger, discardLogger
	c.done = make(chan struct{})
	c.orderState.LastOrderType = 0x1b
	c.orderState.Bounds.Left = 11
	resized := false
	c.OnResize(func(_, _ int) { resized = true })
	if err := c.handleReactivation(); !errors.Is(err, io.EOF) {
		t.Fatalf("reactivation with no server reply: %v", err)
	}
	if c.orderState != (orders.DecoderState{LastOrderType: 1}) {
		t.Fatalf("order type %d and bounds %v after the failed exchange", c.orderState.LastOrderType, c.orderState.Bounds)
	}
	if resized {
		t.Error("a reactivation that ended at EOF reported a resize")
	}
}

// reactivation is a server's reactivation offering a 1024×768 desktop,
// with a pixel at (1000, 700) drawn before the Font Map.
func reactivation() []byte {
	return slices.Concat(rdptest.DesktopDemandActive(1024, 768, 16), rdptest.Synchronize(), rdptest.Cooperate(),
		rdptest.Frame(1000, 700, 0x5a), rdptest.FontMap())
}

// TestReactivationDesktopSize reactivates an 800×600 session with a
// server that offers 1024×768. The framebuffer takes the server's size
// before finalization, so the pixel drawn during it stays. OnResize
// reports the size once, after the reactivation, when a refresh it asks
// for goes on the new share. A second reactivation that ends at EOF
// reports nothing.
func TestReactivationDesktopSize(t *testing.T) {
	c, conn := connectedClient(t)
	c.logFp = discardLogger
	c.opts.Width, c.opts.Height = 800, 600
	c.framebuf = NewFramebuffer(800, 600)
	c.OnBitmap(func(*BitmapUpdate) {})
	conn.input.Reset(reactivation())
	var called [][2]int
	c.OnResize(func(w, h int) {
		called = append(called, [2]int{w, h})
		if conn.input.Len() != 0 || c.shareID.Load() != 0x04030201 {
			t.Errorf("resize reported on share %#x with %d bytes unread", c.shareID.Load(), conn.input.Len())
		}
	})
	if err := c.handleReactivation(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(called, [][2]int{{1024, 768}}) || c.opts.Width != 1024 || c.opts.Height != 768 {
		t.Errorf("resize calls %v, session %dx%d, want one 1024x768", called, c.opts.Width, c.opts.Height)
	}
	pixels, w, h := c.FramebufferTopDown()
	if w != 1024 || h != 768 {
		t.Fatalf("framebuffer %dx%d, want 1024x768", w, h)
	}
	if px := pixels[(700*1024+1000)*4:][:3]; bytes.Equal(px, []byte{0, 0, 0}) {
		t.Error("the pixel drawn during finalization was lost")
	}
	called = nil
	if err := c.handleReactivation(); !errors.Is(err, io.EOF) {
		t.Fatalf("second reactivation ended with %v, want EOF", err)
	}
	if len(called) != 0 {
		t.Errorf("a failed exchange reported resize %v", called)
	}
}

// TestReactivationGraphicsPipelineSize reactivates an 800×600 session
// whose graphics pipeline is open with a server that offers 1024×768.
// The pipeline's ResetGraphics sets the size, so the session keeps
// 800×600.
func TestReactivationGraphicsPipelineSize(t *testing.T) {
	c, conn := connectedClient(t)
	c.logFp = discardLogger
	c.opts.Width, c.opts.Height = 800, 600
	c.framebuf = NewFramebuffer(800, 600)
	c.egfxHandler = egfx.NewHandler(func([]byte) error { return nil }, discardLogger)
	defer c.egfxHandler.Close()
	conn.input.Reset(reactivation())
	var called [][2]int
	c.OnResize(func(w, h int) { called = append(called, [2]int{w, h}) })
	if err := c.handleReactivation(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(called, [][2]int{{800, 600}}) || c.framebuf.Width != 800 || c.opts.Width != 800 {
		t.Errorf("resize calls %v, framebuffer width %d, session width %d, want 800", called, c.framebuf.Width, c.opts.Width)
	}
}

// TestFirstActivationDesktopSize runs a first connection's capabilities
// exchange and finalization with a server that offers 1024×768 when
// 800×600 was asked for: Confirm Active, the framebuffer and one
// OnResize take the server's size. Connecting again, as a reconnect
// does, to a server that keeps 1024×768 reports no resize.
func TestFirstActivationDesktopSize(t *testing.T) {
	c, conn := connectedClient(t)
	c.logFp = discardLogger
	c.opts.Width, c.opts.Height = 800, 600
	var called [][2]int
	c.OnResize(func(w, h int) { called = append(called, [2]int{w, h}) })
	for i, want := range [][][2]int{{{1024, 768}}, nil} {
		conn.input.Reset(slices.Concat(rdptest.DesktopDemandActive(1024, 768, 16), rdptest.Synchronize(),
			rdptest.Cooperate(), rdptest.FontMap()))
		called = nil
		if err := c.handleCapabilitiesExchange(); err != nil {
			t.Fatal(err)
		}
		confirm := conn.packets[len(conn.packets)-1]
		if err := c.finalizeConnection(); err != nil {
			t.Fatal(err)
		}
		if c.framebuf.Width != 1024 || c.framebuf.Height != 768 {
			t.Errorf("connection %d: framebuffer %dx%d, want 1024x768", i, c.framebuf.Width, c.framebuf.Height)
		}
		// receive1BitPerPixel, receive4BitsPerPixel and receive8BitsPerPixel, then the size.
		size := binary.LittleEndian.AppendUint16(binary.LittleEndian.AppendUint16([]byte{1, 0, 1, 0, 1, 0}, 1024), 768)
		if !bytes.Contains(confirm, size) {
			t.Errorf("connection %d: Confirm Active does not echo 1024x768 in its Bitmap capability", i)
		}
		if !slices.Equal(called, want) {
			t.Errorf("connection %d: resize calls %v, want %v", i, called, want)
		}
	}
}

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
