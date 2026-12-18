package rdp

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/protocol/mcs"
	"github.com/frostedpinecone/gopher-rdp/protocol/mppc"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
)

// serverPacket is a scripted server packet and the name the event log
// gives it.
type serverPacket struct {
	name string
	data []byte
}

// finalizationConn feeds the client one scripted server packet at a
// time and logs, in order, each PDU the client sends ("> name") and each
// server packet it starts reading ("< name").
type finalizationConn struct {
	net.Conn
	packets []serverPacket
	current []byte
	events  []string
}

// Read returns the rest of the current server packet, starting the next
// one only when the client asks for more data.
func (f *finalizationConn) Read(b []byte) (int, error) {
	if len(f.current) == 0 {
		if len(f.packets) == 0 {
			return 0, io.EOF
		}
		f.events = append(f.events, "< "+f.packets[0].name)
		f.current, f.packets = f.packets[0].data, f.packets[1:]
	}
	n := copy(b, f.current)
	f.current = f.current[n:]
	return n, nil
}

// Write logs the Share Data PDU the client sends.
func (f *finalizationConn) Write(b []byte) (int, error) {
	f.events = append(f.events, "> "+clientPDUName(b))
	return len(b), nil
}

// clientPDUName names a client Share Data PDU by its type, with the
// action of a Control PDU and the first event of an Input PDU.
func clientPDUName(packet []byte) string {
	request, err := x224.DecodeDataTPDU(packet[4:])
	if err != nil {
		return err.Error()
	}
	request[0] = mcs.DomainMCSPDUSendDataIndication
	_, data, err := mcs.DecodeSendDataIndication(discardLogger, request)
	if err != nil {
		return err.Error()
	}
	_, rest, err := pdu.DecodeShareControlHeader(discardLogger, data)
	if err != nil {
		return err.Error()
	}
	hdr, payload, err := pdu.DecodeShareDataHeader(discardLogger, rest)
	if err != nil {
		return err.Error()
	}
	switch hdr.PDUType2 {
	case pdu.PDUType2Synchronize:
		return fmt.Sprintf("synchronize %d", binary.LittleEndian.Uint16(payload[2:]))
	case pdu.PDUType2Control:
		return fmt.Sprintf("control %d", binary.LittleEndian.Uint16(payload))
	case pdu.PDUType2Input:
		return fmt.Sprintf("input %d", binary.LittleEndian.Uint16(payload[pdu.InputPDUHeaderSize+4:]))
	case pdu.PDUType2FontList:
		return "font list"
	default:
		return fmt.Sprintf("type %d", hdr.PDUType2)
	}
}

// serverSendData wraps data in a Send Data Indication on channel.
func serverSendData(channel uint16, data []byte) []byte {
	indication := mcs.EncodeSendDataRequest(1007, channel, data)
	indication[0] = mcs.DomainMCSPDUSendDataIndication
	return dataTPDU(indication)
}

// serverShareData is a server Share Data PDU on the I/O channel.
func serverShareData(name string, pduType2, compression byte, payload []byte) serverPacket {
	return serverPacket{name, serverSendData(1003, sharePDU(pduType2, compression, payload))}
}

// Server finalization PDUs for the tests.
var (
	syncPDU      = serverShareData("sync", pdu.PDUType2Synchronize, 0, []byte{1, 0, 0xea, 3})
	cooperatePDU = serverShareData("cooperate", pdu.PDUType2Control, 0, pdu.EncodeControl(pdu.ControlCooperate))
	grantedPDU   = serverShareData("granted", pdu.PDUType2Control, 0, pdu.EncodeControl(pdu.ControlGrantedControl))
	fontMapPDU   = serverShareData("font map", pdu.PDUType2FontMap, 0, []byte{0, 0, 0, 0, 3, 0, 4, 0})
	updatePDU    = serverShareData("update", pdu.PDUType2Update, 0, []byte{3, 0})
	channelPDU   = serverPacket{"channel", serverSendData(1004, channelChunk(2, chunkFirst|chunkLast, "hi"))}
)

// errorInfoPDU is a Set Error Info PDU with the given code.
func errorInfoPDU(code uint32, compression byte) serverPacket {
	return serverShareData(fmt.Sprintf("error %d", code), pdu.PDUType2SetErrorInfo, compression,
		binary.LittleEndian.AppendUint32(nil, code))
}

// times repeats a packet or event n times.
func times[T any](n int, v T) []T {
	return slices.Repeat([]T{v}, n)
}

