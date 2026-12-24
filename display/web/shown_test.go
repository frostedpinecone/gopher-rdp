package web

import (
	"bytes"
	"log/slog"
	"net"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
)

// TestShownFrames asks a tab about each frame, after its bitmaps or its
// H.264, while the times are wanted, and counts the answers.
func TestShownFrames(t *testing.T) {
	srv := rdptest.Listen(t)
	opts := recoveryOptions(srv)
	opts.Width, opts.Height, opts.GFX = 320, 240, true
	client, err := rdp.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	g := openGraphics(t, srv.Next(t, 10*time.Second))
	g.expect("before a tab", "no H.264")
	g.confirm()
	viewer := httptest.NewServer(NewWebHandler(client, nil, 320, 240, rdp.KeyboardScancode))
	t.Cleanup(viewer.Close)
	tab := dialWebSocket(t, viewer.URL, "/ws?w=320&h=240&avc=1")
	t.Cleanup(func() { _ = tab.Close() })
	nextMessage(t, tab, wsMsgBitmap) // the desktop
	g.expect("a tab with H.264", "H.264", "redraw")
	g.confirm()

	g.draw(10, egfx.CodecUncompressed, 0)
	nextMessage(t, tab, wsMsgBitmap)
	g.draw(11, egfx.CodecUncompressed, 0)
	nextMessage(t, tab, wsMsgBitmap, wsMsgFrame) // nobody asked for times
	client.TimeShownFrames(true)
	for i, frame := range []struct {
		codec  uint16
		stream byte
		kind   byte
	}{
		{egfx.CodecUncompressed, frameBitmaps, wsMsgBitmap},
		{egfx.CodecAVC420, frameH264, wsMsgH264},
	} {
		g.draw(20, frame.codec, 0x65)
		nextMessage(t, tab, frame.kind, wsMsgFrame)
		request := nextMessage(t, tab, wsMsgFrame)
		if len(request) != frameRequestSize || request[1] != frame.stream {
			t.Fatalf("the tab is asked with % x, want stream %d", request, frame.stream)
		}
		time.Sleep(50 * time.Millisecond) // it takes the page this long
		for _, answer := range [][]byte{request[:9], append(bytes.Clone(request), 0), request} {
			if err := sendClientFrame(tab, wsBinary, answer); err != nil {
				t.Fatal(err)
			}
		}
		waitShown(t, client, i+1)
	}
	// A frame with both is asked about once, after its H.264.
	before := client.Stats()
	g.send(egfx.CmdStartFrame, make([]byte, 8)...)
	g.update(30, egfx.CodecUncompressed, 0)
	g.update(40, egfx.CodecAVC420, 0x61)
	g.send(egfx.CmdEndFrame, make([]byte, 4)...)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		now := client.Stats()
		if now.Drawn.Count() > before.Drawn.Count() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the frame was not drawn")
		}
	}
	client.TimeShownFrames(false)
	g.draw(50, egfx.CodecUncompressed, 0)
	g.draw(51, egfx.CodecAVC420, 0x61)
	if asked := askedUntil(t, tab, 50, 51); !slices.Equal(asked, []byte{frameH264}) {
		t.Errorf("after bitmaps and H.264 the tab is asked about streams %v, want one of H.264", asked)
	}
	stats := client.Stats()
	if quickest := stats.Shown.Quantile(0); quickest < 45*time.Millisecond || quickest > 5*time.Second {
		t.Errorf("a frame that took over 50 ms counts as %v", quickest)
	}
}

// askedUntil reads a tab's messages up to a bitmap and an H.264 picture in
// two columns, and returns the streams that it was asked about before.
func askedUntil(t *testing.T, tab net.Conn, bitmap, picture byte) []byte {
	t.Helper()
	if err := tab.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var asked []byte
	buf := make([]byte, 1<<16)
	for left := 2; left > 0; {
		msg, err := readWSFrame(tab, buf, slog.New(slog.DiscardHandler))
		switch {
		case err != nil:
			t.Fatal(err)
		case len(msg) < 5:
		case msg[0] == wsMsgFrame:
			asked = append(asked, msg[1])
		case msg[0] == wsMsgBitmap && msg[1] == bitmap, msg[0] == wsMsgH264 && msg[4] == picture:
			left--
		}
	}
	return asked
}

// waitShown waits until the client counted n shown frames, and then for a
// moment in which it must not count more.
func waitShown(t *testing.T, client *rdp.Client, n int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		stats := client.Stats()
		if stats.Shown.Count() >= n {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d frames shown, want %d", stats.Shown.Count(), n)
		}
	}
	time.Sleep(20 * time.Millisecond)
	if stats := client.Stats(); stats.Shown.Count() != n {
		t.Errorf("%d frames shown, want %d", stats.Shown.Count(), n)
	}
}

// TestClippedFrame keeps the frame's start in a monitor's part of a bitmap.
func TestClippedFrame(t *testing.T) {
	msg := bitmapMsg{Width: 4, Height: 1, BitsPerPixel: 32, TopDown: true, Data: make([]byte, 16), Frame: time.Now()}
	for _, width := range []int{4, 2} {
		if got, ok := clipBitmapToMonitor(msg, MonitorRect{Width: width, Height: 1}); !ok || !got.Frame.Equal(msg.Frame) {
			t.Errorf("a part %d pixels wide has the start %v, want %v", width, got.Frame, msg.Frame)
		}
	}
}
