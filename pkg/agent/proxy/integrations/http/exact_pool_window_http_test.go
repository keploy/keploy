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

			loadsBefore := disk.DiskLoads()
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
			// Exact (method, path, body) key (B\x00) must admit and settle each
			// distinct-body POST in O(1) without streaming the 4,200-mock route.
			if loads := disk.DiskLoads() - loadsBefore; loads > 16 {
				t.Fatalf("proven=%q: expected O(1) exact-body disk loads (<=16) for 3 giant-route POSTs, got %d", proven, loads)
			}
		})
	}
}

// TestHTTPGiantOutsidePool_SameHostWinsWithEqualBody verifies that in default
// mode, a giant outside-test HTTP cohort (>4,096 mocks on the same path with
// equal bodies across two hosts) serves the matching same-host recording in
// unused-first order before considering another host's recording, and falls
// back to another host only when zero same-host recordings exist.
func TestHTTPGiantOutsidePool_SameHostWinsWithEqualBody(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	base := time.Date(2026, 12, 27, 2, 15, 0, 0, time.UTC)

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	const totalA = 4110
	poolNames := make([]string, 0, totalA+2)
	for i := 0; i < totalA; i++ {
		nm := fmt.Sprintf("host-a-%05d", i)
		mk := makeHTTPWindowMock(nm, "GET", "http://service-a.internal/config", "from-service-a", base.Add(time.Duration(i+1)*time.Millisecond))
		mk.Spec.HTTPReq.Header = map[string]string{"Host": "service-a.internal", "Accept": "application/json"}
		mk.TestModeInfo.Lifetime = models.LifetimeSession
		mk.TestModeInfo.LifetimeDerived = true
		mk.TestModeInfo.Consume = models.ConsumeReuse
		if err := disk.Add(mk); err != nil {
			t.Fatal(err)
		}
		poolNames = append(poolNames, nm)
	}
	for i := 0; i < 2; i++ {
		nm := fmt.Sprintf("host-b-%02d", i)
		mk := makeHTTPWindowMock(nm, "GET", "http://service-b.internal/config", fmt.Sprintf("from-service-b-%d", i), base.Add(time.Duration(totalA+i+1)*time.Millisecond))
		mk.Spec.HTTPReq.Header = map[string]string{"Host": "service-b.internal", "Accept": "application/json"}
		mk.TestModeInfo.Lifetime = models.LifetimeSession
		mk.TestModeInfo.LifetimeDerived = true
		mk.TestModeInfo.Consume = models.ConsumeReuse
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
	mm.ServeExactPool("gap-hosts", poolNames)

	hdrsB := http.Header{"Host": {"service-b.internal"}, "Accept": {"application/json"}}
	ok, got, _, _, mErr := httpparser.MatchForWindowTest(
		context.Background(), "GET", "http://service-b.internal/config", hdrsB, nil, mm, mm, nil, true, true,
	)
	if mErr != nil || !ok || got == nil {
		t.Fatalf("service-b call failed: ok=%v got=%v err=%v", ok, got, mErr)
	}
	if got.Name != "host-b-00" {
		t.Fatalf("service-b call got %s (%s), want host-b-00 (same-host must beat earlier service-a recording)", got.Name, got.Spec.HTTPResp.Body)
	}

	// Second identical poll to service-b must advance to unused host-b-01 before
	// reusing host-b-00 (and never drift to service-a).
	ok2, got2, _, _, mErr2 := httpparser.MatchForWindowTest(
		context.Background(), "GET", "http://service-b.internal/config", hdrsB, nil, mm, mm, nil, true, true,
	)
	if mErr2 != nil || !ok2 || got2 == nil {
		t.Fatalf("service-b 2nd poll failed: ok=%v got=%v err=%v", ok2, got2, mErr2)
	}
	if got2.Name != "host-b-01" {
		t.Fatalf("service-b 2nd poll got %s, want host-b-01 (unused recording must come first)", got2.Name)
	}

	// Call to an unrecorded host (service-c) still falls back cleanly to another host (matching the released version).
	hdrsC := http.Header{"Host": {"service-c.internal"}, "Accept": {"application/json"}}
	ok3, got3, _, _, mErr3 := httpparser.MatchForWindowTest(
		context.Background(), "GET", "http://service-c.internal/config", hdrsC, nil, mm, mm, nil, true, true,
	)
	if mErr3 != nil || !ok3 || got3 == nil {
		t.Fatalf("service-c fallback call failed: ok=%v got=%v err=%v", ok3, got3, mErr3)
	}
}

// TestHTTPGiantRoute_InTestRepeatD1D1D2_ReadAndWrite verifies door order on
// giant HTTP routes: inside an open test (>4,096 gap recordings on the same
// path), repeating d1 before d2 (d1, d1, d2) serves (1, 1, 2) for reads
// (never stealing d2 for the repeated d1) and refuses the repeated write d1
// while leaving d2 intact for the third call.
func TestHTTPGiantRoute_InTestRepeatD1D1D2_ReadAndWrite(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	base := time.Date(2026, 12, 27, 2, 30, 0, 0, time.UTC)

	t.Run("read_d1_d1_d2", func(t *testing.T) {
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		const gapCount = 4150
		poolNames := make([]string, 0, gapCount)
		for i := 0; i < gapCount; i++ {
			nm := fmt.Sprintf("gap-rate-%05d", i)
			mk := makeHTTPWindowMock(nm, "GET", fmt.Sprintf("http://rates.internal/rates?date=2025-01-01&seq=%d", i), fmt.Sprintf("gap-%d", i), base.Add(time.Duration(i+1)*time.Millisecond))
			mk.Spec.HTTPReq.Header = map[string]string{"Host": "rates.internal", "Accept": "application/json"}
			mk.TestModeInfo.Lifetime = models.LifetimePerTest
			if err := disk.Add(mk); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, nm)
		}
		ownD1 := makeHTTPWindowMock("own-d1", "GET", "http://rates.internal/rates?date=2026-12-27", "rate-day-1", base.Add(10*time.Second))
		ownD1.Spec.HTTPReq.Header = map[string]string{"Host": "rates.internal", "Accept": "application/json"}
		ownD1.TestModeInfo.Lifetime = models.LifetimePerTest
		ownD2 := makeHTTPWindowMock("own-d2", "GET", "http://rates.internal/rates?date=2026-12-26", "rate-day-2", base.Add(11*time.Second))
		ownD2.Spec.HTTPReq.Header = map[string]string{"Host": "rates.internal", "Accept": "application/json"}
		ownD2.TestModeInfo.Lifetime = models.LifetimePerTest
		if err := disk.Add(ownD1); err != nil {
			t.Fatal(err)
		}
		if err := disk.Add(ownD2); err != nil {
			t.Fatal(err)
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
		// Open test exposes the giant gap pool alongside its own d1 & d2.
		mm.ServeExactWorker(poolNames)
		mm.ServeExactTest("test-rates", []*models.Mock{ownD1, ownD2})

		hdrs := http.Header{"Host": {"rates.internal"}, "Accept": {"application/json"}}
		ok1, g1, _, _, e1 := httpparser.MatchForWindowTest(context.Background(), "GET", "http://rates.internal/rates?date=2026-12-27", hdrs, nil, mm, mm, nil, true, true)
		if e1 != nil || !ok1 || g1 == nil || g1.Spec.HTTPResp.Body != "rate-day-1" {
			t.Fatalf("call 1 (d1): ok=%v got=%v err=%v, want rate-day-1", ok1, g1, e1)
		}
		ok2, g2, _, _, e2 := httpparser.MatchForWindowTest(context.Background(), "GET", "http://rates.internal/rates?date=2026-12-27", hdrs, nil, mm, mm, nil, true, true)
		if e2 != nil || !ok2 || g2 == nil || g2.Spec.HTTPResp.Body != "rate-day-1" {
			t.Fatalf("call 2 (repeat d1): ok=%v got=%v (body=%v) err=%v, want rate-day-1 (must NOT steal d2)", ok2, g2, bodyOf(g2), e2)
		}
		ok3, g3, _, _, e3 := httpparser.MatchForWindowTest(context.Background(), "GET", "http://rates.internal/rates?date=2026-12-26", hdrs, nil, mm, mm, nil, true, true)
		if e3 != nil || !ok3 || g3 == nil || g3.Spec.HTTPResp.Body != "rate-day-2" {
			t.Fatalf("call 3 (d2): ok=%v got=%v (body=%v) err=%v, want rate-day-2", ok3, g3, bodyOf(g3), e3)
		}
	})

	t.Run("write_d1_d1_d2", func(t *testing.T) {
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		const gapCount = 4150
		poolNames := make([]string, 0, gapCount)
		for i := 0; i < gapCount; i++ {
			nm := fmt.Sprintf("gap-wr-%05d", i)
			mk := makeHTTPWindowMock(nm, "POST", "http://rates.internal/ledger", fmt.Sprintf("gap-%d", i), base.Add(time.Duration(i+1)*time.Millisecond))
			mk.Spec.HTTPReq.Header = map[string]string{"Host": "rates.internal", "Content-Type": "application/json"}
			mk.Spec.HTTPReq.Body = fmt.Sprintf(`{"day":"2025-01-01","seq":%d}`, i)
			mk.TestModeInfo.Lifetime = models.LifetimePerTest
			if err := disk.Add(mk); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, nm)
		}
		ownD1 := makeHTTPWindowMock("own-wd1", "POST", "http://rates.internal/ledger", "wrote-day-1", base.Add(10*time.Second))
		ownD1.Spec.HTTPReq.Header = map[string]string{"Host": "rates.internal", "Content-Type": "application/json"}
		ownD1.Spec.HTTPReq.Body = `{"day":"2026-12-27","amount":10}`
		ownD1.TestModeInfo.Lifetime = models.LifetimePerTest
		ownD2 := makeHTTPWindowMock("own-wd2", "POST", "http://rates.internal/ledger", "wrote-day-2", base.Add(11*time.Second))
		ownD2.Spec.HTTPReq.Header = map[string]string{"Host": "rates.internal", "Content-Type": "application/json"}
		ownD2.Spec.HTTPReq.Body = `{"day":"2026-12-26","amount":10}`
		ownD2.TestModeInfo.Lifetime = models.LifetimePerTest
		if err := disk.Add(ownD1); err != nil {
			t.Fatal(err)
		}
		if err := disk.Add(ownD2); err != nil {
			t.Fatal(err)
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
		mm.ServeExactWorker(poolNames)
		mm.ServeExactTest("test-ledger", []*models.Mock{ownD1, ownD2})

		hdrs := http.Header{"Host": {"rates.internal"}, "Content-Type": {"application/json"}}
		b1 := []byte(`{"day":"2026-12-27","amount":10}`)
		b2 := []byte(`{"day":"2026-12-26","amount":10}`)
		ok1, g1, _, _, e1 := httpparser.MatchForWindowTest(context.Background(), "POST", "http://rates.internal/ledger", hdrs, b1, mm, mm, nil, true, true)
		if e1 != nil || !ok1 || g1 == nil || g1.Spec.HTTPResp.Body != "wrote-day-1" {
			t.Fatalf("write 1 (d1): ok=%v got=%v err=%v, want wrote-day-1", ok1, g1, e1)
		}
		ok2, g2, _, _, e2 := httpparser.MatchForWindowTest(context.Background(), "POST", "http://rates.internal/ledger", hdrs, b1, mm, mm, nil, true, true)
		if e2 != nil {
			t.Fatalf("write 2 (repeat d1) err: %v", e2)
		}
		if ok2 {
			t.Fatalf("write 2 (repeat d1): unexpectedly matched %v (body=%v), want refusal without stealing d2", g2.Name, bodyOf(g2))
		}
		ok3, g3, _, _, e3 := httpparser.MatchForWindowTest(context.Background(), "POST", "http://rates.internal/ledger", hdrs, b2, mm, mm, nil, true, true)
		if e3 != nil || !ok3 || g3 == nil || g3.Spec.HTTPResp.Body != "wrote-day-2" {
			t.Fatalf("write 3 (d2): ok=%v got=%v (body=%v) err=%v, want wrote-day-2", ok3, g3, bodyOf(g3), e3)
		}
	})
}

func bodyOf(m *models.Mock) string {
	if m == nil || m.Spec.HTTPResp == nil {
		return ""
	}
	return m.Spec.HTTPResp.Body
}

// TestHTTPGiantOutsidePool_CursorSaturateUsesExactBodyKeyWithoutStreaming
// proves that stateful ConsumeCursorSaturate writes on a giant POST route
// (>4,096 mocks on POST /own) resolve through the exact-body window key (B\x00)
// with bounded disk loads (never streaming all 4,500 recordings from disk) and
// still advance cursor state 1 -> 2 -> 2 cleanly.
func TestHTTPGiantOutsidePool_CursorSaturateUsesExactBodyKeyWithoutStreaming(t *testing.T) {
	// Arm a URL redaction callback matching enterprise agent startup so this
	// test proves the exact-body fast path stays active under SetURLRedaction
	// for literal non-redacted ConsumeCursorSaturate recordings.
	httpparser.SetURLRedaction(func(_ httpparser.URLRedactionSite, _ string) (string, bool) {
		return "", false
	})
	t.Cleanup(func() { httpparser.SetURLRedaction(nil) })

	base := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)
	for _, mode := range []string{"", "1"} {
		t.Run("PROVEN="+mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)

			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(8 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			const totalN = 4500
			poolNames := make([]string, 0, totalN+2)
			for i := 0; i < totalN; i++ {
				nm := fmt.Sprintf("giant-cur-%05d", i)
				mk := makeHTTPWindowMock(nm, "POST", "http://own.internal/own", fmt.Sprintf("wrote-%d", i), base.Add(time.Duration(i+1)*time.Millisecond))
				mk.Spec.HTTPReq.Header = map[string]string{"Host": "own.internal", "Content-Type": "application/json"}
				mk.Spec.HTTPReq.Body = fmt.Sprintf(`{"id":%d}`, i)
				mk.TestModeInfo.Lifetime = models.LifetimePerTest
				mk.TestModeInfo.Consume = models.ConsumeCursorSaturate
				if err := disk.Add(mk); err != nil {
					t.Fatal(err)
				}
				poolNames = append(poolNames, nm)
			}
			// Two identical-body per-test cursor recordings on the giant POST /own route
			// (matching how the recorder writes stated per-test HTTP recordings).
			for j, resp := range []string{"wrote-seq-1", "wrote-seq-2"} {
				nm := fmt.Sprintf("giant-cur-seq-%d", j+1)
				mk := makeHTTPWindowMock(nm, "POST", "http://own.internal/own", resp, base.Add(time.Duration(totalN+10+j)*time.Millisecond))
				mk.Spec.HTTPReq.Header = map[string]string{"Host": "own.internal", "Content-Type": "application/json"}
				mk.Spec.HTTPReq.Body = `{"id":999999}`
				mk.TestModeInfo.Lifetime = models.LifetimePerTest
				mk.TestModeInfo.Consume = models.ConsumeCursorSaturate
				if err := disk.Add(mk); err != nil {
					t.Fatal(err)
				}
				poolNames = append(poolNames, nm)
			}
			// Two identical-body session cursor recordings on the giant POST /own route
			// (matching untagged/lax HTTP recordings whose cursor saturates 1 -> 2 -> 2).
			for j, resp := range []string{"sess-seq-1", "sess-seq-2"} {
				nm := fmt.Sprintf("giant-sess-seq-%d", j+1)
				mk := makeHTTPWindowMock(nm, "POST", "http://own.internal/own", resp, base.Add(time.Duration(totalN+20+j)*time.Millisecond))
				mk.Spec.HTTPReq.Header = map[string]string{"Host": "own.internal", "Content-Type": "application/json"}
				mk.Spec.HTTPReq.Body = `{"id":888888}`
				mk.TestModeInfo.Lifetime = models.LifetimeSession
				mk.TestModeInfo.LifetimeDerived = true
				mk.TestModeInfo.Consume = models.ConsumeCursorSaturate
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
			mm.ServeExactPool(models.PoolKeyNone, poolNames)

			hdrs := http.Header{"Host": {"own.internal"}, "Content-Type": {"application/json"}}
			loadsBefore := disk.DiskLoads()
			want := []struct {
				body string
				resp string
			}{
				{`{"id":3210}`, "wrote-3210"},
				{`{"id":1234}`, "wrote-1234"},
				{`{"id":999999}`, "wrote-seq-1"},
				{`{"id":999999}`, "wrote-seq-2"},
				{`{"id":888888}`, "sess-seq-1"},
				{`{"id":888888}`, "sess-seq-2"},
				{`{"id":888888}`, "sess-seq-2"},
			}
			for idx, w := range want {
				ok, got, _, _, mErr := httpparser.MatchForWindowTest(context.Background(), "POST", "http://own.internal/own", hdrs, []byte(w.body), mm, mm, nil, true, true)
				if mErr != nil || !ok || got == nil || bodyOf(got) != w.resp {
					t.Fatalf("call %d (%s): ok=%v got=%v body=%q err=%v, want %q", idx, w.body, ok, got, bodyOf(got), mErr, w.resp)
				}
			}
			if delta := disk.DiskLoads() - loadsBefore; delta > 16 {
				t.Fatalf("giant ConsumeCursorSaturate POST streamed cohort: diskLoads=%d, want <=16", delta)
			}
		})
	}
}

