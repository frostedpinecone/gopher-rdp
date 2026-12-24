//go:build gui

package gui

import (
	"errors"
	"image"
	"image/color"
	"slices"
	"strings"
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"golang.org/x/image/font"
)

// TestParseComputer checks how the computer field splits into a host
// and port.
func TestParseComputer(t *testing.T) {
	tests := []struct {
		in   string
		host string
		port int
		ok   bool
	}{
		{"desktop.example.org", "desktop.example.org", 3389, true},
		{"  desktop.example.org  ", "desktop.example.org", 3389, true},
		{"10.0.0.5:3390", "10.0.0.5", 3390, true},
		{"[fe80::1]:3391", "fe80::1", 3391, true},
		{"fe80::1", "fe80::1", 3389, true},
		{"[fe80::2]", "fe80::2", 3389, true},
		{"host:1", "host", 1, true},
		{"host:65535", "host", 65535, true},
		{"host:04000", "host", 4000, true},
		{"", "", 0, false},
		{"   ", "", 0, false},
		{":3390", "", 0, false},
		{"host:", "", 0, false},
		{"host:0", "", 0, false},
		{"host:65536", "", 0, false},
		{"host:003389", "", 0, false},
		{"host:+1", "", 0, false},
		{"host:abc", "", 0, false},
	}
	for _, tt := range tests {
		host, port, err := parseComputer(tt.in, defaultRDPPort)
		if (err == nil) != tt.ok || host != tt.host || port != tt.port {
			t.Errorf("parseComputer(%q) = %q, %d, %v; want %q, %d, ok=%v",
				tt.in, host, port, err, tt.host, tt.port, tt.ok)
		}
	}
}

// TestFormatComputer checks that the default port is left out and that
// parseComputer reads the result back.
func TestFormatComputer(t *testing.T) {
	tests := []struct {
		host string
		port int
		want string
	}{
		{"desktop", 3389, "desktop"},
		{"desktop", 0, "desktop"},
		{"desktop", 3390, "desktop:3390"},
		{"fe80::1", 3391, "[fe80::1]:3391"},
		{"fe80::1", 3389, "fe80::1"},
		{"", 3392, ":3392"},
	}
	for _, tt := range tests {
		got := formatComputer(tt.host, tt.port)
		if got != tt.want {
			t.Errorf("formatComputer(%q, %d) = %q, want %q", tt.host, tt.port, got, tt.want)
		}
		if tt.host == "" || tt.port == 0 {
			continue
		}
		host, port, err := parseComputer(got, defaultRDPPort)
		if err != nil || host != tt.host || port != tt.port {
			t.Errorf("parseComputer(%q) = %q, %d, %v; want %q, %d",
				got, host, port, err, tt.host, tt.port)
		}
	}
}

// TestNewConnectForm checks the prefilled values and which field gets
// the focus first.
func TestNewConnectForm(t *testing.T) {
	tests := []struct {
		name  string
		opts  rdp.Options
		focus formFocus
		want  [fieldCount]string
	}{
		{"empty", rdp.Options{}, focusComputer, [fieldCount]string{}},
		{"no user", rdp.Options{Host: "h1", Port: 3390, Domain: "D1", Password: "p1"},
			focusUser, [fieldCount]string{"h1:3390", "", "p1", "D1"}},
		{"no password", rdp.Options{Host: "h2", Port: 3389, Username: "u2", Domain: "D2"},
			focusPassword, [fieldCount]string{"h2", "u2", "", "D2"}},
		{"no host", rdp.Options{Username: "u3", Password: "p3"},
			focusComputer, [fieldCount]string{"", "u3", "p3", ""}},
	}
	for _, tt := range tests {
		f := newConnectForm(&tt.opts)
		if f.focus != tt.focus {
			t.Errorf("%s: focus = %d, want %d", tt.name, f.focus, tt.focus)
		}
		for i, want := range tt.want {
			field := f.fields[i]
			if got := string(field.value); got != want || field.cursor != len(field.value) {
				t.Errorf("%s: field %d = %q with cursor %d, want %q with cursor at end",
					tt.name, i, got, field.cursor, want)
			}
		}
	}
}

