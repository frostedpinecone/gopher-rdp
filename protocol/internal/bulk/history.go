package bulk

// CopyMatch expands a validated match at the history cursor. The first
// period can wrap around the ring. Longer matches repeat their own bytes.
// MPPC writes into history at cursor, while ZGFX uses a separate output.
func CopyMatch(dst, history []byte, cursor, distance int) {
	// MPPC offset zero refers to the current position in the old window.
	if distance == 0 {
		distance = len(history)
	}
	start := cursor - distance
	if start < 0 {
		start += len(history)
	}
	seed := dst[:min(len(dst), distance)]
	first := copy(seed, history[start:])
	copy(seed[first:], history)
	for written := len(seed); written < len(dst); {
		written += copy(dst[written:], dst[:written])
	}
}
