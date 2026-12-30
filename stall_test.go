package rdp

import (
	"testing"
	"time"
)

// TestStallLimit checks the wait that makes a connection count as not
// responding, for the default heartbeat and for shorter ones.
func TestStallLimit(t *testing.T) {
	for heartbeat, want := range map[time.Duration]time.Duration{
		10 * time.Second: 2 * time.Second,
		8 * time.Second:  2 * time.Second,
		4 * time.Second:  time.Second,
		time.Second:      250 * time.Millisecond,
	} {
		if got := stallLimit(heartbeat); got != want {
			t.Errorf("stallLimit(%v) = %v, want %v", heartbeat, got, want)
		}
	}
}

// TestStallWatch feeds the watch samples in milliseconds: when each was
// taken, the segments outstanding, the age of the last acknowledgement
// and the wait it must report.
func TestStallWatch(t *testing.T) {
	type sample struct {
		at      int
		unacked uint32
		ackAge  int
		want    int
	}
	cases := []struct {
		name    string
		samples []sample
	}{
		{"an idle client with nothing outstanding", []sample{
			{0, 0, 1000, 0}, {250, 0, 1250, 0}, {5000, 0, 6000, 0},
		}},
		{"a send after a long silence, soon acknowledged", []sample{
			{0, 0, 9000, 0}, {250, 1, 9250, 0}, {500, 0, 20, 0},
		}},
		{"a busy client whose segments are acknowledged", []sample{
			{0, 2, 10, 0}, {250, 1, 30, 30}, {3000, 3, 5, 5}, {9000, 1, 40, 40},
		}},
		{"a loss while the client sends", []sample{
			{0, 1, 10, 0}, {250, 1, 20, 20}, {500, 2, 270, 270}, {2250, 9, 2020, 2020},
		}},
		{"a loss that the first send after a silence meets", []sample{
			{0, 0, 9000, 0}, {250, 1, 9250, 0}, {500, 1, 9500, 250}, {2250, 1, 11250, 2000},
		}},
		{"an answer after a stall, then a new wait", []sample{
			{0, 1, 5000, 0}, {2500, 1, 7500, 2500}, {2750, 1, 15, 15},
			{3000, 0, 265, 0}, {3250, 1, 515, 0}, {3500, 1, 765, 250},
		}},
	}
	start := time.Unix(1000, 0)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var watch stallWatch
			for _, s := range c.samples {
				at := start.Add(time.Duration(s.at) * time.Millisecond)
				got := watch.wait(at, s.unacked, time.Duration(s.ackAge)*time.Millisecond)
				if want := time.Duration(s.want) * time.Millisecond; got != want {
					t.Errorf("at %d ms with %d outstanding: waited %v, want %v", s.at, s.unacked, got, want)
				}
			}
		})
	}
}
