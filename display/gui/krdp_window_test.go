//go:build gui && linux

package gui

import (
	"image"
	"strconv"
	"testing"
	"time"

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

// TestKRDPStallWindow takes the session's network away while the pointer
// keeps moving. The desktop viewer, with the CLI's heartbeat of ten
// seconds, shows the notice of a connection that does not answer before
// the heartbeat gives the connection up. The viewer connects to the
// container's own address: Docker's proxy on the loopback port would go
// on acknowledging. With a directory for screenshots set it saves the
// window's picture.
func TestKRDPStallWindow(t *testing.T) {
	requireWindowTest(t)
	s := krdptest.Start(t, "buttons")
	c := startLiveViewer(t, "scancode", &rdp.Options{Host: s.BridgeAddress(), Port: 3389, Username: "test",
		Password: s.Password, Width: 1024, Height: 768, RequireNLA: true, GFX: true,
		HeartbeatTimeout: 10 * time.Second})
	c.run("windowmove", "--sync", c.window, "0", "0")
	c.focus()
	c.hold("mousemove --window " + c.window + " 200 150")
	s.WaitPointer()
	faces, err := newFormFaces(1)
	if err != nil {
		t.Fatal(err)
	}
	notice := renderStallNotice(faces.text, 1).Bounds()
	at := stallNoticeAt(1024, notice.Dx(), 1)
	mark := image.Pt(at.X+1, at.Y+notice.Dy()/2)
	// The guest's window is white where the notice's mark will be.
	c.waitPixels(image.Pt(1024, 768), []pixelWant{{mark.X, mark.Y, white}})

	s.Disconnect()
	cut := time.Now()
	for i := 0; ; i++ {
		c.run("mousemove", "--window", c.window, strconv.Itoa(200+20*(i%2)), "150")
		if len(mismatches(c.capture(), []pixelWant{{mark.X, mark.Y, opaque(formAccent)}})) == 0 {
			break
		}
		if time.Since(cut) > 8*time.Second {
			t.Fatal("no notice within 8 seconds of the network's loss")
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("the notice showed %v after the network's loss", time.Since(cut).Round(100*time.Millisecond))
	c.saveScreenshot("stall-krdp")
}

// TestKRDPReconnectWindow drops the desktop viewer's connection after
// Back took Dolphin to the child folder. The viewer reconnects, and the
// test presses Forward at the tick that closes the reconnect dialog: the
// first click after it must reach Dolphin.
func TestKRDPReconnectWindow(t *testing.T) {
	requireWindowTest(t)
	s := krdptest.Start(t, "dolphin")
	relay := s.Relay()
	c := startLiveViewer(t, "scancode", &rdp.Options{Host: "127.0.0.1", Port: relay.Port, Username: "test",
		Password: s.Password, Width: 1024, Height: 768, RequireNLA: true, GFX: true, AutoReconnect: true})
	c.run("windowmove", "--sync", c.window, "0", "0")
	c.focus()
	c.hold("mousemove --window " + c.window + " 530 330")
	s.CheckDolphinHistory(func() { c.hold("press 8") }, func() {
		relay.Cut()
		c.expect(msgSessionDialog, []byte{1})
		c.expect(msgSessionDialog, []byte{0})
		closed := time.Now()
		c.run("mousedown", "9")
		t.Logf("Forward went down within %v of the dialog's end", time.Since(closed).Round(time.Millisecond))
		time.Sleep(inputHold)
		c.hold("mouseup 9")
	})
}
