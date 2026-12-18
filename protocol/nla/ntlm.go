package nla

import (
	"context"
	"crypto/hmac"
	"crypto/md5" //nolint:gosec // G501: NTLMv2 (MS-NLMP) is defined with MD5 and HMAC-MD5
	"crypto/rand"
	"crypto/rc4" //nolint:gosec // G503: NTLM key exchange and sealing (MS-NLMP) are defined with RC4
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"math"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/frostedpinecone/gopher-rdp/util"
)

// NTLM message type constants
const (
	ntlmNegotiate    = 1
	ntlmChallenge    = 2
	ntlmAuthenticate = 3
)

// NTLM negotiate flags (MS-NLMP 2.2.2.5)
const (
	ntlmFlagUnicode       uint32 = 0x00000001
	ntlmFlagNTLM          uint32 = 0x00000200
	ntlmFlagSeal          uint32 = 0x00000020
	ntlmFlagSign          uint32 = 0x00000010
	ntlmFlagAlwaysSign    uint32 = 0x00008000
	ntlmFlagESS           uint32 = 0x00080000 // Extended Session Security
	ntlmFlagTargetInfo    uint32 = 0x00800000
	ntlmFlagKeyExch       uint32 = 0x40000000
	ntlmFlag128           uint32 = 0x20000000
	ntlmFlag56            uint32 = 0x80000000
	ntlmFlagRequestTarget uint32 = 0x00000004
	ntlmFlagVersion       uint32 = 0x02000000
	ntlmFlagOEM           uint32 = 0x00000002
	ntlmFlagLMKey         uint32 = 0x00000080
)

// AV_PAIR IDs (MS-NLMP 2.2.2.1)
const (
	avEOL             = 0x0000
	avNbComputerName  = 0x0001
	avNbDomainName    = 0x0002
	avDNSComputerName = 0x0003
	avDNSDomainName   = 0x0004
	avTimestamp       = 0x0007
	avFlags           = 0x0006
	avTargetName      = 0x0009
	avChannelBindings = 0x000A
)

// ntlmSignature starts every NTLM message.
var ntlmSignature = [8]byte{'N', 'T', 'L', 'M', 'S', 'S', 'P', 0}

// avFlagMICProvided is the MsvAvFlags bit that says the Authenticate
// message carries a MIC.
const avFlagMICProvided = 0x00000002

// authenticateHeaderLen is the size of the AUTHENTICATE_MESSAGE header,
// version and MIC included, before its payload.
const authenticateHeaderLen = 88

// ntlmClient holds state across the NTLM 3-message handshake.
type ntlmClient struct {
	domain   string
	username string
	password string

	negotiateMsg    []byte // saved for MIC
	challengeMsg    []byte // saved for MIC
	authenticateMsg []byte // saved for MIC

	exportedSessionKey  [16]byte
	channelBindingsHash [16]byte // MD5(SEC_CHANNEL_BINDINGS) for EPA
	targetSPN           string   // SPN for MsvAvTargetName (e.g. "TERMSRV/hostname")
	log                 *slog.Logger
	serverChallenge     [8]byte
}

// negotiate builds an NTLM Negotiate message (Type 1).
func (n *ntlmClient) negotiate() []byte {
	// Negotiate flags per MS-NLMP, matching reference implementation.
	// Note: OEM and LMKey are NOT included (LMKey is incompatible with ESS).
	flags := ntlmFlagUnicode | ntlmFlagNTLM | ntlmFlagSeal | ntlmFlagSign |
		ntlmFlagAlwaysSign | ntlmFlagESS |
		ntlmFlagKeyExch | ntlmFlag128 | ntlmFlag56 |
		ntlmFlagRequestTarget | ntlmFlagVersion

	// Type 1: Signature(8) + MessageType(4) + NegotiateFlags(4) +
	//         DomainNameFields(8) + WorkstationFields(8) + Version(8)
	msg := make([]byte, 40)
	copy(msg[0:8], ntlmSignature[:])
	binary.LittleEndian.PutUint32(msg[8:12], ntlmNegotiate)
	binary.LittleEndian.PutUint32(msg[12:16], flags)
	// DomainNameFields and WorkstationFields: all zeros (not supplied)
	// Version: 10.0.19041 (Windows 10), NTLMSSP revision 15
	msg[32] = 10                                     // ProductMajorVersion
	msg[33] = 0                                      // ProductMinorVersion
	binary.LittleEndian.PutUint16(msg[34:36], 19041) // ProductBuild
	msg[39] = 15                                     // NTLMRevisionCurrent

	n.negotiateMsg = make([]byte, len(msg))
	copy(n.negotiateMsg, msg)
	n.log.LogAttrs(context.Background(), slog.LevelDebug, "NTLM negotiate built", util.Hex8("flags", flags), slog.Int("len", len(msg)))
	return msg
}

