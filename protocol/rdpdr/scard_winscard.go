//go:build windows

// WinSCard backend for smart card redirection on Windows: it calls
// winscard.dll through syscall. SCARDCONTEXT and SCARDHANDLE are
// ULONG_PTR, 8 bytes on 64-bit Windows, while the wire and the
// ScardBackend interface carry 32 bits, so the backend maps its own
// 32-bit IDs to the native handles.

package rdpdr

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// winscard.dll and the functions the backend calls.
var (
	winscard             = syscall.NewLazyDLL("winscard.dll")
	procEstablishContext = winscard.NewProc("SCardEstablishContext")
	procReleaseContext   = winscard.NewProc("SCardReleaseContext")
	procIsValidContext   = winscard.NewProc("SCardIsValidContext")
	procListReadersA     = winscard.NewProc("SCardListReadersA")
	procGetStatusChangeW = winscard.NewProc("SCardGetStatusChangeW")
	procConnectW         = winscard.NewProc("SCardConnectW")
	procDisconnect       = winscard.NewProc("SCardDisconnect")
	procReconnect        = winscard.NewProc("SCardReconnect")
	procBeginTransaction = winscard.NewProc("SCardBeginTransaction")
	procEndTransaction   = winscard.NewProc("SCardEndTransaction")
	procStatusW          = winscard.NewProc("SCardStatusW")
	procTransmit         = winscard.NewProc("SCardTransmit")
	procControl          = winscard.NewProc("SCardControl")
	procGetAttrib        = winscard.NewProc("SCardGetAttrib")
	procCancel           = winscard.NewProc("SCardCancel")
)

// maxATRSize is the size of SCARD_READERSTATE's ATR array.
const maxATRSize = 36

// scardResult returns the SCARD return code in a call's result, a LONG
// in the low 32 bits.
func scardResult(r uintptr) uint32 {
	return uint32(r & math.MaxUint32)
}

// scardIORequest matches the Windows SCARD_IO_REQUEST structure.
type scardIORequest struct {
	Protocol  uint32
	PciLength uint32
}

// scardReaderStateW matches the Windows SCARD_READERSTATEW structure.
type scardReaderStateW struct {
	Reader       *uint16
	UserData     uintptr
	CurrentState uint32
	EventState   uint32
	AtrLen       uint32
	Atr          [maxATRSize]byte
}

// handleMap maps synthetic uint32 IDs to real Windows ULONG_PTR handles
// and back. This avoids truncating 64-bit handles to 32 bits.
type handleMap struct {
	mu      sync.RWMutex
	nextID  atomic.Uint32
	toNat   map[uint32]uintptr // synthetic → native
	fromNat map[uintptr]uint32 // native → synthetic
}

// newHandleMap returns an empty map whose IDs start at 1.
func newHandleMap() *handleMap {
	m := &handleMap{
		toNat:   make(map[uint32]uintptr),
		fromNat: make(map[uintptr]uint32),
	}
	m.nextID.Store(1)
	return m
}

// add returns the ID of native, giving it a new one if it has none.
func (m *handleMap) add(native uintptr) uint32 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id, ok := m.fromNat[native]; ok {
		return id
	}
	id := m.nextID.Add(1) - 1
	m.toNat[id] = native
	m.fromNat[native] = id
	return id
}

// get returns the native handle of id.
func (m *handleMap) get(id uint32) (uintptr, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	n, ok := m.toNat[id]
	return n, ok
}

// remove drops id and returns its native handle.
func (m *handleMap) remove(id uint32) (uintptr, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.toNat[id]
	if ok {
		delete(m.toNat, id)
		delete(m.fromNat, n)
	}
	return n, ok
}

// removeAll empties the map and returns the native handles it held.
func (m *handleMap) removeAll() []uintptr {
	m.mu.Lock()
	defer m.mu.Unlock()
	all := make([]uintptr, 0, len(m.toNat))
	for _, n := range m.toNat {
		all = append(all, n)
	}
	m.toNat = make(map[uint32]uintptr)
	m.fromNat = make(map[uintptr]uint32)
	return all
}

// WinSCardBackend implements ScardBackend using the Windows WinSCard API.
type WinSCardBackend struct {
	contexts *handleMap // SCARDCONTEXT mapping
	handles  *handleMap // SCARDHANDLE mapping
}

// NewWinSCardBackend creates a WinSCard backend.
// The socketPath parameter is ignored on Windows.
func NewWinSCardBackend(_ string) (*WinSCardBackend, error) {
	if err := winscard.Load(); err != nil {
		return nil, err
	}
	return &WinSCardBackend{
		contexts: newHandleMap(),
		handles:  newHandleMap(),
	}, nil
}

