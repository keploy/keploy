package http

import (
	"context"
	"fmt"
	nethttp "net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func mkBucketTestMock(name, method, rawURL string, hdr map[string]string, body, respBody string, lifetime models.Lifetime, ts time.Time) *models.Mock {
	reqHdr := make(map[string]string, len(hdr)+1)
	for k, v := range hdr {
		reqHdr[k] = v
	}
	if _, ok := reqHdr["Content-Length"]; !ok && len(body) > 0 {
		reqHdr["Content-Length"] = strconv.Itoa(len(body))
	}
	metaLifetime := models.MetadataLifetimePerTest
	isFiltered := true
	if lifetime == models.LifetimeSession {
		metaLifetime = models.MetadataLifetimeSession
		isFiltered = false
	}
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "HttpClient",
				models.MetadataLifetimeKey: metaLifetime,
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(method),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        rawURL,
				Header:     reqHdr,
				Body:       body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": strconv.Itoa(len(respBody)),
				},
				Body: respBody,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: isFiltered,
			Lifetime:   lifetime,
		},
	}
	m.DeriveLifetime()
	return m
}

// bucketTestSharedDb mirrors MockManager's ExactView + SharedReads behavior for one
// open test: OwnedRecordings returns the immutable full slice of own mocks,
// while per-test reads shrink as own mocks are consumed and shared worker /
// start-up mocks remain visible beside them.
type bucketTestSharedDb struct {
	*mockMemDb
	mu        sync.Mutex
	gen       uint64
	view      uint64
	ownAll    []*models.Mock
	ownSet    map[*models.Mock]bool
	sharedPT  []*models.Mock
	sharedSes []*models.Mock
	consumed  map[string]bool
	bgSet     map[string]bool
	appClock  time.Time
}

func newBucketTestSharedDb(own, sharedPerTest, sharedSession []*models.Mock) *bucketTestSharedDb {
	ownSet := make(map[*models.Mock]bool, len(own))
	for _, m := range own {
		ownSet[m] = true
	}
	return &bucketTestSharedDb{
		mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
		gen:       1,
		view:      1,
		ownAll:    slices.Clone(own),
		ownSet:    ownSet,
		sharedPT:  slices.Clone(sharedPerTest),
		sharedSes: slices.Clone(sharedSession),
		consumed:  make(map[string]bool),
	}
}

func (d *bucketTestSharedDb) ExactMatchingArmed() bool { return true }
func (d *bucketTestSharedDb) ExactServing() bool       { return true }
func (d *bucketTestSharedDb) DeclaresSources() bool    { return false }

func (d *bucketTestSharedDb) StagingGeneration() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.gen
}

func (d *bucketTestSharedDb) StagingGenerationByKind(models.Kind) uint64 {
	return d.StagingGeneration()
}

func (d *bucketTestSharedDb) SharedGeneration(models.Kind) (integrations.SharedGen, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return integrations.SharedGen{View: d.view, Store: d.gen}, true
}

func (d *bucketTestSharedDb) OwnedByOpenTest(m *models.Mock) bool {
	return d.ownSet[m]
}

func (d *bucketTestSharedDb) OwnedRecordings() (uint64, []*models.Mock, bool) {
	return d.view, d.ownAll, true
}

func (d *bucketTestSharedDb) OwnedUnanswered() ([]*models.Mock, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*models.Mock, 0, len(d.ownAll))
	for _, m := range d.ownAll {
		if !d.consumed[m.Name] {
			out = append(out, m)
		}
	}
	return out, true
}

func (d *bucketTestSharedDb) OwnedUnansweredAt(view uint64, at []int) ([]int, bool) {
	if view != d.view {
		return nil, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]int, 0, len(at))
	for _, idx := range at {
		if idx >= 0 && idx < len(d.ownAll) && !d.consumed[d.ownAll[idx].Name] {
			out = append(out, idx)
		}
	}
	return out, true
}

func (d *bucketTestSharedDb) SharedMocks() ([]*models.Mock, []*models.Mock, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	pt := make([]*models.Mock, 0, len(d.sharedPT))
	for _, m := range d.sharedPT {
		if !d.consumed[m.Name] {
			pt = append(pt, m)
		}
	}
	ses := make([]*models.Mock, 0, len(d.sharedSes))
	for _, m := range d.sharedSes {
		if !d.consumed[m.Name] {
			ses = append(ses, m)
		}
	}
	return pt, ses, true
}

