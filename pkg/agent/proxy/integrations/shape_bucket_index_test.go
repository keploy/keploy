package integrations

import (
	"context"
	"fmt"
	"math/rand"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

// shapeBucketTestDB is a minimal in-package MockMemDb supporting Keep,
// WhenRestaged, RecordedSetGen, StructuralStagingGeneration,
// OutsidePoolStructuralRevision, CurrentPauseIndex, SequenceView,
// DynamicScopeKey, and WindowBackstop/WindowOffHeapPartitionedStreamer with
// exact atomic load counters (Condition f).
type shapeBucketTestDB struct {
	MockMemDb
	mu           sync.Mutex
	kept         map[any]any
	restageHooks map[any]func()
	recGen       uint64
	stageGen     uint64
	outRev       uint64
	curPause     int
	hasPause     bool
	sched        *models.WindowSchedule
	openTest     string
	outsideView  bool
	beforeFirst  bool
	dynScope     string
	winStart     time.Time
	winEnd       time.Time
	mocks        []*models.Mock
	byName       map[string]*models.Mock

	streamCalls atomic.Int64
	singleLoads atomic.Int64
}

func newShapeBucketTestDB(mocks []*models.Mock) *shapeBucketTestDB {
	byName := make(map[string]*models.Mock, len(mocks))
	for _, m := range mocks {
		if m != nil && m.Name != "" {
			byName[m.Name] = m
		}
	}
	return &shapeBucketTestDB{
		kept:         make(map[any]any),
		restageHooks: make(map[any]func()),
		recGen:       1,
		stageGen:     1,
		outRev:       1,
		outsideView:  true,
		mocks:        mocks,
		byName:       byName,
	}
}

func (d *shapeBucketTestDB) CurrentTestWindow() (time.Time, time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.winStart, d.winEnd
}
func (d *shapeBucketTestDB) SetCurrentTestWindow(s, e time.Time) {
	d.mu.Lock()
	d.winStart, d.winEnd = s, e
	d.mu.Unlock()
}
func (d *shapeBucketTestDB) ClaimOnce(_ string) bool { return true }
func (d *shapeBucketTestDB) HasFirstTestFired() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.beforeFirst
}

func (d *shapeBucketTestDB) Keep(slot any, init func() any) (any, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if v, ok := d.kept[slot]; ok {
		return v, true
	}
	v := init()
	d.kept[slot] = v
	return v, true
}

func (d *shapeBucketTestDB) WhenRestaged(slot any, fn func()) {
	d.mu.Lock()
	d.restageHooks[slot] = fn
	d.mu.Unlock()
}

func (d *shapeBucketTestDB) triggerRestage(newMocks []*models.Mock) {
	d.mu.Lock()
	d.recGen++
	d.stageGen++
	d.outRev++
	d.mocks = newMocks
	d.byName = make(map[string]*models.Mock, len(newMocks))
	for _, m := range newMocks {
		if m != nil && m.Name != "" {
			d.byName[m.Name] = m
		}
	}
	hooks := make([]func(), 0, len(d.restageHooks))
	for _, fn := range d.restageHooks {
		hooks = append(hooks, fn)
	}
	d.mu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}

func (d *shapeBucketTestDB) RecordedSetGen() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.recGen
}

func (d *shapeBucketTestDB) StructuralStagingGeneration() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stageGen
}

func (d *shapeBucketTestDB) StagingGeneration(_ models.Kind) (uint64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stageGen, true
}

func (d *shapeBucketTestDB) OutsidePoolStructuralRevision(_ models.Kind) (uint64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.outRev, true
}

func (d *shapeBucketTestDB) OutsidePoolRevision(_ models.Kind) (uint64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.outRev, true
}

func (d *shapeBucketTestDB) CurrentPauseIndex() (int, *models.WindowSchedule, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.curPause, d.sched, d.hasPause
}

func (d *shapeBucketTestDB) SequenceView() (SequenceView, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.openTest == "" {
		return SequenceView{}, false
	}
	return SequenceView{Test: d.openTest}, true
}

func (d *shapeBucketTestDB) OutsideTestView() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.outsideView
}

func (d *shapeBucketTestDB) DynamicScopeKey() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dynScope
}

// WindowBackstop + WindowOffHeapPartitionedStreamer implementation for counted
// single-mock hydration tests.
func (d *shapeBucketTestDB) BeginWindowCall() func()                             { return func() {} }
func (d *shapeBucketTestDB) EnsureWindowCohort(_ models.Kind, _ ...string) error { return nil }
func (d *shapeBucketTestDB) HasDeferredGiantCohort(_ models.Kind, _ ...string) bool {
	return true
}
func (d *shapeBucketTestDB) StreamWindowOffHeapCohort(_ models.Kind, _ []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	d.streamCalls.Add(1)
	if chunkSize <= 0 {
		chunkSize = 64
	}
	for i := 0; i < len(d.mocks); i += chunkSize {
		end := i + chunkSize
		if end > len(d.mocks) {
			end = len(d.mocks)
		}
		if !visit(d.mocks[i:end]) {
			break
		}
	}
	return nil
}
func (d *shapeBucketTestDB) StreamWindowOffHeapCohortPartitioned(
	_ models.Kind,
	_ []string,
	_ int,
	deferName func(name string) bool,
	visitPrimary func(chunk []*models.Mock) bool,
	between func() bool,
	visitDeferred func(chunk []*models.Mock) bool,
) error {
	for _, m := range d.mocks {
		if m == nil {
			continue
		}
		if deferName != nil && deferName(m.Name) {
			continue
		}
		d.singleLoads.Add(1)
		if !visitPrimary([]*models.Mock{m}) {
			return nil
		}
	}
	if between != nil && between() && visitDeferred != nil {
		for _, m := range d.mocks {
			if m == nil || (deferName != nil && !deferName(m.Name)) {
				continue
			}
			d.singleLoads.Add(1)
			if !visitDeferred([]*models.Mock{m}) {
				return nil
			}
		}
	}
	return nil
}
func (d *shapeBucketTestDB) AdmitWindowMock(_ *models.Mock) error        { return nil }
func (d *shapeBucketTestDB) WindowKindActive(_ models.Kind) bool         { return true }
func (d *shapeBucketTestDB) WindowMissAnnotation(_ models.Kind) string   { return "" }
func (d *shapeBucketTestDB) WindowTotalByKind(_ models.Kind) int         { return len(d.mocks) }
func (d *shapeBucketTestDB) WindowGlobalPoolMeta(_ models.Kind) any      { return nil }
func (d *shapeBucketTestDB) PinWindowKind(_ models.Kind, _ string) error { return nil }

func makeTestRecMock(name string, ts time.Time, meta map[string]string) *models.Mock {
	return &models.Mock{
		Name: name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: ts,
			Metadata:         meta,
		},
	}
}

