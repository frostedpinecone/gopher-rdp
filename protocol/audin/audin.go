// Package audin implements the MS-RDPEAI (Remote Desktop Protocol: Audio
// Input Redirection Virtual Channel Extension) for sending microphone
// audio from the client to the server over the "AUDIO_INPUT" dynamic
// virtual channel.
//
// PCM, MS-ADPCM, and IMA ADPCM formats are negotiated. When an ADPCM
// format is selected, callers still provide raw 16-bit PCM via
// SendAudioData — encoding to ADPCM is performed transparently.
//
// Protocol reference: MS-RDPEAI.
package audin

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/frostedpinecone/gopher-rdp/protocol/internal/adpcm"
	"github.com/frostedpinecone/gopher-rdp/protocol/internal/pcm"
)

// PDU message types (MS-RDPEAI 2.2).
const (
	MsgVersion      byte = 0x01 // MSG_SNDIN_VERSION
	MsgFormats      byte = 0x02 // MSG_SNDIN_FORMATS
	MsgOpen         byte = 0x03 // MSG_SNDIN_OPEN
	MsgOpenReply    byte = 0x04 // MSG_SNDIN_OPEN_REPLY
	MsgDataIncoming byte = 0x05 // MSG_SNDIN_DATA_INCOMING
	MsgData         byte = 0x06 // MSG_SNDIN_DATA
	MsgFormatChange byte = 0x07 // MSG_SNDIN_FORMATCHANGE
)

// Audio format tags.
const (
	WaveFormatPCM      uint16 = 0x0001
	WaveFormatADPCM    uint16 = adpcm.TagMS  // MS-ADPCM
	WaveFormatIMAADPCM uint16 = adpcm.TagIMA // IMA ADPCM (DVI)
)

// audioFormatFixedSize includes cbSize and excludes variable extra data.
const audioFormatFixedSize = 18

// maxPCMPacketBytes caps the amount of PCM the server can ask the
// client to accumulate for one packet. This allows over a second of
// 192 kHz, 16-bit stereo audio.
const maxPCMPacketBytes = 1 << 20

// AudioFormat represents an AUDIO_FORMAT structure (MS-RDPEAI 2.2.1).
type AudioFormat struct {
	Tag            uint16 // wFormatTag (e.g., WaveFormatPCM)
	Channels       uint16 // nChannels
	SamplesPerSec  uint32 // nSamplesPerSec
	AvgBytesPerSec uint32 // nAvgBytesPerSec
	BlockAlign     uint16 // nBlockAlign
	BitsPerSample  uint16 // wBitsPerSample
	ExtraData      []byte // cbSize + extra format data
}

// FormatFilter controls which server-offered audio formats are accepted.
type FormatFilter struct {
	Stereo  bool   // true = only accept channels >= 2
	MinRate uint32 // 0 = any, e.g. 44100 = reject lower sample rates
	PCMOnly bool   // true = reject ADPCM formats
}

// A recording pairs the server's format with the PCM layout used by
// callers. Replacing it retires samples queued for the previous layout.
type recording struct {
	wire            AudioFormat
	pcm             AudioFormat
	framesPerPacket uint32 // Open's count also applies after a format change.
	blockBytes      int    // PCM bytes per direct packet or complete codec block.
}

// newRecording checks the requested size before narrowing it to int.
// Compressed formats have their own indivisible block size.
func newRecording(wire AudioFormat, frames uint32) *recording {
	f := pcmFormat(wire)
	size := uint64(frames) * uint64(f.BlockAlign)
	if size == 0 || size > maxPCMPacketBytes {
		return nil
	}
	blockBytes := int(size)
	if wire.Tag != WaveFormatPCM {
		n := ADPCMSamplesPerBlock(wire.Tag, int(wire.BlockAlign), int(wire.Channels), wire.ExtraData)
		if n == 0 {
			return nil
		}
		blockBytes = n * int(f.BlockAlign)
	}
	return &recording{wire: wire, pcm: f, framesPerPacket: frames, blockBytes: blockBytes}
}

