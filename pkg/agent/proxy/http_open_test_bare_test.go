package proxy

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTP_OpenTestBareWrite_NeverStealsEarlierPause reproduces the open-test
// "bare" write leak across three setups:
//   - a Concurrent later-pause POST on another snake_case route (/v_more_num),
//   - a normal non-Concurrent own POST on a similar snake_case route without
//     any across-test Concurrent recording, and
//   - an unrelated own POST on the same route (/v_more_bare).
//
// In every setup, a live POST /v_more_bare carrying an unproved random-code
// trace ("nz-<12 letters>") must never steal an earlier pause's
// outside-every-test /v_more_bare recording in either M0 or M1.
func TestHTTP_OpenTestBareWrite_NeverStealsEarlierPause(t *testing.T) {
	base := time.Date(2026, 12, 27, 19, 44, 0, 0, time.UTC)

	makeJSONMock := func(name, path, body, resp string, ts time.Time, own, concurrent bool) *models.Mock {
		m := makeDynHTTPMock(name, http.MethodPost, "127.0.0.1:18080", path, "application/json", body, resp, ts)
		m.TestModeInfo.IsFiltered = own
		m.TestModeInfo.Concurrent = concurrent
		if own {
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		} else {
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		}
		m.TestModeInfo.LifetimeDerived = true
		return m
	}

	for _, mode := range []struct {
		name   string
		proven bool
	}{
		{name: "default_proven0", proven: false},
		{name: "proven1", proven: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			provenswitch.Pin(mode.proven)
			t.Cleanup(provenswitch.Unpin)

			for _, sc := range []struct {
				name       string
				concurrent bool
				sameRouteM bool
			}{
				{name: "concurrent_other_snake_case_route", concurrent: true, sameRouteM: false},
				{name: "own_normal_post_similar_route_no_across", concurrent: false, sameRouteM: false},
				{name: "own_unrelated_same_route", concurrent: false, sameRouteM: true},
			} {
				t.Run(sc.name, func(t *testing.T) {
					mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(200 * time.Second), true })
					mm.ResetForReplaySession()

					// Pause 0 (app start) -> T1 -> Pause 1 (16 bare recordings) -> T2 (open) -> Pause 2.
					mm.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "tc-1", Start: base.Add(10 * time.Second), End: base.Add(20 * time.Second)},
						{TestCase: "tc-2", Start: base.Add(60 * time.Second), End: base.Add(80 * time.Second)},
						{TestCase: "tc-3", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
					})

					var pool []*models.Mock
					for i := 0; i < 16; i++ {
						trace := fmt.Sprintf("nz-rec%09d", i)
						m := makeJSONMock(
							fmt.Sprintf("bare-p1-%02d", i),
							"/v_more_bare",
							fmt.Sprintf(`{"worker":"mailer","trace":%q}`, trace),
							fmt.Sprintf(`{"row":%d}`, i+1),
							base.Add(time.Duration(25+i)*time.Second),
							false,
							false,
						)
						pool = append(pool, m)
					}

					numTS := base.Add(66 * time.Second)
					if sc.concurrent {
						numTS = base.Add(85 * time.Second)
					}
					t2Own := []*models.Mock{
						makeJSONMock("t2-beat", "/v_more_beat", `{"worker":"mailer","beat":1}`, `{"ok":true}`, base.Add(65*time.Second), true, false),
						makeJSONMock("t2-num", "/v_more_num", `{"worker":"mailer","seq":42}`, `{"row":99}`, numTS, true, sc.concurrent),
					}
					if sc.sameRouteM {
						t2Own = append(t2Own, makeJSONMock(
							"t2-own-other-bare",
							"/v_more_bare",
							`{"worker":"billing","trace":"fixed-own-trace"}`,
							`{"row":777}`,
							base.Add(67*time.Second),
							true,
							false,
						))
					}

					allRecorded := append([]*models.Mock{}, t2Own...)
					allRecorded = append(allRecorded, pool...)
					mm.SetMocksWithWindow(t2Own, pool, models.BaseTime, base.Add(200*time.Second))
					mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
						for _, rec := range allRecorded {
							m := rec
							if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
								break
							}
						}
						return nil
					})
					mm.ServeExactTest("tc-2", t2Own)

					h := httpint.New(zap.NewNop())
					answered := 0
					for i := 0; i < 10; i++ {
						liveBody := fmt.Sprintf(`{"worker":"mailer","trace":"nz-live%c%c%c%c%c%c%c%c"}`,
							'a'+byte(i), 'b'+byte(i), 'c'+byte(i), 'd'+byte(i),
							'e'+byte(i), 'f'+byte(i), 'g'+byte(i), 'h'+byte(i))
						st, body, err := sendDynamicRawHTTPWithDeadline(
							t, h, mm,
							makeRawReq(http.MethodPost, "127.0.0.1:18080", "/v_more_bare", "application/json", liveBody, nil),
							5*time.Second,
						)
						if err == nil && st == http.StatusOK {
							answered++
							t.Errorf("call %d unexpectedly answered from earlier pause: st=%d body=%q", i, st, body)
						}
					}
					if answered != 0 {
						t.Fatalf("bare open-test writes answered=%d/10, want 0/10", answered)
					}
				})
			}
		})
	}
}
