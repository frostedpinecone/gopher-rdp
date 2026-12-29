package web

import (
	"crypto/tls"
	"encoding/binary"
	"log/slog"
	"net"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// recoveryOptions connects to srv and retries a lost connection three
// times, without heartbeats.
func recoveryOptions(srv *rdptest.Server) *rdp.Options {
	opts := rdp.DefaultOptions()
	opts.Host, opts.Port = "127.0.0.1", srv.Port()
	opts.AutoReconnect, opts.MaxReconnectAttempts = true, 3
	opts.HeartbeatTimeout = 0
	return opts
}

// waitFrame waits for the next frame the client delivers and checks
// that it is the one the server sent.
func waitFrame(t *testing.T, frames <-chan byte, want byte) {
	t.Helper()
	select {
	case got := <-frames:
		if got != want {
			t.Fatalf("client drew a frame starting %#x, want %#x", got, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("client drew no frame %#x", want)
	}
}

// TestRDPRecovery connects a client with the viewer's default channels
// to the shared fake server, drops the connection and checks that the
// replacement reports recovery and delivers the next frame.
func TestRDPRecovery(t *testing.T) {
	srv := rdptest.Listen(t)
	opts := recoveryOptions(srv)
	opts.Width, opts.Height = 320, 240
	client, err := rdp.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	frames := make(chan byte, 8)
	client.OnBitmap(func(u *rdp.BitmapUpdate) {
		select {
		case frames <- u.Data[0]:
		default:
		}
	})
	recovered := make(chan struct{}, 1)
	client.OnReconnected(func() { recovered <- struct{}{} })
	client.OnDisconnect(func(err error) { t.Errorf("session ended: %v", err) })
	if err := client.Connect(); err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	first := srv.Next(t, 10*time.Second)
	if _, err := first.TLS.Write(rdptest.Frame(0, 0, 0x31)); err != nil {
		t.Fatal(err)
	}
	waitFrame(t, frames, 0x31)
	if err := first.Raw.Close(); err != nil {
		t.Fatal(err)
	}
	second := srv.Next(t, 10*time.Second)
	select {
	case <-recovered:
	case <-time.After(10 * time.Second):
		t.Fatal("client did not report recovery")
	}
	if _, err := second.TLS.Write(rdptest.Frame(0, 0, 0x72)); err != nil {
		t.Fatal(err)
	}
	waitFrame(t, frames, 0x72)
}

// observer stands in for the CLI: it watches the viewer's client and
// sets recovery callbacks of its own, which the viewer must keep.
type observer struct {
	client     atomic.Pointer[rdp.Client]
	lost, back atomic.Int32 // calls of its recovery callbacks
}

// watch records the client and sets its recovery callbacks.
func (o *observer) watch(c *rdp.Client) {
	o.client.Store(c)
	c.OnReconnecting(func() { o.lost.Add(1) })
	c.OnReconnected(func() { o.back.Add(1) })
}

// checkRecoveries checks that the observer's callbacks ran n times.
func (o *observer) checkRecoveries(t *testing.T, n int32) {
	t.Helper()
	if lost, back := o.lost.Load(), o.back.Load(); lost != n || back != n {
		t.Errorf("the observer saw %d losses and %d recoveries, want %d of each", lost, back, n)
	}
}

// openTab starts a single-tab viewer of srv's desktop, watched by obs,
// and connects a tab to it. It returns the tab and the channel that
// closes when the session ends.
func openTab(t *testing.T, srv *rdptest.Server, obs *observer) (net.Conn, <-chan struct{}) {
	t.Helper()
	handler, done := NewAutoWebHandler(recoveryOptions(srv), obs.watch)
	viewer := httptest.NewServer(handler)
	t.Cleanup(viewer.Close)
	tab := dialWebSocket(t, viewer.URL, "/ws?w=320&h=240")
	t.Cleanup(func() { _ = tab.Close() })
	return tab, done
}

// nextMessage reads the tab's messages until one of type want, failing
// on any of the types in refuse.
func nextMessage(t *testing.T, tab net.Conn, want byte, refuse ...byte) []byte {
	t.Helper()
	if err := tab.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1<<16)
	for {
		msg, err := readWSFrame(tab, buf, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatalf("waiting for message %#x: %v", want, err)
		}
		switch {
		case len(msg) == 0:
		case msg[0] == want:
			return slices.Clone(msg)
		case slices.Contains(refuse, msg[0]):
			t.Fatalf("tab received %d bytes starting %#x while waiting for %#x", len(msg), msg[:min(len(msg), 16)], want)
		}
	}
}

// pressKey sends a key press from the tab.
func pressKey(t *testing.T, tab net.Conn, scancode uint16) {
	t.Helper()
	msg := binary.LittleEndian.AppendUint16([]byte{0x01}, scancode)
	if err := sendClientFrame(tab, wsBinary, binary.LittleEndian.AppendUint16(msg, 0)); err != nil {
		t.Fatal(err)
	}
}

// shareData returns the pduType2 and body of a Share Data PDU in a
// client's slow-path packet: X.224 Data (3 bytes), an MCS Send Data
// Request (6 bytes and a PER length of 1 or 2), a Share Control header
// (6 bytes) and a Share Data header (12 bytes, pduType2 at its 9th).
func shareData(packet []byte) (byte, []byte, bool) {
	if len(packet) < 10 || packet[3] != 0x64 {
		return 0, nil, false
	}
	i := 10
	if packet[9]&0x80 != 0 {
		i = 11
	}
	if len(packet) < i+18 {
		return 0, nil, false
	}
	return packet[i+14], packet[i+18:], true
}

// keyPresses returns the scancodes of the key presses (event type 4
// without the release flag 0x8000) in an Input PDU's body.
func keyPresses(body []byte) []uint16 {
	if len(body) < 4 {
		return nil
	}
	var keys []uint16
	events := body[4:]
	for range binary.LittleEndian.Uint16(body) {
		if len(events) < 12 {
			break
		}
		if binary.LittleEndian.Uint16(events[4:]) == 4 && binary.LittleEndian.Uint16(events[6:])&0x8000 == 0 {
			keys = append(keys, binary.LittleEndian.Uint16(events[8:]))
		}
		events = events[12:]
	}
	return keys
}

// clientUntilRedrawAndKey reads what the client sends on s until it has
// both asked to redraw the area want, in a Refresh Rect PDU (type 33),
// and sent a key press, in either order, and returns the keys pressed
// by then. The viewer asks for the redraw just after telling the tab it
// is connected, so a key the tab presses at once can come first.
func clientUntilRedrawAndKey(t *testing.T, s *rdptest.Session, want []byte) []uint16 {
	t.Helper()
	if err := s.Raw.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var keys []uint16
	redrawn := false
	for !redrawn || len(keys) == 0 {
		packet, err := rdptest.ReadTPKT(s.TLS)
		if err != nil {
			t.Fatalf("reading the client with the redraw seen %t and keys %#x: %v", redrawn, keys, err)
		}
		pduType2, body, ok := shareData(packet)
		switch {
		case !ok:
		case pduType2 == 33:
			redrawn = redrawn || slices.Equal(body, want)
		case pduType2 == 28:
			keys = append(keys, keyPresses(body)...)
		}
	}
	return keys
}

// tabReady waits for the redraw the viewer requests once the tab's
// callbacks are in place, and returns its Refresh Rect body; a frame or
// status sent sooner can be lost.
func tabReady(t *testing.T, s *rdptest.Session) []byte {
	t.Helper()
	if err := s.Raw.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for {
		packet, err := rdptest.ReadTPKT(s.TLS)
		if err != nil {
			t.Fatalf("waiting for the tab's redraw: %v", err)
		}
		if pduType2, body, ok := shareData(packet); ok && pduType2 == 33 {
			return body
		}
	}
}

// writeServer writes a server message on a session.
func writeServer(t *testing.T, conn *tls.Conn, message []byte) {
	t.Helper()
	if _, err := conn.Write(message); err != nil {
		t.Fatal(err)
	}
}

// TestTabServerSize connects a 320×240 tab to a server that offers
// 640×480, and as a control to one that keeps the size. The tab hears a
// size the server chose before the first frame, and the redraw the
// viewer requests covers the server's whole desktop.
func TestTabServerSize(t *testing.T) {
	for _, tc := range []struct {
		name  string
		offer bool // the server offers w×h
		w, h  uint16
	}{
		{"server size", true, 640, 480},
		{"requested size", false, 320, 240},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var srv *rdptest.Server
			if tc.offer {
				srv = rdptest.ListenDesktop(t, tc.w, tc.h)
			} else {
				srv = rdptest.Listen(t)
			}
			tab, _ := openTab(t, srv, &observer{})
			session := srv.Next(t, 10*time.Second)
			refresh := tabReady(t, session)
			// numberOfAreas and padding, then an inclusive rectangle.
			want := binary.LittleEndian.AppendUint16(binary.LittleEndian.AppendUint16([]byte{1, 0, 0, 0, 0, 0, 0, 0}, tc.w-1), tc.h-1)
			if !slices.Equal(refresh, want) {
				t.Errorf("the viewer asked for a redraw of %v, want %v", refresh, want)
			}
			writeServer(t, session.TLS, rdptest.Frame(0, 0, 1))
			if tc.w != 320 {
				msg := nextMessage(t, tab, wsMsgResize, wsMsgBitmap)
				if got := []uint16{binary.LittleEndian.Uint16(msg[1:]), binary.LittleEndian.Uint16(msg[3:])}; !slices.Equal(got, []uint16{tc.w, tc.h}) {
					t.Errorf("tab resized to %v, want %dx%d", got, tc.w, tc.h)
				}
			}
			nextMessage(t, tab, wsMsgBitmap, wsMsgResize)
		})
	}
}

