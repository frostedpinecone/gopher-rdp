// Package krdptest starts a private KWin desktop and KRDP in a local
// Docker image for live input tests. A Qt window reports the buttons
// the application receives. Dolphin reports the folder it shows and
// Firefox the page.
package krdptest

import (
	"context"
	"crypto/rand"
	_ "embed"
	"errors"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// session starts the compositor, event window and server inside Docker.
//
//go:embed session.sh
var session string

// Server is the disposable desktop published on 127.0.0.1.
type Server struct {
	t        *testing.T
	id       string
	Port     int
	Password string
}

// Start runs the "buttons", "dolphin" or "firefox" window. It skips the
// test unless GOPHER_RDP_KRDP_IMAGE names a local KDE image. Each test
// gets a fresh container, port and password.
func Start(t *testing.T, window string) *Server {
	t.Helper()
	image := os.Getenv("GOPHER_RDP_KRDP_IMAGE")
	if image == "" {
		t.Skip("set GOPHER_RDP_KRDP_IMAGE to a local KDE image for the KRDP button tests")
	}
	s := &Server{t: t, Password: rand.Text()}
	// Docker counts threads: the Firefox guest reached 405 and the
	// Dolphin guest 227.
	tasks := "256"
	if window == "firefox" {
		tasks = "1024"
	}
	s.id = s.docker("run", "--detach", "--pull=never", "--read-only",
		"--device=/dev/dri/renderD128:/dev/dri/renderD128:rw",
		"--cpus=2", "--memory=2g", "--memory-swap=2g", "--pids-limit="+tasks,
		"--cap-drop=ALL", "--security-opt=no-new-privileges", "--tmpfs=/tmp:rw,nosuid,nodev,size=256m,mode=1777",
		"--tmpfs=/run/openers:rw,nosuid,nodev,exec,size=64k,mode=1777",
		"--env=RDP_PASSWORD", "--publish=127.0.0.1::3389", "--entrypoint=timeout", "--", s.localImage(image),
		"120s", "dbus-run-session", "bash", "-c", session, "session.sh", window)
	t.Cleanup(s.remove)
	host, port, err := net.SplitHostPort(s.docker("port", s.id, "3389/tcp"))
	if err != nil || host != "127.0.0.1" {
		t.Fatalf("KRDP port on loopback: host %q, error %v", host, err)
	}
	s.Port, err = strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	s.waitFor("ready", 30*time.Second)
	return s
}

// localImage resolves an exact local tag before giving the image GPU access.
func (s *Server) localImage(tag string) string {
	s.t.Helper()
	images := s.docker("image", "ls", "--no-trunc", "--format={{.Repository}}:{{.Tag}} {{.ID}}")
	for line := range strings.SplitSeq(images, "\n") {
		if name, id, ok := strings.Cut(line, " "); ok && name == tag && strings.HasPrefix(id, "sha256:") {
			return id
		}
	}
	s.t.Fatalf("no local KDE image tagged %q", tag)
	return ""
}

// remove runs after the test context is cancelled. Give cleanup its own
// deadline even when collecting diagnostics fails.
func (s *Server) remove() {
	// Each guest opener stub ran once as a control before the desktop started.
	check, stop := context.WithTimeout(context.Background(), 5*time.Second)
	calls, err := s.command(check, "exec", s.id, "cat", "/tmp/home/opener.log").Output()
	stop()
	if err != nil || string(calls) != "called\ncalled\ncalled\n" {
		s.t.Errorf("guest opener check: %v, expected just the three control calls", err)
	}
	if s.t.Failed() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		out, _ := s.command(ctx, "logs", "--tail", "20", s.id).CombinedOutput()
		cancel()
		s.t.Log(strings.ReplaceAll(string(out), s.Password, "[redacted]"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.command(ctx, "rm", "--force", "--volumes", s.id).Run(); err != nil {
		s.t.Errorf("removing KRDP container %s: %v", s.id, err)
	}
}

// command keeps the temporary password out of the Docker command line.
func (s *Server) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", args...)
	if args[0] == "run" {
		cmd.Env = append(os.Environ(), "RDP_PASSWORD="+s.Password)
	}
	return cmd
}

// docker returns standard output only. Diagnostics from the desktop go
// to standard error, separate from the button log.
func (s *Server) docker(args ...string) string {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), 15*time.Second)
	defer cancel()
	out, err := s.command(ctx, args...).Output()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		s.t.Fatalf("docker %s: %v: %s", args[0], err, strings.ReplaceAll(string(exit.Stderr), s.Password, "[redacted]"))
	}
	if err != nil {
		s.t.Fatalf("docker %s: %v", args[0], err)
	}
	return strings.TrimSpace(string(out))
}

