package rfx

import (
	"context"
	"fmt"
)

// subbandInfo maps a block of coefficients to its quantization index.
type subbandInfo struct {
	start, count int
	quantIdx     int
}

// standardSubbands describes the standard 8x8, 16x16 and 32x32 bands.
var standardSubbands = [10]subbandInfo{
	{offHL1, 1024, 7}, {offLH1, 1024, 8}, {offHH1, 1024, 9},
	{offHL2, 256, 4}, {offLH2, 256, 5}, {offHH2, 256, 6},
	{offHL3, 64, 1}, {offLH3, 64, 2}, {offHH3, 64, 3},
	{offLL3, 64, 0},
}

// extrapolateSubbands includes the 9x9 LL3 band of the progressive codec.
var extrapolateSubbands = [10]subbandInfo{
	{0, 1023, 7}, {1023, 1023, 8}, {2046, 961, 9},
	{3007, 272, 4}, {3279, 272, 5}, {3551, 256, 6},
	{3807, 72, 1}, {3879, 72, 2}, {3951, 64, 3},
	{4015, 81, 0},
}

// parseQuantValues unpacks the ten subbands, low nibble first.
func parseQuantValues(data []byte) [10]uint8 {
	return [10]uint8{
		data[0] & 0x0F, // [0] LL3
		data[0] >> 4,   // [1] HL3
		data[1] & 0x0F, // [2] LH3
		data[1] >> 4,   // [3] HH3
		data[2] & 0x0F, // [4] HL2
		data[2] >> 4,   // [5] LH2
		data[3] & 0x0F, // [6] HH2
		data[3] >> 4,   // [7] HL1
		data[4] & 0x0F, // [8] LH1
		data[4] >> 4,   // [9] HH1
	}
}

// computeShift combines the two four-bit quantizers for each subband.
func computeShift(quant, progressive [10]uint8) [10]uint8 {
	var shift [10]uint8
	for i := range shift {
		shift[i] = max(quant[i]+progressive[i], 1) - 1
	}
	return shift
}

// decodeTile reconstructs the three components, then renders their copy.
func (d *Decoder) decodeTile(w *tileWorkBuf, r *regionData, job *tileJob) DecodedTile {
	tc := job.tc
	var progressive progQuantEntry
	if job.quality != 0xff && int(job.quality) < len(r.progressive) {
		progressive = r.progressive[job.quality]
	}
	tables := [3][10]uint8{progressive.y, progressive.cb, progressive.cr}
	if job.kind != blockTileUpgr {
		tc.extrapolate = r.extrapolate
	}
	for i, index := range job.quant {
		var quant [10]uint8
		if int(index) < len(r.quants) {
			quant = r.quants[index]
		}
		c := &tc.components[i]
		shift := computeShift(quant, tables[i])
		if job.kind == blockTileUpgr {
			d.upgrade(c, job, i, quant, tables[i], shift)
			copy(w.coeffs[i][:], c.values[:])
		} else {
			c.decode(w.coeffs[i][:], job.streams[i], shift, tc.extrapolate, job.difference)
		}
	}
	buf := tc.render(w)
	if d.log.Enabled(context.Background(), levelTrace) {
		d.log.Log(context.Background(), levelTrace, "decoded progressive tile",
			"xIdx", job.key[0], "yIdx", job.key[1], "kind", job.kind, "quality", job.quality,
			"difference", job.difference, "Y_HL1", fmt.Sprint(tc.components[0].values[:5]),
			"px[0,0]", [4]byte(buf[:4]))
	}
	return DecodedTile{X: job.key[0] * tileSize, Y: job.key[1] * tileSize, Data: buf}
}

// decode preserves the transmitted signs before inverse quantization.
// Difference tiles add the delta to the previous reconstruction, but
// the sign stream for the next upgrade describes the delta alone.
func (c *component) decode(work []int16, data []byte, shift [10]uint8, extrapolate, difference bool) {
	rlgrDecode(work, data, rlgr1)
	fillSignBuffer(c.signs[:], work)
	dequantizeShift(work, shift, extrapolate)
	if difference {
		for i := range work {
			work[i] += c.values[i]
		}
	}
	copy(c.values[:], work)
	for i, v := range shift {
		c.bitPos[i] = v + 1
	}
}

// fillSignBuffer records -1, 0 or 1 for each transmitted coefficient.
func fillSignBuffer(dst, coeffs []int16) []int16 {
	dst = dst[:len(coeffs)]
	for i, v := range coeffs {
		dst[i] = (v >> 15) | ((-v >> 15) & 1)
	}
	return dst
}

// dequantizeShift reverses LL3 differencing before scaling that band.
// Standard and extrapolated tiles have different LL3 sizes and offsets.
func dequantizeShift(coeffs []int16, shift [10]uint8, extrapolate bool) {
	if len(coeffs) < tileSize*tileSize {
		return
	}
	bands := &standardSubbands
	if extrapolate {
		bands = &extrapolateSubbands
	}
	for _, b := range bands {
		values := coeffs[b.start : b.start+b.count]
		if b.quantIdx == 0 {
			differentialDecode(values, b.count)
		}
		s := shift[b.quantIdx]
		if s != 0 {
			for i := range values {
				values[i] <<= s
			}
		}
	}
}

// differentialDecode restores a running sum of LL3 differences.
func differentialDecode(coeffs []int16, n int) {
	for i := 1; i < min(n, len(coeffs)); i++ {
		coeffs[i] += coeffs[i-1]
	}
}

// render transforms scratch coefficients in place, keeping a private
// copy of the pixels for subsequent redraws after the tile is released.
func (tc *tileCoeffs) render(w *tileWorkBuf) []byte {
	out := GetTileBuffer()
	y, cb, cr := w.coeffs[0][:], w.coeffs[1][:], w.coeffs[2][:]
	if tc.extrapolate {
		inverseDWTExtAndConvert(y, cb, cr, w.dwtTmp[:], out)
	} else {
		for i := range w.coeffs {
			inverseDWT(w.coeffs[i][:], w.dwtTmp[:])
		}
		ycbcrToRGBA(out, y, cb, cr)
	}
	if tc.pixels == nil {
		tc.pixels = make([]byte, tileSize*tileSize*4)
	}
	copy(tc.pixels, out)
	return out
}

// ycbcrToRGBA converts a tile to opaque RGBA. The transform leaves five
// fractional bits in each component and the color matrix carries another
// sixteen. Widen the products before combining them to avoid wraparound.
func ycbcrToRGBA(out []byte, y, cb, cr []int16) {
	const n = tileSize * tileSize
	y, cb, cr = y[:n], cb[:n], cr[:n]
	out = out[:4*n]
	for i, v := range y {
		yy := (int64(v) + 4096) << 16
		u, w := int64(cb[i]), int64(cr[i])
		out[4*i] = clampByte((yy + w*91916) >> 21)
		out[4*i+1] = clampByte((yy - u*22527 - w*46819) >> 21)
		out[4*i+2] = clampByte((yy + u*115992) >> 21)
		out[4*i+3] = 0xff
	}
}

// clampByte saturates a color channel to the display range.
func clampByte(v int64) byte {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return byte(v)
}
