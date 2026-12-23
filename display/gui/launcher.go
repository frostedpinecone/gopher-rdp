//go:build gui

package gui

import (
	"image"
	"log/slog"
	"math"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/inpututil"
)

// formTitleBar is the window title while the form is shown.
const formTitleBar = "Connect - gopher-rdp"

// sessionDelay is how long the form shows a successful connection before
// the session takes over the window. The session receives updates in the
// meantime. It is measured with the clock, so that it lasts as long even
// when the game loop's actual tick rate differs from 60.
const sessionDelay = 2 * time.Second

// Key repeat for held editing keys, in ticks at 60 per second.
const (
	// formRepeatDelay is how long a key is held before it repeats.
	formRepeatDelay = 30
	// formRepeatInterval is the time between repeats.
	formRepeatInterval = 3
)

// ConnectFunc connects with options built from the form and returns the
// connected client. RunForm calls it on a goroutine of its own.
type ConnectFunc func(*rdp.Options) (*rdp.Client, error)

// formKeys maps the keys the form handles, and whether they repeat while
// held.
var formKeys = []struct {
	key    ebiten.Key
	action formKey
	repeat bool
}{
	{ebiten.KeyBackspace, keyBackspace, true},
	{ebiten.KeyDelete, keyDelete, true},
	{ebiten.KeyArrowLeft, keyLeft, true},
	{ebiten.KeyArrowRight, keyRight, true},
	{ebiten.KeyHome, keyHome, false},
	{ebiten.KeyEnd, keyEnd, false},
	{ebiten.KeyTab, keyTab, false},
	{ebiten.KeyEnter, keyEnter, false},
	{ebiten.KeyNumpadEnter, keyEnter, false},
	{ebiten.KeyEscape, keyEscape, false},
}

// connectResult is the outcome of one connection attempt: the client,
// and its session viewer or an error.
type connectResult struct {
	client  *rdp.Client
	session *game
	err     error
}

// launcher is the ebiten.Game of a window that shows the connection form
// until a connection succeeds, and the session after that.
type launcher struct {
	base    *rdp.Options
	form    *connectForm
	connect ConnectFunc
	retries retryOptions
	results chan connectResult
	log     *slog.Logger

	// client and pending are set once a connection succeeds; pending
	// becomes session at showAt.
	client  *rdp.Client
	pending *sessionWindow
	showAt  time.Time
	session *sessionWindow
	// opts are those of the latest attempt.
	opts *rdp.Options
	// target names the computer of the latest attempt, for messages.
	target string

	scale  float64
	size   image.Point
	faces  formFaces
	layout formLayout
	canvas *image.RGBA
	image  *ebiten.Image
	dirty  bool
	cursor ebiten.CursorShapeType
	clicks clickTracker
	err    error
}

// RunForm opens a viewer window with a connection form prefilled from
// opts and waits for the user to submit it. It then calls connect with a
// copy of opts that holds the form's values and the window's size in
// pixels. A failure is shown in the form; a success turns the window into
// the session viewer. width and height are the initial window size in
// pixels, as for Run. RunForm returns when the window closes, with the
// connected client, or nil if the user quit before connecting.
// The options are those of [Run]; the client that the form connected stays
// the caller's to close.
func RunForm(opts *rdp.Options, width, height int, connect ConnectFunc, options ...Option) (*rdp.Client, error) {
	l := &launcher{
		base:    opts,
		form:    newConnectForm(opts),
		connect: connect,
		retries: newRetryOptions(options),
		results: make(chan connectResult, 1),
		log:     slog.New(slog.DiscardHandler),
		dirty:   true,
	}
	if opts.Logger != nil {
		l.log = opts.Logger.With("component", "GUI")
	}
	err := runWindow(l, width, height, opts.NoDPR, formTitleBar)
	if l.session != nil {
		l.session.close()
	}
	return l.client, err
}

