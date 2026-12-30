package web

import (
	"errors"
	"fmt"
	"image"
	"log/slog"
	"math"
	"net"
	"slices"
	"sync"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/protocol/audin"
	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
)

// MonitorRect describes a monitor's position and size in the virtual desktop.
type MonitorRect struct {
	Index         int
	X, Y          int
	Width, Height int
	Primary       bool
}

// Dispatcher fans out RDP client callbacks to per-monitor WebSocket sessions.
// It registers ONE set of callbacks on the client and routes bitmap updates
// to the appropriate monitor session based on intersection with monitor rects.
//
// The Dispatcher manages the RDP client lifecycle: the first browser tab
// to connect triggers the RDP connection. Subsequent tabs that resolve
// auto-detect monitors trigger ResizeMulti to update the topology. The
// tabs stay attached while the client recovers a lost connection.
type Dispatcher struct {
	failureHandling
	// attachMu serializes attaching monitors, whose first one connects
	// the client. The connection runs outside mu: the client's
	// callbacks take mu, and some run before Connect returns.
	attachMu sync.Mutex
	mu       sync.Mutex
	monitors []MonitorRect     // as last requested; Width 0 until a tab gives it
	sessions []*monitorSession // indexed by monitor, nil if disconnected
	pending  desktopLayout     // requested, not confirmed yet; empty for none
	active   desktopLayout     // places the tabs on the server's desktop
	desktop  image.Point       // the size of the server's desktop
	// sizeMu orders the sizes sent to tabs. It is taken before mu.
	sizeMu sync.Mutex
	client *rdp.Client
	opts   *rdp.Options
	log    *slog.Logger
	kbMode rdp.KeyboardMode
	watch  func(*rdp.Client) // sees the client before it connects
	done   chan struct{}     // closed when RDP session ends
	closed bool
	once   sync.Once

	waiting bool // for Retry, without a client
	offered bool // the tabs show an offer to retry, or its connection
}

// errConnect marks a failed connection.
var errConnect = errors.New("RDP connect")

// noConnection reports whether err means that no client could connect.
func noConnection(err error) bool {
	return errors.Is(err, errConnect) || errors.Is(err, errCreateClient)
}

// audioInBufMs returns the requested microphone buffer duration.
func (d *Dispatcher) audioInBufMs() int {
	if d.opts.AudioIn != nil {
		return d.opts.AudioIn.BufMs
	}
	return 0
}

// NewDispatcher creates a dispatcher for multi-monitor web viewing.
// Monitors with Width=0 are auto-detect — their resolution is filled in
// when a browser tab connects. The RDP connection is deferred until the
// first browser tab connects. watch, if not nil, sees the client before
// it connects, for example to set its session callbacks. After a failed
// connection the next tab to open connects again.
func NewDispatcher(opts *rdp.Options, monitors []MonitorRect, log *slog.Logger, kbMode rdp.KeyboardMode,
	watch func(*rdp.Client), options ...ViewerOption) *Dispatcher {
	return &Dispatcher{
		failureHandling: newFailureHandling(options),
		monitors:        monitors,
		sessions:        make([]*monitorSession, len(monitors)),
		opts:            opts,
		log:             log,
		kbMode:          kbMode,
		watch:           watch,
		done:            make(chan struct{}),
	}
}

// Monitors returns the monitor rectangles.
func (d *Dispatcher) Monitors() []MonitorRect {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]MonitorRect, len(d.monitors))
	copy(out, d.monitors)
	return out
}

// Log returns the dispatcher's logger.
func (d *Dispatcher) Log() *slog.Logger {
	return d.log
}

// KBMode returns the keyboard mode.
func (d *Dispatcher) KBMode() rdp.KeyboardMode {
	return d.kbMode
}

// Done returns a channel that is closed when the RDP session ends.
func (d *Dispatcher) Done() <-chan struct{} {
	return d.done
}

// Close detaches the viewers under the lock, then closes their sockets
// and the RDP client before signaling Done.
func (d *Dispatcher) Close() {
	// The cause is still nil when the user ends a running session.
	var cause error
	if client := d.currentClient(); client != nil {
		cause = client.DisconnectCause()
	}
	d.finish(ending(cause))
}

// finish closes the dispatcher and tells the viewers why.
func (d *Dispatcher) finish(status endStatus) {
	d.once.Do(func() {
		d.mu.Lock()
		d.closed = true
		client := d.client
		sessions := slices.Clone(d.sessions)
		clear(d.sessions)
		d.mu.Unlock()

		for _, s := range sessions {
			if s != nil {
				s.conn.shutdown(s.log, status.message())
			}
		}
		if client != nil {
			if err := client.Close(); err != nil {
				d.log.Warn("RDP close failed", "error", err)
			}
		}
		close(d.done)
	})
}

