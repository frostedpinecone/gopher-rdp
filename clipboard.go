package rdp

import (
	"context"
	"errors"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/cliprdr"
	"github.com/frostedpinecone/gopher-rdp/protocol/fastpath"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// OnClipboardUpdate sets the callback invoked when the remote clipboard
// changes. hasText is true if the server advertises CF_UNICODETEXT;
// hasImage is true if the server advertises CF_DIB. Call
// RequestClipboard / RequestClipboardImage to fetch the data. A copy the
// server reported before any callback was set, and that no local copy
// has replaced since, goes to fn at once: set OnClipboardText and
// OnClipboardImage first.
func (c *Client) OnClipboardUpdate(fn func(hasText, hasImage bool)) {
	c.cbMu.Lock()
	c.onClipboardUpdate = fn
	unreported := c.clipUnreported
	if fn != nil {
		c.clipUnreported = nil
	}
	c.cbMu.Unlock()
	if fn != nil && unreported != nil {
		fn(unreported.hasText, unreported.hasImage)
	}
}

// clipFormats holds the formats a remote copy offers.
type clipFormats struct{ hasText, hasImage bool }

// reportRemoteCopy passes a remote copy's formats to the OnClipboardUpdate
// callback, or keeps them for the callback set next: the desktop viewers
// set theirs once Connect has returned, after the server may have
// reported a copy made in the session before.
func (c *Client) reportRemoteCopy(hasText, hasImage bool) {
	c.cbMu.Lock()
	fn := c.onClipboardUpdate
	if fn == nil {
		c.clipUnreported = &clipFormats{hasText, hasImage}
	}
	c.cbMu.Unlock()
	if fn != nil {
		fn(hasText, hasImage)
	}
}

// forgetRemoteCopy drops a remote copy kept for a later callback: a local
// copy is newer.
func (c *Client) forgetRemoteCopy() {
	c.cbMu.Lock()
	c.clipUnreported = nil
	c.cbMu.Unlock()
}

// OnClipboardText sets the callback invoked when clipboard text data arrives
// from the server (in response to RequestClipboard).
func (c *Client) OnClipboardText(fn func(text string)) {
	c.cbMu.Lock()
	c.onClipboardText = fn
	c.cbMu.Unlock()
}

// OnClipboardImage sets the callback invoked when clipboard image data
// arrives from the server (in response to RequestClipboardImage). The
// data is PNG-encoded.
func (c *Client) OnClipboardImage(fn func(pngData []byte)) {
	c.cbMu.Lock()
	c.onClipboardImage = fn
	c.cbMu.Unlock()
}

// SetClipboardEnabled toggles clipboard forwarding at runtime. When disabled
// the protocol channel stays alive but no data is exchanged. When re-enabled,
// a fresh format list is sent to the server. The setting outlasts a
// reconnect.
func (c *Client) SetClipboardEnabled(enabled bool) {
	clip := loadHandler(c, &c.clipHandler)
	if clip == nil {
		return
	}
	clip.SetEnabled(enabled)
}

// SetClipboard replaces the local clipboard the remote session pastes from
// with text, and tells the server, once its clipboard channel is ready,
// that CF_UNICODETEXT is available; an image set before is no longer
// offered. The server requests the text when the user pastes. The text
// is offered again after a reconnect, until the remote session copies.
func (c *Client) SetClipboard(text string) error {
	clip := loadHandler(c, &c.clipHandler)
	if clip == nil {
		return ErrNotConnected
	}
	c.forgetRemoteCopy()
	return clip.SetLocalClipboard(text)
}

// SetClipboardImage replaces the local clipboard the remote session pastes
// from with a PNG image, as SetClipboard does with text; text set before is
// no longer offered. The server requests CF_DIB when the user pastes.
func (c *Client) SetClipboardImage(pngData []byte) error {
	clip := loadHandler(c, &c.clipHandler)
	if clip == nil {
		return ErrNotConnected
	}
	c.forgetRemoteCopy()
	return clip.SetLocalImage(pngData)
}

// SetClipboardData replaces the local clipboard the remote session pastes
// from with the text and PNG image of one local snapshot, offering
// whichever are non-empty.
func (c *Client) SetClipboardData(text string, pngData []byte) error {
	clip := loadHandler(c, &c.clipHandler)
	if clip == nil {
		return ErrNotConnected
	}
	c.forgetRemoteCopy()
	return clip.SetLocalData(text, pngData)
}

// PrepareClipboardFiles checks explicitly selected local paths for an
// outgoing copy. Enable Clipboard and ClipboardFiles before connecting.
// Present the destination and [cliprdr.FileOffer.Names] for approval
// before calling [cliprdr.FileOffer.Share]. The selection is specific
// to this connection and cannot be carried across a reconnect.
func (c *Client) PrepareClipboardFiles(paths []string) (*cliprdr.FileOffer, error) {
	clip := loadHandler(c, &c.clipHandler)
	if clip == nil {
		return nil, ErrNotConnected
	}
	return clip.PrepareFiles(paths)
}

// PasteClipboardFiles sends Ctrl+V for an explicit paste after Share.
// Check ownership after waiting for the writer and send all four key
// events in one packet so a reconnect cannot split the shortcut.
func (c *Client) PasteClipboardFiles(offer *cliprdr.FileOffer) error {
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	start := time.Now()
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	clip := loadHandler(c, &c.clipHandler)
	if clip == nil || !clip.HasFileOffer(offer) {
		return errors.New("clipboard changed before the file paste")
	}
	const ctrl, v = 0x1D, 0x2F
	var err error
	if c.useFastPathInput() {
		var buf [4 * fastpath.ScancodeEventSize]byte
		events := fastpath.AppendScancodeEvent(buf[:0], ctrl, 0)
		events = fastpath.AppendScancodeEvent(events, v, 0)
		events = fastpath.AppendScancodeEvent(events, v, fastpath.InputKbdRelease)
		events = fastpath.AppendScancodeEvent(events, ctrl, fastpath.InputKbdRelease)
		err = c.writeFastInputLocked(4, events)
	} else {
		var buf [pdu.InputPDUHeaderSize + 4*pdu.ScancodeEventSize]byte
		payload := pdu.AppendInputPDUHeader(buf[:0], 4)
		payload = pdu.AppendScancodeEvent(payload, ctrl, 0)
		payload = pdu.AppendScancodeEvent(payload, v, 0)
		payload = pdu.AppendScancodeEvent(payload, v, pdu.KbdFlagsRelease)
		payload = pdu.AppendScancodeEvent(payload, ctrl, pdu.KbdFlagsRelease)
		err = c.writeDataLocked(pdu.PDUType2Input, payload)
	}
	if err == nil {
		c.stats.input.add(start)
	}
	return err
}

// WaitClipboardAck waits up to timeout for the server to acknowledge
// every pending CB_FORMAT_LIST sent before this call.
func (c *Client) WaitClipboardAck(timeout time.Duration) error {
	clip := loadHandler(c, &c.clipHandler)
	if clip == nil {
		return ErrNotConnected
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return clip.WaitFormatList(ctx)
}

// RequestClipboard sends a request to the server for its clipboard text.
// The result is delivered asynchronously via the OnClipboardText callback.
func (c *Client) RequestClipboard() error {
	clip := loadHandler(c, &c.clipHandler)
	if clip == nil {
		return ErrNotConnected
	}
	return clip.RequestRemoteText()
}

// RequestClipboardImage sends a request to the server for its clipboard
// image. The result is delivered asynchronously via the OnClipboardImage
// callback as PNG.
func (c *Client) RequestClipboardImage() error {
	clip := loadHandler(c, &c.clipHandler)
	if clip == nil {
		return ErrNotConnected
	}
	return clip.RequestRemoteImage()
}
