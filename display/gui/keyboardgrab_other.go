//go:build gui && (!linux || android || !(amd64 || arm64))

package gui

import "log/slog"

// keyboardGrab stands in for the keyboard grab, which only Linux builds
// for amd64 and arm64 have.
type keyboardGrab struct{}

// newKeyboardGrab returns nil: this build has no keyboard grab.
func newKeyboardGrab(bool, *slog.Logger) *keyboardGrab { return nil }

// update does nothing.
func (*keyboardGrab) update(bool) {}
