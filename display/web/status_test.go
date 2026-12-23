package web

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// nextAttempt reads the tab's status of a reconnect attempt, failing on
// another status.
func nextAttempt(t *testing.T, tab net.Conn) attemptStatus {
	t.Helper()
	msg := nextMessage(t, tab, wsMsgStatus)
	var a attemptStatus
	if msg[1] != statusAttempt {
		t.Fatalf("status %#x, want an attempt", msg)
	}
	if err := json.Unmarshal(msg[2:], &a); err != nil {
		t.Fatalf("attempt %q: %v", msg[2:], err)
	}
	return a
}

// expectEnd reads the tab's messages up to the last one and checks what
// it says about the end. detail is a part of the detail, or empty when
// the message must have none.
func expectEnd(t *testing.T, tab net.Conn, title, reason, detail string, byUser bool) {
	t.Helper()
	msg := nextMessage(t, tab, wsMsgDisconnect)
	var end endStatus
	if err := json.Unmarshal(msg[1:], &end); err != nil {
		t.Fatalf("end %q: %v", msg[1:], err)
	}
	if end.Title != title || end.Reason != reason || end.ByUser != byUser ||
		(detail == "") != (end.Detail == "") || !strings.Contains(end.Detail, detail) {
		t.Errorf("the tab was told %+v, want title %q, reason %q, a detail with %q, by the user: %t", end, title, reason, detail, byUser)
	}
}

// expectDone waits for the end of a viewer's session.
func expectDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the session went on")
	}
}

// firstOnly forwards the first connection to srv. It keeps each later one
// open without an answer, or closes it if refuse is set, and reports it on
// the returned channel. It returns its port.
func firstOnly(t *testing.T, srv *rdptest.Server, refuse bool) (port int, later <-chan struct{}) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	reports := make(chan struct{}, 16)
	forward := func(client net.Conn) {
		opts := recoveryOptions(srv)
		server, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", net.JoinHostPort(opts.Host, strconv.Itoa(opts.Port)))
		if err != nil {
			t.Error(err)
			return
		}
		go func() {
			_, _ = io.Copy(server, client)
			_ = server.Close()
		}()
		_, _ = io.Copy(client, server)
		_ = client.Close()
	}
	go func() {
		for i := 0; ; i++ {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			switch {
			case i == 0:
				go forward(conn)
				continue
			case refuse:
				_ = conn.Close()
			default:
				t.Cleanup(func() { _ = conn.Close() })
			}
			reports <- struct{}{}
		}
	}()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listening on %v", ln.Addr())
	}
	return addr.Port, reports
}

// startViewer starts a viewer with one monitor or two that connects with
// opts, and opens its first tab. It returns the tab, the end of the session
// and the client.
func startViewer(t *testing.T, opts *rdp.Options, monitors int) (net.Conn, <-chan struct{}, *atomic.Pointer[rdp.Client]) {
	t.Helper()
	var client atomic.Pointer[rdp.Client]
	handler, done := NewAutoWebHandler(opts, func(c *rdp.Client) { client.Store(c) })
	if monitors > 1 {
		d := NewDispatcher(opts, []MonitorRect{{Index: 0, Primary: true}, {Index: 1}}, slog.New(slog.DiscardHandler),
			rdp.KeyboardScancode, func(c *rdp.Client) { client.Store(c) })
		t.Cleanup(d.Close)
		handler, done = NewMultiMonitorHandler(d), d.Done()
	}
	viewer := httptest.NewServer(handler)
	t.Cleanup(viewer.Close)
	tab := dialWebSocket(t, viewer.URL, "/ws?monitor=0&w=320&h=240")
	t.Cleanup(func() { _ = tab.Close() })
	return tab, done, &client
}

// viewerKinds are the numbers of monitors the end of a session is tested
// with.
var viewerKinds = map[string]int{"one monitor": 1, "two monitors": 2}

// TestTabCancelReconnect cancels a reconnect while the client waits for
// its next attempt and while an attempt gets no answer. The session ends
// with the user as its cause, which the tab is told.
func TestTabCancelReconnect(t *testing.T) {
	for kind, monitors := range viewerKinds {
		for _, during := range []string{"wait", "attempt"} {
			t.Run(kind+"/"+during, func(t *testing.T) {
				t.Parallel()
				srv := rdptest.Listen(t)
				port, later := firstOnly(t, srv, during == "wait")
				opts := recoveryOptions(srv)
				opts.Port = port
				tab, done, client := startViewer(t, opts, monitors)
				first := srv.Next(t, 10*time.Second)
				tabReady(t, first)
				if err := first.Raw.Close(); err != nil {
					t.Fatal(err)
				}
				if got := nextStatus(t, tab); got != statusReconnecting {
					t.Fatalf("status at the loss %d, want reconnecting", got)
				}
				if a := nextAttempt(t, tab); a.Number != 1 || a.Limit != 3 || a.Delay < 500 || a.Delay > 1000 || !strings.HasSuffix(a.Error, "EOF.") {
					t.Errorf("first attempt %+v, want 1 of 3 in 500 to 1000 ms after an EOF", a)
				}
				<-later
				if during == "wait" {
					if a := nextAttempt(t, tab); a.Number != 2 {
						t.Errorf("attempt %d, want 2", a.Number)
					}
				}
				if err := sendClientFrame(tab, wsBinary, []byte{inputCancel}); err != nil {
					t.Fatal(err)
				}
				expectEnd(t, tab, "Disconnected", "You stopped reconnecting to the remote computer.", "", true)
				expectDone(t, done)
				if cause := client.Load().DisconnectCause(); !errors.Is(cause, display.ErrReconnectCanceled) {
					t.Errorf("the session ended with %v, want the cancel", cause)
				}
				select {
				case <-later:
					t.Error("the client dialed again after the cancel")
				case <-time.After(1500 * time.Millisecond): // attempt 2 would dial within a second
				}
			})
		}
	}
}

