//go:build gui

package gui

import (
	"fmt"
	"image"
	"image/color"
	"math"
	"strconv"
	"sync"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/inpututil"
	"github.com/hajimehoshi/ebiten/v2/vector"
	"golang.org/x/image/font"
)

// Timing of the dialog over a session window.
const (
	// dialogDelay is how long a reconnect that has reported no attempt,
	// such as one that resizes the desktop, runs before the window shows
	// the dialog.
	dialogDelay = time.Second
	// dialogKeyGrace is how long the dialog about an ended session
	// ignores keys after it appears, so that a key typed for the
	// session does not dismiss it unread.
	dialogKeyGrace = 500 * time.Millisecond
)

// dialogWidth is the dialog's preferred width in pixels at scale 1.
const dialogWidth = 420

// dialogDim darkens the session's last frame behind the dialog.
var dialogDim = color.NRGBA{0, 0, 0, 0xa0}

// dialogKind says which dialog, if any, a session window shows.
type dialogKind int

// Dialog kinds.
const (
	// dialogNone shows the session.
	dialogNone dialogKind = iota
	// dialogReconnecting shows the progress of an automatic reconnect.
	dialogReconnecting
	// dialogConnecting shows that Retry is connecting.
	dialogConnecting
	// dialogEnded says why the session ended, or that Retry could not
	// connect.
	dialogEnded
)

// dialogAction is what a dialog asks its window to do.
type dialogAction int

// Dialog actions.
const (
	// dialogActionNone needs no response.
	dialogActionNone dialogAction = iota
	// dialogActionCancel stops the automatic reconnect or Retry.
	dialogActionCancel
	// dialogActionRetry connects again.
	dialogActionRetry
	// dialogActionClose closes the viewer.
	dialogActionClose
)

// dialogButton is a dialog's button: its label and its action.
type dialogButton struct {
	label  string
	action dialogAction
}

// Buttons of each dialog from left to right, which is their focus order.
var (
	// connectingButtons stop a reconnect or Retry.
	connectingButtons = []dialogButton{{"Cancel", dialogActionCancel}}
	// endedButtons close the viewer after the session ended. The last
	// one is the default button.
	endedButtons = []dialogButton{{"OK", dialogActionClose}}
	// retryButtons are endedButtons when connecting again can help.
	retryButtons = []dialogButton{{"Retry", dialogActionRetry}, {"OK", dialogActionClose}}
)

// dialogKeys maps the keys the dialog handles. Space activates the
// focused button, as Enter does.
var dialogKeys = []struct {
	key    ebiten.Key
	action formKey
}{
	{ebiten.KeyTab, keyTab},
	{ebiten.KeyEnter, keyEnter},
	{ebiten.KeyNumpadEnter, keyEnter},
	{ebiten.KeySpace, keyEnter},
	{ebiten.KeyEscape, keyEscape},
}

// sessionDialog is the state of the dialog over a session window. The
// client's callbacks change it on their goroutines and the game loop
// reads it, so mu guards every field.
type sessionDialog struct {
	mu   sync.Mutex
	kind dialogKind
	// since is when the reconnect began.
	since time.Time
	// attempt is the last attempt the reconnect reported; its Number is
	// 0 before the first.
	attempt rdp.ReconnectAttempt
	// dialAt is when that attempt dials.
	dialAt time.Time
	// cause is why the session ended or Retry could not connect, and
	// ending says it. A window that only hears of the end has no cause.
	cause  error
	ending display.Ending
	// retries is whether the viewer can connect again.
	retries bool
	// keysAt is when the dialog starts to take keys.
	keysAt time.Time
	// focus is the index of the focused button, when focused is set.
	focus   int
	focused bool
	// pressed is the index of the button a left press began on, while
	// pressing is set.
	pressed  int
	pressing bool
}

// active reports whether the window shows a dialog instead of the
// session: during a reconnect and after the session ended.
func (d *sessionDialog) active() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.kind != dialogNone
}

// state returns the dialog's kind and, after the session ended, why.
func (d *sessionDialog) state() (dialogKind, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.kind, d.cause
}

// reconnecting starts the dialog of a reconnect that began at now,
// unless the session already ended.
func (d *sessionDialog) reconnecting(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.over() {
		return
	}
	d.start(now)
}

