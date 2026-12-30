//go:build gui

package gui

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
)

// Broker → Child message types.
const (
	MsgInit       byte = 0x00 // [mon_idx:u8][off_x:i32][off_y:i32][w:u16][h:u16][kb_mode:u8][primary:u8][grab:u8]
	MsgBitmap     byte = 0x01 // [x:u16][y:u16][w:u16][h:u16][rgba...]
	MsgCursor     byte = 0x02 // [subtype:u8][data...]
	MsgDisconnect byte = 0x03 // (empty)
	MsgResize     byte = 0x04 // [w:u16][h:u16]
	MsgClipboard  byte = 0x05 // [utf8...]
	MsgAudio      byte = 0x06 // [channels:u16][rate:u32][bps:u16][pcm...]
	MsgBeginPaint byte = 0x07 // (empty)
	MsgEndPaint   byte = 0x08 // (empty)
	// MsgResendLocks tells a child the session reconnected, which turned
	// its toggle keys off: the focused child sends its lock keys again.
	MsgResendLocks byte = 0x09 // (empty)
	// MsgDialog says which dialog about the connection covers the
	// session, or that none does.
	MsgDialog byte = 0x0A // [dialogState as JSON]
	// MsgStall says that the server's computer stopped acknowledging
	// what the client sends, or that the wait is over.
	MsgStall byte = 0x0B // [stalled:u8]
)

// Child → Broker message types. Positions are relative to the child's
// window and negative left of or above it, as they are during a drag.
const (
	MsgKeyboard        byte = 0x01 // [scancode:u16][flags:u16]
	MsgMouse           byte = 0x02 // [x:i16][y:i16][buttons:u16]
	MsgWheel           byte = 0x03 // [x:i16][y:i16][delta:i16][horiz:u8]
	MsgChildResize     byte = 0x04 // [w:u16][h:u16]
	MsgChildClipboard  byte = 0x05 // [utf8...]
	MsgUnicodeInput    byte = 0x06 // [unit:u16][flags:u16]
	MsgChildDisconnect byte = 0x07 // (empty) — child requests session disconnect
	MsgLockKeys        byte = 0x08 // [toggle flags:u8], as a Synchronize event has them
	MsgMouseX          byte = 0x09 // [x:i16][y:i16][flags:u16]: back or forward button
	MsgChildDialog     byte = 0x0A // [dialogAction:u8]: a button of the dialog
)

// Cursor subtypes within MsgCursor.
const (
	CursorNull    byte = 0
	CursorDefault byte = 1
	CursorShape   byte = 2
	CursorCached  byte = 3
)

// maxMsgLen bounds a message's length field, its type byte and payload:
// a bitmap of the largest monitor, 7680×4320 pixels, takes 133 MB.
const maxMsgLen = 1 << 30

// errMsgTooLong reports a message longer than maxMsgLen.
var errMsgTooLong = errors.New("message too long")

// frame returns a message as it goes on a pipe: [len:u32 LE][type:u8]
// [payload...], where len counts the type byte and the payload.
func frame(msgType byte, payload []byte) ([]byte, error) {
	if len(payload) >= maxMsgLen {
		return nil, fmt.Errorf("%d-byte payload: %w", len(payload), errMsgTooLong)
	}
	buf := binary.LittleEndian.AppendUint32(make([]byte, 0, 5+len(payload)), clampU32(1+len(payload)))
	return append(append(buf, msgType), payload...), nil
}

// WriteMsg writes a length-prefixed message in one write.
func WriteMsg(w io.Writer, msgType byte, payload []byte) error {
	buf, err := frame(msgType, payload)
	if err != nil {
		return err
	}
	_, err = w.Write(buf)
	return err
}

// ReadMsg reads a length-prefixed message. It reuses buf if large
// enough, otherwise allocates, and returns the type and the payload.
func ReadMsg(r io.Reader, buf []byte) (msgType byte, payload []byte, err error) {
	var hdr [5]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.LittleEndian.Uint32(hdr[:4])
	if n == 0 || n > maxMsgLen {
		return 0, nil, fmt.Errorf("invalid message length %d", n)
	}
	msgType = hdr[4]
	payloadLen := int(n) - 1
	if payloadLen == 0 {
		return msgType, nil, nil
	}
	if cap(buf) >= payloadLen {
		payload = buf[:payloadLen]
	} else {
		payload = make([]byte, payloadLen)
	}
	if _, err = io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return msgType, payload, nil
}

// clampU8 limits v to the range of an unsigned 8-bit field.
func clampU8(v int) uint8 {
	if v < 0 {
		return 0
	}
	if v > math.MaxUint8 {
		return math.MaxUint8
	}
	return uint8(v)
}

