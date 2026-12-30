//go:build linux

package web

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image/color"
	"image/png"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// The TestPage tests load the viewer page in headless Chromium and drive
// it over the DevTools protocol. They run when GOPHER_RDP_BROWSER names a
// Chromium binary, as `just test-browser` does.

// browserPage is the page target of a headless Chromium.
type browserPage struct {
	t    *testing.T
	conn net.Conn // DevTools WebSocket of the page
	id   int
	buf  []byte
}

// openBrowser starts headless Chromium with a private profile and home,
// and connects to its page. It adds flags to the command line. The
// browser ends with the test.
func openBrowser(t *testing.T, flags ...string) *browserPage {
	t.Helper()
	binary := os.Getenv("GOPHER_RDP_BROWSER")
	if binary == "" {
		t.Skip("set GOPHER_RDP_BROWSER to a Chromium binary to run the browser tests")
	}
	dir := t.TempDir()
	runtimeDir := filepath.Join(dir, "runtime")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// The tests load only their own page, so the sandbox, which needs user
	// namespaces that a confined test shell may lack, is turned off. The
	// test's context ends Chromium before the cleanup waits for it.
	if !slices.Contains(flags, "--enable-gpu") {
		flags = append(flags, "--disable-gpu")
	}
	args := append([]string{"--headless", "--no-sandbox",
		"--remote-debugging-port=0", "--user-data-dir=" + filepath.Join(dir, "profile"),
		"--no-first-run", "--no-default-browser-check"}, flags...)
	cmd := exec.CommandContext(t.Context(), binary, append(args, "about:blank")...)
	cmd.Env = append(os.Environ(), "HOME="+dir, "XDG_CONFIG_HOME="+dir, "XDG_CACHE_HOME="+dir,
		"XDG_RUNTIME_DIR="+runtimeDir, "DBUS_SESSION_BUS_ADDRESS=unix:path=/dev/null")
	// Pdeathsig also ends it when the test is killed or times out.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Wait() // killed on purpose
	})
	port := devtoolsPort(t, filepath.Join(dir, "profile", "DevToolsActivePort"))
	page := &browserPage{t: t, buf: make([]byte, 1<<20)}
	page.conn = dialWebSocket(t, "http://127.0.0.1:"+port, pageTarget(t, port))
	t.Cleanup(func() { _ = page.conn.Close() })
	return page
}

// devtoolsPort waits for Chromium to write its DevTools port.
func devtoolsPort(t *testing.T, file string) string {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(file); err == nil {
			if port, _, ok := strings.Cut(string(data), "\n"); ok && port != "" {
				return port
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("Chromium wrote no DevTools port")
	return ""
}

// pageTarget returns the WebSocket path of the browser's page.
func pageTarget(t *testing.T, port string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1:"+port+"/json/list", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var targets []struct{ Type, WebSocketDebuggerURL string }
	if err := json.NewDecoder(resp.Body).Decode(&targets); err != nil {
		t.Fatal(err)
	}
	for _, target := range targets {
		if target.Type == "page" {
			_, path, _ := strings.Cut(strings.TrimPrefix(target.WebSocketDebuggerURL, "ws://"), "/")
			return "/" + path
		}
	}
	t.Fatalf("Chromium has no page among %+v", targets)
	return ""
}

// call sends a DevTools command and returns its result.
func (p *browserPage) call(method string, params map[string]any) json.RawMessage {
	p.t.Helper()
	p.id++
	request, err := json.Marshal(map[string]any{"id": p.id, "method": method, "params": params})
	if err != nil {
		p.t.Fatal(err)
	}
	if err := p.conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		p.t.Fatal(err)
	}
	if err := sendClientFrame(p.conn, wsText, request); err != nil {
		p.t.Fatal(err)
	}
	for {
		frame, err := readWSFrame(p.conn, p.buf, slog.New(slog.DiscardHandler))
		if err != nil {
			p.t.Fatalf("%s: %v", method, err)
		}
		var reply struct {
			ID     int
			Result json.RawMessage
			Error  *struct{ Message string }
		}
		if err := json.Unmarshal(frame, &reply); err != nil || reply.ID != p.id {
			continue // an event, or not this reply
		}
		if reply.Error != nil {
			p.t.Fatalf("%s: %s", method, reply.Error.Message)
		}
		return reply.Result
	}
}

// eval runs JavaScript in the page and decodes its value into v.
func (p *browserPage) eval(expression string, v any) {
	p.t.Helper()
	result := p.call("Runtime.evaluate", map[string]any{"expression": expression, "returnByValue": true})
	var r struct {
		Result struct{ Value json.RawMessage }
	}
	if err := json.Unmarshal(result, &r); err != nil {
		p.t.Fatal(err)
	}
	if v != nil {
		if err := json.Unmarshal(r.Result.Value, v); err != nil {
			p.t.Fatalf("%s returned %s: %v", expression, r.Result.Value, err)
		}
	}
}

// key sends a key event, such as "rawKeyDown" or "keyUp", for a
// DOM code with its key and Windows virtual-key code.
func (p *browserPage) key(kind, code, key string, virtualKey int) {
	p.t.Helper()
	p.call("Input.dispatchKeyEvent", map[string]any{
		"type": kind, "code": code, "key": key, "windowsVirtualKeyCode": virtualKey,
	})
}

// mouse sends a mouse event, such as "mousePressed", with the left
// button held or not.
func (p *browserPage) mouse(kind string, x, y float64, held bool) {
	p.t.Helper()
	buttons := 0
	if held {
		buttons = 1
	}
	p.pointer(kind, x, y, "left", buttons)
}

// pointer tells Chromium the changed button and the full held mask.
func (p *browserPage) pointer(kind string, x, y float64, button string, buttons int) {
	p.t.Helper()
	p.call("Input.dispatchMouseEvent", map[string]any{
		"type": kind, "x": x, "y": y, "button": button, "buttons": buttons, "clickCount": 1,
	})
}

// viewerSocket serves the viewer page and records what the page sends
// over its WebSocket, without a session behind it. Messages on out go
// to the page; nil closes the connection.
type viewerSocket struct {
	url      string
	queries  chan string // of the page's WebSocket addresses
	messages chan []byte
	out      chan []byte
}

// serveViewerPage attaches each tab to an already connected session.
func serveViewerPage(t *testing.T) *viewerSocket {
	t.Helper()
	return servePageWithStatus(t, []byte{wsMsgAttached, statusConnected})
}

// servePageWithStatus starts a server for the page and its WebSocket.
// Each tab gets first before the messages on out.
func servePageWithStatus(t *testing.T, first []byte) *viewerSocket {
	t.Helper()
	v := &viewerSocket{queries: make(chan string, 16), messages: make(chan []byte, 256), out: make(chan []byte, 16)}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writePage(w, slog.New(slog.DiscardHandler), "viewer", indexHTML)
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		v.queries <- r.URL.RawQuery
		conn, err := upgradeWebSocket(w, r)
		if err != nil {
			return
		}
		defer conn.shutdown(slog.New(slog.DiscardHandler), nil)
		if err := writeWSFrame(conn, first); err != nil {
			return
		}
		done := make(chan struct{})
		defer close(done)
		go func() {
			for {
				select {
				case msg := <-v.out:
					if msg == nil {
						conn.shutdown(slog.New(slog.DiscardHandler), nil)
						return
					}
					if writeWSFrame(conn, msg) != nil {
						return
					}
				case <-done:
					return
				}
			}
		}()
		buf := make([]byte, 1<<16)
		for {
			msg, err := readWSFrame(conn, buf, slog.New(slog.DiscardHandler))
			if err != nil {
				return
			}
			v.messages <- slices.Clone(msg)
		}
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	v.url = server.URL
	return v
}

// next returns the page's next message of type kind, such as 0x01 for a
// key or 0x02 for the pointer.
func (v *viewerSocket) next(t *testing.T, kinds ...byte) []byte {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case msg := <-v.messages:
			if len(msg) > 0 && slices.Contains(kinds, msg[0]) {
				return msg
			}
		case <-timeout:
			t.Fatalf("the page sent no message of types %#x", kinds)
			return nil
		}
	}
}

