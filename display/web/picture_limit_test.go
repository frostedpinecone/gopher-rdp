package web

import (
	"bytes"
	"encoding/binary"
	"image"
	"log/slog"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/display/internal/picture"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
)

// TestTabPaintLimit shares one budget across a clipped bitmap, a video
// frame and its presentation request. The decoder reuses both sources.
func TestTabPaintLimit(t *testing.T) {
	for _, limit := range []int{59, 79, 80} {
		rec := &recordingConn{}
		s := limitedTab(rec, limit)
		mon := MonitorRect{X: 1, Width: 1, Height: 2}
		batch := []bitmapMsg{{Width: 2, Height: 2, BitsPerPixel: 32, stride: 12, TopDown: true, Data: []byte{
			0, 0, 0, 255, 4, 5, 6, 255, 99, 99, 99, 99,
			0, 0, 0, 255, 7, 8, 9, 255,
		}}}
		video := &egfx.H264Frame{NALData: []byte{0x65}}
		s.beginPaint()
		s.addBitmaps(batch, mon)
		if s.pictures.Used != 35 || len(s.bitmapCh) != 0 {
			t.Fatal("expected only the visible rows and the encoding space in the open paint")
		}
		s.queueVideo(video)
		if s.pictures.Used > limit || len(s.bitmapCh) != 0 || s.gap != (limit < 60) {
			t.Fatalf("limit %d: open paint uses %d bytes, gap %t", limit, s.pictures.Used, s.gap)
		}
		clear(batch[0].Data)
		clear(video.NALData)
		s.endPaint(time.Now(), true)
		if len(s.bitmapCh) != 1 {
			t.Fatalf("limit %d: queued %d messages", limit, len(s.bitmapCh))
		}
		paint := <-s.bitmapCh
		if limit < 80 {
			if paint != nil || s.pictures.Used != 0 || !s.gap || s.rects != 0 || s.frames != 0 {
				t.Fatalf("limit %d: expected only a redraw marker after overflow", limit)
			}
			if n := testing.AllocsPerRun(25, func() {
				s.addBitmaps(batch, mon)
				s.queueVideo(video)
			}); n != 0 {
				t.Errorf("limit %d: %.1f allocations while waiting for a redraw", limit, n)
			}
			continue
		}
		if paint == nil || s.pictures.Used != 80 || paint.bytes != 80 || paint.wire != 27 {
			t.Fatalf("an exact fit should use 80 bytes, got %d", s.pictures.Used)
		}
		if err := paint.write(rec, nil); err != nil {
			t.Fatal(err)
		}
		if len(rec.writes) != 3 || !bytes.Equal(rec.writes[0][11:], []byte{4, 5, 6, 255, 7, 8, 9, 255}) ||
			rec.writes[1][2] != wsMsgH264 || rec.writes[1][16] != 0x65 ||
			rec.writes[2][2] != wsMsgFrame || rec.writes[2][3] != frameH264 {
			t.Fatalf("mixed paint arrived as %x", rec.writes)
		}
		s.release(paint)
		if s.pictures.Used != 0 || s.rects != 0 || s.frames != 0 {
			t.Error("mixed paint left outstanding reservations")
		}
	}
}

// TestTabSnapshotOwner queues a small snapshot before and after the
// client changes. Only the second request can read the new framebuffer.
func TestTabSnapshotOwner(t *testing.T) {
	previous, _ := connectAndDraw(t, rdptest.Listen(t), rdptest.Frame(0, 0, 0))
	current, _ := connectAndDraw(t, rdptest.Listen(t), rdptest.Frame(1, 0, 0))
	synctest.Test(t, func(t *testing.T) {
		rec := &recordingConn{}
		s := limitedTab(rec, 46)
		defer s.conn.shutdown(s.log, nil)
		s.host = &Dispatcher{client: current}
		s.queueDesktop(previous, &MonitorRect{Width: 1, Height: 1})
		s.queueDesktop(current, &MonitorRect{X: 1, Width: 1, Height: 1})
		if len(s.bitmapCh) != 2 || s.pictures.Used != 46 {
			t.Fatalf("two one-pixel snapshots used %d bytes in %d entries", s.pictures.Used, len(s.bitmapCh))
		}
		go s.sendUpdates()
		synctest.Wait()
		if len(rec.writes) != 1 || !bytes.Equal(rec.writes[0][11:], red) || s.pictures.Used != 0 {
			t.Fatalf("after replacement got %x and %d reserved bytes", rec.writes, s.pictures.Used)
		}
	})
}

// TestRedrawEndsWithConnection ends the session during the first tile.
// The remaining tiles must never deliver a replacement's pixels.
func TestRedrawEndsWithConnection(t *testing.T) {
	client, _ := connectAndDraw(t, rdptest.Listen(t), rdptest.Frame(0, 0, 0))
	writes := 0
	err := picture.Stream(client, image.Rect(0, 0, 2, 1), snapshotHeader+4, snapshotHeader, client.Done(), func(r image.Rectangle, data []byte) error {
		writes++
		if writes == 1 && (r != image.Rect(0, 0, 1, 1) || !bytes.Equal(data[snapshotHeader:], red)) {
			t.Fatalf("unexpected first tile %v with %x", r, data[snapshotHeader:])
		}
		return client.Close()
	})
	if err != nil || writes != 1 {
		t.Fatalf("redraw wrote %d tiles, want one before shutdown, error %v", writes, err)
	}
}

