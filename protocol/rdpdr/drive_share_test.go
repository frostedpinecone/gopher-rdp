package rdpdr

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// DesiredAccess values the sharing tests ask for.
const (
	testRead       = 0x00120089 // FILE_GENERIC_READ
	testWrite      = 0x00120116 // FILE_GENERIC_WRITE
	testAppend     = 0x00000004
	testExecute    = 0x00000020
	testDelete     = 0x00010000
	testAttributes = 0x00100180 // attributes and SYNCHRONIZE
)

// shareReq builds a create request with the given access and sharing.
func shareReq(path string, access, share, disposition, options uint32) []byte {
	req := createReq(path, disposition, options)
	binary.LittleEndian.PutUint32(req[0:4], access)
	binary.LittleEndian.PutUint32(req[16:20], share)
	return req
}

// openShared opens an existing file with the given access and sharing.
func (dh *driveHarness) openShared(path string, access, share uint32) uint32 {
	dh.t.Helper()
	status, out := dh.irp(IrpCreate, 0, 0, shareReq(path, access, share, FileOpen, 0))
	if status != StatusSuccess || len(out) != 5 {
		dh.t.Fatalf("open %q with access %#x and sharing %d: status %#x, output %x", path, access, share, status, out)
	}
	return binary.LittleEndian.Uint32(out)
}

// TestDriveSharing opens file.txt twice and checks whether the second open
// is allowed: each open must share what the other one does. A refused open
// leaves the file alone and holds nothing, and closing the first makes room
// for it.
func TestDriveSharing(t *testing.T) {
	const r, w, d = fileShareRead, fileShareWrite, fileShareDelete
	type open struct{ access, share uint32 }
	for _, tt := range []struct {
		name                 string
		first, second        open
		disposition, options uint32
		refused              bool
	}{
		{"exclusive first", open{testRead, 0}, open{testRead, r | w | d}, FileOpen, 0, true},
		{"exclusive second", open{testRead, r | w | d}, open{testRead, 0}, FileOpen, 0, true},
		{"readers", open{testRead, r}, open{testRead, r}, FileOpen, 0, false},
		{"execute counts as reading", open{testRead, w | d}, open{testExecute, r}, FileOpen, 0, true},
		{"writer among readers", open{testRead, r}, open{testWrite, r | w | d}, FileOpen, 0, true},
		{"appending counts as writing", open{testRead, r | d}, open{testAppend, r}, FileOpen, 0, true},
		{"reader that refuses a writer", open{testWrite, r | w}, open{testRead, r}, FileOpen, 0, true},
		{"reader that allows a writer", open{testWrite, r}, open{testRead, w}, FileOpen, 0, false},
		{"delete", open{testRead, r | w}, open{testDelete, r | w | d}, FileOpen, 0, true},
		{"shared delete", open{testRead, d}, open{testDelete, r}, FileOpen, 0, false},
		{"delete on close", open{testRead, r | w}, open{testRead, r | w | d}, FileOpen, FileDeleteOnClose, true},
		{"generic read", open{0x80000000, r}, open{testWrite, w}, FileOpen, 0, true},
		{"generic write", open{testRead, r}, open{0x40000000, r}, FileOpen, 0, true},
		{"generic execute", open{testRead, w}, open{0x20000000, r}, FileOpen, 0, true},
		{"generic all", open{testRead, r | w}, open{0x10000000, r}, FileOpen, 0, true},
		{"maximum allowed", open{testRead, r | w}, open{0x02000000, r}, FileOpen, 0, true},
		{"attributes of an exclusive file", open{testWrite, 0}, open{testAttributes, 0}, FileOpen, 0, false},
		{"exclusive after attributes", open{testAttributes, 0}, open{testWrite, 0}, FileOpen, 0, false},
		{"overwriting counts as writing", open{testRead, r | d}, open{testAttributes, r | w | d}, FileOverwrite, 0, true},
		{"overwriting or creating counts as writing", open{testRead, r | d}, open{testAttributes, r | w | d}, FileOverwriteIf, 0, true},
		{"shared overwriting", open{testRead, w}, open{testAttributes, r}, FileOverwrite, 0, false},
		{"superseding counts as deleting", open{testRead, r | w}, open{testAttributes, r | w | d}, FileSupersede, 0, true},
		{"shared superseding", open{testRead, d}, open{testAttributes, r}, FileSupersede, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dh := newDriveHarness(t, false)
			first := dh.openShared("file.txt", tt.first.access, tt.first.share)
			second := shareReq("file.txt", tt.second.access, tt.second.share, tt.disposition, tt.options)
			status, _ := dh.irp(IrpCreate, 0, 0, second)
			if !tt.refused {
				if status != StatusSuccess {
					t.Errorf("second open: status %#x", status)
				}
				return
			}
			if status != StatusSharingViolation {
				t.Errorf("second open: status %#x, want a sharing violation", status)
			}
			checkShare(t, dh.root, "file.txt", "hello")
			dh.closeFile(first)
			if status, _ := dh.irp(IrpCreate, 0, 0, second); status != StatusSuccess {
				t.Errorf("second open after the first closed: status %#x", status)
			}
		})
	}
}

