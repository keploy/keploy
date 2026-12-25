package http

import (
	"context"
	"fmt"
	nethttp "net/http"
	"net/url"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestHTTP_SharedDate_NowVsMinus1h_No2MinDrift_NoShortShiftGate(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)

	// 1. now() vs now()-1h on the same day MUST NOT match as same clock distance.
	nowSameDay := recAt.Add(3 * time.Second)
	optsSameDay := dynamicval.Options{FieldName: "query.since", RecordedAt: recAt, Now: nowSameDay}
	if moved, _ := isMovedClockTimePairExact("query.since", "2026-12-25T14:00:00Z", "2026-12-25T13:00:03Z", optsSameDay); moved {
		t.Fatalf("HTTP isMovedClockTimePairExact must reject now() vs now()-1h on same day")
	}
	if same, _ := sameClockDistanceStrict("query.since", "2026-12-25T14:00:00Z", "2026-12-25T13:00:03Z", optsSameDay); same {
		t.Fatalf("HTTP sameClockDistanceStrict must reject now() vs now()-1h on same day")
	}

	// 2. Old 2-minute tolerance is GONE: 90s drift (non-step) MUST return false.
	nowNextDay := time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC)
	optsNextDay := dynamicval.Options{FieldName: "query.since", RecordedAt: recAt, Now: nowNextDay}
	if moved, _ := isMovedClockTimePairExact("query.since", "2026-12-25T14:00:15Z", "2026-12-26T14:01:45Z", optsNextDay); moved {
		t.Fatalf("HTTP isMovedClockTimePairExact must reject 90s drift (>10s, non-step)")
	}
	if equalValueAtSameClockDistance("2026-12-25T14:00:15Z", recAt, recAt.Add(90*time.Second)) {
		t.Fatalf("HTTP equalValueAtSameClockDistance must reject 90s clock shift (>10s, non-step)")
	}

	// 3. Old <1m clockShift gate is GONE: 15s replay shift with moving now() confirms!
	now15s := recAt.Add(15 * time.Second)
	opts15s := dynamicval.Options{FieldName: "query.ts", RecordedAt: recAt, Now: now15s}
	if moved, exactTZ := isMovedClockTimePairExact("query.ts", "2026-12-25T14:00:00Z", "2026-12-25T14:00:15Z", opts15s); !moved || !exactTZ {
		t.Fatalf("HTTP isMovedClockTimePairExact must confirm 15s replay shift of now(): moved=%v exactTZ=%v", moved, exactTZ)
	}

	// 4. Whole-step 60m bucket (:05 -> :55) confirms cleanly.
	rec05 := time.Date(2026, 12, 25, 10, 5, 0, 0, time.UTC)
	now55 := time.Date(2026, 12, 25, 11, 55, 0, 0, time.UTC)
	optsStep := dynamicval.Options{FieldName: "query.bucket", RecordedAt: rec05, Now: now55}
	if moved, _ := isMovedClockTimePairExact("query.bucket", "2026-12-25T10:00:00Z", "2026-12-25T11:00:00Z", optsStep); !moved {
		t.Fatalf("HTTP isMovedClockTimePairExact must confirm 60m rounded step (:05 -> :55)")
	}

	// 5. Untyped 10-digit order numbers MUST NEVER be treated as moving dates.
	optsOrder := dynamicval.Options{FieldName: "query.order_id", RecordedAt: recAt, Now: nowNextDay}
	if moved, _ := isMovedClockTimePairExact("query.order_id", "1798200000", "1798286400", optsOrder); moved {
		t.Fatalf("HTTP isMovedClockTimePairExact must NEVER treat order_id 10-digit numbers as Unix epochs")
	}
	// Time-named epoch param (created_at) still works.
	optsCreated := dynamicval.Options{FieldName: "query.created_at", RecordedAt: recAt, Now: nowNextDay}
	if moved, _ := isMovedClockTimePairExact("query.created_at", "1766671200", "1766757600", optsCreated); !moved {
		t.Fatalf("HTTP isMovedClockTimePairExact must confirm time-named created_at Unix epoch moved by 1 day")
	}
}

