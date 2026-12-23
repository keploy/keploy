package replay

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestAbsentMapping_HandRenamedTestReclaimsOrphanedMockAndKeepsMappedStrict(t *testing.T) {
	base := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

	tc1 := &models.TestCase{
		Kind:     models.HTTP,
		Name:     "get-order-by-id-1",
		HTTPReq:  models.HTTPReq{Timestamp: base},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(100 * time.Millisecond)},
	}
	// Original get-order-by-id-2 was renamed on disk to test-2-renamed without
	// editing mappings.yaml.
	tc2Renamed := &models.TestCase{
		Kind:     models.HTTP,
		Name:     "test-2-renamed",
		HTTPReq:  models.HTTPReq{Timestamp: base.Add(200 * time.Millisecond)},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(300 * time.Millisecond)},
	}
	tc3 := &models.TestCase{
		Kind:     models.HTTP,
		Name:     "get-order-by-id-3",
		HTTPReq:  models.HTTPReq{Timestamp: base.Add(400 * time.Millisecond)},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(500 * time.Millisecond)},
	}

	m0 := httpMockAt("mock-0", "http://127.0.0.1:19104/item/1", `{"id":"1"}`, base.Add(20*time.Millisecond))
	m1 := httpMockAt("mock-1", "http://127.0.0.1:19104/item/2", `{"id":"2"}`, base.Add(220*time.Millisecond))
	m2 := httpMockAt("mock-2", "http://127.0.0.1:19104/item/3", `{"id":"3"}`, base.Add(420*time.Millisecond))

	expected := map[string][]models.MockEntry{
		"get-order-by-id-1": {{Name: "mock-0", Kind: "Http"}},
		"get-order-by-id-2": {{Name: "mock-1", Kind: "Http"}}, // orphaned entry
		"get-order-by-id-3": {{Name: "mock-2", Kind: "Http"}},
	}
	mapped := map[string]bool{"mock-0": true, "mock-1": true, "mock-2": true}

	r := &Replayer{logger: zap.NewNop(), config: config.New()}
	fallback, _ := r.scopeAbsentTestCases(
		"test-set-0",
		[]*models.TestCase{tc1, tc2Renamed, tc3},
		expected,
		nil,
		mapped,
		nil,
		nil,
		nil,
		[]*models.Mock{m0, m1, m2},
	)

	// Tier 1 must reclaim orphaned mock-1 directly into test-2-renamed's Owned
	// entries and strip it from the orphaned get-order-by-id-2 entry.
	if len(expected["test-2-renamed"]) != 1 || expected["test-2-renamed"][0].Name != "mock-1" {
		t.Fatalf("test-2-renamed expected [mock-1], got %+v", expected["test-2-renamed"])
	}
	if len(expected["get-order-by-id-2"]) != 0 {
		t.Fatalf("orphaned get-order-by-id-2 should have mock-1 stripped, got %+v", expected["get-order-by-id-2"])
	}
	if len(fallback) != 0 {
		t.Fatalf("expected nil fallback when Tier 1 reclaimed mock-1, got %+v", fallback)
	}
	if !reflect.DeepEqual(expected["get-order-by-id-1"], []models.MockEntry{{Name: "mock-0", Kind: "Http"}}) {
		t.Fatalf("mapped test-1 mutated: %+v", expected["get-order-by-id-1"])
	}
	if !reflect.DeepEqual(expected["get-order-by-id-3"], []models.MockEntry{{Name: "mock-2", Kind: "Http"}}) {
		t.Fatalf("mapped test-3 mutated: %+v", expected["get-order-by-id-3"])
	}

	// Verify serveExactTest enforces strict 1:1 Owned isolation with no Concurrent leakage.
	plan := newExactPlan(expected, nil, []*models.Mock{m0, m1, m2})
	plan.absentUnmapped = fallback
	instr := &shareInstr{prInstr: &prInstr{}, serves: true, stored: true, claimed: map[string]string{}}
	r.instrumentation = instr
	for _, id := range []string{"get-order-by-id-1", "test-2-renamed", "get-order-by-id-3"} {
		if err := r.serveExactTest(context.Background(), plan, id, testOpening{}); err != nil {
			t.Fatalf("serveExactTest(%s): %v", id, err)
		}
	}
	sent := map[string]models.ExactServing{}
	for _, p := range instr.allParams {
		if p.Exact != nil && p.Exact.Test != "" {
			sent[p.Exact.Test] = *p.Exact
		}
	}
	if got := sent["test-2-renamed"]; !reflect.DeepEqual(got.Owned, []string{"mock-1"}) || len(got.Concurrent) != 0 {
		t.Fatalf("test-2-renamed served %+v, want Owned=[mock-1] Concurrent=nil", got)
	}
	if got := sent["get-order-by-id-1"]; !reflect.DeepEqual(got.Owned, []string{"mock-0"}) || len(got.Concurrent) != 0 {
		t.Fatalf("get-order-by-id-1 served %+v, want Owned=[mock-0] Concurrent=nil", got)
	}

	// Subtest: renamed test with zeroed timestamps falls back via Tier 2 to ONLY
	// the orphaned mock-1 (never live-mapped mock-0 or mock-2).
	t.Run("zeroed_timestamps_reclaims_only_orphaned_mock", func(t *testing.T) {
		tcZero := &models.TestCase{Name: "test-2-renamed-zero"}
		exp2 := map[string][]models.MockEntry{
			"get-order-by-id-1": {{Name: "mock-0", Kind: "Http"}},
			"get-order-by-id-2": {{Name: "mock-1", Kind: "Http"}},
			"get-order-by-id-3": {{Name: "mock-2", Kind: "Http"}},
		}
		fb2, _ := r.scopeAbsentTestCases(
			"test-set-0",
			[]*models.TestCase{tc1, tcZero, tc3},
			exp2,
			nil,
			mapped,
			nil,
			nil,
			nil,
			[]*models.Mock{m0, m1, m2},
		)
		if !reflect.DeepEqual(fb2["test-2-renamed-zero"], []string{"mock-1"}) {
			t.Fatalf("zeroed renamed test fallback = %v, want [mock-1]", fb2["test-2-renamed-zero"])
		}
		if slices.Contains(fb2["test-2-renamed-zero"], "mock-0") || slices.Contains(fb2["test-2-renamed-zero"], "mock-2") {
			t.Fatalf("zeroed renamed test leaked live-mapped mocks: %v", fb2["test-2-renamed-zero"])
		}
	})
}

