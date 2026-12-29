package rdp

import (
	"math"
	"math/bits"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/dvc"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
)

// Stats counts what a client received since [NewClient], through every
// reconnect. Subtract an earlier one with Since for the time between them.
type Stats struct {
	// Received is counted from the end of the sign-in.
	Received ReceivedBytes
	// Drawn times each frame from the arrival of its first packet until
	// the callbacks have returned. A frame is one of the graphics
	// pipeline, or without it an update that draws.
	Drawn FrameTimes
	// Shown times each frame until the viewer put it on the screen. It
	// stays empty unless [Client.TimeShownFrames] is on and the viewer
	// calls [Client.FrameShown].
	Shown FrameTimes
	// Input times each input event, such as a key or a move of the
	// mouse, from the call that sends it until the client has written
	// it to the connection. An event waits while another message is
	// written, such as a file's data from a redirected drive.
	Input FrameTimes
}

// ReceivedBytes counts the bytes of the server's packets by what they
// carried, with the packet headers and without TLS.
type ReceivedBytes struct {
	Graphics uint64 // the graphics pipeline
	FastPath uint64 // drawing and pointers outside it
	SlowPath uint64 // the same in the older format, and session control
	Audio    uint64 // sound from the server
	Other    uint64 // the clipboard, devices and other channels
}

// Total returns the bytes of all packets.
func (b *ReceivedBytes) Total() uint64 {
	return b.Graphics + b.FastPath + b.SlowPath + b.Audio + b.Other
}

// Since returns what was counted after an earlier Stats of the same client.
func (s *Stats) Since(earlier *Stats) Stats {
	d := *s
	d.Received.Graphics -= earlier.Received.Graphics
	d.Received.FastPath -= earlier.Received.FastPath
	d.Received.SlowPath -= earlier.Received.SlowPath
	d.Received.Audio -= earlier.Received.Audio
	d.Received.Other -= earlier.Received.Other
	for i := range timeBuckets {
		d.Drawn.counts[i] -= earlier.Drawn.counts[i]
		d.Shown.counts[i] -= earlier.Shown.counts[i]
		d.Input.counts[i] -= earlier.Input.counts[i]
	}
	return d
}

// Each doubling of a duration has timeSteps buckets, so that a bucket is at
// most a sixteenth of its duration wide. The last one ends at 67 seconds
// and also takes what is longer.
const (
	timeSteps   = 16
	timeBuckets = 23 * timeSteps
)

// FrameTimes is a histogram of frame times. The times it returns are within
// 1/32 of the measured ones.
type FrameTimes struct {
	counts [timeBuckets]uint32
}

// Count returns the number of frames.
func (t *FrameTimes) Count() int {
	n := 0
	for _, c := range t.counts {
		n += int(c)
	}
	return n
}

// Quantile returns the time that the fraction q of the frames did not
// exceed, such as the median for 0.5, or 0 without frames.
func (t *FrameTimes) Quantile(q float64) time.Duration {
	n := t.Count()
	if n == 0 {
		return 0
	}
	rank := min(max(int(math.Ceil(q*float64(n))), 1), n)
	for i, c := range t.counts {
		if rank -= int(c); rank <= 0 {
			return bucketTime(i)
		}
	}
	return 0
}

// timeBucket returns the bucket of a duration.
func timeBucket(d time.Duration) int {
	us := uint(min(max(d.Microseconds(), 0), math.MaxInt32))
	if us < timeSteps {
		return int(us)
	}
	shift := bits.Len(us) - bits.Len(timeSteps)
	return min(shift*timeSteps+int(us>>shift), timeBuckets-1)
}

// bucketTime returns the middle of a bucket.
func bucketTime(i int) time.Duration {
	if i < timeSteps {
		return time.Duration(i) * time.Microsecond
	}
	shift := i/timeSteps - 1
	low := (timeSteps + i%timeSteps) << shift
	return time.Duration(low)*time.Microsecond + time.Microsecond<<shift/2
}

// frameCounter collects FrameTimes from several goroutines.
type frameCounter struct {
	counts [timeBuckets]atomic.Uint32
}

// add counts a frame that began at start.
func (t *frameCounter) add(start time.Time) {
	t.counts[timeBucket(time.Since(start))].Add(1)
}

// load returns the frames counted so far.
func (t *frameCounter) load() FrameTimes {
	var f FrameTimes
	for i := range t.counts {
		f.counts[i] = t.counts[i].Load()
	}
	return f
}

// sessionStats collects a client's Stats. Only the goroutine that reads the
// server's packets uses the fields that are not atomic.
type sessionStats struct {
	graphics, fastPath, slowPath, audio, other atomic.Uint64

	drawn, shown, input frameCounter
	timeShown           atomic.Bool

	size    int       // bytes of the last packet, until they are counted
	arrived time.Time // when the last packet did

	pipeline, updates frameClock  // of the graphics pipeline and the fast path
	clock             *frameClock // of what is being drawn, nil for one packet
	drew              bool        // the open paint has changed the picture
	start             time.Time   // when the first packet of the open paint arrived
}

