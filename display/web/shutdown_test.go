package web

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// TestWebSocketShutdown checks which writes are attempted and which
// errors survive when several paths close the same connection.
func TestWebSocketShutdown(t *testing.T) {
	tests := []struct {
		name        string
		errDeadline error
		errWrite    error
		errClose    error
		wantLog     string
	}{
		{"success", nil, nil, nil, ""},
		{"deadline", net.ErrClosed, nil, nil, "disconnect deadline failed"},
		{"write", nil, io.ErrShortWrite, nil, "disconnect write failed"},
		{"close", nil, nil, io.ErrClosedPipe, "WebSocket close failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logs, nil))
			c := &recordingConn{errDeadline: tt.errDeadline, errWrite: tt.errWrite, errClose: tt.errClose}
			conn := &wsConn{Conn: c, done: make(chan struct{})}
			conn.shutdown(log, []byte{wsMsgDisconnect})
			conn.shutdown(log, []byte{wsMsgDisconnect})
			if c.deadlines != 1 || c.closes != 1 {
				t.Fatalf("deadlines = %d, closes = %d, want one each", c.deadlines, c.closes)
			}
			if _, err := conn.Write([]byte{1}); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("write after shutdown = %v, want closed connection", err)
			}
			if tt.errDeadline != nil {
				if len(c.writes) != 0 {
					t.Fatalf("attempted an unbounded write: %x", c.writes)
				}
			} else if len(c.writes) != 1 || !bytes.Equal(c.writes[0], []byte{0x82, 1, 3}) {
				t.Fatalf("expected one disconnect frame, got %x", c.writes)
			}
			if err := errors.Join(tt.errDeadline, tt.errWrite, tt.errClose); err != nil {
				if !strings.Contains(logs.String(), tt.wantLog) || !strings.Contains(logs.String(), err.Error()) {
					t.Fatalf("expected %s with cause %v, got %q", tt.wantLog, err, logs.String())
				}
			} else if logs.Len() != 0 {
				t.Fatalf("unexpected shutdown log: %s", &logs)
			}
		})
	}
}

// TestMonitorWriteFailureReleasesReader holds a partial frame open while
// the server's outbound clipboard write fails on an expired deadline.
func TestMonitorWriteFailureReleasesReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		log := slog.New(slog.NewTextHandler(&logs, nil))
		opts := rdp.DefaultOptions()
		opts.Host = "unused.invalid"
		client, err := rdp.NewClient(opts)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		d := NewDispatcher(opts, []MonitorRect{{Width: 8, Height: 8}}, log, rdp.KeyboardScancode, nil)
		d.client = client // Attach to an existing client without dialing.
		server, peer := net.Pipe()
		defer peer.Close()
		defer server.Close()
		conn := &wsConn{Conn: server, br: bufio.NewReader(server), done: make(chan struct{})}
		result := make(chan error, 1)
		go func() { result <- d.Attach(0, conn, 8, 8) }()
		// The stand-in client has no live connection. Read its initial
		// status so the session can start reading the partial frame.
		if got := nextMessage(t, peer, wsMsgAttached); !bytes.Equal(got, []byte{wsMsgAttached, statusReconnecting}) {
			t.Fatalf("attachment with no live connection: %x", got)
		}
		if err := peer.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := peer.Write([]byte{0x82}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if d.sessions[0] == nil {
			t.Fatal("reader exited before the failed write")
		}
		if err := server.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
		d.sessions[0].clipCh <- "test"
		synctest.Wait()
		if !strings.Contains(logs.String(), "WebSocket clipboard write error") {
			t.Fatalf("clipboard write did not fail as expected: %s", &logs)
		}
		select {
		case err := <-result:
			if err != nil || d.sessions[0] != nil {
				t.Fatalf("monitor did not detach cleanly, error %v", err)
			}
		default:
			t.Fatal("reader still waiting for the rest of the frame after a failed write")
		}
	})
}

// TestDispatcherCloseDeadline checks that a silent browser cannot hold
// shutdown open, even when it never reads the disconnect frame.
func TestDispatcherCloseDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		log := slog.New(slog.NewTextHandler(&logs, nil))
		server, peer := net.Pipe()
		defer peer.Close()
		defer server.Close()
		d := NewDispatcher(rdp.DefaultOptions(), []MonitorRect{{}}, log, rdp.KeyboardScancode, nil)
		conn := &wsConn{Conn: server, done: make(chan struct{})}
		d.sessions[0] = &monitorSession{
			browserControls: browserControls{conn: conn, log: log},
		}
		go d.Close()
		synctest.Wait()
		select {
		case <-d.Done():
			t.Fatal("dispatcher finished before the pending write timed out")
		default:
		}
		time.Sleep(6 * time.Second)
		synctest.Wait()
		select {
		case <-d.Done():
			if !strings.Contains(logs.String(), "disconnect write failed") {
				t.Fatalf("missing disconnect error: %s", &logs)
			}
		default:
			t.Fatal("dispatcher still waiting for a silent viewer after the write deadline")
		}
		if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("connection still open after shutdown: %v", err)
		}
	})
}
