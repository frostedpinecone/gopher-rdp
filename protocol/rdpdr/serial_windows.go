//go:build windows

package rdpdr

import (
	"encoding/binary"
	"errors"
	"math"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// kernel32 and the serial communication functions the Windows port calls.
var (
	kernel32               = syscall.NewLazyDLL("kernel32.dll")
	procSetCommState       = kernel32.NewProc("SetCommState")
	procGetCommState       = kernel32.NewProc("GetCommState")
	procSetCommTimeouts    = kernel32.NewProc("SetCommTimeouts")
	procSetupComm          = kernel32.NewProc("SetupComm")
	procEscapeCommFunction = kernel32.NewProc("EscapeCommFunction")
	procPurgeComm          = kernel32.NewProc("PurgeComm")
	procGetCommModemStatus = kernel32.NewProc("GetCommModemStatus")
	procClearCommError     = kernel32.NewProc("ClearCommError")
	procTransmitCommChar   = kernel32.NewProc("TransmitCommChar")
)

// EscapeCommFunction constants
const (
	escSetXoff  = 1
	escSetXon   = 2
	escSetRts   = 3
	escClrRts   = 4
	escSetDtr   = 5
	escClrDtr   = 6
	escSetBreak = 8
	escClrBreak = 9
)

// commTimeouts represents Win32 COMMTIMEOUTS.
type commTimeouts struct {
	ReadIntervalTimeout         uint32
	ReadTotalTimeoutMultiplier  uint32
	ReadTotalTimeoutConstant    uint32
	WriteTotalTimeoutMultiplier uint32
	WriteTotalTimeoutConstant   uint32
}

// comstat represents Win32 COMSTAT.
type comstat struct {
	Flags    uint32
	CbInQue  uint32
	CbOutQue uint32
}

// getCommState reads the port's DCB.
func getCommState(h syscall.Handle, d *dcb) error {
	r, _, e := procGetCommState.Call(uintptr(h), uintptr(unsafe.Pointer(d)))
	if r == 0 {
		return e
	}
	return nil
}

// setCommState writes the port's DCB.
func setCommState(h syscall.Handle, d *dcb) error {
	r, _, e := procSetCommState.Call(uintptr(h), uintptr(unsafe.Pointer(d)))
	if r == 0 {
		return e
	}
	return nil
}

// setCommTimeoutsWin sets the port's read and write timeouts.
func setCommTimeoutsWin(h syscall.Handle, t *commTimeouts) error {
	r, _, e := procSetCommTimeouts.Call(uintptr(h), uintptr(unsafe.Pointer(t)))
	if r == 0 {
		return e
	}
	return nil
}

// setupComm sets the driver's input and output queue sizes.
func setupComm(h syscall.Handle, inQueue, outQueue uint32) error {
	r, _, e := procSetupComm.Call(uintptr(h), uintptr(inQueue), uintptr(outQueue))
	if r == 0 {
		return e
	}
	return nil
}

// escapeCommFunction runs an EscapeCommFunction action, such as
// raising DTR or starting a break.
func escapeCommFunction(h syscall.Handle, fn uint32) error {
	r, _, e := procEscapeCommFunction.Call(uintptr(h), uintptr(fn))
	if r == 0 {
		return e
	}
	return nil
}

// purgeComm discards the port's queued data, as flags select.
func purgeComm(h syscall.Handle, flags uint32) error {
	r, _, e := procPurgeComm.Call(uintptr(h), uintptr(flags))
	if r == 0 {
		return e
	}
	return nil
}

// getCommModemStatus returns the modem status register bits.
func getCommModemStatus(h syscall.Handle) (uint32, error) {
	var status uint32
	r, _, e := procGetCommModemStatus.Call(uintptr(h), uintptr(unsafe.Pointer(&status)))
	if r == 0 {
		return 0, e
	}
	return status, nil
}

// clearCommError returns and clears the port's error flags, with its
// queue sizes.
func clearCommError(h syscall.Handle) (uint32, comstat, error) {
	var errors uint32
	var cs comstat
	r, _, e := procClearCommError.Call(uintptr(h), uintptr(unsafe.Pointer(&errors)), uintptr(unsafe.Pointer(&cs)))
	if r == 0 {
		return 0, cs, e
	}
	return errors, cs, nil
}

// transmitCommChar sends one character ahead of any queued data.
func transmitCommChar(h syscall.Handle, ch byte) error {
	r, _, e := procTransmitCommChar.Call(uintptr(h), uintptr(ch))
	if r == 0 {
		return e
	}
	return nil
}

// SerialDevice represents a redirected serial port.
type SerialDevice struct {
	port
	serialState
}

// readDCB reads the port's DCB.
func readDCB(handle syscall.Handle) (dcb, error) {
	d := dcb{DCBlength: uint32(unsafe.Sizeof(dcb{}))}
	err := getCommState(handle, &d)
	return d, err
}

// updateDCB reads the port's DCB, applies change and writes it back.
func updateDCB(handle syscall.Handle, change func(*dcb)) error {
	d, err := readDCB(handle)
	if err != nil {
		return err
	}
	change(&d)
	return setCommState(handle, &d)
}

// openPort opens the serial device at 9600 8N1, with timeouts that make
// a read return what has arrived at once. Caller holds s.mu.
func (s *SerialDevice) openPort() (uintptr, error) {
	handle, err := openDevice(s.path, syscall.FILE_FLAG_OVERLAPPED)
	if err != nil {
		return invalidPortHandle, err
	}
	// Best effort: a port that refuses keeps its own settings.
	_ = updateDCB(handle, (*dcb).reset)
	if s.timeoutsSet {
		_ = applyTimeouts(uintptr(handle), parseTimeouts(s.timeouts))
	} else {
		_ = setCommTimeoutsWin(handle, &openTimeouts)
	}
	return uintptr(handle), nil
}

// openTimeouts make a read return what has arrived at once, until the
// server sets its own.
var openTimeouts = commTimeouts{ReadIntervalTimeout: math.MaxUint32}

// applyTimeouts sets the port's native timeouts, whose fields are those
// of SERIAL_TIMEOUTS.
func applyTimeouts(fd uintptr, t serialTimeouts) error {
	return setCommTimeoutsWin(syscall.Handle(fd), &commTimeouts{
		ReadIntervalTimeout:         t.readInterval,
		ReadTotalTimeoutMultiplier:  t.readMultiplier,
		ReadTotalTimeoutConstant:    t.readConstant,
		WriteTotalTimeoutMultiplier: t.writeMultiplier,
		WriteTotalTimeoutConstant:   t.writeConstant,
	})
}

// timedRead reads with the port's native timeouts. Windows completes a
// read they cut short as a success, so a short read under timeouts the
// server set, other than an immediate one or one that returns on its
// first byte, is reported with STATUS_TIMEOUT, as the serial driver
// reports it.
func (s *SerialDevice) timedRead(ph portHandle, buf []byte) (int, uint32) {
	s.mu.Lock()
	t, set := parseTimeouts(s.timeouts), s.timeoutsSet
	s.mu.Unlock()
	n, err := s.serialIO(ph, buf, false)
	if errors.Is(err, windows.ERROR_OPERATION_ABORTED) {
		return 0, StatusCancelled
	}
	if err != nil && n == 0 {
		return 0, StatusUnsuccessful
	}
	if !set || n == len(buf) {
		return n, StatusSuccess
	}
	if plan := t.readPlan(length32(buf)); plan.immediate || plan.firstByte && n > 0 {
		return n, StatusSuccess
	}
	return n, StatusTimeout
}

// timedWrite writes with the port's native timeouts. Under a write limit
// the server set, a short write is the limit passing: it is not retried
// and is reported with STATUS_TIMEOUT.
func (s *SerialDevice) timedWrite(ph portHandle, data []byte) (int, uint32) {
	s.mu.Lock()
	t, set := parseTimeouts(s.timeouts), s.timeoutsSet
	s.mu.Unlock()
	limited := set && t.writeLimit(length32(data)) != 0
	written := 0
	for written < len(data) {
		n, err := s.serialIO(ph, data[written:], true)
		written += n
		switch {
		case errors.Is(err, windows.ERROR_OPERATION_ABORTED):
			return written, StatusCancelled
		case written == 0 && (err != nil || !limited):
			return 0, StatusUnsuccessful
		case limited && written < len(data):
			return written, StatusTimeout
		case err != nil || n == 0:
			return written, StatusSuccess
		}
	}
	return written, StatusSuccess
}

// portIOCTL answers the IOCTLs that read or change the port, and returns
// false for any other.
func (s *SerialDevice) portIOCTL(h *Handler, req *IORequest, ioctl uint32, input []byte, fd uintptr) bool {
	handle := syscall.Handle(fd)
	return s.lineIOCTL(h, req, ioctl, input, handle) || s.signalIOCTL(h, req, ioctl, input, handle)
}

// lineIOCTL answers the IOCTLs for the line's settings: baud rate, line
// control, queue sizes and reset. It returns false for any other.
func (s *SerialDevice) lineIOCTL(h *Handler, req *IORequest, ioctl uint32, input []byte, handle syscall.Handle) bool {
	switch ioctl {
	case ioctlSerialSetBaudRate:
		if len(input) < 4 {
			replyZeroed(h, req, StatusInvalidParameter, lengthField)
			break
		}
		baud := binary.LittleEndian.Uint32(input[0:4])
		replyResult(h, req, updateDCB(handle, func(d *dcb) { d.BaudRate = baud }))
	case ioctlSerialGetBaudRate:
		s.replyDCB(h, req, handle, func(d *dcb) []byte { return binary.LittleEndian.AppendUint32(nil, d.BaudRate) })
	case ioctlSerialSetLineControl:
		if len(input) < 3 {
			replyZeroed(h, req, StatusInvalidParameter, lengthField)
			break
		}
		replyResult(h, req, updateDCB(handle, func(d *dcb) { d.applyLineControl(input[0], input[1], input[2]) }))
	case ioctlSerialGetLineControl:
		s.replyDCB(h, req, handle, (*dcb).lineControl)
	case ioctlSerialSetQueueSize:
		s.ioctlSetQueueSize(h, req, input, handle)
	case ioctlSerialResetDevice:
		s.ioctlResetDevice(h, req, handle)
	default:
		return false
	}
	return true
}

// signalIOCTL answers the IOCTLs that drive or read the port's signals:
// the DTR and RTS lines, break, XON and XOFF, purges, modem status and
// immediate characters. It returns false for any other.
func (s *SerialDevice) signalIOCTL(h *Handler, req *IORequest, ioctl uint32, input []byte, handle syscall.Handle) bool {
	switch ioctl {
	case ioctlSerialSetDTR:
		replyResult(h, req, escapeCommFunction(handle, escSetDtr))
	case ioctlSerialClrDTR:
		replyResult(h, req, escapeCommFunction(handle, escClrDtr))
	case ioctlSerialSetRTS:
		replyResult(h, req, escapeCommFunction(handle, escSetRts))
	case ioctlSerialClrRTS:
		replyResult(h, req, escapeCommFunction(handle, escClrRts))
	case ioctlSerialSetBreakOn:
		replyResult(h, req, escapeCommFunction(handle, escSetBreak))
	case ioctlSerialSetBreakOff:
		replyResult(h, req, escapeCommFunction(handle, escClrBreak))
	case ioctlSerialSetXoff:
		replyResult(h, req, escapeCommFunction(handle, escSetXoff))
	case ioctlSerialSetXon:
		replyResult(h, req, escapeCommFunction(handle, escSetXon))
	case ioctlSerialPurge:
		if len(input) < 4 {
			replyZeroed(h, req, StatusInvalidParameter, lengthField)
			break
		}
		flags := binary.LittleEndian.Uint32(input[0:4])
		s.mu.Lock()
		err := purgeComm(handle, flags)
		if err == nil && flags&serialPurgeTxAbort != 0 {
			s.writeCancels++
		}
		if err == nil && flags&serialPurgeRxAbort != 0 {
			s.readAborts++
		}
		s.mu.Unlock()
		replyResult(h, req, err)
	case ioctlSerialGetModemStatus:
		msr, err := getCommModemStatus(handle)
		if err != nil {
			replyZeroed(h, req, StatusUnsuccessful, lengthField)
			break
		}
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, withLength(binary.LittleEndian.AppendUint32(nil, msr)))
	case ioctlSerialImmediateChar:
		if len(input) == 0 {
			replyZeroed(h, req, StatusSuccess, lengthField)
			break
		}
		replyResult(h, req, transmitCommChar(handle, input[0]))
	default:
		return false
	}
	return true
}

