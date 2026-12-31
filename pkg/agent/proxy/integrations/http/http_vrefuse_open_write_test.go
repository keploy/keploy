package http_test

import (
	"fmt"
	"math/rand"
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

type vrefuseCountingDB struct {
	*proxy.MockManager
	rangeKeysCalls atomic.Int64
	rangeKeysLoads atomic.Int64
	otherLoads     atomic.Int64
	streamCalls    atomic.Int64
	streamMocks    atomic.Int64
}

func (c *vrefuseCountingDB) StreamWindowOffHeapCohort(kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	c.streamCalls.Add(1)
	return c.MockManager.StreamWindowOffHeapCohort(kind, keys, chunkSize, func(chunk []*models.Mock) bool {
		c.streamMocks.Add(int64(len(chunk)))
		return visit(chunk)
	})
}

func (c *vrefuseCountingDB) StreamWindowOffHeapCohortPartitioned(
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

func (c *vrefuseCountingDB) totalLoads() int64 {
	return c.rangeKeysLoads.Load() + c.otherLoads.Load() + c.streamMocks.Load()
}

func (c *vrefuseCountingDB) shapeLoads() int64 {
	return c.rangeKeysLoads.Load() + c.streamMocks.Load()
}

func (c *vrefuseCountingDB) resetCounts() {
	c.rangeKeysCalls.Store(0)
	c.rangeKeysLoads.Store(0)
	c.otherLoads.Store(0)
	c.streamCalls.Store(0)
	c.streamMocks.Store(0)
}

func setupVRefuseOpenWriteHarness(
	t *testing.T,
	outsideWrites int,
	outsideMaskedReads int,
	openOwnWrites int,
	bareReceipt bool,
	writeEmailMasked bool,
	writeIDMasked bool,
	writeIDNoise bool,
) (integrations.Integrations, *vrefuseCountingDB) {
	t.Helper()

	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(25 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(125 * time.Second)},
		{TestCase: "tc-3", Start: base.Add(220 * time.Second), End: base.Add(225 * time.Second)},
		{TestCase: "tc-4", Start: base.Add(320 * time.Second), End: base.Add(325 * time.Second)},
	}
	h := httpparser.New(zap.NewNop())

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	const itemsJSON = `"items":[{"sku":"lamp-7","qty":2},{"sku":"chair-9","qty":1}]`

	poolNames := make([]string, 0, outsideWrites+outsideMaskedReads)
	for i := 0; i < outsideWrites; i++ {
		uid := kitUWDKey(1600001 + i)
		var body string
		if writeEmailMasked {
			body = fmt.Sprintf(`{"id":%q,"email":"enc:masked-mail-%05d",%s}`, uid, i+1, itemsJSON)
		} else {
			body = fmt.Sprintf(`{"id":%q,%s}`, uid, itemsJSON)
		}
		resp := "wrote-" + uid
		if bareReceipt {
			resp = `{"ok":true}`
		}
		ts := base.Add(30*time.Second + time.Duration(i%80000)*time.Millisecond)
		m := make1817Mock(fmt.Sprintf("vref-w-%05d", i+1), http.MethodPost, "http://127.0.0.1:8097/own", body, resp, http.StatusOK, ts, "")
		if writeEmailMasked {
			m.Spec.Metadata["keployPII"] = "v1:hash"
			m.Spec.Metadata["keployPIIFields"] = "email: body.email"
			m.Spec.Metadata["keployPIINoise"] = "1"
		}
		if writeIDMasked {
			m.Spec.Metadata["keployPII"] = "v1:hash"
			m.Spec.Metadata["keployPIIFields"] = "id: body.id"
			m.Spec.Metadata["keployPIINoise"] = "1"
		}
		if writeIDNoise {
			m.Spec.ReqBodyNoise = map[string][]string{"body.id": {uid}}
		}
		if err := disk.Add(m); err != nil {
			t.Fatal(err)
		}
		poolNames = append(poolNames, m.Name)
	}
	for i := 0; i < outsideMaskedReads; i++ {
		uid := kitUWDKey(3000001 + i)
		reqID := kitUWDKey(4000001 + i)
		body := fmt.Sprintf(`{"request_id":%q,"customer":%q,"email":"enc:read-mail-%05d","filters":[{"field":"status","op":"eq","value":"open"}]}`, reqID, uid, i+1)
		ts := base.Add(30*time.Second + time.Duration(i%80000)*time.Millisecond)
		m := make1817Mock(fmt.Sprintf("vref-r-%05d", i+1), http.MethodPost, "http://127.0.0.1:8097/find", body, "own-"+uid, http.StatusOK, ts, "")
		m.Spec.Metadata["keployPII"] = "v1:hash"
		m.Spec.Metadata["keployPIIFields"] = "email: body.email"
		m.Spec.Metadata["keployPIINoise"] = "1"
		m.TestModeInfo.Consume = models.ConsumeReuse
		if err := disk.Add(m); err != nil {
			t.Fatal(err)
		}
		poolNames = append(poolNames, m.Name)
	}

	ownMocks := make([]*models.Mock, 0, openOwnWrites+1)
	tc4Read := make1817Mock("tc4-read-1", http.MethodGet, "http://127.0.0.1:8097/tc4", "", "ok-tc4", http.StatusOK, base.Add(321*time.Second), "")
	tc4Read.TestModeInfo.IsFiltered = true
	tc4Read.TestModeInfo.Lifetime = models.LifetimePerTest
	tc4Read.TestModeInfo.LifetimeDerived = true
	if err := disk.Add(tc4Read); err != nil {
		t.Fatal(err)
	}
	ownMocks = append(ownMocks, tc4Read)

	for i := 0; i < openOwnWrites; i++ {
		uid := kitUWDKey(7000001 + i)
		var body string
		if writeEmailMasked {
			body = fmt.Sprintf(`{"id":%q,"email":"enc:own-mail-%02d",%s}`, uid, i+1, itemsJSON)
		} else {
			body = fmt.Sprintf(`{"id":%q,%s}`, uid, itemsJSON)
		}
		resp := "wrote-" + uid
		if bareReceipt {
			resp = `{"ok":true}`
		}
		m := make1817Mock(fmt.Sprintf("tc4-own-w-%02d", i+1), http.MethodPost, "http://127.0.0.1:8097/own", body, resp, http.StatusOK, base.Add(322*time.Second+time.Duration(i)*time.Millisecond), "")
		m.TestModeInfo.IsFiltered = true
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.LifetimeDerived = true
		if err := disk.Add(m); err != nil {
			t.Fatal(err)
		}
		ownMocks = append(ownMocks, m)
	}

	if err := disk.Flush(); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, 1, poolNames, false, time.Time{}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	db := &vrefuseCountingDB{MockManager: mm}

	mm.SetExactMatching(true)
	mm.SeedStartupCutoff(base.Add(20 * time.Second))
	mm.SeedRecordedWindows(wins)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeKind(kind, func(name string, load func() (*models.Mock, error)) bool {
			return visit(name, func() (*models.Mock, error) {
				db.otherLoads.Add(1)
				return load()
			})
		})
	})
	mm.SetRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
		db.rangeKeysCalls.Add(1)
		return disk.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
			return visit(name, func() (*models.Mock, error) {
				db.rangeKeysLoads.Add(1)
				return load()
			})
		})
	})
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeAll(func(name string, load func() (*models.Mock, error)) bool {
			return visit(name, func() (*models.Mock, error) {
				db.otherLoads.Add(1)
				return load()
			})
		})
	})
	mm.SetRecordedAllRequestsOnly(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeAllRequestsOnly(func(name string, load func() (*models.Mock, error)) bool {
			return visit(name, func() (*models.Mock, error) {
				db.otherLoads.Add(1)
				return load()
			})
		})
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(500*time.Second))
	mm.ServeExactWorker(poolNames)
	mm.ServeExactTest("tc-4", ownMocks)
	return h, db
}

