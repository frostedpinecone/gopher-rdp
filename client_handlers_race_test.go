//go:build race

package rdp

import (
	"testing"

	"github.com/frostedpinecone/gopher-rdp/protocol/audin"
	"github.com/frostedpinecone/gopher-rdp/protocol/cliprdr"
	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpecam"
)

// TestHandlerAccessDuringReconnect calls each public method that uses a
// channel handler while another goroutine creates the handlers, as a
// connection does, and clears them, as a reconnect does. Only the race
// detector can see the failure, so the test builds only with -race.
// Each method gets a reader of its own, which calls it until the
// handlers stop changing: a lock another method takes would order the
// reads and hide an unlocked one. For resize, replace a channel still
// waiting for capabilities so requests stay queued on a live session.
func TestHandlerAccessDuringReconnect(t *testing.T) {
	layout := []disp.MonitorLayout{{Flags: disp.MonitorLayoutPrimary, Width: 640, Height: 480}}
	for _, tc := range []struct {
		name string
		call func(*Client)
	}{
		{"SendAudioInput", func(c *Client) { _ = c.SendAudioInput(nil) }},
		{"AudioInputFormat", func(c *Client) { c.AudioInputFormat() }},
		{"CameraHandler", func(c *Client) { c.CameraHandler() }},
		{"SendCameraSample", func(c *Client) { c.SendCameraSample(nil) }},
		{"SetClipboardEnabled", func(c *Client) { c.SetClipboardEnabled(true) }},
		{"SetClipboard", func(c *Client) { _ = c.SetClipboard("text") }},
		{"SetClipboardImage", func(c *Client) { _ = c.SetClipboardImage(nil) }},
		{"SetClipboardData", func(c *Client) { _ = c.SetClipboardData("text", nil) }},
		{"WaitClipboardAck", func(c *Client) { _ = c.WaitClipboardAck(0) }},
		{"RequestClipboard", func(c *Client) { _ = c.RequestClipboard() }},
		{"RequestClipboardImage", func(c *Client) { _ = c.RequestClipboardImage() }},
		{"DumpEGFXSurfaces", func(c *Client) { c.DumpEGFXSurfaces() }},
		{"Resize", func(c *Client) { _ = c.Resize(640, 480) }},
		{"ResizeMulti", func(c *Client) { _ = c.ResizeMulti(layout) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := connectedClient(t)
			resize := tc.name == "Resize" || tc.name == "ResizeMulti"
			if resize {
				c.dispHandler = disp.NewHandler(nil, discardLogger)
			} else {
				c.setState(StateDisconnected)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				if resize {
					for range 200 {
						storeHandler(c, &c.dispHandler, disp.NewHandler(nil, discardLogger))
					}
					return
				}
				replaceHandlers(c, 200)
			}()
			for {
				select {
				case <-done:
					return
				default:
					tc.call(c)
				}
			}
		})
	}
}

// replaceHandlers creates the handlers that public methods use and
// closes and clears them, as a reconnect does, n times.
func replaceHandlers(c *Client, n int) {
	send := func([]byte) error { return nil }
	for range n {
		storeHandler(c, &c.clipHandler, cliprdr.NewHandler(send, discardLogger))
		storeHandler(c, &c.audinHandler, audin.NewHandler(send, discardLogger))
		storeHandler(c, &c.rdpecamHandler, rdpecam.NewHandler(discardLogger, "test camera"))
		storeHandler(c, &c.dispHandler, disp.NewHandler(send, discardLogger))
		storeHandler(c, &c.egfxHandler, egfx.NewHandler(send, discardLogger))
		c.closeHandlers()
		c.clearHandlers()
	}
}