// EstablishContext establishes a resource manager context.
func (w *WinSCardBackend) EstablishContext(scope uint32) (uint32, uint32) {
	var ctx uintptr
	r, _, _ := procEstablishContext.Call(
		uintptr(scope),
		0, // reserved
		0, // reserved
		uintptr(unsafe.Pointer(&ctx)),
	)
	rc := scardResult(r)
	if rc != ScardSuccess {
		return 0, rc
	}
	return w.contexts.add(ctx), ScardSuccess
}

// ReleaseContext releases a context.
func (w *WinSCardBackend) ReleaseContext(ctx uint32) uint32 {
	native, ok := w.contexts.remove(ctx)
	if !ok {
		return ScardEInvalidHandle
	}
	r, _, _ := procReleaseContext.Call(native)
	return scardResult(r)
}

// IsValidContext checks a context.
func (w *WinSCardBackend) IsValidContext(ctx uint32) uint32 {
	native, ok := w.contexts.get(ctx)
	if !ok {
		return ScardEInvalidHandle
	}
	r, _, _ := procIsValidContext.Call(native)
	return scardResult(r)
}

// ListReaders lists every reader as an ANSI multi-string, as the
// pcsc-lite backend does. The server's groups are ignored: they come in
// the call's own encoding, UTF-16 for ListReadersW, and need not end in
// the two nulls SCardListReadersA would read up to.
func (w *WinSCardBackend) ListReaders(ctx uint32, _ []byte) ([]byte, uint32) {
	native, ok := w.contexts.get(ctx)
	if !ok {
		return nil, ScardEInvalidHandle
	}
	var cchReaders uint32
	r, _, _ := procListReadersA.Call(
		native,
		0, // all readers
		0, // null pointer → get size
		uintptr(unsafe.Pointer(&cchReaders)),
	)
	rc := scardResult(r)
	if rc != ScardSuccess {
		return nil, rc
	}

	buf := make([]byte, cchReaders)
	r, _, _ = procListReadersA.Call(
		native,
		0,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&cchReaders)),
	)
	rc = scardResult(r)
	if rc != ScardSuccess {
		return nil, rc
	}
	return buf[:cchReaders], ScardSuccess
}

// GetStatusChange waits for a change in the readers' states.
func (w *WinSCardBackend) GetStatusChange(ctx uint32, timeout uint32, states []ScardReaderState) ([]ScardReaderState, uint32) {
	if len(states) == 0 {
		return states, ScardSuccess
	}

	native, ok := w.contexts.get(ctx)
	if !ok {
		return nil, ScardEInvalidHandle
	}

	// Convert to Windows structures
	winStates := make([]scardReaderStateW, len(states))
	readerPtrs := make([]*uint16, len(states)) // prevent GC
	for i, s := range states {
		ptr, err := syscall.UTF16PtrFromString(s.Reader)
		if err != nil {
			return nil, ScardEInvalidParameter
		}
		readerPtrs[i] = ptr
		winStates[i].Reader = ptr
		winStates[i].CurrentState = s.CurrentState
		winStates[i].EventState = s.EventState
		if len(s.ATR) > 0 {
			n := copy(winStates[i].Atr[:], s.ATR)
			winStates[i].AtrLen = length32(winStates[i].Atr[:n])
		}
	}

	r, _, _ := procGetStatusChangeW.Call(
		native,
		uintptr(timeout),
		uintptr(unsafe.Pointer(&winStates[0])),
		uintptr(length32(winStates)),
	)
	rc := scardResult(r)
	if rc != ScardSuccess {
		return nil, rc
	}

	// Convert back
	result := make([]ScardReaderState, len(states))
	for i := range winStates {
		result[i].Reader = states[i].Reader
		result[i].CurrentState = winStates[i].CurrentState
		result[i].EventState = winStates[i].EventState
		if winStates[i].AtrLen > 0 {
			result[i].ATR = make([]byte, winStates[i].AtrLen)
			copy(result[i].ATR, winStates[i].Atr[:winStates[i].AtrLen])
		}
	}
	return result, ScardSuccess
}

