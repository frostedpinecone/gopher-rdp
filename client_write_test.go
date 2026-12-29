package rdp

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/caps"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
)

// writeSession runs the reader over a pipe. The peer controls exactly
// how much of each outgoing packet the transport accepts.
func writeSession(t *testing.T, conn net.Conn, heartbeat time.Duration) *Client {
	t.Helper()
	c, err := NewClient(&Options{Host: "example.invalid", HeartbeatTimeout: heartbeat})
	if err != nil {
		t.Fatal(err)
	}
	c.conn, c.tpktConn = conn, tpkt.NewConn(conn, discardLogger)
	c.ioChannelID, c.userChannelID = rdptest.IOChannel, 1007
	c.channelMap = map[uint16]string{1004: "rdpdr"}
	c.framebuf = NewFramebuffer(16, 16)
	if err := c.startSession(); err != nil {
		t.Fatal(err)
	}
	return c
}

// TestSessionWriteDeadline keeps the reader drawing while the server
// stops reading a packet. Keepalives use the normal ten-second heartbeat.
// In the other cases disable it so no second writer blocks the test clock
// waiting on a mutex.
func TestSessionWriteDeadline(t *testing.T) {
	for _, writer := range []string{"key", "fast", "channel", "keepalive"} {
		t.Run(writer, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkWriteDeadline(t, writer)
			})
		})
	}
}

// checkWriteDeadline accepts a whole key press first. It then reads
// only one byte, or nothing at all in the static channel case.
func checkWriteDeadline(t *testing.T, writer string) {
	t.Helper()
	conn, peer := net.Pipe()
	defer peer.Close()
	if err := peer.SetDeadline(time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var heartbeat time.Duration
	if writer == "keepalive" {
		heartbeat = 10 * time.Second
	}
	c := writeSession(t, conn, heartbeat)
	defer c.Close()
	var frames int
	c.OnBitmap(func(*BitmapUpdate) { frames++ })
	result := make(chan error, 1)
	go func() { result <- c.SendKeyboard(0x20, true) }()
	if packet, err := rdptest.ReadTPKT(peer); err != nil || len(packet) == 0 {
		t.Fatalf("first key length %d, error %v", len(packet), err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	switch writer {
	case "channel":
		go func() { result <- c.sendChannelData("rdpdr", chunked(2, 1)) }()
	case "keepalive":
		// The first refresh is due in five seconds.
	default:
		if writer == "fast" {
			c.serverInputFlags.Store(uint32(caps.InputFlagFastPathInput))
		}
		go func() { result <- c.SendKeyboard(0x20, false) }()
	}
	if writer != "channel" {
		if _, err := io.ReadFull(peer, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
	}
	synctest.Wait()
	for i := range 30 {
		sendSessionFrame(t, peer, 0x52)
		if frames != i+1 {
			t.Fatalf("received %d of %d frames", frames, i+1)
		}
		time.Sleep(time.Second)
		synctest.Wait()
	}
	if !errors.Is(c.DisconnectCause(), os.ErrDeadlineExceeded) {
		t.Fatalf("after %d frames in 30s: state %v, cause %v, want a write timeout", frames, c.State(), c.DisconnectCause())
	}
	checkSessionSignals(t, c, c.SessionDone(), true, true)
	if writer != "keepalive" {
		select {
		case err := <-result:
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("write returned %v", err)
			}
		default:
			t.Fatal("writer still blocked")
		}
	}
}

// writeProbe records session deadlines and can refuse one, or report a
// short write while leaving the transport open.
type writeProbe struct {
	net.Conn
	fault     string
	deadlines []time.Time
	writes    int
}

// SetWriteDeadline records each arm and disarm.
func (p *writeProbe) SetWriteDeadline(d time.Time) error {
	p.deadlines = append(p.deadlines, d)
	if p.fault == "set" && !d.IsZero() || p.fault == "clear" && d.IsZero() {
		return errDeadlineRefused
	}
	return p.Conn.SetWriteDeadline(d)
}

// Write accepts all but one byte on a short write.
func (p *writeProbe) Write(b []byte) (int, error) {
	p.writes++
	switch p.fault {
	case "short":
		return len(b) - 1, nil
	case "clear", "set":
		return len(b), nil
	default:
		return p.Conn.Write(b)
	}
}

// TestSessionWriteFailure checks that a partial packet or a failed
// deadline never lets a later packet through on the same connection.
func TestSessionWriteFailure(t *testing.T) {
	for _, fault := range []string{"set", "short", "clear"} {
		t.Run(fault, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, peer := net.Pipe()
				defer peer.Close()
				probe := &writeProbe{Conn: conn, fault: fault}
				c := writeSession(t, probe, 0)
				defer c.Close()
				want, count := errDeadlineRefused, 1
				switch fault {
				case "short":
					want = io.ErrShortWrite
				case "set":
					count = 0
				}
				err := c.SendKeyboard(1, true)
				errNext := c.SendKeyboard(2, true)
				synctest.Wait()
				if !errors.Is(err, want) || errNext == nil || probe.writes != count || !errors.Is(c.DisconnectCause(), want) {
					t.Errorf("writes %d, errors %v and %v, cause %v, want %d writes and %v", probe.writes, err, errNext, c.DisconnectCause(), count, want)
				}
			})
		})
	}
}

