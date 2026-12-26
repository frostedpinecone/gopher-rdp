//go:build gui

package gui

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// Window test settings.
const (
	// windowTestEnv opts in to the window test, which opens a window and
	// sends input to the X display named by DISPLAY.
	windowTestEnv = "GOPHER_RDP_WINDOW_TEST"
	// windowChildEnv makes the test binary run as a child viewer.
	windowChildEnv = "GOPHER_RDP_WINDOW_TEST_CHILD"
	// windowFormEnv makes the test binary run the connection form.
	windowFormEnv = "GOPHER_RDP_WINDOW_TEST_FORM"
	// windowTitle matches the title of the primary child window.
	windowTitle = `^gopher-rdp \[display 0\] \(primary\)$`
	// windowW is the child viewer's initial width in pixels.
	windowW = 320
	// windowH is the child viewer's initial height in pixels.
	windowH = 240
	// msgTimeout bounds each wait for a message from the child.
	msgTimeout = 5 * time.Second
)

// Colours drawn into the child window.
var (
	// black is the colour of an empty child screen.
	black = color.NRGBA{0, 0, 0, 0xFF}
	// green fills the first test rectangle.
	green = color.NRGBA{0, 0xFF, 0, 0xFF}
	// blue fills the second test rectangle.
	blue = color.NRGBA{0, 0, 0xFF, 0xFF}
	// white fills the rectangle drawn after a resize.
	white = color.NRGBA{0xFF, 0xFF, 0xFF, 0xFF}
)

