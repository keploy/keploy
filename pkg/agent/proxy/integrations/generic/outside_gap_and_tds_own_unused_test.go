package generic_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func mkFinalReviewBinMock(name string, req, resp []byte, at time.Time, lifetime models.Lifetime) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    name,
		Spec: models.MockSpec{
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
			Metadata:         map[string]string{"type": "config", "connID": "fr-conn"},
			GenericRequests: []models.Payload{{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}},
			}},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)}},
			}},
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: lifetime == models.LifetimePerTest,
			Lifetime:   lifetime,
		},
	}
}

func mkTDSSelectLongGUID(guid [16]byte) []byte {
	body := mkCand2RPCProcHeader(10) // sp_executesql
	body = append(body, mkCand2RPCNVarCharParam("SELECT id, customer_name, account_tier, billing_region, status_flag FROM dbo.customer_accounts WHERE tenant_scope = N'prod-us-east' AND id = @p1")...)
	body = append(body, mkCand2RPCNVarCharParam("@p1 uniqueidentifier")...)
	body = append(body, mkTDSGUIDParam("@p1", guid)...)
	return mkCand2TDSMultiPacket(0x03, body, 4096)
}

func mkTDSSelectLongTextUUID(u string) []byte {
	sql := "SELECT id, customer_name, account_tier, billing_region, status_flag FROM dbo.customer_accounts WHERE tenant_scope = N'prod-us-east' AND id = '" + u + "'"
	return mkCand2TDSMultiPacket(0x01, mkCand2UTF16LE(sql), 4096)
}

func mkTDSTVPInsert(guid [16]byte) []byte {
	// sp_executesql with a TVP parameter (typeID 0xF3) so full RPC parsing cannot
	// bind the GUID parameter, matching TVP/XML/ntext/bulk unparseable inserts.
	body := mkCand2RPCProcHeader(10)
	body = append(body, mkCand2RPCNVarCharParam("INSERT INTO dbo.customer_accounts (id, tenant_scope, account_tier, billing_region, status_flag, payload_tvp) SELECT id, N'prod-us-east', N'enterprise', N'us-east-1', N'ACTIVE', payload FROM @tvp")...)
	body = append(body, mkCand2RPCNVarCharParam("@tvp dbo.CustomerBatchType READONLY")...)
	// Parameter 2: TVP token 0xF3 followed by schema/type + GUID payload bytes.
	name := mkCand2UTF16LE("@tvp")
	body = append(body, byte(len(name)/2))
	body = append(body, name...)
	body = append(body, 0x00) // status flags
	body = append(body, 0xF3) // TVP type ID (unparsed by parameter binder)
	body = append(body, 0x00, 0x00, 0x00)
	body = append(body, guid[:]...)
	return mkCand2TDSMultiPacket(0x03, body, 4096)
}

func mkTDSGapDateTime2Param(paramName string, t time.Time) []byte {
	t = t.UTC()
	var b []byte
	nameU16 := mkCand2UTF16LE(paramName)
	b = append(b, byte(len(nameU16)/2))
	b = append(b, nameU16...)
	b = append(b, 0x00) // StatusFlags
	b = append(b, 0x2a) // DATETIME2TYPE
	b = append(b, 7)    // scale = 7 (100ns ticks)
	b = append(b, 8)    // actLen = 5 bytes time + 3 bytes days
	midnight := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	ticks := uint64(t.Sub(midnight).Nanoseconds() / 100)
	b = append(b,
		byte(ticks),
		byte(ticks>>8),
		byte(ticks>>16),
		byte(ticks>>24),
		byte(ticks>>32),
	)
	// Days from 0001-01-01 to 1970-01-01 is 719162 (avoids time.Duration 292y overflow).
	days := uint32(719162 + midnight.Unix()/86400)
	b = append(b, byte(days), byte(days>>8), byte(days>>16))
	return b
}

func mkTDSDateTime2GapSelect(col string, t time.Time) []byte {
	body := mkCand2RPCProcHeader(10) // sp_executesql
	sql := "SELECT id, job_name, payload_digest, status_flag FROM dbo.scheduled_jobs WHERE tenant_scope = N'prod-us-east' AND " + col + " >= @p0"
	body = append(body, mkCand2RPCNVarCharParam(sql)...)
	body = append(body, mkCand2RPCNVarCharParam("@p0 datetime2")...)
	body = append(body, mkTDSGapDateTime2Param("@p0", t)...)
	return mkCand2TDSMultiPacket(0x03, body, 4096)
}

func mkTDSCompactDateLiteralGapSelect(dateLiteral string) []byte {
	sql := "SELECT id, order_code, payload_digest, status_flag FROM dbo.daily_orders WHERE tenant_scope = N'prod-us-east' AND OrderDate >= '" + dateLiteral + "' ORDER BY id ASC"
	return mkCand2TDSMultiPacket(0x01, mkCand2UTF16LE(sql), 4096)
}

func mkTDSIntegerDateKeyGapSelect(dateKey int32) []byte {
	body := mkCand2RPCProcHeader(10) // sp_executesql
	sql := "SELECT id, metric_name, payload_digest, status_flag FROM dbo.fact_daily_metrics WHERE tenant_scope = N'prod-us-east' AND DateKey >= @p0 ORDER BY id ASC"
	body = append(body, mkCand2RPCNVarCharParam(sql)...)
	body = append(body, mkCand2RPCNVarCharParam("@p0 int")...)
	name := mkCand2UTF16LE("@p0")
	body = append(body, byte(len(name)/2))
	body = append(body, name...)
	body = append(body, 0x00) // status flags
	body = append(body, 0x26) // INTNTYPE
	body = append(body, 0x04) // max len 4
	body = append(body, 0x04) // actual len 4
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], uint32(dateKey))
	body = append(body, buf[:]...)
	return mkCand2TDSMultiPacket(0x03, body, 4096)
}

