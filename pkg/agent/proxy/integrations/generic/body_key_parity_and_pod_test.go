package generic

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func buildTDSJobLockHostPacket(hostVal, dayStr string) []byte {
	// Over 130 bytes (UTF-16LE TDS SQLBatch) so the read exercises the full
	// outside Rule-A path when recorded once in a >64 pool.
	sql := fmt.Sprintf(
		"SELECT lock_id, owner_host, region FROM job_locks WHERE owner_host = '%s' AND region = 'us-east-1' AND updated_day = '%s' AND component = 'scheduler-worker-pool'",
		hostVal, dayStr,
	)
	return mk0937TDSBatch(sql)
}

// TestGenericAndTDS_SingleRecNewPodName_Over64Pool_Served proves that when
// a pool holds >64 recordings, a shape recorded once carrying a new pod/host
// name (SQL Server TDS or Generic text) falls through a body-key miss to the
// existing matcher and is served rather than refused. It also verifies that a
// masked recording (HasProvenMasks with empty Noise) alongside unmasked
// recordings is marked rather than falsely refused.
func TestGenericAndTDS_SingleRecNewPodName_Over64Pool_Served(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(40 * time.Second), End: recTS.Add(50 * time.Second)},
	})

	t.Run("tds_single_rec_new_pod_over64_gap", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 80)
		bgNames := make(map[string]bool, 80)
		for i := 0; i < 75; i++ {
			nm := fmt.Sprintf("tds-bg-%03d", i)
			reqUID := fmt.Sprintf("110e8400-e29b-41d4-a716-%012d", i+1)
			custUID := fmt.Sprintf("220e8400-e29b-41d4-a716-%012d", i+1)
			req := buildTDSCustQueryPacket(reqUID, custUID, "2026-12-28")
			ts := recTS.Add(22*time.Second + time.Duration(i)*time.Millisecond)
			pool = append(pool, makeTDSBodyKeyMock(nm, req, buildTDSRowResp(fmt.Sprintf("cust-%03d", i)), ts, false))
			bgNames[nm] = true
		}
		lockName := "tds-job-lock-once"
		lockRec := buildTDSJobLockHostPacket("worker-pod-recorded-01", "2026-12-28")
		pool = append(pool, makeTDSBodyKeyMock(lockName, lockRec, buildTDSRowResp("lock-owner-ok"), recTS.Add(25*time.Second), false))
		bgNames[lockName] = true

		db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, true)
		db.now = liveNow

		live := buildTDSJobLockHostPacket("worker-pod-live-99", "2026-12-28")
		ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
		if err != nil || !ok || len(resp) == 0 {
			t.Fatalf("TDS single-rec new pod in >64 pool refused: ok=%v err=%v", ok, err)
		}
		raw, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
		if !bytesContainsStr(raw, "lock-owner-ok") {
			t.Fatalf("TDS single-rec new pod wrong response: %q", string(raw))
		}
	})

	t.Run("tds_single_rec_new_pod_over256_gap_and_open", func(t *testing.T) {
		for _, outside := range []bool{true, false} {
			state := "open"
			if outside {
				state = "gap"
			}
			t.Run(state, func(t *testing.T) {
				pool := make([]*models.Mock, 0, 270)
				bgNames := make(map[string]bool, 270)
				for i := 0; i < 265; i++ {
					nm := fmt.Sprintf("tds-bg-%s-%03d", state, i)
					reqUID := fmt.Sprintf("310e8400-e29b-41d4-a716-%012d", i+1)
					custUID := fmt.Sprintf("420e8400-e29b-41d4-a716-%012d", i+1)
					req := buildTDSCustQueryPacket(reqUID, custUID, "2026-12-28")
					ts := recTS.Add(22*time.Second + time.Duration(i)*time.Millisecond)
					pool = append(pool, makeTDSBodyKeyMock(nm, req, buildTDSRowResp(fmt.Sprintf("own-%03d", i)), ts, false))
					bgNames[nm] = true
				}
				podName := fmt.Sprintf("tds-pod-once-%s", state)
				podRec := buildTDSJobLockHostPacket("worker-pod-7d8f9a", "2026-12-28")
				pool = append(pool, makeTDSBodyKeyMock(podName, podRec, buildTDSRowResp("EMAIL_JOBS"), recTS.Add(25*time.Second), false))
				bgNames[podName] = true

				db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
				db.now = liveNow

				live := buildTDSJobLockHostPacket("worker-pod-9c2b1e", "2026-12-28")
				ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
				if err != nil {
					t.Fatalf("%s TDS single-rec new pod err=%v", state, err)
				}
				if outside {
					if !ok || len(resp) == 0 {
						t.Fatalf("%s TDS single-rec new pod in >256 pool refused: ok=%v", state, ok)
					}
					raw, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
					if !bytesContainsStr(raw, "EMAIL_JOBS") {
						t.Fatalf("%s TDS single-rec new pod wrong response: %q", state, string(raw))
					}
				} else {
					prev := genericBodyKeyBypassToggle.Swap(true)
					dbOff := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
					dbOff.now = liveNow
					okOff, respOff, errOff := fuzzyMatch(ctx, logger, [][]byte{live}, dbOff)
					genericBodyKeyBypassToggle.Store(prev)
					if errOff != nil || ok != okOff || len(resp) != len(respOff) {
						t.Fatalf("%s TDS single-rec new pod ON/OFF mismatch: ON=(%v,%d) OFF=(%v,%d,err=%v)", state, ok, len(resp), okOff, len(respOff), errOff)
					}
				}
			})
		}
	})

	t.Run("generic_bodykey_miss_falls_through_over256", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 270)
		bgNames := make(map[string]bool, 270)
		for i := 0; i < 265; i++ {
			nm := fmt.Sprintf("gen-miss-%03d", i)
			reqUID := fmt.Sprintf("320e8400-e29b-41d4-a716-%012d", i+1)
			custUID := fmt.Sprintf("430e8400-e29b-41d4-a716-%012d", i+1)
			req := fmt.Sprintf("READ own {\"request_id\":\"%s\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"%s\"},{\"field\":\"status\",\"value\":\"open\"}]}\n", reqUID, custUID)
			pool = append(pool, makePlainLineGenericMock(nm, req, fmt.Sprintf("own-%03d\n", i), recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond), false))
			bgNames[nm] = true
		}
		podRec := "READ joblock {\"pod\":\"worker-pod-7d8f9a\",\"region\":\"us-east-1\",\"component\":\"scheduler-pool-check\"}\n"
		pool = append(pool, makePlainLineGenericMock("gen-miss-pod", podRec, "pod-ok\n", recTS.Add(25*time.Second), false))
		bgNames["gen-miss-pod"] = true
		db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, true)
		db.now = liveNow
		live := []byte("READ joblock {\"pod\":\"worker-pod-9c2b1e\",\"region\":\"us-east-1\",\"component\":\"scheduler-pool-check\"}\n")
		cands, narrowed := narrowGenericCandidatesByBodyKey(ctx, logger, db, "miss_check", pool, [][]byte{live}, false, nil)
		if narrowed || len(cands) != len(pool) {
			t.Fatalf("expected body-key miss on new pod name to fall through (narrowed=false, len=%d), got narrowed=%v len=%d", len(pool), narrowed, len(cands))
		}
	})

	t.Run("bodykey_marks_proven_masked_mock_without_noise", func(t *testing.T) {
		m := makePlainLineGenericMock(
			"masked-only-meta",
			"READ own {\"request_id\":\"770e8400-e29b-41d4-a716-000000000001\",\"customer_id\":\"[REDACTED]\"}\n",
			"masked-ans\n",
			recTS.Add(25*time.Second),
			false,
		)
		m.Noise = nil
		if m.Spec.Metadata == nil {
			m.Spec.Metadata = map[string]string{}
		}
		m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "customer_id"
		ext := extractGenericMockBodyKey(m, false)
		if !ext.Marked {
			t.Fatalf("expected mock with %s metadata and empty Noise to extract Marked=true, got %+v", mocknoise.PIIFieldsMetadataKey, ext)
		}
	})
}

