package rdpdr

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// setInfo sends a set information request and returns its status.
func (dh *driveHarness) setInfo(id, class uint32, buffer []byte) uint32 {
	dh.t.Helper()
	status, _ := dh.irp(IrpSetInfo, 0, id, infoReq(class, buffer))
	return status
}

// closeFile closes a file ID, which must succeed.
func (dh *driveHarness) closeFile(id uint32) {
	dh.t.Helper()
	if status, _ := dh.irp(IrpClose, 0, id, make([]byte, 32)); status != StatusSuccess {
		dh.t.Fatalf("close: status %#x", status)
	}
}

// localRename renames a file in the share as a local program does.
func (dh *driveHarness) localRename(from, to string) {
	dh.t.Helper()
	if err := os.Rename(filepath.Join(dh.root, from), filepath.Join(dh.root, to)); err != nil {
		dh.t.Fatal(err)
	}
}

// localSave writes a new file in the share, with its parent directory, as
// a local program does. The path must be free.
func (dh *driveHarness) localSave(path, content string) {
	dh.t.Helper()
	checkShare(dh.t, dh.root, path, "-")
	full := filepath.Join(dh.root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		dh.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		dh.t.Fatal(err)
	}
}

// checkOpenFile fails unless an open file reads as content and reports
// its size.
func (dh *driveHarness) checkOpenFile(id uint32, content string) {
	dh.t.Helper()
	status, out := dh.irp(IrpRead, 0, id, readReq(64, 0))
	if want := append(le32(uint32(len(content))), content...); status != StatusSuccess || !bytes.Equal(out, want) {
		dh.t.Errorf("read: status %#x, output %x; want %x", status, out, want)
	}
	status, out = dh.irp(IrpQueryInfo, 0, id, infoReq(FileStandardInformation, nil))
	if status != StatusSuccess || len(out) != 26 {
		dh.t.Fatalf("query: status %#x, output %x", status, out)
	}
	if size := binary.LittleEndian.Uint64(out[12:20]); size != uint64(len(content)) {
		dh.t.Errorf("the open file reports size %d, want %d", size, len(content))
	}
}

// TestDriveRenameOpenFiles checks a file that is open while another handle
// renames it or its directory and a local program reuses the old name: it
// keeps its size, and deleting it removes it and not the new file.
func TestDriveRenameOpenFiles(t *testing.T) {
	for _, tt := range []struct {
		name, path, from, to, moved, content string
	}{
		{"file", "file.txt", "file.txt", "saved.txt", "saved.txt", "hello"},
		{"directory", "sub/inner.txt", "sub", "moved", "moved/inner.txt", "12345"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name == "directory" && runtime.GOOS == "windows" {
				t.Skip("Windows does not rename a directory that holds an open file")
			}
			dh := newDriveHarness(t, false)
			first, second := dh.open(tt.path, 0), dh.open(tt.from, 0)
			if status := dh.setInfo(second, FileRenameInformation, renameReq(false, tt.to)); status != StatusSuccess {
				t.Fatalf("rename: status %#x", status)
			}
			dh.closeFile(second)
			checkShare(t, dh.root, tt.moved, tt.content)
			dh.localSave(tt.path, "new")
			dh.checkOpenFile(first, tt.content)
			if status := dh.setInfo(first, FileDispositionInformation, []byte{1}); status != StatusSuccess {
				t.Errorf("deleting: status %#x", status)
			}
			dh.closeFile(first)
			checkShare(t, dh.root, tt.path, "new")
			checkShare(t, dh.root, tt.moved, "-")
		})
	}
}

// TestDriveRenameKeepsSimilarNames checks that renaming a directory leaves
// the path of an open file whose name only begins with the directory's.
func TestDriveRenameKeepsSimilarNames(t *testing.T) {
	dh := newDriveHarness(t, false)
	dh.localSave("subway.txt", "tunnel")
	file, dir := dh.open("subway.txt", 0), dh.open("sub", FileDirectoryFile)
	if status := dh.setInfo(dir, FileRenameInformation, renameReq(false, "moved")); status != StatusSuccess {
		t.Fatalf("rename: status %#x", status)
	}
	if status := dh.setInfo(file, FileDispositionInformation, []byte{1}); status != StatusSuccess {
		t.Errorf("deleting: status %#x", status)
	}
	dh.closeFile(file)
	checkShare(t, dh.root, "subway.txt", "-")
}

// TestDriveLocalRename checks an open file that a local program moved away:
// it keeps its size, and renaming or deleting it is refused, whether its
// old name is free or holds a new file, which stays.
func TestDriveLocalRename(t *testing.T) {
	for _, tt := range []struct {
		name, saved string
		status      uint32
	}{
		{"free name", "-", StatusObjectNameNotFound},
		{"new file", "new", StatusAccessDenied},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dh := newDriveHarness(t, false)
			id := dh.open("file.txt", 0)
			dh.localRename("file.txt", "backup.txt")
			if tt.saved != "-" {
				dh.localSave("file.txt", tt.saved)
			}
			dh.checkOpenFile(id, "hello")
			if status := dh.setInfo(id, FileRenameInformation, renameReq(true, "renamed.txt")); status != tt.status {
				t.Errorf("rename: status %#x, want %#x", status, tt.status)
			}
			if status := dh.setInfo(id, FileDispositionInformation, []byte{1}); status != tt.status {
				t.Errorf("deleting: status %#x, want %#x", status, tt.status)
			}
			if status := dh.setInfo(id, FileDispositionInformation, []byte{0}); status != StatusSuccess {
				t.Errorf("keeping: status %#x", status)
			}
			dh.closeFile(id)
			checkShare(t, dh.root, "file.txt", tt.saved)
			checkShare(t, dh.root, "backup.txt", "hello")
			checkShare(t, dh.root, "renamed.txt", "-")
		})
	}
}

// TestDriveLocalRenameBeforeClose checks that closing a file marked for
// deletion keeps a file that a local program saved under its name since.
func TestDriveLocalRenameBeforeClose(t *testing.T) {
	dh := newDriveHarness(t, false)
	id := dh.open("file.txt", 0)
	if status := dh.setInfo(id, FileDispositionInformation, []byte{1}); status != StatusSuccess {
		t.Fatalf("deleting: status %#x", status)
	}
	dh.localRename("file.txt", "backup.txt")
	dh.localSave("file.txt", "new")
	dh.closeFile(id)
	checkShare(t, dh.root, "file.txt", "new")
	checkShare(t, dh.root, "backup.txt", "hello")
}

// TestDriveRenameHidden checks that an open file's attributes follow its
// new name, where a leading dot hides a file.
func TestDriveRenameHidden(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has a hidden attribute instead")
	}
	dh := newDriveHarness(t, false)
	id := dh.open("file.txt", 0)
	attributes := func() uint32 {
		t.Helper()
		status, out := dh.irp(IrpQueryInfo, 0, id, infoReq(FileAttributeTagInformation, nil))
		if status != StatusSuccess || len(out) != 12 {
			t.Fatalf("query: status %#x, output %x", status, out)
		}
		return binary.LittleEndian.Uint32(out[4:8])
	}
	if got := attributes(); got != FileAttrNormal {
		t.Errorf("attributes %#x before the rename", got)
	}
	if status := dh.setInfo(id, FileRenameInformation, renameReq(false, ".file.txt")); status != StatusSuccess {
		t.Fatalf("rename: status %#x", status)
	}
	if got := attributes(); got != FileAttrHidden {
		t.Errorf("attributes %#x after the rename, want hidden", got)
	}
}