func TestHTTPGiantRoute_OwnDynamicBodyBeatsSameBodyPoolMock(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	base := time.Date(2026, 12, 27, 4, 20, 0, 0, time.UTC)

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	const gapCount = 4150
	poolNames := make([]string, 0, gapCount+1)
	for i := 0; i < gapCount; i++ {
		nm := fmt.Sprintf("gap-ord-%05d", i)
		mk := makeHTTPWindowMock(nm, "POST", "http://orders.internal/orders?reqId=old", fmt.Sprintf("gap-%d", i), base.Add(time.Duration(i+1)*time.Millisecond))
		mk.Spec.HTTPReq.Header = map[string]string{"Host": "orders.internal", "Content-Type": "application/json"}
		mk.Spec.HTTPReq.Body = fmt.Sprintf(`{"item":"other-%d","ts":"2026-12-27T01:00:00Z"}`, i)
		mk.TestModeInfo.Lifetime = models.LifetimePerTest
		if err := disk.Add(mk); err != nil {
			t.Fatal(err)
		}
		poolNames = append(poolNames, nm)
	}
	// Pool mock shares the exact live body, but has a different dynamic query param (?reqId=...).
	poolSameBody := makeHTTPWindowMock("pool-same-body", "POST", "http://orders.internal/orders?reqId=11111111-1111-4111-8111-111111111111", "wrong-from-pool", base.Add(9*time.Second))
	poolSameBody.Spec.HTTPReq.Header = map[string]string{"Host": "orders.internal", "Content-Type": "application/json"}
	poolSameBody.Spec.HTTPReq.Body = `{"item":"book","ts":"2026-12-27T04:20:05Z"}`
	poolSameBody.TestModeInfo.Lifetime = models.LifetimePerTest
	if err := disk.Add(poolSameBody); err != nil {
		t.Fatal(err)
	}
	poolNames = append(poolNames, "pool-same-body")

	// Open test's own recording matches the live query param literally, differing only in a dynamic body timestamp.
	own := makeHTTPWindowMock("own-order-1", "POST", "http://orders.internal/orders?reqId=22222222-2222-4222-8222-222222222222", "right-from-own", base.Add(10*time.Second))
	own.Spec.HTTPReq.Header = map[string]string{"Host": "orders.internal", "Content-Type": "application/json"}
	own.Spec.HTTPReq.Body = `{"item":"book","ts":"2026-12-27T04:19:59Z"}`
	own.TestModeInfo.Lifetime = models.LifetimePerTest
	if err := disk.Add(own); err != nil {
		t.Fatal(err)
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
	mm.ServeExactWorker(poolNames)
	mm.ServeExactTest("test-orders", []*models.Mock{own})

	hdrs := http.Header{"Host": {"orders.internal"}, "Content-Type": {"application/json"}}
	ok, got, _, _, mErr := httpparser.MatchForWindowTest(
		context.Background(), "POST", "http://orders.internal/orders?reqId=22222222-2222-4222-8222-222222222222",
		hdrs, []byte(`{"item":"book","ts":"2026-12-27T04:20:05Z"}`), mm, mm, nil, true, true,
	)
	if mErr != nil || !ok || got == nil {
		t.Fatalf("open test dynamic-body POST failed: ok=%v got=%v err=%v", ok, got, mErr)
	}
	if got.Name != "own-order-1" {
		t.Fatalf("got %s (%s), want own-order-1 (exact-body fast path must not dynamically match a pool mock ahead of own recording)", got.Name, bodyOf(got))
	}
}

func TestHTTPGiantOutsidePool_MaskedBodyCursorAdvancesPendingToReady(t *testing.T) {
	httpparser.SetURLRedaction(func(_ httpparser.URLRedactionSite, _ string) (string, bool) {
		return "", false
	})
	t.Cleanup(func() { httpparser.SetURLRedaction(nil) })

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			base := time.Date(2026, 12, 27, 5, 0, 0, 0, time.UTC)
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(8 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			const totalN = 4500
			poolNames := make([]string, 0, totalN+2)
			for i := 0; i < totalN; i++ {
				nm := fmt.Sprintf("giant-api-%05d", i)
				mk := makeHTTPWindowMock(nm, "POST", "http://api.internal/api", fmt.Sprintf("other-%d", i), base.Add(time.Duration(i+1)*time.Millisecond))
				mk.Spec.HTTPReq.Header = map[string]string{"Host": "api.internal", "Content-Type": "application/json"}
				mk.Spec.HTTPReq.Body = fmt.Sprintf(`{"api_key":"MASKED_OTHER_%d","op":"item-%d"}`, i, i)
				mk.TestModeInfo.Lifetime = models.LifetimeSession
				mk.TestModeInfo.LifetimeDerived = true
				mk.TestModeInfo.Consume = models.ConsumeCursorSaturate
				if err := disk.Add(mk); err != nil {
					t.Fatal(err)
				}
				poolNames = append(poolNames, nm)
			}
			for j, resp := range []string{"pending", "ready"} {
				nm := fmt.Sprintf("masked-status-%d", j+1)
				mk := makeHTTPWindowMock(nm, "POST", "http://api.internal/api", resp, base.Add(time.Duration(totalN+10+j)*time.Millisecond))
				mk.Spec.HTTPReq.Header = map[string]string{"Host": "api.internal", "Content-Type": "application/json"}
				mk.Spec.HTTPReq.Body = `{"api_key":"MASKED_SECRET_KEY","op":"status"}`
				mk.Noise = []string{"^MASKED_SECRET_KEY$"}
				mk.TestModeInfo.Lifetime = models.LifetimeSession
				mk.TestModeInfo.LifetimeDerived = true
				mk.TestModeInfo.Consume = models.ConsumeCursorSaturate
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
			mm.ServeExactPool(models.PoolKeyNone, poolNames)

			hdrs := http.Header{"Host": {"api.internal"}, "Content-Type": {"application/json"}}
			liveBody := []byte(`{"api_key":"real-secret-value","op":"status"}`)
			want := []string{"pending", "ready", "ready"}
			for idx, wantResp := range want {
				ok, got, _, _, mErr := httpparser.MatchForWindowTest(context.Background(), "POST", "http://api.internal/api", hdrs, liveBody, mm, mm, nil, true, true)
				if mErr != nil || !ok || got == nil || bodyOf(got) != wantResp {
					t.Fatalf("call %d: ok=%v got=%v body=%q err=%v, want %q", idx+1, ok, got, bodyOf(got), mErr, wantResp)
				}
			}
		})
	}
}

