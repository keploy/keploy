package integrations

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

func TestOutsideChangedCall_BetweenTestsOwnFitNeverStealsOther(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "t1", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
	})

	streamAll := func(cands []*models.Mock) func(add func(*models.Mock)) error {
		return func(add func(*models.Mock)) error {
			for _, m := range cands {
				add(m)
			}
			return nil
		}
	}

	phases := []struct {
		name   string
		seq    int
		offset time.Duration
	}{
		{name: "app_start", seq: 0, offset: 2 * time.Second},
		{name: "gap", seq: models.RunEnd(0), offset: 17 * time.Second},
	}

	for _, ph := range phases {
		ph := ph
		t.Run(ph.name, func(t *testing.T) {
			t.Run("a_api_api_billing_marked_field", func(t *testing.T) {
				dbSlice := newStubOutsideWriteDB(sched, ph.seq, true, true)
				dbStream := newStubOutsideWriteDB(sched, ph.seq, true, true)
				mAPI := makeKindDataMock("reg-api", base.Add(ph.offset), `{"lease":"api-1"}`)
				mBilling := makeKindDataMock("reg-billing", base.Add(ph.offset+time.Second), `{"lease":"billing-1"}`)
				cohort := []*models.Mock{mAPI, mBilling}
				diffs := []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent, MarkedOrMasked: true}}

				reqAPI := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   "http2:POST:/register:" + ph.name + ":marked",
					AnswerKind: OutsideAnswerKindHTTP2,
					Diffs:      diffs,
					MockOf:     func(m *models.Mock) *models.Mock { return m },
					Fits:       func(m *models.Mock) bool { return m == mAPI },
				}
				reqBilling := reqAPI
				reqBilling.Fits = func(m *models.Mock) bool { return m == mBilling }

				// Call 1: api -> Serve(reg-api).
				d1 := DecideOutsideChangedCall(dbSlice, reqAPI, cohort)
				d1S, err := DecideOutsideChangedCallStream(dbStream, reqAPI, streamAll(cohort))
				if err != nil || d1.Action != OutsidePauseServe || d1.Mock != mAPI || d1S.Action != d1.Action || d1S.Mock != d1.Mock {
					t.Fatalf("call 1 (api): want Serve(reg-api), got slice=%+v stream=%+v err=%v", d1, d1S, err)
				}
				dbSlice.markUsed(mAPI.Name)
				dbStream.markUsed(mAPI.Name)

				// Call 2: api again -> MUST NOT Serve(reg-billing); must return FallbackReleased.
				d2 := DecideOutsideChangedCall(dbSlice, reqAPI, cohort)
				d2S, err := DecideOutsideChangedCallStream(dbStream, reqAPI, streamAll(cohort))
				if err != nil || d2.Action != OutsidePauseFallbackReleased || d2.Mock != nil || d2S.Action != d2.Action {
					t.Fatalf("call 2 (api repeat): want FallbackReleased (never Serve reg-billing), got slice=%+v stream=%+v err=%v", d2, d2S, err)
				}

				// Call 3: billing -> still gets its own Serve(reg-billing).
				d3 := DecideOutsideChangedCall(dbSlice, reqBilling, cohort)
				d3S, err := DecideOutsideChangedCallStream(dbStream, reqBilling, streamAll(cohort))
				if err != nil || d3.Action != OutsidePauseServe || d3.Mock != mBilling || d3S.Action != d3.Action || d3S.Mock != d3.Mock {
					t.Fatalf("call 3 (billing): want Serve(reg-billing), got slice=%+v stream=%+v err=%v", d3, d3S, err)
				}
			})

			t.Run("b_api_api_billing_moved_time", func(t *testing.T) {
				dbSlice := newStubOutsideWriteDB(sched, ph.seq, true, true)
				dbStream := newStubOutsideWriteDB(sched, ph.seq, true, true)
				mAPI := makeKindDataMock("ts-api", base.Add(ph.offset), `{"lease":"api-1"}`)
				mBilling := makeKindDataMock("ts-billing", base.Add(ph.offset+time.Second), `{"lease":"billing-1"}`)
				cohort := []*models.Mock{mAPI, mBilling}
				diffs := []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}}

				reqAPI := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   "grpc:POST:/register:" + ph.name + ":time",
					AnswerKind: OutsideAnswerKindGRPC,
					Diffs:      diffs,
					MockOf:     func(m *models.Mock) *models.Mock { return m },
					Fits:       func(m *models.Mock) bool { return m == mAPI },
				}
				reqBilling := reqAPI
				reqBilling.Fits = func(m *models.Mock) bool { return m == mBilling }

				d1 := DecideOutsideChangedCall(dbSlice, reqAPI, cohort)
				d1S, err := DecideOutsideChangedCallStream(dbStream, reqAPI, streamAll(cohort))
				if err != nil || d1.Action != OutsidePauseServe || d1.Mock != mAPI || d1S.Action != d1.Action || d1S.Mock != d1.Mock {
					t.Fatalf("call 1 (api): want Serve(ts-api), got slice=%+v stream=%+v err=%v", d1, d1S, err)
				}
				dbSlice.markUsed(mAPI.Name)
				dbStream.markUsed(mAPI.Name)

				d2 := DecideOutsideChangedCall(dbSlice, reqAPI, cohort)
				d2S, err := DecideOutsideChangedCallStream(dbStream, reqAPI, streamAll(cohort))
				if err != nil || d2.Action != OutsidePauseFallbackReleased || d2.Mock != nil || d2S.Action != d2.Action {
					t.Fatalf("call 2 (api repeat): want FallbackReleased (never Serve ts-billing), got slice=%+v stream=%+v err=%v", d2, d2S, err)
				}

				d3 := DecideOutsideChangedCall(dbSlice, reqBilling, cohort)
				d3S, err := DecideOutsideChangedCallStream(dbStream, reqBilling, streamAll(cohort))
				if err != nil || d3.Action != OutsidePauseServe || d3.Mock != mBilling || d3S.Action != d3.Action || d3S.Mock != d3.Mock {
					t.Fatalf("call 3 (billing): want Serve(ts-billing), got slice=%+v stream=%+v err=%v", d3, d3S, err)
				}
			})

			t.Run("c_read_alpha_alpha_new_id_beta", func(t *testing.T) {
				dbSlice := newStubOutsideWriteDB(sched, ph.seq, true, true)
				dbStream := newStubOutsideWriteDB(sched, ph.seq, true, true)
				mAlpha := makeKindDataMock("rd-alpha", base.Add(ph.offset), `{"items":["alpha-data"]}`)
				mBeta := makeKindDataMock("rd-beta", base.Add(ph.offset+time.Second), `{"items":["beta-data"]}`)
				cohort := []*models.Mock{mAlpha, mBeta}
				diffs := []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}}

				reqAlpha := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   "http2:GET:/items:" + ph.name + ":read",
					AnswerKind: OutsideAnswerKindHTTP2,
					Diffs:      diffs,
					MockOf:     func(m *models.Mock) *models.Mock { return m },
					Fits:       func(m *models.Mock) bool { return m == mAlpha },
				}
				reqBeta := reqAlpha
				reqBeta.Fits = func(m *models.Mock) bool { return m == mBeta }

				// Call 1: alpha -> Serve(rd-alpha).
				d1 := DecideOutsideChangedCall(dbSlice, reqAlpha, cohort)
				d1S, err := DecideOutsideChangedCallStream(dbStream, reqAlpha, streamAll(cohort))
				if err != nil || d1.Action != OutsidePauseServe || d1.Mock != mAlpha || d1S.Action != d1.Action || d1S.Mock != d1.Mock {
					t.Fatalf("call 1 (alpha): want Serve(rd-alpha), got slice=%+v stream=%+v err=%v", d1, d1S, err)
				}
				dbSlice.markUsed(mAlpha.Name)
				dbStream.markUsed(mAlpha.Name)

				// Call 2: alpha with new id -> MUST NOT Serve(rd-beta); FallbackReleased lets released choice answer alpha.
				d2 := DecideOutsideChangedCall(dbSlice, reqAlpha, cohort)
				d2S, err := DecideOutsideChangedCallStream(dbStream, reqAlpha, streamAll(cohort))
				if err != nil || d2.Action != OutsidePauseFallbackReleased || d2.Mock != nil || d2S.Action != d2.Action {
					t.Fatalf("call 2 (alpha new id): want FallbackReleased (never Serve rd-beta), got slice=%+v stream=%+v err=%v", d2, d2S, err)
				}

				// Call 3: beta -> Serve(rd-beta).
				d3 := DecideOutsideChangedCall(dbSlice, reqBeta, cohort)
				d3S, err := DecideOutsideChangedCallStream(dbStream, reqBeta, streamAll(cohort))
				if err != nil || d3.Action != OutsidePauseServe || d3.Mock != mBeta || d3S.Action != d3.Action || d3S.Mock != d3.Mock {
					t.Fatalf("call 3 (beta): want Serve(rd-beta), got slice=%+v stream=%+v err=%v", d3, d3S, err)
				}
			})

			t.Run("d_no_fitting_recordings_preserves_rule2_and_earlier_tickoff", func(t *testing.T) {
				db := newStubOutsideWriteDB(sched, ph.seq, true, true)
				m1 := makeKindDataMock("nofit-1", base.Add(ph.offset), `{"v":1}`)
				m2 := makeKindDataMock("nofit-2", base.Add(ph.offset+time.Second), `{"v":2}`)
				cohort := []*models.Mock{m1, m2}
				req := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   "zk:write:/bare:" + ph.name,
					AnswerKind: OutsideAnswerKindZooKeeper,
					Diffs:      []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
					MockOf:     func(m *models.Mock) *models.Mock { return m },
					Fits:       func(*models.Mock) bool { return false },
				}
				d1 := DecideOutsideChangedCall(db, req, cohort)
				if d1.Action != OutsidePauseServe || d1.Mock != m1 {
					t.Fatalf("no-fit call 1: want Serve(nofit-1), got %+v", d1)
				}
				db.markUsed(m1.Name)
				d2 := DecideOutsideChangedCall(db, req, cohort)
				if d2.Action != OutsidePauseServe || d2.Mock != m2 {
					t.Fatalf("no-fit call 2: want Serve(nofit-2), got %+v", d2)
				}
				db.markUsed(m2.Name)
				d3 := DecideOutsideChangedCall(db, req, cohort)
				if d3.Action != OutsidePauseRefuse || d3.Reason != OutsidePauseRefuseAllUsed {
					t.Fatalf("no-fit call 3: want Refuse(AllUsed), got %+v", d3)
				}
			})

			t.Run("e_counter_two_behind_118_119_120_121_for_120_121_122", func(t *testing.T) {
				dbSlice := newStubOutsideWriteDB(sched, ph.seq, true, true)
				dbStream := newStubOutsideWriteDB(sched, ph.seq, true, true)
				r120 := makeKindDataMock("ctr-120", base.Add(ph.offset), `{"ack":120}`)
				r121 := makeKindDataMock("ctr-121", base.Add(ph.offset+time.Second), `{"ack":121}`)
				r122 := makeKindDataMock("ctr-122", base.Add(ph.offset+2*time.Second), `{"ack":122}`)
				cohort := []*models.Mock{r120, r121, r122}
				recNum := map[*models.Mock]int{r120: 120, r121: 121, r122: 122}
				diffs := []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}}

				servedSlice := map[string]int{}
				servedStream := map[string]int{}
				liveSeq := []int{118, 119, 120, 121}
				for idx, liveVal := range liveSeq {
					lv := liveVal
					req := OutsideChangedCallRequest[*models.Mock]{
						ShapeKey:   fmt.Sprintf("generic:ctr:%s", ph.name),
						AnswerKind: OutsideAnswerKindGeneric,
						Diffs:      diffs,
						MockOf:     func(m *models.Mock) *models.Mock { return m },
						Fits:       func(m *models.Mock) bool { return recNum[m] == lv },
					}
					d := DecideOutsideChangedCall(dbSlice, req, cohort)
					dS, err := DecideOutsideChangedCallStream(dbStream, req, streamAll(cohort))
					if err != nil || d.Action != dS.Action || d.Mock != dS.Mock {
						t.Fatalf("live %d: slice=%+v != stream=%+v err=%v", lv, d, dS, err)
					}
					if idx < 3 {
						if d.Action != OutsidePauseServe || d.Mock == nil {
							t.Fatalf("live %d (call %d): want Serve (3 of 3 answered, not fewer than today), got %+v", lv, idx+1, d)
						}
						servedSlice[d.Mock.Name]++
						servedStream[dS.Mock.Name]++
						dbSlice.markUsed(d.Mock.Name)
						dbStream.markUsed(dS.Mock.Name)
					} else {
						if d.Action != OutsidePauseRefuse || d.Reason != OutsidePauseRefuseAllUsed {
							t.Fatalf("live %d (call 4): want Refuse(AllUsed), got %+v", lv, d)
						}
					}
				}
				if len(servedSlice) != 3 {
					t.Fatalf("want 3 distinct recordings answered, got %v", servedSlice)
				}
				for name, cnt := range servedSlice {
					if cnt != 1 {
						t.Fatalf("recording %s served %d times, want 1 (none given twice)", name, cnt)
					}
				}
			})
		})
	}

	t.Run("gap_earlier_fitting_unused_refuses_and_ticks_off_without_touching_other_worker", func(t *testing.T) {
		db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
		mAPIP0 := makeKindDataMock("api-p0", base.Add(2*time.Second), `{"lease":"api-p0"}`)
		mBillingP0 := makeKindDataMock("billing-p0", base.Add(3*time.Second), `{"lease":"billing-p0"}`)
		mBillingP1 := makeKindDataMock("billing-p1", base.Add(17*time.Second), `{"lease":"billing-p1"}`)
		cohort := []*models.Mock{mAPIP0, mBillingP0, mBillingP1}
		diffs := []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}}
		reqAPI := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:   "http2:POST:/register:earlier-fit",
			AnswerKind: OutsideAnswerKindHTTP2,
			Diffs:      diffs,
			MockOf:     func(m *models.Mock) *models.Mock { return m },
			Fits:       func(m *models.Mock) bool { return m == mAPIP0 },
		}
		// Call 1 (api in gap 1): earlier fitting unused api-p0 -> refuse and tick off api-p0.
		d1 := DecideOutsideChangedCall(db, reqAPI, cohort)
		if d1.Action != OutsidePauseRefuse || d1.Reason != OutsidePauseRefuseEarlierUnused || d1.TickedOff != mAPIP0.Name {
			t.Fatalf("call 1: want Refuse(EarlierUnused, api-p0), got %+v", d1)
		}
		if IsTickedOffForChangedOutsideCalls(db, nil, mBillingP0.Name) {
			t.Fatalf("other worker earlier recording %s must not be ticked off", mBillingP0.Name)
		}
		// Call 2 (api in gap 1 after api-p0 ticked off): must return FallbackReleased, never Serve billing-p1 or tick off billing-p0.
		d2 := DecideOutsideChangedCall(db, reqAPI, cohort)
		if d2.Action != OutsidePauseFallbackReleased || d2.TickedOff != "" {
			t.Fatalf("call 2: want FallbackReleased (never steal billing-p1 or tick off billing-p0), got %+v", d2)
		}
		if IsTickedOffForChangedOutsideCalls(db, nil, mBillingP0.Name) {
			t.Fatalf("other worker earlier recording %s must still not be ticked off", mBillingP0.Name)
		}
		// Call 3 (billing in gap 1): billing's own earlier billing-p0 ticks off, then billing-p1 serves.
		reqBilling := reqAPI
		reqBilling.Fits = func(m *models.Mock) bool { return m == mBillingP0 || m == mBillingP1 }
		d3 := DecideOutsideChangedCall(db, reqBilling, cohort)
		if d3.Action != OutsidePauseRefuse || d3.Reason != OutsidePauseRefuseEarlierUnused || d3.TickedOff != mBillingP0.Name {
			t.Fatalf("call 3 (billing): want Refuse(EarlierUnused, billing-p0), got %+v", d3)
		}
		d4 := DecideOutsideChangedCall(db, reqBilling, cohort)
		if d4.Action != OutsidePauseServe || d4.Mock != mBillingP1 {
			t.Fatalf("call 4 (billing): want Serve(billing-p1), got %+v", d4)
		}
	})

	t.Run("concurrent_api_and_billing_never_cross_serve", func(t *testing.T) {
		db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
		mAPI := makeKindDataMock("race-api", base.Add(17*time.Second), `{"lease":"api-1"}`)
		mBilling := makeKindDataMock("race-billing", base.Add(18*time.Second), `{"lease":"billing-1"}`)
		cohort := []*models.Mock{mAPI, mBilling}
		diffs := []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}}
		var claimSlot struct{}
		claims := NewOutsidePauseClaimSet(claimSlot)

		var wg sync.WaitGroup
		var mu sync.Mutex
		gotAPI := map[string]int{}
		gotBilling := map[string]int{}
		runWorker := func(wantMock *models.Mock, dst map[string]int) {
			defer wg.Done()
			req := OutsideChangedCallRequest[*models.Mock]{
				ShapeKey:   "grpc:POST:/register:race-ab",
				AnswerKind: OutsideAnswerKindGRPC,
				Diffs:      diffs,
				MockOf:     func(m *models.Mock) *models.Mock { return m },
				IsUsed:     func(m *models.Mock) bool { return claims.IsClaimed(db, m.Name) },
				Fits:       func(m *models.Mock) bool { return m == wantMock },
			}
			for attempt := 0; attempt <= len(cohort); attempt++ {
				dec := DecideOutsideChangedCall(db, req, cohort)
				if dec.Action != OutsidePauseServe || dec.Mock == nil {
					return
				}
				if dec.Mock != wantMock {
					t.Errorf("worker expecting %s received wrong recording %s", wantMock.Name, dec.Mock.Name)
					return
				}
				if claims.TryClaim(db, dec.Mock.Name) {
					mu.Lock()
					dst[dec.Mock.Name]++
					mu.Unlock()
					return
				}
			}
		}
		for i := 0; i < 4; i++ {
			wg.Add(2)
			go runWorker(mAPI, gotAPI)
			go runWorker(mBilling, gotBilling)
		}
		wg.Wait()
		if gotAPI[mAPI.Name] != 1 || len(gotAPI) != 1 {
			t.Fatalf("api worker served=%v, want exactly {race-api:1}", gotAPI)
		}
		if gotBilling[mBilling.Name] != 1 || len(gotBilling) != 1 {
			t.Fatalf("billing worker served=%v, want exactly {race-billing:1}", gotBilling)
		}
	})

	t.Run("served_non_fitting_resets_on_restage", func(t *testing.T) {
		st := NewOutsidePauseState()
		st.markServedNonFitting("ctr-120")
		if !st.wasServedNonFitting("ctr-120") {
			t.Fatal("expected ctr-120 to be marked servedNonFitting")
		}
		st.mu.Lock()
		st.resetLocked(2, true)
		st.mu.Unlock()
		if st.wasServedNonFitting("ctr-120") {
			t.Fatal("servedNonFitting must clear on restage")
		}
	})
}