func TestAbsentMapping_HandAddedCopyBorrowsLiveMockWithoutStealingFromMappedTest(t *testing.T) {
	base := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

	tc1 := &models.TestCase{
		Kind:     models.HTTP,
		Name:     "get-order-by-id-1",
		HTTPReq:  models.HTTPReq{Timestamp: base},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(100 * time.Millisecond)},
	}
	tc2 := &models.TestCase{
		Kind:     models.HTTP,
		Name:     "get-order-by-id-2",
		HTTPReq:  models.HTTPReq{Timestamp: base.Add(200 * time.Millisecond)},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(300 * time.Millisecond)},
	}
	tc3 := &models.TestCase{
		Kind:     models.HTTP,
		Name:     "get-order-by-id-3",
		HTTPReq:  models.HTTPReq{Timestamp: base.Add(400 * time.Millisecond)},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(500 * time.Millisecond)},
	}
	// Hand-added copy of tc1, absent from mappings.yaml.
	tc4 := &models.TestCase{
		Kind:     models.HTTP,
		Name:     "test-4",
		HTTPReq:  models.HTTPReq{Timestamp: base},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(100 * time.Millisecond)},
	}
	// Explicitly empty tests in mappings.yaml (both isolated and concurrent
	// with a mapped test) must stay strictly empty!
	tcEmpty := &models.TestCase{
		Kind:     models.HTTP,
		Name:     "tc-explicit-empty",
		HTTPReq:  models.HTTPReq{Timestamp: base.Add(600 * time.Millisecond)},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(700 * time.Millisecond)},
	}
	tcEmptyConcurrent := &models.TestCase{
		Kind:     models.HTTP,
		Name:     "tc-explicit-empty-concurrent",
		HTTPReq:  models.HTTPReq{Timestamp: base},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(100 * time.Millisecond)},
	}

	m0 := httpMockAt("mock-0", "http://127.0.0.1:19104/item/1", `{"id":"1"}`, base.Add(20*time.Millisecond))
	m1 := httpMockAt("mock-1", "http://127.0.0.1:19104/item/2", `{"id":"2"}`, base.Add(220*time.Millisecond))
	m2 := httpMockAt("mock-2", "http://127.0.0.1:19104/item/3", `{"id":"3"}`, base.Add(420*time.Millisecond))

	expected := map[string][]models.MockEntry{
		"get-order-by-id-1":            {{Name: "mock-0", Kind: "Http"}},
		"get-order-by-id-2":            {{Name: "mock-1", Kind: "Http"}},
		"get-order-by-id-3":            {{Name: "mock-2", Kind: "Http"}},
		"tc-explicit-empty":            {},
		"tc-explicit-empty-concurrent": {},
	}
	mapped := map[string]bool{"mock-0": true, "mock-1": true, "mock-2": true}

	r := &Replayer{logger: zap.NewNop(), config: config.New()}
	fallback, _ := r.scopeAbsentTestCases(
		"test-set-0",
		[]*models.TestCase{tc1, tc2, tc3, tc4, tcEmpty, tcEmptyConcurrent},
		expected,
		nil,
		mapped,
		nil,
		nil,
		nil,
		[]*models.Mock{m0, m1, m2},
	)

	// test-4 must NOT be added to expected (no false unconsumed-mock failure for m1/m2).
	if _, added := expected["test-4"]; added {
		t.Fatalf("test-4 must not be added to expected, got %+v", expected["test-4"])
	}
	// Tier 3 ranks window-matched mock-0 first, followed by mock-1, mock-2.
	wantBorrow := []string{"mock-0", "mock-1", "mock-2"}
	if !reflect.DeepEqual(fallback["test-4"], wantBorrow) {
		t.Fatalf("test-4 fallback = %v, want %v", fallback["test-4"], wantBorrow)
	}
	// Explicit-empty tests (both isolated and concurrent) must remain strictly empty.
	if len(fallback["tc-explicit-empty"]) != 0 {
		t.Fatalf("tc-explicit-empty got fallback %v, want empty", fallback["tc-explicit-empty"])
	}
	if len(fallback["tc-explicit-empty-concurrent"]) != 0 {
		t.Fatalf("tc-explicit-empty-concurrent got fallback %v, want empty", fallback["tc-explicit-empty-concurrent"])
	}

	// End-to-end MockManager proof in BOTH execution orders (tc4 BEFORE tc1 AND
	// tc1 BEFORE tc4): borrowing via ServeExactTestConcurrent NEVER steals mock-0
	// from mapped tc1, sets Concurrent=true (preventing learn drift), and explicit
	// empty test stays fail-closed.
	for _, order := range []string{"mapped_first", "absent_first"} {
		t.Run(order, func(t *testing.T) {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			all := []*models.Mock{m0, m1, m2}
			mm.SetMocksWithWindow(all, nil, base.Add(-time.Second), base.Add(time.Minute))

			runMapped := func() {
				mm.ServeExactTest("get-order-by-id-1", []*models.Mock{m0})
				got, err := mm.GetPerTestMocksInWindow()
				if err != nil || len(got) != 1 || got[0].Name != "mock-0" {
					t.Fatalf("%s: mapped tc1 mocks = %v err=%v", order, got, err)
				}
				if got[0].TestModeInfo.Concurrent {
					t.Fatalf("%s: mapped tc1 mock should have Concurrent=false", order)
				}
				if !mm.DeleteFilteredMock(*got[0]) {
					t.Fatalf("%s: mapped tc1 failed to consume its own mock-0", order)
				}
			}
			runAbsent := func() {
				mm.ServeExactTestConcurrent("test-4", nil, []*models.Mock{m0, m1, m2})
				got, err := mm.GetPerTestMocksInWindow()
				if err != nil || len(got) != 3 || got[0].Name != "mock-0" {
					t.Fatalf("%s: absent test-4 mocks = %v err=%v", order, got, err)
				}
				if !got[0].TestModeInfo.Concurrent {
					t.Fatalf("%s: borrowed mock-0 must carry Concurrent=true", order)
				}
				if !mm.DeleteFilteredMock(*got[0]) {
					t.Fatalf("%s: absent test-4 failed to consume borrowed mock-0", order)
				}
			}

			if order == "mapped_first" {
				runMapped()
				runAbsent()
			} else {
				runAbsent()
				runMapped()
			}

			// Explicit-empty test must see 0 mocks (fail closed).
			mm.ServeExactTest("tc-explicit-empty", nil)
			emptyGot, err := mm.GetPerTestMocksInWindow()
			if err != nil || len(emptyGot) != 0 {
				t.Fatalf("%s: tc-explicit-empty saw %d mocks, want 0", order, len(emptyGot))
			}
		})
	}
}