// openViewer loads the viewer page at 320×240 in a keyboard mode,
// "scancode" or "unicode", and waits for its WebSocket; it returns the
// canvas's rectangle in the page.
func openViewer(t *testing.T, page *browserPage, v *viewerSocket, keyboard string) (left, top float64) {
	t.Helper()
	page.call("Page.navigate", map[string]any{"url": v.url + "/?w=320&h=240&kb=" + keyboard + "&nodpr=1"})
	v.next(t, 0x0D) // the renderer report the page sends on open
	waitFor(t, page, `document.getElementById("overlay").classList.contains("hidden")`)
	var rect struct{ Left, Top float64 }
	page.eval("(function(r){return {left: r.left, top: r.top}})(document.querySelector('canvas').getBoundingClientRect())", &rect)
	return rect.Left, rect.Top
}

// pointerFlags returns a pointer message's position and flags.
func pointerFlags(msg []byte) (x, y int, flags uint16) {
	return int(binary.LittleEndian.Uint16(msg[1:])), int(binary.LittleEndian.Uint16(msg[3:])),
		binary.LittleEndian.Uint16(msg[5:])
}

// TestPageReleasesHeldInput taps Shift, holds Ctrl and the left
// button, drags, and then takes focus away from the page. The drag's move
// carries no button flag, and focus loss releases Ctrl and the button in
// the session, but not Shift, which was already released.
func TestPageReleasesHeldInput(t *testing.T) {
	page := openBrowser(t)
	v := serveViewerPage(t)
	left, top := openViewer(t, page, v, "scancode")

	page.key("rawKeyDown", "ShiftLeft", "Shift", 16)
	page.key("keyUp", "ShiftLeft", "Shift", 16)
	if down, up := v.next(t, 0x01), v.next(t, 0x01); !slices.Equal(down, []byte{0x01, 0x2A, 0, 0, 0}) ||
		!slices.Equal(up, []byte{0x01, 0x2A, 0, 0, 0x80}) {
		t.Fatalf("the Shift tap went out as %x and %x", down, up)
	}
	page.key("rawKeyDown", "ControlLeft", "Control", 17)
	if got := v.next(t, 0x01); !slices.Equal(got, []byte{0x01, 0x1D, 0, 0, 0}) {
		t.Fatalf("Ctrl went out as %x", got)
	}
	page.mouse("mousePressed", left+40, top+30, true)
	if x, y, flags := pointerFlags(v.next(t, 0x02)); x != 40 || y != 30 || flags != 0x9000 {
		t.Fatalf("the press went out as (%d, %d) %#x, want (40, 30) 0x9000", x, y, flags)
	}
	page.mouse("mouseMoved", left+60, top+50, true)
	if x, y, flags := pointerFlags(v.next(t, 0x02)); x != 60 || y != 50 || flags != 0x0800 {
		t.Fatalf("the drag's move went out as (%d, %d) %#x, want (60, 50) with PTRFLAGS_MOVE only", x, y, flags)
	}

	page.eval("window.dispatchEvent(new Event('blur'))", nil)
	if got := v.next(t, 0x01); !slices.Equal(got, []byte{0x01, 0x1D, 0, 0, 0x80}) {
		t.Errorf("focus loss released the key as %x, want Ctrl released", got)
	}
	if x, y, flags := pointerFlags(v.next(t, 0x02)); x != 60 || y != 50 || flags != 0x1000 {
		t.Errorf("focus loss released the button as (%d, %d) %#x, want (60, 50) 0x1000", x, y, flags)
	}
}

