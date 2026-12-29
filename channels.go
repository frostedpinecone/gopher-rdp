package rdp

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/audin"
	"github.com/frostedpinecone/gopher-rdp/protocol/clearcodec"
	"github.com/frostedpinecone/gopher-rdp/protocol/cliprdr"
	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
	"github.com/frostedpinecone/gopher-rdp/protocol/dvc"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
	"github.com/frostedpinecone/gopher-rdp/protocol/mcs"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpdr"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpecam"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpsnd"
	"github.com/frostedpinecone/gopher-rdp/protocol/urbdrc"
	"github.com/frostedpinecone/gopher-rdp/util"
)

// Dynamic channels of MS-RDPEVOR (Video Optimized Remoting), which the
// client refuses.
const (
	videoControlChannel = "Microsoft::Windows::RDS::Video::Control::v08.01"
	videoDataChannel    = "Microsoft::Windows::RDS::Video::Data::v08.01"
)

// staticChannels lists the static virtual channels to request, in the
// order the server assigns their IDs.
func (c *Client) staticChannels() []mcs.ChannelDef {
	channels := []mcs.ChannelDef{
		{Name: "rdpdr", Options: mcs.ChannelOptionInitialized | mcs.ChannelOptionEncryptRDP},
	}
	// The rdpsnd static channel must be advertised for device redirection
	// (rdpdr) to work: Windows 10 / Server 2016-2022 only initialize the
	// rdpdr device redirector when rdpsnd is also present, and otherwise
	// never send the RDPDR Server Announce. Windows 11 dropped this
	// requirement. We do not drive audio over this channel (audio uses the
	// AUDIO_PLAYBACK_DVC dynamic channel); it is advertised solely to
	// satisfy that gate, so only when some device redirection is actually
	// configured. Options match the MS reference client.
	if c.redirectsDevices() {
		channels = append(channels, mcs.ChannelDef{Name: "rdpsnd", Options: mcs.ChannelOptionInitialized | mcs.ChannelOptionEncryptRDP})
	}
	if c.opts.Clipboard {
		channels = append(channels, mcs.ChannelDef{Name: "cliprdr", Options: mcs.ChannelOptionInitialized | mcs.ChannelOptionEncryptRDP | mcs.ChannelOptionCompressRDP | mcs.ChannelOptionShowProtocol})
	}
	// drdynvc must be the last static channel (matches MS reference client
	// ordering). Audio channels are DVC-only (AUDIO_PLAYBACK_DVC,
	// AUDIO_INPUT).
	return append(channels, mcs.ChannelDef{Name: "drdynvc", Options: mcs.ChannelOptionInitialized | mcs.ChannelOptionCompress})
}

// redirectsDevices reports whether any drive, port, printer or smart
// card is redirected over rdpdr.
func (c *Client) redirectsDevices() bool {
	return len(c.opts.Drives) > 0 || len(c.opts.Serials) > 0 || len(c.opts.Parallels) > 0 ||
		len(c.opts.Printers) > 0 || c.opts.Smartcard != nil
}

// mapChannels records the server's data and the IDs it assigned to the
// requested static channels, in the order they were requested.
func (c *Client) mapChannels(core *mcs.ServerCoreData, sec *mcs.ServerSecurityData, network *mcs.ServerNetworkData, channels []mcs.ChannelDef) {
	c.serverCore = core
	c.serverSec = sec
	c.channelIDs = network.ChannelIDs
	names := make(map[uint16]string, len(c.channelIDs))
	options := make(map[uint16]uint32, len(c.channelIDs))
	c.vcReassembly = make(map[uint16]channelMessage)
	for i, id := range c.channelIDs {
		if i < len(channels) {
			names[id] = channels[i].Name
			options[id] = channels[i].Options
			c.logMcs.LogAttrs(context.Background(), slog.LevelDebug, "channel mapped", slog.String("name", channels[i].Name), slog.Int("id", int(id)), util.Hex8("opts", channels[i].Options))
		}
	}
	// A device of the previous connection may still be answering; see
	// sendDeviceData, which reads these under writeMu.
	c.writeMu.Lock()
	c.ioChannelID = network.IOChannelID
	c.channelMap, c.channelOpts = names, options
	c.writeMu.Unlock()
}

