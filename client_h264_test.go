package rdp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// blueH264 decodes everything to a blue picture of 4×4 pixels.
type blueH264 struct{}

// Decode returns the picture.
func (blueH264) Decode([]byte) (*egfx.H264Picture, error) {
	return &egfx.H264Picture{Width: 4, Height: 4, YStride: 4, UVStride: 2,
		Y: bytes.Repeat([]byte{17}, 16), U: bytes.Repeat([]byte{255}, 4), V: bytes.Repeat([]byte{116}, 4)}, nil
}

// Close does nothing.
func (blueH264) Close() {}

// graphicsPDU wraps a graphics pipeline command for channel 7.
func graphicsPDU(cmd uint16, body []byte) []byte {
	b := binary.LittleEndian.AppendUint16([]byte{0x30, 7, 0xe0, 4}, cmd)
	b = append(b, 0, 0)
	return append(binary.LittleEndian.AppendUint32(b, uint32(8+len(body))), body...)
}

// TestH264Offer opens the graphics channel with each way to take H.264.
// The client offers it only when something takes it and NoAVC is off,
// here in the flags of version 8.1. A decoder's picture reaches the
// framebuffer unless a pass-through callback comes first.
func TestH264Offer(t *testing.T) {
	decoder := func() (egfx.H264Decoder, error) { return blueH264{}, nil }
	for _, tt := range []struct {
		name                       string
		decoder, callback, noAVC   bool
		offered, decoded, passedOn bool
	}{
		{name: "nothing"},
		{name: "decoder", decoder: true, offered: true, decoded: true},
		{name: "callback", callback: true, offered: true, passedOn: true},
		{name: "both", decoder: true, callback: true, offered: true, passedOn: true},
		{name: "decoder with NoAVC", decoder: true, noAVC: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newDynamicSession(t, func(o *Options) {
				o.NoAVC = tt.noAVC
				if tt.decoder {
					o.NewH264Decoder = decoder
				}
			})
			defer s.c.closeHandlers()
			passed := 0
			if tt.callback {
				s.c.OnH264Frame(func(*egfx.H264Frame) { passed++ })
			}
			before := len(s.conn.packets)
			s.create(7, "Microsoft::Windows::RDS::Graphics")
			sent := slices.Concat(s.conn.packets[before:]...)
			offer := binary.LittleEndian.AppendUint32(nil, egfx.CapVersion81)
			offer = append(offer, 4, 0, 0, 0)
			i := bytes.Index(sent, offer)
			if i < 0 {
				t.Fatalf("no version 8.1 offer in % x", sent)
			}
			flags := binary.LittleEndian.Uint32(sent[i+len(offer):])
			if got := flags&egfx.FlagAVC420Enabled != 0; got != tt.offered {
				t.Errorf("offered H.264: %t, want %t", got, tt.offered)
			}

			s.c.framebuf = NewFramebuffer(4, 4)
			s.send(graphicsPDU(egfx.CmdCreateSurface, []byte{1, 0, 4, 0, 4, 0, egfx.PixelFormatXRGB8888}))
			s.send(graphicsPDU(egfx.CmdMapSurfaceToOutput, make([]byte, 12)))
			s.send(graphicsPDU(egfx.CmdMapSurfaceToOutput, []byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}))
			whole := []byte{0, 0, 0, 0, 4, 0, 4, 0}
			avc := slices.Concat([]byte{1, 0, 0, 0}, whole, []byte{0, 0, 0x65})
			s.send(graphicsPDU(egfx.CmdWireToSurface1, slices.Concat(
				[]byte{1, 0, egfx.CodecAVC420, 0, egfx.PixelFormatXRGB8888}, whole, []byte{byte(len(avc)), 0, 0, 0}, avc)))
			pix, _, _ := s.c.FramebufferTopDown()
			if got := bytes.Equal(pix[:4], []byte{0, 0, 252, 255}); got != tt.decoded {
				t.Errorf("the framebuffer starts with % x, decoded: want %t", pix[:4], tt.decoded)
			}
			if passed == 1 != tt.passedOn {
				t.Errorf("the callback got %d frames, want them: %t", passed, tt.passedOn)
			}
		})
	}
}

