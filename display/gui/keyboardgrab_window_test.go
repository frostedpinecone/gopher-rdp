//go:build gui && linux && !android && (amd64 || arm64)

package gui

import (
	"strconv"
	"testing"
	"time"

	"github.com/ebitengine/purego"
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
	c.tapKey("F12")
	if err := c.wait(); err != nil {
		c.t.Fatalf("after F12: %v", err)
	}
}

// TestChildKeyboardGrabWindow starts a child viewer window whose init
// message turns the keyboard grab on, and checks that keys reach the
// broker while it holds the keyboard, and that it gives the keyboard
// back when another window takes the focus or the broker's pipe closes.
// It runs only through scripts/gui-window-test.sh.
func TestChildKeyboardGrabWindow(t *testing.T) {
	requireWindowTest(t)
	c := startWindowChild(t, true)
	d := openTestDisplay(t)
	c.focus()
	d.waitGrab(true, "child focused")
	press := le16(0x1E, 0)
	c.run("keydown", "a")
	c.expect(MsgKeyboard, press)
	c.run("keyup", "a")
	c.expectRelease("a", press, le16(0x1E, 0x8000))
	c.run("windowfocus", "--sync", d.otherWindow())
	d.waitGrab(false, "another window focused")
	c.focus()
	d.waitGrab(true, "child focused again")
	if err := c.stdin.Close(); err != nil {
		c.t.Fatal(err)
	}
	d.waitGrab(false, "broker's pipe closed")
	c.tapKey("F12")
	if err := c.wait(); err != nil {
		c.t.Fatalf("after F12: %v", err)
	}
}

// TestNoKeyboardGrabWindow runs a session viewer and a child viewer
// window with the keyboard grab off, and checks that neither holds the
// keyboard while focused once a key has reached it. The key is the
// Windows key because a fresh viewer loses the press of a letter typed
// first. It runs only through scripts/gui-window-test.sh.
func TestNoKeyboardGrabWindow(t *testing.T) {
	requireWindowTest(t)
	s := startTestProcess(t, windowSessionEnv+"=1")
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
	if err := s.wait(); err != nil {
		s.t.Fatalf("after F12: %v", err)
	}

	c := startWindowChild(t, false)
	c.focus()
	c.tapKey("Super_L")
	c.expect(MsgKeyboard, le16(0x5B, 0x0100))
	c.expect(MsgKeyboard, le16(0x5B, 0x8100))
	if d.grabHeld() {
		t.Fatal("the child window grabbed the keyboard with the grab off")
	}
}
