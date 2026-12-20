//go:build linux

package web

import (
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/xrdptest"
)

// The TestXrdpPage tests open the viewer page in headless Chromium through
// the web viewer's handler, which connects to an xrdp container as the
// CLI's does, and check what the session's X server made of the input
// the page sends. They need GOPHER_RDP_BROWSER, GOPHER_RDP_XRDP=1 and the
// image that `just test-xrdp` builds.

// xrdpPage is the viewer page connected to an xrdp container.
type xrdpPage struct {
	*browserPage
	s      *xrdptest.Server
	client *rdp.Client
	// left and top place the canvas in the page, and scale is its CSS
	// pixels per desktop pixel.
	left, top, scale float64
}

// openXrdpPage serves the web viewer for s in a keyboard mode, opens it
// in page, and waits until the session runs and the page shows it. The
// page's clipboard writes go to window.testClipWrites instead of the
// browser's clipboard.
func openXrdpPage(t *testing.T, s *xrdptest.Server, page *browserPage, mode rdp.KeyboardMode) *xrdpPage {
	t.Helper()
	clients := make(chan *rdp.Client, 1)
	opts := &rdp.Options{Host: s.Host, Port: s.Port, Username: xrdptest.User, Password: s.Password,
		Depth: 32, Clipboard: true, NoDPR: true, KeyboardMode: mode,
		Logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))}
	handler, _ := NewAutoWebHandler(opts, func(c *rdp.Client) { clients <- c })
	const token = "xrdp-test-token"
	server := httptest.NewServer(WithSessionToken(handler, token))
	t.Cleanup(server.Close)
	// The script runs in new documents only with the Page domain on.
	page.call("Page.enable", nil)
	page.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `window.testClipWrites = [];
		navigator.clipboard.writeText = function(text) { window.testClipWrites.push(text); return Promise.resolve(); };`})
	page.call("Page.navigate", map[string]any{"url": server.URL + "/?token=" + token})
	p := &xrdpPage{browserPage: page, s: s}
	select {
	case p.client = <-clients:
		t.Cleanup(func() { _ = p.client.Close() })
	case <-time.After(xrdptest.Wait):
		t.Fatal("the page's viewer created no client")
	}
	s.WaitSession()
	waitFor(t, page, "document.getElementById('overlay').classList.contains('hidden')")
	var rect struct{ Left, Top, Width, W float64 }
	page.eval(`(function(c){var r = c.getBoundingClientRect(); return {left: r.left, top: r.top, width: r.width, w: c.width}})(document.querySelector('canvas'))`, &rect)
	p.left, p.top, p.scale = rect.Left, rect.Top, rect.Width/rect.W
	return p
}

// at returns the page position of a point on the session's screen.
func (p *xrdpPage) at(x, y int) (float64, float64) {
	return p.left + float64(x)*p.scale, p.top + float64(y)*p.scale
}

// mouseAt sends a mouse event at a point on the session's screen, with
// the named button, such as "left" or "back", and the held buttons'
// mask.
func (p *xrdpPage) mouseAt(kind string, x, y int, button string, buttons int) {
	p.t.Helper()
	px, py := p.at(x, y)
	p.call("Input.dispatchMouseEvent", map[string]any{
		"type": kind, "x": px, "y": py, "button": button, "buttons": buttons, "clickCount": 1,
	})
}

// wheel turns the wheel by CSS pixels over a point on the session's
// screen, as the canvas's wheel listener sees it.
func (p *xrdpPage) wheel(x, y int, deltaX, deltaY float64) {
	p.t.Helper()
	px, py := p.at(x, y)
	p.eval(fmt.Sprintf(`document.querySelector('canvas').dispatchEvent(new WheelEvent('wheel',
		{deltaX: %v, deltaY: %v, clientX: %v, clientY: %v, bubbles: true, cancelable: true}))`, deltaX, deltaY, px, py), nil)
}

