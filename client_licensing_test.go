package rdp

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/lic"
	"github.com/frostedpinecone/gopher-rdp/protocol/mcs"
	"github.com/frostedpinecone/gopher-rdp/protocol/sec"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
)

// licenseKey is a 1024-bit RSA key shared by the licensing tests.
var licenseKey = func() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		panic(err)
	}
	return key
}()

// reversed returns b in the opposite byte order: RDP's RSA numbers are
// little-endian.
func reversed(b []byte) []byte {
	r := slices.Clone(b)
	slices.Reverse(r)
	return r
}

// proprietaryCert wraps licenseKey's public key in a proprietary server
// certificate with an empty signature.
func proprietaryCert() []byte {
	modulus := reversed(licenseKey.N.FillBytes(make([]byte, 128)))
	blob := binary.LittleEndian.AppendUint32(nil, 0x31415352) // "RSA1"
	blob = binary.LittleEndian.AppendUint32(blob, 128+8)
	blob = binary.LittleEndian.AppendUint32(blob, 1024)
	blob = binary.LittleEndian.AppendUint32(blob, 127)
	blob = binary.LittleEndian.AppendUint32(blob, uint32(licenseKey.E))
	blob = slices.Concat(blob, modulus, make([]byte, 8))
	cert := slices.Concat(binary.LittleEndian.AppendUint32(nil, 1), binary.LittleEndian.AppendUint32(nil, 1),
		binary.LittleEndian.AppendUint32(nil, 1))
	cert = binary.LittleEndian.AppendUint16(cert, 6)
	cert = binary.LittleEndian.AppendUint16(cert, uint16(len(blob)))
	cert = append(cert, blob...)
	cert = binary.LittleEndian.AppendUint16(cert, 8)
	cert = binary.LittleEndian.AppendUint16(cert, 72)
	return append(cert, make([]byte, 72)...)
}

// licBlob encodes a LICENSE_BINARY_BLOB by hand, independently of the
// encoder under test.
func licBlob(typ uint16, data []byte) []byte {
	b := binary.LittleEndian.AppendUint16(nil, typ)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(data)))
	return append(b, data...)
}

// licenseRequest is a SERVER_LICENSE_REQUEST body with the given random.
func licenseRequest(serverRandom []byte) []byte {
	body := slices.Clone(serverRandom)
	body = binary.LittleEndian.AppendUint32(body, 0x00030000)
	for _, name := range []string{"T\x00\x00\x00", "P\x00\x00\x00"} {
		body = binary.LittleEndian.AppendUint32(body, uint32(len(name)))
		body = append(body, name...)
	}
	body = append(body, licBlob(lic.BBKeyExchAlgBlob, binary.LittleEndian.AppendUint32(nil, lic.KeyExchAlgRSA))...)
	body = append(body, licBlob(lic.BBCertificateBlob, proprietaryCert())...)
	body = binary.LittleEndian.AppendUint32(body, 1)
	return append(body, licBlob(lic.BBScopeBlob, []byte("scope\x00"))...)
}

// errorAlert is a LICENSING_ERROR_MESSAGE body.
func errorAlert(code uint32) []byte {
	b := binary.LittleEndian.AppendUint32(nil, code)
	return binary.LittleEndian.AppendUint32(b, lic.STNoTransition)
}

// licenseServer answers the client's licensing messages over an
// in-memory connection and records what it verified.
type licenseServer struct {
	conn net.Conn
	tpkt *tpkt.Conn
	err  error

	username, machine string
	nameTypes         [2]uint16 // the user and machine name blob types
	platformID        uint32    // from the new license request
	randoms           [][]byte  // the client random and pre-master secret
	verified          bool
	extra             int    // messages after the script ended
	clientLog         string // the client's warnings
}

// send writes a licensing message on the I/O channel.
func (s *licenseServer) send(msgType byte, body []byte) error {
	message := slices.Concat(sec.EncodeBasicSecurityHeader(sec.BasicSecurityHeader{Flags: sec.LicensePkt}),
		lic.EncodePreamble(msgType, lic.PreambleVersion30, uint16(4+len(body))), body)
	indication := mcs.EncodeSendDataRequest(1007, 1003, message)
	indication[0] = mcs.DomainMCSPDUSendDataIndication
	_, err := s.conn.Write(rdptest.DataTPDU(indication))
	return err
}

// receive reads the client's next licensing message.
func (s *licenseServer) receive() (byte, []byte, error) {
	packet, err := s.tpkt.Read()
	if err != nil {
		return 0, nil, err
	}
	request, err := x224.DecodeDataTPDU(packet)
	if err != nil {
		return 0, nil, err
	}
	request[0] = mcs.DomainMCSPDUSendDataIndication
	_, data, err := mcs.DecodeSendDataIndication(discardLogger, request)
	if err != nil || len(data) < 4 {
		return 0, nil, errors.Join(err, errors.New("short licensing message"))
	}
	preamble, body, err := lic.DecodePreamble(discardLogger, data[4:])
	return preamble.MsgType, body, err
}

