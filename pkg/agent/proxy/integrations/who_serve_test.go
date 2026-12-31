package integrations

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

type whoServeTestDB struct {
	MockMemDb
	mu            sync.Mutex
	kept          map[any]any
	restaged      map[any]func()
	recGen        uint64
	epoch         uint64
	fakes         *mocknoise.DeliveredFakes
	inboundSet    *dynamicval.KnownSet
	inboundUnread bool
	mockReplay    bool
}

func newWhoServeInbound(vals ...string) *dynamicval.KnownSet {
	ks := dynamicval.NewKnownSet()
	for _, v := range vals {
		ks.AddInbound(v)
	}
	ks.Freeze()
	return ks
}

func (d *whoServeTestDB) MockReplaySession() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.mockReplay
}

func newWhoServeTestDB() *whoServeTestDB {
	return &whoServeTestDB{
		kept:     make(map[any]any),
		restaged: make(map[any]func()),
		recGen:   1,
		epoch:    1,
	}
}

func (d *whoServeTestDB) GetFilteredMocks() ([]*models.Mock, error)   { return nil, nil }
func (d *whoServeTestDB) GetUnFilteredMocks() ([]*models.Mock, error) { return nil, nil }
func (d *whoServeTestDB) UpdateUnFilteredMock(_, _ *models.Mock) bool { return true }
func (d *whoServeTestDB) DeleteFilteredMock(_ models.Mock) bool       { return true }
func (d *whoServeTestDB) DeleteUnFilteredMock(_ models.Mock) bool     { return true }
func (d *whoServeTestDB) ClaimOnce(_ string) bool                     { return true }

func (d *whoServeTestDB) InboundOrigin() (*dynamicval.KnownSet, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.inboundSet, d.inboundUnread
}

func (d *whoServeTestDB) Keep(key any, init func() any) (any, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if v, ok := d.kept[key]; ok {
		return v, true
	}
	v := init()
	d.kept[key] = v
	return v, true
}

func (d *whoServeTestDB) WhenRestaged(key any, release func()) {
	d.mu.Lock()
	d.restaged[key] = release
	d.mu.Unlock()
}

func (d *whoServeTestDB) RecordedSetGen() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.recGen
}

func (d *whoServeTestDB) StagingEpoch() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.epoch
}

func (d *whoServeTestDB) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.fakes
}

func (d *whoServeTestDB) bumpSet() {
	d.mu.Lock()
	d.recGen++
	d.epoch++
	cbs := make([]func(), 0, len(d.restaged))
	for k, fn := range d.restaged {
		cbs = append(cbs, fn)
		delete(d.restaged, k)
	}
	d.mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}

func (d *whoServeTestDB) closeStore() {
	d.mu.Lock()
	d.recGen = 0
	d.epoch = 0
	cbs := make([]func(), 0, len(d.restaged))
	for k, fn := range d.restaged {
		cbs = append(cbs, fn)
		delete(d.restaged, k)
	}
	d.mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}

type whoServeMockRec struct {
	mock        *models.Mock
	jsonBody    []byte
	fields      []WhoServeField
	bareReceipt bool
	earlierTest bool
	skip        bool
	undecided   bool
	loadErr     error
}

type whoServeTestAdapter struct {
	kind       models.Kind
	shapeKey   string
	form       string // "json" (Form A) or "fields" (Form B)
	prefix     string
	recs       []*whoServeMockRec
	byName     map[string]*whoServeMockRec
	liveBody   []byte
	liveFields []WhoServeField
	liveOK     bool
	liveUndec  bool

	wholeStream       bool
	streamErr         error
	streamExtraAfter  bool
	onStreamStart     func()
	onStreamBlock     chan struct{}
	compareFn         func(cand *models.Mock) WhoCompareVerdict
	decideFullFn      func(ctx context.Context, full func(func(*models.Mock) bool) (bool, error)) (WhoServeOutcome, *models.Mock, error)
	streamCalls       atomic.Int64
	loadCalls         atomic.Int64
	compareCalls      atomic.Int64
	decideFullCalls   atomic.Int64
	decideFullSawRecs atomic.Int64
}

func newWhoServeTestAdapter(kind models.Kind, shape, form string, recs []*whoServeMockRec) *whoServeTestAdapter {
	byName := make(map[string]*whoServeMockRec, len(recs))
	for _, r := range recs {
		if r != nil && r.mock != nil {
			byName[r.mock.Name] = r
		}
	}
	return &whoServeTestAdapter{
		kind:        kind,
		shapeKey:    shape,
		form:        form,
		prefix:      "body",
		recs:        recs,
		byName:      byName,
		liveOK:      true,
		wholeStream: true,
	}
}

func (a *whoServeTestAdapter) Kind() models.Kind { return a.kind }
func (a *whoServeTestAdapter) ShapeKey() string  { return a.shapeKey }

func (a *whoServeTestAdapter) StreamShape(ctx context.Context, visit func(*models.Mock) bool) (bool, error) {
	a.streamCalls.Add(1)
	if a.onStreamStart != nil {
		a.onStreamStart()
	}
	if a.onStreamBlock != nil {
		select {
		case <-a.onStreamBlock:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	if a.streamErr != nil {
		return false, a.streamErr
	}
	for _, r := range a.recs {
		if ctx != nil && ctx.Err() != nil {
			return false, ctx.Err()
		}
		if !visit(r.mock) {
			if a.streamExtraAfter {
				// Misbehaving stream keeps calling visit after false.
				visit(r.mock)
			}
			return false, nil
		}
	}
	return a.wholeStream, nil
}

func (a *whoServeTestAdapter) ExtractMock(m *models.Mock) WhoServeExtract {
	r := a.byName[m.Name]
	if r == nil {
		return WhoServeExtract{Undecided: true}
	}
	ext := WhoServeExtract{
		JSONPrefix:  a.prefix,
		BareReceipt: r.bareReceipt,
		EarlierTest: r.earlierTest,
		Skip:        r.skip,
		Undecided:   r.undecided,
	}
	if a.form == "json" {
		ext.JSONBody = r.jsonBody
	} else {
		ext.Fields = r.fields
	}
	return ext
}

func (a *whoServeTestAdapter) ExtractLive() (WhoServeExtract, bool) {
	if !a.liveOK {
		return WhoServeExtract{}, false
	}
	ext := WhoServeExtract{
		JSONPrefix: a.prefix,
		Undecided:  a.liveUndec,
	}
	if a.form == "json" {
		ext.JSONBody = a.liveBody
	} else {
		ext.Fields = a.liveFields
	}
	return ext, true
}

func (a *whoServeTestAdapter) LoadByName(ctx context.Context, name string) (*models.Mock, bool, error) {
	a.loadCalls.Add(1)
	if ctx != nil && ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	r := a.byName[name]
	if r == nil {
		return nil, false, nil
	}
	if r.loadErr != nil {
		return nil, false, r.loadErr
	}
	return r.mock, true, nil
}

func (a *whoServeTestAdapter) CompareOne(cand *models.Mock) WhoCompareVerdict {
	a.compareCalls.Add(1)
	if a.compareFn != nil {
		return a.compareFn(cand)
	}
	return WhoCompareServe
}

func (a *whoServeTestAdapter) DecideFull(
	ctx context.Context,
	full func(visit func(*models.Mock) bool) (bool, error),
) (WhoServeOutcome, *models.Mock, error) {
	a.decideFullCalls.Add(1)
	if a.decideFullFn != nil {
		return a.decideFullFn(ctx, full)
	}
	var count int64
	_, err := full(func(_ *models.Mock) bool {
		count++
		return true
	})
	a.decideFullSawRecs.Store(count)
	if err != nil {
		return WhoServeFallthrough, nil, err
	}
	return WhoServeFallthrough, nil, nil
}

type whoServeExtraJSONAdapter struct {
	*whoServeTestAdapter
	recExtra  []WhoServeJSONBody
	liveExtra []WhoServeJSONBody
}

func (a *whoServeExtraJSONAdapter) ExtractMock(m *models.Mock) WhoServeExtract {
	ext := a.whoServeTestAdapter.ExtractMock(m)
	ext.ExtraJSON = a.recExtra
	return ext
}

func (a *whoServeExtraJSONAdapter) ExtractLive() (WhoServeExtract, bool) {
	ext, ok := a.whoServeTestAdapter.ExtractLive()
	ext.ExtraJSON = a.liveExtra
	return ext, ok
}

func makeDualRec(name string, kvs map[string]string, bare bool) *whoServeMockRec {
	raw, _ := json.Marshal(kvs)
	fields := make([]WhoServeField, 0, len(kvs))
	keys := make([]string, 0, len(kvs))
	for k := range kvs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fields = append(fields, WhoServeField{
			Field: "body." + k,
			Value: kvs[k],
		})
	}
	return &whoServeMockRec{
		mock: &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{},
			},
		},
		jsonBody:    raw,
		fields:      fields,
		bareReceipt: bare,
	}
}

func setAdapterLive(a *whoServeTestAdapter, kvs map[string]string) {
	raw, _ := json.Marshal(kvs)
	fields := make([]WhoServeField, 0, len(kvs))
	keys := make([]string, 0, len(kvs))
	for k := range kvs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fields = append(fields, WhoServeField{
			Field: "body." + k,
			Value: kvs[k],
		})
	}
	a.liveBody = raw
	a.liveFields = fields
}

