package rdp

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// redirectError preserves the target for the caller. Ignore malformed
// redirects and LB_NOREDIRECT messages as on an active connection.
func (c *Client) redirectError(data []byte, enhanced bool) error {
	ri, err := pdu.DecodeRedirectPDU(data, enhanced)
	if err != nil {
		c.logPdu.LogAttrs(context.Background(), slog.LevelWarn, "failed to parse redirect PDU", slog.Any("err", err))
		return nil
	}
	if ri.Server == "" {
		c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "redirect PDU with LB_NOREDIRECT, ignoring")
		return nil
	}
	c.logPdu.LogAttrs(context.Background(), slog.LevelInfo, "server redirection",
		slog.String("server", ri.Server),
		slog.String("domain", ri.Domain),
		slog.String("username", ri.Username),
		slog.Bool("hasLBInfo", len(ri.LoadBalanceInfo) > 0),
		slog.Bool("hasPassword", len(ri.Password) > 0))

	return &RedirectError{Info: ri}
}

// RedirectError wraps a server redirection with the parsed redirect info.
// Callers can check for this with [errors.As] to extract the
// RedirectInfo and reconnect to the target server.
type RedirectError struct {
	Info *pdu.RedirectInfo
}

// Error names the server the session is redirected to.
func (e *RedirectError) Error() string {
	return fmt.Sprintf("%s: %s", ErrServerRedirect, e.Info.Server)
}

// Unwrap returns [ErrServerRedirect].
func (e *RedirectError) Unwrap() error {
	return ErrServerRedirect
}
