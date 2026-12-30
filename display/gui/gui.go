//go:build gui

package gui

import (
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"log/slog"
	"math"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
	"github.com/frostedpinecone/gopher-rdp/protocol/caps"
	"github.com/frostedpinecone/gopher-rdp/util"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/inpututil"
)

// keyEntry is the scancode a viewer key sends and whether it is an
// extended key.
type keyEntry struct {
	scancode uint16
	extended bool
}

// keyMap maps viewer keys to RDP scancodes. F11 is reserved for fullscreen.
var keyMap = map[ebiten.Key]keyEntry{
	ebiten.KeyEscape:         {0x01, false},
	ebiten.KeyDigit1:         {0x02, false},
	ebiten.KeyDigit2:         {0x03, false},
	ebiten.KeyDigit3:         {0x04, false},
	ebiten.KeyDigit4:         {0x05, false},
	ebiten.KeyDigit5:         {0x06, false},
	ebiten.KeyDigit6:         {0x07, false},
	ebiten.KeyDigit7:         {0x08, false},
	ebiten.KeyDigit8:         {0x09, false},
	ebiten.KeyDigit9:         {0x0A, false},
	ebiten.KeyDigit0:         {0x0B, false},
	ebiten.KeyMinus:          {0x0C, false},
	ebiten.KeyEqual:          {0x0D, false},
	ebiten.KeyBackspace:      {0x0E, false},
	ebiten.KeyTab:            {0x0F, false},
	ebiten.KeyQ:              {0x10, false},
	ebiten.KeyW:              {0x11, false},
	ebiten.KeyE:              {0x12, false},
	ebiten.KeyR:              {0x13, false},
	ebiten.KeyT:              {0x14, false},
	ebiten.KeyY:              {0x15, false},
	ebiten.KeyU:              {0x16, false},
	ebiten.KeyI:              {0x17, false},
	ebiten.KeyO:              {0x18, false},
	ebiten.KeyP:              {0x19, false},
	ebiten.KeyBracketLeft:    {0x1A, false},
	ebiten.KeyBracketRight:   {0x1B, false},
	ebiten.KeyEnter:          {0x1C, false},
	ebiten.KeyControlLeft:    {0x1D, false},
	ebiten.KeyA:              {0x1E, false},
	ebiten.KeyS:              {0x1F, false},
	ebiten.KeyD:              {0x20, false},
	ebiten.KeyF:              {0x21, false},
	ebiten.KeyG:              {0x22, false},
	ebiten.KeyH:              {0x23, false},
	ebiten.KeyJ:              {0x24, false},
	ebiten.KeyK:              {0x25, false},
	ebiten.KeyL:              {0x26, false},
	ebiten.KeySemicolon:      {0x27, false},
	ebiten.KeyQuote:          {0x28, false},
	ebiten.KeyBackquote:      {0x29, false},
	ebiten.KeyShiftLeft:      {0x2A, false},
	ebiten.KeyBackslash:      {0x2B, false},
	ebiten.KeyZ:              {0x2C, false},
	ebiten.KeyX:              {0x2D, false},
	ebiten.KeyC:              {0x2E, false},
	ebiten.KeyV:              {0x2F, false},
	ebiten.KeyB:              {0x30, false},
	ebiten.KeyN:              {0x31, false},
	ebiten.KeyM:              {0x32, false},
	ebiten.KeyComma:          {0x33, false},
	ebiten.KeyPeriod:         {0x34, false},
	ebiten.KeySlash:          {0x35, false},
	ebiten.KeyShiftRight:     {0x36, false},
	ebiten.KeyNumpadMultiply: {0x37, false},
	ebiten.KeyAltLeft:        {0x38, false},
	ebiten.KeySpace:          {0x39, false},
	ebiten.KeyCapsLock:       {0x3A, false},
	ebiten.KeyF1:             {0x3B, false},
	ebiten.KeyF2:             {0x3C, false},
	ebiten.KeyF3:             {0x3D, false},
	ebiten.KeyF4:             {0x3E, false},
	ebiten.KeyF5:             {0x3F, false},
	ebiten.KeyF6:             {0x40, false},
	ebiten.KeyF7:             {0x41, false},
	ebiten.KeyF8:             {0x42, false},
	ebiten.KeyF9:             {0x43, false},
	ebiten.KeyF10:            {0x44, false},
	ebiten.KeyNumLock:        {0x45, false},
	ebiten.KeyScrollLock:     {0x46, false},
	ebiten.KeyNumpad7:        {0x47, false},
	ebiten.KeyNumpad8:        {0x48, false},
	ebiten.KeyNumpad9:        {0x49, false},
	ebiten.KeyNumpadSubtract: {0x4A, false},
	ebiten.KeyNumpad4:        {0x4B, false},
	ebiten.KeyNumpad5:        {0x4C, false},
	ebiten.KeyNumpad6:        {0x4D, false},
	ebiten.KeyNumpadAdd:      {0x4E, false},
	ebiten.KeyNumpad1:        {0x4F, false},
	ebiten.KeyNumpad2:        {0x50, false},
	ebiten.KeyNumpad3:        {0x51, false},
	ebiten.KeyNumpad0:        {0x52, false},
	ebiten.KeyNumpadDecimal:  {0x53, false},
	ebiten.KeyF12:            {0x58, false},
	ebiten.KeyIntlBackslash:  {0x56, false}, // left of Z on ISO keyboards: < > |

	// Extended keys
	ebiten.KeyNumpadEnter:  {0x1C, true},
	ebiten.KeyControlRight: {0x1D, true},
	ebiten.KeyNumpadDivide: {0x35, true},
	ebiten.KeyPrintScreen:  {0x37, true},
	ebiten.KeyAltRight:     {0x38, true},
	ebiten.KeyHome:         {0x47, true},
	ebiten.KeyArrowUp:      {0x48, true},
	ebiten.KeyPageUp:       {0x49, true},
	ebiten.KeyArrowLeft:    {0x4B, true},
	ebiten.KeyArrowRight:   {0x4D, true},
	ebiten.KeyEnd:          {0x4F, true},
	ebiten.KeyArrowDown:    {0x50, true},
	ebiten.KeyPageDown:     {0x51, true},
	ebiten.KeyInsert:       {0x52, true},
	ebiten.KeyDelete:       {0x53, true},
	ebiten.KeyMetaLeft:     {0x5B, true},
	ebiten.KeyMetaRight:    {0x5C, true},
	ebiten.KeyContextMenu:  {0x5D, true},
}

