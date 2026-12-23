package replay

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestF1a_LegacyAtStopReadOnlyWorkerRelaxedWritesStillFailClosed(t *testing.T) {
	httpGet := &models.Mock{
		Name: "mock-atstop-http-get",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: models.Method("GET"), URL: "http://127.0.0.1:19101/config", Header: map[string]string{"Host": "127.0.0.1:19101"}},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ver":1}`},
		},
	}
	httpPost := &models.Mock{
		Name: "mock-atstop-http-post",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: models.Method("POST"), URL: "http://127.0.0.1:19101/audit", Header: map[string]string{"Host": "127.0.0.1:19101"}, Body: `{"ok":true}`},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"saved":true}`},
		},
	}
	pgSelect := &models.Mock{
		Name: "mock-atstop-pg-select",
		Kind: models.PostgresV3,
		Spec: models.MockSpec{
			PostgresV3: &models.PostgresV3Spec{
				Type: models.PostgresV3TypeQuery,
				Query: &models.PostgresV3QuerySpec{
					SQLNormalized: "SELECT val FROM config WHERE id = $1",
					Response:      &models.PostgresV3Response{CommandComplete: "SELECT 1"},
				},
			},
		},
	}
	pgInsert := &models.Mock{
		Name: "mock-atstop-pg-insert",
		Kind: models.PostgresV3,
		Spec: models.MockSpec{
			PostgresV3: &models.PostgresV3Spec{
				Type:  models.PostgresV3TypeQuery,
				Query: &models.PostgresV3QuerySpec{SQLNormalized: "INSERT INTO audit (msg) VALUES ($1)"},
			},
		},
	}
	redisGet := &models.Mock{
		Name: "mock-atstop-redis-get",
		Kind: models.REDIS,
		Spec: models.MockSpec{
			GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "utf-8", Data: "*2\r\n$3\r\nGET\r\n$3\r\nfoo\r\n"}}}},
			GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "utf-8", Data: "$3\r\nbar\r\n"}}}},
		},
	}
	redisSet := &models.Mock{
		Name: "mock-atstop-redis-set",
		Kind: models.REDIS,
		Spec: models.MockSpec{
			GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "utf-8", Data: "*3\r\n$3\r\nSET\r\n$3\r\nfoo\r\n$3\r\nbar\r\n"}}}},
			GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "utf-8", Data: "+OK\r\n"}}}},
		},
	}
	unknownGeneric := &models.Mock{
		Name: "mock-atstop-unknown",
		Kind: models.GENERIC,
		Spec: models.MockSpec{
			GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "utf-8", Data: "PING"}}}},
			GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "utf-8", Data: "PONG"}}}},
		},
	}
	betweenGet := &models.Mock{
		Name: "mock-between-http-get",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: models.Method("GET"), URL: "http://127.0.0.1:19101/config", Header: map[string]string{"Host": "127.0.0.1:19101"}},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ver":1}`},
		},
	}

	stored := []*models.Mock{httpGet, httpPost, pgSelect, pgInsert, redisGet, redisSet, unknownGeneric, betweenGet}
	worker := []models.MockEntry{
		{Name: httpGet.Name, Place: "test-3", AtStop: true},
		{Name: httpPost.Name, Place: "test-3", AtStop: true},
		{Name: pgSelect.Name, Place: "test-3", AtStop: true},
		{Name: pgInsert.Name, Place: "test-3", AtStop: true},
		{Name: redisGet.Name, Place: "test-3", AtStop: true},
		{Name: redisSet.Name, Place: "test-3", AtStop: true},
		{Name: unknownGeneric.Name, Place: "test-3", AtStop: true},
		{Name: betweenGet.Name, Place: "test-2", AtStop: false},
	}

	t.Run("legacy_stopsDerived_relaxes_only_post_last_test_readonly", func(t *testing.T) {
		p := newExactPlan(nil, worker, stored)
		p.stopsDerived = true
		p.begun = map[string]bool{"test-1": true, "test-2": true, "test-3": true}

		missing := p.unansweredWorker(nil, true)
		want := []string{
			httpPost.Name,
			pgInsert.Name,
			redisSet.Name,
			unknownGeneric.Name,
			betweenGet.Name,
		}
		if len(missing) != len(want) {
			t.Fatalf("missing=%v, want=%v", missing, want)
		}
		for i := range want {
			if missing[i] != want[i] {
				t.Fatalf("missing[%d]=%s, want=%s (all=%v)", i, missing[i], want[i], missing)
			}
		}
	})

	t.Run("non_legacy_recorded_AtStop_unchanged", func(t *testing.T) {
		p := newExactPlan(nil, worker, stored)
		p.stopsDerived = false
		p.begun = map[string]bool{"test-1": true, "test-2": true, "test-3": true}

		missing := p.unansweredWorker(nil, true)
		if len(missing) != len(worker) {
			t.Fatalf("non-legacy must keep requiring all recorded AtStop mocks; got missing=%v", missing)
		}
	})
}

