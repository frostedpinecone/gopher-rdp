package rfx

import (
	"encoding/binary"
	"log/slog"
	"math"
	"slices"
	"testing"
)

// TestRLGR1DecodeZeroData checks empty input in single-value mode.
func TestRLGR1DecodeZeroData(t *testing.T) {
	out := rlgrDecode(make([]int16, 10), nil, rlgr1)
	if len(out) != 10 {
		t.Fatalf("expected 10 coefficients, got %d", len(out))
	}
	for i, v := range out {
		if v != 0 {
			t.Fatalf("coefficient[%d] = %d, want 0", i, v)
		}
	}
}

// TestRLGRModes checks zero runs, sign coding and the RLGR3 pair split.
func TestRLGRModes(t *testing.T) {
	for _, tc := range []struct {
		mode rlgrMode
		data []byte
		want []int16
	}{
		// 001 10 skips 2+2+2 zeroes. The final 100 encodes -1.
		{rlgr1, []byte{0x34}, []int16{0, 0, 0, 0, 0, 0, -1}},
		// The first five bits encode +1, then single Rice codes follow.
		{rlgr1, []byte{0x84, 0xf0}, []int16{1, -1, 0, 2}},
		// A quotient with no terminating zero cannot supply a value.
		{rlgr1, []byte{0x87}, []int16{1, 0, 0}},
		// A sum of 3 splits into codes 1 and 2 using two bits.
		{rlgr3, []byte{0x87, 0x20}, []int16{1, -1, 1}},
		{rlgr3, []byte{0x87, 0x20}, []int16{1, -1}},
		// The first member cannot exceed the sum of the pair.
		{rlgr3, []byte{0x86, 0xc0}, []int16{1, 0, 0}},
	} {
		got := rlgrDecode(make([]int16, len(tc.want)), tc.data, tc.mode)
		if !slices.Equal(got, tc.want) {
			t.Errorf("RLGR%d %x = %v, want %v", tc.mode, tc.data, got, tc.want)
		}
	}
}

// TestRLGR3DecodeZeroData checks empty input in paired mode.
func TestRLGR3DecodeZeroData(t *testing.T) {
	out := rlgrDecode(make([]int16, 10), nil, rlgr3)
	if len(out) != 10 {
		t.Fatalf("expected 10 coefficients, got %d", len(out))
	}
}

// TestInverseDWT1D checks reconstruction of a constant signal.
func TestInverseDWT1D(t *testing.T) {
	low := make([]int16, 4)
	high := make([]int16, 4)
	out := make([]int16, 8)
	inverseDWT1D(out, low, high, 4)
	for i, v := range out {
		if v != 0 {
			t.Fatalf("out[%d] = %d, want 0", i, v)
		}
	}
}

// TestInverseDWTIdentity checks an all-zero standard tile.
func TestInverseDWTIdentity(t *testing.T) {
	coeffs := make([]int16, 4096)
	result := inverseDWT(coeffs, make([]int16, 4096))
	if len(result) != 4096 {
		t.Fatalf("result length = %d, want 4096", len(result))
	}
}

// TestInverseDWTExtrapolateIdentity checks an all-zero extended tile.
func TestInverseDWTExtrapolateIdentity(t *testing.T) {
	coeffs := make([]int16, 4096)
	result := inverseDWTExtrapolate(coeffs, make([]int16, 4096))
	if len(result) != 4096 {
		t.Fatalf("result length = %d, want 4096", len(result))
	}
}

// TestInverseDWTExtrapolateUniform checks a constant extended tile.
func TestInverseDWTExtrapolateUniform(t *testing.T) {
	// Set LL3 to uniform value, all other bands zero.
	// DWT should propagate DC uniformly: output = LL3 value everywhere.
	coeffs := make([]int16, 4096)
	for i := 4015; i < 4015+81; i++ {
		coeffs[i] = 100
	}
	result := inverseDWTExtrapolate(coeffs, make([]int16, 4096))
	center := result[32*64+32]
	t.Logf("center pixel = %d (want 100)", center)
	// Check several pixels
	for _, pos := range [][2]int{{0, 0}, {32, 32}, {63, 63}, {0, 63}, {63, 0}} {
		v := result[pos[1]*64+pos[0]]
		t.Logf("pixel(%d,%d) = %d", pos[0], pos[1], v)
	}
	if center < 90 || center > 110 {
		t.Fatalf("center pixel = %d, want ~100 (DWT amplifying by %.1fx)", center, float64(center)/100.0)
	}
}

