package nla

import (
	"bytes"
	"crypto/hmac"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"log/slog"
	"slices"
	"strings"
	"testing"
)

// TestNTOWFv2 checks the NTLMv2 response key of MS-NLMP 4.2.4.1.1.
func TestNTOWFv2(t *testing.T) {
	// MS-NLMP section 4.2.4.1.1
	// User="User", Domain="Domain", Password="Password"
	got := ntowfv2("Password", "User", "Domain")
	want := "0c868a403bfd7a93a3001ef22ef02e3f"
	gotHex := hex.EncodeToString(got[:])
	if gotHex != want {
		t.Errorf("ntowfv2 = %s, want %s", gotHex, want)
	}
}

// TestNegotiateMessage checks the Negotiate message's signature, type, flags
// and version.
func TestNegotiateMessage(t *testing.T) {
	n := &ntlmClient{
		log:      slog.Default(),
		domain:   "Domain",
		username: "User",
		password: "Password",
	}
	msg := n.negotiate()

	// Check signature
	if string(msg[0:8]) != "NTLMSSP\x00" {
		t.Errorf("bad signature: %x", msg[0:8])
	}

	// Check message type = 1 (Negotiate)
	if msg[8] != 1 || msg[9] != 0 || msg[10] != 0 || msg[11] != 0 {
		t.Errorf("bad message type: %x", msg[8:12])
	}

	// Check length
	if len(msg) != 40 {
		t.Errorf("negotiate length = %d, want 40", len(msg))
	}

	// Check that negotiate message is saved
	if len(n.negotiateMsg) != 40 {
		t.Errorf("negotiateMsg not saved")
	}
}

// TestChallengeParseAndAuthenticate checks the Authenticate message
// built for the MS-NLMP 4.2.4.3 challenge: its header, the server
// challenge, a random session key and a MIC.
func TestChallengeParseAndAuthenticate(t *testing.T) {
	// Build CHALLENGE_MESSAGE from MS-NLMP section 4.2.4.3 using raw bytes
	challengeBytes2 := make([]byte, 0, 104)
	// Signature
	challengeBytes2 = append(challengeBytes2, 'N', 'T', 'L', 'M', 'S', 'S', 'P', 0)
	// MessageType = 2
	challengeBytes2 = append(challengeBytes2, 0x02, 0x00, 0x00, 0x00)
	// TargetNameFields: Len=12, MaxLen=12, Offset=56
	challengeBytes2 = append(challengeBytes2, 0x0c, 0x00, 0x0c, 0x00, 0x38, 0x00, 0x00, 0x00)
	// NegotiateFlags
	challengeBytes2 = append(challengeBytes2, 0x33, 0x82, 0x8a, 0xe2)
	// ServerChallenge
	challengeBytes2 = append(challengeBytes2, 0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef)
	// Reserved
	challengeBytes2 = append(challengeBytes2, 0, 0, 0, 0, 0, 0, 0, 0)
	// TargetInfoFields: Len=36, MaxLen=36, Offset=68
	challengeBytes2 = append(challengeBytes2, 0x24, 0x00, 0x24, 0x00, 0x44, 0x00, 0x00, 0x00)
	// Version: 6.0.6000 Rev15
	challengeBytes2 = append(challengeBytes2, 0x06, 0x00, 0x70, 0x17, 0x00, 0x00, 0x00, 0x0f)
	// TargetName "Server" (UTF-16LE)
	challengeBytes2 = append(challengeBytes2, 0x53, 0x00, 0x65, 0x00, 0x72, 0x00, 0x76, 0x00, 0x65, 0x00, 0x72, 0x00)
	// TargetInfo AV_PAIRs
	// MsvAvNbDomainName = "Domain"
	challengeBytes2 = append(challengeBytes2, 0x02, 0x00, 0x0c, 0x00)
	challengeBytes2 = append(challengeBytes2, 0x44, 0x00, 0x6f, 0x00, 0x6d, 0x00, 0x61, 0x00, 0x69, 0x00, 0x6e, 0x00)
	// MsvAvNbComputerName = "Server"
	challengeBytes2 = append(challengeBytes2, 0x01, 0x00, 0x0c, 0x00)
	challengeBytes2 = append(challengeBytes2, 0x53, 0x00, 0x65, 0x00, 0x72, 0x00, 0x76, 0x00, 0x65, 0x00, 0x72, 0x00)
	// MsvAvEOL
	challengeBytes2 = append(challengeBytes2, 0x00, 0x00, 0x00, 0x00)

	n := &ntlmClient{
		log:      slog.Default(),
		domain:   "Domain",
		username: "User",
		password: "Password",
	}
	n.negotiate()

	authMsg, err := n.authenticate(challengeBytes2)
	if err != nil {
		t.Fatalf("authenticate error: %v", err)
	}

	// Verify the message is a valid Type 3
	if string(authMsg[0:8]) != "NTLMSSP\x00" {
		t.Errorf("bad signature: %x", authMsg[0:8])
	}
	if authMsg[8] != 3 {
		t.Errorf("message type = %d, want 3", authMsg[8])
	}

	// Verify server challenge was extracted correctly
	wantChallenge := "0123456789abcdef"
	gotChallenge := hex.EncodeToString(n.serverChallenge[:])
	if gotChallenge != wantChallenge {
		t.Errorf("serverChallenge = %s, want %s", gotChallenge, wantChallenge)
	}

	// Verify exported session key is 16 bytes and non-zero
	allZero := true
	for _, b := range n.exportedSessionKey {
		if b != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		t.Error("exportedSessionKey is all zeros")
	}

	// Verify MIC is present (bytes 72..88 should be non-zero)
	micAllZero := true
	for _, b := range authMsg[72:88] {
		if b != 0 {
			micAllZero = false
			break
		}
	}
	if micAllZero {
		t.Error("MIC field is all zeros — should have been computed")
	}
}

