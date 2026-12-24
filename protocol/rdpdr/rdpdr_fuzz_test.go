package rdpdr

import (
	"encoding/binary"
	"runtime"
	"testing"
)

// replyFields returns the size of the fixed fields that every reply to a
// drive request of this kind carries, and whether its first 4 bytes are
// a Length of what follows (MS-RDPEFS 2.2.3.4). The size is -1 for a
// request with no defined response.
func replyFields(major, minor uint32) (size int, counted bool) {
	switch major {
	case IrpCreate, IrpClose, IrpWrite, IrpLockControl:
		return lengthAndPadding, false
	case IrpRead, IrpQueryInfo, IrpQueryVolume:
		return lengthField, true
	case IrpSetInfo, IrpDeviceControl:
		return lengthField, false
	case IrpDirControl:
		switch minor {
		case IrpMnQueryDir:
			return lengthAndPadding, true
		case IrpMnNotifyDir:
			return lengthField, false
		}
	}
	return -1, false
}

// FuzzDriveIRP sends one arbitrary request to a drive with file.txt open
// as file 1 and sub open as file 2. The drive must answer it exactly once
// without a panic, with its response's fixed fields; a successful reply's
// Length counts the bytes after it, and a failed one's is followed only
// by padding.
func FuzzDriveIRP(f *testing.F) {
	f.Add(IrpCreate, uint32(0), uint32(0), createReq(`\sub\inner.txt`, FileOpen, 0))
	f.Add(IrpRead, uint32(0), uint32(1), readReq(3, 1))
	f.Add(IrpWrite, uint32(0), uint32(1), writeReq(2, []byte("xy")))
	f.Add(IrpQueryInfo, uint32(0), uint32(1), infoReq(FileStandardInformation, nil))
	f.Add(IrpQueryVolume, uint32(0), uint32(1), infoReq(FileFsVolumeInformation, nil))
	f.Add(IrpSetInfo, uint32(0), uint32(1), infoReq(FileRenameInformation, renameReq(false, `\sub\x.txt`)))
	f.Add(IrpSetInfo, uint32(0), uint32(1), infoReq(FileEndOfFileInformation, le64(3)))
	f.Add(IrpSetInfo, uint32(0), uint32(1), infoReq(FileAllocationInformation, le64(3)))
	f.Add(IrpDirControl, IrpMnQueryDir, uint32(2), dirReq(FileBothDirectoryInformation, true, `\sub\*.TXT`))
	f.Add(IrpLockControl, uint32(0), uint32(1), lockReq(lockExclusive, false, byteRange{length: 1}))
	f.Add(IrpLockControl, uint32(0), uint32(1), lockReq(unlockMultiple, false, byteRange{length: 1}, byteRange{offset: 1}))
	f.Add(IrpClose, uint32(0), uint32(2), make([]byte, 32))
	f.Fuzz(func(t *testing.T, major, minor, fileID uint32, payload []byte) {
		dh := newDriveHarness(t, false)
		dh.open("file.txt", 0)
		dh.open("sub", FileDirectoryFile)
		status, out := dh.irp(major, minor, fileID, payload)
		size, counted := replyFields(major, minor)
		switch {
		case size < 0:
			return
		case status != StatusSuccess && len(out) != size:
			t.Fatalf("failed request %d/%d answered %#x with %x", major, minor, status, out)
		case len(out) < size:
			t.Fatalf("request %d/%d answered %#x with %x", major, minor, status, out)
		case status == StatusSuccess && counted && int64(binary.LittleEndian.Uint32(out)) != int64(len(out)-4):
			t.Fatalf("request %d/%d answered with Length %d and %d bytes", major, minor, binary.LittleEndian.Uint32(out), len(out)-4)
		}
	})
}

// FuzzProcessPDU feeds arbitrary messages to a handler with a drive and
// two printers, which must not panic. It waits for the drive's queue, so
// that a request ends with the input that sent it.
func FuzzProcessPDU(f *testing.F) {
	name := utf16z("Office")
	f.Add(pdu(ComponentRDPDR, PakIDServerAnnounce, le16(1), le16(13), le32(0x1234)))
	f.Add(pdu(ComponentRDPDR, PakIDServerCoreCap, le16(1), le16(0), le16(CapGeneralType), le16(44), make([]byte, 40)))
	f.Add(pdu(ComponentRDPDR, PakIDClientIDConfirm, le16(1), le16(13), le32(9)))
	f.Add(pdu(ComponentRDPDR, PakIDUserLoggedOn))
	f.Add(pdu(ComponentRDPDR, PakIDDeviceReply, le32(7), le32(0)))
	f.Add(pdu(ComponentRDPDR, PakIDDeviceIORequest, le32(7), le32(0), le32(1), le32(IrpCreate), le32(0), createReq(`\x`, FileOpenIf, 0)))
	f.Add(printerCacheEvent(rdpdrAddPrinterEvent, []byte("PRN1\x00\x00\x00\x00"), le32(0), le32(0), le32(uint32(len(name))), le32(2), name, []byte{1, 2}))
	f.Add(printerCacheEvent(rdpdrUpdatePrinterEvent, le32(uint32(len(name))), le32(1), name, []byte{3}))
	f.Fuzz(func(t *testing.T, data []byte) {
		h, _ := newCoreHandler()
		h.AddDrive(7, "share", t.TempDir(), false)
		h.AddPrinter(3, "Office", "", t.TempDir(), "", false)
		h.AddPrinter(5, "Other", "", t.TempDir(), "", false)
		defer h.Close()
		defer func() {
			if v := recover(); v != nil {
				t.Fatalf("panicked: %v", v)
			}
		}()
		h.ProcessPDU(data)
		drain(h.queues[7])
	})
}

// drain waits until no goroutine runs q.
func drain(q *requestQueue) {
	for busy := true; busy; {
		runtime.Gosched()
		q.mu.Lock()
		busy = q.running
		q.mu.Unlock()
	}
}
