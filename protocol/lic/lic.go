// Package lic encodes and decodes RDP licensing PDUs (MS-RDPELE and
// MS-RDPBCGR 2.2.1.12).
package lic

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"

	"github.com/frostedpinecone/gopher-rdp/util"
)

// errTooLong reports a value too long for the 16-bit field that states
// its length.
var errTooLong = errors.New("too long for a 16-bit length")

// Licensing message types
const (
	LicenseRequest            byte = 0x01
	PlatformChallenge         byte = 0x02
	NewLicense                byte = 0x03
	UpgradeLicense            byte = 0x04
	LicenseInfo               byte = 0x12
	NewLicenseRequest         byte = 0x13
	PlatformChallengeResponse byte = 0x15
	ErrorAlert                byte = 0xFF
)

// Licensing error codes
const (
	ErrInvalidServerCertificate uint32 = 0x00000001
	ErrNoLicense                uint32 = 0x00000002
	ErrInvalidScope             uint32 = 0x00000004
	ErrInvalidMac               uint32 = 0x00000003
	StatusValidClient           uint32 = 0x00000007
)

// Licensing state transition codes
const (
	STTotalAbort        uint32 = 0x00000001
	STNoTransition      uint32 = 0x00000002
	STResetPhaseToStart uint32 = 0x00000003
	STResendLastMessage uint32 = 0x00000004
)

// Preamble flags
const (
	PreambleVersion20 byte = 0x02
	PreambleVersion30 byte = 0x03
)

// Preamble is the 4-byte preamble before every licensing PDU.
type Preamble struct {
	MsgType byte
	Flags   byte
	MsgSize uint16
}

// DecodePreamble parses a 4-byte licensing preamble.
// Returns the preamble and the remaining data after it.
func DecodePreamble(log *slog.Logger, data []byte) (Preamble, []byte, error) {
	if len(data) < 4 {
		return Preamble{}, nil, fmt.Errorf("licensing preamble too short: %d bytes, need 4", len(data))
	}

	p := Preamble{
		MsgType: data[0],
		Flags:   data[1],
		MsgSize: binary.LittleEndian.Uint16(data[2:4]),
	}
	log.LogAttrs(context.Background(), slog.LevelDebug, "license preamble", util.Hex2("msgType", p.MsgType), util.Hex2("flags", p.Flags), slog.Int("msgSize", int(p.MsgSize)))
	return p, data[4:], nil
}

// IsValidClientError checks if licensing data represents an ERROR_ALERT with
// STATUS_VALID_CLIENT — the common success case for TLS connections where
// the server indicates no license is needed.
func IsValidClientError(data []byte) bool {
	// Need at least: preamble(4) + dwErrorCode(4) + dwStateTransition(4) = 12 bytes
	if len(data) < 12 {
		return false
	}

	// Check message type is ERROR_ALERT
	if data[0] != ErrorAlert {
		return false
	}

	// dwErrorCode starts at offset 4 (after preamble)
	errorCode := binary.LittleEndian.Uint32(data[4:8])
	return errorCode == StatusValidClient
}

// Blob type constants (MS-RDPELE 2.2.1.12.1.2)
const (
	BBDataBlob        uint16 = 0x0001
	BBRandomBlob      uint16 = 0x0002
	BBCertificateBlob uint16 = 0x0003
	BBErrorBlob       uint16 = 0x0004
	BBEncryptedBlob   uint16 = 0x0009
	BBKeyExchAlgBlob  uint16 = 0x000D
	BBScopeBlob       uint16 = 0x000E
	// BBClientUserNameBlob holds the user name in a new license request.
	BBClientUserNameBlob uint16 = 0x000F
	// BBClientMachineNameBlob holds the machine name in a new license
	// request.
	BBClientMachineNameBlob uint16 = 0x0010
	BBAnyBlob               uint16 = 0xFFFF
)

// Key exchange algorithm
const (
	KeyExchAlgRSA uint32 = 0x00000001
)

// Platform ID constants (MS-RDPELE 2.2.2.2)
const (
	// PlatformIDWindows is CLIENT_OS_ID_WINNT_POST_52, the operating
	// system in a platform ID's most significant byte.
	PlatformIDWindows uint32 = 0x04000000
	// PlatformISV is CLIENT_IMAGE_ID_MICROSOFT, the vendor in a platform
	// ID's second byte.
	PlatformISV uint32 = 0x00010000
	// ClientPlatformID is the platform ID the client sends, the one in
	// the example of MS-RDPELE section 4.2 and FreeRDP's.
	ClientPlatformID = PlatformIDWindows | PlatformISV
)

