package cliprdr

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image/png"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// requestLog records the format IDs sent over a simulated clipboard channel.
type requestLog struct {
	ids    []uint32
	failAt int
}

// send records each request, including the attempt selected for failure.
func (r *requestLog) send(data []byte) error {
	kind, _, payload, err := decodePDU(data)
	if err != nil {
		return err
	}
	if kind == CBFormatDataRequest && len(payload) == 4 {
		r.ids = append(r.ids, binary.LittleEndian.Uint32(payload))
		if len(r.ids) == r.failAt {
			return io.ErrShortWrite
		}
	}
	return nil
}

// TestMixedClipboard requests both formats from the copy callback, as
// the viewers do. The second request waits for the untagged text reply.
func TestMixedClipboard(t *testing.T) {
	var sent requestLog
	h := NewHandler(sent.send, testLog)
	var texts []string
	var images [][]byte
	h.OnTextData(func(text string) { texts = append(texts, text) })
	h.OnImageData(func(data []byte) { images = append(images, data) })
	h.OnRemoteCopy(func(text, image bool) {
		if !text || !image {
			t.Fatalf("advertised text=%t image=%t", text, image)
		}
		if err := h.RequestRemoteText(); err != nil {
			t.Fatal(err)
		}
		if err := h.RequestRemoteImage(); err != nil {
			t.Fatal(err)
		}
	})
	h.ProcessPDU(encodeFormatListShort([]FormatListEntry{{FormatID: CFDIB}, {FormatID: CFUnicodeText}}))
	if !slices.Equal(sent.ids, []uint32{CFUnicodeText}) {
		t.Fatalf("before text reply, sent %v", sent.ids)
	}
	h.ProcessPDU(encodeFormatDataResponse(true, textToWire("sample")))
	if !slices.Equal(texts, []string{"sample"}) || !slices.Equal(sent.ids, []uint32{CFUnicodeText, CFDIB}) {
		t.Fatalf("after text reply, texts %q, sent %v", texts, sent.ids)
	}
	dib, err := pngToDIB(createTestPNG(t, 3, 2))
	if err != nil {
		t.Fatal(err)
	}
	h.ProcessPDU(encodeFormatDataResponse(true, dib))
	if len(images) != 1 || len(texts) != 1 || len(sent.ids) != 2 || h.pendingFormat != 0 {
		t.Fatalf("after image reply, images %d, texts %q, sent %v, pending %d",
			len(images), texts, sent.ids, h.pendingFormat)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(images[0]))
	if err != nil || cfg.Width != 3 || cfg.Height != 2 {
		t.Fatalf("received PNG %dx%d, err %v", cfg.Width, cfg.Height, err)
	}
}

// TestClipboardRequestFailure checks recovery from a failed immediate send.
func TestClipboardRequestFailure(t *testing.T) {
	sent := requestLog{failAt: 1}
	h := NewHandler(sent.send, testLog)
	if err := h.RequestRemoteImage(); !errors.Is(err, io.ErrShortWrite) || len(sent.ids) != 1 {
		t.Fatalf("failed image request sent %v, err %v", sent.ids, err)
	}
	if err := h.RequestRemoteText(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sent.ids, []uint32{CFDIB, CFUnicodeText}) || h.pendingFormat != CFUnicodeText {
		t.Fatalf("failed send blocked text, sent %v, pending %d", sent.ids, h.pendingFormat)
	}
}

