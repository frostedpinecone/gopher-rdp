// Serial port redirection device (MS-RDPESP). Requests that leave the
// port alone, and the parsing of the rest, are shared; serial_unix.go and
// serial_windows.go answer the IOCTLs that read or change the port.

package rdpdr

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"
	"time"
)

// Serial IOCTL codes (MS-RDPESP 2.2.2, derived from ntddser.h). The
// table in MS-RDPESP 2.2.2 swaps GET_CHARS and SET_CHARS; ntddser.h
// defines GET_CHARS as function 22 (0x58) and SET_CHARS as 23 (0x5C).
const (
	ioctlSerialSetBaudRate    uint32 = 0x001B0004
	ioctlSerialGetBaudRate    uint32 = 0x001B0050
	ioctlSerialSetLineControl uint32 = 0x001B000C
	ioctlSerialGetLineControl uint32 = 0x001B0054
	ioctlSerialSetTimeouts    uint32 = 0x001B001C
	ioctlSerialGetTimeouts    uint32 = 0x001B0020
	ioctlSerialSetChars       uint32 = 0x001B005C
	ioctlSerialGetChars       uint32 = 0x001B0058
	ioctlSerialSetHandflow    uint32 = 0x001B0064
	ioctlSerialGetHandflow    uint32 = 0x001B0060
	ioctlSerialSetQueueSize   uint32 = 0x001B0008
	ioctlSerialSetDTR         uint32 = 0x001B0024
	ioctlSerialClrDTR         uint32 = 0x001B0028
	ioctlSerialSetRTS         uint32 = 0x001B0030
	ioctlSerialClrRTS         uint32 = 0x001B0034
	ioctlSerialSetBreakOn     uint32 = 0x001B0010
	ioctlSerialSetBreakOff    uint32 = 0x001B0014
	ioctlSerialSetXoff        uint32 = 0x001B0038
	ioctlSerialSetXon         uint32 = 0x001B003C
	ioctlSerialPurge          uint32 = 0x001B004C
	ioctlSerialGetWaitMask    uint32 = 0x001B0040
	ioctlSerialSetWaitMask    uint32 = 0x001B0044
	ioctlSerialWaitOnMask     uint32 = 0x001B0048
	ioctlSerialGetModemStatus uint32 = 0x001B0068
	ioctlSerialGetDTRRTS      uint32 = 0x001B0078
	ioctlSerialGetCommStatus  uint32 = 0x001B006C
	ioctlSerialGetProperties  uint32 = 0x001B0074
	ioctlSerialResetDevice    uint32 = 0x001B002C
	ioctlSerialImmediateChar  uint32 = 0x001B0018
	ioctlSerialConfigSize     uint32 = 0x001B0080
)

// SERIAL_HANDFLOW bits the client maps to the port's flow control (ntddser.h).
const (
	serialDTRMask      = 0x03 // ControlHandShake: disabled, enabled or handshake
	serialDTRControl   = 0x01
	serialCTSHandshake = 0x08 // ControlHandShake: SERIAL_CTS_HANDSHAKE
	serialDSRHandshake = 0x10 // ControlHandShake: SERIAL_DSR_HANDSHAKE
	serialDCDHandshake = 0x20
	serialDSRSensitive = 0x40
	serialErrorAbort   = 0x80000000
	serialAutoTransmit = 0x01 // FlowReplace: SERIAL_AUTO_TRANSMIT
	serialAutoReceive  = 0x02 // FlowReplace: SERIAL_AUTO_RECEIVE
	serialErrorChar    = 0x04
	serialStripNull    = 0x08
	serialBreakChar    = 0x10
	serialRTSShift     = 6
	serialRTSMask      = 0xc0 // FlowReplace: disabled, enabled, handshake or toggle
	serialRTSControl   = 0x40
	serialRTSHandshake = 0x80
	serialXoffContinue = 0x80000000
)

// SERIAL_PURGE flags (ntddser.h): an abort ends the requests in one
// direction, and a clear discards the data waiting there.
const (
	serialPurgeTxAbort = 0x01
	serialPurgeRxAbort = 0x02
	serialPurgeTxClear = 0x04
	serialPurgeRxClear = 0x08
)

// serialState is what the GET IOCTLs of a SerialDevice return from the
// device rather than the port, guarded by the port's mu.
type serialState struct {
	timeouts    [20]byte // SERIAL_TIMEOUTS (5 x uint32)
	timeoutsSet bool     // the server set timeouts, which reads and writes then follow
	chars       [6]byte  // SERIAL_CHARS
}

// serialTimeouts holds SERIAL_TIMEOUTS (ntddser.h): each field is in
// milliseconds, and MAXULONG has meanings of its own.
type serialTimeouts struct {
	readInterval, readMultiplier, readConstant uint32
	writeMultiplier, writeConstant             uint32
}

