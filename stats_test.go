package rdp

import (
	"encoding/binary"
	"io"
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/dvc"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
	"github.com/frostedpinecone/gopher-rdp/protocol/fastpath"
	"github.com/frostedpinecone/gopher-rdp/protocol/mcs"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
)

// about reports whether a histogram's time is as close to the measured one
// as FrameTimes promises.
func about(got, want time.Duration) bool {
	return (got - want).Abs() <= want/32+time.Microsecond
}

// TestFrameTimes checks single times over the whole range, the longest
// bucket, and the ranks of a known set.
func TestFrameTimes(t *testing.T) {
	for want := time.Microsecond; want < time.Minute; want = want*21/20 + time.Microsecond {
		var f FrameTimes
		f.counts[timeBucket(want)]++
		if got := f.Quantile(0.5); !about(got, want) {
			t.Fatalf("%v came back as %v", want, got)
		}
	}
	if got := timeBucket(time.Hour); got != timeBuckets-1 {
		t.Errorf("an hour is in bucket %d, want the last, %d", got, timeBuckets-1)
	}
	if got := timeBucket(-time.Second); got != 0 {
		t.Errorf("a negative time is in bucket %d, want 0", got)
	}

	var f FrameTimes
	if f.Count() != 0 || f.Quantile(0.5) != 0 {
		t.Errorf("no frames count %d with a median of %v", f.Count(), f.Quantile(0.5))
	}
	for i := range 100 {
		f.counts[timeBucket(time.Duration(i+1)*time.Millisecond)]++
	}
	for q, want := range map[float64]int{0: 1, 0.5: 50, 0.95: 95, 1: 100} {
		if got := f.Quantile(q); !about(got, time.Duration(want)*time.Millisecond) {
			t.Errorf("quantile %v of 1 to 100 ms is %v, want %d ms", q, got, want)
		}
	}
	if f.Count() != 100 {
		t.Errorf("%d frames, want 100", f.Count())
	}
}

// statsChannels are the channel IDs of the packets that statsClient takes.
const (
	statsIO        = 1003
	statsClipboard = 1004
	statsDynamic   = 1005

	statsGraphics = 7 // dynamic channels
	statsAudio    = 8
	statsEcho     = 9
)

// indication frames data that the server sends on a channel.
func indication(channel uint16, data []byte) []byte {
	pdu := mcs.EncodeSendDataRequest(1007, channel, data)
	pdu[0] = mcs.DomainMCSPDUSendDataIndication
	return rdptest.DataTPDU(pdu)
}

// dynamic frames a PDU of the dynamic channels: a command, a channel ID and
// the rest, which starts with a length of one byte in CmdDataFirst.
func dynamic(cmd, id byte, rest []byte) []byte {
	message := string(append([]byte{cmd << 4, id}, rest...))
	return indication(statsDynamic, channelChunk(uint32(len(message)), chunkFirst|chunkLast, message))
}

// gfxPDU encodes a graphics pipeline command.
func gfxPDU(cmd uint16, fields ...any) []byte {
	b := binary.LittleEndian.AppendUint16(nil, cmd)
	b = append(b, make([]byte, 6)...)
	for _, f := range fields {
		b, _ = binary.Append(b, binary.LittleEndian, f)
	}
	binary.LittleEndian.PutUint32(b[4:], uint32(len(b)))
	return b
}

// gfxMessage wraps commands as one uncompressed ZGFX segment.
func gfxMessage(commands ...[]byte) []byte {
	return slices.Concat([]byte{0xE0, 0x04}, slices.Concat(commands...))
}