// TestFormEditing applies a sequence of edits, including a multi-byte
// character and edits at both ends, and checks the text and cursor.
func TestFormEditing(t *testing.T) {
	f := newConnectForm(&rdp.Options{})
	steps := []struct {
		name   string
		apply  func()
		value  string
		cursor int
	}{
		{"type", func() { f.typeRunes([]rune("ab")) }, "ab", 2},
		{"left", func() { f.press(keyLeft) }, "ab", 1},
		{"insert", func() { f.typeRunes([]rune("ž")) }, "ažb", 2},
		{"home", func() { f.press(keyHome) }, "ažb", 0},
		{"backspace at start", func() { f.press(keyBackspace) }, "ažb", 0},
		{"left at start", func() { f.press(keyLeft) }, "ažb", 0},
		{"delete", func() { f.press(keyDelete) }, "žb", 0},
		{"right", func() { f.press(keyRight) }, "žb", 1},
		{"end", func() { f.press(keyEnd) }, "žb", 2},
		{"right at end", func() { f.press(keyRight) }, "žb", 2},
		{"delete at end", func() { f.press(keyDelete) }, "žb", 2},
		{"backspace", func() { f.press(keyBackspace) }, "ž", 1},
		{"controls", func() { f.typeRunes([]rune{'\t', 'x', 0x7f, '\n', 'y'}) }, "žxy", 3},
		{"paste", func() { f.paste("one\r\ntwo") }, "žxyone", 6},
	}
	for _, s := range steps {
		s.apply()
		field := f.fields[focusComputer]
		if got := string(field.value); got != s.value || field.cursor != s.cursor {
			t.Fatalf("after %s: %q with cursor %d, want %q with cursor %d",
				s.name, got, field.cursor, s.value, s.cursor)
		}
	}
}

// TestFormFocusCycle checks that Tab and Shift+Tab visit every control
// in order and wrap around.
func TestFormFocusCycle(t *testing.T) {
	f := newConnectForm(&rdp.Options{})
	forward := make([]formFocus, 0, focusCount)
	for range focusCount {
		f.press(keyTab)
		forward = append(forward, f.focus)
	}
	want := []formFocus{focusUser, focusPassword, focusDomain, focusConnect, focusQuit, focusComputer}
	if !slices.Equal(forward, want) {
		t.Errorf("Tab order = %v, want %v", forward, want)
	}
	f.press(keyBackTab)
	if f.focus != focusQuit {
		t.Errorf("Shift+Tab from the first field focused %d, want Quit", f.focus)
	}
	f.press(keyBackTab)
	if f.focus != focusConnect {
		t.Errorf("Shift+Tab from Quit focused %d, want Connect", f.focus)
	}
}

