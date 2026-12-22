//go:build gui && !android && (amd64 || arm64)

package gui

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"

	"github.com/hajimehoshi/ebiten/v2"
)

// windowShown runs the first showWindow of this process, which has one
// viewer window.
var windowShown sync.Once

// hideWindow makes Ebitengine create the window hidden, for showWindow
// to prepare and show. Call it before the game loop starts.
func hideWindow() { ebiten.SetWindowVisible(false) }

// showWindow shows the window that hideWindow kept hidden, after
// withdrawing its offer to synchronize resizes. Each window's first
// Update calls it. Later calls do nothing.
//
// Ebitengine 2.10 offers _NET_WM_SYNC_REQUEST and also rewrites the
// window's hints whenever its size changes. KWin (6.8.4, x11window.cpp)
// answers a hint change with the size from before the pending resize, so
// a window dragged by its edge jumps back. KWin reads the offer when the
// window appears, so it has to go before that.
func showWindow(log *slog.Logger) {
	windowShown.Do(func() {
		if err := withdrawSync(); err != nil {
			log.Warn("window resizing may jump back", "error", err)
		}
		ebiten.SetWindowVisible(true)
	})
}

// withdrawSync removes the property that names the synchronization
// counter from this process's windows. It uses an X connection of its
// own, as the keyboard grab does.
func withdrawSync() error {
	x, err := loadXlib()
	if err != nil {
		return err
	}
	display := x.openDisplay(0)
	if display == 0 {
		return errors.New("cannot open the X display")
	}
	defer x.closeDisplay(display)
	counter := x.internAtom(display, "_NET_WM_SYNC_REQUEST_COUNTER", true)
	pidAtom := x.internAtom(display, "_NET_WM_PID", true)
	if counter == 0 {
		return nil // nothing offers it
	}
	pid := os.Getpid()
	if pidAtom == 0 || pid < 0 {
		return errors.New("no window has a _NET_WM_PID")
	}
	// Reading a window that its client destroys meanwhile would end this
	// process, so no other client may run until the search is over.
	x.grabServer(display)
	defer x.ungrabServer(display)
	k := &keyboardGrab{x: x, display: display}
	found := 0
	for _, w := range k.children(x.defaultRoot(display)) {
		if k.windowPID(w, pidAtom) == uint(pid) {
			x.deleteProperty(display, w, counter)
			found++
		}
	}
	x.sync(display, false)
	if found == 0 {
		return fmt.Errorf("process %d has no X11 window", pid)
	}
	return nil
}
