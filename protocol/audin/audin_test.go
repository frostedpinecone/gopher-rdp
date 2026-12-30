package audin

import (
	"bytes"
	"encoding/binary"
	"errors"
	"log/slog"
	"math"
	"runtime"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// buildPCMFormat creates a PCM AUDIO_FORMAT for testing.
func buildPCMFormat(channels uint16, rate uint32, bits uint16) AudioFormat {
	return AudioFormat{
		Tag:            WaveFormatPCM,
		Channels:       channels,
		SamplesPerSec:  rate,
		AvgBytesPerSec: rate * uint32(channels) * uint32(bits/8),
		BlockAlign:     channels * (bits / 8),
		BitsPerSample:  bits,
	}
}

// TestEncodeDecodeAudioFormat round-trips PCM format fields.
func TestEncodeDecodeAudioFormat(t *testing.T) {
	tests := []struct {
		name string
		fmt  AudioFormat
	}{
		{"PCM mono 8kHz 8-bit", buildPCMFormat(1, 8000, 8)},
		{"PCM mono 8kHz 16-bit", buildPCMFormat(1, 8000, 16)},
		{"PCM stereo 44100Hz 16-bit", buildPCMFormat(2, 44100, 16)},
		{"PCM mono 48kHz 16-bit", buildPCMFormat(1, 48000, 16)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf := make([]byte, audioFormatFixedSize)
			encodeAudioFormat(buf, 0, &tt.fmt)

			got, consumed, err := decodeAudioFormat(buf, 0)
			if err != nil {
				t.Fatalf("decodeAudioFormat: %v", err)
			}
			if consumed != audioFormatFixedSize {
				t.Errorf("consumed = %d, want %d", consumed, audioFormatFixedSize)
			}
			if got.Tag != tt.fmt.Tag {
				t.Errorf("Tag = 0x%04X, want 0x%04X", got.Tag, tt.fmt.Tag)
			}
			if got.SamplesPerSec != tt.fmt.SamplesPerSec {
				t.Errorf("SamplesPerSec = %d, want %d", got.SamplesPerSec, tt.fmt.SamplesPerSec)
			}
			if got.BitsPerSample != tt.fmt.BitsPerSample {
				t.Errorf("BitsPerSample = %d, want %d", got.BitsPerSample, tt.fmt.BitsPerSample)
			}
			if got.Channels != tt.fmt.Channels {
				t.Errorf("Channels = %d, want %d", got.Channels, tt.fmt.Channels)
			}
		})
	}
}

// TestDecodeAudioFormat_TooShort rejects truncated headers.
func TestDecodeAudioFormat_TooShort(t *testing.T) {
	_, _, err := decodeAudioFormat([]byte{0x01, 0x02}, 0)
	if err == nil {
		t.Fatal("expected error for short input")
	}
}

// buildVersionPDU creates a MSG_SNDIN_VERSION PDU.
func buildVersionPDU(version uint32) []byte {
	buf := make([]byte, 5)
	buf[0] = MsgVersion
	binary.LittleEndian.PutUint32(buf[1:5], version)
	return buf
}

// buildFormatsPDU creates a MSG_SNDIN_FORMATS PDU with the given formats.
func buildFormatsPDU(formats []AudioFormat) []byte {
	fmtSize := 0
	for i := range formats {
		fmtSize += audioFormatFixedSize + len(formats[i].ExtraData)
	}
	buf := make([]byte, 1+8+fmtSize)
	buf[0] = MsgFormats
	binary.LittleEndian.PutUint32(buf[1:5], uint32(len(formats)))
	binary.LittleEndian.PutUint32(buf[5:9], uint32(8+fmtSize))
	off := 9
	for i := range formats {
		off += encodeAudioFormat(buf, off, &formats[i])
	}
	return buf
}

// buildOpenPDU creates a MSG_SNDIN_OPEN PDU.
func buildOpenPDU(framesPerPacket, formatIdx uint32) []byte {
	buf := make([]byte, 9)
	buf[0] = MsgOpen
	binary.LittleEndian.PutUint32(buf[1:5], framesPerPacket)
	binary.LittleEndian.PutUint32(buf[5:9], formatIdx)
	return buf
}

// buildFormatChangePDU creates a MSG_SNDIN_FORMATCHANGE PDU.
func buildFormatChangePDU(formatIdx uint32) []byte {
	buf := make([]byte, 5)
	buf[0] = MsgFormatChange
	binary.LittleEndian.PutUint32(buf[1:5], formatIdx)
	return buf
}

// TestVersionExchange checks the negotiated protocol version.
func TestVersionExchange(t *testing.T) {
	var sent []byte
	h := NewHandler(func(data []byte) error {
		sent = make([]byte, len(data))
		copy(sent, data)
		return nil
	}, slog.New(slog.DiscardHandler))

	// Server sends version 2, client should echo it back (max 2)
	h.ProcessPDU(buildVersionPDU(2))

	if sent == nil {
		t.Fatal("no response sent")
	}
	if len(sent) < 5 {
		t.Fatalf("response too short: %d", len(sent))
	}
	if sent[0] != MsgVersion {
		t.Errorf("response type = 0x%02X, want 0x%02X", sent[0], MsgVersion)
	}
	ver := binary.LittleEndian.Uint32(sent[1:5])
	if ver != 2 {
		t.Errorf("response version = %d, want 2", ver)
	}
}

