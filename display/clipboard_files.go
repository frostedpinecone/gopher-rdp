package display

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"github.com/frostedpinecone/gopher-rdp/protocol/cliprdr"
)

// File managers also publish the names as text. Use only explicit file
// formats and check for a cut before considering the URI list.
const (
	gnomeFiles = "x-special/gnome-copied-files"
	kdeCut     = "application/x-kde-cutselection"
	uriList    = "text/uri-list"
	// maxFileListBytes fits 32 fully percent-encoded Linux paths and headers.
	maxFileListBytes = 512 << 10
)

// ReadClipboardFiles returns the names of local files copied by a Linux
// file manager. It never opens them. A nil list and nil error means the
// viewer can continue with ordinary text and image sharing.
func ReadClipboardFiles() ([]string, error) {
	if runtime.GOOS != "linux" {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), clipboardTimeout)
	defer cancel()
	return getMethod().readFiles(ctx)
}

// readFiles requires the owner to advertise the requested format. Some
// X11 owners return plain text even when asked for a different target.
func (m clipMethod) readFiles(ctx context.Context) ([]string, error) {
	if m != clipWlCopy && m != clipXClip {
		return nil, nil
	}
	types, err := m.fileData(ctx, "")
	if err != nil {
		return nil, err
	}
	format := uriList
	if offersType(types, gnomeFiles) {
		format = gnomeFiles
	} else if !offersType(types, uriList) {
		return nil, nil
	}
	if offersType(types, kdeCut) {
		action, err := m.fileData(ctx, kdeCut)
		if err != nil || action != "0" {
			return nil, errors.New("use Copy instead of Cut to share files")
		}
	}
	data, err := m.fileData(ctx, format)
	if err != nil {
		return nil, err
	}
	// xclip can return plain text for an unsupported target if the
	// clipboard changes hands between TARGETS and the conversion.
	if current, err := m.fileData(ctx, ""); err != nil || current != types {
		return nil, errors.New("clipboard changed while reading files, copy again and retry")
	}
	return parseFileList(data, format == gnomeFiles)
}

// offersType matches one full target line from wl-paste or xclip.
func offersType(types, target string) bool {
	for line := range strings.Lines(types) {
		if strings.TrimRight(line, "\r\n") == target {
			return true
		}
	}
	return false
}

// fileOutput bounds a helper's output even when the owner sends more
// than requested. The deadline covers the entire selection.
type fileOutput struct{ buf bytes.Buffer }

// Write stops a clipboard read before an unbounded allocation.
func (out *fileOutput) Write(b []byte) (int, error) {
	if len(b) > maxFileListBytes-out.buf.Len() {
		return 0, errors.New("clipboard file list is too large")
	}
	return out.buf.Write(b)
}

// fileData lists MIME types when format is empty. Failed conversions
// must never fall back to reading the selection as text.
func (m clipMethod) fileData(ctx context.Context, format string) (string, error) {
	var cmd *exec.Cmd
	if m == clipWlCopy {
		args := []string{"--list-types"}
		if format != "" {
			args = []string{"--type", format, "--no-newline"}
		}
		cmd = exec.CommandContext(ctx, "wl-paste", args...)
	} else {
		target := format
		if target == "" {
			target = "TARGETS"
		}
		cmd = exec.CommandContext(ctx, "xclip", "-selection", "clipboard", "-o", "-t", target)
	}
	var out, diag fileOutput
	cmd.Stdout, cmd.Stderr = &out, &diag
	if err := runClipboard(ctx, cmd); err != nil {
		msg := diag.buf.String()
		empty := m.noText(msg) || m == clipXClip && strings.Contains(msg, "target TARGETS not available")
		if format == "" && out.buf.Len() == 0 && empty {
			return "", nil
		}
		return "", errors.New("could not check the local clipboard, copy again and retry")
	}
	return out.buf.String(), nil
}

// parseFileList admits only absolute local file URIs. Reject the entire
// selection if one item is a link to another host or otherwise ambiguous.
func parseFileList(data string, gnome bool) ([]string, error) {
	if gnome {
		action, rest, ok := strings.Cut(data, "\n")
		if !ok || strings.TrimSuffix(action, "\r") != "copy" {
			return nil, errors.New("use Copy instead of Cut to share files")
		}
		data = rest
	}
	var paths []string
	for line := range strings.Lines(data) {
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if len(paths) == cliprdr.MaxClipboardFiles {
			return nil, errors.New("too many files, select up to 32 at a time")
		}
		name, ok := localFileURI(line)
		if !ok {
			return nil, errors.New("copy only local files to share them")
		}
		paths = append(paths, name)
	}
	if len(paths) == 0 {
		return nil, errors.New("the clipboard file selection is empty")
	}
	return paths, nil
}

// localFileURI decodes percent escapes exactly once. No hostname,
// query, fragment, relative path or directory traversal is accepted.
func localFileURI(line string) (string, bool) {
	if !strings.HasPrefix(line, "file:///") || strings.ContainsAny(line, "?#") {
		return "", false
	}
	name, err := url.PathUnescape(line[len("file://"):])
	if err != nil || !utf8.ValidString(name) || strings.ContainsAny(name, "\x00\r\n") ||
		!filepath.IsAbs(name) || filepath.Clean(name) != name {
		return "", false
	}
	return name, true
}
