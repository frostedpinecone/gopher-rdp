package rdp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
)

// gatedWriter records every packet and holds the write numbered hold,
// counted from one, until release closes, after closing writing. Each
// later write takes a millisecond, as on a connection that is full.
type gatedWriter struct {
	*packetCapture
	hold, writes     int
	writing, release chan struct{}
}

// Write holds the chosen call and records every packet. The client
// writes one packet at a time.
func (w *gatedWriter) Write(p []byte) (int, error) {
	switch w.writes++; {
	case w.writes == w.hold:
		close(w.writing)
		<-w.release
	case w.writes > w.hold:
		time.Sleep(time.Millisecond)
	}
	return w.packetCapture.Write(p)
}

// waitBlocked waits until n goroutines have every frame given on their
// stacks, such as a function and the lock it waits for.
func waitBlocked(t *testing.T, n int, frames ...string) {
	t.Helper()
	buf := make([]byte, 1<<20)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		found := 0
		for g := range bytes.SplitSeq(buf[:runtime.Stack(buf, true)], []byte("\n\n")) {
			if !slices.ContainsFunc(frames, func(f string) bool { return !bytes.Contains(g, []byte(f)) }) {
				found++
			}
		}
		if found >= n {
			return
		}
	}
	t.Fatalf("fewer than %d goroutines reached %q", n, frames)
}

// sentPacket is a packet the client wrote: its channel and, for a chunk
// of a channel message, the flags and the first byte of its data.
type sentPacket struct {
	channel uint16
	flags   uint32
	first   byte
}

// sentPackets reads the channel of each packet, and the chunk header of
// those on a static channel, which follows a two-byte length here.
func sentPackets(t *testing.T, packets [][]byte) []sentPacket {
	t.Helper()
	sent := make([]sentPacket, 0, len(packets))
	for _, p := range packets {
		if len(p) < 12 {
			t.Fatalf("a packet of %d bytes", len(p))
		}
		s := sentPacket{channel: binary.BigEndian.Uint16(p[10:12])}
		if s.channel != 1003 && len(p) > 1000 {
			s.flags, s.first = binary.LittleEndian.Uint32(p[19:23])&3, p[23]
		}
		sent = append(sent, s)
	}
	return sent
}

// chunked returns a message of n full chunks whose every chunk starts
// with its number, counted from base.
func chunked(n int, base byte) []byte {
	message := bytes.Repeat([]byte{0xad}, n*vcChunkSize)
	for i := range n {
		message[i*vcChunkSize] = base + byte(i)
	}
	return message
}

// TestChannelMessageLetsOthersPass sends a message of twenty chunks on
// the device channel and holds its second chunk in the connection, as a
// slow link does. A key, a clipboard message and a second device message are
// sent meanwhile. The key and the clipboard message go out before the
// first message's last chunk, whose chunks stay in order, and the second
// device message follows the first whole.
func TestChannelMessageLetsOthersPass(t *testing.T) {
	c, conn := channelSession(t, func(o *Options) { o.Clipboard = true })
	c.setState(StateConnected)
	devices, clipboard := c.staticChannelID("rdpdr"), c.staticChannelID("cliprdr")
	const first = 20 // chunks of the first message
	gate := &gatedWriter{packetCapture: conn, hold: 2, writing: make(chan struct{}), release: make(chan struct{})}
	c.tpktConn = tpkt.NewConn(gate, discardLogger)
	before := len(conn.packets)

	results := make(chan error, 4)
	go func() { results <- c.sendChannelData("rdpdr", chunked(first, 0)) }()
	<-gate.writing
	go func() { results <- c.SendKeyboard(0x1e, true) }()
	waitBlocked(t, 1, "(*Client).lockConnected(", "sync.(*Mutex).Lock")
	go func() { results <- c.sendChannelData("cliprdr", []byte("clip")) }()
	go func() { results <- c.sendChannelData("rdpdr", chunked(2, 100)) }()
	waitBlocked(t, 2, "(*Client).sendChannelMessage(", "sync.(*Mutex).Lock")
	// A waiter of more than a millisecond gets the lock at its next
	// release, ahead of the goroutine that releases it.
	time.Sleep(5 * time.Millisecond)
	close(gate.release)
	for range 4 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}

	sent := sentPackets(t, conn.packets[before:])
	var chunks []sentPacket
	key, clip, last := -1, -1, -1
	for i, p := range sent {
		switch p.channel {
		case 1003:
			key = i
		case clipboard:
			clip = i
		case devices:
			chunks = append(chunks, p)
			if len(chunks) == first {
				last = i
			}
		}
	}
	if key < 0 || clip < 0 || last < 0 || key > last || clip > last {
		t.Errorf("the key is packet %d and the clipboard message packet %d; want both before packet %d, the first message's last chunk", key, clip, last)
	}
	want := make([]sentPacket, 0, first+2)
	for i := range first {
		want = append(want, sentPacket{channel: devices, first: byte(i)})
	}
	want[0].flags, want[first-1].flags = 1, 2
	want = append(want, sentPacket{devices, 1, 100}, sentPacket{devices, 2, 101})
	if !slices.Equal(chunks, want) {
		t.Errorf("device chunks %+v, want the first message's %d in order, then the second's two", chunks, first)
	}
}

// TestChannelMessageStopsAfterReconnect ends the connection between two
// chunks of a message: the message stops with ErrNotConnected and writes
// no further chunk, although the channel exists. clearConnection counts
// the connection as ended.
func TestChannelMessageStopsAfterReconnect(t *testing.T) {
	c, conn := channelSession(t, nil)
	c.setState(StateConnected)
	before, checks := len(conn.packets), 0
	err := c.sendChannelMessage("rdpdr", chunked(5, 0), func() bool {
		// writeMu is held here, as it is where a reconnect counts.
		if checks++; checks == 3 {
			c.ended++
		}
		return true
	})
	if written := len(conn.packets) - before; !errors.Is(err, ErrNotConnected) || written != 3 {
		t.Errorf("the message returned %v after %d chunks; want ErrNotConnected after the 3 before the connection ended", err, written)
	}

	ended := c.ended
	c.clearConnection()
	if c.ended != ended+1 {
		t.Errorf("clearConnection counted %d ended connections, want %d", c.ended, ended+1)
	}
	if err := c.sendChannelData("rdpdr", []byte("late")); err == nil {
		t.Error("a message went out without a connection")
	}
	if err := c.sendChannelData("rdpdr", nil); err == nil {
		t.Error("an empty message for a channel that does not exist was accepted")
	}
}
