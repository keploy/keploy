//go:build linux

package proxy

import (
	"errors"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// What a proxy says when it cannot count or cannot read its paired bytes is a
// WARN where a read waits for its calls.
func TestAProxyThatOnlyRoutesByThePairingSaysWhyItCannotBelowAWarn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		settles bool
		want    zapcore.Level // the lowest level any of the lines may have
	}{
		{"proven default", false, zapcore.WarnLevel},
		{"settles reads", true, zapcore.WarnLevel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.New()
			cfg.Agent.SettleReads = tc.settles
			core, logs := observer.New(zap.DebugLevel)
			p := New(zap.New(core), plainDestInfo{}, cfg)
			p.warnUncounted(errors.New("no mark here"))
			p.pairedBytesUnsupported(errors.New("no sock_diag here"))
			if logs.Len() == 0 {
				t.Fatal("nothing said")
			}
			for _, e := range logs.All() {
				if tc.want == zapcore.WarnLevel && e.Level != zapcore.WarnLevel {
					t.Fatalf("%q at %v, want a WARN: a read waits for these calls", e.Message, e.Level)
				}
			}
		})
	}
}
