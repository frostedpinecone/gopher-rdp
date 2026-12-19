package rdpdr

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sync"
	"testing"
	"time"
)

// zeroReturn is a return structure for a failed call: ReturnCode, then
// n bytes of fields that are all zero (MS-RDPESC 2.2.3).
func zeroReturn(rc uint32, n int) ndrStream {
	return ndrStream{}.u32(rc).raw(make([]byte, n))
}

// scardCalls holds a valid request for each IOCTL whose return carries
// more than a code, with the length of its zeroed fields.
var scardCalls = []struct {
	name  string
	ioctl uint32
	body  ndrStream
	zero  int
}{
	{"EstablishContext", scardIOCTLEstablishContext, ndrStream{}.u32(ScardScopeUser), 8},
	{"ListReadersA", scardIOCTLListReadersA, ndrStream{}.contextInline().u32(0, 0, 0, 0xFFFFFFFF).contextDeferred(), 8},
	{"ListReadersW", scardIOCTLListReadersW, ndrStream{}.contextInline().u32(0, 0, 0, 0xFFFFFFFF).contextDeferred(), 8},
	{"GetStatusChangeA", scardIOCTLGetStatusChangeA, readerStatesCall(false, nil), 8},
	{"GetStatusChangeW", scardIOCTLGetStatusChangeW, readerStatesCall(true, nil), 8},
	{"ConnectA", scardIOCTLConnectA, ndrStream{}.u32(refB).contextInline().u32(2, 3).astring("R").contextDeferred(), 20},
	{"ConnectW", scardIOCTLConnectW, ndrStream{}.u32(refB).contextInline().u32(2, 3).wstring("R").contextDeferred(), 20},
	{"Reconnect", scardIOCTLReconnect, ndrStream{}.handleInline().u32(2, 3, 0).handleDeferred(), 4},
	{"StatusA", scardIOCTLStatusA, ndrStream{}.handleInline().u32(0, 0xFFFFFFFF, 0).handleDeferred(), 52},
	{"StatusW", scardIOCTLStatusW, ndrStream{}.handleInline().u32(0, 0xFFFFFFFF, 0).handleDeferred(), 52},
	{"Transmit", scardIOCTLTransmit, ndrStream{}.handleInline().
		u32(ScardProtocolT1, 0, 0, 4, refC, 0, 0, 0xFFFFFFFF).handleDeferred().conformant([]byte{0, 0xB0, 0, 0}), 12},
	{"Control", scardIOCTLControl, ndrStream{}.handleInline().u32(1, 0, 0, 0, 0xFFFFFFFF).handleDeferred(), 8},
	{"GetAttrib", scardIOCTLGetAttrib, ndrStream{}.handleInline().u32(1, 0, 0xFFFFFFFF).handleDeferred(), 8},
}

// TestScardFailedReturns checks that a failed call still gets its whole
// return structure with every other field zero, both when the backend
// fails and when the request cannot be read.
func TestScardFailedReturns(t *testing.T) {
	for _, c := range scardCalls {
		t.Run(c.name, func(t *testing.T) {
			s := newScardHarness(t, &scardRecorder{rc: ScardENoSmartcard})
			got := s.call(c.ioctl, c.body)
			if want := zeroReturn(ScardENoSmartcard, c.zero).padded(); !bytes.Equal(got, want) {
				t.Errorf("backend failure reply\n got %x\nwant %x", got, want)
			}
			if n := len(s.backend.recorded()); n != 1 {
				t.Fatalf("%d backend calls, want 1", n)
			}
			got = s.call(c.ioctl, nil)
			if want := zeroReturn(ScardEInvalidParameter, c.zero).padded(); !bytes.Equal(got, want) {
				t.Errorf("truncated request reply\n got %x\nwant %x", got, want)
			}
			if n := len(s.backend.recorded()); n != 1 {
				t.Errorf("truncated request reached the backend: %q", s.backend.recorded())
			}
		})
	}
	// A Long_Return carries the code alone.
	s := newScardHarness(t, &scardRecorder{rc: ScardEInvalidHandle})
	s.expect(scardIOCTLReleaseContext, ndrStream{}.contextInline().contextDeferred(),
		ndrStream{}.u32(ScardEInvalidHandle), "ReleaseContext ctx=0xcd0001")
}

