package rdpsnd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"log/slog"
	"math"
	"testing"
)

// TestEncodeDecode_SNDPROLOG round-trips the sound PDU header.
func TestEncodeDecode_SNDPROLOG(t *testing.T) {
	tests := []struct {
		name    string
		msgType byte
		body    []byte
	}{
		{"empty body", SNDCClose, nil},
		{"training body", SNDCTraining, []byte{0x10, 0x20, 0x30, 0x40}},
		{"formats body", SNDCFormats, make([]byte, 100)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pdu := encodePDU(tt.msgType, tt.body)

			msgType, body, err := decodePDU(pdu)
			if err != nil {
				t.Fatalf("decodePDU: %v", err)
			}
			if msgType != tt.msgType {
				t.Errorf("msgType = 0x%02X, want 0x%02X", msgType, tt.msgType)
			}
			if len(body) != len(tt.body) {
				t.Errorf("body len = %d, want %d", len(body), len(tt.body))
			}
		})
	}
}

// TestDecodePDU_TooShort rejects incomplete sound headers.
func TestDecodePDU_TooShort(t *testing.T) {
	_, _, err := decodePDU([]byte{0x01, 0x02})
	if err == nil {
		t.Fatal("expected error for 2-byte input")
	}
}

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

// TestDecodeAudioFormat_PCM checks PCM field offsets.
func TestDecodeAudioFormat_PCM(t *testing.T) {
	// Encode a PCM 44100/16/stereo format, then decode it.
	want := buildPCMFormat(2, 44100, 16)
	buf := make([]byte, audioFormatFixedSize)
	encodeAudioFormat(buf, 0, &want)

	got, consumed, err := decodeAudioFormat(buf, 0)
	if err != nil {
		t.Fatalf("decodeAudioFormat: %v", err)
	}
	if consumed != audioFormatFixedSize {
		t.Errorf("consumed = %d, want %d", consumed, audioFormatFixedSize)
	}
	if got.Tag != WaveFormatPCM {
		t.Errorf("Tag = 0x%04X, want 0x%04X", got.Tag, WaveFormatPCM)
	}
	if got.SamplesPerSec != 44100 {
		t.Errorf("SamplesPerSec = %d, want 44100", got.SamplesPerSec)
	}
	if got.BitsPerSample != 16 {
		t.Errorf("BitsPerSample = %d, want 16", got.BitsPerSample)
	}
	if got.Channels != 2 {
		t.Errorf("Channels = %d, want 2", got.Channels)
	}
}

// TestDecodeAudioFormat_WithExtraData checks the format extension.
func TestDecodeAudioFormat_WithExtraData(t *testing.T) {
	extra := []byte{0xDE, 0xAD, 0xBE, 0xEF}
	f := AudioFormat{
		Tag:            0x0055, // MP3
		Channels:       2,
		SamplesPerSec:  44100,
		AvgBytesPerSec: 16000,
		BlockAlign:     1,
		BitsPerSample:  0,
		ExtraData:      extra,
	}
	buf := make([]byte, audioFormatFixedSize+len(extra))
	n := encodeAudioFormat(buf, 0, &f)
	if n != audioFormatFixedSize+len(extra) {
		t.Fatalf("encoded %d bytes, want %d", n, audioFormatFixedSize+len(extra))
	}

	got, consumed, err := decodeAudioFormat(buf, 0)
	if err != nil {
		t.Fatalf("decodeAudioFormat: %v", err)
	}
	if consumed != n {
		t.Errorf("consumed = %d, want %d", consumed, n)
	}
	if len(got.ExtraData) != 4 {
		t.Fatalf("ExtraData len = %d, want 4", len(got.ExtraData))
	}
	for i, b := range got.ExtraData {
		if b != extra[i] {
			t.Errorf("ExtraData[%d] = 0x%02X, want 0x%02X", i, b, extra[i])
		}
	}
}

