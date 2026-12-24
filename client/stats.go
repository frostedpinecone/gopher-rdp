package main

import (
	"fmt"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// checkStats refuses a -stats interval too short to read or to measure.
func checkStats(every time.Duration) error {
	if every != 0 && every < time.Second {
		return fmt.Errorf("-stats %s: the interval must be at least 1s", every)
	}
	return nil
}

// logStats prints what the client received in each interval until its
// session ends. It is silent while the client has no connection.
func logStats(client *rdp.Client, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	last, began := client.Stats(), time.Now()
	for {
		select {
		case <-client.SessionDone():
			return
		case <-ticker.C:
		}
		now, at := client.Stats(), time.Now()
		if client.State() == rdp.StateConnected {
			since := now.Since(&last)
			cliLogf("Stats: %s", statsLine(&since, at.Sub(began)))
		}
		last, began = now, at
	}
}

// statsLine describes what a session received in some time, or in all if
// that is 0.
func statsLine(s *rdp.Stats, in time.Duration) string {
	b := &s.Received
	rate, frames := "", ""
	if seconds := in.Seconds(); seconds > 0 {
		rate = fmt.Sprintf(" in %.1f s, %s/s", seconds, byteSize(uint64(float64(b.Total())/seconds)))
		frames = fmt.Sprintf(", %.1f/s", float64(s.Drawn.Count())/seconds)
	}
	return fmt.Sprintf("received %s%s (graphics %s, fast path %s, slow path %s, audio %s, other %s); %d frames%s; drawn %s; shown %s; input %s",
		byteSize(b.Total()), rate, byteSize(b.Graphics), byteSize(b.FastPath), byteSize(b.SlowPath),
		byteSize(b.Audio), byteSize(b.Other), s.Drawn.Count(), frames, frameTimes(&s.Drawn), frameTimes(&s.Shown), frameTimes(&s.Input))
}

// frameTimes describes how long frames or input events took.
func frameTimes(t *rdp.FrameTimes) string {
	if t.Count() == 0 {
		return "none"
	}
	return fmt.Sprintf("after %.2f ms, 95%% within %.2f ms", milliseconds(t.Quantile(0.5)), milliseconds(t.Quantile(0.95)))
}

// milliseconds converts a duration.
func milliseconds(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}

// byteSize formats a number of bytes with a decimal unit.
func byteSize(n uint64) string {
	switch {
	case n < 1000:
		return fmt.Sprintf("%d B", n)
	case n < 1000*1000:
		return fmt.Sprintf("%.1f kB", float64(n)/1000)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1000*1000))
	}
}
