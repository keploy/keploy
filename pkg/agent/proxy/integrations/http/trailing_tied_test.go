package http

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/variables"
)

// TestHTTPTiedAfter_TrailingCleanupPairsWithMatchingTrailedTest verifies that
// when two unspent trailing HTTP recordings of the same shape sit in worker:
// and learn.Pair picks the earlier test's recording first (which refuses the
// live value), httpTiedAfter tries the next tied trailing recording in
// recorded order and pairs with the trailed test whose own call sent the live
// value.
func TestHTTPTiedAfter_TrailingCleanupPairsWithMatchingTrailedTest(t *testing.T) {
	const (
		testA   = "test-cluster-a"
		testB   = "test-cluster-b"
		senderA = "mock-sender-a"
		senderB = "mock-sender-b"
		trailA  = "mock-trail-a"
		trailB  = "mock-trail-b"
		recA    = "69f0abcd1234567890abcdef"
		liveA   = "69f111111111111111111111"
		recB    = "69f0fedcba0987654321fedc"
		liveB   = "69f222222222222222222222"
		host    = "storage.example.test:9000"
	)

	makeSender := func(name string, offset time.Duration, id string) *models.Mock {
		return learnRecorded(name, offset, "POST", "http://api.test/clusters", `{"id":"`+id+`"}`, nil, `{"ok":true}`)
	}

	for _, tc := range []struct {
		name  string
		inGap bool
	}{
		{"second trailed recording holds in gap when first refuses", true},
		{"second trailed recording holds in later test window when first refuses", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker := learn.NewTracker()
			tracker.NewSet()
			ctx := learn.WithTracker(context.Background(), tracker)
			h, n, opts := learnAmbient()

			mA := makeSender(senderA, 1*time.Second, recA)
			mB := makeSender(senderB, 3*time.Second, recB)
			mTrailA := s3LearnMock(trailA, 5*time.Second, host, "org.example/checkpoints/"+recA+"/")
			mTrailB := s3LearnMock(trailB, 7*time.Second, host, "org.example/checkpoints/"+recB+"/")

			// Test A runs and binds recA -> liveA.
			tracker.Begin()
			dbA := &learnDb{perTest: []*models.Mock{mA}, observe: tracker.ServedMock}
			if got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://api.test/clusters", `{"id":"`+liveA+`"}`), dbA, n, opts); err != nil || got == nil {
				t.Fatalf("test-A sender failed: got=%v miss=%+v err=%v", got, miss, err)
			}
			tracker.End()

			// Test B runs and binds recB -> liveB.
			tracker.Begin()
			dbB := &learnDb{perTest: []*models.Mock{mB}, observe: tracker.ServedMock}
			if got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://api.test/clusters", `{"id":"`+liveB+`"}`), dbB, n, opts); err != nil || got == nil {
				t.Fatalf("test-B sender failed: got=%v miss=%+v err=%v", got, miss, err)
			}
			tracker.End()

			// Either in the gap after test B or inside later test C, test B's trailing
			// cleanup arrives while trailA is still unspent before trailB.
			if !tc.inGap {
				tracker.Begin()
			}
			base := &learnDb{
				mockMemDb: mockMemDb{mocks: []*models.Mock{mTrailA, mTrailB}},
				observe:   tracker.ServedMock,
			}
			db := &trailLearnDb{
				learnDb: base,
				trails: map[string]learn.Trail{
					trailA: {Test: testA, Mocks: []string{senderA}},
					trailB: {Test: testB, Mocks: []string{senderB}},
				},
				bgNames:  map[string]bool{trailA: true, trailB: true},
				bgRules:  true,
				allMocks: []*models.Mock{mA, mB, mTrailA, mTrailB},
			}

			liveCall := liveReq("GET", "http://"+host+"/artifact-bucket/?list-type=2&prefix=org.example/checkpoints/"+liveB+"/", "")
			got, miss, err := h.learnMatch(ctx, liveCall, db, n, opts)
			if err != nil {
				t.Fatalf("learnMatch err: %v", err)
			}
			if !tc.inGap && !provenswitch.On() {
				if got != nil || miss == nil || len(base.pooled) != 0 {
					t.Fatalf("without proven switch expected fail-closed in later test window, got=%v miss=%+v pooled=%d", got, miss, len(base.pooled))
				}
				return
			}
			if got == nil || got.Name != trailB {
				t.Fatalf("learnMatch got=%v miss=%+v; want %s", got, miss, trailB)
			}
			if len(base.pooled) != 1 || len(base.pooled[0].Spec.Learned()) == 0 {
				t.Fatalf("expected learned variable persisted on %s, pooled=%+v", trailB, base.pooled)
			}
		})
	}

	t.Run("unknown live value fails closed keeping first refusal", func(t *testing.T) {
		tracker := learn.NewTracker()
		tracker.NewSet()
		ctx := learn.WithTracker(context.Background(), tracker)
		h, n, opts := learnAmbient()

		mA := makeSender(senderA, 1*time.Second, recA)
		mB := makeSender(senderB, 3*time.Second, recB)
		mTrailA := s3LearnMock(trailA, 5*time.Second, host, "org.example/checkpoints/"+recA+"/")
		mTrailB := s3LearnMock(trailB, 7*time.Second, host, "org.example/checkpoints/"+recB+"/")

		tracker.Begin()
		dbA := &learnDb{perTest: []*models.Mock{mA}, observe: tracker.ServedMock}
		if got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://api.test/clusters", `{"id":"`+liveA+`"}`), dbA, n, opts); err != nil || got == nil {
			t.Fatalf("test-A sender failed: got=%v miss=%+v err=%v", got, miss, err)
		}
		tracker.End()

		tracker.Begin()
		dbB := &learnDb{perTest: []*models.Mock{mB}, observe: tracker.ServedMock}
		if got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://api.test/clusters", `{"id":"`+liveB+`"}`), dbB, n, opts); err != nil || got == nil {
			t.Fatalf("test-B sender failed: got=%v miss=%+v err=%v", got, miss, err)
		}
		tracker.End()

		tracker.Begin()
		base := &learnDb{
			mockMemDb: mockMemDb{mocks: []*models.Mock{mTrailA, mTrailB}},
			observe:   tracker.ServedMock,
		}
		db := &trailLearnDb{
			learnDb: base,
			trails: map[string]learn.Trail{
				trailA: {Test: testA, Mocks: []string{senderA}},
				trailB: {Test: testB, Mocks: []string{senderB}},
			},
			bgNames:  map[string]bool{trailA: true, trailB: true},
			bgRules:  true,
			allMocks: []*models.Mock{mA, mB, mTrailA, mTrailB},
		}

		const bogus = "69f999999999999999999999"
		liveCall := liveReq("GET", "http://"+host+"/artifact-bucket/?list-type=2&prefix=org.example/checkpoints/"+bogus+"/", "")
		got, miss, err := h.learnMatch(ctx, liveCall, db, n, opts)
		if err != nil {
			t.Fatalf("learnMatch err: %v", err)
		}
		if got != nil || miss == nil || miss.closest == nil || miss.closest.Name != trailA {
			t.Fatalf("got=%v miss=%+v; want miss naming first candidate %s", got, miss, trailA)
		}
	})
}