func mkTDSQuartzTicksPoll(ticks int64) []byte {
	body := mkCand2RPCProcHeader(10)
	body = append(body, mkCand2RPCNVarCharParam("SELECT TOP (10) TRIGGER_NAME, TRIGGER_GROUP, NEXT_FIRE_TIME, PRIORITY FROM dbo.QRTZ_TRIGGERS WHERE SCHED_NAME = N'DefaultQuartzScheduler' AND TRIGGER_STATE = N'WAITING' AND NEXT_FIRE_TIME <= @p1 ORDER BY NEXT_FIRE_TIME ASC")...)
	body = append(body, mkCand2RPCNVarCharParam("@p1 bigint")...)
	name := mkCand2UTF16LE("@p1")
	body = append(body, byte(len(name)/2))
	body = append(body, name...)
	body = append(body, 0x00) // status flags
	body = append(body, 0x26) // INTNTYPE
	body = append(body, 0x08) // max len 8
	body = append(body, 0x08) // actual len 8
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(ticks))
	body = append(body, buf[:]...)
	return mkCand2TDSMultiPacket(0x03, body, 4096)
}

// TestGeneric_OutsideGapAfterTest1_AnswersUnclearAndAppMadeReadsBesideReleased
// verifies that background reads in the gap AFTER test 1 (requests >130 bytes)
// where dynamicval returns VerdictUnclear or VerdictAppMinted are answered in
// both switch modes just like released v3.13.23, while still refusing genuine
// TDS foreign-UUID lookups in the gap.
func TestGeneric_OutsideGapAfterTest1_AnswersUnclearAndAppMadeReadsBesideReleased(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recAt.Add(45 * time.Second) // >10s later, same day

	runReleasedAndExact := func(t *testing.T, name string, recReq, liveReq, resp []byte) {
		t.Helper()
		if len(recReq) <= 130 || len(liveReq) <= 130 {
			t.Fatalf("%s: request must be >130 bytes for released similarity parity (got rec=%d live=%d)", name, len(recReq), len(liveReq))
		}
		wantB64 := base64.StdEncoding.EncodeToString(resp)

		// 1. Released v3.13.23 baseline (exact matching off, unfiltered pool).
		mmRel := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmRel.Close()
		mRel := mkFinalReviewBinMock("rel-"+name, recReq, resp, recAt, models.LifetimeSession)
		mmRel.SetMocksWithWindow(nil, []*models.Mock{mRel}, recAt.Add(-time.Minute), recAt.Add(time.Hour))
		okRel, gotRel, errRel := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveReq}, mmRel)
		if errRel != nil || !okRel || len(gotRel) == 0 || gotRel[0].Message[0].Data != wantB64 {
			t.Fatalf("%s: released v3.13.23 baseline did not answer (ok=%v err=%v)", name, okRel, errRel)
		}

		// 2. Exact serving in the gap AFTER test 1 has opened and closed.
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mOwn := mkFinalReviewBinMock("test1-own", []byte("TEST1-OWN-REQ-PAYLOAD"), []byte("TEST1-OWN-RESP"), recAt.Add(time.Second), models.LifetimePerTest)
		mGap := mkFinalReviewBinMock("gap-"+name, recReq, resp, recAt.Add(5*time.Second), models.LifetimeSession)
		mm.SetMocksWithWindow([]*models.Mock{mOwn}, []*models.Mock{mGap}, recAt.Add(-time.Minute), recAt.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{mGap.Name})
		mm.ServeExactTest("test-1", []*models.Mock{mOwn})
		mm.ServeExactPool("after-test-1", []string{mGap.Name})

		ok, got, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveReq}, mm)
		if err != nil || !ok || len(got) == 0 || got[0].Message[0].Data != wantB64 {
			t.Fatalf("%s: gap read after test 1 MUST be answered like released v3.13.23, got ok=%v err=%v", name, ok, err)
		}
	}

	t.Run("json_embedded_timestamp_in_longer_sql_text_same_day", func(t *testing.T) {
		// Same day, timestamp embedded inside a longer SQL string value (verdict Unclear).
		rec := []byte(`{"op":"query","table":"scheduled_jobs","service":"scheduler-poller","shard":"us-east-1","sql":"SELECT job_id, queue_name, payload_digest, attempt_count FROM scheduled_jobs WHERE state = 'queued' AND run_at <= '2026-12-27T10:00:05Z' ORDER BY run_at ASC LIMIT 25"}`)
		live := []byte(`{"op":"query","table":"scheduled_jobs","service":"scheduler-poller","shard":"us-east-1","sql":"SELECT job_id, queue_name, payload_digest, attempt_count FROM scheduled_jobs WHERE state = 'queued' AND run_at <= '2026-12-27T10:02:15Z' ORDER BY run_at ASC LIMIT 25"}`)
		runReleasedAndExact(t, "json-embedded-ts", rec, live, []byte(`{"rows":[]}`))
	})

	t.Run("clickhouse_poll_minute_rounded_time_more_than_10s_later", func(t *testing.T) {
		// Minute-rounded ClickHouse poll where live second is >10s away from recorded+offset (verdict Unclear).
		rec := mkClickHouseQuery("q-ch-poll-1", "default", "[::ffff:127.0.0.1]:50000", "app", "worker-1", "ClickHouse",
			"SELECT metric_name, service_env, bucket_ts, sum(sample_count) FROM telemetry.minute_rollups WHERE cluster_name = 'prod-core' AND bucket_ts >= '2026-12-27 10:00:00' GROUP BY metric_name, service_env, bucket_ts")
		live := mkClickHouseQuery("q-ch-poll-2", "default", "[::ffff:127.0.0.1]:50000", "app", "worker-1", "ClickHouse",
			"SELECT metric_name, service_env, bucket_ts, sum(sample_count) FROM telemetry.minute_rollups WHERE cluster_name = 'prod-core' AND bucket_ts >= '2026-12-27 10:03:00' GROUP BY metric_name, service_env, bucket_ts")
		runReleasedAndExact(t, "clickhouse-minute-poll", rec, live, []byte("CH-OK-EMPTY"))
	})

	t.Run("generic_line_over_130b_with_table_and_new_req_id", func(t *testing.T) {
		rec := []byte(`{"action":"read","table":"inventory_ledger_snapshots","region":"ap-south-1","consistency":"quorum","req_id":"11111111-2222-4333-8444-555555555501","limit":50}`)
		live := []byte(`{"action":"read","table":"inventory_ledger_snapshots","region":"ap-south-1","consistency":"quorum","req_id":"99999999-8888-4777-8666-555555555502","limit":50}`)
		runReleasedAndExact(t, "line-new-req-id", rec, live, []byte(`{"items":[]}`))
	})

	t.Run("quartz_dotnet_18_digit_ticks_poll_in_gap_after_test_1", func(t *testing.T) {
		rec := mkTDSQuartzTicksPoll(639024264000000000)
		live := mkTDSQuartzTicksPoll(639024264450000000)
		runReleasedAndExact(t, "quartz-ticks", rec, live, []byte("QRTZ-EMPTY"))
	})

	t.Run("tds_gap_select_date_add_days_minus_7_another_day", func(t *testing.T) {
		// ASP.NET Core / EF Core BackgroundService polling WHERE CreatedAt >= @p0
		// with DateTime.UtcNow.Date.AddDays(-7), replayed on another day (verdict Unclear).
		recParam := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
		liveParam := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
		rec := mkTDSDateTime2GapSelect("CreatedAt", recParam)
		live := mkTDSDateTime2GapSelect("CreatedAt", liveParam)
		prevLiveNow := liveNow
		liveNow = recAt.Add(28*time.Hour + 30*time.Minute)
		defer func() { liveNow = prevLiveNow }()
		runReleasedAndExact(t, "tds-date-add-days-minus-7", rec, live, []byte("JOBS-EMPTY"))
	})

	t.Run("tds_gap_select_minute_rounded_time_40s_later", func(t *testing.T) {
		// EF Core BackgroundService polling WHERE NextRunAt <= @p0 with time cut
		// to the minute: recorded at second 5 (10:00:05 -> 10:00:00), replayed at
		// second 45 (10:02:45 -> 10:02:00, >10s behind live clock, verdict Unclear).
		recParam := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		liveParam := time.Date(2026, 12, 27, 10, 2, 0, 0, time.UTC)
		rec := mkTDSDateTime2GapSelect("NextRunAt", recParam)
		live := mkTDSDateTime2GapSelect("NextRunAt", liveParam)
		prevLiveNow := liveNow
		liveNow = time.Date(2026, 12, 27, 10, 2, 45, 0, time.UTC)
		defer func() { liveNow = prevLiveNow }()
		runReleasedAndExact(t, "tds-minute-rounded-time", rec, live, []byte("JOBS-EMPTY"))
	})

	t.Run("tds_gap_select_compact_date_literal_yyyymmdd_another_day", func(t *testing.T) {
		// ADO.NET / Dapper worker polling WHERE OrderDate >= '20261220'
		// (ToString("yyyyMMdd"), 7 days before record) replayed on another day.
		rec := mkTDSCompactDateLiteralGapSelect("20261220")
		live := mkTDSCompactDateLiteralGapSelect("20261221")
		prevLiveNow := liveNow
		liveNow = recAt.Add(28*time.Hour + 30*time.Minute)
		defer func() { liveNow = prevLiveNow }()
		runReleasedAndExact(t, "tds-compact-date-literal", rec, live, []byte("ORDERS-EMPTY"))
	})

	t.Run("tds_gap_select_integer_datekey_yyyymmdd_another_day", func(t *testing.T) {
		// Reporting worker polling WHERE DateKey >= @p0 with integer 20261220
		// replayed on another day as 20261221 (verdict Unclear).
		rec := mkTDSIntegerDateKeyGapSelect(20261220)
		live := mkTDSIntegerDateKeyGapSelect(20261221)
		prevLiveNow := liveNow
		liveNow = recAt.Add(28*time.Hour + 30*time.Minute)
		defer func() { liveNow = prevLiveNow }()
		runReleasedAndExact(t, "tds-int-datekey", rec, live, []byte("METRICS-EMPTY"))
	})

	t.Run("tds_gap_select_text_minute_without_seconds_40s_later", func(t *testing.T) {
		// SQL text literal cut to the minute without seconds ('2026-12-27 10:00'
		// vs '2026-12-27 10:02' at second 45, >10s behind live clock).
		rec := mkTDSCompactDateLiteralGapSelect("2026-12-27 10:00")
		live := mkTDSCompactDateLiteralGapSelect("2026-12-27 10:02")
		prevLiveNow := liveNow
		liveNow = time.Date(2026, 12, 27, 10, 2, 45, 0, time.UTC)
		defer func() { liveNow = prevLiveNow }()
		runReleasedAndExact(t, "tds-text-minute-no-sec", rec, live, []byte("ORDERS-EMPTY"))
	})

	t.Run("tds_gap_select_unclear_date_spellings_answered_like_released", func(t *testing.T) {
		// Any date/time spelling judged VerdictUnclear in a between-tests read
		// is answered where released v3.13.23 answers it (no brittle layout list).
		cases := []struct {
			name string
			rec  string
			live string
		}{
			{name: "us-slash-date", rec: "12/20/2026", live: "12/21/2026"},
			{name: "compact-date-with-time", rec: "20261220 00:00:00", live: "20261221 00:00:00"},
			{name: "us-slash-ampm-time", rec: "12/20/2026 10:00:00 AM", live: "12/21/2026 10:00:00 AM"},
		}
		prevLiveNow := liveNow
		liveNow = recAt.Add(28*time.Hour + 30*time.Minute)
		defer func() { liveNow = prevLiveNow }()
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				runReleasedAndExact(t, "tds-"+tc.name,
					mkTDSCompactDateLiteralGapSelect(tc.rec),
					mkTDSCompactDateLiteralGapSelect(tc.live),
					[]byte("ORDERS-EMPTY"))
			})
		}
	})

	t.Run("tds_gap_select_single_value_answered_while_multi_or_known_refused_after_test_1", func(t *testing.T) {
		// G2: between tests after test 1, a single recorded value at a slot with
		// a live value known nowhere is answered beside released v3.13.23, while
		// a pool with >1 distinct recorded value OR a live value known from
		// another recording is refused.
		t.Run("single_recorded_value_known_nowhere_answered_beside_released", func(t *testing.T) {
			runReleasedAndExact(t, "tds-env-single",
				mkTDSCompactDateLiteralGapSelect("staging"),
				mkTDSCompactDateLiteralGapSelect("ci"),
				[]byte("JOBS-ENV-ROW"))
			runReleasedAndExact(t, "tds-pagesize-single",
				mkTDSIntegerDateKeyGapSelect(20),
				mkTDSIntegerDateKeyGapSelect(50),
				[]byte("METRICS-PAGE-ROW"))
			runReleasedAndExact(t, "ch-env-single",
				mkClickHouseQuery("q-env-1", "default", "[::ffff:127.0.0.1]:50000", "app", "worker-1", "ClickHouse",
					"SELECT job_id, queue_name, payload_digest, attempt_count FROM dbo.worker_jobs WHERE cluster_name = 'prod-core' AND env = 'staging' ORDER BY job_id ASC"),
				mkClickHouseQuery("q-env-2", "default", "[::ffff:127.0.0.1]:50000", "app", "worker-1", "ClickHouse",
					"SELECT job_id, queue_name, payload_digest, attempt_count FROM dbo.worker_jobs WHERE cluster_name = 'prod-core' AND env = 'ci' ORDER BY job_id ASC"),
				[]byte("CH-ENV-ROW"))
		})

		t.Run("multi_distinct_recorded_values_refused_after_test_1", func(t *testing.T) {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mOwn := mkFinalReviewBinMock("test1-own", []byte("TEST1-OWN-REQ-PAYLOAD"), []byte("TEST1-OWN-RESP"), recAt.Add(time.Second), models.LifetimePerTest)
			mInt1 := mkFinalReviewBinMock("gap-tds-int-7", mkTDSIntegerDateKeyGapSelect(7), []byte("ROW-7"), recAt.Add(4*time.Second), models.LifetimeSession)
			mInt2 := mkFinalReviewBinMock("gap-tds-int-8", mkTDSIntegerDateKeyGapSelect(8), []byte("ROW-8"), recAt.Add(5*time.Second), models.LifetimeSession)
			mWord1 := mkFinalReviewBinMock("gap-tds-word-alice", mkTDSCompactDateLiteralGapSelect("alice"), []byte("ROW-ALICE"), recAt.Add(6*time.Second), models.LifetimeSession)
			mWord2 := mkFinalReviewBinMock("gap-tds-word-carol", mkTDSCompactDateLiteralGapSelect("carol"), []byte("ROW-CAROL"), recAt.Add(7*time.Second), models.LifetimeSession)
			mm.SetMocksWithWindow([]*models.Mock{mOwn}, []*models.Mock{mInt1, mInt2, mWord1, mWord2}, recAt.Add(-time.Minute), recAt.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{mInt1.Name, mInt2.Name, mWord1.Name, mWord2.Name})
			mm.ServeExactTest("test-1", []*models.Mock{mOwn})
			mm.ServeExactPool("after-test-1", []string{mInt1.Name, mInt2.Name, mWord1.Name, mWord2.Name})

			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSIntegerDateKeyGapSelect(9)}, mm); err == nil && ok {
				t.Fatalf("TDS gap SELECT with >1 distinct recorded int values (7,8) asked with 9 MUST be refused, got resp=%+v", resp)
			}
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSCompactDateLiteralGapSelect("bob")}, mm); err == nil && ok {
				t.Fatalf("TDS gap SELECT with >1 distinct recorded words (alice,carol) asked with bob MUST be refused, got resp=%+v", resp)
			}
		})

		t.Run("single_recorded_value_with_known_other_live_value_refused_after_test_1", func(t *testing.T) {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mOwn := mkFinalReviewBinMock("test1-own", []byte("TEST1-OWN-REQ-PAYLOAD"), []byte("TEST1-OWN-RESP"), recAt.Add(time.Second), models.LifetimePerTest)
			mWord := mkFinalReviewBinMock("gap-tds-word-alice", mkTDSCompactDateLiteralGapSelect("customer-alice"), []byte("ROW-ALICE"), recAt.Add(5*time.Second), models.LifetimeSession)
			mOtherBob := mkFinalReviewBinMock("other-bob", []byte(`{"customer":"customer-bob","role":"member"}`), []byte(`{"ok":true}`), recAt.Add(8*time.Second), models.LifetimePerTest)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range []*models.Mock{mOwn, mWord, mOtherBob} {
					cp := m.DeepCopy()
					if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
						break
					}
				}
				return nil
			})
			mm.SetMocksWithWindow([]*models.Mock{mOwn, mOtherBob}, []*models.Mock{mWord}, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{mWord.Name})
			mm.ServeExactTest("test-1", []*models.Mock{mOwn})
			mm.ServeExactPool("after-test-1", []string{mWord.Name})

			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSCompactDateLiteralGapSelect("customer-bob")}, mm); err == nil && ok {
				t.Fatalf("TDS gap SELECT with live value customer-bob known in another recording MUST be refused, got resp=%+v", resp)
			}
		})
	})

	t.Run("tds_gap_select_with_different_uuid_after_test_1", func(t *testing.T) {
		guidA := [16]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x47, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0x01}
		guidB := [16]byte{0x99, 0x88, 0x77, 0x66, 0x55, 0x44, 0x33, 0x43, 0x92, 0x11, 0xfe, 0xdc, 0xba, 0x98, 0x76, 0x02}
		guidC := [16]byte{0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x49, 0xa1, 0xb2, 0xc3, 0xd4, 0xe5, 0xf6, 0x07, 0x03}
		guidLive1 := [16]byte{0xaa, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x48, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0x11}
		guidLive2 := [16]byte{0xbb, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x49, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x22}

		t.Run("live_uuid_known_nowhere_answered_beside_released", func(t *testing.T) {
			runReleasedAndExact(t, "tds-gap-uuid-fresh",
				mkTDSSelectLongGUID(guidA),
				mkTDSSelectLongGUID(guidB),
				[]byte("CUST-A"))
		})

		t.Run("live_uuid_known_in_another_recording_refused", func(t *testing.T) {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mOwn := mkFinalReviewBinMock("test1-own", mkTDSInsertLongGUID(guidB), []byte("INS-B-OK"), recAt.Add(time.Second), models.LifetimePerTest)
			mGap := mkFinalReviewBinMock("gap-tds-uuid", mkTDSSelectLongGUID(guidA), []byte("CUST-A"), recAt.Add(5*time.Second), models.LifetimeSession)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range []*models.Mock{mOwn, mGap} {
					cp := m.DeepCopy()
					if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
						break
					}
				}
				return nil
			})
			mm.SetMocksWithWindow([]*models.Mock{mOwn}, []*models.Mock{mGap}, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{mGap.Name})
			mm.ServeExactTest("test-1", []*models.Mock{mOwn})
			mm.ServeExactPool("after-test-1", []string{mGap.Name})

			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSSelectLongGUID(guidB)}, mm); err == nil && ok {
				t.Fatalf("TDS gap SELECT with UUID known from another recording MUST be refused, got resp=%+v", resp)
			}
		})

		t.Run("between_tests_insert_binds_id_pair_for_subsequent_read", func(t *testing.T) {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mOwn := mkFinalReviewBinMock("test1-own", []byte("TEST1-OWN-REQ-PAYLOAD"), []byte("TEST1-OWN-RESP"), recAt.Add(time.Second), models.LifetimePerTest)
			mIns1 := mkFinalReviewBinMock("gap-ins-1", mkTDSInsertLongGUID(guidA), []byte("INS-1-OK"), recAt.Add(4*time.Second), models.LifetimeSession)
			mIns2 := mkFinalReviewBinMock("gap-ins-2", mkTDSInsertLongGUID(guidC), []byte("INS-2-OK"), recAt.Add(5*time.Second), models.LifetimeSession)
			mSel1 := mkFinalReviewBinMock("gap-sel-1", mkTDSSelectLongGUID(guidA), []byte("ROW-1"), recAt.Add(6*time.Second), models.LifetimeSession)
			mSel2 := mkFinalReviewBinMock("gap-sel-2", mkTDSSelectLongGUID(guidC), []byte("ROW-2"), recAt.Add(7*time.Second), models.LifetimeSession)
			pool := []*models.Mock{mIns1, mIns2, mSel1, mSel2}
			names := []string{mIns1.Name, mIns2.Name, mSel1.Name, mSel2.Name}
			allSet := append([]*models.Mock{mOwn}, pool...)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range allSet {
					cp := m.DeepCopy()
					if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
						break
					}
				}
				return nil
			})
			mm.SetMocksWithWindow([]*models.Mock{mOwn}, pool, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, names)
			mm.ServeExactTest("test-1", []*models.Mock{mOwn})
			mm.ServeExactPool("after-test-1", names)

			// Write 1 binds guidA <-> guidLive1; Write 2 binds guidC <-> guidLive2.
			ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSInsertLongGUID(guidLive1)}, mm)
			if err1 != nil || !ok1 || resp1[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("INS-1-OK")) {
				t.Fatalf("gap INSERT 1 failed: ok=%v err=%v", ok1, err1)
			}
			ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSInsertLongGUID(guidLive2)}, mm)
			if err2 != nil || !ok2 || resp2[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("INS-2-OK")) {
				t.Fatalf("gap INSERT 2 failed: ok=%v err=%v", ok2, err2)
			}
			// Ask for guidLive2 FIRST: must route to gap-sel-2 (ROW-2), NOT gap-sel-1 (ROW-1)!
			okS2, respS2, errS2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSSelectLongGUID(guidLive2)}, mm)
			if errS2 != nil || !okS2 || respS2[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ROW-2")) {
				got := ""
				if len(respS2) > 0 && len(respS2[0].Message) > 0 {
					if raw, derr := base64.StdEncoding.DecodeString(respS2[0].Message[0].Data); derr == nil {
						got = string(raw)
					}
				}
				t.Fatalf("gap SELECT for guidLive2 MUST follow write binding to ROW-2, got ok=%v err=%v data=%q", okS2, errS2, got)
			}
			okS1, respS1, errS1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSSelectLongGUID(guidLive1)}, mm)
			if errS1 != nil || !okS1 || respS1[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ROW-1")) {
				t.Fatalf("gap SELECT for guidLive1 MUST follow write binding to ROW-1, got ok=%v err=%v", okS1, errS1)
			}
		})
	})
}

