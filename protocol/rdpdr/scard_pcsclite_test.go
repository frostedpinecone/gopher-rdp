//go:build linux || darwin

package rdpdr

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// pnpReader is the pseudo-reader whose state counts the readers.
const pnpReader = `\\?PnP?\Notification`

// statusChangeResult is what a GetStatusChange in a goroutine returned.
type statusChangeResult struct {
	states []ScardReaderState
	rc     uint32
}

// startStatusChange runs GetStatusChange on the PnP reader, which
// changes only when a reader comes or goes, in a goroutine.
func startStatusChange(b ScardBackend, ctx, timeout uint32) <-chan statusChangeResult {
	done := make(chan statusChangeResult, 1)
	go func() {
		states, rc := b.GetStatusChange(ctx, timeout,
			[]ScardReaderState{{Reader: pnpReader}})
		done <- statusChangeResult{states, rc}
	}()
	return done
}

// fakeReader is a reader the fake pcscd reports.
type fakeReader struct {
	name    string
	events  uint32
	state   uint32
	sharing uint32
}

// fakePCSCD answers the pcsc-lite protocol on a Unix socket: enough of
// it to establish contexts, report readers and their events, connect
// and transmit.
type fakePCSCD struct {
	t    *testing.T
	path string

	mu        sync.Mutex
	versions  [][2]uint32 // protocol versions clients announced
	commands  []uint32
	readers   []fakeReader
	waiting   []net.Conn
	conns     []net.Conn
	contexts  uint32 // contexts established so far
	versionRV uint32
	replyLen  uint32 // the data length Transmit and Control report
}

// newFakePCSCD starts a fake pcscd that stops with the test. Its socket
// path is relative to the test's own working directory, as a temporary
// directory's absolute path can pass the 104 bytes macOS allows.
func newFakePCSCD(t *testing.T) *fakePCSCD {
	t.Helper()
	t.Chdir(t.TempDir())
	f := &fakePCSCD{t: t, path: "pcscd.comm"}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", f.path)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		if err := ln.Close(); err != nil {
			t.Errorf("close listener: %v", err)
		}
		// A client that failed its test may still hold a connection.
		f.mu.Lock()
		for _, c := range f.conns {
			if err := c.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				t.Errorf("close connection: %v", err)
			}
		}
		f.mu.Unlock()
		wg.Wait()
	})
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.conns = append(f.conns, conn)
			f.mu.Unlock()
			wg.Go(func() { f.serve(conn) })
		}
	})
	return f
}

// seen returns how many times the fake received cmd.
func (f *fakePCSCD) seen(cmd uint32) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.commands {
		if c == cmd {
			n++
		}
	}
	return n
}

// awaitRegistered waits until clients have registered for events n
// times.
func (f *fakePCSCD) awaitRegistered(n int) {
	f.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for f.seen(pcscCmdWaitReaderStateChange) < n {
		if time.Now().After(deadline) {
			f.t.Fatalf("%d registrations after 5 s, want %d", f.seen(pcscCmdWaitReaderStateChange), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// set changes the fake's state under its lock.
func (f *fakePCSCD) set(change func(f *fakePCSCD)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

// announced returns the protocol versions clients announced.
func (f *fakePCSCD) announced() [][2]uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.versions)
}

// signal sends an event to every registered connection and, as pcscd
// does, drops their registrations.
func (f *fakePCSCD) signal(readers ...fakeReader) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readers = readers
	for _, c := range f.waiting {
		if _, err := c.Write(make([]byte, 8)); err != nil {
			f.t.Errorf("event: %v", err)
		}
	}
	f.waiting = nil
}

// states returns the READER_STATE array for the fake's readers.
func (f *fakePCSCD) states() []byte {
	b := make([]byte, pcscReaderStateSize*pcscMaxReaders)
	for i, r := range f.readers {
		e := b[i*pcscReaderStateSize:]
		copy(e, r.name)
		binary.LittleEndian.PutUint32(e[128:], r.events)
		binary.LittleEndian.PutUint32(e[132:], r.state)
		binary.LittleEndian.PutUint32(e[136:], r.sharing)
	}
	return b
}

// serve answers one connection's commands until it closes.
func (f *fakePCSCD) serve(conn net.Conn) {
	defer func() {
		if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			f.t.Errorf("close: %v", err)
		}
	}()
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			return
		}
		body := make([]byte, binary.LittleEndian.Uint32(hdr[0:4]))
		if _, err := io.ReadFull(conn, body); err != nil {
			return
		}
		reply := f.answer(conn, binary.LittleEndian.Uint32(hdr[4:8]), body)
		if _, err := conn.Write(reply); err != nil {
			return
		}
	}
}

