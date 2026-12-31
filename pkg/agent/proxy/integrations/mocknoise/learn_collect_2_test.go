package mocknoise

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

type r10FakeLearnSetStore struct {
	mu       sync.Mutex
	recGen   uint64
	epoch    uint64
	rulesGen uint64
	kept     bool
	cb       func()
}

func newR10FakeLearnSetStore(recGen, epoch uint64) *r10FakeLearnSetStore {
	return &r10FakeLearnSetStore{
		recGen:   recGen,
		epoch:    epoch,
		rulesGen: 1,
		kept:     true,
	}
}

func (s *r10FakeLearnSetStore) setGen(recGen, epoch uint64) {
	s.mu.Lock()
	s.recGen = recGen
	s.epoch = epoch
	cb := s.cb
	s.cb = nil
	s.mu.Unlock()
	if cb != nil {
		cb()
	}
}

func (s *r10FakeLearnSetStore) setKept(v bool) {
	s.mu.Lock()
	s.kept = v
	s.mu.Unlock()
}

func (s *r10FakeLearnSetStore) RecordedSetGen() (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recGen, s.recGen > 0
}

func (s *r10FakeLearnSetStore) StagingEpoch() (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.epoch, s.epoch > 0
}

func (s *r10FakeLearnSetStore) RulesGen() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rulesGen
}

func (s *r10FakeLearnSetStore) KeptGen(gen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.kept && gen > 0
}

func (s *r10FakeLearnSetStore) WhenRestaged(_ any, release func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cb = release
	return true
}

func makeR10HTTPMock(name, shapePath, reqBody, respBody string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type": "mocks",
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "https://api.example.test" + shapePath,
				Body:   reqBody,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       respBody,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
	}
}

func makeR10HTTPRequest(
	t *testing.T,
	baseTime time.Time,
	shapeKey string,
	cache *LearnCollectCache,
	setCache *LearnSetCache,
	setGen uint64,
	ns string,
	src LearnCollectSource,
) LearnCollectRequest {
	t.Helper()
	return LearnCollectRequest{
		Ctx:             context.Background(),
		Cache:           cache,
		SetCache:        setCache,
		SetGen:          setGen,
		Kind:            models.HTTP,
		CacheNamespace:  ns,
		Scope:           ScopeOpenTest,
		ShapeKey:        shapeKey,
		CurrentStart:    baseTime,
		CurrentEnd:      baseTime.Add(time.Minute),
		FirstTestStart:  baseTime,
		CurrentTestCase: "tc-1",
		Source:          src,
		ShapeOf: func(m *models.Mock) (string, bool) {
			if m == nil || m.Spec.HTTPReq == nil {
				return "", false
			}
			return "POST " + m.Spec.HTTPReq.URL, true
		},
		Fields: func(m *models.Mock, emit func(path, val string)) ([]byte, *JSONBody, bool, bool) {
			if m == nil || m.Spec.HTTPReq == nil {
				return nil, nil, false, false
			}
			b := []byte(m.Spec.HTTPReq.Body)
			emit("body.id", m.Name)
			return b, nil, false, true
		},
	}
}