func TestAbsentMapping_NonHTTPProtocols_RenamedAndAdded(t *testing.T) {
	base := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	kinds := []models.Kind{
		models.PostgresV3,
		models.REDIS,
		models.Mongo,
		models.GRPC_EXPORT,
		models.HTTP2,
		models.MySQL,
	}

	for _, kind := range kinds {
		t.Run(string(kind), func(t *testing.T) {
			mk1 := &models.Mock{
				Name: "m-1",
				Kind: kind,
				Spec: models.MockSpec{
					ReqTimestampMock: base.Add(10 * time.Millisecond),
					ResTimestampMock: base.Add(20 * time.Millisecond),
				},
			}
			mk2 := &models.Mock{
				Name: "m-2",
				Kind: kind,
				Spec: models.MockSpec{
					ReqTimestampMock: base.Add(210 * time.Millisecond),
					ResTimestampMock: base.Add(220 * time.Millisecond),
				},
			}
			tc1 := &models.TestCase{
				Kind:     models.HTTP,
				Name:     "t-1",
				HTTPReq:  models.HTTPReq{Timestamp: base},
				HTTPResp: models.HTTPResp{Timestamp: base.Add(100 * time.Millisecond)},
			}
			tc2Ren := &models.TestCase{
				Kind:     models.HTTP,
				Name:     "t-2-renamed",
				HTTPReq:  models.HTTPReq{Timestamp: base.Add(200 * time.Millisecond)},
				HTTPResp: models.HTTPResp{Timestamp: base.Add(300 * time.Millisecond)},
			}
			tc3Add := &models.TestCase{
				Kind:     models.HTTP,
				Name:     "t-3-added",
				HTTPReq:  models.HTTPReq{Timestamp: base},
				HTTPResp: models.HTTPResp{Timestamp: base.Add(100 * time.Millisecond)},
			}

			expected := map[string][]models.MockEntry{
				"t-1": {{Name: "m-1", Kind: string(kind)}},
				"t-2": {{Name: "m-2", Kind: string(kind)}}, // orphaned
			}
			mapped := map[string]bool{"m-1": true, "m-2": true}
			r := &Replayer{logger: zap.NewNop(), config: config.New()}
			fb, _ := r.scopeAbsentTestCases("test-set-0", []*models.TestCase{tc1, tc2Ren, tc3Add}, expected, nil, mapped, nil, nil, nil, []*models.Mock{mk1, mk2})

			if len(expected["t-2-renamed"]) != 1 || expected["t-2-renamed"][0].Name != "m-2" {
				t.Fatalf("%s: hand-renamed expected [m-2], got %+v", kind, expected["t-2-renamed"])
			}
			if len(fb["t-3-added"]) == 0 || fb["t-3-added"][0] != "m-1" {
				t.Fatalf("%s: hand-added expected [m-1 ...] ranked first, got %+v", kind, fb["t-3-added"])
			}

			// Verify MockManager serves the non-HTTP mock cleanly for both mapped and borrowed views.
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetMocksWithWindow([]*models.Mock{mk1, mk2}, nil, base.Add(-time.Second), base.Add(time.Minute))
			mm.ServeExactTestConcurrent("t-3-added", nil, []*models.Mock{mk1})
			got, err := mm.GetPerTestMocksInWindow()
			if err != nil || len(got) != 1 || got[0].Kind != kind || !got[0].TestModeInfo.Concurrent {
				t.Fatalf("%s: ServeExactTestConcurrent got %+v err=%v", kind, got, err)
			}
		})
	}
}