// currentClient returns the client that is connecting or in a session.
func (d *Dispatcher) currentClient() *rdp.Client {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.client
}

// offerRetry drops the client and lets the tabs connect again, if that
// can help after cause. It reports whether it does.
func (d *Dispatcher) offerRetry(status endStatus, cause error) bool {
	if !d.mayRetry(cause) {
		return false
	}
	status.Retry = true
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return false
	}
	d.client, d.waiting, d.offered = nil, true, true
	d.mu.Unlock()
	d.onWaiting()
	d.notifyViewers(func(b browserControls) { b.send("retry offer", status.message()) })
	return true
}

// takeH264 does nothing: the tabs of several monitors get no H.264.
func (d *Dispatcher) takeH264(*monitorSession) {}

// retry connects again with the monitors' last sizes, if the dispatcher
// waits for that. Several tabs can ask at once; the first one counts.
func (d *Dispatcher) retry(s *monitorSession, width, height int) {
	d.mu.Lock()
	waiting := d.waiting
	d.waiting = false
	d.mu.Unlock()
	if !waiting {
		return
	}
	go func() {
		d.attachMu.Lock()
		defer d.attachMu.Unlock()
		if _, err := d.prepareMonitor(s.index, width, height); err != nil {
			d.connectFailed(err)
		}
	}()
}

// reportFailure reports a failed connection, unless it failed because the
// dispatcher closed. It returns whether it did.
func (d *Dispatcher) reportFailure(err error) bool {
	d.mu.Lock()
	closed := d.closed
	d.mu.Unlock()
	if !closed {
		d.onFailure(err)
	}
	return !closed
}

// connectFailed offers the tabs another retry after a failed one, or ends
// the session.
func (d *Dispatcher) connectFailed(err error) {
	if !d.reportFailure(err) {
		return
	}
	if !d.offerRetry(refusal(err), err) {
		d.finish(refusal(err))
	}
}

// registerCallbacks routes client's events to the active monitor
// sessions.
func (d *Dispatcher) registerCallbacks(client *rdp.Client) {
	client.OnPaint(func() {
		d.broadcast((*monitorSession).beginPaint)
	}, func() {
		start, timed := client.FrameStart()
		d.broadcast(func(s *monitorSession) { s.endPaint(start, timed) })
	})
	registerBitmaps(client, d.routeBitmaps)
	registerMedia(client, d.log, d.broadcast)
	// Audio input callbacks — silence fill is handled by the client layer.
	client.OnAudioInputOpen(func(f audin.AudioFormat) {
		d.notifyViewers(func(b browserControls) { b.startAudioInput(f) })
	})
	client.OnAudioInputClose(func() {
		d.notifyViewers(browserControls.stopAudioInput)
	})

	redraw := redrawDesktop(client, d.log)
	client.OnResize(func(newW, newH int) {
		d.confirmDesktop(newW, newH)
		redraw()
	})
	watchRecovery(client, d.notifyViewers, d.confirmDesktop, redraw)
}

// confirmDesktop orders a resize with the initial framebuffer snapshot.
func (d *Dispatcher) confirmDesktop(w, h int) {
	d.sizeMu.Lock()
	defer d.sizeMu.Unlock()
	d.updateDesktop(w, h)
}

// updateDesktop places the tabs on the server's desktop of size w×h and
// tells each its own size. A desktop that kept the active layout's size,
// and not the pending one's, means that the server has not applied the
// pending layout, so the tabs stay where they are. On a desktop of any
// other size, they show what it has of the latest layout. sizeMu is held.
func (d *Dispatcher) updateDesktop(w, h int) {
	if w <= 0 || h <= 0 {
		return // No framebuffer while recovering.
	}
	d.mu.Lock()
	d.desktop = image.Pt(w, h)
	if d.pending.rects != nil && (d.pending.size() == d.desktop || d.active.size() != d.desktop) {
		d.active, d.pending = d.pending, desktopLayout{}
	}
	want := d.active.size()
	d.mu.Unlock()
	if want != image.Pt(w, h) {
		d.log.Warn("server chose another desktop size than the monitor layout",
			"width", w, "height", h, "layoutWidth", want.X, "layoutHeight", want.Y)
	}
	d.sendSizes()
}

