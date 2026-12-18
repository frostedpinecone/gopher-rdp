package nla

import (
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"encoding/asn1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
)

// TestTSRequestMarshalUnmarshal round-trips a TSRequest with a negotiation
// token.
func TestTSRequestMarshalUnmarshal(t *testing.T) {
	req := tsRequest{
		Version:    6,
		NegoTokens: []negoToken{{Data: []byte("test-token")}},
	}

	data, err := asn1.Marshal(req)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}

	var decoded tsRequest
	if _, err := asn1.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}

	if decoded.Version != 6 {
		t.Errorf("version = %d, want 6", decoded.Version)
	}
	if len(decoded.NegoTokens) != 1 {
		t.Fatalf("negoTokens count = %d, want 1", len(decoded.NegoTokens))
	}
	if string(decoded.NegoTokens[0].Data) != "test-token" {
		t.Errorf("token data = %q, want %q", decoded.NegoTokens[0].Data, "test-token")
	}
}

// TestTSRequestWithPubKeyAuth round-trips a TSRequest with pubKeyAuth and a
// client nonce.
func TestTSRequestWithPubKeyAuth(t *testing.T) {
	req := tsRequest{
		Version:     6,
		PubKeyAuth:  []byte{1, 2, 3, 4},
		ClientNonce: []byte{5, 6, 7, 8},
	}

	data, err := asn1.Marshal(req)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}

	var decoded tsRequest
	if _, err := asn1.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}

	if !bytes.Equal(decoded.PubKeyAuth, []byte{1, 2, 3, 4}) {
		t.Errorf("pubKeyAuth = %x, want 01020304", decoded.PubKeyAuth)
	}
	if !bytes.Equal(decoded.ClientNonce, []byte{5, 6, 7, 8}) {
		t.Errorf("clientNonce = %x, want 05060708", decoded.ClientNonce)
	}
}

// TestTSRequestWithAuthInfo round-trips a TSRequest with authInfo.
func TestTSRequestWithAuthInfo(t *testing.T) {
	req := tsRequest{
		Version:  6,
		AuthInfo: []byte("sealed-credentials"),
	}

	data, err := asn1.Marshal(req)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}

	var decoded tsRequest
	if _, err := asn1.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}

	if string(decoded.AuthInfo) != "sealed-credentials" {
		t.Errorf("authInfo = %q, want %q", decoded.AuthInfo, "sealed-credentials")
	}
}

// TestTSCredentialsMarshal encodes TSCredentials with TSPasswordCreds and
// reads them back.
func TestTSCredentialsMarshal(t *testing.T) {
	passCreds := tsPasswordCreds{
		DomainName: encodeUTF16LE("Domain"),
		UserName:   encodeUTF16LE("User"),
		Password:   encodeUTF16LE("Password"),
	}
	passCredsBytes, err := asn1.Marshal(passCreds)
	if err != nil {
		t.Fatalf("marshal TSPasswordCreds: %v", err)
	}

	creds := tsCredentials{
		CredType:    1,
		Credentials: passCredsBytes,
	}
	credsBytes, err := asn1.Marshal(creds)
	if err != nil {
		t.Fatalf("marshal TSCredentials: %v", err)
	}

	// Should be non-empty and decodable
	var decoded tsCredentials
	if _, err := asn1.Unmarshal(credsBytes, &decoded); err != nil {
		t.Fatalf("unmarshal TSCredentials: %v", err)
	}
	if decoded.CredType != 1 {
		t.Errorf("credType = %d, want 1", decoded.CredType)
	}

	var decodedPass tsPasswordCreds
	if _, err := asn1.Unmarshal(decoded.Credentials, &decodedPass); err != nil {
		t.Fatalf("unmarshal TSPasswordCreds: %v", err)
	}
	if !bytes.Equal(decodedPass.DomainName, encodeUTF16LE("Domain")) {
		t.Errorf("domain mismatch")
	}
	if !bytes.Equal(decodedPass.UserName, encodeUTF16LE("User")) {
		t.Errorf("username mismatch")
	}
}

