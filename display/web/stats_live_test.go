//go:build linux

package web

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// statsInterval is the -stats interval of TestKRDPStats. An action lasts
// until a line that covers no time before it.
const statsInterval = 3 * time.Second

// statsVideo returns an ffmpeg source of the session's size.
func statsVideo(rate int, filter string) string {
	return fmt.Sprintf("color=white:size=%dx%d:rate=%d,%s", shadowWidth, shadowHeight, rate, filter)
}

// TestKRDPStats runs gopher-rdp -stats with each viewer on a KRDP server and
// logs the line that it prints during each of a fixed set of actions. The
// desktop viewer draws in software, since Xvfb has no graphics card.
// scripts/krdp-test.sh --stats runs it.
func TestKRDPStats(t *testing.T) {
	binary := os.Getenv("GOPHER_RDP_KRDP_BINARY")
	if binary == "" {
		t.Skip("run scripts/krdp-test.sh --stats to measure against KRDP")
	}
	dir := os.Getenv("GOPHER_RDP_KRDP_DIR")
	for _, viewer := range []string{"web", "desktop"} {
		t.Run(viewer, func(t *testing.T) {
			page := openBrowser(t, "--enable-gpu", "--use-angle=vulkan", "--enable-features=Vulkan", "--ignore-gpu-blocklist")
			window := resizePage{browserPage: page}
			window.window(shadowWidth, shadowHeight, 1)
			args := []string{"-host", "127.0.0.1", "-port", os.Getenv("GOPHER_RDP_KRDP_PORT"), "-user", "test",
				"-pass", os.Getenv("GOPHER_RDP_KRDP_PASSWORD"), "-stats", statsInterval.String()}
			var program *statsProgram
			resize := func(int) {}
			if viewer == "web" {
				program = startStats(t, binary, os.Environ(), append(args, "-web", strconv.Itoa(freePort(t)))...)
				address := program.wait(regexp.MustCompile(`Web viewer at (http://\S+)`), time.Now())
				page.call("Page.navigate", map[string]any{"url": address})
				waitFor(t, page, "document.getElementById('overlay').classList.contains('hidden')")
				resize = func(i int) { window.window(shadowWidth-100*(1+i%2), shadowHeight-100*(1+i%2), 1) }
			} else {
				x := startScreen(t, shadowWidth, shadowHeight)
				program = startStats(t, binary, x.env, append(args, "-gui", fmt.Sprintf("%dx%d", shadowWidth, shadowHeight), "-no-dpr")...)
			}
			program.wait(regexp.MustCompile(`(Stats: )`), time.Now()) // it is connected

			for _, action := range []struct {
				name, video string
				do          func(i int) // each second
			}{
				{"idle", statsVideo(1, "null"), nil},
				{"typing", statsVideo(8, `drawtext=text='%{n}':fontsize=16:x=100+mod(n\,60)*12:y=200`), nil},
				{"scrolling", statsVideo(30, "drawtext=expansion=none:textfile="+filepath.Join(dir, "text")+":fontsize=16:x=20:y=-300*t"), nil},
				{"video", fmt.Sprintf("testsrc2=size=%dx%d:rate=30", shadowWidth, shadowHeight), nil},
				{"resize", statsVideo(8, `drawtext=text='%{n}':fontsize=16:x=100:y=200`), resize},
			} {
				if action.name == "resize" && viewer == "desktop" {
					continue // Xvfb has no window manager to resize a window with
				}
				player := exec.CommandContext(t.Context(), "ffplay", "-loglevel", "error", "-fs", "-f", "lavfi", "-i", action.video)
				player.Env = append(os.Environ(), "SDL_VIDEODRIVER=wayland", "SDL_AUDIODRIVER=dummy")
				player.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
				if err := player.Start(); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Second)
				if action.name == "idle" {
					if err := player.Process.Signal(syscall.SIGSTOP); err != nil {
						t.Fatal(err)
					}
					time.Sleep(time.Second) // for the last pictures
				}
				stop := make(chan struct{})
				acting := make(chan struct{})
				go func() {
					defer close(acting)
					for i := 0; action.do != nil; i++ {
						select {
						case <-stop:
							return
						case <-time.After(time.Second):
							action.do(i)
						}
					}
				}()
				line := program.wait(regexp.MustCompile(`Stats: (.*)`), time.Now().Add(statsInterval))
				close(stop)
				<-acting
				t.Logf("%s, %s: %s", viewer, action.name, line)
				if action.do != nil {
					var width int
					page.eval("document.querySelector('canvas').width", &width)
					t.Logf("%s, %s: the session is %d pixels wide now", viewer, action.name, width)
				}
				if action.name != "idle" && !strings.Contains(line, "shown after") {
					t.Errorf("no frames were measured")
				}
				_ = player.Process.Kill()
				_ = player.Wait() // killed on purpose
			}
		})
	}
}