// authenticate parses the NTLM Challenge (Type 2) and builds the
// Authenticate (Type 3) message with an NTLMv2 response and a MIC.
func (n *ntlmClient) authenticate(challengeMsg []byte) ([]byte, error) {
	serverFlags, targetInfo, err := n.parseChallenge(challengeMsg)
	if err != nil {
		return nil, err
	}
	// The client blob's AV_PAIRs: MsvAvFlags with the MIC bit, the SPN
	// and the channel bindings added to the server's.
	modifiedTI, err := modifyTargetInfo(targetInfo, n.channelBindingsHash, n.targetSPN)
	if err != nil {
		return nil, err
	}
	n.log.LogAttrs(context.Background(), slog.LevelDebug, "TargetInfo modified", slog.Int("origLen", len(targetInfo)), slog.Int("modLen", len(modifiedTI)))
	ntResponse, sessionBaseKey := n.ntlmv2Response(getAVTimestamp(targetInfo), modifiedTI)

	// ExportedSessionKey = random(16), encrypted with RC4(SessionBaseKey).
	// crypto/rand.Read never returns an error: it crashes the program
	// instead.
	_, _ = rand.Read(n.exportedSessionKey[:])
	cipher, _ := rc4.NewCipher(sessionBaseKey) //nolint:gosec // G405: MS-NLMP encrypts the exported session key with RC4
	encryptedKey := make([]byte, 16)
	cipher.XORKeyStream(encryptedKey, n.exportedSessionKey[:])

	// Flags built from scratch per reference implementation (not
	// intersected with the server's); KEY_EXCH only if the server
	// offered it.
	negotiateFlags := ntlmFlagUnicode | ntlmFlagNTLM | ntlmFlagSeal | ntlmFlagSign |
		ntlmFlagAlwaysSign | ntlmFlagESS | ntlmFlagTargetInfo |
		ntlmFlag128 | ntlmFlag56 |
		ntlmFlagRequestTarget | ntlmFlagVersion
	if serverFlags&ntlmFlagKeyExch != 0 {
		negotiateFlags |= ntlmFlagKeyExch
	}
	// Per MS-NLMP 3.1.5.1.2: when MsvAvTimestamp is present in the
	// server challenge TargetInfo, LmChallengeResponse MUST be Z(24).
	msg, err := buildAuthenticate(negotiateFlags, encodeUTF16LE(n.domain), encodeUTF16LE(n.username),
		make([]byte, 24), ntResponse, encryptedKey)
	if err != nil {
		return nil, err
	}

	// MIC = HMAC_MD5(ExportedSessionKey, negotiate || challenge ||
	// authenticate), with the MIC field still zero.
	mic := hmac.New(md5.New, n.exportedSessionKey[:])
	mic.Write(n.negotiateMsg)
	mic.Write(n.challengeMsg)
	mic.Write(msg)
	copy(msg[72:88], mic.Sum(nil))

	n.log.LogAttrs(context.Background(), slog.LevelDebug, "NTLM authenticate built",
		util.Hex8("negotiateFlags", negotiateFlags), slog.Int("len", len(msg)))
	n.authenticateMsg = slices.Clone(msg)
	return msg, nil
}

// parseChallenge checks a CHALLENGE_MESSAGE, keeps it and its server
// challenge, and returns its flags and the TargetInfo AV_PAIRs, which
// are empty when the server sends none or they run past the message.
func (n *ntlmClient) parseChallenge(challengeMsg []byte) (uint32, []byte, error) {
	if len(challengeMsg) < 32 {
		return 0, nil, errors.New("ntlm: challenge message too short")
	}
	if string(challengeMsg[0:8]) != string(ntlmSignature[:]) {
		return 0, nil, errors.New("ntlm: invalid challenge signature")
	}
	if binary.LittleEndian.Uint32(challengeMsg[8:12]) != ntlmChallenge {
		return 0, nil, errors.New("ntlm: expected challenge message type 2")
	}
	n.challengeMsg = slices.Clone(challengeMsg)
	serverFlags := binary.LittleEndian.Uint32(challengeMsg[20:24])
	copy(n.serverChallenge[:], challengeMsg[24:32])

	var targetInfo []byte
	if serverFlags&ntlmFlagTargetInfo != 0 && len(challengeMsg) >= 48 {
		tiLen := binary.LittleEndian.Uint16(challengeMsg[40:42])
		tiOff := binary.LittleEndian.Uint32(challengeMsg[44:48])
		if int(tiOff)+int(tiLen) <= len(challengeMsg) {
			targetInfo = challengeMsg[tiOff : tiOff+uint32(tiLen)]
		}
	}
	n.log.LogAttrs(context.Background(), slog.LevelDebug, "NTLM challenge parsed", util.Hex8("serverFlags", serverFlags), slog.Int("targetInfoLen", len(targetInfo)))
	for pair := range avPairs(targetInfo) {
		n.log.LogAttrs(context.Background(), slog.LevelDebug, "challenge AV_PAIR", util.Hex4("avID", pair.id), slog.Int("avLen", len(pair.value)))
	}
	return serverFlags, targetInfo, nil
}

