// Package logging provides the org-standard slog handler: logfmt for
// Debug/Info/Warn, JSON for Error and above, secret-looking attributes masked.
package logging

import (
	"context"
	"io"
	"log/slog"
	"strings"
)

// sensitiveKeys are substrings of attribute names whose values are replaced
// with "***" (case-insensitive), whatever the level.
var sensitiveKeys = []string{"password", "token", "secret", "key", "credential", "authorization", "apikey", "api_key"}

// DualHandler writes records below Error as logfmt and Error+ as JSON.
type DualHandler struct {
	level       slog.Leveler
	textHandler slog.Handler
	jsonHandler slog.Handler
}

// NewDualHandler builds the handler writing to w at the given minimum level.
func NewDualHandler(w io.Writer, level slog.Leveler) *DualHandler {
	opts := func(source bool) *slog.HandlerOptions {
		return &slog.HandlerOptions{Level: level, ReplaceAttr: sanitize, AddSource: source}
	}
	return &DualHandler{
		level:       level,
		textHandler: slog.NewTextHandler(w, opts(false)),
		jsonHandler: slog.NewJSONHandler(w, opts(true)),
	}
}

func sanitize(_ []string, a slog.Attr) slog.Attr {
	key := strings.ToLower(a.Key)
	for _, s := range sensitiveKeys {
		if strings.Contains(key, s) {
			return slog.String(a.Key, "***")
		}
	}
	return a
}

func (h *DualHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.level.Level()
}

func (h *DualHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		return h.jsonHandler.Handle(ctx, r)
	}
	return h.textHandler.Handle(ctx, r)
}

func (h *DualHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &DualHandler{
		level:       h.level,
		textHandler: h.textHandler.WithAttrs(attrs),
		jsonHandler: h.jsonHandler.WithAttrs(attrs),
	}
}

func (h *DualHandler) WithGroup(name string) slog.Handler {
	return &DualHandler{
		level:       h.level,
		textHandler: h.textHandler.WithGroup(name),
		jsonHandler: h.jsonHandler.WithGroup(name),
	}
}
