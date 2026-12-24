//go:build gui && unix

package main

import (
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
)

// waitViewerWindow waits until the program has a viewer window on the
// display; the windows of several monitors belong to other processes, so
// multi asks for any viewer window. xdotool's search can fail while a
// window appears, so it is repeated.
func waitViewerWindow(t *testing.T, p *program, multi bool) {
	t.Helper()
	args := []string{"search", "--all", "--pid", strconv.Itoa(p.cmd.Process.Pid), "--class", "^gopher-rdp$"}
	if multi {
		args = []string{"search", "--class", "^gopher-rdp$"}
	}
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		out, err := exec.CommandContext(t.Context(), "xdotool", args...).Output()
		if err == nil && len(strings.Fields(string(out))) > 0 {
			return
		}
	}
	t.Fatalf("the viewer opened no window:\n%s", p.output())
}

// TestRunInterruptWindow sends SIGINT to the program while the desktop
// viewer shows a session in one window, a session in two windows, and
// the connection form. It closes the session, says so with the
// statistics of the session, and exits with 0; the form, which has no
// session, ends without a line. It runs only through
// scripts/gui-window-test.sh, which provides a private Xvfb display.
func TestRunInterruptWindow(t *testing.T) {
	if os.Getenv("GOPHER_RDP_WINDOW_TEST") != "1" {
		t.Skip("opens windows: run scripts/gui-window-test.sh")
	}
	for name, more := range map[string][]string{
		"one window":  {"-gui", "320x240", "-no-dpr", "-no-clipboard"},
		"two windows": {"-gui", "320x240", "-no-dpr", "-no-clipboard", "-display", "2"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := rdptest.Listen(t)
			p := startProgram(t, sessionArgs(srv, more...)...)
			p.wait(regexp.MustCompile(`(\] Connected)`))
			srv.Next(t, 10*time.Second)
			waitViewerWindow(t, p, name == "two windows")
			code, out := p.interrupt()
			checkInterrupted(t, code, out)
		})
	}
	t.Run("form", func(t *testing.T) {
		p := startProgram(t, "-gui", "320x240", "-no-dpr")
		waitViewerWindow(t, p, false)
		if code, out := p.interrupt(); code != 0 || strings.Contains(out, "Disconnected") {
			t.Errorf("the program exited with %d, want 0 and no session's end:\n%s", code, out)
		}
	})
}
