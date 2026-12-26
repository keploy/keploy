package http

import (
	"bytes"
	"context"
	nethttp "net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func TestHuntF2_KeptForOwnLogin_PreservesBobWriteAfterAnnCrossServe(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	h := New(zap.NewNop()).(*HTTP)

	const tokAnn = "Bearer ann-token-111111111111"
	const tokBob = "Bearer bob-token-222222222222"

	mBob := makeSoleOwnWritePostMock("bob-write-1", "/v1/items", "note", "N-bob", t0)
	mBob.Spec.HTTPReq.Header["Authorization"] = tokBob
	mBob.Spec.HTTPReq.Body = `{"item":"note"}`
	mBob.Spec.HTTPResp.Body = `{"saved":"bob-1"}`

	db := &soleOwnWriteTestMockDb{
		filtered: []*models.Mock{mBob},
		allMocks: []*models.Mock{mBob},
		openTest: "tc-2",
		ownNames: map[string]bool{"bob-write-1": true},
	}

	makeReq := func(tok string) *req {
		r, err := nethttp.NewRequest(nethttp.MethodPost, "http://127.0.0.1:8097/v1/items", bytes.NewReader([]byte(`{"item":"note"}`)))
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		r.Host = "127.0.0.1:8097"
		r.Header.Set("Host", "127.0.0.1:8097")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", tok)
		return &req{
			method: nethttp.MethodPost,
			url:    r.URL,
			header: r.Header,
			body:   []byte(`{"item":"note"}`),
		}
	}

	ctx := context.WithValue(context.Background(), ownedKey{}, func(m *models.Mock) bool { return m != nil && m.Name == "bob-write-1" })

	// 1. Ann's late write arrives inside bob's test before bob is seen live:
	// cross-serves bob-write-1, calls MarkMockAsUsed (removing from filtered),
	// and retains a copy in keptForOwnLogin for bob.
	reqAnn := makeReq(tokAnn)
	nAnn := h.newStrictNoiseFor(ctx, reqAnn, nil, nil, nil).withSources(db)
	pool1, _ := db.GetFilteredMocks()
	servedAnn, diagAnn, retryAnn, errAnn := h.strictServeKnown(ctx, reqAnn, pool1, pool1, db, nAnn, true, false, false, true)
	if errAnn != nil || retryAnn || diagAnn != nil || servedAnn == nil || servedAnn.Name != "bob-write-1" {
		t.Fatalf("ann cross-serve failed: served=%v diag=%v retry=%v err=%v", servedAnn, diagAnn, retryAnn, errAnn)
	}
	if !db.consumed["bob-write-1"] {
		t.Fatalf("expected MarkMockAsUsed to record bob-write-1 used for prune/verdict")
	}

	// 2. Ann's extra 2nd write must refuse (neither in filtered nor matching keptForOwnLogin).
	pool2, _ := db.GetFilteredMocks()
	if len(pool2) != 0 {
		t.Fatalf("expected filtered pool empty after MarkMockAsUsed, got %d", len(pool2))
	}
	servedAnn2, _, _, errAnn2 := h.strictServeKnown(ctx, reqAnn, pool2, pool2, db, nAnn, true, false, false, true)
	if errAnn2 != nil || servedAnn2 != nil {
		t.Fatalf("ann 2nd write must refuse, got served=%v err=%v", servedAnn2, errAnn2)
	}

	// 3. Bob's own write arrives later in the same open test: MUST STILL BE SERVED!
	reqBob := makeReq(tokBob)
	nBob := h.newStrictNoiseFor(ctx, reqBob, nil, nil, nil).withSources(db)
	servedBob, diagBob, retryBob, errBob := h.strictServeKnown(ctx, reqBob, pool2, pool2, db, nBob, true, false, false, true)
	if errBob != nil || retryBob || diagBob != nil || servedBob == nil || servedBob.Name != "bob-write-1" {
		t.Fatalf("bob own write must still be served after ann cross-serve, got served=%v diag=%v retry=%v err=%v", servedBob, diagBob, retryBob, errBob)
	}

	// 4. Bob's extra 2nd write must refuse (keptForOwnLogin was consumed once).
	servedBob2, _, _, errBob2 := h.strictServeKnown(ctx, reqBob, pool2, pool2, db, nBob, true, false, false, true)
	if errBob2 != nil || servedBob2 != nil {
		t.Fatalf("bob 2nd extra write must refuse, got served=%v err=%v", servedBob2, errBob2)
	}
}