// TestReadWriteTSRequest sends a TSRequest and reads it back from a stream.
func TestReadWriteTSRequest(t *testing.T) {
	req := &tsRequest{
		Version:    6,
		NegoTokens: []negoToken{{Data: []byte("hello")}},
	}

	// Write to buffer
	var buf bytes.Buffer
	if err := sendTSRequest(&buf, req); err != nil {
		t.Fatalf("send error: %v", err)
	}

	// Read back
	decoded, err := readTSRequest(&buf)
	if err != nil {
		t.Fatalf("read error: %v", err)
	}

	if decoded.Version != 6 {
		t.Errorf("version = %d, want 6", decoded.Version)
	}
	if len(decoded.NegoTokens) != 1 {
		t.Fatalf("negoTokens count = %d, want 1", len(decoded.NegoTokens))
	}
	if string(decoded.NegoTokens[0].Data) != "hello" {
		t.Errorf("token = %q, want %q", decoded.NegoTokens[0].Data, "hello")
	}
}

// TestReadDERLength reads short and long form DER lengths.
func TestReadDERLength(t *testing.T) {
	tests := []struct {
		input []byte
		want  int
	}{
		{[]byte{0}, 0},
		{[]byte{127}, 127},
		{[]byte{0x81, 128}, 128},
		{[]byte{0x81, 255}, 255},
		{[]byte{0x82, 1, 0}, 256},
		{[]byte{0x82, 3, 232}, 1000},
	}

	for _, tt := range tests {
		r := bytes.NewReader(tt.input)
		got, err := readDERLength(r)
		if err != nil {
			t.Errorf("readDERLength(%v) error: %v", tt.input, err)
			continue
		}
		if got != tt.want {
			t.Errorf("readDERLength(%v) = %d, want %d", tt.input, got, tt.want)
		}
	}
}

// TestReadTSRequestRejectsOversizedLength refuses lengths past the TSRequest
// limit and indefinite lengths before allocating.
func TestReadTSRequestRejectsOversizedLength(t *testing.T) {
	for _, header := range [][]byte{
		{0x30, 0x84, 0xff, 0xff, 0xff, 0xff},
		{0x30, 0x83, 0x10, 0x00, 0x01},
		{0x30, 0x80}, // indefinite lengths are not DER
	} {
		if _, err := readTSRequest(bytes.NewReader(header)); err == nil || (!strings.Contains(err.Error(), "limit") && !strings.Contains(err.Error(), "DER length")) {
			t.Fatalf("did not reject length before reading body: header=%x err=%v", header, err)
		}
	}
}

// TestComputeChannelBindingsHash checks that the channel bindings hash
// depends on the certificate and is stable for one certificate.
func TestComputeChannelBindingsHash(t *testing.T) {
	// MD5 of the five little-endian words 0, 0, 0, 0, 53, the prefix and
	// the certificate's SHA-256, computed with Python's hashlib.
	if got := computeChannelBindingsHash([]byte("gopher-rdp test certificate")); hex.EncodeToString(got[:]) != "11dc577c523deff6ea21520bc04d93ed" {
		t.Errorf("channel bindings hash %x", got)
	}
	fakeCert := []byte("test certificate DER")
	hash := computeChannelBindingsHash(fakeCert)

	// Hash should be 16 bytes (MD5) and non-zero
	allZero := true
	for _, b := range hash {
		if b != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		t.Error("channel bindings hash is all zeros")
	}

	// Same input should produce same output (deterministic)
	hash2 := computeChannelBindingsHash(fakeCert)
	if hash != hash2 {
		t.Error("channel bindings hash not deterministic")
	}

	// Different input should produce different output
	hash3 := computeChannelBindingsHash([]byte("different cert"))
	if hash == hash3 {
		t.Error("different certs produced same channel bindings hash")
	}

	// Verify the gss_channel_bindings_struct serialization (RFC 2743 §1.1.6):
	// MD5 input = 5 x LE32(0,0,0,0,appDataLen) + "tls-server-end-point:" + SHA256(cert)
	// NOT the full SEC_CHANNEL_BINDINGS struct (which has 8 fields including offsets)
	certHash := sha256.Sum256(fakeCert)
	prefix := []byte("tls-server-end-point:")
	appDataLen := uint32(len(prefix) + len(certHash))

	h := md5.New()
	var buf [4]byte
	for range 4 { // 4 zero LE32 fields
		h.Write(buf[:])
	}
	binary.LittleEndian.PutUint32(buf[:], appDataLen)
	h.Write(buf[:])
	h.Write(prefix)
	h.Write(certHash[:])
	var expected [16]byte
	copy(expected[:], h.Sum(nil))

	if hash != expected {
		t.Errorf("channel bindings hash mismatch:\n  got:  %x\n  want: %x", hash, expected)
	}
}

