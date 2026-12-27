package integrations

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

func allSixteenOutsideAnswerKinds() []OutsideAnswerKind {
	return []OutsideAnswerKind{
		OutsideAnswerKindHTTP,
		OutsideAnswerKindHTTP2,
		OutsideAnswerKindGRPC,
		OutsideAnswerKindMongo,
		OutsideAnswerKindMemcached,
		OutsideAnswerKindCouchbase,
		OutsideAnswerKindZooKeeper,
		OutsideAnswerKindAerospike,
		OutsideAnswerKindKafka,
		OutsideAnswerKindSQS,
		OutsideAnswerKindPulsar,
		OutsideAnswerKindRedis,
		OutsideAnswerKindMySQL,
		OutsideAnswerKindPostgres,
		OutsideAnswerKindSQLServer,
		OutsideAnswerKindGeneric,
	}
}

func makeKindDataMock(name string, at time.Time, payload string) *models.Mock {
	return makeGenericMock(name, at, payload)
}

func TestOutsideChangedCall_FitsAcrossAll16Kinds(t *testing.T) {
	kinds := allSixteenOutsideAnswerKinds()
	if len(kinds) != 16 {
		t.Fatalf("expected 16 OutsideAnswerKind values, got %d", len(kinds))
	}

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "t1", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
		{TestCase: "t2", Start: base.Add(40 * time.Second), End: base.Add(45 * time.Second)},
	})

	streamAll := func(cands []*models.Mock) func(add func(*models.Mock)) error {
		return func(add func(*models.Mock)) error {
			for _, m := range cands {
				add(m)
			}
			return nil
		}
	}

	for _, kind := range kinds {
		kind := kind
		t.Run(string(kind), func(t *testing.T) {
			shape := string(kind) + ":write:/jobs"
			timeDiff := []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}}
			markedDiff := []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent, MarkedOrMasked: true}}

			t.Run("open_test_never_serves_non_fitting_recording", func(t *testing.T) {
				db := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
				mFitUsed := makeKindDataMock("p1-fit-used", base.Add(17*time.Second), `{"row":"row-1"}`)
				mNonFit := makeKindDataMock("p1-nonfit-unused", base.Add(18*time.Second), `{"row":"row-2"}`)
				mLaterFit := makeKindDataMock("p2-fit-later", base.Add(33*time.Second), `{"row":"row-3"}`)
				db.markUsed(mFitUsed.Name)
				cohort := []*models.Mock{mFitUsed, mNonFit, mLaterFit}

				req := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   shape + ":open-refuse",
					AnswerKind: kind,
					Diffs:      timeDiff,
					MockOf:     func(m *models.Mock) *models.Mock { return m },
					Fits:       func(m *models.Mock) bool { return m != mNonFit },
				}
				dec := DecideInOpenTestOutsideChangedCall(db, req, cohort)
				if dec.Action != OutsidePauseRefuse {
					t.Fatalf("open test slice: non-fitting recording must be refused, got %+v", dec)
				}
				decS, err := DecideInOpenTestOutsideChangedCallStream(db, req, streamAll(cohort))
				if err != nil || decS.Action != OutsidePauseRefuse {
					t.Fatalf("open test stream: non-fitting recording must be refused, got %+v err=%v", decS, err)
				}
			})

			t.Run("open_test_serves_fitting_past_earlier_non_fitting", func(t *testing.T) {
				db := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
				mNonFitFirst := makeKindDataMock("p1-nonfit-first", base.Add(17*time.Second), `{"row":"other"}`)
				mFitSecond := makeKindDataMock("p1-fit-second", base.Add(18*time.Second), `{"row":"mine"}`)
				cohort := []*models.Mock{mNonFitFirst, mFitSecond}

				req := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   shape + ":open-fit",
					AnswerKind: kind,
					Diffs:      markedDiff,
					MockOf:     func(m *models.Mock) *models.Mock { return m },
					Fits:       func(m *models.Mock) bool { return m == mFitSecond },
				}
				dec := DecideInOpenTestOutsideChangedCall(db, req, cohort)
				if dec.Action != OutsidePauseServe || dec.Mock != mFitSecond {
					t.Fatalf("open test slice: want Serve(p1-fit-second), got %+v", dec)
				}
				decS, err := DecideInOpenTestOutsideChangedCallStream(db, req, streamAll(cohort))
				if err != nil || decS.Action != OutsidePauseServe || decS.Mock != mFitSecond {
					t.Fatalf("open test stream: want Serve(p1-fit-second), got %+v err=%v", decS, err)
				}
			})

			t.Run("open_test_no_data_shape_refuses_when_nothing_fits_and_allows_when_fit", func(t *testing.T) {
				db := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
				hb1 := makeKindDataMock("hb-1", base.Add(17*time.Second), `{"ok":true}`)
				hb2 := makeKindDataMock("hb-2", base.Add(18*time.Second), `{"ok":true}`)
				db.markUsed(hb1.Name)
				db.markUsed(hb2.Name)
				cohort := []*models.Mock{hb1, hb2}

				reqDiff := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   shape + ":open-hb",
					AnswerKind: kind,
					Diffs:      timeDiff,
					MockOf:     func(m *models.Mock) *models.Mock { return m },
					Fits:       func(*models.Mock) bool { return false },
				}
				if dec := DecideInOpenTestOutsideChangedCall(db, reqDiff, cohort); dec.Action != OutsidePauseRefuse {
					t.Fatalf("open test no-data with zero fits: want Refuse, got %+v", dec)
				}
				reqFit := reqDiff
				reqFit.Fits = func(*models.Mock) bool { return true }
				if dec := DecideInOpenTestOutsideChangedCall(db, reqFit, cohort); dec.Action != OutsidePauseAsToday {
					t.Fatalf("open test no-data with fitting hb: want AsToday, got %+v", dec)
				}
			})

			t.Run("between_tests_present_pause_unused_fit_first_then_different", func(t *testing.T) {
				db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
				mP0NonFit := makeKindDataMock("p0-nonfit", base.Add(2*time.Second), `{"row":"p0"}`)
				mP1NonFit := makeKindDataMock("p1-nonfit", base.Add(17*time.Second), `{"row":"p1-other"}`)
				mP1Fit := makeKindDataMock("p1-fit", base.Add(18*time.Second), `{"row":"p1-mine"}`)
				mP2Fit := makeKindDataMock("p2-fit", base.Add(33*time.Second), `{"row":"p2-mine"}`)
				cohort := []*models.Mock{mP0NonFit, mP1NonFit, mP1Fit, mP2Fit}

				req := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   shape + ":gap-fit",
					AnswerKind: kind,
					Diffs:      timeDiff,
					MockOf:     func(m *models.Mock) *models.Mock { return m },
					Fits:       func(m *models.Mock) bool { return m == mP1Fit || m == mP2Fit },
				}
				// Call 1: unused fit stands in present pause (p1-fit); earlier
				// non-fitting p0-nonfit must not block p1-fit.
				dec1 := DecideOutsideChangedCall(db, req, cohort)
				if dec1.Action != OutsidePauseServe || dec1.Mock != mP1Fit {
					t.Fatalf("gap call 1: want Serve(p1-fit), got %+v", dec1)
				}
				db.markUsed(mP1Fit.Name)

				// Call 2: no unused fit left in present pause -> treated as
				// Different over the full shape: ticks off earlier unused p0-nonfit
				// and refuses (never serves p1-nonfit or steals p2-fit).
				dec2 := DecideOutsideChangedCall(db, req, cohort)
				if dec2.Action != OutsidePauseRefuse || dec2.Reason != OutsidePauseRefuseEarlierUnused || dec2.TickedOff != mP0NonFit.Name {
					t.Fatalf("gap call 2: want Refuse(EarlierUnused, p0-nonfit), got %+v", dec2)
				}

				// Call 3 (slice & stream): no earlier unused left, only p1-nonfit
				// and future p2-fit remain -> MUST refuse, never serve p1-nonfit.
				dec3 := DecideOutsideChangedCall(db, req, cohort)
				if dec3.Action != OutsidePauseRefuse || dec3.Reason != OutsidePauseRefuseNoPresentPause {
					t.Fatalf("gap call 3 slice: want Refuse(NoPresentPause), got %+v", dec3)
				}
				dec3S, err := DecideOutsideChangedCallStream(db, req, streamAll(cohort))
				if err != nil || dec3S.Action != OutsidePauseRefuse || dec3S.Reason != OutsidePauseRefuseNoPresentPause {
					t.Fatalf("gap call 3 stream: want Refuse(NoPresentPause), got %+v err=%v", dec3S, err)
				}
			})

			t.Run("between_tests_no_schedule_never_serves_non_fit", func(t *testing.T) {
				db := newStubOutsideWriteDB(nil, 0, true, true)
				m1 := makeKindDataMock("ns-1", base.Add(2*time.Second), `{"row":"1"}`)
				m2 := makeKindDataMock("ns-2", base.Add(3*time.Second), `{"row":"2"}`)
				req := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   shape + ":nosched",
					AnswerKind: kind,
					Diffs:      timeDiff,
					MockOf:     func(m *models.Mock) *models.Mock { return m },
					Fits:       func(*models.Mock) bool { return false },
				}
				if dec := DecideOutsideChangedCall(db, req, []*models.Mock{m1, m2}); dec.Action != OutsidePauseRefuse {
					t.Fatalf("no-schedule zero fits: want Refuse, got %+v", dec)
				}
			})

			t.Run("missing_fits_multi_recording_returns_fallback_released", func(t *testing.T) {
				m0 := makeKindDataMock("nil-p0", base.Add(2*time.Second), `{"row":"0"}`)
				m1 := makeKindDataMock("nil-p1", base.Add(18*time.Second), `{"row":"1"}`)
				cohort := []*models.Mock{m0, m1}

				dbGap := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
				reqNil := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   shape + ":nil-fits",
					AnswerKind: kind,
					Diffs:      timeDiff,
					MockOf:     func(m *models.Mock) *models.Mock { return m },
				}
				decGap := DecideOutsideChangedCall(dbGap, reqNil, cohort)
				if decGap.Action != OutsidePauseFallbackReleased || decGap.TickedOff != "" {
					t.Fatalf("missing Fits gap slice: want FallbackReleased with no tick-off, got %+v", decGap)
				}
				decGapS, err := DecideOutsideChangedCallStream(dbGap, reqNil, streamAll(cohort))
				if err != nil || decGapS.Action != OutsidePauseFallbackReleased || decGapS.TickedOff != "" {
					t.Fatalf("missing Fits gap stream: want FallbackReleased, got %+v err=%v", decGapS, err)
				}
				if IsTickedOffForChangedOutsideCalls(dbGap, nil, m0.Name) {
					t.Fatalf("missing Fits must never tick off earlier recording %s", m0.Name)
				}

				dbOpen := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
				decOpen := DecideInOpenTestOutsideChangedCall(dbOpen, reqNil, cohort)
				if decOpen.Action != OutsidePauseFallbackReleased {
					t.Fatalf("missing Fits open slice: want FallbackReleased, got %+v", decOpen)
				}
				decOpenS, err := DecideInOpenTestOutsideChangedCallStream(dbOpen, reqNil, streamAll(cohort))
				if err != nil || decOpenS.Action != OutsidePauseFallbackReleased {
					t.Fatalf("missing Fits open stream: want FallbackReleased, got %+v err=%v", decOpenS, err)
				}
			})
		})
	}
}

