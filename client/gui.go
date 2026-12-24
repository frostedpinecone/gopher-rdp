//go:build gui

package main

import (
	"fmt"
	"log/slog"
	"os"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display/gui"
	"github.com/frostedpinecone/gopher-rdp/display/h264"
)

// guiAvailable reports that this build has the desktop viewer.
const guiAvailable = true

// guiDPR returns the primary monitor's device pixel ratio via Ebiten.
func guiDPR() float64 {
	return gui.DPR()
}

// setH264Decoder gives the session the best H.264 decoder on this
// computer. Without one, or with -no-avc or -no-gfx, the server uses the
// other codecs.
func setH264Decoder(opts *rdp.Options, logger *slog.Logger) {
	if opts.NoAVC || !opts.GFX {
		return
	}
	dec, err := h264.Find()
	if err != nil {
		logger.Info("H.264 is off", "component", "GUI", "reason", err)
		return
	}
	logger.Info("H.264 decoder found", "component", "GUI", "decoder", dec.Name)
	opts.NewH264Decoder = dec.New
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
// session watches the clients that Retry creates.
func runGUI(client *rdp.Client, opts *rdp.Options, monitors []rdp.MonitorConfig, logOut *os.File, w, h int, session *sessionLog, stop <-chan struct{}) error {
	options := []gui.Option{gui.AllowRetry(session.watch), gui.OnConnectFailure(session.connectFailed), gui.StopOn(stop)}
	if len(monitors) > 1 {
		monInfos := make([]gui.MonitorInfo, len(monitors))
		for i, m := range monitors {
			monInfos[i] = gui.MonitorInfo{
				X: m.X, Y: m.Y,
				Width: m.Width, Height: m.Height,
				Primary: m.Primary,
			}
		}
		return gui.RunMulti(client, opts, monInfos, logOut, options...)
	}
	return gui.Run(client, opts, w, h, options...)
}

// runGUIForm shows the connection form in a viewer window and connects
// with connect when the user submits it; see gui.RunForm.
func runGUIForm(opts *rdp.Options, w, h int, connect func(*rdp.Options) (*rdp.Client, error), session *sessionLog, stop <-chan struct{}) (*rdp.Client, error) {
	return gui.RunForm(opts, w, h, connect, gui.AllowRetry(session.watch), gui.OnConnectFailure(session.connectFailed), gui.StopOn(stop))
}
