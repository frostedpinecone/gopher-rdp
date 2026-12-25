//go:build linux

package rdpdr

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// testSerialID and testParallelID identify the ports in the port tests.
const (
	testSerialID   = 3
	testParallelID = 4
)

// openPTY opens a pseudo-terminal and returns its master side and the
// path of its slave, which stands in for a port device.
func openPTY(t *testing.T) (*os.File, string) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no pseudo-terminal: %v", err)
	}
	t.Cleanup(func() { _ = master.Close() })
	// Control, not Fd: Fd puts the descriptor in blocking mode, and read
	// deadlines then no longer interrupt a read.
	rc, err := master.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var unlock int32
	var n uint32
	var unlockErr, numberErr syscall.Errno
	if err := rc.Control(func(fd uintptr) {
		_, _, unlockErr = syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock)))
		_, _, numberErr = syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TIOCGPTN, uintptr(unsafe.Pointer(&n)))
	}); err != nil || unlockErr != 0 || numberErr != 0 {
		t.Fatalf("set up pseudo-terminal: %v, %v, %v", err, unlockErr, numberErr)
	}
	return master, fmt.Sprintf("/dev/pts/%d", n)
}

// handle returns the open port's handle, and false when it is closed.
func (p *port) handle() (portHandle, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.current(), p.fd != invalidPortHandle
}

// portHarness is a handler with one redirected serial or parallel port
// on the slave side of a pseudo-terminal. The test plays the far end on
// the master side.
type portHarness struct {
	t          *testing.T
	h          *Handler
	dev        Device
	master     *os.File
	replies    chan []byte
	dispatched chan any // nil on normal return, otherwise the recovered panic
	fileID     uint32
	nextID     uint32
}

// newPortHarness redirects a serial port (COM3, device 3) or a parallel
// port (LPT1, device 4).
func newPortHarness(t *testing.T, serial bool) *portHarness {
	t.Helper()
	master, path := openPTY(t)
	ph := &portHarness{t: t, master: master, replies: make(chan []byte, 64), dispatched: make(chan any, 1)}
	ph.h = NewHandler(func(p []byte) error {
		ph.replies <- slices.Clone(p)
		return nil
	}, slog.New(slog.DiscardHandler), "PC")
	if serial {
		ph.h.AddSerial(testSerialID, "COM3", path)
		ph.dev = ph.h.devices[testSerialID]
	} else {
		ph.h.AddParallel(testParallelID, "LPT1", path)
		ph.dev = ph.h.devices[testParallelID]
	}
	t.Cleanup(ph.h.Close)
	return ph
}

// request gives the handler and its completion a shared five seconds.
// Check the handler's return first, so even a panic after sending a
// reply fails this request immediately. The reply channel is buffered.
func (ph *portHarness) request(major uint32, payload []byte) (status uint32, out []byte) {
	ph.t.Helper()
	ph.nextID++
	id := ph.nextID
	fileID := ph.fileID
	if major == IrpCreate {
		fileID = 0
	}
	go func() {
		defer func() { ph.dispatched <- recover() }()
		ph.dev.HandleIRP(ph.h, &IORequest{DeviceID: ph.dev.ID(), FileID: fileID, CompletionID: id, MajorFn: major, Payload: payload})
	}()
	deadline := time.After(5 * time.Second)
	select {
	case v := <-ph.dispatched:
		if v != nil {
			ph.t.Fatalf("request %d (major %d) panicked: %v", id, major, v)
		}
	case <-deadline:
		ph.t.Fatalf("request %d (major %d) blocked in the handler", id, major)
	}
	header := slices.Concat([]byte{0x72, 0x44, 0x43, 0x49}, le32(ph.dev.ID()), le32(id))
	select {
	case msg := <-ph.replies:
		if len(msg) < 16 || !bytes.Equal(msg[:12], header) {
			ph.t.Fatalf("request %d answered with %x", major, msg)
		}
		return binary.LittleEndian.Uint32(msg[12:16]), msg[16:]
	case <-deadline:
		ph.t.Fatalf("request %d (major %d) got no completion", id, major)
		return 0, nil
	}
}