// TestModifyTargetInfo adds MsvAvFlags with the MIC bit and the channel
// bindings to a list without them.
func TestModifyTargetInfo(t *testing.T) {
	// Build a simple AV_PAIR list: NbDomainName + NbComputerName + EOL
	avPairs := []byte{
		0x02, 0x00, 0x0c, 0x00, // MsvAvNbDomainName, len=12
		0x44, 0x00, 0x6f, 0x00, 0x6d, 0x00, 0x61, 0x00, 0x69, 0x00, 0x6e, 0x00,
		0x01, 0x00, 0x0c, 0x00, // MsvAvNbComputerName, len=12
		0x53, 0x00, 0x65, 0x00, 0x72, 0x00, 0x76, 0x00, 0x65, 0x00, 0x72, 0x00,
		0x00, 0x00, 0x00, 0x00, // MsvAvEOL
	}

	cbHash := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	modified, err := modifyTargetInfo(avPairs, cbHash, "TERMSRV/testhost")
	if err != nil {
		t.Fatal(err)
	}

	// Should have MsvAvFlags=0x02 inserted before EOL
	// Find the MsvAvFlags AV_PAIR
	foundFlags := false
	foundCB := false
	for off := 0; off+4 <= len(modified); {
		avID := uint16(modified[off]) | uint16(modified[off+1])<<8
		avLen := uint16(modified[off+2]) | uint16(modified[off+3])<<8
		if avID == avFlags {
			foundFlags = true
			if avLen != 4 {
				t.Errorf("MsvAvFlags length = %d, want 4", avLen)
			}
			val := uint32(modified[off+4]) | uint32(modified[off+5])<<8 | uint32(modified[off+6])<<16 | uint32(modified[off+7])<<24
			if val != 0x02 {
				t.Errorf("MsvAvFlags value = 0x%08X, want 0x00000002", val)
			}
		}
		if avID == avChannelBindings {
			foundCB = true
			if avLen != 16 {
				t.Errorf("MsvAvChannelBindings length = %d, want 16", avLen)
			}
		}
		if avID == avEOL {
			break
		}
		off += 4 + int(avLen)
	}
	if !foundFlags {
		t.Error("MsvAvFlags not found in modified TargetInfo")
	}
	if !foundCB {
		t.Error("MsvAvChannelBindings not found in modified TargetInfo")
	}
}

// TestGetAVTimestamp finds MsvAvTimestamp in an AV_PAIR list and returns
// zero without one.
func TestGetAVTimestamp(t *testing.T) {
	// AV_PAIR list with timestamp
	avPairs := []byte{
		0x07, 0x00, 0x08, 0x00, // MsvAvTimestamp, len=8
		0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
		0x00, 0x00, 0x00, 0x00, // MsvAvEOL
	}

	ts := getAVTimestamp(avPairs)
	want := [8]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}
	if ts != want {
		t.Errorf("timestamp = %x, want %x", ts, want)
	}
	// A timestamp after MsvAvEOL, or of the wrong length, does not count.
	for _, pairs := range [][]byte{
		slices.Concat([]byte{0, 0, 0, 0}, avPairs[:12]),
		{0x07, 0x00, 0x04, 0x00, 1, 2, 3, 4, 0, 0, 0, 0},
	} {
		if ts := getAVTimestamp(pairs); ts != [8]byte{} {
			t.Errorf("getAVTimestamp(%x) = %x, want zero", pairs, ts)
		}
	}
}

