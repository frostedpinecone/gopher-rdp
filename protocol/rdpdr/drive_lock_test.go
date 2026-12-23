package rdpdr

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// lockReq builds a DR_DRIVE_LOCK_REQ (MS-RDPEFS 2.2.3.3.12) with the F bit
// as Windows 11 sends it: set when the request is to fail at once.
func lockReq(operation uint32, wait bool, ranges ...byteRange) []byte {
	flags := uint32(1)
	if wait {
		flags = 0
	}
	req := slices.Concat(le32(operation), le32(flags), le32(uint32(len(ranges))), make([]byte, 20))
	for _, r := range ranges {
		req = append(append(req, le64(r.length)...), le64(r.offset)...)
	}
	return req
}

// lock sends a lock request that does not wait and checks its status.
func (dh *driveHarness) lock(what string, id, operation, want uint32, ranges ...byteRange) {
	dh.t.Helper()
	if status, out := dh.irp(IrpLockControl, 0, id, lockReq(operation, false, ranges...)); status != want || len(out) != lengthAndPadding {
		dh.t.Errorf("%s: status %#x, output %x; want %#x", what, status, out, want)
	}
}

// lockReply is the completion of one request.
type lockReply struct{ completion, status uint32 }

// send sends a request with its own completion ID and checks which requests
// are answered, in order.
func (dh *driveHarness) send(what string, completion, major, id uint32, payload []byte, want ...lockReply) {
	dh.t.Helper()
	dh.sent = nil
	dh.d.HandleIRP(dh.h, &IORequest{DeviceID: testDriveID, FileID: id, CompletionID: completion, MajorFn: major, Payload: payload})
	got := make([]lockReply, 0, len(dh.sent))
	for _, msg := range dh.sent {
		if len(msg) != 16+lengthAndPadding || binary.LittleEndian.Uint32(msg[4:]) != testDriveID {
			dh.t.Fatalf("%s: sent %x", what, msg)
		}
		got = append(got, lockReply{binary.LittleEndian.Uint32(msg[8:]), binary.LittleEndian.Uint32(msg[12:])})
	}
	if !slices.Equal(got, want) {
		dh.t.Errorf("%s: answered %x, want %x", what, got, want)
	}
}

// TestDriveLockConflicts locks a range through one handle and checks which
// second locks are refused through another handle and through the same one.
func TestDriveLockConflicts(t *testing.T) {
	const s, x = lockShared, lockExclusive
	const last = math.MaxUint64
	for _, tt := range []struct {
		name          string
		first, second uint32
		held, asked   byteRange
		other, same   bool // refused for another handle and for the same one
	}{
		{"exclusive twice", x, x, byteRange{2, 10}, byteRange{2, 10}, true, true},
		{"shared twice", s, s, byteRange{2, 10}, byteRange{2, 10}, false, false},
		{"exclusive over shared", s, x, byteRange{2, 10}, byteRange{2, 10}, true, true},
		{"shared over exclusive", x, s, byteRange{2, 10}, byteRange{2, 10}, true, false},
		{"last byte", x, x, byteRange{2, 10}, byteRange{5, 11}, true, true},
		{"first byte", x, x, byteRange{2, 10}, byteRange{1, 10}, true, true},
		{"just after", x, x, byteRange{2, 10}, byteRange{5, 12}, false, false},
		{"just before", x, x, byteRange{2, 10}, byteRange{10, 0}, false, false},
		{"whole file", x, x, byteRange{2, 10}, byteRange{last, 0}, true, true},
		{"past the end of the file", x, x, byteRange{1, last}, byteRange{1, last}, true, true},
		{"empty range inside", x, x, byteRange{4, 10}, byteRange{0, 12}, true, true},
		{"empty range at the start", x, x, byteRange{4, 10}, byteRange{0, 10}, false, false},
		{"empty range at offset 0", x, x, byteRange{0, 0}, byteRange{last, 0}, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			status := map[bool]uint32{true: StatusLockNotGranted, false: StatusSuccess}
			dh := newDriveHarness(t, false)
			a, b, sub := dh.open("file.txt", 0), dh.open("file.txt", 0), dh.open("sub/inner.txt", 0)
			dh.lock("first lock", a, tt.first, StatusSuccess, tt.held)
			dh.lock("another file", sub, tt.second, StatusSuccess, tt.asked)
			dh.lock("another handle", b, tt.second, status[tt.other], tt.asked)
			if !tt.other {
				dh.lock("unlock of the other handle", b, unlockOne, StatusSuccess, tt.asked)
			}
			dh.lock("same handle", a, tt.second, status[tt.same], tt.asked)
		})
	}
}

