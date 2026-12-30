package rdp

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/audin"
	"github.com/frostedpinecone/gopher-rdp/protocol/dvc"
)

// openMicrophone negotiates mono 8 kHz PCM over the scripted transport.
// Call in a synctest bubble so no silence tick can interrupt setup.
func (s *dynamicSession) openMicrophone(bits byte) {
	s.t.Helper()
	if result, _ := s.create(9, "AUDIO_INPUT"); result != 0 {
		s.t.Fatalf("microphone channel refused: %x", result)
	}
	version := []byte{0x30, 9, audin.MsgVersion, 2, 0, 0, 0}
	if replies := s.send(version); len(replies) != 1 || !bytes.HasSuffix(replies[0], version) {
		s.t.Fatalf("microphone version replies: %x", replies)
	}
	pcm := []byte{1, 0, 1, 0, 0x40, 0x1f, 0, 0, 0, 0, 0, 0, bits / 8, 0, bits, 0, 0, 0}
	binary.LittleEndian.PutUint32(pcm[8:], 8000*uint32(bits/8))
	s.send(append([]byte{0x30, 9, audin.MsgFormats, 1, 0, 0, 0, 27, 0, 0, 0}, pcm...))
	replies := s.send(append([]byte{0x30, 9, audin.MsgOpen, 80, 0, 0, 0, 0, 0, 0, 0}, pcm...))
	synctest.Wait()
	f, ok := s.c.AudioInputFormat()
	if len(replies) != 2 || !ok || f.SamplesPerSec != 8000 || f.Channels != 1 || f.BitsPerSample != uint16(bits) {
		s.t.Fatalf("active %t, format %+v, open replies %x", ok, f, replies)
	}
}

// TestMicrophoneSilence checks the actual AUDIO_INPUT payload while the
// caller waits for permission, then switches to a split packet of real PCM.
func TestMicrophoneSilence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		bits     byte
		midpoint byte
		empty    []byte
	}{
		{"unsigned8/nil", 8, 128, nil},
		{"unsigned8/empty", 8, 128, []byte{}},
		{"signed16/nil", 16, 0, nil},
		{"signed16/empty", 16, 0, []byte{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newDynamicSession(t, nil)
				defer s.c.closeHandlers()
				s.openMicrophone(tc.bits)
				s.c.writeMu.Lock()
				before := len(s.conn.packets)
				s.c.writeMu.Unlock()
				check := func(after time.Duration, want []byte) {
					t.Helper()
					time.Sleep(after)
					synctest.Wait()
					s.c.writeMu.Lock()
					defer s.c.writeMu.Unlock()
					writes := s.conn.packets[before:]
					before += len(writes)
					if want == nil {
						if len(writes) != 0 {
							t.Fatalf("unexpected microphone writes: %x", writes)
						}
						return
					}
					if len(writes) != 2 || !bytes.HasSuffix(writes[0], []byte{0x30, 9, audin.MsgDataIncoming}) ||
						!bytes.HasSuffix(writes[1], append([]byte{0x30, 9, audin.MsgData}, want...)) {
						t.Fatalf("expected one pair with %d bytes starting %x, got %x", len(want), want[:4], writes)
					}
				}
				send := func(data []byte) {
					t.Helper()
					if err := s.c.SendAudioInput(data); err != nil {
						t.Fatal(err)
					}
				}
				silence := bytes.Repeat([]byte{tc.midpoint}, 80*int(tc.bits/8))
				check(10*time.Millisecond, silence)
				send(tc.empty)
				check(0, nil)
				check(10*time.Millisecond, silence)
				realPCM := bytes.Repeat([]byte{1, 2}, len(silence)/2)
				send(realPCM[:1])
				check(10*time.Millisecond, nil)
				send(realPCM[1:])
				check(0, realPCM)
				check(30*time.Millisecond, nil)
			})
		})
	}
}

// TestMicrophoneStop checks a close callback can itself close the client.
// Session shutdown used to leave recording active with zero close calls.
func TestMicrophoneStop(t *testing.T) {
	for _, how := range []string{"idle", "channel", "client", "disconnect", "reset", "recovery"} {
		t.Run(how, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newDynamicSession(t, nil)
				c := s.c
				c.lifetime, c.cancel = context.WithCancel(t.Context())
				defer c.cancel()
				c.done = make(chan struct{})
				var opens, stops int
				c.OnAudioInputOpen(func(audin.AudioFormat) { opens++ })
				c.OnAudioInputClose(func() {
					stops++
					if _, active := c.AudioInputFormat(); active {
						t.Error("still recording during stop")
					}
					if err := c.Close(); err != nil {
						t.Error(err)
					}
				})
				want := 1
				if how == "idle" {
					want = 0
					if result, _ := s.create(9, "AUDIO_INPUT"); result != 0 {
						t.Fatal("idle channel refused")
					}
				} else {
					s.openMicrophone(16)
				}
				input := c.audinHandler
				defer input.Stop()
				switch how {
				case "channel":
					s.send([]byte{0x40, 9})
				case "disconnect":
					c.opts.AutoReconnect = false
					c.handleDisconnect(io.EOF)
				case "recovery":
					// The scripted transport has reached EOF. Hold time at
					// the start of backoff until we inspect the recording.
					c.opts.AutoReconnect = true
					c.receiveLoopDone = make(chan struct{})
					c.readerDone = c.done
					c.receiveLoop()
				case "reset":
					c.closeDone()
					c.resetForReconnect()
				default:
					if err := c.Close(); err != nil {
						t.Fatal(err)
					}
				}
				synctest.Wait()
				if opens != want || stops != want || input.Recording() {
					t.Errorf("opens %d, stops %d, recording %t", opens, stops, input.Recording())
				}
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				c.closeHandlers()
				before := len(s.conn.packets)
				time.Sleep(20 * time.Millisecond)
				synctest.Wait()
				if stops != want || len(s.conn.packets) != before {
					t.Errorf("repeated cleanup: stops %d, extra packets %d", stops, len(s.conn.packets)-before)
				}
			})
		})
	}
}

// TestMicrophoneChannelLifetime keeps one capture on its own channel.
// A second channel could redirect packets or stop the first recording.
func TestMicrophoneChannelLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newDynamicSession(t, nil)
		defer s.c.closeHandlers()
		s.openMicrophone(16)
		first := s.c.audinHandler
		if result, _ := s.create(10, "AUDIO_INPUT"); result == 0 {
			t.Error("overlapping microphone accepted")
		}
		s.send([]byte{0x40, 10})
		if !first.Recording() {
			t.Error("second channel stopped the first microphone")
		}
		s.send([]byte{0x40, 9})
		s.openMicrophone(16)
		if first == s.c.audinHandler || first.Recording() {
			t.Error("new microphone inherited the old recording")
		}

		// A local channel close does not call the remote-close callback.
		// Even then, writing on the old channel must fail after ID reuse.
		if err := s.c.dvc.CloseChannel(9); err != nil {
			t.Fatal(err)
		}
		if result, _ := s.create(9, "ECHO"); result != 0 {
			t.Fatal("replacement channel refused")
		}
		before := len(s.conn.packets)
		err := s.c.SendAudioInput(make([]byte, 160))
		if !errors.Is(err, dvc.ErrChannelClosed) || len(s.conn.packets) != before {
			t.Errorf("reused ID: sent %d packets, err %v", len(s.conn.packets)-before, err)
		}
	})
}