func TestOutsideRuleAPickForCall_UsedUpWriteWithOwnIDRefuses_PlainAndReadRepeat(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	h := New(zap.NewNop()).(*HTTP)

	t.Run("write_with_distinct_ids_refuses_once_exhausted", func(t *testing.T) {
		m1 := makeSoleOwnWritePostMock("pulse-1", "/v1/pulse", "a", "id-1", t0)
		m1.Spec.HTTPResp.Body = `{"id":"pulse-101"}`
		m2 := makeSoleOwnWritePostMock("pulse-2", "/v1/pulse", "b", "id-2", t0.Add(time.Second))
		m2.Spec.HTTPResp.Body = `{"id":"pulse-102"}`
		db := &soleOwnWriteTestMockDb{allMocks: []*models.Mock{m1, m2}}
		pool := []*models.Mock{m1, m2}

		if got := h.ruleAPickForCall(db, pool, false, nil); got == nil || got.Name != "pulse-1" {
			t.Fatalf("call 1: got %v, want pulse-1", got)
		}
		if got := h.ruleAPickForCall(db, pool, false, nil); got == nil || got.Name != "pulse-2" {
			t.Fatalf("call 2: got %v, want pulse-2", got)
		}
		if got := h.ruleAPickForCall(db, pool, false, nil); got != nil {
			t.Fatalf("call 3 (used-up write with distinct IDs) must refuse, got %q", got.Name)
		}
	})

	t.Run("write_with_plain_identical_receipts_continues_answering", func(t *testing.T) {
		m1 := makeSoleOwnWritePostMock("plain-1", "/v1/beat", "a", "ok", t0)
		m1.Spec.HTTPResp.StatusCode = nethttp.StatusAccepted
		m1.Spec.HTTPResp.Body = `{}`
		m2 := makeSoleOwnWritePostMock("plain-2", "/v1/beat", "b", "ok", t0.Add(time.Second))
		m2.Spec.HTTPResp.StatusCode = nethttp.StatusAccepted
		m2.Spec.HTTPResp.Body = `{}`
		db := &soleOwnWriteTestMockDb{allMocks: []*models.Mock{m1, m2}}
		pool := []*models.Mock{m1, m2}

		if got := h.ruleAPickForCall(db, pool, false, nil); got == nil || got.Name != "plain-1" {
			t.Fatalf("call 1: got %v, want plain-1", got)
		}
		if got := h.ruleAPickForCall(db, pool, false, nil); got == nil || got.Name != "plain-2" {
			t.Fatalf("call 2: got %v, want plain-2", got)
		}
		if got := h.ruleAPickForCall(db, pool, false, nil); got == nil || got.Name != "plain-2" {
			t.Fatalf("call 3 (identical plain receipts) must answer, got %v", got)
		}
	})

	t.Run("read_polling_repeats_last_1_2_2", func(t *testing.T) {
		m1 := makeSoleOwnWritePostMock("poll-1", "/v1/ready", "a", "loading", t0)
		m1.Spec.HTTPReq.Method = models.Method("GET")
		m1.Spec.HTTPResp.Body = `{"state":"loading"}`
		m2 := makeSoleOwnWritePostMock("poll-2", "/v1/ready", "b", "ready", t0.Add(time.Second))
		m2.Spec.HTTPReq.Method = models.Method("GET")
		m2.Spec.HTTPResp.Body = `{"state":"ready"}`
		db := &soleOwnWriteTestMockDb{allMocks: []*models.Mock{m1, m2}}
		pool := []*models.Mock{m1, m2}

		if got := h.ruleAPickForCall(db, pool, true, nil); got == nil || got.Name != "poll-1" {
			t.Fatalf("read 1: got %v, want poll-1", got)
		}
		if got := h.ruleAPickForCall(db, pool, true, nil); got == nil || got.Name != "poll-2" {
			t.Fatalf("read 2: got %v, want poll-2", got)
		}
		if got := h.ruleAPickForCall(db, pool, true, nil); got == nil || got.Name != "poll-2" {
			t.Fatalf("read 3 (polling repeat) must return poll-2, got %v", got)
		}
	})
}

func TestOneLoginCITracker_TryClaimForLiveLogin_AtomicWriteAndReadRepeat(t *testing.T) {
	tr := &oneLoginCITracker{}
	var wins atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if tr.tryClaimForLiveLogin("ci-key", "ship-1", false) {
				wins.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := wins.Load(); got != 1 {
		t.Fatalf("concurrent write claims for same mock: got %d wins, want exactly 1", got)
	}
	if !tr.tryClaimForLiveLogin("ci-key", "ship-2", false) {
		t.Fatal("second distinct write mock must claim cleanly")
	}
	if !tr.tryClaimForLiveLogin("ci-key", "read-1", true) || !tr.tryClaimForLiveLogin("ci-key", "read-1", true) {
		t.Fatal("read-only repeat claim must allow repeated serves")
	}
}