// TestFormActions checks which keys, characters and clicks connect or
// quit.
func TestFormActions(t *testing.T) {
	tests := []struct {
		name  string
		focus formFocus
		act   func(f *connectForm) formAction
		want  formAction
	}{
		{"Enter in a field", focusDomain, func(f *connectForm) formAction { return f.press(keyEnter) }, actionConnect},
		{"Enter on Connect", focusConnect, func(f *connectForm) formAction { return f.press(keyEnter) }, actionConnect},
		{"Enter on Quit", focusQuit, func(f *connectForm) formAction { return f.press(keyEnter) }, actionQuit},
		{"space on Connect", focusConnect, func(f *connectForm) formAction { return f.typeRunes([]rune(" ")) }, actionConnect},
		{"space on Quit", focusQuit, func(f *connectForm) formAction { return f.typeRunes([]rune(" ")) }, actionQuit},
		{"letter on Quit", focusQuit, func(f *connectForm) formAction { return f.typeRunes([]rune("q")) }, actionNone},
		{"space in a field", focusUser, func(f *connectForm) formAction { return f.typeRunes([]rune(" ")) }, actionNone},
		{"Escape", focusUser, func(f *connectForm) formAction { return f.press(keyEscape) }, actionQuit},
		{"Tab", focusUser, func(f *connectForm) formAction { return f.press(keyTab) }, actionNone},
		{"click Connect", focusUser, func(f *connectForm) formAction { return f.click(focusConnect, 0) }, actionConnect},
		{"click Quit", focusUser, func(f *connectForm) formAction { return f.click(focusQuit, 0) }, actionQuit},
		{"click a field", focusQuit, func(f *connectForm) formAction { return f.click(focusDomain, 0) }, actionNone},
	}
	for _, tt := range tests {
		f := newConnectForm(&rdp.Options{})
		f.focus = tt.focus
		if got := tt.act(f); got != tt.want {
			t.Errorf("%s: action %d, want %d", tt.name, got, tt.want)
		}
	}

	f := newConnectForm(&rdp.Options{Username: "alice"})
	for _, c := range []struct{ at, want int }{{2, 2}, {-3, 0}, {99, 5}} {
		f.fields[focusUser].anchor = 4
		f.click(focusUser, c.at)
		field := f.fields[focusUser]
		if f.focus != focusUser || field.cursor != c.want || field.anchor != c.want {
			t.Errorf("click at %d in the user field: focus %d, cursor %d, anchor %d; "+
				"want focus %d and the cursor at %d with nothing selected",
				c.at, f.focus, field.cursor, field.anchor, focusUser, c.want)
		}
	}
}

// TestFormSelection applies selection, replacement and deletion steps
// and checks the text, cursor and selection anchor after each.
func TestFormSelection(t *testing.T) {
	f := newConnectForm(&rdp.Options{Username: "alice"})
	steps := []struct {
		name   string
		apply  func()
		value  string
		cursor int
		anchor int
	}{
		{"Tab into a prefilled field", func() { f.press(keyTab) }, "alice", 5, 0},
		{"type over the selection", func() { f.typeRunes([]rune("bob")) }, "bob", 3, 3},
		{"Shift+Left twice", func() { f.press(keySelectLeft); f.press(keySelectLeft) }, "bob", 1, 3},
		{"replace part", func() { f.typeRunes([]rune("ill")) }, "bill", 4, 4},
		{"Shift+Home", func() { f.press(keySelectHome) }, "bill", 0, 4},
		{"Left collapses to the start", func() { f.press(keyLeft) }, "bill", 0, 0},
		{"Shift+End", func() { f.press(keySelectEnd) }, "bill", 4, 0},
		{"Right collapses to the end", func() { f.press(keyRight) }, "bill", 4, 4},
		{"Shift+Left then Left", func() { f.press(keySelectLeft); f.press(keyLeft) }, "bill", 3, 3},
		{"Shift+Left twice then Right", func() {
			f.press(keySelectLeft)
			f.press(keySelectLeft)
			f.press(keyRight)
		}, "bill", 3, 3},
		{"Ctrl+A and Backspace", func() { f.press(keySelectAll); f.press(keyBackspace) }, "", 0, 0},
		{"Shift+Right selects", func() {
			f.typeRunes([]rune("carol"))
			f.press(keyHome)
			f.press(keySelectRight)
			f.press(keySelectRight)
		}, "carol", 2, 0},
		{"Delete removes the selection", func() { f.press(keyDelete) }, "rol", 0, 0},
		{"Shift+Left at the start", func() { f.press(keySelectLeft) }, "rol", 0, 0},
		{"paste over the selection", func() { f.press(keySelectAll); f.paste("dave\nx") }, "dave", 4, 4},
		{"control characters keep the selection", func() {
			f.press(keySelectAll)
			f.typeRunes([]rune{'\t'})
		}, "dave", 4, 0},
		{"Shift+Right at the end", func() { f.press(keySelectRight) }, "dave", 4, 0},
	}
	for _, s := range steps {
		s.apply()
		field := f.fields[focusUser]
		if got := string(field.value); f.focus != focusUser || got != s.value ||
			field.cursor != s.cursor || field.anchor != s.anchor {
			t.Fatalf("after %s: focus %d, %q with cursor %d and anchor %d; "+
				"want the user field, %q with cursor %d and anchor %d", s.name, f.focus,
				got, field.cursor, field.anchor, s.value, s.cursor, s.anchor)
		}
	}

	f.setValue(focusDomain, "CORP")
	f.press(keyTab)
	f.press(keyTab)
	if d := f.fields[focusDomain]; f.focus != focusDomain || d.anchor != 0 || d.cursor != 4 {
		t.Errorf("Tab into the domain field: focus %d, cursor %d, anchor %d; want it selected",
			f.focus, d.cursor, d.anchor)
	}
	f.press(keyBackTab)
	f.press(keyBackTab)
	if u := f.fields[focusUser]; f.focus != focusUser || u.anchor != 0 || u.cursor != 4 {
		t.Errorf("Shift+Tab into the user field: focus %d, cursor %d, anchor %d; want it selected",
			f.focus, u.cursor, u.anchor)
	}

	g := newConnectForm(&rdp.Options{Host: "h", Username: "u", Password: "pw"})
	if p := g.fields[focusPassword]; g.focus != focusPassword || p.anchor != 0 || p.cursor != 2 {
		t.Errorf("first focused field: focus %d, cursor %d, anchor %d; want the password selected",
			g.focus, p.cursor, p.anchor)
	}
}

