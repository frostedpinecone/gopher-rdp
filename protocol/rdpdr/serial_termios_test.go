//go:build linux

package rdpdr

import (
	"math"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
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

// TestHandflowTermios checks the paired RTS/CTS bits and software
// flow control. HUPCL is independent of the current DTR line level.
func TestHandflowTermios(t *testing.T) {
	for _, keep := range []uint32{syscall.CREAD, syscall.CREAD | syscall.HUPCL} {
		tio := unix.Termios{Cflag: keep, Iflag: syscall.ICRNL}
		setHandflow(&tio, 0x08, 0x83)
		if tio.Cflag != keep|unix.CRTSCTS || tio.Iflag != syscall.IXON|syscall.IXOFF|syscall.ICRNL {
			t.Errorf("c_cflag %#x, c_iflag %#x, original c_cflag %#x", tio.Cflag, tio.Iflag, keep)
		}
		if control, replace := handflow(&tio, 0); control != 0x08 || replace != 0x83 {
			t.Errorf("RTS/CTS read back as %#x, %#x, want 0x08, 0x83", control, replace)
		}
		setHandflow(&tio, 0, 0)
		if tio.Cflag != keep || tio.Iflag != syscall.ICRNL {
			t.Errorf("after clearing: c_cflag %#x, c_iflag %#x, original c_cflag %#x", tio.Cflag, tio.Iflag, keep)
		}
		if control, replace := handflow(&tio, 0); control != 0 || replace != 0 {
			t.Errorf("after clearing: read back %#x, %#x", control, replace)
		}
	}
}

// TestHandflowModem checks the ioctl and its argument for a terminal
// with modem lines. Use literal Linux TIOCM and SERIAL_HANDFLOW bits
// so the forward and reverse conversions cannot hide each other's errors.
func TestHandflowModem(t *testing.T) {
	for _, tc := range []struct {
		control, replace uint32
		lines            int
		op               uint
		bits             int
	}{
		{0, 0, 0x26, unix.TIOCMSET, 0x20},
		{1, 0, 0x24, unix.TIOCMSET, 0x22},
		{0, 0x40, 0x22, unix.TIOCMSET, 0x24},
		{1, 0x40, 0x20, unix.TIOCMSET, 0x26},
		{8, 0x80, 0x26, unix.TIOCMBIC, 2},
		{9, 0x80, 0x24, unix.TIOCMBIS, 2},
		{9, 0x80, 0x22, 0, 0},
	} {
		op, bits := modemChange(tc.lines, tc.control, tc.replace)
		if op != tc.op || bits != tc.bits {
			t.Errorf("control %#x replace %#x: ioctl %#x bits %#x, want %#x, %#x", tc.control, tc.replace, op, bits, tc.op, tc.bits)
		}
	}
	for _, tc := range []struct {
		cflag            uint32
		lines            int
		control, replace uint32
	}{
		{syscall.HUPCL, 0x20, 0, 0},
		{0, 0x22, 1, 0},
		{0, 0x24, 0, 0x40},
		{0, 0x26, 1, 0x40},
		{unix.CRTSCTS, 0x24, 8, 0x80},
		{unix.CRTSCTS, 0x22, 9, 0x80},
	} {
		control, replace := handflow(&unix.Termios{Cflag: tc.cflag}, tc.lines)
		if control != tc.control || replace != tc.replace {
			t.Errorf("flags %#x lines %#x: got %#x, %#x, want %#x, %#x", tc.cflag, tc.lines, control, replace, tc.control, tc.replace)
		}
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
