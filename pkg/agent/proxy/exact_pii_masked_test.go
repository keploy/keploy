package proxy

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func piiTestMock(name string, meta map[string]string, isFiltered bool) *models.Mock {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         meta,
			ReqTimestampMock: t0,
			ResTimestampMock: t0.Add(time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://upstream.test/" + name,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"ok":true}`,
			},
		},
		TestModeInfo: models.TestModeInfo{
			ID:         1,
			IsFiltered: isFiltered,
		},
	}
}

// TestPIIMaskedAnswerRelaxesExactMatchingForTestsLaterCalls verifies PII-masked
// relaxation through a real MockManager and every MockMemDb wrapper (scopedMockDb,
// roundScope via WithinRound, and heldScope via HoldToRound):
//   - Before a PII-masked answer is served: ExactMatching(db) == true.
//   - After serving a secret-redacted mock or an unmasked mock from a PII set
//     (keployPII without keployPIIFields): ExactMatching(db) stays true.
//   - After a refused consume of a PII-masked mock: ExactMatching(db) stays true.
//   - Once a PII-masked mock (non-empty keployPIIFields) is served in the open
//     test (including when passed as a metadata-stripped Mock by name):
//     ExactMatching(db) returns false across MockManager and all wrappers while
//     ExactServing(db) stays true.
//   - Opening the next test (or returning to the pool) resets ExactMatching(db)
//     to true with zero cross-test leakage.
func TestPIIMaskedAnswerRelaxesExactMatchingForTestsLaterCalls(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	secretMock := piiTestMock("mock-secret", map[string]string{
		"type":           "HTTP_CLIENT",
		"keployRedacted": "true",
	}, true)
	piiUnchangedMock := piiTestMock("mock-pii-unchanged", map[string]string{
		models.PIIMetadataKey: "v1:abc123",
	}, true)
	piiMaskedMock := piiTestMock("mock-pii-masked", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.email,body.phone",
	}, true)
	otherTestPIIMock := piiTestMock("mock-other-pii", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.ssn",
	}, true)
	laterPlainMock := piiTestMock("mock-later-plain", map[string]string{
		"type": "HTTP_CLIENT",
	}, true)
	test2Mock := piiTestMock("mock-test2-plain", map[string]string{
		"type": "HTTP_CLIENT",
	}, true)

	mm.SetFilteredMocks([]*models.Mock{secretMock, piiUnchangedMock, piiMaskedMock, laterPlainMock, test2Mock})
	mm.ServeExactPool("set-1", nil)
	mm.ServeExactTest("test-1", []*models.Mock{secretMock, piiUnchangedMock, piiMaskedMock, laterPlainMock})

	scoped := &scopedMockDb{MockMemDb: mm}
	snap, _ := mm.RoundSnapshot(integrations.RoundQuery{Kind: models.HTTP})
	roundScoped := mm.WithinRound(snap.At)
	heldTest1, _ := mm.HoldToRound(mm.MarkCallRound())

	assertState := func(wantDeliveredFakes, wantServing bool, step string) {
		t.Helper()
		for _, tc := range []struct {
			name string
			db   integrations.MockMemDb
		}{
			{"MockManager", mm},
			{"scopedMockDb", scoped},
			{"roundScope", roundScoped},
			{"heldScope", heldTest1},
		} {
			if !integrations.ExactMatching(tc.db) {
				t.Fatalf("%s: ExactMatching(%s) = false, want true (masked answer never disables exact matching)", step, tc.name)
			}
			if got := integrations.DeliveredPIIMaskedFakes(tc.db) != nil; got != wantDeliveredFakes {
				t.Fatalf("%s: DeliveredPIIMaskedFakes(%s)!=nil = %v, want %v", step, tc.name, got, wantDeliveredFakes)
			}
			if got := integrations.ExactServing(tc.db); got != wantServing {
				t.Fatalf("%s: ExactServing(%s) = %v, want %v", step, tc.name, got, wantServing)
			}
		}
		if !mm.ExactMatchingArmed() || mm.ExactMatchingSuppressed() {
			t.Fatalf("%s: ExactMatchingArmed=%v ExactMatchingSuppressed=%v; want true/false", step, mm.ExactMatchingArmed(), mm.ExactMatchingSuppressed())
		}
	}

	assertState(false, true, "before any mock served")

	// 1. Secret-redacted mock must NOT populate DeliveredPIIMaskedFakes.
	if !mm.DeleteFilteredMock(*secretMock) {
		t.Fatal("expected secret-redacted mock consume to succeed")
	}
	assertState(false, true, "after secret-redacted mock")

	// 2. Unmasked mock from a PII-enabled set (keployPII without keployPIIFields) must NOT populate DeliveredPIIMaskedFakes.
	if !mm.DeleteFilteredMock(*piiUnchangedMock) {
		t.Fatal("expected unchanged PII-set mock consume to succeed")
	}
	assertState(false, true, "after unchanged PII-set mock")

	// 3. Refused consume of a PII-masked mock not owned by test-1 must NOT populate DeliveredPIIMaskedFakes.
	if mm.DeleteFilteredMock(*otherTestPIIMock) {
		t.Fatal("expected unowned PII-masked mock consume to be refused")
	}
	assertState(false, true, "after refused PII-masked mock")

	// 4. Serving test-1's PII-masked mock (even via metadata-stripped Mock by name)
	// MUST keep ExactMatching==true and populate DeliveredPIIMaskedFakes.
	stripped := models.Mock{Name: piiMaskedMock.Name, Kind: models.HTTP}
	if !mm.DeleteFilteredMock(stripped) {
		t.Fatal("expected owned PII-masked mock consume to succeed")
	}
	assertState(true, true, "after PII-masked mock served in test-1")

	// 5. Subsequent call in the same test still sees ExactMatching == true and DeliveredPIIMaskedFakes != nil.
	if !mm.DeleteFilteredMock(*laterPlainMock) {
		t.Fatal("expected later mock in test-1 to still consume cleanly under ExactServing")
	}
	assertState(true, true, "after later mock in test-1")

	// 6. Returning to pool and opening test-2 MUST reset DeliveredPIIMaskedFakes
	// to nil on MockManager, scopedMockDb, and roundScope, while heldTest1 keeps
	// reading its held test-1 view (no cross-view leak).
	mm.ServeExactPool("set-1", nil)
	for _, tc := range []struct {
		name string
		db   integrations.MockMemDb
	}{
		{"MockManager", mm},
		{"scopedMockDb", scoped},
		{"roundScope", roundScoped},
	} {
		if !integrations.ExactMatching(tc.db) || integrations.DeliveredPIIMaskedFakes(tc.db) != nil {
			t.Fatalf("after returning to pool: %s must stay exact with nil DeliveredPIIMaskedFakes", tc.name)
		}
	}
	if integrations.DeliveredPIIMaskedFakes(heldTest1) == nil || !integrations.ExactMatching(heldTest1) {
		t.Fatal("heldTest1 must keep reading test-1 delivered fakes and stay exact after pool transition")
	}

	mm.ServeExactTest("test-2", []*models.Mock{test2Mock})
	heldTest2, _ := mm.HoldToRound(mm.MarkCallRound())
	for _, tc := range []struct {
		name string
		db   integrations.MockMemDb
	}{
		{"MockManager", mm},
		{"scopedMockDb", scoped},
		{"roundScope", roundScoped},
		{"heldTest2", heldTest2},
	} {
		if !integrations.ExactMatching(tc.db) || integrations.DeliveredPIIMaskedFakes(tc.db) != nil {
			t.Fatalf("after opening test-2: %s must stay exact with nil DeliveredPIIMaskedFakes", tc.name)
		}
	}
	if integrations.DeliveredPIIMaskedFakes(heldTest1) == nil {
		t.Fatal("heldTest1 must keep its held test-1 delivered fakes when test-2 opens")
	}

	// Opening test-3 and serving a PII-masked mock there must NOT leak into
	// heldTest2 (which is pinned to test-2).
	test3PII := piiTestMock("mock-test3-pii", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.ssn",
	}, true)
	mm.ServeExactTest("test-3", []*models.Mock{test3PII})
	if !mm.DeleteFilteredMock(*test3PII) {
		t.Fatal("expected test3PII consume to succeed")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) == nil {
		t.Fatal("expected test-3 ExactMatching==true and DeliveredPIIMaskedFakes!=nil after test3PII")
	}
	if integrations.DeliveredPIIMaskedFakes(heldTest2) != nil {
		t.Fatal("heldTest2 (pinned to test-2) must not observe test-3 delivered fakes")
	}
}

// TestPIIMaskedPoolOutsideTestDoesNotRelaxAndCarriedAheadDoes verifies that:
//   - A PII-masked pool mock served between tests (v.test == "") does NOT relax
//     ExactMatching for the pool or the next test.
//   - A PII-masked ahead mock answered for the next test before ServeExactTest
//     opened DOES relax ExactMatching once carried into that test's view.
func TestPIIMaskedPoolOutsideTestDoesNotRelaxAndCarriedAheadDoes(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	poolPIIMock := piiTestMock("mock-pool-pii", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.email",
	}, false)
	aheadPIIMock := piiTestMock("mock-ahead-pii", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.phone",
	}, true)
	followMock := piiTestMock("mock-follow", nil, true)

	mm.SetFilteredMocks([]*models.Mock{aheadPIIMock, followMock})
	mm.SetUnFilteredMocks([]*models.Mock{poolPIIMock})
	mm.ServeExactPool("set-1", []string{poolPIIMock.Name}, aheadPIIMock)

	// Pool mock served outside any test must not populate DeliveredPIIMaskedFakes.
	if !mm.MarkMockAsUsed(*poolPIIMock) {
		t.Fatal("expected pool mock MarkMockAsUsed to succeed")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
		t.Fatal("pool mock served outside any test must keep ExactMatching=true and DeliveredPIIMaskedFakes=nil")
	}

	// Next test's ahead PII-masked mock answered in the gap before ServeExactTest.
	if !mm.DeleteFilteredMock(*aheadPIIMock) {
		t.Fatal("expected ahead PII-masked mock consume to succeed in pool view")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
		t.Fatal("ahead consume in pool view must not populate pool view DeliveredPIIMaskedFakes")
	}

	// Carrying the answered ahead PII-masked mock into test-1 records its
	// delivered fakes on test-1 while keeping ExactMatching and ExactServing true.
	mm.ServeExactTest("test-1", []*models.Mock{aheadPIIMock, followMock})
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) == nil {
		t.Fatal("carried ahead PII-masked answer must populate DeliveredPIIMaskedFakes while keeping ExactMatching=true")
	}
	if !integrations.ExactServing(mm) {
		t.Fatal("ExactServing must stay true after a PII-masked answer")
	}

	// Next test starts with empty delivered fakes.
	mm.ServeExactTest("test-2", []*models.Mock{followMock})
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
		t.Fatal("test-2 must reset DeliveredPIIMaskedFakes to nil and keep ExactMatching=true")
	}
}