// TestClickTracker checks which pairs of clicks count as a double click.
func TestClickTracker(t *testing.T) {
	const slop = 4
	at := image.Pt(100, 50)
	tests := []struct {
		name  string
		id    formFocus
		p     image.Point
		tick  int64
		after bool
		want  bool
	}{
		{"same place, next tick", focusUser, at, 1, true, true},
		{"at the time limit", focusUser, at, doubleClickTicks, true, true},
		{"too late", focusUser, at, doubleClickTicks + 1, true, false},
		{"at the distance limit", focusUser, at.Add(image.Pt(slop, -slop)), 5, true, true},
		{"too far right", focusUser, at.Add(image.Pt(slop+1, 0)), 5, true, false},
		{"too far up", focusUser, at.Add(image.Pt(0, -slop-1)), 5, true, false},
		{"other control", focusPassword, at, 5, true, false},
		{"without a first click", focusUser, at, 5, false, false},
	}
	for _, tt := range tests {
		var c clickTracker
		if tt.after && c.click(focusUser, at, 0, slop) {
			t.Fatalf("%s: a first click counted as a double click", tt.name)
		}
		if got := c.click(tt.id, tt.p, tt.tick, slop); got != tt.want {
			t.Errorf("%s: double = %v, want %v", tt.name, got, tt.want)
		}
	}

	var c clickTracker
	c.click(focusUser, at, 10, slop)
	c.click(focusUser, at, 12, slop)
	if c.click(focusUser, at, 14, slop) {
		t.Error("a third click counted as another double click")
	}
	if !c.click(focusUser, at, 16, slop) {
		t.Error("a click after a third click did not count as a double click")
	}
}

// TestShifted checks which keys Shift turns into selection keys.
func TestShifted(t *testing.T) {
	tests := []struct{ in, want formKey }{
		{keyTab, keyBackTab}, {keyLeft, keySelectLeft}, {keyRight, keySelectRight},
		{keyHome, keySelectHome}, {keyEnd, keySelectEnd}, {keyEnter, keyEnter},
		{keyBackspace, keyBackspace},
	}
	for _, tt := range tests {
		if got := shifted(tt.in); got != tt.want {
			t.Errorf("shifted(%d) = %d, want %d", tt.in, got, tt.want)
		}
	}
}

