//go:build gui

package gui

import (
	"bytes"
	"io"
	"log/slog"
	"testing"
	"testing/synctest"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
)

// windowPipe records the messages delivered by the broker's pipe writer.
type windowPipe struct{ bytes.Buffer }

// Close leaves the messages available to the test.
func (*windowPipe) Close() error { return nil }

// TestWindowPaintLimit bounds the batch before the end of a paint.
// The limit applies only to the visible columns of a strided surface.
func TestWindowPaintLimit(t *testing.T) {
	child := &childProc{writeCh: make(chan []byte, 5)}
	child.pictures.Limit = 50 // two two-row, one-column messages, not three
	mon := MonitorInfo{X: 1, Width: 1, Height: 2}
	rect := bitmapRect{Width: 2, Height: 2, stride: 12, Data: []byte{
		0, 0, 0, 255, 4, 5, 6, 255, 99, 99, 99, 99,
		0, 0, 0, 255, 7, 8, 9, 255,
	}}
	child.beginPaint()
	for range 2 {
		child.queueBitmap(mon, rect)
	}
	if len(child.writeCh) != 0 || child.pictures.Used != 42 || len(child.batch) != 2 ||
		!bytes.Equal(child.batch[0][bitmapHeader:], []byte{4, 5, 6, 255, 7, 8, 9, 255}) {
		t.Fatal("two clipped rectangles should fit in the unpublished paint")
	}
	child.queueBitmap(mon, rect)
	if child.pictures.Used != 0 || len(child.batch) != 0 || child.pending == nil || !child.pending.repaint {
		t.Fatal("an oversized paint did not release its pixels and request a redraw")
	}
	if n := testing.AllocsPerRun(25, func() { child.queueBitmap(mon, rect) }); n > 0 {
		t.Errorf("copied more data while waiting for a redraw, %.1f allocations", n)
	}
	child.endPaint()
	if len(child.writeCh) != 1 || <-child.writeCh != nil {
		t.Error("expected a single redraw wakeup after the paint")
	}
}

// TestWindowByteLimit reaches the byte limit before the entry limit,
// both with several small messages and with one oversized rectangle.
// The right monitor must catch up even without a further server update.
func TestWindowByteLimit(t *testing.T) {
	srv := rdptest.Listen(t)
	live := loopbackBroker(t, srv)
	peer := srv.Next(t, msgTimeout)
	row := rdptest.BitmapPayload(319, 0, []byte{0, 0xf8, 0xe0, 7, 0x1f, 0})
	if _, err := peer.TLS.Write(rdptest.ShareData(2, 0, row)); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		childGets(t, live, i, MsgBitmap)
	}
	for _, mode := range []string{"several", "oversized"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mons := []MonitorInfo{{X: 319, Width: 1, Height: 2}, {X: 320, Width: 6, Height: 2}}
				s := newBroker(live.current(), &live.opts, mons, live.log, newRetryOptions(nil))
				left, right := &windowPipe{}, &windowPipe{}
				for i, out := range []*windowPipe{left, right} {
					child := &childProc{stdin: out, writeCh: make(chan []byte, 12), done: make(chan struct{})}
					child.pictures.Limit = 34 // two one-pixel messages with their pipe headers
					s.children[i] = child
					defer close(child.done)
				}
				slow := s.children[1]
				go s.runChildWriter(0)
				if mode == "several" {
					for range 2 {
						s.routeBitmaps([]bitmapRect{{X: 320, Width: 1, Height: 1, Data: []byte{1, 0, 0, 255}}})
					}
					if len(slow.writeCh) != 2 || slow.pending != nil {
						t.Fatal("two small messages should fit")
					}
				}
				both := bitmapRect{X: 319, Width: 7, Height: 2, Data: make([]byte, 56)}
				both.Data[0] = 77
				s.routeBitmaps([]bitmapRect{both})
				synctest.Wait()
				if slow.pending == nil || !slow.pending.repaint || len(slow.writeCh) > 2 || slow.pictures.Used > 34 {
					t.Fatalf("right queue has %d messages, %d bytes and backlog %v", len(slow.writeCh), slow.pictures.Used, slow.pending)
				}
				for range 5 {
					s.routeBitmaps([]bitmapRect{{X: 320, Width: 1, Height: 1, Data: []byte{2, 0, 0, 255}}})
				}
				sendToChild(slow, MsgResize, EncodeResize(6, 2))
				kind, data, err := ReadMsg(left, nil)
				if err != nil || kind != MsgBitmap || len(data) != 16 || data[8] != 77 || left.Len() != 0 {
					t.Fatalf("draining monitor got %d, %v, %v", kind, data, err)
				}
				go s.runChildWriter(1)
				synctest.Wait()
				checkWindowTiles(t, right, mode == "several")
				if slow.pending != nil || slow.pictures.Used != 0 || len(slow.writeCh) != 0 {
					t.Errorf("after redraw %d bytes retained, %d messages and backlog %v", slow.pictures.Used, len(slow.writeCh), slow.pending)
				}
			})
		})
	}
}