// answer records a command and returns its reply.
func (f *fakePCSCD) answer(conn net.Conn, cmd uint32, body []byte) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, cmd)
	le := binary.LittleEndian
	switch cmd {
	case pcscCmdGetVersion:
		f.versions = append(f.versions, [2]uint32{le.Uint32(body), le.Uint32(body[4:])})
		return le.AppendUint32(le.AppendUint32(le.AppendUint32(nil, 4), 6), f.versionRV)
	case pcscCmdEstablishContext:
		f.contexts++
		le.PutUint32(body[4:], 0x1A2A+f.contexts)
	case pcscCmdGetReadersState:
		return f.states()
	case pcscCmdWaitReaderStateChange:
		f.waiting = append(f.waiting, conn)
		return f.states()
	case pcscCmdConnect:
		le.PutUint32(body[140:], 0x5C)
	case pcscCmdTransmit, pcscCmdControl, pcscCmdGetAttrib:
		// The data Transmit and Control send after the struct is not
		// read: the tests that use them end the connection.
		le.PutUint32(body[len(body)-8:], f.replyLen)
	}
	return body
}

// newFakeBackend returns a backend for f with an established context.
func newFakeBackend(t *testing.T, f *fakePCSCD) (*PCSCLiteBackend, uint32) {
	t.Helper()
	b, err := NewPCSCLiteBackend(f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := b.Close(); err != nil {
			t.Errorf("close backend: %v", err)
		}
	})
	ctx, rc := b.EstablishContext(ScardScopeSystem)
	if rc != ScardSuccess {
		t.Fatalf("EstablishContext = 0x%08X", rc)
	}
	return b, ctx
}

// awaitResult waits for a GetStatusChange started in a goroutine.
func awaitResult(t *testing.T, done <-chan statusChangeResult, what string) statusChangeResult {
	t.Helper()
	select {
	case got := <-done:
		return got
	case <-time.After(5 * time.Second):
		t.Fatalf("GetStatusChange still waiting 5 s after %s", what)
		return statusChangeResult{}
	}
}

// TestPCSCLiteVersion checks that the backend announces protocol 4.4,
// for which pcscd sends reader states with each registration, and
// refuses a pcscd that does not accept it.
func TestPCSCLiteVersion(t *testing.T) {
	f := newFakePCSCD(t)
	newFakeBackend(t, f)
	if got, want := f.announced(), [][2]uint32{{4, 4}}; !slices.Equal(got, want) {
		t.Errorf("announced versions %v, want %v", got, want)
	}
	f.set(func(f *fakePCSCD) { f.versionRV = ScardEServiceStopped })
	b, err := NewPCSCLiteBackend(f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := b.Close(); err != nil {
			t.Errorf("close backend: %v", err)
		}
	})
	if _, rc := b.EstablishContext(ScardScopeSystem); rc != ScardENoService {
		t.Errorf("EstablishContext with a refused version = 0x%08X, want SCARD_E_NO_SERVICE", rc)
	}
	if n := f.seen(pcscCmdEstablishContext); n != 1 {
		t.Errorf("%d EstablishContext commands, want only the first backend's", n)
	}
}

