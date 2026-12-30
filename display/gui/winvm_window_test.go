//go:build gui && !android && (amd64 || arm64)

package gui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/wintest"
	"github.com/frostedpinecone/gopher-rdp/internal/xrdptest"
)

// The TestWindows...Window tests run the single-window viewer, signed in
// to the Windows machine of scripts/windows-vm.sh, on the private Xvfb
// display that scripts/gui-window-test.sh provides, and check what
// Windows made of the input xdotool gives the viewer. They need
// GOPHER_RDP_WINDOWS, as `just test-windows` sets it.

// winWindow is the size of the viewer's window and of its session.
var winWindow = image.Pt(1024, 768)

// winDesktop is a pixel of the event window's blue, which a dialog in the
// viewer dims.
var winDesktop = []pixelWant{{20, 20, color.NRGBA{0, 0x80, 0xFF, 0xFF}}}

// startWindowsViewer starts the viewer against s in a keyboard mode,
// "scancode" or "unicode", waits for its first tick and for the session,
// and gives it the focus.
func startWindowsViewer(t *testing.T, s *wintest.Server, mode string) *windowChild {
	t.Helper()
	c := startLiveViewer(t, mode, &rdp.Options{Host: s.Host, Port: s.Port, Username: s.User, Password: s.Password,
		RequireNLA: true, Width: 1024, Height: 768})
	s.WaitSession()
	// The whole window must be on the display for its captures.
	c.run("windowmove", "--sync", c.window, "0", "0")
	c.focus()
	return c
}

// windowsEvents opens the event window with a keyboard layout and clicks
// it through the viewer, which gives it the keyboard. Windows applies the
// lock keys' states that the viewer gave the session by pressing the keys
// itself, with the first key that arrives, so a Shift goes first and the
// events up to it are put behind.
func (c *windowChild) windowsEvents(s *wintest.Server, layout string) {
	c.t.Helper()
	s.StartEvents(layout)
	s.FocusEvents(func() { c.clickAt(image.Pt(200, 150)) })
	c.hold("tap 50")
	wintest.Eventually(c.t, func() string {
		if got := s.Events(); !slices.Contains(got, "key ShiftKey") {
			return "Shift arrived as " + strings.Join(got, ", ")
		}
		return ""
	})
	s.ClearEvents()
}

// expectWindowsLocks waits until Caps Lock and Num Lock are on or off in
// the session, as a new process there reads them.
func expectWindowsLocks(t *testing.T, s *wintest.Server, caps, num bool) {
	t.Helper()
	want := fmt.Sprintf("%v %v", caps, num)
	wintest.Eventually(t, func() string {
		if got := s.Locks(); got != want {
			return "Caps Lock and Num Lock are " + got + " in the session, want " + want
		}
		return ""
	})
}