// TestPageReleaseOutsideCanvas releases the left button beyond the
// canvas's corner: the captured pointer still reports the release, at
// the nearest desktop position.
func TestPageReleaseOutsideCanvas(t *testing.T) {
	page := openBrowser(t)
	v := serveViewerPage(t)
	left, top := openViewer(t, page, v, "scancode")

	page.mouse("mousePressed", left+40, top+30, true)
	v.next(t, 0x02)
	page.mouse("mouseReleased", left+500, top+400, false)
	for {
		x, y, flags := pointerFlags(v.next(t, 0x02))
		if flags == 0x0800 {
			continue // a move on the way out
		}
		if x != 319 || y != 239 || flags != 0x1000 {
			t.Errorf("the release went out as (%d, %d) %#x, want (319, 239) 0x1000", x, y, flags)
		}
		return
	}
}

// TestPageHarness is the control for the browser tests: the page
// answers JavaScript, so a missing message means the page did not send it.
func TestPageHarness(t *testing.T) {
	page := openBrowser(t)
	var sum int
	page.eval("1 + 2", &sum)
	if sum != 3 {
		t.Fatalf("the page computed %d", sum)
	}
}

// TestPageKeys presses and releases the ISO, Brazilian and Japanese keys
// and Pause. Each extra key goes out with its scancode; Pause goes once,
// as Ctrl with KBDFLAGS_EXTENDED1, and its release sends nothing, so the
// next key message is the final A's.
func TestPageKeys(t *testing.T) {
	page := openBrowser(t)
	v := serveViewerPage(t)
	openViewer(t, page, v, "scancode")
	for _, k := range []struct {
		code, key  string
		virtualKey int
		scancode   byte
	}{
		{"IntlBackslash", "<", 226, 0x56},
		{"IntlRo", "/", 193, 0x73},
		{"IntlYen", "\\", 220, 0x7D},
	} {
		page.key("rawKeyDown", k.code, k.key, k.virtualKey)
		page.key("keyUp", k.code, k.key, k.virtualKey)
		if down, up := v.next(t, 0x01), v.next(t, 0x01); !slices.Equal(down, []byte{0x01, k.scancode, 0, 0, 0}) ||
			!slices.Equal(up, []byte{0x01, k.scancode, 0, 0, 0x80}) {
			t.Errorf("%s went out as %x and %x, want scancode %#x", k.code, down, up, k.scancode)
		}
	}
	page.key("rawKeyDown", "Pause", "Pause", 19)
	page.key("keyUp", "Pause", "Pause", 19)
	page.key("rawKeyDown", "KeyA", "a", 65)
	if got := v.next(t, 0x01); !slices.Equal(got, []byte{0x01, 0x1D, 0, 0x00, 0x02}) {
		t.Errorf("Pause went out as %x, want Ctrl with EXTENDED1", got)
	}
	if got := v.next(t, 0x01); !slices.Equal(got, []byte{0x01, 0x1E, 0, 0, 0}) {
		t.Errorf("after Pause the page sent %x, want the A press", got)
	}
	// With Ctrl held, Pause goes as Break, the extended scancode 0x46
	// pressed and released at once; its release sends nothing.
	page.key("rawKeyDown", "ControlLeft", "Control", 17)
	page.key("rawKeyDown", "Pause", "Cancel", 3)
	page.key("keyUp", "Pause", "Cancel", 3)
	page.key("keyUp", "ControlLeft", "Control", 17)
	for _, want := range [][]byte{{0x01, 0x1D, 0, 0, 0}, {0x01, 0x46, 0, 0, 0x01}, {0x01, 0x46, 0, 0, 0x81}, {0x01, 0x1D, 0, 0, 0x80}} {
		if got := v.next(t, 0x01); !slices.Equal(got, want) {
			t.Errorf("Ctrl+Pause went out with %x, want %x", got, want)
		}
	}

	// In Unicode mode Pause is a control key, not a character.
	openViewer(t, page, v, "unicode")
	page.key("rawKeyDown", "Pause", "Pause", 19)
	if got := v.next(t, 0x01); !slices.Equal(got, []byte{0x01, 0x1D, 0, 0x00, 0x02}) {
		t.Errorf("Pause in Unicode mode went out as %x, want Ctrl with EXTENDED1", got)
	}
}

