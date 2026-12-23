// Package rdptest is a fake RDP server for tests. It answers a client's
// connection sequence over TLS without NLA, through finalization, and
// builds the server messages the client tests send: an X.224 Connection
// Confirm, an MCS Connect Response, Share Data PDUs and bitmap updates.
//
// [Handshake] serves one connection, such as one end of a [net.Pipe]
// that a client's dialer returns. [Listen] serves every connection to a
// loopback port, for clients that dial on their own.
package rdptest

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/ber"
	"github.com/frostedpinecone/gopher-rdp/protocol/caps"
	"github.com/frostedpinecone/gopher-rdp/protocol/lic"
	"github.com/frostedpinecone/gopher-rdp/protocol/mcs"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/frostedpinecone/gopher-rdp/protocol/sec"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
)

// Channel IDs the server assigns.
const (
	IOChannel    uint16 = 1003 // the I/O channel
	FirstChannel uint16 = 1004 // the first static virtual channel
	serverID     uint16 = 1007 // the initiator of the server's Send Data Indications
)

// handshakeTime bounds a whole handshake.
const handshakeTime = 20 * time.Second

// u16 converts a length the fixture computed to 16 bits.
func u16(n int) uint16 {
	if n < 0 || n > math.MaxUint16 {
		panic(fmt.Sprintf("rdptest: %d does not fit in 16 bits", n))
	}
	return uint16(n)
}

// Certificate returns a self-signed certificate for 127.0.0.1.
func Certificate(tb testing.TB) tls.Certificate {
	tb.Helper()
	cert, err := newCertificate()
	if err != nil {
		tb.Fatal(err)
	}
	return cert
}

