// Package xrdptest starts an xrdp server in a Docker container for tests
// that need a real RDP server. The image, built from the docker folder by
// `just test-xrdp`, signs the test user straight into an X session that
// logs the key and button events it receives, so that tests can check
// what the server made of the client's input; [Server.Exec] runs
// commands in that session, such as xclip.
//
// [Start] skips the test unless GOPHER_RDP_XRDP is 1.
package xrdptest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"image/color"
	"net"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// EnableEnv names the environment variable that turns the tests on.
const EnableEnv = "GOPHER_RDP_XRDP"

// Image is the image's name, which `just test-xrdp` builds.
const Image = "gopher-rdp-xrdp-test"

// User is the test account the image creates.
const User = "rdptest"

// readyTimeout bounds the waits for the server to listen and for the
// session to start.
const readyTimeout = 30 * time.Second

// Wait bounds the waits for the session to act on input.
const Wait = 10 * time.Second

// Server is a running xrdp container, removed when the test ends.
type Server struct {
	t        *testing.T
	name     string
	Host     string
	Port     int
	Password string
}

// Start runs the image in a container capped at 1 GiB of memory and two
// CPUs, publishes its RDP port on a random loopback port, gives the test
// user a random password and waits until the port accepts connections.
func Start(t *testing.T) *Server {
	t.Helper()
	if os.Getenv(EnableEnv) != "1" {
		t.Skipf("set %s=1, as just test-xrdp does, to test against xrdp", EnableEnv)
	}
	s := &Server{t: t, name: "gopher-rdp-xrdp-" + randomHex(t, 6), Password: randomHex(t, 12)}
	s.docker("run", "--detach", "--name", s.name, "--memory", "1g", "--memory-swap", "1g", "--cpus", "2",
		"--env", "RDP_PASSWORD="+s.Password, "--publish", "127.0.0.1::3389", Image)
	t.Cleanup(func() {
		if t.Failed() {
			logs, _ := s.output(context.Background(), "exec", s.name, "sh", "-c", "tail -n 40 /var/log/xrdp*.log")
			t.Logf("xrdp's logs:\n%s", logs)
		}
		if out, err := s.output(context.Background(), "rm", "--force", "--volumes", s.name); err != nil {
			t.Errorf("removing the xrdp container: %v: %s", err, out)
		}
	})
	host, port, err := net.SplitHostPort(strings.TrimSpace(s.docker("port", s.name, "3389/tcp")))
	if err != nil {
		t.Fatalf("xrdp's published port: %v", err)
	}
	s.Host = host
	if s.Port, err = strconv.Atoi(port); err != nil {
		t.Fatalf("xrdp's published port: %v", err)
	}
	s.waitListening()
	return s
}

// randomHex returns n random bytes in hex.
func randomHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// docker runs a docker command and fails the test if it fails.
func (s *Server) docker(args ...string) string {
	s.t.Helper()
	out, err := s.output(s.t.Context(), args...)
	if err != nil {
		s.t.Fatalf("docker %s: %v: %s", args[0], err, out)
	}
	return out
}

