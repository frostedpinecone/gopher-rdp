//go:build linux

package web

import (
	"encoding/json"
	"image/color"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
)

// dialogEdges are the colours of the bar along a dialog's left edge.
const (
	edgeAccent = "rgb(61, 174, 233)"
	edgeError  = "rgb(218, 68, 83)"
	edgePlain  = "rgb(77, 81, 86)"
)

// expectDialog waits until the page shows a dialog with the title and
// text, and checks its edge and that it fits the window. With
// GOPHER_RDP_SCREENSHOTS naming a directory it saves a picture there.
func expectDialog(t *testing.T, page *browserPage, name, title, text, edge string) {
	t.Helper()
	quote := func(s string) string {
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	waitFor(t, page, `(d => !!d && d.offsetWidth > 0 && d.querySelector("h1").textContent === `+quote(title)+
		` && d.querySelector("p").textContent === `+quote(text)+`)(document.querySelector(".dialog"))`)
	var got struct {
		Left, Top, Right, Bottom, Width, Height float64
		Edge, Panel, Size, Title                string
		Overflow                                bool
	}
	page.eval(`(() => {
		const d = document.querySelector(".dialog"), r = d.getBoundingClientRect(), s = getComputedStyle(d);
		return {Left: r.left, Top: r.top, Right: r.right, Bottom: r.bottom, Width: innerWidth, Height: innerHeight,
			Edge: s.borderLeftColor, Panel: s.backgroundColor, Size: s.fontSize, Title: getComputedStyle(d.querySelector("h1")).fontSize,
			Overflow: [d, ...d.querySelectorAll("*")].some(e => e.scrollWidth > e.clientWidth + 1 && e.clientWidth > 0)};
	})()`, &got)
	if got.Left < 0 || got.Top < 0 || got.Right > got.Width || got.Bottom > got.Height || got.Overflow {
		t.Errorf("%s: the dialog does not fit: %+v", name, got)
	}
	if got.Edge != edge || got.Panel != "rgb(41, 44, 48)" || got.Size != "13.3333px" || got.Title != "17.3333px" {
		t.Errorf("%s: the dialog has another look: %+v, want edge %s", name, got, edge)
	}
	page.saveScreenshot(name)
}

// saveScreenshot saves the page's picture if GOPHER_RDP_SCREENSHOTS names
// a directory for it.
func (p *browserPage) saveScreenshot(name string) {
	p.t.Helper()
	dir := os.Getenv("GOPHER_RDP_SCREENSHOTS")
	if dir == "" {
		return
	}
	var shot struct{ Data []byte }
	if err := json.Unmarshal(p.call("Page.captureScreenshot", map[string]any{"format": "png"}), &shot); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".png"), shot.Data, 0o600); err != nil {
		p.t.Fatal(err)
	}
}

// dialogText returns the dialog's progress, detail and whether it shows
// Cancel.
func dialogText(page *browserPage) (progress, detail string, cancel bool) {
	page.t.Helper()
	var got struct {
		Progress, Detail string
		Cancel           bool
	}
	page.eval(`(id => ({Progress: id("overlay-progress").innerText, Detail: id("overlay-detail").innerText,
		Cancel: id("overlay-cancel").offsetWidth > 0}))(id => document.getElementById(id))`, &got)
	return got.Progress, got.Detail, got.Cancel
}

// expectText checks the parts of the dialog that dialogText returns.
func expectText(page *browserPage, when, progress, detail string, cancel bool) {
	page.t.Helper()
	if p, d, c := dialogText(page); p != progress || d != detail || c != cancel {
		page.t.Errorf("%s: progress %q, detail %q, Cancel %t; want %q, %q, %t", when, p, d, c, progress, detail, cancel)
	}
}

