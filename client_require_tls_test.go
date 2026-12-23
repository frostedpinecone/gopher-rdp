package rdp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/sec"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
)

// noNegotiation is an X.224 Connection Confirm without a negotiation
// record, which stands for Standard RDP Security (MS-RDPBCGR 3.2.5.3.2).
var noNegotiation = []byte{3, 0, 0, 11, 6, 0xd0, 0, 0, 0x12, 0x34, 0}

// answerServer answers each Connection Request and then only listens.
type answerServer struct {
	ln net.Listener
	wg sync.WaitGroup

	mu        sync.Mutex
	requested []uint32 // the protocols of each request
	after     []byte   // what the client sent after an answer
}

// newAnswerServer listens on a loopback port until the test ends.
func newAnswerServer(t *testing.T, answer func(requested uint32) []byte) *answerServer {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &answerServer{ln: ln}
	t.Cleanup(func() { s.seen() })
	s.wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.serve(conn, answer)
		}
	})
	return s
}

// serve handles one connection until the client closes it or sends nothing
// for a while.
func (s *answerServer) serve(conn net.Conn, answer func(uint32) []byte) {
	defer conn.Close()
	request, err := rdptest.ReadTPKT(conn)
	if err != nil || len(request) < 8 {
		return
	}
	protocols := binary.LittleEndian.Uint32(request[len(request)-4:])
	s.mu.Lock()
	s.requested = append(s.requested, protocols)
	s.mu.Unlock()
	if _, err := conn.Write(answer(protocols)); err != nil {
		return
	}
	if err := conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond)); err != nil {
		return
	}
	rest, _ := io.ReadAll(conn)
	s.mu.Lock()
	s.after = append(s.after, rest...)
	s.mu.Unlock()
}

// seen stops the server and returns the requests, and what followed them.
func (s *answerServer) seen() (requested []uint32, after []byte) {
	_ = s.ln.Close()
	s.wg.Wait()
	return s.requested, s.after
}

// client returns a client for the server.
func (s *answerServer) client(t *testing.T, change func(*Options)) *Client {
	t.Helper()
	opts := DefaultOptions()
	addr, ok := s.ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v is not TCP", s.ln.Addr())
	}
	opts.Host, opts.Port = "127.0.0.1", addr.Port
	opts.Username, opts.Password = "user", "secret"
	change(opts)
	c, err := NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// downgrades are the ways a server avoids TLS, with the protocols that the
// client requests from it when TLS is required and otherwise.
var downgrades = []struct {
	name               string
	answer             func(requested uint32) []byte
	required, optional []uint32
}{
	{"refuses TLS", func(requested uint32) []byte {
		return rdptest.Confirm(x224.ProtocolRDP, requested == x224.ProtocolRDP)
	}, []uint32{3, 1}, []uint32{3, 1, 0}},
	{"selects the old mode", func(uint32) []byte {
		return rdptest.Confirm(x224.ProtocolRDP, true)
	}, []uint32{3}, []uint32{3}},
	{"selects nothing", func(uint32) []byte { return noNegotiation }, []uint32{3}, []uint32{3}},
	{"selects the old mode after a refusal", func(requested uint32) []byte {
		return rdptest.Confirm(x224.ProtocolRDP, requested != x224.ProtocolSSL|x224.ProtocolHybrid)
	}, []uint32{3, 1}, []uint32{3, 1}},
}