// portFileID checks the DR_PORT_CREATE_RSP and returns the ID to use
// in subsequent requests.
func portFileID(t *testing.T, status uint32, out []byte) uint32 {
	t.Helper()
	if status != StatusSuccess || len(out) != 5 || le32Value(out) == 0 {
		t.Fatalf("open: status %#x, output %x", status, out)
	}
	if out[4] != 0 {
		t.Errorf("CREATE Information = %d, want zero", out[4])
	}
	return le32Value(out)
}

// open sends IRP_MJ_CREATE and remembers the returned file ID.
func (ph *portHarness) open() {
	ph.t.Helper()
	status, out := ph.request(IrpCreate, make([]byte, 32))
	ph.fileID = portFileID(ph.t, status, out)
}

// farEnd reads n bytes from the master side, waiting up to 5 seconds.
func (ph *portHarness) farEnd(n int) []byte {
	ph.t.Helper()
	if err := ph.master.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		ph.t.Fatal(err)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(ph.master, buf); err != nil {
		ph.t.Fatalf("far end read: %v", err)
	}
	return buf
}

// drain reads whatever the far end has received within 100 ms.
func (ph *portHarness) drain() []byte {
	ph.t.Helper()
	var got []byte
	buf := make([]byte, 256)
	for {
		if err := ph.master.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			ph.t.Fatal(err)
		}
		n, err := ph.master.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			return got
		}
	}
}

// ioctlReq builds a DR_CONTROL_REQ (MS-RDPEFS 2.2.1.4.5):
// OutputBufferLength, InputBufferLength, IoControlCode, 20 bytes of
// padding and the input.
func ioctlReq(code uint32, input []byte) []byte {
	return slices.Concat(le32(64), le32(uint32(len(input))), le32(code), make([]byte, 20), input)
}

// TestPortIO checks opening, writing to, reading from and closing a
// serial and a parallel port.
func TestPortIO(t *testing.T) {
	for _, serial := range []bool{true, false} {
		ph := newPortHarness(t, serial)
		ph.open()
		if status, out := ph.request(IrpWrite, writeReq(0, []byte("hello"))); status != StatusSuccess || !bytes.Equal(out, append(le32(5), 0)) {
			t.Errorf("serial %v: write: status %#x, output %x", serial, status, out)
		}
		if got := ph.farEnd(5); string(got) != "hello" {
			t.Errorf("serial %v: far end got %q", serial, got)
		}
		// Length 2 with three bytes of data writes two.
		short := slices.Concat(le32(2), make([]byte, 28), []byte("xyz"))
		if status, out := ph.request(IrpWrite, short); status != StatusSuccess || !bytes.Equal(out, append(le32(2), 0)) {
			t.Errorf("serial %v: short write: status %#x, output %x", serial, status, out)
		}
		// A marker exposes a surplus byte even if the count was right.
		if status, out := ph.request(IrpWrite, writeReq(0, []byte("!"))); status != StatusSuccess || !bytes.Equal(out, written(1)) {
			t.Fatalf("serial %v: marker: status %#x, output %x", serial, status, out)
		}
		if got := ph.farEnd(3); string(got) != "xy!" {
			t.Errorf("serial %v: far end got %q, want xy!", serial, got)
		}
		// The newline ends the line for a port left in canonical mode.
		if _, err := ph.master.Write([]byte("abc\n")); err != nil {
			t.Fatal(err)
		}
		if status, out := ph.request(IrpRead, readReq(3, 0)); status != StatusSuccess || !bytes.Equal(out, append(le32(3), "abc"...)) {
			t.Errorf("serial %v: read: status %#x, output %x", serial, status, out)
		}
		if status, out := ph.request(IrpClose, nil); status != StatusSuccess || !bytes.Equal(out, make([]byte, 5)) {
			t.Errorf("serial %v: close: status %#x, output %x", serial, status, out)
		}
	}
}

