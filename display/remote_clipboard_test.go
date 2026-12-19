package display

import (
	"errors"
	"slices"
	"testing"
)

// requestRecorder records which formats a viewer requests.
type requestRecorder struct {
	requests []string
	err      error
}

// RequestClipboard records a text request.
func (r *requestRecorder) RequestClipboard() error {
	r.requests = append(r.requests, "text")
	return r.err
}

// RequestClipboardImage records an image request.
func (r *requestRecorder) RequestClipboardImage() error {
	r.requests = append(r.requests, "image")
	return r.err
}

// TestFetchRemoteClipboard checks what a viewer requests after each kind
// of remote copy: text whenever there is text, so that a copy offering
// both leaves text on the local clipboard, and an image only for a viewer
// that can place one.
func TestFetchRemoteClipboard(t *testing.T) {
	for _, tc := range []struct {
		hasText, hasImage, images bool
		want                      []string
	}{
		{true, true, true, []string{"text"}},
		{true, false, true, []string{"text"}},
		{false, true, true, []string{"image"}},
		{false, true, false, nil},
		{false, false, true, nil},
	} {
		var r requestRecorder
		if err := FetchRemoteClipboard(&r, tc.hasText, tc.hasImage, tc.images); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(r.requests, tc.want) {
			t.Errorf("copy with text %t, image %t, images %t requested %v, want %v",
				tc.hasText, tc.hasImage, tc.images, r.requests, tc.want)
		}
	}
	errRefused := errors.New("refused")
	for _, hasText := range []bool{true, false} {
		r := requestRecorder{err: errRefused}
		if err := FetchRemoteClipboard(&r, hasText, true, true); !errors.Is(err, errRefused) {
			t.Errorf("a failed request with text %t returned %v", hasText, err)
		}
	}
}
