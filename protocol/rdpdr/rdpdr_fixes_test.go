package rdpdr

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

// renameReq builds an RDP_FILE_RENAME_INFORMATION (MS-RDPEFS
// 2.2.3.3.9.1) for path.
func renameReq(replace bool, path string) []byte {
	flag := byte(0)
	if replace {
		flag = 1
	}
	name := utf16z(path)
	return slices.Concat([]byte{flag, 0}, le32(uint32(len(name))), name)
}

// TestDriveNotADirectory checks that opening a file as a directory
// fails with STATUS_NOT_A_DIRECTORY.
func TestDriveNotADirectory(t *testing.T) {
	dh := newDriveHarness(t, false)
	if status, out := dh.irp(IrpCreate, 0, 0, createReq("file.txt", FileOpen, FileDirectoryFile)); status != StatusNotADirectory ||
		!bytes.Equal(out, make([]byte, 5)) {
		t.Fatalf("status %#x, output %x", status, out)
	}
}

// TestDriveRenameReplaceIfExists checks that a rename onto an existing
// file fails with STATUS_OBJECT_NAME_COLLISION and leaves both files
// unless ReplaceIfExists is set.
func TestDriveRenameReplaceIfExists(t *testing.T) {
	for _, tt := range []struct {
		replace       bool
		status        uint32
		file, inner   string
		renamedToFile bool
	}{
		{false, StatusObjectNameCollision, "hello", "12345", false},
		{true, StatusSuccess, "-", "hello", true},
	} {
		dh := newDriveHarness(t, false)
		id := dh.open("file.txt", 0)
		if status, _ := dh.irp(IrpSetInfo, 0, id, infoReq(FileRenameInformation, renameReq(tt.replace, `\sub\inner.txt`))); status != tt.status {
			t.Errorf("replace %v: status %#x, want %#x", tt.replace, status, tt.status)
		}
		checkShare(t, dh.root, "file.txt", tt.file)
		checkShare(t, dh.root, "sub/inner.txt", tt.inner)
	}
	dh := newDriveHarness(t, false)
	if status, _ := dh.irp(IrpSetInfo, 0, dh.open("file.txt", 0), infoReq(FileRenameInformation, renameReq(false, `\new.txt`))); status != StatusSuccess {
		t.Errorf("rename to a new name: status %#x", status)
	}
	checkShare(t, dh.root, "new.txt", "hello")
	if status, _ := dh.irp(IrpSetInfo, 0, dh.open("new.txt", 0), infoReq(FileRenameInformation, renameReq(false, `\new.txt`))); status != StatusSuccess {
		t.Errorf("rename to its own name: status %#x", status)
	}
	checkShare(t, dh.root, "new.txt", "hello")
}

