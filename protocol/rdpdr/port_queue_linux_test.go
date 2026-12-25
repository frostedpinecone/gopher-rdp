//go:build linux

package rdpdr

import (
	"bytes"
	"encoding/binary"
	"io"
	"log/slog"
	"os"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"
)

// stallSize is more than a pseudo-terminal holds while its far end reads
// nothing, so a write of it waits for the far end.
const stallSize = 256 << 10

// queueHarness drives one redirected port through the handler's own
// dispatch, as the session's reader does, and keeps every completion.
type queueHarness struct {
	t       *testing.T
	h       *Handler
	master  *os.File
	devID   uint32
	fileID  uint32
	nextID  uint32
	buf     []byte // the message every dispatch reuses, as a reader reuses its buffer
	mu      sync.Mutex
	done    map[uint32][]byte        // status and output, by completion ID
	order   []uint32                 // completion IDs as they arrived
	arrived chan struct{}            // signalled after each completion
	holds   map[uint32]chan struct{} // completions whose sender waits until the channel closes
}

// newQueueHarness redirects a serial or parallel port on the slave side
// of a pseudo-terminal, or on path when it is not empty, and closes the
// handler when the test ends, failing if that takes more than 5 seconds.
func newQueueHarness(t *testing.T, serial bool, path string) *queueHarness {
	t.Helper()
	qh := &queueHarness{t: t, done: map[uint32][]byte{}, arrived: make(chan struct{}, 1), holds: map[uint32]chan struct{}{}}
	if path == "" {
		qh.master, path = openPTY(t)
	}
	qh.h = NewHandler(qh.keep, slog.New(slog.DiscardHandler), "PC")
	if serial {
		qh.devID = testSerialID
		qh.h.AddSerial(testSerialID, "COM3", path)
	} else {
		qh.devID = testParallelID
		qh.h.AddParallel(testParallelID, "LPT1", path)
	}
	t.Cleanup(func() {
		closed := make(chan struct{})
		go func() {
			qh.h.Close()
			close(closed)
		}()
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Error("closing the handler at the end of the test took more than 5 s")
		}
	})
	return qh
}

// hold makes the sender of the completion for id wait, for up to 5
// seconds, until release is called.
func (qh *queueHarness) hold(id uint32) (release func()) {
	ch := make(chan struct{})
	qh.mu.Lock()
	qh.holds[id] = ch
	qh.mu.Unlock()
	return sync.OnceFunc(func() { close(ch) })
}

// keep records a completion the handler sends, once any hold on it is
// released.
func (qh *queueHarness) keep(msg []byte) error {
	if len(msg) < 16 || binary.LittleEndian.Uint16(msg[2:4]) != PakIDDeviceIOCompletion {
		qh.t.Errorf("handler sent %x", msg)
		return nil
	}
	id := binary.LittleEndian.Uint32(msg[8:12])
	qh.mu.Lock()
	held := qh.holds[id]
	qh.mu.Unlock()
	if held != nil {
		select {
		case <-held:
		case <-time.After(5 * time.Second):
			qh.t.Errorf("completion %d held for more than 5 s", id)
		}
	}
	qh.mu.Lock()
	if _, dup := qh.done[id]; dup {
		qh.t.Errorf("completion %d sent twice", id)
	}
	qh.done[id] = slices.Clone(msg[12:])
	qh.order = append(qh.order, id)
	qh.mu.Unlock()
	select {
	case qh.arrived <- struct{}{}:
	default:
	}
	return nil
}

// dispatch hands one request to ProcessPDU in the buffer the earlier
// ones used, and returns its completion ID. It fails when ProcessPDU
// does not return within 2 seconds, since the session's reader would
// then wait for the port.
func (qh *queueHarness) dispatch(major uint32, payload []byte) uint32 {
	qh.t.Helper()
	qh.nextID++
	fileID := qh.fileID
	if major == IrpCreate {
		fileID = 0
	}
	qh.buf = append(qh.buf[:0], pdu(ComponentRDPDR, PakIDDeviceIORequest, le32(qh.devID), le32(fileID),
		le32(qh.nextID), le32(major), le32(0), payload)...)
	msg := qh.buf
	returned := make(chan struct{})
	go func() {
		qh.h.ProcessPDU(msg)
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		qh.t.Fatalf("ProcessPDU waited more than 2 s on request %d, major %d", qh.nextID, major)
	}
	return qh.nextID
}