// TestCollectForLearn_AndL1L2L5 verifies every R10 closure item:
//   - S1a: 40 HTTP mocks with 1 MiB responses each -> complete=true, scans=1 (slot + SetCache)
//   - S1b: 30,000 HTTP mocks with 1 KB responses each -> complete=true, scans=1 across 200 callers (slot + SetCache)
//   - S1c: genuine >32 MiB request-side set -> complete=false, early mid-scan stop, scans=1 (slot + SetCache), clears on SetGen bump
//   - L1:  >50,000 recordings on req.SetCache -> complete=false, scans=1
//   - L2:  17th namespace on internal slot -> complete=false, 0 scans, does not evict namespaces 1..16
//   - L5:  unkept SetGen==0 snapshot on external SetCache does not reset live SetGen derived cache
//   - T3:  when both Loader and Source are set, Loader wins (Source never scanned)
func TestCollectForLearn_AndL1L2L5(t *testing.T) {
	baseTime := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	// Log Go runtime encoding/json behavior for L6/L7 verification.
	if b, err := json.Marshal("\b\f"); err == nil {
		t.Logf("json.Marshal(\\b\\f) = %s (len=%d)", string(b), len(b))
	}
	if b, err := json.Marshal(float32(1e-6)); err == nil {
		t.Logf("json.Marshal(float32(1e-6)) = %s (len=%d)", string(b), len(b))
	}
	if b, err := json.Marshal(float64(1e-7)); err == nil {
		t.Logf("json.Marshal(float64(1e-7)) = %s (len=%d)", string(b), len(b))
	}

	t.Run("S1a_40HTTPMocks_1MiBRespEach_5Calls_SlotAndSetCache", func(t *testing.T) {
		bigResp := strings.Repeat("R", 1<<20) // 1 MiB response per mock (40 MiB total > 32 MiB)
		mocks := make([]*models.Mock, 40)
		for i := range mocks {
			mocks[i] = makeR10HTTPMock(
				fmt.Sprintf("m-%02d", i),
				"/v1/items",
				fmt.Sprintf(`{"id":"%02d","seq":%d}`, i, i),
				bigResp,
				baseTime.Add(time.Duration(i)*time.Millisecond),
			)
		}
		shapeKey := "POST https://api.example.test/v1/items"

		for _, mode := range []string{"internal_slot", "ext_set_cache"} {
			t.Run(mode, func(t *testing.T) {
				var scans atomic.Int64
				src := func(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
					scans.Add(1)
					for _, m := range mocks {
						mc := m
						if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
							return false, nil
						}
					}
					return true, nil
				}
				cache := NewLearnCollectCache()
				var setCache *LearnSetCache
				if mode == "ext_set_cache" {
					st := newR10FakeLearnSetStore(1, 1)
					setCache = NewLearnSetCache(st)
				}
				for call := 0; call < 5; call++ {
					req := makeR10HTTPRequest(t, baseTime, shapeKey, cache, setCache, 1, "http", src)
					recs, ok := CollectForLearn(req)
					if !ok || len(recs) != 40 {
						t.Fatalf("%s call %d: got complete=%v len=%d, want complete=true len=40 (scans=%d)",
							mode, call, ok, len(recs), scans.Load())
					}
				}
				if got := scans.Load(); got != 1 {
					t.Fatalf("%s: scans=%d, want 1", mode, got)
				}
			})
		}
	})

	t.Run("S1b_30kRecordings_1KBRespEach_200Callers_SlotAndSetCache", func(t *testing.T) {
		const (
			totalMocks = 30000
			numShapes  = 100
			perShape   = totalMocks / numShapes // 300 <= 512 defaultLearnCollectMaxPerShape
			numCallers = 200
		)
		resp1KB := strings.Repeat("x", 1024)
		mocks := make([]*models.Mock, totalMocks)
		for i := 0; i < totalMocks; i++ {
			sh := i % numShapes
			mocks[i] = makeR10HTTPMock(
				fmt.Sprintf("k-%05d", i),
				fmt.Sprintf("/v1/s/%03d", sh),
				fmt.Sprintf(`{"id":"%05d"}`, i),
				resp1KB,
				baseTime.Add(time.Duration(i%1000)*time.Millisecond),
			)
		}
		shapeKey := "POST https://api.example.test/v1/s/007"

		for _, mode := range []string{"internal_slot", "ext_set_cache"} {
			t.Run(mode, func(t *testing.T) {
				var scans atomic.Int64
				src := func(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
					scans.Add(1)
					for _, m := range mocks {
						mc := m
						if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
							return false, nil
						}
					}
					return true, nil
				}
				cache := NewLearnCollectCache()
				var setCache *LearnSetCache
				if mode == "ext_set_cache" {
					st := newR10FakeLearnSetStore(1, 1)
					setCache = NewLearnSetCache(st)
				}
				var wg sync.WaitGroup
				errCh := make(chan string, numCallers)
				for c := 0; c < numCallers; c++ {
					wg.Add(1)
					go func(cid int) {
						defer wg.Done()
						req := makeR10HTTPRequest(t, baseTime, shapeKey, cache, setCache, 1, "http", src)
						recs, ok := CollectForLearn(req)
						if !ok || len(recs) != perShape {
							errCh <- fmt.Sprintf("caller %d: complete=%v len=%d want true/%d", cid, ok, len(recs), perShape)
						}
					}(c)
				}
				wg.Wait()
				close(errCh)
				for msg := range errCh {
					t.Fatal(msg)
				}
				if got := scans.Load(); got != 1 {
					t.Fatalf("%s 30k x 200 callers: scans=%d, want 1", mode, got)
				}
			})
		}
	})

	t.Run("S1c_Over32MiBRequestSide_EarlyStop_1Scan_AndResetOnSetGen", func(t *testing.T) {
		bigReq := `{"blob":"` + strings.Repeat("A", 512<<10) + `"}` // 512 KiB request each -> 100 mocks = 50 MiB > 32 MiB
		bigMocks := make([]*models.Mock, 100)
		for i := range bigMocks {
			bigMocks[i] = makeR10HTTPMock(
				fmt.Sprintf("big-%03d", i),
				"/v1/upload",
				bigReq,
				"ok",
				baseTime.Add(time.Duration(i)*time.Millisecond),
			)
		}
		smallMocks := []*models.Mock{
			makeR10HTTPMock("small-01", "/v1/upload", `{"blob":"ok"}`, "ok", baseTime),
		}
		shapeKey := "POST https://api.example.test/v1/upload"

		for _, mode := range []string{"internal_slot", "ext_set_cache"} {
			t.Run(mode, func(t *testing.T) {
				var scans atomic.Int64
				var loaded atomic.Int64
				curMocks := bigMocks
				src := func(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
					scans.Add(1)
					for _, m := range curMocks {
						mc := m
						if !visit(mc.Name, func() (*models.Mock, error) {
							loaded.Add(1)
							return mc, nil
						}) {
							return false, nil
						}
					}
					return true, nil
				}
				cache := NewLearnCollectCache()
				var st *r10FakeLearnSetStore
				var setCache *LearnSetCache
				if mode == "ext_set_cache" {
					st = newR10FakeLearnSetStore(1, 1)
					setCache = NewLearnSetCache(st)
				}
				for call := 0; call < 5; call++ {
					req := makeR10HTTPRequest(t, baseTime, shapeKey, cache, setCache, 1, "http", src)
					recs, ok := CollectForLearn(req)
					if ok || len(recs) != 0 {
						t.Fatalf("%s call %d: oversized request set must return complete=false, got ok=%v len=%d", mode, call, ok, len(recs))
					}
				}
				if got := scans.Load(); got != 1 {
					t.Fatalf("%s oversized >32MiB request set: scans=%d, want 1", mode, got)
				}
				if gotLoaded := loaded.Load(); gotLoaded >= int64(len(bigMocks)) {
					t.Fatalf("%s oversized >32MiB request set must stop early mid-scan: loaded=%d of %d", mode, gotLoaded, len(bigMocks))
				}

				// Advance SetGen -> remembered ErrLearnSetTooLarge clears and smaller set succeeds.
				curMocks = smallMocks
				if st != nil {
					st.setGen(2, 2)
				}
				req2 := makeR10HTTPRequest(t, baseTime, shapeKey, cache, setCache, 2, "http", src)
				recs, ok := CollectForLearn(req2)
				if !ok || len(recs) != 1 {
					t.Fatalf("%s after SetGen=2: got complete=%v len=%d, want true/1", mode, ok, len(recs))
				}
				if got := scans.Load(); got != 2 {
					t.Fatalf("%s after SetGen=2: scans=%d, want 2", mode, got)
				}
			})
		}
	})

	t.Run("L1_Over50kRecordings_SetCache_1Scan", func(t *testing.T) {
		const total = DefaultLearnSetMaxMocksPerKey + 5
		var scans atomic.Int64
		var loaded atomic.Int64
		template := makeR10HTTPMock("tpl", "/v1/tiny", `{"x":1}`, "ok", baseTime)
		src := func(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
			scans.Add(1)
			for i := 0; i < total; i++ {
				if !visit("tpl", func() (*models.Mock, error) {
					loaded.Add(1)
					return template, nil
				}) {
					return false, nil
				}
			}
			return true, nil
		}
		st := newR10FakeLearnSetStore(1, 1)
		setCache := NewLearnSetCache(st)
		cache := NewLearnCollectCache()
		shapeKey := "POST https://api.example.test/v1/tiny"

		for call := 0; call < 5; call++ {
			req := makeR10HTTPRequest(t, baseTime, shapeKey, cache, setCache, 1, "http", src)
			_, ok := CollectForLearn(req)
			if ok {
				t.Fatalf("call %d: >50k recordings must return complete=false", call)
			}
		}
		if got := scans.Load(); got != 1 {
			t.Fatalf(">50k recordings on SetCache: scans=%d, want 1", got)
		}
		if gotLoaded := loaded.Load(); gotLoaded > int64(DefaultLearnSetMaxMocksPerKey+1) {
			t.Fatalf(">50k recordings must stop early at %d, got loaded=%d", DefaultLearnSetMaxMocksPerKey+1, gotLoaded)
		}
	})

	t.Run("L2_17thNamespace_InternalSlot_ZeroScans_NoEviction", func(t *testing.T) {
		cache := NewLearnCollectCache()
		shapeKey := "POST https://api.example.test/v1/ns"
		var nsScans [maxLearnCollectCacheEntriesPerSet + 2]atomic.Int64

		makeSrc := func(idx int) LearnCollectSource {
			m := makeR10HTTPMock(fmt.Sprintf("ns-%02d", idx), "/v1/ns", fmt.Sprintf(`{"ns":%d}`, idx), "ok", baseTime)
			return func(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
				nsScans[idx].Add(1)
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return false, nil
				}
				return true, nil
			}
		}

		for i := 1; i <= maxLearnCollectCacheEntriesPerSet; i++ {
			req := makeR10HTTPRequest(t, baseTime, shapeKey, cache, nil, 1, fmt.Sprintf("ns-%02d", i), makeSrc(i))
			recs, ok := CollectForLearn(req)
			if !ok || len(recs) != 1 {
				t.Fatalf("ns-%02d: got complete=%v len=%d, want true/1", i, ok, len(recs))
			}
		}

		// 17th namespace must fail closed with ZERO scans and ZERO eviction of ns-01..ns-16.
		ns17 := maxLearnCollectCacheEntriesPerSet + 1
		for call := 0; call < 3; call++ {
			req := makeR10HTTPRequest(t, baseTime, shapeKey, cache, nil, 1, fmt.Sprintf("ns-%02d", ns17), makeSrc(ns17))
			_, ok := CollectForLearn(req)
			if ok {
				t.Fatalf("ns-17 call %d: must return complete=false", call)
			}
		}
		if got := nsScans[ns17].Load(); got != 0 {
			t.Fatalf("17th namespace scanned %d times, want 0", got)
		}

		// Re-query ns-01 -> must still be warm (scans stays 1).
		req1 := makeR10HTTPRequest(t, baseTime, shapeKey, cache, nil, 1, "ns-01", makeSrc(1))
		if recs, ok := CollectForLearn(req1); !ok || len(recs) != 1 {
			t.Fatalf("ns-01 re-query failed: ok=%v len=%d", ok, len(recs))
		}
		if got := nsScans[1].Load(); got != 1 {
			t.Fatalf("ns-01 was evicted by 17th namespace: scans=%d, want 1", got)
		}
	})

	t.Run("L5_UnkeptSetGen0_DoesNotResetExtDerived", func(t *testing.T) {
		m := makeR10HTTPMock("live-1", "/v1/keep", `{"k":1}`, "ok", baseTime)
		shapeKey := "POST https://api.example.test/v1/keep"
		var fieldCalls atomic.Int64
		src := func(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return false, nil
			}
			return true, nil
		}
		st := newR10FakeLearnSetStore(1, 1)
		setCache := NewLearnSetCache(st)
		cache := NewLearnCollectCache()

		runCall := func() bool {
			req := makeR10HTTPRequest(t, baseTime, shapeKey, cache, setCache, 1, "http", src)
			req.Fields = func(mk *models.Mock, emit func(path, val string)) ([]byte, *JSONBody, bool, bool) {
				fieldCalls.Add(1)
				emit("body.id", mk.Name)
				return []byte(mk.Spec.HTTPReq.Body), nil, false, true
			}
			_, ok := CollectForLearn(req)
			return ok
		}

		if !runCall() {
			t.Fatal("initial live SetGen=1 call failed")
		}
		if got := fieldCalls.Load(); got != 1 {
			t.Fatalf("initial live build: fieldCalls=%d, want 1", got)
		}

		// Simulate unkept/elsewhere SetGen=0 snapshot call via a store whose KeptGen returns false.
		unkeptSt := newR10FakeLearnSetStore(1, 1)
		unkeptSt.setKept(false)
		unkeptCache := NewLearnSetCache(unkeptSt)
		reqUnkept := makeR10HTTPRequest(t, baseTime, shapeKey, cache, unkeptCache, 1, "http", src)
		if _, ok := CollectForLearn(reqUnkept); !ok {
			t.Fatal("unkept view call should still succeed uncached")
		}

		// Re-call live SetGen=1 -> extDerived must NOT have been wiped (fieldCalls still 1).
		if !runCall() {
			t.Fatal("second live SetGen=1 call failed")
		}
		if got := fieldCalls.Load(); got != 1 {
			t.Fatalf("unkept SetGen=0 call wiped live extDerived cache: fieldCalls=%d, want 1", got)
		}
	})

	t.Run("T3_LoaderTakesPrecedenceOverSource", func(t *testing.T) {
		mLoader := makeR10HTTPMock("from-loader", "/v1/prec", `{"src":"loader"}`, "ok", baseTime)
		mSource := makeR10HTTPMock("from-source", "/v1/prec", `{"src":"source"}`, "ok", baseTime)
		shapeKey := "POST https://api.example.test/v1/prec"

		var loaderCalls, sourceCalls atomic.Int64
		req := makeR10HTTPRequest(t, baseTime, shapeKey, NewLearnCollectCache(), nil, 1, "http",
			func(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
				sourceCalls.Add(1)
				visit(mSource.Name, func() (*models.Mock, error) { return mSource, nil })
				return true, nil
			})
		req.Loader = func(_ context.Context) ([]*models.Mock, bool, error) {
			loaderCalls.Add(1)
			return []*models.Mock{mLoader}, true, nil
		}

		recs, ok := CollectForLearn(req)
		if !ok || len(recs) != 1 || recs[0].mock == nil || recs[0].mock.Name != "from-loader" {
			t.Fatalf("Loader precedence failed: ok=%v recs=%v", ok, recs)
		}
		if loaderCalls.Load() != 1 || sourceCalls.Load() != 0 {
			t.Fatalf("loaderCalls=%d sourceCalls=%d, want 1/0", loaderCalls.Load(), sourceCalls.Load())
		}
	})
}
