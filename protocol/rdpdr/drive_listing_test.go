package rdpdr

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"testing"
)

// queryName checks the status and the entire FileNamesInformation reply.
func (dh *driveHarness) queryName(id uint32, initial bool, pattern string, want uint32, name string) {
	dh.t.Helper()
	got, out := dh.irp(IrpDirControl, IrpMnQueryDir, id, dirReq(FileNamesInformation, initial, pattern))
	expected := make([]byte, 5)
	if want == StatusSuccess {
		encoded := encodeUTF16LE(name)
		expected = make([]byte, 16+len(encoded))
		binary.LittleEndian.PutUint32(expected, uint32(12+len(encoded)))
		binary.LittleEndian.PutUint32(expected[12:], uint32(len(encoded)))
		copy(expected[16:], encoded)
	}
	if got != want || !bytes.Equal(out, expected) {
		dh.t.Fatalf("directory %d, initial %t, pattern %q: status %#x, reply %x, want %#x %q", id, initial, pattern, got, out, want, name)
	}
}

// TestDriveListingRelease checks a restart with a narrower filter, then
// closes a handle with unread results.
func TestDriveListingRelease(t *testing.T) {
	dh := newDriveHarness(t, true)
	id := dh.open("", FileDirectoryFile)
	of, ok := dh.d.file(id)
	if !ok {
		t.Fatal("missing directory handle")
	}
	dh.queryName(id, true, "*", StatusSuccess, ".")
	if len(of.dirEntries) == 0 {
		t.Fatal("no pending names after first result")
	}
	dh.queryName(id, true, "file.txt", StatusSuccess, "file.txt")
	if of.dirEntries != nil || dh.d.listingRoom != maxListingBytes {
		t.Errorf("last result kept %d names, %d bytes free", len(of.dirEntries), dh.d.listingRoom)
	}
	dh.queryName(id, false, "", StatusNoMoreFiles, "")
	if of.dirEntries != nil {
		t.Errorf("exhausted search retains capacity for %d names", cap(of.dirEntries))
	}
	dh.queryName(id, true, "*", StatusSuccess, ".")
	dh.closeFile(id)
	if of.dirEntries != nil || dh.d.listingRoom != maxListingBytes {
		t.Errorf("closed handle kept %d names, %d bytes free", len(of.dirEntries), dh.d.listingRoom)
	}
}

// TestDriveListingBudget fits two independent searches exactly. Restarting
// one must free its space without changing the other one's next result.
func TestDriveListingBudget(t *testing.T) {
	dh := newDriveHarness(t, true)
	a, b := dh.open("", FileDirectoryFile), dh.open("", FileDirectoryFile)
	// "empty" and "file.txt" occupy two slots plus 13 name bytes.
	const cost = 2*16 + 13
	dh.d.listingRoom = 2*cost - 1
	dh.queryName(a, true, "*e*", StatusSuccess, "empty")
	dh.queryName(b, true, "*e*", StatusInsufficientResources, "")
	dh.queryName(b, false, "", StatusNoMoreFiles, "")
	if dh.d.listingRoom != cost-1 {
		t.Fatalf("after refusal: %d bytes free, want %d", dh.d.listingRoom, cost-1)
	}
	dh.d.listingRoom++
	dh.queryName(b, true, "*e*", StatusSuccess, "empty")
	dh.queryName(b, true, "*e*", StatusSuccess, "empty")
	if dh.d.listingRoom != 0 {
		t.Fatalf("two searches left %d bytes free", dh.d.listingRoom)
	}
	dh.queryName(b, true, "*", StatusInsufficientResources, "")
	dh.queryName(b, false, "", StatusNoMoreFiles, "")
	dh.queryName(a, false, "", StatusSuccess, "file.txt")
	dh.queryName(a, false, "", StatusNoMoreFiles, "")
	if dh.d.listingRoom != 2*cost {
		t.Fatalf("after exhaustion: %d bytes free, want %d", dh.d.listingRoom, 2*cost)
	}
}

// TestDriveListingBatches checks that an over-budget search stops reading
// early, then requests every name across several batches in sorted order.
func TestDriveListingBatches(t *testing.T) {
	dh := newDriveHarness(t, true)
	const count = 257
	for i := range count {
		dh.localSave(fmt.Sprintf("empty/item-%03d", count-1-i), "")
	}
	f, err := dh.d.root.Open("empty")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if names, size, err := readListing(f, "*", 64); !errors.Is(err, errListingLimit) || names != nil || size != 0 {
		t.Fatalf("over budget: %d names, size %d, error %v", len(names), size, err)
	}
	if more, err := f.Readdirnames(1); err != nil || len(more) != 1 {
		t.Fatalf("over-budget search consumed the whole directory: %v, %v", more, err)
	}
	id := dh.open("empty", FileDirectoryFile)
	for i := range count {
		dh.queryName(id, i == 0, "ITEM-*", StatusSuccess, fmt.Sprintf("item-%03d", i))
	}
	dh.queryName(id, false, "", StatusNoMoreFiles, "")
}

// TestDriveListingContinuation ignores the unused PathLength and resumes
// the original search even when the path is absent.
func TestDriveListingContinuation(t *testing.T) {
	dh := newDriveHarness(t, true)
	id := dh.open("", FileDirectoryFile)
	dh.queryName(id, true, "*e*", StatusSuccess, "empty")
	req := dirReq(FileNamesInformation, false, "")
	binary.LittleEndian.PutUint32(req[5:], math.MaxUint32)
	got, out := dh.irp(IrpDirControl, IrpMnQueryDir, id, req)
	if got != StatusSuccess || len(out) < 16 || decodeUTF16LE(out[16:]) != "file.txt" {
		t.Fatalf("continuation: status %#x, reply %x", got, out)
	}
	dh.queryName(id, false, "", StatusNoMoreFiles, "")
}
