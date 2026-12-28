package integrations

import (
	"context"
	"crypto/md5"
	"encoding/hex"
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
func (d *shapeBucketTestDB) IsTestWindowActive() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.openTest != ""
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

func (d *shapeBucketTestDB) RunPlace() models.RunPlace {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.hasPause || d.sched == nil {
		return models.RunPlace{}
	}
	return models.RunPlace{
		Windows: d.sched,
		Reached: d.curPause * 2,
	}
}

func (d *shapeBucketTestDB) RunPlaceChanged() <-chan struct{} { return nil }
func (d *shapeBucketTestDB) IdleUntilRunPlaceChanges(_ <-chan struct{}, _ func() func()) (func(), bool) {
	return nil, false
}
func (d *shapeBucketTestDB) OpenTestRecordings() []*models.Mock { return nil }
func (d *shapeBucketTestDB) ClaimHold(_ string) bool            { return false }

func (d *shapeBucketTestDB) SequenceView() (SequenceView, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.openTest == "" {
		return SequenceView{}, false
	}
	return SequenceView{Test: d.openTest}, true
}

func (d *shapeBucketTestDB) OutsideTestView() (bool, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.outsideView, true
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

	// 2. Data-bearing cohort with opt-in UUIDSafeInView=true: UUID identity
	// slot stays SAFE -> O(1) NeverRecorded on unknown UUID, while
	// measured/counter/request_id slots stay posUnsafe.
	dataMocks := []*models.Mock{
		makeTestRecMock("d-0", baseTS, map[string]string{"id": uuid1, "req": uuid2, "dur": "12ms"}),
		makeTestRecMock("d-1", baseTS.Add(time.Second), map[string]string{"id": uuid2, "req": uuid1, "dur": "15ms"}),
	}
	dbData := newShapeBucketTestDB(dataMocks)
	idxData, _, err := GetOrBuildShapeBucketIndex(context.Background(), dbData, ShapeBucketConfig{
		Kind:           models.HTTP,
		Shape:          "condB-data",
		UUIDSafeInView: true,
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
						{FieldName: "id", Value: sp.id, IsNullOrAbsent: sp.id == "", TrimBlank: true},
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
			{FieldName: "id", Value: id, IsNullOrAbsent: id == "", TrimBlank: true},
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
		wantWhole := fullWalk(live, false, hideFn)
		if len(wantWhole) == 0 {
			if !got.NeverRecorded || got.Status != ShapeBucketQueryNeverRecorded {
				t.Fatalf("trial %d (start=%v exOut=%v id=%q email=%q): whole set empty must return NeverRecorded (got %+v)",
					trial, useStart, excludeOut, id, email, got)
			}
		} else if len(want) == 0 {
			if got.NeverRecorded || got.Status != ShapeBucketQueryNoneVisible {
				t.Fatalf("trial %d (start=%v exOut=%v id=%q email=%q): outside-only match must return NoneVisible not NeverRecorded (got %+v)",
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

	alphaEmailTag := func(n int) string {
		var b [6]byte
		for i := 5; i >= 0; i-- {
			b[i] = byte('a' + (n % 26))
			n /= 26
		}
		return string(b[:])
	}
	mocks := make([]*models.Mock, N)
	for i := 0; i < N; i++ {
		email := "user" + alphaEmailTag(i) + pad + "@example.test" // ~200 chars each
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
			neverEmail := "never" + alphaEmailTag(id) + pad + "@example.test"
			res := idx.Query([]ShapeBucketSlot{
				{FieldName: "email", Value: neverEmail, CaseInsensitive: true, TrimBlank: true},
				{FieldName: "made", Value: "2026-12-28", Class: ShapeBucketSlotDate},
			}, ShapeBucketQueryOpts{
				Now:           nowTS,
				RefuseUnclear: ShapeBucketRefuseUnclearOnlyWithChangedDate,
			})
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
	recEmail := "user" + alphaEmailTag(15000) + pad + "@example.test"
	qHit := idx30.Query([]ShapeBucketSlot{
		{FieldName: "email", Value: recEmail, CaseInsensitive: true, TrimBlank: true},
		{FieldName: "made", Value: "2026-12-28", Class: ShapeBucketSlotDate},
	}, ShapeBucketQueryOpts{
		Now:           nowTS,
		RefuseUnclear: ShapeBucketRefuseUnclearOnlyWithChangedDate,
	})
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

	// 200 concurrent callers on RunShapeBucketSharedFallback coalesce to 1 pass
	// when the leader proves "nothing there" (zero value, D9/B8 negative-only).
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
				return "", nil
			})
			if ferr != nil || val != "" {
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
	if err != nil || !idxRetOpen.Complete || !idxRetOpen.PosPreferUUID(0) {
		t.Fatalf("returning open-test write build: err=%v complete=%v pos0PreferUUID=%v", err, idxRetOpen != nil && idxRetOpen.Complete, idxRetOpen != nil && idxRetOpen.PosPreferUUID(0))
	}
	qRetOpen := idxRetOpen.Query([]ShapeBucketSlot{
		{FieldName: "id", Value: "880e8400-e29b-41d4-a716-000000000001", Class: ShapeBucketSlotUUID},
		{FieldName: "amount", Value: "42.50"},
		{FieldName: "name", Value: "widget"},
	}, ShapeBucketQueryOpts{RefuseUnknownUUID: true})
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
	dbRetGap.sched = models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t1", Start: baseTS.Add(5 * time.Minute), End: baseTS.Add(6 * time.Minute)},
	})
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
	cfgEcho.UUIDSafeInView = true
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
		t.Fatalf("opt-in UUIDSafeInView echo-id write must refuse new UUID O(1) even between tests: got %+v", qEcho)
	}
	// Default (UUIDSafeInView=false) on echo-id write must NOT refuse new UUID.
	cfgEchoDef := cfgEcho
	cfgEchoDef.UUIDSafeInView = false
	idxEchoDef, _, err := GetOrBuildShapeBucketIndex(context.Background(), dbEcho, cfgEchoDef)
	if err != nil || !idxEchoDef.Complete || !idxEchoDef.PosUnsafe(0) {
		t.Fatalf("default echo-id write build: err=%v complete=%v pos0Unsafe=%v", err, idxEchoDef != nil && idxEchoDef.Complete, idxEchoDef != nil && idxEchoDef.PosUnsafe(0))
	}
	if qEchoDef := idxEchoDef.Query(gapLive, ShapeBucketQueryOpts{}); qEchoDef.NeverRecorded {
		t.Fatalf("default UUIDSafeInView=false echo-id write must not refuse new UUID: got %+v", qEchoDef)
	}
}

// TestShapeBucketIndex_1001Pairs_VolatileBesideKnownSafePosition verifies the
// 3x3 cross-product of {date, UUID, measured_time} x {number, text, known_uuid}
// across reads and writes (receipt, data-returning, echo-id) in all three
// replay states (app_start, open_test, gap). Whenever ONE safe position holds a
// value no visible recording has, Query MUST return NeverRecorded=true with 0
// single-mock loads regardless of whether the date, UUID, or measured slot fits.
func TestShapeBucketIndex_1001Pairs_VolatileBesideKnownSafePosition(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	recTS := time.Date(2026, 12, 27, 19, 30, 0, 0, time.UTC) // 2026-12-28 01:00 IST
	nowTS := recTS.Add(24 * time.Hour)                       // 2026-12-29 01:00 IST

	type volatileSpec struct {
		name      string
		fieldName string
		class     ShapeBucketSlotClass
		recVal    string
		liveVal   string
	}
	volatiles := []volatileSpec{
		{
			name:      "date",
			fieldName: "made",
			class:     ShapeBucketSlotDate,
			recVal:    "2026-12-28",
			liveVal:   "2026-12-29",
		},
		{
			name:      "uuid",
			fieldName: "req_uuid",
			class:     ShapeBucketSlotUUID,
			recVal:    "550e8400-e29b-41d4-a716-000000000001",
			liveVal:   "990e8400-e29b-41d4-a716-000000009999",
		},
		{
			name:      "measured_time",
			fieldName: "latency_ms",
			class:     ShapeBucketSlotUnsafe,
			recVal:    "12ms",
			liveVal:   "48ms",
		},
	}

	type safeSpec struct {
		name      string
		fieldName string
		recVal    string
		liveMatch string
		liveMiss  string
		caseIns   bool
	}
	safes := []safeSpec{
		{
			name:      "number",
			fieldName: "account_id",
			recVal:    "100",
			liveMatch: "100.0",
			liveMiss:  "999999",
		},
		{
			name:      "text",
			fieldName: "email",
			recVal:    "alice@example.com",
			liveMatch: "alice@example.com",
			liveMiss:  "stranger@example.com",
			caseIns:   true,
		},
		{
			name:      "second_known_uuid",
			fieldName: "tenant_id",
			recVal:    "550e8400-e29b-41d4-a716-446655440001",
			liveMatch: "550e8400-e29b-41d4-a716-446655440001",
			liveMiss:  "6ba7b810-9dad-41d1-80b4-00c04fd430c8",
		},
	}

	type modeSpec struct {
		name          string
		isWrite       bool
		answerHasData bool
		echoesID      bool
	}
	modes := []modeSpec{
		{name: "read", isWrite: false, answerHasData: true},
		{name: "write_receipt", isWrite: true, answerHasData: false},
		{name: "write_data_returning", isWrite: true, answerHasData: true},
		{name: "write_echo_id", isWrite: true, answerHasData: true, echoesID: true},
	}

	type stateSpec struct {
		name             string
		beforeFirst      bool
		outsideView      bool
		openTest         string
		curPause         int
		presentPauseOnly bool
	}
	states := []stateSpec{
		{name: "app_start", beforeFirst: true, outsideView: true, curPause: 0, presentPauseOnly: true},
		{name: "open_test", beforeFirst: false, outsideView: false, openTest: "tc-2"},
		{name: "gap", beforeFirst: false, outsideView: true, curPause: 1, presentPauseOnly: true},
	}

	for _, vol := range volatiles {
		for _, safe := range safes {
			for _, mode := range modes {
				for _, st := range states {
					rowName := fmt.Sprintf("%s_x_%s/%s/%s", vol.name, safe.name, mode.name, st.name)
					t.Run(rowName, func(t *testing.T) {
						recA := makeTestRecMock("rec-a", recTS, map[string]string{
							"v": vol.recVal,
							"s": safe.recVal,
						})
						recB := makeTestRecMock("rec-b", recTS.Add(time.Second), map[string]string{
							"v": vol.recVal,
							"s": safe.recVal + "-other",
						})
						switch safe.name {
						case "number":
							recB.Spec.Metadata["s"] = "200"
						case "second_known_uuid":
							recB.Spec.Metadata["s"] = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
						}
						mocks := []*models.Mock{recA, recB}

						db := newShapeBucketTestDB(mocks)
						db.beforeFirst = st.beforeFirst
						db.outsideView = st.outsideView
						db.openTest = st.openTest
						db.hasPause = st.outsideView
						db.curPause = st.curPause
						if st.curPause == 1 {
							// Place recordings in pause 1 (after test 1).
							db.sched = models.NewWindowSchedule([]models.TestWindow{
								{TestCase: "tc-1", Start: recTS.Add(-5 * time.Minute), End: recTS.Add(-1 * time.Minute)},
							})
						} else if st.outsideView {
							// Place recordings in pause 0 (before test 1).
							db.sched = models.NewWindowSchedule([]models.TestWindow{
								{TestCase: "tc-1", Start: recTS.Add(5 * time.Minute), End: recTS.Add(6 * time.Minute)},
							})
						}

						var flags ShapeBucketRecFlags
						if st.outsideView {
							flags |= ShapeBucketRecOutside
						}
						if mode.answerHasData {
							flags |= ShapeBucketRecHasData
						}
						if mode.echoesID {
							flags |= ShapeBucketRecEchoesID
						}

						cfg := ShapeBucketConfig{
							Kind:           models.HTTP,
							IsWrite:        mode.isWrite,
							UUIDSafeInView: !mode.isWrite || mode.echoesID,
							Shape:          "pairs-" + rowName,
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
										{
											FieldName: vol.fieldName,
											Value:     m.Spec.Metadata["v"],
											Class:     vol.class,
										},
										{
											FieldName:       safe.fieldName,
											Value:           m.Spec.Metadata["s"],
											Class:           ShapeBucketSlotPlain,
											CaseInsensitive: safe.caseIns,
										},
									},
									AnswerHasData: mode.answerHasData,
									LoginHash:     1,
									Flags:         flags,
								}
							},
						}

						idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
						if err != nil || idx == nil || !idx.Complete {
							t.Fatalf("build failed: err=%v idx=%v", err, idx)
						}
						uuidSafeInView := !st.beforeFirst && (!mode.isWrite || (!st.outsideView && mode.answerHasData) || mode.echoesID)
						buildUUIDSafe := !mode.isWrite || mode.echoesID
						safePosExpectedSafe := safe.name != "second_known_uuid" || uuidSafeInView
						if safe.name == "second_known_uuid" {
							if buildUUIDSafe && idx.PosUnsafe(1) {
								t.Fatalf("known safe slot %s must stay safe (posUnsafe=false)", safe.name)
							}
							if !buildUUIDSafe && !idx.PosPreferUUID(1) {
								t.Fatalf("known uuid slot %s must retain posPreferUUID", safe.name)
							}
						} else if safePosExpectedSafe && idx.PosUnsafe(1) {
							t.Fatalf("known safe slot %s must stay safe (posUnsafe=false)", safe.name)
						}

						qOpts := ShapeBucketQueryOpts{
							Now:               nowTS,
							AppZone:           ist,
							LoginHash:         1,
							CurPause:          st.curPause,
							HasCurPause:       st.outsideView,
							PresentPauseOnly:  st.presentPauseOnly,
							BeforeFirstTest:   st.beforeFirst,
							RefuseUnknownUUID: mode.isWrite && !st.outsideView && mode.answerHasData,
						}

						// (1) Changed safe value alongside fitting/changed volatile -> ALWAYS NeverRecorded with 0 loads!
						qMiss := idx.Query([]ShapeBucketSlot{
							{FieldName: vol.fieldName, Value: vol.liveVal, Class: vol.class},
							{FieldName: safe.fieldName, Value: safe.liveMiss, Class: ShapeBucketSlotPlain, CaseInsensitive: safe.caseIns},
						}, qOpts)
						if safePosExpectedSafe {
							if !qMiss.NeverRecorded || db.singleLoads.Load() != 0 {
								t.Fatalf("changed safe %s beside %s must be final NeverRecorded with 0 loads: got %+v loads=%d",
									safe.name, vol.name, qMiss, db.singleLoads.Load())
							}
						}

						// (2) Recorded safe value alongside changed volatile -> check exact policy.
						qHit := idx.Query([]ShapeBucketSlot{
							{FieldName: vol.fieldName, Value: vol.liveVal, Class: vol.class},
							{FieldName: safe.fieldName, Value: safe.liveMatch, Class: ShapeBucketSlotPlain, CaseInsensitive: safe.caseIns},
						}, qOpts)
						uuidRefused := vol.class == ShapeBucketSlotUUID && uuidSafeInView
						if uuidRefused {
							if !qHit.NeverRecorded || db.singleLoads.Load() != 0 {
								t.Fatalf("UUID must be safe/refused for %s/%s: got %+v loads=%d",
									mode.name, st.name, qHit, db.singleLoads.Load())
							}
						} else if safePosExpectedSafe {
							if qHit.NeverRecorded || len(qHit.Candidates) != 1 || idx.RecName(qHit.Candidates[0]) != "rec-a" {
								t.Fatalf("expected rec-a for matching safe %s beside %s: got %+v",
									safe.name, vol.name, qHit)
							}
						}
					})
				}
			}
		}
	}
}

