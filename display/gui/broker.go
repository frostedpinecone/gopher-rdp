//go:build gui

package gui

import (
	"context"
	"errors"
	"image"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"sync"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpsnd"
)

// MonitorInfo describes a monitor for the broker.
type MonitorInfo struct {
	X, Y          int
	Width, Height int
	Primary       bool
}

// childProc holds the process and pipes for a child.
type childProc struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdout  io.ReadCloser
	writeCh chan []byte // buffered channel for async writes
	queueMu sync.Mutex
	pending *windowBacklog // under queueMu, never held over a pipe write
	dialog  dialogMail
	done    chan struct{}
	exited  bool // guarded by the broker's mu
}

// windowBacklog holds just the latest control messages and one request
// for the monitor's pixels until the older pipe messages have drained.
type windowBacklog struct {
	locks, resize, cursor, clipboard []byte
	repaint                          bool
}

// brokerState holds shared mutable state for the broker.
type brokerState struct {
	mu       sync.Mutex
	monitors []MonitorInfo // the session's layout, which the windows show
	pending  []MonitorInfo // accepted by the client, not confirmed yet
	deferred []MonitorInfo // requested while the session was down
	children []*childProc
	opts     rdp.Options // of the first client
	log      *slog.Logger
	retries  *retrier

	// dialog is what covers the session, sent at dialogAt and shown by
	// window dialogOn. over is set once the session ended, until Retry
	// starts the next one of sessions.
	dialog   dialogState
	dialogAt time.Time
	dialogOn int
	over     bool
	sessions int

	quit     chan struct{} // closed when every window is to close
	quitOnce sync.Once

	clientMu sync.Mutex // taken after mu
	client   *rdp.Client

	clipMu       sync.Mutex
	lastClipText string
	hasClipText  bool
}

// newBroker returns the broker of a client that connected with opts.
func newBroker(client *rdp.Client, opts *rdp.Options, monitors []MonitorInfo, log *slog.Logger, options retryOptions) *brokerState {
	return &brokerState{
		monitors: monitors,
		children: make([]*childProc, len(monitors)),
		opts:     *opts,
		log:      log,
		retries:  &retrier{retryOptions: options},
		dialogOn: -1,
		quit:     make(chan struct{}),
		client:   client,
	}
}

// current returns the client of the session, or of the retry that is to
// start the next one.
func (s *brokerState) current() *rdp.Client {
	s.clientMu.Lock()
	defer s.clientMu.Unlock()
	return s.client
}

// setCurrent replaces the client.
func (s *brokerState) setCurrent(client *rdp.Client) {
	s.clientMu.Lock()
	defer s.clientMu.Unlock()
	s.client = client
}

// RunMulti launches one Ebiten child process per monitor and routes RDP
// callbacks between the client and child processes. The children log to
// childLog, the CLI's log file, or without one to stderr. It returns when
// the windows are closed, which after the end of the session waits for the
// user to dismiss the dialog about it. The options are those of [Run].
func RunMulti(client *rdp.Client, opts *rdp.Options, monitors []MonitorInfo, childLog *os.File, options ...Option) error {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	logger = logger.With("component", "GUI")

	state := newBroker(client, opts, monitors, logger, newRetryOptions(options))
	for i, mon := range monitors {
		child, err := spawnChild(i, mon, opts, childLog, logger)
		if err != nil {
			for _, started := range state.children[:i] {
				state.stopChild(started)
			}
			return err
		}
		state.children[i] = child
	}
	for i := range state.children {
		go state.runChildWriter(i)
	}
	state.registerBrokerCallbacks(client)
	state.catchUp(client)
	go state.watchEnd(client)
	go func() {
		select {
		case <-state.retries.stop:
			state.shutdown()
		case <-state.quit:
		}
	}()

	var wg sync.WaitGroup
	for i := range state.children {
		wg.Go(func() { state.runInputReader(i) })
	}
	wg.Wait()
	logger.Info("all child windows closed, shutting down")
	state.shutdown()
	state.logError("RDP close failed", state.retries.close())
	if err := client.Close(); err != nil {
		logger.Debug("client close failed", "error", err)
	}
	return nil
}

