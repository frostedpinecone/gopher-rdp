//go:build gui

package gui

import (
	"context"
	"image"
	"log/slog"
	"math"
	"slices"
	"sync/atomic"
	"time"
	"unicode/utf16"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/inpututil"
)

// inputSink receives a viewer window's input: the session's client in
// the single-window viewer, the broker in a child window, a recorder in
// tests. Positions are relative to the window and may lie outside it
// during a drag.
type inputSink interface {
	key(scancode uint16, pressed, extended bool)
	pause()
	lockKeys(keys rdp.LockKeys)
	unicode(unit uint16, pressed bool)
	mouse(x, y int, flags uint16)
	mouseX(x, y int, flags uint16)
	wheel(x, y, steps int, horizontal bool)
	resize(width, height int)
}

// Key repeat: a held key sends its first repeat after repeatDelay ticks,
// about 500 ms at 60 ticks a second, then one every repeatInterval.
const (
	repeatDelay    = 30
	repeatInterval = 2
)

// resizeDebounce is how long a window keeps a new size before the
// session is asked for it.
const resizeDebounce = 200 * time.Millisecond

// mouseButtons pairs each button with its pointer event flag. Back and
// forward, which GLFW reports as its fourth and fifth buttons (X11's 8
// and 9), go as extended mouse events.
var mouseButtons = [...]struct {
	button   ebiten.MouseButton
	flag     uint16
	extended bool
}{
	{ebiten.MouseButtonLeft, pdu.PtrFlagsButton1, false},
	{ebiten.MouseButtonRight, pdu.PtrFlagsButton2, false},
	{ebiten.MouseButtonMiddle, pdu.PtrFlagsButton3, false},
	{ebiten.MouseButton3, pdu.PtrXFlagsButton1, true}, // back
	{ebiten.MouseButton4, pdu.PtrXFlagsButton2, true}, // forward
}

// modifierKeys are the keys that change what other keys do while held.
var modifierKeys = [...]ebiten.Key{
	ebiten.KeyControlLeft, ebiten.KeyControlRight,
	ebiten.KeyShiftLeft, ebiten.KeyShiftRight,
	ebiten.KeyAltLeft, ebiten.KeyAltRight,
	ebiten.KeyMetaLeft, ebiten.KeyMetaRight,
}

// breakScancode is Break's scancode, Ctrl+Pause, with the extended flag.
const breakScancode = 0x46

// inputState is what a viewer's input polling keeps between ticks.
type inputState struct {
	lastX, lastY int
	// focused reports whether the window had focus at the last poll,
	// and locks the lock keys' states it saw at the last focused one.
	focused bool
	locks   rdp.LockKeys
	// locksSent reports whether the session has the local lock keys'
	// states. A reconnect clears it: it turns every toggle key off.
	locksSent atomic.Bool
	// shortcutKeys holds the keys that Unicode mode pressed as scancodes
	// for a shortcut, so that their releases go as scancodes too.
	shortcutKeys [ebiten.KeyMax + 1]bool
	// altGr keeps Unicode mode's Right Alt from the session until a key
	// or button needs it.
	altGr altGr
	// wheelX and wheelY keep the fractions of a wheel step, which a
	// touchpad gives, until they add up to one: right and up.
	wheelX, wheelY float64
}

// altGr is Right Alt in Unicode mode, which is AltGr on many layouts. The
// characters typed with it go as Unicode, and Windows gives a program no
// character for a key pressed while Alt is down. So its press goes to the
// session only once a scancode key or a mouse button follows it.
// Releasing it before each character instead would open a program's menu,
// as Alt pressed and released alone does.
type altGr struct {
	held bool // pressed locally
	sent bool // pressed in the session
	used bool // another key was pressed while it was held
}

// press takes Right Alt's local press.
func (a *altGr) press() { *a = altGr{held: true, sent: a.sent} }

