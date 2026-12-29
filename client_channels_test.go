package rdp

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/caps"
	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
	"github.com/frostedpinecone/gopher-rdp/protocol/dvc"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
	"github.com/frostedpinecone/gopher-rdp/protocol/urbdrc"
)

// channelSession runs mcsConnect against a scripted response that
// assigns IDs to the static channels the options request.
func channelSession(t *testing.T, change func(*Options)) (*Client, *packetCapture) {
	t.Helper()
	c, conn := captureClient()
	c.log, c.logPdu, c.logSec = discardLogger, discardLogger, discardLogger
	c.opts.Clipboard = false
	if change != nil {
		change(c.opts)
	}
	// The client maps as many IDs as it requested channels.
	conn.input.Reset(rdptest.ConnectResponse(0, 4))
	if err := c.mcsConnect(); err != nil {
		t.Fatal(err)
	}
	return c, conn
}

// TestStaticChannelDefinitions checks the static channels and options
// the client requests, in order, and the handlers it registers.
func TestStaticChannelDefinitions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Options)
		want   []string
	}{
		{"minimal", nil, []string{"rdpdr", "drdynvc"}},
		{"clipboard", func(o *Options) { o.Clipboard = true }, []string{"rdpdr", "cliprdr", "drdynvc"}},
		{"drive", func(o *Options) { o.Drives = []DriveRedirect{{Name: "share", LocalPath: t.TempDir()}} },
			[]string{"rdpdr", "rdpsnd", "drdynvc"}},
		{"serial", func(o *Options) { o.Serials = []SerialRedirect{{Name: "COM3", Path: "/dev/null"}} },
			[]string{"rdpdr", "rdpsnd", "drdynvc"}},
		{"parallel", func(o *Options) { o.Parallels = []ParallelRedirect{{Name: "LPT1", Path: "/dev/null"}} },
			[]string{"rdpdr", "rdpsnd", "drdynvc"}},
		{"printer", func(o *Options) { o.Printers = []PrinterRedirect{{Name: "P", OutputDir: t.TempDir()}} },
			[]string{"rdpdr", "rdpsnd", "drdynvc"}},
		{"smart card", func(o *Options) { o.Smartcard = &SmartcardRedirect{SocketPath: "/nonexistent/pcscd.comm"} },
			[]string{"rdpdr", "rdpsnd", "drdynvc"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := channelSession(t, tc.change)
			options := map[string]uint32{"rdpdr": 0xc0000000, "rdpsnd": 0xc0000000, "cliprdr": 0xc0a00000, "drdynvc": 0x80400000}
			if !slices.Equal(c.channelNames, tc.want) {
				t.Fatalf("channels %v, want %v", c.channelNames, tc.want)
			}
			for i, name := range tc.want {
				id := uint16(1004 + i)
				if c.channelMap[id] != name || c.channelOpts[id] != options[name] {
					t.Fatalf("channel %d is %q with options %#x", id, c.channelMap[id], c.channelOpts[id])
				}
			}
			registered := slices.Sorted(func(yield func(string) bool) {
				for name := range c.channelHandlers {
					if !yield(name) {
						return
					}
				}
			})
			devices := len(tc.want) == 3 && tc.want[1] == "rdpsnd"
			want := []string{"drdynvc"}
			if tc.name == "clipboard" {
				want = []string{"cliprdr", "drdynvc"}
			}
			if devices {
				want = []string{"drdynvc", "rdpdr"}
			}
			if !slices.Equal(registered, want) || (c.clipHandler != nil) != (tc.name == "clipboard") || (c.rdpdrHandler != nil) != devices {
				t.Fatalf("handlers for %v, clipboard %v, rdpdr %v", registered, c.clipHandler != nil, c.rdpdrHandler != nil)
			}
		})
	}
}

// dynamicSession is a session whose drdynvc static channel carries the
// dynamic channel PDUs of a test.
type dynamicSession struct {
	t     *testing.T
	c     *Client
	conn  *packetCapture
	names []string // channels reported to OnDynChannel
}

// newDynamicSession connects with audio, a microphone and a camera, and
// a USB handler without devices.
func newDynamicSession(t *testing.T, change func(*Options)) *dynamicSession {
	t.Helper()
	s := &dynamicSession{t: t}
	s.c, s.conn = channelSession(t, func(o *Options) {
		o.AudioOut, o.AudioIn, o.Camera = &AudioConfig{}, &AudioConfig{}, true
		if change != nil {
			change(o)
		}
	})
	s.c.OnDynChannel(func(name string, _ *dvc.DynChannel) { s.names = append(s.names, name) })
	s.c.urbdrcHandler = urbdrc.NewHandler(func(id uint32, data []byte) error { return s.c.dvc.SendData(id, data) }, discardLogger)
	return s
}

// send delivers one dynamic channel PDU and returns the packets the
// client wrote in reply.
func (s *dynamicSession) send(pdu []byte) [][]byte {
	before := len(s.conn.packets)
	id := uint16(1004 + slices.Index(s.c.channelNames, "drdynvc"))
	s.c.handleVirtualChannelData(id, channelChunk(uint32(len(pdu)), chunkFirst|chunkLast, string(pdu)))
	return s.conn.packets[before:]
}

// create opens a dynamic channel and returns its Create Response status
// and how many more packets the client sent as the channel opened.
func (s *dynamicSession) create(id byte, name string) (uint32, int) {
	replies := s.send(slices.Concat([]byte{dvc.CmdCreate << 4, id}, []byte(name), []byte{0}))
	if len(replies) == 0 {
		s.t.Fatalf("no Create Response for %q", name)
	}
	response := replies[0]
	if response[len(response)-5] != id {
		s.t.Fatalf("Create Response for channel %d instead of %d", response[len(response)-5], id)
	}
	return binary.LittleEndian.Uint32(response[len(response)-4:]), len(replies) - 1
}

