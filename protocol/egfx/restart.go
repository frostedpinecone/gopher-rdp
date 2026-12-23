package egfx

import (
	"context"
	"errors"
	"log/slog"
)

// ErrNoRestart reports that the server confirmed a version of the graphics
// protocol before 10.3, which cannot start over.
var ErrNoRestart = errors.New("the server's graphics version cannot start over")

// restart is a request to start over that is not finished.
type restart struct {
	pass   func(*H264Frame)
	create func() (H264Decoder, error)
	paused bool // H.264 was turned off to turn it on again after a frame
	last   bool // the offer with the wanted H.264 choice was sent
}

// wantsH264 reports whether H.264 has somewhere to go.
func (r *restart) wantsH264() bool { return r.pass != nil || r.create != nil }

// Restart prepares the pipeline for a new receiver of its pictures. H.264
// then goes to pass or, without it, to decoders from create. With neither,
// the client no longer offers H.264. If that changes the offer, the server
// starts over and sends the whole picture again (MS-RDPEGFX 3.2.5.18).
//
// A new receiver cannot join H.264 that a former one was passed. KRDP 6.8.4
// and FreeRDP 3.33.1's shadow server do not begin it anew for the same offer,
// so Restart first turns it off, which brings a whole picture in another
// codec, and then on again. If H.264 goes on without a key picture even
// then, as from the shadow server, it stays off.
//
// The surfaces stay until the server deletes or resets them. By the
// protocol it does so before it sends the picture, as KRDP does, but the
// shadow server goes on with the old ones. Restart can run while ProcessPDU
// does.
func (h *Handler) Restart(pass func(*H264Frame), create func() (H264Decoder, error)) error {
	r := &restart{pass: pass, create: create}
	h.offerMu.Lock()
	defer h.offerMu.Unlock()
	want := r.wantsH264()
	halfway := h.passed.Load() || h.passes != (pass != nil) // H.264, if it is on
	switch {
	case h.unanswered || h.negotiatedCapVersion == 0:
		h.restart = r // the next CapsConfirm goes on with it
		return nil
	case h.offered == want && (!want || !halfway):
		h.restart = nil
		return nil
	case h.negotiatedCapVersion < CapVersion103:
		return ErrNoRestart
	}
	h.restart = r
	return h.offerNext()
}

// offerNext sends the next offer of a restart, and gives the restart up if
// that fails. The caller holds offerMu.
func (h *Handler) offerNext() error {
	r := h.restart
	want := r.wantsH264()
	r.last = h.offered != want
	if err := h.sendOffer(want == r.last); err != nil {
		h.restart = nil
		return err
	}
	return nil
}

// continueRestart goes on with a restart after a CapsConfirm, which was
// the channel's first one or answered an earlier offer. The caller holds
// offerMu.
func (h *Handler) continueRestart(first bool) {
	r := h.restart
	switch {
	case r == nil:
	case r.last, h.offered == r.wantsH264() && (first || !h.offered):
		h.onH264Frame, h.newH264 = r.pass, r.create
		h.passes = r.pass != nil
		h.needsKey = h.passes && !first
		h.restart = nil
	case h.negotiatedCapVersion < CapVersion103:
		h.restart = nil
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "graphics not restarted", slog.Any("err", ErrNoRestart))
	case !h.offered && !first:
		r.paused = true
	default:
		h.logRestart(h.offerNext())
	}
}

// frameShown turns H.264 on again once a frame without it has brought the
// receiver up to date.
func (h *Handler) frameShown() {
	h.offerMu.Lock()
	defer h.offerMu.Unlock()
	if h.restart != nil && h.restart.paused {
		h.restart.paused = false
		h.logRestart(h.offerNext())
	}
}

// checkKey turns H.264 off if the first of it after a restart is not a key
// picture, without which the receiver cannot show any.
func (h *Handler) checkKey(frames []*H264Frame) {
	if !h.needsKey {
		return
	}
	h.needsKey = false
	for _, f := range frames {
		if hasKeyPicture(f.NALData) {
			return
		}
	}
	h.offerMu.Lock()
	defer h.offerMu.Unlock()
	if h.unanswered || h.restart != nil {
		return // another restart is on its way
	}
	h.log.LogAttrs(context.Background(), slog.LevelInfo, "H.264 turned off: the server goes on without a key picture")
	h.restart = &restart{}
	h.logRestart(h.offerNext())
}

// logRestart logs an offer that could not be sent.
func (h *Handler) logRestart(err error) {
	if err != nil {
		h.log.LogAttrs(context.Background(), slog.LevelError, "graphics not restarted", slog.Any("err", err))
	}
}

// hasKeyPicture looks for a NAL unit of an IDR picture (type 5) after a
// start code.
func hasKeyPicture(nal []byte) bool {
	for i := 3; i < len(nal); i++ {
		if nal[i-3] == 0 && nal[i-2] == 0 && nal[i-1] == 1 && nal[i]&0x1F == 5 {
			return true
		}
	}
	return false
}
