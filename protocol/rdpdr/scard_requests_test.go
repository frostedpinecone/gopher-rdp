package rdpdr

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"
	"unicode/utf16"
)

// ndrStream is an NDR request or reply body, built field by field from
// the MS-RDPESC IDL rather than with the code's own encoder.
type ndrStream []byte

// u32 appends unsigned longs.
func (s ndrStream) u32(vs ...uint32) ndrStream {
	for _, v := range vs {
		s = binary.LittleEndian.AppendUint32(s, v)
	}
	return s
}

// raw appends b and pads it to a multiple of 4 bytes.
func (s ndrStream) raw(b []byte) ndrStream {
	s = append(s, b...)
	for len(s)%4 != 0 {
		s = append(s, 0)
	}
	return s
}

// conformant appends a conformant byte array: MaximumCount, then b.
func (s ndrStream) conformant(b []byte) ndrStream {
	return s.u32(uint32(len(b))).raw(b)
}

// astring appends a [string] char* referent: MaximumCount, Offset and
// ActualCount, each counting the terminating null, then the characters.
func (s ndrStream) astring(str string) ndrStream {
	n := uint32(len(str) + 1)
	return s.u32(n, 0, n).raw(append([]byte(str), 0))
}

// wstring appends a [string] wchar_t* referent like astring, counting
// UTF-16 code units.
func (s ndrStream) wstring(str string) ndrStream {
	b := utf16LE(str + "\x00")
	n := uint32(len(b) / 2)
	return s.u32(n, 0, n).raw(b)
}

// utf16LE encodes str as UTF-16LE without adding a terminator.
func utf16LE(str string) []byte {
	var b []byte
	for _, u := range utf16.Encode([]rune(str)) {
		b = binary.LittleEndian.AppendUint16(b, u)
	}
	return b
}

// padded returns s padded to a multiple of 8 bytes, as a type
// serialization stream's body is.
func (s ndrStream) padded() []byte {
	b := bytes.Clone(s)
	for len(b)%8 != 0 {
		b = append(b, 0)
	}
	return b
}

// Referent IDs the tests' requests use, distinct from the client's own.
const (
	refA uint32 = 0x00020000 + 4*iota
	refB
	refC
	refD
)

// The context and card handle the recording backend hands out.
const (
	testCtx    uint32 = 0x00CD0001
	testHandle uint32 = 0x00EA0002
)

// contextInline is REDIR_SCARDCONTEXT's inline part for testCtx.
func (s ndrStream) contextInline() ndrStream { return s.u32(4, refA) }

// contextDeferred is REDIR_SCARDCONTEXT's referent for testCtx.
func (s ndrStream) contextDeferred() ndrStream { return s.u32(4, testCtx) }

// handleInline is REDIR_SCARDHANDLE's inline part.
func (s ndrStream) handleInline() ndrStream { return s.u32(4, refA, 4, refB) }

// handleDeferred is REDIR_SCARDHANDLE's referents: context, then handle.
func (s ndrStream) handleDeferred() ndrStream { return s.u32(4, testCtx, 4, testHandle) }

// scardRecorder is a smart card backend that records each call and
// returns configured results.
type scardRecorder struct {
	mu      sync.Mutex
	calls   []string
	closed  int
	rc      uint32
	readers []byte
	states  []ScardReaderState
	proto   uint32
	status  ScardReaderState
	recvPCI []byte
	recv    []byte
	out     []byte
	// block, when set, holds GetStatusChange and Connect until closed.
	block chan struct{}
}

// record notes one call.
func (r *scardRecorder) record(format string, args ...any) uint32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, fmt.Sprintf(format, args...))
	return r.rc
}

// recorded returns the calls so far.
func (r *scardRecorder) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

// wait holds a blocking call while block is set.
func (r *scardRecorder) wait() {
	if r.block != nil {
		<-r.block
	}
}

// EstablishContext records the scope and returns testCtx.
func (r *scardRecorder) EstablishContext(scope uint32) (uint32, uint32) {
	return testCtx, r.record("EstablishContext scope=%d", scope)
}

// ReleaseContext records the context.
func (r *scardRecorder) ReleaseContext(ctx uint32) uint32 {
	return r.record("ReleaseContext ctx=%#x", ctx)
}

// IsValidContext records the context.
func (r *scardRecorder) IsValidContext(ctx uint32) uint32 {
	return r.record("IsValidContext ctx=%#x", ctx)
}

// ListReaders records the groups and returns the configured readers.
func (r *scardRecorder) ListReaders(ctx uint32, groups []byte) ([]byte, uint32) {
	return r.readers, r.record("ListReaders ctx=%#x groups=%q", ctx, groups)
}

