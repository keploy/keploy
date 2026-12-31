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
// when matchOutsideChangedWrite hits the scan work limit before finishing, the
// unfinished search is treated as not loaded: it answers nothing, consumes
// nothing, and never falls through to Rule A. Once the limit permits a
// complete scan, the fitting recording is served and consumed normally.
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

	t.Run("work_limit_aborted_scan_answers_nothing_until_complete", func(t *testing.T) {
		restore := generic.SetGenericDynamicTotalNodesLimitForTest(2)
		defer restore()

		core, _ := observer.New(zapcore.DebugLevel)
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

		// With limit=2, scan aborts before finishing: MUST answer nothing and
		// consume nothing (never serve partial fits or fall through to Rule A).
		live1 := mkTDSExecSQLTwoNVarParams(sqlWrite, "alpha", mkJSONPayload("aaaaaaaa-aaaa-4aaa-8aaa-000000000001", "same"))
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live1}, mm)
		if err != nil {
			t.Fatalf("call 1 unexpected err: %v", err)
		}
		if ok || len(resp) > 0 {
			t.Fatalf("call 1 unfinished search MUST answer nothing, got ok=%v resp=%q", ok, decodeGenericRespData(t, resp))
		}
		if integrations.IsRecordingUsed(mm, fit1) {
			t.Fatalf("fit1 MUST NOT be marked used by an unfinished search")
		}

		// Raising the limit so the scan completes serves and consumes fit1.
		restore2 := generic.SetGenericDynamicTotalNodesLimitForTest(4096)
		defer restore2()
		live2 := mkTDSExecSQLTwoNVarParams(sqlWrite, "alpha", mkJSONPayload("bbbbbbbb-bbbb-4bbb-8bbb-000000000002", "same"))
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live2}, mm)
		if err2 != nil || !ok2 {
			t.Fatalf("call 2 complete search MUST serve fit1: ok=%v err=%v", ok2, err2)
		}
		if got := decodeGenericRespData(t, resp2); !strings.Contains(got, "alpha-row-1") {
			t.Fatalf("call 2 got %q, want alpha-row-1", got)
		}
		if !integrations.IsRecordingUsed(mm, fit1) {
			t.Fatalf("fit1 MUST be consumed on complete-search serve")
		}
	})

	t.Run("work_limit_zero_fits_fails_closed_no_rule_a_fallthrough", func(t *testing.T) {
		restore := generic.SetGenericDynamicTotalNodesLimitForTest(1)
		defer restore()

		core, _ := observer.New(zapcore.DebugLevel)
		logger := zap.New(core)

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
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok || len(resp) > 0 {
			t.Fatalf("zero-fit limit hit MUST fail closed and never fall through to Rule A: ok=%v resp=%q", ok, decodeGenericRespData(t, resp))
		}
	})

	t.Run("incomplete_scan_past_used_fit_fails_closed", func(t *testing.T) {
		restore := generic.SetGenericDynamicTotalNodesLimitForTest(1)
		defer restore()

		logger := zap.NewNop()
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
		mm.ServeExactPool(models.PoolKeyNone, names)
		if ok0, _, err0 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{
			mkTDSExecSQLTwoNVarParams(sqlWrite, "alpha", mkJSONPayload("11111111-1111-4111-8111-000000000001", "same")),
		}, mm); err0 != nil || !ok0 {
			t.Fatalf("setup consume p0Fit failed: ok=%v err=%v", ok0, err0)
		}
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", names)

		live := mkTDSExecSQLTwoNVarParams(sqlWrite, "alpha", mkJSONPayload("dddddddd-dddd-4ddd-8ddd-000000000004", "same"))
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok || len(resp) > 0 {
			t.Fatalf("incomplete scan hitting limit before Pause 1 unused fit MUST fail closed, got ok=%v resp=%q", ok, decodeGenericRespData(t, resp))
		}
	})
}
