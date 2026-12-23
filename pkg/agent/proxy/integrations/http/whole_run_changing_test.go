package http

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type wholeRunMockDB struct {
	integrations.MockMemDb
	mocks       []*models.Mock
	enabled     bool
	overflow    bool
	clearValues map[string]struct{}
	matched     map[string]struct{}
	consumed    map[string]bool
}

func newWholeRunMockDB(enabled bool, mocks ...*models.Mock) *wholeRunMockDB {
	return &wholeRunMockDB{
		mocks:       mocks,
		enabled:     enabled,
		clearValues: make(map[string]struct{}),
		matched:     make(map[string]struct{}),
		consumed:    make(map[string]bool),
	}
}

func (db *wholeRunMockDB) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	var out []*models.Mock
	for _, m := range db.mocks {
		if !db.consumed[m.Name] {
			out = append(out, m)
		}
	}
	return out, nil
}
func (db *wholeRunMockDB) GetSessionMocks() ([]*models.Mock, error) { return nil, nil }
func (db *wholeRunMockDB) UpdatePerTestMock(old *models.Mock, newMock *models.Mock) bool {
	if old == nil || db.consumed[old.Name] {
		return false
	}
	db.consumed[old.Name] = true
	return true
}
func (db *wholeRunMockDB) DeletePerTestMock(mock models.Mock) bool {
	if db.consumed[mock.Name] {
		return false
	}
	db.consumed[mock.Name] = true
	return true
}
func (db *wholeRunMockDB) DeleteFilteredMock(mock models.Mock) bool {
	return db.DeletePerTestMock(mock)
}
func (db *wholeRunMockDB) UpdateUnFilteredMock(old *models.Mock, newMock *models.Mock) bool {
	return db.UpdatePerTestMock(old, newMock)
}
func (db *wholeRunMockDB) FlagMockAsUsed(mock models.Mock) error { return nil }
func (db *wholeRunMockDB) GetFilteredMocks() ([]*models.Mock, error) {
	return db.GetPerTestMocksInWindow()
}
func (db *wholeRunMockDB) GetUnFilteredMocks() ([]*models.Mock, error) { return nil, nil }
func (db *wholeRunMockDB) DeleteSessionMock(mock models.Mock) bool     { return false }
func (db *wholeRunMockDB) GetMySQLCounts() (int, int, int)             { return 0, 0, 0 }
func (db *wholeRunMockDB) GetAllPerTestMocks() ([]*models.Mock, error) {
	return db.GetPerTestMocksInWindow()
}
func (db *wholeRunMockDB) ClaimOnce(string) bool { return true }

func (db *wholeRunMockDB) WholeRunChangingValues() bool { return db.enabled }
func (db *wholeRunMockDB) RecordWholeRunClearValues(values []string) {
	for _, v := range values {
		if v != "" {
			db.clearValues[v] = struct{}{}
		}
	}
}
func (db *wholeRunMockDB) MarkWholeRunClearOverflow() {
	db.overflow = true
}
func (db *wholeRunMockDB) SeenWholeRunClearValue(v string) bool {
	if v == "" {
		return false
	}
	if db.overflow {
		return true
	}
	_, ok := db.clearValues[v]
	return ok
}
func (db *wholeRunMockDB) RecordWholeRunMatchedFields(fields []string) []string {
	var added []string
	for _, f := range fields {
		if _, ok := db.matched[f]; !ok {
			db.matched[f] = struct{}{}
			added = append(added, f)
		}
	}
	return added
}

var _ integrations.WholeRunChangingValuesReader = (*wholeRunMockDB)(nil)

func makeRecordedHTTPMock(name, method, rawURL string, headers map[string]string, body, respBody string, recAt time.Time) *models.Mock {
	return &models.Mock{
		Name: name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "http"},
			ReqTimestampMock: recAt,
			HTTPReq: &models.HTTPReq{
				Method: models.Method(method),
				URL:    rawURL,
				Header: headers,
				Body:   body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       respBody,
			},
		},
	}
}