// Platform challenge response data values (MS-RDPELE 2.2.2.5.1)
const (
	// ChallengeResponseVersion is the required wVersion.
	ChallengeResponseVersion uint16 = 0x0100
	// OtherPlatformChallengeType is OTHER_PLATFORMCHALLENGE_TYPE, the
	// client type for a client that is not Windows.
	OtherPlatformChallengeType uint16 = 0xFF00
	// LicenseDetailDetail is LICENSE_DETAIL_DETAIL, support for large
	// licenses, which RDP 5.0 and later clients should advertise.
	LicenseDetailDetail uint16 = 0x0003
)

// Blob is a LICENSE_BINARY_BLOB (type(u16) + length(u16) + data).
type Blob struct {
	Type uint16
	Data []byte
}

// DecodeBlob parses a LICENSE_BINARY_BLOB from data.
// Returns the blob and remaining data.
func DecodeBlob(data []byte) (Blob, []byte, error) {
	if len(data) < 4 {
		return Blob{}, nil, fmt.Errorf("license blob too short: %d bytes", len(data))
	}
	b := Blob{
		Type: binary.LittleEndian.Uint16(data[0:2]),
	}
	blobLen := binary.LittleEndian.Uint16(data[2:4])
	if len(data) < 4+int(blobLen) {
		return Blob{}, nil, fmt.Errorf("license blob truncated: need %d, have %d", 4+int(blobLen), len(data))
	}
	if blobLen > 0 {
		b.Data = make([]byte, blobLen)
		copy(b.Data, data[4:4+int(blobLen)])
	}
	return b, data[4+int(blobLen):], nil
}

// EncodeBlob serializes a LICENSE_BINARY_BLOB. It refuses data longer
// than its 16-bit wBlobLen can state.
func EncodeBlob(b Blob) ([]byte, error) {
	n := uint64(len(b.Data))
	if n > math.MaxUint16 {
		return nil, fmt.Errorf("license blob of %d bytes: %w", n, errTooLong)
	}
	buf := binary.LittleEndian.AppendUint16(make([]byte, 0, 4+len(b.Data)), b.Type)
	buf = binary.LittleEndian.AppendUint16(buf, uint16(n))
	return append(buf, b.Data...), nil
}

// encodeMessage joins a version 3 preamble and the parts of a message's
// body. The preamble's 16-bit wMsgSize counts the whole message.
func encodeMessage(msgType byte, body ...[]byte) ([]byte, error) {
	size := uint64(4)
	for _, part := range body {
		size += uint64(len(part))
	}
	if size > math.MaxUint16 {
		return nil, fmt.Errorf("licensing message 0x%02X of %d bytes: %w", msgType, size, errTooLong)
	}
	buf := append(make([]byte, 0, size), EncodePreamble(msgType, PreambleVersion30, uint16(size))...)
	for _, part := range body {
		buf = append(buf, part...)
	}
	return buf, nil
}

// EncodePreamble serializes a 4-byte licensing preamble.
func EncodePreamble(msgType, flags byte, msgSize uint16) []byte {
	buf := make([]byte, 4)
	buf[0] = msgType
	buf[1] = flags
	binary.LittleEndian.PutUint16(buf[2:4], msgSize)
	return buf
}

// ProductInfo from SERVER_LICENSE_REQUEST (MS-RDPELE 2.2.2.1.1).
type ProductInfo struct {
	Version    uint32
	CompanyLen uint32
	Company    []byte
	ProductLen uint32
	Product    []byte
}

// LicenseRequestData holds parsed SERVER_LICENSE_REQUEST fields.
type LicenseRequestData struct {
	ServerRandom    []byte // 32 bytes
	ProductInfo     ProductInfo
	KeyExchangeList Blob
	ServerCert      []byte // raw certificate bytes for sec.DecodeServerCertificate
	ScopeList       []Blob
}

