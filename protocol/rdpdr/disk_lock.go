package rdpdr

import (
	"context"
	"encoding/binary"
	"log/slog"
	"os"
	"slices"
)

// Operations of a lock request (MS-RDPEFS 2.2.3.3.12).
const (
	lockShared     uint32 = 2 // RDP_LOWIO_OP_SHAREDLOCK
	lockExclusive  uint32 = 3 // RDP_LOWIO_OP_EXCLUSIVELOCK
	unlockOne      uint32 = 4 // RDP_LOWIO_OP_UNLOCK
	unlockMultiple uint32 = 5 // RDP_LOWIO_OP_UNLOCK_MULTIPLE
)

// Limits on what a server can make a drive remember.
const (
	// maxLocks is how many ranges can be locked or waited for.
	maxLocks = 10000
	// maxLockWaits is how many lock requests can wait.
	maxLockWaits = 256
)

// byteRange is an RDP_LOCK_INFO (MS-RDPEFS 2.2.1.6).
type byteRange struct {
	length, offset uint64
}

// overlaps reports whether two ranges share a byte, or an empty one lies
// inside the other. An empty range at offset 0 overlaps nothing (MS-FSA
// 2.1.4.10).
func (r byteRange) overlaps(other byteRange) bool {
	if r == (byteRange{}) || other == (byteRange{}) {
		return false
	}
	// An empty range at offset 0 is gone, so neither sum passes below 0.
	return r.offset <= other.offset+other.length-1 && r.offset+r.length-1 >= other.offset
}

// byteLock is a locked range of a file.
type byteLock struct {
	byteRange
	owner     *openFile
	exclusive bool
}

// lockRequest is a DR_DRIVE_LOCK_REQ, and also a lock request that waits.
type lockRequest struct {
	h          *Handler
	completion uint32
	owner      *openFile
	operation  uint32
	failNow    bool // fail instead of waiting for the ranges
	ranges     []byteRange
}

// parseLock reads a DR_DRIVE_LOCK_REQ after its DeviceIoRequest header:
// Operation(4), the F bit in 4 bytes, NumLocks(4), 20 bytes of padding and
// the RDP_LOCK_INFO structures. Windows 11 sets the F bit when the program
// wants the lock to fail at once and clears it when the program waits; the
// document says the opposite. For a request that is malformed, or whose
// ranges pass the largest offset, parseLock returns the status to answer.
func parseLock(p []byte) (lockRequest, uint32) {
	const header, size = 32, 16
	if len(p) < header {
		return lockRequest{}, StatusInvalidParameter
	}
	le := binary.LittleEndian
	lr := lockRequest{operation: le.Uint32(p[0:4]), failNow: le.Uint32(p[4:8])&1 != 0}
	count := int64(le.Uint32(p[8:12]))
	if lr.operation < lockShared || lr.operation > unlockMultiple || count == 0 || count > int64(len(p)-header)/size {
		return lockRequest{}, StatusInvalidParameter
	}
	if count > maxLocks {
		return lockRequest{}, StatusInsufficientResources
	}
	lr.ranges = make([]byteRange, count)
	for i := range lr.ranges {
		info := p[header+size*i:]
		r := byteRange{length: le.Uint64(info[0:8]), offset: le.Uint64(info[8:16])}
		if r.length != 0 && r.offset+r.length-1 < r.offset {
			return lockRequest{}, StatusInvalidLockRange
		}
		lr.ranges[i] = r
	}
	return lr, StatusSuccess
}

// handleLock processes IRP_MJ_LOCK_CONTROL (MS-FSA 2.1.5.8 and 2.1.5.9).
// Locks bind the opens of this drive that ask for them: reads and writes are
// not checked, since the server can write a file's cached data through
// another handle than the one with the lock. DR_DRIVE_LOCK_RSP is 5 bytes
// of padding (MS-RDPEFS 2.2.3.4.12).
func (d *DiskDevice) handleLock(h *Handler, req *IORequest) {
	lr, status := parseLock(req.Payload)
	if status != StatusSuccess {
		replyZeroed(h, req, status, lengthAndPadding)
		return
	}
	of, ok := d.file(req.FileID)
	if !ok {
		replyZeroed(h, req, StatusNoSuchFile, lengthAndPadding)
		return
	}
	d.log.LogAttrs(context.Background(), slog.LevelDebug, "Lock",
		slog.String("path", of.path),
		slog.Int("operation", int(lr.operation)),
		slog.Bool("failNow", lr.failNow),
		slog.Int("ranges", len(lr.ranges)),
		slog.Uint64("offset", lr.ranges[0].offset),
		slog.Uint64("length", lr.ranges[0].length))
	if of.id.IsDir() {
		replyZeroed(h, req, StatusInvalidParameter, lengthAndPadding)
		return
	}
	lr.h, lr.completion, lr.owner = h, req.CompletionID, of
	if lr.operation == unlockOne || lr.operation == unlockMultiple {
		replyZeroed(h, req, d.unlock(&lr), lengthAndPadding)
		d.grantWaiting()
		return
	}
	if status, waiting := d.lock(&lr); !waiting {
		replyZeroed(h, req, status, lengthAndPadding)
	}
}