// start shows the dialog of a reconnect that began at now. mu is held.
func (d *sessionDialog) start(now time.Time) {
	d.kind, d.since = dialogReconnecting, now
	d.attempt, d.dialAt = rdp.ReconnectAttempt{}, time.Time{}
	d.focused, d.pressing = false, false
}

// attempted records an attempt the reconnect reported at now. In a
// window that missed the start of the reconnect it starts the dialog.
func (d *sessionDialog) attempted(a rdp.ReconnectAttempt, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch d.kind {
	case dialogEnded, dialogConnecting:
		return
	case dialogNone:
		d.kind, d.since = dialogReconnecting, now
		d.focused, d.pressing = false, false
	case dialogReconnecting:
	}
	d.attempt, d.dialAt = a, now.Add(a.Delay)
}

// reconnected closes the dialog of a reconnect and reports whether the
// window shows the session again, which it does not once the session
// ended.
func (d *sessionDialog) reconnected() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.over() {
		return false
	}
	d.kind = dialogNone
	return true
}

// over reports whether the session ended, so that its client has nothing
// more to say. mu is held.
func (d *sessionDialog) over() bool {
	return d.kind == dialogEnded || d.kind == dialogConnecting
}

// ended shows why the session ended, which the window learnt at now.
// The first cause stays.
func (d *sessionDialog) ended(cause error, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.over() {
		return
	}
	d.cause = cause
	d.show(display.SessionEnding(cause), now)
}

// show shows the dialog about an ended session, with the default button
// focused. mu is held.
func (d *sessionDialog) show(e display.Ending, now time.Time) {
	d.kind, d.ending, d.keysAt = dialogEnded, e, now.Add(dialogKeyGrace)
	d.focus, d.focused, d.pressing = len(d.buttons())-1, true, false
}

// allowRetry adds Retry to the dialog about an ended session when
// connecting again can help.
func (d *sessionDialog) allowRetry() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.retries = true
	if d.kind == dialogEnded {
		d.focus = len(d.buttons()) - 1
	}
}

// connecting shows that Retry is connecting. No button has the focus, as
// during a reconnect.
func (d *sessionDialog) connecting() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.connect()
}

// connect shows that Retry is connecting. mu is held.
func (d *sessionDialog) connect() {
	d.kind, d.focused, d.pressing = dialogConnecting, false, false
	d.keysAt = time.Time{}
}

// connectFailed shows why Retry could not connect, and offers it again if
// again is set and that can help.
func (d *sessionDialog) connectFailed(err error, again bool, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	e := display.ConnectEnding(err)
	e.Retry = e.Retry && again
	d.cause = err
	d.show(e, now)
}

// buttons returns the buttons of the current dialog. mu is held.
func (d *sessionDialog) buttons() []dialogButton {
	switch d.kind {
	case dialogReconnecting, dialogConnecting:
		return connectingButtons
	case dialogEnded:
		if d.retries && d.ending.Retry {
			return retryButtons
		}
		return endedButtons
	case dialogNone:
	}
	return nil
}

// press applies a key at now: Tab and Shift+Tab move the focus between
// the buttons, Enter activates the focused one, and Escape closes the
// dialog about an ended session. The dialog of a reconnect or Retry
// starts with no button focused, so that keys typed for the session
// cannot cancel it.
func (d *sessionDialog) press(k formKey, now time.Time) dialogAction {
	d.mu.Lock()
	defer d.mu.Unlock()
	buttons := d.buttons()
	if len(buttons) == 0 || now.Before(d.keysAt) {
		return dialogActionNone
	}
	switch k {
	case keyTab:
		d.moveFocus(1, len(buttons))
	case keyBackTab:
		d.moveFocus(len(buttons)-1, len(buttons))
	case keyEnter:
		if d.focused {
			return buttons[d.focus].action
		}
	case keyEscape:
		if d.kind == dialogEnded {
			return dialogActionClose
		}
	default:
	}
	return dialogActionNone
}