// TestFinalization runs connection finalization against scripted server
// PDUs and checks the order in which the client sends its PDUs and reads
// the server's, and how each sequence ends.
func TestFinalization(t *testing.T) {
	clientStart := []string{"> synchronize 1006", "> control 4", "> control 1"}
	fontList := []string{"> input 0", "> font list"}
	for _, tc := range []struct {
		name    string
		packets []serverPacket
		events  []string
		err     string // in the error; empty for success
	}{
		{"standard", []serverPacket{syncPDU, cooperatePDU, grantedPDU, fontMapPDU},
			slices.Concat(clientStart, []string{"< sync", "< cooperate"}, fontList, []string{"< granted", "< font map"}), ""},
		{"channel data and a zero error code", []serverPacket{channelPDU, syncPDU, errorInfoPDU(0, 0), cooperatePDU, fontMapPDU},
			slices.Concat(clientStart, []string{"< channel", "< sync", "< error 0", "< cooperate"}, fontList, []string{"< font map"}), ""},
		{"control before sync", []serverPacket{cooperatePDU, grantedPDU, syncPDU, fontMapPDU},
			slices.Concat(clientStart, []string{"< cooperate", "< granted", "< sync"}, fontList, []string{"< font map"}), ""},
		{"ten PDUs before font list", slices.Concat([]serverPacket{syncPDU}, times(8, updatePDU), []serverPacket{grantedPDU, fontMapPDU}),
			slices.Concat(clientStart, []string{"< sync"}, times(8, "< update"), []string{"< granted"}, fontList, []string{"< font map"}), ""},
		{"eleven PDUs before font list", slices.Concat([]serverPacket{syncPDU}, times(9, updatePDU), []serverPacket{grantedPDU, fontMapPDU}),
			slices.Concat(clientStart, []string{"< sync"}, times(9, "< update")), "did not receive"},
		{"no control", slices.Concat([]serverPacket{syncPDU}, times(9, updatePDU)),
			slices.Concat(clientStart, []string{"< sync"}, times(9, "< update")), "did not receive"},
		{"no sync", slices.Concat([]serverPacket{cooperatePDU}, times(9, updatePDU)),
			slices.Concat(clientStart, []string{"< cooperate"}, times(9, "< update")), "did not receive"},
		{"font map tenth", slices.Concat([]serverPacket{syncPDU, cooperatePDU}, times(9, updatePDU), []serverPacket{fontMapPDU}),
			slices.Concat(clientStart, []string{"< sync", "< cooperate"}, fontList, times(9, "< update"), []string{"< font map"}), ""},
		{"font map eleventh", slices.Concat([]serverPacket{syncPDU, cooperatePDU}, times(10, updatePDU), []serverPacket{fontMapPDU}),
			slices.Concat(clientStart, []string{"< sync", "< cooperate"}, fontList, times(10, "< update")), "did not receive"},
		{"error before control", []serverPacket{syncPDU, errorInfoPDU(2, 0), cooperatePDU, fontMapPDU},
			slices.Concat(clientStart, []string{"< sync", "< error 2"}), "0x00000002"},
		{"error before font map", []serverPacket{syncPDU, cooperatePDU, errorInfoPDU(3, 0), fontMapPDU},
			slices.Concat(clientStart, []string{"< sync", "< cooperate"}, fontList, []string{"< error 3"}), "0x00000003"},
		{"short error info", []serverPacket{syncPDU, serverShareData("short error", pdu.PDUType2SetErrorInfo, 0, []byte{2, 0, 0}), cooperatePDU, fontMapPDU},
			slices.Concat(clientStart, []string{"< sync", "< short error", "< cooperate"}, fontList, []string{"< font map"}), ""},
		// Unsupported bulk compression hides an error code but not the
		// PDU type in the header.
		{"compressed error and font map", []serverPacket{syncPDU, cooperatePDU, errorInfoPDU(2, mppc.FlagCompressed|mppc.TypeRDP6),
			serverShareData("font map", pdu.PDUType2FontMap, mppc.FlagCompressed|mppc.TypeRDP6, []byte{0, 0, 0, 0, 3, 0, 4, 0})},
			slices.Concat(clientStart, []string{"< sync", "< cooperate"}, fontList, []string{"< error 2", "< font map"}), ""},
		{"closed during sync", []serverPacket{syncPDU},
			slices.Concat(clientStart, []string{"< sync"}), "EOF"},
		{"closed before font map", []serverPacket{syncPDU, cooperatePDU},
			slices.Concat(clientStart, []string{"< sync", "< cooperate"}, fontList), "EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &finalizationConn{packets: tc.packets}
			c := &Client{opts: DefaultOptions(), log: discardLogger, logMcs: discardLogger, logPdu: discardLogger,
				tpktConn: tpkt.NewConn(conn, discardLogger), userChannelID: 1006, ioChannelID: 1003,
				channelMap: map[uint16]string{1004: "test"}}
			c.shareID.Store(0x12345678)
			var delivered []string
			c.registerChannelHandler("test", func(_ uint16, data []byte) { delivered = append(delivered, string(data)) })

			err := c.handleFinalization()
			if !slices.Equal(conn.events, tc.events) {
				t.Fatalf("events\n%q\nwant\n%q", conn.events, tc.events)
			}
			if tc.err == "" && err != nil || tc.err != "" && (!errors.Is(err, ErrFinalizationFailed) || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("error %v, want one containing %q", err, tc.err)
			}
			if want := slices.Contains(tc.events, "< channel"); want != slices.Equal(delivered, []string{"hi"}) {
				t.Fatalf("channel messages %q", delivered)
			}
		})
	}
}
