//go:build gui

package gui

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/frostedpinecone/gopher-rdp/protocol/cliprdr"
)

// TestClipboardFileIntent distinguishes a file-manager copy from its
// plain-text fallback and preserves a newer remote clipboard.
func TestClipboardFileIntent(t *testing.T) {
	paths := []string{"old"}
	reads := 0
	var text []string
	s := &clipboardSync{
		readFiles: func() ([]string, error) { reads++; return paths, nil },
		readText:  func() (string, error) { return "file:///tmp/name", nil },
		announce: func(value string, _ []byte) error {
			text = append(text, value)
			return nil
		},
	}
	s.focusChanged(true)
	if reads != 1 || len(text) != 0 {
		t.Fatalf("focus made %d file checks and announced %q", reads, text)
	}
	if f := s.beforePaste(); !slices.Equal(f.paths, paths) || len(text) != 0 {
		t.Fatalf("explicit paste selected %q and announced %q", f.paths, text)
	}
	s.remote.Add(1)
	if f := s.beforePaste(); len(f.paths) != 0 || f.err != nil || len(text) != 0 {
		t.Fatalf("old local selection replaced a remote copy: %+v %q", f, text)
	}
	paths = []string{"new"}
	if f := s.beforePaste(); !slices.Equal(f.paths, paths) {
		t.Fatalf("lost new local copy %q", f.paths)
	}
	paths = nil
	if f := s.beforePaste(); len(f.paths) != 0 || !slices.Equal(text, []string{"file:///tmp/name"}) {
		t.Fatalf("ordinary text paste selected %q and announced %q", f.paths, text)
	}
	before := reads
	s.disabled = true
	s.focusChanged(false)
	s.focusChanged(true)
	s.beforePaste()
	if reads != before {
		t.Error("disabled clipboard inspected a file selection")
	}
}

// TestClipboardFileManagerPaste reads two files through the actual
// clipboard handler, including the approval, ack and remote byte requests.
func TestClipboardFileManagerPaste(t *testing.T) {
	for _, outcome := range []string{"accepted", "rejected", "changed", "remote"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkFileManagerPaste(t, outcome)
			})
		})
	}
}

// checkFileManagerPaste inspects the last write at each step, using
// [synctest.Wait] to let the clipboard workers reach their next wait.
func checkFileManagerPaste(t *testing.T, outcome string) {
	t.Helper()
	var sent [][]byte
	h := cliprdr.NewHandler(func(b []byte) error {
		sent = append(sent, bytes.Clone(b))
		return nil
	}, slog.New(slog.DiscardHandler))
	defer h.Close()
	h.EnableFileStreaming()
	h.ProcessPDU([]byte{7, 0, 0, 0, 16, 0, 0, 0, 1, 0, 0, 0, 1, 0, 12, 0, 2, 0, 0, 0, 6, 0, 0, 0})
	h.ProcessPDU([]byte{1, 0, 0, 0, 0, 0, 0, 0})
	ack := []byte{3, 0, 1, 0, 0, 0, 0, 0}
	h.ProcessPDU(ack)
	paths := []string{filepath.Join(t.TempDir(), "first file"), filepath.Join(t.TempDir(), "ž.txt")}
	data := [][]byte{{0, 1, 255}, []byte("second")}
	for i, name := range paths {
		if err := os.WriteFile(name, data[i], 0600); err != nil {
			t.Fatal(err)
		}
	}
	var pastes int
	clip := &clipboardSync{
		readFiles: func() ([]string, error) { return paths, nil },
		pasteFiles: func(o *cliprdr.FileOffer) error {
			if !h.HasFileOffer(o) {
				t.Error("paste did not belong to an accepted offer")
			}
			pastes++
			return nil
		},
	}
	f := clip.beforePaste()
	offer, err := h.PrepareFiles(f.paths)
	if err != nil {
		t.Fatal(err)
	}
	d := fileDrop{paste: f, offer: offer, names: offer.Names()}
	if c := d.content(); !slices.Equal(c.buttons, []string{"Cancel", "Share and paste"}) ||
		!slices.Equal(d.names, []string{"first file", "ž.txt"}) || len(sent) != 2 {
		t.Fatalf("unexpected preview %+v, sent %d", c, len(sent))
	}
	switch outcome {
	case "changed":
		paths = paths[1:]
	case "remote":
		clip.remote.Add(1)
	}
	d.advance(clip)
	synctest.Wait()
	if outcome == "changed" || outcome == "remote" {
		if d.finished() || d.message == "" || len(sent) != 2 || pastes != 0 {
			t.Fatalf("stale review shared files: message %q, sent %d, pastes %d", d.message, len(sent), pastes)
		}
		return
	}
	if len(sent) != 3 || sent[2][0] != 2 || pastes != 0 || d.finished() {
		t.Fatalf("pending offer sent %d packets and %d pastes", len(sent), pastes)
	}
	if outcome == "rejected" {
		ack[2] = 2
	}
	h.ProcessPDU(ack)
	synctest.Wait()
	if outcome == "rejected" {
		if d.finished() || d.message == "" || pastes != 0 {
			t.Fatalf("rejected offer triggered %d pastes, message %q", pastes, d.message)
		}
		return
	}
	if !d.finished() || pastes != 1 {
		t.Fatalf("accepted offer triggered %d pastes, message %q", pastes, d.message)
	}
	checkFileContents(t, h, sent[2][8:12], &sent, data)
}

// checkFileContents requests the descriptors and each file by its index.
func checkFileContents(t *testing.T, h *cliprdr.Handler, format []byte, sent *[][]byte, data [][]byte) {
	t.Helper()
	h.ProcessPDU(append([]byte{4, 0, 0, 0, 4, 0, 0, 0}, format...))
	if got := (*sent)[3]; len(got) != 12+2*592 || binary.LittleEndian.Uint32(got[8:]) != 2 {
		t.Fatalf("unexpected file descriptor PDU length %d", len(got))
	}
	for i, index := range []byte{0, 1} {
		h.ProcessPDU([]byte{8, 0, 0, 0, 24, 0, 0, 0, 47, 0, 0, 0, index, 0, 0, 0,
			2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 16, 0, 0, 0})
		synctest.Wait()
		if len(*sent) != 5+i || !bytes.Equal((*sent)[4+i][8:], append([]byte{47, 0, 0, 0}, data[i]...)) {
			t.Fatalf("incorrect bytes for file %d", i)
		}
	}
}
