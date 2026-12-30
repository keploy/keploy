//go:build linux

package agent

import (
	"bytes"
	"context"
	"encoding/gob"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func streamMocksToAgent(t *testing.T, a *Agent, filtered, unfiltered []*models.Mock) {
	t.Helper()
	var buf bytes.Buffer
	enc := gob.NewEncoder(&buf)
	for _, mk := range filtered {
		require.NoError(t, enc.Encode(mk))
	}
	for _, mk := range unfiltered {
		require.NoError(t, enc.Encode(mk))
	}
	require.NoError(t, a.StoreMocksStream(context.Background(), models.MockStreamHeader{
		FilteredCount:   len(filtered),
		UnfilteredCount: len(unfiltered),
	}, gob.NewDecoder(&buf)))
}

// TestExactStagingPreservesStatedLifetimeKindsForDeclaredSessionCallHint
// reproduces a set whose only HTTP mock states metadata.lifetime: perTest, is
// declared in keploy.yaml sessionCalls (so DeriveLifetime promotes it to
// LifetimeSession and StoreMocksStream parks it on unfilteredDisk), and is
// owned by TestReload (so exact staging subsets unfilteredDisk to empty with no
// UnfilteredWindow). When unmapped TestReload2 misses GET /rates, MockManager
// must still report StatesLifetimes(models.HTTP) == true so the miss includes
// the declared-session-call hint, both after TestReload and before TestReload,
// while a subsequent untagged set resets statedKinds back to false.
func TestExactStagingPreservesStatedLifetimeKindsForDeclaredSessionCallHint(t *testing.T) {
	const wantHint = "keploy.yaml declares this call a session call, which serves a recording of it made outside every test (in TestMain or at start-up) to every test"

	setup := func(t *testing.T) (*Agent, *servingProxy) {
		t.Helper()
		t.Setenv(provenswitch.Env, "1")
		t.Cleanup(func() { models.SetSessionCalls(nil) })
		models.SetSessionCalls([]models.SessionCallRule{{
			Host:       "127.0.0.1:18093",
			Method:     "GET",
			PathPrefix: "/rates",
		}})

		rates := statedRates("mock-0")
		// Recorded INSIDE TestReload (after firstRecorded = t0), matching msc-inside-replay.
		rates.Spec.ReqTimestampMock = t0.Add(10 * time.Millisecond)
		rates.Spec.ResTimestampMock = t0.Add(20 * time.Millisecond)
		rates.DeriveLifetime()
		require.Equal(t, models.LifetimeSession, rates.TestModeInfo.Lifetime,
			"declared sessionCalls HTTP mock with stated perTest lifetime must derive LifetimeSession")

		a, _ := wireAgent(t, models.MODE_TEST)
		a.config.Test.StrictMockWindow = true
		p := newServingProxy()
		a.Proxy = poolNamingProxy{p}

		streamMocksToAgent(t, a, nil, []*models.Mock{rates})
		v, ok := a.clientMocks.Load(uint64(0))
		require.True(t, ok)
		st := v.(*ClientMockStorage)
		require.NotNil(t, st.unfilteredDisk, "StoreMocksStream with StrictMockWindow=true must park unfiltered mocks on unfilteredDisk")
		require.Equal(t, 1, st.unfilteredDisk.Len())
		require.Empty(t, st.unfiltered)

		ctx := context.Background()
		require.NoError(t, a.SetRecordedWindows(ctx, []models.TestWindow{{
			TestCase: "o::TestReload",
			Start:    t0,
			End:      t0.Add(time.Second),
		}}))
		require.NoError(t, a.SetScopeTable(ctx, map[string][]string{"o::TestReload": {"mock-0"}}))
		require.NoError(t, a.SetScopePool(ctx, nil))
		claimSelf(t, a)
		return a, p
	}

	t.Run("after_owner_test_runs", func(t *testing.T) {
		a, p := setup(t)

		got1, e1 := runTest(t, a, p, "TestReload", "/rates")
		require.Equal(t, []string{"200 rates"}, got1)
		require.NotEqual(t, models.ScopeActionFail, e1.Action)

		got2, e2 := runTest(t, a, p, "TestReload2", "/rates")
		require.True(t, strings.HasPrefix(got2[0], "502"), "TestReload2 unexpectedly served TestReload's mock: %v", got2)
		require.Equal(t, models.ScopeActionFail, e2.Action)
		require.True(t, p.mm.StatesLifetimes(models.HTTP), "StatesLifetimes(HTTP) must remain true when stated-lifetime mock stayed on unfilteredDisk")

		ev := evidenceOf(t, a, "o::TestReload2")
		require.Len(t, ev.Misses, 1)
		require.Contains(t, ev.Misses[0].NextSteps, wantHint,
			"TestReload2 miss lost declared-session-call hint: %s", ev.Misses[0].NextSteps)
	})

	t.Run("before_owner_test_runs", func(t *testing.T) {
		a, p := setup(t)

		require.True(t, p.mm.StatesLifetimes(models.HTTP), "StatesLifetimes(HTTP) must be true immediately after exact staging")

		got2, e2 := runTest(t, a, p, "TestReload2", "/rates")
		require.True(t, strings.HasPrefix(got2[0], "502"), "TestReload2 unexpectedly served mock: %v", got2)
		require.Equal(t, models.ScopeActionFail, e2.Action)
		require.True(t, p.mm.StatesLifetimes(models.HTTP), "StatesLifetimes(HTTP) must stay true during unmapped TestReload2")
	})

	t.Run("subsequent_untagged_set_resets_stated_kinds", func(t *testing.T) {
		a, p := setup(t)
		require.True(t, p.mm.StatesLifetimes(models.HTTP))

		untagged := pingMock("mock-u0", "/rates", "rates", t0.Add(10*time.Millisecond))
		untagged.DeriveLifetime()
		require.False(t, untagged.StatesLifetime())

		// New replay session for set 2 resets staging state and clears statedKinds.
		require.NoError(t, p.Mock(context.Background(), models.OutgoingOptions{StartsTestSet: true}))
		a.provenMu.Lock()
		a.proven.staged = false
		a.provenMu.Unlock()
		streamMocksToAgent(t, a, nil, []*models.Mock{untagged})
		ctx := context.Background()
		require.NoError(t, a.SetRecordedWindows(ctx, []models.TestWindow{{
			TestCase: "o::TestReload",
			Start:    t0,
			End:      t0.Add(time.Second),
		}}))
		require.NoError(t, a.SetScopeTable(ctx, map[string][]string{"o::TestReload": {"mock-u0"}}))
		require.NoError(t, a.SetScopePool(ctx, nil))

		require.False(t, p.mm.StatesLifetimes(models.HTTP),
			"StatesLifetimes(HTTP) leaked from previous set into an untagged set")
	})
}
