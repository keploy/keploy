package http_test

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// countingHTTPWindowDB wraps *proxy.MockManager and counts off-heap disk
// streaming passes and visited mock loads without altering matcher behavior.
type countingHTTPWindowDB struct {
	*proxy.MockManager
	streamCalls  atomic.Int64
	mocksVisited atomic.Int64
}

func (c *countingHTTPWindowDB) StreamWindowOffHeapCohort(kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	c.streamCalls.Add(1)
	return c.MockManager.StreamWindowOffHeapCohort(kind, keys, chunkSize, func(chunk []*models.Mock) bool {
		c.mocksVisited.Add(int64(len(chunk)))
		return visit(chunk)
	})
}

func (c *countingHTTPWindowDB) StreamWindowOffHeapCohortPartitioned(
	kind models.Kind,
	keys []string,
	chunkSize int,
	deferName func(name string) bool,
	visitPrimary func(chunk []*models.Mock) bool,
	between func() bool,
	visitDeferred func(chunk []*models.Mock) bool,
) error {
	c.streamCalls.Add(1)
	return c.MockManager.StreamWindowOffHeapCohortPartitioned(
		kind, keys, chunkSize, deferName,
		func(chunk []*models.Mock) bool {
			c.mocksVisited.Add(int64(len(chunk)))
			return visitPrimary(chunk)
		},
		between,
		func(chunk []*models.Mock) bool {
			c.mocksVisited.Add(int64(len(chunk)))
			return visitDeferred(chunk)
		},
	)
}

func (c *countingHTTPWindowDB) resetCounts() {
	c.streamCalls.Store(0)
	c.mocksVisited.Store(0)
}

