package x224

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"testing"
)

// TestConnectionRequestEncodeMinimal checks the default request.
func TestConnectionRequestEncodeMinimal(t *testing.T) {
	cr := &ConnectionRequest{
		DestRef: 0,
		SrcRef:  0,
		Class:   0,
	}
	data := cr.Encode()

	// Minimal CR: LI(1) + type(1) + destRef(2) + srcRef(2) + class(1) + RDP_NEG_REQ(8) = 15 bytes
	if len(data) != 15 {
		t.Fatalf("expected 15 bytes, got %d", len(data))
	}
	if data[0] != 14 { // LI = 6 + 8 (fixed header + RDP_NEG_REQ)
		t.Errorf("LI = %d, want 14", data[0])
	}
	if data[1] != TypeConnectionRequest {
		t.Errorf("type = 0x%02X, want 0x%02X", data[1], TypeConnectionRequest)
	}
	// RDP_NEG_REQ with requestedProtocols = 0 (Standard RDP Security)
	if data[7] != TypeRDPNegReq {
		t.Errorf("neg type = 0x%02X, want 0x%02X", data[7], TypeRDPNegReq)
	}
	protos := binary.LittleEndian.Uint32(data[11:15])
	if protos != ProtocolRDP {
		t.Errorf("protocols = 0x%08X, want 0x%08X", protos, ProtocolRDP)
	}
}

// TestConnectionRequestEncodeWithCookie checks cookie framing.
func TestConnectionRequestEncodeWithCookie(t *testing.T) {
	cr := &ConnectionRequest{
		Cookie: "testuser",
	}
	data := cr.Encode()

	// Should contain the cookie string
	if !bytes.Contains(data, []byte("Cookie: mstshash=testuser\r\n")) {
		t.Error("encoded data does not contain expected cookie")
	}
}

// TestConnectionRequestEncodeWithProtocols checks protocol flags.
func TestConnectionRequestEncodeWithProtocols(t *testing.T) {
	cr := &ConnectionRequest{
		RequestedProtos: ProtocolSSL | ProtocolHybrid,
	}
	data := cr.Encode()

	// Find RDP_NEG_REQ at the end: type=0x01, flags=0x00, length=0x0008, protocols
	// The negotiation request is in the variable data after the 7-byte fixed header
	negOffset := 7 // after fixed header
	if len(data) < negOffset+8 {
		t.Fatalf("data too short: %d bytes", len(data))
	}

	if data[negOffset] != TypeRDPNegReq {
		t.Errorf("neg type = 0x%02X, want 0x%02X", data[negOffset], TypeRDPNegReq)
	}

	negLen := binary.LittleEndian.Uint16(data[negOffset+2 : negOffset+4])
	if negLen != 8 {
		t.Errorf("neg length = %d, want 8", negLen)
	}

	protos := binary.LittleEndian.Uint32(data[negOffset+4 : negOffset+8])
	want := ProtocolSSL | ProtocolHybrid
	if protos != want {
		t.Errorf("protocols = 0x%08X, want 0x%08X", protos, want)
	}
}

// TestConnectionRequestEncodeWithCookieAndProtocols checks total size.
func TestConnectionRequestEncodeWithCookieAndProtocols(t *testing.T) {
	cr := &ConnectionRequest{
		Cookie:          "admin",
		RequestedProtos: ProtocolSSL,
	}
	data := cr.Encode()

	// Verify cookie is present
	if !bytes.Contains(data, []byte("Cookie: mstshash=admin\r\n")) {
		t.Error("cookie not found in encoded data")
	}

	// The LI should account for both cookie and negotiation request
	li := data[0]
	expectedVarLen := len("Cookie: mstshash=admin\r\n") + 8 // cookie + neg request
	expectedLI := 6 + expectedVarLen
	if int(li) != expectedLI {
		t.Errorf("LI = %d, want %d", li, expectedLI)
	}
}

