package embed

import "context"

type backstopPauseKey struct{}

// WithBackstopPause requests a clean stop before the next ordinary backstop
// batch once due returns true. It never cancels a batch in flight. The
// predicate must be cheap and nonblocking. It does not affect forward scans.
func WithBackstopPause(ctx context.Context, due func() bool) context.Context {
	return context.WithValue(ctx, backstopPauseKey{}, due)
}

func backstopPauseDue(ctx context.Context) bool {
	due, _ := ctx.Value(backstopPauseKey{}).(func() bool)
	return due != nil && due()
}

func backstopPauseEnabled(ctx context.Context) bool {
	due, _ := ctx.Value(backstopPauseKey{}).(func() bool)
	return due != nil
}
