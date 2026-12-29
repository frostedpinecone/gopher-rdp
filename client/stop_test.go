package main

import (
	"bytes"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
)

// TestDirectSetupStop keeps the peer open after reading the connection
// request. Both direct modes must shut down before the peer replies.
func TestDirectSetupStop(t *testing.T) {
	for _, sig := range []os.Signal{syscall.SIGINT, syscall.SIGTERM} {
		for _, mode := range []string{"terminal", "desktop"} {
			t.Run(mode+"/"+sig.String(), func(t *testing.T) {
				checkSetupExit(t, mode, sig)
			})
		}
	}
}

// TestSetupFailure lets the peer end the connection. A signal received
// after the failure, while Connect is cleaning up, must not hide it.
func TestSetupFailure(t *testing.T) {
	t.Run("alone", func(t *testing.T) { checkSetupExit(t, "failed", nil) })
	t.Run("late signal", func(t *testing.T) { checkSetupExit(t, "failed", syscall.SIGINT) })
}

// checkSetupExit reads the first X.224 request and then either closes
// the peer or interrupts setup. It captures the actual CLI messages.
func checkSetupExit(t *testing.T, mode string, sig os.Signal) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	tcp, ok := ln.(*net.TCPListener)
	if !ok {
		t.Fatalf("listener %T, want TCP", ln)
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("address %T, want TCP", ln.Addr())
	}
	deadline := time.Now().Add(5 * time.Second)
	if err := tcp.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	stop := &stopSignal{done: make(chan struct{})}
	log := slog.New(slog.DiscardHandler)
	if mode == "failed" && sig != nil {
		log = stopLogger(stop, sig, "connection closed")
	}
	opts := &rdp.Options{Host: "127.0.0.1", Port: addr.Port, Username: "fixture", Logger: log}
	f := &cliFlags{stats: time.Hour}
	f.gui.set = mode == "desktop"
	code := -1
	lines := sessionMessages(t, func() {
		result := make(chan int, 1)
		go func() { result <- runSession(f, opts, nil, log, false, stop) }()
		peer, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Close()
		if err := peer.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		if req, err := rdptest.ReadTPKT(peer); err != nil || len(req) < 2 || req[1] != 0xe0 {
			t.Fatalf("no connection request, length %d, error %v", len(req), err)
		}
		if mode == "failed" {
			_ = peer.Close()
		} else {
			stop.take(sig)
		}
		select {
		case code = <-result:
		case <-time.After(time.Second):
			_ = peer.Close()
			select {
			case code = <-result:
				t.Error("setup waited for the peer after the signal")
			case <-time.After(5 * time.Second):
				t.Fatal("setup still waiting after the peer closed")
			}
		}
	})
	if mode == "failed" {
		if code != 1 || len(lines) != 2 || !strings.HasPrefix(lines[1], "Connection failed: ") || stop.got.Load() != sig {
			t.Errorf("failure with %v returned %d and %q", stop.got.Load(), code, lines)
		}
		return
	}
	checkStopReport(t, code, lines, sig)
}

// checkStopReport requires exactly one reason and the final total.
func checkStopReport(t *testing.T, code int, lines []string, sig os.Signal) {
	t.Helper()
	want := fmt.Sprintf("Disconnected (%s)", sig)
	if code != 0 || len(lines) < 2 || lines[len(lines)-2] != want || !strings.HasPrefix(lines[len(lines)-1], "Stats of the session: ") {
		t.Errorf("exit %d, lines %q, want exit 0 with %q and totals", code, lines, want)
		return
	}
	for _, line := range lines[:len(lines)-2] {
		if !strings.HasPrefix(line, "Connecting to ") && line != "Connected" {
			t.Errorf("unexpected line before the stop report %q", line)
		}
	}
}

// stopLog takes a signal once at a particular point in Connect.
type stopLog struct {
	once   sync.Once
	match  []byte
	signal func()
}

// Write notices one setup message from the protocol logger.
func (l *stopLog) Write(p []byte) (int, error) {
	if bytes.Contains(p, l.match) {
		l.once.Do(l.signal)
	}
	return len(p), nil
}

// stopLogger injects a signal without signaling the test process.
func stopLogger(stop *stopSignal, sig os.Signal, event string) *slog.Logger {
	w := &stopLog{match: []byte(fmt.Sprintf(`"msg":%q`, event)), signal: func() { stop.take(sig) }}
	return slog.New(slog.NewJSONHandler(w, nil))
}

// TestDirectSetupHandoff stops before connection, at the start of
// dialing or just as setup finishes and the terminal takes over.
func TestDirectSetupHandoff(t *testing.T) {
	for _, sig := range []os.Signal{syscall.SIGINT, syscall.SIGTERM} {
		for _, event := range []string{"pending", "connecting", "connection established"} {
			t.Run(event+"/"+sig.String(), func(t *testing.T) {
				srv := rdptest.Listen(t)
				stop := &stopSignal{done: make(chan struct{})}
				if event == "pending" {
					stop.take(sig)
				}
				log := stopLogger(stop, sig, event)
				opts := &rdp.Options{Host: "127.0.0.1", Port: srv.Port(), Username: "fixture", Logger: log}
				f := &cliFlags{stats: time.Hour}
				code := -1
				lines := sessionMessages(t, func() {
					code = runSession(f, opts, nil, log, false, stop)
				})
				checkStopReport(t, code, lines, sig)
				switch event {
				case "pending":
					if !srv.Quiet(50 * time.Millisecond) {
						t.Error("attempted a connection with a stop already pending")
					}
				case "connection established":
					srv.Next(t, 5*time.Second)
				}
			})
		}
	}
}
