package rdpdr

import (
	"bytes"
	"math"
	"testing"
	"time"
)

// setTimeouts sends SET_TIMEOUTS with the read interval, read
// multiplier, read constant, write multiplier and write constant, and
// returns its status.
func (ph *portHarness) setTimeouts(fields ...uint32) uint32 {
	ph.t.Helper()
	input := make([]byte, 0, 4*len(fields))
	for _, f := range fields {
		input = append(input, le32(f)...)
	}
	status, _ := ph.request(IrpDeviceControl, ioctlReq(ioctlSerialSetTimeouts, input))
	return status
}

// timedRead reads up to n bytes and returns the status, the data and how
// long the read took.
func (ph *portHarness) timedRead(n uint32) (uint32, []byte, time.Duration) {
	ph.t.Helper()
	start := time.Now()
	status, out := ph.request(IrpRead, readReq(n, 0))
	if len(out) < 4 {
		ph.t.Fatalf("read answered %x", out)
	}
	return status, out[4:], time.Since(start)
}

// sendLater writes data from the far end after d, unless the test has
// ended. A failed write shows as missing data in the read.
func (ph *portHarness) sendLater(d time.Duration, data string) {
	timer := time.AfterFunc(d, func() { _, _ = ph.master.WriteString(data) })
	ph.t.Cleanup(func() { timer.Stop() })
}

// openSerial opens a serial port on a pseudo-terminal with the given
// timeouts set.
func openSerial(t *testing.T, timeouts ...uint32) *portHarness {
	t.Helper()
	ph := newPortHarness(t, true)
	ph.open()
	if status := ph.setTimeouts(timeouts...); status != StatusSuccess {
		t.Fatalf("SET_TIMEOUTS returned %#x", status)
	}
	return ph
}

// TestSerialReadTotalTimeout reads with a 25 ms total limit and nothing
// arriving. It completes with STATUS_TIMEOUT and no data well before a
// byte the far end sends at 250 ms.
func TestSerialReadTotalTimeout(t *testing.T) {
	ph := openSerial(t, 0, 0, 25, 0, 0)
	ph.sendLater(250*time.Millisecond, "X")
	status, data, took := ph.timedRead(1)
	if status != StatusTimeout || len(data) != 0 || took < 20*time.Millisecond || took >= 200*time.Millisecond {
		t.Errorf("read returned %#x with %q after %v, want STATUS_TIMEOUT with nothing after 25 ms", status, data, took)
	}
}

// TestSerialReadPartialInput reads 4 bytes with a 100 ms total limit
// while 2 arrive. It completes with STATUS_TIMEOUT and those 2.
func TestSerialReadPartialInput(t *testing.T) {
	ph := openSerial(t, 0, 0, 100, 0, 0)
	ph.sendLater(0, "ab")
	status, data, took := ph.timedRead(4)
	if status != StatusTimeout || string(data) != "ab" || took < 80*time.Millisecond || took >= time.Second {
		t.Errorf("read returned %#x with %q after %v, want STATUS_TIMEOUT with ab after 100 ms", status, data, took)
	}
}

// TestSerialReadIntervalTimeout reads 4 bytes with a 30 ms limit between
// bytes and none for the whole read. Two bytes arrive at 60 ms, later
// than the gap but before which it does not apply, and the next two only
// at 300 ms, so the read completes with STATUS_TIMEOUT and the first two
// once the gap after them passes.
func TestSerialReadIntervalTimeout(t *testing.T) {
	ph := openSerial(t, 30, 0, 0, 0, 0)
	ph.sendLater(60*time.Millisecond, "ab")
	ph.sendLater(300*time.Millisecond, "cd")
	status, data, took := ph.timedRead(4)
	if status != StatusTimeout || string(data) != "ab" || took < 80*time.Millisecond || took >= 250*time.Millisecond {
		t.Errorf("read returned %#x with %q after %v, want STATUS_TIMEOUT with ab between 90 and 300 ms", status, data, took)
	}
}

