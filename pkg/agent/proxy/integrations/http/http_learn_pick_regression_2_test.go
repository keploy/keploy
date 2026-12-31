package http

import (
	"bytes"
	"context"
	"fmt"
	nethttp "net/http"
	"net/url"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// r3MappedOtherTestDB wraps learnWordTestDB to mark specific mocks as
// MappedToOtherTest(name) == true, matching real MockManager behavior.
type r3MappedOtherTestDB struct {
	*learnWordTestDB
	mappedOther map[string]bool
}

func (d *r3MappedOtherTestDB) MappedToOtherTest(name string) bool {
	return d.mappedOther[name]
}

var _ interface{ MappedToOtherTest(string) bool } = (*r3MappedOtherTestDB)(nil)

func invokeHTTPTestMatchAny(
	t *testing.T,
	h *HTTP,
	db integrations.MockMemDb,
	ownFn func(*models.Mock) bool,
	method, rawURL, body string,
	detect, strict bool,
) (*models.Mock, bool) {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", rawURL, err)
	}
	hdr := nethttp.Header{
		"Host":         {u.Host},
		"Content-Type": {"application/json"},
	}
	in := &req{
		method: method,
		url:    u,
		header: hdr,
		body:   bytes.Clone([]byte(body)),
	}
	ctx := context.WithValue(context.Background(), ownedKey{}, ownFn)
	ctx = context.WithValue(ctx, storeKey{}, db)
	var how servedAs
	ok, served, _, matchErr := h.matchServing(ctx, &how, in, db, db, nil, nil, nil, true, detect, strict, true, true)
	if matchErr != nil {
		t.Fatalf("matchServing: %v", matchErr)
	}
	return served, ok
}