// stopChild closes a child's input and kills it, after another child
// failed to start.
func (s *brokerState) stopChild(child *childProc) {
	if err := child.stdin.Close(); err != nil {
		s.log.Debug("child stdin close failed", "error", err)
	}
	if err := child.cmd.Process.Kill(); err != nil {
		s.log.Debug("child kill failed", "error", err)
	}
}

// childLogLevel names the most detailed level log reports, for the
// child's GOPHER_RDP_LOG_LEVEL: trace, debug, info, warn, error or off.
func childLogLevel(log *slog.Logger) string {
	for _, probe := range []struct {
		level slog.Level
		name  string
	}{
		{slog.Level(-8), "trace"}, // rdp.LevelTrace
		{slog.LevelDebug, "debug"},
		{slog.LevelInfo, "info"},
		{slog.LevelWarn, "warn"},
		{slog.LevelError, "error"},
	} {
		if log.Enabled(context.Background(), probe.level) {
			return probe.name
		}
	}
	return "off"
}

// childCommand returns the command that runs exe as one monitor's
// viewer. It logs to childLog as the same open file as the CLI, so that
// their writes share its offset instead of overwriting each other, or
// without one to the broker's stderr.
func childCommand(exe string, log *slog.Logger, childLog *os.File) *exec.Cmd {
	// The broker waits for each child; a child ends with its window.
	cmd := exec.CommandContext(context.Background(), exe)
	cmd.Env = append(os.Environ(), "GOPHER_RDP_CHILD=1", "GOPHER_RDP_LOG_LEVEL="+childLogLevel(log))
	cmd.Stderr = os.Stderr
	if childLog != nil {
		cmd.Stderr = childLog
	}
	return cmd
}

// spawnChild starts the viewer process for monitor idx and sends it the
// monitor's geometry, the keyboard mode and whether to grab the keyboard.
func spawnChild(idx int, mon MonitorInfo, opts *rdp.Options, childLog *os.File, log *slog.Logger) (*childProc, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := childCommand(exe, log, childLog)
	child := &childProc{
		cmd:     cmd,
		writeCh: make(chan []byte, 512),
		dialog:  dialogMail{wake: make(chan struct{}, 1)},
		done:    make(chan struct{}),
	}
	if child.stdin, err = cmd.StdinPipe(); err != nil {
		return nil, err
	}
	if child.stdout, err = cmd.StdoutPipe(); err != nil {
		_ = child.stdin.Close() // the child never started
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = child.stdin.Close() // the child never started
		return nil, err
	}
	initPayload := EncodeInit(idx, mon.X, mon.Y, mon.Width, mon.Height,
		clampU8(int(opts.KeyboardMode)), mon.Primary, opts.GrabKeyboard)
	if err := WriteMsg(child.stdin, MsgInit, initPayload); err != nil {
		_ = cmd.Process.Kill() // the child is useless without its geometry
		return nil, err
	}
	log.Info("spawned child", "monitor", idx, "pid", cmd.Process.Pid,
		"width", mon.Width, "height", mon.Height)
	return child, nil
}

// runChildWriter drains the write channel and the dialog's mail and writes
// to the child's stdin pipe.
func (s *brokerState) runChildWriter(idx int) {
	child := s.children[idx]
	for {
		var data []byte
		select {
		case <-s.quit:
			// A bare EOF leaves the window open with a dialog. Write
			// the exit request here, in order with any pending write,
			// instead of queuing it and closing the pipe underneath it.
			if err := WriteMsg(child.stdin, MsgDisconnect, nil); err != nil {
				s.log.Debug("child disconnect failed", "monitor", idx, "error", err)
			}
			return
		case data = <-child.writeCh:
		case <-child.dialog.wake:
			data = child.dialog.take()
		case <-child.done:
			return
		}
		_, err := child.stdin.Write(data)
		if err == nil {
			err = s.flushWindow(idx)
		}
		if err != nil {
			s.log.Debug("child write error", "monitor", idx, "error", err)
			return
		}
	}
}