// TestDynamicChannelRouting opens each dynamic channel the client knows
// and checks whether it is accepted, what it sends on opening, which
// handler takes it and which channels reach OnDynChannel.
func TestDynamicChannelRouting(t *testing.T) {
	const rejected = 0xc0000001
	// RIM_EXCHANGE_CAPABILITY_REQUEST, which only the USB handler answers,
	// and an RDPECAM Activate Device Request, which only a camera device
	// channel answers.
	usbProbe := []byte{0, 0, 0, 0, 5, 0, 0, 0, 0, 1, 0, 0, 1, 0, 0, 0}
	cameraProbe := []byte{2, 7}
	for _, tc := range []struct {
		name      string
		noAudio   bool
		status    uint32
		opening   int
		handler   func(*Client) bool
		dyn       bool
		probe     int    // replies to the probe
		probeWith []byte // usbProbe when nil
	}{
		{name: "Microsoft::Windows::RDS::Video::Control::v08.01", status: rejected},
		{name: "Microsoft::Windows::RDS::Video::Data::v08.01", status: rejected},
		{name: "ECHO", dyn: true, probe: 1},
		{name: "Microsoft::Windows::RDS::DisplayControl", dyn: true, handler: func(c *Client) bool { return c.dispHandler != nil }},
		{name: "Microsoft::Windows::RDS::Graphics", dyn: true, opening: 1, handler: func(c *Client) bool { return c.egfxHandler != nil }},
		{name: "AUDIO_PLAYBACK_DVC", dyn: true, handler: func(c *Client) bool { return c.rdpsndHandler != nil }},
		{name: "AUDIO_PLAYBACK_DVC", noAudio: true, status: rejected, dyn: true, handler: func(c *Client) bool { return c.rdpsndHandler == nil }},
		{name: "AUDIO_INPUT", dyn: true, handler: func(c *Client) bool { return c.audinHandler != nil }},
		{name: "RDCamera_Device_Enumerator", dyn: true, opening: 1, handler: func(c *Client) bool { return c.rdpecamHandler != nil }},
		{name: "gopher-rdp-cam0", dyn: true, probe: 1, probeWith: cameraProbe},
		{name: "Other camera probe", dyn: true, probeWith: cameraProbe},
		{name: "URBDRC", dyn: true, probe: 1},
		{name: "Other", dyn: true},
	} {
		t.Run(fmt.Sprintf("%s noAudio=%v", tc.name, tc.noAudio), func(t *testing.T) {
			s := newDynamicSession(t, func(o *Options) {
				if tc.noAudio {
					o.AudioOut = nil
				}
			})
			status, opening := s.create(7, tc.name)
			if status != tc.status || opening != tc.opening {
				t.Fatalf("status %#x and %d packets on opening, want %#x and %d", status, opening, tc.status, tc.opening)
			}
			if tc.handler != nil && !tc.handler(s.c) {
				t.Fatal("no handler took the channel")
			}
			if tc.status == 0 {
				probe := tc.probeWith
				if probe == nil {
					probe = usbProbe
				}
				if replies := s.send(slices.Concat([]byte{dvc.CmdData << 4, 7}, probe)); len(replies) != tc.probe {
					t.Fatalf("%d replies to probe %x, want %d", len(replies), probe, tc.probe)
				}
			}
			if wantNames := map[bool][]string{true: {tc.name}}[tc.dyn]; !slices.Equal(s.names, wantNames) {
				t.Fatalf("OnDynChannel saw %q, want %q", s.names, wantNames)
			}
		})
	}
}

// TestEchoChannel sends data on the ECHO channel back unchanged.
func TestEchoChannel(t *testing.T) {
	s := newDynamicSession(t, nil)
	s.create(9, "ECHO")
	replies := s.send([]byte{dvc.CmdData << 4, 9, 'p', 'i', 'n', 'g'})
	if len(replies) != 1 || !bytes.HasSuffix(replies[0], []byte{dvc.CmdData << 4, 9, 'p', 'i', 'n', 'g'}) {
		t.Fatalf("replies %x", replies)
	}
}

// TestMicrophoneChannelWithoutMicrophone accepts AUDIO_INPUT without a
// microphone handler and only reports it.
func TestMicrophoneChannelWithoutMicrophone(t *testing.T) {
	s := newDynamicSession(t, func(o *Options) { o.AudioIn = nil })
	if status, opening := s.create(6, "AUDIO_INPUT"); status != 0 || opening != 0 || s.c.audinHandler != nil {
		t.Fatalf("status %#x, %d packets on opening", status, opening)
	}
	if !slices.Equal(s.names, []string{"AUDIO_INPUT"}) {
		t.Fatalf("OnDynChannel saw %q", s.names)
	}
}

// checkPlayback checks the training timestamp and size on the channel
// that received them. Each probe carries a distinct timestamp.
func (s *dynamicSession) checkPlayback(id, stamp byte) {
	s.t.Helper()
	training := []byte{0x30, id, 6, 0, 4, 0, stamp, 7, 6, 5}
	if replies := s.send(training); len(replies) != 1 || !bytes.HasSuffix(replies[0], training) {
		s.t.Errorf("playback channel %d: training %x received replies %x", id, training, replies)
	}
}

// TestSecondAudioPlaybackChannel refuses overlapping playback but lets
// the server reopen it. The second channel used to succeed yet stay silent.
func TestSecondAudioPlaybackChannel(t *testing.T) {
	s := newDynamicSession(t, nil)
	defer s.c.closeHandlers()
	const playback = "AUDIO_PLAYBACK_DVC"
	if code, n := s.create(3, playback); code != 0 || n != 0 {
		t.Fatalf("first channel: status %#x, extra packets %d", code, n)
	}
	first := s.c.rdpsndHandler
	s.checkPlayback(3, 11)
	if code, n := s.create(4, playback); code != 0xc0000001 || n != 0 || s.c.rdpsndHandler != first {
		t.Errorf("overlap: status %#x, extra packets %d, handler replaced %t", code, n, s.c.rdpsndHandler != first)
	}
	s.send([]byte{0x40, 4})
	s.checkPlayback(3, 22)
	s.send([]byte{0x40, 3})
	if s.c.rdpsndHandler != nil {
		t.Error("closed playback handler still installed")
	}
	if code, n := s.create(4, playback); code != 0 || n != 0 || s.c.rdpsndHandler == first {
		t.Errorf("reopen: status %#x, extra packets %d, handler reused %t", code, n, s.c.rdpsndHandler == first)
	}
	s.checkPlayback(4, 33)
}

// TestPlaybackOpen checks a failed creation cannot claim the audio
// output. Previously the next channel never answered training.
func TestPlaybackOpen(t *testing.T) {
	for _, how := range []string{"refusal", "failed response"} {
		t.Run(how, func(t *testing.T) {
			s := newDynamicSession(t, nil)
			defer s.c.closeHandlers()
			const playback = "AUDIO_PLAYBACK_DVC"
			s.failChannelOpen(playback, how)
			if s.c.rdpsndHandler != nil {
				t.Error("playback installed without a successful response")
			}
			if code, n := s.create(9, playback); code != 0 || n != 0 {
				t.Fatalf("retry: status %#x, extra packets %d", code, n)
			}
			s.checkPlayback(9, 44)
		})
	}
}

// displayCaps is a DISPLAYCONTROL_CAPS_PDU allowing 16 monitors.
func displayCaps() []byte {
	caps := binary.LittleEndian.AppendUint32(nil, disp.TypeCaps)
	caps = binary.LittleEndian.AppendUint32(caps, 20)
	caps = binary.LittleEndian.AppendUint32(caps, 16)
	caps = binary.LittleEndian.AppendUint32(caps, 8192)
	return binary.LittleEndian.AppendUint32(caps, 8192)
}