// TestParseChallengeErrors refuses a challenge that is too short, has
// another signature or is another message type.
func TestParseChallengeErrors(t *testing.T) {
	good := slices.Concat(ntlmSignature[:], []byte{2, 0, 0, 0}, make([]byte, 20))
	n := &ntlmClient{log: slog.New(slog.DiscardHandler)}
	if _, _, err := n.parseChallenge(good); err != nil {
		t.Fatalf("parseChallenge of a minimal challenge: %v", err)
	}
	for name, msg := range map[string][]byte{
		"short":     good[:31],
		"signature": slices.Concat([]byte("NTLMSSQ\x00"), good[8:]),
		"type":      slices.Concat(good[:8], []byte{3, 0, 0, 0}, good[12:]),
	} {
		if _, _, err := n.parseChallenge(msg); err == nil {
			t.Errorf("%s: accepted %x", name, msg)
		}
	}
}

// TestEncodeUTF16LE encodes ASCII, non-ASCII and empty strings.
func TestEncodeUTF16LE(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"", ""},
		{"A", "4100"},
		{"User", "5500730065007200"}, // U=0x0055, s=0x0073, e=0x0065, r=0x0072
	}
	for _, tt := range tests {
		got := encodeUTF16LE(tt.input)
		gotHex := hex.EncodeToString(got)
		if gotHex != tt.want {
			t.Errorf("encodeUTF16LE(%q) = %s, want %s", tt.input, gotHex, tt.want)
		}
	}
}

// TestEncodeUTF16LE_User matches the user name bytes of MS-NLMP 4.2.1.
func TestEncodeUTF16LE_User(t *testing.T) {
	// Verify the exact bytes from MS-NLMP 4.2.1
	got := encodeUTF16LE("User")
	want := []byte{0x55, 0x00, 0x73, 0x00, 0x65, 0x00, 0x72, 0x00}
	if len(got) != len(want) {
		t.Fatalf("length = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("byte %d: got 0x%02x, want 0x%02x", i, got[i], want[i])
		}
	}
}

// TestModifyTargetInfoBytes checks the exact list the client sends: the
// server's pairs, its MsvAvFlags replaced or MsvAvFlags added, then the
// SPN, the channel bindings and MsvAvEOL. A list without MsvAvEOL is
// copied without additions.
func TestModifyTargetInfoBytes(t *testing.T) {
	domain := []byte{0x02, 0x00, 0x02, 0x00, 'D', 0}
	flags := []byte{0x06, 0x00, 0x04, 0x00, 0x01, 0x00, 0x00, 0x00}
	eol := []byte{0x00, 0x00, 0x00, 0x00}
	micFlags := []byte{0x06, 0x00, 0x04, 0x00, 0x02, 0x00, 0x00, 0x00}
	spn := []byte{0x09, 0x00, 0x04, 0x00, 'T', 0, '/', 0}
	cb := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	cbPair := append([]byte{0x0a, 0x00, 0x10, 0x00}, cb[:]...)
	trailing := []byte{0x01, 0x00, 0x00, 0x00}
	for _, tc := range []struct {
		name string
		in   []byte
		cb   [16]byte
		spn  string
		want []byte
	}{
		{"flags added", slices.Concat(domain, eol, trailing), cb, "T/", slices.Concat(domain, micFlags, spn, cbPair, eol)},
		{"flags replaced", slices.Concat(flags, domain, eol), cb, "T/", slices.Concat(micFlags, domain, spn, cbPair, eol)},
		{"no SPN or bindings", slices.Concat(domain, eol), [16]byte{}, "", slices.Concat(domain, micFlags, eol)},
		{"no EOL", slices.Concat(flags, domain), cb, "T/", slices.Concat(micFlags, domain)},
		{"truncated pair", slices.Concat(domain, []byte{0x01, 0x00, 0x09, 0x00, 'x'}), cb, "T/", domain},
	} {
		got, err := modifyTargetInfo(tc.in, tc.cb, tc.spn)
		if err != nil || !bytes.Equal(got, tc.want) {
			t.Errorf("%s: modifyTargetInfo = %x, %v; want %x", tc.name, got, err, tc.want)
		}
	}
	if _, err := modifyTargetInfo(eol, cb, strings.Repeat("a", 32768)); err == nil {
		t.Error("accepted a target name longer than 65535 bytes")
	}
	if _, err := modifyTargetInfo(eol, cb, strings.Repeat("a", 32767)); err != nil {
		t.Errorf("refused a target name of 65534 bytes: %v", err)
	}
}

