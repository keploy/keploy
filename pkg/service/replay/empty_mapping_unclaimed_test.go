package replay

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mapdb"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestReclaimUnclaimedMocksForEmptyTests_SingleFittingTestReclaimsAndIsolates(t *testing.T) {
	base := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)

	// Mirrors an existing v3.13.23 --static-dedup recording:
	// - mock-0 is a startup mock captured before Test #1
	// - test-1 (get-http-item-by-id-1) has explicit empty `mocks: []` because
	//   its egress call mock-10 bypassed the buffer before firstReqSeen flipped
	// - test-2 (get-http-item-by-id-2) has its mock-11 mapped normally
	tc1 := &models.TestCase{
		Kind:     models.HTTP,
		Name:     "get-http-item-by-id-1",
		HTTPReq:  models.HTTPReq{Timestamp: base.Add(100 * time.Millisecond)},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(200 * time.Millisecond)},
	}
	tc2 := &models.TestCase{
		Kind:     models.HTTP,
		Name:     "get-http-item-by-id-2",
		HTTPReq:  models.HTTPReq{Timestamp: base.Add(300 * time.Millisecond)},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(400 * time.Millisecond)},
	}

	mStartup := httpMockAt("mock-0", "http://127.0.0.1:19091/boot", `{"ok":true}`, base.Add(10*time.Millisecond))
	m10 := httpMockAt("mock-10", "http://127.0.0.1:19091/upstream/item/1", `{"id":1}`, base.Add(140*time.Millisecond))
	m11 := httpMockAt("mock-11", "http://127.0.0.1:19091/upstream/item/2", `{"id":2}`, base.Add(340*time.Millisecond))

	expected := map[string][]models.MockEntry{
		"get-http-item-by-id-1": {}, // explicit empty mocks: []
		"get-http-item-by-id-2": {{Name: "mock-11", Kind: "Http"}},
	}
	mapped := map[string]bool{"mock-11": true}

	core, logs := observer.New(zapcore.InfoLevel)
	r := &Replayer{logger: zap.New(core), config: config.New()}

	notices := r.reclaimUnclaimedMocksForEmptyTests(
		"test-set-0",
		[]*models.TestCase{tc1, tc2},
		expected,
		nil,
		mapped,
		nil,
		nil,
		nil,
		[]*models.Mock{mStartup, m10, m11},
	)
	if len(notices) != 0 {
		t.Fatalf("expected no ambiguity notices for single fitting test, got %+v", notices)
	}
	if len(expected["get-http-item-by-id-1"]) != 1 || expected["get-http-item-by-id-1"][0].Name != "mock-10" {
		t.Fatalf("get-http-item-by-id-1 expected [mock-10], got %+v", expected["get-http-item-by-id-1"])
	}
	if len(expected["get-http-item-by-id-2"]) != 1 || expected["get-http-item-by-id-2"][0].Name != "mock-11" {
		t.Fatalf("get-http-item-by-id-2 mutated: %+v", expected["get-http-item-by-id-2"])
	}
	if logs.Len() != 1 {
		t.Fatalf("expected 1 INFO log summarizing reclaim, got %d: %+v", logs.Len(), logs.All())
	}

	// Verify exactPlan + serveExactTest strictly isolates owned mocks.
	plan := newExactPlan(expected, nil, []*models.Mock{mStartup, m10, m11})
	if !reflect.DeepEqual(plan.owned["get-http-item-by-id-1"], []string{"mock-10"}) {
		t.Fatalf("plan.owned[get-http-item-by-id-1] = %v, want [mock-10]", plan.owned["get-http-item-by-id-1"])
	}
	if !reflect.DeepEqual(plan.owned["get-http-item-by-id-2"], []string{"mock-11"}) {
		t.Fatalf("plan.owned[get-http-item-by-id-2] = %v, want [mock-11]", plan.owned["get-http-item-by-id-2"])
	}

	instr := &shareInstr{prInstr: &prInstr{}, serves: true, stored: true, claimed: map[string]string{}}
	r.instrumentation = instr
	for _, id := range []string{"get-http-item-by-id-1", "get-http-item-by-id-2"} {
		if err := r.serveExactTest(context.Background(), plan, id, testOpening{}); err != nil {
			t.Fatalf("serveExactTest(%s): %v", id, err)
		}
	}
	sent := map[string]models.ExactServing{}
	for _, p := range instr.allParams {
		if p.Exact != nil && p.Exact.Test != "" {
			sent[p.Exact.Test] = *p.Exact
		}
	}
	if got := sent["get-http-item-by-id-1"]; !reflect.DeepEqual(got.Owned, []string{"mock-10"}) || len(got.Concurrent) != 0 {
		t.Fatalf("get-http-item-by-id-1 served %+v, want Owned=[mock-10] Concurrent=nil", got)
	}
	if got := sent["get-http-item-by-id-2"]; !reflect.DeepEqual(got.Owned, []string{"mock-11"}) || len(got.Concurrent) != 0 {
		t.Fatalf("get-http-item-by-id-2 served %+v, want Owned=[mock-11] Concurrent=nil", got)
	}

	// End-to-end MockManager: test-1 receives ONLY mock-10 (strictly isolated).
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow([]*models.Mock{mStartup, m10, m11}, nil, base, base.Add(time.Minute))
	mm.ServeExactTest("get-http-item-by-id-1", []*models.Mock{m10})
	gotMocks, err := mm.GetPerTestMocksInWindow()
	if err != nil || len(gotMocks) != 1 || gotMocks[0].Name != "mock-10" {
		t.Fatalf("MockManager served %+v (err=%v), want [mock-10]", gotMocks, err)
	}
}

