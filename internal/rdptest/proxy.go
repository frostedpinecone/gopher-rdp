package rdptest

import (
	"io"
	"net"
	"strconv"
	"sync"
	"testing"
)

// ProxyMode says what a [Proxy] does with a new connection.
type ProxyMode int

// Proxy modes.
const (
	// ProxyForward connects it to the server.
	ProxyForward ProxyMode = iota
	// ProxyRefuse closes it.
	ProxyRefuse
	// ProxyHold keeps it open without an answer.
	ProxyHold
)

// Proxy stands between a client and a [Server], which it makes reachable
// or not. It starts with [ProxyForward].
type Proxy struct {
	// Lost reports each connection that was not forwarded.
	Lost chan struct{}

	ln     net.Listener
	target string

	mu   sync.Mutex
	mode ProxyMode
	held []net.Conn
}

// NewProxy starts a proxy to s on 127.0.0.1 that runs until the test ends.
func NewProxy(tb testing.TB, s *Server) *Proxy {
	tb.Helper()
	ln, err := (&net.ListenConfig{}).Listen(tb.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	p := &Proxy{Lost: make(chan struct{}, 64), ln: ln, target: net.JoinHostPort("127.0.0.1", strconv.Itoa(s.Port()))}
	tb.Cleanup(func() {
		_ = ln.Close()
		p.HangUp()
	})
	go p.accept(tb)
	return p
}

// Port returns the port the proxy listens on.
func (p *Proxy) Port() int {
	addr, ok := p.ln.Addr().(*net.TCPAddr)
	if !ok {
		return 0
	}
	return addr.Port
}

// Set changes what happens to new connections.
func (p *Proxy) Set(mode ProxyMode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = mode
}

// HangUp closes the held connections and refuses new ones.
func (p *Proxy) HangUp() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = ProxyRefuse
	for _, conn := range p.held {
		_ = conn.Close()
	}
	p.held = nil
}

// accept handles each connection until the listener closes.
func (p *Proxy) accept(tb testing.TB) {
	tb.Helper()
	for {
		conn, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		mode := p.mode
		if mode == ProxyHold {
			p.held = append(p.held, conn)
		}
		p.mu.Unlock()
		if mode == ProxyForward {
			go p.forward(tb, conn)
			continue
		}
		if mode == ProxyRefuse {
			_ = conn.Close()
		}
		p.Lost <- struct{}{}
	}
}

// forward copies between client and a new connection to the server until
// either side closes.
func (p *Proxy) forward(tb testing.TB, client net.Conn) {
	tb.Helper()
	server, err := (&net.Dialer{}).DialContext(tb.Context(), "tcp", p.target)
	if err != nil {
		_ = client.Close()
		return
	}
	go func() {
		_, _ = io.Copy(server, client)
		_ = server.Close()
	}()
	_, _ = io.Copy(client, server)
	_ = client.Close()
}
