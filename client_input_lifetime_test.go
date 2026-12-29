package rdp

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/caps"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
)

// TestPendingInput ends the connection with an input call queued behind
// another writer. Keep both captures writable to identify the recipient.
func TestPendingInput(t *testing.T) {
	for _, mode := range []string{"fast", "slow"} {
		for _, stage := range []string{"replaced", "reset", "lost"} {
			for _, event := range []string{"key", "unicode", "pause", "locks", "mouse", "extra", "wheel", "refresh", "paste"} {
				t.Run(mode+"/"+stage+"/"+event, func(t *testing.T) {
					checkPendingInput(t, mode, stage, event)
				})
			}
		}
	}
}

// checkPendingInput changes the transport while holding the same lock
// as clearConnection. During reset there is no transport to write to.
func checkPendingInput(t *testing.T, mode, stage, event string) {
	t.Helper()
	c, old := connectedClient(t)
	c.done = make(chan struct{})
	flags := uint32(caps.InputFlagMouseX | caps.InputFlagMouseHWheel)
	if mode == "fast" {
		flags |= uint32(caps.InputFlagFastPathInput)
	}
	c.serverInputFlags.Store(flags)
	if err := c.SendKeyboard(0x20, true); err != nil || len(old.packets) != 1 || (old.packets[0][0] == tpkt.Version) != (mode == "slow") {
		t.Fatalf("first key wrote %x, error %v", old.packets, err)
	}
	next := &packetCapture{}
	result := make(chan error, 1)
	func() {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		go func() { result <- pendingInput(c, event) }()
		waitBlocked(t, 1, "pendingInput(", "sync.(*Mutex).Lock")
		c.closeMu.Lock()
		defer c.closeMu.Unlock()
		c.setState(StateDisconnected)
		c.closeDone()
		if stage == "lost" {
			return
		}
		c.ended++
		c.tpktConn = nil
		if stage == "replaced" {
			c.tpktConn = tpkt.NewConn(next, discardLogger)
			c.done = make(chan struct{})
			c.serverInputFlags.Store(flags ^ uint32(caps.InputFlagFastPathInput))
			c.setState(StateConnected)
		}
	}()
	select {
	case err := <-result:
		stats := c.Stats()
		if !errors.Is(err, ErrNotConnected) || len(old.packets) != 1 || len(next.packets) != 0 || stats.Input.Count() != 1 {
			t.Errorf("waiting call returned %v, old/new packets %d/%d, counted %d inputs", err, len(old.packets), len(next.packets), stats.Input.Count())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sender still waiting after loss")
	}
	if stage == "replaced" {
		if err := c.SendKeyboard(0x22, true); err != nil || len(next.packets) != 1 || (next.packets[0][0] == tpkt.Version) != (mode == "fast") {
			t.Errorf("fresh key on replacement wrote %x, error %v", next.packets, err)
		}
	}
}

// pendingInput calls a public sender. A queued file paste must check
// the connection before trying to look up an offer on its replacement.
func pendingInput(c *Client, event string) error {
	switch event {
	case "key":
		return c.SendKeyboard(0x21, true)
	case "unicode":
		return c.SendUnicode('X', true)
	case "pause":
		return c.SendPause()
	case "locks":
		return c.SendLockKeys(CapsLock)
	case "mouse":
		return c.SendMouse(10, 20, 0)
	case "extra":
		return c.SendMouseX(10, 20, 1)
	case "wheel":
		return c.SendMouseWheel(10, 20, 1, true)
	case "refresh":
		return c.RefreshRect(1, 2, 3, 4)
	case "paste":
		return c.PasteClipboardFiles(nil)
	default:
		panic(event)
	}
}

// TestWheelConnection replaces the connection during the pacing gap
// of a three-click turn. A new turn can use the new connection.
func TestWheelConnection(t *testing.T) {
	for _, mode := range []string{"fast", "slow"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, old := connectedClient(t)
				c.done = make(chan struct{})
				if mode == "fast" {
					c.serverInputFlags.Store(uint32(caps.InputFlagFastPathInput))
				}
				result := make(chan error, 1)
				go func() { result <- c.SendMouseWheel(10, 20, 3, false) }()
				synctest.Wait()
				if len(old.packets) != 1 || lastWords(t, old, 3)[0] != 0x02f0 {
					t.Fatal("first two clicks did not reach the original connection")
				}
				before := c.Done()
				c.setState(StateDisconnected)
				c.closeDone()
				c.resetForReconnect()
				if c.Done() == before {
					t.Fatal("connection was not replaced")
				}
				next, capture := captureClient()
				c.tpktConn, c.userChannelID, c.ioChannelID = next.tpktConn, next.userChannelID, next.ioChannelID
				c.shareID.Store(next.shareID.Load())
				c.setState(StateConnected)
				select {
				case err := <-result:
					if !errors.Is(err, ErrNotConnected) || len(capture.packets) != 0 {
						t.Errorf("turn returned %v, replacement packets %d", err, len(capture.packets))
					}
				case <-time.After(time.Second):
					t.Fatal("wheel turn did not finish")
				}
				if err := c.SendMouseWheel(11, 21, 1, false); err != nil || len(capture.packets) != 1 {
					t.Errorf("fresh wheel event on replacement wrote %d packets, error %v", len(capture.packets), err)
				}
			})
		})
	}
}