// TestMain runs the package tests, or a child viewer when the window
// test starts this binary as one.
func TestMain(m *testing.M) {
	if os.Getenv(windowChildEnv) == "1" || os.Getenv("GOPHER_RDP_CHILD") == "1" {
		if err := RunChild(); err != nil {
			fmt.Fprintln(os.Stderr, "child viewer:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	switch os.Getenv(windowFormEnv) {
	case "1":
		os.Exit(runFormChild(false))
	case "succeed":
		os.Exit(runFormChild(true))
	}
	switch os.Getenv(windowLiveEnv) {
	case "scancode":
		os.Exit(runLiveChild(rdp.KeyboardScancode))
	case "unicode":
		os.Exit(runLiveChild(rdp.KeyboardUnicode))
	}
	if port := os.Getenv(windowMultiEnv); port != "" {
		os.Exit(runMultiChild(port))
	}
	if port := os.Getenv(windowRetryEnv); port != "" {
		os.Exit(runRetryChild(port))
	}
	switch os.Getenv(windowSessionEnv) {
	case "1":
		os.Exit(runSessionChild(false, rdp.KeyboardScancode))
	case "grab":
		os.Exit(runSessionChild(true, rdp.KeyboardScancode))
	case "unicode":
		os.Exit(runSessionChild(false, rdp.KeyboardUnicode))
	}
	m.Run()
}

// TestChildWindow opens a child viewer window on the X display and
// checks drawing, keyboard and mouse input, resizing and disconnect.
// It runs only through scripts/gui-window-test.sh, which provides a
// private Xvfb display.
func TestChildWindow(t *testing.T) {
	requireWindowTest(t)
	c := startWindowChild(t, false, rdp.KeyboardScancode)
	checkBitmaps(c)
	checkLockKeys(c)
	checkResendLocks(c)
	checkKeyboard(c)
	c.checkChords(MsgKeyboard, MsgLockKeys, MsgResendLocks)
	c.checkTaps(MsgKeyboard)
	checkMouse(c)
	checkDrag(c)
	checkResize(c)
	checkFullscreen(c, MsgChildResize)
	checkDisconnect(c)
}

// TestChildUnicodeWindow types characters into a child window in Unicode
// mode and checks the UTF-16 units it sends, each pressed and released:
// one for a character of the Basic Multilingual Plane and a surrogate
// pair for one outside it.
func TestChildUnicodeWindow(t *testing.T) {
	requireWindowTest(t)
	c := startWindowChild(t, false, rdp.KeyboardUnicode)
	c.focus()
	// The first key goes as a character even when tapped quickly. Keycode
	// 38 is A.
	c.quickKey("38")
	c.expect(MsgUnicodeInput, le16('a', 0))
	c.expect(MsgUnicodeInput, le16('a', 0x8000))
	// xdotool types a character that no key has by changing the keyboard
	// map for a moment. The viewer needs a while after its first key before
	// it follows such a change.
	time.Sleep(10 * inputHold)
	c.drain()
	c.run("type", "--delay", "100", "\u00e9\U0001F600")
	for _, unit := range []uint16{0x00E9, 0xD83D, 0xDE00} {
		c.expect(MsgUnicodeInput, le16(unit, 0))
		c.expect(MsgUnicodeInput, le16(unit, 0x8000))
	}
	checkShortcuts(c)
	c.drain() // the lock keys' states of the first focus
	c.checkChords(MsgKeyboard, MsgLockKeys, MsgResendLocks)
	checkDisconnect(c)
}

// checkShortcuts presses keys with Ctrl, Left Alt and the Windows key
// held in a Unicode mode window: they go as scancodes, and a key's
// release goes as one even after Ctrl's. Right Alt, AltGr on many
// layouts, leaves keys to the character path; on Xvfb's US layout it
// is Alt, so E types nothing. It goes to the session itself only with a
// scancode key or a mouse button, or tapped alone. Each expectation takes
// keyboard and Unicode messages in order, so a character typed besides
// fails it.
func checkShortcuts(c *windowChild) {
	c.t.Helper()
	keys := []byte{MsgKeyboard, MsgUnicodeInput}
	keyMsg := func(scancode, flags uint16) childMessage { return childMessage{MsgKeyboard, le16(scancode, flags)} }
	hold := func(keys ...string) {
		for _, k := range keys {
			action, key, _ := strings.Cut(k, " ")
			c.run(action, key)
			time.Sleep(inputHold)
		}
	}
	// Keycode 37 is Left Ctrl, 64 Left Alt and 108 Right Alt.
	hold("keydown 37", "keydown a", "keyup a", "keyup 37")
	c.expectInOrder(keys, keyMsg(0x1D, 0), keyMsg(0x1E, 0), keyMsg(0x1E, 0x8000), keyMsg(0x1D, 0x8000))
	hold("keydown 37", "keydown a", "keyup 37", "keyup a")
	c.expectInOrder(keys, keyMsg(0x1D, 0), keyMsg(0x1E, 0), keyMsg(0x1D, 0x8000), keyMsg(0x1E, 0x8000))
	hold("keydown 64", "keydown e", "keyup e", "keyup 64")
	c.expectInOrder(keys, keyMsg(0x38, 0), keyMsg(0x12, 0), keyMsg(0x12, 0x8000), keyMsg(0x38, 0x8000))
	// X11 types E with the Windows key held; the window drops it.
	hold("keydown Super_L", "keydown e", "keyup e", "keyup Super_L")
	c.expectInOrder(keys, keyMsg(0x5B, 0x0100), keyMsg(0x12, 0), keyMsg(0x12, 0x8000), keyMsg(0x5B, 0x8100))
	// A typed after its shortcuts goes as a character, with no scancode
	// release left over from them.
	typedA := []childMessage{{MsgUnicodeInput, le16('a', 0)}, {MsgUnicodeInput, le16('a', 0x8000)}}
	hold("keydown 108", "keydown e", "keyup e", "keyup 108", "keydown a", "keyup a")
	c.expectInOrder(keys, typedA...)
	altDown, altUp := keyMsg(0x38, 0x0100), keyMsg(0x38, 0x8100)
	hold("keydown 108", "keyup 108")
	c.expectInOrder(keys, altDown, altUp)
	// Right Alt+Left, then a character key while Right Alt is still down.
	hold("keydown 108", "keydown Left", "keyup Left", "keydown e", "keyup e", "keyup 108", "keydown a", "keyup a")
	c.expectInOrder(keys, slices.Concat([]childMessage{altDown, keyMsg(0x4B, 0x0100), keyMsg(0x4B, 0x8100), altUp}, typedA)...)
	c.run("mousemove", "--window", c.window, "30", "20")
	c.expect(MsgMouse, le16(30, 20, 0x0800))
	hold("keydown 108", "mousedown 1", "mouseup 1", "keyup 108")
	c.expectInOrder([]byte{MsgKeyboard, MsgUnicodeInput, MsgMouse}, altDown, childMessage{MsgMouse, le16(30, 20, 0x9000)},
		childMessage{MsgMouse, le16(30, 20, 0x1000)}, altUp)
}

// requireWindowTest skips the test unless window tests are enabled and
// refuses to run where DISPLAY may belong to a desktop session.
func requireWindowTest(t *testing.T) {
	t.Helper()
	if os.Getenv(windowTestEnv) != "1" {
		t.Skip("opens a window: run scripts/gui-window-test.sh")
	}
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		t.Fatal("WAYLAND_DISPLAY is set, so DISPLAY may be a desktop " +
			"session: run scripts/gui-window-test.sh instead")
	}
	if os.Getenv("DISPLAY") == "" {
		t.Fatal("DISPLAY is not set")
	}
	for _, tool := range []string{"xdotool", "import"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is required: %v", tool, err)
		}
	}
}

// checkBitmaps draws three rectangles, the last one overhanging the
// right edge, and checks where they appear in the window.
func checkBitmaps(c *windowChild) {
	c.sendBitmap(32, 24, 64, 48, solid(64, 48, green))
	c.sendBitmap(200, 120, 40, 30, solid(40, 30, blue))
	// 30 columns at x=300 overhang the 320-pixel screen by 10.
	c.sendBitmap(300, 200, 30, 10, gradient(30, 10))
	c.waitPixels(image.Pt(windowW, windowH), []pixelWant{
		{31, 23, black}, {32, 24, green}, {95, 71, green}, {96, 72, black},
		{200, 120, blue}, {239, 149, blue}, {240, 150, black},
		{299, 205, black}, {300, 200, gradientAt(0, 0)},
		{305, 203, gradientAt(5, 3)}, {319, 209, gradientAt(19, 9)},
		{300, 210, black},
	})
}

