//go:build linux

package rdpdr

import (
	"bytes"
	"math"
	"testing"
)

// TestPortFileID exercises both port types through the wire dispatcher.
// A failed second open leaves the first usable. After reopening, the
// first ID cannot consume input, send output, change state or close it.
func TestPortFileID(t *testing.T) {
	for _, kind := range portKinds {
		t.Run(kind.name, func(t *testing.T) {
			qh := newQueueHarness(t, kind.serial, "")
			qh.open()
			first := qh.fileID
			qh.expect("second open", qh.dispatch(IrpCreate, make([]byte, 32)), StatusSharingViolation, make([]byte, 5))
			qh.expect("original write", qh.dispatch(IrpWrite, writeReq(0, []byte("a"))), StatusSuccess, written(1))
			if got := qh.farEnd(1); string(got) != "a" {
				t.Fatalf("first open wrote %q", got)
			}
			qh.expect("original close", qh.dispatch(IrpClose, nil), StatusSuccess, make([]byte, 5))
			qh.open()
			current := qh.fileID
			if first == current {
				t.Errorf("reopen reused file ID %d", first)
			}
			if _, err := qh.master.WriteString("xy\n"); err != nil {
				t.Fatal(err)
			}
			// A parallel pseudo-terminal echoes input in canonical mode.
			if !kind.serial {
				if got := qh.farEnd(4); string(got) != "xy\r\n" {
					t.Fatalf("unexpected echo %q", got)
				}
			}
			qh.fileID = first
			qh.expect("stale read", qh.dispatch(IrpRead, readReq(1, 0)), StatusInvalidHandle, le32(0))
			qh.expect("stale write", qh.dispatch(IrpWrite, writeReq(0, []byte("b"))), StatusInvalidHandle, written(0))
			qh.expect("stale control", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialSetWaitMask, le32(1))), StatusInvalidHandle, le32(0))
			qh.fileID = 0
			qh.expect("zero ID", qh.dispatch(IrpWrite, writeReq(0, []byte("c"))), StatusInvalidHandle, written(0))
			qh.fileID = current
			qh.expect("current read", qh.dispatch(IrpRead, readReq(1, 0)), StatusSuccess, readBytes("x"))
			qh.expect("current control", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialGetWaitMask, nil)), StatusSuccess, queryReply(kind.serial))
			qh.fileID = first
			qh.expect("stale close", qh.dispatch(IrpClose, nil), StatusInvalidHandle, make([]byte, 5))
			qh.fileID = current
			qh.checkCurrentWrite()
		})
	}
}

// checkCurrentWrite checks both the status after a stale close and the
// actual next byte, which would expose a rejected write that still ran.
func (qh *queueHarness) checkCurrentWrite() {
	qh.t.Helper()
	status, out := qh.await(qh.dispatch(IrpWrite, writeReq(0, []byte("!"))))
	if status != StatusSuccess || !bytes.Equal(out, written(1)) {
		qh.t.Fatalf("current write: status %#x, output %x", status, out)
	}
	if got := qh.farEnd(1); string(got) != "!" {
		qh.t.Errorf("current write: got %q, want marker", got)
	}
}

// TestPortForeignID makes sure two ports sharing a handler cannot use
// one another's IDs, even on their first open.
func TestPortForeignID(t *testing.T) {
	qh := newQueueHarness(t, true, "")
	qh.open()
	serialID := qh.fileID
	master, name := openPTY(t)
	qh.h.AddParallel(testParallelID, "LPT1", name)
	qh.devID, qh.master = testParallelID, master
	qh.open()
	parallelID := qh.fileID
	if serialID == parallelID {
		t.Errorf("both ports returned file ID %d", serialID)
	}
	qh.fileID = serialID
	qh.expect("foreign write", qh.dispatch(IrpWrite, writeReq(0, []byte("x"))), StatusInvalidHandle, written(0))
	qh.fileID = parallelID
	qh.checkCurrentWrite()
}

// TestPortFileIDLimit checks the last valid ID and the next open.
func TestPortFileIDLimit(t *testing.T) {
	qh := newQueueHarness(t, false, "")
	qh.h.portIDs.Store(math.MaxUint32 - 1)
	qh.open()
	if qh.fileID != math.MaxUint32 {
		t.Fatalf("last file ID = %d, want %d", qh.fileID, uint32(math.MaxUint32))
	}
	qh.expect("close", qh.dispatch(IrpClose, nil), StatusSuccess, make([]byte, 5))
	qh.expect("exhausted", qh.dispatch(IrpCreate, make([]byte, 32)), StatusTooManyOpenedFiles, make([]byte, 5))
}