// Update handles form input and connection results, or runs the session.
func (l *launcher) Update() error {
	showWindow(l.log)
	if l.session != nil {
		return l.session.Update()
	}
	if l.err != nil {
		return l.err
	}
	if l.pending != nil {
		if !time.Now().Before(l.showAt) {
			l.showSession()
		}
		return nil
	}
	l.receive()
	if l.pending != nil || l.form.busy {
		return nil
	}
	switch l.input() {
	case actionConnect:
		l.submit()
	case actionQuit:
		return ebiten.Termination
	case actionNone:
	}
	l.updateCursor()
	return nil
}

// receive applies the result of a finished connection attempt, if any. A
// success is shown in the form until the session takes over.
func (l *launcher) receive() {
	var r connectResult
	select {
	case r = <-l.results:
	default:
		return
	}
	l.dirty = true
	l.form.busy = false
	l.form.status = ""
	if r.err != nil {
		l.form.err = failureMessage(r.err)
		return
	}
	l.form.clearPassword()
	l.client = r.client
	l.pending = newSessionWindow(r.session, l.opts, l.retries)
	l.showAt = time.Now().Add(sessionDelay)
	l.form.busy = true
	l.form.connected = true
	l.form.status = "Connected to " + l.target + "."
}

// showSession turns the window from the form into the session.
func (l *launcher) showSession() {
	l.session = l.pending
	l.pending = nil
	ebiten.SetWindowTitle("gopher-rdp")
	ebiten.SetCursorShape(ebiten.CursorShapeDefault)
}

// submit starts a connection attempt with the form's values, or shows
// what to correct first.
func (l *launcher) submit() {
	l.dirty = true
	opts, err := l.form.request(l.base, l.size.X, l.size.Y)
	if err != nil {
		l.form.err = display.Sentence(err.Error())
		return
	}
	l.form.err = ""
	l.form.busy = true
	l.target = formatComputer(opts.Host, opts.Port)
	l.opts = opts
	l.form.status = "Connecting to " + l.target + "…"
	go func() {
		var r connectResult
		r.client, r.err = l.connect(opts)
		if r.err == nil {
			// Register the viewer's callbacks at once, as Run does, so that
			// no update that arrives before the next tick is lost.
			r.session = newGame(r.client, opts, int(opts.Width), int(opts.Height))
		}
		l.results <- r
	}()
}

// input applies this tick's keyboard and mouse input to the form and
// returns the first action it asks for.
func (l *launcher) input() formAction {
	f := l.form
	action := actionNone
	note := func(a formAction) {
		l.dirty = true
		if action == actionNone {
			action = a
		}
	}
	if chars := ebiten.AppendInputChars(nil); len(chars) > 0 {
		note(f.typeRunes(chars))
	}
	l.shortcuts(note)
	l.pressKeys(note)
	l.mouse(note)
	return action
}

// shortcuts handles Ctrl+A, which selects the focused field's text, and
// Ctrl+V, which pastes into it.
func (l *launcher) shortcuts(note func(formAction)) {
	if !ebiten.IsKeyPressed(ebiten.KeyControl) {
		return
	}
	if inpututil.IsKeyJustPressed(ebiten.KeyA) {
		note(l.form.press(keySelectAll))
	}
	if inpututil.IsKeyJustPressed(ebiten.KeyV) {
		if text, err := display.ReadClipboard(); err == nil {
			l.form.paste(text)
			note(actionNone)
		}
	}
}

// mouse handles a left click: on a field it places the cursor where the
// click lands, or selects the field's text on a double click; on a
// button it activates the button.
func (l *launcher) mouse(note func(formAction)) {
	if !inpututil.IsMouseButtonJustPressed(ebiten.MouseButtonLeft) {
		return
	}
	x, y := ebiten.CursorPosition()
	id, ok := l.layout.hit(image.Pt(x, y))
	if !ok {
		return
	}
	at := 0
	if id < focusConnect {
		at = runeIndexAt(l.form, id, &l.layout, l.faces.text, x)
	}
	note(l.form.click(id, at))
	if l.clicks.click(id, image.Pt(x, y), ebiten.Tick(), l.layout.px(doubleClickSlop)) &&
		id < focusConnect {
		l.form.press(keySelectAll)
	}
}