// TestPCSCLiteStatusChangeTimeout checks that a wait with nothing to
// report ends with SCARD_E_TIMEOUT once its timeout passes.
func TestPCSCLiteStatusChangeTimeout(t *testing.T) {
	f := newFakePCSCD(t)
	b, ctx := newFakeBackend(t, f)
	start := time.Now()
	got := awaitResult(t, startStatusChange(b, ctx, 200), "its 200 ms timeout")
	if got.rc != ScardETimeout {
		t.Errorf("GetStatusChange = 0x%08X, want SCARD_E_TIMEOUT", got.rc)
	}
	if waited := time.Since(start); waited < 200*time.Millisecond {
		t.Errorf("returned after %v, before its timeout", waited)
	}
	if n := f.seen(pcscCmdWaitReaderStateChange); n != 1 {
		t.Errorf("registered %d times, want 1", n)
	}
}

// TestPCSCLiteCancel checks that Cancel ends every wait on its context
// with SCARD_E_CANCELLED and leaves another context's waiting.
func TestPCSCLiteCancel(t *testing.T) {
	f := newFakePCSCD(t)
	b, ctx := newFakeBackend(t, f)
	other, rc := b.EstablishContext(ScardScopeSystem)
	if rc != ScardSuccess || other == ctx {
		t.Fatalf("second EstablishContext = %#x, 0x%08X", other, rc)
	}
	first := startStatusChange(b, ctx, scardInfinite)
	second := startStatusChange(b, ctx, scardInfinite)
	third := startStatusChange(b, other, scardInfinite)
	f.awaitRegistered(3)
	if rc := b.Cancel(ctx); rc != ScardSuccess {
		t.Errorf("Cancel = 0x%08X", rc)
	}
	for _, done := range []<-chan statusChangeResult{first, second} {
		if got := awaitResult(t, done, "Cancel"); got.rc != ScardECancelled {
			t.Errorf("GetStatusChange = 0x%08X, want SCARD_E_CANCELLED", got.rc)
		}
	}
	select {
	case got := <-third:
		t.Errorf("Cancel of another context ended a wait with 0x%08X", got.rc)
	case <-time.After(100 * time.Millisecond):
	}
	if rc := b.Cancel(other); rc != ScardSuccess {
		t.Errorf("Cancel = 0x%08X", rc)
	}
	if got := awaitResult(t, third, "its Cancel"); got.rc != ScardECancelled {
		t.Errorf("GetStatusChange = 0x%08X, want SCARD_E_CANCELLED", got.rc)
	}
	if rc := b.Cancel(0x999); rc != ScardEInvalidHandle {
		t.Errorf("Cancel of an unknown context = 0x%08X", rc)
	}
}

// TestPCSCLiteCloseEndsWait checks that closing the backend ends a
// wait and refuses new contexts.
func TestPCSCLiteCloseEndsWait(t *testing.T) {
	f := newFakePCSCD(t)
	b, ctx := newFakeBackend(t, f)
	done := startStatusChange(b, ctx, scardInfinite)
	f.awaitRegistered(1)
	if err := b.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if got := awaitResult(t, done, "Close"); got.rc != ScardECancelled {
		t.Errorf("GetStatusChange = 0x%08X, want SCARD_E_CANCELLED", got.rc)
	}
	if _, rc := b.EstablishContext(ScardScopeSystem); rc != ScardENoService {
		t.Errorf("EstablishContext after Close = 0x%08X, want SCARD_E_NO_SERVICE", rc)
	}
}

