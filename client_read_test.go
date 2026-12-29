package rdp

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/fastpath"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
)

// TestSetupReadLifetime reads a setup packet before the new reader
// starts. On a retry, readerDone still belongs to the old connection.
func TestSetupReadLifetime(t *testing.T) {
	for _, phase := range []string{"initial", "retry"} {
		for _, end := range []string{"live", "close"} {
			t.Run(phase+"/"+end, func(t *testing.T) {
				conn := &packetCapture{}
				c := statsClient(t, conn)
				defer c.Close()
				if phase == "retry" {
					c.readerDone = make(chan struct{})
					close(c.readerDone)
				}
				conn.input.Reset(rdptest.Frame(0, 0, 0x11))
				calls := 0
				c.OnBitmap(func(*BitmapUpdate) { calls++ })
				read := false
				c.tpktConn = tpkt.NewConn(conn, slog.New(sessionLogger{message: "packet read", pause: func() {
					read = true
					if end == "close" {
						_ = c.Close()
					}
				}}))
				_, _, err := c.readFinalizationPDU()
				want := 1
				var cause error
				if end == "close" {
					want, cause = 0, net.ErrClosed
				}
				if !read || calls != want || !errors.Is(err, cause) {
					t.Errorf("read %t, callbacks %d, error %v, want a read, %d and %v", read, calls, err, want, cause)
				}
			})
		}
	}
}

// TestPacketAtShutdown holds a complete packet in the transport at
// the last read. A live connection delivers it. An ended one must
// discard it, even inside the nested reader after Deactivate All.
func TestPacketAtShutdown(t *testing.T) {
	draw := rdptest.BitmapPayload(0, 0, []byte{0x22, 0x7f})
	for _, phase := range []string{"active", "reactivation"} {
		var start [][]byte
		if phase == "reactivation" {
			start = [][]byte{rdptest.DeactivateAll(), rdptest.DemandActive(), rdptest.Synchronize(), rdptest.Cooperate()}
		}
		for _, tc := range []struct {
			name, event string
			data        []byte
		}{
			{"slow", "bitmap", rdptest.Frame(0, 0, 0x22)},
			{"fast", "bitmap", fastPathPDU(buildUpdate(fastpath.FragSingle, draw))},
			{"static", "channel", indication(statsClipboard, channelChunk(2, chunkFirst|chunkLast, "hi"))},
			{"font map", "resize", rdptest.FontMap()},
		} {
			if phase == "active" && tc.event == "resize" {
				continue
			}
			for _, end := range []string{"live", "close", "heartbeat"} {
				t.Run(phase+"/"+tc.name+"/"+end, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						checkLastRead(t, slices.Concat(start, [][]byte{tc.data}), tc.event, end)
					})
				})
			}
		}
	}
}

// checkLastRead sends one known good frame before the sequence. Only
// the live control should get the final callback.
func checkLastRead(t *testing.T, packets [][]byte, event, end string) {
	t.Helper()
	conn, peer := net.Pipe()
	defer peer.Close()
	go func() { _, _ = io.Copy(io.Discard, peer) }()
	c := statsClient(t, conn)
	defer c.Close()
	c.conn = conn
	c.opts.HeartbeatTimeout = time.Second
	var events []string
	c.OnBitmap(func(*BitmapUpdate) { events = append(events, "bitmap") })
	c.OnResize(func(_, _ int) { events = append(events, "resize") })
	c.registerChannelHandler("cliprdr", func(uint16, []byte) { events = append(events, "channel") })

	reads := 0
	release := make(chan struct{})
	c.tpktConn = tpkt.NewConn(conn, slog.New(sessionLogger{message: "packet read", pause: func() {
		reads++
		if reads == 1+len(packets) {
			<-release
		}
	}}))
	if err := c.startSession(); err != nil {
		t.Fatal(err)
	}
	sendSessionFrame(t, peer, 0x11)
	for _, packet := range packets {
		if _, err := peer.Write(packet); err != nil {
			t.Fatal(err)
		}
	}
	synctest.Wait()
	want := []string{"bitmap"}
	if reads != 1+len(packets) || !slices.Equal(events, want) {
		close(release)
		t.Fatalf("before loss got %d reads and events %v", reads, events)
	}
	var cause error
	switch end {
	case "live":
		want = append(want, event)
	case "close":
		_ = c.Close()
	case "heartbeat":
		time.Sleep(2 * time.Second)
		cause = ErrHeartbeatTimeout
	}
	synctest.Wait()
	if !errors.Is(c.DisconnectCause(), cause) || (c.State() == StateConnected) != (end == "live") {
		t.Errorf("before releasing the packet got state %v, cause %v", c.State(), c.DisconnectCause())
	}
	close(release)
	synctest.Wait()
	if !slices.Equal(events, want) {
		t.Errorf("events %v, want %v", events, want)
	}
	if end != "live" {
		select {
		case <-c.receiveLoopDone:
		default:
			t.Error("ended connection still has a reader")
		}
	}
}