// handshake runs a whole licensing exchange. tamperMAC corrupts the
// challenge's MAC, which the client tolerates.
func (s *licenseServer) handshake(tamperMAC bool) error {
	serverRandom := bytes.Repeat([]byte{0x5a}, 32)
	if err := s.send(lic.LicenseRequest, licenseRequest(serverRandom)); err != nil {
		return err
	}
	msgType, body, err := s.receive()
	if err != nil || msgType != lic.NewLicenseRequest || len(body) < 40 {
		return errors.Join(err, fmt.Errorf("message %#x of %d bytes instead of a new license request", msgType, len(body)))
	}
	clientRandom := body[8:40]
	premaster, rest, err := lic.DecodeBlob(body[40:])
	user, rest, err2 := lic.DecodeBlob(rest)
	machine, _, err3 := lic.DecodeBlob(rest)
	if err := errors.Join(err, err2, err3); err != nil {
		return err
	}
	s.username, s.machine = string(bytes.TrimRight(user.Data, "\x00")), string(bytes.TrimRight(machine.Data, "\x00"))
	s.nameTypes, s.platformID = [2]uint16{user.Type, machine.Type}, binary.LittleEndian.Uint32(body[4:8])
	secret := new(big.Int).Exp(new(big.Int).SetBytes(reversed(premaster.Data)), licenseKey.D, licenseKey.N)
	preMaster := reversed(secret.FillBytes(make([]byte, 128)))[:48]
	s.randoms = [][]byte{clientRandom, preMaster}
	keys := lic.DeriveLicenseKeys(preMaster, clientRandom, serverRandom)

	challenge := []byte("TEST\x00")
	mac := keys.MAC(challenge)
	if tamperMAC {
		mac[0] ^= 0xff
	}
	encrypted := licBlob(lic.BBEncryptedBlob, keys.Encrypt(challenge))
	if err := s.send(lic.PlatformChallenge, slices.Concat(make([]byte, 4), encrypted, mac)); err != nil {
		return err
	}
	if msgType, body, err = s.receive(); err != nil || msgType != lic.PlatformChallengeResponse {
		return errors.Join(err, fmt.Errorf("message %#x instead of a challenge response", msgType))
	}
	response, rest, err := lic.DecodeBlob(body)
	hwid, rest, err2 := lic.DecodeBlob(rest)
	if err := errors.Join(err, err2); err != nil || len(rest) != 16 {
		return errors.Join(err, errors.New("short challenge response"))
	}
	// PLATFORM_CHALLENGE_RESPONSE_DATA (MS-RDPELE 2.2.2.5.1): version
	// 0x0100, OTHER_PLATFORMCHALLENGE_TYPE, LICENSE_DETAIL_DETAIL and
	// the challenge with its length, as FreeRDP sends it. The hardware
	// ID starts with the platform ID of MS-RDPELE section 4.2.
	wantResponse := slices.Concat([]byte{0x00, 0x01, 0x00, 0xFF, 0x03, 0x00, byte(len(challenge)), 0}, challenge)
	wantHWID := slices.Concat([]byte{0x00, 0x00, 0x01, 0x04}, make([]byte, 16))
	s.verified = bytes.Equal(keys.Decrypt(response.Data), wantResponse) && bytes.Equal(keys.Decrypt(hwid.Data), wantHWID) &&
		bytes.Equal(rest, keys.MAC(slices.Concat(wantResponse, wantHWID)))
	return nil
}

// licensingClient connects a client to a license server that runs
// script, and returns the client's result once the server is done. The
// server then counts what else the client sends until it closes.
func licensingClient(t *testing.T, host, user string, script func(*licenseServer) error) (*licenseServer, error) {
	t.Helper()
	clientSide, serverSide := net.Pipe()
	t.Cleanup(func() { clientSide.Close(); serverSide.Close() })
	deadline := time.Now().Add(5 * time.Second)
	if err := errors.Join(clientSide.SetDeadline(deadline), serverSide.SetDeadline(deadline)); err != nil {
		t.Fatal(err)
	}
	opts := DefaultOptions()
	opts.Host, opts.Username = host, user
	var logs bytes.Buffer
	c := &Client{opts: opts, logMcs: discardLogger, ioChannelID: 1003, userChannelID: 1007,
		logLic:   slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})),
		tpktConn: tpkt.NewConn(clientSide, discardLogger)}
	s := &licenseServer{conn: serverSide, tpkt: tpkt.NewConn(serverSide, discardLogger)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if s.err = script(s); s.err != nil {
			return
		}
		for {
			if _, _, err := s.receive(); err != nil {
				return
			}
			s.extra++
		}
	}()
	err := c.handleLicensing()
	clientSide.Close()
	<-done
	s.clientLog = logs.String()
	return s, err
}

