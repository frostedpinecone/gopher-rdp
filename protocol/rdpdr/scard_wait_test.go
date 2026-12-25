package rdpdr

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"slices"
	"testing"
	"testing/synctest"
)

// heldCard simulates a transaction held by another application. Some
// readers only observe cancellation once the native wait has started.
type heldCard struct {
	*scardRecorder
	release      chan struct{}
	cancel       chan struct{}
	resumeCancel chan struct{}
}

// BeginTransaction records the handle and waits for the holder or Cancel.
func (b *heldCard) BeginTransaction(handle uint32) uint32 {
	b.scardRecorder.BeginTransaction(handle)
	select {
	case <-b.release:
		return ScardSuccess
	case <-b.cancel:
		return ScardECancelled
	}
}

// Cancel wakes the simulated reader only for the card's context.
func (b *heldCard) Cancel(ctx uint32) uint32 {
	rc := b.scardRecorder.Cancel(ctx)
	if ctx == testCtx && b.cancel != nil {
		close(b.cancel)
		if b.resumeCancel != nil {
			<-b.resumeCancel
		}
	}
	return rc
}

// newHeldCard returns a smart card harness with a held transaction.
func newHeldCard(t *testing.T) (*scardHarness, *heldCard) {
	t.Helper()
	s := newScardHarness(t, &scardRecorder{})
	b := &heldCard{scardRecorder: s.backend, release: make(chan struct{})}
	s.dev.backend = b
	s.h.devices[7] = s.dev
	return s, b
}

// cardDisposition builds a call with a card and disposition.
func cardDisposition(handle uint32) ndrStream {
	return ndrStream{}.handleInline().u32(0, 4, testCtx, 4, handle)
}

// checkCardReplies checks exactly one complete reply per ID, in any order.
func (s *scardHarness) checkCardReplies(want map[uint32]ndrStream) {
	s.t.Helper()
	for len(s.sent) != 0 {
		p := <-s.sent
		if len(p) < 12 {
			s.t.Fatalf("short completion %x", p)
		}
		id := binary.LittleEndian.Uint32(p[8:])
		body, ok := want[id]
		if !ok {
			s.t.Fatalf("unexpected completion %d", id)
		}
		if got := s.checkCompletion(p, id); !bytes.Equal(got, body.padded()) {
			s.t.Errorf("request %d got %x, want %x", id, got, body.padded())
		}
		delete(want, id)
	}
	if len(want) != 0 {
		s.t.Errorf("missing completions %v", want)
	}
}

// TestScardTransactionCancel feeds Begin and Cancel on one RDPDR
// receiver while the simulated holder still owns the card.
func TestScardTransactionCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, b := newHeldCard(t)
		b.cancel = make(chan struct{})
		begin := pdu(ComponentRDPDR, PakIDDeviceIORequest, ndrStream{}.u32(7, 0, 1, IrpDeviceControl, 0),
			scardPayload(scardIOCTLBeginTransaction, cardDisposition(testHandle)))
		cancel := pdu(ComponentRDPDR, PakIDDeviceIORequest, ndrStream{}.u32(7, 0, 2, IrpDeviceControl, 0),
			scardPayload(scardIOCTLCancel, ndrStream{}.contextInline().contextDeferred()))
		go func() {
			s.h.ProcessPDU(begin)
			s.h.ProcessPDU(cancel)
		}()
		synctest.Wait()
		ready := len(s.sent)
		close(b.release)
		synctest.Wait()
		if ready != 2 {
			t.Errorf("%d completions before release, want Begin and Cancel", ready)
		}
		if got := b.recorded(); len(got) != 2 || !slices.Contains(got, "BeginTransaction handle=0xea0002") ||
			!slices.Contains(got, "Cancel ctx=0xcd0001") {
			t.Errorf("backend calls %q", got)
		}
		s.checkCardReplies(map[uint32]ndrStream{1: ndrStream{}.u32(ScardECancelled), 2: ndrStream{}.u32(0)})
	})
}

// TestScardTransactionCancelQueue lets the native wait return while
// Cancel is still in the backend. A queued Begin must stay there.
func TestScardTransactionCancelQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, b := newHeldCard(t)
		b.cancel = make(chan struct{})
		b.resumeCancel = make(chan struct{})
		begin := scardPayload(scardIOCTLBeginTransaction, cardDisposition(testHandle))
		go func() {
			s.send(begin)
			s.send(begin)
			s.send(scardPayload(scardIOCTLCancel, ndrStream{}.contextInline().contextDeferred()))
		}()
		synctest.Wait()
		during := b.recorded()
		close(b.resumeCancel)
		synctest.Wait()
		close(b.release)
		synctest.Wait()
		if len(during) != 2 || !slices.Contains(during, "Cancel ctx=0xcd0001") || len(b.recorded()) != 2 {
			t.Errorf("queued Begin reached the reader, calls during Cancel %q, final %q", during, b.recorded())
		}
		cancelled := ndrStream{}.u32(ScardECancelled)
		s.checkCardReplies(map[uint32]ndrStream{1: cancelled, 2: cancelled, 3: ndrStream{}.u32(0)})
	})
}

