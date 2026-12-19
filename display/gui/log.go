//go:build gui

package gui

import (
	"context"
	"io"
	"log/slog"
	"strings"
)

// childLogHandler formats log output to match the app's FilterHandler format:
// "2006-01-02 15:04:05 [GOPHER-RDP GUI LEVEL] msg, key=val, key=val".
// A group's attributes carry its name as a prefix, as in "group.key".
type childLogHandler struct {
	w        io.Writer
	level    slog.Level
	preAttrs []slog.Attr
	prefix   string // the open groups, each followed by a dot
}

// newChildLogHandler returns a handler writing records of level and
// above to w.
func newChildLogHandler(w io.Writer, level slog.Level) *childLogHandler {
	return &childLogHandler{w: w, level: level}
}

// Enabled reports whether records of level l are written.
func (h *childLogHandler) Enabled(_ context.Context, l slog.Level) bool {
	return l >= h.level
}

// Handle writes one record.
func (h *childLogHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Level < h.level {
		return nil
	}

	allAttrs := make([]slog.Attr, 0, len(h.preAttrs)+r.NumAttrs())
	allAttrs = append(allAttrs, h.preAttrs...)
	r.Attrs(func(a slog.Attr) bool {
		a.Key = h.prefix + a.Key
		allAttrs = append(allAttrs, a)
		return true
	})

	var b strings.Builder
	b.WriteString(r.Time.Format("2006-01-02 15:04:05"))
	b.WriteString(" [GOPHER-RDP GUI ")
	switch {
	case r.Level >= slog.LevelError:
		b.WriteString("ERROR")
	case r.Level >= slog.LevelWarn:
		b.WriteString("WARN")
	case r.Level >= slog.LevelInfo:
		b.WriteString("INFO")
	case r.Level >= slog.LevelDebug:
		b.WriteString("DEBUG")
	default:
		b.WriteString("TRACE")
	}
	b.WriteString("] ")
	b.WriteString(r.Message)
	for _, a := range allAttrs {
		if a.Key == "component" {
			continue
		}
		b.WriteString(", ")
		b.WriteString(a.Key)
		b.WriteByte('=')
		b.WriteString(a.Value.String())
	}
	b.WriteByte('\n')
	_, err := io.WriteString(h.w, b.String())
	return err
}

// WithAttrs returns a handler that adds attrs to every record.
func (h *childLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	combined := make([]slog.Attr, len(h.preAttrs), len(h.preAttrs)+len(attrs))
	copy(combined, h.preAttrs)
	for _, a := range attrs {
		a.Key = h.prefix + a.Key
		combined = append(combined, a)
	}
	return &childLogHandler{w: h.w, level: h.level, preAttrs: combined, prefix: h.prefix}
}

// WithGroup returns a handler that puts later attributes in the group
// name; an empty name opens no group.
func (h *childLogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &childLogHandler{w: h.w, level: h.level, preAttrs: h.preAttrs, prefix: h.prefix + name + "."}
}
