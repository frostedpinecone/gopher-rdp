package fastpath

import (
	"bytes"
	"errors"
	"testing"
)

// TestAppendInputEvents checks the wire encoding of every fast-path
// input event, including the MS-RDPBCGR 4.7 mouse move vector and
// five-bit flag masking.
func TestAppendInputEvents(t *testing.T) {
	// MS-RDPBCGR 4.7 decrypted TS_FP_POINTER_EVENT: move to (683, 367).
	if got, want := AppendMouseEvent(nil, 0x0800, 683, 367), []byte{0x20, 0x00, 0x08, 0xab, 0x02, 0x6f, 0x01}; !bytes.Equal(got, want) {
		t.Errorf("AppendMouseEvent = %x, want %x", got, want)
	}
	if got, want := AppendMouseXEvent(nil, 0x8002, 10, 20), []byte{0x40, 0x02, 0x80, 0x0a, 0x00, 0x14, 0x00}; !bytes.Equal(got, want) {
		t.Errorf("AppendMouseXEvent = %x, want %x", got, want)
	}
	// High flag bits above 0x1F must not corrupt the 3-bit eventCode.
	if got, want := AppendScancodeEvent(nil, 0x1e, InputKbdRelease|InputKbdExtended|0xE0), []byte{0x03, 0x1e}; !bytes.Equal(got, want) {
		t.Errorf("AppendScancodeEvent = %x, want %x", got, want)
	}
	if got, want := AppendScancodeEvent(nil, 0x1d, InputKbdExtended1), []byte{0x04, 0x1d}; !bytes.Equal(got, want) {
		t.Errorf("AppendScancodeEvent extended1 = %x, want %x", got, want)
	}
	if got, want := AppendUnicodeEvent(nil, 0x20ac, InputKbdRelease|0xE0), []byte{0x81, 0xac, 0x20}; !bytes.Equal(got, want) {
		t.Errorf("AppendUnicodeEvent = %x, want %x", got, want)
	}
	if got, want := AppendUnicodeEvent(nil, 0x0041, 0), []byte{0x80, 0x41, 0x00}; !bytes.Equal(got, want) {
		t.Errorf("AppendUnicodeEvent down = %x, want %x", got, want)
	}
	if got, want := AppendSyncEvent(nil, 0x0F|0xE0), []byte{0x6F}; !bytes.Equal(got, want) {
		t.Errorf("AppendSyncEvent = %x, want %x", got, want)
	}
}

