package nla

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/rc4"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

// credsspServerMode chooses how the fake server answers the client's
// NTLM Authenticate message.
type credsspServerMode int

// Fake server reply styles.
const (
	// replyLikeWindows answers with the server's mechListMIC and its own
	// pubKeyAuth at once.
	replyLikeWindows credsspServerMode = iota
	// replyEchoLikeFreeRDP answers with its mechListMIC and the client's
	// pubKeyAuth unchanged, and sends its own after the client resends.
	replyEchoLikeFreeRDP
	// replyWithoutPubKeyAuth answers with its mechListMIC and no
	// pubKeyAuth, and sends its own after the client resends.
	replyWithoutPubKeyAuth
	// replyEchoAlways returns the client's pubKeyAuth every time.
	replyEchoAlways
	// replyEchoWithoutToken returns the client's pubKeyAuth without a
	// negotiation token, which the client must not answer with a resend.
	replyEchoWithoutToken
	// replyEmpty sends neither a pubKeyAuth nor a token.
	replyEmpty
	// replyOwnWithoutToken answers with its own pubKeyAuth and no
	// negotiation token.
	replyOwnWithoutToken
)

// NTLM challenge flags the fake server offers, as FreeRDP 3.33.1's
// server did: key exchange, 56- and 128-bit keys, extended session
// security, target info, version, sign and seal.
const fakeServerFlags uint32 = 0xE2898235

// mechListMICStyle chooses the mechListMIC in the fake server's final
// SPNEGO token.
type mechListMICStyle int

// Fake server mechListMIC styles.
const (
	// micValid signs the mechanism list as a server should.
	micValid mechListMICStyle = iota
	// micWrong changes one bit of the checksum.
	micWrong
	// micNone leaves the mechListMIC out.
	micNone
	// micUnreadable sends a final token that is not a NegTokenResp.
	micUnreadable
)

// fakeCredSSPServer runs the server side of CredSSP with NTLMv2 in SPNEGO
// over one connection, checking what the client sends.
type fakeCredSSPServer struct {
	mode          credsspServerMode
	mic           mechListMICStyle
	version       int
	user          string
	domain        string
	password      string
	subjectPubKey []byte
}

// mechListMIC returns the mechListMIC the server sends, given the valid
// one.
func (s *fakeCredSSPServer) mechListMIC(valid [16]byte) []byte {
	switch s.mic {
	case micWrong:
		valid[5] ^= 0x01
	case micNone:
		return nil
	case micValid, micUnreadable:
	}
	return valid[:]
}

// ntlmKeys holds one direction's signing and sealing keys.
type ntlmKeys struct {
	sign [16]byte
	seal [16]byte
}

