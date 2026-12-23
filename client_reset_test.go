package rdp

import (
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/audin"
	"github.com/frostedpinecone/gopher-rdp/protocol/cliprdr"
	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
	"github.com/frostedpinecone/gopher-rdp/protocol/dvc"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
	"github.com/frostedpinecone/gopher-rdp/protocol/mcs"
	"github.com/frostedpinecone/gopher-rdp/protocol/mppc"
	"github.com/frostedpinecone/gopher-rdp/protocol/orders"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpdr"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpecam"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpsnd"
	"github.com/frostedpinecone/gopher-rdp/protocol/sec"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
	"github.com/frostedpinecone/gopher-rdp/protocol/urbdrc"
)

// closingUSBDevice is a redirected USB device that counts its Close
// calls.
type closingUSBDevice struct {
	urbdrc.USBDevice
	closed int
}

// Path names the device's port.
func (d *closingUSBDevice) Path() string { return "1-1" }

// Close counts the call.
func (d *closingUSBDevice) Close() { d.closed++ }

// openFiles counts this process's file descriptors open on dir, or
// returns -1 where /proc/self/fd does not list them.
func openFiles(t *testing.T, dir string) int {
	t.Helper()
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1
	}
	n := 0
	for _, fd := range fds {
		if target, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); err == nil && target == dir {
			n++
		}
	}
	return n
}

// liveSession is a client in the middle of a session, with a value in
// every field a reconnect must clear and a handler of every kind.
type liveSession struct {
	c      *Client
	server net.Conn // the far end of the client's connection
	usb    *closingUSBDevice
	drive  string // the redirected drive's directory
	done   chan struct{}
	cookie *sec.AutoReconnectCookie
}

// newLiveSession builds a liveSession with open devices and handlers.
func newLiveSession(t *testing.T) *liveSession {
	t.Helper()
	opts := DefaultOptions()
	opts.Host = "example.invalid"
	c, err := NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	s := &liveSession{c: c, usb: &closingUSBDevice{}, drive: t.TempDir(), done: c.done,
		cookie: &sec.AutoReconnectCookie{LogonID: 7}}
	clientSide, serverSide := net.Pipe()
	t.Cleanup(func() { serverSide.Close() })
	if err := serverSide.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	s.server = serverSide
	c.conn, c.tpktConn = clientSide, tpkt.NewConn(clientSide, discardLogger)
	c.tlsConn = tls.Client(clientSide, &tls.Config{ServerName: "example.invalid", MinVersion: tls.VersionTLS12})
	c.crypto = &sec.RDPCrypto{}
	c.requestedProtocols = 3
	c.selectedProtocol, c.tlsMinVersion, c.tlsMaxVersion, c.credsspVersion = 2, tls.VersionTLS12, tls.VersionTLS13, 6
	c.extendedClientData = true
	c.userChannelID, c.ioChannelID = 1007, 1003
	c.channelIDs, c.channelNames = []uint16{1004}, []string{"cliprdr"}
	c.channelMap, c.channelOpts = map[uint16]string{1004: "cliprdr"}, map[uint16]uint32{1004: 1}
	c.channelHandlers = map[string]func(uint16, []byte){"cliprdr": func(uint16, []byte) {}}
	c.serverCore, c.serverSec = &mcs.ServerCoreData{}, &mcs.ServerSecurityData{}
	c.shareID.Store(0x10000)
	c.serverCaps, c.serverBpp = 1<<26, 16
	c.vcReassembly, c.vcReassemblyTotal = map[uint16]channelMessage{1004: {total: 9}}, 9
	c.pendingResize = resizeRequest{width: 1024, height: 768, monitors: []disp.MonitorLayout{{Width: 1024, Height: 768}}}
	c.arcCookie, c.clientRandom = s.cookie, [32]byte{1}
	c.OnBitmap(func(*BitmapUpdate) {})

	c.dvc = dvc.NewHandler(func([]byte) error { return nil }, discardLogger, 0)
	c.clipHandler, c.dispHandler = &cliprdr.Handler{}, &disp.Handler{}
	c.rdpsndHandler, c.audinHandler = &rdpsnd.Handler{}, &audin.Handler{}
	c.egfxHandler = egfx.NewHandler(func([]byte) error { return nil }, discardLogger)
	c.rdpecamHandler = rdpecam.NewHandler(discardLogger, "camera")
	c.urbdrcHandler = urbdrc.NewHandler(func(uint32, []byte) error { return nil }, discardLogger)
	c.urbdrcHandler.AddDevice(s.usb)
	c.rdpdrHandler = rdpdr.NewHandler(func([]byte) error { return nil }, discardLogger, "client")
	c.rdpdrHandler.AddDrive(1, "drive", s.drive, false)

	c.fragBuf, c.fragCode = append(make([]byte, 0, 64), 1, 2), 3
	if _, err := c.mppcDecomp.Decompress([]byte{0x41}, mppc.FlagCompressed|mppc.TypeRDP5); err != nil || c.mppcDecomp == (mppc.Decompressor{}) {
		t.Fatalf("decompressor unchanged: %v", err)
	}
	c.orderState.LastOrderType = 0x1b
	c.glyphCache.Set(0, 0, &orders.CachedGlyph{CX: 1, CY: 1, Data: []byte{0x80}})
	c.bitmapCache.Init([orders.NumBitmapCaches]int{2})
	c.bitmapCache.Set(0, 1, 1, 1, []byte{1, 2, 3, 4})
	c.brushCache.Set(2, &orders.CachedBrush{Mono: true})
	c.pointerCache[5] = &PointerUpdate{}
	c.framebuf, c.scrBltBuf = NewFramebuffer(4, 4), make([]byte, 16)
	c.receiveLoopDone = make(chan struct{})
	close(c.receiveLoopDone)
	c.setState(StateConnected)
	if n := openFiles(t, s.drive); n == 0 {
		t.Fatal("the redirected drive is not open")
	}
	return s
}