// TestHTTPTiedAfter_OwnParallelReadsPairWithMatchingRecording verifies that
// when two unspent own recordings of the same HTTP route exist and the first
// refuses (its recorded ID came from an unchanged earlier answer),
// httpTiedAfter tries the second own recording whose ID matches the freshly
// sent value, while never crossing into plain pool recordings.
func TestHTTPTiedAfter_OwnParallelReadsPairWithMatchingRecording(t *testing.T) {
	const (
		staticID  = "tok-static-1111111111111111"
		recFresh  = "tok-fresh-2222222222222222"
		liveFresh = "tok-fresh-3333333333333333"
	)

	tracker := learn.NewTracker()
	tracker.NewSet()
	ctx := learn.WithTracker(context.Background(), tracker)
	h, n, opts := learnAmbient()

	// Earlier startup/list answer holding staticID unchanged in round F.
	mList := learnRecorded("mock-list", 1*time.Second, "GET", "http://api.test/v1/tokens", "", nil, `{"keys":["`+staticID+`"]}`)
	// Test creates fresh token recFresh -> liveFresh.
	mCreate := learnRecorded("mock-create", 2*time.Second, "POST", "http://api.test/v1/tokens", `{"id":"`+recFresh+`"}`, nil, `{"ok":true}`)
	// Two unspent own GETs of the same shape: static first, fresh second.
	mGetStatic := learnRecorded("mock-get-static", 3*time.Second, "GET", "http://api.test/v1/tokens/"+staticID, "", nil, `{"id":"`+staticID+`"}`)
	mGetFresh := learnRecorded("mock-get-fresh", 4*time.Second, "GET", "http://api.test/v1/tokens/"+recFresh, "", nil, `{"id":"`+recFresh+`"}`)

	tracker.Begin()
	db := &learnDb{
		perTest: []*models.Mock{mList, mCreate, mGetStatic, mGetFresh},
		observe: tracker.ServedMock,
	}
	if got, miss, err := h.learnMatch(ctx, liveReq("GET", "http://api.test/v1/tokens", ""), db, n, opts); err != nil || got == nil {
		t.Fatalf("list failed: got=%v miss=%+v err=%v", got, miss, err)
	}
	if got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://api.test/v1/tokens", `{"id":"`+liveFresh+`"}`), db, n, opts); err != nil || got == nil {
		t.Fatalf("create failed: got=%v miss=%+v err=%v", got, miss, err)
	}

	// Live call asks for liveFresh while mock-get-static is still unspent before mock-get-fresh.
	got, miss, err := h.learnMatch(ctx, liveReq("GET", "http://api.test/v1/tokens/"+liveFresh, ""), db, n, opts)
	if err != nil {
		t.Fatalf("learnMatch err: %v", err)
	}
	if got == nil || got.Name != "mock-get-fresh" {
		t.Fatalf("got=%v miss=%+v; want mock-get-fresh", got, miss)
	}
}

