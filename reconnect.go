package rdp

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	mathrand "math/rand/v2"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/caps"
	"github.com/frostedpinecone/gopher-rdp/protocol/mppc"
	"github.com/frostedpinecone/gopher-rdp/protocol/orders"
	"github.com/frostedpinecone/gopher-rdp/protocol/sec"
	"github.com/frostedpinecone/gopher-rdp/util"
)

// reconnect replaces a lost connection or one retired by a resize. A
// failed attempt closes its transport but leaves the retry decision to
// the caller.
func (c *Client) reconnect() error {
	c.resetForReconnect()
	if err := c.lifetime.Err(); err != nil {
		return err
	}
	err := c.connect()
	if err != nil {
		c.closeTransport()
	}
	return err
}

// resetForReconnect closes network connections and resets negotiated state,
// preparing the client for a fresh attempt. Callbacks, the
// auto-reconnect cookie and reusable buffers are preserved.
func (c *Client) resetForReconnect() {
	// Mark disconnected first so new Send* calls return ErrNotConnected.
	c.setState(StateDisconnected)
	c.closeTransport()
	c.waitForReceiver()
	// Retire both timers before replacing done. A late heartbeat from
	// the previous connection must not disconnect the next one.
	c.timers.Wait()
	c.clearConnection()
	c.closeHandlers()
	c.clearHandlers()
	c.clearDrawing()

	c.receiveLoopDone = nil
	c.closeMu.Lock()
	if !c.closed {
		c.done = make(chan struct{})
	}
	c.closeMu.Unlock()
}

// clearConnection forgets the connection and what was negotiated on it:
// the security protocol, channels, server data and the share.
func (c *Client) clearConnection() {
	// The transport is closed. Let any old display write finish before
	// its handler could send on the replacement connection.
	c.resizeMu.Lock()
	c.closeMu.Lock()
	c.conn = nil
	c.ackErr = nil
	c.takePendingResize()
	c.closeMu.Unlock()
	c.resizeMu.Unlock()

	// Take writeMu to wait for any in-flight sendDataPDU/sendChannelData
	// to finish, then zero the fields they read.
	c.writeMu.Lock()
	c.ended++
	c.tlsConn = nil
	c.tpktConn = nil
	c.crypto = nil
	c.userChannelID = 0
	c.ioChannelID = 0
	c.channelMap = nil
	c.channelOpts = nil
	c.writeMu.Unlock()

	c.requestedProtocols = 0
	c.selectedProtocol = 0
	c.extendedClientData = false
	c.tlsMinVersion = 0
	c.tlsMaxVersion = 0
	c.credsspVersion = 0
	c.channelIDs = nil
	c.channelNames = nil
	c.channelHandlers = nil
	c.vcReassembly = nil
	c.vcReassemblyTotal = 0
	c.stats.pipeline, c.stats.updates = frameClock{}, frameClock{}
	c.serverCore = nil
	c.serverSec = nil
	c.shareID.Store(0)
	c.serverCaps = 0
	// The next server may give no color depth; until one does, draw at
	// the requested depth, as a fresh client does.
	c.serverBpp = int(c.opts.Depth)
}

// closeHandlers stops the channel handlers that hold goroutines, files
// or devices: the graphics pipeline, the camera, USB and device
// redirection.
func (c *Client) closeHandlers() {
	if clip := loadHandler(c, &c.clipHandler); clip != nil {
		clip.Close()
	}
	if gfx := loadHandler(c, &c.egfxHandler); gfx != nil {
		gfx.Close()
	}
	if camera := loadHandler(c, &c.rdpecamHandler); camera != nil {
		camera.Stop()
	}
	if usb := loadHandler(c, &c.urbdrcHandler); usb != nil {
		usb.Close()
	}
	if devices := loadHandler(c, &c.rdpdrHandler); devices != nil {
		devices.Close()
	}
}

// clearHandlers drops every channel handler; the next connection
// creates its own.
func (c *Client) clearHandlers() {
	c.handlerMu.Lock()
	defer c.handlerMu.Unlock()
	if c.clipHandler != nil {
		c.clipState = c.clipHandler.State()
	}
	c.dvc = nil
	c.egfxHandler = nil
	c.clipHandler = nil
	c.dispHandler = nil
	c.rdpsndHandler = nil
	c.audinHandler = nil
	c.rdpecamHandler = nil
	c.rdpdrHandler = nil
	c.urbdrcHandler = nil
}