// TestPageDialogs shows the viewer's dialogs in a wide and a narrow
// window: while the session reconnects and once it ended, over its dimmed
// last picture, and after a connection closed without a word.
func TestPageDialogs(t *testing.T) {
	const lost = "The connection to the remote computer was lost."
	const refused = "Dial tcp 192.0.2.10:3389: connect: connection refused."
	red := color.RGBA{R: 200, A: 255}
	dimmed := color.RGBA{R: 74, A: 255} // 37% of red
	for _, size := range []struct {
		name          string
		width, height int
	}{{"wide", 800, 500}, {"narrow", 320, 240}} {
		t.Run(size.name, func(t *testing.T) {
			p := resizePage{openBrowser(t), serveViewerPage(t)}
			p.window(size.width, size.height, 1)
			p.call("Page.enable", nil)
			p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{
				"source": "WebSocket = class extends WebSocket { constructor(url) { super(url); window.socket = this; } }",
			})
			open := func() {
				p.call("Page.navigate", map[string]any{"url": p.socket.url + "/?kb=scancode"})
				p.socket.next(t, 0x0D)
				waitFor(t, p.browserPage, "document.getElementById('overlay').classList.contains('hidden')")
				p.paint(2, 2, red)
				p.expectFrame(5, 5, red, 5, 5)
			}
			open()
			p.socket.out <- []byte{0x0E, 1}
			p.socket.out <- jsonMessage(attemptStatus{Number: 2, Limit: 5, Delay: 2900, Error: refused}, 0x0E, 2)
			expectDialog(t, p.browserPage, "reconnecting-"+size.name, "Reconnecting", lost, edgeAccent)
			expectText(p.browserPage, "attempt", "Trying again in 3 seconds (attempt 2 of 5).", refused, true)
			if got := p.shown(5, 5); got != dimmed {
				t.Errorf("behind the dialog the page shows %v, want %v", got, dimmed)
			}
			p.socket.out <- []byte{0x0E, 0}
			p.expectFrame(5, 5, red, 5, 5)

			p.socket.out <- jsonMessage(endStatus{Title: "Disconnected", Reason: "The remote computer ended the session.", Detail: refused}, 0x03)
			expectDialog(t, p.browserPage, "ended-"+size.name, "Disconnected", "The remote computer ended the session.", edgeError)
			waitFor(t, p.browserPage, "socket.readyState === WebSocket.CLOSED")
			expectText(p.browserPage, "after the connection closed", "", refused, false)

			open()
			p.socket.out <- jsonMessage(endStatus{Title: "Disconnected", Reason: "You stopped reconnecting.", ByUser: true}, 0x03)
			expectDialog(t, p.browserPage, "canceled-"+size.name, "Disconnected", "You stopped reconnecting.", edgePlain)
			expectText(p.browserPage, "canceled", "", "", false)

			open()
			p.socket.out <- []byte{0x03}
			expectDialog(t, p.browserPage, "bare-end-"+size.name, "Disconnected", "The session ended.", edgeError)

			open()
			p.socket.out <- nil
			expectDialog(t, p.browserPage, "closed-"+size.name, "Disconnected", "This page is no longer connected to the session.", edgeError)
		})
	}
}