// checkKeyboard presses and releases plain, function and extended keys and
// checks the scancodes and flags the child reports.
func checkKeyboard(c *windowChild) {
	c.t.Helper()
	c.focus()
	c.drain()
	for _, k := range []struct {
		key      string
		scancode uint16
		flags    uint16
	}{
		{"a", 0x1E, 0},
		{"F12", 0x58, 0},
		{"Right", 0x4D, 0x0100},
		{"94", 0x56, 0}, // the key left of Z on ISO keyboards
	} {
		press := le16(k.scancode, k.flags)
		c.run("keydown", k.key)
		c.expect(MsgKeyboard, press)
		c.run("keyup", k.key)
		c.expectRelease(MsgKeyboard, k.key, press, le16(k.scancode, k.flags|0x8000))
	}
	// Pause (keycode 127) goes as Ctrl with EXTENDED1, once: its release
	// sends nothing, so the next message is F4's.
	c.run("keydown", "127")
	c.expect(MsgKeyboard, le16(0x1D, 0x0200))
	c.run("keyup", "127")
	c.checkBreak(MsgKeyboard)
	c.checkRemoteShortcuts(MsgKeyboard)
}

// checkLockKeys checks when a child window sends the lock keys' states,
// and that it forwards Caps Lock pressed in it as a key. A lock key
// pressed elsewhere goes to the root window, with the pointer outside
// the viewer's: with it inside, X sends the key to the viewer. The check
// turns the lock keys off again.
func checkLockKeys(c *windowChild) {
	c.t.Helper()
	root := c.run("search", "--maxdepth", "0", "--name", "")
	c.focus()
	// The first focused tick sends the states, all off on Xvfb.
	c.expect(MsgLockKeys, []byte{0x00})
	away := func() {
		c.run("windowfocus", "--sync", root)
		time.Sleep(3 * inputHold) // ticks without focus
	}
	elsewhere := func(key string) {
		c.run("mousemove", "1279", "799")
		away()
		c.tapKey(key)
		c.focus()
	}
	// Caps Lock turned on while another window has focus goes when the
	// window regains it.
	elsewhere("Caps_Lock")
	c.expect(MsgLockKeys, []byte{0x04})
	// Caps Lock pressed in the window goes as a key; neither it nor a
	// focus change without a lock change sends the states again, so the
	// next ones are those of Num Lock, turned on elsewhere.
	c.tapKey("Caps_Lock")
	c.expect(MsgKeyboard, le16(0x3A, 0))
	c.expect(MsgKeyboard, le16(0x3A, 0x8000))
	away()
	c.focus()
	elsewhere("Num_Lock")
	c.expect(MsgLockKeys, []byte{0x02})
	elsewhere("Num_Lock")
	c.expect(MsgLockKeys, []byte{0x00})
}

// checkResendLocks sends a MsgResendLocks, as the broker does after a
// reconnect, while a key and a button are held: the window sends the
// lock keys' states and then presses both again, since the session
// released them.
func checkResendLocks(c *windowChild) {
	c.t.Helper()
	c.focus()
	c.run("mousemove", "--window", c.window, "30", "20")
	c.expect(MsgMouse, le16(30, 20, 0x0800))
	// The key repeats after half a second, so the check releases both
	// sooner: a press between the lock keys and the release is the one
	// sent again. Each expectation skips the other kinds' messages, so
	// they follow the order the window sends them in.
	c.run("keydown", "a", "mousedown", "1")
	c.expect(MsgKeyboard, le16(0x1E, 0))
	c.expect(MsgMouse, le16(30, 20, 0x9000))
	c.send(MsgResendLocks, nil)
	c.expect(MsgLockKeys, []byte{0x00})
	c.run("keyup", "a", "mouseup", "1")
	c.expect(MsgKeyboard, le16(0x1E, 0))
	c.expect(MsgMouse, le16(30, 20, 0x9000))
	c.expect(MsgKeyboard, le16(0x1E, 0x8000))
	c.expect(MsgMouse, le16(30, 20, 0x1000))
}

// checkBreak presses Pause with Left Ctrl, keycode 37, held: it goes as
// Break, the extended scancode 0x46 pressed and released at once, and
// its release sends nothing, so the next key message is Ctrl's release.
func (c *windowChild) checkBreak(kind byte) {
	c.t.Helper()
	for _, k := range []string{"keydown 37", "keydown 127", "keyup 127", "keyup 37"} {
		action, key, _ := strings.Cut(k, " ")
		c.run(action, key)
		time.Sleep(inputHold)
	}
	for _, want := range [][]byte{le16(0x1D, 0), le16(0x46, 0x0100), le16(0x46, 0x8100), le16(0x1D, 0x8000)} {
		c.expect(kind, want)
	}
}

