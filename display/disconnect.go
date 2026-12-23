package display

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/protocol/nla"
)

// ErrDisconnectShortcut is the local disconnect cause when the desktop
// viewer receives its disconnect shortcut, in any monitor window.
var ErrDisconnectShortcut = errors.New("disconnect shortcut pressed")

// ErrReconnectCanceled is the local disconnect cause when the user stops
// an automatic reconnect in a viewer's dialog.
var ErrReconnectCanceled = errors.New("reconnect canceled by user")

// requestChanged is what a user reads about [rdp.ErrSecurityRequestChanged].
const requestChanged = "The security settings were changed on the way to the remote computer."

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
	case errors.Is(cause, rdp.ErrSecurityRequestChanged):
		return requestChanged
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

// ConnectReason says in plain words why a connection could not be made.
func ConnectReason(err error) string {
	switch {
	case errors.Is(err, ErrReconnectCanceled):
		return "You stopped connecting to the remote computer."
	case errors.Is(err, nla.ErrCredentialsFatal):
		return "The remote computer refused the sign-in."
	case errors.Is(err, rdp.ErrTLSFailed):
		return "The secure connection to the remote computer failed."
	case errors.Is(err, rdp.ErrSecurityRequestChanged):
		return requestChanged
	default:
		return "The session could not be opened."
	}
}

// CanRetry reports whether connecting again can help after a session or
// connection attempt ended with cause. The server's own decision to end
// the session stands, and credentials it may have refused are not sent
// again, since that can lock the account.
func CanRetry(cause error) bool {
	switch {
	case cause == nil, errors.Is(cause, ErrDisconnectShortcut), errors.Is(cause, rdp.ErrServerRedirect),
		errors.Is(cause, nla.ErrCredentialsFatal), errors.Is(cause, nla.ErrCredentialsSent):
		return false
	default:
		return errors.Is(cause, rdp.ErrReconnectFailed) || !errors.Is(cause, rdp.ErrDisconnected)
	}
}

// Ending describes the end of a session, or a connection that could not be
// made, for a viewer's dialog. As JSON it goes to a viewer's pages and
// windows.
type Ending struct {
	Title  string `json:"title"`
	Reason string `json:"reason"`           // in plain words
	Detail string `json:"detail,omitempty"` // the error
	ByUser bool   `json:"byUser,omitempty"` // the user ended it
	Retry  bool   `json:"retry,omitempty"`  // connecting again can help
}

// SessionEnding describes why a session ended. A nil cause is the user's
// own disconnect.
func SessionEnding(cause error) Ending {
	e := Ending{Title: "Disconnected", Reason: EndReason(cause), Retry: CanRetry(cause)}
	e.ByUser = cause == nil || errors.Is(cause, ErrReconnectCanceled)
	if !e.ByUser {
		e.Detail = Sentence(cause.Error())
	}
	return e
}

// ConnectEnding describes why a connection could not be made.
func ConnectEnding(err error) Ending {
	e := SessionEnding(err)
	e.Reason = ConnectReason(err)
	if !e.ByUser {
		e.Title = "Could not connect"
	}
	return e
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