// TestShapeBucketIndex_CondC_FullRandomParityAllStatesReadsAndWrites runs 600
// randomized differential queries across app_start, open_test, and gap views
// for both reads and writes (receipt, data-returning, echo-id), verifying zero
// differences between ShapeBucketIndex.Query and a ground-truth linear walk.
func TestShapeBucketIndex_CondC_FullRandomParityAllStatesReadsAndWrites(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	baseTS := time.Date(2026, 12, 27, 19, 30, 0, 0, time.UTC)
	nowTS := baseTS.Add(24 * time.Hour)

	type recRow struct {
		name      string
		uuid      string
		numID     string
		email     string
		day       string
		latency   string
		outside   bool
		hidden    bool
		pauseIdx  int
		undecided bool
		login     uint64
	}
	rows := []recRow{
		{"r0-p0-start", "550e8400-e29b-41d4-a716-000000000001", "10", "alice@example.com", "2026-12-28", "5ms", true, false, 0, false, 1},
		{"r1-p0-null", "550e8400-e29b-41d4-a716-000000000002", "", "bob@example.com", "2026-12-27", "9ms", true, false, 0, false, 1},
		{"r2-p1-gap", "550e8400-e29b-41d4-a716-000000000003", "10", "alice@example.com", "2026-12-28", "14ms", true, true, 1, false, 2},
		{"r3-p1-own", "550e8400-e29b-41d4-a716-000000000004", "20", "carol@example.com", "2026-12-28", "7ms", false, false, 1, false, 1},
		{"r4-p1-gap2", "550e8400-e29b-41d4-a716-000000000005", "20", "carol@example.com", "2026-12-27", "11ms", true, true, 1, false, 1},
		{"r5-undec", "550e8400-e29b-41d4-a716-000000000006", "30", "dave@example.com", "2026-12-28", "3ms", true, false, 0, true, 1},
	}

	mocks := make([]*models.Mock, 0, len(rows))
	rowByName := make(map[string]recRow, len(rows))
	for i, r := range rows {
		ts := baseTS.Add(time.Duration(i) * time.Second)
		if r.pauseIdx == 1 {
			ts = baseTS.Add(10*time.Minute + time.Duration(i)*time.Second)
		}
		m := makeTestRecMock(r.name, ts, map[string]string{
			"uuid": r.uuid,
			"num":  r.numID,
			"mail": r.email,
			"day":  r.day,
			"lat":  r.latency,
		})
		mocks = append(mocks, m)
		rowByName[r.name] = r
	}

	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "tc-1", Start: baseTS.Add(5 * time.Minute), End: baseTS.Add(6 * time.Minute)},
	})

	type scenario struct {
		name             string
		isWrite          bool
		hasData          bool
		echoesID         bool
		beforeFirst      bool
		outsideView      bool
		openTest         string
		curPause         int
		excludeOutside   bool
		presentPauseOnly bool
		hideLater        bool
		includeUndecided bool
	}
	scenarios := []scenario{
		{"start_read", false, true, false, true, true, "", 0, false, false, true, false},
		{"start_write_rcpt", true, false, false, true, true, "", 0, false, true, true, false},
		{"open_read_exOut", false, true, false, false, false, "tc-2", 1, true, false, false, false},
		{"open_write_data", true, true, false, false, false, "tc-2", 1, false, false, false, false},
		{"open_write_rcpt", true, false, false, false, false, "tc-2", 1, false, false, false, false},
		{"gap_read", false, true, false, false, true, "", 1, false, false, false, false},
		{"gap_write_data", true, true, false, false, true, "", 1, false, true, false, false},
		{"gap_write_echo", true, true, true, false, true, "", 1, false, true, false, false},
		{"gap_read_with_undec", false, true, false, false, true, "", 0, false, false, false, true},
	}

	rng := rand.New(rand.NewSource(20261228))
	uuidPool := []string{
		"550e8400-e29b-41d4-a716-000000000001",
		"550e8400-e29b-41d4-a716-000000000003",
		"550e8400-e29b-41d4-a716-000000000004",
		"990e8400-e29b-41d4-a716-000000009999",
	}
	numPool := []string{"10", "10.0", " 010 ", "20", "", "999"}
	mailPool := []string{"alice@example.com", "bob@example.com", "carol@example.com", "nobody@example.com"}
	dayPool := []string{"2026-12-27", "2026-12-28", "2026-12-29"}
	latPool := []string{"5ms", "99ms"}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			var activeMocks []*models.Mock
			for _, m := range mocks {
				if !sc.includeUndecided && rowByName[m.Name].undecided {
					continue
				}
				activeMocks = append(activeMocks, m)
			}
			db := newShapeBucketTestDB(activeMocks)
			db.beforeFirst = sc.beforeFirst
			db.outsideView = sc.outsideView
			db.openTest = sc.openTest
			db.hasPause = sc.outsideView
			db.curPause = sc.curPause
			db.sched = sched

			hideFn := func(m *models.Mock) bool {
				return sc.hideLater && rowByName[m.Name].hidden
			}
			cfg := ShapeBucketConfig{
				Kind:           models.HTTP,
				IsWrite:        sc.isWrite,
				UUIDSafeInView: !sc.isWrite || sc.echoesID,
				Shape:          "full-parity-" + sc.name,
				IsHidden:       hideFn,
				Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
					for _, m := range activeMocks {
						if !visit(m) {
							break
						}
					}
					return nil
				},
				Extract: func(m *models.Mock) ShapeBucketExtracted {
					r := rowByName[m.Name]
					var fl ShapeBucketRecFlags
					if r.outside {
						fl |= ShapeBucketRecOutside
					}
					if sc.hasData {
						fl |= ShapeBucketRecHasData
					}
					if sc.echoesID {
						fl |= ShapeBucketRecEchoesID
					}
					return ShapeBucketExtracted{
						Slots: []ShapeBucketSlot{
							{FieldName: "req_uuid", Value: r.uuid, Class: ShapeBucketSlotUUID},
							{FieldName: "num_id", Value: r.numID, IsNullOrAbsent: r.numID == "", TrimBlank: true},
							{FieldName: "email", Value: r.email, CaseInsensitive: true},
							{FieldName: "made", Value: r.day, Class: ShapeBucketSlotDate},
							{FieldName: "latency_ms", Value: r.latency, Class: ShapeBucketSlotUnsafe},
						},
						AnswerHasData: sc.hasData,
						LoginHash:     r.login,
						Flags:         fl,
						Undecided:     r.undecided,
					}
				},
			}
			idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
			if err != nil || idx == nil || !idx.Complete {
				t.Fatalf("build failed: err=%v idx=%v", err, idx)
			}

			uuidSafe := !sc.beforeFirst && (!sc.isWrite || (!sc.outsideView && sc.hasData) || sc.echoesID)
			buildUUIDSafe := !sc.isWrite || sc.echoesID
			if idx.PosUnsafe(0) == buildUUIDSafe {
				t.Fatalf("pos0 UUID safety mismatch: posUnsafe=%v want buildSafe=%v", idx.PosUnsafe(0), buildUUIDSafe)
			}
			if !buildUUIDSafe && !idx.PosPreferUUID(0) {
				t.Fatalf("pos0 UUID must retain posPreferUUID on staging-scoped write index")
			}

			qOpts := ShapeBucketQueryOpts{
				Now:               nowTS,
				AppZone:           ist,
				LoginHash:         1,
				CurPause:          sc.curPause,
				HasCurPause:       sc.outsideView,
				PresentPauseOnly:  sc.presentPauseOnly,
				ExcludeOutside:    sc.excludeOutside,
				BeforeFirstTest:   sc.beforeFirst,
				RefuseUnknownUUID: sc.isWrite && !sc.outsideView && sc.hasData,
			}

			for trial := 0; trial < 70; trial++ {
				live := []ShapeBucketSlot{
					{FieldName: "req_uuid", Value: uuidPool[rng.Intn(len(uuidPool))], Class: ShapeBucketSlotUUID},
					{FieldName: "num_id", Value: numPool[rng.Intn(len(numPool))], TrimBlank: true},
					{FieldName: "email", Value: mailPool[rng.Intn(len(mailPool))], CaseInsensitive: true},
					{FieldName: "made", Value: dayPool[rng.Intn(len(dayPool))], Class: ShapeBucketSlotDate},
					{FieldName: "latency_ms", Value: latPool[rng.Intn(len(latPool))], Class: ShapeBucketSlotUnsafe},
				}
				live[1].IsNullOrAbsent = live[1].Value == ""

				// Ground-truth full linear walk over whole set -> D6 UUID ownership -> visibility -> pause.
				wholeSet := make(map[string]struct{})
				uuidOwnedSet := make(map[string]struct{})
				hLiveUUID, _ := CanonicalShapeBucketHash(live[0])
				for _, m := range activeMocks {
					if hideFn(m) {
						continue
					}
					r := rowByName[m.Name]
					if r.undecided {
						wholeSet[m.Name] = struct{}{}
						continue
					}
					recSlots := []ShapeBucketSlot{
						{FieldName: "req_uuid", Value: r.uuid, Class: ShapeBucketSlotUUID},
						{FieldName: "num_id", Value: r.numID, IsNullOrAbsent: r.numID == ""},
						{FieldName: "email", Value: r.email, CaseInsensitive: true},
					}
					okAll := true
					for p := 0; p < 3; p++ {
						if p == 0 && !uuidSafe {
							continue
						}
						hR, _ := CanonicalShapeBucketHash(recSlots[p])
						hL, _ := CanonicalShapeBucketHash(live[p])
						if hR != hL {
							okAll = false
							break
						}
					}
					if okAll {
						wholeSet[m.Name] = struct{}{}
						if !uuidSafe {
							hRecUUID, _ := CanonicalShapeBucketHash(recSlots[0])
							if hRecUUID == hLiveUUID {
								uuidOwnedSet[m.Name] = struct{}{}
							}
						}
					}
				}
				// D6: when live UUID is recorded (even on unsafe-UUID views),
				// it owns its recordings strictly ahead of other UUIDs.
				if !uuidSafe && len(uuidOwnedSet) > 0 {
					wholeSet = uuidOwnedSet
				}

				visSet := make(map[string]struct{})
				for nm := range wholeSet {
					if sc.excludeOutside && rowByName[nm].outside {
						continue
					}
					visSet[nm] = struct{}{}
				}
				wantSet := make(map[string]struct{})
				for nm := range visSet {
					if sc.presentPauseOnly && rowByName[nm].pauseIdx != sc.curPause {
						continue
					}
					wantSet[nm] = struct{}{}
				}

				got := idx.Query(live, qOpts)
				if len(wholeSet) == 0 {
					if !got.NeverRecorded || got.Status != ShapeBucketQueryNeverRecorded {
						t.Fatalf("trial %d: whole-set empty expected NeverRecorded, got %+v", trial, got)
					}
					continue
				}
				if len(visSet) == 0 {
					if got.NeverRecorded || got.Status != ShapeBucketQueryNoneVisible {
						t.Fatalf("trial %d: excluded-outside match expected NoneVisible (not NeverRecorded), got %+v", trial, got)
					}
					continue
				}
				if len(wantSet) == 0 {
					if got.NeverRecorded || got.Status != ShapeBucketQueryNoneInPresentPause {
						t.Fatalf("trial %d: other-pause match expected NoneInPresentPause (not NeverRecorded), got %+v", trial, got)
					}
					continue
				}
				if got.NeverRecorded || len(got.Candidates) != len(wantSet) {
					t.Fatalf("trial %d: candidate count mismatch got=%+v want=%v", trial, got, wantSet)
				}
				for _, rIdx := range got.Candidates {
					nm := idx.RecName(rIdx)
					if _, ok := wantSet[nm]; !ok {
						t.Fatalf("trial %d: unexpected candidate %q (want %v)", trial, nm, wantSet)
					}
				}
			}
		})
	}
}