func TestReclaimUnclaimedMocksForEmptyTests_EditedMappingsPreserved(t *testing.T) {
	base := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)

	tc1 := &models.TestCase{
		Kind:     models.HTTP,
		Name:     "test-1",
		HTTPReq:  models.HTTPReq{Timestamp: base.Add(100 * time.Millisecond)},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(200 * time.Millisecond)},
	}
	tc2 := &models.TestCase{
		Kind:     models.HTTP,
		Name:     "test-2",
		HTTPReq:  models.HTTPReq{Timestamp: base.Add(300 * time.Millisecond)},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(400 * time.Millisecond)},
	}
	m10 := httpMockAt("mock-10", "http://127.0.0.1:19091/item/1", `{"id":1}`, base.Add(140*time.Millisecond))

	t.Run("hand_moved_to_another_test_stays_claimed", func(t *testing.T) {
		expected := map[string][]models.MockEntry{
			"test-1": {},
			"test-2": {{Name: "mock-10", Kind: "Http"}},
		}
		mapped := map[string]bool{"mock-10": true}
		r := &Replayer{logger: zap.NewNop(), config: config.New()}
		notices := r.reclaimUnclaimedMocksForEmptyTests("test-set-0", []*models.TestCase{tc1, tc2}, expected, nil, mapped, nil, nil, nil, []*models.Mock{m10})
		if len(notices) != 0 {
			t.Fatalf("unexpected notices: %+v", notices)
		}
		if len(expected["test-1"]) != 0 {
			t.Fatalf("test-1 must stay strictly empty when user moved mock-10 to test-2, got %+v", expected["test-1"])
		}
	})

	t.Run("hand_moved_to_worker_scope_stays_claimed", func(t *testing.T) {
		expected := map[string][]models.MockEntry{
			"test-1": {},
			"test-2": {},
		}
		worker := []models.MockEntry{{Name: "mock-10", Kind: "Http"}}
		r := &Replayer{logger: zap.NewNop(), config: config.New()}
		notices := r.reclaimUnclaimedMocksForEmptyTests("test-set-0", []*models.TestCase{tc1, tc2}, expected, worker, nil, nil, nil, nil, []*models.Mock{m10})
		if len(notices) != 0 {
			t.Fatalf("unexpected notices: %+v", notices)
		}
		if len(expected["test-1"]) != 0 {
			t.Fatalf("test-1 must stay strictly empty when mock-10 is in worker scope, got %+v", expected["test-1"])
		}
	})

	t.Run("claimed_by_orphaned_deleted_test_stays_claimed", func(t *testing.T) {
		expected := map[string][]models.MockEntry{
			"test-1":       {},
			"deleted-test": {{Name: "mock-10", Kind: "Http"}},
		}
		mapped := map[string]bool{"mock-10": true}
		r := &Replayer{logger: zap.NewNop(), config: config.New()}
		notices := r.reclaimUnclaimedMocksForEmptyTests("test-set-0", []*models.TestCase{tc1, tc2}, expected, nil, mapped, nil, nil, nil, []*models.Mock{m10})
		if len(notices) != 0 {
			t.Fatalf("unexpected notices: %+v", notices)
		}
		if len(expected["test-1"]) != 0 {
			t.Fatalf("test-1 must stay strictly empty when mock-10 is claimed by orphaned mapping entry, got %+v", expected["test-1"])
		}
	})

	t.Run("genuine_zero_call_test_with_no_in_window_unclaimed_mock_stays_empty", func(t *testing.T) {
		mOutside := httpMockAt("mock-99", "http://127.0.0.1:19091/other", `{}`, base.Add(900*time.Millisecond))
		expected := map[string][]models.MockEntry{
			"test-1": {},
			"test-2": {{Name: "mock-10", Kind: "Http"}},
		}
		mapped := map[string]bool{"mock-10": true}
		r := &Replayer{logger: zap.NewNop(), config: config.New()}
		notices := r.reclaimUnclaimedMocksForEmptyTests("test-set-0", []*models.TestCase{tc1, tc2}, expected, nil, mapped, nil, nil, nil, []*models.Mock{m10, mOutside})
		if len(notices) != 0 {
			t.Fatalf("unexpected notices: %+v", notices)
		}
		if len(expected["test-1"]) != 0 {
			t.Fatalf("genuine 0-call test must stay strictly empty, got %+v", expected["test-1"])
		}
	})
}

