//go:build linux

package rdpdr

import (
	"bytes"
	"slices"
	"testing"
	"time"
)

// purge sends a SERIAL_PURGE, which must succeed.
func (qh *queueHarness) purge(flags uint32) {
	qh.t.Helper()
	qh.expect("purge", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialPurge, le32(flags))), StatusSuccess, le32(0))
}

// setTimeouts sets the port's SERIAL_TIMEOUTS.
func (qh *queueHarness) setTimeouts(fields ...uint32) {
	qh.t.Helper()
	input := make([]byte, 0, 4*len(fields))
	for _, f := range fields {
		input = append(input, le32(f)...)
	}
	qh.expect("set timeouts", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialSetTimeouts, input)), StatusSuccess, le32(0))
}

// waitInQueue waits up to 5 seconds until the port reports n received
// bytes waiting.
func (qh *queueHarness) waitInQueue(n uint32) {
	qh.t.Helper()
	var got uint32
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		_, out := qh.await(qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialGetCommStatus, nil)))
		if got = le32Value(out[12:]); got == n {
			return
		}
	}
	qh.t.Fatalf("%d received bytes waiting, want %d", got, n)
}

// arriveAB sends "ab" from the far end and waits until it is queued.
func (qh *queueHarness) arriveAB() {
	qh.t.Helper()
	if _, err := qh.master.WriteString("ab"); err != nil {
		qh.t.Fatal(err)
	}
	qh.waitInQueue(2)
}

// readBytes is the output of a DR_READ_RSP that returns data.
func readBytes(data string) []byte { return append(le32(uint32(len(data))), data...) }

// newSerialQueue opens a serial port whose reads wait until they are full.
func newSerialQueue(t *testing.T) *queueHarness {
	t.Helper()
	qh := newQueueHarness(t, true, "")
	qh.open()
	qh.setTimeouts(0, 0, 0, 0, 0)
	return qh
}

// TestSerialAbortKeepsInput checks each purge flag against two received
// bytes: only a receive clear discards them.
func TestSerialAbortKeepsInput(t *testing.T) {
	for _, flags := range []uint32{serialPurgeRxAbort, serialPurgeTxAbort, serialPurgeTxClear, serialPurgeRxAbort | serialPurgeTxAbort | serialPurgeTxClear} {
		qh := newSerialQueue(t)
		qh.arriveAB()
		qh.purge(flags)
		qh.waitInQueue(2)
		qh.expect("read after the purge", qh.dispatch(IrpRead, readReq(2, 0)), StatusSuccess, readBytes("ab"))
	}
	for _, flags := range []uint32{serialPurgeRxClear, serialPurgeRxClear | serialPurgeRxAbort} {
		qh := newSerialQueue(t)
		qh.arriveAB()
		qh.purge(flags)
		read := qh.dispatch(IrpRead, readReq(1, 0))
		qh.waitInQueue(0)
		if _, err := qh.master.WriteString("c"); err != nil {
			t.Fatal(err)
		}
		qh.expect("read after a clear", read, StatusSuccess, readBytes("c"))
	}
}

// TestSerialAbortEndsReads aborts the reads waiting for input. Each is
// answered with STATUS_CANCELLED, and the next byte goes to the read sent
// right after the abort. It repeats, since that read once could keep the
// aborted one waiting.
func TestSerialAbortEndsReads(t *testing.T) {
	qh := newSerialQueue(t)
	for range 50 {
		old := []uint32{qh.dispatch(IrpRead, readReq(1, 0)), qh.dispatch(IrpRead, readReq(4, 0))}
		qh.purge(serialPurgeRxAbort)
		next := qh.dispatch(IrpRead, readReq(1, 0))
		if _, err := qh.master.WriteString("x"); err != nil {
			t.Fatal(err)
		}
		for _, id := range old {
			qh.expect("aborted read", id, StatusCancelled, le32(0))
		}
		qh.expect("read after the abort", next, StatusSuccess, readBytes("x"))
	}
}

