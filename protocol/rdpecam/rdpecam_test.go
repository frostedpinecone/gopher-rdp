package rdpecam

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"testing"
	"testing/synctest"
)

const testChID = 1

// testSendFn records a copy before the handler reuses its send buffer.
func testSendFn(devSent *[][]byte) func([]byte) error {
	return func(data []byte) error {
		*devSent = append(*devSent, bytes.Clone(data))
		return nil
	}
}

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
}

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
}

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