// setupChannels creates the handlers for the static channels and for
// the dynamic channels the server opens later over drdynvc.
func (c *Client) setupChannels() {
	c.dvc = dvc.NewHandler(func(data []byte) error {
		return c.sendChannelData("drdynvc", data)
	}, c.opts.Logger.With("component", "DVC"), vcChunkSize)
	c.dvc.OnChannel(c.openDynamicChannel)
	c.registerChannelHandler("drdynvc", func(_ uint16, data []byte) {
		if len(data) < 1 {
			c.log.LogAttrs(context.Background(), slog.LevelWarn, "drdynvc empty PDU")
			return
		}
		c.log.LogAttrs(context.Background(), slog.LevelDebug, "drdynvc static channel data", slog.Int("len", len(data)), util.Hex2("hdr", data[0]), util.Hex2("cmd", (data[0]>>4)&0x0F))
		c.countDynamic(c.dvc.ProcessPDU(data))
	})
	if c.opts.Clipboard {
		c.setupClipboard()
	}
	// The rdpsnd handler is created when AUDIO_PLAYBACK_DVC opens.
	if c.opts.AudioIn != nil {
		c.setupAudioInput()
	}
	if c.opts.Camera {
		storeHandler(c, &c.rdpecamHandler, rdpecam.NewHandler(c.opts.Logger.With("component", "RDPECAM"), "gopher-rdp Camera"))
	}
	if c.redirectsDevices() {
		c.setupDeviceRedirection()
	}
	if len(c.opts.USBDevices) > 0 {
		c.setupUSB()
	}
}

// openDynamicChannel attaches the matching handler to a dynamic channel
// the server creates, then reports the channel to OnDynChannel. Video
// Optimized Remoting channels are refused and not reported: if the
// client accepts them but does not answer, the server pauses EGFX frame
// delivery for 5-7 seconds waiting for a codec response.
func (c *Client) openDynamicChannel(name string, ch *dvc.DynChannel) {
	switch {
	case name == videoControlChannel || name == videoDataChannel:
		ch.Reject()
		return
	case name == "ECHO":
		// Echo received data back to the server (round-trip keepalive).
		echoID := ch.ID
		ch.SetHandler(func(data []byte) {
			_ = c.dvc.SendData(echoID, data)
		})
	case name == disp.ChannelName:
		c.openDisplayChannel(ch)
	case name == egfx.ChannelName:
		c.openGraphicsChannel(ch)
	case name == "AUDIO_PLAYBACK_DVC":
		c.openAudioPlayback(ch)
	case name == "AUDIO_INPUT" && c.audinHandler != nil:
		c.openAudioInput(ch)
	case name == rdpecam.EnumChannelName && c.rdpecamHandler != nil:
		c.openCameraEnumerator(ch)
	case c.rdpecamHandler != nil && name == c.rdpecamHandler.DeviceID():
		c.openCameraDevice(ch)
	case name == urbdrc.ChannelName && c.urbdrcHandler != nil:
		c.openUSBChannel(ch)
	}
	if fn := loadCallback(c, &c.onDynChannel); fn != nil {
		fn(name, ch)
	}
}