// TestDriveQueryDirectoryLiteralNames checks that only * and ? are
// wildcards in a directory search, so a name holding brackets is found
// by its own name.
func TestDriveQueryDirectoryLiteralNames(t *testing.T) {
	for _, pattern := range []string{`\report[1].txt`, `\REPORT[1].*`, `\*[1]*`} {
		dh := newDriveHarness(t, false)
		if err := os.WriteFile(filepath.Join(dh.root, "report[1].txt"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		status, out := dh.irp(IrpDirControl, IrpMnQueryDir, dh.open("", FileDirectoryFile), dirReq(FileNamesInformation, true, pattern))
		if status != StatusSuccess || len(out) < 16 || decodeUTF16LE(out[16:]) != "report[1].txt" {
			t.Errorf("%s: status %#x, output %x", pattern, status, out)
		}
	}
}

// TestDriveReadErrors checks the status and the empty Length of a read
// at the end of a file and of a read from a directory.
func TestDriveReadErrors(t *testing.T) {
	dh := newDriveHarness(t, false)
	if status, out := dh.irp(IrpRead, 0, dh.open("file.txt", 0), readReq(4, 5)); status != StatusEndOfFile || !bytes.Equal(out, le32(0)) {
		t.Errorf("end of file: status %#x, output %x", status, out)
	}
	// Windows answers STATUS_INVALID_DEVICE_REQUEST; on Windows the
	// client's own read error maps to a generic failure.
	want := StatusInvalidDeviceRequest
	if runtime.GOOS == "windows" {
		want = StatusUnsuccessful
	}
	if status, out := dh.irp(IrpRead, 0, dh.open("sub", FileDirectoryFile), readReq(4, 0)); status != want || !bytes.Equal(out, le32(0)) {
		t.Errorf("directory: status %#x, output %x", status, out)
	}
}

// TestDriveErrorReplyFields checks that a failed request's reply still
// carries the fixed fields of its response (MS-RDPEFS 2.2.3.4): Length,
// and the Padding of write, directory and lock responses. A failed set
// information reply echoes the request's Length.
func TestDriveErrorReplyFields(t *testing.T) {
	tests := []struct {
		name         string
		readOnly     bool
		major, minor uint32
		fileID       uint32
		payload      []byte
		status       uint32
		want         []byte
	}{
		{"read of an unknown file", false, IrpRead, 0, 99, readReq(4, 0), StatusNoSuchFile, le32(0)},
		{"short read", false, IrpRead, 0, 1, make([]byte, 8), StatusInvalidParameter, le32(0)},
		{"write of an unknown file", false, IrpWrite, 0, 99, writeReq(0, []byte("x")), StatusNoSuchFile, make([]byte, 5)},
		{"read-only write", true, IrpWrite, 0, 1, writeReq(0, []byte("x")), StatusAccessDenied, make([]byte, 5)},
		{"query of an unknown file", false, IrpQueryInfo, 0, 99, infoReq(FileBasicInformation, nil), StatusNoSuchFile, le32(0)},
		{"unknown information class", false, IrpQueryInfo, 0, 1, infoReq(99, nil), StatusNotSupported, le32(0)},
		{"unknown volume class", false, IrpQueryVolume, 0, 1, infoReq(99, nil), StatusNotSupported, le32(0)},
		{"set of an unknown file", false, IrpSetInfo, 0, 99, infoReq(FileEndOfFileInformation, le64(1)), StatusNoSuchFile, le32(8)},
		{"unknown set class", false, IrpSetInfo, 0, 1, infoReq(99, []byte{1, 2, 3}), StatusNotSupported, le32(3)},
		{"directory of an unknown file", false, IrpDirControl, IrpMnQueryDir, 99, dirReq(FileNamesInformation, true, `\*`), StatusNoSuchFile, make([]byte, 5)},
		{"short directory query", false, IrpDirControl, IrpMnQueryDir, 1, make([]byte, 8), StatusInvalidParameter, make([]byte, 5)},
		{"lock operation zero", false, IrpLockControl, 0, 1, make([]byte, 32), StatusInvalidParameter, make([]byte, 5)},
		{"short create", false, IrpCreate, 0, 0, make([]byte, 8), StatusInvalidParameter, make([]byte, 5)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dh := newDriveHarness(t, tt.readOnly)
			dh.open("file.txt", 0) // file ID 1
			if status, out := dh.irp(tt.major, tt.minor, tt.fileID, tt.payload); status != tt.status || !bytes.Equal(out, tt.want) {
				t.Errorf("status %#x, output %x; want %#x, %x", status, out, tt.status, tt.want)
			}
		})
	}
}

// TestDriveSetInformationLength checks that a set information reply's
// Length equals the request's, as MS-RDPEFS 2.2.3.4.9 requires.
func TestDriveSetInformationLength(t *testing.T) {
	for _, tt := range []struct {
		class  uint32
		buffer []byte
	}{
		{FileEndOfFileInformation, le64(2)},
		{FileDispositionInformation, []byte{0}},
		{FileRenameInformation, renameReq(true, `\renamed.txt`)},
		{FileBasicInformation, make([]byte, 36)},
	} {
		dh := newDriveHarness(t, false)
		status, out := dh.irp(IrpSetInfo, 0, dh.open("file.txt", 0), infoReq(tt.class, tt.buffer))
		if want := le32(uint32(len(tt.buffer))); status != StatusSuccess || !bytes.Equal(out, want) {
			t.Errorf("class %d: status %#x, output %x; want %x", tt.class, status, out, want)
		}
	}
}

// TestDriveOffsetsPastInt64 checks that reads, writes and new file sizes from
// 2^63 up, which do not fit an int64, are refused and change nothing.
func TestDriveOffsetsPastInt64(t *testing.T) {
	dh := newDriveHarness(t, false)
	id := dh.open("file.txt", 0)
	tests := []struct {
		name    string
		major   uint32
		payload []byte
		want    []byte
	}{
		{"read", IrpRead, readReq(4, 1<<63), le32(0)},
		{"write", IrpWrite, writeReq(1<<63, []byte("x")), make([]byte, 5)},
		{"end of file", IrpSetInfo, infoReq(FileEndOfFileInformation, le64(1<<63)), le32(8)},
	}
	for _, tt := range tests {
		if status, out := dh.irp(tt.major, 0, id, tt.payload); status != StatusInvalidParameter || !bytes.Equal(out, tt.want) {
			t.Errorf("%s: status %#x, output %x; want %x", tt.name, status, out, tt.want)
		}
	}
	checkShare(t, dh.root, "file.txt", "hello")
}

// TestTimeToFiletime checks FILETIME values computed separately from the
// code, including dates before 1970 and outside the years 1678 to 2262
// that [time.Time.UnixNano] can hold. Dates before 1601, or too late for
// a signed 64-bit FILETIME, become 0.
func TestTimeToFiletime(t *testing.T) {
	for _, tt := range []struct {
		t    time.Time
		want uint64
	}{
		{time.Time{}, 0},
		{testMtime, 0x01d5c1194b2b9814},
		{time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC), 0x019db1ded53e8000},
		{time.Date(1960, 6, 1, 0, 0, 0, 0, time.UTC), 0x0192f2c5cd07c000},
		{time.Date(1650, 1, 1, 0, 0, 0, 0, time.UTC), 0x0036ef861affc000},
		{time.Date(2300, 1, 1, 0, 0, 0, 0, time.UTC), 0x030faac1c67e0000},
		{time.Date(1500, 1, 1, 0, 0, 0, 0, time.UTC), 0},
		{time.Date(1601, 1, 1, 0, 0, 0, 100, time.UTC), 1},
		{time.Date(1600, 12, 31, 23, 59, 59, 999999900, time.UTC), 0},
		// 1844674407372 seconds after 1601, in the year 60056: in 64 bits
		// its 100-nanosecond count wraps around to 10448384.
		{time.Unix(1833029933772, 0), 0},
	} {
		if got := timeToFiletime(tt.t); got != tt.want {
			t.Errorf("%v: %#x, want %#x", tt.t, got, tt.want)
		}
	}
}

