package rdp

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/nla"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
)

// attempt is one connection the fake server saw: the protocols the
// X.224 request asked for, the negotiated TLS version (0 without a
// handshake), the CredSSP version of the first TSRequest (0 without
// one), and whether the connection ended before the server gave up.
type attempt struct {
	protocols uint32
	tls       uint16
	credssp   int
	closed    bool
}

// fakeServer answers X.224 requests by policy and completes TLS with a
// self-signed certificate, up to TLS 1.2 for a TLS-only session. For
// NLA it reads one TSRequest and hangs up, or refuses the credentials
// at attempt rejectAt. A session that reaches MCS gets an invalid
// reply, so Connect fails there.
type fakeServer struct {
	t        *testing.T
	ln       net.Listener
	cert     tls.Certificate
	policy   func(requested uint32) (selected uint32, ok bool)
	stallTLS bool // never answer the TLS handshake
	rejectAt int  // CredSSP attempt, from 1, that gets STATUS_LOGON_FAILURE

	mu       sync.Mutex
	attempts []attempt
	credssp  int // CredSSP attempts so far
	wg       sync.WaitGroup
}

// newFakeServer listens on a loopback port until the test ends.
func newFakeServer(t *testing.T, policy func(uint32) (uint32, bool)) *fakeServer {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeServer{t: t, ln: ln, cert: selfSigned(t), policy: policy}
	s.wg.Go(s.serve)
	t.Cleanup(func() {
		ln.Close()
		s.wg.Wait()
	})
	return s
}

// selfSigned returns a certificate for 127.0.0.1.
func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// client returns a client for the server with the given options.
func (s *fakeServer) client(t *testing.T, change func(*Options)) *Client {
	t.Helper()
	opts := DefaultOptions()
	opts.Host = "127.0.0.1"
	addr, ok := s.ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v is not TCP", s.ln.Addr())
	}
	opts.Port = addr.Port
	opts.Username, opts.Password = "user", "secret"
	if change != nil {
		change(opts)
	}
	c, err := NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// serve handles each connection on its own goroutine, keeping the
// order of arrival.
func (s *fakeServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		i := len(s.attempts)
		s.attempts = append(s.attempts, attempt{})
		s.mu.Unlock()
		s.wg.Go(func() {
			defer conn.Close()
			a := s.handle(conn)
			s.mu.Lock()
			s.attempts[i] = a
			s.mu.Unlock()
		})
	}
}

// seen returns the attempts once every connection has finished.
func (s *fakeServer) seen() []attempt {
	s.ln.Close()
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.attempts)
}

// handle negotiates one connection and reports what happened.
func (s *fakeServer) handle(conn net.Conn) attempt {
	var a attempt
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return a
	}
	request, err := readTPKT(conn)
	if err != nil || len(request) < 8 {
		return a
	}
	a.protocols = binary.LittleEndian.Uint32(request[len(request)-4:])
	selected, ok := s.policy(a.protocols)
	if _, err := conn.Write(confirm(selected, ok)); err != nil || !ok {
		a.closed = waitClosed(conn)
		return a
	}
	if selected == x224.ProtocolRDP {
		a.closed = rejectMCS(conn)
		return a
	}
	if s.stallTLS {
		a.closed = waitClosed(conn)
		return a
	}
	config := &tls.Config{Certificates: []tls.Certificate{s.cert}, MinVersion: tls.VersionTLS12}
	if selected == x224.ProtocolSSL {
		config.MaxVersion = tls.VersionTLS12
	}
	raw := &recordingConn{Conn: conn}
	server := tls.Server(raw, config)
	if err := server.HandshakeContext(s.t.Context()); err != nil {
		a.closed = waitClosed(conn)
		return a
	}
	a.tls = server.ConnectionState().Version
	raw.read = nil
	if selected == x224.ProtocolSSL {
		a.closed = rejectMCS(server) && raw.closeNotified()
		return a
	}
	a.credssp = tsRequestVersion(server)
	s.mu.Lock()
	s.credssp++
	reject := s.credssp == s.rejectAt
	s.mu.Unlock()
	if !reject {
		a.closed = true // the server hangs up after the TSRequest
		return a
	}
	if _, err := server.Write(logonFailure(a.credssp)); err == nil {
		a.closed = waitClosed(server) && (a.tls == tls.VersionTLS13 || raw.closeNotified())
	}
	return a
}

