//go:build gui

package gui

import (
	"fmt"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// windowMultiEnv makes the test binary connect to the port on 127.0.0.1
// that it names and run the viewer for two monitors with Retry.
const windowMultiEnv = "GOPHER_RDP_WINDOW_TEST_MULTI"

// secondTitle matches the title of the window that is not the primary one.
const secondTitle = `^gopher-rdp \[display 1\]$`

// runMultiChild runs the broker for TestMultiRetryWindow and returns the
// exit status.
func runMultiChild(port string) int {
	n, err := strconv.Atoi(port)
	if err != nil {
		fmt.Fprintln(os.Stderr, "multi viewer:", err)
		return 1
	}
	monitors := []MonitorInfo{{Width: windowW, Height: windowH, Primary: true}, {X: windowW, Width: windowW, Height: windowH}}
	opts := &rdp.Options{Host: "127.0.0.1", Port: n, Username: "test", Width: 2 * windowW, Height: windowH}
	for _, m := range monitors {
		opts.Monitors = append(opts.Monitors, rdp.MonitorConfig(m))
	}
	client, err := rdp.NewClient(opts)
	if err == nil {
		err = client.Connect()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "multi viewer:", err)
		return 1
	}
	last := client
	if err := RunMulti(client, opts, monitors, nil, AllowRetry(func(c *rdp.Client) { last = c })); err != nil {
		fmt.Fprintln(os.Stderr, "multi viewer:", err)
		return 1
	}
	select {
	case <-last.SessionDone():
		return 0
	default:
		fmt.Fprintln(os.Stderr, "multi viewer: the last session is still open")
		return 1
	}
}

// multiViewer is the viewer for two monitors with a window each.
type multiViewer struct {
	first, second *windowChild // the broker, with either window
	pids          []int        // of the windows' processes
	proxy         *rdptest.Proxy
	srv           *rdptest.Server
}

// startMulti starts the viewer, waits for its session and windows, and puts
// the windows side by side.
func startMulti(t *testing.T) (*multiViewer, *rdptest.Session) {
	t.Helper()
	srv := rdptest.Listen(t)
	v := &multiViewer{srv: srv, proxy: rdptest.NewProxy(t, srv)}
	v.first = startTestProcess(t, windowMultiEnv+"="+strconv.Itoa(v.proxy.Port()))
	session := srv.Next(t, 2*msgTimeout)
	want := []rdptest.Monitor{{Width: windowW, Height: windowH, Primary: true}, {X: windowW, Width: windowW, Height: windowH}}
	if got := rdptest.ClientMonitors(session.ConnectInitial); !slices.Equal(got, want) {
		t.Fatalf("the viewer announced %+v, want %+v", got, want)
	}
	v.pids = childPIDs(t, v.first.cmd.Process.Pid, 2)
	v.first.window = v.first.findWindowOf(v.pids[0], windowTitle)
	v.second = &windowChild{t: t, window: v.first.findWindowOf(v.pids[1], secondTitle)}
	v.second.run("windowmove", v.second.window, "600", "0")
	return v, session
}

