package mcs

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"

	"github.com/frostedpinecone/gopher-rdp/protocol/ber"
)

// BER application tags for MCS connection setup.
const (
	// TagConnectInitial identifies the client connection request.
	TagConnectInitial = 101
	// TagConnectResponse identifies the server connection response.
	TagConnectResponse = 102
)

// The top six bits of each PER domain PDU specify its type.
const (
	// DomainMCSPDUErectDomainRequest requests domain setup.
	DomainMCSPDUErectDomainRequest = 0x04
	// DomainMCSPDUAttachUserRequest requests a user channel.
	DomainMCSPDUAttachUserRequest = 0x28
	// DomainMCSPDUAttachUserConfirm carries the user channel ID.
	DomainMCSPDUAttachUserConfirm = 0x2C
	// DomainMCSPDUChannelJoinRequest requests channel membership.
	DomainMCSPDUChannelJoinRequest = 0x38
	// DomainMCSPDUChannelJoinConfirm reports the join result.
	DomainMCSPDUChannelJoinConfirm = 0x3C
	// DomainMCSPDUDisconnectProviderUltimatum ends the connection.
	DomainMCSPDUDisconnectProviderUltimatum = 0x20
	// DomainMCSPDUSendDataRequest carries client channel data.
	DomainMCSPDUSendDataRequest = 0x64
	// DomainMCSPDUSendDataIndication carries server channel data.
	DomainMCSPDUSendDataIndication = 0x68
)

const (
	// userIDBase is the offset for constrained MCS user IDs.
	userIDBase = 1001
	// maxPERLength is the largest two-byte RDP length.
	maxPERLength = 0x7fff
)

// gccH221ClientKey marks client data in a conference request.
var gccH221ClientKey = []byte("Duca")

// gccH221ServerKey marks server data in a conference response.
var gccH221ServerKey = []byte("McDn")

// ConnectInitial represents an MCS Connect Initial PDU.
type ConnectInitial struct {
	CallingDomainSelector []byte
	CalledDomainSelector  []byte
	UpwardFlag            bool
	TargetParameters      ber.DomainParameters
	MinimumParameters     ber.DomainParameters
	MaximumParameters     ber.DomainParameters
	UserData              []byte // GCC Conference Create Request (encoded)
}

// Encode returns a BER Connect Initial, or nil for an unsupported length.
func (ci *ConnectInitial) Encode() []byte {
	var content bytes.Buffer
	for _, selector := range [][]byte{ci.CallingDomainSelector, ci.CalledDomainSelector} {
		if err := ber.WriteOctetString(&content, selector); err != nil {
			return nil
		}
	}
	if err := ber.WriteBoolean(&content, ci.UpwardFlag); err != nil {
		return nil
	}
	for _, params := range []ber.DomainParameters{ci.TargetParameters, ci.MinimumParameters, ci.MaximumParameters} {
		if err := ber.WriteDomainParameters(&content, params); err != nil {
			return nil
		}
	}
	if err := ber.WriteOctetString(&content, ci.UserData); err != nil {
		return nil
	}

	var result bytes.Buffer
	if err := ber.WriteTag(&result, ber.ClassApplication, ber.Constructed, TagConnectInitial); err != nil {
		return nil
	}
	if err := ber.WriteLength(&result, content.Len()); err != nil {
		return nil
	}
	return append(result.Bytes(), content.Bytes()...)
}

// ConnectResponse represents an MCS Connect Response PDU (parsed from server).
type ConnectResponse struct {
	Result           int
	CalledConnectID  int
	DomainParameters ber.DomainParameters
	UserData         []byte // GCC Conference Create Response data
}

