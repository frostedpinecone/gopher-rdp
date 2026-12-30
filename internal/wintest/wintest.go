// Package wintest gives tests the Windows 11 virtual machine that
// scripts/windows-vm.sh installs and starts, for checks that need
// Windows' own RDP server. The machine outlives the tests: they share its
// one desktop session, sign in one after the other and leave the session
// as they found it.
//
// An agent in the signed-in session runs PowerShell for the tests
// ([Server.Exec]), so that they can read the session's clipboard or see
// which keys a window received without going through the RDP connection
// they test. The agent and the tests exchange files in the folder that
// Windows sees as drive Z:.
//
// [Start] skips the test unless GOPHER_RDP_WINDOWS names the machine's
// profile.
package wintest

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// agentFiles holds the scripts that Windows runs from the shared folder.
//
//go:embed agent/agent.ps1 agent/events.ps1 agent/text.ps1
var agentFiles embed.FS

// ProfileEnv names the environment variable that turns the tests on: the
// path of windows.conf, the profile that scripts/windows-vm.sh wrote.
const ProfileEnv = "GOPHER_RDP_WINDOWS"

// RawWheelEnv names the environment variable that, set to 1, makes the
// event window count the wheel input that reaches the session with a
// low-level mouse hook. [Server.ExpectTurn] then reports those counts
// when a turn falls short, which tells an event that the session never
// received from one the window did not get. The hook changes what it
// measures: with it, Windows drops more of the wheel events that arrive
// together.
const RawWheelEnv = "GOPHER_RDP_WINDOWS_RAW_WHEEL"

// Wait bounds the waits for the session to act on input and for the agent
// to run a script.
const Wait = 15 * time.Second

// sessionTimeout bounds the wait for Windows to answer on its RDP port and
// for a sign-in to reach the desktop, where the agent runs.
const sessionTimeout = 90 * time.Second

// agentDir is the agent's folder in the machine's folder, whose shared
// folder Windows sees as drive Z:.
const agentDir = "shared/gopher-rdp"

// eventsTitle is the event window's title.
const eventsTitle = "gopher-rdp events"

// textTitle is the text window's title.
const textTitle = "gopher-rdp text"

// errAgentSilent reports that the agent did not run a script in time.
var errAgentSilent = errors.New("the agent in the Windows session did not answer")

// Server is the running Windows machine.
type Server struct {
	t        *testing.T
	Host     string
	Port     int
	User     string
	Password string
	dir      *os.Root // the machine's folder, which holds its profile
	layout   string   // the event or text window's keyboard layout
	seen     int      // events that ClearEvents has put behind
}

