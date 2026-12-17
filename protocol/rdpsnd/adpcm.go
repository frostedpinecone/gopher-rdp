package rdpsnd

import (
	"math"
	"slices"

	"github.com/frostedpinecone/gopher-rdp/protocol/internal/adpcm"
)

// decodeBlocks decodes complete ADPCM blocks into interleaved PCM.
// Check the block shape before sizing the reusable output buffer.
func decodeBlocks(tag uint16, src []byte, channels, frames, align int, dst []int16) []int16 {
	if !adpcm.ValidBlock(tag, align, channels, frames) {
		return dst[:0]
	}
	blocks := len(src) / align
	stride := frames * channels
	if blocks > math.MaxInt/2/stride {
		return dst[:0]
	}
	n := blocks * stride
	dst = slices.Grow(dst[:0], n)[:n]
	for i := range blocks {
		block := src[i*align : (i+1)*align]
		out := dst[i*stride : (i+1)*stride]
		if tag == adpcm.TagIMA {
			decodeIMABlock(block, channels, frames, out)
		} else {
			decodeMSBlock(block, channels, out)
		}
	}
	return dst
}

// decodeIMABlock reads a predictor followed by low-nibble-first pairs.
func decodeIMABlock(block []byte, channels, frames int, dst []int16) {
	data := block[4*channels:]
	for ch := range channels {
		header := block[4*ch:]
		dec := adpcm.IMA{
			Predictor: adpcm.ReadSample(header),
			Index:     min(int(header[2]), len(adpcm.Steps)-1),
		}
		dst[ch] = dec.Predictor
		for frame := 1; frame < frames; frame += 2 {
			pair := data[adpcm.IMAOffset(frame/2, ch, channels)]
			i := frame*channels + ch
			dst[i] = dec.Decode(pair & 15)
			if frame+1 < frames {
				dst[i+channels] = dec.Decode(pair >> 4)
			}
		}
	}
}

// decodeMSBlock restores the older header sample first, then the newer
// one, followed by high-nibble-first codes in interleaved channel order.
func decodeMSBlock(block []byte, channels int, dst []int16) {
	var dec [2]adpcm.MS
	for ch := range channels {
		ci := int(block[ch])
		if ci >= len(adpcm.Coefficients) {
			ci = 0
		}
		dec[ch] = adpcm.MS{
			Coeff: adpcm.Coefficients[ci],
			Delta: max(16, int32(adpcm.ReadSample(block[channels+2*ch:]))),
			Newer: adpcm.ReadSample(block[3*channels+2*ch:]),
			Older: adpcm.ReadSample(block[5*channels+2*ch:]),
		}
		dst[ch] = dec[ch].Older
		dst[channels+ch] = dec[ch].Newer
	}
	data := block[7*channels:]
	out := dst[2*channels:]
	second := &dec[0]
	if channels == 2 {
		second = &dec[1]
	}
	for i := 0; i < len(out); i += 2 {
		pair := data[i/2]
		out[i] = dec[0].Decode(pair >> 4)
		if i+1 < len(out) {
			out[i+1] = second.Decode(pair & 15)
		}
	}
}