// TestPCSCLiteStatusChangeEvents checks that an event which leaves the
// caller's reader as it was makes the backend register and wait again,
// and that the next one, which empties the reader, ends the wait.
func TestPCSCLiteStatusChangeEvents(t *testing.T) {
	f := newFakePCSCD(t)
	present := fakeReader{name: "R1", events: 1, state: pcscStatePresent | pcscStatePowered}
	f.set(func(f *fakePCSCD) { f.readers = []fakeReader{present} })
	b, ctx := newFakeBackend(t, f)
	done := make(chan statusChangeResult, 1)
	go func() {
		states, rc := b.GetStatusChange(ctx, scardInfinite, []ScardReaderState{
			{Reader: "R1", CurrentState: 1<<16 | ScardStatePresent},
		})
		done <- statusChangeResult{states, rc}
	}()
	f.awaitRegistered(1)
	f.signal(present, fakeReader{name: "R2", events: 1, state: pcscStateAbsent})
	f.awaitRegistered(2)
	f.signal(fakeReader{name: "R1", events: 2, state: pcscStateAbsent})
	got := awaitResult(t, done, "the reader emptied")
	want := []ScardReaderState{{Reader: "R1", CurrentState: 1<<16 | ScardStatePresent,
		EventState: 2<<16 | ScardStateEmpty | ScardStateChanged}}
	if got.rc != ScardSuccess || len(got.states) != 1 || got.states[0].Reader != want[0].Reader ||
		got.states[0].EventState != want[0].EventState {
		t.Errorf("GetStatusChange = %v, 0x%08X; want %v", got.states, got.rc, want)
	}
	if n := f.seen(pcscCmdWaitReaderStateChange); n != 3 {
		t.Errorf("registered %d times, want 3", n)
	}
}

// TestPCSCLiteLongReaderName checks that a reader name too long for
// pcscd's 128-byte field fails as unknown instead of being cut short.
func TestPCSCLiteLongReaderName(t *testing.T) {
	f := newFakePCSCD(t)
	b, ctx := newFakeBackend(t, f)
	if _, _, rc := b.Connect(ctx, strings.Repeat("r", 128), ScardShareShared, ScardProtocolT1); rc != ScardEUnknownReader {
		t.Errorf("Connect with a 128-byte name = 0x%08X, want SCARD_E_UNKNOWN_READER", rc)
	}
	if n := f.seen(pcscCmdConnect); n != 0 {
		t.Errorf("%d Connect commands reached pcscd", n)
	}
	if _, _, rc := b.Connect(ctx, strings.Repeat("r", 127), ScardShareShared, ScardProtocolT1); rc != ScardSuccess {
		t.Errorf("Connect with a 127-byte name = 0x%08X", rc)
	}
}

// TestPCSCLiteReplyLength checks that a reply longer than the backend
// asked pcscd for fails without being read.
func TestPCSCLiteReplyLength(t *testing.T) {
	calls := map[string]func(b *PCSCLiteBackend, handle uint32) uint32{
		"Transmit": func(b *PCSCLiteBackend, handle uint32) uint32 {
			_, _, rc := b.Transmit(handle, nil, []byte{0, 0xB0, 0, 0})
			return rc
		},
		"Control": func(b *PCSCLiteBackend, handle uint32) uint32 {
			_, rc := b.Control(handle, 1, nil)
			return rc
		},
		"GetAttrib": func(b *PCSCLiteBackend, handle uint32) uint32 {
			_, rc := b.GetAttrib(handle, 1)
			return rc
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			f := newFakePCSCD(t)
			f.set(func(f *fakePCSCD) { f.replyLen = pcscMaxBufferSizeExt + 1 })
			b, ctx := newFakeBackend(t, f)
			handle, _, rc := b.Connect(ctx, "R1", ScardShareShared, ScardProtocolT1)
			if rc != ScardSuccess {
				t.Fatalf("Connect = 0x%08X", rc)
			}
			done := make(chan uint32, 1)
			go func() { done <- call(b, handle) }()
			select {
			case rc := <-done:
				if rc != ScardFCommError {
					t.Errorf("%d-byte reply = 0x%08X, want SCARD_F_COMM_ERROR", pcscMaxBufferSizeExt+1, rc)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("still reading a %d-byte reply after 5 s", pcscMaxBufferSizeExt+1)
			}
		})
	}
}