func TestReclaimUnclaimedMocksForEmptyTests_TwoOverlappingTestsKeepDefaultStrictWithNotice(t *testing.T) {
	base := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)

	tc1 := &models.TestCase{
		Kind:     models.HTTP,
		Name:     "overlap-empty-1",
		HTTPReq:  models.HTTPReq{Timestamp: base.Add(100 * time.Millisecond)},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(250 * time.Millisecond)},
	}
	tc2 := &models.TestCase{
		Kind:     models.HTTP,
		Name:     "overlap-empty-2",
		HTTPReq:  models.HTTPReq{Timestamp: base.Add(150 * time.Millisecond)},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(300 * time.Millisecond)},
	}
	mShared := httpMockAt("mock-10", "http://127.0.0.1:19091/upstream/item/1", `{"id":1}`, base.Add(200*time.Millisecond))

	t.Run("two_empty_tests_overlapping", func(t *testing.T) {
		tcMapped := &models.TestCase{
			Kind:     models.HTTP,
			Name:     "mapped-later",
			HTTPReq:  models.HTTPReq{Timestamp: base.Add(500 * time.Millisecond)},
			HTTPResp: models.HTTPResp{Timestamp: base.Add(600 * time.Millisecond)},
		}
		mLater := httpMockAt("mock-later", "http://127.0.0.1:19091/upstream/item/9", `{"id":9}`, base.Add(520*time.Millisecond))
		expected := map[string][]models.MockEntry{
			"overlap-empty-1": {},
			"overlap-empty-2": {},
			"mapped-later":    {{Name: "mock-later", Kind: "Http"}},
		}
		mapped := map[string]bool{"mock-later": true}
		core, logs := observer.New(zapcore.WarnLevel)
		r := &Replayer{logger: zap.New(core), config: config.New()}

		notices := r.reclaimUnclaimedMocksForEmptyTests("test-set-0", []*models.TestCase{tc1, tc2, tcMapped}, expected, nil, mapped, nil, nil, nil, []*models.Mock{mShared, mLater})

		// Neither test may silently claim mock-10: today's strict default
		// behavior is preserved (empty -> fail closed, never a silent wrong green).
		if len(expected["overlap-empty-1"]) != 0 || len(expected["overlap-empty-2"]) != 0 {
			t.Fatalf("overlapping tests must NOT be auto-assigned ambiguous mock: %+v", expected)
		}
		if logs.Len() != 1 {
			t.Fatalf("expected 1 WARN log for ambiguous overlap, got %d: %+v", logs.Len(), logs.All())
		}
		for _, id := range []string{"overlap-empty-1", "overlap-empty-2"} {
			notice := notices[id]
			if !strings.Contains(notice, "mock-10") || !strings.Contains(notice, "overlap-empty-1") || !strings.Contains(notice, "overlap-empty-2") {
				t.Fatalf("notice for %s missing mock/test details: %q", id, notice)
			}
		}

		// End-to-end MockManager: both tests see 0 mocks (fail closed, never silent green).
		plan := newExactPlan(expected, nil, []*models.Mock{mShared})
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow([]*models.Mock{mShared}, nil, base, base.Add(time.Minute))
		for _, id := range []string{"overlap-empty-1", "overlap-empty-2"} {
			if len(plan.owned[id]) != 0 {
				t.Fatalf("plan.owned[%s] = %v, want []", id, plan.owned[id])
			}
			mm.ServeExactTest(id, nil)
			got, err := mm.GetPerTestMocksInWindow()
			if err != nil || len(got) != 0 {
				t.Fatalf("%s saw %d mocks (err=%v), want 0 (fail closed)", id, len(got), err)
			}
		}
	})

	t.Run("empty_test_overlapping_mapped_test", func(t *testing.T) {
		mMapped := httpMockAt("mock-20", "http://127.0.0.1:19091/upstream/item/2", `{"id":2}`, base.Add(220*time.Millisecond))
		expected := map[string][]models.MockEntry{
			"overlap-empty-1": {},
			"overlap-empty-2": {{Name: "mock-20", Kind: "Http"}},
		}
		mapped := map[string]bool{"mock-20": true}
		r := &Replayer{logger: zap.NewNop(), config: config.New()}

		notices := r.reclaimUnclaimedMocksForEmptyTests("test-set-0", []*models.TestCase{tc1, tc2}, expected, nil, mapped, nil, nil, nil, []*models.Mock{mShared, mMapped})
		if len(expected["overlap-empty-1"]) != 0 {
			t.Fatalf("empty test overlapping mapped test must not silently claim mock-10, got %+v", expected["overlap-empty-1"])
		}
		if len(expected["overlap-empty-2"]) != 1 || expected["overlap-empty-2"][0].Name != "mock-20" {
			t.Fatalf("mapped test corrupted: %+v", expected["overlap-empty-2"])
		}
		if notices["overlap-empty-1"] == "" || notices["overlap-empty-2"] == "" {
			t.Fatalf("expected notices on both overlapping tests, got %+v", notices)
		}
	})
}