// announcedDevices returns the device IDs and DOS names of a device list.
func announcedDevices(t *testing.T, msg []byte) (ids []uint32, names []string) {
	t.Helper()
	off := 8
	for range binary.LittleEndian.Uint32(msg[4:8]) {
		ids = append(ids, binary.LittleEndian.Uint32(msg[off+4:off+8]))
		names = append(names, string(bytes.TrimRight(msg[off+8:off+16], "\x00")))
		off += 20 + int(binary.LittleEndian.Uint32(msg[off+16:off+20]))
	}
	return ids, names
}

// logOn takes a handler through the initialization sequence and returns
// the device list it announces once the user has logged on.
func logOn(t *testing.T, h *Handler, sent *[][]byte) []byte {
	t.Helper()
	h.ProcessPDU(pdu(ComponentRDPDR, PakIDServerCoreCap, le16(0), le16(0)))
	h.ProcessPDU(pdu(ComponentRDPDR, PakIDClientIDConfirm, le16(1), le16(13), le32(9)))
	*sent = nil
	h.ProcessPDU(pdu(ComponentRDPDR, PakIDUserLoggedOn))
	if len(*sent) != 1 {
		t.Fatalf("sent %d messages after logon", len(*sent))
	}
	return (*sent)[0]
}

// TestDeviceListOrder checks that devices are announced in device ID
// order, whatever order they were added in, so that a printer keeps its
// PRNn port name from session to session.
func TestDeviceListOrder(t *testing.T) {
	h, sent := newCoreHandler()
	for _, id := range []uint32{9, 4, 1, 10, 6, 3, 8, 2, 7} {
		h.AddDrive(id, "d", t.TempDir(), false)
	}
	h.AddPrinter(5, "second", "", t.TempDir(), "", false)
	h.AddPrinter(0, "first", "", t.TempDir(), "", false)
	defer h.Close()
	ids, names := announcedDevices(t, logOn(t, h, sent))
	if want := []uint32{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10}; !slices.Equal(ids, want) {
		t.Errorf("announced %v, want %v", ids, want)
	}
	if len(names) != 11 || names[0] != "PRN0" || names[5] != "PRN1" {
		t.Errorf("DOS names %q", names)
	}
}

