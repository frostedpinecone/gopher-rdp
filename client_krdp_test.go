package rdp

import (
	"sync"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/krdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// krdpClient signs in with NLA and waits for the first desktop picture.
func krdpClient(t *testing.T, s *krdptest.Server, reconnect bool) *Client {
	t.Helper()
	c, err := NewClient(&Options{Host: "127.0.0.1", Port: s.Port, Username: "test", Password: s.Password,
		RequireNLA: true, GFX: true, Clipboard: true, Width: 1024, Height: 768, Depth: 32,
		AutoReconnect: reconnect, MaxReconnectAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	first := nextKRDPPicture(c, nil)
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	waitForKRDPPicture(t, c, first)
	return c
}

// nextKRDPPicture ignores frames still arriving on the old connection
// while the caller prepares to interrupt it.
func nextKRDPPicture(c *Client, old <-chan struct{}) <-chan struct{} {
	first := make(chan struct{})
	ready := sync.OnceFunc(func() { close(first) })
	c.OnH264Frame(func(*egfx.H264Frame) {
		if c.Done() != old {
			ready()
		}
	})
	return first
}

// waitForKRDPPicture waits for the server to start the desktop stream.
func waitForKRDPPicture(t *testing.T, c *Client, first <-chan struct{}) {
	t.Helper()
	select {
	case <-first:
	case <-c.Done():
		t.Fatalf("KRDP disconnected before its first picture: %v", c.DisconnectCause())
	case <-time.After(10 * time.Second):
		t.Fatal("no picture from KRDP")
	}
}

// TestKRDPReconnect checks that requiring NLA reaches the existing
// desktop after transport loss. Only the first session can press Back
// and only the replacement can send Forward.
func TestKRDPReconnect(t *testing.T) {
	s := krdptest.Start(t, "dolphin")
	c := krdpClient(t, s, true)
	s.CheckDolphinHistory(func() { sideClick(t, c, 530, 330, pdu.PtrXFlagsButton1) }, func() {
		next := nextKRDPPicture(c, c.Done())
		interruptDesktop(t, c)
		waitForKRDPPicture(t, c, next)
		sideClick(t, c, 530, 330, pdu.PtrXFlagsButton2)
	})
}

// TestKRDPBackForward checks the application on Wayland, including both
// releases. Wait for the first picture before sending input.
func TestKRDPBackForward(t *testing.T) {
	s := krdptest.Start(t, "buttons")
	c := krdpClient(t, s, false)
	t.Logf("server input flags: %#04x", c.serverInputFlags.Load())
	if err := c.SendMouse(200, 150, pdu.PtrFlagsMove); err != nil {
		t.Fatal(err)
	}
	s.WaitPointer()
	click(t, c, 200, 150)
	for _, button := range []uint16{pdu.PtrXFlagsButton1, pdu.PtrXFlagsButton2} {
		sideClick(t, c, 200, 150, button)
	}
	for _, down := range []uint16{pdu.PtrFlagsDown, 0} {
		if err := c.SendMouse(200, 150, pdu.PtrFlagsButton2|down); err != nil {
			t.Fatal(err)
		}
	}
	s.ExpectButtons()
}
