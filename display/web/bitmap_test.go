package web

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

// TestBitmapBatch checks the wire bytes across successive frame writes.
func TestBitmapBatch(t *testing.T) {
	var frames bitmapBuffer
	var conn recordingConn
	rgba := bitmapMsg{
		X: 256, Y: 2, Width: 1, Height: 1, BitsPerPixel: 32, TopDown: true,
		Data: []byte{1, 2, 3, 0},
	}
	packed := bitmapMsg{
		X: 4, Y: 5, Width: 1, Height: 2, BitsPerPixel: 15,
		Data: []byte{0, 0x7C, 0x1F, 0},
	}
	if err := frames.writeBatch(&conn, []bitmapMsg{rgba, packed}); err != nil {
		t.Fatal(err)
	}
	want := []byte{
		0x82, 30,
		1, 0, 1, 2, 0, 1, 0, 1, 0, 1, 2, 3, 0,
		1, 4, 0, 5, 0, 1, 0, 2, 0, 0, 0, 255, 255, 255, 0, 0, 255,
	}
	if len(conn.writes) != 1 || !bytes.Equal(conn.writes[0], want) {
		t.Fatalf("bitmap frame = %x, want %x", conn.writes, want)
	}

	// Reuse the buffer. A short source must never repeat earlier pixels.
	short := packed
	short.Data = short.Data[:3]
	invalid := rgba
	invalid.X = 65536
	if err := frames.writeBatch(&conn, []bitmapMsg{short, invalid}); err != nil {
		t.Fatal(err)
	}
	if len(conn.writes) != 1 {
		t.Fatalf("unexpected frame for invalid rectangles: %x", conn.writes[1:])
	}
	if err := frames.writeBatch(&conn, []bitmapMsg{short, rgba}); err != nil {
		t.Fatal(err)
	}
	want = append([]byte{0x82, 13}, want[2:15]...)
	if len(conn.writes) != 2 || !bytes.Equal(conn.writes[1], want) {
		t.Fatalf("mixed batch = %x, want %x", conn.writes[1:], want)
	}

	conn.errWrite = io.ErrClosedPipe
	if err := frames.writeBatch(&conn, []bitmapMsg{rgba}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("write error = %v, want closed pipe", err)
	}
}

// TestClipPackedBitmap crops the top right of a bottom-up RGB555 image.
func TestClipPackedBitmap(t *testing.T) {
	msg := bitmapMsg{
		Width: 2, Height: 3, BitsPerPixel: 15,
		Data: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12},
	}
	mon := MonitorRect{X: 1, Width: 1, Height: 2}
	got, ok := clipBitmapToMonitor(msg, mon)
	if !ok || !bytes.Equal(got.Data, []byte{7, 8, 11, 12}) || got.TopDown {
		t.Fatalf("unexpected bottom-up crop: %+v", got)
	}
	msg.TopDown = true
	got, ok = clipBitmapToMonitor(msg, mon)
	if !ok || !bytes.Equal(got.Data, []byte{3, 4, 7, 8}) || !got.TopDown {
		t.Fatalf("unexpected top-down crop: %+v", got)
	}
	msg.Data = msg.Data[:10]
	if _, ok := clipBitmapToMonitor(msg, mon); ok {
		t.Fatal("accepted a truncated source bitmap")
	}
}
