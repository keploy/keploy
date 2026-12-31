package generic

import (
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeTDSBodyKeyMock(name string, req, resp []byte, ts time.Time, isFiltered bool) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"connID": "0",
				"type":   "config",
			},
			GenericRequests: []models.Payload{
				{
					Origin: models.FromClient,
					Message: []models.OutputBinary{
						{
							Type: "binary",
							Data: base64.StdEncoding.EncodeToString(req),
						},
					},
				},
			},
			GenericResponses: []models.Payload{
				{
					Origin: models.FromServer,
					Message: []models.OutputBinary{
						{
							Type: "binary",
							Data: base64.StdEncoding.EncodeToString(resp),
						},
					},
				},
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: isFiltered,
		},
	}
}

func buildTDSSelectPacket(idVal, dayStr string) []byte {
	sql := fmt.Sprintf("SELECT value FROM own WHERE id = '%s' AND '%s' = '%s'", idVal, dayStr, dayStr)
	return mk0937TDSBatch(sql)
}

func buildTDSJSONListPacket(uuidVal, dayStr string) []byte {
	sql := fmt.Sprintf(`SELECT value FROM own WHERE payload = '{"ids":["%s","11111111-1111-4111-8111-111111111111"],"day":"%s"}'`, uuidVal, dayStr)
	return mk0937TDSBatch(sql)
}

func buildTDSRowResp(val string) []byte {
	// Realistic TDS TABULAR RESPONSE (type 0x04, EOM 0x01) carrying row bytes.
	payload := append([]byte{0x81, 0x01, 0x00}, []byte(val)...)
	payload = append(payload, 0xfe, 0x00, 0x00, 0xe0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00)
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

// TestGenericAndTDS_DecodeGeneric_SplitTDSHeaderPastQuietWindow proves that
// when a client writes an 8-byte TDS header and pauses past quietWindow (10 ms)
// before the remaining body bytes arrive, decodeGeneric waits for the declared
// TDS packet length instead of cutting at 8 bytes and tearing down the socket.
func TestGenericAndTDS_DecodeGeneric_SplitTDSHeaderPastQuietWindow(t *testing.T) {
	recTS := time.Date(2026, 12, 28, 8, 23, 20, 0, time.UTC)
	req := buildTDSSelectPacket("59e711d1-52de-4bec-a304-a8c2ecaf9f0f", "2026-12-28")
	if len(req) <= 32 {
		t.Fatalf("unexpected short TDS packet len=%d", len(req))
	}
	wantResp := buildTDSRowResp("own-59e711d1-52de-4bec-a304-a8c2ecaf9f0f")
	mk := makeTDSBodyKeyMock("tds-split-1", req, wantResp, recTS, false)

	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
	})
	db := newSharedWriteScanKeptMockDB(nil, []*models.Mock{mk}, map[string]bool{mk.Name: true}, sched, 0, true)
	db.now = recTS.Add(24 * time.Hour)

	clientSide, proxySide := tcpPair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- decodeGeneric(ctx, zap.NewNop(), req[:8], proxySide, nil, db, models.OutgoingOptions{})
	}()

	// Pause longer than quietWindow (10 ms) between the 8-byte TDS header and
	// the remainder of the packet.
	time.Sleep(25 * time.Millisecond)
	if _, err := clientSide.Write(req[8:]); err != nil {
		t.Fatalf("write TDS body tail: %v", err)
	}

	_ = clientSide.SetReadDeadline(time.Now().Add(2 * time.Second))
	got := make([]byte, len(wantResp)+32)
	n, err := clientSide.Read(got)
	_ = clientSide.Close()
	if err != nil {
		t.Fatalf("split TDS header+body failed (cut at 8 bytes on quietWindow): %v", err)
	}
	if n != len(wantResp) || string(got[:n]) != string(wantResp) {
		t.Fatalf("got %d bytes, want %d exact TDS response bytes", n, len(wantResp))
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("decodeGeneric returned error on clean close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("decodeGeneric did not exit after client close")
	}
}

// TestGenericAndTDS_BareReceiptWrite_SameSuffixSiblingReuse_Deterministic
// reproduces the 1/200 concurrent reuse race deterministically: an unused
// sibling sharing 34/36 UUID bytes with the live call fails bare-receipt
// admission and must never block reuse of an already-spent sibling that fits.
func TestGenericAndTDS_BareReceiptWrite_SameSuffixSiblingReuse_Deterministic(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})

	pool := make([]*models.Mock, 0, 42)
	bgNames := make(map[string]bool, 42)
	for i := 0; i < 40; i++ {
		nm := fmt.Sprintf("br-other-%03d", i)
		uid := fmt.Sprintf("110e8400-e29b-41d4-a716-%012d", i+1)
		pool = append(pool, makePlainLineGenericMock(nm, fmt.Sprintf("WRITE shedlock tenant-other %s 2026-12-27\n", uid), "OK\n", recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond), false))
		bgNames[nm] = true
	}
	m0 := makePlainLineGenericMock("br-target-000", "WRITE shedlock tenant-target 220e8400-e29b-41d4-a716-000000000001 2026-12-27\n", "OK\n", recTS.Add(22*time.Second), false)
	m1 := makePlainLineGenericMock("br-target-001", "WRITE shedlock tenant-target 220e8400-e29b-41d4-a716-000000000002 2026-12-27\n", "OK\n", recTS.Add(22*time.Second+time.Millisecond), false)
	pool = append(pool, m0, m1)
	bgNames[m0.Name] = true
	bgNames[m1.Name] = true

	for _, outside := range []bool{true, false} {
		name := "open"
		if outside {
			name = "gap"
		}
		t.Run(name, func(t *testing.T) {
			db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
			db.now = liveNow
			if ok := db.UpdateUnFilteredMock(m1, m1); !ok {
				t.Fatal("failed to pre-spend br-target-001")
			}
			live := []byte("WRITE shedlock tenant-target 990e8400-e29b-41d4-a716-000000000001 2026-12-28\n")
			ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
			if err != nil || !ok || len(resp) == 0 {
				t.Fatalf("%s: same-suffix bare-receipt write refused (ok=%v err=%v); must reuse spent sibling br-target-001", name, ok, err)
			}
		})
	}
}

type exactNoPoolTestDB struct {
	integrations.MockMemDb
	unfiltered []*models.Mock
}

func (d *exactNoPoolTestDB) GetFilteredMocks() ([]*models.Mock, error)   { return nil, nil }
func (d *exactNoPoolTestDB) GetUnFilteredMocks() ([]*models.Mock, error) { return d.unfiltered, nil }
func (d *exactNoPoolTestDB) GetPerTestMocks() ([]*models.Mock, error)    { return nil, nil }
func (d *exactNoPoolTestDB) GetSessionMocks() ([]*models.Mock, error)    { return d.unfiltered, nil }
func (d *exactNoPoolTestDB) UpdateFilteredMock(*models.Mock, *models.Mock) bool {
	return true
}
func (d *exactNoPoolTestDB) UpdateUnFilteredMock(*models.Mock, *models.Mock) bool {
	return true
}
func (d *exactNoPoolTestDB) DeleteFilteredMock(models.Mock) bool   { return true }
func (d *exactNoPoolTestDB) DeleteUnFilteredMock(models.Mock) bool { return true }
func (d *exactNoPoolTestDB) ClaimOnce(string) bool                 { return true }
func (d *exactNoPoolTestDB) CurrentTestWindow() (time.Time, time.Time) {
	return time.Time{}, time.Time{}
}
func (d *exactNoPoolTestDB) ExactMatchingArmed() bool { return true }
func (d *exactNoPoolTestDB) OutsideTestView() bool    { return false }

