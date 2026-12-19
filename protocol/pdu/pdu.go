// Package pdu implements RDP Share Control framing (MS-RDPBCGR 2.2.8.1).
package pdu

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"math"
	"slices"

	"github.com/frostedpinecone/gopher-rdp/util"
)

// Share Control PDU types (low 4 bits of pduType field)
const (
	TypeDemandActive  uint16 = 0x0011 // type=1, version=0x0010
	TypeConfirmActive uint16 = 0x0013 // type=3, version=0x0010
	TypeDeactivateAll uint16 = 0x0016 // type=6, version=0x0010
	TypeData          uint16 = 0x0017 // type=7, version=0x0010
)

// Share Data PDU pduType2 values (inner PDU type within TypeData)
const (
	PDUType2Update              uint8 = 2
	PDUType2Control             uint8 = 20
	PDUType2Pointer             uint8 = 27
	PDUType2Input               uint8 = 28
	PDUType2Synchronize         uint8 = 31
	PDUType2FontList            uint8 = 39
	PDUType2FontMap             uint8 = 40
	PDUType2RefreshRect         uint8 = 33
	PDUType2SuppressOutput      uint8 = 35
	PDUType2SetErrorInfo        uint8 = 47
	PDUType2SaveSessionInfo     uint8 = 38 // 0x26
	PDUType2AutoReconnectStatus uint8 = 50 // 0x32
	PDUType2FrameAcknowledge    uint8 = 56 // 0x38
)

// errorInfoNames maps known disconnect codes to their diagnostic names.
var errorInfoNames = map[uint32]string{
	0x00000000: "ERRINFO_NONE",
	0x00000001: "ERRINFO_RPC_INITIATED_DISCONNECT",
	0x00000002: "ERRINFO_RPC_INITIATED_LOGOFF",
	0x00000003: "ERRINFO_IDLE_TIMEOUT",
	0x00000004: "ERRINFO_LOGON_TIMER_EXPIRED",
	0x00000005: "ERRINFO_DISCONNECTED_BY_OTHER_CONNECTION",
	0x00000006: "ERRINFO_OUT_OF_MEMORY",
	0x00000007: "ERRINFO_SERVER_DENIED_CONNECTION",
	0x00000009: "ERRINFO_SERVER_INSUFFICIENT_PRIVILEGES",
	0x0000000A: "ERRINFO_SERVER_FRESH_CREDENTIALS_REQUIRED",
	0x0000000B: "ERRINFO_RPC_INITIATED_DISCONNECT_BY_USER",
	0x0000000C: "ERRINFO_LOGOFF_BY_USER",
	0x0000000F: "ERRINFO_CLOSE_STACK_ON_DRIVER_NOT_READY",
	0x00000010: "ERRINFO_SERVER_DWM_CRASH",
	0x00000011: "ERRINFO_CLOSE_STACK_ON_DRIVER_FAILURE",
	0x00000012: "ERRINFO_CLOSE_STACK_ON_DRIVER_IFACE_FAILURE",
	0x000010C9: "ERRINFO_UNKNOWNPDUTYPE2",
	0x000010CA: "ERRINFO_UNKNOWNPDUTYPE",
	0x000010CB: "ERRINFO_DATAPDUSEQUENCE",
	0x000010E5: "ERRINFO_CONFIRMACTIVEPDUTOOSHORT",
	0x0000112C: "ERRINFO_BAD_FRAME_ACK_DATA",
	0x00001133: "ERRINFO_VCDECODINGERROR",
	0x00001191: "ERRINFO_UPDATESESSIONKEYFAILED",
	0x00001192: "ERRINFO_DECRYPTFAILED",
	0x00001193: "ERRINFO_ENCRYPTFAILED",
}

// ErrorInfoName returns the diagnostic name for an error info code.
func ErrorInfoName(code uint32) string {
	if name, ok := errorInfoNames[code]; ok {
		return name
	}
	return "ERRINFO_UNKNOWN"
}

// StreamLow selects the low-priority stream for Share Data PDUs.
const StreamLow uint8 = 1

// Update types (updateType field in TS_UPDATE_PDU)
const (
	UpdateOrders      uint16 = 0x0000
	UpdateBitmap      uint16 = 0x0001
	UpdatePalette     uint16 = 0x0002
	UpdateSynchronize uint16 = 0x0003
)