// newStreamingSession starts capture on a registered camera channel and
// leaves a second sample request waiting. The returned check verifies
// that teardown stops both capture and the graphics acknowledgement worker.
func newStreamingSession(t *testing.T) (*liveSession, func()) {
	t.Helper()
	workers := graphicsWorkers(t)
	s := newLiveSession(t)
	camera := s.c.rdpecamHandler
	t.Cleanup(s.c.egfxHandler.Close)
	t.Cleanup(camera.Stop)
	starts, stops, samples := 0, 0, 0
	camera.OnStartCapture(func(int, int, int) { starts++ })
	camera.OnStopCapture(func() { stops++ })
	camera.SetDevSendFn(3, func(p []byte) error {
		if len(p) > 1 && p[1] == 0x12 { // Sample Response
			samples++
		}
		return nil
	})
	camera.ProcessDevPDU(3, []byte{2, 7}) // Activate Device
	// Start Streams for H.264 at 1280 by 720, 30 fps.
	camera.ProcessDevPDU(3, []byte{2, 15, 0, 1, 0, 5, 0, 0, 0xd0, 2, 0, 0,
		30, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 1})
	camera.ProcessDevPDU(3, []byte{2, 17, 0})
	camera.SendSample([]byte{0x65})
	synctest.Wait()
	if starts != 1 || samples != 1 || stops != 0 {
		t.Fatalf("before teardown: camera starts %d, samples %d, stops %d", starts, samples, stops)
	}
	if graphicsWorkers(t) != workers+1 {
		t.Fatal("graphics worker did not start")
	}
	camera.ProcessDevPDU(3, []byte{2, 17, 0})
	synctest.Wait()
	return s, func() {
		t.Helper()
		synctest.Wait()
		camera.SendSample([]byte{0x44})
		synctest.Wait()
		if stops != 1 || samples != 1 {
			t.Errorf("after teardown: camera stops %d, samples %d, want one each", stops, samples)
		}
		if graphicsWorkers(t) != workers {
			t.Error("graphics worker still running after teardown")
		}
	}
}

// TestResetForReconnect clears every negotiated value, handler, cache
// and the connection, closes the handlers that hold devices or
// goroutines, and keeps what the next connection needs: the
// auto-reconnect cookie, the client random and the callbacks.
func TestResetForReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, checkStopped := newStreamingSession(t)
		c := s.c
		c.resetForReconnect()
		checkStopped()

		if _, err := s.server.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Errorf("the server's end reads %v, want EOF", err)
		}
		for name, cleared := range map[string]bool{
			"transport":            c.conn == nil && c.tlsConn == nil && c.tpktConn == nil && c.crypto == nil,
			"protocol":             c.selectedProtocol == 0 && c.tlsMinVersion == 0 && c.tlsMaxVersion == 0 && c.credsspVersion == 0,
			"requested protocols":  c.requestedProtocols == 0,
			"extended client data": !c.extendedClientData,
			"user channel":         c.userChannelID == 0, "I/O channel": c.ioChannelID == 0,
			"channel IDs": c.channelIDs == nil, "channel names": c.channelNames == nil,
			"channel map": c.channelMap == nil, "channel options": c.channelOpts == nil,
			"channel handlers": c.channelHandlers == nil,
			"server data":      c.serverCore == nil && c.serverSec == nil,
			"share":            c.shareID.Load() == 0 && c.serverCaps == 0,
			"drawing depth":    c.serverBpp == int(c.opts.Depth),
			"reassembly":       c.vcReassembly == nil && c.vcReassemblyTotal == 0,
			"pending resize":   !c.pendingResize.pending(),
			"dvc":              c.dvc == nil, "clipboard": c.clipHandler == nil, "display": c.dispHandler == nil,
			"audio": c.rdpsndHandler == nil && c.audinHandler == nil, "graphics": c.egfxHandler == nil,
			"camera": c.rdpecamHandler == nil, "devices": c.rdpdrHandler == nil, "USB": c.urbdrcHandler == nil,
			"fragments":      len(c.fragBuf) == 0 && cap(c.fragBuf) == 64 && c.fragCode == 0,
			"decompressor":   c.mppcDecomp == (mppc.Decompressor{}),
			"orders":         c.orderState == orders.InitialState(),
			"glyphs":         c.glyphCache.Get(0, 0) == nil,
			"bitmaps":        c.bitmapCache.Get(0, 1) == nil,
			"brushes":        c.brushCache.Get(2) == nil,
			"pointers":       c.pointerCache[5] == nil,
			"screen":         c.framebuf == nil && c.scrBltBuf == nil,
			"receive loop":   c.receiveLoopDone == nil,
			"state":          c.State() == StateDisconnected,
			"open":           !c.closed,
			"USB device":     s.usb.closed == 1,
			"drive":          openFiles(t, s.drive) <= 0,
			"auto-reconnect": c.arcCookie == s.cookie && c.clientRandom == [32]byte{1},
			"callbacks":      c.onBitmap != nil,
		} {
			if !cleared {
				t.Errorf("%s not reset as expected", name)
			}
		}
		select {
		case <-c.done:
			t.Error("the new done channel is closed")
		default:
		}
		if c.done == s.done {
			t.Error("done channel not replaced")
		}
	})
}