func TestAbsentMapping_DeletedTestWithoutRenameKeepsOrphanedMockOutOfPool(t *testing.T) {
	base := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	tc1 := &models.TestCase{Kind: models.HTTP, Name: "t-1", HTTPReq: models.HTTPReq{Timestamp: base}, HTTPResp: models.HTTPResp{Timestamp: base.Add(100 * time.Millisecond)}}
	tc3 := &models.TestCase{Kind: models.HTTP, Name: "t-3", HTTPReq: models.HTTPReq{Timestamp: base.Add(400 * time.Millisecond)}, HTTPResp: models.HTTPResp{Timestamp: base.Add(500 * time.Millisecond)}}
	m0 := httpMockAt("mock-0", "http://127.0.0.1:19104/item/1", `{"id":"1"}`, base.Add(20*time.Millisecond))
	m1 := httpMockAt("mock-1", "http://127.0.0.1:19104/item/2", `{"id":"2"}`, base.Add(220*time.Millisecond))
	m2 := httpMockAt("mock-2", "http://127.0.0.1:19104/item/3", `{"id":"3"}`, base.Add(420*time.Millisecond))

	expected := map[string][]models.MockEntry{
		"t-1": {{Name: "mock-0", Kind: "Http"}},
		"t-2": {{Name: "mock-1", Kind: "Http"}}, // deleted on disk
		"t-3": {{Name: "mock-2", Kind: "Http"}},
	}
	mapped := map[string]bool{"mock-0": true, "mock-1": true, "mock-2": true}
	r := &Replayer{logger: zap.NewNop(), config: config.New()}
	fb, _ := r.scopeAbsentTestCases("test-set-0", []*models.TestCase{tc1, tc3}, expected, nil, mapped, nil, nil, nil, []*models.Mock{m0, m1, m2})
	if len(fb) != 0 {
		t.Fatalf("no absent tests -> want empty fallback, got %+v", fb)
	}
	plan := newExactPlan(expected, nil, []*models.Mock{m0, m1, m2})
	for _, p := range plan.pool {
		if p == "mock-1" {
			t.Fatal("deleted test's mock-1 leaked into plan.pool")
		}
	}
}