// termios reads the kernel settings on the currently open serial port.
func (ph *portHarness) termios() syscall.Termios {
	ph.t.Helper()
	dev, ok := ph.dev.(*SerialDevice)
	if !ok {
		ph.t.Fatal("the device is not a SerialDevice")
	}
	handle, ok := dev.handle()
	if !ok {
		ph.t.Fatal("the port is not open")
	}
	var tio syscall.Termios
	if err := tcgetattr(int(handle.fd), &tio); err != nil {
		ph.t.Fatal(err)
	}
	return tio
}

// TestSerialRawMode checks that reset and reopen both restore raw 9600
// 8N1 even when a previous user of the terminal selected two stop bits.
func TestSerialRawMode(t *testing.T) {
	for _, action := range []string{"reset", "reopen"} {
		t.Run(action, func(t *testing.T) {
			ph := newPortHarness(t, true)
			ph.open()
			if status, _ := ph.request(IrpDeviceControl, ioctlReq(ioctlSerialSetBaudRate, le32(19200))); status != StatusSuccess {
				t.Fatalf("set baud rate: %#x", status)
			}
			if status, _ := ph.request(IrpDeviceControl, ioctlReq(ioctlSerialSetLineControl, []byte{2, 0, 8})); status != StatusSuccess {
				t.Fatalf("set line control: %#x", status)
			}
			if tio := ph.termios(); tio.Cflag&(cbaud|lineBits) != syscall.B19200|syscall.CS8|syscall.CSTOPB {
				t.Fatalf("expected 19200 8N2 before %s, c_cflag = %#x", action, tio.Cflag)
			}
			if action == "reset" {
				if status, _ := ph.request(IrpDeviceControl, ioctlReq(ioctlSerialResetDevice, nil)); status != StatusSuccess {
					t.Fatalf("reset: %#x", status)
				}
			} else {
				if status, _ := ph.request(IrpClose, nil); status != StatusSuccess {
					t.Fatalf("close: %#x", status)
				}
				ph.open()
			}
			tio := ph.termios()
			if tio.Cflag&(cbaud|lineBits) != syscall.B9600|syscall.CS8 {
				t.Errorf("expected 9600 8N1 after %s, c_cflag = %#x", action, tio.Cflag)
			}
			if tio.Lflag&(syscall.ECHO|syscall.ICANON|syscall.ISIG|syscall.IEXTEN) != 0 || tio.Oflag&syscall.OPOST != 0 ||
				tio.Iflag&(syscall.ICRNL|syscall.IXON) != 0 || tio.Cc[syscall.VMIN] != 1 || tio.Cc[syscall.VTIME] != 0 {
				t.Errorf("termios after %s: %+v", action, tio)
			}
		})
	}
}

// TestSerialPurge checks that a receive purge discards what has arrived,
// as the comm status's AmountInInQueue shows.
func TestSerialPurge(t *testing.T) {
	ph := newPortHarness(t, true)
	ph.open()
	if _, err := ph.master.Write([]byte("zz")); err != nil {
		t.Fatal(err)
	}
	queued := append(le32(18), slices.Concat(make([]byte, 8), le32(2), make([]byte, 6))...)
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, out := ph.request(IrpDeviceControl, ioctlReq(ioctlSerialGetCommStatus, nil))
		if bytes.Equal(out, queued) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("comm status %x, want 2 bytes queued", out)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status, _ := ph.request(IrpDeviceControl, ioctlReq(ioctlSerialPurge, le32(serialPurgeRxClear))); status != StatusSuccess {
		t.Fatalf("purge: status %#x", status)
	}
	if _, out := ph.request(IrpDeviceControl, ioctlReq(ioctlSerialGetCommStatus, nil)); !bytes.Equal(out, append(le32(18), make([]byte, 18)...)) {
		t.Errorf("comm status after the purge: %x", out)
	}
}

