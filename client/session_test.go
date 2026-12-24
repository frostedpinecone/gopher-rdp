package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
)

// sessionMessages captures the ordinary CLI output, including its prefix,
// without enabling the optional protocol logger.
func sessionMessages(t *testing.T, run func()) []string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	saved := os.Stderr
	os.Stderr = f
	defer func() { os.Stderr = saved }()
	run()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	var messages []string
	for line := range strings.Lines(string(data)) {
		_, msg, ok := strings.Cut(line, " [GOPHER-RDP CLI] ")
		if !ok {
			t.Fatalf("unexpected stderr line %q", line)
		}
		messages = append(messages, strings.TrimSuffix(msg, "\n"))
	}
	return messages
}

// TestSessionLog checks both orders of the terminal callback and viewer
// cleanup. A delayed callback must not produce a second message.
func TestSessionLog(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		want  string
	}{
		{"window", nil, "Disconnected by user (window closed)"},
		{"shortcut", display.ErrDisconnectShortcut, "Disconnected by user (Right Ctrl+F4)"},
		{"canceled", display.ErrReconnectCanceled, "Disconnected by user (reconnect canceled)"},
		{"provider", &rdp.MCSDisconnectError{Reason: 1}, "Disconnected by server (provider-initiated, reason=1)"},
		{"user", &rdp.MCSDisconnectError{Reason: 3}, "Disconnected by server (user-requested, reason=3)"},
		{"unknown", &rdp.MCSDisconnectError{Reason: 7}, "Disconnected by server: MCS Disconnect Provider Ultimatum (reason=7)"},
		{"logoff", fmt.Errorf("%w: server error info: 0x00000002 (ERRINFO_RPC_INITIATED_LOGOFF)", rdp.ErrDisconnected),
			"Disconnected by server: server error info: 0x00000002 (ERRINFO_RPC_INITIATED_LOGOFF)"},
		{"exhausted", fmt.Errorf("%w after 4 attempts: %w", rdp.ErrReconnectFailed, io.ErrUnexpectedEOF),
			"Disconnected: reconnect failed after 4 attempts: unexpected EOF"},
		{"transport", io.ErrUnexpectedEOF, "Disconnected: unexpected EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := rdp.NewClient(&rdp.Options{Host: "session.test"})
			if err != nil {
				t.Fatal(err)
			}
			s := &sessionLog{done: make(chan struct{})}
			s.watch(c)
			got := sessionMessages(t, func() {
				notify := c.GetOnDisconnect()
				if tc.cause != nil {
					// Publish the cause before invoking the callback, as
					// the receive loop does on a terminal error.
					if err := c.CloseWithCause(tc.cause); err != nil {
						t.Fatal(err)
					}
				}
				remote := tc.cause != nil && !errors.Is(tc.cause, display.ErrDisconnectShortcut) &&
					!errors.Is(tc.cause, display.ErrReconnectCanceled)
				if remote && tc.name != "provider" {
					notify(tc.cause)
					select {
					case <-s.done:
					default:
						t.Fatal("terminal callback did not wake the CLI")
					}
				}
				if code := s.finishGUI(c, nil, "Disconnected by user (window closed)"); code != 0 {
					t.Fatalf("viewer exited with %d", code)
				}
				if remote && tc.name == "provider" {
					notify(tc.cause)
				}
			})
			if !slices.Equal(got, []string{tc.want}) {
				t.Errorf("CLI messages = %q, want only %q", got, tc.want)
			}
			select {
			case <-c.SessionDone():
			default:
				t.Error("viewer left the session open")
			}
		})
	}
}