// Start reads the machine's profile, puts the agent's scripts in the
// shared folder and waits until Windows answers on its RDP port.
func Start(t *testing.T) *Server {
	t.Helper()
	profile := os.Getenv(ProfileEnv)
	if profile == "" {
		t.Skipf("set %s to the profile scripts/windows-vm.sh wrote, as just test-windows does, to test against Windows", ProfileEnv)
	}
	dir, err := os.OpenRoot(filepath.Dir(profile))
	if err != nil {
		t.Fatalf("the machine's folder: %v", err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	s, err := readProfile(dir, filepath.Base(profile))
	if err != nil {
		t.Fatalf("the profile %s: %v", profile, err)
	}
	s.t, s.dir = t, dir
	if err := s.installAgent(); err != nil {
		t.Fatalf("the agent's folder: %v", err)
	}
	s.waitAnswers()
	return s
}

// readProfile reads the host, port, user and pass lines of a gopher-rdp
// profile in the machine's folder.
func readProfile(dir *os.Root, name string) (*Server, error) {
	data, err := dir.ReadFile(name)
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	for line := range strings.SplitSeq(string(data), "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), " ")
		if found && !strings.HasPrefix(key, "#") {
			values[key] = strings.TrimSpace(value)
		}
	}
	for _, key := range []string{"host", "port", "user", "pass"} {
		if values[key] == "" {
			return nil, fmt.Errorf("no %s line", key)
		}
	}
	port, err := strconv.Atoi(values["port"])
	if err != nil {
		return nil, fmt.Errorf("the port: %w", err)
	}
	return &Server{Host: values["host"], Port: port, User: values["user"], Password: values["pass"]}, nil
}

// installAgent creates the agent's folders, removes what an earlier run
// left in them and writes the scripts that differ from this package's.
// The agent loads its own script again when the file changes.
func (s *Server) installAgent() error {
	for _, name := range []string{"run", "out"} {
		if err := s.emptyFolder(agentDir + "/" + name); err != nil {
			return err
		}
	}
	for _, name := range []string{"agent.ps1", "events.ps1", "text.ps1"} {
		want, err := agentFiles.ReadFile("agent/" + name)
		if err != nil {
			return err
		}
		if have, err := s.dir.ReadFile(agentDir + "/" + name); err == nil && bytes.Equal(have, want) {
			continue
		}
		if err := s.writeFile(agentDir+"/"+name, want); err != nil {
			return err
		}
	}
	return nil
}

// emptyFolder creates a folder in the machine's folder, or removes the
// files in it.
func (s *Server) emptyFolder(name string) error {
	if err := s.dir.MkdirAll(name, 0o750); err != nil {
		return err
	}
	entries, err := fs.ReadDir(s.dir.FS(), name)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := s.dir.Remove(name + "/" + entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

// writeFile writes a file in the machine's folder under a name ending in
// .tmp and renames it, so that Windows never reads half of it.
func (s *Server) writeFile(name string, data []byte) error {
	tmp := strings.TrimSuffix(name, path.Ext(name)) + ".tmp"
	if err := s.dir.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return s.dir.Rename(tmp, name)
}

// connectionRequest is an X.224 Connection Request that offers TLS and NLA.
var connectionRequest = []byte{3, 0, 0, 19, 14, 0xE0, 0, 0, 0, 0, 0, 1, 0, 8, 0, 3, 0, 0, 0}

// answers reports whether an X.224 Connection Request to the machine gets
// a Connection Confirm. Docker's port proxy accepts connections before
// Windows listens, and resets them.
func (s *Server) answers() bool {
	ctx, cancel := context.WithTimeout(s.t.Context(), 5*time.Second)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(s.Host, strconv.Itoa(s.Port)))
	if err != nil {
		return false
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return false
	}
	if _, err := conn.Write(connectionRequest); err != nil {
		return false
	}
	reply := make([]byte, 6)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return false
	}
	return reply[0] == 3 && reply[5] == 0xD0 // a TPKT header and a Connection Confirm
}

// waitAnswers waits until Windows answers on its RDP port.
func (s *Server) waitAnswers() {
	s.t.Helper()
	deadline := time.Now().Add(sessionTimeout)
	for !s.answers() {
		if time.Now().After(deadline) {
			s.t.Fatalf("Windows did not answer on %s:%d within %v; start it with scripts/windows-vm.sh up", s.Host, s.Port, sessionTimeout)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// WaitSession waits until a client's sign-in has reached the desktop: the
// agent answers as the test account from a session that a Remote Desktop
// connection shows.
func (s *Server) WaitSession() {
	s.t.Helper()
	const script = `Add-Type -AssemblyName System.Windows.Forms
"$env:USERNAME " + [System.Windows.Forms.SystemInformation]::TerminalServerSession`
	want := s.User + " True"
	deadline := time.Now().Add(sessionTimeout)
	for {
		out, err := s.Exec(script)
		if err == nil && strings.EqualFold(out, want) {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("the Windows session did not start within %v: the agent answered %q, %v; want %q", sessionTimeout, out, err, want)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// bom marks a script as UTF-8 for Windows PowerShell, which otherwise
// reads it in the system's code page.
var bom = []byte{0xEF, 0xBB, 0xBF}

// Exec runs a PowerShell script in the signed-in session and returns what
// it wrote, one line for each item. A script that throws gives an error
// with its message.
func (s *Server) Exec(script string) (string, error) {
	random := make([]byte, 4)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	// The agent runs scripts in the order of their names.
	id := fmt.Sprintf("%020d-%s", time.Now().UnixNano(), hex.EncodeToString(random))
	request := agentDir + "/run/" + id + ".ps1"
	if err := s.writeFile(request, append(slices.Clone(bom), script...)); err != nil {
		return "", err
	}
	reply := agentDir + "/out/" + id + ".txt"
	deadline := time.Now().Add(Wait)
	for {
		data, err := s.dir.ReadFile(reply)
		if err == nil {
			_ = s.dir.Remove(reply)
			return parseReply(data)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if time.Now().After(deadline) {
			_ = s.dir.Remove(request)
			return "", errAgentSilent
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// parseReply splits the agent's reply into its first line, 0 or 1 for a
// script that threw, and the script's output.
func parseReply(data []byte) (string, error) {
	failed, out, _ := strings.Cut(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	out = strings.TrimRight(out, "\n")
	if failed != "0" {
		return out, fmt.Errorf("the script failed: %s", out)
	}
	return out, nil
}

// MustExec runs Exec and fails the test if the script fails.
func (s *Server) MustExec(script string) string {
	s.t.Helper()
	out, err := s.Exec(script)
	if err != nil {
		s.t.Fatalf("%s: %v", script, err)
	}
	return out
}

// psText returns a PowerShell expression for text, which travels in
// Base64 so that no character of it can end the expression.
func psText(text string) string {
	return "[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('" +
		base64.StdEncoding.EncodeToString([]byte(text)) + "'))"
}

// Clipboard returns the text on the session's clipboard.
func (s *Server) Clipboard() (string, error) {
	return s.Exec("Get-Clipboard -Raw")
}

// Copy puts text on the session's clipboard.
func (s *Server) Copy(text string) {
	s.t.Helper()
	s.MustExec("Set-Clipboard -Value (" + psText(text) + ")")
}

// Locks returns whether Caps Lock and Num Lock are on in the session, as
// "true false". A new process reads them: the agent's own view of the
// keyboard is as old as the last input it took.
func (s *Server) Locks() string {
	s.t.Helper()
	out := s.MustExec(`powershell.exe -NoProfile -Command "[Console]::CapsLock; [Console]::NumberLock"`)
	return strings.ToLower(strings.Join(strings.Fields(out), " "))
}

// CopyImage puts a device-independent bitmap, a BMP file without its 14
// byte file header, on the session's clipboard as it is, which Windows
// offers the client as CF_DIB.
func (s *Server) CopyImage(dib []byte) {
	s.t.Helper()
	s.MustExec(`Add-Type -AssemblyName System.Windows.Forms
$stream = New-Object System.IO.MemoryStream (, [Convert]::FromBase64String('` + base64.StdEncoding.EncodeToString(dib) + `'))
$data = New-Object System.Windows.Forms.DataObject
$data.SetData('DeviceIndependentBitmap', $false, $stream)
for ($try = 0; ; $try++) {
    try {
        [System.Windows.Forms.Clipboard]::SetDataObject($data, $true) # fails while another program has the clipboard open
        break
    } catch {
        if ($try -ge 20) { throw }
        Start-Sleep -Milliseconds 100
    }
}`)
}

// StartEvents opens the event window, which covers the top left 400x300
// pixels of the session's screen and logs the key, character, button and
// wheel events it receives. layout is the language tag of the keyboard
// layout it types with, such as "sl-SI". It replaces the window of an
// earlier call and closes when the test ends. It has the keyboard only
// after a click: see [Server.FocusEvents].
func (s *Server) StartEvents(layout string) {
	s.t.Helper()
	s.stopEvents() // the window an earlier call or run opened
	s.seen, s.layout = 0, layout
	rawWheel := ""
	if os.Getenv(RawWheelEnv) == "1" {
		rawWheel = " + ' -RawWheel'"
	}
	s.startWindow("events.ps1", layout, rawWheel)
	s.t.Cleanup(s.stopEvents)
	Eventually(s.t, func() string {
		lines := s.eventLines()
		if !slices.Contains(lines, "shown") {
			return "the event window did not open; its log holds " + strings.Join(lines, ", ")
		}
		return ""
	})
	if lines := s.eventLines(); slices.ContainsFunc(lines, func(line string) bool { return strings.HasPrefix(line, "no layout") }) {
		s.t.Fatalf("Windows has no keyboard layout %s: %s", layout, strings.Join(lines, ", "))
	}
}

// startWindow starts one of the agent's window scripts with a keyboard
// layout and further PowerShell for its arguments.
func (s *Server) startWindow(script, layout, more string) {
	s.t.Helper()
	s.MustExec(`$script = Join-Path (Split-Path -Parent $PSScriptRoot) '` + script + `'
Start-Process powershell.exe -ArgumentList ('-NoProfile -WindowStyle Hidden -ExecutionPolicy Bypass -File "' + $script + '" -Layout ' + ` + psText(layout) + more + `)`)
}

// stopWindow ends the agent's windows with a title and removes their log.
func (s *Server) stopWindow(title, log string) {
	script := `Get-Process powershell -ErrorAction SilentlyContinue |
    Where-Object { $_.MainWindowTitle -eq '` + title + `' } | Stop-Process -Force`
	if out, err := s.Exec(script); err != nil {
		s.t.Errorf("closing the window %q: %v: %s", title, err, out)
	}
	if s.t.Failed() {
		// Kept for a look at what the window wrote; the next failure replaces it.
		if data, err := s.dir.ReadFile(agentDir + "/" + log + ".log"); err == nil {
			_ = s.dir.WriteFile(agentDir+"/"+log+"-failed.log", data, 0o600)
		}
	}
	if err := s.dir.Remove(agentDir + "/" + log + ".log"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.t.Errorf("removing the log of the window %q: %v", title, err)
	}
}

// StartText opens a window with a text box where the event window goes,
// for checks that need a program's own paste menu or, with the layout
// "ja-JP", the Japanese input method. It closes when the test ends, and
// has the keyboard only after a click: see [Server.FocusText].
func (s *Server) StartText(layout string) {
	s.t.Helper()
	s.stopEvents()
	s.stopWindow(textTitle, "text")
	s.layout = layout
	s.startWindow("text.ps1", layout, "")
	s.t.Cleanup(func() { s.stopWindow(textTitle, "text") })
	Eventually(s.t, func() string {
		if _, err := s.dir.Stat(agentDir + "/text.log"); err != nil {
			return "the text window did not open: " + err.Error()
		}
		return ""
	})
}

// textState returns the language tag the text window types with and the
// text in its box, both empty while the window has written neither.
func (s *Server) textState() (layout, text string) {
	data, err := s.dir.ReadFile(agentDir + "/text.log")
	if err != nil {
		return "", ""
	}
	layout, text, _ = strings.Cut(string(data), "\n")
	return layout, text
}

// Text returns the text in the text window's box.
func (s *Server) Text() string {
	_, text := s.textState()
	return text
}

// FocusText gives the text window the keyboard as [Server.FocusEvents]
// does the event window, and waits until it types with its layout.
func (s *Server) FocusText(click func()) {
	s.t.Helper()
	s.FocusWindow(textTitle, click)
	Eventually(s.t, func() string {
		if layout, _ := s.textState(); !strings.EqualFold(layout, s.layout) {
			return "the text window types with " + strconv.Quote(layout) + ", want " + strconv.Quote(s.layout)
		}
		return ""
	})
}

// ExpectText waits until the text window's box holds exactly want.
func (s *Server) ExpectText(want string) {
	s.t.Helper()
	Eventually(s.t, func() string {
		if text := s.Text(); text != want {
			return "the text window holds " + strconv.Quote(text) + ", want " + strconv.Quote(want)
		}
		return ""
	})
}

// CheckExplorerHistory opens a private folder and navigates to its child.
// The caller clicks at (530, 330) to focus the file list and then uses the
// viewer's Back and Forward buttons there. Check the same Explorer window
// after each click, independently of the viewer and the event window.
func (s *Server) CheckExplorerHistory(focus, back, forward func()) {
	s.t.Helper()
	parent := "gopher-rdp-back-" + rand.Text()
	const child = "gopher-rdp-forward"
	paths := `$parent = Join-Path $env:TEMP '` + parent + `'
$child = Join-Path $parent '` + child + `'
`
	view := paths + `$views = @((New-Object -ComObject Shell.Application).Windows() |
    Where-Object { $_.LocationURL -and ([uri]$_.LocationURL).LocalPath -in $parent, $child })
`
	s.MustExec(paths + `[void](New-Item -ItemType Directory -Path $parent)`)
	s.t.Cleanup(func() {
		// Delete only these two empty folders after Explorer lets go of them.
		Eventually(s.t, func() string {
			_, err := s.Exec(view + `foreach ($w in $views) { $w.Quit() }
foreach ($dir in $child, $parent) {
    if ([IO.Directory]::Exists($dir)) { [IO.Directory]::Delete($dir) }
}`)
			if err != nil {
				return "closing the history test window: " + err.Error()
			}
			return ""
		})
	})
	s.MustExec(paths + `[void](New-Item -ItemType Directory -Path $child)
Start-Process explorer.exe -ArgumentList ('"' + $parent + '"')`)
	var window string
	expect := func(action, want string) {
		s.t.Helper()
		Eventually(s.t, func() string {
			out, err := s.Exec(view + `foreach ($w in $views) { "$($w.HWND) $($w.LocationName)" }`)
			id, name, _ := strings.Cut(out, " ")
			if err != nil || id == "" || name != want || window != "" && window != id {
				return fmt.Sprintf("Explorer after %s: got %q (%v), want window %q showing %s", action, out, err, window, want)
			}
			window = id
			return ""
		})
	}
	expect("open", parent)
	s.MustExec(view + `if ($views.Count -ne 1) { throw 'Expected one history window' }
$w = $views[0]
$w.Left = 10; $w.Top = 10; $w.Width = 740; $w.Height = 520
$w.Navigate($child)`)
	expect("entering the child", child)
	s.FocusWindow(child, focus)
	back()
	expect("Back", parent)
	forward()
	expect("Forward", child)
}

// folderName names the folder OpenFolder shows, and its window's title
// starts with it.
const folderName = "gopher-rdp-files"

// folderScript sets $folder to the test's folder in the account's profile
// and defines Close-Folder, which closes the Explorer windows that show it.
const folderScript = `$folder = Join-Path $env:USERPROFILE '` + folderName + `'
function Close-Folder {
    foreach ($w in @((New-Object -ComObject Shell.Application).Windows())) {
        if ($w.LocationName -eq '` + folderName + `') { $w.Quit() }
    }
}
`

// OpenFolder shows a new, empty folder in a File Explorer window that
// covers the screen's rectangle from (400, 300) to (1020, 720), beside
// the event window. The folder and its window go when the test ends.
func (s *Server) OpenFolder() {
	s.t.Helper()
	const remove = folderScript + `Close-Folder
if (Test-Path -LiteralPath $folder) { Remove-Item -LiteralPath $folder -Recurse -Force }
`
	s.MustExec(remove + `[void](New-Item -ItemType Directory -Path $folder)
Start-Process explorer.exe -ArgumentList $folder`)
	s.t.Cleanup(func() {
		if out, err := s.Exec(remove); err != nil {
			s.t.Errorf("removing the folder in the session: %v: %s", err, out)
		}
	})
	Eventually(s.t, func() string {
		out, err := s.Exec(folderScript + `$found = 0
foreach ($w in @((New-Object -ComObject Shell.Application).Windows())) {
    if ($w.LocationName -eq '` + folderName + `') {
        $w.Left = 400; $w.Top = 300; $w.Width = 620; $w.Height = 420
        $found++
    }
}
$found`)
		if err != nil || out != "1" {
			return fmt.Sprintf("Explorer shows the folder in %q windows (%v), want 1", out, err)
		}
		return ""
	})
}

// FocusFolder gives the window of [Server.OpenFolder] the keyboard with
// click, which clicks an empty part of its file list.
func (s *Server) FocusFolder(click func()) {
	s.t.Helper()
	s.FocusWindow(folderName, click)
}

// FolderFiles returns the SHA-256 hash of each file in the folder of
// [Server.OpenFolder], by name.
func (s *Server) FolderFiles() (map[string]string, error) {
	out, err := s.Exec(folderScript + `Get-ChildItem -LiteralPath $folder -Force |
    ForEach-Object { (Get-FileHash -LiteralPath $_.FullName -Algorithm SHA256).Hash + ' ' + $_.Name }`)
	if err != nil {
		return nil, err
	}
	files := map[string]string{}
	for line := range strings.Lines(out) {
		hash, name, _ := strings.Cut(strings.TrimSpace(line), " ")
		if name != "" {
			files[name] = strings.ToLower(hash)
		}
	}
	return files, nil
}

// Lock locks the session and waits until Windows shows its lock screen.
func (s *Server) Lock() {
	s.t.Helper()
	s.MustExec("rundll32.exe user32.dll,LockWorkStation")
	Eventually(s.t, func() string {
		if !s.Locked() {
			return "the session is not locked"
		}
		return ""
	})
}

// Locked reports whether the session shows its lock or sign-in screen.
func (s *Server) Locked() bool {
	s.t.Helper()
	return s.MustExec(`$id = (Get-Process -Id $PID).SessionId
@(Get-Process LogonUI -ErrorAction SilentlyContinue | Where-Object { $_.SessionId -eq $id }).Count`) != "0"
}

// stopEvents ends every event window in the session, also one that an
// interrupted run left open, and removes the log, after keeping a failed
// test's as events-failed.log.
func (s *Server) stopEvents() {
	s.stopWindow(eventsTitle, "events")
}

// eventLines returns the lines of the event window's log.
func (s *Server) eventLines() []string {
	data, err := s.dir.ReadFile(agentDir + "/events.log")
	if err != nil {
		return nil
	}
	var lines []string
	for line := range strings.SplitSeq(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// foregroundScript writes the title of Windows' foreground window, which
// receives the keyboard.
const foregroundScript = `if (-not ('GopherRdp.Foreground' -as [type])) {
    Add-Type -Namespace GopherRdp -Name Foreground -MemberDefinition @'
[DllImport("user32.dll")] public static extern IntPtr GetForegroundWindow();
[DllImport("user32.dll", CharSet = CharSet.Unicode)] public static extern int GetWindowText(IntPtr window, System.Text.StringBuilder text, int count);
'@
}
$text = New-Object System.Text.StringBuilder 256
[void][GopherRdp.Foreground]::GetWindowText([GopherRdp.Foreground]::GetForegroundWindow(), $text, 256)
$text.ToString()`

// Foreground returns the title of Windows' foreground window, which
// receives the keyboard.
func (s *Server) Foreground() string {
	s.t.Helper()
	return s.MustExec(foregroundScript)
}

// FocusEvents gives the event window the keyboard with click, as
// [Server.FocusWindow] does, waits until it types with its layout and
// then puts the clicks' events behind.
func (s *Server) FocusEvents(click func()) {
	s.t.Helper()
	s.FocusWindow(eventsTitle, click)
	s.waitLayout()
	s.ClearEvents()
}

// FocusWindow calls click, which clicks a window through the client under
// test, until the foreground window's title starts with prefix. The first
// click can go to something that covers the window, such as an open Start
// menu, which it closes.
func (s *Server) FocusWindow(prefix string, click func()) {
	s.t.Helper()
	title := ""
	for range 5 {
		click()
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if title = s.Foreground(); strings.HasPrefix(title, prefix) {
				return
			}
		}
	}
	s.t.Fatalf("after 5 clicks the foreground window is %q, want %q", title, prefix)
}

// waitLayout waits until the event window, now active, types with the
// layout it was opened for and has kept it for half a second: Windows
// gives an activated window the session's input language a moment later,
// and the window then selects its own again.
func (s *Server) waitLayout() {
	s.t.Helper()
	want := "layout " + s.layout
	settled, last := time.Time{}, ""
	Eventually(s.t, func() string {
		lines := s.eventLines()
		at := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, "layout ") })
		current := ""
		for _, line := range lines[max(at, 0):] {
			if strings.HasPrefix(line, "layout ") {
				current = line
			}
		}
		if current != last {
			settled, last = time.Now(), current
		}
		if !strings.EqualFold(current, want) || time.Since(settled) < 500*time.Millisecond {
			return "the event window reports " + strconv.Quote(current) + ", want " + strconv.Quote(want)
		}
		return ""
	})
}

// Events returns the events the event window has received since it opened
// or since ClearEvents: "key A", "char 97", "button Left 100 50" and
// "release Left 100 50" with the position on the screen, "wheel 120" and
// "hwheel 120". A wheel turn can arrive as fewer events: see
// [Server.ExpectTurn].
func (s *Server) Events() []string {
	s.t.Helper()
	var events []string
	for _, line := range s.eventLines() {
		if !strings.HasPrefix(line, "pid ") && !strings.HasPrefix(line, "layout ") &&
			!strings.HasPrefix(line, "raw ") && line != "shown" {
			events = append(events, line)
		}
	}
	return events[min(s.seen, len(events)):]
}

// ClearEvents puts the events received so far behind: Events leaves them
// out from now on.
func (s *Server) ClearEvents() {
	s.t.Helper()
	s.seen += len(s.Events())
}

// ExpectEvents waits until the event window has received exactly want
// since it opened or since ClearEvents.
func (s *Server) ExpectEvents(want ...string) {
	s.t.Helper()
	Eventually(s.t, func() string {
		if got := s.Events(); !slices.Equal(got, want) {
			return "the session received " + strings.Join(got, ", ") + "; want " + strings.Join(want, ", ")
		}
		return ""
	})
}

// ExpectTurn waits until the event window has received wheel events of
// one kind, "wheel" or "hwheel", whose rotations add up to sum, and no
// other event, since it opened or since ClearEvents. Windows adds up
// wheel events that arrive together, so their number varies.
func (s *Server) ExpectTurn(kind string, sum int) {
	s.t.Helper()
	Eventually(s.t, func() string {
		got := s.Events()
		total := 0
		for _, event := range got {
			name, rotation, _ := strings.Cut(event, " ")
			n, err := strconv.Atoi(rotation)
			if name != kind || err != nil {
				return "the session received " + strings.Join(got, ", ") + "; want only " + kind + " events"
			}
			total += n
		}
		if total != sum {
			return fmt.Sprintf("the event window received %s, a rotation of %d; want %d%s",
				strings.Join(got, ", "), total, sum, s.rawWheel())
		}
		return ""
	})
}

// rawWheel returns, for a failure report, the event window's newest
// counts of the wheel input that reached the session, whichever window
// received it, or how to have them counted.
func (s *Server) rawWheel() string {
	newest := map[string]string{}
	for _, line := range s.eventLines() {
		if fields := strings.Fields(line); len(fields) > 1 && fields[0] == "raw" {
			newest[fields[1]] = line
		}
	}
	if len(newest) == 0 {
		return "; set " + RawWheelEnv + "=1 to count the wheel input that reaches the session"
	}
	return "; all wheel input the session received since the window opened: " +
		strings.Join(slices.Sorted(maps.Values(newest)), ", ")
}

// Eventually polls check until it returns "" or Wait passes, and then
// fails the test with check's last report.
func Eventually(tb testing.TB, check func() string) {
	tb.Helper()
	deadline := time.Now().Add(Wait)
	for {
		report := check()
		if report == "" {
			return
		}
		if time.Now().After(deadline) {
			tb.Fatal(report)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
