package replay

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mapdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func httpMockAt(name, rawURL, respBody string, at time.Time) *models.Mock {
	return &models.Mock{
		Name: name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    rawURL,
				Header: map[string]string{"Host": "127.0.0.1:19091"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       respBody,
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(2 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
	}
}

// TestCond1_SynthesizeOverlapConcurrencyAndPersistPins verifies that a raw
// overlapping mappings.yaml (conc == nil, all overlapping mocks dumped on one
// test and siblings empty) gets synthesized concurrency groups during
// ShareConcurrent, settles exact ownership per test, and persists clean 1:1
// pins onto mappings.yaml.
func TestCond1_SynthesizeOverlapConcurrencyAndPersistPins(t *testing.T) {
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	keployDir := t.TempDir()
	setDir := filepath.Join(keployDir, "test-set-0")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte("version: api.keploy.io/v1beta1\nkind: Http\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
		for _, path := range []string{"/slow/a", "/slow/b", "/slow/c"} {
			p := path
			mux.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				writeJSON(w, http.StatusOK, p)
			})
		}
	})

	// Three overlapping test windows [t0, t0+3s], [t0+10ms, t0+3.01s], [t0+20ms, t0+3.02s].
	tcA := tmplCase(1, app.addr, "GET", "/slow/a", nil, "", recorded(200, nil, "/slow/a", nil))
	tcB := tmplCase(2, app.addr, "GET", "/slow/b", nil, "", recorded(200, nil, "/slow/b", nil))
	tcC := tmplCase(3, app.addr, "GET", "/slow/c", nil, "", recorded(200, nil, "/slow/c", nil))
	tcA.HTTPReq.Timestamp, tcA.HTTPResp.Timestamp = base, base.Add(3*time.Second)
	tcB.HTTPReq.Timestamp, tcB.HTTPResp.Timestamp = base.Add(10*time.Millisecond), base.Add(3010*time.Millisecond)
	tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = base.Add(20*time.Millisecond), base.Add(3020*time.Millisecond)
	cases := []*models.TestCase{tcA, tcB, tcC}

	mA := httpMockAt("mock-0", "http://127.0.0.1:19091/slow/a", `{"id":"a"}`, base.Add(100*time.Millisecond))
	mB := httpMockAt("mock-1", "http://127.0.0.1:19091/slow/b", `{"id":"b"}`, base.Add(110*time.Millisecond))
	mC := httpMockAt("mock-2", "http://127.0.0.1:19091/slow/c", `{"id":"c"}`, base.Add(120*time.Millisecond))

	// Raw overlap mappings.yaml: all 3 mocks dumped onto test-3, NO groups!
	mdb := mapdb.New(zap.NewNop(), keployDir, "mappings")
	raw := &models.Mapping{
		Version:   string(models.V1Beta1),
		Kind:      models.MappingKind,
		TestSetID: "test-set-0",
		TestCases: []models.MappedTestCase{
			{ID: "test-1", Mocks: []models.MockEntry{}},
			{ID: "test-2", Mocks: []models.MockEntry{}},
			{ID: "test-3", Mocks: []models.MockEntry{
				{Name: "mock-0", Kind: "Http"},
				{Name: "mock-1", Kind: "Http"},
				{Name: "mock-2", Kind: "Http"},
			}},
		},
	}
	if err := mdb.Insert(context.Background(), raw); err != nil {
		t.Fatalf("seed raw mappings.yaml: %v", err)
	}

	core, logs := observer.New(zapcore.InfoLevel)
	h := newTmplHarness(t, &tmplConf{}, cases, func(c *config.Config) {
		c.Path = keployDir
	})
	h.r.logger = zap.New(core)
	h.r.mockDB = shMockDB{&prMockDB{filtered: []*models.Mock{mA, mB, mC}}}
	h.r.mappingDB = mdb
	instr := &shareInstr{
		prInstr: h.r.instrumentation.(*prInstr),
		serves:  true,
		calls:   map[string]string{"test-1": "mock-0", "test-2": "mock-1", "test-3": "mock-2"},
		claimed: map[string]string{},
	}
	instr.cases = cases
	h.r.instrumentation = instr
	h.r.hookImpl = &seenHooks{TestHooks: newHooks(zap.NewNop(), h.r.config, instr, false)}

	// Run legacy migration followed by strict RunTestSet (identical to keploy test).
	h.r.maybeMigrateLegacyTestSet(context.Background(), "test-set-0", "test-run-0", false)
	h.run(t)

	for _, id := range []string{"test-1", "test-2", "test-3"} {
		assertStatus(t, h, id, models.TestStatusPassed, "strict replay after raw-overlap migration must pass")
	}

	// Verify mappings.yaml on disk has clean 1:1 pins, no groups, and proven-migrated stamp.
	got, err := mdb.GetMapping(context.Background(), "test-set-0")
	if err != nil || got == nil {
		t.Fatalf("GetMapping after migration: (%v, %v)", got, err)
	}
	if len(got.Groups) != 0 {
		t.Fatalf("expected groups cleared on disk, got %+v", got.Groups)
	}
	if !got.WasRecordedWith(models.RecordedWithProvenMigrated) {
		t.Fatalf("expected proven-migrated stamp on disk, got %+v", got.RecordedWith)
	}
	byTest := map[string][]string{}
	for _, tc := range got.TestCases {
		for _, e := range tc.Mocks {
			byTest[tc.ID] = append(byTest[tc.ID], e.Name)
		}
	}
	wantByTest := map[string][]string{
		"test-1": {"mock-0"},
		"test-2": {"mock-1"},
		"test-3": {"mock-2"},
	}
	if !reflect.DeepEqual(byTest, wantByTest) {
		t.Fatalf("persisted pins = %v, want %v", byTest, wantByTest)
	}

	// Rule (3d): verify INFO log named the exact modified mappings.yaml file path.
	wantPath := filepath.Join(keployDir, "test-set-0", "mappings.yaml")
	foundNotice := false
	for _, entry := range logs.All() {
		if entry.Level == zapcore.InfoLevel {
			if f, ok := entry.ContextMap()["file"].(string); ok && f == wantPath {
				foundNotice = true
				break
			}
		}
	}
	if !foundNotice {
		t.Fatalf("Rule (3d): expected INFO log naming modified file %q, got logs: %+v", wantPath, logs.All())
	}
}

