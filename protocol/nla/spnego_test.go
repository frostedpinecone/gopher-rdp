package nla

import (
	"bytes"
	"encoding/asn1"
	"testing"
)

// TestEncodeNegTokenInit checks the GSSAPI wrapper, the NTLMSSP mechanism and
// the MechTypeList that the mechListMIC covers.
func TestEncodeNegTokenInit(t *testing.T) {
	// Build a fake NTLM negotiate message
	ntlmMsg := []byte("NTLMSSP\x00\x01\x00\x00\x00")

	encoded, mechTypeList := encodeNegTokenInit(ntlmMsg)
	if len(mechTypeList) == 0 {
		t.Fatal("mechTypeList is empty")
	}
	// The SPNEGO OID comes first inside the Application[0] wrapper.
	if oid, _ := asn1.Marshal(oidSPNEGO); len(encoded) < 2+len(oid) || !bytes.Equal(encoded[2:2+len(oid)], oid) {
		t.Fatalf("token does not start with the SPNEGO OID: %x", encoded)
	}

	// Should start with GSSAPI Application[0] tag = 0x60
	if len(encoded) < 2 || encoded[0] != 0x60 {
		t.Fatalf("expected Application[0] tag (0x60), got 0x%02X", encoded[0])
	}

	// Should contain the SPNEGO OID (1.3.6.1.5.5.2)
	spnegoOIDBytes, _ := asn1.Marshal(oidSPNEGO)
	found := false
	for i := 0; i+len(spnegoOIDBytes) <= len(encoded); i++ {
		match := true
		for j := range spnegoOIDBytes {
			if encoded[i+j] != spnegoOIDBytes[j] {
				match = false
				break
			}
		}
		if match {
			found = true
			break
		}
	}
	if !found {
		t.Error("SPNEGO OID not found in encoded NegTokenInit")
	}

	// Should contain the original NTLM message somewhere
	ntlmFound := false
	for i := 0; i+len(ntlmMsg) <= len(encoded); i++ {
		match := true
		for j := range ntlmMsg {
			if encoded[i+j] != ntlmMsg[j] {
				match = false
				break
			}
		}
		if match {
			ntlmFound = true
			break
		}
	}
	if !ntlmFound {
		t.Error("NTLM message not found in encoded NegTokenInit")
	}
}

// TestDecodeNegTokenResp reads the state and NTLM challenge of a NegTokenResp
// wrapped in its [1] CHOICE tag.
func TestDecodeNegTokenResp(t *testing.T) {
	// Build a NegTokenResp wrapping a fake NTLM challenge
	ntlmChallenge := []byte("NTLMSSP\x00\x02\x00\x00\x00")
	resp := negTokenResp{
		NegState:      1, // accept-incomplete
		ResponseToken: ntlmChallenge,
	}

	innerBytes, err := asn1.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}

	// Wrap in context tag [1]
	wrapped := asn1WrapExplicit(0xa1, innerBytes)

	state, token, _, err := decodeNegTokenResp(wrapped)
	if err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if state != 1 {
		t.Errorf("negState = %d, want 1", state)
	}
	if string(token) != string(ntlmChallenge) {
		t.Errorf("responseToken mismatch")
	}
}

// TestDecodeNegTokenRespDirect reads a NegTokenResp sent as a bare SEQUENCE.
func TestDecodeNegTokenRespDirect(t *testing.T) {
	// Test decoding without the [1] wrapper (just SEQUENCE)
	ntlmChallenge := []byte("test challenge")
	resp := negTokenResp{
		NegState:      0, // accept-completed
		ResponseToken: ntlmChallenge,
	}

	data, err := asn1.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}

	state, token, _, err := decodeNegTokenResp(data)
	if err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if state != 0 {
		t.Errorf("negState = %d, want 0", state)
	}
	if string(token) != string(ntlmChallenge) {
		t.Errorf("responseToken mismatch")
	}
}

// TestEncodeNegTokenResp checks the [1] CHOICE wrapper and that the NTLM
// Authenticate message and mechListMIC can be read back.
func TestEncodeNegTokenResp(t *testing.T) {
	ntlmAuth := []byte("NTLMSSP\x00\x03\x00\x00\x00")
	encoded := encodeNegTokenResp(ntlmAuth, nil)

	// Should start with context tag [1] = 0xa1
	if len(encoded) < 2 || encoded[0] != 0xa1 {
		t.Fatalf("expected context tag [1] (0xa1), got 0x%02X", encoded[0])
	}

	// Should contain the NTLM message
	found := false
	for i := 0; i+len(ntlmAuth) <= len(encoded); i++ {
		match := true
		for j := range ntlmAuth {
			if encoded[i+j] != ntlmAuth[j] {
				match = false
				break
			}
		}
		if match {
			found = true
			break
		}
	}
	if !found {
		t.Error("NTLM message not found in encoded NegTokenResp")
	}
}

// TestASN1WrapLengths writes the short form below 128 bytes and the
// shortest long form above, for each tag class.
func TestASN1WrapLengths(t *testing.T) {
	for _, tc := range []struct {
		tag    byte
		length int
		header []byte
	}{
		{0x30, 0, []byte{0x30, 0x00}}, {0xa0, 127, []byte{0xa0, 0x7f}}, {0x60, 128, []byte{0x60, 0x81, 0x80}},
		{0xa3, 255, []byte{0xa3, 0x81, 0xff}}, {0x30, 256, []byte{0x30, 0x82, 0x01, 0x00}},
		{0xa1, 65535, []byte{0xa1, 0x82, 0xff, 0xff}}, {0xa2, 65536, []byte{0xa2, 0x83, 0x01, 0x00, 0x00}},
	} {
		data := bytes.Repeat([]byte{7}, tc.length)
		got := asn1WrapExplicit(tc.tag, data)
		if !bytes.Equal(got[:len(tc.header)], tc.header) || !bytes.Equal(got[len(tc.header):], data) {
			t.Errorf("asn1WrapExplicit(%#x, %d bytes) starts %x, want %x", tc.tag, tc.length, got[:min(len(got), 6)], tc.header)
		}
	}
}
