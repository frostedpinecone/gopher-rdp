package egfx

import (
	"encoding/binary"
	"errors"
	"image"
	"log/slog"
	"slices"
	"testing"
)

// offerLog is a Handler with a record of its offers: true for one that
// allows H.264.
type offerLog struct {
	*Handler
	t      *testing.T
	offers []bool
	fail   error // for the next offers
}

// newOfferLog returns a handler whose channel is open but has no offer yet.
func newOfferLog(t *testing.T) *offerLog {
	t.Helper()
	l := &offerLog{t: t}
	l.Handler = NewHandler(func(data []byte) error {
		if binary.LittleEndian.Uint16(data) != CmdCapsAdvertise {
			return nil
		}
		if l.fail != nil {
			return l.fail
		}
		// The first set is for version 10.7, whose flag turns H.264 off.
		l.offers = append(l.offers, binary.LittleEndian.Uint32(data[18:])&CapsFlagAVCDisabled == 0)
		return nil
	}, slog.New(slog.DiscardHandler))
	t.Cleanup(l.Close)
	return l
}

// open sends the first offer.
func (l *offerLog) open(h264 bool) {
	l.t.Helper()
	l.SetAVCEnabled(h264)
	if err := l.SendCapsAdvertise(); err != nil {
		l.t.Fatal(err)
	}
}

// confirm answers an offer with a version.
func (l *offerLog) confirm(version uint32) {
	l.handleCommand(CmdCapsConfirm, append(binary.LittleEndian.AppendUint32(nil, version), 4, 0, 0, 0, 0, 0, 0, 0))
}

// expect checks the offers since the last call.
func (l *offerLog) expect(when string, want ...bool) {
	l.t.Helper()
	if !slices.Equal(l.offers, want) {
		l.t.Errorf("%s: offers with H.264 %v, want %v", when, l.offers, want)
	}
	l.offers = nil
}