// TestWindowsSessionWindow checks the viewer in scancode mode against
// Windows: Caps Lock and Num Lock, on before it connects, are on in the
// session, so the numpad types a digit and A a capital, and pressed in
// the viewer they go as keys; Caps Lock changed in another local window
// reaches the session when the viewer regains the focus; the ISO key and
// AltGr type <, > and | with the Slovenian layout; Pause and Ctrl+Pause
// arrive as Pause and Ctrl+Break; a drag holds the button until its end;
// the wheel turns each way by one click and by several; the back and
// forward buttons arrive as such; and Win+Pause opens the Settings app.
func TestWindowsSessionWindow(t *testing.T) {
	requireWindowTest(t)
	s := wintest.Start(t)
	restoreLocalLocks(t)
	xdotoolRun(t, "key", "Caps_Lock", "key", "Num_Lock")
	c := startWindowsViewer(t, s, "scancode")
	c.windowsEvents(s, "en-US")
	// Keycode 87 is the numpad's 1 and 38 A.
	c.hold("tap 87", "tap 38")
	s.ExpectEvents("key NumPad1", "char 49", "key A", "char 65")
	expectWindowsLocks(t, s, true, true)
	s.ClearEvents()
	c.hold("tap Caps_Lock", "tap Num_Lock")
	s.ExpectEvents("key Capital", "key NumLock")
	expectWindowsLocks(t, s, false, false)

	// Caps Lock changed while another window has the focus reaches the
	// session when the viewer regains it. With the pointer inside the
	// viewer, X would send it the key.
	root := c.run("search", "--maxdepth", "0", "--name", "")
	for _, char := range []string{"char 65", "char 97"} {
		s.ClearEvents()
		c.run("mousemove", "1279", "799", "windowfocus", root)
		time.Sleep(3 * inputHold) // ticks without focus
		c.tapKey("Caps_Lock")
		c.focus()
		c.hold("tap 38")
		s.ExpectEvents("key Capital", "key A", char)
	}

	// Keycode 94 is the ISO key left of Z, 50 Left Shift, 108 Right Alt
	// and 25 W.
	c.windowsEvents(s, "sl-SI")
	c.hold("tap 94", "keydown 50", "tap 94", "keyup 50", "keydown 108", "tap 25", "keyup 108")
	s.ExpectEvents("key OemBackslash", "char 60", "key ShiftKey", "key OemBackslash", "char 62",
		"key ControlKey", "key Menu", "key W", "char 124")

	// Keycode 127 is Pause and 37 Left Ctrl.
	s.ClearEvents()
	c.hold("tap 127", "keydown 37", "tap 127", "keyup 37")
	s.ExpectEvents("key Pause", "key ControlKey", "key Cancel", "char 3")

	checkWindowsPointer(c, s)

	// Windows opens the System page of the Settings app.
	c.hold("keydown Super_L", "tap 127", "keyup Super_L")
	const closeSettings = "Get-Process SystemSettings -ErrorAction SilentlyContinue | Stop-Process -Force"
	t.Cleanup(func() {
		if out, err := s.Exec(closeSettings); err != nil {
			t.Errorf("closing the Settings app: %v: %s", err, out)
		}
	})
	wintest.Eventually(t, func() string {
		if title := s.Foreground(); title != "Settings" {
			return fmt.Sprintf("after Win+Pause the foreground window is %q, want Settings", title)
		}
		return ""
	})
}

// checkWindowsPointer drags over the event window, turns the wheel and
// presses the back and forward buttons there. Windows counts 120 units of
// rotation a click, positive up and to the right.
func checkWindowsPointer(c *windowChild, s *wintest.Server) {
	c.t.Helper()
	s.ClearEvents()
	move := "mousemove --window " + c.window
	c.hold(move+" 60 60", "mousedown 1", move+" 120 90", move+" 180 120", "mouseup 1")
	s.ExpectEvents("button Left 60 60", "release Left 180 120")
	for _, turn := range []struct {
		click, kind string
		rotation    int
	}{
		{"click 4", "wheel", 120},
		{"click --repeat 5 --delay 1 5", "wheel", -600},
		{"click 6", "hwheel", -120},
		{"click --repeat 3 --delay 1 7", "hwheel", 360},
	} {
		s.ClearEvents()
		c.hold(turn.click)
		s.ExpectTurn(turn.kind, turn.rotation)
	}
	s.ClearEvents()
	c.hold("press 8", "press 9")
	s.ExpectEvents("button XButton1 180 120", "release XButton1 180 120",
		"button XButton2 180 120", "release XButton2 180 120")
}

// TestWindowsHistoryWindow checks that the desktop viewer's side
// buttons navigate back and forward in File Explorer.
func TestWindowsHistoryWindow(t *testing.T) {
	requireWindowTest(t)
	s := wintest.Start(t)
	c := startWindowsViewer(t, s, "scancode")
	s.CheckExplorerHistory(func() { c.clickAt(image.Pt(530, 330)) },
		func() { c.hold("press 8") }, func() { c.hold("press 9") })
}

