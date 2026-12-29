package rdp

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
)

// TestConnectCancelDial holds the first dial until its context ends.
// The CLI can stop setup before any socket exists. Its cause must
// survive the resulting connection error.
func TestConnectCancelDial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, err := NewClient(&Options{Host: "example.invalid"})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		started := false
		c.dialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			started = true
			<-ctx.Done()
			return nil, ctx.Err()
		}
		result := make(chan error, 1)
		go func() { result <- c.Connect() }()
		synctest.Wait()
		if !started || c.State() != StateConnecting {
			t.Fatalf("dial started %t in state %v", started, c.State())
		}
		before := time.Now()
		stop := errors.New("stop at the first dial")
		_ = c.CloseWithCause(stop)
		err = <-result
		if !errors.Is(err, context.Canceled) || !errors.Is(c.DisconnectCause(), stop) || time.Since(before) != 0 {
			t.Errorf("dial returned %v after %v, cause %v", err, time.Since(before), c.DisconnectCause())
		}
	})
}

// TestConnectCancelChannels cancels before, during and after setupChannels.
// The drive must stay open while setup owns it and close as Connect returns.
func TestConnectCancelChannels(t *testing.T) {
	for _, event := range []string{"channel mapped", "drive registered", "MCS Erect Domain Request"} {
		t.Run(event, func(t *testing.T) {
			dir := t.TempDir()
			if openFiles(t, dir) < 0 {
				t.Skip("requires /proc/self/fd")
			}
			synctest.Test(t, func(t *testing.T) {
				cancelChannelSetup(t, event, dir)
			})
		})
	}
}

// cancelChannelSetup closes the client from a setup log callback. It cannot
// wait for Connect, which is on the same goroutine.
func cancelChannelSetup(t *testing.T, event, dir string) {
	t.Helper()
	c, err := NewClient(&Options{Host: "example.invalid", Drives: []DriveRedirect{
		{Name: "share", LocalPath: dir, ReadOnly: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	conn, peer := net.Pipe()
	defer peer.Close()
	c.dialContext = func(context.Context, string, string) (net.Conn, error) { return conn, nil }
	final := c.SessionDone()
	errStop := errors.New("stop setup")
	stop := func() {
		c.CloseWithCause(errStop)
		if event == "MCS Erect Domain Request" && openFiles(t, dir) != 1 {
			t.Error("Close released the drive before setup finished")
		}
	}
	c.logMcs = slog.New(sessionLogger{slog.DiscardHandler, event, stop})
	opened := -1
	c.opts.Logger = slog.New(sessionLogger{slog.DiscardHandler, "drive registered", func() {
		if event == "drive registered" {
			stop()
		}
		opened = openFiles(t, dir)
	}})
	c.OnDisconnect(func(err error) { t.Errorf("local close reported a disconnect: %v", err) })
	result := make(chan error, 1)
	go func() { result <- c.Connect() }()
	for _, reply := range [][]byte{rdptest.Confirm(x224.ProtocolRDP, true), rdptest.ConnectResponse(0, 3)} {
		if _, err := rdptest.ReadTPKT(peer); err != nil {
			t.Fatal(err)
		}
		if _, err := peer.Write(reply); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-result; err == nil || c.State() != StateDisconnected {
		t.Errorf("canceled Connect returned %v in %v", err, c.State())
	}
	c.Close()
	checkSessionSignals(t, c, final, true, true)
	if !errors.Is(c.DisconnectCause(), errStop) {
		t.Errorf("lost setup cancellation: %v", c.DisconnectCause())
	}
	if left := openFiles(t, dir); opened != 1 || left != 0 {
		t.Errorf("drive handles during registration and after Connect = %d, %d, want 1, 0", opened, left)
	}
}

// TestConnectDuplicate checks that a second caller cannot interrupt setup,
// a working session, the retry delay or the replacement handshake.
func TestConnectDuplicate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, err := NewClient(&Options{Host: "example.invalid", AutoReconnect: true, MaxReconnectAttempts: 1})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		final := c.SessionDone()
		var frames []byte
		c.OnBitmap(func(u *BitmapUpdate) { frames = append(frames, u.Data[0]) })
		available := make(chan net.Conn, 1)
		conn, peer := net.Pipe()
		defer peer.Close()
		available <- conn
		dials := 0
		c.dialContext = func(context.Context, string, string) (net.Conn, error) {
			dials++
			select {
			case next := <-available:
				return next, nil
			default:
				return nil, io.EOF
			}
		}
		check := func(want ConnectionState, count int) {
			t.Helper()
			synctest.Wait()
			done := c.Done()
			if c.State() != want || dials != count {
				t.Fatalf("before duplicate: state %v, dials %d, want %v, %d", c.State(), dials, want, count)
			}
			err := c.Connect()
			synctest.Wait()
			if !errors.Is(err, ErrAlreadyConnected) || c.State() != want || dials != count || c.Done() != done {
				t.Fatalf("duplicate during %v: error %v, state %v, dials %d", want, err, c.State(), dials)
			}
			checkSessionSignals(t, c, final, want == StateDisconnected, false)
		}
		result := make(chan error, 1)
		go func() { result <- c.Connect() }()
		server := rdptest.Handshake(t, peer)
		check(StateFinalization, 1)
		if _, err := server.Write(rdptest.FontMap()); err != nil {
			t.Fatal(err)
		}
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		check(StateConnected, 1)
		sendSessionFrame(t, server, 0x11)
		peer.Close()
		check(StateDisconnected, 1)
		conn, peer = net.Pipe()
		defer peer.Close()
		available <- conn
		server = rdptest.Handshake(t, peer)
		check(StateFinalization, 2)
		if _, err := server.Write(rdptest.FontMap()); err != nil {
			t.Fatal(err)
		}
		check(StateConnected, 2)
		sendSessionFrame(t, server, 0x22)
		if !slices.Equal(frames, []byte{0x11, 0x22}) {
			t.Errorf("frames before and after recovery: %x", frames)
		}
	})
}