// TestFormPort types over the selected Computer field. A port configured
// by itself remains the default. A prefilled host and port are one address.
func TestFormPort(t *testing.T) {
	for _, tc := range []struct {
		host, typed string
		want        int
	}{
		{"", "desk", 3391},
		{"", "desk:3389", 3389},
		{"", "desk:04000", 4000},
		{"old", "desk", 3389},
	} {
		base := &rdp.Options{Host: tc.host, Port: 3391}
		f := newConnectForm(base)
		if tc.host == "" && f.fields[focusComputer].display() != ":3391" {
			t.Errorf("initial field %q, want :3391", f.fields[focusComputer].display())
		}
		if tc.host != "" {
			f.click(focusComputer, 0)
			f.press(keySelectAll)
		}
		f.typeRunes([]rune(tc.typed))
		o, err := f.request(base, 800, 600)
		if err != nil {
			t.Fatal(err)
		}
		if o.Host != "desk" || o.Port != tc.want {
			t.Errorf("typed %q over %q: got %s:%d, want desk:%d", tc.typed, tc.host, o.Host, o.Port, tc.want)
		}
	}
}

// TestFormRequest checks that the request copies the base options, takes
// the form's values and clamps the session size.
func TestFormRequest(t *testing.T) {
	base := &rdp.Options{Host: "old", Port: 1, Username: "old-user", Domain: "OLD",
		Password: "old-pass", Depth: 16, Width: 1, Height: 1}
	f := newConnectForm(&rdp.Options{})
	f.setValue(focusComputer, "[fe80::1]:3390")
	f.setValue(focusUser, "alice")
	f.setValue(focusDomain, "CORP")
	f.setValue(focusPassword, "s3cret")

	o, err := f.request(base, 1500, 700)
	if err != nil {
		t.Fatal(err)
	}
	got := []any{o.Host, o.Port, o.Username, o.Domain, o.Password, o.Depth, o.Width, o.Height}
	want := []any{"fe80::1", 3390, "alice", "CORP", "s3cret", uint16(16), uint16(1500), uint16(700)}
	if !slices.Equal(got, want) {
		t.Errorf("request = %v, want %v", got, want)
	}
	if base.Host != "old" || base.Password != "old-pass" || base.Width != 1 {
		t.Errorf("request changed the base options: %+v", base)
	}

	sizes := []struct {
		in   int
		want uint16
	}{{-5, 200}, {199, 200}, {200, 200}, {201, 201}, {8191, 8191}, {8192, 8192}, {9000, 8192}}
	for _, s := range sizes {
		if got := clampSessionSize(s.in); got != s.want {
			t.Errorf("clampSessionSize(%d) = %d, want %d", s.in, got, s.want)
		}
	}

	f.setValue(focusComputer, " ")
	if o, err := f.request(base, 800, 600); err == nil || o != nil {
		t.Errorf("request with an empty computer = %v, %v; want an error", o, err)
	}
}

// TestFormPassword checks that the password is masked and that clearing
// it overwrites its characters.
func TestFormPassword(t *testing.T) {
	f := newConnectForm(&rdp.Options{Username: "bob", Password: "pw"})
	if got := f.fields[focusPassword].display(); got != "••" {
		t.Errorf("password shows %q, want two bullets", got)
	}
	if got := f.fields[focusUser].display(); got != "bob" {
		t.Errorf("user name shows %q, want it unmasked", got)
	}
	chars := f.fields[focusPassword].value
	f.clearPassword()
	if len(f.fields[focusPassword].value) != 0 || f.fields[focusPassword].cursor != 0 {
		t.Errorf("password after clearing = %q with cursor %d",
			string(f.fields[focusPassword].value), f.fields[focusPassword].cursor)
	}
	if slices.ContainsFunc(chars, func(r rune) bool { return r != 0 }) {
		t.Errorf("cleared password still holds %q", string(chars))
	}
}

