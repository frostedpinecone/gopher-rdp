package rdp

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
	"github.com/frostedpinecone/gopher-rdp/protocol/urbdrc"
)

// sessionLogger pauses a worker at a particular event.
type sessionLogger struct {
	slog.Handler
	message string
	pause   func()
}

// Enabled reports every level, so that Handle sees the selected event
// whatever its level.
func (sessionLogger) Enabled(context.Context, slog.Level) bool { return true }

// WithAttrs keeps the hook when setup creates a component logger.
func (l sessionLogger) WithAttrs([]slog.Attr) slog.Handler { return l }

// Handle waits at the selected event.
func (l sessionLogger) Handle(_ context.Context, r slog.Record) error {
	if r.Message == l.message {
		l.pause()
	}
	return nil
}

// checkSessionSignals checks both channels, including the identity of
// the one the application retained before its first disconnect.
func checkSessionSignals(t *testing.T, c *Client, final <-chan struct{}, lost, ended bool) {
	t.Helper()
	if c.SessionDone() != final {
		t.Error("SessionDone changed across connections")
	}
	select {
	case <-c.Done():
		if !lost {
			t.Error("current connection ended early")
		}
	default:
		if lost {
			t.Error("current connection still open")
		}
	}
	select {
	case <-final:
		if !ended {
			t.Error("session ended during recovery")
		}
	default:
		if ended {
			t.Error("session still open after shutdown")
		}
	}
}

// sendSessionFrame sends one uncompressed 16-bit pixel over the connection.
func sendSessionFrame(t *testing.T, conn net.Conn, value byte) {
	t.Helper()
	if _, err := conn.Write(rdptest.Frame(0, 0, value)); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
}

// TestSessionSecondDrop loses the first replacement connection either
// before success is announced or while that callback is on the stack.
func TestSessionSecondDrop(t *testing.T) {
	for _, where := range []string{"handoff", "callback", "logoff", "cancel"} {
		t.Run(where, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first, peer1 := net.Pipe()
				second, peer2 := net.Pipe()
				defer peer1.Close()
				defer peer2.Close()
				dials := 0
				c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
					dials++
					switch dials {
					case 1:
						return first, nil
					case 2:
						return second, nil
					default:
						t.Error("unexpected extra dial")
						return nil, io.EOF
					}
				})
				defer c.Close()
				c.opts.Clipboard = false
				c.opts.Width, c.opts.Height = 320, 240
				c.opts.HeartbeatTimeout = 0
				c.opts.MaxReconnectAttempts = 1
				final, old := c.SessionDone(), c.Done()
				checkSessionSignals(t, c, final, false, false)

				paused, release := make(chan struct{}), make(chan struct{})
				pause := func() {
					if dials == 1 {
						close(paused)
						<-release
					}
				}
				if where == "handoff" {
					c.log = slog.New(sessionLogger{slog.DiscardHandler, "connection established", pause})
				}
				var events []string
				var frames []byte
				c.OnBitmap(func(u *BitmapUpdate) { frames = append(frames, u.Data[0]) })
				c.OnReconnecting(func() {
					checkSessionSignals(t, c, final, true, false)
					events = append(events, "lost")
				})
				c.OnReconnected(func() {
					checkSessionSignals(t, c, final, false, false)
					events = append(events, "ready")
					if where != "handoff" {
						pause()
					}
				})
				c.OnDisconnect(func(err error) {
					checkSessionSignals(t, c, final, true, true)
					if !errors.Is(err, ErrDisconnected) {
						t.Errorf("unexpected terminal error %v", err)
					}
					events = append(events, "ended")
				})
				conn, peer := net.Pipe()
				c.conn, c.tpktConn = conn, tpkt.NewConn(conn, discardLogger)
				c.receiveLoopDone = make(chan struct{})
				go c.receiveLoop()
				peer.Close()
				synctest.Wait()
				checkSessionSignals(t, c, final, true, false)
				s1 := rdptest.Handshake(t, peer1)
				if _, err := s1.Write(fontMapPDU.data); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				select {
				case <-paused:
				default:
					close(release)
					t.Fatal("first recovery did not reach the barrier")
				}
				replacement := c.Done()
				if replacement == old || c.State() != StateConnected {
					t.Error("first recovery did not install a fresh connection")
				}
				sendSessionFrame(t, s1, 0x31)
				if where == "logoff" {
					if _, err := s1.Write(errorInfoPDU(2, 0).data); err != nil {
						close(release)
						t.Fatal(err)
					}
				}
				peer1.Close()
				synctest.Wait()
				checkSessionSignals(t, c, final, true, where == "logoff")
				want := []string{"lost"}
				if where != "handoff" {
					want = append(want, "ready")
				}
				if !slices.Equal(events, want) {
					t.Errorf("overlapping callbacks: %v, want %v", events, want)
				}
				if where == "cancel" {
					c.Close()
				}
				close(release)
				synctest.Wait()
				if where == "cancel" || where == "logoff" {
					if where == "logoff" {
						want = append(want, "ended")
					}
					time.Sleep(4 * time.Second)
					synctest.Wait()
					checkSessionSignals(t, c, final, true, true)
					if !slices.Equal(events, want) || dials != 1 || c.State() != StateDisconnected {
						t.Errorf("after %s: %v, %d dials, state %v", where, events, dials, c.State())
					}
					return
				}
				want = append(want, "lost")
				if !slices.Equal(events, want) || c.State() != StateDisconnected {
					t.Fatalf("second drop left events %v and state %v, want %v and disconnected", events, c.State(), want)
				}
				s2 := rdptest.Handshake(t, peer2)
				if _, err := s2.Write(fontMapPDU.data); err != nil {
					t.Fatal(err)
				}
				sendSessionFrame(t, s2, 0x72)
				checkSessionSignals(t, c, final, false, false)
				if c.Done() == replacement || dials != 2 || !slices.Equal(events, append(want, "ready")) ||
					!slices.Equal(frames, []byte{0x31, 0x72}) {
					t.Fatalf("after recovery: dials %d, events %v, pixels %x", dials, events, frames)
				}
				go c.Close()
				if !waitClosed(s2) {
					t.Error("second replacement socket still open")
				}
				synctest.Wait()
				checkSessionSignals(t, c, final, true, true)
			})
		})
	}
}