// openDisplayChannel handles MS-RDPEDISP. A resize queued before the
// server's capabilities arrive is sent once they do. The handler sends
// only on this channel, and closing the channel retires it, so a resize
// after the close cannot reach a later channel that reuses the ID.
func (c *Client) openDisplayChannel(ch *dvc.DynChannel) {
	mgr := c.dvc
	control := disp.NewHandler(func(data []byte) error {
		return mgr.SendOn(ch, data)
	}, c.opts.Logger.With("component", "DISP"))
	ch.SetHandler(control.ProcessPDU)
	control.OnReady(func() { c.flushPendingResize(control) })
	ch.OnClose(func() {
		c.closeMu.Lock()
		c.handlerMu.Lock()
		if c.dispHandler == control {
			c.dispHandler = nil
			c.resizeAfterGrace()
		}
		c.handlerMu.Unlock()
		c.closeMu.Unlock()
	})
	c.closeMu.Lock()
	storeHandler(c, &c.dispHandler, control)
	c.stopResizeTimer()
	c.closeMu.Unlock()
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "display control channel opened", slog.Int("id", int(ch.ID)))
}

// flushPendingResize sends the layout or single size that Resize or
// ResizeMulti last queued while the display channel was not ready. It
// holds resizeMu while sending, so a resize requested meanwhile goes out
// after it.
func (c *Client) flushPendingResize(control *disp.Handler) {
	c.resizeMu.Lock()
	c.closeMu.Lock()
	if loadHandler(c, &c.dispHandler) != control {
		c.closeMu.Unlock()
		c.resizeMu.Unlock()
		return
	}
	req := c.takePendingResize()
	c.closeMu.Unlock()
	if !req.pending() {
		c.resizeMu.Unlock()
		return
	}
	c.log.LogAttrs(context.Background(), slog.LevelDebug, "flushing queued resize",
		slog.Int("width", int(req.width)), slog.Int("height", int(req.height)), slog.Int("monitors", len(req.monitors)))
	err := c.sendResize(control, req)
	if err == nil {
		c.closeMu.Lock()
		c.saveResize(req)
		c.closeMu.Unlock()
	}
	c.resizeMu.Unlock()
	if err != nil {
		if fn := loadCallback(c, &c.onResizeError); fn != nil {
			fn(err)
		}
	}
}

// openGraphicsChannel prepares the callbacks before the application
// sees the channel. A refusal or a failed Create Response must leave
// the current display and its acknowledgement worker running.
func (c *Client) openGraphicsChannel(ch *dvc.DynChannel) {
	var gfx *egfx.Handler
	ch.OnOpen(func() {
		gfx = c.startGraphics(ch)
		if err := gfx.SendCapsAdvertise(); err != nil {
			c.log.LogAttrs(context.Background(), slog.LevelError, "failed to send EGFX caps advertise", slog.Any("err", err))
		}
	})
	ch.SetHandler(func(data []byte) {
		if gfx == nil {
			return
		}
		c.log.LogAttrs(context.Background(), slog.LevelDebug, "RDPGFX DVC data received", slog.Int("len", len(data)))
		c.drawMu.Lock()
		defer c.drawMu.Unlock()
		c.stats.clock = &c.stats.pipeline
		gfx.ProcessPDU(data)
		c.stats.clock = nil
	})
	ch.OnClose(func() {
		if gfx == nil {
			return
		}
		gfx.Close()
		c.handlerMu.Lock()
		if c.egfxHandler == gfx {
			c.egfxHandler = nil
		}
		c.handlerMu.Unlock()
	})
}

// startGraphics installs the accepted graphics channel and retires its
// predecessor before advertising the new channel's capabilities.
func (c *Client) startGraphics(ch *dvc.DynChannel) *egfx.Handler {
	gfx := egfx.NewHandler(func(data []byte) error {
		return c.dvc.SendData(ch.ID, data)
	}, c.opts.Logger.With("component", "EGFX"))
	gfx.OnAckError(func(err error) {
		// Interrupt the reader even if the server is waiting for this
		// acknowledgement. The reader owns disconnect and reconnect.
		// Calling handleDisconnect here would join this very worker.
		c.closeMu.Lock()
		conn := c.conn
		if conn == nil || c.closed || c.ackErr != nil || loadHandler(c, &c.egfxHandler) != gfx {
			c.closeMu.Unlock()
			return
		}
		c.ackErr = fmt.Errorf("sending graphics frame acknowledgement: %w", err)
		c.closeMu.Unlock()
		c.logCloseError(conn.Close())
	})
	gfx.SetClearCodecDecoder(clearcodec.New(c.opts.Logger.With("component", "CLEARCODEC")))
	c.connectGraphicsOutput(gfx)
	c.handlerMu.Lock()
	old := c.egfxHandler
	c.egfxHandler = gfx
	c.handlerMu.Unlock()
	if old != nil {
		old.Close() // a second graphics channel replaces the first
	}
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "RDPGFX channel opened", slog.Int("id", int(ch.ID)))
	return gfx
}

