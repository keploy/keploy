//go:build linux

package agent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
)

// TestProvenBeginHonorsRunOnlyScopeGate verifies end-to-end through ProvenBegin
// that --run-only (installed via SetScopeGate) filters tests on the proven
// wire: listed tests and their subtests proceed (ScopeActionRun), unlisted
// tests receive ScopeActionSkip + ScopeOutcomeGated with the gate reason, and
// verdicts.yaml skips (SetScopeSkips) remain intact with their own reason.
func TestProvenBeginHonorsRunOnlyScopeGate(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	claimSelf(t, a)
	ctx := context.Background()

	require.NoError(t, a.SetScopeSkips(ctx, map[string]string{"o::TestQuarantined": "quarantined"}, nil, nil, false))
	require.NoError(t, a.SetScopeGate(ctx, []string{"TestCheckout"}, "not in --run-only"))

	// Unlisted test is skipped via the --run-only scope gate.
	resp, serr := a.ProvenBegin(ctx, begin("TestOther"))
	require.Nil(t, serr)
	require.Equal(t, models.ScopeActionSkip, resp.Action)
	require.Equal(t, "not in --run-only", resp.Reason)

	// verdicts.yaml quarantine skip takes precedence with its own reason.
	resp, serr = a.ProvenBegin(ctx, begin("TestQuarantined"))
	require.Nil(t, serr)
	require.Equal(t, models.ScopeActionSkip, resp.Action)
	require.Equal(t, "quarantined", resp.Reason)

	// Listed test is allowed through ProvenBegin and opens normally.
	resp, serr = a.ProvenBegin(ctx, begin("TestCheckout"))
	require.Nil(t, serr)
	require.Empty(t, resp.Action)
	require.Equal(t, "ok", resp.Status)
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestCheckout", Outcome: models.ScopeOutcomePassed})
	require.Nil(t, serr)

	// Subtest of listed test is also allowed through ProvenBegin.
	resp, serr = a.ProvenBegin(ctx, begin("TestCheckout/card"))
	require.Nil(t, serr)
	require.Empty(t, resp.Action)
	require.Equal(t, "ok", resp.Status)
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestCheckout/card", Outcome: models.ScopeOutcomePassed})
	require.Nil(t, serr)

	// FinalScopeWindows closes the run and reports the gated window for TestOther.
	w := windowOf(t, a, "o::TestOther")
	require.Equal(t, models.ScopeOutcomeGated, w.Outcome)
}