// parseTimeouts reads SERIAL_TIMEOUTS from its 20 bytes.
func parseTimeouts(b [20]byte) serialTimeouts {
	field := func(i int) uint32 { return binary.LittleEndian.Uint32(b[4*i:]) }
	return serialTimeouts{field(0), field(1), field(2), field(3), field(4)}
}

// readPlan is how a read waits under SERIAL_TIMEOUTS.
type readPlan struct {
	immediate bool          // return what has arrived, without waiting
	firstByte bool          // return as soon as anything has arrived
	total     time.Duration // limit for the whole read, 0 for none
	interval  time.Duration // limit between bytes once one has arrived, 0 for none
}

// readPlan returns how a read of length bytes waits: at once with a
// MAXULONG interval and no total limit; until the first byte, for at most
// the constant, with a MAXULONG interval and multiplier; otherwise for the
// multiplier times length plus the constant, and for the interval between
// bytes, where 0 turns either limit off.
func (t serialTimeouts) readPlan(length uint32) readPlan {
	switch {
	case t.readInterval == math.MaxUint32 && t.readMultiplier == 0 && t.readConstant == 0:
		return readPlan{immediate: true}
	case t.readInterval == math.MaxUint32 && t.readMultiplier == math.MaxUint32 &&
		t.readConstant > 0 && t.readConstant < math.MaxUint32:
		return readPlan{firstByte: true, total: millis(uint64(t.readConstant))}
	}
	plan := readPlan{total: millis(uint64(t.readMultiplier)*uint64(length) + uint64(t.readConstant))}
	if t.readInterval != math.MaxUint32 {
		plan.interval = millis(uint64(t.readInterval))
	}
	return plan
}

// writeLimit returns the limit for writing length bytes, 0 for none.
func (t serialTimeouts) writeLimit(length uint32) time.Duration {
	return millis(uint64(t.writeMultiplier)*uint64(length) + uint64(t.writeConstant))
}

// millis returns ms milliseconds, at most the longest Duration.
func millis(ms uint64) time.Duration {
	if ms > math.MaxInt64/uint64(time.Millisecond) {
		return math.MaxInt64
	}
	return time.Duration(ms) * time.Millisecond
}

// NewSerialDevice creates a new serial port device.
func NewSerialDevice(id uint32, name, path string, log *slog.Logger) *SerialDevice {
	return &SerialDevice{port: newPort(id, name, path, log)}
}

// Type returns DeviceTypeSerial.
func (s *SerialDevice) Type() uint32 { return DeviceTypeSerial }

// HandleIRP dispatches an I/O request to the appropriate handler.
func (s *SerialDevice) HandleIRP(h *Handler, req *IORequest) {
	s.dispatch(h, req, portOps{open: s.openPort, read: s.timedRead, write: s.timedWrite, control: s.handleDeviceControl})
}

