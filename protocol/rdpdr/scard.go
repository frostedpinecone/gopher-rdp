// Smart card redirection device (MS-RDPESC). Every smart card IRP is an
// IRP_MJ_DEVICE_CONTROL carrying an SCARD IOCTL whose call and return use
// NDR type serialization (MS-RPCE 2.2.6); the device hands each call to a
// ScardBackend.

package rdpdr

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
)

// SCARD IOCTL codes (MS-RDPESC 3.1.4): CTL_CODE(FILE_DEVICE_SMARTCARD,
// function, METHOD_BUFFERED, FILE_ANY_ACCESS), so 0x00090000 | function<<2.
const (
	scardIOCTLEstablishContext uint32 = 0x00090014
	scardIOCTLReleaseContext   uint32 = 0x00090018
	scardIOCTLIsValidContext   uint32 = 0x0009001C
	scardIOCTLListReadersA     uint32 = 0x00090028
	scardIOCTLListReadersW     uint32 = 0x0009002C
	scardIOCTLGetStatusChangeA uint32 = 0x000900A0
	scardIOCTLGetStatusChangeW uint32 = 0x000900A4
	scardIOCTLCancel           uint32 = 0x000900A8
	scardIOCTLConnectA         uint32 = 0x000900AC
	scardIOCTLConnectW         uint32 = 0x000900B0
	scardIOCTLReconnect        uint32 = 0x000900B4
	scardIOCTLDisconnect       uint32 = 0x000900B8
	scardIOCTLBeginTransaction uint32 = 0x000900BC
	scardIOCTLEndTransaction   uint32 = 0x000900C0
	scardIOCTLState            uint32 = 0x000900C4
	scardIOCTLStatusA          uint32 = 0x000900C8
	scardIOCTLStatusW          uint32 = 0x000900CC
	scardIOCTLTransmit         uint32 = 0x000900D0
	scardIOCTLControl          uint32 = 0x000900D4
	scardIOCTLGetAttrib        uint32 = 0x000900D8
	scardIOCTLAccessStarted    uint32 = 0x000900E0
	scardIOCTLGetTransmitCount uint32 = 0x00090100
	scardIOCTLGetReaderIcon    uint32 = 0x00090104
	scardIOCTLGetDeviceTypeID  uint32 = 0x00090108
)

// Limits from the MS-RDPESC IDL's range attributes.
const (
	scardMaxReaderStates = 11    // GetStatusChange_Call.cReaders
	scardMaxPCIExtra     = 1024  // SCardIO_Request.cbExtraBytes
	scardMaxAPDU         = 66560 // Transmit and Control buffers
	scardMaxString       = 65536 // multi-strings and attributes
)

// maxScardWaits bounds reader waits and calls queued behind them together.
const maxScardWaits = 32

// --- NDR type serialization (MS-RPCE 2.2.6) ---

// ndrHeaderLen is the length of the common and private type
// serialization headers before an NDR body.
const ndrHeaderLen = 16

// ndrCommonTypeHeader is the fixed 8-byte Common Type Header.
var ndrCommonTypeHeader = [8]byte{0x01, 0x10, 0x08, 0x00, 0xCC, 0xCC, 0xCC, 0xCC}

// ndr reads an NDR body: first each structure's inline fields and
// referent IDs, then the referents in the order their pointers came.
type ndr struct {
	b   []byte
	off int
	err bool
}

// ndrRead returns a reader for the body after data's type
// serialization headers.
func ndrRead(data []byte) ndr {
	if len(data) < ndrHeaderLen {
		return ndr{err: true}
	}
	return ndr{b: data, off: ndrHeaderLen}
}

// ok reports whether every read so far found its bytes.
func (r *ndr) ok() bool { return !r.err }

// take returns the next n bytes, or nil once fewer are left. A length
// from the wire stays 64-bit until it has been checked, so that it
// cannot wrap on 32-bit builds.
func (r *ndr) take(n uint64) []byte {
	if r.err || n > math.MaxInt32 || int(n) > len(r.b)-r.off {
		r.err = true
		return nil
	}
	b := r.b[r.off : r.off+int(n)]
	r.off += int(n)
	return b
}

// u32 reads an unsigned long.
func (r *ndr) u32() uint32 {
	b := r.take(4)
	if b == nil {
		return 0
	}
	return binary.LittleEndian.Uint32(b)
}