// TestScardTransactionOrder reuses each request buffer as soon as the
// receiver returns. Only End and another card may overtake Begin.
func TestScardTransactionOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, b := newHeldCard(t)
		go func() {
			s.send(scardPayload(scardIOCTLBeginTransaction, cardDisposition(testHandle)))
			in := ndrStream{}.handleInline().u32(9, 2, refC, 0, 8).handleDeferred().conformant([]byte{1, 2})
			payload := scardPayload(scardIOCTLControl, in)
			s.send(payload)
			clear(payload)
			s.send(scardPayload(scardIOCTLDisconnect, cardDisposition(testHandle)))
			s.send(scardPayload(scardIOCTLDisconnect, cardDisposition(testHandle+1)))
			s.send(scardPayload(scardIOCTLEndTransaction, cardDisposition(testHandle)))
		}()
		synctest.Wait()
		early, ready := b.recorded(), len(s.sent)
		close(b.release)
		synctest.Wait()
		if ready != 2 || len(early) != 3 || !slices.Contains(early, "Disconnect handle=0xea0003 disposition=0") ||
			!slices.Contains(early, "EndTransaction handle=0xea0002 disposition=0") {
			t.Errorf("%d completions before release, calls %q", ready, early)
		}
		if got := b.recorded(); len(got) != 5 || got[3] != "Control handle=0xea0002 code=0x9 in=0102" ||
			got[4] != "Disconnect handle=0xea0002 disposition=0" {
			t.Errorf("calls after release %q", got)
		}
		ok := ndrStream{}.u32(0)
		s.checkCardReplies(map[uint32]ndrStream{1: ok, 2: ndrStream{}.u32(0, 0, 0), 3: ok, 4: ok, 5: ok})
	})
}

// TestScardTransactionLimit fills the shared wait budget with a Begin
// and its followers. A cancelled Begin that succeeds late must be ended.
func TestScardTransactionLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, b := newHeldCard(t)
		begin := scardPayload(scardIOCTLBeginTransaction, cardDisposition(testHandle))
		go func() {
			for range 32 {
				s.send(begin)
			}
			s.send(scardPayload(scardIOCTLGetStatusChangeW, readerStatesCall(true, nil)))
			s.send(scardPayload(scardIOCTLCancel, ndrStream{}.contextInline().contextDeferred()))
			// Only the active Begin still needs a slot.
			s.send(scardPayload(scardIOCTLGetStatusChangeW, readerStatesCall(true, nil)))
		}()
		synctest.Wait()
		early, ready := b.recorded(), len(s.sent)
		close(b.release)
		synctest.Wait()
		if ready != 35 || len(early) != 3 || !slices.Contains(early, "Cancel ctx=0xcd0001") {
			t.Errorf("%d completions before release, calls %q", ready, early)
		}
		want := map[uint32]ndrStream{
			33: zeroReturn(ScardEServerTooBusy, 8), 34: ndrStream{}.u32(0), 35: ndrStream{}.u32(0, 0, 0),
		}
		for id := uint32(1); id <= 32; id++ {
			want[id] = ndrStream{}.u32(ScardECancelled)
		}
		s.checkCardReplies(want)
		if calls := b.recorded(); len(calls) != 4 || calls[3] != "EndTransaction handle=0xea0002 disposition=0" {
			t.Errorf("calls after cancellation %q", calls)
		}
		s.expect(scardIOCTLBeginTransaction, cardDisposition(testHandle), ndrStream{}.u32(0), "BeginTransaction handle=0xea0002")
	})
}

// TestScardCancelPending checks cancellation when a reader misses its
// wakeup. A late successful Connect must release its unreported handle.
func TestScardCancelPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		s := newScardHarness(t, &scardRecorder{block: block})
		s.send(scardPayload(scardIOCTLConnectW, ndrStream{}.u32(refB).contextInline().u32(2, 3).wstring("R").contextDeferred()))
		s.send(scardPayload(scardIOCTLGetStatusChangeA, readerStatesCall(false, nil)))
		synctest.Wait()
		s.send(scardPayload(scardIOCTLCancel, ndrStream{}.contextInline().u32(4, testCtx+1)))
		synctest.Wait()
		unrelated := len(s.sent)
		s.send(scardPayload(scardIOCTLCancel, ndrStream{}.contextInline().contextDeferred()))
		synctest.Wait()
		ready := len(s.sent)
		close(block)
		synctest.Wait()
		if unrelated != 1 || ready != 4 {
			t.Errorf("completions after unrelated Cancel %d, after matching Cancel %d", unrelated, ready)
		}
		s.checkCardReplies(map[uint32]ndrStream{
			1: zeroReturn(ScardECancelled, 20), 2: zeroReturn(ScardECancelled, 8),
			3: ndrStream{}.u32(0), 4: ndrStream{}.u32(0),
		})
		if got := s.backend.recorded(); len(got) != 5 || got[4] != "Disconnect handle=0xea0002 disposition=0" {
			t.Errorf("backend calls %q", got)
		}
	})
}

