package proxy

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestStrictHTTP_OutsideDatedFilenameAndNumericYearMonthIDs(t *testing.T) {
	recAt := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	replayNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	newStartMM := func(t *testing.T, mocks []*models.Mock, exact bool) *MockManager {
		t.Helper()
		for _, m := range mocks {
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeReuse
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(exact)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		wireRecordedAllForTest(mm, mocks)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: recAt.Add(10 * time.Second), End: recAt.Add(20 * time.Second)},
		})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recAt.Add(10*time.Second))
		if exact {
			names := make([]string, len(mocks))
			for i, m := range mocks {
				names[i] = m.Name
			}
			mm.ServeExactPool("startup", names)
		}
		return mm
	}

	for _, mode := range []string{"0", "1"} {
		t.Run("PROVEN="+mode, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", mode)
			exact := mode == "1"

			t.Run("dated_export_filename_varying_day_distance", func(t *testing.T) {
				m := makeDynHTTPMock("m-export", http.MethodGet, "upstream.local:8097",
					"/exports/prices-daily-20261218.csv", "", "",
					"export,sku,price\nprices-daily-20261218,sku-1,101\n", recAt)
				mm := newStartMM(t, []*models.Mock{m}, exact)
				h := httpint.New(zap.NewNop())
				st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "upstream.local:8097",
					"/exports/prices-daily-20261223.csv", "", "", nil)
				if st != http.StatusOK {
					t.Fatalf("outside dated export filename got status %d body=%q, want 200", st, body)
				}
			})

			t.Run("numeric_account_id_looking_like_yyyymm", func(t *testing.T) {
				m := makeDynHTTPMock("m-acct-200101", http.MethodGet, "upstream.local:8097",
					"/accounts/200101", "", "", `{"id":"acct-200101"}`, recAt)
				mm := newStartMM(t, []*models.Mock{m}, exact)
				h := httpint.New(zap.NewNop())
				st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "upstream.local:8097",
					"/accounts/200102", "", "", nil)
				if exact {
					if st != http.StatusBadGateway {
						t.Fatalf("PROVEN=1 outside changed account 200101->200102 must refuse 502, got %d %q", st, body)
					}
				} else if st != http.StatusOK || body != `{"id":"acct-200101"}` {
					t.Fatalf("outside single-account 200101->200102 got %d %q, want 200 acct-200101", st, body)
				}
			})

			t.Run("numeric_account_id_202612_to_202613", func(t *testing.T) {
				m := makeDynHTTPMock("m-acct-202612", http.MethodGet, "upstream.local:8097",
					"/accounts/202612", "", "", `{"id":"acct-202612"}`, recAt)
				mm := newStartMM(t, []*models.Mock{m}, exact)
				h := httpint.New(zap.NewNop())
				st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "upstream.local:8097",
					"/accounts/202613", "", "", nil)
				if st != http.StatusOK || body != `{"id":"acct-202612"}` {
					t.Fatalf("outside single-account 202612->202613 got %d %q, want 200 acct-202612", st, body)
				}
			})

			t.Run("two_numeric_accounts_swapped_order_stay_own", func(t *testing.T) {
				m1 := makeDynHTTPMock("m-acct-1", http.MethodGet, "upstream.local:8097",
					"/accounts/200101", "", "", `{"id":"acct-200101"}`, recAt)
				m2 := makeDynHTTPMock("m-acct-2", http.MethodGet, "upstream.local:8097",
					"/accounts/200102", "", "", `{"id":"acct-200102"}`, recAt.Add(time.Second))
				mm := newStartMM(t, []*models.Mock{m1, m2}, exact)
				h := httpint.New(zap.NewNop())
				for _, id := range []string{"200102", "200101"} {
					st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "upstream.local:8097",
						"/accounts/"+id, "", "", nil)
					want := fmt.Sprintf(`{"id":"acct-%s"}`, id)
					if st != http.StatusOK || body != want {
						t.Fatalf("two-account swapped %s got %d %q, want 200 %s", id, st, body, want)
					}
				}
			})

			if !exact {
				t.Run("short_dated_segment_wrong_distance_stays_refused", func(t *testing.T) {
					m := makeDynHTTPMock("m-rates", http.MethodGet, "upstream.local:8097",
						"/rates/2026-12-18", "", "", `{"rate":1}`, recAt)
					mm := newStartMM(t, []*models.Mock{m}, false)
					h := httpint.New(zap.NewNop())
					st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "upstream.local:8097",
						"/rates/2026-12-23", "", "", nil)
					if st != http.StatusBadGateway {
						t.Fatalf("short dated segment 2026-12-18->2026-12-23 got %d %q, want 502", st, body)
					}
				})
			}

			t.Run("own_clock_read_beats_unstarted_future_test_recording", func(t *testing.T) {
				// Test 1 recorded minute 1, Test 2 recorded minute 2; replay runs
				// shortly after in minute 2 before Test 2 begins. Test 1 must get
				// its own unused clock-shifted recording instead of Test 2's.
				t1At := time.Date(2026, 12, 26, 13, 1, 55, 0, time.UTC)
				t2At := time.Date(2026, 12, 26, 13, 2, 1, 0, time.UTC)
				autoNow := time.Date(2026, 12, 26, 13, 2, 7, 0, time.UTC)

				m1 := makeDynHTTPMock("m-poll-t1", http.MethodGet, "127.0.0.1:8097",
					"/polls/poll.df?at=2026-12-26T13%3A01%3A00Z", "", "",
					`{"answer":"poll.df first"}`, t1At)
				m1.TestModeInfo.IsFiltered = true
				m1.TestModeInfo.Lifetime = models.LifetimePerTest
				m2 := makeDynHTTPMock("m-poll-t2", http.MethodGet, "127.0.0.1:8097",
					"/polls/poll.df?at=2026-12-26T13%3A02%3A00Z", "", "",
					`{"answer":"poll.df second"}`, t2At)
				m2.TestModeInfo.IsFiltered = true
				m2.TestModeInfo.Lifetime = models.LifetimePerTest

				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return autoNow, true })
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				wireRecordedAllForTest(mm, []*models.Mock{m1, m2})
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-poll-1", Start: t1At.Add(-time.Second), End: t1At.Add(time.Second)},
					{TestCase: "tc-poll-2", Start: t2At.Add(-time.Second), End: t2At.Add(time.Second)},
				})
				mm.SetMocksWithWindow([]*models.Mock{m1}, nil, t1At.Add(-time.Second), t1At.Add(time.Second))
				mm.ServeExactTest("tc-poll-1", []*models.Mock{m1})

				h := httpint.New(zap.NewNop())
				st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "127.0.0.1:8097",
					"/polls/poll.df?at=2026-12-26T13%3A02%3A00Z", "", "", nil)
				if st != http.StatusOK || body != `{"answer":"poll.df first"}` {
					t.Fatalf("test 1 own clock read got %d %q, want 200 poll.df first (never unstarted test 2)", st, body)
				}
			})
		})
	}
}