// GetStatusChange records the states asked about and returns the
// configured ones.
func (r *scardRecorder) GetStatusChange(ctx, timeout uint32, states []ScardReaderState) ([]ScardReaderState, uint32) {
	rc := r.record("GetStatusChange ctx=%#x timeout=%d states=%v", ctx, timeout, states)
	r.wait()
	return r.states, rc
}

// Connect records its arguments and returns testHandle.
func (r *scardRecorder) Connect(ctx uint32, reader string, shareMode, protocols uint32) (uint32, uint32, uint32) {
	rc := r.record("Connect ctx=%#x reader=%q share=%d protocols=%#x", ctx, reader, shareMode, protocols)
	r.wait()
	return testHandle, r.proto, rc
}

// Disconnect records its arguments.
func (r *scardRecorder) Disconnect(handle, disposition uint32) uint32 {
	return r.record("Disconnect handle=%#x disposition=%d", handle, disposition)
}

// Reconnect records its arguments and returns the configured protocol.
func (r *scardRecorder) Reconnect(handle, shareMode, protocols, initialization uint32) (uint32, uint32) {
	return r.proto, r.record("Reconnect handle=%#x share=%d protocols=%#x init=%d",
		handle, shareMode, protocols, initialization)
}

// BeginTransaction records the handle.
func (r *scardRecorder) BeginTransaction(handle uint32) uint32 {
	return r.record("BeginTransaction handle=%#x", handle)
}

// EndTransaction records its arguments.
func (r *scardRecorder) EndTransaction(handle, disposition uint32) uint32 {
	return r.record("EndTransaction handle=%#x disposition=%d", handle, disposition)
}

// Status records the handle and returns the configured status.
func (r *scardRecorder) Status(handle uint32) (string, uint32, uint32, []byte, uint32) {
	rc := r.record("Status handle=%#x", handle)
	return r.status.Reader, r.status.CurrentState, r.status.EventState, r.status.ATR, rc
}

// Transmit records the PCI and APDU and returns the configured reply.
func (r *scardRecorder) Transmit(handle uint32, sendPCI, sendBuf []byte) ([]byte, []byte, uint32) {
	return r.recvPCI, r.recv, r.record("Transmit handle=%#x pci=%x apdu=%x", handle, sendPCI, sendBuf)
}

// Control records its arguments and returns the configured output.
func (r *scardRecorder) Control(handle, code uint32, in []byte) ([]byte, uint32) {
	return r.out, r.record("Control handle=%#x code=%#x in=%x", handle, code, in)
}

// GetAttrib records its arguments and returns the configured output.
func (r *scardRecorder) GetAttrib(handle, attr uint32) ([]byte, uint32) {
	return r.out, r.record("GetAttrib handle=%#x attr=%#x", handle, attr)
}

// Cancel records the context.
func (r *scardRecorder) Cancel(ctx uint32) uint32 {
	return r.record("Cancel ctx=%#x", ctx)
}

// Close counts the calls.
func (r *scardRecorder) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed++
	return nil
}

// scardHarness sends IOCTLs to a smart card device and collects its
// completions.
type scardHarness struct {
	t       *testing.T
	backend *scardRecorder
	dev     *SmartcardDevice
	h       *Handler
	sent    chan []byte
	nextID  uint32
}

// newScardHarness returns a harness for a device on backend.
func newScardHarness(t *testing.T, backend *scardRecorder) *scardHarness {
	t.Helper()
	s := &scardHarness{t: t, backend: backend, sent: make(chan []byte, 64)}
	s.h = NewHandler(func(pdu []byte) error {
		s.sent <- bytes.Clone(pdu)
		return nil
	}, slog.New(slog.DiscardHandler), "PC")
	s.dev = NewSmartcardDevice(7, backend, slog.New(slog.DiscardHandler))
	return s
}

// scardPayload wraps an NDR body in a DR_CONTROL_REQ payload: the
// lengths, the IOCTL code, 20 bytes of padding, then a type
// serialization stream with literal headers.
func scardPayload(ioctl uint32, body ndrStream) []byte {
	b := body.padded()
	var p []byte
	p = binary.LittleEndian.AppendUint32(p, 2048)
	p = binary.LittleEndian.AppendUint32(p, uint32(16+len(b)))
	p = binary.LittleEndian.AppendUint32(p, ioctl)
	p = append(p, make([]byte, 20)...)
	p = append(p, 0x01, 0x10, 0x08, 0x00, 0xCC, 0xCC, 0xCC, 0xCC)
	p = binary.LittleEndian.AppendUint32(p, uint32(len(b)))
	p = append(p, 0, 0, 0, 0)
	return append(p, b...)
}