// TestWhoServe_AllCanonicalRows_TwoFormParity exercises Groups A-D (Rows 1-21)
// in BOTH Form A (JSONBody) and Form B (Fields) and asserts identical outcomes.
func TestWhoServe_AllCanonicalRows_TwoFormParity(t *testing.T) {
	forms := []string{"json", "fields"}

	// Row 1: whole=false, err=nil -> Fallthrough, NEVER cached as Complete, NEVER refuses.
	t.Run("Row1_StreamWholeFalseFailOpen", func(t *testing.T) {
		for _, form := range forms {
			db := newWhoServeTestDB()
			db.inboundSet = newWhoServeInbound("stranger@evil.test")
			recs := []*whoServeMockRec{makeDualRec("m-alice", map[string]string{"email": "alice@shop.test"}, true)}
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/orders", form, recs)
			ad.wholeStream = false
			setAdapterLive(ad, map[string]string{"email": "stranger@evil.test"})

			res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
			if res.Outcome != WhoServeFallthrough {
				t.Fatalf("form=%s whole=false must fall through, got %v", form, res.Outcome)
			}
			// Now fix whole=true: partial scan must NOT have poisoned the cache.
			ad.wholeStream = true
			res2 := WhoServe(context.Background(), db, ad, WhoServeOptions{})
			if res2.Outcome != WhoServeRefuse {
				t.Fatalf("form=%s after whole=true recovery want Refuse, got %v", form, res2.Outcome)
			}
		}
	})

	// Row 2: Stream error and transient LoadByName error fail open (never refuse).
	t.Run("Row2_StreamAndLoadErrorFailOpen", func(t *testing.T) {
		for _, form := range forms {
			db := newWhoServeTestDB()
			rec := makeDualRec("m-alice", map[string]string{"email": "alice@shop.test"}, true)
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/orders", form, []*whoServeMockRec{rec})
			ad.streamErr = errors.New("transient disk error")
			setAdapterLive(ad, map[string]string{"email": "stranger@evil.test"})

			res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
			if res.Outcome != WhoServeFallthrough {
				t.Fatalf("form=%s stream error must fall through, got %v", form, res.Outcome)
			}

			// Clear stream error, inject transient LoadByName error for recorded Alice.
			ad.streamErr = nil
			rec.loadErr = errors.New("transient hydrate error")
			setAdapterLive(ad, map[string]string{"email": "alice@shop.test"})
			resLoad := WhoServe(context.Background(), db, ad, WhoServeOptions{})
			if resLoad.Outcome != WhoServeFallthrough {
				t.Fatalf("form=%s LoadByName error must fall through (never refuse), got %v", form, resLoad.Outcome)
			}
			// Clear LoadByName error: warm index serves immediately.
			rec.loadErr = nil
			resOK := WhoServe(context.Background(), db, ad, WhoServeOptions{})
			if resOK.Outcome != WhoServeServe || resOK.Chosen == nil || resOK.Chosen.Name != "m-alice" {
				t.Fatalf("form=%s expected Serve m-alice after transient error clears, got %+v", form, resOK)
			}
		}
	})

	// Row 3: StreamStopsOnVisitorFalse (once builder stops early on cap hit,
	// extra callbacks from a buggy stream are ignored and cap forces Fallthrough).
	t.Run("Row3_StreamStopsOnVisitorFalse", func(t *testing.T) {
		for _, form := range forms {
			db := newWhoServeTestDB()
			// Exceed defaultShapeRefusalMaxUndecided (256) to force early stop.
			recs := make([]*whoServeMockRec, 265)
			for i := range recs {
				r := makeDualRec(fmt.Sprintf("m-u-%03d", i), map[string]string{"email": fmt.Sprintf("u%d@shop.test", i)}, true)
				r.undecided = true
				recs[i] = r
			}
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/cap-stop", form, recs)
			ad.streamExtraAfter = true
			setAdapterLive(ad, map[string]string{"email": "stranger@evil.test"})
			res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
			if res.Outcome != WhoServeFallthrough {
				t.Fatalf("form=%s cap hit must fail open to Fallthrough, got %v", form, res.Outcome)
			}
		}
	})

	// Row 4: Undecided (even when Skip=true) and >4 MiB live payload fail open.
	t.Run("Row4_UndecidedNeverSkippedAndOversizedLiveFailOpen", func(t *testing.T) {
		for _, form := range forms {
			db := newWhoServeTestDB()
			good := makeDualRec("m-alice", map[string]string{"email": "alice@shop.test"}, true)
			corrupt := makeDualRec("m-corrupt", map[string]string{"email": "bob@shop.test"}, true)
			corrupt.undecided = true
			corrupt.skip = true // Undecided MUST win over Skip!
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/orders", form, []*whoServeMockRec{good, corrupt})
			setAdapterLive(ad, map[string]string{"email": "stranger@evil.test"})

			res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
			if res.Outcome != WhoServeFallthrough {
				t.Fatalf("form=%s corrupt/Undecided recording must prevent refusal, got %v", form, res.Outcome)
			}

			// Oversized >4 MiB live JSON body fails open with 0 stream calls.
			db2 := newWhoServeTestDB()
			ad2 := newWhoServeTestAdapter(models.HTTP, "POST:/big", "json", []*whoServeMockRec{good})
			ad2.liveBody = make([]byte, defaultJSONWHOMaxBodyBytes+1)
			resBig := WhoServe(context.Background(), db2, ad2, WhoServeOptions{})
			if resBig.Outcome != WhoServeFallthrough || ad2.streamCalls.Load() != 0 {
				t.Fatalf("oversized live body must fail open before streaming: out=%v streams=%d", resBig.Outcome, ad2.streamCalls.Load())
			}
		}
	})

	// Row 5: Origin.IndexIncomplete / IndexBudgetCapped disables Half 1 refusal.
	t.Run("Row5_IndexIncompleteNeverHardRefuses", func(t *testing.T) {
		for _, form := range forms {
			db := newWhoServeTestDB()
			recs := []*whoServeMockRec{makeDualRec("m-alice", map[string]string{"email": "alice@shop.test"}, true)}
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/orders", form, recs)
			setAdapterLive(ad, map[string]string{"email": "stranger@evil.test"})

			for _, opt := range []WhoServeOptions{
				{Origin: dynamicval.Options{IndexIncomplete: true}},
				{Origin: dynamicval.Options{IndexBudgetCapped: true}},
			} {
				res := WhoServe(context.Background(), db, ad, opt)
				if res.Outcome == WhoServeRefuse {
					t.Fatalf("form=%s incomplete origin index must never hard-refuse", form)
				}
			}
		}
	})

	// Row 6: CacheNamespace isolates models.GENERIC parsers sharing the same ShapeKey.
	t.Run("Row6_CacheNamespaceIsolatesGenericParsers", func(t *testing.T) {
		db := newWhoServeTestDB()
		recA := makeDualRec("mc-alice", map[string]string{"email": "alice@shop.test"}, true)
		recA.mock.Kind = models.GENERIC
		recB := makeDualRec("zk-bob", map[string]string{"email": "bob@shop.test"}, true)
		recB.mock.Kind = models.GENERIC

		adA := newWhoServeTestAdapter(models.GENERIC, "set:/shared-key", "json", []*whoServeMockRec{recA})
		setAdapterLive(adA, map[string]string{"email": "alice@shop.test"})
		resA := WhoServe(context.Background(), db, adA, WhoServeOptions{CacheNamespace: "memcached"})
		if resA.Outcome != WhoServeServe || resA.Chosen.Name != "mc-alice" {
			t.Fatalf("namespace memcached failed: %+v", resA)
		}

		adB := newWhoServeTestAdapter(models.GENERIC, "set:/shared-key", "json", []*whoServeMockRec{recB})
		setAdapterLive(adB, map[string]string{"email": "bob@shop.test"})
		resB := WhoServe(context.Background(), db, adB, WhoServeOptions{CacheNamespace: "zookeeper"})
		if resB.Outcome != WhoServeServe || resB.Chosen.Name != "zk-bob" {
			t.Fatalf("namespace zookeeper collided with memcached: %+v", resB)
		}
	})

	// Row 7 + Row 8: 200 concurrent callers = 1 build, custom keployPIIFields promoted
	// for ALL waiters, and cancelled waiter unblocks without poisoning leader or peers.
	t.Run("Row7_Row8_200CallersSingleBuildAndWaiterCancel", func(t *testing.T) {
		for _, form := range forms {
			db := newWhoServeTestDB()
			db.inboundSet = newWhoServeInbound("cust-stranger-99")
			// Use an unmasked non-standard field ("tag_ref") whose value prefix ("cust-")
			// promotes body.tag_ref inside the immutable *ShapeRefusalIndex so all 199
			// waiters observe recordedWhoFields cleanly with zero waiter poisoning.
			rec := makeDualRec("m-alice", map[string]string{"tag_ref": "cust-alice-01"}, true)

			started := make(chan struct{})
			var startedOnce sync.Once
			release := make(chan struct{})

			const total = 200
			var refused, served, cancelled atomic.Int64
			var sharedStreams atomic.Int64
			var wg sync.WaitGroup

			// Caller 0 is the leader (blocks until started), caller 1 cancels mid-wait,
			// callers 2..199 wait and must all succeed with zero waiter poisoning.
			cancelCtx, cancelWaiter := context.WithCancel(context.Background())

			makeCaller := func(i int) *whoServeTestAdapter {
				ad := newWhoServeTestAdapter(models.HTTP, "POST:/custom-who", form, []*whoServeMockRec{rec})
				ad.onStreamStart = func() {
					sharedStreams.Add(1)
					startedOnce.Do(func() { close(started) })
				}
				ad.onStreamBlock = release
				if i%2 == 0 {
					setAdapterLive(ad, map[string]string{"tag_ref": "cust-alice-01"})
				} else {
					setAdapterLive(ad, map[string]string{"tag_ref": "cust-stranger-99"})
				}
				return ad
			}

			wg.Add(1)
			go func() {
				defer wg.Done()
				res := WhoServe(context.Background(), db, makeCaller(0), WhoServeOptions{})
				if res.Outcome == WhoServeServe && res.Chosen != nil && res.Chosen.Name == "m-alice" {
					served.Add(1)
				}
			}()
			<-started

			// Launch cancelled waiter and confirm it unblocks BEFORE release closes.
			waiterDone := make(chan WhoServeResult, 1)
			go func() {
				waiterDone <- WhoServe(cancelCtx, db, makeCaller(1), WhoServeOptions{})
			}()
			cancelWaiter()
			cRes := <-waiterDone
			if !errors.Is(cRes.Err, context.Canceled) || cRes.Outcome != WhoServeFallthrough {
				t.Fatalf("form=%s cancelled waiter must unblock with context.Canceled, got %+v", form, cRes)
			}
			cancelled.Add(1)

			// Launch 198 peer waiters, then release leader.
			for i := 2; i < total; i++ {
				wg.Add(1)
				idx := i
				go func() {
					defer wg.Done()
					res := WhoServe(context.Background(), db, makeCaller(idx), WhoServeOptions{})
					switch {
					case idx%2 == 0 && res.Outcome == WhoServeServe && res.Chosen != nil && res.Chosen.Name == "m-alice":
						served.Add(1)
					case idx%2 == 1 && res.Outcome == WhoServeRefuse:
						refused.Add(1)
					}
				}()
			}
			close(release)
			wg.Wait()

			if sharedStreams.Load() != 1 {
				t.Fatalf("form=%s want 1 build for 200 callers, got %d", form, sharedStreams.Load())
			}
			if served.Load() != 100 || refused.Load() != 99 || cancelled.Load() != 1 {
				t.Fatalf("form=%s unexpected wave counts: served=%d refused=%d cancelled=%d",
					form, served.Load(), refused.Load(), cancelled.Load())
			}
		}
	})

	// Row 9 + Row 10: >256 distinct shapes eviction, rulesGen bump, set bump, and Close
	// never desync custom non-standard recordedWhoFields promotion or retain stale buckets.
	t.Run("Row9_Row10_Over256EvictionRulesGenSetAndClose", func(t *testing.T) {
		db := newWhoServeTestDB()
		db.inboundSet = newWhoServeInbound("cust-stranger-99", "stranger@evil.test")
		// tag_ref is a non-standard field whose value prefix ("cust-") marks it as WHO.
		rec0 := makeDualRec("m-0", map[string]string{"tag_ref": "cust-alice-01"}, true)
		ad0 := newWhoServeTestAdapter(models.HTTP, "POST:/shape-0", "json", []*whoServeMockRec{rec0})
		setAdapterLive(ad0, map[string]string{"tag_ref": "cust-stranger-99"})
		if res := WhoServe(context.Background(), db, ad0, WhoServeOptions{}); res.Outcome != WhoServeRefuse {
			t.Fatalf("initial recordedWhoFields shape-0 must refuse, got %v", res.Outcome)
		}

		// Evict past 256 buckets.
		for i := 1; i <= 270; i++ {
			r := makeDualRec(fmt.Sprintf("m-%d", i), map[string]string{"email": fmt.Sprintf("u%d@shop.test", i)}, true)
			ad := newWhoServeTestAdapter(models.HTTP, fmt.Sprintf("POST:/shape-%d", i), "json", []*whoServeMockRec{r})
			setAdapterLive(ad, map[string]string{"email": "stranger@evil.test"})
			if res := WhoServe(context.Background(), db, ad, WhoServeOptions{}); res.Outcome != WhoServeRefuse {
				t.Fatalf("shape-%d must refuse, got %v", i, res.Outcome)
			}
		}

		// Re-query shape-0: rebuilds cleanly with recordedWhoFields intact (zero desync).
		if res := WhoServe(context.Background(), db, ad0, WhoServeOptions{}); res.Outcome != WhoServeRefuse {
			t.Fatalf("post-256-eviction shape-0 lost custom WHO promotion: got %v", res.Outcome)
		}

		// Rules change + set bump + Close drop cached entries cleanly.
		models.MockRulesChanged()
		if res := WhoServe(context.Background(), db, ad0, WhoServeOptions{}); res.Outcome != WhoServeRefuse {
			t.Fatalf("post-rulesGen shape-0 must still refuse, got %v", res.Outcome)
		}
		db.bumpSet()
		db.closeStore()
		if st := InspectShapeScanStoreStats(db); st.Buckets != 0 || st.TotalBytes != 0 {
			t.Fatalf("Close did not drop cached WhoServe store: %+v", st)
		}
	})

	// Row 11 + Row 16: Caller 1 UserNoise never poisons Caller 2; wildcards honored identically in Form A & B.
	t.Run("Row11_Row16_UserNoiseIsolationAndWildcards", func(t *testing.T) {
		for _, form := range forms {
			db := newWhoServeTestDB()
			db.inboundSet = newWhoServeInbound("stranger@evil.test")
			recs := []*whoServeMockRec{makeDualRec("m-alice", map[string]string{"email": "alice@shop.test"}, true)}
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/noise", form, recs)
			setAdapterLive(ad, map[string]string{"email": "stranger@evil.test"})

			// Caller 1 marks body.* as UserNoise -> must NOT refuse.
			res1 := WhoServe(context.Background(), db, ad, WhoServeOptions{
				UserNoise: map[string][]string{"body.email": nil},
			})
			if res1.Outcome == WhoServeRefuse {
				t.Fatalf("form=%s UserNoise on body.email must prevent refusal", form)
			}
			// Caller 2 has NO UserNoise -> MUST refuse using the same cached index.
			res2 := WhoServe(context.Background(), db, ad, WhoServeOptions{})
			if res2.Outcome != WhoServeRefuse {
				t.Fatalf("form=%s caller 1 UserNoise poisoned caller 2: got %v", form, res2.Outcome)
			}
		}
	})

	// Row 12 + ZK S6: user.status is NOT falsely WHO; user.id IS WHO.
	t.Run("Row12_UserStatusNotWHO_UserIDIsWHO", func(t *testing.T) {
		for _, form := range forms {
			db := newWhoServeTestDB()
			rec := &whoServeMockRec{
				mock:     &models.Mock{Name: "m-u1", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{}}},
				jsonBody: []byte(`{"user":{"id":"cust-1","status":"active"}}`),
				fields: []WhoServeField{
					{Field: "body.user.id", Value: "cust-1"},
					{Field: "body.user.status", Value: "active"},
				},
				bareReceipt: true,
			}
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/u", form, []*whoServeMockRec{rec})
			ad.liveBody = []byte(`{"user":{"id":"cust-1","status":"archived"}}`)
			ad.liveFields = []WhoServeField{
				{Field: "body.user.id", Value: "cust-1"},
				{Field: "body.user.status", Value: "archived"},
			}
			res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
			if res.Outcome != WhoServeServe || res.Chosen == nil || res.Chosen.Name != "m-u1" {
				t.Fatalf("form=%s user.status change must NOT cause false refusal: got %+v", form, res)
			}
		}
	})

	// Row 14: Unclear/blanked/dropped/Variables/truncated keployPIIFields/unnoised keployRedaction
	// all fail closed (never refuse); IgnoreMockNoise ignores Mock.Noise.
	t.Run("Row14_MaskMetadataAndIgnoreMockNoise", func(t *testing.T) {
		for _, form := range forms {
			for _, tc := range []struct {
				name  string
				setup func(m *models.Mock)
			}{
				{"blanked", func(m *models.Mock) { m.Spec.Metadata[mocknoise.PIIMetadataKey] = mocknoise.PIIBlankedStamp }},
				{"dropped", func(m *models.Mock) { m.Spec.Metadata["keployPIIUnmasked"] = "request-body-unmasked-dropped" }},
				{"variables", func(m *models.Mock) { m.Spec.Variables = models.MockVariables{"email": {}} }},
				{"truncated_pii", func(m *models.Mock) {
					m.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:test"
					m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email, and 3 more"
				}},
				{"unnoised_redaction", func(m *models.Mock) {
					m.Spec.Metadata[mocknoise.RedactionMetadataKey] = "v1"
				}},
				{"legacy_unnoised_pii", func(m *models.Mock) {
					m.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:test"
					m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
				}},
				{"legacy_mixed_pii", func(m *models.Mock) {
					m.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:test"
					m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
					m.Noise = []string{"^secret-only$"}
				}},
			} {
				db := newWhoServeTestDB()
				rec := makeDualRec("m-1", map[string]string{"email": "alice@shop.test"}, true)
				tc.setup(rec.mock)
				ad := newWhoServeTestAdapter(models.HTTP, "POST:/m14-"+tc.name, form, []*whoServeMockRec{rec})
				setAdapterLive(ad, map[string]string{"email": "stranger@evil.test"})
				res := WhoServe(context.Background(), db, ad, WhoServeOptions{
					Origin: dynamicval.Options{PhraseScopeOwner: newWhoServeInbound("stranger@evil.test")},
				})
				if res.Outcome != WhoServeFallthrough {
					t.Fatalf("form=%s case=%s must fail closed to Fallthrough, got %v", form, tc.name, res.Outcome)
				}
			}

			// Bare keployPII HMAC stamp with no keployPIIFields and no dropped part
			// indicates zero masked values and must still refuse strangers.
			dbBare := newWhoServeTestDB()
			dbBare.inboundSet = newWhoServeInbound("stranger@evil.test")
			recBare := makeDualRec("m-bare", map[string]string{"email": "alice@shop.test"}, true)
			recBare.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:test"
			adBare := newWhoServeTestAdapter(models.HTTP, "POST:/m14-bare", form, []*whoServeMockRec{recBare})
			setAdapterLive(adBare, map[string]string{"email": "stranger@evil.test"})
			if res := WhoServe(context.Background(), dbBare, adBare, WhoServeOptions{}); res.Outcome != WhoServeRefuse {
				t.Fatalf("form=%s bare keployPII stamp must still refuse stranger, got %v", form, res.Outcome)
			}
		}

		// IgnoreMockNoise: unanchored Mock.Noise must NOT mask body.email when IgnoreMockNoise=true.
		db := newWhoServeTestDB()
		db.inboundSet = newWhoServeInbound("stranger@evil.test")
		rec := makeDualRec("m-ig", map[string]string{"email": "alice@shop.test"}, true)
		rec.mock.Noise = []string{"alice@shop\\.test"}
		ad := newWhoServeTestAdapter(models.HTTP, "POST:/ig", "json", []*whoServeMockRec{rec})
		setAdapterLive(ad, map[string]string{"email": "stranger@evil.test"})
		res := WhoServe(context.Background(), db, ad, WhoServeOptions{IgnoreMockNoise: true})
		if res.Outcome != WhoServeRefuse {
			t.Fatalf("IgnoreMockNoise=true must ignore unanchored Mock.Noise and refuse stranger, got %v", res.Outcome)
		}
	})

	// Row 15 + Row 17: DeliveredPIIMaskedFakes (literal + composite), RemaskValue, and Inbound exempt.
	t.Run("Row15_Row17_DeliveredFakesRemaskAndInbound", func(t *testing.T) {
		for _, form := range forms {
			// DeliveredFakes exempts delivered fake + composite, still refuses non-fake stranger.
			db := newWhoServeTestDB()
			db.inboundSet = newWhoServeInbound("fake-alice@example.invalid", "user:fake-alice@example.invalid", "stranger@evil.test")
			df := mocknoise.NewDeliveredFakes()
			df.AddLiteral("fake-alice@example.invalid")
			db.fakes = df
			rec := makeDualRec("m-alice", map[string]string{"email": "enc-alice@shop.test"}, true)
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/df", form, []*whoServeMockRec{rec})

			setAdapterLive(ad, map[string]string{"email": "fake-alice@example.invalid"})
			if res := WhoServe(context.Background(), db, ad, WhoServeOptions{}); res.Outcome == WhoServeRefuse {
				t.Fatalf("form=%s delivered fake must never be falsely refused", form)
			}
			setAdapterLive(ad, map[string]string{"email": "user:fake-alice@example.invalid"})
			if res := WhoServe(context.Background(), db, ad, WhoServeOptions{}); res.Outcome == WhoServeRefuse {
				t.Fatalf("form=%s composite delivered fake must never be falsely refused", form)
			}
			setAdapterLive(ad, map[string]string{"email": "stranger@evil.test"})
			if res := WhoServe(context.Background(), db, ad, WhoServeOptions{}); res.Outcome != WhoServeRefuse {
				t.Fatalf("form=%s non-fake stranger must still refuse, got %v", form, res.Outcome)
			}

			// Deterministic RemaskValue: recorded remasked customer narrows & serves in 1 load;
			// never-recorded remasked customer refuses in 0 loads.
			dbR := newWhoServeTestDB()
			dbR.inboundSet = newWhoServeInbound("real-stranger@evil.test")
			adR := newWhoServeTestAdapter(models.HTTP, "POST:/remask", form, []*whoServeMockRec{rec})
			remask := func(_, liveVal string) (string, bool) {
				if strings.HasPrefix(liveVal, "real-") {
					return "enc-" + strings.TrimPrefix(liveVal, "real-"), true
				}
				return "", false
			}
			setAdapterLive(adR, map[string]string{"email": "real-alice@shop.test"})
			resR1 := WhoServe(context.Background(), dbR, adR, WhoServeOptions{RemaskValue: remask})
			if resR1.Outcome != WhoServeServe || resR1.Chosen == nil || resR1.Chosen.Name != "m-alice" || adR.loadCalls.Load() != 1 {
				t.Fatalf("form=%s remasked recorded customer must serve in 1 load: out=%+v loads=%d", form, resR1, adR.loadCalls.Load())
			}
			setAdapterLive(adR, map[string]string{"email": "real-stranger@evil.test"})
			loadsBefore := adR.loadCalls.Load()
			resR2 := WhoServe(context.Background(), dbR, adR, WhoServeOptions{RemaskValue: remask})
			if resR2.Outcome != WhoServeRefuse || adR.loadCalls.Load() != loadsBefore {
				t.Fatalf("form=%s remasked stranger must refuse in 0 loads: out=%+v", form, resR2)
			}

			// Inbound exempt checked BEFORE Who (Row 17).
			dbI := newWhoServeTestDB()
			adI := newWhoServeTestAdapter(models.HTTP, "POST:/inbound", form, []*whoServeMockRec{rec})
			setAdapterLive(adI, map[string]string{"email": "inbound-new@shop.test"})
			h := sha256.Sum256([]byte("enc-alice@shop.test"))
			resI := WhoServe(context.Background(), dbI, adI, WhoServeOptions{
				Origin: dynamicval.Options{
					LookupInboundRecHashes: func(live string) [][32]byte {
						if live == "inbound-new@shop.test" {
							return [][32]byte{h}
						}
						return nil
					},
				},
			})
			if resI.Outcome == WhoServeRefuse {
				t.Fatalf("form=%s inbound-exempt WHO value must never be falsely refused", form)
			}
		}
	})

	// Row 18: Duplicate JSON object keys and >53-bit high-precision numbers
	// never collapse to steal another customer's recording.
	t.Run("Row18_DuplicateJSONKeysAndHighPrecisionNumbers", func(t *testing.T) {
		db := newWhoServeTestDB()
		db.inboundSet = newWhoServeInbound("9007199254740999")
		rec1 := &whoServeMockRec{
			mock:        &models.Mock{Name: "m-hp1", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{}}},
			jsonBody:    []byte(`{"customer_id":9007199254740993,"email":"alice@shop.test"}`),
			bareReceipt: true,
		}
		rec2 := &whoServeMockRec{
			mock:        &models.Mock{Name: "m-hp2", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{}}},
			jsonBody:    []byte(`{"customer_id":9007199254740994,"email":"bob@shop.test"}`),
			bareReceipt: true,
		}
		ad := newWhoServeTestAdapter(models.HTTP, "POST:/hp", "json", []*whoServeMockRec{rec1, rec2})
		// Duplicate JSON key with stranger second value must refuse.
		ad.liveBody = []byte(`{"customer_id":9007199254740993,"customer_id":9007199254740999}`)
		if res := WhoServe(context.Background(), db, ad, WhoServeOptions{}); res.Outcome != WhoServeRefuse {
			t.Fatalf("duplicate JSON key with stranger high-precision id must refuse, got %v", res.Outcome)
		}
		// Exact >53-bit high-precision id narrows to exact owner without float64 collapse.
		ad.liveBody = []byte(`{"customer_id":9007199254740994,"email":"bob@shop.test"}`)
		if res := WhoServe(context.Background(), db, ad, WhoServeOptions{}); res.Outcome != WhoServeServe || res.Chosen == nil || res.Chosen.Name != "m-hp2" {
			t.Fatalf("exact >53-bit id must serve m-hp2, got %+v", res)
		}
	})

	// Row 18b: ExtraJSON (2-JSON-column SQL / multi-arg Redis), InboundOriginOf(unread),
	// and keployPIINoise without active RemaskValue (prevents MySQL B1 false refusal).
	t.Run("Row18b_ExtraJSON_InboundUnread_And_PIINoiseWithoutRemasker", func(t *testing.T) {
		// 1. ExtraJSON: WHO field lives in 2nd JSON column (col2).
		db := newWhoServeTestDB()
		db.inboundSet = newWhoServeInbound("stranger@evil.test")
		rec := &whoServeMockRec{
			mock:        &models.Mock{Name: "m-sql2", Kind: models.MySQL, Spec: models.MockSpec{Metadata: map[string]string{}}},
			jsonBody:    []byte(`{"note":"plain-col1"}`),
			bareReceipt: true,
		}
		ad := &whoServeTestAdapter{
			kind:        models.MySQL,
			shapeKey:    "INSERT:two_json_cols",
			form:        "json",
			prefix:      "col1",
			recs:        []*whoServeMockRec{rec},
			byName:      map[string]*whoServeMockRec{"m-sql2": rec},
			liveOK:      true,
			wholeStream: true,
		}
		// Override via a thin wrapper adapter carrying ExtraJSON.
		extraAd := &whoServeExtraJSONAdapter{
			whoServeTestAdapter: ad,
			recExtra:            []WhoServeJSONBody{{Body: []byte(`{"email":"alice@shop.test"}`), Prefix: "col2"}},
			liveExtra:           []WhoServeJSONBody{{Body: []byte(`{"email":"stranger@evil.test"}`), Prefix: "col2"}},
		}
		ad.liveBody = []byte(`{"note":"plain-col1"}`)
		if res := WhoServe(context.Background(), db, extraAd, WhoServeOptions{}); res.Outcome != WhoServeRefuse {
			t.Fatalf("ExtraJSON col2 stranger email must refuse, got %v", res.Outcome)
		}
		extraAd.liveExtra = []WhoServeJSONBody{{Body: []byte(`{"email":"alice@shop.test"}`), Prefix: "col2"}}
		if res := WhoServe(context.Background(), db, extraAd, WhoServeOptions{}); res.Outcome != WhoServeServe || res.Chosen == nil || res.Chosen.Name != "m-sql2" {
			t.Fatalf("ExtraJSON col2 recorded email must serve m-sql2, got %+v", res)
		}

		// 2. InboundOriginOf(unread=true) on db blocks Half 1 refusal automatically.
		dbUnread := newWhoServeTestDB()
		dbUnread.inboundUnread = true
		recU := makeDualRec("m-u", map[string]string{"email": "alice@shop.test"}, true)
		adU := newWhoServeTestAdapter(models.HTTP, "POST:/unread", "json", []*whoServeMockRec{recU})
		setAdapterLive(adU, map[string]string{"email": "stranger@evil.test"})
		if res := WhoServe(context.Background(), dbUnread, adU, WhoServeOptions{}); res.Outcome == WhoServeRefuse {
			t.Fatalf("InboundOriginOf(unread=true) must block Half 1 refusal")
		}

		// 3. keployPIINoise + Mock.Noise matching masked fake with RemaskValue==nil
		// marks the masked WHO field instead of indexing the fake (prevents MySQL B1).
		dbNoRem := newWhoServeTestDB()
		recM := makeDualRec("m-pii-fake", map[string]string{"email": "enc-alice@shop.test"}, true)
		recM.mock.Noise = []string{"^enc-alice@shop\\.test$"}
		recM.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:test"
		recM.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
		recM.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
		adNoRem := newWhoServeTestAdapter(models.HTTP, "POST:/no-remask", "json", []*whoServeMockRec{recM})
		setAdapterLive(adNoRem, map[string]string{"email": "real-alice@shop.test"})
		if res := WhoServe(context.Background(), dbNoRem, adNoRem, WhoServeOptions{}); res.Outcome == WhoServeRefuse {
			t.Fatalf("keployPIINoise masked WHO without active RemaskValue must NOT falsely refuse real live email")
		}
	})

	// Row 19 + Row 20: Half 2 NEVER passes narrowed slice to DecideFull (DecideFull ALWAYS
	// sees the FULL 50-mock StreamShape), and iterates candidates in canonical order (Row 7).
	t.Run("Row19_Row20_FullListToDecideFullAndCanonicalOrder", func(t *testing.T) {
		for _, form := range forms {
			db := newWhoServeTestDB()
			recs := make([]*whoServeMockRec, 0, 50)
			for i := 0; i < 48; i++ {
				recs = append(recs, makeDualRec(fmt.Sprintf("m-other-%02d", i), map[string]string{
					"email": fmt.Sprintf("other-%02d@shop.test", i),
				}, false))
			}
			recs = append(recs,
				makeDualRec("m-alice-spent", map[string]string{"email": "alice@shop.test"}, true),
				makeDualRec("m-alice-open", map[string]string{"email": "alice@shop.test"}, true),
			)

			// Case A: candidate #1 returns NoMatch (spent), candidate #2 returns Serve -> serves #2 in 2 loads.
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/narrow-order", form, recs)
			setAdapterLive(ad, map[string]string{"email": "alice@shop.test"})
			ad.compareFn = func(cand *models.Mock) WhoCompareVerdict {
				if cand.Name == "m-alice-spent" {
					return WhoCompareNoMatch
				}
				return WhoCompareServe
			}
			res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
			if res.Outcome != WhoServeServe || res.Chosen == nil || res.Chosen.Name != "m-alice-open" {
				t.Fatalf("form=%s want m-alice-open, got %+v", form, res)
			}
			if ad.loadCalls.Load() != 2 || ad.decideFullCalls.Load() != 0 {
				t.Fatalf("form=%s want 2 loads + 0 DecideFull, got loads=%d decideFull=%d", form, ad.loadCalls.Load(), ad.decideFullCalls.Load())
			}

			// Case B: candidate #1 returns NeedFullDecision and #2 returns NoMatch ->
			// DecideFull MUST receive ALL 50 recordings (NEVER the narrowed 2-mock slice!).
			ad.loadCalls.Store(0)
			ad.compareFn = func(cand *models.Mock) WhoCompareVerdict {
				if cand.Name == "m-alice-spent" {
					return WhoCompareNeedFullDecision
				}
				return WhoCompareNoMatch
			}
			resFull := WhoServe(context.Background(), db, ad, WhoServeOptions{})
			if resFull.Outcome != WhoServeFallthrough {
				t.Fatalf("form=%s expected DecideFull Fallthrough, got %v", form, resFull.Outcome)
			}
			if ad.decideFullCalls.Load() != 1 || ad.decideFullSawRecs.Load() != 50 {
				t.Fatalf("form=%s DecideFull MUST receive FULL 50-mock list, got calls=%d saw=%d",
					form, ad.decideFullCalls.Load(), ad.decideFullSawRecs.Load())
			}
		}
	})
}