// TestScardBufferRules checks how each call's length-only flag and
// buffer size shape the data it returns.
func TestScardBufferRules(t *testing.T) {
	readers := []byte("R1\x00\x00")
	wide := utf16LE("R1\x00\x00")
	listW := func(lengthOnly, size uint32) ndrStream {
		return ndrStream{}.contextInline().u32(0, 0, lengthOnly, size).contextDeferred()
	}
	s := newScardHarness(t, &scardRecorder{readers: readers, out: []byte{1, 2, 3, 4, 5, 6}})
	call := fmt.Sprintf("ListReaders ctx=0xcd0001 groups=%q", []byte(nil))
	lengthOnly := ndrStream{}.u32(0, uint32(len(wide)), 0)
	s.expect(scardIOCTLListReadersW, listW(1, 3), lengthOnly, call)
	s.expect(scardIOCTLListReadersW, listW(0, 0), lengthOnly, call)
	s.expect(scardIOCTLListReadersW, listW(0, 3), zeroReturn(ScardEInsufficientBuffer, 8), call)
	s.expect(scardIOCTLListReadersW, listW(0, 4),
		ndrStream{}.u32(0, uint32(len(wide)), 0x00020001).conformant(wide), call)

	attrib := func(lengthOnly, size uint32) ndrStream {
		return ndrStream{}.handleInline().u32(7, lengthOnly, size).handleDeferred()
	}
	call = "GetAttrib handle=0xea0002 attr=0x7"
	s.expect(scardIOCTLGetAttrib, attrib(1, 0), ndrStream{}.u32(0, 6, 0), call)
	s.expect(scardIOCTLGetAttrib, attrib(0, 0), ndrStream{}.u32(0, 6, 0), call)
	s.expect(scardIOCTLGetAttrib, attrib(0, 5), zeroReturn(ScardEInsufficientBuffer, 8), call)

	// Control has no length-only size: a size of 0 is too small.
	control := func(lengthOnly, size uint32) ndrStream {
		return ndrStream{}.handleInline().u32(9, 0, 0, lengthOnly, size).handleDeferred()
	}
	call = "Control handle=0xea0002 code=0x9 in="
	s.expect(scardIOCTLControl, control(0, 0), zeroReturn(ScardEInsufficientBuffer, 8), call)
	s.expect(scardIOCTLControl, control(1, 0), ndrStream{}.u32(0, 6, 0), call)
	s.expect(scardIOCTLControl, control(0, 6), ndrStream{}.u32(0, 6, 0x00020001).conformant([]byte{1, 2, 3, 4, 5, 6}), call)
}

// TestScardStatusAndTransmitRules checks the length-only flag of Status,
// whose other fields still come back, and Transmit's receive size.
func TestScardStatusAndTransmitRules(t *testing.T) {
	recvPCI := binary.LittleEndian.AppendUint32(nil, ScardProtocolT0)
	recvPCI = binary.LittleEndian.AppendUint32(recvPCI, 8)
	s := newScardHarness(t, &scardRecorder{
		status:  ScardReaderState{Reader: "R1", CurrentState: 2, EventState: ScardProtocolT0},
		recvPCI: recvPCI, recv: []byte{0x90, 0x00, 0x61, 0x10, 0x55},
	})
	s.expect(scardIOCTLStatusA, ndrStream{}.handleInline().u32(0, 0, 0).handleDeferred(),
		ndrStream{}.u32(0, 4, 0, 2, ScardProtocolT0).raw(make([]byte, 32)).u32(0), "Status handle=0xea0002")
	s.expect(scardIOCTLStatusW, ndrStream{}.handleInline().u32(0, 3, 0).handleDeferred(),
		zeroReturn(ScardEInsufficientBuffer, 52), "Status handle=0xea0002")

	transmit := func(lengthOnly, size uint32) ndrStream {
		return ndrStream{}.handleInline().u32(ScardProtocolT0, 0, 0, 4, refC, 0, lengthOnly, size).
			handleDeferred().conformant([]byte{0, 0xC0, 0, 0})
	}
	call := "Transmit handle=0xea0002 pci=0100000008000000 apdu=00c00000"
	s.expect(scardIOCTLTransmit, transmit(0, 4), zeroReturn(ScardEInsufficientBuffer, 12), call)
	s.expect(scardIOCTLTransmit, transmit(1, 0),
		ndrStream{}.u32(0, 0x00020001, 5, 0).u32(ScardProtocolT0, 0, 0), call)
}