// run performs the exchange and returns the password from the client's
// sealed credentials.
func (s *fakeCredSSPServer) run(conn io.ReadWriter) (string, error) {
	if _, err := readTSRequest(conn); err != nil {
		return "", fmt.Errorf("reading negotiate: %w", err)
	}
	challenge := serverNegTokenResp(spnegoAcceptIncomplete, fakeChallenge(), nil)
	if err := sendTSRequest(conn, &tsRequest{Version: s.version, NegoTokens: []negoToken{{Data: challenge}}}); err != nil {
		return "", fmt.Errorf("sending challenge: %w", err)
	}

	req, err := readTSRequest(conn)
	if err != nil {
		return "", fmt.Errorf("reading authenticate: %w", err)
	}
	if len(req.NegoTokens) != 1 {
		return "", fmt.Errorf("authenticate carries %d negotiation tokens", len(req.NegoTokens))
	}
	authMsg, clientMIC, err := parseClientNegTokenResp(req.NegoTokens[0].Data)
	if err != nil {
		return "", err
	}
	exported, err := s.exportedSessionKey(authMsg)
	if err != nil {
		return "", err
	}
	client := directionKeys(exported, "client-to-server")
	server := directionKeys(exported, "server-to-client")
	_, mechTypeList := encodeNegTokenInit(nil)

	// The client's mechListMIC uses sequence number 0; both RC4 handles
	// are reset afterwards, so pubKeyAuth uses a fresh one with number 1.
	if got := signature(client, rc4Handle(client.seal), 0, mechTypeList); !bytes.Equal(clientMIC, got[:]) {
		return "", errors.New("client mechListMIC does not verify")
	}
	clientSeal := rc4Handle(client.seal)
	clientPlain, err := unsealWith(client, clientSeal, 1, req.PubKeyAuth)
	if err != nil {
		return "", fmt.Errorf("client pubKeyAuth: %w", err)
	}
	if want := s.pubKeyAuthPlain("Client-To-Server", req.ClientNonce, false); !bytes.Equal(clientPlain, want) {
		return "", errors.New("client pubKeyAuth holds the wrong hash")
	}

	serverMIC := signature(server, rc4Handle(server.seal), 0, mechTypeList)
	final := serverNegTokenResp(spnegoAcceptCompleted, nil, s.mechListMIC(serverMIC))
	if s.mic == micUnreadable {
		final = []byte{0x04, 0x02, 0xFF, 0xFF}
	}
	own := sealWith(server, rc4Handle(server.seal), 1, s.pubKeyAuthPlain("Server-To-Client", req.ClientNonce, true))
	if err := s.reply(conn, req, final, own); err != nil {
		return "", err
	}

	credsReq, err := readTSRequest(conn)
	if err != nil {
		return "", fmt.Errorf("reading credentials: %w", err)
	}
	credsBytes, err := unsealWith(client, clientSeal, 2, credsReq.AuthInfo)
	if err != nil {
		return "", fmt.Errorf("credentials: %w", err)
	}
	return passwordFromCredentials(credsBytes)
}

// reply answers the Authenticate message in the server's mode, and for
// the FreeRDP styles reads the client's resent pubKeyAuth first.
func (s *fakeCredSSPServer) reply(conn io.ReadWriter, req *tsRequest, final, own []byte) error {
	tokens := []negoToken{{Data: final}}
	switch s.mode {
	case replyLikeWindows:
		return sendTSRequest(conn, &tsRequest{Version: s.version, NegoTokens: tokens, PubKeyAuth: own})
	case replyEchoAlways:
		if err := sendTSRequest(conn, &tsRequest{Version: s.version, NegoTokens: tokens, PubKeyAuth: req.PubKeyAuth}); err != nil {
			return err
		}
		if _, err := readTSRequest(conn); err != nil {
			return fmt.Errorf("reading resent pubKeyAuth: %w", err)
		}
		return sendTSRequest(conn, &tsRequest{Version: s.version, NegoTokens: tokens, PubKeyAuth: req.PubKeyAuth})
	case replyEchoWithoutToken:
		return sendTSRequest(conn, &tsRequest{Version: s.version, PubKeyAuth: req.PubKeyAuth})
	case replyOwnWithoutToken:
		return sendTSRequest(conn, &tsRequest{Version: s.version, PubKeyAuth: own})
	case replyEmpty:
		return sendTSRequest(conn, &tsRequest{Version: s.version})
	case replyEchoLikeFreeRDP, replyWithoutPubKeyAuth:
	}
	first := &tsRequest{Version: s.version, NegoTokens: tokens}
	if s.mode == replyEchoLikeFreeRDP {
		first.PubKeyAuth = req.PubKeyAuth
	}
	if err := sendTSRequest(conn, first); err != nil {
		return err
	}
	again, err := readTSRequest(conn)
	if err != nil {
		return fmt.Errorf("reading resent pubKeyAuth: %w", err)
	}
	if !bytes.Equal(again.PubKeyAuth, req.PubKeyAuth) || !bytes.Equal(again.ClientNonce, req.ClientNonce) ||
		len(again.NegoTokens) != 0 {
		return errors.New("resent request differs from the first pubKeyAuth")
	}
	return sendTSRequest(conn, &tsRequest{Version: s.version, NegoTokens: tokens, PubKeyAuth: own})
}

