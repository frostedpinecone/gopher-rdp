//go:build linux || darwin

package display

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// fakeClipboard puts only a private helper on PATH and records its start.
func fakeClipboard(t *testing.T, name, script string) string {
	t.Helper()
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	t.Setenv("PATH", dir)
	t.Setenv("STARTED", started)
	body := "#!/bin/sh\nset -eu\nprintf started > \"$STARTED\"\n" + script + "\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return started
}

// TestReadClipboardImage separates missing formats from helper failures.
func TestReadClipboardImage(t *testing.T) {
	for _, tc := range []struct {
		name, tool string
		method     clipMethod
		script     string
		want       string
		wantError  bool
	}{
		{"data", "wl-paste", clipWlCopy, "printf png", "png", false},
		{"empty", "powershell.exe", clipPowershell, "exit 0", "", false},
		{"text only", "wl-paste", clipWlCopy, "echo 'Clipboard content is not available as image/png' >&2; exit 1", "", false},
		{"no owner", "xclip", clipXClip, "echo 'There is no owner for the CLIPBOARD selection' >&2; exit 1", "", false},
		{"no PNG", "osascript", clipPbCopy, "echo 'Conversion failed (-1700)' >&2; exit 1", "", false},
		{"failure", "wl-paste", clipWlCopy, "echo 'Cannot connect' >&2; exit 1", "", true},
		{"partial", "wl-paste", clipWlCopy, "printf partial; echo 'Nothing is copied' >&2; exit 1", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := fakeClipboard(t, tc.tool, tc.script)
			got, err := tc.method.readImage(t.Context())
			if _, err := os.Stat(started); err != nil {
				t.Fatalf("helper did not start: %v", err)
			}
			exit, ok := errors.AsType[*exec.ExitError](err)
			if tc.wantError && (!ok || exit.ExitCode() != 1) {
				t.Fatalf("helper error = %v, want exit status 1", err)
			}
			if !tc.wantError && err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want || (tc.want == "" && got != nil) {
				t.Fatalf("image = %#v, want %q", got, tc.want)
			}
		})
	}
}

// TestClipboardDeadline interrupts a helper that has already started.
func TestClipboardDeadline(t *testing.T) {
	started := fakeClipboard(t, "wl-paste", "exec /bin/sleep 3")
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	begin := time.Now()
	_, err := clipWlCopy.readImage(ctx)
	elapsed := time.Since(begin)
	if _, err := os.Stat(started); err != nil {
		t.Fatalf("helper did not start: %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) || elapsed >= 2*time.Second {
		t.Fatalf("blocked read returned %v after %v, want deadline cancellation", err, elapsed)
	}
}

// TestClipboardImageFile checks path handling, bytes and cleanup even
// when the native image helper fails.
func TestClipboardImageFile(t *testing.T) {
	for _, tc := range []struct {
		tool   string
		method clipMethod
		code   string
	}{
		{"osascript", clipPbCopy, "0"},
		{"powershell.exe", clipPowershell, "7"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), `quoted ' and " path`)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			started := fakeClipboard(t, tc.tool, `
case "$2" in
  *GOPHER_RDP_CLIPBOARD_FILE*) ;;
  *) exit 20 ;;
esac
printf '%s' "$GOPHER_RDP_CLIPBOARD_FILE" > "$STARTED.path"
/bin/cat "$GOPHER_RDP_CLIPBOARD_FILE" > "$STARTED.png"
exit "$RESULT"`)
			t.Setenv("TMPDIR", dir)
			t.Setenv("RESULT", tc.code)
			data := []byte{0x89, 'P', 'N', 'G', 0x00, 0xFF}
			err := tc.method.writeImage(t.Context(), data)
			if tc.code == "0" && err != nil {
				t.Fatal(err)
			}
			if tc.code == "7" {
				exit, ok := errors.AsType[*exec.ExitError](err)
				if !ok || exit.ExitCode() != 7 {
					t.Fatalf("image write returned %v, want exit status 7", err)
				}
			}
			got, err := os.ReadFile(started + ".png")
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("helper read %x, %v, want %x", got, err, data)
			}
			name, err := os.ReadFile(started + ".path")
			if err != nil || filepath.Dir(string(name)) != dir {
				t.Fatalf("unexpected temporary path %q, %v", name, err)
			}
			if _, err := os.Stat(string(name)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("temporary PNG still accessible: %v", err)
			}
		})
	}
}

// TestReadClipboardText keeps the trailing line breaks of copied text
// and removes only the one that PowerShell adds to its output.
func TestReadClipboardText(t *testing.T) {
	for _, tc := range []struct {
		name, tool string
		method     clipMethod
		script     string
		want       string
	}{
		{"whole lines", "wl-paste", clipWlCopy, `printf 'line\n\n'`, "line\n\n"},
		{"PowerShell", "powershell.exe", clipPowershell, `printf 'a\r\nb\r\n\r\n'`, "a\r\nb\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeClipboard(t, tc.tool, tc.script)
			got, err := tc.method.readText(t.Context())
			if err != nil || got != tc.want {
				t.Errorf("read %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}