// Condition (a): Equivalence normalization is never stricter than the shared
// judge (number-as-text, 1 == 1.0, case-folding, blank padding, NULL ==
// missing, uncertain -> posUnsafe, and hash clashes only cost time, never refuse).
func TestShapeBucketIndex_CondA_EquivalenceAndHashCollision(t *testing.T) {
	numCases := []string{"1", "1.0", "1.00", "+1", "01", " 1 ", "1e0", "0.1e1", "10e-1"}
	h0, ok0 := CanonicalShapeBucketHash(ShapeBucketSlot{Value: "1"})
	if !ok0 {
		t.Fatalf("expected valid hash for 1")
	}
	for _, nc := range numCases {
		h, ok := CanonicalShapeBucketHash(ShapeBucketSlot{Value: nc})
		if !ok || h != h0 {
			t.Fatalf("numeric equivalence failed: %q -> (%d, %v), want (%d, true)", nc, h, ok, h0)
		}
	}

	z0, okZ := CanonicalShapeBucketHash(ShapeBucketSlot{Value: "0"})
	if !okZ {
		t.Fatalf("expected valid hash for 0")
	}
	for _, zc := range []string{"-0", "+0", "0.0", "-0.00", " 000.000 "} {
		h, ok := CanonicalShapeBucketHash(ShapeBucketSlot{Value: zc})
		if !ok || h != z0 {
			t.Fatalf("zero equivalence failed: %q -> (%d, %v), want (%d, true)", zc, h, ok, z0)
		}
	}

	// Case-insensitive & blank padding.
	ha, oka := CanonicalShapeBucketHash(ShapeBucketSlot{Value: "  Alice@Example.COM  ", CaseInsensitive: true, TrimBlank: true})
	hb, okb := CanonicalShapeBucketHash(ShapeBucketSlot{Value: "alice@example.com", CaseInsensitive: true})
	if !oka || !okb || ha != hb {
		t.Fatalf("case+blank equivalence failed: (%d,%v) vs (%d,%v)", ha, oka, hb, okb)
	}

	// NULL and missing map to identical canonical bucket.
	hn1, ok1 := CanonicalShapeBucketHash(ShapeBucketSlot{IsNullOrAbsent: true, Value: ""})
	hn2, ok2 := CanonicalShapeBucketHash(ShapeBucketSlot{IsNullOrAbsent: true, Value: "ignored"})
	if !ok1 || !ok2 || hn1 != hn2 {
		t.Fatalf("NULL/missing equivalence failed")
	}

	// UUID dash/case folding.
	u1, oku1 := CanonicalShapeBucketHash(ShapeBucketSlot{Value: "550E8400-E29B-41D4-A716-446655440000", Class: ShapeBucketSlotUUID})
	u2, oku2 := CanonicalShapeBucketHash(ShapeBucketSlot{Value: "550e8400e29b41d4a716446655440000", Class: ShapeBucketSlotUUID})
	if !oku1 || !oku2 || u1 != u2 {
		t.Fatalf("UUID equivalence failed")
	}

	// Uncertain numeric exponent (>20) must return ok=false -> forces posUnsafe.
	if _, ok := CanonicalShapeBucketHash(ShapeBucketSlot{Value: "1e999"}); ok {
		t.Fatalf("expected uncertain=true (ok=false) for 1e999")
	}

	// Forced hash clash in a posIndex must return BOTH candidates (never refuse).
	baseTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	mocks := []*models.Mock{
		makeTestRecMock("m-0", baseTS, map[string]string{"v": "alpha"}),
		makeTestRecMock("m-1", baseTS.Add(time.Second), map[string]string{"v": "beta"}),
	}
	db := newShapeBucketTestDB(mocks)
	idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "condA-clash",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots:         []ShapeBucketSlot{{Value: m.Spec.Metadata["v"]}},
				AnswerHasData: true,
			}
		},
	})
	if err != nil || !idx.Complete {
		t.Fatalf("build failed: err=%v complete=%v", err, idx.Complete)
	}
	// Simulate an exact 64-bit FNV collision between m-0 and m-1.
	hAlpha, _ := CanonicalShapeBucketHash(ShapeBucketSlot{Value: "alpha"})
	idx.posIndexes[0].hashes[0] = hAlpha
	idx.posIndexes[0].hashes[1] = hAlpha
	idx.posIndexes[0].recIdxs[0] = 0
	idx.posIndexes[0].recIdxs[1] = 1
	res := idx.Query([]ShapeBucketSlot{{Value: "alpha"}}, ShapeBucketQueryOpts{})
	if res.NeverRecorded || len(res.Candidates) != 2 {
		t.Fatalf("hash clash must return both candidates and never refuse: got %+v", res)
	}
}

// Condition (b): RULE 09:04 #2 position safety -- UUIDs and measured times are
// forced posUnsafe when answers have no data (receipt-only), including
// retroactive downgrade when a later mock in the cohort is receipt-only; UUID
// identity stays safe on data-bearing reads.
func TestShapeBucketIndex_CondB_Rule0904PositionSafety(t *testing.T) {
	baseTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	uuid1 := "550e8400-e29b-41d4-a716-446655440001"
	uuid2 := "550e8400-e29b-41d4-a716-446655440002"
	uuidNever := "550e8400-e29b-41d4-a716-446655449999"

	// 1. Receipt-only cohort (or mixed where recording #1 has AnswerHasData=false):
	// UUID slot MUST be forced posUnsafe so a fresh app-minted UUID is never refused.
	receiptMocks := []*models.Mock{
		makeTestRecMock("r-0", baseTS, map[string]string{"id": uuid1, "dur": "12.4ms", "cnt": "1"}),
		makeTestRecMock("r-1", baseTS.Add(time.Second), map[string]string{"id": uuid2, "dur": "14.1ms", "cnt": "2"}),
	}
	dbRec := newShapeBucketTestDB(receiptMocks)
	idxRec, _, err := GetOrBuildShapeBucketIndex(context.Background(), dbRec, ShapeBucketConfig{
		Kind:    models.HTTP,
		IsWrite: true,
		Shape:   "condB-receipt",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range receiptMocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots: []ShapeBucketSlot{
					{FieldName: "id", Value: m.Spec.Metadata["id"], Class: ShapeBucketSlotUUID},
					{FieldName: "took", Value: m.Spec.Metadata["dur"]},
					{FieldName: "attempt", Value: m.Spec.Metadata["cnt"]},
				},
				// Recording 0 has data, recording 1 is receipt-only -> retroactive downgrade!
				AnswerHasData: m.Name == "r-0",
			}
		},
	})
	if err != nil || !idxRec.Complete {
		t.Fatalf("receipt build failed: err=%v complete=%v", err, idxRec.Complete)
	}
	for p := 0; p < 3; p++ {
		if !idxRec.PosUnsafe(p) {
			t.Fatalf("expected pos %d to be posUnsafe on receipt-only cohort", p)
		}
	}
	qRec := idxRec.Query([]ShapeBucketSlot{
		{FieldName: "id", Value: uuidNever, Class: ShapeBucketSlotUUID},
		{FieldName: "took", Value: "99.9ms"},
		{FieldName: "attempt", Value: "99"},
	}, ShapeBucketQueryOpts{})
	if qRec.NeverRecorded {
		t.Fatalf("receipt-only cohort must NEVER refuse changed UUID/measured/counter: got %+v", qRec)
	}

	// 2. Data-bearing cohort: UUID identity slot stays SAFE -> O(1) NeverRecorded
	// on unknown UUID, while measured/counter/request_id slots stay posUnsafe.
	dataMocks := []*models.Mock{
		makeTestRecMock("d-0", baseTS, map[string]string{"id": uuid1, "req": uuid2, "dur": "12ms"}),
	}
	dbData := newShapeBucketTestDB(dataMocks)
	idxData, _, err := GetOrBuildShapeBucketIndex(context.Background(), dbData, ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "condB-data",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range dataMocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots: []ShapeBucketSlot{
					{FieldName: "id", Value: m.Spec.Metadata["id"], Class: ShapeBucketSlotUUID},
					{FieldName: "request_id", Value: m.Spec.Metadata["req"], Class: ShapeBucketSlotUUID},
					{FieldName: "latency", Value: m.Spec.Metadata["dur"]},
				},
				AnswerHasData: true,
			}
		},
	})
	if err != nil || !idxData.Complete {
		t.Fatalf("data build failed: err=%v complete=%v", err, idxData.Complete)
	}
	if idxData.PosUnsafe(0) {
		t.Fatalf("expected data-bearing UUID identity slot 0 to be safe")
	}
	if !idxData.PosUnsafe(1) || !idxData.PosUnsafe(2) {
		t.Fatalf("expected request_id (1) and latency (2) to be posUnsafe")
	}
	qMiss := idxData.Query([]ShapeBucketSlot{
		{FieldName: "id", Value: uuidNever, Class: ShapeBucketSlotUUID},
		{FieldName: "request_id", Value: uuidNever, Class: ShapeBucketSlotUUID},
		{FieldName: "latency", Value: "999ms"},
	}, ShapeBucketQueryOpts{})
	if !qMiss.NeverRecorded {
		t.Fatalf("expected O(1) NeverRecorded for unknown UUID on data-bearing cohort, got %+v", qMiss)
	}
}

