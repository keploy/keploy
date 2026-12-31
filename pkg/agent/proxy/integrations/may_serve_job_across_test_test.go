package integrations

import (
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

func buildPauseSchedule(base time.Time, numTests int) (*models.WindowSchedule, func(pauseIdx int, offset time.Duration) time.Time, func(testIdx int, offset time.Duration) time.Time) {
	windows := make([]models.TestWindow, 0, numTests)
	for i := 0; i < numTests; i++ {
		ws := base.Add(time.Duration(i*20) * time.Second)
		windows = append(windows, models.TestWindow{
			TestCase: fmt.Sprintf("t%d", i+1),
			Start:    ws,
			End:      ws.Add(5 * time.Second),
		})
	}
	sched := models.NewWindowSchedule(windows)
	// pauseIdx is 1-based (pause 1 lies after test 1, i.e. t1.End..t2.Start).
	pauseTime := func(pauseIdx int, offset time.Duration) time.Time {
		return base.Add(time.Duration((pauseIdx-1)*20+10)*time.Second + offset)
	}
	// testIdx is 1-based (test 1 lies in t1.Start..t1.End).
	testTime := func(testIdx int, offset time.Duration) time.Time {
		return base.Add(time.Duration((testIdx-1)*20)*time.Second + offset)
	}
	return sched, pauseTime, testTime
}

func extractSortedKVMockEntries(m *models.Mock) []ClearIDEntry {
	if m == nil || len(m.Spec.Metadata) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m.Spec.Metadata))
	for k := range m.Spec.Metadata {
		if len(k) > 3 && k[:3] == "kv:" {
			keys = append(keys, k[3:])
		}
	}
	sort.Strings(keys)
	out := make([]ClearIDEntry, 0, len(keys))
	for _, k := range keys {
		if v := m.Spec.Metadata["kv:"+k]; v != "" {
			out = append(out, ClearIDEntry{Field: k, Value: v})
		}
	}
	return out
}

func newPauseMayServeStore(
	setGen uint64,
	sched *models.WindowSchedule,
	all []*models.Mock,
	inMemOnly bool,
	inbound *dynamicval.KnownSet,
) *mayServeTestStore {
	outsideMap := make(map[string]bool, len(all))
	for _, m := range all {
		if m != nil {
			outsideMap[m.Name] = true
		}
	}
	return &mayServeTestStore{
		recordedSetTestStore: &recordedSetTestStore{
			setGen:      setGen,
			allMocks:    all,
			outsideMock: outsideMap,
			rangeWhole:  !inMemOnly,
			outside:     true,
			sched:       sched,
			inbound:     inbound,
		},
		beforeFirstTest: false,
	}
}

