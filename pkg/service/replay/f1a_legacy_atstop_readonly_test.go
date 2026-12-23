package replay

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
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
				Type:  models.PostgresV3TypeQuery,
				Query: &models.PostgresV3QuerySpec{SQLNormalized: "SELECT val FROM config WHERE id = $1"},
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