// TestInverseDWTStandardUniform checks a constant standard tile.
func TestInverseDWTStandardUniform(t *testing.T) {
	// Same test for standard DWT: LL3 at offset 4032, size 64 (8x8)
	coeffs := make([]int16, 4096)
	for i := 4032; i < 4032+64; i++ {
		coeffs[i] = 100
	}
	result := inverseDWT(coeffs, make([]int16, 4096))
	center := result[32*64+32]
	t.Logf("center pixel = %d (want 100)", center)
	if center < 90 || center > 110 {
		t.Fatalf("center pixel = %d, want ~100 (DWT amplifying by %.1fx)", center, float64(center)/100.0)
	}
}

// TestExtBandCounts checks asymmetric band sizes at each level.
func TestExtBandCounts(t *testing.T) {
	tests := []struct {
		level      int
		wantL      int
		wantH      int
		wantOutput int
	}{
		{1, 33, 31, 64},
		{2, 17, 16, 33},
		{3, 9, 8, 17},
	}
	for _, tc := range tests {
		l := extBandL(tc.level)
		h := extBandH(tc.level)
		if l != tc.wantL {
			t.Errorf("extBandL(%d) = %d, want %d", tc.level, l, tc.wantL)
		}
		if h != tc.wantH {
			t.Errorf("extBandH(%d) = %d, want %d", tc.level, h, tc.wantH)
		}
		if l+h != tc.wantOutput {
			t.Errorf("extBandL(%d)+extBandH(%d) = %d, want %d", tc.level, tc.level, l+h, tc.wantOutput)
		}
	}
}

// TestExtrapolateSubbandSizes checks offsets across a full tile.
func TestExtrapolateSubbandSizes(t *testing.T) {
	// Verify extrapolate subband sizes sum to 4096
	total := 0
	for _, s := range extrapolateSubbands {
		total += s.count
	}
	if total != 4096 {
		t.Fatalf("extrapolate subband total = %d, want 4096", total)
	}

	// Verify offsets are contiguous
	off := 0
	for i, s := range extrapolateSubbands {
		if s.start != off {
			t.Errorf("subband[%d] start = %d, want %d", i, s.start, off)
		}
		off += s.count
	}
}

// TestProgressiveDecodeSyncOnly checks a standalone sync block.
func TestProgressiveDecodeSyncOnly(t *testing.T) {
	dec := NewDecoder(slog.Default())

	buf := make([]byte, 14)
	binary.LittleEndian.PutUint16(buf[0:2], blockSync)
	binary.LittleEndian.PutUint32(buf[2:6], 14)
	binary.LittleEndian.PutUint32(buf[6:10], 0xCACCACCA)
	binary.LittleEndian.PutUint32(buf[10:14], 0x0100)

	regions, err := dec.Decode(buf, 1)
	if err != nil {
		t.Fatalf("Decode error: %v", err)
	}
	if len(regions) != 0 {
		t.Fatalf("expected 0 regions from sync-only stream, got %d", len(regions))
	}
}

// TestYCbCrToRGBA checks the neutral gray midpoint.
func TestYCbCrToRGBA(t *testing.T) {
	y := make([]int16, 64*64)
	cb := make([]int16, 64*64)
	cr := make([]int16, 64*64)
	// Y=0 + 128 offset = 128 → should give R=G=B=128 (neutral gray)
	result := make([]byte, 64*64*4)
	ycbcrToRGBA(result, y, cb, cr)
	if len(result) != 64*64*4 {
		t.Fatalf("result length = %d, want %d", len(result), 64*64*4)
	}
	r, g, b := result[0], result[1], result[2]
	if r != 128 || g != 128 || b != 128 {
		t.Fatalf("pixel[0] = R=%d G=%d B=%d, want 128,128,128", r, g, b)
	}
}

