package web

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/nla"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// The dialogs of a viewer that offers Retry.
const (
	lostForGood   = "The connection to the remote computer was lost and could not be restored."
	noSession     = "The session could not be opened."
	stoppedDial   = "You stopped connecting to the remote computer."
	stoppedRetry  = "You stopped reconnecting to the remote computer."
	serverEnded   = "The remote computer ended the session."
	couldNotReach = "Could not connect"
)

// failureLog counts what a viewer reports to its ViewerOptions.
type failureLog struct {
	waits    atomic.Int32
	failures atomic.Int32
}

// options allows Retry and counts.
func (l *failureLog) options() []ViewerOption {
	return []ViewerOption{AllowRetry(func() { l.waits.Add(1) }), OnConnectFailure(func(error) { l.failures.Add(1) })}
}

// check fails unless the viewer waited that often and failed to connect
// once.
func (l *failureLog) check(t *testing.T, waits int32) {
	t.Helper()
	if w, f := l.waits.Load(), l.failures.Load(); w != waits || f != 1 {
		t.Errorf("the viewer reported %d waits and %d failed connections, want %d and 1", w, f, waits)
	}
}

// pressRetry sends Retry from a tab of 320×240.
func pressRetry(t *testing.T, tab net.Conn) {
	t.Helper()
	if err := sendClientFrame(tab, wsBinary, []byte{inputRetry, 0x40, 1, 0xF0, 0}); err != nil {
		t.Error(err)
	}
}

// pressCancel sends Cancel from a tab.
func pressCancel(t *testing.T, tab net.Conn) {
	t.Helper()
	if err := sendClientFrame(tab, wsBinary, []byte{inputCancel}); err != nil {
		t.Fatal(err)
	}
}

// expectOpen fails if the viewer ended.
func expectOpen(t *testing.T, done <-chan struct{}, when string) {
	t.Helper()
	select {
	case <-done:
		t.Fatalf("the viewer ended %s", when)
	case <-time.After(100 * time.Millisecond):
	}
}

// logOff ends a session as the server does when the user signs out.
func logOff(t *testing.T, s *rdptest.Session) {
	t.Helper()
	writeServer(t, s.TLS, rdptest.ShareData(pdu.PDUType2SetErrorInfo, 0, binary.LittleEndian.AppendUint32(nil, 0x0C)))
	if err := s.Raw.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestRetry loses a session for good. Every tab offers Retry, which fails
// while the server is away and then starts one new session, even when all
// tabs ask twice. That session draws, takes input and ends the viewer
// when the server ends it.
func TestRetry(t *testing.T) {
	for kind, monitors := range viewerKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			srv := rdptest.Listen(t)
			proxy := rdptest.NewProxy(t, srv)
			opts := proxyOptions(srv, proxy)
			opts.MaxReconnectAttempts = 1
			var log failureLog
			url, done, client := serveViewer(t, opts, monitors, log.options()...)
			tabs := []net.Conn{openMonitor(t, url, 0)}
			session := srv.Next(t, 10*time.Second)
			tabReady(t, session)
			if monitors > 1 {
				// Without a display channel the new layout reconnects.
				tabs = append(tabs, openMonitor(t, url, 1))
				session = srv.Next(t, 10*time.Second)
				tabReady(t, session)
				for _, tab := range tabs {
					waitConnected(t, tab)
				}
			}
			proxy.Set(rdptest.ProxyRefuse)
			if err := session.Raw.Close(); err != nil {
				t.Fatal(err)
			}
			for _, tab := range tabs {
				expectOffer(t, tab, "Disconnected", lostForGood, "after 1 attempts", false)
			}
			expectOpen(t, done, "instead of waiting for Retry")
			lost := client.Load()

			pressKey(t, tabs[0], 0x10) // goes nowhere
			askTwice := func() {
				var asked sync.WaitGroup
				for _, tab := range tabs {
					asked.Go(func() {
						pressRetry(t, tab)
						pressRetry(t, tab)
					})
				}
				asked.Wait()
			}
			// The connection stays open until every tab has asked.
			proxy.Set(rdptest.ProxyHold)
			askTwice()
			for _, tab := range tabs {
				if got := nextStatus(t, tab); got != statusConnecting {
					t.Fatalf("status after Retry %d, want connecting", got)
				}
			}
			time.Sleep(200 * time.Millisecond)
			proxy.HangUp()
			for _, tab := range tabs {
				expectOffer(t, tab, couldNotReach, noSession, "X.224", false)
			}
			time.Sleep(200 * time.Millisecond) // for a second dial
			log.check(t, 2)

			proxy.Set(rdptest.ProxyForward)
			askTwice()
			session = srv.Next(t, 10*time.Second)
			tabReady(t, session)
			for _, tab := range tabs {
				if got := nextStatus(t, tab); got != statusConnecting {
					t.Fatalf("status after the second Retry %d, want connecting", got)
				}
				// The size restarts the page's decoders.
				if got := nextMessage(t, tab, wsMsgResize, wsMsgStatus); got[1] != 0x40 || got[2] != 1 || got[3] != 0xF0 {
					t.Errorf("size after the second Retry % x, want 320x240", got)
				}
				waitConnected(t, tab)
			}
			if client.Load() == lost {
				t.Error("the caller did not see the new client")
			}
			for i, tab := range tabs {
				writeServer(t, session.TLS, rdptest.Frame(uint16(320*i+5), 7, 0xa1))
				if x, y := nextBitmapAt(t, tab); x != 5 || y != 7 {
					t.Errorf("tab %d drew at (%d, %d), want (5, 7)", i, x, y)
				}
			}
			if !srv.Quiet(300 * time.Millisecond) {
				t.Error("the second Retry started two sessions")
			}
			log.check(t, 2)
			logOff(t, session)
			for _, tab := range tabs {
				expectEnd(t, tab, "Disconnected", serverEnded, "(ERRINFO_LOGOFF_BY_USER).", false)
			}
			expectDone(t, done)
		})
	}
}

