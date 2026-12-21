//go:build gui

package gui

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"math"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// Form colours, from KDE's Breeze Dark palette.
var (
	// formBackground fills the window around the panel.
	formBackground = color.RGBA{0x20, 0x23, 0x26, 0xff}
	// formPanel fills the panel behind the controls.
	formPanel = color.RGBA{0x29, 0x2c, 0x30, 0xff}
	// formField fills the text fields.
	formField = color.RGBA{0x14, 0x16, 0x18, 0xff}
	// formBorder outlines the panel and unfocused controls.
	formBorder = color.RGBA{0x4d, 0x51, 0x56, 0xff}
	// formText is the colour of labels, values and buttons.
	formText = color.RGBA{0xfc, 0xfc, 0xfc, 0xff}
	// formMuted is the colour of hints.
	formMuted = color.RGBA{0xa1, 0xa9, 0xb1, 0xff}
	// formAccent outlines the focused control and the default button,
	// and marks a status message.
	formAccent = color.RGBA{0x3d, 0xae, 0xe9, 0xff}
	// formError marks an error message.
	formError = color.RGBA{0xda, 0x44, 0x53, 0xff}
	// formSuccess marks the message about a successful connection.
	formSuccess = color.RGBA{0x27, 0xae, 0x60, 0xff}
	// formSelection is the background of selected text. It is darker than
	// the accent so that white text on it stays readable.
	formSelection = color.RGBA{0x1d, 0x54, 0x6e, 0xff}
)

// Form text.
const (
	// formTitle heads the panel.
	formTitle = "Connect to a remote desktop"
	// formHint explains an empty password under the password field.
	formHint = "Leave the password empty to sign in on the remote screen, " +
		"if the server allows it."
	// maxMessageLines limits how many lines a message may take. The
	// longest connection error the client reports takes three.
	maxMessageLines = 3
)

// buttonLabels are the button captions in focus order.
var buttonLabels = [2]string{"Connect", "Quit"}

// goRegular parses the embedded Go Regular font once.
var goRegular = sync.OnceValues(func() (*opentype.Font, error) {
	return opentype.Parse(goregular.TTF)
})

// formFaces holds the font faces for one display scale.
type formFaces struct {
	text  font.Face
	title font.Face
}

// newFormFaces returns Go Regular faces at 10 and 13 points for a display
// scale, where 1 means 96 dots per inch.
func newFormFaces(scale float64) (formFaces, error) {
	f, err := goRegular()
	if err != nil {
		return formFaces{}, fmt.Errorf("parse Go Regular: %w", err)
	}
	text, err := opentype.NewFace(f, &opentype.FaceOptions{
		Size: 10, DPI: 96 * scale, Hinting: font.HintingFull})
	if err != nil {
		return formFaces{}, fmt.Errorf("text face: %w", err)
	}
	title, err := opentype.NewFace(f, &opentype.FaceOptions{
		Size: 13, DPI: 96 * scale, Hinting: font.HintingFull})
	if err != nil {
		return formFaces{}, fmt.Errorf("title face: %w", err)
	}
	return formFaces{text: text, title: title}, nil
}

// formLayout holds the positions of the form's parts, in window pixels.
// Text positions are baselines.
type formLayout struct {
	scale   float64
	panel   image.Rectangle
	title   image.Point
	labels  [fieldCount]image.Point
	fields  [fieldCount]image.Rectangle
	hint    []string
	hintAt  image.Point
	message []string
	msgBox  image.Rectangle
	buttons [2]image.Rectangle
}

// px converts a length at scale 1 to window pixels.
func (l *formLayout) px(n float64) int {
	return int(math.Round(n * l.scale))
}