// TestWindowsUnicodeWindow checks the viewer in Unicode mode against
// Windows: š of the local Slovenian layout arrives as that character in a
// session with the US layout, Ctrl+C as keys, and AltGr+V's @ without
// AltGr's Right Alt: Windows gives a program no character for a key
// pressed with Alt.
func TestWindowsUnicodeWindow(t *testing.T) {
	requireWindowTest(t)
	s := wintest.Start(t)
	xdotoolRun(t, "exec", "--sync", "setxkbmap", "si")
	t.Cleanup(func() { cleanupCommand(t, "setxkbmap", "us") })
	c := startWindowsViewer(t, s, "unicode")
	c.windowsEvents(s, "en-US")
	// Keycode 34 is š on the Slovenian layout.
	c.hold("tap 34")
	s.ExpectEvents("key Packet", "char 353")

	s.ClearEvents()
	c.hold("keydown 37", "tap 54", "keyup 37")
	s.ExpectEvents("key ControlKey", "key C", "char 3")

	s.ClearEvents()
	c.hold("keydown 108", "tap 55", "keyup 108")
	s.ExpectEvents("key Packet", "char 64")
}

// expectLocalText waits until the local clipboard holds want.
func expectLocalText(t *testing.T, want string) {
	t.Helper()
	wintest.Eventually(t, func() string {
		if got, err := localText(t); err != nil || got != want {
			return fmt.Sprintf("the local clipboard holds %q (%v), want %q", got, err, want)
		}
		return ""
	})
}

// TestWindowsClipboardWindow checks the viewer's clipboard against
// Windows: each of 20 pastes with Ctrl+V puts the new local text on the
// session's clipboard, read once V has arrived, which cannot show what a
// program that pastes at once gets (see TestWindowsPasteDelay in the
// client's package); text copied in the session reaches the local
// clipboard, and so does an image copied there whose fourth bytes are 0,
// as an opaque PNG.
func TestWindowsClipboardWindow(t *testing.T) {
	requireWindowTest(t)
	s := wintest.Start(t)
	local := requireXclip(t)
	c := startWindowsViewer(t, s, "scancode")
	c.windowsEvents(s, "en-US")
	for i := range 20 {
		text := fmt.Sprintf("paste %d, žabe", i)
		local.set(text)
		s.ClearEvents()
		// Keycode 37 is Left Ctrl and 55 V.
		c.hold("keydown 37", "tap 55", "keyup 37")
		s.ExpectEvents("key ControlKey", "key V", "char 22")
		if got, err := s.Clipboard(); err != nil || got != text {
			t.Fatalf("paste %d: after V the session's clipboard held %q (%v), want %q", i, got, err, text)
		}
	}

	s.Copy("from Windows, čebela")
	expectLocalText(t, "from Windows, čebela")
	want := color.RGBA{0x20, 0x80, 0xE0, 0xFF}
	s.CopyImage(xrdptest.BMP(4, 3, want)[14:]) // without the BMP file header
	wintest.Eventually(t, func() string { return localImageReport(t, want) })
}

// TestWindowsMenuPasteWindow pastes from a text box's own menu, which
// Shift+F10 opens, 10 times, each after a new local copy made while
// another window had the focus. The viewer offers the copy as it regains
// the focus. Each copy comes a second after the last paste: Windows
// pastes the older copy again when a new one comes sooner than about half
// a second (see TestWindowsPasteDelay in the client's package).
func TestWindowsMenuPasteWindow(t *testing.T) {
	requireWindowTest(t)
	s := wintest.Start(t)
	local := requireXclip(t)
	c := startWindowsViewer(t, s, "scancode")
	s.StartText("en-US")
	s.FocusText(func() { c.clickAt(image.Pt(200, 150)) })
	root := c.run("search", "--maxdepth", "0", "--name", "")
	want := ""
	for i := range 10 {
		text := fmt.Sprintf("%d, žabe; ", i)
		local.set(text)
		c.run("windowfocus", root)
		time.Sleep(3 * inputHold) // ticks without focus
		c.focus()
		wintest.Eventually(t, func() string {
			if got, err := s.Clipboard(); err != nil || got != text {
				return fmt.Sprintf("the session's clipboard holds %q (%v), want %q", got, err, text)
			}
			return ""
		})
		c.hold("keydown 50", "tap F10", "keyup 50", "tap p")
		want += text
		s.ExpectText(want)
		time.Sleep(time.Second)
	}
}

