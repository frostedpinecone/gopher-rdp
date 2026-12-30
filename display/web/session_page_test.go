//go:build linux

package web

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// sessionPage is the viewer page connected to a test server's session,
// as the xrdp and the Windows page tests use it.
type sessionPage struct {
	*browserPage
	client *rdp.Client
	// left and top place the canvas in the page, and scale is its CSS
	// pixels per desktop pixel.
	left, top, scale float64
}

// openSessionPage serves the web viewer with opts, opens it in page and
// waits until the viewer has created its client, which it closes when
// the test ends. The page's clipboard writes go to window.testClipWrites
// instead of the browser's clipboard. Call shown once the session runs.
func openSessionPage(t *testing.T, opts *rdp.Options, page *browserPage) *sessionPage {
	t.Helper()
	clients := make(chan *rdp.Client, 1)
	handler, _ := NewAutoWebHandler(opts, func(c *rdp.Client) { clients <- c })
	const token = "session-test-token"
	server := httptest.NewServer(WithSessionToken(handler, token))
	t.Cleanup(server.Close)
	// The script runs in new documents only with the Page domain on.
	page.call("Page.enable", nil)
	page.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `window.testClipWrites = [];
		navigator.clipboard.writeText = function(text) { window.testClipWrites.push(text); return Promise.resolve(); };`})
	page.call("Page.navigate", map[string]any{"url": server.URL + "/?token=" + token})
	p := &sessionPage{browserPage: page}
	select {
	case p.client = <-clients:
		t.Cleanup(func() { _ = p.client.Close() })
	case <-time.After(10 * time.Second):
		t.Fatal("the page's viewer created no client")
	}
	return p
}

// shown waits until the page shows the session and measures where its
// canvas is.
func (p *sessionPage) shown() {
	p.t.Helper()
	waitFor(p.t, p.browserPage, "document.getElementById('overlay').classList.contains('hidden')")
	var rect struct{ Left, Top, Width, W float64 }
	p.eval(`(function(c){var r = c.getBoundingClientRect(); return {left: r.left, top: r.top, width: r.width, w: c.width}})(document.querySelector('canvas'))`, &rect)
	p.left, p.top, p.scale = rect.Left, rect.Top, rect.Width/rect.W
}

// at returns the page position of a point on the session's screen.
func (p *sessionPage) at(x, y int) (float64, float64) {
	return p.left + float64(x)*p.scale, p.top + float64(y)*p.scale
}

// mouseAt sends a mouse event at a point on the session's screen, with
// the named button, such as "left" or "back", and the held buttons'
// mask.
func (p *sessionPage) mouseAt(kind string, x, y int, button string, buttons int) {
	p.t.Helper()
	px, py := p.at(x, y)
	p.pointer(kind, px, py, button, buttons)
}

// clickAt moves the session pointer to a point and clicks one button.
func (p *sessionPage) clickAt(x, y int, name string, mask int) {
	p.t.Helper()
	p.mouseAt("mouseMoved", x, y, "none", 0)
	p.mouseAt("mousePressed", x, y, name, mask)
	p.mouseAt("mouseReleased", x, y, name, 0)
}

// overlapSideButtons presses Forward while Back is still held, then
// releases Back first. Chromium reports both middle events as moves.
func (p *sessionPage) overlapSideButtons(x, y int) {
	p.t.Helper()
	p.mouseAt("mousePressed", x, y, "back", 8)
	p.mouseAt("mousePressed", x, y, "forward", 24)
	p.mouseAt("mouseReleased", x, y, "back", 16)
	p.mouseAt("mouseReleased", x, y, "forward", 0)
}

// wheel turns the wheel by CSS pixels over a point on the session's
// screen, as the canvas's wheel listener sees it.
func (p *sessionPage) wheel(x, y int, deltaX, deltaY float64) {
	p.t.Helper()
	px, py := p.at(x, y)
	p.eval(fmt.Sprintf(`document.querySelector('canvas').dispatchEvent(new WheelEvent('wheel',
		{deltaX: %v, deltaY: %v, clientX: %v, clientY: %v, bubbles: true, cancelable: true}))`, deltaX, deltaY, px, py), nil)
}

// keys sends key events, each "down CODE KEY VK [MODIFIERS]" or
// "up CODE KEY VK [MODIFIERS]", with CDP's modifier mask: 1 for Alt,
// 2 for Ctrl, 8 for Shift.
func (p *browserPage) keys(events ...string) {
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