// TestSerialIOCTLs checks the serial IOCTLs a pseudo-terminal supports:
// each setting reads back as it was set, and a reset clears the stored
// state. A pseudo-terminal keeps the stop bits of a line control but
// always has 8 data bits and no parity, and has no modem lines.
func TestSerialIOCTLs(t *testing.T) {
	ph := newPortHarness(t, true)
	ph.open()
	chars := []byte{0x1A, 0, 0, 0, 0x11, 0x13}
	handflow := slices.Concat(le32(0x08), le32(0x01), le32(10), le32(20))
	tests := []struct {
		name   string
		code   uint32
		input  []byte
		status uint32
		want   []byte
	}{
		{"set baud rate", ioctlSerialSetBaudRate, le32(19200), StatusSuccess, le32(0)},
		{"set 2 stop bits", ioctlSerialSetLineControl, []byte{2, 0, 8}, StatusSuccess, le32(0)},
		{"get 2 stop bits", ioctlSerialGetLineControl, nil, StatusSuccess, append(le32(3), 2, 0, 8)},
		{"set 1 stop bit", ioctlSerialSetLineControl, []byte{0, 0, 8}, StatusSuccess, le32(0)},
		{"get 1 stop bit", ioctlSerialGetLineControl, nil, StatusSuccess, append(le32(3), 0, 0, 8)},
		{"set short line control", ioctlSerialSetLineControl, []byte{0, 1}, StatusInvalidParameter, le32(0)},
		{"set chars", ioctlSerialSetChars, chars, StatusSuccess, le32(0)},
		{"get chars", ioctlSerialGetChars, nil, StatusSuccess, append(le32(6), chars...)},
		{"set handflow", ioctlSerialSetHandflow, handflow, StatusSuccess, le32(0)},
		{"get handflow", ioctlSerialGetHandflow, nil, StatusSuccess, slices.Concat(le32(16), le32(0x08), le32(0x41), le32(10), le32(20))},
		{"purge", ioctlSerialPurge, le32(0x0F), StatusSuccess, le32(0)},
		{"break on", ioctlSerialSetBreakOn, nil, StatusSuccess, le32(0)},
		{"break off", ioctlSerialSetBreakOff, nil, StatusSuccess, le32(0)},
		{"comm status", ioctlSerialGetCommStatus, nil, StatusSuccess, append(le32(18), make([]byte, 18)...)},
		{"queue size", ioctlSerialSetQueueSize, slices.Concat(le32(4096), le32(4096)), StatusSuccess, le32(0)},
		{"modem status", ioctlSerialGetModemStatus, nil, StatusUnsuccessful, le32(0)},
		{"DTR and RTS", ioctlSerialGetDTRRTS, nil, StatusUnsuccessful, le32(0)},
		{"set wait mask", ioctlSerialSetWaitMask, le32(0x1FF), StatusSuccess, le32(0)},
		{"get wait mask", ioctlSerialGetWaitMask, nil, StatusSuccess, slices.Concat(le32(4), le32(0x1FF))},
		{"wait on mask", ioctlSerialWaitOnMask, nil, StatusSuccess, slices.Concat(le32(4), le32(0))},
		{"config size", ioctlSerialConfigSize, nil, StatusSuccess, slices.Concat(le32(4), le32(0))},
		{"reset", ioctlSerialResetDevice, nil, StatusSuccess, le32(0)},
		{"wait mask after a reset", ioctlSerialGetWaitMask, nil, StatusSuccess, slices.Concat(le32(4), le32(0))},
		{"unknown IOCTL", 0x001B9998, nil, StatusSuccess, le32(0)},
	}
	for _, tt := range tests {
		if status, out := ph.request(IrpDeviceControl, ioctlReq(tt.code, tt.input)); status != tt.status || !bytes.Equal(out, tt.want) {
			t.Errorf("%s: status %#x, output %x; want %#x, %x", tt.name, status, out, tt.status, tt.want)
		}
	}
	ph.drain()
	if status, out := ph.request(IrpDeviceControl, ioctlReq(ioctlSerialImmediateChar, []byte{'A'})); status != StatusSuccess || !bytes.Equal(out, le32(0)) {
		t.Errorf("immediate char: status %#x, output %x", status, out)
	}
	if got := ph.farEnd(1); string(got) != "A" {
		t.Errorf("immediate char: far end got %q, want A", got)
	}
	ph.request(IrpClose, nil)
	if status, out := ph.request(IrpDeviceControl, ioctlReq(ioctlSerialGetBaudRate, nil)); status != StatusInvalidDeviceRequest || !bytes.Equal(out, le32(0)) {
		t.Errorf("closed port: status %#x, output %x", status, out)
	}
}