// readBytes returns a copy of the next n bytes.
func (r *ndr) readBytes(n uint32) []byte {
	return bytes.Clone(r.take(uint64(n)))
}

// align4 moves to the next 4-byte boundary, as a referent following a
// byte array starts there. Past the end, the next take fails.
func (r *ndr) align4() {
	if pad := r.off % 4; pad != 0 {
		r.off += 4 - pad
	}
}

// skipConformant skips a conformant byte array's referent: its
// MaximumCount, n bytes and the padding after them.
func (r *ndr) skipConformant(n uint32) {
	r.u32()
	r.take(uint64(n))
	r.align4()
}

// readContextInline reads REDIR_SCARDCONTEXT's inline part, cbContext
// and the referent ID, and returns cbContext.
func (r *ndr) readContextInline() uint32 {
	cb := r.u32()
	r.u32()
	return cb
}

// readContextDeferred reads a REDIR_SCARDCONTEXT's referent of cb bytes,
// whose first 4 hold the context.
func (r *ndr) readContextDeferred(cb uint32) uint32 {
	if cb == 0 {
		return 0
	}
	r.u32() // MaximumCount
	b := r.take(uint64(cb))
	if len(b) < 4 {
		r.err = true
		return 0
	}
	r.align4()
	return binary.LittleEndian.Uint32(b)
}

// readContext reads a Context_Call.
func (r *ndr) readContext() uint32 {
	return r.readContextDeferred(r.readContextInline())
}

// readHandleInline reads REDIR_SCARDHANDLE's inline part and returns
// cbContext and cbHandle.
func (r *ndr) readHandleInline() (cbCtx, cbHdl uint32) {
	cbCtx = r.readContextInline()
	cbHdl = r.u32()
	r.u32()
	return cbCtx, cbHdl
}

// readHandleDeferred reads REDIR_SCARDHANDLE's referents: the context,
// then the handle.
func (r *ndr) readHandleDeferred(cbCtx, cbHdl uint32) (ctx, hdl uint32) {
	ctx = r.readContextDeferred(cbCtx)
	return ctx, r.readContextDeferred(cbHdl)
}

// readHandleDisposition reads HCardAndDisposition_Call.
func (r *ndr) readHandleDisposition() (ctx, handle, disposition uint32) {
	cbCtx, cbHdl := r.readHandleInline()
	disposition = r.u32()
	ctx, handle = r.readHandleDeferred(cbCtx, cbHdl)
	return ctx, handle, disposition
}

// readString reads a [string] char* or wchar_t* referent up to its
// first null, as a C caller would see it.
func (r *ndr) readString(wide bool) string {
	r.u32() // MaximumCount
	r.u32() // Offset
	n := uint64(r.u32())
	if !wide {
		b := r.take(n)
		r.align4()
		if i := bytes.IndexByte(b, 0); i >= 0 {
			b = b[:i]
		}
		return string(b)
	}
	b := r.take(2 * n)
	r.align4()
	for i := 0; i+1 < len(b); i += 2 {
		if b[i] == 0 && b[i+1] == 0 {
			b = b[:i]
			break
		}
	}
	return decodeUTF16LE(b)
}

// readReaderStates reads rgReaderStates' referent: its MaximumCount,
// each ReaderStateA or ReaderStateW's inline part, then the names.
func (r *ndr) readReaderStates(count uint32, wide bool) []ScardReaderState {
	states := make([]ScardReaderState, count)
	if count == 0 {
		return states
	}
	r.u32()
	names := make([]uint32, count)
	for i := range states {
		names[i] = r.u32()
		states[i].CurrentState = r.u32()
		states[i].EventState = r.u32()
		cbAtr := r.u32()
		if atr := r.readBytes(36); cbAtr > 0 && cbAtr <= 36 && atr != nil {
			states[i].ATR = atr[:cbAtr]
		}
	}
	for i := range states {
		if names[i] != 0 {
			states[i].Reader = r.readString(wide)
		}
	}
	return states
}

// ndrW builds an NDR body, keeping inline fields and referents apart
// until finish joins them.
type ndrW struct {
	inline   []byte
	deferred []byte
	ref      uint32
}

// ndrNewWriter returns a writer whose referent IDs start at 0x00020001.
func ndrNewWriter() ndrW {
	return ndrW{ref: 0x00020001}
}

// nextRef returns a new referent ID.
func (w *ndrW) nextRef() uint32 {
	r := w.ref
	w.ref++
	return r
}

