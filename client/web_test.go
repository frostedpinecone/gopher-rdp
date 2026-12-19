package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// connectViewer makes the web viewer at base connect: with one monitor a
// plain request to /ws does, with several a tab must attach over a
// WebSocket, which is returned.
func connectViewer(t *testing.T, base string, monitors int) net.Conn {
	t.Helper()
	if monitors <= 1 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/ws?w=320&h=240", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatal(err)
		}
		return nil
	}
	addr := strings.TrimPrefix(base, "http://")
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	req := "GET /ws?monitor=0&w=320&h=240 HTTP/1.1\r\nHost: " + addr + "\r\nUpgrade: websocket\r\n" +
		"Connection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade answered %d", resp.StatusCode)
	}
	return conn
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
		handler, done := webViewer(opts, monitors, slog.New(slog.DiscardHandler), session)
		viewer := httptest.NewServer(handler)
		defer viewer.Close()
		connectViewer(t, viewer.URL, len(monitors))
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