// TestPIIMaskedSetExactMatchingWithoutExactViewRelaxesAndResets verifies PII-masked relaxation
// when exact matching is armed via SetExactMatching(true) (without an
// exactView, e.g., keploy mock replay) and resets on SetScopeMocks /
// SetExactMatching.
func TestPIIMaskedSetExactMatchingWithoutExactViewRelaxesAndResets(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	secretMock := piiTestMock("mock-secret-scoped", map[string]string{
		"keployRedacted": "true",
	}, true)
	piiMock := piiTestMock("mock-pii-scoped", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.email",
	}, true)
	nextMock := piiTestMock("mock-next-scoped", nil, true)

	mm.SetExactMatching(true)
	mm.SetScopeMocks([]*models.Mock{secretMock, piiMock}, nil, true)

	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
		t.Fatal("expected ExactMatching == true and DeliveredPIIMaskedFakes == nil before PII-masked mock")
	}
	if !mm.DeleteFilteredMock(*secretMock) {
		t.Fatal("expected secretMock consume to succeed")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
		t.Fatal("secret-redacted mock must not populate DeliveredPIIMaskedFakes")
	}
	if !mm.DeleteFilteredMock(*piiMock) {
		t.Fatal("expected piiMock consume to succeed")
	}
	if !integrations.ExactMatching(mm) || !mm.ExactMatchingArmed() {
		t.Fatal("PII-masked mock must NEVER disable ExactMatching under SetExactMatching(true)")
	}
	if integrations.DeliveredPIIMaskedFakes(mm) == nil {
		t.Fatal("PII-masked mock must populate DeliveredPIIMaskedFakes under SetExactMatching(true)")
	}

	// Outside a test (open=false), consuming a PII-masked mock must NOT populate DeliveredPIIMaskedFakes.
	outsidePII := piiTestMock("mock-outside-pii-scoped", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.email",
	}, true)
	mm.SetScopeMocks([]*models.Mock{outsidePII}, nil, false)
	if !mm.DeleteFilteredMock(*outsidePII) {
		t.Fatal("expected outsidePII consume to succeed")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
		t.Fatal("consuming PII-masked mock outside an open test (open=false) must not populate DeliveredPIIMaskedFakes")
	}

	// Opening the next scoped test resets DeliveredPIIMaskedFakes.
	mm.SetScopeMocks([]*models.Mock{nextMock}, nil, true)
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
		t.Fatal("SetScopeMocks for next test must reset DeliveredPIIMaskedFakes to nil")
	}

	// Serving a metadata-stripped replacement via UpdateUnFilteredMock still
	// populates DeliveredPIIMaskedFakes, and ResetForReplaySession clears it cleanly.
	piiUnf := piiTestMock("mock-pii-unf-stripped", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.phone",
	}, false)
	mm.SetScopeMocks(nil, []*models.Mock{piiUnf}, true)
	strippedNew := &models.Mock{Name: piiUnf.Name, Kind: models.HTTP, TestModeInfo: piiUnf.TestModeInfo}
	if !mm.UpdateUnFilteredMock(piiUnf, strippedNew) {
		t.Fatal("expected UpdateUnFilteredMock(piiUnf, strippedNew) to succeed")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) == nil {
		t.Fatal("expected ExactMatching==true and DeliveredPIIMaskedFakes!=nil after metadata-stripped UpdateUnFilteredMock")
	}
	mm.ResetForReplaySession()
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
		t.Fatal("ResetForReplaySession must clear DeliveredPIIMaskedFakes when exactView is nil")
	}

	// Serving another PII-masked mock and re-arming SetExactMatching also resets DeliveredPIIMaskedFakes.
	piiMock2 := piiTestMock("mock-pii-scoped-2", map[string]string{
		models.PIIFieldsMetadataKey: "body.phone",
	}, true)
	mm.SetScopeMocks([]*models.Mock{piiMock2}, nil, true)
	if !mm.DeleteFilteredMock(*piiMock2) {
		t.Fatal("expected piiMock2 consume to succeed")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) == nil {
		t.Fatal("expected DeliveredPIIMaskedFakes!=nil after piiMock2 while ExactMatching stays true")
	}
	mm.SetExactMatching(true)
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
		t.Fatal("SetExactMatching(true) must reset DeliveredPIIMaskedFakes to nil")
	}
}

// TestPIIMaskedGapCallSettlingInNextTestDoesNotRelaxTest verifies that a
// between-tests gap call marked in the pool (readIn.test == "", !g.windowed(v))
// that settles after the next test opens does NOT relax the open test's
// ExactMatching and leaves PIIMaskedRelaxed=false on its consumed MockState.
func TestPIIMaskedGapCallSettlingInNextTestDoesNotRelaxTest(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	poolPII := piiTestMock("mock-gap-pii", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.email",
	}, false)
	own1 := piiTestMock("mock-own-gap-1", nil, true)

	mm.SetFilteredMocks([]*models.Mock{own1})
	mm.SetUnFilteredMocks([]*models.Mock{poolPII})
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{poolPII.Name}, nil)
	mm.ServeExactPool("set-1", []string{poolPII.Name})

	// Mark the call while the pool view is active (between tests).
	gapHeld, _ := mm.HoldToRound(mm.MarkCallRound())

	// Now open test-1 before the gap call settles its consume.
	mm.ServeExactTest("test-1", []*models.Mock{own1})
	if !gapHeld.DeleteFilteredMock(*poolPII) {
		t.Fatal("expected gap poolPII consume to settle")
	}
	if !integrations.ExactMatching(mm) {
		t.Fatal("between-tests gap call settling after test-1 opened must NOT relax test-1")
	}
	consumed := mm.GetConsumedMocks()
	var found bool
	for _, st := range consumed {
		if st.Name == poolPII.Name {
			found = true
			if st.PIIMaskedRelaxed {
				t.Fatalf("MockState for gap pool consume = %+v; want PIIMaskedRelaxed=false", st)
			}
		}
	}
	if !found {
		t.Fatalf("consumed mocks %+v missing %s", consumed, poolPII.Name)
	}
}