// send issues one IOCTL with raw payload p.
func (s *scardHarness) send(p []byte) uint32 {
	s.nextID++
	s.dev.HandleIRP(s.h, &IORequest{
		DeviceID: 7, CompletionID: s.nextID, MajorFn: IrpDeviceControl, Payload: p,
	})
	return s.nextID
}

// reply waits for the completion of request id and returns the body of
// its NDR stream, checking the headers on the way.
func (s *scardHarness) reply(id uint32) []byte {
	s.t.Helper()
	select {
	case pdu := <-s.sent:
		return s.checkCompletion(pdu, id)
	case <-time.After(5 * time.Second):
		s.t.Fatalf("no completion for request %d after 5 s", id)
		return nil
	}
}

// checkCompletion checks a DR_DEVICE_IOCOMPLETION's header and NDR
// stream headers and returns the stream's body.
func (s *scardHarness) checkCompletion(pdu []byte, id uint32) []byte {
	s.t.Helper()
	if len(pdu) < 36 {
		s.t.Fatalf("completion of %d bytes: %x", len(pdu), pdu)
		return nil
	}
	le := binary.LittleEndian
	if dev, cid, status := le.Uint32(pdu[4:]), le.Uint32(pdu[8:]), le.Uint32(pdu[12:]); dev != 7 || cid != id || status != StatusSuccess {
		s.t.Fatalf("completion device %d id %d status %#x, want 7, %d, success", dev, cid, status, id)
	}
	stream := pdu[20:]
	if n := le.Uint32(pdu[16:]); int(n) != len(stream) {
		s.t.Fatalf("OutputBufferLength %d for %d bytes", n, len(stream))
	}
	if !bytes.Equal(stream[:8], []byte{0x01, 0x10, 0x08, 0x00, 0xCC, 0xCC, 0xCC, 0xCC}) {
		s.t.Fatalf("common type header %x", stream[:8])
	}
	body := stream[16:]
	if n := le.Uint32(stream[8:]); int(n) != len(body) || len(body)%8 != 0 {
		s.t.Fatalf("ObjectBufferLength %d for a %d-byte body", n, len(body))
	}
	return body
}

// call sends an IOCTL with body and returns the reply's body.
func (s *scardHarness) call(ioctl uint32, body ndrStream) []byte {
	s.t.Helper()
	return s.reply(s.send(scardPayload(ioctl, body)))
}

// expect sends an IOCTL and checks its reply and the backend calls.
func (s *scardHarness) expect(ioctl uint32, body, want ndrStream, calls ...string) {
	s.t.Helper()
	before := len(s.backend.recorded())
	if got := s.call(ioctl, body); !bytes.Equal(got, want.padded()) {
		s.t.Errorf("IOCTL %#x reply\n got %x\nwant %x", ioctl, got, want.padded())
	}
	got := s.backend.recorded()[before:]
	if fmt.Sprint(got) != fmt.Sprint(calls) {
		s.t.Errorf("IOCTL %#x backend calls\n got %q\nwant %q", ioctl, got, calls)
	}
}

// TestScardContextCalls checks EstablishContext and the calls that
// take only a context.
func TestScardContextCalls(t *testing.T) {
	s := newScardHarness(t, &scardRecorder{})
	s.expect(scardIOCTLEstablishContext, ndrStream{}.u32(ScardScopeSystem),
		ndrStream{}.u32(0, 4, 0x00020001, 4, testCtx), "EstablishContext scope=2")
	ctxCall := ndrStream{}.contextInline().contextDeferred()
	s.expect(scardIOCTLIsValidContext, ctxCall, ndrStream{}.u32(0), "IsValidContext ctx=0xcd0001")
	s.expect(scardIOCTLCancel, ctxCall, ndrStream{}.u32(0), "Cancel ctx=0xcd0001")
	s.expect(scardIOCTLReleaseContext, ctxCall, ndrStream{}.u32(0), "ReleaseContext ctx=0xcd0001")
	s.expect(scardIOCTLAccessStarted, ndrStream{}.u32(0), ndrStream{}.u32(0))
}

