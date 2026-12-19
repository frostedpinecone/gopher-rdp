package cliprdr

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"log/slog"
	"slices"
	"testing"
)

// testLog records handler diagnostics for the in-memory channel tests.
var testLog = slog.Default()

// TestDecodePDU reads the message type, flags and declared payload.
func TestDecodePDU(t *testing.T) {
	// Build a PDU: type=0x0002, flags=0x0001, dataLen=4, payload=[0x0D,0x00,0x00,0x00]
	data := make([]byte, 12)
	binary.LittleEndian.PutUint16(data[0:2], 0x0002)
	binary.LittleEndian.PutUint16(data[2:4], 0x0001)
	binary.LittleEndian.PutUint32(data[4:8], 4)
	binary.LittleEndian.PutUint32(data[8:12], 13)

	msgType, msgFlags, payload, err := decodePDU(data)
	if err != nil {
		t.Fatalf("decodePDU: %v", err)
	}
	if msgType != CBFormatList {
		t.Errorf("msgType = 0x%04X, want 0x%04X", msgType, CBFormatList)
	}
	if msgFlags != CBResponseOK {
		t.Errorf("msgFlags = 0x%04X, want 0x%04X", msgFlags, CBResponseOK)
	}
	if len(payload) != 4 {
		t.Fatalf("payload len = %d, want 4", len(payload))
	}
	if binary.LittleEndian.Uint32(payload) != 13 {
		t.Errorf("payload value = %d, want 13", binary.LittleEndian.Uint32(payload))
	}
}

// TestDecodePDU_TooShort rejects incomplete headers.
func TestDecodePDU_TooShort(t *testing.T) {
	_, _, _, err := decodePDU([]byte{0, 1, 2})
	if err == nil {
		t.Error("expected error for short PDU")
	}
}

// TestDecodePDU_TruncatedPayload limits a reply to the bytes received.
func TestDecodePDU_TruncatedPayload(t *testing.T) {
	// Header says 100 bytes but only 4 present
	data := make([]byte, 12)
	binary.LittleEndian.PutUint16(data[0:2], CBFormatDataResponse)
	binary.LittleEndian.PutUint16(data[2:4], CBResponseOK)
	binary.LittleEndian.PutUint32(data[4:8], 100) // claimed 100 bytes
	binary.LittleEndian.PutUint32(data[8:12], 42)

	_, _, payload, err := decodePDU(data)
	if err != nil {
		t.Fatalf("decodePDU: %v", err)
	}
	// Should clamp to actual available data
	if len(payload) != 4 {
		t.Errorf("payload len = %d, want 4 (clamped)", len(payload))
	}
}

// TestClipboardPayloadLength checks unsigned lengths before index arithmetic.
func TestClipboardPayloadLength(t *testing.T) {
	data := encodePDU(CBFormatDataResponse, CBResponseOK, []byte{1, 2, 3, 4})
	for _, tt := range []struct {
		declared uint32
		want     []byte
	}{
		{2, []byte{1, 2}},
		{0xffffffff, []byte{1, 2, 3, 4}},
	} {
		binary.LittleEndian.PutUint32(data[4:8], tt.declared)
		_, _, payload, err := decodePDU(data)
		if err != nil || !bytes.Equal(payload, tt.want) {
			t.Fatalf("length %d got %v, err %v, want %v", tt.declared, payload, err, tt.want)
		}
	}
}

// TestEncodeDecodeCapsPDU checks version 2 long-name negotiation.
func TestEncodeDecodeCapsPDU(t *testing.T) {
	pdu := encodeCapsPDU(CBUseLongFormatNames)

	// Decode outer header
	msgType, _, payload, err := decodePDU(pdu)
	if err != nil {
		t.Fatalf("decodePDU: %v", err)
	}
	if msgType != CBClipCaps {
		t.Errorf("msgType = 0x%04X, want 0x%04X", msgType, CBClipCaps)
	}

	version, flags, err := decodeCapsPDU(payload)
	if err != nil {
		t.Fatalf("decodeCapsPDU: %v", err)
	}
	if version != CBCapsVersion2 {
		t.Errorf("version = %d, want %d", version, CBCapsVersion2)
	}
	if flags != CBUseLongFormatNames {
		t.Errorf("flags = 0x%08X, want 0x%08X", flags, CBUseLongFormatNames)
	}
}