func TestHTTP_SharedDate_StrictClockDistanceOverrideFits_UnixEpochCreatedGte(t *testing.T) {
	now := time.Now().UTC()
	day2 := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	day1 := day2.Add(-24 * time.Hour)
	recAt := now.Add(-24 * time.Hour)

	day1Epoch := fmt.Sprintf("%d", day1.Unix())
	day2Epoch := fmt.Sprintf("%d", day2.Unix())

	rec1 := makeHTTPUnitMock("stripe-day1", nethttp.MethodGet,
		"http://api.stripe.local/v1/charges?created[gte]="+day1Epoch,
		map[string]string{"Host": "api.stripe.local"}, "", models.LifetimePerTest, recAt)
	rec2 := makeHTTPUnitMock("stripe-day2", nethttp.MethodGet,
		"http://api.stripe.local/v1/charges?created[gte]="+day2Epoch,
		map[string]string{"Host": "api.stripe.local"}, "", models.LifetimePerTest, recAt.Add(time.Second))

	db := &noSDKExactMockDb{
		mockMemDb: &mockMemDb{
			mocks:                  []*models.Mock{rec1, rec2},
			updateUnFilteredReturn: true,
			deleteFilteredReturn:   true,
		},
		pairs: models.NewHeaderPreferencePairs(),
	}

	u, err := url.Parse("http://api.stripe.local/v1/charges?created[gte]=" + day2Epoch)
	if err != nil {
		t.Fatalf("url.Parse failed: %v", err)
	}
	input := &req{
		method: nethttp.MethodGet,
		url:    u,
		header: nethttp.Header{"Host": {"api.stripe.local"}},
	}
	live := destination{host: "api.stripe.local"}
	h := &HTTP{Logger: zap.NewNop()}

	served, _, _, err := h.strictClockDistanceOverrideFits(
		context.Background(),
		input,
		live,
		[]*models.Mock{rec2},
		[]*models.Mock{rec1, rec2},
		nil,
		db,
		strictNoise{},
		false,
		nil,
	)
	if err != nil {
		t.Fatalf("strictClockDistanceOverrideFits error: %v", err)
	}
	if served == nil || served.Name != "stripe-day1" {
		gotName := "<nil>"
		if served != nil {
			gotName = served.Name
		}
		t.Fatalf("strictClockDistanceOverrideFits on created[gte] Unix epoch = %s, want stripe-day1", gotName)
	}
}

func TestHTTP_SharedDate_SameDaySubDayStepNeverOverridesEqual(t *testing.T) {
	now := time.Now().UTC()
	curHour := now.Truncate(time.Hour)
	prevHour := curHour.Add(-time.Hour)
	recAt := prevHour.Add(50 * time.Minute)
	slot1 := prevHour.Add(-5 * time.Hour).Format(time.RFC3339)
	slot2 := curHour.Add(-5 * time.Hour).Format(time.RFC3339)

	r1 := makeHTTPUnitMock("avail-slot1", nethttp.MethodGet,
		"http://api.booking.local/availability?start="+slot1,
		map[string]string{"Host": "api.booking.local"}, "", models.LifetimePerTest, recAt)
	r2 := makeHTTPUnitMock("avail-slot2", nethttp.MethodGet,
		"http://api.booking.local/availability?start="+slot2,
		map[string]string{"Host": "api.booking.local"}, "", models.LifetimePerTest, recAt.Add(time.Second))

	db := &noSDKExactMockDb{
		mockMemDb: &mockMemDb{
			mocks:                  []*models.Mock{r1, r2},
			updateUnFilteredReturn: true,
			deleteFilteredReturn:   true,
		},
		pairs: models.NewHeaderPreferencePairs(),
	}
	u2, err := url.Parse("http://api.booking.local/availability?start=" + slot2)
	if err != nil {
		t.Fatalf("url.Parse failed: %v", err)
	}
	input2 := &req{
		method: nethttp.MethodGet,
		url:    u2,
		header: nethttp.Header{"Host": {"api.booking.local"}},
	}
	live := destination{host: "api.booking.local"}
	h := &HTTP{Logger: zap.NewNop()}

	// Order 1: 10:00 arrives before 09:00 on the same day. Sub-day 60m step
	// must NEVER override unused literally equal r2 with r1.
	served, _, _, err := h.strictClockDistanceOverrideFits(
		context.Background(), input2, live,
		[]*models.Mock{r2}, []*models.Mock{r1, r2},
		nil, db, strictNoise{}, false, nil,
	)
	if err != nil {
		t.Fatalf("strictClockDistanceOverrideFits error: %v", err)
	}
	if served != nil {
		t.Fatalf("same-day sub-day step must NOT override equal r2, got %s", served.Name)
	}

	// Order 2 (point 58 shape: 10:00, 10:00, 09:00): after r2 is served once,
	// a second 10:00 must STILL not steal unused r1 (09:00) via 60m step.
	servedInReplayFor(db).recordServedInReplay(r2.Name)
	served2, _, _, err := h.strictClockDistanceOverrideFits(
		context.Background(), input2, live,
		[]*models.Mock{r2}, []*models.Mock{r1, r2},
		nil, db, strictNoise{}, false, nil,
	)
	if err != nil {
		t.Fatalf("second strictClockDistanceOverrideFits error: %v", err)
	}
	if served2 != nil {
		t.Fatalf("repeat 10:00 on same day must NOT steal 09:00 via sub-day step, got %s", served2.Name)
	}
}