// controlKeys are keys that should always use scancodes even in unicode mode
// (they have no printable character representation).
var controlKeys = map[ebiten.Key]bool{
	ebiten.KeyEscape:       true,
	ebiten.KeyBackspace:    true,
	ebiten.KeyTab:          true,
	ebiten.KeyEnter:        true,
	ebiten.KeyControlLeft:  true,
	ebiten.KeyControlRight: true,
	ebiten.KeyShiftLeft:    true,
	ebiten.KeyShiftRight:   true,
	ebiten.KeyAltLeft:      true,
	ebiten.KeyAltRight:     true,
	ebiten.KeyMetaLeft:     true,
	ebiten.KeyMetaRight:    true,
	ebiten.KeyCapsLock:     true,
	ebiten.KeyNumLock:      true,
	ebiten.KeyScrollLock:   true,
	ebiten.KeyF1:           true,
	ebiten.KeyF2:           true,
	ebiten.KeyF3:           true,
	ebiten.KeyF4:           true,
	ebiten.KeyF5:           true,
	ebiten.KeyF6:           true,
	ebiten.KeyF7:           true,
	ebiten.KeyF8:           true,
	ebiten.KeyF9:           true,
	ebiten.KeyF10:          true,
	ebiten.KeyF12:          true,
	ebiten.KeyPrintScreen:  true,
	ebiten.KeyInsert:       true,
	ebiten.KeyDelete:       true,
	ebiten.KeyHome:         true,
	ebiten.KeyEnd:          true,
	ebiten.KeyPageUp:       true,
	ebiten.KeyPageDown:     true,
	ebiten.KeyArrowUp:      true,
	ebiten.KeyArrowDown:    true,
	ebiten.KeyArrowLeft:    true,
	ebiten.KeyArrowRight:   true,
	ebiten.KeyContextMenu:  true,
	ebiten.KeyNumpadEnter:  true,
}

// DPR returns the primary monitor's device pixel ratio.
// Safe to call before RunGame.
func DPR() float64 {
	return ebiten.Monitor().DeviceScaleFactor()
}

// game implements ebiten.Game for the RDP viewer.
type game struct {
	client       *rdp.Client
	input        inputSink     // the client's queue, or a recorder in tests
	inputQueue   *inputQueue   // nil when a test builds game directly
	grab         *keyboardGrab // holds the keyboard while focused; nil when off
	log          *slog.Logger
	keyboardMode rdp.KeyboardMode
	screen       *ebiten.Image
	width        int
	height       int
	fbBuf        []byte // top-down RGBA scratch shared by uploads under mu
	mu           sync.Mutex
	// inPaint is true while a batch holds mu, from OnBeginPaint to
	// OnEndPaint, and dirty is the area of the framebuffer that the
	// ordinary updates in it have changed. Only the client's receive
	// goroutine, which runs every drawing callback, reads them.
	inPaint bool
	dirty   image.Rectangle
	// unshown holds when each frame that Draw has yet to show began, while
	// someone asks for the times. mu guards it.
	unshown []time.Time

	polled        inputState
	cursor        cursor
	resizing      resizeWatch
	clip          *clipboardSync
	clipNeedsSync atomic.Bool // a reconnect asks for the local clipboard
	drop          *fileDrop   // local file preview, owned by the game loop
	dropTarget    string

	// pointers keeps the cursor made for each cached pointer shape by
	// its cache index, with the update the shape came in.
	pointers [caps.PointerCacheSize]cachedPointer
	// cursorMu guards cursor and pointers: OnPointer gives setPointer the
	// current pointer on the goroutine that registers it, not the
	// client's receive goroutine.
	cursorMu sync.Mutex

	sound soundPlayer
	// window is the viewer that shows this session, nil for a session
	// that no other one can replace.
	window *sessionWindow

	// dialog says whether the window shows the session or a dialog
	// about its connection, and view draws that dialog on the game loop.
	dialog sessionDialog
	view   dialogView
	// stalled is the client's last word that the connection does not
	// answer, under mu, and stall then shows the picture in grey under a
	// notice.
	stalled bool
	stall   stallView
	// viewScale is the number of session pixels to a logical window
	// pixel, which LayoutF finds and the dialog is drawn at.
	viewScale float64

	// DPR / scaling options
	noDPR       bool // skip DPR scaling (RDP at logical resolution)
	interpolate bool // use bilinear interpolation instead of nearest-neighbor
}

