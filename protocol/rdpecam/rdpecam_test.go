package rdpecam

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"
)

// testChID is the device channel the tests use.
const testChID = 1

// testSendFn records a copy before the handler reuses its send buffer.
func testSendFn(devSent *[][]byte) func([]byte) error {
	return func(data []byte) error {
		*devSent = append(*devSent, bytes.Clone(data))
		return nil
	}
}

// TestSelectVersionAndDeviceAdded checks the version request and the
// device announcement that follows the server's answer.
func TestSelectVersionAndDeviceAdded(t *testing.T) {
	var enumSent [][]byte
	h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
	h.SetEnumSendFn(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		enumSent = append(enumSent, cp)
		return nil
	})

	h.EnumChannelOpened()

	if len(enumSent) != 1 {
		t.Fatalf("expected 1 enum message, got %d", len(enumSent))
	}
	if enumSent[0][0] != protoVersion {
		t.Fatalf("version = %d, want %d", enumSent[0][0], protoVersion)
	}
	if enumSent[0][1] != msgSelectVersionRequest {
		t.Fatalf("msgId = 0x%02X, want 0x%02X", enumSent[0][1], msgSelectVersionRequest)
	}

	resp := []byte{protoVersion, msgSelectVersionResponse}
	h.ProcessEnumPDU(resp)

	if len(enumSent) != 2 {
		t.Fatalf("expected 2 enum messages, got %d", len(enumSent))
	}
	if enumSent[1][1] != msgDeviceAddedNotify {
		t.Fatalf("msgId = 0x%02X, want 0x%02X (DeviceAdded)", enumSent[1][1], msgDeviceAddedNotify)
	}
	// The name in UTF-16LE and the channel name in ASCII, each
	// null-terminated.
	want := append([]byte{protoVersion, msgDeviceAddedNotify,
		'T', 0, 'e', 0, 's', 0, 't', 0, ' ', 0, 'C', 0, 'a', 0, 'm', 0, 'e', 0, 'r', 0, 'a', 0, 0, 0},
		"gopher-rdp-cam0\x00"...)
	if !bytes.Equal(enumSent[1], want) {
		t.Fatalf("device added = %x, want %x", enumSent[1], want)
	}
}

// TestStreamListResponse checks the single color capture stream.
func TestStreamListResponse(t *testing.T) {
	var devSent [][]byte
	h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
	h.SetDevSendFn(testChID, testSendFn(&devSent))

	h.ProcessDevPDU(testChID, []byte{protoVersion, msgActivateDeviceRequest})
	if len(devSent) != 1 || devSent[0][1] != msgSuccessResponse {
		t.Fatal("expected SuccessResponse for ActivateDevice")
	}

	h.ProcessDevPDU(testChID, []byte{protoVersion, msgStreamListRequest})
	if len(devSent) != 2 {
		t.Fatalf("expected 2 dev messages, got %d", len(devSent))
	}
	resp := devSent[1]
	if resp[1] != msgStreamListResponse {
		t.Fatalf("msgId = 0x%02X, want 0x%02X", resp[1], msgStreamListResponse)
	}
	payload := resp[2:]
	if len(payload) != 5 {
		t.Fatalf("payload len = %d, want 5", len(payload))
	}
	srcType := binary.LittleEndian.Uint16(payload[0:2])
	if srcType != frameSourceColor {
		t.Fatalf("FrameSourceTypes = 0x%04X, want 0x%04X", srcType, frameSourceColor)
	}
	// Color source, capture category, selected, not shared.
	if want := []byte{0x01, 0x00, 0x01, 0x01, 0x00}; !bytes.Equal(payload, want) {
		t.Fatalf("stream description = %x, want %x", payload, want)
	}
}