// flushWindow takes the backlog once the last older message has gone
// out. Only the writer touches the pipe or asks for a fresh picture.
func (s *brokerState) flushWindow(idx int) error {
	child := s.children[idx]
	child.queueMu.Lock()
	if len(child.writeCh) != 0 || child.pending == nil {
		child.queueMu.Unlock()
		return nil
	}
	pending := child.pending
	child.pending = nil
	child.queueMu.Unlock()

	for _, data := range [][]byte{pending.locks, pending.resize, pending.cursor, pending.clipboard} {
		if data != nil {
			if _, err := child.stdin.Write(data); err != nil {
				return err
			}
		}
	}
	if client := s.current(); pending.repaint && client != nil {
		client.ReadFramebuffer(func(pixels []byte, w, h int) {
			s.mu.Lock()
			mon := s.monitors[idx]
			active := !child.exited && s.current() == client
			s.mu.Unlock()
			if active {
				// Queue the snapshot before the next update. Writing the
				// pipe here would stall drawing on every monitor.
				sendBitmap(child, mon, bitmapRect{Width: w, Height: h, Data: pixels})
			}
		})
	}
	return nil
}

// sendToChild keeps slow windows out of the receive loop. Once a queue
// fills, coalesce subsequent messages until its writer catches up. Audio
// missed during this interval is no longer useful.
func sendToChild(child *childProc, msgType byte, payload []byte) {
	select {
	case <-child.done:
		return
	default:
	}
	buf, err := frame(msgType, payload)
	if err != nil {
		return
	}
	child.queueMu.Lock()
	defer child.queueMu.Unlock()
	if child.pending == nil {
		select {
		case child.writeCh <- buf:
			return
		default:
			child.pending = &windowBacklog{}
		}
	}
	switch msgType {
	case MsgBitmap:
		child.pending.repaint = true
	case MsgResendLocks:
		child.pending.locks = buf
	case MsgResize:
		child.pending.resize = buf
	case MsgCursor:
		child.pending.cursor = buf
	case MsgClipboard:
		child.pending.clipboard = buf
	}
}

// sendToPrimary sends a message to the primary monitor's child only, for
// what must happen once, such as playing audio or writing the clipboard.
func (s *brokerState) sendToPrimary(msgType byte, payload []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, m := range s.monitors {
		if m.Primary {
			sendToChild(s.children[i], msgType, payload)
			return
		}
	}
}

// sendToAllChildren broadcasts a message to all children.
func (s *brokerState) sendToAllChildren(msgType byte, payload []byte) {
	for _, child := range s.children {
		sendToChild(child, msgType, payload)
	}
}

// runInputReader handles a child's messages until its stdout closes or
// it asks to disconnect, then waits for it to exit.
func (s *brokerState) runInputReader(idx int) {
	child := s.children[idx]
	defer s.reapChild(idx, child)
	buf := make([]byte, 256)
	for {
		msgType, payload, err := ReadMsg(child.stdout, buf)
		if err != nil || !s.handleChildMessage(idx, msgType, payload) {
			return
		}
	}
}

// reapChild waits for an exited child and closes its pipes.
func (s *brokerState) reapChild(idx int, child *childProc) {
	close(child.done)
	if err := child.stdin.Close(); err != nil {
		s.log.Debug("child stdin close failed", "monitor", idx, "error", err)
	}
	if err := child.cmd.Wait(); err != nil {
		s.log.Debug("child exit", "monitor", idx, "error", err)
	}
	s.log.Info("child exited", "monitor", idx)
	s.childLeft(idx)
}

// handleChildMessage acts on one message from child idx and reports
// whether to keep reading.
func (s *brokerState) handleChildMessage(idx int, msgType byte, payload []byte) bool {
	s.mu.Lock()
	monX, monY := s.monitors[idx].X, s.monitors[idx].Y
	s.mu.Unlock()
	if forwardInput(clientSink{s.current(), s.log}, msgType, payload, monX, monY) {
		return true
	}
	switch msgType {
	case MsgChildResize:
		if len(payload) >= 4 {
			w, h := DecodeResize(payload)
			s.resizeMonitor(idx, int(w), int(h))
		}
	case MsgChildClipboard:
		s.forwardChildClipboard(string(payload))
	case MsgChildDialog:
		if len(payload) == 1 {
			s.dialogRequest(dialogAction(payload[0]))
		}
	case MsgChildDisconnect:
		s.log.Info("child requested disconnect", "monitor", idx)
		s.shutdown() // first, so that no window shows a dialog about it
		if !s.retries.cancel(display.ErrDisconnectShortcut) {
			_ = s.current().CloseWithCause(display.ErrDisconnectShortcut)
		}
		return false
	}
	return true
}