// TestPCSCLiteReaderStates checks each rule by which a reader's state
// differs from the caller's, as pcsc-lite's SCardGetStatusChange
// decides them.
func TestPCSCLiteReaderStates(t *testing.T) {
	readers := []readerStateInfo{
		{Name: "present", EventCounter: 3, State: pcscStatePresent | pcscStatePowered, ATR: []byte{0x3B, 1}},
		{Name: "empty", EventCounter: 2, State: pcscStateAbsent},
		{Name: "mute", EventCounter: 1, State: pcscStatePresent | pcscStateSwallowed},
		{Name: "exclusive", EventCounter: 1, State: pcscStatePresent, Sharing: pcscSharingExclusive},
		{Name: "shared", EventCounter: 1, State: pcscStatePresent, Sharing: 2},
		{Name: "shared empty", State: pcscStateAbsent, Sharing: 1},
		{Name: "both", State: pcscStateAbsent | pcscStatePresent, ATR: []byte{0x3B, 2}},
	}
	const (
		present   = ScardStatePresent
		empty     = ScardStateEmpty
		changed   = ScardStateChanged
		mute      = ScardStateMute
		inuse     = ScardStateInuse
		exclusive = ScardStateExclusive
	)
	for _, c := range []struct {
		why, reader string
		cur, want   uint32
	}{
		{"unchanged", "present", 3<<16 | present, 3<<16 | present},
		{"new event count", "present", 2<<16 | present, 3<<16 | present | changed},
		{"no event count to compare", "present", present, 3<<16 | present},
		{"card inserted", "present", 3<<16 | empty, 3<<16 | present | changed},
		{"reader back", "present", 3<<16 | present | ScardStateUnknown, 3<<16 | present | changed},
		{"caller unaware", "present", ScardStateUnaware, 3<<16 | present | changed},
		{"card removed", "empty", 2<<16 | present, 2<<16 | empty | changed},
		{"still empty", "empty", 2<<16 | empty, 2<<16 | empty},
		{"card went mute", "mute", 1<<16 | present, 1<<16 | present | mute | changed},
		{"still mute", "mute", 1<<16 | present | mute, 1<<16 | present | mute},
		{"no longer mute", "present", 3<<16 | present | mute, 3<<16 | present | changed},
		{"held exclusively", "exclusive", 1<<16 | present | inuse, 1<<16 | present | exclusive | changed},
		{"still exclusive", "exclusive", 1<<16 | present | exclusive, 1<<16 | present | exclusive},
		{"now shared", "shared", 1<<16 | present | exclusive, 1<<16 | present | inuse | changed},
		{"still shared", "shared", 1<<16 | present | inuse, 1<<16 | present | inuse},
		{"shared without a card", "shared empty", empty | exclusive, empty},
		{"no longer in use", "present", 3<<16 | present | inuse, 3<<16 | present | changed},
		{"no longer exclusive", "present", 3<<16 | present | exclusive, 3<<16 | present | changed},
		{"reader gone", "gone", present, ScardStateUnknown | changed},
		{"still gone", "gone", ScardStateUnknown, ScardStateUnknown},
		{"same reader count", pnpReader, 7 << 16, 7 << 16},
		{"new reader count", pnpReader, 6 << 16, 7<<16 | changed},
		{"reader count unknown", pnpReader, 0, 7 << 16},
	} {
		got, gotChanged := readerEventState(ScardReaderState{Reader: c.reader, CurrentState: c.cur}, readers)
		if got.EventState != c.want || gotChanged != (c.want&changed != 0) || got.Reader != c.reader || got.CurrentState != c.cur {
			t.Errorf("%s: %+v, changed %v; want event state %#x", c.why, got, gotChanged, c.want)
		}
	}
	got, _ := readerEventState(ScardReaderState{Reader: "present"}, readers)
	if string(got.ATR) != "\x3b\x01" {
		t.Errorf("present card's ATR %x, want 3b01", got.ATR)
	}
	for _, name := range []string{"empty", "both"} {
		if got, _ := readerEventState(ScardReaderState{Reader: name}, readers); got.ATR != nil {
			t.Errorf("%s reader's ATR %x", name, got.ATR)
		}
	}
}