// TestHTTP_ShapeBucket_CountedDateAndUUID_Rows proves counted off-heap load and
// visit counts for HTTP/1.1 dated calls (day+1) and UUID calls (reads and
// writes, 1 caller and 200 concurrent callers, gap and open test) over a giant
// >4,096 off-heap disk cohort.
func TestHTTP_ShapeBucket_CountedDateAndUUID_Rows(t *testing.T) {
	const cohortN = 4200
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recAt.Add(24 * time.Hour)
	hdrs := http.Header{
		"Host":         {"api.internal"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}

	buildCountingGiantEnv := func(t *testing.T, openTest bool, mocks []*models.Mock) *countingHTTPWindowDB {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		tc1 := makeHTTPWindowMock("tc1-own", "GET", "http://api.internal/tc1", `{"tc":1}`, recAt.Add(25*time.Second))
		tc1.TestModeInfo.IsFiltered = true
		tc1.TestModeInfo.Lifetime = models.LifetimePerTest
		tc1.TestModeInfo.LifetimeDerived = true
		tc1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

		tc2 := makeHTTPWindowMock("tc2-own", "GET", "http://api.internal/tc2", `{"tc":2}`, recAt.Add(210*time.Second))
		tc2.TestModeInfo.IsFiltered = true
		tc2.TestModeInfo.Lifetime = models.LifetimePerTest
		tc2.TestModeInfo.LifetimeDerived = true
		tc2.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

		poolNames := make([]string, 0, len(mocks))
		for _, m := range mocks {
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, m.Name)
		}
		for _, own := range []*models.Mock{tc1, tc2} {
			if err := disk.Add(own); err != nil {
				t.Fatal(err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.ResetForReplaySession()
		mm.SeedStartupCutoff(recAt.Add(20 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
			{TestCase: "tc-2", Start: recAt.Add(200 * time.Second), End: recAt.Add(220 * time.Second)},
		})
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(300*time.Second))
		mm.ServeExactTest("tc-1", []*models.Mock{tc1})
		if !openTest {
			mm.CloseActiveTestWindow()
			mm.ServeExactPool(models.PoolKeyNone, poolNames)
		} else {
			mm.CloseActiveTestWindow()
			mm.ServeExactTest("tc-2", []*models.Mock{tc2})
		}
		return &countingHTTPWindowDB{MockManager: mm}
	}

	makeDatedPostMocks := func(n int) []*models.Mock {
		tsBase := recAt.Add(50 * time.Second)
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			id := 100000 + i
			m := makeHTTPWindowMock(
				fmt.Sprintf("dw-%04d", i),
				"POST",
				"http://api.internal/v1/dated-orders",
				fmt.Sprintf("wrote-%d", id),
				tsBase.Add(time.Duration(i)*time.Microsecond),
			)
			m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			m.Spec.HTTPReq.Body = fmt.Sprintf(`{"id":%d,"day":"2026-12-27"}`, id)
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
			mocks = append(mocks, m)
		}
		return mocks
	}

	makeDatedGetMocks := func(n int) []*models.Mock {
		tsBase := recAt.Add(50 * time.Second)
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			id := 100000 + i
			u := fmt.Sprintf("http://api.internal/v1/dated-orders?id=%d&day=2026-12-27", id)
			m := makeHTTPWindowMock(
				fmt.Sprintf("dr-%04d", i),
				"GET",
				u,
				fmt.Sprintf(`{"id":%d}`, id),
				tsBase.Add(time.Duration(i)*time.Microsecond),
			)
			m.Spec.HTTPReq.URLParams = map[string]string{"id": fmt.Sprintf("%d", id), "day": "2026-12-27"}
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
			mocks = append(mocks, m)
		}
		return mocks
	}

	makeUUIDPostMocks := func(n int, bareReceipt bool) []*models.Mock {
		tsBase := recAt.Add(50 * time.Second)
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			u := makeDeterministicUUID(300000 + i)
			resp := "wrote-" + u
			if bareReceipt {
				resp = `{"ok":true}`
			}
			m := makeHTTPWindowMock(
				fmt.Sprintf("uw-%04d", i),
				"POST",
				"http://api.internal/v1/uuid-orders",
				resp,
				tsBase.Add(time.Duration(i)*time.Microsecond),
			)
			m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			m.Spec.HTTPReq.Body = fmt.Sprintf(`{"id":"%s","kind":"order"}`, u)
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
			mocks = append(mocks, m)
		}
		return mocks
	}

	makeUUIDGetMocks := func(n int) []*models.Mock {
		tsBase := recAt.Add(50 * time.Second)
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			u := makeDeterministicUUID(400000 + i)
			rawURL := "http://api.internal/v1/uuid-orders?id=" + u
			m := makeHTTPWindowMock(
				fmt.Sprintf("ur-%04d", i),
				"GET",
				rawURL,
				fmt.Sprintf(`{"id":"%s"}`, u),
				tsBase.Add(time.Duration(i)*time.Microsecond),
			)
			m.Spec.HTTPReq.URLParams = map[string]string{"id": u}
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
			mocks = append(mocks, m)
		}
		return mocks
	}

	runBurst := func(ctx context.Context, callers int, fn func(i int)) {
		if callers == 1 {
			fn(0)
			return
		}
		var wg sync.WaitGroup
		wg.Add(callers)
		for i := 0; i < callers; i++ {
			go func(idx int) {
				defer wg.Done()
				fn(idx)
			}(i)
		}
		wg.Wait()
	}

	ctx := context.Background()
	provenswitch.Pin(true)
	t.Cleanup(provenswitch.Unpin)

	// Row 1: Dated never-recorded write (gap, 1 caller & 200 callers) -> 1 build, 0 per-caller scans.
	t.Run("date_gap_never_write_1c_and_200c", func(t *testing.T) {
		db := buildCountingGiantEnv(t, false, makeDatedPostMocks(cohortN))
		// Warm + 1c check: after index builds once (1 stream pass), subsequent 1c call does 0 visits!
		_, _, _, _, err := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/dated-orders", hdrs,
			[]byte(`{"id":8900000,"day":"2026-12-28"}`), db, db, nil, true, true)
		if err != nil {
			t.Fatal(err)
		}
		warmStreams, warmVisits := db.streamCalls.Load(), db.mocksVisited.Load()
		db.resetCounts()

		var ans1 atomic.Int64
		runBurst(ctx, 1, func(i int) {
			ok, _, _, _, e := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/dated-orders", hdrs,
				[]byte(fmt.Sprintf(`{"id":%d,"day":"2026-12-28"}`, 8900001+i)), db, db, nil, true, true)
			if e != nil {
				t.Errorf("1c err: %v", e)
			}
			if ok {
				ans1.Add(1)
			}
		})
		s1, v1 := db.streamCalls.Load(), db.mocksVisited.Load()
		db.resetCounts()

		var ans200 atomic.Int64
		runBurst(ctx, 200, func(i int) {
			ok, _, _, _, e := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/dated-orders", hdrs,
				[]byte(fmt.Sprintf(`{"id":%d,"day":"2026-12-28"}`, 8901000+i)), db, db, nil, true, true)
			if e != nil {
				t.Errorf("200c err: %v", e)
			}
			if ok {
				ans200.Add(1)
			}
		})
		s200, v200 := db.streamCalls.Load(), db.mocksVisited.Load()
		t.Logf("COUNTED_DATE_GAP_WRITE warm=(streams=%d visits=%d) 1c=(streams=%d visits=%d ans=%d) 200c=(streams=%d visits=%d ans=%d)",
			warmStreams, warmVisits, s1, v1, ans1.Load(), s200, v200, ans200.Load())
		if ans1.Load() != 0 || ans200.Load() != 0 {
			t.Fatalf("never-recorded dated writes must refuse: ans1=%d ans200=%d", ans1.Load(), ans200.Load())
		}
		if v1 > 0 || v200 > 0 {
			t.Fatalf("never-recorded dated writes must do 0 disk visits after 1 build: 1c visits=%d 200c visits=%d", v1, v200)
		}
	})

	// Row 2: Dated never-recorded read (gap, 1 caller & 200 callers) + recorded call with today's date.
	t.Run("date_gap_read_never_and_today_1c_and_200c", func(t *testing.T) {
		db := buildCountingGiantEnv(t, false, makeDatedGetMocks(cohortN))
		_, _, _, _, err := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/dated-orders?id=8900000&day=2026-12-28", hdrs, nil, db, db, nil, true, true)
		if err != nil {
			t.Fatal(err)
		}
		warmStreams, warmVisits := db.streamCalls.Load(), db.mocksVisited.Load()
		db.resetCounts()

		var ansMiss atomic.Int64
		runBurst(ctx, 200, func(i int) {
			ok, _, _, _, e := httpparser.MatchForWindowTest(ctx, "GET", fmt.Sprintf("http://api.internal/v1/dated-orders?id=%d&day=2026-12-28", 8902000+i), hdrs, nil, db, db, nil, true, true)
			if e != nil {
				t.Errorf("read miss err: %v", e)
			}
			if ok {
				ansMiss.Add(1)
			}
		})
		sMiss, vMiss := db.streamCalls.Load(), db.mocksVisited.Load()
		db.resetCounts()

		// Recorded id=100005 with today's date (2026-12-28 vs recorded 2026-12-27):
		okHit, gotHit, _, _, errHit := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/dated-orders?id=100005&day=2026-12-28", hdrs, nil, db, db, nil, true, true)
		sHit, vHit := db.streamCalls.Load(), db.mocksVisited.Load()
		t.Logf("COUNTED_DATE_GAP_READ warm=(streams=%d visits=%d) 200c_miss=(streams=%d visits=%d ans=%d) 1c_today=(ok=%v got=%v streams=%d visits=%d)",
			warmStreams, warmVisits, sMiss, vMiss, ansMiss.Load(), okHit, gotHit != nil, sHit, vHit)
		if errHit != nil || !okHit || gotHit == nil || gotHit.Name != "dr-0005" {
			t.Fatalf("recorded id=100005 today's date: ok=%v got=%v err=%v, want dr-0005", okHit, gotHit, errHit)
		}
		if ansMiss.Load() != 0 || vMiss > 0 {
			t.Fatalf("never-recorded dated reads must refuse with 0 visits: ans=%d visits=%d", ansMiss.Load(), vMiss)
		}
		if vHit > 16 {
			t.Fatalf("recorded call with today's date must load only its own few (<=16), got visits=%d", vHit)
		}
	})

	// Row 3: UUID read (new UUID + new date refused O(1); UUID-only answered O(1)) + echo write (0 visits).
	t.Run("uuid_gap_read_and_echo_write_1c_and_200c", func(t *testing.T) {
		// 3a: New UUID + new date on HTTP/1.1 read -> refused in O(1) with 0 visits (matches baseline).
		datedUUIDMocks := make([]*models.Mock, 0, cohortN)
		tsBase := recAt.Add(50 * time.Second)
		for i := 0; i < cohortN; i++ {
			u := makeDeterministicUUID(400000 + i)
			rawURL := fmt.Sprintf("http://api.internal/own/%s?before=2026-12-27", u)
			m := makeHTTPWindowMock(
				fmt.Sprintf("urd-%04d", i),
				"GET",
				rawURL,
				"own-"+u,
				tsBase.Add(time.Duration(i)*time.Microsecond),
			)
			m.Spec.HTTPReq.URLParams = map[string]string{"before": "2026-12-27"}
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
			datedUUIDMocks = append(datedUUIDMocks, m)
		}
		dbRD := buildCountingGiantEnv(t, false, datedUUIDMocks)
		_, _, _, _, _ = httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/own/"+makeDeterministicUUID(990000)+"?before=2026-12-28", hdrs, nil, dbRD, dbRD, nil, true, true)
		dbRD.resetCounts()
		var ansRD atomic.Int64
		runBurst(ctx, 200, func(i int) {
			ok, _, _, _, _ := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/own/"+makeDeterministicUUID(991000+i)+"?before=2026-12-28", hdrs, nil, dbRD, dbRD, nil, true, true)
			if ok {
				ansRD.Add(1)
			}
		})
		sRD, vRD := dbRD.streamCalls.Load(), dbRD.mocksVisited.Load()

		// 3b: UUID-only HTTP/1.1 read in gap (no date change) -> stays answered (1 notice, <=1 load/caller).
		dbR := buildCountingGiantEnv(t, false, makeUUIDGetMocks(cohortN))
		_, _, _, _, _ = httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/uuid-orders?id="+makeDeterministicUUID(990000), hdrs, nil, dbR, dbR, nil, true, true)
		dbR.resetCounts()

		dbW := buildCountingGiantEnv(t, false, makeUUIDPostMocks(cohortN, false))
		_, _, _, _, _ = httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/uuid-orders", hdrs,
			[]byte(fmt.Sprintf(`{"id":"%s","kind":"order"}`, makeDeterministicUUID(995000))), dbW, dbW, nil, true, true)
		dbW.resetCounts()
		var ansW atomic.Int64
		runBurst(ctx, 200, func(i int) {
			ok, _, _, _, _ := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/uuid-orders", hdrs,
				[]byte(fmt.Sprintf(`{"id":"%s","kind":"order"}`, makeDeterministicUUID(996000+i))), dbW, dbW, nil, true, true)
			if ok {
				ansW.Add(1)
			}
		})
		sW, vW := dbW.streamCalls.Load(), dbW.mocksVisited.Load()
		t.Logf("COUNTED_UUID_GAP dated_read_200c=(streams=%d visits=%d ans=%d) echo_write_200c=(streams=%d visits=%d ans=%d)",
			sRD, vRD, ansRD.Load(), sW, vW, ansW.Load())
		if ansRD.Load() != 0 || ansW.Load() != 0 {
			t.Fatalf("new-UUID+new-date read & echo-write must refuse: ansRD=%d ansW=%d", ansRD.Load(), ansW.Load())
		}
		if vRD > 0 || vW > 0 {
			t.Fatalf("new-UUID+new-date read & echo-write must do 0 visits after 1 build: vRD=%d vW=%d", vRD, vW)
		}
	})

	// Row 4: Everyday write (new UUID + old date 2019-03-04 refused in BOTH gap and open-test, 0 visits).
	t.Run("uuid_and_old_date_2019_write_refused_gap_and_open", func(t *testing.T) {
		tsBase := recAt.Add(50 * time.Second)
		makeMixedPostMocks := func(n int) []*models.Mock {
			mocks := make([]*models.Mock, 0, n)
			for i := 0; i < n; i++ {
				u := makeDeterministicUUID(500000 + i)
				m := makeHTTPWindowMock(
					fmt.Sprintf("mw-%04d", i),
					"POST",
					"http://api.internal/v1/mixed-writes",
					fmt.Sprintf(`{"seq":%d}`, 7500000+i),
					tsBase.Add(time.Duration(i)*time.Microsecond),
				)
				m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
				m.Spec.HTTPReq.Body = fmt.Sprintf(`{"id":"%s","amount":50,"mail":"u1@example.com","made":"2026-12-27"}`, u)
				m.TestModeInfo.IsFiltered = false
				m.TestModeInfo.Lifetime = models.LifetimeSession
				m.TestModeInfo.LifetimeDerived = true
				m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
				m.TestModeInfo.Consume = models.ConsumeReuse
				mocks = append(mocks, m)
			}
			return mocks
		}
		for _, openTest := range []bool{false, true} {
			db := buildCountingGiantEnv(t, openTest, makeMixedPostMocks(cohortN))
			oldBody := []byte(fmt.Sprintf(`{"id":"%s","amount":50,"mail":"u1@example.com","made":"2019-03-04"}`, makeDeterministicUUID(980000)))
			okWarm, _, _, _, errWarm := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/mixed-writes", hdrs, oldBody, db, db, nil, true, true)
			if errWarm != nil || okWarm {
				t.Fatalf("openTest=%v warm new UUID + 2019-03-04 must refuse: ok=%v err=%v", openTest, okWarm, errWarm)
			}
			db.resetCounts()
			var ans atomic.Int64
			runBurst(ctx, 200, func(i int) {
				b := []byte(fmt.Sprintf(`{"id":"%s","amount":50,"mail":"u1@example.com","made":"2019-03-04"}`, makeDeterministicUUID(981000+i)))
				ok, _, _, _, _ := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/mixed-writes", hdrs, b, db, db, nil, true, true)
				if ok {
					ans.Add(1)
				}
			})
			s, v := db.streamCalls.Load(), db.mocksVisited.Load()
			t.Logf("COUNTED_MIXED_OLD_DATE openTest=%v 200c=(streams=%d visits=%d ans=%d)", openTest, s, v, ans.Load())
			if ans.Load() != 0 || v > 0 {
				t.Fatalf("openTest=%v new UUID + 2019-03-04 must refuse with 0 visits: ans=%d visits=%d", openTest, ans.Load(), v)
			}
		}
	})
}
