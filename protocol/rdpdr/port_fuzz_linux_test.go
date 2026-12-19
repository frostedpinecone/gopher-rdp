//go:build linux

package rdpdr

import (
	"encoding/binary"
	"testing"
)

// portReplyFields returns the size of the fixed fields of a reply to a
// port request, whether its first 4 bytes count the bytes after them,
// and -1 for a request with no defined response.
func portReplyFields(major uint32) (size int, counted bool) {
	switch major {
	case IrpCreate, IrpClose, IrpWrite:
		return lengthAndPadding, false
	case IrpRead, IrpDeviceControl:
		return lengthField, true
	default:
		return -1, false
	}
}

// FuzzSerialIRP sends one arbitrary request to an open serial port on a
// pseudo-terminal, with data waiting to be read. It must be answered once,
// without a panic, with its response's fixed fields; a successful reply's
// Length counts the bytes after it.
func FuzzSerialIRP(f *testing.F) {
	f.Add(IrpRead, readReq(4, 0))
	f.Add(IrpWrite, writeReq(0, []byte("abc")))
	f.Add(IrpDeviceControl, ioctlReq(ioctlSerialSetBaudRate, le32(19200)))
	f.Add(IrpDeviceControl, ioctlReq(ioctlSerialSetHandflow, make([]byte, 16)))
	f.Add(IrpDeviceControl, ioctlReq(ioctlSerialGetCommStatus, nil))
	f.Add(IrpDeviceControl, ioctlReq(ioctlSerialPurge, le32(0x0F)))
	f.Fuzz(func(t *testing.T, major uint32, payload []byte) {
		size, counted := portReplyFields(major)
		if size < 0 {
			return
		}
		ph := newPortHarness(t, true)
		ph.open()
		if _, err := ph.master.Write([]byte("0123456789")); err != nil {
			t.Fatal(err)
		}
		status, out := ph.request(major, payload)
		switch {
		case status != StatusSuccess && len(out) != size:
			t.Fatalf("failed request %d answered %#x with %x", major, status, out)
		case len(out) < size:
			t.Fatalf("request %d answered %#x with %x", major, status, out)
		case status == StatusSuccess && counted && int64(binary.LittleEndian.Uint32(out)) != int64(len(out)-4):
			t.Fatalf("request %d answered with Length %d and %d bytes", major, binary.LittleEndian.Uint32(out), len(out)-4)
		}
	})
}