func TestReclaimUnclaimedMocksForEmptyTests_GRPC(t *testing.T) {
	base := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)

	grpcTC1 := &models.TestCase{
		Kind:     models.GRPC_EXPORT,
		Name:     "grpc-get-item-1",
		GrpcReq:  models.GrpcReq{Timestamp: base.Add(100 * time.Millisecond)},
		GrpcResp: models.GrpcResp{Timestamp: base.Add(200 * time.Millisecond)},
	}
	grpcTC2 := &models.TestCase{
		Kind:     models.GRPC_EXPORT,
		Name:     "grpc-get-item-2",
		GrpcReq:  models.GrpcReq{Timestamp: base.Add(300 * time.Millisecond)},
		GrpcResp: models.GrpcResp{Timestamp: base.Add(400 * time.Millisecond)},
	}
	grpcMock1 := &models.Mock{
		Name: "grpc-mock-1",
		Kind: models.GRPC_EXPORT,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(130 * time.Millisecond),
			ResTimestampMock: base.Add(160 * time.Millisecond),
		},
	}
	grpcMock2 := &models.Mock{
		Name: "grpc-mock-2",
		Kind: models.GRPC_EXPORT,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(330 * time.Millisecond),
			ResTimestampMock: base.Add(360 * time.Millisecond),
		},
	}

	t.Run("single_fitting_grpc_test_reclaims", func(t *testing.T) {
		expected := map[string][]models.MockEntry{
			"grpc-get-item-1": {},
			"grpc-get-item-2": {{Name: "grpc-mock-2", Kind: string(models.GRPC_EXPORT)}},
		}
		mapped := map[string]bool{"grpc-mock-2": true}
		r := &Replayer{logger: zap.NewNop(), config: config.New()}
		notices := r.reclaimUnclaimedMocksForEmptyTests("test-set-0", []*models.TestCase{grpcTC1, grpcTC2}, expected, nil, mapped, nil, nil, nil, []*models.Mock{grpcMock1, grpcMock2})
		if len(notices) != 0 {
			t.Fatalf("unexpected notices: %+v", notices)
		}
		if len(expected["grpc-get-item-1"]) != 1 || expected["grpc-get-item-1"][0].Name != "grpc-mock-1" {
			t.Fatalf("grpc-get-item-1 expected [grpc-mock-1], got %+v", expected["grpc-get-item-1"])
		}
	})

	t.Run("two_overlapping_grpc_tests_keep_default_strict_with_notice", func(t *testing.T) {
		grpcOverlap := &models.TestCase{
			Kind:     models.GRPC_EXPORT,
			Name:     "grpc-get-item-overlap",
			GrpcReq:  models.GrpcReq{Timestamp: base.Add(120 * time.Millisecond)},
			GrpcResp: models.GrpcResp{Timestamp: base.Add(220 * time.Millisecond)},
		}
		expected := map[string][]models.MockEntry{
			"grpc-get-item-1":       {},
			"grpc-get-item-overlap": {},
			"grpc-get-item-2":       {{Name: "grpc-mock-2", Kind: string(models.GRPC_EXPORT)}},
		}
		mapped := map[string]bool{"grpc-mock-2": true}
		r := &Replayer{logger: zap.NewNop(), config: config.New()}
		notices := r.reclaimUnclaimedMocksForEmptyTests("test-set-0", []*models.TestCase{grpcTC1, grpcOverlap, grpcTC2}, expected, nil, mapped, nil, nil, nil, []*models.Mock{grpcMock1, grpcMock2})
		if len(expected["grpc-get-item-1"]) != 0 || len(expected["grpc-get-item-overlap"]) != 0 {
			t.Fatalf("overlapping gRPC tests must not silently claim grpc-mock-1: %+v", expected)
		}
		if !strings.Contains(notices["grpc-get-item-1"], "grpc-mock-1") || !strings.Contains(notices["grpc-get-item-overlap"], "grpc-mock-1") {
			t.Fatalf("expected overlap notices on both gRPC tests, got %+v", notices)
		}
	})
}