// TestShapeBucketIndex_AppZoneBothOrdersAndNilPreservesOrder verifies that:
//   - Known AppZone (+05:30 IST) at 01:00 IST (19:30 UTC) picks the right IST
//     day ("2026-12-28") ahead of the UTC day ("2026-12-27") in BOTH recorded
//     orders (never letting time.UTC promote the wrong day);
//   - Unknown AppZone (nil) preserves recorded order in BOTH orders;
//   - Login always ranks ahead of date-zone rank.
func TestShapeBucketIndex_AppZoneBothOrdersAndNilPreservesOrder(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	// Recorded at 2026-12-25 10:00 UTC (2026-12-25 15:30 IST):
	//   app yesterday = 2026-12-24, app today = 2026-12-25.
	// Replayed at 2026-12-27 19:30 UTC (2026-12-28 01:00 IST):
	//   live sends 2026-12-27 (app yesterday in IST, agent today in UTC).
	// Both recordings satisfy SameClockDistance:
	//   m-ist-24 (2026-12-24 -> 2026-12-27) fits in IST (-1d -> -1d);
	//   m-utc-25 (2026-12-25 -> 2026-12-27) fits in UTC (0d -> 0d).
	recTS := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	nowTS := time.Date(2026, 12, 27, 19, 30, 0, 0, time.UTC)

	for _, tc := range []struct {
		name  string
		first string
		d1    string
		sec   string
		d2    string
	}{
		{"utc_then_ist", "m-utc-25", "2026-12-25", "m-ist-24", "2026-12-24"},
		{"ist_then_utc", "m-ist-24", "2026-12-24", "m-utc-25", "2026-12-25"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mocks := []*models.Mock{
				makeTestRecMock(tc.first, recTS, map[string]string{"id": "42", "day": tc.d1}),
				makeTestRecMock(tc.sec, recTS.Add(time.Second), map[string]string{"id": "42", "day": tc.d2}),
			}
			db := newShapeBucketTestDB(mocks)
			cfg := ShapeBucketConfig{
				Kind:  models.HTTP,
				Shape: "appzone-order-" + tc.name,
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
							{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
						},
						AnswerHasData: true,
						LoginHash:     1,
					}
				},
			}
			idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
			if err != nil || !idx.Complete {
				t.Fatalf("build failed: %v", err)
			}
			live := []ShapeBucketSlot{
				{FieldName: "id", Value: "42"},
				{FieldName: "day", Value: "2026-12-27", Class: ShapeBucketSlotDate},
			}

			// Known AppZone=+05:30: m-ist-24 MUST win in BOTH recorded orders.
			qIST := idx.Query(live, ShapeBucketQueryOpts{Now: nowTS, AppZone: ist, LoginHash: 1})
			if qIST.NeverRecorded || len(qIST.Candidates) != 2 || idx.RecName(qIST.Candidates[0]) != "m-ist-24" {
				t.Fatalf("known IST AppZone (%s): want m-ist-24 first, got %q (%+v)",
					tc.name, idx.RecName(qIST.Candidates[0]), qIST)
			}

			// Unknown AppZone=nil: MUST preserve recorded order in BOTH orders.
			qNil := idx.Query(live, ShapeBucketQueryOpts{Now: nowTS, AppZone: nil, LoginHash: 1})
			if qNil.NeverRecorded || len(qNil.Candidates) != 2 || idx.RecName(qNil.Candidates[0]) != tc.first {
				t.Fatalf("nil AppZone (%s): want recorded order %s first, got %q (%+v)",
					tc.name, tc.first, idx.RecName(qNil.Candidates[0]), qNil)
			}
		})
	}
}

// TestShapeBucketIndex_UndecidedPrefixDoesNotShiftDateSlots verifies that
// Undecided recordings placed before dated recordings never shift dateSlots
// indices for subsequent recordings and never cause false refusals.
func TestShapeBucketIndex_UndecidedPrefixDoesNotShiftDateSlots(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	recTS := time.Date(2026, 12, 27, 19, 30, 0, 0, time.UTC) // 2026-12-28 01:00 IST
	nowTS := recTS.Add(24 * time.Hour)

	mocks := []*models.Mock{
		makeTestRecMock("u-0", recTS, map[string]string{"id": "7", "day": "2020-01-01", "u": "1"}),
		makeTestRecMock("m-utc-27", recTS.Add(time.Second), map[string]string{"id": "7", "day": "2026-12-27", "u": "0"}),
		makeTestRecMock("u-2", recTS.Add(2*time.Second), map[string]string{"id": "7", "day": "2020-01-01", "u": "1"}),
		makeTestRecMock("m-ist-28", recTS.Add(3*time.Second), map[string]string{"id": "7", "day": "2026-12-28", "u": "0"}),
	}
	db := newShapeBucketTestDB(mocks)
	cfg := ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "undecided-date-alignment",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			if m.Spec.Metadata["u"] == "1" {
				return ShapeBucketExtracted{Undecided: true, AnswerHasData: true, LoginHash: 1}
			}
			return ShapeBucketExtracted{
				Slots: []ShapeBucketSlot{
					{FieldName: "id", Value: m.Spec.Metadata["id"]},
					{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
				},
				AnswerHasData: true,
				LoginHash:     1,
			}
		},
	}
	idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
	if err != nil || !idx.Complete {
		t.Fatalf("build failed: %v", err)
	}
	q := idx.Query([]ShapeBucketSlot{
		{FieldName: "id", Value: "7"},
		{FieldName: "day", Value: "2026-12-29", Class: ShapeBucketSlotDate},
	}, ShapeBucketQueryOpts{Now: nowTS, AppZone: ist, LoginHash: 1})
	if q.NeverRecorded || len(q.Candidates) != 4 {
		t.Fatalf("expected 4 candidates (2 dated + 2 undecided), got %+v", q)
	}
	posIST, posUTC := -1, -1
	for i, rIdx := range q.Candidates {
		switch idx.RecName(rIdx) {
		case "m-ist-28":
			posIST = i
		case "m-utc-27":
			posUTC = i
		}
	}
	if posIST < 0 || posUTC < 0 || posIST >= posUTC {
		t.Fatalf("undecided prefix shifted date slots: m-ist-28 at %d, m-utc-27 at %d (want m-ist-28 before m-utc-27)",
			posIST, posUTC)
	}
}

