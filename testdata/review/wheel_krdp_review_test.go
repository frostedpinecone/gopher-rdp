//go:build linux

package web

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// wheelLog collects the output of the window that logs wheel events.
type wheelLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

// Write appends the window's output.
func (w *wheelLog) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(data)
}

// lines returns the logged lines from prefix on, for those that have it.
func (w *wheelLog) lines(prefix string) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for line := range strings.SplitSeq(w.b.String(), "\n") {
		if i := strings.Index(line, prefix); i >= 0 {
			out = append(out, strings.TrimSpace(line[i:]))
		}
	}
	return out
}

// wheelQML is a full-screen window that logs each wheel event's angle and
// pixel deltas, horizontal then vertical.
const wheelQML = `import QtQuick
import QtQuick.Window
Window {
    visible: true
    visibility: Window.FullScreen
    color: "#204080"
    MouseArea {
        anchors.fill: parent
        hoverEnabled: true
        onWheel: (wheel) => console.log("WHEEL angle", wheel.angleDelta.x, wheel.angleDelta.y, "pixel", wheel.pixelDelta.x, wheel.pixelDelta.y)
        onPositionChanged: (mouse) => console.log("MOVE", mouse.x, mouse.y)
    }
    Component.onCompleted: console.log("READY")
}
`

// TestReviewKRDPWheel logs what a window in KRDP's session receives for
// wheel events of several rotations and for a turn of several clicks sent
// at once and paced, for docs-internal/WHEEL_TURNS.md. It checks nothing,
// and needs qml6. Run it in the private session of scripts/krdp-test.sh:
//
//	GOFLAGS=-overlay=testdata/review/wheel.json scripts/krdp-test.sh -test.v -test.run '^TestReviewKRDPWheel$'
func TestReviewKRDPWheel(t *testing.T) {
	server, _, _ := krdpServer(t)
	qml := filepath.Join(t.TempDir(), "wheel.qml")
	if err := os.WriteFile(qml, []byte(wheelQML), 0o600); err != nil {
		t.Fatal(err)
	}
	var out wheelLog
	window := exec.CommandContext(t.Context(), "qml6", qml)
	window.Stdout, window.Stderr = &out, &out
	if err := window.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = window.Process.Kill()
		_ = window.Wait()
	})
	for deadline := time.Now().Add(15 * time.Second); len(out.lines("READY")) == 0; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the QML window did not start: %s", out.lines(""))
		}
	}
	time.Sleep(1500 * time.Millisecond) // for KWin to show it
	opts := *server
	opts.Width, opts.Height, opts.Depth, opts.GFX = 1280, 1024, 32, true
	c, err := rdp.NewClient(&opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(); err != nil {
		t.Fatalf("connecting to KRDP: %v", err)
	}
	defer func() { _ = c.Close() }()
	time.Sleep(1500 * time.Millisecond)
	if err := c.SendMouse(640, 512, 0x0800); err != nil { // PTRFLAGS_MOVE
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if len(out.lines("MOVE")) == 0 {
		t.Fatal("the window saw no pointer move, so it would see no wheel event either")
	}
	events := func(gap time.Duration, flags ...uint16) func() error {
		return func() error {
			for i, f := range flags {
				if i > 0 {
					time.Sleep(gap)
				}
				if err := c.SendMouse(640, 512, f); err != nil {
					return err
				}
			}
			return nil
		}
	}
	const wheel, negative, gap = 0x0200, 0x0100, 10 * time.Millisecond
	for _, turn := range []struct {
		name string
		send func() error
	}{
		{"one event of 120", events(0, wheel|120)},
		{"one event of 240", events(0, wheel|240)},
		{"one event of 255", events(0, wheel|255)},
		{"one event of 60", events(0, wheel|60)},
		{"one event of -120", events(0, wheel|negative|(0x100-120))},
		{"one event of -240", events(0, wheel|negative|(0x100-240))},
		{"6 clicks in one PDU, as SendMouseWheel does", func() error { return c.SendMouseWheel(640, 512, 6, false) }},
		{"3 events of 240, 10 ms apart", events(gap, wheel|240, wheel|240, wheel|240)},
		{"6 events of 120, 10 ms apart", events(gap, wheel|120, wheel|120, wheel|120, wheel|120, wheel|120, wheel|120)},
	} {
		before := len(out.lines("WHEEL"))
		if err := turn.send(); err != nil {
			t.Fatalf("%s: %v", turn.name, err)
		}
		time.Sleep(900 * time.Millisecond)
		got := out.lines("WHEEL")[before:]
		t.Logf("%-44s -> %d wheel events: %s", turn.name, len(got), strings.Join(got, " | "))
	}
}
