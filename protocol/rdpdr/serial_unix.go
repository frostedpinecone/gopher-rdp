//go:build !windows

package rdpdr

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"syscall"
	"time"
	"unsafe"
)

// termios values the syscall package lacks. The values in this file are
// Linux's; macOS uses other ioctl numbers and flags.
const (
	// cmspar is CMSPAR: mark or space parity.
	cmspar = 0x40000000
	// crtscts is CRTSCTS: RTS/CTS flow control.
	crtscts = 0x80000000
)

// Termios speeds, the CBAUD values of c_cflag.
const (
	b50     = 0x1
	b75     = 0x2
	b110    = 0x3
	b134    = 0x4
	b150    = 0x5
	b200    = 0x6
	b300    = 0x7
	b600    = 0x8
	b1200   = 0x9
	b1800   = 0xA
	b2400   = 0xB
	b4800   = 0xC
	b9600   = 0xD
	b19200  = 0xE
	b38400  = 0xF
	b57600  = 0x1001
	b115200 = 0x1002
	b230400 = 0x1003
	b460800 = 0x1004
)

// Modem line bits (TIOCM_*).
const (
	tiocmDTR = 0x002
	tiocmRTS = 0x004
	tiocmCTS = 0x020
	tiocmDSR = 0x100
	tiocmRNG = 0x080
	tiocmDCD = 0x040
)

// ioctl requests, named after their C macros.
const (
	tiocmGet = 0x5415 // TIOCMGET
	tiocmBis = 0x5416 // TIOCMBIS
	tiocmBic = 0x5417 // TIOCMBIC
	tiocSBrk = 0x5427 // TIOCSBRK
	tiocCBrk = 0x5428 // TIOCCBRK
	tiocInQ  = 0x541B // TIOCINQ
	tiocOutQ = 0x5411 // TIOCOUTQ
	tcGetS   = 0x5401 // TCGETS
	tcSetS   = 0x5402 // TCSETS
	tcFlsh   = 0x540B // TCFLSH
	tcXonC   = 0x540A // TCXONC
)

// tcflow actions and tcflush queues.
const (
	tcioff   = 2 // TCIOFF: send the stop character
	tcion    = 3 // TCION: send the start character
	tciflush = 0 // TCIFLUSH: discard received data
	tcoflush = 1 // TCOFLUSH: discard data not yet sent
)

// Windows modem status register bits (SERIAL_MSR_*), which
// GET_MODEMSTATUS returns.
const (
	msrCTSOn  = 0x10
	msrDSROn  = 0x20
	msrRingOn = 0x40
	msrDCDOn  = 0x80
)

// Windows SERIAL_PURGE flags.
const (
	serialPurgeTxAbort = 0x00000001
	serialPurgeRxAbort = 0x00000002
	serialPurgeTxClear = 0x00000004
	serialPurgeRxClear = 0x00000008
)

// SerialDevice represents a redirected serial port.
type SerialDevice struct {
	port
	serialState
}

// sysIoctl runs an ioctl request on fd with arg.
func sysIoctl(fd int, req, arg uintptr) error {
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, arg); errno != 0 {
		return errno
	}
	return nil
}

// tcgetattr reads fd's terminal settings.
func tcgetattr(fd int, t *syscall.Termios) error {
	return sysIoctl(fd, tcGetS, uintptr(unsafe.Pointer(t)))
}

// tcsetattr changes fd's terminal settings at once.
func tcsetattr(fd int, t *syscall.Termios) error {
	return sysIoctl(fd, tcSetS, uintptr(unsafe.Pointer(t)))
}

// ioctlInt runs an ioctl request whose argument points to an int.
func ioctlInt(fd int, req uintptr, val int) error {
	return sysIoctl(fd, req, uintptr(unsafe.Pointer(&val)))
}

// ioctlGetInt runs an ioctl request that returns an int.
func ioctlGetInt(fd int, req uintptr) (int, error) {
	var val int
	err := sysIoctl(fd, req, uintptr(unsafe.Pointer(&val)))
	return val, err
}

// updateTermios reads fd's terminal settings, applies change and writes
// them back.
func updateTermios(fd int, change func(*syscall.Termios)) error {
	var t syscall.Termios
	if err := tcgetattr(fd, &t); err != nil {
		return err
	}
	change(&t)
	return tcsetattr(fd, &t)
}