func TestOutsideChangedCall_FitsConcurrentRace(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "t1", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
	})
	db := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
	var cohort []*models.Mock
	for i := 0; i < 4; i++ {
		cohort = append(cohort, makeKindDataMock(fmt.Sprintf("fit-%d", i), base.Add(time.Duration(16+i)*time.Second), fmt.Sprintf(`{"id":"fit-%d"}`, i)))
		cohort = append(cohort, makeKindDataMock(fmt.Sprintf("nonfit-%d", i), base.Add(time.Duration(16+i)*time.Second+500*time.Millisecond), fmt.Sprintf(`{"id":"other-%d"}`, i)))
	}

	var claimSlot struct{}
	claims := NewOutsidePauseClaimSet(claimSlot)
	req := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey:   "grpc:write:/race-fits",
		AnswerKind: OutsideAnswerKindGRPC,
		Diffs:      []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
		MockOf:     func(m *models.Mock) *models.Mock { return m },
		IsUsed:     func(m *models.Mock) bool { return claims.IsClaimed(db, m.Name) },
		Fits:       func(m *models.Mock) bool { return strings.HasPrefix(m.Name, "fit-") },
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	served := map[string]int{}
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for attempt := 0; attempt <= len(cohort); attempt++ {
				dec := DecideInOpenTestOutsideChangedCall(db, req, cohort)
				if dec.Action != OutsidePauseServe || dec.Mock == nil {
					return
				}
				if claims.TryClaim(db, dec.Mock.Name) {
					mu.Lock()
					served[dec.Mock.Name]++
					mu.Unlock()
					return
				}
			}
		}()
	}
	wg.Wait()

	if len(served) != 4 {
		t.Fatalf("want exactly 4 fitting recordings served, got %d (%v)", len(served), served)
	}
	for name, cnt := range served {
		if !strings.HasPrefix(name, "fit-") {
			t.Fatalf("non-fitting recording %s was served concurrently", name)
		}
		if cnt != 1 {
			t.Fatalf("recording %s served %d times, want 1", name, cnt)
		}
	}
}