// TestHTTP_LearnPick_1653_3 reproduces the blocking code
// defects reported by mirror prior revision (RED on 9ad8af916db0, must be GREEN
// on R4):
//   - B1a: byPause includes MappedToOtherTest mocks and drops genuine Pause-2 mock
//     after 2-slot cap on >64-mock route.
//   - B1b: byPause caps at 2 mocks before query-value filtering, dropping sole
//     matching query mock (?v=2) behind two ?v=1 mocks on >64-mock route.
//   - B1c: ScopeOpenTest >64-mock own-mock cap counts non-matching routes
//     (GET /health) and drops the sole own POST /orders mock.
//   - B1d: byExactBody hashes raw trimmed bytes instead of canonical JSON,
//     missing semantically identical JSON with reordered keys/whitespace on >64 route.
//   - B2a: httpRouteIndexDestKey aliases withheld container vs non-container,
//     poisoning routeFieldIx across destinations.
//   - B2b: httpRouteIndexDestKey aliases keyed container across distinct ports,
//     leaking/omitting unkeyed recordings across ports.
//   - B3a: allowUnclearWordLearn passes HasConcurrent:false and single candidate,
//     learning onto a route that has a Concurrent sibling mock.
//   - B3b: when evaluateDynamicClaimLearnGuard denies (forbidden WHO field),
//     strict_dynamicval still serves the picked mock with 0 marks learned.
//   - B4:  skipPauseRefuseForLearn suppresses outcome.outsidePauseRefused in
//     ScopePresentPause and never restores it when pass-1 learning denies,
//     falling through to serve a refused outside-pause call.
//   - B5:  cross-pause exact exclusive write served via withResponse without
//     h.claim, leaving IsRecordingUsed == false so a second caller steals it.
func TestHTTP_LearnPick_1653_3(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	t.Run("B1a_ByPause_SkipsMappedToOtherTest_OnOver64Route", func(t *testing.T) {
		windows := []models.TestWindow{
			{Start: t0, End: t0.Add(10 * time.Second)},
			{Start: t0.Add(200 * time.Second), End: t0.Add(210 * time.Second)},
		}
		allMocks := make([]*models.Mock, 0, 70)
		for i := 0; i < 67; i++ {
			ts := t0.Add(20*time.Second + time.Duration(i)*time.Second)
			mk := makeLearnWordMock(
				fmt.Sprintf("p1-%02d", i), i+1,
				fmt.Sprintf(`{"env":"prod","region":"old%02d"}`, i),
				fmt.Sprintf(`{"ok":true,"idx":%d}`, i),
				ts, false, nil, "",
			)
			mk.TestModeInfo.Lifetime = models.LifetimePerTest
			mk.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			allMocks = append(allMocks, mk)
		}
		mappedA := makeLearnWordMock("mapped-a", 68, `{"env":"prod","region":"old67"}`, `{"ok":"ma"}`, t0.Add(220*time.Second), false, nil, "")
		mappedB := makeLearnWordMock("mapped-b", 69, `{"env":"prod","region":"old68"}`, `{"ok":"mb"}`, t0.Add(221*time.Second), false, nil, "")
		p2Real := makeLearnWordMock("p2-real", 70, `{"env":"prod","region":"old69"}`, `{"ok":"real"}`, t0.Add(222*time.Second), false, nil, "")
		mappedA.TestModeInfo.Lifetime = models.LifetimePerTest
		mappedB.TestModeInfo.Lifetime = models.LifetimePerTest
		p2Real.TestModeInfo.Lifetime = models.LifetimePerTest
		mappedA.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		mappedB.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		p2Real.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		allMocks = append(allMocks, mappedA, mappedB, p2Real)

		baseDB := newLearnWordTestDB(false, true, 4, t0.Add(225*time.Second), allMocks, nil, windows, nil)
		db := &r3MappedOtherTestDB{
			learnWordTestDB: baseDB,
			mappedOther:     map[string]bool{"mapped-a": true, "mapped-b": true},
		}
		h := &HTTP{Logger: zap.NewNop()}
		served, ok := invokeHTTPTestMatchAny(t, h, db, func(m *models.Mock) bool { return baseDB.OwnedByOpenTest(m) },
			nethttp.MethodPost, "http://127.0.0.1:8097/orders", `{"env":"prod","region":"fresh"}`, true, false)
		if !ok || served == nil || served.Name != "p2-real" {
			got := ""
			if served != nil {
				got = served.Name
			}
			t.Fatalf("B1a: expected p2-real learned & served past 2 MappedToOtherTest mocks, got ok=%v served=%q", ok, got)
		}
		assertOnlyLearnedFieldAndStamp(t, baseDB, "p2-real", "body.region")
	})

	t.Run("B1b_ByPause_QueryMismatchDoesNotCrowdOutMatchingQuery", func(t *testing.T) {
		windows := []models.TestWindow{
			{Start: t0, End: t0.Add(10 * time.Second)},
			{Start: t0.Add(200 * time.Second), End: t0.Add(210 * time.Second)},
		}
		allMocks := make([]*models.Mock, 0, 70)
		for i := 0; i < 67; i++ {
			ts := t0.Add(20*time.Second + time.Duration(i)*time.Second)
			allMocks = append(allMocks, setHTTPTestMockHost(makeHTTPMayServeMock(
				fmt.Sprintf("p1-q-%02d", i), i+1, nethttp.MethodPost,
				"http://127.0.0.1:8097/orders?v=1", "application/json",
				fmt.Sprintf(`{"env":"prod","region":"old%02d"}`, i), `{"ok":1}`,
				ts, false, httpMayServeMaskMode{}, nil,
			), "127.0.0.1:8097"))
		}
		for i := 0; i < 2; i++ {
			allMocks = append(allMocks, setHTTPTestMockHost(makeHTTPMayServeMock(
				fmt.Sprintf("p2-v1-%d", i), 68+i, nethttp.MethodPost,
				"http://127.0.0.1:8097/orders?v=1", "application/json",
				fmt.Sprintf(`{"env":"prod","region":"v1old%d"}`, i), `{"ok":"v1"}`,
				t0.Add(220*time.Second+time.Duration(i)*time.Second), false, httpMayServeMaskMode{}, nil,
			), "127.0.0.1:8097"))
		}
		p2v2 := setHTTPTestMockHost(makeHTTPMayServeMock(
			"p2-v2", 70, nethttp.MethodPost,
			"http://127.0.0.1:8097/orders?v=2", "application/json",
			`{"env":"prod","region":"oldv2"}`, `{"ok":"v2"}`,
			t0.Add(222*time.Second), false, httpMayServeMaskMode{}, nil,
		), "127.0.0.1:8097")
		p2v2.TestModeInfo.Lifetime = models.LifetimePerTest
		allMocks = append(allMocks, p2v2)

		db := newLearnWordTestDB(false, true, 4, t0.Add(225*time.Second), allMocks, nil, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}
		u, _ := url.Parse("http://127.0.0.1:8097/orders?v=2")
		in := &req{
			method: nethttp.MethodPost,
			url:    u,
			header: nethttp.Header{"Host": {"127.0.0.1:8097"}, "Content-Type": {"application/json"}},
			body:   []byte(`{"env":"prod","region":"freshv2"}`),
		}
		n := strictNoise{noiseEngine: mocknoise.New(h.MockNoise(), true, false)}
		served, _, _, err := h.strictPickPass1Learn(
			context.Background(), in, destination{host: "127.0.0.1:8097"},
			allMocks, func(m *models.Mock) bool { return db.OwnedByOpenTest(m) }, db, n, true, true,
		)
		if err != nil {
			t.Fatalf("B1b strictPickPass1Learn err: %v", err)
		}
		if served == nil || served.Name != "p2-v2" {
			got := ""
			if served != nil {
				got = served.Name
			}
			t.Fatalf("B1b: strictPickPass1Learn dropped p2-v2 behind 2 ?v=1 Pause-2 mocks on >64 route, got served=%q", got)
		}
		assertOnlyLearnedFieldAndStamp(t, db, "p2-v2", "body.region")
	})

	t.Run("B1c_ScopeOpenTest_OwnCapDoesNotCountNonMatchingRoutes", func(t *testing.T) {
		windows := []models.TestWindow{
			{Start: t0, End: t0.Add(10 * time.Second)},
			{Start: t0.Add(200 * time.Second), End: t0.Add(250 * time.Second)},
		}
		ownMocks := make([]*models.Mock, 0, 5)
		// 4 unused own GET /health mocks at head of pool.
		for i := 0; i < 4; i++ {
			m := setHTTPTestMockHost(makeHTTPMayServeMock(
				fmt.Sprintf("own-health-%d", i), i+1, nethttp.MethodGet,
				"http://127.0.0.1:8097/health", "application/json",
				"", `{"status":"up"}`,
				t0.Add(205*time.Second+time.Duration(i)*time.Second), true, httpMayServeMaskMode{}, nil,
			), "127.0.0.1:8097")
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			ownMocks = append(ownMocks, m)
		}
		// 65 Pause-1 POST /orders mocks overflowing posting len 16 (not owned by test-2).
		pause1Mocks := make([]*models.Mock, 0, 65)
		for i := 0; i < 65; i++ {
			pause1Mocks = append(pause1Mocks, makeLearnWordMock(
				fmt.Sprintf("p1-ord-%02d", i), 10+i,
				fmt.Sprintf(`{"env":"prod","region":"old%02d"}`, i),
				fmt.Sprintf(`{"ok":%d}`, i),
				t0.Add(20*time.Second+time.Duration(i)*time.Second), false, nil, "",
			))
		}
		ownPost := makeLearnWordMock(
			"own-post", 99,
			`{"env":"prod","region":"ownold"}`,
			`{"ok":"own"}`,
			t0.Add(210*time.Second), true, nil, "",
		)
		ownPost.TestModeInfo.Lifetime = models.LifetimePerTest
		ownMocks = append(ownMocks, ownPost)

		// Open test = test-2 (windows[1]); ownMocks are activeMocks and pause1Mocks are earlierMocks.
		db := newLearnWordTestDB(true, true, 3, t0.Add(215*time.Second), ownMocks, pause1Mocks, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}
		served, ok := invokeHTTPTestMatch(t, h, db, nethttp.MethodPost, "http://127.0.0.1:8097/orders", `{"env":"prod","region":"ownnew"}`, true, false)
		if !ok || served == nil || served.Name != "own-post" {
			got := ""
			if served != nil {
				got = served.Name
			}
			t.Fatalf("B1c: expected own-post learned & served past 4 own GET /health mocks, got ok=%v served=%q", ok, got)
		}
		assertOnlyLearnedFieldAndStamp(t, db, "own-post", "body.region")
	})

	t.Run("B1d_ByExactBody_MatchesCanonicalJSONKeyOrderAndWhitespace", func(t *testing.T) {
		allMocks := make([]*models.Mock, 0, 70)
		for i := 0; i < 69; i++ {
			allMocks = append(allMocks, makeLearnWordMock(
				fmt.Sprintf("pad-%02d", i), i+1,
				`{"env":"prod","tier":"gold","tag":"common"}`,
				`{"ok":true}`,
				t0.Add(time.Duration(i)*time.Second), false, nil, "",
			))
		}
		target := makeLearnWordMock(
			"reordered-target", 70,
			`{"env":"prod","tier":"gold","tag":"common","kind":"special"}`,
			`{"ok":"special"}`,
			t0.Add(70*time.Second), false, nil, "",
		)
		// Give 20 mocks the same "kind":"special" so every leaf overflows maxRouteFieldPostingLen=16.
		for i := 0; i < 20; i++ {
			allMocks[i].Spec.HTTPReq.Body = `{"env":"prod","tier":"gold","tag":"common","kind":"special","extra":"pad"}`
		}
		allMocks = append(allMocks, target)

		idx, ok, err := buildSameRouteFieldIndex(context.Background(), allMocks)
		if err != nil || !ok || idx == nil {
			t.Fatalf("buildSameRouteFieldIndex: ok=%v err=%v", ok, err)
		}
		liveBody := []byte(`{ "kind" : "special" , "tag" : "common" , "tier" : "gold" , "env" : "prod" }`)
		liveLeaves, leavesOK := map[string]string{"body.kind": "special", "body.tag": "common", "body.tier": "gold", "body.env": "prod"}, true
		cands := idx.selectNarrowRouteCandidates(liveBody, liveLeaves, leavesOK, mocknoise.ScopeOpenTest, 0, false, nil)
		found := false
		for _, c := range cands {
			if c.Name == "reordered-target" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("B1d: byExactBody missed reordered/spaced canonical JSON target on >64-mock route (cands=%d)", len(cands))
		}
	})

	t.Run("B2a_RouteIndexDestKey_NoAliasWithheldContainerVsNonContainer", func(t *testing.T) {
		recDest := destination{container: true, key: "repo/img:8080:cfg1", host: "127.0.0.1:8080"}
		liveNonContainer := destination{container: false, host: "127.0.0.1:8080"}
		liveWithheldContainer := destination{container: true, key: "", host: "127.0.0.1:8080"}

		if !sameDestination(liveNonContainer, recDest) || sameDestination(liveWithheldContainer, recDest) {
			t.Fatalf("setup: expected sameDestination true for non-container and false for withheld container")
		}
		if httpRouteIndexDestKey(liveNonContainer) == httpRouteIndexDestKey(liveWithheldContainer) {
			t.Fatalf("B2a: httpRouteIndexDestKey aliased non-container and withheld container: %q", httpRouteIndexDestKey(liveNonContainer))
		}
	})

	t.Run("B2b_RouteIndexDestKey_NoAliasKeyedContainerAcrossUnkeyedPorts", func(t *testing.T) {
		m1 := setHTTPTestMockHost(makeHTTPMayServeMock(
			"unkeyed-8080", 1, nethttp.MethodPost,
			"http://172.17.0.5:8080/orders", "application/json",
			`{"env":"prod","region":"west"}`, `{"ok":1}`,
			t0.Add(20*time.Second), false, httpMayServeMaskMode{}, nil,
		), "172.17.0.5:8080")
		m2 := setHTTPTestMockHost(makeHTTPMayServeMock(
			"unkeyed-41234", 2, nethttp.MethodPost,
			"http://127.0.0.1:41234/orders", "application/json",
			`{"env":"prod","region":"east"}`, `{"ok":2}`,
			t0.Add(21*time.Second), false, httpMayServeMaskMode{}, nil,
		), "127.0.0.1:41234")

		live1 := destination{container: true, key: "repo/img:8080:cfg1", host: "172.17.0.5:8080"}
		live2 := destination{container: true, key: "repo/img:8080:cfg1", host: "127.0.0.1:41234"}

		if !sameDestination(live1, recordedDestination(m1)) || sameDestination(live2, recordedDestination(m1)) || !sameDestination(live2, recordedDestination(m2)) {
			t.Fatalf("setup: unexpected sameDestination behavior for unkeyed mocks")
		}
		if httpRouteIndexDestKey(live1) == httpRouteIndexDestKey(live2) {
			t.Fatalf("B2b: httpRouteIndexDestKey aliased keyed container across distinct host:port authorities: %q", httpRouteIndexDestKey(live1))
		}
	})

	t.Run("B3a_AllowUnclearWordLearn_MustNotBypassConcurrentVeto", func(t *testing.T) {
		windows := []models.TestWindow{
			{Start: t0, End: t0.Add(10 * time.Second)},
		}
		// Sibling m-conc on the same route has Concurrent:true.
		// evaluateDynamicClaimLearnGuard (called by strict_dynamicval.go:4458) leaves
		// HasConcurrent:false and passes only [m-pick], learning body.region instead
		// of denying with DenyConcurrentPresent!
		mPick := setHTTPTestMockHost(makeHTTPMayServeMock(
			"m-pick", 1, nethttp.MethodPost,
			"http://svc-b:8097/orders", "application/json",
			`{"env":"prod","region":"west"}`, `{"svc":"b"}`,
			t0.Add(100*time.Second), false, httpMayServeMaskMode{}, nil,
		), "svc-b:8097")
		mConc := setHTTPTestMockHost(makeHTTPMayServeMock(
			"m-conc", 2, nethttp.MethodPost,
			"http://svc-b:8097/orders", "application/json",
			`{"env":"prod","region":"south"}`, `{"svc":"conc"}`,
			t0.Add(101*time.Second), false, httpMayServeMaskMode{}, nil,
		), "svc-b:8097")
		mConc.TestModeInfo.Concurrent = true

		pool := []*models.Mock{mPick, mConc}
		db := newLearnWordTestDB(false, true, 2, t0.Add(105*time.Second), pool, nil, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}
		u, _ := url.Parse("http://svc-b:8097/orders")
		in := &req{
			method: nethttp.MethodPost,
			url:    u,
			header: nethttp.Header{"Host": {"svc-b:8097"}, "Content-Type": {"application/json"}},
			body:   []byte(`{"env":"prod","region":"north"}`),
		}
		n := strictNoise{noiseEngine: mocknoise.New(h.MockNoise(), true, false)}
		baseOpts := integrations.DynamicValOptions(db, mPick.Spec.ReqTimestampMock)
		drift, _ := h.evaluateDynamicClaimLearnGuard(context.Background(), in, destination{host: "svc-b:8097"}, mPick, pool, db, n, baseOpts)
		if len(drift) > 0 {
			t.Fatalf("B3a: evaluateDynamicClaimLearnGuard bypassed Concurrent sibling m-conc and returned learned drift=%v", drift)
		}
	})

	t.Run("B3b_AllowUnclearWordLearn_AmbiguousSiblingMustNotLearn", func(t *testing.T) {
		windows := []models.TestWindow{
			{Start: t0, End: t0.Add(10 * time.Second)},
		}
		// Two competing unused mocks on the same route (p1-a differs in region,
		// p1-b differs in tier) in the same pause: evaluateDynamicClaimLearnGuard
		// passes only Candidates:[picked] instead of all competing route candidates,
		// hiding DenyAmbiguousCandidates and learning body.region onto p1-a!
		mA := setHTTPTestMockHost(makeHTTPMayServeMock(
			"p1-a", 1, nethttp.MethodPost,
			"http://svc-b:8097/orders", "application/json",
			`{"env":"prod","region":"west","tier":"gold"}`, `{"svc":"a"}`,
			t0.Add(100*time.Second), false, httpMayServeMaskMode{}, nil,
		), "svc-b:8097")
		mB := setHTTPTestMockHost(makeHTTPMayServeMock(
			"p1-b", 2, nethttp.MethodPost,
			"http://svc-b:8097/orders", "application/json",
			`{"env":"prod","region":"south","tier":"gold"}`, `{"svc":"b"}`,
			t0.Add(101*time.Second), false, httpMayServeMaskMode{}, nil,
		), "svc-b:8097")

		pool := []*models.Mock{mA, mB}
		db := newLearnWordTestDB(false, true, 2, t0.Add(105*time.Second), pool, nil, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}
		u, _ := url.Parse("http://svc-b:8097/orders")
		in := &req{
			method: nethttp.MethodPost,
			url:    u,
			header: nethttp.Header{"Host": {"svc-b:8097"}, "Content-Type": {"application/json"}},
			body:   []byte(`{"env":"prod","region":"north","tier":"gold"}`),
		}
		n := strictNoise{noiseEngine: mocknoise.New(h.MockNoise(), true, false)}
		baseOpts := integrations.DynamicValOptions(db, mA.Spec.ReqTimestampMock)
		drift, _ := h.evaluateDynamicClaimLearnGuard(context.Background(), in, destination{host: "svc-b:8097"}, mA, pool, db, n, baseOpts)
		if len(drift) > 0 {
			t.Fatalf("B3b: evaluateDynamicClaimLearnGuard hid competing unused sibling p1-b and learned drift=%v onto p1-a", drift)
		}
	})

	t.Run("B4_SuppressedOutsidePauseRefused_MustNotFallThrough", func(t *testing.T) {
		windows := []models.TestWindow{
			{Start: t0, End: t0.Add(10 * time.Second)},
			{Start: t0.Add(100 * time.Second), End: t0.Add(110 * time.Second)},
		}
		// Pause-1 data-returning write with a persisted ReqBodyNoise mark on body.region
		// plus a differing forbidden customer value in live Pause-2: outside-pause
		// refuses Pause-1 mock in Pause-2, pass-1 learning denies, and strict.go must
		// NOT fall through to markedExactFits / strictLastDoorServe!
		p1Mock := setHTTPTestMockHost(makeHTTPMayServeMock(
			"p1-marked-data", 1, nethttp.MethodPost,
			"http://127.0.0.1:8097/orders", "application/json",
			`{"customer":"acme","region":"east"}`, `{"order_id":"ord-1","customer":"acme"}`,
			t0.Add(20*time.Second), false, httpMayServeMaskMode{}, map[string][]string{"body.region": {}},
		), "127.0.0.1:8097")

		// Present pause = Pause 2 (reached=4).
		db := newLearnWordTestDB(false, true, 4, t0.Add(120*time.Second), []*models.Mock{p1Mock}, nil, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}
		// Live Pause-2 call has same customer "acme", drifted marked region "west":
		// Pause-1 data-returning mock MUST be refused in Pause 2, never served via
		// markedExactFits / strictLastDoorServe fallthrough.
		served, ok := invokeHTTPTestMatch(t, h, db, nethttp.MethodPost, "http://127.0.0.1:8097/orders", `{"customer":"acme","region":"west"}`, true, false)
		if ok || served != nil {
			got := ""
			if served != nil {
				got = served.Name
			}
			t.Fatalf("B4: Pause-1 data-returning mock must remain refused in Pause 2 when pass-1 learn denies, got ok=%v served=%q", ok, got)
		}
	})

	t.Run("B5_CrossPauseExactExclusiveWrite_MustClaimAndMarkUsed", func(t *testing.T) {
		windows := []models.TestWindow{
			{Start: t0, End: t0.Add(10 * time.Second)},
			{Start: t0.Add(100 * time.Second), End: t0.Add(110 * time.Second)},
		}
		// Pause-1 exclusive write (POST /orders, 201 Created, Reusable=false).
		p1Create := setHTTPTestMockHost(makeHTTPMayServeMock(
			"p1-create", 1, nethttp.MethodPost,
			"http://127.0.0.1:8097/orders", "application/json",
			`{"sku":"book","qty":1}`, `{"order_id":"ord-1"}`,
			t0.Add(20*time.Second), false, httpMayServeMaskMode{}, nil,
		), "127.0.0.1:8097")
		p1Create.Spec.HTTPResp.StatusCode = nethttp.StatusCreated

		// Open test = test-2 (windows[1]); pass p1Create in earlierMocks so it is
		// in another pause (not owned by test-2) and exact-matchable via PickPass1Learn.
		db := newLearnWordTestDB(true, true, 3, t0.Add(105*time.Second), []*models.Mock{p1Create}, nil, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}
		// Invoke strictPickPass1Learn directly via matchServing when exact path hits
		// or via strictPickPass1Learn with own=false (not owned by open test-2).
		served, ok := invokeHTTPTestMatchAny(t, h, db, func(*models.Mock) bool { return false },
			nethttp.MethodPost, "http://127.0.0.1:8097/orders", `{"sku":"book","qty":1}`, true, false)
		if ok && served != nil && served.Name == "p1-create" && !db.IsRecordingUsed(p1Create) {
			t.Fatalf("B5: cross-pause exact exclusive write p1-create was served WITHOUT h.claim (IsRecordingUsed=false)")
		}
		// Also verify strictPickPass1Learn itself claims non-reusable cross-pause exact writes.
		db2 := newLearnWordTestDB(true, true, 3, t0.Add(105*time.Second), []*models.Mock{p1Create}, nil, windows, nil)
		u, _ := url.Parse("http://127.0.0.1:8097/orders")
		in := &req{
			method: nethttp.MethodPost,
			url:    u,
			header: nethttp.Header{"Host": {"127.0.0.1:8097"}, "Content-Type": {"application/json"}},
			body:   []byte(`{"sku":"book","qty":1}`),
		}
		n := strictNoise{noiseEngine: mocknoise.New(h.MockNoise(), true, false)}
		lpServed, _, _, lpErr := h.strictPickPass1Learn(
			context.Background(), in, destination{host: "127.0.0.1:8097"},
			[]*models.Mock{p1Create}, func(*models.Mock) bool { return false }, db2, n, true, true,
		)
		if lpErr != nil {
			t.Fatalf("B5 strictPickPass1Learn err: %v", lpErr)
		}
		if lpServed != nil && lpServed.Name == "p1-create" && !db2.IsRecordingUsed(p1Create) {
			t.Fatalf("B5: strictPickPass1Learn served exclusive cross-pause write p1-create WITHOUT calling h.claim (IsRecordingUsed=false)")
		}
	})
}
