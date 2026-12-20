//go:build gui

package gui

import (
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"io"
	"log/slog"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/protocol/caps"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpsnd"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/audio"
	"github.com/hajimehoshi/ebiten/v2/inpututil"
)

// childGame implements ebiten.Game for a single monitor in multi-display mode.
// It communicates with the broker process via stdin/stdout pipes.
type childGame struct {
	log          *slog.Logger
	grab         *keyboardGrab // holds the keyboard while focused; nil when off
	keyboardMode rdp.KeyboardMode
	monIdx       int
	screen       *ebiten.Image
	width        int
	height       int
	rgbaBuf      []byte
	mu           sync.Mutex

	input       inputState
	cursor      cursor
	cursorCache [caps.PointerCacheSize]*cursor // by cache index
	resizing    resizeWatch
	audio       childAudio
	clip        *clipboardSync

	// Pipe output
	outMu  sync.Mutex
	stdout io.Writer

	// Disconnect detection
	disconnected atomic.Bool
	terminated   atomic.Bool

	// Hotkey state
	initialW int // RDP resolution at startup (for fullscreen restore)
	initialH int
}

// childAudio plays the broker's audio samples, set up with the first.
type childAudio struct {
	once   sync.Once
	stream *pcmStream
	// player must stay referenced: Ebitengine closes a player once it is
	// unreachable (audio.go of ebiten v2.10.7, runtime.AddCleanup).
	player *audio.Player
}

// childLogLevels maps GOPHER_RDP_LOG_LEVEL to slog levels; trace is
// rdp.LevelTrace.
var childLogLevels = map[string]slog.Level{
	"trace": slog.Level(-8),
	"debug": slog.LevelDebug,
	"info":  slog.LevelInfo,
	"warn":  slog.LevelWarn,
	"error": slog.LevelError,
}

// RunChild is the entry point for child processes. Called from main() when
// GOPHER_RDP_CHILD is set. Reads MsgInit from stdin, creates an Ebiten
// window, and runs the game loop.
func RunChild() error {
	logger := slog.New(slog.DiscardHandler)
	if lvl := os.Getenv("GOPHER_RDP_LOG_LEVEL"); lvl != "" && lvl != "off" {
		level, ok := childLogLevels[lvl]
		if !ok {
			level = slog.LevelInfo
		}
		logger = slog.New(newChildLogHandler(os.Stderr, level))
	}

	var buf [256]byte
	msgType, payload, err := ReadMsg(os.Stdin, buf[:])
	if err != nil {
		return fmt.Errorf("read init: %w", err)
	}
	if msgType != MsgInit || len(payload) < 14 {
		return fmt.Errorf("expected MsgInit, got type=%d len=%d", msgType, len(payload))
	}

	monIdx, _, _, w, h, kbMode, primary, grabKeyboard := DecodeInit(payload)
	width, height := int(w), int(h)
	logger = logger.With("monitor", monIdx)
	logger.Info("child starting", "width", width, "height", height, "kbMode", kbMode)

	screen := ebiten.NewImage(width, height)
	screen.Fill(color.NRGBA{0, 0, 0, 0xFF})
	g := &childGame{
		log:          logger,
		grab:         newKeyboardGrab(grabKeyboard, logger),
		keyboardMode: rdp.KeyboardMode(kbMode),
		monIdx:       int(monIdx),
		screen:       screen,
		width:        width,
		height:       height,
		rgbaBuf:      make([]byte, width*height*4),
		stdout:       os.Stdout,
		initialW:     width,
		initialH:     height,
	}
	g.clip = newClipboardSync(logger, false, func(text string, _ []byte) error {
		g.sendMsg(MsgChildClipboard, []byte(text))
		return nil
	}, nil)
	go g.recvLoop(os.Stdin)

	// Set window size in logical pixels for HiDPI.
	scale := ebiten.Monitor().DeviceScaleFactor()
	ebiten.SetWindowSize(int(math.Round(float64(width)/scale)), int(math.Round(float64(height)/scale)))
	title := fmt.Sprintf("gopher-rdp [display %d]", monIdx)
	if primary {
		title += " (primary)"
	}
	ebiten.SetWindowTitle(title)
	ebiten.SetWindowResizingMode(ebiten.WindowResizingModeEnabled)
	return ebiten.RunGameWithOptions(g, windowOptions())
}

// sendMsg writes a message to the broker via stdout. A failed write
// means the broker is gone, which the receive loop also sees.
func (g *childGame) sendMsg(msgType byte, payload []byte) {
	g.outMu.Lock()
	err := WriteMsg(g.stdout, msgType, payload)
	g.outMu.Unlock()
	if err != nil {
		g.log.Debug("message to broker failed", "type", msgType, "error", err)
	}
}