// h264Output says where the graphics pipeline's H.264 goes: to the
// OnH264Frame callback of the moment, or to decoders. With neither, the
// client offers none.
func (c *Client) h264Output() (pass func(*egfx.H264Frame), create func() (egfx.H264Decoder, error)) {
	switch {
	case c.opts.NoAVC:
		return nil, nil
	case loadCallback(c, &c.onH264Frame) != nil:
		return func(f *egfx.H264Frame) {
			c.stats.drew = true
			if fn := loadCallback(c, &c.onH264Frame); fn != nil {
				fn(f)
			}
		}, nil
	default:
		return nil, c.opts.NewH264Decoder
	}
}

// CanOfferH264 reports whether the options let the client take H.264, if an
// OnH264Frame callback or a decoder is set.
func (c *Client) CanOfferH264() bool { return c.opts.GFX && !c.opts.NoAVC }

// RestartGraphics prepares the graphics pipeline for a new receiver of the
// session's picture, such as a viewer that attaches to a running session.
// Call it after changing the OnH264Frame callback. If that changes whether
// the client takes H.264, or an earlier callback was given some, the server
// sends the whole picture again, and H.264 begins with a key picture.
// Otherwise nothing happens: the framebuffer then holds the picture. It
// returns [egfx.ErrNoRestart] if the server's version cannot start over.
func (c *Client) RestartGraphics() error {
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	gfx := loadHandler(c, &c.egfxHandler)
	if gfx == nil {
		return nil // a channel that opens later takes the callback of then
	}
	return gfx.Restart(c.h264Output())
}

// connectGraphicsOutput routes the graphics pipeline's frames, bitmaps,
// paint brackets and resets to the framebuffer and the callbacks.
func (c *Client) connectGraphicsOutput(gfx *egfx.Handler) {
	pass, create := c.h264Output()
	gfx.SetAVCEnabled(pass != nil || create != nil)
	gfx.OnH264Frame(pass)
	gfx.SetH264Decoder(create)
	gfx.OnStridedBitmap(func(_ uint16, x, y, w, h int, data []byte, stride int) {
		c.stats.drew = true
		if c.framebuf != nil {
			c.framebufMu.Lock()
			c.framebuf.WriteRectStridedTopDown(x, y, w, h, data, stride)
			c.framebufMu.Unlock()
		}
		if fn := loadCallback(c, &c.onStridedBitmap); fn != nil {
			fn(x, y, w, h, data, stride)
		}
	})
	if loadCallback(c, &c.onBitmap) != nil && loadCallback(c, &c.onStridedBitmap) == nil {
		gfx.OnBitmap(func(_ uint16, x, y, w, h int, data []byte) {
			c.egfxBitmapUpdate = BitmapUpdate{
				X: x, Y: y, Width: w, Height: h,
				BitsPerPixel: 32, TopDown: true, Data: data,
			}
			if fn := loadCallback(c, &c.onBitmap); fn != nil {
				fn(&c.egfxBitmapUpdate)
			}
		})
	}
	gfx.OnBeginPaint(c.beginPaint)
	gfx.OnEndPaint(c.endPaint)
	gfx.OnResetGraphics(func(w, h int) {
		c.log.LogAttrs(context.Background(), slog.LevelDebug, "EGFX ResetGraphics callback", slog.Int("width", w), slog.Int("height", h), slog.Bool("hasFramebuf", c.framebuf != nil))
		c.opts.Width, c.opts.Height = clampUint16(w), clampUint16(h)
		c.framebufMu.Lock()
		if c.framebuf != nil {
			c.framebuf.Resize(w, h)
		}
		c.framebufMu.Unlock()
		if fn := loadCallback(c, &c.onResize); fn != nil {
			fn(w, h)
		}
	})
}