// TestRule2_ConcurrentSameRequestDifferentAnswer_100ShufflesNeverFalseGreen
// verifies Rule (2) across 100 random permutations of test execution order and
// mock order:
//   - Subtest A (unprovable): two overlapping cases make the EXACT SAME HTTP
//     request and got DIFFERENT recorded answers, with indistinguishable
//     recorded test responses. Across all 100 shuffles: ZERO false greens,
//     100/100 FAILED with MissConcurrentAmbiguous naming BOTH candidate mocks.
//   - Subtest B (provable from recording): recorded test responses uniquely
//     carry each mock's distinct answer. Across all 100 shuffles: 100/100
//     exact right pairing, ZERO swapped answers.
func TestRule2_ConcurrentSameRequestDifferentAnswer_100ShufflesNeverFalseGreen(t *testing.T) {
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	rng := rand.New(rand.NewSource(871716))

	t.Run("unprovable_same_request_different_answer_100_shuffles_always_ambiguous", func(t *testing.T) {
		for iter := 0; iter < 100; iter++ {
			m1 := httpMockAt("mock-alpha", "http://127.0.0.1:19091/shared", `{"secret":"ONE"}`, base.Add(10*time.Millisecond))
			m2 := httpMockAt("mock-beta", "http://127.0.0.1:19091/shared", `{"secret":"TWO"}`, base.Add(20*time.Millisecond))
			mocks := []*models.Mock{m1, m2}
			if rng.Intn(2) == 1 {
				mocks[0], mocks[1] = mocks[1], mocks[0]
			}

			testOrder := []string{"test-1", "test-2"}
			if rng.Intn(2) == 1 {
				testOrder[0], testOrder[1] = testOrder[1], testOrder[0]
			}

			groups := []models.ConcurrencyGroup{{ID: "g1", Tests: append([]string(nil), testOrder...)}}
			entries := []models.MockEntry{
				{Name: mocks[0].Name, Kind: "Http", Group: "g1", ReqTimestampMock: models.FormatMockTimestamp(mocks[0].Spec.ReqTimestampMock)},
				{Name: mocks[1].Name, Kind: "Http", Group: "g1", ReqTimestampMock: models.FormatMockTimestamp(mocks[1].Spec.ReqTimestampMock)},
			}
			mappings := map[string][]models.MockEntry{
				testOrder[0]: entries,
				testOrder[1]: {},
			}
			tcs := []*models.TestCase{
				httpTestCaseWithBody("test-1", `{"status":"ok"}`),
				httpTestCaseWithBody("test-2", `{"status":"ok"}`),
			}

			p := newExactPlan(mappings, nil, mocks)
			var err error
			if p.share, err = newSharePlan(context.Background(), concurrencyOf(groups, mappings, nil), nil, mocks); err != nil {
				t.Fatalf("iter %d: newSharePlan: %v", iter, err)
			}
			p.share.setRecordedResponses(tcs)
			p.shareConcurrent(mappings)

			// Replay in shuffled test order, serving first available candidate.
			execOrder := []string{"test-1", "test-2"}
			if rng.Intn(2) == 1 {
				execOrder[0], execOrder[1] = execOrder[1], execOrder[0]
			}
			claimed := map[string]bool{}
			consumers := map[string][]string{}
			var results []models.TestResult
			for _, tid := range execOrder {
				cands := p.concurrentServing(tid)
				var picked string
				for _, cn := range cands {
					if !claimed[cn] {
						picked = cn
						claimed[cn] = true
						break
					}
				}
				if picked == "" {
					t.Fatalf("iter %d: %s got no candidate", iter, tid)
				}
				p.share.noteRun(tid, true)
				p.noteShares(tid, []models.MockState{{Name: picked, Kind: models.HTTP}}, nil)
				consumers[picked] = append(consumers[picked], tid)
				results = append(results, models.TestResult{TestCaseID: tid, Status: models.TestStatusPassed})
			}

			charged := p.settleShares(nil, results, consumers, true, nil)
			if len(charged) != 2 {
				t.Fatalf("iter %d: FALSE GREEN! expected both tests charged ambiguous, got charged=%v results=%+v", iter, charged, results)
			}
			for _, r := range results {
				if r.Status != models.TestStatusFailed {
					t.Fatalf("iter %d: test %s passed green by luck! status=%s", iter, r.TestCaseID, r.Status)
				}
				var gotClass []string
				var gotReason string
				for _, u := range r.FailureInfo.UnmatchedCalls {
					if u.Reason == models.MissConcurrentAmbiguous && u.Concurrent != nil {
						gotReason = u.Reason
						gotClass = u.Concurrent.Class
					}
				}
				if gotReason != models.MissConcurrentAmbiguous {
					t.Fatalf("iter %d: test %s missing MissConcurrentAmbiguous: %+v", iter, r.TestCaseID, r.FailureInfo.UnmatchedCalls)
				}
				if !reflect.DeepEqual(gotClass, []string{"mock-alpha", "mock-beta"}) {
					t.Fatalf("iter %d: test %s did not name both candidates: got %v, want [mock-alpha mock-beta]", iter, r.TestCaseID, gotClass)
				}
			}
		}
	})

	t.Run("uniquely_provable_from_recording_100_shuffles_never_swaps", func(t *testing.T) {
		for iter := 0; iter < 100; iter++ {
			m1 := httpMockAt("mock-alpha", "http://127.0.0.1:19091/shared", `{"token":"ALPHA-111"}`, base.Add(10*time.Millisecond))
			m2 := httpMockAt("mock-beta", "http://127.0.0.1:19091/shared", `{"token":"BETA-222"}`, base.Add(20*time.Millisecond))
			mocks := []*models.Mock{m1, m2}
			if rng.Intn(2) == 1 {
				mocks[0], mocks[1] = mocks[1], mocks[0]
			}
			testOrder := []string{"test-1", "test-2"}
			if rng.Intn(2) == 1 {
				testOrder[0], testOrder[1] = testOrder[1], testOrder[0]
			}
			groups := []models.ConcurrencyGroup{{ID: "g1", Tests: append([]string(nil), testOrder...)}}
			mappings := map[string][]models.MockEntry{
				testOrder[0]: {
					{Name: mocks[0].Name, Kind: "Http", Group: "g1", ReqTimestampMock: models.FormatMockTimestamp(mocks[0].Spec.ReqTimestampMock)},
					{Name: mocks[1].Name, Kind: "Http", Group: "g1", ReqTimestampMock: models.FormatMockTimestamp(mocks[1].Spec.ReqTimestampMock)},
				},
				testOrder[1]: {},
			}
			tcs := []*models.TestCase{
				httpTestCaseWithBody("test-1", `{"result":"ALPHA-111"}`),
				httpTestCaseWithBody("test-2", `{"result":"BETA-222"}`),
			}
			p := newExactPlan(mappings, nil, mocks)
			var err error
			if p.share, err = newSharePlan(context.Background(), concurrencyOf(groups, mappings, nil), nil, mocks); err != nil {
				t.Fatalf("iter %d: newSharePlan: %v", iter, err)
			}
			p.share.setRecordedResponses(tcs)
			p.shareConcurrent(mappings)

			if got := p.concurrentServing("test-1"); !reflect.DeepEqual(got, []string{"mock-alpha"}) {
				t.Fatalf("iter %d: test-1 served %v, want [mock-alpha]", iter, got)
			}
			if got := p.concurrentServing("test-2"); !reflect.DeepEqual(got, []string{"mock-beta"}) {
				t.Fatalf("iter %d: test-2 served %v, want [mock-beta]", iter, got)
			}
		}
	})
}

