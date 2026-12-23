package rdp

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
)

// TestRequestedProtocols checks when the client refuses a server for the
// protocols that it says it was asked for: when they are not the requested
// ones under TLS or NLA, where a missing field stands for none. It must then
// send nothing more and set up no channels.
func TestRequestedProtocols(t *testing.T) {
	const both = x224.ProtocolSSL | x224.ProtocolHybrid
	for _, tt := range []struct {
		name                string
		requested, selected uint32
		core                []byte
		want                string // the values in the error, or none
	}{
		{"same under NLA", both, x224.ProtocolHybrid, rdptest.ServerCore(both, 0), ""},
		{"same under TLS", both, x224.ProtocolSSL, rdptest.ServerCore(both, 0), ""},
		{"same after a fallback", x224.ProtocolSSL, x224.ProtocolSSL, rdptest.ServerCore(x224.ProtocolSSL), ""},
		{"NLA removed", both, x224.ProtocolSSL, rdptest.ServerCore(x224.ProtocolSSL, 0), "(sent 0x00000003, received 0x00000001)"},
		{"TLS removed", both, x224.ProtocolHybrid, rdptest.ServerCore(x224.ProtocolHybrid, 0), "(sent 0x00000003, received 0x00000002)"},
		{"unknown flag added", both, x224.ProtocolHybrid, rdptest.ServerCore(both|1<<31, 0), "(sent 0x00000003, received 0x80000003)"},
		{"field missing", both, x224.ProtocolHybrid, rdptest.ServerCore(), "(sent 0x00000003, received 0x00000000)"},
		{"block missing", both, x224.ProtocolHybrid, nil, "(sent 0x00000003, received 0x00000000)"},
		{"old mode", both, x224.ProtocolRDP, rdptest.ServerCore(), ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, conn := captureClient()
			c.log, c.logPdu, c.logSec = discardLogger, discardLogger, discardLogger
			c.requestedProtocols, c.selectedProtocol = tt.requested, tt.selected
			conn.input.Reset(rdptest.ConnectResponseCore(tt.core, 0, 4))
			err := c.mcsConnect()
			if tt.want == "" {
				if err != nil {
					t.Error(err)
				}
				return
			}
			if !errors.Is(err, ErrSecurityRequestChanged) || !errors.Is(err, ErrMCSConnectFailed) || !strings.HasSuffix(err.Error(), tt.want) {
				t.Errorf("got %v, want a refusal with %s", err, tt.want)
			}
			if len(conn.packets) != 1 || c.channelMap != nil {
				t.Errorf("the client sent %d packets and mapped %d channels", len(conn.packets), len(c.channelMap))
			}
		})
	}
}

// tamper forwards loopback connections to target until the test ends, each
// with the protocols of its Connection Request replaced by change, which
// can also refuse the request. It returns the port it listens on.
func tamper(t *testing.T, target string, change func(requested uint32) (uint32, bool)) int {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	forward := func(client net.Conn) {
		defer client.Close()
		request, err := rdptest.ReadTPKT(client)
		if err != nil || len(request) < 4 {
			t.Errorf("Connection Request %x: %v", request, err)
			return
		}
		protocols := request[len(request)-4:]
		changed, ok := change(binary.LittleEndian.Uint32(protocols))
		if !ok {
			_, _ = client.Write(rdptest.Confirm(0, false))
			return
		}
		binary.LittleEndian.PutUint32(protocols, changed)
		server, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", target)
		if err != nil {
			t.Error(err)
			return
		}
		defer server.Close()
		header := binary.BigEndian.AppendUint16([]byte{3, 0}, uint16(4+len(request)))
		if _, err := server.Write(slices.Concat(header, request)); err != nil {
			t.Error(err)
			return
		}
		wg.Go(func() {
			_, _ = io.Copy(server, client)
			_ = server.Close()
		})
		_, _ = io.Copy(client, server)
	}
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { forward(conn) })
		}
	})
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v is not TCP", ln.Addr())
	}
	return addr.Port
}

// checkChangedRequests connects to a server that supports TLS, with its
// security request untouched, with NLA removed on the way, and with the
// first request refused, after which the client asks for TLS alone. Only the
// second connection may be refused.
func checkChangedRequests(t *testing.T, server, user, password string) {
	t.Helper()
	for _, tt := range []struct {
		name   string
		change func(uint32) (uint32, bool)
		want   error
	}{
		{"untouched", func(requested uint32) (uint32, bool) { return requested, true }, nil},
		{"NLA removed", func(requested uint32) (uint32, bool) { return requested &^ x224.ProtocolHybrid, true }, ErrSecurityRequestChanged},
		{"refused once", func(requested uint32) (uint32, bool) { return requested, requested == x224.ProtocolSSL }, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := DefaultOptions()
			opts.Host, opts.Port = "127.0.0.1", tamper(t, server, tt.change)
			opts.Username, opts.Password = user, password
			c, err := NewClient(opts)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err := c.Connect(); !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
		})
	}
}

// TestChangedSecurityRequest checks the refusal over whole connections.
func TestChangedSecurityRequest(t *testing.T) {
	s := rdptest.Listen(t)
	checkChangedRequests(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(s.Port())), "user", "secret")
}

// TestChangedSecurityRequestOnReconnect removes NLA from the request of a
// reconnect. The client must report that and not try again.
func TestChangedSecurityRequestOnReconnect(t *testing.T) {
	s := rdptest.Listen(t)
	var requests atomic.Int32
	opts := DefaultOptions()
	opts.Host, opts.Username, opts.Password = "127.0.0.1", "user", "secret"
	opts.Port = tamper(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(s.Port())), func(requested uint32) (uint32, bool) {
		if requests.Add(1) > 1 {
			requested &^= x224.ProtocolHybrid
		}
		return requested, true
	})
	opts.AutoReconnect, opts.MaxReconnectAttempts = true, 3
	c, err := NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ended := make(chan error, 1)
	c.OnDisconnect(func(err error) { ended <- err })
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	if err := s.Next(t, 10*time.Second).Raw.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ended:
		if !errors.Is(err, ErrSecurityRequestChanged) || errors.Is(err, ErrReconnectFailed) {
			t.Errorf("the session ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the client did not end the session")
	}
	if got := requests.Load(); got != 2 {
		t.Errorf("%d connections, want the first and one reconnect", got)
	}
}