// TestGenericAndTDS_BodyKey_SeededRandomParity_AllDoors runs a seeded
// random sequence across every body-key door (reads, writes, background last
// door, gap and open states, Generic and SQL Server TDS, pools >64 and >256)
// with genericBodyKeyBypassToggle OFF vs ON and asserts identical match
// decisions, response payloads, and used/spent recording sets.
func TestGenericAndTDS_BodyKey_SeededRandomParity_AllDoors(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(40 * time.Second), End: recTS.Add(50 * time.Second)},
		{TestCase: "test-3", Start: recTS.Add(70 * time.Second), End: recTS.Add(80 * time.Second)},
	})

	type stepSpec struct {
		label      string
		req        []byte
		wantOwnSub string
		wantMock   string
	}
	type stepOutcome struct {
		ok   bool
		resp []byte
	}

	buildScenario := func(isTDS bool, poolSize int, outside bool) (func() *sharedWriteScanKeptMockDB, []stepSpec) {
		rng := rand.New(rand.NewSource(20261229 + int64(poolSize)*17))
		makeDB := func() *sharedWriteScanKeptMockDB {
			pool := make([]*models.Mock, 0, poolSize+30)
			bgNames := make(map[string]bool, poolSize+30)
			// 1. Background customer reads across earlier (pause 1) and future (pause 3) pauses.
			for i := 0; i < poolSize; i++ {
				nm := fmt.Sprintf("par-cust-%04d", i)
				reqUID := fmt.Sprintf("100e8400-e29b-41d4-a716-%012d", i+1)
				custUID := fmt.Sprintf("200e8400-e29b-41d4-a716-%012d", i+1)
				ts := recTS.Add(22*time.Second + time.Duration(i)*time.Millisecond)
				if i >= poolSize/2 {
					ts = recTS.Add(82*time.Second + time.Duration(i)*time.Millisecond)
				}
				ans := fmt.Sprintf("cust-ans-%04d", i)
				if isTDS {
					req := buildTDSCustQueryPacket(reqUID, custUID, "2026-12-28")
					pool = append(pool, makeTDSBodyKeyMock(nm, req, buildTDSRowResp(ans), ts, false))
				} else {
					req := fmt.Sprintf("READ own {\"request_id\":\"%s\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"%s\"},{\"field\":\"status\",\"value\":\"open\"}]}\n", reqUID, custUID)
					pool = append(pool, makePlainLineGenericMock(nm, req, ans+"\n", ts, false))
				}
				bgNames[nm] = true
			}
			// 2. Single-recording shape with a pod/host name (>130 bytes).
			podName := "par-pod-once"
			if isTDS {
				req := buildTDSJobLockHostPacket("par-pod-rec-01", "2026-12-28")
				pool = append(pool, makeTDSBodyKeyMock(podName, req, buildTDSRowResp("pod-ok"), recTS.Add(25*time.Second), false))
			} else {
				req := "READ joblock {\"request_id\":\"500e8400-e29b-41d4-a716-000000000001\",\"pod\":\"par-pod-rec-01\",\"region\":\"us-east-1\",\"component\":\"scheduler-pool-check\"}\n"
				pool = append(pool, makePlainLineGenericMock(podName, req, "pod-ok\n", recTS.Add(25*time.Second), false))
			}
			bgNames[podName] = true

			// 3. 20 unmasked writes of customer 1 + 1 masked recording of customer 2.
			for i := 0; i < 20; i++ {
				nm := fmt.Sprintf("par-w-%02d", i)
				ts := recTS.Add(26*time.Second + time.Duration(i)*time.Millisecond)
				if isTDS {
					req := mk0937TDSBatch(fmt.Sprintf("INSERT INTO event_log(req_id, customer_id, day) VALUES ('600e8400-e29b-41d4-a716-%012d', '700e8400-e29b-41d4-a716-000000000001', '2026-12-28')", i+1))
					pool = append(pool, makeTDSBodyKeyMock(nm, req, buildTDSDoneResp(), ts, false))
				} else {
					req := fmt.Sprintf("WRITE event {\"request_id\":\"600e8400-e29b-41d4-a716-%012d\",\"customer_id\":\"700e8400-e29b-41d4-a716-000000000001\",\"day\":\"2026-12-28\"}\n", i+1)
					pool = append(pool, makePlainLineGenericMock(nm, req, "OK\n", ts, false))
				}
				bgNames[nm] = true
			}
			maskedNm := "par-masked-cust2"
			var maskedMock *models.Mock
			if isTDS {
				req := mk0937TDSBatch("SELECT value FROM masked_tbl WHERE customer_id = '[REDACTED]' AND day = '2026-12-28'")
				maskedMock = makeTDSBodyKeyMock(maskedNm, req, buildTDSRowResp("masked-c2"), recTS.Add(27*time.Second), false)
			} else {
				req := "READ masked {\"customer_id\":\"[REDACTED]\",\"day\":\"2026-12-28\"}\n"
				maskedMock = makePlainLineGenericMock(maskedNm, req, "masked-c2\n", recTS.Add(27*time.Second), false)
			}
			if maskedMock.Spec.Metadata == nil {
				maskedMock.Spec.Metadata = map[string]string{}
			}
			maskedMock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "customer_id"
			pool = append(pool, maskedMock)
			bgNames[maskedNm] = true

			// 4. Open-test own recordings when outside == false.
			var own []*models.Mock
			if !outside {
				for i := 0; i < 3; i++ {
					nm := fmt.Sprintf("par-own-%02d", i)
					reqUID := fmt.Sprintf("800e8400-e29b-41d4-a716-%012d", i+1)
					custUID := fmt.Sprintf("810e8400-e29b-41d4-a716-%012d", i+1)
					ts := recTS.Add(42*time.Second + time.Duration(i)*time.Millisecond)
					ans := fmt.Sprintf("own-rec-%02d", i)
					if isTDS {
						req := buildTDSCustQueryPacket(reqUID, custUID, "2026-12-28")
						own = append(own, makeTDSBodyKeyMock(nm, req, buildTDSRowResp(ans), ts, true))
					} else {
						req := fmt.Sprintf("READ own {\"request_id\":\"%s\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"%s\"},{\"field\":\"status\",\"value\":\"open\"}]}\n", reqUID, custUID)
						own = append(own, makePlainLineGenericMock(nm, req, ans+"\n", ts, true))
					}
				}
			}
			db := newSharedWriteScanKeptMockDB(own, pool, bgNames, sched, 1, outside)
			db.now = liveNow
			return db
		}

		steps := make([]stepSpec, 0, 24)
		for s := 0; s < 24; s++ {
			kind := s % 8
			if s >= 8 {
				kind = rng.Intn(8)
			}
			reqUID := fmt.Sprintf("900e8400-e29b-41d4-a716-%012d", s+1)
			switch kind {
			case 0: // recorded earlier-pause customer with moved date + new request_id
				idx := rng.Intn(poolSize / 2)
				custUID := fmt.Sprintf("200e8400-e29b-41d4-a716-%012d", idx+1)
				wantSub := fmt.Sprintf("cust-ans-%04d", idx)
				wantNm := fmt.Sprintf("par-cust-%04d", idx)
				if isTDS {
					steps = append(steps, stepSpec{"rec_earlier", buildTDSCustQueryPacket(reqUID, custUID, "2026-12-29"), wantSub, wantNm})
				} else {
					steps = append(steps, stepSpec{"rec_earlier", []byte(fmt.Sprintf("READ own {\"request_id\":\"%s\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"%s\"},{\"field\":\"status\",\"value\":\"open\"}]}\n", reqUID, custUID)), wantSub, wantNm})
				}
			case 1: // single-rec shape with new pod/host name
				pod := fmt.Sprintf("par-pod-live-%02d", s)
				if isTDS {
					steps = append(steps, stepSpec{"new_pod", buildTDSJobLockHostPacket(pod, "2026-12-28"), "", ""})
				} else {
					steps = append(steps, stepSpec{"new_pod", []byte(fmt.Sprintf("READ joblock {\"request_id\":\"%s\",\"pod\":\"%s\",\"region\":\"us-east-1\",\"component\":\"scheduler-pool-check\"}\n", reqUID, pod)), "", ""})
				}
			case 2: // never-recorded customer UUID
				unkCust := fmt.Sprintf("fff08400-e29b-41d4-a716-%012d", s+1)
				if isTDS {
					steps = append(steps, stepSpec{"unk_cust", buildTDSCustQueryPacket(reqUID, unkCust, "2026-12-29"), "", ""})
				} else {
					steps = append(steps, stepSpec{"unk_cust", []byte(fmt.Sprintf("READ own {\"request_id\":\"%s\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"%s\"},{\"field\":\"status\",\"value\":\"open\"}]}\n", reqUID, unkCust)), "", ""})
				}
			case 3: // future-pause-only recorded customer
				idx := poolSize/2 + rng.Intn(poolSize/2)
				custUID := fmt.Sprintf("200e8400-e29b-41d4-a716-%012d", idx+1)
				wantSub := fmt.Sprintf("cust-ans-%04d", idx)
				wantNm := fmt.Sprintf("par-cust-%04d", idx)
				if isTDS {
					steps = append(steps, stepSpec{"future_cust", buildTDSCustQueryPacket(reqUID, custUID, "2026-12-29"), wantSub, wantNm})
				} else {
					steps = append(steps, stepSpec{"future_cust", []byte(fmt.Sprintf("READ own {\"request_id\":\"%s\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"%s\"},{\"field\":\"status\",\"value\":\"open\"}]}\n", reqUID, custUID)), wantSub, wantNm})
				}
			case 4: // write with fresh request_id and moved date
				if isTDS {
					steps = append(steps, stepSpec{"write_new_req", mk0937TDSBatch(fmt.Sprintf("INSERT INTO event_log(req_id, customer_id, day) VALUES ('%s', '700e8400-e29b-41d4-a716-000000000001', '2026-12-29')", reqUID)), "", ""})
				} else {
					steps = append(steps, stepSpec{"write_new_req", []byte(fmt.Sprintf("WRITE event {\"request_id\":\"%s\",\"customer_id\":\"700e8400-e29b-41d4-a716-000000000001\",\"day\":\"2026-12-29\"}\n", reqUID)), "", ""})
				}
			case 5: // masked customer read
				if isTDS {
					steps = append(steps, stepSpec{"masked_read", mk0937TDSBatch("SELECT value FROM masked_tbl WHERE customer_id = 'live-secret-cust-2' AND day = '2026-12-29'"), "", ""})
				} else {
					steps = append(steps, stepSpec{"masked_read", []byte("READ masked {\"customer_id\":\"live-secret-cust-2\",\"day\":\"2026-12-29\"}\n"), "", ""})
				}
			case 6: // open-test own recording or earlier-pause exact repeat
				if !outside {
					idx := s % 3
					custUID := fmt.Sprintf("810e8400-e29b-41d4-a716-%012d", idx+1)
					if isTDS {
						steps = append(steps, stepSpec{"own_rec", buildTDSCustQueryPacket(reqUID, custUID, "2026-12-29"), "", ""})
					} else {
						steps = append(steps, stepSpec{"own_rec", []byte(fmt.Sprintf("READ own {\"request_id\":\"%s\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"%s\"},{\"field\":\"status\",\"value\":\"open\"}]}\n", reqUID, custUID)), "", ""})
					}
				} else {
					custUID := "200e8400-e29b-41d4-a716-000000000001"
					if isTDS {
						steps = append(steps, stepSpec{"exact_repeat", buildTDSCustQueryPacket("100e8400-e29b-41d4-a716-000000000001", custUID, "2026-12-28"), "", ""})
					} else {
						steps = append(steps, stepSpec{"exact_repeat", []byte(fmt.Sprintf("READ own {\"request_id\":\"100e8400-e29b-41d4-a716-000000000001\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"%s\"},{\"field\":\"status\",\"value\":\"open\"}]}\n", custUID)), "", ""})
					}
				}
			default: // app-made key with moved date
				if isTDS {
					steps = append(steps, stepSpec{"app_key_date", buildTDSJobLockHostPacket(fmt.Sprintf("app-key-pod-%d", s), "2026-12-29"), "", ""})
				} else {
					steps = append(steps, stepSpec{"app_key_date", []byte(fmt.Sprintf("READ joblock {\"request_id\":\"%s\",\"pod\":\"app-key-pod-%d\",\"region\":\"us-east-1\",\"component\":\"scheduler-pool-check\"}\n", reqUID, s)), "", ""})
				}
			}
		}
		return makeDB, steps
	}

	runTrace := func(makeDB func() *sharedWriteScanKeptMockDB, steps []stepSpec, bypass bool) ([]stepOutcome, map[string]bool) {
		prev := genericBodyKeyBypassToggle.Swap(bypass)
		defer genericBodyKeyBypassToggle.Store(prev)
		db := makeDB()
		out := make([]stepOutcome, len(steps))
		for i, st := range steps {
			ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{st.req}, db)
			if err != nil {
				t.Fatalf("bypass=%v step %d (%s): unexpected err=%v", bypass, i, st.label, err)
			}
			var payload []byte
			if ok && len(resp) > 0 && len(resp[0].Message) > 0 {
				payload = []byte(resp[0].Message[0].Data)
			}
			out[i] = stepOutcome{ok: ok, resp: payload}
		}
		used := make(map[string]bool)
		db.mu.RLock()
		for k, v := range db.usedNames {
			if v {
				used[k] = true
			}
		}
		for k, v := range db.claimedOnce {
			if v {
				used["claimed:"+k] = true
			}
		}
		db.mu.RUnlock()
		return out, used
	}

	for _, isTDS := range []bool{false, true} {
		proto := "generic"
		if isTDS {
			proto = "tds"
		}
		for _, poolSize := range []int{80, 280} {
			for _, outside := range []bool{true, false} {
				state := "open"
				if outside {
					state = "gap"
				}
				name := fmt.Sprintf("%s_n%d_%s", proto, poolSize, state)
				t.Run(name, func(t *testing.T) {
					makeDB, steps := buildScenario(isTDS, poolSize, outside)
					onRes, onUsed := runTrace(makeDB, steps, false)
					offRes, offUsed := runTrace(makeDB, steps, true)
					allowedExtraUsed := make(map[string]bool)
					allowedFutureUnconsumed := make(map[string]bool)
					for i := range steps {
						if isTDS && outside && steps[i].label == "future_cust" && steps[i].wantMock != "" {
							// TDS gap future-pause reads intentionally avoid
							// consuming the later pause's recording on the
							// fast path (match.go:837, shape_bucket_wire.go:3972).
							allowedFutureUnconsumed[steps[i].wantMock] = true
						}
						if onRes[i].ok == offRes[i].ok && bytes.Equal(onRes[i].resp, offRes[i].resp) {
							continue
						}
						// ON may never refuse a call that OFF answers.
						if !onRes[i].ok && offRes[i].ok {
							t.Fatalf("%s step %d (%s): REGRESSION ON refused while OFF answered %q",
								name, i, steps[i].label, string(offRes[i].resp))
						}
						// Named allowed improvement: recorded own customer with
						// fresh request_id (generic undated rec_earlier or TDS
						// open future_cust) where OFF refuses but ON returns the
						// exact own customer row.
						namedOwnWin := (!isTDS && steps[i].label == "rec_earlier") ||
							(isTDS && !outside && steps[i].label == "future_cust")
						if namedOwnWin && onRes[i].ok && !offRes[i].ok {
							gotText := string(onRes[i].resp)
							if isTDS {
								if raw, errDec := base64.StdEncoding.DecodeString(gotText); errDec == nil {
									gotText = string(raw)
								}
							}
							if strings.Contains(gotText, steps[i].wantOwnSub) {
								if steps[i].wantMock != "" {
									allowedExtraUsed[steps[i].wantMock] = true
								}
								continue
							}
						}
						t.Fatalf("%s step %d (%s): ON=(ok=%v resp=%q) != OFF=(ok=%v resp=%q)",
							name, i, steps[i].label, onRes[i].ok, string(onRes[i].resp), offRes[i].ok, string(offRes[i].resp))
					}
					for k := range offUsed {
						if !onUsed[k] && !allowedFutureUnconsumed[k] {
							t.Fatalf("%s used key %q in OFF but not ON", name, k)
						}
					}
					for k := range onUsed {
						if !offUsed[k] && !allowedExtraUsed[k] {
							t.Fatalf("%s used key %q in ON but not OFF (unexpected extra consumption)", name, k)
						}
					}
				})
			}
		}
	}
}

func buildTDSDoneResp() []byte {
	// Realistic TDS DONE bare-receipt response (type 0x04, EOM 0x01, 1 row affected).
	payload := []byte{0xfd, 0x10, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
	pktLen := 8 + len(payload)
	pkt := make([]byte, pktLen)
	pkt[0] = 0x04
	pkt[1] = 0x01
	pkt[2] = byte(pktLen >> 8)
	pkt[3] = byte(pktLen)
	pkt[6] = 0x01
	copy(pkt[8:], payload)
	return pkt
}
