package rdp

import (
	"sync"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/krdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// TestKRDPBackForward checks the application on Wayland, including both
// releases. Wait for the first picture before sending input.
func TestKRDPBackForward(t *testing.T) {
	s := krdptest.Start(t, "buttons")
	c, err := NewClient(&Options{Host: "127.0.0.1", Port: s.Port, Username: "test", Password: s.Password,
		RequireNLA: true, GFX: true, Clipboard: true, Width: 1024, Height: 768, Depth: 32})
	if err != nil {
		t.Fatal(err)
	}
	first := make(chan struct{})
	ready := sync.OnceFunc(func() { close(first) })
	c.OnH264Frame(func(*egfx.H264Frame) { ready() })
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	select {
	case <-first:
	case <-c.Done():
		t.Fatalf("KRDP disconnected before its first picture: %v", c.DisconnectCause())
	case <-time.After(10 * time.Second):
		t.Fatal("no picture from KRDP")
	}

	t.Logf("server input flags: %#04x", c.serverInputFlags.Load())
	if err := c.SendMouse(200, 150, pdu.PtrFlagsMove); err != nil {
		t.Fatal(err)
	}
	s.WaitPointer()
	click(t, c, 200, 150)
	for _, button := range []uint16{pdu.PtrXFlagsButton1, pdu.PtrXFlagsButton2} {
		for _, down := range []uint16{pdu.PtrXFlagsDown, 0} {
			if err := c.SendMouseX(200, 150, button|down); err != nil {
				t.Errorf("SendMouseX %#04x: %v", button|down, err)
			}
		}
	}
	for _, down := range []uint16{pdu.PtrFlagsDown, 0} {
		if err := c.SendMouse(200, 150, pdu.PtrFlagsButton2|down); err != nil {
			t.Fatal(err)
		}
	}
	s.ExpectButtons()
}
