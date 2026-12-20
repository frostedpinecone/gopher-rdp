package web

import (
	"fmt"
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
	// attachMu serializes attaching monitors, whose first one connects
	// the client. The connection runs outside mu: the client's
	// callbacks take mu, and some run before Connect returns.
	attachMu sync.Mutex
	mu       sync.Mutex
	monitors []MonitorRect
	sessions []*monitorSession // indexed by monitor, nil if disconnected
	client   *rdp.Client
	opts     *rdp.Options
	log      *slog.Logger
	kbMode   rdp.KeyboardMode
	watch    func(*rdp.Client) // sees the client before it connects
	done     chan struct{}     // closed when RDP session ends
	closed   bool
	once     sync.Once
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
// it connects, for example to set its session callbacks.
func NewDispatcher(opts *rdp.Options, monitors []MonitorRect, log *slog.Logger, kbMode rdp.KeyboardMode,
	watch func(*rdp.Client)) *Dispatcher {
	return &Dispatcher{
		monitors: monitors,
		sessions: make([]*monitorSession, len(monitors)),
		opts:     opts,
		log:      log,
		kbMode:   kbMode,
		watch:    watch,
		done:     make(chan struct{}),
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
	d.once.Do(func() {
		d.mu.Lock()
		d.closed = true
		client := d.client
		sessions := slices.Clone(d.sessions)
		clear(d.sessions)
		d.mu.Unlock()

		for _, s := range sessions {
			if s != nil {
				s.conn.shutdown(s.log, true)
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

// registerCallbacks routes client's events to the active monitor
// sessions.
func (d *Dispatcher) registerCallbacks(client *rdp.Client) {
	registerPaint(client, d.routeBitmaps, nil, d.log)
	registerMedia(client, d.log, d.broadcast)
	// Audio input callbacks — silence fill is handled by the client layer.
	client.OnAudioInputOpen(func(f audin.AudioFormat) {
		d.notifyViewers(func(b browserControls) { b.startAudioInput(f) })
	})
	client.OnAudioInputClose(func() {
		d.notifyViewers(browserControls.stopAudioInput)
	})

	client.OnResize(func(newW, newH int) {
		d.notifyViewers(func(b browserControls) { b.resize(newW, newH) })
	})
}

// routeBitmaps clips a complete batch to each connected monitor.
func (d *Dispatcher) routeBitmaps(batch []bitmapMsg) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, s := range d.sessions {
		if s == nil {
			continue
		}
		var visible []bitmapMsg
		for _, msg := range batch {
			if clipped, ok := clipBitmapToMonitor(msg, d.monitors[i]); ok {
				visible = append(visible, clipped)
			}
		}
		if len(visible) > 0 {
			s.queueBitmaps(visible)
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
	if err != nil {
		d.attachMu.Unlock()
		return err
	}
	s := newMonitorSession(conn, d.log.With("monitor", monitorIndex), d.audioInBufMs())
	s.dispatcher, s.index = d, monitorIndex
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		d.attachMu.Unlock()
		return net.ErrClosed
	}
	monRect := d.monitors[monitorIndex]
	old := d.sessions[monitorIndex]
	d.sessions[monitorIndex] = s
	d.mu.Unlock()
	d.attachMu.Unlock()
	if old != nil {
		old.conn.shutdown(old.log, false)
	}

	// Request full redraw for this monitor's area.
	if err := client.RefreshRect(monRect.X, monRect.Y, monRect.Width, monRect.Height); err != nil {
		d.log.Debug("RefreshRect failed", "monitor", monitorIndex, "error", err)
	}

	// If audio input is already recording, send format to this new session.
	if f, ok := client.AudioInputFormat(); ok {
		s.startAudioInput(f)
	}

	// Run send/recv loops (blocks until done).
	s.run(client)

	// Detach on return.
	d.mu.Lock()
	if d.sessions[monitorIndex] == s {
		d.sessions[monitorIndex] = nil
	}
	d.mu.Unlock()
	return nil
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
	cfg := *d.opts
	cfg.Width, cfg.Height = layout.width, layout.height
	cfg.Monitors = layout.configs()
	client, err := rdp.NewClient(&cfg)
	if err != nil {
		return nil, fmt.Errorf("create RDP client: %w", err)
	}
	if d.watch != nil {
		d.watch(client)
	}
	d.registerCallbacks(client)
	watchRecovery(client, d.notifyViewers, redrawDesktop(client, d.log))
	d.mu.Lock()
	closed := d.closed
	if !closed {
		d.client = client
	}
	d.mu.Unlock()
	if closed {
		return nil, net.ErrClosed
	}
	if err := client.Connect(); err != nil {
		d.mu.Lock()
		d.client = nil
		d.mu.Unlock()
		return nil, fmt.Errorf("RDP connect: %w", err)
	}
	d.mu.Lock()
	copy(d.monitors, layout.rects)
	d.mu.Unlock()
	d.log.Info("RDP connected", "width", cfg.Width, "height", cfg.Height)
	// The monitor rectangles stay as announced: a server that ignored
	// the layout leaves no way to place them on its desktop.
	if w, h := client.FramebufferDims(); w != int(layout.width) || h != int(layout.height) {
		d.log.Warn("server chose another desktop size than the monitor layout",
			"width", w, "height", h, "layoutWidth", layout.width, "layoutHeight", layout.height)
	}
	go func() {
		<-client.SessionDone()
		d.Close()
	}()
	return client, nil
}

// desktopLayout keeps the total screen size and primary-relative positions.
type desktopLayout struct {
	width, height uint16
	rects         []MonitorRect
	monitors      []disp.MonitorLayout
}

// monitorLayout validates the full desktop before publishing any change.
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
		mw, mh := m.Width, m.Height
		if mw == 0 {
			mw, mh = w, h
		}
		if mw <= 0 || mw > math.MaxUint16 || mh <= 0 || mh > math.MaxUint16 ||
			mw > math.MaxUint16-int(layout.width) {
			return desktopLayout{}, fmt.Errorf("monitor %d exceeds desktop limits: %dx%d", i, mw, mh)
		}
		monitors[i].X, monitors[i].Y = int(layout.width), 0
		entry := &layout.monitors[i]
		entry.Left = int32(layout.width)
		entry.Width, entry.Height = uint32(mw), uint32(mh)
		if m.Primary {
			origin = entry.Left
			entry.Flags = disp.MonitorLayoutPrimary
		}
		layout.width += uint16(mw)
		layout.height = max(layout.height, uint16(mh))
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

// resizeTopology publishes new offsets only after the client accepts the
// layout. The caller holds d.mu.
func (d *Dispatcher) resizeTopology(client inputClient, layout desktopLayout) error {
	var err error
	if len(layout.monitors) == 1 {
		err = client.Resize(int(layout.width), int(layout.height))
	} else {
		err = client.ResizeMulti(layout.monitors)
	}
	if err == nil {
		copy(d.monitors, layout.rects)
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

	// Compute intersection of bitmap rect with monitor rect.
	ix0 := max(msg.X, mon.X)
	iy0 := max(msg.Y, mon.Y)
	ix1 := min(msg.X+msg.Width, mon.X+mon.Width)
	iy1 := min(msg.Y+msg.Height, mon.Y+mon.Height)
	if ix0 >= ix1 || iy0 >= iy1 {
		return bitmapMsg{}, false
	}

	iw := ix1 - ix0
	ih := iy1 - iy0

	// If the bitmap is entirely within the monitor, just translate coords.
	if ix0 == msg.X && iy0 == msg.Y && iw == msg.Width && ih == msg.Height {
		out := msg
		out.X = msg.X - mon.X
		out.Y = msg.Y - mon.Y
		return out, true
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
		Data:         dataCopy,
	}, true
}