// TestFormatNegotiation_FilterUnsupported excludes unknown tags.
func TestFormatNegotiation_FilterUnsupported(t *testing.T) {
	var sent []byte
	h := NewHandler(func(data []byte) error {
		sent = make([]byte, len(data))
		copy(sent, data)
		return nil
	}, slog.New(slog.DiscardHandler))

	// Server offers PCM + an unsupported format (tag=0x0006 ALAW).
	// Only PCM should be accepted; ALAW is not in our supported set.
	pcm := buildPCMFormat(1, 8000, 16)
	alaw := AudioFormat{Tag: 0x0006, Channels: 1, SamplesPerSec: 8000, AvgBytesPerSec: 8000, BlockAlign: 1, BitsPerSample: 8}
	h.ProcessPDU(buildFormatsPDU([]AudioFormat{pcm, alaw}))

	if sent == nil {
		t.Fatal("no response sent")
	}
	if sent[0] != MsgFormats {
		t.Errorf("response type = 0x%02X, want 0x%02X", sent[0], MsgFormats)
	}
	numFmt := binary.LittleEndian.Uint32(sent[1:5])
	if numFmt != 1 {
		t.Errorf("numFormats = %d, want 1", numFmt)
	}
}

// TestFormatNegotiation_AcceptsADPCM checks MS preference over IMA.
func TestFormatNegotiation_AcceptsADPCM(t *testing.T) {
	var sent []byte
	h := NewHandler(func(data []byte) error {
		sent = make([]byte, len(data))
		copy(sent, data)
		return nil
	}, slog.New(slog.DiscardHandler))

	// Server offers PCM + IMA ADPCM + MS-ADPCM — IMA should be dropped
	// because MS-ADPCM is available (better quality at comparable bitrate).
	pcm := buildPCMFormat(1, 8000, 16)
	ima := AudioFormat{Tag: WaveFormatIMAADPCM, Channels: 1, SamplesPerSec: 8000, AvgBytesPerSec: 4064, BlockAlign: 256, BitsPerSample: 4, ExtraData: []byte{0xF9, 0x01}}              // samplesPerBlock=505
	msadpcm := AudioFormat{Tag: WaveFormatADPCM, Channels: 1, SamplesPerSec: 8000, AvgBytesPerSec: 4096, BlockAlign: 256, BitsPerSample: 4, ExtraData: []byte{0xF4, 0x01, 0x07, 0x00}} // samplesPerBlock=500, 7 coeffs
	h.ProcessPDU(buildFormatsPDU([]AudioFormat{pcm, ima, msadpcm}))

	if sent == nil {
		t.Fatal("no response sent")
	}
	numFmt := binary.LittleEndian.Uint32(sent[1:5])
	if numFmt != 2 {
		t.Errorf("numFormats = %d, want 2 (PCM + MS-ADPCM, IMA dropped)", numFmt)
	}
}

// TestFormatNegotiation_NoSupported checks the empty format reply.
func TestFormatNegotiation_NoSupported(t *testing.T) {
	var sent []byte
	h := NewHandler(func(data []byte) error {
		sent = make([]byte, len(data))
		copy(sent, data)
		return nil
	}, slog.New(slog.DiscardHandler))

	alaw := AudioFormat{Tag: 0x0006, Channels: 1, SamplesPerSec: 8000, AvgBytesPerSec: 8000, BlockAlign: 1, BitsPerSample: 8}
	h.ProcessPDU(buildFormatsPDU([]AudioFormat{alaw}))

	if sent == nil {
		t.Fatal("no response sent")
	}
	numFmt := binary.LittleEndian.Uint32(sent[1:5])
	if numFmt != 0 {
		t.Errorf("numFormats = %d, want 0", numFmt)
	}
}

// TestCaptureNegotiation replaces a working stream. Previously a short
// offer or failed formats reply still let the next Open start recording.
func TestCaptureNegotiation(t *testing.T) {
	pcm := buildPCMFormat(1, 8000, 16)
	offer := buildFormatsPDU([]AudioFormat{pcm})
	short := bytes.Clone(offer)
	short[1] = 2
	extra := bytes.Clone(offer)
	extra[len(extra)-2] = 1
	bad := pcm
	bad.BlockAlign = 1
	for _, tc := range []struct {
		name string
		pdu  []byte
		fail byte
		want []byte
	}{
		{"short header", offer[:5], 0, nil},
		{"missing entry", short, 0, nil},
		{"missing extension", extra, 0, nil},
		{"bad alignment", buildFormatsPDU([]AudioFormat{bad}), 0, []byte{5, 2}},
		{"announcement failed", offer, MsgDataIncoming, []byte{5}},
		{"formats failed", offer, MsgFormats, []byte{5, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent []byte
			var opens, stops int
			var fail byte
			h := NewHandler(func(data []byte) error {
				sent = append(sent, data[0])
				if data[0] == fail {
					return errors.New("scripted negotiation failure")
				}
				return nil
			}, slog.New(slog.DiscardHandler))
			h.OnOpen(func(AudioFormat) { opens++ })
			h.OnClose(func() { stops++ })
			open := buildOpenPDU(2, 0)
			h.ProcessPDU(offer)
			h.ProcessPDU(open)
			if opens != 1 || !h.Recording() || !bytes.Equal(sent, []byte{5, 2, 4, 7}) {
				t.Fatalf("initial capture: opens %d, writes %x", opens, sent)
			}
			sent, fail = nil, tc.fail
			h.ProcessPDU(tc.pdu)
			fail = 0
			h.ProcessPDU(open)
			if err := h.SendAudioData([]byte{1, 2, 3, 4}); err != nil {
				t.Fatal(err)
			}
			if opens != 1 || stops != 1 || h.Recording() || len(h.clientFormats) != 0 || !bytes.Equal(sent, tc.want) {
				t.Errorf("failed exchange: opens %d, stops %d, formats %d, writes %x", opens, stops, len(h.clientFormats), sent)
			}
			sent = nil
			h.ProcessPDU(offer)
			h.ProcessPDU(open)
			if opens != 2 || !h.Recording() || !bytes.Equal(sent, []byte{5, 2, 4, 7}) {
				t.Errorf("capture retry: opens %d, writes %x", opens, sent)
			}
		})
	}
}

