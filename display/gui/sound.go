//go:build gui

package gui

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/rdpsnd"
	"github.com/hajimehoshi/ebiten/v2/audio"
)

// soundPlayer plays a session's sound. The program can have only one audio
// context, at one sample rate: the first session's first sound creates it
// at the server's rate, and another session's sound is resampled to it.
type soundPlayer struct {
	log *slog.Logger

	mu     sync.Mutex
	stream *pcmStream    // what player reads
	player *audio.Player // nil until a sound, and again after a pause
	failed bool          // creating a player failed, which is logged once
	closed bool          // the session is over
}

// play queues a sample, first starting a player if there is none.
func (p *soundPlayer) play(s *rdpsnd.AudioSample) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.player == nil && !p.start(int(s.Format.SamplesPerSec)) {
		return
	}
	p.stream.WriteRaw(s)
}

// start starts a player for sound at the given rate and reports whether it
// could. mu is held.
func (p *soundPlayer) start(rate int) bool {
	if rate <= 0 {
		rate = 44100
	}
	ctx := audio.CurrentContext()
	if ctx == nil {
		p.log.LogAttrs(context.Background(), slog.LevelInfo, "audio: creating context", slog.Int("rate", rate))
		ctx = audio.NewContext(rate)
	}
	stream := newPCMStream()
	player, err := ctx.NewPlayer(resampled(stream, rate, ctx.SampleRate()))
	if err != nil {
		if !p.failed {
			p.log.LogAttrs(context.Background(), slog.LevelError, "audio player init failed", slog.Any("error", err))
		}
		p.failed = true
		return false
	}
	player.SetBufferSize(100 * time.Millisecond)
	player.Play()
	p.stream, p.player = stream, player
	return true
}

// resampled returns src, which has no end, converted between sample rates.
func resampled(src io.Reader, from, to int) io.Reader {
	return audio.ResampleReader(src, 0, from, to)
}

// pause stops the player when the server closes its sound. The next sample
// starts another one, without what this one had left.
func (p *soundPlayer) pause() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.player != nil {
		p.player.Pause()
	}
	p.stream, p.player = nil, nil
}

// close stops the sound for good.
func (p *soundPlayer) close() {
	p.pause()
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
}