// TestDifferentialDecode checks LL3 running sums.
func TestDifferentialDecode(t *testing.T) {
	coeffs := []int16{10, 5, -3, 2}
	differentialDecode(coeffs, 4)
	want := []int16{10, 15, 12, 14}
	for i, v := range coeffs {
		if v != want[i] {
			t.Fatalf("coeffs[%d] = %d, want %d", i, v, want[i])
		}
	}
}

// TestDequantizeShiftStandard checks all ten standard subbands.
func TestDequantizeShiftStandard(t *testing.T) {
	coeffs := make([]int16, 4096)
	// Put a marker value of 1 at the start of each standard subband
	coeffs[offHL1] = 1
	coeffs[offLH1] = 1
	coeffs[offHH1] = 1
	coeffs[offHL2] = 1
	coeffs[offLH2] = 1
	coeffs[offHH2] = 1
	coeffs[offHL3] = 1
	coeffs[offLH3] = 1
	coeffs[offHH3] = 1
	coeffs[offLL3] = 1

	// Shift of 2 for all subbands (= quant 3, progQuant 0 → 3+0-1=2)
	shift := [10]uint8{2, 2, 2, 2, 2, 2, 2, 2, 2, 2}
	dequantizeShift(coeffs, shift, false)

	checks := []struct {
		off  int
		name string
	}{
		{offHL1, "HL1"},
		{offLH1, "LH1"},
		{offHH1, "HH1"},
		{offHL2, "HL2"},
		{offLH2, "LH2"},
		{offHH2, "HH2"},
		{offHL3, "HL3"},
		{offLH3, "LH3"},
		{offHH3, "HH3"},
		{offLL3, "LL3"},
	}
	for _, c := range checks {
		if coeffs[c.off] != 4 {
			t.Errorf("%s at offset %d = %d, want 4", c.name, c.off, coeffs[c.off])
		}
	}
}

// TestDequantizeShiftExtrapolate checks all ten extended subbands.
func TestDequantizeShiftExtrapolate(t *testing.T) {
	coeffs := make([]int16, 4096)
	// Put marker values at extrapolate subband starts
	for _, s := range extrapolateSubbands {
		coeffs[s.start] = 1
	}

	shift := [10]uint8{2, 2, 2, 2, 2, 2, 2, 2, 2, 2}
	dequantizeShift(coeffs, shift, true)

	// All markers should be shifted to 4 (1 << 2)
	for i, s := range extrapolateSubbands {
		if coeffs[s.start] != 4 {
			t.Errorf("subband[%d] at offset %d = %d, want 4", i, s.start, coeffs[s.start])
		}
	}
}

// TestComputeShift checks combined quantization shifts.
func TestComputeShift(t *testing.T) {
	quant := [10]uint8{6, 6, 6, 6, 6, 6, 6, 6, 6, 6}
	progQuant := [10]uint8{1, 2, 0, 1, 0, 0, 0, 0, 0, 0}
	shift := computeShift(quant, progQuant)
	// shift[0] = 6+1-1 = 6
	// shift[1] = 6+2-1 = 7
	// shift[2] = 6+0-1 = 5
	// shift[3] = 6+1-1 = 6
	// rest = 6+0-1 = 5
	want := [10]uint8{6, 7, 5, 6, 5, 5, 5, 5, 5, 5}
	if shift != want {
		t.Errorf("computeShift = %v, want %v", shift, want)
	}
}

// TestParseQuantValues checks the packed subband table.
func TestParseQuantValues(t *testing.T) {
	got := parseQuantValues([]byte{0x10, 0x32, 0x54, 0x76, 0x98})
	if want := [10]uint8{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}; got != want {
		t.Fatalf("quantizers = %v, want %v", got, want)
	}
}

// TestFillSignBuffer checks positive, negative and zero signs.
func TestFillSignBuffer(t *testing.T) {
	coeffs := []int16{5, -3, 0, 1, -1, 0}
	sign := fillSignBuffer(make([]int16, len(coeffs)), coeffs)
	want := []int16{1, -1, 0, 1, -1, 0}
	for i, v := range sign {
		if v != want[i] {
			t.Errorf("sign[%d] = %d, want %d", i, v, want[i])
		}
	}
}