// TestCapturePCMLayout checks both the index and the reply after filtering
// invalid geometry, including products that wrap to plausible wire values.
func TestCapturePCMLayout(t *testing.T) {
	good := buildPCMFormat(2, 48000, 16)
	wide := good
	wide.Channels += 1 << 15 // same alignment if computed in 16 bits
	badRate := good
	badRate.AvgBytesPerSec--
	var reply []byte
	h := NewHandler(func(data []byte) error {
		reply = bytes.Clone(data)
		return nil
	}, slog.New(slog.DiscardHandler))
	h.ProcessPDU(buildFormatsPDU([]AudioFormat{
		buildPCMFormat(0, 48000, 16), buildPCMFormat(1, 0, 16), buildPCMFormat(1, 8000, 0),
		buildPCMFormat(1, 8000, 12), wide,
		buildPCMFormat(2, 1<<30+48000, 16), badRate, good,
	}))
	if len(reply) != 27 || reply[0] != MsgFormats || binary.LittleEndian.Uint32(reply[1:]) != 1 ||
		!bytes.Equal(reply[9:], buildFormatsPDU([]AudioFormat{good})[9:]) {
		t.Fatalf("expected just stereo 48 kHz, reply %x", reply)
	}
	h.ProcessPDU(buildOpenPDU(1, 0))
	if f := h.ActiveFormat(); !h.Recording() || f.SamplesPerSec != 48000 || f.Channels != 2 {
		t.Fatalf("capture index zero: %+v", f)
	}
}

// TestOpenAndRecording checks open callbacks and reply order.
func TestOpenAndRecording(t *testing.T) {
	var sentPDUs [][]byte
	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sentPDUs = append(sentPDUs, cp)
		return nil
	}, slog.New(slog.DiscardHandler))

	var openedFmt AudioFormat
	h.OnOpen(func(f AudioFormat) {
		openedFmt = f
	})

	// Negotiate formats
	pcm := buildPCMFormat(1, 44100, 16)
	h.ProcessPDU(buildFormatsPDU([]AudioFormat{pcm}))
	sentPDUs = sentPDUs[:0] // clear formats response

	// Open
	h.ProcessPDU(buildOpenPDU(1024, 0))

	if !h.Recording() {
		t.Error("expected recording=true after open")
	}
	if openedFmt.SamplesPerSec != 44100 {
		t.Errorf("opened format rate = %d, want 44100", openedFmt.SamplesPerSec)
	}

	// Should have sent OPEN_REPLY then FORMAT_CHANGE.
	if len(sentPDUs) < 2 {
		t.Fatalf("expected 2 PDUs (OPEN_REPLY + FORMAT_CHANGE), got %d", len(sentPDUs))
	}
	reply := sentPDUs[0]
	if reply[0] != MsgOpenReply {
		t.Errorf("first PDU type = 0x%02X, want 0x%02X (OPEN_REPLY)", reply[0], MsgOpenReply)
	}
	fmtChange := sentPDUs[1]
	if fmtChange[0] != MsgFormatChange {
		t.Errorf("second PDU type = 0x%02X, want 0x%02X (FORMAT_CHANGE)", fmtChange[0], MsgFormatChange)
	}
}

// TestAudioOpenReplies fails each reply in turn. Both failures used to
// start recording and let the callback send a packet.
func TestAudioOpenReplies(t *testing.T) {
	for _, fail := range []byte{MsgOpenReply, MsgFormatChange} {
		h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler))
		h.ProcessPDU(buildFormatsPDU([]AudioFormat{buildPCMFormat(1, 8000, 16)}))
		var sent [][]byte
		var opens int
		h.OnOpen(func(f AudioFormat) {
			opens++
			if !h.Recording() || h.ActiveFormat().SamplesPerSec != 8000 || f.SamplesPerSec != 8000 {
				t.Error("recording not ready in open callback")
			}
			if err := h.SendAudioData([]byte{1, 2, 3, 4}); err != nil {
				t.Fatal(err)
			}
		})
		retry := false
		h.SetSendFn(func(data []byte) error {
			sent = append(sent, bytes.Clone(data))
			if data[0] == MsgOpenReply || data[0] == MsgFormatChange {
				if h.Recording() {
					t.Errorf("recording already active during reply %d", data[0])
				}
				if !retry && data[0] == fail {
					return errors.New("scripted reply failure")
				}
			}
			return nil
		})
		open := buildOpenPDU(2, 0)
		h.ProcessPDU(open)
		if err := h.SendAudioData([]byte{5, 6, 7, 8}); err != nil {
			t.Fatal(err)
		}
		want := [][]byte{{4, 0, 0, 0, 0}, {7, 0, 0, 0, 0}, {5}, {6, 1, 2, 3, 4}}
		n := 1
		if fail == MsgFormatChange {
			n++
		}
		if h.Recording() || opens != 0 || !slices.EqualFunc(sent, want[:n], bytes.Equal) {
			t.Errorf("failed reply %d: opens %d, recording %t, writes %x", fail, opens, h.Recording(), sent)
		}
		retry, sent = true, nil
		h.ProcessPDU(open)
		if !h.Recording() || opens != 1 || !slices.EqualFunc(sent, want, bytes.Equal) {
			t.Errorf("retry after %d: opens %d, recording %t, writes %x", fail, opens, h.Recording(), sent)
		}
	}
}

