package http

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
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

type r4ErrRangerDB struct {
	*learnWordTestDB
	rangeErr error
}

func (d *r4ErrRangerDB) RangeAllRecordedSet(_ func(*models.Mock) bool) (bool, error) {
	return false, d.rangeErr
}

func (d *r4ErrRangerDB) RangeRecordedSetRequestsOnly(_ models.Kind, _ func(string, func() (*models.Mock, error)) bool) (bool, error) {
	return false, d.rangeErr
}

func (d *r4ErrRangerDB) RangeAllRecordedSetRequestsOnly(_ func(string, func() (*models.Mock, error)) bool) (bool, error) {
	return false, d.rangeErr
}

func makeGzipBytes(t *testing.T, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(plain); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func TestHTTP_LearnPick(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{Start: t0, End: t0.Add(10 * time.Second)},
		{Start: t0.Add(20 * time.Second), End: t0.Add(30 * time.Second)},
	}

	t.Run("S1_HotExactBody_30kIdenticalPoll_200ConcurrentCallers_Bounded", func(t *testing.T) {
		const (
			nMocks   = 30000
			nCallers = 200
		)
		mocks := make([]*models.Mock, 0, nMocks)
		for i := 0; i < nMocks; i++ {
			m := makeHTTPMayServeMock(
				fmt.Sprintf("poll-%05d", i), i+1, nethttp.MethodPost,
				"http://127.0.0.1:8097/poll", "application/json",
				`{"action":"poll"}`, `{"ok":true}`,
				t0.Add(12*time.Second+time.Duration(i)*time.Microsecond), false, httpMayServeMaskMode{}, nil,
			)
			mocks = append(mocks, m)
		}
		db := newLearnWordTestDB(false, true, 2, t0.Add(15*time.Second), mocks, nil, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}
		u, _ := url.Parse("http://127.0.0.1:8097/poll")
		in := &req{
			method: nethttp.MethodPost,
			url:    u,
			header: nethttp.Header{"Host": {"127.0.0.1:8097"}, "Content-Type": {"application/json"}},
			body:   []byte(`{"action":"poll"}`),
		}
		n := h.newStrictNoiseFor(context.Background(), in, nil, nil, nil).withSources(db)
		idx, ok, err := h.getOrBuildSameRouteFieldIndex(context.Background(), in, liveDestination(context.Background(), in), mocks, db, n)
		if err != nil || !ok || idx == nil {
			t.Fatalf("expected sameRouteFieldIndex built, got ok=%v err=%v", ok, err)
		}
		bh := hashBodyTrimmed(in.body)
		if got := len(idx.byExactBody[bh]); got > maxRouteExactBodyPostingLen {
			t.Fatalf("S1: byExactBody[%d] exceeded cap %d: got %d", bh, maxRouteExactBodyPostingLen, got)
		}
		// 200 concurrent callers selecting narrow candidates must stay O(1) per caller.
		var wg sync.WaitGroup
		start := time.Now()
		for c := 0; c < nCallers; c++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				cands := idx.selectNarrowRouteCandidatesFiltered(
					in.body, map[string]string{"body.action": "poll"}, true,
					mocknoise.ScopePresentPause, 1, true, nil, nil,
				)
				if len(cands) > maxRouteExactBodyPostingLen+8 {
					t.Errorf("S1: narrow candidate fan-out unbounded: got %d", len(cands))
				}
			}()
		}
		wg.Wait()
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("S1: 200 concurrent narrow selections took %v (want <= 2s)", elapsed)
		}
	})

	t.Run("S2_BodyUndecodedGzipBombBoundedAndCached", func(t *testing.T) {
		// 1 MiB of zeros compresses to ~1 KiB gzip but exceeds maxNoiseDetectBodyBytes (512 KiB).
		bombPlain := bytes.Repeat([]byte{'a'}, maxNoiseDetectBodyBytes+64*1024)
		bombGZ := makeGzipBytes(t, bombPlain)
		rBomb := &models.HTTPReq{
			Method:        models.Method(nethttp.MethodPost),
			URL:           "http://127.0.0.1:8097/upload",
			Header:        map[string]string{"Content-Encoding": "gzip", "Content-Type": "application/json"},
			BodyRaw:       bombGZ,
			BodyUndecoded: true,
		}
		_, okBomb := decodedRecordedBody(rBomb)
		if okBomb {
			t.Fatalf("S2: gzip payload exceeding maxNoiseDetectBodyBytes (%d) must not inflate unbounded", maxNoiseDetectBodyBytes)
		}
		// Small valid gzip payload decompresses cleanly and hits cache on repeat calls.
		smallPlain := []byte(`{"sku":"book","tag":"v1"}`)
		smallGZ := makeGzipBytes(t, smallPlain)
		rSmall := &models.HTTPReq{
			Method:        models.Method(nethttp.MethodPost),
			URL:           "http://127.0.0.1:8097/upload",
			Header:        map[string]string{"Content-Encoding": "gzip", "Content-Type": "application/json"},
			BodyRaw:       smallGZ,
			BodyUndecoded: true,
		}
		b1, ok1 := decodedRecordedBody(rSmall)
		b2, ok2 := decodedRecordedBody(rSmall)
		if !ok1 || !ok2 || !bytes.Equal(b1, smallPlain) || !bytes.Equal(b2, smallPlain) {
			t.Fatalf("S2: small gzip body must decompress cleanly (ok1=%v ok2=%v)", ok1, ok2)
		}
	})

	t.Run("S3_PostOrdersStatusAndBodyOpNeverBorrowedAcrossTests", func(t *testing.T) {
		cases := []struct {
			name, path, body, resp string
		}{
			{"post_status_write", "/orders/status", `{"order_id":"ord-1","status":"cancelled"}`, `{"updated":true}`},
			{"post_filter_write", "/orders/filter", `{"rule":"drop"}`, `{"applied":true}`},
			{"post_body_op_get_write", "/orders/apply", `{"op":"get","mutate":true}`, `{"done":true}`},
		}
		for _, tc := range cases {
			m1 := makeHTTPMayServeMock(
				"t1-"+tc.name, 1, nethttp.MethodPost,
				"http://127.0.0.1:8097"+tc.path, "application/json",
				tc.body, tc.resp,
				t0.Add(2*time.Second), true, httpMayServeMaskMode{}, nil,
			)
			m2 := makeHTTPMayServeMock(
				"t2-health", 2, nethttp.MethodGet,
				"http://127.0.0.1:8097/health", "application/json",
				"", `{"ok":true}`,
				t0.Add(22*time.Second), true, httpMayServeMaskMode{}, nil,
			)
			db := newLearnWordTestDB(true, true, 3, t0.Add(25*time.Second), []*models.Mock{m2}, []*models.Mock{m1}, windows, nil)
			h := &HTTP{Logger: zap.NewNop()}
			served, ok := invokeHTTPTestMatch(t, h, db, nethttp.MethodPost, "http://127.0.0.1:8097"+tc.path, tc.body, true, false)
			if ok || served != nil {
				t.Errorf("S3/%s: Test 2 wrongly borrowed Test 1 exclusive POST write %q", tc.name, served.Name)
			}
		}
	})

	t.Run("S4_ScopePresentPause_NoSchedule_NeverMarksPerTestAsOwnScope", func(t *testing.T) {
		mPerTest := makeHTTPMayServeMock(
			"t1-order", 1, nethttp.MethodPost,
			"http://127.0.0.1:8097/orders", "application/json",
			`{"sku":"book","tag":"v1"}`, `{"id":"ord-1"}`,
			t0.Add(2*time.Second), true, httpMayServeMaskMode{}, nil,
		)
		// Outside test with nil WindowSchedule: t1-order is per-test (IsFiltered=true, LifetimePerTest).
		db := newLearnWordTestDB(false, true, 1, t0.Add(15*time.Second), nil, []*models.Mock{mPerTest}, nil, nil)
		h := &HTTP{Logger: zap.NewNop()}
		served, ok := invokeHTTPTestMatch(t, h, db, nethttp.MethodPost, "http://127.0.0.1:8097/orders", `{"sku":"book","tag":"v2"}`, true, false)
		if ok || served != nil {
			t.Fatalf("S4: pause without schedule must not treat per-test mock %q as PlacementOwnScope/learn", served.Name)
		}
		if len(db.savedNoise) != 0 {
			t.Fatalf("S4: must not persist learned noise onto per-test mock: %v", db.savedNoise)
		}
	})

	t.Run("S5_RangerError_WithLearningOff_FallsThroughToNormalAnswer", func(t *testing.T) {
		mOwn := makeHTTPMayServeMock(
			"own-order", 1, nethttp.MethodPost,
			"http://127.0.0.1:8097/orders", "application/json",
			`{"sku":"book","req_id":"11111111-1111-4111-8111-111111111111"}`, `{"ok":true}`,
			t0.Add(22*time.Second), true, httpMayServeMaskMode{}, nil,
		)
		baseDB := newLearnWordTestDB(true, true, 3, t0.Add(25*time.Second), []*models.Mock{mOwn}, nil, windows, nil)
		errDB := &r4ErrRangerDB{learnWordTestDB: baseDB, rangeErr: errors.New("simulated ranger error")}
		h := &HTTP{Logger: zap.NewNop()}
		u, _ := url.Parse("http://127.0.0.1:8097/orders")
		in := &req{
			method: nethttp.MethodPost,
			url:    u,
			header: nethttp.Header{"Host": {"127.0.0.1:8097"}, "Content-Type": {"application/json"}},
			body:   []byte(`{"sku":"book","req_id":"11111111-1111-4111-8111-111111111111"}`),
		}
		ctx := context.WithValue(context.Background(), ownedKey{}, func(m *models.Mock) bool { return errDB.OwnedByOpenTest(m) })
		ctx = context.WithValue(ctx, storeKey{}, errDB)
		// Learning OFF (detect=false, strict=false): must still serve own-order despite ranger error.
		var how servedAs
		ok, served, _, err := h.matchServing(ctx, &how, in, errDB, errDB, nil, nil, nil, true, false, false, true, true)
		if err != nil {
			t.Fatalf("S5: non-cancel ranger error must not fail normal match: %v", err)
		}
		if !ok || served == nil || served.Name != "own-order" {
			t.Fatalf("S5: expected own-order served with learning OFF despite ranger error, got ok=%v served=%v", ok, served)
		}
	})

	t.Run("S6_MockNoiseStrict_NeverServesPauseNewIDOnlyLookAlike", func(t *testing.T) {
		mPause1 := makeHTTPMayServeMock(
			"p1-order", 1, nethttp.MethodPost,
			"http://127.0.0.1:8097/orders", "application/json",
			`{"sku":"book","req_id":"11111111-1111-4111-8111-111111111111"}`, `{"ok":true}`,
			t0.Add(12*time.Second), false, httpMayServeMaskMode{}, nil,
		)
		// Present pause = Pause 2 (reached=4 -> after test-2), strict=true (--mock-noise-strict).
		db := newLearnWordTestDB(false, true, 4, t0.Add(35*time.Second), []*models.Mock{mPause1}, nil, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}
		served, ok := invokeHTTPTestMatch(t, h, db, nethttp.MethodPost, "http://127.0.0.1:8097/orders",
			`{"sku":"book","req_id":"22222222-2222-4222-8222-222222222222"}`, false, true)
		if ok || served != nil {
			t.Fatalf("S6: --mock-noise-strict must not serve newIDOnly look-alike %q during pause", served.Name)
		}
	})

	t.Run("S7_UnstampedPerMockNoise_RefusesAllMocknoiseWHOFields", func(t *testing.T) {
		whoCases := []struct {
			name, field, recBody, liveBody string
		}{
			{"client_id", "body.client_id", `{"client_id":"cli-100","region":"eu"}`, `{"client_id":"cli-200","region":"eu"}`},
			{"owner_id", "body.owner_id", `{"owner_id":"own-100","region":"eu"}`, `{"owner_id":"own-200","region":"eu"}`},
			{"nested_customer_name", "body.customer.name", `{"customer":{"name":"alice"},"region":"eu"}`, `{"customer":{"name":"bob"},"region":"eu"}`},
			{"user_email", "body.user_email", `{"user_email":"alice@a.invalid","region":"eu"}`, `{"user_email":"bob@b.invalid","region":"eu"}`},
		}
		for _, tc := range whoCases {
			if !isHTTPWhoEntityField(tc.field) {
				t.Errorf("S7/%s: isHTTPWhoEntityField(%q) = false, want true", tc.name, tc.field)
			}
			m1 := makeHTTPMayServeMock(
				"m1-"+tc.name, 1, nethttp.MethodPost,
				"http://127.0.0.1:8097/items", "application/json",
				tc.recBody, `{"ok":true}`,
				t0.Add(22*time.Second), true, httpMayServeMaskMode{},
				map[string][]string{tc.field: nil},
			)
			db := newLearnWordTestDB(true, true, 3, t0.Add(25*time.Second), []*models.Mock{m1}, nil, windows, nil)
			h := &HTTP{Logger: zap.NewNop()}
			served, ok := invokeHTTPTestMatch(t, h, db, nethttp.MethodPost, "http://127.0.0.1:8097/items", tc.liveBody, true, false)
			if ok || served != nil {
				t.Errorf("S7/%s: unstamped ReqBodyNoise on WHO field %q wrongly served %q", tc.name, tc.field, served.Name)
			}
		}
	})
}

var _ integrations.MockMemDb = (*r4ErrRangerDB)(nil)