// TestDriveLockRequests checks the requests a drive refuses whatever is
// locked, and that they lock nothing.
func TestDriveLockRequests(t *testing.T) {
	dh := newDriveHarness(t, false)
	id, dir := dh.open("file.txt", 0), dh.open("sub", FileDirectoryFile)
	one := byteRange{length: 1}
	cut := lockReq(lockExclusive, false, one, byteRange{1, 1})
	many := slices.Repeat([]byteRange{{}}, maxLocks+1)
	for _, tt := range []struct {
		name    string
		id      uint32
		payload []byte
		want    uint32
	}{
		{"operation 1", id, lockReq(1, false, one), StatusInvalidParameter},
		{"operation 6", id, lockReq(6, false, one), StatusInvalidParameter},
		{"no ranges", id, lockReq(lockExclusive, false), StatusInvalidParameter},
		{"short header", id, make([]byte, 31), StatusInvalidParameter},
		{"missing range", id, cut[:len(cut)-1], StatusInvalidParameter},
		{"range past the last offset", id, lockReq(lockExclusive, false, one, byteRange{2, math.MaxUint64}), StatusInvalidLockRange},
		{"unlock past the last offset", id, lockReq(unlockOne, false, byteRange{2, math.MaxUint64}), StatusInvalidLockRange},
		{"unknown file", 99, lockReq(lockExclusive, false, one), StatusNoSuchFile},
		{"directory", dir, lockReq(lockExclusive, false, one), StatusInvalidParameter},
		{"unlock of a free range", id, lockReq(unlockOne, false, one), StatusRangeNotLocked},
		{"too many ranges", id, lockReq(lockExclusive, false, many...), StatusInsufficientResources},
		{"unlock of too many ranges", id, lockReq(unlockMultiple, false, many...), StatusInsufficientResources},
	} {
		if status, out := dh.irp(IrpLockControl, 0, tt.id, tt.payload); status != tt.want || len(out) != lengthAndPadding {
			t.Errorf("%s: status %#x, output %x; want %#x", tt.name, status, out, tt.want)
		}
	}
	dh.lock("lock after the refused ones", dh.open("file.txt", 0), lockExclusive, StatusSuccess, byteRange{length: 10})
}

// TestDriveUnlock checks that only the handle that locked a range can
// unlock it, with the same range, and that a request for several ranges
// locks all or none.
func TestDriveUnlock(t *testing.T) {
	dh := newDriveHarness(t, false)
	a, b := dh.open("file.txt", 0), dh.open("file.txt", 0)
	low, high := byteRange{2, 0}, byteRange{2, 4}
	dh.lock("lock", a, lockExclusive, StatusSuccess, low)
	dh.lock("unlock by another handle", b, unlockOne, StatusRangeNotLocked, low)
	dh.lock("unlock of a part", a, unlockOne, StatusRangeNotLocked, byteRange{1, 0})
	dh.lock("two ranges, one taken", b, lockExclusive, StatusLockNotGranted, high, low)
	dh.lock("range of the refused request", a, lockExclusive, StatusSuccess, high)
	dh.lock("unlock of both", a, unlockMultiple, StatusSuccess, low, high)
	dh.lock("two free ranges", b, lockExclusive, StatusSuccess, high, low)
	dh.lock("unlock with a free range", b, unlockMultiple, StatusRangeNotLocked, byteRange{1, 9}, low)
	dh.lock("the range it did release", a, lockExclusive, StatusSuccess, low)
	// The exclusive lock goes before the shared one on the same range.
	dh.lock("shared lock of the same handle", a, lockShared, StatusSuccess, low)
	dh.lock("first unlock", a, unlockOne, StatusSuccess, low)
	dh.lock("shared lock beside the one left", b, lockShared, StatusSuccess, low)
	dh.lock("exclusive lock beside the one left", b, lockExclusive, StatusLockNotGranted, low)
}

// TestDriveLockIdentity checks that a lock guards the file under any name
// and not another file that took its name, and ends when its handle closes.
func TestDriveLockIdentity(t *testing.T) {
	dh := newDriveHarness(t, false)
	all := byteRange{length: 100}
	a := dh.open("file.txt", 0)
	dh.lock("lock", a, lockExclusive, StatusSuccess, all)
	if status := dh.setInfo(a, FileRenameInformation, renameReq(false, "renamed.txt")); status != StatusSuccess {
		t.Fatalf("rename: status %#x", status)
	}
	dh.localSave("file.txt", "new")
	dh.lock("new file", dh.open("file.txt", 0), lockExclusive, StatusSuccess, all)
	b := dh.open("renamed.txt", 0)
	dh.lock("renamed file", b, lockExclusive, StatusLockNotGranted, all)
	if err := os.Link(filepath.Join(dh.root, "renamed.txt"), filepath.Join(dh.root, "link.txt")); err != nil {
		t.Logf("no hard links here: %v", err)
	} else {
		dh.lock("other name", dh.open("link.txt", 0), lockExclusive, StatusLockNotGranted, all)
	}
	dh.closeFile(a)
	dh.lock("after the close", b, lockExclusive, StatusSuccess, all)
}

