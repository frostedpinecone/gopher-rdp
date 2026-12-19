package display

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

// clipMethod identifies which OS tool to use for clipboard access.
type clipMethod int

const (
	// clipNone leaves the clipboard unchanged on unsupported systems.
	clipNone clipMethod = iota
	// clipWlCopy uses wl-clipboard on Wayland.
	clipWlCopy
	// clipXClip uses xclip for X11 text and images.
	clipXClip
	// clipXSel uses xsel for X11 text only.
	clipXSel
	// clipPbCopy uses the macOS pasteboard tools and AppleScript.
	clipPbCopy
	// clipPowershell uses PowerShell and clip.exe on Windows.
	clipPowershell
)

// clipboardTimeout bounds synchronous clipboard work on the display thread.
const clipboardTimeout = 5 * time.Second

// getMethod caches the clipboard backend for the life of the process.
var getMethod = sync.OnceValue(detectClipboard)

// hasHelpers reports whether every named helper is available on PATH.
func hasHelpers(names ...string) bool {
	for _, name := range names {
		if _, err := exec.LookPath(name); err != nil {
			return false
		}
	}
	return true
}

// detectClipboard prefers native tools for the current desktop session.
func detectClipboard() clipMethod {
	switch runtime.GOOS {
	case "darwin":
		return clipPbCopy
	case "windows":
		return clipPowershell
	case "linux", "freebsd", "openbsd", "netbsd":
		if os.Getenv("WAYLAND_DISPLAY") != "" && hasHelpers("wl-copy", "wl-paste") {
			return clipWlCopy
		}
		if hasHelpers("xclip") {
			return clipXClip
		}
		if hasHelpers("xsel") {
			return clipXSel
		}
		return clipNone
	}
	return clipNone
}

// CheckClipboard logs a warning when no local clipboard helper is installed.
func CheckClipboard(log *slog.Logger) {
	getMethod().warnIfMissing(log)
}

// warnIfMissing logs once when clipboard detection found no helper.
func (m clipMethod) warnIfMissing(log *slog.Logger) {
	if m != clipNone || log == nil {
		return
	}
	log.Warn("no local clipboard helper found; install wl-clipboard, xclip, or xsel")
}

// runClipboard bounds pipe cleanup if a helper leaves a descriptor open.
func runClipboard(ctx context.Context, cmd *exec.Cmd) error {
	cmd.WaitDelay = 250 * time.Millisecond
	err := cmd.Run()
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// ReadClipboard reads text from the system clipboard.
func ReadClipboard() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), clipboardTimeout)
	defer cancel()
	return getMethod().readText(ctx)
}

// readText returns the clipboard's text as copied. Only PowerShell adds a
// line break of its own, which is removed; the other helpers print the
// text unchanged, trailing line breaks included.
func (m clipMethod) readText(ctx context.Context) (string, error) {
	var cmd *exec.Cmd
	switch m {
	case clipWlCopy:
		cmd = exec.CommandContext(ctx, "wl-paste", "--type", "text", "--no-newline")
	case clipXClip:
		cmd = exec.CommandContext(ctx, "xclip", "-selection", "clipboard", "-o")
	case clipXSel:
		cmd = exec.CommandContext(ctx, "xsel", "--clipboard", "--output")
	case clipPbCopy:
		cmd = exec.CommandContext(ctx, "pbpaste")
	case clipPowershell:
		cmd = exec.CommandContext(ctx, "powershell.exe", "-command", "Get-Clipboard")
	default:
		return "", nil
	}
	var out strings.Builder
	var diagnostics bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &diagnostics
	if err := runClipboard(ctx, cmd); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 &&
			out.Len() == 0 && m.noText(diagnostics.String()) {
			return "", nil
		}
		return "", err
	}
	if m == clipPowershell {
		return strings.TrimSuffix(out.String(), "\r\n"), nil
	}
	return out.String(), nil
}

// noText recognizes the messages helpers emit when no text is copied:
// those of wl-paste 2.3.0, and those of xclip's errconvsel when nothing
// owns the clipboard or its owner holds no text.
func (m clipMethod) noText(message string) bool {
	switch m {
	case clipWlCopy:
		return strings.Contains(message, "Nothing is copied") ||
			strings.Contains(message, "Clipboard content is not available as")
	case clipXClip:
		return strings.Contains(message, "There is no owner for the CLIPBOARD selection") ||
			strings.Contains(message, "cannot convert CLIPBOARD selection")
	default:
		return false
	}
}

// WriteClipboard writes text to the system clipboard.
func WriteClipboard(text string) error {
	ctx, cancel := context.WithTimeout(context.Background(), clipboardTimeout)
	defer cancel()
	return getMethod().writeText(ctx, text)
}

// writeText streams plain UTF-8 text to the selected clipboard helper.
func (m clipMethod) writeText(ctx context.Context, text string) error {
	var cmd *exec.Cmd
	switch m {
	case clipWlCopy:
		cmd = exec.CommandContext(ctx, "wl-copy", "--type", "text/plain;charset=utf-8")
	case clipXClip:
		cmd = exec.CommandContext(ctx, "xclip", "-selection", "clipboard")
	case clipXSel:
		cmd = exec.CommandContext(ctx, "xsel", "--clipboard", "--input")
	case clipPbCopy:
		cmd = exec.CommandContext(ctx, "pbcopy")
	case clipPowershell:
		cmd = exec.CommandContext(ctx, "clip.exe")
	default:
		return nil
	}
	cmd.Stdin = strings.NewReader(text)
	return runClipboard(ctx, cmd)
}