// TestPropertyListResponse checks the empty property list the camera
// answers with.
func TestPropertyListResponse(t *testing.T) {
	var sent [][]byte
	h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
	h.SetDevSendFn(testChID, testSendFn(&sent))
	h.ProcessDevPDU(testChID, []byte{protoVersion, msgPropertyListRequest})
	if want := []byte{protoVersion, msgPropertyListResponse}; len(sent) != 1 || !bytes.Equal(sent[0], want) {
		t.Fatalf("property list = %x, want [%x]", sent, want)
	}
}

// TestMediaTypeListResponse checks the offered 1280x720 H.264 type.
func TestMediaTypeListResponse(t *testing.T) {
	var devSent [][]byte
	h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
	h.SetDevSendFn(testChID, testSendFn(&devSent))

	h.ProcessDevPDU(testChID, []byte{protoVersion, msgMediaTypeListRequest, 0})
	if len(devSent) != 1 {
		t.Fatalf("expected 1 dev message, got %d", len(devSent))
	}
	resp := devSent[0]
	if resp[1] != msgMediaTypeListResponse {
		t.Fatalf("msgId = 0x%02X, want 0x%02X", resp[1], msgMediaTypeListResponse)
	}
	payload := resp[2:]
	if len(payload) != 26 {
		t.Fatalf("payload len = %d, want 26", len(payload))
	}
	if payload[0] != FormatH264 {
		t.Fatalf("format = %d, want %d (H264)", payload[0], FormatH264)
	}
	w := binary.LittleEndian.Uint32(payload[1:])
	h2 := binary.LittleEndian.Uint32(payload[5:])
	if w != 1280 || h2 != 720 {
		t.Fatalf("resolution = %dx%d, want 1280x720", w, h2)
	}
}

// TestStartStreamsAndSampleRequest checks the capture settings and sample.
func TestStartStreamsAndSampleRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var devSent [][]byte
		var startW, startH, startFPS int
		h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
		t.Cleanup(h.Stop)
		h.SetDevSendFn(testChID, testSendFn(&devSent))
		h.OnStartCapture(func(w, hh, fps int) {
			startW = w
			startH = hh
			startFPS = fps
		})

		pdu := make([]byte, 2+1+26)
		pdu[0] = protoVersion
		pdu[1] = msgStartStreamsRequest
		pdu[2] = 0 // StreamIndex
		mt := MediaType{Format: FormatH264, Width: 640, Height: 480, FPSNum: 15, FPSDenom: 1, PARNum: 1, PARDenom: 1, Flags: 0x01}
		mt.marshal(pdu[3:29])

		h.ProcessDevPDU(testChID, pdu)

		if len(devSent) != 1 || !bytes.Equal(devSent[0], []byte{protoVersion, msgSuccessResponse}) {
			t.Fatal("expected SuccessResponse for StartStreams")
		}
		if startW != 640 || startH != 480 || startFPS != 15 {
			t.Fatalf("start capture = %dx%d@%d, want 640x480@15", startW, startH, startFPS)
		}

		devSent = devSent[:0]
		h.ProcessDevPDU(testChID, []byte{protoVersion, msgSampleRequest, 0})
		nalData := []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0x00, 0x28}
		h.SendSample(nalData)
		synctest.Wait()

		want := append([]byte{protoVersion, msgSampleResponse, 0}, nalData...)
		if len(devSent) != 1 || !bytes.Equal(devSent[0], want) {
			t.Fatalf("sample response = %x, want [%x]", devSent, want)
		}
	})
}

