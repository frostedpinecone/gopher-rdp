package web

import (
	"image"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"sync"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// autoViewer is a single-display viewer. It connects when its first tab
// does, unless it was given a connected client, and shows the session in
// the tab opened last.
type autoViewer struct {
	failureHandling
	opts    *rdp.Options
	log     *slog.Logger
	watch   func(*rdp.Client)
	bufMs   int           // the microphone buffer the tabs are asked for
	done    chan struct{} // closed when the viewer ends
	finish  sync.Once     // closes done
	connect sync.Once     // the connection that the first tab makes
	tab     currentTab

	// tabMu serializes what changes the open tab's session: opening a
	// tab, the start of a session and its end. It is taken before mu.
	tabMu sync.Mutex

	mu      sync.Mutex
	opened  bool        // a tab has been open
	query   url.Values  // the size, scale and H.264 support to connect with
	size    image.Point // the desktop size that the tab has
	client  *rdp.Client // connecting or in a session, or nil
	ready   bool        // client is in a session
	waiting bool        // for Retry
	over    bool        // no session follows the last one
	last    []byte      // why the last session ended, while waiting or over
}

// servePage serves the viewer, first redirecting to include the keyboard
// mode and media settings.
func (v *autoViewer) servePage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.URL.Query().Get("kb") == "" {
		http.Redirect(w, r, viewerRedirect(v.opts, r.URL.Query().Get("token")), http.StatusFound)
		return
	}
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	writePage(w, v.log, "viewer", indexHTML)
}

// serveWS runs a tab. The first one connects at its size. Closing the
// tab that shows the session ends the viewer.
func (v *autoViewer) serveWS(w http.ResponseWriter, r *http.Request) {
	v.connect.Do(func() { v.start(r.URL.Query()) })
	conn, err := upgradeWebSocket(w, r)
	if err != nil {
		v.log.Error("WebSocket upgrade failed", "error", err)
		return
	}
	defer conn.shutdown(v.log, nil)
	v.log.Info("WebSocket connected", "remote", r.RemoteAddr)
	s := newMonitorSession(conn, v.log, v.bufMs)
	s.host = v
	if r.URL.Query().Get("avc") == "1" {
		s.h264Ch = make(chan []byte, 64)
	}
	v.open(s)
	s.run()
	v.leave(s)
}

// start connects a client with the size and scale in query, and shows
// its session in the open tab until it ends.
func (v *autoViewer) start(query url.Values) {
	cfg := v.opts.Clone()
	applyViewerOptions(cfg, query)
	v.mu.Lock()
	v.query, v.size = query, image.Pt(int(cfg.Width), int(cfg.Height))
	v.mu.Unlock()
	client, err := connectViewer(cfg, v.log, query.Get("avc") == "1", v.setup)
	if err != nil {
		v.end(refusal(err), err, true)
		return
	}
	v.begin(client)
}

// setup makes client the current one before it connects, lets the caller
// watch it and keeps the tab informed of recovery. A client whose tab
// has left meanwhile is closed.
func (v *autoViewer) setup(client *rdp.Client) {
	if v.watch != nil {
		v.watch(client)
	}
	watchRecovery(client, v.tab.tabs, v.tab.resize, redrawDesktop(client, v.log))
	v.mu.Lock()
	v.client = client
	left := v.opened && v.tab.session.Load() == nil
	v.mu.Unlock()
	if left {
		v.close(client)
	}
}

// begin shows the session of a connected client in the open tab, and
// waits for its end in the background.
func (v *autoViewer) begin(client *rdp.Client) {
	v.tabMu.Lock()
	defer v.tabMu.Unlock()
	v.mu.Lock()
	v.client, v.ready = client, true
	v.mu.Unlock()
	if s := v.tab.session.Load(); s != nil {
		// The tab's decoders start over with the size.
		s.resize(client.FramebufferDims())
		v.show(client, s)
		s.status(statusConnected)
	}
	go func() {
		<-client.SessionDone()
		cause := client.DisconnectCause()
		v.end(ending(cause), cause, false)
	}()
}

// open makes s the open tab in place of an earlier one, and shows it the
// session or why there is none.
func (v *autoViewer) open(s *monitorSession) {
	v.tabMu.Lock()
	defer v.tabMu.Unlock()
	old := v.tab.session.Swap(s)
	if old != nil {
		old.conn.shutdown(old.log, nil)
	}
	v.mu.Lock()
	v.opened = true
	client, ready, waiting, over, last := v.client, v.ready, v.waiting, v.over, v.last
	v.mu.Unlock()
	switch {
	case ready:
		v.show(client, s)
	case waiting:
		s.send("retry offer", last)
	case over:
		s.conn.shutdown(s.log, last)
		v.finish.Do(func() { close(v.done) })
	default:
		s.status(statusConnecting)
	}
}