// ReadClipboardImage reads a PNG image from the system clipboard.
// Returns nil, nil if no image is available or the platform is unsupported.
func ReadClipboardImage() ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), clipboardTimeout)
	defer cancel()
	return getMethod().readImage(ctx)
}

// readImage distinguishes a missing PNG from a failed clipboard helper.
func (m clipMethod) readImage(ctx context.Context) ([]byte, error) {
	var cmd *exec.Cmd
	switch m {
	case clipWlCopy:
		cmd = exec.CommandContext(ctx, "wl-paste", "--type", "image/png", "--no-newline")
	case clipXClip:
		cmd = exec.CommandContext(ctx, "xclip", "-selection", "clipboard", "-t", "image/png", "-o")
	case clipPbCopy:
		cmd = exec.CommandContext(ctx, "osascript", "-e",
			`set pngData to (the clipboard as «class PNGf»)
set theFile to (open for access POSIX file "/dev/stdout" with write permission)
write pngData to theFile
close access theFile`)
	case clipPowershell:
		cmd = exec.CommandContext(ctx, "powershell.exe", "-command",
			`$img = Get-Clipboard -Format Image; if ($img) { $ms = New-Object System.IO.MemoryStream; $img.Save($ms, [System.Drawing.Imaging.ImageFormat]::Png); [System.Console]::OpenStandardOutput().Write($ms.ToArray(), 0, $ms.Length) }`)
	default:
		return nil, nil
	}
	var out, diagnostics bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &diagnostics
	if err := runClipboard(ctx, cmd); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 &&
			out.Len() == 0 && m.noImage(diagnostics.String()) {
			return nil, nil
		}
		return nil, err
	}
	if out.Len() == 0 {
		return nil, nil
	}
	return out.Bytes(), nil
}

// noImage recognizes the messages helpers emit for an unavailable format.
func (m clipMethod) noImage(message string) bool {
	switch m {
	case clipWlCopy:
		return strings.Contains(message, "Nothing is copied") ||
			strings.Contains(message, "Clipboard content is not available as")
	case clipXClip:
		return strings.Contains(message, "target image/png not available") ||
			strings.Contains(message, "There is no owner for the CLIPBOARD selection") ||
			strings.Contains(message, "cannot convert CLIPBOARD selection to target 'image/png'")
	case clipPbCopy:
		// AppleScript reports a failed coercion to PNG with error -1700.
		return strings.Contains(message, "(-1700)")
	default:
		return false
	}
}

// WriteClipboardImage writes a PNG image to the system clipboard.
func WriteClipboardImage(pngData []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), clipboardTimeout)
	defer cancel()
	return getMethod().writeImage(ctx, pngData)
}

// writeImage streams the PNG to Unix helpers and uses a file for the
// native image APIs on macOS and Windows.
func (m clipMethod) writeImage(ctx context.Context, pngData []byte) error {
	var cmd *exec.Cmd
	switch m {
	case clipWlCopy:
		cmd = exec.CommandContext(ctx, "wl-copy", "--type", "image/png")
	case clipXClip:
		cmd = exec.CommandContext(ctx, "xclip", "-selection", "clipboard", "-t", "image/png")
	case clipPbCopy:
		cmd = exec.CommandContext(ctx, "osascript", "-e",
			`set pngPath to system attribute "GOPHER_RDP_CLIPBOARD_FILE"
set the clipboard to (read (POSIX file pngPath) as «class PNGf»)`)
		return writeImageFile(ctx, cmd, pngData)
	case clipPowershell:
		cmd = exec.CommandContext(ctx, "powershell.exe", "-command",
			`Add-Type -AssemblyName System.Windows.Forms
$img = [System.Drawing.Image]::FromFile($env:GOPHER_RDP_CLIPBOARD_FILE)
try { [System.Windows.Forms.Clipboard]::SetImage($img) } finally { $img.Dispose() }`)
		return writeImageFile(ctx, cmd, pngData)
	default:
		return nil
	}
	cmd.Stdin = bytes.NewReader(pngData)
	return runClipboard(ctx, cmd)
}

// writeImageFile closes the PNG before handing its path to the helper.
// Passing the path in the environment keeps it separate from script text.
func writeImageFile(ctx context.Context, cmd *exec.Cmd, pngData []byte) (err error) {
	f, err := os.CreateTemp("", "gopher-rdp-clip-*.png")
	if err != nil {
		return err
	}
	defer func() {
		if errRemove := os.Remove(f.Name()); errRemove != nil {
			err = errors.Join(err, errRemove)
		}
	}()
	_, errWrite := f.Write(pngData)
	if err := errors.Join(errWrite, f.Close()); err != nil {
		return err
	}
	cmd.Env = append(cmd.Environ(), "GOPHER_RDP_CLIPBOARD_FILE="+f.Name())
	return runClipboard(ctx, cmd)
}