// checkWindowTiles rebuilds the monitor from the frames after its resize.
func checkWindowTiles(t *testing.T, out *windowPipe, queued bool) {
	t.Helper()
	if queued {
		for range 2 {
			if kind, data, err := ReadMsg(out, nil); err != nil || kind != MsgBitmap || len(data) != 12 || data[8] != 1 {
				t.Fatalf("older message %d, %v, error %v", kind, data, err)
			}
		}
	}
	if kind, data, err := ReadMsg(out, nil); err != nil || kind != MsgResize || !bytes.Equal(data, EncodeResize(6, 2)) {
		t.Fatalf("expected resize before the redraw, got %d, %v, error %v", kind, data, err)
	}
	var pixels [12][4]byte
	for out.Len() != 0 {
		kind, data, err := ReadMsg(out, nil)
		if err != nil || kind != MsgBitmap || len(data) < 12 || len(data)+5 > 34 {
			t.Fatalf("redraw message %d, %d bytes, error %v", kind, len(data)+5, err)
		}
		x, y, w, h, rgba := DecodeBitmap(data)
		for row := range int(h) {
			for col := range int(w) {
				copy(pixels[(int(y)+row)*6+int(x)+col][:], rgba[:4])
				rgba = rgba[4:]
			}
		}
	}
	if pixels[0] != [4]byte{0, 255, 0, 255} || pixels[1] != [4]byte{0, 0, 255, 255} {
		t.Errorf("right monitor starts with %v", pixels[:2])
	}
	for i, px := range pixels {
		if px[3] != 255 {
			t.Errorf("redraw skipped pixel %d", i)
		}
	}
}

// TestWindowRetirement holds a write in the pipe, then retires a
// child with a second message still queued.
func TestWindowRetirement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in, out := io.Pipe()
		defer in.Close()
		defer out.Close()
		child := &childProc{stdin: out, writeCh: make(chan []byte, 8), done: make(chan struct{})}
		child.pictures.Limit = 34
		s := &brokerState{log: slog.New(slog.DiscardHandler), children: []*childProc{child}, monitors: []MonitorInfo{{Width: 1, Height: 1}}}
		go s.runChildWriter(0)
		draw := []bitmapRect{{Width: 1, Height: 1, Data: []byte{4, 5, 6, 255}}}
		s.routeBitmaps(draw)
		synctest.Wait()
		for range 2 {
			s.routeBitmaps(draw)
		}
		synctest.Wait()
		if len(child.writeCh) != 1 || child.pictures.Used != 34 || child.pending == nil {
			t.Errorf("blocked write left %d queued, %d bytes and backlog %v", len(child.writeCh), child.pictures.Used, child.pending)
		}
		close(child.done)
		_ = in.Close()
		synctest.Wait()
		s.routeBitmaps(draw)
		if child.pending != nil || child.pictures.Used != 0 || len(child.writeCh) != 0 {
			t.Errorf("retired window holds %d messages, %d bytes and backlog %v", len(child.writeCh), child.pictures.Used, child.pending)
		}
	})
}

// TestWindowOverflow stalls one window while the server draws across
// the monitor boundary. A reconnect also asks both windows for lock keys.
func TestWindowOverflow(t *testing.T) {
	srv := rdptest.Listen(t)
	live := loopbackBroker(t, srv)
	peer := srv.Next(t, msgTimeout)
	pair := rdptest.BitmapPayload(319, 0, []byte{0, 0xf8, 0xe0, 7})
	if _, err := peer.TLS.Write(rdptest.ShareData(2, 0, pair)); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		childGets(t, live, i, MsgBitmap)
	}
	synctest.Test(t, func(t *testing.T) {
		s := newBroker(live.current(), &live.opts, live.monitors, live.log, newRetryOptions(nil))
		out := &windowPipe{}
		s.children[0] = &childProc{writeCh: make(chan []byte, 4)}
		slow := &childProc{stdin: out, writeCh: make(chan []byte, 2), done: make(chan struct{})}
		s.children[1] = slow
		defer close(slow.done)
		for range cap(slow.writeCh) {
			s.routeBitmaps([]bitmapRect{{X: 320, Width: 1, Height: 1, Data: []byte{1, 0, 0, 255}}})
		}
		s.routeBitmaps([]bitmapRect{{X: 319, Width: 2, Height: 1, Data: []byte{255, 0, 0, 255, 0, 255, 0, 255}}})
		s.sendToAllChildren(MsgResendLocks, nil)
		if got := childGets(t, s, 0, MsgBitmap); !bytes.Equal(got[8:], []byte{255, 0, 0, 255}) {
			t.Fatalf("left monitor got %x", got)
		}
		childGets(t, s, 0, MsgResendLocks)
		sendToChild(slow, MsgResendLocks, nil)
		sendToChild(slow, MsgResize, EncodeResize(300, 240))
		sendToChild(slow, MsgResize, EncodeResize(320, 240))
		go s.runChildWriter(1)
		synctest.Wait()
		s.routeBitmaps([]bitmapRect{{X: 321, Width: 1, Height: 1, Data: []byte{4, 0, 0, 255}}})
		synctest.Wait()

		var pixels [8]byte
		var locks, sizes, pictures int
		for out.Len() > 0 {
			kind, data, err := ReadMsg(out, nil)
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case MsgBitmap:
				x, _, w, h, rgba := DecodeBitmap(data)
				if w > 1 {
					pictures++
					if sizes != 1 || x != 0 || w != 320 || h != 240 {
						t.Errorf("picture at %d, %dx%d after %d resizes", x, w, h, sizes)
					}
				}
				copy(pixels[int(x)*4:], rgba)
			case MsgResendLocks:
				locks++
			case MsgResize:
				sizes++
				if !bytes.Equal(data, EncodeResize(320, 240)) {
					t.Errorf("stale resize %x", data)
				}
			default:
				t.Fatalf("unexpected message %d", kind)
			}
		}
		if pixels != [8]byte{0, 255, 0, 255, 4, 0, 0, 255} || locks != 1 || sizes != 1 || pictures != 1 {
			t.Errorf("pixels %v, %d lock requests, %d resizes and %d pictures", pixels, locks, sizes, pictures)
		}
	})
}
