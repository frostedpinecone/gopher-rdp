package rdp

import (
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
)

// TestStallReported keeps a client sending to a quiet server over TCP.
// While the server's computer acknowledges, nothing is reported. Once its
// end drops every segment, as a network that went away does, the client
// reports the stall after its limit, and the recovery when segments pass
// again. A stall that the connection's end interrupts is reported over.
func TestStallReported(t *testing.T) {
	t.Parallel()
	const heartbeat = 4 * time.Second
	limit := stallLimit(heartbeat)
	conn, server := tcpPair(t)
	opts := DefaultOptions()
	opts.Host, opts.HeartbeatTimeout, opts.AutoReconnect, opts.Logger = "example.invalid", heartbeat, false, discardLogger
	c, err := NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.conn = conn
	c.tpktConn = tpkt.NewConn(c.conn, discardLogger)
	c.userChannelID, c.ioChannelID = 1006, rdptest.IOChannel
	reports := make(chan bool, 8)
	c.OnStall(func(stalled bool) { reports <- stalled })
	go func() { _, _ = io.Copy(io.Discard, server) }()
	if err := c.startSession(); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	defer close(stop)
	go movePointer(c, stop)

	// expect waits for the next report and returns how long it took.
	expect := func(want bool, within time.Duration) time.Duration {
		t.Helper()
		start := time.Now()
		select {
		case got := <-reports:
			if got != want || c.Stalled() != want {
				t.Fatalf("reported stalled=%v with Stalled()=%v, want %v", got, c.Stalled(), want)
			}
		case <-time.After(within):
			t.Fatalf("no report of stalled=%v within %v", want, within)
		}
		return time.Since(start)
	}

	select {
	case got := <-reports:
		t.Fatalf("reported stalled=%v while the server's computer acknowledges", got)
	case <-time.After(limit * 3 / 2):
	}
	setMinTTL(t, server, 255)
	if took := expect(true, 3*limit); took < limit*3/4 {
		t.Errorf("reported the stall after %v, before the limit of %v", took, limit)
	}
	setMinTTL(t, server, 1)
	// TCP sends again only when its timer, which doubled meanwhile, runs out.
	expect(false, heartbeat-limit)
	select {
	case <-c.Done():
		t.Fatalf("the session ended after the recovery: %v", c.DisconnectCause())
	default:
	}

	setMinTTL(t, server, 255)
	expect(true, 3*limit)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	expect(false, time.Second)
	if cause := c.DisconnectCause(); cause != nil && !errors.Is(cause, net.ErrClosed) {
		t.Errorf("the session ended with %v, want the local close", cause)
	}
}

// movePointer sends a pointer move every 20 ms until stop closes or the
// session ends, as a user who keeps working does.
func movePointer(c *Client, stop <-chan struct{}) {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-c.Done():
			return
		case <-ticker.C:
			_ = c.SendMouse(10, 10, pdu.PtrFlagsMove)
		}
	}
}

// setMinTTL makes the kernel drop what arrives for conn before TCP can
// acknowledge it, with a time to live of 255 that the other end does not
// send with, or lets it pass again with 1.
func setMinTTL(t *testing.T, conn *net.TCPConn, ttl int) {
	t.Helper()
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var optErr error
	err = raw.Control(func(fd uintptr) {
		optErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MINTTL, ttl)
	})
	if err != nil || optErr != nil {
		t.Fatalf("setting the minimum time to live: %v, %v", err, optErr)
	}
}