// TestGenericAndTDS_ExactMatching_OpenWithoutPoolSkipsBinarySimilarity proves
// that when ExactMatching(db) is enabled during an open test, fuzzyMatch never
// falls through to Jaccard similarity.
func TestGenericAndTDS_ExactMatching_OpenWithoutPoolSkipsBinarySimilarity(t *testing.T) {
	rec := makePlainLineGenericMock(
		"rec-1",
		"READ catalog item-alpha-11111111-bbbb-cccc-dddd-eeeeeeeeeeee extra-static-payload\n",
		"row-alpha\n",
		time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC),
		false,
	)
	db := &exactNoPoolTestDB{unfiltered: []*models.Mock{rec}}
	live := []byte("READ catalog item-beta-11111111-bbbb-cccc-dddd-eeeeeeeeeeee extra-static-payload\n")
	ok, resp, err := fuzzyMatch(context.Background(), zap.NewNop(), [][]byte{live}, db)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if ok || len(resp) > 0 {
		t.Fatalf("strict mode served Jaccard similarity match during open test (ok=%v resp=%v)", ok, resp)
	}
}

func buildTDSCustQueryPacket(reqUUID, custUUID, dayStr string) []byte {
	sql := fmt.Sprintf(
		`SELECT o.value FROM own o JOIN OPENJSON('{"request_id":"%s","filters":[{"field":"customer_id","value":"%s"},{"field":"status","value":"open"}]}', '$.filters') WITH (field NVARCHAR(32), value NVARCHAR(64)) f ON o.id = f.value AND f.field = N'customer_id' WHERE '%s' = '%s'`,
		reqUUID, custUUID, dayStr, dayStr,
	)
	return mk0937TDSBatch(sql)
}

// TestGenericAndTDS_SQLServer_CustomerCell_200RecordedCustomers_BothStates
// verifies that 200 recorded customers spread across 3 pauses calling with a
// fresh request_id and unchanged customer_id filter list all receive their own
// recorded row (200/200, 0 foreign rows) in both between-tests and open states
// for 1 caller and 200 concurrent callers, using BodyKeyIndex (1..2 builds,
// <=64 candidate loads/call).
func TestGenericAndTDS_SQLServer_CustomerCell_200RecordedCustomers_BothStates(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 8, 23, 20, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
		{TestCase: "test-3", Start: recTS.Add(50 * time.Second), End: recTS.Add(60 * time.Second)},
	})

	pool := make([]*models.Mock, 0, 1900)
	bgNames := make(map[string]bool, 1900)
	pauseOffsets := []time.Duration{
		21 * time.Second,
		41 * time.Second,
		61 * time.Second,
	}
	for i := 0; i < 200; i++ {
		nm := fmt.Sprintf("tds-cust-%03d", i)
		recReqUID := fmt.Sprintf("110e8400-e29b-41d4-a716-%012d", i+1)
		custUID := fmt.Sprintf("220e8400-e29b-41d4-a716-%012d", i+1)
		ts := recTS.Add(pauseOffsets[i%3] + time.Duration(i)*time.Millisecond)
		req := buildTDSCustQueryPacket(recReqUID, custUID, "2026-12-28")
		resp := buildTDSRowResp(fmt.Sprintf("own-%03d", i))
		pool = append(pool, makeTDSBodyKeyMock(nm, req, resp, ts, false))
		bgNames[nm] = true
	}
	for i := 0; i < 1700; i++ {
		nm := fmt.Sprintf("tds-bg-%04d", i)
		recReqUID := fmt.Sprintf("330e8400-e29b-41d4-a716-%012d", i+1)
		custUID := fmt.Sprintf("440e8400-e29b-41d4-a716-%012d", i+1)
		ts := recTS.Add(pauseOffsets[i%3] + time.Duration(300+i)*time.Millisecond)
		req := buildTDSCustQueryPacket(recReqUID, custUID, "2026-12-28")
		resp := buildTDSRowResp(fmt.Sprintf("bg-%04d", i))
		pool = append(pool, makeTDSBodyKeyMock(nm, req, resp, ts, false))
		bgNames[nm] = true
	}

	for _, outside := range []bool{true, false} {
		state := "open"
		if outside {
			state = "gap"
		}
		t.Run(state, func(t *testing.T) {
			ResetGenericBodyKeyStats()
			db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
			db.now = liveNow

			for i := 0; i < 200; i++ {
				liveReqUID := fmt.Sprintf("880e8400-e29b-41d4-a716-%012d", i+1)
				custUID := fmt.Sprintf("220e8400-e29b-41d4-a716-%012d", i+1)
				live := buildTDSCustQueryPacket(liveReqUID, custUID, "2026-12-29")
				ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
				if err != nil || !ok || len(resp) == 0 {
					t.Fatalf("%s 1c cust %d (pause %d) refused: ok=%v err=%v", state, i, 1+i%3, ok, err)
				}
				rawResp, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
				wantRow := fmt.Sprintf("own-%03d", i)
				if !bytesContainsStr(rawResp, wantRow) {
					t.Fatalf("%s 1c cust %d got wrong row (want %q)", state, i, wantRow)
				}
			}
			st1 := GetGenericBodyKeyStatsSnapshot()
			if st1.Builds == 0 || st1.Builds > 2 {
				t.Fatalf("%s 1c Builds=%d, want 1..2", state, st1.Builds)
			}
			if avg := st1.CandidateLoads / 200; avg > integrations.MaxBodyKeyLoadLimit {
				t.Fatalf("%s 1c avg loads/call=%d > %d", state, avg, integrations.MaxBodyKeyLoadLimit)
			}

			buildsBefore := st1.Builds
			var wg sync.WaitGroup
			var errs atomic.Int64
			var wrong atomic.Int64
			start := make(chan struct{})
			for c := 0; c < 200; c++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					liveReqUID := fmt.Sprintf("990e8400-e29b-41d4-a716-%012d", idx+1)
					custUID := fmt.Sprintf("220e8400-e29b-41d4-a716-%012d", idx+1)
					live := buildTDSCustQueryPacket(liveReqUID, custUID, "2026-12-29")
					ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
					if err != nil || !ok || len(resp) == 0 {
						errs.Add(1)
						return
					}
					rawResp, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
					if !bytesContainsStr(rawResp, fmt.Sprintf("own-%03d", idx)) {
						wrong.Add(1)
					}
				}(c)
			}
			close(start)
			wg.Wait()
			if e, w := errs.Load(), wrong.Load(); e != 0 || w != 0 {
				t.Fatalf("%s 200c: errs=%d wrong=%d (want 0/0)", state, e, w)
			}
			if after := GetGenericBodyKeyStatsSnapshot().Builds; after != buildsBefore {
				t.Fatalf("%s 200c triggered rebuild: before=%d after=%d", state, buildsBefore, after)
			}

			liveUnknown := buildTDSCustQueryPacket("aa0e8400-e29b-41d4-a716-000000000999", "ff0e8400-e29b-41d4-a716-000000000999", "2026-12-29")
			okUnk, _, _ := fuzzyMatch(ctx, logger, [][]byte{liveUnknown}, db)
			if okUnk {
				t.Fatalf("%s: never-recorded customer UUID in filter list was answered (must refuse)", state)
			}
		})
	}
}

func bytesContainsStr(b []byte, sub string) bool {
	if len(sub) == 0 || len(b) < len(sub) {
		return false
	}
	for i := 0; i+len(sub) <= len(b); i++ {
		if string(b[i:i+len(sub)]) == sub {
			return true
		}
	}
	return false
}

