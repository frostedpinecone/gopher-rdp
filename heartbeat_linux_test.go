package rdp

import (
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
)

// TestHeartbeatQuietServer connects over TCP to a server that says nothing.
// The session goes on for several heartbeat timeouts while the server's
// computer acknowledges what the client sends, and ends once it no
// longer does. The server's end then drops every segment before TCP sees
// it, as a network that went away does.
func TestHeartbeatQuietServer(t *testing.T) {
	const timeout = time.Second
	for _, wrapped := range []bool{false, true} {
		name := map[bool]string{false: "TCP", true: "wrapped TCP"}[wrapped]
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conn, server := tcpPair(t)
			opts := DefaultOptions()
			opts.Host, opts.HeartbeatTimeout, opts.AutoReconnect, opts.Logger = "example.invalid", timeout, false, discardLogger
			c, err := NewClient(opts)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.conn = conn
			if wrapped {
				c.conn = wrappedConn{conn}
			}
			c.tpktConn = tpkt.NewConn(c.conn, discardLogger)
			c.userChannelID, c.ioChannelID = 1006, rdptest.IOChannel
			go func() { _, _ = io.Copy(io.Discard, server) }()
			if err := c.startSession(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-c.Done():
				t.Fatalf("the session ended with a quiet server: %v", c.DisconnectCause())
			case <-time.After(3 * timeout):
			}

			dropSegments(t, server)
			select {
			case <-c.Done():
			case <-time.After(4 * timeout):
				t.Fatal("the session goes on without the server")
			}
			if cause := c.DisconnectCause(); !errors.Is(cause, ErrHeartbeatTimeout) {
				t.Errorf("the session ended with %v, want the heartbeat timeout", cause)
			}
		})
	}
}

// TestSinceAcknowledged asks about connections that cannot tell.
func TestSinceAcknowledged(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	defer client.Close()
	if ago, ok := sinceAcknowledged(client); ok {
		t.Errorf("a pipe acknowledged %v ago", ago)
	}
	conn, _ := tcpPair(t)
	if _, ok := sinceAcknowledged(conn); !ok {
		t.Error("an open TCP connection does not tell")
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if ago, ok := sinceAcknowledged(conn); ok {
		t.Errorf("a closed connection acknowledged %v ago", ago)
	}
}

// wrappedConn hides a connection as TLS does.
type wrappedConn struct{ net.Conn }

// NetConn returns the connection.
func (w wrappedConn) NetConn() net.Conn { return w.Conn }

// tcpPair returns both ends of a loopback connection.
func tcpPair(t *testing.T) (client net.Conn, server *net.TCPConn) {
	t.Helper()
	var config net.ListenConfig
	l, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var dialer net.Dialer
	client, err = dialer.DialContext(t.Context(), "tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	accepted, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = accepted.Close() })
	server, ok := accepted.(*net.TCPConn)
	if !ok {
		t.Fatalf("accepted a %T", accepted)
	}
	return client, server
}

// dropSegments makes the kernel drop what arrives for conn before TCP can
// acknowledge it: it asks for a time to live of 255, which only packets that
// were sent with it still have, and the other end sends with less.
func dropSegments(t *testing.T, conn *net.TCPConn) {
	t.Helper()
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var optErr error
	err = raw.Control(func(fd uintptr) {
		optErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MINTTL, 255)
	})
	if err != nil || optErr != nil {
		t.Fatalf("dropping segments: %v, %v", err, optErr)
	}
}
