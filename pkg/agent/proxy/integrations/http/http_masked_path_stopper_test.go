package http

import (
	"context"
	nethttp "net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type pathPhoneTestDb struct {
	*mockMemDb

	mu      sync.Mutex
	perTest []*models.Mock
	spent   map[string]bool
	fakes   *mocknoise.DeliveredFakes
}

func newPathPhoneTestDb(mocks []*models.Mock, deliveredPhone string) *pathPhoneTestDb {
	df := mocknoise.NewDeliveredFakes()
	if deliveredPhone != "" {
		df.AddLiteral(deliveredPhone)
	}
	cp := make([]*models.Mock, len(mocks))
	copy(cp, mocks)
	return &pathPhoneTestDb{
		mockMemDb: &mockMemDb{
			mocks:                  nil,
			updateUnFilteredReturn: true,
			deleteFilteredReturn:   true,
		},
		perTest: cp,
		spent:   make(map[string]bool),
		fakes:   df,
	}
}

func (d *pathPhoneTestDb) ExactServing() bool { return true }
func (d *pathPhoneTestDb) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*models.Mock, 0, len(d.perTest))
	for _, m := range d.perTest {
		if m != nil && !d.spent[m.Name] {
			out = append(out, m)
		}
	}
	return out, nil
}
func (d *pathPhoneTestDb) GetFilteredMocks() ([]*models.Mock, error) {
	return d.GetPerTestMocksInWindow()
}
func (d *pathPhoneTestDb) GetStartupMocks() ([]*models.Mock, error)       { return nil, nil }
func (d *pathPhoneTestDb) GetSessionScopedMocks() ([]*models.Mock, error) { return nil, nil }
func (d *pathPhoneTestDb) DeleteFilteredMock(m models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.spent[m.Name] {
		return false
	}
	d.spent[m.Name] = true
	return true
}
func (d *pathPhoneTestDb) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes {
	return d.fakes
}
func (d *pathPhoneTestDb) OwnedByOpenTest(m *models.Mock) bool {
	return m != nil && m.TestModeInfo.Lifetime == models.LifetimePerTest
}

func mkPathPhonePostMock(name string, id int, rawURL, body, respBody, piiFields string, reqBodyNoise map[string][]string, noise []string) *models.Mock {
	ts := time.Date(2026, 12, 29, 21, 7, 34, id*100000, time.UTC)
	hdr := map[string]string{
		"Accept-Encoding": "gzip",
		"Content-Type":    "application/json",
		"Host":            "127.0.0.1:8097",
		"User-Agent":      "Go-http-client/1.1",
	}
	meta := map[string]string{
		"type":      "HTTP_CLIENT",
		"operation": "POST",
		"destAddr":  "127.0.0.1:8097",
		"lifetime":  "perTest",
	}
	if piiFields != "" {
		meta[piiMetadataKey] = "v1:8334e3bd9370d35a5894c04b"
		meta[piiFieldsMetadataKey] = piiFields
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		Noise:   noise,
		Spec: models.MockSpec{
			Metadata: meta,
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        rawURL,
				Header:     hdr,
				Body:       body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       respBody,
			},
			ReqBodyNoise:     reqBodyNoise,
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			ID:         id,
			IsFiltered: true,
			Lifetime:   models.LifetimePerTest,
		},
	}
}

func mkPathPhoneLiveReq(t *testing.T, rawURL, body string) *req {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{
			"Accept-Encoding": {"gzip"},
			"Content-Type":    {"application/json"},
			"Host":            {"127.0.0.1:8097"},
			"User-Agent":      {"Go-http-client/1.1"},
		},
		body: []byte(body),
	}
}

