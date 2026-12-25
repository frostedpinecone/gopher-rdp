//go:build linux

package rdpdr

import (
	"encoding/binary"
	"math"
	"slices"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
)

// maskReply is the four-byte event mask with its wire length.
func maskReply(mask uint32) []byte {
	return slices.Concat(le32(4), le32(mask))
}

// setMask enables or clears receive events and checks the stored mask.
func (qh *queueHarness) setMask(mask uint32) {
	qh.t.Helper()
	qh.expect("set mask", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialSetWaitMask, le32(mask))), StatusSuccess, le32(0))
	qh.expect("get mask", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialGetWaitMask, nil)), StatusSuccess, maskReply(mask))
}

// pendingWait proves the handler still serves requests, but neither a
// second wait nor already reported bytes can complete the first wait.
func (qh *queueHarness) pendingWait() uint32 {
	qh.t.Helper()
	id := qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialWaitOnMask, nil))
	if msg, ok := qh.completion(id); ok {
		qh.t.Fatalf("wait %d answered immediately: %x", id, msg)
	}
	qh.expect("second wait", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialWaitOnMask, nil)), StatusInvalidParameter, le32(0))
	qh.expect("mask while waiting", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialGetWaitMask, nil)), StatusSuccess, maskReply(1))
	if msg, ok := qh.completion(id); ok {
		qh.t.Fatalf("wait %d answered before new input: %x", id, msg)
	}
	return id
}

// TestSerialEvents checks arrivals before and during a wait. Leaving
// bytes in the port must neither replay a notification nor hide the
// next arrival. Reading the data afterwards checks the actual bytes.
func TestSerialEvents(t *testing.T) {
	qh := newSerialQueue(t)
	qh.setMask(1)
	qh.arriveAB()
	qh.expect("input before wait", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialWaitOnMask, nil)), StatusSuccess, maskReply(1))
	qh.waitInQueue(2)
	wait := qh.pendingWait()
	if _, err := qh.master.WriteString("c"); err != nil {
		t.Fatal(err)
	}
	qh.expect("new input behind unread bytes", wait, StatusSuccess, maskReply(1))
	qh.expect("read all", qh.dispatch(IrpRead, readReq(3, 0)), StatusSuccess, readBytes("abc"))
	wait = qh.pendingWait()
	qh.arriveAB()
	qh.expect("input after drain", wait, StatusSuccess, maskReply(1))
	qh.expect("partial read", qh.dispatch(IrpRead, readReq(1, 0)), StatusSuccess, readBytes("a"))
	wait = qh.pendingWait()
	qh.setMask(0)
	qh.expect("one byte still queued", wait, StatusSuccess, maskReply(0))
	qh.expect("remaining byte", qh.dispatch(IrpRead, readReq(1, 0)), StatusSuccess, readBytes("b"))
}

// TestSerialEventBaseline checks that existing unread input is excluded
// at each SET, including one that replaces the mask with the same value.
func TestSerialEventBaseline(t *testing.T) {
	qh := newSerialQueue(t)
	qh.arriveAB()
	qh.setMask(1)
	wait := qh.pendingWait()
	qh.setMask(1)
	qh.expect("pre-existing bytes", wait, StatusSuccess, maskReply(0))
	wait = qh.pendingWait()
	qh.expect("old input", qh.dispatch(IrpRead, readReq(2, 0)), StatusSuccess, readBytes("ab"))
	qh.setMask(1)
	qh.expect("reading old bytes", wait, StatusSuccess, maskReply(0))
	qh.arriveAB()
	qh.setMask(1)
	wait = qh.pendingWait()
	if _, err := qh.master.WriteString("c"); err != nil {
		t.Fatal(err)
	}
	qh.waitInQueue(3)
	qh.expect("new arrival", wait, StatusSuccess, maskReply(1))
}

// TestSerialEventHangup checks that a disconnected device ends a wait
// with an error and leaves the session free to close the port.
func TestSerialEventHangup(t *testing.T) {
	qh := newSerialQueue(t)
	qh.setMask(1)
	wait := qh.pendingWait()
	if err := qh.master.Close(); err != nil {
		t.Fatal(err)
	}
	qh.expect("hangup", wait, StatusUnsuccessful, le32(0))
	qh.expect("close", qh.dispatch(IrpClose, nil), StatusSuccess, make([]byte, 5))
}

