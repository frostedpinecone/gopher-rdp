package fastpath

import (
	"encoding/binary"
	"errors"
	"slices"
)

// Fast-path input header flags (MS-RDPBCGR 2.2.8.1.2).
const (
	// InputActionFastPath marks a Fast-Path Input Event PDU (bits 0-1).
	InputActionFastPath byte = 0x00
	// InputFlagSecureChecksum marks a salted MAC (bit 6).
	InputFlagSecureChecksum byte = 0x40
	// InputFlagEncrypted marks Standard RDP Security encryption (bit 7).
	InputFlagEncrypted byte = 0x80
)

// Fast-path input event codes (bits 5-7 of eventHeader,
// MS-RDPBCGR 2.2.8.1.2.2).
const (
	// InputEventScancode is FASTPATH_INPUT_EVENT_SCANCODE.
	InputEventScancode byte = 0x00
	// InputEventMouse is FASTPATH_INPUT_EVENT_MOUSE.
	InputEventMouse byte = 0x01
	// InputEventMouseX is FASTPATH_INPUT_EVENT_MOUSEX.
	InputEventMouseX byte = 0x02
	// InputEventSync is FASTPATH_INPUT_EVENT_SYNC.
	InputEventSync byte = 0x03
	// InputEventUnicode is FASTPATH_INPUT_EVENT_UNICODE.
	InputEventUnicode byte = 0x04
)

// Fast-path keyboard event flags (bits 0-4 of eventHeader,
// MS-RDPBCGR 2.2.8.1.2.2.1).
const (
	// InputKbdRelease is FASTPATH_INPUT_KBDFLAGS_RELEASE.
	InputKbdRelease byte = 0x01
	// InputKbdExtended is FASTPATH_INPUT_KBDFLAGS_EXTENDED.
	InputKbdExtended byte = 0x02
	// InputKbdExtended1 is FASTPATH_INPUT_KBDFLAGS_EXTENDED1.
	InputKbdExtended1 byte = 0x04
)

// Encoded fast-path input event sizes and PDU limits.
const (
	// ScancodeEventSize is the wire size of TS_FP_KEYBOARD_EVENT.
	ScancodeEventSize = 2
	// UnicodeEventSize is the wire size of TS_FP_UNICODE_KEYBOARD_EVENT.
	UnicodeEventSize = 3
	// MouseEventSize is the wire size of TS_FP_POINTER_EVENT.
	MouseEventSize = 7
	// MouseXEventSize is the wire size of TS_FP_POINTERX_EVENT.
	MouseXEventSize = 7
	// SyncEventSize is the wire size of TS_FP_SYNC_EVENT.
	SyncEventSize = 1
	// MaxInputEvents is the largest event count in one TS_FP_INPUT_PDU.
	MaxInputEvents = 255
	// MaxInputPDUSize is the largest 15-bit length of a fast-path PDU.
	MaxInputPDUSize = 16383
	// InputSignatureSize is the length of dataSignature when encrypted.
	InputSignatureSize = 8
	// maxInlineEvents is the largest event count held in fpInputHeader.
	maxInlineEvents = 15
	// maxOneBytePDULen is the largest PDU length using a one-byte length.
	maxOneBytePDULen = 127
)

// errInvalidInputCount reports an event count outside 1..255.
var errInvalidInputCount = errors.New("fast-path input event count out of range")

// errEmptyInputEvents reports an input PDU with no event bytes.
var errEmptyInputEvents = errors.New("fast-path input events empty")

// errInputPDUTooLarge reports a fast-path input PDU larger than 16383 bytes.
var errInputPDUTooLarge = errors.New("fast-path input PDU exceeds 16383 bytes")

// AppendScancodeEvent appends a TS_FP_KEYBOARD_EVENT (2 bytes) to dst.
func AppendScancodeEvent(dst []byte, keyCode, flags byte) []byte {
	header := (InputEventScancode << 5) | (flags & 0x1F)
	return append(dst, header, keyCode)
}

// AppendUnicodeEvent appends a TS_FP_UNICODE_KEYBOARD_EVENT (3 bytes) to dst.
func AppendUnicodeEvent(dst []byte, codepoint uint16, flags byte) []byte {
	header := (InputEventUnicode << 5) | (flags & 0x1F)
	dst = append(dst, header)
	return binary.LittleEndian.AppendUint16(dst, codepoint)
}

// AppendMouseEvent appends a TS_FP_POINTER_EVENT (7 bytes) to dst.
func AppendMouseEvent(dst []byte, pointerFlags, x, y uint16) []byte {
	dst = append(dst, InputEventMouse<<5)
	dst = binary.LittleEndian.AppendUint16(dst, pointerFlags)
	dst = binary.LittleEndian.AppendUint16(dst, x)
	return binary.LittleEndian.AppendUint16(dst, y)
}

// AppendMouseXEvent appends a TS_FP_POINTERX_EVENT (7 bytes) to dst.
func AppendMouseXEvent(dst []byte, pointerFlags, x, y uint16) []byte {
	dst = append(dst, InputEventMouseX<<5)
	dst = binary.LittleEndian.AppendUint16(dst, pointerFlags)
	dst = binary.LittleEndian.AppendUint16(dst, x)
	return binary.LittleEndian.AppendUint16(dst, y)
}

// AppendSyncEvent appends a TS_FP_SYNC_EVENT (1 byte) to dst.
func AppendSyncEvent(dst []byte, toggleFlags byte) []byte {
	return append(dst, (InputEventSync<<5)|(toggleFlags&0x1F))
}

// AppendInputPDU appends a TS_FP_INPUT_PDU (MS-RDPBCGR 2.2.8.1.2) carrying
// numEvents encoded events to dst. When encrypted is true, it sets
// [InputFlagEncrypted] and reserves an 8-byte zeroed dataSignature before the
// optional numEvents byte and event payload; sigOff is the index in out where
// dataSignature (or the body when unencrypted) starts.
func AppendInputPDU(dst []byte, numEvents int, events []byte, encrypted bool) (out []byte, sigOff int, err error) {
	if numEvents < 1 || numEvents > MaxInputEvents {
		return nil, 0, errInvalidInputCount
	}
	if len(events) == 0 {
		return nil, 0, errEmptyInputEvents
	}
	if len(events) > MaxInputPDUSize {
		return nil, 0, errInputPDUTooLarge
	}

	hdr := InputActionFastPath
	extraCount := 0
	if numEvents <= maxInlineEvents {
		hdr |= byte(numEvents) << 2
	} else {
		extraCount = 1
	}

	sigLen := 0
	if encrypted {
		hdr |= InputFlagEncrypted
		sigLen = InputSignatureSize
	}

	afterLen := sigLen + extraCount + len(events)
	total := 2 + afterLen
	twoByteLen := total > maxOneBytePDULen
	if twoByteLen {
		total = 3 + afterLen
	}
	if total < 0 || total > MaxInputPDUSize {
		return nil, 0, errInputPDUTooLarge
	}

	dst = slices.Grow(dst, total)
	dst = append(dst, hdr)
	if twoByteLen {
		dst = binary.BigEndian.AppendUint16(dst, 0x8000|uint16(total))
	} else {
		dst = append(dst, byte(total))
	}
	sigOff = len(dst)
	if encrypted {
		dst = append(dst, 0, 0, 0, 0, 0, 0, 0, 0)
	}
	if extraCount == 1 {
		dst = append(dst, byte(numEvents))
	}
	dst = append(dst, events...)
	return dst, sigOff, nil
}