// remoteClipboardText sends the remote clipboard's text to the primary
// window, which writes it to the local clipboard, and remembers it as
// shared, so that a window pasting it back into the session sends
// nothing.
func (s *brokerState) remoteClipboardText(text string) {
	s.clipMu.Lock()
	s.lastClipText = text
	s.hasClipText = true
	s.clipMu.Unlock()
	s.sendToPrimary(MsgClipboard, []byte(text))
}

// forwardChildClipboard announces changed local text from a child window
// and waits for CB_FORMAT_LIST_RESPONSE before the next pipe message
// (such as Ctrl+V) is forwarded.
func (s *brokerState) forwardChildClipboard(text string) {
	client := s.current()
	s.forwardClipboardText(text, client.SetClipboard, client.WaitClipboardAck)
}

// forwardClipboardText deduplicates local text against the last shared
// text, announces it with set, and waits for its reply with wait.
func (s *brokerState) forwardClipboardText(
	text string,
	set func(string) error,
	wait func(time.Duration) error,
) {
	s.clipMu.Lock()
	unchanged := s.hasClipText && text == s.lastClipText
	s.clipMu.Unlock()
	if unchanged {
		return
	}
	if err := set(text); err != nil {
		s.log.Debug("SetClipboard error", "error", err)
		return
	}
	s.clipMu.Lock()
	s.lastClipText = text
	s.hasClipText = true
	s.clipMu.Unlock()
	if err := wait(pasteAckTimeout); err != nil {
		s.log.Debug("WaitClipboardAck error", "error", err)
	}
}

// inputSizes holds the smallest payload of each child input message.
var inputSizes = map[byte]int{
	MsgKeyboard: 4, MsgLockKeys: 1, MsgUnicodeInput: 4, MsgMouse: 6, MsgMouseX: 6, MsgWheel: 7,
}

// forwardInput sends a child window's input message to sink, moving its
// positions from the window to the virtual desktop at (monX, monY). It
// reports whether the message was input, valid or not.
func forwardInput(sink inputSink, msgType byte, payload []byte, monX, monY int) bool {
	size, ok := inputSizes[msgType]
	if !ok {
		return false
	}
	if len(payload) < size {
		return true
	}
	switch msgType {
	case MsgKeyboard:
		scancode, flags := DecodeKeyboard(payload)
		switch {
		case flags&pdu.KbdFlagsExtended1 == 0:
			sink.key(scancode, flags&pdu.KbdFlagsRelease == 0, flags&pdu.KbdFlagsExtended != 0)
		case flags&pdu.KbdFlagsRelease == 0:
			sink.pause()
		}
	case MsgLockKeys:
		sink.lockKeys(rdp.LockKeys(payload[0]))
	case MsgUnicodeInput:
		unit, flags := DecodeUnicode(payload)
		sink.unicode(unit, flags&pdu.KbdFlagsRelease == 0)
	case MsgMouse:
		x, y, buttons := DecodeMouse(payload)
		sink.mouse(monX+x, monY+y, buttons)
	case MsgMouseX:
		x, y, flags := DecodeMouse(payload)
		sink.mouseX(monX+x, monY+y, flags)
	case MsgWheel:
		x, y, steps, horizontal := DecodeWheel(payload)
		sink.wheel(monX+x, monY+y, steps, horizontal)
	}
	return true
}

// resizeMonitor requests a layout in which a child's monitor has a new
// size, as the session can use it, so that the next monitor starts where
// this one ends. A size that comes to the same requests nothing. Later
// requests build on it, but the windows and the routing keep the current
// layout until the session has the new one. mu orders the requests of
// the children's readers.
func (s *brokerState) resizeMonitor(childIdx, newW, newH int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	latest := s.latestLayout()
	w, h := disp.MonitorSize(int64(newW), int64(newH))
	monitors := slices.Clone(latest)
	monitors[childIdx].Width = int(w)
	monitors[childIdx].Height = int(h)
	positionMonitors(monitors)
	if slices.Equal(monitors, latest) {
		return
	}
	s.log.Info("requesting monitor size", "monitor", childIdx, "width", w, "height", h)
	s.requestLayout(monitors)
}