// need presses Right Alt in the session if it is held and not there yet,
// for a key or button that goes with it.
func (a *altGr) need(sink inputSink) {
	if a.held && !a.sent {
		a.send(sink, true)
	}
}

// typed notes a key that types a character and takes Right Alt back from
// the session.
func (a *altGr) typed(sink inputSink) {
	a.used = true
	if a.sent {
		a.send(sink, false)
	}
}

// release takes Right Alt's local release. A tap of it alone goes to the
// session, where it opens a program's menu.
func (a *altGr) release(sink inputSink) {
	if a.held && !a.used {
		a.need(sink)
	}
	if a.sent {
		a.send(sink, false)
	}
	*a = altGr{}
}

// send presses or releases Right Alt in the session.
func (a *altGr) send(sink inputSink, pressed bool) {
	entry := keyMap[ebiten.KeyAltRight]
	sink.key(entry.scancode, pressed, entry.extended)
	a.sent = pressed
	a.used = a.used || pressed
}

// poll sends one tick's keyboard, mouse and wheel input to sink. In
// Unicode mode, typed characters go as UTF-16 units, and only the keys
// in controlKeys and those pressed with a shortcut modifier as
// scancodes.
func (s *inputState) poll(sink inputSink, mode rdp.KeyboardMode) {
	// Ebitengine reports Caps Lock and Num Lock, not Scroll Lock, which
	// the session therefore gets as off.
	var locks rdp.LockKeys
	if ebiten.IsCapsLockOn() {
		locks |= rdp.CapsLock
	}
	if ebiten.IsNumLockOn() {
		locks |= rdp.NumLock
	}
	synced := s.syncLocks(sink, ebiten.IsFocused(), locks)
	unicode := mode == rdp.KeyboardUnicode
	shortcut := unicode && shortcutHeld(ebiten.IsKeyPressed)
	// A shortcut's keys go as scancodes. The Windows key on X11 and
	// Option, Left Alt, on macOS still let characters through, which
	// would type them twice.
	if unicode && !shortcut {
		if chars := ebiten.AppendInputChars(nil); len(chars) > 0 {
			s.altGr.typed(sink)
			sendChars(sink, chars)
		}
	}
	s.pollKeys(sink, unicode, shortcut, synced)
	s.pollMouse(sink, synced)
}

// pollKeys sends key presses and releases as scancodes: every key's in
// scancode mode, unicode false. In Unicode mode it sends those of the
// keys in controlKeys, and while a shortcut modifier is held those of
// every key, whose release then goes as a scancode too. After the lock
// keys' Synchronize event, synced, it presses the held keys again.
//
// Ebitengine does not tell the order of a tick's events, so a shortcut
// pressed or released within one keeps its modifiers around its keys: their
// presses go first and their releases last. Ebitengine too counts a modifier
// as held in the tick of its release.
func (s *inputState) pollKeys(sink inputSink, unicode, shortcut, synced bool) {
	for _, key := range modifierKeys {
		s.pressKey(sink, key, unicode, synced)
	}
	s.pollPause(sink)
	for key := range keyMap {
		if slices.Contains(modifierKeys[:], key) {
			continue
		}
		if !unicode || controlKeys[key] || shortcut {
			s.pollScancode(sink, key, unicode, synced)
			continue
		}
		if inpututil.IsKeyJustPressed(key) {
			s.altGr.typed(sink) // also a dead key, whose character comes later
		}
		if s.shortcutKeys[key] {
			s.releaseKey(sink, key)
		}
	}
	for _, key := range modifierKeys {
		s.releaseKey(sink, key)
	}
}

// pollScancode sends a key's press and release in their order: a key that
// is down now but was also released in this tick went up first, and one
// that is up now went down first.
func (s *inputState) pollScancode(sink inputSink, key ebiten.Key, unicode, synced bool) {
	if inpututil.KeyPressDuration(key) > 0 {
		s.releaseKey(sink, key)
		s.pressKey(sink, key, unicode, synced)
	} else {
		s.pressKey(sink, key, unicode, synced)
		s.releaseKey(sink, key)
	}
}