// TestSerialOutputFlow pauses output with XOFF. A short write times out
// without sending anything. The next write can wait for XON while the
// handler continues to process input and control requests.
func TestSerialOutputFlow(t *testing.T) {
	qh := newQueueHarness(t, true, "")
	qh.open()
	chars := []byte{0, 0, 0, 0, 0x11, 0x13}
	qh.expect("set chars", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialSetChars, chars)), StatusSuccess, le32(0))
	qh.setTimeouts(0, 0, 0, 0, 30)
	qh.expect("XOFF", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialSetXoff, nil)), StatusSuccess, le32(0))
	qh.expect("paused write", qh.dispatch(IrpWrite, writeReq(0, []byte("x"))), StatusTimeout, written(0))

	qh.setTimeouts(0, 0, 0, 0, 1000)
	pending := qh.dispatch(IrpWrite, writeReq(0, []byte("!")))
	if _, err := qh.master.WriteString("a"); err != nil {
		t.Fatal(err)
	}
	qh.expect("read during XOFF", qh.dispatch(IrpRead, readReq(1, 0)), StatusSuccess, readBytes("a"))
	if msg, ok := qh.completion(pending); ok {
		t.Errorf("write completed before XON: %x", msg)
	}
	qh.expect("XON", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialSetXon, nil)), StatusSuccess, le32(0))
	if status, out := qh.await(pending); status != StatusSuccess || !bytes.Equal(out, written(1)) {
		t.Fatalf("write after XON: status %#x, output %x", status, out)
	}
	qh.expect("marker", qh.dispatch(IrpWrite, writeReq(0, []byte("?"))), StatusSuccess, written(1))
	if got := qh.farEndUntil("?"); string(got) != "!?" {
		t.Errorf("far end got %x, want 213f", got)
	}
}

// TestSerialOutputClose checks the terminal through a second handler.
// Closing during XOFF must cancel the pending write before releasing
// the pause, even when the session shuts down without an explicit XON.
func TestSerialOutputClose(t *testing.T) {
	for _, how := range []string{"close", "shutdown"} {
		t.Run(how, func(t *testing.T) {
			qh := newSerialQueue(t)
			dev, ok := qh.h.devices[qh.devID].(*SerialDevice)
			if !ok {
				t.Fatal("expected a serial port")
			}
			qh.expect("XOFF", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialSetXoff, nil)), StatusSuccess, le32(0))
			old := qh.dispatch(IrpWrite, writeReq(0, []byte("old")))
			deadline := time.Now().Add(2 * time.Second)
			for dev.sending.TryLock() {
				dev.sending.Unlock()
				if _, done := qh.completion(old); done || time.Now().After(deadline) {
					t.Fatal("write did not wait for XON")
				}
				time.Sleep(time.Millisecond)
			}
			if how == "shutdown" {
				qh.h.Close()
			} else {
				qh.expect("close", qh.dispatch(IrpClose, nil), StatusSuccess, make([]byte, 5))
			}
			qh.expect("paused write on close", old, StatusCancelled, written(0))
			next := newQueueHarness(t, true, dev.path)
			next.open()
			next.setTimeouts(0, 0, 0, 0, 250)
			id := next.dispatch(IrpWrite, writeReq(0, []byte("new")))
			if status, out := next.await(id); status != StatusSuccess || !bytes.Equal(out, written(3)) {
				t.Fatalf("write after reopen: status %#x, output %x", status, out)
			}
			if got := qh.farEndUntil("new"); string(got) != "new" {
				t.Fatalf("far end got %q after reopen", got)
			}
		})
	}
}
