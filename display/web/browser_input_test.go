//go:build linux

package web

import (
	"bytes"
	"slices"
	"testing"
)

// inputBeforeF9 drains the real socket through a known key pair so tests
// can also detect missing, late and duplicate input without a sleep.
func (v *viewerSocket) inputBeforeF9(t *testing.T, page *browserPage) [][]byte {
	t.Helper()
	page.key("rawKeyDown", "F9", "F9", 120)
	page.key("keyUp", "F9", "F9", 120)
	var messages [][]byte
	for {
		msg := v.next(t, 0x01, 0x02, 0x03, 0x05, 0x06, 0x08, 0x0A)
		if bytes.Equal(msg, []byte{1, 0x43, 0, 0, 0}) {
			if up := v.next(t, 0x01, 0x02, 0x06, 0x08, 0x0A); !bytes.Equal(up, []byte{1, 0x43, 0, 0, 0x80}) {
				t.Fatalf("expected F9 release, got %x", up)
			}
			return messages
		}
		messages = append(messages, msg)
	}
}

// expectInput checks the entire sequence, including any extra releases.
func (v *viewerSocket) expectInput(page *browserPage, when string, want ...[]byte) {
	page.t.Helper()
	if got := v.inputBeforeF9(page.t, page); !slices.EqualFunc(got, want, bytes.Equal) {
		page.t.Errorf("%s: got %x, want %x", when, got, want)
	}
}

// TestPageShortcutRelease changes the modifiers between a letter's
// press and release. A physical key needs one release in either order,
// even when the press came from paste. Unicode text has its own release.
func TestPageShortcutRelease(t *testing.T) {
	page := openBrowser(t, "--disable-background-networking", "--disable-component-update")
	v := serveViewerPage(t)
	openViewer(t, page, v, "unicode")
	v.expectInput(page, "initial locks", []byte{8, 0})

	const ctrl, ctrlUp = "down ControlLeft Control 17 2", "up ControlLeft Control 17"
	const alt, altUp = "down AltLeft Alt 18 1", "up AltLeft Alt 18"
	press := func(sc byte) []byte { return []byte{1, sc, 0, 0, 0} }
	release := func(sc byte) []byte { return []byte{1, sc, 0, 0, 0x80} }
	page.keys(ctrl, "down KeyC c 67 2")
	page.eval(`window.dispatchEvent(new Event("blur"))`, nil)
	page.keys("up KeyC c 67 2", ctrlUp)
	v.expectInput(page, "focus loss", press(0x1d), press(0x2e), release(0x1d), release(0x2e))
	page.keys("down KeyB b 66", ctrl, "up KeyB b 66 2", ctrlUp)
	v.expectInput(page, "Ctrl after B", []byte{6, 'b', 0, 0, 0}, []byte{6, 'b', 0, 0, 0x80}, press(0x1d), release(0x1d))

	page.keys(ctrl, "down KeyC c 67 2", "up KeyC c 67 2", ctrlUp)
	v.expectInput(page, "C first", press(0x1d), press(0x2e), release(0x2e), release(0x1d))
	page.keys(alt, "down KeyC c 67 1", "up KeyC c 67 1", altUp)
	v.expectInput(page, "C before Alt", press(0x38), press(0x2e), release(0x2e), release(0x38))
	page.keys(ctrl, "down KeyC c 67 2", ctrlUp, "up KeyC c 67")
	v.expectInput(page, "Ctrl first", press(0x1d), press(0x2e), release(0x1d), release(0x2e))
	page.keys(alt, "down KeyC c 67 1", altUp, "up KeyC c 67")
	v.expectInput(page, "Alt first", press(0x38), press(0x2e), release(0x38), release(0x2e))

	// A paste supplies V's press without reading the system clipboard.
	const paste = `(function() {
		const data = new DataTransfer();
		data.setData("text/plain", "x");
		document.dispatchEvent(new ClipboardEvent("paste", {clipboardData: data, cancelable: true}));
	})()`
	page.keys(ctrl)
	page.eval(paste, nil)
	page.keys("up KeyV v 86 2", ctrlUp)
	v.expectInput(page, "paste, V first", press(0x1d), []byte{5, 'x'}, press(0x2f), release(0x2f), release(0x1d))
	page.keys(ctrl)
	page.eval(paste, nil)
	page.keys(ctrlUp, "up KeyV v 86")
	v.expectInput(page, "same paste, Ctrl first", press(0x1d), press(0x2f), release(0x1d), release(0x2f))
}

// watchHistory puts the viewer between two entries so either side button
// can navigate locally if it escapes the canvas.
func (page *browserPage) watchHistory() {
	page.t.Helper()
	page.eval(`history.pushState(null, "", "#viewer");
		history.pushState(null, "", "#later");
		history.back()`, nil)
	waitFor(page.t, page, `location.hash === "#viewer"`)
	page.eval(`window.historyMoves = 0;
		addEventListener("popstate", () => window.historyMoves++)`, nil)
}

// expectNoNavigation waits for Chromium to act on the button release.
func (page *browserPage) expectNoNavigation() {
	page.t.Helper()
	page.call("Runtime.evaluate", map[string]any{"expression": "new Promise(r => setTimeout(r, 500))", "awaitPromise": true})
	var stayed bool
	page.eval(`location.hash === "#viewer" && window.historyMoves === 0`, &stayed)
	if !stayed {
		page.t.Fatal("side buttons navigated browser history")
	}
}