// recvLoop reads messages from the broker via stdin.
func (g *childGame) recvLoop(r io.Reader) {
	buf := make([]byte, 4*1024*1024) // reused for bitmaps
	for {
		msgType, payload, err := ReadMsg(r, buf)
		if err != nil {
			g.log.Info("pipe closed", "error", err)
			g.disconnected.Store(true)
			return
		}
		switch msgType {
		case MsgBitmap:
			g.handleBitmap(payload)
		case MsgCursor:
			g.handleCursor(payload)
		case MsgDisconnect:
			g.log.Info("disconnect received")
			if g.audio.player != nil {
				g.audio.player.Pause()
			}
			g.disconnected.Store(true)
			g.terminated.Store(true)
			return
		case MsgResize:
			g.handleResize(payload)
		case MsgClipboard:
			g.handleClipboard(string(payload))
		case MsgAudio:
			g.handleAudio(payload)
		case MsgResendLocks:
			g.input.locksSent.Store(false)
		}
	}
}

// handleBitmap draws a MsgBitmap's rectangle, clipped to the screen.
func (g *childGame) handleBitmap(payload []byte) {
	if len(payload) < 8 {
		return
	}
	x, y, w, h, rgba := DecodeBitmap(payload)
	ix, iy, iw, ih := int(x), int(y), int(w), int(h)
	if len(rgba) < iw*ih*4 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	iw = min(iw, g.width-ix)
	ih = min(ih, g.height-iy)
	if iw <= 0 || ih <= 0 {
		return
	}
	pix := rgba[:iw*ih*4]
	if iw != int(w) {
		// Clipped on the right: repack the rows at the narrower stride.
		srcStride, dstStride := int(w)*4, iw*4
		if len(g.rgbaBuf) < len(pix) {
			g.rgbaBuf = make([]byte, len(pix))
		}
		for row := range ih {
			copy(g.rgbaBuf[row*dstStride:row*dstStride+dstStride], rgba[row*srcStride:row*srcStride+dstStride])
		}
		pix = g.rgbaBuf[:len(pix)]
	}
	writeRect(g.screen, image.Rect(ix, iy, ix+iw, iy+ih), pix)
}

// handleCursor changes the pointer to a new shape, which it caches when
// its index is within the cache the client advertises, to a cached one
// or to the system or no pointer.
func (g *childGame) handleCursor(payload []byte) {
	if len(payload) < 1 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	switch payload[0] {
	case CursorNull:
		g.cursor = cursor{hidden: true}
	case CursorDefault:
		g.cursor = cursor{}
	case CursorShape:
		if len(payload) < 11 {
			return
		}
		le := binary.LittleEndian
		w, h := int(le.Uint16(payload[7:9])), int(le.Uint16(payload[9:11]))
		rgba := payload[11:]
		if w <= 0 || h <= 0 || len(rgba) < w*h*4 {
			return
		}
		c := cursor{img: cursorImage(w, h, rgba), hotX: int(le.Uint16(payload[3:5])), hotY: int(le.Uint16(payload[5:7]))}
		if i := int(le.Uint16(payload[1:3])); i < len(g.cursorCache) {
			g.cursorCache[i] = &c
		}
		g.cursor = c
	case CursorCached:
		if len(payload) < 3 {
			return
		}
		if i := int(binary.LittleEndian.Uint16(payload[1:3])); i < len(g.cursorCache) && g.cursorCache[i] != nil {
			g.cursor = *g.cursorCache[i]
		}
	}
}

// handleResize replaces the screen with a black one of the new size.
func (g *childGame) handleResize(payload []byte) {
	if len(payload) < 4 {
		return
	}
	w, h := DecodeResize(payload)
	newW, newH := int(w), int(h)
	g.mu.Lock()
	if g.width == newW && g.height == newH {
		g.mu.Unlock()
		return
	}
	g.width = newW
	g.height = newH
	s := ebiten.NewImage(newW, newH)
	s.Fill(color.NRGBA{0, 0, 0, 0xFF})
	g.screen = s
	g.mu.Unlock()
	g.log.Info("resized", "width", newW, "height", newH)
}

// handleClipboard puts the remote clipboard's text on the local one.
func (g *childGame) handleClipboard(text string) {
	g.clip.writeRemoteText(text)
}

// handleAudio plays a MsgAudio's samples. The audio context takes the
// first sample's rate, as Ebitengine allows only one context.
func (g *childGame) handleAudio(payload []byte) {
	if len(payload) < 8 {
		return
	}
	channels, rate, bps, pcm := DecodeAudio(payload)
	if len(pcm) == 0 {
		return
	}
	a := &g.audio
	a.once.Do(func() {
		r := int(rate)
		if r <= 0 {
			r = 44100
		}
		g.log.Info("audio: creating context", "rate", r)
		stream := newPCMStream()
		p, err := audio.NewContext(r).NewPlayer(stream)
		if err != nil {
			g.log.Error("audio player init failed", "error", err)
			return
		}
		p.SetBufferSize(100 * time.Millisecond)
		p.Play()
		a.stream, a.player = stream, p
	})
	if a.stream == nil {
		return
	}
	a.stream.WriteRaw(&rdpsnd.AudioSample{
		Format: rdpsnd.AudioFormat{Channels: channels, SamplesPerSec: rate, BitsPerSample: bps},
		Data:   pcm,
	})
}

