//go:build linux

package web

import (
	"slices"
	"testing"
)

// TestPageEarlyInput runs at the end of the page's setup, before the
// WebSocket can open. Even input sent straight to the covered canvas
// must leave the first real event's lock sync intact.
func TestPageEarlyInput(t *testing.T) {
	page := openBrowser(t, "--disable-background-networking", "--disable-component-update")
	v := serveViewerPage(t)
	page.call("Page.enable", nil)
	page.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `
		window.inputErrors = [];
		addEventListener("error", e => inputErrors.push(e.message));
		window.WebSocket = class extends WebSocket {
			constructor(...args) {
				super(...args);
				queueMicrotask(() => {
					const canvas = document.getElementById("screen");
					document.dispatchEvent(new KeyboardEvent("keydown", {code: "ShiftLeft", key: "Shift", cancelable: true}));
					canvas.dispatchEvent(new PointerEvent("pointermove", {pointerId: 1}));
					canvas.dispatchEvent(new WheelEvent("wheel", {deltaY: -100, cancelable: true}));
					window.earlyInput = this.readyState === WebSocket.CONNECTING;
				});
			}
		};`})
	left, top := openViewer(t, page, v, "scancode")
	var early bool
	page.eval("window.earlyInput", &early)
	if !early {
		t.Fatal("input did not run before the socket opened")
	}
	var failures []string
	page.eval("window.inputErrors", &failures)
	if len(failures) != 0 {
		t.Errorf("exceptions while connecting: %v", failures)
	}
	page.mouse("mouseMoved", left+40, top+30, false)
	page.key("keyUp", "ShiftLeft", "Shift", 16)
	v.expectInput(page, "first active move", []byte{8, 0}, []byte{2, 40, 0, 30, 0, 0, 8})
}

// startRecovery holds back the one-second dialog so input can land
// after the loss and before the first attempt, also on a slow machine.
func (v *viewerSocket) startRecovery(page *browserPage) {
	page.t.Helper()
	page.eval(`window.waitingForAttempt = false;
		(function(timer) {
			window.setTimeout = function(f, ms, ...args) {
				if (ms === 1000) {
					window.waitingForAttempt = true;
					window.setTimeout = timer;
					ms = 60000;
				}
				return timer(f, ms, ...args);
			};
		})(window.setTimeout)`, nil)
	v.out <- []byte{wsMsgStatus, statusReconnecting}
	waitFor(page.t, page, `window.waitingForAttempt && document.getElementById("overlay").classList.contains("hidden")`)
}

// resumeInput runs through a visible attempt to synchronize the test
// with the page on both sides of the connected status.
func (v *viewerSocket) resumeInput(page *browserPage) {
	page.t.Helper()
	v.out <- jsonMessage(attemptStatus{Number: 1, Delay: 60000}, wsMsgStatus, statusAttempt)
	waitFor(page.t, page, `document.activeElement.id === "dialog"`)
	v.out <- []byte{wsMsgStatus, statusConnected}
	waitFor(page.t, page, `document.getElementById("overlay").classList.contains("hidden")`)
}

// TestPageReconnectKeys keeps Shift through a reconnect, releases Ctrl
// and starts B during it. A repeat cannot turn B into a new press.
func TestPageReconnectKeys(t *testing.T) {
	page := openBrowser(t, "--disable-background-networking", "--disable-component-update")
	v := serveViewerPage(t)
	openViewer(t, page, v, "scancode")
	locks, shift := []byte{8, 0}, []byte{1, 0x2a, 0, 0, 0}
	page.keys("down ShiftLeft Shift 16 8", "down ControlLeft Control 17 10")
	v.expectInput(page, "before loss", locks, shift, []byte{1, 0x1d, 0, 0, 0})
	v.startRecovery(page)
	page.keys("up ControlLeft Control 17 8", "down KeyB B 66 8")
	v.resumeInput(page)
	page.call("Input.dispatchKeyEvent", map[string]any{
		"type": "rawKeyDown", "code": "KeyB", "key": "B", "windowsVirtualKeyCode": 66, "modifiers": 8, "autoRepeat": true,
	})
	page.keys("up KeyB B 66 8", "down KeyC C 67 8", "up KeyC C 67 8", "up ShiftLeft Shift 16")
	page.keys("down KeyB b 66", "up KeyB b 66")
	v.expectInput(page, "restored Shift and fresh C and B", locks, shift, []byte{1, 0x2e, 0, 0, 0},
		[]byte{1, 0x2e, 0, 0, 0x80}, []byte{1, 0x2a, 0, 0, 0x80}, []byte{1, 0x30, 0, 0, 0}, []byte{1, 0x30, 0, 0, 0x80})
}