// moveFocus moves the focus step buttons forward among n, wrapping
// around. With no button focused it focuses the first one, or the last
// one when moving back. mu is held.
func (d *sessionDialog) moveFocus(step, n int) {
	if !d.focused {
		d.focus, d.focused = 0, true
		if step != 1 {
			d.focus = n - 1
		}
		return
	}
	d.focus = (d.focus + step) % n
}

// mouseDown records a left press on button i, or away from the buttons
// when ok is false.
func (d *sessionDialog) mouseDown(i int, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pressed, d.pressing = i, ok && i < len(d.buttons())
}

// mouseUp ends a left press with the release on button i, or away from
// the buttons when ok is false. It returns the button's action when the
// press began on the same button.
func (d *sessionDialog) mouseUp(i int, ok bool) dialogAction {
	d.mu.Lock()
	defer d.mu.Unlock()
	same := d.pressing && ok && d.pressed == i
	d.pressing = false
	if buttons := d.buttons(); same && i < len(buttons) {
		return buttons[i].action
	}
	return dialogActionNone
}

// dialogContent is what the dialog shows: a title, paragraphs, a muted
// detail, the buttons, the focused and the pressed button (-1 for
// none), whether the last button is the default one, and the colour of
// the mark along the left edge.
type dialogContent struct {
	title      string
	body       []string
	verbatim   []string // file names and destinations must never be shortened
	detail     string
	buttons    []string
	focus      int
	pressed    int
	hasDefault bool
	mark       color.Color
}

// content returns what the dialog shows at now, and false while the
// window shows no dialog.
func (d *sessionDialog) content(now time.Time) (dialogContent, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var c dialogContent
	switch d.kind {
	case dialogNone:
		return c, false
	case dialogReconnecting:
		if d.attempt.Number == 0 && now.Sub(d.since) < dialogDelay {
			return c, false
		}
		c = reconnectingContent(d.attempt, d.dialAt, now)
	case dialogConnecting:
		c = dialogContent{title: "Connecting", body: []string{"Connecting to the remote computer…"}, mark: formAccent}
	case dialogEnded:
		c = endedContent(d.ending)
		c.hasDefault = true
	}
	for _, b := range d.buttons() {
		c.buttons = append(c.buttons, b.label)
	}
	c.focus, c.pressed = -1, -1
	if d.focused {
		c.focus = d.focus
	}
	if d.pressing {
		c.pressed = d.pressed
	}
	return c, true
}

// reconnectingContent describes a reconnect at now, whose last reported
// attempt a dials at dialAt.
func reconnectingContent(a rdp.ReconnectAttempt, dialAt, now time.Time) dialogContent {
	c := dialogContent{title: "Reconnecting", mark: formAccent}
	if a.Number == 0 {
		c.body = []string{"Restoring the connection to the remote computer…"}
		return c
	}
	of := ""
	if a.Limit > 0 {
		of = fmt.Sprintf(" of %d", a.Limit)
	}
	progress := fmt.Sprintf("Connecting again (attempt %d%s)…", a.Number, of)
	if left := dialAt.Sub(now); left > 0 {
		progress = fmt.Sprintf("Trying again in %s (attempt %d%s).", seconds(left), a.Number, of)
	}
	c.body = []string{"The connection to the remote computer was lost.", progress}
	if a.Err != nil {
		c.detail = display.Sentence(a.Err.Error())
	}
	return c
}

// seconds writes d rounded up to whole seconds, such as "1 second".
func seconds(d time.Duration) string {
	n := int(math.Ceil(d.Seconds()))
	if n == 1 {
		return "1 second"
	}
	return strconv.Itoa(n) + " seconds"
}

// endedContent says why the session ended or could not be opened, marked as
// an error unless the user ended it.
func endedContent(e display.Ending) dialogContent {
	c := dialogContent{title: e.Title, body: []string{e.Reason}, detail: e.Detail, mark: formError}
	if e.ByUser {
		c.mark = formBorder
	}
	return c
}

// dialogLine is a line of the dialog's text, with its baseline relative
// to the panel's corner.
type dialogLine struct {
	text  string
	at    image.Point
	face  font.Face
	color color.Color
}

// dialogLayout holds where the dialog's parts go. panel is in window
// pixels; lines and buttons are relative to the panel's corner.
type dialogLayout struct {
	scale   float64
	panel   image.Rectangle
	lines   []dialogLine
	buttons []image.Rectangle
}