// TestPageLockKeys checks when the page sends the lock keys, as
// [0x08][toggle flags]: with the first input event of a connection and
// of a reconnect, and with the first after the tab regains focus when
// they changed meanwhile. A Synchronize event releases every key and
// button on the server, so after a reconnect's the page presses the held
// ones again. The test sets the lock keys an event reports, which CDP
// cannot.
func TestPageLockKeys(t *testing.T) {
	page := openBrowser(t)
	v := serveViewerPage(t)
	left, top := openViewer(t, page, v, "scancode")
	page.eval(`window.testLocks = {NumLock: true, ScrollLock: true};
		KeyboardEvent.prototype.getModifierState = MouseEvent.prototype.getModifierState =
			function(k) { return !!window.testLocks[k]; }`, nil)
	tapA := func() {
		page.key("rawKeyDown", "KeyA", "a", 65)
		page.key("keyUp", "KeyA", "a", 65)
	}
	tapCaps := func() {
		page.key("rawKeyDown", "CapsLock", "CapsLock", 20)
		page.key("keyUp", "CapsLock", "CapsLock", 20)
	}
	expect := func(what string, want ...[]byte) {
		t.Helper()
		for _, w := range want {
			if got := v.next(t, 0x01, 0x02, 0x08); !slices.Equal(got, w) {
				t.Fatalf("%s: the page sent %x, want %x", what, got, w)
			}
		}
	}
	refocus := func(change string) {
		page.eval("window.dispatchEvent(new Event('blur')); "+change+"; window.dispatchEvent(new Event('focus'))", nil)
	}
	aDown, aUp := []byte{0x01, 0x1E, 0, 0, 0}, []byte{0x01, 0x1E, 0, 0, 0x80}
	capsDown, capsUp := []byte{0x01, 0x3A, 0, 0, 0}, []byte{0x01, 0x3A, 0, 0, 0x80}

	tapA()
	expect("first event", []byte{0x08, 0x03}, aDown, aUp)
	// Caps Lock pressed in the tab goes as a key; its own event and the
	// next ones send no lock keys.
	page.eval(`window.testLocks.CapsLock = true`, nil)
	tapCaps()
	tapA()
	expect("Caps Lock in the tab", capsDown, capsUp, aDown, aUp)
	// Focus returning without a change sends none; with Num Lock turned
	// off elsewhere, the states go before the first event.
	refocus("")
	tapA()
	refocus("window.testLocks.NumLock = false")
	tapA()
	expect("focus", aDown, aUp, []byte{0x08, 0x05}, aDown, aUp)
	// A lock key pressed first after focus returns goes as a key alone,
	// even when its event reports the state after the press; the next
	// event sends the states.
	refocus("")
	page.eval(`window.testLocks.CapsLock = false`, nil)
	tapCaps()
	tapA()
	expect("Caps Lock first", capsDown, capsUp, []byte{0x08, 0x01}, aDown, aUp)
	// After a reconnect the next event sends them, though unchanged, and
	// Shift and the left button, held through it, go again.
	page.key("rawKeyDown", "ShiftLeft", "Shift", 16)
	page.mouse("mousePressed", left+40, top+30, true)
	// The overlay shows while the session reconnects; once it hides
	// again, the page has taken the status.
	for _, status := range []byte{1, 0} {
		v.out <- []byte{0x0E, status}
		waitFor(t, page, fmt.Sprintf("document.getElementById('overlay').classList.contains('hidden') === %t", status == 0))
	}
	tapA()
	shift, press := []byte{0x01, 0x2A, 0, 0, 0}, []byte{0x02, 40, 0, 30, 0, 0x00, 0x90}
	expect("reconnect", shift, press, []byte{0x08, 0x01}, shift, press, aDown, aUp)
}

// TestPageWheel dispatches wheel events at the canvas and checks the
// steps the page sends, as [0x03][x][y][steps:i16][horizontal], positive
// up and right: 100 pixels, 3 lines or a page make a step, fractions
// wait until they add up to one, and a change of direction drops them.
func TestPageWheel(t *testing.T) {
	page := openBrowser(t)
	v := serveViewerPage(t)
	left, top := openViewer(t, page, v, "scancode")
	for _, w := range []struct {
		deltaX, deltaY float64
		mode           int
		want           []int // steps, and 1 for horizontal; none for no message
	}{
		{0, 500, 0, []int{-5, 0}},
		{0, -30, 0, nil}, {0, -30, 0, nil}, {0, -30, 0, nil},
		{0, -30, 0, []int{1, 0}},
		{0, 90, 0, nil}, // drops the 20 pixels left over upward
		{0, 10, 0, []int{-1, 0}},
		{0, 3, 1, []int{-1, 0}},
		{0, -2, 2, []int{2, 0}},
		// Ten tenths add up to just under one in floating point.
		{0, -10, 0, nil}, {0, -10, 0, nil}, {0, -10, 0, nil}, {0, -10, 0, nil}, {0, -10, 0, nil},
		{0, -10, 0, nil}, {0, -10, 0, nil}, {0, -10, 0, nil}, {0, -10, 0, nil},
		{0, -10, 0, []int{1, 0}},
		{0, -5000000, 0, []int{32767, 0}}, // as many steps as 16 bits hold
		{100, 0, 0, []int{1, 1}},
		{-250, 0, 0, []int{-2, 1}},
	} {
		page.eval(fmt.Sprintf(`document.querySelector('canvas').dispatchEvent(new WheelEvent('wheel',
			{deltaX: %v, deltaY: %v, deltaMode: %d, clientX: %v, clientY: %v, bubbles: true, cancelable: true}))`,
			w.deltaX, w.deltaY, w.mode, left+40, top+30), nil)
		if w.want == nil {
			continue
		}
		got := v.next(t, 0x03)
		steps := int(int16(binary.LittleEndian.Uint16(got[5:7])))
		if want := []byte{0x03, 40, 0, 30, 0}; !slices.Equal(got[:5], want) || steps != w.want[0] || int(got[7]) != w.want[1] {
			t.Fatalf("wheel %v,%v in mode %d went out as %x, want %d steps, horizontal %d",
				w.deltaX, w.deltaY, w.mode, got, w.want[0], w.want[1])
		}
	}
}