// TestSampleRequestWaitsForData checks that an empty queue leaves the
// request pending until the browser supplies a sample.
func TestSampleRequestWaitsForData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var devSent [][]byte
		h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
		t.Cleanup(h.Stop)
		h.SetDevSendFn(testChID, testSendFn(&devSent))

		h.ProcessDevPDU(testChID, []byte{protoVersion, msgActivateDeviceRequest})
		if len(devSent) != 1 || !bytes.Equal(devSent[0], []byte{protoVersion, msgSuccessResponse}) {
			t.Fatalf("expected activation response, got %x", devSent)
		}
		devSent = devSent[:0]

		h.ProcessDevPDU(testChID, []byte{protoVersion, msgSampleRequest, 0})
		// Let the request worker reach its receive before checking for replies.
		synctest.Wait()
		if len(devSent) != 0 {
			t.Fatalf("unexpected response before sample delivery: %x", devSent)
		}

		sample := []byte{0x00, 0x00, 0x01, 0x65}
		h.SendSample(sample)
		synctest.Wait()
		want := append([]byte{protoVersion, msgSampleResponse, 0}, sample...)
		if len(devSent) != 1 || !bytes.Equal(devSent[0], want) {
			t.Fatalf("response after sample delivery = %x, want [%x]", devSent, want)
		}
	})
}

// TestQueuedSampleOwnsData models the web reader reusing its input buffer.
func TestQueuedSampleOwnsData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sent [][]byte
		h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
		t.Cleanup(h.Stop)
		h.SetDevSendFn(testChID, testSendFn(&sent))

		frame := []byte{0x65, 0x42}
		h.SendSample(frame)
		clear(frame)
		h.ProcessDevPDU(testChID, []byte{protoVersion, msgSampleRequest, 3})
		synctest.Wait()

		want := []byte{protoVersion, msgSampleResponse, 3, 0x65, 0x42}
		if len(sent) != 1 || !bytes.Equal(sent[0], want) {
			t.Fatalf("queued response = %x, want [%x]", sent, want)
		}
	})
}

// TestConcurrentSampleRequests checks that each pending send owns its
// response until the callback returns, regardless of request order.
func TestConcurrentSampleRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
		t.Cleanup(h.Stop)
		const count = 8
		sent := make(chan []byte, count)
		release := make(chan struct{})
		defer close(release)
		h.SetDevSendFn(testChID, func(data []byte) error {
			sent <- data
			<-release
			return nil
		})

		for i := range byte(count) {
			h.ProcessDevPDU(testChID, []byte{protoVersion, msgSampleRequest, i})
		}
		synctest.Wait()
		for i := range byte(count) {
			h.SendSample([]byte{0x65, i})
		}
		synctest.Wait()

		if len(sent) != count {
			t.Fatalf("got %d pending responses, want %d", len(sent), count)
		}
		var streams, samples [count]bool
		for range count {
			data := <-sent
			if len(data) != 5 || data[0] != protoVersion || data[1] != msgSampleResponse || data[3] != 0x65 {
				t.Fatalf("unexpected sample response %x", data)
			}
			stream, sample := data[2], data[4]
			if stream >= count || sample >= count || streams[stream] || samples[sample] {
				t.Fatalf("duplicate or out-of-range stream %d or sample %d", stream, sample)
			}
			streams[stream], samples[sample] = true, true
		}
	})
}

// TestStopStreams checks that stopping calls the stop callback.
func TestStopStreams(t *testing.T) {
	var stopped bool
	h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
	h.SetDevSendFn(testChID, func([]byte) error { return nil })
	h.OnStopCapture(func() { stopped = true })

	pdu := make([]byte, 2+1+26)
	pdu[0] = protoVersion
	pdu[1] = msgStartStreamsRequest
	pdu[2] = 0 // StreamIndex
	mt := MediaType{Format: FormatH264, Width: 640, Height: 480, FPSNum: 30, FPSDenom: 1, PARNum: 1, PARDenom: 1, Flags: 0x01}
	mt.marshal(pdu[3:29])
	h.ProcessDevPDU(testChID, pdu)

	h.ProcessDevPDU(testChID, []byte{protoVersion, msgStopStreamsRequest})
	if !stopped {
		t.Fatal("onStopCapture not called")
	}
}