// u32 writes an inline unsigned long.
func (w *ndrW) u32(v uint32) {
	w.inline = binary.LittleEndian.AppendUint32(w.inline, v)
}

// deferU32 writes an unsigned long in the referents.
func (w *ndrW) deferU32(v uint32) {
	w.deferred = binary.LittleEndian.AppendUint32(w.deferred, v)
}

// writeContext writes a 4-byte REDIR_SCARDCONTEXT.
func (w *ndrW) writeContext(ctx uint32) {
	w.u32(4)
	w.u32(w.nextRef())
	w.deferU32(4)
	w.deferU32(ctx)
}

// writeHandle writes a REDIR_SCARDHANDLE of 4-byte context and handle.
func (w *ndrW) writeHandle(ctx, handle uint32) {
	w.u32(4)
	w.u32(w.nextRef())
	w.u32(4)
	w.u32(w.nextRef())
	w.deferU32(4)
	w.deferU32(ctx)
	w.deferU32(4)
	w.deferU32(handle)
}

// writeCounted writes a count and a [unique][size_is] byte pointer:
// NULL when data is empty, which a reply asking only for the length
// sends with the length as the count.
func (w *ndrW) writeCounted(n uint32, data []byte) {
	w.u32(n)
	if len(data) == 0 {
		w.u32(0)
		return
	}
	w.u32(w.nextRef())
	w.deferU32(length32(data))
	w.deferred = append(w.deferred, data...)
	w.deferred = append(w.deferred, make([]byte, (4-len(data)%4)%4)...)
}

// writeReaderStates writes GetStatusChange_Return's cReaders and
// rgReaderStates.
func (w *ndrW) writeReaderStates(states []ScardReaderState) {
	w.u32(length32(states))
	if len(states) == 0 {
		w.u32(0)
		return
	}
	w.u32(w.nextRef())
	w.deferU32(length32(states))
	for _, st := range states {
		var atr [36]byte
		n := copy(atr[:], st.ATR)
		w.deferU32(st.CurrentState)
		w.deferU32(st.EventState)
		w.deferU32(length32(atr[:n]))
		w.deferred = append(w.deferred, atr[:]...)
	}
}

// finish returns the type serialization stream: the headers, then the
// inline fields and referents padded to 8 bytes.
func (w *ndrW) finish() []byte {
	body := slices.Concat(w.inline, w.deferred)
	body = append(body, make([]byte, (8-len(body)%8)%8)...)
	out := make([]byte, ndrHeaderLen, ndrHeaderLen+len(body))
	copy(out, ndrCommonTypeHeader[:])
	binary.LittleEndian.PutUint32(out[8:12], length32(body))
	return append(out, body...)
}

// scardOut is how a call asks for returned data: only its length, or
// the data in a buffer of a given size (MS-RDPESC 2.2.2).
type scardOut struct {
	lengthOnly bool   // the call's fXxxIsNULL
	size       uint32 // the buffer, in units; 0xFFFFFFFF for any length
	unit       uint32 // bytes per unit: 2 for wide strings, else 1
	// zeroIsLength makes a size of 0 ask for the length, as it does
	// for strings and attributes.
	zeroIsLength bool
	limit        int // the IDL's range for the returned length
}

// fit returns the length to report and the data to send, nil when only
// the length goes back, or SCARD_E_INSUFFICIENT_BUFFER.
func (o scardOut) fit(data []byte) (uint32, []byte, uint32) {
	if len(data) > o.limit {
		return 0, nil, ScardEInsufficientBuffer
	}
	n := length32(data)
	switch {
	case o.lengthOnly || o.size == 0 && o.zeroIsLength:
		return n, nil, ScardSuccess
	// SCARD_AUTOALLOCATE, 0xFFFFFFFF, is larger than any limit.
	case uint64(len(data)) > uint64(o.size)*uint64(o.unit):
		return 0, nil, ScardEInsufficientBuffer
	}
	return n, data, ScardSuccess
}

// fill returns the writer of data as a counted byte array.
func (o scardOut) fill(data []byte) (func(*ndrW), uint32) {
	n, b, rc := o.fit(data)
	if rc != ScardSuccess {
		return nil, rc
	}
	return func(w *ndrW) { w.writeCounted(n, b) }, rc
}

// charSize returns the bytes per character of a call's strings.
func charSize(wide bool) uint32 {
	if wide {
		return 2
	}
	return 1
}

