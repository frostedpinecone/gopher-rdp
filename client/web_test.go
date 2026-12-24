package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// connectViewer makes the web viewer at base connect by opening the tab of
// its first display. It returns the tab's WebSocket and what to read it
// through.
func connectViewer(t *testing.T, base string) (net.Conn, *bufio.Reader) {
	t.Helper()
	return openViewerTab(t, base, "")
}

// openViewerTab opens the tab of the first display of the web viewer at
// base, with the session token the program printed, if any.
func openViewerTab(t *testing.T, base, token string) (net.Conn, *bufio.Reader) {
	t.Helper()
	addr := strings.TrimPrefix(base, "http://")
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if token != "" {
		token = "&token=" + token
	}
	req := "GET /ws?monitor=0&w=320&h=240" + token + " HTTP/1.1\r\nHost: " + addr + "\r\nUpgrade: websocket\r\n" +
		"Connection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	resp, err := http.ReadResponse(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade answered %d", resp.StatusCode)
	}
	return conn, r
}

// TestWebSessionLog runs the web viewer with one and with two monitors
// against the shared fake server through a lost connection, its
// recovery and a logoff, and checks the lines the CLI prints.
func TestWebSessionLog(t *testing.T) {
	for _, tc := range []struct {
		name     string
		monitors []rdp.MonitorConfig
	}{
		{"one monitor", nil},
		{"two monitors", []rdp.MonitorConfig{{Width: 320, Height: 240, Primary: true}, {X: 320, Width: 320, Height: 240}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := webSessionLines(t, tc.monitors)
			if len(got) != 4 || got[0] != "Connection lost, reconnecting..." ||
				!strings.HasPrefix(got[1], "Reconnect attempt 1 of 3 in ") || got[2] != "Reconnected" ||
				!strings.HasPrefix(got[3], "Disconnected by server: ") || !strings.Contains(got[3], "0x0000000C") {
				t.Errorf("CLI lines %q, want the loss, one attempt, the recovery and the logoff", got)
			}
		})
	}
}

// webSessionLines runs a web viewer session through a drop, a recovery
// and a logoff, and returns the CLI's lines.
func webSessionLines(t *testing.T, monitors []rdp.MonitorConfig) []string {
	t.Helper()
	srv := rdptest.Listen(t)
	opts := rdp.DefaultOptions()
	opts.Host, opts.Port = "127.0.0.1", srv.Port()
	opts.AutoReconnect, opts.MaxReconnectAttempts = true, 3
	opts.HeartbeatTimeout = 0
	session := &sessionLog{done: make(chan struct{})}
	return sessionMessages(t, func() {
		handler, done := webViewer(opts, monitors, slog.New(slog.DiscardHandler), session, false)
		viewer := httptest.NewServer(handler)
		defer viewer.Close()
		connectViewer(t, viewer.URL)
		first := srv.Next(t, 10*time.Second)
		client := session.client.Load()
		if client == nil {
			t.Fatal("the CLI never saw the viewer's client")
		}
		recovered := make(chan struct{})
		announce := client.GetOnReconnected()
		client.OnReconnected(func() {
			announce()
			close(recovered)
		})
		if err := first.Raw.Close(); err != nil {
			t.Fatal(err)
		}
		second := srv.Next(t, 10*time.Second)
		select {
		case <-recovered:
		case <-time.After(10 * time.Second):
			t.Fatal("no recovery")
		}
		logoff := rdptest.ShareData(pdu.PDUType2SetErrorInfo, 0, binary.LittleEndian.AppendUint32(nil, 0x0C))
		if _, err := second.TLS.Write(logoff); err != nil {
			t.Fatal(err)
		}
		if err := second.Raw.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the session went on after a logoff")
		}
		if cause := session.cause(); !errors.Is(cause, rdp.ErrDisconnected) {
			t.Errorf("the session ended with %v, want the server's disconnect", cause)
		}
		session.end(session.cause(), "Disconnected (web viewer closed)")
	})
}

// webMonitors are the monitor layouts the web viewer is tested with.
var webMonitors = map[string][]rdp.MonitorConfig{
	"one monitor":  nil,
	"two monitors": {{Width: 320, Height: 240, Primary: true}, {X: 320, Width: 320, Height: 240}},
}

// waitDone waits until a web viewer stops.
func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the web viewer goes on")
	}
}

