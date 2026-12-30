//go:build linux

package web

import (
	"fmt"
	"log/slog"
	"os"
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/wintest"
)

// The TestWindowsPage tests open the viewer page in headless Chromium
// through the web viewer's handler, which signs in to the Windows machine
// of scripts/windows-vm.sh as the CLI's does, and check what Windows made
// of the input the page sends. They need GOPHER_RDP_BROWSER and
// GOPHER_RDP_WINDOWS, as `just test-windows` sets them.

// windowsPage is the viewer page connected to the Windows machine.
type windowsPage struct {
	*sessionPage
	s *wintest.Server
}

// openWindowsPage serves the web viewer for s in a keyboard mode, opens
// it in page, and waits until the session runs and the page shows it.
func openWindowsPage(t *testing.T, s *wintest.Server, page *browserPage, mode rdp.KeyboardMode) *windowsPage {
	t.Helper()
	opts := &rdp.Options{Host: s.Host, Port: s.Port, Username: s.User, Password: s.Password, RequireNLA: true,
		Depth: 32, Clipboard: true, NoDPR: true, KeyboardMode: mode,
		Logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))}
	p := &windowsPage{sessionPage: openSessionPage(t, opts, page), s: s}
	s.WaitSession()
	p.shown()
	return p
}

// events opens the event window with a keyboard layout and clicks it at
// (200, 150), which gives it the keyboard.
func (p *windowsPage) events(layout string) {
	p.t.Helper()
	p.s.StartEvents(layout)
	p.s.FocusEvents(func() {
		p.mouseAt("mouseMoved", 200, 150, "none", 0)
		p.mouseAt("mousePressed", 200, 150, "left", 1)
		p.mouseAt("mouseReleased", 200, 150, "left", 0)
	})
}

// expectLocks waits until Caps Lock and Num Lock are on or off in the
// session, as a new process there reads them.
func (p *windowsPage) expectLocks(caps, num bool) {
	p.t.Helper()
	want := fmt.Sprintf("%v %v", caps, num)
	wintest.Eventually(p.t, func() string {
		if got := p.s.Locks(); got != want {
			return "Caps Lock and Num Lock are " + got + " in the session, want " + want
		}
		return ""
	})
}

// TestWindowsPage checks the page in scancode mode against Windows: the
// local Caps Lock and Num Lock reach the session with the first input,
// so the numpad types a digit and A a capital; Caps Lock and Num Lock
// pressed in the page go as keys; the ISO key and AltGr type <, > and |
// with the Slovenian layout; Ctrl+Pause arrives as Ctrl+Break; a drag
// holds the button until its end; and turns of the wheel by one click
// and by several, also sideways, and the back and forward buttons
// arrive as such.
func TestWindowsPage(t *testing.T) {
	page := openBrowser(t)
	s := wintest.Start(t)
	p := openWindowsPage(t, s, page, rdp.KeyboardScancode)
	// The page sends the lock keys with its first input event, here the
	// click that gives the event window the keyboard.
	page.eval(`window.testLocks = {NumLock: true, CapsLock: true};
		KeyboardEvent.prototype.getModifierState = MouseEvent.prototype.getModifierState =
			function(k) { return !!window.testLocks[k]; }`, nil)
	p.events("en-US")
	p.keys("down Numpad1 1 97", "up Numpad1 1 97", "down KeyA A 65", "up KeyA A 65")
	s.ExpectEvents("key NumPad1", "char 49", "key A", "char 65")
	p.expectLocks(true, true)
	// Caps Lock and Num Lock pressed in the page go as keys.
	page.eval(`window.testLocks = {}`, nil)
	s.ClearEvents()
	p.keys("down CapsLock CapsLock 20", "up CapsLock CapsLock 20", "down NumLock NumLock 144", "up NumLock NumLock 144")
	s.ExpectEvents("key Capital", "key NumLock")
	p.expectLocks(false, false)

	p.events("sl-SI")
	p.keys("down IntlBackslash < 226", "up IntlBackslash < 226",
		"down ShiftLeft Shift 16 8", "down IntlBackslash > 226 8", "up IntlBackslash > 226 8", "up ShiftLeft Shift 16",
		"down AltRight AltGraph 18", "down KeyW | 87", "up KeyW | 87", "up AltRight AltGraph 18")
	s.ExpectEvents("key OemBackslash", "char 60", "key ShiftKey", "key OemBackslash", "char 62",
		"key ControlKey", "key Menu", "key W", "char 124")

	s.ClearEvents()
	p.keys("down ControlLeft Control 17 2", "down Pause Pause 19 2", "up Pause Pause 19 2", "up ControlLeft Control 17")
	// Windows makes Ctrl+Break the key Cancel and the character Ctrl+C types.
	s.ExpectEvents("key ControlKey", "key Cancel", "char 3")

	s.ClearEvents()
	p.mouseAt("mousePressed", 60, 60, "left", 1)
	p.mouseAt("mouseMoved", 120, 90, "left", 1)
	p.mouseAt("mouseMoved", 180, 120, "left", 1)
	p.mouseAt("mouseReleased", 180, 120, "left", 0)
	s.ExpectEvents("button Left 60 60", "release Left 180 120")

	// The page counts 100 pixels as a click, and Windows 120 units of
	// rotation, positive up and to the right.
	for _, turn := range []struct {
		deltaX, deltaY float64
		kind           string
		rotation       int
	}{{0, -100, "wheel", 120}, {0, 500, "wheel", -600}, {-100, 0, "hwheel", -120}, {300, 0, "hwheel", 360}} {
		s.ClearEvents()
		p.wheel(180, 120, turn.deltaX, turn.deltaY)
		s.ExpectTurn(turn.kind, turn.rotation)
	}

	s.ClearEvents()
	for _, b := range []struct {
		name    string
		buttons int
	}{{"back", 8}, {"forward", 16}} {
		p.mouseAt("mousePressed", 180, 120, b.name, b.buttons)
		p.mouseAt("mouseReleased", 180, 120, b.name, 0)
	}
	s.ExpectEvents("button XButton1 180 120", "release XButton1 180 120",
		"button XButton2 180 120", "release XButton2 180 120")

	s.ClearEvents()
	p.overlapSideButtons(180, 120)
	s.ExpectEvents("button XButton1 180 120", "button XButton2 180 120",
		"release XButton1 180 120", "release XButton2 180 120")
}

