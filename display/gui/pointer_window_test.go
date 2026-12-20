//go:build gui

package gui

import (
	"image"
	"image/color"
	"testing"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	rdp "github.com/frostedpinecone/gopher-rdp"
)

// xfixesCursorImage lays out libXfixes' XFixesCursorImage up to its
// pixels, naming the fields the tests read; an unsigned long is as wide
// as a uintptr on Linux.
type xfixesCursorImage struct {
	_             [2]int16 // x, y
	width, height uint16
	_             [2]uint16 // xhot, yhot
	_             uintptr   // cursor_serial
	pixels        *uintptr  // ARGB in the low 32 bits of each
}

// pointerWatch reads the pointer image the X server shows, which is the
// window's under the pointer.
type pointerWatch struct {
	t       *testing.T
	display uintptr
	image   func(display uintptr) *xfixesCursorImage
	free    func(image *xfixesCursorImage) int32
}

// watchPointer loads libXfixes for the test display's connection.
func watchPointer(t *testing.T, d *testDisplay) *pointerWatch {
	t.Helper()
	xfixes, err := purego.Dlopen("libXfixes.so.3", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		t.Fatalf("the pointer checks need libXfixes: %v", err)
	}
	x11, err := purego.Dlopen("libX11.so.6", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		t.Fatal(err)
	}
	w := &pointerWatch{t: t, display: d.display}
	purego.RegisterLibFunc(&w.image, xfixes, "XFixesGetCursorImage")
	purego.RegisterLibFunc(&w.free, x11, "XFree")
	return w
}

// shown reports whether the pointer image has a pixel that is not fully
// transparent: a viewer hides the system pointer behind an invisible one.
func (w *pointerWatch) shown() bool {
	w.t.Helper()
	img := w.image(w.display)
	if img == nil {
		w.t.Fatal("XFixesGetCursorImage returned no image")
		return false
	}
	defer w.free(img)
	for _, p := range unsafe.Slice(img.pixels, int(img.width)*int(img.height)) {
		if p>>24&0xFF != 0 {
			return true
		}
	}
	return false
}

// wait waits until the system pointer is shown or hidden, as want says.
// when describes the situation for the failure.
func (w *pointerWatch) wait(want bool, when string) {
	w.t.Helper()
	deadline := time.Now().Add(msgTimeout)
	for w.shown() != want {
		if time.Now().After(deadline) {
			w.t.Fatalf("%s: the system pointer shown is not %v after %v", when, want, msgTimeout)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// opaqueShape returns a w×h pointer shape of opaque black RGBA pixels.
func opaqueShape(w, h int) []byte {
	rgba := make([]byte, w*h*4)
	for i := 3; i < len(rgba); i += 4 {
		rgba[i] = 0xFF
	}
	return rgba
}

// checkPointerDisconnect puts the pointer on the viewer's window, where
// the system pointer shows, gives the viewer a pointer shape with show,
// after which the viewer draws the shape and hides the system pointer,
// and disconnects it by closing its stdin: the system pointer must show
// again over the disconnected notice. Right Ctrl+F4 then closes it.
func (c *windowChild) checkPointerDisconnect(show func()) {
	c.t.Helper()
	w := watchPointer(c.t, openTestDisplay(c.t))
	c.run("mousemove", "--window", c.window, "100", "100")
	w.wait(true, "the pointer on the window")
	show()
	w.wait(false, "a pointer shape shown")
	if err := c.stdin.Close(); err != nil {
		c.t.Fatal(err)
	}
	w.wait(true, "disconnected")
	c.disconnect(false)
}

// TestSessionPointerWindow checks that the single-window viewer shows the
// system pointer while disconnected after hiding it for a session's
// pointer shape. It runs only through scripts/gui-window-test.sh.
func TestSessionPointerWindow(t *testing.T) {
	requireWindowTest(t)
	c := startTestProcess(t, windowSessionEnv+"=1")
	c.window = c.findWindow(`^gopher-rdp$`)
	if _, err := c.poll(msgSessionReady); err != nil {
		c.t.Fatal(err)
	}
	c.focus()
	c.checkPointerDisconnect(func() {
		c.send(msgSessionPointer, EncodeCursorShape(1, 0, 0, 16, 16, opaqueShape(16, 16)))
	})
}

// TestChildPointerWindow checks the same in a multi-monitor child window,
// whose broker sends the pointer shape. It runs only through
// scripts/gui-window-test.sh.
func TestChildPointerWindow(t *testing.T) {
	requireWindowTest(t)
	c := startWindowChild(t, false, rdp.KeyboardScancode)
	c.focus()
	c.checkPointerDisconnect(func() { c.send(MsgCursor, EncodeCursorShape(1, 0, 0, 16, 16, opaqueShape(16, 16))) })
}

// halfClearShape returns a 16×16 pointer shape whose left half is white
// with alpha 0, as a 32-bit pixel with the AND bit set decodes, and whose
// right half is opaque red.
func halfClearShape() []byte {
	rgba := make([]byte, 0, 16*16*4)
	for range 16 {
		for x := range 16 {
			if x < 8 {
				rgba = append(rgba, 0xFF, 0xFF, 0xFF, 0)
			} else {
				rgba = append(rgba, 0xFF, 0, 0, 0xFF)
			}
		}
	}
	return rgba
}

// checkPointerPixels puts the pointer at (100, 100) in a window of the
// given size, gives the viewer a half-clear shape with send, and checks
// the drawn pointer: its clear half leaves the black background showing
// and its other half is red.
func (c *windowChild) checkPointerPixels(size image.Point, send func(shape []byte)) {
	c.t.Helper()
	c.run("mousemove", "--window", c.window, "100", "100")
	send(EncodeCursorShape(1, 0, 0, 16, 16, halfClearShape()))
	c.waitPixels(size, []pixelWant{{104, 104, black}, {112, 104, color.NRGBA{0xFF, 0, 0, 0xFF}}})
}

// TestSessionPointerPixelsWindow checks the pixels the single-window
// viewer draws for a pointer shape with clear pixels. It runs only
// through scripts/gui-window-test.sh.
func TestSessionPointerPixelsWindow(t *testing.T) {
	requireWindowTest(t)
	c := startTestProcess(t, windowSessionEnv+"=1")
	c.window = c.findWindow(`^gopher-rdp$`)
	if _, err := c.poll(msgSessionReady); err != nil {
		c.t.Fatal(err)
	}
	c.focus()
	c.checkPointerPixels(image.Pt(sessionTestW, sessionTestH), func(shape []byte) { c.send(msgSessionPointer, shape) })
	c.disconnect(false)
}

// TestChildPointerPixelsWindow checks the same in a multi-monitor child
// window. It runs only through scripts/gui-window-test.sh.
func TestChildPointerPixelsWindow(t *testing.T) {
	requireWindowTest(t)
	c := startWindowChild(t, false, rdp.KeyboardScancode)
	c.focus()
	c.checkPointerPixels(image.Pt(windowW, windowH), func(shape []byte) { c.send(MsgCursor, shape) })
	c.disconnect(false)
}