// Run launches the graphical desktop viewer using Ebiten and returns
// when its window closes. Pass the saved settings for Retry as opts.
// Give [rdp.NewClient] a separate copy made with [rdp.Options.Clone].
func Run(client *rdp.Client, opts *rdp.Options, width, height int, options ...Option) error {
	w := newSessionWindow(newGame(client, opts, width, height), opts, newRetryOptions(options))
	defer w.close()
	return runWindow(w, width, height, opts.NoDPR, "gopher-rdp")
}

// windowClass names the viewer's windows in the X11 WM_CLASS property, so
// that window manager rules, such as KWin's, can match gopher-rdp.
const windowClass = "gopher-rdp"

// windowOptions returns the options every viewer window runs with.
func windowOptions() *ebiten.RunGameOptions {
	return &ebiten.RunGameOptions{X11ClassName: windowClass, X11InstanceName: windowClass}
}

// runWindow sizes and titles the window, then runs g in it until the
// window closes.
func runWindow(g ebiten.Game, width, height int, noDPR bool, title string) error {
	setWindow(width, height, noDPR)
	hideWindow()
	ebiten.SetWindowTitle(title)
	return ebiten.RunGameWithOptions(g, windowOptions())
}

// newGame returns the viewer for a connected client and registers its
// callbacks. width and height are the session size in pixels.
func newGame(client *rdp.Client, opts *rdp.Options, width, height int) *game {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	logger = logger.With("component", "GUI")

	// An immediate resize can precede callback registration. During
	// recovery use the requested size until a framebuffer exists again.
	if w, h := client.FramebufferDims(); w > 0 && h > 0 {
		width, height = w, h
	}
	screen := ebiten.NewImage(width, height)
	screen.Fill(color.NRGBA{0, 0, 0, 0xFF}) // opaque black — prevents desktop bleed-through
	inputQ := newClientInputQueue(client, logger)
	g := &game{
		client:       client,
		input:        inputQ,
		inputQueue:   inputQ,
		grab:         newKeyboardGrab(opts.GrabKeyboard, logger),
		log:          logger,
		keyboardMode: opts.KeyboardMode,
		screen:       screen,
		width:        width,
		height:       height,
		viewScale:    1,
		noDPR:        opts.NoDPR,
		interpolate:  opts.Interpolate,
		sound:        soundPlayer{log: logger},
	}
	g.clip = newClipboardSync(logger, true, client.SetClipboardData, client.WaitClipboardAck)
	g.clip.disabled = !opts.Clipboard
	if opts.Clipboard && opts.ClipboardFiles {
		g.clip.readFiles = display.ReadClipboardFiles
		g.clip.pasteFiles = client.PasteClipboardFiles
		g.dropTarget = opts.Host
		if opts.Port != 0 {
			g.dropTarget = net.JoinHostPort(opts.Host, strconv.Itoa(opts.Port))
		}
	}
	g.registerPaint()
	g.registerSession()
	if opts.Clipboard {
		g.registerClipboard()
	}
	g.registerAudio()
	// Show what the session drew before the viewer attached.
	g.mu.Lock()
	g.blitFramebuffer()
	g.mu.Unlock()
	return g
}

// lockPaint takes mu unless a paint batch already holds it, and returns
// the matching unlock.
func (g *game) lockPaint() func() {
	if g.inPaint {
		return func() {}
	}
	g.mu.Lock()
	return g.mu.Unlock
}

// maxUnshown bounds the frames that wait for Draw to report them.
const maxUnshown = 256