// TestMayServe_JobAcrossTest verifies every clause of the bare-receipt
// cross-pause single-job rule:
//   - BareReceiptWrite=true allows a non-WHO job/order value spanning <=3
//     scheduled pauses (at any distance, in no test or app start) when every
//     occurrence has a distinct clear-word rest (after dates, epochs, measured
//     values, IDs, masks, and learned marks are removed).
//   - Data-returning writes (BareReceiptWrite=false), >3 pauses, any test or
//     app-start occurrence, repeated clear rest (even with moving timestamps,
//     epochs, measured values, request IDs, counts, masks, or learned marks),
//     WHO fields or WHO value prefixes (cust-24567, user-4711, tenant-<uuid>),
//     bare plain numbers (24567), pure-letter words (acme), and inbound-origin
//     values stay refused.
func TestMayServe_JobAcrossTest(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	sched, pauseTime, testTime := buildPauseSchedule(base, 9)

	var gen uint64 = 15000

	mkPause := func(kind models.Kind, name string, ts time.Time, kv map[string]string, meta map[string]string, noise []string, reqNoise map[string][]string) *models.Mock {
		m := makeMayServeKindMock(kind, name, ts, kv, meta, noise)
		m.Spec.ReqBodyNoise = reqNoise
		return m
	}

	// 1. ordspan- (7 of 7 pauses confirmed): one job's started/finished lie on
	//    both sides of test 3 (pause 2 -> pause 3), tested across ORD-date-num,
	//    bare UUID, prefixed ord-<uuid>, job-4711, and structural key/path fields.
	t.Run("ordspan_two_neighbouring_pauses_7of7_served", func(t *testing.T) {
		forms := []struct {
			name    string
			kind    models.Kind
			idField string
			recIDs  [7]string
			liveIDs [7]string
			inMem   bool
		}{
			{
				name:    "ord_date_num",
				kind:    models.HTTP,
				idField: "body.order_num",
				recIDs:  [7]string{"ORD-20261230-1701", "ORD-20261230-1702", "ORD-20261230-1703", "ORD-20261230-1704", "ORD-20261230-1705", "ORD-20261230-1706", "ORD-20261230-1707"},
				liveIDs: [7]string{"ORD-20261230-9701", "ORD-20261230-9702", "ORD-20261230-9703", "ORD-20261230-9704", "ORD-20261230-9705", "ORD-20261230-9706", "ORD-20261230-9707"},
			},
			{
				name:    "bare_uuid",
				kind:    models.MySQL,
				idField: "body.job_id",
				recIDs: [7]string{
					"f47ac10b-58cc-4372-a567-0e02b2c3d4a1",
					"9b2e7f14-6d81-4c95-b308-7a1e5c4f92b2",
					"3d6f8a21-c4e9-471b-8f52-19a7e3b6c0c3",
					"7c1e9d40-2a73-4f86-9c15-4b8d2e6a71d4",
					"a84b2c59-1f37-4e62-a094-6d3c8f1b52e5",
					"5e9d3b72-8c14-4a58-b726-3f0a9c4e83f6",
					"c26a4f83-9e50-41d7-8439-5b7e2a1d64a7",
				},
				liveIDs: [7]string{
					"e15c9b38-7a42-4d61-9b83-2c6f4e0a57b1",
					"4a8e2d65-3c97-4b18-a649-8f1d7c3e20c2",
					"b73f1a92-5e04-48c6-8d27-9a4b6e1c38d3",
					"6d0c5e47-9b18-4f32-b571-3e8a2d9f41e4",
					"8f2b7c16-4d83-4a95-9e04-7c5a1b6d82f5",
					"1c9e4a73-6f25-4e81-a362-5d8b9f0c74a6",
					"d54a8f29-2c71-46b3-8915-4e7c3a2b60b7",
				},
			},
			{
				name:    "prefixed_uuid",
				kind:    models.GRPC_EXPORT,
				idField: "body.order_id",
				recIDs: [7]string{
					"ord-f47ac10b-58cc-4372-a567-0e02b2c3d4a1",
					"ord-9b2e7f14-6d81-4c95-b308-7a1e5c4f92b2",
					"ord-3d6f8a21-c4e9-471b-8f52-19a7e3b6c0c3",
					"ord-7c1e9d40-2a73-4f86-9c15-4b8d2e6a71d4",
					"ord-a84b2c59-1f37-4e62-a094-6d3c8f1b52e5",
					"ord-5e9d3b72-8c14-4a58-b726-3f0a9c4e83f6",
					"ord-c26a4f83-9e50-41d7-8439-5b7e2a1d64a7",
				},
				liveIDs: [7]string{
					"ord-e15c9b38-7a42-4d61-9b83-2c6f4e0a57b1",
					"ord-4a8e2d65-3c97-4b18-a649-8f1d7c3e20c2",
					"ord-b73f1a92-5e04-48c6-8d27-9a4b6e1c38d3",
					"ord-6d0c5e47-9b18-4f32-b571-3e8a2d9f41e4",
					"ord-8f2b7c16-4d83-4a95-9e04-7c5a1b6d82f5",
					"ord-1c9e4a73-6f25-4e81-a362-5d8b9f0c74a6",
					"ord-d54a8f29-2c71-46b3-8915-4e7c3a2b60b7",
				},
			},
			{
				name:    "job_prefix_digits",
				kind:    models.HTTP2,
				idField: "body.job_id",
				recIDs:  [7]string{"job-4701", "job-4702", "job-4703", "job-4704", "job-4705", "job-4706", "job-4707"},
				liveIDs: [7]string{"job-8701", "job-8702", "job-8703", "job-8704", "job-8705", "job-8706", "job-8707"},
			},
			{
				name:    "redis_structural_key_seg_1",
				kind:    models.REDIS,
				idField: "key.seg.1",
				recIDs:  [7]string{"ORD-20261230-1701", "ORD-20261230-1702", "ORD-20261230-1703", "ORD-20261230-1704", "ORD-20261230-1705", "ORD-20261230-1706", "ORD-20261230-1707"},
				liveIDs: [7]string{"ORD-20261230-9701", "ORD-20261230-9702", "ORD-20261230-9703", "ORD-20261230-9704", "ORD-20261230-9705", "ORD-20261230-9706", "ORD-20261230-9707"},
			},
			{
				name:    "http_structural_url_path_1",
				kind:    models.HTTP,
				idField: "url.path.1",
				recIDs:  [7]string{"ORD-20261230-1701", "ORD-20261230-1702", "ORD-20261230-1703", "ORD-20261230-1704", "ORD-20261230-1705", "ORD-20261230-1706", "ORD-20261230-1707"},
				liveIDs: [7]string{"ORD-20261230-9701", "ORD-20261230-9702", "ORD-20261230-9703", "ORD-20261230-9704", "ORD-20261230-9705", "ORD-20261230-9706", "ORD-20261230-9707"},
			},
			{
				name:    "in_memory_shape_mocks_ord_date_num",
				kind:    models.HTTP,
				idField: "body.order_num",
				recIDs:  [7]string{"ORD-20261230-1701", "ORD-20261230-1702", "ORD-20261230-1703", "ORD-20261230-1704", "ORD-20261230-1705", "ORD-20261230-1706", "ORD-20261230-1707"},
				liveIDs: [7]string{"ORD-20261230-9701", "ORD-20261230-9702", "ORD-20261230-9703", "ORD-20261230-9704", "ORD-20261230-9705", "ORD-20261230-9706", "ORD-20261230-9707"},
				inMem:   true,
			},
		}

		for _, tc := range forms {
			gen++
			t.Run(tc.name, func(t *testing.T) {
				var all []*models.Mock
				cands := make([]*models.Mock, 7)
				// Pauses 1,4,5,6,7: started+finished inside same pause.
				// Pause 2: recIDs[1] started (spans to pause 3 finished).
				// Pause 3: recIDs[1] finished + recIDs[2] started+finished.
				for p := 1; p <= 7; p++ {
					if p == 2 {
						mS := mkPause(tc.kind, fmt.Sprintf("p%d-span-s", p), pauseTime(p, time.Second),
							map[string]string{tc.idField: tc.recIDs[1], "body.step": "started"}, nil, nil, nil)
						all = append(all, mS)
						cands[p-1] = mS
						continue
					}
					if p == 3 {
						mF := mkPause(tc.kind, fmt.Sprintf("p%d-span-f", p), pauseTime(p, 500*time.Millisecond),
							map[string]string{tc.idField: tc.recIDs[1], "body.step": "finished"}, nil, nil, nil)
						mS := mkPause(tc.kind, fmt.Sprintf("p%d-s", p), pauseTime(p, time.Second),
							map[string]string{tc.idField: tc.recIDs[2], "body.step": "started"}, nil, nil, nil)
						mE := mkPause(tc.kind, fmt.Sprintf("p%d-f", p), pauseTime(p, 2*time.Second),
							map[string]string{tc.idField: tc.recIDs[2], "body.step": "finished"}, nil, nil, nil)
						all = append(all, mF, mS, mE)
						cands[p-1] = mS
						continue
					}
					mS := mkPause(tc.kind, fmt.Sprintf("p%d-s", p), pauseTime(p, time.Second),
						map[string]string{tc.idField: tc.recIDs[p-1], "body.step": "started"}, nil, nil, nil)
					mF := mkPause(tc.kind, fmt.Sprintf("p%d-f", p), pauseTime(p, 2*time.Second),
						map[string]string{tc.idField: tc.recIDs[p-1], "body.step": "finished"}, nil, nil, nil)
					all = append(all, mS, mF)
					cands[p-1] = mS
				}

				db := newPauseMayServeStore(gen, sched, all, tc.inMem, nil)
				cfgBare := MayServeConfig{
					DB:               db,
					Kind:             tc.kind,
					ShapeMocks:       all,
					Extract:          extractSortedKVMockEntries,
					BareReceiptWrite: true,
				}
				for p := 0; p < 7; p++ {
					live := []ClearIDEntry{
						{Field: tc.idField, Value: tc.liveIDs[p]},
						{Field: "body.step", Value: "started"},
					}
					if !MayServe(cfgBare, cands[p], live) {
						t.Fatalf("pause %d (%s): bare-receipt ordspan MUST be served (7/7), got refused", p+1, tc.name)
					}
				}

				// Point 1: data-returning write (BareReceiptWrite=false) MUST stay refused.
				cfgData := cfgBare
				cfgData.BareReceiptWrite = false
				liveData := []ClearIDEntry{
					{Field: tc.idField, Value: tc.liveIDs[0]},
					{Field: "body.step", Value: "started"},
				}
				if MayServe(cfgData, cands[0], liveData) {
					t.Fatalf("%s: data-returning write (BareReceiptWrite=false) MUST stay refused", tc.name)
				}
			})
		}
	})

	// 2. ordspan2- (two long jobs in different pauses: p2->p3 and p6->p7) -> 7/7 served.
	t.Run("ordspan2_two_long_jobs_7of7_served", func(t *testing.T) {
		gen++
		var all []*models.Mock
		cands := make([]*models.Mock, 7)
		for p := 1; p <= 7; p++ {
			id := fmt.Sprintf("ORD-20261230-270%d", p)
			switch p {
			case 2:
				m := mkPause(models.HTTP, "p2-j1-s", pauseTime(2, time.Second),
					map[string]string{"body.order_num": "ORD-20261230-2702", "body.step": "started"}, nil, nil, nil)
				all = append(all, m)
				cands[p-1] = m
			case 3:
				mF := mkPause(models.HTTP, "p3-j1-f", pauseTime(3, 500*time.Millisecond),
					map[string]string{"body.order_num": "ORD-20261230-2702", "body.step": "finished"}, nil, nil, nil)
				mS := mkPause(models.HTTP, "p3-s", pauseTime(3, time.Second),
					map[string]string{"body.order_num": id, "body.step": "started"}, nil, nil, nil)
				all = append(all, mF, mS)
				cands[p-1] = mS
			case 6:
				m := mkPause(models.HTTP, "p6-j2-s", pauseTime(6, time.Second),
					map[string]string{"body.order_num": "ORD-20261230-2706", "body.step": "started"}, nil, nil, nil)
				all = append(all, m)
				cands[p-1] = m
			case 7:
				mF := mkPause(models.HTTP, "p7-j2-f", pauseTime(7, 500*time.Millisecond),
					map[string]string{"body.order_num": "ORD-20261230-2706", "body.step": "finished"}, nil, nil, nil)
				mS := mkPause(models.HTTP, "p7-s", pauseTime(7, time.Second),
					map[string]string{"body.order_num": id, "body.step": "started"}, nil, nil, nil)
				all = append(all, mF, mS)
				cands[p-1] = mS
			default:
				mS := mkPause(models.HTTP, fmt.Sprintf("p%d-s", p), pauseTime(p, time.Second),
					map[string]string{"body.order_num": id, "body.step": "started"}, nil, nil, nil)
				mF := mkPause(models.HTTP, fmt.Sprintf("p%d-f", p), pauseTime(p, 2*time.Second),
					map[string]string{"body.order_num": id, "body.step": "finished"}, nil, nil, nil)
				all = append(all, mS, mF)
				cands[p-1] = mS
			}
		}
		db := newPauseMayServeStore(gen, sched, all, false, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractSortedKVMockEntries, BareReceiptWrite: true}
		for p := 0; p < 7; p++ {
			live := []ClearIDEntry{
				{Field: "body.order_num", Value: fmt.Sprintf("ORD-20261230-870%d", p+1)},
				{Field: "body.step", Value: "started"},
			}
			if !MayServe(cfg, cands[p], live) {
				t.Fatalf("ordspan2 pause %d MUST be served", p+1)
			}
		}
	})

	// 3. ordspan3- (2 writes TWO tests apart: p2 started -> p4 finished) -> 7/7 served.
	t.Run("ordspan3_two_tests_apart_7of7_served", func(t *testing.T) {
		gen++
		var all []*models.Mock
		cands := make([]*models.Mock, 7)
		for p := 1; p <= 7; p++ {
			id := fmt.Sprintf("ORD-20261230-370%d", p)
			if p == 2 {
				m := mkPause(models.HTTP, "p2-long-s", pauseTime(2, time.Second),
					map[string]string{"body.order_num": "ORD-20261230-3702", "body.step": "started"}, nil, nil, nil)
				all = append(all, m)
				cands[p-1] = m
				continue
			}
			if p == 4 {
				mF := mkPause(models.HTTP, "p4-long-f", pauseTime(4, 500*time.Millisecond),
					map[string]string{"body.order_num": "ORD-20261230-3702", "body.step": "finished"}, nil, nil, nil)
				mS := mkPause(models.HTTP, "p4-s", pauseTime(4, time.Second),
					map[string]string{"body.order_num": id, "body.step": "started"}, nil, nil, nil)
				all = append(all, mF, mS)
				cands[p-1] = mS
				continue
			}
			mS := mkPause(models.HTTP, fmt.Sprintf("p%d-s", p), pauseTime(p, time.Second),
				map[string]string{"body.order_num": id, "body.step": "started"}, nil, nil, nil)
			all = append(all, mS)
			cands[p-1] = mS
		}
		db := newPauseMayServeStore(gen, sched, all, false, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractSortedKVMockEntries, BareReceiptWrite: true}
		for p := 0; p < 7; p++ {
			live := []ClearIDEntry{
				{Field: "body.order_num", Value: fmt.Sprintf("ORD-20261230-770%d", p+1)},
				{Field: "body.step", Value: "started"},
			}
			if !MayServe(cfg, cands[p], live) {
				t.Fatalf("ordspan3 pause %d MUST be served", p+1)
			}
		}
	})

	// 4. 3 writes over 3 pauses at any distance (p1 started, p3 progress, p6 finished) -> served.
	t.Run("three_pauses_started_progress_finished_served", func(t *testing.T) {
		gen++
		m1 := mkPause(models.HTTP, "p1-s", pauseTime(1, time.Second),
			map[string]string{"body.job_id": "job-4711", "body.step": "started"}, nil, nil, nil)
		m2 := mkPause(models.HTTP, "p3-p", pauseTime(3, time.Second),
			map[string]string{"body.job_id": "job-4711", "body.step": "progress"}, nil, nil, nil)
		m3 := mkPause(models.HTTP, "p6-f", pauseTime(6, time.Second),
			map[string]string{"body.job_id": "job-4711", "body.step": "finished"}, nil, nil, nil)
		mOther := mkPause(models.HTTP, "p2-o", pauseTime(2, time.Second),
			map[string]string{"body.job_id": "job-4712", "body.step": "started"}, nil, nil, nil)
		all := []*models.Mock{m1, mOther, m2, m3}
		db := newPauseMayServeStore(gen, sched, all, false, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractSortedKVMockEntries, BareReceiptWrite: true}
		if !MayServe(cfg, m1, []ClearIDEntry{{Field: "body.job_id", Value: "job-9911"}, {Field: "body.step", Value: "started"}}) {
			t.Fatal("3-pause started/progress/finished job MUST be served")
		}
	})

	// 5. Value in 4 pauses (even with 4 distinct clear words) -> REFUSED ("as today").
	t.Run("four_pauses_refused", func(t *testing.T) {
		gen++
		m1 := mkPause(models.HTTP, "p1-1", pauseTime(1, time.Second),
			map[string]string{"body.job_id": "job-4711", "body.step": "started"}, nil, nil, nil)
		m2 := mkPause(models.HTTP, "p2-2", pauseTime(2, time.Second),
			map[string]string{"body.job_id": "job-4711", "body.step": "running"}, nil, nil, nil)
		m3 := mkPause(models.HTTP, "p3-3", pauseTime(3, time.Second),
			map[string]string{"body.job_id": "job-4711", "body.step": "verifying"}, nil, nil, nil)
		m4 := mkPause(models.HTTP, "p4-4", pauseTime(4, time.Second),
			map[string]string{"body.job_id": "job-4711", "body.step": "finished"}, nil, nil, nil)
		mOther := mkPause(models.HTTP, "p5-o", pauseTime(5, time.Second),
			map[string]string{"body.job_id": "job-4712", "body.step": "started"}, nil, nil, nil)
		all := []*models.Mock{m1, m2, m3, m4, mOther}
		db := newPauseMayServeStore(gen, sched, all, false, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractSortedKVMockEntries, BareReceiptWrite: true}
		if MayServe(cfg, m1, []ClearIDEntry{{Field: "body.job_id", Value: "job-9999"}, {Field: "body.step", Value: "started"}}) {
			t.Fatal("value spanning 4 pauses MUST be refused")
		}
	})

	// 6. Same clear word in 2 pauses (even with moving timestamp, epoch, measured value,
	//    UUID req_id, prefixed trace_id, bare count, masked word/phone, and learned mark) -> REFUSED.
	t.Run("same_clear_word_in_two_pauses_with_ts_reqid_mask_mark_refused", func(t *testing.T) {
		gen++
		meta := map[string]string{
			mocknoise.PIIMetadataKey:       "v1",
			mocknoise.PIIFieldsMetadataKey: "phone: http.body.phone, name: http.body.contact_name",
		}
		reqNoise := map[string][]string{"body.region": {}}
		m1 := mkPause(models.HTTP, "p1-same", pauseTime(1, time.Second), map[string]string{
			"body.job_id":       "job-4711",
			"body.step":         "started",
			"body.ts":           "2026-12-30T10:00:11Z",
			"body.epoch_ms":     "1767088811000",
			"body.latency":      "120ms",
			"body.req_id":       "f47ac10b-58cc-4372-a567-0e02b2c3d4a1",
			"body.trace_id":     "req-1001",
			"body.count":        "1",
			"body.phone":        "+1-555-010-1111",
			"body.contact_name": "Alice",
			"body.region":       "eu",
		}, meta, nil, reqNoise)
		m2 := mkPause(models.HTTP, "p2-same", pauseTime(2, time.Second), map[string]string{
			"body.job_id":       "job-4711",
			"body.step":         "started",
			"body.ts":           "2026-12-30T10:00:31Z",
			"body.epoch_ms":     "1767088831000",
			"body.latency":      "245ms",
			"body.req_id":       "9b2e7f14-6d81-4c95-b308-7a1e5c4f92b2",
			"body.trace_id":     "req-1002",
			"body.count":        "2",
			"body.phone":        "+1-555-010-2222",
			"body.contact_name": "Bob",
			"body.region":       "us",
		}, meta, nil, reqNoise)
		mOther := mkPause(models.HTTP, "p3-other", pauseTime(3, time.Second), map[string]string{
			"body.job_id":       "job-4712",
			"body.step":         "started",
			"body.ts":           "2026-12-30T10:00:51Z",
			"body.epoch_ms":     "1767088851000",
			"body.latency":      "310ms",
			"body.req_id":       "3d6f8a21-c4e9-471b-8f52-19a7e3b6c0c3",
			"body.trace_id":     "req-1003",
			"body.count":        "3",
			"body.phone":        "+1-555-010-3333",
			"body.contact_name": "Carol",
			"body.region":       "ap",
		}, meta, nil, reqNoise)
		all := []*models.Mock{m1, m2, mOther}
		db := newPauseMayServeStore(gen, sched, all, false, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractSortedKVMockEntries, BareReceiptWrite: true}
		if MayServe(cfg, m1, []ClearIDEntry{
			{Field: "body.job_id", Value: "job-9999"},
			{Field: "body.step", Value: "started"},
			{Field: "body.ts", Value: "2026-12-30T11:00:11Z"},
			{Field: "body.epoch_ms", Value: "1767092411000"},
			{Field: "body.latency", Value: "199ms"},
			{Field: "body.req_id", Value: "e15c9b38-7a42-4d61-9b83-2c6f4e0a57b1"},
			{Field: "body.trace_id", Value: "req-9999"},
			{Field: "body.count", Value: "9"},
			{Field: "body.phone", Value: "+1-555-099-9999"},
			{Field: "body.contact_name", Value: "Dave"},
			{Field: "body.region", Value: "eu"},
		}) {
			t.Fatal("same clear word in two pauses (differing only by ts/epoch/measured/req_id/count/mask/mark) MUST be refused")
		}
	})

	// 7. Same clear word twice in p1 + different clear word in p2 -> REFUSED.
	t.Run("same_clear_word_twice_in_p1_plus_p2_refused", func(t *testing.T) {
		gen++
		m1a := mkPause(models.HTTP, "p1-a", pauseTime(1, time.Second),
			map[string]string{"body.job_id": "job-4711", "body.step": "started"}, nil, nil, nil)
		m1b := mkPause(models.HTTP, "p1-b", pauseTime(1, 2*time.Second),
			map[string]string{"body.job_id": "job-4711", "body.step": "started"}, nil, nil, nil)
		m2 := mkPause(models.HTTP, "p2-f", pauseTime(2, time.Second),
			map[string]string{"body.job_id": "job-4711", "body.step": "finished"}, nil, nil, nil)
		mOther := mkPause(models.HTTP, "p3-o", pauseTime(3, time.Second),
			map[string]string{"body.job_id": "job-4712", "body.step": "started"}, nil, nil, nil)
		all := []*models.Mock{m1a, m1b, m2, mOther}
		db := newPauseMayServeStore(gen, sched, all, false, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractSortedKVMockEntries, BareReceiptWrite: true}
		if MayServe(cfg, m1a, []ClearIDEntry{{Field: "body.job_id", Value: "job-9999"}, {Field: "body.step", Value: "started"}}) {
			t.Fatal("duplicate clear rest (even within p1) plus p2 MUST be refused")
		}
	})

	// 8. Value in a TEST + a PAUSE (t1 started, p1 finished) -> REFUSED ("in no test").
	t.Run("test_plus_pause_refused", func(t *testing.T) {
		gen++
		mT1 := mkPause(models.HTTP, "t1-s", testTime(1, time.Second),
			map[string]string{"body.job_id": "job-4711", "body.step": "started"}, nil, nil, nil)
		mP1 := mkPause(models.HTTP, "p1-f", pauseTime(1, time.Second),
			map[string]string{"body.job_id": "job-4711", "body.step": "finished"}, nil, nil, nil)
		mP2 := mkPause(models.HTTP, "p2-o", pauseTime(2, time.Second),
			map[string]string{"body.job_id": "job-4712", "body.step": "started"}, nil, nil, nil)
		all := []*models.Mock{mT1, mP1, mP2}
		db := newPauseMayServeStore(gen, sched, all, false, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractSortedKVMockEntries, BareReceiptWrite: true}
		if MayServe(cfg, mP1, []ClearIDEntry{{Field: "body.job_id", Value: "job-9999"}, {Field: "body.step", Value: "finished"}}) {
			t.Fatal("value standing in a test + a pause MUST be refused")
		}
	})

	// 8b. Value in APP START (before first test) + a PAUSE -> REFUSED.
	t.Run("app_start_plus_pause_refused", func(t *testing.T) {
		gen++
		mStart := mkPause(models.HTTP, "start-s", base.Add(-5*time.Second),
			map[string]string{"body.job_id": "job-4711", "body.step": "started"}, nil, nil, nil)
		mP1 := mkPause(models.HTTP, "p1-f", pauseTime(1, time.Second),
			map[string]string{"body.job_id": "job-4711", "body.step": "finished"}, nil, nil, nil)
		mP2 := mkPause(models.HTTP, "p2-o", pauseTime(2, time.Second),
			map[string]string{"body.job_id": "job-4712", "body.step": "started"}, nil, nil, nil)
		all := []*models.Mock{mStart, mP1, mP2}
		db := newPauseMayServeStore(gen, sched, all, false, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractSortedKVMockEntries, BareReceiptWrite: true}
		if MayServe(cfg, mP1, []ClearIDEntry{{Field: "body.job_id", Value: "job-9999"}, {Field: "body.step", Value: "finished"}}) {
			t.Fatal("value standing in app start + a pause MUST be refused")
		}
	})

	// 9. WHO field (customer) with cust-24567 OR UUID OR ORD-prefix created p1 / updated p2 -> REFUSED.
	//    Positional slot (parameters.1) with WHO value prefix (cust-24567, user-4711) -> REFUSED.
	//    Bare plain number (24567) and pure-letter word (acme) -> REFUSED.
	t.Run("who_fields_who_prefixes_bare_numbers_pure_words_refused", func(t *testing.T) {
		negCases := []struct {
			name    string
			field   string
			valA    string
			valB    string
			valLive string
		}{
			{"who_field_cust_prefix", "body.customer", "cust-24567", "cust-88888", "cust-99999"},
			{"who_field_ord_prefix", "body.customer_id", "ORD-20261230-1702", "ORD-20261230-1703", "ORD-20261230-9999"},
			{"who_field_cust_uuid", "body.customer", "f47ac10b-58cc-4372-a567-0e02b2c3d4a1", "9b2e7f14-6d81-4c95-b308-7a1e5c4f92b2", "e15c9b38-7a42-4d61-9b83-2c6f4e0a57b1"},
			{"positional_who_prefix_cust", "body.parameters.1", "cust-24567", "cust-88888", "cust-99999"},
			{"positional_who_prefix_user", "body.parameters.1", "user-4711", "user-4712", "user-9999"},
			{"positional_who_prefix_tenant_uuid", "args.1", "tenant-f47ac10b-58cc-4372-a567-0e02b2c3d4a1", "tenant-9b2e7f14-6d81-4c95-b308-7a1e5c4f92b2", "tenant-e15c9b38-7a42-4d61-9b83-2c6f4e0a57b1"},
			{"bare_plain_number", "body.job_id", "24567", "88888", "99999"},
			{"pure_letter_word", "body.job_id", "acme", "globex", "initech"},
		}
		for _, tc := range negCases {
			gen++
			t.Run(tc.name, func(t *testing.T) {
				m1 := mkPause(models.HTTP, "p1-c", pauseTime(1, time.Second),
					map[string]string{tc.field: tc.valA, "body.state": "created"}, nil, nil, nil)
				m2 := mkPause(models.HTTP, "p2-u", pauseTime(2, time.Second),
					map[string]string{tc.field: tc.valA, "body.state": "updated"}, nil, nil, nil)
				m3 := mkPause(models.HTTP, "p3-b", pauseTime(3, time.Second),
					map[string]string{tc.field: tc.valB, "body.state": "created"}, nil, nil, nil)
				all := []*models.Mock{m1, m2, m3}
				db := newPauseMayServeStore(gen, sched, all, false, nil)
				cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractSortedKVMockEntries, BareReceiptWrite: true}
				if MayServe(cfg, m1, []ClearIDEntry{{Field: tc.field, Value: tc.valLive}, {Field: "body.state", Value: "created"}}) {
					t.Fatalf("%s (%s=%s): stranger %s MUST be refused", tc.name, tc.field, tc.valA, tc.valLive)
				}
			})
		}
	})

	// 10. Origin check unchanged: inbound-origin job-4711 spanning p1/p2 refuses foreign live job-9999.
	t.Run("origin_check_inbound_still_refuses_foreign_live", func(t *testing.T) {
		gen++
		ks := dynamicval.NewKnownSet()
		ks.Add("job-4711")
		m1 := mkPause(models.HTTP, "p1-in", pauseTime(1, time.Second),
			map[string]string{"body.job_id": "job-4711", "body.step": "started"}, nil, nil, nil)
		m2 := mkPause(models.HTTP, "p2-in", pauseTime(2, time.Second),
			map[string]string{"body.job_id": "job-4711", "body.step": "finished"}, nil, nil, nil)
		m3 := mkPause(models.HTTP, "p3-in", pauseTime(3, time.Second),
			map[string]string{"body.job_id": "job-4712", "body.step": "started"}, nil, nil, nil)
		all := []*models.Mock{m1, m2, m3}
		db := newPauseMayServeStore(gen, sched, all, false, ks)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractSortedKVMockEntries, BareReceiptWrite: true}
		if MayServe(cfg, m1, []ClearIDEntry{{Field: "body.job_id", Value: "job-9999"}, {Field: "body.step", Value: "started"}}) {
			t.Fatal("inbound-origin job-4711 MUST refuse foreign live job-9999")
		}
	})
}

