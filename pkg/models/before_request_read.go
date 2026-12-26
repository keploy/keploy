package models

import "context"

// beforeRequestReadKey is the unexported context key WithBeforeRequestRead
// sets.
type beforeRequestReadKey struct{}

// WithBeforeRequestRead marks ctx as keploy test's read of what the
// application consumed just before a test case's request is sent: after the
// previous test case's consumption was read, between test cases (a poller, a
// timer, the previous request's late calls). What it returns is the test
// case's consumption all the same, read early so it can be told apart from
// the request's own (TestResult.CallsBeforeRequest,
// MatchedCall.BeforeRequest). It does not reach the agent: a hook or a stand-in
// agent can tell it from a read after the request by it. Every other read of
// the consumed mocks is unmarked.
func WithBeforeRequestRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, beforeRequestReadKey{}, true)
}

// BeforeRequestRead reports whether ctx is marked as the read before a test
// case's request (WithBeforeRequestRead).
func BeforeRequestRead(ctx context.Context) bool {
	marked, _ := ctx.Value(beforeRequestReadKey{}).(bool)
	return marked
}