// TestPageReconnectProgress follows a reconnect on the page: no dialog in
// the first second without an attempt, a countdown, the dial, the next
// attempt without a limit, and the end of the dialog on recovery, after
// which its timers change nothing. Last, the viewer goes away.
func TestPageReconnectProgress(t *testing.T) {
	p := resizePage{openBrowser(t), serveViewerPage(t)}
	p.window(640, 400, 1)
	p.call("Page.navigate", map[string]any{"url": p.socket.url + "/?kb=scancode"})
	p.socket.next(t, 0x0D)
	hidden := func() (ok bool) {
		p.eval("document.getElementById('overlay').classList.contains('hidden')", &ok)
		return ok
	}
	// A quick reconnect, as for a resize, shows nothing.
	p.socket.out <- []byte{0x0E, 1}
	time.Sleep(700 * time.Millisecond)
	if !hidden() {
		t.Error("the dialog shows within a second of a reconnect without an attempt")
	}
	p.socket.out <- []byte{0x0E, 0}
	time.Sleep(700 * time.Millisecond)
	if !hidden() {
		t.Error("the dialog shows after the reconnect ended")
	}
	p.socket.out <- []byte{0x0E, 1}
	expectDialog(t, p.browserPage, "restoring", "Reconnecting", "Restoring the connection to the remote computer…", edgeAccent)
	expectText(p.browserPage, "without an attempt", "", "", true)

	p.eval(`window.seen = []; new MutationObserver(() => seen.push(document.getElementById("overlay-progress").textContent))
		.observe(document.getElementById("overlay-progress"), {childList: true}); 0`, nil)
	p.socket.out <- jsonMessage(attemptStatus{Number: 1, Limit: 3, Delay: 1500, Error: "EOF."}, 0x0E, 2)
	waitFor(t, p.browserPage, "seen.at(-1) === 'Connecting again (attempt 1 of 3)…'")
	var seen []string
	p.eval("seen.filter((s, i) => s && s !== seen[i - 1])", &seen)
	want := []string{"Trying again in 2 seconds (attempt 1 of 3).", "Trying again in 1 second (attempt 1 of 3).", "Connecting again (attempt 1 of 3)…"}
	if !slices.Equal(seen, want) {
		t.Errorf("the countdown read %q, want %q", seen, want)
	}
	p.socket.out <- jsonMessage(attemptStatus{Number: 2, Delay: 60000}, 0x0E, 2)
	waitFor(t, p.browserPage, "seen.at(-1) === 'Trying again in 60 seconds (attempt 2).'")
	expectText(p.browserPage, "without a limit", "Trying again in 60 seconds (attempt 2).", "", true)
	p.socket.out <- []byte{0x0E, 0}
	waitFor(t, p.browserPage, "document.getElementById('overlay').classList.contains('hidden')")
	p.eval("seen.length = 0", nil)
	time.Sleep(1200 * time.Millisecond)
	var late int
	if p.eval("seen.length", &late); late != 0 || !hidden() {
		t.Errorf("after the recovery the countdown changed %d times, dialog hidden: %t", late, hidden())
	}

	// Once the viewer is gone, the browser gets its keys back.
	p.socket.out <- jsonMessage(attemptStatus{Number: 1, Delay: 60000}, 0x0E, 2)
	p.socket.out <- nil
	expectDialog(t, p.browserPage, "viewer-gone", "Disconnected", "This page is no longer connected to the session.", edgeError)
	p.eval("addEventListener('keydown', e => { window.prevented = e.defaultPrevented; }); 0", nil)
	p.key("rawKeyDown", "F5", "F5", 116)
	var prevented bool
	if p.eval("window.prevented", &prevented); prevented {
		t.Error("the page keeps F5 from the browser after the viewer is gone")
	}
}