// TestDisplayChannelFlushesQueuedResize sends the single size or layout
// queued before the display channel's capabilities arrived, once they
// do, with the session's DPI scale when it has one.
func TestDisplayChannelFlushesQueuedResize(t *testing.T) {
	for _, tc := range []struct {
		name               string
		scale              uint32
		resize             func(*Client) error
		monitors, wantW    int
		wantScale, wantDPI uint32
	}{
		{"single", 0, func(c *Client) error { return c.Resize(1919, 1080) }, 1, 1918, 100, 100},
		{"single scaled", 150, func(c *Client) error { return c.Resize(1919, 1080) }, 1, 1918, 150, 100},
		{"layout", 0, func(c *Client) error {
			return c.ResizeMulti([]disp.MonitorLayout{
				{Flags: disp.MonitorLayoutPrimary, Width: 1280, Height: 1024},
				{Left: 1280, Width: 800, Height: 600},
			})
		}, 2, 1280, 100, 100},
		{"nothing queued", 0, func(*Client) error { return nil }, 0, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newDynamicSession(t, func(o *Options) { o.DesktopScaleFactor = tc.scale })
			s.c.setState(StateConnected)
			s.create(5, "Microsoft::Windows::RDS::DisplayControl")
			if err := tc.resize(s.c); err != nil {
				t.Fatal(err)
			}
			replies := s.send(slices.Concat([]byte{dvc.CmdData << 4, 5}, displayCaps()))
			if s.c.pendingResize.pending() || len(replies) != min(tc.monitors, 1) {
				t.Fatalf("%d replies to the capabilities, resize still queued: %v", len(replies), s.c.pendingResize.pending())
			}
			if tc.monitors == 0 {
				return
			}
			_, layout, ok := bytes.Cut(replies[0], []byte{dvc.CmdData << 4, 5})
			if !ok || len(layout) < 16+40*tc.monitors {
				t.Fatalf("reply %x holds no monitor layout", replies[0])
			}
			first := layout[16:]
			if count, w := binary.LittleEndian.Uint32(layout[12:]), binary.LittleEndian.Uint32(first[12:]); int(count) != tc.monitors || int(w) != tc.wantW {
				t.Fatalf("layout of %d monitors, first %d wide", count, w)
			}
			if scale := binary.LittleEndian.Uint32(first[32:]); scale != tc.wantScale {
				t.Fatalf("desktop scale %d, want %d", scale, tc.wantScale)
			}
		})
	}
}

// layoutSent returns the monitor count and the first monitor's width of
// the display layout in a reply on dynamic channel 5.
func layoutSent(t *testing.T, reply []byte) (count, width uint32) {
	t.Helper()
	_, layout, ok := bytes.Cut(reply, []byte{dvc.CmdData << 4, 5})
	if !ok || len(layout) < 16+40 {
		t.Fatalf("reply %x holds no monitor layout", reply)
	}
	return binary.LittleEndian.Uint32(layout[12:]), binary.LittleEndian.Uint32(layout[16+12:])
}

// logHook is a log handler that runs fn at each message containing
// message, to act at the moment the code under test logs it.
type logHook struct {
	slog.Handler
	message string
	fn      func()
	calls   int
}

// Enabled reports every level, so that Handle sees debug messages.
func (h *logHook) Enabled(context.Context, slog.Level) bool { return true }

// Handle runs fn at a matching message.
func (h *logHook) Handle(_ context.Context, r slog.Record) error {
	if strings.Contains(r.Message, h.message) {
		h.calls++
		h.fn()
	}
	return nil
}

// TestResizeWhileCapabilitiesArrive delivers the display channel's
// capabilities when Resize or ResizeMulti logs that it is queuing its
// request, the moment at which the readiness check and the queue once
// came apart. The request reaches the server once and nothing stays
// queued.
func TestResizeWhileCapabilitiesArrive(t *testing.T) {
	for _, tc := range []struct {
		name     string
		resize   func(*Client) error
		monitors uint32
	}{
		{"single", func(c *Client) error { return c.Resize(640, 480) }, 1},
		{"layout", func(c *Client) error {
			return c.ResizeMulti([]disp.MonitorLayout{
				{Flags: disp.MonitorLayoutPrimary, Width: 640, Height: 480},
				{Left: 640, Width: 640, Height: 480},
			})
		}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newDynamicSession(t, nil)
			s.c.setState(StateConnected)
			s.create(5, disp.ChannelName)
			h := &logHook{Handler: slog.DiscardHandler, message: "not ready, queuing", fn: func() {
				s.send(slices.Concat([]byte{dvc.CmdData << 4, 5}, displayCaps()))
			}}
			s.c.log = slog.New(h)
			before := len(s.conn.packets)
			if err := tc.resize(s.c); err != nil {
				t.Fatal(err)
			}
			sent := s.conn.packets[before:]
			if h.calls != 1 || !s.c.dispHandler.Ready() {
				t.Fatalf("the capabilities arrived %d times while queuing", h.calls)
			}
			if len(sent) != 1 || s.c.pendingResize.pending() {
				t.Fatalf("sent %d layouts, still queued: %t", len(sent), s.c.pendingResize.pending())
			}
			if count, _ := layoutSent(t, sent[0]); count != tc.monitors {
				t.Errorf("sent %d monitors, want %d", count, tc.monitors)
			}
		})
		t.Run("reopen/"+tc.name, func(t *testing.T) {
			// Pause the caller at the state check, where it used to
			// have cached a handler still waiting for capabilities.
			s := newDynamicSession(t, nil)
			c := s.c
			defer c.closeHandlers()
			c.setState(StateConnected)
			s.create(6, disp.ChannelName)
			done := make(chan error, 1)
			var before int
			func() {
				c.stateMu.Lock()
				defer c.stateMu.Unlock()
				go func() { done <- tc.resize(c) }()
				waitForStack(t, "(*Client).Resize", "(*Client).State(")
				s.send([]byte{dvc.CmdClose << 4, 6})
				s.create(5, disp.ChannelName)
				s.send(slices.Concat([]byte{dvc.CmdData << 4, 5}, displayCaps()))
				before = len(s.conn.packets)
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("resize blocked after the replacement channel opened")
			}
			sent := s.conn.packets[before:]
			if len(sent) != 1 || c.pendingResize.pending() {
				t.Fatalf("replacement sent %d layouts, pending width %d", len(sent), c.pendingResize.width)
			}
			if n, w := layoutSent(t, sent[0]); n != tc.monitors || w != 640 {
				t.Errorf("replacement sent %d monitors, first width %d", n, w)
			}
		})
	}
}

// TestResizeLatestQueued queues a two-monitor layout and a single size,
// in both orders, before the display channel is ready. Its capabilities
// send only the later request, and the session keeps that request's
// size and monitors for a reconnect.
func TestResizeLatestQueued(t *testing.T) {
	layout := func(c *Client) error {
		return c.ResizeMulti([]disp.MonitorLayout{
			{Flags: disp.MonitorLayoutPrimary, Width: 640, Height: 480},
			{Left: 640, Width: 640, Height: 480},
		})
	}
	single := func(c *Client) error { return c.Resize(900, 600) }
	for _, tc := range []struct {
		name            string
		first, second   func(*Client) error
		monitors, width uint32
		saved           int // monitors a reconnect announces
		w, h            uint16
	}{
		{"layout then single", layout, single, 1, 900, 0, 900, 600},
		{"single then layout", single, layout, 2, 640, 2, 1280, 480},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newDynamicSession(t, nil)
			s.c.setState(StateConnected)
			s.create(5, disp.ChannelName)
			if err := tc.first(s.c); err != nil {
				t.Fatal(err)
			}
			if err := tc.second(s.c); err != nil {
				t.Fatal(err)
			}
			replies := s.send(slices.Concat([]byte{dvc.CmdData << 4, 5}, displayCaps()))
			if len(replies) != 1 || s.c.pendingResize.pending() {
				t.Fatalf("sent %d layouts, still queued: %t", len(replies), s.c.pendingResize.pending())
			}
			if count, width := layoutSent(t, replies[0]); count != tc.monitors || width != tc.width {
				t.Errorf("sent %d monitors, the first %d wide; want %d, %d wide", count, width, tc.monitors, tc.width)
			}
			_, w, h, err := s.c.connectInitial(s.c.staticChannels())
			if err != nil || len(s.c.opts.Monitors) != tc.saved || w != tc.w || h != tc.h {
				t.Errorf("reconnect %dx%d with %d monitors, want %dx%d with %d: %v", w, h, len(s.c.opts.Monitors), tc.w, tc.h, tc.saved, err)
			}
		})
	}
}