// checkChords presses and releases shortcuts in one go, which the viewer
// mostly reads in one tick, and checks that their modifiers are pressed
// before the key and released after it. Halfway a resend message makes the
// window send the lock keys' states and press the held keys again, in the
// same order. xdotool sends the events in the wanted order too, so that a
// tick that ends between them changes nothing.
func (c *windowChild) checkChords(kind, locks, resend byte) {
	c.t.Helper()
	// Keycodes 37, 50 and 64 are Left Ctrl, Left Shift and Left Alt, 54 is
	// C and 127 Pause.
	mods := []string{"37", "50", "64"}
	press := []childMessage{{kind, le16(0x1D, 0)}, {kind, le16(0x2A, 0)}, {kind, le16(0x38, 0)}}
	release := []childMessage{{kind, le16(0x1D, 0x8000)}, {kind, le16(0x2A, 0x8000)}, {kind, le16(0x38, 0x8000)}}
	c.t.Cleanup(func() {
		// A check that fails leaves keys down, also for the next test. The
		// test's own context has ended by now.
		ctx, cancel := context.WithTimeout(context.Background(), msgTimeout)
		defer cancel()
		if err := exec.CommandContext(ctx, "xdotool", slices.Concat([]string{"keyup", "54", "127"}, mods)...).Run(); err != nil {
			c.t.Log(err)
		}
	})
	kinds := []byte{kind, locks}
	if kind == MsgKeyboard {
		kinds = append(kinds, MsgUnicodeInput)
	}
	for i := range 12 {
		c.run(slices.Concat([]string{"keydown", "--delay", "0"}, mods, []string{"54"})...)
		c.expectInOrder(kinds, append(slices.Clone(press), childMessage{kind, le16(0x2E, 0)})...)
		if i%2 == 1 {
			c.send(resend, nil)
			c.expectInOrder(kinds, slices.Concat([]childMessage{{locks, []byte{0}}}, press, []childMessage{{kind, le16(0x2E, 0)}})...)
		}
		c.run(append([]string{"keyup", "--delay", "0", "54"}, mods...)...)
		c.expectInOrder(kinds, append([]childMessage{{kind, le16(0x2E, 0x8000)}}, release...)...)
	}
	for range 3 {
		c.run("keydown", "--delay", "0", "37", "127")
		c.expectInOrder(kinds, press[0], childMessage{kind, le16(0x46, 0x0100)}, childMessage{kind, le16(0x46, 0x8100)})
		c.run("keyup", "--delay", "0", "127", "37")
		c.expectInOrder(kinds, release[0])
	}
}

// quickKey presses and releases a key in one go, which the viewer mostly
// reads in one tick.
func (c *windowChild) quickKey(key string) {
	c.t.Helper()
	c.run("key", "--delay", "0", key)
}

// checkTaps taps keys and a shortcut too quickly for a tick between their
// press and release, and checks that both arrive in order. It then releases
// a held key and presses it again as quickly, which leaves it pressed.
func (c *windowChild) checkTaps(kind byte) {
	c.t.Helper()
	// Keycodes 38, 22 and 114 are A, Backspace and the right arrow.
	const a, backspace, right = "38", "22", "114"
	keyMsg := func(scancode, flags uint16) childMessage { return childMessage{kind, le16(scancode, flags)} }
	for range 4 {
		c.quickKey(a)
		c.expectInOrder([]byte{kind}, keyMsg(0x1E, 0), keyMsg(0x1E, 0x8000))
		c.quickKey(backspace)
		c.expectInOrder([]byte{kind}, keyMsg(0x0E, 0), keyMsg(0x0E, 0x8000))
		c.quickKey(right)
		c.expectInOrder([]byte{kind}, keyMsg(0x4D, 0x0100), keyMsg(0x4D, 0x8100))
		c.quickKey("ctrl+c")
		c.expectInOrder([]byte{kind}, keyMsg(0x1D, 0), keyMsg(0x2E, 0), keyMsg(0x2E, 0x8000), keyMsg(0x1D, 0x8000))

		c.run("keydown", a)
		c.expectInOrder([]byte{kind}, keyMsg(0x1E, 0))
		c.run("keyup", "--delay", "0", a, "keydown", "--delay", "0", a)
		c.expectInOrder([]byte{kind}, keyMsg(0x1E, 0x8000), keyMsg(0x1E, 0))
		c.run("keyup", a)
		c.expectInOrder([]byte{kind}, keyMsg(0x1E, 0x8000))
	}
}

