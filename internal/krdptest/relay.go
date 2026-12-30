package krdptest

import (
	"context"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"
)

// Relay forwards connections on a loopback port to the desktop, so that
// a test can drop a viewer's connection without reaching into its client.
type Relay struct {
	// Port is where the relay listens on 127.0.0.1.
	Port int
	// target is the address the relay forwards to.
	target string
	// mu guards conns.
	mu sync.Mutex
	// conns holds the client's end of each forwarded connection. Closing
	// it ends the copying, which closes the desktop's end.
	conns []net.Conn
}

// Relay starts a relay to the desktop's port. It stops with the test.
func (s *Server) Relay() *Relay {
	s.t.Helper()
	return newRelay(s.t, net.JoinHostPort("127.0.0.1", strconv.Itoa(s.Port)))
}

// newRelay listens on a free loopback port and forwards to target.
func newRelay(t *testing.T, target string) *Relay {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var config net.ListenConfig
	listener, err := config.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		cancel()
		t.Fatalf("relay to %s: %v", target, err)
	}
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		cancel()
		t.Fatalf("relay to %s listens on %v", target, listener.Addr())
	}
	r := &Relay{Port: address.Port, target: target}
	t.Cleanup(func() {
		cancel()
		_ = listener.Close()
		r.Cut()
	})
	go r.accept(ctx, listener)
	return r
}

// accept forwards each connection until the listener closes. ctx ends
// with the test and stops connections still being made.
func (r *Relay) accept(ctx context.Context, listener net.Listener) {
	for {
		in, err := listener.Accept()
		if err != nil {
			return
		}
		go r.forward(ctx, in)
	}
}

// forward copies both ways between a client and the target. When either
// side ends, it closes both: RDP has no use for a half-open connection.
func (r *Relay) forward(ctx context.Context, in net.Conn) {
	var dialer net.Dialer
	out, err := dialer.DialContext(ctx, "tcp", r.target)
	if err != nil {
		_ = in.Close()
		return
	}
	r.mu.Lock()
	r.conns = append(r.conns, in)
	r.mu.Unlock()
	if ctx.Err() != nil { // the test ended while this connection was made
		r.Cut()
	}
	go pipe(out, in)
	pipe(in, out)
}

// pipe copies src to dst until either ends, then closes both.
func pipe(dst, src net.Conn) {
	_, _ = io.Copy(dst, src)
	_ = dst.Close()
	_ = src.Close()
}

// Cut closes every connection the relay forwards, as a network that
// drops them does. Connections made afterwards get through again.
func (r *Relay) Cut() {
	r.mu.Lock()
	conns := r.conns
	r.conns = nil
	r.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}
