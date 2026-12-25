//go:build gui

package gui

import (
	"image"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/protocol/cliprdr"
)

// dropDirectory gives the entries of a temporary directory the absolute
// paths supplied by the desktop viewer's drop event.
type dropDirectory struct {
	fs.FS
	dir string
}

// droppedEntry is a selected entry with its original absolute path.
type droppedEntry struct {
	fs.DirEntry
	full string
}

// AbsPath implements ebiten.AbsPather.
func (e droppedEntry) AbsPath() string { return e.full }

// ReadDir lists the selected entries without allowing recursion.
func (d dropDirectory) ReadDir(name string) ([]fs.DirEntry, error) {
	if name != "." {
		return nil, fs.ErrPermission
	}
	entries, err := fs.ReadDir(d.FS, name)
	for i, entry := range entries {
		entries[i] = droppedEntry{entry, filepath.Join(d.dir, entry.Name())}
	}
	return entries, err
}

// TestFileDropReview checks the selection, destination, initial focus,
// cancellation and pagination before the first network write.
func TestFileDropReview(t *testing.T) {
	dir := t.TempDir()
	files := dropDirectory{os.DirFS(dir), dir}
	names := []string{"a  b", "b", "c", "d", "Ž.txt"}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	paths, err := droppedPaths(files)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "folder"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := droppedPaths(files); err == nil {
		t.Fatal("accepted a selection containing a folder")
	}
	g := &game{client: &rdp.Client{}}
	g.startDrop(files)
	if g.drop.message == "" || g.drop.result != nil {
		t.Fatal("disabled sharing started a file preview")
	}
	g.dismissDrop()
	synctest.Test(t, func(t *testing.T) {
		sent := make(chan []byte, 8)
		h := cliprdr.NewHandler(func(b []byte) error {
			sent <- b
			return nil
		}, slog.New(slog.DiscardHandler))
		defer h.Close()
		h.EnableFileStreaming()
		h.ProcessPDU([]byte{7, 0, 0, 0, 16, 0, 0, 0, 1, 0, 0, 0, 1, 0, 12, 0, 2, 0, 0, 0, 6, 0, 0, 0})
		h.ProcessPDU([]byte{1, 0, 0, 0, 0, 0, 0, 0})
		if len(sent) != 2 || (<-sent)[0] != 7 || (<-sent)[0] != 2 {
			t.Fatal("missing clipboard handshake")
		}
		ack := []byte{3, 0, 1, 0, 0, 0, 0, 0}
		h.ProcessPDU(ack)
		o, err := h.PrepareFiles(paths)
		if err != nil || !slices.Equal(o.Names(), names) {
			t.Fatalf("preview %v, error %v", o, err)
		}
		d := &fileDrop{target: "desk:3390", result: make(chan dropResult, 1)}
		d.result <- dropResult{offer: o}
		if d.finished() {
			t.Fatal("preview was treated as approval")
		}
		page := d.content()
		if page.focus != 0 || !slices.Equal(page.buttons, []string{"Cancel", "Next"}) ||
			!slices.Equal(page.verbatim, append([]string{"Remote computer: desk:3390"}, names[:4]...)) {
			t.Fatalf("first page %+v", page)
		}
		g.drop = d
		g.dismissDrop()
		if g.drop != nil || len(sent) != 0 {
			t.Fatal("cancellation left the selection available")
		}
		checkFilePaste(t, h, sent, o)
	})
}

// checkFilePaste approves a second drop and checks the ordinary clipboard
// on focus, paste and a later text copy.
func checkFilePaste(t *testing.T, h *cliprdr.Handler, sent <-chan []byte, o *cliprdr.FileOffer) {
	t.Helper()
	local := "previous"
	var announced []string
	clip := &clipboardSync{
		readText: func() (string, error) { return local, nil },
		announce: func(s string, _ []byte) error {
			announced = append(announced, s)
			return nil
		},
	}
	d := &fileDrop{offer: o, names: o.Names(), target: "desk:3390", focus: 1}
	d.advance(clip)
	page := d.content()
	if page.focus != 0 || !slices.Equal(page.buttons, []string{"Cancel", "Share"}) ||
		!slices.Equal(page.verbatim, []string{"Remote computer: desk:3390", "Ž.txt"}) || len(sent) != 0 {
		t.Fatalf("last page %+v, sent %d", page, len(sent))
	}
	d.advance(clip)
	synctest.Wait()
	if len(sent) != 1 || (<-sent)[0] != 2 || d.finished() {
		t.Fatal("missing offer or closed before the server accepted")
	}
	h.ProcessPDU([]byte{3, 0, 1, 0, 0, 0, 0, 0})
	synctest.Wait()
	if !d.finished() {
		t.Fatalf("offer did not finish: %s", d.message)
	}
	clip.focusChanged(true)
	clip.beforePaste()
	local = "new"
	clip.beforePaste()
	if !slices.Equal(announced, []string{"new"}) {
		t.Errorf("announced %q after sharing, want just the new copy", announced)
	}
}

// TestFileDropLayout keeps spaces and every character of a long file
// name, and withholds approval when the whole name cannot be shown.
func TestFileDropLayout(t *testing.T) {
	name := strings.Repeat("a  b ", 46) + ".txt"
	c := dialogContent{title: "Share?", mark: formAccent, verbatim: []string{name}, buttons: []string{"Cancel", "Share"}}
	var v dialogView
	if err := v.render(&c, image.Pt(360, 720), 1); err != nil {
		t.Fatal(err)
	}
	var shown strings.Builder
	for _, line := range v.layout.lines[1:] {
		shown.WriteString(line.text)
	}
	if shown.String() != name || len(v.layout.buttons) != 2 {
		t.Fatalf("displayed %q with %d buttons", shown.String(), len(v.layout.buttons))
	}
	if err := v.render(&c, image.Pt(200, 100), 1); err != nil {
		t.Fatal(err)
	}
	defer v.image.Deallocate()
	if v.layout.lines[0].text != "Enlarge the window" || len(v.layout.buttons) != 0 {
		t.Error("offered approval with a clipped file name")
	}
}
