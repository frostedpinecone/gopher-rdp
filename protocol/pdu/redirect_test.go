package pdu

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
	"unicode/utf16"
)

// TestDecodeRedirectPDU_Enhanced checks header fields and buffer reuse.
func TestDecodeRedirectPDU_Enhanced(t *testing.T) {
	// Build a synthetic enhanced redirect PDU payload (after share control header).
	// Layout: pad(2) + redirectIdentifier(u16) + totalLength(u16) + sessionID(u32) +
	//         flags(u32) + [flag-driven fields]

	server := encodeTestUTF16("192.168.1.50")
	domain := encodeTestUTF16("CORP")
	username := encodeTestUTF16("admin")
	lbInfo := []byte{0xDE, 0xAD, 0xBE, 0xEF}

	password := []byte{0xcc, 0x00, 0x10}
	flags := LBTargetNetAddress | LBLoadBalanceInfo | LBUsername | LBDomain | LBPassword

	var buf []byte
	buf = append(buf, 0, 0)                             // pad
	buf = binary.LittleEndian.AppendUint16(buf, 0x0400) // redirectIdentifier
	buf = binary.LittleEndian.AppendUint16(buf, 0)      // totalLength (ignored by decoder)
	buf = binary.LittleEndian.AppendUint32(buf, 42)     // sessionID
	buf = binary.LittleEndian.AppendUint32(buf, flags)

	// TargetNetAddress
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(server)))
	buf = append(buf, server...)

	// LoadBalanceInfo
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(lbInfo)))
	buf = append(buf, lbInfo...)

	// Username
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(username)))
	buf = append(buf, username...)

	// Domain
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(domain)))
	buf = append(buf, domain...)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(password)))
	buf = append(buf, password...)

	ri, err := DecodeRedirectPDU(buf, true)
	if err != nil {
		t.Fatalf("DecodeRedirectPDU: %v", err)
	}

	clear(buf) // The next PDU may reuse the same receive buffer.
	if ri.SessionID != 42 {
		t.Errorf("SessionID = %d, want 42", ri.SessionID)
	}
	if ri.Server != "192.168.1.50" {
		t.Errorf("Server = %q, want %q", ri.Server, "192.168.1.50")
	}
	if ri.Domain != "CORP" {
		t.Errorf("Domain = %q, want %q", ri.Domain, "CORP")
	}
	if ri.Username != "admin" {
		t.Errorf("Username = %q, want %q", ri.Username, "admin")
	}
	if !bytes.Equal(ri.Password, password) {
		t.Errorf("password bytes = %x, want %x", ri.Password, password)
	}
	if !bytes.Equal(ri.LoadBalanceInfo, lbInfo) {
		t.Errorf("LoadBalanceInfo = %x, want deadbeef", ri.LoadBalanceInfo)
	}
}

// TestDecodeRedirectPDU_Standard checks a target without a session ID.
func TestDecodeRedirectPDU_Standard(t *testing.T) {
	server := encodeTestUTF16("10.0.0.1")
	flags := LBTargetNetAddress

	var buf []byte
	buf = append(buf, 0, 0) // pad
	buf = binary.LittleEndian.AppendUint32(buf, flags)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(server)))
	buf = append(buf, server...)

	ri, err := DecodeRedirectPDU(buf, false)
	if err != nil {
		t.Fatalf("DecodeRedirectPDU: %v", err)
	}
	if ri.Server != "10.0.0.1" {
		t.Errorf("Server = %q, want %q", ri.Server, "10.0.0.1")
	}
	if ri.SessionID != 0 {
		t.Errorf("SessionID = %d, want 0", ri.SessionID)
	}
}

// TestDecodeRedirectPDU_FQDNOverridesNetAddress checks target priority.
func TestDecodeRedirectPDU_FQDNOverridesNetAddress(t *testing.T) {
	netAddr := encodeTestUTF16("10.0.0.1")
	fqdn := encodeTestUTF16("rdsh01.corp.local")
	flags := LBTargetNetAddress | LBTargetFQDN

	var buf []byte
	buf = append(buf, 0, 0)
	buf = binary.LittleEndian.AppendUint32(buf, flags)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(netAddr)))
	buf = append(buf, netAddr...)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(fqdn)))
	buf = append(buf, fqdn...)

	ri, err := DecodeRedirectPDU(buf, false)
	if err != nil {
		t.Fatalf("DecodeRedirectPDU: %v", err)
	}
	if ri.Server != "rdsh01.corp.local" {
		t.Errorf("Server = %q, want FQDN override", ri.Server)
	}
}

// TestDecodeRedirectPDU_NoRedirect checks that the target is cleared.
func TestDecodeRedirectPDU_NoRedirect(t *testing.T) {
	buf := binary.LittleEndian.AppendUint32([]byte{0, 0}, LBNoRedirect|LBTargetNetAddress)
	buf = append(buf, 4, 0, 0, 0, 'X', 0, 0, 0)

	ri, err := DecodeRedirectPDU(buf, false)
	if err != nil {
		t.Fatalf("DecodeRedirectPDU: %v", err)
	}
	if ri.Flags != LBNoRedirect|LBTargetNetAddress {
		t.Fatalf("flags = %#x", ri.Flags)
	}
	if ri.Server != "" {
		t.Errorf("Server = %q, want empty for LB_NOREDIRECT", ri.Server)
	}
}

// TestDecodeRedirectPDU_Truncated checks field-specific errors.
func TestDecodeRedirectPDU_Truncated(t *testing.T) {
	for _, tc := range []struct {
		packet []byte
		want   string
	}{
		{[]byte{0, 0}, "too short for flags"},
		{[]byte{0, 0, 4, 0, 0, 0, 2, 0, 0}, "username: truncated at length"},
		{[]byte{0, 0, 4, 0, 0, 0, 0xff, 0xff, 0xff, 0xff}, "username: truncated at data"},
		{[]byte{0, 0, 2, 0, 0, 0, 2, 0, 0, 0, 1}, "LoadBalanceInfo: truncated at data"},
	} {
		ri, err := DecodeRedirectPDU(tc.packet, false)
		if ri != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("packet %x: got %+v, %v, want %q", tc.packet, ri, err, tc.want)
		}
	}
}

// FuzzRedirectFields checks adjacent binary and UTF-16 fields.
func FuzzRedirectFields(f *testing.F) {
	f.Add([]byte{1, 0, 5}, "alice")
	f.Add([]byte{}, "a🪐")
	f.Fuzz(func(t *testing.T, token []byte, name string) {
		if len(token) > 65535 || len(name) > 16384 {
			return
		}
		user := encodeTestUTF16(name)
		packet := binary.LittleEndian.AppendUint32([]byte{0, 0}, LBLoadBalanceInfo|LBUsername)
		packet = binary.LittleEndian.AppendUint32(packet, uint32(len(token)))
		packet = append(packet, token...)
		packet = binary.LittleEndian.AppendUint32(packet, uint32(len(user)))
		packet = append(packet, user...)
		ri, err := DecodeRedirectPDU(packet, false)
		if err != nil {
			t.Fatal(err)
		}
		clear(packet)
		if !bytes.Equal(ri.LoadBalanceInfo, token) || ri.Username != string([]rune(name)) {
			t.Error("redirection fields changed after decoding")
		}
	})
}

// encodeTestUTF16 encodes a string as null-terminated UTF-16LE bytes.
func encodeTestUTF16(s string) []byte {
	units := utf16.Encode([]rune(s))
	buf := make([]byte, (len(units)+1)*2)
	for i, unit := range units {
		binary.LittleEndian.PutUint16(buf[i*2:], unit)
	}
	return buf
}