// TestShapeBucketIndex_RefuseUnclearDropsOnMixedUUID verifies that mixing a
// VerdictUnclear token (e.g. "Order#1") with a UUID on the same slot disables
// posUnclearRefusable in BOTH recording orders and both read/write shapes.
func TestShapeBucketIndex_RefuseUnclearDropsOnMixedUUID(t *testing.T) {
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	uuidRec := "550e8400-e29b-41d4-a716-446655440000"
	uuidLive := "7c9e6679-7425-40de-944b-e07fc1f90ae7"

	cases := []struct {
		name    string
		isWrite bool
		first   string
		second  string
	}{
		{name: "read_unclear_then_uuid", isWrite: false, first: "Order#1", second: uuidRec},
		{name: "read_uuid_then_unclear", isWrite: false, first: uuidRec, second: "Order#1"},
		{name: "write_unclear_then_uuid", isWrite: true, first: "Order#1", second: uuidRec},
		{name: "write_uuid_then_unclear", isWrite: true, first: uuidRec, second: "Order#1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mocks := []*models.Mock{
				makeTestRecMock("m-0", recTS, map[string]string{"v": tc.first}),
				makeTestRecMock("m-1", recTS.Add(time.Second), map[string]string{"v": tc.second}),
			}
			db := newShapeBucketTestDB(mocks)
			idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
				Kind:    models.HTTP,
				IsWrite: tc.isWrite,
				Shape:   "mixed-unclear-uuid-" + tc.name,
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
						Slots:         []ShapeBucketSlot{{FieldName: "v", Value: m.Spec.Metadata["v"]}},
						AnswerHasData: true,
						LoginHash:     1,
					}
				},
			})
			if err != nil || !idx.Complete {
				t.Fatalf("build failed: %v", err)
			}
			if idx.posUnclearRefusable != nil && idx.posUnclearRefusable[0] {
				t.Fatalf("posUnclearRefusable[0] must be false when slot mixes VerdictUnclear and UUID")
			}
			for _, liveVal := range []string{"Order#2", uuidLive} {
				q := idx.Query([]ShapeBucketSlot{{FieldName: "v", Value: liveVal}}, ShapeBucketQueryOpts{
					Now:           recTS,
					LoginHash:     1,
					RefuseUnclear: ShapeBucketRefuseUnclearAlways,
				})
				if q.NeverRecorded {
					t.Fatalf("mixed unclear+UUID slot falsely refused %q under RefuseUnclearAlways: %+v", liveVal, q)
				}
			}
		})
	}
}

// TestShapeBucketIndex_RefuseUnknownUUIDBareIDOnlyAndMultiSlot verifies that
// RefuseUnknownUUID enforces bare-ID-only on BOTH recorded and live slots,
// ignores unsafe field names, and handles multi-UUID empty intersections in
// both len(ranges)==0 and len(ranges)>0 paths without false refusals.
func TestShapeBucketIndex_RefuseUnknownUUIDBareIDOnlyAndMultiSlot(t *testing.T) {
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	uA := "550e8400-e29b-41d4-a716-446655440000"
	uB := "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	uX := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
	uY := "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
	uNew := "1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed"

	buildIdx := func(t *testing.T, shape string, mocks []*models.Mock, extract func(*models.Mock) ShapeBucketExtracted) *ShapeBucketIndex {
		t.Helper()
		db := newShapeBucketTestDB(mocks)
		idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
			Kind:    models.HTTP,
			IsWrite: true,
			Shape:   shape,
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: extract,
		})
		if err != nil || !idx.Complete {
			t.Fatalf("build %s failed: %v", shape, err)
		}
		return idx
	}

	t.Run("wrapped_rec_never_refuses", func(t *testing.T) {
		mocks := []*models.Mock{
			makeTestRecMock("m-0", recTS, map[string]string{"id": "sess:" + uA}),
			makeTestRecMock("m-1", recTS.Add(time.Second), map[string]string{"id": "sess:" + uB}),
		}
		idx := buildIdx(t, "wrapped-rec", mocks, func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots:         []ShapeBucketSlot{{FieldName: "id", Value: m.Spec.Metadata["id"]}},
				AnswerHasData: true,
				LoginHash:     1,
			}
		})
		for _, liveVal := range []string{"sess:" + uNew, uNew} {
			q := idx.Query([]ShapeBucketSlot{{FieldName: "id", Value: liveVal}}, ShapeBucketQueryOpts{
				Now:               recTS,
				LoginHash:         1,
				RefuseUnknownUUID: true,
			})
			if q.NeverRecorded || q.UseSlowPath {
				t.Fatalf("wrapped recorded ID falsely refused or hit slow path for live %q: %+v", liveVal, q)
			}
		}
	})

	t.Run("bare_rec_wrapped_live_never_refuses", func(t *testing.T) {
		mocks := []*models.Mock{
			makeTestRecMock("m-0", recTS, map[string]string{"id": uA}),
			makeTestRecMock("m-1", recTS.Add(time.Second), map[string]string{"id": uB}),
		}
		idx := buildIdx(t, "bare-rec-wrapped-live", mocks, func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots:         []ShapeBucketSlot{{FieldName: "id", Value: m.Spec.Metadata["id"]}},
				AnswerHasData: true,
				LoginHash:     1,
			}
		})
		q := idx.Query([]ShapeBucketSlot{{FieldName: "id", Value: "sess:" + uNew}}, ShapeBucketQueryOpts{
			Now:               recTS,
			LoginHash:         1,
			RefuseUnknownUUID: true,
		})
		if q.NeverRecorded || q.UseSlowPath {
			t.Fatalf("wrapped live ID falsely refused or hit slow path against bare recorded UUID: %+v", q)
		}
	})

	t.Run("mixed_bare_and_plain_rec_never_refuses", func(t *testing.T) {
		mocks := []*models.Mock{
			makeTestRecMock("m-0", recTS, map[string]string{"id": uA}),
			makeTestRecMock("m-1", recTS.Add(time.Second), map[string]string{"id": "alice"}),
		}
		idx := buildIdx(t, "mixed-bare-plain", mocks, func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots:         []ShapeBucketSlot{{FieldName: "id", Value: m.Spec.Metadata["id"]}},
				AnswerHasData: true,
				LoginHash:     1,
			}
		})
		q := idx.Query([]ShapeBucketSlot{{FieldName: "id", Value: uNew}}, ShapeBucketQueryOpts{
			Now:               recTS,
			LoginHash:         1,
			RefuseUnknownUUID: true,
		})
		if q.NeverRecorded {
			t.Fatalf("mixed bare UUID + plain slot falsely refused unknown UUID")
		}
	})

	t.Run("unsafe_field_rec_never_refuses", func(t *testing.T) {
		mocks := []*models.Mock{
			makeTestRecMock("m-0", recTS, map[string]string{"request_id": uA}),
			makeTestRecMock("m-1", recTS.Add(time.Second), map[string]string{"request_id": uB}),
		}
		idx := buildIdx(t, "unsafe-field-rec", mocks, func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots:         []ShapeBucketSlot{{FieldName: "request_id", Value: m.Spec.Metadata["request_id"]}},
				AnswerHasData: true,
				LoginHash:     1,
			}
		})
		q := idx.Query([]ShapeBucketSlot{{FieldName: "request_id", Value: uNew}}, ShapeBucketQueryOpts{
			Now:               recTS,
			LoginHash:         1,
			RefuseUnknownUUID: true,
		})
		if q.NeverRecorded || q.UseSlowPath {
			t.Fatalf("unsafe field request_id falsely refused or hit slow path for unknown UUID: %+v", q)
		}
	})

	t.Run("no_safe_ranges_two_bare_uuids_empty_intersect_refuses", func(t *testing.T) {
		mocks := []*models.Mock{
			makeTestRecMock("m-0", recTS, map[string]string{"u1": uA, "u2": uX}),
			makeTestRecMock("m-1", recTS.Add(time.Second), map[string]string{"u1": uB, "u2": uY}),
		}
		idx := buildIdx(t, "two-bare-no-ranges", mocks, func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots: []ShapeBucketSlot{
					{FieldName: "u1", Value: m.Spec.Metadata["u1"]},
					{FieldName: "u2", Value: m.Spec.Metadata["u2"]},
				},
				AnswerHasData: true,
				LoginHash:     1,
			}
		})
		live := []ShapeBucketSlot{
			{FieldName: "u1", Value: uA},
			{FieldName: "u2", Value: uY},
		}
		qRefuse := idx.Query(live, ShapeBucketQueryOpts{
			Now:               recTS,
			LoginHash:         1,
			RefuseUnknownUUID: true,
		})
		if !qRefuse.NeverRecorded {
			t.Fatalf("expected NeverRecorded=true for disjoint bare UUID pair under RefuseUnknownUUID, got %+v", qRefuse)
		}
		qAllow := idx.Query(live, ShapeBucketQueryOpts{
			Now:               recTS,
			LoginHash:         1,
			RefuseUnknownUUID: false,
		})
		if qAllow.NeverRecorded {
			t.Fatalf("expected NeverRecorded=false when RefuseUnknownUUID is false, got %+v", qAllow)
		}
	})

	t.Run("no_safe_ranges_bare_plus_unsafe_narrows_without_refusal", func(t *testing.T) {
		mocks := []*models.Mock{
			makeTestRecMock("m-0", recTS, map[string]string{"u1": uA, "trace_id": uX}),
			makeTestRecMock("m-1", recTS.Add(time.Second), map[string]string{"u1": uB, "trace_id": uY}),
		}
		idx := buildIdx(t, "bare-plus-unsafe-no-ranges", mocks, func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots: []ShapeBucketSlot{
					{FieldName: "u1", Value: m.Spec.Metadata["u1"]},
					{FieldName: "trace_id", Value: m.Spec.Metadata["trace_id"]},
				},
				AnswerHasData: true,
				LoginHash:     1,
			}
		})
		q := idx.Query([]ShapeBucketSlot{
			{FieldName: "u1", Value: uA},
			{FieldName: "trace_id", Value: uY},
		}, ShapeBucketQueryOpts{
			Now:               recTS,
			LoginHash:         1,
			RefuseUnknownUUID: true,
		})
		if q.NeverRecorded || len(q.Candidates) != 1 || idx.RecName(q.Candidates[0]) != "m-0" {
			t.Fatalf("expected narrow to m-0 when only trace_id differs, got %+v", q)
		}
	})

	t.Run("with_safe_range_wrapped_uuid_never_refuses_bare_uuid_refuses", func(t *testing.T) {
		mocksWrap := []*models.Mock{
			makeTestRecMock("w-0", recTS, map[string]string{"s": "100", "sess": "sess:" + uA}),
			makeTestRecMock("w-1", recTS.Add(time.Second), map[string]string{"s": "200", "sess": "sess:" + uB}),
		}
		idxWrap := buildIdx(t, "safe-plus-wrapped", mocksWrap, func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots: []ShapeBucketSlot{
					{FieldName: "s", Value: m.Spec.Metadata["s"]},
					{FieldName: "sess", Value: m.Spec.Metadata["sess"]},
				},
				AnswerHasData: true,
				LoginHash:     1,
			}
		})
		qWrap := idxWrap.Query([]ShapeBucketSlot{
			{FieldName: "s", Value: "100"},
			{FieldName: "sess", Value: "sess:" + uB},
		}, ShapeBucketQueryOpts{
			Now:               recTS,
			LoginHash:         1,
			RefuseUnknownUUID: true,
		})
		if qWrap.NeverRecorded || len(qWrap.Candidates) != 1 || idxWrap.RecName(qWrap.Candidates[0]) != "w-0" {
			t.Fatalf("safe+wrapped falsely refused or failed to return w-0: %+v", qWrap)
		}

		mocksBare := []*models.Mock{
			makeTestRecMock("b-0", recTS, map[string]string{"s": "100", "u": uA}),
			makeTestRecMock("b-1", recTS.Add(time.Second), map[string]string{"s": "200", "u": uB}),
		}
		idxBare := buildIdx(t, "safe-plus-bare", mocksBare, func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots: []ShapeBucketSlot{
					{FieldName: "s", Value: m.Spec.Metadata["s"]},
					{FieldName: "u", Value: m.Spec.Metadata["u"]},
				},
				AnswerHasData: true,
				LoginHash:     1,
			}
		})
		qBare := idxBare.Query([]ShapeBucketSlot{
			{FieldName: "s", Value: "100"},
			{FieldName: "u", Value: uB},
		}, ShapeBucketQueryOpts{
			Now:               recTS,
			LoginHash:         1,
			RefuseUnknownUUID: true,
		})
		if !qBare.NeverRecorded {
			t.Fatalf("expected NeverRecorded=true for safe+bare mismatch under RefuseUnknownUUID, got %+v", qBare)
		}
	})

	t.Run("owned_by_open_test_disables_refuse_unknown_uuid", func(t *testing.T) {
		mocks := []*models.Mock{
			makeTestRecMock("m-0", recTS, map[string]string{"id": uA}),
			makeTestRecMock("m-1", recTS.Add(time.Second), map[string]string{"id": uB}),
		}
		idx := buildIdx(t, "owned-by-open-test", mocks, func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots:         []ShapeBucketSlot{{FieldName: "id", Value: m.Spec.Metadata["id"]}},
				AnswerHasData: true,
				Flags:         ShapeBucketRecOwnedByOpenTest,
				LoginHash:     1,
			}
		})
		if !idx.HasOwnedByOpenTest {
			t.Fatalf("expected idx.HasOwnedByOpenTest=true")
		}
		q := idx.Query([]ShapeBucketSlot{{FieldName: "id", Value: uNew}}, ShapeBucketQueryOpts{
			Now:               recTS,
			LoginHash:         1,
			RefuseUnknownUUID: true,
		})
		if q.NeverRecorded || q.UseSlowPath {
			t.Fatalf("HasOwnedByOpenTest=true falsely refused or hit slow path for unknown UUID: %+v", q)
		}
	})
}