// TS_BITMAP_DATA flags
const (
	BitmapCompression      uint16 = 0x0001
	NoBitmapCompressionHdr uint16 = 0x0400
)

// Slow-path input event types
const (
	InputSynchronize uint16 = 0x0000
	InputScancode    uint16 = 0x0004
	InputUnicode     uint16 = 0x0005
	InputMouse       uint16 = 0x8001
	InputMouseX      uint16 = 0x8002
)

// Keyboard flags
const (
	KbdFlagsExtended  uint16 = 0x0100
	KbdFlagsExtended1 uint16 = 0x0200 // the 0xE1 prefix, used only by Pause
	KbdFlagsRelease   uint16 = 0x8000
)

// Mouse pointer flags (TS_POINTER_EVENT, InputMouse 0x8001)
const (
	PtrFlagsWheel         uint16 = 0x0200 // Vertical wheel rotation
	PtrFlagsHWheel        uint16 = 0x0400 // Horizontal wheel rotation
	PtrFlagsWheelNegative uint16 = 0x0100 // Negative rotation (down/left)
	PtrFlagsMove          uint16 = 0x0800
	PtrFlagsButton1       uint16 = 0x1000
	PtrFlagsButton2       uint16 = 0x2000
	PtrFlagsButton3       uint16 = 0x4000
	PtrFlagsDown          uint16 = 0x8000
)

// Extended mouse pointer flags (TS_POINTERX_EVENT, InputMouseX 0x8002)
// Only for X1/X2 (back/forward) buttons — NOT wheel.
const (
	PtrXFlagsButton1 uint16 = 0x0001 // X1 button (back)
	PtrXFlagsButton2 uint16 = 0x0002 // X2 button (forward)
	PtrXFlagsDown    uint16 = 0x8000 // Button press (without = release)
)

// Control PDU actions
const (
	ControlRequestControl uint16 = 0x0001
	ControlGrantedControl uint16 = 0x0002
	ControlCooperate      uint16 = 0x0004
)

// ShareControlHeader starts each Share Control PDU with six bytes.
type ShareControlHeader struct {
	TotalLength uint16 // total PDU size including this header
	PDUType     uint16 // low 4 bits = type, bits 4-15 = version (0x0010)
	PDUSource   uint16 // sender's MCS channel ID
}

// DemandActive represents the server's Demand Active PDU payload
// (after the Share Control Header).
type DemandActive struct {
	ShareID             uint32
	SourceDescriptorLen uint16
	CombinedCapsLen     uint16
	SourceDescriptor    []byte
	NumberCapabilities  uint16
	Pad2Octets          uint16
	CapabilitySets      []byte // raw concatenated capability sets
	SessionID           uint32
}

// ConfirmActive represents the client's Confirm Active PDU.
type ConfirmActive struct {
	ShareID             uint32
	SourceDescriptorLen uint16
	CombinedCapsLen     uint16
	SourceDescriptor    []byte
	NumberCapabilities  uint16
	Pad2Octets          uint16
	CapabilitySets      []byte // raw concatenated capability sets
}

// DecodeShareControlHeader parses a 6-byte Share Control Header from data.
// Returns the header and remaining data after it.
func DecodeShareControlHeader(log *slog.Logger, data []byte) (ShareControlHeader, []byte, error) {
	if len(data) < 6 {
		return ShareControlHeader{}, nil, errShortHeader
	}
	hdr := ShareControlHeader{
		TotalLength: binary.LittleEndian.Uint16(data[0:2]),
		PDUType:     binary.LittleEndian.Uint16(data[2:4]),
		PDUSource:   binary.LittleEndian.Uint16(data[4:6]),
	}
	log.LogAttrs(context.Background(), slog.LevelDebug, "share control header", util.Hex4("pduType", hdr.PDUType), slog.Int("totalLen", int(hdr.TotalLength)), slog.Int("pduSource", int(hdr.PDUSource)))
	return hdr, data[6:], nil
}