// TestResizeBeforeFlush requests 900×600 once the display channel has
// its capabilities, while a queued 640×480 waits for the flush that
// follows them. The newer request is sent, and the flush sends nothing
// after it.
func TestResizeBeforeFlush(t *testing.T) {
	c, _ := connectedClient(t)
	var sent []uint32
	// The handler logs the capabilities between storing them and
	// calling its OnReady function.
	h := &logHook{Handler: slog.DiscardHandler, message: "server caps", fn: func() {
		if err := c.Resize(900, 600); err != nil {
			t.Error(err)
		}
	}}
	control := disp.NewHandler(func(data []byte) error {
		sent = append(sent, binary.LittleEndian.Uint32(data[16+12:]))
		return nil
	}, slog.New(h))
	c.dispHandler = control
	control.OnReady(func() { c.flushPendingResize(control) })
	if err := c.Resize(640, 480); err != nil {
		t.Fatal(err)
	}
	control.ProcessPDU(displayCaps())
	if h.calls != 1 || !slices.Equal(sent, []uint32{900}) {
		t.Errorf("sent widths %v after %d capabilities, want only 900", sent, h.calls)
	}
}

// TestResizeDuringFlush requests 900×600 while the flush of a queued
// 640×480 is still writing. The newer request goes out after it, so the
// server ends at the size asked for last.
func TestResizeDuringFlush(t *testing.T) {
	c, _ := connectedClient(t)
	writing, release := make(chan struct{}), make(chan struct{})
	sent := make(chan uint32, 2)
	control := disp.NewHandler(func(data []byte) error {
		w := binary.LittleEndian.Uint32(data[16+12:]) // the first monitor's width
		if w == 640 {
			close(writing)
			<-release
		}
		sent <- w
		return nil
	}, discardLogger)
	c.dispHandler = control
	control.OnReady(func() { c.flushPendingResize(control) })
	if err := c.Resize(640, 480); err != nil {
		t.Fatal(err)
	}
	go control.ProcessPDU(displayCaps())
	<-writing
	done := make(chan error, 1)
	go func() { done <- c.Resize(900, 600) }()
	select {
	case w := <-sent:
		close(release)
		t.Fatalf("sent %d wide while the queued resize was still being written", w)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := []uint32{<-sent, <-sent}; !slices.Equal(got, []uint32{640, 900}) {
		t.Errorf("sent widths %v, want 640 then 900", got)
	}
}

// TestGraphicsReset resizes the framebuffer and the session when the
// graphics pipeline resets.
func TestGraphicsReset(t *testing.T) {
	for _, tc := range []struct{ w, h, wantW int }{{640, 480, 640}, {1025, 31, 1025}} {
		s := newDynamicSession(t, nil)
		s.c.framebuf = NewFramebuffer(10, 10)
		var resized [2]int
		s.c.OnResize(func(w, h int) { resized = [2]int{w, h} })
		s.create(8, "Microsoft::Windows::RDS::Graphics")
		reset := binary.LittleEndian.AppendUint16(nil, 0x000e)
		reset = binary.LittleEndian.AppendUint16(reset, 0)
		reset = binary.LittleEndian.AppendUint32(reset, 20)
		reset = binary.LittleEndian.AppendUint32(reset, uint32(tc.w))
		reset = binary.LittleEndian.AppendUint32(reset, uint32(tc.h))
		reset = binary.LittleEndian.AppendUint32(reset, 0)
		// An uncompressed single ZGFX segment carries the PDU.
		s.send(slices.Concat([]byte{dvc.CmdData << 4, 8, 0xe0, 0x04}, reset))
		if int(s.c.opts.Width) != tc.wantW || int(s.c.opts.Height) != tc.h ||
			s.c.framebuf.Width != tc.w || s.c.framebuf.Height != tc.h || resized != [2]int{tc.w, tc.h} {
			t.Fatalf("reset to %dx%d: session %dx%d, framebuffer %dx%d, OnResize %v", tc.w, tc.h,
				s.c.opts.Width, s.c.opts.Height, s.c.framebuf.Width, s.c.framebuf.Height, resized)
		}
	}
}

// TestConnectResponseRefused fails when the server's Connect Response
// carries a result other than rt-successful, before mapping channels.
func TestConnectResponseRefused(t *testing.T) {
	c, conn := captureClient()
	c.log = discardLogger
	conn.input.Reset(rdptest.ConnectResponse(1, 4))
	if err := c.mcsConnect(); !errors.Is(err, ErrMCSConnectFailed) || c.channelMap != nil || c.dvc != nil {
		t.Fatalf("mcsConnect = %v, channels %v", err, c.channelMap)
	}
}

// TestConnectDesktopSize keeps the size of the desktop a multi-monitor
// layout spans, which the Connect Initial requested.
func TestConnectDesktopSize(t *testing.T) {
	c, _ := channelSession(t, func(o *Options) {
		o.Monitors = []MonitorConfig{
			{Width: 1024, Height: 768, Primary: true},
			{X: -800, Y: -100, Width: 800, Height: 600},
		}
	})
	if c.opts.Width != 1824 || c.opts.Height != 868 {
		t.Fatalf("desktop %dx%d, want 1824x868", c.opts.Width, c.opts.Height)
	}
}

// TestHandshakeChannels connects through the shared fake server with
// each set of static channels the options request, and checks that the
// server gave every requested channel an ID.
func TestHandshakeChannels(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Options)
		want   []string
	}{
		{"clipboard off", func(o *Options) { o.Clipboard = false }, []string{"drdynvc", "rdpdr"}},
		{"clipboard on", func(*Options) {}, []string{"cliprdr", "drdynvc", "rdpdr"}},
		{"drive", func(o *Options) { o.Drives = []DriveRedirect{{Name: "share", LocalPath: t.TempDir()}} },
			[]string{"cliprdr", "drdynvc", "rdpdr", "rdpsnd"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, peer := net.Pipe()
				defer peer.Close()
				opts := DefaultOptions()
				opts.Host, opts.HeartbeatTimeout = "example.invalid", 0
				tc.change(opts)
				c, err := NewClient(opts)
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				c.dialContext = func(context.Context, string, string) (net.Conn, error) { return conn, nil }
				connected := make(chan error, 1)
				go func() { connected <- c.Connect() }()
				server := rdptest.Handshake(t, peer)
				if _, err := server.Write(rdptest.FontMap()); err != nil {
					t.Fatal(err)
				}
				if err := <-connected; err != nil {
					t.Fatal(err)
				}
				got := slices.Sorted(maps.Values(c.channelMap))
				if !slices.Equal(got, tc.want) {
					t.Errorf("channels with IDs %v, want %v", got, tc.want)
				}
			})
		})
	}
}

