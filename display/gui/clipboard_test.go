//go:build gui

package gui

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/cliprdr"
)

// clipCall records one clipboard announcement from clipboardSync.
type clipCall struct {
	text string
	img  []byte
}

// TestClipboardSyncOwnership checks focus/paste syncing, unchanged
// remote-to-remote paste preservation, and combined text+image snapshots.
func TestClipboardSyncOwnership(t *testing.T) {
	var (
		localText string
		localImg  []byte
		calls     []clipCall
	)
	s := &clipboardSync{
		images:     true,
		readText:   func() (string, error) { return localText, nil },
		readImage:  func() ([]byte, error) { return localImg, nil },
		writeText:  func(text string) error { localText, localImg = text, nil; return nil },
		writeImage: func(png []byte) error { localText, localImg = "", bytes.Clone(png); return nil },
		announce: func(text string, png []byte) error {
			calls = append(calls, clipCall{text: text, img: bytes.Clone(png)})
			return nil
		},
		log: slog.New(slog.DiscardHandler),
	}

	// Empty local clipboard announces nothing.
	if s.syncLocal() || len(calls) != 0 {
		t.Fatalf("empty clipboard announced %+v", calls)
	}

	// First local text copy announces once; repeated focus/paste does not.
	localText = "local1"
	if !s.syncLocal() || len(calls) != 1 || calls[0].text != "local1" || calls[0].img != nil {
		t.Fatalf("first sync got %+v", calls)
	}
	if s.syncLocal() || len(calls) != 1 {
		t.Fatalf("unchanged local text re-announced: %+v", calls)
	}

	// Remote text writes locally and updates the snapshot, so a
	// remote-to-remote paste does not clobber rich remote formats.
	s.writeRemoteText("remote1")
	s.beforePaste()
	if len(calls) != 1 {
		t.Fatalf("remote-to-remote paste re-announced: %+v", calls)
	}

	// A local copy holding both text and a PNG preview announces both.
	pngBytes := []byte{0x89, 'P', 'N', 'G'}
	localText, localImg = "cell", pngBytes
	if !s.syncLocal() || len(calls) != 2 || calls[1].text != "cell" || !bytes.Equal(calls[1].img, pngBytes) {
		t.Fatalf("combined snapshot got %+v", calls)
	}

	// If the remote copies a file (local stays "cell"+png), pasting in
	// the remote session must not overwrite the remote clipboard.
	s.beforePaste()
	if len(calls) != 2 {
		t.Fatalf("unchanged local snapshot clobbered remote file copy: %+v", calls)
	}

	// Remote image updates the snapshot so pasting it remotely is a no-op.
	remotePNG := []byte{0x89, 'P', 'N', 'G', 0x01}
	s.writeRemoteImage(remotePNG)
	s.beforePaste()
	if len(calls) != 2 {
		t.Fatalf("remote image paste re-uploaded DIB: %+v", calls)
	}

	// New local text after a remote copy is announced.
	localText, localImg = "local2", nil
	s.beforePaste()
	if len(calls) != 3 || calls[2].text != "local2" {
		t.Fatalf("new local copy got %+v", calls)
	}
}

// waitHandlerAck waits up to timeout for h's pending CB_FORMAT_LIST reply.
func waitHandlerAck(ctx context.Context, h *cliprdr.Handler) func(time.Duration) error {
	return func(timeout time.Duration) error {
		waitCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return h.WaitFormatList(waitCtx)
	}
}

// TestClipboardBeforePasteWaitsForAck verifies that beforePaste holds
// until the server sends CB_FORMAT_LIST_RESPONSE (or the timeout ends),
// ordering the announcement ahead of the Ctrl+V keystroke.
func TestClipboardBeforePasteWaitsForAck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var events []string
		h := cliprdr.NewHandler(func([]byte) error {
			mu.Lock()
			events = append(events, "format-list")
			mu.Unlock()
			return nil
		}, slog.New(slog.DiscardHandler))
		// Complete Monitor Ready handshake + ack its initial list.
		h.ProcessPDU([]byte{0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00})
		h.ProcessPDU([]byte{0x03, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00})
		events = nil

		localText := "fresh"
		s := &clipboardSync{
			readText:  func() (string, error) { return localText, nil },
			readImage: func() ([]byte, error) { return nil, nil },
			announce:  h.SetLocalData,
			waitAck:   waitHandlerAck(t.Context(), h),
			log:       slog.New(slog.DiscardHandler),
		}

		pasted := make(chan struct{})
		go func() {
			s.beforePaste()
			mu.Lock()
			events = append(events, "key-v")
			mu.Unlock()
			close(pasted)
		}()
		synctest.Wait()

		select {
		case <-pasted:
			t.Fatal("paste keystroke went out before CB_FORMAT_LIST_RESPONSE")
		default:
		}

		// Deliver CB_FORMAT_LIST_RESPONSE and verify key-v runs after it.
		mu.Lock()
		events = append(events, "format-list-response")
		mu.Unlock()
		h.ProcessPDU([]byte{0x03, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00})
		<-pasted

		mu.Lock()
		got := append([]string(nil), events...)
		mu.Unlock()
		want := []string{"format-list", "format-list-response", "key-v"}
		if len(got) != len(want) {
			t.Fatalf("events = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("events = %v, want %v", got, want)
			}
		}

		// If the server never answers, beforePaste still returns after timeout.
		localText = "slow"
		start := time.Now()
		s.beforePaste()
		if elapsed := time.Since(start); elapsed < pasteAckTimeout {
			t.Errorf("unacked paste returned after %v, want at least %v", elapsed, pasteAckTimeout)
		}
	})
}

