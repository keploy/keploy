package mocknoise

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

func TestCollectForLearn_R12_NilLoadOnSetGen0AndResolveEdgeCases(t *testing.T) {
	t0 := time.Date(2026, 12, 31, 1, 20, 0, 0, time.UTC)
	origin := dynamicval.Options{
		IsKnownValueAt:       func(string, time.Time) bool { return false },
		IsKnownRecordedValue: func(string) bool { return false },
	}

	// prior revision S1: Source emitting a nil loader on SetGen==0 / Cache==nil / Engine==nil
	// MUST fail closed with (nil, false) without a nil-function panic.
	t.Run("S1_SetGen0_NilLoadClosure_FailsClosedNoPanic", func(t *testing.T) {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("CollectForLearn panicked on SetGen==0 nil load closure: %v", r)
			}
		}()
		recs, ok := CollectForLearn(LearnCollectRequest{
			SetGen:       0,
			Kind:         models.HTTP,
			Scope:        ScopeOpenTest,
			ShapeKey:     "POST:/nil-load",
			CurrentStart: t0,
			CurrentEnd:   t0.Add(10 * time.Second),
			Source: func(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
				visit("nil-loader", nil)
				return true, nil
			},
			ShapeOf: func(*models.Mock) (string, bool) { return "POST:/nil-load", true },
			Fields:  simpleJSONCollectFields,
		})
		if ok || len(recs) != 0 {
			t.Fatalf("expected fail-closed (nil, false) on SetGen==0 nil load, got ok=%v len=%d", ok, len(recs))
		}
	})

	// prior revision T3: two-candidate pickFirstPassing ordering:
	// (a) c1 resolves and fails FinalGate -> c2 resolves and serves;
	// (b) c1 fails Resolve -> DenyResolveFailed even when c2 exists.
	t.Run("T3_TwoCandidatePickFirstPassing_ResolveAndFinalGate", func(t *testing.T) {
		const body1 = `{"answer":"cand-1"}`
		const body2 = `{"answer":"cand-2"}`
		recBody := `{"region":"eu"}`
		m1 := makeCollectTestMock("m-c1", recBody, t0.Add(time.Second), models.LifetimePerTest)
		m1.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: body1}
		m2 := makeCollectTestMock("m-c2", recBody, t0.Add(2*time.Second), models.LifetimePerTest)
		m2.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: body2}

		t.Run("c1_FinalGateFalse_c2_Serves", func(t *testing.T) {
			eng := New(testJSONAdapter{}, true, false)
			byName := map[string]*models.Mock{m1.Name: m1, m2.Name: m2}
			recs, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
				Engine:       eng,
				SetGen:       501,
				Kind:         models.HTTP,
				Scope:        ScopeOpenTest,
				ShapeKey:     "POST:/two",
				CurrentStart: t0,
				CurrentEnd:   t0.Add(10 * time.Second),
				Source:       sliceCollectSource([]*models.Mock{m1, m2}, true, nil),
				ShapeOf:      func(*models.Mock) (string, bool) { return "POST:/two", true },
				Fields:       simpleJSONCollectFields,
				MatchLive: func(_ *models.Mock, body []byte, _ *JSONBody) (bool, bool, map[string]string) {
					return string(body) == recBody, false, nil
				},
				Resolve: func(name string) (*models.Mock, bool) {
					m, hit := byName[name]
					return m, hit
				},
			})
			if !ok || len(recs) != 2 {
				t.Fatalf("CollectForLearnWithKnown: ok=%v len=%d", ok, len(recs))
			}
			adp := newDefaultLearnServeAdapter()
			adp.knownInOther = known
			adp.finalGate = func(cand *models.Mock, _ bool, _ bool) bool {
				return cand == m2
			}
			res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/two", 501, false, false,
				[]byte(recBody), nil, nil, origin, nil, recs, ok, adp)
			if res.Outcome != LearnServeServe || res.Chosen != m2 {
				t.Fatalf("expected c2 served after c1 fails FinalGate, got %+v", res)
			}
			if got, has := r11ExtractHTTPRespBody(t, res.Chosen); !has || got != body2 {
				t.Fatalf("expected c2 body %q, got %q (has=%v)", body2, got, has)
			}
		})

		t.Run("c1_ResolveFails_RefusesEvenWhenC2Exists", func(t *testing.T) {
			eng := New(testJSONAdapter{}, true, false)
			recs, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
				Engine:       eng,
				SetGen:       502,
				Kind:         models.HTTP,
				Scope:        ScopeOpenTest,
				ShapeKey:     "POST:/two",
				CurrentStart: t0,
				CurrentEnd:   t0.Add(10 * time.Second),
				Source:       sliceCollectSource([]*models.Mock{m1, m2}, true, nil),
				ShapeOf:      func(*models.Mock) (string, bool) { return "POST:/two", true },
				Fields:       simpleJSONCollectFields,
				MatchLive: func(_ *models.Mock, body []byte, _ *JSONBody) (bool, bool, map[string]string) {
					return string(body) == recBody, false, nil
				},
				Resolve: func(name string) (*models.Mock, bool) {
					if name == m1.Name {
						return nil, false
					}
					return m2, name == m2.Name
				},
			})
			if !ok || len(recs) != 2 {
				t.Fatalf("CollectForLearnWithKnown: ok=%v len=%d", ok, len(recs))
			}
			adp := newDefaultLearnServeAdapter()
			adp.knownInOther = known
			res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/two", 502, false, false,
				[]byte(recBody), nil, nil, origin, nil, recs, ok, adp)
			if res.Outcome != LearnServeRefuse || res.DenyReason != DenyResolveFailed || res.Chosen != nil {
				t.Fatalf("expected DenyResolveFailed when c1 fails Resolve, got %+v", res)
			}
		})
	})

	// prior revision T4: req.Loader != nil on SetGen==0 and req.SetCache != nil
	// serves resolved response cleanly and fails closed on empty Name.
	t.Run("T4_LoaderOnSetGen0AndSetCache_AndEmptyNameFailClosed", func(t *testing.T) {
		const body = `{"answer":"loader-payload"}`
		recBody := `{"region":"eu"}`
		m := makeCollectTestMock("m-loader", recBody, t0.Add(time.Second), models.LifetimePerTest)
		m.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: body}

		loader := func(_ context.Context) ([]*models.Mock, bool, error) {
			return []*models.Mock{m}, true, nil
		}

		for _, useExt := range []bool{false, true} {
			eng := New(testJSONAdapter{}, true, false)
			req := LearnCollectRequest{
				Engine:       eng,
				SetGen:       0,
				Kind:         models.HTTP,
				Scope:        ScopeOpenTest,
				ShapeKey:     "POST:/ldr",
				CurrentStart: t0,
				CurrentEnd:   t0.Add(10 * time.Second),
				Loader:       loader,
				ShapeOf:      func(*models.Mock) (string, bool) { return "POST:/ldr", true },
				Fields:       simpleJSONCollectFields,
				MatchLive: func(_ *models.Mock, b []byte, _ *JSONBody) (bool, bool, map[string]string) {
					return string(b) == recBody, false, nil
				},
				Resolve: func(name string) (*models.Mock, bool) {
					return m, name == m.Name
				},
			}
			if useExt {
				req.SetGen = 510
				req.SetCache = NewLearnSetCache(&r11RedStore{gen: 510})
			}
			recs, known, ok := CollectForLearnWithKnown(req)
			if !ok || len(recs) != 1 {
				t.Fatalf("useExt=%v: CollectForLearnWithKnown ok=%v len=%d", useExt, ok, len(recs))
			}
			adp := newDefaultLearnServeAdapter()
			adp.knownInOther = known
			res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/ldr", req.SetGen, false, false,
				[]byte(recBody), nil, nil, origin, nil, recs, ok, adp)
			if res.Outcome != LearnServeServe || res.Chosen != m {
				t.Fatalf("useExt=%v: expected LearnServeServe with resolved mock, got %+v", useExt, res)
			}
			if got, has := r11ExtractHTTPRespBody(t, res.Chosen); !has || got != body {
				t.Fatalf("useExt=%v: want body %q, got %q (has=%v)", useExt, body, got, has)
			}
		}

		// Empty mock Name must fail closed with DenyResolveFailed.
		eng := New(testJSONAdapter{}, true, false)
		mEmpty := makeCollectTestMock("", recBody, t0.Add(time.Second), models.LifetimePerTest)
		mEmpty.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: body}
		recs, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
			Engine:       eng,
			SetGen:       511,
			Kind:         models.HTTP,
			Scope:        ScopeOpenTest,
			ShapeKey:     "POST:/empty",
			CurrentStart: t0,
			CurrentEnd:   t0.Add(10 * time.Second),
			Source:       sliceCollectSource([]*models.Mock{mEmpty}, true, nil),
			ShapeOf:      func(*models.Mock) (string, bool) { return "POST:/empty", true },
			Fields:       simpleJSONCollectFields,
			MatchLive: func(_ *models.Mock, b []byte, _ *JSONBody) (bool, bool, map[string]string) {
				return string(b) == recBody, false, nil
			},
			Resolve: func(string) (*models.Mock, bool) { return mEmpty, true },
		})
		if !ok || len(recs) != 1 {
			t.Fatalf("empty-name CollectForLearnWithKnown: ok=%v len=%d", ok, len(recs))
		}
		adp := newDefaultLearnServeAdapter()
		adp.knownInOther = known
		res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/empty", 511, false, false,
			[]byte(recBody), nil, nil, origin, nil, recs, ok, adp)
		if res.Outcome != LearnServeRefuse || res.DenyReason != DenyResolveFailed {
			t.Fatalf("empty mock Name must fail closed with DenyResolveFailed, got %+v", res)
		}
	})
}
