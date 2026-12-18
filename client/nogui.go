//go:build !gui

package main

import (
	"fmt"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

const guiAvailable = false

func guiDPR() float64 { return 1.0 }

func runGUIChild() {}

func runGUI(_ *rdp.Client, _ *rdp.Options, _ []rdp.MonitorConfig, _, _ int) error {
	return fmt.Errorf("GUI not available (build without -tags gui)")
}

// runGUIForm reports that this build has no GUI.
func runGUIForm(_ *rdp.Options, _, _ int, _ func(*rdp.Options) (*rdp.Client, error)) (*rdp.Client, error) {
	return nil, fmt.Errorf("GUI not available (build without -tags gui)")
}
