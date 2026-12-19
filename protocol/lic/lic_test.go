package lic

import (
	"bytes"
	"encoding/binary"
	"errors"
	"log/slog"
	"runtime"
	"slices"
	"testing"
)

// blobBytes encodes a LICENSE_BINARY_BLOB by hand, independently of
// EncodeBlob.
func blobBytes(typ uint16, data []byte) []byte {
	b := binary.LittleEndian.AppendUint16(nil, typ)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(data)))
	return append(b, data...)
}

// u32 encodes v as a little-endian 32-bit integer.
func u32(v uint32) []byte {
	return binary.LittleEndian.AppendUint32(nil, v)
}

// TestDecodePreamble checks the preamble fields and refuses fewer than
// four bytes.
func TestDecodePreamble(t *testing.T) {
	tests := []struct {
		name        string
		data        []byte
		wantType    byte
		wantFlags   byte
		wantSize    uint16
		wantRestLen int
		wantErr     bool
	}{
		{
			name: "ERROR_ALERT preamble",
			data: func() []byte {
				buf := make([]byte, 16)
				buf[0] = ErrorAlert
				buf[1] = PreambleVersion30
				binary.LittleEndian.PutUint16(buf[2:4], 16)
				return buf
			}(),
			wantType:    ErrorAlert,
			wantFlags:   PreambleVersion30,
			wantSize:    16,
			wantRestLen: 12,
		},
		{
			name: "LICENSE_REQUEST preamble",
			data: func() []byte {
				buf := make([]byte, 8)
				buf[0] = LicenseRequest
				buf[1] = PreambleVersion30
				binary.LittleEndian.PutUint16(buf[2:4], 8)
				return buf
			}(),
			wantType:    LicenseRequest,
			wantFlags:   PreambleVersion30,
			wantSize:    8,
			wantRestLen: 4,
		},
		{
			name:    "too short - 2 bytes",
			data:    []byte{0xFF, 0x03},
			wantErr: true,
		},
		{
			name:    "empty",
			data:    []byte{},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, rest, err := DecodePreamble(slog.Default(), tt.data)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if p.MsgType != tt.wantType {
				t.Errorf("MsgType = 0x%02X, want 0x%02X", p.MsgType, tt.wantType)
			}
			if p.Flags != tt.wantFlags {
				t.Errorf("Flags = 0x%02X, want 0x%02X", p.Flags, tt.wantFlags)
			}
			if p.MsgSize != tt.wantSize {
				t.Errorf("MsgSize = %d, want %d", p.MsgSize, tt.wantSize)
			}
			if len(rest) != tt.wantRestLen {
				t.Errorf("rest len = %d, want %d", len(rest), tt.wantRestLen)
			}
		})
	}
}

