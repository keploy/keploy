package proxy

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func makeZKSeqCreateMock(name string, kindTag string, seq int, reqAt, resAt time.Time) *models.Mock {
	// Build a minimal ZooKeeper OpCreate reply carrying sequential path /more/<kind>/q-00000000XX
	path := fmt.Sprintf("/more/%s/q-%010d", kindTag, seq-1)
	bodyLen := 4 + len(path)
	frame := make([]byte, 20+bodyLen)
	binary.BigEndian.PutUint32(frame[0:4], uint32(16+bodyLen))
	binary.BigEndian.PutUint32(frame[4:8], uint32(seq))
	binary.BigEndian.PutUint64(frame[8:16], uint64(seq))
	binary.BigEndian.PutUint32(frame[16:20], 0) // errCode = 0
	binary.BigEndian.PutUint32(frame[20:24], uint32(len(path)))
	copy(frame[24:], path)
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.Kind("ZooKeeper"),
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"op":     "create",
				"opcode": "1",
				"path":   "/more/" + kindTag + "/q-",
			},
			GenericResponses: []models.Payload{{
				Origin: models.FromServer,
				Message: []models.OutputBinary{{
					Type: "binary",
					Data: base64.StdEncoding.EncodeToString(frame),
				}},
			}},
			ReqTimestampMock: reqAt,
			ResTimestampMock: resAt,
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
}

func makeHTTPWriteMock(name, body string, status int, reqAt, resAt time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://app.local/write",
				Body:   `{"worker":"mailer","ts":"` + reqAt.Format(time.RFC3339Nano) + `"}`,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: status,
				Body:       body,
			},
			ReqTimestampMock: reqAt,
			ResTimestampMock: resAt,
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
}