// TestSerialAbortReturnsPartialInput aborts a read that has taken two of
// the four bytes it wants. They count as received again and the next read
// starts with them, in each way a read can wait, unless a clear drops them.
func TestSerialAbortReturnsPartialInput(t *testing.T) {
	const maximum = 1<<32 - 1
	for _, tt := range []struct {
		name     string
		purge    []uint32
		timeouts []uint32
		later    string
		length   uint32
		want     string
	}{
		{"full read", []uint32{serialPurgeRxAbort}, []uint32{0, 0, 0, 0, 0}, "cd", 4, "abcd"},
		{"short read", []uint32{serialPurgeRxAbort}, []uint32{0, 0, 0, 0, 0}, "", 1, "a"},
		{"immediate read", []uint32{serialPurgeRxAbort}, []uint32{maximum, 0, 0, 0, 0}, "", 4, "ab"},
		{"immediate read with more", []uint32{serialPurgeRxAbort}, []uint32{maximum, 0, 0, 0, 0}, "cd", 4, "abcd"},
		{"first byte read", []uint32{serialPurgeRxAbort}, []uint32{maximum, maximum, 60000, 0, 0}, "", 4, "ab"},
		{"abort and clear", []uint32{serialPurgeRxAbort | serialPurgeRxClear}, []uint32{0, 0, 0, 0, 0}, "cd", 2, "cd"},
		{"abort, then clear", []uint32{serialPurgeRxAbort, serialPurgeRxClear}, []uint32{0, 0, 0, 0, 0}, "cd", 2, "cd"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			qh := newSerialQueue(t)
			qh.arriveAB()
			partial := qh.dispatch(IrpRead, readReq(4, 0))
			qh.waitInQueue(0)
			waiting := qh.dispatch(IrpRead, readReq(1, 0)) // waits its turn
			left := uint32(2)
			for _, flags := range tt.purge {
				qh.purge(flags)
				if flags&serialPurgeRxClear != 0 {
					left = 0
				}
			}
			qh.expect("aborted read", partial, StatusCancelled, le32(0))
			qh.expect("aborted waiting read", waiting, StatusCancelled, le32(0))
			qh.waitInQueue(left)
			qh.setTimeouts(tt.timeouts...)
			if tt.later != "" {
				if _, err := qh.master.WriteString(tt.later); err != nil {
					t.Fatal(err)
				}
				qh.waitInQueue(left + uint32(len(tt.later)))
			}
			qh.expect("next read", qh.dispatch(IrpRead, readReq(tt.length, 0)), StatusSuccess, readBytes(tt.want))
			qh.waitInQueue(left + uint32(len(tt.later)-len(tt.want)))
		})
	}
}

// TestSerialAbortBeforeStart aborts a read and a write that have the port's
// handle but do not wait yet. Neither may set its deadline again, which
// would undo the abort, and the requests after them may.
func TestSerialAbortBeforeStart(t *testing.T) {
	qh := newSerialQueue(t)
	dev, ok := qh.h.devices[qh.devID].(*SerialDevice)
	if !ok {
		t.Fatal("the device is not a SerialDevice")
	}
	check := func(when string, ph portHandle, read, write uint32) {
		t.Helper()
		if got := dev.startRead(ph, time.Time{}); got != read {
			t.Errorf("read %s: status %#x, want %#x", when, got, read)
		}
		if got := dev.startWrite(ph, []byte("x")); got != write {
			t.Errorf("write %s: status %#x, want %#x", when, got, write)
		}
	}
	old, _ := dev.handle()
	check("before an abort", old, StatusSuccess, StatusSuccess)
	if _, ok := dev.takeUnread(old, make([]byte, 1)); !ok {
		t.Fatal("the current read could not take saved input")
	}
	qh.purge(serialPurgeRxAbort)
	check("after a receive abort", old, StatusCancelled, StatusSuccess)
	if _, ok := dev.takeUnread(old, make([]byte, 1)); ok {
		t.Error("a read retired before it started could take saved input")
	}
	qh.purge(serialPurgeTxAbort)
	check("after both aborts", old, StatusCancelled, StatusCancelled)
	fresh, _ := dev.handle()
	check("sent after the aborts", fresh, StatusSuccess, StatusSuccess)
}