// childPIDs waits until the process has n children and returns their IDs in
// the order they started. They end with the test.
func childPIDs(t *testing.T, process, n int) []int {
	t.Helper()
	file := fmt.Sprintf("/proc/%d/task/*/children", process)
	for deadline := time.Now().Add(msgTimeout); ; time.Sleep(20 * time.Millisecond) {
		var pids []int
		tasks, err := filepath.Glob(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, task := range tasks {
			data, _ := os.ReadFile(task) // a thread can end meanwhile
			for field := range strings.FieldsSeq(string(data)) {
				if pid, err := strconv.Atoi(field); err == nil {
					pids = append(pids, pid)
				}
			}
		}
		if len(pids) == n {
			slices.Sort(pids)
			t.Cleanup(func() {
				for _, pid := range pids {
					if p, err := os.FindProcess(pid); err == nil {
						_ = p.Kill() // usually gone
					}
				}
			})
			return pids
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d has children %v, want %d", process, pids, n)
		}
	}
}

// draw draws a pixel in each window's top row and waits for both.
func (v *multiViewer) draw(s *rdptest.Session, lo, hi byte, c color.NRGBA) {
	v.first.t.Helper()
	if _, err := s.TLS.Write(screenBitmaps(lo, hi, 5, windowW+5)); err != nil {
		v.first.t.Fatal(err)
	}
	for _, w := range []*windowChild{v.first, v.second} {
		w.waitPixels(image.Pt(windowW, windowH), []pixelWant{{5, 0, c}})
	}
}

// lose drops the session s and waits until both windows dim its last
// frame, white, and only the one given shows the dialog.
func (v *multiViewer) lose(s *rdptest.Session, frame color.NRGBA, dialog *windowChild) {
	v.first.t.Helper()
	if err := s.Raw.Close(); err != nil {
		v.first.t.Fatal(err)
	}
	for _, w := range []*windowChild{v.first, v.second} {
		want := pixelWant{windowW / 2, windowH / 2, color.NRGBA{A: 0xFF}}
		if w == dialog {
			want = pixelWant{windowW - 30, windowH / 2, color.NRGBA(formPanel)}
		}
		w.waitNearPixels(image.Pt(windowW, windowH), []pixelWant{{5, 0, frame}, want})
	}
	time.Sleep(2 * dialogKeyGrace)
}

// TestMultiRetryWindow loses the session of two real monitor windows. The
// primary one shows the dialog and the other only dims. Retry fails once
// and then restores both windows, whose keys reach the new session. After
// a logoff OK closes both. It runs only through scripts/gui-window-test.sh.
func TestMultiRetryWindow(t *testing.T) {
	requireWindowTest(t)
	v, session := startMulti(t)
	v.draw(session, 0xFF, 0xFF, white)
	v.proxy.Set(rdptest.ProxyRefuse)
	v.lose(session, dimmedWhite, v.first)
	v.first.saveScreenshot("multi-lost-primary")
	v.second.saveScreenshot("multi-lost-other")

	v.second.focus()
	v.second.tapKey("Tab")
	v.second.tapKey("Return") // the dialog is in the other window
	v.first.focus()
	v.first.tapKey("Tab")
	v.first.tapKey("Return")
	select {
	case <-v.proxy.Lost:
	case <-time.After(msgTimeout):
		t.Fatal("Tab and Enter did not press Retry")
	}
	time.Sleep(2 * dialogKeyGrace)
	if n := len(v.proxy.Lost); n != 0 {
		t.Errorf("one Retry dialed %d more times", n)
	}
	v.first.saveScreenshot("multi-failed")

	v.proxy.Set(rdptest.ProxyForward)
	v.first.tapKey("Tab")
	v.first.tapKey("Return")
	session = v.srv.Next(t, msgTimeout)
	v.draw(session, 0xE0, 0x07, green)
	v.second.focus()
	v.second.tapKey("a")
	v.second.expectServerKey(session, 0x1E)

	if _, err := session.TLS.Write(rdptest.ShareData(pdu.PDUType2SetErrorInfo, 0, le16(0x0C, 0))); err != nil {
		t.Fatal(err)
	}
	v.lose(session, color.NRGBA{0, 95, 0, 0xFF}, v.first)
	v.first.focus()
	v.first.tapKey("Return")
	v.first.expectQuietExit()
}

// TestMultiDialogMovesWindow loses the session and then ends the primary
// window's process, as closing the window does; no window manager runs that
// could close it. The other window shows the dialog, and OK there ends the
// viewer.
// It runs only through scripts/gui-window-test.sh.
func TestMultiDialogMovesWindow(t *testing.T) {
	requireWindowTest(t)
	v, session := startMulti(t)
	v.draw(session, 0xFF, 0xFF, white)
	if err := session.Raw.Close(); err != nil {
		t.Fatal(err)
	}
	size := image.Pt(windowW, windowH)
	panel := []pixelWant{{windowW - 30, windowH / 2, color.NRGBA(formPanel)}}
	v.first.waitNearPixels(size, panel)
	primary, err := os.FindProcess(v.pids[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := primary.Kill(); err != nil {
		t.Fatal(err)
	}
	v.second.waitNearPixels(size, panel)
	v.second.focus()
	time.Sleep(2 * dialogKeyGrace)
	v.second.tapKey("Return")
	v.first.expectQuietExit()
}
