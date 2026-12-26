package rdp

import (
	"strings"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/xrdptest"
)

// TestReviewXrdpWheel logs how many wheel button presses xrdp gives X for
// wheel events of several rotations and for a turn of several clicks sent
// at once and paced, for docs-internal/WHEEL_TURNS.md. It checks nothing.
//
//	GOPHER_RDP_XRDP=1 GOFLAGS=-overlay=testdata/review/wheel.json go test -count=1 -v -run '^TestReviewXrdpWheel$' .
func TestReviewXrdpWheel(t *testing.T) {
	s := xrdptest.Start(t)
	c := xrdpClient(t, s, nil)
	if err := c.SendMouse(100, 100, 0x0800); err != nil { // PTRFLAGS_MOVE
		t.Fatal(err)
	}
	paced := func(clicks int) func() error {
		return func() error {
			for range clicks {
				if err := c.SendMouseWheel(100, 100, 1, false); err != nil {
					return err
				}
				time.Sleep(2 * time.Millisecond)
			}
			return nil
		}
	}
	for _, turn := range []struct {
		name string
		send func() error
	}{
		{"6 clicks in one PDU, as SendMouseWheel does", func() error { return c.SendMouseWheel(100, 100, 6, false) }},
		{"one event of 240", func() error { return c.SendMouse(100, 100, 0x0200|240) }},
		{"one event of 255", func() error { return c.SendMouse(100, 100, 0x0200|255) }},
		{"one event of 60", func() error { return c.SendMouse(100, 100, 0x0200|60) }},
		{"6 clicks, an event each, 2 ms apart", paced(6)},
		{"20 clicks, an event each, 2 ms apart", paced(20)},
	} {
		s.ClearPresses()
		if err := turn.send(); err != nil {
			t.Fatalf("%s: %v", turn.name, err)
		}
		time.Sleep(1500 * time.Millisecond)
		names := s.PressNames()
		t.Logf("%-44s -> %2d presses (%s)", turn.name, len(names), strings.Join(names[:min(len(names), 2)], ", "))
	}
}