// checkRemoteShortcuts verifies plain F4, Left Ctrl+F4 and modified
// Right Ctrl chords reach the remote without ending the session.
func (c *windowChild) checkRemoteShortcuts(kind byte) {
	c.t.Helper()
	key := func(action, name string, code, flags uint16) {
		c.t.Helper()
		c.run(action, name)
		c.expect(kind, le16(code, flags))
	}
	f4 := func() {
		c.t.Helper()
		key("keydown", "F4", 0x3E, 0)
		key("keyup", "F4", 0x3E, 0x8000)
	}
	f4()
	key("keydown", "Control_L", 0x1D, 0)
	f4()
	key("keyup", "Control_L", 0x1D, 0x8000)
	for _, mod := range []struct {
		name        string
		code, flags uint16
	}{
		{"Control_L", 0x1D, 0},
		{"Shift_L", 0x2A, 0},
		{"108", 0x38, 0x0100}, // Right Alt.
		{"Super_L", 0x5B, 0x0100},
	} {
		// Keycode 105 presses just Right Ctrl on Xvfb. Release it
		// between chords so the viewer doesn't start repeating it.
		c.t.Logf("checking Right Ctrl+%s+F4", mod.name)
		key("keydown", "105", 0x1D, 0x0100)
		key("keydown", mod.name, mod.code, mod.flags)
		f4()
		key("keyup", mod.name, mod.code, mod.flags|0x8000)
		key("keyup", "105", 0x1D, 0x8100)
	}
}

// disconnect presses Right Ctrl+F4, releasing both keys even if the
// viewer has already exited. A connected child must ask the broker
// to shut down the shared session before it exits.
func (c *windowChild) disconnect(expectRequest bool) {
	c.t.Helper()
	c.run("keydown", "105")
	time.Sleep(inputHold)
	c.tapKey("F4")
	c.run("keyup", "105")
	if expectRequest {
		c.expect(MsgChildDisconnect, nil)
	}
	if err := c.wait(); err != nil {
		c.t.Fatalf("after Right Ctrl+F4: %v", err)
	}
}

// expectRelease checks that the child's next key message, of kind kind,
// after any auto-repeated presses is the wanted release.
func (c *windowChild) expectRelease(kind byte, key string, press, want []byte) {
	c.t.Helper()
	repeats := 0
	got, err := c.poll(kind)
	for err == nil && bytes.Equal(got, press) {
		repeats++
		got, err = c.poll(kind)
	}
	if err != nil {
		c.t.Fatalf("release of %s: want %x after %d repeated presses: %v",
			key, want, repeats, err)
	}
	if !bytes.Equal(got, want) {
		c.t.Fatalf("release of %s: got %x, want %x", key, got, want)
	}
}

// checkMouse moves the pointer inside the window and clicks the left and
// right buttons there.
func checkMouse(c *windowChild) {
	c.t.Helper()
	c.drain()
	c.run("mousemove", "--window", c.window, "100", "50")
	c.expect(MsgMouse, le16(100, 50, 0x0800))
	c.run("mousedown", "1")
	c.expect(MsgMouse, le16(100, 50, 0x9000))
	c.run("mouseup", "1")
	c.expect(MsgMouse, le16(100, 50, 0x1000))
	c.run("mousedown", "3")
	c.expect(MsgMouse, le16(100, 50, 0xA000))
	c.run("mouseup", "3")
	c.expect(MsgMouse, le16(100, 50, 0x2000))
	checkWheel(c, MsgWheel)
	checkBackForward(c, MsgMouseX)
}

// checkBackForward presses and releases X11's buttons 8 and 9, back and
// forward: they go as extended mouse events, PTRXFLAGS_BUTTON1 and 2,
// pressed with PTRXFLAGS_DOWN.
func checkBackForward(c *windowChild, kind byte) {
	c.t.Helper()
	for _, b := range []struct {
		button string
		flag   uint16
	}{{"8", 0x0001}, {"9", 0x0002}} {
		c.run("mousedown", b.button)
		c.expect(kind, le16(100, 50, 0x8000|b.flag))
		c.run("mouseup", b.button)
		c.expect(kind, le16(100, 50, b.flag))
	}
}

// checkWheel clicks X11's wheel buttons in the window: 4 scrolls up, 5
// down, 6 left and 7 right. Each click is one step, positive up and
// right, as Windows takes them.
func checkWheel(c *windowChild, kind byte) {
	c.t.Helper()
	for _, w := range []struct {
		button     string
		steps      int
		horizontal bool
	}{
		{"4", 1, false}, {"5", -1, false}, {"6", -1, true}, {"7", 1, true},
	} {
		c.run("click", w.button)
		c.expect(kind, EncodeWheel(100, 50, w.steps, w.horizontal))
	}
}

// checkDrag holds the left button down and drags past the window's top
// left corner. X11 reports the pointer to the window for the whole drag,
// so the child sends positions left of and above its origin, as 16-bit
// two's complement.
func checkDrag(c *windowChild) {
	c.t.Helper()
	c.run("windowmove", c.window, "100", "100")
	c.run("mousemove", "--window", c.window, "100", "50")
	time.Sleep(inputHold)
	c.drain()
	c.run("mousedown", "1")
	c.expect(MsgMouse, le16(100, 50, 0x9000))
	c.run("mousemove", "80", "90")
	c.expect(MsgMouse, le16(0xFFEC, 0xFFF6, 0x0800))
	c.run("mouseup", "1")
	c.expect(MsgMouse, le16(0xFFEC, 0xFFF6, 0x1000))
}