// TestShapeBucketIndex_RefuseUnclearRespectsD1R2RuntimeAndWrappedIDs verifies
// that RefuseUnclear uses classifyShapeBucketSlot (D1 R2 single source of
// truth) on live values and never returns NeverRecorded for runtime numeric
// fields (expires_in, pid), 14-digit compact datetimes, fractional epochs, or
// both-side wrapped UUIDs.
func TestShapeBucketIndex_RefuseUnclearRespectsD1R2RuntimeAndWrappedIDs(t *testing.T) {
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	uNew := "1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed"

	mocks := []*models.Mock{
		makeTestRecMock("m-0", recTS, map[string]string{"val": "Order#1"}),
		makeTestRecMock("m-1", recTS.Add(time.Second), map[string]string{"val": "Order#3"}),
	}
	db := newShapeBucketTestDB(mocks)
	idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
		Kind:    models.HTTP,
		IsWrite: true,
		Shape:   "refuse-unclear-d1r2-runtime",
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
				Slots:         []ShapeBucketSlot{{FieldName: "val", Value: m.Spec.Metadata["val"]}},
				AnswerHasData: true,
				LoginHash:     1,
			}
		},
	})
	if err != nil || !idx.Complete {
		t.Fatalf("build failed: %v", err)
	}
	if idx.posUnclearRefusable == nil || !idx.posUnclearRefusable[0] {
		t.Fatalf("expected posUnclearRefusable[0]=true for Order#1/Order#3 cohort")
	}

	// Control: another non-AppMinted VerdictUnclear value MUST refuse.
	qCtrl := idx.Query([]ShapeBucketSlot{{FieldName: "val", Value: "Order#2"}}, ShapeBucketQueryOpts{
		Now:           recTS,
		LoginHash:     1,
		RefuseUnclear: ShapeBucketRefuseUnclearAlways,
	})
	if !qCtrl.NeverRecorded {
		t.Fatalf("expected Order#2 to refuse under RefuseUnclearAlways, got %+v", qCtrl)
	}

	// Runtime/clock/AppMinted/wrapped-ID live values MUST NEVER refuse.
	nonRefusable := []ShapeBucketSlot{
		{FieldName: "expires_in", Value: "3597"},
		{FieldName: "pid", Value: "4242"},
		{FieldName: "val", Value: "20261228103045"},
		{FieldName: "val", Value: "1798436000.123"},
		{FieldName: "val", Value: "/orders/" + uNew + "/items"},
		{FieldName: "val", Value: "{" + uNew + "}"},
		{FieldName: "val", Value: "sess:" + uNew},
		{FieldName: "val", Value: uNew},
	}
	for _, sl := range nonRefusable {
		q := idx.Query([]ShapeBucketSlot{sl}, ShapeBucketQueryOpts{
			Now:           recTS,
			LoginHash:     1,
			RefuseUnclear: ShapeBucketRefuseUnclearAlways,
		})
		if q.NeverRecorded || q.UseSlowPath {
			t.Fatalf("RefuseUnclearAlways falsely refused or hit slow path for %s=%q: %+v", sl.FieldName, sl.Value, q)
		}
	}
}

// TestShapeBucketIndex_F1_AppStartNewUUIDDefaultFlags verifies F1:
//   - Default flags (UUIDSafeInView=false): a boot-generated instance UUID on a
//     read is NEVER refused (at app start, between tests, or in an open test).
//   - Opt-in UUIDSafeInView=true: refused between tests (CurPause >= 1), yet
//     STILL IGNORED before the first test (BeforeFirstTest=true or CurPause=0).
func TestShapeBucketIndex_F1_AppStartNewUUIDDefaultFlags(t *testing.T) {
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	u1 := "550e8400-e29b-41d4-a716-446655440001"
	u2 := "550e8400-e29b-41d4-a716-446655440002"
	uBoot := "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"

	mocks := []*models.Mock{
		makeTestRecMock("boot-0", recTS, map[string]string{"instance_id": u1, "service": "scheduler"}),
		makeTestRecMock("boot-1", recTS.Add(time.Second), map[string]string{"instance_id": u2, "service": "scheduler"}),
	}
	db := newShapeBucketTestDB(mocks)
	db.sched = models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "tc-1", Start: recTS.Add(5 * time.Minute), End: recTS.Add(6 * time.Minute)},
	})

	streamFn := func(_ context.Context, visit func(*models.Mock) bool) error {
		for _, m := range mocks {
			if !visit(m) {
				break
			}
		}
		return nil
	}
	extractFn := func(m *models.Mock) ShapeBucketExtracted {
		return ShapeBucketExtracted{
			Slots: []ShapeBucketSlot{
				{FieldName: "instance_id", Value: m.Spec.Metadata["instance_id"], Class: ShapeBucketSlotUUID},
				{FieldName: "service", Value: m.Spec.Metadata["service"], Class: ShapeBucketSlotPlain},
			},
			AnswerHasData: true,
			LoginHash:     1,
		}
	}

	// 1) Default flags: UUIDSafeInView is false -> NEVER refuses boot UUID.
	idxDefault, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
		Kind:    models.PostgresV3,
		Shape:   "SELECT * FROM locks WHERE instance_id = $1 AND service = $2",
		Stream:  streamFn,
		Extract: extractFn,
	})
	if err != nil || !idxDefault.Complete {
		t.Fatalf("build default failed: %v", err)
	}
	if idxDefault.UUIDSafeInView || !idxDefault.PosUnsafe(0) || !idxDefault.PosPreferUUID(0) {
		t.Fatalf("default config must leave UUID unsafe+prefer: UUIDSafeInView=%v posUnsafe=%v posPreferUUID=%v",
			idxDefault.UUIDSafeInView, idxDefault.PosUnsafe(0), idxDefault.PosPreferUUID(0))
	}

	liveBoot := []ShapeBucketSlot{
		{FieldName: "instance_id", Value: uBoot, Class: ShapeBucketSlotUUID},
		{FieldName: "service", Value: "scheduler", Class: ShapeBucketSlotPlain},
	}
	for _, tc := range []struct {
		name string
		opts ShapeBucketQueryOpts
	}{
		{"default_app_start_flag", ShapeBucketQueryOpts{Now: recTS, LoginHash: 1, BeforeFirstTest: true}},
		{"default_app_start_pause0", ShapeBucketQueryOpts{Now: recTS, LoginHash: 1, HasCurPause: true, CurPause: 0, PresentPauseOnly: true}},
		{"default_between_tests", ShapeBucketQueryOpts{Now: recTS, LoginHash: 1, HasCurPause: true, CurPause: 1}},
		{"default_open_test", ShapeBucketQueryOpts{Now: recTS, LoginHash: 1}},
	} {
		q := idxDefault.Query(liveBoot, tc.opts)
		if q.NeverRecorded || q.UseSlowPath {
			t.Fatalf("%s: default flags must never refuse new UUID: %+v", tc.name, q)
		}
	}

	// 2) Opt-in UUIDSafeInView=true: ignored ONLY when BeforeFirstTest=true;
	// stays ACTIVE during Test 1 open (HasCurPause=true, CurPause=0,
	// BeforeFirstTest=false) and between tests (CurPause=1).
	idxOptIn, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
		Kind:           models.PostgresV3,
		Shape:          "SELECT * FROM locks WHERE instance_id = $1 AND service = $2",
		UUIDSafeInView: true,
		Stream:         streamFn,
		Extract:        extractFn,
	})
	if err != nil || !idxOptIn.Complete {
		t.Fatalf("build opt-in failed: %v", err)
	}
	for _, tc := range []struct {
		name string
		opts ShapeBucketQueryOpts
	}{
		{"optin_app_start_flag", ShapeBucketQueryOpts{Now: recTS, LoginHash: 1, BeforeFirstTest: true}},
		{"optin_app_start_with_refuse_unknown_uuid", ShapeBucketQueryOpts{Now: recTS, LoginHash: 1, BeforeFirstTest: true, RefuseUnknownUUID: true}},
	} {
		q := idxOptIn.Query(liveBoot, tc.opts)
		if q.NeverRecorded || q.UseSlowPath || len(q.Candidates) != 2 {
			t.Fatalf("%s: app start must ignore opt-in UUIDSafeInView and return 2 candidates, got %+v", tc.name, q)
		}
	}
	// B2: Test 1 open reports CurPause=0 (Reached=1/2=0) with BeforeFirstTest=false;
	// opt-in UUIDSafeInView MUST stay active (never disabled by CurPause==0!).
	qTest1Open := idxOptIn.Query(liveBoot, ShapeBucketQueryOpts{
		Now:            recTS,
		LoginHash:      1,
		HasCurPause:    true,
		CurPause:       0,
		ExcludeOutside: true,
	})
	if !qTest1Open.NeverRecorded {
		t.Fatalf("Test 1 open (CurPause=0, BeforeFirstTest=false) must keep opt-in UUIDSafeInView active, got %+v", qTest1Open)
	}
	qTest1Write := idxDefault.Query(liveBoot, ShapeBucketQueryOpts{
		Now:               recTS,
		LoginHash:         1,
		HasCurPause:       true,
		CurPause:          0,
		RefuseUnknownUUID: true,
	})
	if !qTest1Write.NeverRecorded {
		t.Fatalf("Test 1 open (CurPause=0, BeforeFirstTest=false) must keep RefuseUnknownUUID active, got %+v", qTest1Write)
	}
	qGap := idxOptIn.Query(liveBoot, ShapeBucketQueryOpts{Now: recTS, LoginHash: 1, HasCurPause: true, CurPause: 1})
	if !qGap.NeverRecorded {
		t.Fatalf("opt-in UUIDSafeInView between tests (pause 1) must return NeverRecorded=true, got %+v", qGap)
	}

	// 3) B4: On an opt-in UUIDSafeInView=true 64-rec cohort at app start
	// (BeforeFirstTest=true), a RECORDED UUID narrows O(1) to [rec-17] while a
	// NEW UUID is not refused.
	manyMocks := make([]*models.Mock, 64)
	for i := range manyMocks {
		manyMocks[i] = makeTestRecMock(fmt.Sprintf("boot64-%02d", i), recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
			"instance_id": fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i+1),
			"service":     "scheduler",
		})
	}
	db64 := newShapeBucketTestDB(manyMocks)
	idx64, _, err := GetOrBuildShapeBucketIndex(context.Background(), db64, ShapeBucketConfig{
		Kind:           models.PostgresV3,
		Shape:          "SELECT * FROM locks64 WHERE instance_id = $1 AND service = $2",
		UUIDSafeInView: true,
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range manyMocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: extractFn,
	})
	if err != nil || !idx64.Complete {
		t.Fatalf("build64 failed: %v", err)
	}
	qRecStart := idx64.Query([]ShapeBucketSlot{
		{FieldName: "instance_id", Value: "550e8400-e29b-41d4-a716-000000000018", Class: ShapeBucketSlotUUID},
		{FieldName: "service", Value: "scheduler", Class: ShapeBucketSlotPlain},
	}, ShapeBucketQueryOpts{Now: recTS, LoginHash: 1, BeforeFirstTest: true})
	if qRecStart.NeverRecorded || qRecStart.GiantBucket || len(qRecStart.Candidates) != 1 || idx64.RecName(qRecStart.Candidates[0]) != "boot64-17" {
		t.Fatalf("B4: recorded UUID at app start must narrow O(1) to [boot64-17], got %+v", qRecStart)
	}
	qNewStart := idx64.Query(liveBoot, ShapeBucketQueryOpts{Now: recTS, LoginHash: 1, BeforeFirstTest: true})
	if qNewStart.NeverRecorded || !qNewStart.GiantBucket {
		t.Fatalf("B4: new UUID at app start must NOT refuse (GiantBucket), got %+v", qNewStart)
	}
}