// TestDecodeCapsPDU_TooShort requires a complete capability set.
func TestDecodeCapsPDU_TooShort(t *testing.T) {
	_, _, err := decodeCapsPDU([]byte{1, 2, 3})
	if err == nil {
		t.Error("expected error for short caps payload")
	}
}

// TestEncodeDecodeFormatListLong round-trips UTF-16 format names.
func TestEncodeDecodeFormatListLong(t *testing.T) {
	tests := []struct {
		name    string
		formats []FormatListEntry
	}{
		{
			"single standard format",
			[]FormatListEntry{{FormatID: CFUnicodeText}},
		},
		{
			"multiple formats",
			[]FormatListEntry{
				{FormatID: CFUnicodeText},
				{FormatID: 0xC000, FormatName: "HTML Format"},
			},
		},
		{
			"empty list",
			nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pdu := encodeFormatListLong(tt.formats)
			msgType, _, payload, err := decodePDU(pdu)
			if err != nil {
				t.Fatalf("decodePDU: %v", err)
			}
			if msgType != CBFormatList {
				t.Errorf("msgType = 0x%04X, want 0x%04X", msgType, CBFormatList)
			}
			got := decodeFormatListLong(payload)
			if len(got) != len(tt.formats) {
				t.Fatalf("got %d entries, want %d", len(got), len(tt.formats))
			}
			for i, f := range got {
				if f.FormatID != tt.formats[i].FormatID {
					t.Errorf("[%d] FormatID = %d, want %d", i, f.FormatID, tt.formats[i].FormatID)
				}
				if f.FormatName != tt.formats[i].FormatName {
					t.Errorf("[%d] FormatName = %q, want %q", i, f.FormatName, tt.formats[i].FormatName)
				}
			}
		})
	}
}

// TestEncodeDecodeFormatListShort checks fixed-size name records.
func TestEncodeDecodeFormatListShort(t *testing.T) {
	tests := []struct {
		name    string
		formats []FormatListEntry
	}{
		{
			"single standard format",
			[]FormatListEntry{{FormatID: CFUnicodeText}},
		},
		{
			"format with name",
			[]FormatListEntry{{FormatID: 0xC000, FormatName: "HTML"}},
		},
		{
			"empty list",
			nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pdu := encodeFormatListShort(tt.formats)
			msgType, _, payload, err := decodePDU(pdu)
			if err != nil {
				t.Fatalf("decodePDU: %v", err)
			}
			if msgType != CBFormatList {
				t.Errorf("msgType = 0x%04X, want 0x%04X", msgType, CBFormatList)
			}
			got := decodeFormatListShort(payload)
			if len(got) != len(tt.formats) {
				t.Fatalf("got %d entries, want %d", len(got), len(tt.formats))
			}
			for i, f := range got {
				if f.FormatID != tt.formats[i].FormatID {
					t.Errorf("[%d] FormatID = %d, want %d", i, f.FormatID, tt.formats[i].FormatID)
				}
				if f.FormatName != tt.formats[i].FormatName {
					t.Errorf("[%d] FormatName = %q, want %q", i, f.FormatName, tt.formats[i].FormatName)
				}
			}
			// Verify each entry is exactly 36 bytes
			if len(tt.formats) > 0 && len(payload) != shortFormatEntrySize*len(tt.formats) {
				t.Errorf("payload len = %d, want %d", len(payload), shortFormatEntrySize*len(tt.formats))
			}
		})
	}
}