func TestF1a_LegacyWindowOwnershipRoutesCoincidentReadOnlyWorkerTicksOnly(t *testing.T) {
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	mkHTTP := func(name, method, url, body string, at time.Time) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method(method),
					URL:    url,
					Header: map[string]string{"Host": "127.0.0.1:19101"},
					Body:   body,
				},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(5 * time.Millisecond),
			},
		}
	}

	tc1 := &models.TestCase{
		Name:     "test-1",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Timestamp: base.Add(1000 * time.Millisecond)},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(1100 * time.Millisecond)},
	}
	for _, onDisk := range []bool{false, true} {
		name := "in_memory"
		if onDisk {
			name = "payload_on_disk"
		}
		t.Run(name, func(t *testing.T) {
			mocks := []*models.Mock{
				mkHTTP("mock-out-read-tick", "GET", "http://127.0.0.1:19101/worker/tick", "", base.Add(400*time.Millisecond)),
				mkHTTP("mock-out-write", "POST", "http://127.0.0.1:19101/worker/flush", `{"n":1}`, base.Add(500*time.Millisecond)),
				mkHTTP("mock-in-read-tick", "GET", "http://127.0.0.1:19101/worker/tick", "", base.Add(1020*time.Millisecond)),
				// Probe (b): same request signature as outReadTick, DIFFERENT recorded answer -> MUST stay owned by test-1!
				func() *models.Mock {
					m := mkHTTP("mock-in-diff-answer", "GET", "http://127.0.0.1:19101/worker/tick", "", base.Add(1030*time.Millisecond))
					m.Spec.HTTPResp.Body = `{"ok":false,"from":"test-specific-answer"}`
					return m
				}(),
				mkHTTP("mock-in-own-read", "GET", "http://127.0.0.1:19101/orders/1", "", base.Add(1040*time.Millisecond)),
				mkHTTP("mock-in-write", "POST", "http://127.0.0.1:19101/worker/flush", `{"n":1}`, base.Add(1060*time.Millisecond)),
				mkHTTP("mock-in-get-body", "GET", "http://127.0.0.1:19101/worker/tick", `{"mutate":true}`, base.Add(1070*time.Millisecond)),
			}
			if onDisk {
				for _, m := range mocks {
					m.LeavePayloadOnDisk(nil, models.PayloadAt{Name: m.Name})
				}
			}

			core, logs := observer.New(zap.InfoLevel)
			r := &Replayer{logger: zap.New(core)}
			owned, worker, _ := r.windowOwnershipOf("test-set-0", []*models.TestCase{tc1}, "no mappings.yaml", nil, mocks)

			gotOwned := map[string]bool{}
			for _, e := range owned["test-1"] {
				gotOwned[e.Name] = true
			}
			if gotOwned["mock-in-read-tick"] {
				t.Fatalf("coincident read-only worker tick must be routed out of test-1 owned list; got %+v", owned["test-1"])
			}
			for _, wantOwn := range []string{"mock-in-diff-answer", "mock-in-own-read", "mock-in-write", "mock-in-get-body"} {
				if !gotOwned[wantOwn] {
					t.Fatalf("%s must remain strictly owned by test-1; got %+v", wantOwn, owned["test-1"])
				}
			}

			foundOpt := false
			for _, e := range worker {
				if e.Name == "mock-in-read-tick" {
					foundOpt = e.Optional
				}
			}
			if !foundOpt {
				t.Fatalf("mock-in-read-tick must appear in worker scope with Optional=true; worker=%+v", worker)
			}
			// Probe (a): user-visible notice names the routed call and test case.
			notices := logs.FilterMessageSnippet("routed in-window read-only calls").All()
			if len(notices) != 1 {
				t.Fatalf("expected 1 user-visible routing notice, got %d (%+v)", len(notices), notices)
			}
		})
	}
}