// TestIsValidClientError checks which messages count as
// STATUS_VALID_CLIENT alerts.
func TestIsValidClientError(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want bool
	}{
		{
			name: "STATUS_VALID_CLIENT",
			data: func() []byte {
				buf := make([]byte, 16)
				buf[0] = ErrorAlert
				buf[1] = PreambleVersion30
				binary.LittleEndian.PutUint16(buf[2:4], 16)
				binary.LittleEndian.PutUint32(buf[4:8], StatusValidClient)
				binary.LittleEndian.PutUint32(buf[8:12], STNoTransition)
				// blob: type=0, len=0
				return buf
			}(),
			want: true,
		},
		{
			name: "ERR_NO_LICENSE",
			data: func() []byte {
				buf := make([]byte, 16)
				buf[0] = ErrorAlert
				buf[1] = PreambleVersion30
				binary.LittleEndian.PutUint16(buf[2:4], 16)
				binary.LittleEndian.PutUint32(buf[4:8], ErrNoLicense)
				binary.LittleEndian.PutUint32(buf[8:12], STTotalAbort)
				return buf
			}(),
			want: false,
		},
		{
			name: "LICENSE_REQUEST is not error alert",
			data: func() []byte {
				buf := make([]byte, 12)
				buf[0] = LicenseRequest
				buf[1] = PreambleVersion30
				binary.LittleEndian.PutUint16(buf[2:4], 12)
				binary.LittleEndian.PutUint32(buf[4:8], StatusValidClient) // wrong type though
				return buf
			}(),
			want: false,
		},
		{
			name: "too short",
			data: []byte{ErrorAlert, PreambleVersion30, 0x04, 0x00},
			want: false,
		},
		{
			name: "empty",
			data: []byte{},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := IsValidClientError(tt.data)
			if got != tt.want {
				t.Errorf("IsValidClientError = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestBlobRoundTrip checks that DecodeBlob reads what EncodeBlob writes.
func TestBlobRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		blob Blob
	}{
		{
			name: "empty data blob",
			blob: Blob{Type: BBDataBlob, Data: nil},
		},
		{
			name: "random blob with data",
			blob: Blob{Type: BBRandomBlob, Data: []byte{0x01, 0x02, 0x03, 0x04}},
		},
		{
			name: "certificate blob",
			blob: Blob{Type: BBCertificateBlob, Data: bytes.Repeat([]byte{0xAB}, 128)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			encoded, err := EncodeBlob(tt.blob)
			if err != nil {
				t.Fatal(err)
			}
			decoded, rest, err := DecodeBlob(encoded)
			if err != nil {
				t.Fatalf("DecodeBlob: %v", err)
			}
			if len(rest) != 0 {
				t.Errorf("rest len = %d, want 0", len(rest))
			}
			if decoded.Type != tt.blob.Type {
				t.Errorf("Type = 0x%04X, want 0x%04X", decoded.Type, tt.blob.Type)
			}
			if !bytes.Equal(decoded.Data, tt.blob.Data) {
				t.Errorf("Data mismatch")
			}
		})
	}
}

// TestDecodeBlob_Errors checks that short and truncated blobs fail.
func TestDecodeBlob_Errors(t *testing.T) {
	tests := []struct {
		name string
		data []byte
	}{
		{"too short", []byte{0x01, 0x00}},
		{"truncated data", func() []byte {
			buf := make([]byte, 4)
			binary.LittleEndian.PutUint16(buf[0:2], BBDataBlob)
			binary.LittleEndian.PutUint16(buf[2:4], 10) // claims 10 bytes but none follow
			return buf
		}()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := DecodeBlob(tt.data)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
		})
	}
}

// TestEncodePreambleRoundTrip checks that DecodePreamble reads what
// EncodePreamble writes.
func TestEncodePreambleRoundTrip(t *testing.T) {
	encoded := EncodePreamble(NewLicenseRequest, PreambleVersion30, 100)
	p, rest, err := DecodePreamble(slog.Default(), encoded)
	if err != nil {
		t.Fatalf("DecodePreamble: %v", err)
	}
	if len(rest) != 0 {
		t.Errorf("rest len = %d, want 0", len(rest))
	}
	if p.MsgType != NewLicenseRequest {
		t.Errorf("MsgType = 0x%02X, want 0x%02X", p.MsgType, NewLicenseRequest)
	}
	if p.Flags != PreambleVersion30 {
		t.Errorf("Flags = 0x%02X, want 0x%02X", p.Flags, PreambleVersion30)
	}
	if p.MsgSize != 100 {
		t.Errorf("MsgSize = %d, want 100", p.MsgSize)
	}
}

// buildSyntheticLicenseRequest builds a minimal SERVER_LICENSE_REQUEST.
func buildSyntheticLicenseRequest() []byte {
	company := []byte("T\x00e\x00s\x00t\x00\x00\x00") // UTF-16LE "Test\0"
	product := []byte("P\x00r\x00o\x00d\x00\x00\x00") // UTF-16LE "Prod\0"
	return slices.Concat(bytes.Repeat([]byte{0xAA}, 32),
		u32(0x00030000), u32(uint32(len(company))), company, u32(uint32(len(product))), product,
		blobBytes(BBKeyExchAlgBlob, u32(KeyExchAlgRSA)),
		blobBytes(BBCertificateBlob, []byte{0x01, 0x00, 0x00, 0x00}),
		u32(1), blobBytes(BBScopeBlob, []byte("scope1")))
}

// licenseRequestParts are the parts of a SERVER_LICENSE_REQUEST body
// after its 32-byte server random, each with a distinct value.
type licenseRequestParts struct {
	company, product, keyExchange, cert []byte
	scopes                              [][]byte
}

// newParts returns parts whose fields all differ from each other.
func newParts() licenseRequestParts {
	return licenseRequestParts{
		company: []byte("Co\x00"), product: []byte("Prod\x00"),
		keyExchange: u32(KeyExchAlgRSA), cert: []byte{0xC0, 0xC1, 0xC2},
		scopes: [][]byte{[]byte("one\x00"), []byte("second\x00")},
	}
}

// encode returns the body, with its counts taken from the parts.
func (p licenseRequestParts) encode() []byte {
	body := slices.Concat(sequence(0x10, 32), u32(0x00060000),
		u32(uint32(len(p.company))), p.company, u32(uint32(len(p.product))), p.product,
		blobBytes(BBKeyExchAlgBlob, p.keyExchange), blobBytes(BBCertificateBlob, p.cert),
		u32(uint32(len(p.scopes))))
	for _, scope := range p.scopes {
		body = append(body, blobBytes(BBScopeBlob, scope)...)
	}
	return body
}

// TestDecodeLicenseRequestFields checks every field of a request whose
// values all differ.
func TestDecodeLicenseRequestFields(t *testing.T) {
	p := newParts()
	lr, err := DecodeLicenseRequest(p.encode())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(lr.ServerRandom, sequence(0x10, 32)) || lr.ProductInfo.Version != 0x00060000 {
		t.Errorf("server random %x, version %#x", lr.ServerRandom, lr.ProductInfo.Version)
	}
	info := lr.ProductInfo
	if string(info.Company) != "Co\x00" || info.CompanyLen != 3 || string(info.Product) != "Prod\x00" || info.ProductLen != 5 {
		t.Errorf("company %q (%d), product %q (%d)", info.Company, info.CompanyLen, info.Product, info.ProductLen)
	}
	if lr.KeyExchangeList.Type != BBKeyExchAlgBlob || !bytes.Equal(lr.KeyExchangeList.Data, p.keyExchange) ||
		!bytes.Equal(lr.ServerCert, p.cert) {
		t.Errorf("key exchange %+v, certificate %x", lr.KeyExchangeList, lr.ServerCert)
	}
	if len(lr.ScopeList) != 2 || string(lr.ScopeList[0].Data) != "one\x00" ||
		string(lr.ScopeList[1].Data) != "second\x00" || lr.ScopeList[1].Type != BBScopeBlob {
		t.Errorf("scopes %+v", lr.ScopeList)
	}
}

// TestDecodeLicenseRequestLimits checks counts and lengths that point
// past the data: none may be accepted, and a scope count must not
// reserve space for more scopes than the data can hold.
func TestDecodeLicenseRequestLimits(t *testing.T) {
	tests := []struct {
		name   string
		edit   func(body []byte) []byte
		scopes int // -1 for an error
	}{
		{"unchanged", func(b []byte) []byte { return b }, 2},
		{"company length 2^32-1", func(b []byte) []byte { return slices.Concat(b[:36], u32(0xFFFFFFFF), b[40:]) }, -1},
		{"company length 2^31", func(b []byte) []byte { return slices.Concat(b[:36], u32(0x80000000), b[40:]) }, -1},
		{"product length 2^32-1", func(b []byte) []byte { return slices.Concat(b[:43], u32(0xFFFFFFFF), b[47:]) }, -1},
		{"product length one past the end", func(b []byte) []byte {
			return slices.Concat(b[:43], u32(uint32(len(b)-47+1)), b[47:])
		}, -1},
		{"product to the end", func(b []byte) []byte { return slices.Concat(b[:43], u32(uint32(len(b)-47)), b[47:]) }, -1},
		{"two empty scopes filling the data", func(b []byte) []byte {
			return slices.Concat(b[:71], blobBytes(BBScopeBlob, nil), blobBytes(BBScopeBlob, nil))
		}, 2},
		{"three scopes counted in 19 bytes", scopeCount(3), -1},
		// Without the limit, 2^32-1 scopes end the process: Go cannot
		// recover from the failed allocation. 2^22 shows the limit
		// without crashing.
		{"2^22 scopes counted in 19 bytes", scopeCount(1 << 22), -1},
		{"no scope count", func(b []byte) []byte { return b[:len(b)-21] }, -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := tt.edit(newParts().encode())
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			lr, err := DecodeLicenseRequest(body)
			runtime.ReadMemStats(&after)
			if used := after.TotalAlloc - before.TotalAlloc; used > 1<<20 {
				t.Errorf("decoding %d bytes allocated %d bytes", len(body), used)
			}
			switch {
			case tt.scopes < 0 && err == nil:
				t.Errorf("accepted, with %d scopes", len(lr.ScopeList))
			case tt.scopes >= 0 && (err != nil || len(lr.ScopeList) != tt.scopes):
				t.Errorf("got %v, want %d scopes", err, tt.scopes)
			}
		})
	}
}