// openAudioPlayback handles audio output (MS-RDPEA). Without an audio
// output configuration the channel is refused.
func (c *Client) openAudioPlayback(ch *dvc.DynChannel) {
	if c.opts.AudioOut == nil {
		ch.Reject()
		c.log.LogAttrs(context.Background(), slog.LevelInfo, "audio playback DVC rejected (no audio-out)")
		return
	}
	if c.rdpsndHandler != nil {
		return
	}
	playbackID := ch.ID
	c.rdpsndHandler = rdpsnd.NewHandler(func(data []byte) error {
		if c.dvc == nil {
			return nil
		}
		return c.dvc.SendData(playbackID, data)
	}, c.opts.Logger.With("component", "RDPSND"))
	c.rdpsndHandler.SetFormatFilter(rdpsnd.FormatFilter{
		Stereo:  c.opts.AudioOut.Stereo,
		MinRate: c.opts.AudioOut.MinRate,
		PCMOnly: c.opts.AudioOut.PCMOnly,
	})
	c.rdpsndHandler.OnWaveData(func(s *rdpsnd.AudioSample) {
		if fn := loadCallback(c, &c.onAudioData); fn != nil {
			fn(s)
		}
	})
	c.rdpsndHandler.OnClose(func() {
		if fn := loadCallback(c, &c.onAudioClose); fn != nil {
			fn()
		}
	})
	ch.SetHandler(func(data []byte) {
		if c.rdpsndHandler == nil {
			return
		}
		c.rdpsndHandler.ProcessPDU(data)
	})
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "audio playback DVC opened", slog.Int("id", int(playbackID)))
}

// openAudioInput connects the microphone handler (MS-RDPEAI) to its
// channel.
func (c *Client) openAudioInput(ch *dvc.DynChannel) {
	audinID := ch.ID
	c.audinHandler.SetSendFn(func(data []byte) error {
		if c.dvc == nil {
			return nil
		}
		return c.dvc.SendData(audinID, data)
	})
	ch.SetHandler(func(data []byte) {
		if c.audinHandler == nil {
			return
		}
		c.audinHandler.ProcessPDU(data)
	})
	ch.OnClose(func() {
		if c.audinHandler == nil {
			return
		}
		c.audinHandler.Stop()
	})
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "audio input DVC opened", slog.Int("id", int(audinID)))
}

// openCameraEnumerator connects the webcam enumeration channel
// (MS-RDPECAM).
func (c *Client) openCameraEnumerator(ch *dvc.DynChannel) {
	enumID := ch.ID
	c.rdpecamHandler.SetEnumSendFn(func(data []byte) error {
		if c.dvc == nil {
			return nil
		}
		return c.dvc.SendData(enumID, data)
	})
	ch.SetHandler(func(data []byte) {
		if c.rdpecamHandler == nil {
			return
		}
		c.rdpecamHandler.ProcessEnumPDU(data)
	})
	ch.OnOpen(func() {
		if c.rdpecamHandler == nil {
			return
		}
		c.rdpecamHandler.EnumChannelOpened()
	})
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "RDPECAM enum DVC opened", slog.Int("id", int(enumID)))
}