// TestGeneric_TDSOwnUnusedSelect_AllowsUnboundInsertAndNonRFCUUID_WhileRefusingRealConflicts
// verifies that inside a test on the test's own unused recording:
//   - INSERT (unread large upload / TVP or XML unparseable / non-RFC EF Core UUID)
//     followed by SELECT by the new UUID is answered like released v3.13.23;
//   - real conflicts (live UUID belonging to another recording such as B asked
//     before A, or recorded UUID already bound to another live UUID) are refused.
func TestGeneric_TDSOwnUnusedSelect_AllowsUnboundInsertAndNonRFCUUID_WhileRefusingRealConflicts(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	guidRec := [16]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x47, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0x11}
	guidLive := [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 0x12, 0x34, 0x56, 0x48, 0x9a, 0xbc, 0xde, 0xf0, 0x12, 0x34, 0x56, 0x22}
	guidOther := [16]byte{0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x49, 0xa1, 0xb2, 0xc3, 0xd4, 0xe5, 0xf6, 0x07, 0x33}

	// Non-RFC sequential GUIDs (variant byte 8 = 0x05 / 0x0c, NOT 8/9/a/b).
	efRec := [16]byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x40, 0x05, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x01}
	efLive := [16]byte{0x90, 0x80, 0x70, 0x60, 0x50, 0x40, 0x30, 0x40, 0x0c, 0x99, 0x88, 0x77, 0x66, 0x55, 0x44, 0x02}

	setupOwnTest := func(t *testing.T, name string, own []*models.Mock, exact bool) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		if exact {
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		}
		mm.SetMocksWithWindow(own, nil, recAt.Add(-time.Minute), recAt.Add(time.Hour))
		if exact {
			mm.ServeExactTest(name, own)
		}
		return mm
	}

	t.Run("insert_with_unread_oversized_request_then_select_new_uuid", func(t *testing.T) {
		// Unread >2 MiB insert payload (exceeds maxGenericDynamicValBytes so it
		// cannot bind the new UUID) followed by own unused SELECT by the new UUID.
		pad := bytes.Repeat([]byte("A"), 2*1024*1024+1024)
		recIns := append(append([]byte(nil), pad...), guidRec[:]...)
		liveIns := append(append([]byte(nil), pad...), guidLive[:]...)

		mIns := mkFinalReviewBinMock("own-ins-big", recIns, []byte("INS-OK"), recAt, models.LifetimePerTest)
		mSel := mkFinalReviewBinMock("own-sel-after-big", mkTDSSelectLongGUID(guidRec), []byte("ROW-CREATED"), recAt.Add(time.Second), models.LifetimePerTest)
		mm := setupOwnTest(t, "test-big-upload", []*models.Mock{mIns, mSel}, true)

		ok1, _, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveIns}, mm)
		if err1 != nil || !ok1 {
			t.Fatalf("oversized INSERT failed: ok=%v err=%v", ok1, err1)
		}
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSSelectLongGUID(guidLive)}, mm)
		if err2 != nil || !ok2 || len(resp2) == 0 || resp2[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ROW-CREATED")) {
			t.Fatalf("SELECT after unread oversized INSERT MUST serve own unused recording: ok=%v err=%v", ok2, err2)
		}
	})

	t.Run("insert_with_tvp_unparseable_rpc_then_select_new_uuid", func(t *testing.T) {
		mIns := mkFinalReviewBinMock("own-ins-tvp", mkTDSTVPInsert(guidRec), []byte("TVP-INS-OK"), recAt, models.LifetimePerTest)
		mSel := mkFinalReviewBinMock("own-sel-after-tvp", mkTDSSelectLongGUID(guidRec), []byte("ROW-TVP"), recAt.Add(time.Second), models.LifetimePerTest)
		mm := setupOwnTest(t, "test-tvp", []*models.Mock{mIns, mSel}, true)

		ok1, _, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSTVPInsert(guidLive)}, mm)
		if err1 != nil || !ok1 {
			t.Fatalf("TVP INSERT failed: ok=%v err=%v", ok1, err1)
		}
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSSelectLongGUID(guidLive)}, mm)
		if err2 != nil || !ok2 || len(resp2) == 0 || resp2[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ROW-TVP")) {
			t.Fatalf("SELECT after TVP INSERT MUST serve own unused recording: ok=%v err=%v", ok2, err2)
		}
	})

	t.Run("non_rfc_variant_digit_guid_and_text_uuid_insert_then_select", func(t *testing.T) {
		mkInsEF := func(g [16]byte) []byte {
			body := mkCand2RPCProcHeader(10)
			body = append(body, mkCand2RPCNVarCharParam("INSERT INTO dbo.customer_accounts (id, tenant_scope, account_tier, billing_region, status_flag) VALUES (@p1, N'prod-us-east', N'enterprise', N'us-east-1', N'ACTIVE')")...)
			body = append(body, mkCand2RPCNVarCharParam("@p1 uniqueidentifier")...)
			body = append(body, mkTDSGUIDParam("@p1", g)...)
			return mkCand2TDSMultiPacket(0x03, body, 4096)
		}
		mIns := mkFinalReviewBinMock("own-ins-ef", mkInsEF(efRec), []byte("EF-INS-OK"), recAt, models.LifetimePerTest)
		mSel := mkFinalReviewBinMock("own-sel-ef", mkTDSSelectLongGUID(efRec), []byte("ROW-EF-GUID"), recAt.Add(time.Second), models.LifetimePerTest)
		mm := setupOwnTest(t, "test-ef-guid", []*models.Mock{mIns, mSel}, true)

		ok1, _, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkInsEF(efLive)}, mm)
		if err1 != nil || !ok1 {
			t.Fatalf("non-RFC EF GUID INSERT failed: ok=%v err=%v", ok1, err1)
		}
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSSelectLongGUID(efLive)}, mm)
		if err2 != nil || !ok2 || len(resp2) == 0 || resp2[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ROW-EF-GUID")) {
			t.Fatalf("SELECT with non-RFC variant digit GUID MUST serve own unused recording: ok=%v err=%v", ok2, err2)
		}

		// Text UUID with variant digit '0' / 'c' (not 8, 9, a, b).
		uRec := "11111111-2222-4333-0444-555555555501"
		uLive := "99999999-8888-4777-c666-555555555502"
		mSelTxt := mkFinalReviewBinMock("own-sel-ef-txt", mkTDSSelectLongTextUUID(uRec), []byte("ROW-EF-TXT"), recAt, models.LifetimePerTest)
		mmTxt := setupOwnTest(t, "test-ef-txt", []*models.Mock{mSelTxt}, true)
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSSelectLongTextUUID(uLive)}, mmTxt)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ROW-EF-TXT")) {
			t.Fatalf("text SELECT with non-RFC variant digit UUID MUST serve own unused recording: ok=%v err=%v", ok, err)
		}
	})

	t.Run("real_conflict_b_asked_before_a_serves_b_then_a", func(t *testing.T) {
		mA := mkFinalReviewBinMock("own-sel-a", mkTDSSelectLongGUID(guidRec), []byte("ROW-A"), recAt, models.LifetimePerTest)
		mB := mkFinalReviewBinMock("own-sel-b", mkTDSSelectLongGUID(guidOther), []byte("ROW-B"), recAt.Add(time.Second), models.LifetimePerTest)
		mm := setupOwnTest(t, "test-b-before-a", []*models.Mock{mA, mB}, true)

		okB, respB, errB := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSSelectLongGUID(guidOther)}, mm)
		if errB != nil || !okB || len(respB) == 0 || respB[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ROW-B")) {
			t.Fatalf("asking B before A MUST refuse A and return B: ok=%v err=%v", okB, errB)
		}
		okA, respA, errA := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSSelectLongGUID(guidRec)}, mm)
		if errA != nil || !okA || len(respA) == 0 || respA[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ROW-A")) {
			t.Fatalf("asking A afterwards MUST return A: ok=%v err=%v", okA, errA)
		}
	})

	t.Run("real_conflict_live_uuid_belongs_to_another_tests_recording_refused", func(t *testing.T) {
		mA := mkFinalReviewBinMock("own-sel-a", mkTDSSelectLongGUID(guidRec), []byte("ROW-A"), recAt, models.LifetimePerTest)
		mOtherTest := mkFinalReviewBinMock("other-test-sel-b", mkTDSSelectLongGUID(guidOther), []byte("ROW-OTHER-TEST"), recAt.Add(10*time.Second), models.LifetimePerTest)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mA, mOtherTest} {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mA, mOtherTest}, nil, recAt.Add(-time.Minute), recAt.Add(time.Hour))
		mm.ServeExactTest("test-a-only", []*models.Mock{mA})

		// Live asks for guidOther, which belongs to another test's recording -> MUST refuse mA!
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSSelectLongGUID(guidOther)}, mm); err == nil && ok {
			t.Fatalf("live UUID belonging to another recording MUST refuse own recording A, got resp=%+v", resp)
		}
	})

	t.Run("real_conflict_bound_recorded_id_asked_with_other_live_uuid_refused", func(t *testing.T) {
		mkIns := func(g [16]byte) []byte {
			body := mkCand2RPCProcHeader(10)
			body = append(body, mkCand2RPCNVarCharParam("INSERT INTO dbo.customer_accounts (id, status_flag) VALUES (@p1, N'NEW')")...)
			body = append(body, mkCand2RPCNVarCharParam("@p1 uniqueidentifier")...)
			body = append(body, mkTDSGUIDParam("@p1", g)...)
			return mkCand2TDSMultiPacket(0x03, body, 4096)
		}
		mIns := mkFinalReviewBinMock("own-ins-bind", mkIns(guidRec), []byte("INS-OK"), recAt, models.LifetimePerTest)
		mSel := mkFinalReviewBinMock("own-sel-bind", mkTDSSelectLongGUID(guidRec), []byte("ROW-BOUND"), recAt.Add(time.Second), models.LifetimePerTest)
		mm := setupOwnTest(t, "test-bind-conflict", []*models.Mock{mIns, mSel}, true)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkIns(guidLive)}, mm); err != nil || !ok {
			t.Fatalf("binding INSERT failed: ok=%v err=%v", ok, err)
		}
		// Now guidRec is bound to guidLive; asking for a third UUID guidOther MUST refuse!
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSSelectLongGUID(guidOther)}, mm); err == nil && ok {
			t.Fatalf("SELECT with conflicting UUID after INSERT bound guidRec->guidLive MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("incomplete_origin_index_unread_inbound_upload_serves_own_unused_select", func(t *testing.T) {
		// When inbound HTTP request was unread (e.g. >8 MiB upload), IndexIncomplete
		// is true; SELECT by a fresh UUID on own unused recording MUST serve.
		mSel := mkFinalReviewBinMock("own-sel-incomplete", mkTDSSelectLongGUID(guidRec), []byte("ROW-INCOMPLETE"), recAt, models.LifetimePerTest)
		mm := setupOwnTest(t, "test-incomplete-inbound", []*models.Mock{mSel}, true)
		mm.SetInboundOrigin(nil, true)

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSSelectLongGUID(guidLive)}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ROW-INCOMPLETE")) {
			t.Fatalf("SELECT with IndexIncomplete=true MUST serve own unused recording: ok=%v err=%v", ok, err)
		}
	})

	t.Run("concurrent_restage_and_tds_set_uuid_lookup_race_free", func(t *testing.T) {
		// Overlapping readers calling FuzzyMatchForTest (filling/reading the
		// per-epoch TDS set-UUID owner map) while the main goroutine restages
		// and switches open tests under -race.
		mA := mkFinalReviewBinMock("race-sel-a", mkTDSSelectLongGUID(guidRec), []byte("ROW-A"), recAt, models.LifetimePerTest)
		mOther := mkFinalReviewBinMock("race-sel-other", mkTDSSelectLongGUID(guidOther), []byte("ROW-OTHER"), recAt.Add(10*time.Second), models.LifetimePerTest)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mA, mOther} {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mA, mOther}, nil, recAt.Add(-time.Minute), recAt.Add(time.Hour))
		mm.ServeExactTest("race-t0", []*models.Mock{mA})

		var stop atomic.Bool
		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func(gid int) {
				defer wg.Done()
				reqOther := mkTDSSelectLongGUID(guidOther)
				reqLive := mkTDSSelectLongGUID(guidLive)
				for i := 0; !stop.Load() || i < 4; i++ {
					if (i+gid)%2 == 0 {
						_, _, _ = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{reqOther}, mm)
					} else {
						_, _, _ = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{reqLive}, mm)
					}
				}
			}(g)
		}
		for round := 0; round < 12; round++ {
			mRound := mkFinalReviewBinMock("race-sel-a", mkTDSSelectLongGUID(guidRec), []byte("ROW-A"), recAt, models.LifetimePerTest)
			mm.SetMocksWithWindow([]*models.Mock{mRound, mOther}, nil, recAt.Add(-time.Minute), recAt.Add(time.Hour))
			mm.ServeExactTest("race-t", []*models.Mock{mRound})
			mm.ServeExactPool(models.PoolKeyNone, nil)
		}
		stop.Store(true)
		wg.Wait()
	})
}