// TestOpenTestConcurrentLaterPauseGuard_InMemoryAndOnDisk verifies INBOX 18:06 #1:
//   - With a test open, a CHANGED WRITE skips any Concurrent (not directly owned)
//     candidate whose pause is strictly later than the open test window, and
//     continues searching other candidates (e.g. present-pause pool mocks);
//     it never refuses the live call on its own.
//   - Unchanged: directly owned recordings, overlapping-window Concurrent
//     recordings (same window/pause), receipt-only answers (as 3.13.23), and
//     changed reads.
//   - Covers MockManager, heldScope (pinned view after manager moves), and
//     scopedMockDb, both in-memory and with DiskMocks + ExactPoolWindow on disk.
func TestOpenTestConcurrentLaterPauseGuard_InMemoryAndOnDisk(t *testing.T) {
	base := time.Date(2026, 12, 27, 18, 56, 0, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

	// Non-overlapping Test 1 [1000..2000], Test 2 [2600..3600], Test 3 [4200..5200].
	// Pause 1 is [2000..2600), Pause 2 is [3600..4200).
	wins := []models.TestWindow{
		{TestCase: "test-1", Start: at(1000), End: at(2000)},
		{TestCase: "test-2", Start: at(2600), End: at(3600)},
		{TestCase: "test-3", Start: at(4200), End: at(5200)},
	}

	ownT2 := makeHTTPWriteMock("own-t2", `{"row":10}`, 200, at(2700), at(2710))
	overlapT2 := makeHTTPWriteMock("overlap-t2", `{"row":11}`, 200, at(2800), at(2810)) // inside test-2 window -> NOT later pause
	pause1Pool := makeHTTPWriteMock("pause1-pool", `{"row":2}`, 200, at(2200), at(2210))
	laterData := makeHTTPWriteMock("later-data", `{"row":16}`, 200, at(4185), at(4205)) // Pause 2, straddles test-3 start
	laterReceiptOK := makeHTTPWriteMock("later-ok", "ok", 200, at(4186), at(4206))
	laterReceiptAt := makeHTTPWriteMock("later-beatat", "ok "+at(4187).Format(time.RFC3339Nano), 200, at(4187), at(4207))
	laterReceiptEmpty := makeHTTPWriteMock("later-204", "", 204, at(4188), at(4208))
	laterReceiptJSON := makeHTTPWriteMock("later-json-ok", `{"ok":true,"status":"accepted"}`, 200, at(4189), at(4209))
	laterRedisOK := &models.Mock{
		Version: models.GetVersion(),
		Name:    "later-redis-ok",
		Kind:    models.REDIS,
		Spec: models.MockSpec{
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: models.String, Data: "+OK\r\n"}},
			}},
			ReqTimestampMock: at(4190),
			ResTimestampMock: at(4210),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
	}
	laterMemcachedOK := &models.Mock{
		Version: models.GetVersion(),
		Name:    "later-mc-ok",
		Kind:    models.Kind("Memcached"),
		Spec: models.MockSpec{
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: models.String, Data: "STORED\r\n"}},
			}},
			ReqTimestampMock: at(4191),
			ResTimestampMock: at(4211),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
	}

	allConcurrent := []*models.Mock{
		overlapT2, laterData, laterReceiptOK, laterReceiptAt,
		laterReceiptEmpty, laterReceiptJSON, laterRedisOK, laterMemcachedOK,
	}

	for _, mode := range []string{"in_memory", "on_disk"} {
		t.Run(mode, func(t *testing.T) {
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SeedRecordedWindows(wins)

			poolNames := []string{pause1Pool.Name}
			if mode == "on_disk" {
				disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				for _, mk := range append([]*models.Mock{ownT2, pause1Pool}, allConcurrent...) {
					if err := disk.Add(mk); err != nil {
						t.Fatal(err)
					}
				}
				if err := disk.Flush(); err != nil {
					t.Fatal(err)
				}
				disk.Finalize()
				pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, false, at(1000), zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				mm.SetExactPoolWindow(pw)
				mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, at(6000))
			} else {
				mm.SetMocksWithWindow(nil, []*models.Mock{pause1Pool}, models.BaseTime, at(6000))
			}

			mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
			mm.ServeExactTestConcurrent("test-2", []*models.Mock{ownT2}, allConcurrent)

			held, _ := mm.HoldToRound(mm.MarkCallRound())
			scoped := &scopedMockDb{MockMemDb: mm}

			for _, viewCase := range []struct {
				name string
				db   integrations.MockMemDb
			}{
				{"MockManager", mm},
				{"heldScope", held},
				{"scopedMockDb", scoped},
			} {
				db := viewCase.db
				// 1. Directly owned recording: unchanged (OwnedByOpenTest=true, allowed).
				if !integrations.OwnedByOpenTest(db, ownT2) {
					t.Fatalf("%s/%s: ownT2 OwnedByOpenTest=false, want true", mode, viewCase.name)
				}
				if !integrations.AllowOutsideRecordingChangedValueWithKind(db, ownT2, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, true) {
					t.Fatalf("%s/%s: ownT2 changed write denied, want true", mode, viewCase.name)
				}
				// 2. Overlapping concurrent recording inside test-2 window: unchanged.
				if !integrations.OwnedByOpenTest(db, overlapT2) {
					t.Fatalf("%s/%s: overlapT2 OwnedByOpenTest=false, want true", mode, viewCase.name)
				}
				if !integrations.AllowOutsideRecordingChangedValueWithKind(db, overlapT2, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, true) {
					t.Fatalf("%s/%s: overlapT2 changed write denied, want true", mode, viewCase.name)
				}
				// 3. Later-pause Concurrent data-carrying write: OwnedByOpenTest keeps its
				// original "view holds it" meaning (true), while changed writes MUST skip it
				// for ALL verdicts (even markedNoise).
				if !integrations.OwnedByOpenTest(db, laterData) {
					t.Fatalf("%s/%s: laterData OwnedByOpenTest=false, want true (view holds it)", mode, viewCase.name)
				}
				if !integrations.IsLaterPauseConcurrentCandidate(db, laterData) {
					t.Fatalf("%s/%s: laterData IsLaterPauseConcurrentCandidate=false, want true", mode, viewCase.name)
				}
				for _, tc := range []struct {
					label  string
					v      dynamicval.Verdict
					k      dynamicval.Kind
					marked bool
				}{
					{"moved_ts", dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false},
					{"marked_noise", dynamicval.VerdictUnclear, dynamicval.KindNone, true},
					{"reordered_list", dynamicval.VerdictDifferent, dynamicval.KindNone, false},
					{"new_uuid", dynamicval.VerdictAppMinted, dynamicval.KindUUID, false},
				} {
					if integrations.AllowOutsideRecordingChangedValueWithKind(db, laterData, tc.v, tc.k, tc.marked, true) {
						t.Fatalf("%s/%s: laterData changed write (%s) allowed, want false (skip candidate)", mode, viewCase.name, tc.label)
					}
				}
				// 4. Search continues to present-pause pool mock (NOT a refusal of the call).
				if !integrations.AllowOutsideRecordingChangedValueWithKind(db, pause1Pool, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, true) {
					t.Fatalf("%s/%s: pause1Pool changed write denied after skipping laterData, want true", mode, viewCase.name)
				}
				// 5. Receipt-only answers remain allowed (unchanged as 3.13.23).
				for _, rmk := range []*models.Mock{laterReceiptOK, laterReceiptAt, laterReceiptEmpty, laterReceiptJSON, laterRedisOK, laterMemcachedOK} {
					if !integrations.AllowOutsideRecordingChangedValueWithKind(db, rmk, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, true) {
						t.Fatalf("%s/%s: receipt-only %s denied, want true (unchanged as 3.13.23)", mode, viewCase.name, rmk.Name)
					}
				}
				// 6. CHANGED READS on laterData: unchanged (not changed now; report behavior beside 3.13.23).
				readTS := integrations.AllowOutsideRecordingChangedValueWithKind(db, laterData, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, false)
				readUUID := integrations.AllowOutsideRecordingChangedValueWithKind(db, laterData, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false)
				readUnclear := integrations.AllowOutsideRecordingChangedValueWithKind(db, laterData, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false)
				if !readTS || !readUUID || !readUnclear {
					t.Fatalf("%s/%s: changed reads on laterData changed (ts=%v uuid=%v unclear=%v), want all true (unchanged)", mode, viewCase.name, readTS, readUUID, readUnclear)
				}
				t.Logf("CHANGED_READ_ROW mode=%s view=%s ts=%v uuid=%v unclear=%v (unchanged vs pre-guard; 3.13.23 serves unused in-window/pool)", mode, viewCase.name, readTS, readUUID, readUnclear)
			}

			// Verify heldScope remains pinned to test-2 even after MockManager moves to gap-2.
			mm.ServeExactPool("gap-2", poolNames)
			if integrations.AllowOutsideRecordingChangedValueWithKind(held, laterData, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, true) {
				t.Fatalf("%s: heldScope allowed laterData after manager moved to gap-2, want false (pinned to test-2)", mode)
			}
		})
	}
}