// exportedSessionKey checks the Authenticate message's user and domain
// and recovers the exported session key as an NTLMv2 server would.
func (s *fakeCredSSPServer) exportedSessionKey(auth []byte) ([16]byte, error) {
	var exported [16]byte
	if len(auth) < 64 || binary.LittleEndian.Uint32(auth[8:12]) != ntlmAuthenticate {
		return exported, errors.New("not an NTLM Authenticate message")
	}
	if !bytes.Equal(field(auth, 36), encodeUTF16LE(s.user)) || !bytes.Equal(field(auth, 28), encodeUTF16LE(s.domain)) {
		return exported, errors.New("unexpected user or domain")
	}
	ntResponse, encryptedKey := field(auth, 20), field(auth, 52)
	if len(ntResponse) < 16 || len(encryptedKey) != 16 {
		return exported, errors.New("short NT response or session key")
	}
	ntowf := ntowfv2(s.password, s.user, s.domain)
	h := hmac.New(md5.New, ntowf[:])
	h.Write(ntResponse[:16])
	c, err := rc4.NewCipher(h.Sum(nil))
	if err != nil {
		return exported, err
	}
	c.XORKeyStream(exported[:], encryptedKey)
	return exported, nil
}

// pubKeyAuthPlain returns the plaintext pubKeyAuth carries in one
// direction: a SHA-256 binding hash from CredSSP 5, or before that the
// public key, with its first byte incremented in the server's reply.
func (s *fakeCredSSPServer) pubKeyAuthPlain(direction string, nonce []byte, fromServer bool) []byte {
	if s.version >= 5 {
		in := append([]byte("CredSSP "+direction+" Binding Hash\x00"), nonce...)
		sum := sha256.Sum256(append(in, s.subjectPubKey...))
		return sum[:]
	}
	key := bytes.Clone(s.subjectPubKey)
	if fromServer {
		key[0]++
	}
	return key
}

// directionKeys derives one direction's keys from the exported session
// key (MS-NLMP 3.4.5.2 and 3.4.5.3).
func directionKeys(exported [16]byte, direction string) ntlmKeys {
	return ntlmKeys{
		sign: signKey(exported[:], "session key to "+direction+" signing key magic constant\x00"),
		seal: sealKey(exported[:], "session key to "+direction+" sealing key magic constant\x00"),
	}
}

// rc4Handle returns a fresh RC4 handle for a sealing key.
func rc4Handle(key [16]byte) *rc4.Cipher {
	c, err := rc4.NewCipher(key[:])
	if err != nil {
		panic(err)
	}
	return c
}

// signature computes an NTLM signature with the package's own MAC.
func signature(k ntlmKeys, handle *rc4.Cipher, seq uint32, message []byte) [16]byte {
	return (&ntlmSeal{}).mac(k.sign[:], handle, seq, message)
}

// sealWith encrypts plain and prepends its signature.
func sealWith(k ntlmKeys, handle *rc4.Cipher, seq uint32, plain []byte) []byte {
	sealed := make([]byte, len(plain))
	handle.XORKeyStream(sealed, plain)
	sig := signature(k, handle, seq, plain)
	return append(sig[:], sealed...)
}

// unsealWith decrypts a sealed message and checks its signature.
func unsealWith(k ntlmKeys, handle *rc4.Cipher, seq uint32, data []byte) ([]byte, error) {
	if len(data) < 16 {
		return nil, errors.New("sealed message too short")
	}
	plain := make([]byte, len(data)-16)
	handle.XORKeyStream(plain, data[16:])
	if sig := signature(k, handle, seq, plain); !bytes.Equal(sig[:], data[:16]) {
		return nil, fmt.Errorf("signature with sequence number %d does not verify", seq)
	}
	return plain, nil
}

// field returns the payload an NTLM message field at off describes:
// a 16-bit length at off and a 32-bit offset at off+4.
func field(msg []byte, off int) []byte {
	n := int(binary.LittleEndian.Uint16(msg[off:]))
	at := int(binary.LittleEndian.Uint32(msg[off+4:]))
	if at+n > len(msg) {
		return nil
	}
	return msg[at : at+n]
}