// TestPageReconnectButtons keeps a left drag alive but releases Back
// and adds Forward during recovery. The captured pointer keeps sending
// the full mask, including Forward until its release.
func TestPageReconnectButtons(t *testing.T) {
	page := openBrowser(t, "--disable-background-networking", "--disable-component-update")
	v := serveViewerPage(t)
	left, top := openViewer(t, page, v, "scancode")
	page.watchHistory()
	page.pointer("mousePressed", left+40, top+30, "left", 1)
	page.pointer("mousePressed", left+40, top+30, "back", 9)
	before := []buttonChange{{2, 40, 30, 0x9000}, {10, 40, 30, 0x8001}}
	if got := buttonChanges(t, v.inputBeforeF9(t, page)); !slices.Equal(got, before) {
		t.Fatalf("before loss: got %#x, want %#x", got, before)
	}
	v.startRecovery(page)
	page.pointer("mouseReleased", left+50, top+40, "back", 1)
	page.pointer("mousePressed", left+50, top+40, "forward", 17)
	v.resumeInput(page)
	page.pointer("mouseMoved", left+60, top+50, "left", 17)
	v.expectInput(page, "restored left drag", []byte{8, 0}, []byte{2, 40, 0, 30, 0, 0, 0x90}, []byte{2, 60, 0, 50, 0, 0, 8})
	page.pointer("mouseReleased", left+60, top+50, "forward", 1)
	page.pointer("mousePressed", left+60, top+50, "forward", 17)
	page.pointer("mouseReleased", left+60, top+50, "left", 16)
	page.pointer("mouseReleased", left+60, top+50, "forward", 0)
	after := []buttonChange{{10, 60, 50, 0x8002}, {2, 60, 50, 0x1000}, {10, 60, 50, 2}}
	if got := buttonChanges(t, v.inputBeforeF9(t, page)); !slices.Equal(got, after) {
		t.Errorf("fresh Forward: got %#x, want %#x", got, after)
	}
	page.expectNoNavigation()
}

// TestPageReconnectRelease releases an existing press either during
// the loss or as the first event back. A lock sync must not press the
// key or button that just came up.
func TestPageReconnectRelease(t *testing.T) {
	page := openBrowser(t, "--disable-background-networking", "--disable-component-update")
	v := serveViewerPage(t)
	left, top := openViewer(t, page, v, "scancode")
	page.mouse("mouseMoved", left+40, top+30, false)
	locks := []byte{8, 0}
	v.expectInput(page, "initial move", locks, []byte{2, 40, 0, 30, 0, 0, 8})
	for _, first := range []string{"Shift", "Back", "blur"} {
		page.key("rawKeyDown", "ShiftLeft", "Shift", 16)
		page.pointer("mousePressed", left+40, top+30, "back", 8)
		v.expectInput(page, "before "+first, []byte{1, 0x2a, 0, 0, 0}, []byte{10, 40, 0, 30, 0, 1, 0x80})
		v.startRecovery(page)
		switch first {
		case "Shift":
			page.pointer("mouseReleased", left+40, top+30, "back", 0)
			v.resumeInput(page)
			page.key("keyUp", "ShiftLeft", "Shift", 16)
		case "Back":
			page.key("keyUp", "ShiftLeft", "Shift", 16)
			v.resumeInput(page)
			page.pointer("mouseReleased", left+40, top+30, "back", 0)
		case "blur":
			page.eval(`window.dispatchEvent(new Event("blur"))`, nil)
			v.resumeInput(page)
			page.key("keyUp", "ShiftLeft", "Shift", 16)
			page.pointer("mouseReleased", left+40, top+30, "back", 0)
		}
		v.expectInput(page, "released on "+first, locks)
	}
}

