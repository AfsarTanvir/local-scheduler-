package job

import "context"

// RunInfo is what the scheduler knows about a run that the job itself does
// not: the run's id and the secrets to sign its HTTP request with.
type RunInfo struct {
	RunID int64
	// Secrets sign the request. The first is the application's current
	// signing secret; a second one is the previous secret, sent for a while
	// after a rotation so receivers can switch without missing calls.
	Secrets []string
}

type runInfoKey struct{}

// WithRunInfo returns a context that carries info to the runner.
func WithRunInfo(ctx context.Context, info RunInfo) context.Context {
	return context.WithValue(ctx, runInfoKey{}, info)
}

// RunInfoFrom returns the RunInfo in ctx, if any.
func RunInfoFrom(ctx context.Context) (RunInfo, bool) {
	info, ok := ctx.Value(runInfoKey{}).(RunInfo)
	return info, ok
}
