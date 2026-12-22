//go:build gui && !android && (amd64 || arm64)

package gui

import (
	"strconv"
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// TestSyncOfferWindow reads the X11 properties of each kind of viewer
// window once it is on the screen. Ebitengine still offers to
// synchronize resizes in WM_PROTOCOLS, but the counter that KWin looks
// for is gone. scripts/kwin-resize-test.sh drags a window in KWin.
func TestSyncOfferWindow(t *testing.T) {
	requireWindowTest(t)
	x, err := loadXlib()
	if err != nil {
		t.Fatal(err)
	}
	display := x.openDisplay(0)
	if display == 0 {
		t.Fatal("cannot open the X display")
	}
	defer x.closeDisplay(display)
	hasProperty := func(window uint, name string) bool {
		var actualType, n, bytesAfter uint
		var format int32
		var data *longList
		x.getLongProperty(display, window, x.internAtom(display, name, false), 0, 1, false, xAnyPropertyType,
			&actualType, &format, &n, &bytesAfter, &data)
		if data != nil {
			x.freeLongs(data)
		}
		return n > 0
	}
	for _, tt := range []struct {
		name string
		open func(t *testing.T) *windowChild
	}{
		{"monitor", func(t *testing.T) *windowChild {
			t.Helper()
			return startWindowChild(t, false, rdp.KeyboardScancode)
		}},
		{"session", func(t *testing.T) *windowChild {
			t.Helper()
			c := startTestProcess(t, windowSessionEnv+"=1")
			c.window = c.findWindow(`^gopher-rdp$`)
			return c
		}},
		{"form", func(t *testing.T) *windowChild {
			t.Helper()
			c := startTestProcess(t, windowFormEnv+"=1")
			c.window = c.findWindow(formTitleBar)
			return c
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := tt.open(t)
			c.run("search", "--sync", "--onlyvisible", "--pid", strconv.Itoa(c.cmd.Process.Pid))
			window, err := strconv.ParseUint(c.window, 10, 32)
			if err != nil {
				t.Fatal(err)
			}
			if !hasProperty(uint(window), "WM_PROTOCOLS") {
				t.Fatal("cannot read the window's properties")
			}
			if hasProperty(uint(window), "_NET_WM_SYNC_REQUEST_COUNTER") {
				t.Error("the window still offers to synchronize resizes")
			}
		})
	}
}