// TestEncodeFormatDataRequest checks the requested format ID.
func TestEncodeFormatDataRequest(t *testing.T) {
	pdu := encodeFormatDataRequest(CFUnicodeText)
	if len(pdu) != 12 {
		t.Fatalf("len = %d, want 12", len(pdu))
	}
	msgType, _, payload, err := decodePDU(pdu)
	if err != nil {
		t.Fatalf("decodePDU: %v", err)
	}
	if msgType != CBFormatDataRequest {
		t.Errorf("msgType = 0x%04X, want 0x%04X", msgType, CBFormatDataRequest)
	}
	if len(payload) != 4 {
		t.Fatalf("payload len = %d, want 4", len(payload))
	}
	fmtID := binary.LittleEndian.Uint32(payload)
	if fmtID != CFUnicodeText {
		t.Errorf("formatID = %d, want %d", fmtID, CFUnicodeText)
	}
}

// TestEncodeFormatDataResponse distinguishes success from failure.
func TestEncodeFormatDataResponse(t *testing.T) {
	// Success with data
	data := []byte{0x41, 0x00, 0x00, 0x00} // "A" in UTF-16LE + null
	pdu := encodeFormatDataResponse(true, data)
	msgType, msgFlags, payload, err := decodePDU(pdu)
	if err != nil {
		t.Fatalf("decodePDU: %v", err)
	}
	if msgType != CBFormatDataResponse {
		t.Errorf("msgType = 0x%04X, want 0x%04X", msgType, CBFormatDataResponse)
	}
	if msgFlags != CBResponseOK {
		t.Errorf("flags = 0x%04X, want CBResponseOK", msgFlags)
	}
	if !bytes.Equal(payload, data) {
		t.Errorf("payload mismatch")
	}

	// Failure with no data
	pdu = encodeFormatDataResponse(false, nil)
	_, msgFlags, payload, err = decodePDU(pdu)
	if err != nil {
		t.Fatalf("decodePDU: %v", err)
	}
	if msgFlags != CBResponseFail {
		t.Errorf("flags = 0x%04X, want CBResponseFail", msgFlags)
	}
	if len(payload) != 0 {
		t.Errorf("payload len = %d, want 0", len(payload))
	}
}

// TestHandlerHandshake_WithLongFormatNames checks compact name records.
func TestHandlerHandshake_WithLongFormatNames(t *testing.T) {
	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}, testLog)

	// Text copied before Monitor Ready waits for its reply.
	if err := h.SetLocalClipboard("copied"); err != nil || len(sent) != 0 {
		t.Fatalf("before Monitor Ready sent %d PDUs, %v", len(sent), err)
	}

	// Simulate server sending CB_CLIP_CAPS with long format names
	capsPDU := encodeCapsPDU(CBUseLongFormatNames)
	h.ProcessPDU(capsPDU)

	if h.serverCaps != CBUseLongFormatNames {
		t.Errorf("serverCaps = 0x%08X, want 0x%08X", h.serverCaps, CBUseLongFormatNames)
	}

	// Simulate server sending CB_MONITOR_READY
	monitorReadyPDU := encodePDU(CBMonitorReady, 0, nil)
	h.ProcessPDU(monitorReadyPDU)

	if !h.ready {
		t.Error("handler should be ready after monitor ready")
	}
	if !h.useLongFormatNames {
		t.Error("should negotiate long format names when server supports it")
	}

	// Should have sent 2 PDUs: caps + format list
	if len(sent) != 2 {
		t.Fatalf("sent %d PDUs, want 2", len(sent))
	}

	// First should be CB_CLIP_CAPS
	msgType, _, _, err := decodePDU(sent[0])
	if err != nil {
		t.Fatalf("decodePDU[0]: %v", err)
	}
	if msgType != CBClipCaps {
		t.Errorf("sent[0] type = 0x%04X, want CBClipCaps", msgType)
	}

	// Second should be CB_FORMAT_LIST (long format) naming CF_UNICODETEXT
	msgType, _, payload, err := decodePDU(sent[1])
	if err != nil {
		t.Fatalf("decodePDU[1]: %v", err)
	}
	if msgType != CBFormatList {
		t.Errorf("sent[1] type = 0x%04X, want CBFormatList", msgType)
	}
	// Long format: formatId(4) + null(2) = 6 bytes
	if want := []byte{13, 0, 0, 0, 0, 0}; !bytes.Equal(payload, want) {
		t.Errorf("format list payload = %x, want %x (long format, text only)", payload, want)
	}
}

