package sec

import (
	"bytes"
	"crypto/hmac"
	"crypto/md5"
	"encoding/binary"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

// TestEncodeClientInfo checks the Client Info PDU's header, flags and
// strings.
func TestEncodeClientInfo(t *testing.T) {
	info := &ClientInfo{
		Domain:   "CORP",
		Username: "admin",
		Password: "pass",
	}

	data := encodeClientInfoForTest(t, info)

	// Fixed header is 18 bytes
	if len(data) < 18 {
		t.Fatalf("encoded data too short: %d bytes", len(data))
	}

	off := 0

	// codePage
	codePage := binary.LittleEndian.Uint32(data[off:])
	if codePage != 0 {
		t.Errorf("codePage = %d, want 0", codePage)
	}
	off += 4

	// flags
	flags := binary.LittleEndian.Uint32(data[off:])
	wantFlags := InfoUnicode | InfoMouse | InfoDisableCtrlAltDel | InfoMaximizeShell | InfoEnableWinKey | InfoLogonNotify | InfoAutologon
	if flags != wantFlags {
		t.Errorf("flags = 0x%08X, want 0x%08X", flags, wantFlags)
	}
	off += 4

	// cb fields
	cbDomain := binary.LittleEndian.Uint16(data[off:])
	off += 2
	cbUser := binary.LittleEndian.Uint16(data[off:])
	off += 2
	cbPass := binary.LittleEndian.Uint16(data[off:])
	off += 2
	cbAltShell := binary.LittleEndian.Uint16(data[off:])
	off += 2
	cbWorkDir := binary.LittleEndian.Uint16(data[off:])
	off += 2

	// "CORP" in UTF-16LE = 8 bytes
	if cbDomain != 8 {
		t.Errorf("cbDomain = %d, want 8", cbDomain)
	}
	// "admin" in UTF-16LE = 10 bytes
	if cbUser != 10 {
		t.Errorf("cbUserName = %d, want 10", cbUser)
	}
	// "pass" in UTF-16LE = 8 bytes
	if cbPass != 8 {
		t.Errorf("cbPassword = %d, want 8", cbPass)
	}
	if cbAltShell != 0 {
		t.Errorf("cbAlternateShell = %d, want 0", cbAltShell)
	}
	if cbWorkDir != 0 {
		t.Errorf("cbWorkingDir = %d, want 0", cbWorkDir)
	}

	// Verify domain string ("CORP" = C:0x43, O:0x4F, R:0x52, P:0x50)
	if data[off] != 0x43 || data[off+1] != 0x00 {
		t.Errorf("domain[0:2] = %02X %02X, want 43 00", data[off], data[off+1])
	}
	off += int(cbDomain) + 2 // skip string + null term

	// Verify username starts with 'a' (0x61)
	if data[off] != 0x61 || data[off+1] != 0x00 {
		t.Errorf("username[0:2] = %02X %02X, want 61 00", data[off], data[off+1])
	}

	// Verify extended info is present after basic info strings.
	// Extended info starts after: header(18) + strings with null terms
	extStart := 18 + int(cbDomain) + 2 + int(cbUser) + 2 + int(cbPass) + 2 + 2 + 2
	if len(data) <= extStart {
		t.Fatalf("no extended info: total length = %d, basic ends at %d", len(data), extStart)
	}

	// clientAddressFamily should be AF_INET (0x0002)
	addrFamily := binary.LittleEndian.Uint16(data[extStart:])
	if addrFamily != 0x0002 {
		t.Errorf("clientAddressFamily = 0x%04X, want 0x0002", addrFamily)
	}

	// cbClientAddress should be > 0
	cbAddr := binary.LittleEndian.Uint16(data[extStart+2:])
	if cbAddr == 0 {
		t.Error("cbClientAddress = 0, want > 0")
	}
}

// TestEncodeClientInfo_EmptyFields gives empty strings zero lengths.
func TestEncodeClientInfo_EmptyFields(t *testing.T) {
	info := &ClientInfo{
		Username: "user",
	}

	data := encodeClientInfoForTest(t, info)

	// cbDomain should be 0
	cbDomain := binary.LittleEndian.Uint16(data[8:10])
	if cbDomain != 0 {
		t.Errorf("cbDomain = %d, want 0", cbDomain)
	}

	// cbPassword should be 0
	cbPass := binary.LittleEndian.Uint16(data[12:14])
	if cbPass != 0 {
		t.Errorf("cbPassword = %d, want 0", cbPass)
	}
}

// TestEncodeUTF16LE encodes ASCII, non-ASCII and empty strings.
func TestEncodeUTF16LE(t *testing.T) {
	tests := []struct {
		input string
		want  []byte
	}{
		{"A", []byte{0x41, 0x00}},
		{"AB", []byte{0x41, 0x00, 0x42, 0x00}},
		{"", nil},
	}

	for _, tt := range tests {
		got := encodeUTF16LE(tt.input)
		if len(got) != len(tt.want) {
			t.Errorf("encodeUTF16LE(%q) length = %d, want %d", tt.input, len(got), len(tt.want))
			continue
		}
		for i := range got {
			if got[i] != tt.want[i] {
				t.Errorf("encodeUTF16LE(%q)[%d] = 0x%02X, want 0x%02X", tt.input, i, got[i], tt.want[i])
			}
		}
	}
}

// le16 encodes a little-endian 16-bit test field.
func le16(v int) []byte { return binary.LittleEndian.AppendUint16(nil, uint16(v)) }

// le32 encodes a little-endian 32-bit test field.
func le32(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }

// utf16z encodes s as UTF-16LE with a null terminator.
func utf16z(s string) []byte {
	var b []byte
	for _, u := range utf16.Encode([]rune(s)) {
		b = binary.LittleEndian.AppendUint16(b, u)
	}
	return append(b, 0, 0)
}

// TestEncodeClientInfoBytes checks every byte of the Client Info PDU:
// the flags each option sets, the three strings with their lengths, the
// empty shell and directory, the extended packet's address, directory,
// zero time zone and performance flags, and the auto-reconnect packet
// with its HMAC-MD5 verifier.
func TestEncodeClientInfoBytes(t *testing.T) {
	cookie := &AutoReconnectCookie{LogonID: 0x01020304}
	for i := range cookie.ServerRandom {
		cookie.ServerRandom[i] = byte(i + 1)
	}
	for i := range cookie.ClientRandom {
		cookie.ClientRandom[i] = byte(0x80 + i)
	}
	verifier := hmac.New(md5.New, cookie.ServerRandom[:])
	verifier.Write(cookie.ClientRandom[:])
	arc := slices.Concat(le16(28), le32(28), le32(1), le32(0x01020304), verifier.Sum(nil))
	for _, tc := range []struct {
		name  string
		info  ClientInfo
		flags uint32
		arc   []byte
	}{
		{"credentials, audio and cookie", ClientInfo{Domain: "CORP", Username: "Ünï ⌘", Password: "pw", PerfFlags: 0x181,
			AudioInput: true, RemoteAudio: true, NoAudioPlayback: true, AutoReconnectCookie: cookie},
			0x133 | 0x40 | 0x08 | 0x2000 | 0x80000 | 0x200000, arc},
		{"user without password", ClientInfo{Username: "u"}, 0x133 | 0x40, le16(0)},
		{"password without user", ClientInfo{Password: "p"}, 0x133, le16(0)},
	} {
		dom, user, pass := utf16z(tc.info.Domain), utf16z(tc.info.Username), utf16z(tc.info.Password)
		addr, dir := utf16z("0.0.0.0"), utf16z(`C:\WINNT\System32\mstscax.dll`)
		want := slices.Concat(le32(0), le32(tc.flags), le16(len(dom)-2), le16(len(user)-2), le16(len(pass)-2),
			le16(0), le16(0), dom, user, pass, []byte{0, 0, 0, 0},
			le16(2), le16(len(addr)), addr, le16(len(dir)), dir, make([]byte, 172), le32(0), le32(tc.info.PerfFlags), tc.arc)
		if got := encodeClientInfoForTest(t, &tc.info); !bytes.Equal(got, want) {
			t.Errorf("%s:\n got %x\nwant %x", tc.name, got, want)
		}
	}
}

// TestEncodeClientInfoLimits refuses a domain, user name or password
// whose UTF-16 form does not fit the 16-bit length field, and accepts
// the longest that does.
func TestEncodeClientInfoLimits(t *testing.T) {
	long, fits := strings.Repeat("a", 32768), strings.Repeat("a", 32767)
	for _, info := range []ClientInfo{{Domain: long}, {Username: long}, {Password: long}} {
		if _, err := EncodeClientInfo(&info); err == nil {
			t.Errorf("accepted %d-character fields in %+v", 32768, len(info.Domain)+len(info.Username)+len(info.Password))
		}
	}
	data, err := EncodeClientInfo(&ClientInfo{Domain: fits, Username: fits, Password: fits})
	if err != nil || binary.LittleEndian.Uint16(data[8:]) != 65534 || binary.LittleEndian.Uint16(data[12:]) != 65534 {
		t.Errorf("65534-byte fields: %v", err)
	}
}

// encodeClientInfoForTest encodes info, failing the test on an error.
func encodeClientInfoForTest(t *testing.T, info *ClientInfo) []byte {
	t.Helper()
	data, err := EncodeClientInfo(info)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