// registerPaint registers the callbacks that draw the session. During
// a batch, the begin callback holds mu until the end callback, so that
// Draw never shows a partly drawn frame.
func (g *game) registerPaint() {
	g.client.OnPaint(func() {
		g.mu.Lock()
		g.inPaint = true
	}, func() {
		// Strided rectangles are on the screen already. Ordinary updates
		// reach it from the framebuffer, which the client also writes
		// each strided rectangle to before the callback, so the copy
		// never covers a newer one. A batch with neither, such as a
		// pointer change, leaves the screen alone.
		if !g.dirty.Empty() {
			g.blitDirty()
			g.dirty = image.Rectangle{}
		}
		// Draw does not run while the window is minimized.
		if start, ok := g.client.FrameStart(); ok && len(g.unshown) < maxUnshown {
			g.unshown = append(g.unshown, start)
		}
		g.inPaint = false
		g.mu.Unlock()
	})
	// GFX pipeline updates: 32bpp top-down RGBA with a stride, read
	// straight from the surface buffer.
	g.client.OnStridedBitmap(func(x, y, w, h int, data []byte, stride int) {
		defer g.lockPaint()()
		g.drawStrided(x, y, w, h, data, stride)
	})
	// Other updates draw into the framebuffer. The end of their batch
	// copies the area they changed to the screen.
	g.client.OnBitmap(func(u *rdp.BitmapUpdate) {
		defer g.lockPaint()()
		g.dirty = g.dirty.Union(image.Rect(u.X, u.Y, u.X+u.Width, u.Y+u.Height))
	})
	g.client.OnResize(g.resized)
}

// blitFramebuffer copies the client's framebuffer to the screen, which
// it first resizes if the framebuffer's size changed before OnResize.
// mu is held.
func (g *game) blitFramebuffer() {
	w, h := g.client.FramebufferDims()
	if w <= 0 || h <= 0 {
		return
	}
	if need := w * h * 4; len(g.fbBuf) < need {
		g.fbBuf = make([]byte, need)
	}
	rw, rh := g.client.FramebufferWriteTopDown(g.fbBuf)
	if rw <= 0 || rh <= 0 {
		return
	}
	if rw != g.width || rh != g.height {
		g.width, g.height = rw, rh
		g.screen = ebiten.NewImage(rw, rh)
	}
	g.screen.WritePixels(g.fbBuf[:rw*rh*4])
}

// blitDirty copies the area that the batch's ordinary updates changed
// from the client's framebuffer to the screen: a batch that changes a
// few pixels then costs no copy of the whole frame. A framebuffer of
// another size than the screen, whose OnResize is yet to come, is copied
// whole. mu is held.
func (g *game) blitDirty() {
	bounds := g.screen.Bounds()
	if w, h := g.client.FramebufferDims(); w != bounds.Dx() || h != bounds.Dy() {
		g.blitFramebuffer()
		return
	}
	r := g.dirty.Intersect(bounds)
	if need := r.Dx() * r.Dy() * 4; len(g.fbBuf) < need {
		g.fbBuf = make([]byte, need)
	}
	if r = g.client.FramebufferWriteRectTopDown(g.fbBuf, r); !r.Empty() {
		writeRect(g.screen, r, g.fbBuf[:r.Dx()*r.Dy()*4])
	}
}

// showFramebuffer replaces the screen with a black one of the session's
// size, then copies the framebuffer onto it, at the framebuffer's size
// when that differs. mu is held.
func (g *game) showFramebuffer() {
	g.screen = ebiten.NewImage(g.width, g.height)
	g.screen.Fill(color.NRGBA{0, 0, 0, 0xFF})
	g.blitFramebuffer()
}

// opaqueRGBA checks eight pixels at a time. Both alpha bytes in every
// pair must be all ones for them to survive the bitwise AND.
func opaqueRGBA(p []byte) bool {
	const alpha = 0xff000000ff000000
	for len(p) >= 32 {
		pairs := binary.LittleEndian.Uint64(p) & binary.LittleEndian.Uint64(p[8:]) &
			binary.LittleEndian.Uint64(p[16:]) & binary.LittleEndian.Uint64(p[24:])
		if pairs&alpha != alpha {
			return false
		}
		p = p[32:]
	}
	for i := 3; i < len(p); i += 4 {
		if p[i] != 0xff {
			return false
		}
	}
	return true
}

// drawStrided uploads a rectangle clipped on the right and bottom. Only
// a zero alpha byte needs replacing. mu is held.
func (g *game) drawStrided(x, y, w, h int, data []byte, stride int) {
	w = min(w, g.width-x)
	h = min(h, g.height-y)
	if w <= 0 || h <= 0 {
		return
	}
	r := image.Rect(x, y, x+w, y+h)
	rowBytes := w * 4
	needed := rowBytes * h
	packed := stride == rowBytes || h == 1
	if packed && opaqueRGBA(data[:needed]) {
		// WritePixels takes its own copy before the decoder reuses data.
		writeRect(g.screen, r, data[:needed])
		return
	}
	if len(g.fbBuf) < needed {
		g.fbBuf = make([]byte, needed)
	}
	rgba := g.fbBuf[:needed]
	for row := range h {
		copy(rgba[row*rowBytes:], data[row*stride:row*stride+rowBytes])
	}
	if packed || !opaqueRGBA(rgba) {
		for i := 3; i < needed; i += 4 {
			if rgba[i] == 0 {
				rgba[i] = 0xff
			}
		}
	}
	writeRect(g.screen, r, rgba)
}