// TestGenericAndTDS_Poll99_NewRequestID_PendingThenDone verifies that a 100-step
// poll sequence (99 "pending" recordings followed by 1 "done" recording, each
// carrying a distinct per-call request_id) serves 99 "pending" answers and then
// repeats "done" for polls 100..102 in both between-tests and open states for
// Generic KV, Generic JSON, and SQL Server TDS queries.
func TestGenericAndTDS_Poll99_NewRequestID_PendingThenDone(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 8, 23, 20, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})

	type pollCase struct {
		name      string
		isTDS     bool
		buildReq  func(reqUID, day string) []byte
		buildResp func(label string) []byte
		checkResp func(resp []models.Payload, want string) bool
	}
	cases := []pollCase{
		{
			name: "generic_kv_request_id",
			buildReq: func(reqUID, day string) []byte {
				return []byte(fmt.Sprintf("READ own 1000001 request_id=%s %s\n", reqUID, day))
			},
			buildResp: func(label string) []byte {
				return []byte(label + "\n")
			},
			checkResp: func(resp []models.Payload, want string) bool {
				if len(resp) == 0 || len(resp[0].Message) == 0 {
					return false
				}
				return strings.TrimSpace(resp[0].Message[0].Data) == want
			},
		},
		{
			name: "generic_json_request_id",
			buildReq: func(reqUID, day string) []byte {
				return []byte(fmt.Sprintf("READ own {\"request_id\":\"%s\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"220e8400-e29b-41d4-a716-000000000001\"},{\"field\":\"status\",\"value\":\"open\"}]} %s\n", reqUID, day))
			},
			buildResp: func(label string) []byte {
				return []byte(label + "\n")
			},
			checkResp: func(resp []models.Payload, want string) bool {
				if len(resp) == 0 || len(resp[0].Message) == 0 {
					return false
				}
				return strings.TrimSpace(resp[0].Message[0].Data) == want
			},
		},
		{
			name:  "tds_openjson_request_id",
			isTDS: true,
			buildReq: func(reqUID, day string) []byte {
				return buildTDSCustQueryPacket(reqUID, "220e8400-e29b-41d4-a716-000000000001", day)
			},
			buildResp: func(label string) []byte {
				return buildTDSRowResp(label)
			},
			checkResp: func(resp []models.Payload, want string) bool {
				if len(resp) == 0 || len(resp[0].Message) == 0 {
					return false
				}
				raw, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
				return bytesContainsStr(raw, want)
			},
		},
	}

	for _, tc := range cases {
		for _, outside := range []bool{true, false} {
			state := "open"
			if outside {
				state = "gap"
			}
			t.Run(tc.name+"/"+state, func(t *testing.T) {
				ResetGenericBodyKeyStats()
				pool := make([]*models.Mock, 0, 120)
				bgNames := make(map[string]bool, 120)
				for i := 0; i < 100; i++ {
					nm := fmt.Sprintf("poll99-%03d", i)
					reqUID := fmt.Sprintf("110e8400-e29b-41d4-a716-%012d", i+1)
					label := "own-pending"
					if i == 99 {
						label = "own-done"
					}
					ts := recTS.Add(21*time.Second + time.Duration(i)*time.Millisecond)
					var mk *models.Mock
					if tc.isTDS {
						mk = makeTDSBodyKeyMock(nm, tc.buildReq(reqUID, "2026-12-28"), tc.buildResp(label), ts, false)
					} else {
						mk = makePlainLineGenericMock(nm, string(tc.buildReq(reqUID, "2026-12-28")), string(tc.buildResp(label)), ts, false)
					}
					pool = append(pool, mk)
					bgNames[nm] = true
				}
				// Add 20 unrelated background records so pool > 64 and
				// BodyKeyIndex handles the 100-recording poll bucket.
				for i := 0; i < 20; i++ {
					nm := fmt.Sprintf("bg-other-%03d", i)
					ts := recTS.Add(22*time.Second + time.Duration(i)*time.Millisecond)
					var mk *models.Mock
					if tc.isTDS {
						req := buildTDSCustQueryPacket(fmt.Sprintf("330e8400-e29b-41d4-a716-%012d", i+1), fmt.Sprintf("440e8400-e29b-41d4-a716-%012d", i+1), "2026-12-28")
						mk = makeTDSBodyKeyMock(nm, req, buildTDSRowResp(fmt.Sprintf("bg-%03d", i)), ts, false)
					} else {
						mk = makePlainLineGenericMock(nm, fmt.Sprintf("READ own %d request_id=330e8400-e29b-41d4-a716-%012d 2026-12-28\n", 2000000+i, i+1), fmt.Sprintf("bg-%03d\n", i), ts, false)
					}
					pool = append(pool, mk)
					bgNames[nm] = true
				}

				db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
				db.now = liveNow

				pendingCnt := 0
				doneCnt := 0
				for p := 0; p < 102; p++ {
					liveReqUID := fmt.Sprintf("990e8400-e29b-41d4-a716-%012d", p+1)
					live := tc.buildReq(liveReqUID, "2026-12-29")
					ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
					if err != nil || !ok || len(resp) == 0 {
						t.Fatalf("poll %d failed: ok=%v err=%v", p+1, ok, err)
					}
					want := "own-pending"
					if p >= 99 {
						want = "own-done"
					}
					if !tc.checkResp(resp, want) {
						t.Fatalf("poll %d: got unexpected answer (want %q)", p+1, want)
					}
					if want == "own-pending" {
						pendingCnt++
					} else {
						doneCnt++
					}
				}
				if pendingCnt != 99 || doneCnt != 3 {
					t.Fatalf("got pending=%d done=%d, want 99/3", pendingCnt, doneCnt)
				}
				st := GetGenericBodyKeyStatsSnapshot()
				if st.Builds == 0 || st.Builds > 2 {
					t.Fatalf("poll99 Builds=%d, want 1..2", st.Builds)
				}
				if avg := st.CandidateLoads / 102; avg > integrations.MaxBodyKeyLoadLimit {
					t.Fatalf("poll99 avg loads/call=%d > %d", avg, integrations.MaxBodyKeyLoadLimit)
				}
			})
		}
	}
}