// latestLayout returns the layout that the windows asked for last. s.mu is
// held.
func (s *brokerState) latestLayout() []MonitorInfo {
	switch {
	case s.deferred != nil:
		return s.deferred
	case s.pending != nil:
		return s.pending
	default:
		return s.monitors
	}
}

// requestLayout asks the server for a layout. While the session is down,
// the layout waits for the reconnect. s.mu is held.
func (s *brokerState) requestLayout(monitors []MonitorInfo) {
	offX, offY := primaryOriginOffset(monitors)
	layouts := make([]disp.MonitorLayout, len(monitors))
	for i, m := range monitors {
		layouts[i] = disp.MonitorLayout{
			Left:   clampI32(m.X - offX),
			Top:    clampI32(m.Y - offY),
			Width:  clampU32(m.Width),
			Height: clampU32(m.Height),
		}
		if m.Primary {
			layouts[i].Flags = disp.MonitorLayoutPrimary
		}
	}
	err := s.current().ResizeMulti(layouts)
	switch {
	case err == nil:
		s.pending, s.deferred = monitors, nil
	case errors.Is(err, rdp.ErrNotConnected):
		s.deferred = monitors
		s.log.Info("monitor layout waits for the connection")
	default:
		s.log.Error("ResizeMulti failed", "error", err)
	}
}

// resizeFailed drops a layout that the client accepted but could not
// send. The windows still have the current one.
func (s *brokerState) resizeFailed(err error) {
	s.mu.Lock()
	s.pending = nil
	s.mu.Unlock()
	s.log.Error("ResizeMulti failed", "error", err)
}

// adoptPending makes the pending layout current and tells each child its
// size. s.mu is held.
func (s *brokerState) adoptPending() {
	s.monitors, s.pending = s.pending, nil
	for i, m := range s.monitors {
		sendToChild(s.children[i], MsgResize, EncodeResize(m.Width, m.Height))
	}
}

// reconnecting makes a pending layout current before the replacement
// connection, which announces it, can draw. The lost connection's
// receive goroutine has ended.
func (s *brokerState) reconnecting() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending != nil {
		s.adoptPending()
	}
}

// reconnected requests the layout that waited for the connection.
func (s *brokerState) reconnected() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deferred != nil {
		s.requestLayout(s.deferred)
	}
}

// resized handles the server's new desktop of size w×h, on client's
// receive goroutine or before it starts. A desktop that kept the current
// layout's size, and not the pending one's, means that the server has
// not applied the pending layout, so that one goes on waiting.
func (s *brokerState) resized(client *rdp.Client, w, h int) {
	s.log.Info("server confirmed resize", "width", w, "height", h)
	desktop := image.Pt(w, h)
	s.mu.Lock()
	adopt := s.pending != nil && (desktopSize(s.pending) == desktop || desktopSize(s.monitors) != desktop)
	if adopt {
		s.adoptPending()
	}
	s.mu.Unlock()
	if adopt {
		// The server can draw the new desktop before this callback, and
		// those bitmaps went out in the old layout.
		if pix, w, h := client.FramebufferTopDown(); pix != nil {
			s.routeBitmaps([]bitmapRect{{Width: w, Height: h, Data: pix}})
		}
	}
	if err := client.RefreshRect(0, 0, w, h); err != nil {
		s.log.Debug("RefreshRect after resize failed", "error", err)
	}
}

// desktopSize returns the size of the desktop that monitors span from
// the origin.
func desktopSize(monitors []MonitorInfo) image.Point {
	var size image.Point
	for _, m := range monitors {
		size.X = max(size.X, m.X+m.Width)
		size.Y = max(size.Y, m.Y+m.Height)
	}
	return size
}

// positionMonitors places the monitors left to right from the origin,
// keeping coordinates non-negative for bitmap routing, as the server
// sends uint16 coordinates.
func positionMonitors(monitors []MonitorInfo) {
	xPos := 0
	for i := range monitors {
		monitors[i].X = xPos
		monitors[i].Y = 0
		xPos += monitors[i].Width
	}
}

