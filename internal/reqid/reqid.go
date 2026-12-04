// Package reqid carries a request ID in a context and adds it to every log
// record written with that context, so no call site has to remember to.
package reqid

import (
	"context"
	"log/slog"
)

type key struct{}

// With returns a copy of ctx that carries id.
func With(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, key{}, id)
}

// From returns the request ID in ctx, or "".
func From(ctx context.Context) string {
	id, _ := ctx.Value(key{}).(string)
	return id
}

// Handler wraps a slog.Handler and adds request_id from the record's context.
// Use the *Context logging methods (InfoContext, LogAttrs) to pass it.
//
// After Logger.WithGroup the ID lands inside the group, like any attribute
// added at that point, so log queries on a top-level request_id miss those
// lines. The service does not use groups.
type Handler struct {
	slog.Handler
}

// Handle adds the request ID, if any, and passes the record on.
func (h Handler) Handle(ctx context.Context, r slog.Record) error {
	if id := From(ctx); id != "" {
		r.AddAttrs(slog.String("request_id", id))
	}
	return h.Handler.Handle(ctx, r)
}

// WithAttrs keeps the wrapper when attributes are added.
func (h Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return Handler{h.Handler.WithAttrs(attrs)}
}

// WithGroup keeps the wrapper when a group is started.
func (h Handler) WithGroup(name string) slog.Handler {
	return Handler{h.Handler.WithGroup(name)}
}