// TestHandlerHandshake_WithoutLongFormatNames checks legacy records.
func TestHandlerHandshake_WithoutLongFormatNames(t *testing.T) {
	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}, testLog)

	if err := h.SetLocalClipboard("copied"); err != nil {
		t.Fatal(err)
	}

	// Simulate server sending CB_CLIP_CAPS WITHOUT long format names
	capsPDU := encodeCapsPDU(0)
	h.ProcessPDU(capsPDU)

	// Simulate server sending CB_MONITOR_READY
	monitorReadyPDU := encodePDU(CBMonitorReady, 0, nil)
	h.ProcessPDU(monitorReadyPDU)

	if !h.ready {
		t.Error("handler should be ready after monitor ready")
	}
	if h.useLongFormatNames {
		t.Error("should NOT negotiate long format names when server doesn't support it")
	}

	// Should have sent 2 PDUs: caps + format list
	if len(sent) != 2 {
		t.Fatalf("sent %d PDUs, want 2", len(sent))
	}

	// First: CB_CLIP_CAPS
	msgType, _, _, err := decodePDU(sent[0])
	if err != nil {
		t.Fatalf("decodePDU[0]: %v", err)
	}
	if msgType != CBClipCaps {
		t.Errorf("sent[0] type = 0x%04X, want CBClipCaps", msgType)
	}

	// Second: CB_FORMAT_LIST (short format) naming CF_UNICODETEXT
	msgType, _, payload, err := decodePDU(sent[1])
	if err != nil {
		t.Fatalf("decodePDU[1]: %v", err)
	}
	if msgType != CBFormatList {
		t.Errorf("sent[1] type = 0x%04X, want CBFormatList", msgType)
	}
	// Short format: formatId(4) + formatName[32] = 36 bytes
	if len(payload) != 36 || payload[0] != 13 {
		t.Errorf("format list payload = %x, want 36 bytes naming format 13 (short format)", payload)
	}
}

// TestHandlerHandshake_NoCaps defaults to fixed-size format names.
func TestHandlerHandshake_NoCaps(t *testing.T) {
	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}, testLog)

	if err := h.SetLocalClipboard("copied"); err != nil {
		t.Fatal(err)
	}

	// Server sends only CB_MONITOR_READY (no CB_CLIP_CAPS at all)
	monitorReadyPDU := encodePDU(CBMonitorReady, 0, nil)
	h.ProcessPDU(monitorReadyPDU)

	if !h.ready {
		t.Error("handler should be ready after monitor ready")
	}
	if h.useLongFormatNames {
		t.Error("should NOT negotiate long format names when server sends no caps")
	}

	// Should have sent 2 PDUs: caps + format list (short format)
	if len(sent) != 2 {
		t.Fatalf("sent %d PDUs, want 2", len(sent))
	}

	msgType, _, _, err := decodePDU(sent[0])
	if err != nil {
		t.Fatalf("decodePDU[0]: %v", err)
	}
	if msgType != CBClipCaps {
		t.Errorf("sent[0] type = 0x%04X, want CBClipCaps", msgType)
	}

	msgType, _, payload, err := decodePDU(sent[1])
	if err != nil {
		t.Fatalf("decodePDU[1]: %v", err)
	}
	if msgType != CBFormatList {
		t.Errorf("sent[1] type = 0x%04X, want CBFormatList", msgType)
	}
	// Short format: one entry naming CF_UNICODETEXT
	if len(payload) != 36 || payload[0] != 13 {
		t.Errorf("format list payload = %x, want 36 bytes naming format 13 (short format)", payload)
	}
}

