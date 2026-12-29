package web

import (
	"encoding/binary"
	"log/slog"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpsnd"
)

// monitorSession owns the queues for one browser tab. A standalone
// viewer uses the whole desktop and has no dispatcher.
type monitorSession struct {
	browserControls
	host       sessionHost
	dispatcher *Dispatcher
	index      int
	bitmapCh   chan []bitmapMsg
	cursorCh   chan rdp.PointerUpdate
	clipCh     chan string
	audioCh    chan []byte
	h264Ch     chan []byte
	dropped    int
}

// newMonitorSession keeps slow viewers from blocking the RDP callbacks.
func newMonitorSession(conn *wsConn, log *slog.Logger, bufMs int) *monitorSession {
	return &monitorSession{
		browserControls: browserControls{conn: conn, log: log, bufMs: bufMs},
		bitmapCh:        make(chan []bitmapMsg, 512),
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

// queuePaint returns the number of dropped updates. On overflow replace
// the backlog with one nil marker. Only the sender can take a snapshot or
// restart video: the drawing callback holds the client's drawing lock.
// Each stream has one producer, including snapshots ordered by ReadFramebuffer.
func queuePaint[T any](ch chan []T, batch []T) int {
	select {
	case ch <- batch:
		return 0
	default:
	}
	dropped := len(batch) + discardPaint(ch)
	select {
	case ch <- nil: // discardPaint made room in the buffered queue
	default:
	}
	return dropped
}

// discardPaint skips at most one backlog even if more updates arrive.
func discardPaint[T any](ch <-chan []T) int {
	dropped := 0
	for range len(ch) {
		select {
		case stale := <-ch:
			dropped += len(stale)
		default:
			return dropped
		}
	}
	return dropped
}

// queueBitmaps counts lost rectangles on this tab.
func (s *monitorSession) queueBitmaps(batch []bitmapMsg) {
	if lost := queuePaint(s.bitmapCh, batch); lost > 0 {
		s.dropped += lost
		if s.dropped%100 < lost {
			s.log.Warn("dropped bitmap updates", "count", s.dropped)
		}
	}
}

// queueDesktop queues a snapshot ahead of later updates. With no monitor
// rectangle, take the whole desktop at the size of the pixels we got.
// Return the desktop size, or zeroes between connections.
func (s *monitorSession) queueDesktop(client *rdp.Client, part *MonitorRect) (width, height int) {
	client.ReadFramebuffer(func(pixels []byte, w, h int) {
		width, height = w, h
		desktop := bitmapMsg{Width: w, Height: h, BitsPerPixel: 32, TopDown: true, Data: pixels}
		if part == nil {
			s.queueBitmaps([]bitmapMsg{desktop})
		} else if msg, ok := clipBitmapToMonitor(desktop, *part); ok {
			s.queueBitmaps([]bitmapMsg{msg})
		}
	})
	return width, height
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

// run reads input while dedicated senders keep audio and H.264 frames
// independent of bitmap and clipboard processing.
func (s *monitorSession) run() {
	defer s.conn.shutdown(s.log, nil)
	go s.sendFrames(s.audioCh, "audio")
	if s.h264Ch != nil {
		go s.sendFrames(s.h264Ch, "H.264")
	}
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

// recoverPicture discards updates behind a gap, including video that
// may refer to a missing picture. The host checks tab ownership and
// restarts graphics when H.264 was forwarded to the browser.
func recoverPicture[T any](s *monitorSession, ch <-chan []T) {
	discardPaint(ch)
	select {
	case <-s.conn.done:
		return
	default:
		s.host.redraw(s)
	}
}

// sendFrames writes complete WebSocket frames from one media stream.
func (s *monitorSession) sendFrames(ch <-chan []byte, stream string) {
	defer s.conn.shutdown(s.log, nil)
	for {
		select {
		case frame := <-ch:
			if frame == nil {
				recoverPicture(s, ch)
				continue
			}
			if _, err := s.conn.Write(frame); err != nil {
				s.log.Error("WebSocket media write failed", "stream", stream, "error", err)
				return
			}
		case <-s.conn.done:
			return
		}
	}
}

// sendUpdates serializes the viewer's bitmap, pointer and clipboard updates.
func (s *monitorSession) sendUpdates() {
	defer s.conn.shutdown(s.log, nil)
	var frames bitmapBuffer
	for {
		var err error
		var operation string
		select {
		case batch := <-s.bitmapCh:
			if batch == nil {
				recoverPicture(s, s.bitmapCh)
				continue
			}
			operation = "bitmap"
			err = frames.writeBatch(s.conn, batch)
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