// show routes the client's events to s. The caller holds tabMu.
func (v *autoViewer) show(client *rdp.Client, s *monitorSession) {
	// Subscribe before sampling the framebuffer. A resize that arrives
	// during attachment must follow the tab's initial size message.
	attached := make(chan struct{})
	client.OnResize(func(newW, newH int) {
		<-attached
		s.resize(newW, newH)
		if err := client.RefreshRect(0, 0, newW, newH); err != nil {
			v.log.Debug("RefreshRect after resize failed", "error", err)
		}
	})
	// The server can choose another desktop size than the tab asked for:
	// the tab takes it before the first frame.
	v.mu.Lock()
	width, height := v.size.X, v.size.Y
	v.mu.Unlock()
	if fw, fh := client.FramebufferDims(); fw > 0 && fh > 0 && (fw != width || fh != height) {
		s.resize(fw, fh)
	}
	close(attached)
	registerPaint(client, s.queueBitmaps, s.h264Ch, v.log)
	registerMedia(client, v.log, func(send func(*monitorSession)) { send(s) })
	client.OnAudioInputOpen(s.startAudioInput)
	client.OnAudioInputClose(s.stopAudioInput)
	if f, ok := client.AudioInputFormat(); ok {
		s.startAudioInput(f)
	}
	if cam := client.CameraHandler(); cam != nil {
		cam.OnStartCapture(s.startCamera)
		cam.OnStopCapture(s.stopCamera)
	}
	v.sendPicture(client, s)
}

// sendPicture sends the tab the whole current desktop. The client's
// picture lacks the H.264 that a tab was given. In that case, or if H.264 is
// new to the session, the server starts over. Not every server heeds the
// request for a redraw: KRDP 6.8.4 ignores it.
func (v *autoViewer) sendPicture(client *rdp.Client, s *monitorSession) {
	width, height := s.queueDesktop(client, nil)
	if width == 0 || height == 0 {
		return
	}
	if err := client.RestartGraphics(); err != nil {
		v.log.Debug("graphics not restarted", "error", err)
	}
	if err := client.RefreshRect(0, 0, width, height); err != nil {
		v.log.Debug("RefreshRect failed", "error", err)
	}
}

// end tells the open tab why the session ended, or that it did not start
// if failed is set. It then waits for Retry if that can help and a tab can
// press it, and otherwise ends the viewer. The first tab opens only after
// its connection failed, so open tells it.
func (v *autoViewer) end(status endStatus, cause error, failed bool) {
	v.tabMu.Lock()
	defer v.tabMu.Unlock()
	v.mu.Lock()
	s, opened := v.tab.session.Load(), v.opened
	left := opened && s == nil
	status.Retry = v.mayRetry(cause) && !left
	last := status.message()
	v.client, v.ready = nil, false
	v.waiting, v.over, v.last = status.Retry, !status.Retry, last
	v.mu.Unlock()
	if failed && !left {
		v.onFailure(cause)
	}
	switch {
	case status.Retry:
		v.onWaiting()
		if s != nil {
			s.send("retry offer", last)
		}
	case opened || !failed:
		if s != nil {
			s.conn.shutdown(s.log, last)
		}
		v.finish.Do(func() { close(v.done) })
	}
}

// leave ends the viewer when the open tab leaves. A tab that another one
// replaced changes nothing.
func (v *autoViewer) leave(s *monitorSession) {
	if !v.tab.session.CompareAndSwap(s, nil) {
		return
	}
	v.mu.Lock()
	client, waiting := v.client, v.waiting
	if waiting {
		v.waiting, v.over, v.last = false, true, ending(nil).message()
	}
	v.mu.Unlock()
	if client != nil {
		v.close(client)
	} else if waiting {
		v.finish.Do(func() { close(v.done) })
	}
}

// close ends the client's session.
func (v *autoViewer) close(client *rdp.Client) {
	if err := client.Close(); err != nil {
		v.log.Warn("RDP close failed", "error", err)
	}
}

// currentClient returns the client that is connecting or in a session.
func (v *autoViewer) currentClient() *rdp.Client {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.client
}

// takeH264 lets the server send the open tab H.264 from now on.
func (v *autoViewer) takeH264(s *monitorSession) {
	v.tabMu.Lock()
	defer v.tabMu.Unlock()
	if s.h264Ch != nil || v.tab.session.Load() != s {
		return
	}
	s.h264Ch = make(chan []byte, 64)
	go s.sendFrames(s.h264Ch, "H.264")
	v.mu.Lock()
	client, ready := v.client, v.ready
	v.mu.Unlock()
	if !ready {
		return // show finds the queue
	}
	registerPaint(client, s.queueBitmaps, s.h264Ch, v.log)
	if err := client.RestartGraphics(); err != nil {
		v.log.Debug("graphics not restarted", "error", err)
	}
}

// redraw sends the open tab the whole picture again.
func (v *autoViewer) redraw(s *monitorSession) {
	v.tabMu.Lock()
	defer v.tabMu.Unlock()
	v.mu.Lock()
	client, ready := v.client, v.ready
	v.mu.Unlock()
	if !ready || v.tab.session.Load() != s {
		return
	}
	v.sendPicture(client, s)
}

// retry connects again at the tab's size, if the viewer waits for that.
func (v *autoViewer) retry(s *monitorSession, width, height int) {
	v.mu.Lock()
	waiting, query := v.waiting, maps.Clone(v.query)
	v.waiting = false
	v.mu.Unlock()
	if !waiting {
		return
	}
	query.Set("w", strconv.Itoa(width))
	query.Set("h", strconv.Itoa(height))
	s.status(statusConnecting)
	go v.start(query)
}