// TestAudioFormatRoundTrip checks serialized format fields.
func TestAudioFormatRoundTrip(t *testing.T) {
	formats := []AudioFormat{
		buildPCMFormat(1, 8000, 8),
		buildPCMFormat(2, 44100, 16),
		buildPCMFormat(1, 22050, 16),
	}
	for _, want := range formats {
		buf := make([]byte, audioFormatFixedSize)
		encodeAudioFormat(buf, 0, &want)
		got, _, err := decodeAudioFormat(buf, 0)
		if err != nil {
			t.Fatalf("decodeAudioFormat: %v", err)
		}
		if got.Tag != want.Tag || got.Channels != want.Channels ||
			got.SamplesPerSec != want.SamplesPerSec || got.BitsPerSample != want.BitsPerSample ||
			got.BlockAlign != want.BlockAlign || got.AvgBytesPerSec != want.AvgBytesPerSec {
			t.Errorf("round-trip mismatch: got %+v, want %+v", got, want)
		}
	}
}

// buildServerFormatsPDU constructs a fake SNDC_FORMATS PDU from the server.
func buildServerFormatsPDU(version uint16, formats []AudioFormat) []byte {
	fmtSize := 0
	for i := range formats {
		fmtSize += audioFormatFixedSize + len(formats[i].ExtraData)
	}
	body := make([]byte, formatsHeaderSize+fmtSize)
	// dwFlags=ALIVE|VOLUME at [0:4]
	binary.LittleEndian.PutUint32(body[0:4], 0x0003)
	// dwVolume at [4:8] = 0xFFFFFFFF
	binary.LittleEndian.PutUint32(body[4:8], 0xFFFFFFFF)
	// [14:16] wNumberOfFormats
	binary.LittleEndian.PutUint16(body[14:16], uint16(len(formats)))
	// [17:19] wVersion
	binary.LittleEndian.PutUint16(body[17:19], version)

	off := formatsHeaderSize
	for i := range formats {
		off += encodeAudioFormat(body, off, &formats[i])
	}
	return encodePDU(SNDCFormats, body[:off])
}

// TestHandshake_ServerFormats checks format and quality replies.
func TestHandshake_ServerFormats(t *testing.T) {
	// Server offers 3 formats: PCM 44100/16/2, ADPCM, PCM 22050/8/1
	pcm1 := buildPCMFormat(2, 44100, 16)
	adpcm := AudioFormat{Tag: 0x0002, Channels: 2, SamplesPerSec: 44100,
		AvgBytesPerSec: 22050, BlockAlign: 256, BitsPerSample: 4}
	pcm2 := buildPCMFormat(2, 22050, 8)

	serverPDU := buildServerFormatsPDU(6, []AudioFormat{pcm1, adpcm, pcm2})

	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}, slog.New(slog.DiscardHandler))

	h.ProcessPDU(serverPDU)

	if !h.ready {
		t.Fatal("handler not ready after format exchange")
	}
	// Should have accepted all 3 formats (PCM + ADPCM + PCM)
	if len(h.clientFormats) != 3 {
		t.Fatalf("clientFormats = %d, want 3", len(h.clientFormats))
	}
	if h.clientFormats[0].Tag != WaveFormatPCM || h.clientFormats[0].SamplesPerSec != 44100 {
		t.Errorf("clientFormats[0]: tag=%d rate=%d, want PCM/44100", h.clientFormats[0].Tag, h.clientFormats[0].SamplesPerSec)
	}
	if h.clientFormats[1].Tag != WaveFormatADPCM {
		t.Errorf("clientFormats[1].Tag = %d, want ADPCM (0x0002)", h.clientFormats[1].Tag)
	}
	if h.clientFormats[2].Tag != WaveFormatPCM || h.clientFormats[2].SamplesPerSec != 22050 {
		t.Errorf("clientFormats[2]: tag=%d rate=%d, want PCM/22050", h.clientFormats[2].Tag, h.clientFormats[2].SamplesPerSec)
	}

	// Verify client response PDUs: formats + quality mode (version >= 6)
	if len(sent) != 2 {
		t.Fatalf("sent %d PDUs, want 2 (formats + quality mode)", len(sent))
	}
	respType, respBody, err := decodePDU(sent[0])
	if err != nil {
		t.Fatalf("decodePDU(response): %v", err)
	}
	if respType != SNDCFormats {
		t.Errorf("response type = 0x%02X, want 0x%02X", respType, SNDCFormats)
	}
	if len(respBody) < formatsHeaderSize {
		t.Fatalf("response body too short (%d bytes)", len(respBody))
	}
	// Check dwFlags includes ALIVE
	flags := binary.LittleEndian.Uint32(respBody[0:4])
	if flags&uint32(TSSNDCapsAlive) == 0 {
		t.Errorf("response dwFlags=0x%08X, missing TSSNDCAPS_ALIVE", flags)
	}
	// Check format count = 3 (2 PCM + 1 ADPCM)
	numFmt := binary.LittleEndian.Uint16(respBody[14:16])
	if numFmt != 3 {
		t.Errorf("response wNumberOfFormats = %d, want 3", numFmt)
	}
	// Check cLastBlockConfirmed = 0
	if respBody[16] != 0 {
		t.Errorf("response cLastBlockConfirmed = %d, want 0", respBody[16])
	}
	// Check version clamped
	ver := binary.LittleEndian.Uint16(respBody[17:19])
	if ver != 6 {
		t.Errorf("response wVersion = %d, want 6", ver)
	}
	// Verify Quality Mode PDU
	qmType, qmBody, err := decodePDU(sent[1])
	if err != nil {
		t.Fatalf("decodePDU(quality mode): %v", err)
	}
	if qmType != SNDCQualityMode {
		t.Errorf("quality mode type = 0x%02X, want 0x%02X", qmType, SNDCQualityMode)
	}
	if len(qmBody) < 4 {
		t.Fatalf("quality mode body too short (%d bytes)", len(qmBody))
	}
	qm := binary.LittleEndian.Uint16(qmBody[0:2])
	if qm != QualityModeHigh {
		t.Errorf("wQualityMode = %d, want %d (HIGH_QUALITY)", qm, QualityModeHigh)
	}
}