// pressKeys applies the editing and navigation keys that fire this tick
// and passes each resulting action to note.
func (l *launcher) pressKeys(note func(formAction)) {
	for _, k := range formKeys {
		if !keyFires(k.key, k.repeat) {
			continue
		}
		key := k.action
		if ebiten.IsKeyPressed(ebiten.KeyShift) {
			key = shifted(key)
		}
		note(l.form.press(key))
	}
}

// keyFires reports whether key was pressed this tick, or repeats on this
// tick while held.
func keyFires(key ebiten.Key, repeat bool) bool {
	// A key also released in this tick has a press but no duration.
	if inpututil.IsKeyJustPressed(key) {
		return true
	}
	d := inpututil.KeyPressDuration(key)
	return repeat && d > formRepeatDelay && (d-formRepeatDelay)%formRepeatInterval == 0
}

// updateCursor shows a text cursor over fields and a pointer over
// buttons.
func (l *launcher) updateCursor() {
	shape := ebiten.CursorShapeDefault
	if id, ok := l.layout.hit(image.Pt(ebiten.CursorPosition())); ok {
		shape = ebiten.CursorShapePointer
		if id < focusConnect {
			shape = ebiten.CursorShapeText
		}
	}
	if shape != l.cursor {
		ebiten.SetCursorShape(shape)
		l.cursor = shape
	}
}

// Draw draws the form, or the session once connected.
func (l *launcher) Draw(screen *ebiten.Image) {
	if l.session != nil {
		l.session.Draw(screen)
		return
	}
	if l.size.X <= 0 || l.size.Y <= 0 {
		return
	}
	if l.dirty || l.image == nil {
		if err := l.render(); err != nil {
			l.err = err
			return
		}
	}
	screen.DrawImage(l.image, nil)
}

// render redraws the form into its canvas and uploads it.
func (l *launcher) render() error {
	if l.faces.text == nil {
		faces, err := newFormFaces(l.scale)
		if err != nil {
			return err
		}
		l.faces = faces
	}
	if l.canvas == nil || l.canvas.Bounds().Size() != l.size {
		l.canvas = image.NewRGBA(image.Rectangle{Max: l.size})
		if l.image != nil {
			l.image.Deallocate()
		}
		l.image = ebiten.NewImage(l.size.X, l.size.Y)
	}
	l.layout = layoutForm(l.form, l.faces, l.size, l.scale)
	renderForm(l.canvas, l.form, &l.layout, l.faces)
	l.image.WritePixels(l.canvas.Pix)
	l.dirty = false
	return nil
}

// DrawFinalScreen draws the form unscaled, or lets the session draw.
func (l *launcher) DrawFinalScreen(screen ebiten.FinalScreen, offscreen *ebiten.Image, geoM ebiten.GeoM) {
	if l.session != nil {
		l.session.DrawFinalScreen(screen, offscreen, geoM)
		return
	}
	op := &ebiten.DrawImageOptions{}
	op.GeoM = geoM
	screen.DrawImage(offscreen, op)
}

// Layout implements ebiten.Game; LayoutF does the work.
func (l *launcher) Layout(outsideWidth, outsideHeight int) (int, int) {
	w, h := l.LayoutF(float64(outsideWidth), float64(outsideHeight))
	return int(w), int(h)
}

// LayoutF draws the form in window pixels, so that its text is sharp
// and a connection can ask for the window's size. Once connected, the
// session decides.
func (l *launcher) LayoutF(outsideWidth, outsideHeight float64) (float64, float64) {
	if l.session != nil {
		return l.session.LayoutF(outsideWidth, outsideHeight)
	}
	scale := ebiten.Monitor().DeviceScaleFactor()
	if l.base.NoDPR {
		scale = 1
	}
	size := image.Pt(int(math.Round(outsideWidth*scale)), int(math.Round(outsideHeight*scale)))
	if scale != l.scale {
		l.scale = scale
		l.faces = formFaces{}
		l.dirty = true
	}
	if size != l.size {
		l.size = size
		l.dirty = true
	}
	return float64(size.X), float64(size.Y)
}