func TestAbsentMapping_LegacyOmittedZeroCallTestStaysStrictWhileHandEditsScope(t *testing.T) {
	// In both s12-routing streaming-mapped recordings (where record.go skipped
	// len(realMockEntries)==0 while window_mappings.go still stamped
	// s12-routing) and legacy non-s12 recordings, a recorded 0-call test like
	// GET /health was omitted from mappings.yaml. It MUST stay strictly empty
	// (Owned=[], Concurrent=nil) so a NEW dependency call fails closed — even
	// when background worker/passthrough mocks fall inside its window or when
	// all mapped tests were renamed — while hand-renamed and hand-added copy
	// tests in the same recording still scope cleanly.
	base := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

	for _, s12Routing := range []bool{true, false} {
		name := "legacy_non_s12"
		if s12Routing {
			name = "s12_routing_streaming"
		}
		t.Run(name, func(t *testing.T) {
			tc1 := &models.TestCase{
				Kind:     models.HTTP,
				Name:     "get-order-1",
				HTTPReq:  models.HTTPReq{Timestamp: base},
				HTTPResp: models.HTTPResp{Timestamp: base.Add(100 * time.Millisecond)},
			}
			tcHealth := &models.TestCase{
				Kind:     models.HTTP,
				Name:     "get-health-2",
				HTTPReq:  models.HTTPReq{Timestamp: base.Add(200 * time.Millisecond)},
				HTTPResp: models.HTTPResp{Timestamp: base.Add(250 * time.Millisecond)},
			}
			tc3Renamed := &models.TestCase{
				Kind:     models.HTTP,
				Name:     "test-3-renamed",
				HTTPReq:  models.HTTPReq{Timestamp: base.Add(400 * time.Millisecond)},
				HTTPResp: models.HTTPResp{Timestamp: base.Add(500 * time.Millisecond)},
			}
			tc4Added := &models.TestCase{
				Kind:     models.HTTP,
				Name:     "test-4",
				HTTPReq:  models.HTTPReq{Timestamp: base},
				HTTPResp: models.HTTPResp{Timestamp: base.Add(100 * time.Millisecond)},
			}

			m0 := httpMockAt("mock-0", "http://127.0.0.1:19104/item/1", `{"id":"1"}`, base.Add(20*time.Millisecond))
			m2 := httpMockAt("mock-2", "http://127.0.0.1:19104/item/3", `{"id":"3"}`, base.Add(420*time.Millisecond))

			expected := map[string][]models.MockEntry{
				"get-order-1": {{Name: "mock-0", Kind: "Http"}},
				"get-order-3": {{Name: "mock-2", Kind: "Http"}}, // orphaned after rename
			}
			mapped := map[string]bool{"mock-0": true, "mock-2": true}

			r := &Replayer{logger: zap.NewNop(), config: config.New()}
			fb, _ := r.scopeAbsentTestCasesWithRecordInfo(
				"test-set-0",
				[]*models.TestCase{tc1, tcHealth, tc3Renamed, tc4Added},
				expected,
				nil,
				mapped,
				nil,
				nil,
				nil,
				s12Routing,
				[]*models.Mock{m0, m2},
			)

			if len(expected["get-health-2"]) != 0 || len(fb["get-health-2"]) != 0 {
				t.Fatalf("omitted 0-call test get-health-2 must stay strictly empty; expected=%v fb=%v", expected["get-health-2"], fb["get-health-2"])
			}
			if len(expected["test-3-renamed"]) != 1 || expected["test-3-renamed"][0].Name != "mock-2" {
				t.Fatalf("test-3-renamed expected [mock-2], got %+v", expected["test-3-renamed"])
			}
			if len(fb["test-4"]) == 0 || fb["test-4"][0] != "mock-0" {
				t.Fatalf("test-4 fallback = %v, want mock-0 first", fb["test-4"])
			}

			plan := newExactPlan(expected, nil, []*models.Mock{m0, m2})
			plan.absentUnmapped = fb
			instr := &shareInstr{prInstr: &prInstr{}, serves: true, stored: true, claimed: map[string]string{}}
			r.instrumentation = instr
			for _, id := range []string{"get-health-2", "test-3-renamed", "test-4"} {
				if err := r.serveExactTest(context.Background(), plan, id, testOpening{}); err != nil {
					t.Fatalf("serveExactTest(%s): %v", id, err)
				}
			}
			sent := map[string]models.ExactServing{}
			for _, p := range instr.allParams {
				if p.Exact != nil && p.Exact.Test != "" {
					sent[p.Exact.Test] = *p.Exact
				}
			}
			if got := sent["get-health-2"]; len(got.Owned) != 0 || len(got.Concurrent) != 0 {
				t.Fatalf("omitted 0-call test get-health-2 served %+v, want strictly empty", got)
			}
			if got := sent["test-3-renamed"]; !reflect.DeepEqual(got.Owned, []string{"mock-2"}) || len(got.Concurrent) != 0 {
				t.Fatalf("test-3-renamed served %+v, want Owned=[mock-2]", got)
			}
			if got := sent["test-4"]; len(got.Owned) != 0 || len(got.Concurrent) == 0 || got.Concurrent[0] != "mock-0" {
				t.Fatalf("test-4 served %+v, want Concurrent starting with mock-0", got)
			}
		})
	}

	t.Run("background_worker_and_passthrough_mock_in_window_stays_strict", func(t *testing.T) {
		tc1 := &models.TestCase{
			Kind:     models.HTTP,
			Name:     "get-order-1",
			HTTPReq:  models.HTTPReq{Timestamp: base},
			HTTPResp: models.HTTPResp{Timestamp: base.Add(100 * time.Millisecond)},
		}
		tcHealth := &models.TestCase{
			Kind:     models.HTTP,
			Name:     "get-health-2",
			HTTPReq:  models.HTTPReq{Timestamp: base.Add(200 * time.Millisecond)},
			HTTPResp: models.HTTPResp{Timestamp: base.Add(280 * time.Millisecond)},
		}
		m0 := httpMockAt("mock-0", "http://127.0.0.1:19104/item/1", `{"id":"1"}`, base.Add(20*time.Millisecond))
		mWorker := httpMockAt("mock-worker-poll", "http://127.0.0.1:19104/poll", `{"ok":true}`, base.Add(220*time.Millisecond))
		mPT := httpMockAt("mock-passthrough", "http://127.0.0.1:19104/pt", `{"ok":true}`, base.Add(250*time.Millisecond))

		expected := map[string][]models.MockEntry{
			"get-order-1": {{Name: "mock-0", Kind: "Http"}},
		}
		mapped := map[string]bool{"mock-0": true, "mock-worker-poll": true}
		workerScope := []models.MockEntry{{Name: "mock-worker-poll", Kind: "Http"}}
		passThrough := map[string]bool{"mock-passthrough": true}

		r := &Replayer{logger: zap.NewNop(), config: config.New()}
		fb, _ := r.scopeAbsentTestCasesWithRecordInfo(
			"test-set-0",
			[]*models.TestCase{tc1, tcHealth},
			expected,
			workerScope,
			mapped,
			passThrough,
			nil,
			nil,
			true,
			[]*models.Mock{m0, mWorker, mPT},
		)
		if len(expected["get-health-2"]) != 0 || len(fb["get-health-2"]) != 0 {
			t.Fatalf("background/passthrough mocks in window must not leak Tier-3 mocks into 0-call test; expected=%v fb=%v", expected["get-health-2"], fb["get-health-2"])
		}
	})

	t.Run("all_mapped_tests_renamed_omitted_zero_call_still_strict", func(t *testing.T) {
		tcRenamed := &models.TestCase{
			Kind:     models.HTTP,
			Name:     "get-order-1-renamed",
			HTTPReq:  models.HTTPReq{Timestamp: base},
			HTTPResp: models.HTTPResp{Timestamp: base.Add(100 * time.Millisecond)},
		}
		tcHealth := &models.TestCase{
			Kind:     models.HTTP,
			Name:     "get-health-2",
			HTTPReq:  models.HTTPReq{Timestamp: base.Add(200 * time.Millisecond)},
			HTTPResp: models.HTTPResp{Timestamp: base.Add(250 * time.Millisecond)},
		}
		m0 := httpMockAt("mock-0", "http://127.0.0.1:19104/item/1", `{"id":"1"}`, base.Add(20*time.Millisecond))
		expected := map[string][]models.MockEntry{
			"get-order-1": {{Name: "mock-0", Kind: "Http"}},
		}
		mapped := map[string]bool{"mock-0": true}

		r := &Replayer{logger: zap.NewNop(), config: config.New()}
		fb, _ := r.scopeAbsentTestCasesWithRecordInfo(
			"test-set-0",
			[]*models.TestCase{tcRenamed, tcHealth},
			expected,
			nil,
			mapped,
			nil,
			nil,
			nil,
			true,
			[]*models.Mock{m0},
		)
		if len(expected["get-health-2"]) != 0 || len(fb["get-health-2"]) != 0 {
			t.Fatalf("omitted 0-call test must stay strictly empty even when all mapped tests were renamed; expected=%v fb=%v", expected["get-health-2"], fb["get-health-2"])
		}
		if len(expected["get-order-1-renamed"]) != 1 || expected["get-order-1-renamed"][0].Name != "mock-0" {
			t.Fatalf("get-order-1-renamed expected [mock-0], got %+v", expected["get-order-1-renamed"])
		}
	})
}