// TestRequireTLSRefusesOldMode connects to servers that avoid TLS, for the
// first time and again. With RequireTLS or a certificate verifier the
// client sends them nothing after its request, and never asks for Standard
// RDP Security. Without either it goes on in that mode.
func TestRequireTLSRefusesOldMode(t *testing.T) {
	verify := func([][]byte) error { return errors.New("no certificate was expected") }
	for _, tt := range downgrades {
		for name, change := range map[string]func(*Options){
			"optional":   func(*Options) {},
			"RequireTLS": func(o *Options) { o.RequireTLS = true },
			"verifier":   func(o *Options) { o.VerifyPeerCertificate = verify },
			"both":       func(o *Options) { o.RequireTLS, o.VerifyPeerCertificate = true, verify },
		} {
			for _, reconnecting := range []bool{false, true} {
				t.Run(tt.name+"/"+name+"/reconnecting="+strconv.FormatBool(reconnecting), func(t *testing.T) {
					t.Parallel()
					s := newAnswerServer(t, tt.answer)
					c := s.client(t, change)
					c.setupLimit = 2 * time.Second // the old mode waits for an answer
					err := runConnectAttempt(c, reconnecting)
					requested, after := s.seen()
					if name == "optional" {
						if errors.Is(err, errTLSRequired) || !slices.Equal(requested, tt.optional) || len(after) == 0 {
							t.Errorf("error %v, requests %v, then %d bytes; want requests %v and the next message", err, requested, len(after), tt.optional)
						}
						return
					}
					if !errors.Is(err, ErrNegotiationFailed) || !errors.Is(err, errTLSRequired) {
						t.Errorf("error %v, want a failed negotiation that requires TLS", err)
					}
					if !slices.Equal(requested, tt.required) || len(after) != 0 {
						t.Errorf("requests %v, then %d bytes; want requests %v and nothing", requested, len(after), tt.required)
					}
				})
			}
		}
	}
}

// TestRequireTLSStopsProbes lets a server fail CredSSP once and then select
// Standard RDP Security for a connection that probes another version. The
// client stops there.
func TestRequireTLSStopsProbes(t *testing.T) {
	requests := 0
	s := newFakeServer(t, func(requested uint32) (uint32, bool) {
		requests++
		if requests > 1 {
			return x224.ProtocolRDP, true
		}
		return nlaPolicy(requested)
	})
	c := s.client(t, func(o *Options) { o.RequireTLS = true })
	c.setupLimit = 2 * time.Second // to end a client that goes on
	err := c.Connect()
	got := s.seen()
	if !errors.Is(err, errTLSRequired) || len(got) != 2 || got[1] != (attempt{protocols: 3}) {
		t.Errorf("err %v, attempts %v, want none after the second, which gets nothing", err, got)
	}
}

// TestRequireTLSWithoutNLA connects to servers that offer TLS alone, at
// once or after NLA fails. RequireTLS and a verifier that accepts the
// certificate change nothing: every TLS handshake is verified.
func TestRequireTLSWithoutNLA(t *testing.T) {
	tlsOnly := func(uint32) (uint32, bool) { return x224.ProtocolSSL, true }
	for name, policy := range map[string]func(uint32) (uint32, bool){"TLS alone": tlsOnly, "after NLA": nlaPolicy} {
		t.Run(name, func(t *testing.T) {
			want, err := connectAttempts(t, newFakeServer(t, policy), false, nil)
			if !errors.Is(err, ErrMCSConnectFailed) {
				t.Fatalf("control: %v, want to reach MCS", err)
			}
			verified := 0
			got, err := connectAttempts(t, newFakeServer(t, policy), false, func(o *Options) {
				o.RequireTLS = true
				o.VerifyPeerCertificate = func([][]byte) error {
					verified++
					return nil
				}
			})
			handshakes := 0
			for _, a := range got {
				if a.tls != 0 {
					handshakes++
				}
			}
			if !errors.Is(err, ErrMCSConnectFailed) || !slices.Equal(got, want) || verified != handshakes || verified == 0 {
				t.Errorf("err %v, %d of %d handshakes verified\nattempts %v\nwant     %v", err, verified, handshakes, got, want)
			}
		})
	}
}

// TestOldModeSendsPassword checks what RequireTLS prevents: the Client Info
// PDU of Standard RDP Security carries the password, encrypted with keys
// that the server's own unverified key protects.
func TestOldModeSendsPassword(t *testing.T) {
	encode := func(password string) []byte {
		c, conn := captureClient()
		c.log = discardLogger
		c.opts.Username, c.opts.Password = "review", password
		crypto, err := sec.NewRDPCrypto(bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32), sec.Method128Bit, discardLogger)
		if err != nil {
			t.Fatal(err)
		}
		c.crypto = crypto
		if err := c.sendClientInfo(); err != nil || len(conn.packets) != 1 {
			t.Fatalf("Client Info: %v, %d writes", err, len(conn.packets))
		}
		return conn.packets[0]
	}
	if with, without := encode("fixture"), encode(""); len(with) != len(without)+2*len("fixture") {
		t.Errorf("Client Info takes %d bytes with a password and %d without", len(with), len(without))
	}
}
