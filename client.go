// Package rdp implements a Remote Desktop Protocol client in Go.
//
// Start with [DefaultOptions], set [Options.Host] and choose a connection
// policy. The default TLS configuration skips certificate verification.
// Use [Options.RequireNLA] and [Options.VerifyPeerCertificate] together
// when the application requires NLA and a verified server identity.
//
// [NewClient] validates the options without connecting. Register callbacks
// such as [Client.OnBitmap] before calling [Client.Connect]. Handle input
// and display updates in the application, and release the connection with
// [Client.Close]. See [Client.Done] for reconnection semantics.
package rdp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	mathrand "math/rand/v2"
	"net"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/audin"
	"github.com/frostedpinecone/gopher-rdp/protocol/ber"
	"github.com/frostedpinecone/gopher-rdp/protocol/caps"
	"github.com/frostedpinecone/gopher-rdp/protocol/cliprdr"
	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
	"github.com/frostedpinecone/gopher-rdp/protocol/dvc"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
	"github.com/frostedpinecone/gopher-rdp/protocol/fastpath"
	"github.com/frostedpinecone/gopher-rdp/protocol/lic"
	"github.com/frostedpinecone/gopher-rdp/protocol/mcs"
	"github.com/frostedpinecone/gopher-rdp/protocol/mppc"
	"github.com/frostedpinecone/gopher-rdp/protocol/nla"
	"github.com/frostedpinecone/gopher-rdp/protocol/nscodec"
	"github.com/frostedpinecone/gopher-rdp/protocol/orders"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/frostedpinecone/gopher-rdp/protocol/pointer"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpdr"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpecam"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpsnd"
	"github.com/frostedpinecone/gopher-rdp/protocol/rle"
	"github.com/frostedpinecone/gopher-rdp/protocol/sec"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
	"github.com/frostedpinecone/gopher-rdp/protocol/urbdrc"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
	"github.com/frostedpinecone/gopher-rdp/util"
)

// ConnectionState represents the current state of the RDP connection
type ConnectionState int

// Connection states, in the order a connection passes through them.
const (
	// StateDisconnected means no connection is open.
	StateDisconnected ConnectionState = iota
	// StateConnecting means the TCP connection is being opened.
	StateConnecting
	// StateX224Negotiation means the security protocol is being negotiated.
	StateX224Negotiation
	// StateTLSHandshake means the TLS handshake is running.
	StateTLSHandshake
	// StateCredSSPAuth means NLA (CredSSP) authentication is running.
	StateCredSSPAuth
	// StateMCSConnect means MCS connection and channel setup is running.
	StateMCSConnect
	// StateSecurityExchange means standard RDP security keys are exchanged.
	StateSecurityExchange
	// StateLicensing means the licensing exchange is running.
	StateLicensing
	// StateCapabilities means capabilities are being exchanged.
	StateCapabilities
	// StateFinalization means the connection is being finalized.
	StateFinalization
	// StateConnected means the session is running.
	StateConnected
)

// String returns a human-readable state name
func (s ConnectionState) String() string {
	names := []string{
		"Disconnected",
		"Connecting",
		"X.224 Negotiation",
		"TLS Handshake",
		"CredSSP Auth",
		"MCS Connect",
		"Security Exchange",
		"Licensing",
		"Capabilities",
		"Finalization",
		"Connected",
	}
	if int(s) < len(names) {
		return names[s]
	}
	return fmt.Sprintf("Unknown(%d)", s)
}

// BitmapUpdate represents a screen update from the server
type BitmapUpdate struct {
	X            int    // X position
	Y            int    // Y position
	Width        int    // Bitmap width
	Height       int    // Bitmap height
	BitsPerPixel int    // Color depth
	IsCompressed bool   // Whether Data is RLE-compressed
	TopDown      bool   // True for EGFX (top-down); false for legacy (bottom-up)
	Data         []byte // Raw pixel data (may be RLE-compressed)
}

// Pointer update types for PointerUpdate.Type
const (
	PointerNull    byte = 0 // Hide cursor
	PointerDefault byte = 1 // Restore default OS cursor
	PointerShape   byte = 2 // New cursor shape (Data contains RGBA)
	PointerCached  byte = 3 // Use cached cursor by CacheIndex
)

// PointerUpdate represents a cursor shape change from the server.
type PointerUpdate struct {
	Type       byte   // PointerNull, PointerDefault, PointerShape, or PointerCached
	CacheIndex uint16 // Cache slot index
	HotSpotX   uint16 // Hotspot X offset
	HotSpotY   uint16 // Hotspot Y offset
	Width      uint16 // Cursor width
	Height     uint16 // Cursor height
	Data       []byte // Top-down RGBA pixel data (only for PointerShape)
}

// Client is an RDP client connection
type Client struct {
	opts    *Options
	log     *slog.Logger
	logTpkt *slog.Logger
	logNla  *slog.Logger
	logX224 *slog.Logger
	logMcs  *slog.Logger
	logSec  *slog.Logger
	logLic  *slog.Logger
	logPdu  *slog.Logger
	logFp   *slog.Logger
	logPtr  *slog.Logger
	state   ConnectionState
	stateMu sync.RWMutex

	// Network
	dialContext func(context.Context, string, string) (net.Conn, error)
	conn        net.Conn // replace under closeMu so Close can interrupt a reconnect
	tpktConn    *tpkt.Conn
	tlsConn     *tls.Conn
	writeMu     sync.Mutex // serializes all outgoing writes

	// Negotiated parameters
	selectedProtocol uint32
	tlsMinVersion    uint16        // override for TLS version probing; 0 = default
	tlsMaxVersion    uint16        // override for TLS version probing; 0 = default
	credsspVersion   int           // CredSSP version to advertise; 0 = use MaxCredSSPVersion
	setupTimeout     time.Duration // limit for dialing and for the TLS handshake
	setupLimit       time.Duration // limit for a whole connection attempt
	setupDeadline    time.Time     // when the current attempt gives up

	// MCS/GCC parameters
	userChannelID   uint16
	ioChannelID     uint16
	channelIDs      []uint16
	channelNames    []string                        // ordered, matching channelIDs indices
	channelMap      map[uint16]string               // channelID → name (built after MCS Connect)
	channelOpts     map[uint16]uint32               // channelID → channel options
	channelHandlers map[string]func(uint16, []byte) // name → handler
	serverCore      *mcs.ServerCoreData
	serverSec       *mcs.ServerSecurityData

	// Standard RDP Security (nil when using TLS)
	crypto *sec.RDPCrypto

	// Auto-reconnect cookie (MS-RDPBCGR 5.5)
	arcCookie    *sec.AutoReconnectCookie // set when server sends ARC_SC_PRIVATE_PACKET
	clientRandom [32]byte                 // preserved for HMAC verifier on reconnect

	// handlerMu guards the channel handlers that public methods read
	// (clipboard, graphics, audio input, camera and display control)
	// against the connection that creates them and the reconnect that
	// clears them. See [loadHandler].
	handlerMu sync.RWMutex

	// Dynamic virtual channels (DRDYNVC)
	dvc          *dvc.Handler
	onDynChannel func(name string, ch *dvc.DynChannel)

	// Clipboard (MS-RDPECLIP)
	clipHandler *cliprdr.Handler
	clipState   cliprdr.State // what a reconnect carries into the next handler

	// RDPGFX graphics pipeline (MS-RDPEGFX)
	egfxHandler *egfx.Handler

	// Audio output (MS-RDPSND)
	rdpsndHandler *rdpsnd.Handler

	// Audio input (MS-RDPEAI)
	audinHandler *audin.Handler

	// Webcam redirection (MS-RDPECAM)
	rdpecamHandler *rdpecam.Handler

	// Disk drive redirection (MS-RDPEFS)
	rdpdrHandler *rdpdr.Handler

	// USB redirection (MS-RDPEUSB)
	urbdrcHandler *urbdrc.Handler

	// Display control (MS-RDPEDISP)
	dispHandler *disp.Handler
	// pendingResize is the latest resize waiting for the display channel.
	// resizeMu guards it with the readiness check and the saved size, and
	// is held while it is flushed, so a resize requested meanwhile follows.
	pendingResize resizeRequest
	resizeMu      sync.Mutex
	connectedAt   time.Time // when the current connection was established

	// Share session
	shareID    atomic.Uint32
	serverCaps uint32 // bitfield of cap types advertised by server (bit N = type N)
	serverBpp  int    // server's advertised color depth (15, 16, 24, 32)
	// serverInputFlags holds the input flags of the server's Input
	// Capability Set, which SendMouseX and SendMouseWheel read from
	// viewer goroutines.
	serverInputFlags atomic.Uint32
	// desktopChanged reports that the last Demand Active gave another
	// desktop size than the session had.
	desktopChanged bool

	// Reusable send buffer (zero allocs in steady state)
	sendBuf []byte

	// MPPC bulk data decompression (MS-RDPBCGR 3.1.8.4.1/3.1.8.4.2)
	mppcDecomp mppc.Decompressor

	// Reusable decompression buffer for RLE bitmap data
	decompBuf []byte

	// Reusable BitmapUpdate for EGFX callbacks (avoids per-call allocation)
	egfxBitmapUpdate BitmapUpdate

	// Reusable planes buffer for NSCodec decompression
	nscodecBuf []byte

	// GDI drawing orders
	orderState     orders.DecoderState // value — avoid alloc
	glyphCache     orders.GlyphCache   // value — avoid alloc
	glyphRenderBuf []byte              // reusable pixel buffer
	polyDeltaBuf   []int               // reusable delta buffer for Polyline
	clipActive     bool                // true when the order has bounds
	clipLeft       int                 // clip rectangle (inclusive bounds)
	clipTop        int
	clipRight      int
	clipBottom     int

	// Framebuffer and bitmap cache
	framebufMu     sync.RWMutex             // protects framebuf during resize vs external reads
	framebuf       *Framebuffer             // client-side screen buffer (bottom-up BGRX)
	scrBltBuf      []byte                   // reusable scratch: ScrBlt source, read-back updates
	bitmapCache    orders.BitmapCache       // bitmap cache (3 caches, value type)
	brushCache     orders.BrushCache        // brush cache (64 entries, value type)
	desktopSaveBuf *orders.DesktopSaveCache // desktop save cache for SaveBitmap orders

	// Pointer (cursor) cache and conversion buffer
	pointerCache [caps.PointerCacheSize]*PointerUpdate // the size the client advertises
	pointerBuf   []byte                                // reusable RGBA conversion buffer

	// Virtual channel reassembly (chunked VC data from server)
	vcReassembly      map[uint16]channelMessage // channelID → unfinished message
	vcReassemblyTotal int                       // declared bytes of all unfinished messages

	// Fast-path fragment reassembly
	fragBuf  []byte // reusable reassembly buffer (grows, reset via fragBuf[:0])
	fragCode byte   // update Code of the in-progress fragment sequence

	// Callbacks (protected by cbMu — use load*/On* methods, not direct access)
	cbMu              sync.RWMutex
	onBitmap          func(*BitmapUpdate)
	onStridedBitmap   func(x, y, w, h int, data []byte, stride int)
	onH264Frame       func(*egfx.H264Frame) // H.264 pass-through callback
	onBeginPaint      func()                // called before batch of display updates
	onEndPaint        func()                // called after batch of display updates
	paintDepth        int                   // nesting depth of beginPaint calls
	paintEnd          func()                // the end paired with the open batch's begin
	onPointer         *pointerListener      // the OnPointer callback, nil when none is set
	pointer           *PointerUpdate        // the current pointer, nil before the first and after the session
	onResize          func(width, height int)
	onDisconnect      func(error)
	onReconnecting    func()
	onReconnectTry    func(ReconnectAttempt)
	onReconnected     func()
	onClipboardUpdate func(hasText, hasImage bool)
	// clipUnreported holds a remote copy that found no OnClipboardUpdate
	// callback, for the callback set next; a local copy drops it.
	clipUnreported    *clipFormats
	onClipboardText   func(text string)
	onClipboardImage  func(pngData []byte)
	onAudioData       func(*rdpsnd.AudioSample)
	onAudioClose      func()
	onAudioInputOpen  func(audin.AudioFormat)
	onAudioInputClose func()

	// Audio input silence fill — keeps the AUDIO_INPUT DVC alive while
	// the browser mic permission prompt is pending.
	silenceMu   sync.Mutex
	silenceStop chan struct{}

	// Heartbeat: last time we received any data from server (unix nanos)
	lastReceived atomic.Int64

	// Control
	lifetime        context.Context // canceled on final shutdown, survives individual connections
	cancel          context.CancelFunc
	done            chan struct{}
	receiveLoopDone chan struct{} // closed when receiveLoop exits
	// readerDone is the done channel of the session the reader serves.
	// startSession sets it before starting the reader, which reads it
	// without closeMu: Close holds that lock while closing the socket.
	readerDone      chan struct{}
	announced       chan struct{} // closed after announcing the new connection
	timers          sync.WaitGroup
	closeMu         sync.Mutex
	closed          bool  // read under closeMu or stateMu, written under both
	disconnectCause error // guarded by stateMu, fixed before SessionDone closes
	reconnecting    bool  // true until a replacement is installed or recovery fails
}

// NewClient validates opts and retains the pointer for the session.
// Validation may fill in defaults. Set the host before calling NewClient
// and avoid changing opts while the client is using it.
func NewClient(opts *Options) (*Client, error) {
	if opts == nil {
		opts = DefaultOptions()
	}

	if err := opts.Validate(); err != nil {
		return nil, err
	}

	lifetime, cancel := context.WithCancel(context.Background())
	return &Client{
		opts:         opts,
		lifetime:     lifetime,
		cancel:       cancel,
		dialContext:  (&net.Dialer{}).DialContext,
		setupTimeout: defaultSetupTimeout,
		setupLimit:   defaultSetupLimit,
		log:          opts.Logger.With("component", "RDP"),
		logTpkt:      opts.Logger.With("component", "TPKT"),
		logNla:       opts.Logger.With("component", "NLA"),
		logX224:      opts.Logger.With("component", "X224"),
		logMcs:       opts.Logger.With("component", "MCS"),
		logSec:       opts.Logger.With("component", "SEC"),
		logLic:       opts.Logger.With("component", "LIC"),
		logPdu:       opts.Logger.With("component", "PDU"),
		logFp:        opts.Logger.With("component", "FASTPATH"),
		logPtr:       opts.Logger.With("component", "POINTER"),
		done:         make(chan struct{}),
		serverBpp:    int(opts.Depth), // default to requested depth, updated by server bitmap cap

		orderState: orders.InitialState(),
	}, nil
}

// Connect dials the server and blocks through session negotiation, for
// at most a minute. On success the client receives updates in the
// background.
// An initial failure ends the session and is returned directly.
func (c *Client) Connect() error {
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return net.ErrClosed
	}
	c.setState(StateConnecting)
	c.closeMu.Unlock()
	c.setupDeadline = time.Now().Add(c.setupLimit)
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "connecting",
		slog.String("addr", net.JoinHostPort(c.opts.Host, strconv.Itoa(c.opts.Port))))
	if err := c.redial(); err != nil {
		c.abortConnect()
		return fmt.Errorf("%w: %w", ErrConnectionFailed, err)
	}
	if err := c.negotiateSecurity(); err != nil {
		c.abortConnect()
		return err
	}
	if err := c.joinSession(); err != nil {
		c.abortConnect()
		return err
	}
	// The session outlives the setup deadline.
	if err := c.conn.SetDeadline(time.Time{}); err != nil {
		c.abortConnect()
		return fmt.Errorf("%w: %w", ErrConnectionFailed, err)
	}
	return c.startSession()
}

// TLS and CredSSP versions the client pins, newest first, when CredSSP
// or TLS fails with the versions the server prefers.
var (
	tlsProbeVersions     = []uint16{tls.VersionTLS13, tls.VersionTLS12, tls.VersionTLS11, tls.VersionTLS10}
	credsspProbeVersions = []int{6, 3, 2}
)

// defaultSetupTimeout limits dialing and the TLS handshake.
const defaultSetupTimeout = 10 * time.Second

// defaultSetupLimit bounds a whole connection attempt, from dialing to
// the end of finalization, with room for a slow domain controller or
// license server and for the version probes.
const defaultSetupLimit = time.Minute

// redial replaces the connection with a new TCP connection to the
// server. The old one, if any, is closed; the server has usually closed
// it already. The new one carries the attempt's setup deadline.
func (c *Client) redial() error {
	if c.conn != nil {
		c.logCloseError(c.conn.Close())
	}
	deadline := time.Now().Add(c.setupTimeout)
	if c.setupDeadline.Before(deadline) {
		deadline = c.setupDeadline
	}
	ctx, cancel := context.WithDeadline(c.lifetime, deadline)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := c.dialContext(ctx, "tcp", net.JoinHostPort(c.opts.Host, strconv.Itoa(c.opts.Port)))
	if err != nil {
		return err
	}
	if err := conn.SetDeadline(c.setupDeadline); err != nil {
		c.logCloseError(conn.Close())
		return err
	}
	// Close may have canceled a dial just as it succeeded.
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	if c.closed {
		c.logCloseError(conn.Close())
		return net.ErrClosed
	}
	c.conn, c.tlsConn = conn, nil
	c.tpktConn = tpkt.NewConn(conn, c.logTpkt)
	return nil
}

// closeTransport closes the TLS layer, which sends close_notify, and the
// TCP connection under it.
func (c *Client) closeTransport() {
	if c.tlsConn != nil {
		c.logCloseError(c.tlsConn.Close())
	}
	if c.conn != nil {
		c.logCloseError(c.conn.Close())
	}
}

// logCloseError records a failure to close the connection, other than
// closing it twice. The connection is gone either way, and a server that
// hung up first makes such failures routine.
func (c *Client) logCloseError(err error) {
	if err != nil && !errors.Is(err, net.ErrClosed) {
		c.log.LogAttrs(context.Background(), slog.LevelDebug, "closing the connection failed", slog.Any("err", err))
	}
}

// abortConnect ends a failed connection attempt. During a reconnect the
// client stays open for the next attempt, but this attempt's connection
// still closes.
func (c *Client) abortConnect() {
	c.closeMu.Lock()
	reconnecting := c.reconnecting
	c.closeMu.Unlock()
	if reconnecting {
		c.closeTransport()
		return
	}
	_ = c.Close() // always nil
}

// negotiateSecurity agrees on a security protocol and, for TLS or NLA,
// completes the TLS handshake and CredSSP authentication.
func (c *Client) negotiateSecurity() error {
	c.setState(StateX224Negotiation)
	if err := c.negotiateX224WithFallback(); err != nil {
		return err
	}
	if c.opts.RequireNLA && c.selectedProtocol != x224.ProtocolHybrid {
		return fmt.Errorf("%w: server did not select NLA", ErrNegotiationFailed)
	}
	if c.selectedProtocol == x224.ProtocolRDP {
		return nil
	}
	c.setState(StateTLSHandshake)
	err := c.upgradeTLS()
	if c.selectedProtocol != x224.ProtocolHybrid {
		return err
	}
	return c.authenticateNLA(err)
}

// authenticateNLA runs CredSSP over the connection the first TLS
// handshake opened, or counts that handshake's failure as the first
// attempt. Some servers fail at particular TLS or CredSSP versions, so
// failures retry over pinned versions. When every attempt fails and NLA
// is optional, the client reconnects with TLS alone.
func (c *Client) authenticateNLA(tlsErr error) error {
	err := tlsErr
	if err == nil {
		err = c.credsspAuth()
	}
	if err != nil && c.mayRetryAuth(err) {
		err = c.probeCredSSP(err)
	}
	if err == nil || !c.mayRetryAuth(err) || c.opts.RequireNLA {
		return err
	}
	c.log.LogAttrs(context.Background(), slog.LevelWarn, "all CredSSP attempts failed, falling back to TLS-only",
		slog.Any("lastError", err))
	return c.fallbackToTLS(err)
}

// mayRetryAuth applies the same certificate and credential policy to
// version probes, TLS fallback and subsequent automatic reconnects.
func (c *Client) mayRetryAuth(err error) bool {
	if errors.Is(err, errCertificateRejected) {
		return false
	}
	if errors.Is(err, nla.ErrCredentialsFatal) {
		return false
	}
	return !c.opts.SingleAuthAttempt || !errors.Is(err, nla.ErrCredentialsSent)
}

// probeCredSSP retries CredSSP on a new connection for each TLS version
// from 1.3 down and each CredSSP version from 6 down. It stops at the
// first success or at an error that forbids another attempt, and skips
// the rest of a TLS version whose handshake fails. err is the result
// so far, returned when no attempt replaces it.
func (c *Client) probeCredSSP(err error) error {
	defer func() { c.credsspVersion = 0 }()
	ctx := context.Background()
	for _, tlsVersion := range tlsProbeVersions {
		name := tls.VersionName(tlsVersion)
		for _, version := range credsspProbeVersions {
			c.log.LogAttrs(ctx, slog.LevelInfo, "retrying CredSSP", slog.String("tls", name), slog.Int("credsspVersion", version))
			if reconnErr := c.reconnectWithTLS(x224.ProtocolSSL|x224.ProtocolHybrid, tlsVersion, tlsVersion); reconnErr != nil {
				if !c.mayRetryAuth(reconnErr) {
					return reconnErr
				}
				c.log.LogAttrs(ctx, slog.LevelDebug, "TLS handshake failed", slog.String("tls", name), slog.Any("error", reconnErr))
				break
			}
			c.credsspVersion = version
			if err = c.credsspAuth(); err == nil || !c.mayRetryAuth(err) {
				return err
			}
		}
	}
	return err
}

// fallbackToTLS reconnects with TLS alone, first with the versions the
// server prefers, then pinned to each version from TLS 1.3 down. Keep
// the CredSSP failure unless a verifier refuses the new connection.
func (c *Client) fallbackToTLS(authErr error) error {
	for _, version := range append([]uint16{0}, tlsProbeVersions...) {
		if version != 0 {
			c.log.LogAttrs(context.Background(), slog.LevelInfo, "retrying TLS-only", slog.String("tls", tls.VersionName(version)))
		}
		if err := c.reconnectWithTLS(x224.ProtocolSSL, version, version); err == nil || !c.mayRetryAuth(err) {
			return err
		}
	}
	return authErr
}