// TestHTTPFollowsVariables_RegisteredAndValidates verifies that HTTP registers
// its VariableFollower at init time and checks valid and invalid HTTP variable
// declarations fail-closed.
func TestHTTPFollowsVariables_RegisteredAndValidates(t *testing.T) {
	fn, ok := integrations.VariableFollowerOf(models.HTTP)
	if !ok || fn == nil {
		t.Fatal("integrations.VariableFollowerOf(models.HTTP) = not registered; want registered follower")
	}

	const clusterID = "69f0abcd1234567890abcdef"
	valid := s3LearnMock("mock-s3", time.Second, "localhost:9000", "keployio/proxy-checkpoints/"+clusterID+"/")
	valid.Spec.Variables = models.MockVariables{
		"rule-cluster-1": {Recorded: clusterID, Use: []string{"url.query.prefix|urltoken.2"}},
	}
	if ok, why := fn(valid); !ok {
		t.Fatalf("followsVariables(valid) = false (%s); want true", why)
	}

	badVal := valid.DeepCopy()
	badVal.Spec.Variables["rule-cluster-1"] = models.MockVariable{Recorded: "000000000000000000000000", Use: []string{"url.query.prefix|urltoken.2"}}
	if ok, why := fn(badVal); ok || !strings.Contains(why, "url.query.prefix|urltoken.2") {
		t.Fatalf("followsVariables(mismatched recorded) = (%v, %q); want false naming place", ok, why)
	}

	missingPlace := valid.DeepCopy()
	missingPlace.Spec.Variables["rule-cluster-1"] = models.MockVariable{Recorded: clusterID, Use: []string{"url.query.nonexistent"}}
	if ok, why := fn(missingPlace); ok || !strings.Contains(why, "url.query.nonexistent") {
		t.Fatalf("followsVariables(missing place) = (%v, %q); want false naming place", ok, why)
	}

	noReq := &models.Mock{Name: "mock-noreq", Kind: models.HTTP, Spec: models.MockSpec{Variables: valid.Spec.Variables}}
	if ok, _ := fn(noReq); ok {
		t.Fatal("followsVariables(nil HTTPReq) = true; want false")
	}
}

