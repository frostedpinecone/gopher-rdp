package web

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// monitorViewer is a two-monitor web viewer of a fake server's desktop.
type monitorViewer struct {
	url        string
	dispatcher *Dispatcher
	control    net.Conn // the landing page's control connection
	observer            // watches the client the dispatcher creates
}

// openMonitors starts a viewer whose two monitors take their size from
// their tabs, and opens the landing page's control connection.
func openMonitors(t *testing.T, srv *rdptest.Server) *monitorViewer {
	t.Helper()
	v := &monitorViewer{}
	monitors := []MonitorRect{{Index: 0, Primary: true}, {Index: 1}}
	v.dispatcher = NewDispatcher(recoveryOptions(srv), monitors, slog.New(slog.DiscardHandler),
		rdp.KeyboardScancode, v.watch)
	viewer := httptest.NewServer(NewMultiMonitorHandler(v.dispatcher))
	t.Cleanup(viewer.Close)
	v.url = viewer.URL
	v.control = dialWebSocket(t, viewer.URL, "/ws/control")
	t.Cleanup(func() { _ = v.control.Close() })
	return v
}

// attach opens the tab of monitor index at a size of w×h.
func (v *monitorViewer) attach(t *testing.T, index, w, h int) net.Conn {
	t.Helper()
	tab := dialWebSocket(t, v.url, fmt.Sprintf("/ws?monitor=%d&w=%d&h=%d", index, w, h))
	t.Cleanup(func() { _ = tab.Close() })
	return tab
}

// nextStatus returns the value of the tab's next status message.
func nextStatus(t *testing.T, tab net.Conn) byte {
	t.Helper()
	return nextMessage(t, tab, wsMsgStatus)[1]
}

// waitConnected reads the tab's status messages until one says the
// client is connected.
func waitConnected(t *testing.T, tab net.Conn) {
	t.Helper()
	for {
		if nextStatus(t, tab) == statusConnected {
			return
		}
	}
}

// nextBitmapAt returns the position of the next pixel the tab draws, from
// an [rdptest.Frame]. It skips the client's picture that a tab starts with.
func nextBitmapAt(t *testing.T, tab net.Conn) (int, int) {
	t.Helper()
	for {
		x, y, w, h, _ := nextBitmap(t, tab)
		if w == 1 && h == 1 {
			return x, y
		}
	}
}

// nextBitmap returns the place, size and pixels of the next bitmap the tab
// draws.
func nextBitmap(t *testing.T, tab net.Conn) (x, y, w, h int, pixels []byte) {
	t.Helper()
	msg := nextMessage(t, tab, wsMsgBitmap)
	at := func(i int) int { return int(binary.LittleEndian.Uint16(msg[i:])) }
	return at(1), at(3), at(5), at(7), msg[9:]
}

// clientUntilMouse reads what the client sends on s until a mouse event
// (type 0x8001) arrives, and returns its position.
func clientUntilMouse(t *testing.T, s *rdptest.Session) (int, int) {
	t.Helper()
	if err := s.Raw.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for {
		packet, err := rdptest.ReadTPKT(s.TLS)
		if err != nil {
			t.Fatalf("waiting for a mouse event: %v", err)
		}
		pduType2, body, ok := shareData(packet)
		if !ok || pduType2 != 28 || len(body) < 16 {
			continue
		}
		if event := body[4:]; binary.LittleEndian.Uint16(event[4:]) == 0x8001 {
			return int(binary.LittleEndian.Uint16(event[8:])), int(binary.LittleEndian.Uint16(event[10:]))
		}
	}
}

// TestMonitorsServerSize attaches the first monitor's 320×240 tab to a
// server that offers 640×480, which reports the size while the client
// connects. Connecting must not wait on the dispatcher's lock, which
// the callbacks take: the tab asks for its redraw and draws a frame.
func TestMonitorsServerSize(t *testing.T) {
	srv := rdptest.ListenDesktop(t, 640, 480)
	v := openMonitors(t, srv)
	tab := v.attach(t, 0, 320, 240)
	session := srv.Next(t, 10*time.Second)
	tabReady(t, session)
	writeServer(t, session.TLS, rdptest.Frame(0, 0, 1))
	if x, y := nextBitmapAt(t, tab); x != 0 || y != 0 {
		t.Errorf("tab drew at (%d, %d), want the origin", x, y)
	}
}

// listenForDesktop lets a test delay the last step of the RDP handshake.
func listenForDesktop(t *testing.T) (*net.TCPListener, *rdp.Options) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	tcp, ok := ln.(*net.TCPListener)
	if !ok {
		t.Fatalf("listener is a %T", ln)
	}
	if err := tcp.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	addr, ok := tcp.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address is a %T", tcp.Addr())
	}
	opts := rdp.DefaultOptions()
	opts.Host, opts.Port, opts.HeartbeatTimeout = "127.0.0.1", addr.Port, 0
	return tcp, opts
}