// TestReclaimUnclaimedMocksForEmptyTests_RealReleasedV31323StaticDedupRecording
// loads a real recording produced by released enterprise v3.13.23 with
// --static-dedup (non-sync) through the real YAML readers (testdb, mockdb,
// mapdb) and verifies both real shapes:
//   - k8s-proxy shape: Test #1 explicitly listed with `mock_entries: []`
//   - CLI shape: Test #1 omitted from mappings.yaml
//
// In both shapes, ONLY Test #1's in-window unclaimed mock (mock-0) is
// reclaimed into get-http-item-by-id-1's strict Owned mocks; the static-dedup
// duplicate's unclaimed mock (mock-1, outside Test #1's window) is NOT pulled
// in; and get-http-order-by-id-1 retains ONLY its mapped mock-2.
func TestReclaimUnclaimedMocksForEmptyTests_RealReleasedV31323StaticDedupRecording(t *testing.T) {
	const tc1YAML = `version: api.keploy.io/v1beta1
kind: Http
name: get-http-item-by-id-1
spec:
  metadata: {}
  req:
    method: GET
    proto_major: 1
    proto_minor: 1
    url: http://127.0.0.1:58037/http/item/1
    header:
      Accept: '*/*'
      Host: 127.0.0.1:58037
      User-Agent: curl/8.14.1
    body: ""
    timestamp: 2026-12-24T01:58:29.130838504+05:30
  resp:
    status_code: 200
    header:
      Content-Length: "65"
      Content-Type: application/json
    body: '{"item":{"id":"1","kind":"item","source":"real-v31323-upstream"}}'
    status_message: OK
    proto_major: 0
    proto_minor: 0
    timestamp: 2026-12-24T01:58:29.133133865+05:30
  objects: []
  created: 1798057709
  app_port: 58037
`
	const tc2YAML = `version: api.keploy.io/v1beta1
kind: Http
name: get-http-order-by-id-1
spec:
  metadata: {}
  req:
    method: GET
    proto_major: 1
    proto_minor: 1
    url: http://127.0.0.1:58037/http/order/2
    header:
      Accept: '*/*'
      Host: 127.0.0.1:58037
      User-Agent: curl/8.14.1
    body: ""
    timestamp: 2026-12-24T01:58:29.956127224+05:30
  resp:
    status_code: 200
    header:
      Content-Length: "67"
      Content-Type: application/json
    body: '{"order":{"id":"2","kind":"order","source":"real-v31323-upstream"}}'
    status_message: OK
    proto_major: 0
    proto_minor: 0
    timestamp: 2026-12-24T01:58:29.957060268+05:30
  objects: []
  created: 1798057709
  app_port: 58037
`
	const mocksYAML = `version: api.keploy.io/v1beta1
kind: Http
name: mock-0
spec:
    metadata:
        connID: "0"
        destAddr: 127.0.0.1:37949
        lifetime: perTest
        name: Http
        operation: GET
        type: HTTP_CLIENT
    req:
        method: GET
        proto_major: 1
        proto_minor: 1
        url: /upstream/item/1
        header:
            Accept-Encoding: gzip
            Host: 127.0.0.1:37949
            User-Agent: Go-http-client/1.1
        body: ""
        timestamp: 0001-01-01T00:00:00Z
    resp:
        status_code: 200
        header:
            Content-Length: "56"
            Content-Type: application/json
        body: '{"id":"1","kind":"item","source":"real-v31323-upstream"}'
        status_message: ""
        proto_major: 0
        proto_minor: 0
        timestamp: 0001-01-01T00:00:00Z
    objects: []
    created: 1798057709
    reqTimestampMock: 2026-12-24T01:58:29.132580662+05:30
    resTimestampMock: 2026-12-24T01:58:29.132881683+05:30
connectionId: "0"
---
version: api.keploy.io/v1beta1
kind: Http
name: mock-1
spec:
    metadata:
        connID: "0"
        destAddr: 127.0.0.1:37949
        lifetime: perTest
        name: Http
        operation: GET
        type: HTTP_CLIENT
    req:
        method: GET
        proto_major: 1
        proto_minor: 1
        url: /upstream/item/1
        header:
            Accept-Encoding: gzip
            Host: 127.0.0.1:37949
            User-Agent: Go-http-client/1.1
        body: ""
        timestamp: 0001-01-01T00:00:00Z
    resp:
        status_code: 200
        header:
            Content-Length: "56"
            Content-Type: application/json
        body: '{"id":"1","kind":"item","source":"real-v31323-upstream"}'
        status_message: ""
        proto_major: 0
        proto_minor: 0
        timestamp: 0001-01-01T00:00:00Z
    objects: []
    created: 1798057709
    reqTimestampMock: 2026-12-24T01:58:29.545316687+05:30
    resTimestampMock: 2026-12-24T01:58:29.545562809+05:30
connectionId: "0"
---
version: api.keploy.io/v1beta1
kind: Http
name: mock-2
spec:
    metadata:
        connID: "0"
        destAddr: 127.0.0.1:37949
        lifetime: perTest
        name: Http
        operation: GET
        type: HTTP_CLIENT
    req:
        method: GET
        proto_major: 1
        proto_minor: 1
        url: /upstream/order/2
        header:
            Accept-Encoding: gzip
            Host: 127.0.0.1:37949
            User-Agent: Go-http-client/1.1
        body: ""
        timestamp: 0001-01-01T00:00:00Z
    resp:
        status_code: 200
        header:
            Content-Length: "57"
            Content-Type: application/json
        body: '{"id":"2","kind":"order","source":"real-v31323-upstream"}'
        status_message: ""
        proto_major: 0
        proto_minor: 0
        timestamp: 0001-01-01T00:00:00Z
    objects: []
    created: 1798057709
    reqTimestampMock: 2026-12-24T01:58:29.956604626+05:30
    resTimestampMock: 2026-12-24T01:58:29.956847517+05:30
connectionId: "0"
`
	variants := []struct {
		name         string
		mappingsYAML string
		selectedOnly bool
	}{
		{
			name: "k8s_proxy_explicit_empty_mocks_list",
			mappingsYAML: `version: api.keploy.io/v1beta1
kind: TestMocksMapping
test_set_id: test-set-0
tests:
    - id: get-http-item-by-id-1
      mock_entries: []
    - id: get-http-order-by-id-1
      mock_entries:
        - name: mock-2
          kind: Http
          timestamp: 1798057709
          reqTimestampMock: "2026-12-24T01:58:29.956604626+05:30"
          resTimestampMock: "2026-12-24T01:58:29.956847517+05:30"
`,
		},
		{
			name: "k8s_proxy_explicit_empty_selected_only_test1",
			mappingsYAML: `version: api.keploy.io/v1beta1
kind: TestMocksMapping
test_set_id: test-set-0
tests:
    - id: get-http-item-by-id-1
      mock_entries: []
    - id: get-http-order-by-id-1
      mock_entries:
        - name: mock-2
          kind: Http
          timestamp: 1798057709
          reqTimestampMock: "2026-12-24T01:58:29.956604626+05:30"
          resTimestampMock: "2026-12-24T01:58:29.956847517+05:30"
`,
			selectedOnly: true,
		},
		{
			name: "cli_omitted_test1_entry",
			mappingsYAML: `version: api.keploy.io/v1beta1
kind: TestMocksMapping
test_set_id: test-set-0
tests:
    - id: get-http-order-by-id-1
      mock_entries:
        - name: mock-2
          kind: Http
          timestamp: 1798057709
          reqTimestampMock: "2026-12-24T01:58:29.956604626+05:30"
          resTimestampMock: "2026-12-24T01:58:29.956847517+05:30"
`,
		},
	}

	for _, tc := range variants {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			setDir := filepath.Join(root, "test-set-0")
			testsDir := filepath.Join(setDir, "tests")
			if err := os.MkdirAll(testsDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(testsDir, "get-http-item-by-id-1.yaml"), []byte(tc1YAML), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(testsDir, "get-http-order-by-id-1.yaml"), []byte(tc2YAML), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte(mocksYAML), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(setDir, "mappings.yaml"), []byte(tc.mappingsYAML), 0o644); err != nil {
				t.Fatal(err)
			}

			cfg := config.New()
			cfg.Path = root
			r := &Replayer{
				logger:    zap.NewNop(),
				config:    cfg,
				testDB:    testdb.New(zap.NewNop(), root),
				mockDB:    mockdb.New(zap.NewNop(), root, "mocks"),
				mappingDB: mapdb.New(zap.NewNop(), root, "mappings"),
			}

			ctx := context.Background()
			cases, err := r.testDB.GetTestCases(ctx, "test-set-0")
			if err != nil || len(cases) != 2 {
				t.Fatalf("GetTestCases len=%d err=%v", len(cases), err)
			}
			expected, workerScope, conc, _, _, err := r.provenMappingsOf(ctx, "test-set-0")
			if err != nil {
				t.Fatalf("provenMappingsOf: %v", err)
			}
			mocksThatHaveMappings := map[string]bool{}
			mocksWeNeed := map[string]bool{}
			for tid, ms := range expected {
				for _, m := range ms {
					mocksThatHaveMappings[m.Name] = true
					if !tc.selectedOnly || tid == "get-http-item-by-id-1" {
						mocksWeNeed[m.Name] = true
					}
				}
			}
			filtered, unfiltered, _, _, skipped, err := r.loadTestSetMocks(ctx, "test-set-0", mocksThatHaveMappings, mocksWeNeed)
			if err != nil {
				t.Fatalf("loadTestSetMocks: %v", err)
			}
			absentFB, conc := r.scopeAbsentTestCasesWithRecordInfo("test-set-0", cases, expected, workerScope, mocksThatHaveMappings, nil, conc, skipped.windowed, false, filtered, unfiltered)
			notices := r.reclaimUnclaimedMocksForEmptyTests("test-set-0", cases, expected, workerScope, mocksThatHaveMappings, nil, conc, skipped.windowed, filtered, unfiltered)

			if len(absentFB) != 0 {
				t.Fatalf("expected nil absentFallback (window reclaim should assign Owned directly), got %+v", absentFB)
			}
			if len(notices) != 0 {
				t.Fatalf("expected no ambiguity notices for non-overlapping v3.13.23 recording, got %+v", notices)
			}
			if len(expected["get-http-item-by-id-1"]) != 1 || expected["get-http-item-by-id-1"][0].Name != "mock-0" {
				t.Fatalf("get-http-item-by-id-1 expected [mock-0] (NOT duplicate mock-1), got %+v", expected["get-http-item-by-id-1"])
			}
			if len(expected["get-http-order-by-id-1"]) != 1 || expected["get-http-order-by-id-1"][0].Name != "mock-2" {
				t.Fatalf("get-http-order-by-id-1 expected [mock-2], got %+v", expected["get-http-order-by-id-1"])
			}

			plan := newExactPlanWithExcluded(expected, workerScope, nil, filtered, unfiltered)
			if !reflect.DeepEqual(plan.owned["get-http-item-by-id-1"], []string{"mock-0"}) {
				t.Fatalf("plan.owned[get-http-item-by-id-1] = %v, want [mock-0]", plan.owned["get-http-item-by-id-1"])
			}
			if !tc.selectedOnly && !reflect.DeepEqual(plan.owned["get-http-order-by-id-1"], []string{"mock-2"}) {
				t.Fatalf("plan.owned[get-http-order-by-id-1] = %v, want [mock-2]", plan.owned["get-http-order-by-id-1"])
			}
		})
	}
}