// DecodeConnectResponse parses an MCS Connect Response from BER-encoded data.
func DecodeConnectResponse(log *slog.Logger, data []byte) (*ConnectResponse, error) {
	r := bytes.NewBuffer(data)

	// Read Application 102 tag
	class, constructed, tag, err := ber.ReadTag(r)
	if err != nil {
		return nil, fmt.Errorf("reading connect response tag: %w", err)
	}
	if class != ber.ClassApplication || !constructed || tag != TagConnectResponse {
		return nil, fmt.Errorf("expected Application 102 Constructed, got class=0x%02X constructed=%v tag=%d",
			class, constructed, tag)
	}

	// Read outer length
	length, err := ber.ReadLength(r)
	if err != nil {
		return nil, fmt.Errorf("reading connect response length: %w", err)
	}
	if length != r.Len() {
		return nil, fmt.Errorf("connect response declares %d bytes, have %d", length, r.Len())
	}

	cr := &ConnectResponse{}

	// Result (ENUMERATED)
	cr.Result, err = ber.ReadEnumerated(r)
	if err != nil {
		return nil, fmt.Errorf("reading result: %w", err)
	}

	// Called Connect ID (INTEGER)
	cr.CalledConnectID, err = ber.ReadInteger(r)
	if err != nil {
		return nil, fmt.Errorf("reading called connect id: %w", err)
	}

	// Domain Parameters (SEQUENCE)
	cr.DomainParameters, err = ber.ReadDomainParameters(r)
	if err != nil {
		return nil, fmt.Errorf("reading domain parameters: %w", err)
	}

	// User Data (OCTET STRING)
	uClass, constructed, uTag, err := ber.ReadTag(r)
	if err != nil {
		return nil, fmt.Errorf("reading user data tag: %w", err)
	}
	if uClass != ber.ClassUniversal || constructed || uTag != ber.TagOctetString {
		return nil, fmt.Errorf("expected OCTET STRING for user data, got class=0x%02X tag=%d", uClass, uTag)
	}
	udLen, err := ber.ReadLength(r)
	if err != nil {
		return nil, fmt.Errorf("reading user data length: %w", err)
	}
	if udLen != r.Len() {
		return nil, fmt.Errorf("connect response user data declares %d bytes, have %d", udLen, r.Len())
	}
	cr.UserData = bytes.Clone(r.Bytes())

	log.LogAttrs(context.Background(), slog.LevelDebug, "MCS Connect Response", slog.Int("result", cr.Result), slog.Int("calledConnectID", cr.CalledConnectID), slog.Int("userDataLen", len(cr.UserData)))
	return cr, nil
}

// EncodeGCCConferenceCreateRequest embeds the client data in a T.124
// request. It returns nil if the complete inner request is too large.
func EncodeGCCConferenceCreateRequest(clientData []byte) []byte {
	// Conference name, flags and H.221 key precede the user data length.
	const fixedSize = 12
	size := len(clientData)
	if size > maxPERLength-fixedSize-2 {
		return nil
	}
	innerLen := fixedSize + 1 + size
	if size >= 128 {
		innerLen++
	}

	buf := make([]byte, 0, 9+innerLen)
	buf = append(buf, 0, 5, 0, 0x14, 0x7c, 0, 1) // T.124 object identifier
	buf = appendPERLength(buf, uint16(innerLen))
	buf = append(buf, 0, 8, 0, 0x10, 0, 1, 0xc0, 0)
	buf = append(buf, gccH221ClientKey...)
	buf = appendPERLength(buf, uint16(size))
	return append(buf, clientData...)
}

// DecodeGCCConferenceCreateResponse extracts server user data from a
// GCC Conference Create Response.
func DecodeGCCConferenceCreateResponse(data []byte) ([]byte, error) {
	if len(data) < 9 {
		return nil, fmt.Errorf("GCC response too short: %d bytes", len(data))
	}
	// The outer conference header varies between servers.
	_, value, ok := bytes.Cut(data, gccH221ServerKey)
	if !ok {
		return nil, fmt.Errorf("McDn key not found in GCC response")
	}
	length, n, err := readPERLength(value)
	if err != nil {
		return nil, fmt.Errorf("reading GCC user data length: %w", err)
	}
	// Some servers overstate the size. Keep accepting their complete blocks.
	value = value[n:]
	return value[:min(length, len(value))], nil
}

// appendPERLength writes a validated RDP length in one or two bytes.
func appendPERLength(dst []byte, length uint16) []byte {
	if length < 128 {
		return append(dst, byte(length))
	}
	return binary.BigEndian.AppendUint16(dst, 0x8000|length)
}

// EncodeErectDomainRequest requests a zero subheight and subinterval.
func EncodeErectDomainRequest() []byte {
	return []byte{
		DomainMCSPDUErectDomainRequest, // PDU type
		0x01, 0x00,                     // subHeight = 0 (PER: length 1, value 0)
		0x01, 0x00, // subInterval = 0 (PER: length 1, value 0)
	}
}