// TestPageReconnectHistory checks both the uncovered desktop and
// the dialog while a reconnect is pending. Neither is browser history.
func TestPageReconnectHistory(t *testing.T) {
	page := openBrowser(t, "--disable-background-networking", "--disable-component-update")
	v := serveViewerPage(t)
	left, top := openViewer(t, page, v, "scancode")
	page.watchHistory()
	v.startRecovery(page)
	page.pointer("mousePressed", left+40, top+30, "back", 8)
	page.pointer("mouseReleased", left+40, top+30, "back", 0)
	page.expectNoNavigation()
	v.out <- jsonMessage(attemptStatus{Number: 1, Delay: 60000}, wsMsgStatus, statusAttempt)
	waitFor(t, page, `document.activeElement.id === "dialog"`)
	page.pointer("mousePressed", left+40, top+30, "forward", 16)
	page.pointer("mouseReleased", left+40, top+30, "forward", 0)
	page.expectNoNavigation()
	v.out <- []byte{wsMsgStatus, statusConnected}
	waitFor(t, page, `document.getElementById("overlay").classList.contains("hidden")`)
	v.expectInput(page, "side clicks during recovery", []byte{8, 0})
}

// TestPageReconnectText checks input paths that have no corresponding
// key press. Only the live paste may update the shared text cache.
func TestPageReconnectText(t *testing.T) {
	page := openBrowser(t, "--disable-background-networking", "--disable-component-update")
	v := serveViewerPage(t)
	openViewer(t, page, v, "unicode")
	v.expectInput(page, "initial locks", []byte{8, 0})
	const events = `(function() {
		const field = document.getElementById("text-input");
		field.dispatchEvent(new CompositionEvent("compositionend", {data: "a"}));
		field.dispatchEvent(new InputEvent("input", {inputType: "insertText", data: "b"}));
		const data = new DataTransfer();
		data.setData("text/plain", "x");
		document.dispatchEvent(new ClipboardEvent("paste", {clipboardData: data, cancelable: true}));
		return true;
	})()`
	v.startRecovery(page)
	var sent bool
	page.eval(events, &sent)
	if !sent {
		t.Fatal("could not dispatch text and paste")
	}
	page.eval(`document.getElementById("screen").dispatchEvent(new WheelEvent("wheel", {deltaY: -75, cancelable: true}))`, nil)
	v.resumeInput(page)
	page.eval(`document.getElementById("screen").dispatchEvent(new WheelEvent("wheel", {deltaY: -25, cancelable: true}))`, nil)
	v.expectInput(page, "discarded text, paste and partial wheel step", []byte{8, 0})
	page.keys("down ControlLeft Control 17 2")
	page.eval(events, nil)
	page.keys("up KeyV v 86 2", "up ControlLeft Control 17")
	v.expectInput(page, "live text and paste", []byte{1, 0x1d, 0, 0, 0},
		[]byte{6, 'a', 0, 0, 0}, []byte{6, 'a', 0, 0, 0x80}, []byte{6, 'b', 0, 0, 0}, []byte{6, 'b', 0, 0, 0x80},
		[]byte{5, 'x'}, []byte{1, 0x2f, 0, 0, 0}, []byte{1, 0x2f, 0, 0, 0x80}, []byte{1, 0x1d, 0, 0, 0x80})
}