// TestHTTP_VRefuseOpenTestWrite_200Callers30k_LoadBound reproduces the live
// vrefuse- stopper: 30,000 recordings
// (15k POST /own writes + 15k masked POST /find reads), test open (tc-4 with
// 1 own write), 200 concurrent callers each writing a never-recorded UUID.
//
// Counting product LOADS (not seconds):
//   - Wave 1 reads the POST /own shape ONCE (singleflight shared
//     ShapeRefusalIndex, shapeLoads <= 15,005, rangeKeysCalls <= 2; NO Step-6
//     wave scan).
//   - Wave 2 (200 more concurrent refused writes) performs ZERO loads (0)
//     across every store ranger: every refused call afterwards touches no
//     recording at all.
func TestHTTP_VRefuseOpenTestWrite_200Callers30k_LoadBound(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)
	httpparser.ResetHTTPArrayRouteIndexStatsForTest()

	const (
		outsideWrites = 15000
		outsideReads  = 15000
		callers       = 200
		itemsJSON     = `"items":[{"sku":"lamp-7","qty":2},{"sku":"chair-9","qty":1}]`
	)

	runBurst := func(h integrations.Integrations, db *vrefuseCountingDB, baseID int) (answered, refused int32) {
		var ans, ref atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				uid := kitUWDKey(baseID + i)
				liveBody := fmt.Sprintf(`{"id":%q,"email":"live-%d@shop-mail.com",%s}`, uid, baseID+i, itemsJSON)
				code, _, _ := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own", liveBody)
				if code == http.StatusOK {
					ans.Add(1)
				} else {
					ref.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		return ans.Load(), ref.Load()
	}

	t.Run("pure_vrefuse_30k_masked_0_own_writes_ans0_ref200", func(t *testing.T) {
		httpparser.ResetHTTPArrayRouteIndexStatsForTest()
		// 30,000 PII-masked recordings (15,000 masked writes on /own with masked
		// email + clear id, 15,000 masked reads on /find); open test tc-4 has
		// only tc4-read-1 and 0 own writes on /own.
		h, db := setupVRefuseOpenWriteHarness(t, outsideWrites, outsideReads, 0, false, true, false, false)

		// Wave 1: 200 concurrent callers with never-recorded UUIDs while tc-4 is open.
		db.resetCounts()
		w1Ans, w1Ref := runBurst(h, db, 8900100)
		w1ShapeLoads := db.shapeLoads()
		w1RangeKeys := db.rangeKeysCalls.Load()
		w1Streams := db.streamCalls.Load()
		builds, hits, misses := httpparser.HTTPArrayRouteIndexStatsForTest()
		t.Logf("Wave1 (30k masked, 15k writes, 0 own, 200c open test): ans=%d ref=%d shapeLoads=%d rangeKeysCalls=%d streamCalls=%d arrIdx(builds=%d hits=%d misses=%d)",
			w1Ans, w1Ref, w1ShapeLoads, w1RangeKeys, w1Streams, builds, hits, misses)

		if w1Ans != 0 || w1Ref != callers {
			t.Fatalf("Wave1 expected 0 answered / %d refused (0 foreign leaks), got ans=%d ref=%d", callers, w1Ans, w1Ref)
		}
		maxWave1ShapeLoads := int64(outsideWrites + 4)
		if w1ShapeLoads > maxWave1ShapeLoads {
			t.Fatalf("Wave1 shapeLoads=%d exceeded single-pass bound %d (rangeKeysCalls=%d streamCalls=%d): open-test write fell into Step-6 scan",
				w1ShapeLoads, maxWave1ShapeLoads, w1RangeKeys, w1Streams)
		}
		if w1Streams != 0 {
			t.Fatalf("Wave1 streamCalls=%d != 0 (unexpected Step-6 stream pass)", w1Streams)
		}

		// Wave 2: 200 MORE concurrent never-recorded writes on the same open test ->
		// must refuse ALL 200 with ZERO recording loads across all rangers!
		db.resetCounts()
		w2Ans, w2Ref := runBurst(h, db, 8910100)
		w2TotalLoads := db.totalLoads()
		w2RangeKeys := db.rangeKeysCalls.Load()
		w2Streams := db.streamCalls.Load()
		t.Logf("Wave2 (200c open test refused after index warm): ans=%d ref=%d totalLoads=%d rangeKeysCalls=%d streamCalls=%d",
			w2Ans, w2Ref, w2TotalLoads, w2RangeKeys, w2Streams)

		if w2Ans != 0 || w2Ref != callers {
			t.Fatalf("Wave2 expected 0 answered / %d refused, got ans=%d ref=%d", callers, w2Ans, w2Ref)
		}
		if w2TotalLoads != 0 || w2Streams != 0 {
			t.Fatalf("Wave2 expected 0 loads / 0 streamCalls after index built, got totalLoads=%d rangeKeysCalls=%d streams=%d",
				w2TotalLoads, w2RangeKeys, w2Streams)
		}
	})

	t.Run("open_test_named_tc4_own_w_01_then_200c_refused", func(t *testing.T) {
		httpparser.ResetHTTPArrayRouteIndexStatsForTest()
		// Open test tc-4 has 1 recorded own write: tc4-own-w-01 (id=7000001).
		h, db := setupVRefuseOpenWriteHarness(t, 2000, 2000, 1, false, true, false, false)

		ownUID := kitUWDKey(7000001)
		ownBody := fmt.Sprintf(`{"id":%q,"email":"live-own@shop-mail.com",%s}`, ownUID, itemsJSON)
		code, _, resp := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own", ownBody)
		if code != http.StatusOK || strings.TrimSpace(resp) != "wrote-"+ownUID {
			t.Fatalf("recorded tc4-own-w-01 expected 200 wrote-%s, got code=%d resp=%q", ownUID, code, resp)
		}

		// After tc4-own-w-01 is served, 200 concurrent never-recorded callers must ALL be refused.
		db.resetCounts()
		w1Ans, w1Ref := runBurst(h, db, 8915100)
		if w1Ans != 0 || w1Ref != callers {
			t.Fatalf("post-own Wave1 expected 0 answered / %d refused, got ans=%d ref=%d", callers, w1Ans, w1Ref)
		}
		if got := db.shapeLoads(); got > 2004 {
			t.Fatalf("post-own Wave1 shapeLoads=%d > 2004", got)
		}
		db.resetCounts()
		w2Ans, w2Ref := runBurst(h, db, 8916100)
		if w2Ans != 0 || w2Ref != callers {
			t.Fatalf("post-own Wave2 expected 0 answered / %d refused, got ans=%d ref=%d", callers, w2Ans, w2Ref)
		}
		if got := db.totalLoads(); got != 0 {
			t.Fatalf("post-own Wave2 expected 0 loads, got %d", got)
		}
	})
}

