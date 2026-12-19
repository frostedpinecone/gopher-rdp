//go:build linux || darwin

package display

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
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
		// xclip's messages when nothing or an image is copied mean no text.
		{"xclip, no owner", "xclip", clipXClip,
			"echo 'xclip: Error: There is no owner for the CLIPBOARD selection' >&2; exit 1", ""},
		{"xclip, image only", "xclip", clipXClip,
			`echo "xclip: Error: 'gimp' (0x1a00007) cannot convert CLIPBOARD selection to target 'STRING'" >&2; exit 1`, ""},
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

// TestWaylandClipboardTypes checks that wl-copy and wl-paste pass
// explicit text MIME types and treat non-text clipboard errors cleanly.
func TestWaylandClipboardTypes(t *testing.T) {
	t.Run("wl-copy passes utf8 text type", func(t *testing.T) {
		started := fakeClipboard(t, "wl-copy", `
printf '%s\n' "$@" > "$STARTED.args"
/bin/cat > "$STARTED.stdin"`)
		if err := clipWlCopy.writeText(t.Context(), "<html>hi</html>"); err != nil {
			t.Fatal(err)
		}
		args, err := os.ReadFile(started + ".args")
		if err != nil {
			t.Fatal(err)
		}
		if got := string(args); got != "--type\ntext/plain;charset=utf-8\n" {
			t.Errorf("wl-copy args = %q, want --type text/plain;charset=utf-8", got)
		}
		stdin, err := os.ReadFile(started + ".stdin")
		if err != nil || string(stdin) != "<html>hi</html>" {
			t.Errorf("wl-copy stdin = %q, %v", stdin, err)
		}
	})

	t.Run("wl-paste passes text type", func(t *testing.T) {
		started := fakeClipboard(t, "wl-paste", `
printf '%s\n' "$@" > "$STARTED.args"
printf 'hello'`)
		got, err := clipWlCopy.readText(t.Context())
		if err != nil || got != "hello" {
			t.Fatalf("readText = %q, %v, want hello", got, err)
		}
		args, err := os.ReadFile(started + ".args")
		if err != nil {
			t.Fatal(err)
		}
		if string(args) != "--type\ntext\n--no-newline\n" {
			t.Errorf("wl-paste args = %q, want --type text --no-newline", args)
		}
	})

	t.Run("wl-paste non-text returns empty without error", func(t *testing.T) {
		fakeClipboard(t, "wl-paste", `echo 'Clipboard content is not available as text' >&2; exit 1`)
		got, err := clipWlCopy.readText(t.Context())
		if err != nil || got != "" {
			t.Errorf("non-text read = %q, %v, want empty nil", got, err)
		}
	})

	t.Run("wl-paste real failure still returns error", func(t *testing.T) {
		fakeClipboard(t, "wl-paste", `echo 'Cannot connect' >&2; exit 1`)
		_, err := clipWlCopy.readText(t.Context())
		if err == nil {
			t.Error("expected error on compositor failure")
		}
	})

	t.Run("output before a no-text message is an error", func(t *testing.T) {
		fakeClipboard(t, "wl-paste", `printf partial; echo 'Nothing is copied' >&2; exit 1`)
		if got, err := clipWlCopy.readText(t.Context()); err == nil {
			t.Errorf("partial read = %q, nil, want an error", got)
		}
	})

	t.Run("a no-text message with another status is an error", func(t *testing.T) {
		fakeClipboard(t, "wl-paste", `echo 'Nothing is copied' >&2; exit 2`)
		if _, err := clipWlCopy.readText(t.Context()); err == nil {
			t.Error("exit status 2 read without an error")
		}
	})
}

// TestDetectClipboard checks that Wayland requires both wl-copy and
// wl-paste and that clipNone logs a warning when no helper is installed.
func TestDetectClipboard(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux helper detection test")
	}
	emptyDir := t.TempDir()
	t.Setenv("WAYLAND_DISPLAY", "wayland-0")
	t.Setenv("PATH", emptyDir)
	if got := detectClipboard(); got != clipNone {
		t.Fatalf("empty PATH detected %d, want clipNone", got)
	}

	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	clipNone.warnIfMissing(log)
	if !strings.Contains(logs.String(), "no local clipboard helper found") {
		t.Errorf("clipNone warning log = %q", logs.String())
	}
	logs.Reset()
	clipWlCopy.warnIfMissing(log)
	if logs.Len() != 0 {
		t.Errorf("available helper logged %q", logs.String())
	}

	// wl-copy alone without wl-paste must not select clipWlCopy.
	writeHelper := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(emptyDir, name), []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeHelper("wl-copy")
	if got := detectClipboard(); got != clipNone {
		t.Fatalf("wl-copy without wl-paste detected %d, want clipNone", got)
	}
	writeHelper("wl-paste")
	if got := detectClipboard(); got != clipWlCopy {
		t.Fatalf("wl-copy + wl-paste detected %d, want clipWlCopy", got)
	}
}
