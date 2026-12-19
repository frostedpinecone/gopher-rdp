package rdp

import (
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"testing"
	"time"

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
// clamped position.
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

// TestResizeStoresRequestedSize keeps the desktop size the display
// channel requests, so the framebuffer after reactivation matches the
// server's desktop. Widths are even and both sides lie in [200, 8192].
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
		if int(c.opts.Width) != tc.wantW || int(c.opts.Height) != tc.wantH || len(*sent) != 1 {
			t.Fatalf("Resize(%d, %d) stored %dx%d after %d layouts", tc.w, tc.h, c.opts.Width, c.opts.Height, len(*sent))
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
		if w, h := c.takePendingResize(); int(w) != tc.wantW || int(h) != tc.wantH {
			t.Fatalf("queued %dx%d for Resize(%d, %d)", w, h, tc.w, tc.h)
		}

		// So is the size queued while the channel awaits its capabilities.
		c, _ = connectedClient(t)
		c.dispHandler = disp.NewHandler(func([]byte) error { return nil }, discardLogger)
		if err := c.Resize(tc.w, tc.h); err != nil {
			t.Fatal(err)
		}
		if w, h := c.takePendingResize(); int(w) != tc.wantW || int(h) != tc.wantH {
			t.Fatalf("queued %dx%d before capabilities for Resize(%d, %d)", w, h, tc.w, tc.h)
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
	if c.opts.Width != 1280+1920+1280 || c.opts.Height != 1180 {
		t.Fatalf("desktop %dx%d, want 4480x1180", c.opts.Width, c.opts.Height)
	}
	if monitors[0].DesktopScaleFactor != 0 {
		t.Fatal("ResizeMulti changed the caller's monitors")
	}
	monitors[1].Left = 5000
	queued := c.pendingMonitors[0]
	if c.pendingMonitors[1].Left != -1280 || queued.DesktopScaleFactor != 150 || queued.DeviceScaleFactor != 140 {
		t.Fatalf("queued layout %+v", c.pendingMonitors)
	}

	wide := make([]disp.MonitorLayout, 9)
	for i := range wide {
		wide[i] = disp.MonitorLayout{Left: int32(i * 8192), Width: 8192, Height: 600}
	}
	wide[0].Flags = disp.MonitorLayoutPrimary
	if err := c.ResizeMulti(wide); err == nil || c.opts.Width != 4480 {
		t.Fatalf("desktop wider than 65535 pixels: err %v, width %d", err, c.opts.Width)
	}
	if err := c.ResizeMulti(nil); err == nil || c.opts.Width != 4480 || c.opts.Height != 1180 {
		t.Fatalf("empty layout: err %v, desktop %dx%d", err, c.opts.Width, c.opts.Height)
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