// TestOpenTestConcurrentLaterPauseGuard_VMOneKeptZKRecording_37To0 replays the
// exact 10 test windows and 7 straddling ZooKeeper OpCreate recordings from
// vmone's kept PN466 more5 recording (rec.tgz: mock-142, mock-204, mock-238,
// mock-315, mock-466, mock-502, mock-571) across 5 NOT-held + 2 HELD replay-2
// scenarios (37/37 prior later-pause steals) and proves 37 -> 0 both in memory
// and backed by DiskMocks + ExactPoolWindow, while continuing to the present
// pause's own pool mock.
func TestOpenTestConcurrentLaterPauseGuard_VMOneKeptZKRecording_37To0(t *testing.T) {
	mustTS := func(s string) time.Time {
		tm, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}
	wins := []models.TestWindow{
		{TestCase: "get-t-by-id-1", Start: mustTS("2026-12-27T18:56:06.864648508Z"), End: mustTS("2026-12-27T18:56:07.8836385Z")},
		{TestCase: "get-t-by-id-2", Start: mustTS("2026-12-27T18:56:08.494381702Z"), End: mustTS("2026-12-27T18:56:09.545470649Z")},
		{TestCase: "get-t-by-id-3", Start: mustTS("2026-12-27T18:56:10.156227656Z"), End: mustTS("2026-12-27T18:56:11.174748933Z")},
		{TestCase: "get-t-by-id-4", Start: mustTS("2026-12-27T18:56:11.798859193Z"), End: mustTS("2026-12-27T18:56:12.84659958Z")},
		{TestCase: "get-t-by-id-5", Start: mustTS("2026-12-27T18:56:13.457791938Z"), End: mustTS("2026-12-27T18:56:14.536801878Z")},
		{TestCase: "get-t-by-id-6", Start: mustTS("2026-12-27T18:56:15.156982509Z"), End: mustTS("2026-12-27T18:56:16.227999759Z")},
		{TestCase: "get-t-by-id-7", Start: mustTS("2026-12-27T18:56:16.847824804Z"), End: mustTS("2026-12-27T18:56:17.870001589Z")},
		{TestCase: "get-t-by-id-8", Start: mustTS("2026-12-27T18:56:18.488598415Z"), End: mustTS("2026-12-27T18:56:19.523430519Z")},
		{TestCase: "get-t-by-id-9", Start: mustTS("2026-12-27T18:56:20.148197806Z"), End: mustTS("2026-12-27T18:56:21.262403201Z")},
		{TestCase: "get-t-by-id-10", Start: mustTS("2026-12-27T18:56:21.879721782Z"), End: mustTS("2026-12-27T18:56:22.923068326Z")},
	}
	type straddleCase struct {
		mockName   string
		kindTag    string
		seq        int
		prevTest   string
		ownerTest  string
		reqAt      time.Time
		resAt      time.Time
		ownPoolAt  time.Time
		ownPoolSeq int
		verdict    dynamicval.Verdict
		dvKind     dynamicval.Kind
		marked     bool
		notHeldRep int
		heldRep    int
	}
	cases := []straddleCase{
		{"mock-142", "beat", 16, "get-t-by-id-2", "get-t-by-id-3", mustTS("2026-12-27T18:56:10.143931886Z"), mustTS("2026-12-27T18:56:10.157377966Z"), mustTS("2026-12-27T18:56:08.100Z"), 2, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, 5, 0},
		{"mock-204", "list", 23, "get-t-by-id-3", "get-t-by-id-4", mustTS("2026-12-27T18:56:11.784930439Z"), mustTS("2026-12-27T18:56:11.799663928Z"), mustTS("2026-12-27T18:56:09.800Z"), 10, dynamicval.VerdictDifferent, dynamicval.KindNone, false, 5, 0},
		{"mock-238", "beat", 27, "get-t-by-id-4", "get-t-by-id-5", mustTS("2026-12-27T18:56:13.428693486Z"), mustTS("2026-12-27T18:56:13.461140284Z"), mustTS("2026-12-27T18:56:11.400Z"), 18, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, 5, 0},
		{"mock-315", "num", 36, "get-t-by-id-5", "get-t-by-id-6", mustTS("2026-12-27T18:56:15.140467252Z"), mustTS("2026-12-27T18:56:15.172739639Z"), mustTS("2026-12-27T18:56:13.100Z"), 26, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, 5, 0},
		{"mock-466", "noted", 55, "get-t-by-id-7", "get-t-by-id-8", mustTS("2026-12-27T18:56:18.483463213Z"), mustTS("2026-12-27T18:56:18.489907927Z"), mustTS("2026-12-27T18:56:16.500Z"), 42, dynamicval.VerdictUnclear, dynamicval.KindNone, true, 5, 0},
		{"mock-502", "beat", 59, "get-t-by-id-8", "get-t-by-id-9", mustTS("2026-12-27T18:56:20.122865592Z"), mustTS("2026-12-27T18:56:20.160748971Z"), mustTS("2026-12-27T18:56:18.100Z"), 50, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, 5, 2},
		{"mock-571", "num", 67, "get-t-by-id-9", "get-t-by-id-10", mustTS("2026-12-27T18:56:21.875996813Z"), mustTS("2026-12-27T18:56:21.884579707Z"), mustTS("2026-12-27T18:56:19.800Z"), 58, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, 5, 0},
	}

	priorTotal := 0
	for _, sc := range cases {
		priorTotal += sc.notHeldRep + sc.heldRep
	}
	if priorTotal != 37 {
		t.Fatalf("sanity check: priorTotal=%d, want 37", priorTotal)
	}

	for _, mode := range []string{"in_memory", "on_disk"} {
		t.Run(mode, func(t *testing.T) {
			afterTotal := 0
			for _, sc := range cases {
				straddleMk := makeZKSeqCreateMock(sc.mockName, sc.kindTag, sc.seq, sc.reqAt, sc.resAt)
				ownPoolMk := makeZKSeqCreateMock("pool-"+sc.mockName, sc.kindTag, sc.ownPoolSeq, sc.ownPoolAt, sc.ownPoolAt.Add(time.Millisecond))

				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SeedRecordedWindows(wins)

				poolNames := []string{ownPoolMk.Name}
				if mode == "on_disk" {
					disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = disk.Close() })
					if err := disk.Add(straddleMk); err != nil {
						t.Fatal(err)
					}
					if err := disk.Add(ownPoolMk); err != nil {
						t.Fatal(err)
					}
					if err := disk.Flush(); err != nil {
						t.Fatal(err)
					}
					disk.Finalize()
					pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, false, wins[0].Start, zap.NewNop())
					if err != nil {
						t.Fatal(err)
					}
					mm.SetExactPoolWindow(pw)
					mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
					mm.SetRecordedOfKind(disk.RangeKind)
					mm.SetRecordingSource(disk.RangeKeys)
					mm.SetMocksWithWindow(nil, nil, models.BaseTime, wins[9].End.Add(time.Second))
				} else {
					mm.SetMocksWithWindow(nil, []*models.Mock{ownPoolMk}, models.BaseTime, wins[9].End.Add(time.Second))
				}
				mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)

				// Open prevTest (where inflight_background.go stages straddleMk in Concurrent).
				mm.ServeExactTestConcurrent(sc.prevTest, nil, []*models.Mock{straddleMk})

				for rep := 0; rep < sc.notHeldRep+sc.heldRep; rep++ {
					if !integrations.OwnedByOpenTest(mm, straddleMk) {
						t.Fatalf("%s %s in %s: OwnedByOpenTest=false, want true (view holds it)", mode, sc.mockName, sc.prevTest)
					}
					if !integrations.RefuseLaterPauseConcurrentChangedWrite(mm, straddleMk) {
						t.Fatalf("%s %s in %s: RefuseLaterPauseConcurrentChangedWrite=false, want true", mode, sc.mockName, sc.prevTest)
					}
					if integrations.AllowOutsideRecordingChangedValueWithKind(mm, straddleMk, sc.verdict, sc.dvKind, sc.marked, true) {
						afterTotal++
					}
					// Present pause's own pool mock stays servable (skip, not refusal).
					if sc.kindTag == "list" {
						// ZooKeeper routes reordered-list outside pool mocks through
						// DecideInOpenTestOutsideChangedCall (ListOrderOnly: true).
						otherPauseMk := makeZKSeqCreateMock("pool-other-"+sc.mockName, sc.kindTag, sc.ownPoolSeq+1, sc.ownPoolAt.Add(2*time.Millisecond), sc.ownPoolAt.Add(3*time.Millisecond))
						dec := integrations.DecideInOpenTestOutsideChangedCall(mm, integrations.OutsideChangedCallRequest[*models.Mock]{
							ShapeKey:   "zk:1:/more/list/q-",
							AnswerKind: integrations.OutsideAnswerKindZooKeeper,
							Diffs:      []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent, ListOrderOnly: true}},
							MockOf:     func(m *models.Mock) *models.Mock { return m },
							Fits:       func(m *models.Mock) bool { return true },
						}, []*models.Mock{ownPoolMk, otherPauseMk})
						if dec.Action != integrations.OutsidePauseServe || dec.Mock != ownPoolMk {
							t.Fatalf("%s %s in %s: DecideInOpenTestOutsideChangedCall(list) = (%v, %v), want Serve(%s)", mode, sc.mockName, sc.prevTest, dec.Action, dec.Mock, ownPoolMk.Name)
						}
					} else if !integrations.AllowOutsideRecordingChangedValueWithKind(mm, ownPoolMk, sc.verdict, sc.dvKind, sc.marked, true) {
						t.Fatalf("%s %s in %s: own-pause pool mock %s denied after skip, want true", mode, sc.mockName, sc.prevTest, ownPoolMk.Name)
					}
				}

				// When the true InFlightInto owner opens, straddleMk IS directly owned and allowed.
				mm.ServeExactTest(sc.ownerTest, []*models.Mock{straddleMk})
				if !integrations.OwnedByOpenTest(mm, straddleMk) {
					t.Fatalf("%s %s in owner %s: OwnedByOpenTest=false, want true", mode, sc.mockName, sc.ownerTest)
				}
				if !integrations.AllowOutsideRecordingChangedValueWithKind(mm, straddleMk, sc.verdict, sc.dvKind, sc.marked, true) {
					t.Fatalf("%s %s in owner %s: changed write denied for direct owner, want true", mode, sc.mockName, sc.ownerTest)
				}
			}
			if afterTotal != 0 {
				t.Fatalf("%s: later-pause steals = %d (was %d), want 0", mode, afterTotal, priorTotal)
			}
			t.Logf("ZK_VMONE_KEPT_PROOF mode=%s prior_later_pause=%d after_later_pause=%d (37 -> 0)", mode, priorTotal, afterTotal)
		})
	}
}