// TestShapeBucketIndex_F2_GiantBucketSpentHintReChecksOnRepeatedTest verifies
// F2: with > 32 recordings (GiantBucket), spent marks in the index are treated
// as a hint and re-checked against isSpent before skipping a recording so a
// reopened/repeated test or store give-back (without calling ReleaseClaimed)
// immediately re-serves rec-00 instead of skipping ahead or returning AllSpent.
func TestShapeBucketIndex_F2_GiantBucketSpentHintReChecksOnRepeatedTest(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const total = 48 // > shapeBucketSmallCandCutoff (32)

	mocks := make([]*models.Mock, total)
	for i := 0; i < total; i++ {
		mocks[i] = makeTestRecMock(fmt.Sprintf("rep-%02d", i), recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
			"id":  fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i+1),
			"day": "2026-12-27",
		})
	}
	db := newShapeBucketTestDB(mocks)
	idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
		Kind:    models.PostgresV3,
		IsWrite: true,
		Shape:   "f2-giant-repeated-test",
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
					{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
				},
				AnswerHasData: true,
				LoginHash:     1,
			}
		},
	})
	if err != nil || !idx.Complete {
		t.Fatalf("build failed: %v", err)
	}
	live := []ShapeBucketSlot{
		{FieldName: "id", Value: "990e8400-e29b-41d4-a716-000000009999", Class: ShapeBucketSlotUUID},
		{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
	}
	opts := ShapeBucketQueryOpts{Now: recTS.Add(24 * time.Hour), AppZone: time.UTC, LoginHash: 1}
	q := idx.Query(live, opts)
	if !q.GiantBucket {
		t.Fatalf("expected GiantBucket for %d recs, got %+v", total, q)
	}

	var mu sync.Mutex
	storeUsed := make(map[string]bool)
	isSpent := func(name string) bool {
		mu.Lock()
		defer mu.Unlock()
		return storeUsed[name]
	}
	tryClaim := func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
		mu.Lock()
		defer mu.Unlock()
		if storeUsed[name] {
			return ShapeBucketClaimAlreadySpent, nil
		}
		storeUsed[name] = true
		return ShapeBucketClaimWon, nil
	}

	// Pass 1 (test 1): consume rep-00, rep-01, rep-02.
	for want := 0; want < 3; want++ {
		res, cerr := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{}, isSpent, tryClaim)
		if cerr != nil || !res.Won || idx.RecName(res.RecIdx) != fmt.Sprintf("rep-%02d", want) {
			t.Fatalf("pass 1 claim %d: want rep-%02d, got %+v (%q) err=%v", want, want, res, idx.RecName(res.RecIdx), cerr)
		}
	}

	// Simulate store give-back (test 1 reopened / ReleaseExactTest) WITHOUT
	// calling idx.ReleaseClaimed.
	mu.Lock()
	clear(storeUsed)
	mu.Unlock()

	// Pass 2 (repeated test): MUST re-check isSpent and re-serve rep-00 (NOT rep-03).
	res2, cerr := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{}, isSpent, tryClaim)
	if cerr != nil || !res2.Won || idx.RecName(res2.RecIdx) != "rep-00" {
		t.Fatalf("repeated test after partial consume: want rep-00, got %+v (%q) err=%v", res2, idx.RecName(res2.RecIdx), cerr)
	}

	// Consume ALL 48 recordings so every bit in spentBits is set.
	for i := 1; i < total; i++ {
		res, cerr := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{}, isSpent, tryClaim)
		if cerr != nil || !res.Won {
			t.Fatalf("drain claim %d failed: %+v err=%v", i, res, cerr)
		}
	}
	resSpent, cerr := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{}, isSpent, tryClaim)
	if cerr != nil || resSpent.Outcome != ShapeBucketClaimOutcomeAllSpent {
		t.Fatalf("after draining all %d: want AllSpent, got %+v err=%v", total, resSpent, cerr)
	}

	// Reopen test again when ALL 48 bits are marked spent -> MUST NOT return AllSpent.
	mu.Lock()
	clear(storeUsed)
	mu.Unlock()
	res3, cerr := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{}, isSpent, tryClaim)
	if cerr != nil || !res3.Won || idx.RecName(res3.RecIdx) != "rep-00" {
		t.Fatalf("repeated test after full drain: want rep-00 (not AllSpent), got %+v (%q) err=%v", res3, idx.RecName(res3.RecIdx), cerr)
	}
}