// Handler manages the MS-RDPEAI protocol over the "AUDIO_INPUT" DVC.
type Handler struct {
	sendFn func([]byte) error
	log    *slog.Logger
	filter FormatFilter

	// sendMu serializes protocol replies, audio packets and format changes.
	// A block and its DATA_INCOMING announcement use one format throughout.
	sendMu        sync.Mutex
	clientFormats []AudioFormat
	recording     atomic.Pointer[recording] // nil until the server has been answered

	// Packet buffers shared by PCM and ADPCM.
	sendBuf    []byte
	pendingPCM []byte // partial PCM block, including split samples

	// ADPCM encoding state.
	encodeBuf   []int16
	adpcmBuf    []byte
	IMAEncState IMAEncState

	// Callbacks
	onOpen  func(AudioFormat)
	onClose func()
}

// NewHandler creates an audin handler.
// sendFn writes data to the "AUDIO_INPUT" dynamic virtual channel.
func NewHandler(sendFn func([]byte) error, log *slog.Logger) *Handler {
	return &Handler{sendFn: sendFn, log: log}
}

// SetSendFn replaces the function used to send PDUs back to the server.
func (h *Handler) SetSendFn(fn func([]byte) error) {
	h.sendMu.Lock()
	defer h.sendMu.Unlock()
	h.sendFn = fn
}

// SetFormatFilter configures which server-offered formats are accepted.
// Set it before the server sends MSG_SNDIN_FORMATS.
func (h *Handler) SetFormatFilter(f FormatFilter) {
	h.filter = f
}

// OnOpen sets the callback invoked after a successful Open or format
// change. The callback may immediately send samples in the new format.
func (h *Handler) OnOpen(fn func(AudioFormat)) {
	h.onOpen = fn
}

// OnClose sets the callback invoked when recording should stop.
func (h *Handler) OnClose(fn func()) {
	h.onClose = fn
}

// Recording returns true if the server has opened audio input.
func (h *Handler) Recording() bool {
	return h.recording.Load() != nil
}

// ActiveFormat returns the audio format callers should use for PCM data.
// When the server selected ADPCM, this returns the PCM-equivalent format
// (same rate/channels, 16-bit PCM) so callers always provide raw PCM.
// A stopped or unopened channel returns the zero format.
func (h *Handler) ActiveFormat() AudioFormat {
	if current := h.recording.Load(); current != nil {
		return current.pcm
	}
	return AudioFormat{}
}

// ProcessPDU dispatches an incoming audin PDU.
// MS-RDPEAI PDUs have a 1-byte message type header.
func (h *Handler) ProcessPDU(data []byte) {
	if len(data) < 1 {
		h.log.LogAttrs(context.Background(), slog.LevelError, "PDU too short", slog.Int("len", len(data)))
		return
	}

	msgType := data[0]
	body := data[1:]

	switch msgType {
	case MsgVersion:
		h.handleVersion(body)
	case MsgFormats:
		h.handleFormats(body)
	case MsgOpen:
		h.handleOpen(body)
	case MsgFormatChange:
		h.handleFormatChange(body)
	default:
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "unknown PDU type", slog.Int("type", int(msgType)), slog.Int("bodyLen", len(body)))
	}
}

// handleVersion responds to MSG_SNDIN_VERSION from the server.
// Body: Version(4) — uint32 version number.
// We respond with min(serverVersion, 2). Version 2 adds format change support.
func (h *Handler) handleVersion(body []byte) {
	if len(body) < 4 {
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "version body too short", slog.Int("len", len(body)))
		return
	}
	serverVersion := binary.LittleEndian.Uint32(body[0:4])
	h.log.LogAttrs(context.Background(), slog.LevelDebug, "server version", slog.Int("version", int(serverVersion)))

	// Respond with min(serverVersion, 2)
	clientVersion := min(serverVersion, 2)
	var buf [5]byte
	buf[0] = MsgVersion
	binary.LittleEndian.PutUint32(buf[1:5], clientVersion)
	h.sendMu.Lock()
	defer h.sendMu.Unlock()
	if err := h.sendFn(buf[:]); err != nil {
		h.log.LogAttrs(context.Background(), slog.LevelError, "failed to send version", slog.Any("err", err))
	}
}