// TestSessionShutdown covers the ways a session can end without a
// successful reconnect, including cancellation from a callback.
func TestSessionShutdown(t *testing.T) {
	for _, reason := range []string{"close", "cancel", "disabled", "logoff", "exhausted", "resize", "initial"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dials := 0
				c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
					dials++
					return nil, io.EOF
				})
				final := c.SessionDone()
				checkSessionSignals(t, c, final, false, false)
				c.opts.MaxReconnectAttempts = 2
				var reported []error
				c.OnDisconnect(func(err error) {
					checkSessionSignals(t, c, final, true, true)
					if c.State() != StateDisconnected {
						t.Errorf("terminal callback in state %v", c.State())
					}
					reported = append(reported, err)
				})
				attempts := 0
				c.OnReconnectAttempt(func(ReconnectAttempt) { attempts++ })
				var want error
				wantDials, wantAttempts := 0, 0
				switch reason {
				case "initial":
					c.setState(StateDisconnected)
					wantDials = 1
					if err := c.Connect(); !errors.Is(err, io.EOF) {
						t.Fatalf("initial dial returned %v", err)
					}
				case "close":
					c.Close()
				case "cancel":
					c.OnReconnecting(func() { c.Close() })
					c.handleDisconnect(io.EOF)
				case "disabled":
					c.opts.AutoReconnect = false
					want = io.EOF
					c.handleDisconnect(want)
				case "logoff":
					want = ErrDisconnected
					c.handleDisconnect(want)
				case "exhausted":
					want, wantDials, wantAttempts = ErrReconnectFailed, 2, 2
					c.handleDisconnect(io.EOF)
				case "resize":
					want, wantDials = io.EOF, 1
					if err := c.Resize(900, 600); err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(7 * time.Second)
				synctest.Wait()
				checkSessionSignals(t, c, final, true, true)
				if reason == "cancel" {
					// A handshake step that already read its reply can
					// advance to its next phase after cancellation.
					c.setState(StateFinalization)
				}
				if c.State() != StateDisconnected {
					t.Errorf("shutdown left state %v", c.State())
				}
				c.Close()
				c.Close()
				if got := c.DisconnectCause(); !errors.Is(got, want) {
					t.Errorf("disconnect cause after cleanup = %v, want %v", got, want)
				}
				if attempts != wantAttempts {
					t.Errorf("announced %d reconnect attempts, want %d", attempts, wantAttempts)
				}
				if dials != wantDials || (want == nil && len(reported) != 0) ||
					(want != nil && (len(reported) != 1 || !errors.Is(reported[0], want))) {
					t.Errorf("got %d dials and disconnects %v, want %d and %v", dials, reported, wantDials, want)
				}
			})
		})
	}
}