// TestSessionWriteWaiter expires a partially written key after a channel
// reply queues behind it. Neither call can complete the stream.
func TestSessionWriteWaiter(t *testing.T) {
	conn, peer := net.Pipe()
	defer peer.Close()
	probe := &writeProbe{Conn: conn}
	c := writeSession(t, probe, 0)
	defer c.Close()
	if err := peer.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	key, reply := make(chan error, 1), make(chan error, 1)
	go func() { key <- c.SendKeyboard(1, true) }()
	if _, err := io.ReadFull(peer, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	go func() { reply <- c.sendChannelData("rdpdr", []byte("reply")) }()
	waitBlocked(t, 1, "(*Client).sendChannelMessage(", "sync.(*Mutex).Lock")
	if err := conn.SetWriteDeadline(time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, result := range []chan error{key, reply} {
		select {
		case err := <-result:
			if err == nil {
				t.Error("send succeeded after a partial packet")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("sender still blocked after write failure")
		}
	}
	if probe.writes != 1 {
		t.Errorf("started %d writes, want just the partial key", probe.writes)
	}
}

// TestSessionWriteProgress lets a multi-packet transfer take longer than
// one packet's limit, then closes the session during another write.
func TestSessionWriteProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer peer.Close()
		probe := &writeProbe{Conn: conn}
		c := writeSession(t, probe, 0)
		defer c.Close()
		if err := peer.SetDeadline(time.Now().Add(2 * time.Minute)); err != nil {
			t.Fatal(err)
		}
		result := make(chan error, 1)
		go func() { result <- c.sendChannelData("rdpdr", chunked(2, 1)) }()
		for i := range 2 {
			synctest.Wait()
			time.Sleep(20 * time.Second)
			packet, err := rdptest.ReadTPKT(peer)
			if err != nil || len(packet) < vcChunkSize || packet[len(packet)-vcChunkSize] != byte(i+1) {
				t.Fatalf("chunk %d length %d, error %v", i, len(packet), err)
			}
		}
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		d := probe.deadlines
		if len(d) != 4 || !d[1].IsZero() || !d[3].IsZero() || d[2].Sub(d[0]) != 20*time.Second {
			t.Errorf("write deadlines %v, want a fresh deadline per packet, cleared after each write", d)
		}
		time.Sleep(time.Minute)
		sendSessionFrame(t, peer, 0x54)
		go func() { result <- c.SendKeyboard(1, true) }()
		synctest.Wait()
		if probe.writes != 3 {
			t.Fatal("key write did not start")
		}
		before := time.Now()
		c.Close()
		synctest.Wait()
		select {
		case err := <-result:
			if err == nil || time.Since(before) != 0 || c.DisconnectCause() != nil {
				t.Errorf("write returned %v after %v, cause %v", err, time.Since(before), c.DisconnectCause())
			}
		default:
			t.Error("close left a blocked write")
		}
	})
}

// TestSessionWriteRecovery times out an input packet on TLS, then
// completes a new handshake and sends fresh input to the replacement.
func TestSessionWriteRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, err := NewClient(&Options{Host: "example.invalid", AutoReconnect: true, Width: 320, Height: 240})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		one, old := net.Pipe()
		defer old.Close()
		two, next := net.Pipe()
		defer next.Close()
		var attempts []error
		c.OnReconnectAttempt(func(a ReconnectAttempt) { attempts = append(attempts, a.Err) })
		dials := 0
		c.dialContext = func(context.Context, string, string) (net.Conn, error) {
			dials++
			switch dials {
			case 1:
				return one, nil
			case 2:
				return two, nil
			default:
				return nil, io.EOF
			}
		}
		result := make(chan error, 1)
		go func() { result <- c.Connect() }()
		server := rdptest.Handshake(t, old)
		if _, err := server.Write(rdptest.FontMap()); err != nil {
			t.Fatal(err)
		}
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		oldDone := c.Done()
		go func() { result <- c.SendKeyboard(1, true) }()
		synctest.Wait()
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if len(attempts) != 1 || !errors.Is(attempts[0], os.ErrDeadlineExceeded) {
			t.Fatalf("retry causes %v after stalled TLS write", attempts)
		}
		if err := <-result; !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("stalled write returned %v", err)
		}
		server = rdptest.Handshake(t, next)
		if _, err := server.Write(rdptest.FontMap()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if c.State() != StateConnected || c.Done() == oldDone {
			t.Fatal("replacement did not start")
		}
		// A second report of the old loss can trail the new handshake.
		c.disconnect(io.ErrShortWrite, oldDone)
		if c.State() != StateConnected {
			t.Fatal("a late write failure ended the replacement connection")
		}
		go func() { result <- c.SendKeyboard(2, true) }()
		if _, err := rdptest.ReadTPKT(server); err != nil {
			t.Fatal(err)
		}
		if err := <-result; err != nil || dials != 2 || len(attempts) != 1 || c.State() != StateConnected {
			t.Errorf("new key %v, %d dials, attempts %v, state %v", err, dials, attempts, c.State())
		}
	})
}
