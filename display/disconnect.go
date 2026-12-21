package display

import "errors"

// ErrDisconnectShortcut is the local disconnect cause when the desktop
// viewer receives its disconnect shortcut, in any monitor window.
var ErrDisconnectShortcut = errors.New("disconnect shortcut pressed")

// ErrReconnectCanceled is the local disconnect cause when the user stops
// an automatic reconnect in the desktop viewer's dialog.
var ErrReconnectCanceled = errors.New("reconnect canceled by user")