// frameClock remembers when the first packets of a frame that is not
// complete, and of the message being received, arrived.
type frameClock struct {
	frame, message time.Time
}

// firstTime returns the first time that is set, if any.
func firstTime(times ...time.Time) time.Time {
	for _, t := range times {
		if !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}

// count adds the last packet's bytes to what it carried, once.
func (s *sessionStats) count(to *atomic.Uint64) {
	to.Add(uint64(max(s.size, 0)))
	s.size = 0
}

// readPacket records a packet's size and arrival. Only packets read
// before the attempt ends reach a handler and refresh the heartbeat.
// Slow-path packets count as such unless a handler says what they carried.
func (c *Client) readPacket(done <-chan struct{}) (tpkt.PacketType, byte, []byte, error) {
	s := &c.stats
	s.count(&s.slowPath)
	kind, action, data, err := c.tpktConn.ReadPacket()
	if err != nil {
		c.closeMu.Lock()
		if c.ackErr != nil {
			err = c.ackErr
		}
		c.closeMu.Unlock()
		return kind, action, data, err
	}
	s.arrived, s.size = c.tpktConn.LastPacket()
	if kind == tpkt.PacketFastPath {
		s.count(&s.fastPath)
	}
	select {
	case <-done:
		return kind, action, nil, net.ErrClosed
	default:
	}
	c.lastReceived.Store(time.Now().UnixNano())
	return kind, action, data, nil
}

// countDynamic counts the last packet for the dynamic channel that it was
// for, once that channel's handler has returned. In the graphics pipeline
// it also starts the clock of a message or frame that is not complete.
func (c *Client) countDynamic(ch *dvc.DynChannel) {
	s := &c.stats
	switch {
	case ch == nil:
		return
	case strings.HasPrefix(ch.Name, "AUDIO_PLAYBACK"):
		s.count(&s.audio)
		return
	case ch.Name != egfx.ChannelName:
		return
	}
	s.count(&s.graphics)
	clock := &s.pipeline
	began := firstTime(clock.message, s.arrived)
	if ch.Partial() {
		clock.message = began
		return
	}
	clock.message = time.Time{}
	gfx := loadHandler(c, &c.egfxHandler)
	if gfx == nil || !gfx.InFrame() {
		clock.frame = time.Time{}
	} else if clock.frame.IsZero() {
		clock.frame = began
	}
}

// countFragments starts the clock of a fast-path update whose last fragment
// has yet to come, after the packet's updates were drawn.
func (c *Client) countFragments() {
	s := &c.stats
	if len(c.fragBuf) == 0 {
		s.updates.frame = time.Time{}
	} else if s.updates.frame.IsZero() {
		s.updates.frame = s.arrived
	}
	s.clock = nil
}

// beginFrame notes when the paint that begins had its first packet.
func (s *sessionStats) beginFrame() {
	s.drew = false
	s.start = s.arrived
	if s.clock != nil {
		s.start = firstTime(s.clock.frame, s.clock.message, s.arrived)
	}
}

// endFrame counts a paint that drew, once the callbacks have returned. The
// fast path's clock runs on after one that did not: a pointer can change
// between the fragments of a drawing.
func (s *sessionStats) endFrame() {
	if s.clock != nil && (s.drew || s.clock != &s.updates) {
		s.clock.frame = time.Time{}
	}
	if s.drew && !s.start.IsZero() {
		s.drawn.add(s.start)
	}
	s.drew = false
}

// Stats returns what the client has received so far. It may be called at
// any time, also after the session.
func (c *Client) Stats() Stats {
	s := &c.stats
	return Stats{
		Received: ReceivedBytes{
			Graphics: s.graphics.Load(),
			FastPath: s.fastPath.Load(),
			SlowPath: s.slowPath.Load(),
			Audio:    s.audio.Load(),
			Other:    s.other.Load(),
		},
		Drawn: s.drawn.load(),
		Shown: s.shown.load(),
		Input: s.input.load(),
	}
}

// TimeShownFrames asks the viewer, through FrameStart, to report when it
// shows each frame. The web viewer's page then answers every frame.
func (c *Client) TimeShownFrames(on bool) {
	c.stats.timeShown.Store(on)
}

// FrameStart returns when the first packet of the frame that was just drawn
// arrived, for FrameShown. It reports false if nothing was drawn or nobody
// asked for the times. Call it only in the OnEndPaint callback.
func (c *Client) FrameStart() (time.Time, bool) {
	s := &c.stats
	return s.start, s.drew && !s.start.IsZero() && s.timeShown.Load()
}

// FrameShown counts a frame that is now on the screen in Stats.Shown. start
// is what FrameStart returned for it. A start in the future is ignored.
func (c *Client) FrameShown(start time.Time) {
	if time.Since(start) >= 0 {
		c.stats.shown.add(start)
	}
}