// TestSerialAbortReopen checks that input an aborted read had taken does
// not reach the port opened again.
func TestSerialAbortReopen(t *testing.T) {
	qh := newSerialQueue(t)
	qh.arriveAB()
	old := qh.dispatch(IrpRead, readReq(4, 0))
	qh.waitInQueue(0)
	qh.purge(serialPurgeRxAbort)
	qh.expect("aborted read", old, StatusCancelled, le32(0))
	qh.waitInQueue(2)
	qh.expect("close", qh.dispatch(IrpClose, make([]byte, 32)), StatusSuccess, make([]byte, 5))
	qh.open()
	qh.waitInQueue(0)
}

// TestSerialPurgeLeavesReads checks that a read keeps waiting through every
// purge that does not abort reads, and takes the next byte.
func TestSerialPurgeLeavesReads(t *testing.T) {
	qh := newSerialQueue(t)
	read := qh.dispatch(IrpRead, readReq(1, 0))
	for _, flags := range []uint32{serialPurgeRxClear, serialPurgeTxAbort, serialPurgeTxClear} {
		qh.purge(flags)
	}
	time.Sleep(20 * time.Millisecond)
	if _, ok := qh.completion(read); ok {
		t.Fatal("the read ended without an abort")
	}
	if _, err := qh.master.WriteString("x"); err != nil {
		t.Fatal(err)
	}
	qh.expect("read", read, StatusSuccess, readBytes("x"))
}

// TestSerialAbortEndsWrites aborts a write the far end does not take, with
// a write and an immediate character behind it. All are answered with
// STATUS_CANCELLED, the first with the count it wrote. Without a clear
// exactly that many bytes reach the far end, and with one fewer do; the
// next write follows them.
func TestSerialAbortEndsWrites(t *testing.T) {
	for _, flags := range []uint32{serialPurgeTxAbort, serialPurgeTxAbort | serialPurgeTxClear} {
		qh := newSerialQueue(t)
		stalled := qh.stall('W')
		behind := qh.dispatch(IrpWrite, writeReq(0, []byte("late")))
		char := qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialImmediateChar, []byte("!")))
		qh.purge(flags)
		fresh := qh.dispatch(IrpWrite, writeReq(0, []byte("fresh")))
		status, out := qh.await(stalled)
		if status != StatusCancelled || len(out) != 5 || le32Value(out) == 0 || le32Value(out) >= stallSize {
			t.Fatalf("flags %d: stalled write ended with %#x and %x", flags, status, out)
		}
		qh.expect("write behind the stalled one", behind, StatusCancelled, make([]byte, 5))
		qh.expect("immediate character", char, StatusCancelled, le32(0))
		got := qh.farEndUntil("fresh")
		qh.expect("write after the abort", fresh, StatusSuccess, written(5))
		sent := int(le32Value(out)) - 1 // the stall read one
		data := bytes.TrimSuffix(got, []byte("fresh"))
		if !bytes.Equal(data, bytes.Repeat([]byte("W"), len(data))) {
			t.Errorf("flags %d: the far end got more than the aborted write's data", flags)
		}
		if cleared := flags&serialPurgeTxClear != 0; cleared && len(data) >= sent || !cleared && len(data) != sent {
			t.Errorf("flags %d: the far end got %d bytes of the %d written", flags, len(data), sent)
		}
	}
}

// TestSerialPurgeLeavesWrites checks that a stalled write and the one
// behind it survive every purge that does not abort writes. A transmit
// clear drops only what the port already held.
func TestSerialPurgeLeavesWrites(t *testing.T) {
	for _, flags := range []uint32{serialPurgeRxAbort, serialPurgeRxClear, serialPurgeTxClear} {
		qh := newSerialQueue(t)
		stalled := qh.stall('W')
		behind := qh.dispatch(IrpWrite, writeReq(0, []byte("late")))
		qh.purge(flags)
		if _, ok := qh.completion(stalled); ok {
			t.Fatalf("flags %d: the stalled write ended", flags)
		}
		got := qh.farEndUntil("late")
		qh.expect("stalled write", stalled, StatusSuccess, written(stallSize))
		qh.expect("write behind the stalled one", behind, StatusSuccess, written(4))
		want := slices.Concat(bytes.Repeat([]byte("W"), stallSize-1), []byte("late"))
		if cleared := flags == serialPurgeTxClear; cleared && len(got) >= len(want) || !cleared && !bytes.Equal(got, want) {
			t.Errorf("flags %d: the far end got %d bytes, want %d", flags, len(got), len(want))
		}
	}
}