// TestSessionRecovery checks that canceling the form logs no disconnect
// and that a temporary outage leaves the final message available.
func TestSessionRecovery(t *testing.T) {
	c, err := rdp.NewClient(&rdp.Options{Host: "session.test"})
	if err != nil {
		t.Fatal(err)
	}
	s := &sessionLog{done: make(chan struct{})}
	s.watch(c)
	got := sessionMessages(t, func() {
		if code := s.finishGUI(nil, nil, "Disconnected by user (window closed)"); code != 0 {
			t.Fatalf("canceled form exited with %d", code)
		}
		c.GetOnReconnecting()()
		c.GetOnReconnectAttempt()(rdp.ReconnectAttempt{Number: 2, Limit: 10, Delay: 1449 * time.Millisecond, Err: io.EOF})
		c.GetOnReconnectAttempt()(rdp.ReconnectAttempt{Number: 11, Delay: 30 * time.Second, Err: io.ErrUnexpectedEOF})
		c.GetOnReconnected()()
		select {
		case <-s.done:
			t.Fatal("recovery ended the session")
		default:
		}
		s.finishGUI(c, nil, "Disconnected by user (window closed)")
	})
	want := []string{
		"Connection lost, reconnecting...",
		"Reconnect attempt 2 of 10 in 1.4s (last error: EOF)",
		"Reconnect attempt 11 in 30s (last error: unexpected EOF)",
		"Reconnected",
		"Disconnected by user (window closed)",
	}
	if !slices.Equal(got, want) {
		t.Errorf("CLI messages = %q, want %q", got, want)
	}
}

// TestSessionExitCode checks which ends of a web viewer's last session
// count as failures.
func TestSessionExitCode(t *testing.T) {
	for _, tt := range []struct {
		name    string
		cause   error // of the session
		failure error // of the connection
		want    int
	}{
		{"page closed", nil, nil, 0},
		{"canceled", display.ErrReconnectCanceled, nil, 0},
		{"logoff", fmt.Errorf("%w: logoff", rdp.ErrDisconnected), nil, 0},
		{"lost", io.ErrUnexpectedEOF, nil, 1},
		{"attempts used up", fmt.Errorf("%w after 3 attempts: %w", rdp.ErrReconnectFailed, rdp.ErrDisconnected), nil, 1},
		{"not connected", nil, io.EOF, 1},
		{"connecting canceled", nil, display.ErrReconnectCanceled, 0},
	} {
		c, err := rdp.NewClient(&rdp.Options{Host: "session.test"})
		if err != nil {
			t.Fatal(err)
		}
		s := &sessionLog{done: make(chan struct{})}
		s.watch(c)
		sessionMessages(t, func() {
			if err := c.CloseWithCause(tt.cause); err != nil {
				t.Fatal(err)
			}
			if tt.failure != nil {
				s.connectFailed(tt.failure)
			}
		})
		if got := s.exitCode(); got != tt.want {
			t.Errorf("%s: exit code %d, want %d", tt.name, got, tt.want)
		}
	}
}

// TestSessionLogRetry cancels a reconnect, retries in vain and then with
// success, and closes the window. The CLI reports each of the three ends
// once and closes the last client.
func TestSessionLogRetry(t *testing.T) {
	var clients [3]*rdp.Client
	for i := range clients {
		c, err := rdp.NewClient(&rdp.Options{Host: "session.test"})
		if err != nil {
			t.Fatal(err)
		}
		clients[i] = c
	}
	s := &sessionLog{done: make(chan struct{})}
	got := sessionMessages(t, func() {
		s.watch(clients[0])
		if err := clients[0].CloseWithCause(display.ErrReconnectCanceled); err != nil {
			t.Fatal(err)
		}
		s.watch(clients[1])
		s.connectFailed(io.ErrUnexpectedEOF)
		s.watch(clients[2])
		s.finishGUI(clients[0], nil, "Disconnected by user (window closed)")
	})
	want := []string{"Disconnected by user (reconnect canceled)", "Connection failed: unexpected EOF", "Disconnected by user (window closed)"}
	if !slices.Equal(got, want) {
		t.Errorf("CLI messages = %q, want %q", got, want)
	}
	select {
	case <-clients[2].SessionDone():
	default:
		t.Error("the CLI left the last session open")
	}
}