// TestPlaybackNegotiation checks failed renegotiation and a fresh offer.
// A partial list or even a failed final write used to allow wave delivery.
func TestPlaybackNegotiation(t *testing.T) {
	pcm := buildPCMFormat(1, 8000, 16)
	offer := buildServerFormatsPDU(8, []AudioFormat{pcm})
	truncated := bytes.Clone(offer)
	truncated[2]++ // complete entries, but the sound PDU promises another byte
	short := bytes.Clone(offer)
	short[18] = 2
	extra := bytes.Clone(offer)
	extra[len(extra)-2] = 1
	bad := pcm
	bad.BlockAlign = 1
	wave := []byte{13, 0, 16, 0, 50, 0, 0, 0, 3, 0, 0, 0, 90, 0, 0, 0, 1, 2, 3, 4}
	for _, tc := range []struct {
		name string
		pdu  []byte
		fail byte
		want []byte
	}{
		{"short prolog", offer[:3], 0, nil},
		{"short header", []byte{7, 0, 1, 0, 1}, 0, nil},
		{"short PDU", truncated, 0, nil},
		{"missing entry", short, 0, nil},
		{"missing extension", extra, 0, nil},
		{"bad alignment", buildServerFormatsPDU(8, []AudioFormat{bad}), 0, []byte{7, 12}},
		{"formats failed", offer, SNDCFormats, []byte{7}},
		{"quality failed", offer, SNDCQualityMode, []byte{7, 12}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent []byte
			var delivered int
			var fail byte
			h := NewHandler(func(data []byte) error {
				sent = append(sent, data[0])
				if data[0] == fail {
					return errors.New("scripted negotiation failure")
				}
				return nil
			}, slog.New(slog.DiscardHandler))
			h.OnWaveData(func(sample *AudioSample) {
				if !bytes.Equal(sample.Data, []byte{1, 2, 3, 4}) {
					t.Errorf("unexpected samples %x", sample.Data)
				}
				delivered++
			})
			h.ProcessPDU(offer)
			h.ProcessPDU(wave)
			if !h.ready || delivered != 1 || !bytes.Equal(sent, []byte{7, 12, 5}) {
				t.Fatalf("initial playback: callbacks %d, writes %x", delivered, sent)
			}
			sent, fail = nil, tc.fail
			h.ProcessPDU(tc.pdu)
			h.ProcessPDU(wave)
			// A legacy WaveInfo must not consume the next offer as audio.
			h.ProcessPDU([]byte{2, 0, 12, 0, 1, 0, 0, 0, 2, 0, 0, 0, 3, 4, 5, 6})
			if h.ready || len(h.clientFormats) != 0 || h.pendingWave || delivered != 1 || !bytes.Equal(sent, tc.want) {
				t.Errorf("failed exchange: ready %t, callbacks %d, pending %t, writes %x", h.ready, delivered, h.pendingWave, sent)
			}
			sent, fail = nil, 0
			h.ProcessPDU(offer)
			h.ProcessPDU(wave)
			if !h.ready || delivered != 2 || !bytes.Equal(sent, []byte{7, 12, 5}) {
				t.Errorf("playback retry: callbacks %d, writes %x", delivered, sent)
			}
		})
	}
}