// TestReadCounted checks counted fields that end at, and one byte past,
// the end of the data, and counts too large for a 32-bit int.
func TestReadCounted(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want string // "" for an error
	}{
		{"exact fit", slices.Concat(u32(3), []byte("abc")), "abc"},
		{"one byte past", slices.Concat(u32(4), []byte("abc")), ""},
		{"2^31", slices.Concat(u32(0x80000000), []byte("abc")), ""},
		{"2^32-1", slices.Concat(u32(0xFFFFFFFF), []byte("abc")), ""},
		{"no count", []byte{3, 0, 0}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			field, n, rest, err := readCounted(tt.data)
			switch {
			case tt.want == "" && err == nil:
				t.Errorf("accepted %q", field)
			case tt.want != "" && (err != nil || string(field) != tt.want || int(n) != len(tt.want) || len(rest) != 0):
				t.Errorf("got %q, %d, %d bytes left, %v", field, n, len(rest), err)
			}
		})
	}
}

// scopeCount returns an edit that replaces the scope count of 2 in a
// newParts request with n, keeping its scope blobs of 8 and 11 bytes.
func scopeCount(n uint32) func([]byte) []byte {
	return func(b []byte) []byte {
		at := len(b) - 8 - 11 - 4
		return slices.Concat(b[:at], u32(n), b[at+4:])
	}
}