// completion returns the completion for id, if it has arrived.
func (qh *queueHarness) completion(id uint32) ([]byte, bool) {
	qh.mu.Lock()
	defer qh.mu.Unlock()
	msg, ok := qh.done[id]
	return msg, ok
}

// await waits up to 5 seconds for the completion of id and returns its
// status and output.
func (qh *queueHarness) await(id uint32) (status uint32, out []byte) {
	qh.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if msg, ok := qh.completion(id); ok {
			return binary.LittleEndian.Uint32(msg), msg[4:]
		}
		select {
		case <-qh.arrived:
		case <-deadline:
			qh.t.Fatalf("no completion for request %d", id)
			return 0, nil
		}
	}
}

// expect waits for the completion of id and fails unless it has the
// status and output given.
func (qh *queueHarness) expect(what string, id, status uint32, out []byte) {
	qh.t.Helper()
	if got, gotOut := qh.await(id); got != status || !bytes.Equal(gotOut, out) {
		qh.t.Errorf("%s: status %#x, output %x; want %#x, %x", what, got, gotOut, status, out)
	}
}

// open opens the port and fails unless it opens.
func (qh *queueHarness) open() {
	qh.t.Helper()
	status, out := qh.await(qh.dispatch(IrpCreate, make([]byte, 32)))
	qh.fileID = portFileID(qh.t, status, out)
}

// stall sends a write the far end does not take and returns its ID once
// its first byte has arrived.
func (qh *queueHarness) stall(fill byte) uint32 {
	qh.t.Helper()
	id := qh.dispatch(IrpWrite, writeReq(0, bytes.Repeat([]byte{fill}, stallSize)))
	if got := qh.farEnd(1); got[0] != fill {
		qh.t.Fatalf("far end got %q first", got)
	}
	return id
}

// farEnd reads n bytes from the master side, waiting up to 5 seconds.
func (qh *queueHarness) farEnd(n int) []byte {
	qh.t.Helper()
	if err := qh.master.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		qh.t.Fatal(err)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(qh.master, buf); err != nil {
		qh.t.Fatalf("far end read: %v", err)
	}
	return buf
}

// farEndUntil reads from the master side until what it read contains
// marker, waiting up to 5 seconds, and returns what it read. It reads on
// past the errors the master gives while the slave is closed.
func (qh *queueHarness) farEndUntil(marker string) []byte {
	qh.t.Helper()
	var got []byte
	buf := make([]byte, 64<<10)
	deadline := time.Now().Add(5 * time.Second)
	for !bytes.Contains(got, []byte(marker)) {
		if time.Now().After(deadline) {
			qh.t.Fatalf("far end never got %q", marker)
		}
		if err := qh.master.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			qh.t.Fatal(err)
		}
		n, err := qh.master.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			time.Sleep(10 * time.Millisecond)
		}
	}
	return got
}

// written is the output of a DR_WRITE_RSP for n bytes: Length and one
// byte of padding.
func written(n int) []byte { return append(le32(uint32(n)), 0) }

// portKinds are the kinds of port the queue tests run for.
var portKinds = []struct {
	name   string
	serial bool
}{{"serial", true}, {"parallel", false}}

// TestPortWriteStall sends a write the far end does not take. The
// reader returns at once, a request behind the write is answered while
// it waits, and closing the port, with IRP_MJ_CLOSE or by closing the
// handler as a reconnect does, ends the write without a drain. A write
// queued behind it is answered with STATUS_CANCELLED.
func TestPortWriteStall(t *testing.T) {
	for _, kind := range portKinds {
		serial := kind.serial
		t.Run(kind.name, func(t *testing.T) {
			for _, how := range []string{"close", "shutdown"} {
				t.Run(how, func(t *testing.T) {
					qh := newQueueHarness(t, serial, "")
					qh.open()
					stalled := qh.stall('W')
					behind := qh.dispatch(IrpWrite, writeReq(0, []byte("late")))
					qh.expect("query during the write", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialGetWaitMask, nil)),
						StatusSuccess, queryReply(serial))
					if _, ok := qh.completion(stalled); ok {
						t.Fatal("the stalled write completed before its far end read it")
					}
					if how == "close" {
						qh.expect("close", qh.dispatch(IrpClose, make([]byte, 32)), StatusSuccess, make([]byte, 5))
					} else {
						closed := make(chan struct{})
						go func() {
							qh.h.Close()
							close(closed)
						}()
						select {
						case <-closed:
						case <-time.After(2 * time.Second):
							t.Fatal("closing the handler waited more than 2 s for the stalled write")
						}
					}
					status, out := qh.await(stalled)
					if n := len(out); n != 5 || status == StatusSuccess && (le32Value(out) == 0 || le32Value(out) >= stallSize) {
						t.Errorf("stalled write ended with %#x and %x, want a failure or part of %d bytes", status, out, stallSize)
					}
					qh.expect("write behind the stalled one", behind, StatusCancelled, make([]byte, 5))
				})
			}
		})
	}
}