// TestPageCancelKeys types at the dialog of a reconnect in both keyboard
// modes. Keys meant for the session neither reach it nor press Cancel,
// and the browser does not act on F5. Tab and then Enter or Space cancel,
// once, as a click does. After a recovery keys reach the session again,
// without one that was let go meanwhile.
func TestPageCancelKeys(t *testing.T) {
	press := func(p *browserPage, code, key string, vk int) {
		p.key("rawKeyDown", code, key, vk)
		if text := map[string]string{"Enter": "\r", "Space": " "}[code]; text != "" {
			p.call("Input.dispatchKeyEvent", map[string]any{"type": "char", "code": code, "key": key, "text": text})
		}
		p.key("keyUp", code, key, vk)
	}
	// Each mode with the element that has the focus in the session.
	for mode, focus := range map[string]string{"scancode": "", "unicode": "text-input"} {
		t.Run(mode, func(t *testing.T) {
			page, socket := openBrowser(t), serveViewerPage(t)
			for _, how := range []string{"Enter", "Space", "click"} {
				page.call("Page.navigate", map[string]any{"url": socket.url + "/?w=640&h=400&kb=" + mode})
				socket.next(t, 0x0D)
				waitFor(t, page, "document.getElementById('overlay').classList.contains('hidden')")
				page.eval("window.prevented = {}; addEventListener('keydown', e => { prevented[e.code] = e.defaultPrevented; }); 0", nil)
				page.key("rawKeyDown", "ShiftLeft", "Shift", 16)
				socket.next(t, 0x01)
				socket.out <- jsonMessage(attemptStatus{Number: 1, Limit: 3, Delay: 60000}, 0x0E, 2)
				waitFor(t, page, "document.activeElement.id === 'dialog'")
				page.key("keyUp", "ShiftLeft", "Shift", 16)
				press(page, "Enter", "Enter", 13)
				press(page, "Space", " ", 32)
				press(page, "Escape", "Escape", 27)
				press(page, "KeyA", "a", 65)
				press(page, "F5", "F5", 116)
				var f5 bool
				if page.eval("prevented.F5 && prevented.KeyA && !document.getElementById('overlay-cancel').disabled", &f5); !f5 {
					t.Errorf("%s: keys typed for the session reached the browser or pressed Cancel", how)
				}
				// The next connection's first key comes alone.
				socket.out <- []byte{0x0E, 0}
				waitFor(t, page, "document.getElementById('overlay').classList.contains('hidden')")
				waitFor(t, page, "document.activeElement.id === '"+focus+"'")
				page.key("rawKeyDown", "ArrowUp", "ArrowUp", 38)
				if got := socket.next(t, 0x01, 0x06, 0x0F); !slices.Equal(got, []byte{0x01, 0x48, 0, 0, 1}) {
					t.Errorf("%s: the first key after the recovery went as % x, want arrow up", how, got)
				}
				page.key("keyUp", "ArrowUp", "ArrowUp", 38)
				socket.next(t, 0x01)

				socket.out <- jsonMessage(attemptStatus{Number: 1, Limit: 3, Delay: 60000}, 0x0E, 2)
				waitFor(t, page, "document.activeElement.id === 'dialog'")
				if how == "click" {
					var at struct{ X, Y float64 }
					page.eval("(r => ({X: r.x + r.width / 2, Y: r.y + r.height / 2}))(document.getElementById('overlay-cancel').getBoundingClientRect())", &at)
					page.mouse("mousePressed", at.X, at.Y, true)
					page.mouse("mouseReleased", at.X, at.Y, false)
					page.mouse("mousePressed", at.X, at.Y, true)
					page.mouse("mouseReleased", at.X, at.Y, false)
				} else {
					press(page, "Tab", "Tab", 9)
					waitFor(t, page, "document.activeElement.id === 'overlay-cancel'")
					// The countdown leaves the focus on Cancel.
					socket.out <- jsonMessage(attemptStatus{Number: 2, Limit: 3, Delay: 60000}, 0x0E, 2)
					waitFor(t, page, "document.getElementById('overlay-progress').textContent.includes('attempt 2')")
					press(page, how, map[string]string{"Enter": "Enter", "Space": " "}[how], map[string]int{"Enter": 13, "Space": 32}[how])
				}
				if got := socket.next(t, 0x0F, 0x01, 0x06); !slices.Equal(got, []byte{0x0F}) {
					t.Errorf("%s sent % x, want a cancel", how, got)
				}
				waitFor(t, page, "document.getElementById('overlay-cancel').disabled")
				select {
				case msg := <-socket.messages:
					t.Errorf("%s: the page then sent % x", how, msg)
				case <-time.After(200 * time.Millisecond):
				}
			}
		})
	}
}

// TestPageCancelSession runs the page with a viewer and a server: the
// connection drops, the page shows the attempt, and Cancel ends the
// session.
func TestPageCancelSession(t *testing.T) {
	srv := rdptest.Listen(t)
	proxy := rdptest.NewProxy(t, srv)
	handler, done := NewAutoWebHandler(proxyOptions(srv, proxy), nil)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	page := openBrowser(t)
	page.call("Page.navigate", map[string]any{"url": server.URL + "/?kb=scancode"})
	first := srv.Next(t, 10*time.Second)
	waitFor(t, page, "document.getElementById('overlay').classList.contains('hidden')")
	proxy.Set(rdptest.ProxyHold)
	if err := first.Raw.Close(); err != nil {
		t.Fatal(err)
	}
	expectDialog(t, page, "session-lost", "Reconnecting", "The connection to the remote computer was lost.", edgeAccent)
	waitFor(t, page, "document.getElementById('overlay-progress').textContent === 'Connecting again (attempt 1 of 3)…'")
	page.eval("document.getElementById('overlay-cancel').click()", nil)
	expectDialog(t, page, "session-canceled", "Disconnected", "You stopped reconnecting to the remote computer.", edgePlain)
	expectDone(t, done)
}