// The commands of a frame that fills a part of the desktop.
var (
	gfxStart = gfxPDU(egfx.CmdStartFrame, uint32(0), uint32(1))
	gfxFill  = gfxPDU(egfx.CmdSolidFill, uint16(1), uint32(0xFF0000FF), uint16(1), uint16(0), uint16(0), uint16(8), uint16(8))
	gfxEnd   = gfxPDU(egfx.CmdEndFrame, uint32(1))
	gfxSetup = gfxMessage(
		gfxPDU(egfx.CmdCreateSurface, uint16(1), uint16(16), uint16(16), byte(0x20)),
		gfxPDU(egfx.CmdMapSurfaceToOutput, uint16(1), uint16(0), uint32(0), uint32(0)))
)

// fastPathPDU frames updates, which must be short, as a fast-path packet.
func fastPathPDU(updates []byte) []byte {
	n := len(updates) + 3
	return append([]byte{0, 0x80 | byte(n>>8), byte(n)}, updates...)
}

// arrival is a packet and when it arrives after the one before it.
type arrival struct {
	after  time.Duration
	packet []byte
}

// timedConn hands out each packet at its time and discards what is sent.
type timedConn struct {
	net.Conn
	packets chan arrival
	rest    []byte
}

// Read waits for the next packet once the last one was read.
func (c *timedConn) Read(p []byte) (int, error) {
	if len(c.rest) == 0 {
		next, ok := <-c.packets
		if !ok {
			return 0, io.EOF
		}
		time.Sleep(next.after)
		c.rest = next.packet
	}
	n := copy(p, c.rest)
	c.rest = c.rest[n:]
	return n, nil
}

// Write discards the client's answers.
func (c *timedConn) Write(p []byte) (int, error) { return len(p), nil }

// statsClient returns a client on conn whose static channels are open.
func statsClient(t *testing.T, conn net.Conn) *Client {
	t.Helper()
	c, err := NewClient(&Options{Host: "example.invalid", GFX: true, AudioOut: &AudioConfig{}})
	if err != nil {
		t.Fatal(err)
	}
	c.tpktConn = tpkt.NewConn(conn, discardLogger)
	c.framebuf = NewFramebuffer(16, 16)
	c.setupChannels()
	c.ioChannelID, c.userChannelID = statsIO, 1007
	c.channelMap = map[uint16]string{statsClipboard: "cliprdr", statsDynamic: "drdynvc"}
	return c
}

// openChannels are the server's packets that open the dynamic channels.
func openChannels() [][]byte {
	return [][]byte{
		dynamic(dvc.CmdCreate, statsGraphics, []byte(egfx.ChannelName+"\x00")),
		dynamic(dvc.CmdCreate, statsAudio, []byte("AUDIO_PLAYBACK_DVC\x00")),
		dynamic(dvc.CmdCreate, statsEcho, []byte("ECHO\x00")),
	}
}

