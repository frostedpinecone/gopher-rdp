package rdp

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/caps"
	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
)

// connectedClient returns a capture client in the connected state.
func connectedClient(t *testing.T) (*Client, *packetCapture) {
	t.Helper()
	c, conn := captureClient()
	c.log, c.logPdu = discardLogger, discardLogger
	c.setState(StateConnected)
	return c, conn
}

// lastWords returns the final n 16-bit values the client sent.
func lastWords(t *testing.T, conn *packetCapture, n int) []uint16 {
	t.Helper()
	if len(conn.packets) == 0 {
		t.Fatal("nothing sent")
	}
	p := conn.packets[len(conn.packets)-1]
	if len(p) < 2*n {
		t.Fatalf("the last packet has %d bytes, want at least %d", len(p), 2*n)
	}
	words := make([]uint16, n)
	for i := range words {
		words[i] = binary.LittleEndian.Uint16(p[len(p)-2*(n-i):])
	}
	return words
}

// TestSendMouseClamps sends positions outside the 16-bit range. They
// must stop at the nearest edge instead of wrapping to the other side.
func TestSendMouseClamps(t *testing.T) {
	for _, tc := range []struct{ x, y, wantX, wantY int }{
		{100, 200, 100, 200},
		{-5, 10, 0, 10},
		{70000, -1, 0xffff, 0},
	} {
		c, conn := connectedClient(t)
		if err := c.SendMouse(tc.x, tc.y, 0x0800); err != nil {
			t.Fatal(err)
		}
		got := lastWords(t, conn, 3)
		if want := []uint16{0x0800, uint16(tc.wantX), uint16(tc.wantY)}; !slices.Equal(got, want) {
			t.Fatalf("SendMouse(%d, %d) sent %#04x, want %#04x", tc.x, tc.y, got, want)
		}
	}
}

// TestSendMouseWheel checks that each click goes as its own event of
// 120 units, a nine-bit two's complement rotation with PTRFLAGS_WHEEL
// (0x0200) or PTRFLAGS_HWHEEL (0x0400), at most 64 a call, at the
// clamped position, to a server that announces horizontal wheel events
// (TS_INPUT_FLAG_MOUSE_HWHEEL, 0x0100).
func TestSendMouseWheel(t *testing.T) {
	for _, tc := range []struct {
		delta      int
		horizontal bool
		events     int
		flags      uint16
	}{
		{1, false, 1, 0x0200 | 0x78},
		{-1, false, 1, 0x0200 | 0x0100 | 0x88},
		{5, false, 5, 0x0200 | 0x78},
		{-3, false, 3, 0x0200 | 0x0100 | 0x88},
		{2, true, 2, 0x0400 | 0x78},
		{1000, false, 64, 0x0200 | 0x78},
		{math.MinInt, true, 64, 0x0400 | 0x0100 | 0x88},
	} {
		c, conn := connectedClient(t)
		c.serverInputFlags.Store(0x0100)
		if err := c.SendMouseWheel(-1, 70000, tc.delta, tc.horizontal); err != nil {
			t.Fatal(err)
		}
		// The Input PDU's event count and padding, then each event's
		// time (two words), message type 0x8001, flags and position.
		got := lastWords(t, conn, 2+6*tc.events)
		want := []uint16{uint16(tc.events), 0}
		for range tc.events {
			want = append(want, 0, 0, 0x8001, tc.flags, 0, 0xffff)
		}
		if !slices.Equal(got, want) {
			t.Errorf("wheel %d sent %#04x, want %#04x", tc.delta, got, want)
		}
	}
	c, conn := connectedClient(t)
	if err := c.SendMouseWheel(10, 10, 0, false); err != nil || len(conn.packets) != 0 {
		t.Errorf("no wheel clicks sent %d packets, %v, want none", len(conn.packets), err)
	}
}