// findMissingFitsCallers parses a Go file and returns positions of any
// OutsideChangedCallRequest composite literal that omits the Fits field.
func findMissingFitsCallers(fset *token.FileSet, filename string, src any) ([]string, error) {
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, err
	}
	var missing []string
	isOutsideReqType := func(expr ast.Expr) bool {
		switch x := expr.(type) {
		case *ast.IndexExpr:
			expr = x.X
		case *ast.IndexListExpr:
			expr = x.X
		}
		switch t := expr.(type) {
		case *ast.Ident:
			return t.Name == "OutsideChangedCallRequest"
		case *ast.SelectorExpr:
			return t.Sel != nil && t.Sel.Name == "OutsideChangedCallRequest"
		}
		return false
	}
	ast.Inspect(file, func(n ast.Node) bool {
		cl, ok := n.(*ast.CompositeLit)
		if !ok || !isOutsideReqType(cl.Type) {
			return true
		}
		hasFits := false
		for _, elt := range cl.Elts {
			kv, okKV := elt.(*ast.KeyValueExpr)
			if !okKV {
				continue
			}
			if id, okID := kv.Key.(*ast.Ident); okID && id.Name == "Fits" {
				if valID, okVal := kv.Value.(*ast.Ident); okVal && valID.Name == "nil" {
					break
				}
				hasFits = true
				break
			}
		}
		if !hasFits {
			pos := fset.Position(cl.Pos())
			missing = append(missing, fmt.Sprintf("%s:%d", pos.Filename, pos.Line))
		}
		return true
	})
	return missing, nil
}