func (d *bucketTestSharedDb) GetFilteredMocks() ([]*models.Mock, error) {
	return d.GetPerTestMocksInWindow()
}

func (d *bucketTestSharedDb) GetUnFilteredMocks() ([]*models.Mock, error) {
	return d.GetSessionMocks()
}

func (d *bucketTestSharedDb) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*models.Mock, 0, len(d.ownAll)+len(d.sharedPT))
	for _, m := range d.ownAll {
		if !d.consumed[m.Name] {
			out = append(out, m)
		}
	}
	for _, m := range d.sharedPT {
		if !d.consumed[m.Name] {
			out = append(out, m)
		}
	}
	return out, nil
}

func (d *bucketTestSharedDb) GetSessionMocks() ([]*models.Mock, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*models.Mock, 0, len(d.ownAll)+len(d.sharedSes))
	for _, m := range d.ownAll {
		if !d.consumed[m.Name] {
			out = append(out, m)
		}
	}
	for _, m := range d.sharedSes {
		if !d.consumed[m.Name] {
			out = append(out, m)
		}
	}
	return out, nil
}

func (d *bucketTestSharedDb) DeleteFilteredMock(m models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.consumed[m.Name] = true
	return true
}

func (d *bucketTestSharedDb) DeleteUnFilteredMock(m models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.consumed[m.Name] = true
	return true
}

func (d *bucketTestSharedDb) UpdateUnFilteredMock(oldM, _ *models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if oldM != nil && oldM.TestModeInfo.Lifetime == models.LifetimePerTest {
		d.consumed[oldM.Name] = true
	}
	return true
}

func (d *bucketTestSharedDb) MockSpent(name string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.consumed[name]
}

func (d *bucketTestSharedDb) AppClockNow(real time.Time) (time.Time, bool) {
	if !d.appClock.IsZero() {
		return d.appClock, true
	}
	return real, false
}

func (d *bucketTestSharedDb) InBackground(name string) bool {
	return d.bgSet[name]
}

// bucketTestNoExactViewDb models a whole-pool shrinking store without ExactView /
// SharedReads (like keploy mock replay), so dynIx is nil on the first call and
// evaluateCandidates runs directly on the whole pool.
type bucketTestNoExactViewDb struct {
	*mockMemDb
	mu  sync.Mutex
	gen uint64
}

func (d *bucketTestNoExactViewDb) ExactMatchingArmed() bool { return true }
func (d *bucketTestNoExactViewDb) ExactServing() bool       { return false }
func (d *bucketTestNoExactViewDb) StagingGeneration() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.gen
}
func (d *bucketTestNoExactViewDb) StagingGenerationByKind(models.Kind) uint64 {
	return d.StagingGeneration()
}
func (d *bucketTestNoExactViewDb) GetFilteredMocks() ([]*models.Mock, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.mocks), nil
}
func (d *bucketTestNoExactViewDb) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	return d.GetFilteredMocks()
}
func (d *bucketTestNoExactViewDb) GetUnFilteredMocks() ([]*models.Mock, error) { return nil, nil }
func (d *bucketTestNoExactViewDb) GetSessionMocks() ([]*models.Mock, error)    { return nil, nil }
func (d *bucketTestNoExactViewDb) DeleteFilteredMock(m models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, cur := range d.mocks {
		if cur != nil && cur.Name == m.Name {
			d.mocks = append(d.mocks[:i], d.mocks[i+1:]...)
			d.gen++
			return true
		}
	}
	return false
}
func (d *bucketTestNoExactViewDb) DeleteUnFilteredMock(m models.Mock) bool {
	return d.DeleteFilteredMock(m)
}

