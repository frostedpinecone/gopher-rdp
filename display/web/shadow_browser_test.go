//go:build linux

package web

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// shadowEnv names the variable with the freerdp-shadow-cli3 binary, which
// turns the tests against FreeRDP's shadow server on.
const shadowEnv = "GOPHER_RDP_SHADOW"

// The size of the shadow server's screen.
const shadowWidth, shadowHeight = 1280, 1024

// shadowPlay is how long the test pattern moves while the test counts.
const shadowPlay = 6 * time.Second

// TestShadowPageVideo plays a moving test pattern on a private X screen
// that FreeRDP's shadow server shares, opens the web viewer's page in
// headless Chromium, stops the pattern and compares what the page shows
// with the screen. It logs the processor time that Chromium took: the
// second picture of each AVC444 update is what AVC420 does without. With
// GOPHER_RDP_SHADOW_OUT set to a folder, it saves both pictures there.
func TestShadowPageVideo(t *testing.T) {
	server := os.Getenv(shadowEnv)
	if server == "" {
		t.Skipf("set %s to a freerdp-shadow-cli3 binary, as just test-shadow does", shadowEnv)
	}
	for _, tt := range []struct {
		name    string
		avc444  bool
		browser []string
	}{
		{"AVC444 WebGL", true, webGL},
		{"AVC420 WebGL", false, webGL},
		{"AVC444 2D", true, nil},
		{"AVC444 graphics card", true, []string{"--enable-gpu", "--use-angle=vulkan", "--enable-features=Vulkan", "--ignore-gpu-blocklist"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			page := openBrowser(t, tt.browser...)
			x := startScreen(t, shadowWidth, shadowHeight)
			pattern := x.start("ffplay", "-loglevel", "error", "-noborder", "-left", "0", "-top", "0",
				"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%dx%d:rate=20", shadowWidth, shadowHeight))
			port := freePort(t)
			// The server listens on loopback for the length of the test, and
			// shows only the test pattern, so it takes any sign-in.
			args := []string{"/bind-address:127.0.0.1", "/port:" + strconv.Itoa(port), "/sec:tls", "-auth"}
			if !tt.avc444 {
				args = append(args, "-gfx-avc444")
			}
			x.start(server, args...)
			waitListening(t, port)
			updates, chroma := openShadowPage(t, page, port)
			if tt.browser != nil {
				var renderer string
				page.eval(`(() => {
					const gl = document.querySelector("canvas").getContext("webgl2");
					return gl ? gl.getParameter(gl.getExtension("WEBGL_debug_renderer_info").UNMASKED_RENDERER_WEBGL) : "";
				})()`, &renderer)
				if renderer == "" {
					t.Skip("Chromium has no WebGL here, so the page draws on a 2D canvas")
				}
				t.Log(renderer)
			}

			before, sent, second := browserTime(t), updates.n.Load(), chroma.n.Load()
			time.Sleep(shadowPlay)
			used := browserTime(t) - before
			sent, second = updates.n.Load()-sent, chroma.n.Load()-second
			t.Logf("Chromium used %.0f%% of a processor for %.1f updates a second, %.1f of them with a second picture",
				100*used.Seconds()/shadowPlay.Seconds(), float64(sent)/shadowPlay.Seconds(), float64(second)/shadowPlay.Seconds())
			if sent == 0 || (second > 0) != tt.avc444 {
				t.Fatalf("%d H.264 updates, %d with a second picture", sent, second)
			}
			if err := pattern.Signal(syscall.SIGSTOP); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second) // for the last pictures to arrive
			comparePictures(t, page.picture(), x.picture())
		})
	}
}