// waitFor reads the container's output until the requested line arrives.
func (s *Server) waitFor(line string, limit time.Duration) string {
	s.t.Helper()
	deadline := time.Now().Add(limit)
	for {
		log := s.docker("logs", s.id)
		if slices.Contains(strings.Split(log, "\n"), line) {
			return log
		}
		if time.Now().After(deadline) || s.docker("inspect", "--format={{.State.Status}}", s.id) != "running" {
			s.t.Fatalf("KRDP did not report %q, got %q", line, log)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// CheckDolphinHistory waits for Dolphin to go up from a child folder,
// then verifies that the viewer can return to the child and go forward
// to the parent again.
func (s *Server) CheckDolphinHistory(back, forward func()) {
	s.t.Helper()
	s.waitFor("Dolphin ready in parent", 10*time.Second)
	back()
	s.waitFor("Dolphin Back to child", 5*time.Second)
	forward()
	s.waitFor("Dolphin Forward to parent", 5*time.Second)
	s.t.Log("Dolphin went back to the child folder and forward to its parent")
}

// CheckFirefoxHistory waits for Firefox to paint the first page. The
// link callback opens the second page with a left click, which gives
// the first one the user interaction that Back requires. Then the
// viewer must return to the first page and go forward to the second.
func (s *Server) CheckFirefoxHistory(link, back, forward func()) {
	s.t.Helper()
	s.waitFor("Firefox ready on first", 30*time.Second)
	link()
	s.waitFor("Firefox opened second", 10*time.Second)
	back()
	s.waitFor("Firefox Back to first", 5*time.Second)
	forward()
	s.waitFor("Firefox Forward to second", 5*time.Second)
	s.t.Log("Firefox went back to the first page and forward to the second")
}

// BridgeAddress returns the container's own address on Docker's bridge.
// A connection to it has no proxy in between, unlike one to Port, so it
// loses its packets after Disconnect.
func (s *Server) BridgeAddress() string {
	s.t.Helper()
	address := s.docker("inspect", "--format={{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", s.id)
	if net.ParseIP(address) == nil {
		s.t.Fatalf("the container's bridge address is %q", address)
	}
	return address
}

// Disconnect takes the container off Docker's bridge, as a network that
// went away does: packets for BridgeAddress get no answer from then on.
func (s *Server) Disconnect() {
	s.t.Helper()
	s.docker("network", "disconnect", "bridge", s.id)
}

// Events returns how often the Qt window has reported an event so far,
// such as "button press Left".
func (s *Server) Events(event string) int {
	s.t.Helper()
	count := 0
	for line := range strings.SplitSeq(s.docker("logs", s.id), "\n") {
		if line == "qml: "+event {
			count++
		}
	}
	return count
}

// WaitPointer waits for the Wayland window to see the pointer at (200, 150)
// before the viewer presses a button.
func (s *Server) WaitPointer() {
	s.t.Helper()
	s.waitFor("qml: target", 5*time.Second)
}

// ExpectButtons checks the two side buttons and any extra events between
// distinct control clicks, so a dropped connection or an unfocused window
// fails too.
func (s *Server) ExpectButtons(extra ...string) {
	s.t.Helper()
	log := s.waitFor("qml: button release Right", 5*time.Second)
	var buttons []string
	for line := range strings.SplitSeq(log, "\n") {
		if button, ok := strings.CutPrefix(line, "qml: button "); ok {
			buttons = append(buttons, button)
		}
	}
	got := strings.Join(buttons, ", ")
	want := "press Left, release Left, press Back, release Back, press Forward, release Forward, "
	if len(extra) > 0 {
		want += strings.Join(extra, ", ") + ", "
	}
	want += "press Right, release Right"
	if got != want {
		s.t.Fatalf("Qt received %q, want %q", got, want)
	}
	s.t.Logf("Qt received %s", got)
}
