package rdp

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/wintest"
)

// TestWindowsPasteDelay measures how often Ctrl+V pastes an older copy
// into a text box in the Windows session: V goes a while after Windows
// acknowledged the offer of a new copy, which itself came a while after
// the last paste. Windows acknowledges an offer that comes right after a
// paste, but programs still paste the older copy. The test logs the
// counts and fails only when a paste does not arrive. It takes about
// three minutes and runs only with GOPHER_RDP_WINDOWS_PASTE=1.
func TestWindowsPasteDelay(t *testing.T) {
	if os.Getenv("GOPHER_RDP_WINDOWS_PASTE") != "1" {
		t.Skip("a measurement: set GOPHER_RDP_WINDOWS_PASTE=1 to run it")
	}
	s := wintest.Start(t)
	c := windowsClient(t, s, nil)
	s.StartText("en-US")
	s.FocusText(func() { click(t, c, 200, 150) })
	offer := func(text string) {
		if err := c.SetClipboard(text); err != nil {
			t.Fatal(err)
		}
		if err := c.WaitClipboardAck(wintest.Wait); err != nil {
			t.Fatal(err)
		}
	}
	paste := func(text string) string {
		before := s.Text()
		if err := c.SendKeyboard(0x1D, true); err != nil { // Left Ctrl
			t.Fatal(err)
		}
		tap(t, c, 0x2F) // V
		if err := c.SendKeyboard(0x1D, false); err != nil {
			t.Fatal(err)
		}
		wintest.Eventually(t, func() string {
			if s.Text() == before {
				return "nothing was pasted for " + text
			}
			return ""
		})
		return strings.TrimPrefix(s.Text(), before)
	}
	n := 0
	for _, tt := range []struct{ gap, delay time.Duration }{
		{0, 0},
		{0, 200 * time.Millisecond},
		{0, time.Second},
		{500 * time.Millisecond, 0},
		{time.Second, 0},
		{2 * time.Second, 0},
	} {
		const rounds = 10
		stale := 0
		for range rounds {
			n++
			time.Sleep(1500 * time.Millisecond)
			offer(fmt.Sprintf("old %d;", n))
			time.Sleep(500 * time.Millisecond)
			paste("the old copy")
			time.Sleep(tt.gap)
			text := fmt.Sprintf("new %d;", n)
			offer(text)
			time.Sleep(tt.delay)
			if paste("the new copy") != text {
				stale++
			}
		}
		t.Logf("copied %v after the last paste, V %v after the acknowledgement: %d of %d pastes were stale",
			tt.gap, tt.delay, stale, rounds)
	}
}