// TestHorizontalWheelUnsupported turns the wheel sideways on a server
// whose input capabilities leave out TS_INPUT_FLAG_MOUSE_HWHEEL
// (0x0100): the client refuses without sending, and still sends a
// vertical turn.
func TestHorizontalWheelUnsupported(t *testing.T) {
	c, conn := connectedClient(t)
	c.applyServerCapability(caps.CapabilitySet{Type: caps.TypeInput, Payload: []byte{0x3d, 0x00, 0, 0}})
	for _, delta := range []int{1, -1, 0} {
		if err := c.SendMouseWheel(10, 10, delta, true); !errors.Is(err, ErrNotSupported) || len(conn.packets) != 0 {
			t.Fatalf("a horizontal turn of %d returned %v and sent %d packets", delta, err, len(conn.packets))
		}
	}
	if err := c.SendMouseWheel(10, 10, 1, false); err != nil || len(conn.packets) != 1 {
		t.Errorf("a vertical turn returned %v and sent %d packets, want one", err, len(conn.packets))
	}
}

// TestRefreshRectClamps requests areas that extend past the 16-bit
// coordinate range or have no size.
func TestRefreshRectClamps(t *testing.T) {
	for _, tc := range []struct {
		x, y, w, h int
		want       []uint16
	}{
		{10, 20, 30, 40, []uint16{10, 20, 39, 59}},
		{-10, 5, 30, 0, []uint16{0, 5, 19, 5}},
		{65530, 0, 100, 1, []uint16{65530, 0, 0xffff, 0}},
		{4, 6, 0, 2, []uint16{4, 6, 4, 7}},
	} {
		c, conn := connectedClient(t)
		if err := c.RefreshRect(tc.x, tc.y, tc.w, tc.h); err != nil {
			t.Fatal(err)
		}
		if got := lastWords(t, conn, 4); !slices.Equal(got, tc.want) {
			t.Fatalf("RefreshRect(%d, %d, %d, %d) sent %v, want %v", tc.x, tc.y, tc.w, tc.h, got, tc.want)
		}
	}
}

// readyDisp gives c a display channel whose server capabilities have
// arrived, and records each monitor layout it sends.
func readyDisp(c *Client) *[][]byte {
	var sent [][]byte
	c.dispHandler = disp.NewHandler(func(data []byte) error {
		sent = append(sent, slices.Clone(data))
		return nil
	}, discardLogger)
	caps := binary.LittleEndian.AppendUint32(nil, disp.TypeCaps)
	caps = binary.LittleEndian.AppendUint32(caps, 16)
	caps = binary.LittleEndian.AppendUint32(caps, 16)
	caps = binary.LittleEndian.AppendUint32(caps, 25600000)
	c.dispHandler.ProcessPDU(caps)
	return &sent
}

// TestResizeStoresRequestedSize checks that the next connection asks for
// the same size as display control. Widths are even and both sides lie
// in [200, 8192].
func TestResizeStoresRequestedSize(t *testing.T) {
	for _, tc := range []struct{ w, h, wantW, wantH int }{
		{1919, 1080, 1918, 1080},
		{151, 120, 200, 200},
		{-1, 70000, 200, 8192},
	} {
		c, _ := connectedClient(t)
		sent := readyDisp(c)
		if err := c.Resize(tc.w, tc.h); err != nil {
			t.Fatal(err)
		}
		_, w, h, err := c.connectInitial(c.staticChannels())
		if err != nil || int(w) != tc.wantW || int(h) != tc.wantH || len(*sent) != 1 {
			t.Fatalf("Resize(%d, %d) reconnect %dx%d after %d layouts: %v", tc.w, tc.h, w, h, len(*sent), err)
		}
		layout := (*sent)[0][16:]
		if w, h := binary.LittleEndian.Uint32(layout[12:]), binary.LittleEndian.Uint32(layout[16:]); int(w) != tc.wantW || int(h) != tc.wantH {
			t.Fatalf("layout %dx%d, stored %dx%d", w, h, tc.wantW, tc.wantH)
		}

		// Before the channel opens, the queued size is the same.
		c, _ = connectedClient(t)
		c.connectedAt = time.Now()
		c.dispHandler = nil
		if err := c.Resize(tc.w, tc.h); err != nil {
			t.Fatal(err)
		}
		c.closeMu.Lock()
		r := c.takePendingResize()
		c.closeMu.Unlock()
		if int(r.width) != tc.wantW || int(r.height) != tc.wantH {
			t.Fatalf("queued %dx%d for Resize(%d, %d)", r.width, r.height, tc.w, tc.h)
		}

		// So is the size queued while the channel awaits its capabilities.
		c, _ = connectedClient(t)
		c.dispHandler = disp.NewHandler(func([]byte) error { return nil }, discardLogger)
		if err := c.Resize(tc.w, tc.h); err != nil {
			t.Fatal(err)
		}
		c.closeMu.Lock()
		r = c.takePendingResize()
		c.closeMu.Unlock()
		if int(r.width) != tc.wantW || int(r.height) != tc.wantH {
			t.Fatalf("queued %dx%d before capabilities for Resize(%d, %d)", r.width, r.height, tc.w, tc.h)
		}
	}
}