// replyDCB answers with value of the port's DCB, or fails when the DCB
// cannot be read.
func (s *SerialDevice) replyDCB(h *Handler, req *IORequest, handle syscall.Handle, value func(*dcb) []byte) {
	d, err := readDCB(handle)
	if err != nil {
		replyZeroed(h, req, StatusUnsuccessful, lengthField)
		return
	}
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, withLength(value(&d)))
}

// readModemLines queries the current DTR and RTS levels. In handshake
// and toggle modes, the driver controls the lines between requests.
// Caller holds s.life to keep the handle open until the query completes.
func readModemLines(fd uintptr) ([]byte, error) {
	handle := windows.Handle(fd)
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = windows.CloseHandle(event) }()
	ov := windows.Overlapped{HEvent: event}
	var levels [4]byte
	var pins runtime.Pinner
	pins.Pin(&ov)
	pins.Pin(&levels)
	defer pins.Unpin()
	var n uint32
	err = windows.DeviceIoControl(handle, ioctlSerialGetDTRRTS, nil, 0, &levels[0], 4, &n, &ov)
	if err == nil || errors.Is(err, windows.ERROR_IO_PENDING) {
		err = windows.GetOverlappedResult(handle, &ov, &n, true)
	}
	if err != nil {
		return nil, err
	}
	if n != 4 {
		return nil, windows.ERROR_INVALID_DATA
	}
	return levels[:], nil
}