// TestStrictHTTP_StartupRecordingBesideTwoOwnCallsOnSamePath verifies startup fallback
// is fixed: when an open test owns >= 2 recordings on POST / (e.g. DynamoDB)
// and a start-up / worker AWS STS POST / recording sits alongside them in the
// pool, a live STS refresh with a new RoleSessionName inside the open test must
// still judge and serve the start-up STS recording (for small pools <= 16,
// large pools > 16, and > 64 own recordings on the same path).
func TestStrictHTTP_StartupRecordingBesideTwoOwnCallsOnSamePath(t *testing.T) {
	prevV := integrations.ExactViewVerify.Swap(false)
	defer integrations.ExactViewVerify.Store(prevV)

	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	makeDDB := func(i int) *models.Mock {
		body := fmt.Sprintf(`{"TableName":"orders","Key":{"id":{"S":"ord-%d"}}}`, i)
		return mkBucketTestMock(
			fmt.Sprintf("own-ddb-%d", i),
			nethttp.MethodPost,
			"http://aws.local/",
			map[string]string{
				"Host":         "aws.local",
				"Content-Type": "application/x-amz-json-1.0",
				"X-Amz-Target": "DynamoDB_20120810.GetItem",
			},
			body,
			fmt.Sprintf(`{"Item":{"id":{"S":"ord-%d"}}}`, i),
			models.LifetimePerTest,
			recAt.Add(time.Duration(i+1)*time.Second),
		)
	}
	makeSTS := func() *models.Mock {
		body := "Action=AssumeRoleWithWebIdentity&RoleArn=arn%3Aaws%3Aiam%3A%3A123456789012%3Arole%2Fapp&RoleSessionName=11111111-1111-4111-8111-000000000001&Version=2011-06-15"
		return mkBucketTestMock(
			"startup-sts",
			nethttp.MethodPost,
			"http://aws.local/",
			map[string]string{
				"Host":         "aws.local",
				"Content-Type": "application/x-www-form-urlencoded",
			},
			body,
			`{"Credentials":{"SessionToken":"sts-ok"}}`,
			models.LifetimeSession,
			recAt,
		)
	}

	cases := []struct {
		name          string
		ownDDBCount   int
		extraOtherOwn int
	}{
		{name: "small_pool_le_16", ownDDBCount: 2, extraOtherOwn: 0},
		{name: "large_pool_gt_16", ownDDBCount: 2, extraOtherOwn: 20},
		{name: "own_over_64_beside_startup", ownDDBCount: 70, extraOtherOwn: 0},
	}

	parsedURL, _ := url.Parse("http://aws.local/")
	liveSTSBody := "Action=AssumeRoleWithWebIdentity&RoleArn=arn%3Aaws%3Aiam%3A%3A123456789012%3Arole%2Fapp&RoleSessionName=22222222-2222-4222-8222-000000000002&Version=2011-06-15"

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			own := make([]*models.Mock, 0, tc.ownDDBCount+tc.extraOtherOwn)
			for i := 0; i < tc.ownDDBCount; i++ {
				own = append(own, makeDDB(i))
			}
			for i := 0; i < tc.extraOtherOwn; i++ {
				own = append(own, mkBucketTestMock(
					fmt.Sprintf("other-%d", i),
					nethttp.MethodPost,
					"http://aws.local/v1/other",
					map[string]string{"Host": "aws.local", "Content-Type": "application/json"},
					fmt.Sprintf(`{"n":%d}`, i),
					`{"ok":true}`,
					models.LifetimePerTest,
					recAt.Add(time.Duration(200+i)*time.Millisecond),
				))
			}
			sts := makeSTS()
			db := newBucketTestSharedDb(own, []*models.Mock{sts}, []*models.Mock{sts})
			db.bgSet = map[string]bool{sts.Name: true}
			h := New(zap.NewNop()).(*HTTP)

			in := &req{
				method: nethttp.MethodPost,
				url:    parsedURL,
				header: nethttp.Header{
					"Host":           {"aws.local"},
					"Content-Type":   {"application/x-www-form-urlencoded"},
					"Content-Length": {strconv.Itoa(len(liveSTSBody))},
				},
				body: []byte(liveSTSBody),
			}
			ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
			if err != nil {
				t.Fatalf("match error: %v", err)
			}
			if !ok || stub == nil {
				t.Fatalf("expected startup-sts to be served, got ok=%v stub=%v", ok, stub)
			}
			if stub.Name != "startup-sts" {
				t.Fatalf("served %q, want startup-sts", stub.Name)
			}
		})
	}
}