// sendSizes tells each tab the size of its part of the desktop. A tab
// whose monitor lies outside the desktop hears nothing. sizeMu is held.
func (d *Dispatcher) sendSizes() {
	d.mu.Lock()
	sessions := slices.Clone(d.sessions)
	parts := make([]MonitorRect, len(sessions))
	for i := range parts {
		parts[i] = d.visible(i)
	}
	d.mu.Unlock()
	for i, s := range sessions {
		if s != nil && parts[i].Width > 0 {
			s.resize(parts[i].Width, parts[i].Height)
		}
	}
}

// visible returns the part of a monitor that the server's desktop has,
// or the zero rectangle if there is none. The caller holds d.mu.
func (d *Dispatcher) visible(index int) MonitorRect {
	if index >= len(d.active.rects) {
		return MonitorRect{}
	}
	m := d.active.rects[index]
	m.Width = min(m.Width, d.desktop.X-m.X)
	m.Height = min(m.Height, d.desktop.Y-m.Y)
	if m.Width <= 0 || m.Height <= 0 {
		return MonitorRect{}
	}
	return m
}

// routeBitmaps lets each tab admit only its part of the decoder rows.
func (d *Dispatcher) routeBitmaps(batch []bitmapMsg) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, s := range d.sessions {
		if s != nil {
			s.addBitmaps(batch, d.visible(i))
		}
	}
}

// broadcast calls fn for every connected session under the lock.
func (d *Dispatcher) broadcast(fn func(*monitorSession)) {
	d.mu.Lock()
	for _, s := range d.sessions {
		if s != nil {
			fn(s)
		}
	}
	d.mu.Unlock()
}

// notifyViewers releases the dispatcher lock before writing to sockets.
func (d *Dispatcher) notifyViewers(notify func(browserControls)) {
	d.mu.Lock()
	sessions := slices.Clone(d.sessions)
	d.mu.Unlock()
	for _, s := range sessions {
		if s != nil {
			notify(s.browserControls)
		}
	}
}

// Attach connects a WebSocket to a monitor slot. If the monitor was
// auto-detect (Width=0), its resolution is set from the provided w/h.
// The first Attach triggers the RDP connection. Subsequent Attach calls
// for auto-detect monitors trigger ResizeMulti to update the topology.
// Blocks until the session ends. Detaches automatically on return.
func (d *Dispatcher) Attach(monitorIndex int, conn *wsConn, w, h int) error {
	if monitorIndex < 0 || monitorIndex >= len(d.monitors) {
		return fmt.Errorf("invalid monitor index %d", monitorIndex)
	}

	d.attachMu.Lock()
	client, err := d.prepareMonitor(monitorIndex, w, h)
	retry := d.allowRetry && noConnection(err)
	if err != nil && !retry {
		d.attachMu.Unlock()
		return err
	}
	s := newMonitorSession(conn, d.log.With("monitor", monitorIndex), d.audioInBufMs())
	s.host, s.dispatcher, s.index = d, d, monitorIndex
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		d.attachMu.Unlock()
		return net.ErrClosed
	}
	part := d.visible(monitorIndex)
	old := d.sessions[monitorIndex]
	d.sessions[monitorIndex] = s
	d.mu.Unlock()
	if old != nil {
		old.conn.shutdown(old.log, nil)
	}
	if retry {
		d.connectFailed(err)
	}
	d.attachMu.Unlock()
	if !retry {
		d.showMonitor(client, s, part)
		s.attached(client)
	}

	// Run send/recv loops (blocks until done).
	s.run()

	// Detach on return.
	d.mu.Lock()
	if d.sessions[monitorIndex] == s {
		d.sessions[monitorIndex] = nil
	}
	d.mu.Unlock()
	return nil
}

// sendPicture sends a tab the client's picture of its part of the desktop
// and asks the server for a full redraw, which not every server heeds.
func (d *Dispatcher) sendPicture(client *rdp.Client, s *monitorSession, part MonitorRect) {
	if part.Width == 0 {
		d.log.Warn("monitor lies outside the server's desktop", "monitor", s.index)
		return
	}
	s.queueDesktop(client, &part)
	if err := client.RefreshRect(part.X, part.Y, part.Width, part.Height); err != nil {
		d.log.Debug("RefreshRect failed", "monitor", s.index, "error", err)
	}
}

// redraw sends a monitor's tab its picture again.
func (d *Dispatcher) redraw(s *monitorSession) {
	d.mu.Lock()
	part, open := d.visible(s.index), d.sessions[s.index] == s
	d.mu.Unlock()
	if client := d.currentClient(); client != nil && open {
		d.sendPicture(client, s, part)
	}
}