// TestMonitorsEarlyPaint attaches the first monitor's tab to a server
// that draws before its Font Map, which the dispatcher's paint callback
// handles while the client connects. Connecting must not wait on the
// dispatcher's lock: the tab asks for its redraw and draws a frame.
func TestMonitorsEarlyPaint(t *testing.T) {
	ln, opts := listenForDesktop(t)
	d := NewDispatcher(opts, []MonitorRect{{Index: 0, Primary: true}}, slog.New(slog.DiscardHandler),
		rdp.KeyboardScancode, nil)
	// A dispatcher stuck on its own lock would block Close for ever.
	t.Cleanup(func() {
		closed := make(chan struct{})
		go func() {
			d.Close()
			close(closed)
		}()
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Error("closing the dispatcher hung")
		}
	})
	viewer := httptest.NewServer(NewMultiMonitorHandler(d))
	t.Cleanup(viewer.Close)
	tab := dialWebSocket(t, viewer.URL, "/ws?monitor=0&w=320&h=240")
	t.Cleanup(func() { _ = tab.Close() })
	raw, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	server := rdptest.Handshake(t, raw)
	writeServer(t, server, rdptest.Frame(1, 1, 1))
	writeServer(t, server, rdptest.FontMap())
	tabReady(t, &rdptest.Session{TLS: server, Raw: raw})
	writeServer(t, server, rdptest.Frame(5, 7, 2))
	if x, y := nextBitmapAt(t, tab); x != 5 || y != 7 {
		t.Errorf("tab drew at (%d, %d), want (5, 7)", x, y)
	}
}

// TestMonitorsCloseBeforeConnect closes the dispatcher after it created
// the client and before it connects it. The first tab is refused and
// the client never connects.
func TestMonitorsCloseBeforeConnect(t *testing.T) {
	srv := rdptest.Listen(t)
	var d *Dispatcher
	var client *rdp.Client
	d = NewDispatcher(recoveryOptions(srv), []MonitorRect{{Index: 0, Primary: true}}, slog.New(slog.DiscardHandler),
		rdp.KeyboardScancode, func(c *rdp.Client) {
			client = c
			d.Close()
		})
	t.Cleanup(func() {
		if client != nil {
			_ = client.Close()
		}
	})
	if err := d.Attach(0, nil, 320, 240); !errors.Is(err, net.ErrClosed) {
		t.Errorf("attaching to a closed dispatcher: %v, want %v", err, net.ErrClosed)
	}
	if client == nil || client.State() == rdp.StateConnected {
		t.Errorf("the closed dispatcher connected its client %v", client)
	}
}

// TestMonitorsSurviveRDPDrop attaches a second monitor after the first
// connection, which, without a display channel, reconnects with the new
// layout. It then drops the connection: both tabs hear the loss and the
// recovery, the replacement announces the changed layout, each tab
// draws its own part of the desktop, input lands at desktop coordinates,
// and closing one tab leaves the other drawing.
func TestMonitorsSurviveRDPDrop(t *testing.T) {
	srv := rdptest.Listen(t)
	v := openMonitors(t, srv)
	tab0 := v.attach(t, 0, 320, 240)
	tabReady(t, srv.Next(t, 10*time.Second))
	tab1 := v.attach(t, 1, 400, 300)
	resized := srv.Next(t, 10*time.Second)
	layout := []rdptest.Monitor{{Width: 320, Height: 240, Primary: true}, {X: 320, Width: 400, Height: 300}}
	if got := rdptest.ClientMonitors(resized.ConnectInitial); !slices.Equal(got, layout) {
		t.Fatalf("after the second tab the client announced %+v, want %+v", got, layout)
	}
	tabReady(t, resized)
	waitConnected(t, tab0)
	waitConnected(t, tab1)

	if err := resized.Raw.Close(); err != nil {
		t.Fatal(err)
	}
	for i, tab := range []net.Conn{tab0, tab1} {
		if got := nextStatus(t, tab); got != statusReconnecting {
			t.Fatalf("tab %d status at the loss %d, want reconnecting", i, got)
		}
		nextAttempt(t, tab)
	}
	recovered := srv.Next(t, 10*time.Second)
	if got := rdptest.ClientMonitors(recovered.ConnectInitial); !slices.Equal(got, layout) {
		t.Errorf("after recovery the client announced %+v, want %+v", got, layout)
	}
	tabReady(t, recovered)
	for i, tab := range []net.Conn{tab0, tab1} {
		if got := nextStatus(t, tab); got != statusConnected {
			t.Fatalf("tab %d status after recovery %d, want connected", i, got)
		}
	}

	writeServer(t, recovered.TLS, rdptest.Frame(5, 7, 0xa1))
	writeServer(t, recovered.TLS, rdptest.Frame(320+11, 13, 0xb2))
	v.checkRecoveries(t, 2) // the reconnect for the second tab's layout, then the drop
	if x, y := nextBitmapAt(t, tab0); x != 5 || y != 7 {
		t.Errorf("tab 0 drew at (%d, %d), want (5, 7)", x, y)
	}
	if x, y := nextBitmapAt(t, tab1); x != 11 || y != 13 {
		t.Errorf("tab 1 drew at (%d, %d), want (11, 13)", x, y)
	}
	move := binary.LittleEndian.AppendUint16([]byte{0x02, 10, 0, 20, 0}, 0x0800)
	if err := sendClientFrame(tab1, wsBinary, move); err != nil {
		t.Fatal(err)
	}
	if x, y := clientUntilMouse(t, recovered); x != 330 || y != 20 {
		t.Errorf("a move to (10, 20) in tab 1 reached the server at (%d, %d), want (330, 20)", x, y)
	}

	if err := tab0.Close(); err != nil {
		t.Fatal(err)
	}
	writeServer(t, recovered.TLS, rdptest.Frame(320+3, 4, 0xc3))
	if x, y := nextBitmapAt(t, tab1); x != 3 || y != 4 {
		t.Errorf("after tab 0 closed, tab 1 drew at (%d, %d), want (3, 4)", x, y)
	}
	select {
	case <-v.dispatcher.Done():
		t.Error("the session ended after recovery")
	default:
	}
}