// TestDecodeConnectionConfirmSuccess reads TLS selection with LI 6.
func TestDecodeConnectionConfirmSuccess(t *testing.T) {
	// Build a valid CC response with SSL selected
	// LI covers the fixed header (type + destref + srcref + class = 6 bytes)
	// plus the negotiation data (8 bytes) = 14, but LI doesn't count itself
	// so the negotiation data starts at byte 7 (index 7).
	var buf bytes.Buffer
	buf.WriteByte(6)                                     // LI (fixed header only)
	buf.WriteByte(TypeConnectionConfirm)                 // Type 0xD0
	binary.Write(&buf, binary.BigEndian, uint16(0))      // DestRef
	binary.Write(&buf, binary.BigEndian, uint16(0x1234)) // SrcRef
	buf.WriteByte(0)                                     // Class
	buf.WriteByte(TypeRDPNegRsp)                         // RDP_NEG_RSP
	buf.WriteByte(0x00)                                  // Flags
	binary.Write(&buf, binary.LittleEndian, uint16(8))   // Length
	binary.Write(&buf, binary.LittleEndian, ProtocolSSL) // Selected protocol

	cc, err := DecodeConnectionConfirm(slog.Default(), buf.Bytes())
	if err != nil {
		t.Fatalf("DecodeConnectionConfirm error: %v", err)
	}
	if cc.Type != TypeRDPNegRsp {
		t.Errorf("type = 0x%02X, want 0x%02X", cc.Type, TypeRDPNegRsp)
	}
	if cc.SelectedProto != ProtocolSSL {
		t.Errorf("protocol = 0x%08X, want 0x%08X", cc.SelectedProto, ProtocolSSL)
	}
	if cc.SrcRef != 0x1234 {
		t.Errorf("SrcRef = 0x%04X, want 0x1234", cc.SrcRef)
	}
}

// TestDecodeConnectionConfirmLI14 checks the full length indicator.
func TestDecodeConnectionConfirmLI14(t *testing.T) {
	// Real servers set LI=14 (6 fixed + 8 negotiation), not LI=6.
	// Verify parsing works with the larger LI value.
	var buf bytes.Buffer
	buf.WriteByte(14)                                    // LI (fixed + negotiation)
	buf.WriteByte(TypeConnectionConfirm)                 // Type 0xD0
	binary.Write(&buf, binary.BigEndian, uint16(0))      // DestRef
	binary.Write(&buf, binary.BigEndian, uint16(0x1234)) // SrcRef
	buf.WriteByte(0)                                     // Class
	buf.WriteByte(TypeRDPNegRsp)                         // RDP_NEG_RSP
	buf.WriteByte(0x1F)                                  // Flags
	binary.Write(&buf, binary.LittleEndian, uint16(8))   // Length
	binary.Write(&buf, binary.LittleEndian, ProtocolSSL) // Selected protocol

	cc, err := DecodeConnectionConfirm(slog.Default(), buf.Bytes())
	if err != nil {
		t.Fatalf("DecodeConnectionConfirm error: %v", err)
	}
	if cc.Type != TypeRDPNegRsp {
		t.Errorf("type = 0x%02X, want 0x%02X", cc.Type, TypeRDPNegRsp)
	}
	if cc.SelectedProto != ProtocolSSL {
		t.Errorf("protocol = 0x%08X, want 0x%08X", cc.SelectedProto, ProtocolSSL)
	}
	if cc.Flags != 0x1F {
		t.Errorf("flags = 0x%02X, want 0x1F", cc.Flags)
	}
}

// TestDecodeConnectionConfirmHybrid checks CredSSP selection.
func TestDecodeConnectionConfirmHybrid(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteByte(6)
	buf.WriteByte(TypeConnectionConfirm)
	binary.Write(&buf, binary.BigEndian, uint16(0))
	binary.Write(&buf, binary.BigEndian, uint16(0))
	buf.WriteByte(0)
	buf.WriteByte(TypeRDPNegRsp)
	buf.WriteByte(0x00)
	binary.Write(&buf, binary.LittleEndian, uint16(8))
	binary.Write(&buf, binary.LittleEndian, ProtocolHybrid)

	cc, err := DecodeConnectionConfirm(slog.Default(), buf.Bytes())
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if cc.SelectedProto != ProtocolHybrid {
		t.Errorf("protocol = 0x%08X, want 0x%08X", cc.SelectedProto, ProtocolHybrid)
	}
}