// --- SmartcardDevice ---

// SmartcardDevice is a redirected smart card reader. It owns its
// backend and closes it with the device.
type SmartcardDevice struct {
	id        uint32
	backend   ScardBackend
	log       *slog.Logger
	mu        sync.Mutex
	contexts  []uint32    // established contexts, cancelled on Close
	pending   []*scardJob // in arrival order, protected by mu
	closed    bool
	sends     sync.WaitGroup
	closeOnce sync.Once
}

// NewSmartcardDevice creates a smart card device on backend.
func NewSmartcardDevice(id uint32, backend ScardBackend, log *slog.Logger) *SmartcardDevice {
	return &SmartcardDevice{
		id:      id,
		backend: backend,
		log:     log.With("device", "SCARD"),
	}
}

// Close retires unsent replies, cancels established contexts and releases
// the backend. A send already admitted must finish before Close returns.
func (s *SmartcardDevice) Close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.pending = nil
		ctxs := slices.Clone(s.contexts)
		s.mu.Unlock()
		for _, ctx := range ctxs {
			s.backend.Cancel(ctx)
		}
		if err := s.backend.Close(); err != nil {
			s.log.LogAttrs(context.Background(), slog.LevelWarn, "smart card backend close failed",
				slog.Any("err", err))
		}
		s.sends.Wait()
	})
}

// ID returns the device ID announced to the server.
func (s *SmartcardDevice) ID() uint32 { return s.id }

// Type returns RDPDR_DTYP_SMARTCARD.
func (s *SmartcardDevice) Type() uint32 { return DeviceTypeSmartcard }

// Name returns the preferred DOS name the device is announced with.
func (s *SmartcardDevice) Name() string { return "SCARD" }

// scardOp is how the device answers one IOCTL.
type scardOp struct {
	name string
	// call parses the request and calls the backend. On success it
	// returns the writer of the return structure's fields after
	// ReturnCode, nil for Long_Return.
	call func(s *SmartcardDevice, r *ndr, wide bool) (func(*ndrW), uint32)
	// prepare replaces call for operations that can wait on a reader
	// or an earlier transaction. Decode before the PDU is reused.
	prepare func(s *SmartcardDevice, r *ndr, wide bool) scardCall
	// zero is the length of those fields, all zero, as a failed call
	// sends them (MS-RDPESC 2.2.3).
	zero int
	wide bool
}

// scardOps maps the IOCTLs the device implements to their handlers.
var scardOps = map[uint32]scardOp{
	scardIOCTLEstablishContext: {name: "EstablishContext", call: (*SmartcardDevice).establishContext, zero: 8},
	scardIOCTLReleaseContext:   {name: "ReleaseContext", call: (*SmartcardDevice).releaseContext},
	scardIOCTLIsValidContext:   {name: "IsValidContext", call: (*SmartcardDevice).isValidContext},
	scardIOCTLCancel:           {name: "Cancel", call: (*SmartcardDevice).cancel},
	scardIOCTLListReadersA:     {name: "ListReadersA", call: (*SmartcardDevice).listReaders, zero: 8},
	scardIOCTLListReadersW:     {name: "ListReadersW", call: (*SmartcardDevice).listReaders, zero: 8, wide: true},
	scardIOCTLGetStatusChangeA: {name: "GetStatusChangeA", prepare: (*SmartcardDevice).getStatusChange, zero: 8},
	scardIOCTLGetStatusChangeW: {
		name: "GetStatusChangeW", prepare: (*SmartcardDevice).getStatusChange, zero: 8, wide: true,
	},
	scardIOCTLConnectA:         {name: "ConnectA", prepare: (*SmartcardDevice).connect, zero: 20},
	scardIOCTLConnectW:         {name: "ConnectW", prepare: (*SmartcardDevice).connect, zero: 20, wide: true},
	scardIOCTLReconnect:        {name: "Reconnect", prepare: (*SmartcardDevice).reconnect, zero: 4},
	scardIOCTLDisconnect:       {name: "Disconnect", prepare: (*SmartcardDevice).disconnect},
	scardIOCTLBeginTransaction: {name: "BeginTransaction", prepare: (*SmartcardDevice).beginTransaction},
	scardIOCTLEndTransaction:   {name: "EndTransaction", call: (*SmartcardDevice).endTransaction},
	scardIOCTLStatusA:          {name: "StatusA", prepare: (*SmartcardDevice).status, zero: 52},
	scardIOCTLStatusW:          {name: "StatusW", prepare: (*SmartcardDevice).status, zero: 52, wide: true},
	scardIOCTLTransmit:         {name: "Transmit", prepare: (*SmartcardDevice).transmit, zero: 12},
	scardIOCTLControl:          {name: "Control", prepare: (*SmartcardDevice).control, zero: 8},
	scardIOCTLGetAttrib:        {name: "GetAttrib", prepare: (*SmartcardDevice).getAttrib, zero: 8},
	scardIOCTLAccessStarted:    {name: "AccessStartedEvent", call: (*SmartcardDevice).accessStarted},
}