// TestPlaybackPCMLayout verifies a malformed PCM entry cannot displace
// a supported one at index zero.
func TestPlaybackPCMLayout(t *testing.T) {
	good := buildPCMFormat(2, 48000, 16)
	wide := good
	wide.Channels += 1 << 15 // same alignment if computed in 16 bits
	badRate := good
	badRate.AvgBytesPerSec--
	var reply []byte
	h := NewHandler(func(data []byte) error {
		if data[0] == SNDCFormats {
			reply = bytes.Clone(data)
		}
		return nil
	}, slog.New(slog.DiscardHandler))
	h.ProcessPDU(buildServerFormatsPDU(8, []AudioFormat{
		buildPCMFormat(0, 48000, 16), buildPCMFormat(1, 0, 16), buildPCMFormat(1, 8000, 0),
		buildPCMFormat(1, 8000, 12), wide,
		buildPCMFormat(2, 1<<30+48000, 16), badRate, good,
	}))
	if !h.ready || len(reply) != 42 || reply[0] != SNDCFormats || binary.LittleEndian.Uint16(reply[18:]) != 1 ||
		!bytes.Equal(reply[24:], buildServerFormatsPDU(8, []AudioFormat{good})[24:]) {
		t.Fatalf("expected just stereo 48 kHz, reply %x", reply)
	}
	var played AudioFormat
	h.OnWaveData(func(sample *AudioSample) { played = sample.Format })
	h.ProcessPDU([]byte{13, 0, 16, 0, 50, 0, 0, 0, 3, 0, 0, 0, 90, 0, 0, 0, 1, 2, 3, 4})
	if played.SamplesPerSec != 48000 || played.Channels != 2 {
		t.Fatalf("playback index zero: %+v", played)
	}
}

// TestHandshake_VersionClamp limits the advertised sound version.
func TestHandshake_VersionClamp(t *testing.T) {
	pcm := buildPCMFormat(1, 8000, 8)
	// Server version 12 → should be clamped to 8
	serverPDU := buildServerFormatsPDU(12, []AudioFormat{pcm})

	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}, slog.New(slog.DiscardHandler))
	h.ProcessPDU(serverPDU)

	// formats + quality mode (version 12 clamped to 8, which is >= 6)
	if len(sent) != 2 {
		t.Fatalf("sent %d PDUs, want 2", len(sent))
	}
	_, respBody, _ := decodePDU(sent[0])
	ver := binary.LittleEndian.Uint16(respBody[17:19])
	if ver != 8 {
		t.Errorf("response wVersion = %d, want 8 (clamped)", ver)
	}
	// Quality mode should also be sent
	qmType, _, _ := decodePDU(sent[1])
	if qmType != SNDCQualityMode {
		t.Errorf("second PDU type = 0x%02X, want SNDC_QUALITYMODE (0x%02X)", qmType, SNDCQualityMode)
	}
}

// TestTrainingEcho checks the timestamp and packet size echo.
func TestTrainingEcho(t *testing.T) {
	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}, slog.New(slog.DiscardHandler))

	// Build SNDC_TRAINING: wTimeStamp=0x1234, wPackSize=0x0100
	var trainingBody [4]byte
	binary.LittleEndian.PutUint16(trainingBody[0:2], 0x1234)
	binary.LittleEndian.PutUint16(trainingBody[2:4], 0x0100)
	pdu := encodePDU(SNDCTraining, trainingBody[:])

	h.ProcessPDU(pdu)

	if len(sent) != 1 {
		t.Fatalf("sent %d PDUs, want 1", len(sent))
	}
	// Verify echoed timestamp and pack size
	resp := sent[0]
	if resp[0] != SNDCTraining {
		t.Errorf("response type = 0x%02X, want 0x%02X", resp[0], SNDCTraining)
	}
	ts := binary.LittleEndian.Uint16(resp[4:6])
	if ts != 0x1234 {
		t.Errorf("response wTimeStamp = 0x%04X, want 0x1234", ts)
	}
	ps := binary.LittleEndian.Uint16(resp[6:8])
	if ps != 0x0100 {
		t.Errorf("response wPackSize = 0x%04X, want 0x0100", ps)
	}
}

