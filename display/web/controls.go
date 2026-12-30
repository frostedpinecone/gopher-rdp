// Package web serves the browser viewer and forwards RDP events over
// WebSocket connections.
package web

import (
	"encoding/binary"
	"log/slog"
	"math"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
	"github.com/frostedpinecone/gopher-rdp/protocol/audin"
)

// browserControls sends camera, microphone and resize events to one viewer.
type browserControls struct {
	conn  *wsConn
	log   *slog.Logger
	bufMs int
}

// send reports the outcome of the write for this viewer only.
func (b browserControls) send(operation string, data []byte, attrs ...any) {
	if err := writeWSFrame(b.conn, data); err != nil {
		b.log.Warn("browser notification failed", "operation", operation, "error", err)
		b.conn.shutdown(b.log, nil)
		return
	}
	b.log.Info(operation+" sent to browser", attrs...)
}

// startAudioInput sends the negotiated recording format. A zero buffer
// duration lets the viewer choose its default.
func (b browserControls) startAudioInput(f audin.AudioFormat) {
	ms := b.bufMs
	if ms < 0 || ms > math.MaxUint16 {
		b.log.Warn("using browser default for invalid audio buffer duration", "bufMs", ms)
		ms = 0
	}
	buf := [11]byte{wsMsgAudioInput}
	binary.LittleEndian.PutUint16(buf[1:3], f.Channels)
	binary.LittleEndian.PutUint32(buf[3:7], f.SamplesPerSec)
	binary.LittleEndian.PutUint16(buf[7:9], f.BitsPerSample)
	binary.LittleEndian.PutUint16(buf[9:11], uint16(ms))
	b.send("audio input open", buf[:], "channels", f.Channels, "rate", f.SamplesPerSec,
		"bps", f.BitsPerSample, "bufMs", ms)
}

// stopAudioInput sends the all-zero format that stops microphone capture.
func (b browserControls) stopAudioInput() {
	buf := [11]byte{wsMsgAudioInput}
	b.send("audio input close", buf[:])
}

// startCamera encodes the frame dimensions and rate as 16-bit fields.
func (b browserControls) startCamera(width, height, fps int) {
	if width < 0 || width > math.MaxUint16 || height < 0 || height > math.MaxUint16 ||
		fps < 0 || fps > math.MaxUint16 {
		b.log.Warn("camera parameters out of range", "width", width, "height", height, "fps", fps)
		return
	}
	buf := [8]byte{wsMsgCameraCtrl, 0x01}
	binary.LittleEndian.PutUint16(buf[2:4], uint16(width))
	binary.LittleEndian.PutUint16(buf[4:6], uint16(height))
	binary.LittleEndian.PutUint16(buf[6:8], uint16(fps))
	b.send("camera start", buf[:], "width", width, "height", height, "fps", fps)
}

// stopCamera asks the viewer to release the camera.
func (b browserControls) stopCamera() {
	b.send("camera stop", []byte{wsMsgCameraCtrl, 0x02})
}

// sessionState is what a new tab has to know of its client.
type sessionState interface {
	State() rdp.ConnectionState
	Stalled() bool
}

// attached tells a new tab when its session can accept input, and that
// its connection is not answering at present. The socket can open
// before sign-in, or in the middle of recovery. The page ignores this
// snapshot if a live status reached it first.
func (b browserControls) attached(client sessionState) {
	state := statusConnected
	if client.State() != rdp.StateConnected {
		state = statusReconnecting
	}
	b.send("tab attached", []byte{wsMsgAttached, state})
	if client.Stalled() {
		b.stall(true)
	}
}

// stall tells the viewer that the server's computer stopped
// acknowledging what the client sends, or that the wait is over.
func (b browserControls) stall(stalled bool) {
	state := byte(0)
	if stalled {
		state = 1
	}
	b.send("connection stall", []byte{wsMsgStall, state}, "stalled", stalled)
}

// status tells the viewer whether the client is reconnecting.
func (b browserControls) status(state byte) {
	b.send("session status", []byte{wsMsgStatus, state}, "reconnecting", state == statusReconnecting)
}

// attempt tells the viewer about the next reconnect attempt.
func (b browserControls) attempt(a rdp.ReconnectAttempt) {
	b.send("reconnect attempt", attemptMessage(a), "attempt", a.Number, "limit", a.Limit)
}

// resize forwards a confirmed desktop size to the viewer.
func (b browserControls) resize(width, height int) {
	if width == 0 || height == 0 {
		// The framebuffer is absent between connections.
		return
	}
	if width < 0 || width > math.MaxUint16 || height < 0 || height > math.MaxUint16 {
		b.log.Warn("desktop dimensions out of range", "width", width, "height", height)
		return
	}
	buf := [5]byte{wsMsgResize}
	binary.LittleEndian.PutUint16(buf[1:3], uint16(width))
	binary.LittleEndian.PutUint16(buf[3:5], uint16(height))
	b.send("resize", buf[:], "width", width, "height", height)
}

// requestClipboardText requests a remote copy's text; the page cannot
// place images on the browser's clipboard.
func requestClipboardText(client *rdp.Client, log *slog.Logger) func(bool, bool) {
	return func(hasText, hasImage bool) {
		if err := display.FetchRemoteClipboard(client, hasText, hasImage, false); err != nil {
			log.Warn("clipboard text request failed", "error", err)
		}
	}
}