// HandleIRP decodes one request on the receiver. Only calls that can
// wait or follow a blocked transaction need a worker.
func (s *SmartcardDevice) HandleIRP(h *Handler, req *IORequest) {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return
	}
	if req.MajorFn != IrpDeviceControl {
		s.send(h, req, StatusNotSupported, nil)
		return
	}
	// DR_CONTROL_REQ: OutputBufferLength, InputBufferLength,
	// IoControlCode, 20 bytes of padding, then the call.
	if len(req.Payload) < 32 {
		s.send(h, req, StatusInvalidParameter, nil)
		return
	}
	code := binary.LittleEndian.Uint32(req.Payload[8:12])
	op, ok := scardOps[code]
	if !ok {
		s.log.LogAttrs(context.Background(), slog.LevelWarn, "unsupported SCARD IOCTL",
			slog.String("code", fmt.Sprintf("0x%08X", code)))
		s.reply(h, req, ScardFInternalError, nil, 0)
		return
	}
	r := ndrRead(req.Payload[32:])
	if op.prepare != nil {
		s.dispatch(h, req, op, op.prepare(s, &r, op.wide))
		return
	}
	fill, rc := op.call(s, &r, op.wide)
	s.answer(h, req, op, fill, rc)
}

// answer logs a completed call and hands off its return structure.
func (s *SmartcardDevice) answer(h *Handler, req *IORequest, op scardOp, fill func(*ndrW), rc uint32) {
	s.log.LogAttrs(context.Background(), slog.LevelDebug, "SCARD IOCTL",
		slog.String("call", op.name), slog.String("rc", fmt.Sprintf("0x%08X", rc)))
	s.reply(h, req, rc, fill, op.zero)
}

// send admits a send under the same lock that retires the device. Never
// hold that lock during channel I/O.
func (s *SmartcardDevice) send(h *Handler, req *IORequest, status uint32, data []byte) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.sends.Add(1)
	s.mu.Unlock()
	defer s.sends.Done()
	h.sendIOCompletion(req.DeviceID, req.CompletionID, status, data)
}

// reply sends a return structure: ReturnCode, then fill's fields, or
// without fill, as after a failure, zero bytes of zeroed fields.
func (s *SmartcardDevice) reply(h *Handler, req *IORequest, rc uint32, fill func(*ndrW), zero int) {
	w := ndrNewWriter()
	w.u32(rc)
	if fill != nil {
		fill(&w)
	} else {
		w.inline = append(w.inline, make([]byte, zero)...)
	}
	ndrData := w.finish()
	// DR_DEVICE_IOCOMPLETION for a device control: OutputBufferLength,
	// then the output.
	out := binary.LittleEndian.AppendUint32(make([]byte, 0, 4+len(ndrData)), length32(ndrData))
	s.send(h, req, StatusSuccess, append(out, ndrData...))
}

// asciiMultiStringToWide widens an ASCII multi-string to UTF-16LE.
func asciiMultiStringToWide(b []byte) []byte {
	w := make([]byte, 0, len(b)*2)
	for _, c := range b {
		w = append(w, c, 0)
	}
	return w
}

// --- IOCTL handlers ---

// establishContext answers EstablishContext_Call { dwScope } with
// EstablishContext_Return { ReturnCode, Context }.
func (s *SmartcardDevice) establishContext(r *ndr, _ bool) (func(*ndrW), uint32) {
	scope := r.u32()
	if !r.ok() {
		return nil, ScardEInvalidParameter
	}
	ctx, rc := s.backend.EstablishContext(scope)
	if rc != ScardSuccess {
		return nil, rc
	}
	s.mu.Lock()
	s.contexts = append(s.contexts, ctx)
	s.mu.Unlock()
	return func(w *ndrW) { w.writeContext(ctx) }, rc
}

