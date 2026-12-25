//go:build !windows

package rdpdr

import (
	"encoding/binary"
	"errors"

	"golang.org/x/sys/unix"
)

// applyHandflow changes the terminal flags and the manually driven
// lines. The terminal has one RTS/CTS switch, so the two handshake
// directions must be requested together. Caller holds s.life.
func (s *SerialDevice) applyHandflow(fd uintptr, input []byte) uint32 {
	control := binary.LittleEndian.Uint32(input)
	replace := binary.LittleEndian.Uint32(input[4:])
	rts := replace & serialRTSMask
	if control&^(serialDTRControl|serialCTSHandshake) != 0 ||
		replace&^(serialRTSMask|serialAutoTransmit|serialAutoReceive) != 0 ||
		rts == serialRTSMask || (control&serialCTSHandshake != 0) != (rts == serialRTSHandshake) {
		return StatusNotSupported
	}

	port := int(fd)
	before, err := unix.IoctlGetTermios(port, getFlowTermios)
	if err != nil {
		return StatusUnsuccessful
	}
	lines, err := unix.IoctlGetInt(port, unix.TIOCMGET)
	noModem := errors.Is(err, unix.ENOTTY)
	if noModem {
		// Pseudo-terminals accept termios but cannot raise a modem line.
		if control&serialDTRControl != 0 || rts == serialRTSControl {
			return StatusNotSupported
		}
	} else if err != nil {
		return StatusUnsuccessful
	}

	next := *before
	setHandflow(&next, control, replace)
	if err := unix.IoctlSetTermios(port, setFlowTermios, &next); err != nil {
		return StatusUnsuccessful
	}
	if !noModem {
		op, bits := modemChange(lines, control, replace)
		if op != 0 && unix.IoctlSetPointerInt(port, op, bits) != nil {
			_ = unix.IoctlSetTermios(port, setFlowTermios, before)
			return StatusUnsuccessful
		}
	}
	copy(s.flowLimits[:], input[8:])
	return StatusSuccess
}

// modemChange returns the ioctl and bits for the manual lines. With
// automatic RTS, only touch DTR. In manual mode set both levels even
// if RTS happened to match before leaving handshake mode.
func modemChange(lines int, control, replace uint32) (op uint, bits int) {
	dtr := control&serialDTRControl != 0
	if replace&serialRTSMask == serialRTSHandshake {
		switch {
		case dtr == (lines&unix.TIOCM_DTR != 0):
			return 0, 0
		case dtr:
			return unix.TIOCMBIS, unix.TIOCM_DTR
		default:
			return unix.TIOCMBIC, unix.TIOCM_DTR
		}
	}
	lines &^= unix.TIOCM_DTR | unix.TIOCM_RTS
	if dtr {
		lines |= unix.TIOCM_DTR
	}
	if replace&serialRTSMask == serialRTSControl {
		lines |= unix.TIOCM_RTS
	}
	return unix.TIOCMSET, lines
}

// readHandflow takes the settings and line levels from the device.
// Only the two queue thresholds are kept locally.
func (s *SerialDevice) readHandflow(fd uintptr) ([]byte, error) {
	t, err := unix.IoctlGetTermios(int(fd), getFlowTermios)
	if err != nil {
		return nil, err
	}
	lines, err := unix.IoctlGetInt(int(fd), unix.TIOCMGET)
	if err != nil && !errors.Is(err, unix.ENOTTY) {
		return nil, err
	}
	control, replace := handflow(t, lines)
	var hf [16]byte
	binary.LittleEndian.PutUint32(hf[:], control)
	binary.LittleEndian.PutUint32(hf[4:], replace)
	copy(hf[8:], s.flowLimits[:])
	return hf[:], nil
}

// setHandflow changes only flow control. HUPCL controls hang-up on
// last close and is independent of the requested DTR level.
func setHandflow(t *unix.Termios, control, replace uint32) {
	t.Cflag &^= unix.CRTSCTS
	t.Iflag &^= unix.IXON | unix.IXOFF
	if control&serialCTSHandshake != 0 {
		t.Cflag |= unix.CRTSCTS
	}
	if replace&serialAutoTransmit != 0 {
		t.Iflag |= unix.IXON
	}
	if replace&serialAutoReceive != 0 {
		t.Iflag |= unix.IXOFF
	}
}

// handflow reports the configured RTS mode even when the driver has
// temporarily asserted RTS during handshaking.
func handflow(t *unix.Termios, lines int) (control, replace uint32) {
	if lines&unix.TIOCM_DTR != 0 {
		control |= serialDTRControl
	}
	if t.Cflag&unix.CRTSCTS != 0 {
		control |= serialCTSHandshake
		replace |= serialRTSHandshake
	} else if lines&unix.TIOCM_RTS != 0 {
		replace |= serialRTSControl
	}
	if t.Iflag&unix.IXON != 0 {
		replace |= serialAutoTransmit
	}
	if t.Iflag&unix.IXOFF != 0 {
		replace |= serialAutoReceive
	}
	return control, replace
}
