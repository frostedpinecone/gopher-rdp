package rdptest

import (
	"crypto/tls"
	"net"
	"sync"
	"testing"
	"time"
)

// Server answers every connection to a loopback port with [Handshake]'s
// sequence and the Font Map that ends finalization, so each client
// reaches the connected state. A dropped client that reconnects gets a
// new [Session].
type Server struct {
	ln      net.Listener
	cert    tls.Certificate
	demand  []byte // the Demand Active each handshake sends
	results chan result
	done    chan struct{}
	wg      sync.WaitGroup

	mu    sync.Mutex
	conns []net.Conn // every accepted connection, closed when the test ends
}

// Session is one connection whose handshake completed. Read TLS for
// what the client sends after finalization, and close Raw to drop the
// connection without a TLS close_notify, as a lost network does.
// ConnectInitial holds the client's MCS Connect Initial, from which
// [ClientMonitors] reads the monitors it announced.
type Session struct {
	TLS            *tls.Conn
	Raw            net.Conn
	ConnectInitial []byte
}

// result is the outcome of one connection's handshake.
type result struct {
	session *Session
	err     error
}

// Listen starts a server on 127.0.0.1 that runs until the test ends.
// Its Demand Active offers no desktop size, so a client keeps the one it
// asked for.
func Listen(tb testing.TB) *Server {
	tb.Helper()
	return listen(tb, DemandActive())
}

// ListenDesktop starts a server like [Listen] whose Demand Active offers
// a width×height desktop, as a server that chooses its own size does.
func ListenDesktop(tb testing.TB, width, height uint16) *Server {
	tb.Helper()
	return listen(tb, DesktopDemandActive(width, height, 32))
}

// listen starts a server whose handshakes send demand.
func listen(tb testing.TB, demand []byte) *Server {
	tb.Helper()
	ln, err := (&net.ListenConfig{}).Listen(tb.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	s := &Server{ln: ln, cert: Certificate(tb), demand: demand, results: make(chan result, 8), done: make(chan struct{})}
	s.wg.Go(s.accept)
	tb.Cleanup(s.close)
	return s
}

// Port returns the port the server listens on.
func (s *Server) Port() int {
	addr, ok := s.ln.Addr().(*net.TCPAddr)
	if !ok {
		return 0
	}
	return addr.Port
}

// Next waits up to timeout for the next connection's handshake and
// returns its session. It fails the test when the handshake fails or no
// connection arrives in time.
func (s *Server) Next(tb testing.TB, timeout time.Duration) *Session {
	tb.Helper()
	select {
	case r := <-s.results:
		if r.err != nil {
			tb.Fatalf("rdptest: handshake failed: %v", r.err)
		}
		return r.session
	case <-time.After(timeout):
		tb.Fatalf("rdptest: no connection within %v", timeout)
		return nil
	}
}

// Quiet reports whether no connection completes or fails its handshake
// within d, so that a test can check that a client did not dial again.
func (s *Server) Quiet(d time.Duration) bool {
	select {
	case <-s.results:
		return false
	case <-time.After(d):
		return true
	}
}

// accept serves each connection until the listener closes.
func (s *Server) accept() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns = append(s.conns, conn)
		s.mu.Unlock()
		s.wg.Go(func() { s.serve(conn) })
	}
}

// serve completes one connection's handshake and finalization and
// reports the outcome to [Server.Next].
func (s *Server) serve(conn net.Conn) {
	server, connectInitial, err := handshake(conn, s.cert, s.demand)
	if err == nil {
		_, err = server.Write(FontMap())
	}
	if err == nil {
		err = conn.SetDeadline(time.Time{})
	}
	r := result{err: err}
	if err == nil {
		r.session = &Session{TLS: server, Raw: conn, ConnectInitial: connectInitial}
	}
	select {
	case s.results <- r:
	case <-s.done:
	}
}

// close stops the listener, closes every connection and waits for the
// handshakes in progress to end. It ignores close errors: a test may
// already have dropped a connection.
func (s *Server) close() {
	close(s.done)
	_ = s.ln.Close()
	s.mu.Lock()
	for _, conn := range s.conns {
		_ = conn.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}