// newCertificate creates a self-signed certificate for 127.0.0.1.
func newCertificate() (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

// ReadTPKT reads one TPKT packet and returns what follows its header.
func ReadTPKT(r io.Reader) ([]byte, error) {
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

// Confirm builds an X.224 Connection Confirm that selects a protocol or,
// when ok is false, refuses the request.
func Confirm(selected uint32, ok bool) []byte {
	record := []byte{x224.TypeRDPNegRsp, 0, 8, 0}
	if !ok {
		record[0], selected = x224.TypeRDPNegFail, 1
	}
	record = binary.LittleEndian.AppendUint32(record, selected)
	return slices.Concat([]byte{3, 0, 0, 19, 14, x224.TypeConnectionConfirm, 0, 0, 0x12, 0x34, 0}, record)
}

// ConfirmTLS selects TLS and accepts monitor layouts in Connect Initial.
func ConfirmTLS() []byte {
	reply := Confirm(x224.ProtocolSSL, true)
	reply[12] = x224.ExtendedClientDataSupported // RDP_NEG_RSP flags
	return reply
}

// DataTPDU wraps an MCS PDU in TPKT and X.224 Data headers.
func DataTPDU(mcsPDU []byte) []byte {
	b := binary.BigEndian.AppendUint16([]byte{3, 0}, u16(7+len(mcsPDU)))
	return slices.Concat(b, []byte{2, 0xf0, 0x80}, mcsPDU)
}

// perLength encodes a PER length determinant.
func perLength(n int) []byte {
	if n < 0x80 {
		return []byte{byte(n & 0x7f)}
	}
	return binary.BigEndian.AppendUint16(nil, 0x8000|u16(n))
}

// ServerCore builds the Server Core Data block (MS-RDPBCGR 2.2.1.4.2)
// with the given optional fields: clientRequestedProtocols, then
// earlyCapabilityFlags.
func ServerCore(optional ...uint32) []byte {
	core := binary.LittleEndian.AppendUint16(nil, mcs.ServerCoreDataType)
	core = binary.LittleEndian.AppendUint16(core, u16(8+4*len(optional)))
	core = binary.LittleEndian.AppendUint32(core, mcs.VersionRDP5)
	for _, field := range optional {
		core = binary.LittleEndian.AppendUint32(core, field)
	}
	return core
}

// ConnectResponse builds an MCS Connect Response with the given result
// whose server network data assigns IDs from [FirstChannel] to n static
// channels. It reports no requested security protocols.
func ConnectResponse(result, n int) []byte {
	return ConnectResponseCore(ServerCore(0, 0), result, n)
}

// ConnectResponseCore is [ConnectResponse] with core as its first block,
// from [ServerCore] or nil to leave it out.
func ConnectResponseCore(core []byte, result, n int) []byte {
	security := binary.LittleEndian.AppendUint16(nil, mcs.ServerSecurityDataType)
	security = binary.LittleEndian.AppendUint16(security, 12)
	security = append(security, make([]byte, 8)...)
	network := binary.LittleEndian.AppendUint16(nil, mcs.ServerNetworkDataType)
	network = binary.LittleEndian.AppendUint16(network, u16(8+2*n+2*(n%2)))
	network = binary.LittleEndian.AppendUint16(network, IOChannel)
	network = binary.LittleEndian.AppendUint16(network, u16(n))
	for i := range n {
		network = binary.LittleEndian.AppendUint16(network, FirstChannel+u16(i))
	}
	network = append(network, make([]byte, 2*(n%2))...)
	blocks := slices.Concat(core, security, network)
	gcc := slices.Concat(make([]byte, 5), []byte("McDn"), perLength(len(blocks)), blocks)

	var content bytes.Buffer
	err := errors.Join(
		ber.WriteEnumerated(&content, result),
		ber.WriteInteger(&content, 0),
		ber.WriteDomainParameters(&content, ber.DomainParameters{
			MaxChannelIDs: 34, MaxUserIDs: 2, NumPriorities: 1, MaxHeight: 1, MaxMCSPDUSize: 65535, ProtocolVersion: 2,
		}),
		ber.WriteOctetString(&content, gcc),
	)
	var full bytes.Buffer
	err = errors.Join(err,
		ber.WriteTag(&full, ber.ClassApplication, ber.Constructed, mcs.TagConnectResponse),
		ber.WriteLength(&full, content.Len()))
	if err != nil {
		panic(err) // a bytes.Buffer does not fail
	}
	full.Write(content.Bytes())
	return DataTPDU(full.Bytes())
}

// SendData wraps data in a Send Data Indication on channel.
func SendData(channel uint16, data []byte) []byte {
	indication := mcs.EncodeSendDataRequest(serverID, channel, data)
	indication[0] = mcs.DomainMCSPDUSendDataIndication
	return DataTPDU(indication)
}

// SharePDU builds a Share Data PDU of type pduType2 from the server.
// Compressed fixtures default to equal packet lengths. Set bytes 12–13
// to the expanded packet length when a match changes the size.
func SharePDU(pduType2, compression byte, payload []byte) []byte {
	size := u16(18 + len(payload))
	plain, compressed := u16(len(payload)), uint16(0)
	if compression&0x20 != 0 {
		plain, compressed = size, size
	}
	b := binary.LittleEndian.AppendUint16(nil, size)
	b = binary.LittleEndian.AppendUint16(b, pdu.TypeData)
	b = binary.LittleEndian.AppendUint16(b, 1002)
	b = binary.LittleEndian.AppendUint32(b, 0x10000)
	b = append(b, 0, 1)
	b = binary.LittleEndian.AppendUint16(b, plain)
	b = append(b, pduType2, compression)
	b = binary.LittleEndian.AppendUint16(b, compressed)
	return append(b, payload...)
}

// ShareData builds a Share Data PDU on the I/O channel, ready to write.
func ShareData(pduType2, compression byte, payload []byte) []byte {
	return SendData(IOChannel, SharePDU(pduType2, compression, payload))
}

// BitmapPayload builds an uncompressed bitmap update payload with one
// 16-bit row of pixels whose left end is at x, y on the desktop.
func BitmapPayload(x, y uint16, pixels []byte) []byte {
	payload := binary.LittleEndian.AppendUint16(nil, 1) // UPDATETYPE_BITMAP
	payload = binary.LittleEndian.AppendUint16(payload, 1)
	w := max(u16(len(pixels)/2), 1)
	for _, v := range []uint16{x, y, x + w - 1, y, w, 1, 16, 0, u16(len(pixels))} {
		// destLeft, destTop, destRight, destBottom, width, height,
		// bitsPerPixel, flags and bitmapLength.
		payload = binary.LittleEndian.AppendUint16(payload, v)
	}
	return append(payload, pixels...)
}

// Frame builds a bitmap update that paints one pixel at x, y; the first
// byte of the update's data is value.
func Frame(x, y uint16, value byte) []byte {
	return ShareData(pdu.PDUType2Update, 0, BitmapPayload(x, y, []byte{value, 0x7f}))
}

// Synchronize builds the server's Synchronize PDU.
func Synchronize() []byte {
	return ShareData(pdu.PDUType2Synchronize, 0, []byte{1, 0, 0xea, 3})
}

// Cooperate builds the server's Control PDU with the Cooperate action.
func Cooperate() []byte {
	return ShareData(pdu.PDUType2Control, 0, pdu.EncodeControl(pdu.ControlCooperate))
}

// FontMap builds the Font Map PDU that ends finalization.
func FontMap() []byte {
	return ShareData(pdu.PDUType2FontMap, 0, []byte{0, 0, 0, 0, 3, 0, 4, 0})
}

// validClient builds the licensing message that skips licensing.
func validClient() []byte {
	body := binary.LittleEndian.AppendUint32(nil, lic.StatusValidClient)
	body = binary.LittleEndian.AppendUint32(body, lic.STNoTransition)
	message := slices.Concat(sec.EncodeBasicSecurityHeader(sec.BasicSecurityHeader{Flags: sec.LicensePkt}),
		lic.EncodePreamble(lic.ErrorAlert, lic.PreambleVersion30, u16(4+len(body))), body)
	return SendData(IOChannel, message)
}

// DeactivateAll builds the server's Deactivate All PDU, which starts a
// reactivation.
func DeactivateAll() []byte {
	return SendData(IOChannel, []byte{13, 0, 0x16, 0, 0xea, 3, 1, 2, 3, 4, 1, 0, 0})
}

// Reactivate runs a reactivation on an established session: the
// Deactivate All and a Demand Active, the server's Synchronize and
// Cooperate once the client has sent its Confirm Active, Synchronize
// and two Controls, then the messages in beforeFontMap and the Font Map
// once it has sent its Input Synchronize and Font List.
func Reactivate(tb testing.TB, server io.ReadWriter, beforeFontMap ...[]byte) {
	tb.Helper()
	if err := exchange(server, 0, DeactivateAll(), DemandActive()); err != nil {
		tb.Fatal(err)
	}
	if err := exchange(server, 4, Synchronize(), Cooperate()); err != nil {
		tb.Fatal(err)
	}
	if err := exchange(server, 2, append(slices.Clone(beforeFontMap), FontMap())...); err != nil {
		tb.Fatal(err)
	}
}

// DesktopDemandActive builds a Demand Active PDU, for share 0x04030201,
// whose only capability is a Bitmap capability with the server's
// desktop size and color depth.
func DesktopDemandActive(width, height, depth uint16) []byte {
	set := caps.EncodeBitmap(width, height, depth)
	b := binary.LittleEndian.AppendUint16(nil, u16(6+4+2+2+4+len(set)+4))
	b = binary.LittleEndian.AppendUint16(b, pdu.TypeDemandActive)
	b = binary.LittleEndian.AppendUint16(b, 1002)
	b = append(b, 1, 2, 3, 4)                                // share ID
	b = binary.LittleEndian.AppendUint16(b, 0)               // lengthSourceDescriptor
	b = binary.LittleEndian.AppendUint16(b, u16(4+len(set))) // lengthCombinedCapabilities
	b = append(b, 1, 0, 0, 0)                                // numberCapabilities and padding
	b = append(b, set...)
	return SendData(IOChannel, append(b, 5, 6, 7, 8)) // session ID
}

// DemandActive builds a Demand Active PDU with no optional capabilities.
func DemandActive() []byte {
	return SendData(IOChannel, []byte{22, 0, 0x11, 0, 0xea, 3, 1, 2, 3, 4, 0, 0, 4, 0, 0, 0, 0, 0, 5, 6, 7, 8})
}

// requestedChannels returns how many static channels a Connect Initial
// asks for, from its Client Network Data block (type 0xC003).
func requestedChannels(connectInitial []byte) (int, error) {
	b := connectInitial
	for i := 0; i+8 <= len(b); i++ {
		size := int(binary.LittleEndian.Uint16(b[i+2:]))
		count := int(binary.LittleEndian.Uint32(b[i+4:]))
		if binary.LittleEndian.Uint16(b[i:]) == 0xC003 && count <= 31 && size == 8+12*count && i+size <= len(b) {
			return count, nil
		}
	}
	return 0, errors.New("rdptest: Connect Initial has no network data")
}

// Monitor is one monitor a client announced, with its right and bottom
// edges exclusive.
type Monitor struct {
	X, Y, Width, Height int
	Primary             bool
}

// ClientMonitors returns the monitors in a Connect Initial's Client
// Monitor Data block (type 0xC005): a 12-byte header, then 20 bytes per
// monitor holding inclusive left, top, right and bottom edges and flags.
// It returns nil when there is no such block.
func ClientMonitors(connectInitial []byte) []Monitor {
	b := connectInitial
	for i := 0; i+12 <= len(b); i++ {
		size := int(binary.LittleEndian.Uint16(b[i+2:]))
		count := int(binary.LittleEndian.Uint32(b[i+8:]))
		if binary.LittleEndian.Uint16(b[i:]) != 0xC005 || count > 16 || size != 12+20*count || i+size > len(b) {
			continue
		}
		monitors := make([]Monitor, count)
		for j := range monitors {
			d := b[i+12+20*j:]
			left, top, right, bottom := signed32(d), signed32(d[4:]), signed32(d[8:]), signed32(d[12:])
			monitors[j] = Monitor{left, top, right - left + 1, bottom - top + 1, binary.LittleEndian.Uint32(d[16:]) == 1}
		}
		return monitors
	}
	return nil
}

// signed32 reads a little-endian signed 32-bit value.
func signed32(b []byte) int {
	return int(int32(b[0]) | int32(b[1])<<8 | int32(b[2])<<16 | int32(b[3])<<24)
}

// Handshake answers a client's connection sequence on conn: an X.224
// Connection Confirm that selects TLS, the TLS handshake, MCS with an ID
// for each static channel the client asks for, licensing, the Demand
// Active and the server's Synchronize and Cooperate. It returns the TLS
// connection after the client's Font List, before the Font Map that
// ends finalization, and leaves conn's 20-second deadline in place.
func Handshake(tb testing.TB, conn net.Conn) *tls.Conn {
	tb.Helper()
	server, _, err := handshake(conn, Certificate(tb), DemandActive())
	if err != nil {
		tb.Fatal(err)
	}
	return server
}

// handshake runs [Handshake]'s sequence with demand as the Demand Active
// and returns the TLS connection, the client's Connect Initial and the
// first error.
func handshake(conn net.Conn, cert tls.Certificate, demand []byte) (*tls.Conn, []byte, error) {
	if err := conn.SetDeadline(time.Now().Add(handshakeTime)); err != nil {
		return nil, nil, err
	}
	request, err := ReadTPKT(conn)
	if err != nil {
		return nil, nil, fmt.Errorf("rdptest: X.224 request: %w", err)
	}
	if len(request) < 4 {
		return nil, nil, fmt.Errorf("rdptest: X.224 request of %d bytes", len(request))
	}
	if _, err := conn.Write(ConfirmTLS()); err != nil {
		return nil, nil, err
	}
	server := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	connectInitial, err := connectMCS(server, binary.LittleEndian.Uint32(request[len(request)-4:]))
	if err != nil {
		return nil, nil, err
	}
	steps := []struct {
		read  int // client messages to read first
		write [][]byte
	}{
		{1, [][]byte{validClient(), demand}},      // after Client Info
		{4, [][]byte{Synchronize(), Cooperate()}}, // after Confirm Active, Synchronize and two Controls
		{2, nil}, // Input Synchronize and Font List
	}
	for _, step := range steps {
		if err := exchange(server, step.read, step.write...); err != nil {
			return nil, nil, err
		}
	}
	return server, connectInitial, nil
}

// connectMCS answers the Connect Initial, Erect Domain, Attach User and
// every Channel Join Request, and returns the Connect Initial. The user
// channel follows the static ones. The response repeats requested, the
// protocols of the X.224 request.
func connectMCS(server *tls.Conn, requested uint32) ([]byte, error) {
	connectInitial, err := ReadTPKT(server)
	if err != nil {
		return nil, fmt.Errorf("rdptest: Connect Initial: %w", err)
	}
	n, err := requestedChannels(connectInitial)
	if err != nil {
		return nil, err
	}
	user := binary.BigEndian.AppendUint16([]byte{0x2e, 0}, u16(3+n)) // user ID 1004+n, as an offset from 1001
	if err := exchange(server, 0, ConnectResponseCore(ServerCore(requested, 0), 0, n)); err != nil {
		return nil, err
	}
	if err := exchange(server, 2, DataTPDU(user)); err != nil { // after Erect Domain and Attach User
		return nil, err
	}
	for range 2 + n { // the user channel, the I/O channel and each static channel
		request, err := ReadTPKT(server)
		if err != nil {
			return nil, fmt.Errorf("rdptest: Channel Join Request: %w", err)
		}
		if len(request) < 8 {
			return nil, fmt.Errorf("rdptest: Channel Join Request of %d bytes", len(request))
		}
		channel := request[6:8]
		joined := slices.Concat([]byte{0x3e, 0}, user[2:], channel, channel)
		if _, err := server.Write(DataTPDU(joined)); err != nil {
			return nil, err
		}
	}
	return connectInitial, nil
}

// exchange reads n client messages, then writes each message.
func exchange(conn io.ReadWriter, n int, messages ...[]byte) error {
	for range n {
		if _, err := ReadTPKT(conn); err != nil {
			return fmt.Errorf("rdptest: reading the client: %w", err)
		}
	}
	for _, m := range messages {
		if _, err := conn.Write(m); err != nil {
			return fmt.Errorf("rdptest: writing to the client: %w", err)
		}
	}
	return nil
}
