package rdp

import (
	"bytes"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/pointer"
)

// newPointerClient returns a client that takes pointer updates without a
// connection.
func newPointerClient() *Client {
	return &Client{logPdu: discardLogger, logPtr: discardLogger}
}

// showShape gives the client a one-pixel pointer shape at cache index i.
func showShape(c *Client, i uint16) {
	c.cacheAndNotifyPointer(&pointer.Update{CacheIndex: i, Width: 1, Height: 1, Data: []byte{1, 2, 3, 255}})
}

// pointerSteps are the ways a session can leave its current pointer, the
// last update in each being that pointer.
var pointerSteps = []struct {
	name string
	show func(*Client)
}{
	{"hidden", func(c *Client) { c.handlePointerNull() }},
	{"system", func(c *Client) { c.handlePointerDefault() }},
	{"shape", func(c *Client) { showShape(c, 4) }},
	{"cached shape", func(c *Client) {
		showShape(c, 4)
		c.handlePointerDefault()
		c.handlePointerCached([]byte{4, 0})
	}},
}

// TestPointerForLateCallback leaves each kind of current pointer, then
// sets a callback: it gets that pointer once before OnPointer returns,
// as the last update a callback set from the start got, and a callback
// set from the start gets no update twice.
func TestPointerForLateCallback(t *testing.T) {
	for _, step := range pointerSteps {
		t.Run(step.name, func(t *testing.T) {
			early := newPointerClient()
			var all []*PointerUpdate
			early.OnPointer(func(u *PointerUpdate) { all = append(all, u) })
			step.show(early)
			if len(all) == 0 {
				t.Fatal("the callback set from the start got nothing")
			}
			last := all[len(all)-1]
			late := newPointerClient()
			step.show(late)
			var got []*PointerUpdate
			late.OnPointer(func(u *PointerUpdate) { got = append(got, u) })
			if len(got) != 1 || got[0].Type != last.Type || got[0].CacheIndex != last.CacheIndex || !bytes.Equal(got[0].Data, last.Data) {
				t.Fatalf("a callback set afterwards got %d updates %+v, want only the current pointer %+v", len(got), got, last)
			}
			if n := len(all); n != countUpdates(step.name) {
				t.Errorf("the callback set from the start got %d updates", n)
			}
		})
	}
}

// countUpdates is how many updates a pointerSteps entry sends.
func countUpdates(name string) int {
	if name == "cached shape" {
		return 3
	}
	return 1
}

// TestPointerReplacedDuringDelivery sets a callback while the one it
// replaces is still taking a hidden pointer. The new one gets that pointer
// at once and the next update after it.
func TestPointerReplacedDuringDelivery(t *testing.T) {
	c := newPointerClient()
	entered, release, delivered := make(chan struct{}), make(chan struct{}), make(chan struct{})
	c.OnPointer(func(u *PointerUpdate) {
		if u.Type == PointerNull {
			close(entered)
			<-release
		}
	})
	go func() {
		c.handlePointerNull()
		close(delivered)
	}()
	waitFor(t, entered, "the first callback never got the hidden pointer")
	var got []byte
	c.OnPointer(func(u *PointerUpdate) { got = append(got, u.Type) })
	close(release)
	waitFor(t, delivered, "the hidden pointer's delivery never ended")
	c.handlePointerDefault()
	if want := []byte{PointerNull, PointerDefault}; !slices.Equal(got, want) {
		t.Errorf("the new callback got %v, want %v", got, want)
	}
}

// TestPointerDuringReplay delivers an update while a new callback is
// still taking the current pointer it was set with. The update waits
// for that call and follows it.
func TestPointerDuringReplay(t *testing.T) {
	c := newPointerClient()
	c.handlePointerNull()
	var mu sync.Mutex
	var got []byte
	inReplay, release, registered, delivered := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		c.OnPointer(func(u *PointerUpdate) {
			if u.Type == PointerNull {
				close(inReplay)
				<-release
			}
			mu.Lock()
			got = append(got, u.Type)
			mu.Unlock()
		})
		close(registered)
	}()
	waitFor(t, inReplay, "the new callback never got the current pointer")
	go func() {
		c.handlePointerDefault()
		close(delivered)
	}()
	select {
	case <-delivered:
		t.Error("an update reached the callback while it was taking the current pointer")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	waitFor(t, registered, "OnPointer never returned")
	waitFor(t, delivered, "the update never reached the callback")
	mu.Lock()
	defer mu.Unlock()
	if want := []byte{PointerNull, PointerDefault}; !slices.Equal(got, want) {
		t.Errorf("the callback got %v, want %v", got, want)
	}
}

// waitFor waits up to 5 seconds for ch to close, and fails with msg
// otherwise.
func waitFor(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal(msg)
	}
}

// TestPointerAfterReconnect clears the drawing state, as each reconnect
// attempt does, after the session hid its pointer. The callback gets the
// default pointer once, and a callback set afterwards gets that one. A
// session that never showed a pointer gives none.
func TestPointerAfterReconnect(t *testing.T) {
	c := newPointerClient()
	var got []byte
	c.OnPointer(func(u *PointerUpdate) { got = append(got, u.Type) })
	c.handlePointerNull()
	c.clearDrawing()
	c.clearDrawing()
	if want := []byte{PointerNull, PointerDefault}; !slices.Equal(got, want) {
		t.Errorf("across two reconnect attempts the callback got %v, want %v", got, want)
	}
	var late []byte
	c.OnPointer(func(u *PointerUpdate) { late = append(late, u.Type) })
	if want := []byte{PointerDefault}; !slices.Equal(late, want) {
		t.Errorf("a callback set after the reconnect got %v, want %v", late, want)
	}
	fresh := newPointerClient()
	calls := 0
	fresh.OnPointer(func(*PointerUpdate) { calls++ })
	fresh.clearDrawing()
	if calls != 0 {
		t.Errorf("a session that never showed a pointer gave %d updates on reconnect", calls)
	}
}

// TestPointerAfterClose closes a client whose session hid its pointer.
// A callback set afterwards gets nothing.
func TestPointerAfterClose(t *testing.T) {
	c, err := NewClient(&Options{Host: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	c.handlePointerNull()
	before := 0
	c.OnPointer(func(*PointerUpdate) { before++ })
	if before != 1 {
		t.Fatalf("a callback set before Close got %d updates, want the hidden pointer", before)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	after := 0
	c.OnPointer(func(*PointerUpdate) { after++ })
	if after != 0 {
		t.Errorf("a callback set after Close got %d updates", after)
	}
}