// TestIdleFormatChange used to get two extra capture callbacks, one
// before the opening handshake and another after Stop.
func TestIdleFormatChange(t *testing.T) {
	var sent []byte
	h := NewHandler(func(data []byte) error {
		sent = append(sent, data[0])
		return nil
	}, slog.New(slog.DiscardHandler))
	h.ProcessPDU(buildFormatsPDU([]AudioFormat{buildPCMFormat(1, 8000, 16), buildPCMFormat(2, 16000, 16)}))
	var rates []uint32
	h.OnOpen(func(f AudioFormat) { rates = append(rates, f.SamplesPerSec) })
	sent = nil
	h.ProcessPDU(buildFormatChangePDU(1))
	h.ProcessPDU(buildOpenPDU(2, 0))
	h.Stop()
	h.ProcessPDU(buildFormatChangePDU(1))
	if h.Recording() || !slices.Equal(rates, []uint32{8000}) || !bytes.Equal(sent, []byte{4, 7}) {
		t.Errorf("idle change: rates %v, recording %t, writes %x", rates, h.Recording(), sent)
	}
}

// TestFailedFormatChange preserves a split IMA block if the server never
// received the new format index. The old handler silently switched to PCM.
func TestFailedFormatChange(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler))
	ima := AudioFormat{Tag: WaveFormatIMAADPCM, Channels: 1, SamplesPerSec: 8000,
		BlockAlign: 5, BitsPerSample: 4, ExtraData: []byte{3, 0}}
	h.ProcessPDU(buildFormatsPDU([]AudioFormat{ima, buildPCMFormat(2, 16000, 16)}))
	h.ProcessPDU(buildOpenPDU(3, 0))
	if !h.Recording() || h.ActiveFormat().SamplesPerSec != 8000 {
		t.Fatal("IMA format did not open")
	}
	var sent [][]byte
	changes := 0
	h.OnOpen(func(AudioFormat) { changes++ })
	h.SetSendFn(func(data []byte) error {
		sent = append(sent, bytes.Clone(data))
		if data[0] == MsgFormatChange {
			return errors.New("scripted confirmation failure")
		}
		return nil
	})
	if err := h.SendAudioData([]byte{42, 0, 0}); err != nil || len(sent) != 0 {
		t.Fatalf("partial IMA block: %x, err %v", sent, err)
	}
	h.ProcessPDU(buildFormatChangePDU(1))
	if err := h.SendAudioData([]byte{0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if changes != 0 || h.ActiveFormat().SamplesPerSec != 8000 || len(sent) != 3 ||
		!bytes.Equal(sent[0], []byte{7, 1, 0, 0, 0}) || !bytes.Equal(sent[1], []byte{5}) ||
		len(sent[2]) != 6 || !bytes.HasPrefix(sent[2], []byte{6, 42, 0}) {
		t.Errorf("failed change: callbacks %d, format %+v, writes %x", changes, h.ActiveFormat(), sent)
	}
}

// TestSendAudioData checks the announcement and PCM payload.
func TestSendAudioData(t *testing.T) {
	var sentPDUs [][]byte
	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sentPDUs = append(sentPDUs, cp)
		return nil
	}, slog.New(slog.DiscardHandler))

	// Not recording — should be no-op
	if err := h.SendAudioData([]byte{0x01, 0x02}); err != nil {
		t.Fatalf("SendAudioData: %v", err)
	}
	if len(sentPDUs) != 0 {
		t.Error("expected no PDUs when not recording")
	}

	// Set up recording
	pcm := buildPCMFormat(1, 8000, 16)
	h.ProcessPDU(buildFormatsPDU([]AudioFormat{pcm}))
	h.ProcessPDU(buildOpenPDU(2, 0))
	sentPDUs = sentPDUs[:0]

	// Send audio data
	audio := []byte{0xAA, 0xBB, 0xCC, 0xDD}
	if err := h.SendAudioData(audio); err != nil {
		t.Fatalf("SendAudioData: %v", err)
	}

	if len(sentPDUs) != 2 {
		t.Fatalf("expected 2 PDUs (DATA_INCOMING + DATA), got %d", len(sentPDUs))
	}

	// DATA_INCOMING
	if sentPDUs[0][0] != MsgDataIncoming {
		t.Errorf("first PDU type = 0x%02X, want 0x%02X", sentPDUs[0][0], MsgDataIncoming)
	}

	// DATA
	if sentPDUs[1][0] != MsgData {
		t.Errorf("second PDU type = 0x%02X, want 0x%02X", sentPDUs[1][0], MsgData)
	}
	if len(sentPDUs[1]) != 1+len(audio) {
		t.Errorf("DATA PDU len = %d, want %d", len(sentPDUs[1]), 1+len(audio))
	}
	for i, b := range audio {
		if sentPDUs[1][1+i] != b {
			t.Errorf("DATA[%d] = 0x%02X, want 0x%02X", i, sentPDUs[1][1+i], b)
		}
	}
}

