package web

import (
	"encoding/binary"
	"log/slog"
	"sync"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
	"github.com/frostedpinecone/gopher-rdp/display/internal/picture"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpsnd"
)

// monitorSession owns the queues for one browser tab. A standalone
// viewer uses the whole desktop and has no dispatcher.
type monitorSession struct {
	browserControls
	host       sessionHost
	dispatcher *Dispatcher
	index      int
	bitmapCh   chan *paintQueue
	cursorCh   chan rdp.PointerUpdate
	clipCh     chan string
	audioCh    chan []byte
	video      bool // H.264 was negotiated for this standalone tab

	paintMu  sync.Mutex
	pictures picture.Budget
	current  paintQueue
	painting bool
	gap      bool // skip updates until the sender gets the redraw marker
	wake     bool // send that marker once the paint has finished
	rects    int
	frames   int
	dropped  int
}

// newMonitorSession keeps slow viewers from blocking the RDP callbacks.
func newMonitorSession(conn *wsConn, log *slog.Logger, bufMs int) *monitorSession {
	return &monitorSession{
		browserControls: browserControls{conn: conn, log: log, bufMs: bufMs},
		bitmapCh:        make(chan *paintQueue, 512),
		pictures:        picture.Budget{Limit: 64 << 20}, // includes the encoded copy
		cursorCh:        make(chan rdp.PointerUpdate, 64),
		clipCh:          make(chan string, 4),
		audioCh:         make(chan []byte, 32),
	}
}

// registerMedia forwards cursor, clipboard and sound to all active tabs.
func registerMedia(client *rdp.Client, log *slog.Logger, broadcast func(func(*monitorSession))) {
	client.OnPointer(func(u *rdp.PointerUpdate) {
		broadcast(func(s *monitorSession) { s.queueCursor(*u) })
	})

	client.OnClipboardUpdate(requestClipboardText(client, log))
	client.OnClipboardText(func(text string) {
		broadcast(func(s *monitorSession) {
			select {
			case s.clipCh <- text:
			default:
			}
		})
	})

	client.OnAudioData(func(s *rdpsnd.AudioSample) {
		frame := audioFrame(s, log)
		broadcast(func(sess *monitorSession) {
			select {
			case sess.audioCh <- frame:
			default:
				sess.log.Debug("audio output dropped, channel full")
			}
		})
	})
}

// queueCursor queues a pointer update for the tab. Each update replaces
// the pointer, so when the queue is full the oldest goes and the newest
// stays, and the page ends on the session's pointer. The client's receive
// goroutine is the only sender, so the second send finds room.
func (s *monitorSession) queueCursor(u rdp.PointerUpdate) {
	select {
	case s.cursorCh <- u:
		return
	default:
	}
	select {
	case <-s.cursorCh:
	default:
	}
	select {
	case s.cursorCh <- u:
	default:
	}
}

// run keeps audio independent of picture encoding and delivery.
func (s *monitorSession) run() {
	defer s.conn.shutdown(s.log, nil)
	go s.sendAudio()
	go s.sendUpdates()

	buf := make([]byte, 65536)
	for {
		payload, err := readWSFrame(s.conn, buf, s.log)
		if err != nil {
			s.log.Info("WebSocket disconnected", "error", err)
			return
		}
		if len(payload) > 0 {
			s.handleMessage(payload)
		}
	}
}

// handleMessage carries out the dialog's requests and forwards input to
// a client that can take it.
func (s *monitorSession) handleMessage(payload []byte) {
	client := s.host.currentClient()
	switch {
	case payload[0] == inputRetry && len(payload) == 5:
		s.host.retry(s, int(binary.LittleEndian.Uint16(payload[1:3])), int(binary.LittleEndian.Uint16(payload[3:5])))
		return
	case payload[0] == inputH264:
		s.host.takeH264(s)
		return
	case payload[0] == inputRedraw:
		s.host.redraw(s)
		return
	case client == nil:
		return
	case payload[0] == wsMsgFrame:
		if start, ok := answeredFrame(payload); ok {
			client.FrameShown(start)
		}
		return
	case payload[0] == inputCancel:
		s.cancelReconnect(client)
		return
	}
	select {
	case <-client.Done():
		return
	default:
	}
	if err := s.handleInput(client, payload); err != nil {
		s.log.Warn("browser input failed", "type", payload[0], "error", err)
	}
}

// cancelReconnect ends the session of a client that is connecting or
// reconnecting. A click that arrives once it is connected changes nothing.
func (s *monitorSession) cancelReconnect(client *rdp.Client) {
	if client.State() == rdp.StateConnected {
		s.log.Info("ignored a cancel that came after the reconnect")
		return
	}
	s.log.Info("reconnect canceled")
	if err := client.CloseWithCause(display.ErrReconnectCanceled); err != nil {
		s.log.Warn("RDP close failed", "error", err)
	}
}

// sendAudio writes complete WebSocket audio frames.
func (s *monitorSession) sendAudio() {
	defer s.conn.shutdown(s.log, nil)
	for {
		select {
		case frame := <-s.audioCh:
			if _, err := s.conn.Write(frame); err != nil {
				s.log.Error("WebSocket audio write failed", "error", err)
				return
			}
		case <-s.conn.done:
			return
		}
	}
}

// sendUpdates keeps a paint's bitmaps, video and timing requests in
// order. Only this sender handles a gap or reads a recovery snapshot.
func (s *monitorSession) sendUpdates() {
	defer s.retirePictures()
	defer s.conn.shutdown(s.log, nil)
	for {
		var err error
		var operation string
		select {
		case paint := <-s.bitmapCh:
			if paint == nil {
				s.recoverPicture()
				continue
			}
			operation = "picture"
			err = paint.write(s.conn, s.host)
			s.paintMu.Lock()
			s.release(paint)
			s.paintMu.Unlock()
		case cursor := <-s.cursorCh:
			operation = "cursor"
			if msg := cursorMessage(&cursor); msg != nil {
				err = writeWSFrame(s.conn, msg)
			}
		case text := <-s.clipCh:
			operation = "clipboard"
			err = writeWSFrame(s.conn, append([]byte{wsMsgClipboard}, text...))
		case <-s.conn.done:
			return
		}
		if err != nil {
			s.log.Error("WebSocket "+operation+" write error", "error", err)
			return
		}
	}
}