// TestTabByteLimit fills just one monitor's byte allowance while the
// other drains. The recovery image is itself larger than that allowance.
func TestTabByteLimit(t *testing.T) {
	client, _ := connectAndDraw(t, rdptest.Listen(t), rdptest.Frame(160, 0, 0))
	for _, mode := range []string{"several", "oversized"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				left, right := &recordingConn{}, &recordingConn{}
				a, b := limitedTab(left, 128), limitedTab(right, 68)
				defer a.conn.shutdown(a.log, nil)
				defer b.conn.shutdown(b.log, nil)
				d := &Dispatcher{client: client, log: b.log, sessions: []*monitorSession{a, b}, desktop: image.Pt(320, 240)}
				d.active.rects = []MonitorRect{{Width: 160, Height: 2}, {X: 160, Width: 14, Height: 2}}
				healthy, stalled := &repaintHost{sessionHost: d}, &repaintHost{sessionHost: d}
				a.host, b.host, b.index = healthy, stalled, 1
				go a.sendUpdates()
				draw := func(x, w int) {
					data := bytes.Repeat([]byte{9, 8, 7, 255}, w)
					d.routeBitmaps([]bitmapMsg{{X: x, Width: w, Height: 1, TopDown: true, BitsPerPixel: 32, Data: data}})
					clear(data) // the decoder reuses its buffer
				}
				if mode == "several" {
					draw(161, 1)
					draw(161, 1)
					if b.dropped != 0 || len(b.bitmapCh) != 2 {
						t.Fatal("two small updates must fit")
					}
					draw(159, 3)
				} else {
					draw(159, 15)
				}
				synctest.Wait()
				if len(left.writes) != 1 || left.writes[0][11] != 9 || healthy.requests != 0 {
					t.Fatalf("healthy tab got %d writes and %d redraws", len(left.writes), healthy.requests)
				}
				if b.dropped == 0 || len(b.bitmapCh) != 1 || b.pictures.Used != 0 {
					t.Fatalf("stalled tab dropped %d, holds %d messages and %d bytes", b.dropped, len(b.bitmapCh), b.pictures.Used)
				}
				for range 10 {
					draw(160, 1)
				}
				go b.sendUpdates()
				synctest.Wait()
				checkTabTiles(t, right.writes)
				if b.pictures.Used != 0 || len(b.bitmapCh) != 0 || stalled.requests != 1 {
					t.Errorf("after redraw held %d bytes, %d messages and made %d requests", b.pictures.Used, len(b.bitmapCh), stalled.requests)
				}
				draw(161, 1)
				synctest.Wait()
				if last := right.writes[len(right.writes)-1]; len(last) != 15 || last[3] != 1 || last[11] != 9 {
					t.Errorf("update after redraw %x", last[:min(20, len(last))])
				}
			})
		})
	}
}

// limitedTab keeps a test's pixel allowance small enough to exercise
// full queues with a few pixels.
func limitedTab(conn net.Conn, limit int) *monitorSession {
	s := newMonitorSession(&wsConn{Conn: conn, done: make(chan struct{})}, slog.New(slog.DiscardHandler), 0)
	s.pictures.Limit = limit
	return s
}

// checkTabTiles reconstructs the monitor from bounded WebSocket frames.
func checkTabTiles(t *testing.T, frames [][]byte) {
	t.Helper()
	var pixels [28][4]byte
	for _, msg := range frames {
		if len(msg) < 15 || len(msg) > 68 || msg[0] != wsBinary|0x80 || msg[2] != wsMsgBitmap {
			t.Fatalf("unexpected redraw message of %d bytes", len(msg))
		}
		x, y := int(binary.LittleEndian.Uint16(msg[3:])), int(binary.LittleEndian.Uint16(msg[5:]))
		w, h := int(binary.LittleEndian.Uint16(msg[7:])), int(binary.LittleEndian.Uint16(msg[9:]))
		if x+w > 14 || y+h > 2 || len(msg) != 11+4*w*h {
			t.Fatalf("invalid tile at %d,%d of size %dx%d in %d bytes", x, y, w, h, len(msg))
		}
		rgba := msg[11:]
		for row := range h {
			for col := range w {
				copy(pixels[(y+row)*14+x+col][:], rgba[:4])
				rgba = rgba[4:]
			}
		}
	}
	if !bytes.Equal(pixels[0][:], red) {
		t.Errorf("first pixel %x, want the latest %x", pixels[0], red)
	}
	for i, px := range pixels {
		if px[3] != 255 {
			t.Errorf("missing pixel %d", i)
		}
	}
}

// TestTabRetirement replaces a tab with one bitmap stuck in Write,
// another queued and a video frame in an unfinished paint.
func TestTabRetirement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer peer.Close()
		s := limitedTab(conn, 80)
		v := &autoViewer{log: s.log}
		v.tab.session.Store(s)
		s.host = v
		go s.sendUpdates()
		msg := []bitmapMsg{{Width: 1, Height: 1, TopDown: true, BitsPerPixel: 32, Data: red}}
		s.queueBitmaps(msg)
		synctest.Wait()
		s.queueBitmaps(msg)
		synctest.Wait()
		s.beginPaint()
		s.queueVideo(&egfx.H264Frame{NALData: []byte{0x65}})
		if len(s.bitmapCh) != 1 || s.pictures.Used != 79 {
			t.Errorf("stalled writer holds %d messages and %d bytes", len(s.bitmapCh), s.pictures.Used)
		}
		rec := &recordingConn{}
		next := limitedTab(rec, 80)
		defer next.conn.shutdown(next.log, nil)
		v.open(next)
		synctest.Wait()
		s.endPaint(time.Time{}, false)
		s.queueBitmaps(msg)
		if len(rec.writes) != 1 || v.tab.session.Load() != next {
			t.Fatal("new tab did not take over")
		}
		if len(s.bitmapCh) != 0 || s.pictures.Used != 0 || s.rects != 0 || s.frames != 0 {
			t.Errorf("closed tab holds %d messages and %d bytes", len(s.bitmapCh), s.pictures.Used)
		}
	})
}