// TestClipboardFilePaste checks the complete shortcut in both input
// modes. Neither a pending list nor a replaced one may trigger a paste.
func TestClipboardFilePaste(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, conn := connectedClient(t)
		c.channelMap = map[uint16]string{1004: "cliprdr"}
		c.opts.ClipboardFiles = true
		c.setupClipboard()
		defer c.closeHandlers()
		h := c.clipHandler
		ack := []byte{3, 0, 1, 0, 0, 0, 0, 0}
		h.ProcessPDU([]byte{7, 0, 0, 0, 16, 0, 0, 0, 1, 0, 0, 0, 1, 0, 12, 0, 2, 0, 0, 0, 6, 0, 0, 0})
		h.ProcessPDU([]byte{1, 0, 0, 0, 0, 0, 0, 0})
		h.ProcessPDU(ack)
		name := filepath.Join(t.TempDir(), "local")
		if err := os.WriteFile(name, []byte("first"), 0600); err != nil {
			t.Fatal(err)
		}
		offer, err := c.PrepareClipboardFiles([]string{name})
		if err != nil {
			t.Fatal(err)
		}
		result := make(chan error, 1)
		go func() { result <- offer.Share(t.Context()) }()
		synctest.Wait()
		if len(conn.packets) != 3 {
			t.Fatalf("offer sent %d packets, want handshake and format list", len(conn.packets))
		}
		if err := c.PasteClipboardFiles(offer); err == nil || len(conn.packets) != 3 {
			t.Fatal("sent a paste before acceptance")
		}
		h.ProcessPDU(ack)
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		if err := c.PasteClipboardFiles(offer); err != nil {
			t.Fatal(err)
		}
		want := []uint16{4, 0, 0, 0, 4, 0, 0x1D, 0, 0, 0, 4, 0, 0x2F, 0,
			0, 0, 4, 0x8000, 0x2F, 0, 0, 0, 4, 0x8000, 0x1D, 0}
		if got := lastWords(t, conn, len(want)); !slices.Equal(got, want) || len(conn.packets) != 4 {
			t.Errorf("slow-path paste %x", got)
		}
		c.serverInputFlags.Store(uint32(caps.InputFlagFastPathInput))
		if err := c.PasteClipboardFiles(offer); err != nil {
			t.Fatal(err)
		}
		fast := []byte{0x10, 10, 0, 0x1D, 0, 0x2F, 1, 0x2F, 1, 0x1D}
		if len(conn.packets) != 5 || !bytes.Equal(conn.packets[4], fast) {
			t.Fatalf("fast-path paste %x", conn.packets[4:])
		}
		h.ProcessPDU(serverTextCopy)
		if err := c.PasteClipboardFiles(offer); err == nil || len(conn.packets) != 6 {
			t.Error("pasted a newer remote copy instead of the selected files")
		}
	})
}

// TestClipboardFileReconnect verifies that an old offer and sender are
// unusable after the next connection takes ownership of the channel.
func TestClipboardFileReconnect(t *testing.T) {
	c, conn := connectedClient(t)
	c.channelMap = map[uint16]string{1004: "cliprdr"}
	c.opts.ClipboardFiles = true
	name := filepath.Join(t.TempDir(), "selection")
	if err := os.WriteFile(name, []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PrepareClipboardFiles([]string{name}); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("before connect got %v", err)
	}
	c.setupClipboard()
	old := c.clipHandler
	old.ProcessPDU([]byte{7, 0, 0, 0, 16, 0, 0, 0, 1, 0, 0, 0, 1, 0, 12, 0, 2, 0, 0, 0, 6, 0, 0, 0})
	old.ProcessPDU([]byte{1, 0, 0, 0, 0, 0, 0, 0})
	old.ProcessPDU([]byte{3, 0, 1, 0, 0, 0, 0, 0})
	offer, err := c.PrepareClipboardFiles([]string{name})
	if err != nil || len(conn.packets) != 2 || !slices.Equal(offer.Names(), []string{"selection"}) {
		t.Fatalf("prepared %v, handshake packets %d, error %v", offer, len(conn.packets), err)
	}
	c.closeHandlers()
	c.clearHandlers()
	c.setupClipboard()
	if err := offer.Share(t.Context()); err == nil {
		t.Error("shared an old preview on the new connection")
	}
	if err := old.SetLocalClipboard("late"); !errors.Is(err, errConnectionReplaced) || len(conn.packets) != 2 {
		t.Errorf("stale send returned %v, packets %d", err, len(conn.packets))
	}
}

// TestClipboardSurvivesReconnect copies text and turns sharing off, then
// clears the handlers and sets up the clipboard again, as a reconnect
// does. The next connection's handler keeps both.
func TestClipboardSurvivesReconnect(t *testing.T) {
	c, _ := connectedClient(t)
	c.setupClipboard()
	if err := c.SetClipboard("kept"); err != nil {
		t.Fatal(err)
	}
	c.SetClipboardEnabled(false)
	c.clearHandlers()
	if c.clipHandler != nil {
		t.Fatal("clearHandlers kept the clipboard handler")
	}
	c.setupClipboard()
	if s := c.clipHandler.State(); !s.Disabled || s.Text != "kept" {
		t.Errorf("after a reconnect the clipboard state is %+v, want sharing off and the copied text", s)
	}
}

// serverTextCopy is a server Format List, in short format names,
// offering CF_UNICODETEXT (13): header type 2, flags 0, length 36, then
// the format ID and a 32-byte empty name.
var serverTextCopy = append([]byte{0x02, 0x00, 0x00, 0x00, 36, 0, 0, 0, 13, 0, 0, 0}, make([]byte, 32)...)

// TestClipboardUpdateSetLate reports a copy made in the session before
// the viewer set its OnClipboardUpdate callback, as the desktop viewers
// do once Connect has returned: the callback set next gets it, once. A
// local copy made meanwhile replaces it, so a callback set after that
// gets nothing.
func TestClipboardUpdateSetLate(t *testing.T) {
	for _, local := range []struct {
		name string
		copy func(*Client) error
	}{
		{"none", nil},
		{"text", func(c *Client) error { return c.SetClipboard("local") }},
		{"image", func(c *Client) error { return c.SetClipboardImage([]byte{0x89, 'P', 'N', 'G'}) }},
		{"text and image", func(c *Client) error { return c.SetClipboardData("local", []byte{0x89, 'P', 'N', 'G'}) }},
	} {
		t.Run(local.name, func(t *testing.T) {
			c, _ := connectedClient(t)
			c.channelMap = map[uint16]string{1004: "cliprdr"}
			c.setupClipboard()
			c.clipHandler.ProcessPDU(serverTextCopy)
			if local.copy != nil {
				if err := local.copy(c); err != nil {
					t.Fatal(err)
				}
			}
			var reports []string
			c.OnClipboardUpdate(func(text, image bool) { reports = append(reports, fmt.Sprintf("text=%t image=%t", text, image)) })
			c.OnClipboardUpdate(func(bool, bool) { reports = append(reports, "again") })
			want := []string{"text=true image=false"}
			if local.copy != nil {
				want = nil
			}
			if !slices.Equal(reports, want) {
				t.Errorf("the late callbacks got %q, want %q", reports, want)
			}
		})
	}
}

// graphicsWorkers counts the graphics pipeline's ACK workers once every
// goroutine in the bubble has settled.
func graphicsWorkers(t *testing.T) int {
	t.Helper()
	synctest.Wait()
	var stacks bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
		t.Fatal(err)
	}
	return bytes.Count(stacks.Bytes(), []byte("egfx.(*Handler).ackWorker("))
}