// TestGenericAndTDS_BodyKey_1300Calls_BoundedLoadsAndOneBuild proves that
// Generic (JSON list + request_id) and SQL Server (dated UUID + JSON list) use
// the shared BodyKeyIndex with 1 build per route across 1,300 calls, <=64
// candidate loads per call, O(1) refusal on never-recorded plain IDs, and
// bounded concurrency under 200 simultaneous callers.
func TestGenericAndTDS_BodyKey_1300Calls_BoundedLoadsAndOneBuild(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 8, 23, 20, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})

	t.Run("generic_reqid_1900_1300calls_and_200concurrent", func(t *testing.T) {
		ResetGenericBodyKeyStats()
		pool := make([]*models.Mock, 0, 1900)
		bgNames := make(map[string]bool, 1900)
		for i := 0; i < 1900; i++ {
			nm := fmt.Sprintf("gen-reqid-%04d", i)
			uid := fmt.Sprintf("220e8400-e29b-41d4-a716-%012d", i+1)
			req := fmt.Sprintf("READ own {\"request_id\":\"%s\",\"customer_id\":\"cust-001\",\"day\":\"2026-12-28\"}\n", uid)
			pool = append(pool, makePlainLineGenericMock(nm, req, fmt.Sprintf("own-%04d\n", i), recTS.Add(time.Duration(i)*time.Millisecond), false))
			bgNames[nm] = true
		}
		db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, true)
		db.now = liveNow

		for i := 0; i < 1300; i++ {
			uid := fmt.Sprintf("990e8400-e29b-41d4-a716-%012d", i+1)
			live := []byte(fmt.Sprintf("READ own {\"request_id\":\"%s\",\"customer_id\":\"cust-001\",\"day\":\"2026-12-29\"}\n", uid))
			ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
			if err != nil || !ok || len(resp) == 0 {
				t.Fatalf("call %d failed: ok=%v err=%v", i, ok, err)
			}
		}
		st := GetGenericBodyKeyStatsSnapshot()
		if st.Builds == 0 || st.Builds > 2 {
			t.Fatalf("generic 1300 calls Builds=%d, want 1..2 (no rebuilds)", st.Builds)
		}
		if avg := st.CandidateLoads / 1300; avg > integrations.MaxBodyKeyLoadLimit {
			t.Fatalf("generic avg candidate loads/call=%d > %d (total=%d)", avg, integrations.MaxBodyKeyLoadLimit, st.CandidateLoads)
		}
		if entries := integrations.BodyKeyStoreEntryCount(db); entries == 0 || entries > 2 {
			t.Fatalf("generic BodyKeyStoreEntryCount=%d, want 1..2", entries)
		}

		buildsBefore := st.Builds
		var wg sync.WaitGroup
		var errs atomic.Int64
		start := make(chan struct{})
		for c := 0; c < 200; c++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				uid := fmt.Sprintf("aa0e8400-e29b-41d4-a716-%012d", idx+1)
				live := []byte(fmt.Sprintf("READ own {\"request_id\":\"%s\",\"customer_id\":\"cust-001\",\"day\":\"2026-12-29\"}\n", uid))
				ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
				if err != nil || !ok || len(resp) == 0 {
					errs.Add(1)
				}
			}(c)
		}
		close(start)
		wg.Wait()
		if e := errs.Load(); e != 0 {
			t.Fatalf("200 concurrent generic callers had %d errors", e)
		}
		stAfter := GetGenericBodyKeyStatsSnapshot()
		if stAfter.Builds != buildsBefore {
			t.Fatalf("200 concurrent callers triggered rebuild: before=%d after=%d", buildsBefore, stAfter.Builds)
		}

		loadsBefore := stAfter.CandidateLoads
		livePlain := []byte("READ own {\"request_id\":\"dd0e8400-e29b-41d4-a716-000000000001\",\"customer_id\":\"cust-99999\",\"day\":\"2026-12-29\"}\n")
		okPlain, _, _ := fuzzyMatch(ctx, logger, [][]byte{livePlain}, db)
		if okPlain {
			t.Fatal("never-recorded customer_id should refuse")
		}
		if delta := GetGenericBodyKeyStatsSnapshot().CandidateLoads - loadsBefore; delta > integrations.MaxBodyKeyLoadLimit {
			t.Fatalf("never-recorded refusal loaded %d > %d candidates", delta, integrations.MaxBodyKeyLoadLimit)
		}
	})

	t.Run("generic_json_list_1900_200concurrent_bounded_refusal", func(t *testing.T) {
		ResetGenericBodyKeyStats()
		pool := make([]*models.Mock, 0, 1900)
		bgNames := make(map[string]bool, 1900)
		for i := 0; i < 1900; i++ {
			nm := fmt.Sprintf("gen-list-%04d", i)
			uid := fmt.Sprintf("220e8400-e29b-41d4-a716-%012d", i+1)
			req := fmt.Sprintf("READ own {\"ids\":[\"%s\",\"11111111-1111-4111-8111-111111111111\"],\"day\":\"2026-12-28\"}\n", uid)
			pool = append(pool, makePlainLineGenericMock(nm, req, fmt.Sprintf("own-%04d\n", i), recTS.Add(time.Duration(i)*time.Millisecond), false))
			bgNames[nm] = true
		}
		db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, true)
		db.now = liveNow

		var wg sync.WaitGroup
		var unexpectedOK atomic.Int64
		start := make(chan struct{})
		for c := 0; c < 200; c++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				uid := fmt.Sprintf("990e8400-e29b-41d4-a716-%012d", idx+1)
				live := []byte(fmt.Sprintf("READ own {\"ids\":[\"%s\",\"11111111-1111-4111-8111-111111111111\"],\"day\":\"2026-12-29\"}\n", uid))
				ok, _, _ := fuzzyMatch(ctx, logger, [][]byte{live}, db)
				if ok {
					unexpectedOK.Add(1)
				}
			}(c)
		}
		close(start)
		wg.Wait()
		if got := unexpectedOK.Load(); got != 0 {
			t.Fatalf("new UUID in JSON list read answered %d/200, want 0 (refused)", got)
		}
		st := GetGenericBodyKeyStatsSnapshot()
		if st.Builds == 0 || st.Builds > 4 {
			t.Fatalf("generic list 200 concurrent Builds=%d, want 1..4", st.Builds)
		}
		if avg := st.CandidateLoads / 200; avg > integrations.MaxBodyKeyLoadLimit {
			t.Fatalf("generic list avg loads/call=%d > %d (total=%d)", avg, integrations.MaxBodyKeyLoadLimit, st.CandidateLoads)
		}
	})

	t.Run("sqls_dated_uuid_1900_1300calls_and_list_200concurrent", func(t *testing.T) {
		ResetGenericBodyKeyStats()
		pool := make([]*models.Mock, 0, 1900)
		bgNames := make(map[string]bool, 1900)
		for i := 0; i < 1900; i++ {
			nm := fmt.Sprintf("tds-reqid-%04d", i)
			uid := fmt.Sprintf("330e8400-e29b-41d4-a716-%012d", i+1)
			req := buildTDSSelectPacket(uid, "2026-12-28")
			resp := buildTDSRowResp(fmt.Sprintf("own-%04d", i))
			pool = append(pool, makeTDSBodyKeyMock(nm, req, resp, recTS.Add(time.Duration(i)*time.Millisecond), false))
			bgNames[nm] = true
		}
		db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, true)
		db.now = liveNow

		for i := 0; i < 1300; i++ {
			uid := fmt.Sprintf("330e8400-e29b-41d4-a716-%012d", i+1)
			live := buildTDSSelectPacket(uid, "2026-12-29")
			ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
			if err != nil || !ok || len(resp) == 0 {
				t.Fatalf("SQLS call %d failed: ok=%v err=%v", i, ok, err)
			}
		}
		st := GetGenericBodyKeyStatsSnapshot()
		if st.Builds == 0 || st.Builds > 4 {
			t.Fatalf("SQLS 1300 calls Builds=%d, want 1..4 (no per-call rebuilds)", st.Builds)
		}
		if avg := st.CandidateLoads / 1300; avg > integrations.MaxBodyKeyLoadLimit {
			t.Fatalf("SQLS avg candidate loads/call=%d > %d (total=%d)", avg, integrations.MaxBodyKeyLoadLimit, st.CandidateLoads)
		}

		ResetGenericBodyKeyStats()
		listPool := make([]*models.Mock, 0, 1900)
		listBg := make(map[string]bool, 1900)
		for i := 0; i < 1900; i++ {
			nm := fmt.Sprintf("tds-list-%04d", i)
			uid := fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i+1)
			req := buildTDSJSONListPacket(uid, "2026-12-28")
			resp := buildTDSRowResp(fmt.Sprintf("own-%04d", i))
			listPool = append(listPool, makeTDSBodyKeyMock(nm, req, resp, recTS.Add(time.Duration(i)*time.Millisecond), false))
			listBg[nm] = true
		}
		listDB := newSharedWriteScanKeptMockDB(nil, listPool, listBg, sched, 1, true)
		listDB.now = liveNow
		var wg sync.WaitGroup
		var unexpectedOK atomic.Int64
		start := make(chan struct{})
		for c := 0; c < 200; c++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				uid := fmt.Sprintf("ee0e8400-e29b-41d4-a716-%012d", idx+1)
				live := buildTDSJSONListPacket(uid, "2026-12-29")
				ok, _, _ := fuzzyMatch(ctx, logger, [][]byte{live}, listDB)
				if ok {
					unexpectedOK.Add(1)
				}
			}(c)
		}
		close(start)
		wg.Wait()
		if got := unexpectedOK.Load(); got != 0 {
			t.Fatalf("SQLS new UUID in JSON list read answered %d/200, want 0", got)
		}
		stList := GetGenericBodyKeyStatsSnapshot()
		if stList.Builds == 0 || stList.Builds > 4 {
			t.Fatalf("SQLS list 200 concurrent Builds=%d, want 1..4", stList.Builds)
		}
		if avg := stList.CandidateLoads / 200; avg > integrations.MaxBodyKeyLoadLimit {
			t.Fatalf("SQLS list avg loads/call=%d > %d (total=%d)", avg, integrations.MaxBodyKeyLoadLimit, stList.CandidateLoads)
		}
	})
}

