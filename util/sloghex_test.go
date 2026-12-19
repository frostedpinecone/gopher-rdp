package util

import (
	"log/slog"
	"testing"
)

// TestHexAttrs checks each helper's key, that it defers formatting to a
// [slog.LogValuer], and the text it produces.
func TestHexAttrs(t *testing.T) {
	tests := []struct {
		name string
		attr slog.Attr
		want string
	}{
		{"Hex2", Hex2("a", 0x0A), "0x0A"},
		{"Hex2 maximum", Hex2("a", 0xFF), "0xFF"},
		{"Hex4", Hex4("a", 0x0AB), "0x00AB"},
		{"Hex4 maximum", Hex4("a", 0xFFFF), "0xFFFF"},
		{"Hex8", Hex8("a", 0xABCD), "0x0000ABCD"},
		{"Hex8 maximum", Hex8("a", 0xFFFFFFFF), "0xFFFFFFFF"},
		{"Bytes", Bytes("a", []byte{0xAB, 0x01, 0x00}), "ab0100"},
		{"Bytes empty", Bytes("a", nil), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.attr.Key != "a" || tt.attr.Value.Kind() != slog.KindLogValuer {
				t.Fatalf("key %q, kind %v; want a lazy attribute", tt.attr.Key, tt.attr.Value.Kind())
			}
			if got := tt.attr.Value.Resolve().String(); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}