// joinSession runs the MCS, security, licensing, capability and
// finalization phases in order.
func (c *Client) joinSession() error {
	for _, step := range []struct {
		state ConnectionState
		run   func() error
	}{
		{StateMCSConnect, c.mcsConnect},
		{StateMCSConnect, c.mcsErectDomain},
		{StateMCSConnect, c.mcsAttachUser},
		{StateMCSConnect, c.mcsJoinChannels},
		{StateSecurityExchange, c.securityExchange},
		// The Client Info PDU is required for standard RDP security.
		{StateSecurityExchange, c.sendClientInfo},
		{StateLicensing, c.handleLicensing},
		{StateCapabilities, c.handleCapabilitiesExchange},
		{StateFinalization, c.finalizeConnection},
	} {
		c.setState(step.state)
		if err := step.run(); err != nil {
			return err
		}
	}
	return nil
}

// finalizeConnection prepares the drawing state at the size the
// capabilities exchange agreed, then runs finalization. The server may
// draw as soon as it has the Font List, before the Font Map that ends
// finalization, so the framebuffer and caches must exist by then.
func (c *Client) finalizeConnection() error {
	framebuf := NewFramebuffer(int(c.opts.Width), int(c.opts.Height))
	c.framebufMu.Lock()
	c.framebuf = framebuf
	c.framebufMu.Unlock()
	c.bitmapCache.Init([orders.NumBitmapCaches]int{600, 600, 2048, 4096, 2048})
	c.desktopSaveBuf = new(orders.DesktopSaveCache)
	if err := c.handleFinalization(); err != nil {
		return err
	}
	// A server that gave another size than the one requested tells the
	// viewer, as a reactivation does.
	if fn := loadCallback(c, &c.onResize); fn != nil && c.desktopChanged {
		fn(int(c.opts.Width), int(c.opts.Height))
	}
	return nil
}

// startSession starts the receive loop and, when enabled, the heartbeat.
func (c *Client) startSession() error {
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return net.ErrClosed
	}
	// Accept another loss as soon as the reader starts. Only the next
	// notification has to wait for this one. Done closes immediately.
	var announced chan struct{}
	if c.reconnecting {
		c.reconnecting = false
		announced = make(chan struct{})
		c.announced = announced
	}
	done := c.done
	c.connectedAt = time.Now()
	c.setState(StateConnected)

	c.receiveLoopDone = make(chan struct{})
	c.readerDone = done
	go c.receiveLoop()
	if c.opts.HeartbeatTimeout > 0 {
		c.lastReceived.Store(time.Now().UnixNano())
		c.timers.Go(c.keepAliveLoop)
		c.timers.Go(c.heartbeatLoop)
	}
	c.closeMu.Unlock()

	c.log.LogAttrs(context.Background(), slog.LevelInfo, "connection established", slog.String("state", c.State().String()))
	if announced != nil {
		defer close(announced)
		select {
		case <-done: // The connection was lost before it could be announced.
			return nil
		default:
		}
		if fn := loadCallback(c, &c.onReconnected); fn != nil {
			fn()
		}
	}
	return nil
}

// negotiateX224WithFallback tries progressively weaker security protocols:
// TLS+NLA → TLS-only → legacy RDP Security. Each downgrade requires a fresh
// TCP connection because the server closes the socket on negotiation failure.
func (c *Client) negotiateX224WithFallback() error {
	// Protocol sets to try, in order of preference.
	attempts := []struct {
		protos uint32
		label  string
	}{
		{x224.ProtocolSSL | x224.ProtocolHybrid, "TLS+NLA"},
		{x224.ProtocolSSL, "TLS"},
		{x224.ProtocolRDP, "RDP Security"},
	}

	var lastErr error
	for i, a := range attempts {
		if i > 0 && c.opts.RequireNLA {
			return lastErr
		}
		if i > 0 {
			// The server closed the previous connection; open a new one.
			if err := c.redial(); err != nil {
				return fmt.Errorf("%w: reconnect for %s: %w", ErrConnectionFailed, a.label, err)
			}
		}

		err := c.negotiateX224(a.protos)
		if err == nil {
			return nil
		}
		lastErr = err

		// Only retry on negotiation failure; other errors (I/O, parse) are fatal.
		if !errors.Is(err, ErrNegotiationFailed) {
			return err
		}
		c.logX224.LogAttrs(context.Background(), slog.LevelInfo, "protocol rejected, trying fallback",
			slog.String("tried", a.label), slog.Any("err", err))
	}
	return lastErr
}

// negotiateX224 performs a single X.224 connection negotiation attempt with
// the given requested protocols bitmask.
func (c *Client) negotiateX224(requestedProtos uint32) error {
	c.logX224.LogAttrs(context.Background(), slog.LevelDebug, "sending X.224 connection request",
		slog.String("protocols", x224.ProtocolName(requestedProtos)))

	// Build Connection Request with RDP negotiation.
	// Always send Cookie: mstshash= routing token (MS-RDPBCGR 2.2.1.1).
	cookie := c.opts.Cookie
	if cookie == "" {
		cookie = c.opts.Username
	}
	cr := &x224.ConnectionRequest{
		DestRef:         0,
		SrcRef:          0,
		Class:           0,
		Cookie:          cookie,
		SendCookie:      true,
		RequestedProtos: requestedProtos,
	}

	crBytes := cr.Encode()
	if err := c.tpktConn.Write(crBytes); err != nil {
		return fmt.Errorf("failed to send X.224 CR: %w", err)
	}

	resp, err := c.tpktConn.Read()
	if err != nil {
		return fmt.Errorf("failed to read X.224 CC: %w", err)
	}

	cc, err := x224.DecodeConnectionConfirm(c.logX224, resp)
	if err != nil {
		return fmt.Errorf("failed to parse X.224 CC: %w", err)
	}

	if cc.Type == x224.TypeRDPNegFail {
		return fmt.Errorf("%w: %s", ErrNegotiationFailed, x224.FailureReason(cc.FailureCode))
	}

	c.selectedProtocol = cc.SelectedProto
	c.logX224.LogAttrs(context.Background(), slog.LevelDebug, "server selected protocol",
		slog.String("protocol", x224.ProtocolName(c.selectedProtocol)))

	return nil
}

// upgradeTLS upgrades the connection to TLS. The handshake may take as
// long as dialing.
func (c *Client) upgradeTLS() error {
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "upgrading to TLS")

	// RDP servers present self-signed certificates that no CA pool
	// accepts, so Go's chain check stays off. The application decides
	// trust with Options.VerifyPeerCertificate, which VerifyConnection
	// below calls. With NLA the client also sends the password only
	// after the server's pubKeyAuth proves that it knows the password's
	// hash and holds this TLS key.
	tlsConfig := &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // G402: self-signed RDP certificates; trust comes from VerifyPeerCertificate
		ServerName:         c.opts.Host,
		MinVersion:         tls.VersionTLS10, // Some RDP servers only support TLS 1.0
	}

	// Apply version overrides from TLS probing, or cap at 1.2 for CredSSP.
	if c.tlsMinVersion != 0 {
		tlsConfig.MinVersion = c.tlsMinVersion
	}
	if c.tlsMaxVersion != 0 {
		tlsConfig.MaxVersion = c.tlsMaxVersion
	} else if c.selectedProtocol == x224.ProtocolHybrid {
		// Cap TLS at 1.2 when CredSSP/NLA is selected. Some Windows servers
		// fail to process CredSSP over TLS 1.3 (MS-CSSP was designed for 1.2).
		tlsConfig.MaxVersion = tls.VersionTLS12
	}

	if verify := c.opts.VerifyPeerCertificate; verify != nil {
		// Unlike VerifyPeerCertificate, VerifyConnection also runs when a
		// session resumes.
		tlsConfig.VerifyConnection = func(state tls.ConnectionState) error {
			raw := make([][]byte, len(state.PeerCertificates))
			for i, cert := range state.PeerCertificates {
				raw[i] = cert.Raw
			}
			if err := verify(raw); err != nil {
				return fmt.Errorf("%w: %w", errCertificateRejected, err)
			}
			return nil
		}
	}

	tlsConn := tls.Client(c.conn, tlsConfig)
	ctx, cancel := context.WithTimeout(c.lifetime, c.setupTimeout)
	defer cancel()
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return fmt.Errorf("%w: %w", ErrTLSFailed, err)
	}

	c.tlsConn = tlsConn
	c.tpktConn.SetTCPConn(tlsConn)

	state := tlsConn.ConnectionState()
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "TLS handshake complete", util.Hex4("version", state.Version), util.Hex4("cipher", state.CipherSuite))
	return nil
}

// reconnectWithTLS tears down the current connection and establishes a new
// TCP → X.224 → TLS connection with the given protocol request and TLS version
// constraints. Pass minVer=0,maxVer=0 to use defaults.
func (c *Client) reconnectWithTLS(x224Protos uint32, minVer, maxVer uint16) error {
	if err := c.redial(); err != nil {
		return fmt.Errorf("%w: reconnect: %w", ErrConnectionFailed, err)
	}

	c.setState(StateX224Negotiation)
	if err := c.negotiateX224(x224Protos); err != nil {
		return err
	}

	c.setState(StateTLSHandshake)
	c.tlsMinVersion = minVer
	c.tlsMaxVersion = maxVer
	return c.upgradeTLS()
}

// credsspAuth performs CredSSP/NLA authentication using NTLM over SPNEGO
// on the current TLS connection.
func (c *Client) credsspAuth() error {
	c.setState(StateCredSSPAuth)
	ver := c.credsspVersion
	if ver == 0 {
		ver = nla.MaxCredSSPVersion
	}
	c.logNla.LogAttrs(context.Background(), slog.LevelInfo, "CredSSP/NLA authentication", slog.Int("advertiseVersion", ver))
	if err := nla.Authenticate(c.tlsConn, c.logNla, c.opts.Host, c.opts.Domain, c.opts.Username, c.opts.Password, ver); err != nil {
		return fmt.Errorf("%w: %w", ErrAuthFailed, err)
	}
	c.logNla.LogAttrs(context.Background(), slog.LevelInfo, "CredSSP authentication successful")
	return nil
}

// encodeMonitorBlock fits the layout to the 16-bit desktop dimensions.
// The primary monitor is at the origin, so every valid coordinate is
// within one desktop span of zero.
func encodeMonitorBlock(monitors []MonitorConfig) ([]byte, uint16, uint16, error) {
	defs := make([]mcs.MonitorDef, len(monitors))
	var left, top, right, bottom int
	for i, m := range monitors {
		x, w := m.X, m.Width
		y, h := m.Y, m.Height
		if x < -math.MaxUint16 || x > math.MaxUint16 || y < -math.MaxUint16 || y > math.MaxUint16 ||
			w <= 0 || w > math.MaxUint16 || h <= 0 || h > math.MaxUint16 {
			return nil, 0, 0, fmt.Errorf("invalid rectangle for monitor %d", i)
		}
		defs[i] = mcs.MonitorDef{
			Left:   int32(x),
			Top:    int32(y),
			Right:  int32(x) + int32(w) - 1,
			Bottom: int32(y) + int32(h) - 1,
		}
		if m.Primary {
			defs[i].Flags = mcs.MonitorPrimary
		}
		left, top = min(left, x), min(top, y)
		right, bottom = max(right, x+w), max(bottom, y+h)
	}
	width, height := right-left, bottom-top
	if width <= 0 || width > math.MaxUint16 || height <= 0 || height > math.MaxUint16 {
		return nil, 0, 0, fmt.Errorf("invalid desktop size %dx%d", width, height)
	}
	block := (&mcs.ClientMonitorData{Monitors: defs}).EncodeBlock()
	if block == nil {
		return nil, 0, 0, fmt.Errorf("monitor block too large for %d monitors", len(monitors))
	}
	return block, uint16(width), uint16(height), nil
}

// mcsConnect sends the MCS Connect Initial with the client's GCC data,
// reads the server's response, and sets up the channels it assigns.
func (c *Client) mcsConnect() error {
	c.logMcs.LogAttrs(context.Background(), slog.LevelInfo, "MCS Connect Initial")
	channels := c.staticChannels()
	c.channelNames = make([]string, len(channels))
	for i, ch := range channels {
		c.channelNames[i] = ch.Name
	}
	mcsData, width, height, err := c.connectInitial(channels)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMCSConnectFailed, err)
	}
	c.opts.Width, c.opts.Height = width, height
	if err := c.tpktConn.Write(x224.EncodeDataTPDU(mcsData)); err != nil {
		return fmt.Errorf("%w: failed to send MCS Connect Initial: %w", ErrMCSConnectFailed, err)
	}
	core, sec, network, err := c.readConnectResponse()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMCSConnectFailed, err)
	}
	c.mapChannels(core, sec, network, channels)
	c.setupChannels()
	c.logMcs.LogAttrs(context.Background(), slog.LevelInfo, "MCS Connect Response", slog.Int("ioChannel", int(c.ioChannelID)), slog.Int("virtualChannels", len(c.channelIDs)))
	return nil
}

// connectInitial encodes the MCS Connect Initial with the client's core,
// cluster, security, network and monitor data, in the order the
// conference request requires, and returns the desktop size it asks for.
func (c *Client) connectInitial(channels []mcs.ChannelDef) ([]byte, uint16, uint16, error) {
	// Compute the virtual desktop before deriving the core DPI fields.
	width, height := c.opts.Width, c.opts.Height
	var monitorBlock []byte
	if len(c.opts.Monitors) > 1 {
		var err error
		monitorBlock, width, height, err = encodeMonitorBlock(c.opts.Monitors)
		if err != nil {
			return nil, 0, 0, err
		}
	}
	// Per MS-RDPBCGR 2.2.1.3.3: when RDP_NEG_REQ was sent in the X.224 CR,
	// encryptionMethods SHOULD be set to 0 and extEncryptionMethods contains
	// the supported methods. If RDP_NEG_REQ was NOT sent (French locale only),
	// encryptionMethods contains the methods and extEncryptionMethods is 0.
	secData := &mcs.ClientSecurityData{
		EncryptionMethods:    0,
		ExtEncryptionMethods: 0x0000001B, // 40/56/128-bit + FIPS
	}
	clusterFlags := mcs.RedirectionSupported | (mcs.RedirectionVersion5 << 2)
	if c.opts.ConsoleSession {
		clusterFlags |= mcs.RedirectedSessionIDFieldValid
	}
	clientData := slices.Concat(c.coreData(width, height).EncodeBlock(), (&mcs.ClientClusterData{Flags: clusterFlags}).EncodeBlock(),
		secData.EncodeBlock(), (&mcs.ClientNetworkData{Channels: channels}).EncodeBlock(), monitorBlock)
	gccRequest := mcs.EncodeGCCConferenceCreateRequest(clientData)
	if gccRequest == nil {
		return nil, 0, 0, fmt.Errorf("GCC data too large (%d bytes)", len(clientData))
	}
	mcsData := connectInitialPDU(gccRequest).Encode()
	if mcsData == nil {
		return nil, 0, 0, errors.New("cannot encode connect initial")
	}
	return mcsData, width, height, nil
}

// coreData returns the client core data for a desktop of the given size.
// RDP 10.0 and monitor layout support are required for the server to
// open the RDPEDISP dynamic channel, enabling mid-session resize.
func (c *Client) coreData(width, height uint16) *mcs.ClientCoreData {
	coreData := mcs.DefaultClientCoreData(width, height, c.opts.Depth, c.selectedProtocol)
	coreData.Version = mcs.VersionRDP10
	coreData.EarlyCapabilityFlags |= mcs.EarlyCapSupportMonitorLayout
	if c.opts.GFX {
		coreData.EarlyCapabilityFlags |= mcs.EarlyCapSupportDynvcGfxProtocol
	}
	// DPI scale factors (RDP 10.0+)
	if c.opts.DesktopScaleFactor > 0 {
		coreData.DesktopScaleFactor = c.opts.DesktopScaleFactor
		coreData.DeviceScaleFactor = c.opts.DeviceScaleFactor
		if coreData.DeviceScaleFactor == 0 {
			coreData.DeviceScaleFactor = 100
		}
		// Compute physical dimensions: width_px * 25.4 / (96 * scaleFactor/100)
		dpi := float64(96) * float64(c.opts.DesktopScaleFactor) / 100.0
		coreData.DesktopPhysicalWidth = uint32(float64(width) * 25.4 / dpi)
		coreData.DesktopPhysicalHeight = uint32(float64(height) * 25.4 / dpi)
	}
	return coreData
}

// connectInitialPDU wraps GCC user data in an MCS Connect Initial with
// the domain parameters the client proposes.
func connectInitialPDU(gccRequest []byte) *mcs.ConnectInitial {
	return &mcs.ConnectInitial{
		CallingDomainSelector: []byte{1},
		CalledDomainSelector:  []byte{1},
		UpwardFlag:            true,
		TargetParameters: ber.DomainParameters{
			MaxChannelIDs:   34,
			MaxUserIDs:      2,
			MaxTokenIDs:     0,
			NumPriorities:   1,
			MinThroughput:   0,
			MaxHeight:       1,
			MaxMCSPDUSize:   65535,
			ProtocolVersion: 2,
		},
		MinimumParameters: ber.DomainParameters{
			MaxChannelIDs:   1,
			MaxUserIDs:      1,
			MaxTokenIDs:     1,
			NumPriorities:   1,
			MinThroughput:   0,
			MaxHeight:       1,
			MaxMCSPDUSize:   1056,
			ProtocolVersion: 2,
		},
		MaximumParameters: ber.DomainParameters{
			MaxChannelIDs:   65535,
			MaxUserIDs:      64535,
			MaxTokenIDs:     65535,
			NumPriorities:   1,
			MinThroughput:   0,
			MaxHeight:       1,
			MaxMCSPDUSize:   65535,
			ProtocolVersion: 2,
		},
		UserData: gccRequest,
	}
}

// decodeMCS recognizes a server disconnect in place of any expected
// reply, before a phase-specific decoder can turn it into a parse error.
func (c *Client) decodeMCS(data []byte) ([]byte, error) {
	payload, err := x224.DecodeDataTPDU(data)
	if err != nil {
		return nil, fmt.Errorf("decoding X.224 DT: %w", err)
	}
	if mcs.PDUType(payload) == mcs.DomainMCSPDUDisconnectProviderUltimatum {
		reason, _ := mcs.DecodeDisconnectProviderUltimatum(c.logMcs, payload)
		return nil, &MCSDisconnectError{Reason: reason}
	}
	return payload, nil
}

// readConnectResponse reads the MCS Connect Response and returns the
// server's core, security and network data.
func (c *Client) readConnectResponse() (*mcs.ServerCoreData, *mcs.ServerSecurityData, *mcs.ServerNetworkData, error) {
	resp, err := c.tpktConn.Read()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to read MCS Connect Response: %w", err)
	}
	mcsPayload, err := c.decodeMCS(resp)
	if err != nil {
		return nil, nil, nil, err
	}
	cr, err := mcs.DecodeConnectResponse(c.logMcs, mcsPayload)
	if err != nil {
		return nil, nil, nil, err
	}
	if cr.Result != 0 {
		return nil, nil, nil, fmt.Errorf("server returned result %d", cr.Result)
	}
	gccUserData, err := mcs.DecodeGCCConferenceCreateResponse(cr.UserData)
	if err != nil {
		return nil, nil, nil, err
	}
	return mcs.DecodeServerData(c.logMcs, gccUserData)
}

// mcsErectDomain sends the MCS Erect Domain Request
func (c *Client) mcsErectDomain() error {
	c.logMcs.LogAttrs(context.Background(), slog.LevelDebug, "MCS Erect Domain Request")
	data := mcs.EncodeErectDomainRequest()
	return c.tpktConn.Write(x224.EncodeDataTPDU(data))
}

// mcsAttachUser sends the MCS Attach User Request and reads the Confirm
func (c *Client) mcsAttachUser() error {
	c.logMcs.LogAttrs(context.Background(), slog.LevelDebug, "MCS Attach User Request")

	data := mcs.EncodeAttachUserRequest()
	if err := c.tpktConn.Write(x224.EncodeDataTPDU(data)); err != nil {
		return fmt.Errorf("%w: failed to send Attach User Request: %w", ErrMCSConnectFailed, err)
	}

	resp, err := c.tpktConn.Read()
	if err != nil {
		return fmt.Errorf("%w: failed to read Attach User Confirm: %w", ErrMCSConnectFailed, err)
	}

	mcsPayload, err := c.decodeMCS(resp)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMCSConnectFailed, err)
	}

	userID, err := mcs.DecodeAttachUserConfirm(c.logMcs, mcsPayload)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMCSConnectFailed, err)
	}

	c.userChannelID = userID
	c.logMcs.LogAttrs(context.Background(), slog.LevelDebug, "MCS Attach User Confirm", slog.Int("userChannel", int(c.userChannelID)))

	return nil
}

// mcsJoinChannels joins the user channel, I/O channel, and all virtual channels
func (c *Client) mcsJoinChannels() error {
	// Build the list of channels to join
	channels := slices.Concat([]uint16{c.userChannelID, c.ioChannelID}, c.channelIDs)

	for _, chID := range channels {
		if err := c.mcsJoinChannel(chID); err != nil {
			return err
		}
	}
	return nil
}

// mcsJoinChannel joins a single MCS channel
func (c *Client) mcsJoinChannel(channelID uint16) error {
	c.logMcs.LogAttrs(context.Background(), slog.LevelDebug, "MCS Channel Join Request", slog.Int("channel", int(channelID)))

	data := mcs.EncodeChannelJoinRequest(c.userChannelID, channelID)
	if data == nil {
		return fmt.Errorf("%w: invalid user ID %d", ErrMCSChannelJoinFailed, c.userChannelID)
	}
	if err := c.tpktConn.Write(x224.EncodeDataTPDU(data)); err != nil {
		return fmt.Errorf("%w: failed to send Channel Join Request for %d: %w",
			ErrMCSChannelJoinFailed, channelID, err)
	}

	resp, err := c.tpktConn.Read()
	if err != nil {
		return fmt.Errorf("%w: failed to read Channel Join Confirm for %d: %w",
			ErrMCSChannelJoinFailed, channelID, err)
	}

	mcsPayload, err := c.decodeMCS(resp)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMCSChannelJoinFailed, err)
	}

	confirmedID, err := mcs.DecodeChannelJoinConfirm(c.logMcs, mcsPayload)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMCSChannelJoinFailed, err)
	}

	c.logMcs.LogAttrs(context.Background(), slog.LevelDebug, "MCS Channel Join Confirm", slog.Int("channel", int(confirmedID)))
	return nil
}

