//go:build linux

package web

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"syscall"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// webkitEnv names the variable with the MiniBrowser binary of a WebKitGTK,
// such as /usr/lib/webkit2gtk-4.1/MiniBrowser, which turns the tests in that
// browser on. They drive it through WebKitWebDriver.
const webkitEnv = "GOPHER_RDP_WEBKIT"

// TestShadowPageWebKit shows the shadow server's moving screen in WebKitGTK,
// with both kinds of H.264, and compares it with the screen.
func TestShadowPageWebKit(t *testing.T) {
	server := os.Getenv(shadowEnv)
	if server == "" || os.Getenv(webkitEnv) == "" {
		t.Skipf("set %s and %s, as just test-shadow does", shadowEnv, webkitEnv)
	}
	for name, args := range map[string][]string{"AVC444": nil, "AVC420": {"-gfx-avc444"}} {
		t.Run(name, func(t *testing.T) {
			x := startScreen(t, shadowWidth, shadowHeight)
			pattern := x.start("ffplay", "-loglevel", "error", "-noborder", "-left", "0", "-top", "0",
				"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%dx%d:rate=20", shadowWidth, shadowHeight))
			port := freePort(t)
			x.start(server, append([]string{"/bind-address:127.0.0.1", "/port:" + strconv.Itoa(port), "/sec:tls", "-auth"}, args...)...)
			waitListening(t, port)
			checkWebKitPage(t, &rdp.Options{Host: "127.0.0.1", Port: port, Username: "test", Password: "test"}, func(signal syscall.Signal) {
				if err := pattern.Signal(signal); err != nil {
					t.Fatal(err)
				}
			}, x.picture)
		})
	}
}

// TestKRDPPageWebKit runs the check of TestShadowPageWebKit against KRDP.
func TestKRDPPageWebKit(t *testing.T) {
	if os.Getenv(webkitEnv) == "" {
		t.Skipf("set %s, as scripts/krdp-test.sh does", webkitEnv)
	}
	server, pattern, screen := krdpServer(t)
	checkWebKitPage(t, server, pattern, screen)
}

// checkWebKitPage connects to a server whose screen is shadowWidth by
// shadowHeight and shows it in a new WebKitGTK, whose first decoder takes
// seconds. The page must then get H.264 and show it. It logs the processor
// time that the browser takes.
func checkWebKitPage(t *testing.T, server *rdp.Options, pattern func(syscall.Signal), screen func() image.Image) {
	t.Helper()
	opts := rdp.DefaultOptions()
	opts.Host, opts.Port, opts.Username, opts.Password = server.Host, server.Port, server.Username, server.Password
	opts.Width, opts.Height, opts.GFX, opts.AutoReconnect = shadowWidth, shadowHeight, true, false
	video := &countLines{text: "msg=WireToSurface1 "}
	opts.Logger = slog.New(slog.NewTextHandler(video, &slog.HandlerOptions{Level: slog.LevelDebug}))
	client, err := rdp.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	pattern(syscall.SIGCONT) // an earlier test may have left it stopped
	viewer := httptest.NewServer(NewWebHandler(client, nil, shadowWidth, shadowHeight, rdp.KeyboardScancode))
	t.Cleanup(viewer.Close)

	page := openWebKit(t, fmt.Sprintf("%s/?w=%d&h=%d&kb=scancode&nodpr=1", viewer.URL, shadowWidth, shadowHeight))
	defer page.close()
	for deadline := time.Now().Add(20 * time.Second); video.n.Load() == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the page got no H.264")
		}
	}
	const play = 5 * time.Second
	before, sent := browserTime(t), video.n.Load()
	time.Sleep(play)
	used, updates := browserTime(t)-before, video.n.Load()-sent
	t.Logf("WebKitGTK used %.0f%% of a processor for %.1f H.264 updates a second",
		100*used.Seconds()/play.Seconds(), float64(updates)/play.Seconds())
	if updates == 0 {
		t.Fatal("the server stopped sending H.264")
	}
	pattern(syscall.SIGSTOP)
	time.Sleep(time.Second) // for the last pictures to arrive
	comparePictures(t, page.canvas(), screen())
}

// webkitPage is a page in WebKitGTK.
type webkitPage struct {
	t       *testing.T
	session string // the address of the WebDriver session
}

// openWebKit starts WebKitGTK on a private screen with a new home, so that
// it has no list of GStreamer's plugins, and opens an address.
func openWebKit(t *testing.T, address string) *webkitPage {
	t.Helper()
	x := startScreen(t, shadowWidth+200, shadowHeight+200)
	x.env = append(x.env, "GDK_BACKEND=x11", "LIBGL_ALWAYS_SOFTWARE=1")
	port := freePort(t)
	x.start("WebKitWebDriver", "--port="+strconv.Itoa(port))
	waitListening(t, port)
	p := &webkitPage{t, "http://127.0.0.1:" + strconv.Itoa(port) + "/session"}
	var session struct{ SessionID string }
	p.call(http.MethodPost, "", map[string]any{"capabilities": map[string]any{"alwaysMatch": map[string]any{
		"webkitgtk:browserOptions": map[string]any{"binary": os.Getenv(webkitEnv), "args": []string{"--automation"}},
	}}}, &session)
	p.session += "/" + session.SessionID
	// A screenshot shows only what fits in the window.
	p.call(http.MethodPost, "/window/rect", map[string]any{"x": 0, "y": 0, "width": shadowWidth + 200, "height": shadowHeight + 200}, nil)
	p.call(http.MethodPost, "/url", map[string]any{"url": address}, nil)
	return p
}

// close ends the browser. Call it before the test ends, which stops the
// driver.
func (p *webkitPage) close() {
	p.t.Helper()
	p.call(http.MethodDelete, "", nil, nil)
}

// call sends a WebDriver command and decodes its value into v.
func (p *webkitPage) call(method, path string, body, v any) {
	p.t.Helper()
	var data []byte
	if body != nil {
		var err error
		if data, err = json.Marshal(body); err != nil {
			p.t.Fatal(err)
		}
	}
	req, err := http.NewRequestWithContext(p.t.Context(), method, p.session+path, bytes.NewReader(data))
	if err != nil {
		p.t.Fatal(err)
	}
	client := http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	reply, err := io.ReadAll(resp.Body)
	if err != nil {
		p.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		p.t.Fatalf("%s %s: %s", method, path, reply)
	}
	if v == nil {
		return
	}
	if err := json.Unmarshal(reply, &struct{ Value any }{v}); err != nil {
		p.t.Fatalf("%s %s answered %s: %v", method, path, reply, err)
	}
}

// canvas returns what the page's canvas shows.
func (p *webkitPage) canvas() image.Image {
	p.t.Helper()
	var element map[string]string
	p.call(http.MethodPost, "/element", map[string]any{"using": "css selector", "value": "canvas"}, &element)
	var shot string
	for _, id := range element {
		p.call(http.MethodGet, "/element/"+id+"/screenshot", nil, &shot)
	}
	data, err := base64.StdEncoding.DecodeString(shot)
	if err != nil {
		p.t.Fatal(err)
	}
	return decodePicture(p.t, data)
}