// expectSize reads a tab's messages until one gives it the size w×h, and
// fails on a larger one: no tab may show more than its own monitor.
func expectSize(t *testing.T, tab net.Conn, w, h int) {
	t.Helper()
	for {
		msg := nextMessage(t, tab, wsMsgResize)
		gotW, gotH := int(binary.LittleEndian.Uint16(msg[1:])), int(binary.LittleEndian.Uint16(msg[3:]))
		if gotW == w && gotH == h {
			return
		}
		if gotW > w || gotH > h {
			t.Fatalf("the tab got the size %dx%d, want %dx%d", gotW, gotH, w, h)
		}
	}
}

// TestMonitorsResize resizes the first of two tabs. Each tab hears the
// size of its own monitor, on a reactivation that changes nothing and
// after the new layout, which this server without a display channel gets
// in a new connection. The second tab's pixels and pointer then follow
// its monitor to the right, and the first tab's pointer stays in its own.
func TestMonitorsResize(t *testing.T) {
	srv := rdptest.Listen(t)
	v := openMonitors(t, srv)
	tab0 := v.attach(t, 0, 320, 240)
	tabReady(t, srv.Next(t, 10*time.Second))
	tab1 := v.attach(t, 1, 400, 300)
	session := srv.Next(t, 10*time.Second)
	tabReady(t, session)
	expectSize(t, tab0, 320, 240)
	expectSize(t, tab1, 400, 300)
	waitConnected(t, tab0)
	waitConnected(t, tab1)
	if err := session.Raw.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	rdptest.Reactivate(t, session.TLS)
	expectSize(t, tab0, 320, 240)
	expectSize(t, tab1, 400, 300)
	tabReady(t, session)

	if err := sendClientFrame(tab0, wsBinary, []byte{0x04, 0x68, 1, 0xF0, 0}); err != nil {
		t.Fatal(err)
	}
	session = srv.Next(t, 10*time.Second)
	tabReady(t, session)
	expectSize(t, tab0, 360, 240)
	expectSize(t, tab1, 400, 300)
	waitConnected(t, tab0)
	waitConnected(t, tab1)
	writeServer(t, session.TLS, rdptest.Frame(360+5, 7, 0xa1))
	if x, y := nextBitmapAt(t, tab1); x != 5 || y != 7 {
		t.Errorf("tab 1 drew at (%d, %d), want (5, 7)", x, y)
	}
	for _, move := range []struct {
		tab  net.Conn
		x    uint16
		want int
	}{{tab1, 10, 370}, {tab0, 500, 359}} {
		msg := append(binary.LittleEndian.AppendUint16([]byte{0x02}, move.x), 20, 0, 0, 0x08)
		if err := sendClientFrame(move.tab, wsBinary, msg); err != nil {
			t.Fatal(err)
		}
		if x, y := clientUntilMouse(t, session); x != move.want || y != 20 {
			t.Errorf("a move to (%d, 20) in a tab reached the server at (%d, %d), want (%d, 20)", move.x, x, y, move.want)
		}
	}
	// A tab reopened in a smaller window still shows its whole monitor.
	expectSize(t, v.attach(t, 1, 300, 200), 400, 300)
}