// lock locks all of the request's ranges or none. When one conflicts and
// the request may wait, it joins the waiting ones and lock returns true:
// grantWaiting or releaseLocks answers it.
func (d *DiskDevice) lock(lr *lockRequest) (status uint32, waiting bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	held := len(d.locks)
	for i := range d.lockWaits {
		held += len(d.lockWaits[i].ranges)
	}
	switch {
	case held+len(lr.ranges) > maxLocks:
		return StatusInsufficientResources, false
	case d.tryLock(lr):
		return StatusSuccess, false
	case lr.failNow || lr.conflictsWithItself():
		return StatusLockNotGranted, false
	case len(d.lockWaits) >= maxLockWaits:
		return StatusInsufficientResources, false
	}
	d.lockWaits = append(d.lockWaits, *lr)
	return StatusSuccess, true
}

// conflictsWithItself reports whether two of the request's own ranges
// conflict, so that waiting would never end.
func (lr *lockRequest) conflictsWithItself() bool {
	if lr.operation != lockExclusive {
		return false
	}
	for i, r := range lr.ranges {
		if slices.ContainsFunc(lr.ranges[:i], r.overlaps) {
			return true
		}
	}
	return false
}

// tryLock locks all of the request's ranges, or none when one conflicts.
// Caller holds d.mu.
func (d *DiskDevice) tryLock(lr *lockRequest) bool {
	before := len(d.locks)
	for _, r := range lr.ranges {
		l := byteLock{byteRange: r, owner: lr.owner, exclusive: lr.operation == lockExclusive}
		if slices.ContainsFunc(d.locks, l.conflicts) {
			clear(d.locks[before:])
			d.locks = d.locks[:before]
			return false
		}
		d.locks = append(d.locks, l)
	}
	return true
}

// conflicts reports whether the new lock l cannot be granted beside held:
// both cover a byte of the same file and one is exclusive. Only a shared
// lock may overlap an exclusive one of its own handle.
func (l byteLock) conflicts(held byteLock) bool {
	if !l.overlaps(held.byteRange) || !l.exclusive && (!held.exclusive || l.owner == held.owner) {
		return false
	}
	return l.owner == held.owner || os.SameFile(l.owner.id, held.owner.id)
}

// unlock releases the request's ranges, each of which must be one its
// handle has locked. An exclusive lock goes before a shared one on the same
// range.
func (d *DiskDevice) unlock(lr *lockRequest) uint32 {
	d.mu.Lock()
	defer d.mu.Unlock()
	status := StatusSuccess
	for _, r := range lr.ranges {
		i := slices.Index(d.locks, byteLock{byteRange: r, owner: lr.owner, exclusive: true})
		if i < 0 {
			i = slices.Index(d.locks, byteLock{byteRange: r, owner: lr.owner})
		}
		if i < 0 {
			status = StatusRangeNotLocked
			continue
		}
		d.locks = slices.Delete(d.locks, i, i+1)
	}
	return status
}

// releaseLocks releases the locks of a file that closes and answers its
// waiting requests with STATUS_CANCELLED.
func (d *DiskDevice) releaseLocks(of *openFile) {
	d.mu.Lock()
	d.locks = slices.DeleteFunc(d.locks, func(l byteLock) bool { return l.owner == of })
	var cancelled []lockRequest
	d.lockWaits = slices.DeleteFunc(d.lockWaits, func(lr lockRequest) bool {
		if lr.owner == of {
			cancelled = append(cancelled, lr)
		}
		return lr.owner == of
	})
	d.mu.Unlock()
	d.answerLocks(cancelled, StatusCancelled)
	d.grantWaiting()
}

// grantWaiting grants the waiting requests that no longer conflict, oldest
// first, and answers them.
func (d *DiskDevice) grantWaiting() {
	d.mu.Lock()
	var granted []lockRequest
	d.lockWaits = slices.DeleteFunc(d.lockWaits, func(lr lockRequest) bool {
		ok := d.tryLock(&lr)
		if ok {
			granted = append(granted, lr)
		}
		return ok
	})
	d.mu.Unlock()
	d.answerLocks(granted, StatusSuccess)
}

// answerLocks answers requests that waited.
func (d *DiskDevice) answerLocks(requests []lockRequest, status uint32) {
	for _, lr := range requests {
		replyZeroed(lr.h, &IORequest{DeviceID: d.id, CompletionID: lr.completion}, status, lengthAndPadding)
	}
}
