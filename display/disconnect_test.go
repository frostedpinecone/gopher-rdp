package display

import (
	"errors"
	"fmt"
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/protocol/nla"
)

// TestConnectReason checks what a user reads about failed connections. All
// of these offer Retry except a refused sign-in, which can lock the account.
func TestConnectReason(t *testing.T) {
	for _, tt := range []struct {
		err   error
		want  string
		retry bool
	}{
		{fmt.Errorf("%w: %w", rdp.ErrAuthFailed, nla.ErrCredentialsFatal), "The remote computer refused the sign-in.", false},
		{fmt.Errorf("%w: refused", rdp.ErrTLSFailed), "The secure connection to the remote computer failed.", true},
		{fmt.Errorf("%w: %w", rdp.ErrMCSConnectFailed, rdp.ErrSecurityRequestChanged),
			"The security settings were changed on the way to the remote computer.", true},
		{errors.New("dial tcp: refused"), "The session could not be opened.", true},
	} {
		if got := ConnectReason(tt.err); got != tt.want {
			t.Errorf("ConnectReason(%v) = %q, want %q", tt.err, got, tt.want)
		}
		if got := CanRetry(tt.err); got != tt.retry {
			t.Errorf("CanRetry(%v) = %t, want %t", tt.err, got, tt.retry)
		}
	}
}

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