// TestSampleRequestLimit checks that requests waiting for a frame are
// limited: past maxPendingSamples a request is dropped instead of
// holding another goroutine, and an answered request frees its place.
func TestSampleRequestLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sent [][]byte
		h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
		t.Cleanup(h.Stop)
		h.SetDevSendFn(testChID, testSendFn(&sent))

		for range 40 {
			h.ProcessDevPDU(testChID, []byte{protoVersion, msgSampleRequest, 0})
		}
		synctest.Wait()
		for range 40 {
			h.SendSample([]byte{0x65})
			synctest.Wait()
		}
		if len(sent) != 32 {
			t.Fatalf("answered %d of 40 waiting requests, want 32", len(sent))
		}

		h.ProcessDevPDU(testChID, []byte{protoVersion, msgSampleRequest, 1})
		synctest.Wait()
		h.SendSample([]byte{0x66})
		synctest.Wait()
		if len(sent) != 33 || sent[32][2] != 1 {
			t.Fatalf("request after the others were answered got %x", sent[len(sent)-1])
		}
	})
}

// startStreams sends a StartStreamsRequest for mt on testChID.
func startStreams(h *Handler, mt MediaType) {
	pdu := make([]byte, 2+1+26)
	pdu[0], pdu[1] = protoVersion, msgStartStreamsRequest
	mt.marshal(pdu[3:29])
	h.ProcessDevPDU(testChID, pdu)
}

// TestStartStreamsFrameRate checks the frame rate passed to the browser:
// the numerator over the denominator, or 30 when that is not positive.
func TestStartStreamsFrameRate(t *testing.T) {
	tests := []struct {
		num, denom uint32
		want       int
	}{
		{60, 2, 30}, {30000, 1001, 29}, {0, 1, 30}, {25, 0, 30}, {7, 1, 7},
	}
	for _, tt := range tests {
		h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
		fps := -1
		h.OnStartCapture(func(_, _, f int) { fps = f })
		startStreams(h, MediaType{Format: FormatH264, Width: 2, Height: 2, FPSNum: tt.num, FPSDenom: tt.denom})
		if fps != tt.want {
			t.Errorf("%d/%d frames per second: got %d, want %d", tt.num, tt.denom, fps, tt.want)
		}
	}
}

// TestCurrentMediaTypeAfterStart checks that the server's chosen media
// type, every field distinct, is reported back byte for byte.
func TestCurrentMediaTypeAfterStart(t *testing.T) {
	var sent [][]byte
	h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
	h.SetDevSendFn(testChID, testSendFn(&sent))
	startStreams(h, MediaType{Format: 0xF0, Width: 0x11, Height: 0x22, FPSNum: 0x33, FPSDenom: 0x44,
		PARNum: 0x55, PARDenom: 0x66, Flags: 0x0E})
	sent = sent[:0]
	h.ProcessDevPDU(testChID, []byte{protoVersion, msgCurrentMediaTypeReq})
	want := []byte{protoVersion, msgCurrentMediaTypeResp, 0xF0,
		0x11, 0, 0, 0, 0x22, 0, 0, 0, 0x33, 0, 0, 0, 0x44, 0, 0, 0, 0x55, 0, 0, 0, 0x66, 0, 0, 0, 0x0E}
	if len(sent) != 1 || !bytes.Equal(sent[0], want) {
		t.Fatalf("current media type = %x, want %x", sent, want)
	}
}

// TestStopDropsQueuedFrames checks that stopping the streams drops frames
// still queued, so a later request waits for a new one.
func TestStopDropsQueuedFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sent [][]byte
		h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
		t.Cleanup(h.Stop)
		h.SetDevSendFn(testChID, testSendFn(&sent))
		h.SendSample([]byte{0x01})
		h.ProcessDevPDU(testChID, []byte{protoVersion, msgStopStreamsRequest})
		sent = sent[:0]
		h.ProcessDevPDU(testChID, []byte{protoVersion, msgSampleRequest, 0})
		synctest.Wait()
		if len(sent) != 0 {
			t.Fatalf("answered with a frame from before the stop: %x", sent)
		}
		h.SendSample([]byte{0x02})
		synctest.Wait()
		if len(sent) != 1 || !bytes.Equal(sent[0], []byte{protoVersion, msgSampleResponse, 0, 0x02}) {
			t.Fatalf("got %x, want the new frame", sent)
		}
	})
}