// TestWindowsFilePasteWindow pastes two files copied in a local file
// manager into a File Explorer folder: Cancel in the viewer's dialog
// shares nothing and sends no V, and approval pastes both files with
// their contents, one of them larger than the 4 MiB one reply can carry.
func TestWindowsFilePasteWindow(t *testing.T) {
	requireWindowTest(t)
	s := wintest.Start(t)
	local := requireXclip(t)
	local.set("original")
	c := startWindowsViewer(t, s, "scancode")
	c.windowsEvents(s, "en-US")
	c.hold("keydown 37", "tap 55", "keyup 37")
	s.ExpectEvents("key ControlKey", "key V", "char 22")

	paths, want := writeTestFiles(t)
	local.offerFiles(paths)
	preview := filePreview(t, winWindow, s.Host, s.Port, baseNames(paths), fileCopy{paths: paths})
	s.ClearEvents()
	c.hold("keydown 37", "tap 55", "keyup 37")
	c.waitNearPixels(winWindow, preview)
	c.hold("tap Return")
	c.waitNearPixels(winWindow, winDesktop)
	s.ExpectEvents("key ControlKey") // V stays with the viewer
	s.OpenFolder()
	s.FocusFolder(func() { c.clickAt(image.Pt(860, 640)) })
	expectNotShared(t, s, "original")

	c.hold("keydown 37", "tap 55", "keyup 37")
	c.waitNearPixels(winWindow, preview)
	c.hold("tap Tab", "tap Return")
	c.waitNearPixels(winWindow, winDesktop)
	expectFolderFiles(t, s, want)
}

// TestWindowsFileDropWindow drops two files on the viewer: Cancel in its
// dialog shares nothing, and after Share, Ctrl+V pastes both files with
// their contents into a File Explorer folder.
func TestWindowsFileDropWindow(t *testing.T) {
	requireWindowTest(t)
	s := wintest.Start(t)
	local := requireXclip(t)
	local.set("original")
	c := startWindowsViewer(t, s, "scancode")
	c.windowsEvents(s, "en-US")
	c.hold("keydown 37", "tap 55", "keyup 37")
	s.ExpectEvents("key ControlKey", "key V", "char 22")
	s.OpenFolder()
	s.FocusFolder(func() { c.clickAt(image.Pt(860, 640)) })

	paths, want := writeTestFiles(t)
	preview := filePreview(t, winWindow, s.Host, s.Port, baseNames(paths), fileCopy{})
	c.dropFile(paths...)
	c.waitNearPixels(winWindow, preview)
	c.hold("tap Return")
	c.waitNearPixels(winWindow, winDesktop)
	expectNotShared(t, s, "original")

	c.dropFile(paths...)
	c.waitNearPixels(winWindow, preview)
	c.hold("tap Tab", "tap Return")
	c.waitNearPixels(winWindow, winDesktop)
	c.hold("keydown 37", "tap 55", "keyup 37")
	expectFolderFiles(t, s, want)
}