// TestWhoServe_Row24_AppMadeReplayUUIDNeverFastRefused verifies that
// freshly app-minted UUIDs during this replay are NEVER fast-refused by Half 1
// (even under a complete index with 6 concurrent calls), while inbound-known
// stranger UUIDs ARE refused at Half 1 in 0 loads, and recorded UUIDs serve in 1 load.
func TestWhoServe_Row24_AppMadeReplayUUIDNeverFastRefused(t *testing.T) {
	appMadeUUIDs := []string{
		"f47ac10b-58cc-4372-a567-0e02b2c3d479",
		"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d",
		"6ba7b810-9dad-41d1-80b4-00c04fd430c8",
		"550e8400-e29b-41d4-a716-446655440000",
		"7c9e6679-7425-40de-944b-e07fc1f90ae7",
		"c56a4180-65aa-42ec-a945-5fd21dec0538",
	}
	for _, form := range []string{"json", "fields"} {
		db := newWhoServeTestDB()
		recs := make([]*whoServeMockRec, 6)
		recUUIDs := make(map[string]bool, 6)
		for i := 0; i < 6; i++ {
			cid := fmt.Sprintf("33333333-3333-4333-8333-%012d", i+1)
			recUUIDs[cid] = true
			recs[i] = makeDualRec(fmt.Sprintf("m-app-%02d", i+1), map[string]string{
				"customer_id": cid,
				"request_id":  fmt.Sprintf("11111111-1111-4111-8111-%012d", i+1),
			}, true)
		}

		// 1. 6 concurrent app-made UUID calls (!IsKnownValue && !IsKnownRecordedValue):
		// ZERO Half 1 refusals!
		var wg sync.WaitGroup
		var fastRefused atomic.Int64
		start := make(chan struct{})
		for i := 0; i < 6; i++ {
			wg.Add(1)
			idx := i
			go func() {
				defer wg.Done()
				<-start
				ad := newWhoServeTestAdapter(models.HTTP, "POST:/custuuid", form, recs)
				cid := appMadeUUIDs[idx]
				if idx%2 == 1 {
					cid = "cust-" + cid
				}
				setAdapterLive(ad, map[string]string{
					"customer_id": cid,
					"request_id":  fmt.Sprintf("99999999-9999-4999-8999-%012d", idx+1),
				})
				res := WhoServe(context.Background(), db, ad, WhoServeOptions{
					Origin: dynamicval.Options{
						IsKnownValue:         func(string) bool { return false },
						IsKnownRecordedValue: func(v string) bool { return recUUIDs[v] },
					},
				})
				if res.Outcome == WhoServeRefuse {
					fastRefused.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if fastRefused.Load() > 0 {
			t.Fatalf("form=%s Half 1 refused %d/6 app-made UUID calls", form, fastRefused.Load())
		}

		// 2. Never-recorded UUID that CAME IN on the open test's inbound request
		// MUST be refused by Half 1 with 0 loads!
		inboundStranger := "d9428888-122b-4d1e-88f1-23456789abcd"
		dbIn := newWhoServeTestDB()
		dbIn.inboundSet = newWhoServeInbound(inboundStranger)
		adIn := newWhoServeTestAdapter(models.HTTP, "POST:/custuuid", form, recs)
		setAdapterLive(adIn, map[string]string{
			"customer_id": inboundStranger,
			"request_id":  "99999999-9999-4999-8999-000000000099",
		})
		resIn := WhoServe(context.Background(), dbIn, adIn, WhoServeOptions{
			Origin: dynamicval.Options{
				IsKnownRecordedValue: func(v string) bool { return recUUIDs[v] },
			},
		})
		if resIn.Outcome != WhoServeRefuse || adIn.loadCalls.Load() != 0 {
			t.Fatalf("form=%s inbound stranger UUID must refuse in 0 loads: out=%+v loads=%d", form, resIn, adIn.loadCalls.Load())
		}

		// 3. Recorded UUID narrows & serves in 1 load (even when Origin funcs are nil!).
		adRec := newWhoServeTestAdapter(models.HTTP, "POST:/custuuid", form, recs)
		setAdapterLive(adRec, map[string]string{
			"customer_id": "33333333-3333-4333-8333-000000000003",
			"request_id":  "99999999-9999-4999-8999-000000000003",
		})
		resRec := WhoServe(context.Background(), db, adRec, WhoServeOptions{})
		if resRec.Outcome != WhoServeServe || resRec.Chosen == nil || resRec.Chosen.Name != "m-app-03" || adRec.loadCalls.Load() != 1 {
			t.Fatalf("form=%s recorded UUID must narrow & serve m-app-03 in 1 load: out=%+v loads=%d", form, resRec, adRec.loadCalls.Load())
		}
	}
}

// TestWhoServe_Row22_DifferentialOracleNeverTakesAwayRightAnswer runs 2,000
// randomized scenarios (both Form A and Form B) comparing a parser's full-way
// decision WITHOUT WhoServe vs WITH WhoServe.
func TestWhoServe_Row22_DifferentialOracleNeverTakesAwayRightAnswer(t *testing.T) {
	const seed int64 = 202612302158
	const rounds = 2000
	rng := rand.New(rand.NewSource(seed))

	for round := 0; round < rounds; round++ {
		form := "json"
		if round%2 == 1 {
			form = "fields"
		}
		db := newWhoServeTestDB()
		nRecs := 2 + rng.Intn(6)
		recs := make([]*whoServeMockRec, nRecs)
		recByCust := make(map[string]*whoServeMockRec, nRecs)
		recUUIDSet := make(map[string]bool, nRecs)
		for i := 0; i < nRecs; i++ {
			cid := fmt.Sprintf("33333333-3333-4333-8333-%012d", i+1)
			email := fmt.Sprintf("c%d@shop.test", i+1)
			recUUIDSet[cid] = true
			r := makeDualRec(fmt.Sprintf("r-%d", i), map[string]string{
				"customer_id": cid,
				"email":       email,
				"request_id":  fmt.Sprintf("11111111-1111-4111-8111-%012d", i+1),
			}, true)
			recs[i] = r
			recByCust[cid] = r
		}

		// Pick live case: recorded customer, app-made fresh UUID, inbound stranger, or email stranger.
		var liveCID, liveEmail string
		var inboundKnown bool
		switch rng.Intn(4) {
		case 0: // Recorded customer
			k := rng.Intn(nRecs)
			liveCID = fmt.Sprintf("33333333-3333-4333-8333-%012d", k+1)
			liveEmail = fmt.Sprintf("c%d@shop.test", k+1)
		case 1: // App-made fresh UUID in customer_id + recorded email
			k := rng.Intn(nRecs)
			liveCID = fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012d", round+1)
			liveEmail = fmt.Sprintf("c%d@shop.test", k+1)
		case 2: // Inbound-known never-recorded stranger UUID
			liveCID = fmt.Sprintf("bbbbbbbb-bbbb-4bbb-8bbb-%012d", round+1)
			liveEmail = fmt.Sprintf("stranger-%d@evil.test", round+1)
			inboundKnown = true
		case 3: // Never-recorded email stranger
			k := rng.Intn(nRecs)
			liveCID = fmt.Sprintf("33333333-3333-4333-8333-%012d", k+1)
			liveEmail = fmt.Sprintf("stranger-%d@evil.test", round+1)
		}

		// Reference full-way decision WITHOUT WhoServe.
		fullWayServe := func() (bool, string) {
			for _, r := range recs {
				var m map[string]string
				_ = json.Unmarshal(r.jsonBody, &m)
				emailOK := m["email"] == liveEmail
				cidOK := m["customer_id"] == liveCID || (!inboundKnown && !recUUIDSet[liveCID] && dynamicval.IsUUID(liveCID))
				if emailOK && cidOK {
					return true, r.mock.Name
				}
			}
			return false, ""
		}

		wantServed, wantName := fullWayServe()

		ad := newWhoServeTestAdapter(models.HTTP, fmt.Sprintf("POST:/diff-%d", round), form, recs)
		setAdapterLive(ad, map[string]string{
			"customer_id": liveCID,
			"email":       liveEmail,
			"request_id":  fmt.Sprintf("99999999-9999-4999-8999-%012d", round+1),
		})
		ad.compareFn = func(cand *models.Mock) WhoCompareVerdict {
			r := ad.byName[cand.Name]
			var m map[string]string
			_ = json.Unmarshal(r.jsonBody, &m)
			emailOK := m["email"] == liveEmail
			cidOK := m["customer_id"] == liveCID || (!inboundKnown && !recUUIDSet[liveCID] && dynamicval.IsUUID(liveCID))
			if emailOK && cidOK {
				return WhoCompareServe
			}
			return WhoCompareNoMatch
		}

		var diffInbound *dynamicval.KnownSet
		if inboundKnown {
			diffInbound = newWhoServeInbound(liveCID, liveEmail)
		} else {
			diffInbound = newWhoServeInbound(liveEmail)
		}
		db.inboundSet = diffInbound
		res := WhoServe(context.Background(), db, ad, WhoServeOptions{
			Origin: dynamicval.Options{
				IsKnownRecordedValue: func(v string) bool { return recUUIDSet[v] },
			},
		})

		gotServed := false
		gotName := ""
		switch res.Outcome {
		case WhoServeServe:
			gotServed = true
			gotName = res.Chosen.Name
		case WhoServeRefuse:
			gotServed = false
		case WhoServeFallthrough:
			gotServed, gotName = fullWayServe()
		}

		if wantServed && (!gotServed || gotName != wantName) {
			t.Fatalf("round=%d form=%s WhoServe TOOK AWAY right answer %q: got served=%v name=%q outcome=%v",
				round, form, wantName, gotServed, gotName, res.Outcome)
		}
		if !wantServed && gotServed {
			t.Fatalf("round=%d form=%s WhoServe served wrong mock %q when full-way refused", round, form, gotName)
		}
		if !wantServed && res.Outcome == WhoServeRefuse && ad.loadCalls.Load() != 0 {
			t.Fatalf("round=%d form=%s Half 1 refused with %d loads (want 0)", round, form, ad.loadCalls.Load())
		}
	}
}

// TestWhoServe_Row23_Scale200Callers30kRecordings verifies scale and memory bounds:
// 200 concurrent callers over 30,000 recordings under -race:
//   - exactly 1 index build
//   - 0 loads per refused call
//   - <= 1 load per answered call (unique-customer 30k set)
//   - 0 copies of the 30,000-recording list per caller
func TestWhoServe_Row23_Scale200Callers30kRecordings(t *testing.T) {
	const totalRecs = 30000
	const totalCallers = 200

	recs := make([]*whoServeMockRec, totalRecs)
	byName := make(map[string]*whoServeMockRec, totalRecs)
	for i := 0; i < totalRecs; i++ {
		name := fmt.Sprintf("rec-%05d", i)
		email := fmt.Sprintf("cust-%05d@shop.test", i)
		r := &whoServeMockRec{
			mock: &models.Mock{
				Name: name,
				Kind: models.HTTP,
			},
			jsonBody:    []byte(fmt.Sprintf(`{"email":%q,"request_id":"11111111-1111-4111-8111-%012d"}`, email, i)),
			bareReceipt: true,
		}
		recs[i] = r
		byName[name] = r
	}

	db := newWhoServeTestDB()
	var (
		totalBuilds   atomic.Int64
		refusedLoads  atomic.Int64
		answeredLoads atomic.Int64
		refusedCount  atomic.Int64
		answeredCount atomic.Int64
		wg            sync.WaitGroup
	)
	start := make(chan struct{})

	for i := 0; i < totalCallers; i++ {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			<-start
			ad := &whoServeTestAdapter{
				kind:        models.HTTP,
				shapeKey:    "POST:/scale-30k",
				form:        "json",
				prefix:      "body",
				recs:        recs,
				byName:      byName,
				liveOK:      true,
				wholeStream: true,
				onStreamStart: func() {
					totalBuilds.Add(1)
				},
			}
			wantRefuse := idx%2 == 0
			var callerInbound *dynamicval.KnownSet
			if wantRefuse {
				stranger := fmt.Sprintf("stranger-%05d@evil.test", idx)
				ad.liveBody = []byte(fmt.Sprintf(`{"email":%q,"request_id":"99999999-9999-4999-8999-%012d"}`, stranger, idx))
				callerInbound = newWhoServeInbound(stranger)
			} else {
				target := (idx * 137) % totalRecs
				cust := fmt.Sprintf("cust-%05d@shop.test", target)
				ad.liveBody = []byte(fmt.Sprintf(`{"email":%q,"request_id":"99999999-9999-4999-8999-%012d"}`, cust, idx))
				callerInbound = newWhoServeInbound(cust)
			}
			res := WhoServe(context.Background(), db, ad, WhoServeOptions{
				Origin: dynamicval.Options{PhraseScopeOwner: callerInbound},
			})
			if wantRefuse {
				if res.Outcome != WhoServeRefuse {
					t.Errorf("caller %d: want Refuse, got %v", idx, res.Outcome)
					return
				}
				refusedCount.Add(1)
				refusedLoads.Add(ad.loadCalls.Load())
			} else {
				wantName := fmt.Sprintf("rec-%05d", (idx*137)%totalRecs)
				if res.Outcome != WhoServeServe || res.Chosen == nil || res.Chosen.Name != wantName {
					t.Errorf("caller %d: want Serve %s, got %+v", idx, wantName, res)
					return
				}
				answeredCount.Add(1)
				answeredLoads.Add(ad.loadCalls.Load())
			}
		}()
	}
	close(start)
	wg.Wait()

	if totalBuilds.Load() != 1 {
		t.Fatalf("200 callers over 30k recordings did %d builds (want 1)", totalBuilds.Load())
	}
	if refusedCount.Load() != 100 || answeredCount.Load() != 100 {
		t.Fatalf("unexpected counts: refused=%d answered=%d", refusedCount.Load(), answeredCount.Load())
	}
	if refusedLoads.Load() != 0 {
		t.Fatalf("100 refused calls performed %d loads (want 0)", refusedLoads.Load())
	}
	if answeredLoads.Load() != 100 {
		t.Fatalf("100 answered calls performed %d loads (want <=100, 1 per call)", answeredLoads.Load())
	}

	// Prove zero per-caller copy of the 30,000-recording list on warm calls.
	const warmN = 50
	var mBefore, mAfter runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&mBefore)
	for i := 0; i < warmN; i++ {
		ad := &whoServeTestAdapter{
			kind:        models.HTTP,
			shapeKey:    "POST:/scale-30k",
			form:        "json",
			prefix:      "body",
			recs:        recs,
			byName:      byName,
			liveOK:      true,
			wholeStream: true,
			liveBody:    []byte(fmt.Sprintf(`{"email":"cust-%05d@shop.test","request_id":"99999999-9999-4999-8999-%012d"}`, i, i)),
		}
		res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
		if res.Outcome != WhoServeServe || ad.loadCalls.Load() != 1 {
			t.Fatalf("warm call %d failed: out=%v loads=%d", i, res.Outcome, ad.loadCalls.Load())
		}
	}
	runtime.ReadMemStats(&mAfter)
	bytesPerCall := int64(mAfter.TotalAlloc-mBefore.TotalAlloc) / warmN
	// A copy of 30,000 pointers alone is 240 KiB; warm WhoServe must stay far below 64 KiB/call.
	if bytesPerCall > 64<<10 {
		t.Fatalf("warm WhoServe over 30k recordings allocated %d B/call (limit 65536 B/call)", bytesPerCall)
	}
	t.Logf("Row23 200c x 30k PASS: builds=%d refused=%d(loads=%d) answered=%d(loads=%d) warmBytesPerCall=%d",
		totalBuilds.Load(), refusedCount.Load(), refusedLoads.Load(), answeredCount.Load(), answeredLoads.Load(), bytesPerCall)
}

// TestWhoServe_Row25_LearnedMarkOnEvery30kRecordingStill1BuildAnd1Load proves
// that a learned ReqBodyNoise mark on EVERY recording only removes its own
// place from the index (keeping other WHO places O(1)-indexed so 200 callers
// over 30,000 recordings still perform 1 build, 0 loads/refused, <=1 load/answered),
// while an empty ReqBodyNoise key fails closed.
func TestWhoServe_Row25_LearnedMarkOnEvery30kRecordingStill1BuildAnd1Load(t *testing.T) {
	// Empty ReqBodyNoise key ("") must fail closed (never silently dropped).
	for _, form := range []string{"json", "fields"} {
		dbEmpty := newWhoServeTestDB()
		recEmpty := makeDualRec("m-empty-mark", map[string]string{"email": "alice@shop.test"}, true)
		recEmpty.mock.Spec.ReqBodyNoise = map[string][]string{"": nil}
		adEmpty := newWhoServeTestAdapter(models.HTTP, "POST:/empty-reqnoise", form, []*whoServeMockRec{recEmpty})
		setAdapterLive(adEmpty, map[string]string{"email": "stranger@evil.test"})
		if res := WhoServe(context.Background(), dbEmpty, adEmpty, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
			t.Fatalf("form=%s empty ReqBodyNoise key must fail closed to Fallthrough, got %v", form, res.Outcome)
		}
	}

	// Both Form A (JSONBody) and Form B (Fields): one learned ReqBodyNoise mark
	// ("body.request_id") on EVERY recording keeps "body.email" indexed.
	for _, form := range []string{"json", "fields"} {
		const totalRecs = 30000
		const totalCallers = 200
		learnedMark := map[string][]string{"body.request_id": nil}

		recs := make([]*whoServeMockRec, totalRecs)
		byName := make(map[string]*whoServeMockRec, totalRecs)
		for i := 0; i < totalRecs; i++ {
			name := fmt.Sprintf("lm-%05d", i)
			email := fmt.Sprintf("cust-%05d@shop.test", i)
			reqID := fmt.Sprintf("req-%05d", i)
			r := &whoServeMockRec{
				mock: &models.Mock{
					Name: name,
					Kind: models.HTTP,
					Spec: models.MockSpec{
						ReqBodyNoise: learnedMark,
					},
				},
				bareReceipt: true,
			}
			if form == "json" {
				r.jsonBody = []byte(fmt.Sprintf(`{"email":%q,"request_id":%q}`, email, reqID))
			} else {
				r.fields = []WhoServeField{
					{Field: "body.email", Value: email},
					{Field: "body.request_id", Value: reqID},
				}
			}
			recs[i] = r
			byName[name] = r
		}

		db := newWhoServeTestDB()
		var (
			totalBuilds   atomic.Int64
			refusedLoads  atomic.Int64
			answeredLoads atomic.Int64
			refusedCount  atomic.Int64
			answeredCount atomic.Int64
			wg            sync.WaitGroup
		)
		start := make(chan struct{})

		for i := 0; i < totalCallers; i++ {
			wg.Add(1)
			idx := i
			go func() {
				defer wg.Done()
				<-start
				ad := &whoServeTestAdapter{
					kind:        models.HTTP,
					shapeKey:    "POST:/learned-mark-30k-" + form,
					form:        form,
					prefix:      "body",
					recs:        recs,
					byName:      byName,
					liveOK:      true,
					wholeStream: true,
					onStreamStart: func() {
						totalBuilds.Add(1)
					},
				}
				wantRefuse := idx%2 == 0
				var email string
				if wantRefuse {
					email = fmt.Sprintf("stranger-%05d@evil.test", idx)
				} else {
					email = fmt.Sprintf("cust-%05d@shop.test", (idx*137)%totalRecs)
				}
				reqID := fmt.Sprintf("live-req-%05d", idx)
				if form == "json" {
					ad.liveBody = []byte(fmt.Sprintf(`{"email":%q,"request_id":%q}`, email, reqID))
				} else {
					ad.liveFields = []WhoServeField{
						{Field: "body.email", Value: email},
						{Field: "body.request_id", Value: reqID},
					}
				}
				res := WhoServe(context.Background(), db, ad, WhoServeOptions{
					Origin: dynamicval.Options{PhraseScopeOwner: newWhoServeInbound(email)},
				})
				if wantRefuse {
					if res.Outcome != WhoServeRefuse {
						t.Errorf("form=%s caller %d: want Refuse, got %v", form, idx, res.Outcome)
						return
					}
					refusedCount.Add(1)
					refusedLoads.Add(ad.loadCalls.Load())
				} else {
					wantName := fmt.Sprintf("lm-%05d", (idx*137)%totalRecs)
					if res.Outcome != WhoServeServe || res.Chosen == nil || res.Chosen.Name != wantName {
						t.Errorf("form=%s caller %d: want Serve %s, got %+v", form, idx, wantName, res)
						return
					}
					answeredCount.Add(1)
					answeredLoads.Add(ad.loadCalls.Load())
				}
			}()
		}
		close(start)
		wg.Wait()

		if totalBuilds.Load() != 1 {
			t.Fatalf("form=%s learned-mark 30k did %d builds (want 1)", form, totalBuilds.Load())
		}
		if refusedCount.Load() != 100 || answeredCount.Load() != 100 {
			t.Fatalf("form=%s unexpected counts: refused=%d answered=%d", form, refusedCount.Load(), answeredCount.Load())
		}
		if refusedLoads.Load() != 0 {
			t.Fatalf("form=%s 100 refused calls performed %d loads (want 0)", form, refusedLoads.Load())
		}
		if answeredLoads.Load() != 100 {
			t.Fatalf("form=%s 100 answered calls performed %d loads (want 100)", form, answeredLoads.Load())
		}
		t.Logf("Row25 form=%s learned-mark 200c x 30k PASS: builds=%d refused=%d(loads=%d) answered=%d(loads=%d)",
			form, totalBuilds.Load(), refusedCount.Load(), refusedLoads.Load(), answeredCount.Load(), answeredLoads.Load())
	}
}

// TestWhoServe_Row26_OneMaskedOrCutWHOValueGivesNoOpinion proves in BOTH Form A
// (JSON) and Form B (Fields) that "this customer was never recorded" may only
// be said when EVERY recorded WHO value of the shape can be read. One masked or
// cut WHO value in the shape = the driver has no opinion (WhoServeFallthrough)
// so the call goes the way before and NEVER loses a right answer for a recorded
// masked customer (1 or 200 callers, with or without RemaskValue). Meanwhile
// response-only PII, uncompared non-WHO header PII, and non-WHO rotated nonces
// / learned marks keep readable request WHO values indexed.
func TestWhoServe_Row26_OneMaskedOrCutWHOValueGivesNoOpinion(t *testing.T) {
	forms := []string{"json", "fields"}

	for _, form := range forms {
		// 1. Recorded masked customer (1 caller & 200 concurrent callers, simulating
		// Aerospike/Couchbase/Memcached/ZooKeeper/Pulsar/Generic vmailw-/vmail-/custq1mail-):
		// keployPII + keployPIIFields + keployPIINoise + Mock.Noise on email
		// -> masked email compares via stand-in (with RemaskValue) and clear
		// sibling customer_id stays indexed (both with and without RemaskValue),
		// so recorded masked customers SERVE in 1 load (NEVER falsely refused),
		// with 1 index build across 200 callers!
		dbWave := newWhoServeTestDB()
		const nRecs = 200
		recs := make([]*whoServeMockRec, nRecs)
		byName := make(map[string]*whoServeMockRec, nRecs)
		for i := 0; i < nRecs; i++ {
			name := fmt.Sprintf("vmail-%03d", i)
			fakeEmail := fmt.Sprintf("fake-%03d@example.invalid", i)
			custID := fmt.Sprintf("cust-%03d", i)
			r := makeDualRec(name, map[string]string{
				"email":       fakeEmail,
				"customer_id": custID,
			}, true)
			r.mock.Noise = []string{fmt.Sprintf("^fake-%03d@example\\.invalid$", i)}
			r.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:test"
			r.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
			r.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
			recs[i] = r
			byName[name] = r
		}
		var builds atomic.Int64
		var served atomic.Int64
		remask := func(_, liveVal string) (string, bool) {
			if strings.HasPrefix(liveVal, "real-") && strings.HasSuffix(liveVal, "@shop.test") {
				mid := strings.TrimSuffix(strings.TrimPrefix(liveVal, "real-"), "@shop.test")
				return "fake-" + mid + "@example.invalid", true
			}
			return liveVal, false
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for c := 0; c < nRecs; c++ {
			c := c
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				ad := &whoServeTestAdapter{
					kind:          models.HTTP,
					shapeKey:      "POST:/vmailw-masked-" + form,
					form:          form,
					prefix:        "body",
					recs:          recs,
					byName:        byName,
					liveOK:        true,
					wholeStream:   true,
					onStreamStart: func() { builds.Add(1) },
				}
				setAdapterLive(ad, map[string]string{
					"email":       fmt.Sprintf("real-%03d@shop.test", c),
					"customer_id": fmt.Sprintf("cust-%03d", c),
				})
				opts := WhoServeOptions{}
				if c%2 == 0 {
					opts.RemaskValue = remask
				}
				res := WhoServe(context.Background(), dbWave, ad, opts)
				wantName := fmt.Sprintf("vmail-%03d", c)
				if res.Outcome != WhoServeServe || res.Chosen == nil || res.Chosen.Name != wantName || ad.loadCalls.Load() != 1 {
					t.Errorf("form=%s caller=%d masked recorded customer got %+v (loads=%d), want Serve %s in 1 load",
						form, c, res, ad.loadCalls.Load(), wantName)
				} else {
					served.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if served.Load() != nRecs {
			t.Fatalf("form=%s want %d serves for masked wave, got %d", form, nRecs, served.Load())
		}
		if builds.Load() != 1 {
			t.Fatalf("form=%s masked wave rebuilt per caller: builds=%d (want 1 across both RemaskValue nil/non-nil)", form, builds.Load())
		}

		// 2. Single masked/redacted/cut/marked WHO recording among 20 unmasked recordings
		// -> driver has NO OPINION (WhoServeFallthrough, never refuses).
		for _, tc := range []struct {
			name string
			make func() *whoServeMockRec
		}{
			{
				name: "one_pii_masked_rec",
				make: func() *whoServeMockRec {
					r := makeDualRec("m-bad", map[string]string{"email": "fake-99@example.invalid"}, true)
					r.mock.Noise = []string{"^fake-99@example\\.invalid$"}
					r.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:test"
					r.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
					r.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
					return r
				},
			},
			{
				name: "one_noise_masked_value_who",
				make: func() *whoServeMockRec {
					r := makeDualRec("m-bad", map[string]string{"note": "cust-99"}, true)
					r.mock.Noise = []string{"^cust-99$"}
					return r
				},
			},
			{
				name: "one_redacted_who_placeholder",
				make: func() *whoServeMockRec {
					return makeDualRec("m-bad", map[string]string{"email": "[REDACTED]"}, true)
				},
			},
			{
				name: "one_cut_oversized_who",
				make: func() *whoServeMockRec {
					return makeDualRec("m-bad", map[string]string{"email": strings.Repeat("a", 5000) + "@shop.test"}, true)
				},
			},
			{
				name: "one_req_body_noise_on_who",
				make: func() *whoServeMockRec {
					r := makeDualRec("m-bad", map[string]string{"email": "alice@shop.test"}, true)
					r.mock.Spec.ReqBodyNoise = map[string][]string{"body.email": nil}
					return r
				},
			},
			{
				name: "one_req_body_noise_on_value_shaped_who",
				make: func() *whoServeMockRec {
					r := makeDualRec("m-bad", map[string]string{"note": "cust-alice-01"}, true)
					r.mock.Spec.ReqBodyNoise = map[string][]string{"body.note": nil}
					return r
				},
			},
		} {
			db := newWhoServeTestDB()
			mix := make([]*whoServeMockRec, 0, 21)
			for i := 0; i < 20; i++ {
				mix = append(mix, makeDualRec(fmt.Sprintf("m-ok-%02d", i), map[string]string{
					"email": fmt.Sprintf("u%02d@shop.test", i),
				}, true))
			}
			mix = append(mix, tc.make())
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/mix-"+tc.name, form, mix)
			setAdapterLive(ad, map[string]string{"email": "stranger@evil.test"})
			if res := WhoServe(context.Background(), db, ad, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
				t.Fatalf("form=%s case=%s must give no opinion (Fallthrough), got %v", form, tc.name, res.Outcome)
			}
		}

		// 3. Control: response-only PII + uncompared non-WHO header PII + non-WHO
		// rotated nonce in Mock.Noise + non-WHO learned ReqBodyNoise on body.trace_id
		// -> EVERY recorded request WHO value IS readable -> stranger STILL refuses in 0 loads.
		dbCtrl := newWhoServeTestDB()
		dbCtrl.inboundSet = newWhoServeInbound("stranger@evil.test")
		recCtrl := makeDualRec("m-ctrl", map[string]string{
			"email":    "alice@shop.test",
			"nonce":    "rot-nonce-1",
			"trace_id": "trace-001",
		}, true)
		recCtrl.mock.Noise = []string{"^rot-nonce-1$", "^fake-resp@example\\.invalid$"}
		recCtrl.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:test"
		recCtrl.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: response.body.email"
		recCtrl.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
		recCtrl.mock.Spec.ReqBodyNoise = map[string][]string{"body.trace_id": nil}
		adCtrl := newWhoServeTestAdapter(models.HTTP, "POST:/ctrl-readable", form, []*whoServeMockRec{recCtrl})
		setAdapterLive(adCtrl, map[string]string{
			"email":    "stranger@evil.test",
			"nonce":    "rot-nonce-2",
			"trace_id": "trace-999",
		})
		if res := WhoServe(context.Background(), dbCtrl, adCtrl, WhoServeOptions{}); res.Outcome != WhoServeRefuse || adCtrl.loadCalls.Load() != 0 {
			t.Fatalf("form=%s readable WHO control must refuse stranger in 0 loads: out=%+v loads=%d", form, res, adCtrl.loadCalls.Load())
		}
		setAdapterLive(adCtrl, map[string]string{
			"email":    "alice@shop.test",
			"nonce":    "rot-nonce-2",
			"trace_id": "trace-999",
		})
		if res := WhoServe(context.Background(), dbCtrl, adCtrl, WhoServeOptions{}); res.Outcome != WhoServeServe || res.Chosen == nil || res.Chosen.Name != "m-ctrl" || adCtrl.loadCalls.Load() != 1 {
			t.Fatalf("form=%s readable WHO control must serve alice in 1 load: out=%+v loads=%d", form, res, adCtrl.loadCalls.Load())
		}
	}

	// 4. Form A cut (>defaultJSONWHOMaxValuesPerPlace=64 values in one WHO array = placeOverflow)
	// must give no opinion.
	dbOv := newWhoServeTestDB()
	var ovBuf strings.Builder
	ovBuf.WriteString(`{"emails":[`)
	for i := 0; i <= defaultJSONWHOMaxValuesPerPlace; i++ {
		if i > 0 {
			ovBuf.WriteByte(',')
		}
		fmt.Fprintf(&ovBuf, `"a%03d@s.test"`, i)
	}
	ovBuf.WriteString(`]}`)
	recOv := &whoServeMockRec{
		mock:        &models.Mock{Name: "m-ov", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{}}},
		jsonBody:    []byte(ovBuf.String()),
		bareReceipt: true,
	}
	adOv := newWhoServeTestAdapter(models.HTTP, "POST:/who-overflow", "json", []*whoServeMockRec{recOv})
	adOv.liveBody = []byte(`{"emails":["stranger@evil.test"]}`)
	if res := WhoServe(context.Background(), dbOv, adOv, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
		t.Fatalf("cut >%d WHO array overflow must give no opinion (Fallthrough), got %v", defaultJSONWHOMaxValuesPerPlace, res.Outcome)
	}
}

// TestWhoServe_R4_LaterPauseOnlyCustomerRefusedIn1Load verifies that when EVERY
// narrowed recording of a customer lies in a later pause (CompareOne returns
// WhoCompareOutOfWindow), WhoServe refuses at once in 1 load (never serving a
// later-pause recording early and never falling through to a full-shape walk).
func TestWhoServe_R4_LaterPauseOnlyCustomerRefusedIn1Load(t *testing.T) {
	for _, form := range []string{"json", "fields"} {
		// 1. Between tests with recorder keployPIIFields mark (clear & masked stand-in):
		// 133 customers recorded only in later pause -> each refused in 1 load (0 DecideFull).
		db := newWhoServeTestDB()
		recs := make([]*whoServeMockRec, 0, 200)
		for i := 0; i < 67; i++ {
			r := makeDualRec(fmt.Sprintf("m-p1-%03d", i), map[string]string{
				"email": fmt.Sprintf("cur-%03d@shop.test", i),
			}, true)
			r.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
			recs = append(recs, r)
		}
		for i := 0; i < 133; i++ {
			r := makeDualRec(fmt.Sprintf("m-p9-%03d", i), map[string]string{
				"email": fmt.Sprintf("later-%03d@shop.test", i),
			}, true)
			r.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
			recs = append(recs, r)
		}
		for i := 0; i < 133; i++ {
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/later-pause-"+form, form, recs)
			ad.compareFn = func(cand *models.Mock) WhoCompareVerdict {
				if strings.HasPrefix(cand.Name, "m-p9-") {
					return WhoCompareOutOfWindow
				}
				return WhoCompareServe
			}
			setAdapterLive(ad, map[string]string{"email": fmt.Sprintf("later-%03d@shop.test", i)})
			res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
			if res.Outcome != WhoServeRefuse || ad.loadCalls.Load() != 1 || ad.decideFullCalls.Load() != 0 {
				t.Fatalf("form=%s later-pause cust %d want Refuse in 1 load (0 DecideFull), got out=%+v loads=%d full=%d",
					form, i, res, ad.loadCalls.Load(), ad.decideFullCalls.Load())
			}
		}

		// 2. Open test (inbound origin, no keployPIIFields): customer only in later pause
		// -> refused at once in 1 load.
		dbOpen := newWhoServeTestDB()
		dbOpen.inboundSet = newWhoServeInbound("later-open@shop.test")
		recLater := makeDualRec("m-p9-open", map[string]string{"email": "later-open@shop.test"}, true)
		adOpen := newWhoServeTestAdapter(models.HTTP, "POST:/later-open-"+form, form, []*whoServeMockRec{recLater})
		adOpen.compareFn = func(*models.Mock) WhoCompareVerdict { return WhoCompareOutOfWindow }
		setAdapterLive(adOpen, map[string]string{"email": "later-open@shop.test"})
		if res := WhoServe(context.Background(), dbOpen, adOpen, WhoServeOptions{}); res.Outcome != WhoServeRefuse || adOpen.loadCalls.Load() != 1 {
			t.Fatalf("form=%s open-test later-pause cust want Refuse in 1 load, got out=%+v loads=%d", form, res, adOpen.loadCalls.Load())
		}

		// 3. Mixed customer (1 later pause + 1 current pause): NEVER serves later pause
		// early; skips OutOfWindow and serves current-pause candidate in 2 loads.
		dbMix := newWhoServeTestDB()
		rLater := makeDualRec("m-p9-mix", map[string]string{"email": "alice@shop.test"}, true)
		rLater.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
		rCur := makeDualRec("m-p1-mix", map[string]string{"email": "alice@shop.test"}, true)
		rCur.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
		adMix := newWhoServeTestAdapter(models.HTTP, "POST:/later-mix-"+form, form, []*whoServeMockRec{rLater, rCur})
		adMix.compareFn = func(cand *models.Mock) WhoCompareVerdict {
			if cand.Name == "m-p9-mix" {
				return WhoCompareOutOfWindow
			}
			return WhoCompareServe
		}
		setAdapterLive(adMix, map[string]string{"email": "alice@shop.test"})
		resMix := WhoServe(context.Background(), dbMix, adMix, WhoServeOptions{})
		if resMix.Outcome != WhoServeServe || resMix.Chosen == nil || resMix.Chosen.Name != "m-p1-mix" || adMix.loadCalls.Load() != 2 {
			t.Fatalf("form=%s mixed later+current must skip later and serve m-p1-mix in 2 loads, got out=%+v loads=%d",
				form, resMix, adMix.loadCalls.Load())
		}

		// 4. Between tests on an UNMARKED place (no keployPIIFields): gives no opinion
		// (WhoServeFallthrough) even when candidate is OutOfWindow.
		dbUnm := newWhoServeTestDB()
		rUnm := makeDualRec("m-p9-unmarked", map[string]string{"email": "unmarked@shop.test"}, true)
		adUnm := newWhoServeTestAdapter(models.HTTP, "POST:/later-unmarked-"+form, form, []*whoServeMockRec{rUnm})
		adUnm.compareFn = func(*models.Mock) WhoCompareVerdict { return WhoCompareOutOfWindow }
		setAdapterLive(adUnm, map[string]string{"email": "unmarked@shop.test"})
		if res := WhoServe(context.Background(), dbUnm, adUnm, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
			t.Fatalf("form=%s unmarked between-tests later-pause must fall through, got %v", form, res.Outcome)
		}
	}
}