// TestPageRetryKeys shows the offer to retry in both keyboard modes. Keys
// typed for the session do not press Retry, and F5 does not reload the
// page, which would end the viewer. The microphone goes off. Retry then
// goes out once, with the page's size, and gives way to Cancel until the
// session is back.
func TestPageRetryKeys(t *testing.T) {
	for _, mode := range []string{"scancode", "unicode"} {
		t.Run(mode, func(t *testing.T) {
			page, socket := openBrowser(t), serveViewerPage(t)
			page.call("Page.navigate", map[string]any{"url": socket.url + "/?w=640&h=400&kb=" + mode})
			socket.next(t, 0x0D)
			waitFor(t, page, "document.getElementById('overlay').classList.contains('hidden')")
			page.eval("addEventListener('keydown', e => { window.prevented = e.defaultPrevented; }); 0", nil)
			offer := endStatus{Title: "Disconnected", Reason: lostForGood, Detail: "EOF.", Retry: true}
			for range 2 {
				page.eval("document.getElementById('mic-indicator').style.display = 'block'", nil)
				socket.out <- offer.message()
				expectDialog(t, page, "retry-"+mode, "Disconnected", lostForGood, edgeError)
				waitFor(t, page, "document.activeElement.id === 'dialog'")
				waitFor(t, page, "document.getElementById('mic-indicator').style.display === 'none'")
				for _, k := range []struct {
					code, key string
					vk        int
				}{{"Enter", "Enter", 13}, {"Space", " ", 32}, {"KeyA", "a", 65}, {"F5", "F5", 116}} {
					page.key("rawKeyDown", k.code, k.key, k.vk)
					page.key("keyUp", k.code, k.key, k.vk)
				}
				var prevented bool
				if page.eval("window.prevented", &prevented); !prevented {
					t.Error("F5 reached the browser")
				}
				page.key("rawKeyDown", "Tab", "Tab", 9)
				page.key("keyUp", "Tab", "Tab", 9)
				waitFor(t, page, "document.activeElement.id === 'overlay-retry'")
				page.eval("document.activeElement.click(); document.activeElement.click()", nil)
				want := []byte{0x10, 0x80, 2, 0x90, 1}
				if got := socket.next(t, 0x10, 0x01, 0x06, 0x0F); !slices.Equal(got, want) {
					t.Errorf("the page sent % x, want % x", got, want)
				}
				socket.out <- []byte{0x0E, statusConnecting}
				expectDialog(t, page, "retrying-"+mode, "Connecting", "Connecting to the remote computer…", edgeAccent)
				expectText(page, "while connecting", "", "", true)
				waitFor(t, page, "document.activeElement.id === 'dialog' && document.getElementById('overlay-retry').offsetWidth === 0")
				select {
				case msg := <-socket.messages:
					t.Errorf("the page then sent % x", msg)
				case <-time.After(200 * time.Millisecond):
				}
			}
			socket.out <- []byte{0x0E, 0}
			waitFor(t, page, "document.getElementById('overlay').classList.contains('hidden')")
			page.key("rawKeyDown", "ArrowUp", "ArrowUp", 38)
			socket.next(t, 0x01)
		})
	}
}

