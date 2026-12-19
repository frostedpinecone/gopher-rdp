package rdpdr

import (
	"bytes"
	"slices"
	"testing"
	"unsafe"
)

// TestDCBLayout checks that the dcb struct is Win32's 28-byte DCB.
func TestDCBLayout(t *testing.T) {
	if size := unsafe.Sizeof(dcb{}); size != 28 {
		t.Fatalf("dcb is %d bytes", size)
	}
}

// TestDCBChars checks a SERIAL_CHARS (EofChar, ErrorChar, BreakChar,
// EventChar, XonChar, XoffChar) against the DCB's fields, and that it
// reads back with the break character the DCB lacks.
func TestDCBChars(t *testing.T) {
	var d dcb
	d.applyChars([]byte{1, 2, 3, 4, 5, 6})
	if d.EOFChar != 1 || d.ErrorChar != 2 || d.EvtChar != 4 || d.XonChar != 5 || d.XoffChar != 6 {
		t.Errorf("DCB characters %+v", d)
	}
	if got := d.chars(3); !bytes.Equal(got, []byte{1, 2, 3, 4, 5, 6}) {
		t.Errorf("read back %v", got)
	}
}

// TestDCBLineControl checks that a line control sets the DCB's own stop
// bits, parity and byte size, and its parity flag only with parity.
func TestDCBLineControl(t *testing.T) {
	var d dcb
	d.applyLineControl(2, 1, 7)
	if d.StopBits != 2 || d.Parity != 1 || d.ByteSize != 7 || d.Flags != dcbParity || !bytes.Equal(d.lineControl(), []byte{2, 1, 7}) {
		t.Errorf("odd parity: %+v", d)
	}
	d.applyLineControl(0, 0, 8)
	if d.Flags != 0 || !bytes.Equal(d.lineControl(), []byte{0, 0, 8}) {
		t.Errorf("no parity: %+v", d)
	}
}

// TestDCBHandflow checks a SERIAL_HANDFLOW with every bit the DCB maps,
// then with none: the flags it sets, what reads back, and the 16-bit
// limits the DCB keeps.
func TestDCBHandflow(t *testing.T) {
	var d dcb
	d.applyHandflow(slices.Concat(le32(0x19), le32(0x43), le32(0x12345), le32(0x10)))
	want := uint32(dcbOutxCtsFlow | dcbOutxDsrFlow | dtrControlHandshake<<dcbDtrControlShift | rtsControlHandshake<<dcbRtsControlShift | dcbOutX | dcbInX)
	if d.Flags != want || d.XonLim != 0x2345 || d.XoffLim != 0x10 {
		t.Errorf("flags %#x, limits %#x and %#x", d.Flags, d.XonLim, d.XoffLim)
	}
	if got := d.handflow(); !bytes.Equal(got, slices.Concat(le32(0x19), le32(0x43), le32(0x2345), le32(0x10))) {
		t.Errorf("read back %x", got)
	}
	// DTR handshaking alone, then RTS handshaking alone.
	for _, hf := range [][]byte{slices.Concat(le32(0x01), le32(0), make([]byte, 8)), slices.Concat(le32(0), le32(0x40), make([]byte, 8))} {
		d.applyHandflow(hf)
		if got := d.handflow(); !bytes.Equal(got, hf) {
			t.Errorf("handflow %x read back as %x", hf, got)
		}
	}
	d.applyHandflow(make([]byte, 16))
	if d.Flags != dtrControlEnable<<dcbDtrControlShift|rtsControlEnable<<dcbRtsControlShift {
		t.Errorf("without flow control: flags %#x", d.Flags)
	}
	if got := d.handflow(); !bytes.Equal(got, make([]byte, 16)) {
		t.Errorf("without flow control: read back %x", got)
	}
}

// TestDCBReset checks the 9600 8N1 settings with binary mode and DTR and
// RTS on.
func TestDCBReset(t *testing.T) {
	d := dcb{Parity: 2, StopBits: 2, Flags: 0xFFFF}
	d.reset()
	if d.BaudRate != 9600 || d.ByteSize != 8 || d.Parity != 0 || d.StopBits != 0 || d.Flags != 0x1011 {
		t.Errorf("reset: %+v", d)
	}
}