// openCameraDevice connects the channel of the redirected webcam
// (MS-RDPECAM).
func (c *Client) openCameraDevice(ch *dvc.DynChannel) {
	devID := ch.ID
	mgr := c.dvc
	c.rdpecamHandler.SetDevSendFn(devID, func(data []byte) error {
		return mgr.SendOn(ch, data)
	})
	ch.SetHandler(func(data []byte) {
		if c.rdpecamHandler == nil {
			return
		}
		c.rdpecamHandler.ProcessDevPDU(devID, data)
	})
	ch.OnOpen(func() {
		if c.rdpecamHandler == nil {
			return
		}
		c.rdpecamHandler.DevChannelOpened(devID)
	})
	ch.OnClose(func() {
		if c.rdpecamHandler == nil {
			return
		}
		c.rdpecamHandler.DevChannelClosed(devID)
	})
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "RDPECAM device DVC opened", slog.Int("id", int(devID)))
}

// openUSBChannel connects a USB redirection channel (MS-RDPEUSB).
func (c *Client) openUSBChannel(ch *dvc.DynChannel) {
	chID := ch.ID
	ch.SetHandler(func(data []byte) {
		if c.urbdrcHandler == nil {
			return
		}
		c.urbdrcHandler.ProcessPDU(chID, data)
	})
	ch.OnOpen(func() {
		if c.urbdrcHandler == nil {
			return
		}
		c.urbdrcHandler.OnChannelOpen(chID)
	})
	ch.OnClose(func() {
		if c.urbdrcHandler == nil {
			return
		}
		c.urbdrcHandler.OnChannelClose(chID)
	})
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "URBDRC channel opened", slog.Int("id", int(chID)))
}

// setupClipboard creates the cliprdr handler on its static channel, with
// the sharing setting and local clipboard of the previous connection.
func (c *Client) setupClipboard() {
	var clip *cliprdr.Handler
	clip = cliprdr.NewHandler(func(data []byte) error {
		// A file read may finish after a reconnect has replaced us.
		return c.sendChannelMessage("cliprdr", data, func() bool {
			return loadHandler(c, &c.clipHandler) == clip
		})
	}, c.log.With("component", "CLIPRDR"))
	if c.opts.ClipboardFiles {
		clip.EnableFileStreaming()
	}
	clip.Restore(c.clipState)
	storeHandler(c, &c.clipHandler, clip)
	c.clipHandler.OnRemoteCopy(c.reportRemoteCopy)
	c.clipHandler.OnTextData(func(text string) {
		if fn := loadCallback(c, &c.onClipboardText); fn != nil {
			fn(text)
		}
	})
	c.clipHandler.OnImageData(func(pngData []byte) {
		if fn := loadCallback(c, &c.onClipboardImage); fn != nil {
			fn(pngData)
		}
	})
	c.registerChannelHandler("cliprdr", func(_ uint16, data []byte) {
		if c.clipHandler == nil {
			return
		}
		c.clipHandler.ProcessPDU(data)
	})
}

// setupAudioInput creates the microphone handler. Its send function is
// replaced when AUDIO_INPUT opens; until real samples flow, silence
// keeps the channel alive.
func (c *Client) setupAudioInput() {
	storeHandler(c, &c.audinHandler, audin.NewHandler(func([]byte) error {
		return nil // replaced by DVC send in openAudioInput
	}, c.opts.Logger.With("component", "AUDIN")))
	c.audinHandler.SetFormatFilter(audin.FormatFilter{
		Stereo:  c.opts.AudioIn.Stereo,
		MinRate: c.opts.AudioIn.MinRate,
		PCMOnly: c.opts.AudioIn.PCMOnly,
	})
	c.audinHandler.OnOpen(func(f audin.AudioFormat) {
		c.startSilenceFill(f)
		if fn := loadCallback(c, &c.onAudioInputOpen); fn != nil {
			fn(f)
		}
	})
	c.audinHandler.OnClose(func() {
		c.silenceMu.Lock()
		c.stopSilenceFillLocked()
		c.silenceMu.Unlock()
		if fn := loadCallback(c, &c.onAudioInputClose); fn != nil {
			fn()
		}
	})
}

