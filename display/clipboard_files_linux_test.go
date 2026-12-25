package display

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// TestClipboardFileFormats uses the formats Dolphin advertises under
// Wayland and X11, and the GNOME Files copy/cut header. A helper must
// never be asked for a file list if the owner advertised only text.
func TestClipboardFileFormats(t *testing.T) {
	const urls = "file:///tmp/one%20two.txt\r\nfile:///tmp/%C5%BEig%2B%2520.pdf\r\n"
	want := []string{"/tmp/one two.txt", "/tmp/žig+%20.pdf"}
	for _, tc := range []struct {
		name, tool, types, action, list string
		method                          clipMethod
		files                           []string
		wantError                       bool
	}{
		{"Dolphin Wayland", "wl-paste", "text/uri-list\napplication/x-kde4-urilist\napplication/vnd.portal.filetransfer\n", "", urls, clipWlCopy, want, false},
		{"Dolphin X11", "xclip", "text/uri-list\ntext/plain\napplication/x-kde4-urilist\nTARGETS\n", "", urls, clipXClip, want, false},
		{"Dolphin cut", "xclip", "text/uri-list\napplication/x-kde-cutselection\n", "1", urls, clipXClip, nil, true},
		{"Files", "wl-paste", "x-special/gnome-copied-files\ntext/uri-list\n", "", "copy\n" + strings.ReplaceAll(urls, "\r", ""), clipWlCopy, want, false},
		{"Files cut", "wl-paste", "x-special/gnome-copied-files\ntext/uri-list\n", "", "cut\n" + urls, clipWlCopy, nil, true},
		{"text looks like files", "xclip", "text/plain\nUTF8_STRING\n", "", urls, clipXClip, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeClipboard(t, tc.tool, `case "$*" in
"--list-types"|"-selection clipboard -o -t TARGETS") printf %s "$TYPES" ;;
"--type x-special/gnome-copied-files --no-newline") printf %s "$LIST" ;;
"-selection clipboard -o -t application/x-kde-cutselection") printf %s "$ACTION" ;;
"--type text/uri-list --no-newline"|"-selection clipboard -o -t text/uri-list") printf %s "$URLS" ;;
*) exit 7 ;;
esac`)
			t.Setenv("TYPES", tc.types)
			t.Setenv("LIST", tc.list)
			t.Setenv("URLS", urls)
			t.Setenv("ACTION", tc.action)
			got, err := tc.method.readFiles(t.Context())
			if (err != nil) != tc.wantError || !slices.Equal(got, tc.files) {
				t.Fatalf("selection %q, error %v, want %q error=%v", got, err, tc.files, tc.wantError)
			}
		})
	}
}

// TestClipboardFileOwner checks the empty diagnostic from xclip and an
// owner that returns plain text for a previously advertised file target.
func TestClipboardFileOwner(t *testing.T) {
	fakeClipboard(t, "xclip", `case "$*" in
*-t\ TARGETS)
	if [ -f "$STARTED.next" ]; then
		printf 'TARGETS\nUTF8_STRING\n'
	elif [ -f "$STARTED.copy" ]; then
		printf 'TARGETS\ntext/uri-list\n'
	else
		echo 'Error: target TARGETS not available' >&2
		exit 1
	fi ;;
*-t\ text/uri-list)
	printf 'file:///tmp/text'
	printf changed > "$STARTED.next" ;;
*) exit 7 ;;
esac`)
	if got, err := clipXClip.readFiles(t.Context()); err != nil || got != nil {
		t.Fatalf("empty clipboard returned %q, %v", got, err)
	}
	base := os.Getenv("STARTED")
	if err := os.WriteFile(base+".copy", nil, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := clipXClip.readFiles(t.Context())
	if _, statErr := os.Stat(base + ".next"); statErr != nil {
		t.Fatal("clipboard did not change")
	}
	if err == nil || got != nil {
		t.Fatalf("treated stale conversion as files %q", got)
	}
}

// TestClipboardFileURIs checks that an invalid entry cannot turn a
// mixed list into a partial selection and that list memory is bounded.
func TestClipboardFileURIs(t *testing.T) {
	const valid = "# Files\r\nfile:///tmp/test%23file\r\n"
	got, err := parseFileList(valid, false)
	if err != nil || !slices.Equal(got, []string{"/tmp/test#file"}) {
		t.Fatalf("valid list %q, %v", got, err)
	}
	for _, bad := range []string{"file://other/tmp/file", "https://example.invalid/path", "/tmp/raw", "file:///tmp/bad%00name",
		"file:///tmp/%2e%2e/name", "file:////other/share", "file:///tmp/a?b", "file:///tmp/a#b", "file:///tmp/bad%zz", "file:///tmp/%FF"} {
		if got, err := parseFileList(valid+bad, false); err == nil || got != nil {
			t.Errorf("accepted mixed list containing %q as %q", bad, got)
		}
	}
	if _, err := parseFileList(strings.Repeat(valid, 33), false); err == nil {
		t.Error("accepted more than 32 files")
	}
	var out fileOutput
	if n, err := out.Write(make([]byte, 512<<10)); err != nil || n != 512<<10 {
		t.Fatalf("wrote %d at limit, %v", n, err)
	}
	if _, err := out.Write([]byte{1}); err == nil {
		t.Error("accepted oversized helper output")
	}
}
