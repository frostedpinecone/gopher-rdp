package orders

import "testing"

// FuzzDecodeOrders checks that a batch preserves exactly the state
// published by its last callback, even when the next order is short.
func FuzzDecodeOrders(f *testing.F) {
	for _, packet := range completePrimaryOrders() {
		f.Add(packet, byte(1))
	}
	f.Add([]byte{9, 10, 3, 5, 0, 0}, byte(1))
	f.Add([]byte{0x36, 1, 0, 0, 0, 3, 0xfb, 0xff, 0, 0, 3, 1, 2, 0x81}, byte(3))
	f.Add([]byte{0x45, 1, 1, 5, 0, 3, 0, 0x19, 0x18, 1, 0x70, 5, 1, 2, 2, 7}, byte(2))
	f.Fuzz(func(t *testing.T, data []byte, count byte) {
		if len(data) > 1024 {
			return
		}
		state := InitialState()
		complete := state
		calls := 0
		DecodeOrders(&state, data, int(count), func(s *DecoderState, o *Order) {
			calls++
			if calls > int(count) || s.DebugBailReason != "" {
				t.Fatal("unexpected callback")
			}
			if o.IsSecondary && cap(o.SecData) != len(o.SecData) {
				t.Fatal("secondary payload crosses an order boundary")
			}
			complete = *s
		})
		state.DebugBailReason = ""
		if state != complete {
			t.Fatal("unpublished order changed the saved state")
		}
	})
}