// openPort opens the serial device without making it the controlling
// terminal and sets it to raw 9600 8N1. The descriptor stays
// non-blocking and is owned by a file in Go's poller, so that reads and
// writes can wait with deadlines. Caller holds s.mu.
func (s *SerialDevice) openPort() (uintptr, error) {
	fd, err := syscall.Open(s.path, syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return invalidPortHandle, err
	}
	resetTermios(fd)
	s.file = os.NewFile(uintptr(fd), s.path)
	return uintptr(fd), nil
}

// applyTimeouts accepts any timeouts: timedRead and timedWrite follow
// them.
func applyTimeouts(uintptr, serialTimeouts) error { return nil }

// timedRead reads into buf as the server's timeouts say, and before it
// has set any, returns what arrives once at least one byte has.
func (s *SerialDevice) timedRead(ph portHandle, buf []byte) (int, uint32) {
	s.mu.Lock()
	t, set := parseTimeouts(s.timeouts), s.timeoutsSet
	s.mu.Unlock()
	if ph.file == nil {
		return 0, StatusUnsuccessful
	}
	plan := readPlan{firstByte: true}
	if set {
		plan = t.readPlan(length32(buf))
	}
	if plan.immediate {
		n, err := syscall.Read(int(ph.fd), buf)
		switch {
		case errors.Is(err, syscall.EAGAIN):
			return 0, StatusSuccess
		case err != nil:
			return 0, StatusUnsuccessful
		}
		return max(n, 0), StatusSuccess
	}
	return readWithin(ph.file, buf, plan)
}

// readWithin reads into buf until it is full, a limit of plan passes, or,
// with firstByte, anything has arrived. A passed limit completes the read
// with STATUS_TIMEOUT and the bytes read so far, as the Windows serial
// driver does.
func readWithin(f *os.File, buf []byte, plan readPlan) (int, uint32) {
	var total time.Time
	if plan.total > 0 {
		total = time.Now().Add(plan.total)
	}
	got := 0
	for got < len(buf) {
		deadline := total
		if next := time.Now().Add(plan.interval); got > 0 && plan.interval > 0 && (deadline.IsZero() || next.Before(deadline)) {
			deadline = next
		}
		if err := f.SetReadDeadline(deadline); err != nil {
			return got, StatusUnsuccessful
		}
		n, err := f.Read(buf[got:])
		got += n
		switch {
		case errors.Is(err, os.ErrDeadlineExceeded):
			return got, StatusTimeout
		case errors.Is(err, io.EOF):
			return got, StatusSuccess
		case err != nil && got == 0:
			return 0, StatusUnsuccessful
		case err != nil || plan.firstByte:
			return got, StatusSuccess
		}
	}
	return got, StatusSuccess
}

// timedWrite writes data within the server's write limit, if it set one,
// and completes a write the limit cut short with STATUS_TIMEOUT.
func (s *SerialDevice) timedWrite(ph portHandle, data []byte) (int, uint32) {
	s.mu.Lock()
	t, set := parseTimeouts(s.timeouts), s.timeoutsSet
	s.mu.Unlock()
	f := ph.file
	if f == nil {
		return 0, StatusUnsuccessful
	}
	var deadline time.Time
	if limit := t.writeLimit(length32(data)); set && limit > 0 {
		deadline = time.Now().Add(limit)
	}
	if err := f.SetWriteDeadline(deadline); err != nil {
		return 0, StatusUnsuccessful
	}
	n, err := f.Write(data)
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		return n, StatusTimeout
	case err != nil && n == 0:
		return 0, StatusUnsuccessful
	}
	return n, StatusSuccess
}

// resetTermios sets the terminal to 9600/8N1 raw mode, reading at least
// one byte. It is best effort: a port that refuses keeps its settings.
func resetTermios(fd int) {
	_ = updateTermios(fd, func(t *syscall.Termios) {
		t.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP |
			syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
		t.Oflag &^= syscall.OPOST
		t.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
		t.Cflag &^= syscall.CSIZE | syscall.PARENB
		t.Cflag |= syscall.CS8 | syscall.CLOCAL | syscall.CREAD
		setTermiosSpeed(t, b9600)
		t.Cc[syscall.VMIN] = 1
		t.Cc[syscall.VTIME] = 0
	})
}

