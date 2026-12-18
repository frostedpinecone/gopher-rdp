package egfx

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// FuzzAVC420Metablock checks the split between metadata and NAL bytes.
func FuzzAVC420Metablock(f *testing.F) {
	f.Add([]byte{0, 0, 0, 0, 0x65})
	f.Add([]byte{1, 0, 0, 0, 1, 0, 2, 0, 3, 0, 4, 0, 22, 89, 0x67})
	f.Add([]byte{1, 0, 0, 0, 1, 0, 2, 0, 3, 0, 4, 0, 22})
	f.Add([]byte{0, 0, 0, 0x80})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff})
	f.Fuzz(func(t *testing.T, data []byte) {
		regions, nal, err := parseAVC420Metablock(data)
		var count uint64
		if len(data) >= 4 {
			count = uint64(binary.LittleEndian.Uint32(data))
		}
		end := 4 + count*10
		if end > uint64(len(data)) {
			if err == nil || regions != nil || nal != nil {
				t.Fatalf("accepted incomplete metadata for %d regions in %d bytes", count, len(data))
			}
			return
		}
		if err != nil || uint64(len(regions)) != count || !bytes.Equal(nal, data[end:]) {
			t.Fatalf("got %d regions and %d NAL bytes, want %d regions ending at %d: %v",
				len(regions), len(nal), count, end, err)
		}
	})
}

// TestAVC444Batch checks paired streams, signed origins and buffer reuse.
func TestAVC444Batch(t *testing.T) {
	h := drawingHandler(t, 3, 2)
	var frames []*H264Frame
	h.OnH264Frame(func(frame *H264Frame) { frames = append(frames, frame) })
	h.handleMapSurfaceToScaledOutput([]byte{
		1, 0, 0, 0, 0xfe, 0xff, 0xff, 0xff, 7, 0, 0, 0, 3, 0, 0, 0, 2, 0, 0, 0,
	})
	h.handleStartFrame([]byte{0, 0, 0, 0, 3, 0, 0, 0})
	wire := []byte{
		1, 0, CodecAVC444v2, 0, PixelFormatXRGB8888,
		1, 0, 0, 0, 3, 0, 2, 0, 14, 0, 0, 0,
		5, 0, 0, 0,
		0, 0, 0, 0, 0x65,
		0, 0, 0, 0, 0x66,
	}
	h.handleWireToSurface1(wire)
	if len(frames) != 0 {
		t.Fatalf("delivered %d streams before EndFrame", len(frames))
	}
	clear(wire)
	h.handleEndFrame([]byte{3, 0, 0, 0})
	if len(frames) != 2 {
		t.Fatalf("delivered %d streams, want 2", len(frames))
	}
	for i, frame := range frames {
		if frame.CodecMode != byte(i+1) || !frame.AVC444v2 || !bytes.Equal(frame.NALData, []byte{byte(0x65 + i)}) {
			t.Fatalf("stream %d changed during batching: %+v", i, frame)
		}
		if frame.OutputOriginX != -2 || frame.OutputOriginY != 7 || frame.Left != 1 || frame.Right != 3 {
			t.Fatalf("unexpected stream position: %+v", frame)
		}
	}
}

// TestAVC444Streams checks single-stream modes and paired error handling.
func TestAVC444Streams(t *testing.T) {
	for _, mode := range []byte{1, 2} {
		data := []byte{0, 0, 0, mode << 6, 0, 0, 0, 0, 0x67}
		frames, err := parseAVC444(data, H264Frame{})
		if err != nil || len(frames) != 1 {
			t.Fatalf("mode %d yielded %d frames, error %v", mode, len(frames), err)
		}
		if frames[0].CodecMode != mode || !bytes.Equal(frames[0].NALData, []byte{0x67}) {
			t.Fatalf("mode %d yielded %+v", mode, frames[0])
		}
	}

	// A complete first stream cannot be delivered on its own in mode 0.
	data := []byte{5, 0, 0, 0, 0, 0, 0, 0, 0x65, 1, 0, 0, 0}
	if frames, err := parseAVC444(data, H264Frame{}); err == nil || frames != nil {
		t.Fatalf("incomplete chroma yielded %d frames, error %v", len(frames), err)
	}
}