// DecodeLicenseRequest parses a SERVER_LICENSE_REQUEST after the
// preamble (MS-RDPELE 2.2.2.1): ServerRandom(32), ProductInfo, the
// KeyExchangeList and ServerCertificate blobs, ScopeCount(u32) and that
// many scope blobs.
func DecodeLicenseRequest(data []byte) (*LicenseRequestData, error) {
	if len(data) < 32 {
		return nil, fmt.Errorf("license request too short: %d bytes", len(data))
	}
	lr := &LicenseRequestData{ServerRandom: slices.Clone(data[:32])}
	rest, err := lr.ProductInfo.decode(data[32:])
	if err != nil {
		return nil, fmt.Errorf("license request product info: %w", err)
	}
	if lr.KeyExchangeList, rest, err = DecodeBlob(rest); err != nil {
		return nil, fmt.Errorf("license request key exchange list: %w", err)
	}
	var cert Blob
	if cert, rest, err = DecodeBlob(rest); err != nil {
		return nil, fmt.Errorf("license request server cert: %w", err)
	}
	lr.ServerCert = cert.Data
	if lr.ScopeList, err = decodeScopes(rest); err != nil {
		return nil, fmt.Errorf("license request scope list: %w", err)
	}
	return lr, nil
}

// decode reads a Product Information structure (MS-RDPELE 2.2.2.1.1):
// dwVersion, then the company name and product ID, each after its
// 32-bit byte count. It returns the data after the structure.
func (p *ProductInfo) decode(data []byte) ([]byte, error) {
	if len(data) < 4 {
		return nil, errors.New("truncated at version")
	}
	p.Version = binary.LittleEndian.Uint32(data)
	var err error
	if p.Company, p.CompanyLen, data, err = readCounted(data[4:]); err != nil {
		return nil, fmt.Errorf("company name: %w", err)
	}
	if p.Product, p.ProductLen, data, err = readCounted(data); err != nil {
		return nil, fmt.Errorf("product id: %w", err)
	}
	return data, nil
}

// readCounted reads a 32-bit byte count and that many bytes. It returns
// a copy of the bytes, the count and the data after them.
func readCounted(data []byte) (field []byte, n uint32, rest []byte, err error) {
	if len(data) < 4 {
		return nil, 0, nil, errors.New("truncated at length")
	}
	n = binary.LittleEndian.Uint32(data)
	data = data[4:]
	// Compare in 64 bits: on 32-bit builds an int holds no count from
	// 2^31 up.
	if int64(n) > int64(len(data)) {
		return nil, 0, nil, fmt.Errorf("length %d exceeds the %d bytes left", n, len(data))
	}
	return slices.Clone(data[:n]), n, data[n:], nil
}

// decodeScopes reads ScopeCount and that many Scope blobs. A blob takes
// at least 4 bytes, so a count the data cannot hold is refused before
// space is reserved for it.
func decodeScopes(data []byte) ([]Blob, error) {
	if len(data) < 4 {
		return nil, errors.New("truncated at scope count")
	}
	count := binary.LittleEndian.Uint32(data)
	data = data[4:]
	if int64(count) > int64(len(data)/4) {
		return nil, fmt.Errorf("%d scopes cannot fit in %d bytes", count, len(data))
	}
	scopes := make([]Blob, 0, count)
	for i := range count {
		scope, rest, err := DecodeBlob(data)
		if err != nil {
			return nil, fmt.Errorf("scope %d: %w", i, err)
		}
		scopes = append(scopes, scope)
		data = rest
	}
	return scopes, nil
}

// EncodeNewLicenseRequest builds a CLIENT_NEW_LICENSE_REQUEST with its
// preamble (MS-RDPELE 2.2.2.2): PreferredKeyExchangeAlg(u32),
// PlatformId(u32), ClientRandom(32), then the EncryptedPreMasterSecret,
// ClientUserName and ClientMachineName blobs. The names are sent
// null-terminated. It refuses a message too long for the preamble.
func EncodeNewLicenseRequest(clientRandom, encryptedPreMaster []byte, username, hostname string) ([]byte, error) {
	preMaster, err := EncodeBlob(Blob{Type: BBRandomBlob, Data: encryptedPreMaster})
	user, err2 := EncodeBlob(Blob{Type: BBClientUserNameBlob, Data: append([]byte(username), 0)})
	host, err3 := EncodeBlob(Blob{Type: BBClientMachineNameBlob, Data: append([]byte(hostname), 0)})
	if err := errors.Join(err, err2, err3); err != nil {
		return nil, fmt.Errorf("new license request: %w", err)
	}
	head := binary.LittleEndian.AppendUint32(make([]byte, 0, 8), KeyExchAlgRSA)
	head = binary.LittleEndian.AppendUint32(head, ClientPlatformID)
	return encodeMessage(NewLicenseRequest, head, clientRandom, preMaster, user, host)
}