// portIOCTL answers the IOCTLs that read or change the port, and returns
// false for any other.
func (s *SerialDevice) portIOCTL(h *Handler, req *IORequest, ioctl uint32, input []byte, handle uintptr) bool {
	fd := int(handle)
	return s.lineIOCTL(h, req, ioctl, input, fd) || s.signalIOCTL(h, req, ioctl, input, fd)
}

// lineIOCTL answers the IOCTLs for the line's settings: baud rate, line
// control, special characters, flow control, queue sizes, status and
// reset. It returns false for any other.
func (s *SerialDevice) lineIOCTL(h *Handler, req *IORequest, ioctl uint32, input []byte, fd int) bool {
	switch ioctl {
	case ioctlSerialSetBaudRate:
		s.ioctlSetBaudRate(h, req, input, fd)
	case ioctlSerialGetBaudRate:
		s.ioctlGetBaudRate(h, req, fd)
	case ioctlSerialSetLineControl:
		s.ioctlSetLineControl(h, req, input, fd)
	case ioctlSerialGetLineControl:
		s.ioctlGetLineControl(h, req, fd)
	case ioctlSerialSetChars:
		s.ioctlSetChars(h, req, input, fd)
	case ioctlSerialGetChars:
		s.ioctlGetChars(h, req, fd)
	case ioctlSerialSetHandflow:
		s.ioctlSetHandflow(h, req, input, fd)
	case ioctlSerialGetHandflow:
		s.ioctlGetHandflow(h, req, fd)
	case ioctlSerialSetQueueSize:
		replyZeroed(h, req, StatusSuccess, lengthField) // the kernel sizes its own buffers
	case ioctlSerialGetCommStatus:
		s.ioctlGetCommStatus(h, req, fd)
	case ioctlSerialResetDevice:
		resetTermios(fd)
		s.resetState()
		replyZeroed(h, req, StatusSuccess, lengthField)
	default:
		return false
	}
	return true
}

// signalIOCTL answers the IOCTLs that drive or read the port's signals:
// the DTR and RTS lines, break, XON and XOFF, purges, modem status and
// immediate characters. It returns false for any other.
func (s *SerialDevice) signalIOCTL(h *Handler, req *IORequest, ioctl uint32, input []byte, fd int) bool {
	switch ioctl {
	case ioctlSerialSetDTR:
		replyResult(h, req, ioctlInt(fd, tiocmBis, tiocmDTR))
	case ioctlSerialClrDTR:
		replyResult(h, req, ioctlInt(fd, tiocmBic, tiocmDTR))
	case ioctlSerialSetRTS:
		replyResult(h, req, ioctlInt(fd, tiocmBis, tiocmRTS))
	case ioctlSerialClrRTS:
		replyResult(h, req, ioctlInt(fd, tiocmBic, tiocmRTS))
	case ioctlSerialSetBreakOn:
		replyResult(h, req, sysIoctl(fd, tiocSBrk, 0))
	case ioctlSerialSetBreakOff:
		replyResult(h, req, sysIoctl(fd, tiocCBrk, 0))
	case ioctlSerialSetXoff:
		replyResult(h, req, sysIoctl(fd, tcXonC, tcioff))
	case ioctlSerialSetXon:
		replyResult(h, req, sysIoctl(fd, tcXonC, tcion))
	case ioctlSerialPurge:
		s.ioctlPurge(h, req, input, fd)
	case ioctlSerialGetModemStatus:
		s.ioctlGetModemStatus(h, req, fd)
	case ioctlSerialGetDTRRTS:
		s.ioctlGetDTRRTS(h, req, fd)
	case ioctlSerialImmediateChar:
		s.ioctlImmediateChar(h, req, input)
	default:
		return false
	}
	return true
}

// baudToSpeed maps Windows baud rates to termios speed constants.
func baudToSpeed(baud uint32) uint32 {
	switch baud {
	case 50:
		return b50
	case 75:
		return b75
	case 110:
		return b110
	case 134:
		return b134
	case 150:
		return b150
	case 200:
		return b200
	case 300:
		return b300
	case 600:
		return b600
	case 1200:
		return b1200
	case 1800:
		return b1800
	case 2400:
		return b2400
	case 4800:
		return b4800
	case 9600:
		return b9600
	case 19200:
		return b19200
	case 38400:
		return b38400
	case 57600:
		return b57600
	case 115200:
		return b115200
	case 230400:
		return b230400
	case 460800:
		return b460800
	default:
		return b9600
	}
}

