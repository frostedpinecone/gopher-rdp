//go:build !windows

package rdpdr

import (
	"encoding/binary"
	"log/slog"
	"testing"
)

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

// TestSerialTimeoutsRoundTrip checks that GET_TIMEOUTS returns what
// SET_TIMEOUTS set. Unix accepts any timeouts without the port; Windows
// applies them to the port, so the call there needs an open one.
func TestSerialTimeoutsRoundTrip(t *testing.T) {
	var sent [][]byte
	sendFn := func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}

	h := NewHandler(sendFn, slog.New(slog.DiscardHandler), "PC")
	dev := NewSerialDevice(1, "COM1", "/dev/null", slog.New(slog.DiscardHandler))

	// Set timeouts
	var input [20]byte
	binary.LittleEndian.PutUint32(input[0:4], 100)   // ReadIntervalTimeout
	binary.LittleEndian.PutUint32(input[4:8], 200)   // ReadTotalTimeoutMultiplier
	binary.LittleEndian.PutUint32(input[8:12], 300)  // ReadTotalTimeoutConstant
	binary.LittleEndian.PutUint32(input[12:16], 400) // WriteTotalTimeoutMultiplier
	binary.LittleEndian.PutUint32(input[16:20], 500) // WriteTotalTimeoutConstant

	dev.ioctlSetTimeouts(h, &IORequest{DeviceID: 1, CompletionID: 1}, input[:], invalidPortHandle)

	if len(sent) != 1 {
		t.Fatalf("expected 1 response, got %d", len(sent))
	}
	status := binary.LittleEndian.Uint32(sent[0][12:16])
	if status != StatusSuccess {
		t.Fatalf("set timeouts status = 0x%08X, want SUCCESS", status)
	}

	// Get timeouts
	sent = sent[:0]
	dev.ioctlGetTimeouts(h, &IORequest{DeviceID: 1, CompletionID: 2})

	if len(sent) != 1 {
		t.Fatalf("expected 1 response, got %d", len(sent))
	}
	resp := sent[0]
	respStatus := binary.LittleEndian.Uint32(resp[12:16])
	if respStatus != StatusSuccess {
		t.Fatalf("get timeouts status = 0x%08X, want SUCCESS", respStatus)
	}

	// Output: header(16) + OutputBufferLength(4) + data(20) = 40
	if len(resp) < 16+4+20 {
		t.Fatalf("response too short: %d", len(resp))
	}
	outLen := binary.LittleEndian.Uint32(resp[16:20])
	if outLen != 20 {
		t.Fatalf("output buffer length = %d, want 20", outLen)
	}

	data := resp[20:]
	if binary.LittleEndian.Uint32(data[0:4]) != 100 {
		t.Errorf("ReadIntervalTimeout = %d, want 100", binary.LittleEndian.Uint32(data[0:4]))
	}
	if binary.LittleEndian.Uint32(data[4:8]) != 200 {
		t.Errorf("ReadTotalTimeoutMultiplier = %d, want 200", binary.LittleEndian.Uint32(data[4:8]))
	}
	if binary.LittleEndian.Uint32(data[8:12]) != 300 {
		t.Errorf("ReadTotalTimeoutConstant = %d, want 300", binary.LittleEndian.Uint32(data[8:12]))
	}
	if binary.LittleEndian.Uint32(data[12:16]) != 400 {
		t.Errorf("WriteTotalTimeoutMultiplier = %d, want 400", binary.LittleEndian.Uint32(data[12:16]))
	}
	if binary.LittleEndian.Uint32(data[16:20]) != 500 {
		t.Errorf("WriteTotalTimeoutConstant = %d, want 500", binary.LittleEndian.Uint32(data[16:20]))
	}
}
