package display

import "testing"

// TestSentence checks the capitalization and full stop added to form
// messages.
func TestSentence(t *testing.T) {
	tests := []struct{ in, want string }{
		{"connection refused", "Connection refused."},
		{"  done.  ", "Done."},
		{"žabe", "Žabe."},
		{"", ""},
	}
	for _, tt := range tests {
		if got := Sentence(tt.in); got != tt.want {
			t.Errorf("Sentence(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