// readDataPDU reads a TPKT packet, strips the X.224 Data TPDU header,
// and decodes the MCS Send Data Indication, returning the channel ID and
// user data.
func (c *Client) readDataPDU() (channelID uint16, userData []byte, err error) {
	resp, err := c.tpktConn.Read()
	if err != nil {
		return 0, nil, fmt.Errorf("reading TPKT: %w", err)
	}

	mcsPayload, err := c.decodeMCS(resp)
	if err != nil {
		return 0, nil, err
	}

	return mcs.DecodeSendDataIndication(c.logMcs, mcsPayload)
}

// securityExchange handles the Security Exchange phase.
// With TLS (ProtocolSSL or ProtocolHybrid), this is a no-op since the
// TLS layer already provides encryption. With Standard RDP Security
// (ProtocolRDP), it parses the server certificate, RSA-encrypts a client
// random, sends the Security Exchange PDU, and derives session keys.
func (c *Client) securityExchange() error {
	if c.selectedProtocol != x224.ProtocolRDP {
		// Enhanced RDP Security (TLS/NLA): client random is 32 zero bytes
		// for auto-reconnect HMAC calculation (MS-RDPBCGR 5.5).
		c.clientRandom = [32]byte{}
		c.logSec.LogAttrs(context.Background(), slog.LevelInfo, "Security Exchange (no-op with TLS)")
		return nil
	}

	c.logSec.LogAttrs(context.Background(), slog.LevelInfo, "Security Exchange (Standard RDP Security)")

	// Generate 32-byte client random for Security Exchange + auto-reconnect.
	if _, err := rand.Read(c.clientRandom[:]); err != nil {
		return fmt.Errorf("%w: generating client random: %w", ErrSecurityExchangeFailed, err)
	}

	if c.serverSec == nil || len(c.serverSec.RawData) == 0 {
		return fmt.Errorf("%w: no server security data", ErrSecurityExchangeFailed)
	}

	// Parse server certificate and extract RSA public key
	blob, err := sec.DecodeServerSecurityBlob(c.serverSec.RawData)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSecurityExchangeFailed, err)
	}

	// RSA encrypt the client random with the server's public key
	encryptedRandom := sec.RSAEncrypt(c.clientRandom[:], &blob.Certificate.PublicKey)

	// Build and send Security Exchange PDU
	exchangeData, err := sec.EncodeSecurityExchange(encryptedRandom)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSecurityExchangeFailed, err)
	}
	if err := c.writeMCSData(c.ioChannelID, exchangeData); err != nil {
		return fmt.Errorf("%w: sending security exchange: %w", ErrSecurityExchangeFailed, err)
	}

	// Derive session keys
	crypto, err := sec.NewRDPCrypto(c.clientRandom[:], blob.ServerRandom, c.serverSec.EncryptionMethod, c.logSec)
	if err != nil {
		return fmt.Errorf("%w: deriving keys: %w", ErrSecurityExchangeFailed, err)
	}
	c.crypto = crypto

	c.logSec.LogAttrs(context.Background(), slog.LevelInfo, "Security Exchange complete", slog.Int("method", int(c.serverSec.EncryptionMethod)))
	return nil
}

// perfFlags returns the Client Info performance flags for the display
// and audio options.
func (c *Client) perfFlags() uint32 {
	var flags uint32
	if !c.opts.Wallpaper {
		flags |= sec.PerfDisableWallpaper
	}
	if !c.opts.FullWindowDrag {
		flags |= sec.PerfDisableFullWindowDrag
	}
	if !c.opts.MenuAnimations {
		flags |= sec.PerfDisableMenuAnimations
	}
	if !c.opts.Theming {
		flags |= sec.PerfDisableTheming
	}
	if !c.opts.CursorShadow {
		flags |= sec.PerfDisableCursorShadow
	}
	if !c.opts.CursorSettings {
		flags |= sec.PerfDisableCursorSettings
	}
	if c.opts.FontSmoothing {
		flags |= sec.PerfEnableFontSmoothing
	}
	if c.opts.DesktopComposition {
		flags |= sec.PerfEnableDesktopComposit
	}
	if c.opts.AudioOut == nil && !c.opts.RemoteAudio {
		flags |= sec.PerfDisablePlaybackSounds
	}
	return flags
}

// sendClientInfo sends the Client Info PDU, encrypted under Standard RDP
// Security and behind a basic security header under TLS. With RequireNLA
// it leaves out the password, which CredSSP has already delivered, and
// with it automatic logon.
func (c *Client) sendClientInfo() error {
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "sending Client Info PDU")

	password := c.opts.Password
	if c.opts.RequireNLA {
		password = ""
	}
	info := &sec.ClientInfo{
		Domain:              c.opts.Domain,
		Username:            c.opts.Username,
		Password:            password,
		PerfFlags:           c.perfFlags(),
		AudioInput:          c.opts.AudioIn != nil,
		RemoteAudio:         c.opts.RemoteAudio,
		NoAudioPlayback:     c.opts.AudioOut == nil && !c.opts.RemoteAudio,
		AutoReconnectCookie: c.arcCookie,
	}
	infoData, err := sec.EncodeClientInfo(info)
	if err != nil {
		return fmt.Errorf("encoding client info: %w", err)
	}

	var payload []byte
	if c.crypto != nil {
		// Standard RDP Security: encrypt and prepend security header
		payload = c.crypto.Encrypt(infoData, sec.InfoPkt|sec.Encrypt)
	} else {
		// TLS mode: prepend basic security header (SEC_INFO_PKT, no encryption)
		payload = make([]byte, 4+len(infoData))
		binary.LittleEndian.PutUint16(payload[0:2], sec.InfoPkt)
		binary.LittleEndian.PutUint16(payload[2:4], 0)
		copy(payload[4:], infoData)
	}

	if err := c.writeMCSData(c.ioChannelID, payload); err != nil {
		return fmt.Errorf("sending client info: %w", err)
	}

	c.log.LogAttrs(context.Background(), slog.LevelInfo, "Client Info PDU sent")
	return nil
}

// readDecryptedPDU reads an MCS Send Data Indication and, if Standard RDP
// Security is active, strips the security header and decrypts the payload.
func (c *Client) readDecryptedPDU() (channelID uint16, payload []byte, err error) {
	// Loop to handle fast-path packets that arrive interleaved with slow-path.
	// Fast-path updates are dispatched inline; the loop continues until a
	// slow-path PDU arrives (MS-RDPBCGR 3.2.5.1).
	for {
		pktType, actionByte, data, err := c.tpktConn.ReadPacket()
		if err != nil {
			return 0, nil, fmt.Errorf("reading packet: %w", err)
		}
		// Reactivation reads here, not in receiveLoop: its packets count
		// for the heartbeat too.
		c.lastReceived.Store(time.Now().UnixNano())

		if pktType == tpkt.PacketFastPath {
			// Dispatch fast-path update inline (same as receiveLoop)
			c.handleFastPathPDU(actionByte, data)
			continue
		}

		// Slow-path TPKT packet
		mcsPayload, err := c.decodeMCS(data)
		if err != nil {
			return 0, nil, err
		}

		channelID, userData, err := mcs.DecodeSendDataIndication(c.logMcs, mcsPayload)
		if err != nil {
			return 0, nil, fmt.Errorf("decoding MCS SDI: %w", err)
		}

		// Decrypt (centralized, matching receiveLoop)
		userData = c.decryptSlowPath(userData)
		if userData == nil {
			return 0, nil, fmt.Errorf("decryption failed")
		}

		return channelID, userData, nil
	}
}

// readLicensingPDU reads an MCS Send Data Indication, validates the channel
// and SEC_LICENSE_PKT flag, and returns the licensing preamble and body data.
func (c *Client) readLicensingPDU() (lic.Preamble, []byte, error) {
	channelID, userData, err := c.readDataPDU()
	if err != nil {
		return lic.Preamble{}, nil, fmt.Errorf("%w: %w", ErrLicensingFailed, err)
	}

	if channelID != c.ioChannelID {
		return lic.Preamble{}, nil, fmt.Errorf("%w: licensing PDU on unexpected channel %d (expected %d)",
			ErrLicensingFailed, channelID, c.ioChannelID)
	}

	hdr, licData, err := sec.DecodeBasicSecurityHeader(userData)
	if err != nil {
		return lic.Preamble{}, nil, fmt.Errorf("%w: %w", ErrLicensingFailed, err)
	}

	if hdr.Flags&sec.LicensePkt == 0 {
		return lic.Preamble{}, nil, fmt.Errorf("%w: expected SEC_LICENSE_PKT flag, got 0x%04X",
			ErrLicensingFailed, hdr.Flags)
	}

	if hdr.Flags&sec.Encrypt != 0 && c.crypto != nil {
		licData, err = c.crypto.Decrypt(licData)
		if err != nil {
			return lic.Preamble{}, nil, fmt.Errorf("%w: decrypting licensing PDU: %w", ErrLicensingFailed, err)
		}
	}

	preamble, body, err := lic.DecodePreamble(c.logLic, licData)
	if err != nil {
		return lic.Preamble{}, nil, fmt.Errorf("%w: %w", ErrLicensingFailed, err)
	}

	return preamble, body, nil
}

// sendLicensingPDU wraps licensing data with a SEC_LICENSE_PKT header and
// sends it via MCS Send Data Request.
func (c *Client) sendLicensingPDU(data []byte) error {
	secHdr := sec.EncodeBasicSecurityHeader(sec.BasicSecurityHeader{
		Flags: sec.LicensePkt,
	})
	payload := make([]byte, len(secHdr)+len(data))
	copy(payload, secHdr)
	copy(payload[len(secHdr):], data)

	return c.writeMCSData(c.ioChannelID, payload)
}

// handleLicensing runs the licensing exchange (MS-RDPELE). Over TLS the
// server usually ends it at once with a STATUS_VALID_CLIENT error alert,
// meaning that no license is needed. A LICENSE_REQUEST starts the full
// handshake: the client asks for a new license, answers the server's
// platform challenge and receives the license.
func (c *Client) handleLicensing() error {
	c.logLic.LogAttrs(context.Background(), slog.LevelDebug, "waiting for licensing PDU")
	body, done, err := c.nextLicensingPDU("at the start", lic.LicenseRequest)
	if done || err != nil {
		return err
	}
	keys, err := c.requestLicense(body)
	if err != nil {
		return err
	}
	body, done, err = c.nextLicensingPDU("after the new license request", lic.PlatformChallenge)
	if done || err != nil {
		return err
	}
	if err := c.answerPlatformChallenge(keys, body); err != nil {
		return err
	}
	_, done, err = c.nextLicensingPDU("after the challenge response", lic.NewLicense, lic.UpgradeLicense)
	if done || err != nil {
		return err
	}
	c.logLic.LogAttrs(context.Background(), slog.LevelDebug, "licensing complete")
	return nil
}

// nextLicensingPDU reads the next licensing message and returns its body
// when it has one of the wanted types. An error alert with
// STATUS_VALID_CLIENT ends the exchange with done set; any other alert
// or message type fails it. stage names the step in errors and logs.
func (c *Client) nextLicensingPDU(stage string, want ...byte) (body []byte, done bool, err error) {
	preamble, body, err := c.readLicensingPDU()
	if err != nil {
		return nil, false, err
	}
	if slices.Contains(want, preamble.MsgType) {
		return body, false, nil
	}
	if preamble.MsgType != lic.ErrorAlert {
		return nil, false, fmt.Errorf("%w: unexpected licensing message type 0x%02X %s",
			ErrLicensingFailed, preamble.MsgType, stage)
	}
	alert, err := lic.DecodeErrorAlert(body)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", ErrLicensingFailed, err)
	}
	if alert.ErrorCode != lic.StatusValidClient {
		return nil, false, fmt.Errorf("%w: server error alert %s: code=0x%08X transition=0x%08X",
			ErrLicensingFailed, stage, alert.ErrorCode, alert.StateTransition)
	}
	c.logLic.LogAttrs(context.Background(), slog.LevelDebug, "licensing: STATUS_VALID_CLIENT (no license required)",
		slog.String("stage", stage))
	return nil, true, nil
}

// requestLicense answers a LICENSE_REQUEST with a NEW_LICENSE_REQUEST.
// Its pre-master secret is encrypted with the license server's public
// key, and both sides derive the returned licensing keys from it.
func (c *Client) requestLicense(body []byte) (*lic.LicenseCrypto, error) {
	request, err := lic.DecodeLicenseRequest(body)
	if err != nil {
		return nil, fmt.Errorf("%w: parsing license request of %d bytes: %w", ErrLicensingFailed, len(body), err)
	}
	c.logLic.LogAttrs(context.Background(), slog.LevelDebug, "received LICENSE_REQUEST",
		slog.Int("serverCertLen", len(request.ServerCert)),
		slog.Int("scopeCount", len(request.ScopeList)))
	serverCert, err := sec.DecodeServerCertificate(request.ServerCert)
	if err != nil {
		return nil, fmt.Errorf("%w: decoding license server certificate of %d bytes: %w",
			ErrLicensingFailed, len(request.ServerCert), err)
	}
	clientRandom := make([]byte, 32)
	preMasterSecret := make([]byte, 48)
	// crypto/rand.Read never returns an error: it crashes the program
	// instead.
	_, _ = rand.Read(clientRandom)
	_, _ = rand.Read(preMasterSecret)
	encrypted := sec.RSAEncrypt(preMasterSecret, &serverCert.PublicKey)
	newLicense, err := lic.EncodeNewLicenseRequest(clientRandom, encrypted, c.opts.Username, mcs.DefaultClientName)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLicensingFailed, err)
	}
	if err := c.sendLicensingPDU(newLicense); err != nil {
		return nil, fmt.Errorf("%w: sending new license request: %w", ErrLicensingFailed, err)
	}
	c.logLic.LogAttrs(context.Background(), slog.LevelDebug, "sent NEW_LICENSE_REQUEST")
	return lic.DeriveLicenseKeys(preMasterSecret, clientRandom, request.ServerRandom), nil
}

// answerPlatformChallenge decrypts the server's platform challenge and
// answers with the challenge response data and the client's hardware
// ID, both encrypted, and a MAC over the two. A wrong MAC on the
// challenge is only logged, because some servers send non-conforming
// ones.
func (c *Client) answerPlatformChallenge(keys *lic.LicenseCrypto, body []byte) error {
	pc, err := lic.DecodePlatformChallenge(body)
	if err != nil {
		return fmt.Errorf("%w: parsing platform challenge: %w", ErrLicensingFailed, err)
	}
	challenge := keys.Decrypt(pc.EncryptedChallenge.Data)
	if !bytes.Equal(pc.MACData, keys.MAC(challenge)) {
		c.logLic.LogAttrs(context.Background(), slog.LevelWarn, "platform challenge MAC mismatch (continuing)")
	}
	// The hardware ID is the platform ID followed by four zero words,
	// which identify an anonymous client.
	hwid := binary.LittleEndian.AppendUint32(make([]byte, 0, 20), lic.ClientPlatformID)
	hwid = append(hwid, make([]byte, 16)...)
	// The challenge comes from a blob of at most 65535 bytes, so neither
	// encoder can fail here.
	data, err := lic.EncodeChallengeResponseData(challenge)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrLicensingFailed, err)
	}
	response, err := lic.EncodePlatformChallengeResponse(keys.Encrypt(data), keys.Encrypt(hwid),
		keys.MAC(slices.Concat(data, hwid)))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrLicensingFailed, err)
	}
	if err := c.sendLicensingPDU(response); err != nil {
		return fmt.Errorf("%w: sending platform challenge response: %w", ErrLicensingFailed, err)
	}
	c.logLic.LogAttrs(context.Background(), slog.LevelDebug, "sent PLATFORM_CHALLENGE_RESPONSE")
	return nil
}

// handleCapabilitiesExchange reads the server's Demand Active PDU and
// responds with a Confirm Active PDU containing our capability sets.
// readDecryptedPDU handles the security header for Standard RDP Security.
func (c *Client) handleCapabilitiesExchange() error {
	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "waiting for Demand Active PDU")

	channelID, userData, err := c.readDecryptedPDU()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCapabilitiesFailed, err)
	}

	if channelID != c.ioChannelID {
		return fmt.Errorf("%w: demand active on unexpected channel %d (expected %d)",
			ErrCapabilitiesFailed, channelID, c.ioChannelID)
	}

	control, _, rest, err := c.decodeSharePDU(userData)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCapabilitiesFailed, err)
	}

	if control != pdu.TypeDemandActive {
		return fmt.Errorf("%w: expected Demand Active (0x%04X), got 0x%04X",
			ErrCapabilitiesFailed, pdu.TypeDemandActive, control)
	}

	da, err := pdu.DecodeDemandActive(c.logPdu, rest)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCapabilitiesFailed, err)
	}

	sets, err := caps.DecodeCapabilitySets(c.logPdu, da.CapabilitySets, da.NumberCapabilities)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCapabilitiesFailed, err)
	}

	c.shareID.Store(da.ShareID)
	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "Demand Active", util.Hex8("shareID", da.ShareID), slog.Int("serverCaps", int(da.NumberCapabilities)))
	c.serverCaps = 0
	c.serverInputFlags.Store(0)
	c.desktopChanged = false
	for _, set := range sets {
		c.applyServerCapability(set)
	}
	return c.sendConfirmActive()
}

// applyServerCapability records the server's offer for Confirm Active
// and updates the color depth used to decode incoming bitmaps.
func (c *Client) applyServerCapability(set caps.CapabilitySet) {
	if set.Type < 32 {
		c.serverCaps |= 1 << set.Type
	}
	payload := set.Payload
	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "server capability", util.Hex4("type", set.Type), slog.Int("payloadLen", len(payload)))
	switch set.Type {
	case caps.TypeBitmap:
		c.applyServerBitmap(payload)
	case caps.TypeSurfaceCommands:
		if len(payload) >= 4 {
			flags := binary.LittleEndian.Uint32(payload)
			c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "surface command flags", util.Hex8("cmdFlags", flags))
		}
	case caps.TypeBitmapCodecs:
		c.logBitmapCodecs(payload)
	case caps.TypeInput:
		if len(payload) >= 2 {
			flags := binary.LittleEndian.Uint16(payload)
			c.serverInputFlags.Store(uint32(flags))
			c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "server input flags", util.Hex4("inputFlags", flags))
		}
	}
}

// applyServerBitmap takes the color depth from the server's Bitmap
// capability (MS-RDPBCGR 2.2.7.1.2) and its desktop size, which Confirm
// Active then echoes and the framebuffer takes. When the graphics
// pipeline is open, its ResetGraphics sets the size instead.
func (c *Client) applyServerBitmap(payload []byte) {
	if len(payload) >= 2 {
		bpp := int(binary.LittleEndian.Uint16(payload))
		switch bpp {
		case 8, 15, 16, 24, 32:
			c.serverBpp = bpp
		}
		c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "server bitmap depth", slog.Int("bpp", bpp))
	}
	if len(payload) < 12 || loadHandler(c, &c.egfxHandler) != nil {
		return
	}
	w, h := binary.LittleEndian.Uint16(payload[8:]), binary.LittleEndian.Uint16(payload[10:])
	if w == 0 || h == 0 || w == c.opts.Width && h == c.opts.Height {
		return
	}
	c.logPdu.LogAttrs(context.Background(), slog.LevelInfo, "server desktop size",
		slog.Int("width", int(w)), slog.Int("height", int(h)),
		slog.Int("requestedWidth", int(c.opts.Width)), slog.Int("requestedHeight", int(c.opts.Height)))
	c.opts.Width, c.opts.Height = w, h
	c.desktopChanged = true
}

// logBitmapCodecs walks the variable-length codec descriptors.
func (c *Client) logBitmapCodecs(payload []byte) {
	if len(payload) == 0 {
		return
	}
	count := int(payload[0])
	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "bitmap codecs", slog.Int("count", count))
	payload = payload[1:]
	for i := 0; i < count && len(payload) >= 19; i++ {
		propLen := int(binary.LittleEndian.Uint16(payload[17:]))
		c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "bitmap codec",
			slog.Int("index", i), util.Bytes("guid", payload[:16]),
			slog.Int("codecID", int(payload[16])), slog.Int("propLen", propLen))
		if propLen > len(payload)-19 {
			return
		}
		payload = payload[19+propLen:]
	}
}

// sendConfirmActive sends client capabilities during initial setup
// and reactivation from the receive loop.
func (c *Client) sendConfirmActive() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	soundBeeps := c.opts.AudioOut != nil || c.opts.RemoteAudio
	capsData, capsCount := caps.BuildConfirmCapabilities(
		c.opts.Width, c.opts.Height, c.opts.Depth, c.opts.GFX, c.serverCaps, soundBeeps)

	ca := &pdu.ConfirmActive{
		ShareID:            c.shareID.Load(),
		SourceDescriptor:   []byte("MSTSC\x00"),
		NumberCapabilities: capsCount,
		CapabilitySets:     capsData,
	}

	pduData := pdu.EncodeConfirmActive(ca, c.userChannelID)
	if pduData == nil {
		return fmt.Errorf("%w: Confirm Active PDU too large", ErrCapabilitiesFailed)
	}

	// Encrypt if using Standard RDP Security
	if c.crypto != nil {
		pduData = c.crypto.Encrypt(pduData, sec.Encrypt)
	}

	// Wrap: MCS Send Data Request → X.224 DT → TPKT
	if err := c.writeMCSData(c.ioChannelID, pduData); err != nil {
		return fmt.Errorf("%w: failed to send Confirm Active: %w", ErrCapabilitiesFailed, err)
	}

	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "sent Confirm Active", slog.Int("capabilitySets", int(capsCount)))
	return nil
}

// writeMCSData frames a single payload for a setup or channel write.
// During the session the caller holds writeMu across all fragments.
func (c *Client) writeMCSData(channelID uint16, payload []byte) error {
	data := mcs.EncodeSendDataRequest(c.userChannelID, channelID, payload)
	if data == nil {
		return fmt.Errorf("cannot encode MCS request for user %d with %d bytes", c.userChannelID, len(payload))
	}
	return c.tpktConn.Write(x224.EncodeDataTPDU(data))
}

