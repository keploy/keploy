package agent

import (
	"context"
	"time"

	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
)

// stageScope stages the pool of keploy mock replay, with the proven switch
// off, as a test its harness began (open) or ended (!open) without a worker
// pid: the single global pool every connection reads.
//
// A begin stages the test's own per-test mocks (names, its mapping, which
// may be empty: a test recorded with no call has none) and the reusable tier,
// and opens a test window for them (ScopeStager), so tier-aware parsers route
// the test's calls to the test's own tier and report a miss as one inside a
// test. A call that is answered by a per-test recording in a test is answered
// by one of the test's own, or by one the application made at start-up: a
// recording placed before the set's first test began (the startup band) is
// filed in the proxy's startup tier, a per-test one too, and a parser that
// reads the session tier through MockMemDb.GetSessionMocks, which holds the
// startup tier (HTTP among them), serves it in every test as it does between
// tests. Any other call the test did not record misses, and the miss is
// reported.
// The reusable tier is served in every test, as always; it holds the
// session, config and connection recordings, and, unless
// KEPLOY_STRICT_MOCK_WINDOW is set (the lax rule reads that variable alone,
// whatever test.strictMockWindow says), every data mock of the kinds the
// legacy lax rule files there (models.Mock.DeriveLifetime: HTTP, HTTP/2,
// MySQL, Postgres v1 and v2, Generic, DNS), which a test's mapping therefore
// does not narrow. The test's own mocks are staged afresh, so each run of a
// test is served its whole recording.
//
// This holds for the parsers that read the per-test tier while a window is
// open (Postgres v3, Mongo v2 and the parsers that read the per-test and
// reusable tiers as they are). A parser that re-reads its pool only when the
// test window's recorded-time bounds change (enterprise Pulsar) sees none
// change here, as it saw none before.
//
// An end closes the window and stages the pool between tests as an end
// always did (the whole pool, served as before the first test), less every
// per-test mock served while a test was open, which the proxy leaves out
// (ScopeStager): a test's recording answers no call after its test ended.
//
// That the pool staged now reaches a parser depends on the parser reading its
// tiers as they are staged. A parser that indexes a tier once per connection
// (Postgres v3 before integrations' live tier reads) keeps serving, on a
// connection opened earlier, the pool of that moment.
//
// A proxy that is not a ScopeStager is staged with the models.BaseTime
// sentinel, which opens no window: the pool a begin always staged, and for a
// test recorded with no call, the reusable tier only.
func (a *Agent) stageScope(ctx context.Context, names []string, open bool) error {
	return a.stageScopeForTest(ctx, "", names, open)
}

func (a *Agent) scopeExactOptedOut() bool {
	if config.StrictMockWindowOptedOut(a.config) {
		return true
	}
	if c, ok := a.Proxy.(integrations.StrictMockWindowOptOutChecker); ok && c.StrictMockWindowOptedOut() {
		return true
	}
	return false
}

func (a *Agent) stageScopeForTest(ctx context.Context, testName string, names []string, open bool) error {
	armExact := open && provenswitch.ExactMatching() && !a.scopeExactOptedOut()
	params := models.MockFilterParams{
		AfterTime:     models.BaseTime,
		BeforeTime:    time.Now(),
		ExactMatching: a.exactMatching.Load() || armExact,
	}
	if open {
		// Exact: an empty mapping is the test's whole recording, not "none
		// supplied" (which would stage the whole pool as the test's own).
		params.MockMapping, params.UseMappingBased, params.ExactMapping = names, true, true
	}
	stager, ok := a.Proxy.(coreAgent.ScopeStager)
	if !ok {
		return a.UpdateMockParams(ctx, params)
	}
	filtered, unfiltered, err := a.mocksForParams(ctx, params)
	if err != nil {
		return err
	}
	a.readKindFromDisk()
	var stageErr error
	if em, hasEM := a.Proxy.(coreAgent.ExactMatchingSetter); hasEM {
		a.exactMatchingMu.Lock()
		defer a.exactMatchingMu.Unlock()
		if armExact {
			prev := em.SetExactMatching(true)
			prevScopeArmed := a.scopeArmedExact
			a.exactMatching.Store(true)
			if !prev {
				a.scopeArmedExact = true
			}
			defer func() {
				if stageErr != nil {
					em.SetExactMatching(prev)
					a.exactMatching.Store(prev)
					a.scopeArmedExact = prevScopeArmed
				}
			}()
		} else if !open && a.scopeArmedExact {
			defer func() {
				if stageErr == nil {
					em.SetExactMatching(false)
					a.exactMatching.Store(false)
					a.scopeArmedExact = false
				}
			}()
		}
	}
	ots, hasOTS := a.Proxy.(coreAgent.ScopeOpenTestSetter)
	if hasOTS {
		if open {
			ots.SetScopeOpenTest(testName)
		} else {
			ots.SetScopeOpenTest("")
		}
	}
	if rs, ok := a.Proxy.(coreAgent.ScopeReplacedStager); ok {
		var replaced map[string]struct{}
		if open && len(names) > 0 {
			inMapping := make(map[string]struct{}, len(names))
			for _, n := range names {
				inMapping[n] = struct{}{}
			}
			var own []*models.Mock
			for _, mk := range filtered {
				if mk != nil {
					if _, in := inMapping[mk.Name]; in {
						own = append(own, mk)
					}
				}
			}
			replaced = models.ReplacedBy(own)
		}
		stageErr = rs.SetScopeMocksWithReplaced(ctx, filtered, unfiltered, open, replaced)
	} else {
		stageErr = stager.SetScopeMocks(ctx, filtered, unfiltered, open)
	}
	if stageErr != nil {
		if open && hasOTS {
			ots.SetScopeOpenTest("")
		}
		utils.LogError(a.logger, stageErr, "failed to stage the mocks of a test on the proxy")
		return stageErr
	}
	a.invalidateStagedUnfiltered()
	return nil
}