// Condition (c): Per-view isolation (hidden mocks never cause "other
// recordings exist") + randomized differential parity table test comparing
// ShapeBucketIndex against a full linear walk over reads & writes across all
// states (app start, between tests, open test, OwnRepeat) with 0 differences.
func TestShapeBucketIndex_CondC_PerViewAndRandomParity(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	// Recording at 2026-12-27 19:30 UTC == 2026-12-28 01:00 IST.
	recTS := time.Date(2026, 12, 27, 19, 30, 0, 0, time.UTC)
	// Replay 24h later: 2026-12-28 19:30 UTC == 2026-12-29 01:00 IST.
	nowTS := recTS.Add(24 * time.Hour)

	type recSpec struct {
		name    string
		id      string
		email   string
		date    string
		hidden  bool
		outside bool
		hasData bool
		login   uint64
		pause   int
	}
	specs := []recSpec{
		{"m-hidden-p1", "999", "hidden@x.io", "2026-12-28", true, true, true, 1, 1},
		{"m-vis-1-yest", "100", "Alice@Example.com", "2026-12-27", false, true, true, 1, 0},
		{"m-vis-1-today", "100", "alice@example.com ", "2026-12-28", false, true, true, 1, 0},
		{"m-vis-1-otherlogin", "100", "alice@example.com", "2026-12-28", false, true, true, 2, 0},
		{"m-vis-2-own", "200", "bob@example.com", "2026-12-28", false, false, true, 1, 0},
		{"m-vis-3-null", "", "carol@example.com", "2026-12-28", false, true, true, 1, 0},
	}

	mocks := make([]*models.Mock, 0, len(specs))
	specByName := make(map[string]recSpec, len(specs))
	for i, sp := range specs {
		m := makeTestRecMock(sp.name, recTS.Add(time.Duration(i)*time.Second), map[string]string{
			"id":    sp.id,
			"email": sp.email,
			"date":  sp.date,
		})
		mocks = append(mocks, m)
		specByName[sp.name] = sp
	}

	// View 1: App start hides m-hidden-p1. Querying id=999 MUST say NeverRecorded
	// (hidden mock must NEVER appear in the index).
	db := newShapeBucketTestDB(mocks)
	db.beforeFirst = true
	db.curPause = 0
	db.hasPause = true

	buildCfg := func(hideFn func(*models.Mock) bool, viewTag string) ShapeBucketConfig {
		return ShapeBucketConfig{
			Kind:    models.HTTP,
			Shape:   "condC-parity",
			ViewTag: viewTag,
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			IsHidden: hideFn,
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				sp := specByName[m.Name]
				var fl ShapeBucketRecFlags
				if sp.outside {
					fl |= ShapeBucketRecOutside
				}
				return ShapeBucketExtracted{
					Slots: []ShapeBucketSlot{
						{FieldName: "id", Value: sp.id, IsNullOrAbsent: sp.id == ""},
						{FieldName: "email", Value: sp.email, CaseInsensitive: true, TrimBlank: true},
						{FieldName: "made", Value: sp.date, Class: ShapeBucketSlotDate},
					},
					AnswerHasData: sp.hasData,
					LoginHash:     sp.login,
					Flags:         fl,
				}
			},
		}
	}

	hideAtStart := func(m *models.Mock) bool { return specByName[m.Name].hidden }
	idxStart, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, buildCfg(hideAtStart, "start"))
	if err != nil || !idxStart.Complete {
		t.Fatalf("start index build failed: %v", err)
	}
	qHidden := idxStart.Query([]ShapeBucketSlot{
		{FieldName: "id", Value: "999"},
		{FieldName: "email", Value: "hidden@x.io", CaseInsensitive: true},
		{FieldName: "made", Value: "2026-12-29", Class: ShapeBucketSlotDate},
	}, ShapeBucketQueryOpts{Now: nowTS, AppZone: ist, LoginHash: 1})
	if !qHidden.NeverRecorded {
		t.Fatalf("hidden mock must not exist in start view: got %+v", qHidden)
	}

	// Verify IST AppZone +05:30 at 01:00 IST picks m-vis-1-today (recorded "2026-12-28"
	// on 01:00 IST == distance 0 -> matches live "2026-12-29" on 01:00 IST) AHEAD
	// of m-vis-1-yest ("2026-12-27" == UTC day!), while login=1 beats login=2!
	qIST := idxStart.Query([]ShapeBucketSlot{
		{FieldName: "id", Value: "100.0"},
		{FieldName: "email", Value: " ALICE@example.com ", CaseInsensitive: true, TrimBlank: true},
		{FieldName: "made", Value: "2026-12-29", Class: ShapeBucketSlotDate},
	}, ShapeBucketQueryOpts{Now: nowTS, AppZone: ist, LoginHash: 1})
	if qIST.NeverRecorded || len(qIST.Candidates) != 3 {
		t.Fatalf("expected 3 candidates for id=100, got %+v", qIST)
	}
	if got0 := idxStart.RecName(qIST.Candidates[0]); got0 != "m-vis-1-today" {
		t.Fatalf("expected IST AppZone known-zone + same-login winner m-vis-1-today, got %q (order: %s, %s, %s)",
			got0, idxStart.RecName(qIST.Candidates[0]), idxStart.RecName(qIST.Candidates[1]), idxStart.RecName(qIST.Candidates[2]))
	}
	if gotLast := idxStart.RecName(qIST.Candidates[2]); gotLast != "m-vis-1-otherlogin" {
		t.Fatalf("expected login-before-zone to place other-login last, got %q", gotLast)
	}

	// View 2: Open test with ExcludeOutside=true (OwnRepeat hides outside mocks).
	db.beforeFirst = false
	db.outsideView = false
	db.openTest = "test-2"
	idxOpen, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, buildCfg(nil, "open"))
	if err != nil || !idxOpen.Complete {
		t.Fatalf("open index build failed: %v", err)
	}

	// Differential randomized parity across 250 random queries (reads & writes,
	// outside & ExcludeOutside, null/missing, numeric formats, case/padding,
	// never-recorded & recorded): 0 differences vs naive full linear walk!
	rng := rand.New(rand.NewSource(42))
	idPool := []string{"100", "100.0", " 0100 ", "200", "999", "888", ""}
	emailPool := []string{"alice@example.com", "ALICE@EXAMPLE.COM ", "bob@example.com", "carol@example.com", "hidden@x.io", "nobody@x.io"}
	datePool := []string{"2026-12-27", "2026-12-28", "2026-12-29"}

	fullWalk := func(live []ShapeBucketSlot, excludeOut bool, hideFn func(*models.Mock) bool) []string {
		var matched []string
		for _, m := range mocks {
			if hideFn != nil && hideFn(m) {
				continue
			}
			sp := specByName[m.Name]
			if excludeOut && sp.outside {
				continue
			}
			recSlots := []ShapeBucketSlot{
				{FieldName: "id", Value: sp.id, IsNullOrAbsent: sp.id == ""},
				{FieldName: "email", Value: sp.email, CaseInsensitive: true, TrimBlank: true},
			}
			okAll := true
			for p := 0; p < 2; p++ {
				hR, _ := CanonicalShapeBucketHash(recSlots[p])
				hL, _ := CanonicalShapeBucketHash(live[p])
				if hR != hL {
					okAll = false
					break
				}
			}
			if okAll {
				matched = append(matched, m.Name)
			}
		}
		return matched
	}

	for trial := 0; trial < 250; trial++ {
		id := idPool[rng.Intn(len(idPool))]
		email := emailPool[rng.Intn(len(emailPool))]
		dt := datePool[rng.Intn(len(datePool))]
		useStart := rng.Intn(2) == 0
		excludeOut := rng.Intn(2) == 0
		live := []ShapeBucketSlot{
			{FieldName: "id", Value: id, IsNullOrAbsent: id == ""},
			{FieldName: "email", Value: email, CaseInsensitive: true, TrimBlank: true},
			{FieldName: "made", Value: dt, Class: ShapeBucketSlotDate},
		}
		var curIdx *ShapeBucketIndex
		var hideFn func(*models.Mock) bool
		if useStart {
			curIdx = idxStart
			hideFn = hideAtStart
		} else {
			curIdx = idxOpen
			hideFn = nil
		}
		got := curIdx.Query(live, ShapeBucketQueryOpts{Now: nowTS, AppZone: ist, LoginHash: 1, ExcludeOutside: excludeOut})
		want := fullWalk(live, excludeOut, hideFn)
		if len(want) == 0 {
			if !got.NeverRecorded {
				t.Fatalf("trial %d (start=%v exOut=%v id=%q email=%q): index did not return NeverRecorded, want empty (got %+v)",
					trial, useStart, excludeOut, id, email, got)
			}
		} else {
			if got.NeverRecorded || len(got.Candidates) != len(want) {
				t.Fatalf("trial %d (start=%v exOut=%v id=%q email=%q): got %+v, want %v",
					trial, useStart, excludeOut, id, email, got, want)
			}
		}
	}
}