// DecodeDemandActive parses the payload after the Share Control Header.
// It also accepts servers that omit the trailing session ID.
func DecodeDemandActive(log *slog.Logger, data []byte) (*DemandActive, error) {
	if len(data) < 8 {
		return nil, errShortDemand
	}

	le := binary.LittleEndian
	da := &DemandActive{
		ShareID:             le.Uint32(data),
		SourceDescriptorLen: le.Uint16(data[4:]),
		CombinedCapsLen:     le.Uint16(data[6:]),
	}
	// The combined length includes the count and padding (MS-RDPBCGR 2.2.1.13.1.1).
	start := 8 + int(da.SourceDescriptorLen)
	end := start + int(da.CombinedCapsLen)
	if da.CombinedCapsLen < 4 || end > len(data) {
		return nil, errShortDemand
	}
	da.SourceDescriptor = data[8:start]
	da.NumberCapabilities = le.Uint16(data[start:])
	da.Pad2Octets = le.Uint16(data[start+2:])
	if start+4 < end {
		da.CapabilitySets = data[start+4 : end]
	}
	if len(data)-end >= 4 {
		da.SessionID = le.Uint32(data[end:])
	}

	log.LogAttrs(context.Background(), slog.LevelDebug, "demand active", util.Hex8("shareID", da.ShareID), slog.Int("numCaps", int(da.NumberCapabilities)), slog.Int("capsLen", int(da.CombinedCapsLen)))
	return da, nil
}

// EncodeConfirmActive builds a complete Confirm Active PDU including
// the Share Control Header. It returns nil for lengths above 65535.
func EncodeConfirmActive(ca *ConfirmActive, pduSource uint16) []byte {
	// The fixed fields include the share header (6), the active header
	// (10), and the capability count and padding (4).
	const fixedSize = 6 + 10 + 4
	sdLen, capsLen := len(ca.SourceDescriptor), len(ca.CapabilitySets)
	// Bound both fields before adding their lengths on 32-bit hosts.
	if sdLen > math.MaxUint16 || capsLen > math.MaxUint16 {
		return nil
	}
	if fixedSize+sdLen+capsLen > math.MaxUint16 {
		return nil
	}

	le := binary.LittleEndian
	buf := make([]byte, 0, fixedSize+sdLen+capsLen)
	buf = le.AppendUint16(buf, fixedSize+uint16(sdLen)+uint16(capsLen))
	buf = le.AppendUint16(buf, TypeConfirmActive)
	buf = le.AppendUint16(buf, pduSource)
	buf = le.AppendUint32(buf, ca.ShareID)
	buf = le.AppendUint16(buf, 0x03EA) // Server channel ID.
	buf = le.AppendUint16(buf, uint16(sdLen))
	buf = le.AppendUint16(buf, 4+uint16(capsLen))
	buf = append(buf, ca.SourceDescriptor...)
	buf = le.AppendUint16(buf, ca.NumberCapabilities)
	buf = le.AppendUint16(buf, ca.Pad2Octets)
	return append(buf, ca.CapabilitySets...)
}

// ShareDataHeader is the 12-byte header within a TypeData Share Control PDU.
type ShareDataHeader struct {
	ShareID            uint32
	StreamID           uint8
	UncompressedLength uint16
	PDUType2           uint8
	CompressedType     uint8  // compression type + flags (byte 9)
	CompressedLength   uint16 // compressed payload length (bytes 10-11)
}

// ShareDataOverhead includes both Share Control and Share Data headers.
const ShareDataOverhead = 6 + 12

// EncodeShareDataPDU builds a complete Share Data PDU.
// It returns nil if the total size cannot fit the 16-bit length.
func EncodeShareDataPDU(shareID uint32, pduType2 uint8, pduSource uint16, payload []byte) []byte {
	return AppendShareDataPDU(nil, shareID, pduType2, pduSource, payload)
}

// AppendShareDataPDU appends both headers and the payload to dst.
// It returns nil if the total size cannot fit the 16-bit length.
func AppendShareDataPDU(dst []byte, shareID uint32, pduType2 uint8, pduSource uint16, payload []byte) []byte {
	size := len(payload)
	if size > math.MaxUint16-ShareDataOverhead {
		return nil
	}
	length := uint16(size)
	dst = slices.Grow(dst, ShareDataOverhead+size)
	le := binary.LittleEndian
	dst = le.AppendUint16(dst, ShareDataOverhead+length)
	dst = le.AppendUint16(dst, TypeData)
	dst = le.AppendUint16(dst, pduSource)
	dst = le.AppendUint32(dst, shareID)
	dst = append(dst, 0, StreamLow)
	dst = le.AppendUint16(dst, length)
	dst = append(dst, pduType2, 0, 0, 0) // No compression.
	return append(dst, payload...)
}