// TestResizeMultiBounds checks the desktop size for a monitor left of
// and above the primary, and that the caller's slice stays its own.
func TestResizeMultiBounds(t *testing.T) {
	c, _ := connectedClient(t)
	c.opts.DesktopScaleFactor, c.opts.DeviceScaleFactor = 150, 140
	c.dispHandler = disp.NewHandler(func([]byte) error { return nil }, discardLogger)
	monitors := []disp.MonitorLayout{
		{Flags: disp.MonitorLayoutPrimary, Width: 1920, Height: 1080},
		{Left: -1280, Top: -100, Width: 1280, Height: 1024},
		{Left: 1920, Width: 1281, Height: 768},
	}
	if err := c.ResizeMulti(monitors); err != nil {
		t.Fatal(err)
	}
	// The right monitor's width becomes 1280, an even number.
	if c.requestedWidth != 1280+1920+1280 || c.requestedHeight != 1180 {
		t.Fatalf("requested desktop %dx%d, want 4480x1180", c.requestedWidth, c.requestedHeight)
	}
	if monitors[0].DesktopScaleFactor != 0 {
		t.Fatal("ResizeMulti changed the caller's monitors")
	}
	monitors[1].Left = 5000
	queued := c.pendingResize.monitors[0]
	if c.pendingResize.monitors[1].Left != -1280 || queued.DesktopScaleFactor != 150 || queued.DeviceScaleFactor != 140 {
		t.Fatalf("queued layout %+v", c.pendingResize.monitors)
	}

	wide := make([]disp.MonitorLayout, 9)
	for i := range wide {
		wide[i] = disp.MonitorLayout{Left: int32(i * 8192), Width: 8192, Height: 600}
	}
	wide[0].Flags = disp.MonitorLayoutPrimary
	if err := c.ResizeMulti(wide); err == nil || c.requestedWidth != 4480 {
		t.Fatalf("desktop wider than 65535 pixels: err %v, width %d", err, c.requestedWidth)
	}
	if err := c.ResizeMulti(nil); err == nil || c.requestedWidth != 4480 || c.requestedHeight != 1180 {
		t.Fatalf("empty layout: err %v, desktop %dx%d", err, c.requestedWidth, c.requestedHeight)
	}
}

// TestSendPause sends the Pause key as a keyboard does: Ctrl with the
// 0xE1 prefix (KBDFLAGS_EXTENDED1, 0x0200) and Num Lock, pressed and then
// released, in one Input PDU.
func TestSendPause(t *testing.T) {
	c, conn := connectedClient(t)
	if err := c.SendPause(); err != nil {
		t.Fatal(err)
	}
	// Each scancode event is eventTime (two words), messageType 4,
	// keyboardFlags, keyCode and padding.
	want := []uint16{
		0, 0, 4, 0x0200, 0x1D, 0,
		0, 0, 4, 0x0000, 0x45, 0,
		0, 0, 4, 0x8200, 0x1D, 0,
		0, 0, 4, 0x8000, 0x45, 0,
	}
	if got := lastWords(t, conn, len(want)+2); got[0] != 4 || !slices.Equal(got[2:], want) {
		t.Errorf("Pause sent the event count %d and words %x, want 4 events %x", got[0], got[2:], want)
	}
	c.setState(StateDisconnected)
	if err := c.SendPause(); !errors.Is(err, ErrNotConnected) {
		t.Errorf("SendPause while disconnected returned %v", err)
	}
}

