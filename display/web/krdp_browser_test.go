//go:build linux

package web

import (
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/krdptest"
)

// TestKRDPBackForwardPage checks the presses and releases that reach
// a Wayland application through Chromium and the browser viewer.
func TestKRDPBackForwardPage(t *testing.T) {
	s := krdptest.Start(t)
	page := openBrowser(t, "--use-angle=swiftshader", "--enable-unsafe-swiftshader")
	resizePage{browserPage: page}.window(1024, 768, 1)
	page.call("Page.enable", nil)
	page.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": countH264})
	p := openSessionPage(t, &rdp.Options{Host: "127.0.0.1", Port: s.Port, Username: "test", Password: s.Password,
		RequireNLA: true, GFX: true, Depth: 32, NoDPR: true, KeyboardMode: rdp.KeyboardScancode}, page)
	waitFor(t, page, "conversions > 0")
	p.shown()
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