// statsBinaryEnv names the variable with a gopher-rdp binary that has the
// desktop viewer, which turns TestShadowStats on.
const statsBinaryEnv = "GOPHER_RDP_STATS_BINARY"

// TestShadowStats runs gopher-rdp -stats with the desktop viewer and
// without the graphics pipeline on FreeRDP's shadow server, and logs the
// line that it prints during each of a fixed set of actions. Both draw
// in software on Xvfb, where the viewer keeps several processors busy
// whatever it shows, so its processor time says nothing. just
// stats-shadow runs it.
func TestShadowStats(t *testing.T) {
	server, binary := os.Getenv(shadowEnv), os.Getenv(statsBinaryEnv)
	if server == "" || binary == "" {
		t.Skipf("set %s and %s, as just stats-shadow does", shadowEnv, statsBinaryEnv)
	}
	var text strings.Builder
	for i := range 400 {
		fmt.Fprintf(&text, "%3d The session draws this line of the document while it scrolls up the screen.\n", i)
	}
	textFile := filepath.Join(t.TempDir(), "text")
	if err := os.WriteFile(textFile, []byte(text.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	x := startScreen(t, shadowWidth, shadowHeight)
	port := freePort(t)
	// The server listens on loopback for the length of the test, and shows
	// only the test's pictures, so it takes any sign-in.
	x.start(server, "/bind-address:127.0.0.1", "/port:"+strconv.Itoa(port), "/sec:tls", "-auth")
	waitListening(t, port)
	window := startScreen(t, shadowWidth, shadowHeight)
	program := startStats(t, binary, window.env, "-host", "127.0.0.1", "-port", strconv.Itoa(port), "-user", "test",
		"-pass", "test", "-no-gfx", "-no-clipboard", "-stats", statsInterval.String(),
		"-gui", fmt.Sprintf("%dx%d", shadowWidth, shadowHeight), "-no-dpr")
	program.wait(regexp.MustCompile(`(Stats: )`), time.Now()) // it is connected

	for _, action := range []struct{ name, video string }{
		{"idle", statsVideo(1, "null")},
		{"typing", statsVideo(8, `drawtext=text='%{n}':fontsize=16:x=100+mod(n\,60)*12:y=200`)},
		{"scrolling", statsVideo(30, "drawtext=expansion=none:textfile="+textFile+":fontsize=16:x=20:y=-300*t")},
		{"video", fmt.Sprintf("testsrc2=size=%dx%d:rate=30", shadowWidth, shadowHeight)},
	} {
		player := x.start("ffplay", "-loglevel", "error", "-noborder", "-left", "0", "-top", "0", "-f", "lavfi", "-i", action.video)
		time.Sleep(time.Second)
		if action.name == "idle" {
			if err := player.Signal(syscall.SIGSTOP); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second) // for the last pictures
		}
		line := program.wait(regexp.MustCompile(`Stats: (.*)`), time.Now().Add(statsInterval))
		t.Logf("%s: %s", action.name, line)
		if action.name != "idle" && !strings.Contains(line, "shown after") {
			t.Errorf("no frames were measured")
		}
		_ = player.Kill() // the next action plays its own
	}
}

// statsProgram is a running gopher-rdp and the lines it has printed.
type statsProgram struct {
	t     *testing.T
	lines chan statsOutput
}

// statsOutput is a printed line and when it came.
type statsOutput struct {
	at   time.Time
	text string
}

// startStats starts the program for the length of the test.
func startStats(t *testing.T, binary string, env []string, args ...string) *statsProgram {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), binary, args...)
	cmd.Dir, cmd.Env = t.TempDir(), env // which holds no configuration file
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &statsProgram{t, make(chan statsOutput, 1000)}
	read := make(chan struct{})
	go func() {
		defer close(read)
		for in := bufio.NewScanner(stderr); in.Scan(); {
			p.lines <- statsOutput{time.Now(), in.Text()}
		}
	}()
	t.Cleanup(func() {
		<-read
		_ = cmd.Wait() // killed on purpose
	})
	return p
}

// wait returns the first group of the first match in a line that was printed
// after a time, waiting for it.
func (p *statsProgram) wait(pattern *regexp.Regexp, after time.Time) string {
	p.t.Helper()
	timeout := time.After(20 * time.Second)
	for {
		select {
		case line := <-p.lines:
			if m := pattern.FindStringSubmatch(line.text); m != nil && !line.at.Before(after) {
				return m[1]
			}
		case <-timeout:
			p.t.Fatalf("no line with %s", pattern)
		}
	}
}