// clampU16 limits v to the range of an unsigned 16-bit field.
func clampU16(v int) uint16 {
	if v < 0 {
		return 0
	}
	if v > math.MaxUint16 {
		return math.MaxUint16
	}
	return uint16(v)
}

// clampI32 limits v to the range of a signed 32-bit field.
func clampI32(v int) int32 {
	if v < math.MinInt32 {
		return math.MinInt32
	}
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(v)
}

// clampU32 limits v to the range of an unsigned 32-bit field.
func clampU32(v int) uint32 {
	if v < 0 {
		return 0
	}
	if uint64(v) > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(v)
}

// putInt16 writes v, limited to the int16 range, as a little-endian
// two's-complement field.
func putInt16(b []byte, v int) {
	v = min(max(v, math.MinInt16), math.MaxInt16)
	binary.LittleEndian.PutUint16(b, uint16(v&math.MaxUint16))
}

// int16At reads a little-endian two's-complement field.
func int16At(b []byte) int {
	return int(int16(b[0]) | int16(b[1])<<8)
}

// putInt32 writes v, limited to the int32 range, as a little-endian
// two's-complement field.
func putInt32(b []byte, v int) {
	v = min(max(v, math.MinInt32), math.MaxInt32)
	binary.LittleEndian.PutUint32(b, uint32(int64(v)&math.MaxUint32))
}

// int32At reads a little-endian two's-complement field.
func int32At(b []byte) int {
	return int(int32(b[0]) | int32(b[1])<<8 | int32(b[2])<<16 | int32(b[3])<<24)
}

// EncodeBitmapInto encodes a bitmap message payload into dst, which
// must hold 8 + len(rgba) bytes, and returns the bytes written.
func EncodeBitmapInto(dst []byte, x, y, w, h uint16, rgba []byte) int {
	binary.LittleEndian.PutUint16(dst[0:2], x)
	binary.LittleEndian.PutUint16(dst[2:4], y)
	binary.LittleEndian.PutUint16(dst[4:6], w)
	binary.LittleEndian.PutUint16(dst[6:8], h)
	copy(dst[8:], rgba)
	return 8 + len(rgba)
}

// DecodeBitmap decodes a MsgBitmap payload of at least 8 bytes.
func DecodeBitmap(p []byte) (x, y, w, h uint16, rgba []byte) {
	x = binary.LittleEndian.Uint16(p[0:2])
	y = binary.LittleEndian.Uint16(p[2:4])
	w = binary.LittleEndian.Uint16(p[4:6])
	h = binary.LittleEndian.Uint16(p[6:8])
	rgba = p[8:]
	return x, y, w, h, rgba
}

// EncodeInit encodes a MsgInit payload. Its last byte is 1 when the
// child window grabs the keyboard while it has focus.
func EncodeInit(monIdx, offX, offY, w, h int, kbMode uint8, primary, grabKeyboard bool) []byte {
	var buf [16]byte
	buf[0] = clampU8(monIdx)
	putInt32(buf[1:5], offX)
	putInt32(buf[5:9], offY)
	binary.LittleEndian.PutUint16(buf[9:11], clampU16(w))
	binary.LittleEndian.PutUint16(buf[11:13], clampU16(h))
	buf[13] = kbMode
	if primary {
		buf[14] = 1
	}
	if grabKeyboard {
		buf[15] = 1
	}
	return buf[:]
}

// DecodeInit decodes a MsgInit payload of at least 14 bytes.
func DecodeInit(p []byte) (monIdx uint8, offX, offY int, w, h uint16, kbMode uint8, primary, grabKeyboard bool) {
	monIdx = p[0]
	offX = int32At(p[1:5])
	offY = int32At(p[5:9])
	w = binary.LittleEndian.Uint16(p[9:11])
	h = binary.LittleEndian.Uint16(p[11:13])
	kbMode = p[13]
	if len(p) > 14 {
		primary = p[14] != 0
	}
	if len(p) > 15 {
		grabKeyboard = p[15] != 0
	}
	return monIdx, offX, offY, w, h, kbMode, primary, grabKeyboard
}

// EncodeResize encodes a MsgResize or MsgChildResize payload.
func EncodeResize(w, h int) []byte {
	var buf [4]byte
	binary.LittleEndian.PutUint16(buf[0:2], clampU16(w))
	binary.LittleEndian.PutUint16(buf[2:4], clampU16(h))
	return buf[:]
}

