package web

import (
	_ "embed"
	"encoding/binary"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"sync"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpsnd"
)

// indexHTML is the embedded viewer shared by all display modes.
//
//go:embed index.html
var indexHTML []byte

// Server→browser message type prefixes.
const (
	wsMsgBitmap     byte = 0x01
	wsMsgCursor     byte = 0x02
	wsMsgDisconnect byte = 0x03
	wsMsgResize     byte = 0x04 // server confirms resize: [0x04][w:u16 LE][h:u16 LE]
	wsMsgClipboard  byte = 0x05 // clipboard text: [0x05][utf8 text...]
	wsMsgAudio      byte = 0x06 // audio PCM: [0x06][channels:u16 LE][rate:u32 LE][bps:u16 LE][pcm data...]
	wsMsgAudioInput byte = 0x07 // audio input: server→client format notification or client→server PCM
	wsMsgH264       byte = 0x0A // H.264 frame: [0x0A][surfId:u16][mode:u8][destRect:8][regions...][nalData...]
	wsMsgCameraCtrl byte = 0x0B // server→browser: camera control [0x0B][subtype][params...]
	wsMsgCameraData byte = 0x0C // browser→server: camera H.264 [0x0C][nalData...]
	wsMsgStatus     byte = 0x0E // session status: [0x0E][statusReconnecting or statusConnected]
)

// Cursor subtypes (second byte after wsMsgCursor).
const (
	cursorNull    byte = 0x00
	cursorDefault byte = 0x01
	cursorShape   byte = 0x02
	cursorCached  byte = 0x03
)

// NewWebHandler returns an [http.Handler] that serves an HTML viewer page
// at "/" and a WebSocket endpoint at "/ws" for streaming bitmap updates
// and receiving keyboard/mouse input. Uses a pre-connected RDP client,
// and tells the open tab when the client recovers a lost connection.
// Wrap the returned handler with WithSessionToken before serving it.
func NewWebHandler(client *rdp.Client, logger *slog.Logger, width, height int, kbMode rdp.KeyboardMode) http.Handler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	log := logger.With("component", "WEB")
	mux := http.NewServeMux()
	var tab currentTab
	if client != nil {
		watchRecovery(client, tab.tabs, tab.resize, redrawDesktop(client, log))
	}

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		// Redirect to include dimensions if not present
		if r.URL.Query().Get("w") == "" {
			kb := "scancode"
			if kbMode == rdp.KeyboardUnicode {
				kb = "unicode"
			}
			http.Redirect(w, r, fmt.Sprintf("/?w=%d&h=%d&kb=%s&token=%s", width, height, kb, url.QueryEscape(r.URL.Query().Get("token"))), http.StatusFound)
			return
		}
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		writePage(w, log, "viewer", indexHTML)
	})

	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		handleWS(w, r, client, log, &tab, width, height, 0)
	})

	return mux
}