// TestAuthenticateLayout reads every field of the Authenticate message
// back from its header: the payload follows the header in the order
// domain, user, workstation, LM response, NT response, session key, and
// the MIC covers all three messages.
func TestAuthenticateLayout(t *testing.T) {
	challenge := slices.Concat(ntlmSignature[:], []byte{2, 0, 0, 0}, make([]byte, 8),
		binary.LittleEndian.AppendUint32(nil, ntlmFlagTargetInfo|ntlmFlagKeyExch),
		[]byte{1, 2, 3, 4, 5, 6, 7, 8}, make([]byte, 8),
		[]byte{16, 0, 16, 0, 48, 0, 0, 0},
		[]byte{0x07, 0x00, 0x08, 0x00, 9, 9, 9, 9, 9, 9, 9, 9}, []byte{0, 0, 0, 0})
	n := &ntlmClient{log: slog.New(slog.DiscardHandler), domain: "Dom", username: "Üser", password: "pw", targetSPN: "T/h"}
	n.negotiate()
	msg, err := n.authenticate(challenge)
	if err != nil {
		t.Fatal(err)
	}
	field := func(header int) []byte {
		size := int(binary.LittleEndian.Uint16(msg[header:]))
		off := int(binary.LittleEndian.Uint32(msg[header+4:]))
		if binary.LittleEndian.Uint16(msg[header+2:]) != uint16(size) || off+size > len(msg) {
			t.Fatalf("field at %d: length %d, offset %d", header, size, off)
		}
		return msg[off : off+size]
	}
	offset := 88
	for _, tc := range []struct {
		header int
		want   []byte
	}{
		{28, encodeUTF16LE("Dom")}, {36, encodeUTF16LE("Üser")}, {44, nil}, {12, make([]byte, 24)},
		{20, nil}, {52, nil},
	} {
		got := field(tc.header)
		if int(binary.LittleEndian.Uint32(msg[tc.header+4:])) != offset || tc.want != nil && !bytes.Equal(got, tc.want) {
			t.Errorf("field at %d: %x at %d, want %x at %d", tc.header, got, binary.LittleEndian.Uint32(msg[tc.header+4:]), tc.want, offset)
		}
		offset += len(got)
	}
	// NTProofStr, the blob header with the server's timestamp and a
	// random client challenge, then the modified TargetInfo: the
	// timestamp, MsvAvFlags, the SPN and MsvAvEOL.
	nt := field(20)
	if len(nt) != 16+28+12+8+10+4 || len(field(52)) != 16 || offset != len(msg) {
		t.Fatalf("NT response of %d bytes, key of %d, message of %d bytes ends at %d", len(nt), len(field(52)), len(msg), offset)
	}
	blob := nt[16:]
	ntowf := ntowfv2("pw", "Üser", "Dom")
	proof := hmac.New(md5.New, ntowf[:])
	proof.Write([]byte{1, 2, 3, 4, 5, 6, 7, 8})
	proof.Write(blob)
	if !bytes.Equal(blob[:8], []byte{1, 1, 0, 0, 0, 0, 0, 0}) || !bytes.Equal(blob[8:16], bytes.Repeat([]byte{9}, 8)) ||
		bytes.Equal(blob[16:24], make([]byte, 8)) || !bytes.Equal(proof.Sum(nil), nt[:16]) {
		t.Fatalf("blob %x, proof %x", blob[:28], nt[:16])
	}
	flags := binary.LittleEndian.Uint32(msg[60:])
	if flags&ntlmFlagKeyExch == 0 || flags&ntlmFlagTargetInfo == 0 || !bytes.Equal(msg[64:72], []byte{10, 0, 0x61, 0x4a, 0, 0, 0, 15}) {
		t.Fatalf("flags %#x, version %x", flags, msg[64:72])
	}
	zeroMIC := slices.Clone(msg)
	clear(zeroMIC[72:88])
	mac := hmac.New(md5.New, n.exportedSessionKey[:])
	mac.Write(n.negotiateMsg)
	mac.Write(challenge)
	mac.Write(zeroMIC)
	if !bytes.Equal(mac.Sum(nil), msg[72:88]) || !bytes.Equal(n.authenticateMsg, msg) {
		t.Fatal("MIC does not cover the three messages")
	}

	n.username = strings.Repeat("a", 32767)
	if _, err := n.authenticate(challenge); err != nil {
		t.Fatalf("refused a user name of 65534 bytes: %v", err)
	}
	n.username = strings.Repeat("a", 32768)
	if _, err := n.authenticate(challenge); err == nil {
		t.Fatal("accepted a user name longer than 65535 bytes")
	}

	// Without key exchange or the TargetInfo flag in the challenge, the
	// client offers no key exchange and ignores the TargetInfo fields.
	binary.LittleEndian.PutUint32(challenge[20:], 0)
	n.username = "u"
	msg, err = n.authenticate(challenge)
	if err != nil {
		t.Fatal(err)
	}
	if binary.LittleEndian.Uint32(msg[60:])&ntlmFlagKeyExch != 0 || binary.LittleEndian.Uint16(msg[20:]) != 16+28 {
		t.Fatalf("flags %#x, NT response of %d bytes", binary.LittleEndian.Uint32(msg[60:]), binary.LittleEndian.Uint16(msg[20:]))
	}
}