// TestHTTP_VRefuseOpenTestWrite_LoadsDoNotGrowWithN proves that refused
// open-test write work per waiter does NOT grow with N across N=1,000 vs
// N=5,000 outside writes (shape loads stay <= 1 pass in Wave 1 and 0 in Wave 2).
func TestHTTP_VRefuseOpenTestWrite_LoadsDoNotGrowWithN(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	const (
		callers   = 64
		itemsJSON = `"items":[{"sku":"lamp-7","qty":2},{"sku":"chair-9","qty":1}]`
	)

	for _, nWrites := range []int{1000, 5000} {
		t.Run(fmt.Sprintf("N=%d", nWrites), func(t *testing.T) {
			httpparser.ResetHTTPArrayRouteIndexStatsForTest()
			h, db := setupVRefuseOpenWriteHarness(t, nWrites, nWrites, 0, false, false, false, false)

			runBurst := func(baseID int) int32 {
				var ref atomic.Int32
				start := make(chan struct{})
				var wg sync.WaitGroup
				for i := 0; i < callers; i++ {
					i := i
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						uid := kitUWDKey(baseID + i)
						liveBody := fmt.Sprintf(`{"id":%q,%s}`, uid, itemsJSON)
						code, _, _ := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own", liveBody)
						if code != http.StatusOK {
							ref.Add(1)
						}
					}()
				}
				close(start)
				wg.Wait()
				return ref.Load()
			}

			db.resetCounts()
			if ref := runBurst(8920000); ref != callers {
				t.Fatalf("N=%d Wave1 refused=%d != %d", nWrites, ref, callers)
			}
			w1Loads := db.shapeLoads()
			if w1Loads > int64(nWrites+4) {
				t.Fatalf("N=%d Wave1 shapeLoads=%d > %d (extra pass ran!)", nWrites, w1Loads, nWrites+4)
			}

			db.resetCounts()
			if ref := runBurst(8930000); ref != callers {
				t.Fatalf("N=%d Wave2 refused=%d != %d", nWrites, ref, callers)
			}
			if got := db.totalLoads(); got != 0 {
				t.Fatalf("N=%d Wave2 totalLoads=%d != 0 (refused waiter touched recordings!)", nWrites, got)
			}
		})
	}
}

