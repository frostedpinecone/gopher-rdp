package cliprdr

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// channel records the PDUs a handler sends, in the order the sends end.
type channel struct {
	mu   sync.Mutex
	pdus [][]byte
}

// send records a copy of a PDU.
func (c *channel) send(data []byte) error {
	c.mu.Lock()
	c.pdus = append(c.pdus, slices.Clone(data))
	c.mu.Unlock()
	return nil
}

// lists returns the format IDs each recorded Format List names, in
// short format.
func (c *channel) lists() [][]uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var lists [][]uint32
	for _, pdu := range c.pdus {
		kind, _, payload, _ := decodePDU(pdu)
		if kind != CBFormatList {
			continue
		}
		ids := []uint32{}
		for _, f := range decodeFormatListShort(payload) {
			ids = append(ids, f.FormatID)
		}
		lists = append(lists, ids)
	}
	return lists
}

// response asks the handler for a format, as the server does on paste,
// and returns whether it answered with data, and the data.
func response(t *testing.T, h *Handler, c *channel, format uint32) (bool, []byte) {
	t.Helper()
	c.mu.Lock()
	before := len(c.pdus)
	c.mu.Unlock()
	h.ProcessPDU(encodeFormatDataRequest(format))
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pdus) != before+1 {
		t.Fatalf("answered a request with %d PDUs", len(c.pdus)-before)
	}
	kind, flags, payload, _ := decodePDU(c.pdus[before])
	if kind != CBFormatDataResponse {
		t.Fatalf("answered a request with type 0x%04X", kind)
	}
	return flags == CBResponseOK, payload
}

// readyHandler returns a handler past Monitor Ready, without long
// format names, and the channel it sends on.
func readyHandler() (*Handler, *channel) {
	c := &channel{}
	h := NewHandler(c.send, testLog)
	h.ProcessPDU(encodePDU(CBMonitorReady, 0, nil))
	return h, c
}

// TestLocalClipboardReplaced copies text and images in turn. Each copy
// replaces the whole local clipboard: its list names only what it holds,
// and a paste of the format it no longer holds fails.
func TestLocalClipboardReplaced(t *testing.T) {
	h, c := readyHandler()
	if got := c.lists(); !slices.EqualFunc(got, [][]uint32{{}}, slices.Equal) {
		t.Fatalf("Monitor Ready with nothing copied announced %v, want one empty list", got)
	}
	image := createTestPNG(t, 2, 2)
	if err := h.SetLocalClipboard("first"); err != nil {
		t.Fatal(err)
	}
	if err := h.SetLocalImage(image); err != nil {
		t.Fatal(err)
	}
	if ok, _ := response(t, h, c, CFUnicodeText); ok {
		t.Error("pasting text after an image was copied returned the earlier text")
	}
	if ok, _ := response(t, h, c, CFDIB); !ok {
		t.Error("pasting the copied image failed")
	}
	if err := h.SetLocalClipboard("second"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := response(t, h, c, CFDIB); ok {
		t.Error("pasting an image after text was copied returned the earlier image")
	}
	if ok, data := response(t, h, c, CFUnicodeText); !ok || textFromWire(data) != "second" {
		t.Errorf("pasting text returned %t, %q, want the copied text", ok, textFromWire(data))
	}
	want := [][]uint32{{}, {CFUnicodeText}, {CFDIB}, {CFUnicodeText}}
	if got := c.lists(); !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("copies announced %v, want %v", got, want)
	}
}

// TestRemoteCopyReplacesLocal copies text locally and then remotely.
// The remote copy owns the shared clipboard: the local text is no longer
// offered, nor carried into a new connection.
func TestRemoteCopyReplacesLocal(t *testing.T) {
	h, c := readyHandler()
	if err := h.SetLocalClipboard("local"); err != nil {
		t.Fatal(err)
	}
	h.ProcessPDU(encodeFormatListShort([]FormatListEntry{{FormatID: CFUnicodeText}}))
	if ok, _ := response(t, h, c, CFUnicodeText); ok {
		t.Error("after a remote copy, a paste in the session got the earlier local text")
	}
	if s := h.State(); s.Text != "" || s.Image != nil {
		t.Errorf("after a remote copy the state carries %+v", s)
	}
}

// TestStateCarriesOver moves a handler's state into the handler of a new
// connection. Sharing stays off, and turning it on announces the text
// copied before the reconnect.
func TestStateCarriesOver(t *testing.T) {
	old, _ := readyHandler()
	if err := old.SetLocalClipboard("kept"); err != nil {
		t.Fatal(err)
	}
	old.SetEnabled(false)
	c := &channel{}
	h := NewHandler(c.send, testLog)
	h.Restore(old.State())
	h.ProcessPDU(encodePDU(CBMonitorReady, 0, nil))
	if h.Enabled() {
		t.Error("a reconnect turned clipboard sharing back on")
	}
	if got := c.lists(); !slices.EqualFunc(got, [][]uint32{{}}, slices.Equal) {
		t.Errorf("Monitor Ready with sharing off announced %v, want one empty list", got)
	}
	h.SetEnabled(true)
	if got := c.lists(); len(got) != 2 || !slices.Equal(got[1], []uint32{CFUnicodeText}) {
		t.Errorf("turning sharing on announced %v, want the restored text", got)
	}
	if ok, data := response(t, h, c, CFUnicodeText); !ok || textFromWire(data) != "kept" {
		t.Errorf("pasting after the reconnect returned %t, %q, want the restored text", ok, textFromWire(data))
	}
}

