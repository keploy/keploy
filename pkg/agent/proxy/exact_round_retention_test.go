package proxy

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"
	"weak"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func forceGCForWeakCheck() {
	for i := 0; i < 6; i++ {
		runtime.GC()
	}
}

func makeLargeExactHTTPMock(name string, payloadBytes int, at time.Time) *models.Mock {
	body := strings.Repeat("x", payloadBytes)
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"name": "HTTP", "type": "data"},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://dep.local/fan?id=" + name,
				Header: map[string]string{"Host": "dep.local", "X-Mock": name},
				Body:   body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "text/plain"},
				Body:       body,
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
	}
	m.DeriveLifetime()
	return m
}

// TestRoundLogTakes_DoesNotPinServedHTTPMocks verifies that roundLog.takes
// stores payload-free lightweight stubs for consumed HTTP mocks so ended
// tests' *models.Mock objects (and weak-pointer caches keyed on them) are
// collectable across a staging epoch, while preserving take-log semantics
// (AnsweredInRound, reopenLocked TakeRestored), keeping original pointers
// untouched for all non-HTTP kinds, and keeping full HTTP mocks for
// TakeVoided entries (which RoundSnapshot.Voided returns to HTTP learning).
func TestRoundLogTakes_DoesNotPinServedHTTPMocks(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now().Add(time.Hour))

	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	const perTest = 64
	const payloadBytes = 32 * 1024

	var weakOwned []weak.Pointer[models.Mock]
	var servedNames []string

	// Serve 3 tests of HTTP mocks, each carrying a 32 KiB request+response body.
	for tc := 0; tc < 3; tc++ {
		testName := fmt.Sprintf("http-test-%d", tc)
		owned := make([]*models.Mock, 0, perTest)
		for i := 0; i < perTest; i++ {
			name := fmt.Sprintf("http-%d-%03d", tc, i)
			owned = append(owned, makeLargeExactHTTPMock(name, payloadBytes, base.Add(time.Duration(tc*1000+i)*time.Millisecond)))
		}
		mm.ServeExactTest(testName, owned)
		_, viewOwned, ok := mm.OwnedRecordings()
		if !ok || len(viewOwned) != perTest {
			t.Fatalf("%s: OwnedRecordings() = (%d, %v), want (%d, true)", testName, len(viewOwned), ok, perTest)
		}
		for _, mk := range viewOwned {
			if tc < 2 {
				weakOwned = append(weakOwned, weak.Make(mk))
			}
			servedNames = append(servedNames, mk.Name)
			if !mm.DeleteFilteredMock(*mk) {
				t.Fatalf("%s: DeleteFilteredMock(%s) = false, want true", testName, mk.Name)
			}
		}
	}

	// Open tests with non-HTTP kinds (Mongo, PostgresV3, MySQL, GENERIC) and
	// verify every non-HTTP kind retains its exact original *models.Mock
	// pointer in roundLog.takes.
	nonHTTP := []*models.Mock{
		{
			Version: models.GetVersion(),
			Name:    "mongo-keep-1",
			Kind:    models.Mongo,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"operation": "find", "type": "data"},
				MongoRequests:    []models.MongoRequest{{Header: &models.MongoHeader{Opcode: 2013}}},
				ReqTimestampMock: base.Add(10 * time.Second),
				ResTimestampMock: base.Add(10*time.Second + time.Millisecond),
			},
		},
		{
			Version: models.GetVersion(),
			Name:    "pg-keep-1",
			Kind:    models.PostgresV3,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "data"},
				ReqTimestampMock: base.Add(11 * time.Second),
				ResTimestampMock: base.Add(11*time.Second + time.Millisecond),
			},
		},
		{
			Version: models.GetVersion(),
			Name:    "mysql-keep-1",
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "data"},
				ReqTimestampMock: base.Add(12 * time.Second),
				ResTimestampMock: base.Add(12*time.Second + time.Millisecond),
			},
		},
		{
			Version: models.GetVersion(),
			Name:    "generic-keep-1",
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: base.Add(13 * time.Second),
				ResTimestampMock: base.Add(13*time.Second + time.Millisecond),
			},
		},
	}
	for _, mk := range nonHTTP {
		mk.DeriveLifetime()
	}
	mm.ServeExactTest("non-http-test", nonHTTP)
	_, nonHTTPViewOwned, ok := mm.OwnedRecordings()
	if !ok || len(nonHTTPViewOwned) != len(nonHTTP) {
		t.Fatalf("non-http-test: OwnedRecordings() = (%d, %v), want (%d, true)", len(nonHTTPViewOwned), ok, len(nonHTTP))
	}
	nonHTTPByName := make(map[string]*models.Mock, len(nonHTTPViewOwned))
	for _, mk := range nonHTTPViewOwned {
		nonHTTPByName[mk.Name] = mk
		if !mm.DeleteFilteredMock(*mk) {
			t.Fatalf("DeleteFilteredMock(%s) = false, want true", mk.Name)
		}
	}

	// Verify TakeVoided HTTP entries keep their full payload for
	// RoundSnapshot.Voided() (read by HTTP learning).
	voidedHTTP := makeLargeExactHTTPMock("http-voided-ahead", 512, base.Add(14*time.Second))
	mm.ServeExactPool(models.PoolKeyNone, nil, voidedHTTP)
	if !mm.DeleteFilteredMock(*voidedHTTP) {
		t.Fatalf("DeleteFilteredMock(%s) = false, want true", voidedHTTP.Name)
	}
	// Open an unrelated test so the ahead HTTP answer is voided (TakeVoided).
	otherHTTP := makeLargeExactHTTPMock("http-other", 128, base.Add(15*time.Second))
	mm.ServeExactTest("other-test", []*models.Mock{otherHTTP})
	mm.ServeExactPool(models.PoolKeyNone, nil)

	snap, ok := mm.RoundSnapshot(integrations.RoundQuery{Kind: models.HTTP})
	if !ok {
		t.Fatalf("RoundSnapshot = false, want true")
	}
	for _, name := range servedNames {
		if !snap.AnsweredInRound(name) {
			t.Fatalf("AnsweredInRound(%q) = false, want true", name)
		}
	}

	seenNonHTTP := make(map[string]bool, len(nonHTTPByName))
	for _, tk := range snap.Taken {
		if tk.Mock == nil {
			continue
		}
		if want, isNonHTTP := nonHTTPByName[tk.Mock.Name]; isNonHTTP && tk.How == integrations.TakeConsumed {
			seenNonHTTP[tk.Mock.Name] = true
			if tk.Mock != want {
				t.Fatalf("non-HTTP take %q replaced pointer: got %p, want %p", tk.Mock.Name, tk.Mock, want)
			}
		}
		if tk.Mock.Kind == models.HTTP && tk.How != integrations.TakeVoided && tk.Mock.Spec.HTTPReq != nil {
			t.Fatalf("HTTP take %q (how=%v) still retains full Spec.HTTPReq payload in roundLog.takes", tk.Mock.Name, tk.How)
		}
	}
	for name := range nonHTTPByName {
		if !seenNonHTTP[name] {
			t.Fatalf("missing TakeConsumed for non-HTTP mock %q", name)
		}
	}

	voided := snap.Voided()
	foundVoided := false
	for _, m := range voided {
		if m != nil && m.Name == voidedHTTP.Name {
			foundVoided = true
			if m.Spec.HTTPReq == nil {
				t.Fatalf("TakeVoided HTTP mock %q lost Spec.HTTPReq payload", m.Name)
			}
		}
	}
	if !foundVoided {
		t.Fatalf("RoundSnapshot.Voided() missing %q", voidedHTTP.Name)
	}

	// Verify reopenLocked (retrying http-test-0) still emits TakeRestored.
	retryOwned := []*models.Mock{makeLargeExactHTTPMock("http-0-000", 64, base)}
	mm.ServeExactTest("http-test-0", retryOwned)
	snapRetry, ok := mm.RoundSnapshot(integrations.RoundQuery{Kind: models.HTTP})
	if !ok {
		t.Fatalf("RoundSnapshot after retry = false, want true")
	}
	if snapRetry.AnsweredInRound("http-0-000") {
		t.Fatalf("AnsweredInRound(http-0-000) after reopen = true, want false (restored)")
	}

	// Verify earlier ended tests' owned HTTP *models.Mock pointers were
	// released so weak-ref caches (such as http.parsedRecordings) can collect them.
	forceGCForWeakCheck()
	stillPinned := 0
	for _, wp := range weakOwned {
		if wp.Value() != nil {
			stillPinned++
		}
	}
	if stillPinned != 0 {
		t.Fatalf("%d of %d served HTTP owned *models.Mock pointers from ended tests remain pinned in memory", stillPinned, len(weakOwned))
	}
}