// sendDataPDU assembles a Share Data PDU in the reusable send buffer.
// Standard RDP Security adds a header and MAC before the encrypted data.
func (c *Client) sendDataPDU(pduType2 uint8, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	securitySize := 0
	if c.crypto != nil {
		securitySize = 12
	}
	size := securitySize + pdu.ShareDataOverhead + len(payload)
	// Reserve TPKT and X.224, then validate the MCS length before growing
	// the buffer or advancing the encryption state.
	header := [15]byte{tpkt.Version, 0, 0, 0, 2, x224.TypeData, 0x80}
	prefix := mcs.AppendSendDataHeader(header[:7], c.userChannelID, c.ioChannelID, size)
	if prefix == nil {
		return fmt.Errorf("cannot encode MCS header for user %d with %d bytes", c.userChannelID, size)
	}
	c.sendBuf = slices.Grow(c.sendBuf[:0], len(prefix)+size)
	buf := c.sendBuf[:len(prefix)+securitySize]
	copy(buf, prefix)
	buf = pdu.AppendShareDataPDU(buf, c.shareID.Load(), pduType2, c.userChannelID, payload)
	total := len(buf)
	if total == 0 || total > tpkt.MaxPacketSize {
		return fmt.Errorf("invalid share packet size %d", total)
	}
	binary.BigEndian.PutUint16(buf[2:4], uint16(total))
	if c.crypto != nil {
		c.crypto.EncryptInPlace(buf[len(prefix):], sec.Encrypt)
	}
	return c.tpktConn.WriteDirect(buf)
}

// finalizationReads bounds how many server PDUs, virtual channel data
// included, each finalization step reads while it waits for its reply.
const finalizationReads = 10

// handleFinalization runs connection finalization (MS-RDPBCGR 1.3.1.1):
//  1. Send Synchronize, Control Cooperate and Control Request Control.
//  2. Wait for the server's Synchronize and a Control PDU.
//  3. Send an Input Synchronize event, then the Font List.
//  4. Wait for the Font Map.
func (c *Client) handleFinalization() error {
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "connection finalization")
	for _, step := range []struct {
		name     string
		pduType2 uint8
		data     []byte
	}{
		{"synchronize", pdu.PDUType2Synchronize, pdu.EncodeSynchronize(c.userChannelID)},
		{"control cooperate", pdu.PDUType2Control, pdu.EncodeControl(pdu.ControlCooperate)},
		{"control request", pdu.PDUType2Control, pdu.EncodeControl(pdu.ControlRequestControl)},
	} {
		if err := c.sendDataPDU(step.pduType2, step.data); err != nil {
			return fmt.Errorf("%w: sending %s: %w", ErrFinalizationFailed, step.name, err)
		}
	}
	var gotSync, gotControl bool
	err := c.awaitFinalization("the server's Synchronize and Control", func(pduType2 uint8) bool {
		gotSync = gotSync || pduType2 == pdu.PDUType2Synchronize
		gotControl = gotControl || pduType2 == pdu.PDUType2Control
		return gotSync && gotControl
	})
	if err != nil {
		return err
	}
	// The session's toggle keys start off; a viewer sends its own with
	// SendLockKeys once connected.
	if err := c.sendSync(0); err != nil {
		c.log.LogAttrs(context.Background(), slog.LevelWarn, "failed to send input synchronize", slog.Any("err", err))
	}
	if err := c.sendDataPDU(pdu.PDUType2FontList, pdu.EncodeFontList()); err != nil {
		return fmt.Errorf("%w: sending font list: %w", ErrFinalizationFailed, err)
	}
	err = c.awaitFinalization("the Font Map", func(pduType2 uint8) bool {
		return pduType2 == pdu.PDUType2FontMap
	})
	if err != nil {
		return err
	}
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "finalization complete")
	return nil
}

// awaitFinalization reads server PDUs until done reports that the reply
// named by step has arrived, for at most finalizationReads PDUs.
func (c *Client) awaitFinalization(step string, done func(pduType2 uint8) bool) error {
	for range finalizationReads {
		pduType2, err := c.readFinalizationPDU()
		if err != nil {
			return fmt.Errorf("%w: waiting for %s: %w", ErrFinalizationFailed, step, err)
		}
		if done(pduType2) {
			return nil
		}
	}
	return fmt.Errorf("%w: did not receive %s", ErrFinalizationFailed, step)
}

// readFinalizationPDU reads one server PDU and returns its Share Data
// type. Virtual channel data goes to its handler and returns type 0, and
// drawing and other Share Data PDUs are dispatched as on an active
// desktop, in the order they arrive. A Set Error Info PDU with a nonzero
// code is an error. The type is read from the uncompressed header, so it
// is known even when the payload uses bulk compression that the client
// cannot expand.
func (c *Client) readFinalizationPDU() (uint8, error) {
	channelID, userData, err := c.readDecryptedPDU()
	if err != nil {
		return 0, err
	}
	if channelID != c.ioChannelID {
		c.handleVirtualChannelData(channelID, userData)
		return 0, nil
	}
	_, kind, payload, err := c.decodeSharePDU(userData)
	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "finalization PDU", slog.Int("pduType2", int(kind)))
	if err == nil && payload != nil {
		c.dispatchShareData(kind, payload)
	}
	return kind, err
}

// decodeSharePDU recognizes redirects and server disconnects both during
// activation and on an active desktop. A Share Data PDU retains its type
// even if the compressed payload cannot be expanded.
func (c *Client) decodeSharePDU(data []byte) (control uint16, kind uint8, payload []byte, err error) {
	sc, rest, err := pdu.DecodeShareControlHeader(c.logPdu, data)
	if err != nil {
		return 0, 0, nil, err
	}
	switch sc.PDUType & 0x000F {
	case pdu.TypeRedirect & 0x000F:
		return sc.PDUType, 0, nil, c.redirectError(rest, false)
	case pdu.TypeEnhancedRedirect & 0x000F:
		return sc.PDUType, 0, nil, c.redirectError(rest, true)
	case pdu.TypeData & 0x000F:
		// Read the inner Share Data header below.
	default:
		return sc.PDUType, 0, rest, nil
	}
	hdr, payload, err := pdu.DecodeShareDataHeader(c.logPdu, rest)
	if err != nil {
		return 0, 0, nil, err
	}
	payload = c.shareDataPayload(sc.TotalLength, hdr, payload)
	if hdr.PDUType2 == pdu.PDUType2SetErrorInfo && len(payload) >= 4 {
		if code := binary.LittleEndian.Uint32(payload); code != 0 {
			return 0, 0, nil, fmt.Errorf("%w: server error info: 0x%08X (%s)", ErrDisconnected, code, pdu.ErrorInfoName(code))
		}
	}
	return sc.PDUType, hdr.PDUType2, payload, nil
}

// shareDataPayload checks both wire lengths before expanding a compressed
// packet and its expanded length before allowing dispatch. All three lengths
// include the Share Control and Share Data headers (MS-RDPBCGR 2.2.8.1.1.1.2).
func (c *Client) shareDataPayload(total uint16, hdr pdu.ShareDataHeader, payload []byte) []byte {
	compressed := hdr.CompressedType&mppc.FlagCompressed != 0
	if compressed && (total != hdr.CompressedLength || int(total) != pdu.ShareDataOverhead+len(payload)) {
		c.mppcDecomp.Invalidate()
		c.logPdu.LogAttrs(context.Background(), slog.LevelWarn, "invalid compressed Share Data length",
			slog.Int("total", int(total)), slog.Int("compressed", int(hdr.CompressedLength)), slog.Int("payload", len(payload)))
		return nil
	}
	decoded, ok := c.bulkDecompress(c.logPdu, payload, hdr.CompressedType)
	if !ok {
		return nil
	}
	if compressed && int(hdr.UncompressedLength) != pdu.ShareDataOverhead+len(decoded) {
		c.mppcDecomp.Invalidate()
		c.logPdu.LogAttrs(context.Background(), slog.LevelWarn, "invalid expanded Share Data length",
			slog.Int("uncompressed", int(hdr.UncompressedLength)), slog.Int("payload", len(decoded)))
		return nil
	}
	return decoded
}

// receiveLoop reads server PDUs in a background goroutine and dispatches them.
// It uses ReadPacket to handle both TPKT (slow-path) and fast-path framing.
func (c *Client) receiveLoop() {
	defer func() {
		if c.receiveLoopDone != nil {
			close(c.receiveLoopDone)
		}
	}()
	done := c.readerDone
	for {
		pktType, actionByte, data, err := c.tpktConn.ReadPacket()
		if err != nil {
			c.handleDisconnect(err)
			return
		}
		// A packet read as the connection was lost is not dispatched.
		select {
		case <-done:
			return
		default:
		}
		c.lastReceived.Store(time.Now().UnixNano())

		switch pktType {
		case tpkt.PacketTPKT:
			if err := c.handleSlowPathPacket(data); err != nil {
				c.handleDisconnect(err)
				return
			}
		case tpkt.PacketFastPath:
			c.handleFastPathPDU(actionByte, data)
		}
	}
}

// handleSlowPathPacket dispatches the MCS PDU in an X.224 Data TPDU. It
// returns an error when the server ends the session; malformed packets
// are logged and skipped.
func (c *Client) handleSlowPathPacket(data []byte) error {
	mcsPayload, err := c.decodeMCS(data)
	if err != nil {
		if errors.Is(err, ErrDisconnected) {
			return err
		}
		c.logX224.LogAttrs(context.Background(), slog.LevelWarn, "receiveLoop: bad X.224 DT", slog.Any("err", err))
		return nil
	}
	switch mcs.PDUType(mcsPayload) {
	case mcs.DomainMCSPDUSendDataIndication:
		channelID, userData, err := mcs.DecodeSendDataIndication(c.logMcs, mcsPayload)
		if err != nil {
			c.logMcs.LogAttrs(context.Background(), slog.LevelWarn, "receiveLoop: bad MCS SDI", slog.Any("err", err))
			return nil
		}
		// Centralized security-layer decryption for ALL channels
		// (MS-RDPBCGR 5.3.6). The RC4 stream must be advanced for
		// every encrypted packet to stay in sync.
		userData = c.decryptSlowPath(userData)
		if channelID != c.ioChannelID {
			c.handleVirtualChannelData(channelID, userData)
			return nil
		}
		return c.handleSlowPathPDU(userData)
	default:
		c.logMcs.LogAttrs(context.Background(), slog.LevelWarn, "receiveLoop: unhandled MCS PDU type", util.Hex2("type", mcs.PDUType(mcsPayload)))
	}
	return nil
}

// keepAliveLoop periodically sends a RefreshRect PDU to provoke server
// responses for heartbeat detection. Runs at HeartbeatTimeout/2.
// Uses a 0×0 refresh request — a pure protocol-level keepalive that
// does not inject any input events (avoids triggering Sticky Keys, etc.).
func (c *Client) keepAliveLoop() {
	c.closeMu.Lock()
	done := c.done
	c.closeMu.Unlock()
	ticker := time.NewTicker(c.opts.HeartbeatTimeout / 2)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			if c.State() != StateConnected {
				return
			}
			_ = c.RefreshRect(0, 0, 0, 0)
		}
	}
}

// heartbeatLoop monitors lastReceived and triggers disconnect if the server
// goes silent for longer than HeartbeatTimeout.
func (c *Client) heartbeatLoop() {
	c.closeMu.Lock()
	done := c.done
	c.closeMu.Unlock()
	ticker := time.NewTicker(c.opts.HeartbeatTimeout / 2)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			last := time.Unix(0, c.lastReceived.Load())
			if time.Since(last) > c.opts.HeartbeatTimeout {
				c.log.LogAttrs(context.Background(), slog.LevelWarn, "heartbeat timeout", slog.Duration("silence", time.Since(last)))
				c.handleDisconnect(ErrHeartbeatTimeout)
				return
			}
		}
	}
}

// waitForReceiver lets the old reader finish dispatching before the
// reconnect worker resets or closes the handlers. Close the socket first.
func (c *Client) waitForReceiver() {
	if c.receiveLoopDone != nil {
		<-c.receiveLoopDone
	}
}