// DecodeShareDataHeader parses a 12-byte Share Data Header from data that
// starts immediately after the Share Control Header. Returns the header and
// the remaining payload.
func DecodeShareDataHeader(log *slog.Logger, data []byte) (ShareDataHeader, []byte, error) {
	if len(data) < 12 {
		return ShareDataHeader{}, nil, errShortShareData
	}
	hdr := ShareDataHeader{
		ShareID:            binary.LittleEndian.Uint32(data[0:4]),
		StreamID:           data[5],
		UncompressedLength: binary.LittleEndian.Uint16(data[6:8]),
		PDUType2:           data[8],
		CompressedType:     data[9],
		CompressedLength:   binary.LittleEndian.Uint16(data[10:12]),
	}
	log.LogAttrs(context.Background(), slog.LevelDebug, "share data header", util.Hex2("pduType2", hdr.PDUType2), util.Hex8("shareID", hdr.ShareID))
	return hdr, data[12:], nil
}

// EncodeSynchronize builds a 4-byte Synchronize PDU payload.
func EncodeSynchronize(targetUser uint16) []byte {
	buf := make([]byte, 4)
	binary.LittleEndian.PutUint16(buf[0:2], 1) // messageType = SYNCMSGTYPE_SYNC
	binary.LittleEndian.PutUint16(buf[2:4], targetUser)
	return buf
}

// EncodeControl builds an 8-byte Control PDU payload.
func EncodeControl(action uint16) []byte {
	buf := make([]byte, 8)
	binary.LittleEndian.PutUint16(buf[0:2], action)
	// grantID(u16)=0, controlID(u32)=0 — already zero
	return buf
}

// EncodeFontList builds an 8-byte Font List PDU payload.
func EncodeFontList() []byte {
	buf := make([]byte, 8)
	// numberFonts=0, totalNumFonts=0 — already zero
	binary.LittleEndian.PutUint16(buf[4:6], 0x0003) // listFlags
	binary.LittleEndian.PutUint16(buf[6:8], 0x0032) // entrySize
	return buf
}

// BitmapData is one rectangle from a Bitmap Update PDU (TS_BITMAP_DATA).
type BitmapData struct {
	DestLeft     uint16
	DestTop      uint16
	DestRight    uint16
	DestBottom   uint16
	Width        uint16
	Height       uint16
	BitsPerPixel uint16
	Flags        uint16
	Data         []byte // raw bitmap data (may be RLE-compressed)
}

// DecodeBitmapUpdateData parses a slow-path Bitmap Update PDU payload:
// updateType(u16) + numberRectangles(u16) + array of TS_BITMAP_DATA.
// Data slices reference the input buffer (no copy).
func DecodeBitmapUpdateData(data []byte) ([]BitmapData, error) {
	if len(data) < 4 {
		return nil, errShortBitmapUpdate
	}
	// updateType at [0:2] (caller already knows it's UpdateBitmap)
	return decodeBitmapRects(data, 2)
}

// DecodeFastPathBitmapUpdate parses a fast-path bitmap update payload:
// updateType(u16) + numberRectangles(u16) + array of TS_BITMAP_DATA.
// Both paths use TS_UPDATE_BITMAP_DATA.
// Data slices reference the input buffer (no copy).
func DecodeFastPathBitmapUpdate(data []byte) ([]BitmapData, error) {
	if len(data) < 4 {
		return nil, errShortBitmapUpdate
	}
	return decodeBitmapRects(data, 2)
}