// TestTSRequestErrorCode reads an NTSTATUS in errorCode encoded as a
// negative 32-bit INTEGER, as Windows and FreeRDP send it, and as the
// positive five-byte INTEGER of the same bits, on 32-bit builds too.
func TestTSRequestErrorCode(t *testing.T) {
	for _, tc := range []struct {
		integer []byte // the errorCode INTEGER's content
		want    uint32
	}{
		{[]byte{0x80, 0x09, 0x03, 0x08}, 0x80090308},
		{[]byte{0x00, 0x80, 0x09, 0x03, 0x08}, 0x80090308},
		{[]byte{0x00, 0xc0, 0x00, 0x00, 0x6d}, 0xC000006D},
		{[]byte{0x01}, 1},
		{[]byte{0x01, 0x00, 0x00, 0x00, 0x00}, 0xFFFFFFFF},
		{[]byte{0xff, 0x7f, 0xff, 0xff, 0xff}, 0xFFFFFFFF},
	} {
		integer := asn1WrapExplicit(0x02, tc.integer)
		body := slices.Concat(asn1WrapExplicit(0xa0, []byte{0x02, 0x01, 0x06}), asn1WrapExplicit(0xa4, integer))
		req, err := readTSRequest(bytes.NewReader(asn1WrapExplicit(0x30, body)))
		if err != nil || ntstatus(req.ErrorCode) != tc.want {
			t.Errorf("errorCode %x: %+v, %v; want %#x", tc.integer, req, err, tc.want)
		}
	}
	if err := serverError(&tsRequest{ErrorCode: -1073741715}); !errors.Is(err, ErrCredentialsFatal) ||
		!strings.Contains(err.Error(), "0xC000006D STATUS_LOGON_FAILURE") {
		t.Errorf("logon failure: %v", err)
	}
	if err := serverError(&tsRequest{ErrorCode: -2146893048}); err == nil || errors.Is(err, ErrCredentialsFatal) {
		t.Errorf("invalid token: %v", err)
	}
	if err := serverError(&tsRequest{}); err != nil {
		t.Errorf("no error code: %v", err)
	}
}

// TestReadTSRequestNonMinimalLength accepts a TSRequest whose outer
// length uses more bytes than needed, as BER allows.
func TestReadTSRequestNonMinimalLength(t *testing.T) {
	data, err := asn1.Marshal(tsRequest{Version: 6})
	if err != nil {
		t.Fatal(err)
	}
	// Rewrite the one-byte length as 0x82 0x00 len.
	padded := append([]byte{data[0], 0x82, 0x00}, data[1:]...)
	req, err := readTSRequest(bytes.NewReader(padded))
	if err != nil || req.Version != 6 {
		t.Fatalf("readTSRequest = %+v, %v", req, err)
	}
}
