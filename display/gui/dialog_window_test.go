//go:build gui

package gui

import (
	"fmt"
	"image"
	"image/color"
	"testing"
	"time"
)

// dimmedWhite is white under [dialogDim], which leaves 95 of 255.
var dimmedWhite = color.NRGBA{95, 95, 95, 0xFF}

// TestSessionDialogWindow ends the session of a single-window viewer
// whose screen shows white, as a server logoff does. The window must
// stay open and show the session's last frame dimmed, with the ended
// dialog over it. Keys and a click away from OK then reach neither the
// dialog's OK nor the session, and a click on OK, Enter, Space or Escape
// closes the window. It runs only through scripts/gui-window-test.sh,
// which provides a private Xvfb display.
func TestSessionDialogWindow(t *testing.T) {
	requireWindowTest(t)
	l := testDialogLayout(t)
	for _, tc := range []struct {
		name  string
		close func(c *windowChild)
	}{
		{"click OK", func(c *windowChild) { c.clickAt(center(l.buttons[0].Add(l.panel.Min))) }},
		{"Enter", func(c *windowChild) { c.tapKey("Return") }},
		{"Space", func(c *windowChild) { c.tapKey("space") }},
		{"Escape", func(c *windowChild) { c.tapKey("Escape") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := startTestProcess(t, windowSessionEnv+"=1")
			c.window = c.findWindow(`^gopher-rdp$`)
			if _, err := c.poll(msgSessionReady); err != nil {
				c.t.Fatal(err)
			}
			c.focus()
			c.expect(msgSessionLocks, []byte{0x00})
			// Keys reach the session before it ends. The key stays down
			// until its press arrives: a quick first tap can be lost
			// (roadmap #17).
			c.run("keydown", "a")
			c.expect(msgSessionKey, le16(0x1E, 0))
			c.run("keyup", "a")
			c.expect(msgSessionKey, le16(0x1E, 0x8000))
			c.send(msgSessionFill, nil)
			c.waitPixels(image.Pt(sessionTestW, sessionTestH), []pixelWant{{5, 5, white}})
			c.send(msgSessionEnd, nil)
			c.waitNearPixels(image.Pt(sessionTestW, sessionTestH), []pixelWant{
				{5, 5, dimmedWhite},
				{l.panel.Min.X + l.panel.Dx()/2, l.panel.Min.Y + 2, color.NRGBA(formPanel)},
				{l.panel.Min.X + 1, l.panel.Min.Y + l.panel.Dy()/2, color.NRGBA(formError)},
			}, 2)
			time.Sleep(dialogKeyGrace)
			c.drain()
			c.tapKey("a")
			c.tapKey("Tab")
			c.clickAt(image.Pt(5, 5))
			if _, err := c.xdotool("getwindowname", c.window); err != nil {
				c.t.Fatalf("the window closed before its OK: %v", err)
			}
			tc.close(c)
			c.expectQuietExit()
		})
	}
}

// testDialogLayout returns the layout of the ended dialog that a server
// logoff leaves in the session test's window, at scale 1.
func testDialogLayout(t *testing.T) dialogLayout {
	t.Helper()
	var d sessionDialog
	d.ended(errTestLogoff, time.Now())
	content, _ := d.content(time.Now())
	faces, err := newFormFaces(1)
	if err != nil {
		t.Fatal(err)
	}
	return layoutDialog(&content, faces, image.Pt(sessionTestW, sessionTestH), 1)
}

// waitNearPixels captures the window until it has the given size and
// each wanted colour, give or take tolerance in each channel, and fails
// the test if that does not happen in time.
func (c *windowChild) waitNearPixels(size image.Point, wants []pixelWant, tolerance int) {
	c.t.Helper()
	deadline := time.Now().Add(msgTimeout)
	for {
		img := c.capture()
		bad := []string{fmt.Sprintf("window is %v, want %v", img.Bounds().Size(), size)}
		if img.Bounds().Size() == size {
			bad = nearMismatches(img, wants, tolerance)
		}
		if len(bad) == 0 {
			return
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("window pixels: %v", bad)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// nearMismatches describes the wanted pixels whose colour differs by
// more than tolerance in a channel.
func nearMismatches(img image.Image, wants []pixelWant, tolerance int) []string {
	var bad []string
	for _, w := range wants {
		got, ok := color.NRGBAModel.Convert(img.At(w.x, w.y)).(color.NRGBA)
		far := func(a, b uint8) bool { return max(int(a)-int(b), int(b)-int(a)) > tolerance }
		if !ok || far(got.R, w.c.R) || far(got.G, w.c.G) || far(got.B, w.c.B) || got.A != w.c.A {
			bad = append(bad, fmt.Sprintf("(%d,%d) is %v, want %v", w.x, w.y, got, w.c))
		}
	}
	return bad
}

// expectQuietExit waits for the child to exit successfully and fails if
// it sends any message first: a key, a click, a lock key or a resize
// would each reach the session.
func (c *windowChild) expectQuietExit() {
	c.t.Helper()
	timer := time.NewTimer(msgTimeout)
	defer timer.Stop()
	for {
		select {
		case m, open := <-c.messages:
			if !open {
				c.waited = true
				if err := c.cmd.Wait(); err != nil {
					c.t.Fatalf("child exit: %v", err)
				}
				return
			}
			c.t.Fatalf("the child sent message %d %x after its session ended", m.kind, m.payload)
		case <-timer.C:
			c.t.Fatalf("child still running after %v", msgTimeout)
		}
	}
}