// TestCloseStopsHandlers closes the graphics, camera, USB and device
// handlers when the application closes the client.
func TestCloseStopsHandlers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, checkStopped := newStreamingSession(t)
		if err := s.c.Close(); err != nil {
			t.Fatal(err)
		}
		checkStopped()
		if s.usb.closed != 1 || openFiles(t, s.drive) > 0 {
			t.Fatalf("USB device closed %d times, %d files open on the drive", s.usb.closed, openFiles(t, s.drive))
		}
	})
}

// TestCloseWakesClipboardWait closes the handlers while a paste waits
// for the server to acknowledge a Format List it never answers: the
// wait ends with cliprdr.ErrClosed instead of running out its time.
func TestCloseWakesClipboardWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := captureClient()
		c.log, c.logPdu = discardLogger, discardLogger
		h := cliprdr.NewHandler(func([]byte) error { return nil }, discardLogger)
		h.ProcessPDU([]byte{0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}) // Monitor Ready: a list goes out
		c.clipHandler = h
		done := make(chan error, 1)
		go func() { done <- c.WaitClipboardAck(time.Hour) }()
		synctest.Wait()
		c.closeHandlers()
		if err := <-done; !errors.Is(err, cliprdr.ErrClosed) {
			t.Errorf("the wait ended with %v, want cliprdr.ErrClosed", err)
		}
	})
}

// TestReconnectDrawingDepth draws one OpaqueRect after a reconnect. When
// the new server gives no color depth, the pixel is the one a fresh client
// draws at the requested depth, not the one at the depth the old
// connection agreed; when it gives a depth of its own, the client draws
// at that one.
func TestReconnectDrawingDepth(t *testing.T) {
	newDepthClient := func(depth uint16) *Client {
		opts := DefaultOptions()
		opts.Host, opts.Depth = "example.invalid", depth
		c, err := NewClient(opts)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	// The server's color 0x00001f is red at 24 and 32 bpp and blue at 16.
	draw := func(c *Client) [4]byte {
		c.framebuf = NewFramebuffer(1, 1)
		s := orders.InitialState()
		s.OpaqueRect = orders.OpaqueRectState{Width: 1, Height: 1, ColorR: 0x1f}
		c.executeOrder(&s, &orders.Order{Type: orders.OrderOpaqueRect})
		return [4]byte(c.framebuf.Pixels[:4])
	}
	offer := func(c *Client, bpp uint16) {
		if bpp != 0 {
			c.applyServerBitmap(binary.LittleEndian.AppendUint16(nil, bpp))
		}
	}
	for _, tc := range []struct {
		requested, old, next uint16 // next 0: the new server gives no depth
	}{
		{32, 16, 0}, {16, 32, 0}, {32, 24, 16},
	} {
		want := newDepthClient(tc.requested)
		offer(want, tc.next)
		before := newDepthClient(tc.requested)
		offer(before, tc.old)
		if draw(before) == draw(want) {
			t.Fatalf("%+v: the color draws %v at the old and the new depth alike", tc, draw(want))
		}
		c := newDepthClient(tc.requested)
		offer(c, tc.old)
		c.clearConnection()
		offer(c, tc.next)
		if got := draw(c); got != draw(want) {
			t.Errorf("%+v: after the reconnect the pixel is %v, want %v as on a fresh client", tc, got, draw(want))
		}
	}
}