type indexedExactMockDb struct {
	*noSDKExactMockDb
	all []*models.Mock
}

func (d *indexedExactMockDb) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	for _, m := range d.all {
		m := m
		if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
			break
		}
	}
	return true, nil
}

func TestHTTP_SharedDate_RepeatedWriteAppMintedTime25sOffNotRefused(t *testing.T) {
	realNow := time.Now().UTC().Truncate(time.Second)
	recAt1 := realNow.Add(-2*time.Hour - 30*time.Second)
	recAt2 := realNow.Add(-2 * time.Hour)

	// In recording, the worker captured started_at BEFORE a 25s OpenAI call,
	// so started_at is 25s before recAt2 (25s apart from liveTs so they can
	// never both land on a 1m step). In replay, the OpenAI call is mocked so
	// both POSTs leave with started_at == realNow (25s offset delta > 10s,
	// non-step, AppMinted timestamp).
	t1 := recAt1.Add(-25 * time.Second).Format(time.RFC3339)
	t2 := recAt2.Add(-25 * time.Second).Format(time.RFC3339)
	liveTs := realNow.Format(time.RFC3339)

	r1 := makeHTTPUnitMock("usage-r1", nethttp.MethodPost,
		"http://api.worker.local/usage",
		map[string]string{"Host": "api.worker.local", "Content-Type": "application/json"},
		fmt.Sprintf(`{"model":"gpt-4","started_at":"%s"}`, t1), models.LifetimePerTest, recAt1)
	r2 := makeHTTPUnitMock("usage-r2", nethttp.MethodPost,
		"http://api.worker.local/usage",
		map[string]string{"Host": "api.worker.local", "Content-Type": "application/json"},
		fmt.Sprintf(`{"model":"gpt-4","started_at":"%s"}`, t2), models.LifetimePerTest, recAt2)

	db := &indexedExactMockDb{
		noSDKExactMockDb: &noSDKExactMockDb{
			mockMemDb: &mockMemDb{
				mocks:                  []*models.Mock{r2},
				updateUnFilteredReturn: true,
				deleteFilteredReturn:   true,
			},
			pairs: models.NewHeaderPreferencePairs(),
		},
		all: []*models.Mock{r1, r2},
	}
	u, err := url.Parse("http://api.worker.local/usage")
	if err != nil {
		t.Fatalf("url.Parse failed: %v", err)
	}
	// Second repeated write arrives in the same second as the first (25s off
	// from r2's started_at, >10s, non-step, AppMinted). Must be SERVED, not refused.
	input := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"api.worker.local"}, "Content-Type": {"application/json"}},
		body:   []byte(fmt.Sprintf(`{"model":"gpt-4","started_at":"%s"}`, liveTs)),
	}
	live := destination{host: "api.worker.local"}
	h := &HTTP{Logger: zap.NewNop()}
	own := func(*models.Mock) bool { return true }

	served, _, _, err := h.strictDynamicValServeModeWithPrev(
		context.Background(), input, live,
		[]*models.Mock{r2}, own, db,
		strictNoise{}, true, nil, nil,
		true, r1, nil,
	)
	if err != nil {
		t.Fatalf("strictDynamicValServeModeWithPrev error: %v", err)
	}
	if served == nil || served.Name != "usage-r2" {
		gotName := "<nil>"
		if served != nil {
			gotName = served.Name
		}
		t.Fatalf("repeated write with AppMinted timestamp 25s off = %s, want usage-r2 (must not be refused)", gotName)
	}
}

func TestHTTP_SharedDate_CompactYYYYMMDDHH_SameDayNeverOverridesEqual(t *testing.T) {
	// Node dashboard calling GET /stats?hour=2026122509 (R1) and 2026122510 (R2)
	// replayed on the same day: hour 10 arriving first MUST get R2 (override=nil),
	// never R1, even if wall-clock happens to sit near minute 50.
	now := time.Now().UTC()
	curHour := now.Truncate(time.Hour)
	prevHour := curHour.Add(-time.Hour)
	recAt := prevHour.Add(50 * time.Minute)
	h1 := prevHour.Add(-5 * time.Hour).Format("2006010215")
	h2 := curHour.Add(-5 * time.Hour).Format("2006010215")

	r1 := makeHTTPUnitMock("stats-h1", nethttp.MethodGet,
		"http://api.dash.local/stats?hour="+h1,
		map[string]string{"Host": "api.dash.local"}, "", models.LifetimePerTest, recAt)
	r2 := makeHTTPUnitMock("stats-h2", nethttp.MethodGet,
		"http://api.dash.local/stats?hour="+h2,
		map[string]string{"Host": "api.dash.local"}, "", models.LifetimePerTest, recAt.Add(time.Second))

	db := &noSDKExactMockDb{
		mockMemDb: &mockMemDb{
			mocks:                  []*models.Mock{r1, r2},
			updateUnFilteredReturn: true,
			deleteFilteredReturn:   true,
		},
		pairs: models.NewHeaderPreferencePairs(),
	}
	u2, err := url.Parse("http://api.dash.local/stats?hour=" + h2)
	if err != nil {
		t.Fatalf("url.Parse failed: %v", err)
	}
	input2 := &req{
		method: nethttp.MethodGet,
		url:    u2,
		header: nethttp.Header{"Host": {"api.dash.local"}},
	}
	live := destination{host: "api.dash.local"}
	h := &HTTP{Logger: zap.NewNop()}

	served, _, _, err := h.strictClockDistanceOverrideFits(
		context.Background(), input2, live,
		[]*models.Mock{r2}, []*models.Mock{r1, r2},
		nil, db, strictNoise{}, false, nil,
	)
	if err != nil {
		t.Fatalf("strictClockDistanceOverrideFits error: %v", err)
	}
	if served != nil {
		t.Fatalf("compact YYYYMMDDHH on same day must NOT override equal r2, got %s", served.Name)
	}
}