// expectLines checks the CLI's lines by their beginnings.
func expectLines(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.EqualFunc(got, want, strings.HasPrefix) {
		t.Errorf("CLI lines %q, want lines that begin with %q", got, want)
	}
}

// TestWebRetry loses a session that does not reconnect. The CLI says how
// to go on, a Retry from the tab starts another session, whose end the CLI
// reports too, and the exit code is that of the last session.
func TestWebRetry(t *testing.T) {
	for name, monitors := range webMonitors {
		t.Run(name, func(t *testing.T) {
			srv := rdptest.Listen(t)
			opts := rdp.DefaultOptions()
			opts.Host, opts.Port, opts.HeartbeatTimeout = "127.0.0.1", srv.Port(), 0
			session := &sessionLog{done: make(chan struct{})}
			got := sessionMessages(t, func() {
				handler, done := webViewer(opts, monitors, slog.New(slog.DiscardHandler), session, false)
				viewer := httptest.NewServer(handler)
				defer viewer.Close()
				tab, messages := connectViewer(t, viewer.URL)
				if err := srv.Next(t, 10*time.Second).Raw.Close(); err != nil {
					t.Fatal(err)
				}
				<-session.client.Load().SessionDone()
				if code := session.exitCode(); code != 1 {
					t.Errorf("exit code %d after a lost session, want 1", code)
				}
				if err := tab.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
					t.Fatal(err)
				}
				for offer := ""; !strings.HasSuffix(offer, `"retry":true}`); {
					part, err := messages.ReadString('}')
					if err != nil {
						t.Fatalf("waiting for the offer to retry: %v", err)
					}
					offer = part
				}
				// Masked with zeros: Retry at 320x240.
				if _, err := tab.Write([]byte{0x82, 0x85, 0, 0, 0, 0, 0x10, 0x40, 1, 0xF0, 0}); err != nil {
					t.Fatal(err)
				}
				next := srv.Next(t, 10*time.Second)
				logoff := rdptest.ShareData(pdu.PDUType2SetErrorInfo, 0, binary.LittleEndian.AppendUint32(nil, 0x0C))
				if _, err := next.TLS.Write(logoff); err != nil {
					t.Fatal(err)
				}
				if err := next.Raw.Close(); err != nil {
					t.Fatal(err)
				}
				waitDone(t, done)
				session.end(session.cause(), "Disconnected (web viewer closed)")
			})
			expectLines(t, got, "Disconnected: ", "Press Retry in the browser", "Disconnected by server: ")
			if code := session.exitCode(); code != 0 {
				t.Errorf("exit code %d after a logoff, want 0", code)
			}
		})
	}
}

// TestWebExitOnDisconnect loses a session, and fails to start one, with
// -exit-on-disconnect. The web viewer stops by itself with exit code 1.
func TestWebExitOnDisconnect(t *testing.T) {
	for name, monitors := range webMonitors {
		for _, how := range []string{"lost", "not started"} {
			t.Run(name+"/"+how, func(t *testing.T) {
				srv := rdptest.Listen(t)
				opts := rdp.DefaultOptions()
				opts.Host, opts.Port, opts.HeartbeatTimeout = "127.0.0.1", srv.Port(), 0
				want := "Disconnected: "
				if how == "not started" {
					ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
					if err != nil {
						t.Fatal(err)
					}
					if addr, ok := ln.Addr().(*net.TCPAddr); ok {
						opts.Port = addr.Port
					}
					if err := ln.Close(); err != nil {
						t.Fatal(err)
					}
					want = "Connection failed: dial tcp "
					if len(monitors) > 1 {
						want = "Connection failed: RDP connect: "
					}
				}
				session := &sessionLog{done: make(chan struct{})}
				got := sessionMessages(t, func() {
					handler, done := webViewer(opts, monitors, slog.New(slog.DiscardHandler), session, true)
					viewer := httptest.NewServer(handler)
					defer viewer.Close()
					connectViewer(t, viewer.URL)
					if how == "lost" {
						if err := srv.Next(t, 10*time.Second).Raw.Close(); err != nil {
							t.Fatal(err)
						}
					}
					waitDone(t, done)
					session.end(session.cause(), "Disconnected (web viewer closed)")
				})
				expectLines(t, got, want)
				if code := session.exitCode(); code != 1 {
					t.Errorf("exit code %d, want 1", code)
				}
			})
		}
	}
}
