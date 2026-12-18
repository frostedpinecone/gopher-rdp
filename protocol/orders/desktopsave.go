package orders

// DesktopSaveCache holds bottom-up framebuffer regions at pixel offsets.
type DesktopSaveCache struct {
	data [desktopSaveCacheSize]byte
}

// desktopSaveCacheSize reserves four bytes per advertised pixel.
const desktopSaveCacheSize = 230400 * 4

// Save copies an inclusive rectangle from the bottom-up framebuffer.
func (dc *DesktopSaveCache) Save(offset uint32, left, top, right, bottom int, fb []byte, fbW, fbH int) {
	dc.copyRect(offset, left, top, right, bottom, fb, fbW, fbH, false)
}

// Restore copies the saved pixels back and returns the visible rectangle.
func (dc *DesktopSaveCache) Restore(offset uint32, left, top, right, bottom int, fb []byte, fbW, fbH int) (x, y, w, h int) {
	return dc.copyRect(offset, left, top, right, bottom, fb, fbW, fbH, true)
}

// copyRect validates the full cache range in pixels before computing
// byte offsets. Clipping the screen must preserve the saved row stride.
func (dc *DesktopSaveCache) copyRect(offset uint32, left, top, right, bottom int, fb []byte, fbW, fbH int, restore bool) (int, int, int, int) {
	const pixels = desktopSaveCacheSize / 4
	if offset >= pixels || left > right || top > bottom || !fitsFrame(fb, fbW, fbH) {
		return 0, 0, 0, 0
	}
	width, height := right-left+1, bottom-top+1
	if width <= 0 || height <= 0 || width > (pixels-int(offset))/height {
		return 0, 0, 0, 0
	}
	x0, y0 := max(0, left), max(0, top)
	x1, y1 := min(fbW-1, right), min(fbH-1, bottom)
	if x0 > x1 || y0 > y1 {
		return 0, 0, 0, 0
	}
	rowBytes := (x1 - x0 + 1) * 4
	for y := y0; y <= y1; y++ {
		screen := ((fbH-1-y)*fbW + x0) * 4
		cached := (int(offset) + (y-top)*width + (x0 - left)) * 4
		row := fb[screen : screen+rowBytes]
		saved := dc.data[cached : cached+rowBytes]
		if restore {
			copy(row, saved)
		} else {
			copy(saved, row)
		}
	}
	return x0, y0, x1 - x0 + 1, y1 - y0 + 1
}