// ntlmv2Response returns the NtChallengeResponse, NTProofStr followed by
// the client blob, and the session base key (MS-NLMP 3.3.2).
func (n *ntlmClient) ntlmv2Response(timestamp [8]byte, avPairs []byte) (ntResponse, sessionBaseKey []byte) {
	ntHash := ntowfv2(n.password, n.username, n.domain)
	clientChallenge := make([]byte, 8)
	_, _ = rand.Read(clientChallenge)
	n.log.LogAttrs(context.Background(), slog.LevelDebug, "NTLMv2 blob params", util.Bytes("timestamp", timestamp[:]), slog.String("user", n.username), slog.String("domain", n.domain))

	// Blob: RespType(1) + HiRespType(1) + Reserved1(2) + Reserved2(4) +
	// TimeStamp(8) + ChallengeFromClient(8) + Reserved3(4) + AvPairs.
	blob := make([]byte, 28+len(avPairs))
	blob[0] = 0x01 // RespType
	blob[1] = 0x01 // HiRespType
	copy(blob[8:16], timestamp[:])
	copy(blob[16:24], clientChallenge)
	copy(blob[28:], avPairs)

	// NTProofStr = HMAC_MD5(ResponseKeyNT, ServerChallenge || blob)
	mac := hmac.New(md5.New, ntHash[:])
	mac.Write(n.serverChallenge[:])
	mac.Write(blob)
	ntProofStr := mac.Sum(nil)
	// SessionBaseKey = HMAC_MD5(ResponseKeyNT, NTProofStr)
	mac = hmac.New(md5.New, ntHash[:])
	mac.Write(ntProofStr)
	return slices.Concat(ntProofStr, blob), mac.Sum(nil)
}

// buildAuthenticate lays out an AUTHENTICATE_MESSAGE (MS-NLMP 2.2.1.3)
// with an empty workstation and a zero MIC. The payload holds the
// domain, user name, workstation, LM and NT responses and the encrypted
// session key in that order, as the reference implementation does.
func buildAuthenticate(flags uint32, domain, user, lmResponse, ntResponse, encryptedKey []byte) ([]byte, error) {
	msg := make([]byte, authenticateHeaderLen,
		authenticateHeaderLen+len(domain)+len(user)+len(lmResponse)+len(ntResponse)+len(encryptedKey))
	copy(msg[0:8], ntlmSignature[:])
	binary.LittleEndian.PutUint32(msg[8:12], ntlmAuthenticate)
	binary.LittleEndian.PutUint32(msg[60:64], flags)
	// Version: 10.0.19041 (Windows 10), NTLMSSP revision 15
	msg[64] = 10
	binary.LittleEndian.PutUint16(msg[66:68], 19041)
	msg[71] = 15

	// Each field's length, maximum length and offset sit at its header
	// position; the fields follow the header in payload order.
	offset := uint32(authenticateHeaderLen)
	for _, field := range []struct {
		header int
		data   []byte
	}{{28, domain}, {36, user}, {44, nil}, {12, lmResponse}, {20, ntResponse}, {52, encryptedKey}} {
		n := len(field.data)
		if n > math.MaxUint16 {
			return nil, fmt.Errorf("ntlm: authenticate field of %d bytes is too long", n)
		}
		binary.LittleEndian.PutUint16(msg[field.header:], uint16(n))
		binary.LittleEndian.PutUint16(msg[field.header+2:], uint16(n))
		binary.LittleEndian.PutUint32(msg[field.header+4:], offset)
		offset += uint32(n)
		msg = append(msg, field.data...)
	}
	return msg, nil
}