// TestStopEndsCapture checks that Stop tells the browser to stop only
// while the server is streaming.
func TestStopEndsCapture(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
		stops := 0
		h.OnStopCapture(func() { stops++ })
		if streaming {
			startStreams(h, MediaType{Format: FormatH264, Width: 2, Height: 2, FPSNum: 30, FPSDenom: 1})
		}
		h.Stop()
		h.Stop()
		if want := map[bool]int{false: 0, true: 1}[streaming]; stops != want {
			t.Errorf("streaming %v: %d stop calls, want %d", streaming, stops, want)
		}
	}
}

// startStreamsOn sends a Start Streams Request on chID.
func startStreamsOn(h *Handler, chID uint32) {
	pdu := make([]byte, 2+1+26)
	pdu[0], pdu[1] = protoVersion, msgStartStreamsRequest
	mt := MediaType{Format: FormatH264, Width: 640, Height: 480, FPSNum: 15, FPSDenom: 1, PARNum: 1, PARDenom: 1, Flags: 0x01}
	mt.marshal(pdu[3:29])
	h.ProcessDevPDU(chID, pdu)
}

// samples returns the sample responses in sent as their stream index
// followed by the frame.
func samples(sent [][]byte) [][]byte {
	var out [][]byte
	for _, data := range sent {
		if len(data) > 2 && data[1] == msgSampleResponse {
			out = append(out, data[2:])
		}
	}
	return out
}

// TestDevChannelClosed closes device channels with sample requests
// waiting. Each frame is sent while no new request exists, so only a
// request that outlived its channel could take it. Closing a device
// channel that is not streaming keeps capture and the streaming
// channel's requests; closing the streaming one stops capture once and
// drops the queued frames; and a request on a recycled ID gets the first
// new frame. A cancelled request and the next frame can both be ready at
// once, so the check runs 64 times.
func TestDevChannelClosed(t *testing.T) {
	for range 64 {
		synctest.Test(t, checkDevChannelClosed)
	}
}

// checkDevChannelClosed runs TestDevChannelClosed's steps once.
func checkDevChannelClosed(t *testing.T) {
	h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
	t.Cleanup(h.Stop)
	var stops int
	h.OnStopCapture(func() { stops++ })
	var sentA, sentB, sentA2 [][]byte
	h.SetDevSendFn(4, testSendFn(&sentA))
	h.SetDevSendFn(5, testSendFn(&sentB))
	startStreamsOn(h, 4)

	h.ProcessDevPDU(5, []byte{protoVersion, msgSampleRequest, 3})
	synctest.Wait()
	h.DevChannelClosed(5)
	h.SendSample([]byte{0x11})
	synctest.Wait()
	h.ProcessDevPDU(4, []byte{protoVersion, msgSampleRequest, 7})
	synctest.Wait()
	if got := samples(sentA); len(got) != 1 || !bytes.Equal(got[0], []byte{7, 0x11}) {
		t.Errorf("streaming channel got %x after another channel closed, want [07 11]", got)
	}
	if len(samples(sentB)) != 0 || stops != 0 {
		t.Errorf("closing a channel that was not streaming sent %d samples and stopped capture %d times", len(samples(sentB)), stops)
	}

	h.ProcessDevPDU(4, []byte{protoVersion, msgSampleRequest, 8})
	synctest.Wait()
	h.DevChannelClosed(4)
	if stops != 1 {
		t.Errorf("closing the streaming channel stopped capture %d times, want once", stops)
	}
	h.SetDevSendFn(4, testSendFn(&sentA2))
	startStreamsOn(h, 4)
	h.SendSample([]byte{0x55})
	synctest.Wait()
	h.ProcessDevPDU(4, []byte{protoVersion, msgSampleRequest, 9})
	synctest.Wait()
	if got := samples(sentA2); len(got) != 1 || !bytes.Equal(got[0], []byte{9, 0x55}) {
		t.Errorf("recycled channel got %x, want the new request's [09 55]", got)
	}
	if len(samples(sentA)) != 1 || stops != 1 {
		t.Errorf("old channel sent %d samples and capture stopped %d times", len(samples(sentA)), stops)
	}
}

