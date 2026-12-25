//go:build gui && !android && (amd64 || arm64)

package gui

import (
	"image"
	"image/color"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ebitengine/purego"
	"github.com/frostedpinecone/gopher-rdp/internal/xrdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/cliprdr"
)

// TestXrdpFileDropWindow drops a file twice through X11. Enter cancels
// the first preview. Only an explicit Share replaces the text on xrdp,
// and only the later Ctrl+V should reach the session.
func TestXrdpFileDropWindow(t *testing.T) {
	requireWindowTest(t)
	s := xrdptest.Start(t)
	local := requireXclip(t)
	local.set("before the drop")
	c := startXrdpViewer(t, s, "scancode")
	c.hold("keydown 37", "tap 55", "keyup 37")
	s.ExpectPresses("key Control_L", "key v")
	if got, err := s.Clipboard(); err != nil || got != "before the drop" {
		t.Fatalf("initial clipboard %q, %v", got, err)
	}
	s.ClearPresses()
	const name = "drop-test.txt"
	full := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(full, []byte("dropped contents"), 0600); err != nil {
		t.Fatal(err)
	}
	faces, err := newFormFaces(1)
	if err != nil {
		t.Fatal(err)
	}
	size := image.Pt(xrdpWindowW, xrdpWindowH)
	d := fileDrop{target: net.JoinHostPort(s.Host, strconv.Itoa(s.Port)), offer: &cliprdr.FileOffer{}, names: []string{name}}
	content := d.content()
	layout := layoutDialog(&content, faces, size, 1)
	cancel := layout.buttons[0].Add(layout.panel.Min)
	preview := []pixelWant{{cancel.Min.X, center(cancel).Y, color.NRGBA(formAccent)}}
	desktop := []pixelWant{{550, 412, color.NRGBA{255, 0, 0, 255}}}
	c.dropFile(full)
	c.waitNearPixels(size, preview)
	c.hold("tap Return")
	c.waitNearPixels(size, desktop)
	if got, err := s.Clipboard(); err != nil || got != "before the drop" {
		t.Fatalf("after Cancel clipboard %q, %v", got, err)
	}
	c.dropFile(full)
	c.waitNearPixels(size, preview)
	c.hold("tap Tab", "tap Return")
	c.waitNearPixels(size, desktop)
	c.hold("keydown 37", "tap 55", "keyup 37")
	s.ExpectPresses("key Control_L", "key v")
	got := s.MustExec("timeout 4 xclip -selection clipboard -o -target text/uri-list")
	if strings.TrimSpace(got) == "" {
		// The stock test container has no /dev/fuse. Its clipboard
		// process records the name it decoded before mounting failed.
		log := s.MustExec("cat ~/.local/share/xrdp/xrdp-chansrv*.log")
		if !strings.Contains(log, "FUSE mount on ") || !strings.Contains(log, "failed to add clip dir item "+name) {
			t.Fatal("xrdp returned an empty URI list without decoding the selection")
		}
		t.Log("xrdp decoded the approved file name, but cannot mount it without FUSE")
		return
	}
	if !strings.HasSuffix(strings.TrimSpace(got), "/"+name) {
		t.Fatalf("clipboard URI %q", got)
	}
	if body := s.MustExec("find ~/thinclient_drives -name drop-test.txt -exec cat {} +"); body != "dropped contents" {
		t.Fatalf("xrdp read %q from the drop", body)
	}
}

// dropFile acts as an Xdnd source on the window test's private display.
// The viewer must request the URI before the source publishes it.
func (c *windowChild) dropFile(full string) {
	c.t.Helper()
	win, err := strconv.ParseUint(c.window, 10, 64)
	if err != nil {
		c.t.Fatal(err)
	}
	x, err := loadXlib()
	if err != nil {
		c.t.Fatal(err)
	}
	lib, err := purego.Dlopen("libX11.so.6", purego.RTLD_LAZY)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = purego.Dlclose(lib) }()
	var create func(uintptr, uint, int32, int32, uint32, uint32, uint32, uint, uint) uint
	var own func(uintptr, uint, uint, uint) int32
	var pending func(uintptr) int32
	var change func(uintptr, uint, uint, uint, int32, int32, string, int32) int32
	purego.RegisterLibFunc(&create, lib, "XCreateSimpleWindow")
	purego.RegisterLibFunc(&own, lib, "XSetSelectionOwner")
	purego.RegisterLibFunc(&pending, lib, "XPending")
	purego.RegisterLibFunc(&change, lib, "XChangeProperty")
	display := x.openDisplay(0)
	if display == 0 {
		c.t.Fatal("cannot open test display")
	}
	defer x.closeDisplay(display)
	source := create(display, x.defaultRoot(display), 0, 0, 1, 1, 0, 0, 0)
	selection := x.internAtom(display, "XdndSelection", false)
	target := x.internAtom(display, "text/uri-list", false)
	own(display, selection, source, xCurrentTime)
	// XClientMessageEvent carries the source window, version and type.
	enter := xEvent{33, 0, 0, 0, uint(win), x.internAtom(display, "XdndEnter", false), 32, source, 5 << 24, target}
	drop := xEvent{33, 0, 0, 0, uint(win), x.internAtom(display, "XdndDrop", false), 32, source}
	x.sendEvent(display, uint(win), false, 0, &enter)
	x.sendEvent(display, uint(win), false, 0, &drop)
	x.flush(display)
	receive := func() xEvent {
		deadline := time.Now().Add(msgTimeout)
		for pending(display) == 0 {
			if time.Now().After(deadline) {
				c.t.Fatal("missing Xdnd event")
			}
			time.Sleep(time.Millisecond)
		}
		var event xEvent
		x.nextEvent(display, &event)
		return event
	}
	req := receive()
	// SelectionRequest contains owner, requestor, selection, target,
	// property and time. SelectionNotify omits the owner.
	if req.eventType() != 30 || req[5] != uint(win) || req[6] != selection || req[7] != target {
		c.t.Fatalf("unexpected selection request %v", req)
	}
	uri := (&url.URL{Scheme: "file", Path: full}).String() + "\r\n"
	if len(uri) > math.MaxInt32 {
		c.t.Fatal("file URI too long")
	}
	change(display, uint(win), req[8], target, 8, 0, uri, int32(len(uri)))
	notify := xEvent{31, 0, 0, 0, uint(win), selection, target, req[8], req[9]}
	x.sendEvent(display, uint(win), false, 0, &notify)
	x.flush(display)
	// Keep the source window alive until the target sends XdndFinished.
	end := receive()
	if end.eventType() != 33 || end[5] != x.internAtom(display, "XdndFinished", false) || end[8] == 0 {
		c.t.Fatalf("viewer rejected the drop: %v", end)
	}
}