// TestScardReturnLimits checks that data longer than the IDL lets a
// return carry fails with SCARD_E_INSUFFICIENT_BUFFER, whatever size
// the server asked for.
func TestScardReturnLimits(t *testing.T) {
	s := newScardHarness(t, &scardRecorder{out: make([]byte, 66561)})
	s.expect(scardIOCTLControl, ndrStream{}.handleInline().u32(9, 0, 0, 0, 0xFFFFFFFF).handleDeferred(),
		zeroReturn(ScardEInsufficientBuffer, 8), "Control handle=0xea0002 code=0x9 in=")
	s.backend.out = make([]byte, 65537)
	s.expect(scardIOCTLGetAttrib, ndrStream{}.handleInline().u32(7, 0, 0xFFFFFFFF).handleDeferred(),
		zeroReturn(ScardEInsufficientBuffer, 8), "GetAttrib handle=0xea0002 attr=0x7")
}

// TestNDRWireLengths reads counts from 2^31 up, which wrap a 32-bit
// int, through each reader that takes a length from the wire.
func TestNDRWireLengths(t *testing.T) {
	for _, n := range []uint32{25, 0x80000000, 0xFFFFFFFC, 0xFFFFFFFF} {
		body := append(make([]byte, ndrHeaderLen), ndrStream{}.u32(n, 0, n, n).raw([]byte("abcdefgh"))...)
		for name, read := range map[string]func(r *ndr){
			"readBytes":      func(r *ndr) { r.readBytes(n) },
			"skipConformant": func(r *ndr) { r.skipConformant(n) },
			"readString A":   func(r *ndr) { r.readString(false) },
			"readString W":   func(r *ndr) { r.readString(true) },
			"context":        func(r *ndr) { r.readContextDeferred(n) },
		} {
			func() {
				defer func() {
					if v := recover(); v != nil {
						t.Errorf("%s of %#x panicked: %v", name, n, v)
					}
				}()
				r := ndrRead(body)
				read(&r)
				if r.ok() {
					t.Errorf("%s of %#x read past the end", name, n)
				}
			}()
		}
	}
}

// TestNDRShortFields reads a context shorter than its 4 bytes and a
// reader state whose ATR length passes its 36-byte array.
func TestNDRShortFields(t *testing.T) {
	defer func() {
		if v := recover(); v != nil {
			t.Errorf("panicked: %v", v)
		}
	}()
	r := ndrRead(append(make([]byte, ndrHeaderLen), ndrStream{}.u32(2).raw([]byte{1, 2})...))
	if r.readContextDeferred(2); r.ok() {
		t.Error("read a 2-byte context")
	}
	body := ndrStream{}.u32(1, 0, ScardStatePresent, 0, 37).raw(make([]byte, 36))
	r = ndrRead(append(make([]byte, ndrHeaderLen), body...))
	states := r.readReaderStates(1, false)
	if !r.ok() || len(states) != 1 || states[0].ATR != nil || states[0].CurrentState != ScardStatePresent {
		t.Errorf("reader state with a 37-byte ATR = %v, ok %v; want present without ATR", states, r.ok())
	}
}