// TestPrinterCacheAddByPort checks that an add printer event's
// configuration goes to the printer announced on its port, PRN1 here,
// even when its printer name matches neither printer.
func TestPrinterCacheAddByPort(t *testing.T) {
	for range 20 {
		h, sent := newCoreHandler()
		for i := range uint32(8) {
			h.AddPrinter(i, string(rune('A'+i)), "", t.TempDir(), "", false)
		}
		logOn(t, h, sent)
		name := utf16z("Printer on the server")
		h.ProcessPDU(printerCacheEvent(rdpdrAddPrinterEvent, []byte("PRN1\x00\x00\x00\x00"), le32(0), le32(0),
			le32(uint32(len(name))), le32(1), name, []byte{0xCC}))
		for i := range uint32(8) {
			if got := cachedConfig(t, h, i); (i == 1) != bytes.Equal(got, []byte{0xCC}) {
				t.Fatalf("printer %d holds %x", i, got)
			}
		}
	}
}

// TestPrinterCacheLengths checks printer cache events whose lengths add
// up past the message, or wrap around 32 bits: they are dropped without
// a panic and change no printer.
func TestPrinterCacheLengths(t *testing.T) {
	port := []byte("PRN0\x00\x00\x00\x00")
	tests := []struct {
		name string
		msg  []byte
	}{
		{"add lengths that wrap", printerCacheEvent(rdpdrAddPrinterEvent, port, le32(0), le32(10), le32(0xFFFFFFFA), le32(0), make([]byte, 16))},
		{"add lengths past the message", printerCacheEvent(rdpdrAddPrinterEvent, port, le32(0), le32(0), le32(4), le32(100), make([]byte, 16))},
		{"update name length that wraps", printerCacheEvent(rdpdrUpdatePrinterEvent, le32(0xFFFFFFFF), le32(1), make([]byte, 16))},
		{"update lengths past the message", printerCacheEvent(rdpdrUpdatePrinterEvent, le32(4), le32(100), make([]byte, 16))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, _ := newCoreHandler()
			h.AddPrinter(0, "", "", t.TempDir(), "", false)
			func() {
				defer func() {
					if v := recover(); v != nil {
						t.Errorf("panicked: %v", v)
					}
				}()
				h.ProcessPDU(tt.msg)
			}()
			if got := cachedConfig(t, h, 0); got != nil {
				t.Errorf("printer holds %x", got)
			}
		})
	}
}

