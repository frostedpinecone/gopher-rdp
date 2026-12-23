package display

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// ErrDisconnectShortcut is the local disconnect cause when the desktop
// viewer receives its disconnect shortcut, in any monitor window.
var ErrDisconnectShortcut = errors.New("disconnect shortcut pressed")

// ErrReconnectCanceled is the local disconnect cause when the user stops
// an automatic reconnect in a viewer's dialog.
var ErrReconnectCanceled = errors.New("reconnect canceled by user")

// EndReason says in plain words why a session ended. A failed reconnect
// wraps the error of its last attempt, so it comes first.
func EndReason(cause error) string {
	switch {
	case cause == nil:
		return "The session ended."
	case errors.Is(cause, ErrReconnectCanceled):
		return "You stopped reconnecting to the remote computer."
	case errors.Is(cause, rdp.ErrReconnectFailed):
		return "The connection to the remote computer was lost and could not be restored."
	case errors.Is(cause, rdp.ErrAuthFailed):
		return "The remote computer refused the sign-in."
	case errors.Is(cause, rdp.ErrTLSFailed):
		return "The secure connection to the remote computer failed."
	case errors.Is(cause, rdp.ErrHeartbeatTimeout):
		return "The remote computer stopped responding."
	case errors.Is(cause, rdp.ErrServerRedirect):
		return "The remote computer redirected the session to another server."
	case errors.Is(cause, rdp.ErrDisconnected):
		return "The remote computer ended the session."
	default:
		return "The connection to the remote computer ended."
	}
}

// Sentence turns an error or message into a sentence for a dialog,
// starting with a capital letter and ending with a full stop.
func Sentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	r, size := utf8.DecodeRuneInString(s)
	s = string(unicode.ToUpper(r)) + s[size:]
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}