// TestPCMPacketPartitions sends the same four frames with every possible
// set of byte boundaries, including cuts inside a sample or stereo pair.
func TestPCMPacketPartitions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		format AudioFormat
		audio  []byte
	}{
		{"mono", buildPCMFormat(1, 8000, 16), []byte{1, 2, 3, 4, 5, 6, 7, 8}},
		{"stereo", buildPCMFormat(2, 44100, 16), []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}},
		{"silence", buildPCMFormat(2, 8000, 8), bytes.Repeat([]byte{128}, 8)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent [][]byte
			h := NewHandler(func(data []byte) error {
				sent = append(sent, bytes.Clone(data))
				return nil
			}, slog.New(slog.DiscardHandler))
			h.ProcessPDU(buildFormatsPDU([]AudioFormat{tc.format}))
			h.ProcessPDU(buildOpenPDU(2, 0))
			if !h.Recording() || h.ActiveFormat().BlockAlign != tc.format.BlockAlign {
				t.Fatal("PCM format did not open")
			}
			half := len(tc.audio) / 2
			want := [][]byte{{5}, append([]byte{6}, tc.audio[:half]...), {5}, append([]byte{6}, tc.audio[half:]...)}
			for cuts := range 1 << (len(tc.audio) - 1) {
				sent = sent[:0]
				start := 0
				for end := 1; end <= len(tc.audio); end++ {
					if end != len(tc.audio) && cuts&(1<<(end-1)) == 0 {
						continue
					}
					if err := h.SendAudioData(tc.audio[start:end]); err != nil {
						t.Fatal(err)
					}
					if !slices.EqualFunc(sent, want[:2*(end/half)], bytes.Equal) {
						t.Fatalf("cuts %b, after byte %d: sent %x, want %x", cuts, end, sent, want[:2*(end/half)])
					}
					start = end
				}
			}
		})
	}
}

// TestPCMPacketLimits rejects empty and oversized packets before any
// success reply. A format change must check the size at the new width.
func TestPCMPacketLimits(t *testing.T) {
	var sent []byte
	h := NewHandler(func(data []byte) error {
		sent = append(sent, data[0])
		return nil
	}, slog.New(slog.DiscardHandler))
	h.ProcessPDU(buildFormatsPDU([]AudioFormat{buildPCMFormat(1, 8000, 8), buildPCMFormat(2, 48000, 16)}))
	if !bytes.Equal(sent, []byte{5, 2}) || len(h.clientFormats) != 2 {
		t.Fatalf("initial formats: %x", sent)
	}
	var opens int
	h.OnOpen(func(AudioFormat) { opens++ })
	sent = nil
	for _, frames := range []uint32{0, 1<<18 + 1, 1<<30 + 1, math.MaxUint32} {
		h.ProcessPDU(buildOpenPDU(frames, 1))
		if h.Recording() || opens != 0 || len(sent) != 0 {
			t.Errorf("accepted %d stereo frames: callbacks %d, messages %x", frames, opens, sent)
		}
		h.Stop()
		opens, sent = 0, nil
	}
	h.ProcessPDU(buildOpenPDU(1<<20, 0))
	if opens != 1 || !h.Recording() || !bytes.Equal(sent, []byte{4, 7}) {
		t.Fatalf("failed to open a 1 MiB packet: callbacks %d, messages %x", opens, sent)
	}
	sent = nil
	h.ProcessPDU(buildFormatChangePDU(1))
	if opens != 1 || len(sent) != 0 || h.ActiveFormat().BlockAlign != 1 {
		t.Errorf("oversized format change: callbacks %d, messages %x, format %+v", opens, sent, h.ActiveFormat())
	}
}

// TestPCMPacketBoundary keeps a split sample across a failed change,
// discards it on success and forgets the old packet size on a new Open.
func TestPCMPacketBoundary(t *testing.T) {
	var sent [][]byte
	var fail bool
	h := NewHandler(func(data []byte) error {
		sent = append(sent, bytes.Clone(data))
		if fail && data[0] == MsgFormatChange {
			return errors.New("scripted change failure")
		}
		return nil
	}, slog.New(slog.DiscardHandler))
	h.ProcessPDU(buildFormatsPDU([]AudioFormat{buildPCMFormat(1, 8000, 16), buildPCMFormat(2, 16000, 16)}))
	h.ProcessPDU(buildOpenPDU(2, 0))
	if !h.Recording() {
		t.Fatal("initial format did not open")
	}
	send := func(data ...byte) {
		t.Helper()
		if err := h.SendAudioData(data); err != nil {
			t.Fatal(err)
		}
	}
	sent = nil
	send(1, 2, 3)
	fail = true
	h.ProcessPDU(buildFormatChangePDU(1))
	fail = false
	send(4, 0xff)
	h.ProcessPDU(buildFormatChangePDU(1))
	send(5, 6, 7, 8)
	send(9, 10, 11, 12, 0xff)
	h.Stop()
	h.ProcessPDU(buildOpenPDU(1, 0))
	send(13, 14)
	want := [][]byte{
		{7, 1, 0, 0, 0}, {5}, {6, 1, 2, 3, 4},
		{7, 1, 0, 0, 0}, {5}, {6, 5, 6, 7, 8, 9, 10, 11, 12},
		{4, 0, 0, 0, 0}, {7, 0, 0, 0, 0}, {5}, {6, 13, 14},
	}
	if !slices.EqualFunc(sent, want, bytes.Equal) {
		t.Fatalf("across format changes and stop: sent %x, want %x", sent, want)
	}
}

