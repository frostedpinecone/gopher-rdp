package web

import (
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
)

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
	opts := rdp.DefaultOptions()
	opts.Host, opts.Port = "127.0.0.1", srv.Port()
	opts.AutoReconnect, opts.MaxReconnectAttempts = true, 3
	opts.HeartbeatTimeout = 0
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
	if _, err := first.TLS.Write(rdptest.Frame(0x31)); err != nil {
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
	if _, err := second.TLS.Write(rdptest.Frame(0x72)); err != nil {
		t.Fatal(err)
	}
	waitFrame(t, frames, 0x72)
}
