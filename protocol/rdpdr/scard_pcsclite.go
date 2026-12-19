//go:build linux || darwin

// pcsc-lite backend for smart card redirection: it talks to pcscd over
// its Unix socket. The client sends a header, size(4) and command(4),
// then the command's struct; pcscd answers with the struct filled in
// and no header. Transmit and Control send and receive a data buffer
// after their structs. The backend speaks protocol 4.4, which pcscd
// still accepts from older clients, and reads reader states as an
// array of 16 READER_STATE.

package rdpdr

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// pcsc-lite command codes (winscard_msg.h).
const (
	pcscCmdEstablishContext      uint32 = 0x01
	pcscCmdReleaseContext        uint32 = 0x02
	pcscCmdConnect               uint32 = 0x04
	pcscCmdReconnect             uint32 = 0x05
	pcscCmdDisconnect            uint32 = 0x06
	pcscCmdBeginTransaction      uint32 = 0x07
	pcscCmdEndTransaction        uint32 = 0x08
	pcscCmdTransmit              uint32 = 0x09
	pcscCmdControl               uint32 = 0x0A
	pcscCmdStatus                uint32 = 0x0B
	pcscCmdGetAttrib             uint32 = 0x0E
	pcscCmdGetVersion            uint32 = 0x11
	pcscCmdGetReadersState       uint32 = 0x12
	pcscCmdWaitReaderStateChange uint32 = 0x13
)

// The protocol version the backend announces. pcscd 2.5.5 speaks 4.6
// and still serves 4.4 clients the old way, sending the reader states
// after CMD_WAIT_READER_STATE_CHANGE; to a client announcing an older
// version it sends none, and a wait for them never ends.
const (
	pcscProtocolMajor uint32 = 4
	pcscProtocolMinor uint32 = 4
)

// pcsc-lite sizes (pcsclite.h, eventhandler.h).
const (
	pcscMaxReaderName    = 128
	pcscMaxATRSize       = 33
	pcscMaxBufferSizeExt = 131080 // MAX_BUFFER_SIZE_EXTENDED

	// pcscReaderStateSize is a READER_STATE: readerName(128) +
	// eventCounter(4) + readerState(4) + readerSharing(4) + cardAtr(33)
	// + pad(3) + cardAtrLength(4) + cardProtocol(4).
	pcscReaderStateSize = 184
	pcscMaxReaders      = 16 // PCSCLITE_MAX_READERS_CONTEXTS
)

// pcscd's internal reader state flags (eventhandler.h), unlike the
// public SCARD_STATE ones.
const (
	pcscStateAbsent     uint32 = 0x0002
	pcscStatePresent    uint32 = 0x0004
	pcscStateSwallowed  uint32 = 0x0008
	pcscStatePowered    uint32 = 0x0010
	pcscStateNegotiable uint32 = 0x0020
	pcscStateSpecific   uint32 = 0x0040
)

// pcscSharingExclusive is readerSharing for a reader one context holds
// exclusively: -1 as a 32-bit field. Positive values count the
// contexts sharing it.
const pcscSharingExclusive uint32 = 0xFFFFFFFF

// scardInfinite is a GetStatusChange timeout that never expires.
const scardInfinite uint32 = 0xFFFFFFFF