// TestLightweightServedStub_PreservesClassification verifies that
// lightweightServedStub preserves Name, Kind, TestModeInfo, IsProtocolPhase,
// IsAsync, classification metadata (never fabricating lifetime), and timestamps
// while dropping payloads and never sharing maps or AsyncMeta across stubs.
func TestLightweightServedStub_PreservesClassification(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name            string
		mk              *models.Mock
		wantHasLifetime bool
		wantLifetime    string
		wantType        string
	}{
		{
			name:            "http-old-without-lifetime",
			mk:              makeLargeExactHTTPMock("http-old", 1024, base),
			wantHasLifetime: false,
			wantType:        "data",
		},
		{
			name: "http-old-nil-metadata",
			mk: &models.Mock{
				Name: "http-nil-meta",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{Method: models.Method("GET"), URL: "http://dep.local/old"},
				},
			},
			wantHasLifetime: false,
		},
		{
			name: "http-session-lifetime",
			mk: &models.Mock{
				Name: "http-session",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":                     "data",
						models.MetadataLifetimeKey: models.MetadataLifetimeSession,
					},
					HTTPReq: &models.HTTPReq{Method: models.Method("GET"), URL: "http://dep.local/sess"},
				},
			},
			wantHasLifetime: true,
			wantLifetime:    models.MetadataLifetimeSession,
			wantType:        "data",
		},
		{
			name: "http-pertest-lifetime",
			mk: &models.Mock{
				Name: "http-pertest",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":                     "data",
						models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
					},
					HTTPReq: &models.HTTPReq{Method: models.Method("GET"), URL: "http://dep.local/pt"},
				},
			},
			wantHasLifetime: true,
			wantLifetime:    models.MetadataLifetimePerTest,
			wantType:        "data",
		},
		{
			name: "http-config",
			mk: &models.Mock{
				Name: "http-config",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "config"},
					HTTPReq:  &models.HTTPReq{Method: models.Method("GET"), URL: "http://dep.local/cfg"},
				},
			},
			wantHasLifetime: false,
			wantType:        "config",
		},
		{
			name: "http-async",
			mk: &models.Mock{
				Name: "http-async",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "data"},
					Async:    &models.AsyncMeta{Lane: "events", Seq: 7},
					HTTPReq:  &models.HTTPReq{Method: models.Method("POST"), URL: "http://dep.local/async"},
				},
			},
			wantHasLifetime: false,
			wantType:        "data",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.mk.DeriveLifetime()
			stub1 := lightweightServedStub(tc.mk)
			stub2 := lightweightServedStub(tc.mk)
			if stub1 == tc.mk || stub2 == tc.mk || stub1 == stub2 {
				t.Fatalf("stubs must be distinct pointers")
			}
			if stub1.Name != tc.mk.Name || stub1.Kind != tc.mk.Kind {
				t.Fatalf("identity mismatch: got (%q, %v), want (%q, %v)", stub1.Name, stub1.Kind, tc.mk.Name, tc.mk.Kind)
			}
			if stub1.IsProtocolPhase() != tc.mk.IsProtocolPhase() {
				t.Fatalf("IsProtocolPhase() = %v, want %v", stub1.IsProtocolPhase(), tc.mk.IsProtocolPhase())
			}
			if stub1.IsAsync() != tc.mk.IsAsync() {
				t.Fatalf("IsAsync() = %v, want %v", stub1.IsAsync(), tc.mk.IsAsync())
			}
			if stub1.Spec.HTTPReq != nil || stub1.Spec.HTTPResp != nil {
				t.Fatalf("stub retained HTTP payload")
			}
			gotLT, hasLT := stub1.Spec.Metadata[models.MetadataLifetimeKey]
			if hasLT != tc.wantHasLifetime || gotLT != tc.wantLifetime {
				t.Fatalf("lifetime metadata = (%q, %v), want (%q, %v)", gotLT, hasLT, tc.wantLifetime, tc.wantHasLifetime)
			}
			if gotType := stub1.Spec.Metadata["type"]; gotType != tc.wantType {
				t.Fatalf("type metadata = %q, want %q", gotType, tc.wantType)
			}
			// Verify fresh map and AsyncMeta copies (no shared state across stubs).
			if stub1.Spec.Metadata != nil {
				stub1.Spec.Metadata["probe"] = "mutated"
				if _, leaked := stub2.Spec.Metadata["probe"]; leaked {
					t.Fatalf("stub1 metadata mutation leaked into stub2")
				}
				if _, leaked := tc.mk.Spec.Metadata["probe"]; leaked {
					t.Fatalf("stub1 metadata mutation leaked into original mock")
				}
			}
			if stub1.Spec.Async != nil {
				if stub1.Spec.Async == tc.mk.Spec.Async || stub1.Spec.Async == stub2.Spec.Async {
					t.Fatalf("stub AsyncMeta pointer is shared")
				}
				if *stub1.Spec.Async != *tc.mk.Spec.Async {
					t.Fatalf("stub AsyncMeta = %+v, want %+v", *stub1.Spec.Async, *tc.mk.Spec.Async)
				}
				stub1.Spec.Async.Seq = 999
				if stub2.Spec.Async.Seq == 999 || tc.mk.Spec.Async.Seq == 999 {
					t.Fatalf("stub1 AsyncMeta mutation leaked")
				}
			}
		})
	}
}