// writeTestFiles writes a short file and one of 9 MiB in one folder, and
// returns their paths and each one's SHA-256 hash by name.
func writeTestFiles(t *testing.T) (paths []string, hashes map[string]string) {
	t.Helper()
	large := make([]byte, 9<<20+5)
	for i := range large {
		large[i] = byte(i ^ i>>8 ^ i>>16)
	}
	dir := t.TempDir()
	hashes = map[string]string{}
	for _, file := range []struct {
		name string
		data []byte
	}{{"kratka žaba.txt", []byte("contents")}, {"large.bin", large}} {
		full := filepath.Join(dir, file.name)
		if err := os.WriteFile(full, file.data, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(file.data)
		paths = append(paths, full)
		hashes[file.name] = hex.EncodeToString(sum[:])
	}
	return paths, hashes
}

// baseNames returns the last element of each path.
func baseNames(paths []string) []string {
	names := make([]string, 0, len(paths))
	for _, p := range paths {
		names = append(names, filepath.Base(p))
	}
	return names
}

// expectNotShared checks that the session's clipboard still holds text
// and that no file has reached the folder.
func expectNotShared(t *testing.T, s *wintest.Server, text string) {
	t.Helper()
	if got, err := s.Clipboard(); err != nil || got != text {
		t.Fatalf("after Cancel the session's clipboard holds %q (%v), want %q", got, err, text)
	}
	if files, err := s.FolderFiles(); err != nil || len(files) != 0 {
		t.Fatalf("after Cancel the folder holds %v (%v), want nothing", files, err)
	}
}

// expectFolderFiles waits until the folder holds exactly the wanted files.
func expectFolderFiles(t *testing.T, s *wintest.Server, want map[string]string) {
	t.Helper()
	wintest.Eventually(t, func() string {
		if got, err := s.FolderFiles(); err != nil || !maps.Equal(got, want) {
			return fmt.Sprintf("the folder holds %v (%v), want %v", got, err, want)
		}
		return ""
	})
}

// TestWindowsLockWindow locks the session and signs in again through the
// viewer: text copied afterwards goes both ways. Windows 11 26H2 keeps
// its clipboard process through this and sends no new Monitor Ready.
func TestWindowsLockWindow(t *testing.T) {
	requireWindowTest(t)
	s := wintest.Start(t)
	local := requireXclip(t)
	c := startWindowsViewer(t, s, "scancode")
	s.Copy("before the lock")
	s.Lock()
	// A remote session shows the password box at once, with no lock screen
	// before it. The line under the box is blue once it has the keyboard.
	c.waitNearPixels(winWindow, []pixelWant{{500, 460, color.NRGBA{0, 0x78, 0xD4, 0xFF}}})
	time.Sleep(time.Second) // it still loses keys at first
	c.typeSecret(s.Password)
	c.hold("tap Return")
	wintest.Eventually(t, func() string {
		if s.Locked() {
			return "the session is still locked after the password"
		}
		return ""
	})
	s.Copy("after the lock, čebela")
	expectLocalText(t, "after the lock, čebela")

	c.windowsEvents(s, "en-US")
	local.set("local after the lock")
	c.hold("keydown 37", "tap 55", "keyup 37")
	s.ExpectEvents("key ControlKey", "key V", "char 22")
	if got, err := s.Clipboard(); err != nil || got != "local after the lock" {
		t.Errorf("after the paste the session's clipboard holds %q (%v)", got, err)
	}
}

// typeSecret types text into the focused window without naming it in a
// command line or a failure.
func (c *windowChild) typeSecret(text string) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(c.t.Context(), 4*msgTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "xdotool", "type", "--delay", "60", "--file", "-")
	cmd.Stdin = strings.NewReader(text)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		c.t.Fatalf("typing the password: %v: %s", err, stderr.Bytes())
	}
	time.Sleep(inputHold)
}

// TestWindowsJapaneseWindow types romaji in scancode mode into a text box
// with Windows' Japanese input method, converts it and commits it.
func TestWindowsJapaneseWindow(t *testing.T) {
	requireWindowTest(t)
	s := wintest.Start(t)
	c := startWindowsViewer(t, s, "scancode")
	s.StartText("ja-JP")
	s.FocusText(func() { c.clickAt(image.Pt(200, 150)) })
	c.hold("tap n", "tap i", "tap h", "tap o", "tap n", "tap g", "tap o", "tap space")
	time.Sleep(time.Second) // the conversion
	c.hold("tap Return")
	s.ExpectText("日本語")
}
