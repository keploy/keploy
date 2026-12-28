package http

import (
	"context"
	nethttp "net/http"
	"net/url"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestStrictHTTP_JSONRPCRootID_ClockDays_TTL verifies that strict dynamic
// matching handles plain-number request fields that change naturally across
// replays while continuing to refuse unrelated numeric changes:
//   - JSON-RPC 2.0 request with random numeric root id
//   - clock-relative day counts (days_overdue / days_left) shifted by the exact calendar day delta
//   - remaining lifetime seconds (expires_in / ttl_seconds) with <=10s drift when >=60s
func TestStrictHTTP_JSONRPCRootID_ClockDays_TTL(t *testing.T) {
	now := time.Now().UTC()
	yesterday := now.Add(-24 * time.Hour)

	cases := []struct {
		name     string
		endpoint string
		recTime  time.Time
		recBody  string
		liveBody string
	}{
		{
			name:     "jsonrpc_random_numeric_id",
			endpoint: "http://odoo.local/jsonrpc",
			recTime:  now.Add(-time.Minute),
			recBody:  `{"jsonrpc":"2.0","method":"call","params":{"model":"res.partner"},"id":482913377}`,
			liveBody: `{"jsonrpc":"2.0","method":"call","params":{"model":"res.partner"},"id":719402856}`,
		},
		{
			name:     "days_overdue_next_day_plus_one",
			endpoint: "http://mail.local/v1/send",
			recTime:  yesterday,
			recBody:  `{"template":"overdue","to":"billing@example.com","vars":{"days_overdue":12}}`,
			liveBody: `{"template":"overdue","to":"billing@example.com","vars":{"days_overdue":13}}`,
		},
		{
			name:     "expires_in_numeric_off_by_one_second",
			endpoint: "http://auth.local/v1/sessions",
			recTime:  now.Add(-time.Minute),
			recBody:  `{"jti":"tok-9f8e7d6c","expires_in":3599}`,
			liveBody: `{"jti":"tok-9f8e7d6c","expires_in":3598}`,
		},
		{
			name:     "expires_in_3600_to_3589_matches_3_13_23",
			endpoint: "http://auth.local/v1/sessions",
			recTime:  now.Add(-time.Minute),
			recBody:  `{"jti":"tok-9f8e7d6c","expires_in":3600}`,
			liveBody: `{"jti":"tok-9f8e7d6c","expires_in":3589}`,
		},
		{
			name:     "expires_in_59_to_58_matches_3_13_23",
			endpoint: "http://auth.local/v1/sessions",
			recTime:  now.Add(-time.Minute),
			recBody:  `{"jti":"tok-9f8e7d6c","expires_in":59}`,
			liveBody: `{"jti":"tok-9f8e7d6c","expires_in":58}`,
		},
	}

	h := &HTTP{Logger: zap.NewNop()}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.endpoint)
			if err != nil {
				t.Fatalf("parse url: %v", err)
			}
			liveIn := &req{
				method: nethttp.MethodPost,
				url:    u,
				header: nethttp.Header{"Host": {u.Host}, "Content-Type": {"application/json"}},
				body:   []byte(tc.liveBody),
			}

			// 1. Released behavior (ExactMatchingArmed=false) must answer.
			recRel := makeHTTPUnitMock("rec-rel", nethttp.MethodPost, tc.endpoint,
				map[string]string{"Host": u.Host, "Content-Type": "application/json"},
				tc.recBody, models.LifetimeSession, tc.recTime)
			recRel.TestModeInfo.Consume = models.ConsumeReuse
			relDb := &exactMatchingMockReplayDb{
				mockMemDb: &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{recRel}},
				armed:     false,
			}
			okRel, stubRel, _, errRel := h.match(context.Background(), liveIn, relDb, nil, nil, nil, false, false, false, true, false)
			if errRel != nil || !okRel || stubRel == nil {
				t.Fatalf("released selection failed: ok=%v stub=%v err=%v", okRel, stubRel, errRel)
			}

			// 2. Strict behavior (ExactMatchingArmed=true) must also answer.
			recStrict := makeHTTPUnitMock("rec-strict", nethttp.MethodPost, tc.endpoint,
				map[string]string{"Host": u.Host, "Content-Type": "application/json"},
				tc.recBody, models.LifetimeSession, tc.recTime)
			recStrict.TestModeInfo.Consume = models.ConsumeReuse
			strictDb := &exactMatchingMockReplayDb{
				mockMemDb: &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{recStrict}},
				armed:     true,
			}
			okStrict, stubStrict, diagStrict, errStrict := h.match(context.Background(), liveIn, strictDb, nil, nil, nil, false, false, false, true, false)
			if errStrict != nil || !okStrict || stubStrict == nil {
				t.Fatalf("strict refused where released answered: ok=%v stub=%v differs=%v err=%v", okStrict, stubStrict, differs(diagStrict), errStrict)
			}
		})
	}

	// Negative guards over full HTTP match: non-JSON-RPC id, nested JSON-RPC
	// params.id, wrong days_overdue delta, and large expires_in jump MUST stay
	// refused in strict mode.
	negCases := []struct {
		name     string
		endpoint string
		recTime  time.Time
		recBody  string
		liveBody string
		wantDiff string
	}{
		{
			name:     "non_jsonrpc_numeric_id_refused",
			endpoint: "http://api.local/v1/users",
			recTime:  now.Add(-time.Minute),
			recBody:  `{"method":"call","id":482913377}`,
			liveBody: `{"method":"call","id":719402856}`,
			wantDiff: "body.id",
		},
		{
			name:     "jsonrpc_nested_params_id_refused",
			endpoint: "http://odoo.local/jsonrpc",
			recTime:  now.Add(-time.Minute),
			recBody:  `{"jsonrpc":"2.0","method":"call","params":{"id":42},"id":1}`,
			liveBody: `{"jsonrpc":"2.0","method":"call","params":{"id":99},"id":2}`,
			wantDiff: "body.params.id",
		},
		{
			name:     "days_overdue_wrong_delta_refused",
			endpoint: "http://mail.local/v1/send",
			recTime:  yesterday,
			recBody:  `{"template":"overdue","vars":{"days_overdue":12}}`,
			liveBody: `{"template":"overdue","vars":{"days_overdue":14}}`,
			wantDiff: "body.vars.days_overdue",
		},
		{
			name:     "expires_in_config_jump_refused",
			endpoint: "http://auth.local/v1/sessions",
			recTime:  now.Add(-time.Minute),
			recBody:  `{"jti":"tok-9f8e7d6c","expires_in":3600}`,
			liveBody: `{"jti":"tok-9f8e7d6c","expires_in":7200}`,
			wantDiff: "body.expires_in",
		},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			u, _ := url.Parse(tc.endpoint)
			liveIn := &req{
				method: nethttp.MethodPost,
				url:    u,
				header: nethttp.Header{"Host": {u.Host}, "Content-Type": {"application/json"}},
				body:   []byte(tc.liveBody),
			}
			rec := makeHTTPUnitMock("rec-neg", nethttp.MethodPost, tc.endpoint,
				map[string]string{"Host": u.Host, "Content-Type": "application/json"},
				tc.recBody, models.LifetimeSession, tc.recTime)
			rec.TestModeInfo.Consume = models.ConsumeReuse
			strictDb := &exactMatchingMockReplayDb{
				mockMemDb: &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{rec}},
				armed:     true,
			}
			ok, stub, diag, err := h.match(context.Background(), liveIn, strictDb, nil, nil, nil, false, false, false, true, false)
			if err != nil || ok || stub != nil || !hasField(differs(diag), tc.wantDiff) {
				t.Fatalf("strict must refuse %s naming %s: ok=%v stub=%v differs=%v err=%v", tc.name, tc.wantDiff, ok, stub, differs(diag), err)
			}
		})
	}
}