// TestRetryFirstConnection fails the first connection, and Retry starts
// the session.
func TestRetryFirstConnection(t *testing.T) {
	for kind, monitors := range viewerKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			srv := rdptest.Listen(t)
			proxy := rdptest.NewProxy(t, srv)
			proxy.Set(rdptest.ProxyRefuse)
			var log failureLog
			url, done, _ := serveViewer(t, proxyOptions(srv, proxy), monitors, log.options()...)
			tab := openMonitor(t, url, 0)
			expectOffer(t, tab, couldNotReach, noSession, "X.224", false)
			log.check(t, 1)
			proxy.Set(rdptest.ProxyForward)
			pressRetry(t, tab)
			session := srv.Next(t, 10*time.Second)
			tabReady(t, session)
			waitConnected(t, tab)
			writeServer(t, session.TLS, rdptest.Frame(5, 7, 0xa1))
			nextBitmapAt(t, tab)
			expectOpen(t, done, "with a session running")
		})
	}
}

// TestRetryCancel cancels a reconnect and then a retry that gets no
// answer. Both offer Retry again.
func TestRetryCancel(t *testing.T) {
	for kind, monitors := range viewerKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			srv := rdptest.Listen(t)
			proxy := rdptest.NewProxy(t, srv)
			var log failureLog
			url, done, _ := serveViewer(t, proxyOptions(srv, proxy), monitors, log.options()...)
			tab := openMonitor(t, url, 0)
			session := srv.Next(t, 10*time.Second)
			tabReady(t, session)
			proxy.Set(rdptest.ProxyHold)
			if err := session.Raw.Close(); err != nil {
				t.Fatal(err)
			}
			<-proxy.Lost
			pressCancel(t, tab)
			expectOffer(t, tab, "Disconnected", stoppedRetry, "", true)
			pressRetry(t, tab)
			<-proxy.Lost
			pressCancel(t, tab)
			expectOffer(t, tab, "Disconnected", stoppedDial, "", true)
			expectOpen(t, done, "after a cancel")
			log.check(t, 2)
		})
	}
}

// TestRetryLeave closes the page while the viewer waits for Retry and
// while a retry gets no answer. The viewer ends without another report.
func TestRetryLeave(t *testing.T) {
	for kind, monitors := range viewerKinds {
		for _, during := range []string{"wait", "retry"} {
			t.Run(kind+"/"+during, func(t *testing.T) {
				t.Parallel()
				srv := rdptest.Listen(t)
				proxy := rdptest.NewProxy(t, srv)
				proxy.Set(rdptest.ProxyRefuse)
				var log failureLog
				url, done, client := serveViewer(t, proxyOptions(srv, proxy), monitors, log.options()...)
				page := openMonitor(t, url, 0)
				expectOffer(t, page, couldNotReach, noSession, "X.224", false)
				if during == "retry" {
					proxy.Set(rdptest.ProxyHold)
					<-proxy.Lost // the refused one
					pressRetry(t, page)
					<-proxy.Lost
				}
				if monitors > 1 {
					page = dialWebSocket(t, url, "/ws/control")
				}
				if err := page.Close(); err != nil {
					t.Fatal(err)
				}
				expectDone(t, done)
				select {
				case <-client.Load().SessionDone():
				case <-time.After(10 * time.Second):
					t.Error("the client is still connecting")
				}
				log.check(t, 1)
			})
		}
	}
}

