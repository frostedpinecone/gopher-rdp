//go:build linux

package rdpdr

import (
	"encoding/binary"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

// TestSerialSettingSizes checks both sides of each output size boundary.
// A pseudo-terminal has no physical lines, so the exact DTR/RTS request
// reaches the device and reports the native failure.
func TestSerialSettingSizes(t *testing.T) {
	qh := newSerialQueue(t)
	for _, tc := range []struct {
		code, size, status uint32
	}{
		{ioctlSerialGetChars, 6, StatusSuccess},
		{ioctlSerialGetHandflow, 16, StatusSuccess},
		{ioctlSerialGetCommStatus, 18, StatusSuccess},
		{ioctlSerialGetDTRRTS, 4, StatusUnsuccessful},
	} {
		req := ioctlReq(tc.code, nil)
		binary.LittleEndian.PutUint32(req, tc.size)
		status, out := qh.await(qh.dispatch(IrpDeviceControl, req))
		n := tc.size
		if tc.status != StatusSuccess {
			n = 0
		}
		if status != tc.status || len(out) != 4+int(n) || binary.LittleEndian.Uint32(out) != n {
			t.Fatalf("IOCTL %#x with room for %d: status %#x output %x", tc.code, tc.size, status, out)
		}
		binary.LittleEndian.PutUint32(req, tc.size-1)
		qh.expect("short buffer", qh.dispatch(IrpDeviceControl, req), StatusInvalidParameter, le32(0))
	}
}

// TestSerialOutputQueueError isolates a failure of the second queue
// query. A pipe reports bytes waiting to be read but has no TIOCOUTQ.
func TestSerialOutputQueueError(t *testing.T) {
	var pipe [2]int
	if err := unix.Pipe2(pipe[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = unix.Close(pipe[0])
		_ = unix.Close(pipe[1])
	}()
	if _, err := unix.Write(pipe[1], []byte("a")); err != nil {
		t.Fatal(err)
	}
	if n, err := unix.IoctlGetInt(pipe[0], unix.TIOCINQ); err != nil || n != 1 {
		t.Fatalf("input queue %d, %v", n, err)
	}
	var dev SerialDevice
	if got, err := dev.readCommStatus(uintptr(pipe[0])); err == nil || len(got) != 0 {
		t.Errorf("missing output queue returned %x, %v", got, err)
	}
}

// TestSerialHandflowRefused checks that requests which cannot be
// represented on a pseudo-terminal preserve both the actual settings
// and the XON/XOFF limits remembered by the client.
func TestSerialHandflowRefused(t *testing.T) {
	qh := newSerialQueue(t)
	good := slices.Concat(le32(8), le32(0x82), le32(10), le32(20))
	qh.expect("enable RTS/CTS", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialSetHandflow, good)), StatusSuccess, le32(0))
	want := slices.Concat(le32(16), good)
	qh.expect("RTS/CTS", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialGetHandflow, nil)), StatusSuccess, want)
	for _, code := range []uint32{ioctlSerialSetRTS, ioctlSerialClrRTS} {
		qh.expect("manual RTS during handshake", qh.dispatch(IrpDeviceControl, ioctlReq(code, nil)), StatusInvalidParameter, le32(0))
	}
	for _, input := range [][]byte{good[:15], append(slices.Clone(good), 0)} {
		qh.expect("wrong length", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialSetHandflow, input)), StatusInvalidParameter, le32(0))
	}
	for _, tc := range []struct {
		name                     string
		control, replace, status uint32
	}{
		{"reserved DTR", 3, 0, StatusInvalidParameter},
		{"invalid control bit", 4, 0, StatusInvalidParameter},
		{"invalid replacement bit", 0, 0x20, StatusInvalidParameter},
		{"DTR handshake", 2, 0, StatusNotSupported},
		{"DSR handshake", 0x10, 0, StatusNotSupported},
		{"DCD handshake", 0x20, 0, StatusNotSupported},
		{"break substitution", 0, 0x10, StatusNotSupported},
		{"CTS alone", 8, 0, StatusNotSupported},
		{"RTS handshake alone", 0, 0x80, StatusNotSupported},
		{"CTS with RTS enabled", 8, 0x40, StatusNotSupported},
		{"RTS toggle", 0, 0xc0, StatusNotSupported},
		{"DTR without a modem", 1, 0, StatusNotSupported},
		{"RTS without a modem", 0, 0x40, StatusNotSupported},
	} {
		hf := slices.Concat(le32(tc.control), le32(tc.replace), le32(50), le32(60))
		qh.expect(tc.name, qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialSetHandflow, hf)), tc.status, le32(0))
		qh.expect("after "+tc.name, qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialGetHandflow, nil)), StatusSuccess, want)
	}
	short := ioctlReq(ioctlSerialGetHandflow, nil)
	binary.LittleEndian.PutUint32(short, 15)
	qh.expect("short result", qh.dispatch(IrpDeviceControl, short), StatusInvalidParameter, le32(0))
	qh.expect("disable RTS/CTS", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialSetHandflow, make([]byte, 16))), StatusSuccess, le32(0))
	qh.expect("disabled", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialGetHandflow, nil)), StatusSuccess, slices.Concat(le32(16), make([]byte, 16)))
}