// acceptFormat returns true if the given server format passes the filter.
func (h *Handler) acceptFormat(f AudioFormat) bool {
	switch f.Tag {
	case WaveFormatPCM:
		if !pcm.ValidFormat(f.Channels, f.BitsPerSample, f.BlockAlign, f.SamplesPerSec, f.AvgBytesPerSec) {
			return false
		}
	case WaveFormatADPCM, WaveFormatIMAADPCM:
		if h.filter.PCMOnly || !adpcm.ValidFormat(f.Tag, f.Channels, f.BlockAlign, f.BitsPerSample, f.SamplesPerSec, f.ExtraData) {
			return false
		}
	default:
		return false
	}
	if h.filter.Stereo && f.Channels < 2 {
		return false
	}
	if h.filter.MinRate > 0 && f.SamplesPerSec < h.filter.MinRate {
		return false
	}
	return true
}

// preferMSADPCM removes IMA ADPCM entries when MS-ADPCM is available.
// MS-ADPCM produces better quality at comparable bitrates, so we prefer it.
func preferMSADPCM(formats []AudioFormat) []AudioFormat {
	hasMSADPCM := false
	for _, f := range formats {
		if f.Tag == WaveFormatADPCM {
			hasMSADPCM = true
			break
		}
	}
	if !hasMSADPCM {
		return formats
	}
	n := 0
	for _, f := range formats {
		if f.Tag != WaveFormatIMAADPCM {
			formats[n] = f
			n++
		}
	}
	return formats[:n]
}

// handleFormats processes MSG_SNDIN_FORMATS from the server.
//
// Body layout (MS-RDPEAI 2.2.1):
//
//	[0:4]  NumFormats (uint32)
//	[4:8]  cbSizeFormatsPacket (uint32)
//	[8:]   AUDIO_FORMAT[NumFormats]
func (h *Handler) handleFormats(body []byte) {
	// A new offer retires the previous indices and recording, even when
	// it turns out to be incomplete. Stop can invoke the close callback.
	h.Stop()
	h.sendMu.Lock()
	defer h.sendMu.Unlock()
	h.clientFormats = nil
	if len(body) < 8 {
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "formats body too short", slog.Int("len", len(body)))
		return
	}

	numFormats := binary.LittleEndian.Uint32(body[0:4])
	h.log.LogAttrs(context.Background(), slog.LevelDebug, "server formats", slog.Uint64("numFormats", uint64(numFormats)))

	// Filter invalid blocks before applying codec preferences.
	var formats []AudioFormat
	off := 8
	for range numFormats {
		f, consumed, err := decodeAudioFormat(body, off)
		if err != nil {
			h.log.LogAttrs(context.Background(), slog.LevelWarn, "audio format decode error", slog.Any("err", err))
			return
		}
		if h.acceptFormat(f) {
			formats = append(formats, f)
		}
		off += consumed
	}

	// Prefer MS-ADPCM over IMA ADPCM: if any MS-ADPCM format was accepted,
	// drop all IMA ADPCM entries so the server doesn't pick the inferior codec.
	formats = preferMSADPCM(formats)

	h.log.LogAttrs(context.Background(), slog.LevelDebug, "accepted formats", slog.Int("accepted", len(formats)), slog.Uint64("total", uint64(numFormats)))

	if h.sendClientFormats(formats) {
		h.clientFormats = formats
	}
}