// decodeBitmapRects parses numberRectangles(u16) at startOff, then the
// TS_BITMAP_DATA array starting at startOff+2. Shared by slow-path and
// fast-path decoders.
func decodeBitmapRects(data []byte, startOff int) ([]BitmapData, error) {
	if startOff+2 > len(data) {
		return nil, errShortBitmapUpdate
	}
	numRects := int(binary.LittleEndian.Uint16(data[startOff : startOff+2]))
	off := startOff + 2

	// Stack-backed array avoids heap allocation for typical updates (1-8 rects).
	var stack [8]BitmapData
	var rects []BitmapData
	if numRects <= len(stack) {
		rects = stack[:numRects]
	} else {
		rects = make([]BitmapData, numRects)
	}
	for i := range rects {
		// Each TS_BITMAP_DATA: 6 u16 fields (12 bytes) + flags(u16) + bitmapLength(u16) + bitmapDataStream
		if off+14 > len(data) {
			return nil, errShortBitmapUpdate
		}
		rects[i].DestLeft = binary.LittleEndian.Uint16(data[off : off+2])
		rects[i].DestTop = binary.LittleEndian.Uint16(data[off+2 : off+4])
		rects[i].DestRight = binary.LittleEndian.Uint16(data[off+4 : off+6])
		rects[i].DestBottom = binary.LittleEndian.Uint16(data[off+6 : off+8])
		rects[i].Width = binary.LittleEndian.Uint16(data[off+8 : off+10])
		rects[i].Height = binary.LittleEndian.Uint16(data[off+10 : off+12])
		rects[i].BitsPerPixel = binary.LittleEndian.Uint16(data[off+12 : off+14])

		if off+18 > len(data) {
			return nil, errShortBitmapUpdate
		}
		rects[i].Flags = binary.LittleEndian.Uint16(data[off+14 : off+16])
		bitmapLen := int(binary.LittleEndian.Uint16(data[off+16 : off+18]))
		off += 18

		if off+bitmapLen > len(data) {
			return nil, errShortBitmapUpdate
		}
		rects[i].Data = data[off : off+bitmapLen]
		off += bitmapLen
	}
	return rects, nil
}

// Input PDU sizes.
const (
	InputPDUHeaderSize = 4  // numEvents(u16) + pad(u16)
	ScancodeEventSize  = 12 // eventTime(u32) + messageType(u16) + flags(u16) + keyCode(u16) + pad(u16)
	UnicodeEventSize   = 12 // eventTime(u32) + messageType(u16) + flags(u16) + unicodeCode(u16) + pad(u16)
	MouseEventSize     = 12 // eventTime(u32) + messageType(u16) + flags(u16) + xPos(u16) + yPos(u16)
	MouseXEventSize    = 12 // eventTime(u32) + messageType(u16) + flags(u16) + xPos(u16) + yPos(u16)
	SyncEventSize      = 12 // eventTime(u32) + messageType(u16) + pad(u16) + toggleFlags(u32)
)

// AppendInputPDUHeader appends a 4-byte Input PDU header to dst.
func AppendInputPDUHeader(dst []byte, numEvents uint16) []byte {
	var buf [InputPDUHeaderSize]byte
	binary.LittleEndian.PutUint16(buf[0:2], numEvents)
	return append(dst, buf[:]...)
}

// AppendScancodeEvent appends a 12-byte scancode input event to dst.
func AppendScancodeEvent(dst []byte, scancode, flags uint16) []byte {
	var buf [ScancodeEventSize]byte
	binary.LittleEndian.PutUint16(buf[4:6], InputScancode)
	binary.LittleEndian.PutUint16(buf[6:8], flags)
	binary.LittleEndian.PutUint16(buf[8:10], scancode)
	return append(dst, buf[:]...)
}

// AppendSyncEvent appends a 12-byte Synchronize input event to dst,
// with the toggle flags of the keys that are on.
// MS-RDPBCGR 2.2.8.1.1.3.1.1.5 - TS_SYNC_EVENT.
func AppendSyncEvent(dst []byte, toggleFlags uint32) []byte {
	var buf [SyncEventSize]byte
	binary.LittleEndian.PutUint16(buf[4:6], InputSynchronize)
	binary.LittleEndian.PutUint32(buf[8:12], toggleFlags)
	return append(dst, buf[:]...)
}

// AppendUnicodeEvent appends a 12-byte Unicode keyboard input event to dst.
// MS-RDPBCGR 2.2.8.1.1.3.1.1.1 - TS_UNICODE_KEYBOARD_EVENT.
func AppendUnicodeEvent(dst []byte, unicodeCode, flags uint16) []byte {
	var buf [UnicodeEventSize]byte
	binary.LittleEndian.PutUint16(buf[4:6], InputUnicode)
	binary.LittleEndian.PutUint16(buf[6:8], flags)
	binary.LittleEndian.PutUint16(buf[8:10], unicodeCode)
	return append(dst, buf[:]...)
}

