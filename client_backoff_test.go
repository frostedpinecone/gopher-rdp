package rdp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
)

// backoffWindows lists the longest wait before each attempt, from the
// first; attempts past the list wait at most its last value.
var backoffWindows = []time.Duration{
	time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second,
}

// backoffWindow returns the longest wait before an attempt.
func backoffWindow(attempt int) time.Duration {
	return backoffWindows[min(attempt, len(backoffWindows))-1]
}

// TestReconnectDelay checks each attempt's shortest and longest wait,
// up to an attempt far past the largest window.
func TestReconnectDelay(t *testing.T) {
	lowest := func(int64) int64 { return 0 }
	highest := func(n int64) int64 { return n - 1 }
	for _, attempt := range []int{1, 2, 3, 4, 5, 6, 7, 64, 1000} {
		long := backoffWindow(attempt)
		if got := reconnectDelay(attempt, lowest); got != long/2 {
			t.Errorf("attempt %d waits at least %v, want %v", attempt, got, long/2)
		}
		if got := reconnectDelay(attempt, highest); got != long {
			t.Errorf("attempt %d waits at most %v, want %v", attempt, got, long)
		}
	}
}

// TestReconnectAttempts loses a connection whose replacement dials all
// fail, and checks every attempt the client announces against the dial
// that follows it. The unlimited case stops at the twelfth attempt.
func TestReconnectAttempts(t *testing.T) {
	for _, tc := range []struct {
		name            string
		enabled         bool
		limit, attempts int
	}{
		{"finite", true, 3, 3},
		{"unlimited", true, 0, 12},
		{"disabled", false, 3, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var dialed []time.Time
				var dialErrs []error
				c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
					dialed = append(dialed, time.Now())
					dialErrs = append(dialErrs, fmt.Errorf("dial %d: %w", len(dialed), syscall.ECONNREFUSED))
					return nil, dialErrs[len(dialErrs)-1]
				})
				c.opts.AutoReconnect = tc.enabled
				c.opts.MaxReconnectAttempts = tc.limit
				var attempts []ReconnectAttempt
				var announced []time.Time
				c.OnReconnectAttempt(func(a ReconnectAttempt) {
					attempts = append(attempts, a)
					announced = append(announced, time.Now())
					if a.Number == 12 {
						c.Close()
					}
				})
				var reported []error
				c.OnDisconnect(func(err error) { reported = append(reported, err) })
				lost := errors.New("connection lost")
				c.handleDisconnect(lost)
				time.Sleep(time.Hour)
				synctest.Wait()
				if len(attempts) != tc.attempts || len(dialed) != min(tc.attempts, max(tc.limit, 11)) {
					t.Fatalf("announced %d attempts and dialed %d times, want %d attempts", len(attempts), len(dialed), tc.attempts)
				}
				for i, a := range attempts {
					checkAttempt(t, i, a, tc.limit, lost, dialErrs)
					if i < len(dialed) && dialed[i].Sub(announced[i]) != a.Delay {
						t.Errorf("attempt %d dialed %v after its announcement, want %v", a.Number, dialed[i].Sub(announced[i]), a.Delay)
					}
				}
				checkRecoveryEnd(t, reported, tc.enabled, tc.limit, lost, dialErrs)
			})
		})
	}
}

// checkAttempt checks the attempt announced at index i of a recovery
// that started with lost and whose dials failed with dialErrs.
func checkAttempt(t *testing.T, i int, a ReconnectAttempt, limit int, lost error, dialErrs []error) {
	t.Helper()
	cause := lost
	if i > 0 {
		cause = dialErrs[i-1]
	}
	if a.Number != i+1 || a.Limit != limit || !errors.Is(a.Err, cause) {
		t.Errorf("attempt %d announced %+v, want number %d, limit %d and error %v", i+1, a, i+1, limit, cause)
	}
	if long := backoffWindow(i + 1); a.Delay < long/2 || a.Delay > long {
		t.Errorf("attempt %d waits %v, want %v to %v", a.Number, a.Delay, long/2, long)
	}
}

// checkRecoveryEnd checks what the application heard when recovery
// ended: the loss itself when recovery is off, the last dial's failure
// when the attempts ran out, and nothing after Close.
func checkRecoveryEnd(t *testing.T, reported []error, enabled bool, limit int, lost error, dialErrs []error) {
	t.Helper()
	switch {
	case !enabled:
		if len(reported) != 1 || !errors.Is(reported[0], lost) {
			t.Errorf("without recovery reported %v, want only %v", reported, lost)
		}
	case limit == 0:
		if len(reported) != 0 {
			t.Errorf("reported %v after Close", reported)
		}
	default:
		want := fmt.Sprintf("after %d attempts", limit)
		if len(reported) != 1 || !errors.Is(reported[0], ErrReconnectFailed) ||
			!errors.Is(reported[0], dialErrs[len(dialErrs)-1]) || !strings.Contains(reported[0].Error(), want) {
			t.Errorf("exhausted recovery reported %v, want %v with the last dial's error, %s", reported, ErrReconnectFailed, want)
		}
	}
}

// TestReconnectAttemptsReset recovers after one failed attempt, loses
// the replacement, and checks that the next recovery starts again at
// its first attempt with the shortest wait.
func TestReconnectAttemptsReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		replacement, peer := net.Pipe()
		defer peer.Close()
		refused := fmt.Errorf("dial 1: %w", syscall.ECONNREFUSED)
		dials := 0
		c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
			dials++
			if dials == 2 {
				return replacement, nil
			}
			return nil, refused
		})
		defer c.Close()
		c.opts.Clipboard = false
		c.opts.HeartbeatTimeout = 0
		c.opts.MaxReconnectAttempts = 3
		var attempts []ReconnectAttempt
		c.OnReconnectAttempt(func(a ReconnectAttempt) { attempts = append(attempts, a) })
		recovered := 0
		c.OnReconnected(func() { recovered++ })
		c.OnDisconnect(func(error) {})
		c.handleDisconnect(io.EOF)
		server := rdptest.Handshake(t, peer)
		if _, err := server.Write(fontMapPDU.data); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if recovered != 1 || len(attempts) != 2 || c.State() != StateConnected {
			t.Fatalf("first recovery: %d recoveries after %d attempts, state %v", recovered, len(attempts), c.State())
		}
		peer.Close()
		synctest.Wait()
		if len(attempts) != 3 {
			t.Fatalf("second loss announced %d attempts in all, want 3", len(attempts))
		}
		if a := attempts[2]; a.Number != 1 || a.Limit != 3 || a.Delay > time.Second || errors.Is(a.Err, refused) {
			t.Errorf("second recovery started with %+v, want attempt 1 of 3 within a second after the new loss", a)
		}
	})
}