// TestBrokerForwardChildClipboard verifies that the multi-monitor broker
// skips unchanged remote text from another monitor and holds until
// CB_FORMAT_LIST_RESPONSE when forwarding changed local text.
func TestBrokerForwardChildClipboard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sent int
		h := cliprdr.NewHandler(func([]byte) error {
			sent++
			return nil
		}, slog.New(slog.DiscardHandler))
		h.ProcessPDU([]byte{0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00})
		h.ProcessPDU([]byte{0x03, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00})
		sent = 0

		s := &brokerState{
			log:          slog.New(slog.DiscardHandler),
			lastClipText: "remote1",
			hasClipText:  true,
		}
		wait := waitHandlerAck(t.Context(), h)
		// Secondary monitor forwarding unchanged remote text is a no-op.
		s.forwardClipboardText("remote1", h.SetLocalClipboard, wait)
		if sent != 0 {
			t.Fatalf("unchanged remote text sent %d PDUs, want 0", sent)
		}

		// New local text announces and waits for CB_FORMAT_LIST_RESPONSE.
		done := make(chan struct{})
		go func() {
			s.forwardClipboardText("local2", h.SetLocalClipboard, wait)
			close(done)
		}()
		synctest.Wait()
		if sent != 1 {
			t.Fatalf("new local text sent %d PDUs, want 1", sent)
		}
		select {
		case <-done:
			t.Fatal("broker returned before CB_FORMAT_LIST_RESPONSE")
		default:
		}
		h.ProcessPDU([]byte{0x03, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00})
		<-done
	})
}

// TestClipboardFocus checks that the local clipboard is read and
// announced when the window gains the focus, not on every focused tick,
// and again after the focus left and came back.
func TestClipboardFocus(t *testing.T) {
	reads := 0
	local := "copied"
	var announced []string
	s := &clipboardSync{
		readText: func() (string, error) { reads++; return local, nil },
		announce: func(text string, _ []byte) error { announced = append(announced, text); return nil },
		log:      slog.New(slog.DiscardHandler),
	}
	for i, tick := range []struct {
		focused bool
		local   string
		reads   int
	}{
		{false, "copied", 0}, {true, "copied", 1}, {true, "copied", 1},
		{false, "copied elsewhere", 1}, {true, "copied elsewhere", 2}, {true, "copied elsewhere", 2},
	} {
		local = tick.local
		s.focusChanged(tick.focused)
		if reads != tick.reads {
			t.Fatalf("tick %d: %d clipboard reads, want %d", i, reads, tick.reads)
		}
	}
	if !slices.Equal(announced, []string{"copied", "copied elsewhere"}) {
		t.Errorf("announced %q, want each copy once", announced)
	}
}

// TestBrokerRemembersRemoteText checks that text copied in the session
// goes to the primary window and is not sent back when a window pastes
// it into the session.
func TestBrokerRemembersRemoteText(t *testing.T) {
	children := []*childProc{{writeCh: make(chan []byte, 1)}, {writeCh: make(chan []byte, 1)}}
	s := &brokerState{log: slog.New(slog.DiscardHandler),
		monitors: []MonitorInfo{{}, {Primary: true}}, children: children}
	s.remoteClipboardText("from the session")
	if kind, payload, err := ReadMsg(bytes.NewReader(<-children[1].writeCh), nil); err != nil ||
		kind != MsgClipboard || string(payload) != "from the session" {
		t.Fatalf("the primary window got %d %q, %v, want the text", kind, payload, err)
	}
	sent := 0
	s.forwardClipboardText("from the session", func(string) error { sent++; return nil },
		func(time.Duration) error { return nil })
	if sent != 0 {
		t.Errorf("pasting the session's own text back announced it %d times", sent)
	}
}
