package rfx

import "math"

// upgrade refines one cached color component. Each band gains as many
// precision bits as its bit position decreased since the previous tile.
func (d *Decoder) upgrade(c *component, job *tileJob, index int, quant, progressive, shift [10]uint8) {
	var numBits [10]uint8
	for i, old := range c.bitPos {
		next := quant[i] + progressive[i]
		if old > next {
			numBits[i] = old - next
		}
		c.bitPos[i] = next
	}
	srl, raw := job.streams[2*index], job.streams[2*index+1]
	usedSRL, usedRaw := upgradeComponent(c.values[:], c.signs[:], srl, raw, shift, numBits, job.tc.extrapolate)
	if usedSRL != len(srl) || usedRaw != len(raw) {
		d.log.Warn("UPGRADE bitstream mismatch", "xIdx", job.key[0], "yIdx", job.key[1],
			"component", index, "srlExpect", len(srl), "srlUsed", usedSRL, "rawExpect", len(raw), "rawUsed", usedRaw)
	}
}

// upgradeComponent routes refinement bits using the base tile's layout.
// LL3 always uses the raw stream. Other bands also use the sign history.
func upgradeComponent(current, sign []int16, srlData, rawData []byte,
	shift, numBits [10]uint8, extrapolate bool) (int, int) {
	bands := &standardSubbands
	if extrapolate {
		bands = &extrapolateSubbands
	}
	srl := bitReader{data: srlData}
	raw := bitReader{data: rawData}
	state := srlState{kp: 8}
	for _, b := range bands {
		nb := numBits[b.quantIdx]
		if nb != 0 {
			upgradeBlock(current[b.start:b.start+b.count], sign[b.start:b.start+b.count],
				&srl, &raw, &state, shift[b.quantIdx], nb, b.quantIdx != 0)
		}
	}
	// Count partially consumed bytes. SRL also allows a trailing byte.
	srlBytes := srl.pos - srl.bits/8
	if srlBytes+1 == len(srlData) {
		srlBytes++
	}
	return srlBytes, raw.pos - raw.bits/8
}

// srlState holds the adaptive state across subbands of one component.
type srlState struct {
	kp           int
	nz           int
	valuePending bool
}

// upgradeBlock adds precision to a single subband.
func upgradeBlock(current, sign []int16, srl, raw *bitReader, state *srlState,
	shift, numBits uint8, nonLL bool) {
	for i := range current {
		var delta int16
		switch {
		case !nonLL:
			delta = low16(raw.readBits(int(numBits)))
		case sign[i] != 0:
			delta = sign[i] * low16(raw.readBits(int(numBits)))
		default:
			delta = srlRead(srl, state, numBits)
			if delta > 0 {
				sign[i] = 1
			} else if delta < 0 {
				sign[i] = -1
			}
		}
		current[i] += delta << shift
	}
}

// low16 preserves the low sixteen bits for wrapping coefficient addition.
func low16(v int) int16 {
	return int16(v&math.MaxInt16) | int16((v>>15)&1)<<15
}

// srlRead emits a zero from the current run or reads a new signed value.
// A short run is always followed by a value, even across a band boundary.
func srlRead(srl *bitReader, state *srlState, numBits uint8) int16 {
	if state.nz == 0 && !state.valuePending {
		k := state.kp >> lsgr
		if srl.readBits(1) == 0 {
			state.nz = 1 << k
			state.kp = min(kpmax, state.kp+4)
		} else {
			state.valuePending = true
			state.nz = srl.readBits(k)
		}
	}
	if state.nz > 0 {
		state.nz--
		return 0
	}
	state.valuePending = false
	state.kp = max(0, state.kp-6)
	if srl.remaining() == 0 {
		return 0
	}
	negative := srl.readBits(1) != 0
	magnitude := 1
	limit := 1<<numBits - 1
	for magnitude < limit {
		if srl.remaining() == 0 {
			return 0
		}
		if srl.readBits(1) != 0 {
			break
		}
		magnitude++
	}
	if negative {
		return -low16(magnitude)
	}
	return low16(magnitude)
}