// Connect connects to a reader.
func (w *WinSCardBackend) Connect(ctx uint32, reader string, shareMode, preferredProtocol uint32) (uint32, uint32, uint32) {
	nativeCtx, ok := w.contexts.get(ctx)
	if !ok {
		return 0, 0, ScardEInvalidHandle
	}
	readerPtr, err := syscall.UTF16PtrFromString(reader)
	if err != nil {
		return 0, 0, ScardEInvalidParameter
	}
	var handle uintptr
	var activeProtocol uint32

	r, _, _ := procConnectW.Call(
		nativeCtx,
		uintptr(unsafe.Pointer(readerPtr)),
		uintptr(shareMode),
		uintptr(preferredProtocol),
		uintptr(unsafe.Pointer(&handle)),
		uintptr(unsafe.Pointer(&activeProtocol)),
	)
	rc := scardResult(r)
	if rc != ScardSuccess {
		return 0, 0, rc
	}
	return w.handles.add(handle), activeProtocol, ScardSuccess
}

// Disconnect disconnects a card handle.
func (w *WinSCardBackend) Disconnect(handle uint32, disposition uint32) uint32 {
	native, ok := w.handles.remove(handle)
	if !ok {
		return ScardEInvalidHandle
	}
	r, _, _ := procDisconnect.Call(native, uintptr(disposition))
	return scardResult(r)
}

// Reconnect reconnects a card handle.
func (w *WinSCardBackend) Reconnect(handle uint32, shareMode, preferredProtocol, disposition uint32) (uint32, uint32) {
	native, ok := w.handles.get(handle)
	if !ok {
		return 0, ScardEInvalidHandle
	}

	var activeProtocol uint32
	r, _, _ := procReconnect.Call(
		native,
		uintptr(shareMode),
		uintptr(preferredProtocol),
		uintptr(disposition),
		uintptr(unsafe.Pointer(&activeProtocol)),
	)
	rc := scardResult(r)
	if rc != ScardSuccess {
		return 0, rc
	}
	return activeProtocol, ScardSuccess
}

// BeginTransaction starts a transaction.
func (w *WinSCardBackend) BeginTransaction(handle uint32) uint32 {
	native, ok := w.handles.get(handle)
	if !ok {
		return ScardEInvalidHandle
	}
	r, _, _ := procBeginTransaction.Call(native)
	return scardResult(r)
}

// EndTransaction ends a transaction.
func (w *WinSCardBackend) EndTransaction(handle uint32, disposition uint32) uint32 {
	native, ok := w.handles.get(handle)
	if !ok {
		return ScardEInvalidHandle
	}
	r, _, _ := procEndTransaction.Call(native, uintptr(disposition))
	return scardResult(r)
}

// Status returns a card handle's reader and card state.
func (w *WinSCardBackend) Status(handle uint32) (string, uint32, uint32, []byte, uint32) {
	native, ok := w.handles.get(handle)
	if !ok {
		return "", 0, 0, nil, ScardEInvalidHandle
	}

	// First call: get required buffer sizes
	var cchReaderLen uint32
	var state, protocol uint32
	var atr [maxATRSize]byte
	atrLen := uint32(maxATRSize)

	r, _, _ := procStatusW.Call(
		native,
		0, // null → get size
		uintptr(unsafe.Pointer(&cchReaderLen)),
		uintptr(unsafe.Pointer(&state)),
		uintptr(unsafe.Pointer(&protocol)),
		uintptr(unsafe.Pointer(&atr[0])),
		uintptr(unsafe.Pointer(&atrLen)),
	)
	rc := scardResult(r)
	if rc != ScardSuccess && rc != ScardEInsufficientBuffer {
		return "", 0, 0, nil, rc
	}

	// Allocate reader name buffer and call again
	if cchReaderLen == 0 {
		cchReaderLen = 256
	}
	readerBuf := make([]uint16, cchReaderLen)
	atrLen = maxATRSize

	r, _, _ = procStatusW.Call(
		native,
		uintptr(unsafe.Pointer(&readerBuf[0])),
		uintptr(unsafe.Pointer(&cchReaderLen)),
		uintptr(unsafe.Pointer(&state)),
		uintptr(unsafe.Pointer(&protocol)),
		uintptr(unsafe.Pointer(&atr[0])),
		uintptr(unsafe.Pointer(&atrLen)),
	)
	rc = scardResult(r)
	if rc != ScardSuccess {
		return "", 0, 0, nil, rc
	}

	reader := syscall.UTF16ToString(readerBuf[:cchReaderLen])
	var atrSlice []byte
	if atrLen > 0 {
		atrSlice = make([]byte, atrLen)
		copy(atrSlice, atr[:atrLen])
	}
	return reader, state, protocol, atrSlice, ScardSuccess
}