// TestStrictHTTP_RouteFilterSkipsForeignSameDepthBodies verifies segment and whole-pool route filtering
// fixed: 1,000 large (50 KB JSON) recordings of a foreign route at the same
// method and segment depth (POST /v1/batch) must trigger 0 body parses and 0
// judge runs when matching POST /v1/charges (both via segBucket and via the
// whole-pool fallback), while dynamic path-segment routes still match via
// segBucket without parsing foreign same-depth bodies.
func TestStrictHTTP_RouteFilterSkipsForeignSameDepthBodies(t *testing.T) {
	prevV := integrations.ExactViewVerify.Swap(false)
	defer integrations.ExactViewVerify.Store(prevV)

	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	pad := strings.Repeat("x", 50*1024)

	buildForeignBatch := func(rawURL string, n int) []*models.Mock {
		out := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			body := fmt.Sprintf(`{"eventId":"11111111-1111-4111-8111-%012d","payload":%q}`, i, pad)
			out[i] = mkBucketTestMock(
				fmt.Sprintf("batch-%d", i),
				nethttp.MethodPost,
				rawURL,
				map[string]string{"Host": "api.local", "Content-Type": "application/json"},
				body,
				`{"flushed":true}`,
				models.LifetimePerTest,
				recAt.Add(time.Duration(i)*time.Millisecond),
			)
		}
		return out
	}

	t.Run("seg_bucket_worker_scope_1000_large_batch_zero_parses", func(t *testing.T) {
		foreign := buildForeignBatch("http://api.local/v1/batch", 1000)
		charges := mkBucketTestMock(
			"charges-1",
			nethttp.MethodPost,
			"http://api.local/v1/charges",
			map[string]string{"Host": "api.local", "Content-Type": "application/json"},
			`{"password_hash":"$2a$10$aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`,
			`{"charge":"ok"}`,
			models.LifetimePerTest,
			recAt.Add(2*time.Second),
		)
		db := newBucketTestSharedDb([]*models.Mock{charges}, foreign, nil)
		h := New(zap.NewNop()).(*HTTP)

		var batchParses atomic.Int64
		hook := func(m *models.Mock) {
			if m != nil && strings.HasPrefix(m.Name, "batch-") {
				batchParses.Add(1)
			}
		}
		equalLeafExtractHook.Store(&hook)
		defer equalLeafExtractHook.Store(nil)

		parsedURL, _ := url.Parse("http://api.local/v1/charges")
		liveBody := `{"password_hash":"$2a$10$bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}`
		in := &req{
			method: nethttp.MethodPost,
			url:    parsedURL,
			header: nethttp.Header{
				"Host":           {"api.local"},
				"Content-Type":   {"application/json"},
				"Content-Length": {strconv.Itoa(len(liveBody))},
			},
			body: []byte(liveBody),
		}

		beforeJudged := strictDynamicJudged.Load()
		ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
		judged := strictDynamicJudged.Load() - beforeJudged
		if err != nil || !ok || stub == nil || stub.Name != "charges-1" {
			t.Fatalf("expected charges-1, got ok=%v stub=%v err=%v", ok, stub, err)
		}
		if got := batchParses.Load(); got != 0 {
			t.Fatalf("foreign POST /v1/batch bodies parsed = %d, want 0", got)
		}
		if judged != 1 {
			t.Fatalf("judged = %d, want 1 (0 foreign judge runs)", judged)
		}
	})

	t.Run("seg_bucket_dynamic_path_segment_matches_with_zero_foreign_parses", func(t *testing.T) {
		foreign := buildForeignBatch("http://api.local/v1/analytics/flush/events", 1000)
		recUser1 := mkBucketTestMock(
			"user-orders-1",
			nethttp.MethodPost,
			"http://api.local/v1/users/11111111-1111-4111-8111-000000000001/orders",
			map[string]string{"Host": "api.local", "Content-Type": "application/json"},
			`{"item":"book","qty":1}`,
			`{"order":"u1"}`,
			models.LifetimePerTest,
			recAt.Add(2*time.Second),
		)
		recUser2 := mkBucketTestMock(
			"user-orders-2",
			nethttp.MethodPost,
			"http://api.local/v1/users/11111111-1111-4111-8111-000000000002/orders",
			map[string]string{"Host": "api.local", "Content-Type": "application/json"},
			`{"item":"pen","qty":2}`,
			`{"order":"u2"}`,
			models.LifetimePerTest,
			recAt.Add(3*time.Second),
		)
		db := newBucketTestSharedDb([]*models.Mock{recUser1, recUser2}, foreign, nil)
		h := New(zap.NewNop()).(*HTTP)

		var batchParses atomic.Int64
		hook := func(m *models.Mock) {
			if m != nil && strings.HasPrefix(m.Name, "batch-") {
				batchParses.Add(1)
			}
		}
		equalLeafExtractHook.Store(&hook)
		defer equalLeafExtractHook.Store(nil)

		parsedURL, _ := url.Parse("http://api.local/v1/users/22222222-2222-4222-8222-000000000099/orders")
		liveBody := `{"item":"pen","qty":2}`
		in := &req{
			method: nethttp.MethodPost,
			url:    parsedURL,
			header: nethttp.Header{
				"Host":           {"api.local"},
				"Content-Type":   {"application/json"},
				"Content-Length": {strconv.Itoa(len(liveBody))},
			},
			body: []byte(liveBody),
		}

		ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
		if err != nil || !ok || stub == nil || stub.Name != "user-orders-2" {
			t.Fatalf("expected user-orders-2, got ok=%v stub=%v err=%v", ok, stub, err)
		}
		if got := batchParses.Load(); got != 0 {
			t.Fatalf("foreign POST /v1/analytics/flush/events bodies parsed = %d, want 0", got)
		}
	})

	t.Run("whole_pool_without_exact_view_1000_large_batch_zero_parses", func(t *testing.T) {
		foreign := buildForeignBatch("http://api.local/v1/batch", 1000)
		charges := mkBucketTestMock(
			"charges-1",
			nethttp.MethodPost,
			"http://api.local/v1/charges",
			map[string]string{"Host": "api.local", "Content-Type": "application/json"},
			`{"password_hash":"$2a$10$aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`,
			`{"charge":"ok"}`,
			models.LifetimePerTest,
			recAt.Add(2*time.Second),
		)
		pool := append(foreign, charges)
		db := &bucketTestNoExactViewDb{
			mockMemDb: &mockMemDb{mocks: pool, updateUnFilteredReturn: true, deleteFilteredReturn: true},
			gen:       1,
		}
		h := New(zap.NewNop()).(*HTTP)

		var batchParses atomic.Int64
		hook := func(m *models.Mock) {
			if m != nil && strings.HasPrefix(m.Name, "batch-") {
				batchParses.Add(1)
			}
		}
		equalLeafExtractHook.Store(&hook)
		defer equalLeafExtractHook.Store(nil)

		parsedURL, _ := url.Parse("http://api.local/v1/charges")
		liveBody := `{"password_hash":"$2a$10$bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}`
		in := &req{
			method: nethttp.MethodPost,
			url:    parsedURL,
			header: nethttp.Header{
				"Host":           {"api.local"},
				"Content-Type":   {"application/json"},
				"Content-Length": {strconv.Itoa(len(liveBody))},
			},
			body: []byte(liveBody),
		}

		beforeJudged := strictDynamicJudged.Load()
		ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
		judged := strictDynamicJudged.Load() - beforeJudged
		if err != nil || !ok || stub == nil || stub.Name != "charges-1" {
			t.Fatalf("expected charges-1, got ok=%v stub=%v err=%v", ok, stub, err)
		}
		if got := batchParses.Load(); got != 0 {
			t.Fatalf("whole-pool foreign POST /v1/batch bodies parsed = %d, want 0", got)
		}
		if judged != 1 {
			t.Fatalf("whole-pool judged = %d, want 1", judged)
		}
	})
}