// TestRoundLogTakes_HTTPModesAndLifecycle verifies that stubbed HTTP takes
// behave identically for session recordings, old recordings without lifetime,
// test retries (reopenLocked), and key restarts (RestartExactKey).
func TestRoundLogTakes_HTTPModesAndLifecycle(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	// 1. Session HTTP recording (explicit MetadataLifetimeSession) and old
	// HTTP recording without lifetime metadata, served in the pool and
	// restored via RestartExactKey.
	sessionHTTP := &models.Mock{
		Version: models.GetVersion(),
		Name:    "http-session-pool",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "data",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
			},
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://dep.local/sess"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
			ReqTimestampMock: base,
			ResTimestampMock: base.Add(time.Millisecond),
		},
	}
	sessionHTTP.DeriveLifetime()

	oldPoolHTTP := &models.Mock{
		Version: models.GetVersion(),
		Name:    "http-old-pool",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://dep.local/old"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "old"},
			ReqTimestampMock: base.Add(2 * time.Millisecond),
			ResTimestampMock: base.Add(3 * time.Millisecond),
		},
	}
	oldPoolHTTP.DeriveLifetime()

	mm.SetMocksWithWindow(nil, []*models.Mock{sessionHTTP, oldPoolHTTP}, models.BaseTime, time.Now().Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{sessionHTTP.Name, oldPoolHTTP.Name})

	if !mm.DeleteUnFilteredMock(*oldPoolHTTP) {
		t.Fatalf("DeleteUnFilteredMock(%s) = false, want true", oldPoolHTTP.Name)
	}
	if !mm.DeleteUnFilteredMock(*sessionHTTP) {
		t.Fatalf("DeleteUnFilteredMock(%s) = false, want true", sessionHTTP.Name)
	}

	snapSpent, ok := mm.RoundSnapshot(integrations.RoundQuery{Kind: models.HTTP})
	if !ok {
		t.Fatalf("RoundSnapshot = false, want true")
	}
	if !snapSpent.AnsweredInRound(oldPoolHTTP.Name) {
		t.Fatalf("AnsweredInRound(%q) = false after pool spend, want true", oldPoolHTTP.Name)
	}
	// Verify stubbed session/old takes keep exact stated lifetime (none fabricated).
	for _, tk := range snapSpent.Taken {
		if tk.Mock == nil {
			continue
		}
		switch tk.Mock.Name {
		case sessionHTTP.Name:
			if tk.Mock.Spec.Metadata[models.MetadataLifetimeKey] != models.MetadataLifetimeSession || !tk.Mock.IsProtocolPhase() {
				t.Fatalf("session stub lost session classification: meta=%v proto=%v", tk.Mock.Spec.Metadata, tk.Mock.IsProtocolPhase())
			}
			if tk.Mock.Spec.HTTPReq != nil {
				t.Fatalf("session stub retained HTTPReq payload")
			}
		case oldPoolHTTP.Name:
			if _, hasLT := tk.Mock.Spec.Metadata[models.MetadataLifetimeKey]; hasLT {
				t.Fatalf("old unlabelled stub fabricated lifetime metadata: %v", tk.Mock.Spec.Metadata)
			}
			if tk.Mock.IsProtocolPhase() {
				t.Fatalf("old unlabelled stub IsProtocolPhase() = true, want false")
			}
			if tk.Mock.Spec.HTTPReq != nil {
				t.Fatalf("old unlabelled stub retained HTTPReq payload")
			}
		}
	}

	// 2. RestartExactKey restores the staging spend of oldPoolHTTP via
	// restoreLocked (reading l.takes[i].Mock) so it can be answered again.
	mm.RestartExactKey(models.PoolKeyNone, []string{oldPoolHTTP.Name})
	snapRestart, ok := mm.RoundSnapshot(integrations.RoundQuery{Kind: models.HTTP})
	if !ok {
		t.Fatalf("RoundSnapshot after RestartExactKey = false, want true")
	}
	if snapRestart.AnsweredInRound(oldPoolHTTP.Name) {
		t.Fatalf("AnsweredInRound(%q) = true after RestartExactKey, want false", oldPoolHTTP.Name)
	}
	last := snapRestart.Taken[len(snapRestart.Taken)-1]
	if last.How != integrations.TakeRestored || last.Mock == nil || last.Mock.Name != oldPoolHTTP.Name {
		t.Fatalf("RestartExactKey last take = %+v, want TakeRestored for %q", last, oldPoolHTTP.Name)
	}
	if !mm.DeleteUnFilteredMock(*oldPoolHTTP) {
		t.Fatalf("DeleteUnFilteredMock(%s) after RestartExactKey = false, want true", oldPoolHTTP.Name)
	}

	// 3. Retry of a test (reopenLocked) restores its consumed HTTP mock.
	retryMock := makeLargeExactHTTPMock("http-retry-own", 256, base.Add(10*time.Millisecond))
	mm.ServeExactTest("retry-case", []*models.Mock{retryMock})
	if !mm.DeleteFilteredMock(*retryMock) {
		t.Fatalf("DeleteFilteredMock(%s) attempt 1 = false, want true", retryMock.Name)
	}
	mm.ServeExactPool(models.PoolKeyNone, []string{sessionHTTP.Name, oldPoolHTTP.Name})
	mm.ServeExactTest("retry-case", []*models.Mock{makeLargeExactHTTPMock("http-retry-own", 256, base.Add(10*time.Millisecond))})
	snapReopen, ok := mm.RoundSnapshot(integrations.RoundQuery{Kind: models.HTTP})
	if !ok {
		t.Fatalf("RoundSnapshot after reopen = false, want true")
	}
	if snapReopen.AnsweredInRound(retryMock.Name) {
		t.Fatalf("AnsweredInRound(%q) = true after reopenLocked, want false", retryMock.Name)
	}
	if !mm.DeleteFilteredMock(*retryMock) {
		t.Fatalf("DeleteFilteredMock(%s) attempt 2 = false, want true", retryMock.Name)
	}
}

