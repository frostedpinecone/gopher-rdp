package web

import (
	"bufio"
	"bytes"
	"io"
	"log/slog"
	"net"
	"testing"
	"testing/synctest"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpsnd"
)

// TestMonitorAudioFrame checks each monitor receives one intact frame
// without writing into the shared audio buffer.
func TestMonitorAudioFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := slog.New(slog.DiscardHandler)
		opts := rdp.DefaultOptions()
		opts.Host = "unused.invalid"
		client, err := rdp.NewClient(opts)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		d := NewDispatcher(opts, make([]MonitorRect, 2), log, rdp.KeyboardScancode, nil)
		d.client = client
		var peers [2]net.Conn
		for i := range peers {
			server, peer := net.Pipe()
			defer peer.Close()
			defer server.Close()
			peers[i] = peer
			conn := &wsConn{Conn: server, br: bufio.NewReader(server), done: make(chan struct{})}
			s := &monitorSession{
				browserControls: browserControls{conn: conn, log: log},
				host:            d,
				audioCh:         make(chan []byte, 1),
			}
			d.sessions[i] = s
			go s.run()
		}
		synctest.Wait()

		want := []byte{0x82, 13, 6, 2, 0, 0x80, 0xbb, 0, 0, 16, 0, 1, 2, 3, 4}
		sample := &rdpsnd.AudioSample{
			Format: rdpsnd.AudioFormat{Channels: 2, SamplesPerSec: 48000, BitsPerSample: 16},
			Data:   []byte{1, 2, 3, 4},
		}
		frame := audioFrame(sample, log)
		before := bytes.Clone(frame)
		d.broadcast(func(s *monitorSession) { s.audioCh <- frame })
		synctest.Wait()
		for i, peer := range peers {
			if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, len(want))
			if _, err := io.ReadFull(peer, buf); err != nil || !bytes.Equal(buf, want) {
				t.Fatalf("monitor %d got %x, error %v, want %x", i, buf, err, want)
			}
		}
		if !bytes.Equal(frame, before) {
			t.Fatalf("monitor writers modified the shared audio frame: %x became %x", before, frame)
		}
	})
}