// resetForReconnect closes network connections and resets negotiated state,
// preparing the client for a fresh Connect() call. Callbacks, the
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
	c.closeMu.Lock()
	c.conn = nil
	c.closeMu.Unlock()

	// Take writeMu to wait for any in-flight sendDataPDU/sendChannelData
	// to finish, then zero the fields they read.
	c.writeMu.Lock()
	c.tlsConn = nil
	c.tpktConn = nil
	c.crypto = nil
	c.userChannelID = 0
	c.ioChannelID = 0
	c.channelMap = nil
	c.channelOpts = nil
	c.writeMu.Unlock()

	c.selectedProtocol = 0
	c.tlsMinVersion = 0
	c.tlsMaxVersion = 0
	c.credsspVersion = 0
	c.channelIDs = nil
	c.channelNames = nil
	c.channelHandlers = nil
	c.vcReassembly = nil
	c.vcReassemblyTotal = 0
	c.takePendingResize()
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
	if c.clipHandler != nil {
		c.clipHandler.Close()
	}
	if c.egfxHandler != nil {
		c.egfxHandler.Close()
	}
	if c.rdpecamHandler != nil {
		c.rdpecamHandler.Stop()
	}
	if c.urbdrcHandler != nil {
		c.urbdrcHandler.Close()
	}
	if c.rdpdrHandler != nil {
		c.rdpdrHandler.Close()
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
		c.resetForReconnect()
		err := c.Connect()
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

// resizeViaReconnect performs a reconnect-based resize for servers that
// don't support the DISP channel (pre-Win8/2012). The new dimensions must
// already be stored in c.opts.Width/Height before calling this method.
func (c *Client) resizeViaReconnect() {
	c.closeMu.Lock()
	if c.closed || c.reconnecting {
		c.closeMu.Unlock()
		return
	}
	c.reconnecting = true
	c.setState(StateDisconnected)
	close(c.done)
	c.closeMu.Unlock()
	// Stop dispatching updates before notifying the viewer.
	c.closeTransport()
	c.waitForReceiver()

	c.notifyReconnecting()
	c.resetForReconnect()
	if err := c.Connect(); err != nil {
		c.failReconnect(err)
	}
}

// handleDisconnect is called when the connection is lost.
// Server-initiated disconnects (logoff, admin kick) are not retried.
// If auto-reconnect is enabled and the disconnect was unexpected (I/O error,
// heartbeat timeout), it starts a reconnect loop; otherwise it calls the
// onDisconnect callback.
func (c *Client) handleDisconnect(err error) {
	c.closeMu.Lock()
	if c.closed || c.reconnecting {
		c.closeMu.Unlock()
		return
	}

	if c.opts.AutoReconnect && c.mayReconnect(err) {
		c.reconnecting = true
		c.setState(StateDisconnected)
		close(c.done)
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
	c.closeTransport()
	// Only the heartbeat runs outside the reader. Interrupt its
	// socket before waiting for any pending dispatch to finish.
	if errors.Is(err, ErrHeartbeatTimeout) {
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

// decryptSlowPath strips the TS_SECURITY_HEADER and decrypts the payload
// when Standard RDP Security is active. Must be called for ALL channels
// so the RC4 stream stays in sync (MS-RDPBCGR 5.3.6).
func (c *Client) decryptSlowPath(data []byte) []byte {
	if c.crypto == nil || len(data) < 4 {
		return data
	}
	flags := binary.LittleEndian.Uint16(data[0:2])
	rest := data[4:] // skip security header (flags + flagsHi)
	if flags&(sec.Encrypt|sec.RedirectionPkt) != 0 {
		var err error
		rest, err = c.crypto.Decrypt(rest)
		if err != nil {
			c.logSec.LogAttrs(context.Background(), slog.LevelError, "slow-path decrypt error", slog.Any("err", err))
			return nil
		}
	}
	return rest
}

// handleSlowPathPDU dispatches decrypted updates on the I/O channel.
// Return terminal events to the receive loop so it stops reading.
func (c *Client) handleSlowPathPDU(data []byte) error {
	if data == nil {
		return nil
	}
	control, kind, payload, err := c.decodeSharePDU(data)
	if err != nil {
		if errors.Is(err, ErrServerRedirect) || errors.Is(err, ErrDisconnected) {
			return err
		}
		c.logPdu.LogAttrs(context.Background(), slog.LevelWarn, "receiveLoop: bad share PDU", slog.Any("err", err))
		return nil
	}
	if control&0x000F == pdu.TypeDeactivateAll&0x000F {
		return c.handleReactivation()
	}
	if payload == nil {
		return nil
	}
	c.dispatchShareData(kind, payload)
	return nil
}

// dispatchShareData handles the Share Data PDUs that draw, set the
// pointer or carry session information, on an active desktop and during
// finalization alike.
func (c *Client) dispatchShareData(kind uint8, payload []byte) {
	switch kind {
	case pdu.PDUType2Update:
		c.handleUpdatePDU(payload)
	case pdu.PDUType2Pointer:
		c.handleSlowPathPointer(payload)
	case pdu.PDUType2SaveSessionInfo:
		c.handleSaveSessionInfo(payload)
	case pdu.PDUType2AutoReconnectStatus:
		c.logPdu.LogAttrs(context.Background(), slog.LevelWarn, "auto-reconnect using cookie failed")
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

// redirectError preserves the target for the caller. Ignore malformed
// redirects and LB_NOREDIRECT messages as on an active connection.
func (c *Client) redirectError(data []byte, enhanced bool) error {
	ri, err := pdu.DecodeRedirectPDU(data, enhanced)
	if err != nil {
		c.logPdu.LogAttrs(context.Background(), slog.LevelWarn, "failed to parse redirect PDU", slog.Any("err", err))
		return nil
	}
	if ri.Server == "" {
		c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "redirect PDU with LB_NOREDIRECT, ignoring")
		return nil
	}
	c.logPdu.LogAttrs(context.Background(), slog.LevelInfo, "server redirection",
		slog.String("server", ri.Server),
		slog.String("domain", ri.Domain),
		slog.String("username", ri.Username),
		slog.Bool("hasLBInfo", len(ri.LoadBalanceInfo) > 0),
		slog.Bool("hasPassword", len(ri.Password) > 0))

	return &RedirectError{Info: ri}
}

// RedirectError wraps a server redirection with the parsed redirect info.
// Callers can check for this with [errors.As] to extract the
// RedirectInfo and reconnect to the target server.
type RedirectError struct {
	Info *pdu.RedirectInfo
}

// Error names the server the session is redirected to.
func (e *RedirectError) Error() string {
	return fmt.Sprintf("%s: %s", ErrServerRedirect, e.Info.Server)
}

// Unwrap returns [ErrServerRedirect].
func (e *RedirectError) Unwrap() error {
	return ErrServerRedirect
}

// handleReactivation handles server deactivation/reactivation.
// The server sends Deactivate All then a new Demand Active in several
// cases: RDPEDISP resize, login completion on legacy servers (Win2003),
// capability renegotiation.
// We re-run capabilities exchange + finalization without disconnecting
// (MS-RDPBCGR 1.3.1.3 Deactivation-Reactivation Sequence).
func (c *Client) handleReactivation() error {
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "reactivation: waiting for new Demand Active")

	// Reset the order state, then read the new Demand Active, which can
	// give another desktop size.
	c.orderState = orders.InitialState()
	if err := c.handleCapabilitiesExchange(); err != nil {
		c.log.LogAttrs(context.Background(), slog.LevelError, "reactivation: capabilities exchange failed", slog.Any("err", err))
		return err
	}

	// Resize before finalization: readDecryptedPDU draws the new desktop
	// (taskbar, icons and so on) while it runs, and resizing afterwards
	// would clear what the server drew, which it does not resend.
	c.framebufMu.Lock()
	if c.framebuf != nil {
		c.framebuf.Resize(int(c.opts.Width), int(c.opts.Height))
	}
	c.framebufMu.Unlock()

	if err := c.handleFinalization(); err != nil {
		c.log.LogAttrs(context.Background(), slog.LevelError, "reactivation: finalization failed", slog.Any("err", err))
		return err
	}
	// Viewers hear of the size once the new share is complete, so a
	// refresh they ask for goes to it.
	if fn := loadCallback(c, &c.onResize); fn != nil {
		fn(int(c.opts.Width), int(c.opts.Height))
	}

	c.log.LogAttrs(context.Background(), slog.LevelInfo, "reactivation complete", slog.Int("width", int(c.opts.Width)), slog.Int("height", int(c.opts.Height)))
	return nil
}

// sendSync sends a Synchronize input event with the toggle keys in
// keys on.
func (c *Client) sendSync(keys LockKeys) error {
	var buf [pdu.InputPDUHeaderSize + pdu.SyncEventSize]byte
	payload := pdu.AppendInputPDUHeader(buf[:0], 1)
	payload = pdu.AppendSyncEvent(payload, uint32(keys))
	return c.sendDataPDU(pdu.PDUType2Input, payload)
}

// handleUpdatePDU dispatches slow-path update PDU subtypes (bitmap,
// palette, etc.).
func (c *Client) handleUpdatePDU(data []byte) {
	if len(data) < 2 {
		return
	}
	updateType := binary.LittleEndian.Uint16(data[0:2])
	switch updateType {
	case pdu.UpdateBitmap:
		rects, err := pdu.DecodeBitmapUpdateData(data)
		if err != nil {
			c.logPdu.LogAttrs(context.Background(), slog.LevelError, "receiveLoop: bad bitmap update", slog.Any("err", err))
			return
		}
		c.processBitmapRects(rects)
	case pdu.UpdateOrders:
		// Slow-path order update: updateType(2) + pad(2) + numOrders(2) + pad(2) + orderData
		if len(data) < 8 {
			return
		}
		c.handleOrders(data, false)
	case pdu.UpdatePalette:
		// Palette update: updateType(2) + pad(2) + numColors(2) + pad(2) + RGB entries
		c.handlePaletteUpdate(data[2:])
	}
}

// handleFastPathPDU decodes and dispatches fast-path output updates,
// reassembling fragmented updates (FragFirst → FragNext* → FragLast).
// actionByte is the first byte of the fast-path PDU containing security flags
// in bits 6-7 (used for Standard RDP Security decryption).
func (c *Client) handleFastPathPDU(actionByte byte, data []byte) {
	// Fast-path encryption: secFlags in bits 6-7 of the action byte
	secFlags := (actionByte >> 6) & 0x03
	if secFlags != 0 && c.crypto != nil {
		var err error
		data, err = c.crypto.DecryptFastPath(data)
		if err != nil {
			c.discardFastPathPDU()
			c.logSec.LogAttrs(context.Background(), slog.LevelError, "fast-path decrypt error", slog.Any("err", err))
			return
		}
	}

	updates, err := fastpath.DecodeUpdates(c.logFp, data)
	if err != nil {
		c.discardFastPathPDU()
		c.logFp.LogAttrs(context.Background(), slog.LevelError, "fast-path decode error", slog.Any("err", err))
		return
	}

	// Wrap the entire PDU in a single paint so all updates are atomic.
	// Nested beginPaint/endPaint calls inside individual handlers are no-ops.
	c.beginPaint()
	defer c.endPaint()

	for i := range updates {
		u := &updates[i]
		// MPPC bulk decompression (MS-RDPBCGR 3.1.8.4.1)
		if data, ok := c.bulkDecompress(c.logFp, u.Data, u.CompressionFlags); ok {
			c.reassembleFastPath(u.Code, u.Frag, data)
		} else {
			c.fragBuf = c.fragBuf[:0]
		}
	}
}

// discardFastPathPDU drops a pending update when the lost packet could
// contain both a continuation and changes to the shared MPPC history.
func (c *Client) discardFastPathPDU() {
	c.fragBuf = c.fragBuf[:0]
	c.mppcDecomp.Invalidate()
}

// bulkDecompress expands MPPC-compressed data (MS-RDPBCGR 3.1.8.4) and
// passes other data through. It reports false for RDP 6.0 and 6.1 bulk
// compression, which the client does not support, and for corrupt data:
// the caller must drop the PDU.
func (c *Client) bulkDecompress(log *slog.Logger, data []byte, flags uint8) ([]byte, bool) {
	if flags == 0 {
		return data, true
	}
	decompressed, err := c.mppcDecomp.Decompress(data, flags)
	if err != nil {
		if flags&0x0F > mppc.TypeRDP5 {
			log.LogAttrs(context.Background(), slog.LevelWarn, "unsupported bulk compression type", util.Hex2("ctype", flags))
			return nil, false
		}
		log.LogAttrs(context.Background(), slog.LevelError, "MPPC decompress error", slog.Any("err", err))
		return nil, false
	}
	if flags&mppc.FlagCompressed != 0 {
		log.LogAttrs(context.Background(), slog.LevelDebug, "MPPC decompressed",
			slog.Int("compressed", len(data)), slog.Int("decompressed", len(decompressed)))
	}
	return decompressed, true
}

// reassembleFastPath dispatches a complete fast-path update or collects
// its fragments, dropping an update that grows past maxFragReassembly.
func (c *Client) reassembleFastPath(code, frag byte, data []byte) {
	switch frag {
	case fastpath.FragSingle:
		c.dispatchFastPathUpdate(code, data)
		return
	case fastpath.FragFirst:
		c.fragCode = code
		c.fragBuf = append(c.fragBuf[:0], data...)
		return
	}
	if len(c.fragBuf) == 0 {
		return // no FragFirst seen
	}
	if len(c.fragBuf)+len(data) > maxFragReassembly {
		c.logFp.LogAttrs(context.Background(), slog.LevelWarn, "fast-path fragment reassembly exceeds limit, dropping",
			slog.Int("len", len(c.fragBuf)+len(data)))
		c.fragBuf = c.fragBuf[:0]
		return
	}
	c.fragBuf = append(c.fragBuf, data...)
	if frag == fastpath.FragLast {
		c.dispatchFastPathUpdate(c.fragCode, c.fragBuf)
		c.fragBuf = c.fragBuf[:0]
	}
}

// dispatchFastPathUpdate routes a complete (or reassembled) fast-path update
// to the appropriate handler by update code.
func (c *Client) dispatchFastPathUpdate(code byte, data []byte) {
	c.logFp.LogAttrs(context.Background(), slog.LevelDebug, "fast-path update", util.Hex2("code", code), slog.Int("len", len(data)))
	switch code {
	case fastpath.UpdateBitmap:
		c.handleFastPathBitmap(data)
	case fastpath.UpdateOrders:
		c.handleOrders(data, true)
	case fastpath.UpdatePtrNull:
		c.handlePointerNull()
	case fastpath.UpdatePtrDefault:
		c.handlePointerDefault()
	case fastpath.UpdatePtrColor:
		c.handlePointerColor(data)
	case fastpath.UpdatePtrNew:
		c.handlePointerNew(data)
	case fastpath.UpdatePtrLarge:
		c.handlePointerLarge(data)
	case fastpath.UpdatePtrCached:
		c.handlePointerCached(data)
	case fastpath.UpdateSurfCmds:
		c.handleSurfaceCommands(data)
	case fastpath.UpdatePalette:
		// Fast-path palette: skip 2 padding bytes, then palette data
		if len(data) > 2 {
			c.handlePaletteUpdate(data[2:])
		}
	case fastpath.UpdatePtrPosition:
		// Pointer position update — we don't track server-side cursor position
	case fastpath.UpdateSynchronize:
		// Synchronize — no action needed
	}
}

// handleSurfaceCommands parses surface command PDUs (frame markers) and
// sends frame acknowledge responses. The server uses frame markers to track
// rendering progress; the client must acknowledge them when advertising
// CAPSTYPE_FRAME_ACKNOWLEDGE.
//
// Surface command format: cmdType(2 LE) + cmdData...
// Frame marker:  cmdType=0x0004, frameAction(2 LE) + frameId(4 LE)
// frameAction: 0x0000=BEGIN, 0x0001=END
func (c *Client) handleSurfaceCommands(data []byte) {
	off := 0
	for off+2 <= len(data) {
		cmdType := binary.LittleEndian.Uint16(data[off : off+2])
		off += 2
		c.logFp.LogAttrs(context.Background(), slog.LevelDebug, "surface cmd", util.Hex4("type", cmdType))
		switch cmdType {
		case 0x0004: // CMDTYPE_FRAME_MARKER
			if off+6 > len(data) {
				return
			}
			frameAction := binary.LittleEndian.Uint16(data[off : off+2])
			frameID := binary.LittleEndian.Uint32(data[off+2 : off+6])
			off += 6
			if frameAction == 0x0001 { // FRAME_END
				c.sendFrameAcknowledge(frameID)
			}
		case 0x0001, 0x0006: // CMDTYPE_SET_SURFACE_BITS, CMDTYPE_STREAM_SURFACE_BITS
			// TS_SURFCMD_SET_SURF_BITS / TS_SURFCMD_STREAM_SURF_BITS (MS-RDPBCGR 2.2.9.2.1):
			//   destLeft(2) + destTop(2) + destRight(2) + destBottom(2)
			// followed immediately by TS_BITMAP_DATA_EX (MS-RDPBCGR 2.2.9.2.3):
			//   bpp(1) + flags(1) + reserved(1) + codecID(1) + width(2) + height(2) + bitmapDataLength(4)
			// Total header: 8 + 12 = 20 bytes minimum
			if off+20 > len(data) {
				c.logFp.LogAttrs(context.Background(), slog.LevelWarn, "surface bits: header truncated", slog.Int("off", off), slog.Int("need", off+20), slog.Int("have", len(data)))
				return
			}
			destLeft := int(binary.LittleEndian.Uint16(data[off : off+2]))
			destTop := int(binary.LittleEndian.Uint16(data[off+2 : off+4]))
			// off+4: destRight(2), off+6: destBottom(2) — not needed, dimensions from TS_BITMAP_DATA_EX

			// TS_BITMAP_DATA_EX starts at off+8
			// bpp := data[off+8]
			// flags := data[off+9]
			// reserved := data[off+10]
			codecID := data[off+11]
			width := int(binary.LittleEndian.Uint16(data[off+12 : off+14]))
			height := int(binary.LittleEndian.Uint16(data[off+14 : off+16]))
			bitmapDataLength := int(binary.LittleEndian.Uint32(data[off+16 : off+20]))
			payloadStart := off + 20
			if payloadStart+bitmapDataLength > len(data) {
				c.logFp.LogAttrs(context.Background(), slog.LevelWarn, "surface bits: payload truncated", slog.Int("off", off), slog.Int("bitmapDataLen", bitmapDataLength), slog.Int("totalLen", len(data)))
				return
			}
			payload := data[payloadStart : payloadStart+bitmapDataLength]

			c.logFp.LogAttrs(context.Background(), slog.LevelDebug, "surface bits", util.Hex2("codecID", codecID), slog.Int("width", width), slog.Int("height", height), slog.Int("x", destLeft), slog.Int("y", destTop), slog.Int("bytes", bitmapDataLength))
			c.handleSurfaceBits(destLeft, destTop, codecID, width, height, payload)

			// Advance past the entire command: dest rect(8) + TS_BITMAP_DATA_EX header(12) + bitmapData
			off = payloadStart + bitmapDataLength
		default:
			// Unknown surface command — can't determine length, stop parsing.
			return
		}
	}
}

// handleSurfaceBits decodes a codec-compressed bitmap and writes it to
// the framebuffer. It sends the decoded buffer to the display directly,
// avoiding the second copy that emitDirtyRect makes.
func (c *Client) handleSurfaceBits(destLeft, destTop int, codecID byte, width, height int, payload []byte) {
	c.logFp.LogAttrs(context.Background(), slog.LevelDebug, "surface bits", util.Hex2("codecID", codecID), slog.Int("width", width), slog.Int("height", height), slog.Int("x", destLeft), slog.Int("y", destTop), slog.Int("bytes", len(payload)))
	var data []byte
	switch codecID {
	case 0x01: // NSCodec
		var err error
		c.decompBuf, c.nscodecBuf, err = nscodec.Decompress(c.decompBuf, c.nscodecBuf, width, height, payload, c.logFp)
		if err != nil {
			c.logFp.LogAttrs(context.Background(), slog.LevelError, "nscodec decompression failed", slog.Any("err", err))
			return
		}
		// Force alpha=0xFF — RDP desktops are always fully opaque.
		// Servers often send alpha=0 which causes transparency artifacts.
		for i := 3; i < len(c.decompBuf); i += 4 {
			c.decompBuf[i] = 0xFF
		}
		data = c.decompBuf
	case 0x00: // Uncompressed
		data = payload
	default:
		c.logFp.LogAttrs(context.Background(), slog.LevelWarn, "unsupported surface codec", util.Hex2("codecID", codecID))
		return
	}

	if c.framebuf != nil {
		c.framebuf.WriteRect(destLeft, destTop, width, height, data)
	}
	if fn := loadCallback(c, &c.onBitmap); fn != nil {
		fn(&BitmapUpdate{
			X: destLeft, Y: destTop, Width: width, Height: height,
			BitsPerPixel: 32,
			Data:         data,
		})
	}
}

// sendFrameAcknowledge sends a TS_FRAME_ACKNOWLEDGE_PDU for a completed frame.
func (c *Client) sendFrameAcknowledge(frameID uint32) {
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], frameID)
	_ = c.sendDataPDU(pdu.PDUType2FrameAcknowledge, buf[:])
}

// handleOrders decodes drawing orders from a fast-path update, which
// starts with numOrders(2), or a slow-path update, which starts with
// updateType(2), pad(2), numOrders(2) and pad(2).
func (c *Client) handleOrders(data []byte, fastPath bool) {
	var numOrders int
	var orderData []byte
	if fastPath {
		if len(data) < 2 {
			return
		}
		numOrders = int(binary.LittleEndian.Uint16(data[0:2]))
		orderData = data[2:]
	} else {
		if len(data) < 8 {
			return
		}
		numOrders = int(binary.LittleEndian.Uint16(data[4:6]))
		orderData = data[8:]
	}

	// Bracket order batch with beginPaint/endPaint so the display renders
	// only after all orders are applied (prevents flicker during FullWindowDrag).
	c.beginPaint()
	defer c.endPaint()

	ctx := context.Background()
	var start time.Time
	if c.logFp.Enabled(ctx, LevelTrace) {
		start = time.Now()
	}
	c.logPdu.LogAttrs(ctx, slog.LevelDebug, "order batch", slog.Int("numOrders", numOrders), slog.Int("dataLen", len(orderData)))
	orders.DecodeOrders(&c.orderState, orderData, numOrders, c.executeOrder)
	if c.orderState.DebugBailReason != "" {
		c.logPdu.LogAttrs(ctx, slog.LevelWarn, "order decode bail", slog.String("reason", c.orderState.DebugBailReason), slog.Int("numOrders", numOrders))
	}
	if !start.IsZero() {
		c.logFp.LogAttrs(ctx, LevelTrace, "order batch",
			slog.Int("orders", numOrders),
			slog.Duration("total", time.Since(start)))
	}
}

// executeOrder draws a primary order or stores a secondary order in its
// cache. Primary orders need a framebuffer, which they draw into whether
// or not a bitmap callback is set, so that a viewer attaching later
// finds the screen and the glyphs and fragments the orders stored.
func (c *Client) executeOrder(state *orders.DecoderState, ord *orders.Order) {
	if ord.IsSecondary {
		c.executeSecondary(ord)
		return
	}
	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "primary order",
		slog.Int("type", int(ord.Type)),
		slog.Int("bL", int(state.Bounds.Left)), slog.Int("bT", int(state.Bounds.Top)),
		slog.Int("bR", int(state.Bounds.Right)), slog.Int("bB", int(state.Bounds.Bottom)))
	if c.framebuf == nil {
		return
	}
	c.clipActive = ord.HasBounds
	c.clipLeft, c.clipTop = int(state.Bounds.Left), int(state.Bounds.Top)
	c.clipRight, c.clipBottom = int(state.Bounds.Right), int(state.Bounds.Bottom)

	switch ord.Type {
	case orders.OrderGlyphIndex, orders.OrderFastIndex, orders.OrderFastGlyph:
		c.executeText(state, ord.Type)
	case orders.OrderOpaqueRect:
		c.executeOpaqueRect(&state.OpaqueRect)
	case orders.OrderPatBlt:
		c.executePatBlt(&state.PatBlt)
	case orders.OrderDstBlt:
		c.executeDstBlt(&state.DstBlt)
	case orders.OrderScrBlt:
		c.executeScrBlt(&state.ScrBlt)
	case orders.OrderMemBlt:
		c.executeMemBlt(&state.MemBlt)
	case orders.OrderMem3Blt:
		c.executeMem3Blt(&state.Mem3Blt)
	default:
		c.executeShape(state, ord.Type)
	}
}

// executeSecondary stores a glyph, bitmap or brush in its cache.
func (c *Client) executeSecondary(ord *orders.Order) {
	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "secondary order", slog.Int("type", int(ord.SecondaryType)), slog.Int("dataLen", len(ord.SecData)))
	switch ord.SecondaryType {
	case orders.SecondaryCacheGlyph:
		orders.DecodeCacheGlyph(&c.glyphCache, ord.SecData)
	case orders.SecondaryBitmapUncompressed, orders.SecondaryCacheBitmap,
		orders.SecondaryBitmapUncompV2, orders.SecondaryBitmapCompV2:
		c.decompBuf = c.bitmapCache.Decode(ord, c.decompBuf, c.palette())
	case orders.SecondaryCacheBrush:
		c.brushCache.Decode(ord.SecData, c.palette())
	default:
		c.logPdu.LogAttrs(context.Background(), slog.LevelWarn, "unhandled secondary order", slog.Int("type", int(ord.SecondaryType)))
	}
}

// executeShape draws lines, polygons, ellipses and desktop saves, which
// write the framebuffer directly and report the area they changed.
func (c *Client) executeShape(state *orders.DecoderState, typ byte) {
	switch typ {
	case orders.OrderLineTo:
		c.executeLineTo(&state.LineTo)
	case orders.OrderPolyline:
		c.executePolyline(&state.Polyline)
	case orders.OrderPolygonSC:
		c.executePolygonSC(&state.PolygonSC)
	case orders.OrderPolygonCB:
		c.executePolygonCB(&state.PolygonCB)
	case orders.OrderEllipseSC:
		c.executeEllipseSC(&state.EllipseSC)
	case orders.OrderEllipseCB:
		c.executeEllipseCB(&state.EllipseCB)
	case orders.OrderSaveBitmap:
		c.executeSaveBitmap(&state.SaveBitmap)
	}
}

// executeText draws a text order into a tile, or onto the framebuffer
// when the order has no text box (MS-RDPEGDI 2.2.2.2.1.1.2.13).
func (c *Client) executeText(state *orders.DecoderState, typ byte) {
	var pixels []byte
	var x, y, w, h int
	fb, cache, depth, pal := c.framebuf, &c.glyphCache, c.serverBpp, c.palette()
	switch typ {
	case orders.OrderGlyphIndex:
		pixels, x, y, w, h, c.glyphRenderBuf = orders.RenderGlyphIndex(c.glyphRenderBuf, &state.GlyphIndex, cache, depth, pal)
		if pixels == nil {
			x, y, w, h = orders.RenderGlyphIndexFB(fb.Pixels, fb.Width, fb.Height, &state.GlyphIndex, cache, depth, pal)
		}
	case orders.OrderFastIndex:
		pixels, x, y, w, h, c.glyphRenderBuf = orders.RenderFastIndex(c.glyphRenderBuf, &state.FastIndex, cache, depth, pal)
		if pixels == nil {
			x, y, w, h = orders.RenderFastIndexFB(fb.Pixels, fb.Width, fb.Height, &state.FastIndex, cache, depth, pal)
		}
	default:
		pixels, x, y, w, h, c.glyphRenderBuf = orders.RenderFastGlyph(c.glyphRenderBuf, &state.FastGlyph, cache, depth, pal)
		if pixels == nil {
			x, y, w, h = orders.RenderFastGlyphFB(fb.Pixels, fb.Width, fb.Height, &state.FastGlyph, cache, depth, pal)
		}
	}
	if pixels == nil {
		c.emitDirtyRect(x, y, w, h)
		return
	}
	c.drawTile(pixels, x, y, w, h, true)
}

// executeOpaqueRect fills a rectangle with one color.
func (c *Client) executeOpaqueRect(s *orders.OpaqueRectState) {
	var pixels []byte
	var x, y, w, h int
	pixels, x, y, w, h, c.glyphRenderBuf = orders.RenderOpaqueRect(c.glyphRenderBuf, s, c.serverBpp, c.palette())
	if pixels != nil {
		c.drawTile(pixels, x, y, w, h, false)
	}
}

// logBlt records a raster operation after clipping.
func (c *Client) logBlt(name string, r *bltRect, rop byte) {
	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, name,
		slog.Int("x", r.dstX), slog.Int("y", r.dstY), slog.Int("w", r.w), slog.Int("h", r.h),
		slog.Int("sx", r.srcX), slog.Int("sy", r.srcY), slog.Int("rop", int(rop)))
}

// executeDstBlt applies a raster operation to the destination alone.
func (c *Client) executeDstBlt(s *orders.DstBltState) {
	r := bltRect{dstX: int(s.Left), dstY: int(s.Top), w: int(s.Width), h: int(s.Height)}
	if !c.clipBlt(&r, r.w, r.h) {
		return
	}
	c.logBlt("DstBlt", &r, s.Rop)
	c.blit(&r, s.Rop, &whitePattern, nil)
}

// executePatBlt combines a brush with the destination. A hollow brush
// draws nothing unless the operation ignores it.
func (c *Client) executePatBlt(s *orders.PatBltState) {
	if s.BrushStyle == brushNull && s.Rop != ropBlackness && s.Rop != ropWhiteness {
		return
	}
	r := bltRect{dstX: int(s.Left), dstY: int(s.Top), w: int(s.Width), h: int(s.Height)}
	if !c.clipBlt(&r, r.w, r.h) {
		return
	}
	fg := c.color(s.ForeColor)
	p := solidPattern(fg)
	if s.BrushStyle != brushSolid {
		b := c.resolveBrush(s.BrushStyle, s.BrushHatch, &s.BrushExtra)
		p = newPattern(&b, fg, c.color(s.BackColor), s.BrushOrgX, s.BrushOrgY)
	}
	c.logBlt("PatBlt", &r, s.Rop)
	c.blit(&r, s.Rop, &p, nil)
}

// executeScrBlt copies a screen rectangle with a raster operation. It
// reads the whole source first, so source and destination may overlap.
// Destination pixels whose source lies off the screen stay unchanged.
func (c *Client) executeScrBlt(s *orders.ScrBltState) {
	r := bltRect{dstX: int(s.Left), dstY: int(s.Top), srcX: int(s.SrcLeft), srcY: int(s.SrcTop), w: int(s.Width), h: int(s.Height)}
	if !c.clipBlt(&r, c.framebuf.Width, c.framebuf.Height) {
		return
	}
	c.logBlt("ScrBlt", &r, s.Rop)
	need := r.w * r.h * 4
	c.scrBltBuf = slices.Grow(c.scrBltBuf[:0], need)[:need]
	c.framebuf.ReadRect(c.scrBltBuf, r.srcX, r.srcY, r.w, r.h)
	if s.Rop == ropSrcCopy {
		c.framebuf.WriteRect(r.dstX, r.dstY, r.w, r.h, c.scrBltBuf)
		c.emitPixels(r.dstX, r.dstY, r.w, r.h, c.scrBltBuf)
		return
	}
	r.srcX, r.srcY = 0, 0
	c.blit(&r, s.Rop, &whitePattern, &rasterImage{c.scrBltBuf, r.w, r.h})
}

// cachedBitmap returns the source of a MemBlt or Mem3Blt. The low byte
// of the cache ID selects the cache; the high byte is a palette index.
func (c *Client) cachedBitmap(name string, cacheID, index uint16) *orders.CachedBitmap {
	entry := c.bitmapCache.Get(int(cacheID&0xff), int(index))
	if entry == nil {
		c.logPdu.LogAttrs(context.Background(), slog.LevelWarn, name+" cache miss",
			slog.Int("cacheID", int(cacheID&0xff)), slog.Int("cacheIndex", int(index)))
	}
	return entry
}