// TestAppendInputPDU checks header bit packing, inline vs explicit
// event counts, 1-byte vs 2-byte lengths, encryption layout and errors.
func TestAppendInputPDU(t *testing.T) {
	// 1 event, unencrypted, 1-byte length (matches MS-RDPBCGR 4.7 body).
	mouse := AppendMouseEvent(nil, 0x0800, 683, 367)
	out, sigOff, err := AppendInputPDU(nil, 1, mouse, false)
	if err != nil {
		t.Fatalf("AppendInputPDU(1, plain): %v", err)
	}
	wantPlain := append([]byte{0x04, 0x09}, mouse...)
	if !bytes.Equal(out, wantPlain) || sigOff != 2 {
		t.Errorf("1 event plain = %x (sigOff=%d), want %x (sigOff=2)", out, sigOff, wantPlain)
	}

	// 1 event, encrypted, 1-byte length (17 bytes = 0x11, sigOff=2).
	out, sigOff, err = AppendInputPDU(nil, 1, mouse, true)
	if err != nil {
		t.Fatalf("AppendInputPDU(1, enc): %v", err)
	}
	wantEnc := append([]byte{0x84, 0x11, 0, 0, 0, 0, 0, 0, 0, 0}, mouse...)
	if !bytes.Equal(out, wantEnc) || sigOff != 2 {
		t.Errorf("1 event enc = %x (sigOff=%d), want %x (sigOff=2)", out, sigOff, wantEnc)
	}

	// Non-empty dst prefix: sigOff indexes into out.
	prefix := []byte{0xAA, 0xBB, 0xCC}
	out, sigOff, err = AppendInputPDU(prefix, 1, mouse, true)
	if err != nil {
		t.Fatalf("AppendInputPDU(prefix): %v", err)
	}
	if !bytes.Equal(out[:3], prefix) || sigOff != 5 || !bytes.Equal(out[3:], wantEnc) {
		t.Errorf("prefixed out=%x sigOff=%d, want prefix+enc sigOff=5", out, sigOff)
	}

	// 15 events: still fits inline in bits 2-5 of fpInputHeader.
	ev15 := bytes.Repeat([]byte{0x60}, 15)
	out, sigOff, err = AppendInputPDU(nil, 15, ev15, false)
	if err != nil {
		t.Fatalf("AppendInputPDU(15): %v", err)
	}
	if out[0] != 0x3C || out[1] != 17 || sigOff != 2 || !bytes.Equal(out[2:], ev15) {
		t.Errorf("15 events: hdr=%#02x len=%d sigOff=%d", out[0], out[1], sigOff)
	}

	// 16 events: fpInputHeader numEvents=0 and explicit numEvents byte.
	ev16 := bytes.Repeat([]byte{0x60}, 16)
	out, sigOff, err = AppendInputPDU(nil, 16, ev16, true)
	if err != nil {
		t.Fatalf("AppendInputPDU(16, enc): %v", err)
	}
	// Total = 1(hdr) + 1(len) + 8(sig) + 1(numEvents) + 16(events) = 27.
	if len(out) != 27 || out[0] != 0x80 || out[1] != 27 || sigOff != 2 || out[10] != 16 || !bytes.Equal(out[11:], ev16) {
		t.Errorf("16 events enc: len=%d hdr=%#02x l1=%d sigOff=%d count=%d", len(out), out[0], out[1], sigOff, out[10])
	}

	// Exact 1-byte length boundary: 125 event bytes + 2 header bytes = 127.
	ev125 := make([]byte, 125)
	out, sigOff, err = AppendInputPDU(nil, 1, ev125, false)
	if err != nil {
		t.Fatalf("AppendInputPDU(len=127): %v", err)
	}
	if len(out) != 127 || out[0] != 0x04 || out[1] != 0x7F || sigOff != 2 {
		t.Errorf("len=127: got len=%d hdr=%#02x l1=%#02x sigOff=%d", len(out), out[0], out[1], sigOff)
	}

	// One past 1-byte boundary: 126 event bytes -> 2-byte length = 129.
	ev126 := make([]byte, 126)
	out, sigOff, err = AppendInputPDU(nil, 1, ev126, false)
	if err != nil {
		t.Fatalf("AppendInputPDU(len=129): %v", err)
	}
	if len(out) != 129 || out[0] != 0x04 || out[1] != 0x80 || out[2] != 0x81 || sigOff != 3 {
		t.Errorf("len=129: got len=%d hdr=%#02x l1=%#02x l2=%#02x sigOff=%d", len(out), out[0], out[1], out[2], sigOff)
	}

	// Exact MaxInputPDUSize (16383): 3 header + 1 numEvents + 16379 events.
	evMax := make([]byte, MaxInputPDUSize-4)
	out, sigOff, err = AppendInputPDU(nil, MaxInputEvents, evMax, false)
	if err != nil {
		t.Fatalf("AppendInputPDU(max): %v", err)
	}
	if len(out) != MaxInputPDUSize || out[0] != 0x00 || out[1] != 0xBF || out[2] != 0xFF || out[3] != 255 || sigOff != 3 {
		t.Errorf("max PDU: len=%d hdr=%#02x l1=%#02x l2=%#02x count=%d sigOff=%d", len(out), out[0], out[1], out[2], out[3], sigOff)
	}

	// Invalid inputs.
	for _, tc := range []struct {
		name      string
		numEvents int
		events    []byte
		encrypted bool
		wantErr   error
	}{
		{"zero events", 0, []byte{0x60}, false, errInvalidInputCount},
		{"negative events", -1, []byte{0x60}, false, errInvalidInputCount},
		{"too many events", 256, []byte{0x60}, false, errInvalidInputCount},
		{"empty body", 1, nil, false, errEmptyInputEvents},
		{"one past max plain", 255, make([]byte, MaxInputPDUSize-3), false, errInputPDUTooLarge},
		{"one past max enc", 1, make([]byte, MaxInputPDUSize-10), true, errInputPDUTooLarge},
		{"huge body", 1, make([]byte, MaxInputPDUSize+1), false, errInputPDUTooLarge},
	} {
		if _, _, err := AppendInputPDU(nil, tc.numEvents, tc.events, tc.encrypted); !errors.Is(err, tc.wantErr) {
			t.Errorf("%s: got err %v, want %v", tc.name, err, tc.wantErr)
		}
	}
}
