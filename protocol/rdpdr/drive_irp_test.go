package rdpdr

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// testDriveID and testCompletionID identify the drive and the request
// in every IRP the drive tests send.
const (
	testDriveID      = 7
	testCompletionID = 0x55
)

// testMtime is the modification time the drive fixtures get, and
// testFiletime the same instant as a FILETIME, computed separately.
var (
	testMtime    = time.Date(2020, 1, 2, 3, 4, 5, 678901200, time.UTC)
	testFiletime = le64(0x01d5c1194b2b9814)
)

// driveHarness is a handler with one redirected drive over a temporary
// directory. It records every message the handler sends.
type driveHarness struct {
	t    *testing.T
	h    *Handler
	d    *DiskDevice
	root string
	sent [][]byte
}

// newDriveHarness shares a new directory holding file.txt ("hello"),
// sub/inner.txt ("12345") and an empty directory, all modified at testMtime.
func newDriveHarness(t *testing.T, readOnly bool) *driveHarness {
	t.Helper()
	dh := &driveHarness{t: t, root: t.TempDir()}
	for _, dir := range []string{"sub", "empty"} {
		if err := os.Mkdir(filepath.Join(dh.root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range map[string]string{"file.txt": "hello", "sub/inner.txt": "12345"} {
		if err := os.WriteFile(filepath.Join(dh.root, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"file.txt", "sub/inner.txt", "sub", "empty", "."} {
		if err := os.Chtimes(filepath.Join(dh.root, name), testMtime, testMtime); err != nil {
			t.Fatal(err)
		}
	}
	dh.h = NewHandler(func(p []byte) error {
		dh.sent = append(dh.sent, slices.Clone(p))
		return nil
	}, slog.New(slog.DiscardHandler), "PC")
	dh.h.AddDrive(testDriveID, "share", dh.root, readOnly)
	t.Cleanup(dh.h.Close)
	d, ok := dh.h.devices[testDriveID].(*DiskDevice)
	if !ok {
		t.Fatal("the drive is not a DiskDevice")
	}
	dh.d = d
	return dh
}

// irp sends one request and returns the status and the output after the
// DR_DEVICE_IOCOMPLETION header. It fails unless exactly one completion
// for the request was sent, and reports a panic as a failure: no request
// may crash the client.
func (dh *driveHarness) irp(major, minor, fileID uint32, payload []byte) (status uint32, out []byte) {
	dh.t.Helper()
	dh.sent = nil
	func() {
		defer func() {
			if v := recover(); v != nil {
				dh.t.Errorf("IRP %d/%d panicked: %v", major, minor, v)
			}
		}()
		dh.d.HandleIRP(dh.h, &IORequest{DeviceID: testDriveID, FileID: fileID, CompletionID: testCompletionID,
			MajorFn: major, MinorFn: minor, Payload: payload})
	}()
	// Component "rD", PacketId "CI", DeviceId and CompletionId.
	header := slices.Concat([]byte{0x72, 0x44, 0x43, 0x49}, le32(testDriveID), le32(testCompletionID))
	if len(dh.sent) != 1 || len(dh.sent[0]) < 16 || !bytes.Equal(dh.sent[0][:12], header) {
		dh.t.Fatalf("IRP %d/%d sent %x", major, minor, dh.sent)
	}
	return binary.LittleEndian.Uint32(dh.sent[0][12:16]), dh.sent[0][16:]
}

// open opens path with FILE_OPEN and returns its file ID.
func (dh *driveHarness) open(path string, options uint32) uint32 {
	dh.t.Helper()
	status, out := dh.irp(IrpCreate, 0, 0, createReq(path, FileOpen, options))
	if status != StatusSuccess || len(out) != 5 {
		dh.t.Fatalf("open %q: status %#x, output %x", path, status, out)
	}
	return binary.LittleEndian.Uint32(out[0:4])
}

// le32 and le64 write little-endian fields for test messages.
func le32(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }

// le64 writes a little-endian 64-bit field.
func le64(v uint64) []byte { return binary.LittleEndian.AppendUint64(nil, v) }

// utf16z encodes s as null-terminated UTF-16LE, as Windows sends paths.
func utf16z(s string) []byte { return append(encodeUTF16LE(s), 0, 0) }

// createReq builds a DR_CREATE_REQ (MS-RDPEFS 2.2.1.4.1) after its
// DeviceIoRequest header.
func createReq(path string, disposition, options uint32) []byte {
	name := utf16z(path)
	return slices.Concat(le32(0x0012019F), make([]byte, 8), le32(0), le32(7), le32(disposition), le32(options),
		le32(uint32(len(name))), name)
}

// readReq builds a DR_READ_REQ (MS-RDPEFS 2.2.1.4.3).
func readReq(length uint32, offset uint64) []byte {
	return slices.Concat(le32(length), le64(offset), make([]byte, 20))
}

// writeReq builds a DR_WRITE_REQ (MS-RDPEFS 2.2.1.4.4) whose Length is
// the size of data.
func writeReq(offset uint64, data []byte) []byte {
	return slices.Concat(le32(uint32(len(data))), le64(offset), make([]byte, 20), data)
}

// infoReq builds a query or set information request (MS-RDPEFS 2.2.3.3.6,
// 2.2.3.3.8 and 2.2.3.3.9): FsInformationClass, Length, 24 bytes of
// padding and the buffer.
func infoReq(class uint32, buffer []byte) []byte {
	return slices.Concat(le32(class), le32(uint32(len(buffer))), make([]byte, 24), buffer)
}

// dirReq builds a DR_DRIVE_QUERY_DIRECTORY_REQ (MS-RDPEFS 2.2.3.3.10).
func dirReq(class uint32, initial bool, pattern string) []byte {
	var path []byte
	if pattern != "" {
		path = utf16z(pattern)
	}
	first := byte(0)
	if initial {
		first = 1
	}
	return slices.Concat(le32(class), []byte{first}, le32(uint32(len(path))), make([]byte, 23), path)
}

// TestDriveCreateDispositions checks each create disposition on files and
// directories, writable and read-only: the status, the Information value
// and what the share holds afterwards.
func TestDriveCreateDispositions(t *testing.T) {
	tests := []struct {
		name                 string
		path                 string
		disposition, options uint32
		readOnly             bool
		status               uint32
		info                 byte
		check                string // path that must then hold content, "-" when it must be absent
		content              string
	}{
		{"open a file", "file.txt", FileOpen, 0, false, StatusSuccess, FileOpened, "file.txt", "hello"},
		{"open a missing file", "missing", FileOpen, 0, false, StatusObjectNameNotFound, 0, "missing", "-"},
		{"create a file", "new.txt", FileCreate, 0, false, StatusSuccess, FileCreated, "new.txt", ""},
		{"create an existing file", "file.txt", FileCreate, 0, false, StatusObjectNameCollision, 0, "file.txt", "hello"},
		{"open or create a new file", "new.txt", FileOpenIf, 0, false, StatusSuccess, FileCreated, "new.txt", ""},
		{"open or create a file", "file.txt", FileOpenIf, 0, false, StatusSuccess, FileOpened, "file.txt", "hello"},
		{"overwrite a file", "file.txt", FileOverwrite, 0, false, StatusSuccess, FileOverwritten, "file.txt", ""},
		{"overwrite or create a file", "file.txt", FileOverwriteIf, 0, false, StatusSuccess, FileOverwritten, "file.txt", ""},
		{"supersede a file", "file.txt", FileSupersede, 0, false, StatusSuccess, FileSuperseded, "file.txt", ""},
		{"open with another disposition", "file.txt", 9, 0, false, StatusSuccess, FileOpened, "file.txt", "hello"},
		{"open a directory", "sub", FileOpen, FileDirectoryFile, false, StatusSuccess, FileOpened, "sub/inner.txt", "12345"},
		{"open a directory without options", "sub", FileOpen, 0, false, StatusSuccess, FileOpened, "sub/inner.txt", "12345"},
		{"create a directory", "newdir", FileCreate, FileDirectoryFile, false, StatusSuccess, FileCreated, "newdir", "dir"},
		{"create an existing directory", "sub", FileCreate, FileDirectoryFile, false, StatusObjectNameCollision, 0, "sub", "dir"},
		{"open or create a new directory", "newdir", FileOpenIf, FileDirectoryFile, false, StatusSuccess, FileCreated, "newdir", "dir"},
		{"open or create a directory", "sub", FileOpenIf, FileDirectoryFile, false, StatusSuccess, FileOpened, "sub", "dir"},
		{"open a directory as a file", "sub", FileOpen, FileNonDirectoryFile, false, StatusFileIsADirectory, 0, "sub", "dir"},
		{"leave the share", "../outside", FileOpenIf, 0, false, StatusAccessDenied, 0, "../outside", "-"},
		{"read-only open", "file.txt", FileOpen, 0, true, StatusSuccess, FileOpened, "file.txt", "hello"},
		{"read-only open or create", "file.txt", FileOpenIf, 0, true, StatusSuccess, FileOpened, "file.txt", "hello"},
		{"read-only open or create a new file", "new.txt", FileOpenIf, 0, true, StatusAccessDenied, 0, "new.txt", "-"},
		{"read-only create", "new.txt", FileCreate, 0, true, StatusAccessDenied, 0, "new.txt", "-"},
		{"read-only overwrite", "file.txt", FileOverwriteIf, 0, true, StatusAccessDenied, 0, "file.txt", "hello"},
		{"read-only supersede", "file.txt", FileSupersede, 0, true, StatusAccessDenied, 0, "file.txt", "hello"},
		{"read-only directory", "newdir", FileCreate, FileDirectoryFile, true, StatusAccessDenied, 0, "newdir", "-"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dh := newDriveHarness(t, tt.readOnly)
			status, out := dh.irp(IrpCreate, 0, 0, createReq(tt.path, tt.disposition, tt.options))
			want := make([]byte, 5)
			if tt.status == StatusSuccess {
				want = append(le32(1), tt.info)
			}
			if status != tt.status || !bytes.Equal(out, want) {
				t.Errorf("status %#x, output %x; want %#x, %x", status, out, tt.status, want)
			}
			checkShare(t, dh.root, tt.check, tt.content)
		})
	}
}

// checkShare fails unless path under root holds content: "-" for a path
// that must not exist and "dir" for a directory.
func checkShare(t *testing.T, root, path, content string) {
	t.Helper()
	fi, err := os.Stat(filepath.Join(root, path))
	switch {
	case content == "-":
		if !os.IsNotExist(err) {
			t.Errorf("%s exists: %v", path, err)
		}
	case err != nil:
		t.Errorf("%s: %v", path, err)
	case content == "dir":
		if !fi.IsDir() {
			t.Errorf("%s is not a directory", path)
		}
	default:
		if data, err := os.ReadFile(filepath.Join(root, path)); err != nil || string(data) != content {
			t.Errorf("%s holds %q, %v; want %q", path, data, err, content)
		}
	}
}

// TestDriveReadWrite checks reads within and across the end of a file,
// and writes that extend it or carry more data than their Length.
func TestDriveReadWrite(t *testing.T) {
	dh := newDriveHarness(t, false)
	id := dh.open("file.txt", 0)
	for _, tt := range []struct {
		length uint32
		offset uint64
		want   []byte
	}{
		{5, 0, slices.Concat(le32(5), []byte("hello"))},
		{10, 2, slices.Concat(le32(3), []byte("llo"))},
		{0, 0, le32(0)},
	} {
		if status, out := dh.irp(IrpRead, 0, id, readReq(tt.length, tt.offset)); status != StatusSuccess || !bytes.Equal(out, tt.want) {
			t.Errorf("read %d at %d: status %#x, output %x; want %x", tt.length, tt.offset, status, out, tt.want)
		}
	}
	if status, out := dh.irp(IrpWrite, 0, id, writeReq(5, []byte(" world"))); status != StatusSuccess ||
		!bytes.Equal(out, append(le32(6), 0)) {
		t.Errorf("write: status %#x, output %x", status, out)
	}
	// Length 2 with three bytes of data writes two.
	short := slices.Concat(le32(2), le64(0), make([]byte, 20), []byte("HEL"))
	if status, out := dh.irp(IrpWrite, 0, id, short); status != StatusSuccess || !bytes.Equal(out, append(le32(2), 0)) {
		t.Errorf("short write: status %#x, output %x", status, out)
	}
	checkShare(t, dh.root, "file.txt", "HEllo world")
}

// TestDriveQueryInformation checks FileBasicInformation,
// FileStandardInformation and FileAttributeTagInformation for a file, a
// read-only file and a directory. MS-RDPEFS leaves out the Reserved
// fields of the first two.
func TestDriveQueryInformation(t *testing.T) {
	dh := newDriveHarness(t, false)
	if err := os.Chmod(filepath.Join(dh.root, "sub/inner.txt"), 0o400); err != nil {
		t.Fatal(err)
	}
	file, readOnly, dir := dh.open("file.txt", 0), dh.open("sub/inner.txt", 0), dh.open("sub", FileDirectoryFile)
	times := slices.Repeat(testFiletime, 4)
	tests := []struct {
		name  string
		id    uint32
		class uint32
		want  []byte
	}{
		{"file basic", file, FileBasicInformation, slices.Concat(le32(36), times, le32(0x80))},
		{"file standard", file, FileStandardInformation, slices.Concat(le32(22), le64(4096), le64(5), le32(1), []byte{0, 0})},
		{"file attribute tag", file, FileAttributeTagInformation, slices.Concat(le32(8), le32(0x80), le32(0))},
		{"read-only file attribute tag", readOnly, FileAttributeTagInformation, slices.Concat(le32(8), le32(0x01), le32(0))},
		{"directory basic", dir, FileBasicInformation, slices.Concat(le32(36), times, le32(0x10))},
		{"directory standard", dir, FileStandardInformation, slices.Concat(le32(22), make([]byte, 16), le32(1), []byte{0, 1})},
	}
	for _, tt := range tests {
		if status, out := dh.irp(IrpQueryInfo, 0, tt.id, infoReq(tt.class, nil)); status != StatusSuccess || !bytes.Equal(out, tt.want) {
			t.Errorf("%s: status %#x, output %x\nwant %x", tt.name, status, out, tt.want)
		}
	}
}

// TestDriveQueryVolume checks each volume information class the drive
// answers. MS-RDPEFS leaves out the volume information's Reserved byte.
func TestDriveQueryVolume(t *testing.T) {
	dh := newDriveHarness(t, false)
	share, fat32 := encodeUTF16LE("share"), encodeUTF16LE("FAT32")
	tests := []struct {
		class uint32
		want  []byte
	}{
		{FileFsVolumeInformation, slices.Concat(le32(27), le64(0), le32(0x12345678), le32(10), []byte{0}, share)},
		{FileFsSizeInformation, slices.Concat(le32(24), le64(1<<20), le64(512<<10), le32(8), le32(512))},
		{FileFsFullSizeInformation, slices.Concat(le32(32), le64(1<<20), le64(512<<10), le64(512<<10), le32(8), le32(512))},
		{FileFsAttributeInformation, slices.Concat(le32(22), le32(7), le32(260), le32(10), fat32)},
		{FileFsDeviceInformation, slices.Concat(le32(8), le32(7), le32(0))},
	}
	for _, tt := range tests {
		if status, out := dh.irp(IrpQueryVolume, 0, 0, infoReq(tt.class, nil)); status != StatusSuccess || !bytes.Equal(out, tt.want) {
			t.Errorf("class %d: status %#x, output %x\nwant %x", tt.class, status, out, tt.want)
		}
	}
}

// dirEntry is the FILE_*_INFORMATION entry for sub/inner.txt in the
// given class, after its Length field.
func dirEntry(class uint32) []byte {
	name := encodeUTF16LE("inner.txt")
	common := slices.Concat(le32(0), le32(0), slices.Repeat(testFiletime, 4), le64(5), le64(4096), le32(0x80), le32(uint32(len(name))))
	switch class {
	case FileNamesInformation:
		return slices.Concat(le32(0), le32(0), le32(uint32(len(name))), name)
	case FileFullDirectoryInformation:
		return slices.Concat(common, le32(0), name)
	case FileBothDirectoryInformation:
		// EaSize, ShortNameLength and ShortName; MS-RDPEFS leaves out
		// the Reserved byte.
		return slices.Concat(common, le32(0), []byte{0}, make([]byte, 24), name)
	default:
		return slices.Concat(common, name)
	}
}

// TestDriveQueryDirectory checks a directory listing one entry per
// request, "." and ".." included for "*", in each information class.
func TestDriveQueryDirectory(t *testing.T) {
	for _, class := range []uint32{FileDirectoryInformation, FileFullDirectoryInformation, FileBothDirectoryInformation, FileNamesInformation} {
		dh := newDriveHarness(t, false)
		id := dh.open("sub", FileDirectoryFile)
		var names []string
		for i := range 4 {
			status, out := dh.irp(IrpDirControl, IrpMnQueryDir, id, dirReq(class, i == 0, `\sub\*`))
			if status == StatusNoMoreFiles {
				if !bytes.Equal(out, make([]byte, 5)) {
					t.Errorf("class %d: no more files with output %x", class, out)
				}
				break
			}
			if status != StatusSuccess || len(out) < 4 || int(binary.LittleEndian.Uint32(out)) != len(out)-4 {
				t.Fatalf("class %d: status %#x, output %x", class, status, out)
			}
			entry := out[4:]
			lengthAt := 60 // FileNameLength
			if class == FileNamesInformation {
				lengthAt = 8
			}
			nameLen := binary.LittleEndian.Uint32(entry[lengthAt : lengthAt+4])
			name := decodeUTF16LE(entry[len(entry)-int(nameLen):])
			names = append(names, name)
			if name == "inner.txt" && !bytes.Equal(entry, dirEntry(class)) {
				t.Errorf("class %d: entry %x\nwant %x", class, entry, dirEntry(class))
			}
		}
		if !slices.Equal(names, []string{".", "..", "inner.txt"}) {
			t.Errorf("class %d: listed %q", class, names)
		}
	}
}

// TestDriveQueryDirectoryPatterns checks which entries a pattern lists:
// "." and ".." only for patterns that match everything, and names
// matched without regard to case.
func TestDriveQueryDirectoryPatterns(t *testing.T) {
	tests := []struct {
		pattern string
		want    []string
	}{
		{`\*`, []string{".", "..", "empty", "file.txt", "sub"}},
		{`\*.*`, []string{".", "..", "empty", "file.txt", "sub"}},
		{`\*.txt`, []string{"file.txt"}},
		{`\FILE.TXT`, []string{"file.txt"}},
		{`\f?le.txt`, []string{"file.txt"}},
		{`\file.txt*`, []string{"file.txt"}},
		{`\nothing`, nil},
	}
	for _, tt := range tests {
		dh := newDriveHarness(t, false)
		id := dh.open("", FileDirectoryFile)
		var names []string
		for i := range 8 {
			status, out := dh.irp(IrpDirControl, IrpMnQueryDir, id, dirReq(FileNamesInformation, i == 0, tt.pattern))
			if status != StatusSuccess {
				break
			}
			names = append(names, decodeUTF16LE(out[16:]))
		}
		if !slices.Equal(names, tt.want) {
			t.Errorf("%s listed %q, want %q", tt.pattern, names, tt.want)
		}
	}
}

// TestDriveSetInformation checks what each set information class does to
// the share, writable and read-only.
func TestDriveSetInformation(t *testing.T) {
	rename := slices.Concat([]byte{1, 0}, le32(uint32(len(utf16z(`\renamed.txt`)))), utf16z(`\renamed.txt`))
	tests := []struct {
		name     string
		readOnly bool
		class    uint32
		buffer   []byte
		status   uint32
		path     string
		content  string
	}{
		{"end of file", false, FileEndOfFileInformation, le64(2), StatusSuccess, "file.txt", "he"},
		{"rename", false, FileRenameInformation, rename, StatusSuccess, "renamed.txt", "hello"},
		{"basic", false, FileBasicInformation, make([]byte, 36), StatusSuccess, "file.txt", "hello"},
		{"read-only end of file", true, FileEndOfFileInformation, le64(2), StatusAccessDenied, "file.txt", "hello"},
		{"read-only rename", true, FileRenameInformation, rename, StatusAccessDenied, "file.txt", "hello"},
		{"read-only disposition", true, FileDispositionInformation, []byte{1}, StatusAccessDenied, "file.txt", "hello"},
		{"rename out of the share", false, FileRenameInformation,
			slices.Concat([]byte{1, 0}, le32(uint32(len(utf16z(`\..\x`)))), utf16z(`\..\x`)), StatusAccessDenied, "file.txt", "hello"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dh := newDriveHarness(t, tt.readOnly)
			id := dh.open("file.txt", 0)
			if status, _ := dh.irp(IrpSetInfo, 0, id, infoReq(tt.class, tt.buffer)); status != tt.status {
				t.Errorf("status %#x, want %#x", status, tt.status)
			}
			checkShare(t, dh.root, tt.path, tt.content)
		})
	}
}

// TestDriveSetAllocation checks that an allocation size only shortens a
// file, to whole clusters, and that a refused one leaves it alone. Explorer
// reserves space this way in each file it creates.
func TestDriveSetAllocation(t *testing.T) {
	long := strings.Repeat("x", 10000)
	for _, tt := range []struct {
		name     string
		readOnly bool
		path     string
		buffer   []byte
		status   uint32
		size     int
	}{
		{"larger", false, "long.txt", le64(20000), StatusSuccess, 10000},
		{"same clusters", false, "long.txt", le64(8193), StatusSuccess, 10000},
		{"smaller", false, "long.txt", le64(4097), StatusSuccess, 8192},
		{"none", false, "long.txt", le64(0), StatusSuccess, 0},
		{"negative", false, "long.txt", le64(1<<64 - 1), StatusInvalidParameter, 10000},
		{"past the largest file", false, "long.txt", le64(1<<63 - 1), StatusInvalidParameter, 10000},
		{"short buffer", false, "long.txt", make([]byte, 7), StatusInvalidParameter, 10000},
		{"directory", false, "sub", le64(0), StatusInvalidParameter, 10000},
		{"read-only", true, "long.txt", le64(0), StatusAccessDenied, 10000},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dh := newDriveHarness(t, tt.readOnly)
			dh.localSave("long.txt", long)
			id := dh.open(tt.path, 0)
			if status := dh.setInfo(id, FileAllocationInformation, tt.buffer); status != tt.status {
				t.Errorf("status %#x, want %#x", status, tt.status)
			}
			dh.closeFile(id)
			checkShare(t, dh.root, "long.txt", long[:tt.size])
		})
	}
}

// TestDriveDeletePending checks FileDispositionInformation: a set
// DeletePending, or an empty buffer, deletes the file on close; a clear
// one keeps it, and the share's root cannot be deleted.
func TestDriveDeletePending(t *testing.T) {
	for _, tt := range []struct {
		buffer []byte
		gone   bool
	}{{[]byte{1}, true}, {nil, true}, {[]byte{0}, false}} {
		dh := newDriveHarness(t, false)
		id := dh.open("file.txt", 0)
		if status, _ := dh.irp(IrpSetInfo, 0, id, infoReq(FileDispositionInformation, tt.buffer)); status != StatusSuccess {
			t.Fatalf("buffer %x: status %#x", tt.buffer, status)
		}
		if status, out := dh.irp(IrpClose, 0, id, make([]byte, 32)); status != StatusSuccess || !bytes.Equal(out, make([]byte, 5)) {
			t.Errorf("close: status %#x, output %x", status, out)
		}
		_, err := os.Stat(filepath.Join(dh.root, "file.txt"))
		if os.IsNotExist(err) != tt.gone {
			t.Errorf("buffer %x: stat %v, want deleted %v", tt.buffer, err, tt.gone)
		}
	}
	dh := newDriveHarness(t, false)
	if status, _ := dh.irp(IrpSetInfo, 0, dh.open("", FileDirectoryFile), infoReq(FileDispositionInformation, []byte{1})); status != StatusAccessDenied {
		t.Errorf("deleting the root: status %#x", status)
	}
}

// TestDriveOtherRequests checks the replies to change notification,
// device control and a request the drive does not know.
func TestDriveOtherRequests(t *testing.T) {
	dh := newDriveHarness(t, false)
	id := dh.open("file.txt", 0)
	tests := []struct {
		name         string
		major, minor uint32
		payload      []byte
		status       uint32
		want         []byte
	}{
		{"notify change", IrpDirControl, IrpMnNotifyDir, make([]byte, 32), StatusNotSupported, make([]byte, 4)},
		{"reparse point", IrpDeviceControl, 0, slices.Concat(le32(0), le32(0), le32(0x900A8), make([]byte, 20)), StatusNotAReparsePoint, make([]byte, 4)},
		{"other control", IrpDeviceControl, 0, slices.Concat(le32(0), le32(0), le32(0x90000), make([]byte, 20)), StatusSuccess, make([]byte, 4)},
		{"other directory control", IrpDirControl, 9, nil, StatusNotSupported, nil},
		{"unknown request", 0x99, 0, nil, StatusNotSupported, nil},
	}
	for _, tt := range tests {
		if status, out := dh.irp(tt.major, tt.minor, id, tt.payload); status != tt.status || !bytes.Equal(out, tt.want) {
			t.Errorf("%s: status %#x, output %x; want %#x, %x", tt.name, status, out, tt.status, tt.want)
		}
	}
}