// recordingConn keeps the bytes read from the client.
type recordingConn struct {
	net.Conn
	read []byte
}

// Read records what it returns.
func (r *recordingConn) Read(p []byte) (int, error) {
	n, err := r.Conn.Read(p)
	r.read = append(r.read, p[:n]...)
	return n, err
}

// closeNotified reports whether the recorded TLS 1.2 records include an
// alert, which after the handshake is close_notify. TLS 1.3 hides the
// record type, so only TLS 1.2 sessions can show it.
func (r *recordingConn) closeNotified() bool {
	for data := r.read; len(data) >= 5; {
		if data[0] == 21 {
			return true
		}
		data = data[min(len(data), 5+int(binary.BigEndian.Uint16(data[3:5]))):]
	}
	return false
}

// logonFailure is a TSRequest that carries STATUS_LOGON_FAILURE, which
// Windows sends as a negative 32-bit integer.
func logonFailure(version int) []byte {
	reply, err := asn1.Marshal(struct {
		Version   int `asn1:"explicit,tag:0"`
		ErrorCode int `asn1:"explicit,optional,tag:4"`
	}{version, 0xC000006D - 1<<32})
	if err != nil {
		panic(err)
	}
	return reply
}

// readTPKT reads one TPKT packet and returns its payload.
func readTPKT(r io.Reader) ([]byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(header[2:])) - 4
	if n < 0 {
		return nil, io.ErrUnexpectedEOF
	}
	payload := make([]byte, n)
	_, err := io.ReadFull(r, payload)
	return payload, err
}

// confirm builds an X.224 Connection Confirm that selects a protocol or,
// when ok is false, refuses the request.
func confirm(selected uint32, ok bool) []byte {
	record := []byte{x224.TypeRDPNegRsp, 0, 8, 0}
	if !ok {
		record[0], selected = x224.TypeRDPNegFail, 1
	}
	record = binary.LittleEndian.AppendUint32(record, selected)
	return slices.Concat([]byte{3, 0, 0, 19, 14, x224.TypeConnectionConfirm, 0, 0, 0x12, 0x34, 0}, record)
}

// rejectMCS reads the MCS Connect Initial, answers with bytes that are
// no MCS reply, and waits for the client to hang up.
func rejectMCS(conn net.Conn) bool {
	if _, err := readTPKT(conn); err != nil {
		return false
	}
	if _, err := conn.Write([]byte{3, 0, 0, 9, 2, 0xf0, 0x80, 0xff, 0xff}); err != nil {
		return false
	}
	return waitClosed(conn)
}

// waitClosed reports whether the peer closes the connection cleanly,
// with close_notify over TLS, before the deadline that handle set.
func waitClosed(conn net.Conn) bool {
	_, err := io.Copy(io.Discard, conn)
	return err == nil
}

// tsRequestVersion reads the first TSRequest and returns its version,
// the INTEGER tagged [0] at the start of the sequence.
func tsRequestVersion(conn net.Conn) int {
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		return 0
	}
	i := bytes.Index(buf[:n], []byte{0xa0, 0x03, 0x02, 0x01})
	if i < 0 || i+4 >= n {
		return 0
	}
	return int(buf[i+4])
}

// nlaPolicy selects NLA when offered, then TLS, and refuses legacy RDP
// security, like a server whose CredSSP never succeeds.
func nlaPolicy(requested uint32) (uint32, bool) {
	switch requested {
	case x224.ProtocolSSL | x224.ProtocolHybrid:
		return x224.ProtocolHybrid, true
	case x224.ProtocolSSL:
		return x224.ProtocolSSL, true
	}
	return 0, false
}

