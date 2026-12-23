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
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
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
	if dir := os.Getenv("GOPHER_RDP_SCREENSHOTS"); dir != "" {
		var shot struct{ Data []byte }
		if err := json.Unmarshal(page.call("Page.captureScreenshot", map[string]any{"format": "png"}), &shot); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".png"), shot.Data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPageDialogs shows the viewer's dialogs in a wide and a narrow
// window: while the session reconnects and once it ended, over its dimmed
// last picture, and after a connection closed without a word.
func TestPageDialogs(t *testing.T) {
	const restoring = "Restoring the connection to the remote computer…"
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
			expectDialog(t, p.browserPage, "reconnecting-"+size.name, "Reconnecting", restoring, edgeAccent)
			if got := p.shown(5, 5); got != dimmed {
				t.Errorf("behind the dialog the page shows %v, want %v", got, dimmed)
			}
			p.socket.out <- []byte{0x0E, 0}
			p.expectFrame(5, 5, red, 5, 5)

			p.socket.out <- []byte{0x03}
			expectDialog(t, p.browserPage, "ended-"+size.name, "Disconnected", "The session ended.", edgeError)
			waitFor(t, p.browserPage, "socket.readyState === WebSocket.CLOSED")
			expectDialog(t, p.browserPage, "ended-"+size.name, "Disconnected", "The session ended.", edgeError)

			open()
			p.socket.out <- nil
			expectDialog(t, p.browserPage, "closed-"+size.name, "Disconnected", "This page is no longer connected to the session.", edgeError)
		})
	}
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
	defer func() {
		if answer != nil {
			close(answer)
		}
	}()
	expectDialog(t, page, "connecting", "Connecting", "Connecting to the remote computer…", edgeAccent)
	close(answer)
	answer = nil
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
