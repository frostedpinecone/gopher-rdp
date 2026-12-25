//go:build gui

package gui

import (
	"bytes"
	"testing"
	"testing/synctest"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
)

// windowPipe records the messages delivered by the broker's pipe writer.
type windowPipe struct{ bytes.Buffer }

// Close leaves the messages available to the test.
func (*windowPipe) Close() error { return nil }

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