// TestPageText types in Unicode mode and checks the UTF-16 units the
// page sends, each pressed and released: an emoji key as its surrogate
// pair, a dead key's composition, which needs the hidden text field's
// focus, and text a mobile keyboard inserts. The dead key itself sends
// nothing and keeps its default, so that the composition can start.
func TestPageText(t *testing.T) {
	page := openBrowser(t)
	v := serveViewerPage(t)
	left, top := openViewer(t, page, v, "unicode")
	expectUnits := func(what string, units ...uint16) {
		t.Helper()
		for _, u := range units {
			for _, flags := range []byte{0x00, 0x80} {
				want := []byte{0x06, byte(u), byte(u >> 8), 0, flags}
				if got := v.next(t, 0x01, 0x06); !slices.Equal(got, want) {
					t.Fatalf("%s: the page sent %x, want %x", what, got, want)
				}
			}
		}
	}
	activeID := func() string {
		var id string
		page.eval(`document.activeElement.id`, &id)
		return id
	}
	if id := activeID(); id != "text-input" {
		t.Fatalf("after loading, the focus is on %q, want the text field", id)
	}
	page.key("rawKeyDown", "", "\U0001F600", 0)
	page.key("keyUp", "", "\U0001F600", 0)
	expectUnits("emoji key", 0xD83D, 0xDE00)

	page.eval(`window.addEventListener("keydown", function(e) { window.testPrevented = e.defaultPrevented; })`, nil)
	for _, key := range []string{"Dead", "Process"} {
		page.key("rawKeyDown", "BracketLeft", key, 219)
		var prevented bool
		page.eval(`window.testPrevented`, &prevented)
		if prevented {
			t.Errorf("the page cancelled the %s key, which stops its composition", key)
		}
		page.key("keyUp", "BracketLeft", key, 219)
	}
	// A key pressed during the composition is the input method's; only
	// the composed text goes.
	page.call("Input.imeSetComposition", map[string]any{"text": "\u00b4", "selectionStart": 1, "selectionEnd": 1})
	page.key("rawKeyDown", "KeyE", "e", 69)
	page.key("keyUp", "KeyE", "e", 69)
	page.call("Input.imeSetComposition", map[string]any{"text": "\u00e9", "selectionStart": 1, "selectionEnd": 1})
	page.call("Input.insertText", map[string]any{"text": "\u00e9"})
	expectUnits("composed text", 0x00E9)
	fieldValue := func() string {
		var value string
		page.eval(`document.getElementById("text-input").value`, &value)
		return value
	}
	if value := fieldValue(); value != "" {
		t.Errorf("after the composition the text field kept %q", value)
	}
	page.call("Input.insertText", map[string]any{"text": "\u017e\U0001F600"})
	expectUnits("inserted text", 0x017E, 0xD83D, 0xDE00)
	if value := fieldValue(); value != "" {
		t.Errorf("after inserted text the text field kept %q", value)
	}

	// A click on the screen gives the focus back to the text field.
	page.eval(`document.getElementById("text-input").blur()`, nil)
	page.mouse("mousePressed", left+40, top+30, true)
	page.mouse("mouseReleased", left+40, top+30, false)
	if id := activeID(); id != "text-input" {
		t.Errorf("after a click, the focus is on %q, want the text field", id)
	}

	// Scancode mode sends keys, not text, and has no text field.
	openViewer(t, page, v, "scancode")
	var exists bool
	page.eval(`document.getElementById("text-input") !== null`, &exists)
	if exists {
		t.Error("scancode mode has the text field")
	}
}

// TestPageAltGr checks when Right Alt, AltGr on many layouts, reaches the
// session in Unicode mode: not with a character or dead key typed with
// it, but before a key or button that goes with it, until the next typed
// character, and as a tap when nothing else was pressed. A tab that loses
// the focus releases it. In scancode mode it goes at once.
func TestPageAltGr(t *testing.T) {
	page := openBrowser(t)
	v := serveViewerPage(t)
	left, top := openViewer(t, page, v, "unicode")
	altDown, altUp := []byte{0x01, 0x38, 0, 0, 0x01}, []byte{0x01, 0x38, 0, 0, 0x81}
	leftDown, leftUp := []byte{0x01, 0x4B, 0, 0, 0x01}, []byte{0x01, 0x4B, 0, 0, 0x81}
	atDown, atUp := []byte{0x06, '@', 0, 0, 0}, []byte{0x06, '@', 0, 0, 0x80}
	expect := func(what string, want ...[]byte) {
		t.Helper()
		for _, w := range want {
			if got := v.next(t, 0x01, 0x06); !slices.Equal(got, w) {
				t.Fatalf("%s: the page sent %x, want %x", what, got, w)
			}
		}
	}
	alt := func(kind string) { page.key(kind, "AltRight", "AltGraph", 18) }
	tap := func(code, key string, keyCode int) {
		page.key("rawKeyDown", code, key, keyCode)
		page.key("keyUp", code, key, keyCode)
	}
	alt("rawKeyDown")
	alt("rawKeyDown") // held keys repeat
	tap("KeyV", "@", 86)
	alt("keyUp")
	alt("rawKeyDown")
	tap("BracketLeft", "Dead", 219)
	alt("keyUp")
	tap("KeyV", "@", 86)
	expect("AltGr+V, AltGr with a dead key, V", atDown, atUp, atDown, atUp)

	alt("rawKeyDown")
	alt("keyUp")
	expect("a tap of Right Alt", altDown, altUp)

	alt("rawKeyDown")
	tap("ArrowLeft", "ArrowLeft", 37)
	tap("KeyV", "@", 86)
	alt("keyUp")
	expect("Right Alt+Left, then AltGr+V", altDown, leftDown, leftUp, altUp, atDown, atUp)

	alt("rawKeyDown")
	page.mouse("mousePressed", left+40, top+30, true)
	page.mouse("mouseReleased", left+40, top+30, false)
	alt("keyUp")
	for _, want := range [][]byte{altDown, {0x02, 40, 0, 30, 0, 0x00, 0x90}, {0x02, 40, 0, 30, 0, 0x00, 0x10}, altUp} {
		got := v.next(t, 0x01, 0x02)
		if got[0] == 0x02 && got[6] == 0x08 {
			got = v.next(t, 0x01, 0x02) // the pointer's move to the click
		}
		if !slices.Equal(got, want) {
			t.Fatalf("Right Alt and a click: the page sent %x, want %x", got, want)
		}
	}

	alt("rawKeyDown")
	tap("ArrowLeft", "ArrowLeft", 37)
	page.eval(`window.dispatchEvent(new Event("blur"))`, nil)
	tap("ArrowLeft", "ArrowLeft", 37) // Right Alt went up in another window
	expect("losing the focus", altDown, leftDown, leftUp, altUp, leftDown, leftUp)

	openViewer(t, page, v, "scancode")
	alt("rawKeyDown")
	expect("scancode mode", altDown)
}