// TestShadowPageLate connects to the shadow server without H.264 and lets
// its screen stand still. Pages that open later must show it: one that
// decodes H.264, a second one that takes the session over, and ones that
// cannot decode, though their browser says so. The second page gets no
// H.264, since this server goes on with the first one's stream.
func TestShadowPageLate(t *testing.T) {
	server := os.Getenv(shadowEnv)
	if server == "" {
		t.Skipf("set %s to a freerdp-shadow-cli3 binary, as just test-shadow does", shadowEnv)
	}
	x := startScreen(t, shadowWidth, shadowHeight)
	pattern := x.start("ffplay", "-loglevel", "error", "-noborder", "-left", "0", "-top", "0",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%dx%d:rate=20", shadowWidth, shadowHeight))
	port := freePort(t)
	x.start(server, "/bind-address:127.0.0.1", "/port:"+strconv.Itoa(port), "/sec:tls", "-auth")
	waitListening(t, port)
	checkLatePages(t, &rdp.Options{Host: "127.0.0.1", Port: port, Username: "test", Password: "test"}, func(signal syscall.Signal) {
		if err := pattern.Signal(signal); err != nil {
			t.Fatal(err)
		}
	}, x.picture, false)
}

// TestKRDPPageLate runs the checks of TestShadowPageLate against KRDP in the
// private KWin session of scripts/krdp-test.sh. KRDP ignores requests to
// redraw, and gives the second page a new H.264 stream.
func TestKRDPPageLate(t *testing.T) {
	server, pattern, screen := krdpServer(t)
	checkLatePages(t, server, pattern, screen, true)
}

// krdpServer returns the sign-in for KRDP in the session of
// scripts/krdp-test.sh, and functions that signal its moving picture and
// return its screen. It skips the test without the script.
func krdpServer(t *testing.T) (server *rdp.Options, pattern func(syscall.Signal), screen func() image.Image) {
	t.Helper()
	dir := os.Getenv("GOPHER_RDP_KRDP_DIR")
	if dir == "" {
		t.Skip("run scripts/krdp-test.sh to test against KRDP")
	}
	port, err := strconv.Atoi(os.Getenv("GOPHER_RDP_KRDP_PORT"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(os.Getenv("GOPHER_RDP_KRDP_PATTERN"))
	if err != nil {
		t.Fatal(err)
	}
	pattern = func(signal syscall.Signal) {
		if err := syscall.Kill(pid, signal); err != nil {
			t.Fatal(err)
		}
	}
	screen = func() image.Image {
		name := filepath.Join(dir, "screen.png")
		cmd := exec.CommandContext(t.Context(), "spectacle", "--background", "--nonotify", "--fullscreen", "--output", name)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("spectacle: %v: %s", err, out)
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return decodePicture(t, data)
	}
	return &rdp.Options{Host: "127.0.0.1", Port: port, Username: "test", Password: os.Getenv("GOPHER_RDP_KRDP_PASSWORD")}, pattern, screen
}

// checkLatePages connects to a server whose screen is shadowWidth by
// shadowHeight and opens the pages of TestShadowPageLate. pattern stops and
// continues the moving picture on that screen. After each page opened, the
// picture must also go on moving there. again says whether the server gives
// a second page H.264.
func checkLatePages(t *testing.T, server *rdp.Options, pattern func(syscall.Signal), screen func() image.Image, again bool) {
	t.Helper()
	opts := rdp.DefaultOptions()
	opts.Host, opts.Port, opts.Username, opts.Password = server.Host, server.Port, server.Username, server.Password
	opts.Width, opts.Height, opts.GFX = shadowWidth, shadowHeight, true
	opts.AutoReconnect = false
	opts.HeartbeatTimeout = time.Second // which a still screen must outlast
	client, err := rdp.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	viewer := httptest.NewServer(NewWebHandler(client, nil, shadowWidth, shadowHeight, rdp.KeyboardScancode))
	t.Cleanup(viewer.Close)
	time.Sleep(2 * time.Second)
	pattern(syscall.SIGSTOP)
	time.Sleep(500 * time.Millisecond) // for the last update
	for _, tt := range []struct {
		name, script string
		h264         bool
	}{
		{"with H.264", "", true},
		{"second with H.264", "", again},
		{"with a failing decoder", inWorker(failingDecoder), false},
		{"second with a failing decoder", inWorker(failingDecoder), false},
	} {
		// The former page stays open: closing the one that shows the session ends it.
		page := openBrowser(t, "--use-angle=swiftshader", "--enable-unsafe-swiftshader")
		resizePage{browserPage: page}.window(shadowWidth, shadowHeight, 1)
		page.call("Page.enable", nil)
		page.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": countH264 + tt.script})
		page.call("Page.navigate", map[string]any{"url": viewer.URL + fmt.Sprintf("/?w=%d&h=%d&kb=scancode&nodpr=1", shadowWidth, shadowHeight)})
		waitFor(t, page, "document.getElementById('overlay').classList.contains('hidden')")
		if tt.h264 {
			// The page draws one H.264 picture at least, not only the client's.
			waitFor(t, page, "conversions > 0")
		}
		time.Sleep(500 * time.Millisecond) // for the pictures under way
		before := screen()
		t.Log(tt.name)
		comparePictures(t, page.picture(), before)
		pattern(syscall.SIGCONT)
		time.Sleep(time.Second)
		pattern(syscall.SIGSTOP)
		time.Sleep(700 * time.Millisecond)
		after := screen()
		if mean, _ := difference(before, after); mean < 1 {
			t.Fatal("the screen did not move, so this shows nothing about later updates")
		}
		comparePictures(t, page.picture(), after)
	}
}

// openShadowPage opens the web viewer in page, connected to a server on a
// loopback port, and waits until the session shows. It returns counters of
// the H.264 updates and of those with a second picture.
func openShadowPage(t *testing.T, page *browserPage, port int) (updates, chroma *countLines) {
	t.Helper()
	updates, chroma = &countLines{text: "msg=WireToSurface1 "}, &countLines{text: "codecMode=2"}
	clients := make(chan *rdp.Client, 1)
	opts := rdp.DefaultOptions()
	opts.Host, opts.Port, opts.Username, opts.Password = "127.0.0.1", port, "test", "test"
	opts.GFX, opts.NoDPR = true, true
	opts.Logger = slog.New(slog.NewTextHandler(io.MultiWriter(updates, chroma), &slog.HandlerOptions{Level: slog.LevelDebug}))
	handler, _ := NewAutoWebHandler(opts, func(c *rdp.Client) { clients <- c })
	viewer := httptest.NewServer(handler)
	t.Cleanup(viewer.Close)
	resizePage{browserPage: page}.window(shadowWidth, shadowHeight, 1)
	page.call("Page.navigate", map[string]any{"url": viewer.URL + "/"})
	select {
	case c := <-clients:
		t.Cleanup(func() { _ = c.Close() })
	case <-time.After(10 * time.Second):
		t.Fatal("the page's viewer created no client")
	}
	waitFor(t, page, "document.getElementById('overlay').classList.contains('hidden')")
	return updates, chroma
}

// comparePictures checks that the page shows what the screen does. H.264
// and halved colour resolution change pixels at edges, but few of them by
// much.
func comparePictures(t *testing.T, page, screen image.Image) {
	t.Helper()
	if dir := os.Getenv("GOPHER_RDP_SHADOW_OUT"); dir != "" {
		name := filepath.Join(dir, filepath.Base(t.Name()))
		savePicture(t, name+"-screen.png", screen)
		savePicture(t, name+"-page.png", page)
	}
	if page.Bounds() != screen.Bounds() {
		t.Fatalf("the page shows %v, the screen has %v", page.Bounds(), screen.Bounds())
	}
	mean, far := difference(page, screen)
	t.Logf("mean difference %.1f of 255, %.1f%% of the pixels far off", mean, far)
	if far > 1 {
		t.Errorf("%.1f%% of the page's pixels are far from the screen's", far)
	}
}

// countLines counts the log lines that contain a text.
type countLines struct {
	text string
	n    atomic.Int64
}

// Write takes one line.
func (c *countLines) Write(line []byte) (int, error) {
	if bytes.Contains(line, []byte(c.text)) {
		c.n.Add(1)
	}
	return len(line), nil
}

// screen is a private X screen with the programs that run on it.
type screen struct {
	t       *testing.T
	env     []string
	display string
}

// startScreen starts Xvfb. Its programs get a home of their own and no
// session bus.
func startScreen(t *testing.T, width, height int) *screen {
	t.Helper()
	dir := t.TempDir()
	s := &screen{t: t}
	for _, v := range os.Environ() {
		if name, _, _ := strings.Cut(v, "="); name != "WAYLAND_DISPLAY" && name != "DISPLAY" && name != "XAUTHORITY" {
			s.env = append(s.env, v)
		}
	}
	s.env = append(s.env, "HOME="+dir, "XDG_CONFIG_HOME="+dir, "XDG_CACHE_HOME="+dir, "XDG_RUNTIME_DIR="+dir,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/dev/null", "SDL_VIDEODRIVER=x11", "SDL_AUDIODRIVER=dummy")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cmd := s.command("Xvfb", "-displayfd", "3", "-screen", "0",
		fmt.Sprintf("%dx%dx24", width, height), "-nolisten", "tcp", "-noreset")
	cmd.ExtraFiles = []*os.File{w}
	s.run(cmd)
	_ = w.Close()
	if err := r.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// Xvfb writes the line end by itself, and ends if the pipe is closed by
	// then. Its programs then found no screen.
	number, err := bufio.NewReader(r).ReadString('\n')
	if err != nil {
		t.Fatalf("Xvfb named no display: %v", err)
	}
	s.display = ":" + strings.TrimSpace(number)
	s.env = append(s.env, "DISPLAY="+s.display)
	return s
}

// command prepares a program that ends with the test, also when the test is
// killed or times out: a video that went on playing slowed later runs down.
func (s *screen) command(name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(s.t.Context(), name, args...)
	cmd.Env = s.env
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// start runs a program on the screen until the test ends.
func (s *screen) start(name string, args ...string) *os.Process {
	s.t.Helper()
	cmd := s.command(name, args...)
	s.run(cmd)
	return cmd.Process
}

// run starts cmd and reports its output if the test fails.
func (s *screen) run(cmd *exec.Cmd) {
	s.t.Helper()
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() {
		_ = cmd.Wait() // killed on purpose
		if s.t.Failed() {
			s.t.Logf("%s: %s", filepath.Base(cmd.Path), out.Bytes()[:min(out.Len(), 2000)])
		}
	})
}

// picture returns what the screen shows.
func (s *screen) picture() image.Image {
	s.t.Helper()
	data, err := s.command("import", "-display", s.display, "-window", "root", "png:-").Output()
	if err != nil {
		s.t.Fatal(err)
	}
	return decodePicture(s.t, data)
}

// picture returns what the page shows.
func (p *browserPage) picture() image.Image {
	p.t.Helper()
	var shot struct{ Data []byte }
	raw := p.call("Page.captureScreenshot", map[string]any{"format": "png"})
	if err := json.Unmarshal(raw, &shot); err != nil {
		p.t.Fatal(err)
	}
	return decodePicture(p.t, shot.Data)
}

// decodePicture reads a PNG.
func decodePicture(t *testing.T, data []byte) image.Image {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// savePicture writes a PNG for a person to look at.
func savePicture(t *testing.T, name string, img image.Image) {
	t.Helper()
	var data bytes.Buffer
	if err := png.Encode(&data, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, data.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// difference returns the mean difference of the channels of two pictures
// of one size, and the percentage of pixels with a channel that is off by
// more than 64.
func difference(a, b image.Image) (mean, far float64) {
	bounds := a.Bounds()
	var sum, count int
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			r1, g1, b1, _ := a.At(x, y).RGBA()
			r2, g2, b2, _ := b.At(x, y).RGBA()
			most := 0
			for _, d := range [3]int{int(r1>>8) - int(r2>>8), int(g1>>8) - int(g2>>8), int(b1>>8) - int(b2>>8)} {
				d = max(d, -d)
				sum += d
				most = max(most, d)
			}
			if most > 64 {
				count++
			}
		}
	}
	pixels := float64(bounds.Dx() * bounds.Dy())
	return float64(sum) / pixels / 3, 100 * float64(count) / pixels
}

// freePort returns a loopback port that was free a moment ago.
func freePort(t *testing.T) int {
	t.Helper()
	var config net.ListenConfig
	l, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// waitListening waits until a loopback port accepts connections.
func waitListening(t *testing.T, port int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var dialer net.Dialer
	for {
		conn, err := dialer.DialContext(t.Context(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err == nil {
			_ = conn.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("nothing listens on port %d: %v", port, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// browserName matches the processes of Chromium and WebKitGTK.
var browserName = regexp.MustCompile("chrom|WebKit|MiniBrowser")

// browserTime returns the processor time that the test's browser has used,
// in all its processes that still run.
func browserTime(t *testing.T) time.Duration {
	t.Helper()
	stats, err := filepath.Glob("/proc/[0-9]*/stat")
	if err != nil {
		t.Fatal(err)
	}
	parents, ticks := map[int]int{}, map[int]int{}
	for _, name := range stats {
		data, err := os.ReadFile(name)
		if err != nil {
			continue // it has ended
		}
		open, end := bytes.IndexByte(data, '('), bytes.LastIndexByte(data, ')')
		fields := strings.Fields(string(data[end+1:]))
		if open < 0 || len(fields) < 13 || !browserName.Match(data[open:end]) {
			continue
		}
		pid, _ := strconv.Atoi(strings.TrimSpace(string(data[:open])))
		parents[pid], _ = strconv.Atoi(fields[1])
		user, _ := strconv.Atoi(fields[11])
		system, _ := strconv.Atoi(fields[12])
		ticks[pid] = user + system
	}
	total := 0
	for pid := range ticks {
		root := pid
		for _, ok := parents[root]; ok && root != os.Getpid(); _, ok = parents[root] {
			root = parents[root]
		}
		if root == os.Getpid() {
			total += ticks[pid]
		}
	}
	return time.Duration(total) * 10 * time.Millisecond // Linux reports 100 ticks a second
}