// TestStrictHTTP_OneKeyReusesOwnBucketAndNeverClobbersWildcard verifies unified bucket keys
// fixed:
//  1. Sequential calls on 30 POST /v1/items/batch JSON-array recordings build
//     exactELB ONCE and reuse it with 0 rebuilds across all 30 calls.
//  2. A wildcard (learned-URL) bucket evaluated with cursorKey == "" beside an
//     own exact bucket is never shadowed by exactELB.
func TestStrictHTTP_OneKeyReusesOwnBucketAndNeverClobbersWildcard(t *testing.T) {
	prevV := integrations.ExactViewVerify.Swap(false)
	defer integrations.ExactViewVerify.Store(prevV)

	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("reuses_own_bucket_across_30_array_calls", func(t *testing.T) {
		const nCalls = 30
		own := make([]*models.Mock, nCalls)
		for i := 0; i < nCalls; i++ {
			body := fmt.Sprintf(`{"batchId":"11111111-1111-4111-8111-%012d","items":[{"sku":"sku-%03d","qty":1}]}`, i, i)
			own[i] = mkBucketTestMock(
				fmt.Sprintf("batch-%d", i),
				nethttp.MethodPost,
				"http://api.local/v1/items/batch",
				map[string]string{"Host": "api.local", "Content-Type": "application/json"},
				body,
				fmt.Sprintf(`{"batch":%d}`, i),
				models.LifetimePerTest,
				recAt.Add(time.Duration(i)*time.Millisecond),
			)
		}
		db := newBucketTestSharedDb(own, nil, nil)
		h := New(zap.NewNop()).(*HTTP)
		parsedURL, _ := url.Parse("http://api.local/v1/items/batch")

		beforeBuilds := equalLeafBuildCount.Load()
		for i := 0; i < nCalls; i++ {
			liveBody := fmt.Sprintf(`{"batchId":"22222222-2222-4222-8222-%012d","items":[{"sku":"sku-%03d","qty":1}]}`, i, i)
			in := &req{
				method: nethttp.MethodPost,
				url:    parsedURL,
				header: nethttp.Header{
					"Host":           {"api.local"},
					"Content-Type":   {"application/json"},
					"Content-Length": {strconv.Itoa(len(liveBody))},
				},
				body: []byte(liveBody),
			}
			ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
			if err != nil || !ok || stub == nil {
				t.Fatalf("call %d not served: ok=%v stub=%v err=%v", i, ok, stub, err)
			}
			want := fmt.Sprintf(`{"batch":%d}`, i)
			if stub.Spec.HTTPResp.Body != want {
				t.Fatalf("call %d served %q, want %q", i, stub.Spec.HTTPResp.Body, want)
			}
		}
		builds := equalLeafBuildCount.Load() - beforeBuilds
		if builds != 1 {
			t.Fatalf("equalLeafBucket builds across %d array calls = %d, want 1 (0 rebuilds)", nCalls, builds)
		}
	})

	t.Run("wildcard_bucket_never_clobbered_by_exact_elb", func(t *testing.T) {
		own := make([]*models.Mock, 0, 22)
		for i := 0; i < 2; i++ {
			own = append(own, mkBucketTestMock(
				fmt.Sprintf("own-order-%d", i),
				nethttp.MethodPost,
				"http://api.local/v1/orders",
				map[string]string{"Host": "api.local", "Content-Type": "application/json"},
				fmt.Sprintf(`{"kind":"order","id":%d}`, i),
				fmt.Sprintf(`{"order":%d}`, i),
				models.LifetimePerTest,
				recAt.Add(time.Duration(i)*time.Millisecond),
			))
		}
		for i := 0; i < 20; i++ {
			own = append(own, mkBucketTestMock(
				fmt.Sprintf("pad-%d", i),
				nethttp.MethodGet,
				fmt.Sprintf("http://api.local/v1/pad/%d", i),
				map[string]string{"Host": "api.local"},
				"",
				`{"ok":true}`,
				models.LifetimePerTest,
				recAt.Add(time.Duration(10+i)*time.Millisecond),
			))
		}
		// Two learned-URL wildcard recordings in shared scope so wildBucket
		// has len >= 2 and enters evaluateCandidates(wildBucket, "", ...).
		wild1 := mkBucketTestMock(
			"wild-1",
			nethttp.MethodPost,
			"http://api.local/v1/legacy-a",
			map[string]string{"Host": "api.local", "Content-Type": "application/json"},
			`{"kind":"wild-other","requestId":"11111111-1111-4111-8111-000000000001"}`,
			`{"wild":1}`,
			models.LifetimeSession,
			recAt.Add(time.Second),
		)
		wild1.Spec.ReqBodyNoise = map[string][]string{"url.path.1": nil}
		wild2 := mkBucketTestMock(
			"wild-2",
			nethttp.MethodPost,
			"http://api.local/v1/legacy-b",
			map[string]string{"Host": "api.local", "Content-Type": "application/json"},
			`{"kind":"wild-target","requestId":"11111111-1111-4111-8111-000000000002"}`,
			`{"wild":2}`,
			models.LifetimeSession,
			recAt.Add(2*time.Second),
		)
		wild2.Spec.ReqBodyNoise = map[string][]string{"url.path.1": nil}

		db := newBucketTestSharedDb(own, []*models.Mock{wild1, wild2}, []*models.Mock{wild1, wild2})
		h := New(zap.NewNop()).(*HTTP)

		parsedURL, _ := url.Parse("http://api.local/v1/orders")
		liveBody := `{"kind":"wild-target","requestId":"22222222-2222-4222-8222-000000000099"}`
		in := &req{
			method: nethttp.MethodPost,
			url:    parsedURL,
			header: nethttp.Header{
				"Host":           {"api.local"},
				"Content-Type":   {"application/json"},
				"Content-Length": {strconv.Itoa(len(liveBody))},
			},
			body: []byte(liveBody),
		}
		ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
		if err != nil {
			t.Fatalf("match error: %v", err)
		}
		if !ok || stub == nil || stub.Name != "wild-2" {
			t.Fatalf("expected wild-2 from wildcard bucket, got ok=%v stub=%v", ok, stub)
		}
	})
}

