package integrations

import (
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

func TestSharedDate_KnownDatePolicy_Nights7aVsNightsDB(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	// Availability answer lists upcoming plain dates for the next 7 nights.
	availMock := &models.Mock{
		Name: "avail_1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: recAt,
			ResTimestampMock: recAt.Add(10 * time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://hotel/availability?date=2026-12-24",
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"upcoming":["2026-12-25","2026-12-26","2026-12-27","2026-12-28","2026-12-29","2026-12-30"]}`,
			},
		},
	}
	db := newExactOriginDB(availMock)
	db.appClock = func(time.Time) (time.Time, bool) { return now, true }

	// nights7a: first call's date came from app clock (NOT inbound or earlier answer),
	// so upcoming plain dates listed by availability answers MUST stay NOT known!
	opts7a := ApplySharedDateOrderOptions(db, recAt, false)
	if opts7a.IsKnownDate == nil {
		t.Fatalf("ApplySharedDateOrderOptions must populate IsKnownDate")
	}
	// Blocker 3: DateOriginOrder must NEVER place dates into IsKnownValue (never refuse).
	if opts7a.IsKnownValue != nil && opts7a.IsKnownValue("2026-12-25") {
		t.Fatalf("DateOriginOrder must NEVER populate IsKnownValue with answer dates")
	}
	for _, day := range []string{"2026-12-25", "2026-12-26", "2026-12-27", "2026-12-28", "2026-12-29", "2026-12-30"} {
		if opts7a.IsKnownDate(day) {
			t.Fatalf("nights7a: upcoming availability date %s must stay NOT known", day)
		}
	}
	// Moving-time evaluation succeeds for nights7a because upcoming dates are not marked known.
	mv7a := dynamicval.EvaluateMovingTime("2026-12-25", "2026-12-27", recAt, now, opts7a)
	if !mv7a.Confirmed {
		t.Fatalf("nights7a moving date 2026-12-25 -> 2026-12-27 must confirm: %+v", mv7a)
	}

	// Verify DynamicValOptions itself was NOT altered for unmigrated callers.
	legacyOpts := DynamicValOptions(db, recAt)
	if legacyOpts.IsKnownDate != nil {
		t.Fatalf("DynamicValOptions must remain unchanged for unmigrated callers")
	}

	// nightsdb: first call's date came from inbound request or earlier DB answer
	// (firstCallDateFromRequestOrAnswer == true), so plain dates participate in ordering!
	optsDB := ApplySharedDateOrderOptions(db, recAt, true)
	if !optsDB.IsKnownDate("2026-12-25") || !optsDB.IsKnownDate("2026-12-26") {
		t.Fatalf("nightsdb: earlier-answer plain dates must participate in ordering when firstCallDateFromRequestOrAnswer=true")
	}
	// And because 2026-12-26 is known for ordering, clock-distance does NOT override equal.
	mvDB := dynamicval.EvaluateMovingTime("2026-12-24", "2026-12-26", recAt, now, optsDB)
	if mvDB.Confirmed {
		t.Fatalf("nightsdb: ordered live date must not be marked confirmed moving time: %+v", mvDB)
	}
	// Classify MUST NOT return VerdictDifferent solely from DateOriginOrder.
	if v, _, _ := dynamicval.MatchFieldValueVerdict("date", "2026-12-24", "2026-12-26", optsDB); v == dynamicval.VerdictDifferent {
		t.Fatalf("DateOriginOrder must NEVER cause VerdictDifferent on dates")
	}
}

func TestSharedDate_PageTS_CrossSpellingAndThreeDayPaging(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC) // 3 days later

	cursor1 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	cursor2 := time.Date(2026, 12, 22, 18, 15, 30, 0, time.UTC)
	cursor3 := time.Date(2026, 12, 21, 9, 45, 0, 0, time.UTC)
	pgCursor2 := dynamicval.FormatPGBinaryTimestamp(cursor2)

	// Recorded answers across HTTP (ISO +05:30), PostgresV3 (8-byte binary),
	// and Mongo (BSON $date).
	httpMock := &models.Mock{
		Name: "page_1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: recAt,
			ResTimestampMock: recAt.Add(5 * time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://api/events?limit=10"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"next_cursor":"2026-12-23T15:30:00+05:30"}`},
		},
	}
	pgMock := &models.Mock{
		Name: "page_2_pg",
		Kind: models.PostgresV3,
		Spec: models.MockSpec{
			ReqTimestampMock: recAt.Add(10 * time.Millisecond),
			ResTimestampMock: recAt.Add(15 * time.Millisecond),
			PostgresV3: &models.PostgresV3Spec{
				Query: &models.PostgresV3QuerySpec{
					SQLNormalized: "SELECT created_at FROM events WHERE created_at < $1",
					Response: &models.PostgresV3Response{
						Rows: []models.PostgresV3Cells{
							{{Value: cursor2}},
						},
					},
				},
			},
		},
	}
	mongoMock := &models.Mock{
		Name: "page_3_mongo",
		Kind: models.Mongo,
		Spec: models.MockSpec{
			ReqTimestampMock: recAt.Add(20 * time.Millisecond),
			ResTimestampMock: recAt.Add(25 * time.Millisecond),
			MongoResponses: []models.MongoResponse{
				{
					Message: &models.MongoOpReply{
						Documents: []string{
							fmt.Sprintf(`{"next_cursor":{"$date":{"$numberLong":"%d"}}}`, cursor3.UnixMilli()),
						},
					},
				},
			},
		},
	}

	db := newExactOriginDB(httpMock, pgMock, mongoMock)
	db.appClock = func(time.Time) (time.Time, bool) { return now, true }

	// Even with firstCallDateFromRequestOrAnswer == false, time-of-day cursors
	// seen in earlier answers participate in ordering across unambiguous spellings!
	opts := ApplySharedDateOrderOptions(db, recAt, false)

	// cursor1 (recorded as ISO +05:30) checked in PG binary hex, SQL +00, BSON $date.
	c1Spellings := []string{
		"2026-12-23T10:00:00Z",
		"2026-12-23 10:00:00+00",
		dynamicval.FormatPGBinaryTimestampHex(cursor1),
		`{"$date":"2026-12-23T10:00:00Z"}`,
		fmt.Sprintf(`{"$date":{"$numberLong":"%d"}}`, cursor1.UnixMilli()),
	}
	for _, sp := range c1Spellings {
		if !opts.IsKnownDate(sp) {
			t.Errorf("pagets cursor1 spelling %q must be known for ordering", sp)
		}
	}
	// Bare untyped epoch numbers are NOT guessed without a type.
	if opts.IsKnownDate("1798200000") {
		t.Errorf("bare untyped 10-digit order number must NOT be treated as a known date")
	}

	// Verify OID-gated binary recording on DateOriginOrder directly.
	order := NewDateOriginOrder(false)
	order.RecordAnswerPGBinary(pgCursor2[:], 20) // int8/bigint MUST be ignored
	if order.IsOrderKnownDate("2026-12-22T23:45:30+05:30") {
		t.Fatalf("OID 20 bigint must NOT be recorded as a date")
	}
	order.RecordAnswerPGBinary(pgCursor2[:], 1184) // timestamptz MUST record
	if !order.IsOrderKnownDate("2026-12-22T23:45:30+05:30") {
		t.Fatalf("OID 1184 timestamptz must match ISO +05:30")
	}

	// cursor2 (recorded as PG time.Time) checked in ISO +05:30 and SQL +00.
	if !opts.IsKnownDate("2026-12-22T23:45:30+05:30") {
		t.Errorf("pagets PG cursor2 must match ISO +05:30")
	}
	if !opts.IsKnownDate("2026-12-22 18:15:30+00") {
		t.Errorf("pagets PG cursor2 must match SQL +00")
	}

	// cursor3 (recorded as Mongo BSON $date $numberLong) checked in ISO and PG binary hex.
	if !opts.IsKnownDate("2026-12-21T09:45:00Z") ||
		!opts.IsKnownDate(dynamicval.FormatPGBinaryTimestampHex(cursor3)) {
		t.Errorf("pagets BSON $date cursor3 must match ISO and PG binary hex")
	}

	// SelectDateCandidate with cross-spelling cursor matches exact recording in Step 2 (equal).
	cands := []dynamicval.DateCandidate{
		{Name: "pg_page1", RecordedOrder: 1, RecordedAt: recAt, Values: []string{dynamicval.FormatPGBinaryTimestampHex(cursor1)}, Own: true},
		{Name: "pg_page2", RecordedOrder: 2, RecordedAt: recAt, Values: []string{"2026-12-22 18:15:30+00"}, Own: true},
		{Name: "pg_page3", RecordedOrder: 3, RecordedAt: recAt, Values: []string{`{"$date":"2026-12-21T09:45:00Z"}`}, Own: true},
	}
	r1 := dynamicval.SelectDateCandidate(cands, dynamicval.DateSelectRequest{
		CallKind:   "pagets",
		FieldName:  "cursor",
		LiveValues: []string{"2026-12-23T15:30:00+05:30"},
		Now:        now,
		Options:    opts,
	})
	if !r1.Matched || r1.CandidateName != "pg_page1" || r1.Reason != dynamicval.DateSelectEqual {
		t.Fatalf("pagets page 1 cross-spelling got %+v, want pg_page1 equal", r1)
	}
	r2 := dynamicval.SelectDateCandidate(cands, dynamicval.DateSelectRequest{
		CallKind:   "pagets",
		FieldName:  "cursor",
		LiveValues: []string{dynamicval.FormatPGBinaryTimestampHex(cursor2)},
		Now:        now,
		Options:    opts,
	})
	if !r2.Matched || r2.CandidateName != "pg_page2" || r2.Reason != dynamicval.DateSelectEqual {
		t.Fatalf("pagets page 2 cross-spelling got %+v, want pg_page2 equal", r2)
	}
	r3 := dynamicval.SelectDateCandidate(cands, dynamicval.DateSelectRequest{
		CallKind:       "pagets",
		FieldName:      "cursor",
		LiveValues:     []string{fmt.Sprintf("%d", cursor3.UnixMilli())},
		LiveValueTypes: []dynamicval.DateValueType{dynamicval.DateTypeEpochMillis},
		Now:            now,
		Options:        opts,
	})
	if !r3.Matched || r3.CandidateName != "pg_page3" || r3.Reason != dynamicval.DateSelectEqual {
		t.Fatalf("pagets page 3 cross-spelling got %+v, want pg_page3 equal", r3)
	}
}

