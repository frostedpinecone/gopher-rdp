package rdp

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
)

// interruptDesktop closes just the TCP connection of a signed-in test
// client. Let the normal reader detect the loss and start recovery.
// The caller checks the desktop responds to fresh input afterwards.
func interruptDesktop(t *testing.T, c *Client) {
	t.Helper()
	if !c.opts.RequireNLA || c.State() != StateConnected {
		t.Fatal("expected a connected client with NLA required")
	}
	ready := make(chan struct{})
	c.OnReconnected(sync.OnceFunc(func() { close(ready) }))
	c.closeMu.Lock()
	conn, done := c.conn, c.done
	c.closeMu.Unlock()
	if conn == nil {
		t.Fatal("no transport to interrupt")
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("interrupting the transport: %v", err)
	}
	select {
	case <-ready:
	case <-c.SessionDone():
		t.Fatalf("session ended instead of reconnecting: %v", c.DisconnectCause())
	case <-time.After(30 * time.Second):
		t.Fatal("automatic reconnect did not complete")
	}
	select {
	case <-done:
	default:
		t.Fatal("the old connection is still active")
	}
	if c.Done() == done || c.State() != StateConnected {
		t.Fatal("recovery did not establish a new connection")
	}
}

// reconnectClient models a connected client. Only the replacement
// connections use the supplied dialer.
func reconnectClient(t *testing.T, dial func(context.Context, string, string) (net.Conn, error)) *Client {
	t.Helper()
	opts := DefaultOptions()
	opts.Host = "example.invalid"
	opts.AutoReconnect = true
	c, err := NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	c.dialContext = dial
	c.extendedClientData = true // The old server accepted monitor layouts.
	c.OnReconnected(func() { t.Error("announced recovery after Close") })
	c.OnDisconnect(func(err error) { t.Errorf("reported a failure after Close: %v", err) })
	c.setState(StateConnected)
	return c
}

// checkReconnectStopped checks the worker before advancing the clock
// past another retry and checking the final state again.
func checkReconnectStopped(t *testing.T, c *Client) {
	t.Helper()
	synctest.Wait()
	if c.reconnecting || c.State() != StateDisconnected {
		t.Errorf("Close left reconnecting=%t, state=%v", c.reconnecting, c.State())
	}
	select {
	case <-c.Done():
	default:
		t.Error("Close left the current Done channel open")
	}
	c.Close()
	time.Sleep(4 * time.Second)
	synctest.Wait()
	if c.reconnecting || !c.closed || c.State() != StateDisconnected {
		t.Errorf("after retry delay: reconnecting=%t, closed=%t, state=%v", c.reconnecting, c.closed, c.State())
	}
}

// TestCloseBeforeReconnectDial cancels from the callback and during
// the retry delay. Both paths must close the original connection.
func TestCloseBeforeReconnectDial(t *testing.T) {
	for _, where := range []string{"callback", "delay", "resize callback"} {
		t.Run(where, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
					t.Error("started a dial after Close")
					return nil, net.ErrClosed
				})
				conn, peer := net.Pipe()
				defer peer.Close()
				c.conn = conn
				oldDone := c.Done()
				started := 0
				c.OnReconnecting(func() {
					started++
					if where != "delay" {
						c.Close()
					}
				})
				if where == "resize callback" {
					if err := c.Resize(900, 600); err != nil {
						t.Fatal(err)
					}
				} else {
					c.handleDisconnect(io.EOF)
				}
				synctest.Wait()
				if started != 1 {
					t.Fatalf("reconnect started %d times", started)
				}
				if where == "delay" {
					if !c.reconnecting {
						t.Fatal("worker never reached the retry delay")
					}
					c.Close()
				}
				checkReconnectStopped(t, c)
				if c.Done() != oldDone {
					t.Error("created a new connection lifetime after Close")
				}
				if err := c.Connect(); !errors.Is(err, net.ErrClosed) || c.State() != StateDisconnected {
					t.Errorf("Connect after Close returned %v in state %v", err, c.State())
				}
				peer.SetReadDeadline(time.Now().Add(time.Second))
				if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
					t.Errorf("original socket after Close: %v, want EOF", err)
				}
			})
		})
	}
}

// TestCloseDuringReconnectDial holds a dial open until cancellation.
// A dial racing with cancellation may still return a connected socket.
func TestCloseDuringReconnectDial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer peer.Close()
		started := false
		var errDial error
		c := reconnectClient(t, func(ctx context.Context, _, _ string) (net.Conn, error) {
			started = true
			<-ctx.Done()
			errDial = ctx.Err()
			return conn, nil
		})
		c.handleDisconnect(io.EOF)
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if !started || errDial != nil {
			t.Fatal("dial was not blocked")
		}
		c.Close()
		synctest.Wait()
		if !errors.Is(errDial, context.Canceled) {
			t.Errorf("pending dial after Close: %v, want cancellation", errDial)
		}
		peer.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Errorf("late socket after Close: %v, want EOF", err)
		}
		peer.Close()
		checkReconnectStopped(t, c)
		time.Sleep(11 * time.Second)
	})
}