// TestDecodeConnectionConfirmFailure checks the failure code.
func TestDecodeConnectionConfirmFailure(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteByte(6)
	buf.WriteByte(TypeConnectionConfirm)
	binary.Write(&buf, binary.BigEndian, uint16(0))
	binary.Write(&buf, binary.BigEndian, uint16(0))
	buf.WriteByte(0)
	buf.WriteByte(TypeRDPNegFail)
	buf.WriteByte(0x00)
	binary.Write(&buf, binary.LittleEndian, uint16(8))
	binary.Write(&buf, binary.LittleEndian, FailHybridRequiredByServer)

	cc, err := DecodeConnectionConfirm(slog.Default(), buf.Bytes())
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if cc.Type != TypeRDPNegFail {
		t.Errorf("type = 0x%02X, want 0x%02X", cc.Type, TypeRDPNegFail)
	}
	if cc.FailureCode != FailHybridRequiredByServer {
		t.Errorf("failure = 0x%08X, want 0x%08X", cc.FailureCode, FailHybridRequiredByServer)
	}
}

// TestDecodeConnectionConfirmTooShort rejects a partial header.
func TestDecodeConnectionConfirmTooShort(t *testing.T) {
	_, err := DecodeConnectionConfirm(slog.Default(), []byte{0x05, 0xD0, 0x00})
	if err == nil {
		t.Error("expected error for too-short input")
	}
}

// TestDecodeConnectionConfirmWrongType rejects a request as a reply.
func TestDecodeConnectionConfirmWrongType(t *testing.T) {
	data := []byte{0x06, TypeConnectionRequest, 0x00, 0x00, 0x00, 0x00, 0x00}
	_, err := DecodeConnectionConfirm(slog.Default(), data)
	if err == nil {
		t.Error("expected error for wrong type code")
	}
}

// TestEncodeDataTPDU checks the data header and final flag.
func TestEncodeDataTPDU(t *testing.T) {
	data := []byte{0x01, 0x02, 0x03}
	result := EncodeDataTPDU(data)

	if len(result) != 6 { // 3 header + 3 data
		t.Fatalf("expected 6 bytes, got %d", len(result))
	}
	if result[0] != 0x02 { // LI
		t.Errorf("LI = 0x%02X, want 0x02", result[0])
	}
	if result[1] != TypeData {
		t.Errorf("type = 0x%02X, want 0x%02X", result[1], TypeData)
	}
	if result[2] != 0x80 { // EOT=1
		t.Errorf("EOT/NR = 0x%02X, want 0x80", result[2])
	}
	if !bytes.Equal(result[3:], data) {
		t.Errorf("data = %X, want %X", result[3:], data)
	}
}

// TestEncodeDataTPDUEmpty checks a header without a payload.
func TestEncodeDataTPDUEmpty(t *testing.T) {
	result := EncodeDataTPDU([]byte{})
	if len(result) != 3 {
		t.Fatalf("expected 3 bytes (header only), got %d", len(result))
	}
}

// TestDecodeDataTPDU extracts the application payload.
func TestDecodeDataTPDU(t *testing.T) {
	input := []byte{0x02, TypeData, 0x80, 0xAA, 0xBB}
	data, err := DecodeDataTPDU(input)
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if !bytes.Equal(data, []byte{0xAA, 0xBB}) {
		t.Errorf("data = %X, want AABB", data)
	}
}

// TestDecodeDataTPDUNoEOT accepts data without the final flag.
func TestDecodeDataTPDUNoEOT(t *testing.T) {
	input := []byte{0x02, TypeData, 0x00, 0xCC}
	data, err := DecodeDataTPDU(input)
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if !bytes.Equal(data, []byte{0xCC}) {
		t.Errorf("data = %X, want CC", data)
	}
}

// TestDecodeDataTPDUTooShort rejects an incomplete header.
func TestDecodeDataTPDUTooShort(t *testing.T) {
	_, err := DecodeDataTPDU([]byte{0x02, TypeData})
	if err == nil {
		t.Error("expected error for too-short data TPDU")
	}
}

// TestDecodeDataTPDUWrongType rejects a non-data packet.
func TestDecodeDataTPDUWrongType(t *testing.T) {
	_, err := DecodeDataTPDU([]byte{0x02, TypeConnectionRequest, 0x80, 0x01})
	if err == nil {
		t.Error("expected error for wrong TPDU type")
	}
}

// TestDataTPDURoundTrip checks data framing in both directions.
func TestDataTPDURoundTrip(t *testing.T) {
	original := []byte("test payload data for round trip")
	encoded := EncodeDataTPDU(original)
	decoded, err := DecodeDataTPDU(encoded)
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if !bytes.Equal(decoded, original) {
		t.Errorf("round-trip mismatch: got %q, want %q", decoded, original)
	}
}