func runPathPhoneStrictMatch(t *testing.T, h *HTTP, db *pathPhoneTestDb, rawURL, body string) (*models.Mock, bool) {
	t.Helper()
	ownFn := func(m *models.Mock) bool { return db.OwnedByOpenTest(m) }
	ctx := context.WithValue(context.WithValue(context.Background(), ownedKey{}, ownFn), storeKey{}, db)
	in := mkPathPhoneLiveReq(t, rawURL, body)
	var how servedAs
	ok, stub, _, err := h.matchServing(ctx, &how, in, db, db, nil, nil, nil, true, false, false, true, true)
	if err != nil {
		t.Fatalf("matchServing(%s) err: %v", rawURL, err)
	}
	return stub, ok
}

// TestHTTP_MaskedPathStopper_PathPhoneAndQuery reproduces the http-pathphone
// stopper (tests 3, 7, 13) and its query-parameter equivalent:
//   - a differing URL path segment or query parameter is allowed ONLY when
//     proven masked in this recording;
//   - a recording with 0 URL differences always comes FIRST;
//   - a customer recorded nowhere is strictly refused.
func TestHTTP_MaskedPathStopper_PathPhoneAndQuery(t *testing.T) {
	t.Run("http_pathphone_test3_body_reqid_zero_diff_first", func(t *testing.T) {
		const phone = "+919965838148"
		reqNoise := map[string][]string{"body.request_id": nil}
		mocks := []*models.Mock{
			mkPathPhonePostMock("mock-9", 9, "/sms/cust-a/"+phone, `{"request_id":"f84e5a30-ac31-46f7-9098-c6d42140fc70"}`, `{"receipt":5007}`, "phone: request.url", reqNoise, nil),
			mkPathPhonePostMock("mock-10", 10, "/sms/cust-a/"+phone, `{"request_id":"4d387a18-a858-4b26-bd7f-8b67c0508e4c"}`, `{"receipt":5008}`, "phone: request.url", reqNoise, nil),
			mkPathPhonePostMock("mock-11", 11, "/sms/cust-b/"+phone, `{"request_id":"4b0a2a30-40e5-40f3-8d59-9ef4bf7509f4"}`, `{"receipt":5009}`, "phone: request.url", reqNoise, nil),
		}
		db := newPathPhoneTestDb(mocks, phone)
		h := &HTTP{Logger: zap.NewNop()}

		s1, ok1 := runPathPhoneStrictMatch(t, h, db, "/sms/cust-a/"+phone, `{"request_id":"11111111-1111-4111-8111-111111111111"}`)
		if !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":5007}` {
			got := "<nil>"
			if s1 != nil {
				got = s1.Name + ":" + s1.Spec.HTTPResp.Body
			}
			t.Fatalf("test3 call 1 (cust-a): got (%v, %s), want mock-9:{\"receipt\":5007}", ok1, got)
		}

		s2, ok2 := runPathPhoneStrictMatch(t, h, db, "/sms/cust-a/"+phone, `{"request_id":"22222222-2222-4222-8222-222222222222"}`)
		if !ok2 || s2 == nil || s2.Spec.HTTPResp.Body != `{"receipt":5008}` {
			got := "<nil>"
			if s2 != nil {
				got = s2.Name + ":" + s2.Spec.HTTPResp.Body
			}
			t.Fatalf("test3 call 2 (cust-a): got (%v, %s), want mock-10:{\"receipt\":5008}", ok2, got)
		}

		s3, ok3 := runPathPhoneStrictMatch(t, h, db, "/sms/cust-b/"+phone, `{"request_id":"33333333-3333-4333-8333-333333333333"}`)
		if !ok3 || s3 == nil || s3.Spec.HTTPResp.Body != `{"receipt":5009}` {
			got := "<nil>"
			if s3 != nil {
				got = s3.Name + ":" + s3.Spec.HTTPResp.Body
			}
			t.Fatalf("test3 call 3 (cust-b): got (%v, %s), want mock-11:{\"receipt\":5009}", ok3, got)
		}
	})

	t.Run("http_pathphone_test7_body_reqid_zero_diff_first", func(t *testing.T) {
		const phone = "+919192251042"
		reqNoise := map[string][]string{"body.request_id": nil}
		mocks := []*models.Mock{
			mkPathPhonePostMock("mock-25", 25, "/sms/cust-a/"+phone, `{"request_id":"b03927cb-0438-47ec-89de-4e135201d41a"}`, `{"receipt":5019}`, "phone: request.url", reqNoise, nil),
			mkPathPhonePostMock("mock-26", 26, "/sms/cust-a/"+phone, `{"request_id":"0e81d406-c438-407f-8ad8-3bfa493fada5"}`, `{"receipt":5020}`, "phone: request.url", reqNoise, nil),
			mkPathPhonePostMock("mock-27", 27, "/sms/cust-b/"+phone, `{"request_id":"b3a0d5be-5669-4114-a2ad-fa0631b98eab"}`, `{"receipt":5021}`, "phone: request.url", reqNoise, nil),
		}
		db := newPathPhoneTestDb(mocks, phone)
		h := &HTTP{Logger: zap.NewNop()}

		s1, ok1 := runPathPhoneStrictMatch(t, h, db, "/sms/cust-a/"+phone, `{"request_id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}`)
		if !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":5019}` {
			got := "<nil>"
			if s1 != nil {
				got = s1.Name + ":" + s1.Spec.HTTPResp.Body
			}
			t.Fatalf("test7 call 1 (cust-a): got (%v, %s), want mock-25:{\"receipt\":5019}", ok1, got)
		}
		s2, ok2 := runPathPhoneStrictMatch(t, h, db, "/sms/cust-b/"+phone, `{"request_id":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"}`)
		if !ok2 || s2 == nil || s2.Spec.HTTPResp.Body != `{"receipt":5021}` {
			got := "<nil>"
			if s2 != nil {
				got = s2.Name + ":" + s2.Spec.HTTPResp.Body
			}
			t.Fatalf("test7 call 2 (cust-b): got (%v, %s), want mock-27:{\"receipt\":5021}", ok2, got)
		}
		s3, ok3 := runPathPhoneStrictMatch(t, h, db, "/sms/cust-a/"+phone, `{"request_id":"cccccccc-cccc-4ccc-8ccc-cccccccccccc"}`)
		if !ok3 || s3 == nil || s3.Spec.HTTPResp.Body != `{"receipt":5020}` {
			got := "<nil>"
			if s3 != nil {
				got = s3.Name + ":" + s3.Spec.HTTPResp.Body
			}
			t.Fatalf("test7 call 3 (cust-a): got (%v, %s), want mock-26:{\"receipt\":5020}", ok3, got)
		}
	})

	t.Run("http_pathphone_test13_stranger_cust_c_refused", func(t *testing.T) {
		const phone = "+919166548517"
		mocks := []*models.Mock{
			mkPathPhonePostMock("mock-49", 49, "/sms/cust-a/"+phone, `{}`, `{"receipt":5037}`, "phone: request.url", nil, nil),
			mkPathPhonePostMock("mock-50", 50, "/sms/cust-a/"+phone, `{}`, `{"receipt":5038}`, "phone: request.url", nil, nil),
			mkPathPhonePostMock("mock-51", 51, "/sms/cust-b/"+phone, `{}`, `{"receipt":5039}`, "phone: request.url", nil, nil),
		}
		db := newPathPhoneTestDb(mocks, phone)
		h := &HTTP{Logger: zap.NewNop()}

		// Stranger cust-c recorded nowhere must be refused.
		sC, okC := runPathPhoneStrictMatch(t, h, db, "/sms/cust-c/"+phone, `{}`)
		if okC || sC != nil {
			t.Fatalf("test13 stranger cust-c: got (%v, %v), want refused (false, nil)", okC, sC)
		}
		// All three own writes (A, A, B) must still succeed with their own receipts.
		sA1, okA1 := runPathPhoneStrictMatch(t, h, db, "/sms/cust-a/"+phone, `{}`)
		if !okA1 || sA1 == nil || sA1.Spec.HTTPResp.Body != `{"receipt":5037}` {
			t.Fatalf("test13 cust-a #1: got (%v, %v), want mock-49:5037", okA1, sA1)
		}
		sA2, okA2 := runPathPhoneStrictMatch(t, h, db, "/sms/cust-a/"+phone, `{}`)
		if !okA2 || sA2 == nil || sA2.Spec.HTTPResp.Body != `{"receipt":5038}` {
			t.Fatalf("test13 cust-a #2: got (%v, %v), want mock-50:5038", okA2, sA2)
		}
		sB, okB := runPathPhoneStrictMatch(t, h, db, "/sms/cust-b/"+phone, `{}`)
		if !okB || sB == nil || sB.Spec.HTTPResp.Body != `{"receipt":5039}` {
			t.Fatalf("test13 cust-b: got (%v, %v), want mock-51:5039", okB, sB)
		}
	})

	t.Run("http_pathphone_masked_phone_changes_same_customer_allowed", func(t *testing.T) {
		const recPhone = "+919166548517"
		const livePhone = "+919988776655"
		mocks := []*models.Mock{
			mkPathPhonePostMock("mock-a", 1, "/sms/cust-a/"+recPhone, `{}`, `{"receipt":6001}`, "phone: request.url", nil, nil),
			mkPathPhonePostMock("mock-b", 2, "/sms/cust-b/"+recPhone, `{}`, `{"receipt":6002}`, "phone: request.url", nil, nil),
		}
		db := newPathPhoneTestDb(mocks, livePhone)
		h := &HTTP{Logger: zap.NewNop()}

		sA, okA := runPathPhoneStrictMatch(t, h, db, "/sms/cust-a/"+livePhone, `{}`)
		if !okA || sA == nil || sA.Spec.HTTPResp.Body != `{"receipt":6001}` {
			t.Fatalf("masked phone diff for cust-a: got (%v, %v), want mock-a:6001", okA, sA)
		}
		sC, okC := runPathPhoneStrictMatch(t, h, db, "/sms/cust-c/"+livePhone, `{}`)
		if okC || sC != nil {
			t.Fatalf("stranger cust-c with masked phone diff: got (%v, %v), want refused", okC, sC)
		}
	})

	t.Run("http_pathquery_stranger_and_swap_refused_masked_phone_allowed", func(t *testing.T) {
		const recPhone = "+919965838148"
		const livePhone = "+919988776655"
		reqNoise := map[string][]string{"body.request_id": nil}
		mocks := []*models.Mock{
			mkPathPhonePostMock("q-a1", 1, "/sms?customer=cust-a&phone=%2B919965838148", `{"request_id":"f84e5a30-ac31-46f7-9098-c6d42140fc70"}`, `{"receipt":7001}`, "phone: request.url", reqNoise, nil),
			mkPathPhonePostMock("q-b1", 2, "/sms?customer=cust-b&phone=%2B919965838148", `{"request_id":"4b0a2a30-40e5-40f3-8d59-9ef4bf7509f4"}`, `{"receipt":7002}`, "phone: request.url", reqNoise, nil),
		}
		db := newPathPhoneTestDb(mocks, recPhone)
		h := &HTTP{Logger: zap.NewNop()}

		// Stranger cust-c in clear query param must be refused.
		sC, okC := runPathPhoneStrictMatch(t, h, db, "/sms?customer=cust-c&phone=%2B919965838148", `{"request_id":"11111111-1111-4111-8111-111111111111"}`)
		if okC || sC != nil {
			t.Fatalf("query stranger cust-c: got (%v, %v), want refused", okC, sC)
		}
		// cust-a with 0 URL diffs + new body.request_id must get q-a1 (NOT q-b1).
		sA, okA := runPathPhoneStrictMatch(t, h, db, "/sms?customer=cust-a&phone=%2B919965838148", `{"request_id":"22222222-2222-4222-8222-222222222222"}`)
		if !okA || sA == nil || sA.Spec.HTTPResp.Body != `{"receipt":7001}` {
			got := "<nil>"
			if sA != nil {
				got = sA.Name + ":" + sA.Spec.HTTPResp.Body
			}
			t.Fatalf("query cust-a 0-diff: got (%v, %s), want q-a1:7001", okA, got)
		}
		// cust-b with changed masked phone query param must get q-b1.
		sB, okB := runPathPhoneStrictMatch(t, h, db, "/sms?customer=cust-b&phone="+url.QueryEscape(livePhone), `{"request_id":"33333333-3333-4333-8333-333333333333"}`)
		if !okB || sB == nil || sB.Spec.HTTPResp.Body != `{"receipt":7002}` {
			got := "<nil>"
			if sB != nil {
				got = sB.Name + ":" + sB.Spec.HTTPResp.Body
			}
			t.Fatalf("query cust-b masked phone diff: got (%v, %s), want q-b1:7002", okB, got)
		}
	})

	t.Run("zero_diff_beats_one_proven_masked_diff_direct", func(t *testing.T) {
		mDiff := mkPathPhonePostMock("masked-diff", 1, "/sms/cust-a/+919166548517", `{}`, `{"receipt":8001}`, "phone: request.url", nil, nil)
		mZero := mkPathPhonePostMock("zero-diff", 2, "/sms/cust-a/+919988776655", `{}`, `{"receipt":8002}`, "phone: request.url", nil, nil)
		db := newPathPhoneTestDb([]*models.Mock{mDiff, mZero}, "+919988776655")
		ownFn := func(m *models.Mock) bool { return db.OwnedByOpenTest(m) }
		ctx := context.WithValue(context.WithValue(context.Background(), ownedKey{}, ownFn), storeKey{}, db)
		in := mkPathPhoneLiveReq(t, "/sms/cust-a/+919988776655", `{}`)
		live := liveDestination(ctx, in)
		h := &HTTP{Logger: zap.NewNop()}
		n := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)

		fits, ok, err := strictMaskedPathUniqueFits(ctx, in, live, []*models.Mock{mDiff, mZero}, ownFn, db, n)
		if err != nil || !ok || len(fits) != 1 || fits[0].Name != "zero-diff" {
			names := make([]string, 0, len(fits))
			for _, f := range fits {
				names = append(names, f.Name)
			}
			t.Fatalf("strictMaskedPathUniqueFits: got ok=%v fits=%v err=%v, want [zero-diff]", ok, names, err)
		}
	})

	t.Run("keployPIINoise_strictly_requires_noise_or_delivered_fake", func(t *testing.T) {
		mNoise := mkPathPhonePostMock("noise-proven", 1, "/sms/cust-a/+919166548517", `{}`, `{"receipt":9001}`, "phone: request.url", nil, []string{`^\+919166548517$`})
		mNoise.Spec.Metadata[piiNoiseMetadataKey] = "v1"
		db := newPathPhoneTestDb([]*models.Mock{mNoise}, "")
		ownFn := func(m *models.Mock) bool { return db.OwnedByOpenTest(m) }
		ctx := context.WithValue(context.WithValue(context.Background(), ownedKey{}, ownFn), storeKey{}, db)
		h := &HTTP{Logger: zap.NewNop()}

		// Unmasked clear segment cust-b must be rejected.
		inClear := mkPathPhoneLiveReq(t, "/sms/cust-b/+919166548517", `{}`)
		if fits, ok, err := strictMaskedPathUniqueFits(ctx, inClear, liveDestination(ctx, inClear), []*models.Mock{mNoise}, ownFn, db, h.newStrictNoiseFor(ctx, inClear, nil, nil, nil).withSources(db)); err != nil || ok || len(fits) != 0 {
			t.Fatalf("clear segment cust-b under keployPIINoise: got ok=%v fits=%d err=%v, want refused", ok, len(fits), err)
		}
		// Proven masked phone segment must match.
		inPhone := mkPathPhoneLiveReq(t, "/sms/cust-a/+919988776655", `{}`)
		if fits, ok, err := strictMaskedPathUniqueFits(ctx, inPhone, liveDestination(ctx, inPhone), []*models.Mock{mNoise}, ownFn, db, h.newStrictNoiseFor(ctx, inPhone, nil, nil, nil).withSources(db)); err != nil || !ok || len(fits) != 1 || fits[0].Name != "noise-proven" {
			t.Fatalf("proven masked phone under keployPIINoise: got ok=%v fits=%d err=%v, want [noise-proven]", ok, len(fits), err)
		}
	})

	t.Run("last4_path_and_query_zero_diff_first_and_stranger_refused", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		reqNoise := map[string][]string{"body.request_id": nil}
		mPathA := mkPathPhonePostMock("l4-path-a", 1, "/sms/cust-a/8148", `{"request_id":"11111111-1111-4111-8111-111111111111"}`, `{"receipt":9101}`, "phone: request.url.path.2", reqNoise, nil)
		mPathB := mkPathPhonePostMock("l4-path-b", 2, "/sms/cust-b/8148", `{"request_id":"22222222-2222-4222-8222-222222222222"}`, `{"receipt":9102}`, "phone: request.url.path.2", reqNoise, nil)
		dbPath := newPathPhoneTestDb([]*models.Mock{mPathA, mPathB}, "+919965838148")

		// Stranger cust-c must be refused even when url.path.2 is declared masked.
		if sC, okC := runPathPhoneStrictMatch(t, h, dbPath, "/sms/cust-c/8148", `{"request_id":"33333333-3333-4333-8333-333333333333"}`); okC || sC != nil {
			t.Fatalf("last4 path stranger cust-c: got (%v, %v), want refused", okC, sC)
		}
		// cust-a gets its own 0-diff recording first.
		sA, okA := runPathPhoneStrictMatch(t, h, dbPath, "/sms/cust-a/8148", `{"request_id":"44444444-4444-4444-8444-444444444444"}`)
		if !okA || sA == nil || sA.Spec.HTTPResp.Body != `{"receipt":9101}` {
			t.Fatalf("last4 path cust-a: got (%v, %v), want 9101", okA, sA)
		}
		// cust-b with changed last4 at proven slot url.path.2 gets its own recording.
		sB, okB := runPathPhoneStrictMatch(t, h, dbPath, "/sms/cust-b/0011", `{"request_id":"55555555-5555-4555-8555-555555555555"}`)
		if !okB || sB == nil || sB.Spec.HTTPResp.Body != `{"receipt":9102}` {
			t.Fatalf("last4 path cust-b changed last4: got (%v, %v), want 9102", okB, sB)
		}

		// Same contract for query parameter last4.
		mQueryA := mkPathPhonePostMock("l4-query-a", 1, "/sms?customer=cust-a&last4=8148", `{"request_id":"11111111-1111-4111-8111-111111111111"}`, `{"receipt":9201}`, "phone: request.url.query.last4", reqNoise, nil)
		mQueryB := mkPathPhonePostMock("l4-query-b", 2, "/sms?customer=cust-b&last4=8148", `{"request_id":"22222222-2222-4222-8222-222222222222"}`, `{"receipt":9202}`, "phone: request.url.query.last4", reqNoise, nil)
		dbQuery := newPathPhoneTestDb([]*models.Mock{mQueryA, mQueryB}, "+919965838148")

		if sC, okC := runPathPhoneStrictMatch(t, h, dbQuery, "/sms?customer=cust-c&last4=8148", `{"request_id":"33333333-3333-4333-8333-333333333333"}`); okC || sC != nil {
			t.Fatalf("last4 query stranger cust-c: got (%v, %v), want refused", okC, sC)
		}
		sqA, okQA := runPathPhoneStrictMatch(t, h, dbQuery, "/sms?customer=cust-a&last4=8148", `{"request_id":"44444444-4444-4444-8444-444444444444"}`)
		if !okQA || sqA == nil || sqA.Spec.HTTPResp.Body != `{"receipt":9201}` {
			t.Fatalf("last4 query cust-a: got (%v, %v), want 9201", okQA, sqA)
		}
		sqB, okQB := runPathPhoneStrictMatch(t, h, dbQuery, "/sms?customer=cust-b&last4=0011", `{"request_id":"55555555-5555-4555-8555-555555555555"}`)
		if !okQB || sqB == nil || sqB.Spec.HTTPResp.Body != `{"receipt":9202}` {
			t.Fatalf("last4 query cust-b changed last4: got (%v, %v), want 9202", okQB, sqB)
		}
	})

	t.Run("plain_zero_diff_beats_one_proven_masked_diff", func(t *testing.T) {
		mDiff := mkPathPhonePostMock("masked-diff", 1, "/sms/cust-a/+919166548517", `{}`, `{"receipt":9301}`, "phone: request.url", nil, nil)
		mPlainZero := mkPathPhonePostMock("plain-zero-diff", 2, "/sms/cust-a/+919988776655", `{}`, `{"receipt":9302}`, "", nil, nil)
		delete(mPlainZero.Spec.Metadata, piiMetadataKey)
		delete(mPlainZero.Spec.Metadata, piiFieldsMetadataKey)

		db := newPathPhoneTestDb([]*models.Mock{mDiff, mPlainZero}, "")
		ownFn := func(m *models.Mock) bool { return db.OwnedByOpenTest(m) }
		ctx := context.WithValue(context.WithValue(context.Background(), ownedKey{}, ownFn), storeKey{}, db)
		in := mkPathPhoneLiveReq(t, "/sms/cust-a/+919988776655", `{}`)
		live := liveDestination(ctx, in)
		h := &HTTP{Logger: zap.NewNop()}
		n := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)

		fits, zeroDiff, ok, err := strictMaskedPathUniqueFitsWithZero(ctx, in, live, []*models.Mock{mDiff, mPlainZero}, ownFn, db, n)
		if err != nil || !ok || !zeroDiff || len(fits) != 1 || fits[0].Name != "plain-zero-diff" {
			t.Fatalf("plain 0-diff vs 1-diff masked: got ok=%v zeroDiff=%v fits=%d err=%v, want [plain-zero-diff]", ok, zeroDiff, len(fits), err)
		}
	})

	t.Run("two_distinct_delivered_fakes_never_conflated", func(t *testing.T) {
		mA := mkPathPhonePostMock("fake-a", 1, "/sms/cust-a/+919965838148", `{}`, `{"receipt":9401}`, "phone: request.url", nil, nil)
		db := newPathPhoneTestDb([]*models.Mock{mA}, "+919965838148")
		db.fakes.AddLiteral("+919192251042")
		ownFn := func(m *models.Mock) bool { return db.OwnedByOpenTest(m) }
		ctx := context.WithValue(context.WithValue(context.Background(), ownedKey{}, ownFn), storeKey{}, db)
		in := mkPathPhoneLiveReq(t, "/sms/cust-a/+919192251042", `{}`)
		live := liveDestination(ctx, in)
		h := &HTTP{Logger: zap.NewNop()}
		n := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)

		if fits, ok, err := strictMaskedPathUniqueFits(ctx, in, live, []*models.Mock{mA}, ownFn, db, n); err != nil || ok || len(fits) != 0 {
			t.Fatalf("distinct delivered fakes conflated: got ok=%v fits=%d err=%v, want refused", ok, len(fits), err)
		}
	})

	// Ensure unused import guard stays clean if integrations is referenced.
	_ = integrations.ExactServing
}