// TestHTTPBackgroundMark_WholeBindingEmbeddedInCompositePrefix verifies that
// bgWordsBoundTo matches a whole-value non-clock binding (e.g. a 24-hex
// ObjectID bound whole at body.docs.msgs.0._id) embedded at word boundaries
// inside a composite HTTP query value, and fails closed on ambiguity or extra
// differing words.
func TestHTTPBackgroundMark_WholeBindingEmbeddedInCompositePrefix(t *testing.T) {
	const (
		host   = "localhost:9000"
		recID  = "69f0abcd1234567890abcdef"
		liveID = "69f1fedcba0987654321fedc"
	)
	at := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
	rec := httpMockAt("worker-s3-trail", "GET", host, "/keploy-k8s-mocks/?list-type=2&prefix=keployio%2Fproxy-checkpoints%2F"+recID+"%2F", nil, "", at)
	addr := host

	t.Run("trailed whole binding inside composite prefix marks background", func(t *testing.T) {
		db := &bgTestDb{
			mockMemDb: &mockMemDb{},
			recs:      []models.BackgroundRecording{{Mock: rec}},
			bound: bgTestBoundValues{
				ended: map[string][]variables.Binding{
					"test-cluster": {{Name: "clusterId", Mock: "mock-cluster-insert", Place: "body.docs.msgs.0._id", Recorded: recID, Value: liveID}},
				},
				trails: map[string]learn.Trail{
					"worker-s3-trail": {Test: "test-cluster", Mocks: []string{"mock-cluster-insert"}},
				},
			},
		}
		liveRaw := rawHTTP("GET", host, "/keploy-k8s-mocks/?list-type=2&prefix=keployio%2Fproxy-checkpoints%2F"+liveID+"%2F", nil, "")
		r := missReportWithCtx(t, context.Background(), db, addr, liveRaw, models.OutgoingOptions{})
		if !r.Background || len(r.BackgroundBound) != 1 || r.BackgroundBound[0].BoundTest != "test-cluster" {
			t.Fatalf("embedded whole binding got Background=%v bound=%+v; want Background=true BoundTest=test-cluster", r.Background, r.BackgroundBound)
		}
	})

	t.Run("ambiguous whole binding is rejected", func(t *testing.T) {
		db := &bgTestDb{
			mockMemDb: &mockMemDb{},
			recs:      []models.BackgroundRecording{{Mock: rec}},
			bound: bgTestBoundValues{
				ended: map[string][]variables.Binding{
					"test-cluster": {
						{Name: "clusterIdA", Mock: "mock-cluster-insert", Place: "body.docs.msgs.0._id", Recorded: recID, Value: liveID},
						{Name: "clusterIdB", Mock: "mock-cluster-insert", Place: "body.docs.msgs.0.other", Recorded: recID, Value: "69f999999999999999999999"},
					},
				},
				trails: map[string]learn.Trail{
					"worker-s3-trail": {Test: "test-cluster", Mocks: []string{"mock-cluster-insert"}},
				},
			},
		}
		liveRaw := rawHTTP("GET", host, "/keploy-k8s-mocks/?list-type=2&prefix=keployio%2Fproxy-checkpoints%2F"+liveID+"%2F", nil, "")
		r := missReportWithCtx(t, context.Background(), db, addr, liveRaw, models.OutgoingOptions{})
		if r.Background || !r.CountsAgainstTest() {
			t.Fatalf("ambiguous embedded whole binding got Background=%v; want false", r.Background)
		}
	})

	t.Run("extra differing word outside bound ID is rejected", func(t *testing.T) {
		db := &bgTestDb{
			mockMemDb: &mockMemDb{},
			recs:      []models.BackgroundRecording{{Mock: rec}},
			bound: bgTestBoundValues{
				ended: map[string][]variables.Binding{
					"test-cluster": {{Name: "clusterId", Mock: "mock-cluster-insert", Place: "body.docs.msgs.0._id", Recorded: recID, Value: liveID}},
				},
				trails: map[string]learn.Trail{
					"worker-s3-trail": {Test: "test-cluster", Mocks: []string{"mock-cluster-insert"}},
				},
			},
		}
		liveRaw := rawHTTP("GET", host, "/keploy-k8s-mocks/?list-type=2&prefix=otherorg%2Fproxy-checkpoints%2F"+liveID+"%2F", nil, "")
		r := missReportWithCtx(t, context.Background(), db, addr, liveRaw, models.OutgoingOptions{})
		if r.Background || !r.CountsAgainstTest() {
			t.Fatalf("extra differing word got Background=%v; want false", r.Background)
		}
	})
}