// checkResize resizes the window twice and checks the debounced size
// requests. It then answers the last request as the broker would and
// checks that the child draws a fresh screen at the new size.
func checkResize(c *windowChild) {
	c.t.Helper()
	c.checkResizeRequests(MsgChildResize)
	c.send(MsgResize, le16(360, 260))
	c.sendBitmap(350, 250, 10, 10, solid(10, 10, white))
	c.waitPixels(image.Pt(360, 260), []pixelWant{
		{40, 30, black}, {349, 249, black}, {350, 250, white},
		{359, 259, white},
	})
}

// checkFullscreen switches a window that was resized to 360×260 to
// fullscreen and back with F11. It gets the screen's size and then
// 360×260 again, not its initial size, and each size is requested once in
// a message of the given kind.
func checkFullscreen(c *windowChild, kind byte) {
	c.t.Helper()
	screen := strings.Fields(c.run("getdisplaygeometry"))
	if len(screen) != 2 {
		c.t.Fatalf("display geometry %q", screen)
	}
	screenW, errW := strconv.ParseUint(screen[0], 10, 16)
	screenH, errH := strconv.ParseUint(screen[1], 10, 16)
	if err := errors.Join(errW, errH); err != nil {
		c.t.Fatal(err)
	}
	for _, size := range [][2]uint16{{uint16(screenW), uint16(screenH)}, {360, 260}} {
		c.focus()
		c.drain()
		start := time.Now()
		c.run("key", "F11")
		c.expect(kind, le16(size[0], size[1]))
		if elapsed := time.Since(start); elapsed < resizeDebounce {
			c.t.Fatalf("F11 requested %dx%d after %v, before the window could settle", size[0], size[1], elapsed)
		}
		c.answerResize(kind, size[0], size[1])
	}
}

// answerResize confirms a w×h session to a child viewer as the broker
// would, and checks that no message of the given kind requests another.
func (c *windowChild) answerResize(kind byte, w, h uint16) {
	c.t.Helper()
	if kind == MsgChildResize {
		c.send(MsgResize, le16(w, h))
	}
	timer := time.NewTimer(2 * resizeDebounce)
	defer timer.Stop()
	for {
		select {
		case m, ok := <-c.messages:
			if !ok {
				c.t.Fatalf("the viewer exited after the request for %dx%d", w, h)
			}
			if m.kind == kind {
				c.t.Fatalf("after the request for %dx%d the viewer sent %x", w, h, m.payload)
			}
		case <-timer.C:
			return
		}
	}
}

// checkResizeRequests resizes the window to 400×300 and then 360×260,
// and checks that each size is requested in a message of the given
// kind, no sooner than the debounce allows.
func (c *windowChild) checkResizeRequests(kind byte) {
	c.t.Helper()
	for _, size := range []struct{ w, h uint16 }{{400, 300}, {360, 260}} {
		c.drain()
		start := time.Now()
		c.run("windowsize", c.window,
			strconv.Itoa(int(size.w)), strconv.Itoa(int(size.h)))
		c.expect(kind, le16(size.w, size.h))
		if elapsed := time.Since(start); elapsed < resizeDebounce {
			c.t.Fatalf("resize to %dx%d requested after %v, before the %v "+
				"debounce", size.w, size.h, elapsed, resizeDebounce)
		}
	}
}

// checkDisconnect sends a disconnect and checks that the child exits
// cleanly.
func checkDisconnect(c *windowChild) {
	c.t.Helper()
	c.send(MsgDisconnect, nil)
	if err := c.wait(); err != nil {
		c.t.Fatalf("after disconnect: %v", err)
	}
}

// childMessage is one message the child viewer wrote to its stdout.
type childMessage struct {
	kind    byte
	payload []byte
}

// windowChild is a child viewer process that the test drives through
// its pipes and the X server.
type windowChild struct {
	t        *testing.T
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	messages chan childMessage
	window   string
	waited   bool
}

// startWindowChild starts this test binary as a child viewer, which
// grabs the keyboard while focused when grabKeyboard is true, and waits
// for its window.
func startWindowChild(t *testing.T, grabKeyboard bool, mode rdp.KeyboardMode) *windowChild {
	t.Helper()
	c := startTestProcess(t, windowChildEnv+"=1")
	c.send(MsgInit, EncodeInit(0, 0, 0, windowW, windowH,
		uint8(mode), true, grabKeyboard))
	c.window = c.findWindow(windowTitle)
	return c
}