// TestProtocolName checks display names for negotiation options.
func TestProtocolName(t *testing.T) {
	tests := []struct {
		proto uint32
		want  string
	}{
		{ProtocolRDP, "Standard RDP Security"},
		{ProtocolSSL, "TLS"},
		{ProtocolHybrid, "CredSSP (NLA)"},
		{ProtocolRDSTLS, "RDSTLS"},
		{ProtocolHybridEx, "CredSSP Extended"},
		{0x99999999, "Unknown (0x99999999)"},
	}
	for _, tt := range tests {
		got := ProtocolName(tt.proto)
		if got != tt.want {
			t.Errorf("ProtocolName(0x%08X) = %q, want %q", tt.proto, got, tt.want)
		}
	}
}

// TestFailureReason checks descriptions of negotiation failures.
func TestFailureReason(t *testing.T) {
	tests := []struct {
		code uint32
		want string
	}{
		{FailSSLRequiredByServer, "SSL required by server"},
		{FailSSLNotAllowedByServer, "SSL not allowed by server"},
		{FailSSLCertNotOnServer, "SSL certificate not on server"},
		{FailInconsistentFlags, "Inconsistent flags"},
		{FailHybridRequiredByServer, "CredSSP (NLA) required by server"},
		{FailSSLWithUserAuthRequired, "SSL with user auth required"},
		{0xDEADBEEF, "Unknown failure (0xDEADBEEF)"},
	}
	for _, tt := range tests {
		got := FailureReason(tt.code)
		if got != tt.want {
			t.Errorf("FailureReason(0x%08X) = %q, want %q", tt.code, got, tt.want)
		}
	}
}

// TestConfirmRecordType distinguishes an omitted negotiation record
// from a present record with an invalid type, even when the flag is set.
func TestConfirmRecordType(t *testing.T) {
	reply := []byte{14, TypeConnectionConfirm, 0, 0, 0, 0, 0, TypeRDPNegRsp, 1, 8, 0, 1, 0, 0, 0}
	cc, err := DecodeConnectionConfirm(slog.Default(), reply)
	if err != nil || cc.Flags != 1 || cc.SelectedProto != ProtocolSSL {
		t.Fatalf("negotiation response: %+v, %v", cc, err)
	}
	for _, kind := range []byte{0, TypeRDPNegReq, 0xff} {
		reply[7] = kind
		if cc, err := DecodeConnectionConfirm(slog.Default(), reply); err == nil || cc != nil {
			t.Errorf("accepted negotiation record type %#x as %+v", kind, cc)
		}
	}
}

// TestConfirmLengths distinguishes absent and partial negotiation data.
func TestConfirmLengths(t *testing.T) {
	header := []byte{6, TypeConnectionConfirm, 0, 0, 0, 0, 0}
	if cc, err := DecodeConnectionConfirm(slog.Default(), header); err != nil || cc.Type != 0 {
		t.Fatalf("plain confirmation: %+v, err %v", cc, err)
	}
	for _, data := range [][]byte{
		{5, TypeConnectionConfirm, 0, 0, 0, 0, 0},
		{14, TypeConnectionConfirm, 0, 0, 0, 0, 0},
		{6, TypeConnectionConfirm, 0, 0, 0, 0, 0, TypeRDPNegRsp, 0, 8, 0},
		{14, TypeConnectionConfirm, 0, 0, 0, 0, 0, TypeRDPNegRsp, 0, 7, 0, 1, 0, 0, 0},
	} {
		if cc, err := DecodeConnectionConfirm(slog.Default(), data); err == nil || cc != nil {
			t.Errorf("accepted malformed confirmation %x as %+v", data, cc)
		}
	}
}

// TestDataLength checks that a payload cannot overlap its header.
func TestDataLength(t *testing.T) {
	packet := []byte{2, TypeData, 0x80, 'a'}
	if data, err := DecodeDataTPDU(packet); err != nil || string(data) != "a" {
		t.Fatalf("valid TPDU: data %x, err %v", data, err)
	}
	for _, li := range []byte{0, 1, 4} {
		packet[0] = li
		if data, err := DecodeDataTPDU(packet); err == nil || data != nil {
			t.Errorf("LI %d returned %x, err %v", li, data, err)
		}
	}
}
