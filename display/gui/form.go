//go:build gui

package gui

import (
	"errors"
	"image"
	"net"
	"slices"
	"strconv"
	"strings"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// defaultRDPPort is the port the form assumes when the computer field
// names none.
const defaultRDPPort = 3389

// Session size limits for a request built from the window size. Clients
// may request a desktop from 200 to 8192 pixels in each dimension.
const (
	// minSessionSize is the smallest width or height the form requests.
	minSessionSize = 200
	// maxSessionSize is the largest width or height the form requests.
	maxSessionSize = 8192
)

// Double clicks: the second click must land on the same control, within
// a few pixels of the first and soon after it.
const (
	// doubleClickTicks is the longest gap between the two clicks, in
	// ticks at 60 per second.
	doubleClickTicks = 30
	// doubleClickSlop is how far the second click may land from the first,
	// in pixels at scale 1.
	doubleClickSlop = 4
)

// formFocus identifies the form control that has the keyboard focus.
type formFocus int

// Form controls in tab order.
const (
	// focusComputer is the computer name or address field.
	focusComputer formFocus = iota
	// focusUser is the user name field.
	focusUser
	// focusPassword is the password field, next to the user name.
	focusPassword
	// focusDomain is the domain field.
	focusDomain
	// focusConnect is the Connect button.
	focusConnect
	// focusQuit is the Quit button.
	focusQuit
	// focusCount is the number of focusable controls.
	focusCount
)

// fieldCount is the number of text fields; their focus values come first.
const fieldCount = int(focusConnect)

// formKey is an editing or navigation key the form handles.
type formKey int

// Keys the form handles.
const (
	// keyBackspace deletes the character before the cursor.
	keyBackspace formKey = iota
	// keyDelete deletes the character after the cursor.
	keyDelete
	// keyLeft moves the cursor one character left.
	keyLeft
	// keyRight moves the cursor one character right.
	keyRight
	// keyHome moves the cursor to the start of the field.
	keyHome
	// keyEnd moves the cursor to the end of the field.
	keyEnd
	// keySelectLeft extends the selection one character left.
	keySelectLeft
	// keySelectRight extends the selection one character right.
	keySelectRight
	// keySelectHome extends the selection to the start of the field.
	keySelectHome
	// keySelectEnd extends the selection to the end of the field.
	keySelectEnd
	// keySelectAll selects the whole field.
	keySelectAll
	// keyTab moves the focus to the next control.
	keyTab
	// keyBackTab moves the focus to the previous control.
	keyBackTab
	// keyEnter activates the focused button or submits the form.
	keyEnter
	// keyEscape quits.
	keyEscape
)

// shifted returns the key that k becomes while Shift is held.
func shifted(k formKey) formKey {
	switch k {
	case keyTab:
		return keyBackTab
	case keyLeft:
		return keySelectLeft
	case keyRight:
		return keySelectRight
	case keyHome:
		return keySelectHome
	case keyEnd:
		return keySelectEnd
	default:
		return k
	}
}

// formAction is what the form asks its window to do after an input.
type formAction int

// Form actions.
const (
	// actionNone needs no response.
	actionNone formAction = iota
	// actionConnect submits the form.
	actionConnect
	// actionQuit closes the window without connecting.
	actionQuit
)

// textField is one editable line of the form.
type textField struct {
	label  string
	value  []rune
	cursor int
	// anchor is the other end of the selection; it equals cursor when
	// nothing is selected.
	anchor int
	secret bool
}

// selection returns the selected range of runes, empty when lo == hi.
func (t *textField) selection() (lo, hi int) {
	return min(t.anchor, t.cursor), max(t.anchor, t.cursor)
}

// selectAll selects the whole text, with the cursor at its end.
func (t *textField) selectAll() {
	t.anchor = 0
	t.cursor = len(t.value)
}

// moveTo puts the cursor at rune index i and clears the selection.
func (t *textField) moveTo(i int) {
	t.cursor = i
	t.anchor = i
}

// deleteSelection removes the selected text and reports whether there
// was any.
func (t *textField) deleteSelection() bool {
	lo, hi := t.selection()
	if lo == hi {
		return false
	}
	t.value = slices.Delete(t.value, lo, hi)
	t.moveTo(lo)
	return true
}

// display returns the text to draw for the field, masking a secret.
func (t *textField) display() string {
	if t.secret {
		return strings.Repeat("•", len(t.value))
	}
	return string(t.value)
}

// connectForm holds the state of the connection form: the fields, the
// focused control and any message to show.
type connectForm struct {
	fields [fieldCount]textField
	focus  formFocus
	// err is the message from the last failed attempt, if any.
	err string
	// status describes a connection in progress.
	status string
	// busy is set while a connection attempt runs; input is ignored.
	busy bool
}

// newConnectForm returns a form prefilled from opts. The focus starts on
// the first field that still needs a value, with its text selected.
func newConnectForm(opts *rdp.Options) *connectForm {
	f := &connectForm{}
	f.fields[focusComputer] = textField{label: "Computer"}
	f.fields[focusUser] = textField{label: "User name"}
	f.fields[focusDomain] = textField{label: "Domain"}
	f.fields[focusPassword] = textField{label: "Password", secret: true}
	f.setValue(focusComputer, formatComputer(opts.Host, opts.Port))
	f.setValue(focusUser, opts.Username)
	f.setValue(focusDomain, opts.Domain)
	f.setValue(focusPassword, opts.Password)
	switch {
	case opts.Host == "":
		f.focus = focusComputer
	case opts.Username == "":
		f.focus = focusUser
	default:
		f.focus = focusPassword
	}
	f.focused().selectAll()
	return f
}

// setValue replaces a field's text and moves its cursor to the end.
func (f *connectForm) setValue(field formFocus, s string) {
	t := &f.fields[field]
	t.value = []rune(s)
	t.moveTo(len(t.value))
}

// focused returns the text field with the focus, or nil for a button.
func (f *connectForm) focused() *textField {
	if f.focus < focusConnect {
		return &f.fields[f.focus]
	}
	return nil
}

// typeRunes inserts printable characters at the cursor of the focused
// field, replacing any selected text. A space typed on a focused button
// activates it.
func (f *connectForm) typeRunes(rs []rune) formAction {
	t := f.focused()
	if t == nil {
		if len(rs) > 0 && rs[0] == ' ' {
			return f.buttonAction()
		}
		return actionNone
	}
	for _, r := range rs {
		if r < ' ' || r == 0x7f {
			continue
		}
		t.deleteSelection()
		t.value = slices.Insert(t.value, t.cursor, r)
		t.moveTo(t.cursor + 1)
	}
	return actionNone
}

// paste inserts the first line of s into the focused field.
func (f *connectForm) paste(s string) {
	line, _, _ := strings.Cut(s, "\n")
	f.typeRunes([]rune(strings.TrimSuffix(line, "\r")))
}

// press applies an editing or navigation key.
func (f *connectForm) press(k formKey) formAction {
	switch k {
	case keyTab:
		f.moveFocus(1)
	case keyBackTab:
		f.moveFocus(focusCount - 1)
	case keyEnter:
		if f.focus >= focusConnect {
			return f.buttonAction()
		}
		return actionConnect
	case keyEscape:
		return actionQuit
	default:
		if t := f.focused(); t != nil {
			t.edit(k)
		}
	}
	return actionNone
}

// moveFocus moves the focus step controls forward, wrapping around, and
// selects the text of a field it lands on, so that typing replaces it.
func (f *connectForm) moveFocus(step formFocus) {
	f.focus = (f.focus + step) % focusCount
	if t := f.focused(); t != nil {
		t.selectAll()
	}
}

// click focuses the control id and returns a button's action. A click in
// a field puts its cursor at rune index at.
func (f *connectForm) click(id formFocus, at int) formAction {
	f.focus = id
	if t := f.focused(); t != nil {
		t.moveTo(min(max(at, 0), len(t.value)))
		return actionNone
	}
	return f.buttonAction()
}

// clickTracker recognizes a double click: a second click on the same
// control, close to the first and soon after it.
type clickTracker struct {
	id   formFocus
	at   image.Point
	tick int64
	// armed is set after a click that a next click could pair with. A
	// double click disarms it, so a third click starts over.
	armed bool
}

// click records a click on control id at window position p on the given
// tick and reports whether it completes a double click. slop is the
// largest distance in pixels from the first click.
func (c *clickTracker) click(id formFocus, p image.Point, tick int64, slop int) bool {
	d := p.Sub(c.at)
	double := c.armed && id == c.id && tick-c.tick <= doubleClickTicks &&
		max(d.X, -d.X) <= slop && max(d.Y, -d.Y) <= slop
	*c = clickTracker{id: id, at: p, tick: tick, armed: !double}
	return double
}

// buttonAction returns the action of the focused button.
func (f *connectForm) buttonAction() formAction {
	if f.focus == focusQuit {
		return actionQuit
	}
	return actionConnect
}

// edit applies a cursor, selection or deletion key to the field. Moving
// without Shift clears the selection; deleting removes the selected text
// if there is any.
func (t *textField) edit(k formKey) {
	lo, hi := t.selection()
	switch k {
	case keyBackspace:
		if !t.deleteSelection() && t.cursor > 0 {
			t.value = slices.Delete(t.value, t.cursor-1, t.cursor)
			t.moveTo(t.cursor - 1)
		}
	case keyDelete:
		if !t.deleteSelection() && t.cursor < len(t.value) {
			t.value = slices.Delete(t.value, t.cursor, t.cursor+1)
		}
	case keyLeft:
		if lo == hi {
			lo = max(t.cursor-1, 0)
		}
		t.moveTo(lo)
	case keyRight:
		if lo == hi {
			hi = min(t.cursor+1, len(t.value))
		}
		t.moveTo(hi)
	case keyHome:
		t.moveTo(0)
	case keyEnd:
		t.moveTo(len(t.value))
	case keySelectLeft:
		t.cursor = max(t.cursor-1, 0)
	case keySelectRight:
		t.cursor = min(t.cursor+1, len(t.value))
	case keySelectHome:
		t.cursor = 0
	case keySelectEnd:
		t.cursor = len(t.value)
	case keySelectAll:
		t.selectAll()
	default:
	}
}

// request returns a copy of base with the form's connection values and
// the given session size, or an error describing what to correct.
func (f *connectForm) request(base *rdp.Options, width, height int) (*rdp.Options, error) {
	// A port supplied on its own remains the default when the user
	// types over the selected suffix. A prefilled address is replaced
	// in full when the user replaces the entire field.
	fallback := defaultRDPPort
	if base.Host == "" && base.Port != 0 {
		fallback = base.Port
	}
	host, port, err := parseComputer(string(f.fields[focusComputer].value), fallback)
	if err != nil {
		return nil, err
	}
	o := *base
	o.Host = host
	o.Port = port
	o.Username = string(f.fields[focusUser].value)
	o.Domain = string(f.fields[focusDomain].value)
	o.Password = string(f.fields[focusPassword].value)
	o.Width = clampSessionSize(width)
	o.Height = clampSessionSize(height)
	return &o, nil
}

// clearPassword overwrites the password field's characters.
func (f *connectForm) clearPassword() {
	t := &f.fields[focusPassword]
	clear(t.value)
	t.value = t.value[:0]
	t.moveTo(0)
}

// clampSessionSize limits a window dimension to the sizes a session
// accepts.
func clampSessionSize(n int) uint16 {
	if n <= minSessionSize {
		return minSessionSize
	}
	if n >= maxSessionSize {
		return maxSessionSize
	}
	return uint16(n)
}

// parseComputer splits "host", "host:port", "[v6]:port" or a bare IPv6
// address into a host and port, using fallback when no port is given.
func parseComputer(s string, fallback int) (string, int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", 0, errors.New("enter the computer name or address")
	}
	host, portText, err := net.SplitHostPort(s)
	if err != nil {
		// No port: a name, an IPv4 address or an IPv6 address, which may
		// be in brackets.
		if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
			s = s[1 : len(s)-1]
		}
		return s, fallback, nil
	}
	if host == "" {
		return "", 0, errors.New("enter the computer name or address before the port")
	}
	port, ok := parsePort(portText)
	if !ok {
		return "", 0, errors.New("the port must be a number from 1 to 65535")
	}
	return host, port, nil
}

// parsePort accepts only decimal digits forming a port from 1 to 65535.
func parsePort(s string) (int, bool) {
	if s == "" || len(s) > 5 || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0, false
	}
	return n, true
}

// formatComputer writes a host and port the way parseComputer reads
// them, leaving out the default port. With only a port configured,
// show the suffix so the user knows which port a name alone will use.
func formatComputer(host string, port int) string {
	if port <= 0 || port == defaultRDPPort {
		return host
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}