// ntowfv2 computes the NTLMv2 response key:
// HMAC_MD5(MD4(UTF16LE(password)), UTF16LE(UPPER(user)+domain)).
func ntowfv2(password, username, domain string) [16]byte {
	// NT Hash = MD4(UTF16LE(password))
	ntHash := md4Sum(encodeUTF16LE(password))

	// ResponseKey = HMAC_MD5(NTHash, UTF16LE(UPPER(username) + domain))
	userDom := encodeUTF16LE(strings.ToUpper(username) + domain)
	mac := hmac.New(md5.New, ntHash[:])
	mac.Write(userDom)
	var key [16]byte
	copy(key[:], mac.Sum(nil))
	return key
}

// avPair is one AV_PAIR of a TargetInfo (MS-NLMP 2.2.2.1).
type avPair struct {
	id     uint16
	header []byte // the ID and length as sent
	value  []byte
}

// avPairs yields the AV_PAIRs of a TargetInfo up to and including
// MsvAvEOL, and stops at a pair that runs past the end.
func avPairs(data []byte) iter.Seq[avPair] {
	return func(yield func(avPair) bool) {
		for off := 0; off+4 <= len(data); {
			end := off + 4 + int(binary.LittleEndian.Uint16(data[off+2:]))
			if end > len(data) {
				return
			}
			pair := avPair{id: binary.LittleEndian.Uint16(data[off:]), header: data[off : off+4], value: data[off+4 : end]}
			if !yield(pair) || pair.id == avEOL {
				return
			}
			off = end
		}
	}
}

// getAVTimestamp returns the MsvAvTimestamp of an AV_PAIR list, or zero
// when it has none; servers always send one.
func getAVTimestamp(pairs []byte) [8]byte {
	var ts [8]byte
	for pair := range avPairs(pairs) {
		if pair.id == avTimestamp && len(pair.value) == 8 {
			copy(ts[:], pair.value)
			break
		}
	}
	return ts
}

// modifyTargetInfo copies the server's AV_PAIR list for the client blob.
// It sets MsvAvFlags to MIC_PROVIDED, adding it when missing, and adds
// MsvAvTargetName and MsvAvChannelBindings before MsvAvEOL. A list
// without MsvAvEOL gets none of them.
func modifyTargetInfo(pairs []byte, channelBindings [16]byte, targetSPN string) ([]byte, error) {
	var result []byte
	hasFlags := false
	for pair := range avPairs(pairs) {
		switch pair.id {
		case avFlags:
			hasFlags = true
			result = append(result, pair.header...)
			result = binary.LittleEndian.AppendUint32(result, avFlagMICProvided)
		case avEOL:
			result, err := appendClientAVPairs(result, hasFlags, channelBindings, targetSPN)
			return append(result, pair.header...), err
		default:
			result = slices.Concat(result, pair.header, pair.value)
		}
	}
	return result, nil
}

// appendClientAVPairs appends MsvAvFlags unless the server sent it, the
// SPN as MsvAvTargetName (MS-NLMP 3.1.5.1.2), and the channel bindings
// unless they are zero (EPA).
func appendClientAVPairs(dst []byte, hasFlags bool, channelBindings [16]byte, targetSPN string) ([]byte, error) {
	if !hasFlags {
		dst = appendAVPair(dst, avFlags, binary.LittleEndian.AppendUint32(nil, avFlagMICProvided))
	}
	if targetSPN != "" {
		spn := encodeUTF16LE(targetSPN)
		if len(spn) > math.MaxUint16 {
			return nil, fmt.Errorf("ntlm: target name of %d bytes is too long", len(spn))
		}
		dst = appendAVPair(dst, avTargetName, spn)
	}
	if channelBindings != [16]byte{} {
		dst = appendAVPair(dst, avChannelBindings, channelBindings[:])
	}
	return dst, nil
}

// appendAVPair appends an AV_PAIR whose value is at most 65535 bytes.
func appendAVPair(dst []byte, id uint16, value []byte) []byte {
	dst = binary.LittleEndian.AppendUint16(dst, id)
	dst = binary.LittleEndian.AppendUint16(dst, uint16(min(len(value), math.MaxUint16)))
	return append(dst, value...)
}

// encodeUTF16LE encodes a Go string as UTF-16LE bytes, without a null
// terminator.
func encodeUTF16LE(s string) []byte {
	if s == "" {
		return nil
	}
	u16 := utf16.Encode([]rune(s))
	buf := make([]byte, len(u16)*2)
	for i, c := range u16 {
		binary.LittleEndian.PutUint16(buf[i*2:], c)
	}
	return buf
}