// executeMemBlt draws a cached bitmap with a raster operation.
func (c *Client) executeMemBlt(s *orders.MemBltState) {
	entry := c.cachedBitmap("MemBlt", s.CacheID, s.CacheIndex)
	if entry == nil {
		return
	}
	r := bltRect{dstX: int(s.Left), dstY: int(s.Top), srcX: int(s.SrcLeft), srcY: int(s.SrcTop), w: int(s.Width), h: int(s.Height)}
	if !c.clipBlt(&r, entry.Width, entry.Height) {
		return
	}
	c.logBlt("MemBlt", &r, s.Rop)
	c.blit(&r, s.Rop, &whitePattern, &rasterImage{entry.Data, entry.Width, entry.Height})
}

// executeMem3Blt draws a cached bitmap combined with a brush. Solid,
// hollow and unresolved brushes have no set bits, so they use the
// foreground color.
func (c *Client) executeMem3Blt(s *orders.Mem3BltState) {
	entry := c.cachedBitmap("Mem3Blt", s.CacheID, s.CacheIndex)
	if entry == nil {
		return
	}
	r := bltRect{dstX: int(s.Left), dstY: int(s.Top), srcX: int(s.SrcLeft), srcY: int(s.SrcTop), w: int(s.Width), h: int(s.Height)}
	if !c.clipBlt(&r, entry.Width, entry.Height) {
		return
	}
	b, _ := c.lookupBrush(s.BrushStyle, s.BrushHatch, &s.BrushExtra)
	p := newPattern(&b, c.color(s.ForeColor), c.color(s.BackColor), s.BrushOrgX, s.BrushOrgY)
	c.logBlt("Mem3Blt", &r, s.Rop)
	c.blit(&r, s.Rop, &p, &rasterImage{entry.Data, entry.Width, entry.Height})
}

// executeLineTo draws a line directly into the framebuffer.
func (c *Client) executeLineTo(s *orders.LineToState) {
	x, y, w, h := orders.DrawLineTo(c.framebuf.Pixels, c.framebuf.Width, c.framebuf.Height, s, c.serverBpp, c.palette())
	c.emitDirtyRect(x, y, w, h)
}

// executePolyline draws connected line segments directly into the framebuffer.
func (c *Client) executePolyline(s *orders.PolylineState) {
	var x, y, w, h int
	x, y, w, h, c.polyDeltaBuf = orders.DrawPolyline(
		c.framebuf.Pixels, c.framebuf.Width, c.framebuf.Height, s, c.polyDeltaBuf, c.serverBpp, c.palette())
	c.emitDirtyRect(x, y, w, h)
}

// executeEllipseSC draws a solid-color ellipse directly into the framebuffer.
func (c *Client) executeEllipseSC(s *orders.EllipseSCState) {
	x, y, w, h := orders.DrawEllipseSC(c.framebuf.Pixels, c.framebuf.Width, c.framebuf.Height, s, c.serverBpp, c.palette())
	c.emitDirtyRect(x, y, w, h)
}

// executePolygonSC fills a solid-color polygon directly in the
// framebuffer.
func (c *Client) executePolygonSC(s *orders.PolygonSCState) {
	var x, y, w, h int
	x, y, w, h, c.polyDeltaBuf = orders.DrawPolygonSC(
		c.framebuf.Pixels, c.framebuf.Width, c.framebuf.Height, s, c.polyDeltaBuf, c.serverBpp, c.palette())
	c.emitDirtyRect(x, y, w, h)
}

// executePolygonCB draws a brush-filled polygon directly into the framebuffer.
func (c *Client) executePolygonCB(s *orders.PolygonCBState) {
	if s.BrushStyle == brushNull {
		return
	}
	fg, bg := c.color(s.ForeColor), c.color(s.BackColor)
	b := c.resolveBrush(s.BrushStyle, s.BrushHatch, &s.BrushExtra)
	var x, y, w, h int
	x, y, w, h, c.polyDeltaBuf = orders.DrawPolygonCB(
		c.framebuf.Pixels, c.framebuf.Width, c.framebuf.Height, s, c.polyDeltaBuf, c.serverBpp,
		b.mono, b.color, b.isColor,
		fg[0], fg[1], fg[2], bg[0], bg[1], bg[2],
		int(s.BrushOrgX), int(s.BrushOrgY), s.Rop2)
	c.emitDirtyRect(x, y, w, h)
}

// executeEllipseCB draws a brush-filled ellipse directly into the framebuffer.
func (c *Client) executeEllipseCB(s *orders.EllipseCBState) {
	if s.BrushStyle == brushNull {
		return
	}
	fg, bg := c.color(s.ForeColor), c.color(s.BackColor)
	b := c.resolveBrush(s.BrushStyle, s.BrushHatch, &s.BrushExtra)
	x, y, w, h := orders.DrawEllipseCB(
		c.framebuf.Pixels, c.framebuf.Width, c.framebuf.Height, s, c.serverBpp,
		b.mono, b.color, b.isColor,
		fg[0], fg[1], fg[2], bg[0], bg[1], bg[2],
		int(s.BrushOrgX), int(s.BrushOrgY), s.Rop2)
	c.emitDirtyRect(x, y, w, h)
}

// executeSaveBitmap handles the SaveBitmap/DesktopSave primary order.
// Action 0 saves a framebuffer rectangle to cache; action 1 restores it.
func (c *Client) executeSaveBitmap(s *orders.SaveBitmapState) {
	if c.desktopSaveBuf == nil {
		return
	}

	left := int(s.Left)
	top := int(s.Top)
	right := int(s.Right)
	bottom := int(s.Bottom)

	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "SaveBitmap",
		slog.Int("action", int(s.Action)), slog.Int("offset", int(s.Offset)),
		slog.Int("left", left), slog.Int("top", top),
		slog.Int("right", right), slog.Int("bottom", bottom))

	if s.Action == 0 {
		// Save: copy framebuffer region into desktop cache
		c.desktopSaveBuf.Save(s.Offset, left, top, right, bottom,
			c.framebuf.Pixels, c.framebuf.Width, c.framebuf.Height)
	} else {
		// Restore: copy desktop cache back into framebuffer
		x, y, w, h := c.desktopSaveBuf.Restore(s.Offset, left, top, right, bottom,
			c.framebuf.Pixels, c.framebuf.Width, c.framebuf.Height)
		if w > 0 && h > 0 {
			c.emitDirtyRect(x, y, w, h)
		}
	}
}

// handlePaletteUpdate processes a palette update, TS_UPDATE_PALETTE_DATA
// (MS-RDPBCGR 2.2.9.1.1.3.1.1): pad(2), numColors(u16), pad(2), then
// three bytes of red, green and blue per entry.
func (c *Client) handlePaletteUpdate(data []byte) {
	if len(data) < 6 {
		return
	}
	nColors := int(binary.LittleEndian.Uint16(data[2:4]))
	off := 6
	if off+nColors*3 > len(data) {
		nColors = (len(data) - off) / 3
	}
	if c.framebuf != nil {
		for i := 0; i < nColors && i < 256; i++ {
			c.framebuf.Palette[i] = [3]byte{data[off], data[off+1], data[off+2]}
			off += 3
		}
		c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "palette update", slog.Int("colors", nColors))
	}
}

// handlePointerNull notifies the callback to hide the cursor.
func (c *Client) handlePointerNull() {
	c.notifyPointer(&PointerUpdate{Type: PointerNull})
}

// handlePointerDefault notifies the callback to restore the default OS cursor.
func (c *Client) handlePointerDefault() {
	c.notifyPointer(&PointerUpdate{Type: PointerDefault})
}

// pointerListener is an OnPointer callback with the lock that holds its
// live updates back until the pointer it was set with has reached it.
type pointerListener struct {
	fn func(*PointerUpdate)
	mu sync.Mutex
}

// notifyPointer makes u the current pointer and gives it to the OnPointer
// callback, after the pointer that callback was set with.
func (c *Client) notifyPointer(u *PointerUpdate) {
	c.cbMu.Lock()
	c.pointer = u
	l := c.onPointer
	c.cbMu.Unlock()
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fn(u)
}

// resetPointer gives a new connection the default pointer, which it has
// until its server shows another, unless that is the current one already.
// Only the goroutine that reconnects delivers pointers at that point.
func (c *Client) resetPointer() {
	c.cbMu.RLock()
	current := c.pointer
	c.cbMu.RUnlock()
	if current != nil && current.Type != PointerDefault {
		c.notifyPointer(&PointerUpdate{Type: PointerDefault})
	}
}

// handlePointerColor decodes a 24bpp color pointer update, caches it
// and notifies.
func (c *Client) handlePointerColor(data []byte) {
	pu, buf, err := pointer.DecodeColorPointer(c.logPtr, c.pointerBuf, data)
	if err != nil {
		c.logPtr.LogAttrs(context.Background(), slog.LevelError, "pointer color decode failed", slog.Any("err", err))
		return
	}
	c.pointerBuf = buf
	c.cacheAndNotifyPointer(&pu)
}

// handlePointerNew decodes a variable-bpp pointer update, caches it and
// notifies.
func (c *Client) handlePointerNew(data []byte) {
	pu, buf, err := pointer.DecodeNewPointer(c.logPtr, c.pointerBuf, data)
	if err != nil {
		c.logPtr.LogAttrs(context.Background(), slog.LevelError, "pointer new decode failed", slog.Any("err", err))
		return
	}
	c.pointerBuf = buf
	c.cacheAndNotifyPointer(&pu)
}

// handlePointerLarge decodes a large pointer update with 32-bit lengths,
// caches it and notifies.
func (c *Client) handlePointerLarge(data []byte) {
	pu, buf, err := pointer.DecodeLargePointer(c.logPtr, c.pointerBuf, data)
	if err != nil {
		c.logPtr.LogAttrs(context.Background(), slog.LevelError, "pointer large decode failed", slog.Any("err", err))
		return
	}
	c.pointerBuf = buf
	c.cacheAndNotifyPointer(&pu)
}

// handlePointerCached looks up a cached pointer by index and notifies.
func (c *Client) handlePointerCached(data []byte) {
	idx, err := pointer.DecodeCached(data)
	if err != nil {
		c.logPtr.LogAttrs(context.Background(), slog.LevelError, "pointer cached decode failed", slog.Any("err", err))
		return
	}
	if int(idx) < len(c.pointerCache) && c.pointerCache[idx] != nil {
		c.notifyPointer(c.pointerCache[idx])
	} else {
		c.notifyPointer(&PointerUpdate{Type: PointerCached, CacheIndex: idx})
	}
}

// cacheAndNotifyPointer stores an owned copy of the pointer RGBA data in the
// cache (since pointerBuf is reused) and notifies the callback. It drops a
// shape whose cache index is past the cache the client advertised, so
// that no viewer caches more pointers than that.
func (c *Client) cacheAndNotifyPointer(pu *pointer.Update) {
	if int(pu.CacheIndex) >= len(c.pointerCache) {
		c.logPtr.LogAttrs(context.Background(), slog.LevelWarn, "pointer cache index past the advertised cache",
			slog.Int("cacheIndex", int(pu.CacheIndex)), slog.Int("cacheSize", len(c.pointerCache)))
		return
	}
	update := &PointerUpdate{
		Type:       PointerShape,
		CacheIndex: pu.CacheIndex,
		HotSpotX:   pu.HotSpotX,
		HotSpotY:   pu.HotSpotY,
		Width:      pu.Width,
		Height:     pu.Height,
		Data:       make([]byte, len(pu.Data)),
	}
	copy(update.Data, pu.Data)
	c.pointerCache[pu.CacheIndex] = update
	c.notifyPointer(update)
}

// handleSlowPathPointer dispatches slow-path pointer PDUs (PDUType2Pointer).
// Wire: messageType(u16) + pad(u16) + pointer data.
func (c *Client) handleSlowPathPointer(data []byte) {
	if len(data) < 4 {
		return
	}
	msgType := binary.LittleEndian.Uint16(data[0:2])
	payload := data[4:]

	switch msgType {
	case pointer.MsgPtrSystem:
		sysType, err := pointer.DecodeSystem(payload)
		if err != nil {
			return
		}
		switch sysType {
		case pointer.SystemPtrNull:
			c.handlePointerNull()
		default:
			c.handlePointerDefault()
		}
	case pointer.MsgPtrColor:
		c.handlePointerColor(payload)
	case pointer.MsgPtrNew:
		c.handlePointerNew(payload)
	case pointer.MsgPtrLarge:
		c.handlePointerLarge(payload)
	case pointer.MsgPtrCached:
		c.handlePointerCached(payload)
	case pointer.MsgPtrPosition:
		// Server-side position update — we don't track this
	}
}

// registerChannelHandler registers a handler for a named static virtual
// channel. The handler receives the channel ID and the payload after
// its CHANNEL_PDU_HEADER.
func (c *Client) registerChannelHandler(name string, handler func(uint16, []byte)) {
	if c.channelHandlers == nil {
		c.channelHandlers = make(map[string]func(uint16, []byte))
	}
	c.channelHandlers[name] = handler
}

// handleVirtualChannelData delivers a static virtual channel message to
// the channel's handler once all its chunks have arrived. Each chunk
// starts with a CHANNEL_PDU_HEADER (MS-RDPBCGR 2.2.6.1.1): the message's
// total length and the chunk's flags. decryptSlowPath has already
// decrypted the data.
func (c *Client) handleVirtualChannelData(channelID uint16, data []byte) {
	name := c.channelMap[channelID]
	if name == "" {
		c.log.LogAttrs(context.Background(), slog.LevelWarn, "VC data on unmapped channel", slog.Int("channelID", int(channelID)), slog.Int("bytes", len(data)))
		return
	}
	handler := c.channelHandlers[name]
	if handler == nil {
		c.log.LogAttrs(context.Background(), slog.LevelWarn, "VC data but no handler registered", slog.String("channel", name), slog.Int("channelID", int(channelID)))
		return
	}
	if len(data) < 8 {
		return
	}
	total, flags := binary.LittleEndian.Uint32(data[0:4]), binary.LittleEndian.Uint32(data[4:8])
	if message, ok := c.reassemble(channelID, name, total, flags, data[8:]); ok {
		handler(channelID, message)
	}
}

// Limits on unfinished static virtual channel messages, counted by the
// total length each declares.
const (
	maxChannelMessage = 64 << 20  // one message
	maxChannelPending = 256 << 20 // all channels together
)

// channelMessage collects the chunks of one static virtual channel
// message, up to the total length its first chunk declares.
type channelMessage struct {
	data  []byte
	total int
}

// reassemble adds a chunk to its channel's message and returns the
// message once the last chunk arrives. A first chunk starts a new
// message; a message that grows past its declared length is dropped.
func (c *Client) reassemble(channelID uint16, name string, total, flags uint32, chunk []byte) ([]byte, bool) {
	const (
		channelFlagFirst uint32 = 0x00000001
		channelFlagLast  uint32 = 0x00000002
	)
	first, last := flags&channelFlagFirst != 0, flags&channelFlagLast != 0
	if first {
		c.dropMessage(channelID)
		if last {
			return chunk, true
		}
		c.startMessage(channelID, name, total, chunk)
		return nil, false
	}
	m, ok := c.vcReassembly[channelID]
	if !ok {
		c.log.LogAttrs(context.Background(), slog.LevelWarn, "VC chunk without FIRST, dropping", slog.String("channel", name), util.Hex8("flags", flags))
		return nil, false
	}
	if len(m.data)+len(chunk) > m.total {
		c.log.LogAttrs(context.Background(), slog.LevelWarn, "VC message exceeds its declared length, dropping",
			slog.String("channel", name), slog.Int("totalLen", m.total))
		c.dropMessage(channelID)
		return nil, false
	}
	m.data = append(m.data, chunk...)
	if !last {
		c.vcReassembly[channelID] = m
		return nil, false
	}
	c.dropMessage(channelID)
	return m.data, true
}

// startMessage begins a message of total bytes when it fits the limits
// for one message and for all unfinished messages together.
func (c *Client) startMessage(channelID uint16, name string, total uint32, chunk []byte) {
	if total > maxChannelMessage || c.vcReassemblyTotal+int(total) > maxChannelPending {
		c.log.LogAttrs(context.Background(), slog.LevelWarn, "VC message too large, dropping",
			slog.String("channel", name), slog.Int("pending", c.vcReassemblyTotal), slog.Int("totalLen", int(total)))
		return
	}
	if c.vcReassembly == nil {
		c.vcReassembly = make(map[uint16]channelMessage)
	}
	// Reserve no more than the chunk needs: the declared length is the
	// server's claim, and the data grows as it arrives.
	c.vcReassembly[channelID] = channelMessage{data: slices.Clone(chunk), total: int(total)}
	c.vcReassemblyTotal += int(total)
}

// dropMessage discards the channel's unfinished message, if any.
func (c *Client) dropMessage(channelID uint16) {
	if m, ok := c.vcReassembly[channelID]; ok {
		c.vcReassemblyTotal -= m.total
		delete(c.vcReassembly, channelID)
	}
}

// vcChunkSize is the maximum virtual channel chunk size (MS-RDPBCGR 2.2.1.3.2).
// Larger messages span multiple CHANNEL_PDU_HEADER packets.
const vcChunkSize = 1600

// maxFragReassembly bounds fast-path data pending a final fragment.
const maxFragReassembly = 64 * 1024 * 1024 // 64 MB

// staticChannelID looks up an assigned channel or returns zero.
func (c *Client) staticChannelID(name string) uint16 {
	for id, assigned := range c.channelMap {
		if assigned == name {
			return id
		}
	}
	return 0
}

// sendChannelData sends data on a named static virtual channel.
// Prepends CHANNEL_PDU_HEADER and wraps in MCS/X.224/TPKT.
// Hold writeMu across all fragments of a message.
func (c *Client) sendChannelData(name string, data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	channelID := c.staticChannelID(name)
	if channelID == 0 {
		return fmt.Errorf("channel %q not found", name)
	}
	const (
		channelFlagFirst        uint32 = 0x00000001
		channelFlagLast         uint32 = 0x00000002
		channelFlagShowProtocol uint32 = 0x00000010
	)

	showProto := c.channelOpts[channelID]&mcs.ChannelOptionShowProtocol != 0
	size := len(data)
	if size > min(math.MaxInt, math.MaxUint32) {
		return fmt.Errorf("channel message too large: %d bytes", size)
	}
	totalLen := uint32(size)

	for off := 0; off < size; {
		end := off + min(vcChunkSize, size-off)
		chunk := data[off:end]

		// CHANNEL_PDU_HEADER flags
		var flags uint32
		if off == 0 {
			flags |= channelFlagFirst
		}
		if end == size {
			flags |= channelFlagLast
		}
		if showProto {
			flags |= channelFlagShowProtocol
		}

		// CHANNEL_PDU_HEADER: totalLength(4) + flags(4) + chunk
		pdu := make([]byte, 8+len(chunk))
		binary.LittleEndian.PutUint32(pdu[0:4], totalLen)
		binary.LittleEndian.PutUint32(pdu[4:8], flags)
		copy(pdu[8:], chunk)

		var payload []byte
		if c.crypto != nil {
			payload = c.crypto.Encrypt(pdu, sec.Encrypt)
		} else {
			payload = pdu
		}

		if err := c.writeMCSData(channelID, payload); err != nil {
			return err
		}
		off = end
	}
	return nil
}

// handleFastPathBitmap decodes a fast-path bitmap update and delivers rects.
func (c *Client) handleFastPathBitmap(data []byte) {
	rects, err := pdu.DecodeFastPathBitmapUpdate(data)
	if err != nil {
		c.logFp.LogAttrs(context.Background(), slog.LevelError, "fast-path bitmap decode error", slog.Any("err", err))
		return
	}
	c.processBitmapRects(rects)
}

// processBitmapRects draws the rectangles of a slow-path or fast-path
// bitmap update into the framebuffer, also without a bitmap callback,
// and sends each to the display when there is one. The callback
// receives one reused BitmapUpdate, since it runs synchronously.
func (c *Client) processBitmapRects(rects []pdu.BitmapData) {
	onBitmapFn := loadCallback(c, &c.onBitmap)

	// Bracket bitmap batch with beginPaint/endPaint so the display renders
	// only after all rects are applied (prevents flicker during FullWindowDrag).
	c.beginPaint()
	defer c.endPaint()

	ctx := context.Background()
	trace := bitmapTrace{on: c.logFp.Enabled(ctx, LevelTrace)}
	start := trace.now()
	var update BitmapUpdate
	for i := range rects {
		c.drawBitmap(i, &rects[i], &update, onBitmapFn, &trace)
	}
	if trace.on {
		c.logFp.LogAttrs(ctx, LevelTrace, "bitmap batch",
			slog.Int("rects", len(rects)),
			slog.Duration("decompress", trace.decompress),
			slog.Duration("framebuf", trace.framebuf),
			slog.Duration("callback", trace.callback),
			slog.Duration("total", time.Since(start)))
	}
}

// bitmapTrace adds up where a bitmap batch spends its time while trace
// logging is enabled.
type bitmapTrace struct {
	on                             bool
	decompress, framebuf, callback time.Duration
}

// now returns the current time while tracing, or the zero time.
func (t *bitmapTrace) now() time.Time {
	if t.on {
		return time.Now()
	}
	return time.Time{}
}

// add adds the time since start to *d while tracing.
func (t *bitmapTrace) add(d *time.Duration, start time.Time) {
	if t.on {
		*d += time.Since(start)
	}
}