// resized replaces the screen with one of the session's new size that
// shows the framebuffer, which the client resized before the callback
// and which holds what the server drew since, and asks the server to
// redraw the whole screen.
func (g *game) resized(newW, newH int) {
	unlock := g.lockPaint()
	g.width = newW
	g.height = newH
	g.showFramebuffer()
	unlock()
	g.log.LogAttrs(context.Background(), slog.LevelInfo, "resized", slog.Int("width", newW), slog.Int("height", newH))
	if err := g.client.RefreshRect(0, 0, newW, newH); err != nil {
		g.log.LogAttrs(context.Background(), slog.LevelError, "RefreshRect after resize failed", slog.Any("error", err))
	}
}

// registerSession registers the disconnect, reconnect, stall and pointer
// callbacks, keeping the disconnect, reconnect and stall callbacks set
// before.
func (g *game) registerSession() {
	prevDisconnect := g.client.GetOnDisconnect()
	g.client.OnDisconnect(func(err error) {
		g.log.LogAttrs(context.Background(), slog.LevelInfo, "RDP disconnected", slog.Any("error", err))
		g.clearInput()
		g.dialog.ended(err, time.Now())
		if prevDisconnect != nil {
			prevDisconnect(err)
		}
	})
	prevReconnecting := g.client.GetOnReconnecting()
	g.client.OnReconnecting(func() {
		g.log.LogAttrs(context.Background(), slog.LevelInfo, "RDP reconnecting")
		g.clearInput()
		g.dialog.reconnecting(time.Now())
		if prevReconnecting != nil {
			prevReconnecting()
		}
	})
	prevStall := g.client.GetOnStall()
	g.client.OnStall(func(stalled bool) {
		g.mu.Lock()
		g.stalled = stalled
		g.mu.Unlock()
		if prevStall != nil {
			prevStall(stalled)
		}
	})
	prevAttempt := g.client.GetOnReconnectAttempt()
	g.client.OnReconnectAttempt(func(a rdp.ReconnectAttempt) {
		g.dialog.attempted(a, time.Now())
		if prevAttempt != nil {
			prevAttempt(a)
		}
	})
	prevReconnected := g.client.GetOnReconnected()
	g.client.OnReconnected(func() {
		g.log.LogAttrs(context.Background(), slog.LevelInfo, "RDP reconnected")
		// The old session's screen goes before input resumes; the new
		// connection's framebuffer holds what it has drawn so far, also
		// when the size stayed and no OnResize came. mu orders the state
		// change with catchUp's.
		g.mu.Lock()
		g.showFramebuffer()
		g.polled.locksSent.Store(false)
		g.clip.remote.Add(1)
		g.clipNeedsSync.Store(true)
		g.dialog.reconnected()
		g.mu.Unlock()
		if prevReconnected != nil {
			prevReconnected()
		}
	})
	g.client.OnPointer(g.setPointer)
	g.catchUp()
}

// catchUp shows the dialog about the session's end, or about a
// reconnect in progress, when that happened before the callbacks above
// replaced the earlier ones, which got the news instead. It holds mu, as
// the reconnected callback does, so that a reconnect completing
// meanwhile still shows the session again.
func (g *game) catchUp() {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.client.SessionDone():
		g.dialog.ended(g.client.DisconnectCause(), time.Now())
		return
	default:
	}
	select {
	case <-g.client.Done():
		g.dialog.reconnecting(time.Now())
	default:
	}
}

// cachedPointer is a pointer shape's update and the cursor made from it.
type cachedPointer struct {
	update *rdp.PointerUpdate
	cursor cursor
}

// setPointer applies the session's pointer update: no pointer, the
// system pointer, or a shape that the window draws itself. The client
// repeats a cached pointer as the update its shape came in, which then
// reuses the image made for it.
func (g *game) setPointer(u *rdp.PointerUpdate) {
	g.cursorMu.Lock()
	defer g.cursorMu.Unlock()
	switch u.Type {
	case rdp.PointerNull:
		g.cursor = cursor{hidden: true}
	case rdp.PointerDefault:
		g.cursor = cursor{}
	case rdp.PointerShape:
		i := int(u.CacheIndex)
		if i < len(g.pointers) && g.pointers[i].update == u {
			g.cursor = g.pointers[i].cursor
			return
		}
		w, h := int(u.Width), int(u.Height)
		if w > 0 && h > 0 && len(u.Data) >= w*h*4 {
			g.cursor = cursor{img: cursorImage(w, h, u.Data), hotX: int(u.HotSpotX), hotY: int(u.HotSpotY)}
			if i < len(g.pointers) {
				g.pointers[i] = cachedPointer{update: u, cursor: g.cursor}
			}
		}
	}
}

