package web

import (
	"encoding/json"
	"errors"
	"net"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
)

// Values of a [wsMsgStatus] message.
const (
	statusConnected    byte = 0 // the connection is back
	statusReconnecting byte = 1 // the client is retrying a lost connection
	statusAttempt      byte = 2 // the next attempt, an attemptStatus in JSON
)

// attemptStatus describes a reconnect attempt to the page.
type attemptStatus struct {
	Number int    `json:"number"`
	Limit  int    `json:"limit"`           // 0 for no limit
	Delay  int64  `json:"delay"`           // milliseconds until it dials
	Error  string `json:"error,omitempty"` // what led to it
}

// endStatus tells the page why its session ended.
type endStatus struct {
	Title  string `json:"title"`
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
	ByUser bool   `json:"byUser,omitempty"` // the user ended it
}

// jsonMessage appends v to a message's leading bytes. The page takes a
// message without v as one that says no more.
func jsonMessage(v any, lead ...byte) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		return lead
	}
	return append(lead, data...)
}

// attemptMessage encodes a reconnect attempt.
func attemptMessage(a rdp.ReconnectAttempt) []byte {
	s := attemptStatus{Number: a.Number, Limit: a.Limit, Delay: a.Delay.Milliseconds()}
	if a.Err != nil {
		s.Error = display.Sentence(a.Err.Error())
	}
	return jsonMessage(s, wsMsgStatus, statusAttempt)
}

// endMessage encodes why a session ended. A nil cause is the user's own
// disconnect.
func endMessage(cause error) []byte {
	s := endStatus{Title: "Disconnected", Reason: display.EndReason(cause)}
	s.ByUser = cause == nil || errors.Is(cause, display.ErrReconnectCanceled)
	if !s.ByUser {
		s.Detail = display.Sentence(cause.Error())
	}
	return jsonMessage(s, wsMsgDisconnect)
}

// refusalMessage encodes why a page got no session.
func refusalMessage(err error) []byte {
	if errors.Is(err, net.ErrClosed) {
		return endMessage(nil)
	}
	return jsonMessage(endStatus{Title: "Could not connect", Reason: "This page could not open the session.",
		Detail: display.Sentence(err.Error())}, wsMsgDisconnect)
}