// TestRule3a_ConcurrentPinPersistenceAtomic verifies two concurrent runs
// calling mapdb.ApplyShares on the same mappings.yaml never corrupt the file
// or fail with torn YAML.
func TestRule3a_ConcurrentPinPersistenceAtomic(t *testing.T) {
	keployDir := t.TempDir()
	mdb1 := mapdb.New(zap.NewNop(), keployDir, "mappings")
	mdb2 := mapdb.New(zap.NewNop(), keployDir, "mappings")

	initial := &models.Mapping{
		Version:   string(models.V1Beta1),
		Kind:      models.MappingKind,
		TestSetID: "test-set-0",
		TestCases: []models.MappedTestCase{
			{ID: "test-1", Mocks: []models.MockEntry{
				{Name: "mock-0", Kind: "Http", Group: "g1"},
				{Name: "mock-1", Kind: "Http", Group: "g1"},
			}},
			{ID: "test-2", Mocks: []models.MockEntry{}},
		},
		Groups: []models.ConcurrencyGroup{{ID: "g1", Tests: []string{"test-1", "test-2"}}},
	}
	if err := mdb1.Insert(context.Background(), initial); err != nil {
		t.Fatalf("seed mappings.yaml: %v", err)
	}

	shares := models.SetShares{
		State: models.SharesComplete,
		Pins:  map[string]string{"mock-0": "test-1", "mock-1": "test-2"},
	}

	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := 0; i < 10; i++ {
		db := mdb1
		if i%2 == 1 {
			db = mdb2
		}
		wg.Add(1)
		go func(d *mapdb.MappingDb) {
			defer wg.Done()
			if _, err := d.ApplyShares(context.Background(), "test-set-0", shares); err != nil {
				errs <- err
				return
			}
			if _, err := d.GetMapping(context.Background(), "test-set-0"); err != nil {
				errs <- fmt.Errorf("concurrent read saw corrupt YAML: %w", err)
			}
		}(db)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent ApplyShares failed: %v", err)
	}

	final, err := mdb1.GetMapping(context.Background(), "test-set-0")
	if err != nil || final == nil {
		t.Fatalf("final GetMapping: (%v, %v)", final, err)
	}
	if len(final.Groups) != 0 {
		t.Fatalf("expected groups cleared, got %+v", final.Groups)
	}
	byTest := map[string][]string{}
	for _, tc := range final.TestCases {
		for _, e := range tc.Mocks {
			byTest[tc.ID] = append(byTest[tc.ID], e.Name)
		}
	}
	if !reflect.DeepEqual(byTest, map[string][]string{"test-1": {"mock-0"}, "test-2": {"mock-1"}}) {
		t.Fatalf("final pins = %v", byTest)
	}
}