// TestScardCallRanges checks that calls past the IDL's ranges for PCI
// extra bytes and APDUs fail before the backend.
func TestScardCallRanges(t *testing.T) {
	s := newScardHarness(t, &scardRecorder{})
	apdu := make([]byte, 66561)
	s.expect(scardIOCTLTransmit, ndrStream{}.handleInline().
		u32(ScardProtocolT1, 1025, refB, 4, refC, 0, 0, 0xFFFFFFFF).handleDeferred().
		conformant(make([]byte, 1025)).conformant([]byte{0, 0xB0, 0, 0}), zeroReturn(ScardEInvalidParameter, 12))
	s.expect(scardIOCTLTransmit, ndrStream{}.handleInline().
		u32(ScardProtocolT1, 0, 0, 66561, refC, 0, 0, 0xFFFFFFFF).handleDeferred().conformant(apdu),
		zeroReturn(ScardEInvalidParameter, 12))
	s.expect(scardIOCTLControl, ndrStream{}.handleInline().u32(1, 66561, refB, 0, 0xFFFFFFFF).
		handleDeferred().conformant(apdu), zeroReturn(ScardEInvalidParameter, 8))
}

// TestScardWireLengths sends requests whose lengths wrap a 32-bit int
// and checks that they fail without reaching the backend.
func TestScardWireLengths(t *testing.T) {
	s := newScardHarness(t, &scardRecorder{})
	s.expect(scardIOCTLListReadersA, ndrStream{}.contextInline().u32(0x80000000, refB, 0, 0xFFFFFFFF).
		contextDeferred().u32(0x80000000).raw([]byte("abcd")), zeroReturn(ScardEInvalidParameter, 8))
	s.expect(scardIOCTLTransmit, ndrStream{}.handleInline().
		u32(ScardProtocolT1, 0xFFFFFFF8, refB, 4, refC, 0, 0, 0xFFFFFFFF).handleDeferred().
		u32(0xFFFFFFF8).conformant([]byte{0, 0xB0, 0, 0}), zeroReturn(ScardEInvalidParameter, 12))
	s.expect(scardIOCTLControl, ndrStream{}.handleInline().u32(1, 0x80000000, refB, 0, 0xFFFFFFFF).
		handleDeferred().u32(0x80000000).raw([]byte("abcd")), zeroReturn(ScardEInvalidParameter, 8))
}

// TestScardReaderNameNull checks that a reader name ends at its first
// null, as for a C caller, so no backend sees the bytes after it.
func TestScardReaderNameNull(t *testing.T) {
	s := newScardHarness(t, &scardRecorder{})
	want := ndrStream{}.u32(0, 4, 0x00020001, 4, 0x00020002, 0, 4, testCtx, 4, testHandle)
	for _, wide := range []bool{false, true} {
		call := ndrStream{}.u32(refB).contextInline().u32(2, 3)
		ioctl := scardIOCTLConnectA
		if wide {
			ioctl = scardIOCTLConnectW
			call = call.wstring("Reader A\x00other")
		} else {
			call = call.astring("Reader A\x00other")
		}
		s.expect(ioctl, call.contextDeferred(), want, `Connect ctx=0xcd0001 reader="Reader A" share=2 protocols=0x3`)
	}
}

// TestScardReaderStateCount checks that GetStatusChange refuses more
// than 11 reader states, or a count without its array.
func TestScardReaderStateCount(t *testing.T) {
	s := newScardHarness(t, &scardRecorder{})
	// Twelve complete states, which only the count refuses.
	twelve := ndrStream{}.contextInline().u32(0, 12, refB).contextDeferred().u32(12)
	for range 12 {
		twelve = twelve.u32(0, 0, 0, 0).raw(make([]byte, 36))
	}
	// A state after a NULL array pointer.
	orphan := ndrStream{}.contextInline().u32(0, 1, 0).contextDeferred().u32(1, 0, 0, 0, 0).raw(make([]byte, 36))
	for _, call := range []ndrStream{twelve, orphan} {
		s.expect(scardIOCTLGetStatusChangeW, call, zeroReturn(ScardEInvalidParameter, 8))
	}
}

