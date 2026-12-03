//go:build linux

package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
)

type chainsProxy struct {
	*seriesProxy
	chains []string
	order  []string
	err    error
}

var _ coreAgent.PoolChainsSetter = (*chainsProxy)(nil)

func (p *chainsProxy) SetPoolChains(chains []string) error {
	if p.err != nil {
		return p.err
	}
	p.chains = chains
	p.order = append(p.order, "chains")
	return nil
}

func (p *chainsProxy) SetPoolSeries(series map[string][]string) error {
	p.order = append(p.order, "series")
	return p.seriesProxy.SetPoolSeries(series)
}

func TestScopeChainsReachProxyBeforeSeriesAndClear(t *testing.T) {
	a, wp := wireAgent(t, models.MODE_TEST)
	p := &chainsProxy{seriesProxy: &seriesProxy{wireProxy: wp}}
	a.Proxy = p
	storeMocks(a, httpMock("m1", "GET", "http://h/a"), httpMock("m2", "GET", "http://h/b"))
	ctx := context.Background()
	a.scopeTable = map[string][]string{"o::TestA": {"m1"}}

	sent := []string{"touch/-/1:chain"}
	require.NoError(t, a.SetScopeSeries(ctx, map[string][]string{"touch/-/1:chain": {"m1", "m2"}}))
	require.NoError(t, a.SetScopeChains(ctx, sent))
	sent[0] = "mutated"
	require.NoError(t, a.SetScopePool(ctx, map[string][]string{models.PoolKeyNone: {"m1", "m2"}}))
	require.Equal(t, []string{"touch/-/1:chain"}, p.chains)
	require.Equal(t, []string{"chains", "series"}, p.order, "SetPoolChains must run before SetPoolSeries")

	// Clearing with nil drops previous set's chains.
	require.NoError(t, a.SetScopeChains(ctx, nil))
	require.NoError(t, a.SetScopePool(ctx, map[string][]string{models.PoolKeyNone: {"m1", "m2"}}))
	require.Empty(t, p.chains)

	// Proxy error fails SetScopePool.
	p.err = errors.New("boom")
	require.Error(t, a.SetScopePool(ctx, map[string][]string{models.PoolKeyNone: {"m1", "m2"}}))
	p.err = nil

	// Proxy without PoolChainsSetter refuses non-empty chains and accepts nil.
	b, _ := wireAgent(t, models.MODE_TEST)
	require.Error(t, b.SetScopeChains(ctx, []string{"touch/-/1:chain"}))
	require.NoError(t, b.SetScopeChains(ctx, nil))
}

type captureWorkerServer struct {
	coreAgent.ExactServer
	worker []string
}

func (c *captureWorkerServer) ServeExactWorker(names []string) error {
	c.worker = append([]string(nil), names...)
	return nil
}

func TestServeWorkerExactlyIncludesUnreachedRepeatableChainMembers(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	a.proven.series = map[string][]string{
		"touch/-/1:chain": {"m1", "m2", "m3"},
		"plain/-/1":       {"m4"},
	}
	a.proven.chains = []string{"touch/-/1:chain"}
	// All four mocks are placed after TestLater, which has not been reached yet.
	a.testWorker = []models.MockEntry{
		{Name: "m1", Place: "TestLater"},
		{Name: "m2", Place: "TestLater"},
		{Name: "m3", Place: "TestLater"},
		{Name: "m4", Place: "TestLater"},
	}
	a.testReached = map[string]bool{"TestEarly": true}
	a.testReachAt = map[string]int{"TestEarly": 1}

	ws := &captureWorkerServer{}
	require.NoError(t, a.serveWorkerExactly(ws))
	require.Equal(t, []string{"m1", "m2", "m3"}, ws.worker, "repeatable chain members must be reachable before their recorded Place test runs, while plain unreached series stay gated")
}