// TestPIIMaskedStickyORAcrossPoolReuseAndMatchReadThrough verifies:
//   - MarkMockAsUsed of a PII-masked mock in the pool leaves PIIMaskedRelaxed=false.
//   - Serving a reusable PII-masked mock inside an open test sets PIIMaskedRelaxed=true,
//     and a subsequent pool reuse of the same mock before GetConsumedMocks() drains
//     preserves PIIMaskedRelaxed=true (sticky-OR) without leaking into the next drain.
//   - MatchReadThrough of a PII-masked read-through mock does NOT relax in the pool
//     (nor via a pool-marked heldScope settling after a test opens), DOES relax inside
//     an open test (and sets PIIMaskedRelaxed=true), and resets on the next test.
func TestPIIMaskedStickyORAcrossPoolReuseAndMatchReadThrough(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	reusablePII := piiTestMock("mock-reusable-pii", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.email",
	}, false)
	rtPII := &models.Mock{
		Version: models.Version("api.keploy.io/v1beta2"),
		Name:    "mock-rt-pii",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                      "HTTP_CLIENT",
				models.MetadataLifetimeKey:  models.MetadataLifetimePerTest,
				models.PIIMetadataKey:       "v1:abc123",
				models.PIIFieldsMetadataKey: "body.email",
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://profile.internal/v1/user",
				Header: map[string]string{"Host": "profile.internal"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"email":"masked@example.invalid"}`,
			},
		},
		TestModeInfo: models.TestModeInfo{
			ID:              1,
			IsFiltered:      false,
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
	if !models.MarkReadThrough(rtPII) {
		t.Fatal("MarkReadThrough failed for rtPII")
	}
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	own1 := piiTestMock("mock-own-sticky-1", nil, true)
	own2 := piiTestMock("mock-own-sticky-2", nil, true)

	mm.SetMocksWithWindow([]*models.Mock{own1, own2, rtPII}, []*models.Mock{reusablePII}, t0.Add(-time.Minute), t0.Add(time.Minute))
	mm.ServeExactWorker([]string{reusablePII.Name})
	mm.ServeExactPool("set-1", []string{reusablePII.Name, rtPII.Name})

	// 1. Pool MarkMockAsUsed and pool MatchReadThrough must NOT relax or set PIIMaskedRelaxed.
	if !mm.MarkMockAsUsed(*reusablePII) {
		t.Fatal("expected pool MarkMockAsUsed(reusablePII) to succeed")
	}
	liveRT := &models.Mock{
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://profile.internal/v1/user",
				Header: map[string]string{"Host": "profile.internal"},
			},
		},
	}
	if got, ok := mm.MatchReadThrough(liveRT); !ok || got == nil {
		t.Fatal("expected pool MatchReadThrough(rtPII) to succeed")
	}
	if !integrations.ExactMatching(mm) {
		t.Fatal("pool serves must not relax ExactMatching")
	}
	for _, st := range mm.GetConsumedMocks() {
		if st.PIIMaskedRelaxed {
			t.Fatalf("pool drain had unexpected PIIMaskedRelaxed=true on %+v", st)
		}
	}

	// Capture a pool-marked heldScope BEFORE test-1 opens.
	poolHeld, _ := mm.HoldToRound(mm.MarkCallRound())

	// 2. Open test-1: pool-marked heldScope MatchReadThrough must NOT relax test-1.
	mm.ServeExactTest("test-1", []*models.Mock{own1})
	if got, ok := integrations.MatchReadThrough(poolHeld, liveRT); !ok || got == nil {
		t.Fatal("expected poolHeld MatchReadThrough(rtPII) to succeed")
	}
	if !integrations.ExactMatching(mm) {
		t.Fatal("pool-marked heldScope MatchReadThrough must not relax open test-1")
	}
	for _, st := range mm.GetConsumedMocks() {
		if st.PIIMaskedRelaxed {
			t.Fatalf("pool-marked heldScope MatchReadThrough must not set PIIMaskedRelaxed=true on %+v", st)
		}
	}

	// 3. In-test MatchReadThrough MUST record delivered fakes for test-1 (keeping ExactMatching=true) and set PIIMaskedRelaxed=true.
	if got, ok := mm.MatchReadThrough(liveRT); !ok || got == nil {
		t.Fatal("expected in-test MatchReadThrough(rtPII) to succeed")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) == nil {
		t.Fatal("in-test MatchReadThrough of PII-masked mock must populate DeliveredPIIMaskedFakes while keeping ExactMatching=true")
	}
	var rtRelaxed bool
	for _, st := range mm.GetConsumedMocks() {
		if st.Name == rtPII.Name && st.PIIMaskedRelaxed {
			rtRelaxed = true
		}
	}
	if !rtRelaxed {
		t.Fatal("expected PIIMaskedRelaxed=true for in-test MatchReadThrough(rtPII)")
	}

	// 4. Open test-2: fresh delivered fakes; serve reusablePII in test-2, then reuse it
	// in the pool BEFORE GetConsumedMocks() drains -> sticky-OR preserves true!
	mm.ServeExactTest("test-2", []*models.Mock{own2})
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
		t.Fatal("test-2 must start with nil DeliveredPIIMaskedFakes and ExactMatching=true")
	}
	if !mm.MarkMockAsUsed(*reusablePII) {
		t.Fatal("expected in-test MarkMockAsUsed(reusablePII) to succeed")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) == nil {
		t.Fatal("in-test MarkMockAsUsed(reusablePII) must populate DeliveredPIIMaskedFakes while keeping ExactMatching=true")
	}
	mm.ServeExactPool("set-1", []string{reusablePII.Name, rtPII.Name})
	if !mm.MarkMockAsUsed(*reusablePII) {
		t.Fatal("expected post-test pool MarkMockAsUsed(reusablePII) to succeed")
	}
	var stickyRelaxed bool
	for _, st := range mm.GetConsumedMocks() {
		if st.Name == reusablePII.Name && st.PIIMaskedRelaxed {
			stickyRelaxed = true
		}
	}
	if !stickyRelaxed {
		t.Fatal("post-test pool reuse before drain must preserve PIIMaskedRelaxed=true (sticky-OR)")
	}

	// 5. Next drain with ONLY a pool serve must NOT inherit PIIMaskedRelaxed=true.
	if !mm.MarkMockAsUsed(*reusablePII) {
		t.Fatal("expected second pool MarkMockAsUsed(reusablePII) to succeed")
	}
	for _, st := range mm.GetConsumedMocks() {
		if st.Name == reusablePII.Name && st.PIIMaskedRelaxed {
			t.Fatalf("subsequent pool-only drain must not inherit PIIMaskedRelaxed=true: %+v", st)
		}
	}
}

// TestPIIMaskedPerTierRestageClearsStaleNamesWithoutReset verifies that
// restaging filtered or unfiltered mocks without calling ResetForReplaySession
// replaces only that tier's PII-masked name set so a recycled mock name with
// PII metadata removed does not falsely relax ExactMatching, while the other
// tier's PII-masked names stay intact.
func TestPIIMaskedPerTierRestageClearsStaleNamesWithoutReset(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	oldFiltPII := piiTestMock("mock-recycled-filt", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.email",
	}, true)
	unfPII := piiTestMock("mock-kept-unf", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.phone",
	}, false)

	mm.SetFilteredMocks([]*models.Mock{oldFiltPII})
	mm.SetUnFilteredMocks([]*models.Mock{unfPII})

	// Restage filtered tier with the same name but NO PII metadata (no ResetForReplaySession).
	newFiltPlain := piiTestMock("mock-recycled-filt", map[string]string{"type": "HTTP_CLIENT"}, true)
	mm.SetFilteredMocks([]*models.Mock{newFiltPlain})

	mm.ServeExactWorker([]string{unfPII.Name})
	mm.ServeExactPool("set-2", []string{unfPII.Name})
	mm.ServeExactTest("test-1", []*models.Mock{newFiltPlain})

	strippedFilt := models.Mock{Name: newFiltPlain.Name, Kind: models.HTTP}
	if !mm.DeleteFilteredMock(strippedFilt) {
		t.Fatal("expected restaged plain filtered mock consume to succeed")
	}
	if !integrations.ExactMatching(mm) {
		t.Fatal("stale PII name from previous filtered staging must not falsely relax after SetFilteredMocks")
	}
	for _, st := range mm.GetConsumedMocks() {
		if st.PIIMaskedRelaxed {
			t.Fatalf("restaged plain filtered mock must have PIIMaskedRelaxed=false, got %+v", st)
		}
	}

	// The unfiltered tier's PII-masked name must still be intact after filtered restage.
	strippedUnf := models.Mock{
		Name: unfPII.Name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: unfPII.Spec.ReqTimestampMock,
			ResTimestampMock: unfPII.Spec.ResTimestampMock,
		},
		TestModeInfo: unfPII.TestModeInfo,
	}
	if !mm.MarkMockAsUsed(strippedUnf) {
		t.Fatal("expected unfiltered PII mock consume to succeed")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) == nil {
		t.Fatal("SetFilteredMocks must not clear unfiltered tier's PII-masked mocks (ExactMatching stays true)")
	}

	// Unscoped (SetExactMatching(true), exactView == nil) path: proves
	// m.exact.piiMaskedFiltered itself (not exactView.owned) both (a) records
	// delivered fakes on a metadata-stripped filtered PII mock and (b) clears
	// stale names when SetFilteredMocks restages without ResetForReplaySession.
	mmUnscoped := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mmUnscoped.Close)

	mmUnscoped.SetFilteredMocks([]*models.Mock{oldFiltPII})
	mmUnscoped.SetUnFilteredMocks([]*models.Mock{unfPII})
	mmUnscoped.SetExactMatching(true)

	strippedOldFilt := models.Mock{
		Name:         oldFiltPII.Name,
		Kind:         models.HTTP,
		Spec:         models.MockSpec{ReqTimestampMock: oldFiltPII.Spec.ReqTimestampMock, ResTimestampMock: oldFiltPII.Spec.ResTimestampMock},
		TestModeInfo: oldFiltPII.TestModeInfo,
	}
	if !mmUnscoped.DeleteFilteredMock(strippedOldFilt) {
		t.Fatal("expected unscoped metadata-stripped oldFiltPII consume to succeed")
	}
	if !integrations.ExactMatching(mmUnscoped) || integrations.DeliveredPIIMaskedFakes(mmUnscoped) == nil {
		t.Fatal("unscoped metadata-stripped filtered PII mock must populate DeliveredPIIMaskedFakes via piiMaskedFiltered while keeping ExactMatching=true")
	}
	var oldFiltFlagged bool
	for _, st := range mmUnscoped.GetConsumedMocks() {
		if st.Name == oldFiltPII.Name && st.PIIMaskedRelaxed {
			oldFiltFlagged = true
		}
	}
	if !oldFiltFlagged {
		t.Fatal("unscoped metadata-stripped filtered PII consume must stamp PIIMaskedRelaxed=true")
	}

	// Restage filtered tier with the same name and NO PII metadata (no ResetForReplaySession).
	mmUnscoped.SetFilteredMocks([]*models.Mock{newFiltPlain})
	mmUnscoped.SetExactMatching(true)
	if !integrations.ExactMatching(mmUnscoped) || integrations.DeliveredPIIMaskedFakes(mmUnscoped) != nil {
		t.Fatal("expected unscoped manager exact with nil DeliveredPIIMaskedFakes after SetExactMatching(true)")
	}
	strippedNewFilt := models.Mock{
		Name:         newFiltPlain.Name,
		Kind:         models.HTTP,
		Spec:         models.MockSpec{ReqTimestampMock: newFiltPlain.Spec.ReqTimestampMock, ResTimestampMock: newFiltPlain.Spec.ResTimestampMock},
		TestModeInfo: newFiltPlain.TestModeInfo,
	}
	if !mmUnscoped.DeleteFilteredMock(strippedNewFilt) {
		t.Fatal("expected unscoped restaged plain filtered mock consume to succeed")
	}
	if !integrations.ExactMatching(mmUnscoped) || integrations.DeliveredPIIMaskedFakes(mmUnscoped) != nil {
		t.Fatal("stale filtered PII name must not survive SetFilteredMocks restage in unscoped mode")
	}
	for _, st := range mmUnscoped.GetConsumedMocks() {
		if st.PIIMaskedRelaxed {
			t.Fatalf("unscoped restaged plain filtered mock must have PIIMaskedRelaxed=false, got %+v", st)
		}
	}
	// Unfiltered tier's PII-masked mock must still record delivered fakes in unscoped mode after filtered restage.
	if !mmUnscoped.MarkMockAsUsed(strippedUnf) {
		t.Fatal("expected unscoped unfiltered PII mock consume to succeed")
	}
	if !integrations.ExactMatching(mmUnscoped) || integrations.DeliveredPIIMaskedFakes(mmUnscoped) == nil {
		t.Fatal("SetFilteredMocks must not clear unscoped unfiltered tier's PII-masked mocks")
	}
}

// TestPIIMaskedOwnedMockSettledFromPoolHeldScopeRelaxesOpenTest verifies that
// when a call marked in the pool (readIn.test == "") settles an owned PII-masked
// mock after ServeExactTest has opened that test, exactConsumeIn relaxes the
// open test and marks PIIMaskedRelaxed=true.
func TestPIIMaskedOwnedMockSettledFromPoolHeldScopeRelaxesOpenTest(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	ownedPII := piiTestMock("mock-owned-pool-held", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.ssn",
	}, true)
	mm.SetFilteredMocks([]*models.Mock{ownedPII})
	mm.ServeExactPool("set-1", nil)

	// Mark while in pool (v.test == ""), then open test-1 owning ownedPII.
	poolHeld, _ := mm.HoldToRound(mm.MarkCallRound())
	mm.ServeExactTest("test-1", []*models.Mock{ownedPII})

	if !poolHeld.DeleteFilteredMock(*ownedPII) {
		t.Fatal("expected ownedPII consume via poolHeld to settle against test-1")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) == nil {
		t.Fatal("owned PII-masked mock consumed for test-1 must populate DeliveredPIIMaskedFakes while keeping ExactMatching=true")
	}
	var relaxed bool
	for _, st := range mm.GetConsumedMocks() {
		if st.Name == ownedPII.Name && st.PIIMaskedRelaxed {
			relaxed = true
		}
	}
	if !relaxed {
		t.Fatal("expected PIIMaskedRelaxed=true when owned PII-masked mock settled for test-1")
	}
}

// TestPIIMaskedSpendByKindBackgroundRelaxesCurrentTest verifies that
// spending a PII-masked background recording via SpendByKind during an open
// test also relaxes ExactMatching for that test's later calls and resets on
// the next test.
func TestPIIMaskedSpendByKindBackgroundRelaxesCurrentTest(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	bgPII := piiTestMock("mock-bg-pii", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.email",
	}, false)
	own1 := piiTestMock("mock-own-1", nil, true)
	own2 := piiTestMock("mock-own-2", nil, true)

	mm.SetFilteredMocks([]*models.Mock{own1, own2})
	mm.SetUnFilteredMocks([]*models.Mock{bgPII})
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{bgPII.Name}, nil)
	mm.ServeExactPool("set-1", []string{bgPII.Name})
	mm.ServeExactTest("test-1", []*models.Mock{own1})

	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
		t.Fatal("expected ExactMatching == true and DeliveredPIIMaskedFakes == nil before SpendByKind")
	}
	if !mm.SpendByKind(bgPII) {
		t.Fatal("expected SpendByKind(bgPII) to succeed")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) == nil {
		t.Fatal("expected ExactMatching == true and DeliveredPIIMaskedFakes != nil after SpendByKind served a PII-masked background mock")
	}
	if !integrations.ExactServing(mm) {
		t.Fatal("ExactServing must stay true after masked serve")
	}

	mm.ServeExactTest("test-2", []*models.Mock{own2})
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
		t.Fatal("next test must reset DeliveredPIIMaskedFakes to nil and keep ExactMatching=true")
	}
}

// TestPIIMaskedLateSettlingTest1HeldScopeDoesNotRelaxTest2 verifies that when
// a call marked in test-1 via HoldToRound settles a PII-masked worker/reusable
// mock (MarkMockAsUsed) or background mock (SpendByKind) AFTER test-2 has
// opened, relaxation targets test-1's held view only and NEVER relaxes test-2.
func TestPIIMaskedLateSettlingTest1HeldScopeDoesNotRelaxTest2(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	reusablePII := piiTestMock("mock-late-reusable-pii", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.email",
	}, false)
	bgPII := piiTestMock("mock-late-bg-pii", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.phone",
	}, false)
	own1 := piiTestMock("mock-late-own-1", nil, true)
	own2 := piiTestMock("mock-late-own-2", nil, true)

	mm.SetFilteredMocks([]*models.Mock{own1, own2})
	mm.SetUnFilteredMocks([]*models.Mock{reusablePII, bgPII})
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{bgPII.Name}, nil)
	mm.ServeExactWorker([]string{reusablePII.Name})
	mm.ServeExactPool("set-1", []string{reusablePII.Name, bgPII.Name})

	// Open test-1 and capture a heldScope for an in-flight call of test-1.
	mm.ServeExactTest("test-1", []*models.Mock{own1})
	held1, _ := mm.HoldToRound(mm.MarkCallRound())
	if !integrations.ExactMatching(held1) {
		t.Fatal("held1 must start strict while test-1 has served no PII mock")
	}

	// Open test-2 before test-1's late calls settle.
	mm.ServeExactTest("test-2", []*models.Mock{own2})
	if !integrations.ExactMatching(mm) {
		t.Fatal("test-2 must start strict")
	}

	// 1. Late MarkMockAsUsed of reusablePII through held1 must record delivered
	// fakes on held1 (test-1's view), record PIIMaskedRelaxed=true, and NEVER
	// leak into test-2 while keeping ExactMatching=true on both.
	if !held1.MarkMockAsUsed(*reusablePII) {
		t.Fatal("expected held1.MarkMockAsUsed(reusablePII) to succeed")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
		t.Fatal("late test-1 heldScope MarkMockAsUsed(reusablePII) must NOT leak delivered fakes into test-2")
	}
	if !integrations.ExactMatching(held1) || integrations.DeliveredPIIMaskedFakes(held1) == nil {
		t.Fatal("late test-1 heldScope MarkMockAsUsed(reusablePII) must record delivered fakes on held1 (test-1)")
	}
	var reusableRelaxed bool
	for _, st := range mm.GetConsumedMocks() {
		if st.Name == reusablePII.Name && st.PIIMaskedRelaxed {
			reusableRelaxed = true
		}
	}
	if !reusableRelaxed {
		t.Fatal("expected PIIMaskedRelaxed=true for late held1 reusablePII consume")
	}

	// 2. Late SpendByKind of bgPII through held1 must also leave test-2 strict
	// and record PIIMaskedRelaxed=true.
	if !held1.(*heldScope).SpendByKind(bgPII) {
		t.Fatal("expected held1.SpendByKind(bgPII) to succeed")
	}
	if !integrations.ExactMatching(mm) {
		t.Fatal("late test-1 heldScope SpendByKind(bgPII) must NOT relax test-2")
	}
	var bgRelaxed bool
	for _, st := range mm.GetConsumedMocks() {
		if st.Name == bgPII.Name && st.PIIMaskedRelaxed {
			bgRelaxed = true
		}
	}
	if !bgRelaxed {
		t.Fatal("expected PIIMaskedRelaxed=true for late held1 bgPII spend")
	}
}

// TestPIIMaskedRelaxedAtomicWithConcurrentDrain verifies that PIIMaskedRelaxed
// is written atomically inside flagMockAsUsed under consumedMu so a concurrent
// GetConsumedMocks() drain never observes a relaxed consume with
// PIIMaskedRelaxed=false.
func TestPIIMaskedRelaxedAtomicWithConcurrentDrain(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	reusablePII := piiTestMock("mock-atomic-reusable-pii", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.email",
	}, false)
	mm.SetUnFilteredMocks([]*models.Mock{reusablePII})
	mm.ServeExactWorkerReusableRules([]string{reusablePII.Name}, nil, []string{reusablePII.Name})
	mm.ServeExactPool("set-atomic", []string{reusablePII.Name})

	stop := make(chan struct{})
	errCh := make(chan string, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				for _, st := range mm.GetConsumedMocks() {
					if (st.Name == reusablePII.Name || st.Name == "mock-atomic-owned-pii") && !st.PIIMaskedRelaxed {
						select {
						case errCh <- "observed PIIMaskedRelaxed=false for " + st.Name:
						default:
						}
						return
					}
				}
			}
		}
	}()

	for i := 0; i < 40; i++ {
		ownedPII := piiTestMock("mock-atomic-owned-pii", map[string]string{
			models.PIIMetadataKey:       "v1:abc123",
			models.PIIFieldsMetadataKey: "body.ssn",
		}, true)
		mm.ServeExactTest("test-atomic", []*models.Mock{ownedPII})
		if !mm.DeleteFilteredMock(*ownedPII) {
			close(stop)
			wg.Wait()
			t.Fatalf("iter %d: DeleteFilteredMock(ownedPII) returned false", i)
		}
		if !mm.MarkMockAsUsed(*reusablePII) {
			close(stop)
			wg.Wait()
			t.Fatalf("iter %d: MarkMockAsUsed(reusablePII) returned false", i)
		}
	}
	close(stop)
	wg.Wait()
	select {
	case msg := <-errCh:
		t.Fatal(msg)
	default:
	}
}

// TestPIIMaskedNonSDKMockReplayRelaxes verifies that non-SDK `keploy mock replay`
// (SetExactMatching(true), exactView == nil, scopedSuite == false) relaxes
// ExactMatching after serving a PII-masked mock and records PIIMaskedRelaxed=true.
func TestPIIMaskedNonSDKMockReplayRelaxes(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	piiMock := piiTestMock("mock-nonsdk-pii", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.email",
	}, true)
	mm.SetFilteredMocks([]*models.Mock{piiMock})
	mm.SetExactMatching(true)

	if !integrations.ExactMatching(mm) {
		t.Fatal("non-SDK mock replay must start strict")
	}
	if !mm.DeleteFilteredMock(*piiMock) {
		t.Fatal("expected DeleteFilteredMock(piiMock) to succeed")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) == nil {
		t.Fatal("non-SDK mock replay must keep ExactMatching=true and populate DeliveredPIIMaskedFakes after serving a PII-masked mock")
	}
	var relaxed bool
	for _, st := range mm.GetConsumedMocks() {
		if st.Name == piiMock.Name && st.PIIMaskedRelaxed {
			relaxed = true
		}
	}
	if !relaxed {
		t.Fatal("non-SDK mock replay must record PIIMaskedRelaxed=true")
	}
}

// TestPIIMaskedParallelWorkerScopedMockDbIsolatedPerWorker verifies that in
// parallel-worker SDK mock replay (SetMappedUniverse + SetWorkerScope +
// scopedMockDb), serving a PII-masked mock in Worker 1 relaxes ONLY Worker 1's
// scope (leaving concurrent Worker 2 and bare MockManager strict), records
// PIIMaskedRelaxed=true, and resets cleanly when Worker 1's scope changes.
func TestPIIMaskedParallelWorkerScopedMockDbIsolatedPerWorker(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	p := &Proxy{logger: zap.NewNop(), mockManager: mm}

	w1PII := piiTestMock("mock-w1-pii", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.email",
	}, true)
	w2Plain := piiTestMock("mock-w2-plain", nil, true)
	mm.SetFilteredMocks([]*models.Mock{w1PII, w2Plain})
	mm.SetExactMatching(true)

	p.SetMappedUniverse([]string{w1PII.Name, w2Plain.Name})
	p.SetWorkerScope(101, []string{w1PII.Name})
	p.SetWorkerScope(202, []string{w2Plain.Name})

	w1 := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{101}}
	w2 := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{202}}

	if !integrations.ExactMatching(w1) || !integrations.ExactMatching(w2) {
		t.Fatal("both parallel workers must start strict")
	}
	if !w1.DeleteFilteredMock(*w1PII) {
		t.Fatal("expected w1.DeleteFilteredMock(w1PII) to succeed")
	}
	if !integrations.ExactMatching(w1) || integrations.DeliveredPIIMaskedFakes(w1) == nil {
		t.Fatal("worker 1 must keep ExactMatching=true and record DeliveredPIIMaskedFakes after serving its PII-masked mock")
	}
	if !integrations.ExactMatching(w2) || integrations.DeliveredPIIMaskedFakes(w2) != nil {
		t.Fatal("worker 1's PII-masked serve must NOT leak delivered fakes into concurrent worker 2")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
		t.Fatal("worker 1's PII-masked serve must NOT populate manager-wide deliveredFakes")
	}
	var w1Relaxed bool
	for _, st := range mm.GetConsumedMocks() {
		if st.Name == w1PII.Name && st.PIIMaskedRelaxed {
			w1Relaxed = true
		}
	}
	if !w1Relaxed {
		t.Fatal("worker 1's PII-masked serve must record PIIMaskedRelaxed=true")
	}

	// Next test on worker 1 gets a fresh scope and must start with nil delivered fakes.
	p.SetWorkerScope(101, []string{w2Plain.Name})
	if !integrations.ExactMatching(w1) || integrations.DeliveredPIIMaskedFakes(w1) != nil {
		t.Fatal("worker 1 must reset DeliveredPIIMaskedFakes on next SetWorkerScope")
	}

	// Reverse order (worker 2 serves masked mock while worker 1 stays clean).
	w2PII := piiTestMock("mock-w2-pii-rev", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.phone",
	}, true)
	w1Plain := piiTestMock("mock-w1-plain-rev", nil, true)
	mm.SetFilteredMocks([]*models.Mock{w1Plain, w2PII})
	mm.SetExactMatching(true)
	p.SetMappedUniverse([]string{w1Plain.Name, w2PII.Name})
	p.SetWorkerScope(101, []string{w1Plain.Name})
	p.SetWorkerScope(202, []string{w2PII.Name})
	if !integrations.ExactMatching(w1) || !integrations.ExactMatching(w2) {
		t.Fatal("both workers must start strict in reverse-order subcase")
	}
	if !w2.DeleteFilteredMock(*w2PII) {
		t.Fatal("expected w2.DeleteFilteredMock(w2PII) to succeed")
	}
	if !integrations.ExactMatching(w2) || integrations.DeliveredPIIMaskedFakes(w2) == nil {
		t.Fatal("worker 2 must keep ExactMatching=true and record DeliveredPIIMaskedFakes after serving its PII-masked mock")
	}
	if !integrations.ExactMatching(w1) || integrations.DeliveredPIIMaskedFakes(w1) != nil {
		t.Fatal("worker 2's PII-masked serve must NOT leak delivered fakes into concurrent worker 1")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
		t.Fatal("worker 2's PII-masked serve must NOT populate manager-wide deliveredFakes")
	}
	p.SetWorkerScope(202, []string{w1Plain.Name})
	if !integrations.ExactMatching(w2) || integrations.DeliveredPIIMaskedFakes(w2) != nil {
		t.Fatal("worker 2 must reset DeliveredPIIMaskedFakes on next SetWorkerScope")
	}
}

// TestPIIMaskedRetainedStartupSetScopeAndCloseWindow verifies:
//   - SetMocksWithWindowRetainingStartup(..., retainStartup=true) preserves
//     startup-tier PII names so metadata-stripped DeleteStartupMock still relaxes.
//   - SetScopeMocks replaces (never merges) filtered/unfiltered PII names so
//     a recycled plain mock name does not falsely relax the next test.
//   - CloseActiveTestWindow clears both piiMaskedServed and filtered PII names.
//   - UpdateUnFilteredMock on a filtered PII mock does not pollute
//     piiMaskedUnfiltered across tiers.
func TestPIIMaskedRetainedStartupSetScopeAndCloseWindow(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	startupPII := piiTestMock("mock-startup-pii", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.email",
	}, true)
	startupPII.Spec.ReqTimestampMock = t0.Add(-time.Minute)
	startupPII.Spec.ResTimestampMock = t0.Add(-59 * time.Second)
	t1Plain := piiTestMock("mock-t1-plain", nil, true)
	t1Plain.Spec.ReqTimestampMock = t0.Add(time.Second)
	t1Plain.Spec.ResTimestampMock = t0.Add(2 * time.Second)
	t2Plain := piiTestMock("mock-t2-plain", nil, true)
	t2Plain.Spec.ReqTimestampMock = t0.Add(2*time.Minute + time.Second)
	t2Plain.Spec.ResTimestampMock = t0.Add(2*time.Minute + 2*time.Second)

	// Boot staging + test-1 window place startupPII in m.startup with startupBandCutoff=t0.
	mm.SetMocksWithWindow([]*models.Mock{startupPII}, nil, models.BaseTime, t0)
	mm.SetMocksWithWindow([]*models.Mock{startupPII.ShallowCopy(), t1Plain}, nil, t0, t0.Add(time.Minute))
	// Test-2 window with retainStartup=true (production keploy test path) replaces filtered with plain mocks while retaining m.startup.
	if err := mm.SetMocksWithWindowRetainingStartup([]*models.Mock{t2Plain}, nil, t0.Add(2*time.Minute), t0.Add(3*time.Minute), true); err != nil {
		t.Fatalf("SetMocksWithWindowRetainingStartup: %v", err)
	}
	mm.SetExactMatching(true)

	// Consume metadata-stripped copy of retained startupPII -> must populate DeliveredPIIMaskedFakes while keeping ExactMatching=true!
	strippedStartup := models.Mock{Name: startupPII.Name, Kind: models.HTTP}
	if !mm.DeleteStartupMock(strippedStartup) {
		t.Fatal("expected DeleteStartupMock(strippedStartup) to succeed")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) == nil {
		t.Fatal("retained startup PII mock (metadata-stripped) must populate DeliveredPIIMaskedFakes while keeping ExactMatching=true")
	}

	// CloseActiveTestWindow must reset DeliveredPIIMaskedFakes and clear filtered PII names.
	mm.CloseActiveTestWindow()
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
		t.Fatal("CloseActiveTestWindow must clear deliveredFakes")
	}

	// SetScopeMocks replacing a PII mock with a plain mock of the same name must NOT retain stale PII name.
	recycledPII := piiTestMock("mock-scope-recycled", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.ssn",
	}, true)
	mm.SetScopeMocks([]*models.Mock{recycledPII}, nil, true)
	// Try UpdateUnFilteredMock on a filtered PII mock (must NOT pollute piiMaskedUnfiltered).
	strippedRepl := piiTestMock("mock-scope-recycled", nil, false)
	_ = mm.UpdateUnFilteredMock(recycledPII, strippedRepl)

	// Next test stages a PLAIN mock with the exact same name via SetScopeMocks.
	recycledPlain := piiTestMock("mock-scope-recycled", map[string]string{"type": "HTTP_CLIENT"}, true)
	mm.SetScopeMocks([]*models.Mock{recycledPlain}, nil, true)
	strippedRecycledPlain := models.Mock{
		Name: recycledPlain.Name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: recycledPlain.Spec.ReqTimestampMock,
			ResTimestampMock: recycledPlain.Spec.ResTimestampMock,
		},
		TestModeInfo: recycledPlain.TestModeInfo,
	}
	if !mm.DeleteFilteredMock(strippedRecycledPlain) {
		t.Fatal("expected DeleteFilteredMock(recycledPlain) to succeed")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
		t.Fatal("recycled plain mock after SetScopeMocks + UpdateUnFilteredMock must NOT populate DeliveredPIIMaskedFakes")
	}
}

// TestPIIMaskedLiveStartsWorkersIsolatedAndReset verifies per-worker PII-masked
// relaxation for starts.Default live workers (scopedMockDb{live: true}) under
// both SetScopedSuite(false) and SetScopedSuite(true):
//   - Serving a PII-masked mock in worker 1 (DeleteUnFilteredMock, MarkMockAsUsed,
//     or MatchReadThrough) relaxes ONLY worker 1, leaves concurrent worker 2 and
//     bare MockManager strict, and records PIIMaskedRelaxed=true.
//   - Even if bare MockManager relaxes (unscoped connection), worker 2 stays
//     strict under ExactMatching and ExactMatchingArmed.
//   - Ending worker 1's test and starting the next test starts strict again.
func TestPIIMaskedLiveStartsWorkersIsolatedAndReset(t *testing.T) {
	for _, scopedSuite := range []bool{false, true} {
		t.Run(fmt.Sprintf("scopedSuite=%v", scopedSuite), func(t *testing.T) {
			starts.Default.Reset()
			t.Cleanup(starts.Default.Reset)

			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			t.Cleanup(mm.Close)

			now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
			starts.Default.SetTable("/app", map[string]models.SetTable{"set-live": {Runner: []string{"boot-0"}}})
			starts.Default.Begin(9101, "suite-a", "/app", true, now)
			starts.Default.Begin(9102, "suite-b", "/app", true, now)
			starts.Default.Begin(9101, "test-w1", "/app", false, now.Add(time.Millisecond))
			starts.Default.Begin(9102, "test-w2", "/app", false, now.Add(2*time.Millisecond))

			unfPII := piiTestMock("mock-live-unf-pii", map[string]string{
				models.PIIMetadataKey:       "v1:abc123",
				models.PIIFieldsMetadataKey: "body.email",
			}, false)
			barePII := piiTestMock("mock-live-bare-pii", map[string]string{
				models.PIIMetadataKey:       "v1:abc123",
				models.PIIFieldsMetadataKey: "body.ssn",
			}, true)
			mm.SetFilteredMocks([]*models.Mock{barePII})
			mm.SetUnFilteredMocks([]*models.Mock{unfPII})
			mm.SetExactMatching(true)
			mm.SetScopedSuite(scopedSuite)

			w1 := &scopedMockDb{MockMemDb: mm, pid: 9101, live: true}
			w2 := &scopedMockDb{MockMemDb: mm, pid: 9102, live: true}

			if !integrations.ExactMatching(w1) || !integrations.ExactMatching(w2) {
				t.Fatal("both live starts.Default workers must start strict")
			}

			// Worker 1 serves unfPII via MarkMockAsUsed -> ONLY worker 1 gets DeliveredPIIMaskedFakes (ExactMatching stays true).
			if !w1.MarkMockAsUsed(*unfPII) {
				t.Fatal("expected w1.MarkMockAsUsed(unfPII) to succeed")
			}
			if !integrations.ExactMatching(w1) || integrations.DeliveredPIIMaskedFakes(w1) == nil {
				t.Fatal("live worker 1 must keep ExactMatching=true and populate DeliveredPIIMaskedFakes after serving PII-masked mock")
			}
			if !integrations.ExactMatching(w2) || integrations.DeliveredPIIMaskedFakes(w2) != nil {
				t.Fatal("live worker 1 must NOT leak delivered fakes into concurrent worker 2")
			}
			if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
				t.Fatal("live worker 1 must NOT populate manager-wide deliveredFakes")
			}
			var gotRelaxed bool
			for _, st := range mm.GetConsumedMocks() {
				if st.Name == unfPII.Name && st.PIIMaskedRelaxed {
					gotRelaxed = true
				}
			}
			if !gotRelaxed {
				t.Fatal("live worker 1 PII serve must record PIIMaskedRelaxed=true")
			}

			// Even if bare mm records manager-wide delivered fakes, w2 stays isolated.
			mm.recordDeliveredFakesOnManager(barePII)
			if !integrations.ExactMatching(w2) || !w2.ExactMatchingArmed() || integrations.DeliveredPIIMaskedFakes(w2) != nil {
				t.Fatal("bare manager delivered fakes must NOT leak into scoped worker 2")
			}
			mm.exact.deliveredFakes.Store(nil)

			// Worker 1 ends test-w1 and opens a fresh test -> nil delivered fakes again.
			starts.Default.End(9101, "test-w1", false, now.Add(3*time.Millisecond))
			if !integrations.ExactMatching(w1) || integrations.DeliveredPIIMaskedFakes(w1) != nil {
				t.Fatal("worker 1 outside test after End must have nil DeliveredPIIMaskedFakes")
			}
			starts.Default.Begin(9101, "test-w1", "/app", false, now.Add(4*time.Millisecond))
			if !integrations.ExactMatching(w1) || integrations.DeliveredPIIMaskedFakes(w1) != nil {
				t.Fatal("worker 1 re-entering test after End must start with nil DeliveredPIIMaskedFakes")
			}

			// Reverse order: worker 2 serves a PII-masked mock while worker 1 stays clean.
			unfPII2 := piiTestMock("mock-live-unf-pii-w2", map[string]string{
				models.PIIMetadataKey:       "v1:abc123",
				models.PIIFieldsMetadataKey: "body.phone",
			}, false)
			mm.SetUnFilteredMocks([]*models.Mock{unfPII2})
			if !w2.MarkMockAsUsed(*unfPII2) {
				t.Fatal("expected w2.MarkMockAsUsed(unfPII2) to succeed")
			}
			if !integrations.ExactMatching(w2) || integrations.DeliveredPIIMaskedFakes(w2) == nil {
				t.Fatal("live worker 2 must keep ExactMatching=true and populate DeliveredPIIMaskedFakes")
			}
			if !integrations.ExactMatching(w1) || integrations.DeliveredPIIMaskedFakes(w1) != nil {
				t.Fatal("live worker 2 must NOT leak delivered fakes into concurrent live worker 1")
			}
			if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
				t.Fatal("live worker 2 must NOT populate manager-wide deliveredFakes")
			}
			starts.Default.End(9102, "test-w2", false, now.Add(5*time.Millisecond))
			starts.Default.Begin(9102, "test-w2", "/app", false, now.Add(6*time.Millisecond))
			if !integrations.ExactMatching(w2) || integrations.DeliveredPIIMaskedFakes(w2) != nil {
				t.Fatal("worker 2 re-entering test after End must start with nil DeliveredPIIMaskedFakes")
			}
		})
	}
}

// TestPIIMaskedSetWorkerScopeWithoutUniverseIsolated verifies that SetWorkerScope
// without SetMappedUniverse still relaxes ONLY the serving worker (and flags
// PIIMaskedRelaxed=true) without contaminating concurrent workers.
func TestPIIMaskedSetWorkerScopeWithoutUniverseIsolated(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	p := &Proxy{logger: zap.NewNop(), mockManager: mm}

	piiMock := piiTestMock("mock-nouniv-pii", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.phone",
	}, true)
	mm.SetFilteredMocks([]*models.Mock{piiMock})
	mm.SetExactMatching(true)
	// Deliberately omit p.SetMappedUniverse(...)!
	p.SetWorkerScope(301, []string{piiMock.Name})
	p.SetWorkerScope(302, []string{"other-mock"})

	w1 := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{301}}
	w2 := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{302}}

	if !w1.DeleteFilteredMock(*piiMock) {
		t.Fatal("expected w1.DeleteFilteredMock(piiMock) to succeed")
	}
	if !integrations.ExactMatching(w1) || integrations.DeliveredPIIMaskedFakes(w1) == nil {
		t.Fatal("w1 must keep ExactMatching=true and populate DeliveredPIIMaskedFakes after serving PII-masked mock without SetMappedUniverse")
	}
	if !integrations.ExactMatching(w2) || integrations.DeliveredPIIMaskedFakes(w2) != nil {
		t.Fatal("w1 must NOT leak delivered fakes into concurrent w2 without SetMappedUniverse")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) != nil {
		t.Fatal("w1 must NOT populate manager-wide deliveredFakes")
	}
	var relaxed bool
	for _, st := range mm.GetConsumedMocks() {
		if st.Name == piiMock.Name && st.PIIMaskedRelaxed {
			relaxed = true
		}
	}
	if !relaxed {
		t.Fatal("expected PIIMaskedRelaxed=true without SetMappedUniverse")
	}
}

// TestPIIMaskedSetExactMatchingAndInstanceMgrsClearWorkerRelaxed verifies:
//   - SetExactMatching(false) followed by SetExactMatching(true) clears stale
//     workerPIIRelaxed entries.
//   - ClearWorkerScope / SetWorkerScope clears workerPIIRelaxed on BOTH the
//     run manager and multi-worker instance managers in p.instances.mgrs.
//   - SetMocksWithWindow resets piiMaskedServed between direct window transitions,
//     while a failed SetMocksWithWindowRetainingStartup preserves it.
func TestPIIMaskedSetExactMatchingAndInstanceMgrsClearWorkerRelaxed(t *testing.T) {
	runMM := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(runMM.Close)
	instMM := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(instMM.Close)

	p := &Proxy{logger: zap.NewNop(), mockManager: runMM}
	p.instances.mu.Lock()
	p.instances.mgrs = map[uint32]*MockManager{7: instMM}
	p.instances.mu.Unlock()

	runMM.SetExactMatching(true)
	instMM.SetExactMatching(true)

	p.SetWorkerScope(401, []string{"m-1"})
	wRun := &scopedMockDb{MockMemDb: runMM, src: p, chain: []uint32{401}}
	wInst := &scopedMockDb{MockMemDb: instMM, src: p, chain: []uint32{401}}
	scope := wRun.scope()
	if scope == "" {
		t.Fatal("expected non-empty scope for worker 401")
	}

	samplePII := piiTestMock("m-1", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.email",
	}, true)
	runMM.recordWorkerDeliveredFakes(scope, samplePII)
	instMM.recordWorkerDeliveredFakes(scope, samplePII)
	if integrations.DeliveredPIIMaskedFakes(wRun) == nil || integrations.DeliveredPIIMaskedFakes(wInst) == nil {
		t.Fatal("expected both run and instance managers to report delivered fakes before clear")
	}
	if !integrations.ExactMatching(wRun) || !integrations.ExactMatching(wInst) {
		t.Fatal("expected ExactMatching to stay true on both managers")
	}

	// SetExactMatching(false) -> SetExactMatching(true) must clear worker delivered fakes.
	runMM.SetExactMatching(false)
	runMM.SetExactMatching(true)
	if integrations.DeliveredPIIMaskedFakes(wRun) != nil {
		t.Fatal("SetExactMatching must clear worker delivered fakes")
	}

	// Re-record both, then ClearWorkerScope must clear BOTH runMM and instMM.
	runMM.recordWorkerDeliveredFakes(scope, samplePII)
	instMM.recordWorkerDeliveredFakes(scope, samplePII)
	p.ClearWorkerScope(401)
	if runMM.workerDeliveredFakesFor(scope) != nil || instMM.workerDeliveredFakesFor(scope) != nil {
		t.Fatal("ClearWorkerScope must clear worker delivered fakes on both run and instance managers")
	}

	// Direct SetMocksWithWindow transition must reset deliveredFakes, while a
	// failed SetMocksWithWindowRetainingStartup (ErrStartupNotRetained) must NOT.
	winMM := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(winMM.Close)
	t0 := time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC)
	pii1 := piiTestMock("mock-win-pii-1", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.email",
	}, true)
	pii1.Spec.ReqTimestampMock = t0.Add(time.Second)
	pii1.Spec.ResTimestampMock = t0.Add(2 * time.Second)
	plain2 := piiTestMock("mock-win-plain-2", nil, true)
	plain2.Spec.ReqTimestampMock = t0.Add(2*time.Minute + time.Second)
	plain2.Spec.ResTimestampMock = t0.Add(2*time.Minute + 2*time.Second)

	winMM.SetMocksWithWindow([]*models.Mock{pii1}, nil, t0, t0.Add(time.Minute))
	winMM.SetExactMatching(true)
	if !winMM.DeleteFilteredMock(*pii1) {
		t.Fatal("expected DeleteFilteredMock(pii1) to succeed")
	}
	if !integrations.ExactMatching(winMM) || integrations.DeliveredPIIMaskedFakes(winMM) == nil {
		t.Fatal("expected pii1 to populate DeliveredPIIMaskedFakes while keeping ExactMatching=true")
	}
	// Calling retainStartup=true with a window start earlier than startupBandCutoff
	// returns ErrStartupNotRetained and must leave deliveredFakes intact!
	if err := winMM.SetMocksWithWindowRetainingStartup([]*models.Mock{plain2}, nil, t0.Add(-time.Hour), t0.Add(-30*time.Minute), true); err == nil {
		t.Fatal("expected ErrStartupNotRetained when window start precedes startupBandCutoff")
	}
	if integrations.DeliveredPIIMaskedFakes(winMM) == nil {
		t.Fatal("failed SetMocksWithWindowRetainingStartup must NOT clear deliveredFakes")
	}
	// Successful SetMocksWithWindow for test 2 must clear deliveredFakes.
	winMM.SetMocksWithWindow([]*models.Mock{plain2}, nil, t0.Add(2*time.Minute), t0.Add(3*time.Minute))
	if !integrations.ExactMatching(winMM) || integrations.DeliveredPIIMaskedFakes(winMM) != nil {
		t.Fatal("SetMocksWithWindow for next test must clear deliveredFakes")
	}
}

// TestPIIMaskedUnfilteredWindowSlideAndAdmitTracksPIINames verifies that when
// an UnfilteredWindow is attached (buildTierIndexed / slideForTest /
// noteWindowAdmitted), resident and mid-test admitted PII-masked unfiltered
// mocks relax ExactMatching even when consumed as metadata-stripped copies,
// and evicted PII mocks are dropped from piiMaskedUnfiltered on the next slide.
func TestPIIMaskedUnfilteredWindowSlideAndAdmitTracksPIINames(t *testing.T) {
	registerTestWindowExtractor(t)
	base := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)

	mocks := make([]*models.Mock, 600)
	for i := 0; i < 600; i++ {
		meta := map[string]string{"wkey": fmt.Sprintf("k-%d", i)}
		if i == 5 || i == 520 {
			meta[models.PIIMetadataKey] = "v1:abc123"
			meta[models.PIIFieldsMetadataKey] = "body.email"
		}
		mocks[i] = makeTestWindowMock(fmt.Sprintf("u-pii-%04d", i), testWindowKind, base.Add(time.Duration(i)*time.Second), meta)
	}
	disk := newTestWindowDisk(t, mocks)
	win, err := NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))

	// Slide to t=520s: u-pii-0520 is resident, u-pii-0005 is off-heap.
	testStart := base.Add(520 * time.Second)
	testEnd := base.Add(522 * time.Second)
	mm.SetFilteredMocksWithMappingWindow(nil, nil, testStart, testEnd)
	mm.SetExactMatching(true)

	// 1. Resident u-pii-0520 must be tracked in piiMaskedUnfiltered by buildTierIndexed/slide!
	strippedLate := models.Mock{Name: "u-pii-0520", Kind: testWindowKind}
	if !mm.isPIIMaskedName(&strippedLate) {
		t.Fatal("resident windowed PII mock u-pii-0520 must be present in piiMaskedUnfiltered")
	}

	// 2. Mid-test admission of off-heap u-pii-0005 via AdmitServedMock -> noteWindowAdmitted
	//    must register u-pii-0005 in piiMaskedUnfiltered immediately.
	strippedEarly := models.Mock{Name: "u-pii-0005", Kind: testWindowKind}
	if mm.isPIIMaskedName(&strippedEarly) {
		t.Fatal("precondition: off-heap u-pii-0005 should not yet be in resident piiMaskedUnfiltered")
	}
	admitEarly := mocks[5].ShallowCopy()
	admitEarly.TestModeInfo.ID = 5
	if err := win.AdmitServedMock(mm, admitEarly); err != nil {
		t.Fatalf("win.AdmitServedMock(u-pii-0005): %v", err)
	}
	if !mm.isPIIMaskedName(&strippedEarly) {
		t.Fatal("AdmitServedMock must register admitted PII mock in piiMaskedUnfiltered")
	}

	// 3. Consuming metadata-stripped u-pii-0520 via MarkMockAsUsed populates DeliveredPIIMaskedFakes while keeping ExactMatching=true.
	if !mm.MarkMockAsUsed(models.Mock{
		Name:         "u-pii-0520",
		Kind:         testWindowKind,
		TestModeInfo: mocks[520].TestModeInfo,
	}) {
		t.Fatal("expected MarkMockAsUsed(u-pii-0520) to succeed")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) == nil {
		t.Fatal("metadata-stripped windowed PII mock must populate DeliveredPIIMaskedFakes while keeping ExactMatching=true")
	}

	// 4. Sliding away to a window with no resident PII mocks clears piiMaskedUnfiltered
	//    to nil, so subsequent plain slides take the O(1) nil fast-path.
	mm.SetFilteredMocksWithMappingWindow(nil, nil, base.Add(300*time.Second), base.Add(302*time.Second))
	if mm.isPIIMaskedName(&strippedLate) || mm.isPIIMaskedName(&strippedEarly) {
		t.Fatal("evicted windowed PII mocks must be dropped from piiMaskedUnfiltered on slide")
	}
	if mm.exact.piiMaskedUnfiltered.Load() != nil {
		t.Fatal("expected piiMaskedUnfiltered == nil when no resident unfiltered PII mocks remain")
	}
}

// TestPIIMaskedWorkerRelaxedRingBoundedAcrossScopeChurn verifies that repeated
// SetWorkerScope + PII relaxation + ClearWorkerScope cycles advance
// workerPIIRelaxedHead past tombstones and keep workerPIIRelaxedRing strictly
// bounded rather than growing linearly with total tests in the session.
func TestPIIMaskedWorkerRelaxedRingBoundedAcrossScopeChurn(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)

	samplePII := piiTestMock("ring-pii", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.email",
	}, true)
	const totalScopes = maxWorkerPIIRelaxedEntries + 512
	for i := 0; i < totalScopes; i++ {
		scope := fmt.Sprintf("w101:%d", i+1)
		mm.recordWorkerDeliveredFakes(scope, samplePII)
		if mm.workerDeliveredFakesFor(scope) == nil {
			t.Fatalf("iter %d: expected scope %s to hold delivered fakes", i, scope)
		}
		mm.clearWorkerPIIRelaxed(scope)
	}
	mm.exact.workerPIIRelaxedMu.RLock()
	ringLen := len(mm.exact.workerPIIRelaxedRing)
	mapLen := len(mm.exact.workerPIIRelaxed)
	mm.exact.workerPIIRelaxedMu.RUnlock()
	if mapLen != 0 {
		t.Fatalf("expected workerPIIRelaxed map empty after clears, got %d", mapLen)
	}
	if ringLen > 2 {
		t.Fatalf("expected workerPIIRelaxedRing compacted past tombstones (<=2), got %d", ringLen)
	}

	// Two-worker pinned-head case: Worker 1 stays populated at ring[0] while
	// Worker 2 churns >2*maxWorkerPIIRelaxedEntries scopes. Dead tombstones
	// must be swept in-place so workerPIIRelaxedRing stays <= 2*maxWorkerPIIRelaxedEntries
	// and Worker 1 remains intact throughout.
	mm.recordWorkerDeliveredFakes("w101:pinned", samplePII)
	const churn = maxWorkerPIIRelaxedEntries*2 + 512
	for i := 0; i < churn; i++ {
		s := fmt.Sprintf("w202:%d", i+1)
		mm.recordWorkerDeliveredFakes(s, samplePII)
		mm.clearWorkerPIIRelaxed(s)
	}
	if mm.workerDeliveredFakesFor("w101:pinned") == nil {
		t.Fatal("pinned live worker 1 scope must remain intact during worker 2 tombstone sweep")
	}
	mm.exact.workerPIIRelaxedMu.RLock()
	pinnedRingLen := len(mm.exact.workerPIIRelaxedRing)
	pinnedMapLen := len(mm.exact.workerPIIRelaxed)
	mm.exact.workerPIIRelaxedMu.RUnlock()
	if pinnedMapLen != 1 {
		t.Fatalf("expected only pinned worker 1 in map, got %d", pinnedMapLen)
	}
	if pinnedRingLen > maxWorkerPIIRelaxedEntries*2 {
		t.Fatalf("expected workerPIIRelaxedRing bounded <= %d with pinned head, got %d", maxWorkerPIIRelaxedEntries*2, pinnedRingLen)
	}
}

// TestPIIMaskedClosedWindowGapDoesNotRelaxOrFlag verifies that in unscoped
// windowed mode (exactView == nil, SetExactMatching(true), scopedSuite == false),
// once CloseActiveTestWindow closes a test window (fired == true, active == false),
// a between-tests gap serve of a PII-masked session or read-through mock does
// NOT relax ExactMatching and leaves PIIMaskedRelaxed == false.
func TestPIIMaskedClosedWindowGapDoesNotRelaxOrFlag(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	t0 := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	plain1 := piiTestMock("mock-closed-plain-1", nil, true)
	plain1.Spec.ReqTimestampMock = t0.Add(time.Second)
	plain1.Spec.ResTimestampMock = t0.Add(2 * time.Second)
	unfPII := piiTestMock("mock-closed-gap-pii", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.email",
	}, false)
	rtPII := &models.Mock{
		Version: models.Version("api.keploy.io/v1beta2"),
		Name:    "mock-closed-gap-rt-pii",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                      "HTTP_CLIENT",
				models.MetadataLifetimeKey:  models.MetadataLifetimePerTest,
				models.PIIMetadataKey:       "v1:abc123",
				models.PIIFieldsMetadataKey: "body.phone",
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://gap.internal/v1/profile",
				Header: map[string]string{"Host": "gap.internal"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"phone":"masked"}`,
			},
		},
		TestModeInfo: models.TestModeInfo{
			ID:              1,
			IsFiltered:      false,
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
	if !models.MarkReadThrough(rtPII) {
		t.Fatal("MarkReadThrough failed for rtPII")
	}

	mm.SetMocksWithWindow([]*models.Mock{plain1, rtPII}, []*models.Mock{unfPII}, t0, t0.Add(time.Minute))
	mm.SetExactMatching(true)
	mm.CloseActiveTestWindow()

	if !mm.MarkMockAsUsed(*unfPII) {
		t.Fatal("expected gap MarkMockAsUsed(unfPII) to succeed")
	}
	if !integrations.ExactMatching(mm) {
		t.Fatal("between-tests gap MarkMockAsUsed after CloseActiveTestWindow must NOT relax ExactMatching")
	}
	liveRT := &models.Mock{
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://gap.internal/v1/profile",
				Header: map[string]string{"Host": "gap.internal"},
			},
		},
	}
	if got, ok := mm.MatchReadThrough(liveRT); !ok || got == nil {
		t.Fatal("expected gap MatchReadThrough(rtPII) to succeed")
	}
	if !integrations.ExactMatching(mm) {
		t.Fatal("between-tests gap MatchReadThrough after CloseActiveTestWindow must NOT relax ExactMatching")
	}
	for _, st := range mm.GetConsumedMocks() {
		if st.PIIMaskedRelaxed {
			t.Fatalf("closed-window gap serve must NOT stamp PIIMaskedRelaxed=true: %+v", st)
		}
	}
}

