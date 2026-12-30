//go:build gui && linux

package gui

import (
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/krdptest"
)

// startKRDPWindow puts the desktop viewer at the origin and focuses it.
func startKRDPWindow(t *testing.T, s *krdptest.Server) *windowChild {
	t.Helper()
	c := startLiveViewer(t, "scancode", &rdp.Options{Host: "127.0.0.1", Port: s.Port, Username: "test",
		Password: s.Password, Width: 1024, Height: 768, RequireNLA: true, GFX: true})
	c.run("windowmove", "--sync", c.window, "0", "0")
	c.focus()
	return c
}

// TestKRDPBackForwardWindow presses X11 buttons 8 and 9 in the desktop
// viewer once the Wayland event window sees its pointer.
func TestKRDPBackForwardWindow(t *testing.T) {
	requireWindowTest(t)
	s := krdptest.Start(t, "buttons")
	c := startKRDPWindow(t, s)
	c.hold("mousemove --window " + c.window + " 200 150")
	s.WaitPointer()
	c.hold("press 1", "press 8", "press 9", "press 3")
	s.ExpectButtons()
}

// TestKRDPHistoryWindow checks that X11 buttons 8 and 9 navigate Dolphin.
func TestKRDPHistoryWindow(t *testing.T) {
	requireWindowTest(t)
	s := krdptest.Start(t, "dolphin")
	c := startKRDPWindow(t, s)
	c.hold("mousemove --window " + c.window + " 530 330")
	s.CheckDolphinHistory(func() { c.hold("press 8") }, func() { c.hold("press 9") })
}

// TestKRDPFirefoxWindow checks that X11 buttons 8 and 9 navigate Firefox
// after a left click opened the second page.
func TestKRDPFirefoxWindow(t *testing.T) {
	requireWindowTest(t)
	s := krdptest.Start(t, "firefox")
	c := startKRDPWindow(t, s)
	c.hold("mousemove --window " + c.window + " 530 330")
	// The move gives the new window the pointer before the click.
	link := func() { c.hold("mousemove --window "+c.window+" 532 332", "press 1") }
	s.CheckFirefoxHistory(link, func() { c.hold("press 8") }, func() { c.hold("press 9") })
}
