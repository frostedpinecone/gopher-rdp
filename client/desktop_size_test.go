package main

import (
	"log/slog"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
)

// TestDirectViewerSettings keeps the CLI's settings available for
// Retry while the server changes the desktop on the reader goroutine.
func TestDirectViewerSettings(t *testing.T) {
	srv := rdptest.ListenDesktop(t, 640, 480)
	log := slog.New(slog.DiscardHandler)
	opts := &rdp.Options{
		Host: "127.0.0.1", Port: srv.Port(), Username: "fixture",
		Width: 320, Height: 240, Logger: log, NoDPR: true,
	}
	session := &sessionLog{done: make(chan struct{})}
	client, err := connectClient(opts, log, false, session)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	peer := srv.Next(t, 5*time.Second)
	if err := peer.TLS.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, message := range [][]byte{
		rdptest.DeactivateAll(), rdptest.DesktopDemandActive(800, 600, 32),
		rdptest.Synchronize(), rdptest.Cooperate(), rdptest.FontMap(),
	} {
		if _, err := peer.TLS.Write(message); err != nil {
			t.Fatal(err)
		}
	}
	// The viewer starts with its own settings, including those for Retry.
	saved := *opts
	if saved.Width != 320 || saved.Height != 240 || !saved.NoDPR {
		t.Errorf("saved settings %dx%d, NoDPR %t", saved.Width, saved.Height, saved.NoDPR)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		w, h := client.FramebufferDims()
		if w == 800 && h == 600 {
			return
		}
		if w != 640 || h != 480 {
			t.Fatalf("unexpected desktop %dx%d", w, h)
		}
	}
	t.Fatal("viewer did not get the new size")
}