// TestDecodeLicenseRequest checks the fields of a minimal request.
func TestDecodeLicenseRequest(t *testing.T) {
	data := buildSyntheticLicenseRequest()
	lr, err := DecodeLicenseRequest(data)
	if err != nil {
		t.Fatalf("DecodeLicenseRequest: %v", err)
	}

	if len(lr.ServerRandom) != 32 {
		t.Errorf("ServerRandom len = %d, want 32", len(lr.ServerRandom))
	}
	for _, b := range lr.ServerRandom {
		if b != 0xAA {
			t.Errorf("ServerRandom byte = 0x%02X, want 0xAA", b)
			break
		}
	}

	if lr.ProductInfo.Version != 0x00030000 {
		t.Errorf("ProductInfo.Version = 0x%08X, want 0x00030000", lr.ProductInfo.Version)
	}

	if lr.KeyExchangeList.Type != BBKeyExchAlgBlob {
		t.Errorf("KeyExchangeList.Type = 0x%04X, want 0x%04X", lr.KeyExchangeList.Type, BBKeyExchAlgBlob)
	}

	if len(lr.ScopeList) != 1 {
		t.Fatalf("ScopeList len = %d, want 1", len(lr.ScopeList))
	}
	if !bytes.Equal(lr.ScopeList[0].Data, []byte("scope1")) {
		t.Errorf("ScopeList[0].Data = %q, want %q", lr.ScopeList[0].Data, "scope1")
	}
}