// TestStatsReceived counts every byte of a session's packets once, by what
// they carried.
func TestStatsReceived(t *testing.T) {
	conn := &packetCapture{}
	c := statsClient(t, conn)
	draw := rdptest.BitmapPayload(0, 0, []byte{1, 2, 3, 4})
	paths := []struct {
		name    string
		got     func(*ReceivedBytes) uint64
		packets [][]byte
	}{
		{"other", func(b *ReceivedBytes) uint64 { return b.Other }, append(openChannels(),
			indication(statsClipboard, channelChunk(2, chunkFirst|chunkLast, "hi")),
			indication(1099, []byte("unmapped")),
			dynamic(dvc.CmdData, statsEcho, []byte("ping")),
			dynamic(dvc.CmdData, 77, []byte("unknown channel")))},
		{"graphics", func(b *ReceivedBytes) uint64 { return b.Graphics }, [][]byte{
			dynamic(dvc.CmdData, statsGraphics, gfxSetup),
			dynamic(dvc.CmdDataFirst, statsGraphics, append([]byte{40}, gfxSetup[:20]...)),
			dynamic(dvc.CmdData, statsGraphics, gfxSetup[:20])}},
		{"audio", func(b *ReceivedBytes) uint64 { return b.Audio }, [][]byte{
			dynamic(dvc.CmdData, statsAudio, []byte{1, 0, 0, 0})}},
		{"fast path", func(b *ReceivedBytes) uint64 { return b.FastPath }, [][]byte{
			fastPathPDU(bulkBitmap(fastpath.FragSingle, 0, draw)),
			{0, 5, fastpath.UpdatePtrNull, 0, 0}}}, // the short length
		{"slow path", func(b *ReceivedBytes) uint64 { return b.SlowPath }, [][]byte{
			indication(statsIO, rdptest.SharePDU(pdu.PDUType2Update, 0, draw)),
			rdptest.DataTPDU([]byte{0xFC, 1, 2}), // no indication
			{3, 0, 0, 9, 1, 2, 3, 4, 5},          // no X.224 data
			rdptest.DataTPDU([]byte{mcs.DomainMCSPDUDisconnectProviderUltimatum | 1, 0x80})}},
	}
	var input []byte
	for _, p := range paths {
		input = slices.Concat(input, slices.Concat(p.packets...))
	}
	conn.input.Reset(input)
	c.receiveLoop()
	// The next read counts what no handler did.
	if _, _, _, err := c.readPacket(c.Done()); err == nil {
		t.Fatal("packets are left")
	}
	got := c.Stats()
	for _, p := range paths {
		if n, want := p.got(&got.Received), uint64(len(slices.Concat(p.packets...))); n != want {
			t.Errorf("%s: %d bytes, want %d", p.name, n, want)
		}
	}
	if n := got.Received.Total(); n != uint64(len(input)) {
		t.Errorf("%d bytes in all, want %d", n, len(input))
	}
	if since := got.Since(&got); since != (Stats{}) {
		t.Errorf("nothing came since, but got %+v", since.Received)
	}
}