// Condition (d) + (e): 30,000 different 200-character e-mails + 1 date slot
// fits compactly under 4 MiB with Complete=true (~1.8 MB, 0 raw emails stored),
// 200 concurrent callers = 1 build & 0 loads on never-recorded, memory drops
// to 0 on restage; AND a forced over-limit truncated index NEVER refuses and
// coalesces 200 concurrent callers into 1 shared fallback pass.
func TestShapeBucketIndex_CondD_CondE_30kLongEmailsAndMemoryAndFallback(t *testing.T) {
	const N = 30000
	baseTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := baseTS.Add(24 * time.Hour)
	pad := strings.Repeat("x", 170)

	mocks := make([]*models.Mock, N)
	for i := 0; i < N; i++ {
		email := fmt.Sprintf("user-%06d-%s@example.test", i, pad) // ~200 chars each
		mocks[i] = makeTestRecMock(fmt.Sprintf("m-%05d", i), baseTS, map[string]string{
			"email": email,
			"date":  "2026-12-27",
		})
	}

	db := newShapeBucketTestDB(mocks)
	var stats ShapeBucketStats
	cfg := ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "condD-30k-emails",
		Stats: &stats,
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots: []ShapeBucketSlot{
					{FieldName: "email", Value: m.Spec.Metadata["email"], CaseInsensitive: true, TrimBlank: true},
					{FieldName: "made", Value: m.Spec.Metadata["date"], Class: ShapeBucketSlotDate},
				},
				AnswerHasData: true,
			}
		},
	}

	// Measure live heap delta at 30,000 recordings (Condition e).
	runtime.GC()
	var mBefore, mAfter, mFreed runtime.MemStats
	runtime.ReadMemStats(&mBefore)

	const callers = 200
	var wg sync.WaitGroup
	wg.Add(callers)
	var neverHits atomic.Int64
	for c := 0; c < callers; c++ {
		go func(id int) {
			defer wg.Done()
			idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
			if err != nil {
				t.Errorf("caller %d build err: %v", id, err)
				return
			}
			if !idx.Complete || idx.Truncated {
				t.Errorf("caller %d expected Complete=true for 30k 200-char emails, got complete=%v trunc=%v est=%d",
					id, idx.Complete, idx.Truncated, idx.EstimatedBytes())
				return
			}
			neverEmail := fmt.Sprintf("never-%06d-%s@example.test", id, pad)
			res := idx.Query([]ShapeBucketSlot{
				{FieldName: "email", Value: neverEmail, CaseInsensitive: true, TrimBlank: true},
				{FieldName: "made", Value: "2026-12-28", Class: ShapeBucketSlotDate},
			}, ShapeBucketQueryOpts{Now: nowTS})
			if res.NeverRecorded {
				neverHits.Add(1)
			}
		}(c)
	}
	wg.Wait()

	if got := stats.Builds.Load(); got != 1 {
		t.Fatalf("30k 200-char emails 200 callers: builds=%d, want 1", got)
	}
	if got := db.singleLoads.Load(); got != 0 {
		t.Fatalf("30k 200-char emails never-recorded: singleLoads=%d, want 0", got)
	}
	if got := neverHits.Load(); got != callers {
		t.Fatalf("neverHits=%d, want %d", got, callers)
	}

	// Verify 12,000-recording footprint too for Condition (e) reporting.
	db12 := newShapeBucketTestDB(mocks[:12000])
	idx12, _, err := GetOrBuildShapeBucketIndex(context.Background(), db12, ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "condE-12k-emails",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks[:12000] {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: cfg.Extract,
	})
	if err != nil || !idx12.Complete {
		t.Fatalf("12k build failed: err=%v complete=%v", err, idx12.Complete)
	}

	idx30, _, _ := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
	runtime.GC()
	runtime.ReadMemStats(&mAfter)
	t.Logf("SHAPE_BUCKET_MEM: n=12000 est=%.2fMB | n=30000 est=%.2fMB (200-char emails, 0 raw strings kept) | heapDelta=%.2fMB",
		float64(idx12.EstimatedBytes())/(1<<20),
		float64(idx30.EstimatedBytes())/(1<<20),
		float64(int64(mAfter.HeapAlloc)-int64(mBefore.HeapAlloc))/(1<<20))

	if idx30.EstimatedBytes() > 3<<20 {
		t.Fatalf("30k 200-char email index estBytes=%d exceeds 3 MiB budget", idx30.EstimatedBytes())
	}

	// Verify recorded email with today's date loads ONLY its 1 matching mock.
	recEmail := fmt.Sprintf("user-%06d-%s@example.test", 15000, pad)
	qHit := idx30.Query([]ShapeBucketSlot{
		{FieldName: "email", Value: recEmail, CaseInsensitive: true, TrimBlank: true},
		{FieldName: "made", Value: "2026-12-28", Class: ShapeBucketSlotDate},
	}, ShapeBucketQueryOpts{Now: nowTS})
	if qHit.NeverRecorded || len(qHit.Candidates) != 1 || idx30.RecName(qHit.Candidates[0]) != "m-15000" {
		t.Fatalf("expected single hit m-15000, got %+v", qHit)
	}
	hydrated, herr := HydrateWindowMockByName(db, models.HTTP, []string{"k"}, "m-15000")
	if herr != nil || hydrated == nil || hydrated.Name != "m-15000" || db.singleLoads.Load() != 1 {
		t.Fatalf("expected exactly 1 single-mock load for m-15000, got mock=%v loads=%d err=%v", hydrated, db.singleLoads.Load(), herr)
	}

	// Restage next set -> verify cache drops to 0 buckets / 0 bytes (Condition e).
	idx30 = nil
	db.triggerRestage(nil)
	runtime.GC()
	runtime.ReadMemStats(&mFreed)
	stAfter := InspectShapeScanStoreStats(db)
	if stAfter.Buckets != 0 || stAfter.TotalBytes != 0 {
		t.Fatalf("expected cache freed on restage, got %+v", stAfter)
	}

	// Over-limit truncation test (Condition d): force tiny MaxBytes=4096.
	// Cut index MUST NEVER return Complete=true or NeverRecorded=true, AND
	// RunShapeBucketSharedFallback coalesces 200 concurrent callers into 1 pass!
	dbCut := newShapeBucketTestDB(mocks[:2000])
	var cutStats ShapeBucketStats
	cutCfg := ShapeBucketConfig{
		Kind:   models.HTTP,
		Shape:  "condD-forced-cut",
		Limits: ShapeScanLimits{MaxBytes: 4096},
		Stats:  &cutStats,
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks[:2000] {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: cfg.Extract,
	}
	idxCut, _, err := GetOrBuildShapeBucketIndex(context.Background(), dbCut, cutCfg)
	if err != nil {
		t.Fatalf("cut build err: %v", err)
	}
	if idxCut.Complete || !idxCut.Truncated {
		t.Fatalf("cut index must have Complete=false Truncated=true, got complete=%v trunc=%v", idxCut.Complete, idxCut.Truncated)
	}
	qCut := idxCut.Query([]ShapeBucketSlot{
		{FieldName: "email", Value: "never@example.test", CaseInsensitive: true},
		{FieldName: "made", Value: "2026-12-28", Class: ShapeBucketSlotDate},
	}, ShapeBucketQueryOpts{Now: nowTS})
	if qCut.NeverRecorded || !qCut.UseSlowPath {
		t.Fatalf("cut index must NEVER refuse (must return UseSlowPath=true): got %+v", qCut)
	}

	// 200 concurrent callers on RunShapeBucketSharedFallback coalesce to 1 pass!
	gate := make(chan struct{})
	var fbWG sync.WaitGroup
	fbWG.Add(callers)
	liveFB := []ShapeBucketSlot{
		{FieldName: "email", Value: "same-fallback@example.test", CaseInsensitive: true},
		{FieldName: "made", Value: "2026-12-28", Class: ShapeBucketSlotDate},
	}
	for c := 0; c < callers; c++ {
		go func() {
			defer fbWG.Done()
			<-gate
			val, _, ferr := RunShapeBucketSharedFallback(context.Background(), dbCut, models.HTTP, "condD-forced-cut", liveFB, nowTS, nil, &cutStats, func(_ context.Context) (string, error) {
				time.Sleep(15 * time.Millisecond)
				return "shared-result", nil
			})
			if ferr != nil || val != "shared-result" {
				t.Errorf("fallback err=%v val=%q", ferr, val)
			}
		}()
	}
	close(gate)
	fbWG.Wait()
	if got := cutStats.FallbackPasses.Load(); got != 1 {
		t.Fatalf("200 concurrent waiters on truncated fallback: FallbackPasses=%d, want 1", got)
	}
}

