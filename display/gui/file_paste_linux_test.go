//go:build gui

package gui

import (
	"image"
	"image/color"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/display"
	"github.com/frostedpinecone/gopher-rdp/internal/xrdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/cliprdr"
)

// TestXrdpFilePasteWindow changes X11's clipboard to a pair of files.
// Enter on Cancel must keep the previous text. A second Ctrl+V and
// approval must send exactly one V to the session and offer both names.
func TestXrdpFilePasteWindow(t *testing.T) {
	requireWindowTest(t)
	s := xrdptest.Start(t)
	local := requireXclip(t)
	local.set("original")
	c := startXrdpViewer(t, s, "scancode")
	c.hold("keydown 37", "tap 55", "keyup 37")
	s.ExpectPresses("key Control_L", "key v")
	if got, err := s.Clipboard(); err != nil || got != "original" {
		t.Fatalf("initial clipboard %q, %v", got, err)
	}
	s.ClearPresses()
	names := []string{"first.txt", "second.txt"}
	paths := local.copyFiles(names)
	faces, err := newFormFaces(1)
	if err != nil {
		t.Fatal(err)
	}
	size := image.Pt(xrdpWindowW, xrdpWindowH)
	d := fileDrop{target: net.JoinHostPort(s.Host, strconv.Itoa(s.Port)), offer: &cliprdr.FileOffer{}, names: names, paste: fileCopy{paths: paths}}
	content := d.content()
	layout := layoutDialog(&content, faces, size, 1)
	cancel := layout.buttons[0].Add(layout.panel.Min)
	preview := []pixelWant{{cancel.Min.X, center(cancel).Y, color.NRGBA(formAccent)}}
	desktop := []pixelWant{{550, 412, color.NRGBA{255, 0, 0, 255}}}
	c.hold("keydown 37", "tap 55", "keyup 37")
	c.waitNearPixels(size, preview)
	c.hold("tap Return")
	c.waitNearPixels(size, desktop)
	s.ExpectPresses("key Control_L")
	if got, err := s.Clipboard(); err != nil || got != "original" {
		t.Fatalf("after Cancel clipboard %q, %v", got, err)
	}
	s.ClearPresses()
	c.hold("keydown 37", "tap 55", "keyup 37")
	c.waitNearPixels(size, preview)
	c.hold("tap Tab", "tap Return")
	c.waitNearPixels(size, desktop)
	s.ExpectPresses("key Control_L", "key Control_L", "key v")
	checkPastedFiles(t, s, names)
}

// copyFiles serves text/uri-list on the private X display, keeping
// ownership until the test ends.
func (l *localClipboard) copyFiles(names []string) []string {
	l.t.Helper()
	dir := l.t.TempDir()
	paths := make([]string, 0, len(names))
	var list strings.Builder
	for _, name := range names {
		full := filepath.Join(dir, name)
		if err := os.WriteFile(full, []byte("contents of "+name), 0600); err != nil {
			l.t.Fatal(err)
		}
		paths = append(paths, full)
		list.WriteString((&url.URL{Scheme: "file", Path: full}).String() + "\r\n")
	}
	l.clear()
	cmd := exec.CommandContext(l.t.Context(), "xclip", "-selection", "clipboard", "-quiet", "-t", "text/uri-list")
	cmd.Stdin = strings.NewReader(list.String())
	if err := cmd.Start(); err != nil {
		l.t.Fatal(err)
	}
	l.cmd = cmd
	xrdptest.Eventually(l.t, func() string {
		if got, err := display.ReadClipboardFiles(); err != nil || !slices.Equal(got, paths) {
			return "X11 clipboard does not have the selected files"
		}
		return ""
	})
	return paths
}

// checkPastedFiles checks the URI list and contents on a working mount.
// Without FUSE the server logs each name it decoded before mounting failed.
func checkPastedFiles(t *testing.T, s *xrdptest.Server, names []string) {
	t.Helper()
	got := s.MustExec("timeout 4 xclip -selection clipboard -o -target text/uri-list")
	if strings.TrimSpace(got) == "" {
		log := s.MustExec("cat ~/.local/share/xrdp/xrdp-chansrv*.log")
		for _, name := range names {
			if !strings.Contains(log, "FUSE mount on ") || !strings.Contains(log, "failed to add clip dir item "+name) {
				t.Fatalf("xrdp did not decode %q", name)
			}
		}
		t.Log("xrdp decoded both names, contents unavailable without FUSE")
		return
	}
	uris := strings.Fields(got)
	if len(uris) != len(names) {
		t.Fatalf("xrdp URIs %q", got)
	}
	for i, name := range names {
		if !strings.HasSuffix(uris[i], "/"+name) {
			t.Fatalf("expected %q in %q", name, uris[i])
		}
		got := s.MustExec("find ~/thinclient_drives -name " + name + " -exec cat {} +")
		if got != "contents of "+name {
			t.Errorf("%s contents %q", name, got)
		}
	}
}