// TestWave_TwoPart checks wave reassembly and confirmation.
func TestWave_TwoPart(t *testing.T) {
	pcm := buildPCMFormat(1, 8000, 8)
	var sent [][]byte
	var receivedSample *AudioSample

	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}, slog.New(slog.DiscardHandler))
	h.OnWaveData(func(s *AudioSample) {
		receivedSample = s
	})

	// Set up formats
	h.clientFormats = []AudioFormat{pcm}
	h.ready = true

	// Part 1: WaveInfo
	// Body: wTimeStamp(2) + wFormatNo(2) + cBlockNo(1) + bPad(3) + waveData(4) = 12
	waveInfoBody := make([]byte, 12)
	binary.LittleEndian.PutUint16(waveInfoBody[0:2], 500)    // wTimeStamp
	binary.LittleEndian.PutUint16(waveInfoBody[2:4], 0)      // wFormatNo
	waveInfoBody[4] = 7                                      // cBlockNo
	copy(waveInfoBody[8:12], []byte{0xAA, 0xBB, 0xCC, 0xDD}) // first 4 audio bytes
	waveInfoPDU := encodePDU(SNDCWave, waveInfoBody)
	h.ProcessPDU(waveInfoPDU)

	if !h.pendingWave {
		t.Fatal("pendingWave should be true after WaveInfo")
	}
	if receivedSample != nil {
		t.Fatal("callback should not fire after WaveInfo")
	}

	// Part 2: continuation — first 4 bytes are junk, replaced by saved waveData
	// Audio = [0xAA, 0xBB, 0xCC, 0xDD, 0x01, 0x02, 0x03, 0x04]
	contBody := []byte{0x00, 0x00, 0x00, 0x00, 0x01, 0x02, 0x03, 0x04} // 4 junk + 4 real audio
	contPDU := encodePDU(0x00, contBody)                               // msgType doesn't matter for continuation
	h.ProcessPDU(contPDU)

	if h.pendingWave {
		t.Fatal("pendingWave should be false after continuation")
	}
	if receivedSample == nil {
		t.Fatal("callback should fire after continuation")
	}

	// Verify audio data: first 4 bytes replaced with saved waveData
	wantAudio := []byte{0xAA, 0xBB, 0xCC, 0xDD, 0x01, 0x02, 0x03, 0x04}
	if len(receivedSample.Data) != len(wantAudio) {
		t.Fatalf("audio len = %d, want %d", len(receivedSample.Data), len(wantAudio))
	}
	for i, b := range receivedSample.Data {
		if b != wantAudio[i] {
			t.Errorf("audio[%d] = 0x%02X, want 0x%02X", i, b, wantAudio[i])
		}
	}
	if receivedSample.WaveTimestamp != 500 {
		t.Errorf("WaveTimestamp = %d, want 500", receivedSample.WaveTimestamp)
	}
	if receivedSample.AudioTimestamp != 0 {
		t.Errorf("AudioTimestamp = %d, want 0 (SNDC_WAVE)", receivedSample.AudioTimestamp)
	}

	// Verify WaveConfirm was sent
	// sent[0] is the WaveConfirm (no format negotiation in this test)
	if len(sent) != 1 {
		t.Fatalf("sent %d PDUs, want 1 (WaveConfirm)", len(sent))
	}
	confirm := sent[0]
	if confirm[0] != SNDCWaveConfirm {
		t.Errorf("confirm type = 0x%02X, want 0x%02X", confirm[0], SNDCWaveConfirm)
	}
	confirmTS := binary.LittleEndian.Uint16(confirm[4:6])
	if confirmTS != 500 {
		t.Errorf("confirm wTimeStamp = %d, want 500", confirmTS)
	}
	if confirm[6] != 7 {
		t.Errorf("confirm cBlockNo = %d, want 7", confirm[6])
	}
}