// TestTabSurvivesRDPDrop drops only the RDP connection behind an open
// tab. The tab hears that the client is reconnecting and then that it
// is back; a key pressed in between never reaches the server, while
// a redraw of the whole 320×240 desktop and the next key do, and the
// tab draws the next frame.
func TestTabSurvivesRDPDrop(t *testing.T) {
	srv := rdptest.Listen(t)
	var obs observer
	tab, done := openTab(t, srv, &obs)
	first := srv.Next(t, 10*time.Second)
	tabReady(t, first)
	writeServer(t, first.TLS, rdptest.Frame(0, 0, 0x31))
	nextBitmapAt(t, tab)

	if err := first.Raw.Close(); err != nil {
		t.Fatal(err)
	}
	if got := nextMessage(t, tab, wsMsgStatus); !slices.Equal(got, []byte{wsMsgStatus, 1}) {
		t.Fatalf("status at the loss %#x, want reconnecting", got)
	}
	nextAttempt(t, tab)
	pressKey(t, tab, 0x10)
	second := srv.Next(t, 10*time.Second)
	// The size comes first, as a reconnect can also be a resize.
	if got := nextMessage(t, tab, wsMsgResize, wsMsgStatus); !slices.Equal(got, []byte{wsMsgResize, 0x40, 1, 0xF0, 0}) {
		t.Fatalf("size after recovery %#x, want 320x240", got)
	}
	if got := nextMessage(t, tab, wsMsgStatus); !slices.Equal(got, []byte{wsMsgStatus, 0}) {
		t.Fatalf("status after recovery %#x, want connected", got)
	}
	pressKey(t, tab, 0x11)
	// One area from (0, 0) to (319, 239), inclusive, after the area
	// count and three bytes of padding.
	whole := []byte{1, 0, 0, 0, 0, 0, 0, 0, 0x3f, 1, 0xef, 0}
	if keys := clientUntilRedrawAndKey(t, second, whole); !slices.Equal(keys, []uint16{0x11}) {
		t.Errorf("after recovery the client sent keys %#x, want only 0x11, pressed once it was back", keys)
	}
	writeServer(t, second.TLS, rdptest.Frame(0, 0, 0x72))
	nextBitmapAt(t, tab)
	obs.checkRecoveries(t, 1)
	select {
	case <-done:
		t.Error("the session ended after recovery")
	default:
	}
}

// TestTabClosedDuringRecovery closes the tab while the client retries.
// The session must end, which stops the CLI's server.
func TestTabClosedDuringRecovery(t *testing.T) {
	srv := rdptest.Listen(t)
	tab, done := openTab(t, srv, &observer{})
	first := srv.Next(t, 10*time.Second)
	tabReady(t, first)
	if err := first.Raw.Close(); err != nil {
		t.Fatal(err)
	}
	nextMessage(t, tab, wsMsgStatus)
	if err := tab.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the session went on after its tab closed")
	}
}

// TestTabLogoff logs the session off. The tab is told it is
// disconnected, without a reconnecting status, and the session ends.
func TestTabLogoff(t *testing.T) {
	srv := rdptest.Listen(t)
	tab, done := openTab(t, srv, &observer{})
	first := srv.Next(t, 10*time.Second)
	writeServer(t, first.TLS, rdptest.ShareData(pdu.PDUType2SetErrorInfo, 0, binary.LittleEndian.AppendUint32(nil, 0x0C)))
	if err := first.Raw.Close(); err != nil {
		t.Fatal(err)
	}
	nextMessage(t, tab, wsMsgDisconnect, wsMsgStatus)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the session went on after a logoff")
	}
}