// fakeChallenge returns an NTLM Challenge message with fakeServerFlags,
// a fixed server challenge and target info carrying a timestamp.
func fakeChallenge() []byte {
	name := encodeUTF16LE("TEST")
	var info []byte
	for _, av := range []struct {
		id    uint16
		value []byte
	}{
		{avNbDomainName, name},
		{avNbComputerName, encodeUTF16LE("SERVER")},
		{avDNSComputerName, encodeUTF16LE("server.test")},
		{0x0007, []byte{1, 2, 3, 4, 5, 6, 7, 8}}, // MsvAvTimestamp
		{avEOL, nil},
	} {
		info = binary.LittleEndian.AppendUint16(info, av.id)
		info = binary.LittleEndian.AppendUint16(info, uint16(len(av.value)))
		info = append(info, av.value...)
	}
	msg := make([]byte, 56, 56+len(name)+len(info))
	copy(msg[0:8], ntlmSignature[:])
	binary.LittleEndian.PutUint32(msg[8:12], ntlmChallenge)
	binary.LittleEndian.PutUint16(msg[12:14], uint16(len(name)))
	binary.LittleEndian.PutUint16(msg[14:16], uint16(len(name)))
	binary.LittleEndian.PutUint32(msg[16:20], 56)
	binary.LittleEndian.PutUint32(msg[20:24], fakeServerFlags)
	copy(msg[24:32], "chlng-08")
	binary.LittleEndian.PutUint16(msg[40:42], uint16(len(info)))
	binary.LittleEndian.PutUint16(msg[42:44], uint16(len(info)))
	binary.LittleEndian.PutUint32(msg[44:48], uint32(56+len(name)))
	msg[48], msg[49] = 10, 0
	return append(append(msg, name...), info...)
}

// serverNegTokenResp builds a server NegTokenResp with negState, an
// optional NTLM response token and an optional mechListMIC.
func serverNegTokenResp(negState int, token, mic []byte) []byte {
	content := asn1WrapExplicit(0xa0, []byte{0x0a, 0x01, byte(negState)})
	if token != nil {
		oid, _ := asn1.Marshal(oidNTLMSSP)
		content = append(content, asn1WrapExplicit(0xa1, oid)...)
		content = append(content, asn1WrapExplicit(0xa2, asn1WrapExplicit(0x04, token))...)
	}
	if mic != nil {
		content = append(content, asn1WrapExplicit(0xa3, asn1WrapExplicit(0x04, mic))...)
	}
	return asn1WrapExplicit(0xa1, asn1WrapExplicit(0x30, content))
}

// parseClientNegTokenResp returns the NTLM token and mechListMIC of the
// client's NegTokenResp.
func parseClientNegTokenResp(data []byte) (token, mic []byte, err error) {
	var outer, seq asn1.RawValue
	if _, err := asn1.Unmarshal(data, &outer); err != nil {
		return nil, nil, err
	}
	if _, err := asn1.Unmarshal(outer.Bytes, &seq); err != nil {
		return nil, nil, err
	}
	for rest := seq.Bytes; len(rest) > 0; {
		var item asn1.RawValue
		var err error
		if rest, err = asn1.Unmarshal(rest, &item); err != nil {
			return nil, nil, err
		}
		var octets []byte
		if _, err := asn1.Unmarshal(item.Bytes, &octets); err != nil {
			return nil, nil, err
		}
		switch item.Tag {
		case 2:
			token = octets
		case 3:
			mic = octets
		}
	}
	if token == nil || mic == nil {
		return nil, nil, errors.New("client NegTokenResp lacks its token or mechListMIC")
	}
	return token, mic, nil
}

// passwordFromCredentials decodes the password from TSCredentials.
func passwordFromCredentials(data []byte) (string, error) {
	var creds tsCredentials
	if _, err := asn1.Unmarshal(data, &creds); err != nil {
		return "", err
	}
	var pass tsPasswordCreds
	if _, err := asn1.Unmarshal(creds.Credentials, &pass); err != nil {
		return "", err
	}
	units := make([]uint16, len(pass.Password)/2)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(pass.Password[2*i:])
	}
	return string(utf16.Decode(units)), nil
}