// startSilenceFill sends 10 ms of silence every 10 ms to keep
// AUDIO_INPUT alive while no real microphone data flows, for example
// while a browser permission prompt is pending.
func (c *Client) startSilenceFill(f audin.AudioFormat) {
	c.silenceMu.Lock()
	c.stopSilenceFillLocked()
	stop := make(chan struct{})
	c.silenceStop = stop
	c.silenceMu.Unlock()

	bytesPerFrame := int(f.Channels) * int(f.BitsPerSample) / 8
	framesPerTick := int(f.SamplesPerSec) / 100 // 10ms
	silent := make([]byte, framesPerTick*bytesPerFrame)
	handler := c.audinHandler
	c.closeMu.Lock()
	done := c.done
	c.closeMu.Unlock()
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := handler.SendAudioData(silent); err != nil {
					return
				}
			case <-stop:
				return
			case <-done:
				return
			}
		}
	}()
}

// setupDeviceRedirection creates the rdpdr handler on its static channel
// and announces the redirected drives, ports, printers and smart card.
func (c *Client) setupDeviceRedirection() {
	computerName := c.opts.Username
	if computerName == "" {
		computerName = "RDPCLIENT"
	}
	rdpdrLog := c.opts.Logger.With("component", "RDPDR")
	var devices *rdpdr.Handler
	devices = rdpdr.NewHandler(func(data []byte) error {
		return c.sendDeviceData(devices, data)
	}, rdpdrLog, computerName)
	storeHandler(c, &c.rdpdrHandler, devices)
	c.addRedirectedDevices(rdpdrLog)
	c.registerChannelHandler("rdpdr", func(_ uint16, data []byte) {
		if c.rdpdrHandler == nil {
			return
		}
		c.rdpdrHandler.ProcessPDU(data)
	})
}

// sendDeviceData sends a device redirection message for the handler that
// wrote it. A device can answer from a goroutine of its own long after
// the request, such as a drive after a read from a network mount. When a
// reconnect has replaced the handler by then, the message is refused:
// the new session numbers its requests anew, and its server would take
// an old answer for one of its own. writeMu, which the check runs under,
// orders it before the next connection maps its channels.
func (c *Client) sendDeviceData(from *rdpdr.Handler, data []byte) error {
	return c.sendChannelMessage("rdpdr", data, func() bool {
		return loadHandler(c, &c.rdpdrHandler) == from
	})
}

// addRedirectedDevices registers each configured device with the rdpdr
// handler, numbering them from 1.
func (c *Client) addRedirectedDevices(rdpdrLog *slog.Logger) {
	nextID := uint32(1)
	for _, d := range c.opts.Drives {
		c.rdpdrHandler.AddDriveUntil(nextID, d.Name, d.LocalPath, d.ReadOnly, c.Done())
		rdpdrLog.LogAttrs(context.Background(), slog.LevelInfo, "drive registered",
			slog.String("name", d.Name), slog.String("path", d.LocalPath), slog.Bool("readOnly", d.ReadOnly))
		nextID++
	}
	for _, s := range c.opts.Serials {
		c.rdpdrHandler.AddSerial(nextID, s.Name, s.Path)
		rdpdrLog.LogAttrs(context.Background(), slog.LevelInfo, "serial registered",
			slog.String("name", s.Name), slog.String("path", s.Path))
		nextID++
	}
	for _, p := range c.opts.Parallels {
		c.rdpdrHandler.AddParallel(nextID, p.Name, p.Path)
		rdpdrLog.LogAttrs(context.Background(), slog.LevelInfo, "parallel registered",
			slog.String("name", p.Name), slog.String("path", p.Path))
		nextID++
	}
	for _, pr := range c.opts.Printers {
		c.rdpdrHandler.AddPrinter(nextID, pr.Name, pr.DriverName, pr.OutputDir, pr.IPPURL, pr.IsDefault)
		rdpdrLog.LogAttrs(context.Background(), slog.LevelInfo, "printer registered",
			slog.String("name", pr.Name), slog.String("outputDir", pr.OutputDir),
			slog.String("ippURL", pr.IPPURL))
		nextID++
	}
	if c.opts.Smartcard == nil {
		return
	}
	backend, err := rdpdr.NewNativeScardBackend(c.opts.Smartcard.SocketPath)
	if err != nil {
		rdpdrLog.LogAttrs(context.Background(), slog.LevelError, "smartcard backend failed",
			slog.Any("err", err))
		return
	}
	c.rdpdrHandler.AddSmartcard(nextID, backend)
	rdpdrLog.LogAttrs(context.Background(), slog.LevelInfo, "smartcard registered",
		slog.String("socket", c.opts.Smartcard.SocketPath))
}