// TestCloseDuringReconnectSetup stalls X.224 or TLS. In the NLA case
// the interrupted handshake must not trigger more dials for probing.
func TestCloseDuringReconnectSetup(t *testing.T) {
	for _, mode := range []string{"silent", "partial", "resize", "TLS"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, peer := net.Pipe()
				defer peer.Close()
				dials := 0
				c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
					dials++
					return conn, nil
				})
				if mode == "partial" {
					c.opts.MaxReconnectAttempts = 1
				}
				if mode == "resize" {
					if err := c.Resize(900, 600); err != nil {
						t.Fatal(err)
					}
				} else {
					c.handleDisconnect(ErrHeartbeatTimeout)
				}
				peer.SetDeadline(time.Now().Add(5 * time.Second))
				if _, err := rdptest.ReadTPKT(peer); err != nil {
					t.Fatal(err)
				}
				want := StateX224Negotiation
				switch mode {
				case "partial":
					if _, err := peer.Write([]byte{3, 0}); err != nil {
						t.Fatal(err)
					}
				case "TLS":
					if _, err := peer.Write(rdptest.Confirm(x224.ProtocolHybrid, true)); err != nil {
						t.Fatal(err)
					}
					record := make([]byte, 65536)
					if n, err := peer.Read(record); err != nil || n < 6 || record[0] != 22 || record[5] != 1 {
						t.Fatalf("expected TLS ClientHello, got %d bytes, %v", n, err)
					}
					want = StateTLSHandshake
				}
				synctest.Wait()
				if c.State() != want || !c.reconnecting {
					t.Fatalf("client was not waiting in %v", want)
				}
				c.Close()
				synctest.Wait()
				if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
					t.Errorf("stalled handshake after Close: %v, want EOF", err)
				}
				peer.Close()
				checkReconnectStopped(t, c)
				if dials != 1 {
					t.Errorf("got %d dials, want only the interrupted one", dials)
				}
			})
		})
	}
}

// TestCloseDuringReconnectCleanup models a reader still dispatching an
// update when the heartbeat expires. Cancel both before and during reset.
// The worker must release devices exactly once and only after the reader exits.
func TestCloseDuringReconnectCleanup(t *testing.T) {
	for _, when := range []string{"delay", "reset"} {
		t.Run(when, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newLiveSession(t)
				c := s.c
				c.opts.AutoReconnect = true
				c.dialContext = func(context.Context, string, string) (net.Conn, error) {
					t.Error("dialed while the old reader was still running")
					return nil, net.ErrClosed
				}
				readerDone := make(chan struct{})
				c.receiveLoopDone = readerDone
				c.handleDisconnect(ErrHeartbeatTimeout)
				synctest.Wait()
				if !c.reconnecting {
					t.Fatal("heartbeat did not start recovery")
				}
				if when == "reset" {
					time.Sleep(3 * time.Second)
					synctest.Wait()
					if c.State() != StateDisconnected {
						t.Errorf("expected reset to be waiting for the reader, got state %v", c.State())
					}
				}
				c.Close()
				synctest.Wait()
				if s.usb.closed != 0 {
					t.Error("closed a device still in use by the reader")
				}
				close(readerDone)
				checkReconnectStopped(t, c)
				if s.usb.closed != 1 || openFiles(t, s.drive) > 0 {
					t.Errorf("USB device closed %d times, %d files open on the drive", s.usb.closed, openFiles(t, s.drive))
					c.closeHandlers()
				}
			})
		})
	}
}

// finalReadConn allows Close to run after the last handshake record
// arrives but before the client processes it.
type finalReadConn struct {
	net.Conn
	afterRead func()
}

// Read runs the hook once while returning the buffered record.
func (c *finalReadConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.afterRead != nil {
		c.afterRead()
		c.afterRead = nil
	}
	return n, err
}

// TestCloseAtReconnectSuccess checks both sides of the handoff. The
// first dial fails. The next one must work unless Close wins the race.
func TestCloseAtReconnectSuccess(t *testing.T) {
	for _, when := range []string{"before", "after"} {
		t.Run(when, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, peer := net.Pipe()
				defer peer.Close()
				last := &finalReadConn{Conn: conn}
				dials := 0
				c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
					dials++
					if dials == 1 {
						return nil, io.EOF
					}
					return last, nil
				})
				c.opts.Clipboard = false
				c.opts.Width, c.opts.Height = 320, 240
				c.opts.HeartbeatTimeout = 0
				c.opts.MaxReconnectAttempts = 2
				recovered := 0
				c.OnReconnected(func() {
					recovered++
					if c.State() != StateConnected {
						t.Errorf("reconnected in state %v", c.State())
					}
					c.Close()
				})
				// A real receive loop sees the old peer drop.
				old, remote := net.Pipe()
				c.conn, c.tpktConn = old, tpkt.NewConn(old, discardLogger)
				c.receiveLoopDone = make(chan struct{})
				go c.receiveLoop()
				remote.Close()
				server := rdptest.Handshake(t, peer)
				synctest.Wait()
				if dials != 2 || c.State() != StateFinalization {
					t.Fatalf("got %d dials and state %v before Font Map", dials, c.State())
				}
				if when == "before" {
					last.afterRead = func() { c.Close() }
				}
				if _, err := server.Write(fontMapPDU.data); err != nil {
					t.Fatal(err)
				}
				if _, err := server.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
					t.Errorf("server after Close: %v, want EOF", err)
				}
				checkReconnectStopped(t, c)
				if when == "before" {
					if last.afterRead != nil || c.receiveLoopDone != nil || recovered != 0 {
						t.Errorf("late result started a session or published success (%d callbacks)", recovered)
					}
				} else if c.receiveLoopDone == nil || recovered != 1 {
					t.Errorf("expected a running session and one success, got %d callbacks", recovered)
				}
			})
		})
	}
}