// registerClipboard bridges the remote clipboard to the local one.
func (g *game) registerClipboard() {
	display.CheckClipboard(g.log)
	g.client.OnClipboardText(func(text string) {
		g.log.LogAttrs(context.Background(), slog.LevelInfo, "clipboard text from remote", slog.Int("chars", len(text)))
		g.clip.writeRemoteText(text)
	})
	g.client.OnClipboardImage(func(pngData []byte) {
		g.log.LogAttrs(context.Background(), slog.LevelInfo, "clipboard image from remote", slog.Int("bytes", len(pngData)))
		g.clip.writeRemoteImage(pngData)
	})
	// Last, since a copy the session reported before this runs comes at
	// once and is requested from the callbacks above.
	g.client.OnClipboardUpdate(func(hasText, hasImage bool) {
		g.clip.remote.Add(1)
		g.log.LogAttrs(context.Background(), slog.LevelInfo, "clipboard update from remote",
			slog.Bool("hasText", hasText), slog.Bool("hasImage", hasImage))
		g.logError("clipboard request failed", display.FetchRemoteClipboard(g.client, hasText, hasImage, true))
	})
}

// registerAudio plays the session's audio.
func (g *game) registerAudio() {
	g.client.OnAudioData(g.sound.play)
	g.client.OnAudioClose(g.sound.pause)
}

// logError logs err, if any, at error level.
func (g *game) logError(msg string, err error) {
	if err != nil {
		g.log.LogAttrs(context.Background(), slog.LevelError, msg, slog.Any("error", err))
	}
}

// setWindow sets the window to the logical size the user requested (e.g.
// -gui 1800x1000) and makes it resizable. The RDP resolution (width x
// height) is already scaled by DPR in main.go, so the logical window size
// is width/DPR — matching web client behavior where the browser viewport
// is the logical size and RDP renders at viewport*DPR.
func setWindow(width, height int, noDPR bool) {
	scale := ebiten.Monitor().DeviceScaleFactor()
	if noDPR {
		scale = 1.0
	}
	logW := int(math.Round(float64(width) / scale))
	logH := int(math.Round(float64(height) / scale))
	ebiten.SetWindowSize(logW, logH)
	ebiten.SetWindowResizingMode(ebiten.WindowResizingModeEnabled)
}

// disconnectPressed reserves only Right Ctrl+F4 for the local viewer.
// Left Ctrl+F4 and other combinations remain available to remote apps.
func disconnectPressed() bool {
	return inpututil.IsKeyJustPressed(ebiten.KeyF4) &&
		ebiten.IsKeyPressed(ebiten.KeyControlRight) &&
		!ebiten.IsKeyPressed(ebiten.KeyControlLeft) &&
		!ebiten.IsKeyPressed(ebiten.KeyShift) &&
		!ebiten.IsKeyPressed(ebiten.KeyAlt) &&
		!ebiten.IsKeyPressed(ebiten.KeyMeta)
}

// ctrlPressed reports whether either Ctrl key is held.
func ctrlPressed() bool {
	return ebiten.IsKeyPressed(ebiten.KeyControlLeft) || ebiten.IsKeyPressed(ebiten.KeyControlRight)
}

// shiftPressed reports whether either Shift key is held.
func shiftPressed() bool {
	return ebiten.IsKeyPressed(ebiten.KeyShiftLeft) || ebiten.IsKeyPressed(ebiten.KeyShiftRight)
}

// scale returns the factor from the window's logical pixels to the
// session's.
func (g *game) scale() float64 {
	if g.noDPR {
		return 1
	}
	return ebiten.Monitor().DeviceScaleFactor()
}

// Update handles the viewer's hotkeys and sends its input to the
// session, or to the dialog while the window shows one.
func (g *game) Update() error {
	showWindow(g.log)
	sessionPrompt := g.dialog.active()
	inDialog := sessionPrompt || g.drop != nil
	g.grab.update(ebiten.IsFocused() && !inDialog)
	if disconnectPressed() {
		g.log.LogAttrs(context.Background(), slog.LevelInfo, "hotkey: disconnect")
		g.disconnect()
		return ebiten.Termination
	}
	if inDialog {
		if !sessionPrompt {
			g.updateDrop()
			return g.view.err
		}
		g.dismissDrop()
		g.clip.focusChanged(false)
		action, err := g.view.update(&g.dialog, time.Now())
		if err != nil {
			return err
		}
		return g.apply(action)
	}
	g.view.setCursor(ebiten.CursorShapeDefault)
	if files := ebiten.DroppedFiles(); files != nil {
		g.startDrop(files)
		return nil
	}
	focused := ebiten.IsFocused()
	g.clip.focusChanged(focused)
	// A copy made while the session reconnected goes once it is back.
	if focused && g.clipNeedsSync.Swap(false) {
		g.clip.syncLocal()
	}
	g.shortcuts()
	if g.drop != nil {
		return nil
	}
	g.polled.poll(g.input, g.keyboardMode)
	return nil
}

