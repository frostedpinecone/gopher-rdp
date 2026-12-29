package rdp

import (
	"github.com/frostedpinecone/gopher-rdp/protocol/audin"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpsnd"
)

// OnAudioData sets the callback invoked when decoded PCM audio arrives
// from the server via the rdpsnd channel.
func (c *Client) OnAudioData(fn func(*rdpsnd.AudioSample)) {
	c.cbMu.Lock()
	c.onAudioData = fn
	c.cbMu.Unlock()
}

// OnAudioClose sets the callback invoked when the server closes the
// audio channel.
func (c *Client) OnAudioClose(fn func()) {
	c.cbMu.Lock()
	c.onAudioClose = fn
	c.cbMu.Unlock()
}

// OnAudioInputOpen sets the callback invoked when the server opens the audio
// input channel and microphone capture should begin with the given format.
func (c *Client) OnAudioInputOpen(fn func(audin.AudioFormat)) {
	c.cbMu.Lock()
	c.onAudioInputOpen = fn
	c.cbMu.Unlock()
}

// OnAudioInputClose sets the callback invoked once when an active recording
// ends, including on connection loss or client shutdown. It may call Close.
func (c *Client) OnAudioInputClose(fn func()) {
	c.cbMu.Lock()
	c.onAudioInputClose = fn
	c.cbMu.Unlock()
}

// SendAudioInput sends raw PCM microphone audio to the server.
// Stops the silence fill on first call with real data.
// No-op if audio input is not active.
func (c *Client) SendAudioInput(pcm []byte) error {
	input := loadHandler(c, &c.audinHandler)
	if input == nil || !input.Recording() {
		return nil
	}
	c.silenceMu.Lock()
	if loadHandler(c, &c.audinHandler) == input {
		c.stopSilenceFillLocked()
	}
	c.silenceMu.Unlock()
	return input.SendAudioData(pcm)
}

// stopSilenceFillLocked stops and joins the sender before a new microphone
// or real samples take over. The sender never takes silenceMu.
// Must be called with c.silenceMu held.
func (c *Client) stopSilenceFillLocked() {
	if c.silenceStop != nil {
		close(c.silenceStop)
		<-c.silenceDone
		c.silenceStop, c.silenceDone = nil, nil
	}
}

// AudioInputFormat returns the active audio input format and whether
// recording is currently active. Used by display handlers to send the
// format to a newly connected viewer.
func (c *Client) AudioInputFormat() (audin.AudioFormat, bool) {
	input := loadHandler(c, &c.audinHandler)
	if input == nil {
		return audin.AudioFormat{}, false
	}
	if !input.Recording() {
		return audin.AudioFormat{}, false
	}
	return input.ActiveFormat(), true
}