// TestScardTransmitWithoutAPDU checks that a Transmit without a command
// fails before the backend, which may index the buffer.
func TestScardTransmitWithoutAPDU(t *testing.T) {
	s := newScardHarness(t, &scardRecorder{})
	for _, call := range []ndrStream{
		ndrStream{}.handleInline().u32(ScardProtocolT1, 0, 0, 0, 0, 0, 0, 0xFFFFFFFF).handleDeferred(),
		ndrStream{}.handleInline().u32(ScardProtocolT1, 0, 0, 0, refC, 0, 0, 0xFFFFFFFF).handleDeferred().u32(0),
	} {
		s.expect(scardIOCTLTransmit, call, zeroReturn(ScardEInvalidParameter, 12))
	}
}

// TestScardCloseClosesBackend checks that closing the device cancels
// its established contexts and closes the backend once, even when the
// handler closes it from two goroutines.
func TestScardCloseClosesBackend(t *testing.T) {
	s := newScardHarness(t, &scardRecorder{})
	s.call(scardIOCTLEstablishContext, ndrStream{}.u32(ScardScopeSystem))
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(s.dev.Close)
	}
	wg.Wait()
	if s.backend.closed != 1 {
		t.Errorf("backend closed %d times, want 1", s.backend.closed)
	}
	if got := s.backend.recorded(); fmt.Sprint(got) != "[EstablishContext scope=2 Cancel ctx=0xcd0001]" {
		t.Errorf("backend calls %q, want the context cancelled", got)
	}
}

// TestScardCloseSkipsReleased checks that closing the device leaves a
// context the server released alone.
func TestScardCloseSkipsReleased(t *testing.T) {
	s := newScardHarness(t, &scardRecorder{})
	s.call(scardIOCTLEstablishContext, ndrStream{}.u32(ScardScopeSystem))
	s.call(scardIOCTLReleaseContext, ndrStream{}.contextInline().contextDeferred())
	s.dev.Close()
	if got := fmt.Sprint(s.backend.recorded()); got != "[EstablishContext scope=2 ReleaseContext ctx=0xcd0001]" {
		t.Errorf("backend calls %s, want no Cancel", got)
	}
}

// TestScardBlockingCallLimit holds 32 GetStatusChange calls in the
// backend and checks that a 33rd fails at once with
// SCARD_E_SERVER_TOO_BUSY, and that the held ones then complete.
func TestScardBlockingCallLimit(t *testing.T) {
	block := make(chan struct{})
	s := newScardHarness(t, &scardRecorder{block: block})
	call := scardPayload(scardIOCTLGetStatusChangeW, ndrStream{}.contextInline().u32(0, 0, 0).contextDeferred())
	held := map[uint32]bool{}
	for range 32 {
		held[s.send(call)] = true
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(s.backend.recorded()) < 32 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := len(s.backend.recorded()); n != 32 {
		t.Fatalf("%d calls reached the backend, want 32", n)
	}
	busy := s.send(call)
	if got, want := s.reply(busy), zeroReturn(0x80100031, 8).padded(); !bytes.Equal(got, want) {
		t.Errorf("33rd call reply %x, want %x", got, want)
	}
	close(block)
	for range 32 {
		select {
		case pdu := <-s.sent:
			id := binary.LittleEndian.Uint32(pdu[8:12])
			if !held[id] {
				t.Fatalf("completion for request %d, which was not held", id)
			}
			delete(held, id)
		case <-time.After(5 * time.Second):
			t.Fatalf("%d held calls never completed", len(held))
		}
	}
	// Their slots are free again.
	s.expect(scardIOCTLGetStatusChangeW, ndrStream{}.contextInline().u32(0, 0, 0).contextDeferred(),
		ndrStream{}.u32(0, 0, 0), "GetStatusChange ctx=0xcd0001 timeout=0 states=[]")
}