func TestHTTP_SharedDate_RepeatedWriteFromToRoundedEpochNotRefused(t *testing.T) {
	// Datadog-style POST /api/v2/query/timeseries with minute-rounded ms epochs
	// in "from" and "to" sent twice after a 25s slow call is mocked in replay.
	// R2's "to" is 15s before recAt2; live "to" is 40s before now (>10s Rule 1,
	// matches 1m rounded step). Second POST must be SERVED (r2), not refused.
	realNow := time.Now().UTC()
	liveMin := realNow.Truncate(time.Minute)
	// Ensure live offset from minute boundary is >15s away from recAt2's offset.
	recAt2 := liveMin.Add(-2*time.Hour + 15*time.Second)
	if realNow.Sub(liveMin) < 25*time.Second {
		recAt2 = liveMin.Add(-2*time.Hour + 45*time.Second)
	}
	recAt1 := recAt2.Add(-25 * time.Second)

	r1To := recAt1.Truncate(time.Minute)
	r1From := r1To.Add(-5 * time.Minute)
	r2To := recAt2.Truncate(time.Minute)
	r2From := r2To.Add(-5 * time.Minute)
	liveTo := liveMin
	liveFrom := liveTo.Add(-5 * time.Minute)

	r1 := makeHTTPUnitMock("dd-r1", nethttp.MethodPost,
		"http://api.metrics.local/api/v2/query/timeseries",
		map[string]string{"Host": "api.metrics.local", "Content-Type": "application/json"},
		fmt.Sprintf(`{"metric":"cpu","from":%d,"to":%d}`, r1From.UnixMilli(), r1To.UnixMilli()),
		models.LifetimePerTest, recAt1)
	r2 := makeHTTPUnitMock("dd-r2", nethttp.MethodPost,
		"http://api.metrics.local/api/v2/query/timeseries",
		map[string]string{"Host": "api.metrics.local", "Content-Type": "application/json"},
		fmt.Sprintf(`{"metric":"cpu","from":%d,"to":%d}`, r2From.UnixMilli(), r2To.UnixMilli()),
		models.LifetimePerTest, recAt2)

	db := &indexedExactMockDb{
		noSDKExactMockDb: &noSDKExactMockDb{
			mockMemDb: &mockMemDb{
				mocks:                  []*models.Mock{r2},
				updateUnFilteredReturn: true,
				deleteFilteredReturn:   true,
			},
			pairs: models.NewHeaderPreferencePairs(),
		},
		all: []*models.Mock{r1, r2},
	}
	u, err := url.Parse("http://api.metrics.local/api/v2/query/timeseries")
	if err != nil {
		t.Fatalf("url.Parse failed: %v", err)
	}
	input := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"api.metrics.local"}, "Content-Type": {"application/json"}},
		body:   []byte(fmt.Sprintf(`{"metric":"cpu","from":%d,"to":%d}`, liveFrom.UnixMilli(), liveTo.UnixMilli())),
	}
	live := destination{host: "api.metrics.local"}
	h := &HTTP{Logger: zap.NewNop()}
	own := func(*models.Mock) bool { return true }

	served, _, _, err := h.strictDynamicValServeModeWithPrev(
		context.Background(), input, live,
		[]*models.Mock{r2}, own, db,
		strictNoise{}, true, nil, nil,
		true, r1, nil,
	)
	if err != nil {
		t.Fatalf("strictDynamicValServeModeWithPrev error: %v", err)
	}
	if served == nil || served.Name != "dd-r2" {
		gotName := "<nil>"
		if served != nil {
			gotName = served.Name
		}
		t.Fatalf("repeated POST with minute-rounded from/to ms epochs = %s, want dd-r2 (must not be refused)", gotName)
	}
}