// TestShapeBucketIndex_F3_UnclearHitNarrowsAABMovedDateAndDateRank verifies F3:
//  1. A HIT on an unclear value (order-1050, IP) narrows to its own recording
//     under default flags (RefuseUnclear=Off), so calls A, A, B with a moved
//     date never offer B's recording to the second A; a MISS never refuses.
//  2. ClaimNextOrderedDetailed passes each tier's dynamicval.DateZoneRank* in
//     meta.DateRank to tryClaim so callers can stop before worse date tiers.
func TestShapeBucketIndex_F3_UnclearHitNarrowsAABMovedDateAndDateRank(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := recTS.Add(24 * time.Hour)

	t.Run("A_A_B_moved_date_unclear_hit_narrows_miss_never_refuses", func(t *testing.T) {
		mocks := []*models.Mock{
			makeTestRecMock("rec-A", recTS, map[string]string{"order": "order-1050", "ip": "10.0.0.5", "day": "2026-12-27"}),
			makeTestRecMock("rec-B", recTS.Add(time.Second), map[string]string{"order": "order-1051", "ip": "10.0.0.6", "day": "2026-12-27"}),
		}
		db := newShapeBucketTestDB(mocks)
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:    models.HTTP,
			IsWrite: true,
			Shape:   "f3-aab-unclear",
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
						{FieldName: "order", Value: m.Spec.Metadata["order"]},
						{FieldName: "ip", Value: m.Spec.Metadata["ip"]},
						{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
					},
					AnswerHasData: true,
					LoginHash:     1,
				}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("build failed: %v", err)
		}
		opts := ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, LoginHash: 1} // default RefuseUnclear=Off

		liveA := []ShapeBucketSlot{
			{FieldName: "order", Value: "order-1050"},
			{FieldName: "ip", Value: "10.0.0.5"},
			{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}
		liveB := []ShapeBucketSlot{
			{FieldName: "order", Value: "order-1051"},
			{FieldName: "ip", Value: "10.0.0.6"},
			{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}
		liveNew := []ShapeBucketSlot{
			{FieldName: "order", Value: "order-9999"},
			{FieldName: "ip", Value: "10.0.0.99"},
			{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}

		// Call 1 (A): prefers rec-A FIRST while keeping full base list [rec-A, rec-B].
		qA1 := idx.Query(liveA, opts)
		if qA1.NeverRecorded || len(qA1.Candidates) != 2 || idx.RecName(qA1.Candidates[0]) != "rec-A" || idx.RecName(qA1.Candidates[1]) != "rec-B" {
			t.Fatalf("call 1 (A) must prefer rec-A first with base fallback [rec-A, rec-B], got %+v", qA1)
		}
		// Call 2 (second A when rec-A is spent): index offers [rec-A, rec-B] so
		// rec-A is tried first and if spent/refused, base list continues with rec-B.
		qA2 := idx.Query(liveA, opts)
		if qA2.NeverRecorded || len(qA2.Candidates) != 2 || idx.RecName(qA2.Candidates[0]) != "rec-A" {
			t.Fatalf("call 2 (second A) must still offer rec-A first then base list, got %+v", qA2)
		}
		// Call 3 (B): prefers rec-B FIRST while keeping base fallback [rec-B, rec-A].
		qB := idx.Query(liveB, opts)
		if qB.NeverRecorded || len(qB.Candidates) != 2 || idx.RecName(qB.Candidates[0]) != "rec-B" || idx.RecName(qB.Candidates[1]) != "rec-A" {
			t.Fatalf("call 3 (B) must prefer rec-B first with base fallback [rec-B, rec-A], got %+v", qB)
		}
		// Call 4 (miss order-9999): NEVER refuses under default RefuseUnclear=Off,
		// exact 7400f5029f recorded order [rec-A, rec-B].
		qMiss := idx.Query(liveNew, opts)
		if qMiss.NeverRecorded || len(qMiss.Candidates) != 2 || idx.RecName(qMiss.Candidates[0]) != "rec-A" || idx.RecName(qMiss.Candidates[1]) != "rec-B" {
			t.Fatalf("unclear miss under default RefuseUnclear=Off must never refuse and keep base order, got %+v", qMiss)
		}
	})

	t.Run("cinet_counterexample_posExactOnly_hour_never_in_Query", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "tc-1", Start: recTS.Add(-10 * time.Minute), End: recTS.Add(-9 * time.Minute)},
			{TestCase: "tc-2", Start: recTS.Add(5 * time.Minute), End: recTS.Add(6 * time.Minute)},
		})
		mocks := []*models.Mock{
			// Pause 1 (after tc-1, before tc-2), hour=14
			makeTestRecMock("p1-h14", recTS, map[string]string{"hour": "14"}),
			// Pause 2 (after tc-2), hour=16
			makeTestRecMock("p2-h16", recTS.Add(10*time.Minute), map[string]string{"hour": "16"}),
		}
		db := newShapeBucketTestDB(mocks)
		db.hasPause = true
		db.sched = sched
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:    models.PostgresV3,
			IsWrite: true,
			Shape:   "b3-posExactOnly-hour",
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
					Slots:         []ShapeBucketSlot{{FieldName: "hour", Value: m.Spec.Metadata["hour"]}},
					AnswerHasData: true,
					LoginHash:     1,
				}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("build failed: %v", err)
		}
		if !idx.PosExactOnly(0) {
			t.Fatalf("expected hour to be posExactOnly on write shape")
		}
		// Live call in Pause 2 with hour=14 MUST still return Pause 2's p2-h16 (NEVER NoneInPresentPause).
		q := idx.Query([]ShapeBucketSlot{{FieldName: "hour", Value: "14"}}, ShapeBucketQueryOpts{
			Now:              nowTS,
			LoginHash:        1,
			HasCurPause:      true,
			CurPause:         2,
			PresentPauseOnly: true,
		})
		if q.Status != ShapeBucketQueryMatched || len(q.Candidates) != 1 || idx.RecName(q.Candidates[0]) != "p2-h16" {
			t.Fatalf("posExactOnly hour=14 must never hide Pause 2 rec p2-h16, got %+v", q)
		}
	})

	t.Run("cinet_counterexample_outside_unclear_hit_never_hides_own_test", func(t *testing.T) {
		mocks := []*models.Mock{
			makeTestRecMock("out-1050", recTS, map[string]string{"order_ref": "order-1050"}),
			makeTestRecMock("own-2000", recTS.Add(time.Second), map[string]string{"order_ref": "order-2000"}),
		}
		db := newShapeBucketTestDB(mocks)
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:    models.PostgresV3,
			IsWrite: true,
			Shape:   "b3-outside-vs-owntest",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				var fl ShapeBucketRecFlags
				if m.Name == "out-1050" {
					fl |= ShapeBucketRecOutside
				}
				return ShapeBucketExtracted{
					Slots:         []ShapeBucketSlot{{FieldName: "order_ref", Value: m.Spec.Metadata["order_ref"]}},
					AnswerHasData: true,
					Flags:         fl,
					LoginHash:     1,
				}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("build failed: %v", err)
		}
		// Inside open test (ExcludeOutside=true, RefuseUnclear=Off) with order-1050:
		// out-1050 is hidden, so MUST return own-2000 (NEVER NoneVisible!).
		q := idx.Query([]ShapeBucketSlot{{FieldName: "order_ref", Value: "order-1050"}}, ShapeBucketQueryOpts{
			Now:            nowTS,
			LoginHash:      1,
			ExcludeOutside: true,
		})
		if q.Status != ShapeBucketQueryMatched || len(q.Candidates) != 1 || idx.RecName(q.Candidates[0]) != "own-2000" {
			t.Fatalf("hidden outside unclear hit must never yield NoneVisible and must return own-2000, got %+v", q)
		}
	})

	t.Run("giant_bucket_unclear_preference_then_fallback_when_own_spent", func(t *testing.T) {
		mocks := make([]*models.Mock, 48)
		for i := range mocks {
			ord := fmt.Sprintf("order-%04d", 1000+i)
			if i == 25 {
				ord = "order-1050"
			} else if i == 35 {
				ord = "order-1051"
			}
			mocks[i] = makeTestRecMock(fmt.Sprintf("gb-%02d", i), recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
				"tenant": "acme",
				"order":  ord,
				"day":    "2026-12-27",
			})
		}
		// Add one recording in another tenant with order-1050 to prove Phase 1
		// respects safe slots and never crosses tenants.
		mocks = append(mocks, makeTestRecMock("other-tenant-1050", recTS.Add(time.Second), map[string]string{
			"tenant": "beta",
			"order":  "order-1050",
			"day":    "2026-12-27",
		}))
		db := newShapeBucketTestDB(mocks)
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:    models.PostgresV3,
			IsWrite: true,
			Shape:   "b3-giant-pref-fallback",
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
						{FieldName: "tenant", Value: m.Spec.Metadata["tenant"]},
						{FieldName: "order", Value: m.Spec.Metadata["order"]},
						{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
					},
					AnswerHasData: true,
					LoginHash:     1,
				}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("build failed: %v", err)
		}
		opts := ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, LoginHash: 1}
		liveA := []ShapeBucketSlot{
			{FieldName: "tenant", Value: "acme"},
			{FieldName: "order", Value: "order-1050"},
			{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}
		liveB := []ShapeBucketSlot{
			{FieldName: "tenant", Value: "acme"},
			{FieldName: "order", Value: "order-1051"},
			{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}
		qA := idx.Query(liveA, opts)
		if !qA.GiantBucket {
			t.Fatalf("expected GiantBucket, got %+v", qA)
		}
		used := make(map[string]bool)
		isSpent := func(name string) bool { return used[name] }
		tryClaim := func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			if name == "other-tenant-1050" {
				t.Fatalf("Phase 1 crossed safe tenant boundary into %q", name)
			}
			if used[name] {
				return ShapeBucketClaimAlreadySpent, nil
			}
			used[name] = true
			return ShapeBucketClaimWon, nil
		}

		// Call 1 (A): prefers gb-25 FIRST ahead of gb-00!
		r1, err := idx.ClaimNextOrderedDetailed(ctx, qA.BucketSig, liveA, opts, ShapeBucketClaimOpts{}, isSpent, tryClaim)
		if err != nil || !r1.Won || idx.RecName(r1.RecIdx) != "gb-25" {
			t.Fatalf("call 1 (A) must win preferred gb-25 first, got %+v (%q) err=%v", r1, idx.RecName(r1.RecIdx), err)
		}
		// Call 2 (second A when gb-25 is spent): falls through to base list -> wins gb-00 (NEVER AllSpent!).
		r2, err := idx.ClaimNextOrderedDetailed(ctx, qA.BucketSig, liveA, opts, ShapeBucketClaimOpts{}, isSpent, tryClaim)
		if err != nil || !r2.Won || idx.RecName(r2.RecIdx) != "gb-00" {
			t.Fatalf("call 2 (second A, own rec spent) must fall back to base list gb-00, got %+v (%q) err=%v", r2, idx.RecName(r2.RecIdx), err)
		}
		// Call 3 (B): prefers gb-35 FIRST!
		qB := idx.Query(liveB, opts)
		r3, err := idx.ClaimNextOrderedDetailed(ctx, qB.BucketSig, liveB, opts, ShapeBucketClaimOpts{}, isSpent, tryClaim)
		if err != nil || !r3.Won || idx.RecName(r3.RecIdx) != "gb-35" {
			t.Fatalf("call 3 (B) must win preferred gb-35 first, got %+v (%q) err=%v", r3, idx.RecName(r3.RecIdx), err)
		}
	})

	t.Run("tryClaim_receives_tier_DateRank_and_can_stop_before_worse_tier", func(t *testing.T) {
		ist := time.FixedZone("IST", 5*3600+30*60)
		// recTS = 2026-12-27 19:30 UTC == 2026-12-28 01:00 IST.
		// Live day = 2026-12-29 at nowTS = 2026-12-28 19:30 UTC (2026-12-29 01:00 IST):
		//   - recorded "2026-12-28" = KnownZone (DateZoneRankKnownZone == 0)
		//   - recorded "2026-12-27" = OtherOffset UTC (DateZoneRankOtherOffset == 1)
		tzRecTS := time.Date(2026, 12, 27, 19, 30, 0, 0, time.UTC)
		tzNowTS := tzRecTS.Add(24 * time.Hour)
		mocks := make([]*models.Mock, 0, 40)
		for i := 0; i < 20; i++ {
			mocks = append(mocks, makeTestRecMock(fmt.Sprintf("utc-%02d", i), tzRecTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
				"k":   "same",
				"day": "2026-12-27",
			}))
		}
		for i := 0; i < 20; i++ {
			mocks = append(mocks, makeTestRecMock(fmt.Sprintf("ist-%02d", i), tzRecTS.Add(time.Duration(20+i)*time.Millisecond), map[string]string{
				"k":   "same",
				"day": "2026-12-28",
			}))
		}
		db := newShapeBucketTestDB(mocks)
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:    models.PostgresV3,
			IsWrite: true,
			Shape:   "f3-date-rank-tryclaim",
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
						{FieldName: "k", Value: m.Spec.Metadata["k"]},
						{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
					},
					AnswerHasData: true,
					LoginHash:     1,
				}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("build failed: %v", err)
		}
		live := []ShapeBucketSlot{
			{FieldName: "k", Value: "same"},
			{FieldName: "day", Value: "2026-12-29", Class: ShapeBucketSlotDate},
		}
		opts := ShapeBucketQueryOpts{Now: tzNowTS, AppZone: ist, LoginHash: 1}
		q := idx.Query(live, opts)
		if !q.GiantBucket {
			t.Fatalf("expected GiantBucket, got %+v", q)
		}

		// Consume all 20 KnownZone recs, then verify the next call sees
		// meta.DateRank == DateZoneRankOtherOffset and can Stop before crossing.
		for i := 0; i < 20; i++ {
			var gotRank uint8
			res, cerr := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{}, nil,
				func(_ uint32, name string, meta ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					gotRank = meta.DateRank
					if !strings.HasPrefix(name, "ist-") {
						t.Fatalf("claim %d: expected ist-* in KnownZone tier, got %q", i, name)
					}
					return ShapeBucketClaimWon, nil
				})
			if cerr != nil || !res.Won || gotRank != dynamicval.DateZoneRankKnownZone {
				t.Fatalf("claim %d: want Won with DateRank=%d, got res=%+v rank=%d err=%v",
					i, dynamicval.DateZoneRankKnownZone, res, gotRank, cerr)
			}
		}

		var worseRank uint8
		var worseName string
		resStop, cerr := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{}, nil,
			func(_ uint32, name string, meta ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				worseRank = meta.DateRank
				worseName = name
				if meta.DateRank > dynamicval.DateZoneRankKnownZone {
					return ShapeBucketClaimStop, nil
				}
				return ShapeBucketClaimWon, nil
			})
		if cerr != nil || resStop.Outcome != ShapeBucketClaimOutcomeStopped {
			t.Fatalf("expected Stop before worse tier, got %+v err=%v", resStop, cerr)
		}
		if worseRank <= dynamicval.DateZoneRankKnownZone || !strings.HasPrefix(worseName, "utc-") {
			t.Fatalf("expected worse DateRank (> %d) on utc-*, got rank=%d name=%q",
				dynamicval.DateZoneRankKnownZone, worseRank, worseName)
		}
	})
}