// TestSerialEventHistory consumes the input before asking for the event.
// A clear and a receive abort also leave the event available exactly once.
func TestSerialEventHistory(t *testing.T) {
	for _, how := range []string{"read", "immediate", "clear", "abort"} {
		t.Run(how, func(t *testing.T) {
			qh := newSerialQueue(t)
			qh.setMask(1)
			qh.arriveAB()
			switch how {
			case "clear":
				qh.purge(serialPurgeRxClear)
			case "abort":
				read := qh.dispatch(IrpRead, readReq(3, 0))
				qh.waitInQueue(0)
				qh.purge(serialPurgeRxAbort)
				qh.expect("aborted read", read, StatusCancelled, le32(0))
				qh.setTimeouts(math.MaxUint32, 0, 0, 0, 0)
			case "immediate":
				qh.setTimeouts(math.MaxUint32, 0, 0, 0, 0)
			}
			if how != "clear" {
				qh.expect("consume", qh.dispatch(IrpRead, readReq(2, 0)), StatusSuccess, readBytes("ab"))
			}
			qh.waitInQueue(0)
			id := qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialWaitOnMask, nil))
			if _, ok := qh.completion(id); !ok {
				t.Fatal("wait stayed pending after input was consumed")
			}
			qh.expect("remembered input", id, StatusSuccess, maskReply(1))
			wait := qh.pendingWait()
			qh.setMask(1)
			qh.expect("set same mask", wait, StatusSuccess, maskReply(0))
		})
	}
}

// TestSerialEventRead checks the race between the port reader and an
// idle wait. The first byte must wake the wait before a two-byte read
// can complete. Neither path may take the next event from the other.
func TestSerialEventRead(t *testing.T) {
	qh := newSerialQueue(t)
	qh.setMask(1)
	read := qh.dispatch(IrpRead, readReq(2, 0))
	wait := qh.pendingWait()
	if _, err := qh.master.WriteString("a"); err != nil {
		t.Fatal(err)
	}
	qh.expect("first byte", wait, StatusSuccess, maskReply(1))
	qh.waitInQueue(0)
	wait = qh.pendingWait()
	if _, err := qh.master.WriteString("b"); err != nil {
		t.Fatal(err)
	}
	qh.expect("second byte", wait, StatusSuccess, maskReply(1))
	qh.expect("concurrent read", read, StatusSuccess, readBytes("ab"))
	wait = qh.pendingWait()
	qh.setMask(0)
	qh.expect("no repeat on read", wait, StatusSuccess, maskReply(0))
}

// heldPoll delays the event worker until a read has taken some input.
type heldPoll struct {
	syscall.RawConn
	release <-chan struct{}
}

// Read enters the real poller after the test releases it.
func (p heldPoll) Read(f func(uintptr) bool) error {
	<-p.release
	return p.RawConn.Read(f)
}

// TestSerialEventReadFirst forces the read to win the race with a wait.
// The unread part of the same arrival must not cause another event.
func TestSerialEventReadFirst(t *testing.T) {
	qh := newSerialQueue(t)
	qh.setMask(1)
	dev, ok := qh.h.devices[qh.devID].(*SerialDevice)
	if !ok {
		t.Fatal("expected a serial port")
	}
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	dev.events.poll = heldPoll{dev.events.poll, release}
	wait := qh.pendingWait()
	qh.arriveAB()
	qh.expect("first byte", qh.dispatch(IrpRead, readReq(1, 0)), StatusSuccess, readBytes("a"))
	qh.waitInQueue(1)
	unblock()
	qh.expect("arrival", wait, StatusSuccess, maskReply(1))
	wait = qh.pendingWait()
	qh.setMask(0)
	qh.expect("unread tail", wait, StatusSuccess, maskReply(0))
	qh.expect("second byte", qh.dispatch(IrpRead, readReq(1, 0)), StatusSuccess, readBytes("b"))
}