// TestRestartGraphics changes the H.264 receiver of a session and asks for
// a restart. The client makes a new offer only with an open channel and a
// version that can start over, and never offers H.264 against NoAVC.
func TestRestartGraphics(t *testing.T) {
	flags := func(packets [][]byte) []uint32 {
		var got []uint32
		offer := append(binary.LittleEndian.AppendUint32(nil, egfx.CapVersion107), 4, 0, 0, 0)
		for _, p := range packets {
			if _, flags, ok := bytes.Cut(p, offer); ok {
				got = append(got, binary.LittleEndian.Uint32(flags))
			}
		}
		return got
	}
	confirm := func(version uint32) []byte {
		return graphicsPDU(egfx.CmdCapsConfirm, append(binary.LittleEndian.AppendUint32(nil, version), 4, 0, 0, 0, 0, 0, 0, 0))
	}
	for _, tt := range []struct {
		name    string
		noAVC   bool
		version uint32 // 0: no graphics channel
		want    []uint32
		err     error
	}{
		{name: "no channel"},
		{name: "version 10.7", version: egfx.CapVersion107, want: []uint32{0}},
		{name: "version 8.1", version: egfx.CapVersion81, err: egfx.ErrNoRestart},
		{name: "NoAVC", noAVC: true, version: egfx.CapVersion107},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newDynamicSession(t, func(o *Options) { o.NoAVC = tt.noAVC })
			defer s.c.closeHandlers()
			s.c.setState(StateConnected)
			if tt.version != 0 {
				s.create(7, "Microsoft::Windows::RDS::Graphics")
				s.send(confirm(tt.version))
			}
			s.c.OnH264Frame(func(*egfx.H264Frame) {})
			before := len(s.conn.packets)
			if err := s.c.RestartGraphics(); !errors.Is(err, tt.err) {
				t.Errorf("RestartGraphics: %v, want %v", err, tt.err)
			}
			if got := flags(s.conn.packets[before:]); !slices.Equal(got, tt.want) {
				t.Errorf("offers with flags %#x, want %#x", got, tt.want)
			}
		})
	}
	c, _ := captureClient()
	if err := c.RestartGraphics(); !errors.Is(err, ErrNotConnected) {
		t.Errorf("without a connection: %v", err)
	}
}

// TestReadFramebuffer reads the screen while each kind of update arrives.
// The update is drawn and delivered only after the reader is done.
func TestReadFramebuffer(t *testing.T) {
	s := newDynamicSession(t, nil)
	defer s.c.closeHandlers()
	s.c.logFp, s.c.logPdu = discardLogger, discardLogger
	s.c.ReadFramebuffer(func([]byte, int, int) { t.Error("read a screen that does not exist") })
	s.c.framebuf = NewFramebuffer(4, 4)
	delivered := make(chan struct{}, 1)
	s.c.OnBitmap(func(*BitmapUpdate) { delivered <- struct{}{} })
	s.c.OnStridedBitmap(func(int, int, int, int, []byte, int) { delivered <- struct{}{} })
	s.create(7, "Microsoft::Windows::RDS::Graphics")
	s.send(graphicsPDU(egfx.CmdCreateSurface, []byte{1, 0, 4, 0, 4, 0, egfx.PixelFormatXRGB8888}))
	s.send(graphicsPDU(egfx.CmdMapSurfaceToOutput, []byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}))
	bitmap := rdptest.BitmapPayload(0, 0, []byte{0xff, 0x7f})
	for name, update := range map[string]func(){
		"slow path": func() { s.c.dispatchShareData(pdu.PDUType2Update, bitmap) },
		"fast path": func() {
			s.c.handleFastPathPDU(0, append([]byte{1, byte(len(bitmap)), 0}, bitmap...))
		},
		"graphics": func() {
			s.send(graphicsPDU(egfx.CmdSolidFill, []byte{1, 0, 1, 2, 3, 0, 1, 0, 0, 0, 0, 0, 1, 0, 1, 0}))
		},
	} {
		done := make(chan struct{})
		s.c.ReadFramebuffer(func(pixels []byte, w, h int) {
			if len(pixels) != w*h*4 || w != 4 || h != 4 {
				t.Errorf("%s: %d bytes for %dx%d", name, len(pixels), w, h)
			}
			go func() { defer close(done); update() }()
			select {
			case <-delivered:
				t.Errorf("%s: an update arrived during the read", name)
			case <-time.After(50 * time.Millisecond):
			}
		})
		select {
		case <-delivered:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the update never arrived", name)
		}
		<-done
	}
}
