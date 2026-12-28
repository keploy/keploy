package http_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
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

type countingPostFindDB struct {
	*proxy.MockManager
	streamCalls atomic.Int64
	streamMocks atomic.Int64
}

func (c *countingPostFindDB) StreamWindowOffHeapCohort(kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	c.streamCalls.Add(1)
	return c.MockManager.StreamWindowOffHeapCohort(kind, keys, chunkSize, func(chunk []*models.Mock) bool {
		c.streamMocks.Add(int64(len(chunk)))
		return visit(chunk)
	})
}

func (c *countingPostFindDB) StreamWindowOffHeapCohortPartitioned(
	kind models.Kind,
	keys []string,
	chunkSize int,
	deferName func(name string) bool,
	visitPrimary func(chunk []*models.Mock) bool,
	between func() bool,
	visitDeferred func(chunk []*models.Mock) bool,
) error {
	c.streamCalls.Add(1)
	return c.MockManager.StreamWindowOffHeapCohortPartitioned(kind, keys, chunkSize, deferName,
		func(chunk []*models.Mock) bool {
			c.streamMocks.Add(int64(len(chunk)))
			return visitPrimary(chunk)
		},
		between,
		func(chunk []*models.Mock) bool {
			c.streamMocks.Add(int64(len(chunk)))
			return visitDeferred(chunk)
		},
	)
}

func TestHTTP_PostFindBodyUUID_OpenTest_200Callers_RefusedFastZeroWalk(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	makePostFind := func(name, uid, day, resp string, ts time.Time, perTest bool) *models.Mock {
		m := makeHTTPWindowMock(name, "POST", "http://127.0.0.1:8097/own/find", resp, ts)
		m.Spec.HTTPReq.Header = map[string]string{
			"Host":         "127.0.0.1:8097",
			"Content-Type": "application/json",
		}
		m.Spec.HTTPReq.Body = fmt.Sprintf(`{"id":%q,"before":%q}`, uid, day)
		m.Spec.HTTPResp.Header = map[string]string{
			"Content-Type":   "application/json",
			"Content-Length": fmt.Sprintf("%d", len(resp)),
		}
		if perTest {
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
		} else {
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeReuse
		}
		return m
	}

	tc1 := makeHTTPWindowMock("tc1-seed", "GET", "http://127.0.0.1:8097/tc1", `{"tc":1}`, base.Add(25*time.Second))
	tc1.TestModeInfo.IsFiltered = true
	tc1.TestModeInfo.Lifetime = models.LifetimePerTest
	tc1.TestModeInfo.LifetimeDerived = true
	if err := disk.Add(tc1); err != nil {
		t.Fatal(err)
	}

	const outsideN = 4500
	poolNames := make([]string, 0, outsideN)
	for i := 0; i < outsideN; i++ {
		uid := fmt.Sprintf("550e8400-e29b-41d4-a716-446655%06x", i+1)
		m := makePostFind(
			fmt.Sprintf("bg-find-%04d", i), uid, "2026-12-27",
			fmt.Sprintf(`{"id":%q,"val":"row-%d"}`, uid, i),
			base.Add(50*time.Second+time.Duration(i)*time.Microsecond), false,
		)
		if err := disk.Add(m); err != nil {
			t.Fatal(err)
		}
		poolNames = append(poolNames, m.Name)
	}

	ownMocks := make([]*models.Mock, 0, 5)
	for i := 0; i < 5; i++ {
		uid := fmt.Sprintf("6ba7b810-9dad-41d1-80b4-00c04fd4%04x", i+1)
		om := makePostFind(
			fmt.Sprintf("own-find-%d", i), uid, "2026-12-27",
			fmt.Sprintf(`{"id":%q,"val":"own-%d"}`, uid, i),
			base.Add(125*time.Second+time.Duration(i)*time.Millisecond), true,
		)
		if err := disk.Add(om); err != nil {
			t.Fatal(err)
		}
		ownMocks = append(ownMocks, om)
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
	mm.SeedStartupCutoff(base.Add(20 * time.Second))
	mm.SeedRecordedWindows(wins)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetRecordedAll(disk.RangeAll)
	mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(300*time.Second))
	mm.ServeExactWorker(poolNames)
	mm.ServeExactTest("tc-1", []*models.Mock{tc1})
	mm.CloseActiveTestWindow()
	mm.ServeExactPool("gap-1", poolNames)
	mm.ServeExactTest("tc-2", ownMocks)

	db := &countingPostFindDB{MockManager: mm}
	h := httpparser.New(zap.NewNop())

	const callers = 200
	var wg sync.WaitGroup
	var mu sync.Mutex
	served := 0
	refused := 0
	wrongIDs := 0
	t0 := time.Now()
	for c := 0; c < callers; c++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			liveUID := fmt.Sprintf("7c9e6679-7425-40de-944b-e07fc1%06x", idx+1)
			reqBody := fmt.Sprintf(`{"id":%q,"before":"2026-12-28"}`, liveUID)
			code, _, body := sendRealDoorHTTP(t, h, db, http.MethodPost,
				"http://127.0.0.1:8097/own/find", reqBody)
			mu.Lock()
			if code == http.StatusOK {
				served++
				if !strings.Contains(body, liveUID) {
					wrongIDs++
				}
			} else {
				refused++
			}
			mu.Unlock()
		}(c)
	}
	wg.Wait()
	t.Logf("POST /own/find open 200c: served=%d (wrongIDs=%d) refused=%d streamCalls=%d streamMocks=%d wall=%s",
		served, wrongIDs, refused, db.streamCalls.Load(), db.streamMocks.Load(), time.Since(t0))
	if served != 0 || wrongIDs != 0 {
		t.Fatalf("open test POST /own/find new body UUID must refuse all 200 callers (0 wrong rows): served=%d wrongIDs=%d refused=%d", served, wrongIDs, refused)
	}
	if db.streamMocks.Load() > 5000 {
		t.Fatalf("open test POST /own/find 200 callers walked giant cohort per caller: streamCalls=%d streamMocks=%d", db.streamCalls.Load(), db.streamMocks.Load())
	}
}