// TestHTTP_DiskStoreChangingPathName_EmbeddedUUIDAndDate verifies that when
// the path segment name itself carries an embedded UUID (/idx_<uuid>/_doc) or
// embedded calendar date (/audit_<YYYY-MM-DD>/_doc) in an off-heap disk-backed
// ExactPoolWindow, exact-key lookup falls back cleanly to the coarse window
// key without refusing in either default or explicit proven modes, while a
// mismatched prefix (/other_<uuid>/_doc) still refuses.
func TestHTTP_DiskStoreChangingPathName_EmbeddedUUIDAndDate(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	getHdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}
	putHdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Content-Type": {"application/json"}}

	const (
		uRec1   = "3f7c8a14-9b2e-4d51-a803-6c4e19b72f01"
		uRec2   = "8e4a2c91-5d3f-4b78-9e12-1a6c84f30d02"
		uPutRec = "c291f4e8-7a6b-4e13-8c54-9d2e7b310a03"
		uLive1  = "6b1e9d42-3c8a-4f67-b295-4e8a1c7d3b01"
		uLive2  = "a4d7c218-6f9e-4a35-8b71-2c5f9e4a1802"
		uPutLiv = "f72b5e94-1d4c-4c89-a638-7b1e3d9a5c03"
		uBadPre = "5c8e1a37-4b6d-4e92-9f14-8a2c6b4e7d99"
		uQRec   = "4a91d3c7-2b5e-4f82-9a14-7c3e6b8d2f11"
		uQLiv   = "9d2c5e81-6a4b-4c73-8f29-1e4a7b3d6c22"
		uMsRec  = "7b3e9a14-5c2d-4e68-a193-4d7f2c8b5e33"
		uMsLiv  = "2e6c8b49-1a7f-4d35-9c82-5b1e4a9d3f44"
		uUmRec  = "5d8a1f36-9e4c-4b27-8d61-3a9c5e2b7d55"
		uUmLiv  = "8c1f4e72-3b6a-4f95-b428-6d3e9a1c4b66"
		uUdRec  = "1f4b7d93-8c2e-4a61-9e35-7b2d4c8a6e77"
		uUdLiv  = "6a9d2c48-4f1b-4e83-a752-2c6b8d1e9f88"
		uDuRec  = "3e7c9b15-2d8a-4f46-8b19-5a4e2c7d9f10"
		uDuLiv  = "9b4e1a62-7c3d-4e85-a264-8f1c5b3e7d20"
	)
	recMs := fmt.Sprintf("%d", base.UnixMilli())
	liveMs := fmt.Sprintf("%d", base.Add(24*time.Hour).UnixMilli())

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

			mIdx1 := makeHTTPWindowMock("start-idx-1", "GET", "http://api.internal/idx_"+uRec1+"/_doc", `{"idx":"one"}`, base.Add(-5*time.Second))
			mIdx2 := makeHTTPWindowMock("start-idx-2", "GET", "http://api.internal/idx_"+uRec2+"/_doc", `{"idx":"two"}`, base.Add(-4*time.Second))
			mAudit := makeHTTPWindowMock("start-audit-1", "GET", "http://api.internal/audit_2026-12-26/_doc", `{"audit":"ok"}`, base.Add(-3*time.Second))
			mPut := makeHTTPWindowMock("gap-idx-put", "PUT", "http://api.internal/idx_"+uPutRec+"/_doc", `{"saved":"idx"}`, base.Add(2*time.Second))
			mPut.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			mPut.Spec.HTTPReq.Body = `{"status":"ok"}`
			mPut.TestModeInfo.Lifetime = models.LifetimePerTest
			mPut.TestModeInfo.LifetimeDerived = true
			mPut.TestModeInfo.Consume = models.ConsumeCursorSaturate

			mQuota := makeHTTPWindowMock("start-quota-uuid-date", "POST", "http://api.internal/incr/quota:"+uQRec+":2026-12-26", `{"ok":true}`, base.Add(-2*time.Second))
			mQuota.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			mQuota.Spec.HTTPReq.Body = `{}`
			mMsJpg := makeHTTPWindowMock("start-ms-uuid-jpg", "PUT", "http://api.internal/bucket/"+recMs+"-"+uMsRec+".jpg", `{"ok":true}`, base.Add(-1*time.Second))
			mMsJpg.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			mMsJpg.Spec.HTTPReq.Body = `{"upload":1}`
			mUuidMs := makeHTTPWindowMock("gap-uuid-ms", "PUT", "http://api.internal/items/"+uUmRec+"-"+recMs, `{"ok":true}`, base.Add(3*time.Second))
			mUuidMs.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			mUuidMs.Spec.HTTPReq.Body = `{"upload":2}`
			mUuidMs.TestModeInfo.Lifetime = models.LifetimePerTest
			mUuidMs.TestModeInfo.LifetimeDerived = true
			mUuidMs.TestModeInfo.Consume = models.ConsumeCursorSaturate
			mUuidDate := makeHTTPWindowMock("gap-uuid-date", "PUT", "http://api.internal/logs/"+uUdRec+"_2026-12-26", `{"ok":true}`, base.Add(4*time.Second))
			mUuidDate.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			mUuidDate.Spec.HTTPReq.Body = `{"upload":3}`
			mUuidDate.TestModeInfo.Lifetime = models.LifetimePerTest
			mUuidDate.TestModeInfo.LifetimeDerived = true
			mUuidDate.TestModeInfo.Consume = models.ConsumeCursorSaturate
			mDateUuid := makeHTTPWindowMock("gap-date-uuid-json", "PUT", "http://api.internal/exports/2026-12-26-"+uDuRec+".json", `{"saved":"export"}`, base.Add(5*time.Second))
			mDateUuid.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			mDateUuid.Spec.HTTPReq.Body = `{"upload":4}`
			mDateUuid.TestModeInfo.Lifetime = models.LifetimePerTest
			mDateUuid.TestModeInfo.LifetimeDerived = true
			mDateUuid.TestModeInfo.Consume = models.ConsumeCursorSaturate
			mAvatarStart := makeHTTPWindowMock("start-avatar-ms-rand", "PUT", "http://api.internal/bucket/avatar-"+recMs+"-482910233.png", `{"ok":true}`, base.Add(-1500*time.Millisecond))
			mAvatarStart.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			mAvatarStart.Spec.HTTPReq.Body = `{"avatar":1}`
			mBase36Start := makeHTTPWindowMock("start-ms-base36", "PUT", "http://api.internal/bucket/"+recMs+"-k9x2p4.jpg", `{"ok":true}`, base.Add(-1200*time.Millisecond))
			mBase36Start.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			mBase36Start.Spec.HTTPReq.Body = `{"b36":1}`
			mAvatarGap := makeHTTPWindowMock("gap-avatar-ms-rand", "PUT", "http://api.internal/gap-bucket/avatar-"+recMs+"-482910233.png", `{"ok":true}`, base.Add(6*time.Second))
			mAvatarGap.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			mAvatarGap.Spec.HTTPReq.Body = `{"avatar":2}`
			mAvatarGap.TestModeInfo.Lifetime = models.LifetimePerTest
			mAvatarGap.TestModeInfo.LifetimeDerived = true
			mAvatarGap.TestModeInfo.Consume = models.ConsumeCursorSaturate
			mBase36Gap := makeHTTPWindowMock("gap-ms-base36", "PUT", "http://api.internal/gap-bucket/"+recMs+"-k9x2p4.jpg", `{"ok":true}`, base.Add(7*time.Second))
			mBase36Gap.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			mBase36Gap.Spec.HTTPReq.Body = `{"b36":2}`
			mBase36Gap.TestModeInfo.Lifetime = models.LifetimePerTest
			mBase36Gap.TestModeInfo.LifetimeDerived = true
			mBase36Gap.TestModeInfo.Consume = models.ConsumeCursorSaturate
			mReceiptStart := makeHTTPWindowMock("start-s3-receipt", "PUT", "http://api.internal/order-receipts/receipts/amit_"+recMs+"_47ona3/"+uMsRec+".txt", `{"ok":true}`, base.Add(-1100*time.Millisecond))
			mReceiptStart.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			mReceiptStart.Spec.HTTPReq.Body = `{"receipt":1}`

			allMocks := []*models.Mock{mIdx1, mIdx2, mAudit, mPut, mQuota, mMsJpg, mUuidMs, mUuidDate, mDateUuid, mAvatarStart, mBase36Start, mAvatarGap, mBase36Gap, mReceiptStart}
			poolNames := make([]string, 0, len(allMocks))
			for _, mk := range allMocks {
				poolNames = append(poolNames, mk.Name)
				if err := disk.Add(mk); err != nil {
					t.Fatal(err)
				}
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
			mm.SetExactMatching(true)
			mm.SeedStartupCutoff(base)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(24 * time.Hour), true })
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedAll(disk.RangeAll)
			mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, poolNames)

			ctx := context.Background()
			// 1. Two startup reads with embedded UUIDs in the path segment name.
			for i, liveU := range []string{uLive1, uLive2} {
				ok, got, phase, _, mErr := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/idx_"+liveU+"/_doc", getHdrs, nil, mm, mm, nil, true, true)
				if mErr != nil || !ok || got == nil {
					t.Errorf("startup GET /idx_<uuid>/_doc call %d: want matched, got ok=%v got=%v phase=%q err=%v", i+1, ok, got, phase, mErr)
				}
			}
			// 2. Startup read with embedded calendar date in the path segment name (replayed +1 day).
			okA, gotA, phaseA, _, errA := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/audit_2026-12-27/_doc", getHdrs, nil, mm, mm, nil, true, true)
			if errA != nil || !okA || gotA == nil || gotA.Name != "start-audit-1" {
				t.Errorf("startup GET /audit_2026-12-27/_doc: want start-audit-1, got ok=%v got=%v phase=%q err=%v", okA, gotA, phaseA, errA)
			}
			// 3. Mismatched prefix (/other_<uuid>/_doc) must stay refused.
			okBad, gotBad, _, _, errBad := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/other_"+uBadPre+"/_doc", getHdrs, nil, mm, mm, nil, true, true)
			if errBad != nil || okBad || gotBad != nil {
				t.Errorf("startup GET /other_<uuid>/_doc: want refuse, got ok=%v got=%v err=%v", okBad, gotBad, errBad)
			}
			// 4. Composite segments combining UUID + date or UUID + epoch ms on disk at startup.
			okQ, gotQ, phaseQ, _, errQ := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/incr/quota:"+uQLiv+":2026-12-27", putHdrs, []byte(`{}`), mm, mm, nil, true, true)
			if errQ != nil || !okQ || gotQ == nil || gotQ.Name != "start-quota-uuid-date" {
				t.Errorf("startup POST /incr/quota:<uuid>:2026-12-27: want start-quota-uuid-date, got ok=%v got=%v phase=%q err=%v", okQ, gotQ, phaseQ, errQ)
			}
			okMs, gotMs, phaseMs, _, errMs := httpparser.MatchForWindowTest(ctx, "PUT", "http://api.internal/bucket/"+liveMs+"-"+uMsLiv+".jpg", putHdrs, []byte(`{"upload":1}`), mm, mm, nil, true, true)
			if errMs != nil || !okMs || gotMs == nil || gotMs.Name != "start-ms-uuid-jpg" {
				t.Errorf("startup PUT /bucket/<ms>-<uuid>.jpg: want start-ms-uuid-jpg, got ok=%v got=%v phase=%q err=%v", okMs, gotMs, phaseMs, errMs)
			}
			// 4b. Epoch + short random suffix names on disk at startup (must share coarse token key).
			okAvS, gotAvS, phaseAvS, _, errAvS := httpparser.MatchForWindowTest(ctx, "PUT", "http://api.internal/bucket/avatar-"+liveMs+"-719203344.png", putHdrs, []byte(`{"avatar":1}`), mm, mm, nil, true, true)
			if errAvS != nil || !okAvS || gotAvS == nil || gotAvS.Name != "start-avatar-ms-rand" {
				t.Errorf("startup PUT /bucket/avatar-<ms>-<rand9>.png: want start-avatar-ms-rand, got ok=%v got=%v phase=%q err=%v", okAvS, gotAvS, phaseAvS, errAvS)
			}
			okB36S, gotB36S, phaseB36S, _, errB36S := httpparser.MatchForWindowTest(ctx, "PUT", "http://api.internal/bucket/"+liveMs+"-m3z8q1.jpg", putHdrs, []byte(`{"b36":1}`), mm, mm, nil, true, true)
			if errB36S != nil || !okB36S || gotB36S == nil || gotB36S.Name != "start-ms-base36" {
				t.Errorf("startup PUT /bucket/<ms>-<base36>.jpg: want start-ms-base36, got ok=%v got=%v phase=%q err=%v", okB36S, gotB36S, phaseB36S, errB36S)
			}
			// Different prefix before epoch (amit_ vs zara_) must stay refused;
			// identical prefix with epoch + random suffix matches start-s3-receipt.
			okRecDiff, gotRecDiff, _, _, errRecDiff := httpparser.MatchForWindowTest(ctx, "PUT", "http://api.internal/order-receipts/receipts/zara_"+liveMs+"_q9zzz1/"+uMsLiv+".txt", putHdrs, []byte(`{"receipt":1}`), mm, mm, nil, true, true)
			if errRecDiff != nil || okRecDiff || gotRecDiff != nil {
				t.Errorf("startup PUT /order-receipts/receipts/zara_<ms>_<rand>/<uuid>.txt: want refuse (prefix amit_ != zara_), got ok=%v got=%v err=%v", okRecDiff, gotRecDiff, errRecDiff)
			}
			okRecS, gotRecS, phaseRecS, _, errRecS := httpparser.MatchForWindowTest(ctx, "PUT", "http://api.internal/order-receipts/receipts/amit_"+liveMs+"_q9zzz1/"+uMsLiv+".txt", putHdrs, []byte(`{"receipt":1}`), mm, mm, nil, true, true)
			if errRecS != nil || !okRecS || gotRecS == nil || gotRecS.Name != "start-s3-receipt" {
				t.Errorf("startup PUT /order-receipts/receipts/amit_<ms>_<rand>/<uuid>.txt: want start-s3-receipt, got ok=%v got=%v phase=%q err=%v", okRecS, gotRecS, phaseRecS, errRecS)
			}
			// 5. Post-test gap PUTs with embedded UUID alone, UUID+epoch ms, and UUID+date on disk.
			mm.ServeExactTest("tc-embedded-1", nil)
			mm.ServeExactPool("gap-embedded-1", poolNames)
			okP, gotP, phaseP, _, errP := httpparser.MatchForWindowTest(ctx, "PUT", "http://api.internal/idx_"+uPutLiv+"/_doc", putHdrs, []byte(`{"status":"ok"}`), mm, mm, nil, true, true)
			if errP != nil || !okP || gotP == nil || gotP.Name != "gap-idx-put" {
				t.Errorf("gap PUT /idx_<uuid>/_doc: want gap-idx-put, got ok=%v got=%v phase=%q err=%v", okP, gotP, phaseP, errP)
			}
			okUM, gotUM, phaseUM, _, errUM := httpparser.MatchForWindowTest(ctx, "PUT", "http://api.internal/items/"+uUmLiv+"-"+liveMs, putHdrs, []byte(`{"upload":2}`), mm, mm, nil, true, true)
			if errUM != nil || !okUM || gotUM == nil || gotUM.Name != "gap-uuid-ms" {
				t.Errorf("gap PUT /items/<uuid>-<ms>: want gap-uuid-ms, got ok=%v got=%v phase=%q err=%v", okUM, gotUM, phaseUM, errUM)
			}
			okUD, gotUD, phaseUD, _, errUD := httpparser.MatchForWindowTest(ctx, "PUT", "http://api.internal/logs/"+uUdLiv+"_2026-12-27", putHdrs, []byte(`{"upload":3}`), mm, mm, nil, true, true)
			if errUD != nil || !okUD || gotUD == nil || gotUD.Name != "gap-uuid-date" {
				t.Errorf("gap PUT /logs/<uuid>_2026-12-27: want gap-uuid-date, got ok=%v got=%v phase=%q err=%v", okUD, gotUD, phaseUD, errUD)
			}
			okDU, gotDU, phaseDU, _, errDU := httpparser.MatchForWindowTest(ctx, "PUT", "http://api.internal/exports/2026-12-27-"+uDuLiv+".json", putHdrs, []byte(`{"upload":4}`), mm, mm, nil, true, true)
			if errDU != nil || !okDU || gotDU == nil || gotDU.Name != "gap-date-uuid-json" {
				t.Errorf("gap PUT /exports/2026-12-27-<uuid>.json: want gap-date-uuid-json, got ok=%v got=%v phase=%q err=%v", okDU, gotDU, phaseDU, errDU)
			}
			// 5b. Post-test gap PUTs with epoch + short random suffix on disk.
			okAvG, gotAvG, phaseAvG, _, errAvG := httpparser.MatchForWindowTest(ctx, "PUT", "http://api.internal/gap-bucket/avatar-"+liveMs+"-719203344.png", putHdrs, []byte(`{"avatar":2}`), mm, mm, nil, true, true)
			if errAvG != nil || !okAvG || gotAvG == nil || gotAvG.Name != "gap-avatar-ms-rand" {
				t.Errorf("gap PUT /gap-bucket/avatar-<ms>-<rand9>.png: want gap-avatar-ms-rand, got ok=%v got=%v phase=%q err=%v", okAvG, gotAvG, phaseAvG, errAvG)
			}
			okB36G, gotB36G, phaseB36G, _, errB36G := httpparser.MatchForWindowTest(ctx, "PUT", "http://api.internal/gap-bucket/"+liveMs+"-m3z8q1.jpg", putHdrs, []byte(`{"b36":2}`), mm, mm, nil, true, true)
			if errB36G != nil || !okB36G || gotB36G == nil || gotB36G.Name != "gap-ms-base36" {
				t.Errorf("gap PUT /gap-bucket/<ms>-<base36>.jpg: want gap-ms-base36, got ok=%v got=%v phase=%q err=%v", okB36G, gotB36G, phaseB36G, errB36G)
			}
		})
	}
}