// EncodeAttachUserRequest builds an MCS Attach User Request PDU (PER-encoded).
func EncodeAttachUserRequest() []byte {
	return []byte{DomainMCSPDUAttachUserRequest}
}

// DecodeAttachUserConfirm parses an MCS Attach User Confirm PDU.
// Returns the assigned user channel ID.
func DecodeAttachUserConfirm(log *slog.Logger, data []byte) (uint16, error) {
	if len(data) < 4 {
		return 0, fmt.Errorf("attach user confirm too short: %d bytes", len(data))
	}

	// First byte: top 6 bits = 001011 (0x2C >> 2 = 0x0B)
	// Bottom 2 bits: bit 1 = result present, bit 0 = user ID present
	if data[0]>>2 != DomainMCSPDUAttachUserConfirm>>2 {
		return 0, fmt.Errorf("expected Attach User Confirm (0x2C), got 0x%02X", data[0])
	}

	// Result: enumerated (1 byte), 0 = rt-successful
	result := data[1]
	if result != 0 {
		return 0, fmt.Errorf("attach user confirm failed: result=%d", result)
	}

	// User channel ID: 16-bit big-endian, offset by 1001
	offset := binary.BigEndian.Uint16(data[2:4])
	if offset > math.MaxUint16-userIDBase {
		return 0, fmt.Errorf("invalid MCS user ID offset %d", offset)
	}
	userID := offset + userIDBase
	log.LogAttrs(context.Background(), slog.LevelDebug, "MCS Attach User Confirm", slog.Int("userChannelID", int(userID)))
	return userID, nil
}

// EncodeChannelJoinRequest returns nil for an invalid user ID.
func EncodeChannelJoinRequest(userID, channelID uint16) []byte {
	if userID < userIDBase {
		return nil
	}
	buf := make([]byte, 5)
	buf[0] = DomainMCSPDUChannelJoinRequest
	binary.BigEndian.PutUint16(buf[1:3], userID-userIDBase)
	binary.BigEndian.PutUint16(buf[3:5], channelID)
	return buf
}

// DecodeChannelJoinConfirm parses an MCS Channel Join Confirm PDU.
// Returns the confirmed channel ID.
func DecodeChannelJoinConfirm(log *slog.Logger, data []byte) (uint16, error) {
	if len(data) < 8 {
		return 0, fmt.Errorf("channel join confirm too short: %d bytes", len(data))
	}

	// First byte: top 6 bits identify the PDU type
	if data[0]>>2 != DomainMCSPDUChannelJoinConfirm>>2 {
		return 0, fmt.Errorf("expected Channel Join Confirm (0x3C), got 0x%02X", data[0])
	}

	// Result (1 byte): 0 = success
	result := data[1]
	if result != 0 {
		return 0, fmt.Errorf("channel join confirm failed: result=%d", result)
	}

	// Initiator (2 bytes) + requested (2 bytes) + channelID (2 bytes)
	channelID := binary.BigEndian.Uint16(data[6:8])

	log.LogAttrs(context.Background(), slog.LevelDebug, "MCS Channel Join Confirm", slog.Int("channelID", int(channelID)))
	return channelID, nil
}

// AppendSendDataHeader appends an MCS Send Data Request header to dst.
// It returns nil for an invalid user ID or unrepresentable payload size.
func AppendSendDataHeader(dst []byte, userID, channelID uint16, size int) []byte {
	if userID < userIDBase || size < 0 || size > maxPERLength {
		return nil
	}
	dst = append(dst, DomainMCSPDUSendDataRequest)
	dst = binary.BigEndian.AppendUint16(dst, userID-userIDBase)
	dst = binary.BigEndian.AppendUint16(dst, channelID)
	dst = append(dst, 0x70) // High priority, begin and end of message.
	return appendPERLength(dst, uint16(size))
}

// EncodeSendDataRequest builds an MCS Send Data Request, returning nil
// for an invalid user ID or a payload longer than 32767 bytes.
func EncodeSendDataRequest(userID, channelID uint16, data []byte) []byte {
	if len(data) > maxPERLength {
		return nil
	}
	buf := AppendSendDataHeader(make([]byte, 0, 8+len(data)), userID, channelID, len(data))
	if buf == nil {
		return nil
	}
	return append(buf, data...)
}
