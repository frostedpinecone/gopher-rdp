package main

import (
	"context"
	"crypto/tls"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"io"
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

// TestRequireSecurity sets RequireNLA, RequireTLS and SingleAuthAttempt
// only from their own switches, on the command line and in a profile,
// where false leaves a switch off and the line after a switch is still
// read.
func TestRequireSecurity(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tc := range []struct {
		name             string
		profile          string // its lines, or empty for no profile
		args             []string
		nla, tls, single bool
	}{
		{"neither", "", []string{"-host", "h"}, false, false, false},
		{"NLA", "", []string{"-require-nla", "-host", "h"}, true, false, false},
		{"TLS", "", []string{"-require-tls", "-host", "h"}, false, true, false},
		{"single auth", "", []string{"-single-auth-attempt", "-host", "h"}, false, false, true},
		{"profile NLA", "require-nla\nhost h\n", nil, true, false, false},
		{"profile TLS", "require-tls true\nhost h\n", nil, false, true, false},
		{"profile single auth", "single-auth-attempt\nhost h\n", nil, false, false, true},
		{"profile single auth true", "single-auth-attempt true\nhost h\n", nil, false, false, true},
		{"profile false", "require-nla false\nrequire-tls false\nsingle-auth-attempt false\nhost h\n", nil, false, false, false},
		{"profile and command line", "require-tls\nsingle-auth-attempt\nhost h\n", []string{"-require-nla"}, true, true, true},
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
			if opts.RequireNLA != tc.nla || opts.RequireTLS != tc.tls || opts.SingleAuthAttempt != tc.single || opts.Host != "h" {
				t.Errorf("RequireNLA %t, RequireTLS %t, SingleAuthAttempt %t, host %q; want %t, %t, %t, h",
					opts.RequireNLA, opts.RequireTLS, opts.SingleAuthAttempt, opts.Host, tc.nla, tc.tls, tc.single)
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

// nlaDropServer selects NLA, completes TLS, sends a valid NTLM challenge
// in CredSSP, counts each NTLM Authenticate TSRequest it receives, and
// immediately closes the connection without an NTSTATUS errorCode.
type nlaDropServer struct {
	ln        net.Listener
	cert      tls.Certificate
	challenge []byte
	wg        sync.WaitGroup

	mu    sync.Mutex
	conns int
	auths int
}

// newNLADropServer starts a fake NLA server on 127.0.0.1.
func newNLADropServer(t *testing.T) *nlaDropServer {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &nlaDropServer{
		ln:        ln,
		cert:      rdptest.Certificate(t),
		challenge: credsspChallengeTSRequest(),
	}
	s.wg.Go(s.accept)
	return s
}

// accept serves connections until the listener closes.
func (s *nlaDropServer) accept() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns++
		s.mu.Unlock()
		s.wg.Go(func() { s.serve(conn) })
	}
}

// serve runs X.224 -> TLS -> Negotiate -> Challenge -> Authenticate, then
// closes the socket.
func (s *nlaDropServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	if conn.SetDeadline(time.Now().Add(5*time.Second)) != nil {
		return
	}
	if _, err := rdptest.ReadTPKT(conn); err != nil {
		return
	}
	if _, err := conn.Write(rdptest.Confirm(x224.ProtocolHybrid, true)); err != nil {
		return
	}
	tlsConn := tls.Server(conn, &tls.Config{
		Certificates: []tls.Certificate{s.cert},
		MinVersion:   tls.VersionTLS10,
	})
	if err := tlsConn.HandshakeContext(context.Background()); err != nil {
		return
	}
	if err := readDERElement(tlsConn); err != nil {
		return
	}
	if _, err := tlsConn.Write(s.challenge); err != nil {
		return
	}
	if err := readDERElement(tlsConn); err != nil {
		return
	}
	s.mu.Lock()
	s.auths++
	s.mu.Unlock()
}

// port returns the server's TCP port.
func (s *nlaDropServer) port() int {
	addr, ok := s.ln.Addr().(*net.TCPAddr)
	if !ok {
		return 0
	}
	return addr.Port
}

// counts stops the server and returns total TCP connections and NTLM
// Authenticate messages received.
func (s *nlaDropServer) counts(t *testing.T) (conns, auths int) {
	t.Helper()
	if err := s.ln.Close(); err != nil {
		t.Error(err)
	}
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns, s.auths
}

// readDERElement consumes one DER TLV from r.
func readDERElement(r io.Reader) error {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	length := int(hdr[1])
	if length&0x80 != 0 {
		nBytes := length & 0x7F
		if nBytes == 0 || nBytes > 4 {
			return errors.New("unsupported DER length")
		}
		var lb [4]byte
		if _, err := io.ReadFull(r, lb[:nBytes]); err != nil {
			return err
		}
		length = 0
		for i := range nBytes {
			length = length<<8 | int(lb[i])
		}
	}
	_, err := io.CopyN(io.Discard, r, int64(length))
	return err
}

// derWrap wraps content in a DER TLV with the given tag.
func derWrap(tag byte, content []byte) []byte {
	n := len(content)
	switch {
	case n < 128:
		return append([]byte{tag, byte(n)}, content...)
	case n < 256:
		return append([]byte{tag, 0x81, byte(n)}, content...)
	default:
		return append([]byte{tag, 0x82, byte(n >> 8), byte(n)}, content...)
	}
}

// credsspChallengeTSRequest builds a CredSSP v6 TSRequest carrying a
// SPNEGO accept-incomplete response with a minimal NTLM Type 2 challenge.
func credsspChallengeTSRequest() []byte {
	// Minimal NTLM Type 2 Challenge with an empty TargetInfo terminator.
	info := []byte{0, 0, 0, 0} // MsvAvEOL
	msg := make([]byte, 56+len(info))
	copy(msg[0:8], "NTLMSSP\x00")
	binary.LittleEndian.PutUint32(msg[8:12], 2)           // CHALLENGE_MESSAGE
	binary.LittleEndian.PutUint32(msg[16:20], 56)         // TargetNameOffset
	binary.LittleEndian.PutUint32(msg[20:24], 0xE2898215) // NTLM2+Unicode+TargetInfo+128+56+Sign+Seal
	copy(msg[24:32], "chlng-08")                          // ServerChallenge
	binary.LittleEndian.PutUint16(msg[40:42], uint16(len(info)))
	binary.LittleEndian.PutUint16(msg[42:44], uint16(len(info)))
	binary.LittleEndian.PutUint32(msg[44:48], 56) // TargetInfoOffset
	copy(msg[56:], info)

	// SPNEGO NegTokenResp: negState=accept-incomplete(1), supportedMech=NTLMSSP, responseToken=msg
	oidNTLMSSP, _ := asn1.Marshal(asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 311, 2, 2, 10})
	negState := derWrap(0xA0, []byte{0x0A, 0x01, 0x01})
	mech := derWrap(0xA1, oidNTLMSSP)
	respTok := derWrap(0xA2, derWrap(0x04, msg))
	spnego := derWrap(0xA1, derWrap(0x30, slices.Concat(negState, mech, respTok)))

	// TSRequest { [0] version(6), [1] SEQUENCE OF { [0] OCTET STRING spnego } }
	ver := derWrap(0xA0, []byte{0x02, 0x01, 0x06})
	negoData := derWrap(0x30, derWrap(0xA0, derWrap(0x04, spnego)))
	negoTokens := derWrap(0xA1, derWrap(0x30, negoData))
	return derWrap(0x30, slices.Concat(ver, negoTokens))
}

// TestRunSingleAuthAttempt verifies that -single-auth-attempt stops the
// CLI after one NTLM Authenticate attempt when an NLA server closes the
// socket without an NTSTATUS error, whereas without the flag the client
// retries across TLS and CredSSP versions.
func TestRunSingleAuthAttempt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		single bool
	}{
		{"single auth attempt", true},
		{"default probes control", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := newNLADropServer(t)
			args := []string{
				"-host", "127.0.0.1",
				"-port", strconv.Itoa(srv.port()),
				"-user", "alice",
				"-pass", "secret",
				"-require-nla",
				"-auto-reconnect=false",
			}
			if tc.single {
				args = append(args, "-single-auth-attempt")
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
			conns, auths := srv.counts(t)
			if tc.single {
				if conns != 1 || auths != 1 {
					t.Errorf("got %d connections and %d auth attempts, want 1 and 1:\n%s", conns, auths, out)
				}
				return
			}
			if auths <= 1 {
				t.Errorf("control got %d auth attempts (%d conns), want >1 without -single-auth-attempt:\n%s", auths, conns, out)
			}
		})
	}
}