// TestClipboardQueueFailure checks that a rejected reply and a failed
// queued request still allow a newer copy to complete.
func TestClipboardQueueFailure(t *testing.T) {
	var logs bytes.Buffer
	sent := requestLog{failAt: 2}
	h := NewHandler(sent.send, slog.New(slog.NewTextHandler(&logs, nil)))
	var got []string
	h.OnTextData(func(text string) { got = append(got, text) })
	for _, request := range []func() error{
		h.RequestRemoteText, h.RequestRemoteImage, h.RequestRemoteImage, h.RequestRemoteText,
	} {
		if err := request(); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(h.queued, []uint32{CFDIB, CFUnicodeText}) || !slices.Equal(sent.ids, []uint32{CFUnicodeText}) {
		t.Fatalf("waiting for text, queued %v, sent %v", h.queued, sent.ids)
	}
	h.ProcessPDU(encodeFormatDataResponse(false, nil))
	if !slices.Equal(sent.ids, []uint32{CFUnicodeText, CFDIB, CFUnicodeText}) || !strings.Contains(logs.String(), io.ErrShortWrite.Error()) {
		t.Fatalf("after failed sends, got %v, log %q", sent.ids, &logs)
	}
	h.ProcessPDU(encodeFormatDataResponse(true, textToWire("new")))
	if !slices.Equal(got, []string{"new"}) {
		t.Fatalf("delivered texts %q", got)
	}
}

// TestClipboardDisable drops queued and in-flight data from before a
// disable, even when the response arrives after sharing resumes.
func TestClipboardDisable(t *testing.T) {
	var sent requestLog
	h := NewHandler(sent.send, testLog)
	var texts []string
	h.OnTextData(func(text string) { texts = append(texts, text) })
	if err := h.RequestRemoteText(); err != nil {
		t.Fatal(err)
	}
	if err := h.RequestRemoteImage(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sent.ids, []uint32{CFUnicodeText}) || !slices.Equal(h.queued, []uint32{CFDIB}) {
		t.Fatalf("before disable, sent %v, queued %v", sent.ids, h.queued)
	}
	h.SetEnabled(false)
	h.SetEnabled(true)
	if err := h.RequestRemoteText(); err != nil {
		t.Fatal(err)
	}
	h.ProcessPDU(encodeFormatDataResponse(true, textToWire("stale")))
	if !slices.Equal(sent.ids, []uint32{CFUnicodeText, CFUnicodeText}) {
		t.Fatalf("after re-enable, sent %v", sent.ids)
	}
	h.ProcessPDU(encodeFormatDataResponse(true, textToWire("fresh")))
	if !slices.Equal(texts, []string{"fresh"}) {
		t.Fatalf("after re-enable, delivered %q", texts)
	}
}

// TestClipboardDuringSend queues an image while the text request is
// blocked. The failed text write must release the image for delivery.
func TestClipboardDuringSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		sent := requestLog{failAt: 1}
		h := NewHandler(func(data []byte) error {
			err := sent.send(data)
			if err != nil {
				<-release
			}
			return err
		}, testLog)
		text := make(chan error, 1)
		go func() { text <- h.RequestRemoteText() }()
		synctest.Wait()
		if !slices.Equal(sent.ids, []uint32{CFUnicodeText}) || len(text) != 0 {
			close(release)
			t.Fatalf("text send did not block, requests %v", sent.ids)
		}

		image := make(chan error, 1)
		go func() { image <- h.RequestRemoteImage() }()
		synctest.Wait()
		queued := len(image) == 1 && slices.Equal(sent.ids, []uint32{CFUnicodeText})
		close(release)
		errText, errImage := <-text, <-image
		if !queued || !errors.Is(errText, io.ErrShortWrite) || errImage != nil {
			t.Fatalf("queued %t, text err %v, image err %v", queued, errText, errImage)
		}
		if !slices.Equal(sent.ids, []uint32{CFUnicodeText, CFDIB}) || h.pendingFormat != CFDIB {
			t.Fatalf("after text failed, sent %v, pending %d", sent.ids, h.pendingFormat)
		}
	})
}

// TestRepeatedMonitorReady restarts the server's clipboard process with
// a text request in flight and an image request queued, as a Windows
// lock screen does: the new Monitor Ready forgets both, so an image
// request goes out at once and its reply is the image.
func TestRepeatedMonitorReady(t *testing.T) {
	var sent requestLog
	h := NewHandler(sent.send, testLog)
	var images int
	h.OnImageData(func([]byte) { images++ })
	if err := h.RequestRemoteText(); err != nil {
		t.Fatal(err)
	}
	if err := h.RequestRemoteImage(); err != nil {
		t.Fatal(err)
	}
	h.ProcessPDU(encodePDU(CBMonitorReady, 0, nil))
	if err := h.RequestRemoteImage(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sent.ids, []uint32{CFUnicodeText, CFDIB}) {
		t.Fatalf("after the new Monitor Ready, sent %v, want the image request at once", sent.ids)
	}
	dib, err := pngToDIB(createTestPNG(t, 2, 2))
	if err != nil {
		t.Fatal(err)
	}
	h.ProcessPDU(encodeFormatDataResponse(true, dib))
	if images != 1 || !slices.Equal(sent.ids, []uint32{CFUnicodeText, CFDIB}) || h.pendingFormat != 0 {
		t.Errorf("after the reply, %d images, sent %v, pending %d, want one image and no old request",
			images, sent.ids, h.pendingFormat)
	}
}