// sendClientFormats sends MSG_SNDIN_FORMATS with the accepted formats.
//
// Response layout (MS-RDPEAI 2.2.1):
//
//	[0]    MsgType (1)
//	[1:5]  NumFormats (uint32)
//	[5:9]  cbSizeFormatsPacket (uint32)
//	[9:]   AUDIO_FORMAT[NumFormats]
//
// Caller must hold h.sendMu.
func (h *Handler) sendClientFormats(formats []AudioFormat) bool {
	size := uint64(9)
	for i := range formats {
		extra := len(formats[i].ExtraData)
		if extra > math.MaxUint16 {
			return false
		}
		size += audioFormatFixedSize + uint64(extra)
	}
	count := len(formats)
	if size > math.MaxUint32 || size > math.MaxInt || int64(count) > math.MaxUint32 {
		return false
	}

	buf := make([]byte, size)
	buf[0] = MsgFormats
	binary.LittleEndian.PutUint32(buf[1:5], uint32(count))
	binary.LittleEndian.PutUint32(buf[5:9], uint32(size))
	off := 9
	for i := range formats {
		off += encodeAudioFormat(buf, off, &formats[i])
	}

	// Send DATA_INCOMING before formats reply — required by Windows RDP server
	// even though MS-RDPEAI spec associates DATA_INCOMING with audio DATA only.
	var incoming [1]byte
	incoming[0] = MsgDataIncoming
	if err := h.sendFn(incoming[:]); err != nil {
		h.log.LogAttrs(context.Background(), slog.LevelError, "failed to send data incoming before formats", slog.Any("err", err))
		return false
	}

	if err := h.sendFn(buf); err != nil {
		h.log.LogAttrs(context.Background(), slog.LevelError, "failed to send client formats", slog.Any("err", err))
		return false
	}
	return true
}

// handleOpen processes MSG_SNDIN_OPEN from the server.
//
// Body layout (MS-RDPEAI 2.2.2):
//
//	[0:4]  FramesPerPacket (uint32)
//	[4:8]  initialFormat (uint32) — index into client's format list
func (h *Handler) handleOpen(body []byte) {
	if len(body) < 8 {
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "open body too short", slog.Int("len", len(body)))
		return
	}

	frames := binary.LittleEndian.Uint32(body[:4])
	if frames == 0 {
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "empty microphone packet requested")
		return
	}
	h.selectFormat(binary.LittleEndian.Uint32(body[4:8]), frames)
}

// handleFormatChange selects a new index into the negotiated format list.
func (h *Handler) handleFormatChange(body []byte) {
	if len(body) < 4 {
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "format change body too short", slog.Int("len", len(body)))
		return
	}
	h.selectFormat(binary.LittleEndian.Uint32(body[:4]), 0)
}

// selectFormat keeps the last confirmed stream, including its partial
// block, until both sides agree on a new format. A format change passes
// zero to reuse the frame count from Open.
func (h *Handler) selectFormat(idx, frames uint32) {
	h.sendMu.Lock()
	current := h.recording.Load()
	opening := frames != 0
	if !opening {
		if current == nil {
			h.sendMu.Unlock()
			return
		}
		frames = current.framesPerPacket
	}
	if uint64(idx) >= uint64(len(h.clientFormats)) {
		h.sendMu.Unlock()
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "format index out of range", slog.Uint64("idx", uint64(idx)))
		return
	}
	next := newRecording(h.clientFormats[idx], frames)
	if next == nil {
		h.sendMu.Unlock()
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "invalid microphone packet size", slog.Uint64("frames", uint64(frames)))
		return
	}
	if err := h.confirmFormat(idx, opening); err != nil {
		h.sendMu.Unlock()
		h.log.LogAttrs(context.Background(), slog.LevelError, "audio input format not confirmed", slog.Any("err", err))
		return
	}
	if !h.recording.CompareAndSwap(current, next) {
		h.sendMu.Unlock()
		return // Stop retired the old stream during confirmation.
	}
	h.IMAEncState = IMAEncState{}
	h.pendingPCM = h.pendingPCM[:0]
	h.sendMu.Unlock()

	// The callback may immediately call SendAudioData.
	callerFmt := next.pcm
	h.log.LogAttrs(context.Background(), slog.LevelInfo, "audio input format selected",
		slog.Uint64("formatIdx", uint64(idx)),
		slog.Uint64("rate", uint64(callerFmt.SamplesPerSec)),
		slog.Int("channels", int(callerFmt.Channels)),
		slog.Int("bits", int(callerFmt.BitsPerSample)),
	)
	if h.onOpen != nil {
		h.onOpen(callerFmt)
	}
}