// TestRule3b_ReadOnlyCheckoutUsesInMemoryPinsAndPasses verifies that when the
// test-set directory and mappings.yaml are read-only (0555/0444, like a CI
// read-only mount), migration logs a clear notice, does NOT fail, and the
// subsequent RunTestSet passes using in-memory settled pins.
func TestRule3b_ReadOnlyCheckoutUsesInMemoryPinsAndPasses(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses POSIX chmod a-w permission checks")
	}
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	keployDir := t.TempDir()
	setDir := filepath.Join(keployDir, "test-set-0")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte("version: api.keploy.io/v1beta1\nkind: Http\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
		for _, path := range []string{"/slow/a", "/slow/b"} {
			p := path
			mux.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				writeJSON(w, http.StatusOK, p)
			})
		}
	})
	tcA := tmplCase(1, app.addr, "GET", "/slow/a", nil, "", recorded(200, nil, "/slow/a", nil))
	tcB := tmplCase(2, app.addr, "GET", "/slow/b", nil, "", recorded(200, nil, "/slow/b", nil))
	tcA.HTTPReq.Timestamp, tcA.HTTPResp.Timestamp = base, base.Add(3*time.Second)
	tcB.HTTPReq.Timestamp, tcB.HTTPResp.Timestamp = base.Add(10*time.Millisecond), base.Add(3010*time.Millisecond)
	cases := []*models.TestCase{tcA, tcB}

	mA := httpMockAt("mock-0", "http://127.0.0.1:19091/slow/a", `{"id":"a"}`, base.Add(100*time.Millisecond))
	mB := httpMockAt("mock-1", "http://127.0.0.1:19091/slow/b", `{"id":"b"}`, base.Add(110*time.Millisecond))

	mdb := mapdb.New(zap.NewNop(), keployDir, "mappings")
	raw := &models.Mapping{
		Version:   string(models.V1Beta1),
		Kind:      models.MappingKind,
		TestSetID: "test-set-0",
		TestCases: []models.MappedTestCase{
			{ID: "test-1", Mocks: []models.MockEntry{{Name: "mock-0", Kind: "Http"}, {Name: "mock-1", Kind: "Http"}}},
			{ID: "test-2", Mocks: []models.MockEntry{}},
		},
	}
	if err := mdb.Insert(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	mapFile := filepath.Join(setDir, "mappings.yaml")
	beforeBytes, err := os.ReadFile(mapFile)
	if err != nil {
		t.Fatal(err)
	}

	// Make mappings.yaml and test-set-0 strictly read-only.
	if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte("version: api.keploy.io/v1beta1\nkind: Http\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(mapFile, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(setDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(setDir, 0o755)
		_ = os.Chmod(mapFile, 0o644)
	})

	core, logs := observer.New(zapcore.InfoLevel)
	h := newTmplHarness(t, &tmplConf{}, cases, func(c *config.Config) {
		c.Path = keployDir
	})
	h.r.logger = zap.New(core)
	h.r.mockDB = shMockDB{&prMockDB{filtered: []*models.Mock{mA, mB}}}
	h.r.mappingDB = mdb
	instr := &shareInstr{
		prInstr: h.r.instrumentation.(*prInstr),
		serves:  true,
		calls:   map[string]string{"test-1": "mock-0", "test-2": "mock-1"},
		claimed: map[string]string{},
	}
	instr.cases = cases
	h.r.instrumentation = instr
	h.r.hookImpl = &seenHooks{TestHooks: newHooks(zap.NewNop(), h.r.config, instr, false)}

	h.r.maybeMigrateLegacyTestSet(context.Background(), "test-set-0", "test-run-0", false)
	h.run(t)

	assertStatus(t, h, "test-1", models.TestStatusPassed, "read-only checkout must still pass test-1 using in-memory settled pins")
	assertStatus(t, h, "test-2", models.TestStatusPassed, "read-only checkout must still pass test-2 using in-memory settled pins")

	afterBytes, err := os.ReadFile(mapFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatal("read-only mappings.yaml unexpectedly changed")
	}

	sawReadOnlyNotice := false
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, "read-only filesystem") {
			sawReadOnlyNotice = true
			break
		}
	}
	if !sawReadOnlyNotice {
		t.Fatalf("Rule (3b): expected read-only filesystem notice in logs, got %+v", logs.All())
	}
}