// shortcuts applies viewer hotkeys before forwarding the tick's input.
func (g *game) shortcuts() {
	if inpututil.IsKeyJustPressed(ebiten.KeyF11) {
		toggleFullscreen()
		g.log.LogAttrs(context.Background(), slog.LevelInfo, "hotkey: fullscreen",
			slog.Bool("fullscreen", ebiten.IsFullscreen()))
	}
	if ctrlPressed() && shiftPressed() {
		// Diagnostics: Ctrl+Shift+D dumps the framebuffer, the screen and
		// the EGFX surfaces; Ctrl+Shift+R redraws from the framebuffer.
		if inpututil.IsKeyJustPressed(ebiten.KeyD) {
			g.dumpAll()
		}
		if inpututil.IsKeyJustPressed(ebiten.KeyR) {
			g.refreshScreenFromFramebuffer()
		}
	}
	if pastePressed() {
		g.paste()
	}
}

// clearInput discards queued input that has not started writing yet.
func (g *game) clearInput() {
	if g.inputQueue != nil {
		g.inputQueue.clear()
	}
}

// closeInput stops accepting new input and releases the queue's worker.
func (g *game) closeInput() {
	if g.inputQueue != nil {
		g.inputQueue.close()
	}
}

// disconnect ends the session, or the retry that is to replace it, for the
// shortcut.
func (g *game) disconnect() {
	g.closeInput()
	if g.window == nil || !g.window.retries.cancel(display.ErrDisconnectShortcut) {
		_ = g.client.CloseWithCause(display.ErrDisconnectShortcut)
	}
}

// apply carries out a dialog's action. Cancel stops the reconnect and
// shows why the session ended: the cancel, or an end that came first. It
// stops Retry likewise. Close ends the game loop.
func (g *game) apply(a dialogAction) error {
	switch a {
	case dialogActionCancel:
		g.log.LogAttrs(context.Background(), slog.LevelInfo, "reconnect canceled")
		if g.window != nil && g.window.retries.cancel(display.ErrReconnectCanceled) {
			g.window.retries.failed(display.ErrReconnectCanceled)
			g.dialog.connectFailed(display.ErrReconnectCanceled, true, time.Now())
			return nil
		}
		_ = g.client.CloseWithCause(display.ErrReconnectCanceled)
		cause := g.client.DisconnectCause()
		if cause == nil {
			cause = display.ErrReconnectCanceled
		}
		g.dialog.ended(cause, time.Now())
	case dialogActionRetry:
		g.window.retry()
	case dialogActionClose:
		return ebiten.Termination
	case dialogActionNone:
	}
	return nil
}

// paste intercepts the physical V while reviewing files. A Ctrl press
// from an earlier tick needs a release even if the user cancels.
func (g *game) paste() {
	var done <-chan struct{}
	if g.clip.readFiles != nil {
		done = g.client.Done()
	}
	files := g.clip.beforePaste()
	if files.err == nil && len(files.paths) == 0 {
		return
	}
	for _, k := range []ebiten.Key{ebiten.KeyControlLeft, ebiten.KeyControlRight} {
		if inpututil.KeyPressDuration(k) > 1 {
			key := keyMap[k]
			g.input.key(key.scancode, false, key.extended)
		}
	}
	g.startFileReview(done, nil, files)
}

// dumpAll writes the framebuffer, the screen and the EGFX surfaces to
// files in the working directory.
func (g *game) dumpAll() {
	if fname, err := g.client.DumpFramebuffer(); err != nil {
		g.logError("framebuffer dump failed", err)
	} else {
		g.log.LogAttrs(context.Background(), slog.LevelInfo, "framebuffer dumped", slog.String("file", fname))
	}
	g.dumpScreen()
	for _, f := range g.client.DumpEGFXSurfaces() {
		g.log.LogAttrs(context.Background(), slog.LevelInfo, "surface dumped", slog.String("file", f))
	}
}

// Draw shows the session's screen and the remote pointer, in grey under
// a notice while the connection does not answer, or its last frame
// dimmed under the dialog about its connection.
func (g *game) Draw(screen *ebiten.Image) {
	g.mu.Lock()
	defer g.mu.Unlock()
	stalled := g.stalled
	if stalled {
		g.stall.picture(screen, g.screen)
	} else {
		screen.DrawImage(g.screen, nil)
	}
	for _, start := range g.unshown {
		g.client.FrameShown(start)
	}
	g.unshown = g.unshown[:0]
	if g.dialog.active() {
		g.view.cover(screen, &g.dialog, g.viewScale, true, time.Now())
		return
	}
	if g.drop != nil {
		g.view.cover(screen, &g.dialog, g.viewScale, false, time.Now())
		g.drop.draw(screen, &g.view, g.viewScale)
		return
	}
	g.cursorMu.Lock()
	current := g.cursor
	g.cursorMu.Unlock()
	current.draw(screen)
	if stalled {
		g.stall.draw(screen, g.viewScale)
	}
}