// showMonitor gives a tab that joins a running session its size, the
// client's picture of its part of the desktop, a full redraw if the server
// heeds the request, and the microphone's format.
func (d *Dispatcher) showMonitor(client *rdp.Client, s *monitorSession, part MonitorRect) {
	// The tab's window can have another size than the monitor. Tell it
	// before its first frame.
	d.sizeMu.Lock()
	d.sendSizes()
	d.sizeMu.Unlock()
	d.sendPicture(client, s, part)

	// If audio input is already recording, send format to this new session.
	if f, ok := client.AudioInputFormat(); ok {
		s.startAudioInput(f)
	}
}

// prepareMonitor resolves the monitor's size, changing the layout of a
// connected client or connecting the first time, and returns the
// client. The caller holds d.attachMu.
func (d *Dispatcher) prepareMonitor(index, w, h int) (*rdp.Client, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, net.ErrClosed
	}
	mon := d.monitors[index]
	if mon.Width != 0 {
		if d.client != nil {
			return d.client, nil
		}
		w, h = mon.Width, mon.Height
	}
	layout, err := d.monitorLayout(index, w, h)
	if err != nil {
		return nil, err
	}
	if d.client != nil {
		return d.client, d.resizeTopology(d.client, layout)
	}
	d.mu.Unlock()
	client, err := d.connect(layout)
	d.mu.Lock()
	return client, err
}

// connect creates the client for layout and connects it without holding
// d.mu, which its callbacks take. Close interrupts the connection. The
// caller holds d.attachMu.
func (d *Dispatcher) connect(layout desktopLayout) (*rdp.Client, error) {
	cfg := d.opts.Clone()
	cfg.Width, cfg.Height = layout.width, layout.height
	cfg.Monitors = layout.configs()
	client, err := rdp.NewClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errCreateClient, err)
	}
	if d.watch != nil {
		d.watch(client)
	}
	d.registerCallbacks(client)
	d.mu.Lock()
	closed := d.closed
	again := d.offered
	if !closed {
		d.client, d.waiting = client, false
		d.pending = layout.placed()
	}
	d.mu.Unlock()
	if closed {
		return nil, net.ErrClosed
	}
	if again {
		d.notifyViewers(func(b browserControls) { b.status(statusConnecting) })
	}
	if err := client.Connect(); err != nil {
		d.mu.Lock()
		d.client = nil
		d.mu.Unlock()
		return nil, fmt.Errorf("%w: %w", errConnect, connectError(client, err))
	}
	d.mu.Lock()
	copy(d.monitors, layout.rects)
	d.offered = false
	d.mu.Unlock()
	logConnected(client, d.log)
	// A resize can arrive as soon as the reader starts. Do not apply a
	// snapshot taken before its callback after the callback returns.
	d.sizeMu.Lock()
	d.updateDesktop(client.FramebufferDims())
	d.sizeMu.Unlock()
	if again {
		d.notifyViewers(func(b browserControls) { b.status(statusConnected) })
		redrawDesktop(client, d.log)()
	}
	go func() {
		<-client.SessionDone()
		cause := client.DisconnectCause()
		if !d.offerRetry(ending(cause), cause) {
			d.Close()
		}
	}()
	return client, nil
}

// desktopLayout keeps the total screen size and primary-relative positions.
type desktopLayout struct {
	width, height uint16
	rects         []MonitorRect
	monitors      []disp.MonitorLayout
}

// size returns the size of the desktop that l spans.
func (l desktopLayout) size() image.Point {
	return image.Pt(int(l.width), int(l.height))
}

// placed returns l with the size it reserves for each monitor whose tab
// has not given one yet.
func (l desktopLayout) placed() desktopLayout {
	l.rects = slices.Clone(l.rects)
	for i, m := range l.monitors {
		l.rects[i].Width, l.rects[i].Height = int(m.Width), int(m.Height)
	}
	return l
}

