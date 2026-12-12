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

	t.Run("refusing trailing recording never crosses into plain pool recording", func(t *testing.T) {
		const (
			recPoolNoise  = "69f0aaaa1111222233334444"
			livePoolNoise = "69f1bbbb5555666677778888"
		)
		tracker := learn.NewTracker()
		tracker.NewSet()
		ctx := learn.WithTracker(context.Background(), tracker)
		h, n, opts := learnAmbient()
		opts.LearnPool = true

		mA := makeSender(senderA, 1*time.Second, recA)
		mTrailA := s3LearnMock(trailA, 5*time.Second, host, "org.example/checkpoints/"+recA+"/")
		mPoolPlain := s3LearnMock("mock-pool-plain", 6*time.Second, host, "org.example/checkpoints/"+recPoolNoise+"/")

		tracker.Begin()
		dbA := &learnDb{perTest: []*models.Mock{mA}, observe: tracker.ServedMock}
		if got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://api.test/clusters", `{"id":"`+liveA+`"}`), dbA, n, opts); err != nil || got == nil {
			t.Fatalf("test-A sender failed: got=%v miss=%+v err=%v", got, miss, err)
		}
		tracker.End()

		// In the gap after test A, mTrailA (trailed) precedes mPoolPlain (plain pool).
		// Live call carries an unseen ID (KindNoise for mPoolPlain, refused by mTrailA);
		// httpTiedAfter must keep trailed recordings separate from plain pool recordings.
		base := &learnDb{
			mockMemDb: mockMemDb{mocks: []*models.Mock{mTrailA, mPoolPlain}},
			observe:   tracker.ServedMock,
		}
		db := &trailLearnDb{
			learnDb: base,
			trails: map[string]learn.Trail{
				trailA: {Test: testA, Mocks: []string{senderA}},
			},
			bgNames:  map[string]bool{trailA: true},
			bgRules:  true,
			allMocks: []*models.Mock{mA, mTrailA, mPoolPlain},
		}
		liveCall := liveReq("GET", "http://"+host+"/artifact-bucket/?list-type=2&prefix=org.example/checkpoints/"+livePoolNoise+"/", "")
		got, miss, err := h.learnMatch(ctx, liveCall, db, n, opts)
		if err != nil {
			t.Fatalf("learnMatch err: %v", err)
		}
		if got != nil || miss == nil || miss.closest == nil || miss.closest.Name != trailA {
			t.Fatalf("trailed refusal unexpectedly crossed into plain pool: got=%v miss=%+v", got, miss)
		}
	})

	t.Run("open test refusing own recording ahead of earlier trailing recording pairs with trail", func(t *testing.T) {
		tracker := learn.NewTracker()
		tracker.NewSet()
		ctx := learn.WithTracker(context.Background(), tracker)
		h, n, opts := learnAmbient()

		mA := makeSender(senderA, 1*time.Second, recA)
		mListB := learnRecorded("mock-list-b", 3*time.Second, "GET", "http://api.test/clusters", "", nil, `{"ids":["`+recB+`"]}`)
		mOwnB := s3LearnMock("mock-own-b", 4*time.Second, host, "org.example/checkpoints/"+recB+"/")
		mTrailA := s3LearnMock(trailA, 5*time.Second, host, "org.example/checkpoints/"+recA+"/")

		tracker.Begin()
		dbA := &learnDb{perTest: []*models.Mock{mA}, observe: tracker.ServedMock}
		if got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://api.test/clusters", `{"id":"`+liveA+`"}`), dbA, n, opts); err != nil || got == nil {
			t.Fatalf("test-A sender failed: got=%v miss=%+v err=%v", got, miss, err)
		}
		tracker.End()

		tracker.Begin()
		base := &learnDb{
			perTest:   []*models.Mock{mListB, mOwnB},
			mockMemDb: mockMemDb{mocks: []*models.Mock{mTrailA}},
			observe:   tracker.ServedMock,
		}
		db := &trailLearnDb{
			learnDb: base,
			trails: map[string]learn.Trail{
				trailA: {Test: testA, Mocks: []string{senderA}},
			},
			bgNames:  map[string]bool{trailA: true},
			bgRules:  true,
			allMocks: []*models.Mock{mA, mListB, mOwnB, mTrailA},
		}
		if got, miss, err := h.learnMatch(ctx, liveReq("GET", "http://api.test/clusters", ""), db, n, opts); err != nil || got == nil {
			t.Fatalf("test-B list failed: got=%v miss=%+v err=%v", got, miss, err)
		}

		// Test A's trailing cleanup arrives while test B has an unspent own mock of
		// the same shape (mOwnB refuses liveA because recB appeared unchanged in mListB).
		liveCall := liveReq("GET", "http://"+host+"/artifact-bucket/?list-type=2&prefix=org.example/checkpoints/"+liveA+"/", "")
		got, miss, err := h.learnMatch(ctx, liveCall, db, n, opts)
		if err != nil {
			t.Fatalf("learnMatch err: %v", err)
		}
		if !provenswitch.On() {
			if got != nil || miss == nil {
				t.Fatalf("without proven switch expected fail-closed in later test window, got=%v miss=%+v", got, miss)
			}
			return
		}
		if got == nil || got.Name != trailA {
			t.Fatalf("got=%v miss=%+v; want %s", got, miss, trailA)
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

	// Own recordings must never cross into plain pool recordings via httpTiedAfter:
	// when an unspent own recording refuses and a plain pool recording whose drift
	// is learnable noise (KindNoise, which learnPlan allows on pool mocks) sits in
	// the pool, learnMatch must still fail closed instead of pairing the pool mock.
	t.Run("never crosses into plain pool recording when own refuses", func(t *testing.T) {
		const (
			recPoolNoise  = "69f0aaaa1111222233334444"
			livePoolNoise = "69f1bbbb5555666677778888"
		)
		tr2 := learn.NewTracker()
		tr2.NewSet()
		ctx2 := learn.WithTracker(context.Background(), tr2)
		h2, n2, opts2 := learnAmbient()
		opts2.LearnPool = true

		mList2 := learnRecorded("mock-list-2", 1*time.Second, "GET", "http://api.test/v1/tokens", "", nil, `{"keys":["`+staticID+`"]}`)
		mOwnStatic := learnRecorded("mock-own-static", 3*time.Second, "GET", "http://api.test/v1/tokens/"+staticID, "", nil, `{"id":"`+staticID+`"}`)
		mPoolNoise := learnRecorded("mock-pool-noise", 4*time.Second, "GET", "http://api.test/v1/tokens/"+recPoolNoise, "", nil, `{"id":"`+recPoolNoise+`"}`)

		tr2.Begin()
		db2 := &learnDb{
			perTest:   []*models.Mock{mList2, mOwnStatic},
			mockMemDb: mockMemDb{mocks: []*models.Mock{mPoolNoise}},
			observe:   tr2.ServedMock,
		}
		if got, miss, err := h2.learnMatch(ctx2, liveReq("GET", "http://api.test/v1/tokens", ""), db2, n2, opts2); err != nil || got == nil {
			t.Fatalf("list failed: got=%v miss=%+v err=%v", got, miss, err)
		}
		got, miss, err := h2.learnMatch(ctx2, liveReq("GET", "http://api.test/v1/tokens/"+livePoolNoise, ""), db2, n2, opts2)
		if err != nil {
			t.Fatalf("learnMatch err: %v", err)
		}
		if got != nil || miss == nil {
			t.Fatalf("own refusal unexpectedly crossed into pool recording: got=%v miss=%+v", got, miss)
		}
	})

	// Own recordings with a different drift set must never be tried via
	// httpTiedAfter: when the closer recording (1 drift, url.query.a) refuses,
	// a same-key own recording that drifts in a different/wider set of places
	// (2 drifts, url.query.a and url.query.b) must not be tried even if both
	// of its drifts would otherwise be learnable variables.
	t.Run("never tries own recording with a different drift set", func(t *testing.T) {
		const (
			recOther  = "69f0cccc1111222233334444"
			liveOther = "69f1dddd5555666677778888"
		)
		tr3 := learn.NewTracker()
		tr3.NewSet()
		ctx3 := learn.WithTracker(context.Background(), tr3)
		h3, n3, opts3 := learnAmbient()

		mList3 := learnRecorded("mock-list-3", 1*time.Second, "GET", "http://api.test/v1/tokens", "", nil, `{"keys":["`+staticID+`"]}`)
		mCreateA := learnRecorded("mock-create-a", 2*time.Second, "POST", "http://api.test/v1/tokens", `{"id":"`+recFresh+`"}`, nil, `{"ok":true}`)
		mCreateB := learnRecorded("mock-create-b", 3*time.Second, "POST", "http://api.test/v1/other", `{"id":"`+recOther+`"}`, nil, `{"ok":true}`)
		// 1 drift against live: url.query.a (staticID -> liveFresh, refused because staticID stayed unchanged in mList3).
		mOneDrift := learnRecorded("mock-one-drift", 4*time.Second, "GET", "http://api.test/v1/tokens?a="+staticID+"&b="+liveOther, "", nil, `{"id":"`+staticID+`"}`)
		// 2 drifts against live: url.query.a (recFresh -> liveFresh) and url.query.b (recOther -> liveOther).
		mTwoDrifts := learnRecorded("mock-two-drifts", 5*time.Second, "GET", "http://api.test/v1/tokens?a="+recFresh+"&b="+recOther, "", nil, `{"id":"`+recFresh+`"}`)

		tr3.Begin()
		db3 := &learnDb{
			perTest: []*models.Mock{mList3, mCreateA, mCreateB, mOneDrift, mTwoDrifts},
			observe: tr3.ServedMock,
		}
		if got, miss, err := h3.learnMatch(ctx3, liveReq("GET", "http://api.test/v1/tokens", ""), db3, n3, opts3); err != nil || got == nil {
			t.Fatalf("list failed: got=%v miss=%+v err=%v", got, miss, err)
		}
		if got, miss, err := h3.learnMatch(ctx3, liveReq("POST", "http://api.test/v1/tokens", `{"id":"`+liveFresh+`"}`), db3, n3, opts3); err != nil || got == nil {
			t.Fatalf("createA failed: got=%v miss=%+v err=%v", got, miss, err)
		}
		if got, miss, err := h3.learnMatch(ctx3, liveReq("POST", "http://api.test/v1/other", `{"id":"`+liveOther+`"}`), db3, n3, opts3); err != nil || got == nil {
			t.Fatalf("createB failed: got=%v miss=%+v err=%v", got, miss, err)
		}
		got, miss, err := h3.learnMatch(ctx3, liveReq("GET", "http://api.test/v1/tokens?a="+liveFresh+"&b="+liveOther, ""), db3, n3, opts3)
		if err != nil {
			t.Fatalf("learnMatch err: %v", err)
		}
		if got != nil || miss == nil {
			t.Fatalf("own refusal unexpectedly tried recording with different drift set: got=%v miss=%+v", got, miss)
		}
	})
}

type trailFullRoundDb struct {
	*fullRoundTestDb
	trails map[string]learn.Trail
}

func (d *trailFullRoundDb) TrailOf(mock string) learn.Trail { return d.trails[mock] }

// TestFullRoundExactMatch_FallsBackWhenPoolGroupHasTrailingMock verifies that
// tryExactLearnMatch falls back to the full round path whenever any recording
// in poolGroup carries a trail, even when firstMatch itself is a non-trailing
// pool mock (e.g. a trailing background mock preceded a plain pool mock of the
// same shape).
func TestFullRoundExactMatch_FallsBackWhenPoolGroupHasTrailingMock(t *testing.T) {
	h, n, _ := learnOn(t)
	verifyOff(t)
	opts := models.OutgoingOptions{Learn: true, LearnPool: true}

	mTrail := learnRecorded("pool-trail-0", 1*time.Second, "GET", "/shared-item", "", nil, `{"v":"trail"}`)
	mTrail.TestModeInfo.Lifetime = models.LifetimeSession
	mPlain := learnRecorded("pool-plain-1", 2*time.Second, "GET", "/shared-item", "", nil, `{"v":"plain"}`)
	mPlain.TestModeInfo.Lifetime = models.LifetimeSession
	base := newFullRoundTestDb("T1", nil, nil, []*models.Mock{mTrail, mPlain})
	base.bgPool = map[string]struct{}{mTrail.Name: {}}
	db := &trailFullRoundDb{
		fullRoundTestDb: base,
		trails: map[string]learn.Trail{
			mTrail.Name: {Test: "test-prev", Mocks: []string{"mock-prev"}},
		},
	}

	tr := learn.NewTracker()
	tr.Begin()
	ctx := learn.WithTracker(context.Background(), tr)

	snaps0 := base.snaps
	served, miss, err := h.learnMatch(ctx, live("GET", "/shared-item", "", nil), db, n, opts)
	if err != nil || miss != nil || served == nil {
		t.Fatalf("learnMatch: served=%v miss=%+v err=%v", served, miss, err)
	}
	if base.snaps == snaps0 {
		t.Fatal("tryExactLearnMatch served fast-path pool match without falling back when poolGroup contained a trailing mock")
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
	valid := s3LearnMock("mock-s3", time.Second, "storage.example.test:9000", "orgexample/checkpoints/"+clusterID+"/")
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

	asyncMock := valid.DeepCopy()
	asyncMock.Spec.Async = &models.AsyncMeta{}
	if ok, why := fn(asyncMock); ok || !strings.Contains(why, "async") {
		t.Fatalf("followsVariables(async) = (%v, %q); want false naming async", ok, why)
	}

	t.Run("word-level variable inside clock leaf refused under proven switch", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		const recAt = "2026-12-05T12:00:00Z"
		base := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
		wordConflict := varMock("mock-clock-word", "POST", "http://store/events", `{"ts":"`+recAt+`"}`, 200, `{"ok":true}`, models.MockVariables{
			"tsVar": {Recorded: "2026", Bind: "body.ts#0"},
		})
		wordConflict.Spec.Clocks = map[string]models.ClockOffset{
			"body.ts": {Res: time.Second},
		}
		if ok, why := fn(wordConflict); ok || !strings.Contains(why, "learned both as variable tsVar") {
			t.Fatalf("followsVariables(word clock conflict) = (%v, %q); want false naming clock conflict", ok, why)
		}
		liveCall := liveReq("POST", "/events", `{"ts":"2026-12-05T12:00:01Z"}`)
		liveCall.arrived = base.Add(2 * time.Second)
		matched, _, diag := matchVarIn(t, clockConn(true, base), newHTTP(), &varDb{perTest: []*models.Mock{at(wordConflict, 1)}}, liveCall)
		wantProblem(t, matched, diag, "learned both as variable tsVar")
	})

	t.Run("whole-leaf clock+variable served under proven switch", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		const recAt = "2026-12-05T12:00:00Z"
		base := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
		wholeClock := varMock("mock-clock-whole", "POST", "http://store/events", `{"ts":"`+recAt+`"}`, 200, `{"ok":true}`, models.MockVariables{
			"tsVar": {Recorded: recAt, Bind: "body.ts"},
		})
		wholeClock.Spec.Clocks = map[string]models.ClockOffset{
			"body.ts": {Res: time.Second},
		}
		if ok, why := fn(wholeClock); !ok || why != "" {
			t.Fatalf("followsVariables(whole-leaf clock+variable) = (%v, %q); want (true, \"\")", ok, why)
		}
		liveCall := liveReq("POST", "/events", `{"ts":"2026-12-05T12:00:01Z"}`)
		liveCall.arrived = base.Add(2 * time.Second)
		matched, _, diag := matchVarIn(t, clockConn(true, base), newHTTP(), &varDb{perTest: []*models.Mock{at(wholeClock, 1)}}, liveCall)
		if !matched {
			t.Fatalf("fitVariablesIn(whole-leaf clock+variable in window) refused: %+v", diag)
		}
	})
}