func makeLiveReq(t *testing.T, method, rawURL string, hdr map[string]string, body string) *req {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	h := make(http.Header, len(hdr))
	for k, v := range hdr {
		h.Set(k, v)
	}
	if h.Get("Host") == "" && u.Host != "" {
		h.Set("Host", u.Host)
	}
	return &req{
		method: method,
		url:    u,
		header: h,
		body:   []byte(body),
	}
}

func TestWholeRunChangingValues_NoWrongGreen(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	replayNow := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	prevNow := wholeRunNow
	wholeRunNow = func() time.Time { return replayNow }
	t.Cleanup(func() { wholeRunNow = prevNow })

	t.Run("learns_uuid_timestamp_token_path_id_and_request_id_header", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		h := &HTTP{Logger: zap.New(core)}
		m := makeRecordedHTTPMock(
			"mock-0", "POST", "http://api.example.com/orders/550e8400-e29b-41d4-a716-446655440000",
			map[string]string{
				"Content-Type": "application/json",
				"X-Request-Id": "req-9f8e7d6c-5b4a-4321-8765-abcdef012345",
			},
			`{"id":"550e8400-e29b-41d4-a716-446655440000","nonce":"9f8e7d6c5b4a32109f8e7d6c","token":"K9mP2xR7vN4qT8wB1cF5hJ3z","ts":"2026-12-23T10:00:00Z","item":"book","amount":100}`,
			`{"ok":true}`,
			recAt,
		)
		db := newWholeRunMockDB(true, m)
		pool, _ := db.GetPerTestMocksInWindow()
		live := makeLiveReq(t, "POST", "http://api.example.com/orders/661f9511-f3ac-52e5-b827-557766551111",
			map[string]string{
				"Content-Type": "application/json",
				"X-Request-Id": "req-1a2b3c4d-6e7f-4321-8765-fedcba987654",
			},
			`{"id":"661f9511-f3ac-52e5-b827-557766551111","nonce":"1a2b3c4d5e6f78901a2b3c4d","token":"L8nQ3yS6wM5rU9xC2dG6jK4a","ts":"2026-12-24T02:00:05Z","item":"book","amount":100}`,
		)
		served, diag, retry, err := h.strictServe(context.Background(), live, pool, pool, db, strictNoise{}, false)
		require.NoError(t, err)
		require.False(t, retry)
		require.Nil(t, diag)
		require.NotNil(t, served)
		require.Equal(t, "mock-0", served.Name)
		// Emits one clear Info notice naming all 6 matched dynamic fields.
		entries := logs.FilterMessage("keploy: matched changing values in memory").All()
		require.Len(t, entries, 1)
		summary, _ := entries[0].ContextMap()["summary"].(string)
		for _, want := range []string{"body.id", "body.nonce", "body.token", "body.ts", "path[2]", "header.x-request-id"} {
			require.Contains(t, summary, want)
		}
	})

	t.Run("plain_value_change_stays_miss", func(t *testing.T) {
		cases := []struct {
			name string
			url  string
			body string
		}{
			{
				name: "plain_string_item",
				url:  "http://api.example.com/orders/550e8400-e29b-41d4-a716-446655440000",
				body: `{"id":"550e8400-e29b-41d4-a716-446655440000","item":"pen","amount":100,"status":"open"}`,
			},
			{
				name: "plain_number_amount",
				url:  "http://api.example.com/orders/550e8400-e29b-41d4-a716-446655440000",
				body: `{"id":"550e8400-e29b-41d4-a716-446655440000","item":"book","amount":200,"status":"open"}`,
			},
			{
				name: "plain_status_enum",
				url:  "http://api.example.com/orders/550e8400-e29b-41d4-a716-446655440000",
				body: `{"id":"550e8400-e29b-41d4-a716-446655440000","item":"book","amount":100,"status":"cancelled"}`,
			},
			{
				name: "static_path_segment",
				url:  "http://api.example.com/invoices/550e8400-e29b-41d4-a716-446655440000",
				body: `{"id":"550e8400-e29b-41d4-a716-446655440000","item":"book","amount":100,"status":"open"}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := &HTTP{Logger: zap.NewNop()}
				m := makeRecordedHTTPMock(
					"mock-0", "POST", "http://api.example.com/orders/550e8400-e29b-41d4-a716-446655440000",
					map[string]string{"Content-Type": "application/json"},
					`{"id":"550e8400-e29b-41d4-a716-446655440000","item":"book","amount":100,"status":"open"}`,
					`{"ok":true}`,
					recAt,
				)
				db := newWholeRunMockDB(true, m)
				pool, _ := db.GetPerTestMocksInWindow()
				live := makeLiveReq(t, "POST", tc.url, map[string]string{"Content-Type": "application/json"}, tc.body)
				served, diag, _, err := h.strictServe(context.Background(), live, pool, pool, db, strictNoise{}, false)
				require.NoError(t, err)
				require.Nil(t, served, "plain business/static change must miss strictly")
				require.NotNil(t, diag)
			})
		}
	})

	t.Run("changed_uuid_and_changed_amount_is_miss", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		m := makeRecordedHTTPMock(
			"mock-0", "POST", "http://api.example.com/orders/550e8400-e29b-41d4-a716-446655440000",
			map[string]string{
				"Content-Type": "application/json",
				"X-Request-Id": "req-9f8e7d6c-5b4a-4321-8765-abcdef012345",
			},
			`{"id":"550e8400-e29b-41d4-a716-446655440000","item":"book","amount":100}`,
			`{"ok":true}`,
			recAt,
		)
		db := newWholeRunMockDB(true, m)
		pool, _ := db.GetPerTestMocksInWindow()
		live := makeLiveReq(t, "POST", "http://api.example.com/orders/661f9511-f3ac-52e5-b827-557766551111",
			map[string]string{
				"Content-Type": "application/json",
				"X-Request-Id": "req-1a2b3c4d-6e7f-4321-8765-fedcba987654",
			},
			`{"id":"661f9511-f3ac-52e5-b827-557766551111","item":"book","amount":200}`,
		)
		served, diag, _, err := h.strictServe(context.Background(), live, pool, pool, db, strictNoise{}, false)
		require.NoError(t, err)
		require.Nil(t, served, "compound mutation (UUID + amount) must miss strictly")
		require.NotNil(t, diag)
		require.Empty(t, db.matched, "partial learning is forbidden on a refused compound diff")
	})

	t.Run("two_calls_differing_only_in_uuid_served_in_recorded_order_once_each", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		m1 := makeRecordedHTTPMock(
			"mock-1", "POST", "http://api.example.com/orders",
			map[string]string{"Content-Type": "application/json"},
			`{"id":"11111111-1111-4111-8111-111111111111","item":"book"}`,
			`{"seq":1}`,
			recAt,
		)
		m2 := makeRecordedHTTPMock(
			"mock-2", "POST", "http://api.example.com/orders",
			map[string]string{"Content-Type": "application/json"},
			`{"id":"22222222-2222-4222-8222-222222222222","item":"book"}`,
			`{"seq":2}`,
			recAt.Add(time.Second),
		)
		db := newWholeRunMockDB(true, m1, m2)

		// Call A -> mock-1 (seq 1)
		pool, _ := db.GetPerTestMocksInWindow()
		liveA := makeLiveReq(t, "POST", "http://api.example.com/orders", map[string]string{"Content-Type": "application/json"}, `{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","item":"book"}`)
		gotA, _, _, err := h.strictServe(context.Background(), liveA, pool, pool, db, strictNoise{}, false)
		require.NoError(t, err)
		require.NotNil(t, gotA)
		require.Equal(t, "mock-1", gotA.Name)
		require.Equal(t, `{"seq":1}`, gotA.Spec.HTTPResp.Body)

		// Call B -> mock-2 (seq 2)
		pool, _ = db.GetPerTestMocksInWindow()
		liveB := makeLiveReq(t, "POST", "http://api.example.com/orders", map[string]string{"Content-Type": "application/json"}, `{"id":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","item":"book"}`)
		gotB, _, _, err := h.strictServe(context.Background(), liveB, pool, pool, db, strictNoise{}, false)
		require.NoError(t, err)
		require.NotNil(t, gotB)
		require.Equal(t, "mock-2", gotB.Name)
		require.Equal(t, `{"seq":2}`, gotB.Spec.HTTPResp.Body)

		// Call C -> MISS (both recorded calls already consumed once)
		pool, _ = db.GetPerTestMocksInWindow()
		liveC := makeLiveReq(t, "POST", "http://api.example.com/orders", map[string]string{"Content-Type": "application/json"}, `{"id":"cccccccc-cccc-4ccc-8ccc-cccccccccccc","item":"book"}`)
		gotC, diagC, _, err := h.strictServe(context.Background(), liveC, pool, pool, db, strictNoise{}, false)
		require.NoError(t, err)
		require.Nil(t, gotC, "third call must miss once both sibling recordings are consumed")
		require.NotNil(t, diagC)
	})

	t.Run("plain_10_digit_number_and_stale_timestamp_rejected", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		// Plain 10-digit account/phone numbers (not near recAt or replayNow) must NEVER match as timestamps.
		mNum := makeRecordedHTTPMock(
			"mock-num", "POST", "http://api.example.com/accounts",
			map[string]string{"Content-Type": "application/json"},
			`{"account":"1234567890","item":"book"}`,
			`{"ok":true}`,
			recAt,
		)
		db := newWholeRunMockDB(true, mNum)
		pool, _ := db.GetPerTestMocksInWindow()
		liveNum := makeLiveReq(t, "POST", "http://api.example.com/accounts", map[string]string{"Content-Type": "application/json"}, `{"account":"1234567891","item":"book"}`)
		served, diag, _, err := h.strictServe(context.Background(), liveNum, pool, pool, db, strictNoise{}, false)
		require.NoError(t, err)
		require.Nil(t, served, "plain 10-digit number must not match as a timestamp")
		require.NotNil(t, diag)

		// Static RFC3339 date far from recording/replay clock must ALSO be rejected.
		mStaticDate := makeRecordedHTTPMock(
			"mock-date", "POST", "http://api.example.com/events",
			map[string]string{"Content-Type": "application/json"},
			`{"scheduled_for":"2025-01-01T00:00:00Z","item":"book"}`,
			`{"ok":true}`,
			recAt,
		)
		db2 := newWholeRunMockDB(true, mStaticDate)
		pool2, _ := db2.GetPerTestMocksInWindow()
		liveStaticDate := makeLiveReq(t, "POST", "http://api.example.com/events", map[string]string{"Content-Type": "application/json"}, `{"scheduled_for":"2025-06-01T00:00:00Z","item":"book"}`)
		served2, diag2, _, err := h.strictServe(context.Background(), liveStaticDate, pool2, pool2, db2, strictNoise{}, false)
		require.NoError(t, err)
		require.Nil(t, served2, "static date far from recording/replay clock must not match as a per-run timestamp")
		require.NotNil(t, diag2)
	})

	t.Run("short_token_and_clear_value_sent_elsewhere_rejected", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}

		// 1) Token shorter than minimum length (20) is rejected.
		mShort := makeRecordedHTTPMock(
			"mock-short", "POST", "http://api.example.com/auth",
			map[string]string{"Content-Type": "application/json"},
			`{"code":"Ab9xK2mP7qR4zT1w","item":"book"}`, // 16 chars < 20
			`{"ok":true}`,
			recAt,
		)
		dbShort := newWholeRunMockDB(true, mShort)
		poolShort, _ := dbShort.GetPerTestMocksInWindow()
		liveShort := makeLiveReq(t, "POST", "http://api.example.com/auth", map[string]string{"Content-Type": "application/json"}, `{"code":"Xy7zQ3nL8vB2mN9p","item":"book"}`)
		servedShort, _, _, err := h.strictServe(context.Background(), liveShort, poolShort, poolShort, dbShort, strictNoise{}, false)
		require.NoError(t, err)
		require.Nil(t, servedShort, "token shorter than 20 chars must be rejected")

		// 2) High-entropy token (>= 20 chars) sent in clear in another field of the same request is rejected as data.
		const clearVal = "Z9x8C7v6B5n4M3k2J1h0Q9w8"
		mSameReq := makeRecordedHTTPMock(
			"mock-same", "POST", "http://api.example.com/submit",
			map[string]string{"Content-Type": "application/json"},
			`{"token":"A1b2C3d4E5f6G7h8I9j0K1l2","echo":"`+clearVal+`"}`,
			`{"ok":true}`,
			recAt,
		)
		dbSame := newWholeRunMockDB(true, mSameReq)
		poolSame, _ := dbSame.GetPerTestMocksInWindow()
		liveSame := makeLiveReq(t, "POST", "http://api.example.com/submit", map[string]string{"Content-Type": "application/json"}, `{"token":"`+clearVal+`","echo":"`+clearVal+`"}`)
		servedSame, _, _, err := h.strictServe(context.Background(), liveSame, poolSame, poolSame, dbSame, strictNoise{}, false)
		require.NoError(t, err)
		require.Nil(t, servedSame, "token sent in clear elsewhere in the same request must be rejected as application data")

		// 3) High-entropy token sent in clear in an earlier request of the same replay run is rejected as data.
		mFirst := makeRecordedHTTPMock(
			"mock-1", "POST", "http://api.example.com/seed",
			map[string]string{"Content-Type": "application/json"},
			`{"payload":"`+clearVal+`"}`,
			`{"ok":true}`,
			recAt,
		)
		mSecond := makeRecordedHTTPMock(
			"mock-2", "POST", "http://api.example.com/consume",
			map[string]string{"Content-Type": "application/json"},
			`{"token":"A1b2C3d4E5f6G7h8I9j0K1l2"}`,
			`{"ok":true}`,
			recAt.Add(time.Second),
		)
		dbCross := newWholeRunMockDB(true, mFirst, mSecond)
		pool1, _ := dbCross.GetPerTestMocksInWindow()
		live1 := makeLiveReq(t, "POST", "http://api.example.com/seed", map[string]string{"Content-Type": "application/json"}, `{"payload":"`+clearVal+`"}`)
		got1, _, _, err := h.strictServe(context.Background(), live1, pool1, pool1, dbCross, strictNoise{}, false)
		require.NoError(t, err)
		require.NotNil(t, got1)
		require.Equal(t, "mock-1", got1.Name)

		pool2, _ := dbCross.GetPerTestMocksInWindow()
		live2 := makeLiveReq(t, "POST", "http://api.example.com/consume", map[string]string{"Content-Type": "application/json"}, `{"token":"`+clearVal+`"}`)
		got2, _, _, err := h.strictServe(context.Background(), live2, pool2, pool2, dbCross, strictNoise{}, false)
		require.NoError(t, err)
		require.Nil(t, got2, "token previously sent in clear in an earlier request must be rejected as application data")
	})

	t.Run("correlated_per_run_token_across_query_header_body_matches_but_unchanged_or_split_fails", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		recU := "a1b2c3d4-e5f6-0123456789ab"
		liveU := "9f8e7d6c-5b4a-fedcba987654"
		m := makeRecordedHTTPMock(
			"mock-uuid", "POST", "http://127.0.0.1:18080/v1/order?req_id="+recU,
			map[string]string{
				"Content-Type": "application/json",
				"X-Request-Id": recU,
			},
			`{"item":"widget","requestId":"`+recU+`"}`,
			`{"ok":true}`,
			recAt,
		)
		db := newWholeRunMockDB(true, m)
		pool, _ := db.GetPerTestMocksInWindow()
		live := makeLiveReq(t, "POST", "http://127.0.0.1:18080/v1/order?req_id="+liveU,
			map[string]string{
				"Content-Type": "application/json",
				"X-Request-Id": liveU,
			},
			`{"item":"widget","requestId":"`+liveU+`"}`,
		)
		served, diag, _, err := h.strictServe(context.Background(), live, pool, pool, db, strictNoise{}, false)
		require.NoError(t, err)
		require.Nil(t, diag)
		require.NotNil(t, served, "correlated per-run request ID echoed in query+header+body must match")
		require.Equal(t, "mock-uuid", served.Name)

		// Also with default flaky-header noise active (where X-Request-Id is
		// auto-excused by strictDiff and therefore omitted from diffs):
		// X-Request-Id still changed between rec and live and must NOT be
		// miscounted as an unchanged clear field.
		dbFlaky := newWholeRunMockDB(true, makeRecordedHTTPMock(
			"mock-uuid-flaky", "POST", "http://127.0.0.1:18080/v1/order?req_id="+recU,
			map[string]string{
				"Content-Type": "application/json",
				"X-Request-Id": recU,
			},
			`{"item":"widget","requestId":"`+recU+`"}`,
			`{"ok":true}`,
			recAt,
		))
		poolFlaky, _ := dbFlaky.GetPerTestMocksInWindow()
		liveFlaky := makeLiveReq(t, "POST", "http://127.0.0.1:18080/v1/order?req_id="+liveU,
			map[string]string{
				"Content-Type": "application/json",
				"X-Request-Id": liveU,
			},
			`{"item":"widget","requestId":"`+liveU+`"}`,
		)
		servedFlaky, diagFlaky, _, err := h.strictServe(context.Background(), liveFlaky, poolFlaky, poolFlaky, dbFlaky, strictNoise{headerValueOnly: map[string]bool{"x-request-id": true}}, false)
		require.NoError(t, err)
		require.Nil(t, diagFlaky)
		require.NotNil(t, servedFlaky, "correlated per-run request ID must still match when X-Request-Id is auto-excused as flaky")
		require.Equal(t, "mock-uuid-flaky", servedFlaky.Name)

		// Negative 1: same token + changed business field ("item") must still miss strictly.
		dbNeg1 := newWholeRunMockDB(true, makeRecordedHTTPMock(
			"mock-uuid", "POST", "http://127.0.0.1:18080/v1/order?req_id="+recU,
			map[string]string{"Content-Type": "application/json", "X-Request-Id": recU},
			`{"item":"widget","requestId":"`+recU+`"}`,
			`{"ok":true}`,
			recAt,
		))
		poolNeg1, _ := dbNeg1.GetPerTestMocksInWindow()
		liveNeg1 := makeLiveReq(t, "POST", "http://127.0.0.1:18080/v1/order?req_id="+liveU,
			map[string]string{"Content-Type": "application/json", "X-Request-Id": liveU},
			`{"item":"gadget","requestId":"`+liveU+`"}`,
		)
		gotNeg1, _, _, err := h.strictServe(context.Background(), liveNeg1, poolNeg1, poolNeg1, dbNeg1, strictNoise{}, false)
		require.NoError(t, err)
		require.Nil(t, gotNeg1, "correlated token + changed business field must still miss")

		// Negative 2: recorded token splitting into two different live opaque tokens in one request must miss.
		liveU2 := "1234abcd-ef56-7890fedcba12"
		dbNeg2 := newWholeRunMockDB(true, makeRecordedHTTPMock(
			"mock-uuid", "POST", "http://127.0.0.1:18080/v1/order?req_id="+recU,
			map[string]string{"Content-Type": "application/json", "X-Request-Id": recU},
			`{"item":"widget","requestId":"`+recU+`"}`,
			`{"ok":true}`,
			recAt,
		))
		poolNeg2, _ := dbNeg2.GetPerTestMocksInWindow()
		liveNeg2 := makeLiveReq(t, "POST", "http://127.0.0.1:18080/v1/order?req_id="+liveU,
			map[string]string{"Content-Type": "application/json", "X-Request-Id": liveU},
			`{"item":"widget","requestId":"`+liveU2+`"}`,
		)
		gotNeg2, _, _, err := h.strictServe(context.Background(), liveNeg2, poolNeg2, poolNeg2, dbNeg2, strictNoise{}, false)
		require.NoError(t, err)
		require.Nil(t, gotNeg2, "inconsistent opaque token split across fields must miss")

		// Negative 3: opaque token also present in an unchanged ("clear") field of the same request must miss.
		dbNeg3 := newWholeRunMockDB(true, makeRecordedHTTPMock(
			"mock-clear", "POST", "http://127.0.0.1:18080/v1/order",
			map[string]string{"Content-Type": "application/json"},
			`{"fixed":"`+liveU+`","requestId":"`+recU+`"}`,
			`{"ok":true}`,
			recAt,
		))
		poolNeg3, _ := dbNeg3.GetPerTestMocksInWindow()
		liveNeg3 := makeLiveReq(t, "POST", "http://127.0.0.1:18080/v1/order",
			map[string]string{"Content-Type": "application/json"},
			`{"fixed":"`+liveU+`","requestId":"`+liveU+`"}`,
		)
		gotNeg3, _, _, err := h.strictServe(context.Background(), liveNeg3, poolNeg3, poolNeg3, dbNeg3, strictNoise{}, false)
		require.NoError(t, err)
		require.Nil(t, gotNeg3, "opaque token also present in an unchanged field of the same request must miss")
	})

	t.Run("match_cascade_exact_hit_records_clear_value_for_later_requests", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		clearAppVal := "Xk9pQ2rS7tU4vW1yZ8aB3cD6"
		m1 := makeRecordedHTTPMock(
			"mock-seed", "POST", "http://api.example.com/seed",
			map[string]string{"Content-Type": "application/json"},
			`{"payload":"`+clearAppVal+`"}`,
			`{"ok":true}`,
			recAt,
		)
		m2 := makeRecordedHTTPMock(
			"mock-consume", "POST", "http://api.example.com/consume",
			map[string]string{"Content-Type": "application/json"},
			`{"token":"A1b2C3d4E5f6G7h8I9j0K1l2"}`,
			`{"ok":true}`,
			recAt.Add(time.Second),
		)
		db := newWholeRunMockDB(true, m1, m2)
		live1 := makeLiveReq(t, "POST", "http://api.example.com/seed", map[string]string{"Content-Type": "application/json"}, `{"payload":"`+clearAppVal+`"}`)
		ok1, got1, _, err := h.match(context.Background(), live1, db, nil, nil, nil, false)
		require.NoError(t, err)
		require.True(t, ok1)
		require.NotNil(t, got1)
		require.True(t, db.SeenWholeRunClearValue(clearAppVal), "exact hit through matchCascade must record clear values")

		live2 := makeLiveReq(t, "POST", "http://api.example.com/consume", map[string]string{"Content-Type": "application/json"}, `{"token":"`+clearAppVal+`"}`)
		ok2, got2, _, err := h.match(context.Background(), live2, db, nil, nil, nil, false)
		require.NoError(t, err)
		require.False(t, ok2, "application value seen in clear on an earlier exact hit must be refused")
		require.Nil(t, got2)
	})

	t.Run("oversized_json_body_over_256kib_gives_up_and_fails_closed", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		pad := strings.Repeat("a", (256<<10)+128)
		mLarge := makeRecordedHTTPMock(
			"mock-large", "POST", "http://api.example.com/bulk",
			map[string]string{"Content-Type": "application/json"},
			`{"ts":"2026-12-23T10:00:00Z","pad":"`+pad+`"}`,
			`{"ok":true}`,
			recAt,
		)
		mNext := makeRecordedHTTPMock(
			"mock-next", "POST", "http://api.example.com/next",
			map[string]string{"Content-Type": "application/json"},
			`{"token":"A1b2C3d4E5f6G7h8I9j0K1l2"}`,
			`{"ok":true}`,
			recAt.Add(time.Second),
		)
		db := newWholeRunMockDB(true, mLarge, mNext)
		pool, _ := db.GetPerTestMocksInWindow()
		liveLarge := makeLiveReq(t, "POST", "http://api.example.com/bulk",
			map[string]string{"Content-Type": "application/json"},
			`{"ts":"2026-12-24T02:00:05Z","pad":"`+pad+`"}`,
		)
		served, diag, _, err := h.strictServe(context.Background(), liveLarge, pool, pool, db, strictNoise{}, false)
		require.NoError(t, err)
		require.Nil(t, served, "request body >256 KiB must give up rather than match changing values")
		require.NotNil(t, diag)
		require.True(t, db.overflow, "request body >256 KiB must fail closed by marking clear-value overflow")

		// Subsequent opaque-token call in the same run must fail closed once
		// clear-value tracking has overflowed.
		pool2, _ := db.GetPerTestMocksInWindow()
		liveNext := makeLiveReq(t, "POST", "http://api.example.com/next",
			map[string]string{"Content-Type": "application/json"},
			`{"token":"Z9y8X7w6V5u4T3s2R1q0P9o8"}`,
		)
		served2, diag2, _, err := h.strictServe(context.Background(), liveNext, pool2, pool2, db, strictNoise{}, false)
		require.NoError(t, err)
		require.Nil(t, served2, "opaque token must fail closed after clear-value overflow")
		require.NotNil(t, diag2)
	})

	t.Run("oversized_json_arrays_over_64_gives_up", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		var recParts, liveParts []string
		for i := 0; i < 65; i++ {
			recParts = append(recParts, fmt.Sprintf(`"a%d":["2026-12-23T10:00:00Z"]`, i))
			liveParts = append(liveParts, fmt.Sprintf(`"a%d":["2026-12-24T02:00:05Z"]`, i))
		}
		m := makeRecordedHTTPMock(
			"mock-arrays", "POST", "http://api.example.com/arrays",
			map[string]string{"Content-Type": "application/json"},
			"{"+strings.Join(recParts, ",")+"}",
			`{"ok":true}`,
			recAt,
		)
		db := newWholeRunMockDB(true, m)
		pool, _ := db.GetPerTestMocksInWindow()
		live := makeLiveReq(t, "POST", "http://api.example.com/arrays",
			map[string]string{"Content-Type": "application/json"},
			"{"+strings.Join(liveParts, ",")+"}",
		)
		served, diag, _, err := h.strictServe(context.Background(), live, pool, pool, db, strictNoise{}, false)
		require.NoError(t, err)
		require.Nil(t, served, "JSON body exceeding 64 arrays must give up cleanly")
		require.NotNil(t, diag)
		require.True(t, db.overflow, "JSON body exceeding 64 arrays must mark clear-value overflow")
	})

	t.Run("disabled_outside_whole_run_mode", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		m := makeRecordedHTTPMock(
			"mock-0", "POST", "http://api.example.com/orders",
			map[string]string{"Content-Type": "application/json"},
			`{"id":"550e8400-e29b-41d4-a716-446655440000","item":"book"}`,
			`{"ok":true}`,
			recAt,
		)
		db := newWholeRunMockDB(false, m)
		pool, _ := db.GetPerTestMocksInWindow()
		live := makeLiveReq(t, "POST", "http://api.example.com/orders", map[string]string{"Content-Type": "application/json"}, `{"id":"661f9511-f3ac-52e5-b827-557766551111","item":"book"}`)
		served, diag, _, err := h.strictServe(context.Background(), live, pool, pool, db, strictNoise{}, false)
		require.NoError(t, err)
		require.Nil(t, served, "per-test judged mode / keploy test must never activate whole-run changing-values fallback")
		require.NotNil(t, diag)
	})
}