// TestTabLateCancel cancels while the client is connected, as a click
// does that crosses the end of a reconnect. The session goes on.
func TestTabLateCancel(t *testing.T) {
	srv := rdptest.Listen(t)
	tab, done := openTab(t, srv, &observer{})
	first := srv.Next(t, 10*time.Second)
	tabReady(t, first)
	if err := sendClientFrame(tab, wsBinary, []byte{inputCancel}); err != nil {
		t.Fatal(err)
	}
	pressKey(t, tab, 0x11)
	writeServer(t, first.TLS, rdptest.Frame(0, 0, 0x31))
	nextMessage(t, tab, wsMsgBitmap, wsMsgDisconnect)
	select {
	case <-done:
		t.Error("the session ended")
	default:
	}
}

// TestTabToldBeforeDone logs a session off while the tab's last message
// cannot go out yet. The session's end is announced only once it has:
// the CLI exits on it, which would cut the message off.
func TestTabToldBeforeDone(t *testing.T) {
	srv := rdptest.Listen(t)
	v := &autoViewer{opts: recoveryOptions(srv), log: slog.New(slog.DiscardHandler), done: make(chan struct{})}
	viewer := httptest.NewServer(http.HandlerFunc(v.serveWS))
	t.Cleanup(viewer.Close)
	tab := dialWebSocket(t, viewer.URL, "/ws?w=320&h=240")
	t.Cleanup(func() { _ = tab.Close() })
	first := srv.Next(t, 10*time.Second)
	tabReady(t, first)
	writing := &v.tab.session.Load().conn.wmu
	writing.Lock()
	writeServer(t, first.TLS, rdptest.ShareData(pdu.PDUType2SetErrorInfo, 0, binary.LittleEndian.AppendUint32(nil, 0x0C)))
	if err := first.Raw.Close(); err != nil {
		t.Fatal(err)
	}
	<-v.client.SessionDone()
	select {
	case <-v.done:
		t.Error("the end was announced before the tab was told")
	case <-time.After(300 * time.Millisecond):
	}
	writing.Unlock()
	expectEnd(t, tab, "Disconnected", "The remote computer ended the session.", "(ERRINFO_LOGOFF_BY_USER).", false)
	expectDone(t, v.done)
}

// TestTabEndReason ends sessions in several ways and checks what the tab
// is told.
func TestTabEndReason(t *testing.T) {
	for kind, monitors := range viewerKinds {
		t.Run(kind+"/logoff", func(t *testing.T) {
			t.Parallel()
			srv := rdptest.Listen(t)
			tab, done, _ := startViewer(t, recoveryOptions(srv), monitors)
			first := srv.Next(t, 10*time.Second)
			tabReady(t, first)
			writeServer(t, first.TLS, rdptest.ShareData(pdu.PDUType2SetErrorInfo, 0, binary.LittleEndian.AppendUint32(nil, 0x0C)))
			if err := first.Raw.Close(); err != nil {
				t.Fatal(err)
			}
			expectEnd(t, tab, "Disconnected", "The remote computer ended the session.", "(ERRINFO_LOGOFF_BY_USER).", false)
			expectDone(t, done)
		})
		t.Run(kind+"/exhausted", func(t *testing.T) {
			t.Parallel()
			srv := rdptest.Listen(t)
			opts := recoveryOptions(srv)
			opts.Port, _ = firstOnly(t, srv, true)
			opts.MaxReconnectAttempts = 1
			tab, done, _ := startViewer(t, opts, monitors)
			first := srv.Next(t, 10*time.Second)
			tabReady(t, first)
			if err := first.Raw.Close(); err != nil {
				t.Fatal(err)
			}
			expectEnd(t, tab, "Disconnected", "The connection to the remote computer was lost and could not be restored.", "after 1 attempts", false)
			expectDone(t, done)
		})
		t.Run(kind+"/no connection", func(t *testing.T) {
			t.Parallel()
			ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			opts := rdp.DefaultOptions()
			opts.Host = "127.0.0.1"
			if addr, ok := ln.Addr().(*net.TCPAddr); ok {
				opts.Port = addr.Port
			}
			if err := ln.Close(); err != nil {
				t.Fatal(err)
			}
			tab, _, _ := startViewer(t, opts, monitors)
			expectEnd(t, tab, "Could not connect", "This page could not open the session.", "dial tcp 127.0.0.1:", false)
		})
	}
}
