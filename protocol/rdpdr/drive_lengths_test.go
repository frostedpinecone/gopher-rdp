package rdpdr

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// TestDriveIncompleteRequests cuts requests short at every length. Each cut
// must fail with the fixed fields of its reply and leave the file alone,
// even once it is closed. The complete request must then work.
func TestDriveIncompleteRequests(t *testing.T) {
	for _, tt := range []struct {
		name    string
		major   uint32
		payload []byte
		failed  []byte // the reply's fields after a failure
		path    string // where the file is after the complete request
		content string
	}{
		{"read", IrpRead, readReq(1, 0), le32(0), "file.txt", "hello"},
		{"write", IrpWrite, writeReq(3, []byte("AB")), make([]byte, 5), "file.txt", "helAB"},
		{"query", IrpQueryInfo, infoReq(FileStandardInformation, nil), le32(0), "file.txt", "hello"},
		{"volume query", IrpQueryVolume, infoReq(FileFsSizeInformation, nil), le32(0), "file.txt", "hello"},
		{"end of file", IrpSetInfo, infoReq(FileEndOfFileInformation, le64(2)), le32(8), "file.txt", "he"},
		{"allocation", IrpSetInfo, infoReq(FileAllocationInformation, le64(0)), le32(8), "file.txt", ""},
		{"basic", IrpSetInfo, infoReq(FileBasicInformation, make([]byte, 36)), le32(36), "file.txt", "hello"},
		{"delete", IrpSetInfo, infoReq(FileDispositionInformation, []byte{1}), le32(1), "file.txt", "-"},
		{"delete without data", IrpSetInfo, infoReq(FileDispositionInformation, nil), le32(0), "file.txt", "-"},
		{"rename", IrpSetInfo, infoReq(FileRenameInformation, renameReq(false, `\new`)), le32(16), "new", "hello"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dh := newDriveHarness(t, false)
			id := dh.open("file.txt", 0)
			for n := range tt.payload {
				want := tt.failed
				if n < 8 { // the request's Length did not arrive
					want = make([]byte, len(want))
				}
				if status, out := dh.irp(tt.major, 0, id, tt.payload[:n]); status != StatusInvalidParameter || !bytes.Equal(out, want) {
					t.Errorf("%d of %d bytes: status %#x, output %x; want %x", n, len(tt.payload), status, out, want)
				}
			}
			dh.closeFile(id)
			checkShare(t, dh.root, "file.txt", "hello")
			id = dh.open("file.txt", 0)
			if status, out := dh.irp(tt.major, 0, id, tt.payload); status != StatusSuccess {
				t.Errorf("complete request: status %#x, output %x", status, out)
			}
			dh.closeFile(id)
			checkShare(t, dh.root, tt.path, tt.content)
		})
	}
}

// TestDriveSetDeclaredLength checks that a set information request's Length,
// not the data that arrived, decides what its buffer holds.
func TestDriveSetDeclaredLength(t *testing.T) {
	surplus := []byte{0, 0xAA, 0xBB}
	for _, tt := range []struct {
		name    string
		class   uint32
		length  uint32
		data    []byte
		status  uint32
		path    string
		content string
	}{
		{"end of file with surplus", FileEndOfFileInformation, 8, append(le64(2), surplus...), StatusSuccess, "file.txt", "he"},
		{"end of file declared short", FileEndOfFileInformation, 7, le64(2), StatusInvalidParameter, "file.txt", "hello"},
		{"allocation with surplus", FileAllocationInformation, 8, append(le64(0), surplus...), StatusSuccess, "file.txt", ""},
		{"allocation declared short", FileAllocationInformation, 7, le64(0), StatusInvalidParameter, "file.txt", "hello"},
		{"basic with surplus", FileBasicInformation, 36, make([]byte, 40), StatusSuccess, "file.txt", "hello"},
		{"basic declared short", FileBasicInformation, 35, make([]byte, 36), StatusInvalidParameter, "file.txt", "hello"},
		{"delete with surplus", FileDispositionInformation, 1, append([]byte{1}, surplus...), StatusSuccess, "file.txt", "-"},
		{"keep with surplus", FileDispositionInformation, 1, surplus, StatusSuccess, "file.txt", "hello"},
		{"delete declared empty", FileDispositionInformation, 0, surplus, StatusSuccess, "file.txt", "-"},
		{"rename with surplus", FileRenameInformation, 16, append(renameReq(false, `\new`), surplus...), StatusSuccess, "new", "hello"},
		{"rename declared short", FileRenameInformation, 15, renameReq(false, `\new`), StatusInvalidParameter, "file.txt", "hello"},
		{"nothing declared", FileEndOfFileInformation, 0, le64(2), StatusInvalidParameter, "file.txt", "hello"},
		{"largest length", FileEndOfFileInformation, 1<<32 - 1, le64(2), StatusInvalidParameter, "file.txt", "hello"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dh := newDriveHarness(t, false)
			id := dh.open("file.txt", 0)
			req := infoReq(tt.class, tt.data)
			binary.LittleEndian.PutUint32(req[4:], tt.length)
			if status, out := dh.irp(IrpSetInfo, 0, id, req); status != tt.status || !bytes.Equal(out, le32(tt.length)) {
				t.Errorf("status %#x, output %x; want %#x, %x", status, out, tt.status, le32(tt.length))
			}
			dh.closeFile(id)
			checkShare(t, dh.root, tt.path, tt.content)
		})
	}
}