// TestDriveLockWaits checks that a request without the F bit is answered once
// its range is free: oldest first, as far as they fit, after an unlock or a
// close. Closing its own file cancels it.
func TestDriveLockWaits(t *testing.T) {
	dh := newDriveHarness(t, false)
	a, b, c := dh.open("file.txt", 0), dh.open("file.txt", 0), dh.open("file.txt", 0)
	r := byteRange{length: 4}
	dh.send("lock", 1, IrpLockControl, a, lockReq(lockExclusive, true, r), lockReply{1, StatusSuccess})
	dh.send("exclusive wait", 2, IrpLockControl, b, lockReq(lockExclusive, true, r))
	dh.send("shared waits", 3, IrpLockControl, c, lockReq(lockShared, true, r))
	dh.send("second shared wait", 4, IrpLockControl, c, lockReq(lockShared, true, r))
	dh.send("write meanwhile", 5, IrpWrite, b, writeReq(0, []byte("J")), lockReply{5, StatusSuccess})
	dh.send("unlock", 6, IrpLockControl, a, lockReq(unlockOne, false, r), lockReply{6, StatusSuccess}, lockReply{2, StatusSuccess})
	dh.send("wait of the first handle", 7, IrpLockControl, a, lockReq(lockExclusive, true, r))
	dh.send("close of the owner", 8, IrpClose, b, make([]byte, 32), lockReply{3, StatusSuccess}, lockReply{4, StatusSuccess}, lockReply{8, StatusSuccess})
	dh.send("close of a waiting handle", 9, IrpClose, a, make([]byte, 32), lockReply{7, StatusCancelled}, lockReply{9, StatusSuccess})
	dh.send("close of the last one", 10, IrpClose, c, make([]byte, 32), lockReply{10, StatusSuccess})

	d := dh.open("file.txt", 0)
	dh.send("ranges that overlap each other", 11, IrpLockControl, d, lockReq(lockExclusive, true, r, byteRange{1, 3}), lockReply{11, StatusLockNotGranted})
	dh.send("lock after all closed", 12, IrpLockControl, d, lockReq(lockExclusive, false, r), lockReply{12, StatusSuccess})
	dh.send("wait at the end of the session", 13, IrpLockControl, dh.open("file.txt", 0), lockReq(lockExclusive, true, r))
	dh.sent = nil
	dh.h.Close()
	if len(dh.d.locks)+len(dh.d.lockWaits)+len(dh.sent) != 0 {
		t.Errorf("after the session: %d locks, %d waiting, sent %x", len(dh.d.locks), len(dh.d.lockWaits), dh.sent)
	}
}

// TestDriveLockLimits checks that a drive refuses locks past its limits,
// counting the ranges waited for, and takes one again after an unlock.
func TestDriveLockLimits(t *testing.T) {
	dh := newDriveHarness(t, false)
	a, b := dh.open("file.txt", 0), dh.open("file.txt", 0)
	first := byteRange{length: 1}
	ranges := make([]byteRange, maxLocks-maxLockWaits-1)
	for i := range ranges {
		ranges[i] = byteRange{1, uint64(i)}
	}
	dh.lock("most of the locks", a, lockExclusive, StatusSuccess, ranges...)
	wait := lockReq(lockExclusive, true, first)
	for i := range uint32(maxLockWaits) {
		dh.send("wait", i, IrpLockControl, b, wait)
	}
	dh.send("wait past the limit", 1000, IrpLockControl, b, wait, lockReply{1000, StatusInsufficientResources})
	free := byteRange{1, math.MaxUint32}
	dh.lock("lock past the limit", a, lockExclusive, StatusInsufficientResources, free, byteRange{1, math.MaxUint32 + 1})
	dh.lock("last lock", a, lockExclusive, StatusSuccess, free)
	dh.lock("lock when all are taken", a, lockExclusive, StatusInsufficientResources, byteRange{1, math.MaxUint32 + 1})
	dh.lock("unlock", a, unlockOne, StatusSuccess, free)
	dh.lock("lock after an unlock", a, lockExclusive, StatusSuccess, free)
}