// TestSerialImmediateRead reads with a MAXULONG interval and no total
// limit. It returns at once: with the byte waiting, then with nothing.
func TestSerialImmediateRead(t *testing.T) {
	ph := openSerial(t, math.MaxUint32, 0, 0, 0, 0)
	if _, err := ph.master.WriteString("x"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond) // let the byte reach the port
	for _, want := range []string{"x", ""} {
		status, data, took := ph.timedRead(4)
		if status != StatusSuccess || string(data) != want || took >= 100*time.Millisecond {
			t.Errorf("immediate read returned %#x with %q after %v, want success with %q at once", status, data, took, want)
		}
	}
}

// TestSerialReadFirstByte reads with a MAXULONG interval and multiplier
// and a 200 ms constant. A byte at 30 ms ends the read at once with
// success; with nothing arriving it completes with STATUS_TIMEOUT after
// 200 ms.
func TestSerialReadFirstByte(t *testing.T) {
	ph := openSerial(t, math.MaxUint32, math.MaxUint32, 200, 0, 0)
	ph.sendLater(30*time.Millisecond, "y")
	status, data, took := ph.timedRead(4)
	if status != StatusSuccess || string(data) != "y" || took >= 150*time.Millisecond {
		t.Errorf("read returned %#x with %q after %v, want success with y at 30 ms", status, data, took)
	}
	status, data, took = ph.timedRead(4)
	if status != StatusTimeout || len(data) != 0 || took < 180*time.Millisecond {
		t.Errorf("idle read returned %#x with %q after %v, want STATUS_TIMEOUT after 200 ms", status, data, took)
	}
}

// TestSerialReadWithoutLimits reads 3 bytes after the server set every
// timeout to 0, which turns them all off. The read waits for all three.
func TestSerialReadWithoutLimits(t *testing.T) {
	ph := openSerial(t, 0, 0, 0, 0, 0)
	ph.sendLater(0, "ab")
	ph.sendLater(80*time.Millisecond, "c")
	status, data, took := ph.timedRead(3)
	if status != StatusSuccess || string(data) != "abc" || took < 60*time.Millisecond {
		t.Errorf("read returned %#x with %q after %v, want success with abc after the third byte", status, data, took)
	}
}

// TestSerialWriteTimeout writes 1 MiB with a 50 ms write limit while the
// far end reads nothing. The write completes with STATUS_TIMEOUT and the
// part that fit.
func TestSerialWriteTimeout(t *testing.T) {
	ph := openSerial(t, 0, 0, 0, 0, 50)
	data := bytes.Repeat([]byte("W"), 1<<20)
	start := time.Now()
	status, out := ph.request(IrpWrite, writeReq(0, data))
	took := time.Since(start)
	if len(out) < 4 {
		t.Fatalf("write answered %x", out)
	}
	if written := int(le32Value(out)); status != StatusTimeout || written == 0 || written >= len(data) || took >= 2*time.Second {
		t.Errorf("write returned %#x with %d of %d bytes after %v, want STATUS_TIMEOUT with part of them", status, written, len(data), took)
	}
}

// TestSerialTimeoutsRefused sends SET_TIMEOUTS with a short buffer and
// with a MAXULONG read interval, multiplier and constant, which the
// Windows serial driver refuses. Both return STATUS_INVALID_PARAMETER
// and keep the earlier timeouts.
func TestSerialTimeoutsRefused(t *testing.T) {
	ph := openSerial(t, 1, 2, 3, 4, 5)
	if status := ph.setTimeouts(1, 2, 3, 4); status != StatusInvalidParameter {
		t.Errorf("a 16-byte SET_TIMEOUTS returned %#x", status)
	}
	if status := ph.setTimeouts(math.MaxUint32, math.MaxUint32, math.MaxUint32, 0, 0); status != StatusInvalidParameter {
		t.Errorf("MAXULONG read timeouts returned %#x", status)
	}
	_, out := ph.request(IrpDeviceControl, ioctlReq(ioctlSerialGetTimeouts, nil))
	want := bytes.Join([][]byte{le32(20), le32(1), le32(2), le32(3), le32(4), le32(5)}, nil)
	if !bytes.Equal(out, want) {
		t.Errorf("GET_TIMEOUTS returned %x, want the earlier %x", out, want)
	}
}

// le32Value reads the little-endian length at the start of out.
func le32Value(out []byte) uint32 {
	return uint32(out[0]) | uint32(out[1])<<8 | uint32(out[2])<<16 | uint32(out[3])<<24
}
