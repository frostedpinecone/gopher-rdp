//go:build !gui

package main

import (
	"fmt"
	"log/slog"
	"os"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// guiAvailable reports that this build has no desktop viewer.
const guiAvailable = false

// guiDPR returns 1: without a viewer there is no screen to scale for.
func guiDPR() float64 { return 1.0 }

// setH264Decoder does nothing: this build draws no session itself.
func setH264Decoder(*rdp.Options, *slog.Logger) {}

// runGUIChild does nothing: this build starts no viewer windows.
func runGUIChild() {}

// runGUI reports that this build has no GUI.
func runGUI(_ *rdp.Client, _ *rdp.Options, _ []rdp.MonitorConfig, _ *os.File, _, _ int, _ *sessionLog, _ <-chan struct{}) error {
	return fmt.Errorf("GUI not available (build without -tags gui)")
}

// runGUIForm reports that this build has no GUI.
func runGUIForm(_ *rdp.Options, _, _ int, _ func(*rdp.Options) (*rdp.Client, error), _ *sessionLog, _ <-chan struct{}) (*rdp.Client, error) {
	return nil, fmt.Errorf("GUI not available (build without -tags gui)")
}
