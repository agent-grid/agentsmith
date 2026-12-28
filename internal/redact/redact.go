// Package redact masks credentials in log output (SPEC.md §4). It knows the
// shapes of AgentSmith join tokens (asj_), short join codes (asc_) and the
// /join/<code> path, agent credentials (asa_), MCP API tokens (ask_), GitHub
// tokens (gh[pousr]_, github_pat_) and Telegram's (bot<digits>:). GitHub registration tokens have no
// recognisable shape, so they must never reach a logger at all.
package redact

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
)

// Mask replaces the secret part of a matched token.
const Mask = "[REDACTED]"

var tokenRE = regexp.MustCompile(`(asj_|asa_|ask_|gh[pour]_|github_pat_)[A-Za-z0-9_]{8,}`)

// A GitHub App installation token can hold a JWT, which has dots and dashes:
// masking only up to the first one would leave its signature readable.
var installationRE = regexp.MustCompile(`(ghs_)[A-Za-z0-9_.-]{8,}`)

// Short join codes (asc_ + 16 base32) and the join link path that carries
// one; backstops only, since the server never logs either.
var (
	shortCodeRE = regexp.MustCompile(`(asc_)[a-z2-7]{16}`)
	joinPathRE  = regexp.MustCompile(`(?i)(/join/)[A-Za-z0-9]+`)
)

// A Telegram bot token, in an address (bot<token>) or alone.
var telegramRE = regexp.MustCompile(`\b(bot)?[0-9]{5,20}:[A-Za-z0-9_-]{20,}`)

// String returns s with every recognised token masked, keeping the prefix so
// the reader can tell which kind of token was there.
func String(s string) string {
	if len(s) < 12 {
		return s
	}
	s = tokenRE.ReplaceAllString(s, "${1}"+Mask)
	s = installationRE.ReplaceAllString(s, "${1}"+Mask)
	s = shortCodeRE.ReplaceAllString(s, "${1}"+Mask)
	s = telegramRE.ReplaceAllString(s, "${1}"+Mask)
	return joinPathRE.ReplaceAllString(s, "${1}"+Mask)
}

// Handler wraps an slog.Handler and masks tokens in the message and in every
// string, error and Stringer attribute, including attributes inside groups.
type Handler struct {
	next slog.Handler
}

// NewHandler returns a redacting wrapper around next.
func NewHandler(next slog.Handler) *Handler { return &Handler{next: next} }

// Enabled implements slog.Handler.
func (h *Handler) Enabled(ctx context.Context, l slog.Level) bool { return h.next.Enabled(ctx, l) }

// Handle implements slog.Handler.
func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, String(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(Attr(a))
		return true
	})
	return h.next.Handle(ctx, out)
}

// WithAttrs implements slog.Handler.
func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clean := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		clean[i] = Attr(a)
	}
	return &Handler{next: h.next.WithAttrs(clean)}
}

// WithGroup implements slog.Handler.
func (h *Handler) WithGroup(name string) slog.Handler {
	return &Handler{next: h.next.WithGroup(name)}
}

// Attr returns a with tokens masked in its value.
func Attr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, String(v.String()))
	case slog.KindGroup:
		group := v.Group()
		clean := make([]slog.Attr, len(group))
		for i, g := range group {
			clean[i] = Attr(g)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(clean...)}
	case slog.KindAny:
		switch x := v.Any().(type) {
		case error:
			return slog.String(a.Key, String(x.Error()))
		case fmt.Stringer:
			return slog.String(a.Key, String(x.String()))
		case []byte:
			return slog.String(a.Key, String(string(x)))
		}
	}
	return slog.Attr{Key: a.Key, Value: v}
}