// releaseContext answers a Context_Call to release the context.
func (s *SmartcardDevice) releaseContext(r *ndr, _ bool) (func(*ndrW), uint32) {
	ctx := r.readContext()
	if !r.ok() {
		return nil, ScardEInvalidParameter
	}
	rc := s.backend.ReleaseContext(ctx)
	s.mu.Lock()
	if i := slices.Index(s.contexts, ctx); i >= 0 {
		s.contexts = slices.Delete(s.contexts, i, i+1)
	}
	s.mu.Unlock()
	return nil, rc
}

// isValidContext answers a Context_Call to check the context.
func (s *SmartcardDevice) isValidContext(r *ndr, _ bool) (func(*ndrW), uint32) {
	ctx := r.readContext()
	if !r.ok() {
		return nil, ScardEInvalidParameter
	}
	return nil, s.backend.IsValidContext(ctx)
}

// cancel answers a Context_Call to cancel the context's waiting calls.
func (s *SmartcardDevice) cancel(r *ndr, _ bool) (func(*ndrW), uint32) {
	ctx := r.readContext()
	if !r.ok() {
		return nil, ScardEInvalidParameter
	}
	return nil, s.cancelWaits(ctx)
}

// accessStarted answers the server's notice that it starts using smart
// cards, which needs nothing from the backend.
func (*SmartcardDevice) accessStarted(*ndr, bool) (func(*ndrW), uint32) {
	return nil, ScardSuccess
}

// listReaders answers ListReaders_Call { Context, cBytes, mszGroups,
// fmszReadersIsNULL, cchReaders } with ListReaders_Return { ReturnCode,
// cBytes, msz }.
func (s *SmartcardDevice) listReaders(r *ndr, wide bool) (func(*ndrW), uint32) {
	cbCtx := r.readContextInline()
	cBytes := r.u32()
	groupsRef := r.u32()
	out := scardOut{lengthOnly: r.u32() != 0, size: r.u32(), unit: charSize(wide), zeroIsLength: true, limit: scardMaxString}
	ctx := r.readContextDeferred(cbCtx)
	var groups []byte
	if groupsRef != 0 {
		r.u32()
		groups = r.readBytes(cBytes)
		r.align4()
	}
	if !r.ok() {
		return nil, ScardEInvalidParameter
	}
	readers, rc := s.backend.ListReaders(ctx, groups)
	if rc != ScardSuccess {
		return nil, rc
	}
	if wide {
		readers = asciiMultiStringToWide(readers)
	}
	return out.fill(readers)
}

// getStatusChange answers GetStatusChange_Call { Context, dwTimeOut,
// cReaders, rgReaderStates } with GetStatusChange_Return { ReturnCode,
// cReaders, rgReaderStates }.
func (s *SmartcardDevice) getStatusChange(r *ndr, wide bool) scardCall {
	cbCtx := r.readContextInline()
	timeout := r.u32()
	count := r.u32()
	statesRef := r.u32()
	ctx := r.readContextDeferred(cbCtx)
	if !r.ok() || count > scardMaxReaderStates || count > 0 && statesRef == 0 {
		return scardCall{}
	}
	states := r.readReaderStates(count, wide)
	if !r.ok() {
		return scardCall{}
	}
	return scardCall{ctx: ctx, wait: true,
		run: func() (func(*ndrW), uint32) {
			result, rc := s.backend.GetStatusChange(ctx, timeout, states)
			if rc != ScardSuccess {
				return nil, rc
			}
			return func(w *ndrW) { w.writeReaderStates(result) }, rc
		},
	}
}

// connect answers Connect_Call { szReader, { Context, dwShareMode,
// dwPreferredProtocols } } with Connect_Return { ReturnCode, hCard,
// dwActiveProtocol }.
func (s *SmartcardDevice) connect(r *ndr, wide bool) scardCall {
	readerRef := r.u32()
	cbCtx := r.readContextInline()
	shareMode := r.u32()
	protocols := r.u32()
	var reader string
	if readerRef != 0 {
		reader = r.readString(wide)
	}
	ctx := r.readContextDeferred(cbCtx)
	if !r.ok() {
		return scardCall{}
	}
	var handle uint32
	return scardCall{ctx: ctx, wait: true,
		run: func() (func(*ndrW), uint32) {
			var active, rc uint32
			handle, active, rc = s.backend.Connect(ctx, reader, shareMode, protocols)
			if rc != ScardSuccess {
				return nil, rc
			}
			return func(w *ndrW) {
				w.writeHandle(ctx, handle)
				w.u32(active)
			}, rc
		},
		undo: func() { s.backend.Disconnect(handle, ScardLeaveCard) },
	}
}

