package integrations

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"sync"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestShapeRefusalIndex_NarrowByWho_30kMasked200Callers_ParityAndLoadBound(t *testing.T) {
	const (
		numCustomers   = 10000
		recsPerCust    = 3
		totalRecs      = numCustomers * recsPerCust // 30,000 masked recordings
		callers        = 200
		earlierCustMax = 50
	)

	recs := make([]*models.Mock, totalRecs)
	byName := make(map[string]*models.Mock, totalRecs)
	for c := 0; c < numCustomers; c++ {
		email := fmt.Sprintf("enc:masked-cust-%05d", c)
		for k := 0; k < recsPerCust; k++ {
			idx := c*recsPerCust + k
			name := fmt.Sprintf("vmailw-%05d-%d", c, k)
			m := &models.Mock{
				Name: name,
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"email":   email,
						"tag":     fmt.Sprintf("item-%d", k),
						"earlier": fmt.Sprintf("%t", c < earlierCustMax && k == 0),
						"answer":  fmt.Sprintf("ans-%05d-%d", c, k),
					},
				},
			}
			recs[idx] = m
			byName[name] = m
		}
	}

	db := newShapeRefusalTestDB()
	var buildLoads atomic.Int64
	cfg := ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "POST:/vmailw-30k-masked",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range recs {
				buildLoads.Add(1)
				if !visit(m) {
					return nil
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
			return ShapeRefusalRecordingFacts{
				Name:        m.Name,
				EarlierTest: m.Spec.Metadata["earlier"] == "true",
				Keys: []ShapeRefusalKey{
					{Field: "body.email", Value: m.Spec.Metadata["email"], Who: true},
				},
			}
		},
	}

	// Build once under singleflight.
	res := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
	if res.Err != nil || res.Status != ShapeRefusalBuildComplete || res.Index == nil {
		t.Fatalf("build failed: status=%v err=%v", res.Status, res.Err)
	}
	if got := buildLoads.Load(); got != totalRecs {
		t.Fatalf("expected 1 build pass (%d loads), got %d", totalRecs, got)
	}
	sum := res.Index.Summary()
	if !sum.Complete || sum.TotalRecordings != totalRecs || !sum.HasWhoPlace || sum.AllWhoDistinct || !sum.HasEarlierTest {
		t.Fatalf("unexpected Summary: %+v", sum)
	}

	// Normal parser decision: given a candidate slice, pick the mock matching
	// (email, tag). Used identically for BOTH slow way (all 30k) and narrowed way.
	decide := func(cands []*models.Mock, email, tag string) string {
		for _, m := range cands {
			if m.Spec.Metadata["email"] == email && m.Spec.Metadata["tag"] == tag {
				return m.Spec.Metadata["answer"]
			}
		}
		return ""
	}

	// 200 concurrent callers of recorded customers (narrowed to 3 own recs each)
	// plus 10 never-recorded customers (Half 1 Query refuses with 0 loads;
	// Half 2 NarrowByWho returns UNKNOWN and never says "none").
	buildLoads.Store(0)
	var hydrateLoads atomic.Int64
	fastAns := make([]string, callers+10)
	fastEarlier := make([]bool, callers+10)
	fastPerCallerLoads := make([]int, callers+10)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < callers+10; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			var email, tag string
			if i < callers {
				cust := (i * 47) % numCustomers
				email = fmt.Sprintf("enc:masked-cust-%05d", cust)
				tag = fmt.Sprintf("item-%d", i%recsPerCust)
			} else {
				email = fmt.Sprintf("enc:unknown-cust-%05d", i)
				tag = "item-0"
			}
			r := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
			liveKey := []ShapeRefusalKey{{Field: "body.email", Value: email, Who: true}}
			nr := r.Index.NarrowByWho(liveKey, nil)
			fastEarlier[i] = nr.SeenInEarlierTest
			if nr.Outcome == ShapeRefusalDefinitelyNone {
				t.Errorf("caller %d NarrowByWho must NEVER return DefinitelyNone", i)
				return
			}
			if i >= callers {
				if nr.Outcome != ShapeRefusalUndecided {
					t.Errorf("unknown caller %d expected NarrowByWho Undecided, got %v", i, nr.Outcome)
				}
				qr := r.Index.Query(liveKey, true, nil)
				if qr.Outcome != ShapeRefusalDefinitelyNone {
					t.Errorf("unknown caller %d expected Half 1 Query DefinitelyNone, got %v", i, qr.Outcome)
				}
				fastAns[i] = ""
				return
			}
			if nr.Outcome != ShapeRefusalHasCandidates {
				t.Errorf("caller %d unexpected Outcome=%v", i, nr.Outcome)
				return
			}
			cands := make([]*models.Mock, 0, len(nr.CandidateNames))
			for _, name := range nr.CandidateNames {
				hydrateLoads.Add(1)
				fastPerCallerLoads[i]++
				cands = append(cands, byName[name])
			}
			fastAns[i] = decide(cands, email, tag)
		}()
	}
	close(start)
	wg.Wait()

	if got := buildLoads.Load(); got != 0 {
		t.Fatalf("expected 0 full-shape stream loads during warm burst, got %d", got)
	}
	for i := 0; i < callers+10; i++ {
		var email, tag string
		var wantEarlier bool
		if i < callers {
			cust := (i * 47) % numCustomers
			email = fmt.Sprintf("enc:masked-cust-%05d", cust)
			tag = fmt.Sprintf("item-%d", i%recsPerCust)
			wantEarlier = cust < earlierCustMax
			if fastPerCallerLoads[i] > recsPerCust {
				t.Fatalf("caller %d loaded %d > customer's own %d recordings", i, fastPerCallerLoads[i], recsPerCust)
			}
		} else {
			email = fmt.Sprintf("enc:unknown-cust-%05d", i)
			tag = "item-0"
			if fastPerCallerLoads[i] != 0 {
				t.Fatalf("unknown caller %d loaded %d recordings (expected 0)", i, fastPerCallerLoads[i])
			}
		}
		slowAns := decide(recs, email, tag)
		if fastAns[i] != slowAns {
			t.Fatalf("caller %d parity mismatch: fast=%q slow=%q", i, fastAns[i], slowAns)
		}
		if fastEarlier[i] != wantEarlier {
			t.Fatalf("caller %d SeenInEarlierTest=%v want %v", i, fastEarlier[i], wantEarlier)
		}
	}
	if got := hydrateLoads.Load(); got != callers*recsPerCust {
		t.Fatalf("expected exact %d customer-only loads for %d callers, got %d", callers*recsPerCust, callers, got)
	}
}