// handleDeviceControl answers IRP_MJ_DEVICE_CONTROL: DR_CONTROL_REQ's
// OutputBufferLength, InputBufferLength, IoControlCode, 20 bytes of
// padding and the input (MS-RDPEFS 2.2.1.4.5). An input length past the
// message is refused and an unknown IOCTL succeeds with no output.
// Caller holds s.life for the open port.
func (s *SerialDevice) handleDeviceControl(h *Handler, req *IORequest) {
	p := req.Payload
	if len(p) < 32 {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	inputLen := binary.LittleEndian.Uint32(p[4:8])
	if int64(inputLen) > int64(len(p)-32) {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	ioctl := binary.LittleEndian.Uint32(p[8:12])
	input := p[32 : 32+inputLen]
	s.log.LogAttrs(context.Background(), slog.LevelDebug, "serial IOCTL",
		slog.String("ioctl", fmt.Sprintf("0x%08X", ioctl)),
		slog.Int("inputLen", len(input)),
		slog.Int("outputLen", int(binary.LittleEndian.Uint32(p[0:4]))))
	if !s.stateIOCTL(h, req, ioctl, input, s.fd) && !s.portIOCTL(h, req, ioctl, input, s.fd) {
		s.log.LogAttrs(context.Background(), slog.LevelWarn, "unsupported serial IOCTL",
			slog.String("ioctl", fmt.Sprintf("0x%08X", ioctl)))
		replyZeroed(h, req, StatusSuccess, lengthField)
	}
}

// stateIOCTL answers the controls shared by both platforms.
func (s *SerialDevice) stateIOCTL(h *Handler, req *IORequest, ioctl uint32, input []byte, fd uintptr) bool {
	switch ioctl {
	case ioctlSerialSetTimeouts:
		s.ioctlSetTimeouts(h, req, input, fd)
	case ioctlSerialGetTimeouts:
		s.ioctlGetTimeouts(h, req)
	case ioctlSerialSetChars:
		replyZeroed(h, req, s.setChars(fd, input), lengthField)
	case ioctlSerialSetHandflow:
		replyZeroed(h, req, s.setHandflow(fd, input), lengthField)
	case ioctlSerialGetChars:
		replySetting(h, req, fd, 6, s.readChars)
	case ioctlSerialGetHandflow:
		replySetting(h, req, fd, 16, s.readHandflow)
	case ioctlSerialGetCommStatus:
		replySetting(h, req, fd, 18, s.readCommStatus)
	case ioctlSerialGetDTRRTS:
		replySetting(h, req, fd, 4, readModemLines)
	case ioctlSerialGetWaitMask:
		s.ioctlMask(h, req, false)
	case ioctlSerialSetWaitMask:
		s.ioctlSetWaitMask(h, req, input)
	case ioctlSerialWaitOnMask:
		s.ioctlMask(h, req, true)
	case ioctlSerialGetProperties:
		s.ioctlGetProperties(h, req)
	case ioctlSerialConfigSize:
		s.ioctlConfigSize(h, req)
	default:
		return false
	}
	return true
}

// replySetting checks the caller's capacity before querying the port.
// Some queries, such as ClearCommError, change the state they report.
func replySetting(h *Handler, req *IORequest, fd uintptr, size uint32, read func(uintptr) ([]byte, error)) {
	if binary.LittleEndian.Uint32(req.Payload) < size {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	out, err := read(fd)
	if err != nil {
		replyZeroed(h, req, StatusUnsuccessful, lengthField)
		return
	}
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, withLength(out))
}

// replyResult answers an IOCTL with no output: success, or
// STATUS_UNSUCCESSFUL when err is not nil.
func replyResult(h *Handler, req *IORequest, err error) {
	status := StatusSuccess
	if err != nil {
		status = StatusUnsuccessful
	}
	replyZeroed(h, req, status, lengthField)
}

// resetState clears the state the GET IOCTLs return.
func (s *SerialDevice) resetState() uint32 {
	if status := s.setReceiveMask(false); status != StatusSuccess {
		return status
	}
	s.mu.Lock()
	s.timeouts = [20]byte{}
	s.timeoutsSet = false
	s.chars = [6]byte{}
	s.mu.Unlock()
	return StatusSuccess
}

// Shared IOCTL handlers — no platform-specific code.

// setChars remembers the fields the host cannot store only after the
// driver has accepted the characters it does support.
func (s *SerialDevice) setChars(fd uintptr, input []byte) uint32 {
	if len(input) != 6 {
		return StatusInvalidParameter
	}
	chars := [6]byte(input)
	if err := setPortChars(fd, chars); err != nil {
		return StatusUnsuccessful
	}
	s.mu.Lock()
	s.chars = chars
	s.mu.Unlock()
	return StatusSuccess
}

// readChars combines locally stored characters with the live settings.
func (s *SerialDevice) readChars(fd uintptr) ([]byte, error) {
	s.mu.Lock()
	chars := s.chars
	s.mu.Unlock()
	return readPortChars(fd, chars)
}

// setHandflow validates SERIAL_HANDFLOW before changing either the
// terminal or its modem lines. Neither backend supports DCD flow control
// or break substitution. Caller holds s.life.
func (s *SerialDevice) setHandflow(fd uintptr, input []byte) uint32 {
	if len(input) != 16 {
		return StatusInvalidParameter
	}
	control, replace := binary.LittleEndian.Uint32(input), binary.LittleEndian.Uint32(input[4:])
	// SERIAL_CONTROL_INVALID and SERIAL_FLOW_INVALID in ntddser.h.
	if control&0x7fffff84 != 0 || replace&0x7fffff20 != 0 || control&serialDTRMask == serialDTRMask {
		return StatusInvalidParameter
	}
	if control&serialDCDHandshake != 0 || replace&serialBreakChar != 0 {
		return StatusNotSupported
	}
	return s.applyHandflow(fd, input)
}

// ioctlSetTimeouts applies the serial timeouts to the port and stores
// them for reads, writes and GET_TIMEOUTS. Like the Windows serial
// driver, it refuses a short buffer and a MAXULONG read interval,
// multiplier and constant together; a port that refuses the timeouts
// keeps the earlier ones.
func (s *SerialDevice) ioctlSetTimeouts(h *Handler, req *IORequest, input []byte, fd uintptr) {
	if len(input) < 20 {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	raw := [20]byte(input[:20])
	t := parseTimeouts(raw)
	if t.readInterval == math.MaxUint32 && t.readMultiplier == math.MaxUint32 && t.readConstant == math.MaxUint32 {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	if err := applyTimeouts(fd, t); err != nil {
		s.log.LogAttrs(context.Background(), slog.LevelWarn, "serial timeouts refused", slog.Any("err", err))
		replyResult(h, req, err)
		return
	}
	s.mu.Lock()
	s.timeouts, s.timeoutsSet = raw, true
	s.mu.Unlock()
	replyZeroed(h, req, StatusSuccess, lengthField)
}

// ioctlGetTimeouts returns the stored serial timeouts.
func (s *SerialDevice) ioctlGetTimeouts(h *Handler, req *IORequest) {
	s.mu.Lock()
	t := s.timeouts
	s.mu.Unlock()
	var out [4 + 20]byte
	binary.LittleEndian.PutUint32(out[0:4], 20)
	copy(out[4:], t[:])
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out[:])
}

// ioctlGetProperties returns fixed SERIAL_COMMPROP (MS-RDPESP).
func (s *SerialDevice) ioctlGetProperties(h *Handler, req *IORequest) {
	const propsLen = 64
	var out [4 + propsLen]byte
	binary.LittleEndian.PutUint32(out[0:4], propsLen)
	// PacketLength(2)
	binary.LittleEndian.PutUint16(out[4:6], propsLen)
	// PacketVersion(2)
	binary.LittleEndian.PutUint16(out[6:8], 2)
	// ServiceMask(4) = SERIAL_SP_SERIALCOMM
	binary.LittleEndian.PutUint32(out[8:12], 0x00000001)
	// MaxTxQueue(4)
	binary.LittleEndian.PutUint32(out[16:20], 0)
	// MaxRxQueue(4)
	binary.LittleEndian.PutUint32(out[20:24], 0)
	// MaxBaud(4) = SERIAL_BAUD_115200
	binary.LittleEndian.PutUint32(out[24:28], 0x00020000)
	// ProvSubType(4) = SERIAL_SP_RS232
	binary.LittleEndian.PutUint32(out[28:32], 0x00000001)
	// ProvCapabilities(4) = DTR/RTS/RLSD/PARITY/XONXOFF/SETTABLE_*
	binary.LittleEndian.PutUint32(out[32:36], 0x000001FF)
	// SettableParams(4)
	binary.LittleEndian.PutUint32(out[36:40], 0x0000007F)
	// SettableBaud(4) = common baud rates
	binary.LittleEndian.PutUint32(out[40:44], 0x0007FFFF)
	// SettableData(2) = 5,6,7,8 bit
	binary.LittleEndian.PutUint16(out[44:46], 0x000F)
	// SettableStopParity(2)
	binary.LittleEndian.PutUint16(out[46:48], 0x1F07)
	// CurrentTxQueue(4)
	binary.LittleEndian.PutUint32(out[48:52], 0)
	// CurrentRxQueue(4)
	binary.LittleEndian.PutUint32(out[52:56], 0)
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out[:])
}

// serialRXChar is SERIAL_EV_RXCHAR, the arrival of input on the port.
const serialRXChar uint32 = 1

// ioctlSetWaitMask rejects unsupported bits without disturbing a pending
// wait. A valid SET, even with the same mask, ends that wait with zero.
func (s *SerialDevice) ioctlSetWaitMask(h *Handler, req *IORequest, input []byte) {
	if len(input) != 4 || binary.LittleEndian.Uint32(input)&^serialRXChar != 0 {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	status := s.setReceiveMask(binary.LittleEndian.Uint32(input) != 0)
	replyZeroed(h, req, status, lengthField)
}

// ioctlMask checks the output capacity before reporting or consuming
// an event. Caller holds s.life.
func (s *SerialDevice) ioctlMask(h *Handler, req *IORequest, wait bool) {
	if binary.LittleEndian.Uint32(req.Payload) < 4 || wait && s.events == nil {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	if wait {
		s.waitForInput(h, req)
		return
	}
	var mask uint32
	if s.events != nil {
		mask = serialRXChar
	}
	replyMask(h, req.DeviceID, req.CompletionID, mask)
}

// replyMask returns the four-byte mask for GET_WAIT_MASK or WAIT_ON_MASK.
func replyMask(h *Handler, device, completion, mask uint32) {
	var out [8]byte
	binary.LittleEndian.PutUint32(out[:4], 4)
	binary.LittleEndian.PutUint32(out[4:], mask)
	h.sendIOCompletion(device, completion, StatusSuccess, out[:])
}

// ioctlConfigSize returns 0 (no driver-specific config).
func (s *SerialDevice) ioctlConfigSize(h *Handler, req *IORequest) {
	var out [4 + 4]byte
	binary.LittleEndian.PutUint32(out[0:4], 4)
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out[:])
}