// TestGenericAndTDS_HarmlessNoiseAndRedaction verifies that adding harmless
// mock noise and redaction metadata on unrelated recordings keeps BodyKeyIndex
// hits bounded (<=64 loads/call, 1..2 builds) and preserves exact verdicts.
func TestGenericAndTDS_HarmlessNoiseAndRedaction(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 8, 23, 20, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
	})

	ResetGenericBodyKeyStats()
	pool := make([]*models.Mock, 0, 200)
	bgNames := make(map[string]bool, 200)
	for i := 0; i < 200; i++ {
		nm := fmt.Sprintf("hook-rec-%03d", i)
		reqUID := fmt.Sprintf("440e8400-e29b-41d4-a716-%012d", i+1)
		custUID := fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i+1)
		req := buildTDSCustQueryPacket(reqUID, custUID, "2026-12-28")
		resp := buildTDSRowResp(fmt.Sprintf("own-%03d", i))
		mk := makeTDSBodyKeyMock(nm, req, resp, recTS.Add(time.Duration(i)*time.Millisecond), false)
		if i == 0 {
			mk.Noise = []string{"header.X-Trace-Id"}
			mk.Spec.Metadata["redacted"] = "true"
		}
		pool = append(pool, mk)
		bgNames[nm] = true
	}
	db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 0, true)
	db.now = liveNow

	for i := 1; i <= 50; i++ {
		reqUID := fmt.Sprintf("cc0e8400-e29b-41d4-a716-%012d", i+1)
		custUID := fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i+1)
		live := buildTDSCustQueryPacket(reqUID, custUID, "2026-12-29")
		ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
		if err != nil || !ok || len(resp) == 0 {
			t.Fatalf("noise+redaction call %d failed: ok=%v err=%v stats=%+v entries=%d", i, ok, err, GetGenericBodyKeyStatsSnapshot(), integrations.BodyKeyStoreEntryCount(db))
		}
	}
	st := GetGenericBodyKeyStatsSnapshot()
	if st.Builds == 0 || st.Builds > 2 {
		t.Fatalf("noise+redaction Builds=%d, want 1..2", st.Builds)
	}
	if avg := st.CandidateLoads / 50; avg > integrations.MaxBodyKeyLoadLimit {
		t.Fatalf("noise+redaction avg loads=%d > %d", avg, integrations.MaxBodyKeyLoadLimit)
	}
}

// TestGenericAndTDS_BodyKey_70RecsOutOfOrder_JTI_OwnRow verifies that when 70
// recordings (>64 small-bucket cap) differ only in a jti field, passing RawHash
// at every BodyKeyIndex lookup returns each caller's own recorded row when
// replayed out of order in both between-tests and open states.
func TestGenericAndTDS_BodyKey_70RecsOutOfOrder_JTI_OwnRow(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 8, 23, 20, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})

	const n = 70
	for _, isTDS := range []bool{false, true} {
		proto := "generic_json"
		if isTDS {
			proto = "tds_openjson"
		}
		for _, outside := range []bool{true, false} {
			state := "open"
			if outside {
				state = "gap"
			}
			t.Run(proto+"/"+state, func(t *testing.T) {
				ResetGenericBodyKeyStats()
				pool := make([]*models.Mock, 0, n)
				bgNames := make(map[string]bool, n)
				reqs := make([][]byte, n)
				for i := 0; i < n; i++ {
					nm := fmt.Sprintf("jti-%03d", i)
					jti := fmt.Sprintf("jti-tok-%04d", i+1)
					ts := recTS.Add(21*time.Second + time.Duration(i)*time.Millisecond)
					want := fmt.Sprintf("own-jti-%03d", i)
					if isTDS {
						sql := fmt.Sprintf(
							`SELECT o.value FROM own o JOIN OPENJSON('{"jti":"%s","customer_id":"cust-jti"}', '$') WITH (customer_id NVARCHAR(64)) f ON o.id = f.customer_id WHERE '2026-12-28' = '2026-12-28'`,
							jti,
						)
						reqs[i] = mk0937TDSBatch(sql)
						pool = append(pool, makeTDSBodyKeyMock(nm, reqs[i], buildTDSRowResp(want), ts, false))
					} else {
						reqs[i] = []byte(fmt.Sprintf("READ own {\"jti\":\"%s\",\"customer_id\":\"cust-jti\"} 2026-12-28\n", jti))
						pool = append(pool, makePlainLineGenericMock(nm, string(reqs[i]), want+"\n", ts, false))
					}
					bgNames[nm] = true
				}
				db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
				db.now = recTS.Add(22 * time.Second)

				// Replay all 70 in scrambled out-of-order permutation.
				for step := 0; step < n; step++ {
					idx := (step*37 + 19) % n
					ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{reqs[idx]}, db)
					if err != nil || !ok || len(resp) == 0 {
						t.Fatalf("%s/%s idx=%d failed: ok=%v err=%v", proto, state, idx, ok, err)
					}
					want := fmt.Sprintf("own-jti-%03d", idx)
					if isTDS {
						raw, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
						if !bytesContainsStr(raw, want) {
							t.Fatalf("%s/%s idx=%d got wrong TDS row (want %q)", proto, state, idx, want)
						}
					} else if strings.TrimSpace(resp[0].Message[0].Data) != want {
						t.Fatalf("%s/%s idx=%d got %q, want %q", proto, state, idx, strings.TrimSpace(resp[0].Message[0].Data), want)
					}
				}
			})
		}
	}
}