// TestHandlerFormatListCallback checks text detection and the reply.
func TestHandlerFormatListCallback(t *testing.T) {
	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}, testLog)

	var gotHasText bool
	var callbackCalled bool
	h.OnRemoteCopy(func(hasText, _ bool) {
		callbackCalled = true
		gotHasText = hasText
	})

	// Server sends format list with CF_UNICODETEXT (short format, since no caps negotiated)
	serverFormatList := encodeFormatListShort([]FormatListEntry{{FormatID: CFUnicodeText}})
	h.ProcessPDU(serverFormatList)

	if !callbackCalled {
		t.Error("onRemoteCopy callback was not called")
	}
	if !gotHasText {
		t.Error("hasText should be true")
	}

	// Should have sent a CB_FORMAT_LIST_RESPONSE
	if len(sent) != 1 {
		t.Fatalf("sent %d PDUs, want 1", len(sent))
	}
	msgType, msgFlags, _, err := decodePDU(sent[0])
	if err != nil {
		t.Fatalf("decodePDU: %v", err)
	}
	if msgType != CBFormatListResponse {
		t.Errorf("type = 0x%04X, want CBFormatListResponse", msgType)
	}
	if msgFlags != CBResponseOK {
		t.Errorf("flags = 0x%04X, want CBResponseOK", msgFlags)
	}
}

// TestHandlerFormatListCallback_NoText distinguishes ANSI from Unicode.
func TestHandlerFormatListCallback_NoText(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, testLog)

	var gotHasText, called bool
	h.OnRemoteCopy(func(hasText, _ bool) {
		called = true
		gotHasText = hasText
	})

	// Server sends format list without CF_UNICODETEXT (short format)
	serverFormatList := encodeFormatListShort([]FormatListEntry{{FormatID: 1}}) // CF_TEXT, not UNICODE
	h.ProcessPDU(serverFormatList)

	if !called {
		t.Fatal("missing format list callback")
	}
	if gotHasText {
		t.Error("hasText should be false when CF_UNICODETEXT not in list")
	}
}

// TestHandlerDataRequestResponse returns locally offered Unicode text.
func TestHandlerDataRequestResponse(t *testing.T) {
	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}, testLog)

	// Set local clipboard
	h.localText = "hello world"

	// Server requests CF_UNICODETEXT
	reqPDU := encodeFormatDataRequest(CFUnicodeText)
	h.ProcessPDU(reqPDU)

	if len(sent) != 1 {
		t.Fatalf("sent %d PDUs, want 1", len(sent))
	}

	msgType, msgFlags, payload, err := decodePDU(sent[0])
	if err != nil {
		t.Fatalf("decodePDU: %v", err)
	}
	if msgType != CBFormatDataResponse {
		t.Errorf("type = 0x%04X, want CBFormatDataResponse", msgType)
	}
	if msgFlags != CBResponseOK {
		t.Errorf("flags = 0x%04X, want CBResponseOK", msgFlags)
	}

	// Decode the text from the response
	text := textFromWire(payload)
	if text != "hello world" {
		t.Errorf("text = %q, want %q", text, "hello world")
	}
}

// TestHandlerDataRequestResponse_Empty rejects missing local data.
func TestHandlerDataRequestResponse_Empty(t *testing.T) {
	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}, testLog)

	// No local text set — request should fail
	reqPDU := encodeFormatDataRequest(CFUnicodeText)
	h.ProcessPDU(reqPDU)

	if len(sent) != 1 {
		t.Fatalf("sent %d PDUs, want 1", len(sent))
	}
	_, msgFlags, _, _ := decodePDU(sent[0])
	if msgFlags != CBResponseFail {
		t.Errorf("flags = 0x%04X, want CBResponseFail", msgFlags)
	}
}