// setPortChars applies the SERIAL_CHARS fields the DCB supports.
func setPortChars(fd uintptr, chars [6]byte) error {
	return updateDCB(syscall.Handle(fd), func(d *dcb) { d.applyChars(chars[:]) })
}

// readPortChars adds the stored break character to the driver's settings.
func readPortChars(fd uintptr, chars [6]byte) ([]byte, error) {
	d, err := readDCB(syscall.Handle(fd))
	if err != nil {
		return nil, err
	}
	return d.chars(chars[2]), nil
}

// applyHandflow updates the port only after the common mode checks.
func (s *SerialDevice) applyHandflow(fd uintptr, input []byte) uint32 {
	err := updateDCB(syscall.Handle(fd), func(d *dcb) { d.applyHandflow(input) })
	if err != nil {
		return StatusUnsuccessful
	}
	return StatusSuccess
}

// readHandflow reports the accepted driver settings.
func (s *SerialDevice) readHandflow(fd uintptr) ([]byte, error) {
	d, err := readDCB(syscall.Handle(fd))
	if err != nil {
		return nil, err
	}
	return d.handflow(), nil
}

// ioctlSetQueueSize sets the driver's queue sizes from a
// SERIAL_QUEUE_SIZE: InSize and OutSize.
func (s *SerialDevice) ioctlSetQueueSize(h *Handler, req *IORequest, input []byte, handle syscall.Handle) {
	if len(input) < 8 {
		replyZeroed(h, req, StatusSuccess, lengthField)
		return
	}
	replyResult(h, req, setupComm(handle, binary.LittleEndian.Uint32(input[0:4]), binary.LittleEndian.Uint32(input[4:8])))
}