// TestGenericAndTDS_CustomerCell_JustBelowSwitches_200Callers verifies the
// 200-concurrent-caller customer cell right below the BodyKeyIndex (64),
// ShapeBucket big-shape (256), and giant-cohort (4096) thresholds for both
// Generic and SQL Server in both between-tests and open states.
func TestGenericAndTDS_CustomerCell_JustBelowSwitches_200Callers(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 8, 23, 20, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
		{TestCase: "test-3", Start: recTS.Add(50 * time.Second), End: recTS.Add(60 * time.Second)},
	})
	pauseOffsets := []time.Duration{21 * time.Second, 41 * time.Second, 61 * time.Second}

	sizes := []int{64, 255, 4095}
	for _, poolSize := range sizes {
		numCust := 200
		if poolSize < numCust {
			numCust = poolSize
		}
		for _, isTDS := range []bool{false, true} {
			proto := "generic"
			if isTDS {
				proto = "tds"
			}
			for _, outside := range []bool{true, false} {
				state := "open"
				if outside {
					state = "gap"
				}
				t.Run(fmt.Sprintf("%s_n%d_%s", proto, poolSize, state), func(t *testing.T) {
					ResetGenericBodyKeyStats()
					pool := make([]*models.Mock, 0, poolSize)
					bgNames := make(map[string]bool, poolSize)
					for i := 0; i < poolSize; i++ {
						nm := fmt.Sprintf("sw-%s-%d-%04d", proto, poolSize, i)
						reqUID := fmt.Sprintf("110e8400-e29b-41d4-a716-%012d", i+1)
						custUID := fmt.Sprintf("220e8400-e29b-41d4-a716-%012d", i+1)
						// For Generic (which does not serve later pauses), place
						// recorded customers in pause 1 (present pause); for TDS,
						// spread across all 3 pauses.
						pOff := pauseOffsets[0]
						if isTDS {
							pOff = pauseOffsets[i%3]
						}
						ts := recTS.Add(pOff + time.Duration(i)*time.Millisecond)
						want := fmt.Sprintf("own-%04d", i)
						if isTDS {
							req := buildTDSCustQueryPacket(reqUID, custUID, "2026-12-28")
							pool = append(pool, makeTDSBodyKeyMock(nm, req, buildTDSRowResp(want), ts, false))
						} else {
							req := fmt.Sprintf("READ own {\"request_id\":\"%s\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"%s\"},{\"field\":\"status\",\"value\":\"open\"}]} 2026-12-28\n", reqUID, custUID)
							pool = append(pool, makePlainLineGenericMock(nm, req, want+"\n", ts, false))
						}
						bgNames[nm] = true
					}
					db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
					db.now = liveNow

					t0 := time.Now()
					var wg sync.WaitGroup
					var errs atomic.Int64
					var wrong atomic.Int64
					start := make(chan struct{})
					for c := 0; c < 200; c++ {
						wg.Add(1)
						go func(idx int) {
							defer wg.Done()
							<-start
							custIdx := idx % numCust
							liveReqUID := fmt.Sprintf("990e8400-e29b-41d4-a716-%012d", idx+1)
							custUID := fmt.Sprintf("220e8400-e29b-41d4-a716-%012d", custIdx+1)
							var live []byte
							if isTDS {
								live = buildTDSCustQueryPacket(liveReqUID, custUID, "2026-12-29")
							} else {
								live = []byte(fmt.Sprintf("READ own {\"request_id\":\"%s\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"%s\"},{\"field\":\"status\",\"value\":\"open\"}]} 2026-12-29\n", liveReqUID, custUID))
							}
							ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
							if err != nil || !ok || len(resp) == 0 {
								errs.Add(1)
								return
							}
							want := fmt.Sprintf("own-%04d", custIdx)
							if isTDS {
								raw, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
								if !bytesContainsStr(raw, want) {
									wrong.Add(1)
								}
							} else if strings.TrimSpace(resp[0].Message[0].Data) != want {
								wrong.Add(1)
							}
						}(c)
					}
					close(start)
					wg.Wait()
					elapsed := time.Since(t0)
					if e, w := errs.Load(), wrong.Load(); e != 0 || w != 0 {
						t.Fatalf("%s n=%d %s 200c: errs=%d wrong=%d elapsed=%v", proto, poolSize, state, e, w, elapsed)
					}
					bar := 3 * time.Second
					if genericTestRaceEnabled {
						bar = 10 * time.Second
					}
					if elapsed > bar {
						t.Fatalf("%s n=%d %s 200c took %v > %v bar", proto, poolSize, state, elapsed, bar)
					}
					t.Logf("SWITCH_CELL proto=%s n=%d state=%s 200c=200/200 wrong=0 elapsed=%v", proto, poolSize, state, elapsed)
				})
			}
		}
	}
}

// TestGenericAndTDS_OneCustomer3000DiffAnswers_200OtherCallers verifies that
// when one customer has 3,000 recordings with 3,000 distinct answers in the
// pool, 200 concurrent callers asking with another customer (both recorded
// distinct customers and a never-recorded customer) complete well under 3s
// with bounded loads and zero foreign rows in both gap and open states.
func TestGenericAndTDS_OneCustomer3000DiffAnswers_200OtherCallers(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 8, 23, 20, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})

	for _, isTDS := range []bool{false, true} {
		proto := "generic"
		if isTDS {
			proto = "tds"
		}
		for _, outside := range []bool{true, false} {
			state := "open"
			if outside {
				state = "gap"
			}
			t.Run(proto+"/"+state, func(t *testing.T) {
				ResetGenericBodyKeyStats()
				pool := make([]*models.Mock, 0, 3200)
				bgNames := make(map[string]bool, 3200)
				const hotCust = "110e8400-e29b-41d4-a716-000000000001"
				for i := 0; i < 3000; i++ {
					nm := fmt.Sprintf("hot-%s-%04d", proto, i)
					reqUID := fmt.Sprintf("220e8400-e29b-41d4-a716-%012d", i+1)
					ts := recTS.Add(21*time.Second + time.Duration(i)*time.Microsecond)
					ans := fmt.Sprintf("hot-ans-%04d", i)
					if isTDS {
						req := buildTDSCustQueryPacket(reqUID, hotCust, "2026-12-28")
						pool = append(pool, makeTDSBodyKeyMock(nm, req, buildTDSRowResp(ans), ts, false))
					} else {
						req := fmt.Sprintf("READ own {\"request_id\":\"%s\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"%s\"},{\"field\":\"status\",\"value\":\"open\"}]} 2026-12-28\n", reqUID, hotCust)
						pool = append(pool, makePlainLineGenericMock(nm, req, ans+"\n", ts, false))
					}
					bgNames[nm] = true
				}
				for i := 0; i < 200; i++ {
					nm := fmt.Sprintf("other-%s-%03d", proto, i)
					reqUID := fmt.Sprintf("330e8400-e29b-41d4-a716-%012d", i+1)
					custUID := fmt.Sprintf("440e8400-e29b-41d4-a716-%012d", i+1)
					ts := recTS.Add(22*time.Second + time.Duration(i)*time.Millisecond)
					ans := fmt.Sprintf("other-own-%03d", i)
					if isTDS {
						req := buildTDSCustQueryPacket(reqUID, custUID, "2026-12-28")
						pool = append(pool, makeTDSBodyKeyMock(nm, req, buildTDSRowResp(ans), ts, false))
					} else {
						req := fmt.Sprintf("READ own {\"request_id\":\"%s\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"%s\"},{\"field\":\"status\",\"value\":\"open\"}]} 2026-12-28\n", reqUID, custUID)
						pool = append(pool, makePlainLineGenericMock(nm, req, ans+"\n", ts, false))
					}
					bgNames[nm] = true
				}
				db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
				db.now = liveNow

				t0 := time.Now()
				var wg sync.WaitGroup
				var errs atomic.Int64
				var wrong atomic.Int64
				start := make(chan struct{})
				for c := 0; c < 200; c++ {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						<-start
						liveReqUID := fmt.Sprintf("880e8400-e29b-41d4-a716-%012d", idx+1)
						custUID := fmt.Sprintf("440e8400-e29b-41d4-a716-%012d", idx+1)
						var live []byte
						if isTDS {
							live = buildTDSCustQueryPacket(liveReqUID, custUID, "2026-12-29")
						} else {
							live = []byte(fmt.Sprintf("READ own {\"request_id\":\"%s\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"%s\"},{\"field\":\"status\",\"value\":\"open\"}]} 2026-12-29\n", liveReqUID, custUID))
						}
						ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
						if err != nil || !ok || len(resp) == 0 {
							errs.Add(1)
							return
						}
						want := fmt.Sprintf("other-own-%03d", idx)
						if isTDS {
							raw, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
							if !bytesContainsStr(raw, want) {
								wrong.Add(1)
							}
						} else if strings.TrimSpace(resp[0].Message[0].Data) != want {
							wrong.Add(1)
						}
					}(c)
				}
				close(start)
				wg.Wait()
				elapsed := time.Since(t0)
				if e, w := errs.Load(), wrong.Load(); e != 0 || w != 0 {
					t.Fatalf("%s/%s 3k-hot+200-other: errs=%d wrong=%d elapsed=%v", proto, state, e, w, elapsed)
				}
				barHot := 3 * time.Second
				if genericTestRaceEnabled {
					barHot = 10 * time.Second
				}
				if elapsed > barHot {
					t.Fatalf("%s/%s 3k-hot+200-other took %v > %v bar", proto, state, elapsed, barHot)
				}
				// Also verify 200 concurrent callers with a never-recorded customer
				// refuse fast (<=3s) with 0 foreign rows and no walk over 3,000.
				t1 := time.Now()
				var unkOK atomic.Int64
				start2 := make(chan struct{})
				for c := 0; c < 200; c++ {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						<-start2
						liveReqUID := fmt.Sprintf("990e8400-e29b-41d4-a716-%012d", idx+1)
						unkCust := "ff0e8400-e29b-41d4-a716-000000000999"
						var live []byte
						if isTDS {
							live = buildTDSCustQueryPacket(liveReqUID, unkCust, "2026-12-29")
						} else {
							live = []byte(fmt.Sprintf("READ own {\"request_id\":\"%s\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"%s\"},{\"field\":\"status\",\"value\":\"open\"}]} 2026-12-29\n", liveReqUID, unkCust))
						}
						if ok, _, _ := fuzzyMatch(ctx, logger, [][]byte{live}, db); ok {
							unkOK.Add(1)
						}
					}(c)
				}
				close(start2)
				wg.Wait()
				elapsedUnk := time.Since(t1)
				if got := unkOK.Load(); got != 0 {
					t.Fatalf("%s/%s never-recorded customer answered %d/200, want 0", proto, state, got)
				}
				barUnk := 3 * time.Second
				if genericTestRaceEnabled {
					barUnk = 10 * time.Second
				}
				if elapsedUnk > barUnk {
					t.Fatalf("%s/%s never-recorded 200c took %v > %v bar", proto, state, elapsedUnk, barUnk)
				}
				t.Logf("HOT3K proto=%s state=%s 200other=%v 200unk_ref=%v", proto, state, elapsed, elapsedUnk)
			})
		}
	}
}