// drawBitmap decodes one rectangle and draws the part of its image
// that the destination covers, starting at the image's top-left pixel
// (MS-RDPBCGR 2.2.9.1.1.3.1.2.2). 8 bpp pixels reach the display as
// RGBA from the framebuffer; other depths keep their wire format.
func (c *Client) drawBitmap(i int, r *pdu.BitmapData, update *BitmapUpdate, onBitmapFn func(*BitmapUpdate), trace *bitmapTrace) {
	ctx := context.Background()
	bpp := int(r.BitsPerPixel)
	c.logFp.LogAttrs(ctx, slog.LevelDebug, "bitmap rect",
		slog.Int("i", i),
		slog.Int("destL", int(r.DestLeft)), slog.Int("destT", int(r.DestTop)),
		slog.Int("destR", int(r.DestRight)), slog.Int("destB", int(r.DestBottom)),
		slog.Int("W", int(r.Width)), slog.Int("H", int(r.Height)),
		slog.Int("bpp", bpp), slog.Int("flags", int(r.Flags)),
		slog.Int("dataLen", len(r.Data)))

	t := trace.now()
	data, err := c.bitmapPixels(r)
	trace.add(&trace.decompress, t)
	if err != nil {
		c.logFp.LogAttrs(ctx, slog.LevelError, "bitmap decoding failed", slog.Any("err", err))
		return
	}
	w, h := int(r.Width), int(r.Height)
	cx := min(int(r.DestRight)-int(r.DestLeft)+1, w)
	cy := min(int(r.DestBottom)-int(r.DestTop)+1, h)
	if cx <= 0 || cy <= 0 {
		return
	}
	data = cropBitmap(data, w, h, cx, cy, bppToBytes(bpp))
	x, y := int(r.DestLeft), int(r.DestTop)
	if c.framebuf != nil {
		t = trace.now()
		c.framebuf.WriteRectBpp(x, y, cx, cy, bpp, cx, data)
		trace.add(&trace.framebuf, t)
	}

	t = trace.now()
	if bpp == 8 && c.framebuf != nil {
		c.emitDirtyRect(x, y, cx, cy)
	} else if onBitmapFn != nil {
		*update = BitmapUpdate{X: x, Y: y, Width: cx, Height: cy, BitsPerPixel: bpp, Data: data}
		onBitmapFn(update)
	}
	trace.add(&trace.callback, t)
}

// bitmapPixels decodes a rectangle into bottom-up rows of Width pixels,
// RGBA at 32 bpp and the wire format otherwise. Compressed data is
// interleaved RLE, or RDP 6.0 planar at 32 bpp.
func (c *Client) bitmapPixels(r *pdu.BitmapData) ([]byte, error) {
	w, h, bpp := int(r.Width), int(r.Height), int(r.BitsPerPixel)
	var pixels []byte
	var err error
	switch {
	case r.Flags&pdu.BitmapCompression == 0:
		pixels, err = uncompressedRows(c.decompBuf, w, h, bpp, r.Data)
	case bpp == 32:
		// Planar data carries no TS_CD_HEADER.
		pixels, err = rle.DecompressPlanar(c.decompBuf, w, h, r.Data)
	default:
		pixels, err = rle.DecompressInto(c.decompBuf, w, h, bpp, interleavedData(r))
	}
	if err != nil {
		return nil, err
	}
	c.decompBuf = pixels
	return pixels, nil
}

// interleavedData strips the TS_CD_HEADER unless the flags omit it, and
// keeps no more than the compressed size it declares.
func interleavedData(r *pdu.BitmapData) []byte {
	data := r.Data
	if r.Flags&pdu.NoBitmapCompressionHdr != 0 || len(data) <= 8 {
		return data
	}
	size := int(binary.LittleEndian.Uint16(data[2:4]))
	data = data[8:]
	if size > 0 && size < len(data) {
		data = data[:size]
	}
	return data
}

// uncompressedRows copies uncompressed rows into dst without their
// padding and converts 32 bpp pixels to RGBA. Rows arrive bottom-up,
// packed or padded to a multiple of four bytes; any other length is
// rejected.
func uncompressedRows(dst []byte, w, h, bpp int, data []byte) ([]byte, error) {
	size := bppToBytes(bpp)
	row := w * size
	if row <= 0 || h <= 0 {
		return nil, fmt.Errorf("%w: %dx%d at %d bpp", errBitmapFormat, w, h, bpp)
	}
	stride := row
	if len(data) != row*h {
		stride = (row + 3) &^ 3
		if len(data) != stride*h {
			return nil, fmt.Errorf("%w: %d bytes for %dx%d at %d bpp", errBitmapFormat, len(data), w, h, bpp)
		}
	}
	dst = slices.Grow(dst[:0], row*h)[:row*h]
	for y := range h {
		out, in := dst[y*row:(y+1)*row], data[y*stride:y*stride+row]
		if bpp == 32 {
			bgrxRow(out, in)
		} else {
			copy(out, in)
		}
	}
	return dst, nil
}

// cropBitmap keeps the top-left w×h pixels of a bottom-up image whose
// rows hold width pixels of size bytes, compacting the rows in place.
func cropBitmap(data []byte, width, height, w, h, size int) []byte {
	stride, row := width*size, w*size
	data = data[(height-h)*stride:]
	if row == stride {
		return data[:h*row]
	}
	for y := 1; y < h; y++ {
		copy(data[y*row:(y+1)*row], data[y*stride:y*stride+row])
	}
	return data[:h*row]
}

// State returns the current connection state
func (c *Client) State() ConnectionState {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.state
}

// setState ignores late progress from a canceled handshake.
func (c *Client) setState(state ConnectionState) {
	c.stateMu.Lock()
	if !c.closed {
		c.state = state
	}
	c.stateMu.Unlock()
}

// loadCallback reads a callback field under cbMu, so viewers may replace
// callbacks while the session's goroutines run.
func loadCallback[T any](c *Client, field *T) T {
	c.cbMu.RLock()
	defer c.cbMu.RUnlock()
	return *field
}

// loadHandler reads a channel handler for a public method, which can run
// while the connection creates the handler or a reconnect clears it.
func loadHandler[T any](c *Client, field *T) T {
	c.handlerMu.RLock()
	defer c.handlerMu.RUnlock()
	return *field
}

// storeHandler sets a channel handler that public methods read with
// [loadHandler].
func storeHandler[T any](c *Client, field *T, handler T) {
	c.handlerMu.Lock()
	*field = handler
	c.handlerMu.Unlock()
}

// OnBitmap sets the callback for bitmap updates. The client draws bitmap
// updates and drawing orders into its framebuffer whether or not a
// callback is set, so a viewer that sets one after Connect can start from
// FramebufferTopDown.
func (c *Client) OnBitmap(fn func(*BitmapUpdate)) {
	c.cbMu.Lock()
	c.onBitmap = fn
	c.cbMu.Unlock()
}

// OnStridedBitmap sets the callback for EGFX bitmap updates with
// strided surface data. Data points directly into the surface buffer;
// the callback must not retain it. stride is the byte offset between
// consecutive rows (may be wider than w*4). This is only called for GFX
// pipeline updates. Non-GFX updates still use OnBitmap.
func (c *Client) OnStridedBitmap(fn func(x, y, w, h int, data []byte, stride int)) {
	c.cbMu.Lock()
	c.onStridedBitmap = fn
	c.cbMu.Unlock()
}

// OnH264Frame sets the callback for H.264 pass-through frames.
// When set, the client advertises AVC support in EGFX capabilities
// and forwards raw H.264 NAL units instead of decoding them.
// Must be set before Connect().
func (c *Client) OnH264Frame(fn func(*egfx.H264Frame)) {
	c.cbMu.Lock()
	c.onH264Frame = fn
	c.cbMu.Unlock()
}

// OnBeginPaint sets the callback invoked before a batch of display updates
// (an EGFX frame flush, every update of a fast-path packet, or a slow-path
// bitmap or order update). The display can acquire a lock here so that all
// per-rect bitmap callbacks within the batch are applied atomically.
func (c *Client) OnBeginPaint(fn func()) {
	c.cbMu.Lock()
	c.onBeginPaint = fn
	c.cbMu.Unlock()
}

// OnEndPaint sets the callback invoked after all updates in a batch have
// been emitted. The display should release any lock acquired in OnBeginPaint.
func (c *Client) OnEndPaint(fn func()) {
	c.cbMu.Lock()
	c.onEndPaint = fn
	c.cbMu.Unlock()
}

// OnPaint sets the OnBeginPaint and OnEndPaint callbacks together. A
// batch calls the end callback that was set with the begin callback it
// started with, even if either is replaced during the batch; the
// replacements take effect at the next batch. Use OnPaint to replace
// both from another goroutine while the session draws, so that no batch
// starts with one old callback and one new.
func (c *Client) OnPaint(begin, end func()) {
	c.cbMu.Lock()
	c.onBeginPaint, c.onEndPaint = begin, end
	c.cbMu.Unlock()
}

// beginPaint calls the OnBeginPaint callback unless a paint is already
// open, and keeps the OnEndPaint callback set with it for endPaint.
// Nested calls, such as the bitmap and order handlers inside a fast-path
// PDU, only count, so that the outermost endPaint closes it.
func (c *Client) beginPaint() {
	c.paintDepth++
	if c.paintDepth > 1 {
		return
	}
	c.cbMu.RLock()
	begin, end := c.onBeginPaint, c.onEndPaint
	c.cbMu.RUnlock()
	if begin != nil {
		c.paintEnd = end
		begin()
	}
}

// endPaint calls the end callback kept by the outermost beginPaint, if
// that call opened a paint.
func (c *Client) endPaint() {
	c.paintDepth--
	if c.paintDepth > 0 {
		return
	}
	end := c.paintEnd
	c.paintEnd = nil
	if end != nil {
		end()
	}
}

// OnPointer sets the callback for pointer (cursor) updates. Shapes use
// cache indexes below [caps.PointerCacheSize]. A cached pointer comes as
// the update its shape first came in, so a viewer can reuse what it made
// from it; the update must not be changed.
//
// When the session has already shown a pointer, OnPointer calls fn with
// it before returning, on the goroutine that calls OnPointer, so that a
// viewer set after Connect shows the current cursor. Updates that arrive
// meanwhile wait for that call and follow it. A reconnect gives the new
// connection the default pointer until its server shows another.
func (c *Client) OnPointer(fn func(*PointerUpdate)) {
	var l *pointerListener
	if fn != nil {
		l = &pointerListener{fn: fn}
		l.mu.Lock()
		defer l.mu.Unlock()
	}
	c.cbMu.Lock()
	c.onPointer = l
	current := c.pointer
	c.cbMu.Unlock()
	if l != nil && current != nil {
		fn(current)
	}
}

// OnResize sets the callback invoked after the server completes a
// session resize (deactivation/reactivation) or resets the graphics
// pipeline, and after connecting when the server chose another desktop
// size than the one requested. The width and height are the server's,
// in pixels.
func (c *Client) OnResize(fn func(width, height int)) {
	c.cbMu.Lock()
	c.onResize = fn
	c.cbMu.Unlock()
}

// OnDynChannel sets the callback for when the server creates a dynamic
// virtual channel.
func (c *Client) OnDynChannel(fn func(name string, ch *dvc.DynChannel)) {
	c.cbMu.Lock()
	c.onDynChannel = fn
	c.cbMu.Unlock()
}

// OnDisconnect sets the callback for a terminal disconnect. With automatic
// reconnect enabled it reports exhausted retries, or the original failure
// if the server ends or redirects the session, credentials are refused,
// or the certificate verifier rejects the server. [Client.SessionDone]
// closes first. Local Close and initial Connect failures are silent.
func (c *Client) OnDisconnect(fn func(error)) {
	c.cbMu.Lock()
	c.onDisconnect = fn
	c.cbMu.Unlock()
}

// OnReconnecting sets the callback fired once per recovery, including
// reconnect-based resizes. [Client.Done] closes before the callback.
// Return promptly so that the first attempt can start.
func (c *Client) OnReconnecting(fn func()) {
	c.cbMu.Lock()
	c.onReconnecting = fn
	c.cbMu.Unlock()
}

// ReconnectAttempt describes an attempt of automatic recovery that is
// about to wait. A reconnect-based resize makes no such attempts.
type ReconnectAttempt struct {
	Number int           // counts from 1 in each recovery
	Limit  int           // [Options.MaxReconnectAttempts], 0 for no limit
	Delay  time.Duration // wait before dialing, from when the callback returns
	Err    error         // the loss, or the previous attempt's failure
}

// OnReconnectAttempt sets the callback fired before each attempt of a
// recovery waits, after [Client.OnReconnecting]. The first wait is up to
// a second, and each later one up to twice as long, at most 30 seconds.
// Return promptly: the wait starts when the callback returns.
func (c *Client) OnReconnectAttempt(fn func(ReconnectAttempt)) {
	c.cbMu.Lock()
	c.onReconnectTry = fn
	c.cbMu.Unlock()
}

// OnReconnected sets the callback fired when a replacement is ready.
// The reader is already running. A loss before the announcement can
// skip this callback. The next OnReconnecting or OnDisconnect waits
// for this callback to return, even if [Client.Done] closes sooner.
func (c *Client) OnReconnected(fn func()) {
	c.cbMu.Lock()
	c.onReconnected = fn
	c.cbMu.Unlock()
}

// GetOnDisconnect returns the current disconnect callback.
func (c *Client) GetOnDisconnect() func(error) { return loadCallback(c, &c.onDisconnect) }

// GetOnReconnecting returns the current reconnecting callback.
func (c *Client) GetOnReconnecting() func() { return loadCallback(c, &c.onReconnecting) }

// GetOnReconnectAttempt returns the current reconnect attempt callback.
func (c *Client) GetOnReconnectAttempt() func(ReconnectAttempt) {
	return loadCallback(c, &c.onReconnectTry)
}

// GetOnReconnected returns the current reconnected callback.
func (c *Client) GetOnReconnected() func() { return loadCallback(c, &c.onReconnected) }

// OnClipboardUpdate sets the callback invoked when the remote clipboard
// changes. hasText is true if the server advertises CF_UNICODETEXT;
// hasImage is true if the server advertises CF_DIB. Call
// RequestClipboard / RequestClipboardImage to fetch the data. A copy the
// server reported before any callback was set, and that no local copy
// has replaced since, goes to fn at once: set OnClipboardText and
// OnClipboardImage first.
func (c *Client) OnClipboardUpdate(fn func(hasText, hasImage bool)) {
	c.cbMu.Lock()
	c.onClipboardUpdate = fn
	unreported := c.clipUnreported
	if fn != nil {
		c.clipUnreported = nil
	}
	c.cbMu.Unlock()
	if fn != nil && unreported != nil {
		fn(unreported.hasText, unreported.hasImage)
	}
}

// clipFormats holds the formats a remote copy offers.
type clipFormats struct{ hasText, hasImage bool }

// reportRemoteCopy passes a remote copy's formats to the OnClipboardUpdate
// callback, or keeps them for the callback set next: the desktop viewers
// set theirs once Connect has returned, after the server may have
// reported a copy made in the session before.
func (c *Client) reportRemoteCopy(hasText, hasImage bool) {
	c.cbMu.Lock()
	fn := c.onClipboardUpdate
	if fn == nil {
		c.clipUnreported = &clipFormats{hasText, hasImage}
	}
	c.cbMu.Unlock()
	if fn != nil {
		fn(hasText, hasImage)
	}
}

// forgetRemoteCopy drops a remote copy kept for a later callback: a local
// copy is newer.
func (c *Client) forgetRemoteCopy() {
	c.cbMu.Lock()
	c.clipUnreported = nil
	c.cbMu.Unlock()
}

// OnClipboardText sets the callback invoked when clipboard text data arrives
// from the server (in response to RequestClipboard).
func (c *Client) OnClipboardText(fn func(text string)) {
	c.cbMu.Lock()
	c.onClipboardText = fn
	c.cbMu.Unlock()
}

// OnClipboardImage sets the callback invoked when clipboard image data
// arrives from the server (in response to RequestClipboardImage). The
// data is PNG-encoded.
func (c *Client) OnClipboardImage(fn func(pngData []byte)) {
	c.cbMu.Lock()
	c.onClipboardImage = fn
	c.cbMu.Unlock()
}

// OnAudioData sets the callback invoked when decoded PCM audio arrives
// from the server via the rdpsnd channel.
func (c *Client) OnAudioData(fn func(*rdpsnd.AudioSample)) {
	c.cbMu.Lock()
	c.onAudioData = fn
	c.cbMu.Unlock()
}

// OnAudioClose sets the callback invoked when the server closes the
// audio channel.
func (c *Client) OnAudioClose(fn func()) {
	c.cbMu.Lock()
	c.onAudioClose = fn
	c.cbMu.Unlock()
}

// OnAudioInputOpen sets the callback invoked when the server opens the audio
// input channel and microphone capture should begin with the given format.
func (c *Client) OnAudioInputOpen(fn func(audin.AudioFormat)) {
	c.cbMu.Lock()
	c.onAudioInputOpen = fn
	c.cbMu.Unlock()
}

// OnAudioInputClose sets the callback invoked when audio input recording stops.
func (c *Client) OnAudioInputClose(fn func()) {
	c.cbMu.Lock()
	c.onAudioInputClose = fn
	c.cbMu.Unlock()
}

// SendAudioInput sends raw PCM microphone audio to the server.
// Stops the silence fill on first call with real data.
// No-op if audio input is not active.
func (c *Client) SendAudioInput(pcm []byte) error {
	input := loadHandler(c, &c.audinHandler)
	if input == nil || !input.Recording() {
		return nil
	}
	c.silenceMu.Lock()
	c.stopSilenceFillLocked()
	c.silenceMu.Unlock()
	return input.SendAudioData(pcm)
}

// stopSilenceFillLocked stops any active silence fill goroutine.
// Must be called with c.silenceMu held.
func (c *Client) stopSilenceFillLocked() {
	if c.silenceStop != nil {
		select {
		case <-c.silenceStop:
		default:
			close(c.silenceStop)
		}
		c.silenceStop = nil
	}
}

// AudioInputFormat returns the active audio input format and whether
// recording is currently active. Used by display handlers to send the
// format to a newly connected viewer.
func (c *Client) AudioInputFormat() (audin.AudioFormat, bool) {
	input := loadHandler(c, &c.audinHandler)
	if input == nil {
		return audin.AudioFormat{}, false
	}
	if !input.Recording() {
		return audin.AudioFormat{}, false
	}
	return input.ActiveFormat(), true
}

// CameraHandler returns the RDPECAM handler, or nil if camera is not enabled.
func (c *Client) CameraHandler() *rdpecam.Handler {
	return loadHandler(c, &c.rdpecamHandler)
}

// SendCameraSample delivers an H.264 NAL unit from the browser to the
// RDPECAM handler.
func (c *Client) SendCameraSample(nalData []byte) {
	camera := loadHandler(c, &c.rdpecamHandler)
	if camera != nil {
		camera.SendSample(nalData)
	}
}

// SetClipboardEnabled toggles clipboard forwarding at runtime. When disabled
// the protocol channel stays alive but no data is exchanged. When re-enabled,
// a fresh format list is sent to the server. The setting outlasts a
// reconnect.
func (c *Client) SetClipboardEnabled(enabled bool) {
	clip := loadHandler(c, &c.clipHandler)
	if clip == nil {
		return
	}
	clip.SetEnabled(enabled)
}

// SetClipboard replaces the local clipboard the remote session pastes from
// with text, and tells the server, once its clipboard channel is ready,
// that CF_UNICODETEXT is available; an image set before is no longer
// offered. The server requests the text when the user pastes. The text
// is offered again after a reconnect, until the remote session copies.
func (c *Client) SetClipboard(text string) error {
	clip := loadHandler(c, &c.clipHandler)
	if clip == nil {
		return ErrNotConnected
	}
	c.forgetRemoteCopy()
	return clip.SetLocalClipboard(text)
}

// SetClipboardImage replaces the local clipboard the remote session pastes
// from with a PNG image, as SetClipboard does with text; text set before is
// no longer offered. The server requests CF_DIB when the user pastes.
func (c *Client) SetClipboardImage(pngData []byte) error {
	clip := loadHandler(c, &c.clipHandler)
	if clip == nil {
		return ErrNotConnected
	}
	c.forgetRemoteCopy()
	return clip.SetLocalImage(pngData)
}

// SetClipboardData replaces the local clipboard the remote session pastes
// from with the text and PNG image of one local snapshot, offering
// whichever are non-empty.
func (c *Client) SetClipboardData(text string, pngData []byte) error {
	clip := loadHandler(c, &c.clipHandler)
	if clip == nil {
		return ErrNotConnected
	}
	c.forgetRemoteCopy()
	return clip.SetLocalData(text, pngData)
}