// clearDrawing resets the decoders, caches and screen that the server
// fills during a session.
func (c *Client) clearDrawing() {
	c.fragBuf = c.fragBuf[:0]
	c.fragCode = 0
	c.mppcDecomp = mppc.Decompressor{}
	c.orderState = orders.InitialState()
	c.glyphCache = orders.GlyphCache{}
	c.pointerCache = [caps.PointerCacheSize]*PointerUpdate{}
	c.resetPointer()
	// Viewers read the screen from other goroutines under framebufMu.
	c.framebufMu.Lock()
	c.framebuf = nil
	c.framebufMu.Unlock()
	c.bitmapCache.Reset()
	c.brushCache.Reset()
	c.scrBltBuf = nil
}

// mayReconnect keeps explicit refusals and redirects out of the retry
// loop, whether they arrived on the old connection or during setup.
func (c *Client) mayReconnect(err error) bool {
	if errors.Is(err, errMonitorUnsupported) || errors.Is(err, ErrSecurityRequestChanged) {
		return false
	}
	return !errors.Is(err, ErrDisconnected) && !errors.Is(err, ErrServerRedirect) && c.mayRetryAuth(err)
}

// Reconnect backoff: an attempt waits a random time in the second half
// of a window that doubles from the first to the last, so that clients
// that lost the same server spread out.
const (
	reconnectFirstWindow = time.Second      // window before attempt 1
	reconnectLastWindow  = 30 * time.Second // largest window
)

// reconnectDelay returns the wait before an attempt, counted from 1.
// random returns a value in [0, n), as [mathrand.Int64N] does.
func reconnectDelay(attempt int, random func(n int64) int64) time.Duration {
	window := reconnectFirstWindow
	for i := 1; i < attempt && window < reconnectLastWindow; i++ {
		window *= 2
	}
	half := min(window, reconnectLastWindow) / 2
	return half + time.Duration(random(int64(half)+1))
}

// reconnectLoop retries a lost connection until an attempt succeeds, a
// refusal or Close ends recovery, or the attempts run out. cause is
// why the connection was lost.
func (c *Client) reconnectLoop(cause error) {
	limit := c.opts.MaxReconnectAttempts
	for attempt := 1; limit == 0 || attempt <= limit; attempt++ {
		delay := reconnectDelay(attempt, mathrand.Int64N)
		c.log.LogAttrs(context.Background(), slog.LevelWarn, "reconnecting", slog.Int("attempt", attempt),
			slog.Int("limit", limit), slog.Duration("delay", delay))
		if fn := loadCallback(c, &c.onReconnectTry); fn != nil && c.lifetime.Err() == nil {
			fn(ReconnectAttempt{Number: attempt, Limit: limit, Delay: delay, Err: cause})
		}
		select {
		case <-c.lifetime.Done():
			c.failReconnect(context.Canceled)
			return
		case <-time.After(delay):
		}
		err := c.reconnect()
		if err == nil {
			return // startSession already handed off to the new reader.
		}
		if c.lifetime.Err() != nil || !c.mayReconnect(err) {
			c.failReconnect(err)
			return
		}
		// Release a failed attempt before sleeping. Otherwise a waiter
		// can be stranded on its channel when the next one replaces it.
		c.closeMu.Lock()
		c.setState(StateDisconnected)
		c.closeDone()
		c.closeMu.Unlock()
		c.closeHandlers()
		c.clearHandlers()
		c.log.LogAttrs(context.Background(), slog.LevelError, "reconnect attempt failed", slog.Int("attempt", attempt), slog.Any("err", err))
		cause = err
	}
	c.failReconnect(fmt.Errorf("%w after %d attempts: %w", ErrReconnectFailed, limit, cause))
}

// failReconnect ends recovery. If Close interrupted a pending reconnect,
// only this worker can release the handlers without racing the reader.
func (c *Client) failReconnect(err error) {
	c.closeMu.Lock()
	c.reconnecting = false
	if c.closed {
		c.closeMu.Unlock()
		c.waitForReceiver()
		c.closeHandlers()
		return
	}
	c.endSession(err)
	c.closeMu.Unlock()
	c.closeHandlers()
	if fn := loadCallback(c, &c.onDisconnect); fn != nil {
		fn(err)
	}
}

// notifyReconnecting orders consecutive loss and recovery callbacks even
// when a new connection drops while OnReconnected is still running.
func (c *Client) notifyReconnecting() {
	if c.announced != nil {
		<-c.announced
	}
	if fn := loadCallback(c, &c.onReconnecting); fn != nil && c.lifetime.Err() == nil {
		fn()
	}
}

// resizeViaReconnect replaces the connection claimed by the resize timer.
func (c *Client) resizeViaReconnect() {
	// Stop dispatching updates before notifying the viewer.
	c.closeTransport()
	c.waitForReceiver()

	c.notifyReconnecting()
	if err := c.reconnect(); err != nil {
		c.failReconnect(err)
	}
}