// TestFrameClock times frames from the arrival of their first packet until
// the callbacks have drawn them, on a fake clock.
func TestFrameClock(t *testing.T) {
	const ms = time.Millisecond
	const drawing = 5 * ms // what the end callback takes
	frame := gfxMessage(gfxStart, gfxFill, gfxEnd)
	first := func(message []byte, n int) []byte {
		return dynamic(dvc.CmdDataFirst, statsGraphics, append([]byte{byte(len(message))}, message[:n]...))
	}
	next := func(message []byte) []byte { return dynamic(dvc.CmdData, statsGraphics, message) }
	draw := rdptest.BitmapPayload(0, 0, []byte{1, 2, 3, 4})
	fragment := func(frag byte, data []byte) []byte { return fastPathPDU(bulkBitmap(frag, 0, data)) }
	pointer := fastPathPDU([]byte{fastpath.UpdatePtrNull, 0, 0})
	slow := indication(statsIO, rdptest.SharePDU(pdu.PDUType2Update, 0, draw))

	synctest.Test(t, func(t *testing.T) {
		conn := &timedConn{packets: make(chan arrival)}
		c := statsClient(t, conn)
		c.TimeShownFrames(true)
		c.OnPaint(func() {}, func() {
			time.Sleep(drawing)
			if start, ok := c.FrameStart(); ok {
				c.FrameShown(start)
			}
		})
		c.receiveLoopDone = make(chan struct{})
		go c.receiveLoop()
		for _, packet := range append(openChannels(), next(gfxSetup)) {
			conn.packets <- arrival{0, packet}
		}
		for _, tt := range []struct {
			name    string
			packets []arrival
			// want is the time until the last packet of each frame. The
			// callbacks of packets in between take their time too.
			want []time.Duration
		}{
			{"one packet", []arrival{{ms, next(frame)}}, []time.Duration{0}},
			{"a split message", []arrival{{ms, first(frame, 20)}, {30 * ms, next(frame[20:40])}, {ms, next(frame[40:])}}, []time.Duration{31 * ms}},
			{"a frame in three messages", []arrival{{ms, next(gfxMessage(gfxStart))}, {20 * ms, next(gfxMessage(gfxFill))}, {20 * ms, next(gfxMessage(gfxEnd))}}, []time.Duration{40 * ms}},
			{"other packets in a frame", []arrival{{ms, next(gfxMessage(gfxStart, gfxFill))}, {20 * ms, slow}, {20 * ms, pointer}, {20 * ms, next(gfxMessage(gfxEnd))}}, []time.Duration{0, 70 * ms}},
			{"two frames in one message", []arrival{{ms, first(gfxMessage(gfxStart, gfxFill, gfxEnd, gfxStart, gfxFill, gfxEnd), 20)}, {20 * ms, next(gfxMessage(gfxStart, gfxFill, gfxEnd, gfxStart, gfxFill, gfxEnd)[20:])}}, []time.Duration{20 * ms, 25 * ms}},
			{"a frame after the end of another", []arrival{{ms, next(gfxMessage(gfxStart))}, {20 * ms, next(gfxMessage(gfxFill, gfxEnd, gfxStart, gfxFill))}, {30 * ms, next(gfxMessage(gfxEnd))}}, []time.Duration{20 * ms, 35 * ms}},
			{"no frame, then one", []arrival{{ms, first(gfxSetup, 20)}, {30 * ms, next(gfxSetup[20:])}, {30 * ms, next(frame)}}, []time.Duration{0}},
			{"a frame without drawing, then one", []arrival{{ms, next(gfxMessage(gfxStart))}, {30 * ms, next(gfxMessage(gfxEnd))}, {30 * ms, next(frame)}}, []time.Duration{0}},
			{"a fast-path update", []arrival{{ms, fragment(fastpath.FragSingle, draw)}}, []time.Duration{0}},
			{"a pointer alone", []arrival{{ms, pointer}}, nil},
			{"fragments around a pointer", []arrival{{ms, fragment(fastpath.FragFirst, draw[:9])}, {10 * ms, pointer}, {10 * ms, slow}, {10 * ms, fragment(fastpath.FragLast, draw[9:])}}, []time.Duration{0, 45 * ms}},
			{"an update after fragments", []arrival{{ms, fragment(fastpath.FragSingle, draw)}}, []time.Duration{0}},
		} {
			before := c.Stats()
			for _, p := range tt.packets {
				conn.packets <- p
			}
			time.Sleep(time.Second)
			synctest.Wait()
			got := c.Stats()
			got = got.Since(&before)
			for name, times := range map[string]*FrameTimes{"drawn": &got.Drawn, "shown": &got.Shown} {
				if times.Count() != len(tt.want) {
					t.Errorf("%s: %d frames %s, want %d", tt.name, times.Count(), name, len(tt.want))
					continue
				}
				for i, want := range tt.want {
					if q := times.Quantile(float64(i+1) / float64(len(tt.want))); !about(q, want+drawing) {
						t.Errorf("%s: frame %d %s after %v, want %v", tt.name, i+1, name, q, want+drawing)
					}
				}
			}
		}
		c.TimeShownFrames(false)
		before := c.Stats()
		conn.packets <- arrival{ms, next(frame)}
		close(conn.packets)
		<-c.receiveLoopDone
		got := c.Stats()
		if got = got.Since(&before); got.Drawn.Count() != 1 || got.Shown.Count() != 0 {
			t.Errorf("with the times off, %d frames drawn and %d shown, want 1 and 0", got.Drawn.Count(), got.Shown.Count())
		}
		_ = c.Close()
	})
}

// TestFrameClockReconnect forgets a frame that the lost connection began.
func TestFrameClockReconnect(t *testing.T) {
	c := statsClient(t, &packetCapture{})
	began := frameClock{frame: time.Now(), message: time.Now()}
	c.stats.pipeline, c.stats.updates = began, began
	c.clearConnection()
	if c.stats.pipeline != (frameClock{}) || c.stats.updates != (frameClock{}) {
		t.Errorf("the clocks still run: %+v, %+v", c.stats.pipeline, c.stats.updates)
	}
}