// TestPCMPacketWriteFailure stops a batch at the first failed announcement
// or payload and returns the transport error to the caller.
func TestPCMPacketWriteFailure(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler))
	h.ProcessPDU(buildFormatsPDU([]AudioFormat{buildPCMFormat(1, 8000, 16)}))
	h.ProcessPDU(buildOpenPDU(2, 0))
	failure := errors.New("scripted transport failure")
	for _, failAt := range []int{3, 4} {
		var sent [][]byte
		h.SetSendFn(func(data []byte) error {
			sent = append(sent, bytes.Clone(data))
			if len(sent) == failAt {
				return failure
			}
			return nil
		})
		err := h.SendAudioData([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12})
		want := [][]byte{{5}, {6, 1, 2, 3, 4}, {5}, {6, 5, 6, 7, 8}}
		if !errors.Is(err, failure) || !slices.EqualFunc(sent, want[:failAt], bytes.Equal) {
			t.Errorf("failed write %d: sent %x, err %v", failAt, sent, err)
		}
	}
}

// TestSendAudioData_EmptyNoop expects no packets for empty PCM.
func TestSendAudioData_EmptyNoop(t *testing.T) {
	h := NewHandler(func([]byte) error {
		t.Fatal("should not send for empty data")
		return nil
	}, slog.New(slog.DiscardHandler))

	h.recording.Store(&recording{})
	if err := h.SendAudioData(nil); err != nil {
		t.Fatalf("SendAudioData(nil): %v", err)
	}
	if err := h.SendAudioData([]byte{}); err != nil {
		t.Fatalf("SendAudioData(empty): %v", err)
	}
}

// TestFormatChange checks the callback after a format switch.
func TestFormatChange(t *testing.T) {
	var sentPDUs [][]byte
	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sentPDUs = append(sentPDUs, cp)
		return nil
	}, slog.New(slog.DiscardHandler))

	var lastFmt AudioFormat
	h.OnOpen(func(f AudioFormat) {
		lastFmt = f
	})

	// Negotiate two PCM formats
	pcm8k := buildPCMFormat(1, 8000, 16)
	pcm44k := buildPCMFormat(2, 44100, 16)
	h.ProcessPDU(buildFormatsPDU([]AudioFormat{pcm8k, pcm44k}))
	h.ProcessPDU(buildOpenPDU(1024, 0))

	if lastFmt.SamplesPerSec != 8000 {
		t.Errorf("initial format rate = %d, want 8000", lastFmt.SamplesPerSec)
	}

	// Format change to index 1
	h.ProcessPDU(buildFormatChangePDU(1))

	if lastFmt.SamplesPerSec != 44100 {
		t.Errorf("changed format rate = %d, want 44100", lastFmt.SamplesPerSec)
	}
	if lastFmt.Channels != 2 {
		t.Errorf("changed format channels = %d, want 2", lastFmt.Channels)
	}

	sentPDUs = nil
	h.ProcessPDU(buildFormatChangePDU(0))
	if lastFmt.Channels != 1 || lastFmt.SamplesPerSec != 8000 ||
		len(sentPDUs) != 1 || !bytes.Equal(sentPDUs[0], []byte{7, 0, 0, 0, 0}) {
		t.Fatalf("switch back to mono: format %+v, confirmation %x", lastFmt, sentPDUs)
	}
}

// TestStop checks that closing a recording is idempotent.
func TestStop(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler))

	var closeCalled bool
	h.OnClose(func() { closeCalled = true })

	h.recording.Store(&recording{})
	h.Stop()

	if h.Recording() {
		t.Error("expected recording=false after stop")
	}
	if !closeCalled {
		t.Error("OnClose callback not called")
	}

	// Double stop should not call callback again
	closeCalled = false
	h.Stop()
	if closeCalled {
		t.Error("OnClose called on second stop")
	}
}

// TestOpenADPCM_CallerGetsPCMFormat checks the capture format.
func TestOpenADPCM_CallerGetsPCMFormat(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler))

	var openedFmt AudioFormat
	h.OnOpen(func(f AudioFormat) {
		openedFmt = f
	})

	// Negotiate IMA ADPCM format.
	ima := AudioFormat{
		Tag: WaveFormatIMAADPCM, Channels: 1, SamplesPerSec: 8000,
		AvgBytesPerSec: 4064, BlockAlign: 256, BitsPerSample: 4,
		ExtraData: []byte{0xF9, 0x01}, // samplesPerBlock=505
	}
	h.ProcessPDU(buildFormatsPDU([]AudioFormat{ima}))
	h.ProcessPDU(buildOpenPDU(1024, 0))

	if !h.Recording() {
		t.Fatal("expected recording=true")
	}

	// Callback should receive PCM format (not ADPCM).
	if openedFmt.Tag != WaveFormatPCM {
		t.Errorf("onOpen tag = 0x%04X, want 0x%04X (PCM)", openedFmt.Tag, WaveFormatPCM)
	}
	if openedFmt.SamplesPerSec != 8000 {
		t.Errorf("onOpen rate = %d, want 8000", openedFmt.SamplesPerSec)
	}
	if openedFmt.BitsPerSample != 16 {
		t.Errorf("onOpen bits = %d, want 16", openedFmt.BitsPerSample)
	}
	if openedFmt.Channels != 1 {
		t.Errorf("onOpen channels = %d, want 1", openedFmt.Channels)
	}

	// ActiveFormat() should also return PCM.
	af := h.ActiveFormat()
	if af.Tag != WaveFormatPCM {
		t.Errorf("ActiveFormat tag = 0x%04X, want PCM", af.Tag)
	}
}

