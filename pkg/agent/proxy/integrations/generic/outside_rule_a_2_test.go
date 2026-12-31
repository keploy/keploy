package generic_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestAppStartGenericRealParserMissMemoDoesNotRescan verifies through the real
// generic parser (FuzzyMatchForTest) that repeated unmatched app-start probes
// against a real MockManager with disk generic mocks including hidden Pause-1
// recordings scan the recorded set ONCE and memoize the miss rather than
// rescanning N recordings on every retry.
func TestAppStartGenericRealParserMissMemoDoesNotRescan(t *testing.T) {
	const nMocks = 80
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	diskMocks := make([]*models.Mock, 0, nMocks)
	for i := 0; i < nMocks; i++ {
		off := 100*time.Millisecond + time.Duration(i)*time.Millisecond
		if i >= nMocks/2 {
			off = 1700*time.Millisecond + time.Duration(i)*time.Millisecond
		}
		reqAt := t0.Add(off)
		diskMocks = append(diskMocks, &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("gen-memo-%03d", i),
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				ReqTimestampMock: reqAt,
				ResTimestampMock: reqAt.Add(time.Millisecond),
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("get item:%03d\r\n", i)}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: "VALUE item 0 2\r\nok\r\nEND\r\n"}},
				}},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:        models.LifetimePerTest,
				LifetimeDerived: true,
			},
		})
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SetExactMatching(true)
	mm.SeedStartupCutoff(t0.Add(time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: t0.Add(time.Second), End: t0.Add(1500 * time.Millisecond)},
	})

	var loads atomic.Int64
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		if kind != models.GENERIC {
			return nil
		}
		for _, mk := range diskMocks {
			cur := mk
			if !visit(cur.Name, func() (*models.Mock, error) {
				loads.Add(1)
				return cur, nil
			}) {
				break
			}
		}
		return nil
	})
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range diskMocks {
			cur := mk
			if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, nil)

	ctx := context.Background()
	const probes = 25
	for i := 0; i < probes; i++ {
		call := mm.MarkCallRound()
		held, rel := mm.HoldToRound(call)
		ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("version\r\n")}, held)
		rel()
		if err != nil {
			t.Fatalf("probe %d: FuzzyMatchForTest err: %v", i, err)
		}
		if ok {
			t.Fatalf("probe %d: unexpected match for unmatched version probe", i)
		}
	}

	// Allow 1 scan for the outside miss memo (plus at most 1 scan if set-level
	// helper warmed once), strictly far below 25*80=2000 rescans.
	if got := loads.Load(); got > int64(2*nMocks) {
		t.Fatalf("unmatched generic app-start probe rescanned disk on retries: got %d loads across %d probes (want <= %d)", got, probes, 2*nMocks)
	}
}
