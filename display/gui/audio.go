//go:build gui

// Package gui is the desktop viewer: a window for a session, one window
// per monitor run by a broker, and the connection form, drawn with
// Ebitengine.
package gui

import (
	"sync"

	"github.com/frostedpinecone/gopher-rdp/protocol/rdpsnd"
)

// ringBufSize is the size of a pcmStream's ring buffer.
const ringBufSize = 262144 // 256KB

// pcmStream is a thread-safe ring buffer that implements [io.Reader] for
// Ebiten's audio player. WriteRaw converts incoming rdpsnd samples to
// signed 16-bit little-endian stereo at the context's sample rate. Read
// never blocks: it returns buffered data and fills the rest with
// silence.
type pcmStream struct {
	mu    sync.Mutex
	buf   [ringBufSize]byte
	r     int // read position
	w     int // write position
	count int // bytes buffered
}

// newPCMStream returns an empty stream.
func newPCMStream() *pcmStream {
	return &pcmStream{}
}

// Read fills p from the ring buffer and zeroes, as silence, what it
// cannot fill. It never returns [io.EOF]: Ebiten's audio thread must
// never block or stop.
func (s *pcmStream) Read(p []byte) (int, error) {
	s.mu.Lock()
	n := min(s.count, len(p))
	for i := range n {
		p[i] = s.buf[(s.r+i)%ringBufSize]
	}
	s.r = (s.r + n) % ringBufSize
	s.count -= n
	s.mu.Unlock()
	clear(p[n:])
	return len(p), nil
}

// write appends raw bytes to the ring buffer. If full, drops oldest data.
func (s *pcmStream) write(data []byte) {
	s.mu.Lock()
	for _, b := range data {
		if s.count == ringBufSize {
			// Drop oldest byte
			s.r = (s.r + 1) % ringBufSize
			s.count--
		}
		s.buf[s.w] = b
		s.w = (s.w + 1) % ringBufSize
		s.count++
	}
	s.mu.Unlock()
}

// WriteRaw writes PCM audio directly to the ring buffer. Converts 8-bit
// to 16-bit and mono to stereo as needed, but does no resampling — the
// Ebiten audio context must be created at the server's sample rate.
func (s *pcmStream) WriteRaw(sample *rdpsnd.AudioSample) {
	data := sample.Data
	if len(data) == 0 {
		return
	}
	switch sample.Format.BitsPerSample {
	case 8:
		data = widen8(data)
	case 16:
		if sample.Format.Channels >= 2 {
			s.write(data)
			return
		}
		data = data[:len(data)&^1]
	default:
		return
	}
	if sample.Format.Channels == 1 {
		data = monoToStereo(data)
	}
	s.write(data)
}

// widen8 converts unsigned 8-bit samples to signed 16-bit little-endian
// ones: b becomes (b-128)<<8, whose bytes are 0 and b^0x80.
func widen8(data []byte) []byte {
	out := make([]byte, 0, 2*len(data))
	for _, b := range data {
		out = append(out, 0, b^0x80)
	}
	return out
}

// monoToStereo repeats each 16-bit sample for both channels.
func monoToStereo(data []byte) []byte {
	out := make([]byte, 0, 2*len(data))
	for i := 0; i+1 < len(data); i += 2 {
		out = append(out, data[i], data[i+1], data[i], data[i+1])
	}
	return out
}
