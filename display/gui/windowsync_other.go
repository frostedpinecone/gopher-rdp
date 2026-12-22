//go:build gui && (!linux || android || !(amd64 || arm64))

package gui

import "log/slog"

// hideWindow does nothing: only X11 windows need showWindow.
func hideWindow() {}

// showWindow does nothing: the window is not hidden.
func showWindow(*slog.Logger) {}
