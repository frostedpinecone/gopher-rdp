//go:build linux

package web

import (
	"encoding/binary"
	"encoding/json"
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
// and connects to its page. The browser ends with the test.
func openBrowser(t *testing.T) *browserPage {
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
	cmd := exec.CommandContext(t.Context(), binary, "--headless", "--no-sandbox", "--disable-gpu",
		"--remote-debugging-port=0", "--user-data-dir="+filepath.Join(dir, "profile"),
		"--no-first-run", "--no-default-browser-check", "about:blank")
	cmd.Env = append(os.Environ(), "HOME="+dir, "XDG_CONFIG_HOME="+dir, "XDG_CACHE_HOME="+dir,
		"XDG_RUNTIME_DIR="+runtimeDir, "DBUS_SESSION_BUS_ADDRESS=unix:path=/dev/null")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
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
	p.call("Input.dispatchMouseEvent", map[string]any{
		"type": kind, "x": x, "y": y, "button": "left", "buttons": buttons, "clickCount": 1,
	})
}

// viewerSocket serves the viewer page and records what the page sends
// over its WebSocket, without a session behind it.
type viewerSocket struct {
	url      string
	messages chan []byte
}

// serveViewerPage starts a server for the page and its WebSocket.
func serveViewerPage(t *testing.T) *viewerSocket {
	t.Helper()
	v := &viewerSocket{messages: make(chan []byte, 256)}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writePage(w, slog.New(slog.DiscardHandler), "viewer", indexHTML)
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgradeWebSocket(w, r)
		if err != nil {
			return
		}
		defer conn.shutdown(slog.New(slog.DiscardHandler), false)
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
func (v *viewerSocket) next(t *testing.T, kind byte) []byte {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case msg := <-v.messages:
			if len(msg) > 0 && msg[0] == kind {
				return msg
			}
		case <-timeout:
			t.Fatalf("the page sent no message %#x", kind)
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

	// In Unicode mode Pause is a control key, not a character.
	openViewer(t, page, v, "unicode")
	page.key("rawKeyDown", "Pause", "Pause", 19)
	if got := v.next(t, 0x01); !slices.Equal(got, []byte{0x01, 0x1D, 0, 0x00, 0x02}) {
		t.Errorf("Pause in Unicode mode went out as %x, want Ctrl with EXTENDED1", got)
	}
}