// brokerSink sends a child window's input to the broker.
type brokerSink struct{ g *childGame }

// key sends a MsgKeyboard.
func (s brokerSink) key(scancode uint16, pressed, extended bool) {
	var flags uint16
	if extended {
		flags |= pdu.KbdFlagsExtended
	}
	if !pressed {
		flags |= pdu.KbdFlagsRelease
	}
	s.g.sendMsg(MsgKeyboard, EncodeKeyboard(scancode, flags))
}

// pause sends a MsgKeyboard holding Pause as the protocol does: Ctrl with
// the EXTENDED1 prefix, which the broker turns into the whole sequence.
func (s brokerSink) pause() {
	s.g.sendMsg(MsgKeyboard, EncodeKeyboard(0x1D, pdu.KbdFlagsExtended1))
}

// lockKeys sends a MsgLockKeys.
func (s brokerSink) lockKeys(keys rdp.LockKeys) {
	s.g.sendMsg(MsgLockKeys, []byte{byte(keys)})
}

// unicode sends a MsgUnicodeInput.
func (s brokerSink) unicode(unit uint16, pressed bool) {
	var flags uint16
	if !pressed {
		flags = pdu.KbdFlagsRelease
	}
	s.g.sendMsg(MsgUnicodeInput, EncodeUnicode(unit, flags))
}

// mouse sends a MsgMouse.
func (s brokerSink) mouse(x, y int, flags uint16) {
	s.g.sendMsg(MsgMouse, EncodeMouse(x, y, flags))
}

// mouseX sends a MsgMouseX.
func (s brokerSink) mouseX(x, y int, flags uint16) {
	s.g.sendMsg(MsgMouseX, EncodeMouse(x, y, flags))
}

// wheel sends a MsgWheel.
func (s brokerSink) wheel(x, y, steps int, horizontal bool) {
	s.g.sendMsg(MsgWheel, EncodeWheel(x, y, steps, horizontal))
}

// resize asks the broker for a new size of this monitor.
func (s brokerSink) resize(width, height int) {
	s.g.log.LogAttrs(context.Background(), slog.LevelInfo, "window resized, requesting resize",
		slog.Int("width", width), slog.Int("height", height))
	s.g.sendMsg(MsgChildResize, EncodeResize(width, height))
}

// Update handles the window's hotkeys and sends its input to the broker.
func (g *childGame) Update() error {
	if g.terminated.Load() {
		return ebiten.Termination
	}
	g.grab.update(ebiten.IsFocused() && !g.disconnected.Load())
	if disconnectPressed() {
		if !g.disconnected.Load() {
			g.log.Info("hotkey: disconnect")
			g.sendMsg(MsgChildDisconnect, nil)
		}
		return ebiten.Termination
	}
	if g.disconnected.Load() {
		g.clip.focusChanged(false)
		return nil
	}
	g.clip.focusChanged(ebiten.IsFocused())
	sink := brokerSink{g}
	if inpututil.IsKeyJustPressed(ebiten.KeyF11) {
		w, h := toggleFullscreen(g.initialW, g.initialH, ebiten.Monitor().DeviceScaleFactor())
		sink.resize(w, h)
		g.log.Info("hotkey: fullscreen", "fullscreen", ebiten.IsFullscreen(), "width", w, "height", h)
		g.resizing.reset()
	}
	if pastePressed() {
		g.clip.syncLocal()
	}
	g.input.poll(sink, g.keyboardMode)
	return nil
}

// Draw shows the session's screen and the remote pointer, or the
// disconnected notice.
func (g *childGame) Draw(screen *ebiten.Image) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.disconnected.Load() {
		// The session's pointer may have hidden the system one.
		ebiten.SetCursorMode(ebiten.CursorModeVisible)
		drawDigitalOverlay(screen, "Disconnected")
		return
	}
	screen.DrawImage(g.screen, nil)
	g.cursor.draw(screen)
}

// DrawFinalScreen disables filtering for pixel-perfect output.
func (g *childGame) DrawFinalScreen(screen ebiten.FinalScreen, offscreen *ebiten.Image, geoM ebiten.GeoM) {
	op := &ebiten.DrawImageOptions{}
	op.GeoM = geoM
	op.Filter = ebiten.FilterNearest
	screen.DrawImage(offscreen, op)
}

// Layout returns the session's size; LayoutF is used instead.
func (g *childGame) Layout(_, _ int) (int, int) {
	return g.width, g.height
}

// LayoutF implements ebiten.LayoutFer for precise HiDPI handling and
// asks the broker for a new monitor size when the window's changes.
func (g *childGame) LayoutF(outsideWidth, outsideHeight float64) (float64, float64) {
	g.mu.Lock()
	curW, curH := g.width, g.height
	g.mu.Unlock()
	g.resizing.layout(outsideWidth, outsideHeight, ebiten.Monitor().DeviceScaleFactor(), curW, curH, brokerSink{g})
	return float64(curW), float64(curH)
}
