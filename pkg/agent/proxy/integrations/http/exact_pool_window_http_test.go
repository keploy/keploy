package http_test

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTPExactOwnCallDoesNotBuildOriginIndex verifies that an exact own HTTP
// call inside an open test does not trigger buildOriginIndex /
// RangeAllRecordedSetRequestsOnly just to read ClockZonePin.
func TestHTTPExactOwnCallDoesNotBuildOriginIndex(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	base := time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC)

	ownMock := makeHTTPWindowMock("test1-own", "GET", "http://api.internal/own/1000001", "own-1000001", base.Add(time.Second))
	ownMock.TestModeInfo.Lifetime = models.LifetimePerTest
	ownMock.TestModeInfo.Consume = models.ConsumeReuse

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	var allScans atomic.Int64
	mm.SetRecordedAllRequestsOnly(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		allScans.Add(1)
		return nil
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactTest("test-1", []*models.Mock{ownMock})

	hdrs := http.Header{
		"Host":   {"api.internal"},
		"Accept": {"application/json"},
	}
	ok, got, _, _, err := httpparser.MatchForWindowTest(
		context.Background(), "GET", "http://api.internal/own/1000001", hdrs, nil, mm, mm, nil, true, true,
	)
	if err != nil || !ok || got == nil || got.Name != "test1-own" {
		t.Fatalf("MatchForWindowTest = (%v, %v, %v), want test1-own", ok, got, err)
	}
	if scans := allScans.Load(); scans != 0 {
		t.Fatalf("exact own HTTP call triggered RangeAllRecordedSetRequestsOnly %d times (buildOriginIndex), want 0", scans)
	}
}

// TestHTTPGiantOutsidePoolCohortMatchesDefaultMode verifies that an outside-test
// ExactPoolWindow cohort exceeding giantCohortThreshold (4,096) matches and
// serves in both default (!KEPLOY_PROVEN) and KEPLOY_PROVEN=1 modes even when
// OutsideTestPool is active (hasOTPool == true).
func TestHTTPGiantOutsidePoolCohortMatchesDefaultMode(t *testing.T) {
	base := time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC)
	hdrs := http.Header{
		"Host":         {"config-service.internal"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}
	const cohortSize = 4200

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(8 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			poolNames := make([]string, 0, cohortSize)
			for i := 0; i < cohortSize; i++ {
				nm := fmt.Sprintf("giant-gap-%05d", i)
				mk := &models.Mock{
					Version: models.GetVersion(),
					Name:    nm,
					Kind:    models.HTTP,
					Spec: models.MockSpec{
						Metadata: map[string]string{"type": "mocks"},
						HTTPReq: &models.HTTPReq{
							Method: models.Method("POST"),
							URL:    "http://config-service.internal/v1/gap-poll",
							Header: map[string]string{
								"Host":         "config-service.internal",
								"Accept":       "application/json",
								"Content-Type": "application/json",
							},
							Body: fmt.Sprintf(`{"id":%d}`, i),
						},
						HTTPResp: &models.HTTPResp{
							StatusCode: 200,
							Header:     map[string]string{"Content-Type": "application/json"},
							Body:       fmt.Sprintf(`{"id":%d}`, i),
						},
						ReqTimestampMock: base.Add(time.Duration(i+1) * time.Millisecond),
						ResTimestampMock: base.Add(time.Duration(i+6) * time.Millisecond),
					},
					TestModeInfo: models.TestModeInfo{
						Lifetime:        models.LifetimeSession,
						LifetimeDerived: true,
						Consume:         models.ConsumeReuse,
					},
				}
				if err := disk.Add(mk); err != nil {
					t.Fatal(err)
				}
				poolNames = append(poolNames, nm)
			}
			if err := disk.Flush(); err != nil {
				t.Fatal(err)
			}
			disk.Finalize()

			pw, err := proxy.NewExactPoolWindow(disk, 16<<20, poolNames, false, time.Time{}, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactPoolWindow(pw)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
			mm.ServeExactPool("gap-0", poolNames)

			for _, wantIdx := range []int{0, 2500, 4199} {
				body := []byte(fmt.Sprintf(`{"id":%d}`, wantIdx))
				ok, got, _, _, mErr := httpparser.MatchForWindowTest(
					context.Background(), "POST", "http://config-service.internal/v1/gap-poll", hdrs, body, mm, mm, nil, true, true,
				)
				if mErr != nil || !ok || got == nil {
					t.Fatalf("proven=%q idx=%d: MatchForWindowTest failed ok=%v got=%v err=%v", proven, wantIdx, ok, got, mErr)
				}
				wantName := fmt.Sprintf("giant-gap-%05d", wantIdx)
				if got.Name != wantName {
					t.Fatalf("proven=%q idx=%d: got %s, want %s", proven, wantIdx, got.Name, wantName)
				}
			}
		})
	}
}