// AppendMouseEvent appends a 12-byte mouse input event to dst.
func AppendMouseEvent(dst []byte, flags, x, y uint16) []byte {
	var buf [MouseEventSize]byte
	binary.LittleEndian.PutUint16(buf[4:6], InputMouse)
	binary.LittleEndian.PutUint16(buf[6:8], flags)
	binary.LittleEndian.PutUint16(buf[8:10], x)
	binary.LittleEndian.PutUint16(buf[10:12], y)
	return append(dst, buf[:]...)
}

// EncodeInputPDU writes the event count, two padding bytes and events.
func EncodeInputPDU(events []byte, numEvents uint16) []byte {
	buf := make([]byte, 0, InputPDUHeaderSize+len(events))
	buf = AppendInputPDUHeader(buf, numEvents)
	return append(buf, events...)
}

// EncodeScancodeEvent builds a 12-byte TS_INPUT_EVENT for a keyboard scancode.
func EncodeScancodeEvent(scancode, flags uint16) []byte {
	return AppendScancodeEvent(make([]byte, 0, ScancodeEventSize), scancode, flags)
}

// EncodeMouseEvent builds a 12-byte TS_INPUT_EVENT for a mouse event.
func EncodeMouseEvent(flags, x, y uint16) []byte {
	return AppendMouseEvent(make([]byte, 0, MouseEventSize), flags, x, y)
}

// AppendMouseXEvent appends a 12-byte extended mouse input event to dst.
// Used for wheel scrolling and X1/X2 (back/forward) buttons.
func AppendMouseXEvent(dst []byte, flags, x, y uint16) []byte {
	var buf [MouseXEventSize]byte
	binary.LittleEndian.PutUint16(buf[4:6], InputMouseX)
	binary.LittleEndian.PutUint16(buf[6:8], flags)
	binary.LittleEndian.PutUint16(buf[8:10], x)
	binary.LittleEndian.PutUint16(buf[10:12], y)
	return append(dst, buf[:]...)
}

// EncodeMouseXEvent builds a 12-byte extended mouse event.
func EncodeMouseXEvent(flags, x, y uint16) []byte {
	return AppendMouseXEvent(make([]byte, 0, MouseXEventSize), flags, x, y)
}

// EncodeRefreshRect builds a Refresh Rect PDU payload (MS-RDPBCGR 2.2.11.2):
// numberOfAreas(1) + pad3Octets(3) + areasToRefresh(8 each).
func EncodeRefreshRect(left, top, right, bottom uint16) []byte {
	buf := make([]byte, 12) // 1 + 3 + 8
	buf[0] = 1              // numberOfAreas
	// buf[1..3] = pad3Octets (zero)
	binary.LittleEndian.PutUint16(buf[4:6], left)
	binary.LittleEndian.PutUint16(buf[6:8], top)
	binary.LittleEndian.PutUint16(buf[8:10], right)
	binary.LittleEndian.PutUint16(buf[10:12], bottom)
	return buf
}

// EncodeSuppressOutput builds a Suppress Output PDU (MS-RDPBCGR 2.2.11.3.1).
// When allow is true, the desktop rectangle requests a full repaint.
func EncodeSuppressOutput(allow bool, left, top, right, bottom uint16) []byte {
	if !allow {
		buf := make([]byte, 4)
		// buf[0] = 0 (SUPPRESS_DISPLAY_UPDATES)
		return buf
	}
	buf := make([]byte, 12)
	buf[0] = 1 // ALLOW_DISPLAY_UPDATES
	binary.LittleEndian.PutUint16(buf[4:6], left)
	binary.LittleEndian.PutUint16(buf[6:8], top)
	binary.LittleEndian.PutUint16(buf[8:10], right)
	binary.LittleEndian.PutUint16(buf[10:12], bottom)
	return buf
}

// Sentinel errors (unexported, tested via the public API).
var (
	errShortHeader       = errors.New("share control header too short")
	errShortDemand       = errors.New("demand active PDU too short")
	errShortShareData    = errors.New("share data header too short")
	errShortBitmapUpdate = errors.New("bitmap update data too short")
)