// TestCloseWithCause verifies that a local action survives repeated
// cleanup without appearing as a remote disconnect.
func TestCloseWithCause(t *testing.T) {
	c, err := NewClient(&Options{Host: "session.test"})
	if err != nil {
		t.Fatal(err)
	}
	c.OnDisconnect(func(err error) { t.Errorf("unexpected disconnect callback: %v", err) })
	reason := errors.New("local shortcut")
	if err := c.CloseWithCause(reason); err != nil {
		t.Fatal(err)
	}
	checkSessionSignals(t, c, c.SessionDone(), true, true)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if got := c.DisconnectCause(); !errors.Is(got, reason) {
		t.Errorf("local disconnect cause = %v, want %v", got, reason)
	}
}

// TestFailedAttemptCleanup drops a connection late in setup and holds
// the next attempt in the retry delay. Its devices and Done channel
// must have been released already.
func TestFailedAttemptCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer peer.Close()
		dials := 0
		c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
			dials++
			if dials == 1 {
				return conn, nil
			}
			return nil, io.EOF
		})
		c.opts.Clipboard = false
		c.opts.MaxReconnectAttempts = 2
		var failure error
		c.OnDisconnect(func(err error) { failure = err })
		final := c.SessionDone()
		c.handleDisconnect(io.EOF)
		rdptest.Handshake(t, peer)
		synctest.Wait()
		if c.State() != StateFinalization {
			t.Fatal("attempt did not reach finalization")
		}
		attempt := c.Done()
		checkSessionSignals(t, c, final, false, false)
		device := &closingUSBDevice{}
		c.urbdrcHandler = urbdrc.NewHandler(func(uint32, []byte) error { return nil }, discardLogger)
		c.urbdrcHandler.AddDevice(device)
		peer.Close()
		synctest.Wait()
		checkSessionSignals(t, c, final, true, false)
		if device.closed != 1 || dials != 1 || c.State() != StateDisconnected {
			t.Errorf("between attempts: closed %d times, %d dials, state %v", device.closed, dials, c.State())
		}
		time.Sleep(4 * time.Second)
		synctest.Wait()
		select {
		case <-attempt:
		default:
			t.Error("abandoned the previous attempt's Done channel")
		}
		if dials != 2 || !errors.Is(failure, ErrReconnectFailed) || device.closed != 1 {
			t.Errorf("after exhaustion: %d dials, %v, closed %d times", dials, failure, device.closed)
		}
		checkSessionSignals(t, c, final, true, true)
	})
}

// TestSessionHeartbeat delays a timeout until after the reader reports
// the same loss. The old timer must finish before the next dial.
func TestSessionHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dials := 0
		c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
			dials++
			return nil, io.EOF
		})
		defer c.Close()
		c.opts.HeartbeatTimeout = time.Second
		c.opts.MaxReconnectAttempts = 1
		conn, peer := net.Pipe()
		defer peer.Close()
		c.conn, c.tpktConn = conn, tpkt.NewConn(conn, discardLogger)
		paused, release := make(chan struct{}), make(chan struct{})
		c.log = slog.New(sessionLogger{slog.DiscardHandler, "heartbeat timeout", func() {
			close(paused)
			<-release
		}})
		var failure error
		c.OnDisconnect(func(err error) { failure = err })
		if err := c.startSession(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		select {
		case <-paused:
		default:
			close(release)
			t.Fatal("heartbeat did not reach the timeout")
		}
		peer.Close()
		time.Sleep(4 * time.Second)
		synctest.Wait()
		if !c.reconnecting || dials != 0 {
			t.Errorf("while old heartbeat paused: reconnecting %v, %d dials", c.reconnecting, dials)
		}
		close(release)
		synctest.Wait()
		if dials != 1 || !errors.Is(failure, ErrReconnectFailed) {
			t.Errorf("after timeout returned: %d dials, %v", dials, failure)
		}
	})
}