// speedToBaud maps termios speed constants to Windows baud rates.
func speedToBaud(speed uint32) uint32 {
	switch speed {
	case b50:
		return 50
	case b75:
		return 75
	case b110:
		return 110
	case b134:
		return 134
	case b150:
		return 150
	case b200:
		return 200
	case b300:
		return 300
	case b600:
		return 600
	case b1200:
		return 1200
	case b1800:
		return 1800
	case b2400:
		return 2400
	case b4800:
		return 4800
	case b9600:
		return 9600
	case b19200:
		return 19200
	case b38400:
		return 38400
	case b57600:
		return 57600
	case b115200:
		return 115200
	case b230400:
		return 230400
	case b460800:
		return 460800
	default:
		return 9600
	}
}

// ioctlSetBaudRate sets the port's speed; an unknown rate becomes 9600.
func (s *SerialDevice) ioctlSetBaudRate(h *Handler, req *IORequest, input []byte, fd int) {
	if len(input) < 4 {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	speed := baudToSpeed(binary.LittleEndian.Uint32(input[0:4]))
	replyResult(h, req, updateTermios(fd, func(t *syscall.Termios) { setTermiosSpeed(t, speed) }))
}

// ioctlGetBaudRate returns the port's speed.
func (s *SerialDevice) ioctlGetBaudRate(h *Handler, req *IORequest, fd int) {
	var t syscall.Termios
	if err := tcgetattr(fd, &t); err != nil {
		replyZeroed(h, req, StatusUnsuccessful, lengthField)
		return
	}
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess,
		withLength(binary.LittleEndian.AppendUint32(nil, speedToBaud(getTermiosSpeed(&t)))))
}

// ioctlSetLineControl sets the port's stop bits, parity and word length.
func (s *SerialDevice) ioctlSetLineControl(h *Handler, req *IORequest, input []byte, fd int) {
	if len(input) < 3 {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	replyResult(h, req, updateTermios(fd, func(t *syscall.Termios) { setLineControl(t, input[0], input[1], input[2]) }))
}

// ioctlGetLineControl returns the port's SERIAL_LINE_CONTROL.
func (s *SerialDevice) ioctlGetLineControl(h *Handler, req *IORequest, fd int) {
	var t syscall.Termios
	if err := tcgetattr(fd, &t); err != nil {
		replyZeroed(h, req, StatusUnsuccessful, lengthField)
		return
	}
	stopBits, parity, wordLen := lineControl(&t)
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, withLength([]byte{stopBits, parity, wordLen}))
}

// setLineControl applies a SERIAL_LINE_CONTROL to t: stop bits 0 is one
// and 2 is two, while 1.5 becomes one; parity 0 is none, 1 odd, 2 even, 3
// mark and 4 space; a word length of 5, 6 or 7 bits is kept and any
// other becomes 8.
func setLineControl(t *syscall.Termios, stopBits, parity, wordLen byte) {
	t.Cflag &^= syscall.CSTOPB | syscall.PARENB | syscall.PARODD | cmspar | syscall.CSIZE
	if stopBits == 2 {
		t.Cflag |= syscall.CSTOPB
	}
	switch parity {
	case 1:
		t.Cflag |= syscall.PARENB | syscall.PARODD
	case 2:
		t.Cflag |= syscall.PARENB
	case 3:
		t.Cflag |= syscall.PARENB | syscall.PARODD | cmspar
	case 4:
		t.Cflag |= syscall.PARENB | cmspar
	}
	switch wordLen {
	case 5:
		t.Cflag |= syscall.CS5
	case 6:
		t.Cflag |= syscall.CS6
	case 7:
		t.Cflag |= syscall.CS7
	default:
		t.Cflag |= syscall.CS8
	}
}

