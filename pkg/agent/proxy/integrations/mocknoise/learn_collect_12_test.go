package mocknoise

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestCollectForLearn_27e28ec9_S1S2S3 verifies all three blocking
// findings from prior revision under
//   - S1(c): trailing maybeSameInnerEnvWords whole-body masks (body.payload.*,
//     body.payload, payload, body.value.*, body.bins, Kafka+payload.*) fail
//     closed (complete=false) instead of erasing a recording from valOwners.
//   - S2(c): stripCollectPathEnvelope strips leading maybeSameInnerEnvWords
//     even when only list/numeric indices follow (body.payload.0 vs 0.1 ->
//     strictly inside, complete=false).
//   - S3(d): marshalBoundedJSON pre-bounds exact JSON encoded size (including
//     6x control-char escaping and 4/3x []byte base64) BEFORE invoking
//     json.Encoder.Encode so oversized decoded payloads never allocate >MaxBodyBytes.
func TestCollectForLearn_27e28ec9_S1S2S3(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "t2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
	})

	t.Run("S1_InnerEnvWholeBodyMasksFailClosed", func(t *testing.T) {
		wholeKeys := []string{
			"body.payload.*",
			"body.payload",
			"payload",
			"body.value.*",
			"body.bins",
			"topics[0].partitions[0].records[0].value.payload.*",
		}
		for _, wk := range wholeKeys {
			m1 := makeCollectTestMock("m1-t1", `{"cust_id":"cust-from-t1","order":"ord-1"}`, t0.Add(12*time.Second), models.LifetimePerTest)
			m1.Spec.Metadata = map[string]string{"test_case": "t1"}
			m1.Spec.ReqBodyNoise = map[string][]string{wk: {}}

			m2 := makeCollectTestMock("m2-t2", `{"cust_id":"cust-from-t1","order":"ord-2"}`, t0.Add(32*time.Second), models.LifetimePerTest)
			m2.Spec.Metadata = map[string]string{"test_case": "t2"}

			_, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
				Kind:            models.HTTP,
				Scope:           ScopeOpenTest,
				ShapeKey:        "POST:/items",
				WindowSchedule:  sched,
				CurrentTestCase: "t2",
				CurrentStart:    t0.Add(30 * time.Second),
				CurrentEnd:      t0.Add(40 * time.Second),
				FirstTestStart:  t0.Add(10 * time.Second),
				Source:          sliceCollectSource([]*models.Mock{m1, m2}, true, nil),
				ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
				Fields:          simpleJSONCollectFields,
			})
			if ok {
				t.Fatalf("S1: inner-env whole-body ReqBodyNoise key %q must fail closed (complete=false)", wk)
			}
			if k, comp := known("m2-t2", "cust-from-t1"); k || comp {
				t.Fatalf("S1: key %q must drop valOwners; got k=%v comp=%v", wk, k, comp)
			}
		}

		// Happy path (T1): valid named PII + matching m.Noise -> complete=true.
		mGood := makeCollectTestMock("m-good-pii", `{"email":"alice@fake.example","cust":"c1"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mGood.Spec.Metadata = map[string]string{
			"test_case":          "t1",
			"keployPII":          "v1:k",
			PIIFieldsMetadataKey: "email: body.email",
		}
		mGood.Noise = []string{"^alice@fake.example$"}
		_, knownGood, okGood := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mGood}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:          simpleJSONCollectFields,
		})
		if !okGood {
			t.Fatalf("T1 happy path: valid named PII + matching m.Noise must stay complete=true")
		}
		if k, comp := knownGood("other", "c1"); !k || !comp {
			t.Fatalf("T1 happy path: clear sibling c1 must be in valOwners; got k=%v comp=%v", k, comp)
		}
		if k, comp := knownGood("other", "alice@fake.example"); k || !comp {
			t.Fatalf("T1 happy path: masked email must NOT enter valOwners; got k=%v comp=%v", k, comp)
		}
	})

	t.Run("S2_InnerEnvPlusDigits_IsPlaceStrictlyInside", func(t *testing.T) {
		if !isPlaceStrictlyInside("body.payload.0", "0.1") {
			t.Fatalf("S2: 0.1 must be strictly inside body.payload.0")
		}
		if !isPlaceStrictlyInside("body.payload[0]", "0.1") {
			t.Fatalf("S2: 0.1 must be strictly inside body.payload[0]")
		}
		m1 := makeCollectTestMock("m1-t1", `{"0":"cust-from-t1","1":"secret"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		m1.Spec.Metadata = map[string]string{"test_case": "t1"}
		m1.Spec.ReqBodyNoise = map[string][]string{"0.1": {}}
		_, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{m1}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields: func(m *models.Mock, emit func(path, val string)) ([]byte, *JSONBody, bool, bool) {
				emit("body.payload.0", "cust-from-t1\x00secret")
				return []byte(m.Spec.HTTPReq.Body), nil, false, true
			},
		})
		if ok {
			t.Fatalf("S2 e2e: unsplit body.payload.0 with mask 0.1 must fail closed (complete=false)")
		}
		if k, comp := known("other", "cust-from-t1"); k || comp {
			t.Fatalf("S2 e2e: valOwners must be dropped; got k=%v comp=%v", k, comp)
		}
	})

	t.Run("S3_PreBoundedJSONEncodingNoHugeAllocBeforeReject", func(t *testing.T) {
		bigNUL := map[string]any{"k": strings.Repeat("\x00", 200000)}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		out, ok := marshalBoundedJSON(bigNUL, 1024)
		runtime.ReadMemStats(&after)
		if ok || out != nil {
			t.Fatalf("S3: 200k NUL payload must be rejected for maxBytes=1024")
		}
		allocDelta := after.TotalAlloc - before.TotalAlloc
		if allocDelta > 64*1024 {
			t.Fatalf("S3: marshalBoundedJSON allocated %d bytes (>64 KiB) before rejecting 6x expanded payload", allocDelta)
		}

		bigBin := map[string]any{"b": make([]byte, 200000)}
		runtime.ReadMemStats(&before)
		outB, okB := marshalBoundedJSON(bigBin, 1024)
		runtime.ReadMemStats(&after)
		if okB || outB != nil {
			t.Fatalf("S3: 200k []byte payload must be rejected for maxBytes=1024")
		}
		allocDeltaB := after.TotalAlloc - before.TotalAlloc
		if allocDeltaB > 64*1024 {
			t.Fatalf("S3: marshalBoundedJSON allocated %d bytes (>64 KiB) before rejecting []byte payload", allocDeltaB)
		}
	})

	t.Run("LearnSetCache_FirstCallerCancels_199PeersWaitAndSucceed", func(t *testing.T) {
		mOwn := makeCollectTestMock("m-cl-own", `{"region":"frankfurt","tier":"gold"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mOwn.Spec.Metadata = map[string]string{"test_case": "t1"}
		mOther := makeCollectTestMock("m-cl-other", `{"region":"berlin","tier":"gold"}`, t0.Add(32*time.Second), models.LifetimePerTest)
		mOther.Spec.Metadata = map[string]string{"test_case": "t2"}

		cache := NewLearnCollectCache()
		var scans atomic.Int32
		leaderEntered := make(chan struct{})
		releaseLoad := make(chan struct{})

		loader := func(loadCtx context.Context) ([]*models.Mock, bool, error) {
			if scans.Add(1) == 1 {
				close(leaderEntered)
				<-releaseLoad
			}
			if loadCtx != nil && loadCtx.Err() != nil {
				return nil, false, loadCtx.Err()
			}
			return []*models.Mock{mOwn, mOther}, true, nil
		}

		ctx0, cancel0 := context.WithCancel(context.Background())
		var leaderDone sync.WaitGroup
		leaderDone.Add(1)
		var leaderOK bool
		go func() {
			defer leaderDone.Done()
			_, _, leaderOK = CollectForLearnWithKnown(LearnCollectRequest{
				Ctx:             ctx0,
				Cache:           cache,
				SetGen:          1,
				Kind:            models.HTTP,
				CacheNamespace:  "http-cancel-test",
				Scope:           ScopeOpenTest,
				ShapeKey:        "POST:/items",
				WindowSchedule:  sched,
				CurrentTestCase: "t1",
				CurrentStart:    t0.Add(10 * time.Second),
				CurrentEnd:      t0.Add(20 * time.Second),
				FirstTestStart:  t0.Add(10 * time.Second),
				Loader:          loader,
				ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
				Fields:          simpleJSONCollectFields,
			})
		}()

		<-leaderEntered

		const peers = 199
		var peerOK atomic.Int32
		var peersWG sync.WaitGroup
		peersWG.Add(peers)
		for i := 0; i < peers; i++ {
			go func() {
				defer peersWG.Done()
				recs, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
					Ctx:             context.Background(),
					Cache:           cache,
					SetGen:          1,
					Kind:            models.HTTP,
					CacheNamespace:  "http-cancel-test",
					Scope:           ScopeOpenTest,
					ShapeKey:        "POST:/items",
					WindowSchedule:  sched,
					CurrentTestCase: "t1",
					CurrentStart:    t0.Add(10 * time.Second),
					CurrentEnd:      t0.Add(20 * time.Second),
					FirstTestStart:  t0.Add(10 * time.Second),
					Loader:          loader,
					ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
					Fields:          simpleJSONCollectFields,
				})
				if ok && len(recs) == 2 {
					if k, comp := known("m-cl-own", "berlin"); k && comp {
						peerOK.Add(1)
					}
				}
			}()
		}

		// Cancel caller 0 while the singleflight load is still blocked.
		cancel0()
		leaderDone.Wait()
		if leaderOK {
			t.Fatalf("cancelled leader caller 0 must return complete=false")
		}

		// Unblock the detached LearnSetCache load: all 199 peers must succeed with 1 scan.
		close(releaseLoad)
		peersWG.Wait()
		if got := peerOK.Load(); got != peers {
			t.Fatalf("expected %d/%d waiting peers to succeed after leader cancel; got %d (scans=%d)", peers, peers, got, scans.Load())
		}
		if gotScans := scans.Load(); gotScans != 1 {
			t.Fatalf("expected exactly 1 singleflight scan across 200 callers; got %d", gotScans)
		}
	})
}