// A button change while another button is down is a pointermove in
// Chromium. Check the browser's own sequence, including both release
// orders and side buttons, with the last release outside the canvas.
func TestPageButtonChords(t *testing.T) {
	page := openBrowser(t, "--disable-background-networking", "--disable-component-update")
	v := serveViewerPage(t)
	left, top := openViewer(t, page, v, "scancode")
	page.watchHistory()
	type button struct {
		name string
		mask int
		kind byte
		flag uint16
	}
	primary := button{"left", 1, 2, 0x1000}
	right := button{"right", 2, 2, 0x2000}
	middle := button{"middle", 4, 2, 0x4000}
	back := button{"back", 8, 10, 1}
	forward := button{"forward", 16, 10, 2}
	for _, pair := range [][2]button{{primary, right}, {middle, primary}, {back, forward}, {primary, back}} {
		for _, reverse := range []bool{false, true} {
			a, b := pair[0], pair[1]
			first, last := a, b
			if reverse {
				first, last = b, a
			}
			page.pointer("mousePressed", left+40, top+30, a.name, a.mask)
			page.pointer("mousePressed", left+40, top+30, b.name, a.mask|b.mask)
			// Chromium drops capture if the DevTools move names no button.
			page.pointer("mouseMoved", left+60, top+50, a.name, a.mask|b.mask)
			page.pointer("mouseReleased", left+60, top+50, first.name, last.mask)
			page.pointer("mouseReleased", left+500, top+400, last.name, 0)

			got := buttonChanges(t, v.inputBeforeF9(t, page))
			want := []buttonChange{
				{a.kind, 40, 30, a.flag | 0x8000}, {b.kind, 40, 30, b.flag | 0x8000},
				{first.kind, 60, 50, first.flag}, {last.kind, 319, 239, last.flag},
			}
			if !slices.Equal(got, want) {
				t.Errorf("press %s then %s, release %s first: got %#x, want %#x", a.name, b.name, first.name, got, want)
			}
		}
	}
	page.expectNoNavigation()
}

// buttonChange is a regular or extended mouse press or release on the wire.
type buttonChange struct {
	kind  byte
	x, y  int
	flags uint16
}

// buttonChanges skips lock syncs and plain moves. An unexpected key can
// reveal a local paste triggered by releasing the middle button.
func buttonChanges(t *testing.T, messages [][]byte) []buttonChange {
	t.Helper()
	var changes []buttonChange
	for _, msg := range messages {
		if msg[0] == 0x08 { // lock sync
			continue
		}
		if len(msg) != 7 || msg[0] != 2 && msg[0] != 10 {
			t.Fatalf("unexpected input %x", msg)
		}
		x, y, flags := pointerFlags(msg)
		if msg[0] != 2 || flags != 0x0800 {
			changes = append(changes, buttonChange{msg[0], x, y, flags})
		}
	}
	return changes
}

// TestPageButtonCleanup checks cancellation before the physical
// releases. Later movement with the buttons still down must not restart
// the drag, and capture loss for a different pointer must have no effect.
func TestPageButtonCleanup(t *testing.T) {
	page := openBrowser(t, "--disable-background-networking", "--disable-component-update")
	v := serveViewerPage(t)
	left, top := openViewer(t, page, v, "scancode")
	page.eval(`window.screenCanvas = document.querySelector("canvas");
		screenCanvas.addEventListener("pointerdown", e => window.dragID = e.pointerId);`, nil)
	for _, how := range []string{"pointercancel", "lostpointercapture", "blur"} {
		page.pointer("mousePressed", left+40, top+30, "left", 1)
		page.pointer("mousePressed", left+40, top+30, "forward", 17)
		var captured bool
		page.eval(`screenCanvas.dispatchEvent(new PointerEvent("lostpointercapture", {pointerId: dragID + 1}));
			screenCanvas.hasPointerCapture(dragID)`, &captured)
		if !captured {
			t.Fatal("pointer was never captured")
		}
		down := []buttonChange{{2, 40, 30, 0x9000}, {10, 40, 30, 0x8002}}
		if got := buttonChanges(t, v.inputBeforeF9(t, page)); !slices.Equal(got, down) {
			t.Errorf("%s before interruption: got %#x, want %#x", how, got, down)
		}
		switch how {
		case "blur":
			page.eval(`window.dispatchEvent(new Event("blur"))`, nil)
		case "pointercancel":
			page.eval(`screenCanvas.dispatchEvent(new PointerEvent("pointercancel", {pointerId: dragID}))`, nil)
		case "lostpointercapture":
			page.eval(`screenCanvas.releasePointerCapture(dragID)`, nil)
		}
		// The next pointer event also delivers a pending lostpointercapture.
		page.pointer("mouseMoved", left+60, top+50, "left", 17)
		up := []buttonChange{{2, 40, 30, 0x1000}, {10, 40, 30, 2}}
		if got := buttonChanges(t, v.inputBeforeF9(t, page)); !slices.Equal(got, up) {
			t.Errorf("%s: got %#x, want %#x", how, got, up)
		}
		page.pointer("mouseReleased", left+60, top+50, "forward", 1)
		page.pointer("mouseReleased", left+60, top+50, "left", 0)
		if got := buttonChanges(t, v.inputBeforeF9(t, page)); len(got) != 0 {
			t.Errorf("%s: extra button changes after cleanup: %#x", how, got)
		}
	}
}