// TestHandlerTextDataCallback delivers the decoded Unicode text that
// answers a request, and drops a response that answers none.
func TestHandlerTextDataCallback(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, testLog)

	var got []string
	h.OnTextData(func(text string) {
		got = append(got, text)
	})

	if err := h.RequestRemoteText(); err != nil {
		t.Fatal(err)
	}
	h.ProcessPDU(encodeFormatDataResponse(true, textToWire("Hello")))
	h.ProcessPDU(encodeFormatDataResponse(true, textToWire("unasked")))

	if !slices.Equal(got, []string{"Hello"}) {
		t.Errorf("delivered %q, want only the requested %q", got, "Hello")
	}
}

// TestHandlerSetLocalClipboard announces newly copied text after Monitor
// Ready, naming only text, even when an image was copied before it.
func TestHandlerSetLocalClipboard(t *testing.T) {
	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		sent = append(sent, slices.Clone(data))
		return nil
	}, testLog)
	h.ProcessPDU(encodePDU(CBMonitorReady, 0, nil))
	if err := h.SetLocalImage(createTestPNG(t, 2, 2)); err != nil {
		t.Fatal(err)
	}
	sent = nil
	if err := h.SetLocalClipboard("test"); err != nil {
		t.Fatalf("SetLocalClipboard: %v", err)
	}
	if h.localText != "test" || h.localImage != nil {
		t.Errorf("local clipboard = %q and %d image bytes, want only the text", h.localText, len(h.localImage))
	}
	if len(sent) != 1 {
		t.Fatalf("sent %d PDUs, want 1", len(sent))
	}
	msgType, _, payload, _ := decodePDU(sent[0])
	if formats := decodeFormatListShort(payload); msgType != CBFormatList || len(formats) != 1 || formats[0].FormatID != CFUnicodeText {
		t.Errorf("sent type 0x%04X naming %+v, want a format list naming only CF_UNICODETEXT", msgType, formats)
	}
}

// TestHandlerRequestRemoteText tracks the outgoing Unicode request.
func TestHandlerRequestRemoteText(t *testing.T) {
	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}, testLog)

	if err := h.RequestRemoteText(); err != nil {
		t.Fatalf("RequestRemoteText: %v", err)
	}

	if h.pendingFormat != CFUnicodeText {
		t.Errorf("pendingFormat = %d, want %d", h.pendingFormat, CFUnicodeText)
	}

	if len(sent) != 1 {
		t.Fatalf("sent %d PDUs, want 1", len(sent))
	}
	msgType, _, payload, _ := decodePDU(sent[0])
	if msgType != CBFormatDataRequest {
		t.Errorf("type = 0x%04X, want CBFormatDataRequest", msgType)
	}
	fmtID := binary.LittleEndian.Uint32(payload)
	if fmtID != CFUnicodeText {
		t.Errorf("formatID = %d, want %d", fmtID, CFUnicodeText)
	}
}

// TestCapabilityConstants checks the two high capability bits.
func TestCapabilityConstants(t *testing.T) {
	// Verify constants match MS-RDPECLIP spec
	if CBCanLockClipData != 0x00000010 {
		t.Errorf("CBCanLockClipData = 0x%08X, want 0x00000010", CBCanLockClipData)
	}
	if CBHugeFileSupportEnabled != 0x00000020 {
		t.Errorf("CBHugeFileSupportEnabled = 0x%08X, want 0x00000020", CBHugeFileSupportEnabled)
	}
}

// --- SetEnabled toggle tests ---

// TestSetEnabled_DefaultEnabled starts with clipboard sharing enabled.
func TestSetEnabled_DefaultEnabled(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, testLog)
	if !h.Enabled() {
		t.Error("new handler should be enabled by default")
	}
}