// TestSerialEventStop checks each way of retiring a pending wait,
// including the order of the completion relative to the control reply.
func TestSerialEventStop(t *testing.T) {
	for _, how := range []string{"disable", "reset", "close", "shutdown"} {
		t.Run(how, func(t *testing.T) {
			qh := newSerialQueue(t)
			qh.setMask(1)
			wait := qh.pendingWait()
			status, out, stopOut := StatusSuccess, maskReply(0), le32(0)
			var stop uint32
			switch how {
			case "shutdown":
				qh.shutdownReads()
				if msg, ok := qh.completion(wait); ok {
					t.Fatalf("shutdown sent %x", msg)
				}
				return
			case "close":
				stop = qh.dispatch(IrpClose, nil)
				status, out, stopOut = StatusCancelled, le32(0), make([]byte, 5)
			case "reset":
				stop = qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialResetDevice, nil))
			case "disable":
				stop = qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialSetWaitMask, le32(0)))
			}
			qh.expect("stop", stop, StatusSuccess, stopOut)
			qh.expect("retired wait", wait, status, out)
			qh.mu.Lock()
			order := slices.Clone(qh.order)
			qh.mu.Unlock()
			if !slices.Equal(order[len(order)-2:], []uint32{wait, stop}) {
				t.Errorf("order %v, want wait %d before %d", order, wait, stop)
			}
			if how == "close" {
				qh.open()
			}
			qh.expect("mask cleared", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialGetWaitMask, nil)), StatusSuccess, maskReply(0))
			qh.setMask(1)
			qh.arriveAB()
			qh.expect("fresh wait", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialWaitOnMask, nil)), StatusSuccess, maskReply(1))
		})
	}
}

// TestSerialEventJoin holds an RXCHAR reply after the worker claims it.
// Shutdown must wait for that send even though the wait is no longer pending.
func TestSerialEventJoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		qh := newSerialQueue(t)
		dev, ok := qh.h.devices[qh.devID].(*SerialDevice)
		if !ok {
			t.Fatal("expected a serial port")
		}
		qh.setMask(1)
		wait := qh.pendingWait()
		release := qh.hold(wait)
		defer release()
		if _, err := qh.master.WriteString("x"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		dev.mu.Lock()
		claimed := dev.events.wait == nil
		dev.mu.Unlock()
		if !claimed {
			t.Fatal("wait did not claim input")
		}
		closed := make(chan struct{})
		go func() {
			qh.h.Close()
			close(closed)
		}()
		synctest.Wait()
		if _, open := dev.handle(); open {
			t.Fatal("shutdown did not retire the port")
		}
		select {
		case <-closed:
			t.Error("shutdown returned during the send")
		default:
		}
		release()
		<-closed
		qh.expect("held event", wait, StatusSuccess, maskReply(1))
	})
}

// TestSerialEventInvalid checks both the status and the empty length
// field. Rejected controls cannot steal an event or cancel a valid wait.
func TestSerialEventInvalid(t *testing.T) {
	qh := newSerialQueue(t)
	qh.expect("no mask", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialWaitOnMask, nil)), StatusInvalidParameter, le32(0))
	qh.setMask(1)
	wait := qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialWaitOnMask, nil))
	for _, input := range [][]byte{nil, {1, 0, 0}, {1, 0, 0, 0, 0}, le32(2), le32(5), le32(0x80000000)} {
		qh.expect("invalid mask", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialSetWaitMask, input)), StatusInvalidParameter, le32(0))
	}
	qh.expect("original mask", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialGetWaitMask, nil)), StatusSuccess, maskReply(1))
	qh.arriveAB()
	qh.expect("original wait", wait, StatusSuccess, maskReply(1))
	if _, err := qh.master.WriteString("c"); err != nil {
		t.Fatal(err)
	}
	qh.waitInQueue(3)
	for _, code := range []uint32{ioctlSerialWaitOnMask, ioctlSerialGetWaitMask} {
		req := ioctlReq(code, nil)
		binary.LittleEndian.PutUint32(req, 3)
		qh.expect("short output", qh.dispatch(IrpDeviceControl, req), StatusInvalidParameter, le32(0))
		binary.LittleEndian.PutUint32(req, 4)
		qh.expect("exact output", qh.dispatch(IrpDeviceControl, req), StatusSuccess, maskReply(1))
	}
}
