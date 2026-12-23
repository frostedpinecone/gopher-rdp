package web

import (
	"encoding/binary"
	"errors"
	"slices"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/protocol/audin"
	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// clipboardAckTimeout bounds how long a browser clipboard announcement
// waits for CB_FORMAT_LIST_RESPONSE before forwarding the next input
// event (such as Ctrl+V).
const clipboardAckTimeout = 250 * time.Millisecond

// Types of the browser messages that the dialog over the session sends.
const (
	inputCancel byte = 0x0F // stops connecting: [0x0F]
	inputRetry  byte = 0x10 // connects again: [0x10][width:u16 LE][height:u16 LE]
	inputH264   byte = 0x11 // the page found that it decodes H.264: [0x11]
	inputRedraw byte = 0x12 // the page lost its picture: [0x12]
)

// inputClient receives decoded browser input for the RDP session.
type inputClient interface {
	SendKeyboardExtended(scancode uint16, pressed, extended bool) error
	SendUnicode(codepoint uint16, pressed bool) error
	SendPause() error
	SendLockKeys(keys rdp.LockKeys) error
	SendMouse(x, y int, buttons uint16) error
	SendMouseX(x, y int, flags uint16) error
	SendMouseWheel(x, y, delta int, horizontal bool) error
	Resize(width, height int) error
	ResizeMulti(monitors []disp.MonitorLayout) error
	RefreshRect(x, y, width, height int) error
	SetClipboard(text string) error
	SetClipboardImage(pngData []byte) error
	WaitClipboardAck(timeout time.Duration) error
	AudioInputFormat() (audin.AudioFormat, bool)
	SendAudioInput(pcm []byte) error
	SendCameraSample(nalData []byte)
}

// handleInput forwards one browser message. The first byte identifies the
// input device and the remaining numeric fields are little-endian.
func (s *monitorSession) handleInput(client inputClient, payload []byte) error {
	if len(payload) < 2 {
		return nil
	}
	switch payload[0] {
	case 0x01, 0x06:
		return handleKey(client, payload)
	case 0x02, 0x03, 0x0A:
		return s.handlePointer(client, payload)
	case 0x04:
		if len(payload) < 5 {
			return nil
		}
		w := int(binary.LittleEndian.Uint16(payload[1:3]))
		h := int(binary.LittleEndian.Uint16(payload[3:5]))
		return s.resizeDesktop(client, w, h)
	case 0x05:
		return setClipboardText(client, string(payload[1:]))
	case 0x08: // lock keys: [0x08][toggle flags:u8], as a Synchronize event has them
		return client.SendLockKeys(rdp.LockKeys(payload[1]))
	case 0x09:
		if s.dispatcher == nil {
			// The clipboard holds the image until the server requests it.
			return setClipboardImage(client, slices.Clone(payload[1:]))
		}
	case 0x07:
		if f, ok := client.AudioInputFormat(); ok {
			if pcm := microphonePCM(payload, f); len(pcm) > 0 {
				return client.SendAudioInput(pcm)
			}
		}
	case 0x0C:
		if s.dispatcher == nil {
			client.SendCameraSample(payload[1:])
		}
	case 0x0D:
		s.log.Info("JS: " + string(payload[1:]))
	default:
		s.log.Warn("unknown input type", "type", payload[0])
	}
	return nil
}

// setClipboardText announces browser text and waits briefly for the
// server's CB_FORMAT_LIST_RESPONSE before the following Ctrl+V arrives.
func setClipboardText(client inputClient, text string) error {
	if err := client.SetClipboard(text); err != nil {
		return err
	}
	_ = client.WaitClipboardAck(clipboardAckTimeout)
	return nil
}

// setClipboardImage announces a browser PNG image and waits briefly for
// the server's CB_FORMAT_LIST_RESPONSE.
func setClipboardImage(client inputClient, pngData []byte) error {
	if err := client.SetClipboardImage(pngData); err != nil {
		return err
	}
	_ = client.WaitClipboardAck(clipboardAckTimeout)
	return nil
}

// handleKey distinguishes Unicode text from physical scancodes and keeps
// the extended bit for navigation keys and right-hand modifiers.
func handleKey(client inputClient, payload []byte) error {
	if len(payload) < 5 {
		return nil
	}
	key := binary.LittleEndian.Uint16(payload[1:3])
	flags := binary.LittleEndian.Uint16(payload[3:5])
	pressed := flags&pdu.KbdFlagsRelease == 0
	if payload[0] == 0x06 {
		return client.SendUnicode(key, pressed)
	}
	if flags&pdu.KbdFlagsExtended1 != 0 { // Pause, sent as the protocol sends it
		if pressed {
			return client.SendPause()
		}
		return nil
	}
	return client.SendKeyboardExtended(key, pressed, flags&pdu.KbdFlagsExtended != 0)
}

// handlePointer translates monitor-local coordinates at the time of
// input. They stay on the tab's part of the desktop, and a tab without
// one sends nothing, so that no input reaches another monitor.
func (s *monitorSession) handlePointer(client inputClient, payload []byte) error {
	wheel := payload[0] == 0x03
	if len(payload) < 7 || wheel && len(payload) < 8 {
		return nil
	}
	x := int(binary.LittleEndian.Uint16(payload[1:3]))
	y := int(binary.LittleEndian.Uint16(payload[3:5]))
	if d := s.dispatcher; d != nil {
		d.mu.Lock()
		part := d.visible(s.index)
		d.mu.Unlock()
		if part.Width == 0 {
			return nil
		}
		x = part.X + min(x, part.Width-1)
		y = part.Y + min(y, part.Height-1)
	}
	buttons := binary.LittleEndian.Uint16(payload[5:7])
	var err error
	switch payload[0] {
	case 0x02:
		return client.SendMouse(x, y, buttons)
	case 0x0A:
		err = client.SendMouseX(x, y, buttons)
	default:
		// The wheel uses the buttons field for a signed 16-bit delta.
		delta := int(buttons^0x8000) - 0x8000
		err = client.SendMouseWheel(x, y, delta, payload[7] != 0)
	}
	// The back and forward buttons and the horizontal wheel never reach
	// a server that does not support them.
	if errors.Is(err, rdp.ErrNotSupported) {
		return nil
	}
	return err
}

// resizeDesktop applies a local resize or requests a new layout of the
// virtual desktop. The tabs are redrawn when the server confirms it.
func (s *monitorSession) resizeDesktop(client inputClient, width, height int) error {
	if width == 0 || height == 0 {
		return nil
	}
	d := s.dispatcher
	if d == nil {
		return client.Resize(width, height)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	layout, err := d.monitorLayout(s.index, width, height)
	if err != nil {
		return err
	}
	if slices.Equal(layout.rects, d.monitors) {
		return nil // the size rounds to the one already requested
	}
	return d.resizeTopology(client, layout)
}

// microphonePCM validates the browser's interleaved S16LE packet before
// passing through matching audio or converting to the negotiated format.
func microphonePCM(payload []byte, f audin.AudioFormat) []byte {
	const header = 7 // type, sample rate, channel count
	if len(payload) <= header {
		return nil
	}
	from := PCMFormat{
		Rate:     binary.LittleEndian.Uint32(payload[1:5]),
		Channels: binary.LittleEndian.Uint16(payload[5:7]),
		Bits:     16,
	}
	to := PCMFormat{Rate: f.SamplesPerSec, Channels: f.Channels, Bits: f.BitsPerSample}
	pcm := payload[header:]
	if !from.valid() || !to.valid() || len(pcm)%from.bytesPerFrame() != 0 {
		return nil
	}
	if from == to {
		return pcm
	}
	return convertPCM(pcm, from, to, maxWSPayload)
}