func TestReclaimUnclaimedMocksForEmptyTests_MultipleMocksInOneEmptyWindowAndDistinctNotices(t *testing.T) {
	base := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)

	tc1 := &models.TestCase{
		Kind:     models.HTTP,
		Name:     "test-multi-egress",
		HTTPReq:  models.HTTPReq{Timestamp: base.Add(100 * time.Millisecond)},
		HTTPResp: models.HTTPResp{Timestamp: base.Add(300 * time.Millisecond)},
	}
	m0 := httpMockAt("mock-0", "http://127.0.0.1:19091/step/1", `{"step":1}`, base.Add(140*time.Millisecond))
	m1 := httpMockAt("mock-1", "http://127.0.0.1:19091/step/2", `{"step":2}`, base.Add(220*time.Millisecond))

	expected := map[string][]models.MockEntry{
		"test-multi-egress": {},
	}
	r := &Replayer{logger: zap.NewNop(), config: config.New()}
	notices := r.reclaimUnclaimedMocksForEmptyTests("test-set-0", []*models.TestCase{tc1}, expected, nil, nil, nil, nil, nil, []*models.Mock{m1, m0})
	if len(notices) != 0 {
		t.Fatalf("unexpected notices: %+v", notices)
	}
	if len(expected["test-multi-egress"]) != 2 || expected["test-multi-egress"][0].Name != "mock-0" || expected["test-multi-egress"][1].Name != "mock-1" {
		t.Fatalf("expected [mock-0, mock-1] in recorded order, got %+v", expected["test-multi-egress"])
	}

	// Distinct notices for the same (testSetID, testCaseName) must BOTH be
	// recorded in the summary while exact retries remain deduplicated.
	n1 := "test-1 is not in mappings.yaml: answered from the whole test set"
	n2 := "test-1: unclaimed recorded mock(s) [mock-9] lie inside overlapping recorded windows (test-1, test-2); kept default strict mapping without auto-assigning"
	if !r.recordMappingNotice("test-set-0", "test-1", n1) {
		t.Fatal("first notice should be recorded")
	}
	if r.recordMappingNotice("test-set-0", "test-1", n1) {
		t.Fatal("duplicate retry of first notice should be deduplicated")
	}
	if !r.recordMappingNotice("test-set-0", "test-1", n2) {
		t.Fatal("distinct overlap notice for the same test must not be dropped")
	}
	summary := r.mappingNoticesSummary()
	if !strings.Contains(summary, n1) || !strings.Contains(summary, n2) {
		t.Fatalf("summary missing distinct notices: %q", summary)
	}
}
