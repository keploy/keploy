package mocknoise

import (
	"crypto/sha256"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

type r11RedStore struct {
	gen uint64
}

func (s *r11RedStore) RecordedSetGen() (uint64, bool) { return s.gen, true }
func (s *r11RedStore) StagingEpoch() (uint64, bool)   { return 0, false }
func (s *r11RedStore) RulesGen() uint64               { return 0 }
func (s *r11RedStore) KeptGen(gen uint64) bool        { return gen != 0 && gen == s.gen }
func (s *r11RedStore) WhenRestaged(any, func()) bool  { return true }

func r11ExtractHTTPRespBody(t *testing.T, m *models.Mock) (string, bool) {
	t.Helper()
	if m == nil {
		return "", false
	}
	if m.Spec.HTTPResp != nil && m.Spec.HTTPResp.Body != "" {
		return m.Spec.HTTPResp.Body, true
	}
	if m.HasSpilledResponse() {
		cp := *m
		if err := cp.HydrateResponse(); err != nil {
			t.Fatalf("HydrateResponse(%s): %v", m.Name, err)
		}
		if cp.Spec.HTTPResp != nil && cp.Spec.HTTPResp.Body != "" {
			return cp.Spec.HTTPResp.Body, true
		}
	}
	return "", false
}

// TestCollectForLearn_R11_NeverServesStrippedResponse proves
// on unmodified 1dd658a5eeae (PROD_DIFF=0): CollectForLearn -> LearnServe MUST
// NEVER return LearnServeServe with a response-stripped Chosen, StampedClone,
// or FinalGate mock (neither for in-memory responses nor spilled responses,
// across both the internal slot cache and external req.SetCache).
func TestCollectForLearn_R11_NeverServesStrippedResponse(t *testing.T) {
	t0 := time.Date(2026, 12, 31, 1, 0, 0, 0, time.UTC)
	const wantBody = `{"answer":"real-order-payload-42"}`
	wantDigest := sha256.Sum256([]byte(wantBody))

	type tcSpec struct {
		name     string
		spilled  bool
		learned  bool
		useCache bool
	}
	cases := []tcSpec{
		{name: "InMemory_Exact_Slot", spilled: false, learned: false, useCache: false},
		{name: "InMemory_Exact_SetCache", spilled: false, learned: false, useCache: true},
		{name: "InMemory_Learned_Slot", spilled: false, learned: true, useCache: false},
		{name: "InMemory_Learned_SetCache", spilled: false, learned: true, useCache: true},
		{name: "Spilled_Exact_Slot", spilled: true, learned: false, useCache: false},
		{name: "Spilled_Exact_SetCache", spilled: true, learned: false, useCache: true},
		{name: "Spilled_Learned_Slot", spilled: true, learned: true, useCache: false},
		{name: "Spilled_Learned_SetCache", spilled: true, learned: true, useCache: true},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := New(testJSONAdapter{}, true, false)
			recBody := `{"region":"eu","note":"old-note"}`
			liveBody := recBody
			if tc.learned {
				liveBody = `{"region":"eu","note":"fresh-note"}`
			}
			m := makeCollectTestMock("m-r11-red", recBody, t0.Add(time.Second), models.LifetimePerTest)
			if tc.spilled {
				m.Spec.HTTPResp = nil
				m.SetSpilled(func() (*models.HTTPResp, []models.MongoResponse, error) {
					return &models.HTTPResp{StatusCode: 200, Body: wantBody}, nil, nil
				}, int64(len(wantBody)), wantDigest)
			} else {
				m.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: wantBody}
			}

			req := LearnCollectRequest{
				Engine:       eng,
				SetGen:       uint64(100 + i),
				Kind:         models.HTTP,
				Scope:        ScopeOpenTest,
				ShapeKey:     "POST:/r11",
				CurrentStart: t0,
				CurrentEnd:   t0.Add(10 * time.Second),
				Source:       sliceCollectSource([]*models.Mock{m}, true, nil),
				ShapeOf:      func(*models.Mock) (string, bool) { return "POST:/r11", true },
				Fields:       simpleJSONCollectFields,
				MatchLive: func(_ *models.Mock, body []byte, _ *JSONBody) (bool, bool, map[string]string) {
					return string(body) == liveBody, false, nil
				},
			}
			if tc.useCache {
				req.SetCache = NewLearnSetCache(&r11RedStore{gen: uint64(100 + i)})
			}

			recs, known, ok := CollectForLearnWithKnown(req)
			gateSawResp := false
			adp := newDefaultLearnServeAdapter()
			adp.knownInOther = known
			adp.finalGate = func(cand *models.Mock, _ bool, _ bool) bool {
				got, has := r11ExtractHTTPRespBody(t, cand)
				if has && got == wantBody {
					gateSawResp = true
				}
				return true
			}

			origin := dynamicval.Options{
				IsKnownValueAt:       func(string, time.Time) bool { return false },
				IsKnownRecordedValue: func(string) bool { return false },
			}
			res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/r11", uint64(100+i), false, false,
				[]byte(liveBody), nil, nil, origin, nil, recs, ok, adp)
			if res.Outcome != LearnServeServe {
				// Failing closed (Refuse or NotMine) without serving a stripped mock is safe.
				return
			}
			if !gateSawResp {
				t.Fatalf("%s: FinalGate received a response-stripped mock (want %q)", tc.name, wantBody)
			}
			gotChosen, okChosen := r11ExtractHTTPRespBody(t, res.Chosen)
			if !okChosen || gotChosen != wantBody {
				t.Fatalf("%s: LearnServeResult.Chosen lost its response: got %q (ok=%v), want %q", tc.name, gotChosen, okChosen, wantBody)
			}
			if tc.learned {
				gotClone, okClone := r11ExtractHTTPRespBody(t, res.StampedClone)
				if !okClone || gotClone != wantBody {
					t.Fatalf("%s: LearnServeResult.StampedClone lost its response: got %q (ok=%v), want %q", tc.name, gotClone, okClone, wantBody)
				}
			}
		})
	}
}