// TestOpenFormatIndexOutOfRange rejects an unknown format index.
func TestOpenFormatIndexOutOfRange(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler))

	pcm := buildPCMFormat(1, 8000, 16)
	h.ProcessPDU(buildFormatsPDU([]AudioFormat{pcm}))

	// Open with out-of-range index — should not panic or set recording
	for _, idx := range []uint32{1, 99, math.MaxUint32} {
		h.ProcessPDU(buildOpenPDU(1024, idx))
		if h.Recording() {
			t.Fatalf("started recording with invalid index %d", idx)
		}
	}
	h.ProcessPDU(buildOpenPDU(1024, 0))
	if !h.Recording() {
		t.Fatal("valid format did not start recording")
	}
}

// TestProcessPDU_TooShort checks that empty input is ignored.
func TestProcessPDU_TooShort(*testing.T) {
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler))
	// Should not panic
	h.ProcessPDU(nil)
	h.ProcessPDU([]byte{})
}

// TestProcessPDU_UnknownType checks that unknown PDUs are ignored.
func TestProcessPDU_UnknownType(*testing.T) {
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler))
	// Should not panic
	h.ProcessPDU([]byte{0xFF, 0x01, 0x02})
}

// TestCaptureBlocks checks split samples, padding and format resets.
func TestCaptureBlocks(t *testing.T) {
	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		sent = append(sent, bytes.Clone(data))
		return nil
	}, slog.New(slog.DiscardHandler))
	ima := AudioFormat{
		Tag: WaveFormatIMAADPCM, Channels: 1, SamplesPerSec: 8000,
		BlockAlign: 7, BitsPerSample: 4, ExtraData: []byte{3, 0},
	}
	invalid := ima
	invalid.Tag = WaveFormatADPCM // Only two frames fit the MS header.
	next := ima
	next.SamplesPerSec = 16000
	h.ProcessPDU(buildFormatsPDU([]AudioFormat{invalid, ima, next}))
	if len(sent) != 2 || len(h.clientFormats) != 2 || h.clientFormats[0].Tag != WaveFormatIMAADPCM {
		t.Fatalf("wrong formats after filtering invalid MS block: %+v", h.clientFormats)
	}
	h.ProcessPDU(buildOpenPDU(2, 0)) // IMA still needs whole three-frame blocks.
	if !h.Recording() || h.ActiveFormat().SamplesPerSec != 8000 {
		t.Fatal("initial format did not open")
	}
	sent = nil
	h.adpcmBuf = bytes.Repeat([]byte{0xee}, 7)
	if err := h.SendAudioData([]byte{0, 0x80, 0xff}); err != nil || len(sent) != 0 {
		t.Fatalf("partial block sent %x, err %v", sent, err)
	}
	// Finish the split sample, send a second block and start a third.
	if err := h.SendAudioData([]byte{0x7f, 0, 0x80, 1, 0, 2, 0, 3, 0, 0x55}); err != nil {
		t.Fatal(err)
	}
	first := []byte{MsgData, 0, 0x80, 0, 0, 0xa7, 0, 0}
	if len(sent) != 4 || !bytes.Equal(sent[0], []byte{MsgDataIncoming}) || !bytes.Equal(sent[1], first) {
		t.Fatalf("split block or padding incorrect: %x", sent)
	}
	if !bytes.Equal(sent[2], []byte{MsgDataIncoming}) || len(sent[3]) != 8 || sent[3][3] != 7 {
		t.Fatalf("second block did not carry step index 7: %x", sent[2:])
	}

	h.ProcessPDU(buildFormatChangePDU(1))
	if h.ActiveFormat().SamplesPerSec != 16000 {
		t.Fatal("second format did not take effect")
	}
	if err := h.SendAudioData(make([]byte, 6)); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 7 || !bytes.Equal(sent[4], []byte{7, 1, 0, 0, 0}) ||
		!bytes.Equal(sent[5], []byte{5}) || !bytes.Equal(sent[6], []byte{MsgData, 0, 0, 0, 0, 0, 0, 0}) {
		t.Fatalf("stale PCM or step index after format change: %x", sent)
	}
}