// handleDisconnect is called when the connection is lost.
// Server-initiated disconnects (logoff, admin kick) are not retried.
// If auto-reconnect is enabled and the disconnect was unexpected (I/O error,
// heartbeat timeout), it starts a reconnect loop; otherwise it calls the
// onDisconnect callback.
func (c *Client) handleDisconnect(err error) {
	c.disconnect(err, nil)
}

// disconnect claims a loss once. A failed write can be reported after
// the reader already lost the connection and even after its replacement
// started. Only the writer's own connection can be ended by that failure.
func (c *Client) disconnect(err error, failedWrite <-chan struct{}) {
	c.closeMu.Lock()
	if c.closed || c.reconnecting || failedWrite != nil && failedWrite != c.done {
		c.closeMu.Unlock()
		return
	}

	if c.opts.AutoReconnect && c.mayReconnect(err) {
		c.reconnecting = true
		c.setState(StateDisconnected)
		c.closeDone()
		conn := c.conn
		c.closeMu.Unlock()
		// Nothing the lost connection sends reaches the viewer after the
		// loss: closing its socket ends the reader's next read. The TLS
		// layer closes in resetForReconnect, without waiting to write to
		// a server that stopped answering.
		if conn != nil {
			c.logCloseError(conn.Close())
		}
		c.notifyReconnecting()
		go c.reconnectLoop(err)
		return
	}

	c.endSession(err)
	c.closeMu.Unlock()
	if failedWrite != nil {
		// The stream can contain half a packet. Do not write a TLS alert.
		c.logCloseError(c.conn.Close())
	} else {
		c.closeTransport()
	}
	// A loss detected outside the reader must interrupt its socket and
	// queue waits before joining any dispatch in progress.
	if failedWrite != nil || errors.Is(err, ErrHeartbeatTimeout) {
		c.waitForReceiver()
	}
	if c.announced != nil {
		<-c.announced
	}
	c.closeHandlers()
	if fn := loadCallback(c, &c.onDisconnect); fn != nil {
		fn(err)
	}
}

// handleSaveSessionInfo processes TS_SAVE_SESSION_INFO_PDU_DATA
// (MS-RDPBCGR 2.2.10.1.1). Extracts auto-reconnect cookie from
// TS_LOGON_INFO_EXTENDED when present.
func (c *Client) handleSaveSessionInfo(data []byte) {
	if len(data) < 4 {
		return
	}
	infoType := binary.LittleEndian.Uint32(data[0:4])
	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "Save Session Info", util.Hex8("infoType", infoType))

	const infoTypeLogonExtended uint32 = 3
	if infoType != infoTypeLogonExtended {
		return
	}

	// TS_LOGON_INFO_EXTENDED: length(2) + fieldsPresent(4) + fields...
	rest := data[4:]
	if len(rest) < 6 {
		return
	}
	// skip length(2)
	fieldsPresent := binary.LittleEndian.Uint32(rest[2:6])
	off := 6

	const logonExAutoReconnectCookie uint32 = 1
	if fieldsPresent&logonExAutoReconnectCookie == 0 {
		return
	}

	// TS_LOGON_INFO_FIELD: cbFieldData(4) + fieldData(variable)
	if off+4 > len(rest) {
		return
	}
	off += 4 // skip cbFieldData

	// ARC_SC_PRIVATE_PACKET: cbLen(4) + version(4) + logonId(4) + arcRandomBits(16) = 28
	if off+28 > len(rest) {
		return
	}
	arcLen := binary.LittleEndian.Uint32(rest[off:])
	if arcLen != 28 {
		c.logPdu.LogAttrs(context.Background(), slog.LevelWarn, "invalid ARC_SC_PRIVATE_PACKET length", slog.Int("len", int(arcLen)))
		return
	}
	version := binary.LittleEndian.Uint32(rest[off+4:])
	if version != 1 {
		c.logPdu.LogAttrs(context.Background(), slog.LevelWarn, "unsupported ARC_SC_PRIVATE_PACKET version", slog.Int("version", int(version)))
		return
	}

	arc := &sec.AutoReconnectCookie{
		LogonID: binary.LittleEndian.Uint32(rest[off+8:]),
	}
	copy(arc.ServerRandom[:], rest[off+12:off+28])
	arc.ClientRandom = c.clientRandom

	c.arcCookie = arc
	c.logPdu.LogAttrs(context.Background(), slog.LevelInfo, "saved auto-reconnect cookie", slog.Int("logonID", int(arc.LogonID)))
}