// lineControl returns the SERIAL_LINE_CONTROL of t, as setLineControl
// takes it.
func lineControl(t *syscall.Termios) (stopBits, parity, wordLen byte) {
	if t.Cflag&syscall.CSTOPB != 0 {
		stopBits = 2
	}
	switch {
	case t.Cflag&syscall.PARENB == 0:
		parity = 0
	case t.Cflag&cmspar != 0 && t.Cflag&syscall.PARODD != 0:
		parity = 3
	case t.Cflag&cmspar != 0:
		parity = 4
	case t.Cflag&syscall.PARODD != 0:
		parity = 1
	default:
		parity = 2
	}
	switch t.Cflag & syscall.CSIZE {
	case syscall.CS5:
		wordLen = 5
	case syscall.CS6:
		wordLen = 6
	case syscall.CS7:
		wordLen = 7
	default:
		wordLen = 8
	}
	return stopBits, parity, wordLen
}

// ioctlSetChars stores a SERIAL_CHARS and sets the port's XON and XOFF
// characters from it.
func (s *SerialDevice) ioctlSetChars(h *Handler, req *IORequest, input []byte, fd int) {
	if len(input) < 6 {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	s.mu.Lock()
	copy(s.chars[:], input[:6])
	s.mu.Unlock()
	replyResult(h, req, updateTermios(fd, func(t *syscall.Termios) {
		t.Cc[syscall.VSTART] = input[4] // XonChar
		t.Cc[syscall.VSTOP] = input[5]  // XoffChar
	}))
}

// ioctlGetChars returns the stored SERIAL_CHARS with the port's XON and
// XOFF characters.
func (s *SerialDevice) ioctlGetChars(h *Handler, req *IORequest, fd int) {
	s.mu.Lock()
	c := s.chars
	s.mu.Unlock()
	var t syscall.Termios
	if err := tcgetattr(fd, &t); err == nil {
		c[4] = t.Cc[syscall.VSTART]
		c[5] = t.Cc[syscall.VSTOP]
	}
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, withLength(c[:]))
}

// ioctlSetHandflow stores a SERIAL_HANDFLOW and applies its flow control
// to the port.
func (s *SerialDevice) ioctlSetHandflow(h *Handler, req *IORequest, input []byte, fd int) {
	if len(input) < 16 {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	s.mu.Lock()
	copy(s.handflow[:], input[:16])
	s.mu.Unlock()
	controlHS := binary.LittleEndian.Uint32(input[0:4])
	flowReplace := binary.LittleEndian.Uint32(input[4:8])
	replyResult(h, req, updateTermios(fd, func(t *syscall.Termios) { setHandflow(t, controlHS, flowReplace) }))
}

// ioctlGetHandflow returns the port's flow control as a SERIAL_HANDFLOW
// with the stored XonLimit and XoffLimit, or the stored SERIAL_HANDFLOW
// when the port's settings cannot be read.
func (s *SerialDevice) ioctlGetHandflow(h *Handler, req *IORequest, fd int) {
	s.mu.Lock()
	hf := s.handflow
	s.mu.Unlock()
	var t syscall.Termios
	if err := tcgetattr(fd, &t); err == nil {
		controlHS, flowReplace := handflow(&t)
		binary.LittleEndian.PutUint32(hf[0:4], controlHS)
		binary.LittleEndian.PutUint32(hf[4:8], flowReplace)
	}
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, withLength(hf[:]))
}

// setHandflow applies a SERIAL_HANDFLOW's ControlHandShake and
// FlowReplace to t: CTS handshaking as RTS/CTS flow control, DTR control
// as a hang-up on close, and automatic transmit and receive as XON/XOFF
// control of output and input.
func setHandflow(t *syscall.Termios, controlHS, flowReplace uint32) {
	t.Cflag &^= crtscts | syscall.HUPCL
	t.Iflag &^= syscall.IXON | syscall.IXOFF
	if controlHS&serialCTSHandshake != 0 {
		t.Cflag |= crtscts
	}
	if controlHS&serialDTRControl != 0 {
		t.Cflag |= syscall.HUPCL
	}
	if flowReplace&serialAutoTransmit != 0 {
		t.Iflag |= syscall.IXON
	}
	if flowReplace&serialAutoReceive != 0 {
		t.Iflag |= syscall.IXOFF
	}
}

// handflow returns ControlHandShake and FlowReplace for t's flow control, as
// setHandflow takes them; RTS/CTS flow control also sets RTS handshaking.
func handflow(t *syscall.Termios) (controlHS, flowReplace uint32) {
	if t.Cflag&crtscts != 0 {
		controlHS |= serialCTSHandshake
		flowReplace |= serialRTSHandshake
	}
	if t.Cflag&syscall.HUPCL != 0 {
		controlHS |= serialDTRControl
	}
	if t.Iflag&syscall.IXON != 0 {
		flowReplace |= serialAutoTransmit
	}
	if t.Iflag&syscall.IXOFF != 0 {
		flowReplace |= serialAutoReceive
	}
	return controlHS, flowReplace
}