// nlaProbes are the attempts a client makes against nlaPolicy before it
// falls back to TLS alone: the first handshake caps TLS at 1.2 and
// offers CredSSP 6, then TLS 1.3 and 1.2 each with CredSSP 6, 3 and 2,
// then TLS 1.1 and 1.0, which this server refuses.
var nlaProbes = [...]attempt{
	{3, tls.VersionTLS12, 6, true},
	{3, tls.VersionTLS13, 6, true}, {3, tls.VersionTLS13, 3, true}, {3, tls.VersionTLS13, 2, true},
	{3, tls.VersionTLS12, 6, true}, {3, tls.VersionTLS12, 3, true}, {3, tls.VersionTLS12, 2, true},
	{3, 0, 0, true}, {3, 0, 0, true},
}

// connectAttempts connects a client, as a reconnect would when
// reconnecting is set, and returns its error and the server's view. A
// failed first connection closes the client; a failed reconnect leaves
// it to the next attempt. Either way the next CredSSP attempt starts
// from the newest version again.
func connectAttempts(t *testing.T, s *fakeServer, reconnecting bool, change func(*Options)) ([]attempt, error) {
	t.Helper()
	c := s.client(t, change)
	c.reconnecting = reconnecting
	err := c.Connect()
	if err == nil {
		t.Fatal("Connect succeeded against the fake server")
	}
	select {
	case <-c.done:
		if reconnecting {
			t.Fatal("a failed reconnect closed the client")
		}
	default:
		if !reconnecting || c.State() == StateDisconnected {
			t.Fatalf("failed Connect left the client open in state %v", c.State())
		}
	}
	if c.credsspVersion != 0 {
		t.Fatalf("CredSSP version %d remains for the next connection", c.credsspVersion)
	}
	return s.seen(), err
}

// TestConnectProbesNLA checks the order of CredSSP and TLS versions the
// client tries before falling back to TLS alone, and that every
// connection closes, including during a reconnect.
func TestConnectProbesNLA(t *testing.T) {
	for _, reconnecting := range []bool{false, true} {
		t.Run("reconnecting="+strconv.FormatBool(reconnecting), func(t *testing.T) {
			s := newFakeServer(t, nlaPolicy)
			got, err := connectAttempts(t, s, reconnecting, nil)
			want := append(nlaProbes[:], attempt{1, tls.VersionTLS12, 0, true})
			if !errors.Is(err, ErrMCSConnectFailed) || !slices.Equal(got, want) {
				t.Fatalf("err %v\nattempts %v\nwant     %v", err, got, want)
			}
		})
	}
}

// TestConnectRequireNLA stops after the CredSSP probes instead of
// falling back to TLS alone.
func TestConnectRequireNLA(t *testing.T) {
	s := newFakeServer(t, nlaPolicy)
	got, err := connectAttempts(t, s, false, func(o *Options) { o.RequireNLA = true })
	if !errors.Is(err, ErrAuthFailed) || !slices.Equal(got, nlaProbes[:]) {
		t.Fatalf("err %v\nattempts %v\nwant     %v", err, got, nlaProbes)
	}

	// A server that picks TLS alone is refused before the handshake.
	s = newFakeServer(t, func(uint32) (uint32, bool) { return x224.ProtocolSSL, true })
	got, err = connectAttempts(t, s, false, func(o *Options) { o.RequireNLA = true })
	if !errors.Is(err, ErrNegotiationFailed) || !slices.Equal(got, []attempt{{3, 0, 0, true}}) {
		t.Fatalf("err %v, attempts %v", err, got)
	}
}

// TestConnectRejectedCredentials stops probing once the server refuses
// the credentials, on the first attempt or a later one.
func TestConnectRejectedCredentials(t *testing.T) {
	for _, rejectAt := range []int{1, 3} {
		t.Run(fmt.Sprint(rejectAt), func(t *testing.T) {
			s := newFakeServer(t, nlaPolicy)
			s.rejectAt = rejectAt
			got, err := connectAttempts(t, s, false, nil)
			if !errors.Is(err, ErrAuthFailed) || !errors.Is(err, nla.ErrCredentialsFatal) ||
				!slices.Equal(got, nlaProbes[:rejectAt]) {
				t.Fatalf("err %v\nattempts %v\nwant     %v", err, got, nlaProbes[:rejectAt])
			}
		})
	}
}

