package mocknoise

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

func TestCollectForLearn_R11_ResolveAndUniformProjectionAndL1T2T3(t *testing.T) {
	t0 := time.Date(2026, 12, 31, 1, 0, 0, 0, time.UTC)
	const wantBody = `{"answer":"real-order-payload-r11"}`
	wantDigest := sha256.Sum256([]byte(wantBody))
	origin := dynamicval.Options{
		IsKnownValueAt:       func(string, time.Time) bool { return false },
		IsKnownRecordedValue: func(string) bool { return false },
	}

	// S1 + T1: Resolve restores real unprojected mock (in-memory & spilled,
	// slot & SetCache & SetGen==0, exact Chosen & learned Chosen+StampedClone &
	// FinalGate, exact pointer identity), while ShapeOf/Fields/MatchLive see
	// request-only projected copies uniformly and Resolve runs only once for the winner.
	t.Run("S1_T1_ResolveRestoresRealResponseAndSpilledHydrator", func(t *testing.T) {
		type modeSpec struct {
			name    string
			setGen  uint64
			useExt  bool
			spilled bool
			learned bool
		}
		var modes []modeSpec
		for _, path := range []struct {
			label  string
			setGen uint64
			useExt bool
		}{
			{"Slot", 200, false},
			{"SetCache", 200, true},
			{"UncachedSetGen0", 0, false},
		} {
			for _, spilled := range []bool{false, true} {
				for _, learned := range []bool{false, true} {
					respKind := "InMemory"
					if spilled {
						respKind = "Spilled"
					}
					serveKind := "Exact"
					if learned {
						serveKind = "Learned"
					}
					modes = append(modes, modeSpec{
						name:    fmt.Sprintf("%s_%s_%s", respKind, serveKind, path.label),
						setGen:  path.setGen,
						useExt:  path.useExt,
						spilled: spilled,
						learned: learned,
					})
				}
			}
		}

		for i, tc := range modes {
			t.Run(tc.name, func(t *testing.T) {
				eng := New(testJSONAdapter{}, true, false)
				recBody := `{"region":"eu","note":"old-note"}`
				liveBody := recBody
				if tc.learned {
					liveBody = `{"region":"eu","note":"fresh-note"}`
				}

				winner := makeCollectTestMock("m-win", recBody, t0.Add(time.Second), models.LifetimePerTest)
				other := makeCollectTestMock("m-other", `{"region":"ap","note":"other"}`, t0.Add(2*time.Second), models.LifetimePerTest)
				if tc.spilled {
					winner.Spec.HTTPResp = nil
					winner.SetSpilled(func() (*models.HTTPResp, []models.MongoResponse, error) {
						return &models.HTTPResp{StatusCode: 200, Body: wantBody}, nil, nil
					}, int64(len(wantBody)), wantDigest)
					other.Spec.HTTPResp = nil
					other.SetSpilled(func() (*models.HTTPResp, []models.MongoResponse, error) {
						return &models.HTTPResp{StatusCode: 200, Body: `{"answer":"other"}`}, nil, nil
					}, 18, sha256.Sum256([]byte(`{"answer":"other"}`)))
				} else {
					winner.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: wantBody}
					other.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: `{"answer":"other"}`}
				}
				byName := map[string]*models.Mock{
					winner.Name: winner,
					other.Name:  other,
				}

				var resolveCalls atomic.Int32
				var shapeSawResp, fieldsSawResp, matchSawResp atomic.Bool
				checkProjected := func(m *models.Mock, flag *atomic.Bool) {
					if m != nil && (m.Spec.HTTPResp != nil || m.HasSpilledResponse()) {
						flag.Store(true)
					}
				}

				setGen := tc.setGen
				if setGen > 0 {
					setGen += uint64(i)
				}
				req := LearnCollectRequest{
					Engine:       eng,
					SetGen:       setGen,
					Kind:         models.HTTP,
					Scope:        ScopeOpenTest,
					ShapeKey:     "POST:/orders",
					CurrentStart: t0,
					CurrentEnd:   t0.Add(10 * time.Second),
					Source:       sliceCollectSource([]*models.Mock{winner, other}, true, nil),
					ShapeOf: func(m *models.Mock) (string, bool) {
						checkProjected(m, &shapeSawResp)
						if m.Name == winner.Name {
							return "POST:/orders", true
						}
						return "POST:/other", true
					},
					Fields: func(m *models.Mock, emitField func(path, val string)) ([]byte, *JSONBody, bool, bool) {
						checkProjected(m, &fieldsSawResp)
						return simpleJSONCollectFields(m, emitField)
					},
					MatchLive: func(m *models.Mock, body []byte, _ *JSONBody) (bool, bool, map[string]string) {
						checkProjected(m, &matchSawResp)
						return string(body) == liveBody, false, nil
					},
					Resolve: func(name string) (*models.Mock, bool) {
						resolveCalls.Add(1)
						m, ok := byName[name]
						return m, ok
					},
				}
				if tc.useExt {
					req.SetCache = NewLearnSetCache(&r11RedStore{gen: setGen})
				}

				recs, known, ok := CollectForLearnWithKnown(req)
				if !ok || len(recs) != 1 {
					t.Fatalf("CollectForLearnWithKnown: ok=%v len=%d, want ok=true len=1", ok, len(recs))
				}
				if shapeSawResp.Load() || fieldsSawResp.Load() || matchSawResp.Load() {
					t.Fatalf("ShapeOf/Fields/MatchLive must see request-only projected copies uniformly: shape=%v fields=%v match=%v",
						shapeSawResp.Load(), fieldsSawResp.Load(), matchSawResp.Load())
				}
				if got := resolveCalls.Load(); got != 0 {
					t.Fatalf("CollectForLearn must not resolve non-winners eagerly: resolveCalls=%d", got)
				}

				gateCalls := 0
				gateSawBody := ""
				gateSawPointer := false
				adp := newDefaultLearnServeAdapter()
				adp.knownInOther = known
				adp.finalGate = func(cand *models.Mock, learning bool, _ bool) bool {
					gateCalls++
					if !learning && cand == winner {
						gateSawPointer = true
					}
					if b, has := r11ExtractHTTPRespBody(t, cand); has {
						gateSawBody = b
					}
					return true
				}

				res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/orders", setGen, false, false,
					[]byte(liveBody), nil, nil, origin, nil, recs, ok, adp)
				if res.Outcome != LearnServeServe {
					t.Fatalf("expected LearnServeServe, got %+v", res)
				}
				if got := resolveCalls.Load(); got != 1 {
					t.Fatalf("expected Resolve called exactly once for winner, got %d", got)
				}
				if gateCalls != 1 || gateSawBody != wantBody {
					t.Fatalf("FinalGate must see resolved mock response: calls=%d body=%q want=%q", gateCalls, gateSawBody, wantBody)
				}
				if !tc.learned && !gateSawPointer {
					t.Fatalf("exact FinalGate must receive original resolved pointer")
				}
				if res.Chosen != winner {
					t.Fatalf("res.Chosen must preserve resolved pointer identity (got %p, want %p)", res.Chosen, winner)
				}
				gotChosen, okChosen := r11ExtractHTTPRespBody(t, res.Chosen)
				if !okChosen || gotChosen != wantBody {
					t.Fatalf("res.Chosen response mismatch: got %q (ok=%v), want %q", gotChosen, okChosen, wantBody)
				}
				if tc.spilled && !res.Chosen.HasSpilledResponse() {
					t.Fatalf("res.Chosen must keep HasSpilledResponse()==true")
				}
				if tc.learned {
					if !res.Learned || res.StampedClone == nil {
						t.Fatalf("expected Learned=true and non-nil StampedClone, got %+v", res)
					}
					if tc.spilled && !res.StampedClone.HasSpilledResponse() {
						t.Fatalf("res.StampedClone must keep HasSpilledResponse()==true before hydration")
					}
					gotClone, okClone := r11ExtractHTTPRespBody(t, res.StampedClone)
					if !okClone || gotClone != wantBody {
						t.Fatalf("res.StampedClone response mismatch: got %q (ok=%v), want %q", gotClone, okClone, wantBody)
					}
					if tc.spilled && !res.Chosen.HasSpilledResponse() {
						t.Fatalf("hydrating StampedClone copy must not strip res.Chosen spilled hydrator")
					}
				}
			})
		}
	})

	// S1 negative: nil Resolve, missing mock, or mismatched Name MUST fail closed
	// with LearnServeRefuse(DenyResolveFailed) without invoking FinalGate.
	t.Run("S1_FailClosedOnMissingOrMismatchedResolve", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			learned bool
			resolve func(string) (*models.Mock, bool)
		}{
			{name: "NilResolve_Exact", learned: false, resolve: nil},
			{name: "NilResolve_Learned", learned: true, resolve: nil},
			{name: "NotFound_Exact", learned: false, resolve: func(string) (*models.Mock, bool) { return nil, false }},
			{name: "NotFound_Learned", learned: true, resolve: func(string) (*models.Mock, bool) { return nil, false }},
			{
				name:    "WrongName_Exact",
				learned: false,
				resolve: func(string) (*models.Mock, bool) {
					wrong := makeCollectTestMock("m-wrong", `{"region":"eu"}`, t0.Add(time.Second), models.LifetimePerTest)
					wrong.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: wantBody}
					return wrong, true
				},
			},
			{
				name:    "WrongName_Learned",
				learned: true,
				resolve: func(string) (*models.Mock, bool) {
					wrong := makeCollectTestMock("m-wrong", `{"region":"eu"}`, t0.Add(time.Second), models.LifetimePerTest)
					wrong.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: wantBody}
					return wrong, true
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				eng := New(testJSONAdapter{}, true, false)
				recBody := `{"region":"eu","note":"old-note"}`
				liveBody := recBody
				if tc.learned {
					liveBody = `{"region":"eu","note":"fresh-note"}`
				}
				m := makeCollectTestMock("m-target", recBody, t0.Add(time.Second), models.LifetimePerTest)
				m.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: wantBody}

				recs, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
					Engine:       eng,
					SetGen:       301,
					Kind:         models.HTTP,
					Scope:        ScopeOpenTest,
					ShapeKey:     "POST:/failclosed",
					CurrentStart: t0,
					CurrentEnd:   t0.Add(10 * time.Second),
					Source:       sliceCollectSource([]*models.Mock{m}, true, nil),
					ShapeOf:      func(*models.Mock) (string, bool) { return "POST:/failclosed", true },
					Fields:       simpleJSONCollectFields,
					MatchLive: func(_ *models.Mock, body []byte, _ *JSONBody) (bool, bool, map[string]string) {
						return string(body) == liveBody, false, nil
					},
					Resolve: tc.resolve,
				})
				if !ok || len(recs) != 1 {
					t.Fatalf("CollectForLearnWithKnown: ok=%v len=%d", ok, len(recs))
				}

				gateCalled := false
				adp := newDefaultLearnServeAdapter()
				adp.knownInOther = known
				adp.finalGate = func(*models.Mock, bool, bool) bool {
					gateCalled = true
					return true
				}
				res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/failclosed", 301, false, false,
					[]byte(liveBody), nil, nil, origin, nil, recs, ok, adp)
				if res.Outcome != LearnServeRefuse || res.DenyReason != DenyResolveFailed || res.Chosen != nil || res.StampedClone != nil {
					t.Fatalf("expected LearnServeRefuse(DenyResolveFailed), got %+v", res)
				}
				if gateCalled {
					t.Fatalf("FinalGate must not run when Resolve fails")
				}
			})
		}
	})

	// T2: Assert L6 (\b/\f JSON string length) and L7 (float32 1e-6 & float64 1e-7)
	// match Go's encoding/json.Marshal exactly.
	t.Run("T2_AssertJSONStringAndFloatBudgetParity", func(t *testing.T) {
		rawBS, err := json.Marshal("\b\f")
		if err != nil {
			t.Fatalf("json.Marshal(\\b\\f): %v", err)
		}
		budget := 100
		if !consumeCollectJSONStringBudget("\b\f", &budget) {
			t.Fatalf("consumeCollectJSONStringBudget failed unexpectedly")
		}
		charged := 100 - budget
		if charged != len(rawBS) {
			t.Fatalf("L6: consumeCollectJSONStringBudget(\"\\b\\f\") charged %d bytes, want json.Marshal len %d (%s)", charged, len(rawBS), string(rawBS))
		}

		rawF32, err := json.Marshal(float32(1e-6))
		if err != nil {
			t.Fatalf("json.Marshal(float32(1e-6)): %v", err)
		}
		if got := collectJSONFloatLen(float64(float32(1e-6)), 32); got != len(rawF32) {
			t.Fatalf("L7: collectJSONFloatLen(float32(1e-6))=%d, want %d (%s)", got, len(rawF32), string(rawF32))
		}

		rawF64, err := json.Marshal(float64(1e-7))
		if err != nil {
			t.Fatalf("json.Marshal(float64(1e-7)): %v", err)
		}
		if got := collectJSONFloatLen(1e-7, 64); got != len(rawF64) {
			t.Fatalf("L7: collectJSONFloatLen(float64(1e-7))=%d, want %d (%s)", got, len(rawF64), string(rawF64))
		}
	})

	// L1 + T3: 200 concurrent callers racing namespaces 16 and 17 on internal slot
	// after 1..15 are populated -> atomic reservation admits at most 1 of (16, 17),
	// total scans across 1..17 <= 16, and namespaces 1..15 are NEVER evicted.
	t.Run("L1_T3_Concurrent16thAnd17thNamespaceAtomicNoEviction", func(t *testing.T) {
		eng := New(testJSONAdapter{}, true, false)
		m := makeCollectTestMock("m-ns", `{"region":"eu"}`, t0.Add(time.Second), models.LifetimePerTest)

		var totalScans atomic.Int32
		var ns1Scans atomic.Int32

		makeReq := func(ns string, counter *atomic.Int32) LearnCollectRequest {
			return LearnCollectRequest{
				Engine:         eng,
				SetGen:         401,
				Kind:           models.HTTP,
				CacheNamespace: ns,
				Scope:          ScopeOpenTest,
				ShapeKey:       "POST:/ns",
				CurrentStart:   t0,
				CurrentEnd:     t0.Add(10 * time.Second),
				Source: func(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
					totalScans.Add(1)
					if counter != nil {
						counter.Add(1)
					}
					visit(m.Name, func() (*models.Mock, error) { return m, nil })
					return true, nil
				},
				ShapeOf: func(*models.Mock) (string, bool) { return "POST:/ns", true },
				Fields:  simpleJSONCollectFields,
				Resolve: func(name string) (*models.Mock, bool) { return m, name == m.Name },
			}
		}

		// Warm namespaces 1..15.
		for i := 1; i <= maxLearnCollectCacheEntriesPerSet-1; i++ {
			var c *atomic.Int32
			if i == 1 {
				c = &ns1Scans
			}
			recs, ok := CollectForLearn(makeReq(fmt.Sprintf("ns-%02d", i), c))
			if !ok || len(recs) != 1 {
				t.Fatalf("warm ns-%02d failed: ok=%v len=%d", i, ok, len(recs))
			}
		}
		if got := totalScans.Load(); got != int32(maxLearnCollectCacheEntriesPerSet-1) {
			t.Fatalf("expected 15 warm scans, got %d", got)
		}

		// Race 200 concurrent callers split evenly across ns-16 and ns-17.
		const callers = 200
		start := make(chan struct{})
		var wg sync.WaitGroup
		var ns16OK, ns17OK atomic.Int32
		wg.Add(callers)
		for g := 0; g < callers; g++ {
			ns := "ns-16"
			okCounter := &ns16OK
			if g%2 == 1 {
				ns = "ns-17"
				okCounter = &ns17OK
			}
			go func(namespace string, okc *atomic.Int32) {
				defer wg.Done()
				<-start
				recs, ok := CollectForLearn(makeReq(namespace, nil))
				if ok && len(recs) == 1 {
					okc.Add(1)
				}
			}(ns, okCounter)
		}
		close(start)
		wg.Wait()

		if got := totalScans.Load(); got > int32(maxLearnCollectCacheEntriesPerSet) {
			t.Fatalf("atomic reservation violated: totalScans=%d > max=%d (ns16OK=%d ns17OK=%d)",
				got, maxLearnCollectCacheEntriesPerSet, ns16OK.Load(), ns17OK.Load())
		}
		if ns16OK.Load() > 0 && ns17OK.Load() > 0 {
			t.Fatalf("both 16th and 17th namespaces succeeded concurrently: ns16OK=%d ns17OK=%d",
				ns16OK.Load(), ns17OK.Load())
		}
		if ns16OK.Load() == 0 && ns17OK.Load() == 0 {
			t.Fatalf("expected exactly one of ns-16 / ns-17 to win the 16th slot")
		}

		// Namespace 1 MUST still be warm (0 eviction, ns1Scans stays 1).
		recs, ok := CollectForLearn(makeReq("ns-01", &ns1Scans))
		if !ok || len(recs) != 1 || ns1Scans.Load() != 1 {
			t.Fatalf("ns-01 was evicted: ok=%v len=%d ns1Scans=%d", ok, len(recs), ns1Scans.Load())
		}
	})
}
