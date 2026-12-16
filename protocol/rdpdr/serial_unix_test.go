//go:build !windows

package rdpdr

import "testing"

// TestSerialBaudRateMapping checks termios speeds and the fallback rate.
func TestSerialBaudRateMapping(t *testing.T) {
	tests := []struct {
		baud  uint32
		speed uint32
	}{
		{9600, b9600},
		{19200, b19200},
		{38400, b38400},
		{57600, b57600},
		{115200, b115200},
		{230400, b230400},
		{460800, b460800},
		{300, b300},
		{1200, b1200},
		{2400, b2400},
		{4800, b4800},
		{50, b50},
		{99999, b9600}, // unknown → default 9600
	}

	for _, tc := range tests {
		speed := baudToSpeed(tc.baud)
		if speed != tc.speed {
			t.Errorf("baudToSpeed(%d) = 0x%X, want 0x%X", tc.baud, speed, tc.speed)
		}
	}
}

// TestSerialSpeedToBaudRoundTrip checks both conversions for each rate.
func TestSerialSpeedToBaudRoundTrip(t *testing.T) {
	bauds := []uint32{50, 75, 110, 134, 150, 200, 300, 600, 1200, 1800, 2400, 4800,
		9600, 19200, 38400, 57600, 115200, 230400, 460800}

	for _, baud := range bauds {
		speed := baudToSpeed(baud)
		got := speedToBaud(speed)
		if got != baud {
			t.Errorf("round-trip failed: baud %d → speed 0x%X → baud %d", baud, speed, got)
		}
	}
}