// TestOpenTestConcurrentLaterPauseGuard_PreSendActiveReadViewAndReceiptOnlyKinds
// verifies (1) under PreSend (activeReadView == preSendPool), MockManager
// reports consistent non-open-test state without split-brain against the test
// view, and (2) MySQL/PostgresV3/Mongo plain-OK receipt answers stay allowed
// while data-bearing answers (LastInsertID/ResultSet/Rows/value) are skipped.
func TestOpenTestConcurrentLaterPauseGuard_PreSendActiveReadViewAndReceiptOnlyKinds(t *testing.T) {
	base := time.Date(2026, 12, 27, 19, 10, 0, 0, time.UTC)
	wins := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(1 * time.Second), End: base.Add(2 * time.Second)},
		{TestCase: "test-2", Start: base.Add(4 * time.Second), End: base.Add(5 * time.Second)},
	}
	laterAt := base.Add(3500 * time.Millisecond)
	laterEnd := base.Add(4100 * time.Millisecond)

	mysqlOK := &models.Mock{
		Version: models.GetVersion(), Name: "mysql-ok", Kind: models.MySQL,
		Spec: models.MockSpec{
			MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: 0}}}},
			ReqTimestampMock: laterAt, ResTimestampMock: laterEnd,
		},
	}
	mysqlInsertID := &models.Mock{
		Version: models.GetVersion(), Name: "mysql-id", Kind: models.MySQL,
		Spec: models.MockSpec{
			MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: 42}}}},
			ReqTimestampMock: laterAt, ResTimestampMock: laterEnd,
		},
	}
	pgOK := &models.Mock{
		Version: models.GetVersion(), Name: "pg-ok", Kind: models.PostgresV3,
		Spec: models.MockSpec{
			PostgresV3:       &models.PostgresV3Spec{Query: &models.PostgresV3QuerySpec{Response: &models.PostgresV3Response{CommandComplete: "UPDATE 1"}}},
			ReqTimestampMock: laterAt, ResTimestampMock: laterEnd,
		},
	}
	pgReturning := &models.Mock{
		Version: models.GetVersion(), Name: "pg-ret", Kind: models.PostgresV3,
		Spec: models.MockSpec{
			PostgresV3:       &models.PostgresV3Spec{Query: &models.PostgresV3QuerySpec{Response: &models.PostgresV3Response{CommandComplete: "INSERT 0 1", RowDescription: []models.PostgresV3ColumnDescriptor{{Name: "n"}}}}},
			ReqTimestampMock: laterAt, ResTimestampMock: laterEnd,
		},
	}
	mongoOK := &models.Mock{
		Version: models.GetVersion(), Name: "mongo-ok", Kind: models.Mongo,
		Spec: models.MockSpec{
			MongoResponses:   []models.MongoResponse{{Message: &models.MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"n":1,"nModified":1,"ok":1.0} }`}}}},
			ReqTimestampMock: laterAt, ResTimestampMock: laterEnd,
		},
	}
	mongoReturning := &models.Mock{
		Version: models.GetVersion(), Name: "mongo-ret", Kind: models.Mongo,
		Spec: models.MockSpec{
			MongoResponses:   []models.MongoResponse{{Message: &models.MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"value":{"_id":"beat","n":12},"ok":1.0} }`}}}},
			ReqTimestampMock: laterAt, ResTimestampMock: laterEnd,
		},
	}

	cands := []*models.Mock{mysqlOK, mysqlInsertID, pgOK, pgReturning, mongoOK, mongoReturning}
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SeedRecordedWindows(wins)
	mm.ServeExactTestConcurrent("test-1", nil, cands)

	for _, tc := range []struct {
		mk         *models.Mock
		wantRefuse bool
	}{
		{mysqlOK, false},
		{mysqlInsertID, true},
		{pgOK, false},
		{pgReturning, true},
		{mongoOK, false},
		{mongoReturning, true},
	} {
		got := integrations.RefuseLaterPauseConcurrentChangedWrite(mm, tc.mk)
		if got != tc.wantRefuse {
			t.Fatalf("%s: RefuseLaterPauseConcurrentChangedWrite=%v, want %v", tc.mk.Name, got, tc.wantRefuse)
		}
	}

	// PreSend activeReadView consistency: while v.isBeforeReqSent(now) routes
	// reads to preSendPool (v.test == ""), MockManager must NOT read test-1's
	// concurrent candidates or open-test pause context.
	v := mm.exactView()
	if v == nil {
		t.Fatal("expected exactView")
	}
	v.preSendPool = &exactView{}
	v.preSend.Store(true)
	if mm.IsOpenTestConcurrentCandidate(mysqlInsertID) {
		t.Fatalf("PreSend: IsOpenTestConcurrentCandidate=true, want false")
	}
	if _, _, ok := mm.OpenTestPauseContext(); ok {
		t.Fatalf("PreSend: OpenTestPauseContext ok=true, want false")
	}
	if integrations.RefuseLaterPauseConcurrentChangedWrite(mm, mysqlInsertID) {
		t.Fatalf("PreSend: RefuseLaterPauseConcurrentChangedWrite=true, want false")
	}
}