// confirmFormat sends OPEN_REPLY with S_OK only on Open. In both cases
// FORMAT_CHANGE must precede the first packet using this index. The
// caller holds sendMu across both replies and the format switch.
func (h *Handler) confirmFormat(formatIdx uint32, opening bool) error {
	if opening {
		if err := h.sendFn([]byte{MsgOpenReply, 0, 0, 0, 0}); err != nil {
			return fmt.Errorf("send open reply: %w", err)
		}
	}
	var fmtChange [5]byte
	fmtChange[0] = MsgFormatChange
	binary.LittleEndian.PutUint32(fmtChange[1:5], formatIdx)
	if err := h.sendFn(fmtChange[:]); err != nil {
		return fmt.Errorf("send format change: %w", err)
	}
	return nil
}

// SendAudioData accepts PCM in the layout returned by [Handler.ActiveFormat].
// It sends the requested number of frames per PCM packet. For ADPCM it
// encodes 16-bit PCM in whole codec blocks. Incomplete input is buffered
// until the next call or discarded on Stop or a confirmed format switch.
// Empty input and calls outside a recording have no effect.
func (h *Handler) SendAudioData(pcm []byte) error {
	current := h.recording.Load()
	if current == nil || len(pcm) == 0 {
		return nil
	}

	h.sendMu.Lock()
	defer h.sendMu.Unlock()

	// Re-check under lock in case the channel closed or changed format.
	if h.recording.Load() != current {
		return nil
	}

	blockBytes := current.blockBytes
	for len(pcm) > 0 && h.Recording() {
		var block []byte
		if len(h.pendingPCM) == 0 && len(pcm) >= blockBytes {
			block, pcm = pcm[:blockBytes], pcm[blockBytes:]
		} else {
			n := min(blockBytes-len(h.pendingPCM), len(pcm))
			h.pendingPCM = append(h.pendingPCM, pcm[:n]...)
			pcm = pcm[n:]
			if len(h.pendingPCM) < blockBytes {
				break
			}
			block = h.pendingPCM
			h.pendingPCM = h.pendingPCM[:0]
		}

		if err := h.sendPacket(current, block); err != nil {
			return err
		}
	}
	return nil
}

// encodeBlock converts one complete PCM block and pads it to blockAlign.
func (h *Handler) encodeBlock(block []byte, tag uint16, channels, frames, align int) {
	h.encodeBuf = slices.Grow(h.encodeBuf[:0], frames*channels)[:frames*channels]
	for i := range h.encodeBuf {
		h.encodeBuf[i] = adpcm.ReadSample(block[2*i:])
	}
	if tag == WaveFormatIMAADPCM {
		h.adpcmBuf = slices.Grow(h.adpcmBuf[:0], align)
		data := EncodeIMAADPCM(h.encodeBuf, channels, frames, h.adpcmBuf, &h.IMAEncState)
		h.adpcmBuf = data[:align]
		clear(h.adpcmBuf[len(data):])
	} else {
		h.adpcmBuf = encodeMSADPCM(h.encodeBuf, channels, frames, align, h.adpcmBuf)
	}
}

// sendPacket encodes a complete block if needed, then announces and sends it.
func (h *Handler) sendPacket(current *recording, payload []byte) error {
	if f := current.wire; f.Tag != WaveFormatPCM {
		frames := len(payload) / int(current.pcm.BlockAlign)
		h.encodeBlock(payload, f.Tag, int(f.Channels), frames, int(f.BlockAlign))
		payload = h.adpcmBuf
	}
	if err := h.sendFn([]byte{MsgDataIncoming}); err != nil {
		return fmt.Errorf("audin: send data incoming: %w", err)
	}
	h.sendBuf = append(h.sendBuf[:0], MsgData)
	h.sendBuf = append(h.sendBuf, payload...)
	if err := h.sendFn(h.sendBuf); err != nil {
		return fmt.Errorf("audin: send data: %w", err)
	}
	return nil
}

