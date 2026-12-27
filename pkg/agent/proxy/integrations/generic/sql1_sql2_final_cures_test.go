package generic_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestGeneric_TDS_InTestSelect_ClonedSession_NewUUID verifies that an in-test
// SQL Server SELECT whose path-valued or JSON-valued parameter carries a new,
// never-seen UUID (not belonging to any other recording) is served instead of
// refused when dynamicval clones the matching session, while a UUID known from
// another recording in the set stays refused.
func TestGeneric_TDS_InTestSelect_ClonedSession_NewUUID(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	recUUID := "11111111-1111-4111-8111-111111111111"
	freshPathUUID := "22222222-2222-4222-8222-222222222222"
	freshJSONUUID := "33333333-3333-4333-8333-333333333333"
	otherRecUUID := "44444444-4444-4444-8444-444444444444"

	pathSQL := "SELECT [Id], [Path] FROM [dbo].[Files] WHERE [Path] = @p1 AND [Tenant] = @p2"
	jsonSQL := "SELECT [Id], [Meta] FROM [dbo].[Files] WHERE [Meta] = @p1 AND [Tenant] = @p2"
	otherSQL := "SELECT [Id], [Name] FROM [dbo].[Audit] WHERE [RefId] = @p1 AND [Tenant] = @p2"

	mkRowResp := func(tag string) []byte {
		return append([]byte{0x04, 0x01, 0x00, 0x18, 0x00, 0x33, 0x01, 0x00, 0x81, 0x01, 0x00, 0xD1}, []byte(tag)...)
	}

	setupTest := func(t *testing.T, primary *models.Mock, extra ...*models.Mock) *proxy.MockManager {
		t.Helper()
		own := append([]*models.Mock{primary}, extra...)
		for _, m := range own {
			m.TestModeInfo.IsFiltered = true
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Hour), true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: base.Add(1 * time.Second), End: base.Add(10 * time.Second)},
		})
		mm.SetMocksWithWindow(own, nil, models.BaseTime, base.Add(2*time.Hour))
		mm.ServeExactTest("test-1", own)
		return mm
	}

	t.Run("path_param_new_uuid_served", func(t *testing.T) {
		rec := mkFinalReviewBinMock(
			"tds-sel-path-1",
			mkTDSExecSQLTwoNVarParams(pathSQL, "/uploads/"+recUUID+"/invoice.png", "acme"),
			mkRowResp("path-row-1"),
			base.Add(2*time.Second),
			models.LifetimePerTest,
		)
		mm := setupTest(t, rec)

		live := mkTDSExecSQLTwoNVarParams(pathSQL, "/uploads/"+freshPathUUID+"/invoice.png", "acme")
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
		if err != nil || !ok {
			t.Fatalf("in-test TDS SELECT with new UUID in path param MUST serve: ok=%v err=%v", ok, err)
		}
		if got := decodeGenericRespData(t, resp); !strings.Contains(got, "path-row-1") {
			t.Fatalf("unexpected response: got=%q want substring path-row-1", got)
		}
	})

	t.Run("path_param_other_recording_uuid_refused", func(t *testing.T) {
		rec := mkFinalReviewBinMock(
			"tds-sel-path-1",
			mkTDSExecSQLTwoNVarParams(pathSQL, "/uploads/"+recUUID+"/invoice.png", "acme"),
			mkRowResp("path-row-1"),
			base.Add(2*time.Second),
			models.LifetimePerTest,
		)
		other := mkFinalReviewBinMock(
			"tds-other-rec",
			mkTDSExecSQLTwoNVarParams(otherSQL, otherRecUUID, "acme"),
			mkRowResp("other-row"),
			base.Add(3*time.Second),
			models.LifetimePerTest,
		)
		mm := setupTest(t, rec, other)

		live := mkTDSExecSQLTwoNVarParams(pathSQL, "/uploads/"+otherRecUUID+"/invoice.png", "acme")
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ok {
			t.Fatalf("in-test TDS SELECT with path UUID owned by another recording MUST stay refused, got resp=%q", decodeGenericRespData(t, resp))
		}
	})

	t.Run("json_param_new_uuid_served", func(t *testing.T) {
		mkEmbeddedJSON := func(id string) string {
			return fmt.Sprintf(`{"payload":"{\"file_id\":\"%s\",\"kind\":\"invoice\"}","tenant":"acme"}`, id)
		}
		rec := mkFinalReviewBinMock(
			"tds-sel-json-1",
			mkTDSExecSQLTwoNVarParams(jsonSQL, mkEmbeddedJSON(recUUID), "acme"),
			mkRowResp("json-row-1"),
			base.Add(2*time.Second),
			models.LifetimePerTest,
		)
		mm := setupTest(t, rec)

		live := mkTDSExecSQLTwoNVarParams(jsonSQL, mkEmbeddedJSON(freshJSONUUID), "acme")
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
		if err != nil || !ok {
			t.Fatalf("in-test TDS SELECT with new UUID in embedded JSON param MUST serve: ok=%v err=%v", ok, err)
		}
		if got := decodeGenericRespData(t, resp); !strings.Contains(got, "json-row-1") {
			t.Fatalf("unexpected response: got=%q want substring json-row-1", got)
		}
	})

	t.Run("json_param_other_recording_uuid_refused", func(t *testing.T) {
		mkEmbeddedJSON := func(id string) string {
			return fmt.Sprintf(`{"payload":"{\"file_id\":\"%s\",\"kind\":\"invoice\"}","tenant":"acme"}`, id)
		}
		rec := mkFinalReviewBinMock(
			"tds-sel-json-1",
			mkTDSExecSQLTwoNVarParams(jsonSQL, mkEmbeddedJSON(recUUID), "acme"),
			mkRowResp("json-row-1"),
			base.Add(2*time.Second),
			models.LifetimePerTest,
		)
		other := mkFinalReviewBinMock(
			"tds-other-rec",
			mkTDSExecSQLTwoNVarParams(otherSQL, otherRecUUID, "acme"),
			mkRowResp("other-row"),
			base.Add(3*time.Second),
			models.LifetimePerTest,
		)
		mm := setupTest(t, rec, other)

		live := mkTDSExecSQLTwoNVarParams(jsonSQL, mkEmbeddedJSON(otherRecUUID), "acme")
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ok {
			t.Fatalf("in-test TDS SELECT with embedded JSON UUID owned by another recording MUST stay refused, got resp=%q", decodeGenericRespData(t, resp))
		}
	})
}

