package learn

import (
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestOutcomeCoarserOnlyEarlierHoldDoesNotBlockSubSecondRead pins that an
// earlier place holding round F's moment solely via a coarser unit (coarseL:
// such as an HTTP Date header or Unix second on the exact top of the hour, or
// a 24h UTC date) does not trigger RefusalPick / RefusalAnotherScope /
// RefusalUnknown on a sub-second call value with non-zero, differing
// sub-second remainders that falls within windowRead(), while failing closed
// on every unsafe shape.
func TestOutcomeCoarserOnlyEarlierHoldDoesNotBlockSubSecondRead(t *testing.T) {
	// 1796313600 = 2026-12-03T16:00:00Z (exact whole hour: whole at 1h).
	rBase := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)
	rAt := rBase.Add(175339029 * time.Nanosecond)                 // 16:00:00.175339029
	fAt := rBase.Add(117*time.Second + 105775420*time.Nanosecond) // 16:01:57.105775420
	rNS := strconv.FormatInt(rAt.UnixNano(), 10)                  // 1796313600175339029
	fNS := strconv.FormatInt(fAt.UnixNano(), 10)                  // 1796313717105775420
	rMS := strconv.FormatInt(rAt.UnixMilli(), 10)                 // 1796313600175
	fMS := strconv.FormatInt(fAt.UnixMilli(), 10)                 // 1796313717105
	rISO := rAt.Truncate(time.Millisecond).Format("2006-01-02T15:04:05.000Z")
	fISO := fAt.Truncate(time.Millisecond).Format("2006-01-02T15:04:05.000Z")
	topHourDate := rBase.Format("Mon, 02 Jan 2006 15:04:05 GMT") // Thu, 03 Dec 2026 16:00:00 GMT
	topHourSec := strconv.FormatInt(rBase.Unix(), 10)            // 1796313600
	dayStr := rBase.Format("2006-01-02")                         // 2026-12-03

	win := iWin(rAt, fAt, 50*time.Millisecond)

	earlierAns := func(mock, path, recVal, liveVal string, at time.Time, own bool) Earlier {
		return Earlier{
			Mock:    mock,
			At:      at,
			Own:     own,
			Payload: oPayload(mock, at),
			Seen: []Seen{{
				Side: Response,
				Leaf: oText(path, recVal),
				Live: liveVal,
			}},
		}
	}

	rawAns := func(mock, recBody, liveBody string, reqAt, resAt time.Time, own bool) Raw {
		mk := func(body string) *models.Mock {
			return &models.Mock{
				Name: mock,
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://api.local/info"},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json"}, Body: body},
					ReqTimestampMock: reqAt,
					ResTimestampMock: resAt,
				},
			}
		}
		r := RawOf(mk(recBody), true).ServedAs(1).ServedLive(RawOf(mk(liveBody), true))
		if !own {
			r = r.OfAnotherTest()
		}
		return r
	}

	makeJWT := func(expVal int64) string {
		hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
		payloadBytes, _ := json.Marshal(map[string]any{"sub": "u1", "ts": expVal})
		pay := base64.RawURLEncoding.EncodeToString(payloadBytes)
		sig := base64.RawURLEncoding.EncodeToString([]byte("sig-bytes"))
		return hdr + "." + pay + "." + sig
	}

	t.Run("positive: unchanged whole-hour HTTP Date header beside 1ns clock read", func(t *testing.T) {
		const p = "body.docs.msgs.0.atNanos.$numberLong"
		ans := earlierAns("mock-10", "header.date", topHourDate, topHourDate, rAt.Add(-500*time.Millisecond), true)
		in := iCall(p, Number, rNS, fNS, rAt, fAt, win, []Earlier{ans}, nil)
		iClock(t, "1ns read beside whole-hour header.date", oWord(t, Decide(in), rNS, fNS))

		// Swapped sub-second remainders (R remainder < F remainder) also learn Clock.
		rSwap := rBase.Add(105775420 * time.Nanosecond)
		fSwap := rBase.Add(117*time.Second + 175339029*time.Nanosecond)
		rSwapNS, fSwapNS := strconv.FormatInt(rSwap.UnixNano(), 10), strconv.FormatInt(fSwap.UnixNano(), 10)
		inSwap := iCall(p, Number, rSwapNS, fSwapNS, rSwap, fSwap, iWin(rSwap, fSwap, 50*time.Millisecond), []Earlier{ans}, nil)
		iClock(t, "1ns read with R remainder < F remainder beside whole-hour header.date", oWord(t, Decide(inSwap), rSwapNS, fSwapNS))
	})

	t.Run("positive: unchanged whole-hour 1s epoch beside 1ns word in client test", func(t *testing.T) {
		const p = "body.cmd.filter.name"
		rName, fName := "item-"+rNS, "item-"+fNS
		ans := earlierAns("mock-11", "resp.0.0.cursor.firstBatch.0.item.createdAt.$numberLong", topHourSec, topHourSec, rAt.Add(-200*time.Millisecond), true)
		rBeg := rAt.Add(-5 * time.Second)
		fBeg := fAt.Add(-5 * time.Second)
		// Call's own window is AFTER rAt/fAt with different latencies in R and F
		// (800ms vs 1.4s after minting, both after test begin), so sinceBegin holds it.
		rCallAt, fCallAt := rAt.Add(800*time.Millisecond), fAt.Add(1400*time.Millisecond)
		wSince := &Window{
			Rec: Span{From: rCallAt.Add(-50 * time.Millisecond), To: rCallAt, Began: rBeg},
			F:   Span{From: fCallAt.Add(-50 * time.Millisecond), To: fCallAt, Began: fBeg},
		}

		// With matching client test slot: binds to client request slot (Step 2).
		clientReqOf := func(name string, at time.Time) *models.HTTPReq {
			return &models.HTTPReq{
				Method:    "POST",
				URL:       "http://api.local/items",
				Header:    map[string]string{"Content-Type": "application/json"},
				Body:      `{"name":"` + name + `"}`,
				Timestamp: at,
			}
		}
		tr := NewTracker()
		tr.Begin()
		tr.SetCases([]ClientCase{{Name: "post-item-1", Req: clientReqOf(rName, rAt)}})
		tr.Incoming(clientReqOf(fName, fAt), "", fAt)
		inSlot := iCall(p, String, rName, fName, rCallAt, fCallAt, wSince, append(tr.Placed().Earlier, ans), nil)
		inSlot.Drifts = oClientDrifts()
		inSlot.PlaceOf = func(l Leaf, _ bool) (string, bool) { return VarPlace(l, true) }
		iValue(t, "1ns word beside whole-hour 1s answer and client slot", oWord(t, Decide(inSlot), rNS, fNS), "test case post-item-1")

		// Without client slot: learns clock read since test begin (Step 7).
		inClock := iCall(p, String, rName, fName, rCallAt, fCallAt, wSince, []Earlier{ans}, nil)
		inClock.Drifts = oClientDrifts()
		iClock(t, "1ns word beside whole-hour 1s answer via sinceBegin", oWord(t, Decide(inClock), rNS, fNS))

		// With an earlier in-scope request send holding exact 1ns word (Step 4 fineCopies).
		earlierSend := Earlier{
			Mock: "mock-9", At: rAt.Add(-400 * time.Millisecond), Own: true,
			Seen: []Seen{{Side: Request, Leaf: Leaf{Path: "body.name", Noise: "body.name", Type: String, Value: rName}, Live: fName}},
		}
		inCopy := iCall(p, String, rName, fName, rCallAt, fCallAt, wSince, []Earlier{earlierSend, ans}, nil)
		inCopy.Drifts = oClientDrifts()
		inCopy.PlaceOf = func(l Leaf, _ bool) (string, bool) { return VarPlace(l, true) }
		iValue(t, "1ns word beside whole-hour 1s answer and earlier send", oWord(t, Decide(inCopy), rNS, fNS), "mock-9")
	})

	t.Run("positive: whole-hour 1s and 24h UTC date beside 1ms clock read", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			held     string
			leafType Type
			rec, lv  string
		}{
			{"whole-hour 1s beside 1ms Number", topHourSec, Number, rMS, fMS},
			{"24h UTC date beside 1ms Number", dayStr, Number, rMS, fMS},
			{"24h UTC date beside 1ms RFC3339", dayStr, String, rISO, fISO},
		} {
			t.Run(tc.name, func(t *testing.T) {
				const p = "body.at"
				ans := earlierAns("mock-12", "body.stamp", tc.held, tc.held, rAt.Add(-200*time.Millisecond), true)
				in := iCall(p, tc.leafType, tc.rec, tc.lv, rAt, fAt, win, []Earlier{ans}, nil)
				iClock(t, tc.name, oWord(t, Decide(in), tc.rec, tc.lv))
			})
		}
	})

	t.Run("positive: crossing top of hour (h.hr=false, h.hl=true, coarseL=true)", func(t *testing.T) {
		const p = "body.at"
		rCross := rBase.Add(-2*time.Second + 175339029*time.Nanosecond) // 15:59:58.175339029
		rCrossNS := strconv.FormatInt(rCross.UnixNano(), 10)
		wCross := iWin(rCross, fAt, 50*time.Millisecond)
		ans := earlierAns("mock-13", "body.hour", "2026-12-03T16:00:00Z", "2026-12-03T16:00:00Z", rCross.Add(-200*time.Millisecond), true)
		in := iCall(p, Number, rCrossNS, fNS, rCross, fAt, wCross, []Earlier{ans}, nil)
		iClock(t, "crossing top of hour beside whole-hour answer", oWord(t, Decide(in), rCrossNS, fNS))
	})

	t.Run("positive: late answer recorded after call holding whole-hour 1s only", func(t *testing.T) {
		const p = "body.at"
		late := rawAns("mock-14", `{"d":"`+topHourDate+`"}`, `{"d":"`+topHourDate+`"}`, rAt.Add(time.Second), rAt.Add(2*time.Second), true)
		in := iCall(p, Number, rNS, fNS, rAt, fAt, win, nil, []Raw{late})
		iClock(t, "1ns read beside late whole-hour answer", oWord(t, Decide(in), rNS, fNS))
	})

	t.Run("positive: late whole-hour answer beside valid step-3 earlier exact answer", func(t *testing.T) {
		const p = "body.at"
		earlierExact := earlierAns("mock-15", "body.exact", rNS, fNS, rAt.Add(-500*time.Millisecond), true)
		lateCoarse := rawAns("mock-16", `{"d":"`+topHourDate+`"}`, `{"d":"`+topHourDate+`"}`, rAt.Add(time.Second), rAt.Add(2*time.Second), true)
		in := iCall(p, Number, rNS, fNS, rAt, fAt, win, []Earlier{earlierExact}, []Raw{lateCoarse})
		iValue(t, "step-3 exact answer beside late whole-hour answer", oWord(t, Decide(in), rNS, fNS), "mock-15")
	})

	t.Run("positive: outside-scope whole-hour answer beside client-test sinceBegin 1ns read", func(t *testing.T) {
		const p = "body.at"
		rBeg := rAt.Add(-5 * time.Second)
		fBeg := fAt.Add(-5 * time.Second)
		rCallAt, fCallAt := rAt.Add(800*time.Millisecond), fAt.Add(1400*time.Millisecond)
		wSince := &Window{
			Rec: Span{From: rCallAt.Add(-50 * time.Millisecond), To: rCallAt, Began: rBeg},
			F:   Span{From: fCallAt.Add(-50 * time.Millisecond), To: fCallAt, Began: fBeg},
		}
		outsideCoarse := rawAns("mock-17", `{"d":"`+topHourDate+`"}`, `{"d":"`+topHourDate+`"}`, rCallAt.Add(-2*time.Second), rCallAt.Add(-time.Second), false)
		in := iCall(p, Number, rNS, fNS, rCallAt, fCallAt, wSince, nil, []Raw{outsideCoarse})
		in.Drifts = oClientDrifts()
		iClock(t, "sinceBegin 1ns read beside outside-scope whole-hour answer", oWord(t, Decide(in), rNS, fNS))
	})

	// --- FAIL-CLOSED NEGATIVE GUARDS ---

	t.Run("guard: zero sub-second remainder stays RefusalPick", func(t *testing.T) {
		const p = "body.at"
		rZeroNS := strconv.FormatInt(rBase.Unix()*1e9, 10)
		fZeroNS := strconv.FormatInt(rBase.Add(117*time.Second).Unix()*1e9, 10)
		rZeroISO := rBase.Format("2006-01-02T15:04:05.000Z")
		fZeroISO := rBase.Add(117 * time.Second).Format("2006-01-02T15:04:05.000Z")

		for _, tc := range []struct {
			name     string
			leafType Type
			rec, lv  string
			rT, fT   time.Time
		}{
			{"F zero ns (sec*1e9)", Number, rNS, fZeroNS, rAt, rBase.Add(117 * time.Second)},
			{"R zero ns (sec*1e9)", Number, rZeroNS, fNS, rBase, fAt},
			{"both zero ns (sec*1e9)", Number, rZeroNS, fZeroNS, rBase, rBase.Add(117 * time.Second)},
			{"F zero ms (.000Z)", String, rISO, fZeroISO, rAt, rBase.Add(117 * time.Second)},
			{"R zero ms (.000Z)", String, rZeroISO, fISO, rBase, fAt},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ans := earlierAns("mock-20", "header.date", topHourDate, topHourDate, tc.rT.Add(-200*time.Millisecond), true)
				w := iWin(tc.rT, tc.fT, 50*time.Millisecond)
				in := iCall(p, tc.leafType, tc.rec, tc.lv, tc.rT, tc.fT, w, []Earlier{ans}, nil)
				oRefused(t, tc.name, oWord(t, Decide(in), tc.rec, tc.lv), RefusalPick, "mock-20")
			})
		}
	})

	t.Run("guard: constant non-zero sub-second remainder stays RefusalPick", func(t *testing.T) {
		const p = "body.at"
		rConstNS := strconv.FormatInt(rBase.Unix()*1e9+500, 10)
		fConstNS := strconv.FormatInt(rBase.Add(117*time.Second).Unix()*1e9+500, 10)
		rConstISO := rBase.Add(500 * time.Millisecond).Format("2006-01-02T15:04:05.000Z")
		fConstISO := rBase.Add(117*time.Second + 500*time.Millisecond).Format("2006-01-02T15:04:05.000Z")

		for _, tc := range []struct {
			name     string
			leafType Type
			rec, lv  string
			rT, fT   time.Time
		}{
			{"constant +500ns", Number, rConstNS, fConstNS, rBase.Add(500), rBase.Add(117*time.Second + 500)},
			{"constant .500Z", String, rConstISO, fConstISO, rBase.Add(500 * time.Millisecond), rBase.Add(117*time.Second + 500*time.Millisecond)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ans := earlierAns("mock-21", "header.date", topHourDate, topHourDate, tc.rT.Add(-200*time.Millisecond), true)
				w := iWin(tc.rT, tc.fT, 50*time.Millisecond)
				in := iCall(p, tc.leafType, tc.rec, tc.lv, tc.rT, tc.fT, w, []Earlier{ans}, nil)
				oRefused(t, tc.name, oWord(t, Decide(in), tc.rec, tc.lv), RefusalPick, "mock-21")
			})
		}
	})

	t.Run("guard: equal-resolution answers stay RefusalPick", func(t *testing.T) {
		const p = "body.at"
		// 1s vs 1s (top-of-hour header.date beside 1s Unix seconds).
		rSec := strconv.FormatInt(rBase.Unix(), 10)
		fSec := strconv.FormatInt(rBase.Add(115*time.Second).Unix(), 10)
		wSec := iWin(rBase, rBase.Add(115*time.Second), 50*time.Millisecond)
		ans1s := earlierAns("mock-22", "header.date", topHourDate, topHourDate, rBase.Add(-200*time.Millisecond), true)
		in1s := iCall(p, Number, rSec, fSec, rBase, rBase.Add(115*time.Second), wSec, []Earlier{ans1s}, nil)
		oRefused(t, "1s vs 1s whole-hour header.date", oWord(t, Decide(in1s), rSec, fSec), RefusalPick, "mock-22")

		// 1ns vs 1ns (unchanged answer holds round F's exact 1ns moment).
		ans1ns := earlierAns("mock-23", "body.at", fNS, fNS, rAt.Add(-200*time.Millisecond), true)
		in1ns := iCall(p, Number, rNS, fNS, rAt, fAt, win, []Earlier{ans1ns}, nil)
		oRefused(t, "1ns vs 1ns exact", oWord(t, Decide(in1ns), rNS, fNS), RefusalPick, "mock-23")

		// 1ms vs 1ms (unchanged answer holds round F's exact 1ms moment alongside 16:00:00).
		ans1ms := earlierAns("mock-24", "body.note", topHourDate+" "+fISO, topHourDate+" "+fISO, rAt.Add(-200*time.Millisecond), true)
		in1ms := iCall(p, String, rISO, fISO, rAt, fAt, win, []Earlier{ans1ms}, nil)
		oRefused(t, "1ms vs 1ms alongside 16:00:00", oWord(t, Decide(in1ms), rISO, fISO), RefusalPick, "mock-24")

		// Cross-format equal-resolution 1ms RFC3339 in answer beside 1ms epoch Number call
		// (different text, same moment at 1ms, not coarseL).
		ansCross1ms := earlierAns("mock-25", "body.iso", topHourDate+" "+fISO, topHourDate+" "+fISO, rAt.Add(-200*time.Millisecond), true)
		inCross1ms := iCall(p, Number, rMS, fMS, rAt, fAt, win, []Earlier{ansCross1ms}, nil)
		oRefused(t, "cross-format 1ms RFC3339 answer beside 1ms epoch call", oWord(t, Decide(inCross1ms), rMS, fMS), RefusalPick, "mock-25")
	})

	t.Run("guard: rawExtra percent-escaped and JWT equal/finer moment stays RefusalPick", func(t *testing.T) {
		const p = "body.at"
		// Percent-escaped RFC3339 alongside whole-hour Date.
		pctLive := strings.ReplaceAll(fISO, ":", "%3A")
		ansPct := earlierAns("mock-26", "body.link", topHourDate+" /v?t="+pctLive, topHourDate+" /v?t="+pctLive, rAt.Add(-200*time.Millisecond), true)
		inPct := iCall(p, String, rISO, fISO, rAt, fAt, win, []Earlier{ansPct}, nil)
		oRefused(t, "percent-escaped 1ms alongside 16:00:00", oWord(t, Decide(inPct), rISO, fISO), RefusalPick, "mock-26")

		// JWT claim holding exact 1ms epoch alongside whole-hour Date.
		tok := makeJWT(fAt.UnixMilli())
		ansJWT := earlierAns("mock-27", "body.tok", topHourDate+" "+tok, topHourDate+" "+tok, rAt.Add(-200*time.Millisecond), true)
		inJWT := iCall(p, Number, rMS, fMS, rAt, fAt, win, []Earlier{ansJWT}, nil)
		oRefused(t, "JWT 1ms claim alongside 16:00:00", oWord(t, Decide(inJWT), rMS, fMS), RefusalPick, "mock-27")
	})

	t.Run("guard: picked past date + clock time-of-day or NoWindow stays RefusalPick", func(t *testing.T) {
		const p = "body.at"
		// Unchanged answer holds past date "2025-06-15"; app combines it with
		// time.Now()'s time of day on 2026-12-03. Has non-zero differing
		// sub-second remainders and coarseL==true, but windowRead()==false!
		pastBase := time.Date(2025, 6, 15, 16, 0, 0, 0, time.UTC)
		pastR := pastBase.Add(175339029 * time.Nanosecond).Format(time.RFC3339Nano)
		pastF := pastBase.Add(117*time.Second + 105775420*time.Nanosecond).Format(time.RFC3339Nano)
		ansPast := earlierAns("mock-28", "body.date", "2025-06-15", "2025-06-15", rAt.Add(-200*time.Millisecond), true)
		wOff := iWin(rAt, fAt, 50*time.Millisecond).ComparesOffsets()
		inPast := iCall(p, String, pastR, pastF, rAt, fAt, wOff, []Earlier{ansPast}, nil)
		oRefused(t, "picked past date + time-of-day (windowRead false)", oWord(t, Decide(inPast), pastR, pastF), RefusalPick, "mock-28")

		// NoWindow (w == nil) with 16:00:00 beside 1ns.
		ansNoWin := earlierAns("mock-29", "header.date", topHourDate, topHourDate, rAt.Add(-200*time.Millisecond), true)
		inNoWin := iCall(p, Number, rNS, fNS, rAt, fAt, nil, []Earlier{ansNoWin}, nil)
		oRefused(t, "NoWindow beside whole-hour header.date", oWord(t, Decide(inNoWin), rNS, fNS), RefusalPick, "mock-29")

		// Offset clock read (now + 30s, windowRead false) beside 16:00:00.
		rOffNS := strconv.FormatInt(rAt.Add(30*time.Second).UnixNano(), 10)
		fOffNS := strconv.FormatInt(fAt.Add(30*time.Second).UnixNano(), 10)
		inOff := iCall(p, Number, rOffNS, fOffNS, rAt, fAt, wOff, []Earlier{ansNoWin}, nil)
		oRefused(t, "offset clock+30s (windowRead false) beside whole-hour header.date", oWord(t, Decide(inOff), rOffNS, fOffNS), RefusalPick, "mock-29")
	})

	t.Run("guard: late answer exact/constant/no-window/swappable stays RefusalPick", func(t *testing.T) {
		const p = "body.at"
		// Late answer holding exact 1ns moment.
		lateExact := rawAns("mock-30", `{"at":"`+fNS+`"}`, `{"at":"`+fNS+`"}`, rAt.Add(time.Second), rAt.Add(2*time.Second), true)
		inExact := iCall(p, Number, rNS, fNS, rAt, fAt, win, nil, []Raw{lateExact})
		oRefused(t, "late answer exact 1ns", oWord(t, Decide(inExact), rNS, fNS), RefusalPick, "mock-30")

		// Late answer holding 16:00:00 with NoWindow.
		lateCoarse := rawAns("mock-31", `{"d":"`+topHourDate+`"}`, `{"d":"`+topHourDate+`"}`, rAt.Add(time.Second), rAt.Add(2*time.Second), true)
		inNoWin := iCall(p, Number, rNS, fNS, rAt, fAt, nil, nil, []Raw{lateCoarse})
		oRefused(t, "late coarse answer with NoWindow", oWord(t, Decide(inNoWin), rNS, fNS), RefusalPick, "mock-31")

		// Late answer holding 16:00:00 when swappable (start-up answer paired with
		// a sibling start-up mock of the same shape).
		lateSwap := rawAns("mock-32", `{"d":"`+topHourDate+`"}`, `{"d":"`+topHourDate+`"}`, rAt.Add(time.Second), rAt.Add(2*time.Second), true)
		lateSwap.startUp = true
		otherLateSwap := RawOf(&models.Mock{
			Name: "mock-32b", Kind: models.HTTP, Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://api.local/info"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json"}, Body: `{"d":"other"}`},
				ReqTimestampMock: rAt.Add(time.Second), ResTimestampMock: rAt.Add(2 * time.Second),
			},
		}, false)
		otherLateSwap.startUp = true
		inSwap := iCall(p, Number, rNS, fNS, rAt, fAt, win, nil, []Raw{lateSwap, otherLateSwap})
		oRefused(t, "swappable late coarse answer", oWord(t, Decide(inSwap), rNS, fNS), RefusalPick, "mock-32", "swap")
	})

	t.Run("guard: outside-scope answer holding exact R and coarse F stays RefusalAnotherScope", func(t *testing.T) {
		const p = "body.at"
		rBeg := rAt.Add(-5 * time.Second)
		fBeg := fAt.Add(-5 * time.Second)
		rCallAt, fCallAt := rAt.Add(800*time.Millisecond), fAt.Add(1400*time.Millisecond)
		wSince := &Window{
			Rec: Span{From: rCallAt.Add(-50 * time.Millisecond), To: rCallAt, Began: rBeg},
			F:   Span{From: fCallAt.Add(-50 * time.Millisecond), To: fCallAt, Began: fBeg},
		}
		// Outside-scope answer held R's exact 1ns in recording (coarseR==false),
		// and holds only 16:00:00 in round F (coarseL==true).
		outsideExactR := rawAns("mock-33", `{"at":"`+rNS+`"}`, `{"d":"`+topHourDate+`"}`, rCallAt.Add(-2*time.Second), rCallAt.Add(-time.Second), false)
		in := iCall(p, Number, rNS, fNS, rCallAt, fCallAt, wSince, nil, []Raw{outsideExactR})
		in.Drifts = oClientDrifts()
		oRefused(t, "outside-scope exact R + coarse F", oWord(t, Decide(in), rNS, fNS), RefusalAnotherScope, "mock-33")
	})

	t.Run("guard: stateUnknown, swappable, and unreadable stay refused", func(t *testing.T) {
		const p = "body.at"
		// stateUnknown: Raw with zero answer timestamp (no ResTimestampMock).
		unknownRaw := rawAns("mock-34", `{"d":"`+topHourDate+`"}`, `{"d":"`+topHourDate+`"}`, rAt.Add(-time.Second), time.Time{}, true)
		inUnk := iCall(p, Number, rNS, fNS, rAt, fAt, win, nil, []Raw{unknownRaw})
		oRefused(t, "stateUnknown coarse answer", oWord(t, Decide(inUnk), rNS, fNS), RefusalPick, "mock-34")

		// swappable before-call answer holding 16:00:00.
		swapRaw := rawAns("mock-35", `{"d":"`+topHourDate+`"}`, `{"d":"`+topHourDate+`"}`, rAt.Add(-2*time.Second), rAt.Add(-time.Second), true)
		swapRaw.startUp = true
		otherSwapRaw := RawOf(&models.Mock{
			Name: "mock-35b", Kind: models.HTTP, Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://api.local/info"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json"}, Body: `{"d":"other"}`},
				ReqTimestampMock: rAt.Add(-2 * time.Second), ResTimestampMock: rAt.Add(-time.Second),
			},
		}, false)
		otherSwapRaw.startUp = true
		inSwap := iCall(p, Number, rNS, fNS, rAt, fAt, win, nil, []Raw{swapRaw, otherSwapRaw})
		oRefused(t, "swappable before-call coarse answer", oWord(t, Decide(inSwap), rNS, fNS), RefusalPick, "mock-35", "swap")

		// Unreadable earlier exchange.
		unread := Earlier{Mock: "mock-36", At: rAt.Add(-time.Second), Own: true, Unread: "truncated body"}
		inUnread := iCall(p, Number, rNS, fNS, rAt, fAt, win, []Earlier{unread}, nil)
		oRefused(t, "unreadable earlier exchange", oWord(t, Decide(inUnread), rNS, fNS), RefusalUnread)
	})

	t.Run("guard: unstated round-F view stays refused at step 1 late, step 3 late, and step 4.5 outside-scope", func(t *testing.T) {
		const p = "body.at"
		mkRaw := func(mock, body string, reqAt, resAt time.Time) Raw {
			return RawOf(&models.Mock{
				Name: mock,
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://api.local/info"},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json"}, Body: body},
					ReqTimestampMock: reqAt,
					ResTimestampMock: resAt,
				},
			}, true)
		}
		coarseBody := `{"d":"` + topHourDate + `"}`
		exactLiveBody := `{"at":"` + fNS + `"}`

		// Site 1 (Step 1 branch 2: late answer recorded after call, served before in F).
		lateUnstated := mkRaw("mock-40", coarseBody, rAt.Add(time.Second), rAt.Add(2*time.Second)).ServedAs(1)
		oRefused(t, "step 1 late unstated ServedAs(1)",
			oWord(t, Decide(iCall(p, Number, rNS, fNS, rAt, fAt, win, nil, []Raw{lateUnstated})), rNS, fNS), RefusalPick, "mock-40")

		lateChanged := mkRaw("mock-41", coarseBody, rAt.Add(time.Second), rAt.Add(2*time.Second)).ServedAs(1).
			ServedChanged(mkRaw("mock-41", exactLiveBody, rAt.Add(time.Second), rAt.Add(2*time.Second)))
		oRefused(t, "step 1 late ServedChanged(exactLiveView)",
			oWord(t, Decide(iCall(p, Number, rNS, fNS, rAt, fAt, win, nil, []Raw{lateChanged})), rNS, fNS), RefusalPick, "mock-41")

		// Site 2 (Step 3 step3Lates: late unstated/changed answer beside a valid Step-3 earlier exact answer).
		earlierExact := earlierAns("mock-42", "body.exact", rNS, fNS, rAt.Add(-500*time.Millisecond), true)
		oRefused(t, "step 3 late unstated ServedAs(1) beside exact answer",
			oWord(t, Decide(iCall(p, Number, rNS, fNS, rAt, fAt, win, []Earlier{earlierExact}, []Raw{lateUnstated})), rNS, fNS), RefusalPick, "mock-40")
		oRefused(t, "step 3 late ServedChanged(exactLiveView) beside exact answer",
			oWord(t, Decide(iCall(p, Number, rNS, fNS, rAt, fAt, win, []Earlier{earlierExact}, []Raw{lateChanged})), rNS, fNS), RefusalPick, "mock-41")

		// Site 3 (Step 4.5 gaveOutside: outside-scope answer before call beside client-test sinceBegin 1ns read).
		rBeg := rAt.Add(-5 * time.Second)
		fBeg := fAt.Add(-5 * time.Second)
		rCallAt, fCallAt := rAt.Add(800*time.Millisecond), fAt.Add(1400*time.Millisecond)
		wSince := &Window{
			Rec: Span{From: rCallAt.Add(-50 * time.Millisecond), To: rCallAt, Began: rBeg},
			F:   Span{From: fCallAt.Add(-50 * time.Millisecond), To: fCallAt, Began: fBeg},
		}
		outUnstated := mkRaw("mock-43", coarseBody, rCallAt.Add(-2*time.Second), rCallAt.Add(-time.Second)).ServedAs(1).OfAnotherTest()
		inOutUnstated := iCall(p, Number, rNS, fNS, rCallAt, fCallAt, wSince, nil, []Raw{outUnstated})
		inOutUnstated.Drifts = oClientDrifts()
		oRefused(t, "step 4.5 outside-scope unstated ServedAs(1)",
			oWord(t, Decide(inOutUnstated), rNS, fNS), RefusalAnotherScope, "mock-43")

		outChanged := mkRaw("mock-44", coarseBody, rCallAt.Add(-2*time.Second), rCallAt.Add(-time.Second)).ServedAs(1).
			ServedChanged(mkRaw("mock-44", exactLiveBody, rCallAt.Add(-2*time.Second), rCallAt.Add(-time.Second))).OfAnotherTest()
		inOutChanged := iCall(p, Number, rNS, fNS, rCallAt, fCallAt, wSince, nil, []Raw{outChanged})
		inOutChanged.Drifts = oClientDrifts()
		oRefused(t, "step 4.5 outside-scope ServedChanged(exactLiveView)",
			oWord(t, Decide(inOutChanged), rNS, fNS), RefusalAnotherScope, "mock-44")
	})

	t.Run("guard: exact recorded hold beside a coarser stamp stays RefusalConflict", func(t *testing.T) {
		const p = "body.at"
		mkSameRaw := func(mock, body string, reqAt, resAt time.Time, startUp bool) Raw {
			r := rawAns(mock, body, body, reqAt, resAt, true)
			r.startUp = startUp
			return r
		}
		leaf := func(mock, text string) Earlier {
			return earlierAns(mock, "body.note", text, text, rAt.Add(-200*time.Millisecond), true)
		}
		in := func(e []Earlier, r []Raw) Input { return iCall(p, Number, rNS, fNS, rAt, fAt, win, e, r) }

		// Controls without any coarser stamp: refused as conflict.
		oRefused(t, "raw exact R only",
			oWord(t, Decide(in(nil, []Raw{mkSameRaw("mock-61", `{"at":"`+rNS+`"}`, rAt.Add(-2*time.Second), rAt.Add(-time.Second), false)})), rNS, fNS),
			RefusalConflict, "mock-61")
		oRefused(t, "leaf exact R only",
			oWord(t, Decide(in([]Earlier{leaf("mock-51", "x "+rNS)}, nil)), rNS, fNS),
			RefusalConflict, "mock-51")

		// Exact recorded fine instant alongside a 24h date or whole-hour stamp in
		// the same answer must still refuse as conflict (never Clock or form-only).
		oRefused(t, "raw exact R + 24h date",
			oWord(t, Decide(in(nil, []Raw{mkSameRaw("mock-60", `{"at":"`+rNS+`","day":"`+dayStr+`"}`, rAt.Add(-2*time.Second), rAt.Add(-time.Second), false)})), rNS, fNS),
			RefusalConflict, "mock-60")
		oRefused(t, "start-up raw exact R + 24h date",
			oWord(t, Decide(in(nil, []Raw{mkSameRaw("mock-85", `{"at":"`+rNS+`","day":"`+dayStr+`"}`, rAt.Add(-2*time.Second), rAt.Add(-time.Second), true)})), rNS, fNS),
			RefusalConflict, "mock-85")
		oRefused(t, "leaf exact R + 24h date",
			oWord(t, Decide(in([]Earlier{leaf("mock-50", dayStr+" "+rNS)}, nil)), rNS, fNS),
			RefusalConflict, "mock-50")
		oRefused(t, "leaf exact R + whole-hour Date",
			oWord(t, Decide(in([]Earlier{leaf("mock-52", topHourDate+" "+rNS)}, nil)), rNS, fNS),
			RefusalConflict, "mock-52")

		// Real look-back clock reading (dirtyAt <= now - 2s at ns in a 2.5s window)
		// with TimeForm enabled: both without and with a 24h date alongside the
		// exact recorded instant must refuse as conflict (never settle by form).
		lrAt := rBase.Add(10*time.Minute + 300*time.Millisecond)
		lfAt := rBase.Add(50*time.Minute + 800*time.Millisecond)
		lr := strconv.FormatInt(lrAt.Add(-2*time.Second-5*time.Millisecond-123456*time.Nanosecond).UnixNano(), 10)
		lf := strconv.FormatInt(lfAt.Add(-2*time.Second-7*time.Millisecond-654321*time.Nanosecond).UnixNano(), 10)
		for _, tc := range []struct {
			name, body string
		}{
			{"exact R only (control)", `{"t":` + lr + `}`},
			{"exact R + 24h date", `{"t":` + lr + `,"day":"` + dayStr + `"}`},
		} {
			lb := iCall("body.filter.dirtyAt.$lte", Number, lr, lf, lrAt, lfAt, iWin(lrAt, lfAt, 2500*time.Millisecond), nil,
				[]Raw{mkSameRaw("mock-60", tc.body, lrAt.Add(-3*time.Second), lrAt.Add(-2900*time.Millisecond), false)})
			lb.TimeForm = true
			oRefused(t, "time default look-back "+tc.name, oWord(t, Decide(lb), lr, lf), RefusalConflict, "mock-60")
		}
	})

	t.Run("guard: changed coarse place stays RefusalPick when any coarsePick guard fails", func(t *testing.T) {
		const p = "body.at"
		changed := earlierAns("mock-97", "body.day", "2026-11-30", dayStr, rAt.Add(-200*time.Millisecond), true)

		// 1. windowRead false: picked date + clock time-of-day outside call window.
		pastR := time.Date(2026, 12, 3, 9, 0, 0, 175339029, time.UTC)
		pastF := time.Date(2026, 12, 3, 9, 1, 57, 105775420, time.UTC)
		pastRNS, pastFNS := strconv.FormatInt(pastR.UnixNano(), 10), strconv.FormatInt(pastF.UnixNano(), 10)
		oRefused(t, "changed coarse place with windowRead false",
			oWord(t, Decide(iCall(p, Number, pastRNS, pastFNS, rAt, fAt, iWin(rAt, fAt, 50*time.Millisecond).ComparesOffsets(), []Earlier{changed}, nil)), pastRNS, pastFNS),
			RefusalPick, "mock-97")

		// 2. NoWindow (w == nil).
		oRefused(t, "changed coarse place with NoWindow",
			oWord(t, Decide(iCall(p, Number, rNS, fNS, rAt, fAt, nil, []Earlier{changed}, nil)), rNS, fNS),
			RefusalPick, "mock-97")

		// 3. Zero sub-second remainder in round F.
		fZero := rBase.Add(117 * time.Second)
		fZeroNS := strconv.FormatInt(fZero.UnixNano(), 10)
		oRefused(t, "changed coarse place with F zero sub-second",
			oWord(t, Decide(iCall(p, Number, rNS, fZeroNS, rAt, fZero, iWin(rAt, fZero, 50*time.Millisecond), []Earlier{changed}, nil)), rNS, fZeroNS),
			RefusalPick, "mock-97")

		// 4. Constant non-zero sub-second remainder (+500ns in both runs).
		rConst, fConst := rBase.Add(500), rBase.Add(117*time.Second+500)
		rConstNS, fConstNS := strconv.FormatInt(rConst.UnixNano(), 10), strconv.FormatInt(fConst.UnixNano(), 10)
		oRefused(t, "changed coarse place with constant sub-second",
			oWord(t, Decide(iCall(p, Number, rConstNS, fConstNS, rConst, fConst, iWin(rConst, fConst, 50*time.Millisecond), []Earlier{changed}, nil)), rConstNS, fConstNS),
			RefusalPick, "mock-97")

		// 5. Changed coarse place with an unstated round-F view (ServedChanged).
		// Changed coarse place with an unstated view: before() already excludes
		// fUnstated (ending RefusalUnknown via untold); coarsePick's !fUnstated
		// guard is exercised on the late-place path.
		mkChangedRaw := func(mock, body string) Raw {
			return RawOf(&models.Mock{
				Name: mock, Kind: models.HTTP, Spec: models.MockSpec{
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://api.local/info"},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json"}, Body: body},
					ReqTimestampMock: rAt.Add(-2 * time.Second), ResTimestampMock: rAt.Add(-time.Second),
				},
			}, true)
		}
		unstatedChanged := mkChangedRaw("mock-98", `{"d":"2026-11-30"}`).ServedAs(1).
			ServedChanged(mkChangedRaw("mock-98", `{"d":"`+dayStr+`"}`))
		oRefused(t, "changed coarse place with unstated view",
			oWord(t, Decide(iCall(p, Number, rNS, fNS, rAt, fAt, win, nil, []Raw{unstatedChanged})), rNS, fNS),
			RefusalUnknown, "mock-98")
	})

	t.Run("guard: server-test window with Began set does not use sinceBegin for coarsePick", func(t *testing.T) {
		const p = "body.cmd.filter.name"
		rName, fName := "item-"+rNS, "item-"+fNS
		ans := earlierAns("mock-99", "body.stamp", topHourSec, topHourSec, rAt.Add(-200*time.Millisecond), true)
		rCallAt, fCallAt := rAt.Add(800*time.Millisecond), fAt.Add(1400*time.Millisecond)
		wSince := &Window{
			Rec: Span{From: rCallAt.Add(-50 * time.Millisecond), To: rCallAt, Began: rAt.Add(-5 * time.Second)},
			F:   Span{From: fCallAt.Add(-50 * time.Millisecond), To: fCallAt, Began: fAt.Add(-5 * time.Second)},
		}
		// Default oDrifts() has clientTests == false (server test), so windowRead
		// does not consult sinceBegin and coarsePick stays false.
		inServer := iCall(p, String, rName, fName, rCallAt, fCallAt, wSince, []Earlier{ans}, nil)
		oRefused(t, "server-test window with Began beside whole-hour answer",
			oWord(t, Decide(inServer), rNS, fNS), RefusalPick, "mock-99")
	})

	t.Run("typed instant: coarser date does not hold typed instant; equal-resolution hold stays RefusalPick", func(t *testing.T) {
		const p = "body.docs.msgs.0.createdAt"
		// Decoder-typed instants (Type == Instant) are not matched by cutsEach's
		// finer-than-held rule (!m.typed), so a 24h UTC date is not a hold at all
		// and the typed instant learns Clock directly without coarsePick.
		ansDay := earlierAns("mock-100", "body.day", dayStr, dayStr, rAt.Add(-200*time.Millisecond), true)
		inTypedDay := iCall(p, Instant, rISO, fISO, rAt, fAt, win, []Earlier{ansDay}, nil)
		iClock(t, "decoder-typed Instant beside 24h UTC date", oWord(t, Decide(inTypedDay), rISO, fISO))

		// Equal-resolution hold on a decoder-typed instant still refuses RefusalPick.
		ansExact := earlierAns("mock-101", "body.exact", fISO, fISO, rAt.Add(-200*time.Millisecond), true)
		inTypedExact := iCall(p, Instant, rISO, fISO, rAt, fAt, win, []Earlier{ansExact}, nil)
		oRefused(t, "decoder-typed Instant beside exact timestamp", oWord(t, Decide(inTypedExact), rISO, fISO), RefusalPick, "mock-101")
	})
}