// TestClipboardRequestTimeout lets the server leave a request without a
// reply. The request blocks the next until requestTimeout passes, then
// it and the queue go, with a warning, and later requests go out at
// once. An answered request's timeout does nothing: the next request
// waits its own full time, and no warning follows.
func TestClipboardRequestTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sent requestLog
		var logs bytes.Buffer
		h := NewHandler(sent.send, slog.New(slog.NewTextHandler(&logs, nil)))
		warnings := func() int { return strings.Count(logs.String(), "did not answer") }
		if err := h.RequestRemoteText(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(requestTimeout - time.Second)
		if err := h.RequestRemoteImage(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(sent.ids, []uint32{CFUnicodeText}) {
			t.Fatalf("before the timeout, sent %v, want the text request only", sent.ids)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if err := h.RequestRemoteImage(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(sent.ids, []uint32{CFUnicodeText, CFDIB}) || warnings() != 1 {
			t.Fatalf("after the timeout, sent %v and logged %d warnings, want one image request at once and one warning",
				sent.ids, warnings())
		}

		// The image's reply comes 10 seconds later; a text request then
		// waits a full timeout, not what remained of the image's.
		time.Sleep(10 * time.Second)
		h.ProcessPDU(encodeFormatDataResponse(false, nil))
		if err := h.RequestRemoteText(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(requestTimeout - time.Second)
		synctest.Wait()
		if err := h.RequestRemoteImage(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(sent.ids, []uint32{CFUnicodeText, CFDIB, CFUnicodeText}) {
			t.Errorf("a second before the text's timeout, sent %v, want the image queued", sent.ids)
		}
		// The text's reply ends the wait: its timeout passes quietly.
		h.ProcessPDU(encodeFormatDataResponse(false, nil))
		h.ProcessPDU(encodeFormatDataResponse(false, nil))
		time.Sleep(time.Minute)
		synctest.Wait()
		if warnings() != 1 {
			t.Errorf("answered requests logged %d warnings in all, want only the first timeout's", warnings())
		}
		// Closing the handler, as a disconnect does, ends the wait too.
		if err := h.RequestRemoteText(); err != nil {
			t.Fatal(err)
		}
		h.Close()
		time.Sleep(time.Minute)
		synctest.Wait()
		if warnings() != 1 {
			t.Errorf("a request left at close logged %d warnings in all, want only the first timeout's", warnings())
		}
	})
}

// TestLocalCopyDropsRemoteReply copies locally, text or an image, while
// a remote copy's text is on its way and its image queued: the text
// reply is dropped instead of overwriting the local copy, the image is
// not requested, and later requests go out as usual.
func TestLocalCopyDropsRemoteReply(t *testing.T) {
	for name, copyLocal := range map[string]func(*Handler) error{
		"text":  func(h *Handler) error { return h.SetLocalClipboard("local") },
		"image": func(h *Handler) error { return h.SetLocalImage(createTestPNG(t, 2, 2)) },
	} {
		t.Run(name, func(t *testing.T) {
			var sent requestLog
			h := NewHandler(sent.send, testLog)
			var texts []string
			h.OnTextData(func(text string) { texts = append(texts, text) })
			if err := h.RequestRemoteText(); err != nil {
				t.Fatal(err)
			}
			if err := h.RequestRemoteImage(); err != nil {
				t.Fatal(err)
			}
			if err := copyLocal(h); err != nil {
				t.Fatal(err)
			}
			h.ProcessPDU(encodeFormatDataResponse(true, textToWire("remote")))
			if len(texts) != 0 || !slices.Equal(sent.ids, []uint32{CFUnicodeText}) {
				t.Fatalf("the late reply gave texts %q and sent %v, want none and no image request", texts, sent.ids)
			}
			if err := h.RequestRemoteText(); err != nil {
				t.Fatal(err)
			}
			h.ProcessPDU(encodeFormatDataResponse(true, textToWire("newer")))
			if !slices.Equal(texts, []string{"newer"}) {
				t.Errorf("the next request gave %q, want the newer text", texts)
			}
			h.Close()
		})
	}
}

// TestQueuedRequestTimeout answers a request while another waits in the
// queue: the queued one goes out then and waits its own full timeout,
// not what remained of the answered one's.
func TestQueuedRequestTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sent requestLog
		h := NewHandler(sent.send, testLog)
		if err := h.RequestRemoteText(); err != nil {
			t.Fatal(err)
		}
		if err := h.RequestRemoteImage(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Second)
		h.ProcessPDU(encodeFormatDataResponse(false, nil))
		time.Sleep(requestTimeout - time.Second) // past the text's timeout
		synctest.Wait()
		if err := h.RequestRemoteText(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(sent.ids, []uint32{CFUnicodeText, CFDIB}) {
			t.Errorf("a second before the image's timeout, sent %v, want the text queued behind it", sent.ids)
		}
		h.Close()
	})
}