// TestGeneric_OutsideChangedWrite_LimitKeepsFoundFitsWithNotice verifies that
// when matchOutsideChangedWrite hits the scan work limit or a per-candidate
// abort after collecting fitting recordings, it does not discard those fits:
// it serves and consumes from the fits found so far, emits one Info notice per
// set epoch, returns nil only when no fits were collected, and never turns an
// incomplete scan into a refusal.
func TestGeneric_OutsideChangedWrite_LimitKeepsFoundFitsWithNotice(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	sqlWrite := "INSERT INTO [dbo].[Events] ([Worker], [Payload]) OUTPUT INSERTED.n VALUES (@p1, @p2)"
	mkRowResp := func(tag string) []byte {
		return append([]byte{0x04, 0x01, 0x00, 0x18, 0x00, 0x33, 0x01, 0x00, 0x81, 0x01, 0x00, 0xD1}, []byte(tag)...)
	}
	mkJSONPayload := func(traceID, tag string) string {
		return fmt.Sprintf(`{"trace":"%s","tag":"%s","k1":"v1","k2":"v2","k3":"v3","k4":"v4","k5":"v5"}`, traceID, tag)
	}

	t.Run("work_limit_serves_already_found_fit_and_consumes_with_one_notice", func(t *testing.T) {
		restore := generic.SetGenericDynamicTotalNodesLimitForTest(2)
		defer restore()

		core, logs := observer.New(zapcore.DebugLevel)
		logger := zap.New(core)

		fit1 := mkFinalReviewBinMock(
			"p1-alpha-1",
			mkTDSExecSQLTwoNVarParams(sqlWrite, "alpha", mkJSONPayload("11111111-1111-4111-8111-000000000001", "same")),
			mkRowResp("alpha-row-1"),
			base.Add(15*time.Second),
			models.LifetimeSession,
		)
		fit2 := mkFinalReviewBinMock(
			"p1-alpha-2",
			mkTDSExecSQLTwoNVarParams(sqlWrite, "alpha", mkJSONPayload("11111111-1111-4111-8111-000000000002", "same")),
			mkRowResp("alpha-row-2"),
			base.Add(16*time.Second),
			models.LifetimeSession,
		)
		other1 := mkFinalReviewBinMock(
			"p1-beta-1",
			mkTDSExecSQLTwoNVarParams(sqlWrite, "beta", mkJSONPayload("11111111-1111-4111-8111-000000000010", "diff1")),
			mkRowResp("beta-row-1"),
			base.Add(17*time.Second),
			models.LifetimeSession,
		)
		other2 := mkFinalReviewBinMock(
			"p1-beta-2",
			mkTDSExecSQLTwoNVarParams(sqlWrite, "beta", mkJSONPayload("11111111-1111-4111-8111-000000000011", "diff2")),
			mkRowResp("beta-row-2"),
			base.Add(18*time.Second),
			models.LifetimeSession,
		)
		t1Own := mkFinalReviewBinMock("t1-own", []byte("SELECT 1\n"), []byte("1"), base.Add(6*time.Second), models.LifetimePerTest)
		t1Own.TestModeInfo.IsFiltered = true

		pool := []*models.Mock{fit1, fit2, other1, other2}
		names := []string{fit1.Name, fit2.Name, other1.Name, other2.Name}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Hour), true })
		seedGenericPauseSchedule(mm, base, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, base.Add(2*time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", names)

		// First call: fit1 is collected before work exceeds 20, then limit trips
		// on later siblings. Must serve and CONSUME fit1 (not drop to Rule A)
		// and emit ONE Info notice.
		live1 := mkTDSExecSQLTwoNVarParams(sqlWrite, "alpha", mkJSONPayload("aaaaaaaa-aaaa-4aaa-8aaa-000000000001", "same"))
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live1}, mm)
		if err != nil || !ok {
			t.Fatalf("call 1 MUST serve from partial fits: ok=%v err=%v", ok, err)
		}
		if got := decodeGenericRespData(t, resp); !strings.Contains(got, "alpha-row-1") {
			t.Fatalf("call 1 got %q, want alpha-row-1", got)
		}
		if !integrations.IsRecordingUsed(mm, fit1) {
			t.Fatalf("fit1 MUST be marked used when served from partial fits (not dropped to non-consuming Rule A)")
		}

		// Second call: fit1 is used and limit=2 stops right after fit1 (leaving
		// fit2 unscanned); must NOT refuse (falls back safely without losing
		// partial-fit rule) and keeps total Info limit notices at 1 for the epoch.
		live2 := mkTDSExecSQLTwoNVarParams(sqlWrite, "alpha", mkJSONPayload("bbbbbbbb-bbbb-4bbb-8bbb-000000000002", "same"))
		ok2, _, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live2}, mm)
		if err2 != nil || !ok2 {
			t.Fatalf("call 2 MUST serve without refusing: ok=%v err=%v", ok2, err2)
		}

		// Raise limit slightly so fit2 is collected before hitting limit on
		// other1, proving a second partial-fit serve in the same epoch still
		// logs at Debug (total Info limit notices stays 1).
		restore2 := generic.SetGenericDynamicTotalNodesLimitForTest(16)
		defer restore2()
		live3 := mkTDSExecSQLTwoNVarParams(sqlWrite, "alpha", mkJSONPayload("cccccccc-cccc-4ccc-8ccc-000000000003", "same"))
		ok3, resp3, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live3}, mm)
		if err3 != nil || !ok3 {
			t.Fatalf("call 3 MUST serve fit2 from partial fits: ok=%v err=%v", ok3, err3)
		}
		if got := decodeGenericRespData(t, resp3); !strings.Contains(got, "alpha-row-2") {
			t.Fatalf("call 3 got %q, want alpha-row-2", got)
		}
		if !integrations.IsRecordingUsed(mm, fit2) {
			t.Fatalf("fit2 MUST be consumed on partial-fit serve")
		}

		limitNotices := 0
		for _, entry := range logs.FilterLevelExact(zapcore.InfoLevel).All() {
			if strings.Contains(entry.Message, "scan reached limit") {
				limitNotices++
			}
		}
		if limitNotices != 1 {
			t.Fatalf("want exactly 1 Info notice for partial-fit scan limit in one epoch, got %d", limitNotices)
		}
	})

	t.Run("work_limit_zero_fits_falls_through_without_refusing", func(t *testing.T) {
		restore := generic.SetGenericDynamicTotalNodesLimitForTest(2)
		defer restore()

		core, logs := observer.New(zapcore.DebugLevel)
		logger := zap.New(core)

		// First candidate does not fit (different worker) and pushes work past
		// limit=2 BEFORE fitLater is reached. With 0 fits collected so far,
		// matchOutsideChangedWrite must return nil (never refuse) so the
		// released second look still answers fitLater.
		other1 := mkFinalReviewBinMock(
			"p1-other-first",
			mkTDSExecSQLTwoNVarParams(sqlWrite, "beta", mkJSONPayload("11111111-1111-4111-8111-000000000099", "diff")),
			mkRowResp("beta-row"),
			base.Add(15*time.Second),
			models.LifetimeSession,
		)
		fitLater := mkFinalReviewBinMock(
			"p1-alpha-later",
			mkTDSExecSQLTwoNVarParams(sqlWrite, "alpha", mkJSONPayload("11111111-1111-4111-8111-000000000001", "same")),
			mkRowResp("alpha-later-row"),
			base.Add(16*time.Second),
			models.LifetimeSession,
		)
		t1Own := mkFinalReviewBinMock("t1-own", []byte("SELECT 1\n"), []byte("1"), base.Add(6*time.Second), models.LifetimePerTest)
		t1Own.TestModeInfo.IsFiltered = true

		pool := []*models.Mock{other1, fitLater}
		names := []string{other1.Name, fitLater.Name}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Hour), true })
		seedGenericPauseSchedule(mm, base, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, base.Add(2*time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", names)

		live := mkTDSExecSQLTwoNVarParams(sqlWrite, "alpha", mkJSONPayload("eeeeeeee-eeee-4eee-8eee-000000000005", "same"))
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
		if err != nil || !ok {
			t.Fatalf("zero-fit limit hit MUST fall through cleanly without refusing: ok=%v err=%v", ok, err)
		}
		if got := decodeGenericRespData(t, resp); !strings.Contains(got, "alpha-later-row") {
			t.Fatalf("got %q, want alpha-later-row", got)
		}
		for _, entry := range logs.FilterLevelExact(zapcore.InfoLevel).All() {
			if strings.Contains(entry.Message, "scan reached limit") {
				t.Fatalf("zero-fit limit fallthrough must not emit partial-fit serve notice")
			}
		}
	})

	t.Run("incomplete_scan_past_used_fit_never_refuses", func(t *testing.T) {
		restore := generic.SetGenericDynamicTotalNodesLimitForTest(1)
		defer restore()

		logger := zap.NewNop()
		// Pause 0 has an already-used fit; Pause 1 has an unused fit sitting past
		// the tiny node limit. Incomplete scan must NOT refuse.
		p0Fit := mkFinalReviewBinMock(
			"p0-alpha-used",
			mkTDSExecSQLTwoNVarParams(sqlWrite, "alpha", mkJSONPayload("11111111-1111-4111-8111-000000000001", "same")),
			mkRowResp("alpha-p0"),
			base.Add(1*time.Second),
			models.LifetimeSession,
		)
		p1Fit := mkFinalReviewBinMock(
			"p1-alpha-unused",
			mkTDSExecSQLTwoNVarParams(sqlWrite, "alpha", mkJSONPayload("11111111-1111-4111-8111-000000000002", "same")),
			mkRowResp("alpha-p1"),
			base.Add(15*time.Second),
			models.LifetimeSession,
		)
		t1Own := mkFinalReviewBinMock("t1-own", []byte("SELECT 1\n"), []byte("1"), base.Add(6*time.Second), models.LifetimePerTest)
		t1Own.TestModeInfo.IsFiltered = true

		pool := []*models.Mock{p0Fit, p1Fit}
		names := []string{p0Fit.Name, p1Fit.Name}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Hour), true })
		seedGenericPauseSchedule(mm, base, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, base.Add(2*time.Hour))
		// Consume p0Fit in Pause 0 so only p1Fit (beyond the limit=1 cutoff) is unused.
		mm.ServeExactPool(models.PoolKeyNone, names)
		if ok0, _, err0 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{
			mkTDSExecSQLTwoNVarParams(sqlWrite, "alpha", mkJSONPayload("11111111-1111-4111-8111-000000000001", "same")),
		}, mm); err0 != nil || !ok0 {
			t.Fatalf("setup consume p0Fit failed: ok=%v err=%v", ok0, err0)
		}
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", names)

		live := mkTDSExecSQLTwoNVarParams(sqlWrite, "alpha", mkJSONPayload("dddddddd-dddd-4ddd-8ddd-000000000004", "same"))
		ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
		if err != nil || !ok {
			t.Fatalf("incomplete scan hitting limit before Pause 1 unused fit MUST NOT refuse: ok=%v err=%v", ok, err)
		}
	})
}