// TestScardCancelFailure leaves the wait live when native Cancel fails.
func TestScardCancelFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		s := newScardHarness(t, &scardRecorder{block: block})
		s.send(scardPayload(scardIOCTLGetStatusChangeW, readerStatesCall(true, nil)))
		synctest.Wait()
		s.backend.mu.Lock()
		s.backend.rc = ScardEInvalidHandle
		s.backend.mu.Unlock()
		s.send(scardPayload(scardIOCTLCancel, ndrStream{}.contextInline().contextDeferred()))
		synctest.Wait()
		ready := len(s.sent)
		close(block)
		synctest.Wait()
		if ready != 1 {
			t.Errorf("%d completions before release, want only the failed Cancel", ready)
		}
		s.checkCardReplies(map[uint32]ndrStream{1: ndrStream{}.u32(0, 0, 0), 2: ndrStream{}.u32(ScardEInvalidHandle)})
	})
}

// TestScardCloseRetiresReplies checks both waiting workers and new
// requests handed to the device after shutdown.
func TestScardCloseRetiresReplies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		s := newScardHarness(t, &scardRecorder{block: block})
		s.h.devices[7] = s.dev
		s.call(scardIOCTLEstablishContext, ndrStream{}.u32(2))
		s.send(scardPayload(scardIOCTLConnectA, ndrStream{}.u32(refB).contextInline().u32(2, 3).astring("R").contextDeferred()))
		s.send(scardPayload(scardIOCTLGetStatusChangeW, readerStatesCall(true, nil)))
		synctest.Wait()
		go s.h.Close()
		synctest.Wait()
		before := s.backend.recorded()
		close(block)
		synctest.Wait()
		s.send(scardPayload(scardIOCTLIsValidContext, ndrStream{}.contextInline().contextDeferred()))
		s.send(nil)
		synctest.Wait()
		if len(before) != 4 || before[3] != "Cancel ctx=0xcd0001" || s.backend.closed != 1 {
			t.Fatalf("close count %d, calls %q", s.backend.closed, before)
		}
		if got := s.backend.recorded(); len(got) != 4 || len(s.sent) != 0 {
			t.Errorf("retired device made calls %q and sent %d replies", got[4:], len(s.sent))
		}
	})
}

// TestScardCloseBeforeSend pauses a successful call at its completion
// log, between leaving the wait queue and admitting the send.
func TestScardCloseBeforeSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newScardHarness(t, &scardRecorder{})
		gate := make(chan struct{})
		var log bytes.Buffer
		s.dev.log = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{
			Level: slog.LevelDebug,
			ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
				if a.Key == "call" && a.Value.String() == "ConnectW" {
					<-gate
				}
				return a
			},
		}))
		s.send(scardPayload(scardIOCTLConnectW, ndrStream{}.u32(refB).contextInline().u32(2, 3).wstring("R").contextDeferred()))
		synctest.Wait()
		s.dev.Close()
		close(gate)
		synctest.Wait()
		if !bytes.Contains(log.Bytes(), []byte("call=ConnectW")) || s.backend.closed != 1 || len(s.sent) != 0 {
			t.Errorf("log %q, backend closes %d, replies %d", log.String(), s.backend.closed, len(s.sent))
		}
	})
}

// TestScardCloseDrainsSend holds a live send across shutdown.
func TestScardCloseDrainsSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newScardHarness(t, &scardRecorder{})
		gate, done := make(chan struct{}), make(chan struct{})
		send := s.h.sendFn
		entered := make(chan struct{})
		s.h.sendFn = func(p []byte) error {
			close(entered)
			<-gate
			return send(p)
		}
		go s.send(scardPayload(scardIOCTLGetStatusChangeA, readerStatesCall(false, nil)))
		synctest.Wait()
		select {
		case <-entered:
		default:
			close(gate)
			t.Fatal("send did not reach the gate")
		}
		go func() {
			s.dev.Close()
			close(done)
		}()
		synctest.Wait()
		s.backend.mu.Lock()
		closed := s.backend.closed
		s.backend.mu.Unlock()
		if closed != 1 {
			t.Errorf("backend closed %d times before releasing the send", closed)
		}
		select {
		case <-done:
			t.Error("Close returned during send")
		default:
		}
		close(gate)
		synctest.Wait()
		<-done
		s.checkCardReplies(map[uint32]ndrStream{1: ndrStream{}.u32(0, 0, 0)})
	})
}
