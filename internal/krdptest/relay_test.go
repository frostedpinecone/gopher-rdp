package krdptest

import (
	"errors"
	"io"
	"net"
	"strconv"
	"testing"
	"time"
)

// echoServer accepts connections on loopback and sends back what it
// reads. It reports on ended each time a connection's peer closes it.
func echoServer(t *testing.T) (address string, ended <-chan struct{}) {
	t.Helper()
	var config net.ListenConfig
	listener, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	done := make(chan struct{}, 8)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(conn, conn)
				_ = conn.Close()
				done <- struct{}{}
			}()
		}
	}()
	return listener.Addr().String(), done
}

// relayed connects through the relay and checks that text comes back.
func relayed(t *testing.T, r *Relay, text string) net.Conn {
	t.Helper()
	var dialer net.Dialer
	conn, err := dialer.DialContext(t.Context(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(r.Port)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte(text)); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(text))
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != text {
		t.Fatalf("through the relay: got %q, error %v, want %q", got, err, text)
	}
	return conn
}

// TestRelayCut checks that a relay forwards both ways, that Cut ends a
// connection for both the client and the target, and that a connection
// made afterwards gets through.
func TestRelayCut(t *testing.T) {
	target, ended := echoServer(t)
	r := newRelay(t, target)
	first := relayed(t, r, "before the cut")
	select {
	case <-ended:
		t.Fatal("the target lost its connection before the cut")
	default:
	}
	r.Cut()
	n, err := first.Read(make([]byte, 1))
	if err == nil {
		t.Fatalf("the client read %d bytes after the cut", n)
	}
	if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
		t.Fatal("the client's connection stayed open after the cut")
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the target's connection stayed open after the cut")
	}
	relayed(t, r, "after the cut")
}
