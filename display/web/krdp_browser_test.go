//go:build linux

package web

import (
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/krdptest"
)

// krdpOptions returns the browser viewer's options for the desktop.
func krdpOptions(s *krdptest.Server) *rdp.Options {
	return &rdp.Options{Host: "127.0.0.1", Port: s.Port, Username: "test", Password: s.Password,
		RequireNLA: true, GFX: true, Depth: 32, NoDPR: true, KeyboardMode: rdp.KeyboardScancode}
}

// openKRDPPage waits until Chromium has decoded the virtual desktop.
func openKRDPPage(t *testing.T, opts *rdp.Options) *sessionPage {
	t.Helper()
	page := openBrowser(t, "--use-angle=swiftshader", "--enable-unsafe-swiftshader")
	resizePage{browserPage: page}.window(1024, 768, 1)
	page.call("Page.enable", nil)
	page.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": countH264})
	p := openSessionPage(t, opts, page)
	waitFor(t, page, "conversions > 0")
	p.shown()
	return p
}

// TestKRDPBackForwardPage checks the presses and releases that reach
// a Wayland application through Chromium and the browser viewer.
func TestKRDPBackForwardPage(t *testing.T) {
	s := krdptest.Start(t, "buttons")
	p := openKRDPPage(t, krdpOptions(s))
	p.mouseAt("mouseMoved", 200, 150, "none", 0)
	s.WaitPointer()
	for _, b := range []struct {
		name    string
		buttons int
	}{{"left", 1}, {"back", 8}, {"forward", 16}} {
		p.mouseAt("mousePressed", 200, 150, b.name, b.buttons)
		p.mouseAt("mouseReleased", 200, 150, b.name, 0)
	}
	p.overlapSideButtons(200, 150)
	p.mouseAt("mousePressed", 200, 150, "right", 2)
	p.mouseAt("mouseReleased", 200, 150, "right", 0)
	s.ExpectButtons("press Back", "press Forward", "release Back", "release Forward")
}

// TestKRDPHistoryPage checks that Back and Forward navigate Dolphin
// without moving through the browser's own history.
func TestKRDPHistoryPage(t *testing.T) {
	s := krdptest.Start(t, "dolphin")
	p := openKRDPPage(t, krdpOptions(s))
	p.watchHistory()
	s.CheckDolphinHistory(func() { p.clickAt(530, 330, "back", 8) }, func() { p.clickAt(530, 330, "forward", 16) })
	p.expectNoNavigation()
}

// TestKRDPFirefoxPage checks that Back and Forward navigate Firefox in
// the session, after a left click opened its second page, without
// moving through the local browser's own history.
func TestKRDPFirefoxPage(t *testing.T) {
	s := krdptest.Start(t, "firefox")
	p := openKRDPPage(t, krdpOptions(s))
	p.watchHistory()
	s.CheckFirefoxHistory(func() { p.clickAt(532, 332, "left", 1) },
		func() { p.clickAt(530, 330, "back", 8) }, func() { p.clickAt(530, 330, "forward", 16) })
	p.expectNoNavigation()
}

// TestKRDPReconnectPage drops the browser viewer's connection after Back
// took Dolphin to the child folder. The client reconnects, and the test
// clicks Forward as soon as the page hides the reconnect dialog: the
// first click after it must reach Dolphin.
func TestKRDPReconnectPage(t *testing.T) {
	s := krdptest.Start(t, "dolphin")
	relay := s.Relay()
	opts := krdpOptions(s)
	opts.Port, opts.AutoReconnect = relay.Port, true
	p := openKRDPPage(t, opts)
	p.watchHistory()
	const hidden = "document.getElementById('overlay').classList.contains('hidden')"
	s.CheckDolphinHistory(func() { p.clickAt(530, 330, "back", 8) }, func() {
		relay.Cut()
		waitFor(t, p.browserPage, "!"+hidden)
		waitFor(t, p.browserPage, hidden)
		p.clickAt(530, 330, "forward", 16)
	})
	p.expectNoNavigation()
}