// TestMayServe_JobAcrossTest_30kRecordingsCost verifies that a 30,000-recording
// masked pause shape bounds clear-rest hash computation on the first call
// (stopping after crossBucketIncomplete or per-value span disqualification) and
// incurs zero rescans and zero rest-hash recomputations across 200 concurrent
// callers.
func TestMayServe_JobAcrossTest_30kRecordingsCost(t *testing.T) {
	const (
		totalRecordings   = 30000
		concurrentCallers = 200
	)
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	sched, pauseTime, _ := buildPauseSchedule(base, 6)
	meta := map[string]string{
		mocknoise.PIIMetadataKey:       "v1",
		mocknoise.PIIFieldsMetadataKey: "email: http.body.email",
	}

	var restHashCount atomic.Int64
	prevHook := jobSpanRestHashHookForTest
	jobSpanRestHashHookForTest = func() {
		restHashCount.Add(1)
	}
	t.Cleanup(func() {
		jobSpanRestHashHookForTest = prevHook
	})

	t.Run("disk_backed_30k_distinct_masked_email", func(t *testing.T) {
		restHashCount.Store(0)
		all := make([]*models.Mock, totalRecordings)
		for i := 0; i < totalRecordings; i++ {
			p := (i % 4) + 1
			all[i] = makeMayServeKindMock(
				models.HTTP,
				fmt.Sprintf("p%d-d-%05d", p, i),
				pauseTime(p, time.Duration(i%5000)*time.Millisecond),
				map[string]string{
					"body.order_num": fmt.Sprintf("ORD-20261230-%05d", i+1),
					"body.step":      "started",
					"body.email":     fmt.Sprintf("user%d@example.com", i+1),
				},
				meta,
				nil,
			)
		}
		db := newPauseMayServeStore(31001, sched, all, false, nil)
		cfg := MayServeConfig{
			DB:               db,
			Kind:             models.HTTP,
			Extract:          extractSortedKVMockEntries,
			BareReceiptWrite: true,
		}
		firstLive := []ClearIDEntry{
			{Field: "body.order_num", Value: "ORD-20261230-99001"},
			{Field: "body.step", Value: "started"},
			{Field: "body.email", Value: "live0@example.com"},
		}
		if !MayServe(cfg, all[0], firstLive) {
			t.Fatal("first call on 30k distinct masked pause shape MUST be served")
		}
		firstRanges := db.rangeCalls.Load()
		firstLoads := db.totalLoads.Load()
		firstRestHashes := restHashCount.Load()
		if firstRanges != 1 {
			t.Fatalf("first call rangeCalls = %d, want 1", firstRanges)
		}
		if firstLoads != totalRecordings {
			t.Fatalf("first call totalLoads = %d, want %d", firstLoads, totalRecordings)
		}
		if firstRestHashes != totalRecordings {
			t.Fatalf("first call restHashComputed = %d, want exact %d (1 per recording; maxMaskedFallbackFieldDistinct=%d)", firstRestHashes, totalRecordings, maxMaskedFallbackFieldDistinct)
		}

		// 200 callers at once must hit the cached summary with zero rescans
		// and zero rest-hash computations.
		start := make(chan struct{})
		var wg sync.WaitGroup
		var refused atomic.Int64
		for c := 0; c < concurrentCallers; c++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				live := []ClearIDEntry{
					{Field: "body.order_num", Value: fmt.Sprintf("ORD-20261230-%05d", 80000+idx)},
					{Field: "body.step", Value: "started"},
					{Field: "body.email", Value: fmt.Sprintf("live%d@example.com", idx)},
				}
				<-start
				if !MayServe(cfg, all[idx], live) {
					refused.Add(1)
				}
			}(c)
		}
		close(start)
		wg.Wait()

		if refused.Load() != 0 {
			t.Fatalf("200 concurrent callers: %d unexpectedly refused", refused.Load())
		}
		if got := db.rangeCalls.Load() - firstRanges; got != 0 {
			t.Fatalf("200 concurrent callers extra rangeCalls = %d, want 0", got)
		}
		if got := db.totalLoads.Load() - firstLoads; got != 0 {
			t.Fatalf("200 concurrent callers extra totalLoads = %d, want 0", got)
		}
		if got := restHashCount.Load() - firstRestHashes; got != 0 {
			t.Fatalf("200 concurrent callers extra restHashComputed = %d, want 0", got)
		}
	})

	t.Run("disk_backed_30k_repeating_10_values_masked_email", func(t *testing.T) {
		restHashCount.Store(0)
		const numIDs = 10
		steps := []string{"started", "running", "verifying", "finished"}
		all := make([]*models.Mock, totalRecordings)
		for i := 0; i < totalRecordings; i++ {
			idIdx := i % numIDs
			p := ((i / numIDs) % 4) + 1
			all[i] = makeMayServeKindMock(
				models.HTTP,
				fmt.Sprintf("p%d-r-%05d", p, i),
				pauseTime(p, time.Duration(i%5000)*time.Millisecond),
				map[string]string{
					"body.job_id": fmt.Sprintf("job-%04d", idIdx+1),
					"body.step":   steps[p-1],
					"body.email":  fmt.Sprintf("user%d@example.com", i+1),
				},
				meta,
				nil,
			)
		}
		db := newPauseMayServeStore(31002, sched, all, false, nil)
		cfg := MayServeConfig{
			DB:               db,
			Kind:             models.HTTP,
			Extract:          extractSortedKVMockEntries,
			BareReceiptWrite: true,
		}
		firstLive := []ClearIDEntry{
			{Field: "body.job_id", Value: "job-9999"},
			{Field: "body.step", Value: "started"},
			{Field: "body.email", Value: "live0@example.com"},
		}
		if MayServe(cfg, all[0], firstLive) {
			t.Fatal("first call on 30k repeating 4-pause shape MUST be refused")
		}
		firstRanges := db.rangeCalls.Load()
		firstLoads := db.totalLoads.Load()
		firstRestHashes := restHashCount.Load()
		if firstRanges != 1 {
			t.Fatalf("first call rangeCalls = %d, want 1", firstRanges)
		}
		if firstLoads != totalRecordings {
			t.Fatalf("first call totalLoads = %d, want %d", firstLoads, totalRecordings)
		}
		maxRepeatHashes := int64(numIDs * (maxJobSpanRests + 1))
		if firstRestHashes == 0 || firstRestHashes > maxRepeatHashes {
			t.Fatalf("first call restHashComputed = %d, want in [1, %d] (must stop once spanDisqual=true)", firstRestHashes, maxRepeatHashes)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		var served atomic.Int64
		for c := 0; c < concurrentCallers; c++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				live := []ClearIDEntry{
					{Field: "body.job_id", Value: fmt.Sprintf("job-%04d", 9000+idx)},
					{Field: "body.step", Value: "started"},
					{Field: "body.email", Value: fmt.Sprintf("live%d@example.com", idx)},
				}
				<-start
				if MayServe(cfg, all[idx], live) {
					served.Add(1)
				}
			}(c)
		}
		close(start)
		wg.Wait()

		if served.Load() != 0 {
			t.Fatalf("200 concurrent callers: %d unexpectedly served on 4-pause repeating shape", served.Load())
		}
		if got := db.rangeCalls.Load() - firstRanges; got != 0 {
			t.Fatalf("200 concurrent callers extra rangeCalls = %d, want 0", got)
		}
		if got := db.totalLoads.Load() - firstLoads; got != 0 {
			t.Fatalf("200 concurrent callers extra totalLoads = %d, want 0", got)
		}
		if got := restHashCount.Load() - firstRestHashes; got != 0 {
			t.Fatalf("200 concurrent callers extra restHashComputed = %d, want 0", got)
		}
	})

	t.Run("in_memory_30k_distinct_masked_email", func(t *testing.T) {
		restHashCount.Store(0)
		var extractCount atomic.Int64
		countingExtract := func(m *models.Mock) []ClearIDEntry {
			extractCount.Add(1)
			return extractSortedKVMockEntries(m)
		}
		all := make([]*models.Mock, totalRecordings)
		for i := 0; i < totalRecordings; i++ {
			p := (i % 4) + 1
			all[i] = makeMayServeKindMock(
				models.HTTP,
				fmt.Sprintf("p%d-m-%05d", p, i),
				pauseTime(p, time.Duration(i%5000)*time.Millisecond),
				map[string]string{
					"body.order_num": fmt.Sprintf("ORD-20261230-%05d", i+1),
					"body.step":      "started",
					"body.email":     fmt.Sprintf("user%d@example.com", i+1),
				},
				meta,
				nil,
			)
		}
		db := newPauseMayServeStore(31003, sched, all, true, nil)
		cfg := MayServeConfig{
			DB:               db,
			Kind:             models.HTTP,
			ShapeMocks:       all,
			Extract:          countingExtract,
			BareReceiptWrite: true,
		}
		firstLive := []ClearIDEntry{
			{Field: "body.order_num", Value: "ORD-20261230-99001"},
			{Field: "body.step", Value: "started"},
			{Field: "body.email", Value: "live0@example.com"},
		}
		if !MayServe(cfg, all[0], firstLive) {
			t.Fatal("first call on in-memory 30k masked pause shape MUST be served")
		}
		firstExtracts := extractCount.Load()
		firstRestHashes := restHashCount.Load()
		if firstRestHashes != totalRecordings {
			t.Fatalf("first call in-memory restHashComputed = %d, want exact %d (1 per recording; maxMaskedFallbackFieldDistinct=%d)", firstRestHashes, totalRecordings, maxMaskedFallbackFieldDistinct)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		var refused atomic.Int64
		for c := 0; c < concurrentCallers; c++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				live := []ClearIDEntry{
					{Field: "body.order_num", Value: fmt.Sprintf("ORD-20261230-%05d", 80000+idx)},
					{Field: "body.step", Value: "started"},
					{Field: "body.email", Value: fmt.Sprintf("live%d@example.com", idx)},
				}
				<-start
				if !MayServe(cfg, all[idx], live) {
					refused.Add(1)
				}
			}(c)
		}
		close(start)
		wg.Wait()

		if refused.Load() != 0 {
			t.Fatalf("200 concurrent in-memory callers: %d unexpectedly refused", refused.Load())
		}
		if got := restHashCount.Load() - firstRestHashes; got != 0 {
			t.Fatalf("200 concurrent in-memory callers extra restHashComputed = %d, want 0", got)
		}
		// At most candidate + probeMock extraction per caller (no O(30k) rescan).
		if got := extractCount.Load() - firstExtracts; got > int64(concurrentCallers*2) {
			t.Fatalf("200 concurrent in-memory callers extra extractCalls = %d, want <= %d", got, concurrentCallers*2)
		}
	})
}