// TestRule3c_InterruptedOrFailedRunLeavesMappingsByteIdentical verifies that an
// interrupted, cancelled, or failed ShareConcurrent run NEVER writes partial or
// unsettled pins to mappings.yaml on disk.
func TestRule3c_InterruptedOrFailedRunLeavesMappingsByteIdentical(t *testing.T) {
	keployDir := t.TempDir()
	mdb := mapdb.New(zap.NewNop(), keployDir, "mappings")
	initial := &models.Mapping{
		Version:   string(models.V1Beta1),
		Kind:      models.MappingKind,
		TestSetID: "test-set-0",
		TestCases: []models.MappedTestCase{
			{ID: "test-1", Mocks: []models.MockEntry{
				{Name: "mock-0", Kind: "Http", Group: "g1"},
				{Name: "mock-1", Kind: "Http", Group: "g1"},
			}},
			{ID: "test-2", Mocks: []models.MockEntry{}},
		},
		Groups: []models.ConcurrencyGroup{{ID: "g1", Tests: []string{"test-1", "test-2"}}},
	}
	if err := mdb.Insert(context.Background(), initial); err != nil {
		t.Fatal(err)
	}
	mapFile := filepath.Join(keployDir, "test-set-0", "mappings.yaml")
	beforeBytes, err := os.ReadFile(mapFile)
	if err != nil {
		t.Fatal(err)
	}

	r := &Replayer{
		logger:    zap.NewNop(),
		config:    &config.Config{Path: keployDir},
		mappingDB: mdb,
		exact: &exactPlan{
			share: &sharePlan{
				sharing: true,
				settled: models.SetShares{
					State: models.SharesComplete,
					Pins:  map[string]string{"mock-0": "test-1", "mock-1": "test-2"},
				},
			},
		},
	}

	// 1. Cancelled context -> must NOT write.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	r.persistSettledShares(cancelCtx, "test-set-0", models.TestSetStatusPassed)
	if got, _ := os.ReadFile(mapFile); !bytes.Equal(beforeBytes, got) {
		t.Fatal("cancelled context modified mappings.yaml on disk")
	}

	// 2. Non-PASSED statuses (FAILED, USER_ABORT, APP_HALTED, INTERNAL_ERR) -> must NOT write.
	for _, st := range []models.TestSetStatus{
		models.TestSetStatusFailed,
		models.TestSetStatusUserAbort,
		models.TestSetStatusAppHalted,
		models.TestSetStatusInternalErr,
	} {
		r.persistSettledShares(context.Background(), "test-set-0", st)
		if got, _ := os.ReadFile(mapFile); !bytes.Equal(beforeBytes, got) {
			t.Fatalf("status %s modified mappings.yaml on disk", st)
		}
	}

	// 3. Incomplete shares -> must NOT write.
	r.exact.share.settled = models.SetShares{State: models.SharesIncomplete, Why: "stopped halfway"}
	r.persistSettledShares(context.Background(), "test-set-0", models.TestSetStatusPassed)
	if got, _ := os.ReadFile(mapFile); !bytes.Equal(beforeBytes, got) {
		t.Fatal("SharesIncomplete modified mappings.yaml on disk")
	}
}