// output runs a docker command and returns its combined output.
func (s *Server) output(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

// listening matches the kernel's line for a socket listening (state 0A)
// on port 3389 (0D3D), in /proc/net/tcp or tcp6.
const listening = `grep -q ':0D3D [0-9A-F]*:0000 0A' /proc/net/tcp /proc/net/tcp6`

// waitListening waits until xrdp listens in the container. Docker's port
// proxy accepts connections before then, and resets them.
func (s *Server) waitListening() {
	s.t.Helper()
	deadline := time.Now().Add(readyTimeout)
	for {
		if _, err := s.output(s.t.Context(), "exec", s.name, "sh", "-c", listening); err == nil {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("xrdp did not listen within %v", readyTimeout)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// WaitSession waits until a client's sign-in has started the test
// session and its event window has the focus.
func (s *Server) WaitSession() {
	s.t.Helper()
	deadline := time.Now().Add(readyTimeout)
	for {
		if _, err := s.output(s.t.Context(), "exec", "--user", User, s.name, "test", "-s", "/tmp/session.env"); err == nil {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("the xrdp session did not start within %v", readyTimeout)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// Exec runs a shell script as the test user in the session, with its
// DISPLAY and XAUTHORITY, and returns its output.
func (s *Server) Exec(script string) (string, error) {
	return s.output(s.t.Context(), "exec", "--user", User, s.name, "sh", "-c",
		". /tmp/session.env && export DISPLAY XAUTHORITY && "+script)
}

// Set changes a setting that occurs once in xrdp.ini, which xrdp reads for
// each connection.
func (s *Server) Set(name, value string) {
	s.t.Helper()
	line := shellQuote(name + "=" + value)
	s.docker("exec", s.name, "sh", "-c", "sed -i s/^"+name+"=.*/"+line+"/ /etc/xrdp/xrdp.ini && test \"$(grep -cx "+line+" /etc/xrdp/xrdp.ini)\" = 1")
}

// MustExec runs Exec and fails the test if the script fails.
func (s *Server) MustExec(script string) string {
	s.t.Helper()
	out, err := s.Exec(script)
	if err != nil {
		s.t.Fatalf("%s: %v: %s", script, err, out)
	}
	return out
}

// keyPress matches the line of xev's KeyPress report that names the key
// symbol, as in "state 0x0, keycode 38 (keysym 0x61, a), same_screen YES".
var keyPress = regexp.MustCompile(`keycode (\d+) \(keysym 0x[0-9a-f]+, ([^)]+)\)`)

// buttonPress matches xev's button line, as in "state 0x0, button 4,".
var buttonPress = regexp.MustCompile(`button (\d+),`)

// position matches the pointer's position on the session's screen on
// xev's line for an event, as in "time 1234, (98,48), root:(100,50),";
// the first pair is in the event window, inside its border.
var position = regexp.MustCompile(`root:\((-?\d+),(-?\d+)\)`)

// Event is one key or button event the session received.
type Event struct {
	Keycode  int    // X keycode, 0 for a button
	Keysym   string // the key symbol's name, such as "less"
	Button   int    // X button, 0 for a key
	Released bool   // a release, which Presses leaves out
	X, Y     int    // the pointer's position on the session's screen
}

// String formats the event as "key less", "button 4" or, for a release,
// "release button 1".
func (e Event) String() string {
	name := "key " + e.Keysym
	if e.Button != 0 {
		name = fmt.Sprintf("button %d", e.Button)
	}
	if e.Released {
		return "release " + name
	}
	return name
}

// Events returns the key and button presses and releases the session's
// event window received so far, in order.
func (s *Server) Events() []Event {
	s.t.Helper()
	log := s.MustExec("cat /tmp/xev.log")
	var events []Event
	var e *Event
	for line := range strings.SplitSeq(log, "\n") {
		switch {
		case strings.HasPrefix(line, "KeyPress"), strings.HasPrefix(line, "ButtonPress"):
			e = &Event{}
			continue
		case strings.HasPrefix(line, "KeyRelease"), strings.HasPrefix(line, "ButtonRelease"):
			e = &Event{Released: true}
			continue
		}
		if e == nil {
			continue
		}
		if m := position.FindStringSubmatch(line); m != nil {
			e.X, _ = strconv.Atoi(m[1])
			e.Y, _ = strconv.Atoi(m[2])
		}
		if m := keyPress.FindStringSubmatch(line); m != nil {
			e.Keycode, _ = strconv.Atoi(m[1])
			e.Keysym = m[2]
		} else if m := buttonPress.FindStringSubmatch(line); m != nil {
			e.Button, _ = strconv.Atoi(m[1])
		} else {
			continue
		}
		events = append(events, *e)
		e = nil
	}
	return events
}

// Presses returns the key and button presses the session's event window
// received so far, in order; releases are left out.
func (s *Server) Presses() []Event {
	s.t.Helper()
	var presses []Event
	for _, e := range s.Events() {
		if !e.Released {
			presses = append(presses, e)
		}
	}
	return presses
}

// PressNames returns the session's key and button presses as strings.
func (s *Server) PressNames() []string {
	s.t.Helper()
	presses := s.Presses()
	names := make([]string, 0, len(presses))
	for _, e := range presses {
		names = append(names, e.String())
	}
	return names
}

// ExpectPresses waits until the session has received exactly want, in
// the form of [Event.String].
func (s *Server) ExpectPresses(want ...string) {
	s.t.Helper()
	Eventually(s.t, func() string {
		if got := s.PressNames(); !slices.Equal(got, want) {
			return "the session received " + strings.Join(got, ", ") + "; want " + strings.Join(want, ", ")
		}
		return ""
	})
}

// ClearPresses empties the session's event log.
func (s *Server) ClearPresses() {
	s.t.Helper()
	s.MustExec(": > /tmp/xev.log")
}

// Clipboard returns the text xclip reads from the session's clipboard.
func (s *Server) Clipboard() (string, error) {
	return s.Exec("xclip -selection clipboard -o")
}

// Copy puts text on the session's clipboard with xclip, which keeps
// running in the session to serve it.
func (s *Server) Copy(text string) {
	s.t.Helper()
	s.MustExec("printf %s " + shellQuote(text) + " | xclip -selection clipboard -i >/dev/null 2>&1")
}

// CopyImage puts a BMP file on the session's clipboard with xclip, as
// image/bmp, which xrdp offers the client as an image.
func (s *Server) CopyImage(bmp []byte) {
	s.t.Helper()
	s.MustExec("printf %s " + base64.StdEncoding.EncodeToString(bmp) +
		" | base64 -d > /tmp/copy.bmp && xclip -selection clipboard -t image/bmp -i /tmp/copy.bmp >/dev/null 2>&1")
}

// BMP returns a w×h BMP file of one color with 32 bits a pixel and no
// alpha channel: each pixel's fourth byte is 0, as in the screenshots
// Windows copies.
func BMP(w, h uint16, c color.RGBA) []byte {
	size := uint32(w) * uint32(h) * 4
	pixels := make([]byte, 0, size)
	for range int(w) * int(h) {
		pixels = append(pixels, c.B, c.G, c.R, 0)
	}
	header := binary.LittleEndian.AppendUint16(nil, 0x4D42) // "BM"
	header = binary.LittleEndian.AppendUint32(header, 54+size)
	header = binary.LittleEndian.AppendUint32(header, 0)
	header = binary.LittleEndian.AppendUint32(header, 54) // the pixels' offset
	header = binary.LittleEndian.AppendUint32(header, 40) // BITMAPINFOHEADER
	header = binary.LittleEndian.AppendUint32(header, uint32(w))
	header = binary.LittleEndian.AppendUint32(header, uint32(h))
	header = binary.LittleEndian.AppendUint16(header, 1)  // planes
	header = binary.LittleEndian.AppendUint16(header, 32) // bits a pixel
	header = binary.LittleEndian.AppendUint32(header, 0)  // BI_RGB
	header = binary.LittleEndian.AppendUint32(header, size)
	header = append(header, make([]byte, 16)...) // resolution and palette
	return append(header, pixels...)
}

// Xcursor returns an Xcursor file with one size×size image of ARGB
// pixels, row by row, whose hotspot is at (hotX, hotY) (Xcursor(3)).
func Xcursor(size, hotX, hotY uint32, argb []uint32) []byte {
	const imageType = 0xfffd0002
	b := []byte("Xcur")
	for _, v := range []uint32{
		16, 0x10000, 1, // header size, version and one table entry
		imageType, size, 28, // the entry: type, nominal size, position
		36, imageType, size, 1, size, size, hotX, hotY, 0, // the image's header
	} {
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	for _, p := range argb {
		b = binary.LittleEndian.AppendUint32(b, p)
	}
	return b
}

// SetRootCursor makes an Xcursor file of a nominal size the cursor of
// the session's root window, which shows outside the event log's
// window.
func (s *Server) SetRootCursor(xcursor []byte, size int) {
	s.t.Helper()
	s.MustExec("printf %s " + base64.StdEncoding.EncodeToString(xcursor) +
		" | base64 -d > /tmp/cursor.xcur && xsetroot -xcf /tmp/cursor.xcur " + strconv.Itoa(size))
}

// shellQuote quotes text as one word for sh.
func shellQuote(text string) string {
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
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