// startTestProcess starts this test binary with the given NAME=value
// settings and reads the messages it writes to stdout. Cleanup stops the
// process and logs its output if the test failed.
func startTestProcess(t *testing.T, settings ...string) *windowChild {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	runtimeDir := filepath.Join(dir, "runtime")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "child.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()

	cmd := exec.CommandContext(t.Context(), exe)
	cmd.Env = append(append(os.Environ(), settings...),
		"GOPHER_RDP_LOG_LEVEL=info", "HOME="+dir,
		"XDG_RUNTIME_DIR="+runtimeDir,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/dev/null")
	cmd.Stderr = logFile
	cmd.WaitDelay = msgTimeout
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	c := &windowChild{t: t, cmd: cmd, stdin: stdin,
		messages: make(chan childMessage, 1024)}
	go c.read(stdout)
	t.Cleanup(func() { c.cleanup(logPath) })
	return c
}

// cleanup stops a child that is still running, which the cancelled test
// context has already killed, and logs its output if the test failed.
func (c *windowChild) cleanup(logPath string) {
	if !c.waited {
		if err := c.wait(); err != nil {
			c.t.Logf("stopping child: %v", err)
		}
	}
	if !c.t.Failed() {
		return
	}
	if out, err := os.ReadFile(logPath); err == nil {
		c.t.Logf("child output:\n%s", out)
	}
}

// read forwards the child's messages until its stdout closes.
func (c *windowChild) read(r io.Reader) {
	defer close(c.messages)
	var buf [256]byte
	for {
		kind, payload, err := ReadMsg(r, buf[:])
		if err != nil {
			return
		}
		c.messages <- childMessage{kind, bytes.Clone(payload)}
	}
}

// wait waits up to msgTimeout for the child to close its stdout, then
// reaps it and returns its exit error.
func (c *windowChild) wait() error {
	timer := time.NewTimer(msgTimeout)
	defer timer.Stop()
	for open := true; open; {
		select {
		case _, open = <-c.messages:
		case <-timer.C:
			return fmt.Errorf("child still running after %v", msgTimeout)
		}
	}
	c.waited = true
	return c.cmd.Wait()
}

// send writes one message to the child's stdin.
func (c *windowChild) send(kind byte, payload []byte) {
	c.t.Helper()
	if err := WriteMsg(c.stdin, kind, payload); err != nil {
		c.t.Fatalf("send message %d: %v", kind, err)
	}
}

// sendBitmap sends the RGBA pixels of a w×h rectangle at (x, y).
func (c *windowChild) sendBitmap(x, y, w, h uint16, rgba []byte) {
	c.t.Helper()
	payload := make([]byte, 8+len(rgba))
	EncodeBitmapInto(payload, x, y, w, h, rgba)
	c.send(MsgBitmap, payload)
}

// poll returns the payload of the child's next message of the given
// kind, skipping other kinds, or an error if none arrives in time.
func (c *windowChild) poll(kind byte) ([]byte, error) {
	m, err := c.pollKinds(kind)
	return m.payload, err
}

// pollKinds returns the child's next message of one of kinds, skipping
// the others.
func (c *windowChild) pollKinds(kinds ...byte) (childMessage, error) {
	timer := time.NewTimer(msgTimeout)
	defer timer.Stop()
	for {
		select {
		case m, ok := <-c.messages:
			if !ok {
				return childMessage{}, fmt.Errorf("child exited while waiting for "+
					"message %v", kinds)
			}
			if slices.Contains(kinds, m.kind) {
				return m, nil
			}
			if m.kind == MsgChildDisconnect {
				return childMessage{}, fmt.Errorf("child requested a disconnect while waiting for message %v", kinds)
			}
			c.t.Logf("skipped message %d: %x", m.kind, m.payload)
		case <-timer.C:
			return childMessage{}, fmt.Errorf("no message %v within %v", kinds, msgTimeout)
		}
	}
}

// expectInOrder checks that the child's next messages of kinds are
// want, in order; it skips messages of other kinds.
func (c *windowChild) expectInOrder(kinds []byte, want ...childMessage) {
	c.t.Helper()
	for i, w := range want {
		got, err := c.pollKinds(kinds...)
		if err != nil {
			c.t.Fatalf("message %d of %d: %v", i+1, len(want), err)
		}
		if got.kind != w.kind || !bytes.Equal(got.payload, w.payload) {
			c.t.Fatalf("message %d of %d: got %d %x, want %d %x", i+1, len(want), got.kind, got.payload, w.kind, w.payload)
		}
	}
}

// expect checks that the child's next message of the given kind has the
// wanted payload.
func (c *windowChild) expect(kind byte, want []byte) {
	c.t.Helper()
	got, err := c.poll(kind)
	if err != nil {
		c.t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		c.t.Fatalf("message %d: got %x, want %x", kind, got, want)
	}
}

// drain discards the messages the child has already sent.
func (c *windowChild) drain() {
	for {
		select {
		case m, ok := <-c.messages:
			if !ok {
				return
			}
			c.t.Logf("drained message %d: %x", m.kind, m.payload)
		default:
			return
		}
	}
}

// xdotool runs xdotool with args and returns its trimmed output.
func (c *windowChild) xdotool(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(c.t.Context(), msgTimeout)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "xdotool", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("xdotool %s: %w: %s",
			strings.Join(args, " "), err, bytes.TrimSpace(stderr.Bytes()))
	}
	return strings.TrimSpace(string(out)), nil
}

// run runs xdotool with args and fails the test if it fails.
func (c *windowChild) run(args ...string) string {
	c.t.Helper()
	out, err := c.xdotool(args...)
	if err != nil {
		c.t.Fatal(err)
	}
	return out
}