// NewAutoWebHandler returns an [http.Handler] that defers the RDP connection
// until the browser reports its physical resolution via the WebSocket URL.
// The browser detects screen.availWidth * devicePixelRatio and passes it
// as ?w=X&h=Y on the WebSocket connection. The first WebSocket connection
// triggers the RDP connection at those dimensions. watch, if not nil,
// sees the client before it connects, for example to set its session
// callbacks. The tab stays open while the client recovers a lost
// connection, and the returned channel closes when the session ends.
// Wrap the returned handler with WithSessionToken before serving it.
func NewAutoWebHandler(opts *rdp.Options, watch func(*rdp.Client)) (http.Handler, <-chan struct{}) {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	v := &autoViewer{opts: opts, log: logger.With("component", "WEB"), watch: watch, done: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("/", v.servePage)
	mux.HandleFunc("/ws", v.serveWS)
	return mux, v.done
}

// autoViewer is a single-display viewer that connects when its first
// tab does.
type autoViewer struct {
	opts  *rdp.Options
	log   *slog.Logger
	watch func(*rdp.Client)
	tab   currentTab
	done  chan struct{} // closed when the session ends

	connect       sync.Once
	client        *rdp.Client
	width, height int
	failure       int // the HTTP status of a failed connection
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

// serveWS connects at the first tab's size and runs the tab.
func (v *autoViewer) serveWS(w http.ResponseWriter, r *http.Request) {
	v.connect.Do(func() { v.connectAt(r.URL.Query()) })
	if v.failure == http.StatusInternalServerError {
		http.Error(w, "RDP client error", v.failure)
		return
	}
	if v.failure != 0 {
		http.Error(w, "RDP connection failed", v.failure)
		return
	}
	aiBuf := 0
	if v.opts.AudioIn != nil {
		aiBuf = v.opts.AudioIn.BufMs
	}
	handleWS(w, r, v.client, v.log, &v.tab, v.width, v.height, aiBuf)
}

// connectAt connects with the size and scale the tab's request reports,
// and closes done when the session ends.
func (v *autoViewer) connectAt(query url.Values) {
	cfg := *v.opts
	applyViewerOptions(&cfg, query)
	v.width, v.height = int(cfg.Width), int(cfg.Height)
	v.client, v.failure = connectViewer(&cfg, v.log, query.Get("avc") == "1", v.setup)
	if v.client != nil {
		go func() {
			<-v.client.SessionDone()
			close(v.done)
		}()
	}
}

// setup lets the caller watch the client and keeps the tab informed of
// recovery.
func (v *autoViewer) setup(client *rdp.Client) {
	if v.watch != nil {
		v.watch(client)
	}
	watchRecovery(client, v.tab.tabs, v.tab.resize, redrawDesktop(client, v.log))
}

// viewerRedirect includes input, audio and scaling preferences on first load.
func viewerRedirect(opts *rdp.Options, token string) string {
	kb := "scancode"
	if opts.KeyboardMode == rdp.KeyboardUnicode {
		kb = "unicode"
	}
	abuf := 0
	if opts.AudioOut != nil {
		abuf = opts.AudioOut.BufMs
	}
	redirectURL := fmt.Sprintf("/?kb=%s&abuf=%d&token=%s", kb, abuf, url.QueryEscape(token))
	if opts.Interpolate {
		redirectURL += "&interpolate=1"
	}
	if opts.NoDPR {
		redirectURL += "&nodpr=1"
	}
	return redirectURL
}

// viewerSize reads a complete pair of dimensions that fit the RDP fields.
func viewerSize(query url.Values) (uint16, uint16) {
	w, errW := strconv.ParseUint(query.Get("w"), 10, 16)
	h, errH := strconv.ParseUint(query.Get("h"), 10, 16)
	if errW != nil || errH != nil || w == 0 || h == 0 {
		return 0, 0
	}
	return uint16(w), uint16(h)
}

// applyViewerOptions leaves defaults in place for missing or malformed
// parameters. The client validates the supported DPI scale values.
func applyViewerOptions(opts *rdp.Options, query url.Values) {
	if w, h := viewerSize(query); w != 0 {
		opts.Width, opts.Height = w, h
	}
	if v, err := strconv.ParseUint(query.Get("scale"), 10, 32); err == nil && v > 0 {
		opts.DesktopScaleFactor = uint32(v)
	}
	if v, err := strconv.ParseUint(query.Get("devscale"), 10, 32); err == nil && v > 0 {
		opts.DeviceScaleFactor = uint32(v)
	}
}

// connectViewer enables AVC before capability negotiation, lets setup
// register callbacks, and reports an HTTP failure status when client
// setup or the connection fails.
func connectViewer(opts *rdp.Options, log *slog.Logger, avc bool, setup func(*rdp.Client)) (*rdp.Client, int) {
	client, err := rdp.NewClient(opts)
	if err != nil {
		log.Error("failed to create RDP client", "error", err)
		return nil, http.StatusInternalServerError
	}
	if avc && !opts.NoAVC {
		client.OnH264Frame(func(*egfx.H264Frame) {})
	}
	setup(client)
	if err := client.Connect(); err != nil {
		log.Error("RDP connection failed", "error", err)
		return nil, http.StatusBadGateway
	}
	log.Info("RDP connected", "width", opts.Width, "height", opts.Height)
	return client, 0
}

// handleWS runs a single viewer session over an upgraded connection and
// makes it the open tab. The tab stays open while the client recovers a
// lost connection; leaving it closes the client.
func handleWS(w http.ResponseWriter, r *http.Request, client *rdp.Client, log *slog.Logger, tab *currentTab,
	width, height, bufMs int) {
	conn, err := upgradeWebSocket(w, r)
	if err != nil {
		log.Error("WebSocket upgrade failed", "error", err)
		return
	}
	defer conn.shutdown(log, false)
	log.Info("WebSocket connected", "remote", r.RemoteAddr)

	s := newMonitorSession(conn, log, bufMs)
	if r.URL.Query().Get("avc") == "1" {
		s.h264Ch = make(chan []byte, 64)
	}
	tab.session.Store(s)
	// The server can choose another desktop size than the tab asked for:
	// the tab takes it before the first frame.
	if fw, fh := client.FramebufferDims(); fw > 0 && fh > 0 && (fw != width || fh != height) {
		width, height = fw, fh
		s.resize(width, height)
	}
	registerPaint(client, s.queueBitmaps, s.h264Ch, log)
	registerMedia(client, log, func(send func(*monitorSession)) { send(s) })
	client.OnAudioInputOpen(s.startAudioInput)
	client.OnAudioInputClose(s.stopAudioInput)
	if f, ok := client.AudioInputFormat(); ok {
		s.startAudioInput(f)
	}
	if cam := client.CameraHandler(); cam != nil {
		cam.OnStartCapture(s.startCamera)
		cam.OnStopCapture(s.stopCamera)
	}
	client.OnResize(func(newW, newH int) {
		s.resize(newW, newH)
		if err := client.RefreshRect(0, 0, newW, newH); err != nil {
			log.Debug("RefreshRect after resize failed", "error", err)
		}
	})
	if err := client.RefreshRect(0, 0, width, height); err != nil {
		log.Debug("RefreshRect failed", "error", err)
	}

	go func() {
		select {
		case <-client.SessionDone():
			conn.shutdown(log, true)
		case <-conn.done:
		}
	}()
	s.run(client)
	if err := client.Close(); err != nil {
		log.Warn("RDP close failed", "error", err)
	}
}

// audioFrame encodes a PCM block once for all viewers, including the
// WebSocket header. Senders can read the resulting slice concurrently.
func audioFrame(s *rdpsnd.AudioSample, log *slog.Logger) []byte {
	f := s.Format
	log.Debug("audio output to browser", "bytes", len(s.Data), "rate", f.SamplesPerSec,
		"channels", f.Channels, "bps", f.BitsPerSample)
	buf := make([]byte, 10+9+len(s.Data))
	buf[10] = wsMsgAudio
	binary.LittleEndian.PutUint16(buf[11:13], f.Channels)
	binary.LittleEndian.PutUint32(buf[13:17], f.SamplesPerSec)
	binary.LittleEndian.PutUint16(buf[17:19], f.BitsPerSample)
	copy(buf[19:], s.Data)
	return binaryFrame(buf)
}

// cursorMessage encodes a pointer update as the page's cursor message,
// or returns nil for an update type the page does not know.
func cursorMessage(cm *rdp.PointerUpdate) []byte {
	switch cm.Type {
	case rdp.PointerNull:
		return []byte{wsMsgCursor, cursorNull}
	case rdp.PointerDefault:
		return []byte{wsMsgCursor, cursorDefault}
	case rdp.PointerCached:
		var buf [4]byte
		buf[0] = wsMsgCursor
		buf[1] = cursorCached
		binary.LittleEndian.PutUint16(buf[2:4], cm.CacheIndex)
		return buf[:]
	case rdp.PointerShape:
		hdrLen := 2 + 2 + 2 + 2 + 2 + 2
		msg := make([]byte, hdrLen+len(cm.Data))
		msg[0] = wsMsgCursor
		msg[1] = cursorShape
		binary.LittleEndian.PutUint16(msg[2:4], cm.CacheIndex)
		binary.LittleEndian.PutUint16(msg[4:6], cm.HotSpotX)
		binary.LittleEndian.PutUint16(msg[6:8], cm.HotSpotY)
		binary.LittleEndian.PutUint16(msg[8:10], cm.Width)
		binary.LittleEndian.PutUint16(msg[10:12], cm.Height)
		copy(msg[12:], cm.Data)
		return msg
	}
	return nil
}

// writePage sends a complete HTML response and reports failed writes.
func writePage(w http.ResponseWriter, log *slog.Logger, page string, data []byte) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := w.Write(data); err != nil {
		log.Warn("page write failed", "page", page, "error", err)
	}
}

// monitorPage lists the current monitor sizes, including unresolved ones.
func monitorPage(monitors []MonitorRect, token string) []byte {
	token = url.QueryEscape(token)
	page := []byte(`<!DOCTYPE html><html><head><title>gopher-rdp (multi monitor)</title>
<style>body{background:#1a1a2e;color:#cc7000;font:18px sans-serif;padding:40px;}
a{color:#cc7000;}h1{margin-bottom:20px;}
.disconnect{margin-top:20px;color:#cc4400;}</style></head><body>
<h1>gopher-rdp</h1><ul>`)
	for _, m := range monitors {
		res := fmt.Sprintf("%dx%d", m.Width, m.Height)
		if m.Width == 0 {
			res = "auto-detect"
		}
		label := fmt.Sprintf("Display %d &mdash; %s", m.Index, res)
		if m.Primary {
			label += " (primary)"
		}
		page = fmt.Appendf(page, `<li><a href="/monitor/%d?token=%s" target="_blank">%s</a></li>`, m.Index, token, label)
	}
	return fmt.Appendf(page, `</ul>
<p class="disconnect"><a href="/disconnect?token=%s">Disconnect</a></p>
<script>
var proto=location.protocol==="https:"?"wss:":"ws:";
var ws=new WebSocket(proto+"//"+location.host+"/ws/control?token="+encodeURIComponent(new URLSearchParams(location.search).get("token")||""));
ws.onclose=function(){window.close();};
</script></body></html>`, token)
}

// NewMultiMonitorHandler returns an [http.Handler] for multiple monitors.
// Each monitor is served at /monitor/{N} and connects via /ws?monitor=N.
// The landing page at "/" lists all monitors with links.
// Wrap the returned handler with WithSessionToken before serving it.
func NewMultiMonitorHandler(d *Dispatcher) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("w") != "" || r.URL.Query().Get("monitor") != "" {
			// Serve index.html for viewer (redirected from /monitor/N)
			writePage(w, d.Log(), "viewer", indexHTML)
			return
		}
		page := monitorPage(d.Monitors(), r.URL.Query().Get("token"))
		writePage(w, d.Log(), "monitors", page)
	})

	mux.HandleFunc("/monitor/", d.redirectMonitor)

	mux.HandleFunc("/disconnect", func(w http.ResponseWriter, _ *http.Request) {
		d.Close()
		writePage(w, d.Log(), "disconnect", []byte(`<!DOCTYPE html><html><head><title>gopher-rdp</title>
<style>body{background:#1a1a2e;color:#cc7000;font:48px sans-serif;display:flex;justify-content:center;align-items:center;height:100vh;}</style>
</head><body>Disconnected</body></html>`))
	})

	mux.HandleFunc("/ws/control", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgradeWebSocket(w, r)
		if err != nil {
			return
		}
		// Close the socket when the session ends, which also closes the
		// page where the browser lets it. When the page leaves first,
		// the Close below ends the session and with it this watcher.
		go func() {
			<-d.Done()
			conn.shutdown(d.Log(), false)
		}()
		// Block until the landing page tab is closed (WS disconnect).
		buf := make([]byte, 64)
		for {
			if _, err := readWSFrame(conn, buf, d.Log()); err != nil {
				break
			}
		}
		conn.shutdown(d.Log(), false)
		d.Close()
	})

	mux.HandleFunc("/ws", d.attachMonitor)

	return mux
}