func TestSharedDate_PageDate_ThreeDayPlainDatePaging(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC) // 3 days later

	// Inbound request carries starting plain date 2026-12-20; answers return
	// next plain date cursors 2026-12-21 and 2026-12-22.
	inb := dynamicval.NewKnownSet()
	inb.AddInbound("2026-12-20")
	inb.Freeze()

	p1Mock := &models.Mock{
		Name: "pd_1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: recAt,
			ResTimestampMock: recAt.Add(5 * time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://api/ledger?date=2026-12-20"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"next_date":"2026-12-21"}`},
		},
	}
	p2Mock := &models.Mock{
		Name: "pd_2",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: recAt.Add(10 * time.Millisecond),
			ResTimestampMock: recAt.Add(15 * time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://api/ledger?date=2026-12-21"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"next_date":"2026-12-22"}`},
		},
	}

	db := newExactOriginDB(p1Mock, p2Mock)
	db.inbound = inb
	db.appClock = func(time.Time) (time.Time, bool) { return now, true }

	// First call had its date from the inbound request -> firstCallDateFromRequestOrAnswer = true.
	policy := SharedDateOrderFor(db, true)
	opts := ApplySharedDateOrderOptions(db, recAt, true)

	if !policy.IsInboundDate("2026-12-20") || !opts.IsKnownDate("2026-12-20") {
		t.Fatalf("pagedate: inbound start date must be known")
	}
	if !opts.IsKnownDate("2026-12-21") || !opts.IsKnownDate("2026-12-22") {
		t.Fatalf("pagedate: next_date cursors from earlier answers must be known")
	}

	cands := []dynamicval.DateCandidate{
		{Name: "pd_1", RecordedOrder: 1, RecordedAt: recAt, Values: []string{"2026-12-20"}, Own: true},
		{Name: "pd_2", RecordedOrder: 2, RecordedAt: recAt, Values: []string{"2026-12-21"}, Own: true},
		{Name: "pd_3", RecordedOrder: 3, RecordedAt: recAt, Values: []string{"2026-12-22"}, Own: true},
	}
	for i, d := range []string{"2026-12-20", "2026-12-21", "2026-12-22"} {
		res := dynamicval.SelectDateCandidate(cands, dynamicval.DateSelectRequest{
			CallKind:      "pagedate",
			FieldName:     "date",
			LiveValues:    []string{d},
			Now:           now,
			IsInboundDate: policy.IsInboundDate,
			Options:       opts,
		})
		want := fmt.Sprintf("pd_%d", i+1)
		if !res.Matched || res.CandidateName != want {
			t.Fatalf("pagedate step %d (%s): got %+v, want %s", i+1, d, res, want)
		}
		cands[res.CandidateIndex].Served = true
		cands[res.CandidateIndex].ServedLiveValues = []string{d}
	}
}