// px converts a length at scale 1 to window pixels.
func (l *dialogLayout) px(n float64) int {
	return int(math.Round(n * l.scale))
}

// layoutDialog places the dialog in the middle of a window of the given
// size, in pixels at the given scale.
func layoutDialog(c *dialogContent, faces formFaces, size image.Point, scale float64) dialogLayout {
	l := dialogLayout{scale: scale}
	pad := l.px(20)
	// In a very small window the panel keeps a usable width and is clipped.
	width := max(min(l.px(dialogWidth), size.X-2*l.px(8)), min(l.px(260), size.X))
	inner := width - 2*pad
	top := pad
	add := func(s string, face font.Face, col color.Color) {
		l.lines = append(l.lines, dialogLine{s, image.Pt(pad, top+ascent(face)), face, col})
		top += lineHeight(face)
	}
	add(c.title, faces.title, formText)
	top += l.px(10)
	for i, p := range c.body {
		if i > 0 {
			top += l.px(4)
		}
		for _, line := range wrapText(p, faces.text, inner) {
			add(line, faces.text, formText)
		}
	}
	for _, row := range c.verbatim {
		top += l.px(4)
		fits := func(s string) bool { return font.MeasureString(faces.text, s).Round() <= inner }
		for row != "" && !fits(row) {
			part := fitPrefix(row, fits)
			add(part, faces.text, formText)
			row = row[len(part):]
		}
		add(row, faces.text, formText)
	}
	if c.detail != "" {
		top += l.px(8)
		for _, line := range wrapText(c.detail, faces.text, inner) {
			add(line, faces.text, formMuted)
		}
	}
	top += l.px(18)
	buttonH := lineHeight(faces.text) + l.px(12)
	l.buttons = l.placeButtons(c.buttons, faces.text, image.Rect(pad, top, pad+inner, top+buttonH))
	height := top + buttonH + pad
	off := image.Pt(max((size.X-width)/2, 0), max((size.Y-height)/2, 0))
	l.panel = image.Rect(0, 0, width, height).Add(off)
	return l
}

// placeButtons lines the buttons up in a row at the right of the given
// row, in order from left to right.
func (l *dialogLayout) placeButtons(labels []string, face font.Face, row image.Rectangle) []image.Rectangle {
	rects := make([]image.Rectangle, len(labels))
	right := row.Max.X
	for i := len(labels) - 1; i >= 0; i-- {
		w := max(font.MeasureString(face, labels[i]).Round()+l.px(32), l.px(88))
		rects[i] = image.Rect(right-w, row.Min.Y, right, row.Max.Y)
		right -= w + l.px(10)
	}
	return rects
}

// hit returns the index of the button at window position p, if any.
func (l *dialogLayout) hit(p image.Point) (int, bool) {
	p = p.Sub(l.panel.Min)
	for i, r := range l.buttons {
		if p.In(r) {
			return i, true
		}
	}
	return 0, false
}

// renderDialog draws the dialog into dst, an image the size of the
// panel. The default button has an accent outline, the focused button a
// thicker one, and the pressed button a darker background.
func renderDialog(dst *image.RGBA, c *dialogContent, l *dialogLayout, face font.Face) {
	b := dst.Bounds()
	fill(dst, b, formPanel)
	outline(dst, b, 1, formBorder)
	fill(dst, image.Rect(b.Min.X, b.Min.Y, b.Min.X+l.px(4), b.Max.Y), c.mark)
	for _, line := range l.lines {
		drawText(dst, line.face, line.text, line.at, line.color)
	}
	for i, r := range l.buttons {
		look := buttonLook{bg: formPanel, edge: formBorder, width: 1, text: formText}
		if i == len(l.buttons)-1 && c.hasDefault {
			look.edge = formAccent
		}
		if i == c.focus {
			look.edge, look.width = formAccent, l.px(2)
		}
		if i == c.pressed {
			look.bg = formField
		}
		paintButton(dst, r, c.buttons[i], face, look)
	}
}