// TestFailureMessage checks that a connection error gets one
// "Connection failed" prefix.
func TestFailureMessage(t *testing.T) {
	tests := []struct{ in, want string }{
		{"test server refused attempt 1", "Connection failed: Test server refused attempt 1."},
		{"connection failed: dial tcp 127.0.0.1:1: connect: connection refused",
			"Connection failed: dial tcp 127.0.0.1:1: connect: connection refused."},
	}
	for _, tt := range tests {
		if got := failureMessage(errors.New(tt.in)); got != tt.want {
			t.Errorf("failureMessage(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// testFaces returns the form's faces at scale 1.
func testFaces(t *testing.T) formFaces {
	t.Helper()
	faces, err := newFormFaces(1)
	if err != nil {
		t.Fatal(err)
	}
	return faces
}

// TestWrapText checks that wrapped lines fit, keep every word and are
// shortened with an ellipsis after the line limit.
func TestWrapText(t *testing.T) {
	face := testFaces(t).text
	const width = 120
	fits := func(lines []string) bool {
		for _, line := range lines {
			if font.MeasureString(face, line).Round() > width {
				return false
			}
		}
		return true
	}

	text := "alpha beta gamma delta epsilon"
	lines := wrapText(text, face, width)
	if len(lines) < 2 || !fits(lines) || strings.Join(lines, " ") != text {
		t.Errorf("wrapText(%q) = %q", text, lines)
	}

	long := strings.Repeat("x", 40)
	lines = wrapText(long, face, width)
	if len(lines) < 2 || !fits(lines) || strings.Join(lines, "") != long {
		t.Errorf("wrapText of a long word = %q", lines)
	}

	many := strings.Repeat("word ", 40)
	lines = wrapText(many, face, width)
	if len(lines) != maxMessageLines || !fits(lines) ||
		!strings.HasSuffix(lines[len(lines)-1], "…") {
		t.Errorf("wrapText of a long text = %q", lines)
	}
}

// TestLayoutHit checks that each control's middle hits that control and
// that the panel is centred.
func TestLayoutHit(t *testing.T) {
	f := newConnectForm(&rdp.Options{})
	size := image.Pt(1024, 640)
	l := layoutForm(f, testFaces(t), size, 1)
	rects := slices.Concat(l.fields[:], l.buttons[:])
	for i, r := range rects {
		mid := image.Pt((r.Min.X+r.Max.X)/2, (r.Min.Y+r.Max.Y)/2)
		if got, ok := l.hit(mid); !ok || got != formFocus(i) {
			t.Errorf("hit(%v) = %d, %v; want control %d", mid, got, ok, i)
		}
		if !r.In(l.panel) || r.Empty() {
			t.Errorf("control %d at %v is not inside the panel %v", i, r, l.panel)
		}
	}
	if _, ok := l.hit(image.Pt(1, 1)); ok {
		t.Error("hit outside the panel found a control")
	}
	for i := 1; i < fieldCount; i++ {
		if l.fields[i].Min.Y <= l.fields[i-1].Max.Y {
			t.Errorf("field %d at %v does not follow field %d at %v", i, l.fields[i], i-1, l.fields[i-1])
		}
	}
	hintBottom := l.hintAt.Y + (len(l.hint)-1)*lineHeight(testFaces(t).text)
	if l.hintAt.Y <= l.fields[focusPassword].Max.Y || hintBottom >= l.fields[focusDomain].Min.Y {
		t.Errorf("password hint baselines %d to %d are not between the password field %v "+
			"and the domain field %v", l.hintAt.Y, hintBottom, l.fields[focusPassword], l.fields[focusDomain])
	}
	mid := l.panel.Min.Add(l.panel.Max).Div(2)
	if d := mid.Sub(size.Div(2)); d.X < -1 || d.X > 1 || d.Y < -1 || d.Y > 1 {
		t.Errorf("panel %v is not centred in %v", l.panel, size)
	}

	scaled := layoutForm(f, testFaces2x(t), size.Mul(2), 2)
	if w, w2 := l.panel.Dx(), scaled.panel.Dx(); w2 < 2*w-2 || w2 > 2*w+2 {
		t.Errorf("panel width %d at scale 2, want about %d", w2, 2*w)
	}
}

// testFaces2x returns the form's faces at scale 2.
func testFaces2x(t *testing.T) formFaces {
	t.Helper()
	faces, err := newFormFaces(2)
	if err != nil {
		t.Fatal(err)
	}
	return faces
}

// TestRuneIndexAt checks the cursor position chosen for a click at each
// character edge, outside the text, in a masked field and in a field
// scrolled to its end.
func TestRuneIndexAt(t *testing.T) {
	faces := testFaces(t)
	f := newConnectForm(&rdp.Options{Username: "alice", Password: "pw"})
	l := layoutForm(f, faces, image.Pt(1024, 640), 1)
	measure := func(s string) int { return font.MeasureString(faces.text, s).Round() }

	box := l.fields[focusUser]
	origin := box.Min.X + 6
	for i := range len("alice") + 1 {
		if got := runeIndexAt(f, focusUser, &l, faces.text, origin+measure("alice"[:i])); got != i {
			t.Errorf("click after %q gave cursor %d", "alice"[:i], got)
		}
	}
	if got := runeIndexAt(f, focusUser, &l, faces.text, box.Min.X); got != 0 {
		t.Errorf("click at the field's left edge gave cursor %d, want 0", got)
	}
	if got := runeIndexAt(f, focusUser, &l, faces.text, box.Max.X-1); got != 5 {
		t.Errorf("click at the field's right edge gave cursor %d, want 5", got)
	}
	pw := l.fields[focusPassword]
	if got := runeIndexAt(f, focusPassword, &l, faces.text, pw.Min.X+6+measure("•")); got != 1 {
		t.Errorf("click after the first bullet gave cursor %d, want 1", got)
	}

	long := strings.Repeat("x", 200)
	f.setValue(focusDomain, long)
	if got := runeIndexAt(f, focusDomain, &l, faces.text, l.fields[focusDomain].Max.X-8); got != len(long) {
		t.Errorf("click at the end of a scrolled field gave cursor %d, want %d", got, len(long))
	}
	if got := runeIndexAt(f, focusDomain, &l, faces.text, l.fields[focusDomain].Min.X+6); got <= 0 {
		t.Errorf("click at the start of a scrolled field gave cursor %d, want past the hidden text", got)
	}
}

// TestRenderFormSelection checks that a focused field draws its selection
// and an unfocused one does not.
func TestRenderFormSelection(t *testing.T) {
	f := newConnectForm(&rdp.Options{Username: "alice"})
	countIn := func(img *image.RGBA, r image.Rectangle) int {
		sub, ok := img.SubImage(r).(*image.RGBA)
		if !ok {
			t.Fatal("sub-image is not RGBA")
		}
		return countColor(sub, formSelection)
	}

	f.press(keyTab)
	img, l := renderTestForm(t, f)
	if n := countIn(img, l.fields[focusUser]); n < 100 {
		t.Errorf("selected user name shows %d selection pixels, want a highlighted block", n)
	}
	f.press(keyEnd)
	img, l = renderTestForm(t, f)
	if n := countIn(img, l.fields[focusUser]); n != 0 {
		t.Errorf("user field without a selection shows %d selection pixels", n)
	}
	f.press(keySelectAll)
	f.focus = focusDomain
	img, l = renderTestForm(t, f)
	if n := countIn(img, l.fields[focusUser]); n != 0 {
		t.Errorf("unfocused user field shows %d selection pixels", n)
	}
}

// TestLayoutStable checks that a status or a long error floats under the
// panel and leaves the panel, fields and buttons where they were.
func TestLayoutStable(t *testing.T) {
	faces := testFaces(t)
	size := image.Pt(1024, 640)
	f := newConnectForm(&rdp.Options{})
	want := layoutForm(f, faces, size, 1)
	messages := []string{
		"Connecting to rdp-host.example.net…",
		"Connection failed: Authentication failed: credentials sent: credentials " +
			"rejected: credssp: server error 0xC000006D STATUS_LOGON_FAILURE " +
			"(wrong username or password).",
	}
	for _, msg := range messages {
		f.err = msg
		got := layoutForm(f, faces, size, 1)
		if got.panel != want.panel || got.fields != want.fields || got.buttons != want.buttons {
			t.Errorf("with %q the layout moved: panel %v, fields %v, buttons %v; "+
				"want %v, %v, %v", msg, got.panel, got.fields, got.buttons,
				want.panel, want.fields, want.buttons)
		}
		if got.msgBox.Empty() || got.msgBox.Min.Y <= got.panel.Max.Y {
			t.Errorf("with %q the message box %v is empty or not under the panel %v",
				msg, got.msgBox, got.panel)
		}
	}
}

// renderTestForm draws f into a 1024×640 image and returns it with its
// layout.
func renderTestForm(t *testing.T, f *connectForm) (*image.RGBA, formLayout) {
	t.Helper()
	faces := testFaces(t)
	size := image.Pt(1024, 640)
	l := layoutForm(f, faces, size, 1)
	img := image.NewRGBA(image.Rectangle{Max: size})
	renderForm(img, f, &l, faces)
	return img, l
}

// topEdge returns the colour in the middle of r's top row.
func topEdge(img *image.RGBA, r image.Rectangle) color.RGBA {
	return img.RGBAAt((r.Min.X+r.Max.X)/2, r.Min.Y)
}

// countColor counts the pixels of img that are exactly c.
func countColor(img *image.RGBA, c color.RGBA) int {
	n := 0
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if img.RGBAAt(x, y) == c {
				n++
			}
		}
	}
	return n
}

// TestRenderFormFocus checks the outlines of the focused field, the
// other fields and the buttons, and that a busy form shows no focus.
func TestRenderFormFocus(t *testing.T) {
	f := newConnectForm(&rdp.Options{Host: "h"})
	img, l := renderTestForm(t, f)
	checks := []struct {
		name string
		r    image.Rectangle
		want color.RGBA
	}{
		{"focused user field", l.fields[focusUser], formAccent},
		{"computer field", l.fields[focusComputer], formBorder},
		{"password field", l.fields[focusPassword], formBorder},
		{"default Connect button", l.buttons[0], formAccent},
		{"Quit button", l.buttons[1], formBorder},
	}
	for _, c := range checks {
		if got := topEdge(img, c.r); got != c.want {
			t.Errorf("%s edge = %v, want %v", c.name, got, c.want)
		}
	}
	user := l.fields[focusUser]
	if got := img.RGBAAt((user.Min.X+user.Max.X)/2, user.Min.Y+1); got != formAccent {
		t.Errorf("focused field's second border row = %v, want %v", got, formAccent)
	}

	f.busy = true
	img, l = renderTestForm(t, f)
	if got := topEdge(img, l.fields[focusUser]); got != formBorder {
		t.Errorf("busy form shows focus on the user field: %v", got)
	}
}

// TestRenderFormMessage checks the marker colour of an error and of a
// status message, and that no message box is drawn without one.
func TestRenderFormMessage(t *testing.T) {
	f := newConnectForm(&rdp.Options{})
	img, l := renderTestForm(t, f)
	if !l.msgBox.Empty() || countColor(img, formError) != 0 {
		t.Errorf("form without a message has box %v and %d error pixels",
			l.msgBox, countColor(img, formError))
	}

	f.status = "Connecting to h…"
	img, l = renderTestForm(t, f)
	if got := img.RGBAAt(l.msgBox.Min.X+1, l.msgBox.Min.Y+1); got != formAccent || l.msgBox.Empty() {
		t.Errorf("status marker = %v in box %v, want %v", got, l.msgBox, formAccent)
	}

	f.err = "Connection failed: refused."
	img, l = renderTestForm(t, f)
	if got := img.RGBAAt(l.msgBox.Min.X+1, l.msgBox.Max.Y-2); got != formError {
		t.Errorf("error marker = %v, want %v", got, formError)
	}
	if l.msgBox.Min.Y <= l.panel.Max.Y || l.msgBox.Dx() != l.panel.Dx() {
		t.Errorf("message box %v does not float under the panel %v at its width",
			l.msgBox, l.panel)
	}
}