// altGrPressedAgain reports whether Right Alt was released and pressed
// again in this tick. Ebitengine counts a modifier as held in the tick of
// its release, so its duration alone does not tell.
func altGrPressedAgain() bool {
	const key = ebiten.KeyAltRight
	return inpututil.IsKeyJustPressed(key) && inpututil.IsKeyJustReleased(key) && inpututil.KeyPressDuration(key) > 0
}

// pressAltGr takes Right Alt's press in Unicode mode, and after a
// Synchronize event, synced, presses it again if the session had it.
func (s *inputState) pressAltGr(sink inputSink, synced bool) {
	if inpututil.IsKeyJustPressed(ebiten.KeyAltRight) {
		if altGrPressedAgain() {
			s.altGr.release(sink)
		}
		s.altGr.press()
	} else if s.altGr.held && inpututil.KeyPressDuration(ebiten.KeyAltRight) == 0 &&
		!inpututil.IsKeyJustReleased(ebiten.KeyAltRight) {
		// Its release went by unseen, as while a dialog had the keyboard.
		s.altGr.used = true
		s.altGr.release(sink)
	}
	if synced && s.altGr.sent {
		s.altGr.send(sink, s.altGr.held)
	}
}

// pressKey sends a key's scancode press if the key was pressed in this tick
// or repeats, and if it is held after a Synchronize event, synced.
func (s *inputState) pressKey(sink inputSink, key ebiten.Key, unicode, synced bool) {
	if unicode && key == ebiten.KeyAltRight {
		s.pressAltGr(sink, synced)
		return
	}
	entry := keyMap[key]
	ticks := inpututil.KeyPressDuration(key)
	// A key also released in this tick has a press but no duration.
	if inpututil.IsKeyJustPressed(key) || keyRepeats(ticks) || synced && ticks > 0 {
		if !slices.Contains(modifierKeys[:], key) {
			s.altGr.need(sink)
		}
		sink.key(entry.scancode, true, entry.extended)
		s.shortcutKeys[key] = unicode && !controlKeys[key]
	}
}

// releaseKey sends a key's scancode release if the key was released in this
// tick.
func (s *inputState) releaseKey(sink inputSink, key ebiten.Key) {
	if !inpututil.IsKeyJustReleased(key) {
		return
	}
	if key == ebiten.KeyAltRight && s.altGr.held { // only in Unicode mode
		if !altGrPressedAgain() {
			s.altGr.release(sink)
		}
		return
	}
	entry := keyMap[key]
	sink.key(entry.scancode, false, entry.extended)
	s.shortcutKeys[key] = false
}

// pollPause sends the Pause key, which has no scancode and no release of
// its own; see [rdp.Client.SendPause]. With Ctrl held a keyboard sends Break
// instead, the extended scancode 0x46 pressed and released at once.
func (s *inputState) pollPause(sink inputSink) {
	if !inpututil.IsKeyJustPressed(ebiten.KeyPause) {
		return
	}
	s.altGr.need(sink)
	if ebiten.IsKeyPressed(ebiten.KeyControlLeft) || ebiten.IsKeyPressed(ebiten.KeyControlRight) {
		sink.key(breakScancode, true, true)
		sink.key(breakScancode, false, true)
	} else {
		sink.pause()
	}
}

// shortcutHeld reports whether a modifier that makes keys shortcuts
// instead of text is held: Ctrl, Left Alt or a Windows key. pressed
// reports a key's state, as [ebiten.IsKeyPressed] does. Right Alt is
// AltGr on many layouts, which types characters, so it does not count;
// GLFW reports AltGr on Windows as Right Alt alone, without the Left
// Ctrl that Windows adds.
func shortcutHeld(pressed func(ebiten.Key) bool) bool {
	return pressed(ebiten.KeyControlLeft) || pressed(ebiten.KeyControlRight) ||
		pressed(ebiten.KeyAltLeft) || pressed(ebiten.KeyMetaLeft) || pressed(ebiten.KeyMetaRight)
}