// monitorLayout validates the full desktop before publishing any change.
// Each monitor gets the size that the session can use, so that the next
// one starts where it ends.
// Other auto-detect monitors reserve the first known size until they attach.
// The caller holds d.mu.
func (d *Dispatcher) monitorLayout(index, w, h int) (desktopLayout, error) {
	if w <= 0 || h <= 0 {
		return desktopLayout{}, fmt.Errorf("invalid monitor %d resolution %dx%d", index, w, h)
	}
	monitors := slices.Clone(d.monitors)
	monitors[index].Width, monitors[index].Height = w, h
	for _, m := range monitors {
		if m.Width > 0 {
			w, h = m.Width, m.Height
			break
		}
	}

	var origin int32
	layout := desktopLayout{rects: monitors, monitors: make([]disp.MonitorLayout, len(monitors))}
	for i, m := range monitors {
		if m.Width == 0 {
			m.Width, m.Height = w, h
		}
		mw, mh := disp.MonitorSize(int64(m.Width), int64(m.Height))
		if mw > math.MaxUint16-layout.width {
			return desktopLayout{}, fmt.Errorf("monitor %d exceeds desktop limits: %dx%d", i, mw, mh)
		}
		if monitors[i].Width != 0 {
			monitors[i].Width, monitors[i].Height = int(mw), int(mh)
		}
		monitors[i].X, monitors[i].Y = int(layout.width), 0
		entry := &layout.monitors[i]
		entry.Left = int32(layout.width)
		entry.Width, entry.Height = uint32(mw), uint32(mh)
		if m.Primary {
			origin = entry.Left
			entry.Flags = disp.MonitorLayoutPrimary
		}
		layout.width += mw
		layout.height = max(layout.height, mh)
	}
	for i := range layout.monitors {
		layout.monitors[i].Left -= origin
	}
	return layout, nil
}

// configs supplies initial RDP geometry. A single display uses width and
// height directly, without a monitor list.
func (l desktopLayout) configs() []rdp.MonitorConfig {
	if len(l.monitors) <= 1 {
		return nil
	}
	configs := make([]rdp.MonitorConfig, len(l.monitors))
	for i, m := range l.monitors {
		configs[i] = rdp.MonitorConfig{
			X: int(m.Left), Y: int(m.Top), Width: int(m.Width), Height: int(m.Height),
			Primary: m.Flags&disp.MonitorLayoutPrimary != 0,
		}
	}
	return configs
}

// resizeTopology records the layout once the client accepts it. The tabs
// move when the server confirms it. The caller holds d.mu.
func (d *Dispatcher) resizeTopology(client inputClient, layout desktopLayout) error {
	var err error
	if len(layout.monitors) == 1 {
		err = client.Resize(int(layout.width), int(layout.height))
	} else {
		err = client.ResizeMulti(layout.monitors)
	}
	if err == nil {
		copy(d.monitors, layout.rects)
		d.pending = layout.placed()
	}
	return err
}

// clipBitmapToMonitor clips a bitmap message to a monitor's rectangle and
// translates coordinates to monitor-local space. Returns the clipped message
// and true if there is an intersection, or false if there is none.
func clipBitmapToMonitor(msg bitmapMsg, mon MonitorRect) (bitmapMsg, bool) {
	bytesPerPixel := msg.pixelBytes()
	if bytesPerPixel == 0 {
		return bitmapMsg{}, false
	}

	area := msg.visible(mon)
	if area.Empty() {
		return bitmapMsg{}, false
	}
	ix0, iy0 := area.Min.X, area.Min.Y
	iw, ih := area.Dx(), area.Dy()
	if msg.stride != 0 {
		// The callback borrows an RGBA window into a wider surface.
		row := msg.Width * 4
		if msg.stride < row || len(msg.Data) < row || msg.Height-1 > (len(msg.Data)-row)/msg.stride {
			return bitmapMsg{}, false
		}
		offset := (iy0-msg.Y)*msg.stride + (ix0-msg.X)*4
		data := copyStridedPixels(iw, ih, msg.Data[offset:], msg.stride)
		return bitmapMsg{X: ix0 - mon.X, Y: iy0 - mon.Y, Width: iw, Height: ih,
			BitsPerPixel: 32, TopDown: true, Data: data, Frame: msg.Frame}, data != nil
	}

	// Extract sub-rectangle pixel data.
	srcStride := msg.Width * bytesPerPixel
	dstStride := iw * bytesPerPixel

	// Offset into the source bitmap where the intersection starts.
	srcXOff := (ix0 - msg.X) * bytesPerPixel
	srcYOff := iy0 - msg.Y
	if !msg.TopDown {
		srcYOff = msg.Height - srcYOff - ih
	}

	dataCopy := make([]byte, dstStride*ih)
	for row := range ih {
		srcRow := srcYOff + row
		srcOff := srcRow*srcStride + srcXOff
		dstOff := row * dstStride
		copy(dataCopy[dstOff:dstOff+dstStride], msg.Data[srcOff:srcOff+dstStride])
	}

	return bitmapMsg{
		X:            ix0 - mon.X,
		Y:            iy0 - mon.Y,
		Width:        iw,
		Height:       ih,
		BitsPerPixel: msg.BitsPerPixel,
		TopDown:      msg.TopDown,
		Frame:        msg.Frame,
		Data:         dataCopy,
	}, true
}