// TestLicensingHandshake completes MS-RDPELE with a license server: the
// client names itself, encrypts its pre-master secret with the server's
// key and answers the platform challenge with the expected response,
// HWID and MAC. A wrong MAC on the challenge only logs a warning.
func TestLicensingHandshake(t *testing.T) {
	for _, tamper := range []bool{false, true} {
		t.Run(fmt.Sprint("tampered MAC ", tamper), func(t *testing.T) {
			s, err := licensingClient(t, "a-very-long-host.example", "user", func(s *licenseServer) error {
				if err := s.handshake(tamper); err != nil {
					return err
				}
				return s.send(lic.NewLicense, nil)
			})
			if err != nil || s.err != nil || !s.verified || s.extra != 0 || s.username != "user" || s.machine != "gopher-rdp" {
				t.Fatalf("client %v, server %v, verified %v, %d more messages, user %q, machine %q",
					err, s.err, s.verified, s.extra, s.username, s.machine)
			}
			// BB_CLIENT_USER_NAME_BLOB, BB_CLIENT_MACHINE_NAME_BLOB and
			// CLIENT_OS_ID_WINNT_POST_52 | CLIENT_IMAGE_ID_MICROSOFT
			// (MS-RDPELE 2.2.2.2 and its example in section 4.2).
			if s.nameTypes != [2]uint16{0x000F, 0x0010} || s.platformID != 0x04010000 {
				t.Fatalf("name blob types %#04x, platform ID %#08x", s.nameTypes, s.platformID)
			}
			for _, random := range s.randoms {
				if !slices.ContainsFunc(random, func(b byte) bool { return b != 0 }) {
					t.Fatalf("random of %d bytes is all zero", len(random))
				}
			}
			if warned := strings.Contains(s.clientLog, "MAC mismatch"); warned != tamper {
				t.Fatalf("MAC warning %v, want %v: %q", warned, tamper, s.clientLog)
			}
		})
	}
}

// TestLicensingOutcomes checks how each stage ends on an error alert,
// a license and an unexpected message.
func TestLicensingOutcomes(t *testing.T) {
	stages := map[string]func(*licenseServer) error{
		"first message": func(*licenseServer) error { return nil },
		"after new license request": func(s *licenseServer) error {
			if err := s.send(lic.LicenseRequest, licenseRequest(make([]byte, 32))); err != nil {
				return err
			}
			_, _, err := s.receive()
			return err
		},
		"after challenge response": func(s *licenseServer) error { return s.handshake(false) },
	}
	for name, reach := range stages {
		for _, tc := range []struct {
			end     string
			msgType byte
			body    []byte
			ok      bool
		}{
			{"valid client", lic.ErrorAlert, errorAlert(lic.StatusValidClient), true},
			{"no license", lic.ErrorAlert, errorAlert(lic.ErrNoLicense), false},
			{"short alert", lic.ErrorAlert, []byte{7, 0, 0}, false},
			{"new license", lic.NewLicense, nil, name == "after challenge response"},
			{"upgraded license", lic.UpgradeLicense, nil, name == "after challenge response"},
			// An unexpected message type is refused even when its body
			// would be a STATUS_VALID_CLIENT alert.
			{"unexpected", lic.LicenseInfo, errorAlert(lic.StatusValidClient), false},
		} {
			t.Run(name+"/"+tc.end, func(t *testing.T) {
				s, err := licensingClient(t, "server.example", "user", func(s *licenseServer) error {
					if err := reach(s); err != nil {
						return err
					}
					return s.send(tc.msgType, tc.body)
				})
				if s.err != nil || s.extra != 0 || (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrLicensingFailed)) {
					t.Fatalf("client %v, server %v, %d more messages", err, s.err, s.extra)
				}
			})
		}
	}
}

// TestLicensingLongUserName refuses a user name too long for the new
// license request's 16-bit message size, and sends nothing.
func TestLicensingLongUserName(t *testing.T) {
	// The name fits its blob, but with the encrypted pre-master secret
	// and the machine name the message exceeds 65535 bytes.
	s, err := licensingClient(t, "server.example", strings.Repeat("u", 65478), func(s *licenseServer) error {
		return s.send(lic.LicenseRequest, licenseRequest(make([]byte, 32)))
	})
	if !errors.Is(err, ErrLicensingFailed) || !strings.Contains(fmt.Sprint(err), "16-bit length") || s.err != nil || s.extra != 0 {
		t.Fatalf("client %v, server %v, %d more messages", err, s.err, s.extra)
	}
}

// TestLicensingOutOfOrder refuses a platform challenge that arrives
// before the license request, without answering it, even when its body
// would parse as a license request.
func TestLicensingOutOfOrder(t *testing.T) {
	s, err := licensingClient(t, "server.example", "user", func(s *licenseServer) error {
		return s.send(lic.PlatformChallenge, licenseRequest(make([]byte, 32)))
	})
	if !errors.Is(err, ErrLicensingFailed) || s.err != nil || s.extra != 0 {
		t.Fatalf("client %v, server %v, %d more messages", err, s.err, s.extra)
	}
}
