package generic_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestGeneric_OutsideAndOwnReadGuards verifies the three read-isolation doors
// through the shared outside-recording entrance:
//  1. A read inside a test or in a gap between tests against an outside
//     recording refuses changed UUID, ObjectId, and token values (used or
//     unused), while still allowing moved timestamps and noise-marked fields.
//  2. A read inside a test against the test's own already-used recording
//     refuses changed UUID/ObjectId/token values while serving equal repeats.
//  3. An equal read always receives its own recording even after an earlier
//     changed-value call consumed that recording first.
func TestGeneric_OutsideAndOwnReadGuards(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveAt := recAt.Add(time.Hour)

	const (
		uuidA = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		uuidB = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
		oidA  = "507f1f77bcf86cd799439011"
		oidB  = "657f1f77bcf86cd799439022"
		tokA  = "kP9vR2xL7mQ4wZ8nB3cT6yH1jF5dS0aE"
		tokB  = "xM4nB8vC2zL6kJ9hG3fD7sA1qW5eR0tY"
	)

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

	t.Run("outside_read_changed_uuid_refused_in_test_unused_and_spent", func(t *testing.T) {
		mBg := mkStr("bg-uuid-a", fmt.Sprintf(`{"op":"read","id":"%s"}`, uuidA), `{"row":"A"}`, recAt, models.LifetimeSession)
		mm := setupInTest(t, nil, []*models.Mock{mBg})

		// Unused outside recording with changed UUID MUST refuse.
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"read","id":"%s"}`, uuidB))}, mm); err == nil && ok {
			t.Fatalf("unused outside read with changed UUID must refuse in test, got resp=%+v", resp)
		}
		// Exact UUID A still serves and spends the outside recording.
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"read","id":"%s"}`, uuidA))}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != `{"row":"A"}` {
			t.Fatalf("exact outside read must serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		// Spent outside recording with changed UUID MUST still refuse.
		if ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"read","id":"%s"}`, uuidB))}, mm); err2 == nil && ok2 {
			t.Fatalf("spent outside read with changed UUID must refuse in test, got resp=%+v", resp2)
		}
	})

	t.Run("outside_read_changed_objectid_and_token_refused_in_test", func(t *testing.T) {
		mOid := mkStr("bg-oid-a", fmt.Sprintf(`{"op":"read","doc_id":"%s"}`, oidA), `{"doc":"A"}`, recAt, models.LifetimeSession)
		mTok := mkStr("bg-tok-a", fmt.Sprintf(`{"op":"read","session_token":"%s"}`, tokA), `{"tok":"A"}`, recAt, models.LifetimeSession)
		mm := setupInTest(t, nil, []*models.Mock{mOid, mTok})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"read","doc_id":"%s"}`, oidB))}, mm); err == nil && ok {
			t.Fatalf("outside read with changed ObjectId must refuse in test, got resp=%+v", resp)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"read","session_token":"%s"}`, tokB))}, mm); err == nil && ok {
			t.Fatalf("outside read with changed token must refuse in test, got resp=%+v", resp)
		}
	})

	t.Run("outside_read_moved_timestamp_only_and_noise_still_served_in_test", func(t *testing.T) {
		mTS := mkStr("bg-ts-only", `{"op":"read","user":"U7","ts":"2026-12-26T10:00:00Z"}`, `{"ok":"ts"}`, recAt, models.LifetimeSession)
		mNoise := mkStr("bg-noise-uuid", fmt.Sprintf(`{"op":"read","user":"U8","id":"%s"}`, uuidA), `{"ok":"noise"}`, recAt, models.LifetimeSession)
		mNoise.Noise = []string{uuidA}
		mm := setupInTest(t, nil, []*models.Mock{mTS, mNoise})

		okTS, respTS, errTS := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"read","user":"U7","ts":"2026-12-26T11:00:00Z"}`)}, mm)
		if errTS != nil || !okTS || len(respTS) == 0 || respTS[0].Message[0].Data != `{"ok":"ts"}` {
			t.Fatalf("outside read with moved timestamp only must serve: ok=%v resp=%+v err=%v", okTS, respTS, errTS)
		}
		okN, respN, errN := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"read","user":"U8","id":"%s"}`, uuidB))}, mm)
		if errN != nil || !okN || len(respN) == 0 || respN[0].Message[0].Data != `{"ok":"noise"}` {
			t.Fatalf("outside read with noise-marked UUID must serve: ok=%v resp=%+v err=%v", okN, respN, errN)
		}
	})

	t.Run("outside_read_changed_uuid_refused_in_gap_between_tests", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "1")
		mT1 := mkStr("t1-own", `{"op":"read","k":"t1"}`, `{"ok":"t1"}`, recAt.Add(time.Minute), models.LifetimePerTest)
		mGap := mkStr("gap-uuid-a", fmt.Sprintf(`{"op":"read","id":"%s"}`, uuidA), `{"row":"gapA"}`, recAt.Add(2*time.Minute), models.LifetimeSession)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		allRec := []*models.Mock{mT1, mGap}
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
		mm.SetMocksWithWindow([]*models.Mock{mT1}, []*models.Mock{mGap}, models.BaseTime, recAt.Add(2*time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{"gap-uuid-a"})
		// Enter and exit test-1 so we are now in a gap between tests (not before first test).
		mm.ServeExactTest("test-1", []*models.Mock{mT1})
		mm.ServeExactPool(models.PoolKeyNone, []string{"gap-uuid-a"})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"read","id":"%s"}`, uuidB))}, mm); err == nil && ok {
			t.Fatalf("gap read with changed UUID must refuse against outside recording, got resp=%+v", resp)
		}
		okEq, respEq, errEq := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"read","id":"%s"}`, uuidA))}, mm)
		if errEq != nil || !okEq || len(respEq) == 0 || respEq[0].Message[0].Data != `{"row":"gapA"}` {
			t.Fatalf("gap exact read must serve: ok=%v resp=%+v err=%v", okEq, respEq, errEq)
		}
	})

	t.Run("own_used_read_refuses_changed_uuid_allows_equal_repeat", func(t *testing.T) {
		mOwn := mkStr("own-uuid-a", fmt.Sprintf(`{"op":"read","id":"%s"}`, uuidA), `{"own":"A"}`, recAt, models.LifetimePerTest)
		mm := setupInTest(t, []*models.Mock{mOwn}, nil)

		// Call 1: exact A uses own recording.
		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"read","id":"%s"}`, uuidA))}, mm)
		if err1 != nil || !ok1 || len(resp1) == 0 || resp1[0].Message[0].Data != `{"own":"A"}` {
			t.Fatalf("call 1 exact own read must serve: ok=%v resp=%+v err=%v", ok1, resp1, err1)
		}
		// Call 2: changed UUID B against own ALREADY-USED recording MUST refuse.
		if ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"read","id":"%s"}`, uuidB))}, mm); err2 == nil && ok2 {
			t.Fatalf("call 2 changed UUID against own used read must refuse, got resp=%+v", resp2)
		}
		// Call 3: equal repeat A MUST still serve.
		ok3, resp3, err3 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"read","id":"%s"}`, uuidA))}, mm)
		if err3 != nil || !ok3 || len(resp3) == 0 || resp3[0].Message[0].Data != `{"own":"A"}` {
			t.Fatalf("call 3 equal repeat of own used read must serve: ok=%v resp=%+v err=%v", ok3, resp3, err3)
		}
	})

	t.Run("equal_read_gets_own_recording_even_after_other_call_consumed_it", func(t *testing.T) {
		mOwn := mkStr("own-rec-a", fmt.Sprintf(`{"op":"read","id":"%s"}`, uuidA), `{"own":"A"}`, recAt, models.LifetimePerTest)
		mm := setupInTest(t, []*models.Mock{mOwn}, nil)

		// Call 1: changed UUID B consumes own unused recording mOwn.
		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"read","id":"%s"}`, uuidB))}, mm)
		if err1 != nil || !ok1 || len(resp1) == 0 || resp1[0].Message[0].Data != `{"own":"A"}` {
			t.Fatalf("call 1 on own unused recording must serve: ok=%v resp=%+v err=%v", ok1, resp1, err1)
		}
		// Call 2: exact recorded A MUST still get its own recording mOwn.
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"read","id":"%s"}`, uuidA))}, mm)
		if err2 != nil || !ok2 || len(resp2) == 0 || resp2[0].Message[0].Data != `{"own":"A"}` {
			t.Fatalf("call 2 equal read A must still get own recording after B consumed it: ok=%v resp=%+v err=%v", ok2, resp2, err2)
		}
	})

	t.Run("equal_text_read_gets_own_recording_even_after_other_call_consumed_it", func(t *testing.T) {
		mOwn := mkStr("own-text-a", "GET account:"+uuidA+"\r\n", "VAL_A\r\n", recAt, models.LifetimePerTest)
		mm := setupInTest(t, []*models.Mock{mOwn}, nil)

		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET account:" + uuidB + "\r\n")}, mm)
		if err1 != nil || !ok1 || len(resp1) == 0 || resp1[0].Message[0].Data != "VAL_A\r\n" {
			t.Fatalf("call 1 on own unused text recording must serve: ok=%v resp=%+v err=%v", ok1, resp1, err1)
		}
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET account:" + uuidA + "\r\n")}, mm)
		if err2 != nil || !ok2 || len(resp2) == 0 || resp2[0].Message[0].Data != "VAL_A\r\n" {
			t.Fatalf("call 2 exact text read A must still get own recording after B consumed it: ok=%v resp=%+v err=%v", ok2, resp2, err2)
		}
	})
}
