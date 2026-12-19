//go:build gui && linux && !android && (amd64 || arm64)

package gui

import (
	"strconv"
	"testing"
	"time"

	"github.com/ebitengine/purego"
	rdp "github.com/frostedpinecone/gopher-rdp"
)

// xAlreadyGrabbed is the status of a grab another client holds.
const xAlreadyGrabbed = 1

// testDisplay is the test's own X connection. It checks whether the
// viewer holds the keyboard and owns a window to move the focus to.
type testDisplay struct {
	t       *testing.T
	x       *xlib
	display uintptr
	root    uint
	create  func(display uintptr, parent uint, x, y int32, width, height, border uint32, borderPixel, background uint) uint
	mapWin  func(display uintptr, w uint) int32
	sync    func(display uintptr, discard bool) int32
}

// openTestDisplay connects to the X display named by DISPLAY and closes
// the connection when the test ends.
func openTestDisplay(t *testing.T) *testDisplay {
	t.Helper()
	x, err := loadXlib()
	if err != nil {
		t.Fatal(err)
	}
	lib, err := purego.Dlopen("libX11.so.6", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		t.Fatal(err)
	}
	d := &testDisplay{t: t, x: x}
	var rootWindow func(display uintptr) uint
	var closeDisplay func(display uintptr) int32
	purego.RegisterLibFunc(&d.create, lib, "XCreateSimpleWindow")
	purego.RegisterLibFunc(&d.mapWin, lib, "XMapWindow")
	purego.RegisterLibFunc(&d.sync, lib, "XSync")
	purego.RegisterLibFunc(&rootWindow, lib, "XDefaultRootWindow")
	purego.RegisterLibFunc(&closeDisplay, lib, "XCloseDisplay")
	if d.display = x.openDisplay(0); d.display == 0 {
		t.Fatal("cannot open the X display")
	}
	t.Cleanup(func() { closeDisplay(d.display) })
	d.root = rootWindow(d.display)
	return d
}

// otherWindow maps a window of the test's own and returns its ID as
// xdotool prints it.
func (d *testDisplay) otherWindow() string {
	w := d.create(d.display, d.root, 0, 0, 64, 64, 0, 0, 0)
	d.mapWin(d.display, w)
	d.sync(d.display, false)
	return strconv.FormatUint(uint64(w), 10)
}

// grabHeld reports whether another client holds the keyboard: the X
// server refuses this connection's grab of the root window with
// AlreadyGrabbed. A grab that takes effect is given back at once.
func (d *testDisplay) grabHeld() bool {
	d.t.Helper()
	switch status := d.x.grabKeyboard(d.display, d.root, false, xGrabModeAsync, xGrabModeAsync, xCurrentTime); status {
	case xGrabSuccess:
		d.x.ungrabKeyboard(d.display, xCurrentTime)
		d.sync(d.display, false)
		return false
	case xAlreadyGrabbed:
		return true
	default:
		d.t.Fatalf("XGrabKeyboard returned status %d", status)
		return false
	}
}

