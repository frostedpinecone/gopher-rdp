package rdp

import (
	"bytes"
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
	"github.com/frostedpinecone/gopher-rdp/protocol/sec"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
)

// connectedClient returns a capture client in the connected state.
func connectedClient(t *testing.T) (*Client, *packetCapture) {
	t.Helper()
	c, conn := captureClient()
	c.log, c.logPdu = discardLogger, discardLogger
	c.setState(StateConnected)
	return c, conn
}

// sendFastPathInput sends a batch constructed by an input test.
func (c *Client) sendFastPathInput(numEvents int, events []byte) error {
	start, err := c.lockConnected(c.Done())
	if err != nil {
		return err
	}
	defer c.writeMu.Unlock()
	return c.writeFastInputLocked(start, numEvents, events)
}

// lastWords returns the final n 16-bit values the client sent.
func lastWords(t *testing.T, conn *packetCapture, n int) []uint16 {
	t.Helper()
	if len(conn.packets) == 0 {
		t.Fatal("nothing sent")
	}
	return packetWords(t, conn.packets[len(conn.packets)-1], n)
}

// packetWords returns the final n 16-bit values of a packet.
func packetWords(t *testing.T, p []byte, n int) []uint16 {
	t.Helper()
	if len(p) < 2*n {
		t.Fatalf("the packet has %d bytes, want at least %d", len(p), 2*n)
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

// sendWheel reports which delta caused a panic in event count or size
// calculations, including the minimum signed integer.
func sendWheel(t *testing.T, c *Client, delta int, horizontal bool) {
	t.Helper()
	defer func() {
		if v := recover(); v != nil {
			t.Fatalf("SendMouseWheel with delta %d panicked: %v", delta, v)
		}
	}()
	if err := c.SendMouseWheel(-1, 70000, delta, horizontal); err != nil {
		t.Fatal(err)
	}
}

// TestSendMouseWheel checks that a turn goes as events of two clicks and
// a last one of a single click, each a nine-bit two's complement
// rotation with PTRFLAGS_WHEEL (0x0200) or PTRFLAGS_HWHEEL (0x0400), each
// in its own Input PDU 10 ms after the one before, at most 64 clicks a
// call, at the clamped position, to a server that announces horizontal
// wheel events (TS_INPUT_FLAG_MOUSE_HWHEEL, 0x0100).
func TestSendMouseWheel(t *testing.T) {
	for _, tc := range []struct {
		delta      int
		horizontal bool
		flags      []uint16 // of each event
	}{
		{1, false, []uint16{0x0200 | 0x78}},
		{-1, false, []uint16{0x0200 | 0x0100 | 0x88}},
		{2, false, []uint16{0x0200 | 0xf0}},
		{5, false, []uint16{0x0200 | 0xf0, 0x0200 | 0xf0, 0x0200 | 0x78}},
		{-3, false, []uint16{0x0200 | 0x0100 | 0x10, 0x0200 | 0x0100 | 0x88}},
		{2, true, []uint16{0x0400 | 0xf0}},
		{1000, false, slices.Repeat([]uint16{0x0200 | 0xf0}, 32)},
		{math.MinInt, true, slices.Repeat([]uint16{0x0400 | 0x0100 | 0x10}, 32)},
	} {
		synctest.Test(t, func(t *testing.T) {
			c, conn := connectedClient(t)
			c.serverInputFlags.Store(0x0100)
			start := time.Now()
			sendWheel(t, c, tc.delta, tc.horizontal)
			if got, want := time.Since(start), time.Duration(len(tc.flags)-1)*10*time.Millisecond; got != want {
				t.Errorf("wheel %d took %v, want %v for %d events", tc.delta, got, want, len(tc.flags))
			}
			if len(conn.packets) != len(tc.flags) {
				t.Fatalf("wheel %d sent %d PDUs, want %d", tc.delta, len(conn.packets), len(tc.flags))
			}
			for i, packet := range conn.packets {
				// The Input PDU's event count and padding, then the event's
				// time (two words), message type 0x8001, flags and position.
				got := packetWords(t, packet, 8)
				if want := []uint16{1, 0, 0, 0, 0x8001, tc.flags[i], 0, 0xffff}; !slices.Equal(got, want) {
					t.Errorf("wheel %d sent %#04x as PDU %d, want %#04x", tc.delta, got, i, want)
				}
			}
		})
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
	c.dispHandler.ProcessPDU(displayCaps())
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
	if r := c.pendingResize; r.width != 1280+1920+1280 || r.height != 1180 {
		t.Fatalf("queued desktop %dx%d, want 4480x1180", r.width, r.height)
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
	if err := c.ResizeMulti(wide); err == nil || c.pendingResize.width != 4480 {
		t.Fatalf("desktop wider than 32766 pixels: err %v, width %d", err, c.pendingResize.width)
	}
	if err := c.ResizeMulti(nil); !errors.Is(err, disp.ErrPrimaryCount) || c.pendingResize.width != 4480 || c.pendingResize.height != 1180 {
		t.Fatalf("empty layout: err %v, desktop %dx%d", err, c.pendingResize.width, c.pendingResize.height)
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
// (message type 0x8002) over slow-path or TS_FP_POINTERX_EVENT over
// fast-path when the server's input capabilities announce
// INPUT_FLAG_MOUSEX (0x0004), and refuses without sending otherwise.
func TestSendMouseX(t *testing.T) {
	c, conn := connectedClient(t)
	if err := c.SendMouseX(10, 20, 0x8001); !errors.Is(err, ErrNotSupported) || len(conn.packets) != 0 {
		t.Fatalf("without INPUT_FLAG_MOUSEX, SendMouseX returned %v and sent %d packets", err, len(conn.packets))
	}
	// Slow-path server (scancodes + mousex, no fast-path input).
	c.applyServerCapability(caps.CapabilitySet{Type: caps.TypeInput, Payload: []byte{0x05, 0x00, 0, 0}})
	if got := c.serverInputFlags.Load(); got != 0x0005 {
		t.Fatalf("the server's input flags read as %#04x, want 0x0005", got)
	}
	for _, flags := range []uint16{0x8001, 0x0001, 0x8002, 0x0002} {
		if err := c.SendMouseX(-5, 70000, flags); err != nil {
			t.Fatal(err)
		}
		// The event count and padding, then the event's time (two
		// words), message type, flags and clamped position.
		want := []uint16{1, 0, 0, 0, 0x8002, flags, 0, 0xffff}
		if got := lastWords(t, conn, len(want)); !slices.Equal(got, want) {
			t.Errorf("slow-path flags %#04x went out as %#04x, want %#04x", flags, got, want)
		}
	}
	// Fast-path server (scancodes + mousex + unicode + fast-path input 2).
	c.applyServerCapability(caps.CapabilitySet{Type: caps.TypeInput, Payload: []byte{0x35, 0x00, 0, 0}})
	if got := c.serverInputFlags.Load(); got != 0x0035 {
		t.Fatalf("the server's input flags read as %#04x, want 0x0035", got)
	}
	for _, flags := range []uint16{0x8001, 0x0001, 0x8002, 0x0002} {
		if err := c.SendMouseX(-5, 70000, flags); err != nil {
			t.Fatal(err)
		}
		want := []byte{0x04, 0x09, 0x40, byte(flags), byte(flags >> 8), 0x00, 0x00, 0xff, 0xff}
		if got := conn.packets[len(conn.packets)-1]; !bytes.Equal(got, want) {
			t.Errorf("fast-path flags %#04x went out as %x, want %x", flags, got, want)
		}
	}
	c.setState(StateDisconnected)
	if err := c.SendMouseX(0, 0, 0x8001); !errors.Is(err, ErrNotConnected) {
		t.Errorf("SendMouseX while disconnected returned %v", err)
	}
}

// TestFastPathInput checks every input method against servers that
// advertise INPUT_FLAG_FASTPATH_INPUT (0x0008) or
// INPUT_FLAG_FASTPATH_INPUT2 (0x0020).
func TestFastPathInput(t *testing.T) {
	for _, fpFlag := range []uint16{caps.InputFlagFastPathInput, caps.InputFlagFastPathInput2} {
		c, conn := connectedClient(t)
		c.serverInputFlags.Store(uint32(fpFlag | caps.InputFlagMouseX | caps.InputFlagMouseHWheel))

		check := func(name string, err error, want []byte) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s (flag %#04x): %v", name, fpFlag, err)
			}
			got := conn.packets[len(conn.packets)-1]
			if !bytes.Equal(got, want) {
				t.Errorf("%s (flag %#04x) = %x, want %x", name, fpFlag, got, want)
			}
		}

		// Keyboard press, release, extended press, extended release.
		check("SendKeyboard down", c.SendKeyboard(0x1e, true), []byte{0x04, 0x04, 0x00, 0x1e})
		check("SendKeyboard up", c.SendKeyboard(0x1e, false), []byte{0x04, 0x04, 0x01, 0x1e})
		check("SendKeyboardExtended down", c.SendKeyboardExtended(0x48, true, true), []byte{0x04, 0x04, 0x02, 0x48})
		check("SendKeyboardExtended up", c.SendKeyboardExtended(0x48, false, true), []byte{0x04, 0x04, 0x03, 0x48})

		// Scancodes above 0xFF fall back to slow-path instead of truncating.
		if err := c.SendKeyboardExtended(0x0100, true, false); err != nil {
			t.Fatalf("wide scancode: %v", err)
		}
		if got := conn.packets[len(conn.packets)-1]; got[0] != tpkt.Version {
			t.Errorf("wide scancode first byte = %#02x, want slow-path TPKT %#02x", got[0], tpkt.Version)
		}

		// Unicode press and release.
		check("SendUnicode down", c.SendUnicode(0x20ac, true), []byte{0x04, 0x05, 0x80, 0xac, 0x20})
		check("SendUnicode up", c.SendUnicode(0x20ac, false), []byte{0x04, 0x05, 0x81, 0xac, 0x20})

		// Pause stays slow-path: xrdp drops the 0xE1 prefix from fast-path input.
		if err := c.SendPause(); err != nil {
			t.Fatalf("SendPause: %v", err)
		}
		if got := conn.packets[len(conn.packets)-1]; got[0] != tpkt.Version {
			t.Errorf("SendPause first byte = %#02x, want slow-path TPKT %#02x", got[0], tpkt.Version)
		}

		// Lock keys: 1-byte TS_FP_SYNC_EVENT.
		check("SendLockKeys", c.SendLockKeys(NumLock|CapsLock), []byte{0x04, 0x03, 0x66})

		// Mouse move matching MS-RDPBCGR 4.7 body, plus coordinate clamping.
		check("SendMouse move", c.SendMouse(683, 367, 0x0800), []byte{0x04, 0x09, 0x20, 0x00, 0x08, 0xab, 0x02, 0x6f, 0x01})
		check("SendMouse clamp", c.SendMouse(-5, 70000, 0x9000), []byte{0x04, 0x09, 0x20, 0x00, 0x90, 0x00, 0x00, 0xff, 0xff})

		// Mouse wheel: 1 click (inline count, 1-byte length), a horizontal
		// click, and 3 clicks as an event of two and one of one.
		check("SendMouseWheel +1", c.SendMouseWheel(10, 20, 1, false), []byte{0x04, 0x09, 0x20, 0x78, 0x02, 0x0a, 0x00, 0x14, 0x00})
		check("SendMouseWheel -1 horiz", c.SendMouseWheel(10, 20, -1, true), []byte{0x04, 0x09, 0x20, 0x88, 0x05, 0x0a, 0x00, 0x14, 0x00})
		before := len(conn.packets)
		if err := c.SendMouseWheel(-1, 70000, 3, false); err != nil {
			t.Fatalf("SendMouseWheel(3): %v", err)
		}
		want3 := [][]byte{
			{0x04, 0x09, 0x20, 0xf0, 0x02, 0x00, 0x00, 0xff, 0xff},
			{0x04, 0x09, 0x20, 0x78, 0x02, 0x00, 0x00, 0xff, 0xff},
		}
		if got3 := conn.packets[before:]; !slices.EqualFunc(got3, want3, bytes.Equal) {
			t.Errorf("SendMouseWheel(3) = %x, want %x", got3, want3)
		}

		// 20 events in one PDU: 3-byte header (hdr=0x00, len=144 -> 0x80
		// 0x90) + numEvents(20) + 20*7 events.
		events := bytes.Repeat([]byte{0x20, 0x78, 0x02, 0x00, 0x00, 0xff, 0xff}, 20)
		if err := c.sendFastPathInput(20, events); err != nil {
			t.Fatalf("20 events: %v", err)
		}
		got20 := conn.packets[len(conn.packets)-1]
		if want20 := append([]byte{0x00, 0x80, 0x90, 20}, events...); !bytes.Equal(got20, want20) {
			t.Errorf("20 events = %x, want %x", got20, want20)
		}

		// Stats.Input counts fast-path input sends.
		stats := c.Stats()
		if got := stats.Input.Count(); got != len(conn.packets) {
			t.Errorf("Stats.Input.Count() = %d, want %d", got, len(conn.packets))
		}
	}
}

// TestFastPathInputEncrypted checks Standard RDP Security encryption on
// fast-path input PDUs, including the explicit numEvents byte after
// dataSignature and keystream continuity with slow-path PDUs.
func TestFastPathInputEncrypted(t *testing.T) {
	newCrypto := func() *sec.RDPCrypto {
		t.Helper()
		state, err := sec.NewRDPCrypto(bytes.Repeat([]byte{3}, 32), bytes.Repeat([]byte{4}, 32), sec.Method128Bit, discardLogger)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	c, conn := connectedClient(t)
	c.serverInputFlags.Store(uint32(caps.InputFlagFastPathInput2))
	c.crypto = newCrypto()
	ref := newCrypto()

	// 1-event encrypted mouse move: header 0x84, length 17 (0x11), MAC(8) + RC4(7).
	if err := c.SendMouse(683, 367, 0x0800); err != nil {
		t.Fatalf("SendMouse: %v", err)
	}
	wantMouse := slices.Concat([]byte{0x84, 0x11}, ref.Encrypt([]byte{0x20, 0x00, 0x08, 0xab, 0x02, 0x6f, 0x01}, sec.Encrypt)[4:])
	if !bytes.Equal(conn.packets[0], wantMouse) {
		t.Fatalf("encrypted fast-path mouse = %x, want %x", conn.packets[0], wantMouse)
	}

	// 20 wheel events: header 0x80, 2-byte length 152 (0x80 0x98), MAC(8) + RC4(numEvents(20) + 140).
	events := bytes.Repeat([]byte{0x20, 0x78, 0x02, 0x0a, 0x00, 0x14, 0x00}, 20)
	if err := c.sendFastPathInput(20, events); err != nil {
		t.Fatalf("20 events: %v", err)
	}
	plainWheel := append([]byte{20}, events...)
	wantWheel := slices.Concat([]byte{0x80, 0x80, 0x98}, ref.Encrypt(plainWheel, sec.Encrypt)[4:])
	if !bytes.Equal(conn.packets[1], wantWheel) {
		t.Fatalf("encrypted fast-path wheel = %x, want %x", conn.packets[1], wantWheel)
	}

	// A slow-path PDU immediately afterwards stays in sync with the same cipher.
	if err := c.sendDataPDU(20, []byte{0xfa}); err != nil {
		t.Fatalf("sendDataPDU: %v", err)
	}
	plainSlow := []byte{19, 0, 0x17, 0, 0xee, 3, 0x78, 0x56, 0x34, 0x12, 0, 1, 1, 0, 20, 0, 0, 0, 0xfa}
	headerSlow := []byte{3, 0, 0, 45, 2, 0xf0, 0x80, 0x64, 0, 5, 3, 0xeb, 0x70, 31}
	wantSlow := slices.Concat(headerSlow, ref.Encrypt(plainSlow, sec.Encrypt))
	if !bytes.Equal(conn.packets[2], wantSlow) {
		t.Fatalf("slow-path after fast-path = %x, want %x", conn.packets[2], wantSlow)
	}
}

// TestFastPathInputFallback checks that servers without fast-path input
// capabilities still receive slow-path TPKT input PDUs, and that
// finalization's sendSync always stays slow-path.
func TestFastPathInputFallback(t *testing.T) {
	c, conn := connectedClient(t)
	c.serverInputFlags.Store(uint32(caps.InputFlagScancodes | caps.InputFlagMouseX | caps.InputFlagUnicode | caps.InputFlagMouseHWheel))

	calls := []struct {
		name string
		fn   func() error
	}{
		{"SendKeyboard", func() error { return c.SendKeyboard(0x1e, true) }},
		{"SendUnicode", func() error { return c.SendUnicode('A', true) }},
		{"SendPause", func() error { return c.SendPause() }},
		{"SendLockKeys", func() error { return c.SendLockKeys(CapsLock) }},
		{"SendMouse", func() error { return c.SendMouse(10, 20, 0x0800) }},
		{"SendMouseX", func() error { return c.SendMouseX(10, 20, 0x8001) }},
		{"SendMouseWheel", func() error { return c.SendMouseWheel(10, 20, 1, true) }},
	}
	for _, call := range calls {
		if err := call.fn(); err != nil {
			t.Fatalf("%s: %v", call.name, err)
		}
		got := conn.packets[len(conn.packets)-1]
		if got[0] != tpkt.Version {
			t.Errorf("%s first byte = %#02x, want TPKT %#02x", call.name, got[0], tpkt.Version)
		}
	}

	// Even when fast-path is negotiated, sendSync (used by finalization)
	// stays slow-path.
	c.serverInputFlags.Store(uint32(caps.InputFlagFastPathInput2))
	if err := c.sendSync(0); err != nil {
		t.Fatalf("sendSync: %v", err)
	}
	if got := conn.packets[len(conn.packets)-1]; got[0] != tpkt.Version {
		t.Errorf("sendSync first byte = %#02x, want TPKT %#02x", got[0], tpkt.Version)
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
		// The peer has finished reading. An unexpected write must
		// reach the assertion below even if it would block forever.
		if err := conn.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := c.SendMouseX(0, 0, 0x8001); !errors.Is(err, ErrNotSupported) {
			t.Errorf("after a server without extended mouse events, SendMouseX returned %v", err)
		}
	})
}