// DecodeResize decodes a MsgResize or MsgChildResize payload.
func DecodeResize(p []byte) (w, h uint16) {
	w = binary.LittleEndian.Uint16(p[0:2])
	h = binary.LittleEndian.Uint16(p[2:4])
	return w, h
}

// EncodeKeyboard encodes a MsgKeyboard payload.
func EncodeKeyboard(scancode, flags uint16) []byte {
	var buf [4]byte
	binary.LittleEndian.PutUint16(buf[0:2], scancode)
	binary.LittleEndian.PutUint16(buf[2:4], flags)
	return buf[:]
}

// DecodeKeyboard decodes a MsgKeyboard payload.
func DecodeKeyboard(p []byte) (scancode, flags uint16) {
	scancode = binary.LittleEndian.Uint16(p[0:2])
	flags = binary.LittleEndian.Uint16(p[2:4])
	return scancode, flags
}

// EncodeMouse encodes a MsgMouse payload.
func EncodeMouse(x, y int, buttons uint16) []byte {
	var buf [6]byte
	putInt16(buf[0:2], x)
	putInt16(buf[2:4], y)
	binary.LittleEndian.PutUint16(buf[4:6], buttons)
	return buf[:]
}

// DecodeMouse decodes a MsgMouse payload.
func DecodeMouse(p []byte) (x, y int, buttons uint16) {
	return int16At(p[0:2]), int16At(p[2:4]), binary.LittleEndian.Uint16(p[4:6])
}

// EncodeWheel encodes a MsgWheel payload.
func EncodeWheel(x, y, delta int, horiz bool) []byte {
	var buf [7]byte
	putInt16(buf[0:2], x)
	putInt16(buf[2:4], y)
	putInt16(buf[4:6], delta)
	if horiz {
		buf[6] = 1
	}
	return buf[:]
}

// DecodeWheel decodes a MsgWheel payload.
func DecodeWheel(p []byte) (x, y, delta int, horiz bool) {
	return int16At(p[0:2]), int16At(p[2:4]), int16At(p[4:6]), p[6] != 0
}

// EncodeUnicode encodes a MsgUnicodeInput payload: one UTF-16 unit.
func EncodeUnicode(unit, flags uint16) []byte {
	var buf [4]byte
	binary.LittleEndian.PutUint16(buf[0:2], unit)
	binary.LittleEndian.PutUint16(buf[2:4], flags)
	return buf[:]
}

// DecodeUnicode decodes a MsgUnicodeInput payload.
func DecodeUnicode(p []byte) (unit, flags uint16) {
	unit = binary.LittleEndian.Uint16(p[0:2])
	flags = binary.LittleEndian.Uint16(p[2:4])
	return unit, flags
}

// EncodeCursorShape encodes cursor shape data for MsgCursor.
func EncodeCursorShape(cacheIndex, hotX, hotY, w, h uint16, rgba []byte) []byte {
	buf := make([]byte, 1+10+len(rgba))
	buf[0] = CursorShape
	binary.LittleEndian.PutUint16(buf[1:3], cacheIndex)
	binary.LittleEndian.PutUint16(buf[3:5], hotX)
	binary.LittleEndian.PutUint16(buf[5:7], hotY)
	binary.LittleEndian.PutUint16(buf[7:9], w)
	binary.LittleEndian.PutUint16(buf[9:11], h)
	copy(buf[11:], rgba)
	return buf
}

// EncodeCursorCached encodes a cached cursor for MsgCursor.
func EncodeCursorCached(cacheIndex uint16) []byte {
	var buf [3]byte
	buf[0] = CursorCached
	binary.LittleEndian.PutUint16(buf[1:3], cacheIndex)
	return buf[:]
}

// EncodeAudio encodes a MsgAudio payload.
func EncodeAudio(channels uint16, rate uint32, bps uint16, pcm []byte) []byte {
	buf := make([]byte, 8+len(pcm))
	binary.LittleEndian.PutUint16(buf[0:2], channels)
	binary.LittleEndian.PutUint32(buf[2:6], rate)
	binary.LittleEndian.PutUint16(buf[6:8], bps)
	copy(buf[8:], pcm)
	return buf
}

// DecodeAudio decodes a MsgAudio payload of at least 8 bytes.
func DecodeAudio(p []byte) (channels uint16, rate uint32, bps uint16, pcm []byte) {
	channels = binary.LittleEndian.Uint16(p[0:2])
	rate = binary.LittleEndian.Uint32(p[2:6])
	bps = binary.LittleEndian.Uint16(p[6:8])
	pcm = p[8:]
	return channels, rate, bps, pcm
}