func TestAbsentMapping_SynthesizeOverlapConcurrencyIgnoresAbsentTests(t *testing.T) {
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	tcMapped := &models.TestCase{
		Name:     "test-1",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Timestamp: base},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(100 * time.Millisecond)},
	}
	tcHandAddedCopy := &models.TestCase{
		Name:     "test-4",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Timestamp: base},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(100 * time.Millisecond)},
	}
	m0 := httpMockAt("mock-0", "http://127.0.0.1:19101/item/1", `{"id":1}`, base.Add(50*time.Millisecond))
	mappings := map[string][]models.MockEntry{
		"test-1": {{Name: "mock-0", Kind: "Http"}},
	}

	conc := synthesizeOverlapConcurrency([]*models.TestCase{tcMapped, tcHandAddedCopy}, mappings, []*models.Mock{m0})
	if conc != nil {
		t.Fatalf("synthesizeOverlapConcurrency must not group an absent hand-added test with a mapped test, got %+v", conc)
	}
}

func TestAbsentMapping_DeletedOrphanAndHandAddedCopyCoexist(t *testing.T) {
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	tc1 := &models.TestCase{
		Name:     "test-1",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Timestamp: base},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(100 * time.Millisecond)},
	}
	// test-2 was deleted (its mock-1 is orphaned); test-4 is a hand-added copy of test-1.
	tc4 := &models.TestCase{
		Name:     "test-4",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Timestamp: base},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(100 * time.Millisecond)},
	}
	m0 := httpMockAt("mock-0", "http://127.0.0.1:19101/item/1", `{"id":1}`, base.Add(50*time.Millisecond))
	m1 := httpMockAt("mock-1", "http://127.0.0.1:19101/item/2", `{"id":2}`, base.Add(250*time.Millisecond))
	expected := map[string][]models.MockEntry{
		"test-1": {{Name: "mock-0", Kind: "Http"}},
		"test-2": {{Name: "mock-1", Kind: "Http"}},
	}
	mapped := map[string]bool{"mock-0": true, "mock-1": true}

	r := &Replayer{logger: zap.NewNop()}
	fb, _ := r.scopeAbsentTestCasesWithRecordInfo("test-set-0", []*models.TestCase{tc1, tc4}, expected, nil, mapped, nil, nil, nil, true, []*models.Mock{m0, m1})
	if len(fb["test-4"]) == 0 || fb["test-4"][0] != "mock-0" {
		t.Fatalf("hand-added copy coexisting with deleted orphan should get window-matched live mock-0 first, got %v", fb["test-4"])
	}
	if !slices.Contains(fb["test-4"], "mock-1") {
		t.Fatalf("expected remaining orphan mock-1 to remain reachable in fallback, got %v", fb["test-4"])
	}
}

func TestAbsentMapping_AnswerPlacedMockAndNoInPlaceOrphanMutation(t *testing.T) {
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	tc1 := &models.TestCase{
		Name:     "test-1",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Timestamp: base},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(100 * time.Millisecond)},
	}
	// Renamed test whose only mock is answer-placed (ReqTimestampMock before Start, ResTimestampMock inside window).
	tcRenamed := &models.TestCase{
		Name:     "test-2-renamed",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Timestamp: base.Add(200 * time.Millisecond)},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(300 * time.Millisecond)},
	}
	m0 := httpMockAt("mock-0", "http://127.0.0.1:19101/item/1", `{"id":1}`, base.Add(50*time.Millisecond))
	mAns := httpMockAt("mock-ans", "http://127.0.0.1:19101/item/2", `{"id":2}`, base.Add(150*time.Millisecond))
	mAns.Spec.ResTimestampMock = base.Add(250 * time.Millisecond)
	t.Cleanup(models.RegisterAnswerPlaced(models.HTTP, func(m *models.Mock) bool {
		return m != nil && m.Name == "mock-ans"
	}))

	origOrphanSlice := []models.MockEntry{{Name: "mock-ans", Kind: "Http"}}
	expected := map[string][]models.MockEntry{
		"test-1": {{Name: "mock-0", Kind: "Http"}},
		"test-2": origOrphanSlice,
	}
	mapped := map[string]bool{"mock-0": true, "mock-ans": true}

	r := &Replayer{logger: zap.NewNop()}
	// Legacy non-s12-routing recording: answer-placed mock inside window must NOT be mistaken for an omitted 0-call test.
	_, _ = r.scopeAbsentTestCasesWithRecordInfo("test-set-0", []*models.TestCase{tc1, tcRenamed}, expected, nil, mapped, nil, nil, nil, false, []*models.Mock{m0, mAns})
	if len(expected["test-2-renamed"]) != 1 || expected["test-2-renamed"][0].Name != "mock-ans" {
		t.Fatalf("answer-placed orphan mock should be reclaimed on non-s12 recording, got %+v", expected["test-2-renamed"])
	}
	if origOrphanSlice[0].Name != "mock-ans" {
		t.Fatalf("orphan reclamation mutated caller's original slice backing array in place: %+v", origOrphanSlice)
	}
}