// TestGenericAndTDS_OpenTestOwnRecordings_NewRequestID_PlainAndList verifies
// that an open test's own recordings answer once each when live calls arrive
// with fresh request IDs in either a plain field or a JSON list field, for
// both 1 caller (5 recordings) and 200 concurrent callers (200 recordings),
// even when outside recordings of the same shape exist in the pool.
func TestGenericAndTDS_OpenTestOwnRecordings_NewRequestID_PlainAndList(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(-10 * time.Second), End: recTS.Add(10 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(20 * time.Second), End: recTS.Add(40 * time.Second)},
	})

	buildReq := func(isTDS, isList bool, reqUID, custUID, day string) []byte {
		var body string
		if isList {
			body = fmt.Sprintf(`{"request_ids":["%s"],"customer_id":"%s","day":"%s"}`, reqUID, custUID, day)
		} else {
			body = fmt.Sprintf(`{"request_id":"%s","customer_id":"%s","day":"%s"}`, reqUID, custUID, day)
		}
		if isTDS {
			return mk0937TDSBatch("SELECT value FROM own WHERE payload = '" + body + "'")
		}
		return []byte("READ own " + body + "\n")
	}

	for _, isTDS := range []bool{false, true} {
		proto := "generic"
		if isTDS {
			proto = "tds"
		}
		for _, isList := range []bool{false, true} {
			form := "plain"
			if isList {
				form = "list"
			}
			for _, count := range []int{5, 200} {
				name := fmt.Sprintf("%s_%s_%dc", proto, form, count)
				t.Run(name, func(t *testing.T) {
					own := make([]*models.Mock, 0, count)
					outside := make([]*models.Mock, 0, 8)
					bgNames := make(map[string]bool, 8)
					for i := 0; i < 8; i++ {
						nm := fmt.Sprintf("bg-%s-%d", name, i)
						reqUID := fmt.Sprintf("111e8400-e29b-41d4-a716-%012d", i+1)
						custUID := fmt.Sprintf("222e8400-e29b-41d4-a716-%012d", i+1)
						req := buildReq(isTDS, isList, reqUID, custUID, "2026-12-28")
						ans := fmt.Sprintf("foreign-%03d", i)
						ts := recTS.Add(time.Duration(i) * time.Millisecond)
						if isTDS {
							outside = append(outside, makeTDSBodyKeyMock(nm, req, buildTDSRowResp(ans), ts, false))
						} else {
							outside = append(outside, makePlainLineGenericMock(nm, string(req), ans+"\n", ts, false))
						}
						bgNames[nm] = true
					}
					for i := 0; i < count; i++ {
						nm := fmt.Sprintf("own-%s-%03d", name, i)
						reqUID := fmt.Sprintf("333e8400-e29b-41d4-a716-%012d", i+1)
						custUID := fmt.Sprintf("444e8400-e29b-41d4-a716-%012d", i+1)
						req := buildReq(isTDS, isList, reqUID, custUID, "2026-12-28")
						ans := fmt.Sprintf("own-ans-%03d", i)
						ts := recTS.Add(25*time.Second + time.Duration(i)*time.Millisecond)
						if isTDS {
							own = append(own, makeTDSBodyKeyMock(nm, req, buildTDSRowResp(ans), ts, true))
						} else {
							own = append(own, makePlainLineGenericMock(nm, string(req), ans+"\n", ts, true))
						}
					}
					db := newSharedWriteScanKeptMockDB(own, outside, bgNames, sched, 1, false)
					db.now = liveNow

					var wg sync.WaitGroup
					var errs atomic.Int64
					var wrong atomic.Int64
					runOne := func(idx int) {
						liveReqUID := fmt.Sprintf("777e8400-e29b-41d4-a716-%012d", idx+1)
						custUID := fmt.Sprintf("444e8400-e29b-41d4-a716-%012d", idx+1)
						live := buildReq(isTDS, isList, liveReqUID, custUID, "2026-12-29")
						ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
						if err != nil || !ok || len(resp) == 0 {
							errs.Add(1)
							return
						}
						want := fmt.Sprintf("own-ans-%03d", idx)
						if isTDS {
							raw, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
							if !bytesContainsStr(raw, want) {
								wrong.Add(1)
							}
						} else if strings.TrimSpace(resp[0].Message[0].Data) != want {
							wrong.Add(1)
						}
					}
					if count == 5 {
						for i := 0; i < count; i++ {
							runOne(i)
						}
					} else {
						start := make(chan struct{})
						for i := 0; i < count; i++ {
							wg.Add(1)
							go func(idx int) {
								defer wg.Done()
								<-start
								runOne(idx)
							}(i)
						}
						close(start)
						wg.Wait()
					}
					if e, w := errs.Load(), wrong.Load(); e != 0 || w != 0 {
						t.Fatalf("%s: errs=%d wrong=%d want 0/0", name, e, w)
					}
				})
			}
		}
		// Also verify the open test's unused own recordings answer once each
		// when a new UUID appears inside a JSON entity/filter array slot
		// (filters[].value) alongside outside recordings of the same shape.
		t.Run(proto+"_entity_list_new_uuid_5c", func(t *testing.T) {
			mkFilterReq := func(reqUID, custUID, day string) []byte {
				body := fmt.Sprintf(`{"request_id":"%s","filters":[{"field":"customer_id","value":"%s"},{"field":"status","value":"open"}],"day":"%s"}`, reqUID, custUID, day)
				if isTDS {
					return mk0937TDSBatch("SELECT value FROM own WHERE payload = '" + body + "'")
				}
				return []byte("READ own " + body + "\n")
			}
			own := make([]*models.Mock, 0, 5)
			outside := make([]*models.Mock, 0, 8)
			bgNames := make(map[string]bool, 8)
			for i := 0; i < 8; i++ {
				nm := fmt.Sprintf("bg-ent-%s-%d", proto, i)
				req := mkFilterReq(
					fmt.Sprintf("111e8400-e29b-41d4-a716-%012d", i+1),
					fmt.Sprintf("222e8400-e29b-41d4-a716-%012d", i+1),
					"2026-12-28",
				)
				ans := fmt.Sprintf("foreign-%03d", i)
				ts := recTS.Add(time.Duration(i) * time.Millisecond)
				if isTDS {
					outside = append(outside, makeTDSBodyKeyMock(nm, req, buildTDSRowResp(ans), ts, false))
				} else {
					outside = append(outside, makePlainLineGenericMock(nm, string(req), ans+"\n", ts, false))
				}
				bgNames[nm] = true
			}
			for i := 0; i < 5; i++ {
				nm := fmt.Sprintf("own-ent-%s-%d", proto, i)
				req := mkFilterReq(
					fmt.Sprintf("333e8400-e29b-41d4-a716-%012d", i+1),
					fmt.Sprintf("444e8400-e29b-41d4-a716-%012d", i+1),
					"2026-12-28",
				)
				ans := fmt.Sprintf("own-ent-%03d", i)
				ts := recTS.Add(25*time.Second + time.Duration(i)*time.Millisecond)
				if isTDS {
					own = append(own, makeTDSBodyKeyMock(nm, req, buildTDSRowResp(ans), ts, true))
				} else {
					own = append(own, makePlainLineGenericMock(nm, string(req), ans+"\n", ts, true))
				}
			}
			db := newSharedWriteScanKeptMockDB(own, outside, bgNames, sched, 1, false)
			db.now = liveNow
			seen := make(map[string]bool, 5)
			for i := 0; i < 5; i++ {
				live := mkFilterReq(
					fmt.Sprintf("777e8400-e29b-41d4-a716-%012d", i+1),
					fmt.Sprintf("999e8400-e29b-41d4-a716-%012d", i+1),
					"2026-12-29",
				)
				ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
				if err != nil || !ok || len(resp) == 0 {
					t.Fatalf("%s entity-list call %d: ok=%v err=%v", proto, i, ok, err)
				}
				var got string
				if isTDS {
					raw, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
					got = string(raw)
				} else {
					got = strings.TrimSpace(resp[0].Message[0].Data)
				}
				if !strings.Contains(got, "own-ent-") {
					t.Fatalf("%s entity-list call %d returned non-own answer %q", proto, i, got)
				}
				seen[got] = true
			}
			if len(seen) != 5 {
				t.Fatalf("%s entity-list answered %d unique own recordings, want 5", proto, len(seen))
			}
		})
	}
}