// TestGraphicsChannelHistory replays a Create Surface command by distance.
// Only a complete message can supply it. Reopening starts a new history.
func TestGraphicsChannelHistory(t *testing.T) {
	const name = "Microsoft::Windows::RDS::Graphics"
	create := []byte{9, 0, 0, 0, 15, 0, 0, 0, 3, 0, 1, 0, 1, 0, 0x20}
	multipart := slices.Concat([]byte{0xe1, 1, 0, 15, 0, 0, 0, 16, 0, 0, 0, 4}, create)
	wrongSize := bytes.Clone(multipart)
	wrongSize[3]++
	two := bytes.Clone(multipart)
	two[1] = 2
	for _, tc := range []struct {
		name string
		data []byte
		ok   bool
	}{
		{"complete", multipart, true},
		{"wrong size", wrongSize, false},
		{"short segment", slices.Concat(two, []byte{2, 0, 0, 0, 4}), false},
		{"incomplete token", slices.Concat(two, []byte{3, 0, 0, 0, 0x24, 0x20, 0}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newDynamicSession(t, nil)
			defer s.c.closeHandlers()
			open := func() {
				if code, _ := s.create(7, name); code != 0 || s.c.egfxHandler == nil {
					t.Fatalf("opening graphics channel returned %#x", code)
				}
			}
			send := func(data []byte) { s.send(slices.Concat([]byte{0x30, 7}, data)) }
			check := func(step string, want bool) {
				t.Helper()
				surfaces := s.c.egfxHandler.DumpSurfaces()
				if _, got := surfaces[3]; got != want {
					t.Fatalf("%s: surface 3 present=%t, want %t", step, got, want)
				}
			}
			open()
			send(multipart)
			check("initial command", true)
			remove := []byte{0xe0, 4, 10, 0, 0, 0, 10, 0, 0, 0, 3, 0}
			send(remove)
			check("initial deletion", false)
			send(tc.data)
			check("multipart command", tc.ok)
			send(remove)
			check("before replay", false)
			// Distance 25 spans the Create (15) and Delete (10) commands.
			send([]byte{0xe0, 0x24, 0x8e, 0x77, 0})
			check("history match", tc.ok)
			s.send([]byte{dvc.CmdClose << 4, 7})
			open()
			check("fresh channel", false)
			send(multipart)
			check("after reopen", true)
		})
	}
}

// ackFailConn accepts setup packets and fails only the acknowledgement
// of frame 7 on graphics channel 8. Its read side remains connected.
type ackFailConn struct {
	net.Conn
	err      error
	attempts int
}

// Write checks the dynamic channel header and complete acknowledgement.
func (c *ackFailConn) Write(data []byte) (int, error) {
	if bytes.HasSuffix(data, []byte{0x30, 8, 13, 0, 0, 0, 20, 0, 0, 0, 0, 0, 0, 0, 7, 0, 0, 0, 1, 0, 0, 0}) {
		c.attempts++
		return 0, c.err
	}
	return len(data), nil
}

// failFrameAck fails only the frame acknowledgement. A failure at the
// channel, before the transport, exercises the graphics writer's own
// error callback even when socket errors also trigger recovery.
func failFrameAck(t *testing.T, c *Client, atChannel bool) error {
	t.Helper()
	local, peer := net.Pipe()
	t.Cleanup(func() { _ = peer.Close() })
	conn := &ackFailConn{Conn: local, err: errors.New("frame write failed")}
	c.conn, c.tpktConn = conn, tpkt.NewConn(conn, discardLogger)
	c.userChannelID, c.ioChannelID = 1006, 1003
	c.channelMap = map[uint16]string{1004: "drdynvc"}
	c.setupChannels()
	if atChannel {
		c.dvc = dvc.NewHandler(func(data []byte) error {
			_, err := conn.Write(data)
			return err
		}, discardLogger, vcChunkSize)
		c.dvc.OnChannel(c.openDynamicChannel)
	}
	if err := c.startSession(); err != nil {
		t.Fatal(err)
	}
	if err := peer.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{
		slices.Concat([]byte{0x10, 8}, []byte(egfx.ChannelName), []byte{0}),
		{0x30, 8, 0xe0, 4, 11, 0, 0, 0, 16, 0, 0, 0, 0, 0, 0, 0, 7, 0, 0, 0, 12, 0, 0, 0, 12, 0, 0, 0, 7, 0, 0, 0},
	} {
		chunk := channelChunk(uint32(len(data)), 3, string(data))
		if _, err := peer.Write(rdptest.SendData(1004, chunk)); err != nil {
			t.Fatal(err)
		}
	}
	synctest.Wait()
	if conn.attempts != 1 {
		t.Fatalf("got %d frame write attempts, want one", conn.attempts)
	}
	return conn.err
}

// TestGraphicsAckFailure checks that a failed asynchronous write
// interrupts the read and reports its cause once.
func TestGraphicsAckFailure(t *testing.T) {
	for _, layer := range []string{"transport", "channel"} {
		t.Run(layer, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, err := NewClient(&Options{Host: "example.invalid", Logger: discardLogger})
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				var reported []error
				c.OnDisconnect(func(err error) { reported = append(reported, err) })
				errWrite := failFrameAck(t, c, layer == "channel")
				if len(reported) != 1 || !errors.Is(reported[0], errWrite) || !errors.Is(c.DisconnectCause(), errWrite) {
					t.Fatalf("disconnects %v, cause %v, want the frame write error", reported, c.DisconnectCause())
				}
				checkSessionSignals(t, c, c.SessionDone(), true, true)
			})
		})
	}
}

// TestGraphicsAckReconnect gets a new picture after the write failure,
// then loses the replacement connection for a different reason.
func TestGraphicsAckReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		next, peer := net.Pipe()
		c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
			return next, nil
		})
		defer c.Close()
		defer peer.Close()
		c.opts.Clipboard, c.opts.HeartbeatTimeout = false, 0
		c.opts.Width, c.opts.Height = 320, 240
		var attempts []error
		var pixels []byte
		c.OnReconnectAttempt(func(a ReconnectAttempt) { attempts = append(attempts, a.Err) })
		c.OnReconnected(func() { checkSessionSignals(t, c, c.SessionDone(), false, false) })
		c.OnBitmap(func(u *BitmapUpdate) { pixels = append(pixels, u.Data[0]) })
		errWrite := failFrameAck(t, c, true)
		if len(attempts) != 1 || !errors.Is(attempts[0], errWrite) {
			t.Fatalf("retries %v, want the frame write error", attempts)
		}
		server := rdptest.Handshake(t, peer)
		if _, err := server.Write(fontMapPDU.data); err != nil {
			t.Fatal(err)
		}
		sendSessionFrame(t, server, 0x31)
		if !bytes.Equal(pixels, []byte{0x31}) || c.State() != StateConnected {
			t.Fatalf("after recovery: pixels %x, state %v", pixels, c.State())
		}
		peer.Close()
		synctest.Wait()
		if len(attempts) != 2 || attempts[1] == nil || errors.Is(attempts[1], errWrite) {
			t.Fatalf("replacement read failed, reconnect causes %v", attempts)
		}
	})
}

// writeFailure keeps the packet the transport could not send.
type writeFailure struct {
	net.Conn
	packet []byte
	err    error
}

// Write records the attempted write and returns its original error.
func (w *writeFailure) Write(data []byte) (int, error) {
	w.packet = bytes.Clone(data)
	return 0, w.err
}