// TestPIIMaskedScopedMockDbLiveWorkerZeroAllocations verifies that live
// starts.Default workers pay zero heap allocations on ExactMatching,
// ExactMatchingSuppressed, and IsOutsideTest on non-PII sets, and that
// IsOutsideTest stays zero-allocation inside a test even when another worker
// has active PII relaxation.
func TestPIIMaskedScopedMockDbLiveWorkerZeroAllocations(t *testing.T) {
	starts.Default.Reset()
	t.Cleanup(starts.Default.Reset)

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	plain := piiTestMock("mock-zero-alloc-plain", nil, false)
	mm.SetUnFilteredMocks([]*models.Mock{plain})
	mm.SetExactMatching(true)
	mm.SetScopedSuite(true)

	now := time.Now()
	starts.Default.SetTable("/app", map[string]models.SetTable{"set-za": {Runner: []string{"boot-0"}}})
	starts.Default.Begin(9201, "suite-za", "/app", true, now)

	worker := &scopedMockDb{MockMemDb: mm, pid: 9201, live: true}

	if !integrations.ExactMatching(worker) || !worker.IsOutsideTest() {
		t.Fatal("expected live worker outside test strict and outside test")
	}
	if allocs := testing.AllocsPerRun(50, func() { _ = worker.IsOutsideTest() }); allocs != 0 {
		t.Fatalf("outside worker.IsOutsideTest() allocated %.1f allocs/op; want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(50, func() { _ = integrations.ExactMatching(worker) }); allocs != 0 {
		t.Fatalf("ExactMatching(outside worker) on non-PII set allocated %.1f allocs/op; want 0", allocs)
	}

	starts.Default.Begin(9201, "test-za", "/app", false, now.Add(time.Millisecond))
	if !integrations.ExactMatching(worker) || worker.IsOutsideTest() {
		t.Fatal("expected live worker inside test strict and not outside test")
	}
	if allocs := testing.AllocsPerRun(50, func() { _ = worker.IsOutsideTest() }); allocs != 0 {
		t.Fatalf("inside worker.IsOutsideTest() allocated %.1f allocs/op; want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(50, func() { _ = integrations.ExactMatching(worker) }); allocs != 0 {
		t.Fatalf("ExactMatching(inside worker) on non-PII set allocated %.1f allocs/op; want 0", allocs)
	}

	// Even when another worker has active delivered fakes, IsOutsideTest must
	// still allocate 0 inside and outside a test.
	samplePII := piiTestMock("za-pii", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.email",
	}, true)
	mm.recordWorkerDeliveredFakes("t99999", samplePII)
	if allocs := testing.AllocsPerRun(50, func() { _ = worker.IsOutsideTest() }); allocs != 0 {
		t.Fatalf("inside worker.IsOutsideTest() with active worker relaxation allocated %.1f allocs/op; want 0", allocs)
	}
	starts.Default.End(9201, "test-za", false, now.Add(2*time.Millisecond))
	if allocs := testing.AllocsPerRun(50, func() { _ = worker.IsOutsideTest() }); allocs != 0 {
		t.Fatalf("outside worker.IsOutsideTest() with active worker relaxation allocated %.1f allocs/op; want 0", allocs)
	}
}

// TestPIIMaskedCarryOverTierMetadataStrippedRelaxes verifies that a
// metadata-stripped mock served from the carry-over tier (m.exact.piiMaskedCarry)
// relaxes ExactMatching and stamps PIIMaskedRelaxed=true.
func TestPIIMaskedCarryOverTierMetadataStrippedRelaxes(t *testing.T) {
	unregister := models.RegisterCarryOver(models.HTTP, func(m *models.Mock) bool {
		return m != nil && m.Name == "mock-carry-pii"
	})
	t.Cleanup(unregister)

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	carryPII := piiTestMock("mock-carry-pii", map[string]string{
		models.PIIMetadataKey:       "v1:abc123",
		models.PIIFieldsMetadataKey: "body.ssn",
	}, true)
	otherPlain := piiTestMock("mock-other-plain", nil, true)

	// Stage carryPII in the filtered tier, then move to the next test window so
	// unconsumed carryPII is filed into the carry-over tier via fileCarryOver.
	t0 := carryPII.Spec.ReqTimestampMock
	mm.SeedRecordedWindows([]models.TestWindow{
		{Start: t0, End: t0.Add(time.Minute)},
		{Start: t0.Add(2 * time.Minute), End: t0.Add(3 * time.Minute)},
	})
	mm.SetMocksWithWindow([]*models.Mock{carryPII}, nil, t0, t0.Add(time.Minute))
	mm.SetMocksWithWindow([]*models.Mock{otherPlain}, nil, t0.Add(2*time.Minute), t0.Add(3*time.Minute))
	mm.SetExactMatching(true)

	if mm.exact.piiMaskedCarry.Load() == nil {
		t.Fatal("expected carryPII to be recorded in piiMaskedCarry after filing into carry-over tier")
	}

	strippedCarry := models.Mock{
		Name:         carryPII.Name,
		Kind:         models.HTTP,
		Spec:         models.MockSpec{ReqTimestampMock: carryPII.Spec.ReqTimestampMock, ResTimestampMock: carryPII.Spec.ResTimestampMock},
		TestModeInfo: carryPII.TestModeInfo,
	}
	if !mm.DeleteFilteredMock(strippedCarry) {
		t.Fatal("expected metadata-stripped carry-over mock consume via DeleteFilteredMock to succeed")
	}
	if !integrations.ExactMatching(mm) || integrations.DeliveredPIIMaskedFakes(mm) == nil {
		t.Fatal("metadata-stripped carry-over PII mock must populate DeliveredPIIMaskedFakes via piiMaskedCarry while keeping ExactMatching=true")
	}
	var flagged bool
	for _, st := range mm.GetConsumedMocks() {
		if st.Name == carryPII.Name && st.PIIMaskedRelaxed {
			flagged = true
		}
	}
	if !flagged {
		t.Fatal("metadata-stripped carry-over PII mock consume must stamp PIIMaskedRelaxed=true")
	}
}

// TestPIIMaskedRelaxedTestsAttributionRealMockManager verifies per-test
// MockState.PIIMaskedRelaxedTests attribution across real MockManager doors in
// both KEPLOY_PROVEN="" and KEPLOY_PROVEN=1 modes:
//   - updateUnFilteredTier no-op outside fast path for late-settling heldScope
//   - unionTestNames dedup/empty filtering and sticky union within one drain
//   - consumedPersistent clearing PIIMaskedRelaxedTests across drains
//   - MatchReadThrough + heldScope.MatchReadThrough + carried-ahead ServeExactTest
func TestPIIMaskedRelaxedTestsAttributionRealMockManager(t *testing.T) {
	for _, provenVal := range []string{"", "1"} {
		modeName := "KEPLOY_PROVEN=0"
		if provenVal == "1" {
			modeName = "KEPLOY_PROVEN=1"
		}
		t.Run(modeName, func(t *testing.T) {
			t.Setenv(provenswitch.Env, provenVal)

			t.Run("unionTestNames_dedup_and_empty_filtering", func(t *testing.T) {
				if got := unionTestNames(nil, []string{"", "test-1", "test-1", "", "test-2"}); !slices.Equal(got, []string{"test-1", "test-2"}) {
					t.Fatalf("unionTestNames(nil, ...) = %v; want [test-1 test-2]", got)
				}
				if got := unionTestNames(nil, []string{"", ""}); got != nil {
					t.Fatalf("unionTestNames(nil, empty) = %v; want nil", got)
				}
				if got := unionTestNames([]string{"test-1"}, []string{"", "test-1", "test-2"}); !slices.Equal(got, []string{"test-1", "test-2"}) {
					t.Fatalf("unionTestNames([test-1], ...) = %v; want [test-1 test-2]", got)
				}
			})

			t.Run("updateUnFilteredTier_noop_outside_fast_path_preserves_late_heldScope_test", func(t *testing.T) {
				mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mm.Close)
				poolPII := piiTestMock("mock-pool-noop", map[string]string{
					models.PIIMetadataKey:       "v1:deadbeef",
					models.PIIFieldsMetadataKey: "body.email",
				}, false)
				mm.SetUnFilteredMocks([]*models.Mock{poolPII})
				mm.ServeExactPool("set-1", []string{poolPII.Name})
				mm.ServeExactWorkerReusableRules([]string{poolPII.Name}, nil, []string{poolPII.Name})
				mm.ServeExactTest("test-1", nil)
				held, _ := mm.HoldToRound(mm.MarkCallRound())
				// Read under test-1 so held captures test-1's view.
				unfiltered, err := held.GetSessionScopedMocks()
				if err != nil || len(unfiltered) != 1 {
					t.Fatalf("GetSessionScopedMocks len=%d err=%v; want 1", len(unfiltered), err)
				}
				// Switch to between-tests pool view before late-settling UpdateUnFilteredMock(old, old).
				mm.ServeExactPool("set-1", []string{poolPII.Name})
				sameCopy := *unfiltered[0]
				if !held.UpdateUnFilteredMock(unfiltered[0], &sameCopy) {
					t.Fatal("expected late-settling no-op UpdateUnFilteredMock to succeed")
				}
				var got *models.MockState
				for _, st := range mm.GetConsumedMocks() {
					if st.Name == poolPII.Name {
						stCopy := st
						got = &stCopy
						break
					}
				}
				if got == nil || !got.PIIMaskedRelaxed || !slices.Equal(got.PIIMaskedRelaxedTests, []string{"test-1"}) {
					t.Fatalf("no-op outside fast path state = %+v; want PIIMaskedRelaxed=true PIIMaskedRelaxedTests=[test-1]", got)
				}
			})

			t.Run("sticky_union_within_drain_and_consumedPersistent_clear_across_drains", func(t *testing.T) {
				mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mm.Close)
				poolPII := piiTestMock("mock-pool-shared", map[string]string{
					models.PIIMetadataKey:       "v1:deadbeef",
					models.PIIFieldsMetadataKey: "body.email",
				}, false)
				poolPII.TestModeInfo.Lifetime = models.LifetimeSession
				poolPII.TestModeInfo.LifetimeDerived = true
				plainSameName := piiTestMock("mock-pool-shared", nil, false)
				plainSameName.TestModeInfo.Lifetime = models.LifetimeSession
				plainSameName.TestModeInfo.LifetimeDerived = true
				mm.SetUnFilteredMocks([]*models.Mock{poolPII})
				mm.ServeExactPool("set-1", []string{poolPII.Name})
				mm.ServeExactWorkerReusableRules([]string{poolPII.Name}, nil, []string{poolPII.Name})

				// Drain 1: test-1 and test-2 both consume the PII pool mock via UpdateUnFilteredMock before drain.
				mm.ServeExactTest("test-1", nil)
				u1, err := mm.GetSessionScopedMocks()
				if err != nil || len(u1) != 1 {
					t.Fatalf("test-1 GetSessionScopedMocks failed (len=%d err=%v)", len(u1), err)
				}
				u1Next := *u1[0]
				u1Next.TestModeInfo.SortOrder++
				if !mm.UpdateUnFilteredMock(u1[0], &u1Next) {
					t.Fatal("test-1 UpdateUnFilteredMock failed")
				}
				mm.ServeExactTest("test-2", nil)
				u2, err := mm.GetSessionScopedMocks()
				if err != nil || len(u2) != 1 {
					t.Fatalf("test-2 GetSessionScopedMocks failed (len=%d err=%v)", len(u2), err)
				}
				u2Next := *u2[0]
				u2Next.TestModeInfo.SortOrder++
				if !mm.UpdateUnFilteredMock(u2[0], &u2Next) {
					t.Fatal("test-2 UpdateUnFilteredMock failed")
				}
				drained1 := mm.GetConsumedMocks()
				var st1 *models.MockState
				for i := range drained1 {
					if drained1[i].Name == poolPII.Name {
						st1 = &drained1[i]
					}
				}
				if st1 == nil || !st1.PIIMaskedRelaxed || !slices.Equal(st1.PIIMaskedRelaxedTests, []string{"test-1", "test-2"}) {
					t.Fatalf("drain 1 state = %+v; want PIIMaskedRelaxed=true PIIMaskedRelaxedTests=[test-1 test-2]", st1)
				}
				if pers, ok := mm.GetPersistentConsumed()[poolPII.Name]; !ok || pers.PIIMaskedRelaxed || len(pers.PIIMaskedRelaxedTests) != 0 {
					t.Fatalf("consumedPersistent state = %+v (ok=%v); want PIIMaskedRelaxed=false PIIMaskedRelaxedTests=nil", pers, ok)
				}

				// Drain 2: test-3 consumes an unmasked mock sharing the same name after
				// drain 1 -> consumedPersistent must NOT leak test-1/test-2 into drain 2.
				mm.SetUnFilteredMocks([]*models.Mock{plainSameName})
				mm.ServeExactPool("set-1", []string{plainSameName.Name})
				mm.ServeExactWorkerReusableRules([]string{plainSameName.Name}, nil, []string{plainSameName.Name})
				mm.ServeExactTest("test-3", nil)
				if !mm.MarkMockAsUsed(*plainSameName) {
					t.Fatal("test-3 MarkMockAsUsed failed")
				}
				drained2 := mm.GetConsumedMocks()
				var st2 *models.MockState
				for i := range drained2 {
					if drained2[i].Name == plainSameName.Name {
						st2 = &drained2[i]
					}
				}
				if st2 == nil || st2.PIIMaskedRelaxed || len(st2.PIIMaskedRelaxedTests) != 0 {
					t.Fatalf("drain 2 state = %+v; want PIIMaskedRelaxed=false PIIMaskedRelaxedTests=nil", st2)
				}
			})

			t.Run("MatchReadThrough_and_carried_ahead_stamp_test_name", func(t *testing.T) {
				mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mm.Close)
				rtPII := piiTestMock("mock-rt-pii", map[string]string{
					models.PIIMetadataKey:       "v1:deadbeef",
					models.PIIFieldsMetadataKey: "body.ssn",
				}, true)
				if !models.MarkReadThrough(rtPII) {
					t.Fatal("MarkReadThrough failed for rtPII")
				}
				aheadPII := piiTestMock("mock-ahead-pii", map[string]string{
					models.PIIMetadataKey:       "v1:deadbeef",
					models.PIIFieldsMetadataKey: "body.ssn",
				}, true)
				t0 := rtPII.Spec.ReqTimestampMock
				mm.SetMocksWithWindow([]*models.Mock{rtPII, aheadPII}, nil, t0.Add(-time.Minute), t0.Add(time.Minute))
				mm.ServeExactPool("set-1", nil)

				// MatchReadThrough under test-1 via heldScope (late-settling read-through).
				mm.ServeExactTest("test-1", nil)
				heldRT, _ := mm.HoldToRound(mm.MarkCallRound())
				matched, ok := integrations.MatchReadThrough(heldRT, rtPII)
				if !ok || matched == nil {
					t.Fatalf("heldScope.MatchReadThrough ok=%v matched=%v; want match", ok, matched)
				}

				// Carried-ahead serve during between-tests pool view for test-2.
				mm.ServeExactPool("set-1", nil, aheadPII)
				if !mm.DeleteFilteredMock(*aheadPII) {
					t.Fatal("carried-ahead DeleteFilteredMock failed")
				}
				mm.ServeExactTest("test-2", []*models.Mock{aheadPII})

				byName := map[string]models.MockState{}
				for _, st := range mm.GetConsumedMocks() {
					byName[st.Name] = st
				}
				if st := byName[rtPII.Name]; !st.PIIMaskedRelaxed || !slices.Equal(st.PIIMaskedRelaxedTests, []string{"test-1"}) {
					t.Fatalf("MatchReadThrough state = %+v; want PIIMaskedRelaxedTests=[test-1]", st)
				}
				if st := byName[aheadPII.Name]; !st.PIIMaskedRelaxed || !slices.Equal(st.PIIMaskedRelaxedTests, []string{"test-2"}) {
					t.Fatalf("carried-ahead state = %+v; want PIIMaskedRelaxedTests=[test-2]", st)
				}
			})
		})
	}
}