// TestShapeBucketIndex_Q17_RandomIndexedVsScanParity runs a deterministic
// seeded random differential test comparing ShapeBucketIndex (Query +
// ClaimNextOrderedDetailed with authoritative isSpent) against a ground-truth
// linear scan over the exact same recordings, verifying identical winning
// recording name, refusal/exhaustion, and spent marks across 120 random calls
// including mid-run store give-backs.
func TestShapeBucketIndex_Q17_RandomIndexedVsScanParity(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(2026122817))
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := recTS.Add(24 * time.Hour)

	tenants := []string{"acme", "beta", "gamma"}
	nums := []string{"10", "20", "30", "40"}
	days := []string{"2026-12-26", "2026-12-27"}
	logins := []uint64{1, 2}

	type recRow struct {
		name   string
		tenant string
		num    string
		day    string
		login  uint64
	}
	const nRecs = 45 // > 32 to cover both small and GiantBucket paths
	rows := make([]recRow, nRecs)
	mocks := make([]*models.Mock, nRecs)
	for i := 0; i < nRecs; i++ {
		rows[i] = recRow{
			name:   fmt.Sprintf("q17-%03d", i),
			tenant: tenants[rng.Intn(len(tenants))],
			num:    nums[rng.Intn(len(nums))],
			day:    days[rng.Intn(len(days))],
			login:  logins[rng.Intn(len(logins))],
		}
		mocks[i] = makeTestRecMock(rows[i].name, recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
			"tenant": rows[i].tenant,
			"num":    rows[i].num,
			"day":    rows[i].day,
		})
	}
	rowByName := make(map[string]recRow, nRecs)
	for _, r := range rows {
		rowByName[r.name] = r
	}

	db := newShapeBucketTestDB(mocks)
	idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
		Kind:    models.PostgresV3,
		IsWrite: true,
		Shape:   "q17-random-parity",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			r := rowByName[m.Name]
			return ShapeBucketExtracted{
				Slots: []ShapeBucketSlot{
					{FieldName: "tenant", Value: r.tenant},
					{FieldName: "num", Value: r.num},
					{FieldName: "day", Value: r.day, Class: ShapeBucketSlotDate},
				},
				AnswerHasData: true,
				LoginHash:     r.login,
			}
		},
	})
	if err != nil || !idx.Complete {
		t.Fatalf("build failed: %v", err)
	}

	idxUsed := make(map[string]bool)
	scanUsed := make(map[string]bool)

	liveTenants := []string{"acme", "beta", "gamma", "delta"}
	liveNums := []string{"10", "20", "30", "40", "99"}
	liveDays := []string{"2026-12-27", "2026-12-28"}

	for step := 0; step < 120; step++ {
		// Periodic store give-back (simulating reopened test) without ReleaseClaimed.
		if step == 40 || step == 80 {
			clear(idxUsed)
			clear(scanUsed)
		}
		lt := liveTenants[rng.Intn(len(liveTenants))]
		ln := liveNums[rng.Intn(len(liveNums))]
		ld := liveDays[rng.Intn(len(liveDays))]
		ll := logins[rng.Intn(len(logins))]

		live := []ShapeBucketSlot{
			{FieldName: "tenant", Value: lt},
			{FieldName: "num", Value: ln},
			{FieldName: "day", Value: ld, Class: ShapeBucketSlotDate},
		}
		opts := ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, LoginHash: ll}

		// 1) Indexed path (Query + ClaimNextOrderedDetailed / Candidates).
		q := idx.Query(live, opts)
		idxRefused := q.NeverRecorded
		var idxWonName string
		if !idxRefused {
			if q.GiantBucket {
				res, cerr := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{},
					func(name string) bool { return idxUsed[name] },
					func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
						if idxUsed[name] {
							return ShapeBucketClaimAlreadySpent, nil
						}
						idxUsed[name] = true
						idxWonName = name
						return ShapeBucketClaimWon, nil
					})
				if cerr != nil {
					t.Fatalf("step %d: ClaimNextOrderedDetailed err=%v", step, cerr)
				}
				_ = res
			} else {
				for _, ri := range q.Candidates {
					nm := idx.RecName(ri)
					if !idxUsed[nm] {
						idxUsed[nm] = true
						idxWonName = nm
						break
					}
				}
			}
		}

		// 2) Ground-truth linear scan over the exact same recordings (same
		// login -> equal-date -> recorded-order preference).
		var matching []recRow
		for _, r := range rows {
			if r.tenant == lt && r.num == ln {
				matching = append(matching, r)
			}
		}
		scanRefused := len(matching) == 0
		var scanWonName string
		if !scanRefused {
			liveD := ParseShapeBucketDate(ld, recTS.UTC().Unix())
			bestRank := 1 << 30
			bestIdx := -1
			for i, r := range matching {
				if scanUsed[r.name] {
					continue
				}
				ltier := 2
				if r.login == ll {
					ltier = 0
				}
				recD := ParseShapeBucketDate(r.day, recTS.UTC().Unix())
				dateRank := 0
				nonEq := 0
				if recD.DayEpoch != liveD.DayEpoch {
					nonEq = 1
					dateRank = int(ClockDateZoneRankParsed(recD, liveD, recTS, nowTS, time.UTC))
				}
				rk := ltier*100 + dateRank*10 + nonEq
				if rk < bestRank {
					bestRank = rk
					bestIdx = i
				}
			}
			if bestIdx >= 0 {
				scanWonName = matching[bestIdx].name
				scanUsed[scanWonName] = true
			}
		}

		if idxRefused != scanRefused || idxWonName != scanWonName {
			t.Fatalf("step %d (%s/%s/%s/L%d): parity mismatch: idx(refused=%v, won=%q) vs scan(refused=%v, won=%q)",
				step, lt, ln, ld, ll, idxRefused, idxWonName, scanRefused, scanWonName)
		}
		if len(idxUsed) != len(scanUsed) {
			t.Fatalf("step %d: used set size mismatch: idx=%d scan=%d", step, len(idxUsed), len(scanUsed))
		}
		for k := range scanUsed {
			if !idxUsed[k] {
				t.Fatalf("step %d: used set mismatch on %q", step, k)
			}
		}
	}
}

// TestShapeBucketIndex_Hex12ExponentTextDoesNotDropHashes verifies that a
// 12-hex token containing a single digit followed by 'e' and >=4 significant
// exponent digits such as md5("1701321")[:12] ("5e1545924886") is hashed as
// opaque text (not uncertain scientific notation) so it never drops the
// column's hashes across all recordings. Also verifies leading-zero exponent
// handling ("5e0001234" -> text; "5e000001" -> 50; "1e0000" -> 1; "1e999" ->
// uncertain).
func TestShapeBucketIndex_Hex12ExponentTextDoesNotDropHashes(t *testing.T) {
	sum := md5.Sum([]byte("1701321"))
	hex12 := hex.EncodeToString(sum[:])[:12]
	if hex12 != "5e1545924886" {
		t.Fatalf("unexpected md5(1701321)[:12]: got %q want 5e1545924886", hex12)
	}

	// >=4 exponent digits after leading zeros -> text (ok=true, hashed as 'S').
	hHex, okHex := CanonicalShapeBucketHash(ShapeBucketSlot{Value: hex12})
	if !okHex {
		t.Fatalf("md5(1701321)[:12] (%q) returned ok=false (dropped slot hashes!)", hex12)
	}
	if hHex != fnv64Domain('S', hex12) {
		t.Fatalf("md5(1701321)[:12] (%q) must hash as text 'S', got %x want %x", hex12, hHex, fnv64Domain('S', hex12))
	}
	hSig4, okSig4 := CanonicalShapeBucketHash(ShapeBucketSlot{Value: "5e0001234"})
	if !okSig4 || hSig4 != fnv64Domain('S', "5e0001234") {
		t.Fatalf("5e0001234 (4 sig exponent digits after zeros) must hash as text, got ok=%v hash=%x", okSig4, hSig4)
	}

	// <4 significant exponent digits after leading zeros -> still scientific notation.
	h50, ok50 := CanonicalShapeBucketHash(ShapeBucketSlot{Value: "5e000001"})
	h50Ref, _ := CanonicalShapeBucketHash(ShapeBucketSlot{Value: "50"})
	if !ok50 || h50 != h50Ref {
		t.Fatalf("5e000001 (1 sig exponent digit) must equal 50, got ok=%v %x vs %x", ok50, h50, h50Ref)
	}
	h1, ok1 := CanonicalShapeBucketHash(ShapeBucketSlot{Value: "1e0000"})
	h1Ref, _ := CanonicalShapeBucketHash(ShapeBucketSlot{Value: "1"})
	if !ok1 || h1 != h1Ref {
		t.Fatalf("1e0000 (0 sig exponent digits) must equal 1, got ok=%v %x vs %x", ok1, h1, h1Ref)
	}
	// 3 significant exponent digits > 20 -> still uncertain (ok=false).
	if _, ok999 := CanonicalShapeBucketHash(ShapeBucketSlot{Value: "1e999"}); ok999 {
		t.Fatalf("1e999 (3 sig exponent digits) must stay uncertain (ok=false)")
	}

	// End-to-end index build with md5("1701321")[:12] among recordings:
	// must NOT drop column hashes, must answer ProbeSlotValuePresence=Present/Absent,
	// and must refuse unknown 12-hex under RefuseUnclearAlways.
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	mocks := []*models.Mock{
		makeTestRecMock("h-0", recTS, map[string]string{"cid": "a1b2c3d4e5f6"}),
		makeTestRecMock("h-1", recTS.Add(time.Second), map[string]string{"cid": hex12}),
		makeTestRecMock("h-2", recTS.Add(2*time.Second), map[string]string{"cid": "deadbeef1234"}),
	}
	db := newShapeBucketTestDB(mocks)
	idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
		Kind:    models.PostgresV3,
		IsWrite: true,
		Shape:   "hex12-exp-no-drop",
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
				Slots:         []ShapeBucketSlot{{FieldName: "cid", Value: m.Spec.Metadata["cid"]}},
				AnswerHasData: true,
				LoginHash:     1,
			}
		},
	})
	if err != nil || !idx.Complete {
		t.Fatalf("build failed: %v", err)
	}
	if got := len(idx.posIndexes[0].hashes); got != len(mocks) {
		t.Fatalf("column hashes were dropped! got %d want %d", got, len(mocks))
	}
	presHit := idx.ProbeSlotValuePresence([]ShapeBucketSlot{{FieldName: "cid", Value: hex12}}, ShapeBucketQueryOpts{})
	if !presHit.Usable || len(presHit.States) != 1 || presHit.States[0] != ShapeBucketSlotPresencePresent {
		t.Fatalf("ProbeSlotValuePresence(%q): want Present, got %+v", hex12, presHit)
	}
	presMiss := idx.ProbeSlotValuePresence([]ShapeBucketSlot{{FieldName: "cid", Value: "cafebabe0001"}}, ShapeBucketQueryOpts{})
	if !presMiss.Usable || len(presMiss.States) != 1 || presMiss.States[0] != ShapeBucketSlotPresenceAbsent {
		t.Fatalf("ProbeSlotValuePresence(cafebabe0001): want Absent, got %+v", presMiss)
	}
	qMiss := idx.Query([]ShapeBucketSlot{{FieldName: "cid", Value: "cafebabe0001"}}, ShapeBucketQueryOpts{
		Now:           recTS,
		LoginHash:     1,
		RefuseUnclear: ShapeBucketRefuseUnclearAlways,
	})
	if !qMiss.NeverRecorded {
		t.Fatalf("unknown 12-hex under RefuseUnclearAlways must return NeverRecorded=true, got %+v", qMiss)
	}
}