// TestGraphicsOpen checks that a failed replacement leaves the first
// channel drawing, and that only a successful replacement takes over.
func TestGraphicsOpen(t *testing.T) {
	for _, name := range []string{"refusal", "failed response"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newDynamicSession(t, nil)
				defer s.c.closeHandlers()
				base := graphicsWorkers(t)
				s.c.framebuf = NewFramebuffer(1, 1)
				open := func(id byte) {
					if code, n := s.create(id, egfx.ChannelName); code != 0 || n != 1 {
						t.Fatalf("opening %d: status %#x, extra packets %d", id, code, n)
					}
					s.send([]byte{0x30, id, 0xe0, 4, 9, 0, 0, 0, 15, 0, 0, 0, 1, 0, 1, 0, 1, 0, 32,
						15, 0, 0, 0, 20, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
				}
				draw := func(id, red byte) {
					s.send([]byte{0x30, id, 0xe0, 4, 4, 0, 0, 0, 24, 0, 0, 0, 1, 0, 0, 0, red, 255, 1, 0, 0, 0, 0, 0, 1, 0, 1, 0})
				}
				open(7)
				draw(7, 11)
				current := s.c.egfxHandler
				if s.c.framebuf.Pixels[0] != 11 || graphicsWorkers(t)-base != 1 {
					t.Fatal("first channel failed to draw or start its worker")
				}
				s.failChannelOpen(egfx.ChannelName, name)
				draw(7, 22)
				if s.c.egfxHandler != current || s.c.framebuf.Pixels[0] != 22 || graphicsWorkers(t)-base != 1 {
					t.Fatal("failed replacement took over the display or its worker")
				}
				open(9)
				draw(9, 33)
				draw(7, 44)
				s.send([]byte{0x30, 7, 0xe0, 4, 14, 0, 0, 0, 20, 0, 0, 0, 2, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0, 0})
				s.send([]byte{0x40, 7})
				if s.c.framebuf.Width != 1 || s.c.framebuf.Pixels[0] != 33 || graphicsWorkers(t)-base != 1 {
					t.Fatal("retired channel changed the replacement's screen or worker")
				}
			})
		})
	}
}

// failChannelOpen refuses channel 8 or fails its successful Create Response.
func (s *dynamicSession) failChannelOpen(name, how string) {
	s.t.Helper()
	if how == "refusal" {
		s.c.OnDynChannel(func(_ string, ch *dvc.DynChannel) { ch.Reject() })
		defer s.c.OnDynChannel(nil)
		if code, n := s.create(8, name); code != 0xc0000001 || n != 0 {
			s.t.Fatalf("refusal: status %#x, extra packets %d", code, n)
		}
		return
	}
	w := &writeFailure{Conn: s.conn, err: io.ErrClosedPipe}
	old := s.c.tpktConn
	s.c.tpktConn = tpkt.NewConn(w, discardLogger)
	s.send(slices.Concat([]byte{0x10, 8}, []byte(name), []byte{0}))
	s.c.tpktConn = old
	if !bytes.HasSuffix(w.packet, []byte{0x10, 8, 0, 0, 0, 0}) {
		s.t.Fatalf("failed the wrong packet %x", w.packet)
	}
}

// TestGraphicsChannelWorker counts the graphics pipeline's ACK workers
// as its channels open and close. Closing a channel stops its worker and
// clears its handler, a second channel replaces the first one's, the
// first channel's data stays with its own handler, a late close of the
// first leaves the second in place, and cleanup stops the last.
func TestGraphicsChannelWorker(t *testing.T) {
	const name = "Microsoft::Windows::RDS::Graphics"
	synctest.Test(t, func(t *testing.T) {
		s := newDynamicSession(t, nil)
		defer s.c.closeHandlers()
		base := graphicsWorkers(t)
		var previous *egfx.Handler
		// One uncompressed ZGFX segment holding a Create Surface PDU for a
		// 1×1 surface, on the channel given first.
		surface := func(id byte) func() {
			return func() { s.send([]byte{0x30, id, 0xe0, 4, 9, 0, 0, 0, 15, 0, 0, 0, 1, 0, 1, 0, 1, 0, 0x20}) }
		}
		for _, step := range []struct {
			name     string
			run      func()
			workers  int
			handler  string // nil, new or same, against the previous step
			surfaces int    // the current handler's, or -1 not to check
		}{
			{"open 7", func() { s.create(7, name) }, 1, "new", -1},
			{"close 7", func() { s.send([]byte{dvc.CmdClose << 4, 7}) }, 0, "nil", -1},
			{"open 8", func() { s.create(8, name) }, 1, "new", -1},
			{"open 9 beside 8", func() { s.create(9, name) }, 1, "new", 0},
			{"data on 8", surface(8), 1, "same", 0},
			{"data on 9", surface(9), 1, "same", 1},
			{"late close of 8", func() { s.send([]byte{dvc.CmdClose << 4, 8}) }, 1, "same", 1},
			{"close 9", func() { s.send([]byte{dvc.CmdClose << 4, 9}) }, 0, "nil", -1},
			{"open 10", func() { s.create(10, name) }, 1, "new", -1},
			{"cleanup", s.c.closeHandlers, 0, "same", -1},
		} {
			step.run()
			if n := graphicsWorkers(t) - base; n != step.workers {
				t.Errorf("%s: %d workers, want %d", step.name, n, step.workers)
			}
			gfx := s.c.egfxHandler
			var got string
			switch gfx {
			case nil:
				got = "nil"
			case previous:
				got = "same"
			default:
				got = "new"
			}
			if got != step.handler {
				t.Errorf("%s: handler %s, want %s", step.name, got, step.handler)
			}
			if step.surfaces >= 0 && gfx != nil && len(gfx.DumpSurfaces()) != step.surfaces {
				t.Errorf("%s: handler holds %d surfaces, want %d", step.name, len(gfx.DumpSurfaces()), step.surfaces)
			}
			previous = gfx
		}
	})
}

// dvcData reports whether packet carries DVC data for channel id: the
// Data header follows the TPKT, X.224, MCS and static channel headers.
func dvcData(packet []byte, id byte) bool {
	return len(packet) > 24 && packet[22] == dvc.CmdData<<4 && packet[23] == id
}

// TestDisplayChannelClose closes display control after a resize, gives
// its ID to ECHO, and resizes again. The resize queues and writes
// nothing, the old handler refuses to send, and a reopened display
// control channel sends the queued size once its capabilities arrive.
// A late close of an older display channel keeps the newer handler.
func TestDisplayChannelClose(t *testing.T) {
	const display = "Microsoft::Windows::RDS::DisplayControl"
	s := newDynamicSession(t, nil)
	defer s.c.closeHandlers()
	s.c.setState(StateConnected)
	s.c.connectedAt = time.Now() // within the grace period, a resize waits for display control
	s.create(5, display)
	s.send(slices.Concat([]byte{dvc.CmdData << 4, 5}, displayCaps()))
	before := len(s.conn.packets)
	if err := s.c.Resize(800, 600); err != nil || len(s.conn.packets) != before+1 || !dvcData(s.conn.packets[before], 5) {
		t.Fatalf("resize on open display control: %v, %d packets", err, len(s.conn.packets)-before)
	}
	old := s.c.dispHandler

	s.send([]byte{dvc.CmdClose << 4, 5})
	if s.c.dispHandler != nil {
		t.Error("display handler left in place after its channel closed")
	}
	if code, _ := s.create(5, "ECHO"); code != 0 {
		t.Fatalf("ECHO on channel 5 returned %#x", code)
	}
	before = len(s.conn.packets)
	if err := s.c.Resize(1024, 768); err != nil {
		t.Errorf("resize after close: %v", err)
	}
	if err := old.Resize(640, 480); !errors.Is(err, dvc.ErrChannelClosed) {
		t.Errorf("old handler's resize returned %v, want dvc.ErrChannelClosed", err)
	}
	if n := len(s.conn.packets) - before; n != 0 {
		t.Fatalf("%d packets written after display control closed", n)
	}

	s.create(6, display)
	got := s.send(slices.Concat([]byte{dvc.CmdData << 4, 6}, displayCaps()))
	if len(got) != 1 || !dvcData(got[0], 6) {
		t.Fatalf("reopened display control sent %d packets", len(got))
	}
	if width := binary.LittleEndian.Uint32(got[0][24+28:]); width != 1024 {
		t.Errorf("reopened display control sent width %d, want the queued 1024", width)
	}

	s.create(9, display)
	newest := s.c.dispHandler
	s.send([]byte{dvc.CmdClose << 4, 6})
	if s.c.dispHandler != newest || newest == nil {
		t.Error("closing an older display channel dropped the newer one's handler")
	}
}

