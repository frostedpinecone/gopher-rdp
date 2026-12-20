package web

import (
	"log/slog"
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// TestCursorQueueKeepsNewest fills a tab's pointer queue, which nothing
// reads, and queues three more updates: the three oldest go, the rest
// stay in order, and the newest is last, so the page ends on it.
func TestCursorQueueKeepsNewest(t *testing.T) {
	s := newMonitorSession(nil, slog.New(slog.DiscardHandler), 0)
	size := cap(s.cursorCh)
	var index uint16
	for range size + 3 {
		s.queueCursor(rdp.PointerUpdate{Type: rdp.PointerCached, CacheIndex: index})
		index++
	}
	if got := len(s.cursorCh); got != size {
		t.Fatalf("the queue holds %d updates, want %d", got, size)
	}
	for want := 3; want < size+3; want++ {
		if got := (<-s.cursorCh).CacheIndex; int(got) != want {
			t.Fatalf("the queue gave update %d where %d was due", got, want)
		}
	}
}