// reconnect answers Reconnect_Call { hCard, dwShareMode,
// dwPreferredProtocols, dwInitialization } with Reconnect_Return {
// ReturnCode, dwActiveProtocol }.
func (s *SmartcardDevice) reconnect(r *ndr, _ bool) scardCall {
	cbCtx, cbHdl := r.readHandleInline()
	shareMode := r.u32()
	protocols := r.u32()
	initialization := r.u32()
	_, handle := r.readHandleDeferred(cbCtx, cbHdl)
	if !r.ok() {
		return scardCall{}
	}
	return scardCall{handle: handle, card: true,
		run: func() (func(*ndrW), uint32) {
			active, rc := s.backend.Reconnect(handle, shareMode, protocols, initialization)
			if rc != ScardSuccess {
				return nil, rc
			}
			return func(w *ndrW) { w.u32(active) }, rc
		},
	}
}

// disconnect answers an HCardAndDisposition_Call to disconnect.
func (s *SmartcardDevice) disconnect(r *ndr, _ bool) scardCall {
	_, handle, disposition := r.readHandleDisposition()
	if !r.ok() {
		return scardCall{}
	}
	return scardCall{handle: handle, card: true,
		run: func() (func(*ndrW), uint32) {
			return nil, s.backend.Disconnect(handle, disposition)
		},
	}
}

// beginTransaction answers an HCardAndDisposition_Call, whose
// disposition it ignores (MS-RDPESC 3.1.4.30).
func (s *SmartcardDevice) beginTransaction(r *ndr, _ bool) scardCall {
	ctx, handle, _ := r.readHandleDisposition()
	if !r.ok() {
		return scardCall{}
	}
	return scardCall{handle: handle, card: true, ctx: ctx, wait: true,
		run: func() (func(*ndrW), uint32) {
			return nil, s.backend.BeginTransaction(handle)
		},
		undo: func() { s.backend.EndTransaction(handle, ScardLeaveCard) },
	}
}

// endTransaction answers an HCardAndDisposition_Call to end a
// transaction.
func (s *SmartcardDevice) endTransaction(r *ndr, _ bool) (func(*ndrW), uint32) {
	_, handle, disposition := r.readHandleDisposition()
	if !r.ok() {
		return nil, ScardEInvalidParameter
	}
	return nil, s.backend.EndTransaction(handle, disposition)
}

// status answers Status_Call { hCard, fmszReaderNamesIsNULL,
// cchReaderLen, cbAtrLen } with Status_Return { ReturnCode, cBytes,
// mszReaderNames, dwState, dwProtocol, pbAtr[32], cbAtrLen }. The
// call's cbAtrLen is unused (MS-RDPESC 2.2.2.18).
func (s *SmartcardDevice) status(r *ndr, wide bool) scardCall {
	cbCtx, cbHdl := r.readHandleInline()
	out := scardOut{lengthOnly: r.u32() != 0, size: r.u32(), unit: charSize(wide), zeroIsLength: true, limit: scardMaxString}
	r.u32()
	_, handle := r.readHandleDeferred(cbCtx, cbHdl)
	if !r.ok() {
		return scardCall{}
	}
	return scardCall{handle: handle, card: true,
		run: func() (func(*ndrW), uint32) {
			reader, state, protocol, atr, rc := s.backend.Status(handle)
			if rc != ScardSuccess {
				return nil, rc
			}
			names := append([]byte(reader), 0, 0)
			if wide {
				names = append(encodeUTF16LE(reader), 0, 0, 0, 0)
			}
			n, msz, rc := out.fit(names)
			if rc != ScardSuccess {
				return nil, rc
			}
			return func(w *ndrW) {
				var pbAtr [32]byte
				cb := copy(pbAtr[:], atr)
				w.writeCounted(n, msz)
				w.u32(state)
				w.u32(protocol)
				w.inline = append(w.inline, pbAtr[:]...)
				w.u32(length32(pbAtr[:cb]))
			}, rc
		},
	}
}

