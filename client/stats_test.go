package main

import (
	"strings"
	"sync"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
)

// TestCheckStats refuses intervals under a second, but not the default.
func TestCheckStats(t *testing.T) {
	for every, ok := range map[time.Duration]bool{
		0: true, time.Second: true, time.Minute: true,
		time.Millisecond: false, 999 * time.Millisecond: false, -time.Second: false,
	} {
		if err := checkStats(every); (err == nil) != ok {
			t.Errorf("-stats %s: %v, want it accepted: %t", every, err, ok)
		}
	}
	if f := parseFlags(t, "-stats", "10s"); f.stats != 10*time.Second {
		t.Errorf("-stats 10s set %s", f.stats)
	}
}

// TestStatsLine names every path, and the rates only of an interval.
func TestStatsLine(t *testing.T) {
	s := rdp.Stats{Received: rdp.ReceivedBytes{Graphics: 2_500_000, FastPath: 1500, SlowPath: 999, Audio: 1, Other: 0}}
	for in, want := range map[time.Duration]string{
		0: "received 2.5 MB (graphics 2.5 MB, fast path 1.5 kB, slow path 999 B, audio 1 B, other 0 B); " +
			"0 frames; drawn none; shown none; input none",
		2 * time.Second: "received 2.5 MB in 2.0 s, 1.3 MB/s (graphics 2.5 MB, fast path 1.5 kB, slow path 999 B, audio 1 B, other 0 B); " +
			"0 frames, 0.0/s; drawn none; shown none; input none",
	} {
		if got := statsLine(&s, in); got != want {
			t.Errorf("over %s:\n got %s\nwant %s", in, got, want)
		}
	}
}

// TestSessionStats runs a session with -stats: the viewer is asked for its
// frames, intervals are printed while it is connected and the total at the
// end.
func TestSessionStats(t *testing.T) {
	srv := rdptest.Listen(t)
	opts := rdp.DefaultOptions()
	opts.Host, opts.Port = "127.0.0.1", srv.Port()
	opts.HeartbeatTimeout, opts.AutoReconnect = 0, false
	client, err := rdp.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	painted := make(chan bool, 10)
	client.OnPaint(func() {}, func() {
		start, ok := client.FrameStart()
		client.FrameShown(start)
		painted <- ok
	})
	lines := sessionMessages(t, func() {
		// Its own ticker prints nothing: logStats runs below, so that the
		// test can wait for its end.
		session := &sessionLog{done: make(chan struct{}), stats: time.Hour}
		session.watch(client)
		var logging sync.WaitGroup
		logging.Go(func() { logStats(client, 50*time.Millisecond) })
		time.Sleep(120 * time.Millisecond) // nothing to print yet
		cliLogf("Connecting")
		if err := client.Connect(); err != nil {
			t.Fatal(err)
		}
		peer := srv.Next(t, 10*time.Second)
		if err := client.SendKeyboard(0x1e, true); err != nil {
			t.Fatal(err)
		}
		time.Sleep(400 * time.Millisecond) // an interval with the key and no frame
		if _, err := peer.TLS.Write(rdptest.Frame(1, 2, 3)); err != nil {
			t.Fatal(err)
		}
		select {
		case asked := <-painted:
			if !asked {
				t.Error("the viewer is not asked when it shows a frame")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the frame was not drawn")
		}
		time.Sleep(120 * time.Millisecond)
		if err := client.Close(); err != nil {
			t.Error(err)
		}
		logging.Wait()
		session.end(nil, "Closed")
	})
	if len(lines) < 4 || lines[0] != "Connecting" {
		t.Fatalf("lines %q, want none before the connection and at least one interval", lines)
	}
	frames, keys := 0, 0
	for _, line := range lines[1 : len(lines)-2] {
		if !strings.HasPrefix(line, "Stats: received ") {
			t.Errorf("line %q, want an interval", line)
		}
		if strings.Contains(line, "; 1 frames") && strings.Contains(line, "shown after ") {
			frames++
		}
		if strings.Contains(line, "; shown none; input after ") {
			keys++
		}
	}
	if frames != 1 || keys != 1 {
		t.Errorf("%d intervals have the frame and %d the key alone, want one each, in %q", frames, keys, lines)
	}
	if n := len(lines); lines[n-2] != "Closed" ||
		!strings.HasPrefix(lines[n-1], "Stats of the session: received ") || !strings.Contains(lines[n-1], "; 1 frames; ") ||
		!strings.Contains(lines[n-1], "; input after ") {
		t.Errorf("the session ends with %q, want its total", lines)
	}
}
