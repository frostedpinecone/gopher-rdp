// Package rdp implements a Remote Desktop Protocol client in Go.
//
// Start with [DefaultOptions], set [Options.Host] and choose a connection
// policy. The default TLS configuration skips certificate verification.
// Use [Options.RequireNLA] and [Options.VerifyPeerCertificate] together
// when the application requires NLA and a verified server identity. Where
// NLA is optional, [Options.RequireTLS] still refuses the mode without TLS.
//
// [NewClient] validates the options without connecting. Register callbacks
// such as [Client.OnBitmap] before calling [Client.Connect]. Handle input
// and display updates in the application, and release the connection with
// [Client.Close]. See [Client.Done] for reconnection semantics.
package rdp

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/audin"
	"github.com/frostedpinecone/gopher-rdp/protocol/caps"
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
	writeMu     sync.Mutex // serializes all outgoing writes, one packet at a time
	// ended counts the connections that clearConnection has ended. A
	// channel message that finds another count between two of its
	// chunks stops. writeMu guards it.
	ended uint64
	// sendOrder holds, by name, the lock that sends one message of a
	// static channel at a time. orderMu guards the map.
	orderMu   sync.Mutex
	sendOrder map[string]*sync.Mutex

	// Negotiated parameters
	requestedProtocols uint32 // in the last Connection Request
	selectedProtocol   uint32
	extendedClientData bool
	tlsMinVersion      uint16        // override for TLS version probing; 0 = default
	tlsMaxVersion      uint16        // override for TLS version probing; 0 = default
	credsspVersion     int           // CredSSP version to advertise; 0 = use MaxCredSSPVersion
	setupTimeout       time.Duration // limit for dialing and for the TLS handshake
	setupLimit         time.Duration // limit for a whole connection attempt
	setupDeadline      time.Time     // when the current attempt gives up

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
	// resizeMu orders display writes, including the first flush. closeMu
	// protects the queue, timer and connection identity, never the I/O.
	resizeMu      sync.Mutex
	pendingResize resizeRequest
	resizeTimer   *time.Timer
	connectedAt   time.Time
	// Only setup and the reader update opts.Width and opts.Height from
	// the server. A viewer request survives reconnects separately, with
	// opts.Monitors, under closeMu.
	requestedWidth, requestedHeight uint16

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
	drawMu         sync.Mutex               // held while a packet's updates are drawn and delivered
	framebufMu     sync.RWMutex             // excludes snapshots during resize or pixel writes, released before callbacks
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
	onResizeError     func(error)
	onDisconnect      func(error)
	onReconnecting    func()
	onReconnectTry    func(ReconnectAttempt)
	onReconnected     func()
	onStall           func(stalled bool)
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
	silenceDone chan struct{}

	stats sessionStats // counted for Stats

	// Heartbeat: last time we received any data from server (unix nanos)
	lastReceived atomic.Int64
	// stalled is what stallLoop last told the OnStall callback.
	stalled atomic.Bool

	// Control
	lifetime        context.Context // canceled on final shutdown, survives individual connections
	cancel          context.CancelFunc
	done            chan struct{}
	receiveLoopDone chan struct{} // closed when receiveLoop exits
	// readerDone is the done channel of the session the reader serves.
	// startSession sets it before starting the reader, which reads it
	// without closeMu. A reconnect waits for the reader before replacing it.
	readerDone      chan struct{}
	announced       chan struct{} // closed after announcing the new connection
	timers          sync.WaitGroup
	closeMu         sync.Mutex
	closed          bool  // read under closeMu or stateMu, written under both
	disconnectCause error // guarded by stateMu, fixed before SessionDone closes
	ackErr          error // under closeMu, cause of a read interrupted by the graphics writer
	connecting      bool  // initial Connect owns setup until it hands off to the reader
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

// closeDone ends the current connection under closeMu. The previous
// connection may already have ended while a retry is pending.
func (c *Client) closeDone() {
	// A pending request may need to go out on the next connection.
	req := c.takePendingResize()
	if req.pending() && c.reconnecting && !c.closed && req.allowedBy(loadHandler(c, &c.dispHandler)) {
		c.saveResize(req)
	}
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
// During initial setup, [Client.Connect] releases its handlers before
// returning. A pending reconnect or receive callback finishes cleanup
// asynchronously.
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
	conn := c.conn
	if c.connecting || c.reconnecting {
		c.closeMu.Unlock()
		// Interrupt blocked setup reads and writes without touching the
		// TLS connection or handlers still owned by setup or recovery.
		if conn != nil {
			c.logCloseError(conn.Close())
		}
		return nil
	}
	tlsConn, reader := c.tlsConn, c.receiveLoopDone
	c.closeMu.Unlock()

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
