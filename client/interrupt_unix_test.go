//go:build unix

package main

import (
	"bufio"
	"errors"
	"net"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
)

// program is the test binary running as gopher-rdp, and what it printed.
type program struct {
	t     *testing.T
	cmd   *exec.Cmd
	mu    sync.Mutex
	lines []string
	ended chan struct{} // closed once it has ended
	err   error         // how it ended, once ended is closed
}

// startProgram runs gopher-rdp with args in an empty folder. It runs in
// a process group of its own, which the test's end kills: the windows of
// several monitors are processes of their own that hold its output open.
func startProgram(t *testing.T, args ...string) *program {
	t.Helper()
	p := &program{t: t, ended: make(chan struct{})}
	p.cmd = exec.CommandContext(t.Context(), os.Args[0], args...)
	p.cmd.Dir = t.TempDir()
	p.cmd.Env = append(os.Environ(), runMainEnv+"=1", "GOPHER_RDP_LOG_FILE=")
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := p.cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(p.ended)
		for in := bufio.NewScanner(out); in.Scan(); {
			p.mu.Lock()
			p.lines = append(p.lines, in.Text())
			p.mu.Unlock()
		}
		p.err = p.cmd.Wait()
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL) // they have ended unless the test failed
		<-p.ended
	})
	return p
}

// output returns what the program has printed.
func (p *program) output() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.lines, "\n")
}

// wait returns the first group of the first match in the program's
// output, waiting for it.
func (p *program) wait(pattern *regexp.Regexp) string {
	p.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if m := pattern.FindStringSubmatch(p.output()); m != nil {
			return m[1]
		}
	}
	p.t.Fatalf("the program printed no %s:\n%s", pattern, p.output())
	return ""
}

// interrupt sends the program SIGINT and returns its exit status and
// everything it printed. A program that goes on for ten seconds fails
// the test.
func (p *program) interrupt() (int, string) {
	p.t.Helper()
	if err := p.cmd.Process.Signal(syscall.SIGINT); err != nil {
		p.t.Fatal(err)
	}
	select {
	case <-p.ended:
		if exit, ok := errors.AsType[*exec.ExitError](p.err); ok {
			return exit.ExitCode(), p.output()
		}
		if p.err != nil {
			p.t.Fatal(p.err)
		}
		return 0, p.output()
	case <-time.After(10 * time.Second):
		p.t.Fatalf("the program went on after SIGINT:\n%s", p.output())
		return 0, ""
	}
}

// freePort returns a loopback port that nothing listens on now.
func freePort(t *testing.T) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// sessionArgs are the arguments for a session on srv that prints its
// statistics.
func sessionArgs(srv *rdptest.Server, more ...string) []string {
	return append([]string{"-host", "127.0.0.1", "-port", strconv.Itoa(srv.Port()), "-user", "alice", "-pass", "x",
		"-auto-reconnect=false", "-heartbeat", "0", "-stats", "1h", "-log", "RDP"}, more...)
}

// checkInterrupted fails unless a program that SIGINT ended closed its
// session: it exits with 0, it prints the disconnect by the signal and
// then the session's statistics, and the client logs that it closed the
// connection, which a program that just ends does not.
func checkInterrupted(t *testing.T, code int, out string) {
	t.Helper()
	lines := strings.Split(out, "\n")
	at := slices.IndexFunc(lines, func(l string) bool { return strings.HasSuffix(l, "] Disconnected (interrupt)") })
	if code != 0 || at < 0 || at+1 >= len(lines) || !strings.Contains(lines[at+1], "] Stats of the session: ") {
		t.Errorf("the program exited with %d, want 0 after the disconnect by the signal and the session's statistics:\n%s", code, out)
	}
	if !strings.Contains(out, "RDP INFO] connection closed") {
		t.Errorf("the client did not log that it closed the connection:\n%s", out)
	}
}

// TestRunInterrupt sends SIGINT to the program during a session in the
// terminal and one in the web viewer, and to a web viewer no page has
// opened yet. Each time it closes the session, says so with the
// statistics of the session, and exits with 0. The web viewer offers no
// Retry for a session the signal ended.
func TestRunInterrupt(t *testing.T) {
	t.Run("terminal", func(t *testing.T) {
		srv := rdptest.Listen(t)
		p := startProgram(t, sessionArgs(srv)...)
		p.wait(regexp.MustCompile(`(\] Connected)`))
		srv.Next(t, 10*time.Second)
		code, out := p.interrupt()
		checkInterrupted(t, code, out)
	})
	t.Run("web", func(t *testing.T) {
		srv := rdptest.Listen(t)
		p := startProgram(t, sessionArgs(srv, "-web", freePort(t))...)
		at := regexp.MustCompile(`Web viewer at (http://\S+)`)
		base, token, _ := strings.Cut(p.wait(at), "/?token=")
		openViewerTab(t, base, token)
		srv.Next(t, 10*time.Second)
		code, out := p.interrupt()
		checkInterrupted(t, code, out)
		if strings.Contains(out, "Press Retry") {
			t.Errorf("the program offered Retry for the session it was ending:\n%s", out)
		}
	})
	t.Run("web without a page", func(t *testing.T) {
		p := startProgram(t, "-host", "127.0.0.1", "-port", "1", "-web", freePort(t), "-stats", "1h")
		p.wait(regexp.MustCompile(`(Web viewer at )`))
		code, out := p.interrupt()
		if code != 0 || !strings.HasSuffix(out, "] Disconnected (interrupt)") {
			t.Errorf("the program exited with %d, want 0 after the disconnect by the signal:\n%s", code, out)
		}
	})
}

// TestSessionLogStop ends a session because the program is ending: the
// line it is given reports the session, and a viewer that then offers
// Retry for it is not announced.
func TestSessionLogStop(t *testing.T) {
	c, err := rdp.NewClient(&rdp.Options{Host: "example.invalid", Username: "test"})
	if err != nil {
		t.Fatal(err)
	}
	s := &sessionLog{done: make(chan struct{})}
	stop := &stopSignal{done: make(chan struct{})}
	if got := stop.line("closed"); got != "closed" {
		t.Errorf("without a signal the line is %q, want the other one", got)
	}
	stop.take(syscall.SIGTERM)
	got := sessionMessages(t, func() {
		s.stop(stop.line("closed")) // no session yet: nothing to report
		s.watch(c)
		s.stop(stop.line("closed"))
		s.waiting()
	})
	if want := []string{"Disconnected (terminated)"}; len(got) != 1 || got[0] != want[0] {
		t.Errorf("lines %q, want %q", got, want)
	}
	select {
	case <-stop.done:
	default:
		t.Error("the signal did not close done")
	}
	select {
	case <-c.SessionDone():
	default:
		t.Error("the stop left the client open")
	}
}
