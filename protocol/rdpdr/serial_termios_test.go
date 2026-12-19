//go:build linux

package rdpdr

import (
	"math"
	"syscall"
	"testing"
)

// lineBits are the c_cflag bits a line control sets.
const lineBits = syscall.CSTOPB | syscall.PARENB | syscall.PARODD | cmspar | syscall.CSIZE

// TestLineControlTermios checks each SERIAL_LINE_CONTROL's c_cflag bits,
// starting from settings with every line bit set, and what reads back:
// 1.5 stop bits become one, an unknown parity none, and an unknown word
// length 8. Other bits, such as CREAD, stay.
func TestLineControlTermios(t *testing.T) {
	tests := []struct {
		in, back [3]byte
		cflag    uint32
	}{
		{[3]byte{0, 0, 8}, [3]byte{0, 0, 8}, syscall.CS8},
		{[3]byte{2, 1, 7}, [3]byte{2, 1, 7}, syscall.CSTOPB | syscall.PARENB | syscall.PARODD | syscall.CS7},
		{[3]byte{0, 2, 6}, [3]byte{0, 2, 6}, syscall.PARENB | syscall.CS6},
		{[3]byte{0, 3, 5}, [3]byte{0, 3, 5}, syscall.PARENB | syscall.PARODD | cmspar | syscall.CS5},
		{[3]byte{0, 4, 8}, [3]byte{0, 4, 8}, syscall.PARENB | cmspar | syscall.CS8},
		{[3]byte{1, 7, 9}, [3]byte{0, 0, 8}, syscall.CS8},
	}
	for _, tt := range tests {
		var tio syscall.Termios
		tio.Cflag = lineBits | syscall.CREAD
		setLineControl(&tio, tt.in[0], tt.in[1], tt.in[2])
		if got := tio.Cflag; got&lineBits != tt.cflag || got&syscall.CREAD == 0 {
			t.Errorf("%v: c_cflag %#x, want line bits %#x and CREAD", tt.in, got, tt.cflag)
		}
		if stop, parity, word := lineControl(&tio); [3]byte{stop, parity, word} != tt.back {
			t.Errorf("%v: read back %v, want %v", tt.in, [3]byte{stop, parity, word}, tt.back)
		}
	}
}

// TestHandflowTermios checks that a SERIAL_HANDFLOW's flow control sets
// RTS/CTS, hang-up on close and XON/XOFF, reads back with RTS
// handshaking added for RTS/CTS, and clears what it does not ask for.
func TestHandflowTermios(t *testing.T) {
	var tio syscall.Termios
	tio.Cflag = syscall.CREAD
	tio.Iflag = syscall.ICRNL
	setHandflow(&tio, serialCTSHandshake|serialDTRControl, serialAutoTransmit|serialAutoReceive)
	if tio.Cflag != crtscts|syscall.HUPCL|syscall.CREAD || tio.Iflag != syscall.IXON|syscall.IXOFF|syscall.ICRNL {
		t.Errorf("c_cflag %#x, c_iflag %#x", tio.Cflag, tio.Iflag)
	}
	if controlHS, flowReplace := handflow(&tio); controlHS != 0x09 || flowReplace != 0x43 {
		t.Errorf("read back %#x, %#x", controlHS, flowReplace)
	}
	setHandflow(&tio, 0, 0)
	if tio.Cflag != syscall.CREAD || tio.Iflag != syscall.ICRNL {
		t.Errorf("after clearing: c_cflag %#x, c_iflag %#x", tio.Cflag, tio.Iflag)
	}
	if controlHS, flowReplace := handflow(&tio); controlHS != 0 || flowReplace != 0 {
		t.Errorf("after clearing: read back %#x, %#x", controlHS, flowReplace)
	}
}

// TestQueueBytes checks queue sizes from the kernel as 32-bit counts: a
// negative size, which the kernel does not report, becomes 0.
func TestQueueBytes(t *testing.T) {
	for _, tt := range []struct {
		n    int
		want uint32
	}{{-1, 0}, {0, 0}, {5, 5}, {math.MaxInt32, math.MaxInt32}} {
		if got := queueBytes(tt.n); got != tt.want {
			t.Errorf("queueBytes(%d) = %d, want %d", tt.n, got, tt.want)
		}
	}
}
