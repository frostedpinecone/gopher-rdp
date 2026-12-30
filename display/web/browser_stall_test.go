//go:build linux

package web

import (
	"bytes"
	"testing"
)

// stallLook is how the page shows a stall.
type stallLook struct {
	Filter, Notice, Display, Pointer, Focus string
}

// lookAtStall reads the canvas's filter, the notice and the focus.
func lookAtStall(page *browserPage) (look stallLook) {
	page.t.Helper()
	page.eval(`(function(c, n) {
		return {filter: getComputedStyle(c).filter, notice: n.textContent, display: getComputedStyle(n).display,
			pointer: getComputedStyle(n).pointerEvents, focus: document.activeElement.id || document.activeElement.tagName};
	})(document.getElementById("screen"), document.getElementById("stall-notice"))`, &look)
	return look
}

// TestPageStall turns the picture grey under a notice while the server's
// computer does not answer. The notice takes neither focus nor pointer
// and input goes on. The picture comes back with the answer, with a
// reconnect, with a session's end that offers Retry and when the viewer
// goes away. With GOPHER_RDP_SCREENSHOTS naming a directory it saves a
// picture of the stalled page there.
func TestPageStall(t *testing.T) {
	page := openBrowser(t, "--disable-background-networking", "--disable-component-update")
	v := serveViewerPage(t)
	left, top := openViewer(t, page, v, "scancode")
	page.mouse("mouseMoved", left+40, top+30, false)
	v.expectInput(page, "the first move", []byte{8, 0}, []byte{2, 40, 0, 30, 0, 0, 8})
	const grey, plain = `getComputedStyle(document.getElementById("screen")).filter === "grayscale(1)"`,
		`getComputedStyle(document.getElementById("screen")).filter === "none"`
	before := lookAtStall(page)
	if before.Filter != "none" || before.Notice != "" || before.Display != "none" {
		t.Fatalf("before a stall the page shows %+v", before)
	}

	// A red picture shows the grey in the saved screenshot.
	v.out <- append([]byte{wsMsgBitmap, 0, 0, 0, 0, 0x40, 1, 0xF0, 0}, bytes.Repeat([]byte{0xFF, 0, 0, 0xFF}, 320*240)...)
	v.out <- []byte{wsMsgStall, 1}
	waitFor(t, page, grey)
	page.saveScreenshot("stall")
	during := lookAtStall(page)
	if during.Notice != "The remote computer is not responding…" || during.Display == "none" {
		t.Errorf("during a stall the notice reads %q with display %q", during.Notice, during.Display)
	}
	if during.Pointer != "none" || during.Focus != before.Focus {
		t.Errorf("the notice takes the pointer (%q) or the focus (%q, before %q)", during.Pointer, during.Focus, before.Focus)
	}
	page.mouse("mouseMoved", left+50, top+60, false)
	v.expectInput(page, "a move during the stall", []byte{2, 50, 0, 60, 0, 0, 8})

	v.out <- []byte{wsMsgStall, 0}
	waitFor(t, page, plain)
	if after := lookAtStall(page); after.Notice != "" || after.Display != "none" {
		t.Errorf("after the answer the notice reads %q with display %q", after.Notice, after.Display)
	}

	v.out <- []byte{wsMsgStall, 1}
	waitFor(t, page, grey)
	// The reconnect can tell of the lost connection before the stall's
	// own end arrives.
	v.out <- []byte{wsMsgStatus, statusReconnecting}
	waitFor(t, page, plain)
	v.out <- []byte{wsMsgStatus, statusConnecting}
	waitFor(t, page, `document.getElementById("overlay-title").textContent === "Connecting"`)
	v.out <- []byte{wsMsgStatus, statusConnected}
	waitFor(t, page, `document.getElementById("overlay").classList.contains("hidden")`)

	// An end that offers Retry keeps the socket open.
	v.out <- []byte{wsMsgStall, 1}
	waitFor(t, page, grey)
	offer := ending(nil)
	offer.Retry = true
	v.out <- offer.message()
	waitFor(t, page, plain)
	if ended := lookAtStall(page); ended.Notice != "" {
		t.Errorf("after the session's end the notice reads %q", ended.Notice)
	}
	v.out <- []byte{wsMsgStatus, statusConnected}
	waitFor(t, page, `document.getElementById("overlay").classList.contains("hidden")`)

	v.out <- []byte{wsMsgStall, 1}
	waitFor(t, page, grey)
	v.out <- nil // the viewer goes away
	waitFor(t, page, plain)
	if gone := lookAtStall(page); gone.Notice != "" {
		t.Errorf("after the viewer went away the notice reads %q", gone.Notice)
	}
}