// TestHTTPDynamicValBindings_DoesNotPinEndedExactViews verifies that running
// HTTP matching across multiple tests under exact serving does not pin ended
// tests' exactView or owned *models.Mock pointers via dynamicValTestBindings'
// viewStamps map (viewCursor must key by opaque ExactViewID, not by *exactView).
func TestHTTPDynamicValBindings_DoesNotPinEndedExactViews(t *testing.T) {
	p := startedDrainProxy(t, 100)
	p.learnTracker = learn.NewTracker()
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	p.learnTracker.NewSetAt(base)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	p.setMockManager(mm)
	t.Cleanup(func() { p.setMockManager(nil) })
	p.wireReplayMockManager(mm)
	mm.ServeExactPool(models.PoolKeyNone, nil)

	h := httpint.New(zap.NewNop())
	opts := models.OutgoingOptions{}

	const perTest = 30
	var weakOwned []weak.Pointer[models.Mock]

	for tc := 0; tc < 4; tc++ {
		p.learnTracker.BeginAt(base.Add(time.Duration(tc+1) * time.Second))
		owned := make([]*models.Mock, 0, perTest)
		for i := 0; i < perTest; i++ {
			name := fmt.Sprintf("dv-%d-%03d", tc, i)
			path := fmt.Sprintf("/echo?t=%d&i=%d", tc, i)
			mk := r3Mock(name, base.Add(time.Duration(tc*1000+i)*time.Millisecond), "GET", path, "", "ok")
			mk.DeriveLifetime()
			owned = append(owned, mk)
		}
		testName := fmt.Sprintf("dv-test-%d", tc)
		mm.ServeExactTestPreSend(testName, owned, nil, false, nil, nil)
		mm.ReleaseExactTest(testName, base)
		_, viewOwned, ok := mm.OwnedRecordings()
		if !ok || len(viewOwned) != perTest {
			t.Fatalf("%s: OwnedRecordings = (%d, %v), want (%d, true)", testName, len(viewOwned), ok, perTest)
		}
		for _, mk := range viewOwned {
			if tc < 3 {
				weakOwned = append(weakOwned, weak.Make(mk))
			}
		}
		for i := 0; i < perTest; i++ {
			path := fmt.Sprintf("/echo?t=%d&i=%d", tc, i)
			if code, _ := r3SendVia(t, context.Background(), h, p, mm, opts, httpGet(path)); code != http.StatusOK {
				t.Fatalf("tc=%d i=%d code=%d, want 200", tc, i, code)
			}
		}
		p.learnTracker.End()
		mm.ServeExactPool(models.PoolKeyNone, nil)
	}
	mm.ServeExactTest("idle-end", nil)
	mm.ServeExactPool(models.PoolKeyNone, nil)

	forceGCForWeakCheck()
	pinned := 0
	for _, wp := range weakOwned {
		if wp.Value() != nil {
			pinned++
		}
	}
	if pinned != 0 {
		t.Fatalf("%d of %d ended-test HTTP owned *models.Mock pointers remain pinned after HTTP matching", pinned, len(weakOwned))
	}
	runtime.KeepAlive(h)
}