// TestPageClipboardPaste checks that pasting unchanged remote or local
// text sends only KeyV without clobbering the remote clipboard, while
// pasting new local text sends 0x05 before KeyV.
func TestPageClipboardPaste(t *testing.T) {
	page := openBrowser(t)
	v := serveViewerPage(t)
	openViewer(t, page, v, "scancode")

	dispatchPaste := func(text string) {
		t.Helper()
		expr := fmt.Sprintf(`(function(){
			var dt = new DataTransfer();
			dt.setData("text/plain", %q);
			document.dispatchEvent(new ClipboardEvent("paste", {clipboardData: dt, cancelable: true}));
		})()`, text)
		page.eval(expr, nil)
	}

	// Deliver remote clipboard text "remote". The page takes messages in
	// order, so once the reconnect overlay that follows shows and hides
	// again, it has taken the text.
	v.out <- append([]byte{0x05}, "remote"...)
	for _, status := range []byte{1, 0} {
		v.out <- []byte{0x0E, status}
		waitFor(t, page, fmt.Sprintf("document.getElementById('overlay').classList.contains('hidden') === %t", status == 0))
	}

	// Remote-to-remote paste of "remote" sends only KeyV, not 0x05.
	dispatchPaste("remote")
	if got := v.next(t, 0x01, 0x05); !slices.Equal(got, []byte{0x01, 0x2F, 0, 0, 0}) {
		t.Fatalf("remote-to-remote paste sent %x, want KeyV only", got)
	}

	// New local text sends 0x05 then KeyV.
	dispatchPaste("local-new")
	if got := v.next(t, 0x01, 0x05); string(got) != "\x05local-new" {
		t.Fatalf("new local paste first sent %q, want 0x05 local-new", got)
	}
	if got := v.next(t, 0x01, 0x05); !slices.Equal(got, []byte{0x01, 0x2F, 0, 0, 0}) {
		t.Fatalf("new local paste second sent %x, want KeyV", got)
	}

	// Repeating the same local text sends only KeyV.
	dispatchPaste("local-new")
	if got := v.next(t, 0x01, 0x05); !slices.Equal(got, []byte{0x01, 0x2F, 0, 0, 0}) {
		t.Fatalf("repeated local paste sent %x, want KeyV only", got)
	}
}

// TestPageBackForward clicks the back and forward buttons on the screen:
// each goes as [0x0A][x][y][flags], PTRXFLAGS_BUTTON1 (back) or 2
// (forward) with PTRXFLAGS_DOWN (0x8000) for the press, and the browser
// stays on the viewer instead of going back to the page before it or
// forward. Focus loss releases a held one.
func TestPageBackForward(t *testing.T) {
	page := openBrowser(t)
	v := serveViewerPage(t)
	page.call("Page.navigate", map[string]any{"url": "data:text/html,<p>earlier page</p>"})
	left, top := openViewer(t, page, v, "scancode")
	page.eval(`window.testMarker = 1`, nil)
	press := func(kind, button string, buttons int) {
		page.pointer(kind, left+40, top+30, button, buttons)
	}
	expect := func(what string, want []byte) {
		t.Helper()
		if got := v.next(t, 0x0A); !slices.Equal(got, want) {
			t.Fatalf("%s went out as %x, want %x", what, got, want)
		}
	}
	for _, b := range []struct {
		name    string
		buttons int
		flag    byte
	}{{"back", 8, 0x01}, {"forward", 16, 0x02}} {
		press("mousePressed", b.name, b.buttons)
		press("mouseReleased", b.name, 0)
		expect(b.name+"'s press", []byte{0x0A, 40, 0, 30, 0, b.flag, 0x80})
		expect(b.name+"'s release", []byte{0x0A, 40, 0, 30, 0, b.flag, 0x00})
	}
	page.call("Runtime.evaluate", map[string]any{"expression": "new Promise(r => setTimeout(r, 500))", "awaitPromise": true})
	var marker int
	page.eval(`window.testMarker || 0`, &marker)
	if marker != 1 {
		t.Fatal("the browser left the viewer on the back or forward button")
	}

	press("mousePressed", "back", 8)
	expect("the held back button", []byte{0x0A, 40, 0, 30, 0, 0x01, 0x80})
	page.eval("window.dispatchEvent(new Event('blur'))", nil)
	expect("the back button's release on focus loss", []byte{0x0A, 40, 0, 30, 0, 0x01, 0x00})
}

