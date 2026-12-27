package generic_test

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestGeneric_OutsideRecordingChangedValueRefusedInTest verifies that a
// call INSIDE an open test never receives an outside-every-test (startup,
// pool, or between-test gap) recording with an unclear/different changed value,
// while still allowing exact matches, proven clock/app-made differences
// (VerdictAppMinted), marked noise, and the open test's own recordings.
func TestGeneric_OutsideRecordingChangedValueRefusedInTest(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveAt := recAt.Add(time.Hour)

	mkStr := func(name, req, resp string, at time.Time, lt models.Lifetime) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: req}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: resp}},
				}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: lt == models.LifetimePerTest,
				Lifetime:   lt,
			},
		}
	}

	setupInTest := func(t *testing.T, own, bg []*models.Mock) *proxy.MockManager {
		t.Helper()
		t.Setenv("KEPLOY_PROVEN", "1")
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		allRec := append(append([]*models.Mock(nil), own...), bg...)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allRec {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
		mm.SetMocksWithWindow(own, bg, models.BaseTime, recAt.Add(2*time.Hour))
		bgNames := make([]string, 0, len(bg))
		for _, m := range bg {
			bgNames = append(bgNames, m.Name)
		}
		if len(bgNames) > 0 {
			mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
		}
		mm.ServeExactTest("test-1", own)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	t.Run("startup_bg_read_changed_unclear_id_refused_in_test", func(t *testing.T) {
		// Unowned startup/background read for U7; live test asks U11 (unclear diff, sole unused recording).
		mBg := mkStr("bg-read-u7", "GET user:U7\r\n", "VAL_U7\r\n", recAt, models.LifetimeSession)
		mm := setupInTest(t, nil, []*models.Mock{mBg})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET user:U11\r\n")}, mm); err == nil && ok {
			t.Fatalf("in-test read for U11 MUST NOT receive outside-test recording for U7, got resp=%+v", resp)
		}
		// Exact U7 still serves.
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET user:U7\r\n")}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "VAL_U7\r\n" {
			t.Fatalf("in-test exact read for U7 MUST serve VAL_U7, got ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	t.Run("spent_bg_read_changed_unclear_id_refused_in_test", func(t *testing.T) {
		// Outside recording for U7 already used once, then inside test live asks U11.
		mBg := mkStr("bg-spent-u7", "GET user:U7\r\n", "VAL_U7\r\n", recAt, models.LifetimeSession)
		mm := setupInTest(t, nil, []*models.Mock{mBg})
		ok1, _, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET user:U7\r\n")}, mm)
		if err1 != nil || !ok1 {
			t.Fatalf("initial exact U7 read MUST serve: ok=%v err=%v", ok1, err1)
		}
		if ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET user:U11\r\n")}, mm); err2 == nil && ok2 {
			t.Fatalf("in-test read for U11 MUST NOT receive spent outside-test recording for U7, got resp=%+v", resp2)
		}
	})

	t.Run("bg_sql_read_changed_id_refused_in_test", func(t *testing.T) {
		mBg := mkStr("bg-sql-u7", "SELECT id, tier FROM accounts WHERE id = 'U7'", "TIER_U7", recAt, models.LifetimeSession)
		mm := setupInTest(t, nil, []*models.Mock{mBg})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SELECT id, tier FROM accounts WHERE id = 'U11'")}, mm); err == nil && ok {
			t.Fatalf("in-test SQL read for U11 MUST NOT receive outside-test recording for U7, got resp=%+v", resp)
		}
	})

	t.Run("bg_read_moved_timestamp_only_still_served_in_test", func(t *testing.T) {
		recReq := `{"op":"get","user":"U7","ts":"2026-12-26T10:00:00Z"}`
		liveReq := `{"op":"get","user":"U7","ts":"2026-12-26T11:00:00Z"}`
		mBg := mkStr("bg-clock-u7", recReq, `{"ok":true}`, recAt, models.LifetimeSession)
		mm := setupInTest(t, nil, []*models.Mock{mBg})
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveReq)}, mm)
		if err != nil || !ok || len(resp) == 0 {
			opts := integrations.DynamicValOptions(mm, recAt)
			vTS, kTS, rTS := dynamicval.MatchFieldValueVerdict("ts", "2026-12-26T10:00:00Z", "2026-12-26T11:00:00Z", opts)
			t.Fatalf("in-test read against outside recording with moved timestamp only MUST serve: ok=%v resp=%+v err=%v (inc=%v ts=%v/%v/%q)", ok, resp, err, opts.IndexIncomplete, vTS, kTS, rTS)
		}
	})

	t.Run("bg_read_changed_uuid_refused_in_test", func(t *testing.T) {
		recReq := `{"op":"get","user":"U7","ts":"2026-12-26T10:00:00Z","req_id":"f47ac10b-58cc-4372-a567-0e02b2c3d479"}`
		liveReq := `{"op":"get","user":"U7","ts":"2026-12-26T11:00:00Z","req_id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"}`
		mBg := mkStr("bg-uuid-u7", recReq, `{"ok":true}`, recAt, models.LifetimeSession)
		mm := setupInTest(t, nil, []*models.Mock{mBg})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveReq)}, mm); err == nil && ok {
			t.Fatalf("in-test read against outside recording with changed UUID MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("bg_read_marked_noise_still_served_in_test", func(t *testing.T) {
		mBg := mkStr("bg-noisy-u7", `{"op":"get","user":"U7"}`, `{"ok":true}`, recAt, models.LifetimeSession)
		mBg.Noise = []string{"^U7$"}
		mm := setupInTest(t, nil, []*models.Mock{mBg})
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"get","user":"U11"}`)}, mm)
		if err != nil || !ok || len(resp) == 0 {
			t.Fatalf("in-test read against outside recording with marked noise MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	t.Run("bg_read_last_door_similarity_changed_key_refused_in_test", func(t *testing.T) {
		// Unparsed custom read frame whose binary similarity > 0.4 against an outside recording.
		rec := "FETCH profile_v1 account=U7 region=us-east-1 flags=active\r\n"
		live := "FETCH profile_v1 account=U11 region=us-east-1 flags=active\r\n"
		mBg := mkStr("bg-custom-u7", rec, "PROFILE_U7\r\n", recAt, models.LifetimeSession)
		mm := setupInTest(t, nil, []*models.Mock{mBg})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(live)}, mm); err == nil && ok {
			t.Fatalf("in-test custom read for U11 MUST NOT receive outside-test recording for U7 via dynamicval or last-door, got resp=%+v", resp)
		}
	})
}