// Condition (f): Counted, not timed -- 200 concurrent callers & 1 sequential
// caller on 12,000 dated recs = 1 build + 0 loads for never-recorded; recorded
// call with today's date (both 200-copy bucket and 6,000-recording all-date-only
// giant bucket) = 1 build + 1 rank pass + exactly 1 load per caller (200/200
// distinct claims, known-zone ordered ahead of mismatched days).
func TestShapeBucketIndex_CondF_CountedNotTimed_AndGiantDateBucket(t *testing.T) {
	const total = 12000
	ist := time.FixedZone("IST", 5*3600+30*60)
	recTS := time.Date(2026, 12, 27, 19, 30, 0, 0, time.UTC) // 2026-12-28 01:00 IST
	nowTS := recTS.Add(24 * time.Hour)                       // 2026-12-29 01:00 IST

	// 1. 12,000 dated recordings: 11,800 distinct IDs + 200 copies of id=1500001.
	mocks := make([]*models.Mock, 0, total)
	for i := 0; i < 11800; i++ {
		mocks = append(mocks, makeTestRecMock(fmt.Sprintf("other-%05d", i), recTS, map[string]string{
			"id":   fmt.Sprintf("%d", 1000000+i),
			"date": "2026-12-28",
		}))
	}
	for i := 0; i < 200; i++ {
		mocks = append(mocks, makeTestRecMock(fmt.Sprintf("own-%03d", i), recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
			"id":   "1500001",
			"date": "2026-12-28",
		}))
	}
	db := newShapeBucketTestDB(mocks)
	var stats ShapeBucketStats
	cfg := ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "condF-12k-dated",
		Stats: &stats,
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots: []ShapeBucketSlot{
					{FieldName: "id", Value: m.Spec.Metadata["id"]},
					{FieldName: "made", Value: m.Spec.Metadata["date"], Class: ShapeBucketSlotDate},
				},
				AnswerHasData: true,
			}
		},
	}

	// 200 concurrent callers, never-recorded IDs with today's date: 1 build, 0 loads.
	var wg sync.WaitGroup
	wg.Add(200)
	for c := 0; c < 200; c++ {
		go func(i int) {
			defer wg.Done()
			idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
			if err != nil || !idx.Complete {
				t.Errorf("build err=%v complete=%v", err, idx != nil && idx.Complete)
				return
			}
			res := idx.Query([]ShapeBucketSlot{
				{FieldName: "id", Value: fmt.Sprintf("%d", 8900000+i)},
				{FieldName: "made", Value: "2026-12-29", Class: ShapeBucketSlotDate},
			}, ShapeBucketQueryOpts{Now: nowTS, AppZone: ist, Stats: &stats})
			if !res.NeverRecorded {
				t.Errorf("caller %d expected NeverRecorded", i)
			}
		}(c)
	}
	wg.Wait()
	if stats.Builds.Load() != 1 || db.singleLoads.Load() != 0 {
		t.Fatalf("200c never-recorded: builds=%d (want 1) loads=%d (want 0)", stats.Builds.Load(), db.singleLoads.Load())
	}

	// 1 sequential caller, 200 never-recorded calls: still 1 build, 0 loads.
	for i := 0; i < 200; i++ {
		idx, _, _ := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
		res := idx.Query([]ShapeBucketSlot{
			{FieldName: "id", Value: fmt.Sprintf("%d", 9900000+i)},
			{FieldName: "made", Value: "2026-12-29", Class: ShapeBucketSlotDate},
		}, ShapeBucketQueryOpts{Now: nowTS, AppZone: ist, Stats: &stats})
		if !res.NeverRecorded {
			t.Fatalf("1c never-recorded %d failed", i)
		}
	}
	if stats.Builds.Load() != 1 || db.singleLoads.Load() != 0 {
		t.Fatalf("1c never-recorded: builds=%d (want 1) loads=%d (want 0)", stats.Builds.Load(), db.singleLoads.Load())
	}

	// 200 concurrent callers sending recorded id=1500001 with TODAY's date (+24h):
	// 1 build (cached), 1 rank pass, 200 distinct claimed mocks, 200 single loads!
	liveToday := []ShapeBucketSlot{
		{FieldName: "id", Value: "1500001"},
		{FieldName: "made", Value: "2026-12-29", Class: ShapeBucketSlotDate},
	}
	var claimedMu sync.Mutex
	claimed := make(map[string]bool, 200)
	wg.Add(200)
	for c := 0; c < 200; c++ {
		go func() {
			defer wg.Done()
			idx, _, _ := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
			q := idx.Query(liveToday, ShapeBucketQueryOpts{Now: nowTS, AppZone: ist, Stats: &stats})
			if !q.GiantBucket {
				t.Errorf("expected GiantBucket for 200-copy id=1500001, got %+v", q)
				return
			}
			won, _, cerr := idx.ClaimNextOrdered(
				context.Background(),
				q.BucketSig,
				liveToday,
				ShapeBucketQueryOpts{Now: nowTS, AppZone: ist, Stats: &stats},
				func(name string) bool {
					claimedMu.Lock()
					used := claimed[name]
					claimedMu.Unlock()
					return used
				},
				func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					m, herr := HydrateWindowMockByName(db, models.HTTP, []string{"k"}, name)
					if herr != nil || m == nil {
						return ShapeBucketClaimSkipCaller, herr
					}
					claimedMu.Lock()
					defer claimedMu.Unlock()
					if claimed[name] {
						return ShapeBucketClaimAlreadySpent, nil
					}
					claimed[name] = true
					return ShapeBucketClaimWon, nil
				},
			)
			if cerr != nil || !won {
				t.Errorf("claim failed: won=%v err=%v", won, cerr)
			}
		}()
	}
	wg.Wait()
	if stats.Builds.Load() != 1 || stats.RankPasses.Load() != 1 || len(claimed) != 200 || db.singleLoads.Load() != 200 {
		t.Fatalf("200c recorded today: builds=%d(want 1) rankPasses=%d(want 1) claimed=%d(want 200) loads=%d(want 200)",
			stats.Builds.Load(), stats.RankPasses.Load(), len(claimed), db.singleLoads.Load())
	}

	// 2. All-date-only 6,000-recording giant bucket (ONLY the date differs:
	// 3,000 mismatched "2026-12-20" + 3,000 IST known-zone "2026-12-28").
	// 200 callers sending live "2026-12-29" at 01:00 IST must run 1 build,
	// 1 rank pass, 200 loads, and claim ONLY rank-0 "2026-12-28" recordings!
	giantDateMocks := make([]*models.Mock, 6000)
	for i := 0; i < 3000; i++ {
		giantDateMocks[i] = makeTestRecMock(fmt.Sprintf("mismatch-%04d", i), recTS, map[string]string{"date": "2026-12-20"})
	}
	for i := 0; i < 3000; i++ {
		giantDateMocks[3000+i] = makeTestRecMock(fmt.Sprintf("known-%04d", i), recTS, map[string]string{"date": "2026-12-28"})
	}
	dbG := newShapeBucketTestDB(giantDateMocks)
	var gStats ShapeBucketStats
	gCfg := ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "condF-6k-date-only",
		Stats: &gStats,
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range giantDateMocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots:         []ShapeBucketSlot{{FieldName: "made", Value: m.Spec.Metadata["date"], Class: ShapeBucketSlotDate}},
				AnswerHasData: true,
			}
		},
	}
	gLive := []ShapeBucketSlot{{FieldName: "made", Value: "2026-12-29", Class: ShapeBucketSlotDate}}
	var gClaimedMu sync.Mutex
	gClaimed := make(map[string]bool, 200)
	wg.Add(200)
	for c := 0; c < 200; c++ {
		go func() {
			defer wg.Done()
			idx, _, _ := GetOrBuildShapeBucketIndex(context.Background(), dbG, gCfg)
			q := idx.Query(gLive, ShapeBucketQueryOpts{Now: nowTS, AppZone: ist, Stats: &gStats})
			if !q.GiantBucket {
				t.Errorf("expected GiantBucket on 6k date-only cohort, got %+v", q)
				return
			}
			won, _, cerr := idx.ClaimNextOrdered(
				context.Background(),
				q.BucketSig,
				gLive,
				ShapeBucketQueryOpts{Now: nowTS, AppZone: ist, Stats: &gStats},
				nil,
				func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					if !strings.HasPrefix(name, "known-") {
						t.Errorf("expected known-zone date winner ahead of mismatched date, got %q", name)
					}
					m, herr := HydrateWindowMockByName(dbG, models.HTTP, []string{"k"}, name)
					if herr != nil || m == nil {
						return ShapeBucketClaimSkipCaller, herr
					}
					gClaimedMu.Lock()
					defer gClaimedMu.Unlock()
					if gClaimed[name] {
						return ShapeBucketClaimAlreadySpent, nil
					}
					gClaimed[name] = true
					return ShapeBucketClaimWon, nil
				},
			)
			if cerr != nil || !won {
				t.Errorf("giant date claim failed: won=%v err=%v", won, cerr)
			}
		}()
	}
	wg.Wait()
	if gStats.Builds.Load() != 1 || gStats.RankPasses.Load() != 1 || len(gClaimed) != 200 || dbG.singleLoads.Load() != 200 {
		t.Fatalf("6k date-only 200c: builds=%d(want 1) rankPasses=%d(want 1) claimed=%d(want 200) loads=%d(want 200)",
			gStats.Builds.Load(), gStats.RankPasses.Load(), len(gClaimed), dbG.singleLoads.Load())
	}
	// Verify ProbeDateDayRange narrows to only the 3,000 known-day recordings.
	idxG, _, _ := GetOrBuildShapeBucketIndex(context.Background(), dbG, gCfg)
	d28 := utcDayEpoch(time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC))
	if probed := idxG.ProbeDateDayRange(0, d28-1, d28+1); len(probed) != 3000 {
		t.Fatalf("ProbeDateDayRange(Dec27..Dec29) = %d, want 3000", len(probed))
	}
}