// primaryOriginOffset returns the X,Y offset of the primary monitor.
// Subtracting this from each monitor's position shifts the primary to (0,0)
// as required by MS-RDPBCGR for protocol messages.
func primaryOriginOffset(monitors []MonitorInfo) (int, int) {
	for _, m := range monitors {
		if m.Primary {
			return m.X, m.Y
		}
	}
	return 0, 0
}

// registerBrokerCallbacks registers the client callbacks that route the
// session's updates to the children.
func (s *brokerState) registerBrokerCallbacks(client *rdp.Client) {
	s.registerBitmaps(client)
	client.OnPointer(func(u *rdp.PointerUpdate) {
		var payload []byte
		switch u.Type {
		case rdp.PointerNull:
			payload = []byte{CursorNull}
		case rdp.PointerDefault:
			payload = []byte{CursorDefault}
		case rdp.PointerShape:
			payload = EncodeCursorShape(u.CacheIndex, u.HotSpotX, u.HotSpotY, u.Width, u.Height, u.Data)
		case rdp.PointerCached:
			payload = EncodeCursorCached(u.CacheIndex)
		}
		s.sendToAllChildren(MsgCursor, payload)
	})
	// The windows share text only; one of them writes the local clipboard.
	display.CheckClipboard(s.log)
	client.OnClipboardText(s.remoteClipboardText)
	// A copy the session reported before this runs comes at once.
	client.OnClipboardUpdate(func(hasText, hasImage bool) {
		s.logError("clipboard request failed", display.FetchRemoteClipboard(client, hasText, hasImage, false))
	})
	// Audio goes to the primary monitor's child only, to play once.
	client.OnAudioData(func(sample *rdpsnd.AudioSample) {
		s.sendToPrimary(MsgAudio, EncodeAudio(sample.Format.Channels, sample.Format.SamplesPerSec,
			sample.Format.BitsPerSample, sample.Data))
	})
	client.OnResizeError(s.resizeFailed)
	client.OnResize(func(w, h int) { s.resized(client, w, h) })
	prevReconnecting := client.GetOnReconnecting()
	client.OnReconnecting(func() {
		s.reconnecting()
		s.connectionDialog(client, dialogState{Kind: dialogReconnecting})
		if prevReconnecting != nil {
			prevReconnecting()
		}
	})
	prevAttempt := client.GetOnReconnectAttempt()
	client.OnReconnectAttempt(func(a rdp.ReconnectAttempt) {
		s.attemptDialog(client, a)
		if prevAttempt != nil {
			prevAttempt(a)
		}
	})
	prevDisconnect := client.GetOnDisconnect()
	client.OnDisconnect(func(err error) {
		s.log.Info("RDP disconnected", "error", err)
		if prevDisconnect != nil {
			prevDisconnect(err)
		}
	})
	prevReconnected := client.GetOnReconnected()
	client.OnReconnected(func() {
		s.connectionDialog(client, dialogState{})
		s.sendToAllChildren(MsgResendLocks, nil)
		s.reconnected()
		if prevReconnected != nil {
			prevReconnected()
		}
	})
}

// catchUp shows the dialog of a reconnect that began before the callbacks
// above replaced the earlier ones, which got the news instead.
func (s *brokerState) catchUp(client *rdp.Client) {
	select {
	case <-client.Done():
		if client.State() != rdp.StateConnected {
			s.connectionDialog(client, dialogState{Kind: dialogReconnecting})
		}
	default:
	}
}