// TestSrlReadZeroRun checks the initial two-value run.
func TestSrlReadZeroRun(t *testing.T) {
	// SRL stream with a 0 bit (long zero run) when k=1 (kp=8, k=8/8=1)
	// This should produce a run of 2^1 = 2 zeros
	state := &srlState{kp: 8}
	srl := &bitReader{data: []byte{0x00}} // all zero bits

	// First call: bit=0, nz=2^1=2, nz--, return 0
	v := srlRead(srl, state, 2)
	if v != 0 {
		t.Fatalf("srlRead[0] = %d, want 0", v)
	}
	// Second call: nz=1, nz--, return 0
	v = srlRead(srl, state, 2)
	if v != 0 {
		t.Fatalf("srlRead[1] = %d, want 0", v)
	}
}

// TestUpgradeBlockLL checks raw bits in the low-frequency band.
func TestUpgradeBlockLL(t *testing.T) {
	// LL band: reads directly from RAW, no sign routing
	current := make([]int16, 4)
	sign := make([]int16, 4)
	srl := &bitReader{}
	raw := &bitReader{data: []byte{0xA5}} // 10100101 → reads of 2 bits: 10=2, 10=2, 01=1, 01=1
	state := &srlState{kp: 8}

	upgradeBlock(current, sign, srl, raw, state, 1, 2, false) // shift=1, numBits=2, nonLL=false
	// current[0] += 2 << 1 = 4
	// current[1] += 2 << 1 = 4
	// current[2] += 1 << 1 = 2
	// current[3] += 1 << 1 = 2
	want := []int16{4, 4, 2, 2}
	for i, v := range current {
		if v != want[i] {
			t.Errorf("current[%d] = %d, want %d", i, v, want[i])
		}
	}
}

// TestExtrapolateDWTWithShift checks scaling of LL3 differences.
func TestExtrapolateDWTWithShift(t *testing.T) {
	// Simulate the actual decode pipeline: RLGR1 → dequantize → DWT
	// RLGR1 produces delta-encoded LL3: first value + deltas.
	// For uniform black: first=-2, all deltas=0 → diff decode → all -2 → shift <<6 → all -128
	coeffs := make([]int16, 4096)
	coeffs[4015] = -2 // delta-encoded: first value, rest = 0 (deltas)

	shift := [10]uint8{6, 6, 6, 7, 9, 9, 10, 9, 9, 10}
	dequantizeShift(coeffs, shift, true)

	t.Logf("LL3[0..4] after dequant+diffDecode: %v", coeffs[4015:4020])

	result := inverseDWTExtrapolate(coeffs, make([]int16, 4096))
	center := result[32*64+32]
	t.Logf("center pixel after DWT: %d (want -128)", center)

	if center < -150 || center > -100 {
		t.Fatalf("center pixel = %d, want ~-128 (amplification factor: %.1f)", center, float64(center)/-128.0)
	}
}

// TestExtrapolateDWTServerValues checks scaled black levels.
func TestExtrapolateDWTServerValues(t *testing.T) {
	coeffs := make([]int16, 4096)
	coeffs[4015] = -64
	shift := [10]uint8{6, 6, 6, 7, 9, 9, 10, 9, 9, 10}
	dequantizeShift(coeffs, shift, true)
	pixels := inverseDWTExtrapolate(coeffs, make([]int16, 4096))
	for i, v := range pixels {
		if v != -4096 {
			t.Fatalf("black luma[%d] = %d, want -4096", i, v)
		}
	}
}

