package agent

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestStoreMocks_SpillThresholdAndContainerCeiling pins the split between the
// lax-mode lazy response spill threshold (LaxSpillTriggerBytes: 50% of
// container limit when GOMEMLIMIT is set, 35% when GOMEMLIMIT is unset) and
// the 90% hard container resident refusal ceiling (hardResidentBudgetBytes):
//  1. With GOMEMLIMIT set on a 4 MiB container (50% = 2.0 MiB lax trigger), a
//     1.5 MiB (37.5%) spillable HTTP corpus stays resident (zero disk I/O),
//     while a 2.5 MiB (62.5%) corpus spills cleanly to disk.
//  2. With GOMEMLIMIT unset on a 4 MiB container (35% = 1.4 MiB lax trigger),
//     a 1.6 MiB (40%) spillable HTTP corpus spills early before GOGC=100 OOM.
//  3. A spillable HTTP corpus above 100% of container limit (4.5 MiB) still
//     succeeds because spilling keeps resident bytes far below 90%.
//  4. A non-spillable lax corpus below 90% (~85%) succeeds, while exceeding
//     90% (3.60 MiB) returns ErrStoreMocksSpillBudgetExceeded.
func TestStoreMocks_SpillThresholdAndContainerCeiling(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "")
	// Pin container limit to 4 MiB via KEPLOY_MEMORY_LIMIT_BYTES so this test
	// is deterministic even inside a larger host cgroup.
	const containerLimit = 4 << 20
	t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", strconv.Itoa(containerLimit))
	// Use 75% of containerLimit (<= 90% effective GOMEMLIMIT cap) so the
	// effective-GOMEMLIMIT subtests exercise the 50% lazy spill trigger.
	prevLimit := debug.SetMemoryLimit(3 << 20)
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

	makeHTTPMock := func(prefix, body string) func(int) *models.Mock {
		return func(i int) *models.Mock {
			ts := base.Add(time.Duration(i) * time.Second)
			return &models.Mock{
				Version: "api.keploy.io/v1beta1",
				Name:    fmt.Sprintf("%s-%02d", prefix, i),
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://svc/%s/%d", prefix, i)},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
				},
			}
		}
	}

	// Case 1a: With GOMEMLIMIT set (50% trigger = 2.0 MiB), 1.5 MiB stays in RAM
	// with zero disk I/O, while 2.5 MiB spills cleanly to disk.
	t.Run("with-gomemlimit-below-50-stays-resident-above-50-spills", func(t *testing.T) {
		body := strings.Repeat("h", 128<<10) // 128 KiB each
		aLow := makeLaxAgent(t)
		streamMocksViaPipe(t, aLow, 12, 0, makeHTTPMock("http-low", body), nil) // 1.5 MiB < 2.0 MiB
		stLow := loadStorage(t, aLow)
		if stLow.diskMocks != nil && stLow.diskMocks.SpilledResponses() > 0 {
			t.Fatalf("expected 1.5 MiB (<50%% container with GOMEMLIMIT) to stay resident without disk I/O, got spilled=%d",
				stLow.diskMocks.SpilledResponses())
		}

		aHigh := makeLaxAgent(t)
		streamMocksViaPipe(t, aHigh, 20, 0, makeHTTPMock("http-mid", body), nil) // 2.5 MiB > 2.0 MiB
		stHigh := loadStorage(t, aHigh)
		if stHigh.diskMocks == nil || stHigh.diskMocks.SpilledResponses() == 0 {
			t.Fatalf("expected 2.5 MiB (>50%% container trigger 2.0 MiB) to spill in-place, got disk=%v", stHigh.diskMocks)
		}
	})

	// Case 1b: With GOMEMLIMIT unset (35% trigger = 1.4 MiB), 1.6 MiB spills early.
	t.Run("without-gomemlimit-above-35-spills-early", func(t *testing.T) {
		saved := debug.SetMemoryLimit(1<<63 - 1)
		t.Cleanup(func() { debug.SetMemoryLimit(saved) })
		body := strings.Repeat("u", 128<<10) // 128 KiB x 13 = 1.625 MiB > 1.4 MiB
		a := makeLaxAgent(t)
		streamMocksViaPipe(t, a, 13, 0, makeHTTPMock("http-nogomem", body), nil)
		st := loadStorage(t, a)
		if st.diskMocks == nil || st.diskMocks.SpilledResponses() == 0 {
			t.Fatalf("expected 1.625 MiB (>35%% container trigger 1.4 MiB without GOMEMLIMIT) to spill early, got disk=%v", st.diskMocks)
		}
	})

	// Case 2: Spillable HTTP corpus (~4.5 MiB > 100% of container limit) MUST
	// still succeed because spilling keeps resident bytes tiny.
	t.Run("spillable-http-above-container-limit-passes", func(t *testing.T) {
		a := makeLaxAgent(t)
		body := strings.Repeat("b", 128<<10) // 128 KiB each x 36 = 4.5 MiB
		streamMocksViaPipe(t, a, 36, 0, makeHTTPMock("http-big", body), nil)
		st := loadStorage(t, a)
		if st.diskMocks == nil || st.diskMocks.SpilledResponses() < 30 {
			t.Fatalf("expected >100%% spillable corpus to spill and succeed, got disk=%v spilled=%d", st.diskMocks, st.diskMocks.SpilledResponses())
		}
	})

	// Case 3: Non-spillable Generic corpus below 90% (~85%) passes; exceeding
	// 90% (3.60 MiB) returns ErrStoreMocksSpillBudgetExceeded.
	t.Run("non-spillable-below-90-passes-above-90-refused", func(t *testing.T) {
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

		// 27 x 128 KiB + overhead ~= 3.40 MiB (~85% of 4 MiB, < 90% = 3.6 MiB) -> PASS.
		aMid := makeLaxAgent(t)
		var midMocks []*models.Mock
		for i := 0; i < 27; i++ {
			midMocks = append(midMocks, makeGeneric(i))
		}
		hMid, decMid := readHeaderAndDecoder(t, encodeStreamBody(t, midMocks, nil))
		if err := aMid.StoreMocksStream(ctx, hMid, decMid); err != nil {
			t.Fatalf("non-spillable corpus at ~85%% container limit (between 30%% and 90%%) must pass, got: %v", err)
		}

		// 30 x 128 KiB + overhead ~= 3.78 MiB (> 90% = 3.6 MiB) -> ErrStoreMocksSpillBudgetExceeded.
		aHigh := makeLaxAgent(t)
		var highMocks []*models.Mock
		for i := 0; i < 30; i++ {
			highMocks = append(highMocks, makeGeneric(i))
		}
		hHigh, decHigh := readHeaderAndDecoder(t, encodeStreamBody(t, highMocks, nil))
		err := aHigh.StoreMocksStream(ctx, hHigh, decHigh)
		if !errors.Is(err, ErrStoreMocksSpillBudgetExceeded) {
			t.Fatalf("non-spillable lax corpus above 90%% container limit: err = %v, want ErrStoreMocksSpillBudgetExceeded", err)
		}
	})
}
