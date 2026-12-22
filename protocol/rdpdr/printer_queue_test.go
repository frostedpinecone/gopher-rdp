package rdpdr

import (
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

// Device IDs of the two printers in the queue tests.
const (
	slowPrinter  = 1
	otherPrinter = 2
)

// slowIPP is an IPP server that holds each job until the test releases it
// or the client gives up.
type slowIPP struct {
	started chan string   // the document of each job as it arrives
	release chan struct{} // one receive per job to accept
	gaveUp  chan struct{} // signalled when the client drops a held job
}

// newSlowPrinter redirects a printer on a [slowIPP] server, with an output
// directory if dir is not empty, and a second one that only saves files.
// Requests go through the handler's dispatch, as the session's reader
// sends them.
func newSlowPrinter(t *testing.T, dir string) (*printerHarness, *slowIPP) {
	t.Helper()
	s := &slowIPP{started: make(chan string, 8), release: make(chan struct{}, 8), gaveUp: make(chan struct{}, 8)}
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || len(body) < 8 || r.ContentLength != int64(len(body)) {
			t.Errorf("IPP request of %d bytes, length %d: %v", len(body), r.ContentLength, err)
			return
		}
		s.started <- string(body[len(body)-1:])
		select {
		case <-s.release:
			w.Header().Set("Content-Type", "application/ipp")
			if _, err := w.Write(ippReply(0, binary.BigEndian.Uint32(body[4:8]), acceptedJob)); err != nil {
				t.Errorf("IPP reply: %v", err)
			}
		case <-r.Context().Done():
			s.gaveUp <- struct{}{}
		case <-stop:
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(stop) }) // closing the server waits for its requests
	ph := newPrinterHarness(t, "", "")
	ph.h.AddPrinter(slowPrinter, "Slow", "", dir, srv.URL, false)
	ph.h.AddPrinter(otherPrinter, "Other", "", t.TempDir(), "", false)
	dev, ok := ph.h.devices[slowPrinter].(*PrinterDevice)
	if !ok {
		t.Fatal("the printer is not a PrinterDevice")
	}
	ph.dev = dev
	t.Cleanup(ph.h.Close)
	return ph, s
}

// receive returns the next value from ch, failing after 5 seconds.
func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("no %s within 5 s", what)
		panic("unreachable")
	}
}

// dispatch sends a request through the handler, which must not wait for a
// printer, and then reuses the message's memory as a reader does.
func (ph *printerHarness) dispatch(device, fileID, completion, major uint32, payload []byte) {
	ph.t.Helper()
	msg := pdu(ComponentRDPDR, PakIDDeviceIORequest,
		le32(device), le32(fileID), le32(completion), le32(major), le32(0), payload)
	done := make(chan struct{})
	go func() {
		ph.h.ProcessPDU(msg)
		close(done)
	}()
	receive(ph.t, done, "end of the dispatch")
	for i := range msg {
		msg[i] = 0xEE
	}
}

// reply returns the completion ID, status and output of the next reply.
func (ph *printerHarness) reply() (completion, status uint32, out []byte) {
	ph.t.Helper()
	msg := receive(ph.t, ph.sent, "reply")
	if len(msg) < 16 {
		ph.t.Fatalf("reply %x", msg)
	}
	return binary.LittleEndian.Uint32(msg[8:12]), binary.LittleEndian.Uint32(msg[12:16]), msg[16:]
}

// start opens a job on a printer and writes data to it, both of which must
// succeed at once, and returns its file ID.
func (ph *printerHarness) start(device uint32, data string) uint32 {
	ph.t.Helper()
	ph.dispatch(device, 0, 100, IrpCreate, make([]byte, 32))
	completion, status, out := ph.reply()
	if completion != 100 || status != StatusSuccess || len(out) != 5 {
		ph.t.Fatalf("create: completion %d, status %#x, output %x", completion, status, out)
	}
	id := binary.LittleEndian.Uint32(out)
	ph.dispatch(device, id, 101, IrpWrite, writeReq(0, []byte(data)))
	if completion, status, _ := ph.reply(); completion != 101 || status != StatusSuccess {
		ph.t.Fatalf("write: completion %d, status %#x", completion, status)
	}
	return id
}

// expect fails unless the next reply is for a completion with a status.
func (ph *printerHarness) expect(completion, status uint32) {
	ph.t.Helper()
	if c, s, _ := ph.reply(); c != completion || s != status {
		ph.t.Errorf("reply to %d with status %#x, want %d with %#x", c, s, completion, status)
	}
}