// TestHeartbeatWorkersStartAndStop starts a session with the shortest
// heartbeat timeout Validate accepts and with the default one. Both
// workers run without panicking, the short timeout ends the session as a
// heartbeat timeout at once, and closing the client stops them, as the
// bubble's end requires.
func TestHeartbeatWorkersStartAndStop(t *testing.T) {
	for _, timeout := range []time.Duration{2 * time.Nanosecond, 10 * time.Second} {
		t.Run(timeout.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				opts := DefaultOptions()
				opts.Host, opts.HeartbeatTimeout = "example.invalid", timeout
				c, err := NewClient(opts)
				if err != nil {
					t.Fatal(err)
				}
				conn, peer := net.Pipe()
				defer peer.Close()
				go func() { _, _ = io.Copy(io.Discard, peer) }()
				c.conn, c.tpktConn = conn, tpkt.NewConn(conn, discardLogger)
				c.setState(StateConnected)
				var failure error
				c.OnDisconnect(func(err error) { failure = err })
				if err := c.startSession(); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Second)
				synctest.Wait()
				if short := timeout < time.Second; short != errors.Is(failure, ErrHeartbeatTimeout) {
					t.Errorf("after a second with a %v timeout the session ended with %v", timeout, failure)
				}
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
			})
		})
	}
}

// TestSessionBlockedReader holds a real bitmap callback past a heartbeat
// timeout and the next retry. The old handlers must survive until the
// reader returns, even if Close interrupts the pending recovery.
func TestSessionBlockedReader(t *testing.T) {
	for _, action := range []string{"exhaust", "cancel", "close"} {
		synctest.Test(t, func(t *testing.T) {
			device := &closingUSBDevice{}
			dials := 0
			c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
				dials++
				if device.closed != 1 {
					t.Error("new connection started before old handler cleanup")
				}
				return nil, io.EOF
			})
			c.opts.HeartbeatTimeout = time.Second
			c.opts.MaxReconnectAttempts = 1
			c.opts.Width, c.opts.Height = 320, 240
			c.urbdrcHandler = urbdrc.NewHandler(func(uint32, []byte) error { return nil }, discardLogger)
			c.urbdrcHandler.AddDevice(device)
			conn, peer := net.Pipe()
			defer peer.Close()
			c.conn, c.tpktConn = conn, tpkt.NewConn(conn, discardLogger)
			c.ioChannelID = 1003
			c.userChannelID = 1006
			final := c.SessionDone()
			entered, release := make(chan struct{}), make(chan struct{})
			c.OnBitmap(func(*BitmapUpdate) {
				if action == "close" {
					c.Close()
				}
				close(entered)
				<-release
			})
			var failure error
			c.OnDisconnect(func(err error) { failure = err })
			if err := c.startSession(); err != nil {
				t.Fatal(err)
			}
			sendSessionFrame(t, peer, 0x11)
			select {
			case <-entered:
			default:
				t.Fatal("reader did not reach bitmap callback")
			}
			time.Sleep(2 * time.Second)
			synctest.Wait()
			checkSessionSignals(t, c, final, true, action == "close")
			if c.State() != StateDisconnected {
				t.Errorf("heartbeat left a dead connection in state %v", c.State())
			}
			time.Sleep(3 * time.Second)
			synctest.Wait()
			if action == "cancel" {
				c.Close()
				checkSessionSignals(t, c, final, true, true)
			}
			if device.closed != 0 || dials != 0 {
				t.Errorf("during dispatch: %d device closes, %d dials", device.closed, dials)
			}
			close(release)
			synctest.Wait()
			checkSessionSignals(t, c, final, true, true)
			if device.closed != 1 || (action != "exhaust" && (dials != 0 || failure != nil)) ||
				(action == "exhaust" && (dials != 1 || !errors.Is(failure, ErrReconnectFailed))) {
				t.Errorf("after reader exit: %d device closes, %d dials, %v", device.closed, dials, failure)
			}
		})
	}
}