// syncLocks sends the local lock keys' states when the session lacks
// them: at the first focused poll of each connection, and when the
// window regains focus after they changed elsewhere. It reports
// whether it sent them.
func (s *inputState) syncLocks(sink inputSink, focused bool, locks rdp.LockKeys) bool {
	regained := focused && !s.focused
	s.focused = focused
	if !focused {
		return false
	}
	changed := regained && locks != s.locks
	s.locks = locks
	if s.locksSent.Swap(true) && !changed {
		return false
	}
	sink.lockKeys(locks)
	return true
}

// pollMouse sends a move when the pointer moved, then button changes
// and wheel steps at its position. After the lock keys' Synchronize
// event, synced, it presses the held buttons again.
func (s *inputState) pollMouse(sink inputSink, synced bool) {
	x, y := ebiten.CursorPosition()
	if x != s.lastX || y != s.lastY {
		s.lastX, s.lastY = x, y
		sink.mouse(x, y, pdu.PtrFlagsMove)
	}
	for _, b := range mouseButtons {
		send, down := sink.mouse, pdu.PtrFlagsDown
		if b.extended {
			send, down = sink.mouseX, pdu.PtrXFlagsDown
		}
		if inpututil.IsMouseButtonJustPressed(b.button) || synced && ebiten.IsMouseButtonPressed(b.button) {
			s.altGr.need(sink)
			send(x, y, down|b.flag)
		}
		if inpututil.IsMouseButtonJustReleased(b.button) {
			send(x, y, b.flag)
		}
	}
	wx, wy := ebiten.Wheel()
	if steps := wheelSteps(&s.wheelY, wy); steps != 0 {
		sink.wheel(x, y, steps, false)
	}
	// Ebitengine's horizontal offset is positive to the left, the
	// session's to the right.
	if steps := wheelSteps(&s.wheelX, -wx); steps != 0 {
		sink.wheel(x, y, steps, true)
	}
}

// sendChars presses and releases each UTF-16 unit of chars, so that a
// character outside the Basic Multilingual Plane goes as its surrogate
// pair.
func sendChars(sink inputSink, chars []rune) {
	for _, unit := range utf16.Encode(chars) {
		sink.unicode(unit, true)
		sink.unicode(unit, false)
	}
}

// keyRepeats reports whether a key held for ticks ticks repeats its press
// on this one.
func keyRepeats(ticks int) bool {
	return ticks > repeatDelay && (ticks-repeatDelay)%repeatInterval == 0
}

// wheelSlack lets wheel offsets that add up to just under a step, as
// ten of 0.1 do in floating point, make one.
const wheelSlack = 1e-9

// wheelSteps adds a wheel offset to rest, the fraction of a step left
// over from earlier ones, returns the whole steps they make and keeps
// the remainder in rest. An offset the other way drops rest.
func wheelSteps(rest *float64, offset float64) int {
	if *rest*offset < 0 {
		*rest = 0
	}
	*rest += offset
	steps := int(*rest + math.Copysign(wheelSlack, *rest))
	*rest -= float64(steps)
	return steps
}

// toggleFullscreen enters or leaves fullscreen. Ebitengine gives the
// window back the size and place it had before. The viewer asks for no
// size of its own: Ebitengine puts the window in the desktop's top left
// corner for a moment, and KWin can cut a size requested then to fit the
// screen there. resizeWatch requests the session size afterwards.
func toggleFullscreen() { ebiten.SetFullscreen(!ebiten.IsFullscreen()) }