// TestSetEnabled_SuppressesCallbacks mutes remote copy events.
func TestSetEnabled_SuppressesCallbacks(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, testLog)

	var callbackCalled bool
	h.OnRemoteCopy(func(bool, bool) {
		callbackCalled = true
	})

	h.SetEnabled(false)

	// Server sends format list — should be ACKed but callback suppressed
	serverFormatList := encodeFormatListShort([]FormatListEntry{{FormatID: CFUnicodeText}})
	h.ProcessPDU(serverFormatList)

	if callbackCalled {
		t.Error("callback should not fire when disabled")
	}
}

// TestSetEnabled_RejectsDataRequests refuses reads while disabled.
func TestSetEnabled_RejectsDataRequests(t *testing.T) {
	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}, testLog)

	h.localText = "hello"
	h.SetEnabled(false)

	// Server requests CF_UNICODETEXT — should get CBResponseFail
	reqPDU := encodeFormatDataRequest(CFUnicodeText)
	h.ProcessPDU(reqPDU)

	if len(sent) != 1 {
		t.Fatalf("sent %d PDUs, want 1", len(sent))
	}
	_, msgFlags, _, _ := decodePDU(sent[0])
	if msgFlags != CBResponseFail {
		t.Errorf("flags = 0x%04X, want CBResponseFail when disabled", msgFlags)
	}
}

// TestSetEnabled_NoopOutboundWhenDisabled sends no updates or requests.
func TestSetEnabled_NoopOutboundWhenDisabled(t *testing.T) {
	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}, testLog)

	h.SetEnabled(false)

	if err := h.SetLocalClipboard("test"); err != nil {
		t.Fatalf("SetLocalClipboard: %v", err)
	}
	if err := h.RequestRemoteText(); err != nil {
		t.Fatalf("RequestRemoteText: %v", err)
	}
	if err := h.SetLocalImage([]byte{1, 2, 3}); err != nil {
		t.Fatalf("SetLocalImage: %v", err)
	}
	if err := h.RequestRemoteImage(); err != nil {
		t.Fatalf("RequestRemoteImage: %v", err)
	}

	if len(sent) != 0 {
		t.Errorf("sent %d PDUs, want 0 when disabled", len(sent))
	}
}

// TestSetEnabled_ReEnableSendsFormatList renews the offer on resume.
func TestSetEnabled_ReEnableSendsFormatList(t *testing.T) {
	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}, testLog)
	h.ready = true
	h.SetEnabled(false)
	sent = nil // clear

	h.SetEnabled(true)

	if len(sent) != 1 {
		t.Fatalf("sent %d PDUs, want 1 (re-announce)", len(sent))
	}
	msgType, _, _, _ := decodePDU(sent[0])
	if msgType != CBFormatList {
		t.Errorf("type = 0x%04X, want CBFormatList", msgType)
	}
}

// --- CF_DIB bitmap tests ---

// TestHandlerFormatListCallback_WithImage reports both formats.
func TestHandlerFormatListCallback_WithImage(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, testLog)

	var gotHasText, gotHasImage bool
	h.OnRemoteCopy(func(hasText, hasImage bool) {
		gotHasText = hasText
		gotHasImage = hasImage
	})

	serverFormatList := encodeFormatListShort([]FormatListEntry{
		{FormatID: CFUnicodeText},
		{FormatID: CFDIB},
	})
	h.ProcessPDU(serverFormatList)

	if !gotHasText {
		t.Error("hasText should be true")
	}
	if !gotHasImage {
		t.Error("hasImage should be true")
	}
}