// TestSerialSettingsHangup checks each setting on a live terminal,
// then repeats the requests after losing it. A failed reset must keep
// the port's last accepted settings, including the active wait mask.
func TestSerialSettingsHangup(t *testing.T) {
	qh := newSerialQueue(t)
	dev, ok := qh.h.devices[qh.devID].(*SerialDevice)
	if !ok {
		t.Fatal("expected a serial port")
	}
	control := func(name string, code uint32, input []byte, status uint32, result []byte) {
		t.Helper()
		qh.expect(name, qh.dispatch(IrpDeviceControl, ioctlReq(code, input)), status, withLength(result))
	}
	chars := []byte{1, 2, 3, 4, 17, 19}
	flow := slices.Concat(le32(8), le32(0x80), le32(5), le32(6))
	timeouts := slices.Concat(le32(12), make([]byte, 16))
	control("reset", ioctlSerialResetDevice, nil, StatusSuccess, nil)
	control("set characters", ioctlSerialSetChars, chars, StatusSuccess, nil)
	control("read characters", ioctlSerialGetChars, nil, StatusSuccess, chars)
	control("set flow", ioctlSerialSetHandflow, flow, StatusSuccess, nil)
	control("read flow", ioctlSerialGetHandflow, nil, StatusSuccess, flow)
	control("timeouts", ioctlSerialSetTimeouts, timeouts, StatusSuccess, nil)
	control("idle", ioctlSerialGetCommStatus, nil, StatusSuccess, make([]byte, 18))
	qh.setMask(1)
	if err := qh.master.Close(); err != nil {
		t.Fatal(err)
	}
	control("rejected characters", ioctlSerialSetChars, []byte{2, 3, 4, 5, 6, 7}, StatusUnsuccessful, nil)
	control("rejected flow", ioctlSerialSetHandflow, make([]byte, 16), StatusUnsuccessful, nil)
	control("unavailable characters", ioctlSerialGetChars, nil, StatusUnsuccessful, nil)
	control("unavailable flow", ioctlSerialGetHandflow, nil, StatusUnsuccessful, nil)
	control("unavailable queues", ioctlSerialGetCommStatus, nil, StatusUnsuccessful, nil)
	control("failed reset", ioctlSerialResetDevice, nil, StatusUnsuccessful, nil)
	control("original timeouts", ioctlSerialGetTimeouts, nil, StatusSuccess, timeouts)
	control("original mask", ioctlSerialGetWaitMask, nil, StatusSuccess, le32(1))
	if dev.chars != [6]byte(chars) || dev.flowLimits != [8]byte(flow[8:]) {
		t.Errorf("failed requests left characters %x and limits %x", dev.chars, dev.flowLimits)
	}
}