func runHTTPFixedDate2000(tb testing.TB) (time.Duration, int64) {
	tb.Helper()
	prevV := integrations.ExactViewVerify.Swap(false)
	defer integrations.ExactViewVerify.Store(prevV)

	const nCalls = 2000
	recAt := time.Date(2026, 3, 10, 10, 0, 0, 0, time.UTC)
	replayAt := recAt.Add(24 * time.Hour)
	parsedURL, _ := url.Parse("http://billing.local/invoices")

	own := make([]*models.Mock, nCalls)
	for i := 0; i < nCalls; i++ {
		body := fmt.Sprintf(`{"invoiceId":"inv-%04d","amount":100,"dueDate":"2026-03-15"}`, i)
		own[i] = mkBucketTestMock(
			fmt.Sprintf("inv-%04d", i),
			nethttp.MethodPost,
			"http://billing.local/invoices",
			map[string]string{"Host": "billing.local", "Content-Type": "application/json"},
			body,
			fmt.Sprintf(`{"status":"ok","invoiceId":"inv-%04d"}`, i),
			models.LifetimePerTest,
			recAt.Add(time.Duration(i)*time.Millisecond),
		)
	}
	db := newBucketTestSharedDb(own, nil, nil)
	db.appClock = replayAt
	h := New(zap.NewNop()).(*HTTP)

	beforeJudged := strictDynamicJudged.Load()
	start := time.Now()
	for i := 0; i < nCalls; i++ {
		body := fmt.Sprintf(`{"invoiceId":"inv-%04d","amount":100,"dueDate":"2026-03-15"}`, i)
		in := &req{
			method: nethttp.MethodPost,
			url:    parsedURL,
			header: nethttp.Header{
				"Host":           {"billing.local"},
				"Content-Type":   {"application/json"},
				"Content-Length": {strconv.Itoa(len(body))},
			},
			body: []byte(body),
		}
		ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
		if err != nil || !ok || stub == nil {
			tb.Fatalf("invoice %d not served: ok=%v stub=%v err=%v", i, ok, stub, err)
		}
		want := fmt.Sprintf(`{"status":"ok","invoiceId":"inv-%04d"}`, i)
		if stub.Spec.HTTPResp.Body != want {
			tb.Fatalf("invoice %d served %q, want %q", i, stub.Spec.HTTPResp.Body, want)
		}
	}
	return time.Since(start), strictDynamicJudged.Load() - beforeJudged
}

// TestAB_HTTP_FixedDate2000 measures 2,000 equal POST /invoices calls carrying
// a fixed dueDate ("2026-03-15") replayed +1 day later (gated by
// RUN_HTTP_SPEED_AB=1).
func TestAB_HTTP_FixedDate2000(t *testing.T) {
	if os.Getenv("RUN_HTTP_SPEED_AB") != "1" {
		t.Skip("set RUN_HTTP_SPEED_AB=1 to run the 2,000-call fixed-date speed check")
	}
	elapsed, judged := runHTTPFixedDate2000(t)
	t.Logf("TestAB_HTTP_FixedDate2000: n=2000 elapsed=%v judged=%d", elapsed, judged)
}

func BenchmarkHTTP_FixedDate2000(b *testing.B) {
	for i := 0; i < b.N; i++ {
		elapsed, judged := runHTTPFixedDate2000(b)
		b.ReportMetric(float64(elapsed.Milliseconds()), "ms/2000calls")
		b.ReportMetric(float64(judged), "judged/2000calls")
	}
}
