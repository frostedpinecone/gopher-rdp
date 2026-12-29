package rdp

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpdr"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
)

// TestDeviceAnswerAfterReconnect lets the device handler of an earlier
// connection send after a reconnect replaced it, as a drive does whose
// read returns late. Nothing reaches the new connection, which numbers
// its requests anew. The current handler still sends.
func TestDeviceAnswerAfterReconnect(t *testing.T) {
	c, conn := channelSession(t, func(o *Options) {
		o.Drives = []DriveRedirect{{Name: "share", LocalPath: t.TempDir()}}
	})
	defer c.closeHandlers()
	// A Server Announce Request, which a handler answers at once.
	announce := append(rdpdr.EncodeSharedHeader(rdpdr.ComponentRDPDR, rdpdr.PakIDServerAnnounce), 1, 0, 13, 0, 4, 3, 2, 1)
	old := c.rdpdrHandler
	old.ProcessPDU(announce)
	if len(conn.packets) == 0 {
		t.Fatal("the handler sent nothing on its own connection")
	}

	// A reconnect closes the handlers, drops them and creates new ones.
	c.closeHandlers()
	c.clearHandlers()
	c.setupDeviceRedirection()
	before := len(conn.packets)
	old.ProcessPDU(announce)
	if n := len(conn.packets) - before; n != 0 {
		t.Errorf("the earlier connection's handler sent %d packets to the new one", n)
	}
	c.rdpdrHandler.ProcessPDU(announce)
	if len(conn.packets) == before {
		t.Error("the new handler sent nothing")
	}
}

// TestDriveQueueShutdown holds the first drive operation across shutdown.
// The reader waits for room only after a frame passed a full queue. During
// backoff the worker can finish before the handler gets its Close.
func TestDriveQueueShutdown(t *testing.T) {
	for _, mode := range []string{"close", "retry", "backoff", "write"} {
		for _, limit := range []string{"requests", "bytes"} {
			t.Run(mode+"/"+limit, func(t *testing.T) {
				dir := t.TempDir()
				synctest.Test(t, func(t *testing.T) {
					checkDriveShutdown(t, dir, mode, limit)
				})
			})
		}
	}
}

// checkDriveShutdown holds the drive in a volume query on a read-only
// temporary directory. No reconnect reaches the network.
func checkDriveShutdown(t *testing.T, dir, mode, limit string) {
	t.Helper()
	release := make(chan struct{})
	var started, dials atomic.Int32
	log := slog.New(sessionLogger{message: "QueryVolume", pause: func() {
		if started.Add(1) == 1 {
			<-release
		}
	}})
	c, err := NewClient(&Options{
		Host: "example.invalid", Logger: log, AutoReconnect: mode != "close", MaxReconnectAttempts: 1,
		Drives: []DriveRedirect{{Name: "temp", LocalPath: dir, ReadOnly: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.dialContext = func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, io.EOF
	}
	conn, peer := net.Pipe()
	defer peer.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	defer c.Close()
	if err := peer.SetDeadline(time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	c.conn, c.tpktConn = conn, tpkt.NewConn(conn, discardLogger)
	c.ioChannelID, c.userChannelID = rdptest.IOChannel, 1007
	c.channelMap = map[uint16]string{1004: "rdpdr"}
	c.setupChannels()
	c.framebuf = NewFramebuffer(16, 16)
	var drawn bool
	c.OnBitmap(func(u *BitmapUpdate) { drawn = u.Data[0] == 0x52 })
	if err := c.startSession(); err != nil {
		t.Fatal(err)
	}
	reader, handler := c.receiveLoopDone, c.rdpdrHandler
	fillDriveQueue(t, c, peer, limit)
	if !drawn || started.Load() != 1 {
		t.Fatalf("before loss, drawn %t and started %d, want true and 1", drawn, started.Load())
	}
	switch mode {
	case "close":
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	case "write":
		// The reader is waiting for queue space, not in a socket read.
		// A write timeout must still initiate recovery.
		if err := c.SendKeyboard(1, true); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("key write returned %v, want a timeout", err)
		}
	default:
		c.handleDisconnect(ErrHeartbeatTimeout)
	}
	if mode == "backoff" {
		unblock()
		synctest.Wait()
		if dials.Load() != 0 {
			t.Fatal("retry already started")
		}
	}
	time.Sleep(2 * time.Second) // the first retry waits at most one second
	synctest.Wait()
	select {
	case <-reader:
	default:
		t.Error("session reader still waiting for the drive after transport shutdown")
		// Release the reader even if it missed the loss signal.
		handler.Close()
	}
	if mode != "close" && dials.Load() != 1 {
		t.Errorf("started %d replacement dials, want 1", dials.Load())
	}
	unblock()
	synctest.Wait()
	if n := started.Load(); n != 1 {
		t.Errorf("%d drive queries started, want only the one in progress at shutdown", n)
	}
}

// fillDriveQueue fills either queue limit behind a running query. Feed
// the waiting requests directly to the handler so a 4 MiB payload need
// not travel in thousands of packets. The final request goes on the wire.
func fillDriveQueue(t *testing.T, c *Client, peer net.Conn, limit string) {
	t.Helper()
	query := func(id uint32) []byte {
		req := rdpdr.EncodeSharedHeader(rdpdr.ComponentRDPDR, rdpdr.PakIDDeviceIORequest)
		for _, v := range []uint32{1, 0, id, rdpdr.IrpQueryVolume, 0, rdpdr.FileFsSizeInformation} {
			req = binary.LittleEndian.AppendUint32(req, v)
		}
		return append(req, make([]byte, 28)...)
	}
	c.rdpdrHandler.ProcessPDU(query(1))
	synctest.Wait()
	if limit == "bytes" {
		c.rdpdrHandler.ProcessPDU(append(query(2), make([]byte, 4<<20-32)...))
	} else {
		for id := uint32(2); id <= 65; id++ {
			c.rdpdrHandler.ProcessPDU(query(id))
		}
	}
	sendSessionFrame(t, peer, 0x52)
	req := query(66)
	if _, err := peer.Write(indication(1004, channelChunk(uint32(len(req)), chunkFirst|chunkLast, string(req)))); err != nil {
		t.Fatal(err)
	}
	waiting := make(chan error, 1)
	go func() {
		_, err := peer.Write(rdptest.Frame(0, 0, 0x53))
		waiting <- err
	}()
	synctest.Wait()
	select {
	case err := <-waiting:
		t.Fatalf("reader went past the full queue, next frame write returned %v", err)
	default:
	}
}