// keys sends key events, each "down CODE KEY VK [MODIFIERS]" or
// "up CODE KEY VK [MODIFIERS]", with CDP's modifier mask: 2 for Ctrl, 8
// for Shift.
func (p *xrdpPage) keys(events ...string) {
	p.t.Helper()
	for _, e := range events {
		var kind, code, key string
		var vk, modifiers int
		if _, err := fmt.Sscan(e, &kind, &code, &key, &vk, &modifiers); err != nil && !strings.Contains(err.Error(), "EOF") {
			p.t.Fatalf("key event %q: %v", e, err)
		}
		cdpKind := "rawKeyDown"
		if kind == "up" {
			cdpKind = "keyUp"
		}
		p.call("Input.dispatchKeyEvent", map[string]any{
			"type": cdpKind, "code": code, "key": key, "windowsVirtualKeyCode": vk, "modifiers": modifiers,
		})
	}
}

// expectLocks waits until X's indicators in the session show Caps Lock
// and Num Lock as on or off.
func (p *xrdpPage) expectLocks(caps, num string) {
	p.t.Helper()
	xrdptest.Eventually(p.t, func() string {
		out := p.s.MustExec("xset q")
		if !strings.Contains(out, "Caps Lock:   "+caps) || !strings.Contains(out, "Num Lock:    "+num) {
			return fmt.Sprintf("want Caps Lock %s and Num Lock %s; xset reports:\n%s", caps, num, out)
		}
		return ""
	})
}

// TestXrdpPage checks the page in scancode mode against xrdp: the local
// Caps Lock and Num Lock reach the session with the first key, which
// xrdp gives X as presses of both, so the numpad types digits; the ISO
// key and AltGr type <, > and | with the Slovenian layout; a drag holds
// the button until its end; and a flick
// of the wheel, the sideways wheel and the back and forward buttons
// arrive as X's buttons 4, 6 and 7, and 8 and 9.
func TestXrdpPage(t *testing.T) {
	page := openBrowser(t)
	s := xrdptest.Start(t)
	p := openXrdpPage(t, s, page, rdp.KeyboardScancode)
	page.eval(`window.testLocks = {NumLock: true, CapsLock: true};
		KeyboardEvent.prototype.getModifierState = MouseEvent.prototype.getModifierState =
			function(k) { return !!window.testLocks[k]; }`, nil)
	s.ClearPresses()
	p.keys("down Numpad1 1 97", "up Numpad1 1 97", "down KeyA A 65", "up KeyA A 65")
	s.ExpectPresses("key Caps_Lock", "key Num_Lock", "key KP_1", "key A")
	p.expectLocks("on", "on")
	// Caps Lock pressed in the page goes as a key.
	page.eval(`window.testLocks = {}`, nil)
	p.keys("down CapsLock CapsLock 20", "up CapsLock CapsLock 20", "down NumLock NumLock 144", "up NumLock NumLock 144")
	p.expectLocks("off", "off")

	s.ClearPresses()
	s.MustExec("setxkbmap si")
	p.keys("down IntlBackslash < 226", "up IntlBackslash < 226",
		"down ShiftLeft Shift 16 8", "down IntlBackslash > 226 8", "up IntlBackslash > 226 8", "up ShiftLeft Shift 16",
		"down AltRight AltGraph 18", "down KeyW | 87", "up KeyW | 87", "up AltRight AltGraph 18")
	s.ExpectPresses("key less", "key Shift_L", "key greater", "key ISO_Level3_Shift", "key bar")

	s.ClearPresses()
	p.mouseAt("mousePressed", 60, 60, "left", 1)
	p.mouseAt("mouseMoved", 120, 90, "none", 1)
	p.mouseAt("mouseMoved", 180, 120, "none", 1)
	p.mouseAt("mouseReleased", 180, 120, "left", 0)
	want := []xrdptest.Event{{Button: 1, X: 60, Y: 60}, {Button: 1, Released: true, X: 180, Y: 120}}
	xrdptest.Eventually(t, func() string {
		if got := s.Events(); !slices.Equal(got, want) {
			return fmt.Sprintf("the drag arrived as %v, want %v", eventPlaces(got), eventPlaces(want))
		}
		return ""
	})

	// xorgxrdp holds back the first vertical click after a direction
	// change, so this session scrolls up only; TestXrdpPageUnicode's
	// scrolls down. The page counts 100 pixels as a click.
	s.ClearPresses()
	p.wheel(180, 120, 0, -300)
	p.wheel(180, 120, -100, 0)
	p.wheel(180, 120, 100, 0)
	for _, b := range []struct {
		name    string
		buttons int
	}{{"back", 8}, {"forward", 16}} {
		p.mouseAt("mousePressed", 180, 120, b.name, b.buttons)
		p.mouseAt("mouseReleased", 180, 120, b.name, 0)
	}
	s.ExpectPresses("button 4", "button 4", "button 4", "button 6", "button 7", "button 8", "button 9")
}

