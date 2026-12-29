package web

import (
	"encoding/binary"
	"encoding/json"
	"image"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
)

// sizeLog records the dimensions in the viewer's JSON connection log.
type sizeLog chan image.Point

// Write checks the width and height in the same log line.
func (l sizeLog) Write(data []byte) (int, error) {
	var line struct {
		Msg    string `json:"msg"`
		Width  int    `json:"width"`
		Height int    `json:"height"`
	}
	if err := json.Unmarshal(data, &line); err != nil {
		return 0, err
	}
	if line.Msg == "RDP connected" {
		l <- image.Pt(line.Width, line.Height)
	}
	return len(data), nil
}

// TestMissingDesktop keeps the last usable size across a loss. The
// framebuffer can be absent while the viewer is still attaching.
func TestMissingDesktop(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	conn := &recordingConn{}
	tab := browserControls{conn: &wsConn{Conn: conn}, log: log}
	d := NewDispatcher(&rdp.Options{}, []MonitorRect{{Primary: true}}, log, rdp.KeyboardScancode, nil)
	defer d.Close()
	d.confirmDesktop(320, 240)
	tab.resize(320, 240)
	if d.desktop != image.Pt(320, 240) || len(conn.writes) != 1 {
		t.Fatal("initial size did not reach the viewer")
	}
	client := &rdp.Client{}
	d.confirmDesktop(client.FramebufferDims())
	tab.resize(client.FramebufferDims())
	if d.desktop != image.Pt(320, 240) || len(conn.writes) != 1 {
		t.Errorf("missing framebuffer left desktop %v and %d resize messages", d.desktop, len(conn.writes))
	}
}

// TestResizeDuringAttach keeps the first resize message half-written
// while the server changes the desktop again. The new tab must learn
// about both sizes, in order.
func TestResizeDuringAttach(t *testing.T) {
	srv := rdptest.ListenDesktop(t, 640, 480)
	log := slog.New(slog.DiscardHandler)
	client, err := rdp.NewClient(&rdp.Options{
		Host: "127.0.0.1", Port: srv.Port(), Username: "fixture",
		Width: 320, Height: 240, Logger: log,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.Connect(); err != nil {
		t.Fatal(err)
	}
	peer := srv.Next(t, 5*time.Second)
	conn, tab := net.Pipe()
	defer conn.Close()
	defer tab.Close()
	deadline := time.Now().Add(5 * time.Second)
	if err := tab.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := peer.TLS.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	s := newMonitorSession(&wsConn{Conn: conn}, log, 0)
	v := &autoViewer{size: image.Pt(320, 240), log: log, client: client}
	shown := make(chan struct{})
	go func() {
		v.show(client, s)
		close(shown)
	}()
	var msg [7]byte
	if _, err := io.ReadFull(tab, msg[:1]); err != nil {
		t.Fatal(err)
	}
	resizePeer(t, peer)
	for {
		if w, h := client.FramebufferDims(); w == 800 && h == 480 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reactivation did not change the framebuffer")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := io.ReadFull(tab, msg[1:]); err != nil || msg[0] != wsBinary || msg[1] != 5 || msg[2] != wsMsgResize ||
		binary.LittleEndian.Uint16(msg[3:]) != 640 || binary.LittleEndian.Uint16(msg[5:]) != 480 {
		t.Fatalf("first resize %x, error %v", msg, err)
	}
	expectSize(t, tab, 800, 480)
	select {
	case <-shown:
	case <-time.After(5 * time.Second):
		t.Fatal("tab did not finish attaching")
	}
	select {
	case paint := <-s.bitmapCh:
		if paint == nil {
			t.Fatal("got a redraw marker instead of the initial picture")
		}
		var rec recordingConn
		if err := paint.write(&rec, v); err != nil {
			t.Fatal(err)
		}
		if len(rec.writes) != 1 || len(rec.writes[0]) != 19+800*480*4 ||
			binary.LittleEndian.Uint16(rec.writes[0][15:]) != 800 ||
			binary.LittleEndian.Uint16(rec.writes[0][17:]) != 480 {
			t.Error("initial picture did not cover the full 800×480 desktop")
		}
	default:
		t.Fatal("no initial picture")
	}
}

// resizePeer reactivates a loopback session at 800×480.
func resizePeer(t *testing.T, s *rdptest.Session) {
	t.Helper()
	writeServer(t, s.TLS, rdptest.DeactivateAll())
	writeServer(t, s.TLS, rdptest.DesktopDemandActive(800, 480, 32))
	writeServer(t, s.TLS, rdptest.Synchronize())
	writeServer(t, s.TLS, rdptest.Cooperate())
	writeServer(t, s.TLS, rdptest.FontMap())
}

// TestViewerStartupSize sends a desktop change as soon as the peer has
// sent Font Map. Run with -race to check the connection log's size read.
func TestViewerStartupSize(t *testing.T) {
	t.Run("single", func(t *testing.T) { checkViewerStartupSize(t, false) })
	t.Run("dispatcher", func(t *testing.T) { checkViewerStartupSize(t, true) })
}

// checkViewerStartupSize accepts either complete size at connection
// time. The viewer must finish at the size of the reactivated desktop.
func checkViewerStartupSize(t *testing.T, multi bool) {
	t.Helper()
	srv := rdptest.Listen(t)
	logged := make(sizeLog, 1)
	log := slog.New(slog.NewJSONHandler(logged, nil))
	opts := &rdp.Options{
		Host: "127.0.0.1", Port: srv.Port(), Username: "fixture",
		Width: 320, Height: 240, Logger: log,
	}
	sizes := make(chan image.Point, 1)
	type result struct {
		client *rdp.Client
		err    error
	}
	connected := make(chan result, 1)
	var d *Dispatcher
	if multi {
		d = NewDispatcher(opts, []MonitorRect{{Primary: true}, {Index: 1}}, log, rdp.KeyboardScancode, nil)
		defer d.Close()
		go func() {
			d.attachMu.Lock()
			defer d.attachMu.Unlock()
			client, err := d.prepareMonitor(0, 320, 240)
			connected <- result{client, err}
		}()
	} else {
		go func() {
			client, err := connectViewer(opts, log, false, func(c *rdp.Client) {
				c.OnResize(func(w, h int) { sizes <- image.Pt(w, h) })
			})
			connected <- result{client, err}
		}()
	}
	s := srv.Next(t, 5*time.Second)
	if err := s.TLS.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	resizePeer(t, s)
	select {
	case r := <-connected:
		if r.err != nil {
			t.Fatal(r.err)
		}
		defer r.client.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("viewer did not connect")
	}
	select {
	case size := <-logged:
		requested := image.Pt(320, 240)
		if multi {
			requested.X *= 2
		}
		if size != requested && size != image.Pt(800, 480) {
			t.Errorf("logged size %v, want %v or (800,480)", size, requested)
		}
	default:
		t.Fatal("missing connection log")
	}
	if multi {
		// With no attached tab, the only redraw is from OnResize.
		tabReady(t, s)
		d.mu.Lock()
		sizes <- d.desktop
		d.mu.Unlock()
	}
	select {
	case size := <-sizes:
		if size != image.Pt(800, 480) {
			t.Fatalf("got size %v, want 800x480", size)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("viewer did not receive the new desktop size")
	}
}
