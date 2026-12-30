//go:build gui && linux

package gui

import (
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/krdptest"
)

// TestKRDPBackForwardWindow presses X11 buttons 8 and 9 in the desktop
// viewer once the Wayland event window sees its pointer.
func TestKRDPBackForwardWindow(t *testing.T) {
	requireWindowTest(t)
	s := krdptest.Start(t)
	c := startLiveViewer(t, "scancode", &rdp.Options{Host: "127.0.0.1", Port: s.Port, Username: "test",
		Password: s.Password, Width: 1024, Height: 768, RequireNLA: true, GFX: true})
	c.run("windowmove", "--sync", c.window, "0", "0")
	c.focus()
	c.hold("mousemove --window " + c.window + " 200 150")
	s.WaitPointer()
	c.hold("press 1", "press 8", "press 9", "press 3")
	s.ExpectButtons()
}