// TestHeartbeatDuringReactivation sends a reactivation, or as a control
// five frames, three seconds apart under a ten-second heartbeat: the
// Deactivate All at 0 s, then the Demand Active, Synchronize, Cooperate
// and Font Map. The session is still connected four seconds after the
// last packet. A server that goes silent after the Demand Active, or
// after the Font Map, still times out.
func TestHeartbeatDuringReactivation(t *testing.T) {
	reactivation := [][]byte{rdptest.DeactivateAll(), rdptest.DemandActive(), rdptest.Synchronize(), rdptest.Cooperate(), rdptest.FontMap()}
	for _, tc := range []struct {
		name      string
		packets   [][]byte
		silence   time.Duration
		connected bool
	}{
		{"frames", slices.Repeat([][]byte{rdptest.Frame(0, 0, 1)}, 5), 4 * time.Second, true},
		{"reactivation", reactivation, 4 * time.Second, true},
		{"silent during reactivation", reactivation[:2], 16 * time.Second, false},
		{"silent after reactivation", reactivation, 16 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				opts := DefaultOptions()
				opts.Host, opts.HeartbeatTimeout, opts.Logger = "example.invalid", 10*time.Second, discardLogger
				c, err := NewClient(opts)
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				conn, peer := net.Pipe()
				defer peer.Close()
				if err := peer.SetDeadline(time.Now().Add(time.Minute)); err != nil {
					t.Fatal(err)
				}
				go func() { _, _ = io.Copy(io.Discard, peer) }()
				c.conn, c.tpktConn = conn, tpkt.NewConn(conn, discardLogger)
				c.userChannelID, c.ioChannelID = 1006, rdptest.IOChannel
				if err := c.startSession(); err != nil {
					t.Fatal(err)
				}
				for i, packet := range tc.packets {
					if i > 0 {
						time.Sleep(3 * time.Second)
					}
					if _, err := peer.Write(packet); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
				}
				time.Sleep(tc.silence)
				synctest.Wait()
				if connected := c.State() == StateConnected; connected != tc.connected {
					t.Errorf("%v after the last packet: connected %t, want %t; cause %v", tc.silence, connected, tc.connected, c.DisconnectCause())
				}
				if !tc.connected && !errors.Is(c.DisconnectCause(), ErrHeartbeatTimeout) {
					t.Errorf("session ended with %v, want the heartbeat timeout", c.DisconnectCause())
				}
			})
		})
	}
}

// TestHeartbeatLossStopsOldFrames lets the heartbeat end a connection
// whose server then sends another frame, once the loss is announced or
// while the OnReconnecting callback still runs. The lost connection's
// reader stops at the loss and delivers no frame after it, and the
// replacement draws its first frame at once.
func TestHeartbeatLossStopsOldFrames(t *testing.T) {
	for _, paused := range []bool{false, true} {
		name := "announced"
		if paused {
			name = "during the loss callback"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				second, peer2 := net.Pipe()
				defer peer2.Close()
				dials := 0
				c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
					dials++
					if dials > 1 {
						t.Error("unexpected extra dial")
						return nil, io.EOF
					}
					return second, nil
				})
				defer c.Close()
				c.opts.Clipboard = false
				c.opts.Width, c.opts.Height = 320, 240
				c.opts.HeartbeatTimeout, c.opts.MaxReconnectAttempts = time.Second, 1
				var frames []byte
				c.OnBitmap(func(u *BitmapUpdate) { frames = append(frames, u.Data[0]) })
				lost, release := make(chan struct{}), make(chan struct{})
				c.OnReconnecting(func() {
					close(lost)
					if paused {
						<-release
					}
				})
				recovered := false
				c.OnReconnected(func() { recovered = true })
				conn, peer := net.Pipe()
				defer peer.Close()
				go func() { _, _ = io.Copy(io.Discard, peer) }()
				c.conn, c.tpktConn = conn, tpkt.NewConn(conn, discardLogger)
				c.ioChannelID, c.userChannelID = rdptest.IOChannel, 1006
				if err := c.startSession(); err != nil {
					t.Fatal(err)
				}
				reader := c.receiveLoopDone
				sendSessionFrame(t, peer, 0x11)
				time.Sleep(1500 * time.Millisecond)
				synctest.Wait()
				select {
				case <-lost:
				default:
					t.Fatal("the heartbeat did not report the loss")
				}
				select {
				case <-reader:
				default:
					t.Error("the lost connection's reader is still reading")
				}
				// The lost server sends another frame; a closed pipe refuses it.
				if err := peer.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil && !errors.Is(err, io.ErrClosedPipe) {
					t.Fatal(err)
				}
				if _, err := peer.Write(rdptest.Frame(0, 0, 0x22)); err != nil && !errors.Is(err, io.ErrClosedPipe) {
					t.Fatal(err)
				}
				synctest.Wait()
				close(release)
				synctest.Wait()
				if !slices.Equal(frames, []byte{0x11}) {
					t.Fatalf("frames after the loss: %x, want only 11", frames)
				}

				time.Sleep(time.Second) // past the first retry delay
				replacement := rdptest.Handshake(t, peer2)
				if _, err := replacement.Write(fontMapPDU.data); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if !recovered {
					t.Fatal("the replacement connection was not announced")
				}
				sendSessionFrame(t, replacement, 0x33)
				if !slices.Equal(frames, []byte{0x11, 0x33}) {
					t.Errorf("frames after recovery: %x, want 11 33", frames)
				}
			})
		})
	}
}