// setupUSB creates the USB redirection handler (MS-RDPEUSB), opens the
// devices selected by ID or address, and watches for the rest.
func (c *Client) setupUSB() {
	urbdrcLog := c.opts.Logger.With("component", "URBDRC")
	storeHandler(c, &c.urbdrcHandler, urbdrc.NewHandler(func(channelID uint32, data []byte) error {
		if c.dvc == nil {
			return fmt.Errorf("DVC handler closed")
		}
		return c.dvc.SendData(channelID, data)
	}, urbdrcLog))
	c.urbdrcHandler.SetDVCClose(func(channelID uint32) {
		if c.dvc == nil {
			return
		}
		if err := c.dvc.CloseChannel(channelID); err != nil {
			urbdrcLog.LogAttrs(context.Background(), slog.LevelWarn, "USB channel close failed",
				slog.Int("id", int(channelID)), slog.Any("err", err))
		}
	})
	hotplugFilters := make([]urbdrc.USBDeviceFilter, 0, len(c.opts.USBDevices))
	for _, u := range c.opts.USBDevices {
		hotplugFilters = append(hotplugFilters, c.openUSBDevices(u, urbdrcLog)...)
	}
	if len(hotplugFilters) > 0 {
		c.urbdrcHandler.SetHotplugFilters(hotplugFilters)
		c.urbdrcHandler.SetContext(context.Background())
	}
}

// openUSBDevices opens and registers the devices one USB option selects
// and returns the filters the hotplug monitor should watch for it. Both
// open paths claim the device interfaces.
func (c *Client) openUSBDevices(u USBRedirect, urbdrcLog *slog.Logger) []urbdrc.USBDeviceFilter {
	var devs []urbdrc.USBDevice
	var filters []urbdrc.USBDeviceFilter
	var err error
	switch {
	case u.VID != 0 || u.PID != 0:
		devs, err = urbdrc.OpenUSBDevicesByVIDPID(u.VID, u.PID)
		filters = append(filters, urbdrc.USBDeviceFilter{VID: u.VID, PID: u.PID})
	case u.BusNum != 0 || u.DevAddr != 0:
		var dev urbdrc.USBDevice
		dev, err = urbdrc.OpenUSBDeviceByAddr(u.BusNum, u.DevAddr)
		if err == nil {
			devs = []urbdrc.USBDevice{dev}
		}
	default:
		// Auto mode: don't open devices now — the kernel driver detach for
		// mass storage can block if the device is in use. The hotplug
		// monitor will discover and open devices after the control
		// channel is established.
		return []urbdrc.USBDeviceFilter{{VID: 0, PID: 0}}
	}
	if err != nil {
		urbdrcLog.LogAttrs(context.Background(), slog.LevelError, "failed to open USB device",
			slog.Any("err", err))
		return filters
	}
	for _, dev := range devs {
		c.urbdrcHandler.AddDevice(dev)
		desc := dev.Descriptor()
		urbdrcLog.LogAttrs(context.Background(), slog.LevelInfo, "USB device registered",
			slog.String("path", dev.Path()),
			slog.String("vid", fmt.Sprintf("%04x", desc.IDVendor)),
			slog.String("pid", fmt.Sprintf("%04x", desc.IDProduct)))
	}
	return filters
}