// TestRule4_AbsentCaseVsExplicitEmptyInNonEmptyMappings verifies Condition (2):
//   - Mapped test stays strictly isolated to its owned mock.
//   - Absent test with valid recorded window gets its unmapped mock via window derivation.
//   - Absent test with zero/hand-edited window gets remaining unmapped mock via
//     strict one-shot absentUnmapped pool (NEVER stealing a mapped test's mock!).
//   - Explicit-empty (`mocks: []`) stays strictly empty (0 calls PASS, surprise
//     outbound call FAILS CLOSED with no_mocks).
//   - Logs ONCE per test set naming the absent test case(s).
func TestRule4_AbsentCaseVsExplicitEmptyInNonEmptyMappings(t *testing.T) {
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	tcMapped := &models.TestCase{
		Name:     "tc-mapped",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Timestamp: base},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(100 * time.Millisecond)},
	}
	tcExplicitEmpty := &models.TestCase{
		Name:     "tc-explicit-empty",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Timestamp: base.Add(200 * time.Millisecond)},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(300 * time.Millisecond)},
	}
	tcAbsentWindow := &models.TestCase{
		Name:     "tc-absent-window",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Timestamp: base.Add(400 * time.Millisecond)},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(500 * time.Millisecond)},
	}
	tcAbsentZeroWin := &models.TestCase{
		Name: "tc-absent-hand-edited",
		Kind: models.HTTP,
		// Zero timestamps: simulates hand-added or renamed test case.
	}
	cases := []*models.TestCase{tcMapped, tcExplicitEmpty, tcAbsentWindow, tcAbsentZeroWin}

	mMapped := httpMockAt("mock-mapped", "http://127.0.0.1:19091/item/1", `{"id":1}`, base.Add(50*time.Millisecond))
	mAbsentWin := httpMockAt("mock-absent-win", "http://127.0.0.1:19091/item/9", `{"id":9}`, base.Add(450*time.Millisecond))
	mAbsentHand := httpMockAt("mock-absent-hand", "http://127.0.0.1:19091/item/10", `{"id":10}`, base.Add(900*time.Millisecond))

	expected := map[string][]models.MockEntry{
		"tc-mapped":         {{Name: "mock-mapped", Kind: "Http"}},
		"tc-explicit-empty": {}, // Explicitly empty mocks: []
		// tc-absent-window and tc-absent-hand-edited are ABSENT!
	}
	mocksThatHaveMappings := map[string]bool{"mock-mapped": true}

	core, logs := observer.New(zapcore.InfoLevel)
	r := &Replayer{logger: zap.New(core)}

	fallback, _ := r.scopeAbsentTestCases(
		"test-set-0",
		cases,
		expected,
		nil,
		mocksThatHaveMappings,
		nil,
		nil,
		nil,
		[]*models.Mock{mMapped, mAbsentWin, mAbsentHand},
	)

	// Logged ONCE naming both absent tests.
	if logs.Len() != 1 {
		t.Fatalf("expected exactly 1 INFO log for absent cases, got %d: %+v", logs.Len(), logs.All())
	}

	// Mapped test unchanged.
	if len(expected["tc-mapped"]) != 1 || expected["tc-mapped"][0].Name != "mock-mapped" {
		t.Fatalf("mapped test corrupted: %+v", expected["tc-mapped"])
	}

	// Explicit-empty test MUST remain strictly empty and NOT in fallback.
	if got, ok := expected["tc-explicit-empty"]; !ok || len(got) != 0 {
		t.Fatalf("explicit-empty test must stay strictly empty, got (%+v, %v)", got, ok)
	}
	if _, inFallback := fallback["tc-explicit-empty"]; inFallback {
		t.Fatalf("explicit-empty test MUST NOT receive absent fallback mocks: %+v", fallback)
	}

	// Absent test with valid window got its window-derived mock.
	if len(expected["tc-absent-window"]) != 1 || expected["tc-absent-window"][0].Name != "mock-absent-win" {
		t.Fatalf("tc-absent-window expected [mock-absent-win], got %+v", expected["tc-absent-window"])
	}

	// Absent test with zero/hand-edited window got ONLY the remaining unmapped mock
	// (NEVER mock-mapped, and NEVER mock-absent-win which was claimed by tc-absent-window!).
	wantFallback := []string{"mock-absent-hand"}
	if !reflect.DeepEqual(fallback["tc-absent-hand-edited"], wantFallback) {
		t.Fatalf("tc-absent-hand-edited fallback = %v, want %v", fallback["tc-absent-hand-edited"], wantFallback)
	}
	if slices.Contains(fallback["tc-absent-hand-edited"], "mock-mapped") {
		t.Fatal("absent test MUST NEVER be able to steal a mock owned by a mapped test")
	}

	// Verify exactPlan + serveExactTest enforces strict isolation end-to-end.
	plan := newExactPlan(expected, nil, []*models.Mock{mMapped, mAbsentWin, mAbsentHand})
	plan.absentUnmapped = fallback
	if len(plan.owned["tc-explicit-empty"]) != 0 {
		t.Fatalf("tc-explicit-empty owned = %v, want []", plan.owned["tc-explicit-empty"])
	}
	if !reflect.DeepEqual(plan.owned["tc-mapped"], []string{"mock-mapped"}) {
		t.Fatalf("tc-mapped owned = %v, want [mock-mapped]", plan.owned["tc-mapped"])
	}
	if !reflect.DeepEqual(plan.owned["tc-absent-window"], []string{"mock-absent-win"}) {
		t.Fatalf("tc-absent-window owned = %v, want [mock-absent-win]", plan.owned["tc-absent-window"])
	}

	// Verify serveExactTest sends Concurrent ONLY for tc-absent-hand-edited, NOT for tc-explicit-empty or tc-mapped.
	instr := &shareInstr{prInstr: &prInstr{}, serves: true, stored: true, claimed: map[string]string{}}
	r.instrumentation = instr
	r.config = config.New()
	for _, id := range []string{"tc-mapped", "tc-explicit-empty", "tc-absent-window", "tc-absent-hand-edited"} {
		if err := r.serveExactTest(context.Background(), plan, id, testOpening{}); err != nil {
			t.Fatalf("serveExactTest(%s): %v", id, err)
		}
	}
	var sentByTest = map[string]models.ExactServing{}
	for _, p := range instr.allParams {
		if p.Exact != nil && p.Exact.Test != "" {
			sentByTest[p.Exact.Test] = *p.Exact
		}
	}
	if got := sentByTest["tc-explicit-empty"]; len(got.Owned) != 0 || len(got.Concurrent) != 0 {
		t.Fatalf("tc-explicit-empty served %+v, want strictly empty Owned and Concurrent (fail closed on surprise call)", got)
	}
	if got := sentByTest["tc-mapped"]; !reflect.DeepEqual(got.Owned, []string{"mock-mapped"}) || len(got.Concurrent) != 0 {
		t.Fatalf("tc-mapped served %+v, want Owned=[mock-mapped], Concurrent=nil", got)
	}
	if got := sentByTest["tc-absent-window"]; !reflect.DeepEqual(got.Owned, []string{"mock-absent-win"}) || len(got.Concurrent) != 0 {
		t.Fatalf("tc-absent-window served %+v, want Owned=[mock-absent-win], Concurrent=nil", got)
	}
	if got := sentByTest["tc-absent-hand-edited"]; len(got.Owned) != 0 || !reflect.DeepEqual(got.Concurrent, []string{"mock-absent-hand"}) {
		t.Fatalf("tc-absent-hand-edited served %+v, want Owned=[], Concurrent=[mock-absent-hand]", got)
	}
}