// PlatformChallengeData holds parsed SERVER_PLATFORM_CHALLENGE fields.
type PlatformChallengeData struct {
	ConnectFlags       uint32
	EncryptedChallenge Blob
	MACData            []byte // 16 bytes
}

// DecodePlatformChallenge parses a SERVER_PLATFORM_CHALLENGE after the
// preamble (MS-RDPELE 2.2.2.4): ConnectFlags(u32), the
// EncryptedPlatformChallenge blob and MACData(16).
func DecodePlatformChallenge(data []byte) (*PlatformChallengeData, error) {
	if len(data) < 4 {
		return nil, fmt.Errorf("platform challenge too short: %d bytes", len(data))
	}

	pc := &PlatformChallengeData{
		ConnectFlags: binary.LittleEndian.Uint32(data[0:4]),
	}

	var err error
	var rest []byte
	pc.EncryptedChallenge, rest, err = DecodeBlob(data[4:])
	if err != nil {
		return nil, fmt.Errorf("platform challenge blob: %w", err)
	}

	if len(rest) < 16 {
		return nil, fmt.Errorf("platform challenge MAC too short: %d bytes", len(rest))
	}
	pc.MACData = make([]byte, 16)
	copy(pc.MACData, rest[0:16])

	return pc, nil
}

// EncodeChallengeResponseData builds the PLATFORM_CHALLENGE_RESPONSE_DATA
// that the client encrypts into its challenge response (MS-RDPELE
// 2.2.2.5.1): wVersion, wClientType, wLicenseDetailLevel, cbChallenge,
// then the decrypted challenge. As FreeRDP does, it gives the client
// type as OTHER_PLATFORMCHALLENGE_TYPE and asks for detailed licenses.
func EncodeChallengeResponseData(challenge []byte) ([]byte, error) {
	n := uint64(len(challenge))
	if n > math.MaxUint16 {
		return nil, fmt.Errorf("platform challenge of %d bytes: %w", n, errTooLong)
	}
	data := binary.LittleEndian.AppendUint16(make([]byte, 0, 8+len(challenge)), ChallengeResponseVersion)
	data = binary.LittleEndian.AppendUint16(data, OtherPlatformChallengeType)
	data = binary.LittleEndian.AppendUint16(data, LicenseDetailDetail)
	data = binary.LittleEndian.AppendUint16(data, uint16(n))
	return append(data, challenge...), nil
}

// EncodePlatformChallengeResponse builds a
// CLIENT_PLATFORM_CHALLENGE_RESPONSE with its preamble (MS-RDPELE
// 2.2.2.5): the EncryptedPlatformChallengeResponse and EncryptedHWID
// blobs, then MACData. It refuses a message too long for the preamble.
func EncodePlatformChallengeResponse(encryptedResponse, encryptedHWID, macData []byte) ([]byte, error) {
	response, err := EncodeBlob(Blob{Type: BBDataBlob, Data: encryptedResponse})
	hwid, err2 := EncodeBlob(Blob{Type: BBDataBlob, Data: encryptedHWID})
	if err := errors.Join(err, err2); err != nil {
		return nil, fmt.Errorf("platform challenge response: %w", err)
	}
	return encodeMessage(PlatformChallengeResponse, response, hwid, macData)
}

// ErrorAlertData holds parsed LICENSING_ERROR_MESSAGE fields.
type ErrorAlertData struct {
	ErrorCode       uint32
	StateTransition uint32
	ErrorInfo       Blob
}

// DecodeErrorAlert parses a LICENSING_ERROR_MESSAGE after the preamble.
//
// Layout: dwErrorCode(u32) + dwStateTransition(u32) + bbErrorInfo(blob)
func DecodeErrorAlert(data []byte) (*ErrorAlertData, error) {
	if len(data) < 8 {
		return nil, fmt.Errorf("error alert too short: %d bytes", len(data))
	}

	ea := &ErrorAlertData{
		ErrorCode:       binary.LittleEndian.Uint32(data[0:4]),
		StateTransition: binary.LittleEndian.Uint32(data[4:8]),
	}

	if len(data) > 8 {
		var err error
		ea.ErrorInfo, _, err = DecodeBlob(data[8:])
		if err != nil {
			return nil, fmt.Errorf("error alert info blob: %w", err)
		}
	}

	return ea, nil
}