// waitGrab waits until the viewer holds the keyboard, or has given it
// back, as held says. when describes the situation for the failure.
func (d *testDisplay) waitGrab(held bool, when string) {
	d.t.Helper()
	deadline := time.Now().Add(msgTimeout)
	for d.grabHeld() != held {
		if time.Now().After(deadline) {
			d.t.Fatalf("%s: keyboard grab held is not %v after %v", when, held, msgTimeout)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestKeyboardGrabWindow runs a single-window session viewer with
// [rdp.Options.GrabKeyboard] and checks that it holds the keyboard
// while focused and connected, that keys still reach the session while
// it does, and that it gives the keyboard back when another window
// takes the focus or the session disconnects. It runs only through
// scripts/gui-window-test.sh, which provides a private Xvfb display.
func TestKeyboardGrabWindow(t *testing.T) {
	requireWindowTest(t)
	c := startTestProcess(t, windowSessionEnv+"=grab")
	c.window = c.findWindow(`^gopher-rdp$`)
	if _, err := c.poll(msgSessionReady); err != nil {
		c.t.Fatal(err)
	}
	d := openTestDisplay(t)
	other := d.otherWindow()
	c.focus()
	d.waitGrab(true, "viewer focused")
	for _, k := range []struct {
		key      string
		scancode uint16
		flags    uint16
	}{
		{"Super_L", 0x5B, 0x0100},
		{"F12", 0x58, 0},
		{"a", 0x1E, 0},
	} {
		c.tapKey(k.key)
		c.expect(msgSessionKey, le16(k.scancode, k.flags))
		c.expect(msgSessionKey, le16(k.scancode, k.flags|0x8000))
	}
	c.run("windowfocus", "--sync", other)
	d.waitGrab(false, "another window focused")
	c.focus()
	d.waitGrab(true, "viewer focused again")
	if err := c.stdin.Close(); err != nil {
		c.t.Fatal(err)
	}
	d.waitGrab(false, "session disconnected")
	c.checkDisconnectedWindow()
}

// TestChildKeyboardGrabWindow starts a child viewer window whose init
// message turns the keyboard grab on, and checks that keys reach the
// broker while it holds the keyboard, and that it gives the keyboard
// back when another window takes the focus or the broker's pipe closes.
// It runs only through scripts/gui-window-test.sh.
func TestChildKeyboardGrabWindow(t *testing.T) {
	requireWindowTest(t)
	c := startWindowChild(t, true, rdp.KeyboardScancode)
	d := openTestDisplay(t)
	c.focus()
	d.waitGrab(true, "child focused")
	press := le16(0x1E, 0)
	c.run("keydown", "a")
	c.expect(MsgKeyboard, press)
	c.run("keyup", "a")
	c.expectRelease(MsgKeyboard, "a", press, le16(0x1E, 0x8000))
	c.tapKey("F12")
	c.expect(MsgKeyboard, le16(0x58, 0))
	c.expect(MsgKeyboard, le16(0x58, 0x8000))
	c.run("windowfocus", "--sync", d.otherWindow())
	d.waitGrab(false, "another window focused")
	c.focus()
	d.waitGrab(true, "child focused again")
	if err := c.stdin.Close(); err != nil {
		c.t.Fatal(err)
	}
	d.waitGrab(false, "broker's pipe closed")
	c.checkDisconnectedWindow()
}

// checkDisconnectedWindow verifies a plain F12 leaves the overlay open.
func (c *windowChild) checkDisconnectedWindow() {
	c.t.Helper()
	title := c.run("getwindowname", c.window)
	c.tapKey("F12")
	if got, err := c.xdotool("getwindowname", c.window); err != nil || got != title {
		c.t.Fatalf("F12 closed the disconnected window %q: %v", title, err)
	}
	c.disconnect(false)
}

// TestNoKeyboardGrabWindow checks that neither viewer grabs the keyboard
// with the grab off. In Unicode mode F12 still sends a scancode when the
// desktop leaves the key to the viewer. Run via scripts/gui-window-test.sh.
func TestNoKeyboardGrabWindow(t *testing.T) {
	requireWindowTest(t)
	s := startTestProcess(t, windowSessionEnv+"=unicode")
	s.window = s.findWindow(`^gopher-rdp$`)
	if _, err := s.poll(msgSessionReady); err != nil {
		s.t.Fatal(err)
	}
	d := openTestDisplay(t)
	s.focus()
	s.tapKey("Super_L")
	s.expect(msgSessionKey, le16(0x5B, 0x0100))
	s.expect(msgSessionKey, le16(0x5B, 0x8100))
	if d.grabHeld() {
		t.Fatal("the session viewer grabbed the keyboard with the grab off")
	}
	s.tapKey("F12")
	s.expect(msgSessionKey, le16(0x58, 0))
	s.expect(msgSessionKey, le16(0x58, 0x8000))
	s.disconnect(false)

	c := startWindowChild(t, false, rdp.KeyboardUnicode)
	c.focus()
	c.tapKey("Super_L")
	c.expect(MsgKeyboard, le16(0x5B, 0x0100))
	c.expect(MsgKeyboard, le16(0x5B, 0x8100))
	if d.grabHeld() {
		t.Fatal("the child window grabbed the keyboard with the grab off")
	}
	c.tapKey("F12")
	c.expect(MsgKeyboard, le16(0x58, 0))
	c.expect(MsgKeyboard, le16(0x58, 0x8000))
	c.disconnect(true)
}
