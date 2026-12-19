package main

import (
	"encoding/binary"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// TestWebSessionLog runs the single-tab web viewer against the shared
// fake server through a lost connection, its recovery and a logoff,
// and checks the lines the CLI prints.
func TestWebSessionLog(t *testing.T) {
	srv := rdptest.Listen(t)
	opts := rdp.DefaultOptions()
	opts.Host, opts.Port = "127.0.0.1", srv.Port()
	opts.AutoReconnect, opts.MaxReconnectAttempts = true, 3
	opts.HeartbeatTimeout = 0
	session := &sessionLog{done: make(chan struct{})}
	got := sessionMessages(t, func() {
		handler, done := webViewer(opts, nil, slog.New(slog.DiscardHandler), session)
		viewer := httptest.NewServer(handler)
		defer viewer.Close()
		// A request without an upgrade still connects the viewer.
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, viewer.URL+"/ws?w=320&h=240", nil)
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
	if len(got) != 4 || got[0] != "Connection lost, reconnecting..." ||
		!strings.HasPrefix(got[1], "Reconnect attempt 1 of 3 in ") || got[2] != "Reconnected" ||
		!strings.HasPrefix(got[3], "Disconnected by server: ") || !strings.Contains(got[3], "0x0000000C") {
		t.Errorf("CLI lines %q, want the loss, one attempt, the recovery and the logoff", got)
	}
}