// layoutForm places the form's panel in the middle of a window of the
// given size.
func layoutForm(f *connectForm, faces formFaces, size image.Point, scale float64) formLayout {
	l := formLayout{scale: scale}
	pad, gap := l.px(20), l.px(10)
	// In a very small window the panel keeps a usable width and is clipped.
	width := max(min(l.px(460), size.X-2*l.px(8)), l.px(320))
	lineH := lineHeight(faces.text)
	fieldH := lineH + l.px(12)
	labelW := l.px(100)
	inner := width - 2*pad

	l.hint = wrapText(formHint, faces.text, inner-labelW)
	l.message = wrapText(formMessage(f), faces.text, width-l.px(28))

	// Lay out at the origin, then move the whole panel into place.
	y := pad + ascent(faces.title)
	l.title = image.Pt(pad, y)
	y += descent(faces.title) + l.px(18)
	for i := range fieldCount {
		box := image.Rect(pad+labelW, y, pad+inner, y+fieldH)
		l.fields[i] = box
		l.labels[i] = image.Pt(pad, box.Min.Y+(fieldH-lineH)/2+ascent(faces.text))
		y = box.Max.Y + gap
		if formFocus(i) == focusPassword {
			// The hint about an empty password goes right under its field.
			l.hintAt = image.Pt(pad+labelW, box.Max.Y+l.px(6)+ascent(faces.text))
			y += l.px(6) + len(l.hint)*lineH
		}
	}
	y += l.px(18)
	right := pad + inner
	for i := len(buttonLabels) - 1; i >= 0; i-- {
		w := max(font.MeasureString(faces.text, buttonLabels[i]).Round()+l.px(32), l.px(88))
		l.buttons[i] = image.Rect(right-w, y, right, y+fieldH)
		right -= w + gap
	}
	height := y + fieldH + pad

	off := image.Pt(max((size.X-width)/2, 0), max((size.Y-height)/2, 0))
	l.panel = image.Rect(0, 0, width, height).Add(off)
	l.title = l.title.Add(off)
	l.hintAt = l.hintAt.Add(off)
	// A message floats in a box of its own under the panel, so that it
	// moves nothing when it appears.
	if len(l.message) > 0 {
		top := l.panel.Max.Y + l.px(12)
		l.msgBox = image.Rect(l.panel.Min.X, top, l.panel.Max.X,
			top+len(l.message)*lineH+l.px(16))
	}
	for i := range fieldCount {
		l.fields[i] = l.fields[i].Add(off)
		l.labels[i] = l.labels[i].Add(off)
	}
	for i := range l.buttons {
		l.buttons[i] = l.buttons[i].Add(off)
	}
	return l
}

// hit returns the control at p, if any.
func (l *formLayout) hit(p image.Point) (formFocus, bool) {
	for i, r := range l.fields {
		if p.In(r) {
			return formFocus(i), true
		}
	}
	for i, r := range l.buttons {
		if p.In(r) {
			return focusConnect + formFocus(i), true
		}
	}
	return 0, false
}

// formMessage returns the error, or the status of a connection in
// progress, to show under the fields.
func formMessage(f *connectForm) string {
	if f.err != "" {
		return f.err
	}
	return f.status
}

// renderForm draws the form into dst using the given layout.
func renderForm(dst *image.RGBA, f *connectForm, l *formLayout, faces formFaces) {
	fill(dst, dst.Bounds(), formBackground)
	fill(dst, l.panel, formPanel)
	outline(dst, l.panel, 1, formBorder)
	drawText(dst, faces.title, formTitle, l.title, formText)

	for i := range fieldCount {
		drawField(dst, f, formFocus(i), l, faces.text)
	}
	for i, line := range l.hint {
		at := l.hintAt.Add(image.Pt(0, i*lineHeight(faces.text)))
		drawText(dst, faces.text, line, at, formMuted)
	}
	if len(l.message) > 0 {
		mark := formAccent
		switch {
		case f.err != "":
			mark = formError
		case f.connected:
			mark = formSuccess
		}
		fill(dst, l.msgBox, formPanel)
		outline(dst, l.msgBox, 1, formBorder)
		fill(dst, image.Rect(l.msgBox.Min.X, l.msgBox.Min.Y,
			l.msgBox.Min.X+l.px(4), l.msgBox.Max.Y), mark)
		at := image.Pt(l.msgBox.Min.X+l.px(14), l.msgBox.Min.Y+l.px(8)+ascent(faces.text))
		for _, line := range l.message {
			drawText(dst, faces.text, line, at, formText)
			at.Y += lineHeight(faces.text)
		}
	}
	for i, label := range buttonLabels {
		drawButton(dst, f, focusConnect+formFocus(i), label, l, faces.text)
	}
}

