package rdp

import (
	"math"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/caps"
	"github.com/frostedpinecone/gopher-rdp/protocol/fastpath"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// useFastPathInput reports whether the server's Input Capability Set
// announced fast-path input support (MS-RDPBCGR 2.2.7.1.6).
func (c *Client) useFastPathInput() bool {
	const fastPathFlags = uint32(caps.InputFlagFastPathInput | caps.InputFlagFastPathInput2)
	return c.serverInputFlags.Load()&fastPathFlags != 0
}

// sendInput sends a slow-path Input PDU and counts in [Stats.Input] how
// long it took, most of all how long it waited for a message that was
// being written.
func (c *Client) sendInput(payload []byte) error {
	start := time.Now()
	err := c.sendDataPDU(pdu.PDUType2Input, payload)
	if err == nil {
		c.stats.input.add(start)
	}
	return err
}

// sendFastPathInput frames events as a TS_FP_INPUT_PDU and counts the
// write duration in [Stats.Input].
func (c *Client) sendFastPathInput(numEvents int, events []byte) error {
	start := time.Now()
	if err := c.writeFastPathInput(numEvents, events); err != nil {
		return err
	}
	c.stats.input.add(start)
	return nil
}

// writeFastPathInput holds writeMu while assembling, encrypting when
// Standard RDP Security is active, and writing one TS_FP_INPUT_PDU.
func (c *Client) writeFastPathInput(numEvents int, events []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.writeFastInputLocked(numEvents, events)
}

// writeFastInputLocked writes an input PDU while the caller owns writeMu.
func (c *Client) writeFastInputLocked(numEvents int, events []byte) error {
	buf, sigOff, err := fastpath.AppendInputPDU(c.sendBuf[:0], numEvents, events, c.crypto != nil)
	if err != nil {
		return err
	}
	c.sendBuf = buf
	if c.crypto != nil {
		c.crypto.EncryptFastPathInPlace(buf[sigOff:])
	}
	return c.tpktConn.WriteDirect(buf)
}

// sendSync sends a slow-path Synchronize input event with the toggle
// keys in keys on. Finalization always uses slow-path framing.
func (c *Client) sendSync(keys LockKeys) error {
	var buf [pdu.InputPDUHeaderSize + pdu.SyncEventSize]byte
	payload := pdu.AppendInputPDUHeader(buf[:0], 1)
	payload = pdu.AppendSyncEvent(payload, uint32(keys))
	return c.sendInput(payload)
}

// SendKeyboard sends a keyboard event
func (c *Client) SendKeyboard(scancode uint16, pressed bool) error {
	return c.SendKeyboardExtended(scancode, pressed, false)
}

// SendKeyboardExtended sends a scancode with KBDFLAGS_EXTENDED when extended
// is set. Arrows, Home, End, Insert, Delete, Page Up/Down, and the right-hand
// modifiers need it, or the server reads them as numeric-keypad keys.
func (c *Client) SendKeyboardExtended(scancode uint16, pressed, extended bool) error {
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	if c.useFastPathInput() && scancode <= math.MaxUint8 {
		var flags byte
		if extended {
			flags |= fastpath.InputKbdExtended
		}
		if !pressed {
			flags |= fastpath.InputKbdRelease
		}
		var buf [fastpath.ScancodeEventSize]byte
		return c.sendFastPathInput(1, fastpath.AppendScancodeEvent(buf[:0], byte(scancode), flags))
	}
	flags := uint16(0)
	if extended {
		flags |= pdu.KbdFlagsExtended
	}
	if !pressed {
		flags |= pdu.KbdFlagsRelease
	}
	// Stack-allocated: input header (4) + scancode event (12) = 16 bytes
	var buf [pdu.InputPDUHeaderSize + pdu.ScancodeEventSize]byte
	payload := pdu.AppendInputPDUHeader(buf[:0], 1)
	payload = pdu.AppendScancodeEvent(payload, scancode, flags)
	return c.sendInput(payload)
}

// SendUnicode sends a Unicode keyboard event (TS_UNICODE_KEYBOARD_EVENT,
// MS-RDPBCGR 2.2.8.1.1.3.1.1.1). Use this for characters that don't map
// to a physical scancode (e.g. accented characters, CJK, emoji). Each
// event carries one UTF-16 unit: send a character outside the Basic
// Multilingual Plane, such as most emoji, as its two surrogates.
func (c *Client) SendUnicode(codepoint uint16, pressed bool) error {
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	if c.useFastPathInput() {
		var flags byte
		if !pressed {
			flags |= fastpath.InputKbdRelease
		}
		var buf [fastpath.UnicodeEventSize]byte
		return c.sendFastPathInput(1, fastpath.AppendUnicodeEvent(buf[:0], codepoint, flags))
	}
	flags := uint16(0)
	if !pressed {
		flags |= pdu.KbdFlagsRelease
	}
	var buf [pdu.InputPDUHeaderSize + pdu.UnicodeEventSize]byte
	payload := pdu.AppendInputPDUHeader(buf[:0], 1)
	payload = pdu.AppendUnicodeEvent(payload, codepoint, flags)
	return c.sendInput(payload)
}

// SendPause presses and releases the Pause key, which has no scancode of
// its own: a keyboard sends it as Ctrl with the 0xE1 prefix
// (KBDFLAGS_EXTENDED1) followed by Num Lock, and so does this method, in
// one Input PDU.
func (c *Client) SendPause() error {
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	const ctrl, numLock = 0x1D, 0x45
	if c.useFastPathInput() {
		var buf [4 * fastpath.ScancodeEventSize]byte
		events := fastpath.AppendScancodeEvent(buf[:0], ctrl, fastpath.InputKbdExtended1)
		events = fastpath.AppendScancodeEvent(events, numLock, 0)
		events = fastpath.AppendScancodeEvent(events, ctrl, fastpath.InputKbdExtended1|fastpath.InputKbdRelease)
		events = fastpath.AppendScancodeEvent(events, numLock, fastpath.InputKbdRelease)
		return c.sendFastPathInput(4, events)
	}
	var buf [pdu.InputPDUHeaderSize + 4*pdu.ScancodeEventSize]byte
	payload := pdu.AppendInputPDUHeader(buf[:0], 4)
	payload = pdu.AppendScancodeEvent(payload, ctrl, pdu.KbdFlagsExtended1)
	payload = pdu.AppendScancodeEvent(payload, numLock, 0)
	payload = pdu.AppendScancodeEvent(payload, ctrl, pdu.KbdFlagsExtended1|pdu.KbdFlagsRelease)
	payload = pdu.AppendScancodeEvent(payload, numLock, pdu.KbdFlagsRelease)
	return c.sendInput(payload)
}

// LockKeys holds the keyboard's toggle keys that are on, with the bits
// a Synchronize event gives them.
type LockKeys uint8

// The toggle keys of LockKeys.
const (
	ScrollLock LockKeys = 0x01 // TS_SYNC_SCROLL_LOCK
	NumLock    LockKeys = 0x02 // TS_SYNC_NUM_LOCK
	CapsLock   LockKeys = 0x04 // TS_SYNC_CAPS_LOCK
	KanaLock   LockKeys = 0x08 // TS_SYNC_KANA_LOCK
)

// SendLockKeys sets the session's toggle keys to keys, with a
// Synchronize event (TS_SYNC_EVENT, MS-RDPBCGR 2.2.8.1.1.3.1.1.5). The
// event also releases every key and mouse button on the server: press
// the ones still held down again after it. Each connection, and each
// reconnect, starts with every toggle key off, so a viewer sends the
// local states once connected and again when it regains focus.
func (c *Client) SendLockKeys(keys LockKeys) error {
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	if c.useFastPathInput() {
		var buf [fastpath.SyncEventSize]byte
		return c.sendFastPathInput(1, fastpath.AppendSyncEvent(buf[:0], byte(keys)))
	}
	return c.sendSync(keys)
}

// SendMouse sends a mouse event. Positions outside the 16-bit range of
// the protocol stop at its nearest edge.
func (c *Client) SendMouse(x, y int, buttons uint16) error {
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	if c.useFastPathInput() {
		var buf [fastpath.MouseEventSize]byte
		return c.sendFastPathInput(1, fastpath.AppendMouseEvent(buf[:0], buttons, clampUint16(x), clampUint16(y)))
	}
	// Stack-allocated: input header (4) + mouse event (12) = 16 bytes
	var buf [pdu.InputPDUHeaderSize + pdu.MouseEventSize]byte
	payload := pdu.AppendInputPDUHeader(buf[:0], 1)
	payload = pdu.AppendMouseEvent(payload, buttons, clampUint16(x), clampUint16(y))
	return c.sendInput(payload)
}

// SendMouseX presses or releases the back or forward mouse button, the
// extended buttons 1 and 2, with a TS_POINTERX_EVENT (MS-RDPBCGR
// 2.2.8.1.1.3.1.1.4). flags combines [pdu.PtrXFlagsButton1] (back) or
// [pdu.PtrXFlagsButton2] (forward) with [pdu.PtrXFlagsDown] for a press.
// It returns ErrNotSupported, and sends nothing, unless the server's
// input capabilities announce extended mouse events.
func (c *Client) SendMouseX(x, y int, flags uint16) error {
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	if c.serverInputFlags.Load()&uint32(caps.InputFlagMouseX) == 0 {
		return ErrNotSupported
	}
	if c.useFastPathInput() {
		var buf [fastpath.MouseXEventSize]byte
		return c.sendFastPathInput(1, fastpath.AppendMouseXEvent(buf[:0], flags, clampUint16(x), clampUint16(y)))
	}
	var buf [pdu.InputPDUHeaderSize + pdu.MouseXEventSize]byte
	payload := pdu.AppendInputPDUHeader(buf[:0], 1)
	payload = pdu.AppendMouseXEvent(payload, flags, clampUint16(x), clampUint16(y))
	return c.sendInput(payload)
}

// clampUint16 limits v to the range of an unsigned 16-bit field.
func clampUint16(v int) uint16 {
	if v < 0 {
		return 0
	}
	if v > math.MaxUint16 {
		return math.MaxUint16
	}
	return uint16(v)
}

// wheelDelta is the rotation of one wheel click, Windows' WHEEL_DELTA.
const wheelDelta = 0x78

// maxWheelClicks bounds the clicks one SendMouseWheel call sends.
const maxWheelClicks = 64

// wheelEventClicks is the most clicks one wheel event carries: its
// rotation is a nine-bit value, which holds 240 units but not 360.
const wheelEventClicks = 2

// wheelGap separates the events of one wheel turn. Windows gives a window
// less than the whole turn when the events reach it together, and a link
// can deliver packets sent a few milliseconds apart in one clump.
const wheelGap = 10 * time.Millisecond

// SendMouseWheel sends delta clicks of the mouse wheel: positive delta
// scrolls up or right, negative down or left; set horizontal for
// horizontal scrolling. The turn goes as TS_POINTER_EVENTs (InputMouse
// 0x8001) with PTRFLAGS_WHEEL or PTRFLAGS_HWHEEL, each of two clicks, a
// rotation of 240 units, and a last one of 120 for an odd turn. Each
// goes in its own Input PDU, 10 ms after the one before, and the call
// returns when the last is sent, up to 310 ms later: of wheel events
// that arrive together, Windows 11 sometimes drops one. Other input
// that another goroutine sends meanwhile goes between them. More than
// maxWheelClicks clicks either way go as that many; no clicks send
// nothing. A horizontal turn returns ErrNotSupported, and sends
// nothing, unless the server's input capabilities announce horizontal
// wheel events.
func (c *Client) SendMouseWheel(x, y int, delta int, horizontal bool) error {
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	if horizontal && c.serverInputFlags.Load()&uint32(caps.InputFlagMouseHWheel) == 0 {
		return ErrNotSupported
	}
	clicks := maxWheelClicks
	if delta > -maxWheelClicks && delta < maxWheelClicks {
		clicks = max(delta, -delta)
	}
	flags := pdu.PtrFlagsWheel
	if horizontal {
		flags = pdu.PtrFlagsHWheel
	}
	for sent := 0; sent < clicks; sent += wheelEventClicks {
		if sent > 0 {
			time.Sleep(wheelGap)
		}
		var rotation uint16 = wheelDelta
		if clicks-sent >= wheelEventClicks {
			rotation = wheelEventClicks * wheelDelta
		}
		// The rotation is a nine-bit two's complement value whose sign bit
		// is PtrFlagsWheelNegative.
		if delta < 0 {
			rotation = pdu.PtrFlagsWheelNegative | (0x100 - rotation)
		}
		if err := c.SendMouse(x, y, flags|rotation); err != nil {
			return err
		}
	}
	return nil
}
