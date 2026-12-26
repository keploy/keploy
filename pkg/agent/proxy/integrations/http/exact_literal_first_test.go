package http

import (
	"bytes"
	"context"
	nethttp "net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

type exactLiteralBegunMockDb struct {
	soleOwnWriteTestMockDb
	begunNames map[string]bool
	poolNames  map[string]bool
}

func (db *exactLiteralBegunMockDb) StagedOwnerBegun(name string) bool {
	return db.begunNames[name]
}

func (db *exactLiteralBegunMockDb) InPool(m *models.Mock) (bool, bool) {
	if m == nil || db.poolNames == nil {
		return false, false
	}
	return db.poolNames[m.Name], true
}

func TestRow139ExactLiteralFirst_ServesBegunTestBeforeMarkedPoolAndNeverStealsUnstarted(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	h := New(zap.NewNop()).(*HTTP)

	makeMetricsMock := func(name, body, resp string, marked bool, ts time.Time) *models.Mock {
		m := makeSoleOwnWritePostMock(name, "/metrics", "x", "x", ts)
		m.Spec.HTTPReq.Body = body
		m.Spec.HTTPResp.Body = resp
		if marked {
			m.Spec.ReqBodyNoise = map[string][]string{"body.id": nil}
		}
		return m
	}

	makeMetricsReq := func(body string) *req {
		r, err := nethttp.NewRequest(nethttp.MethodPost, "http://127.0.0.1:8097/metrics", bytes.NewReader([]byte(body)))
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		r.Host = "127.0.0.1:8097"
		r.Header.Set("Host", "127.0.0.1:8097")
		r.Header.Set("Content-Type", "application/json")
		return &req{
			method: nethttp.MethodPost,
			url:    r.URL,
			header: r.Header,
			body:   []byte(body),
		}
	}

	t.Run("late_call_gets_own_exact_from_begun_test_not_marked_pool_shift", func(t *testing.T) {
		// mock-21 is in pool with noise mark on body.id; mock-22 belongs to a
		// test that already began (not in pool) and matches call 22 literally.
		m21 := makeMetricsMock("mock-21", `{"id":21}`, `{"id":21}`, true, t0)
		m22 := makeMetricsMock("mock-22", `{"id":22}`, `{"id":22}`, true, t0.Add(time.Second))
		m23Future := makeMetricsMock("mock-23", `{"id":23}`, `{"id":23}`, true, t0.Add(2*time.Second))
		m24Gap := makeMetricsMock("mock-24", `{"id":24}`, `{"id":24}`, true, t0.Add(3*time.Second))

		db := &exactLiteralBegunMockDb{
			soleOwnWriteTestMockDb: soleOwnWriteTestMockDb{
				filtered: []*models.Mock{m21},
				allMocks: []*models.Mock{m21, m22, m23Future, m24Gap},
				openTest: "tc-22",
				ownNames: map[string]bool{},
			},
			begunNames: map[string]bool{"mock-22": true},
			poolNames:  map[string]bool{"mock-21": true, "mock-24": true},
		}
		ctx := context.WithValue(context.Background(), ownedKey{}, func(m *models.Mock) bool { return false })

		// Call 22 MUST get mock-22 (its exact literal recording from begun test), NOT mock-21!
		in22 := makeMetricsReq(`{"id":22}`)
		n22 := h.newStrictNoiseFor(ctx, in22, nil, nil, nil).withSources(db)
		served, diag, retry, err := h.strictServeKnown(ctx, in22, []*models.Mock{m21}, []*models.Mock{m21}, db, n22, true, false, false, true)
		if err != nil || retry || diag != nil || served == nil || served.Name != "mock-22" {
			t.Fatalf("call 22 must get mock-22, got served=%v diag=%v retry=%v err=%v", served, diag, retry, err)
		}

		// Call 24 whose exact recording is unowned (in poolNames) MUST get mock-24!
		in24 := makeMetricsReq(`{"id":24}`)
		n24 := h.newStrictNoiseFor(ctx, in24, nil, nil, nil).withSources(db)
		served24, diag24, retry24, err24 := h.strictServeKnown(ctx, in24, []*models.Mock{m21}, []*models.Mock{m21}, db, n24, true, false, false, true)
		if err24 != nil || retry24 || diag24 != nil || served24 == nil || served24.Name != "mock-24" {
			t.Fatalf("call 24 must get unowned mock-24, got served=%v diag=%v retry=%v err=%v", served24, diag24, retry24, err24)
		}

		// Call 23 whose exact recording belongs to an UNSTARTED future test
		// must NEVER steal mock-23; because body.id is marked as noise on
		// mock-21, skipping mock-23 lets the marked pool fit answer.
		in23 := makeMetricsReq(`{"id":23}`)
		n23 := h.newStrictNoiseFor(ctx, in23, nil, nil, nil).withSources(db)
		served23, _, retry23, err23 := h.strictServeKnown(ctx, in23, []*models.Mock{m21}, []*models.Mock{m21}, db, n23, true, false, false, true)
		if err23 != nil || retry23 || served23 == nil || served23.Name == "mock-23" {
			t.Fatalf("call 23 (unstarted test) must never steal mock-23 and must allow marked mock-21, got served=%v err=%v", served23, err23)
		}
	})
}