// TestDriveCreateMissingOrReadOnly checks the dispositions whose MS-SMB2
// meaning depends on whether the file exists: FILE_OVERWRITE fails on a
// missing file, FILE_OVERWRITE_IF and FILE_SUPERSEDE create it and say
// FILE_CREATED, and FILE_OPEN_IF opens an existing read-only file.
func TestDriveCreateMissingOrReadOnly(t *testing.T) {
	tests := []struct {
		name        string
		path        string
		disposition uint32
		status      uint32
		info        byte
		content     string
	}{
		{"overwrite a missing file", "new.txt", FileOverwrite, StatusObjectNameNotFound, 0, "-"},
		{"overwrite or create a missing file", "new.txt", FileOverwriteIf, StatusSuccess, FileCreated, ""},
		{"supersede a missing file", "new.txt", FileSupersede, StatusSuccess, FileCreated, ""},
		{"open or create a read-only file", "sub/inner.txt", FileOpenIf, StatusSuccess, FileOpened, "12345"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dh := newDriveHarness(t, false)
			if err := os.Chmod(filepath.Join(dh.root, "sub/inner.txt"), 0o400); err != nil {
				t.Fatal(err)
			}
			status, out := dh.irp(IrpCreate, 0, 0, createReq(tt.path, tt.disposition, 0))
			want := make([]byte, 5)
			if tt.status == StatusSuccess {
				want = append(le32(1), tt.info)
			}
			if status != tt.status || !bytes.Equal(out, want) {
				t.Errorf("status %#x, output %x; want %#x, %x", status, out, tt.status, want)
			}
			checkShare(t, dh.root, tt.path, tt.content)
		})
	}
}

// TestReadOnlyDriveHandles checks that a read-only drive opens files for
// reading only, so that no handle it holds can change the share.
func TestReadOnlyDriveHandles(t *testing.T) {
	dh := newDriveHarness(t, true)
	of, ok := dh.d.file(dh.open("file.txt", 0))
	if !ok {
		t.Fatal("the opened file is not registered")
	}
	if _, err := of.f.WriteAt([]byte("X"), 0); err == nil {
		t.Error("a read-only drive's handle accepted a write")
	}
	checkShare(t, dh.root, "file.txt", "hello")
}

// TestDriveOpenFileLimit checks that a server can hold 4096 handles open,
// that the next create fails with STATUS_TOO_MANY_OPENED_FILES and leaves
// the share as it was, and that closing one handle allows one more, also
// after a create that failed.
func TestDriveOpenFileLimit(t *testing.T) {
	dh := newDriveHarness(t, false)
	var last uint32
	for range 4096 {
		last = dh.open("sub/inner.txt", 0)
	}
	create := func(path string, disposition, options, want uint32) {
		t.Helper()
		status, out := dh.irp(IrpCreate, 0, 0, createReq(path, disposition, options))
		if status != want || len(out) != 5 || (want != StatusSuccess && !bytes.Equal(out, make([]byte, 5))) {
			t.Fatalf("creating %q: status %#x, output %x; want %#x", path, status, out, want)
		}
	}
	create("sub/inner.txt", FileOpen, 0, StatusTooManyOpenedFiles)
	for _, tt := range []struct {
		path                 string
		disposition, options uint32
		content              string
	}{
		{"file.txt", FileOverwrite, 0, "hello"},
		{"file.txt", FileSupersede, 0, "hello"},
		{"new.txt", FileCreate, 0, "-"},
		{"newdir", FileCreate, FileDirectoryFile, "-"},
	} {
		create(tt.path, tt.disposition, tt.options, StatusTooManyOpenedFiles)
		checkShare(t, dh.root, tt.path, tt.content)
	}
	if status, _ := dh.irp(IrpClose, 0, last, make([]byte, 32)); status != StatusSuccess {
		t.Fatalf("close: status %#x", status)
	}
	create("missing", FileOpen, 0, StatusObjectNameNotFound)
	create("new.txt", FileCreate, 0, StatusSuccess)
	create("file.txt", FileOverwrite, 0, StatusTooManyOpenedFiles)
	checkShare(t, dh.root, "file.txt", "hello")
}

// TestDosNameNonASCII checks that a device name's bytes outside ASCII
// become '_' in its 8-byte PreferredDosName, which keeps seven of them.
func TestDosNameNonASCII(t *testing.T) {
	h, sent := newCoreHandler()
	h.AddDrive(7, "Données", t.TempDir(), false)
	defer h.Close()
	if _, names := announcedDevices(t, logOn(t, h, sent)); !slices.Equal(names, []string{"Donn__e"}) {
		t.Errorf("DOS names %q", names)
	}
}