// Transmit sends an APDU with the send PCI's protocol, T=1 without
// one, and returns the card's response.
func (w *WinSCardBackend) Transmit(handle uint32, sendPCI, sendBuf []byte) ([]byte, []byte, uint32) {
	native, ok := w.handles.get(handle)
	if !ok {
		return nil, nil, ScardEInvalidHandle
	}
	if len(sendBuf) == 0 {
		return nil, nil, ScardEInvalidParameter
	}

	// Parse send PCI: protocol(4) + length(4)
	ioSend := scardIORequest{Protocol: ScardProtocolT1, PciLength: 8}
	if len(sendPCI) >= 4 {
		ioSend.Protocol = binary.LittleEndian.Uint32(sendPCI)
	}
	var ioRecv scardIORequest
	recvLen := uint32(65536)
	recvBuf := make([]byte, recvLen)

	r, _, _ := procTransmit.Call(
		native,
		uintptr(unsafe.Pointer(&ioSend)),
		uintptr(unsafe.Pointer(&sendBuf[0])),
		uintptr(length32(sendBuf)),
		uintptr(unsafe.Pointer(&ioRecv)),
		uintptr(unsafe.Pointer(&recvBuf[0])),
		uintptr(unsafe.Pointer(&recvLen)),
	)
	rc := scardResult(r)
	if rc != ScardSuccess {
		return nil, nil, rc
	}

	recvPCI := binary.LittleEndian.AppendUint32(nil, ioRecv.Protocol)
	recvPCI = binary.LittleEndian.AppendUint32(recvPCI, ioRecv.PciLength)
	return recvPCI, recvBuf[:recvLen], ScardSuccess
}

// Control sends a reader control code.
func (w *WinSCardBackend) Control(handle uint32, controlCode uint32, inBuf []byte) ([]byte, uint32) {
	native, ok := w.handles.get(handle)
	if !ok {
		return nil, ScardEInvalidHandle
	}

	outBuf := make([]byte, 65536)
	var bytesReturned uint32

	var inPtr unsafe.Pointer
	if len(inBuf) > 0 {
		inPtr = unsafe.Pointer(&inBuf[0])
	}

	r, _, _ := procControl.Call(
		native,
		uintptr(controlCode),
		uintptr(inPtr),
		uintptr(length32(inBuf)),
		uintptr(unsafe.Pointer(&outBuf[0])),
		uintptr(length32(outBuf)),
		uintptr(unsafe.Pointer(&bytesReturned)),
	)
	rc := scardResult(r)
	if rc != ScardSuccess {
		return nil, rc
	}
	return outBuf[:bytesReturned], ScardSuccess
}

// GetAttrib returns a reader attribute.
func (w *WinSCardBackend) GetAttrib(handle uint32, attrID uint32) ([]byte, uint32) {
	native, ok := w.handles.get(handle)
	if !ok {
		return nil, ScardEInvalidHandle
	}

	// First call: get size
	var attrLen uint32
	r, _, _ := procGetAttrib.Call(
		native,
		uintptr(attrID),
		0,
		uintptr(unsafe.Pointer(&attrLen)),
	)
	rc := scardResult(r)
	if rc != ScardSuccess && rc != ScardEInsufficientBuffer {
		return nil, rc
	}
	if attrLen == 0 {
		return nil, ScardSuccess
	}

	buf := make([]byte, attrLen)
	r, _, _ = procGetAttrib.Call(
		native,
		uintptr(attrID),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&attrLen)),
	)
	rc = scardResult(r)
	if rc != ScardSuccess {
		return nil, rc
	}
	return buf[:attrLen], ScardSuccess
}

// Cancel ends the calls waiting on a context.
func (w *WinSCardBackend) Cancel(ctx uint32) uint32 {
	native, ok := w.contexts.get(ctx)
	if !ok {
		return ScardEInvalidHandle
	}
	r, _, _ := procCancel.Call(native)
	return scardResult(r)
}

// Close disconnects every card handle, leaving the cards as they are,
// and releases every context.
func (w *WinSCardBackend) Close() error {
	var errs []error
	for _, native := range w.handles.removeAll() {
		r, _, _ := procDisconnect.Call(native, uintptr(ScardLeaveCard))
		if rc := scardResult(r); rc != ScardSuccess {
			errs = append(errs, fmt.Errorf("SCardDisconnect: 0x%08X", rc))
		}
	}
	for _, native := range w.contexts.removeAll() {
		r, _, _ := procReleaseContext.Call(native)
		if rc := scardResult(r); rc != ScardSuccess {
			errs = append(errs, fmt.Errorf("SCardReleaseContext: 0x%08X", rc))
		}
	}
	return errors.Join(errs...)
}