// Condition (g): Enterprise build with WindowKeyExtractor + redaction
// registered -- redacted slots automatically become posUnsafe while unredacted
// identity slots keep O(1) never-recorded refusal and single-mock hits.
func TestShapeBucketIndex_CondG_WithEnterpriseRedactionRegistered(t *testing.T) {
	unreg := RegisterWindowKeyExtractor(models.HTTP, func(m *models.Mock) ([]string, bool, uint8) {
		return []string{"pPOST /items/{}"}, false, 0
	})
	defer unreg()

	const total = 12000
	baseTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := baseTS.Add(24 * time.Hour)
	mocks := make([]*models.Mock, total)
	for i := 0; i < total; i++ {
		mocks[i] = makeTestRecMock(fmt.Sprintf("red-%05d", i), baseTS, map[string]string{
			"secret_seg": "{}", // enterprise redaction sentinel
			"id":         fmt.Sprintf("%d", 10000+i),
			"date":       "2026-12-27",
		})
	}
	db := newShapeBucketTestDB(mocks)
	var stats ShapeBucketStats
	cfg := ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "condG-redacted:POST:/items/{}",
		Stats: &stats,
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots: []ShapeBucketSlot{
					{FieldName: "path_seg_1", Value: m.Spec.Metadata["secret_seg"]},
					{FieldName: "id", Value: m.Spec.Metadata["id"]},
					{FieldName: "made", Value: m.Spec.Metadata["date"], Class: ShapeBucketSlotDate},
				},
				AnswerHasData: true,
			}
		},
	}

	idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
	if err != nil || !idx.Complete {
		t.Fatalf("redacted build failed: err=%v complete=%v", err, idx != nil && idx.Complete)
	}
	if !idx.PosUnsafe(0) {
		t.Fatalf("expected redacted sentinel slot 0 to be posUnsafe")
	}
	if idx.PosUnsafe(1) {
		t.Fatalf("expected unredacted id slot 1 to remain safe")
	}
	// 200 concurrent never-recorded calls -> 1 build, 0 loads.
	var wg sync.WaitGroup
	wg.Add(200)
	for c := 0; c < 200; c++ {
		go func(i int) {
			defer wg.Done()
			ci, _, _ := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
			q := ci.Query([]ShapeBucketSlot{
				{FieldName: "path_seg_1", Value: "live-secret-value"},
				{FieldName: "id", Value: fmt.Sprintf("%d", 999000+i)},
				{FieldName: "made", Value: "2026-12-28", Class: ShapeBucketSlotDate},
			}, ShapeBucketQueryOpts{Now: nowTS})
			if !q.NeverRecorded {
				t.Errorf("expected NeverRecorded with redaction registered")
			}
		}(c)
	}
	wg.Wait()
	if stats.Builds.Load() != 1 || db.singleLoads.Load() != 0 {
		t.Fatalf("redacted 200c: builds=%d(want 1) loads=%d(want 0)", stats.Builds.Load(), db.singleLoads.Load())
	}
	// Recorded id=15000 with live unredacted secret_seg & today's date still matches!
	qHit := idx.Query([]ShapeBucketSlot{
		{FieldName: "path_seg_1", Value: "brand-new-secret-value"},
		{FieldName: "id", Value: "15000"},
		{FieldName: "made", Value: "2026-12-28", Class: ShapeBucketSlotDate},
	}, ShapeBucketQueryOpts{Now: nowTS})
	if qHit.NeverRecorded || len(qHit.Candidates) != 1 || idx.RecName(qHit.Candidates[0]) != "red-05000" {
		t.Fatalf("expected hit red-05000 despite redacted slot differing, got %+v", qHit)
	}
}