// TestPrinterQueue checks that a printer that does not answer holds up
// neither another printer nor new jobs of its own, and that its jobs go
// out one at a time, in order, each close answered once its job is done.
func TestPrinterQueue(t *testing.T) {
	ph, ipp := newSlowPrinter(t, "")
	ph.dispatch(slowPrinter, ph.start(slowPrinter, "a"), 1, IrpClose, make([]byte, 32))
	if doc := receive(t, ipp.started, "job"); doc != "a" {
		t.Fatalf("submitted %q first", doc)
	}
	ph.dispatch(otherPrinter, ph.start(otherPrinter, "x"), 2, IrpClose, make([]byte, 32))
	ph.expect(2, StatusSuccess)
	ph.dispatch(slowPrinter, ph.start(slowPrinter, "b"), 3, IrpClose, make([]byte, 32))
	ph.dispatch(slowPrinter, ph.start(slowPrinter, "c"), 4, IrpClose, make([]byte, 32))
	time.Sleep(50 * time.Millisecond) // long enough for a job to overtake
	ph.dev.mu.Lock()
	waiting := len(ph.dev.queue)
	ph.dev.mu.Unlock()
	if waiting != 2 {
		t.Errorf("%d jobs wait for the first one, want 2", waiting)
	}
	for i, next := range []string{"b", "c", ""} {
		if len(ipp.started) != 0 || len(ph.sent) != 0 {
			t.Fatalf("%d jobs and %d replies went ahead of job %d", len(ipp.started), len(ph.sent), i+1)
		}
		ipp.release <- struct{}{}
		ph.expect([]uint32{1, 3, 4}[i], StatusSuccess)
		if next == "" {
			break
		}
		if doc := receive(t, ipp.started, "job"); doc != next {
			t.Fatalf("submitted %q, want %q", doc, next)
		}
	}
}

// TestPrinterQueueLimits checks that jobs being delivered and waiting
// still count towards the limits on print data and jobs, until they are
// done.
func TestPrinterQueueLimits(t *testing.T) {
	ph, ipp := newSlowPrinter(t, "")
	ph.dev.maxBuffered = 4
	ph.dispatch(slowPrinter, ph.start(slowPrinter, "aa"), 1, IrpClose, make([]byte, 32))
	receive(t, ipp.started, "job")
	ph.dispatch(slowPrinter, ph.start(slowPrinter, "b"), 2, IrpClose, make([]byte, 32))
	dropped := ph.start(slowPrinter, "c")
	ph.dispatch(slowPrinter, dropped, 3, IrpWrite, writeReq(0, []byte("d")))
	ph.expect(3, StatusDiskFull)
	// Three jobs are held.
	for range maxPrintJobs - 3 {
		ph.start(slowPrinter, "")
	}
	ph.dispatch(slowPrinter, 0, 4, IrpCreate, make([]byte, 32))
	ph.expect(4, StatusTooManyOpenedFiles)

	ipp.release <- struct{}{}
	ph.expect(1, StatusSuccess)
	receive(t, ipp.started, "job")
	last := ph.start(slowPrinter, "eee")
	ph.dispatch(slowPrinter, 0, 5, IrpCreate, make([]byte, 32))
	ph.expect(5, StatusTooManyOpenedFiles)
	ph.dispatch(slowPrinter, last, 6, IrpWrite, writeReq(0, []byte("f")))
	ph.expect(6, StatusDiskFull)
	// Closing a dropped job makes room for another.
	ph.dispatch(slowPrinter, dropped, 7, IrpClose, make([]byte, 32))
	ph.expect(7, StatusDiskFull)
	ph.start(slowPrinter, "")
	ipp.release <- struct{}{}
	ph.expect(2, StatusSuccess)
}

// TestPrinterQueueShutdown checks closing the handler while one job is
// being submitted, another waits and a third is unfinished: it does not
// wait, the submission stops, the waiting job is saved but not submitted,
// the unfinished one is dropped, and no reply follows.
func TestPrinterQueueShutdown(t *testing.T) {
	dir := t.TempDir()
	ph, ipp := newSlowPrinter(t, dir)
	ph.dispatch(slowPrinter, ph.start(slowPrinter, "a"), 1, IrpClose, make([]byte, 32))
	receive(t, ipp.started, "job")
	ph.dispatch(slowPrinter, ph.start(slowPrinter, "b"), 2, IrpClose, make([]byte, 32))
	ph.start(slowPrinter, "unfinished")

	start := time.Now()
	ph.h.Close()
	receive(t, ipp.gaveUp, "end of the submission")
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("the shutdown took %v", d)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		ph.dev.mu.Lock()
		delivering, held, buffered, open := ph.dev.delivering, ph.dev.held, ph.dev.buffered, len(ph.dev.jobs)
		ph.dev.mu.Unlock()
		if !delivering {
			if held != 0 || buffered != 0 || open != 0 {
				t.Errorf("still holding %d jobs, %d of them open, with %d bytes", held, open, buffered)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the queue did not end")
		}
	}
	if got := savedJobs(t, dir); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("saved %q", got)
	}
	if len(ipp.started) != 0 || len(ph.sent) != 0 {
		t.Errorf("%d jobs submitted and %d replies sent after the shutdown", len(ipp.started), len(ph.sent))
	}
	ph.h.Close()
	if ph.dev.held != 0 || ph.dev.buffered != 0 {
		t.Errorf("a second close left %d jobs and %d bytes", ph.dev.held, ph.dev.buffered)
	}
}

// TestPrinterIPPRedirect checks that a redirected submission sends the
// whole request again.
func TestPrinterIPPRedirect(t *testing.T) {
	srv := newIPPServer(t, http.StatusOK)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
		}
		http.Redirect(w, r, srv.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(first.Close)
	if status := newPrinterHarness(t, "", first.URL).print("doc"); status != StatusSuccess {
		t.Errorf("close: status %#x", status)
	}
	if got := srv.received(); len(got) != 1 || string(got[0].document) != "doc" {
		t.Errorf("received %+v", got)
	}
}