// tlsPair returns the two ends of a TLS connection over an in-memory
// pipe, with a fresh self-signed server certificate, and the
// certificate's SubjectPublicKey.
func tlsPair(t *testing.T) (*tls.Conn, *tls.Conn, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "server.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	subjectPubKey, err := extractSubjectPublicKey(cert.RawSubjectPublicKeyInfo)
	if err != nil {
		t.Fatal(err)
	}
	a, b := net.Pipe()
	server := tls.Server(b, &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		MinVersion:   tls.VersionTLS12,
	})
	client := tls.Client(a, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12})
	errc := make(chan error, 1)
	go func() { errc <- server.HandshakeContext(t.Context()) }()
	if err := client.HandshakeContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	// Close the pipe, not the TLS connections: a TLS close waits up to
	// five seconds to deliver its alert to a peer that may not read.
	t.Cleanup(func() {
		a.Close()
		b.Close()
	})
	return client, server, subjectPubKey
}

// serverResult is what the fake server ended with.
type serverResult struct {
	password string
	err      error
}

// TestAuthenticateServerReplies runs Authenticate against a server that
// answers like Windows, like FreeRDP (echoing the client's pubKeyAuth or
// leaving it out until the client resends it), or never sends its own,
// with a valid, wrong or missing mechListMIC, with CredSSP 6 and 3. The
// server checks every client message and reports the password from the
// sealed credentials.
func TestAuthenticateServerReplies(t *testing.T) {
	tests := []struct {
		name    string
		mode    credsspServerMode
		mic     mechListMICStyle
		wantErr string
	}{
		{"Windows", replyLikeWindows, micValid, ""},
		{"FreeRDP echo", replyEchoLikeFreeRDP, micValid, ""},
		{"no pubKeyAuth", replyWithoutPubKeyAuth, micValid, ""},
		{"echo again", replyEchoAlways, micValid, "did not send its pubKeyAuth after the client resent"},
		{"echo without a token", replyEchoWithoutToken, micValid, "MAC verification failed"},
		{"empty reply", replyEmpty, micValid, "server did not send pubKeyAuth"},
		{"Windows without mechListMIC", replyLikeWindows, micNone, ""},
		{"FreeRDP echo without mechListMIC", replyEchoLikeFreeRDP, micNone, ""},
		{"Windows wrong mechListMIC", replyLikeWindows, micWrong, "mechListMIC does not verify"},
		{"FreeRDP echo wrong mechListMIC", replyEchoLikeFreeRDP, micWrong, "mechListMIC does not verify"},
		{"Windows unreadable final token", replyLikeWindows, micUnreadable, "decoding the server's final SPNEGO token"},
		{"own pubKeyAuth without a token", replyOwnWithoutToken, micValid, ""},
	}
	for _, version := range []int{MaxCredSSPVersion, 3} {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("%s v%d", tt.name, version), func(t *testing.T) {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("Authenticate panicked: %v", r)
					}
				}()
				client, server, subjectPubKey := tlsPair(t)
				srv := &fakeCredSSPServer{mode: tt.mode, mic: tt.mic, version: version, user: "alice",
					domain: "CORP", password: "s3cret", subjectPubKey: subjectPubKey}
				// A client that waits for a reply the server never sends
				// fails on this deadline instead of hanging the test.
				if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
					t.Fatal(err)
				}
				done := make(chan serverResult, 1)
				go func() {
					password, err := srv.run(server)
					done <- serverResult{password, err}
				}()
				err := Authenticate(client, slog.New(slog.DiscardHandler), "server.test",
					"CORP", "alice", "s3cret", MaxCredSSPVersion)
				if tt.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
						t.Fatalf("Authenticate error = %v, want one containing %q", err, tt.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatalf("Authenticate: %v", err)
				}
				select {
				case r := <-done:
					if r.err != nil || r.password != "s3cret" {
						t.Fatalf("server got password %q, error %v", r.password, r.err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("server did not finish")
				}
			})
		}
	}
}