// TestHTTPBackgroundMark_WholeBindingEmbeddedInCompositePrefix verifies that
// bgWordsBoundTo matches a whole-value non-clock binding (e.g. a 24-hex
// ObjectID bound whole at body.docs.msgs.0._id) embedded at word boundaries
// inside a composite HTTP query value, and fails closed on ambiguity, separator
// mismatch, edge separators, or extra differing words.
func TestHTTPBackgroundMark_WholeBindingEmbeddedInCompositePrefix(t *testing.T) {
	const (
		host   = "storage.example.test:9000"
		recID  = "69f0abcd1234567890abcdef"
		liveID = "69f1fedcba0987654321fedc"
	)
	at := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
	rec := httpMockAt("worker-s3-trail", "GET", host, "/artifact-bucket/?list-type=2&prefix=org.example%2Fcheckpoints%2F"+recID+"%2F", nil, "", at)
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
		liveRaw := rawHTTP("GET", host, "/artifact-bucket/?list-type=2&prefix=org.example%2Fcheckpoints%2F"+liveID+"%2F", nil, "")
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
		liveRaw := rawHTTP("GET", host, "/artifact-bucket/?list-type=2&prefix=org.example%2Fcheckpoints%2F"+liveID+"%2F", nil, "")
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
		liveRaw := rawHTTP("GET", host, "/artifact-bucket/?list-type=2&prefix=otherorg%2Fcheckpoints%2F"+liveID+"%2F", nil, "")
		r := missReportWithCtx(t, context.Background(), db, addr, liveRaw, models.OutgoingOptions{})
		if r.Background || !r.CountsAgainstTest() {
			t.Fatalf("extra differing word got Background=%v; want false", r.Background)
		}
	})

	t.Run("multi-word whole binding rejects mismatched internal separator", func(t *testing.T) {
		held := []bgHeldBinding{{
			test: "test-cluster",
			Binding: variables.Binding{
				Name: "clusterId", Mock: "mock-cluster-insert", Place: "body.id",
				Recorded: "11111111-2222", Value: "aaaaaaaa-bbbb",
			},
		}}
		if _, ok := bgWordsBoundTo(held, "org/11111111/2222/end", "org/aaaaaaaa/bbbb/end"); ok {
			t.Fatal("bgWordsBoundTo matched multi-word whole binding across mismatched internal separators ('-' vs '/')")
		}
		if _, ok := bgWordsBoundTo(held, "org/11111111-2222/end", "org/aaaaaaaa-bbbb/end"); !ok {
			t.Fatal("bgWordsBoundTo rejected multi-word whole binding with matching internal separator")
		}
	})

	t.Run("multi-word whole binding rejects whole-level ambiguity with identical per-word values", func(t *testing.T) {
		// Both whole bindings expand to identical per-word pairs ("11111111"->"aaaaaaaa",
		// "2222"->"bbbb"), so only the whole-binding ambiguity check detects that
		// "11111111-2222" maps to two distinct live strings ("aaaaaaaa-bbbb" vs "aaaaaaaa_bbbb").
		held := []bgHeldBinding{
			{
				test: "test-cluster",
				Binding: variables.Binding{
					Name: "idA", Mock: "mock-1", Place: "body.a",
					Recorded: "11111111-2222", Value: "aaaaaaaa-bbbb",
				},
			},
			{
				test: "test-cluster",
				Binding: variables.Binding{
					Name: "idB", Mock: "mock-1", Place: "body.b",
					Recorded: "11111111-2222", Value: "aaaaaaaa_bbbb",
				},
			},
		}
		if _, ok := bgWordsBoundTo(held, "org/11111111-2222/end", "org/aaaaaaaa-bbbb/end"); ok {
			t.Fatal("bgWordsBoundTo accepted multi-word whole binding with ambiguous whole-value mappings")
		}
	})

	t.Run("whole binding with leading or trailing separator is rejected and does not poison valid bindings", func(t *testing.T) {
		held := []bgHeldBinding{{
			test: "test-cluster",
			Binding: variables.Binding{
				Name: "seg", Mock: "mock-1", Place: "body.path",
				Recorded: "/11111111/", Value: "/aaaaaaaa/",
			},
		}}
		if _, ok := bgWordsBoundTo(held, "org/11111111/end", "org/aaaaaaaa/end"); ok {
			t.Fatal("bgWordsBoundTo matched whole binding carrying leading/trailing separators")
		}
		// A coexisting edge-separator binding must be ignored before expanding
		// into lives[] so it cannot poison a valid whole binding's word lookup.
		coexist := []bgHeldBinding{
			{
				test: "test-cluster",
				Binding: variables.Binding{
					Name: "valid", Mock: "mock-1", Place: "body.id",
					Recorded: "11111111", Value: "aaaaaaaa",
				},
			},
			{
				test: "test-cluster",
				Binding: variables.Binding{
					Name: "edge", Mock: "mock-1", Place: "body.path",
					Recorded: "/11111111/", Value: "/bbbbbbbb/",
				},
			},
		}
		if _, ok := bgWordsBoundTo(coexist, "org/11111111/end", "org/aaaaaaaa/end"); !ok {
			t.Fatal("edge-separator whole binding poisoned valid whole binding in bgWordsBoundTo")
		}
	})
}

