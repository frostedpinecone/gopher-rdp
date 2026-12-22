package rdp

import (
	"bytes"
	"context"
	"io"
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
	"github.com/frostedpinecone/gopher-rdp/protocol/dvc"
)

// TestResizeDuringReactivation asks for another layout before Font Map.
// The server's desktop stays active until it accepts a change.
func TestResizeDuringReactivation(t *testing.T) {
	for _, layout := range []bool{false, true} {
		name := "single"
		if layout {
			name = "layout"
		}
		t.Run(name, func(t *testing.T) {
			c, conn := connectedClient(t)
			c.logFp = discardLogger
			c.opts.Width, c.opts.Height = 800, 600
			c.framebuf = NewFramebuffer(800, 600)
			sent := readyDisp(c)
			var sizes [][2]int
			c.OnResize(func(w, h int) {
				sizes = append(sizes, [2]int{w, h})
				if fw, fh := c.FramebufferDims(); fw != w || fh != h {
					t.Errorf("OnResize %dx%d, framebuffer %dx%d", w, h, fw, fh)
				}
			})
			c.OnBitmap(func(*BitmapUpdate) {
				var err error
				if layout {
					err = c.ResizeMulti([]disp.MonitorLayout{
						{Flags: 1, Width: 450, Height: 600}, {Left: 450, Width: 450, Height: 600},
					})
				} else {
					err = c.Resize(900, 600)
				}
				if err != nil {
					t.Error(err)
				}
			})
			conn.input.Reset(reactivation())
			if err := c.handleReactivation(); err != nil {
				t.Fatal(err)
			}
			if len(*sent) != 1 || !slices.Equal(sizes, [][2]int{{1024, 768}}) {
				t.Errorf("sent %d layouts, reported %v, want one request and the server's 1024x768", len(*sent), sizes)
			}
			checkActiveDesktop(t, c, conn)
			_, w, h, err := c.connectInitial(c.staticChannels())
			if err != nil || w != 900 || h != 600 {
				t.Errorf("reconnect would ask for %dx%d, %v", w, h, err)
			}
			conn.input.Reset(slices.Concat(rdptest.DesktopDemandActive(900, 600, 16),
				rdptest.Synchronize(), rdptest.Cooperate(), rdptest.FontMap()))
			if err := c.handleReactivation(); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(sizes, [][2]int{{1024, 768}, {900, 600}}) {
				t.Errorf("after acceptance: sizes %v", sizes)
			}
		})
	}
}

// checkActiveDesktop checks the server's dimensions in both the client
// and the Bitmap capability of a fresh Confirm Active.
func checkActiveDesktop(t *testing.T, c *Client, conn *packetCapture) {
	t.Helper()
	if w, h := c.FramebufferDims(); w != 1024 || h != 768 || c.opts.Width != 1024 || c.opts.Height != 768 {
		t.Errorf("framebuffer %dx%d, active desktop %dx%d", w, h, c.opts.Width, c.opts.Height)
	}
	before := len(conn.packets)
	if err := c.sendConfirmActive(); err != nil {
		t.Fatal(err)
	}
	if len(conn.packets) != before+1 || !bytes.Contains(conn.packets[before], []byte{1, 0, 1, 0, 1, 0, 0, 4, 0, 3}) {
		t.Error("Confirm Active did not echo the server's 1024x768 desktop")
	}
}

// TestResizeDuringConfirmActive lets the viewer and the reader write to
// separate sinks so the transport lock cannot hide a shared size race.
func TestResizeDuringConfirmActive(t *testing.T) {
	c, conn := connectedClient(t)
	c.opts.Width, c.opts.Height = 1024, 768
	sent := readyDisp(c)
	done := make(chan error, 1)
	go func() { done <- c.sendConfirmActive() }()
	if err := c.Resize(900, 600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil || len(conn.packets) != 1 || len(*sent) != 1 {
			t.Fatalf("confirm %v, sent %d confirms and %d layouts", err, len(conn.packets), len(*sent))
		}
	case <-time.After(time.Second):
		t.Fatal("Confirm Active blocked during resize")
	}
	if c.opts.Width != 1024 || c.opts.Height != 768 {
		t.Errorf("resize changed the active desktop to %dx%d", c.opts.Width, c.opts.Height)
	}
}

// TestResizeDuringGraphicsReset requests another size from the callback
// that publishes a Reset Graphics command.
func TestResizeDuringGraphicsReset(t *testing.T) {
	s := newDynamicSession(t, nil)
	c := s.c
	defer c.closeHandlers()
	c.setState(StateConnected)
	c.framebuf = NewFramebuffer(800, 600)
	s.create(8, "Microsoft::Windows::RDS::Graphics")
	sent := readyDisp(c)
	var sizes [][2]int
	c.OnResize(func(w, h int) {
		sizes = append(sizes, [2]int{w, h})
		if fw, fh := c.FramebufferDims(); fw != w || fh != h {
			t.Errorf("OnResize %dx%d, framebuffer %dx%d", w, h, fw, fh)
		}
		if err := c.Resize(900, 600); err != nil {
			t.Error(err)
		}
	})
	s.send([]byte{dvc.CmdData << 4, 8, 0xe0, 4, 14, 0, 0, 0, 20, 0, 0, 0,
		0, 4, 0, 0, 0, 3, 0, 0, 0, 0, 0, 0})
	if len(*sent) != 1 || !slices.Equal(sizes, [][2]int{{1024, 768}}) {
		t.Fatalf("sent %d layouts and reported %v", len(*sent), sizes)
	}
	checkActiveDesktop(t, c, s.conn)
}