// TestHandlerRequestRemoteImage tracks the outgoing DIB request.
func TestHandlerRequestRemoteImage(t *testing.T) {
	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}, testLog)

	if err := h.RequestRemoteImage(); err != nil {
		t.Fatalf("RequestRemoteImage: %v", err)
	}

	if h.pendingFormat != CFDIB {
		t.Errorf("pendingFormat = %d, want %d", h.pendingFormat, CFDIB)
	}

	if len(sent) != 1 {
		t.Fatalf("sent %d PDUs, want 1", len(sent))
	}
	msgType, _, payload, _ := decodePDU(sent[0])
	if msgType != CBFormatDataRequest {
		t.Errorf("type = 0x%04X, want CBFormatDataRequest", msgType)
	}
	fmtID := binary.LittleEndian.Uint32(payload)
	if fmtID != CFDIB {
		t.Errorf("formatID = %d, want %d", fmtID, CFDIB)
	}
}

// TestHandlerImageDataCallback delivers an incoming bitmap as PNG.
func TestHandlerImageDataCallback(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, testLog)
	if err := h.RequestRemoteImage(); err != nil {
		t.Fatal(err)
	}

	// Create a minimal valid 1x1 24-bit DIB
	dib := make([]byte, bihSize+4) // 1px row padded to 4 bytes
	binary.LittleEndian.PutUint32(dib[0:4], bihSize)
	binary.LittleEndian.PutUint32(dib[4:8], 1)    // width
	binary.LittleEndian.PutUint32(dib[8:12], 1)   // height (bottom-up)
	binary.LittleEndian.PutUint16(dib[12:14], 1)  // planes
	binary.LittleEndian.PutUint16(dib[14:16], 24) // bpp
	dib[bihSize] = 0xFF                           // B
	dib[bihSize+1] = 0x00                         // G
	dib[bihSize+2] = 0x00                         // R

	var gotPNG []byte
	h.OnImageData(func(pngData []byte) {
		gotPNG = pngData
	})

	respPDU := encodeFormatDataResponse(true, dib)
	h.ProcessPDU(respPDU)

	if gotPNG == nil {
		t.Fatal("onImageData callback was not called")
	}
	// Verify it's valid PNG (starts with PNG magic)
	if len(gotPNG) < 8 || string(gotPNG[1:4]) != "PNG" {
		t.Error("received data is not valid PNG")
	}
}

// TestHandlerDataRequestResponse_DIB returns a DIB for a local PNG.
func TestHandlerDataRequestResponse_DIB(t *testing.T) {
	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}, testLog)

	// Create a small valid PNG for local image
	png := createTestPNG(t, 2, 2)
	h.localImage = png

	// Server requests CF_DIB
	reqPDU := encodeFormatDataRequest(CFDIB)
	h.ProcessPDU(reqPDU)

	if len(sent) != 1 {
		t.Fatalf("sent %d PDUs, want 1", len(sent))
	}

	msgType, msgFlags, payload, err := decodePDU(sent[0])
	if err != nil {
		t.Fatalf("decodePDU: %v", err)
	}
	if msgType != CBFormatDataResponse {
		t.Errorf("type = 0x%04X, want CBFormatDataResponse", msgType)
	}
	if msgFlags != CBResponseOK {
		t.Errorf("flags = 0x%04X, want CBResponseOK", msgFlags)
	}

	// Verify the DIB header
	if len(payload) < bihSize {
		t.Fatalf("payload too short: %d bytes", len(payload))
	}
	biSize := binary.LittleEndian.Uint32(payload[0:4])
	if biSize != bihSize {
		t.Errorf("biSize = %d, want %d", biSize, bihSize)
	}
	w := binary.LittleEndian.Uint32(payload[4:8])
	h2 := binary.LittleEndian.Uint32(payload[8:12])
	if w != 2 || h2 != 2 {
		t.Errorf("DIB dimensions = %dx%d, want 2x2", w, h2)
	}
}

// createTestPNG creates a minimal PNG image of the given dimensions.
func createTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetNRGBA(x, y, color.NRGBA{R: 255, G: 0, B: 0, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}