// TestAbsentMapping_RecorderOmittedEntryWithUnmappedCallsUsesOwnWindowOnly
// covers a normal recording that intermittently wrote 12 mapping entries for
// 13 tests (mixed HTTP + gRPC), leaving one test absent from mappings.yaml
// while its own calls were recorded in mocks.yaml. Strict matching must:
//   - scope the omitted test to ONLY its own calls by time window,
//   - log ONCE per test set that the mapping entry was missing,
//   - serve its own HTTP + gRPC calls cleanly,
//   - never serve another test's calls (fail closed on another test's call),
//   - fail when the omitted test's own call changes.
func TestAbsentMapping_RecorderOmittedEntryWithUnmappedCallsUsesOwnWindowOnly(t *testing.T) {
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	var cases []*models.TestCase
	var allMocks []*models.Mock
	expected := make(map[string][]models.MockEntry, 12)
	mapped := make(map[string]bool, 24)

	for i := 1; i <= 12; i++ {
		tStart := base.Add(time.Duration(i*200) * time.Millisecond)
		tcName := fmt.Sprintf("get-item-%d", i)
		cases = append(cases, &models.TestCase{
			Name:     tcName,
			Kind:     models.HTTP,
			HTTPReq:  models.HTTPReq{Timestamp: tStart},
			HTTPResp: models.HTTPResp{Timestamp: tStart.Add(100 * time.Millisecond)},
		})
		mh := httpMockAt(
			fmt.Sprintf("mock-http-%d", i),
			fmt.Sprintf("http://127.0.0.1:19101/item/%d", i),
			fmt.Sprintf(`{"id":%d}`, i),
			tStart.Add(30*time.Millisecond),
		)
		mg := &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("mock-grpc-%d", i),
			Kind:    models.GRPC_EXPORT,
			Spec: models.MockSpec{
				GRPCReq: &models.GrpcReq{
					Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": fmt.Sprintf("/svc.Items/Get%d", i)}},
				},
				GRPCResp:         &models.GrpcResp{},
				ReqTimestampMock: tStart.Add(60 * time.Millisecond),
				ResTimestampMock: tStart.Add(70 * time.Millisecond),
			},
		}
		mg.TestModeInfo.Lifetime, mg.TestModeInfo.LifetimeDerived = models.LifetimePerTest, true
		allMocks = append(allMocks, mh, mg)
		expected[tcName] = []models.MockEntry{
			{Name: mh.Name, Kind: string(models.HTTP)},
			{Name: mg.Name, Kind: string(models.GRPC_EXPORT)},
		}
		mapped[mh.Name] = true
		mapped[mg.Name] = true
	}

	// Test 13: normal recorded test ("get-count-a-1") whose entry was omitted
	// from mappings.yaml, while its own HTTP + gRPC calls exist unmapped inside
	// its recorded window.
	omittedStart := base.Add(13 * 200 * time.Millisecond)
	tcOmitted := &models.TestCase{
		Name:     "get-count-a-1",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Timestamp: omittedStart},
		HTTPResp: models.HTTPResp{Timestamp: omittedStart.Add(100 * time.Millisecond)},
	}
	cases = append(cases, tcOmitted)
	omittedHTTP := httpMockAt(
		"mock-count-http",
		"http://127.0.0.1:19101/count/a",
		`{"count":42}`,
		omittedStart.Add(25*time.Millisecond),
	)
	omittedGRPC := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mock-count-grpc",
		Kind:    models.GRPC_EXPORT,
		Spec: models.MockSpec{
			GRPCReq: &models.GrpcReq{
				Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/svc.Counter/GetA"}},
			},
			GRPCResp:         &models.GrpcResp{},
			ReqTimestampMock: omittedStart.Add(55 * time.Millisecond),
			ResTimestampMock: omittedStart.Add(65 * time.Millisecond),
		},
	}
	omittedGRPC.TestModeInfo.Lifetime, omittedGRPC.TestModeInfo.LifetimeDerived = models.LifetimePerTest, true
	allMocks = append(allMocks, omittedHTTP, omittedGRPC)

	for _, s12Routing := range []bool{true, false} {
		sub := "legacy_non_s12"
		if s12Routing {
			sub = "s12_routing"
		}
		t.Run(sub, func(t *testing.T) {
			expCopy := make(map[string][]models.MockEntry, len(expected))
			for k, v := range expected {
				expCopy[k] = append([]models.MockEntry(nil), v...)
			}
			core, logs := observer.New(zapcore.InfoLevel)
			instr := &shareInstr{prInstr: &prInstr{}, serves: true, stored: true, claimed: map[string]string{}}
			r := &Replayer{logger: zap.New(core), config: config.New(), instrumentation: instr}
			fb, _ := r.scopeAbsentTestCasesWithRecordInfo("test-set-0", cases, expCopy, nil, mapped, nil, nil, nil, s12Routing, allMocks)

			// 1. Logged ONCE per test set naming get-count-a-1.
			if logs.Len() != 1 {
				t.Fatalf("expected exactly 1 INFO log for missing mapping entry, got %d: %+v", logs.Len(), logs.All())
			}
			if !strings.Contains(fmt.Sprint(logs.All()[0].ContextMap()["absentTests"]), "get-count-a-1") {
				t.Fatalf("log did not name omitted test get-count-a-1: %+v", logs.All()[0].ContextMap())
			}

			// 2. Scoped strictly to ONLY its own 2 recorded calls (HTTP + gRPC)
			//    by time window, with ZERO whole-set fallback mocks.
			gotOwned := expCopy["get-count-a-1"]
			if len(gotOwned) != 2 || gotOwned[0].Name != "mock-count-http" || gotOwned[1].Name != "mock-count-grpc" {
				t.Fatalf("get-count-a-1 owned = %+v, want [mock-count-http mock-count-grpc]", gotOwned)
			}
			if len(fb["get-count-a-1"]) != 0 {
				t.Fatalf("get-count-a-1 must NOT borrow whole-set mocks when its own calls were recorded: %v", fb["get-count-a-1"])
			}

			// 3. Drive real newExactPlan + serveExactTest wiring and feed the
			//    resulting Owned slice into proxy.MockManager so the test proves
			//    exact plan -> ServeExactTest isolation for HTTP + gRPC.
			plan := newExactPlan(expCopy, nil, allMocks)
			plan.absentUnmapped = fb
			if err := r.serveExactTest(context.Background(), plan, "get-count-a-1", testOpening{}); err != nil {
				t.Fatalf("serveExactTest(get-count-a-1): %v", err)
			}
			var gotExact *models.ExactServing
			for _, p := range instr.allParams {
				if p.Exact != nil && p.Exact.Test == "get-count-a-1" {
					cp := *p.Exact
					gotExact = &cp
				}
			}
			if gotExact == nil {
				t.Fatal("serveExactTest did not send ExactServing for get-count-a-1")
			}
			if !reflect.DeepEqual(gotExact.Owned, []string{"mock-count-http", "mock-count-grpc"}) || len(gotExact.Concurrent) != 0 {
				t.Fatalf("serveExactTest(get-count-a-1) = %+v, want Owned=[mock-count-http mock-count-grpc] Concurrent=[]", *gotExact)
			}

			byName := make(map[string]*models.Mock, len(allMocks))
			for _, m := range allMocks {
				byName[m.Name] = m
			}
			servedMocks := make([]*models.Mock, 0, len(gotExact.Owned))
			for _, n := range gotExact.Owned {
				servedMocks = append(servedMocks, byName[n])
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetFilteredMocks(allMocks)
			mm.SetUnFilteredMocks(nil)
			mm.ServeExactPool(models.PoolKeyNone, nil)
			mm.ServeExactTest(gotExact.Test, servedMocks)

			inWin, err := mm.GetPerTestMocksInWindow()
			if err != nil {
				t.Fatalf("GetPerTestMocksInWindow: %v", err)
			}
			names := make([]string, 0, len(inWin))
			hasChangedHTTP, hasChangedGRPC := false, false
			for _, m := range inWin {
				names = append(names, m.Name)
				if strings.HasPrefix(m.Name, "mock-http-") || strings.HasPrefix(m.Name, "mock-grpc-") {
					t.Fatalf("get-count-a-1 leaked another test's mock %q into its exact view", m.Name)
				}
				if m.Spec.HTTPReq != nil && m.Spec.HTTPReq.URL == "http://127.0.0.1:19101/count/changed" {
					hasChangedHTTP = true
				}
				if m.Spec.GRPCReq != nil && m.Spec.GRPCReq.Headers.PseudoHeaders[":path"] == "/svc.Counter/Changed" {
					hasChangedGRPC = true
				}
			}
			if len(names) != 2 || !slices.Contains(names, "mock-count-http") || !slices.Contains(names, "mock-count-grpc") {
				t.Fatalf("get-count-a-1 exact view = %v, want only [mock-count-http mock-count-grpc]", names)
			}
			if hasChangedHTTP || hasChangedGRPC {
				t.Fatalf("unexpected changed-endpoint mock present in get-count-a-1 exact view")
			}
		})
	}
}

func TestMappingNoticesSummary_DeduplicatesRetriesAndRendersInPrintSummary(t *testing.T) {
	var out bytes.Buffer
	cfg := config.New()
	cfg.DisableANSI = true
	r := &Replayer{
		logger:             zap.NewNop(),
		config:             cfg,
		console:            &out,
		completeTestReport: map[string]TestReportVerdict{"test-set-0": {total: 1, passed: 1, status: true}},
		totalTests:         1,
		totalTestPassed:    1,
	}
	notice := "test-4 is not in mappings.yaml: answered from the whole test set"
	if !r.recordMappingNotice("test-set-0", "test-4", notice) {
		t.Fatal("first recordMappingNotice should return true")
	}
	if r.recordMappingNotice("test-set-0", "test-4", notice) {
		t.Fatal("duplicate recordMappingNotice on retry should return false")
	}
	r.printSummary(context.Background(), true)
	got := out.String()
	if strings.Count(got, notice) != 1 {
		t.Fatalf("expected notice exactly once in printSummary output, got %d:\n%s", strings.Count(got, notice), got)
	}
}