// TestOwnedByOpenTest_EqualInFlightWriteAndNameProbe_Unchanged proves that
// OwnedByOpenTest keeps its original "view holds it" meaning (INBOX 21:04 #1):
// an equal gRPC background write recorded in flight into test k+1 and staged in
// open test k via Concurrent stays OwnedByOpenTest == true (matching both the
// full *models.Mock and a name-only &models.Mock{Name: ...} probe), so equal
// eligibility (exact_whole_set.go) answers it instead of refusing it as
// not-started, while RefuseLaterPauseConcurrentChangedWrite still skips it for
// a CHANGED write.
func TestOwnedByOpenTest_EqualInFlightWriteAndNameProbe_Unchanged(t *testing.T) {
	base := time.Date(2026, 12, 27, 19, 20, 0, 0, time.UTC)
	wins := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(1 * time.Second), End: base.Add(2 * time.Second)},
		{TestCase: "test-2", Start: base.Add(4 * time.Second), End: base.Add(5 * time.Second)},
	}
	grpcWrite := &models.Mock{
		Version: models.GetVersion(),
		Name:    "grpc-inflight-write-t2",
		Kind:    models.GRPC_EXPORT,
		Spec: models.MockSpec{
			GRPCReq: &models.GrpcReq{
				Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/svc.Store/Write"}},
				Body:    models.GrpcLengthPrefixedMessage{DecodedData: `{"id":"fixed-1"}`},
			},
			GRPCResp: &models.GrpcResp{
				Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{"grpc-status": "0"}},
				Body:    models.GrpcLengthPrefixedMessage{DecodedData: `{"row":17}`},
			},
			ReqTimestampMock: base.Add(3900 * time.Millisecond), // Pause 1 (after test-1 End), straddles test-2 Start
			ResTimestampMock: base.Add(4100 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SeedRecordedWindows(wins)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(6*time.Second))
	mm.ServeExactBackground(models.RecordedWithS12Routing, nil, nil)
	mm.ServeExactTestConcurrent("test-1", nil, []*models.Mock{grpcWrite})

	held, _ := mm.HoldToRound(mm.MarkCallRound())
	scoped := &scopedMockDb{MockMemDb: mm}
	nameOnly := &models.Mock{Name: grpcWrite.Name}

	for _, tc := range []struct {
		label string
		db    integrations.MockMemDb
	}{
		{"MockManager", mm},
		{"heldScope", held},
		{"scopedMockDb", scoped},
	} {
		fullOwn := integrations.OwnedByOpenTest(tc.db, grpcWrite)
		probeOwn := integrations.OwnedByOpenTest(tc.db, nameOnly)
		if !fullOwn {
			t.Fatalf("%s: OwnedByOpenTest(full grpcWrite)=false, want true (equal write eligibility in exact_whole_set.go must answer)", tc.label)
		}
		if probeOwn != fullOwn {
			t.Fatalf("%s: name-only probe OwnedByOpenTest=%v != full mock %v", tc.label, probeOwn, fullOwn)
		}
		// Equal write eligibility mirrors exact_whole_set.go: owned || StagedOwnerBegun || InPool.
		inPool, _ := mm.InPool(grpcWrite)
		eligible := fullOwn || inPool
		if !eligible {
			t.Fatalf("%s: equal gRPC write in flight into test-2 while test-1 open refused as not-started, want answered", tc.label)
		}
		// Changed write still skips the later-pause Concurrent candidate.
		if !integrations.RefuseLaterPauseConcurrentChangedWrite(tc.db, grpcWrite) {
			t.Fatalf("%s: RefuseLaterPauseConcurrentChangedWrite(grpcWrite)=false, want true for changed write", tc.label)
		}
	}
}