// TestDriveSharingIdentity checks that an exclusive open guards the file and
// not its name: also under another name, after a rename and in a directory,
// but not a new file that took its name.
func TestDriveSharingIdentity(t *testing.T) {
	dh := newDriveHarness(t, false)
	id := dh.openShared("file.txt", testRead|testDelete, 0)
	try := func(path string, want uint32) {
		t.Helper()
		status, out := dh.irp(IrpCreate, 0, 0, shareReq(path, testRead, 7, FileOpen, 0))
		if status != want {
			t.Errorf("open %q: status %#x, want %#x", path, status, want)
		}
		if status == StatusSuccess {
			dh.closeFile(binary.LittleEndian.Uint32(out))
		}
	}
	try("sub/inner.txt", StatusSuccess)
	if err := os.Link(filepath.Join(dh.root, "file.txt"), filepath.Join(dh.root, "link.txt")); err != nil {
		t.Logf("no hard links here: %v", err)
	} else {
		try("link.txt", StatusSharingViolation)
	}
	if status := dh.setInfo(id, FileRenameInformation, renameReq(false, "renamed.txt")); status != StatusSuccess {
		t.Fatalf("rename: status %#x", status)
	}
	dh.localSave("file.txt", "new")
	try("file.txt", StatusSuccess)
	try("renamed.txt", StatusSharingViolation)
	dh.closeFile(id)
	try("renamed.txt", StatusSuccess)

	dir := dh.openShared("sub", testRead, 0)
	try("sub", StatusSharingViolation)
	try("sub/inner.txt", StatusSuccess)
	dh.closeFile(dir)
	try("sub", StatusSuccess)
}

// TestDriveSharingCreate checks creates while a file is open exclusively: a
// new file is guarded from the start, by what its create asked for, and one
// that must not exist yet fails as a collision.
func TestDriveSharingCreate(t *testing.T) {
	dh := newDriveHarness(t, false)
	status, _ := dh.irp(IrpCreate, 0, 0, shareReq("new.txt", testWrite, 0, FileCreate, 0))
	if status != StatusSuccess {
		t.Fatalf("create: status %#x", status)
	}
	for disposition, want := range map[uint32]uint32{FileOpen: StatusSharingViolation, FileOpenIf: StatusSharingViolation, FileCreate: StatusObjectNameCollision} {
		if status, _ := dh.irp(IrpCreate, 0, 0, shareReq("new.txt", testRead, 7, disposition, 0)); status != want {
			t.Errorf("disposition %d: status %#x, want %#x", disposition, status, want)
		}
	}
	// A create that found nothing to overwrite only reads its new file.
	if status, _ := dh.irp(IrpCreate, 0, 0, shareReq("other.txt", testRead, 7, FileOverwriteIf, 0)); status != StatusSuccess {
		t.Fatalf("overwrite or create: status %#x", status)
	}
	dh.openShared("other.txt", testRead, fileShareRead)
}

// TestDriveSharingReadOnly checks a read-only drive, where every open only
// reads and no reader can keep others from reading.
func TestDriveSharingReadOnly(t *testing.T) {
	dh := newDriveHarness(t, true)
	dh.openShared("file.txt", testRead|testWrite, 0)
	dh.openShared("file.txt", testRead|testWrite|testDelete, 0)
}

// TestDriveSharingLocalReplace checks that a file opened exclusively does
// not guard another one that a local program put in its place.
func TestDriveSharingLocalReplace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps the name of an open file")
	}
	dh := newDriveHarness(t, false)
	dh.openShared("file.txt", testWrite, 0)
	if err := os.Remove(filepath.Join(dh.root, "file.txt")); err != nil {
		t.Fatal(err)
	}
	dh.localSave("file.txt", "new")
	dh.openShared("file.txt", testWrite, 0)
}