func TestSubSecondVarying(t *testing.T) {
	sec := int64(time.Second)
	m := func(at int64) *moment { return &moment{key: instantKey{at: at}, res: time.Nanosecond} }
	base := int64(1796313600) * sec
	for _, tc := range []struct {
		name string
		c    changedInstant
		want bool
	}{
		{"nil rm", changedInstant{lm: m(base + 105)}, false},
		{"nil lm", changedInstant{rm: m(base + 175)}, false},
		{"both nil", changedInstant{}, false},
		{"rm zero sub-second", changedInstant{rm: m(base), lm: m(base + 117*sec + 105)}, false},
		{"lm zero sub-second", changedInstant{rm: m(base + 175), lm: m(base + 117*sec)}, false},
		{"equal non-zero sub-second", changedInstant{rm: m(base + 500), lm: m(base + 117*sec + 500)}, false},
		{"differing non-zero sub-second", changedInstant{rm: m(base + 175339029), lm: m(base + 117*sec + 105775420)}, true},
		{"differing non-zero sub-second (R remainder < F remainder)", changedInstant{rm: m(base + 105775420), lm: m(base + 117*sec + 175339029)}, true},
		{"negative and positive with equal normalized sub-second (.500)", changedInstant{rm: m(-500_000_000), lm: m(500_000_000)}, false},
		{"negative with differing normalized sub-second (.750 vs .500)", changedInstant{rm: m(-1_250_000_000), lm: m(-2_500_000_000)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := subSecondVarying(tc.c); got != tc.want {
				t.Fatalf("subSecondVarying(%s) = %v; want %v", tc.name, got, tc.want)
			}
		})
	}
}