// TestObservedHTTPServe_DoesNotPinPayloadWhenNotLearning verifies that during
// non-learning replay (SetPairing(false)) or after SetLearnEnded(true), HTTP
// serves recorded in learn.Tracker and exactView.heard do not pin HTTPReq or
// HTTPResp payloads while preserving MockID serve ordering and ServedInOpenTest
// names, and that active learning (SetPairing(true), SetLearnEnded(false)) and
// non-HTTP mocks retain full payloads.
func TestObservedHTTPServe_DoesNotPinPayloadWhenNotLearning(t *testing.T) {
	base := time.Date(2026, 12, 26, 13, 0, 0, 0, time.UTC)

	runCase := func(t *testing.T, pairing, learnEnded, wantPinned bool) {
		t.Helper()
		tr := learn.NewTracker()
		tr.NewSetAt(base)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
		mm.SetServedObserver(tr.ServedMock)
		mm.SetServedInObserver(tr.ServedMockIn)
		mm.SetOpenTestEpoch(tr.OpenEpoch)
		mm.SetTrackerSetAt(tr.SetAt)
		tr.SetServeOwnerOf(mm.ServeOwnerOf)
		mm.SetPairing(pairing)
		mm.SetLearnEnded(learnEnded)
		mm.ServeExactPool(models.PoolKeyNone, nil)

		const n = 40
		var weakReqs []weak.Pointer[models.HTTPReq]
		var weakResps []weak.Pointer[models.HTTPResp]
		var wantStubs []*models.Mock

		tr.BeginAt(base.Add(time.Second))
		owned := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			name := fmt.Sprintf("obs-http-%03d", i)
			reqBody := fmt.Sprintf("req-%03d-", i) + strings.Repeat("a", 8<<10)
			respBody := fmt.Sprintf("resp-%03d-", i) + strings.Repeat("b", 8<<10)
			mk := r3Mock(name, base.Add(time.Duration(i+1)*time.Millisecond), "POST", fmt.Sprintf("/item/%d", i), reqBody, respBody)
			mk.DeriveLifetime()
			weakReqs = append(weakReqs, weak.Make(mk.Spec.HTTPReq))
			weakResps = append(weakResps, weak.Make(mk.Spec.HTTPResp))
			wantStubs = append(wantStubs, &models.Mock{
				Name: mk.Name,
				Kind: mk.Kind,
				Spec: models.MockSpec{
					ReqTimestampMock: mk.Spec.ReqTimestampMock,
					ResTimestampMock: mk.Spec.ResTimestampMock,
				},
			})
			owned = append(owned, mk)
		}
		mm.ServeExactTest("obs-test", owned)
		for i := 0; i < n; i++ {
			del := *owned[i]
			if !mm.DeleteFilteredMock(del) {
				t.Fatalf("DeleteFilteredMock(%s) = false", owned[i].Name)
			}
			owned[i] = nil
		}
		_, heard := mm.ServedInOpenTest()
		if len(heard) != n {
			t.Fatalf("ServedInOpenTest len = %d, want %d", len(heard), n)
		}
		for i, hmk := range heard {
			wantName := fmt.Sprintf("obs-http-%03d", i)
			if hmk.Name != wantName || hmk.Kind != models.HTTP {
				t.Fatalf("heard[%d] = (%q, %q), want (%q, HTTP)", i, hmk.Name, hmk.Kind, wantName)
			}
		}
		tr.End()
		mm.ServeExactPool(models.PoolKeyNone, nil)

		placed := tr.Placed()
		for i, idStub := range wantStubs {
			first, last := placed.Order.Of(idStub)
			if first != i+1 || last != i+1 {
				t.Fatalf("Order.Of(%q) = (%d, %d), want (%d, %d)", idStub.Name, first, last, i+1, i+1)
			}
		}
		if len(placed.Set) != n {
			t.Fatalf("placed.Set len = %d, want %d", len(placed.Set), n)
		}
		if wantPinned {
			for i, sm := range placed.Set {
				if sm.Spec.HTTPReq == nil || sm.Spec.HTTPResp == nil {
					t.Fatalf("learning mode: placed.Set[%d] dropped HTTP payload", i)
				}
			}
			return
		}
		for i, hmk := range heard {
			if hmk.Spec.HTTPReq != nil || hmk.Spec.HTTPResp != nil {
				t.Fatalf("non-learning mode: ServedInOpenTest[%d] pinned HTTP payload", i)
			}
		}
		for i, sm := range placed.Set {
			if sm.Spec.HTTPReq != nil || sm.Spec.HTTPResp != nil {
				t.Fatalf("non-learning mode: learn.Tracker.Set[%d] pinned HTTP payload", i)
			}
		}
		clear(heard)
		clear(owned)
		forceGCForWeakCheck()
		respPinned := 0
		for i := 0; i < n; i++ {
			if weakResps[i].Value() != nil {
				respPinned++
			}
		}
		if respPinned != 0 {
			t.Fatalf("non-learning serve still pinned HTTPResp payloads: %d/%d", respPinned, n)
		}
		// Reset answeredLog (which intentionally caches up to 16 MiB of request
		// probes for miss diagnosis) while keeping learn.Tracker alive, proving
		// learn.Tracker itself pins zero HTTPReq payloads.
		mm.ResetForReplaySession()
		forceGCForWeakCheck()
		reqPinned := 0
		for i := 0; i < n; i++ {
			if weakReqs[i].Value() != nil {
				reqPinned++
			}
		}
		if reqPinned != 0 {
			t.Fatalf("learn.Tracker still pinned HTTPReq payloads after ResetForReplaySession: %d/%d", reqPinned, n)
		}
		runtime.KeepAlive(tr)
		runtime.KeepAlive(mm)
	}

	t.Run("replay_not_learning", func(t *testing.T) { runCase(t, false, false, false) })
	t.Run("retry_learn_ended", func(t *testing.T) { runCase(t, true, true, false) })
	t.Run("active_learning_keeps_payloads", func(t *testing.T) { runCase(t, true, false, true) })

	t.Run("non_http_kept_untouched", func(t *testing.T) {
		tr := learn.NewTracker()
		tr.NewSetAt(base)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
		mm.SetServedObserver(tr.ServedMock)
		mm.SetServedInObserver(tr.ServedMockIn)
		mm.SetPairing(false)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		tr.BeginAt(base.Add(time.Second))
		mk := &models.Mock{
			Name: "obs-generic-0",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: string(models.LifetimePerTest)},
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Data: "ping"}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Data: "pong"}}}},
				ReqTimestampMock: base.Add(time.Second),
				ResTimestampMock: base.Add(2 * time.Second),
			},
		}
		mm.ServeExactTest("obs-gen", []*models.Mock{mk})
		if !mm.DeleteFilteredMock(*mk) {
			t.Fatalf("DeleteFilteredMock(generic) = false")
		}
		placed := tr.Placed()
		if len(placed.Set) != 1 || len(placed.Set[0].Spec.GenericRequests) != 1 || len(placed.Set[0].Spec.GenericResponses) != 1 {
			t.Fatalf("non-HTTP mock payload was altered in learn.Tracker: %+v", placed.Set)
		}
	})
}

