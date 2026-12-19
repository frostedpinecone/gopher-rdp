// The Win32 DCB structure and its conversion to and from the serial
// IOCTLs' structures. They are plain data, built on every platform so
// that tests can check them; only the Windows port uses them.

package rdpdr

import "encoding/binary"

// dcb represents the Win32 DCB structure for serial port configuration.
type dcb struct {
	DCBlength uint32
	BaudRate  uint32
	Flags     uint32
	_         uint16 // wReserved
	XonLim    uint16
	XoffLim   uint16
	ByteSize  byte
	Parity    byte
	StopBits  byte
	XonChar   byte
	XoffChar  byte
	ErrorChar byte
	EOFChar   byte
	EvtChar   byte
	_         uint16 // wReserved1
}

// DCB flag bits.
const (
	dcbBinary          = 1 << 0
	dcbParity          = 1 << 1
	dcbOutxCtsFlow     = 1 << 2
	dcbOutxDsrFlow     = 1 << 3
	dcbDtrControlShift = 4 // bits 4-5
	dcbDtrControlMask  = 0x3 << dcbDtrControlShift
	dcbOutX            = 1 << 8
	dcbInX             = 1 << 9
	dcbRtsControlShift = 12 // bits 12-13
	dcbRtsControlMask  = 0x3 << dcbRtsControlShift
)

// DTR and RTS control values of a DCB.
const (
	dtrControlEnable    = 0x01
	dtrControlHandshake = 0x02
	rtsControlEnable    = 0x01
	rtsControlHandshake = 0x02
)

// reset sets 9600 8N1 in binary mode with DTR and RTS on.
func (d *dcb) reset() {
	d.BaudRate = 9600
	d.ByteSize = 8
	d.Parity = 0   // NOPARITY
	d.StopBits = 0 // ONESTOPBIT
	d.Flags = dcbBinary | dtrControlEnable<<dcbDtrControlShift | rtsControlEnable<<dcbRtsControlShift
}

// applyLineControl sets a SERIAL_LINE_CONTROL's stop bits, parity and
// word length, which use the DCB's own values.
func (d *dcb) applyLineControl(stopBits, parity, wordLen byte) {
	d.StopBits, d.Parity, d.ByteSize = stopBits, parity, wordLen
	if parity != 0 {
		d.Flags |= dcbParity
	} else {
		d.Flags &^= dcbParity
	}
}

// lineControl returns the DCB's SERIAL_LINE_CONTROL.
func (d *dcb) lineControl() []byte {
	return []byte{d.StopBits, d.Parity, d.ByteSize}
}

// applyChars sets the DCB's characters from a SERIAL_CHARS: EofChar,
// ErrorChar, BreakChar, EventChar, XonChar and XoffChar (ntddser.h). A
// DCB has no break character.
func (d *dcb) applyChars(c []byte) {
	d.EOFChar, d.ErrorChar, d.EvtChar, d.XonChar, d.XoffChar = c[0], c[1], c[3], c[4], c[5]
}

// chars returns the DCB's characters as a SERIAL_CHARS, with breakChar,
// which a DCB does not hold.
func (d *dcb) chars(breakChar byte) []byte {
	return []byte{d.EOFChar, d.ErrorChar, breakChar, d.EvtChar, d.XonChar, d.XoffChar}
}

// applyHandflow sets the DCB's flow control from a SERIAL_HANDFLOW:
// ControlHandShake, FlowReplace, XonLimit and XoffLimit, each 32 bits.
// The DCB keeps the low 16 bits of each limit.
func (d *dcb) applyHandflow(hf []byte) {
	controlHS := binary.LittleEndian.Uint32(hf[0:4])
	flowReplace := binary.LittleEndian.Uint32(hf[4:8])
	d.Flags &^= dcbOutxCtsFlow | dcbOutxDsrFlow | dcbDtrControlMask | dcbRtsControlMask | dcbOutX | dcbInX
	if controlHS&serialCTSHandshake != 0 {
		d.Flags |= dcbOutxCtsFlow
	}
	if controlHS&serialDSRHandshake != 0 {
		d.Flags |= dcbOutxDsrFlow
	}
	dtrControl, rtsControl := uint32(dtrControlEnable), uint32(rtsControlEnable)
	if controlHS&serialDTRControl != 0 {
		dtrControl = dtrControlHandshake
	}
	if flowReplace&serialRTSHandshake != 0 {
		rtsControl = rtsControlHandshake
	}
	d.Flags |= dtrControl<<dcbDtrControlShift | rtsControl<<dcbRtsControlShift
	if flowReplace&serialAutoTransmit != 0 {
		d.Flags |= dcbOutX
	}
	if flowReplace&serialAutoReceive != 0 {
		d.Flags |= dcbInX
	}
	d.XonLim = binary.LittleEndian.Uint16(hf[8:10])
	d.XoffLim = binary.LittleEndian.Uint16(hf[12:14])
}

// handflow returns the DCB's flow control as a SERIAL_HANDFLOW, as
// applyHandflow takes it.
func (d *dcb) handflow() []byte {
	var controlHS, flowReplace uint32
	for _, bit := range []struct{ flag, controlHS, flowReplace uint32 }{
		{dcbOutxCtsFlow, serialCTSHandshake, 0},
		{dcbOutxDsrFlow, serialDSRHandshake, 0},
		{dcbOutX, 0, serialAutoTransmit},
		{dcbInX, 0, serialAutoReceive},
	} {
		if d.Flags&bit.flag != 0 {
			controlHS |= bit.controlHS
			flowReplace |= bit.flowReplace
		}
	}
	if (d.Flags&dcbDtrControlMask)>>dcbDtrControlShift == dtrControlHandshake {
		controlHS |= serialDTRControl
	}
	if (d.Flags&dcbRtsControlMask)>>dcbRtsControlShift == rtsControlHandshake {
		flowReplace |= serialRTSHandshake
	}
	le := binary.LittleEndian
	hf := le.AppendUint32(le.AppendUint32(nil, controlHS), flowReplace)
	return le.AppendUint32(le.AppendUint32(hf, uint32(d.XonLim)), uint32(d.XoffLim))
}
