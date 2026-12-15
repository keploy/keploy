package models

import (
	"context"
	"slices"
)

const (
	// EnvRewriteKindEnv marks an admission-rewritten environment variable fact.
	// Empty Kind ("") is treated equivalently to EnvRewriteKindEnv for backward
	// compatibility.
	EnvRewriteKindEnv = "env"
	// EnvRewriteKindPod marks a pod identity, label, or annotation fact used for
	// deterministic pod_identity_value matching (never env_name_key matching).
	EnvRewriteKindPod = "pod"
)

// EnvRewrite records one environment variable (or pod identity fact when
// Kind == EnvRewriteKindPod) whose value on the replay pod differs from the
// recorded live pod. Carried in-memory on auto-replay only; values are never
// written to pod annotations, logs, or stored test-case noise.
type EnvRewrite struct {
	Key      string `json:"key"`
	Recorded string `json:"recorded"`
	Replayed string `json:"replayed"`
	Kind     string `json:"kind,omitempty"`
}

// EnvNoiseHit records one response field whose recorded-vs-actual difference
// was explained solely by an admission-rewritten environment variable. Carries
// field and env variable names only — never values.
type EnvNoiseHit struct {
	Field  string `json:"field" bson:"field" yaml:"field"`
	EnvKey string `json:"env_key" bson:"env_key" yaml:"env_key"`
}

type envRewritesKey struct{}

// WithEnvRewrites returns ctx carrying a defensive copy of rewrites. When
// rewrites is empty, ctx is returned unchanged.
func WithEnvRewrites(ctx context.Context, rewrites []EnvRewrite) context.Context {
	if len(rewrites) == 0 {
		return ctx
	}
	return context.WithValue(ctx, envRewritesKey{}, slices.Clone(rewrites))
}

// EnvRewritesOf returns the EnvRewrite list attached to ctx, or nil when none
// is set.
func EnvRewritesOf(ctx context.Context) []EnvRewrite {
	if ctx == nil {
		return nil
	}
	rw, _ := ctx.Value(envRewritesKey{}).([]EnvRewrite)
	return rw
}