func mkTDSInsertLongGUID(guid [16]byte) []byte {
	body := mkCand2RPCProcHeader(10) // sp_executesql
	body = append(body, mkCand2RPCNVarCharParam("INSERT INTO dbo.customer_accounts (id, tenant_scope, account_tier, billing_region, status_flag) VALUES (@p1, N'prod-us-east', N'enterprise', N'us-east-1', N'ACTIVE')")...)
	body = append(body, mkCand2RPCNVarCharParam("@p1 uniqueidentifier")...)
	body = append(body, mkTDSGUIDParam("@p1", guid)...)
	return mkCand2TDSMultiPacket(0x03, body, 4096)
}

func mkTDSSelectInGUIDs(procID uint16, guids ...[16]byte) []byte {
	body := mkCand2RPCProcHeader(procID)
	sql := "SELECT id, customer_name, account_tier, billing_region, status_flag FROM dbo.customer_accounts WHERE tenant_scope = N'prod-us-east' AND id IN ("
	decl := ""
	for i := range guids {
		if i > 0 {
			sql += ", "
			decl += ", "
		}
		p := "@p" + string(rune('0'+i))
		sql += p
		decl += p + " uniqueidentifier"
	}
	sql += ")"
	if procID == 13 {
		// sp_prepexec: @handle OUT, @params, @stmt, bound params...
		body = append(body, 0x00, 0x01, 0x26, 0x04, 0x00) // NULL INTN OUT handle
		body = append(body, mkCand2RPCNVarCharParam(decl)...)
		body = append(body, mkCand2RPCNVarCharParam(sql)...)
	} else {
		body = append(body, mkCand2RPCNVarCharParam(sql)...)
		body = append(body, mkCand2RPCNVarCharParam(decl)...)
	}
	for i, g := range guids {
		p := "@p" + string(rune('0'+i))
		body = append(body, mkTDSGUIDParam(p, g)...)
	}
	return mkCand2TDSMultiPacket(0x03, body, 4096)
}