func TestSharedDate_FirstPageNowThenCursors(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)

	// Page 1 calls with now() (app clock) and receives a fixed time-of-day cursor.
	// Page 2 calls with that cursor in a different spelling (SQL +00).
	page1Mock := &models.Mock{
		Name: "feed_p1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: recAt,
			ResTimestampMock: recAt.Add(5 * time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://api/feed?before=2026-12-23T10:00:00Z"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"next_before":"2026-12-23T09:30:15Z"}`},
		},
	}
	page2Mock := &models.Mock{
		Name: "feed_p2",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: recAt.Add(10 * time.Millisecond),
			ResTimestampMock: recAt.Add(15 * time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://api/feed?before=2026-12-23T09:30:15Z"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"items":[]}`},
		},
	}
	db := newExactOriginDB(page1Mock, page2Mock)
	db.appClock = func(time.Time) (time.Time, bool) { return now, true }

	// First call used now() -> firstCallDateFromRequestOrAnswer = false.
	opts := ApplySharedDateOrderOptions(db, recAt, false)

	// Page 1 live now() is NOT known -> matches feed_p1 by moving clock distance!
	if opts.IsKnownDate("2026-12-25T14:00:02Z") {
		t.Fatalf("page 1 live now() must NOT be known")
	}
	// Page 2 cursor from page 1 answer IS known across spellings!
	if !opts.IsKnownDate("2026-12-23 09:30:15+00") {
		t.Fatalf("page 2 time-of-day cursor must be known in SQL spelling")
	}

	cands := []dynamicval.DateCandidate{
		{Name: "feed_p1", RecordedOrder: 1, RecordedAt: recAt, Values: []string{"2026-12-23T10:00:00Z"}, Own: true},
		{Name: "feed_p2", RecordedOrder: 2, RecordedAt: recAt, Values: []string{"2026-12-23T09:30:15Z"}, Own: true},
	}
	r1 := dynamicval.SelectDateCandidate(cands, dynamicval.DateSelectRequest{
		CallKind:   "GET /feed",
		FieldName:  "before",
		LiveValues: []string{"2026-12-25T14:00:02Z"},
		Now:        now,
		Options:    opts,
	})
	if !r1.Matched || r1.CandidateName != "feed_p1" || r1.Reason != dynamicval.DateSelectSameClockDistance {
		t.Fatalf("page 1 now() got %+v, want feed_p1 via same_clock_distance", r1)
	}
	cands[r1.CandidateIndex].Served = true
	cands[r1.CandidateIndex].ServedLiveValues = []string{"2026-12-25T14:00:02Z"}

	r2 := dynamicval.SelectDateCandidate(cands, dynamicval.DateSelectRequest{
		CallKind:   "GET /feed",
		FieldName:  "before",
		LiveValues: []string{"2026-12-23 09:30:15+00"},
		Now:        now,
		Options:    opts,
	})
	if !r2.Matched || r2.CandidateName != "feed_p2" || r2.Reason != dynamicval.DateSelectEqual {
		t.Fatalf("page 2 cursor got %+v, want feed_p2 via equal", r2)
	}

	// SharedDateMemoryFor invalidates cleanly on restage.
	mem1 := SharedDateMemoryFor(db)
	mem1.Record("GET /feed", []string{"2026-12-25T14:00:02Z"}, "feed_p1")
	if mem1.Len() != 1 {
		t.Fatalf("expected 1 memory entry before restage")
	}
	db.restage(page1Mock)
	mem2 := SharedDateMemoryFor(db)
	if mem2 == mem1 || mem2.Len() != 0 {
		t.Fatalf("SharedDateMemoryFor must reset on restage")
	}
}
