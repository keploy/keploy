package generic_test

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestGenericDynamicVal_HiveURLPathSegmentsServedAcrossDaysAndYears(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	now := time.Now().UTC().Truncate(time.Second)

	cases := []struct {
		name     string
		recAt    time.Time
		recorded string
		live     string
		wantOK   bool
	}{
		{
			name:     "next_day",
			recAt:    now.Add(-24 * time.Hour),
			recorded: `{"url":"https://bucket.s3.amazonaws.com/events/year=2026/month=12/day=25/part-0.json"}`,
			live:     `{"url":"https://bucket.s3.amazonaws.com/events/year=2026/month=12/day=26/part-0.json"}`,
			wantOK:   true,
		},
		{
			name:     "year_boundary",
			recAt:    now.Add(-24 * time.Hour),
			recorded: `{"url":"https://bucket.s3.amazonaws.com/events/year=2026/month=12/day=31/part-0.json"}`,
			live:     `{"url":"https://bucket.s3.amazonaws.com/events/year=2027/month=01/day=01/part-0.json"}`,
			wantOK:   true,
		},
		{
			name:     "retention_30d_path",
			recAt:    now.Add(-30 * 24 * time.Hour),
			recorded: `{"url":"https://bucket.s3.amazonaws.com/events/year=2026/month=11/day=26/part-0.json"}`,
			live:     `{"url":"https://bucket.s3.amazonaws.com/events/year=2026/month=12/day=26/part-0.json"}`,
			wantOK:   true,
		},
		{
			name:     "wrong_table_refused",
			recAt:    now.Add(-24 * time.Hour),
			recorded: `{"url":"https://bucket.s3.amazonaws.com/events/year=2026/month=12/day=25/part-0.json"}`,
			live:     `{"url":"https://bucket.s3.amazonaws.com/orders/year=2026/month=12/day=26/part-0.json"}`,
			wantOK:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := mkGenericTextMock("hive-"+tc.name, tc.recorded, "RESP-"+tc.name, models.LifetimeSession, false, tc.recAt)
			mm := setupExactGenericMM(t, []*models.Mock{m})
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(tc.live)}, mm)
			if err != nil {
				t.Fatalf("%s: unexpected err: %v", tc.name, err)
			}
			if ok != tc.wantOK {
				t.Fatalf("%s: ok=%v, want %v (resp=%v)", tc.name, ok, tc.wantOK, resp)
			}
		})
	}
}