// TestPageCursorHotspot gives the page a pointer shape on a screen with a
// device pixel ratio of 2, then the default pointer and the shape again
// from the page's cache. Each time the canvas's cursor names the shape's
// own hotspot: CSS reads it in the image's pixels.
func TestPageCursorHotspot(t *testing.T) {
	page := openBrowser(t)
	v := serveViewerPage(t)
	page.call("Emulation.setDeviceMetricsOverride", map[string]any{
		"width": 640, "height": 480, "deviceScaleFactor": 2, "mobile": false,
	})
	page.call("Page.navigate", map[string]any{"url": v.url + "/?w=320&h=240&kb=scancode"})
	v.next(t, 0x0D) // the renderer report the page sends on open
	var ratio float64
	page.eval("window.devicePixelRatio", &ratio)
	if ratio != 2 {
		t.Fatalf("the page's devicePixelRatio is %v, want 2", ratio)
	}

	const w, h = 32, 32
	pixels := make([]byte, w*h*4)
	for i := 3; i < len(pixels); i += 4 {
		pixels[i] = 0xFF // opaque black
	}
	v.out <- cursorMessage(&rdp.PointerUpdate{
		Type: rdp.PointerShape, CacheIndex: 3, HotSpotX: 12, HotSpotY: 21, Width: w, Height: h, Data: pixels,
	})
	expectCursor(t, page, " 12 21, auto")
	v.out <- cursorMessage(&rdp.PointerUpdate{Type: rdp.PointerDefault})
	expectCursor(t, page, "default")
	v.out <- cursorMessage(&rdp.PointerUpdate{Type: rdp.PointerCached, CacheIndex: 3})
	expectCursor(t, page, " 12 21, auto")
}