func mkTDSBatchSelectInUUIDs(u1, u2 string) []byte {
	sql := "SELECT id, customer_name, account_tier, billing_region, status_flag FROM dbo.customer_accounts WHERE tenant_scope = N'prod-us-east' AND id IN ('" + u1 + "', '" + u2 + "')"
	return mkCand2TDSMultiPacket(0x01, mkCand2UTF16LE(sql), 4096)
}

// TestGeneric_TDSInListUUIDSetEquality_SameIDsDifferentOrder verifies G4:
// a SELECT with several UUIDs in one IN list treats both sides as equal when
// they hold the same set of IDs in a different order (even when those IDs are
// known from other recordings in the set), while still refusing different IDs
// and preserving ROW 217 for single-UUID reads inside a test.
func TestGeneric_TDSInListUUIDSetEquality_SameIDsDifferentOrder(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	guidA := [16]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x47, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0x01}
	guidB := [16]byte{0x99, 0x88, 0x77, 0x66, 0x55, 0x44, 0x33, 0x43, 0x92, 0x11, 0xfe, 0xdc, 0xba, 0x98, 0x76, 0x02}
	guidC := [16]byte{0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x49, 0xa1, 0xb2, 0xc3, 0xd4, 0xe5, 0xf6, 0x07, 0x03}
	uuidStrA := "44332211-6655-4777-8899-aabbccddee01"
	uuidStrB := "66778899-4455-4333-9211-fedcba987602"

	setupWithKnownOthers := func(t *testing.T, name string, own []*models.Mock, others []*models.Mock) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		all := append(append([]*models.Mock(nil), own...), others...)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(all, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactTest(name, own)
		return mm
	}

	otherA := mkFinalReviewBinMock("other-sel-a", mkTDSSelectLongGUID(guidA), []byte("OTHER-A"), recAt.Add(10*time.Second), models.LifetimePerTest)
	otherB := mkFinalReviewBinMock("other-sel-b", mkTDSSelectLongGUID(guidB), []byte("OTHER-B"), recAt.Add(11*time.Second), models.LifetimePerTest)
	otherC := mkFinalReviewBinMock("other-sel-c", mkTDSSelectLongGUID(guidC), []byte("OTHER-C"), recAt.Add(12*time.Second), models.LifetimePerTest)

	t.Run("rpc_sp_executesql_in_list_reordered_known_uuids_equal", func(t *testing.T) {
		mIn := mkFinalReviewBinMock("own-in-execsql", mkTDSSelectInGUIDs(10, guidA, guidB), []byte("ROWS-AB"), recAt, models.LifetimePerTest)
		mm := setupWithKnownOthers(t, "t-in-execsql", []*models.Mock{mIn}, []*models.Mock{otherA, otherB, otherC})

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSSelectInGUIDs(10, guidB, guidA)}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ROWS-AB")) {
			t.Fatalf("sp_executesql IN (B, A) vs recorded (A, B) MUST answer as equal: ok=%v err=%v", ok, err)
		}
	})

	t.Run("rpc_sp_prepexec_in_list_reordered_known_uuids_equal", func(t *testing.T) {
		mIn := mkFinalReviewBinMock("own-in-prepexec", mkTDSSelectInGUIDs(13, guidA, guidB, guidC), []byte("ROWS-ABC"), recAt, models.LifetimePerTest)
		mm := setupWithKnownOthers(t, "t-in-prepexec", []*models.Mock{mIn}, []*models.Mock{otherA, otherB, otherC})

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSSelectInGUIDs(13, guidC, guidA, guidB)}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ROWS-ABC")) {
			t.Fatalf("sp_prepexec IN (C, A, B) vs recorded (A, B, C) MUST answer as equal: ok=%v err=%v", ok, err)
		}
	})

	t.Run("sql_batch_in_list_literal_reordered_known_uuids_equal", func(t *testing.T) {
		mIn := mkFinalReviewBinMock("own-in-batch", mkTDSBatchSelectInUUIDs(uuidStrA, uuidStrB), []byte("ROWS-BATCH-AB"), recAt, models.LifetimePerTest)
		mm := setupWithKnownOthers(t, "t-in-batch", []*models.Mock{mIn}, []*models.Mock{otherA, otherB, otherC})

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSBatchSelectInUUIDs(uuidStrB, uuidStrA)}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ROWS-BATCH-AB")) {
			t.Fatalf("SQL batch IN ('B','A') vs recorded ('A','B') MUST answer as equal: ok=%v err=%v", ok, err)
		}
	})

	t.Run("in_list_with_different_known_uuid_still_refused", func(t *testing.T) {
		mIn := mkFinalReviewBinMock("own-in-diff", mkTDSSelectInGUIDs(10, guidA, guidB), []byte("ROWS-AB"), recAt, models.LifetimePerTest)
		mm := setupWithKnownOthers(t, "t-in-diff", []*models.Mock{mIn}, []*models.Mock{otherA, otherB, otherC})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSSelectInGUIDs(10, guidB, guidC)}, mm); err == nil && ok {
			t.Fatalf("IN (B, C) vs recorded (A, B) with known C MUST stay refused, got resp=%+v", resp)
		}
	})

	t.Run("inside_test_row217_single_uuid_b_before_a_still_refused", func(t *testing.T) {
		mA := mkFinalReviewBinMock("own-sel-a", mkTDSSelectLongGUID(guidA), []byte("ROW-A"), recAt, models.LifetimePerTest)
		mm := setupWithKnownOthers(t, "t-row217", []*models.Mock{mA}, []*models.Mock{otherB})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkTDSSelectLongGUID(guidB)}, mm); err == nil && ok {
			t.Fatalf("ROW 217 inside test: single-UUID SELECT with known B on A MUST stay refused, got resp=%+v", resp)
		}
	})
}