func TestShapeRefusalIndex_NarrowByWho_GuardsAndEdgeCases(t *testing.T) {
	mkMock := func(name string) *models.Mock {
		return &models.Mock{Name: name, Kind: models.HTTP}
	}

	t.Run("nil_stream_error_and_extract_panic_fail_closed", func(t *testing.T) {
		var nilIdx *ShapeRefusalIndex
		if sum := nilIdx.Summary(); sum != (ShapeRefusalSummary{}) {
			t.Fatalf("nil Summary must be zero, got %+v", sum)
		}
		if nr := nilIdx.NarrowByWho([]ShapeRefusalKey{{Field: "body.email", Value: "a@x.com", Who: true}}, nil); nr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("nil NarrowByWho must return Undecided, got %+v", nr)
		}

		dbErr := newShapeRefusalTestDB()
		resErr := LoadOrBuildShapeRefusalIndex(context.Background(), dbErr, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/narrow-stream-err",
			Stream: func(_ context.Context, _ func(*models.Mock) bool) error {
				return errors.New("boom")
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts { return ShapeRefusalRecordingFacts{Name: m.Name} },
		})
		if resErr.Index.Summary().Complete {
			t.Fatalf("stream error must not report Complete")
		}
		if nr := resErr.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.email", Value: "a@x.com", Who: true}}, nil); nr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("stream error index must return Undecided, got %+v", nr)
		}

		dbPan := newShapeRefusalTestDB()
		resPan := LoadOrBuildShapeRefusalIndex(context.Background(), dbPan, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/narrow-extract-panic",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				visit(mkMock("p1"))
				return nil
			},
			Extract: func(_ *models.Mock) ShapeRefusalRecordingFacts { panic("boom") },
		})
		if resPan.Index.Summary().Complete {
			t.Fatalf("extract panic must not report Complete")
		}
		if nr := resPan.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.email", Value: "a@x.com", Who: true}}, nil); nr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("extract panic index must return Undecided, got %+v", nr)
		}
	})

	t.Run("no_who_place_returns_unknown", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		mocks := []*models.Mock{mkMock("pg-1"), mkMock("pg-2")}
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.Postgres,
			Shape: "INSERT:orders_id_only",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				return ShapeRefusalRecordingFacts{
					Name: m.Name,
					Keys: []ShapeRefusalKey{{Field: "id", Value: "gen-" + m.Name, Who: false}},
				}
			},
		})
		sum := res.Index.Summary()
		if !sum.Complete || sum.HasWhoPlace || sum.AllWhoDistinct {
			t.Fatalf("id-only shape summary mismatch: %+v", sum)
		}
		nr := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: "id", Value: "gen-pg-1", Who: true}}, nil)
		if nr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("no-WHO shape must return UNKNOWN (Undecided), got %+v", nr)
		}
	})

	t.Run("all_who_distinct_true_when_unique_and_slice_mutation_isolated", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		mocks := []*models.Mock{mkMock("u1"), mkMock("u2"), mkMock("u3")}
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/unique-who",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				return ShapeRefusalRecordingFacts{
					Name: m.Name,
					Keys: []ShapeRefusalKey{{Field: "body.customer", Value: "c-" + m.Name, Who: true}},
				}
			},
		})
		sum := res.Index.Summary()
		if !sum.Complete || !sum.HasWhoPlace || !sum.AllWhoDistinct || sum.HasEarlierTest {
			t.Fatalf("expected AllWhoDistinct=true, got %+v", sum)
		}
		nr1 := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.customer", Value: "c-u1", Who: true}}, nil)
		if nr1.Outcome != ShapeRefusalHasCandidates || len(nr1.CandidateNames) != 1 || nr1.CandidateNames[0] != "u1" {
			t.Fatalf("unexpected narrow result: %+v", nr1)
		}
		nr1.CandidateNames[0] = "corrupted"
		nr2 := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.customer", Value: "c-u1", Who: true}}, nil)
		if nr2.Outcome != ShapeRefusalHasCandidates || len(nr2.CandidateNames) != 1 || nr2.CandidateNames[0] != "u1" {
			t.Fatalf("slice mutation leaked into index: %+v", nr2)
		}
	})

	t.Run("exact_candidate_cap_boundary_capped_marked_and_order_independent_earlier", func(t *testing.T) {
		dbCap := newShapeRefusalTestDB()
		mocks := []*models.Mock{mkMock("m1"), mkMock("m2"), mkMock("m3")}
		resCap := LoadOrBuildShapeRefusalIndex(context.Background(), dbCap, ShapeRefusalConfig{
			Kind:          models.HTTP,
			Shape:         "POST:/cap-narrow",
			MaxRecordings: 2,
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				return ShapeRefusalRecordingFacts{
					Name: m.Name,
					Keys: []ShapeRefusalKey{{Field: "body.email", Value: "e-" + m.Name, Who: true}},
				}
			},
		})
		if resCap.Index.Summary().Complete {
			t.Fatalf("capped index must report Complete=false")
		}
		if nr := resCap.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.email", Value: "e-m1", Who: true}}, nil); nr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("capped index must return UNKNOWN, got %+v", nr)
		}

		// Exact CandidateCap boundary: candCap=4 succeeds at 4, overflows at 5.
		dbOv := newShapeRefusalTestDB()
		ovMocks := make([]*models.Mock, 0, 11)
		for i := 0; i < 5; i++ {
			ovMocks = append(ovMocks, mkMock(fmt.Sprintf("over-%02d", i)))
		}
		for i := 0; i < 4; i++ {
			ovMocks = append(ovMocks, mkMock(fmt.Sprintf("exact-%02d", i)))
		}
		ovMocks = append(ovMocks, mkMock("cool-01"), mkMock("cool-02"))
		resOv := LoadOrBuildShapeRefusalIndex(context.Background(), dbOv, ShapeRefusalConfig{
			Kind:         models.HTTP,
			Shape:        "POST:/ov-narrow",
			CandidateCap: 4,
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range ovMocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				cust := "over-cust"
				earlier := false
				if len(m.Name) >= 5 && m.Name[:5] == "exact" {
					cust = "exact-cust"
				} else if m.Name[:4] == "cool" {
					cust = "cool-cust"
					earlier = m.Name == "cool-01"
				}
				return ShapeRefusalRecordingFacts{
					Name:        m.Name,
					EarlierTest: earlier,
					Keys:        []ShapeRefusalKey{{Field: "body.email", Value: cust, Who: true}},
				}
			},
		})
		if nrOver := resOv.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.email", Value: "over-cust", Who: true}}, nil); nrOver.Outcome != ShapeRefusalUndecided {
			t.Fatalf("candCap+1 (5 > 4) must return UNKNOWN, got %+v", nrOver)
		}
		nrExact := resOv.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.email", Value: "exact-cust", Who: true}}, nil)
		if nrExact.Outcome != ShapeRefusalHasCandidates || len(nrExact.CandidateNames) != 4 {
			t.Fatalf("exact candCap (4 == 4) must return 4 candidates, got %+v", nrExact)
		}
		if nrMark := resOv.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.email", Value: "cool-cust", Who: true}}, map[string]struct{}{"body.email": {}}); nrMark.Outcome != ShapeRefusalUndecided {
			t.Fatalf("marked WHO field must return UNKNOWN, got %+v", nrMark)
		}
		// Multi-key order-independent SeenInEarlierTest even when first key is absent/early-exits.
		nrMulti := resOv.Index.NarrowByWho([]ShapeRefusalKey{
			{Field: "body.email", Value: "absent-cust", Who: true},
			{Field: "body.email", Value: "cool-cust", Who: true},
		}, nil)
		if nrMulti.Outcome != ShapeRefusalUndecided || !nrMulti.SeenInEarlierTest {
			t.Fatalf("multi-key order-independent SeenInEarlierTest failed: %+v", nrMulti)
		}
	})
}