// pcmFormat preserves the rate and channels of an ADPCM stream but
// requests raw 16-bit samples from the caller.
func pcmFormat(f AudioFormat) AudioFormat {
	if f.Tag == WaveFormatADPCM || f.Tag == WaveFormatIMAADPCM {
		return AudioFormat{
			Tag:            WaveFormatPCM,
			Channels:       f.Channels,
			SamplesPerSec:  f.SamplesPerSec,
			BitsPerSample:  16,
			BlockAlign:     f.Channels * 2,
			AvgBytesPerSec: f.SamplesPerSec * uint32(f.Channels) * 2,
		}
	}
	return f
}

// ADPCMSamplesPerBlock returns samples per channel, or zero for an
// unsupported codec or invalid block layout.
func ADPCMSamplesPerBlock(tag uint16, blockAlign, channels int, extraData []byte) int {
	return adpcm.SamplesPerBlock(tag, blockAlign, channels, extraData)
}

// Stop ends an active recording on channel or session close. A nil or
// idle handler has no recording to stop.
func (h *Handler) Stop() {
	if h == nil || h.recording.Swap(nil) == nil {
		return
	}
	// Finish any announced packet before notifying the caller. A sender
	// holding sendMu observes the stop between blocks of a large batch.
	h.sendMu.Lock()
	h.pendingPCM = h.pendingPCM[:0]
	h.sendMu.Unlock()
	h.log.LogAttrs(context.Background(), slog.LevelInfo, "audio input stopped")
	if h.onClose != nil {
		h.onClose()
	}
}

// decodeAudioFormat parses one AUDIO_FORMAT at the given offset.
// Returns the format and the number of bytes consumed.
func decodeAudioFormat(data []byte, off int) (AudioFormat, int, error) {
	if off < 0 || off > len(data)-audioFormatFixedSize {
		return AudioFormat{}, 0, fmt.Errorf("audin: audio format too short at offset %d", off)
	}
	f := AudioFormat{
		Tag:            binary.LittleEndian.Uint16(data[off:]),
		Channels:       binary.LittleEndian.Uint16(data[off+2:]),
		SamplesPerSec:  binary.LittleEndian.Uint32(data[off+4:]),
		AvgBytesPerSec: binary.LittleEndian.Uint32(data[off+8:]),
		BlockAlign:     binary.LittleEndian.Uint16(data[off+12:]),
		BitsPerSample:  binary.LittleEndian.Uint16(data[off+14:]),
	}
	cbSize := binary.LittleEndian.Uint16(data[off+16:])
	consumed := audioFormatFixedSize + int(cbSize)
	if consumed > len(data)-off {
		return AudioFormat{}, 0, fmt.Errorf("audin: audio format extra data overflows at offset %d", off)
	}
	if cbSize > 0 {
		f.ExtraData = make([]byte, cbSize)
		copy(f.ExtraData, data[off+audioFormatFixedSize:off+consumed])
	}
	return f, consumed, nil
}

// encodeAudioFormat writes one AUDIO_FORMAT at the given offset in buf.
// Returns the number of bytes written.
func encodeAudioFormat(buf []byte, off int, f *AudioFormat) int {
	extra := len(f.ExtraData)
	if extra > math.MaxUint16 || off < 0 || off > len(buf)-audioFormatFixedSize-extra {
		return 0
	}
	binary.LittleEndian.PutUint16(buf[off:], f.Tag)
	binary.LittleEndian.PutUint16(buf[off+2:], f.Channels)
	binary.LittleEndian.PutUint32(buf[off+4:], f.SamplesPerSec)
	binary.LittleEndian.PutUint32(buf[off+8:], f.AvgBytesPerSec)
	binary.LittleEndian.PutUint16(buf[off+12:], f.BlockAlign)
	binary.LittleEndian.PutUint16(buf[off+14:], f.BitsPerSample)
	cbSize := uint16(extra)
	binary.LittleEndian.PutUint16(buf[off+16:], cbSize)
	copy(buf[off+audioFormatFixedSize:], f.ExtraData)
	return audioFormatFixedSize + int(cbSize)
}