// redirectMonitor preserves the token and includes fixed dimensions when known.
func (d *Dispatcher) redirectMonitor(w http.ResponseWriter, r *http.Request) {
	monitors := d.Monitors()
	idxStr := r.URL.Path[len("/monitor/"):]
	idx, err := strconv.Atoi(idxStr)
	if err != nil || idx < 0 || idx >= len(monitors) {
		http.NotFound(w, r)
		return
	}
	m := monitors[idx]
	kb := "scancode"
	if d.KBMode() == rdp.KeyboardUnicode {
		kb = "unicode"
	}
	// For auto-detect monitors (Width=0), redirect without w/h params —
	// index.html will detect from browser viewport.
	pri := "0"
	if m.Primary {
		pri = "1"
	}
	abuf := 0
	if d.opts.AudioOut != nil {
		abuf = d.opts.AudioOut.BufMs
	}
	if m.Width == 0 {
		http.Redirect(w, r, fmt.Sprintf("/?monitor=%d&kb=%s&primary=%s&abuf=%d&token=%s", idx, kb, pri, abuf, url.QueryEscape(r.URL.Query().Get("token"))), http.StatusFound)
	} else {
		http.Redirect(w, r, fmt.Sprintf("/?w=%d&h=%d&monitor=%d&kb=%s&primary=%s&abuf=%d&token=%s", m.Width, m.Height, idx, kb, pri, abuf, url.QueryEscape(r.URL.Query().Get("token"))), http.StatusFound)
	}
}

// attachMonitor upgrades the connection for the selected monitor.
func (d *Dispatcher) attachMonitor(w http.ResponseWriter, r *http.Request) {
	monitors := d.Monitors()
	idxStr := r.URL.Query().Get("monitor")
	idx, err := strconv.Atoi(idxStr)
	if err != nil || idx < 0 || idx >= len(monitors) {
		http.Error(w, "invalid monitor index", http.StatusBadRequest)
		return
	}
	// Read resolution from WS URL params (browser-detected).
	bw, bh := viewerSize(r.URL.Query())
	conn, err := upgradeWebSocket(w, r)
	if err != nil {
		return
	}
	defer conn.shutdown(d.Log(), false)
	if err := d.Attach(idx, conn, int(bw), int(bh)); err != nil {
		d.log.Warn("monitor attach failed", "monitor", idx, "error", err)
	}
}

// ListenAddr converts a port number to a loopback listen address.
func ListenAddr(port string) string {
	return "127.0.0.1:" + port
}