// TestClockPickChangedPlaceSendAndClientSinceBeginStayConflict verifies that an
// in-scope place before the call holding R's exact fine value stays
// RefusalConflict beside a coarser stamp (24h date or whole-hour HTTP Date)
// across changed answers, changed sends, time-default look-backs, and client
// tests whose read falls in the window since the test began.
func TestClockPickChangedPlaceSendAndClientSinceBeginStayConflict(t *testing.T) {
	rBase := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)
	rAt := rBase.Add(175339029 * time.Nanosecond)
	fAt := rBase.Add(117*time.Second + 105775420*time.Nanosecond)
	rNS := strconv.FormatInt(rAt.UnixNano(), 10)
	fNS := strconv.FormatInt(fAt.UnixNano(), 10)
	xNS := strconv.FormatInt(rAt.Add(37123457*time.Nanosecond).UnixNano(), 10)
	dayStamp := rBase.Format("2006-01-02")
	hourStamp := rBase.Format("Mon, 02 Jan 2006 15:04:05 GMT")
	win := iWin(rAt, fAt, 50*time.Millisecond)
	at := rAt.Add(-200 * time.Millisecond)

	mkMock := func(mock, body string, reqAt, resAt time.Time) *models.Mock {
		return &models.Mock{Name: mock, Kind: models.HTTP, Spec: models.MockSpec{
			HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://api.local/info"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json"}, Body: body},
			ReqTimestampMock: reqAt, ResTimestampMock: resAt,
		}}
	}
	mkRaw := func(mock, recBody, liveBody string, reqAt, resAt time.Time) Raw {
		return RawOf(mkMock(mock, recBody, reqAt, resAt), true).ServedAs(1).ServedLive(RawOf(mkMock(mock, liveBody, reqAt, resAt), true))
	}
	ans := func(mock, rec, live string) Earlier {
		return Earlier{
			Mock: mock, At: at, Own: true, Payload: oPayload(mock, at),
			Seen: []Seen{{Side: Response, Leaf: oText("body.note", rec), Live: live}},
		}
	}
	send := func(mock, rec, live string) Earlier { return iSent(mock, at, "body.note", String, rec, live) }
	in := func(e []Earlier, r []Raw) Input { return iCall("body.at", Number, rNS, fNS, rAt, fAt, win, e, r) }

	a, b := rAt.Add(-3*time.Second), rAt.Add(-2900*time.Millisecond)
	for _, tc := range []struct {
		name, mock string
		e          []Earlier
		r          []Raw
	}{
		{"control: answer changed to a third value", "mock-72", []Earlier{ans("mock-72", "x "+rNS, "x "+xNS)}, nil},
		{"answer changed to a third value beside a 24h date", "mock-72", []Earlier{ans("mock-72", dayStamp+" "+rNS, dayStamp+" "+xNS)}, nil},
		{"answer changed to a third value beside a whole-hour Date", "mock-72", []Earlier{ans("mock-72", hourStamp+" "+rNS, hourStamp+" "+xNS)}, nil},
		{"answer changed to the 24h date alone", "mock-73", []Earlier{ans("mock-73", dayStamp+" "+rNS, dayStamp)}, nil},
		{"raw answer changed to a third value beside a 24h date", "mock-61", nil, []Raw{mkRaw("mock-61", `{"t":`+rNS+`,"day":"`+dayStamp+`"}`, `{"t":`+xNS+`,"day":"`+dayStamp+`"}`, a, b)}},
		{"control: send changed to a third value", "mock-70", []Earlier{send("mock-70", "x "+rNS, "x "+xNS)}, nil},
		{"send changed to a third value beside a 24h date", "mock-70", []Earlier{send("mock-70", dayStamp+" "+rNS, dayStamp+" "+xNS)}, nil},
		{"send changed to the whole-hour Date alone", "mock-71", []Earlier{send("mock-71", hourStamp+" "+rNS, hourStamp)}, nil},
	} {
		oRefused(t, tc.name, oWord(t, Decide(in(tc.e, tc.r)), rNS, fNS), RefusalConflict, tc.mock)
	}

	// Time-default look-back with real clock reading: changed answer and
	// changed send beside a 24h date must stay RefusalConflict.
	lrAt := rBase.Add(10*time.Minute + 300*time.Millisecond)
	lfAt := rBase.Add(50*time.Minute + 800*time.Millisecond)
	lr := strconv.FormatInt(lrAt.Add(-2*time.Second-5*time.Millisecond-123456*time.Nanosecond).UnixNano(), 10)
	lf := strconv.FormatInt(lfAt.Add(-2*time.Second-7*time.Millisecond-654321*time.Nanosecond).UnixNano(), 10)
	lx := strconv.FormatInt(lrAt.Add(-2*time.Second+31*time.Millisecond).UnixNano(), 10)
	lat := lrAt.Add(-2900 * time.Millisecond)
	for _, tc := range []struct {
		name, mock string
		e          Earlier
	}{
		{"time default look-back, answer changed beside a date", "mock-72", Earlier{Mock: "mock-72", At: lat, Own: true, Payload: oPayload("mock-72", lat), Seen: []Seen{{Side: Response, Leaf: oText("body.note", dayStamp+" "+lr), Live: dayStamp + " " + lx}}}},
		{"time default look-back, send changed beside a date", "mock-70", iSent("mock-70", lat, "body.note", String, dayStamp+" "+lr, dayStamp+" "+lx)},
	} {
		lb := iCall("body.filter.dirtyAt.$lte", Number, lr, lf, lrAt, lfAt, iWin(lrAt, lfAt, 2500*time.Millisecond), []Earlier{tc.e}, nil)
		lb.TimeForm = true
		oRefused(t, tc.name, oWord(t, Decide(lb), lr, lf), RefusalConflict, tc.mock)
	}

	// Client test whose value falls outside the call's own window but inside the
	// window since the test began (sinceBegin): unchanged raw or answer holding
	// exact R beside a coarser stamp must stay RefusalConflict.
	cR, cF := rAt.Add(800*time.Millisecond), fAt.Add(1400*time.Millisecond)
	wSince := &Window{
		Rec: Span{From: cR.Add(-50 * time.Millisecond), To: cR, Began: rAt.Add(-5 * time.Second)},
		F:   Span{From: cF.Add(-50 * time.Millisecond), To: cF, Began: fAt.Add(-5 * time.Second)},
	}
	ca, cb := cR.Add(-3*time.Second), cR.Add(-2900*time.Millisecond)
	cat := cR.Add(-200 * time.Millisecond)
	for _, tc := range []struct {
		name, mock string
		e          []Earlier
		r          []Raw
	}{
		{"client test since begin, control: raw exact R", "mock-60", nil, []Raw{mkRaw("mock-60", `{"t":`+rNS+`}`, `{"t":`+rNS+`}`, ca, cb)}},
		{"client test since begin, raw exact R beside a 24h date", "mock-60", nil, []Raw{mkRaw("mock-60", `{"t":`+rNS+`,"day":"`+dayStamp+`"}`, `{"t":`+rNS+`,"day":"`+dayStamp+`"}`, ca, cb)}},
		{"client test since begin, answer exact R beside a whole-hour Date", "mock-50", []Earlier{{Mock: "mock-50", At: cat, Own: true, Payload: oPayload("mock-50", cat), Seen: []Seen{{Side: Response, Leaf: oText("body.note", hourStamp+" "+rNS), Live: hourStamp + " " + rNS}}}}, nil},
	} {
		ci := iCall("body.at", Number, rNS, fNS, cR, cF, wSince, tc.e, tc.r)
		ci.Drifts = oClientDrifts()
		oRefused(t, tc.name, oWord(t, Decide(ci), rNS, fNS), RefusalConflict, tc.mock)
	}
}