// drawField draws one labelled text field, scrolled so that its cursor
// stays visible, with the selection and cursor when the field has the
// focus.
func drawField(dst *image.RGBA, f *connectForm, id formFocus, l *formLayout, face font.Face) {
	t := &f.fields[id]
	box := l.fields[id]
	labelColor := formText
	if f.busy {
		labelColor = formMuted
	}
	drawText(dst, face, t.label, l.labels[id], labelColor)
	fill(dst, box, formField)
	focused := f.focus == id && !f.busy
	if focused {
		outline(dst, box, l.px(2), formAccent)
	} else {
		outline(dst, box, 1, formBorder)
	}

	clip, ok := dst.SubImage(box.Inset(l.px(6))).(*image.RGBA)
	if !ok {
		return
	}
	shown := []rune(t.display())
	x := textOrigin(t, box, l, face)
	advance := func(n int) int {
		return font.MeasureString(face, string(shown[:n])).Round()
	}
	baseline := box.Min.Y + (box.Dy()-lineHeight(face))/2 + ascent(face)
	top := baseline - ascent(face)
	if lo, hi := t.selection(); focused && lo < hi {
		fill(clip, image.Rect(x+advance(lo), top, x+advance(hi), top+lineHeight(face)),
			formSelection)
	}
	drawText(clip, face, string(shown), image.Pt(x, baseline), formText)
	if focused {
		caretX := x + advance(t.cursor)
		fill(clip, image.Rect(caretX, top, caretX+max(l.px(1), 1),
			top+lineHeight(face)), formText)
	}
}

// textOrigin returns the x position at which a field's text starts,
// scrolled left as far as needed to keep the cursor inside the field.
func textOrigin(t *textField, box image.Rectangle, l *formLayout, face font.Face) int {
	inset := l.px(6)
	caretX := font.MeasureString(face, string([]rune(t.display())[:t.cursor])).Round()
	scroll := max(caretX-(box.Dx()-2*inset-l.px(2)), 0)
	return box.Min.X + inset - scroll
}

// runeIndexAt returns the cursor position in field id nearest to window
// x position x, as the field is currently drawn.
func runeIndexAt(f *connectForm, id formFocus, l *formLayout, face font.Face, x int) int {
	t := &f.fields[id]
	origin := textOrigin(t, l.fields[id], l, face)
	shown := []rune(t.display())
	best, bestDist := 0, abs(x-origin)
	for i := 1; i <= len(shown); i++ {
		edge := origin + font.MeasureString(face, string(shown[:i])).Round()
		if d := abs(x - edge); d < bestDist {
			best, bestDist = i, d
		}
	}
	return best
}

// abs returns the absolute value of n.
func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// drawButton draws a button. Connect, the default button, has an accent
// outline; the focused button has a thicker one.
func drawButton(dst *image.RGBA, f *connectForm, id formFocus, label string, l *formLayout, face font.Face) {
	look := buttonLook{bg: formPanel, edge: formBorder, width: 1, text: formText}
	switch {
	case f.focus == id && !f.busy:
		look.edge, look.width = formAccent, l.px(2)
	case id == focusConnect:
		look.edge = formAccent
	default:
	}
	if f.busy {
		look.text = formMuted
	}
	paintButton(dst, l.buttons[id-focusConnect], label, face, look)
}

// buttonLook says how to draw a button: its background, the colour and
// width of its outline, and the colour of its label.
type buttonLook struct {
	bg, edge, text color.Color
	width          int
}