// TestScardListReaders checks both variants with the groups of the
// specification's example, which a Windows server sends.
func TestScardListReaders(t *testing.T) {
	readers := []byte("Reader A\x00Reader B\x00\x00")
	s := newScardHarness(t, &scardRecorder{readers: readers})
	groups := []byte("SCard$DefaultReaders\x00\x00")
	call := ndrStream{}.contextInline().u32(uint32(len(groups)), refB, 0, 0xFFFFFFFF).
		contextDeferred().conformant(groups)
	s.expect(scardIOCTLListReadersA, call,
		ndrStream{}.u32(0, uint32(len(readers)), 0x00020001).conformant(readers),
		fmt.Sprintf("ListReaders ctx=0xcd0001 groups=%q", groups))

	wide := utf16LE(string(readers))
	wgroups := utf16LE(string(groups))
	call = ndrStream{}.contextInline().u32(uint32(len(wgroups)), refB, 0, 0xFFFFFFFF).
		contextDeferred().conformant(wgroups)
	s.expect(scardIOCTLListReadersW, call,
		ndrStream{}.u32(0, uint32(len(wide)), 0x00020001).conformant(wide),
		fmt.Sprintf("ListReaders ctx=0xcd0001 groups=%q", wgroups))
}

// readerStatesCall builds a GetStatusChange call for two readers: the
// first with the ATR atr, the second with none.
func readerStatesCall(wide bool, atr []byte) ndrStream {
	common := func(cur uint32, a []byte) ndrStream {
		var rgb [36]byte
		copy(rgb[:], a)
		return ndrStream{}.u32(cur, 0, uint32(len(a))).raw(rgb[:])
	}
	s := ndrStream{}.contextInline().u32(1500, 2, refB).contextDeferred().
		u32(2, refC)
	s = append(s, common(ScardStatePresent, atr)...)
	s = s.u32(refD)
	s = append(s, common(ScardStateEmpty, nil)...)
	for _, name := range []string{"Reader A", "Reader \u00e9"} {
		if wide {
			s = s.wstring(name)
		} else {
			s = s.astring(name)
		}
	}
	return s
}

// TestScardGetStatusChange checks both variants: the reader states
// the backend receives and the ones the reply carries.
func TestScardGetStatusChange(t *testing.T) {
	atr := []byte{0x3B, 0x8F, 0x80, 0x01}
	result := []ScardReaderState{
		{Reader: "Reader A", CurrentState: ScardStatePresent, EventState: ScardStatePresent | ScardStateChanged, ATR: atr},
		{Reader: "Reader \u00e9", CurrentState: ScardStateEmpty, EventState: ScardStateEmpty},
	}
	s := newScardHarness(t, &scardRecorder{states: result})
	var rgb [36]byte
	copy(rgb[:], atr)
	want := ndrStream{}.u32(0, 2, 0x00020001, 2).
		u32(ScardStatePresent, ScardStatePresent|ScardStateChanged, 4).raw(rgb[:]).
		u32(ScardStateEmpty, ScardStateEmpty, 0).raw(make([]byte, 36))
	for _, wide := range []bool{false, true} {
		ioctl := scardIOCTLGetStatusChangeA
		name := "Reader \u00e9"
		if wide {
			ioctl = scardIOCTLGetStatusChangeW
		} else {
			// The A variant passes the server's bytes through.
			name = "Reader \u00e9"
		}
		s.expect(ioctl, readerStatesCall(wide, atr), want, fmt.Sprintf(
			"GetStatusChange ctx=0xcd0001 timeout=1500 states=[{Reader A 32 0 [59 143 128 1]} {%s 16 0 []}]", name))
	}
}

// TestScardConnect checks both variants and the handle in the reply.
func TestScardConnect(t *testing.T) {
	s := newScardHarness(t, &scardRecorder{proto: ScardProtocolT1})
	want := ndrStream{}.u32(0, 4, 0x00020001, 4, 0x00020002, ScardProtocolT1, 4, testCtx, 4, testHandle)
	for _, wide := range []bool{false, true} {
		call := ndrStream{}.u32(refB).contextInline().u32(ScardShareShared, ScardProtocolT0|ScardProtocolT1)
		ioctl := scardIOCTLConnectA
		if wide {
			ioctl = scardIOCTLConnectW
			call = call.wstring("Reader \u00e9")
		} else {
			call = call.astring("Reader A")
		}
		call = call.contextDeferred()
		reader := map[bool]string{false: "Reader A", true: "Reader \u00e9"}[wide]
		s.expect(ioctl, call, want,
			fmt.Sprintf("Connect ctx=0xcd0001 reader=%q share=2 protocols=0x3", reader))
	}
}