// TestMonitorsOddWidths attaches tabs of 321 and 401 pixels, which the
// session rounds down. The monitors stay adjacent, each tab hears its
// rounded size, and the edges of the second tab reach the first and last
// column of its monitor.
func TestMonitorsOddWidths(t *testing.T) {
	srv := rdptest.Listen(t)
	v := openMonitors(t, srv)
	tab0 := v.attach(t, 0, 321, 240)
	tabReady(t, srv.Next(t, 10*time.Second))
	expectSize(t, tab0, 320, 240)
	tab1 := v.attach(t, 1, 401, 240)
	session := srv.Next(t, 10*time.Second)
	layout := []rdptest.Monitor{{Width: 320, Height: 240, Primary: true}, {X: 320, Width: 400, Height: 240}}
	if got := rdptest.ClientMonitors(session.ConnectInitial); !slices.Equal(got, layout) {
		t.Fatalf("the client announced %+v, want %+v", got, layout)
	}
	tabReady(t, session)
	expectSize(t, tab1, 400, 240)
	waitConnected(t, tab1)
	for x, want := range map[uint16]int{0: 320, 399: 719} {
		msg := append(binary.LittleEndian.AppendUint16([]byte{0x02}, x), 20, 0, 0, 0x08)
		if err := sendClientFrame(tab1, wsBinary, msg); err != nil {
			t.Fatal(err)
		}
		if got, _ := clientUntilMouse(t, session); got != want {
			t.Errorf("column %d of the second tab reached %d, want %d", x, got, want)
		}
	}
}

// TestMonitorsEndDuringRetry ends a session while the client retries a
// lost connection, from the landing page or its disconnect link. The
// tab is told, the client is closed and the session ends.
func TestMonitorsEndDuringRetry(t *testing.T) {
	for _, how := range []string{"control tab", "disconnect"} {
		t.Run(how, func(t *testing.T) {
			srv := rdptest.Listen(t)
			v := openMonitors(t, srv)
			tab := v.attach(t, 0, 320, 240)
			first := srv.Next(t, 10*time.Second)
			if v.client.Load() == nil {
				t.Fatal("the dispatcher never showed its client to the watcher")
			}
			tabReady(t, first)
			if err := first.Raw.Close(); err != nil {
				t.Fatal(err)
			}
			if got := nextStatus(t, tab); got != statusReconnecting {
				t.Fatalf("status at the loss %d, want reconnecting", got)
			}
			if how == "control tab" {
				if err := v.control.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				openDisconnect(t, v.url)
			}
			expectEnd(t, tab, "Disconnected", "The session ended.", "", true)
			select {
			case <-v.dispatcher.Done():
			case <-time.After(10 * time.Second):
				t.Fatal("the session went on")
			}
			select {
			case <-v.client.Load().SessionDone():
			default:
				t.Error("the client's session is still open")
			}
		})
	}
}

// TestMonitorsEndCloseControl ends a session by the disconnect link, a
// logoff, Close, and Close while the landing page leaves. The tab is
// told once, and the server closes the landing page's control
// connection without waiting for the page to leave.
func TestMonitorsEndCloseControl(t *testing.T) {
	for _, how := range []string{"disconnect link", "logoff", "close", "close as the page leaves"} {
		t.Run(how, func(t *testing.T) {
			srv := rdptest.Listen(t)
			v := openMonitors(t, srv)
			tab := v.attach(t, 0, 320, 240)
			first := srv.Next(t, 10*time.Second)
			tabReady(t, first)
			switch how {
			case "disconnect link":
				openDisconnect(t, v.url)
			case "logoff":
				writeServer(t, first.TLS, rdptest.ShareData(pdu.PDUType2SetErrorInfo, 0, binary.LittleEndian.AppendUint32(nil, 0x0C)))
				if err := first.Raw.Close(); err != nil {
					t.Fatal(err)
				}
			case "close":
				v.dispatcher.Close()
			default:
				go func() { _ = v.control.Close() }()
				v.dispatcher.Close()
			}
			if how == "logoff" {
				expectEnd(t, tab, "Disconnected", "The remote computer ended the session.", "(ERRINFO_LOGOFF_BY_USER).", false)
			} else {
				expectEnd(t, tab, "Disconnected", "The session ended.", "", true)
			}
			select {
			case <-v.dispatcher.Done():
			case <-time.After(10 * time.Second):
				t.Fatal("the session went on")
			}
			expectServerClose(t, tab, "tab")
			if how != "close as the page leaves" {
				expectServerClose(t, v.control, "control")
			}
		})
	}
}

// openDisconnect opens the landing page's disconnect link.
func openDisconnect(t *testing.T, viewerURL string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, viewerURL+"/disconnect", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
}

// expectServerClose fails unless the server closes conn within ten
// seconds without sending anything more.
func expectServerClose(t *testing.T, conn net.Conn, name string) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("the %s connection read %d bytes, %v, want EOF from the server", name, n, err)
	}
}