// TestFormatListOrder holds the Monitor Ready reply's Format List on the
// channel while text is copied. The copy's list must go out after it,
// so that the last list the server receives names the text.
func TestFormatListOrder(t *testing.T) {
	c := &channel{}
	sending, release := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	h := NewHandler(func(data []byte) error {
		// Hold only the first list; a later one must not wait here.
		if binary.LittleEndian.Uint16(data) == CBFormatList && held.CompareAndSwap(false, true) {
			close(sending)
			<-release
		}
		return c.send(data)
	}, testLog)
	ready := make(chan struct{})
	go func() {
		defer close(ready)
		h.ProcessPDU(encodePDU(CBMonitorReady, 0, nil))
	}()
	<-sending
	copied := make(chan error, 1)
	go func() { copied <- h.SetLocalClipboard("late") }()
	time.Sleep(50 * time.Millisecond) // time for the copy's list, if it could go out
	close(release)
	<-ready
	if err := <-copied; err != nil {
		t.Fatal(err)
	}
	lists := c.lists()
	if len(lists) != 2 || !slices.Equal(lists[1], []uint32{CFUnicodeText}) {
		t.Errorf("the server received the lists %v, want the empty reply and then the text", lists)
	}
}

// TestSetLocalDataOffersBoth verifies that one local clipboard snapshot
// holding both text and an image advertises and serves both formats,
// and a later text-only snapshot stops offering the image.
func TestSetLocalDataOffersBoth(t *testing.T) {
	h, c := readyHandler()
	img := createTestPNG(t, 2, 2)
	if err := h.SetLocalData("cell", img); err != nil {
		t.Fatal(err)
	}
	if ok, data := response(t, h, c, CFUnicodeText); !ok || textFromWire(data) != "cell" {
		t.Errorf("text response = %t, %q, want cell", ok, textFromWire(data))
	}
	if ok, _ := response(t, h, c, CFDIB); !ok {
		t.Error("image response failed when both text and image were offered")
	}
	if err := h.SetLocalData("only", nil); err != nil {
		t.Fatal(err)
	}
	if ok, _ := response(t, h, c, CFDIB); ok {
		t.Error("image remained offered after text-only snapshot")
	}
	want := [][]uint32{{}, {CFUnicodeText, CFDIB}, {CFUnicodeText}}
	if got := c.lists(); !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("lists = %v, want %v", got, want)
	}
}

// TestWaitFormatListAck blocks until CB_FORMAT_LIST_RESPONSE arrives,
// respects context cancellation, and wakes on send error, disable, or close.
func TestWaitFormatListAck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &channel{}
		var failNext atomic.Bool
		h := NewHandler(func(data []byte) error {
			if failNext.Swap(false) {
				return io.ErrShortWrite
			}
			return c.send(data)
		}, testLog)

		h.ProcessPDU(encodePDU(CBMonitorReady, 0, nil))
		h.ProcessPDU(encodePDU(CBFormatListResponse, CBResponseOK, nil))

		if err := h.SetLocalClipboard("first"); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- h.WaitFormatList(t.Context()) }()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("WaitFormatList returned early with %v before response", err)
		default:
		}

		h.ProcessPDU(encodePDU(CBFormatListResponse, CBResponseOK, nil))
		if err := <-done; err != nil {
			t.Fatalf("WaitFormatList after response: %v", err)
		}

		// Context deadline stops waiting when no response arrives.
		if err := h.SetLocalClipboard("timeout"); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		if err := h.WaitFormatList(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("WaitFormatList timeout = %v, want DeadlineExceeded", err)
		}
		h.ProcessPDU(encodePDU(CBFormatListResponse, CBResponseOK, nil))

		// Failed send does not leave WaitFormatList waiting for an ack.
		failNext.Store(true)
		if err := h.SetLocalClipboard("failed"); !errors.Is(err, io.ErrShortWrite) {
			t.Fatalf("failed send err = %v, want ErrShortWrite", err)
		}
		if err := h.WaitFormatList(t.Context()); err != nil {
			t.Fatalf("WaitFormatList after failed send: %v", err)
		}

		// Close wakes a blocked waiter with ErrClosed.
		if err := h.SetLocalClipboard("closing"); err != nil {
			t.Fatal(err)
		}
		closedDone := make(chan error, 1)
		go func() { closedDone <- h.WaitFormatList(t.Context()) }()
		synctest.Wait()
		h.Close()
		if err := <-closedDone; !errors.Is(err, ErrClosed) {
			t.Fatalf("WaitFormatList on Close = %v, want ErrClosed", err)
		}
	})
}
