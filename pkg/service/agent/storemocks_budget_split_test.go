package agent

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestStoreMocks_SpillAt30PercentAndRefuseOnlyAt85Percent pins the split
// between the 30% lazy in-place spill threshold (BudgetBytes, whose lax
// trigger fires at BudgetBytes/2 = 15% of GOMEMLIMIT) and the 85% hard
// resident refusal ceiling (hardResidentBudgetBytes, whose half-threshold
// would be 42.5% of GOMEMLIMIT) when bounded by GOMEMLIMIT (no explicit
// KEPLOY_MOCK_RESIDENT_BUDGET override):
//  1. A spillable HTTP corpus at ~19% of GOMEMLIMIT (strictly inside (15%, 25%))
//     spills in-place to disk early and succeeds; if the spill threshold were
//     wrongly raised to 50% (half-trigger 25%) or 85% (half-trigger 42.5%),
//     it would stay below the trigger and fail to spill.
//  2. A spillable HTTP corpus above 85% (>100% of GOMEMLIMIT) still succeeds
//     because early 30% spilling keeps resident bytes far below 85%.
//  3. A non-spillable lax corpus above 30% and below 85% succeeds (never
//     refused at 30%), while exceeding 85% returns ErrStoreMocksSpillBudgetExceeded.
func TestStoreMocks_SpillAt30PercentAndRefuseOnlyAt85Percent(t *testing.T) {
	// Ensure no env override shadows the GOMEMLIMIT-derived 30% / 85% split.
	t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "")
	// Temporarily pin GOMEMLIMIT to 4 MiB:
	//   30% lazy spill threshold  ~= 1.2 MiB (lax half-trigger ~= 0.6 MiB = 15%)
	//   85% hard resident ceiling ~= 3.4 MiB (half-trigger would be 1.7 MiB = 42.5%)
	const memLimit = 4 << 20
	prevLimit := debug.SetMemoryLimit(memLimit)
	t.Cleanup(func() { debug.SetMemoryLimit(prevLimit) })

	ctx := context.Background()
	base := time.Date(2026, 7, 1, 15, 0, 0, 0, time.UTC)

	makeLaxAgent := func(t *testing.T) *Agent {
		t.Helper()
		p := newRetainingMgrProxy()
		t.Cleanup(p.mm.Close)
		cfg := &config.Config{
			Agent: config.Agent{Mode: models.MODE_TEST},
			Test:  config.Test{StrictMockWindow: false},
		}
		a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
		t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })
		return a
	}

	// Case 1: Spillable HTTP corpus (~768 KiB + overhead ~= 18.9% of GOMEMLIMIT,
	// strictly inside (15%, 25%)) MUST spill early via BudgetBytes/2 (15% = 0.6 MiB)
	// and succeed (whereas a 50% threshold waits until 25% = 1.0 MiB and an 85%
	// threshold waits until 42.5% = 1.7 MiB).
	t.Run("spillable-http-at-19-percent-spills-early", func(t *testing.T) {
		a := makeLaxAgent(t)
		body := strings.Repeat("h", 128<<10) // 128 KiB each x 6 = 768 KiB (~18.9% with overhead)
		streamMocksViaPipe(t, a, 6, 0,
			func(i int) *models.Mock {
				ts := base.Add(time.Duration(i) * time.Second)
				return &models.Mock{
					Version: "api.keploy.io/v1beta1",
					Name:    fmt.Sprintf("http-mid-%02d", i),
					Kind:    models.HTTP,
					Spec: models.MockSpec{
						Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(time.Millisecond),
						HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://svc/mid/%d", i)},
						HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
					},
				}
			},
			nil,
		)
		st := loadStorage(t, a)
		if st.diskMocks == nil || st.diskMocks.SpilledResponses() == 0 {
			t.Fatalf("expected early in-place response spill above 15%% half-budget trigger (1.0 MiB > 0.6 MiB), got disk=%v spilled=%d",
				st.diskMocks, func() int {
					if st.diskMocks == nil {
						return 0
					}
					return st.diskMocks.SpilledResponses()
				}())
		}
	})

	// Case 2: Spillable HTTP corpus (~4.5 MiB: >85% AND >100% of GOMEMLIMIT)
	// MUST still succeed because 30% spilling keeps resident bytes tiny.
	t.Run("spillable-http-above-85-passes", func(t *testing.T) {
		a := makeLaxAgent(t)
		body := strings.Repeat("b", 128<<10) // 128 KiB each x 36 = 4.5 MiB
		streamMocksViaPipe(t, a, 36, 0,
			func(i int) *models.Mock {
				ts := base.Add(time.Duration(i) * time.Second)
				return &models.Mock{
					Version: "api.keploy.io/v1beta1",
					Name:    fmt.Sprintf("http-big-%02d", i),
					Kind:    models.HTTP,
					Spec: models.MockSpec{
						Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(time.Millisecond),
						HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://svc/big/%d", i)},
						HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
					},
				}
			},
			nil,
		)
		st := loadStorage(t, a)
		if st.diskMocks == nil || st.diskMocks.SpilledResponses() < 30 {
			t.Fatalf("expected >85%% spillable corpus to spill and succeed, got disk=%v spilled=%d", st.diskMocks, st.diskMocks.SpilledResponses())
		}
	})

	// Case 3: Non-spillable Generic corpus (~2.0 MiB: >30% and <85%) MUST NOT
	// be refused at 30%; exceeding 85% (~4.0 MiB) MUST return 507 budget error.
	t.Run("non-spillable-between-30-and-85-passes-above-85-refused", func(t *testing.T) {
		payload := strings.Repeat("g", 128<<10) // 128 KiB each
		makeGeneric := func(i int) *models.Mock {
			ts := base.Add(time.Duration(i) * time.Second)
			return &models.Mock{
				Version: "api.keploy.io/v1beta1",
				Name:    fmt.Sprintf("gen-%02d", i),
				Kind:    models.GENERIC,
				Spec: models.MockSpec{
					Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "utf-8", Data: "req"}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "utf-8", Data: payload}}}},
				},
			}
		}

		// 16 x 128 KiB = 2.0 MiB (> 30% = 1.2 MiB, < 85% = 3.4 MiB) -> PASS.
		aMid := makeLaxAgent(t)
		var midMocks []*models.Mock
		for i := 0; i < 16; i++ {
			midMocks = append(midMocks, makeGeneric(i))
		}
		hMid, decMid := readHeaderAndDecoder(t, encodeStreamBody(t, midMocks, nil))
		if err := aMid.StoreMocksStream(ctx, hMid, decMid); err != nil {
			t.Fatalf("non-spillable corpus at ~50%% GOMEMLIMIT (between 30%% and 85%%) must pass, got: %v", err)
		}

		// 32 x 128 KiB = 4.0 MiB (> 85% = 3.4 MiB) -> ErrStoreMocksSpillBudgetExceeded.
		aHigh := makeLaxAgent(t)
		var highMocks []*models.Mock
		for i := 0; i < 32; i++ {
			highMocks = append(highMocks, makeGeneric(i))
		}
		hHigh, decHigh := readHeaderAndDecoder(t, encodeStreamBody(t, highMocks, nil))
		err := aHigh.StoreMocksStream(ctx, hHigh, decHigh)
		if !errors.Is(err, ErrStoreMocksSpillBudgetExceeded) {
			t.Fatalf("non-spillable lax corpus above 85%% GOMEMLIMIT: err = %v, want ErrStoreMocksSpillBudgetExceeded", err)
		}
	})
}