// TestDecodeLicenseRequest_TooShort checks that two bytes fail.
func TestDecodeLicenseRequest_TooShort(t *testing.T) {
	_, err := DecodeLicenseRequest([]byte{0x01, 0x02})
	if err == nil {
		t.Fatal("expected error for short data")
	}
}

// TestEncodeNewLicenseRequest checks the preamble, size and client
// random of a new license request.
func TestEncodeNewLicenseRequest(t *testing.T) {
	clientRandom := bytes.Repeat([]byte{0xBB}, 32)
	encPreMaster := bytes.Repeat([]byte{0xCC}, 64)

	data, err := EncodeNewLicenseRequest(clientRandom, encPreMaster, "user", "host")
	if err != nil {
		t.Fatal(err)
	}

	// Verify preamble
	if data[0] != NewLicenseRequest {
		t.Errorf("MsgType = 0x%02X, want 0x%02X", data[0], NewLicenseRequest)
	}
	if data[1] != PreambleVersion30 {
		t.Errorf("Flags = 0x%02X, want 0x%02X", data[1], PreambleVersion30)
	}
	msgSize := binary.LittleEndian.Uint16(data[2:4])
	if int(msgSize) != len(data) {
		t.Errorf("MsgSize = %d, actual len = %d", msgSize, len(data))
	}

	// Verify KeyExchangeAlg
	off := 4
	alg := binary.LittleEndian.Uint32(data[off : off+4])
	if alg != KeyExchAlgRSA {
		t.Errorf("KeyExchAlg = 0x%08X, want 0x%08X", alg, KeyExchAlgRSA)
	}

	// Verify ClientRandom at offset 12
	off = 12
	if !bytes.Equal(data[off:off+32], clientRandom) {
		t.Error("ClientRandom mismatch")
	}
}

// TestDecodePlatformChallenge checks the fields of a platform challenge.
func TestDecodePlatformChallenge(t *testing.T) {
	// ConnectFlags, the EncryptedChallenge blob and MACData.
	challenge := bytes.Repeat([]byte{0xDD}, 16)
	mac := bytes.Repeat([]byte{0xEE}, 16)
	buf := slices.Concat(u32(1), blobBytes(BBEncryptedBlob, challenge), mac)

	pc, err := DecodePlatformChallenge(buf)
	if err != nil {
		t.Fatalf("DecodePlatformChallenge: %v", err)
	}

	if pc.ConnectFlags != 1 {
		t.Errorf("ConnectFlags = %d, want 1", pc.ConnectFlags)
	}
	if !bytes.Equal(pc.EncryptedChallenge.Data, challenge) {
		t.Error("EncryptedChallenge data mismatch")
	}
	if !bytes.Equal(pc.MACData, mac) {
		t.Error("MACData mismatch")
	}
}

// TestDecodeErrorAlert checks the error code and state transition.
func TestDecodeErrorAlert(t *testing.T) {
	tests := []struct {
		name       string
		errorCode  uint32
		transition uint32
	}{
		{"STATUS_VALID_CLIENT", StatusValidClient, STNoTransition},
		{"ERR_NO_LICENSE", ErrNoLicense, STTotalAbort},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf := make([]byte, 12) // errorCode + transition + empty blob(4)
			binary.LittleEndian.PutUint32(buf[0:4], tt.errorCode)
			binary.LittleEndian.PutUint32(buf[4:8], tt.transition)
			// Empty blob: type=0, len=0
			binary.LittleEndian.PutUint16(buf[8:10], 0)
			binary.LittleEndian.PutUint16(buf[10:12], 0)

			ea, err := DecodeErrorAlert(buf)
			if err != nil {
				t.Fatalf("DecodeErrorAlert: %v", err)
			}
			if ea.ErrorCode != tt.errorCode {
				t.Errorf("ErrorCode = 0x%08X, want 0x%08X", ea.ErrorCode, tt.errorCode)
			}
			if ea.StateTransition != tt.transition {
				t.Errorf("StateTransition = 0x%08X, want 0x%08X", ea.StateTransition, tt.transition)
			}
		})
	}
}