// TestStopDuringSend holds the first of two encoded blocks in the
// transport. Stop used to let the second block through as well.
func TestStopDuringSend(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler))
	h.ProcessPDU(buildFormatsPDU([]AudioFormat{{
		Tag: WaveFormatIMAADPCM, Channels: 1, SamplesPerSec: 8000,
		BlockAlign: 5, BitsPerSample: 4, ExtraData: []byte{3, 0},
	}}))
	h.ProcessPDU(buildOpenPDU(3, 0))
	if !h.Recording() {
		t.Fatal("IMA format did not open")
	}
	var messages []byte
	blocked, release := make(chan struct{}), make(chan struct{})
	h.SetSendFn(func(data []byte) error {
		messages = append(messages, data[0])
		if len(messages) == 2 && data[0] == MsgData {
			close(blocked)
			<-release
		}
		return nil
	})
	sent := make(chan error, 1)
	go func() { sent <- h.SendAudioData(make([]byte, 12)) }()
	select {
	case err := <-sent:
		t.Fatalf("first block never reached the transport: %v", err)
	case <-blocked:
	}
	stopDuringWrite(t, h, release)
	if err := <-sent; err != nil || !bytes.Equal(messages, []byte{MsgDataIncoming, MsgData}) {
		t.Fatalf("messages across stop: %x, err %v", messages, err)
	}
}

// TestStopDuringChange holds a format confirmation across Stop. Replacing
// the recording unconditionally would reactivate it after shutdown.
func TestStopDuringChange(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler))
	h.ProcessPDU(buildFormatsPDU([]AudioFormat{buildPCMFormat(1, 8000, 16), buildPCMFormat(2, 16000, 16)}))
	h.ProcessPDU(buildOpenPDU(2, 0))
	if !h.Recording() {
		t.Fatal("microphone did not open")
	}
	changes := 0
	h.OnOpen(func(AudioFormat) { changes++ })
	blocked, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	h.SetSendFn(func(data []byte) error {
		if bytes.Equal(data, []byte{7, 1, 0, 0, 0}) {
			close(blocked)
			<-release
		}
		return nil
	})
	go func() {
		h.ProcessPDU(buildFormatChangePDU(1))
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("missing confirmation")
	case <-blocked:
	}
	stopDuringWrite(t, h, release)
	<-done
	if changes != 0 || h.Recording() || h.ActiveFormat().Tag != 0 {
		t.Fatalf("late confirmation: callbacks %d, recording %t", changes, h.Recording())
	}
}

// stopDuringWrite starts shutdown before releasing a held packet.
func stopDuringWrite(t *testing.T, h *Handler, release chan struct{}) {
	t.Helper()
	stopped := make(chan struct{})
	h.OnClose(func() { close(stopped) })
	go h.Stop()
	deadline := time.Now().Add(2 * time.Second)
	for h.Recording() && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	if h.Recording() {
		close(release)
		t.Fatal("recording stayed active during the blocked write")
	}
	close(release)
	<-stopped
}

// TestFormatDuringSend holds a packet between announcement and data.
func TestFormatDuringSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler))
		h.ProcessPDU(buildFormatsPDU([]AudioFormat{buildPCMFormat(1, 8000, 16), buildPCMFormat(2, 44100, 16)}))
		h.ProcessPDU(buildOpenPDU(1, 0))
		release := make(chan struct{})
		var messages []byte
		var reply []byte
		h.SetSendFn(func(data []byte) error {
			messages = append(messages, data[0])
			if data[0] == MsgFormatChange {
				reply = bytes.Clone(data)
				if h.ActiveFormat().SamplesPerSec != 8000 {
					t.Error("new format visible before confirmation")
				}
			}
			if data[0] == MsgDataIncoming {
				<-release
			}
			return nil
		})
		h.OnOpen(func(f AudioFormat) {
			if f.Channels != 2 || f.SamplesPerSec != 44100 {
				t.Errorf("format change: %+v", f)
			}
			if err := h.SendAudioData([]byte{3, 4, 5, 6}); err != nil {
				t.Error(err)
			}
		})
		done := make(chan error, 1)
		go func() { done <- h.SendAudioData([]byte{1, 2}) }()
		synctest.Wait()
		if !bytes.Equal(messages, []byte{MsgDataIncoming}) {
			close(release)
			t.Fatalf("announcement did not block: %x", messages)
		}
		// A mutex waiter cannot be used as a synctest.Wait barrier.
		// Probe the format lock while the transport is still blocked.
		unlocked := h.sendMu.TryLock()
		if unlocked {
			h.sendMu.Unlock()
		}
		during := h.ActiveFormat().SamplesPerSec
		go h.ProcessPDU(buildFormatChangePDU(1))
		close(release)
		synctest.Wait()
		if err := <-done; err != nil || !bytes.Equal(messages, []byte{5, 6, 7, 5, 6}) ||
			!bytes.Equal(reply, []byte{7, 1, 0, 0, 0}) {
			t.Fatalf("sent %x, confirmation %x, err %v", messages, reply, err)
		}
		if after := h.ActiveFormat().SamplesPerSec; unlocked || during != 8000 || after != 44100 {
			t.Fatalf("format unlocked %t, rate during send %d, after send %d", unlocked, during, after)
		}
	})
}

// TestFormatLength checks overflow before any header bytes are written.
func TestFormatLength(t *testing.T) {
	buf := make([]byte, audioFormatFixedSize+math.MaxUint16+1)
	f := AudioFormat{Tag: WaveFormatPCM, ExtraData: make([]byte, math.MaxUint16)}
	if n := encodeAudioFormat(buf, 0, &f); n != len(buf)-1 {
		t.Fatalf("maximum length wrote %d bytes", n)
	}
	clear(buf)
	f.ExtraData = append(f.ExtraData, 1)
	if n := encodeAudioFormat(buf, 0, &f); n != 0 || !bytes.Equal(buf, make([]byte, len(buf))) {
		t.Fatalf("oversized format changed the output, reported %d bytes", n)
	}
}