func TestAttachConnCloser_CancelClosesBothAndNormalStopDoesNotLeak(t *testing.T) {
	t.Run("cancel_closes_src_and_dst", func(t *testing.T) {
		srcClient, srcServer := net.Pipe()
		dstClient, dstServer := net.Pipe()
		defer func() { _ = srcClient.Close() }()
		defer func() { _ = dstClient.Close() }()

		ctx, cancel := context.WithCancel(context.Background())
		stop := attachConnCloser(ctx, srcServer, dstServer)
		defer stop()

		srcDone := make(chan error, 1)
		dstDone := make(chan error, 1)
		go func() {
			var b [1]byte
			_, err := srcClient.Read(b[:])
			srcDone <- err
		}()
		go func() {
			var b [1]byte
			_, err := dstClient.Read(b[:])
			dstDone <- err
		}()

		cancel()
		select {
		case err := <-srcDone:
			if err == nil {
				t.Fatal("srcConn read returned nil after cancel, want EOF/closed error")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("srcConn was not closed on context cancel")
		}
		select {
		case err := <-dstDone:
			if err == nil {
				t.Fatal("dstConn read returned nil after cancel, want EOF/closed error")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("dstConn was not closed on context cancel")
		}
	})

	t.Run("normal_stop_unregisters_and_does_not_leak_goroutines", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		before := runtime.NumGoroutine()
		const n = 200
		stops := make([]func() bool, 0, n)
		conns := make([]net.Conn, 0, n*4)
		for i := 0; i < n; i++ {
			sc, ss := net.Pipe()
			dc, ds := net.Pipe()
			conns = append(conns, sc, ss, dc, ds)
			stops = append(stops, attachConnCloser(ctx, ss, ds))
		}
		during := runtime.NumGoroutine()
		if during-before > 20 {
			t.Fatalf("attachConnCloser spawned %d goroutines for %d connections; want ~0", during-before, n)
		}
		for _, stop := range stops {
			if !stop() {
				t.Fatal("stop() = false before cancel, want true")
			}
		}
		cancel()
		// After stop(), cancel must not have closed the connections; they
		// remain usable until closed by caller teardown.
		writeErr := make(chan error, 1)
		go func() {
			_, err := conns[0].Write([]byte("ok"))
			writeErr <- err
		}()
		var buf [2]byte
		if _, err := conns[1].Read(buf[:]); err != nil || string(buf[:]) != "ok" {
			t.Fatalf("connection closed unexpectedly after stop(): err=%v buf=%q", err, string(buf[:]))
		}
		if err := <-writeErr; err != nil {
			t.Fatalf("write after stop() failed: %v", err)
		}
		for _, c := range conns {
			_ = c.Close()
		}
	})
}