// TestEncodePlatformChallengeResponse checks the preamble, size and MAC
// position of a challenge response.
func TestEncodePlatformChallengeResponse(t *testing.T) {
	encResp := []byte{0x01, 0x02, 0x03, 0x04}
	encHWID := bytes.Repeat([]byte{0xAA}, 20)
	mac := bytes.Repeat([]byte{0xBB}, 16)

	data, err := EncodePlatformChallengeResponse(encResp, encHWID, mac)
	if err != nil {
		t.Fatal(err)
	}

	// Verify preamble
	if data[0] != PlatformChallengeResponse {
		t.Errorf("MsgType = 0x%02X, want 0x%02X", data[0], PlatformChallengeResponse)
	}
	msgSize := binary.LittleEndian.Uint16(data[2:4])
	if int(msgSize) != len(data) {
		t.Errorf("MsgSize = %d, actual len = %d", msgSize, len(data))
	}

	// Verify MAC is at the end
	if !bytes.Equal(data[len(data)-16:], mac) {
		t.Error("MACData at end mismatch")
	}
}

// TestEncodeLayout compares whole encoded messages with bytes written
// out by hand from MS-RDPELE 2.2.2.2 and 2.2.2.5.
func TestEncodeLayout(t *testing.T) {
	newLicense, err := EncodeNewLicenseRequest(sequence(0x20, 32), []byte{0xE1, 0xE2, 0xE3}, "us", "pc")
	if err != nil {
		t.Fatal(err)
	}
	response, err2 := EncodePlatformChallengeResponse([]byte{0xA1, 0xA2}, []byte{0xB1}, sequence(0xC0, 16))
	data, err3 := EncodeChallengeResponseData([]byte("T\x00E\x00S\x00T\x00\x00\x00"))
	if err := errors.Join(err2, err3); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name      string
		got, want []byte
	}{
		{"new license request", newLicense, slices.Concat(
			[]byte{0x13, 0x03, 65, 0},      // preamble: type, version 3, size
			[]byte{1, 0, 0, 0},             // KEY_EXCHANGE_ALG_RSA
			[]byte{0x00, 0x00, 0x01, 0x04}, // the platform ID of MS-RDPELE 4.2
			sequence(0x20, 32),
			[]byte{0x02, 0, 3, 0, 0xE1, 0xE2, 0xE3}, // BB_RANDOM_BLOB
			[]byte{0x0F, 0, 3, 0, 'u', 's', 0},      // BB_CLIENT_USER_NAME_BLOB
			[]byte{0x10, 0, 3, 0, 'p', 'c', 0})},    // BB_CLIENT_MACHINE_NAME_BLOB
		{"platform challenge response", response, slices.Concat(
			[]byte{0x15, 0x03, 31, 0},
			[]byte{0x01, 0, 2, 0, 0xA1, 0xA2},
			[]byte{0x01, 0, 1, 0, 0xB1},
			sequence(0xC0, 16))},
		// MS-RDPELE 4.5 decrypts to the same bytes, apart from its
		// Windows client type 0x0100.
		{"challenge response data", data, slices.Concat(
			[]byte{0x00, 0x01}, // wVersion
			[]byte{0x00, 0xFF}, // OTHER_PLATFORMCHALLENGE_TYPE
			[]byte{0x03, 0x00}, // LICENSE_DETAIL_DETAIL
			[]byte{0x0A, 0x00}, // cbChallenge
			[]byte("T\x00E\x00S\x00T\x00\x00\x00"))},
	} {
		if !bytes.Equal(tt.got, tt.want) {
			t.Errorf("%s:\n got %x\nwant %x", tt.name, tt.got, tt.want)
		}
	}
}