// dialogView draws the dialog on the game loop, keeping the image it
// drew until what the dialog shows changes, and the pointer shape it
// set.
type dialogView struct {
	faces  formFaces
	scale  float64 // the scale faces were made for
	key    string  // what image shows
	image  *ebiten.Image
	layout dialogLayout
	cursor ebiten.CursorShapeType
	err    error
}

// update applies this tick's keys and clicks to the dialog d, once the
// window shows it, and returns what it asks for.
func (v *dialogView) update(d *sessionDialog, now time.Time) (dialogAction, error) {
	if v.err != nil {
		return dialogActionNone, v.err
	}
	if _, shown := d.content(now); !shown {
		return dialogActionNone, nil
	}
	action := dialogActionNone
	note := func(a dialogAction) {
		if action == dialogActionNone {
			action = a
		}
	}
	for _, k := range dialogKeys {
		if !inpututil.IsKeyJustPressed(k.key) {
			continue
		}
		key := k.action
		if shiftPressed() {
			key = shifted(key)
		}
		note(d.press(key, now))
	}
	i, onButton := v.layout.hit(image.Pt(ebiten.CursorPosition()))
	if inpututil.IsMouseButtonJustPressed(ebiten.MouseButtonLeft) {
		d.mouseDown(i, onButton)
	}
	if inpututil.IsMouseButtonJustReleased(ebiten.MouseButtonLeft) {
		note(d.mouseUp(i, onButton))
	}
	shape := ebiten.CursorShapeDefault
	if onButton {
		shape = ebiten.CursorShapePointer
	}
	v.setCursor(shape)
	return action, nil
}

// cover dims the session's last frame on screen. If here is set it draws
// the dialog d over it at the given scale, once the window shows it.
func (v *dialogView) cover(screen *ebiten.Image, d *sessionDialog, scale float64, here bool, now time.Time) {
	// The session's pointer may have hidden the system one.
	ebiten.SetCursorMode(ebiten.CursorModeVisible)
	b := screen.Bounds()
	vector.FillRect(screen, 0, 0, float32(b.Dx()), float32(b.Dy()), dialogDim, false)
	if c, shown := d.content(now); shown && here {
		v.draw(screen, &c, scale)
	}
}

// draw draws c over screen at the given scale and keeps its layout for
// the next tick's input.
func (v *dialogView) draw(screen *ebiten.Image, c *dialogContent, scale float64) {
	if v.err != nil {
		return
	}
	size := screen.Bounds().Size()
	if key := fmt.Sprintf("%v|%v|%v", *c, size, scale); key != v.key {
		if err := v.render(c, size, scale); err != nil {
			v.err = err
			return
		}
		v.key = key
	}
	op := &ebiten.DrawImageOptions{}
	op.GeoM.Translate(float64(v.layout.panel.Min.X), float64(v.layout.panel.Min.Y))
	screen.DrawImage(v.image, op)
}

// render lays the dialog out for a window of the given size and draws
// it into a new image.
func (v *dialogView) render(c *dialogContent, size image.Point, scale float64) error {
	if v.faces.text == nil || v.scale != scale {
		faces, err := newFormFaces(scale)
		if err != nil {
			return err
		}
		v.faces, v.scale = faces, scale
	}
	v.layout = layoutDialog(c, v.faces, size, scale)
	if len(c.verbatim) > 0 && !v.layout.panel.In(image.Rectangle{Max: size}) {
		// An approval dialog must show the entire selection before it
		// offers any buttons. Cache the hint until the window changes.
		c = &dialogContent{title: "Enlarge the window", mark: formAccent, focus: -1, pressed: -1,
			body: []string{"Make room for all file names or press Escape to cancel."}}
		v.layout = layoutDialog(c, v.faces, size, scale)
	}
	canvas := image.NewRGBA(image.Rectangle{Max: v.layout.panel.Size()})
	renderDialog(canvas, c, &v.layout, v.faces.text)
	if v.image != nil {
		v.image.Deallocate()
	}
	v.image = ebiten.NewImageFromImage(canvas)
	return nil
}

// setCursor shows the given pointer shape, telling Ebitengine only when
// it changes.
func (v *dialogView) setCursor(shape ebiten.CursorShapeType) {
	if shape != v.cursor {
		ebiten.SetCursorShape(shape)
		v.cursor = shape
	}
}
