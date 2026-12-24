package web

import (
	"encoding/binary"
	"time"
)

// wsMsgFrame follows a frame whose time is measured, in either direction:
// [0x13][frameBitmaps or frameH264][start:i64 LE]. The page sends it back
// once the frame is on the screen.
const wsMsgFrame byte = 0x13

// The streams that a wsMsgFrame follows, since the page decodes H.264 later
// than it reads it.
const (
	frameBitmaps byte = 0
	frameH264    byte = 1
)

// frameRequestSize is the length of a wsMsgFrame.
const frameRequestSize = 10

// frameEpoch is what the start in a wsMsgFrame counts nanoseconds from.
var frameEpoch = time.Now()

// frameRequest asks the page to say when it has shown the frame before it,
// which began at start.
func frameRequest(stream byte, start time.Time) []byte {
	buf := make([]byte, 10, 10+frameRequestSize) // the WebSocket header first
	buf = append(buf, wsMsgFrame, stream)
	buf, _ = binary.Append(buf, binary.LittleEndian, int64(start.Sub(frameEpoch)))
	return binaryFrame(buf)
}

// answeredFrame returns the start in a wsMsgFrame that the page sent back.
func answeredFrame(payload []byte) (time.Time, bool) {
	var ns int64
	if len(payload) != frameRequestSize {
		return time.Time{}, false
	}
	if _, err := binary.Decode(payload[2:], binary.LittleEndian, &ns); err != nil {
		return time.Time{}, false
	}
	return frameEpoch.Add(time.Duration(ns)), true
}