// TestScardHandleCalls checks the calls that take a card handle and
// return a code or a protocol.
func TestScardHandleCalls(t *testing.T) {
	s := newScardHarness(t, &scardRecorder{proto: ScardProtocolT0})
	s.expect(scardIOCTLReconnect,
		ndrStream{}.handleInline().u32(ScardShareExclusive, ScardProtocolT0, ScardResetCard).handleDeferred(),
		ndrStream{}.u32(0, ScardProtocolT0), "Reconnect handle=0xea0002 share=1 protocols=0x1 init=1")
	disposition := ndrStream{}.handleInline().u32(ScardUnpowerCard).handleDeferred()
	s.expect(scardIOCTLBeginTransaction, disposition, ndrStream{}.u32(0), "BeginTransaction handle=0xea0002")
	s.expect(scardIOCTLEndTransaction, disposition, ndrStream{}.u32(0), "EndTransaction handle=0xea0002 disposition=2")
	s.expect(scardIOCTLDisconnect, disposition, ndrStream{}.u32(0), "Disconnect handle=0xea0002 disposition=2")
}

// TestScardStatus checks both variants: the reader name goes back as a
// multi-string and the ATR in a 32-byte array.
func TestScardStatus(t *testing.T) {
	atr := []byte{0x3B, 0x02, 0x14, 0x50}
	s := newScardHarness(t, &scardRecorder{status: ScardReaderState{
		Reader: "Reader \u00e9", CurrentState: 6, EventState: ScardProtocolT1, ATR: atr,
	}})
	var pb [32]byte
	copy(pb[:], atr)
	call := ndrStream{}.handleInline().u32(0, 0xFFFFFFFF, 32).handleDeferred()
	for _, wide := range []bool{false, true} {
		ioctl := scardIOCTLStatusA
		names := []byte("Reader \u00e9\x00\x00")
		if wide {
			ioctl = scardIOCTLStatusW
			names = utf16LE("Reader \u00e9\x00\x00")
		}
		want := ndrStream{}.u32(0, uint32(len(names)), 0x00020001, 6, ScardProtocolT1).
			raw(pb[:]).u32(4).conformant(names)
		s.expect(ioctl, call, want, "Status handle=0xea0002")
	}
}

// TestScardTransmit checks a Transmit with extra PCI bytes on both
// sides: the backend gets the protocol and the APDU, and the reply
// carries the receive PCI's protocol and the response.
func TestScardTransmit(t *testing.T) {
	recvPCI := binary.LittleEndian.AppendUint32(nil, ScardProtocolT1)
	recvPCI = binary.LittleEndian.AppendUint32(recvPCI, 8)
	s := newScardHarness(t, &scardRecorder{recvPCI: recvPCI, recv: []byte{0x6F, 0x10, 0x90, 0x00, 0x01}})
	apdu := []byte{0x00, 0xA4, 0x04, 0x00, 0x00}
	call := ndrStream{}.handleInline().
		u32(ScardProtocolT1, 3, refC, uint32(len(apdu)), refD, refB, 0, 0xFFFFFFFF).
		handleDeferred().conformant([]byte{0xE1, 0xE2, 0xE3}).conformant(apdu).
		u32(ScardProtocolT1, 2, refC).conformant([]byte{0xF1, 0xF2})
	want := ndrStream{}.u32(0, 0x00020001, 5, 0x00020002).
		u32(ScardProtocolT1, 0, 0).conformant([]byte{0x6F, 0x10, 0x90, 0x00, 0x01})
	s.expect(scardIOCTLTransmit, call, want, "Transmit handle=0xea0002 pci=0200000008000000 apdu=00a4040000")
}

// TestScardControlAndAttrib checks Control and GetAttrib.
func TestScardControlAndAttrib(t *testing.T) {
	s := newScardHarness(t, &scardRecorder{out: []byte{1, 2, 3, 4, 5, 6}})
	want := ndrStream{}.u32(0, 6, 0x00020001).conformant([]byte{1, 2, 3, 4, 5, 6})
	s.expect(scardIOCTLControl,
		ndrStream{}.handleInline().u32(0x00313520, 3, refC, 0, 2048).handleDeferred().conformant([]byte{9, 8, 7}),
		want, "Control handle=0xea0002 code=0x313520 in=090807")
	s.expect(scardIOCTLGetAttrib,
		ndrStream{}.handleInline().u32(0x00090303, 0, 0xFFFFFFFF).handleDeferred(),
		want, "GetAttrib handle=0xea0002 attr=0x90303")
}

// TestScardUnsupportedIOCTL checks that an IOCTL the device does not
// implement gets SCARD_F_INTERNAL_ERROR without reaching the backend.
func TestScardUnsupportedIOCTL(t *testing.T) {
	s := newScardHarness(t, &scardRecorder{})
	s.expect(scardIOCTLGetReaderIcon, ndrStream{}.contextInline().contextDeferred(),
		ndrStream{}.u32(ScardFInternalError))
}