// TestWave2_SinglePDU checks timestamps, data and confirmation.
func TestWave2_SinglePDU(t *testing.T) {
	pcm := buildPCMFormat(2, 44100, 16)
	var sent [][]byte
	var receivedSample *AudioSample

	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}, slog.New(slog.DiscardHandler))
	h.OnWaveData(func(s *AudioSample) {
		receivedSample = s
	})

	h.clientFormats = []AudioFormat{pcm}
	h.ready = true

	// SNDC_WAVE2 body: wTimeStamp(2) + wFormatNo(2) + cBlockNo(1) + bPad(3) + dwAudioTS(4) + data
	audioPayload := []byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x60}
	wave2Body := make([]byte, 12+len(audioPayload))
	binary.LittleEndian.PutUint16(wave2Body[0:2], 1000)    // wTimeStamp
	binary.LittleEndian.PutUint16(wave2Body[2:4], 0)       // wFormatNo
	wave2Body[4] = 3                                       // cBlockNo
	binary.LittleEndian.PutUint32(wave2Body[8:12], 999999) // dwAudioTimeStamp
	copy(wave2Body[12:], audioPayload)

	pdu := encodePDU(SNDCWave2, wave2Body)
	h.ProcessPDU(pdu)

	if receivedSample == nil {
		t.Fatal("callback should fire for SNDC_WAVE2")
	}
	if len(receivedSample.Data) != len(audioPayload) {
		t.Fatalf("audio len = %d, want %d", len(receivedSample.Data), len(audioPayload))
	}
	for i, b := range receivedSample.Data {
		if b != audioPayload[i] {
			t.Errorf("audio[%d] = 0x%02X, want 0x%02X", i, b, audioPayload[i])
		}
	}
	if receivedSample.WaveTimestamp != 1000 {
		t.Errorf("WaveTimestamp = %d, want 1000", receivedSample.WaveTimestamp)
	}
	if receivedSample.AudioTimestamp != 999999 {
		t.Errorf("AudioTimestamp = %d, want 999999", receivedSample.AudioTimestamp)
	}

	// Verify WaveConfirm
	if len(sent) != 1 {
		t.Fatalf("sent %d PDUs, want 1", len(sent))
	}
	confirm := sent[0]
	if confirm[0] != SNDCWaveConfirm {
		t.Errorf("confirm type = 0x%02X, want 0x%02X", confirm[0], SNDCWaveConfirm)
	}
	if confirm[6] != 3 {
		t.Errorf("confirm cBlockNo = %d, want 3", confirm[6])
	}
}

// TestWave_OutOfRangeFormatNo confirms an undeliverable wave.
func TestWave_OutOfRangeFormatNo(t *testing.T) {
	pcm := buildPCMFormat(1, 8000, 8)
	var callbackFired bool
	var sent [][]byte

	h := NewHandler(func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}, slog.New(slog.DiscardHandler))
	h.OnWaveData(func(*AudioSample) {
		callbackFired = true
	})
	h.clientFormats = []AudioFormat{pcm}
	h.ready = true

	// SNDC_WAVE2 with formatNo=5 (out of range, we only have 1 format)
	wave2Body := make([]byte, 16)
	binary.LittleEndian.PutUint16(wave2Body[0:2], 100) // wTimeStamp
	binary.LittleEndian.PutUint16(wave2Body[2:4], 5)   // wFormatNo (out of range!)
	wave2Body[4] = 1                                   // cBlockNo
	copy(wave2Body[12:], []byte{0x01, 0x02, 0x03, 0x04})

	pdu := encodePDU(SNDCWave2, wave2Body)
	h.ProcessPDU(pdu)

	if callbackFired {
		t.Error("callback should NOT fire for out-of-range formatNo")
	}
	// WaveConfirm should still be sent
	if len(sent) != 1 {
		t.Fatalf("sent %d PDUs, want 1 (WaveConfirm still sent)", len(sent))
	}
	if sent[0][0] != SNDCWaveConfirm {
		t.Errorf("sent PDU type = 0x%02X, want WaveConfirm", sent[0][0])
	}
}

