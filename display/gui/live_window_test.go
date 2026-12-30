//go:build gui

package gui

import (
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"log/slog"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display/h264"
	"github.com/frostedpinecone/gopher-rdp/protocol/cliprdr"
)

// The window tests against a real server run the single-window viewer
// with these settings.
const (
	// windowLiveEnv makes the test binary run the viewer against a
	// server, in "scancode" or "unicode" keyboard mode.
	windowLiveEnv = "GOPHER_RDP_WINDOW_TEST_LIVE"
	// windowLiveServerEnv carries the server, account and session size
	// as a liveServer in JSON.
	windowLiveServerEnv = "GOPHER_RDP_WINDOW_TEST_LIVE_SERVER"
)

// liveServer is what the viewer's process needs of a server's options.
// Heartbeat is zero, which turns the heartbeat off, unless a test sets it.
// Reconnect lets the client recover a lost connection.
type liveServer struct {
	Host, User, Password string
	Port                 int
	Width, Height        uint16
	NLA, GFX, Reconnect  bool
	Heartbeat            time.Duration
}

// liveGame reports on stdout when the session's dialog opens and closes,
// before the tick that first sees the change handles its input.
type liveGame struct {
	*readyGame
	shown bool
}

// Update reports a change of the dialog, then runs the session.
func (l *liveGame) Update() error {
	if shown := l.dialog.active(); shown != l.shown {
		l.shown = shown
		state := []byte{0}
		if shown {
			state[0] = 1
		}
		if err := WriteMsg(os.Stdout, msgSessionDialog, state); err != nil {
			return err
		}
	}
	return l.readyGame.Update()
}

// runLiveChild connects to the server in windowLiveServerEnv and runs the
// viewer as the CLI does: it sets the viewer's callbacks after the
// connection, and logs to stderr. It returns the exit status.
func runLiveChild(mode rdp.KeyboardMode) int {
	var s liveServer
	if err := json.Unmarshal([]byte(os.Getenv(windowLiveServerEnv)), &s); err != nil {
		fmt.Fprintln(os.Stderr, "live viewer:", err)
		return 1
	}
	opts := &rdp.Options{Host: s.Host, Port: s.Port, Username: s.User, Password: s.Password,
		RequireNLA: s.NLA, Width: s.Width, Height: s.Height, Depth: 32, HeartbeatTimeout: s.Heartbeat,
		AutoReconnect: s.Reconnect, Clipboard: true, ClipboardFiles: true, NoDPR: true, KeyboardMode: mode,
		Logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))}
	if s.GFX {
		dec, err := h264.Find()
		if err != nil {
			fmt.Fprintln(os.Stderr, "H.264 decoder:", err)
			return 1
		}
		opts.GFX, opts.NewH264Decoder = true, dec.New
	}
	client, err := rdp.NewClient(opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "live viewer:", err)
		return 1
	}
	defer client.Close()
	if err := client.Connect(); err != nil {
		fmt.Fprintln(os.Stderr, "live viewer:", err)
		return 1
	}
	g := newGame(client, opts, int(s.Width), int(s.Height))
	if err := runWindow(&liveGame{readyGame: &readyGame{game: g}}, int(s.Width), int(s.Height), true, "gopher-rdp"); err != nil {
		fmt.Fprintln(os.Stderr, "live viewer:", err)
		return 1
	}
	return 0
}

// startLiveViewer starts the viewer with the server, account, size and
// NLA, graphics, heartbeat and reconnect settings of opts in "scancode"
// or "unicode" mode, and waits for its first tick.
func startLiveViewer(t *testing.T, mode string, opts *rdp.Options) *windowChild {
	t.Helper()
	server, err := json.Marshal(liveServer{Host: opts.Host, Port: opts.Port, User: opts.Username,
		Password: opts.Password, Width: opts.Width, Height: opts.Height, NLA: opts.RequireNLA, GFX: opts.GFX,
		Heartbeat: opts.HeartbeatTimeout, Reconnect: opts.AutoReconnect})
	if err != nil {
		t.Fatal(err)
	}
	c := startTestProcess(t, windowLiveEnv+"="+mode, windowLiveServerEnv+"="+string(server))
	c.window = c.findWindow(`^gopher-rdp$`)
	if _, err := c.poll(msgSessionReady); err != nil {
		t.Fatal(err)
	}
	return c
}

// filePreview returns a pixel of the focused Cancel button in the dialog
// that asks to share names with a server, in a window of the given size.
// paste is the file manager's selection, empty for a drop.
func filePreview(t *testing.T, size image.Point, host string, port int, names []string, paste fileCopy) []pixelWant {
	t.Helper()
	faces, err := newFormFaces(1)
	if err != nil {
		t.Fatal(err)
	}
	d := fileDrop{target: net.JoinHostPort(host, strconv.Itoa(port)), offer: &cliprdr.FileOffer{}, names: names, paste: paste}
	content := d.content()
	layout := layoutDialog(&content, faces, size, 1)
	cancel := layout.buttons[0].Add(layout.panel.Min)
	return []pixelWant{{cancel.Min.X, center(cancel).Y, color.NRGBA(formAccent)}}
}
