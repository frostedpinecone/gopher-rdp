package rdp

import (
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
)

// requestWarning is the log message about a changed security request.
const requestWarning = "the server received another security request than the client sent"

// TestRequestedProtocols checks when the client warns about the protocols
// that a server says it was asked for: when they are not the requested ones
// under TLS or NLA, where a missing field stands for none.
func TestRequestedProtocols(t *testing.T) {
	const both = x224.ProtocolSSL | x224.ProtocolHybrid
	for _, tt := range []struct {
		name                string
		requested, selected uint32
		core                []byte
		want                string // the warning's fields, or none
	}{
		{"same under NLA", both, x224.ProtocolHybrid, rdptest.ServerCore(both, 0), ""},
		{"same under TLS", both, x224.ProtocolSSL, rdptest.ServerCore(both, 0), ""},
		{"same after a fallback", x224.ProtocolSSL, x224.ProtocolSSL, rdptest.ServerCore(x224.ProtocolSSL), ""},
		{"NLA removed", both, x224.ProtocolSSL, rdptest.ServerCore(x224.ProtocolSSL, 0), "sent=0x00000003 received=0x00000001"},
		{"TLS removed", both, x224.ProtocolHybrid, rdptest.ServerCore(x224.ProtocolHybrid, 0), "sent=0x00000003 received=0x00000002"},
		{"unknown flag added", both, x224.ProtocolHybrid, rdptest.ServerCore(both|1<<31, 0), "sent=0x00000003 received=0x80000003"},
		{"field missing", both, x224.ProtocolHybrid, rdptest.ServerCore(), "sent=0x00000003 received=0x00000000"},
		{"block missing", both, x224.ProtocolHybrid, nil, "sent=0x00000003 received=0x00000000"},
		{"old mode", both, x224.ProtocolRDP, rdptest.ServerCore(), ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, conn := captureClient()
			c.log, c.logPdu, c.logSec = discardLogger, discardLogger, discardLogger
			var logs strings.Builder
			c.logMcs = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
			c.requestedProtocols, c.selectedProtocol = tt.requested, tt.selected
			conn.input.Reset(rdptest.ConnectResponseCore(tt.core, 0, 4))
			if err := c.mcsConnect(); err != nil {
				t.Fatal(err)
			}
			_, got, _ := strings.Cut(strings.TrimSpace(logs.String()), strconv.Quote(requestWarning)+" ")
			if got != tt.want || (tt.want == "") != (logs.Len() == 0) {
				t.Errorf("logged %q, want %q", logs.String(), tt.want)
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

// checkRequestWarnings connects to a server that supports TLS, with its
// security request untouched, with NLA removed on the way, and with the
// first request refused, after which the client asks for TLS alone. All
// three connect, and only the second may warn.
func checkRequestWarnings(t *testing.T, server, user, password string) {
	t.Helper()
	for _, tt := range []struct {
		name   string
		change func(uint32) (uint32, bool)
		want   int32
	}{
		{"untouched", func(requested uint32) (uint32, bool) { return requested, true }, 0},
		{"NLA removed", func(requested uint32) (uint32, bool) { return requested &^ x224.ProtocolHybrid, true }, 1},
		{"refused once", func(requested uint32) (uint32, bool) { return requested, requested == x224.ProtocolSSL }, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var warnings atomic.Int32
			opts := DefaultOptions()
			opts.Host, opts.Port = "127.0.0.1", tamper(t, server, tt.change)
			opts.Username, opts.Password = user, password
			opts.Logger = slog.New(sessionLogger{slog.DiscardHandler, requestWarning, func() { warnings.Add(1) }})
			c, err := NewClient(opts)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err := c.Connect(); err != nil {
				t.Fatal(err)
			}
			if got := warnings.Load(); got != tt.want {
				t.Errorf("%d warnings, want %d", got, tt.want)
			}
		})
	}
}

// TestChangedSecurityRequest checks the warning over whole connections.
func TestChangedSecurityRequest(t *testing.T) {
	s := rdptest.Listen(t)
	checkRequestWarnings(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(s.Port())), "user", "secret")
}