// TestExtrapolateDWTWithDiffDecode checks LL3 reconstruction.
func TestExtrapolateDWTWithDiffDecode(t *testing.T) {
	// Test differential decode behavior for LL3.
	// If the first LL3 value is -2 and all others are 0 (delta-encoded),
	// differential decode should produce: [-2, -2, -2, ...] (running sum).
	coeffs := make([]int16, 4096)
	coeffs[4015] = -2 // first LL3 value, rest are 0 (deltas)

	// Manually run differential decode + shift for LL3
	differentialDecode(coeffs[4015:4015+81], 81)

	t.Logf("LL3 after diff decode [0..8]: %v", coeffs[4015:4024])

	// All values should be -2 (running sum of -2 + 0 + 0 + ...)
	for i := 4015; i < 4015+81; i++ {
		if coeffs[i] != -2 {
			t.Fatalf("LL3[%d] = %d, want -2", i-4015, coeffs[i])
		}
	}

	// Now shift by 6
	for i := 4015; i < 4015+81; i++ {
		coeffs[i] <<= 6
	}

	t.Logf("LL3 after shift [0..4]: %v", coeffs[4015:4020])

	// Should be -128
	if coeffs[4015] != -128 {
		t.Fatalf("LL3[0] after shift = %d, want -128", coeffs[4015])
	}

	result := inverseDWTExtrapolate(coeffs, make([]int16, 4096))
	center := result[32*64+32]
	t.Logf("center pixel = %d (want -128)", center)
	if center != -128 {
		t.Fatalf("center pixel = %d, want -128", center)
	}
}

// TestExtrapolateDWTHighFreq compares four-column and scalar lifting
// with distinct signed high-frequency samples, including the final rows.
func TestExtrapolateDWTHighFreq(t *testing.T) {
	for level := 1; level <= 3; level++ {
		nLow, nHigh := extBandL(level), extBandH(level)
		low, high := make([]int16, nLow*4), make([]int16, nHigh*4)
		for i := range low {
			low[i] = int16(i*37 - 2400)
		}
		for i := range high {
			high[i] = int16(600 - i*19)
		}
		high[0], high[3] = math.MinInt16, math.MaxInt16
		want := make([]int16, len(low)+len(high))
		got := make([]int16, len(want))
		for col := range 4 {
			idwtVertCol1(low, 4, high, 4, want, 4, nLow, nHigh, col)
		}
		idwtVertCol4(low, 4, high, 4, got, 4, nLow, nHigh, 0)
		for i, v := range got {
			if v != want[i] {
				t.Fatalf("level %d, row %d, col %d = %d, want %d", level, i/4, i%4, v, want[i])
			}
		}
	}
}

// TestColorLimits checks saturated channels and the last pixel of a tile.
func TestColorLimits(t *testing.T) {
	const n = tileSize * tileSize
	var y, cb, cr [n]int16
	var pixels [n * 4]byte
	y[0] = math.MaxInt16
	cb[1], cr[1] = math.MaxInt16, math.MinInt16
	cb[n-1], cr[n-1] = math.MinInt16, math.MaxInt16
	ycbcrToRGBA(pixels[:], y[:], cb[:], cr[:])
	for i, want := range map[int][4]byte{
		0: {255, 255, 255, 255}, 1: {0, 255, 255, 255}, 2: {128, 128, 128, 255}, n - 1: {255, 0, 0, 255},
	} {
		if got := [4]byte(pixels[i*4:]); got != want {
			t.Errorf("pixel %d = %v, want %v", i, got, want)
		}
	}
}

// TestShortRuns checks a pending SRL value followed by a zero-length run.
func TestShortRuns(t *testing.T) {
	// 11 starts a one-zero run. Sign 1 and magnitude 01 encode -2.
	// 1 starts a run of length zero, then 0 and 1 encode +1.
	srl := bitReader{data: []byte{0xed}}
	state := srlState{kp: 8}
	for i, want := range []int16{0, -2, 1} {
		if got := srlRead(&srl, &state, 2); got != want {
			t.Fatalf("SRL value %d = %d, want %d", i, got, want)
		}
	}
	if got := srlRead(&srl, &state, 2); got != 0 {
		t.Fatalf("empty stream yielded %d", got)
	}
}

// TestShortRunEnd checks sign and magnitude fields at the end of SRL.
func TestShortRunEnd(t *testing.T) {
	// Each suffix starts with 10, a run of zero length. One precision
	// bit needs only a sign. Two also need the unary magnitude.
	for _, tc := range []struct {
		data      byte
		skip      int
		precision uint8
		want      int16
	}{
		{0x02, 6, 1, 0}, // 10
		{0x04, 5, 1, 1}, // 100
		{0x04, 5, 2, 0}, // 100
		{0x11, 3, 2, 2}, // 10001
	} {
		srl := bitReader{data: []byte{tc.data}}
		srl.readBits(tc.skip)
		state := srlState{kp: 8}
		if got := srlRead(&srl, &state, tc.precision); got != tc.want || srl.remaining() != 0 {
			t.Errorf("SRL %b at precision %d = %d, want %d, %d bits left",
				tc.data, tc.precision, got, tc.want, srl.remaining())
		}
	}
}

