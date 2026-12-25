package egfx

import (
	"encoding/binary"
	"fmt"
	"image"
	"slices"
)

// parseAVC420Metablock separates the region metadata from the NAL units.
// Rectangles form one array followed by a second array of quality pairs.
func parseAVC420Metablock(data []byte) ([]H264Region, []byte, error) {
	if len(data) < 4 {
		return nil, nil, fmt.Errorf("avc420 metablock too short: %d", len(data))
	}
	count := binary.LittleEndian.Uint32(data)
	data = data[4:]
	// Bound the count before converting to int or multiplying on 32-bit hosts.
	if uint64(count) > uint64(len(data)/10) {
		return nil, nil, fmt.Errorf("avc420 metablock truncated: %d regions in %d bytes", count, len(data))
	}

	n := int(count)
	rects, quality := data[:8*n], data[8*n:10*n]
	regions := make([]H264Region, n)
	for i := range regions {
		regions[i] = H264Region{
			Left:       binary.LittleEndian.Uint16(rects),
			Top:        binary.LittleEndian.Uint16(rects[2:]),
			Right:      binary.LittleEndian.Uint16(rects[4:]),
			Bottom:     binary.LittleEndian.Uint16(rects[6:]),
			QPVal:      quality[0],
			QualityVal: quality[1],
		}
		rects, quality = rects[8:], quality[2:]
	}
	return regions, data[10*n:], nil
}

// parseAVCFrame builds a frame that can outlive the ZGFX receive buffer.
func parseAVCFrame(data []byte, frame H264Frame, mode byte) (*H264Frame, error) {
	regions, nal, err := parseAVC420Metablock(data)
	if err != nil {
		return nil, err
	}
	frame.CodecMode = mode
	frame.Regions = regions
	frame.NALData = slices.Clone(nal)
	return &frame, nil
}

// parseAVC444 reads a luma stream, a chroma stream or both in that order.
// Validate both streams before making either available to the display.
func parseAVC444(data []byte, base H264Frame) ([]*H264Frame, error) {
	if len(data) < 4 {
		return nil, fmt.Errorf("avc444 header too short: %d", len(data))
	}
	header := binary.LittleEndian.Uint32(data)
	data = data[4:]
	switch mode := byte(header >> 30); mode {
	case 0:
		// The first length covers both the metadata and the luma NAL units.
		first := int(header & 0x3fffffff)
		if first < 4 || first > len(data) {
			return nil, fmt.Errorf("avc444 invalid luma length: %d", first)
		}
		luma, err := parseAVCFrame(data[:first:first], base, 1)
		if err != nil {
			return nil, fmt.Errorf("avc444 luma: %w", err)
		}
		chroma, err := parseAVCFrame(data[first:], base, 2)
		if err != nil {
			return nil, fmt.Errorf("avc444 chroma: %w", err)
		}
		return []*H264Frame{luma, chroma}, nil
	case 1, 2:
		frame, err := parseAVCFrame(data, base, mode)
		if err != nil {
			return nil, fmt.Errorf("avc444 stream %d: %w", mode, err)
		}
		return []*H264Frame{frame}, nil
	default:
		return nil, fmt.Errorf("avc444 invalid stream mode: %d", mode)
	}
}

// handleAVC decodes H.264 frames onto the surface, or without a decoder
// forwards complete ones immediately or at EndFrame.
func (h *Handler) handleAVC(surfID, codecID uint16, rect image.Rectangle, data []byte) {
	if h.onH264Frame == nil && h.newH264 == nil {
		h.log.Warn("AVC data but no H.264 callback set", "codecId", codecID)
		return
	}
	base := H264Frame{
		SurfaceID: surfID, AVC444v2: codecID == CodecAVC444v2,
		Left: rect.Min.X, Top: rect.Min.Y, Right: rect.Max.X, Bottom: rect.Max.Y,
	}
	var frames []*H264Frame
	if codecID == CodecAVC420 {
		frame, err := parseAVCFrame(data, base, 0)
		if err != nil {
			h.log.Error("AVC420 parse error", "err", err)
			return
		}
		frames = []*H264Frame{frame}
	} else {
		var err error
		frames, err = parseAVC444(data, base)
		if err != nil {
			h.log.Error("AVC444 parse error", "err", err)
			return
		}
		for _, frame := range frames {
			h.log.Debug("AVC444 frame", "codecMode", frame.CodecMode, "v2", frame.AVC444v2,
				"nalLen", len(frame.NALData), "regions", len(frame.Regions))
		}
	}
	if h.newH264 != nil {
		h.decodeH264(rect, frames)
		return
	}
	if h.inFrame {
		h.frameH264 = append(h.frameH264, frames)
		return
	}
	h.emitAVC(frames)
}

// emitAVC resolves the output at presentation, like emitBitmapRect.
// A hidden surface must not consume the receiver's first key picture.
func (h *Handler) emitAVC(frames []*H264Frame) {
	origin, mapped := h.outputMap[frames[0].SurfaceID]
	if !mapped || h.onH264Frame == nil {
		return
	}
	h.passed.Store(true)
	h.checkKey(frames)
	for _, frame := range frames {
		frame.OutputOriginX, frame.OutputOriginY = origin[0], origin[1]
		h.onH264Frame(frame)
	}
}