// TestResizeGraceAcrossReconnect loses a connection three seconds into
// its grace period. A replacement gets five seconds of its own.
func TestResizeGraceAcrossReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		dials, losses := 0, 0
		c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
			dials++
			if dials == 1 {
				return conn, nil
			}
			return nil, io.EOF
		})
		defer c.Close()
		defer peer.Close()
		c.opts.HeartbeatTimeout = 0
		c.opts.MaxReconnectAttempts = 1
		c.OnReconnected(func() {})
		c.OnReconnecting(func() { losses++ })
		c.OnDisconnect(func(error) {})
		c.connectedAt = time.Now()
		if err := c.Resize(640, 480); err != nil || c.pendingResize.width != 640 {
			t.Fatalf("initial resize: %v, pending %d", err, c.pendingResize.width)
		}
		old := c.resizeTimer
		time.Sleep(3 * time.Second)
		c.handleDisconnect(io.EOF)
		if old == nil || old.Stop() {
			t.Error("loss did not retire the original timer")
		}
		server := rdptest.Handshake(t, peer)
		if _, err := server.Write(rdptest.FontMap()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if c.State() != StateConnected || dials != 1 || losses != 1 || c.pendingResize.pending() {
			t.Fatal("replacement did not start with an empty queue")
		}
		done := c.Done()
		if err := c.Resize(800, 600); err != nil {
			t.Fatal(err)
		}
		current := c.resizeTimer
		if err := c.Resize(900, 600); err != nil {
			t.Fatal(err)
		}
		// Model an old callback that was already running when Stop ran.
		c.closeMu.Lock()
		shared := current != nil && c.resizeTimer == current
		claimed := c.claimResize(old)
		c.closeMu.Unlock()
		if !shared || claimed {
			t.Fatalf("replacement reused its timer: %t, retired timer claimed it: %t", shared, claimed)
		}
		time.Sleep(5*time.Second - time.Nanosecond)
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("previous resize ended the replacement before its deadline")
		default:
		}
		c.closeMu.Lock()
		width := c.pendingResize.width
		c.closeMu.Unlock()
		if width != 900 {
			t.Fatalf("pending width %d before deadline, want 900", width)
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Error("replacement did not reconnect at its own deadline")
		}
		time.Sleep(6 * time.Second)
		synctest.Wait()
		if losses != 2 || dials != 2 || c.pendingResize.pending() {
			t.Errorf("losses %d, dials %d, pending width %d", losses, dials, c.pendingResize.width)
		}
	})
}

// TestResizeGraceOnClose shuts down while waiting for display control.
func TestResizeGraceOnClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := reconnectClient(t, nil)
		c.connectedAt = time.Now()
		if err := c.Resize(640, 480); err != nil || c.resizeTimer == nil {
			t.Fatalf("queue with no display control: %v, timer %v", err, c.resizeTimer)
		}
		timer := c.resizeTimer
		c.Close()
		if timer.Stop() || c.resizeTimer != nil || c.pendingResize.pending() {
			t.Error("Close left a resize or its fallback active")
		}
	})
}

// TestResizeGraceOnChannelChange replaces a channel before it sends its
// capabilities. Only the replacement can flush the latest request.
func TestResizeGraceOnChannelChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newDynamicSession(t, nil)
		c := s.c
		defer c.closeHandlers()
		c.setState(StateConnected)
		c.connectedAt = time.Now()
		if err := c.Resize(640, 480); err != nil || c.resizeTimer == nil {
			t.Fatalf("queue with no display control: %v, timer %v", err, c.resizeTimer)
		}
		first := c.resizeTimer
		s.create(7, disp.ChannelName)
		if first.Stop() || c.resizeTimer != nil || c.pendingResize.width != 640 {
			t.Fatal("opening display control must cancel only the timer")
		}
		s.send([]byte{dvc.CmdClose << 4, 7})
		if c.resizeTimer == nil {
			t.Fatal("closing before capabilities left the queue without a fallback")
		}
		s.create(6, disp.ChannelName)
		if err := c.ResizeMulti([]disp.MonitorLayout{
			{Flags: disp.MonitorLayoutPrimary, Width: 450, Height: 600},
			{Left: 450, Width: 450, Height: 600},
		}); err != nil {
			t.Fatal(err)
		}
		s.create(5, disp.ChannelName)
		old := s.send(slices.Concat([]byte{dvc.CmdData << 4, 6}, displayCaps()))
		if len(old) != 0 || c.pendingResize.width != 900 {
			t.Fatalf("superseded channel sent %d layouts, pending width %d", len(old), c.pendingResize.width)
		}
		got := s.send(slices.Concat([]byte{dvc.CmdData << 4, 5}, displayCaps()))
		if len(got) != 1 || c.pendingResize.pending() || c.resizeTimer != nil {
			t.Fatalf("current channel sent %d layouts, pending width %d", len(got), c.pendingResize.width)
		}
		if n, w := layoutSent(t, got[0]); n != 2 || w != 450 {
			t.Errorf("sent %d monitors, first width %d", n, w)
		}
	})
}
