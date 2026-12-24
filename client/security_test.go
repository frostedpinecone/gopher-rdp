package main

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
)

// TestRequireSecurity sets RequireNLA and RequireTLS only from their own
// switches, on the command line and in a profile, where false leaves a
// switch off and the line after a switch is still read.
func TestRequireSecurity(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tc := range []struct {
		name     string
		profile  string // its lines, or empty for no profile
		args     []string
		nla, tls bool
	}{
		{"neither", "", []string{"-host", "h"}, false, false},
		{"NLA", "", []string{"-require-nla", "-host", "h"}, true, false},
		{"TLS", "", []string{"-require-tls", "-host", "h"}, false, true},
		{"profile NLA", "require-nla\nhost h\n", nil, true, false},
		{"profile TLS", "require-tls true\nhost h\n", nil, false, true},
		{"profile false", "require-nla false\nrequire-tls false\nhost h\n", nil, false, false},
		{"profile and command line", "require-tls\nhost h\n", []string{"-require-nla"}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"gopher-rdp"}, tc.args...)
			if tc.profile != "" {
				if err := os.WriteFile("p.conf", []byte(tc.profile), 0o600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "-config", "p.conf")
			}
			args, _, code := commandLine(args, t.TempDir())
			if args == nil {
				t.Fatalf("commandLine stopped with status %d", code)
			}
			opts, _, err := buildOptions(parseFlags(t, args[1:]...), nil)
			if err != nil {
				t.Fatal(err)
			}
			if opts.RequireNLA != tc.nla || opts.RequireTLS != tc.tls || opts.Host != "h" {
				t.Errorf("RequireNLA %t, RequireTLS %t, host %q; want %t, %t, h",
					opts.RequireNLA, opts.RequireTLS, opts.Host, tc.nla, tc.tls)
			}
		})
	}
}

// selectingServer answers every X.224 request on a loopback port by
// selecting one security protocol, and records the protocols each
// request asked for and how many bytes followed it.
type selectingServer struct {
	ln       net.Listener
	selected uint32
	wg       sync.WaitGroup

	mu        sync.Mutex
	requested []uint32
	after     int
}

// newSelectingServer starts a server that selects the given protocol.
func newSelectingServer(t *testing.T, selected uint32) *selectingServer {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &selectingServer{ln: ln, selected: selected}
	s.wg.Go(s.accept)
	return s
}

// accept serves each connection until the listener closes.
func (s *selectingServer) accept() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Go(func() { s.serve(conn) })
	}
}

// serve reads one request, selects the protocol and counts what the
// client sends before it hangs up or five seconds pass.
func (s *selectingServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }() // the client may have closed it
	if conn.SetDeadline(time.Now().Add(5*time.Second)) != nil {
		return
	}
	request, err := rdptest.ReadTPKT(conn)
	if err != nil || len(request) < 4 {
		return
	}
	s.mu.Lock()
	s.requested = append(s.requested, binary.LittleEndian.Uint32(request[len(request)-4:]))
	s.mu.Unlock()
	if _, err := conn.Write(rdptest.Confirm(s.selected, true)); err != nil {
		return
	}
	n, err := conn.Read(make([]byte, 4096))
	if err != nil && n == 0 {
		return // the client hung up without sending more
	}
	s.mu.Lock()
	s.after += n
	s.mu.Unlock()
}

// port returns the port the server listens on.
func (s *selectingServer) port() int {
	addr, ok := s.ln.Addr().(*net.TCPAddr)
	if !ok {
		return 0
	}
	return addr.Port
}

// seen stops the server and returns the protocols of each request and
// the bytes that followed them.
func (s *selectingServer) seen(t *testing.T) (requested []uint32, after int) {
	t.Helper()
	if err := s.ln.Close(); err != nil {
		t.Error(err)
	}
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requested, s.after
}

// TestRunRequiresSecurity runs the program against a server that selects
// less than a switch requires: it exits with the refusal after one
// request and sends nothing more. Without the switch the same server
// gets the next message, which shows that the server would see one.
func TestRunRequiresSecurity(t *testing.T) {
	both := x224.ProtocolSSL | x224.ProtocolHybrid
	for _, tc := range []struct {
		name     string
		selected uint32 // what the server selects
		flag     string // the switch, or empty for the control
		want     string // the refusal in the output
	}{
		{"NLA required", x224.ProtocolSSL, "-require-nla", "server did not select NLA"},
		{"TLS required", x224.ProtocolRDP, "-require-tls", "TLS is required"},
		{"NLA optional", x224.ProtocolSSL, "", ""},
		{"TLS optional", x224.ProtocolRDP, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := newSelectingServer(t, tc.selected)
			args := []string{"-host", "127.0.0.1", "-port", strconv.Itoa(srv.port()),
				"-user", "alice", "-pass", "secret", "-auto-reconnect=false"}
			if tc.flag != "" {
				args = append(args, tc.flag)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], args...)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), runMainEnv+"=1", "GOPHER_RDP_LOG_FILE=")
			out, err := cmd.CombinedOutput()
			if _, ok := errors.AsType[*exec.ExitError](err); !ok {
				t.Fatalf("the program did not fail: %v\n%s", err, out)
			}
			requested, after := srv.seen(t)
			if tc.flag == "" {
				if after == 0 || strings.Contains(string(out), "did not select NLA") || strings.Contains(string(out), "TLS is required") {
					t.Errorf("requests %v, then %d bytes; want the next message and no refusal:\n%s", requested, after, out)
				}
				return
			}
			if !slices.Equal(requested, []uint32{both}) || after != 0 || !strings.Contains(string(out), tc.want) {
				t.Errorf("requests %v, then %d bytes; want one request for %d, nothing after it and %q:\n%s",
					requested, after, both, tc.want, out)
			}
		})
	}
}
