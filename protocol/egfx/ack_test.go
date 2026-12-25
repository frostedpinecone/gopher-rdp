package egfx

import (
	"encoding/binary"
	"io"
	"log/slog"
	"slices"
	"testing"
	"testing/synctest"
)

// framePacket pairs StartFrame and EndFrame commands in one
// uncompressed segment. The optional middle commands update the output.
func framePacket(id byte, middle ...byte) []byte {
	buf := []byte{0xe0, 4, 11, 0, 0, 0, 16, 0, 0, 0, 0, 0, 0, 0, id, 0, 0, 0}
	buf = append(buf, middle...)
	return append(buf, 12, 0, 0, 0, 12, 0, 0, 0, id, 0, 0, 0)
}

// TestAckAfterPaint pauses the output copy and checks that neither
// acknowledgement can pass it.
func TestAckAfterPaint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var replies []byte
		h := NewHandler(func(p []byte) error {
			replies = append(replies, p[0])
			return nil
		}, slog.New(slog.DiscardHandler))
		defer h.Close()
		h.negotiatedCapVersion = CapVersion10
		h.ProcessPDU([]byte{0xe0, 4, 9, 0, 0, 0, 15, 0, 0, 0, 1, 0, 1, 0, 1, 0, 32})
		h.handleMapSurfaceToOutput([]byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
		entered, resume := make(chan struct{}), make(chan struct{})
		var red byte
		h.OnStridedBitmap(func(_ uint16, _, _, _, _ int, data []byte, _ int) {
			close(entered)
			<-resume
			red = data[0]
		})
		go h.ProcessPDU(framePacket(7, 4, 0, 0, 0, 24, 0, 0, 0, 1, 0, 3, 2, 1, 255, 1, 0, 0, 0, 0, 0, 1, 0, 1, 0))
		synctest.Wait()
		early := slices.Clone(replies)
		close(resume)
		synctest.Wait()
		select {
		case <-entered:
		default:
			t.Fatal("no output copy")
		}
		if red != 1 || len(early) != 0 || !slices.Equal(replies, []byte{13, 22}) {
			t.Fatalf("red %d, replies during copy %v, final %v", red, early, replies)
		}
	})
}

// TestAckOrder stalls the first write through a full queue. Both regular
// and quality reports must stay on the same writer.
func TestAckOrder(t *testing.T) {
	for i, name := range []string{"regular", "with quality"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				quality := i == 1
				type reply struct{ kind, id, count uint32 }
				var got, want []reply
				release := make(chan struct{})
				h := NewHandler(func(p []byte) error {
					r := reply{kind: uint32(binary.LittleEndian.Uint16(p))}
					if r.kind == 13 {
						r.id = binary.LittleEndian.Uint32(p[12:])
						r.count = binary.LittleEndian.Uint32(p[16:])
					} else {
						r.id = binary.LittleEndian.Uint32(p[8:])
					}
					got = append(got, r)
					if len(got) == 1 {
						<-release
					}
					return nil
				}, slog.New(slog.DiscardHandler))
				defer h.Close()
				if quality {
					h.negotiatedCapVersion = CapVersion10
				}
				for i := uint32(1); i <= 34; i++ {
					want = append(want, reply{13, 100 + i, i})
					if quality {
						want = append(want, reply{22, 100 + i, 0})
					}
				}
				h.ProcessPDU(framePacket(101))
				synctest.Wait()
				go func() {
					for i := byte(102); i <= 134; i++ {
						h.ProcessPDU(framePacket(i))
					}
				}()
				synctest.Wait()
				started, pending := len(got), len(h.ackCh)
				close(release)
				synctest.Wait()
				if started != 1 || pending != cap(h.ackCh) || !slices.Equal(got, want) {
					t.Errorf("%d writes started while stalled, %d queued, replies %v", started, pending, got)
				}
			})
		})
	}
}

// TestAckQueueStop checks that both Close and a failed send free a
// blocked producer, discard the backlog and prevent further dispatch.
func TestAckQueueStop(t *testing.T) {
	for i, name := range []string{"close", "write failure"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fail := i == 1
				release := make(chan struct{})
				var writes int
				h := NewHandler(func([]byte) error {
					writes++
					if writes == 1 {
						<-release
						if fail {
							return io.ErrShortWrite
						}
					}
					return nil
				}, slog.New(slog.DiscardHandler))
				h.ProcessPDU(framePacket(1))
				synctest.Wait()
				for id := range cap(h.ackCh) {
					h.ProcessPDU(framePacket(byte(id + 2)))
				}
				finished := make(chan struct{})
				go func() {
					h.ProcessPDU(framePacket(99))
					close(finished)
				}()
				synctest.Wait()
				pending, started := len(h.ackCh), writes
				if !fail {
					go h.Close()
					synctest.Wait()
					select {
					case <-finished:
					default:
						t.Error("Close left the producer waiting for the stalled write")
					}
				}
				close(release)
				synctest.Wait()
				select {
				case <-finished:
				default:
					t.Error("producer still blocked after write ended")
				}
				h.ProcessPDU(framePacket(100))
				synctest.Wait()
				h.Close()
				if started != 1 || pending != 32 || writes != 1 || len(h.ackCh) != 0 || h.framesDecoded != 34 {
					t.Errorf("failure %t: stalled writes %d, queued %d, total writes %d, left %d, decoded %d",
						fail, started, pending, writes, len(h.ackCh), h.framesDecoded)
				}
			})
		})
	}
}
