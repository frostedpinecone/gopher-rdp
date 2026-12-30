package rdp

import (
	"context"
	"log/slog"
	"time"
)

// maxStallLimit is how long sent data may wait for the other computer's
// acknowledgement before the connection counts as not responding.
const maxStallLimit = 2 * time.Second

// stallSamples is how often stallLoop looks within one limit.
const stallSamples = 8

// stallLimit returns the wait after which a connection counts as not
// responding: two seconds, or a quarter of a shorter heartbeat timeout,
// so that the state shows before the heartbeat ends the connection.
func stallLimit(heartbeat time.Duration) time.Duration {
	return min(maxStallLimit, heartbeat/4)
}

// stallWatch follows how long sent data has waited for an acknowledgement
// through samples of the kernel's figures.
type stallWatch struct {
	// since is the first sample of the present run of samples with
	// segments outstanding, and zero while nothing is outstanding.
	since time.Time
}

// wait takes a sample at now, the number of unacknowledged segments and
// the time since the last acknowledgement, and returns how long data has
// waited without any acknowledgement. A busy connection always has
// segments outstanding, so the age of the last acknowledgement bounds the
// wait. An idle one has an old acknowledgement, so the time since data
// was first seen outstanding bounds it.
func (w *stallWatch) wait(now time.Time, unacked uint32, ackAge time.Duration) time.Duration {
	if unacked == 0 {
		w.since = time.Time{}
		return 0
	}
	if w.since.IsZero() {
		w.since = now
	}
	return min(now.Sub(w.since), ackAge)
}

// stallLoop tells the OnStall callback when the other computer stops
// acknowledging what the client sends, long before heartbeatLoop gives
// the connection up, and when it answers again. It ends with the
// connection, which then no longer counts as stalled: its loss is the
// disconnect's or the reconnect's to report. Where the system does not
// tell, the loop ends at once.
func (c *Client) stallLoop() {
	c.closeMu.Lock()
	done, conn := c.done, c.conn
	c.closeMu.Unlock()
	if _, _, ok := unacknowledged(conn); !ok {
		return
	}
	limit := stallLimit(c.opts.HeartbeatTimeout)
	if limit <= 0 {
		return // a heartbeat of a few nanoseconds leaves no wait to measure
	}
	ticker := time.NewTicker(max(limit/stallSamples, time.Millisecond))
	defer ticker.Stop()
	defer c.setStalled(false)
	var watch stallWatch
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			unacked, ackAge, ok := unacknowledged(conn)
			if !ok {
				return
			}
			waited := watch.wait(time.Now(), unacked, ackAge)
			if !c.setStalled(waited >= limit) {
				continue
			}
			if waited >= limit {
				c.log.LogAttrs(context.Background(), slog.LevelWarn, "the server stopped acknowledging", slog.Duration("waited", waited))
			} else {
				c.log.LogAttrs(context.Background(), slog.LevelInfo, "the server acknowledges again")
			}
		}
	}
}

// setStalled records whether the connection counts as not responding and
// tells the OnStall callback of a change, which it reports. Only the
// stallLoop of one connection at a time calls it.
func (c *Client) setStalled(stalled bool) bool {
	if c.stalled.Swap(stalled) == stalled {
		return false
	}
	if fn := loadCallback(c, &c.onStall); fn != nil {
		fn(stalled)
	}
	return true
}
