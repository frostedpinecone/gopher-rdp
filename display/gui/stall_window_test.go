//go:build gui

package gui

import (
	"encoding/json"
	"image"
	"image/color"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// stallRed is the picture's colour in the stall tests: grey shows on it.
var stallRed = color.NRGBA{0xFF, 0, 0, 0xFF}

// checkStall expects a red picture of the given size, tells the window
// that its connection stalled and that it answers again, and checks what
// the window shows each time: the picture in grey under the notice, then
// in red without it. It saves the stalled window's picture under name if
// a directory for screenshots is set.
func (c *windowChild) checkStall(name string, size image.Point, stall func(stalled bool)) {
	c.t.Helper()
	faces, err := newFormFaces(1)
	if err != nil {
		c.t.Fatal(err)
	}
	notice := renderStallNotice(faces.text, 1).Bounds()
	at := stallNoticeAt(size.X, notice.Dx(), 1)
	mid := at.Y + notice.Dy()/2
	mark, panel, edge := image.Pt(at.X+1, mid), image.Pt(at.X+11, mid), image.Pt(at.X+notice.Dx()-1, mid)
	corner := image.Pt(5, size.Y-5)
	red := []pixelWant{{mark.X, mark.Y, stallRed}, {panel.X, panel.Y, stallRed}, {edge.X, edge.Y, stallRed},
		{corner.X, corner.Y, stallRed}}
	c.waitPixels(size, red)

	stall(true)
	c.waitPixels(size, []pixelWant{{mark.X, mark.Y, opaque(formAccent)}, {panel.X, panel.Y, opaque(formPanel)},
		{edge.X, edge.Y, opaque(formBorder)}})
	c.waitGrey(corner)
	c.waitGrey(image.Pt(size.X-5, 5))
	c.saveScreenshot(name)

	stall(false)
	c.waitPixels(size, red)
}

// opaque returns an opaque colour as the window tests compare pixels.
func opaque(c color.RGBA) color.NRGBA {
	return color.NRGBA{c.R, c.G, c.B, 0xFF}
}

// waitGrey captures the window until the pixel at p is the grey of
// stallRed, its luma within the rounding of the graphics card.
func (c *windowChild) waitGrey(p image.Point) {
	c.t.Helper()
	deadline := time.Now().Add(msgTimeout)
	for {
		got, ok := color.NRGBAModel.Convert(c.capture().At(p.X, p.Y)).(color.NRGBA)
		if ok && got.R == got.G && got.G == got.B && got.R > 60 && got.R < 95 {
			return
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("%v is %v, want the grey of red", p, got)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestSessionStallWindow checks the grey picture and the notice in the
// single-window viewer. It runs only through scripts/gui-window-test.sh.
func TestSessionStallWindow(t *testing.T) {
	requireWindowTest(t)
	c := startTestProcess(t, windowSessionEnv+"=1")
	c.window = c.findWindow(`^gopher-rdp$`)
	if _, err := c.poll(msgSessionReady); err != nil {
		c.t.Fatal(err)
	}
	c.focus()
	c.send(msgSessionFill, []byte{stallRed.R, stallRed.G, stallRed.B})
	c.checkStall("stall-session", image.Pt(sessionTestW, sessionTestH), func(stalled bool) {
		c.send(msgSessionStall, stallPayload(stalled))
	})
	c.disconnect(false)
}

// TestChildStallWindow checks the same in a multi-monitor child window,
// which the broker tells with a MsgStall. A later word about the
// connection's dialog, here that none shows, ends a stall too: it can
// arrive before the stall's own end. It runs only through
// scripts/gui-window-test.sh.
func TestChildStallWindow(t *testing.T) {
	requireWindowTest(t)
	c := startWindowChild(t, false, rdp.KeyboardScancode)
	c.focus()
	c.sendBitmap(0, 0, windowW, windowH, solid(windowW, windowH, stallRed))
	c.checkStall("stall-child", image.Pt(windowW, windowH), func(stalled bool) { c.send(MsgStall, stallPayload(stalled)) })
	corner := image.Pt(5, windowH-5)
	c.send(MsgStall, stallPayload(true))
	c.waitGrey(corner)
	state, err := json.Marshal(dialogState{})
	if err != nil {
		t.Fatal(err)
	}
	c.send(MsgDialog, state)
	c.waitPixels(image.Pt(windowW, windowH), []pixelWant{{corner.X, corner.Y, stallRed}})
	c.disconnect(false)
}