// DrawFinalScreen scales the offscreen buffer to the physical screen:
// pixel for pixel by default, bilinear with -interpolate.
func (g *game) DrawFinalScreen(screen ebiten.FinalScreen, offscreen *ebiten.Image, geoM ebiten.GeoM) {
	op := &ebiten.DrawImageOptions{}
	op.GeoM = geoM
	if g.interpolate {
		op.Filter = ebiten.FilterLinear
	} else {
		op.Filter = ebiten.FilterNearest
	}
	screen.DrawImage(offscreen, op)
}

// Layout returns the session's size; LayoutF is used instead.
func (g *game) Layout(_, _ int) (int, int) {
	return g.width, g.height
}

// LayoutF implements ebiten.LayoutFer for precise HiDPI handling and
// asks for a new session size when the window's changes.
func (g *game) LayoutF(outsideWidth, outsideHeight float64) (float64, float64) {
	g.mu.Lock()
	curW, curH := g.width, g.height
	g.mu.Unlock()
	g.resizing.layout(outsideWidth, outsideHeight, g.scale(), curW, curH, g.input)
	if outsideWidth > 0 && outsideHeight > 0 {
		g.viewScale = fitScale(curW, curH, outsideWidth, outsideHeight)
	}
	return float64(curW), float64(curH)
}

// fitScale returns how many pixels of a session's width×height screen
// make one logical pixel of a window of the given size, which shows the
// screen scaled to fit.
func fitScale(width, height int, windowW, windowH float64) float64 {
	return max(float64(width)/windowW, float64(height)/windowH)
}

// cursor is the remote pointer a viewer draws: a shape and its hot
// spot, hidden, or the system pointer when neither.
type cursor struct {
	img        *ebiten.Image
	hotX, hotY int
	hidden     bool
}

// cursorImage makes the image of a w×h pointer shape from its
// straight-alpha RGBA pixels. Ebitengine's WritePixels would read them
// as premultiplied, and a clear pixel that keeps its colour would add
// it to the screen; NewImageFromImage converts an NRGBA image.
func cursorImage(w, h int, rgba []byte) *ebiten.Image {
	return ebiten.NewImageFromImage(&image.NRGBA{Pix: rgba[:w*h*4], Stride: w * 4, Rect: image.Rect(0, 0, w, h)})
}

// draw shows the pointer on screen and sets the system pointer's mode.
func (c cursor) draw(screen *ebiten.Image) {
	switch {
	case c.img != nil:
		ebiten.SetCursorMode(ebiten.CursorModeHidden)
		mx, my := ebiten.CursorPosition()
		op := &ebiten.DrawImageOptions{}
		op.GeoM.Translate(float64(mx-c.hotX), float64(my-c.hotY))
		screen.DrawImage(c.img, op)
	case c.hidden:
		ebiten.SetCursorMode(ebiten.CursorModeHidden)
	default:
		ebiten.SetCursorMode(ebiten.CursorModeVisible)
	}
}

// writeRect writes pix to the rectangle r of img. Ebitengine's
// SubImage always returns an *ebiten.Image.
func writeRect(img *ebiten.Image, r image.Rectangle, pix []byte) {
	if sub, ok := img.SubImage(r).(*ebiten.Image); ok {
		sub.WritePixels(pix)
	}
}

// dumpScreen saves the ebiten screen image as a PPM file for debugging.
func (g *game) dumpScreen() {
	g.mu.Lock()
	if g.screen == nil {
		g.mu.Unlock()
		return
	}
	w, h := g.screen.Bounds().Dx(), g.screen.Bounds().Dy()
	pix := make([]byte, w*h*4)
	g.screen.ReadPixels(pix)
	g.mu.Unlock()
	fname := "screen_" + strconv.Itoa(w) + "x" + strconv.Itoa(h) + ".ppm"
	if err := util.WritePPM(fname, pix, w, h); err != nil {
		g.logError("screen dump failed", err)
		return
	}
	g.log.LogAttrs(context.Background(), slog.LevelInfo, "screen dumped", slog.String("file", fname))
}

// refreshScreenFromFramebuffer copies the current framebuffer, including
// a resize whose callback has not arrived yet.
func (g *game) refreshScreenFromFramebuffer() {
	g.mu.Lock()
	g.blitFramebuffer()
	w, h := g.width, g.height
	g.mu.Unlock()
	g.log.LogAttrs(context.Background(), slog.LevelInfo, "screen refreshed from framebuffer",
		slog.Int("w", w), slog.Int("h", h))
}
