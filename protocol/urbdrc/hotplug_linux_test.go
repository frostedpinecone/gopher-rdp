//go:build linux

package urbdrc

import (
	"os"
	"path/filepath"
	"testing"
)

// TestReadSysfsBusAddr checks bus and device numbers read from sysfs:
// numbers past 255 are refused instead of wrapping to another device.
func TestReadSysfsBusAddr(t *testing.T) {
	tests := []struct {
		bus, dev string
		wantBus  uint8
		wantDev  uint8
		ok       bool
	}{
		{"3\n", "17\n", 3, 17, true},
		{"255", "1", 255, 1, true},
		{"256", "1", 0, 0, false},
		{"300", "5", 0, 0, false},
		{"1", "-1", 0, 0, false},
		{"x", "1", 0, 0, false},
	}
	for _, tt := range tests {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "busnum"), []byte(tt.bus), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "devnum"), []byte(tt.dev), 0o600); err != nil {
			t.Fatal(err)
		}
		bus, dev, ok := readSysfsBusAddr(dir)
		if bus != tt.wantBus || dev != tt.wantDev || ok != tt.ok {
			t.Errorf("busnum %q, devnum %q: got %d, %d, %v", tt.bus, tt.dev, bus, dev, ok)
		}
	}
}