type trailRepeatDb struct {
	*mockMemDb
	trails     map[string]learn.Trail
	markedUsed []string
	kept       []string
}

func (d *trailRepeatDb) TrailOf(mock string) learn.Trail { return d.trails[mock] }

func (d *trailRepeatDb) MarkMockAsUsed(m models.Mock) bool {
	d.markedUsed = append(d.markedUsed, m.Name)
	return true
}

func (d *trailRepeatDb) KeepForRepeats(name string) {
	d.kept = append(d.kept, name)
}

// TestConsumeWith_TrailingConsumeCursorSaturateSingleConsumes verifies that a
// trailing worker recording with LifetimePerTest + ConsumeCursorSaturate +
// StatesLifetime always single-consumes (DeleteFilteredMock) even on the
// exact-body stateful replay path (statefulMocksKey + keepForRepeatsKey), and
// never takes the MarkMockAsUsed + KeepForRepeats path.
func TestConsumeWith_TrailingConsumeCursorSaturateSingleConsumes(t *testing.T) {
	h := newHTTP()
	m := learnRecorded("mock-trail-exact", time.Second, "GET", "http://api.test/cleanup/1", "", nil, `{"ok":true}`)
	m.Spec.Metadata = map[string]string{
		models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
	}
	m.TestModeInfo.Lifetime = models.LifetimePerTest
	m.TestModeInfo.Consume = models.ConsumeCursorSaturate
	m.TestModeInfo.LifetimeDerived = true

	base := &mockMemDb{deleteFilteredReturn: true}
	db := &trailRepeatDb{
		mockMemDb: base,
		trails: map[string]learn.Trail{
			m.Name: {Test: "test-a", Mocks: []string{"mock-sender-a"}},
		},
	}

	ctx := context.WithValue(context.Background(), statefulMocksKey{}, true)
	ctx = context.WithValue(ctx, keepForRepeatsKey{}, true)
	if ok := h.consumeWith(ctx, m, db, func(*models.MockSpec) {}); !ok {
		t.Fatal("consumeWith(trailing ConsumeCursorSaturate) = false; want true")
	}
	if len(db.markedUsed) != 0 || len(db.kept) != 0 {
		t.Fatalf("trailing recording entered MarkMockAsUsed/KeepForRepeats: marked=%v kept=%v; want single-consume via DeleteFilteredMock", db.markedUsed, db.kept)
	}
	if base.deletedFiltered == nil || base.deletedFiltered.Name != m.Name {
		t.Fatalf("DeleteFilteredMock got %v; want %s", base.deletedFiltered, m.Name)
	}
}