// queryReply is the output the query in TestPortWriteStall gets: a
// serial port's wait mask, or only a zero length from a parallel port,
// which answers no IOCTLs.
func queryReply(serial bool) []byte {
	if serial {
		return slices.Concat(le32(4), le32(0))
	}
	return le32(0)
}

// TestPortWriteOrder queues writes behind one the far end has not taken
// yet, and for a serial port an immediate character, each in the buffer
// of the request before. Once the far end reads, the data arrives as
// sent and in order, the immediate character ahead of the writes that
// waited, and each request is answered in that order with its full
// count.
func TestPortWriteOrder(t *testing.T) {
	for _, kind := range portKinds {
		serial := kind.serial
		t.Run(kind.name, func(t *testing.T) {
			qh := newQueueHarness(t, serial, "")
			qh.open()
			first := qh.stall('A')
			second := qh.dispatch(IrpWrite, writeReq(0, []byte("bbb")))
			var immediate uint32
			if serial {
				immediate = qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialImmediateChar, []byte("I")))
			}
			third := qh.dispatch(IrpWrite, writeReq(0, []byte("ccc")))
			if rest := qh.farEnd(stallSize - 1); !bytes.Equal(rest, bytes.Repeat([]byte("A"), stallSize-1)) {
				t.Fatal("the first write's data arrived out of order")
			}
			want, order := "bbbccc", []uint32{first, second, third}
			if serial {
				want, order = "Ibbbccc", []uint32{first, immediate, second, third}
			}
			if got := qh.farEnd(len(want)); string(got) != want {
				t.Errorf("far end got %q after the first write, want %q", got, want)
			}
			qh.expect("first write", first, StatusSuccess, written(stallSize))
			qh.expect("second write", second, StatusSuccess, written(3))
			qh.expect("third write", third, StatusSuccess, written(3))
			if serial {
				qh.expect("immediate character", immediate, StatusSuccess, le32(0))
			}
			qh.mu.Lock()
			got := slices.Clone(qh.order[len(qh.order)-len(order):])
			qh.mu.Unlock()
			if !slices.Equal(got, order) {
				t.Errorf("completions arrived as %v, want %v", got, order)
			}
			// A write after the queue's goroutine has stopped starts another.
			qh.waitQueueIdle()
			next := qh.dispatch(IrpWrite, writeReq(0, []byte("ddd")))
			if got := qh.farEnd(3); string(got) != "ddd" {
				t.Errorf("far end got %q for the write after the queue emptied", got)
			}
			qh.expect("write after the queue emptied", next, StatusSuccess, written(3))
		})
	}
}

// waitQueueIdle waits up to a second for the port's queue goroutine to
// stop, so that the next write has to start another. It does not fail
// when the goroutine stays: the next write then shows the effect.
func (qh *queueHarness) waitQueueIdle() {
	qh.t.Helper()
	var p *port
	switch dev := qh.h.devices[qh.devID].(type) {
	case *SerialDevice:
		p = &dev.port
	case *ParallelDevice:
		p = &dev.port
	default:
		qh.t.Fatalf("device %d is a %T", qh.devID, dev)
	}
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		p.mu.Lock()
		idle := !p.writing
		p.mu.Unlock()
		if idle {
			return
		}
	}
}

