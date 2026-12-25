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

// TestDCBHandflow uses the literal SERIAL_HANDFLOW and Win32 DCB
// values independently in both directions. Start with the mode fields
// set to check that disabling a line also clears its previous mode.
func TestDCBHandflow(t *testing.T) {
	for _, tc := range []struct {
		control, replace, flags uint32
	}{
		{0, 0, 0},
		{1, 0, 0x10},
		{2, 0, 0x20},
		{0, 0x40, 0x1000},
		{0, 0x80, 0x2000},
		{0, 0xc0, 0x3000},
		{1, 0x80, 0x2010},
		{2, 0x40, 0x1020},
		{0x19, 0x43, 0x131c},
		{0x1a, 0x83, 0x232c},
		{0x40, 0, 0x40},
		{0x80000000, 0, 0x4000},
		{0, 0x80000000, 0x80},
		{0, 0x04, 0x400},
		{0, 0x08, 0x800},
	} {
		hf := slices.Concat(le32(tc.control), le32(tc.replace), le32(0x12345), le32(0x10))
		d := dcb{Flags: 0x7fff}
		d.applyHandflow(hf)
		if d.Flags != tc.flags|3 || d.XonLim != 0x2345 || d.XoffLim != 0x10 {
			t.Errorf("%x set flags %#x and limits %#x, %#x, want %#x, 0x2345, 0x10", hf, d.Flags, d.XonLim, d.XoffLim, tc.flags|3)
		}
		d = dcb{Flags: tc.flags | 3, XonLim: 0x1234, XoffLim: 0x5678}
		want := slices.Concat(le32(tc.control), le32(tc.replace), le32(0x1234), le32(0x5678))
		if got := d.handflow(); !bytes.Equal(got, want) {
			t.Errorf("flags %#x read back as %x, want %x", d.Flags, got, want)
		}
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