// TestSendLockKeys sends the lock keys as a Synchronize event, whose
// toggle flags are 1 for Scroll Lock, 2 Num Lock, 4 Caps Lock and 8
// Kana Lock (MS-RDPBCGR 2.2.8.1.1.3.1.1.5).
func TestSendLockKeys(t *testing.T) {
	c, conn := connectedClient(t)
	for _, tt := range []struct {
		keys LockKeys
		want uint16
	}{
		{NumLock | CapsLock, 0x06},
		{ScrollLock | KanaLock, 0x09},
		{0, 0},
	} {
		if err := c.SendLockKeys(tt.keys); err != nil {
			t.Fatal(err)
		}
		// One event: eventTime (two words), messageType 0, padding and
		// the flags as two words.
		want := []uint16{1, 0, 0, 0, 0, 0, tt.want, 0}
		if got := lastWords(t, conn, len(want)); !slices.Equal(got, want) {
			t.Errorf("lock keys %#x went out as %x, want %x", tt.keys, got, want)
		}
	}
	c.setState(StateDisconnected)
	if err := c.SendLockKeys(CapsLock); !errors.Is(err, ErrNotConnected) {
		t.Errorf("SendLockKeys while disconnected returned %v", err)
	}
}

// TestSendMouseX sends the back and forward buttons as a TS_POINTERX_EVENT
// (message type 0x8002) when the server's input capabilities announce
// INPUT_FLAG_MOUSEX (0x0004), and refuses without sending otherwise.
func TestSendMouseX(t *testing.T) {
	c, conn := connectedClient(t)
	if err := c.SendMouseX(10, 20, 0x8001); !errors.Is(err, ErrNotSupported) || len(conn.packets) != 0 {
		t.Fatalf("without INPUT_FLAG_MOUSEX, SendMouseX returned %v and sent %d packets", err, len(conn.packets))
	}
	c.applyServerCapability(caps.CapabilitySet{Type: caps.TypeInput, Payload: []byte{0x35, 0x00, 0, 0}})
	if got := c.serverInputFlags.Load(); got != 0x0035 {
		t.Fatalf("the server's input flags read as %#04x, want 0x0035", got)
	}
	for _, flags := range []uint16{0x8001, 0x0001, 0x8002, 0x0002} {
		if err := c.SendMouseX(-5, 70000, flags); err != nil {
			t.Fatal(err)
		}
		// The event count and padding, then the event's time (two
		// words), message type, flags and clamped position.
		want := []uint16{1, 0, 0, 0, 0x8002, flags, 0, 0xffff}
		if got := lastWords(t, conn, len(want)); !slices.Equal(got, want) {
			t.Errorf("flags %#04x went out as %#04x, want %#04x", flags, got, want)
		}
	}
	c.setState(StateDisconnected)
	if err := c.SendMouseX(0, 0, 0x8001); !errors.Is(err, ErrNotConnected) {
		t.Errorf("SendMouseX while disconnected returned %v", err)
	}
}

// TestNewServerWithoutMouseX connects to a server whose Demand Active
// has no Input Capability Set, after one that announced extended mouse
// events, as a reconnect to another server would: the client forgets
// the earlier announcement.
func TestNewServerWithoutMouseX(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer peer.Close()
		opts := DefaultOptions()
		opts.Host, opts.HeartbeatTimeout = "example.invalid", 0
		c, err := NewClient(opts)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.serverInputFlags.Store(uint32(caps.InputFlagMouseX))
		c.dialContext = func(context.Context, string, string) (net.Conn, error) { return conn, nil }
		connected := make(chan error, 1)
		go func() { connected <- c.Connect() }()
		server := rdptest.Handshake(t, peer)
		if _, err := server.Write(rdptest.FontMap()); err != nil {
			t.Fatal(err)
		}
		if err := <-connected; err != nil {
			t.Fatal(err)
		}
		if err := c.SendMouseX(0, 0, 0x8001); !errors.Is(err, ErrNotSupported) {
			t.Errorf("after a server without extended mouse events, SendMouseX returned %v", err)
		}
	})
}