// TestPageRetrySession runs the page with a viewer and a server: the
// session is lost for good, Retry fails once and then starts another,
// which draws on the same page.
func TestPageRetrySession(t *testing.T) {
	srv := rdptest.Listen(t)
	proxy := rdptest.NewProxy(t, srv)
	opts := proxyOptions(srv, proxy)
	opts.MaxReconnectAttempts = 1
	handler, done := NewAutoWebHandler(opts, nil, AllowRetry(nil))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	p := resizePage{browserPage: openBrowser(t)}
	p.window(800, 500, 1)
	p.call("Page.navigate", map[string]any{"url": server.URL + "/?kb=scancode"})
	first := srv.Next(t, 10*time.Second)
	waitFor(t, p.browserPage, "document.getElementById('overlay').classList.contains('hidden')")
	p.eval("window.samePage = true", nil)
	proxy.Set(rdptest.ProxyRefuse)
	if err := first.Raw.Close(); err != nil {
		t.Fatal(err)
	}
	expectDialog(t, p.browserPage, "session-lost-for-good", "Disconnected", lostForGood, edgeError)
	const retry = "document.getElementById('overlay-retry').click()"
	p.eval(retry, nil)
	expectDialog(t, p.browserPage, "session-retry-failed", couldNotReach, noSession, edgeError)
	proxy.Set(rdptest.ProxyForward)
	p.eval(retry, nil)
	second := srv.Next(t, 10*time.Second)
	waitFor(t, p.browserPage, "document.getElementById('overlay').classList.contains('hidden')")
	writeServer(t, second.TLS, rdptest.Frame(2, 2, 0xff))
	deadline := time.Now().Add(5 * time.Second)
	for p.shown(2, 2) == (color.RGBA{A: 255}) {
		if time.Now().After(deadline) {
			t.Fatal("the new session drew nothing")
		}
		time.Sleep(20 * time.Millisecond)
	}
	waitFor(t, p.browserPage, "window.samePage === true")
	logOff(t, second)
	expectDialog(t, p.browserPage, "session-signed-out", "Disconnected", serverEnded, edgeError)
	expectDone(t, done)
}

// TestPageDialogConnecting shows the dialog before the viewer answers,
// and after it refuses the page.
func TestPageDialogConnecting(t *testing.T) {
	answer := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writePage(w, slog.New(slog.DiscardHandler), "viewer", indexHTML)
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, _ *http.Request) {
		<-answer
		http.Error(w, "forbidden", http.StatusForbidden)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	page := openBrowser(t)
	page.call("Page.navigate", map[string]any{"url": server.URL})
	refuse := sync.OnceFunc(func() { close(answer) }) // the page may connect only after this
	defer refuse()
	expectDialog(t, page, "connecting", "Connecting", "Connecting to the remote computer…", edgeAccent)
	refuse()
	expectDialog(t, page, "refused", "Disconnected", "This page could not connect to the viewer.", edgeError)
}

// TestPageDisplayList opens the landing page of two displays with a token
// that needs escaping, and ends the session with its button.
func TestPageDisplayList(t *testing.T) {
	const token = `a&"b<`
	opts := rdp.DefaultOptions()
	opts.Logger = slog.New(slog.DiscardHandler)
	monitors := []MonitorRect{{Width: 1920, Height: 1080, Primary: true}, {Index: 1}}
	d := NewDispatcher(opts, monitors, opts.Logger, rdp.KeyboardScancode, nil)
	t.Cleanup(d.Close)
	server := httptest.NewServer(WithSessionToken(NewMultiMonitorHandler(d), token))
	t.Cleanup(server.Close)
	p := resizePage{browserPage: openBrowser(t)}
	const text = "Open each display in its own tab, then move the tab to the screen you want."
	p.window(800, 400, 1)
	p.call("Page.navigate", map[string]any{"url": server.URL + "/?token=" + url.QueryEscape(token)})
	expectDialog(t, p.browserPage, "displays-wide", "Displays", text, edgePlain)
	p.window(320, 400, 1)
	expectDialog(t, p.browserPage, "displays-narrow", "Displays", text, edgePlain)
	var tokens []string
	p.eval(`[...document.links].map(a => new URL(a.href).searchParams.get("token"))`, &tokens)
	if !slices.Equal(tokens, []string{token, token}) {
		t.Errorf("the displays' links carry the tokens %q, want %q twice", tokens, token)
	}
	select {
	case <-d.Done():
		t.Fatal("the session ended before the button was pressed")
	default:
	}
	p.eval("document.querySelector('button').click()", nil)
	expectDialog(t, p.browserPage, "disconnected", "Disconnected", "The session ended.", edgePlain)
	<-d.Done()
}