// video sends an H.264 picture on a new surface, a key picture or one that
// refers to an earlier one.
func (l *offerLog) video(key bool) {
	l.handleCreateSurface([]byte{1, 0, 16, 0, 16, 0, PixelFormatXRGB8888})
	l.handleMapSurfaceToOutput([]byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	unit := byte(0x61)
	if key {
		unit = 0x65
	}
	l.handleAVC(1, CodecAVC420, image.Rect(0, 0, 16, 16), []byte{0, 0, 0, 0, 0, 0, 1, unit, 0})
}

// frame sends a frame without H.264.
func (l *offerLog) frame() {
	l.handleStartFrame(make([]byte, 8))
	l.handleEndFrame(make([]byte, 4))
}

// TestRestartOffers checks which offers a new receiver of the picture
// leads to: none while it misses nothing, and one if the H.264 choice
// changes. If it stays the same, H.264 goes off until a frame has come.
func TestRestartOffers(t *testing.T) {
	pass := func(*H264Frame) {}
	decoder := func() (H264Decoder, error) { return nil, errors.ErrUnsupported }
	l := newOfferLog(t)
	l.open(false)
	l.confirm(CapVersion107)
	l.expect("open", false)

	l.restartWith(nil, nil)
	l.expect("no H.264 before or after")
	l.restartWith(pass, nil)
	l.expect("H.264 turned on", true)
	l.confirm(CapVersion107)
	l.restartWith(pass, nil)
	l.frame()
	l.expect("H.264 on, but none sent yet")

	l.video(true)
	l.restartWith(pass, nil)
	l.frame()
	l.expect("H.264 already sent", false)
	l.confirm(CapVersion107)
	l.expect("H.264 already sent, first answer")
	l.frame()
	l.frame()
	l.expect("H.264 already sent, frame without it", true)
	l.confirm(CapVersion107)
	l.restartWith(pass, nil)
	l.expect("H.264 begun anew, but none sent yet")
	l.video(true)
	l.video(false)
	l.expect("H.264 already sent, second answer")

	l.restartWith(nil, nil)
	l.expect("H.264 turned off", false)
	l.confirm(CapVersion107)
	l.frame()
	l.expect("H.264 turned off, answer")

	l.restartWith(nil, decoder)
	l.confirm(CapVersion107)
	l.restartWith(nil, decoder)
	l.expect("H.264 for the client's own decoders", true)
	l.restartWith(pass, nil)
	l.confirm(CapVersion107)
	l.frame()
	l.expect("from decoders to a receiver", false, true)
}

// TestRestartWithoutKey lets the server go on with H.264 that a new
// receiver cannot join, as FreeRDP's shadow server does. It must stay off
// then, unless another restart follows.
func TestRestartWithoutKey(t *testing.T) {
	pass := func(*H264Frame) {}
	for _, another := range []bool{false, true} {
		l := newOfferLog(t)
		l.open(false)
		l.confirm(CapVersion107)
		l.restartWith(pass, nil)
		l.confirm(CapVersion107)
		l.offers = nil
		if another {
			l.restartWith(nil, nil)
			l.expect("the other restart", false)
		}
		l.video(false)
		if another {
			l.expect("without a key picture during another restart")
			continue
		}
		l.expect("without a key picture", false)
		l.video(false)
		l.confirm(CapVersion107)
		l.frame()
		l.expect("after H.264 was turned off")
	}
}

// restartWith calls Restart, which must succeed.
func (l *offerLog) restartWith(pass func(*H264Frame), create func() (H264Decoder, error)) {
	l.t.Helper()
	if err := l.Restart(pass, create); err != nil {
		l.t.Fatal(err)
	}
}

// TestRestartBeforeConfirm asks for a restart before the server answered:
// the first offer, one that a server of an old version answers, and an
// earlier restart, which the later one replaces.
func TestRestartBeforeConfirm(t *testing.T) {
	var got string
	pass := func(name string) func(*H264Frame) { return func(*H264Frame) { got += name } }
	l := newOfferLog(t)
	l.open(true)
	l.restartWith(pass("a"), nil)
	l.expect("waiting", true)
	l.confirm(CapVersion107)
	l.expect("the first offer allowed H.264 already")
	l.video(false) // no key picture is needed: nothing came before

	l.restartWith(pass("b"), nil)
	l.restartWith(pass("c"), nil)
	l.expect("two restarts", false)
	l.video(true) // from before the server's answer
	l.confirm(CapVersion107)
	l.frame()
	l.confirm(CapVersion107)
	l.expect("two restarts, answers", true)
	l.video(true)
	if got != "aac" {
		t.Errorf("H.264 went to %q, want \"aac\"", got)
	}

	l.restartWith(pass("d"), nil) // turns H.264 off first
	l.restartWith(nil, nil)
	l.confirm(CapVersion107)
	l.frame()
	l.expect("a receiver without H.264 after one with it", false)
	l.restartWith(pass("e"), nil)
	l.confirm(CapVersion107)
	l.video(true)
	l.restartWith(pass("f"), nil)
	l.confirm(CapVersion107)
	l.restartWith(nil, nil) // before the frame that would turn it on again
	l.frame()
	l.expect("a receiver without H.264 while it is off", true, false)

	old := newOfferLog(t)
	old.open(false)
	old.restartWith(pass("d"), nil)
	old.confirm(CapVersion102)
	old.expect("version 10.2", false)
	if err := old.Restart(pass("d"), nil); !errors.Is(err, ErrNoRestart) {
		t.Errorf("restart with version 10.2: %v", err)
	}
	old.confirm(CapVersion102)
	old.expect("version 10.2 after a refused restart")

	broken := newOfferLog(t)
	broken.open(false)
	broken.confirm(CapVersion107)
	broken.fail = errors.New("closed")
	if err := broken.Restart(pass("e"), nil); !errors.Is(err, broken.fail) {
		t.Errorf("restart on a closed channel: %v", err)
	}
	broken.fail, broken.offers = nil, nil
	broken.restartWith(pass("e"), nil)
	broken.expect("after a failed offer", true)
}

// TestRestartKeepsSurfaces draws on a surface from before a restart, as
// FreeRDP's shadow server does, and then resets the graphics, as KRDP does.
func TestRestartKeepsSurfaces(t *testing.T) {
	l := newOfferLog(t)
	drawn, closed := 0, 0
	l.OnStridedBitmap(func(uint16, int, int, int, int, []byte, int) { drawn++ })
	l.SetH264Decoder(func() (H264Decoder, error) { return &countingDecoder{closed: &closed}, nil })
	l.open(true)
	l.confirm(CapVersion107)
	l.video(true)
	l.restartWith(nil, nil)
	l.confirm(CapVersion107)
	l.handleSolidFill([]byte{1, 0, 1, 2, 3, 0, 1, 0, 0, 0, 0, 0, 1, 0, 1, 0})
	if drawn != 1 || closed != 0 {
		t.Errorf("on the old surface: %d updates drawn, want 1; %d decoders closed", drawn, closed)
	}
	l.handleResetGraphics([]byte{16, 0, 0, 0, 16, 0, 0, 0, 0, 0, 0, 0})
	if len(l.surfaces) != 0 || closed != 1 {
		t.Errorf("after the reset: %d surfaces, %d decoders closed", len(l.surfaces), closed)
	}
}

// countingDecoder counts its Close calls and decodes nothing.
type countingDecoder struct{ closed *int }

// Decode reports that there is no picture yet.
func (*countingDecoder) Decode([]byte) (*H264Picture, error) { return nil, ErrNoPicture }

// Close counts the call.
func (d *countingDecoder) Close() { *d.closed++ }