// eventPlaces formats events with where they happened.
func eventPlaces(events []xrdptest.Event) string {
	places := make([]string, 0, len(events))
	for _, e := range events {
		places = append(places, fmt.Sprintf("%s at (%d,%d)", e, e.X, e.Y))
	}
	return strings.Join(places, ", ")
}

// TestXrdpPageUnicode checks the page in Unicode mode against xrdp: @
// arrives as Shift and 2 on the session's US layout, Ctrl+C as keys, the
// key that types Z on a Slovenian layout as z, inserted text as its
// keys, and a flick of the wheel scrolls down. xrdp 0.10.1 types a
// character only if the US layout the client announces has it, so it
// drops č, é and emoji.
func TestXrdpPageUnicode(t *testing.T) {
	page := openBrowser(t)
	s := xrdptest.Start(t)
	p := openXrdpPage(t, s, page, rdp.KeyboardUnicode)
	s.ClearPresses()
	p.keys("down Digit2 @ 50", "up Digit2 @ 50",
		"down ControlLeft Control 17 2", "down KeyC c 67 2", "up KeyC c 67 2", "up ControlLeft Control 17",
		"down KeyY z 89", "up KeyY z 89")
	page.call("Input.insertText", map[string]any{"text": "ok"})
	s.ExpectPresses("key Shift_L", "key at", "key Control_L", "key c", "key z", "key o", "key k")

	s.ClearPresses()
	p.wheel(100, 100, 0, 200)
	s.ExpectPresses("button 5", "button 5")
}

// TestXrdpPageClipboard checks the page's clipboard against xrdp: each of
// 20 pastes puts the pasted text on the session's clipboard, read once V
// has arrived; that read asks the client, which answers with its newest
// text, so it cannot show whether V came after the session took the
// offer; text copied in the session reaches the browser's clipboard;
// and a new viewer connecting to the session leaves the session's copy
// there. xrdp 0.10.1 does not offer its clipboard to a new connection,
// so the new viewer cannot give the browser that copy.
func TestXrdpPageClipboard(t *testing.T) {
	page := openBrowser(t)
	s := xrdptest.Start(t)
	p := openXrdpPage(t, s, page, rdp.KeyboardScancode)
	for i := range 20 {
		text := fmt.Sprintf("paste %d, žabe", i)
		s.ClearPresses()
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
		s.ExpectPresses("key Control_L", "key v")
		if got, err := s.Clipboard(); err != nil || got != text {
			t.Fatalf("paste %d: after V the session's clipboard held %q (%v), want %q", i, got, err, text)
		}
	}

	expectWrite := func(want string) {
		t.Helper()
		waitFor(t, page, fmt.Sprintf("window.testClipWrites.includes(%q)", want))
	}
	s.Copy("from xrdp, čebela")
	expectWrite("from xrdp, čebela")

	s.Copy("before the reconnect")
	expectWrite("before the reconnect")
	_ = p.client.Close()
	openXrdpPage(t, s, page, rdp.KeyboardScancode)
	time.Sleep(time.Second) // for an offer the new viewer might make
	if got, err := s.Clipboard(); err != nil || got != "before the reconnect" {
		t.Errorf("after the reconnect the session's clipboard holds %q (%v)", got, err)
	}
}