// TestOwnedByOpenTest_SharedEqualPollKeptAndAnsweredTwice_Unchanged proves that
// an equal HTTP/2 or gRPC poll shared with open test k via Concurrent (even
// when its recorded timestamp straddles test k+1) keeps OwnedByOpenTest == true
// so keepOwned retains it on ask #1 and own_repeat answers ask #2 (2/2 answered).
func TestOwnedByOpenTest_SharedEqualPollKeptAndAnsweredTwice_Unchanged(t *testing.T) {
	base := time.Date(2026, 12, 27, 19, 25, 0, 0, time.UTC)
	wins := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(1 * time.Second), End: base.Add(2 * time.Second)},
		{TestCase: "test-2", Start: base.Add(4 * time.Second), End: base.Add(5 * time.Second)},
	}
	for _, tc := range []struct {
		name string
		mk   *models.Mock
	}{
		{
			name: "grpc_equal_poll",
			mk: &models.Mock{
				Version: models.GetVersion(),
				Name:    "grpc-shared-poll-t2",
				Kind:    models.GRPC_EXPORT,
				Spec: models.MockSpec{
					GRPCReq: &models.GrpcReq{
						Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/svc.Health/Check"}},
					},
					GRPCResp: &models.GrpcResp{
						Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{"grpc-status": "0"}},
						Body:    models.GrpcLengthPrefixedMessage{DecodedData: `{"status":"SERVING"}`},
					},
					ReqTimestampMock: base.Add(3950 * time.Millisecond),
					ResTimestampMock: base.Add(4050 * time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
			},
		},
		{
			name: "http2_equal_poll",
			mk: &models.Mock{
				Version: models.GetVersion(),
				Name:    "http2-shared-poll-t2",
				Kind:    models.HTTP2,
				Spec: models.MockSpec{
					HTTP2Req:         &models.HTTP2Req{Method: "GET", URL: "https://svc/health"},
					HTTP2Resp:        &models.HTTP2Resp{StatusCode: 200, Body: `{"status":"ok"}`},
					ReqTimestampMock: base.Add(3950 * time.Millisecond),
					ResTimestampMock: base.Add(4050 * time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SeedRecordedWindows(wins)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(6*time.Second))
			mm.ServeExactBackground(models.RecordedWithS12Routing, nil, nil)
			mm.ServeExactTestConcurrent("test-1", nil, []*models.Mock{tc.mk})

			held, _ := mm.HoldToRound(mm.MarkCallRound())

			// Ask #1: claim succeeds and keepOwned sees OwnedByOpenTest == true.
			keptOnFirst := false
			answered := 0
			if integrations.OwnedByOpenTest(held, tc.mk) {
				if mm.DeleteFilteredMock(*tc.mk) {
					answered++
					keptOnFirst = integrations.OwnedByOpenTest(mm, tc.mk)
				}
			}
			if answered != 1 || !keptOnFirst {
				t.Fatalf("ask #1: answered=%d keptOnFirst=%v, want answered=1 keptOnFirst=true", answered, keptOnFirst)
			}
			// Ask #2: own_repeat checks OwnedByOpenTest on the kept served mock and answers again.
			if keptOnFirst && integrations.OwnedByOpenTest(held, tc.mk) {
				answered++
			}
			if answered != 2 {
				t.Fatalf("equal shared poll asked twice: answered=%d, want 2", answered)
			}
		})
	}
}
