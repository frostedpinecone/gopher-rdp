//go:build gui

package main

import (
	"fmt"
	"os"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display/gui"
)

// guiAvailable reports that this build has the desktop viewer.
const guiAvailable = true

// guiDPR returns the primary monitor's device pixel ratio via Ebiten.
func guiDPR() float64 {
	return gui.DPR()
}

// runGUIChild runs a viewer window and exits when the multi-display
// broker started this process for one.
func runGUIChild() {
	if os.Getenv("GOPHER_RDP_CHILD") != "" {
		if err := gui.RunChild(); err != nil {
			fmt.Fprintf(os.Stderr, "child error: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
}

// runGUI runs the desktop viewer for a connected client: one window,
// or one window per monitor, whose processes log to logOut when set.
func runGUI(client *rdp.Client, opts *rdp.Options, monitors []rdp.MonitorConfig, logOut *os.File, w, h int) error {
	if len(monitors) > 1 {
		monInfos := make([]gui.MonitorInfo, len(monitors))
		for i, m := range monitors {
			monInfos[i] = gui.MonitorInfo{
				X: m.X, Y: m.Y,
				Width: m.Width, Height: m.Height,
				Primary: m.Primary,
			}
		}
		return gui.RunMulti(client, opts, monInfos, logOut)
	}
	return gui.Run(client, opts, w, h)
}

// runGUIForm shows the connection form in a viewer window and connects
// with connect when the user submits it; see gui.RunForm.
func runGUIForm(opts *rdp.Options, w, h int, connect func(*rdp.Options) (*rdp.Client, error)) (*rdp.Client, error) {
	return gui.RunForm(opts, w, h, connect)
}
