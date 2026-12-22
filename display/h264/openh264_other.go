//go:build !((linux || darwin) && (amd64 || arm64))

package h264

import (
	"errors"
	"runtime"
)

// loadOpenH264 reports that this platform has no loader for the library.
func loadOpenH264() (Decoder, error) {
	return Decoder{}, errors.New("not supported on " + runtime.GOOS + "/" + runtime.GOARCH)
}
