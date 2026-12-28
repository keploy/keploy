package integrations

import (
	"context"
	"sort"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
)

func TestAppZoneOf(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)

	if got := AppZoneOf(context.TODO()); got != nil {
		t.Fatalf("bare context: got %v, want nil", got)
	}
	var nilCtx context.Context
	if got := AppZoneOf(nilCtx); got != nil {
		t.Fatalf("nil context: got %v, want nil", got)
	}
	if got := AppZoneOf(learn.WithProcZone(context.Background(), learn.ProcZone{})); got != nil {
		t.Fatalf("zero ProcZone: got %v, want nil", got)
	}
	if got := AppZoneOf(learn.WithProcZone(context.Background(), learn.ProcZone{Loc: ist, Name: "Asia/Kolkata"})); got != ist {
		t.Fatalf("IST ProcZone: got %v, want %v", got, ist)
	}
	if got := AppZoneOf(learn.WithProcZone(context.Background(), learn.ProcZone{Loc: time.UTC, Name: "UTC"})); got != time.UTC {
		t.Fatalf("UTC ProcZone: got %v, want UTC", got)
	}
}

// TestAppZoneDateOrder_All13Parsers verifies shared AppZoneOf + calendar-date
// ordering across all 13 protocol parsers (plus SQL Server via Generic and
// Memcached/Couchbase):
//   - Agent in UTC, app in +05:30, both yesterday and today recorded, replay at
//     01:00 app time (19:30 UTC of the previous UTC day).
//   - Both read and write calls, both between tests (slice + stream) and inside
//     an open test, in both recorded candidate orders ([rec-today, rec-yest]
//     and [rec-yest, rec-today]) and both KEPLOY_PROVEN modes (unset and 1).
//   - Known app zone (+05:30 via AppZoneOf(ctx)) selects the right app day in
//     every order.
//   - Unknown app zone (no ProcZone or zero ProcZone -> AppZoneOf(ctx) == nil)
//     preserves the recorded order, identical to having no date-zone ordering.
func TestAppZoneDateOrder_All13Parsers(t *testing.T) {
	origLocal := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = origLocal })

	ist := time.FixedZone("IST", 5*3600+30*60)

	// Recorded at 2026-12-25 10:00 UTC (2026-12-25 15:30 +05:30):
	//   app yesterday = 2026-12-24, app today = 2026-12-25.
	// Replayed at 2026-12-27 19:30 UTC (2026-12-28 01:00 +05:30):
	//   app yesterday = 2026-12-27 (which equals agent-UTC today!),
	//   app today     = 2026-12-28.
	recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 27, 19, 30, 0, 0, time.UTC)

	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "tc-1", Start: recBase.Add(-40 * time.Second), End: recBase.Add(-20 * time.Second)},
		{TestCase: "tc-2", Start: recBase.Add(40 * time.Second), End: recBase.Add(60 * time.Second)},
	})

	parsers := []struct {
		name       string
		kind       models.Kind
		readShape  string
		writeShape string
	}{
		{name: "http1", kind: models.HTTP, readShape: "GET:/reports", writeShape: "POST:/reports"},
		{name: "http2", kind: models.HTTP2, readShape: "H2:GET:/reports", writeShape: "H2:POST:/reports"},
		{name: "grpc", kind: models.GRPC_EXPORT, readShape: "/svc.Report/Get", writeShape: "/svc.Report/Put"},
		{name: "mysql", kind: models.MySQL, readShape: "SELECT:reports", writeShape: "INSERT:reports"},
		{name: "postgres", kind: models.PostgresV3, readShape: "PG:SELECT:reports", writeShape: "PG:INSERT:reports"},
		{name: "mongodb", kind: models.Mongo, readShape: "find:reports", writeShape: "insert:reports"},
		{name: "generic_sqlserver", kind: models.GENERIC, readShape: "TDS:SELECT:reports", writeShape: "TDS:INSERT:reports"},
		{name: "redis", kind: models.REDIS, readShape: "GET:report", writeShape: "SET:report"},
		{name: "sqs", kind: models.Kind("SQS"), readShape: "ReceiveMessage:reports", writeShape: "SendMessage:reports"},
		{name: "kafka", kind: models.KAFKA, readShape: "Fetch:reports", writeShape: "Produce:reports"},
		{name: "pulsar", kind: models.Kind("Pulsar"), readShape: "Consume:reports", writeShape: "Send:reports"},
		{name: "aerospike", kind: models.Aerospike, readShape: "AS:GET:reports", writeShape: "AS:PUT:reports"},
		{name: "zookeeper", kind: models.Kind("ZooKeeper"), readShape: "ZK:GetData:/reports", writeShape: "ZK:SetData:/reports"},
		{name: "memcached", kind: models.Kind("Memcached"), readShape: "MC:get:reports", writeShape: "MC:set:reports"},
		{name: "couchbase", kind: models.Kind("Couchbase"), readShape: "CB:Get:reports", writeShape: "CB:Set:reports"},
	}

	type cand struct {
		mk  *models.Mock
		day string
	}

	makeMock := func(kind models.Kind, name, answer string, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    kind,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: answer},
			},
		}
	}

	// pickReadByDateZone mirrors read-side date-zone stable ordering (lowest
	// ClockDateZoneRank first, preserving recorded order within a rank).
	pickReadByDateZone := func(ctx context.Context, cands []cand, liveDay string) *models.Mock {
		type ranked struct {
			c    cand
			rank uint8
			idx  int
		}
		var fits []ranked
		appZone := AppZoneOf(ctx)
		for i, c := range cands {
			opts := dynamicval.Options{
				RecordedAt: c.mk.Spec.ReqTimestampMock,
				Now:        liveNow,
				AppZone:    appZone,
			}
			if !dynamicval.SameClockDistance(c.day, liveDay, opts) {
				continue
			}
			fits = append(fits, ranked{
				c:    c,
				rank: dynamicval.ClockDateZoneRank(c.day, liveDay, opts),
				idx:  i,
			})
		}
		if len(fits) == 0 {
			return nil
		}
		sort.SliceStable(fits, func(i, j int) bool {
			if fits[i].rank != fits[j].rank {
				return fits[i].rank < fits[j].rank
			}
			return fits[i].idx < fits[j].idx
		})
		return fits[0].c.mk
	}

	buildReq := func(ctx context.Context, shape, liveDay string) OutsideChangedCallRequest[cand] {
		appZone := AppZoneOf(ctx)
		return OutsideChangedCallRequest[cand]{
			ShapeKey: shape,
			Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
			MockOf:   func(c cand) *models.Mock { return c.mk },
			Fits: func(c cand) bool {
				opts := dynamicval.Options{
					RecordedAt: c.mk.Spec.ReqTimestampMock,
					Now:        liveNow,
					AppZone:    appZone,
				}
				return dynamicval.SameClockDistance(c.day, liveDay, opts)
			},
			CandidateDiffs: func(c cand) []OutsideWriteDiff {
				opts := dynamicval.Options{
					RecordedAt: c.mk.Spec.ReqTimestampMock,
					Now:        liveNow,
					AppZone:    appZone,
				}
				return []OutsideWriteDiff{{
					Verdict:      dynamicval.VerdictAppMinted,
					Kind:         dynamicval.KindTimestamp,
					DateZoneRank: dynamicval.ClockDateZoneRank(c.day, liveDay, opts),
				}}
			},
		}
	}

	modes := []struct {
		name   string
		proven string
	}{
		{name: "m0", proven: ""},
		{name: "m1", proven: "1"},
	}

	zoneCases := []struct {
		name      string
		ctx       context.Context
		knownZone bool
	}{
		{name: "app_plus0530", ctx: learn.WithProcZone(context.Background(), learn.ProcZone{Loc: ist, Name: "Asia/Kolkata"}), knownZone: true},
		{name: "unknown_no_ctx_zone", ctx: context.Background(), knownZone: false},
		{name: "unknown_zero_proczone", ctx: learn.WithProcZone(context.Background(), learn.ProcZone{}), knownZone: false},
	}

	orders := []struct {
		name      string
		todayHead bool
	}{
		{name: "today_then_yest", todayHead: true},
		{name: "yest_then_today", todayHead: false},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", mode.proven)

			for _, p := range parsers {
				t.Run(p.name, func(t *testing.T) {
					for _, zc := range zoneCases {
						t.Run(zc.name, func(t *testing.T) {
							for _, ord := range orders {
								t.Run(ord.name, func(t *testing.T) {
									var cands []cand
									if ord.todayHead {
										cands = []cand{
											{mk: makeMock(p.kind, "rec-today", `{"day":"TODAY"}`, recBase.Add(1*time.Second)), day: "2026-12-25"},
											{mk: makeMock(p.kind, "rec-yest", `{"day":"YEST"}`, recBase.Add(2*time.Second)), day: "2026-12-24"},
										}
									} else {
										cands = []cand{
											{mk: makeMock(p.kind, "rec-yest", `{"day":"YEST"}`, recBase.Add(1*time.Second)), day: "2026-12-24"},
											{mk: makeMock(p.kind, "rec-today", `{"day":"TODAY"}`, recBase.Add(2*time.Second)), day: "2026-12-25"},
										}
									}

									// Live asks app-yesterday ("2026-12-27") at 01:00 +05:30
									// (19:30 UTC of 2026-12-27, where UTC today == "2026-12-27").
									// - Known +05:30: MUST pick rec-yest regardless of recorded order.
									// - Unknown zone: MUST preserve recorded order (cands[0]), as without date order.
									wantYestCall := "rec-yest"
									if !zc.knownZone {
										wantYestCall = cands[0].mk.Name
									}

									// 1. Read path (between tests + open test): stable rank ordering.
									if got := pickReadByDateZone(zc.ctx, cands, "2026-12-27"); got == nil || got.Name != wantYestCall {
										t.Fatalf("read(live=2026-12-27): got %v, want %s", got, wantYestCall)
									}
									if got := pickReadByDateZone(zc.ctx, cands, "2026-12-28"); got == nil || got.Name != "rec-today" {
										t.Fatalf("read(live=2026-12-28): got %v, want rec-today", got)
									}

									// 2. Write + read-with-data paths via shared pause guard:
									//    between tests (slice + stream) and inside an open test.
									for _, op := range []struct {
										name  string
										shape string
									}{
										{name: "read", shape: p.readShape},
										{name: "write", shape: p.writeShape},
									} {
										reqYest := buildReq(zc.ctx, op.shape, "2026-12-27")
										reqToday := buildReq(zc.ctx, op.shape, "2026-12-28")

										// Between tests (slice).
										dbGap := newStubOutsideWriteDB(sched, 2, true, true)
										decGap := DecideOutsideChangedCall(dbGap, reqYest, cands)
										if decGap.Action != OutsidePauseServe || decGap.Mock == nil || decGap.Mock.Name != wantYestCall {
											t.Fatalf("%s between-tests slice(2026-12-27): got %v/%v, want Serve %s", op.name, decGap.Action, decGap.Mock, wantYestCall)
										}
										dbGapToday := newStubOutsideWriteDB(sched, 2, true, true)
										decGapToday := DecideOutsideChangedCall(dbGapToday, reqToday, cands)
										if decGapToday.Action != OutsidePauseServe || decGapToday.Mock == nil || decGapToday.Mock.Name != "rec-today" {
											t.Fatalf("%s between-tests slice(2026-12-28): got %v/%v, want Serve rec-today", op.name, decGapToday.Action, decGapToday.Mock)
										}

										// Between tests (stream).
										dbStream := newStubOutsideWriteDB(sched, 2, true, true)
										decStream, err := DecideOutsideChangedCallStream(dbStream, reqYest, func(add func(cand)) error {
											for _, c := range cands {
												add(c)
											}
											return nil
										})
										if err != nil || decStream.Action != OutsidePauseServe || decStream.Mock == nil || decStream.Mock.Name != wantYestCall {
											t.Fatalf("%s between-tests stream(2026-12-27): got %v/%v err=%v, want Serve %s", op.name, decStream.Action, decStream.Mock, err, wantYestCall)
										}

										// Test open.
										dbOpen := newStubOutsideWriteDB(sched, 3, false, true)
										decOpen := DecideInOpenTestOutsideChangedCall(dbOpen, reqYest, cands)
										if decOpen.Action != OutsidePauseServe || decOpen.Mock == nil || decOpen.Mock.Name != wantYestCall {
											t.Fatalf("%s open-test(2026-12-27): got %v/%v, want Serve %s", op.name, decOpen.Action, decOpen.Mock, wantYestCall)
										}
										dbOpenToday := newStubOutsideWriteDB(sched, 3, false, true)
										decOpenToday := DecideInOpenTestOutsideChangedCall(dbOpenToday, reqToday, cands)
										if decOpenToday.Action != OutsidePauseServe || decOpenToday.Mock == nil || decOpenToday.Mock.Name != "rec-today" {
											t.Fatalf("%s open-test(2026-12-28): got %v/%v, want Serve rec-today", op.name, decOpenToday.Action, decOpenToday.Mock)
										}
									}
								})
							}
						})
					}
				})
			}
		})
	}
}