// readCommStatus returns a SERIAL_STATUS: Errors, HoldReasons,
// AmountInInQueue, AmountInOutQueue, EofReceived and WaitForImmediate,
// 18 bytes, from ClearCommError.
func (s *SerialDevice) readCommStatus(fd uintptr) ([]byte, error) {
	errs, cs, err := clearCommError(syscall.Handle(fd))
	if err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	status := le.AppendUint32(le.AppendUint32(le.AppendUint32(le.AppendUint32(nil, errs), 0), cs.CbInQue), cs.CbOutQue)
	return append(status, 0, 0), nil
}

// ioctlResetDevice restores 9600 8N1 and immediate reads. Keep the
// previous settings to undo a partial reset if the driver is still
// reachable. resetState changes the wait mask before clearing the cache.
func (s *SerialDevice) ioctlResetDevice(h *Handler, req *IORequest, handle syscall.Handle) {
	before, err := readDCB(handle)
	var timeouts windows.CommTimeouts
	if err != nil || windows.GetCommTimeouts(windows.Handle(handle), &timeouts) != nil {
		replyZeroed(h, req, StatusUnsuccessful, lengthField)
		return
	}
	next := before
	next.reset()
	if err := setCommState(handle, &next); err != nil {
		replyZeroed(h, req, StatusUnsuccessful, lengthField)
		return
	}
	if err := setCommTimeoutsWin(handle, &openTimeouts); err != nil {
		_ = setCommState(handle, &before)
		replyZeroed(h, req, StatusUnsuccessful, lengthField)
		return
	}
	status := s.resetState()
	if status != StatusSuccess {
		_ = windows.SetCommTimeouts(windows.Handle(handle), &timeouts)
		_ = setCommState(handle, &before)
	}
	replyZeroed(h, req, status, lengthField)
}