// TestRetryNewTab opens the second monitor's tab while the first one
// offers Retry. That connects both.
func TestRetryNewTab(t *testing.T) {
	srv := rdptest.Listen(t)
	proxy := rdptest.NewProxy(t, srv)
	proxy.Set(rdptest.ProxyRefuse)
	url, _, _ := serveViewer(t, proxyOptions(srv, proxy), 2, AllowRetry(nil))
	first := openMonitor(t, url, 0)
	expectOffer(t, first, couldNotReach, noSession, "X.224", false)
	proxy.Set(rdptest.ProxyForward)
	second := openMonitor(t, url, 1)
	session := srv.Next(t, 10*time.Second)
	tabReady(t, session)
	if got := nextStatus(t, first); got != statusConnecting {
		t.Errorf("status of the first tab %d, want connecting", got)
	}
	waitConnected(t, first)
	writeServer(t, session.TLS, rdptest.Frame(5, 7, 0xa1))
	writeServer(t, session.TLS, rdptest.Frame(320+5, 7, 0xa1))
	nextBitmapAt(t, first)
	nextBitmapAt(t, second)
}

// TestRetrySetupAfterLeave prepares the client of a retry whose page left
// before there was a client to close.
func TestRetrySetupAfterLeave(t *testing.T) {
	client, err := rdp.NewClient(&rdp.Options{Host: "unused.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	v := &autoViewer{log: slog.New(slog.DiscardHandler), opened: true}
	v.setup(client)
	select {
	case <-client.SessionDone():
	default:
		t.Error("the client may connect without a page")
	}
}

// TestTabReplaced opens a second tab of a single display. It takes the
// session over, and the first one's end leaves the session alone.
func TestTabReplaced(t *testing.T) {
	srv := rdptest.Listen(t)
	url, done, _ := serveViewer(t, recoveryOptions(srv), 1)
	first := openMonitor(t, url, 0)
	session := srv.Next(t, 10*time.Second)
	tabReady(t, session)
	second := openMonitor(t, url, 0)
	if err := first.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, first); err != nil { // its first picture may be on the way
		t.Errorf("the replaced tab's connection: %v, want its end", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	expectOpen(t, done, "with the replaced tab")
	writeServer(t, session.TLS, rdptest.Frame(5, 7, 0xa1))
	nextBitmapAt(t, second)
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	expectDone(t, done)
}

// TestMayRetry checks which causes offer Retry.
func TestMayRetry(t *testing.T) {
	refused := fmt.Errorf("%w: %w", rdp.ErrAuthFailed, nla.ErrCredentialsFatal)
	for _, tt := range []struct {
		name  string
		cause error
		want  bool
	}{
		{"user's disconnect", nil, false},
		{"lost connection", io.ErrUnexpectedEOF, true},
		{"heartbeat timeout", rdp.ErrHeartbeatTimeout, true},
		{"canceled", display.ErrReconnectCanceled, true},
		{"attempts used up", fmt.Errorf("%w after 3 attempts: %w", rdp.ErrReconnectFailed, io.EOF), true},
		{"attempts used up by a server that hung up", fmt.Errorf("%w after 3 attempts: %w", rdp.ErrReconnectFailed, rdp.ErrDisconnected), true},
		{"logoff", fmt.Errorf("%w: logoff", rdp.ErrDisconnected), false},
		{"redirect", rdp.ErrServerRedirect, false},
		{"refused password", refused, false},
		{"refused password on the last attempt", fmt.Errorf("%w after 3 attempts: %w", rdp.ErrReconnectFailed, refused), false},
		{"loss after the password was sent", fmt.Errorf("%w: %w: %w", rdp.ErrAuthFailed, nla.ErrCredentialsSent, io.EOF), false},
		{"loss before the password was sent", fmt.Errorf("%w: %w", rdp.ErrAuthFailed, io.EOF), true},
		{"invalid options", fmt.Errorf("%w: %w", errCreateClient, errors.New("no host")), false},
	} {
		on, off := newFailureHandling([]ViewerOption{AllowRetry(nil)}), newFailureHandling(nil)
		if got := on.mayRetry(tt.cause); got != tt.want {
			t.Errorf("%s: retry %t, want %t", tt.name, got, tt.want)
		}
		if off.mayRetry(tt.cause) {
			t.Errorf("%s: retry without AllowRetry", tt.name)
		}
	}
}