// ioctlPurge discards received data, data not yet sent, or both, as the
// SERIAL_PURGE flags ask.
func (s *SerialDevice) ioctlPurge(h *Handler, req *IORequest, input []byte, fd int) {
	if len(input) < 4 {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	flags := binary.LittleEndian.Uint32(input[0:4])
	var errIn, errOut error
	if flags&(serialPurgeRxAbort|serialPurgeRxClear) != 0 {
		errIn = sysIoctl(fd, tcFlsh, tciflush)
	}
	if flags&(serialPurgeTxAbort|serialPurgeTxClear) != 0 {
		errOut = sysIoctl(fd, tcFlsh, tcoflush)
	}
	replyResult(h, req, errors.Join(errIn, errOut))
}

// ioctlGetModemStatus returns the CTS, DSR, ring and carrier lines as
// Windows modem status register bits.
func (s *SerialDevice) ioctlGetModemStatus(h *Handler, req *IORequest, fd int) {
	modem, err := ioctlGetInt(fd, tiocmGet)
	if err != nil {
		replyZeroed(h, req, StatusUnsuccessful, lengthField)
		return
	}
	var msr uint32
	for _, line := range []struct {
		bit int
		msr uint32
	}{{tiocmCTS, msrCTSOn}, {tiocmDSR, msrDSROn}, {tiocmRNG, msrRingOn}, {tiocmDCD, msrDCDOn}} {
		if modem&line.bit != 0 {
			msr |= line.msr
		}
	}
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, withLength(binary.LittleEndian.AppendUint32(nil, msr)))
}

// ioctlGetDTRRTS returns the DTR and RTS lines as the SERIAL_DTR_STATE and
// SERIAL_RTS_STATE bits.
func (s *SerialDevice) ioctlGetDTRRTS(h *Handler, req *IORequest, fd int) {
	modem, err := ioctlGetInt(fd, tiocmGet)
	if err != nil {
		replyZeroed(h, req, StatusUnsuccessful, lengthField)
		return
	}
	var flags uint32
	if modem&tiocmDTR != 0 {
		flags |= serialDTRState
	}
	if modem&tiocmRTS != 0 {
		flags |= serialRTSState
	}
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, withLength(binary.LittleEndian.AppendUint32(nil, flags)))
}

// ioctlGetCommStatus returns a SERIAL_STATUS: Errors, HoldReasons,
// AmountInInQueue, AmountInOutQueue, EofReceived and WaitForImmediate,
// 18 bytes, with the queue sizes the kernel reports.
func (s *SerialDevice) ioctlGetCommStatus(h *Handler, req *IORequest, fd int) {
	inQueue, errIn := ioctlGetInt(fd, tiocInQ)
	outQueue, errOut := ioctlGetInt(fd, tiocOutQ)
	if errIn != nil || errOut != nil {
		inQueue, outQueue = 0, 0
	}
	status := binary.LittleEndian.AppendUint32(make([]byte, 8), queueBytes(inQueue))
	status = append(binary.LittleEndian.AppendUint32(status, queueBytes(outQueue)), 0, 0)
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, withLength(status))
}

// queueBytes converts a queue size the kernel reports to a 32-bit count.
func queueBytes(n int) uint32 {
	if n < 0 {
		return 0
	}
	return uint32(min(uint64(n), math.MaxUint32))
}

// ioctlImmediateChar sends one character ahead of the waiting writes,
// within the server's write limit, and answers once it is sent.
func (s *SerialDevice) ioctlImmediateChar(h *Handler, req *IORequest, input []byte) {
	if len(input) == 0 {
		replyZeroed(h, req, StatusSuccess, lengthField)
		return
	}
	w := queuedWrite{h: h, deviceID: req.DeviceID, completion: req.CompletionID,
		data: []byte{input[0]}, write: s.timedWrite, immediate: true}
	if status := s.queueWrite(w, true); status != StatusSuccess {
		replyZeroed(h, req, status, lengthField)
	}
}