// findWindow waits for the window with a title matching the regular
// expression that the child process owns, and returns its X window ID.
// The window must also have the X11 class and instance gopher-rdp.
func (c *windowChild) findWindow(title string) string {
	c.t.Helper()
	return c.findWindowOf(c.cmd.Process.Pid, title)
}

// findWindowOf is findWindow for the process pid, which the child started.
func (c *windowChild) findWindowOf(process int, title string) string {
	c.t.Helper()
	pid := strconv.Itoa(process)
	deadline := time.Now().Add(msgTimeout)
	for {
		// xdotool search fails while no window matches.
		out, err := c.xdotool("search", "--all", "--pid", pid,
			"--name", title)
		ids := strings.Fields(out)
		switch {
		case len(ids) == 1:
			c.checkClass(pid, ids[0])
			return ids[0]
		case len(ids) > 1:
			c.t.Fatalf("child owns several matching windows: %v", ids)
		case time.Now().After(deadline):
			c.t.Fatalf("no child window within %v: %v", msgTimeout, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// checkClass fails the test unless the window's X11 class and instance
// names are both gopher-rdp. xdotool matches one field per search, and
// a search fails while no window matches; it can also crash after
// "XGetWindowProperty failed!", probably when a window goes away as it
// reads it, so a failed search is tried again until msgTimeout.
func (c *windowChild) checkClass(pid, window string) {
	c.t.Helper()
	deadline := time.Now().Add(msgTimeout)
	for _, field := range []string{"--class", "--classname"} {
		for {
			out, err := c.xdotool("search", "--all", "--pid", pid, field, "^gopher-rdp$")
			if err == nil && slices.Contains(strings.Fields(out), window) {
				break
			}
			if err == nil || time.Now().After(deadline) {
				c.t.Fatalf("window %s does not match %s gopher-rdp: %v", window, field, err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

// focus gives the child's window the X input focus and confirms it, so
// that synthetic key events cannot reach another window.
func (c *windowChild) focus() {
	c.t.Helper()
	c.run("windowfocus", "--sync", c.window)
	if got := c.run("getwindowfocus"); got != c.window {
		c.t.Fatalf("focused window is %s, want %s", got, c.window)
	}
}

// capture returns the current contents of the child's window.
func (c *windowChild) capture() image.Image {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(c.t.Context(), msgTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "import", "-window", c.window,
		"png:-").Output()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		c.t.Fatalf("capture window: %v: %s", err, exitErr.Stderr)
	}
	if err != nil {
		c.t.Fatalf("capture window: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		c.t.Fatalf("decode capture: %v", err)
	}
	return img
}

// pixelWant is a colour expected at a position in the window.
type pixelWant struct {
	x, y int
	c    color.NRGBA
}

// waitPixels captures the window until it has the given size and every
// wanted colour, and fails the test if that does not happen in time.
func (c *windowChild) waitPixels(size image.Point, wants []pixelWant) {
	c.t.Helper()
	deadline := time.Now().Add(msgTimeout)
	for {
		img := c.capture()
		var bad []string
		if got := img.Bounds().Size(); got != size {
			bad = []string{fmt.Sprintf("window is %v, want %v", got, size)}
		} else {
			bad = mismatches(img, wants)
		}
		if len(bad) == 0 {
			return
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("window pixels: %s", strings.Join(bad, "; "))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// mismatches describes each position in img whose colour differs from
// the wanted one.
func mismatches(img image.Image, wants []pixelWant) []string {
	bad := make([]string, 0, len(wants))
	for _, w := range wants {
		got, ok := color.NRGBAModel.Convert(img.At(w.x, w.y)).(color.NRGBA)
		if !ok || got != w.c {
			bad = append(bad, fmt.Sprintf("(%d,%d) is %v, want %v",
				w.x, w.y, got, w.c))
		}
	}
	return bad
}

// solid returns w×h opaque RGBA pixels of one colour.
func solid(w, h int, c color.NRGBA) []byte {
	return bytes.Repeat([]byte{c.R, c.G, c.B, c.A}, w*h)
}

// gradient returns w×h opaque RGBA pixels whose colour at each position
// is gradientAt of that position.
func gradient(w, h int) []byte {
	pix := make([]byte, 0, w*h*4)
	for y := range h {
		for x := range w {
			c := gradientAt(x, y)
			pix = append(pix, c.R, c.G, c.B, c.A)
		}
	}
	return pix
}

// gradientAt encodes the row in red and the column in green, so that a
// pixel copied from the wrong place shows a different colour.
func gradientAt(x, y int) color.NRGBA {
	return color.NRGBA{byte(y * 20), byte(x * 8), 0x80, 0xFF}
}

// le16 encodes values as consecutive little-endian uint16 fields,
// independently of the package's encoders.
func le16(values ...uint16) []byte {
	out := make([]byte, 0, 2*len(values))
	for _, v := range values {
		out = binary.LittleEndian.AppendUint16(out, v)
	}
	return out
}