// TestWindowsPageHistory checks that Back and Forward navigate Explorer
// while the browser remains on the viewer.
func TestWindowsPageHistory(t *testing.T) {
	s := wintest.Start(t)
	page := openBrowser(t, "--disable-background-networking", "--disable-component-update")
	resizePage{browserPage: page}.window(1024, 768, 1)
	p := openWindowsPage(t, s, page, rdp.KeyboardScancode)
	page.watchHistory()
	click := func(name string, mask int) {
		p.mouseAt("mouseMoved", 530, 330, "none", 0)
		p.mouseAt("mousePressed", 530, 330, name, mask)
		p.mouseAt("mouseReleased", 530, 330, name, 0)
	}
	s.CheckExplorerHistory(func() { click("left", 1) }, func() { click("back", 8) }, func() { click("forward", 16) })
	page.expectNoNavigation()
}

// TestWindowsPageUnicode checks the page in Unicode mode against Windows:
// @, also typed with AltGr, é, a character of a Japanese input method and
// an emoji arrive as those characters, the emoji as its two UTF-16 units,
// each from a key Windows calls Packet; Ctrl+C arrives as keys; and
// inserted text as its characters.
func TestWindowsPageUnicode(t *testing.T) {
	page := openBrowser(t)
	s := wintest.Start(t)
	p := openWindowsPage(t, s, page, rdp.KeyboardUnicode)
	p.events("en-US")
	p.keys("down Digit2 @ 50", "up Digit2 @ 50")
	s.ExpectEvents("key Packet", "char 64")

	s.ClearEvents()
	p.keys("down ControlLeft Control 17 2", "down KeyC c 67 2", "up KeyC c 67 2", "up ControlLeft Control 17")
	s.ExpectEvents("key ControlKey", "key C", "char 3")

	// AltGr+V types @ on the Slovenian layout. The page keeps AltGr's Right
	// Alt from the session: Windows gives a program no character for a key
	// pressed with Alt.
	s.ClearEvents()
	p.keys("down AltRight AltGraph 18", "down KeyV @ 86", "up KeyV @ 86", "up AltRight AltGraph 18")
	s.ExpectEvents("key Packet", "char 64")

	s.ClearEvents()
	page.call("Input.insertText", map[string]any{"text": "é日😀"})
	s.ExpectEvents("key Packet", "char 233", "key Packet", "char 26085",
		"key Packet", "char 55357", "key Packet", "char 56832")
}

// TestWindowsPageClipboard checks the page's clipboard against Windows:
// each of 20 pastes puts the pasted text on the session's clipboard by
// the time V has arrived, and text copied in the session reaches the
// browser's clipboard. No copy in the session survives a new viewer:
// every client starts the clipboard channel with its format list, empty
// while nothing is copied, and Windows empties the session's clipboard
// for it.
func TestWindowsPageClipboard(t *testing.T) {
	page := openBrowser(t)
	s := wintest.Start(t)
	p := openWindowsPage(t, s, page, rdp.KeyboardScancode)
	p.events("en-US")
	for i := range 20 {
		text := fmt.Sprintf("paste %d, žabe", i)
		s.ClearEvents()
		// The page leaves Ctrl+V's V to the paste event, which carries the
		// text: CDP's V would also run Chromium's own paste, with an
		// empty clipboard, so the test sends only the event.
		p.keys("down ControlLeft Control 17 2")
		page.eval(fmt.Sprintf(`(function(){
			var dt = new DataTransfer();
			dt.setData("text/plain", %q);
			document.dispatchEvent(new ClipboardEvent("paste", {clipboardData: dt, cancelable: true}));
		})()`, text), nil)
		p.keys("up KeyV v 86 2", "up ControlLeft Control 17")
		s.ExpectEvents("key ControlKey", "key V", "char 22")
		if got, err := s.Clipboard(); err != nil || got != text {
			t.Fatalf("paste %d: after V the session's clipboard held %q (%v), want %q", i, got, err, text)
		}
	}

	s.Copy("from Windows, čebela")
	waitFor(t, page, fmt.Sprintf("window.testClipWrites.includes(%q)", "from Windows, čebela"))
}