// pnpReaderPrefix starts the name of the pseudo-reader whose state
// carries the reader count, \\?PnP?\Notification.
const pnpReaderPrefix = `\\?PnP?\`

// pcscContext is a context's pcscd connection; mu serializes the
// commands on it.
type pcscContext struct {
	conn net.Conn
	mu   sync.Mutex
}

// pcscWaiter is a GetStatusChange waiting on its own pcscd connection.
// pcscd's SCARD_CANCEL signals only the connection that established the
// context, so the backend cancels a wait by closing its connection.
type pcscWaiter struct {
	ctx       uint32
	conn      net.Conn
	cancelled atomic.Bool
}

// PCSCLiteBackend implements ScardBackend by talking to pcscd.
type PCSCLiteBackend struct {
	socketPath string

	mu         sync.Mutex
	closed     bool
	contexts   map[uint32]*pcscContext // pcscd context → its connection
	cardCtx    map[uint32]uint32       // card handle → context
	cardReader map[uint32]string       // card handle → reader, for Status
	waiters    map[*pcscWaiter]struct{}
}

// NewPCSCLiteBackend returns a backend for the pcscd listening on
// socketPath, by default /var/run/pcscd/pcscd.comm. It connects when
// the server establishes a context.
func NewPCSCLiteBackend(socketPath string) (*PCSCLiteBackend, error) {
	if socketPath == "" {
		socketPath = "/var/run/pcscd/pcscd.comm"
	}
	return &PCSCLiteBackend{
		socketPath: socketPath,
		contexts:   make(map[uint32]*pcscContext),
		cardCtx:    make(map[uint32]uint32),
		cardReader: make(map[uint32]string),
		waiters:    make(map[*pcscWaiter]struct{}),
	}, nil
}

// open connects to pcscd and agrees on the protocol version.
func (p *PCSCLiteBackend) open() (net.Conn, uint32) {
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return nil, ScardENoService
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	conn, err := d.DialContext(context.Background(), "unix", p.socketPath)
	if err != nil {
		return nil, ScardENoService
	}
	if err := negotiateVersion(conn); err != nil {
		_ = conn.Close() // the connection was never used
		return nil, ScardENoService
	}
	return conn, ScardSuccess
}

// sendCommand sends a header and a command's struct.
func sendCommand(conn net.Conn, cmd uint32, buf []byte) error {
	msg := binary.LittleEndian.AppendUint32(make([]byte, 0, 8+len(buf)), length32(buf))
	msg = binary.LittleEndian.AppendUint32(msg, cmd)
	if _, err := conn.Write(append(msg, buf...)); err != nil {
		return fmt.Errorf("pcsclite write: %w", err)
	}
	return nil
}

// sendRecv sends a command and reads pcscd's answer into buf.
func sendRecv(conn net.Conn, cmd uint32, buf []byte) error {
	if err := sendCommand(conn, cmd, buf); err != nil {
		return err
	}
	if _, err := io.ReadFull(conn, buf); err != nil {
		return fmt.Errorf("pcsclite read: %w", err)
	}
	return nil
}

// getCtx returns a context's connection.
func (p *PCSCLiteBackend) getCtx(ctx uint32) (*pcscContext, bool) {
	p.mu.Lock()
	pc, ok := p.contexts[ctx]
	p.mu.Unlock()
	return pc, ok
}

// getCtxForCard returns the connection of a card handle's context.
func (p *PCSCLiteBackend) getCtxForCard(handle uint32) (*pcscContext, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ctx, ok := p.cardCtx[handle]
	if !ok {
		return nil, false
	}
	pc, ok := p.contexts[ctx]
	return pc, ok
}

// negotiateVersion sends CMD_GET_VERSION and requires pcscd to accept
// the backend's protocol.
func negotiateVersion(conn net.Conn) error {
	// version_struct: major(4) + minor(4) + rv(4).
	var buf [12]byte
	binary.LittleEndian.PutUint32(buf[0:4], pcscProtocolMajor)
	binary.LittleEndian.PutUint32(buf[4:8], pcscProtocolMinor)
	if err := sendRecv(conn, pcscCmdGetVersion, buf[:]); err != nil {
		return err
	}
	if rv := binary.LittleEndian.Uint32(buf[8:12]); rv != ScardSuccess {
		return fmt.Errorf("pcscd %d.%d refused protocol %d.%d: 0x%08X",
			binary.LittleEndian.Uint32(buf[0:4]), binary.LittleEndian.Uint32(buf[4:8]),
			pcscProtocolMajor, pcscProtocolMinor, rv)
	}
	return nil
}

// readReaderStates reads the READER_STATE array that pcscd sends.
func readReaderStates(conn net.Conn) ([]readerStateInfo, error) {
	data := make([]byte, pcscReaderStateSize*pcscMaxReaders)
	if _, err := io.ReadFull(conn, data); err != nil {
		return nil, err
	}
	var readers []readerStateInfo
	for i := range pcscMaxReaders {
		if rs := parseReaderState(data[i*pcscReaderStateSize : (i+1)*pcscReaderStateSize]); rs.Name != "" {
			readers = append(readers, rs)
		}
	}
	return readers, nil
}

// getReadersState sends CMD_GET_READERS_STATE and returns the readers
// pcscd knows.
func getReadersState(conn net.Conn) ([]readerStateInfo, error) {
	if err := sendCommand(conn, pcscCmdGetReadersState, nil); err != nil {
		return nil, err
	}
	return readReaderStates(conn)
}

// readerStateInfo is one READER_STATE.
type readerStateInfo struct {
	Name         string
	EventCounter uint32
	State        uint32 // pcscd's internal flags
	Sharing      uint32 // readerSharing, pcscSharingExclusive or a count
	ATR          []byte
	Protocol     uint32
}

// parseReaderState reads a 184-byte READER_STATE.
func parseReaderState(data []byte) readerStateInfo {
	var rs readerStateInfo
	if len(data) < pcscReaderStateSize {
		return rs
	}
	rs.Name = cString(data[0:pcscMaxReaderName])
	rs.EventCounter = binary.LittleEndian.Uint32(data[128:132])
	rs.State = binary.LittleEndian.Uint32(data[132:136])
	rs.Sharing = binary.LittleEndian.Uint32(data[136:140])
	atrLen := binary.LittleEndian.Uint32(data[176:180])
	if atrLen > 0 && atrLen <= pcscMaxATRSize {
		rs.ATR = slices.Clone(data[140 : 140+atrLen])
	}
	rs.Protocol = binary.LittleEndian.Uint32(data[180:184])
	return rs
}

// SCardStatus dwState values (MS-RDPESC 2.2.4), a sequence rather than
// the bits of SCARD_STATE.
const (
	scardUnknown    uint32 = 0
	scardAbsent     uint32 = 1
	scardPresent    uint32 = 2
	scardSwallowed  uint32 = 3
	scardPowered    uint32 = 4
	scardNegotiable uint32 = 5
	scardSpecific   uint32 = 6
)

// mapInternalToCardState converts pcscd's reader flags to SCardStatus's
// dwState.
func mapInternalToCardState(rs readerStateInfo) uint32 {
	switch {
	case rs.State&pcscStateSpecific != 0:
		return scardSpecific
	case rs.State&pcscStateNegotiable != 0:
		return scardNegotiable
	case rs.State&pcscStatePowered != 0:
		return scardPowered
	case rs.State&pcscStateSwallowed != 0:
		return scardSwallowed
	case rs.State&pcscStatePresent != 0:
		return scardPresent
	case rs.State&pcscStateAbsent != 0:
		return scardAbsent
	default:
		return scardUnknown
	}
}

// EstablishContext connects to pcscd and establishes a context, which
// keeps the connection until it is released.
func (p *PCSCLiteBackend) EstablishContext(scope uint32) (uint32, uint32) {
	conn, rc := p.open()
	if rc != ScardSuccess {
		return 0, rc
	}
	// establish_struct: scope(4) + hContext(4) + rv(4).
	var buf [12]byte
	binary.LittleEndian.PutUint32(buf[0:4], scope)
	if err := sendRecv(conn, pcscCmdEstablishContext, buf[:]); err != nil {
		_ = conn.Close() // the exchange already failed
		return 0, ScardFCommError
	}
	hContext := binary.LittleEndian.Uint32(buf[4:8])
	if rv := binary.LittleEndian.Uint32(buf[8:12]); rv != ScardSuccess {
		_ = conn.Close() // pcscd refused the context
		return 0, rv
	}
	p.mu.Lock()
	p.contexts[hContext] = &pcscContext{conn: conn}
	p.mu.Unlock()
	return hContext, ScardSuccess
}

// ReleaseContext releases a context and closes its connection, which
// ends its card handles.
func (p *PCSCLiteBackend) ReleaseContext(ctx uint32) uint32 {
	p.mu.Lock()
	pc, ok := p.contexts[ctx]
	delete(p.contexts, ctx)
	for h, c := range p.cardCtx {
		if c == ctx {
			delete(p.cardCtx, h)
			delete(p.cardReader, h)
		}
	}
	p.mu.Unlock()
	if !ok {
		return ScardEInvalidHandle
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	// release_struct: hContext(4) + rv(4).
	var buf [8]byte
	binary.LittleEndian.PutUint32(buf[0:4], ctx)
	err := sendRecv(pc.conn, pcscCmdReleaseContext, buf[:])
	if cerr := pc.conn.Close(); err == nil && cerr != nil {
		err = cerr
	}
	if err != nil {
		return ScardFCommError
	}
	return binary.LittleEndian.Uint32(buf[4:8])
}

// IsValidContext reports whether the backend holds ctx.
func (p *PCSCLiteBackend) IsValidContext(ctx uint32) uint32 {
	if _, ok := p.getCtx(ctx); !ok {
		return ScardEInvalidHandle
	}
	return ScardSuccess
}

// ListReaders returns every reader pcscd knows as a multi-string; pcscd
// has no reader groups, so groups is ignored.
func (p *PCSCLiteBackend) ListReaders(ctx uint32, _ []byte) ([]byte, uint32) {
	pc, ok := p.getCtx(ctx)
	if !ok {
		return nil, ScardEInvalidHandle
	}
	pc.mu.Lock()
	readers, err := getReadersState(pc.conn)
	pc.mu.Unlock()
	if err != nil {
		return nil, ScardFCommError
	}
	if len(readers) == 0 {
		return nil, ScardENoReadersAvailable
	}
	var names []byte
	for _, rs := range readers {
		names = append(append(names, rs.Name...), 0)
	}
	return append(names, 0), ScardSuccess
}

// GetStatusChange waits until a reader's state differs from the
// caller's, up to timeout milliseconds or without limit for
// 0xFFFFFFFF. It waits on a connection of its own, so that the
// context's other calls go on meanwhile; Cancel and Close end it.
func (p *PCSCLiteBackend) GetStatusChange(ctx uint32, timeout uint32, states []ScardReaderState) ([]ScardReaderState, uint32) {
	if _, ok := p.getCtx(ctx); !ok {
		return nil, ScardEInvalidHandle
	}
	conn, rc := p.open()
	if rc != ScardSuccess {
		return nil, rc
	}
	w := &pcscWaiter{ctx: ctx, conn: conn}
	p.mu.Lock()
	if p.closed {
		w.cancelled.Store(true)
	} else {
		p.waiters[w] = struct{}{}
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.waiters, w)
		p.mu.Unlock()
		_ = conn.Close() // closing also unregisters it from pcscd's events
	}()
	if w.cancelled.Load() {
		return nil, ScardECancelled
	}
	result, rc := waitStatusChange(conn, timeout, states)
	if w.cancelled.Load() {
		return nil, ScardECancelled
	}
	return result, rc
}

// waitStatusChange registers conn for pcscd's events, which also sends
// the reader states, and returns once they differ from states. Until
// then it waits for an event, after which pcscd has dropped the
// registration, and registers again, as pcsc-lite's client does.
func waitStatusChange(conn net.Conn, timeout uint32, states []ScardReaderState) ([]ScardReaderState, uint32) {
	var deadline time.Time
	if timeout != scardInfinite {
		deadline = time.Now().Add(time.Duration(timeout) * time.Millisecond)
	}
	result := make([]ScardReaderState, len(states))
	for {
		if err := sendCommand(conn, pcscCmdWaitReaderStateChange, nil); err != nil {
			return nil, ScardFCommError
		}
		readers, err := readReaderStates(conn)
		if err != nil {
			return pcscWaitError(result, err)
		}
		if compareReaderStates(states, readers, result) {
			return result, ScardSuccess
		}
		// A deadline that has passed, as for a timeout of 0, ends the
		// read at once.
		rv, err := readEvent(conn, deadline)
		if err != nil {
			return pcscWaitError(result, err)
		}
		if rv != ScardSuccess {
			return nil, rv
		}
	}
}

// readEvent waits until deadline, or without limit for a zero one, for
// pcscd's wait_reader_state_change { timeOut, rv }.
func readEvent(conn net.Conn, deadline time.Time) (uint32, error) {
	if err := conn.SetReadDeadline(deadline); err != nil {
		return 0, err
	}
	var buf [8]byte
	if _, err := io.ReadFull(conn, buf[:]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(buf[4:8]), nil
}

// pcscWaitError returns SCARD_E_TIMEOUT for a read that reached the
// timeout and SCARD_F_COMM_ERROR otherwise.
func pcscWaitError(result []ScardReaderState, err error) ([]ScardReaderState, uint32) {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return result, ScardETimeout
	}
	return nil, ScardFCommError
}

// compareReaderStates fills result with each reader's event state and
// reports whether any differs from the caller's current state.
func compareReaderStates(states []ScardReaderState, readers []readerStateInfo, result []ScardReaderState) bool {
	changed := false
	for i, st := range states {
		var c bool
		result[i], c = readerEventState(st, readers)
		changed = changed || c
	}
	return changed
}

// readerEventState returns the event state of one reader the caller
// asked about and whether it differs from the caller's.
func readerEventState(st ScardReaderState, readers []readerStateInfo) (ScardReaderState, bool) {
	out := ScardReaderState{Reader: st.Reader, CurrentState: st.CurrentState}
	if strings.HasPrefix(st.Reader, pnpReaderPrefix) {
		// The upper 16 bits carry the reader count; a caller that
		// sends 0 there does not know it yet.
		count, known := length32(readers), st.CurrentState>>16
		out.EventState = count << 16
		if count != known && known != 0 {
			out.EventState |= ScardStateChanged
			return out, true
		}
		return out, false
	}
	i := slices.IndexFunc(readers, func(rs readerStateInfo) bool { return rs.Name == st.Reader })
	if i < 0 {
		out.EventState = ScardStateUnknown
		if st.CurrentState&ScardStateUnknown == 0 {
			out.EventState |= ScardStateChanged
			return out, true
		}
		return out, false
	}
	rs := readers[i]
	evt, changed := readerFlags(st.CurrentState, rs)
	if rs.State&pcscStateAbsent == 0 && rs.State&pcscStatePresent != 0 {
		out.ATR = rs.ATR
	}
	if changed {
		evt |= ScardStateChanged
	}
	out.EventState = evt
	return out, changed
}

// readerFlags returns the SCARD_STATE flags and event counter of a
// reader pcscd reports, and whether they differ from cur, the caller's
// current state, as pcsc-lite's SCardGetStatusChange decides.
func readerFlags(cur uint32, rs readerStateInfo) (uint32, bool) {
	// The event counter goes in the upper 16 bits; a caller that sends
	// none there is not compared on it.
	evt := rs.EventCounter << 16
	changed := cur&0xFFFF0000 != 0 && rs.EventCounter != (cur>>16)&0xFFFF
	// A reader the caller knew as unknown is back.
	changed = changed || cur&ScardStateUnknown != 0
	presence, c := presenceFlags(cur, rs)
	changed = changed || c
	sharing, c := sharingFlags(cur, rs)
	changed = changed || c
	return evt | presence | sharing, changed || cur == ScardStateUnaware
}

// presenceFlags returns SCARD_STATE_EMPTY or PRESENT, with MUTE for a
// swallowed card, and whether that changed from cur.
func presenceFlags(cur uint32, rs readerStateInfo) (uint32, bool) {
	switch {
	case rs.State&pcscStateAbsent != 0:
		return ScardStateEmpty, cur&ScardStatePresent != 0
	case rs.State&pcscStatePresent != 0:
		mute := rs.State&pcscStateSwallowed != 0
		changed := cur&ScardStateEmpty != 0 || mute != (cur&ScardStateMute != 0)
		if mute {
			return ScardStatePresent | ScardStateMute, changed
		}
		return ScardStatePresent, changed
	}
	return 0, false
}

// sharingFlags returns SCARD_STATE_EXCLUSIVE or INUSE and whether that
// changed from cur.
func sharingFlags(cur uint32, rs readerStateInfo) (uint32, bool) {
	switch {
	case rs.Sharing == pcscSharingExclusive:
		return ScardStateExclusive, cur&ScardStateInuse != 0
	case rs.Sharing >= 1 && rs.Sharing <= math.MaxInt32:
		if rs.State&pcscStatePresent == 0 {
			return 0, false
		}
		return ScardStateInuse, cur&ScardStateExclusive != 0
	}
	return 0, cur&(ScardStateInuse|ScardStateExclusive) != 0
}

// Connect connects to a reader. pcscd takes reader names up to 127
// bytes, so a longer one is unknown rather than cut short.
func (p *PCSCLiteBackend) Connect(ctx uint32, reader string, shareMode, preferredProtocol uint32) (uint32, uint32, uint32) {
	if len(reader) >= pcscMaxReaderName {
		return 0, 0, ScardEUnknownReader
	}
	pc, ok := p.getCtx(ctx)
	if !ok {
		return 0, 0, ScardEInvalidHandle
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	// connect_struct: hContext(4) + szReader(128) + dwShareMode(4) +
	// dwPreferredProtocols(4) + hCard(4) + dwActiveProtocol(4) + rv(4).
	var buf [152]byte
	binary.LittleEndian.PutUint32(buf[0:4], ctx)
	copy(buf[4:4+pcscMaxReaderName], reader)
	binary.LittleEndian.PutUint32(buf[132:136], shareMode)
	binary.LittleEndian.PutUint32(buf[136:140], preferredProtocol)
	if err := sendRecv(pc.conn, pcscCmdConnect, buf[:]); err != nil {
		return 0, 0, ScardFCommError
	}
	hCard := binary.LittleEndian.Uint32(buf[140:144])
	activeProtocol := binary.LittleEndian.Uint32(buf[144:148])
	rv := binary.LittleEndian.Uint32(buf[148:152])
	if rv == ScardSuccess {
		p.mu.Lock()
		p.cardCtx[hCard] = ctx
		p.cardReader[hCard] = reader
		p.mu.Unlock()
	}
	return hCard, activeProtocol, rv
}

// Disconnect disconnects a card handle.
func (p *PCSCLiteBackend) Disconnect(handle uint32, disposition uint32) uint32 {
	pc, ok := p.getCtxForCard(handle)
	if !ok {
		return ScardEInvalidHandle
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	// disconnect_struct: hCard(4) + dwDisposition(4) + rv(4).
	var buf [12]byte
	binary.LittleEndian.PutUint32(buf[0:4], handle)
	binary.LittleEndian.PutUint32(buf[4:8], disposition)
	if err := sendRecv(pc.conn, pcscCmdDisconnect, buf[:]); err != nil {
		return ScardFCommError
	}
	rv := binary.LittleEndian.Uint32(buf[8:12])
	if rv == ScardSuccess {
		p.mu.Lock()
		delete(p.cardCtx, handle)
		delete(p.cardReader, handle)
		p.mu.Unlock()
	}
	return rv
}

// Reconnect reconnects a card handle.
func (p *PCSCLiteBackend) Reconnect(handle uint32, shareMode, preferredProtocol, disposition uint32) (uint32, uint32) {
	pc, ok := p.getCtxForCard(handle)
	if !ok {
		return 0, ScardEInvalidHandle
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	// reconnect_struct: hCard(4) + dwShareMode(4) +
	// dwPreferredProtocols(4) + dwInitialization(4) +
	// dwActiveProtocol(4) + rv(4).
	var buf [24]byte
	binary.LittleEndian.PutUint32(buf[0:4], handle)
	binary.LittleEndian.PutUint32(buf[4:8], shareMode)
	binary.LittleEndian.PutUint32(buf[8:12], preferredProtocol)
	binary.LittleEndian.PutUint32(buf[12:16], disposition)
	if err := sendRecv(pc.conn, pcscCmdReconnect, buf[:]); err != nil {
		return 0, ScardFCommError
	}
	return binary.LittleEndian.Uint32(buf[16:20]), binary.LittleEndian.Uint32(buf[20:24])
}

// cardCommand sends a card handle's command whose struct is the handle
// and an rv, with an optional field between them, and returns the rv.
func (p *PCSCLiteBackend) cardCommand(handle, cmd uint32, extra ...uint32) uint32 {
	pc, ok := p.getCtxForCard(handle)
	if !ok {
		return ScardEInvalidHandle
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	buf := binary.LittleEndian.AppendUint32(nil, handle)
	for _, v := range extra {
		buf = binary.LittleEndian.AppendUint32(buf, v)
	}
	buf = append(buf, 0, 0, 0, 0)
	if err := sendRecv(pc.conn, cmd, buf); err != nil {
		return ScardFCommError
	}
	return binary.LittleEndian.Uint32(buf[len(buf)-4:])
}

// BeginTransaction sends begin_struct { hCard, rv }.
func (p *PCSCLiteBackend) BeginTransaction(handle uint32) uint32 {
	return p.cardCommand(handle, pcscCmdBeginTransaction)
}

// EndTransaction sends end_struct { hCard, dwDisposition, rv }.
func (p *PCSCLiteBackend) EndTransaction(handle uint32, disposition uint32) uint32 {
	return p.cardCommand(handle, pcscCmdEndTransaction, disposition)
}

// Status checks the card handle and returns its reader's state.
func (p *PCSCLiteBackend) Status(handle uint32) (string, uint32, uint32, []byte, uint32) {
	if rv := p.cardCommand(handle, pcscCmdStatus); rv != ScardSuccess {
		return "", 0, 0, nil, rv
	}
	pc, ok := p.getCtxForCard(handle)
	if !ok {
		return "", 0, 0, nil, ScardEInvalidHandle
	}
	pc.mu.Lock()
	readers, err := getReadersState(pc.conn)
	pc.mu.Unlock()
	if err != nil {
		return "", 0, 0, nil, ScardFCommError
	}
	p.mu.Lock()
	name := p.cardReader[handle]
	p.mu.Unlock()
	for _, rs := range readers {
		if rs.Name == name {
			return rs.Name, mapInternalToCardState(rs), rs.Protocol, rs.ATR, ScardSuccess
		}
	}
	return name, 0, 0, nil, ScardSuccess
}

// readReply reads the n bytes of data pcscd sends after a struct. A
// length past what the backend asked for leaves the connection out of
// step, so it is closed.
func readReply(pc *pcscContext, n uint32) ([]byte, uint32) {
	if n > pcscMaxBufferSizeExt {
		_ = pc.conn.Close() // the stream cannot be followed any more
		return nil, ScardFCommError
	}
	if n == 0 {
		return nil, ScardSuccess
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(pc.conn, buf); err != nil {
		return nil, ScardFCommError
	}
	return buf, ScardSuccess
}

// Transmit sends an APDU with the send PCI's protocol and returns the
// card's response.
func (p *PCSCLiteBackend) Transmit(handle uint32, sendPCI, sendBuf []byte) ([]byte, []byte, uint32) {
	pc, ok := p.getCtxForCard(handle)
	if !ok {
		return nil, nil, ScardEInvalidHandle
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	var sendProtocol uint32
	if len(sendPCI) >= 4 {
		sendProtocol = binary.LittleEndian.Uint32(sendPCI[0:4])
	}
	// transmit_struct: hCard(4) + ioSendPciProtocol(4) +
	// ioSendPciLength(4) + cbSendLength(4) + ioRecvPciProtocol(4) +
	// ioRecvPciLength(4) + pcbRecvLength(4) + rv(4).
	var buf [32]byte
	binary.LittleEndian.PutUint32(buf[0:4], handle)
	binary.LittleEndian.PutUint32(buf[4:8], sendProtocol)
	binary.LittleEndian.PutUint32(buf[8:12], 8)
	binary.LittleEndian.PutUint32(buf[12:16], length32(sendBuf))
	binary.LittleEndian.PutUint32(buf[24:28], pcscMaxBufferSizeExt)
	if err := sendCommand(pc.conn, pcscCmdTransmit, buf[:]); err != nil {
		return nil, nil, ScardFCommError
	}
	if _, err := pc.conn.Write(sendBuf); err != nil {
		return nil, nil, ScardFCommError
	}
	if _, err := io.ReadFull(pc.conn, buf[:]); err != nil {
		return nil, nil, ScardFCommError
	}
	if rv := binary.LittleEndian.Uint32(buf[28:32]); rv != ScardSuccess {
		return nil, nil, rv
	}
	recvBuf, rc := readReply(pc, binary.LittleEndian.Uint32(buf[24:28]))
	if rc != ScardSuccess {
		return nil, nil, rc
	}
	recvPCI := binary.LittleEndian.AppendUint32(nil, binary.LittleEndian.Uint32(buf[16:20]))
	return binary.LittleEndian.AppendUint32(recvPCI, 8), recvBuf, ScardSuccess
}

// Control sends a reader control code and returns the reader's output.
func (p *PCSCLiteBackend) Control(handle uint32, controlCode uint32, inBuf []byte) ([]byte, uint32) {
	pc, ok := p.getCtxForCard(handle)
	if !ok {
		return nil, ScardEInvalidHandle
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	// control_struct: hCard(4) + dwControlCode(4) + cbSendLength(4) +
	// cbRecvLength(4) + dwBytesReturned(4) + rv(4).
	var buf [24]byte
	binary.LittleEndian.PutUint32(buf[0:4], handle)
	binary.LittleEndian.PutUint32(buf[4:8], controlCode)
	binary.LittleEndian.PutUint32(buf[8:12], length32(inBuf))
	binary.LittleEndian.PutUint32(buf[12:16], pcscMaxBufferSizeExt)
	if err := sendCommand(pc.conn, pcscCmdControl, buf[:]); err != nil {
		return nil, ScardFCommError
	}
	if _, err := pc.conn.Write(inBuf); err != nil {
		return nil, ScardFCommError
	}
	if _, err := io.ReadFull(pc.conn, buf[:]); err != nil {
		return nil, ScardFCommError
	}
	if rv := binary.LittleEndian.Uint32(buf[20:24]); rv != ScardSuccess {
		return nil, rv
	}
	return readReply(pc, binary.LittleEndian.Uint32(buf[16:20]))
}

// GetAttrib returns a reader attribute.
func (p *PCSCLiteBackend) GetAttrib(handle uint32, attrID uint32) ([]byte, uint32) {
	pc, ok := p.getCtxForCard(handle)
	if !ok {
		return nil, ScardEInvalidHandle
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	// getset_struct: hCard(4) + dwAttrId(4) +
	// pbAttr(MAX_BUFFER_SIZE_EXTENDED) + cbAttrLen(4) + rv(4).
	const lenAt = 8 + pcscMaxBufferSizeExt
	buf := make([]byte, lenAt+8)
	binary.LittleEndian.PutUint32(buf[0:4], handle)
	binary.LittleEndian.PutUint32(buf[4:8], attrID)
	binary.LittleEndian.PutUint32(buf[lenAt:lenAt+4], pcscMaxBufferSizeExt)
	if err := sendRecv(pc.conn, pcscCmdGetAttrib, buf); err != nil {
		return nil, ScardFCommError
	}
	if rv := binary.LittleEndian.Uint32(buf[lenAt+4:]); rv != ScardSuccess {
		return nil, rv
	}
	n := binary.LittleEndian.Uint32(buf[lenAt : lenAt+4])
	if n > pcscMaxBufferSizeExt {
		return nil, ScardFCommError
	}
	return slices.Clone(buf[8 : 8+n]), ScardSuccess
}

// endWaits cancels the waits match selects by closing their
// connections.
func (p *PCSCLiteBackend) endWaits(match func(*pcscWaiter) bool) {
	for w := range p.waiters {
		if match(w) {
			w.cancelled.Store(true)
			_ = w.conn.Close() // the wait sees the error and its flag
		}
	}
}

// Cancel ends the GetStatusChange calls waiting on ctx with
// SCARD_E_CANCELLED.
func (p *PCSCLiteBackend) Cancel(ctx uint32) uint32 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.contexts[ctx]; !ok {
		return ScardEInvalidHandle
	}
	p.endWaits(func(w *pcscWaiter) bool { return w.ctx == ctx })
	return ScardSuccess
}

// Close ends every wait and closes every context's connection, which
// makes pcscd release the contexts and their card handles. The backend
// then refuses new contexts.
func (p *PCSCLiteBackend) Close() error {
	p.mu.Lock()
	p.closed = true
	p.endWaits(func(*pcscWaiter) bool { return true })
	contexts := p.contexts
	p.contexts = make(map[uint32]*pcscContext)
	p.cardCtx = make(map[uint32]uint32)
	p.cardReader = make(map[uint32]string)
	p.mu.Unlock()
	var errs []error
	for _, pc := range contexts {
		if err := pc.conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// cString returns the text before the first null in b.
func cString(b []byte) string {
	if i := slices.Index(b, 0); i >= 0 {
		return string(b[:i])
	}
	return string(b)
}