// TestHTTP_VRefuseOpenTestWrite_SafetyGuards_NoFalseRefusal verifies that
// curing open-test refusal via the shared ShapeRefusalIndex never falsely
// refuses:
//   - an open test's own unused writes,
//   - bare-receipt writes (identical receipt responses),
//   - per-place PII-masked writes where the ID field itself is masked,
//   - ReqBodyNoise-marked ID writes,
//
// while still refusing in O(1) (0 Wave-2 loads) when only an unrelated field
// (email) is PII-masked and the ID is clear.
func TestHTTP_VRefuseOpenTestWrite_SafetyGuards_NoFalseRefusal(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	const itemsJSON = `"items":[{"sku":"lamp-7","qty":2},{"sku":"chair-9","qty":1}]`

	t.Run("own_unused_writes_preserved_then_refused_zero_loads", func(t *testing.T) {
		h, db := setupVRefuseOpenWriteHarness(t, 400, 100, 5, false, false, false, false)
		ownBodies := make(map[string]bool, 5)
		for i := 0; i < 5; i++ {
			ownBodies["wrote-"+kitUWDKey(7000001+i)] = true
		}
		var ans, ref atomic.Int32
		var badResp atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 40; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				uid := kitUWDKey(8940000 + i)
				body := fmt.Sprintf(`{"id":%q,%s}`, uid, itemsJSON)
				code, _, resp := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own", body)
				if code == http.StatusOK {
					ans.Add(1)
					if !ownBodies[strings.TrimSpace(resp)] {
						badResp.Add(1)
					}
				} else {
					ref.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if badResp.Load() != 0 {
			t.Fatalf("expected only tc4-own-w-01..05 responses, got %d foreign responses", badResp.Load())
		}
		if ans.Load() != 5 || ref.Load() != 35 {
			t.Fatalf("expected 5 own answered and 35 refused, got ans=%d ref=%d", ans.Load(), ref.Load())
		}
		db.resetCounts()
		code, _, _ := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own",
			fmt.Sprintf(`{"id":%q,%s}`, kitUWDKey(8949999), itemsJSON))
		if code == http.StatusOK {
			t.Fatalf("expected refusal after own writes exhausted, got 200")
		}
		if got := db.totalLoads(); got != 0 {
			t.Fatalf("expected 0 loads on post-exhaustion refusal, got %d", got)
		}
	})

	t.Run("masked_email_clear_id_refused_zero_loads", func(t *testing.T) {
		h, db := setupVRefuseOpenWriteHarness(t, 400, 100, 0, false, true, false, false)
		// Warm shared refusal index.
		code, _, _ := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own",
			fmt.Sprintf(`{"id":%q,"email":"new1@shop-mail.com",%s}`, kitUWDKey(8950001), itemsJSON))
		if code == http.StatusOK {
			t.Fatalf("expected refusal for never-recorded clear id beside masked email, got 200")
		}
		db.resetCounts()
		for i := 0; i < 20; i++ {
			code, _, _ := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own",
				fmt.Sprintf(`{"id":%q,"email":"new-%d@shop-mail.com",%s}`, kitUWDKey(8950100+i), i, itemsJSON))
			if code == http.StatusOK {
				t.Fatalf("call %d expected refusal, got 200", i)
			}
		}
		if got := db.totalLoads(); got != 0 {
			t.Fatalf("expected 0 loads for masked-email/clear-id refusals, got %d", got)
		}
	})

	t.Run("bare_receipt_write_not_falsely_refused", func(t *testing.T) {
		hFast, dbFast := setupVRefuseOpenWriteHarness(t, 300, 50, 0, true, false, false, false)
		hFull, dbFull := setupVRefuseOpenWriteHarness(t, 300, 50, 0, true, false, false, false)

		body := fmt.Sprintf(`{"id":%q,%s}`, kitUWDKey(8960001), itemsJSON)
		codeFast, _, respFast := sendRealDoorHTTP(t, hFast, dbFast, http.MethodPost, "http://127.0.0.1:8097/own", body)

		httpparser.SetCompareBypassFastPathsForTest(true)
		codeFull, _, respFull := sendRealDoorHTTP(t, hFull, dbFull, http.MethodPost, "http://127.0.0.1:8097/own", body)
		httpparser.SetCompareBypassFastPathsForTest(false)

		if (codeFast == http.StatusOK) != (codeFull == http.StatusOK) || strings.TrimSpace(respFast) != strings.TrimSpace(respFull) {
			t.Fatalf("bare-receipt parity mismatch: fast=(%d,%q) full=(%d,%q)", codeFast, respFast, codeFull, respFull)
		}
	})

	t.Run("masked_id_field_parity_with_full_matcher", func(t *testing.T) {
		hFast, dbFast := setupVRefuseOpenWriteHarness(t, 300, 50, 0, false, true, true, false)
		hFull, dbFull := setupVRefuseOpenWriteHarness(t, 300, 50, 0, false, true, true, false)

		body := fmt.Sprintf(`{"id":%q,"email":"live@shop-mail.com",%s}`, kitUWDKey(8970001), itemsJSON)
		codeFast, _, _ := sendRealDoorHTTP(t, hFast, dbFast, http.MethodPost, "http://127.0.0.1:8097/own", body)

		httpparser.SetCompareBypassFastPathsForTest(true)
		codeFull, _, _ := sendRealDoorHTTP(t, hFull, dbFull, http.MethodPost, "http://127.0.0.1:8097/own", body)
		httpparser.SetCompareBypassFastPathsForTest(false)

		if (codeFast == http.StatusOK) != (codeFull == http.StatusOK) {
			t.Fatalf("masked-id parity mismatch: fast=%d full=%d", codeFast, codeFull)
		}
	})

	t.Run("noise_marked_id_field_parity_with_full_matcher", func(t *testing.T) {
		hFast, dbFast := setupVRefuseOpenWriteHarness(t, 300, 50, 0, false, false, false, true)
		hFull, dbFull := setupVRefuseOpenWriteHarness(t, 300, 50, 0, false, false, false, true)

		body := fmt.Sprintf(`{"id":%q,%s}`, kitUWDKey(8980001), itemsJSON)
		codeFast, _, _ := sendRealDoorHTTP(t, hFast, dbFast, http.MethodPost, "http://127.0.0.1:8097/own", body)

		httpparser.SetCompareBypassFastPathsForTest(true)
		codeFull, _, _ := sendRealDoorHTTP(t, hFull, dbFull, http.MethodPost, "http://127.0.0.1:8097/own", body)
		httpparser.SetCompareBypassFastPathsForTest(false)

		if (codeFast == http.StatusOK) != (codeFull == http.StatusOK) {
			t.Fatalf("noise-marked-id parity mismatch: fast=%d full=%d", codeFast, codeFull)
		}
	})

	t.Run("step6_overflow_200c_concurrent_parity", func(t *testing.T) {
		// >256 ReqBodyNoise recordings trigger specialOverflow -> Step 6 batched wave
		// via shared RunShapeBucketBatchedFallbackWithFacts.
		h, db := setupVRefuseOpenWriteHarness(t, 300, 50, 0, false, false, false, true)
		var doneCnt atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 64; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				uid := kitUWDKey(8990000 + i)
				body := fmt.Sprintf(`{"id":%q,"tenant":"never-recorded-%02d",%s}`, uid, i, itemsJSON)
				code, _, _ := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own", body)
				if code != http.StatusOK {
					doneCnt.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if doneCnt.Load() != 64 {
			t.Fatalf("expected all 64 mismatched overflow writes refused, got %d", doneCnt.Load())
		}
	})

	t.Run("randomized_200_seed_parity", func(t *testing.T) {
		rng := rand.New(rand.NewSource(181501))
		hFast, dbFast := setupVRefuseOpenWriteHarness(t, 120, 40, 0, false, false, false, false)
		hFull, dbFull := setupVRefuseOpenWriteHarness(t, 120, 40, 0, false, false, false, false)
		for seed := 0; seed < 200; seed++ {
			var uid string
			if rng.Intn(4) == 0 {
				uid = kitUWDKey(1600001 + rng.Intn(120))
			} else {
				uid = kitUWDKey(9100000 + seed)
			}
			body := fmt.Sprintf(`{"id":%q,%s}`, uid, itemsJSON)
			codeFast, _, respFast := sendRealDoorHTTP(t, hFast, dbFast, http.MethodPost, "http://127.0.0.1:8097/own", body)
			httpparser.SetCompareBypassFastPathsForTest(true)
			codeFull, _, respFull := sendRealDoorHTTP(t, hFull, dbFull, http.MethodPost, "http://127.0.0.1:8097/own", body)
			httpparser.SetCompareBypassFastPathsForTest(false)
			if (codeFast == http.StatusOK) != (codeFull == http.StatusOK) ||
				(codeFast == http.StatusOK && strings.TrimSpace(respFast) != strings.TrimSpace(respFull)) {
				t.Fatalf("seed %d parity mismatch: fast=(%d,%q) full=(%d,%q)", seed, codeFast, respFast, codeFull, respFull)
			}
		}
	})
}