// expectCursor waits until the canvas's CSS cursor ends with want after
// its image's url(...), or is want when it has no image.
func expectCursor(t *testing.T, page *browserPage, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var cursor string
		page.eval("document.querySelector('canvas').style.cursor", &cursor)
		got := cursor[strings.LastIndex(cursor, ")")+1:]
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the canvas's cursor ends with %q, want %q", got, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// resizePage drives a viewer page whose window changes size, and reads
// what the page shows.
type resizePage struct {
	*browserPage
	socket *viewerSocket
}

// recordQueries keeps the page's latest media query for its scale.
const recordQueries = `
	const matchMedia = window.matchMedia;
	window.matchMedia = function(query) {
		return window.scaleQuery = matchMedia.call(window, query);
	};
`

// TestPageResize resizes the window of a page that draws with Canvas 2D
// and one that draws with WebGL. Until the session confirms a size, the
// page keeps its last frame and the pointer positions on it. It then
// takes the confirmed size, also when that is not the one it asked for.
func TestPageResize(t *testing.T) {
	for _, tt := range []struct {
		renderer string
		flags    []string
	}{
		{"2d", nil},
		{"webgl2", []string{"--use-angle=swiftshader", "--enable-unsafe-swiftshader"}},
	} {
		t.Run(tt.renderer, func(t *testing.T) {
			p := resizePage{openBrowser(t, tt.flags...), serveViewerPage(t)}
			p.window(320, 240, 1)
			p.call("Page.enable", nil)
			p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": recordQueries})
			p.call("Page.navigate", map[string]any{"url": p.socket.url + "/?w=320&h=240&kb=scancode"})
			p.socket.next(t, 0x0D) // the renderer report the page sends on open
			waitFor(t, p.browserPage, "!!document.querySelector('canvas').getContext('"+tt.renderer+"')")
			red, green := color.RGBA{R: 255, A: 255}, color.RGBA{G: 255, A: 255}
			p.paint(300, 200, red)
			p.expectFrame(302, 202, red, 302, 202)

			// Without an answer, each new size is requested once.
			p.window(400, 300, 1)
			p.expectRequest(400, 300)
			p.expectFrame(302, 202, red, 302, 202)
			p.window(360, 260, 1)
			p.expectRequest(360, 260)
			p.expectFrame(302, 202, red, 302, 202)
			// The session may still take either size, so the first one is
			// requested again.
			p.window(320, 240, 1)
			p.expectRequest(320, 240)
			p.expectFrame(302, 202, red, 302, 202)

			// The session takes another size than the page asked for.
			p.window(500, 400, 1)
			p.expectRequest(500, 400)
			p.confirm(480, 380)
			p.eval("window.dispatchEvent(new Event('resize'))", nil)
			p.quiet("at a window size the session turned down")
			p.paint(470, 370, green)
			p.expectFrame(472, 372, green, 472, 372)
			p.expectFrame(302, 202, color.RGBA{A: 255}, 302, 202)
			// The same size again, as after a reconnect, keeps the frame.
			p.confirm(480, 380)
			p.socket.out <- []byte{0x0E, 1}
			waitFor(t, p.browserPage, "document.getElementById('overlay-title').textContent === 'Reconnecting'")
			p.socket.out <- []byte{0x0E, 0}
			p.expectFrame(472, 372, green, 472, 372)

			// Another scale changes the size of the frame on the page, not
			// the session's position under the pointer.
			p.scale(500, 400, 2)
			p.expectRequest(1000, 800)
			p.expectFrame(236, 186, green, 472, 372)
			p.confirm(1000, 800)
			p.paint(900, 700, red)
			p.expectFrame(451, 351, red, 902, 702)
			p.scale(500, 400, 1)
			p.expectRequest(500, 400)
		})
	}
}

// TestPageResizeReconnecting resizes the window twice while the session
// is reconnecting, when it takes no input. The page asks for the last
// size once the session is back.
func TestPageResizeReconnecting(t *testing.T) {
	p := resizePage{openBrowser(t), serveViewerPage(t)}
	p.window(320, 240, 1)
	p.call("Page.navigate", map[string]any{"url": p.socket.url + "/?w=320&h=240&kb=scancode"})
	p.socket.next(t, 0x0D)
	p.socket.out <- []byte{0x0E, 1}
	waitFor(t, p.browserPage, "document.getElementById('overlay-title').textContent === 'Reconnecting'")
	p.window(400, 300, 1)
	p.quiet("while reconnecting")
	p.window(360, 260, 1)
	p.quiet("while reconnecting")
	p.socket.out <- []byte{0x0E, 0}
	p.expectRequest(360, 260)
	// A connection lost again, at the size it had, asks for nothing new.
	p.socket.out <- []byte{0x0E, 1}
	p.socket.out <- []byte{0x0E, 0}
	p.quiet("after a second reconnect")
}

// window gives the page's window a size in CSS pixels and a scale.
func (p resizePage) window(width, height, scale int) {
	p.t.Helper()
	p.call("Emulation.setDeviceMetricsOverride", map[string]any{
		"width": width, "height": height, "deviceScaleFactor": scale, "mobile": false,
	})
}

// scale changes the scale of a window that keeps its size in CSS pixels.
// Headless Chromium applies it without an event, so this sends the one
// that browsers give the page's media query once it stops matching.
func (p resizePage) scale(width, height, scale int) {
	p.t.Helper()
	p.window(width, height, scale)
	var stale bool
	p.eval(`(q => { const stale = !q.matches; q.dispatchEvent(new Event("change")); return stale; })(window.scaleQuery)`, &stale)
	if !stale {
		p.t.Fatalf("the page watches a scale that still matches at scale %d", scale)
	}
}

// expectRequest checks that the page asks for a w×h session, once.
func (p resizePage) expectRequest(w, h uint16) {
	p.t.Helper()
	want := binary.LittleEndian.AppendUint16([]byte{0x04}, w)
	want = binary.LittleEndian.AppendUint16(want, h)
	if got := p.socket.next(p.t, 0x04); !bytes.Equal(got, want) {
		p.t.Fatalf("the page requested % x, want % x", got, want)
	}
	p.quiet(fmt.Sprintf("after its request for %dx%d", w, h))
}

// quiet checks that the page requests no size for well over the 200 ms
// that it waits for a window to settle.
func (p resizePage) quiet(when string) {
	p.t.Helper()
	timeout := time.After(500 * time.Millisecond)
	for {
		select {
		case msg := <-p.socket.messages:
			if msg[0] == 0x04 {
				p.t.Fatalf("%s, the page requested % x", when, msg)
			}
		case <-timeout:
			return
		}
	}
}

// confirm tells the page that the session has size w×h, and waits until
// the page has it.
func (p resizePage) confirm(w, h uint16) {
	p.t.Helper()
	msg := binary.LittleEndian.AppendUint16([]byte{0x04}, w)
	p.socket.out <- binary.LittleEndian.AppendUint16(msg, h)
	waitFor(p.t, p.browserPage, fmt.Sprintf("(c => c.width === %d && c.height === %d)(document.querySelector('canvas'))", w, h))
}

// paint draws a square of 8×8 pixels at (x, y) in the session.
func (p resizePage) paint(x, y uint16, c color.RGBA) {
	p.t.Helper()
	msg := []byte{0x01}
	for _, v := range []uint16{x, y, 8, 8} {
		msg = binary.LittleEndian.AppendUint16(msg, v)
	}
	p.socket.out <- append(msg, bytes.Repeat([]byte{c.R, c.G, c.B, c.A}, 64)...)
}

// expectFrame waits until the page shows a colour at (cssX, cssY) in CSS
// pixels, and checks that the pointer there is at (x, y) in the session.
func (p resizePage) expectFrame(cssX, cssY int, want color.RGBA, x, y int) {
	p.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for got := p.shown(cssX, cssY); got != want; got = p.shown(cssX, cssY) {
		if time.Now().After(deadline) {
			p.t.Fatalf("the page shows %v at (%d,%d), want %v", got, cssX, cssY, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
	p.mouse("mouseMoved", float64(cssX), float64(cssY), false)
	if gotX, gotY, _ := pointerFlags(p.socket.next(p.t, 0x02)); gotX != x || gotY != y {
		p.t.Fatalf("the pointer at (%d,%d) is at (%d,%d) in the session, want (%d,%d)", cssX, cssY, gotX, gotY, x, y)
	}
}

// shown returns the colour that the page shows at a position in CSS
// pixels, read from a screenshot because WebGL discards what it drew.
func (p resizePage) shown(x, y int) color.RGBA {
	p.t.Helper()
	var shot struct{ Data []byte }
	raw := p.call("Page.captureScreenshot", map[string]any{
		"format": "png", "clip": map[string]any{"x": x, "y": y, "width": 1, "height": 1, "scale": 1},
	})
	if err := json.Unmarshal(raw, &shot); err != nil {
		p.t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(shot.Data))
	if err != nil {
		p.t.Fatal(err)
	}
	r, g, b, a := img.At(0, 0).RGBA()
	return color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: uint8(a >> 8)}
}

// waitFor waits until a JavaScript expression in the page is true.
func waitFor(t *testing.T, page *browserPage, expression string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var ok bool
		// Right after a navigation the page can lack the elements that the
		// expression names.
		page.eval("(() => { try { return "+expression+"; } catch { return false; } })()", &ok)
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s stayed false", expression)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
