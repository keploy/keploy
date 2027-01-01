package manager

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func perTestMongoReadMockAt(id string, reqAt time.Time) *models.Mock {
	reqSec := fmt.Sprintf(`{ SectionSingle msg: {"find":"items","filter":{"_id":"%s"},"$db":"app"} }`, id)
	respSec := fmt.Sprintf(`{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"%s"}],"id":0,"ns":"app.items"},"ok":1.0} }`, id)
	return &models.Mock{
		Version:      models.GetVersion(),
		Kind:         models.Mongo,
		Name:         "mocks",
		ConnectionID: "mongo-1",
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"destAddr":  "mongo:27017",
				"operation": "find",
			},
			MongoRequests: []models.MongoRequest{{
				Message: &models.MongoOpMessage{Sections: []string{reqSec}},
			}},
			MongoResponses: []models.MongoResponse{{
				Message: &models.MongoOpMessage{Sections: []string{respSec}},
			}},
			ReqTimestampMock: reqAt,
			ResTimestampMock: reqAt.Add(2 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
}

func TestNoteDiscardedWindowLongSpans(t *testing.T) {
	t.Run("duplicate_12s_1000_mongo_reads_with_normal_traffic", func(t *testing.T) {
		base := time.Now().Round(0)
		curNow := base
		m, out, dropped := newPrimedDiscardedTestMgr(t, base)
		m.clock = func() time.Time { return curNow }

		dStart := base.Add(-30 * time.Second)
		dEnd := dStart.Add(12 * time.Second)
		dWin := m.OpenWindow(dStart, nil)

		const totalReads = 1000
		fastIdx := 0
		for i := 0; i < totalReads; i++ {
			at := dStart.Add(10*time.Millisecond + time.Duration(i)*11*time.Millisecond)
			m.AddMock(perTestMongoReadMockAt(fmt.Sprintf("dup12s-%04d", i), at))
			if at.Sub(dStart) >= time.Duration(fastIdx+1)*500*time.Millisecond {
				fastIdx++
				curNow = at.Add(10 * time.Millisecond)
				m.ResolveRange(at, curNow, fmt.Sprintf("fast-%d", fastIdx), true, false)
				drainMockChan(out)
			}
		}

		// Discard the completed 12 s request: record its span before closing its window.
		curNow = dEnd
		m.NoteDiscardedWindow(dStart, dEnd)
		dWin.Close()
		drainMockChan(out)
		if got := dropped.Load(); got != 0 {
			t.Fatalf("OnDrop at 12 s duplicate win.Close() = %d, want 0", got)
		}

		// Advance well past StaleHorizon after dEnd so trailing buffered mocks age out.
		for step := 1; step <= 10; step++ {
			fStart := dEnd.Add(time.Duration(step) * time.Second)
			curNow = fStart.Add(10 * time.Millisecond)
			m.ResolveRange(fStart, curNow, fmt.Sprintf("after-%d", step), true, false)
			drainMockChan(out)
		}
		if got := dropped.Load(); got != 0 {
			t.Fatalf("OnDrop after trailing stale sweep of 12 s duplicate = %d, want 0", got)
		}
	})

	t.Run("oversized_over_5mb_12s_discarded", func(t *testing.T) {
		base := time.Now().Round(0)
		curNow := base
		m, out, dropped := newPrimedDiscardedTestMgr(t, base)
		m.clock = func() time.Time { return curNow }

		dStart := base.Add(-30 * time.Second)
		dEnd := dStart.Add(12 * time.Second)
		dWin := m.OpenWindow(dStart, nil)

		// Simulate a 12 s exchange discarded because its body exceeded MaxTestCaseSize (5 MiB).
		const totalReads = 690
		for i := 0; i < totalReads; i++ {
			at := dStart.Add(10*time.Millisecond + time.Duration(i)*16*time.Millisecond)
			m.AddMock(perTestMongoReadMockAt(fmt.Sprintf("over5mb-%04d", i), at))
			if i%35 == 0 {
				curNow = at.Add(10 * time.Millisecond)
				m.ResolveRange(at, curNow, fmt.Sprintf("fast-over-%d", i), true, false)
				drainMockChan(out)
			}
		}

		curNow = dEnd
		m.NoteDiscardedWindow(dStart, dEnd)
		dWin.Close()
		curNow = dEnd.Add(10 * time.Second)
		m.ResolveRange(curNow.Add(-10*time.Millisecond), curNow, "sweep-over", true, false)
		drainMockChan(out)
		if got := dropped.Load(); got != 0 {
			t.Fatalf("oversized 12 s discarded exchange fired OnDrop = %d, want 0", got)
		}
	})

	t.Run("grpc_duplicate_12s", func(t *testing.T) {
		base := time.Now().Round(0)
		curNow := base
		m, out, dropped := newPrimedDiscardedTestMgr(t, base)
		m.clock = func() time.Time { return curNow }

		dStart := base.Add(-30 * time.Second)
		dEnd := dStart.Add(12 * time.Second)
		dWin := m.OpenWindow(dStart, nil)

		for i := 0; i < 200; i++ {
			at := dStart.Add(20*time.Millisecond + time.Duration(i)*50*time.Millisecond)
			mk := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.GRPC_EXPORT,
				Name:    "mocks",
				Spec: models.MockSpec{
					GRPCReq:          &models.GrpcReq{Body: models.GrpcLengthPrefixedMessage{DecodedData: fmt.Sprintf("req-%d", i)}},
					GRPCResp:         &models.GrpcResp{Body: models.GrpcLengthPrefixedMessage{DecodedData: "ok"}},
					ReqTimestampMock: at,
					ResTimestampMock: at.Add(3 * time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
			}
			m.AddMock(mk)
			if i%20 == 0 {
				curNow = at.Add(10 * time.Millisecond)
				m.ResolveRange(at, curNow, fmt.Sprintf("grpc-fast-%d", i), true, false)
				drainMockChan(out)
			}
		}

		curNow = dEnd
		m.NoteDiscardedWindow(dStart, dEnd)
		dWin.Close()
		curNow = dEnd.Add(10 * time.Second)
		m.ResolveRange(curNow.Add(-10*time.Millisecond), curNow, "grpc-sweep", true, false)
		drainMockChan(out)
		if got := dropped.Load(); got != 0 {
			t.Fatalf("gRPC 12 s duplicate fired OnDrop = %d, want 0", got)
		}
	})

	t.Run("kept_12s_overlapping_discarded_12s_both_orders", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			keptFirst    bool
			keptStartOff time.Duration
			dupStartOff  time.Duration
		}{
			{name: "discarded_starts_first_kept_ends_later", keptFirst: false, dupStartOff: 0, keptStartOff: 3 * time.Second},
			{name: "kept_starts_first_discarded_ends_later", keptFirst: true, keptStartOff: 0, dupStartOff: 3 * time.Second},
		} {
			t.Run(tc.name, func(t *testing.T) {
				base := time.Now().Round(0)
				curNow := base
				m, out, dropped := newPrimedDiscardedTestMgr(t, base)
				m.clock = func() time.Time { return curNow }
				maps := make(chan models.TestMockMapping, 4096)
				m.SetMappingChannel(context.Background(), maps)

				t0 := base.Add(-40 * time.Second)
				kStart := t0.Add(tc.keptStartOff)
				kEnd := kStart.Add(12 * time.Second)
				dStart := t0.Add(tc.dupStartOff)
				dEnd := dStart.Add(12 * time.Second)

				var kWin, dWin *Window
				if tc.keptFirst {
					kWin = m.OpenWindow(kStart, nil)
					dWin = m.OpenWindow(dStart, nil)
				} else {
					dWin = m.OpenWindow(dStart, nil)
					kWin = m.OpenWindow(kStart, nil)
				}

				const keptCalls = 120
				wantKept := make(map[*models.Mock]bool, keptCalls)
				for i := 0; i < keptCalls; i++ {
					at := kStart.Add(50*time.Millisecond + time.Duration(i)*95*time.Millisecond)
					mk := perTestWriteMockAt(at, fmt.Sprintf("http://kept/%d", i))
					wantKept[mk] = true
					m.AddMock(mk)
				}
				// Add calls unique to the discarded span (non-overlapping portion).
				for i := 0; i < 40; i++ {
					var at time.Time
					if tc.keptFirst {
						at = kEnd.Add(50*time.Millisecond + time.Duration(i)*50*time.Millisecond)
					} else {
						at = dStart.Add(50*time.Millisecond + time.Duration(i)*50*time.Millisecond)
					}
					m.AddMock(perTestWriteMockAt(at, fmt.Sprintf("http://dup-only/%d", i)))
				}

				// Run normal fast traffic at +9s so early mocks move into hold.
				mid := t0.Add(10 * time.Second)
				curNow = mid.Add(10 * time.Millisecond)
				m.ResolveRange(mid, curNow, "mid-fast", true, false)

				delivered := map[*models.Mock]bool{}
				collectOut := func() {
					for mk := range drainMockChan(out) {
						delivered[mk] = true
					}
				}
				collectOut()

				if tc.keptFirst {
					curNow = kEnd
					if !m.ResolveKeptIfOpen(kWin, kStart, kEnd, "kept-12s", true) {
						t.Fatal("ResolveKeptIfOpen returned false for kept 12 s request")
					}
					collectOut()
					curNow = dEnd
					m.NoteDiscardedWindow(dStart, dEnd)
					dWin.Close()
					collectOut()
				} else {
					curNow = dEnd
					m.NoteDiscardedWindow(dStart, dEnd)
					dWin.Close()
					collectOut()
					curNow = kEnd
					if !m.ResolveKeptIfOpen(kWin, kStart, kEnd, "kept-12s", true) {
						t.Fatal("ResolveKeptIfOpen returned false for kept 12 s request")
					}
					collectOut()
				}

				// Age out any trailing mocks past StaleHorizon.
				curNow = t0.Add(30 * time.Second)
				m.ResolveRange(curNow.Add(-10*time.Millisecond), curNow, "post-sweep", true, false)
				collectOut()

				if got := dropped.Load(); got != 0 {
					t.Fatalf("overlapping kept/discarded 12 s requests fired OnDrop = %d, want 0", got)
				}
				for mk := range wantKept {
					if !delivered[mk] {
						t.Fatalf("kept 12 s mock %s at %v was NOT delivered", mk.Spec.HTTPReq.URL, mk.Spec.ReqTimestampMock)
					}
				}
				mappedCount := 0
				for {
					select {
					case mp := <-maps:
						if mp.TestName == "kept-12s" {
							mappedCount += len(mp.MockIDs)
						}
					default:
						goto doneMaps
					}
				}
			doneMaps:
				if mappedCount < keptCalls {
					t.Fatalf("kept-12s mapped %d mocks, want >= %d", mappedCount, keptCalls)
				}
			})
		}
	})

	t.Run("background_call_overlapping_discarded_span_kept_as_background", func(t *testing.T) {
		base := time.Now().Round(0)
		curNow := base
		m, out, _ := newPrimedDiscardedTestMgr(t, base)
		m.clock = func() time.Time { return curNow }

		dStart := base.Add(-40 * time.Second)
		dEnd := dStart.Add(12 * time.Second)

		var rescuedMu sync.Mutex
		var rescued []*models.Mock
		var lostOther atomic.Int64
		// Mirror downstream background rescue: a call that started before or
		// ended after every ingress request (here D=[dStart, dEnd]) belongs to
		// nobody and is rescued as a background mock rather than counted lost.
		m.OnDrop(func(mk *models.Mock) {
			req, res := mk.Spec.ReqTimestampMock, mk.Spec.ResTimestampMock
			containedByD := !req.Before(dStart) && !res.After(dEnd)
			if !containedByD {
				cp := *mk
				cp.OutsideRequests = true
				rescuedMu.Lock()
				rescued = append(rescued, &cp)
				rescuedMu.Unlock()
				return
			}
			lostOther.Add(1)
		})

		dWin := m.OpenWindow(dStart, nil)
		// Call belonging to the discarded 12 s request (contained within [dStart, dEnd]).
		ownedByDup := perTestWriteMockAt(dStart.Add(2*time.Second), "http://db/dup-owned")
		// Background call starting inside the discarded span and ending after dEnd.
		bgStartInsideEndAfter := perTestWriteMockAt(dStart.Add(8*time.Second), "http://bg/long-poll-outlives")
		bgStartInsideEndAfter.Spec.ResTimestampMock = dEnd.Add(3 * time.Second)
		// Background call starting before dStart and ending inside the discarded span.
		bgStartBeforeEndInside := perTestWriteMockAt(dStart.Add(-2*time.Second), "http://bg/predates-dup")
		bgStartBeforeEndInside.Spec.ResTimestampMock = dStart.Add(3 * time.Second)
		// Background call spanning across the entire discarded span.
		bgSpansAcross := perTestWriteMockAt(dStart.Add(-1*time.Second), "http://bg/spans-across")
		bgSpansAcross.Spec.ResTimestampMock = dEnd.Add(4 * time.Second)

		for _, mk := range []*models.Mock{ownedByDup, bgStartInsideEndAfter, bgStartBeforeEndInside, bgSpansAcross} {
			m.AddMock(mk)
		}

		// Mid-request traffic ages the early mocks past StaleHorizon while dWin is open.
		curNow = dStart.Add(10 * time.Second)
		m.ResolveRange(curNow.Add(-10*time.Millisecond), curNow, "mid", true, false)
		drainMockChan(out)

		// Discard the 12 s request and close its window.
		curNow = dEnd
		m.NoteDiscardedWindow(dStart, dEnd)
		dWin.Close()

		// Sweep past StaleHorizon after dEnd so bgStartInsideEndAfter also expires.
		curNow = dEnd.Add(10 * time.Second)
		m.ResolveRange(curNow.Add(-10*time.Millisecond), curNow, "sweep", true, false)
		drainMockChan(out)

		if got := lostOther.Load(); got != 0 {
			t.Fatalf("discarded request's own call fired OnDrop = %d, want 0", got)
		}
		rescuedMu.Lock()
		defer rescuedMu.Unlock()
		gotURLs := map[string]bool{}
		for _, mk := range rescued {
			if !mk.OutsideRequests {
				t.Fatalf("rescued background mock %s missing OutsideRequests=true", mk.Spec.HTTPReq.URL)
			}
			gotURLs[mk.Spec.HTTPReq.URL] = true
		}
		for _, want := range []string{
			"http://bg/long-poll-outlives",
			"http://bg/predates-dup",
			"http://bg/spans-across",
		} {
			if !gotURLs[want] {
				t.Fatalf("background call %q was silently dropped instead of rescued (rescued=%v)", want, gotURLs)
			}
		}
	})

	t.Run("ten_thousand_discarded_spans_bounded_and_unbridged", func(t *testing.T) {
		base := time.Now().Round(0)
		m, out, dropped := newPrimedDiscardedTestMgr(t, base)

		const total = 10000
		// 10,000 disjoint 12 s discarded spans separated by 3 s gaps.
		start := base.Add(-time.Duration(total*15+60) * time.Second)
		for i := 0; i < total; i++ {
			s := start.Add(time.Duration(i*15) * time.Second)
			m.NoteDiscardedWindow(s, s.Add(12*time.Second))
		}
		if got := m.discarded.count(); got > maxDiscardedSpans || got == 0 {
			t.Fatalf("discarded span count after %d inserts = %d, want in (0, %d]", total, got, maxDiscardedSpans)
		}

		// Oldest span was evicted fail-safe -> OnDrop fires.
		oldestMid := start.Add(6 * time.Second)
		if m.discarded.contains(oldestMid) {
			t.Fatal("oldest of 10,000 discarded spans was not evicted")
		}
		// Newest 12 s span is retained -> OnDrop deferred.
		newestStart := start.Add(time.Duration((total-1)*15) * time.Second)
		prevStart := start.Add(time.Duration((total-2)*15) * time.Second)

		mOldest := perTestWriteMockAt(oldestMid, "http://db/oldest-evicted")
		mNewest := perTestWriteMockAt(newestStart.Add(6*time.Second), "http://db/newest-kept")
		// Gap between prevStart+12s and newestStart is 3 s: must NEVER be bridged.
		mInGap := perTestWriteMockAt(prevStart.Add(13*time.Second), "http://db/in-gap")
		for _, mk := range []*models.Mock{mOldest, mNewest, mInGap} {
			m.AddMock(mk)
		}

		m.ResolveRange(base.Add(-10*time.Millisecond), base, "sweep-10k", true, false)
		drainMockChan(out)
		if got := dropped.Load(); got != 2 {
			t.Fatalf("OnDrop after 10,000 spans = %d, want 2 (oldest evicted + unbridged gap; newest 12 s deferred)", got)
		}
	})

	t.Run("real_loss_outside_discarded_span_and_recording_end_clears_spans", func(t *testing.T) {
		base := time.Now().Round(0)
		m, out, dropped := newPrimedDiscardedTestMgr(t, base)

		dStart := base.Add(-40 * time.Second)
		dEnd := dStart.Add(12 * time.Second)
		m.NoteDiscardedWindow(dStart, dEnd)
		if got := m.discarded.count(); got != 1 {
			t.Fatalf("discarded count = %d, want 1", got)
		}

		// Real losses outside [dStart, dEnd] must stay counted.
		mBefore := perTestWriteMockAt(dStart.Add(-5*time.Millisecond), "http://db/loss-before")
		mAfter := perTestWriteMockAt(dEnd.Add(5*time.Millisecond), "http://db/loss-after")
		mInside := perTestWriteMockAt(dStart.Add(6*time.Second), "http://db/discarded-inside")
		for _, mk := range []*models.Mock{mBefore, mInside, mAfter} {
			m.AddMock(mk)
		}
		m.ResolveRange(base.Add(-10*time.Millisecond), base, "sweep-outside", true, false)
		drainMockChan(out)
		if got := dropped.Load(); got != 2 {
			t.Fatalf("real loss outside discarded span OnDrop = %d, want 2", got)
		}

		// Recording end (EndStoppedRecording) must clear discarded spans so they
		// never outlive the recording.
		m.NoteStop(base)
		m.EndStoppedRecording()
		if got := m.discarded.count(); got != 0 {
			t.Fatalf("discarded span count after EndStoppedRecording = %d, want 0", got)
		}
	})

	t.Run("late_kept_overlapping_12s_discarded_still_fails_closed", func(t *testing.T) {
		base := time.Now().Round(0)
		curNow := base
		m, out, dropped := newPrimedDiscardedTestMgr(t, base)
		m.clock = func() time.Time { return curNow }

		dStart := base.Add(-40 * time.Second)
		dEnd := dStart.Add(12 * time.Second)
		dWin := m.OpenWindow(dStart, nil)
		kMock := perTestWriteMockAt(dStart.Add(3*time.Second), "http://db/late-kept-call")
		m.AddMock(kMock)

		// Age past StaleHorizon while dWin is open, then discard dWin.
		curNow = dStart.Add(11 * time.Second)
		m.ResolveRange(curNow.Add(-10*time.Millisecond), curNow, "mid-sweep", true, false)
		drainMockChan(out)
		curNow = dEnd
		m.NoteDiscardedWindow(dStart, dEnd)
		dWin.Close()
		if got := dropped.Load(); got != 0 {
			t.Fatalf("OnDrop before late kept arrives = %d, want 0 (deferred)", got)
		}

		// When a late-registered kept test overlapping the cut mock attempts to
		// send, cutLost must refuse it fail-closed and fire the deferred OnDrop.
		if sent := m.SendingTestCase("late-kept-12s", dStart.Add(3*time.Second), dEnd.Add(2*time.Second)); sent {
			t.Fatal("SendingTestCase returned true for late kept test overlapping cut mock in 12 s discarded span")
		}
		if got := dropped.Load(); got != 1 {
			t.Fatalf("OnDrop after SendingTestCase hit 12 s deferred cut = %d, want 1", got)
		}
	})

	t.Run("short_duplicates_with_post_response_work_zero_ondrop", func(t *testing.T) {
		base := time.Now().Round(0)
		curNow := base
		m, out, dropped := newPrimedDiscardedTestMgr(t, base)
		m.clock = func() time.Time { return curNow }

		// 200 short (50 ms <= StaleHorizon) duplicates where each handler starts
		// an async DB/audit call inside [req, resp] that finishes 20 ms after
		// resp. Short discarded spans preserve request-time matching (0 OnDrop).
		start := base.Add(-40 * time.Second)
		const count = 200
		for i := 0; i < count; i++ {
			dReq := start.Add(time.Duration(i) * 100 * time.Millisecond)
			dRes := dReq.Add(50 * time.Millisecond)
			m.NoteDiscardedWindow(dReq, dRes)
			postRespCall := perTestWriteMockAt(dReq.Add(40*time.Millisecond), fmt.Sprintf("http://audit/async-%d", i))
			postRespCall.Spec.ResTimestampMock = dRes.Add(20 * time.Millisecond)
			m.AddMock(postRespCall)
		}

		curNow = base
		m.ResolveRange(base.Add(-10*time.Millisecond), base, "sweep-short-post-resp", true, false)
		drainMockChan(out)
		if got := dropped.Load(); got != 0 {
			t.Fatalf("200 short duplicates with post-response work fired OnDrop = %d, want 0", got)
		}
	})

	t.Run("overlapping_long_discards_never_hide_background_long_poll", func(t *testing.T) {
		base := time.Now().Round(0)
		curNow := base
		m, out, _ := newPrimedDiscardedTestMgr(t, base)
		m.clock = func() time.Time { return curNow }

		t0 := base.Add(-60 * time.Second)
		d1Start, d1End := t0, t0.Add(12*time.Second)
		d2Start, d2End := t0.Add(10*time.Second), t0.Add(22*time.Second)

		var droppedMu sync.Mutex
		var droppedURLs []string
		m.OnDrop(func(mk *models.Mock) {
			droppedMu.Lock()
			if mk != nil && mk.Spec.HTTPReq != nil {
				droppedURLs = append(droppedURLs, mk.Spec.HTTPReq.URL)
			}
			droppedMu.Unlock()
		})

		d1Win := m.OpenWindow(d1Start, nil)
		d2Win := m.OpenWindow(d2Start, nil)

		// Calls owned by D1 and D2 individually must be deferred.
		mD1 := perTestWriteMockAt(t0.Add(1*time.Second), "http://db/d1-own")
		mD1.Spec.ResTimestampMock = t0.Add(11 * time.Second)
		mD2 := perTestWriteMockAt(t0.Add(11*time.Second), "http://db/d2-own")
		mD2.Spec.ResTimestampMock = t0.Add(21 * time.Second)
		// A 20 s background queue long poll [1s, 21s] spans across both D1 and D2
		// without being contained in either individual request: overlapping long
		// discards must NOT merge into [0, 22s] and hide it.
		mPoll := perTestWriteMockAt(t0.Add(1*time.Second), "http://queue/long-poll-20s")
		mPoll.Spec.ResTimestampMock = t0.Add(21 * time.Second)

		for _, mk := range []*models.Mock{mD1, mD2, mPoll} {
			m.AddMock(mk)
		}

		// Mid-flight traffic holds early mocks while windows are open.
		curNow = t0.Add(11 * time.Second)
		m.ResolveRange(curNow.Add(-10*time.Millisecond), curNow, "mid-overlap", true, false)
		drainMockChan(out)

		// Close both overlapping long discards.
		curNow = d1End
		m.NoteDiscardedWindow(d1Start, d1End)
		d1Win.Close()
		curNow = d2End
		m.NoteDiscardedWindow(d2Start, d2End)
		d2Win.Close()

		// Sweep past StaleHorizon after d2End.
		curNow = t0.Add(35 * time.Second)
		m.ResolveRange(curNow.Add(-10*time.Millisecond), curNow, "post-overlap", true, false)
		drainMockChan(out)

		droppedMu.Lock()
		defer droppedMu.Unlock()
		if len(droppedURLs) != 1 || droppedURLs[0] != "http://queue/long-poll-20s" {
			t.Fatalf("overlapping long discards OnDrop URLs = %v, want [http://queue/long-poll-20s]", droppedURLs)
		}
	})
}
