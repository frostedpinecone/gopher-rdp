package web

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/protocol/audin"
)

// TestBrowserControls checks each control frame on a failed connection
// followed by a healthy one. A disconnected monitor sits between them.
func TestBrowserControls(t *testing.T) {
	format := audin.AudioFormat{Channels: 2, SamplesPerSec: 48000, BitsPerSample: 16}
	tests := []struct {
		op     string
		notify func(browserControls)
		frame  []byte
	}{
		{"audio input open", func(b browserControls) { b.startAudioInput(format) },
			[]byte{0x82, 11, 7, 2, 0, 0x80, 0xbb, 0, 0, 16, 0, 0x2c, 1}},
		{"audio input close", browserControls.stopAudioInput,
			[]byte{0x82, 11, 7, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}},
		{"camera start", func(b browserControls) { b.startCamera(640, 480, 300) },
			[]byte{0x82, 8, 11, 1, 0x80, 2, 0xe0, 1, 0x2c, 1}},
		{"camera stop", browserControls.stopCamera, []byte{0x82, 2, 11, 2}},
		{"resize", func(b browserControls) { b.resize(1920, 1080) },
			[]byte{0x82, 5, 4, 0x80, 7, 0x38, 4}},
		{"connection stall", func(b browserControls) { b.stall(true) }, []byte{0x82, 2, 0x15, 1}},
		{"connection stall", func(b browserControls) { b.stall(false) }, []byte{0x82, 2, 0x15, 0}},
	}
	for _, tt := range tests {
		t.Run(tt.op, func(t *testing.T) {
			var logs bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&logs, nil))
			d := NewDispatcher(rdp.DefaultOptions(), make([]MonitorRect, 4), log, rdp.KeyboardScancode, nil)
			failed := &recordingConn{errWrite: io.ErrShortWrite}
			healthy := &recordingConn{}
			for i, c := range map[int]*recordingConn{1: failed, 3: healthy} {
				d.sessions[i] = &monitorSession{browserControls: browserControls{
					conn: &wsConn{Conn: c, done: make(chan struct{})}, log: log.With("monitor", i), bufMs: 300,
				}}
			}
			d.notifyViewers(func(b browserControls) {
				if !d.mu.TryLock() {
					t.Fatal("dispatcher locked during socket write")
				}
				d.mu.Unlock()
				tt.notify(b)
			})

			for _, c := range []*recordingConn{failed, healthy} {
				if len(c.writes) != 1 || !bytes.Equal(c.writes[0], tt.frame) {
					t.Fatalf("writes = %x, want [%x]", c.writes, tt.frame)
				}
			}
			checkControlLogs(t, &logs, tt.op)
			if failed.closes != 1 || healthy.closes != 0 {
				t.Fatalf("close calls = %d failed, %d healthy, want 1 and 0", failed.closes, healthy.closes)
			}
		})
	}
}

// checkControlLogs requires exactly one result per attempted write.
func checkControlLogs(t *testing.T, logs *bytes.Buffer, op string) {
	t.Helper()
	var failed, sent struct {
		Level, Msg, Operation, Error string
		Monitor                      int
	}
	dec := json.NewDecoder(logs)
	if err := dec.Decode(&failed); err != nil {
		t.Fatal(err)
	}
	if failed.Monitor != 1 || failed.Level != "WARN" || failed.Operation != op || failed.Error != io.ErrShortWrite.Error() {
		t.Fatalf("expected %s failure for monitor 1, got %+v", op, failed)
	}
	if err := dec.Decode(&sent); err != nil {
		t.Fatal(err)
	}
	if sent.Monitor != 3 || sent.Level != "INFO" || sent.Msg != op+" sent to browser" {
		t.Fatalf("expected %s success for monitor 3 only, got %+v", op, sent)
	}
	if dec.More() {
		t.Fatal("unexpected additional log entry")
	}
}

// TestControlFieldBounds checks the viewer's 16-bit fields before encoding.
func TestControlFieldBounds(t *testing.T) {
	var logs bytes.Buffer
	c := &recordingConn{}
	b := browserControls{conn: &wsConn{Conn: c}, log: slog.New(slog.NewTextHandler(&logs, nil)), bufMs: 65537}
	b.startAudioInput(audin.AudioFormat{Channels: 1})
	want := []byte{0x82, 11, 7, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	if len(c.writes) != 1 || !bytes.Equal(c.writes[0], want) {
		t.Fatalf("invalid buffer duration should use browser default, got %x", c.writes)
	}
	b.startCamera(640, 480, 65536)
	b.resize(-1, 480)
	if !strings.Contains(logs.String(), "camera parameters out of range") ||
		!strings.Contains(logs.String(), "desktop dimensions out of range") || len(c.writes) != 1 {
		t.Fatalf("invalid fields produced writes %x, logs %s", c.writes, &logs)
	}
}

// TestClipboardRequestErrors copies an image alone and then text and an
// image remotely: the browser viewer requests nothing for the image and
// only the text for the second copy, and logs that request's failure on a
// client that is not connected.
func TestClipboardRequestErrors(t *testing.T) {
	var logs bytes.Buffer
	request := requestClipboardText(&rdp.Client{}, slog.New(slog.NewTextHandler(&logs, nil)))
	request(false, true)
	if logs.Len() != 0 {
		t.Fatalf("an image-only copy made the browser viewer request something: %s", &logs)
	}
	request(true, true)
	if !strings.Contains(logs.String(), "clipboard text request failed") ||
		strings.Count(logs.String(), rdp.ErrNotConnected.Error()) != 1 {
		t.Fatalf("expected one clipboard text request failure, got %s", &logs)
	}
}