// Condition (h): 200 concurrent receipt writes with fresh app-minted UUIDs
// against 12,000 recordings equal in all other positions -> 1 build, 1 rank
// pass, 200 distinct recordings claimed from the lock-free cursor with 1 load
// per caller; same write with a changed safe position (amount) -> O(1)
// NeverRecorded (0 loads); same write with AnswerHasData=true (RETURNING) ->
// UUID slot stays safe -> O(1) NeverRecorded (0 loads).
func TestShapeBucketIndex_CondH_AppMintedUUIDReceiptCursorClaim(t *testing.T) {
	const total = 12000
	baseTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	mocks := make([]*models.Mock, total)
	for i := 0; i < total; i++ {
		mocks[i] = makeTestRecMock(fmt.Sprintf("w-%05d", i), baseTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
			"id":     fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i),
			"amount": "42.50",
			"name":   "widget",
		})
	}

	// 1. Bare-receipt write cohort (AnswerHasData=false): UUID slot is posUnsafe,
	// amount & name stay safe. 200 concurrent callers with fresh UUIDs each claim
	// a distinct unused recording via ClaimNextOrdered with 1 load/caller.
	db := newShapeBucketTestDB(mocks)
	var stats ShapeBucketStats
	cfg := ShapeBucketConfig{
		Kind:    models.HTTP,
		IsWrite: true,
		Shape:   "condH-12k-uuid-receipt-write",
		Stats:   &stats,
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots: []ShapeBucketSlot{
					{FieldName: "id", Value: m.Spec.Metadata["id"], Class: ShapeBucketSlotUUID},
					{FieldName: "amount", Value: m.Spec.Metadata["amount"]},
					{FieldName: "name", Value: m.Spec.Metadata["name"]},
				},
				AnswerHasData: false,
			}
		},
	}

	var claimedMu sync.Mutex
	claimed := make(map[string]bool, 200)
	var wg sync.WaitGroup
	wg.Add(200)
	for c := 0; c < 200; c++ {
		go func(i int) {
			defer wg.Done()
			idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
			if err != nil || !idx.Complete {
				t.Errorf("build err=%v complete=%v", err, idx != nil && idx.Complete)
				return
			}
			if !idx.PosUnsafe(0) || idx.PosUnsafe(1) || idx.PosUnsafe(2) {
				t.Errorf("expected pos0 unsafe (receipt UUID) and pos1,2 safe")
				return
			}
			live := []ShapeBucketSlot{
				{FieldName: "id", Value: fmt.Sprintf("660e8400-e29b-41d4-a716-%012d", 900000+i), Class: ShapeBucketSlotUUID},
				{FieldName: "amount", Value: "42.5"},
				{FieldName: "name", Value: "widget"},
			}
			q := idx.Query(live, ShapeBucketQueryOpts{Stats: &stats})
			if q.NeverRecorded || !q.GiantBucket {
				t.Errorf("caller %d expected GiantBucket, got %+v", i, q)
				return
			}
			won, _, cerr := idx.ClaimNextOrdered(
				context.Background(),
				q.BucketSig,
				live,
				ShapeBucketQueryOpts{Stats: &stats},
				nil,
				func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					m, herr := HydrateWindowMockByName(db, models.HTTP, []string{"k"}, name)
					if herr != nil || m == nil {
						return ShapeBucketClaimSkipCaller, herr
					}
					claimedMu.Lock()
					defer claimedMu.Unlock()
					if claimed[name] {
						return ShapeBucketClaimAlreadySpent, nil
					}
					claimed[name] = true
					return ShapeBucketClaimWon, nil
				},
			)
			if cerr != nil || !won {
				t.Errorf("caller %d claim failed: won=%v err=%v", i, won, cerr)
			}
		}(c)
	}
	wg.Wait()
	if stats.Builds.Load() != 1 || stats.RankPasses.Load() != 1 || len(claimed) != 200 || db.singleLoads.Load() != 200 {
		t.Fatalf("condH 200c receipt UUID writes: builds=%d(want 1) rankPasses=%d(want 1) claimed=%d(want 200) loads=%d(want 200)",
			stats.Builds.Load(), stats.RankPasses.Load(), len(claimed), db.singleLoads.Load())
	}

	// 2. Same receipt write with a second changed value (amount=99.99) -> O(1) NeverRecorded, 0 extra loads!
	idx, _, _ := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
	qChangedAmt := idx.Query([]ShapeBucketSlot{
		{FieldName: "id", Value: "770e8400-e29b-41d4-a716-000000000001", Class: ShapeBucketSlotUUID},
		{FieldName: "amount", Value: "99.99"},
		{FieldName: "name", Value: "widget"},
	}, ShapeBucketQueryOpts{Stats: &stats})
	if !qChangedAmt.NeverRecorded || db.singleLoads.Load() != 200 {
		t.Fatalf("changed amount on receipt UUID write must refuse O(1) with 0 extra loads: got %+v loads=%d", qChangedAmt, db.singleLoads.Load())
	}

	// 3. Same write with data in the answer (RETURNING seq -> AnswerHasData=true):
	//    (a) WITH A TEST OPEN: UUID slot stays SAFE -> fresh UUID refused O(1) with 0 loads!
	dbRetOpen := newShapeBucketTestDB(mocks)
	dbRetOpen.outsideView = false
	dbRetOpen.openTest = "test-2"
	cfgRet := cfg
	cfgRet.Shape = "condH-12k-uuid-returning-write"
	cfgRet.Stats = &ShapeBucketStats{}
	cfgRet.Extract = func(m *models.Mock) ShapeBucketExtracted {
		ext := cfg.Extract(m)
		ext.AnswerHasData = true
		return ext
	}
	idxRetOpen, _, err := GetOrBuildShapeBucketIndex(context.Background(), dbRetOpen, cfgRet)
	if err != nil || !idxRetOpen.Complete || idxRetOpen.PosUnsafe(0) {
		t.Fatalf("returning open-test write build: err=%v complete=%v pos0Unsafe=%v", err, idxRetOpen != nil && idxRetOpen.Complete, idxRetOpen != nil && idxRetOpen.PosUnsafe(0))
	}
	qRetOpen := idxRetOpen.Query([]ShapeBucketSlot{
		{FieldName: "id", Value: "880e8400-e29b-41d4-a716-000000000001", Class: ShapeBucketSlotUUID},
		{FieldName: "amount", Value: "42.50"},
		{FieldName: "name", Value: "widget"},
	}, ShapeBucketQueryOpts{})
	if !qRetOpen.NeverRecorded || dbRetOpen.singleLoads.Load() != 0 {
		t.Fatalf("data-bearing RETURNING write in open test with new UUID must refuse O(1) with 0 loads: got %+v loads=%d", qRetOpen, dbRetOpen.singleLoads.Load())
	}

	//    (b) BETWEEN TESTS (OutsideTestView=true): UUID is UNSAFE; PresentPauseOnly=true
	//        hands out ONLY unused recordings in the PRESENT pause (never steals another
	//        pause; none left -> won=false -> refused), while a second changed value
	//        (amount=99.99) still refuses O(1) with 0 loads!
	pause0TS := baseTS
	pause1TS := baseTS.Add(10 * time.Minute)
	pMocks := []*models.Mock{
		makeTestRecMock("p0-0", pause0TS, map[string]string{"id": "550e8400-e29b-41d4-a716-000000000001", "amount": "42.50", "name": "widget"}),
		makeTestRecMock("p0-1", pause0TS.Add(time.Second), map[string]string{"id": "550e8400-e29b-41d4-a716-000000000002", "amount": "42.50", "name": "widget"}),
		makeTestRecMock("p1-0", pause1TS, map[string]string{"id": "550e8400-e29b-41d4-a716-000000000003", "amount": "42.50", "name": "widget"}),
	}
	dbRetGap := newShapeBucketTestDB(pMocks)
	dbRetGap.outsideView = true
	dbRetGap.hasPause = true
	dbRetGap.curPause = 0
	dbRetGap.sched = &models.WindowSchedule{
		Tests: []models.TestTimeWindow{
			{Name: "t1", Start: baseTS.Add(5 * time.Minute), End: baseTS.Add(6 * time.Minute)},
		},
	}
	cfgRetGap := cfgRet
	cfgRetGap.Shape = "condH-gap-returning-present-pause"
	cfgRetGap.Stream = func(_ context.Context, visit func(*models.Mock) bool) error {
		for _, m := range pMocks {
			if !visit(m) {
				break
			}
		}
		return nil
	}
	idxRetGap, _, err := GetOrBuildShapeBucketIndex(context.Background(), dbRetGap, cfgRetGap)
	if err != nil || !idxRetGap.Complete || !idxRetGap.PosUnsafe(0) || idxRetGap.PosUnsafe(1) {
		t.Fatalf("returning gap write build: err=%v complete=%v pos0Unsafe=%v pos1Unsafe=%v",
			err, idxRetGap != nil && idxRetGap.Complete, idxRetGap != nil && idxRetGap.PosUnsafe(0), idxRetGap != nil && idxRetGap.PosUnsafe(1))
	}
	gapLive := []ShapeBucketSlot{
		{FieldName: "id", Value: "990e8400-e29b-41d4-a716-000000000099", Class: ShapeBucketSlotUUID},
		{FieldName: "amount", Value: "42.50"},
		{FieldName: "name", Value: "widget"},
	}
	gapOpts := ShapeBucketQueryOpts{CurPause: 0, HasCurPause: true, PresentPauseOnly: true}
	qGap := idxRetGap.Query(gapLive, gapOpts)
	if qGap.NeverRecorded || len(qGap.Candidates) != 2 {
		t.Fatalf("expected exactly 2 present-pause candidates (not p1-0), got %+v", qGap)
	}
	var gotGapNames []string
	for call := 0; call < 3; call++ {
		won, _, cerr := idxRetGap.ClaimNextOrdered(context.Background(), qGap.BucketSig, gapLive, gapOpts, nil,
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				gotGapNames = append(gotGapNames, name)
				return ShapeBucketClaimWon, nil
			})
		if cerr != nil {
			t.Fatalf("call %d err: %v", call, cerr)
		}
		if call < 2 && !won {
			t.Fatalf("call %d expected present-pause claim", call)
		}
		if call == 2 && won {
			t.Fatalf("call 2 must NOT steal p1-0 from another pause")
		}
	}
	if len(gotGapNames) != 2 || gotGapNames[0] != "p0-0" || gotGapNames[1] != "p0-1" {
		t.Fatalf("expected [p0-0 p0-1] in recorded order, got %v", gotGapNames)
	}
	// Second changed value (amount=99.99) next to new UUID between tests -> O(1) NeverRecorded!
	qGapBadAmt := idxRetGap.Query([]ShapeBucketSlot{
		{FieldName: "id", Value: "990e8400-e29b-41d4-a716-000000000099", Class: ShapeBucketSlotUUID},
		{FieldName: "amount", Value: "99.99"},
		{FieldName: "name", Value: "widget"},
	}, gapOpts)
	if !qGapBadAmt.NeverRecorded {
		t.Fatalf("second changed value next to new UUID between tests must refuse O(1): got %+v", qGapBadAmt)
	}

	//    (c) Answer ECHOES request ID (ShapeBucketRecEchoesID) between tests:
	//        UUID stays SAFE -> fresh UUID refused O(1) with 0 loads!
	dbEcho := newShapeBucketTestDB(pMocks)
	dbEcho.outsideView = true
	cfgEcho := cfgRetGap
	cfgEcho.Shape = "condH-gap-echo-id-write"
	cfgEcho.Extract = func(m *models.Mock) ShapeBucketExtracted {
		ext := cfgRet.Extract(m)
		ext.Flags |= ShapeBucketRecEchoesID
		return ext
	}
	idxEcho, _, err := GetOrBuildShapeBucketIndex(context.Background(), dbEcho, cfgEcho)
	if err != nil || !idxEcho.Complete || idxEcho.PosUnsafe(0) {
		t.Fatalf("echo-id write build: err=%v complete=%v pos0Unsafe=%v", err, idxEcho != nil && idxEcho.Complete, idxEcho != nil && idxEcho.PosUnsafe(0))
	}
	qEcho := idxEcho.Query(gapLive, ShapeBucketQueryOpts{})
	if !qEcho.NeverRecorded {
		t.Fatalf("write whose answer echoes request ID must refuse new UUID O(1) even between tests: got %+v", qEcho)
	}
}