// registerBitmaps routes client's bitmaps to the children,
// gathering those of an EGFX frame until it ends. The client's receive
// goroutine runs every drawing callback, so the batch needs no lock.
func (s *brokerState) registerBitmaps(client *rdp.Client) {
	var (
		inPaint    bool
		frameBatch []bitmapRect
	)
	route := func(rect bitmapRect) {
		if inPaint {
			frameBatch = append(frameBatch, rect)
			return
		}
		s.routeBitmaps([]bitmapRect{rect})
	}
	client.OnPaint(func() {
		inPaint = true
		frameBatch = frameBatch[:0]
	}, func() {
		inPaint = false
		if len(frameBatch) > 0 {
			s.routeBitmaps(frameBatch)
		}
	})
	client.OnStridedBitmap(func(x, y, w, h int, data []byte, stride int) {
		dstStride := w * 4
		dataCopy := make([]byte, dstStride*h)
		for row := range h {
			copy(dataCopy[row*dstStride:row*dstStride+dstStride], data[row*stride:row*stride+dstStride])
		}
		route(bitmapRect{X: x, Y: y, Width: w, Height: h, Data: dataCopy})
	})
	client.OnBitmap(func(u *rdp.BitmapUpdate) {
		if u.Width <= 0 || u.Height <= 0 || u.Width > 32768 || u.Height > 32768 {
			return
		}
		needed := u.Width * u.Height * 4
		rgba := make([]byte, needed)
		if u.BitsPerPixel == 32 && u.TopDown && len(u.Data) >= needed {
			copy(rgba, u.Data[:needed])
		} else if len(u.Data) >= u.Width*u.Height*(u.BitsPerPixel/8) {
			display.ConvertToRGBA(rgba, u.Data, u.Width, u.Height, u.BitsPerPixel, u.TopDown)
		}
		route(bitmapRect{X: u.X, Y: u.Y, Width: u.Width, Height: u.Height, Data: rgba})
	})
}

// logError logs err, if any, at error level.
func (s *brokerState) logError(msg string, err error) {
	if err != nil {
		s.log.Error(msg, "error", err)
	}
}

// bitmapRect holds a 32bpp RGBA bitmap in virtual desktop coordinates.
type bitmapRect struct {
	X, Y          int
	Width, Height int
	Data          []byte // 32bpp RGBA, top-down, Width*Height*4 bytes
}

// routeBitmaps clips each rectangle to each monitor and sends the part
// in it to that monitor's child.
func (s *brokerState) routeBitmaps(rects []bitmapRect) {
	s.mu.Lock()
	monitors := make([]MonitorInfo, len(s.monitors))
	copy(monitors, s.monitors)
	children := s.children
	s.mu.Unlock()

	for i, mon := range monitors {
		for _, rect := range rects {
			sendBitmap(children[i], mon, rect)
		}
	}
}

// sendBitmap queues the part of rect visible in one window.
func sendBitmap(child *childProc, mon MonitorInfo, rect bitmapRect) {
	clipped, ok := clipBitmapToMonitor(rect, mon)
	if !ok {
		return
	}
	payload := make([]byte, 8+len(clipped.Data))
	EncodeBitmapInto(payload, clampU16(clipped.X), clampU16(clipped.Y),
		clampU16(clipped.Width), clampU16(clipped.Height), clipped.Data)
	sendToChild(child, MsgBitmap, payload)
}

// clipBitmapToMonitor clips a bitmap rect to a monitor's area and translates
// to monitor-local coordinates. Returns the clipped rect and true if there
// is an intersection, false otherwise.
func clipBitmapToMonitor(rect bitmapRect, mon MonitorInfo) (bitmapRect, bool) {
	ix0 := max(rect.X, mon.X)
	iy0 := max(rect.Y, mon.Y)
	ix1 := min(rect.X+rect.Width, mon.X+mon.Width)
	iy1 := min(rect.Y+rect.Height, mon.Y+mon.Height)
	if ix0 >= ix1 || iy0 >= iy1 {
		return bitmapRect{}, false
	}

	iw := ix1 - ix0
	ih := iy1 - iy0

	// No clipping needed — just translate.
	if ix0 == rect.X && iy0 == rect.Y && iw == rect.Width && ih == rect.Height {
		out := rect
		out.X = rect.X - mon.X
		out.Y = rect.Y - mon.Y
		return out, true
	}

	// Extract sub-rectangle.
	srcStride := rect.Width * 4
	dstStride := iw * 4
	srcXOff := (ix0 - rect.X) * 4
	srcYOff := iy0 - rect.Y

	dataCopy := make([]byte, dstStride*ih)
	for row := range ih {
		srcOff := (srcYOff+row)*srcStride + srcXOff
		dstOff := row * dstStride
		if srcOff+dstStride <= len(rect.Data) {
			copy(dataCopy[dstOff:dstOff+dstStride], rect.Data[srcOff:srcOff+dstStride])
		}
	}

	return bitmapRect{
		X:      ix0 - mon.X,
		Y:      iy0 - mon.Y,
		Width:  iw,
		Height: ih,
		Data:   dataCopy,
	}, true
}