// TestPortWriteQueueFull fills the queue behind a write the far end has
// not taken. A write past the count or byte limit is refused at once
// with STATUS_INSUFFICIENT_RESOURCES, a large write is queued when
// nothing else waits, and closing the port cancels the waiting writes.
func TestPortWriteQueueFull(t *testing.T) {
	t.Run("count", func(t *testing.T) {
		qh := newQueueHarness(t, true, "")
		qh.open()
		stalled := qh.stall('W')
		waiting := make([]uint32, 0, maxQueuedWrites)
		for range maxQueuedWrites {
			waiting = append(waiting, qh.dispatch(IrpWrite, writeReq(0, []byte("x"))))
		}
		qh.expect("write past the count limit", qh.dispatch(IrpWrite, writeReq(0, []byte("y"))),
			StatusInsufficientResources, make([]byte, 5))
		qh.dispatch(IrpClose, make([]byte, 32))
		qh.await(stalled)
		for _, id := range waiting {
			qh.expect("waiting write after close", id, StatusCancelled, make([]byte, 5))
		}
	})
	t.Run("bytes", func(t *testing.T) {
		qh := newQueueHarness(t, true, "")
		qh.open()
		stalled := qh.stall('W')
		large := qh.dispatch(IrpWrite, writeReq(0, make([]byte, 2*maxQueuedBytes)))
		qh.expect("write past the byte limit", qh.dispatch(IrpWrite, writeReq(0, []byte("y"))),
			StatusInsufficientResources, make([]byte, 5))
		qh.dispatch(IrpClose, make([]byte, 32))
		qh.await(stalled)
		qh.expect("large write after close", large, StatusCancelled, make([]byte, 5))
	})
}

// TestPortWriteReopen closes a port with a write waiting and opens it
// again before the queue's goroutine, held answering the write the close
// ended, reaches the waiting write. That write is answered with
// STATUS_CANCELLED and never reaches the port opened again, which takes
// the next write.
func TestPortWriteReopen(t *testing.T) {
	for _, kind := range portKinds {
		serial := kind.serial
		t.Run(kind.name, func(t *testing.T) {
			qh := newQueueHarness(t, serial, "")
			qh.open()
			stalled := qh.stall('W')
			release := qh.hold(stalled)
			defer release()
			behind := qh.dispatch(IrpWrite, writeReq(0, []byte("late")))
			qh.expect("close", qh.dispatch(IrpClose, make([]byte, 32)), StatusSuccess, make([]byte, 5))
			qh.open()
			fresh := qh.dispatch(IrpWrite, writeReq(0, []byte("fresh")))
			if _, ok := qh.completion(behind); ok {
				t.Fatal("the waiting write was answered while the goroutine was held")
			}
			release()
			if got := qh.farEndUntil("fresh"); bytes.Contains(got, []byte("late")) {
				t.Error("a write queued before the port closed reached the port opened again")
			}
			qh.await(stalled)
			qh.expect("write queued before the close", behind, StatusCancelled, make([]byte, 5))
			qh.expect("write after opening again", fresh, StatusSuccess, written(5))
		})
	}
}

// TestParallelNonblocking checks that both polling and retrying use
// non-blocking descriptors, so close can always interrupt a wait.
func TestParallelNonblocking(t *testing.T) {
	for _, path := range []string{"", os.DevNull} {
		qh := newQueueHarness(t, false, path)
		qh.open()
		dev, ok := qh.h.devices[testParallelID].(*ParallelDevice)
		if !ok {
			t.Fatal("the device is not a ParallelDevice")
		}
		handle, ok := dev.handle()
		if !ok || handle.file == nil {
			t.Fatalf("the port has no file after opening: %+v", handle)
		}
		flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, handle.fd, syscall.F_GETFL, 0)
		if errno != 0 {
			t.Fatal(errno)
		}
		if flags&syscall.O_NONBLOCK == 0 {
			t.Errorf("a read on %s could block indefinitely", handle.file.Name())
		}
		if (handle.stopRetry != nil) != (path == os.DevNull) {
			t.Errorf("unexpected retry mode on %s", handle.file.Name())
		}
		qh.expect("write", qh.dispatch(IrpWrite, writeReq(0, []byte("x"))), StatusSuccess, written(1))
	}
}

// TestPortWriteAllPartial writes more than a pipe takes before its write
// deadline. writeAll reports the bytes that went out, which the reader
// then reads, rather than a failure.
func TestPortWriteAllPartial(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
	if err := w.SetWriteDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	n, status := writeAll(portHandle{fd: invalidPortHandle, file: w}, make([]byte, 4<<20))
	if status != StatusSuccess || n <= 0 || n >= 4<<20 {
		t.Fatalf("writeAll returned %d and %#x, want success with part of the data", n, status)
	}
	if err := r.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(r, make([]byte, n)); err != nil {
		t.Errorf("reading the %d bytes writeAll reported: %v", n, err)
	}
}