// TestMayRetryAuth checks which CredSSP failures allow another attempt.
func TestMayRetryAuth(t *testing.T) {
	for _, tc := range []struct {
		err    error
		single bool
		want   bool
	}{
		{errors.New("connection reset"), true, true},
		{fmt.Errorf("%w: %w", ErrAuthFailed, nla.ErrCredentialsFatal), false, false},
		{fmt.Errorf("%w: %w", ErrAuthFailed, nla.ErrCredentialsSent), false, true},
		{fmt.Errorf("%w: %w", ErrAuthFailed, nla.ErrCredentialsSent), true, false},
	} {
		c := &Client{opts: &Options{SingleAuthAttempt: tc.single}}
		if got := c.mayRetryAuth(tc.err); got != tc.want {
			t.Errorf("mayRetryAuth(%v) with SingleAuthAttempt %v = %v", tc.err, tc.single, got)
		}
	}
}

// TestConnectNegotiationFallback asks for NLA, then TLS, then legacy RDP
// security on a fresh connection each, closing every one.
func TestConnectNegotiationFallback(t *testing.T) {
	for _, reconnecting := range []bool{false, true} {
		t.Run("reconnecting="+strconv.FormatBool(reconnecting), func(t *testing.T) {
			s := newFakeServer(t, func(uint32) (uint32, bool) { return 0, false })
			got, err := connectAttempts(t, s, reconnecting, nil)
			want := []attempt{{3, 0, 0, true}, {1, 0, 0, true}, {0, 0, 0, true}}
			if !errors.Is(err, ErrNegotiationFailed) || !slices.Equal(got, want) {
				t.Fatalf("err %v\nattempts %v\nwant     %v", err, got, want)
			}
		})
	}
}

// TestConnectLegacySecurity reaches MCS over legacy RDP security after
// the server refuses TLS, and closes the connection when MCS fails.
func TestConnectLegacySecurity(t *testing.T) {
	for _, reconnecting := range []bool{false, true} {
		t.Run("reconnecting="+strconv.FormatBool(reconnecting), func(t *testing.T) {
			s := newFakeServer(t, func(requested uint32) (uint32, bool) {
				return x224.ProtocolRDP, requested == x224.ProtocolRDP
			})
			got, err := connectAttempts(t, s, reconnecting, nil)
			want := []attempt{{3, 0, 0, true}, {1, 0, 0, true}, {0, 0, 0, true}}
			if !errors.Is(err, ErrMCSConnectFailed) || !slices.Equal(got, want) {
				t.Fatalf("err %v\nattempts %v\nwant     %v", err, got, want)
			}
		})
	}
}

// TestConnectVerifiesCertificate passes the server's certificate to
// VerifyPeerCertificate and stops when it is rejected.
func TestConnectVerifiesCertificate(t *testing.T) {
	errUntrusted := errors.New("untrusted")
	tlsOnly := func(uint32) (uint32, bool) { return x224.ProtocolSSL, true }
	s := newFakeServer(t, tlsOnly)
	var seenCerts [][]byte
	got, err := connectAttempts(t, s, false, func(o *Options) {
		o.VerifyPeerCertificate = func(raw [][]byte) error {
			seenCerts = raw
			return errUntrusted
		}
	})
	if !errors.Is(err, ErrTLSFailed) || !errors.Is(err, errUntrusted) || len(got) != 1 || !got[0].closed {
		t.Fatalf("err %v, attempts %v", err, got)
	}
	if len(seenCerts) != 1 || !bytes.Equal(seenCerts[0], s.cert.Certificate[0]) {
		t.Fatalf("hook saw %d certificates", len(seenCerts))
	}
}

// TestConnectTLSTimeout gives up on a server that never answers the
// TLS handshake.
func TestConnectTLSTimeout(t *testing.T) {
	s := newFakeServer(t, func(uint32) (uint32, bool) { return x224.ProtocolSSL, true })
	s.stallTLS = true
	c := s.client(t, nil)
	c.setupTimeout = 200 * time.Millisecond
	start := time.Now()
	err := c.Connect()
	if elapsed := time.Since(start); !errors.Is(err, ErrTLSFailed) || elapsed > 3*time.Second {
		t.Fatalf("Connect returned %v after %v", err, elapsed)
	}
	if got := s.seen(); len(got) != 1 || !got[0].closed {
		t.Fatalf("attempts %v", got)
	}
}