// resizeWatch turns changes of a window's size into session resizes,
// sent once the size has held for resizeDebounce.
type resizeWatch struct {
	timer  *time.Timer // sends wanted, or has sent it
	wanted image.Point // the size timer was started for
	sent   image.Point // the last size known to be sent
	last   image.Point // the window's last size in physical pixels
}

// layout takes the window's outside size in logical pixels and the
// display's scale, either of which changes its physical size. The first
// size only records the window, as the session already has its size.
// After that, a new size replaces a pending request for another one. It
// schedules sink.resize unless the session has that size, cur, and no
// earlier request that could still change it.
func (r *resizeWatch) layout(outW, outH, scale float64, curW, curH int, sink inputSink) {
	size := image.Pt(int(math.Round(outW*scale)), int(math.Round(outH*scale)))
	if size == r.last || size.X <= 0 || size.Y <= 0 {
		return
	}
	first := r.last == image.Point{}
	r.last = size
	if first {
		return
	}
	if r.timer != nil && !r.timer.Stop() {
		r.sent = r.wanted
	}
	r.timer = nil
	cur := image.Pt(curW, curH)
	if size == cur && r.answered(cur) {
		return
	}
	r.wanted = size
	r.timer = time.AfterFunc(resizeDebounce, func() { sink.resize(size.X, size.Y) })
}

// answered reports whether a session of size cur has the size last sent,
// which the client may have rounded, or none was sent. Otherwise that
// request failed, was refused or is still on its way.
func (r *resizeWatch) answered(cur image.Point) bool {
	w, h := disp.MonitorSize(int64(r.sent.X), int64(r.sent.Y))
	return r.sent == image.Point{} || r.sent == cur || image.Pt(int(w), int(h)) == cur
}

// clientSink sends input to the session's client. Input that fails, as
// it does while the session is down, is logged at debug level.
type clientSink struct {
	client *rdp.Client
	log    *slog.Logger
}

// key sends a scancode event.
func (s clientSink) key(scancode uint16, pressed, extended bool) {
	s.debug("SendKeyboard failed", s.client.SendKeyboardExtended(scancode, pressed, extended))
}

// pause sends the Pause key's sequence.
func (s clientSink) pause() {
	s.debug("SendPause failed", s.client.SendPause())
}

// lockKeys sends the lock keys' states.
func (s clientSink) lockKeys(keys rdp.LockKeys) {
	s.debug("SendLockKeys failed", s.client.SendLockKeys(keys))
}

// unicode sends a Unicode key event.
func (s clientSink) unicode(unit uint16, pressed bool) {
	s.debug("SendUnicode failed", s.client.SendUnicode(unit, pressed))
}

// mouse sends a pointer event; the client clamps the position.
func (s clientSink) mouse(x, y int, flags uint16) {
	s.debug("SendMouse failed", s.client.SendMouse(x, y, flags))
}

// mouseX sends a back or forward button event; a server that does not
// support them makes it fail.
func (s clientSink) mouseX(x, y int, flags uint16) {
	s.debug("SendMouseX failed", s.client.SendMouseX(x, y, flags))
}

// wheel sends a wheel event.
func (s clientSink) wheel(x, y, steps int, horizontal bool) {
	s.debug("SendMouseWheel failed", s.client.SendMouseWheel(x, y, steps, horizontal))
}

// resize asks the server for a new desktop size.
func (s clientSink) resize(width, height int) {
	s.log.LogAttrs(context.Background(), slog.LevelInfo, "window resized, requesting resize",
		slog.Int("width", width), slog.Int("height", height))
	if err := s.client.Resize(width, height); err != nil {
		s.log.LogAttrs(context.Background(), slog.LevelError, "Resize failed", slog.Any("error", err))
	}
}

// debug logs a failed input event.
func (s clientSink) debug(msg string, err error) {
	if err != nil {
		s.log.LogAttrs(context.Background(), slog.LevelDebug, msg, slog.Any("error", err))
	}
}
