//go:build linux

package rdpdr

import (
	"bytes"
	"errors"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"
)

// TestSerialBaudRate checks that a baud rate reaches the port: Linux
// keeps it in the CBAUD bits of c_cflag, which GET_BAUD_RATE reads back
// from the kernel. An unknown rate becomes 9600.
func TestSerialBaudRate(t *testing.T) {
	ph := newPortHarness(t, true)
	ph.open()
	for _, tt := range []struct{ set, want uint32 }{{19200, 19200}, {115200, 115200}, {300, 300}, {12345, 9600}} {
		if status, _ := ph.request(IrpDeviceControl, ioctlReq(ioctlSerialSetBaudRate, le32(tt.set))); status != StatusSuccess {
			t.Fatalf("set %d: status %#x", tt.set, status)
		}
		if status, out := ph.request(IrpDeviceControl, ioctlReq(ioctlSerialGetBaudRate, nil)); status != StatusSuccess ||
			!bytes.Equal(out, slices.Concat(le32(4), le32(tt.want))) {
			t.Errorf("after setting %d: status %#x, output %x; want %d", tt.set, status, out, tt.want)
		}
	}
}

// TestPortReadLength checks that a read longer than 16 MiB is refused
// before any buffer is reserved, including a length that wraps around 32
// bits when the 4-byte Length field is added to it.
func TestPortReadLength(t *testing.T) {
	for _, serial := range []bool{true, false} {
		for _, length := range []uint32{0xFFFFFFFC, 1 << 26} {
			ph := newPortHarness(t, serial)
			ph.open()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			status, out := ph.request(IrpRead, readReq(length, 0))
			runtime.ReadMemStats(&after)
			if status != StatusInvalidParameter || !bytes.Equal(out, le32(0)) {
				t.Errorf("serial %v, length %#x: status %#x, output %x", serial, length, status, out)
			}
			if used := after.TotalAlloc - before.TotalAlloc; used > 1<<20 {
				t.Errorf("serial %v, length %#x: refusing it allocated %d bytes", serial, length, used)
			}
		}
	}
}

// TestSerialIOCTLInputLength checks a control request whose
// InputBufferLength runs past the message, including one that wraps
// around 32 bits when the header is added to it: it is refused.
func TestSerialIOCTLInputLength(t *testing.T) {
	ph := newPortHarness(t, true)
	ph.open()
	for _, length := range []uint32{5, 0xFFFFFFF0} {
		req := slices.Concat(le32(64), le32(length), le32(ioctlSerialSetBaudRate), make([]byte, 20), le32(9600))
		if status, out := ph.request(IrpDeviceControl, req); status != StatusInvalidParameter || !bytes.Equal(out, le32(0)) {
			t.Errorf("input length %#x: status %#x, output %x", length, status, out)
		}
	}
}

// TestPortErrorReplies checks that failed reads and writes, on a closed
// port or with a short request, still carry their response's Length and,
// for writes, its padding (MS-RDPEFS 2.2.1.5.3 and 2.2.1.5.4).
func TestPortErrorReplies(t *testing.T) {
	for _, serial := range []bool{true, false} {
		for _, tt := range []struct {
			name    string
			major   uint32
			payload []byte
			status  uint32
			want    []byte
		}{
			{"read of a closed port", IrpRead, readReq(4, 0), StatusInvalidDeviceRequest, le32(0)},
			{"write to a closed port", IrpWrite, writeReq(0, []byte("x")), StatusInvalidDeviceRequest, make([]byte, 5)},
			{"short read", IrpRead, make([]byte, 8), StatusInvalidParameter, le32(0)},
			{"short write", IrpWrite, make([]byte, 8), StatusInvalidParameter, make([]byte, 5)},
		} {
			ph := newPortHarness(t, serial)
			if tt.status == StatusInvalidParameter {
				ph.open()
			}
			if status, out := ph.request(tt.major, tt.payload); status != tt.status || !bytes.Equal(out, tt.want) {
				t.Errorf("serial %v, %s: status %#x, output %x; want %#x, %x", serial, tt.name, status, out, tt.status, tt.want)
			}
		}
	}
}

// TestPortIncompleteWrites cuts a write short at every length, and declares
// more data than any message holds. Each must fail with nothing written, so
// that the far end first gets the complete writes that follow, without the
// surplus of the second.
func TestPortIncompleteWrites(t *testing.T) {
	for _, serial := range []bool{true, false} {
		ph := newPortHarness(t, serial)
		ph.open()
		whole := writeReq(0, []byte("abc"))
		incomplete := make([][]byte, 0, 1+len(whole))
		for n := range whole {
			incomplete = append(incomplete, whole[:n])
		}
		incomplete = append(incomplete, slices.Concat(le32(1<<32-1), whole[4:]))
		for _, req := range incomplete {
			if status, out := ph.request(IrpWrite, req); status != StatusInvalidParameter || !bytes.Equal(out, make([]byte, 5)) {
				t.Errorf("serial %v, request %x: status %#x, output %x", serial, req, status, out)
			}
		}
		for _, req := range [][]byte{writeReq(0, []byte("1")), slices.Concat(le32(1), make([]byte, 28), []byte("2xy"))} {
			if status, out := ph.request(IrpWrite, req); status != StatusSuccess || !bytes.Equal(out, append(le32(1), 0)) {
				t.Errorf("serial %v, complete write: status %#x, output %x", serial, status, out)
			}
		}
		if got := ph.drain(); string(got) != "12" {
			t.Errorf("serial %v: the far end got %q, want 12", serial, got)
		}
	}
}

// TestSerialModemLineErrors checks that setting a modem line the port
// does not have fails instead of reporting success: a pseudo-terminal
// has no DTR or RTS.
func TestSerialModemLineErrors(t *testing.T) {
	ph := newPortHarness(t, true)
	ph.open()
	for _, code := range []uint32{ioctlSerialSetDTR, ioctlSerialClrDTR, ioctlSerialSetRTS, ioctlSerialClrRTS} {
		if status, out := ph.request(IrpDeviceControl, ioctlReq(code, nil)); status != StatusUnsuccessful || !bytes.Equal(out, le32(0)) {
			t.Errorf("IOCTL %#x: status %#x, output %x", code, status, out)
		}
	}
}

// TestHandlerClosesPorts checks that closing the handler closes an open
// serial or parallel port even after a conflicting open attempt.
func TestHandlerClosesPorts(t *testing.T) {
	for _, serial := range []bool{true, false} {
		ph := newPortHarness(t, serial)
		ph.open()
		if status, out := ph.request(IrpCreate, make([]byte, 32)); status != StatusSharingViolation || !bytes.Equal(out, make([]byte, 5)) {
			t.Errorf("serial %v: second open returned %#x, %x", serial, status, out)
		}
		ph.h.Close()
		if err := ph.master.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := ph.master.Read(make([]byte, 1)); !errors.Is(err, syscall.EIO) {
			t.Errorf("serial %v: far end read %v after the handler closed, want EIO", serial, err)
		}
	}
}