// TestGeneric_BodyKey_FuturePauseAndNeverRecorded_FastO1Refusal verifies that
// on a >256-recording Generic pool, both (a) a customer recorded only in a
// future pause and (b) a never-recorded customer UUID refuse at once through
// BodyKeyIndex without building a second ShapeBucketIndex, while recorded
// customers in present/earlier pauses still receive their exact own answer.
func TestGeneric_BodyKey_FuturePauseAndNeverRecorded_FastO1Refusal(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
		{TestCase: "test-3", Start: recTS.Add(50 * time.Second), End: recTS.Add(60 * time.Second)},
	})

	for _, outside := range []bool{true, false} {
		state := "open"
		if outside {
			state = "gap"
		}
		t.Run(state, func(t *testing.T) {
			ResetGenericBodyKeyStats()
			pool := make([]*models.Mock, 0, 320)
			bgNames := make(map[string]bool, 320)
			for i := 0; i < 320; i++ {
				nm := fmt.Sprintf("fp-%s-%04d", state, i)
				reqUID := fmt.Sprintf("101e8400-e29b-41d4-a716-%012d", i+1)
				custUID := fmt.Sprintf("202e8400-e29b-41d4-a716-%012d", i+1)
				// First 100 in pause 1 (present/earlier); remaining 220 in pause 3 (future relative to test-2).
				ts := recTS.Add(25*time.Second + time.Duration(i)*time.Millisecond)
				if i >= 100 {
					ts = recTS.Add(65*time.Second + time.Duration(i)*time.Millisecond)
				}
				req := fmt.Sprintf("READ own {\"request_id\":\"%s\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"%s\"},{\"field\":\"status\",\"value\":\"open\"}]}\n", reqUID, custUID)
				pool = append(pool, makePlainLineGenericMock(nm, req, fmt.Sprintf("own-%04d\n", i), ts, false))
				bgNames[nm] = true
			}
			db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
			db.now = liveNow
			sbBefore := genericShapeBucketQueryCalls.Load()

			// 1. Earlier-pause customer answers its own row.
			okHit, respHit, errHit := fuzzyMatch(ctx, logger, [][]byte{[]byte(
				"READ own {\"request_id\":\"901e8400-e29b-41d4-a716-000000000001\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"202e8400-e29b-41d4-a716-000000000005\"},{\"field\":\"status\",\"value\":\"open\"}]}\n",
			)}, db)
			if errHit != nil || !okHit || len(respHit) == 0 || strings.TrimSpace(respHit[0].Message[0].Data) != "own-0004" {
				t.Fatalf("%s earlier-pause hit: ok=%v err=%v resp=%v", state, okHit, errHit, respHit)
			}
			// 2. Future-pause-only customer refuses with ZERO ShapeBucket queries.
			okFut, _, _ := fuzzyMatch(ctx, logger, [][]byte{[]byte(
				"READ own {\"request_id\":\"902e8400-e29b-41d4-a716-000000000001\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"202e8400-e29b-41d4-a716-000000000150\"},{\"field\":\"status\",\"value\":\"open\"}]}\n",
			)}, db)
			if okFut {
				t.Fatalf("%s future-pause customer unexpectedly answered", state)
			}
			sbAfter := genericShapeBucketQueryCalls.Load()
			if sbAfter != sbBefore {
				t.Fatalf("%s ShapeBucketIndex queried %d times on primary hits (want 0; BodyKeyIndex must handle hit+future-pause in O(1))", state, sbAfter-sbBefore)
			}
			// 3. Never-recorded UUID falls through BodyKey miss to the existing
			// ShapeBucket guard and is still refused cleanly.
			okUnk, _, _ := fuzzyMatch(ctx, logger, [][]byte{[]byte(
				"READ own {\"request_id\":\"903e8400-e29b-41d4-a716-000000000001\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"fff08400-e29b-41d4-a716-000000000999\"},{\"field\":\"status\",\"value\":\"open\"}]}\n",
			)}, db)
			if okUnk {
				t.Fatalf("%s never-recorded customer unexpectedly answered", state)
			}
		})
	}
}

var _ net.Conn