// TestClose_Callback checks notification on server close.
func TestClose_Callback(t *testing.T) {
	var closeFired bool
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler))
	h.OnClose(func() { closeFired = true })
	h.ready = true

	pdu := encodePDU(SNDCClose, nil)
	h.ProcessPDU(pdu)

	if !closeFired {
		t.Error("close callback should have fired")
	}
	if h.ready {
		t.Error("ready should be false after close")
	}
}

// TestWaveConfirm_LowAlloc checks the wave reply allocation budget.
func TestWaveConfirm_LowAlloc(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler))
	allocs := testing.AllocsPerRun(100, func() {
		h.sendWaveConfirm(1234, 5)
	})
	// 1 alloc: [8]byte escapes through sendFn func value (compiler can't prove no-retain)
	if allocs > 1 {
		t.Errorf("sendWaveConfirm allocs = %.0f, want <= 1", allocs)
	}
}

// TestTrainingConfirm_LowAlloc checks training reply allocations.
func TestTrainingConfirm_LowAlloc(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler))
	body := []byte{0x12, 0x34, 0x01, 0x00}
	allocs := testing.AllocsPerRun(100, func() {
		h.handleTraining(body)
	})
	// 1 alloc: [8]byte escapes through sendFn func value
	if allocs > 1 {
		t.Errorf("handleTraining allocs = %.0f, want <= 1", allocs)
	}
}

// TestWaveADPCM checks implicit frame counts and incomplete waves.
func TestWaveADPCM(t *testing.T) {
	var sent, waves [][]byte
	h := NewHandler(func(data []byte) error {
		sent = append(sent, bytes.Clone(data))
		return nil
	}, slog.New(slog.DiscardHandler))
	h.OnWaveData(func(sample *AudioSample) {
		if sample.Format.Tag != WaveFormatPCM || sample.Format.AvgBytesPerSec != 16000 {
			t.Errorf("unexpected playback format: %+v", sample.Format)
		}
		waves = append(waves, bytes.Clone(sample.Data))
	})
	ima := AudioFormat{
		Tag: WaveFormatIMAADPCM, Channels: 1, SamplesPerSec: 8000, BlockAlign: 5, BitsPerSample: 4,
	}
	bad := ima
	bad.Tag = WaveFormatADPCM
	overflow := ima
	overflow.SamplesPerSec = math.MaxUint32
	h.ProcessPDU(buildServerFormatsPDU(6, []AudioFormat{bad, overflow, ima}))
	if !h.ready || len(sent) != 2 || len(h.clientFormats) != 1 || h.clientFormats[0].Tag != WaveFormatIMAADPCM {
		t.Fatalf("unexpected negotiated formats: %+v", h.clientFormats)
	}

	sent = nil
	body := make([]byte, 12, 22)
	body[4] = 9
	body = append(body, 0xff, 0xff, 0, 0, 0x11, 0, 0x80, 0, 0, 0)
	h.ProcessPDU(encodePDU(SNDCWave2, body))
	want := []byte{0xff, 0xff, 0, 0, 1, 0, 0, 0x80, 0, 0x80, 0, 0x80}
	if len(waves) != 1 || !bytes.Equal(waves[0], want) {
		t.Fatalf("decoded two IMA blocks as %x, want %x", waves, want)
	}
	body[4] = 10
	h.ProcessPDU(encodePDU(SNDCWave2, body[:16]))
	if len(sent) != 2 || sent[1][0] != SNDCWaveConfirm || sent[1][6] != 10 {
		t.Fatalf("missing confirmation for incomplete block: %x", sent)
	}
	if len(waves) != 1 {
		t.Fatalf("incomplete block reached playback: %x", waves[1:])
	}
}

// TestSoundBodyLimit checks the exact 16-bit body size boundary.
func TestSoundBodyLimit(t *testing.T) {
	body := make([]byte, math.MaxUint16+1)
	full := encodePDU(SNDCWave2, body[:math.MaxUint16])
	if len(full) != sndPrologSize+math.MaxUint16 || binary.LittleEndian.Uint16(full[2:]) != math.MaxUint16 {
		t.Fatal("maximum sound body was not encoded in full")
	}
	if pdu := encodePDU(SNDCWave2, body); pdu != nil {
		t.Fatalf("encoded oversized body in %d bytes", len(pdu))
	}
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