// paintButton draws a button in r as look says, with its label centred.
func paintButton(dst *image.RGBA, r image.Rectangle, label string, face font.Face, look buttonLook) {
	fill(dst, r, look.bg)
	outline(dst, r, look.width, look.edge)
	w := font.MeasureString(face, label).Round()
	at := image.Pt(r.Min.X+(r.Dx()-w)/2, r.Min.Y+(r.Dy()-lineHeight(face))/2+ascent(face))
	drawText(dst, face, label, at, look.text)
}

// wrapText breaks s into lines no wider than width, splitting words that
// do not fit on a line of their own. It keeps at most maxMessageLines
// lines and ends a shortened text with an ellipsis.
func wrapText(s string, face font.Face, width int) []string {
	fits := func(line string) bool {
		return font.MeasureString(face, line).Round() <= width
	}
	var lines []string
	line := ""
	for word := range strings.FieldsSeq(s) {
		next := word
		if line != "" {
			next = line + " " + word
		}
		if fits(next) {
			line = next
			continue
		}
		if line != "" {
			lines = append(lines, line)
		}
		line = word
		for !fits(line) && utf8.RuneCountInString(line) > 1 {
			head := fitPrefix(line, fits)
			lines = append(lines, head)
			line = line[len(head):]
		}
	}
	if line != "" {
		lines = append(lines, line)
	}
	if len(lines) > maxMessageLines {
		lines = lines[:maxMessageLines]
		last := []rune(lines[maxMessageLines-1])
		for len(last) > 0 && !fits(string(last)+"…") {
			last = last[:len(last)-1]
		}
		lines[maxMessageLines-1] = strings.TrimRightFunc(string(last), unicode.IsSpace) + "…"
	}
	return lines
}

// fitPrefix returns the longest prefix of s, at least one rune long, for
// which fits reports true.
func fitPrefix(s string, fits func(string) bool) string {
	end := 0
	for i := range s {
		if i > 0 && !fits(s[:i]) {
			break
		}
		end = i
	}
	if end == 0 {
		_, size := utf8.DecodeRuneInString(s)
		return s[:size]
	}
	return s[:end]
}

// sentence turns an error or message into a sentence for the form,
// starting with a capital letter and ending with a full stop.
func sentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	r, size := utf8.DecodeRuneInString(s)
	s = string(unicode.ToUpper(r)) + s[size:]
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

// failureMessage describes a failed connection attempt for the form,
// adding "Connection failed" unless the error already says so.
func failureMessage(err error) string {
	msg := sentence(err.Error())
	if !strings.HasPrefix(strings.ToLower(msg), "connection failed") {
		msg = "Connection failed: " + msg
	}
	return msg
}

// drawText draws s with its baseline starting at at.
func drawText(dst draw.Image, face font.Face, s string, at image.Point, c color.Color) {
	d := font.Drawer{Dst: dst, Src: image.NewUniform(c), Face: face,
		Dot: fixed.P(at.X, at.Y)}
	d.DrawString(s)
}

// fill paints r with c.
func fill(dst draw.Image, r image.Rectangle, c color.Color) {
	draw.Draw(dst, r, image.NewUniform(c), image.Point{}, draw.Src)
}

// outline paints a border of the given width just inside r.
func outline(dst draw.Image, r image.Rectangle, width int, c color.Color) {
	fill(dst, image.Rect(r.Min.X, r.Min.Y, r.Max.X, r.Min.Y+width), c)
	fill(dst, image.Rect(r.Min.X, r.Max.Y-width, r.Max.X, r.Max.Y), c)
	fill(dst, image.Rect(r.Min.X, r.Min.Y, r.Min.X+width, r.Max.Y), c)
	fill(dst, image.Rect(r.Max.X-width, r.Min.Y, r.Max.X, r.Max.Y), c)
}

// ascent returns the face's ascent in whole pixels.
func ascent(face font.Face) int {
	return face.Metrics().Ascent.Ceil()
}

// descent returns the face's descent in whole pixels.
func descent(face font.Face) int {
	return face.Metrics().Descent.Ceil()
}

// lineHeight returns the distance between baselines in whole pixels.
func lineHeight(face font.Face) int {
	return face.Metrics().Height.Ceil()
}