// transmit answers Transmit_Call { hCard, ioSendPci, cbSendLength,
// pbSendBuffer, pioRecvPci, fpbRecvBufferIsNULL, cbRecvLength } with
// Transmit_Return { ReturnCode, pioRecvPci, cbRecvLength, pbRecvBuffer }.
// The PCIs' extra bytes are dropped: the backends send the protocol only.
func (s *SmartcardDevice) transmit(r *ndr, _ bool) scardCall {
	cbCtx, cbHdl := r.readHandleInline()
	protocol := r.u32()
	extraLen := r.u32()
	extraRef := r.u32()
	sendLen := r.u32()
	sendRef := r.u32()
	recvPCIRef := r.u32()
	out := scardOut{lengthOnly: r.u32() != 0, size: r.u32(), unit: 1, limit: scardMaxAPDU}
	_, handle := r.readHandleDeferred(cbCtx, cbHdl)
	if extraRef != 0 {
		r.skipConformant(extraLen)
	}
	var apdu []byte
	if sendRef != 0 {
		r.u32()
		apdu = r.readBytes(sendLen)
		r.align4()
	}
	if recvPCIRef != 0 {
		r.u32() // dwProtocol
		n := r.u32()
		if r.u32() != 0 {
			r.skipConformant(n)
		}
	}
	if !r.ok() || extraLen > scardMaxPCIExtra || sendLen > scardMaxAPDU || len(apdu) == 0 {
		return scardCall{}
	}
	return scardCall{handle: handle, card: true,
		run: func() (func(*ndrW), uint32) {
			sendPCI := binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(nil, protocol), 8)
			recvPCI, recv, rc := s.backend.Transmit(handle, sendPCI, apdu)
			if rc != ScardSuccess {
				return nil, rc
			}
			n, buf, rc := out.fit(recv)
			if rc != ScardSuccess {
				return nil, rc
			}
			return func(w *ndrW) {
				if len(recvPCI) >= 8 {
					w.u32(w.nextRef())
					w.deferU32(binary.LittleEndian.Uint32(recvPCI))
					w.deferU32(0) // cbExtraBytes
					w.deferU32(0) // pbExtraBytes
				} else {
					w.u32(0)
				}
				w.writeCounted(n, buf)
			}, rc
		},
	}
}

// control answers Control_Call { hCard, dwControlCode, cbInBufferSize,
// pvInBuffer, fpvOutBufferIsNULL, cbOutBufferSize } with Control_Return
// { ReturnCode, cbOutBufferSize, pvOutBuffer }.
func (s *SmartcardDevice) control(r *ndr, _ bool) scardCall {
	cbCtx, cbHdl := r.readHandleInline()
	code := r.u32()
	inLen := r.u32()
	inRef := r.u32()
	out := scardOut{lengthOnly: r.u32() != 0, size: r.u32(), unit: 1, limit: scardMaxAPDU}
	_, handle := r.readHandleDeferred(cbCtx, cbHdl)
	var in []byte
	if inRef != 0 {
		r.u32()
		in = r.readBytes(inLen)
		r.align4()
	}
	if !r.ok() || inLen > scardMaxAPDU {
		return scardCall{}
	}
	return scardCall{handle: handle, card: true,
		run: func() (func(*ndrW), uint32) {
			data, rc := s.backend.Control(handle, code, in)
			if rc != ScardSuccess {
				return nil, rc
			}
			return out.fill(data)
		},
	}
}

// getAttrib answers GetAttrib_Call { hCard, dwAttrId, fpbAttrIsNULL,
// cbAttrLen } with GetAttrib_Return { ReturnCode, cbAttrLen, pbAttr }.
func (s *SmartcardDevice) getAttrib(r *ndr, _ bool) scardCall {
	cbCtx, cbHdl := r.readHandleInline()
	attr := r.u32()
	out := scardOut{lengthOnly: r.u32() != 0, size: r.u32(), unit: 1, zeroIsLength: true, limit: scardMaxString}
	_, handle := r.readHandleDeferred(cbCtx, cbHdl)
	if !r.ok() {
		return scardCall{}
	}
	return scardCall{handle: handle, card: true,
		run: func() (func(*ndrW), uint32) {
			data, rc := s.backend.GetAttrib(handle, attr)
			if rc != ScardSuccess {
				return nil, rc
			}
			return out.fill(data)
		},
	}
}
