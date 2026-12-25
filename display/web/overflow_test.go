package web

import (
	"bytes"
	"image"
	"log/slog"
	"testing"
	"testing/synctest"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
)

// repaintHost counts the requests a tab makes to recover its picture.
type repaintHost struct {
	sessionHost
	requests int
}

// redraw passes the request on to the monitor dispatcher, if present.
func (h *repaintHost) redraw(s *monitorSession) {
	h.requests++
	if h.sessionHost != nil {
		h.sessionHost.redraw(s)
	}
}

// TestTabOverflow stalls the right tab and drops an update that spans
// both monitors. The server ignores refresh requests.
func TestTabOverflow(t *testing.T) {
	client, _ := connectAndDraw(t, rdptest.Listen(t), rdptest.Frame(160, 0, 0))
	synctest.Test(t, func(t *testing.T) {
		log := slog.New(slog.DiscardHandler)
		left, right := &recordingConn{}, &recordingConn{}
		tab := func(rec *recordingConn) *monitorSession {
			return newMonitorSession(&wsConn{Conn: rec, done: make(chan struct{})}, log, 0)
		}
		a, b := tab(left), tab(right)
		defer a.conn.shutdown(log, nil)
		defer b.conn.shutdown(log, nil)
		d := &Dispatcher{client: client, log: log, sessions: []*monitorSession{a, b}, desktop: image.Pt(320, 240)}
		d.active.rects = []MonitorRect{{Width: 160, Height: 1}, {X: 160, Width: 160, Height: 1}}
		healthy, stalled := &repaintHost{sessionHost: d}, &repaintHost{sessionHost: d}
		a.host, b.host, b.index = healthy, stalled, 1
		go a.sendUpdates()
		draw := func(x int, pixels []byte) {
			d.routeBitmaps([]bitmapMsg{{X: x, Width: len(pixels) / 4, Height: 1, TopDown: true, BitsPerPixel: 32, Data: pixels}})
		}
		for range cap(b.bitmapCh) {
			draw(160, []byte{1, 0, 0, 255})
		}
		for range 3 {
			draw(159, append([]byte{7, 0, 0, 255}, red...))
		}
		synctest.Wait()
		if len(left.writes) != 3 || left.writes[2][11] != 7 || healthy.requests != 0 || b.dropped == 0 {
			t.Fatalf("left got %d updates and %d refreshes, right dropped %d", len(left.writes), healthy.requests, b.dropped)
		}
		go b.sendUpdates()
		synctest.Wait()
		draw(161, []byte{4, 0, 0, 255})
		synctest.Wait()
		var pixels [2]byte
		for _, data := range right.writes {
			switch {
			case len(data) == 15 && data[3] < 2:
				pixels[data[3]] = data[11]
			case len(data) == 4+9+160*4 && bytes.Equal(data[4:13], []byte{wsMsgBitmap, 0, 0, 0, 0, 160, 0, 1, 0}):
				pixels[0], pixels[1] = data[13], data[17]
			default:
				t.Fatalf("unexpected rectangle of %d bytes", len(data))
			}
		}
		if pixels != [2]byte{red[0], 4} || stalled.requests != 1 {
			t.Errorf("right got reds %v and %d refreshes, want [%d 4] and one refresh", pixels, stalled.requests, red[0])
		}
	})
}

// TestVideoOverflow checks that the sender asks for a fresh picture once
// after a gap, and never does so after closing.
func TestVideoOverflow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, closed := range []bool{false, true} {
			rec := &recordingConn{}
			conn := &wsConn{Conn: rec, done: make(chan struct{})}
			s := newMonitorSession(conn, slog.New(slog.DiscardHandler), 0)
			host := &repaintHost{}
			s.host = host
			s.h264Ch = make(chan []byte, 64)
			q := paintQueue{video: s.h264Ch, log: s.log}
			for range cap(s.h264Ch) + 3 {
				q.queueVideo([]byte{1})
			}
			if closed {
				conn.shutdown(s.log, nil)
			}
			go s.sendFrames(s.h264Ch, "H.264")
			synctest.Wait()
			if !closed {
				q.queueVideo([]byte{2})
				synctest.Wait()
				if len(rec.writes) == 0 || !bytes.Equal(rec.writes[len(rec.writes)-1], []byte{2}) {
					t.Fatal("sender never caught up")
				}
			}
			conn.shutdown(s.log, nil)
			synctest.Wait()
			if closed && host.requests != 0 || !closed && host.requests != 1 {
				t.Errorf("closed %t: got %d redraws", closed, host.requests)
			}
		}
	})
}