type trailElsewhereDb struct {
	*trailLearnDb
	winStart time.Time
	winEnd   time.Time
	testOf   map[time.Time]string
}

func (d *trailElsewhereDb) InTestWindow(t time.Time) bool {
	return !t.Before(d.winStart) && !t.After(d.winEnd)
}

func (d *trailElsewhereDb) InRecordedTestWindow(t time.Time) (bool, bool) {
	_, ok := d.testOf[t]
	return ok, true
}

func (d *trailElsewhereDb) SameRecordedTestWindow(a, b time.Time) (bool, bool) {
	ta, okA := d.testOf[a]
	tb, okB := d.testOf[b]
	return okA && okB && ta == tb, true
}

func (d *trailElsewhereDb) RecordedTestAt(t time.Time) string {
	return d.testOf[t]
}

func (d *trailElsewhereDb) BeforeTestWindow(t time.Time) (bool, bool) {
	if t.IsZero() {
		return false, false
	}
	return t.Before(d.winStart), true
}

// TestHTTPTiedAfter_OwnToTrailedChecksElsewhereForLaterTest verifies that when
// an unspent own recording refuses and httpTiedAfter considers a non-own
// trailing recording behind it, learnMatchIn enforces pool-side
// elsewhereCounts(false, ...) so a call that matches a later test's exact
// staged recording fails closed naming that later recording instead of pairing
// and learning noise onto the trailing mock.
func TestHTTPTiedAfter_OwnToTrailedChecksElsewhereForLaterTest(t *testing.T) {
	const (
		staticID = "69f000001111222233334444"
		recA     = "69f0abcd1234567890abcdef"
		liveC    = "69f199998888777766665555"
	)
	tracker := learn.NewTracker()
	tracker.NewSet()
	ctx := learn.WithTracker(context.Background(), tracker)
	h, n, opts := learnAmbient()
	opts.LearnPool = true

	mListB := learnRecorded("mock-list-b", 10*time.Second, "GET", "http://api.test/v1/tokens", "", nil, `{"keys":["`+staticID+`"]}`)
	mOwnB := learnRecorded("mock-own-b", 11*time.Second, "GET", "http://api.test/v1/tokens/"+staticID, "", nil, `{"id":"`+staticID+`"}`)
	mTrailA := learnRecorded("mock-trail-a", 5*time.Second, "GET", "http://api.test/v1/tokens/"+recA, "", nil, `{"id":"`+recA+`"}`)
	mLaterC := learnRecorded("mock-later-c", 20*time.Second, "GET", "http://api.test/v1/tokens/"+liveC, "", nil, `{"id":"`+liveC+`"}`)

	tracker.Begin()
	base := &learnDb{
		perTest:   []*models.Mock{mListB, mOwnB},
		mockMemDb: mockMemDb{mocks: []*models.Mock{mTrailA}},
		staged:    []*models.Mock{mListB, mOwnB, mTrailA, mLaterC},
		observe:   tracker.ServedMock,
	}
	db := &trailElsewhereDb{
		trailLearnDb: &trailLearnDb{
			learnDb: base,
			trails: map[string]learn.Trail{
				mTrailA.Name: {Test: "test-a", Mocks: []string{"mock-sender-a"}},
			},
			bgNames: map[string]bool{mTrailA.Name: true},
		},
		winStart: mListB.Spec.ReqTimestampMock,
		winEnd:   mOwnB.Spec.ReqTimestampMock.Add(2 * time.Second),
		testOf: map[time.Time]string{
			mListB.Spec.ReqTimestampMock:  "test-b",
			mOwnB.Spec.ReqTimestampMock:   "test-b",
			mLaterC.Spec.ReqTimestampMock: "test-c",
		},
	}

	if got, miss, err := h.learnMatch(ctx, liveReq("GET", "http://api.test/v1/tokens", ""), db, n, opts); err != nil || got == nil {
		t.Fatalf("list failed: got=%v miss=%+v err=%v", got, miss, err)
	}
	got, miss, err := h.learnMatch(ctx, liveReq("GET", "http://api.test/v1/tokens/"+liveC, ""), db, n, opts)
	if err != nil {
		t.Fatalf("learnMatch err: %v", err)
	}
	if got != nil || miss == nil {
		t.Fatalf("own->trailed fallback paired call matching later test recording: got=%v miss=%+v", got, miss)
	}
	if !strings.Contains(miss.res.Why, mLaterC.Name) {
		t.Fatalf("miss reason %q does not name later test recording %s", miss.res.Why, mLaterC.Name)
	}
	if len(base.pooled) != 0 {
		t.Fatalf("trailing mock unexpectedly learned noise: pooled=%d", len(base.pooled))
	}
}