func TestOutsideChangedCall_EveryCallerSetsFits(t *testing.T) {
	// 1. Negative self-tests: verify the AST scanner catches both an omitted
	// Fits field and an explicit Fits: nil.
	badSrc := `package sample
func f() {
	_ = integrations.OutsideChangedCallRequest[*Mock]{
		ShapeKey: "http:POST:/x",
		MockOf:   func(m *Mock) *Mock { return m },
	}
	_ = integrations.OutsideChangedCallRequest[*Mock]{
		ShapeKey: "http:POST:/y",
		MockOf:   func(m *Mock) *Mock { return m },
		Fits:     nil,
	}
}
`
	fsetSelf := token.NewFileSet()
	badHits, err := findMissingFitsCallers(fsetSelf, "synthetic_missing_fits.go", badSrc)
	if err != nil {
		t.Fatalf("self-test parse error: %v", err)
	}
	if len(badHits) != 2 {
		t.Fatalf("AST guard self-test: want 2 missing-Fits violations, got %d (%v)", len(badHits), badHits)
	}

	// 2. Positive self-test: a caller setting Fits passes with 0 violations.
	goodSrc := `package sample
func f() {
	_ = integrations.OutsideChangedCallRequest[*Mock]{
		ShapeKey: "http:POST:/x",
		MockOf:   func(m *Mock) *Mock { return m },
		Fits:     func(m *Mock) bool { return true },
	}
}
`
	goodHits, err := findMissingFitsCallers(fsetSelf, "synthetic_good_fits.go", goodSrc)
	if err != nil {
		t.Fatalf("self-test good parse error: %v", err)
	}
	if len(goodHits) != 0 {
		t.Fatalf("AST guard self-test good caller: want 0 violations, got %v", goodHits)
	}

	// 3. Scan every non-test Go source file in the repository so no production
	// caller of OutsideChangedCallRequest can omit Fits.
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	fset := token.NewFileSet()
	var violations []string
	walkErr := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "vendor" || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		hits, pErr := findMissingFitsCallers(fset, path, nil)
		if pErr != nil {
			return pErr
		}
		violations = append(violations, hits...)
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk repo: %v", walkErr)
	}
	if len(violations) > 0 {
		t.Fatalf("production OutsideChangedCallRequest callers missing Fits field: %v", violations)
	}
}