// heldWriter holds the first write until release closes, after closing
// writing.
type heldWriter struct {
	*packetCapture
	writing, release chan struct{}
	once             sync.Once
}

// Write holds the first call and records every packet.
func (w *heldWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		close(w.writing)
		<-w.release
	})
	return w.packetCapture.Write(p)
}

// waitForStack waits until some goroutine's stack holds every frame
// given, such as a function and the lock it waits for.
func waitForStack(t *testing.T, frames ...string) {
	t.Helper()
	buf := make([]byte, 1<<20)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		stacks := buf[:runtime.Stack(buf, true)]
		for g := range bytes.SplitSeq(stacks, []byte("\n\n")) {
			if !slices.ContainsFunc(frames, func(f string) bool { return !bytes.Contains(g, []byte(f)) }) {
				return
			}
		}
	}
	t.Fatalf("no goroutine reached %q", frames)
}

// TestDisplaySendWaitingDuringClose holds another channel's write while
// an old display resize waits for the DVC send lock, then closes display
// control. Once the write finishes, the waiting resize is refused and
// writes nothing to the closed channel's ID.
func TestDisplaySendWaitingDuringClose(t *testing.T) {
	s := newDynamicSession(t, nil)
	defer s.c.closeHandlers()
	s.c.setState(StateConnected)
	s.create(5, "Microsoft::Windows::RDS::DisplayControl")
	s.send(slices.Concat([]byte{dvc.CmdData << 4, 5}, displayCaps()))
	s.create(7, "ECHO")
	old := s.c.dispHandler

	held := &heldWriter{packetCapture: s.conn, writing: make(chan struct{}), release: make(chan struct{})}
	s.c.tpktConn = tpkt.NewConn(held, discardLogger)
	sent := make(chan error, 1)
	go func() { sent <- s.c.dvc.SendData(7, []byte("held")) }()
	<-held.writing
	resized := make(chan error, 1)
	go func() { resized <- old.Resize(640, 480) }()
	waitForStack(t, "dvc.(*Handler).SendOn(", "sync.(*Mutex).Lock")

	s.send([]byte{dvc.CmdClose << 4, 5})
	before := len(s.conn.packets)
	close(held.release)
	if err := <-sent; err != nil {
		t.Fatalf("held write: %v", err)
	}
	if err := <-resized; !errors.Is(err, dvc.ErrChannelClosed) {
		t.Errorf("waiting resize returned %v, want dvc.ErrChannelClosed", err)
	}
	for i, p := range s.conn.packets[before:] {
		if dvcData(p, 5) {
			t.Errorf("packet %d wrote to channel 5 after it closed", before+i)
		}
	}
}

// cameraStart is a Start Streams Request for 1280×720 at 30 frames a
// second on device channel id.
func cameraStart(id byte) []byte {
	return []byte{0x30, id, 2, 0x0f, 0, 1, 0, 5, 0, 0, 0xd0, 2, 0, 0,
		30, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 1}
}

// cameraRequest delivers a Sample Request on device channel id without
// reading the capture, which the sample worker may be writing to.
func (s *dynamicSession) cameraRequest(id byte) {
	request := string([]byte{0x30, id, 2, 0x11, 0})
	s.c.handleVirtualChannelData(s.c.staticChannelID("drdynvc"), channelChunk(uint32(len(request)), chunkFirst|chunkLast, request))
}

// TestCameraChannelClose streams on camera device channel 4 with a
// sample request waiting, closes it and streams on channel 5. Capture
// stops once, closing a device channel that is not streaming leaves it
// running, and the first frame after the reopen reaches channel 5's
// request rather than the old one.
func TestCameraChannelClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newDynamicSession(t, nil)
		defer s.c.closeHandlers()
		cam := s.c.CameraHandler()
		var stops int
		cam.OnStopCapture(func() { stops++ })
		s.create(4, cam.DeviceID())
		s.send(cameraStart(4))
		s.cameraRequest(4)
		synctest.Wait()
		s.send([]byte{dvc.CmdClose << 4, 4})
		if stops != 1 {
			t.Errorf("closing the streaming channel stopped capture %d times, want once", stops)
		}
		s.create(5, cam.DeviceID())
		s.send(cameraStart(5))
		s.create(6, cam.DeviceID())
		s.send([]byte{dvc.CmdClose << 4, 6})
		if stops != 1 {
			t.Errorf("closing a channel that was not streaming stopped capture (%d stops)", stops)
		}

		s.c.SendCameraSample([]byte{0x55})
		synctest.Wait()
		before := len(s.conn.packets)
		s.cameraRequest(5)
		synctest.Wait()
		if got := s.conn.packets[before:]; len(got) != 1 || !bytes.HasSuffix(got[0], []byte{0x30, 5, 2, 0x12, 0, 0x55}) {
			t.Errorf("channel 5's request got %x, want the frame 55", got)
		}
	})
}

// TestCameraSendWaitingDuringClose holds another channel's write while
// a camera sample waits for the DVC send lock, then closes the camera
// channel. Once the write finishes, the waiting sample is refused and
// writes nothing to the closed channel's ID.
func TestCameraSendWaitingDuringClose(t *testing.T) {
	s := newDynamicSession(t, nil)
	defer s.c.closeHandlers()
	cam := s.c.CameraHandler()
	s.create(4, cam.DeviceID())
	s.send(cameraStart(4))
	s.create(7, "ECHO")
	s.cameraRequest(4)

	held := &heldWriter{packetCapture: s.conn, writing: make(chan struct{}), release: make(chan struct{})}
	s.c.tpktConn = tpkt.NewConn(held, discardLogger)
	sent := make(chan error, 1)
	go func() { sent <- s.c.dvc.SendData(7, []byte("held")) }()
	<-held.writing
	s.c.SendCameraSample([]byte{0x55})
	waitForStack(t, "dvc.(*Handler).SendOn(", "sync.(*Mutex).Lock")

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		closing := string([]byte{dvc.CmdClose << 4, 4})
		s.c.handleVirtualChannelData(s.c.staticChannelID("drdynvc"), channelChunk(2, chunkFirst|chunkLast, closing))
	}()
	waitForStack(t, "rdpecam.(*Handler).DevChannelClosed(")
	before := len(s.conn.packets)
	close(held.release)
	if err := <-sent; err != nil {
		t.Fatalf("held write: %v", err)
	}
	<-closed
	for i, p := range s.conn.packets[before:] {
		if dvcData(p, 4) {
			t.Errorf("packet %d wrote to camera channel 4 after it closed", before+i)
		}
	}
}