// TestHeartbeatLossDropsBufferedFrame sends two frames in one TLS record
// and holds the first frame's callback until the heartbeat reports the
// loss. The second frame, already in the TLS buffer of the lost
// connection, is not delivered.
func TestHeartbeatLossDropsBufferedFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, peer := net.Pipe()
		defer peer.Close()
		dials := 0
		c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
			dials++
			if dials == 1 {
				return first, nil
			}
			return nil, io.EOF
		})
		defer c.Close()
		c.opts.Clipboard = false
		c.opts.Width, c.opts.Height = 320, 240
		c.opts.HeartbeatTimeout, c.opts.MaxReconnectAttempts = time.Second, 1
		c.OnReconnected(func() {})
		c.OnDisconnect(func(error) {})
		var frames []byte
		held, release := make(chan struct{}), make(chan struct{})
		c.OnBitmap(func(u *BitmapUpdate) {
			frames = append(frames, u.Data[0])
			if u.Data[0] == 0x11 {
				close(held)
				<-release
			}
		})
		c.handleDisconnect(io.EOF) // connects over first, with TLS
		server := rdptest.Handshake(t, peer)
		if _, err := server.Write(fontMapPDU.data); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if c.State() != StateConnected {
			t.Fatalf("state %v after the handshake", c.State())
		}
		if _, err := server.Write(slices.Concat(rdptest.Frame(0, 0, 0x11), rdptest.Frame(0, 0, 0x22))); err != nil {
			t.Fatal(err)
		}
		<-held
		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		if c.State() != StateDisconnected {
			t.Fatalf("state %v while the first frame is held, want the heartbeat's loss", c.State())
		}
		close(release)
		synctest.Wait()
		if !slices.Equal(frames, []byte{0x11}) {
			t.Errorf("frames from the lost connection: %x, want only 11", frames)
		}
	})
}

// TestCloseCallbacksUseClient closes a client with a camera stream, with
// and without a receive loop. The close log line and the camera's stop
// callback read Done and DisconnectCause and close again, as an
// application may. Close returns, the camera stops once, and the cause
// stays the first one. Every wait is bounded: on a client whose Close
// holds its lock while calling them, the callbacks never return.
func TestCloseCallbacksUseClient(t *testing.T) {
	for _, reader := range []bool{false, true} {
		name := "without a receive loop"
		if reader {
			name = "with a receive loop"
		}
		t.Run(name, func(t *testing.T) {
			c, err := NewClient(&Options{Host: "example.invalid", Username: "test", Width: 320, Height: 240, Camera: true})
			if err != nil {
				t.Fatal(err)
			}
			c.setupChannels()
			camera := c.CameraHandler()
			cause := errors.New("closed by the test")
			calls := make(chan string, 4)
			use := func(event string) {
				select {
				case <-c.Done():
				default:
					t.Errorf("%s: Done still open", event)
				}
				if err := c.Close(); err != nil {
					t.Errorf("%s: Close again: %v", event, err)
				}
				if !errors.Is(c.DisconnectCause(), cause) {
					t.Errorf("%s: cause %v, want the first close's", event, c.DisconnectCause())
				}
				calls <- event
			}
			c.log = slog.New(sessionLogger{slog.DiscardHandler, "connection closed", func() { use("log") }})
			camera.OnStartCapture(func(int, int, int) {})
			camera.OnStopCapture(func() { use("stop") })
			start := make([]byte, 29) // a Start Streams request
			start[0], start[1] = 1, 0x0f
			camera.ProcessDevPDU(1, start)
			if reader {
				conn, peer := net.Pipe()
				defer peer.Close()
				c.conn, c.tpktConn = conn, tpkt.NewConn(conn, discardLogger)
				c.ioChannelID, c.userChannelID = rdptest.IOChannel, 1006
				if err := c.startSession(); err != nil {
					t.Fatal(err)
				}
			}
			closed := make(chan error, 1)
			go func() { closed <- c.CloseWithCause(cause) }()
			deadline := time.After(5 * time.Second)
			select {
			case err := <-closed:
				if err != nil {
					t.Fatal(err)
				}
			case <-deadline:
				t.Fatal("Close did not return: a callback waited for the client")
			}
			got := map[string]int{}
			for got["log"] < 1 || got["stop"] < 1 {
				select {
				case event := <-calls:
					got[event]++
				case <-deadline:
					t.Fatalf("callbacks %v after Close", got)
				}
			}
			if reader {
				<-c.receiveLoopDone
			}
			select {
			case event := <-calls:
				t.Errorf("a second %s callback", event)
			default:
			}
		})
	}
}