// TestEncodeLimits checks the 16-bit length fields: a blob of 65535
// bytes and a message of 65535 bytes are written, one byte more is
// refused.
func TestEncodeLimits(t *testing.T) {
	// The new license request has 44 fixed bytes, an empty pre-master
	// blob (4) and an empty host name blob (5): 58 plus the user name.
	// The challenge response has 28 bytes besides the response data.
	tests := []struct {
		name   string
		encode func() ([]byte, error)
		size   int // 0 for an error
	}{
		{"blob of 65535 bytes", func() ([]byte, error) { return EncodeBlob(Blob{Data: make([]byte, 65535)}) }, 65539},
		{"blob of 65536 bytes", func() ([]byte, error) { return EncodeBlob(Blob{Data: make([]byte, 65536)}) }, 0},
		{"license request of 65535 bytes", newLicenseOfSize(65535 - 58), 65535},
		{"license request of 65536 bytes", newLicenseOfSize(65536 - 58), 0},
		{"user name blob of 65536 bytes", newLicenseOfSize(65535), 0},
		{"pre-master blob of 65536 bytes", func() ([]byte, error) {
			return EncodeNewLicenseRequest(make([]byte, 32), make([]byte, 65536), "", "")
		}, 0},
		{"host name blob of 65536 bytes", func() ([]byte, error) {
			return EncodeNewLicenseRequest(make([]byte, 32), nil, "", string(make([]byte, 65535)))
		}, 0},
		{"challenge response of 65535 bytes", responseOfSize(65535-28, 0), 65535},
		{"challenge response of 65536 bytes", responseOfSize(65536-28, 0), 0},
		{"response blob of 65536 bytes", responseOfSize(65536, 0), 0},
		{"hardware ID blob of 65536 bytes", responseOfSize(0, 65536), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.encode()
			switch {
			case tt.size == 0 && !errors.Is(err, errTooLong):
				t.Errorf("got %d bytes and %v, want a length error", len(got), err)
			case tt.size > 0 && (err != nil || len(got) != tt.size):
				t.Errorf("got %d bytes and %v, want %d bytes", len(got), err, tt.size)
			case tt.size > 0 && binary.LittleEndian.Uint16(got[2:4]) != 65535:
				// wBlobLen of the blob, wMsgSize of the messages.
				t.Errorf("length field %d, want 65535", binary.LittleEndian.Uint16(got[2:4]))
			}
		})
	}
}

// TestEncodeChallengeResponseDataLimit checks the 16-bit cbChallenge: a
// challenge of 65535 bytes is written, one byte more is refused.
func TestEncodeChallengeResponseDataLimit(t *testing.T) {
	data, err := EncodeChallengeResponseData(make([]byte, 65535))
	if err != nil || len(data) != 8+65535 || binary.LittleEndian.Uint16(data[6:8]) != 65535 {
		t.Errorf("65535 bytes: got %d bytes and %v", len(data), err)
	}
	if data, err := EncodeChallengeResponseData(make([]byte, 65536)); !errors.Is(err, errTooLong) {
		t.Errorf("65536 bytes: got %d bytes and %v, want a length error", len(data), err)
	}
}

// newLicenseOfSize returns an encoder of a new license request whose
// user name has n bytes.
func newLicenseOfSize(n int) func() ([]byte, error) {
	return func() ([]byte, error) {
		return EncodeNewLicenseRequest(make([]byte, 32), nil, string(bytes.Repeat([]byte{'u'}, n)), "")
	}
}

// responseOfSize returns an encoder of a challenge response with n bytes
// of response data and hwid bytes of hardware ID.
func responseOfSize(n, hwid int) func() ([]byte, error) {
	return func() ([]byte, error) {
		return EncodePlatformChallengeResponse(make([]byte, n), make([]byte, hwid), make([]byte, 16))
	}
}