// WaitClipboardAck waits up to timeout for the server to acknowledge
// every pending CB_FORMAT_LIST sent before this call.
func (c *Client) WaitClipboardAck(timeout time.Duration) error {
	clip := loadHandler(c, &c.clipHandler)
	if clip == nil {
		return ErrNotConnected
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return clip.WaitFormatList(ctx)
}

// RequestClipboard sends a request to the server for its clipboard text.
// The result is delivered asynchronously via the OnClipboardText callback.
func (c *Client) RequestClipboard() error {
	clip := loadHandler(c, &c.clipHandler)
	if clip == nil {
		return ErrNotConnected
	}
	return clip.RequestRemoteText()
}

// RequestClipboardImage sends a request to the server for its clipboard
// image. The result is delivered asynchronously via the OnClipboardImage
// callback as PNG.
func (c *Client) RequestClipboardImage() error {
	clip := loadHandler(c, &c.clipHandler)
	if clip == nil {
		return ErrNotConnected
	}
	return clip.RequestRemoteImage()
}

// Done returns a channel that closes when the current connection or
// attempt ends. Each reconnect attempt gets a new channel. Use
// [Client.SessionDone] to wait through automatic reconnects and resizes.
func (c *Client) Done() <-chan struct{} {
	c.closeMu.Lock()
	done := c.done
	c.closeMu.Unlock()
	return done
}

// SessionDone returns the same channel for the lifetime of the client.
// It stays open across reconnects and closes on [Client.Close], initial
// Connect failure or a terminal disconnect. At that point State is
// StateDisconnected and [Client.Done] is closed. Handler cleanup and
// [Client.OnDisconnect] may still be pending.
func (c *Client) SessionDone() <-chan struct{} {
	return c.lifetime.Done()
}

// DisconnectCause returns the terminal disconnect error or the cause
// supplied to [Client.CloseWithCause]. It is nil while the session is
// active, after an ordinary [Client.Close] or after a failed initial
// connection. Connect returns initial errors directly.
func (c *Client) DisconnectCause() error {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.disconnectCause
}

// SendKeyboard sends a keyboard event
func (c *Client) SendKeyboard(scancode uint16, pressed bool) error {
	return c.SendKeyboardExtended(scancode, pressed, false)
}

// SendKeyboardExtended sends a scancode with KBDFLAGS_EXTENDED when extended
// is set. Arrows, Home, End, Insert, Delete, Page Up/Down, and the right-hand
// modifiers need it, or the server reads them as numeric-keypad keys.
func (c *Client) SendKeyboardExtended(scancode uint16, pressed, extended bool) error {
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	flags := uint16(0)
	if extended {
		flags |= pdu.KbdFlagsExtended
	}
	if !pressed {
		flags |= pdu.KbdFlagsRelease
	}
	// Stack-allocated: input header (4) + scancode event (12) = 16 bytes
	var buf [pdu.InputPDUHeaderSize + pdu.ScancodeEventSize]byte
	payload := pdu.AppendInputPDUHeader(buf[:0], 1)
	payload = pdu.AppendScancodeEvent(payload, scancode, flags)
	return c.sendDataPDU(pdu.PDUType2Input, payload)
}

// SendUnicode sends a Unicode keyboard event (TS_UNICODE_KEYBOARD_EVENT,
// MS-RDPBCGR 2.2.8.1.1.3.1.1.1). Use this for characters that don't map
// to a physical scancode (e.g. accented characters, CJK, emoji). Each
// event carries one UTF-16 unit: send a character outside the Basic
// Multilingual Plane, such as most emoji, as its two surrogates.
func (c *Client) SendUnicode(codepoint uint16, pressed bool) error {
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	flags := uint16(0)
	if !pressed {
		flags |= pdu.KbdFlagsRelease
	}
	var buf [pdu.InputPDUHeaderSize + pdu.UnicodeEventSize]byte
	payload := pdu.AppendInputPDUHeader(buf[:0], 1)
	payload = pdu.AppendUnicodeEvent(payload, codepoint, flags)
	return c.sendDataPDU(pdu.PDUType2Input, payload)
}

// SendPause presses and releases the Pause key, which has no scancode of
// its own: a keyboard sends it as Ctrl with the 0xE1 prefix
// (KBDFLAGS_EXTENDED1) followed by Num Lock, and so does this method, in
// one Input PDU.
func (c *Client) SendPause() error {
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	const ctrl, numLock = 0x1D, 0x45
	var buf [pdu.InputPDUHeaderSize + 4*pdu.ScancodeEventSize]byte
	payload := pdu.AppendInputPDUHeader(buf[:0], 4)
	payload = pdu.AppendScancodeEvent(payload, ctrl, pdu.KbdFlagsExtended1)
	payload = pdu.AppendScancodeEvent(payload, numLock, 0)
	payload = pdu.AppendScancodeEvent(payload, ctrl, pdu.KbdFlagsExtended1|pdu.KbdFlagsRelease)
	payload = pdu.AppendScancodeEvent(payload, numLock, pdu.KbdFlagsRelease)
	return c.sendDataPDU(pdu.PDUType2Input, payload)
}

// LockKeys holds the keyboard's toggle keys that are on, with the bits
// a Synchronize event gives them.
type LockKeys uint8

// The toggle keys of LockKeys.
const (
	ScrollLock LockKeys = 0x01 // TS_SYNC_SCROLL_LOCK
	NumLock    LockKeys = 0x02 // TS_SYNC_NUM_LOCK
	CapsLock   LockKeys = 0x04 // TS_SYNC_CAPS_LOCK
	KanaLock   LockKeys = 0x08 // TS_SYNC_KANA_LOCK
)

// SendLockKeys sets the session's toggle keys to keys, with a
// Synchronize event (TS_SYNC_EVENT, MS-RDPBCGR 2.2.8.1.1.3.1.1.5). The
// event also releases every key and mouse button on the server: press
// the ones still held down again after it. Each connection, and each
// reconnect, starts with every toggle key off, so a viewer sends the
// local states once connected and again when it regains focus.
func (c *Client) SendLockKeys(keys LockKeys) error {
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	return c.sendSync(keys)
}

// SendMouse sends a mouse event. Positions outside the 16-bit range of
// the protocol stop at its nearest edge.
func (c *Client) SendMouse(x, y int, buttons uint16) error {
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	// Stack-allocated: input header (4) + mouse event (12) = 16 bytes
	var buf [pdu.InputPDUHeaderSize + pdu.MouseEventSize]byte
	payload := pdu.AppendInputPDUHeader(buf[:0], 1)
	payload = pdu.AppendMouseEvent(payload, buttons, clampUint16(x), clampUint16(y))
	return c.sendDataPDU(pdu.PDUType2Input, payload)
}

// SendMouseX presses or releases the back or forward mouse button, the
// extended buttons 1 and 2, with a TS_POINTERX_EVENT (MS-RDPBCGR
// 2.2.8.1.1.3.1.1.4). flags combines [pdu.PtrXFlagsButton1] (back) or
// [pdu.PtrXFlagsButton2] (forward) with [pdu.PtrXFlagsDown] for a press.
// It returns ErrNotSupported, and sends nothing, unless the server's
// input capabilities announce extended mouse events.
func (c *Client) SendMouseX(x, y int, flags uint16) error {
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	if c.serverInputFlags.Load()&uint32(caps.InputFlagMouseX) == 0 {
		return ErrNotSupported
	}
	var buf [pdu.InputPDUHeaderSize + pdu.MouseXEventSize]byte
	payload := pdu.AppendInputPDUHeader(buf[:0], 1)
	payload = pdu.AppendMouseXEvent(payload, flags, clampUint16(x), clampUint16(y))
	return c.sendDataPDU(pdu.PDUType2Input, payload)
}

// clampUint16 limits v to the range of an unsigned 16-bit field.
func clampUint16(v int) uint16 {
	if v < 0 {
		return 0
	}
	if v > math.MaxUint16 {
		return math.MaxUint16
	}
	return uint16(v)
}

// wheelDelta is the rotation of one wheel click, Windows' WHEEL_DELTA.
const wheelDelta = 0x78

// maxWheelClicks bounds the clicks one SendMouseWheel call sends.
const maxWheelClicks = 64

// SendMouseWheel sends delta clicks of the mouse wheel: positive delta
// scrolls up or right, negative down or left; set horizontal for
// horizontal scrolling. Each click goes as its own TS_POINTER_EVENT
// (InputMouse 0x8001) with PTRFLAGS_WHEEL or PTRFLAGS_HWHEEL and a
// rotation of 120 units, Windows' WHEEL_DELTA, all in one Input PDU, so
// that programs that count wheel messages scroll as far as those that
// add up their rotation. More than maxWheelClicks clicks either way go
// as that many; no clicks send nothing. A horizontal turn returns
// ErrNotSupported, and sends nothing, unless the server's input
// capabilities announce horizontal wheel events.
func (c *Client) SendMouseWheel(x, y int, delta int, horizontal bool) error {
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	if horizontal && c.serverInputFlags.Load()&uint32(caps.InputFlagMouseHWheel) == 0 {
		return ErrNotSupported
	}
	clicks := maxWheelClicks
	if delta > -maxWheelClicks && delta < maxWheelClicks {
		clicks = max(delta, -delta)
	}
	if clicks == 0 {
		return nil
	}
	flags := pdu.PtrFlagsWheel
	if horizontal {
		flags = pdu.PtrFlagsHWheel
	}
	// The rotation is a nine-bit two's complement value whose sign bit is
	// PtrFlagsWheelNegative.
	if delta < 0 {
		flags |= pdu.PtrFlagsWheelNegative | (0x100 - wheelDelta)
	} else {
		flags |= wheelDelta
	}
	px, py := clampUint16(x), clampUint16(y)
	payload := pdu.AppendInputPDUHeader(make([]byte, 0, pdu.InputPDUHeaderSize+clicks*pdu.MouseEventSize), clampUint16(clicks))
	for range clicks {
		payload = pdu.AppendMouseEvent(payload, flags, px, py)
	}
	return c.sendDataPDU(pdu.PDUType2Input, payload)
}

// Resize requests the server to change the session resolution dynamically
// via MS-RDPEDISP. If the display control channel isn't ready yet, the
// resize is queued and sent automatically when the channel opens. The
// display channel requests an even width and sides of 200 to 8192
// pixels; the session's size follows that request. A single monitor
// replaces the layout of an earlier [Client.ResizeMulti].
func (c *Client) Resize(width, height int) error {
	control := loadHandler(c, &c.dispHandler)
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	w, h := disp.MonitorSize(int64(width), int64(height))
	return c.requestResize(control, resizeRequest{width: w, height: h})
}

// resizeRequest is a layout for the display channel: one width×height
// monitor, or monitors spanning width×height when monitors is not nil.
type resizeRequest struct {
	width, height uint16
	monitors      []disp.MonitorLayout
}

// pending reports whether r holds a request.
func (r resizeRequest) pending() bool {
	return r.width > 0 || r.monitors != nil
}

// dispGracePeriod is how long after connecting a resize waits for the DISP
// channel before falling back to a reconnect-based resize.
const dispGracePeriod = 5 * time.Second

// requestResize saves req as the session's size and monitors, so the
// next reactivation or reconnect uses it, then sends it on control, the
// display channel. Until the channel is ready req replaces any queued
// request; without a channel, a single monitor waits for one during
// dispGracePeriod and a layout reconnects at once.
func (c *Client) requestResize(control *disp.Handler, req resizeRequest) error {
	c.resizeMu.Lock()
	c.opts.Width, c.opts.Height = req.width, req.height
	c.opts.Monitors = nil
	if req.monitors != nil {
		c.opts.Monitors = monitorConfigs(req.monitors)
	}
	wait := dispGracePeriod - time.Since(c.connectedAt)
	switch {
	case control == nil && (req.monitors != nil || wait <= 0):
		// Server doesn't support DISP (pre-Win8): reconnect with new dimensions.
		c.pendingResize = resizeRequest{}
		c.resizeMu.Unlock()
		c.log.LogAttrs(context.Background(), slog.LevelInfo, "DISP not available, reconnect-based resize",
			slog.Int("width", int(req.width)), slog.Int("height", int(req.height)))
		go c.resizeViaReconnect()
		return nil
	case control == nil || !control.Ready():
		// Windows can open the DISP channel seconds after the session
		// starts, and sends its capabilities after that. A resize in that
		// window waits instead of reconnecting, which would close Done()
		// and end viewers that treat that as a disconnect.
		c.pendingResize = req
		c.resizeMu.Unlock()
		if control == nil {
			time.AfterFunc(wait, c.resizeAfterGrace)
		}
		c.log.LogAttrs(context.Background(), slog.LevelDebug, "display channel not ready, queuing resize",
			slog.Int("width", int(req.width)), slog.Int("height", int(req.height)), slog.Int("monitors", len(req.monitors)))
		return nil
	}
	c.pendingResize = resizeRequest{} // this request supersedes it
	c.resizeMu.Unlock()
	return c.sendResize(control, req)
}

// sendResize sends req on the display channel, a single monitor with
// the session's DPI scale when it has one.
func (c *Client) sendResize(control *disp.Handler, req resizeRequest) error {
	var err error
	switch {
	case req.monitors != nil:
		err = control.ResizeMulti(req.monitors)
	case c.opts.DesktopScaleFactor > 0:
		err = control.ResizeWithDPI(uint32(req.width), uint32(req.height), c.opts.DesktopScaleFactor, c.opts.DeviceScaleFactor)
	default:
		err = control.Resize(uint32(req.width), uint32(req.height))
	}
	if err != nil {
		c.log.LogAttrs(context.Background(), slog.LevelError, "resize send error", slog.Any("err", err))
	}
	return err
}

// takePendingResize returns and clears the queued resize.
func (c *Client) takePendingResize() resizeRequest {
	c.resizeMu.Lock()
	defer c.resizeMu.Unlock()
	req := c.pendingResize
	c.pendingResize = resizeRequest{}
	return req
}

// resizeAfterGrace applies a resize queued during dispGracePeriod when the
// DISP channel never opened. If it did open, its OnReady flush owns the
// resize. The request already saved the size it reconnects with.
func (c *Client) resizeAfterGrace() {
	if c.State() != StateConnected || loadHandler(c, &c.dispHandler) != nil {
		return
	}
	if c.takePendingResize().pending() {
		c.resizeViaReconnect()
	}
}

// ResizeMulti requests a multi-monitor layout change via MS-RDPEDISP.
// Each monitor in the slice describes position, size, and flags. Exactly one
// monitor must have the primary flag (0x01). The box that spans all
// monitors, at the sizes the display channel requests, becomes the
// session's size during reactivation. The layout also replaces
// [Options.Monitors], so that a reconnect announces it. ResizeMulti
// copies monitors, so the caller may reuse the slice.
//
// If the display control channel isn't ready yet, the layout is queued and
// sent automatically when the channel opens.
func (c *Client) ResizeMulti(monitors []disp.MonitorLayout) error {
	control := loadHandler(c, &c.dispHandler)
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	monitors = slices.Clone(monitors)
	width, height, err := c.layoutSize(monitors)
	if err != nil {
		return err
	}
	return c.requestResize(control, resizeRequest{width: width, height: height, monitors: monitors})
}

// monitorConfigs returns a display channel layout as the monitors a
// connection announces, at the sizes the display channel requests.
// Their scale is not part of that announcement.
func monitorConfigs(monitors []disp.MonitorLayout) []MonitorConfig {
	configs := make([]MonitorConfig, len(monitors))
	for i, m := range monitors {
		w, h := disp.MonitorSize(int64(m.Width), int64(m.Height))
		configs[i] = MonitorConfig{
			X: int(m.Left), Y: int(m.Top), Width: int(w), Height: int(h),
			Primary: m.Flags&disp.MonitorLayoutPrimary != 0,
		}
	}
	return configs
}

// layoutSize gives monitors without their own DPI scale the session's
// scale and returns the size of the desktop they span, at the sizes the
// display channel requests.
func (c *Client) layoutSize(monitors []disp.MonitorLayout) (uint16, uint16, error) {
	if len(monitors) == 0 {
		return 0, 0, fmt.Errorf("%w: no monitors", errMonitorLayout)
	}
	left, top := int64(math.MaxInt64), int64(math.MaxInt64)
	right, bottom := int64(math.MinInt64), int64(math.MinInt64)
	for i := range monitors {
		m := &monitors[i]
		if c.opts.DesktopScaleFactor > 0 && m.DesktopScaleFactor == 0 {
			m.DesktopScaleFactor = c.opts.DesktopScaleFactor
		}
		if c.opts.DeviceScaleFactor > 0 && m.DeviceScaleFactor == 0 {
			m.DeviceScaleFactor = c.opts.DeviceScaleFactor
		}
		w, h := disp.MonitorSize(int64(m.Width), int64(m.Height))
		left, top = min(left, int64(m.Left)), min(top, int64(m.Top))
		right, bottom = max(right, int64(m.Left)+int64(w)), max(bottom, int64(m.Top)+int64(h))
	}
	width, height := right-left, bottom-top
	if width > math.MaxUint16 || height > math.MaxUint16 {
		return 0, 0, fmt.Errorf("%w: %d monitors span %dx%d", errMonitorLayout, len(monitors), width, height)
	}
	return uint16(width), uint16(height), nil
}

// RefreshRect requests the server to redraw the specified screen area.
// Coordinates outside the 16-bit range stop at its nearest edge.
func (c *Client) RefreshRect(x, y, width, height int) error {
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	// RefreshRect coordinates are inclusive: a w×h rect at (x,y) spans
	// (x,y)..(x+w-1,y+h-1). A zero/negative size underflows x+width-1 to 0xFFFF,
	// turning an "empty" request (e.g. the keepalive's RefreshRect(0,0,0,0)) into a
	// full-screen refresh — which forces the server to repaint the whole desktop.
	// Clamp to a minimal 1×1 so an empty request stays a single pixel.
	if width < 1 {
		width = 1
	}
	if height < 1 {
		height = 1
	}
	return c.sendDataPDU(pdu.PDUType2RefreshRect,
		pdu.EncodeRefreshRect(clampUint16(x), clampUint16(y), clampUint16(x+width-1), clampUint16(y+height-1)))
}

// closeDone ends the current connection under closeMu. The previous
// connection may already have ended while a retry is pending.
func (c *Client) closeDone() {
	select {
	case <-c.done:
	default:
		close(c.done)
	}
}

// endSession commits final shutdown under closeMu. Publish the state
// and end the current connection before waking SessionDone waiters.
func (c *Client) endSession(cause error) {
	c.stateMu.Lock()
	c.closed = true
	c.disconnectCause = cause
	c.state = StateDisconnected
	c.stateMu.Unlock()
	// A viewer set after the session ended has no pointer to show.
	c.cbMu.Lock()
	c.pointer = nil
	c.cbMu.Unlock()
	c.closeDone()
	c.cancel()
}

// Close stops the client, including any pending or in-progress reconnect.
// It is safe to call repeatedly, from [Client.OnReconnecting] and from
// [Client.OnReconnectAttempt], and from the logger and the callbacks
// that closing runs, such as a camera's stop callback.
// A pending reconnect or receive callback finishes cleanup asynchronously.
// Close returns nil and logs network close errors at debug level.
func (c *Client) Close() error {
	return c.CloseWithCause(nil)
}

// CloseWithCause stops the client like [Client.Close] and records a local
// reason for [Client.DisconnectCause]. The first shutdown wins. Neither
// local close method invokes [Client.OnDisconnect].
func (c *Client) CloseWithCause(cause error) error {
	// Commit the shutdown and take what it closes under closeMu, then
	// release it: the log handler and the handlers' callbacks may call
	// Done or Close.
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return nil
	}
	c.endSession(cause)
	reconnecting, conn, tlsConn, reader := c.reconnecting, c.conn, c.tlsConn, c.receiveLoopDone
	c.closeMu.Unlock()

	if reconnecting {
		// Interrupt blocked setup reads and writes without touching the
		// TLS and channel handlers that the worker is still setting up.
		if conn != nil {
			c.logCloseError(conn.Close())
		}
		return nil
	}
	if tlsConn != nil {
		c.logCloseError(tlsConn.Close())
	}
	if conn != nil {
		c.logCloseError(conn.Close())
	}
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "connection closed")
	// Close may be called inside a receive callback. Keep its handlers
	// alive until it returns, without waiting on the caller itself.
	if reader != nil {
		select {
		case <-reader:
		default:
			go func() {
				<-reader
				c.closeHandlers()
			}()
			return nil
		}
	}
	c.closeHandlers()
	return nil
}

// FramebufferTopDown copies the framebuffer into a top-down RGBA slice.
// It returns nil and zero dimensions if no framebuffer exists. Updates
// reach the framebuffer with or without an OnBitmap callback.
func (c *Client) FramebufferTopDown() (pix []byte, w, h int) {
	c.framebufMu.RLock()
	defer c.framebufMu.RUnlock()
	if c.framebuf == nil {
		return nil, 0, 0
	}
	w, h = c.framebuf.Width, c.framebuf.Height
	stride := c.framebuf.Stride
	dstStride := w * 4
	pix = make([]byte, w*h*4)
	for y := range h {
		srcOff := (h - 1 - y) * stride
		dstOff := y * dstStride
		copy(pix[dstOff:dstOff+dstStride], c.framebuf.Pixels[srcOff:srcOff+dstStride])
	}
	return pix, w, h
}

// palette returns a pointer to the framebuffer palette for 8bpp color lookup.
func (c *Client) palette() *[256][3]byte {
	if c.framebuf != nil {
		return &c.framebuf.Palette
	}
	return nil
}

// FramebufferDims returns the current framebuffer width and height.
// Returns (0, 0) if no framebuffer is allocated.
func (c *Client) FramebufferDims() (int, int) {
	c.framebufMu.RLock()
	defer c.framebufMu.RUnlock()
	if c.framebuf == nil {
		return 0, 0
	}
	return c.framebuf.Width, c.framebuf.Height
}

// FramebufferWriteTopDown copies top-down RGBA pixels into dst and returns
// the dimensions. It returns (0, 0) if the framebuffer is missing or dst
// has fewer than width * height * 4 bytes.
func (c *Client) FramebufferWriteTopDown(dst []byte) (int, int) {
	c.framebufMu.RLock()
	defer c.framebufMu.RUnlock()
	if c.framebuf == nil {
		return 0, 0
	}
	w, h := c.framebuf.Width, c.framebuf.Height
	need := w * h * 4
	if len(dst) < need {
		return 0, 0
	}
	stride := c.framebuf.Stride
	dstStride := w * 4
	for y := range h {
		srcOff := (h - 1 - y) * stride
		dstOff := y * dstStride
		copy(dst[dstOff:dstOff+dstStride], c.framebuf.Pixels[srcOff:srcOff+dstStride])
	}
	return w, h
}

// DumpFramebuffer writes a PPM snapshot in the working directory and
// returns its filename. Another dump at the same size replaces that file.
func (c *Client) DumpFramebuffer() (string, error) {
	c.framebufMu.RLock()
	if c.framebuf == nil {
		c.framebufMu.RUnlock()
		return "", fmt.Errorf("no framebuffer")
	}
	w, h := c.framebuf.Width, c.framebuf.Height

	// Convert bottom-up RGBA to top-down RGBA
	pix := make([]byte, w*h*4)
	stride := c.framebuf.Stride
	dstStride := w * 4
	for y := range h {
		srcOff := (h - 1 - y) * stride
		dstOff := y * dstStride
		copy(pix[dstOff:dstOff+dstStride], c.framebuf.Pixels[srcOff:srcOff+dstStride])
	}
	c.framebufMu.RUnlock()

	fname := "framebuf_" + strconv.Itoa(w) + "x" + strconv.Itoa(h) + ".ppm"
	if err := util.WritePPM(fname, pix, w, h); err != nil {
		return "", err
	}
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "framebuffer dumped", slog.String("file", fname))
	return fname, nil
}

// DumpEGFXSurfaces writes all EGFX surfaces as PPM files for debugging.
// Returns the list of filenames written.
func (c *Client) DumpEGFXSurfaces() []string {
	gfx := loadHandler(c, &c.egfxHandler)
	if gfx == nil {
		return nil
	}
	surfaces := gfx.DumpSurfaces()
	var files []string
	for id, surf := range surfaces {
		fname := "surface_" + strconv.Itoa(int(id)) + "_" + strconv.Itoa(surf.Width) + "x" + strconv.Itoa(surf.Height) + ".ppm"
		if err := util.WritePPM(fname, surf.Data, surf.Width, surf.Height); err != nil {
			c.log.LogAttrs(context.Background(), slog.LevelError, "surface dump failed", slog.Int("surfaceId", int(id)), slog.Any("error", err))
			continue
		}
		c.log.LogAttrs(context.Background(), slog.LevelInfo, "surface dumped", slog.String("file", fname), slog.Int("surfaceId", int(id)))
		files = append(files, fname)
	}
	return files
}