// TestFusedDWTConvertMatchesSeparate checks both rendering paths.
func TestFusedDWTConvertMatchesSeparate(t *testing.T) {
	// Verify that inverseDWTExtAndConvert produces identical RGBA output
	// to separate inverseDWTExtrapolate + ycbcrToRGBA.
	const n = tileSize * tileSize

	// Create test coefficients: LL3 = -2 (maps to gray after DWT+ICT).
	makeCoeffs := func() []int16 {
		c := make([]int16, n)
		for i := 4015; i < n; i++ { // LL3 region for extrapolate
			c[i] = -2
		}
		// Add some high-freq noise
		c[100] = 5
		c[200] = -3
		c[3900] = 7
		return c
	}

	// Reference: separate DWT + color convert
	yRef, cbRef, crRef := makeCoeffs(), makeCoeffs(), makeCoeffs()
	tmp := make([]int16, 3*4096)
	yPixels := inverseDWTExtrapolate(yRef, tmp[:4096])
	cbPixels := inverseDWTExtrapolate(cbRef, tmp[:4096])
	crPixels := inverseDWTExtrapolate(crRef, tmp[:4096])
	ref := make([]byte, n*4)
	ycbcrToRGBA(ref, yPixels, cbPixels, crPixels)

	// Fused path
	yFused, cbFused, crFused := makeCoeffs(), makeCoeffs(), makeCoeffs()
	got := make([]byte, n*4)
	inverseDWTExtAndConvert(yFused, cbFused, crFused, tmp, got)

	for i := range ref {
		if got[i] != ref[i] {
			pixel := i / 4
			channel := i % 4
			t.Fatalf("mismatch at byte %d (pixel %d, channel %d): got %d, want %d",
				i, pixel, channel, got[i], ref[i])
		}
	}
}

// benchmarkTile builds a repeatable compressed tile for each worker.
func benchmarkTile() (*Decoder, *regionData, *tileJob) {
	data := make([]byte, 400)
	for i := range data {
		data[i] = byte((i*73 + 29) & 0xff)
	}
	r := &regionData{
		quants:      [][10]uint8{{7, 7, 7, 8, 10, 10, 11, 10, 10, 11}},
		extrapolate: true,
	}
	job := &tileJob{kind: blockTileSimple, quality: 0xff, tc: &tileCoeffs{}, streams: [6][]byte{data, data, data}}
	return NewDecoder(slog.New(slog.DiscardHandler)), r, job
}

// BenchmarkDecodeTileData measures decoding one tile and returning it.
func BenchmarkDecodeTileData(b *testing.B) {
	d, r, job := benchmarkTile()
	for b.Loop() {
		tile := d.decodeTile(&d.pool[0], r, job)
		ReleaseTileBuffer(tile.Data)
	}
}

// BenchmarkDecodeTileDataParallel measures concurrent tile throughput.
func BenchmarkDecodeTileDataParallel(b *testing.B) {
	b.RunParallel(func(pb *testing.PB) {
		d, r, job := benchmarkTile()
		for pb.Next() {
			tile := d.decodeTile(&d.pool[0], r, job)
			ReleaseTileBuffer(tile.Data)
		}
	})
}

// TestInt16Wrap checks signed 16-bit wraparound.
func TestInt16Wrap(t *testing.T) {
	// Preserve both the sign bit and the low bits of an overflowing sum.
	tests := []struct {
		v    int32
		want int16
	}{
		{0, 0},
		{100, 100},
		{-100, -100},
		{32767, 32767},
		{32768, -32768}, // wraps, not clamps
		{-32768, -32768},
		{-32769, 32767}, // wraps, not clamps
		{40000, -25536}, // 40000 - 65536 = -25536
	}
	for _, tc := range tests {
		got := low16(int(tc.v))
		if got != tc.want {
			t.Errorf("low16(%d) = %d, want %d", tc.v, got, tc.want)
		}
	}
}