// TestDevChannelClosedDropsQueuedFrames queues a frame on the streaming
// channel and closes it. A request on the reopened channel gets the
// first frame sent after it, not the stale one.
func TestDevChannelClosedDropsQueuedFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
		t.Cleanup(h.Stop)
		var sent [][]byte
		h.SetDevSendFn(6, func([]byte) error { return nil })
		startStreamsOn(h, 6)
		h.SendSample([]byte{0x33})
		h.DevChannelClosed(6)
		h.SetDevSendFn(6, testSendFn(&sent))
		startStreamsOn(h, 6)
		h.ProcessDevPDU(6, []byte{protoVersion, msgSampleRequest, 9})
		synctest.Wait()
		h.SendSample([]byte{0x55})
		synctest.Wait()
		if got := samples(sent); len(got) != 1 || !bytes.Equal(got[0], []byte{9, 0x55}) {
			t.Errorf("reopened channel got %x, want [09 55]", got)
		}
	})
}

// TestSampleRequestOnClosedChannel sends a sample request on a device
// channel that has closed. It is dropped without a panic or a response.
func TestSampleRequestOnClosedChannel(t *testing.T) {
	var sent [][]byte
	h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
	h.SetDevSendFn(4, testSendFn(&sent))
	h.DevChannelClosed(4)
	panicked := func() (v any) {
		defer func() { v = recover() }()
		h.ProcessDevPDU(4, []byte{protoVersion, msgSampleRequest, 0})
		return nil
	}()
	if panicked != nil {
		// The handler's lock may still be held, so Stop could hang.
		t.Fatalf("sample request on a closed channel panicked: %v", panicked)
	}
	h.SendSample([]byte{0x11})
	h.Stop()
	if len(sent) != 0 {
		t.Errorf("closed channel sent %x", sent)
	}
}

// TestCloseAfterDroppedRequest fills the waiting sample requests past
// their limit on one channel, so the last is dropped, and closes it.
// The close returns once the waiting requests end.
func TestCloseAfterDroppedRequest(t *testing.T) {
	h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
	t.Cleanup(h.Stop)
	h.SetDevSendFn(4, func([]byte) error { return nil })
	for range maxPendingSamples + 1 {
		h.ProcessDevPDU(4, []byte{protoVersion, msgSampleRequest, 0})
	}
	closed := make(chan struct{})
	go func() {
		h.DevChannelClosed(4)
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("closing the channel still waits for a dropped request")
	}
}

// TestDevChannelClosedWaitsForNewRequests closes a device channel right
// after a sample request, before its worker may have started waiting,
// and reopens the ID. A frame sent before the new channel asks for one
// stays queued: the old request cannot send it through the new channel.
// Whether the old worker had started varies, so the check runs 64 times.
func TestDevChannelClosedWaitsForNewRequests(t *testing.T) {
	for range 64 {
		synctest.Test(t, func(t *testing.T) {
			h := NewHandler(slog.New(slog.DiscardHandler), "Test Camera")
			t.Cleanup(h.Stop)
			var sent [][]byte
			h.SetDevSendFn(4, func([]byte) error { return nil })
			startStreamsOn(h, 4)
			h.ProcessDevPDU(4, []byte{protoVersion, msgSampleRequest, 7})
			h.DevChannelClosed(4)
			h.SetDevSendFn(4, testSendFn(&sent))
			startStreamsOn(h, 4)
			h.SendSample([]byte{0x55})
			synctest.Wait()
			if got := samples(sent); len(got) != 0 {
				t.Fatalf("the closed channel's request sent %x through the reopened one", got)
			}
		})
	}
}