func TestShapeRefusalIndex_NarrowByWho_Randomized500SeedParity(t *testing.T) {
	rng := rand.New(rand.NewSource(192202))
	for seed := 0; seed < 500; seed++ {
		n := 1 + rng.Intn(18)
		numCusts := 1 + rng.Intn(5)
		candCap := 2 + rng.Intn(5)
		includeUnd := rng.Intn(6) == 0
		includeUnnamed := rng.Intn(7) == 0
		includeSparse := rng.Intn(6) == 0
		includeMark := rng.Intn(7) == 0
		includeListPath := rng.Intn(8) == 0
		includeNonWhoCollision := rng.Intn(7) == 0

		field := "body.email"
		if includeListPath {
			if rng.Intn(2) == 0 {
				field = "body.items[0].email"
			} else {
				field = "body.items.0.email"
			}
		}

		type rec struct {
			name    string
			cust    string
			hasWho  bool
			nonWho  bool
			earlier bool
			und     bool
			mark    string
		}
		specs := make([]rec, n)
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			nm := fmt.Sprintf("r-%d-%d", seed, i)
			if includeUnnamed && i == 0 {
				nm = ""
			}
			r := rec{
				name:    nm,
				cust:    fmt.Sprintf("c-%d", rng.Intn(numCusts)),
				hasWho:  !includeSparse || i != n-1,
				nonWho:  includeNonWhoCollision && i == n-1,
				earlier: rng.Intn(4) == 0,
				und:     includeUnd && i == n-1,
			}
			if includeMark && i == 0 {
				if rng.Intn(2) == 0 {
					r.mark = field
				} else {
					r.mark = "body"
				}
			}
			specs[i] = r
			mocks[i] = &models.Mock{Name: r.name, Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{"idx": fmt.Sprintf("%d", i)}}}
		}

		db := newShapeRefusalTestDB()
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:         models.HTTP,
			Shape:        fmt.Sprintf("narrow-500-seed-%d", seed),
			CandidateCap: candCap,
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				var i int
				_, _ = fmt.Sscanf(m.Spec.Metadata["idx"], "%d", &i)
				r := specs[i]
				var marks []string
				if r.mark != "" {
					marks = []string{r.mark}
				}
				var keys []ShapeRefusalKey
				if r.hasWho {
					keys = append(keys, ShapeRefusalKey{Field: field, Value: r.cust, Who: !r.nonWho})
				}
				return ShapeRefusalRecordingFacts{
					Name:         r.name,
					Undecided:    r.und,
					EarlierTest:  r.earlier,
					MarkedFields: marks,
					Keys:         keys,
				}
			},
		})
		sum := res.Index.Summary()
		if !sum.Complete || sum.TotalRecordings != n {
			t.Fatalf("seed %d summary TotalRecordings=%d want %d (sum=%+v)", seed, sum.TotalRecordings, n, sum)
		}

		for qIdx := 0; qIdx < numCusts+2; qIdx++ {
			cust := fmt.Sprintf("c-%d", qIdx)
			queryWho := qIdx != numCusts+1
			nr := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: field, Value: cust, Who: queryWho}}, nil)

			// Core principle: NarrowByWho NEVER says "none".
			if nr.Outcome == ShapeRefusalDefinitelyNone {
				t.Fatalf("seed %d q %d NarrowByWho MUST NEVER return DefinitelyNone: %+v", seed, qIdx, nr)
			}

			// Compute reference oracle for whether a COMPLETE list is provable.
			anyUnd := false
			anyUnnamed := false
			anyMissingWho := false
			anyMark := false
			var wantNames []string
			wantEarlier := false
			for _, r := range specs {
				if r.name == "" {
					anyUnnamed = true
				}
				if r.mark != "" {
					anyMark = true
				}
				if r.und {
					anyUnd = true
					if r.earlier && r.hasWho && !r.nonWho && r.cust == cust && queryWho {
						wantEarlier = true
					}
					continue
				}
				if !r.hasWho || r.nonWho {
					anyMissingWho = true
					continue
				}
				if r.cust == cust {
					wantNames = append(wantNames, r.name)
					if r.earlier && queryWho {
						wantEarlier = true
					}
				}
			}
			if nr.SeenInEarlierTest != wantEarlier {
				t.Fatalf("seed %d q %d SeenInEarlierTest=%v want %v", seed, qIdx, nr.SeenInEarlierTest, wantEarlier)
			}

			mustBeUnknown := !queryWho || includeListPath || anyUnd || anyUnnamed || anyMissingWho || anyMark || len(wantNames) == 0 || len(wantNames) > candCap
			if mustBeUnknown {
				if nr.Outcome != ShapeRefusalUndecided {
					t.Fatalf("seed %d q %d must be Undecided (list=%v und=%v unnamed=%v miss=%v mark=%v want=%d cap=%d), got %+v",
						seed, qIdx, includeListPath, anyUnd, anyUnnamed, anyMissingWho, anyMark, len(wantNames), candCap, nr)
				}
				continue
			}
			if nr.Outcome != ShapeRefusalHasCandidates {
				t.Fatalf("seed %d q %d expected HasCandidates, got %+v", seed, qIdx, nr)
			}
			gotSorted := append([]string(nil), nr.CandidateNames...)
			sort.Strings(gotSorted)
			sort.Strings(wantNames)
			if fmt.Sprint(gotSorted) != fmt.Sprint(wantNames) {
				t.Fatalf("seed %d q %d candidates=%v want %v", seed, qIdx, gotSorted, wantNames)
			}
		}
	}
}