// repeatConn returns the same packet for every read.
type repeatConn struct {
	net.Conn
	packet []byte
	off    int
}

// Read continues the packet, and starts it again at its end.
func (c *repeatConn) Read(p []byte) (int, error) {
	n := copy(p, c.packet[c.off:])
	c.off = (c.off + n) % len(c.packet)
	return n, nil
}

// TestStatsAllocations counts a packet and a frame without allocating.
func TestStatsAllocations(t *testing.T) {
	c := statsClient(t, &repeatConn{packet: dynamic(dvc.CmdData, statsGraphics, gfxSetup)})
	ch := &dvc.DynChannel{Name: egfx.ChannelName}
	c.TimeShownFrames(true)
	allocations := testing.AllocsPerRun(100, func() {
		if _, _, _, err := c.readPacket(c.Done()); err != nil {
			t.Fatal(err)
		}
		c.stats.beginFrame()
		c.stats.drew = true
		if start, ok := c.FrameStart(); ok {
			c.FrameShown(start)
		}
		c.stats.endFrame()
		c.countDynamic(ch)
		c.countFragments()
	})
	if got := c.Stats(); got.Received.Graphics == 0 || got.Drawn.Count() == 0 || got.Shown.Count() != got.Drawn.Count() {
		t.Fatalf("counted %+v, %d frames drawn and %d shown", got.Received, got.Drawn.Count(), got.Shown.Count())
	}
	if allocations != 0 {
		t.Errorf("%v allocations for a packet, want none", allocations)
	}
}

// refusingConn fails every write.
type refusingConn struct{ net.Conn }

// Write writes nothing.
func (refusingConn) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// TestStatsInput times input events from the call that sends them until
// they are written. One that waits for the write of a channel message
// counts that wait, an interval counts only its own events, and an event
// that could not be written is not counted.
func TestStatsInput(t *testing.T) {
	const hold = 200 * time.Millisecond
	c, conn := channelSession(t, nil)
	c.setState(StateConnected)
	if err := c.SendKeyboard(0x1e, true); err != nil {
		t.Fatal(err)
	}
	first := c.Stats()
	if n, took := first.Input.Count(), first.Input.Quantile(1); n != 1 || took >= hold/2 {
		t.Fatalf("%d input events, the slowest after %v; want one that waited for nothing", n, took)
	}

	held := &heldWriter{packetCapture: conn, writing: make(chan struct{}), release: make(chan struct{})}
	c.tpktConn = tpkt.NewConn(held, discardLogger)
	sent, typed := make(chan error, 1), make(chan error, 1)
	go func() { sent <- c.sendChannelData("rdpdr", []byte("a file's data")) }()
	<-held.writing
	go func() { typed <- c.SendKeyboard(0x1e, false) }()
	waitForStack(t, "(*Client).lockConnected(", "sync.(*Mutex).Lock")
	time.Sleep(hold)
	close(held.release)
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if err := <-typed; err != nil {
		t.Fatal(err)
	}
	now := c.Stats()
	since := now.Since(&first)
	if n, took := since.Input.Count(), since.Input.Quantile(1); n != 1 || took < hold*15/16 {
		t.Errorf("%d input events since the first, the slowest after %v; want one that waited %v for the message", n, took, hold)
	}
	if n := now.Input.Count(); n != 2 {
		t.Errorf("%d input events in all, want 2", n)
	}

	c.tpktConn = tpkt.NewConn(refusingConn{}, discardLogger)
	if err := c.SendKeyboard(0x1e, true); err == nil {
		t.Fatal("an input event was sent on a connection that refuses writes")
	}
	if last := c.Stats(); last.Input.Count() != 2 {
		t.Errorf("%d input events after one that could not be written, want 2", last.Input.Count())
	}
}
