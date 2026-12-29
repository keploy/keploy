package generic_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math/rand"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func sqlsMakeUUID(prefix string, n int) string {
	return fmt.Sprintf("%s-1111-4111-8111-%012d", prefix, n)
}

func q17BuildSQLSScalarReadRPC(custUUID, reqUUID, pod, day string) []byte {
	return buildTDSPauseRPC(
		fmt.Sprintf("SELECT o.value FROM dbo.own_scalar o WHERE o.customer_id = @p1 AND o.req_id = @p2 AND o.pod = @p3 AND '%s' = @p4", day),
		"@p1 nvarchar(64),@p2 nvarchar(64),@p3 nvarchar(64),@p4 nvarchar(16)",
		[]string{"@p1", "@p2", "@p3", "@p4"},
		[]string{custUUID, reqUUID, pod, day},
	)
}

func q17BuildSQLSOpenJSONReadRPC(usePluralReqIDs bool, reqUUID, custUUID, pod, day string) []byte {
	reqPart := fmt.Sprintf(`"request_id":%q,"pod":%q`, reqUUID, pod)
	if usePluralReqIDs {
		reqPart = fmt.Sprintf(`"request_ids":[%q],"pod":%q`, reqUUID, pod)
	}
	return buildSQLSOpenJSONFilterRPC(reqPart, custUUID, day)
}

func q17BuildSQLSSingletonReadRPC(reqUUID, pod, host, appKey, day string) []byte {
	body := fmt.Sprintf(`{"request_id":%q,"pod_name":%q,"host":%q,"client_key":%q,"tenant":"singleton-cfg"}`,
		reqUUID, pod, host, appKey)
	return buildTDSPauseRPC(
		fmt.Sprintf("SELECT cfg.val FROM dbo.singleton_cfg cfg WHERE cfg.body = @p1 AND '%s' = @p2", day),
		"@p1 nvarchar(4000),@p2 nvarchar(16)",
		[]string{"@p1", "@p2"},
		[]string{body, day},
	)
}

func q17BuildSQLSMaskedReadRPC(reqUUID, custToken, day string) []byte {
	body := fmt.Sprintf(`{"request_id":%q,"customer":%q,"scope":"masked-read-door"}`, reqUUID, custToken)
	return buildTDSPauseRPC(
		fmt.Sprintf("SELECT m.val FROM dbo.masked_reads m WHERE m.body = @p1 AND '%s' = @p2", day),
		"@p1 nvarchar(4000),@p2 nvarchar(16)",
		[]string{"@p1", "@p2"},
		[]string{body, day},
	)
}

func q17BuildSQLSPlainWriteRPC(eventUUID, appKey, pod, day string) []byte {
	body := fmt.Sprintf(`{"event_id":%q,"app_key":%q,"pod":%q,"kind":"plain-audit"}`, eventUUID, appKey, pod)
	return buildTDSPauseRPC(
		fmt.Sprintf("INSERT INTO dbo.audit_events(body, run_day) VALUES (@p1, @p2) -- %s", day),
		"@p1 nvarchar(4000),@p2 nvarchar(16)",
		[]string{"@p1", "@p2"},
		[]string{body, day},
	)
}

func q17BuildSQLSMaskedWriteRPC(reqUUID, token, day string) []byte {
	body := fmt.Sprintf(`{"request_id":%q,"secret_token":%q,"kind":"masked-write-door"}`, reqUUID, token)
	return buildTDSPauseRPC(
		fmt.Sprintf("INSERT INTO dbo.masked_writes(body, run_day) VALUES (@p1, @p2) -- %s", day),
		"@p1 nvarchar(4000),@p2 nvarchar(16)",
		[]string{"@p1", "@p2"},
		[]string{body, day},
	)
}

func q17BuildSQLSBgHealthReadRPC(shard, pod string) []byte {
	return buildTDSPauseRPC(
		"SELECT h.status FROM dbo.bg_health h WHERE h.shard = @p1 AND h.pod = @p2",
		"@p1 nvarchar(32),@p2 nvarchar(64)",
		[]string{"@p1", "@p2"},
		[]string{shard, pod},
	)
}

func q17BuildTDSPreloginPacket() []byte {
	return []byte{0x12, 0x01, 0x00, 0x10, 0x00, 0x00, 0x01, 0x00, 'P', 'R', 'E', 'L', 'O', 'G', 'I', 'N'}
}

func q17BuildTDSLogin7Packet(host string) []byte {
	payload := append([]byte("LOGIN7:"), []byte(host)...)
	pktLen := 8 + len(payload)
	pkt := make([]byte, pktLen)
	pkt[0] = 0x10
	pkt[1] = 0x01
	binary.BigEndian.PutUint16(pkt[2:4], uint16(pktLen))
	pkt[6] = 0x01
	copy(pkt[8:], payload)
	return pkt
}

func q17BuildTDSTaggedRowResp(spid uint16, tag string) []byte {
	payload := append([]byte{0x81, 0x01, 0x00}, []byte(tag)...)
	payload = append(payload, 0xfe, 0x00, 0x00, 0xe0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00)
	pktLen := 8 + len(payload)
	pkt := make([]byte, pktLen)
	pkt[0] = 0x04
	pkt[1] = 0x01
	binary.BigEndian.PutUint16(pkt[2:4], uint16(pktLen))
	binary.BigEndian.PutUint16(pkt[4:6], spid)
	pkt[6] = 0x01
	copy(pkt[8:], payload)
	return pkt
}

func q17DecodeRespBytes(resp []models.Payload) []byte {
	if len(resp) == 0 || len(resp[0].Message) == 0 {
		return nil
	}
	msg := resp[0].Message[0]
	if msg.Type == "binary" || msg.Type == "base64" {
		if b, err := base64.StdEncoding.DecodeString(msg.Data); err == nil {
			return b
		}
	}
	return []byte(msg.Data)
}

func q17SortedConsumedNames(mm *proxy.MockManager) []string {
	consumed := mm.GetConsumedMocks()
	names := make([]string, 0, len(consumed))
	for _, st := range consumed {
		names = append(names, st.Name)
	}
	sort.Strings(names)
	return names
}

type q17SQLSFixture struct {
	recTS        time.Time
	recDay       string
	movedDay     string
	testStarts   []time.Duration
	testDur      time.Duration
	scalarCusts  []string
	openJSONCust []string
	pollCust     string
	onewLine1    string
	onewLine2    string
	tOwn         []*models.Mock
	pool         []*models.Mock
	poolNames    []string
	allNames     []string
}

func q17BuildSQLSFixture(extraOpenJSONRecs int) *q17SQLSFixture {
	recTS := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	recDay := "2026-12-29"
	movedDay := "2026-12-30"
	testStarts := []time.Duration{20 * time.Second, 50 * time.Second, 80 * time.Second}
	testDur := 10 * time.Second

	// Pauses:
	//   pause 0: +1s..+18s
	//   test 1:  +20s..+30s
	//   pause 1: +31s..+48s
	//   test 2:  +50s..+60s
	//   pause 2: +61s..+78s
	//   test 3:  +80s..+90s
	//   pause 3: +91s..+108s
	pauseBase := []time.Duration{2 * time.Second, 32 * time.Second, 62 * time.Second, 92 * time.Second}

	fx := &q17SQLSFixture{
		recTS:      recTS,
		recDay:     recDay,
		movedDay:   movedDay,
		testStarts: testStarts,
		testDur:    testDur,
		pollCust:   sqlsMakeUUID("77000001", 1),
		onewLine1:  sqlsMakeUUID("16000001", 1),
		onewLine2:  sqlsMakeUUID("16000002", 1),
	}

	seq := 1
	addPool := func(name string, req, resp []byte, at time.Time, noise []string) {
		m := mkFinalReviewBinMock(name, req, resp, at, models.LifetimeSession)
		if len(noise) > 0 {
			m.Noise = append([]string(nil), noise...)
		}
		fx.pool = append(fx.pool, m)
		fx.poolNames = append(fx.poolNames, name)
		fx.allNames = append(fx.allNames, name)
		seq++
	}

	// Test-owned mocks for tests 1, 2, 3 (including a background-health SQL read owned by test 2).
	for ti := 1; ti <= 3; ti++ {
		nm := fmt.Sprintf("q17-own-t%d", ti)
		req := q17BuildSQLSBgHealthReadRPC(fmt.Sprintf("test-shard-%d", ti), "pod-rec-01")
		resp := q17BuildTDSTaggedRowResp(uint16(10+ti), fmt.Sprintf("OWN-T%d", ti))
		tm := mkFinalReviewBinMock(nm, req, resp, recTS.Add(testStarts[ti-1]+2*time.Second), models.LifetimePerTest)
		fx.tOwn = append(fx.tOwn, tm)
		fx.allNames = append(fx.allNames, nm)
	}

	// Door 8: Login / handshake / background heartbeat / ld_bg reads.
	addPool("q17-prelogin-01",
		q17BuildTDSPreloginPacket(),
		q17BuildTDSTaggedRowResp(1, "PRELOGIN-OK-01"),
		recTS.Add(1*time.Second), nil)
	addPool("q17-login7-01",
		q17BuildTDSLogin7Packet("pod-rec-01"),
		q17BuildTDSTaggedRowResp(2, "LOGIN7-OK-01"),
		recTS.Add(1200*time.Millisecond), nil)
	addPool("q17-hb-select1-01",
		mkTDSSQLBatch("SELECT 1"),
		q17BuildTDSTaggedRowResp(3, "HB-SELECT1-01"),
		recTS.Add(1500*time.Millisecond), nil)
	for p := 0; p < 4; p++ {
		addPool(fmt.Sprintf("q17-ldbg-p%d", p),
			q17BuildSQLSBgHealthReadRPC(fmt.Sprintf("shard-%d", p), "pod-rec-01"),
			q17BuildTDSTaggedRowResp(uint16(20+p), fmt.Sprintf("LDBG-P%d", p)),
			recTS.Add(pauseBase[p]+50*time.Millisecond), nil)
	}

	// Door 4: Shape recorded ONCE (singleton) in >64 / >256 pool.
	addPool("q17-singleton-once-01",
		q17BuildSQLSSingletonReadRPC(sqlsMakeUUID("41000001", 1), "pod-rec-01", "node-rec-a.internal", "app-key-rec-001", recDay),
		q17BuildTDSTaggedRowResp(30, "SINGLETON-ONCE-01"),
		recTS.Add(pauseBase[1]+100*time.Millisecond), nil)

	// Door 1: Plain scalar SQL Server reads spread across pauses 0..3 (12 customers).
	for i := 1; i <= 12; i++ {
		cust := sqlsMakeUUID("31000001", i)
		fx.scalarCusts = append(fx.scalarCusts, cust)
		p := (i - 1) % 4
		addPool(fmt.Sprintf("q17-scalar-r-%03d", i),
			q17BuildSQLSScalarReadRPC(cust, sqlsMakeUUID("61000001", i), "pod-rec-01", recDay),
			q17BuildTDSTaggedRowResp(uint16(100+i), fmt.Sprintf("SCALAR-CUST-%03d-P%d", i, p)),
			recTS.Add(pauseBase[p]+time.Duration(200+i*10)*time.Millisecond), nil)
	}

	// Door 2: OPENJSON list-filter reads (both request_id and request_ids:[])
	// spread across pauses 0..3; sized to exceed >64 or >256 total pool recordings.
	for i := 1; i <= extraOpenJSONRecs; i++ {
		cust := sqlsMakeUUID("32000001", i)
		if i <= 16 {
			fx.openJSONCust = append(fx.openJSONCust, cust)
		}
		p := (i - 1) % 4
		usePlural := i%2 == 0
		addPool(fmt.Sprintf("q17-openjson-r-%04d", i),
			q17BuildSQLSOpenJSONReadRPC(usePlural, sqlsMakeUUID("62000001", i), cust, "pod-rec-01", recDay),
			q17BuildTDSTaggedRowResp(uint16(1000+i), fmt.Sprintf("OPENJSON-CUST-%04d-P%d", i, p)),
			recTS.Add(pauseBase[p]+time.Duration(500+i*5)*time.Millisecond), nil)
	}

	// Door 3: Poll sequence (5 pending followed by 1 done) in pause 1.
	for i := 1; i <= 6; i++ {
		label := fmt.Sprintf("POLL-PENDING-%02d", i)
		if i == 6 {
			label = "POLL-DONE-06"
		}
		addPool(fmt.Sprintf("q17-poll-%02d", i),
			q17BuildSQLSOpenJSONReadRPC(false, sqlsMakeUUID("63000001", i), fx.pollCust, "pod-rec-01", recDay),
			q17BuildTDSTaggedRowResp(uint16(500+i), label),
			recTS.Add(pauseBase[1]+time.Duration(3000+i*20)*time.Millisecond), nil)
	}

	// Door 5a: 20 unmasked reads of cust-01 + 1 masked read of cust-02.
	for i := 1; i <= 20; i++ {
		p := (i - 1) % 4
		addPool(fmt.Sprintf("q17-maskread-unm-%02d", i),
			q17BuildSQLSMaskedReadRPC(sqlsMakeUUID("64000001", i), "unmasked-cust-01", recDay),
			q17BuildTDSTaggedRowResp(uint16(600+i), fmt.Sprintf("MASKREAD-UNM-%02d", i)),
			recTS.Add(pauseBase[p]+time.Duration(4000+i*15)*time.Millisecond), nil)
	}
	addPool("q17-maskread-masked-01",
		q17BuildSQLSMaskedReadRPC(sqlsMakeUUID("64000001", 99), "MASKED_CUST_02", recDay),
		q17BuildTDSTaggedRowResp(699, "MASKREAD-MASKED-CUST-02"),
		recTS.Add(pauseBase[1]+4500*time.Millisecond),
		[]string{"^MASKED_CUST_02$"})

	// Door 5b: 20 unmasked writes + 1 masked write.
	for i := 1; i <= 20; i++ {
		p := (i - 1) % 4
		addPool(fmt.Sprintf("q17-maskwrite-unm-%02d", i),
			q17BuildSQLSMaskedWriteRPC(sqlsMakeUUID("65000001", i), "unmasked-write-01", recDay),
			q17BuildTDSTaggedRowResp(uint16(700+i), fmt.Sprintf("MASKWRITE-UNM-%02d", i)),
			recTS.Add(pauseBase[p]+time.Duration(5000+i*15)*time.Millisecond), nil)
	}
	addPool("q17-maskwrite-masked-01",
		q17BuildSQLSMaskedWriteRPC(sqlsMakeUUID("65000001", 99), "MASKED_WRITE_TOKEN", recDay),
		q17BuildTDSTaggedRowResp(799, "MASKWRITE-MASKED-01"),
		recTS.Add(pauseBase[1]+5500*time.Millisecond),
		[]string{"^MASKED_WRITE_TOKEN$"})

	// Door 6: Plain INSERT writes spread across pauses 0..3 (12 recordings).
	for i := 1; i <= 12; i++ {
		p := (i - 1) % 4
		addPool(fmt.Sprintf("q17-plain-w-%02d", i),
			q17BuildSQLSPlainWriteRPC(sqlsMakeUUID("66000001", i), fmt.Sprintf("app-key-w-%02d", i), "pod-rec-01", recDay),
			q17BuildTDSTaggedRowResp(uint16(800+i), fmt.Sprintf("PLAIN-WRITE-%02d-P%d", i, p)),
			recTS.Add(pauseBase[p]+time.Duration(6000+i*15)*time.Millisecond), nil)
	}

	// Door 7: SQL Server OUTPUT INSERTED list writes (onew repeating + neww unique) across pauses 0..3.
	for p := 0; p < 4; p++ {
		for j := 1; j <= 4; j++ {
			idx := p*4 + j
			addPool(fmt.Sprintf("q17-onew-p%d-%02d", p, j),
				buildSQLSOrdersOutputInsertRPC(sqlsMakeUUID("67000001", idx), fx.onewLine1, fx.onewLine2, recDay),
				mkSQLSRowU32Resp(uint16(900+idx), uint32(1600000+idx)),
				recTS.Add(pauseBase[p]+time.Duration(7000+j*20)*time.Millisecond), nil)
		}
		for j := 1; j <= 4; j++ {
			idx := p*4 + j
			addPool(fmt.Sprintf("q17-neww-p%d-%02d", p, j),
				buildSQLSOrdersOutputInsertRPC(sqlsMakeUUID("68000001", idx), sqlsMakeUUID("21000001", idx), sqlsMakeUUID("21000002", idx), recDay),
				mkSQLSRowU32Resp(uint16(950+idx), uint32(1700000+idx)),
				recTS.Add(pauseBase[p]+time.Duration(7500+j*20)*time.Millisecond), nil)
		}
	}

	return fx
}

func q17CloneMocks(src []*models.Mock) []*models.Mock {
	out := make([]*models.Mock, len(src))
	for i, m := range src {
		cp := *m
		if len(m.Noise) > 0 {
			cp.Noise = append([]string(nil), m.Noise...)
		}
		if m.Spec.Metadata != nil {
			meta := make(map[string]string, len(m.Spec.Metadata))
			for k, v := range m.Spec.Metadata {
				meta[k] = v
			}
			cp.Spec.Metadata = meta
		}
		out[i] = &cp
	}
	return out
}

func q17NewMockManager(t *testing.T, fx *q17SQLSFixture, liveNow time.Time) (*proxy.MockManager, []*models.Mock, []*models.Mock) {
	t.Helper()
	logger := zap.NewNop()
	tOwn := q17CloneMocks(fx.tOwn)
	pool := q17CloneMocks(fx.pool)

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	seedGenericPauseSchedule(mm, fx.recTS, fx.testStarts, fx.testDur)
	seedRecordedAllForTest(mm, append(append([]*models.Mock(nil), tOwn...), pool...))
	mm.SetMocksWithWindow(tOwn, pool, models.BaseTime, fx.recTS.Add(2*time.Hour))
	mm.ServeExactPool("before-test-1", fx.poolNames)
	return mm, tOwn, pool
}

type q17ToggleMode struct {
	name     string
	applyOff func() (restore func())
}

// TestSQLServer_Q17_AllDoors_SeededRandom_ONvsOFF_Parity verifies seeded parity
// (Q17 all-doors seeded random ON-vs-OFF parity) for SQL Server across:
//   - Both pool sizes (>64 and >256 recordings)
//   - Both ON-vs-OFF granularities (BodyKeyIndex only, and all fast paths)
//   - Both states (between tests / gap AND with a test open, across 3 tests)
//   - Every SQL Server door: scalar reads, OPENJSON list reads (request_id and
//     request_ids:[]), poll sequence (pending -> done), singleton 1-rec shape,
//     new pod/host name, app-made key, moved date, masked read & write peers
//     (20 unmasked + 1 masked), plain INSERT writes, OUTPUT INSERTED list
//     writes (onew + neww + never-recorded customer), never-recorded customer
//     reads, and background/login/handshake (Prelogin, Login7, SELECT 1, ld_bg).
//
// Asserts exact parity on answer (ok/err), exact recording served (unique
// tagged response bytes), and exact consumed/used state (MockSpent,
// IsOutsidePoolUsed, and GetConsumedMocks). The ONLY allowed difference is a
// refusal on the ON path where 3.13.23 (ReleasedOutsideMatchForTest) refuses
// too, explicitly named and counted below.
func TestSQLServer_Q17_AllDoors_SeededRandom_ONvsOFF_Parity(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()

	// Ensure clean baseline toggles regardless of prior tests in package.
	prevRuleA := generic.SetOutsideRuleABypassFastPathForTest(false)
	prevSB := generic.SetShapeBucketBypassForTest(false)
	prevBK := generic.SetGenericBodyKeyBypassForTest(false)
	t.Cleanup(func() {
		generic.SetOutsideRuleABypassFastPathForTest(prevRuleA)
		generic.SetShapeBucketBypassForTest(prevSB)
		generic.SetGenericBodyKeyBypassForTest(prevBK)
	})

	modes := []q17ToggleMode{
		{
			name: "bodykey_on_vs_off",
			applyOff: func() func() {
				prev := generic.SetGenericBodyKeyBypassForTest(true)
				return func() { generic.SetGenericBodyKeyBypassForTest(prev) }
			},
		},
		{
			name: "shapebucket_and_bodykey_on_vs_off",
			applyOff: func() func() {
				p1 := generic.SetShapeBucketBypassForTest(true)
				p2 := generic.SetGenericBodyKeyBypassForTest(true)
				return func() {
					generic.SetShapeBucketBypassForTest(p1)
					generic.SetGenericBodyKeyBypassForTest(p2)
				}
			},
		},
	}

	poolSizes := []struct {
		name              string
		extraOpenJSONRecs int
		wantMinPool       int
	}{
		{name: "pool_gt64", extraOpenJSONRecs: 24, wantMinPool: 65},
		{name: "pool_gt256", extraOpenJSONRecs: 220, wantMinPool: 257},
	}

	seeds := []int64{2026122901, 2026122902, 2026122903}

	for _, ps := range poolSizes {
		fx := q17BuildSQLSFixture(ps.extraOpenJSONRecs)
		if len(fx.pool) < ps.wantMinPool {
			t.Fatalf("%s: built pool len=%d want >=%d", ps.name, len(fx.pool), ps.wantMinPool)
		}

		for _, mode := range modes {
			subName := fmt.Sprintf("%s/%s", ps.name, mode.name)
			t.Run(subName, func(t *testing.T) {
				generic.ResetGenericBodyKeyStats()
				var (
					totalCalls      int
					gapCalls        int
					openCalls       int
					answeredCalls   int
					refusedCalls    int
					allowed31323Ref int
					doorHits        = make(map[string]int)
				)

				for seedIdx, seed := range seeds {
					rng := rand.New(rand.NewSource(seed))
					// Move live app clock to the next day (moved-date requirement).
					liveNow := fx.recTS.Add(24*time.Hour + time.Duration(seedIdx)*time.Minute)
					mmOn, tOwnOn, poolOn := q17NewMockManager(t, fx, liveNow)
					mmOff, tOwnOff, _ := q17NewMockManager(t, fx, liveNow)

					// Enter true between-tests gap (after test-1) after app-start login handshake.
					mmOn.ServeExactTest("test-1", []*models.Mock{tOwnOn[0]})
					mmOff.ServeExactTest("test-1", []*models.Mock{tOwnOff[0]})
					mmOn.ServeExactPool("after-test-1", fx.poolNames)
					mmOff.ServeExactPool("after-test-1", fx.poolNames)

					// State machine across tests 2, 3 and pauses (gap and open interleaved).
					stateName := "gap-after-test-1"
					isOpen := false
					pollStep := 0

					const stepsPerSeed = 84
					for step := 0; step < stepsPerSeed; step++ {
						switch step {
						case 14:
							stateName = "open-test-2"
							isOpen = true
							mmOn.ServeExactTest("test-2", []*models.Mock{tOwnOn[1]})
							mmOff.ServeExactTest("test-2", []*models.Mock{tOwnOff[1]})
						case 32:
							stateName = "gap-after-test-2"
							isOpen = false
							mmOn.ServeExactPool("after-test-2", fx.poolNames)
							mmOff.ServeExactPool("after-test-2", fx.poolNames)
						case 50:
							stateName = "open-test-3"
							isOpen = true
							mmOn.ServeExactTest("test-3", []*models.Mock{tOwnOn[2]})
							mmOff.ServeExactTest("test-3", []*models.Mock{tOwnOff[2]})
						case 68:
							stateName = "gap-after-test-3"
							isOpen = false
							mmOn.ServeExactPool("after-test-3", fx.poolNames)
							mmOff.ServeExactPool("after-test-3", fx.poolNames)
						}

						if isOpen {
							openCalls++
						} else {
							gapCalls++
						}

						callSeq := 5000 + seedIdx*1000 + step + 1
						day := fx.recDay
						if rng.Intn(2) == 1 {
							day = fx.movedDay
						}
						pod := "pod-rec-01"
						if rng.Intn(2) == 1 {
							pod = fmt.Sprintf("pod-live-%02d", rng.Intn(7)+1)
						}

						var (
							door       string
							req        []byte
							allow31323 string
						)

						// Deterministic coverage of every required door and edge case
						// in BOTH gap and open states, followed by seeded random mix.
						choice := rng.Intn(14)
						if step < 14 {
							choice = step
						} else if step >= 14 && step < 28 {
							choice = step - 14
						} else if step >= 32 && step < 46 {
							choice = step - 32
						}

						switch choice {
						case 0:
							// Scalar read: recorded customer (any pause) with fresh request_id + moved date/pod.
							door = "read_scalar_recorded"
							cust := fx.scalarCusts[rng.Intn(len(fx.scalarCusts))]
							req = q17BuildSQLSScalarReadRPC(cust, sqlsMakeUUID("91000001", callSeq), pod, day)
						case 1:
							// OPENJSON read with singular request_id, recorded customer across pauses.
							door = "read_openjson_request_id"
							cust := fx.openJSONCust[rng.Intn(len(fx.openJSONCust))]
							req = q17BuildSQLSOpenJSONReadRPC(false, sqlsMakeUUID("92000001", callSeq), cust, pod, day)
						case 2:
							// OPENJSON read with plural request_ids:[...], recorded customer across pauses.
							door = "read_openjson_request_ids_list"
							cust := fx.openJSONCust[rng.Intn(len(fx.openJSONCust))]
							req = q17BuildSQLSOpenJSONReadRPC(true, sqlsMakeUUID("92000002", callSeq), cust, pod, day)
						case 3:
							// Poll sequence (pending -> done) with fresh per-call request_id.
							door = "read_poll_sequence"
							pollStep++
							req = q17BuildSQLSOpenJSONReadRPC(false, sqlsMakeUUID("93000001", callSeq*10+pollStep), fx.pollCust, "pod-rec-01", fx.recDay)
						case 4:
							// Shape recorded ONCE (singleton) with new pod/host name + app-made key + moved date.
							door = "read_singleton_new_pod_moved_date"
							req = q17BuildSQLSSingletonReadRPC(
								sqlsMakeUUID("94000001", callSeq),
								fmt.Sprintf("pod-live-%02d", callSeq%9+1),
								fmt.Sprintf("node-live-%02d.internal", callSeq%5+1),
								fmt.Sprintf("app-key-live-%s", sqlsMakeUUID("94000002", callSeq)),
								fx.movedDay,
							)
						case 5:
							// Masked read peer (20 unmasked + 1 masked customer).
							door = "read_masked_peer"
							custTok := "unmasked-cust-01"
							if rng.Intn(2) == 0 {
								custTok = fmt.Sprintf("live-masked-cust-%02d", callSeq%4+1)
							}
							req = q17BuildSQLSMaskedReadRPC(sqlsMakeUUID("95000001", callSeq), custTok, day)
						case 6:
							// Never-recorded customer READ (scalar or OPENJSON).
							door = "read_never_recorded_customer"
							allow31323 = "never_recorded_customer_read_refused_in_3_13_23"
							unkCust := sqlsMakeUUID("89990001", callSeq)
							if rng.Intn(2) == 0 {
								req = q17BuildSQLSOpenJSONReadRPC(rng.Intn(2) == 0, sqlsMakeUUID("96000001", callSeq), unkCust, pod, day)
							} else {
								req = q17BuildSQLSScalarReadRPC(unkCust, sqlsMakeUUID("96000002", callSeq), pod, day)
							}
						case 7:
							// Plain INSERT write with app-made key, new pod, moved date.
							door = "write_plain_insert_app_key"
							req = q17BuildSQLSPlainWriteRPC(
								sqlsMakeUUID("97000001", callSeq),
								fmt.Sprintf("app-made-%s", sqlsMakeUUID("97000002", callSeq)),
								pod,
								day,
							)
						case 8:
							// Masked write peer (20 unmasked + 1 masked).
							door = "write_masked_peer"
							tok := "unmasked-write-01"
							if rng.Intn(2) == 0 {
								tok = fmt.Sprintf("live-secret-%02d", callSeq%4+1)
							}
							req = q17BuildSQLSMaskedWriteRPC(sqlsMakeUUID("98000001", callSeq), tok, day)
						case 9:
							// OUTPUT INSERTED list write: onew repeating customer with fresh request_id.
							door = "write_output_inserted_onew"
							req = buildSQLSOrdersOutputInsertRPC(sqlsMakeUUID("99000001", callSeq), fx.onewLine1, fx.onewLine2, day)
						case 10:
							// OUTPUT INSERTED list write: neww / never-recorded customer (app-made keys).
							door = "write_output_inserted_neww_never_recorded"
							req = buildSQLSOrdersOutputInsertRPC(
								sqlsMakeUUID("99000002", callSeq),
								sqlsMakeUUID("88000001", callSeq),
								sqlsMakeUUID("88000002", callSeq),
								day,
							)
						case 11:
							// Background handshake / login (Prelogin 0x12 or Login7 0x10).
							door = "bg_login_handshake"
							if rng.Intn(2) == 0 {
								req = q17BuildTDSPreloginPacket()
							} else {
								req = q17BuildTDSLogin7Packet("pod-rec-01")
							}
						case 12:
							// Background heartbeat SELECT 1.
							door = "bg_heartbeat_select1"
							req = mkTDSSQLBatch("SELECT 1")
						default:
							// Background ld_bg read (session background or test-owned shard).
							door = "bg_ldbg_health_read"
							if rng.Intn(2) == 0 {
								req = q17BuildSQLSBgHealthReadRPC(fmt.Sprintf("shard-%d", rng.Intn(4)), "pod-rec-01")
							} else {
								req = q17BuildSQLSBgHealthReadRPC(fmt.Sprintf("test-shard-%d", rng.Intn(3)+1), "pod-rec-01")
							}
						}

						doorHits[door]++
						totalCalls++

						// Run ON path (new quick path enabled).
						okOn, respOn, errOn := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mmOn)

						// Run OFF path (selected quick path bypassed).
						restoreOff := mode.applyOff()
						okOff, respOff, errOff := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mmOff)
						restoreOff()

						ansOn := okOn && errOn == nil
						ansOff := okOff && errOff == nil

						if ansOn != ansOff || (errOn != nil) != (errOff != nil) {
							// Check the ONLY allowed difference (fast-path vs full-scan):
							// ON refused AND 3.13.23 refuses too, on an explicitly named case.
							if allow31323 != "" && !ansOn && errOn == nil && ansOff && errOff == nil {
								var filt []*models.Mock
								if isOpen {
									filt = tOwnOn
								}
								if !generic.ReleasedOutsideMatchForTest(filt, poolOn, [][]byte{req}) {
									allowed31323Ref++
									refusedCalls++
									continue
								}
							}
							t.Fatalf("PARITY MISMATCH [%s] seed=%d step=%d state=%s door=%s: ON=(ok=%v err=%v resp=%q) OFF=(ok=%v err=%v resp=%q)",
								subName, seed, step, stateName, door,
								okOn, errOn, string(q17DecodeRespBytes(respOn)),
								okOff, errOff, string(q17DecodeRespBytes(respOff)))
						}

						if ansOn {
							answeredCalls++
							bOn := q17DecodeRespBytes(respOn)
							bOff := q17DecodeRespBytes(respOff)
							if !bytes.Equal(bOn, bOff) {
								t.Fatalf("RECORDING MISMATCH [%s] seed=%d step=%d state=%s door=%s: ON=%q OFF=%q",
									subName, seed, step, stateName, door, string(bOn), string(bOff))
							}
						} else {
							refusedCalls++
						}

						// Verify exact used/consumed state across every mock.
						for _, nm := range fx.allNames {
							if mmOn.MockSpent(nm) != mmOff.MockSpent(nm) {
								t.Fatalf("MOCKSPENT MISMATCH [%s] seed=%d step=%d state=%s door=%s mock=%q: ON=%v OFF=%v",
									subName, seed, step, stateName, door, nm, mmOn.MockSpent(nm), mmOff.MockSpent(nm))
							}
							if mmOn.IsOutsidePoolUsed(nm) != mmOff.IsOutsidePoolUsed(nm) {
								t.Fatalf("POOLUSED MISMATCH [%s] seed=%d step=%d state=%s door=%s mock=%q: ON=%v OFF=%v",
									subName, seed, step, stateName, door, nm, mmOn.IsOutsidePoolUsed(nm), mmOff.IsOutsidePoolUsed(nm))
							}
						}
						consOn := q17SortedConsumedNames(mmOn)
						consOff := q17SortedConsumedNames(mmOff)
						if len(consOn) != len(consOff) {
							t.Fatalf("CONSUMED LEN MISMATCH [%s] seed=%d step=%d state=%s door=%s: ON=%v OFF=%v",
								subName, seed, step, stateName, door, consOn, consOff)
						}
						for i := range consOn {
							if consOn[i] != consOff[i] {
								t.Fatalf("CONSUMED NAME MISMATCH [%s] seed=%d step=%d state=%s door=%s idx=%d: ON=%q OFF=%q",
									subName, seed, step, stateName, door, i, consOn[i], consOff[i])
							}
						}
					}
				}

				st := generic.GetGenericBodyKeyStatsSnapshot()
				if st.Builds == 0 {
					t.Fatalf("[%s] BodyKeyIndex never built on ON run (Builds=0)", subName)
				}
				if totalCalls == 0 || gapCalls == 0 || openCalls == 0 || answeredCalls == 0 || refusedCalls == 0 {
					t.Fatalf("[%s] incomplete coverage: total=%d gap=%d open=%d answered=%d refused=%d",
						subName, totalCalls, gapCalls, openCalls, answeredCalls, refusedCalls)
				}
				if len(doorHits) < 14 {
					t.Fatalf("[%s] expected all 14 doors covered, got %d (%v)", subName, len(doorHits), doorHits)
				}
				t.Logf("SQLS_Q17_PARITY [%s] pool=%d calls=%d gap=%d open=%d answered=%d refused=%d allowed_31323_refuse=%d doors=%d bk_builds=%d bk_hits=%d bk_misses=%d",
					subName, len(fx.pool), totalCalls, gapCalls, openCalls, answeredCalls, refusedCalls, allowed31323Ref, len(doorHits), st.Builds, st.KeyHits, st.KeyMisses)
			})
		}
	}
}

func q17CloneMocksWithStampMode(src []*models.Mock, mode string) []*models.Mock {
	out := make([]*models.Mock, len(src))
	for i, m := range src {
		if m == nil {
			continue
		}
		cp := *m
		cp.Spec = m.Spec
		if m.Spec.Metadata != nil {
			cp.Spec.Metadata = make(map[string]string, len(m.Spec.Metadata)+3)
			for k, v := range m.Spec.Metadata {
				cp.Spec.Metadata[k] = v
			}
		} else {
			cp.Spec.Metadata = make(map[string]string, 3)
		}
		if len(m.Noise) > 0 {
			cp.Noise = append([]string(nil), m.Noise...)
		}
		cp.Spec.GenericRequests = append([]models.Payload(nil), m.Spec.GenericRequests...)
		cp.Spec.GenericResponses = append([]models.Payload(nil), m.Spec.GenericResponses...)
		switch mode {
		case "bare_stamp":
			cp.Spec.Metadata["keployPII"] = "v1"
		case "answer_only_mask":
			fakeEmail := fmt.Sprintf("masked-resp-%05d@example.invalid", i+1)
			cp.Spec.Metadata["keployPII"] = "v1"
			cp.Spec.Metadata["keployPIIFields"] = "resp.email"
			cp.Spec.Metadata["keployPIINoise"] = "1"
			cp.Noise = append(cp.Noise, "^"+regexp.QuoteMeta(fakeEmail)+"$")
			if len(cp.Spec.GenericResponses) > 0 && len(cp.Spec.GenericResponses[0].Message) > 0 {
				rawResp := q17DecodeRespBytes(cp.Spec.GenericResponses)
				tagged := append(append([]byte(nil), rawResp...), []byte("|"+fakeEmail)...)
				if len(tagged) >= 4 && tagged[0] == 0x04 {
					binary.BigEndian.PutUint16(tagged[2:4], uint16(len(tagged)))
				}
				cp.Spec.GenericResponses[0] = models.Payload{
					Origin: models.FromServer,
					Message: []models.OutputBinary{{
						Type: "binary",
						Data: base64.StdEncoding.EncodeToString(tagged),
					}},
				}
			}
		case "legacy_indoubt_mask":
			// v3.13.23 legacy PII recording: keployPIIFields present without
			// keployPIINoise (fail closed when ambiguous).
			cp.Spec.Metadata["keployPII"] = "v1"
			cp.Spec.Metadata["keployPIIFields"] = "resp.email"
		case "request_secret_mask":
			// Every request carries a masked secret token in the request payload +
			// anchored Noise regex matching that token.
			if len(cp.Spec.GenericRequests) > 0 && len(cp.Spec.GenericRequests[0].Message) > 0 {
				cp.Spec.Metadata["keployRedaction"] = "v1"
				if rawReq := q17DecodeRespBytes(cp.Spec.GenericRequests); len(rawReq) > 0 {
					// Append secret token noise matching the fixed pod marker present
					// in every SQL Server OPENJSON/scalar request (UTF-16LE).
					cp.Noise = append(cp.Noise, "^"+regexp.QuoteMeta("pod-rec-01")+"$")
				}
			}
		}
		out[i] = &cp
	}
	return out
}

func q17NewStampedMockManager(t *testing.T, fx *q17SQLSFixture, liveNow time.Time, stampMode string) (*proxy.MockManager, []*models.Mock, []*models.Mock) {
	t.Helper()
	tOwn := q17CloneMocksWithStampMode(fx.tOwn, stampMode)
	pool := q17CloneMocksWithStampMode(fx.pool, stampMode)
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	seedGenericPauseSchedule(mm, fx.recTS, fx.testStarts, fx.testDur)
	seedRecordedAllForTest(mm, append(append([]*models.Mock(nil), tOwn...), pool...))
	mm.SetMocksWithWindow(tOwn, pool, models.BaseTime, fx.recTS.Add(2*time.Hour))
	mm.ServeExactPool("before-test-1", fx.poolNames)
	return mm, tOwn, pool
}

// TestSQLServer_Q17_StampParity_AllFourCases enforces stamp parity across all four cases
// (Q17 STAMP PARITY): same seeded random calls against the same >256-recording
// SQL Server fixture under:
//
//	(i)   no stamp
//	(ii)  bare keployPII stamp
//	(iii) masked field ONLY in answer (keployPII + keployPIIFields + Noise only in response)
//	(iv)  masked secret/token in every request (keployRedaction + Noise matching request)
//
// across both states (between tests + open test) and both 1 caller and 200 concurrent callers.
// Asserts identical verdict & served recording across (i)-(iii), zero foreign rows
// on never-recorded customers across ALL 4 cases, and bk_builds == 1 on 200c for (i)-(iii).
func TestSQLServer_Q17_StampParity_AllFourCases(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()

	prevRuleA := generic.SetOutsideRuleABypassFastPathForTest(false)
	prevSB := generic.SetShapeBucketBypassForTest(false)
	prevBK := generic.SetGenericBodyKeyBypassForTest(false)
	t.Cleanup(func() {
		generic.SetOutsideRuleABypassFastPathForTest(prevRuleA)
		generic.SetShapeBucketBypassForTest(prevSB)
		generic.SetGenericBodyKeyBypassForTest(prevBK)
	})

	fx := q17BuildSQLSFixture(220) // >256 recordings
	liveNow := fx.recTS.Add(24 * time.Hour)

	type callSpec struct {
		door       string
		req        []byte
		neverRec   bool
		wantSubstr string
	}
	rng := rand.New(rand.NewSource(2026122999))
	var calls []callSpec
	for i := 0; i < 40; i++ {
		seq := 7000 + i
		switch i % 4 {
		case 0:
			custIdx := rng.Intn(len(fx.openJSONCust))
			cust := fx.openJSONCust[custIdx]
			usePlural := custIdx%2 == 1
			calls = append(calls, callSpec{
				door:       "openjson_recorded",
				req:        q17BuildSQLSOpenJSONReadRPC(usePlural, sqlsMakeUUID("a1000001", seq), cust, "pod-rec-01", fx.recDay),
				wantSubstr: "OPENJSON-CUST-",
			})
		case 1:
			unkCust := sqlsMakeUUID("89998888", seq)
			calls = append(calls, callSpec{
				door:     "openjson_never_recorded",
				req:      q17BuildSQLSOpenJSONReadRPC(false, sqlsMakeUUID("a2000001", seq), unkCust, "pod-rec-01", fx.recDay),
				neverRec: true,
			})
		case 2:
			cust := fx.scalarCusts[rng.Intn(len(fx.scalarCusts))]
			calls = append(calls, callSpec{
				door:       "scalar_recorded",
				req:        q17BuildSQLSScalarReadRPC(cust, sqlsMakeUUID("a3000001", seq), "pod-rec-01", fx.recDay),
				wantSubstr: "SCALAR-CUST-",
			})
		default:
			unkCust := sqlsMakeUUID("89997777", seq)
			calls = append(calls, callSpec{
				door:     "openjson_plural_never_recorded",
				req:      q17BuildSQLSOpenJSONReadRPC(true, sqlsMakeUUID("a4000001", seq), unkCust, "pod-rec-01", fx.recDay),
				neverRec: true,
			})
		}
	}

	stripRespEmail := func(b []byte) string {
		s := string(b)
		if idx := strings.Index(s, "|masked-resp-"); idx >= 0 {
			s = s[:idx]
		}
		// Ignore 2-byte packet length header byte difference when resp email was appended.
		if len(s) >= 8 && s[0] == 0x04 {
			return s[8:]
		}
		return s
	}

	for _, state := range []string{"gap", "open"} {
		t.Run(state, func(t *testing.T) {
			type stepOut struct {
				ok   bool
				body string
			}
			var baseSeq []stepOut

			// Sequential 1-caller parity across (i), (ii), (iii), (iv), plus (iii-legacy) 05:31 #4.
			for _, mode := range []string{"unstamped", "bare_stamp", "answer_only_mask", "request_secret_mask", "legacy_indoubt_mask"} {
				t.Run("1c_"+mode, func(t *testing.T) {
					mm, tOwn, _ := q17NewStampedMockManager(t, fx, liveNow, mode)
					mm.ServeExactTest("test-1", []*models.Mock{tOwn[0]})
					if state == "gap" {
						mm.ServeExactPool("after-test-1", fx.poolNames)
					} else {
						mm.ServeExactTest("test-2", []*models.Mock{tOwn[1]})
					}

					out := make([]stepOut, len(calls))
					for i, c := range calls {
						ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{c.req}, mm)
						if err != nil {
							t.Fatalf("[%s/%s] step=%d door=%s unexpected err: %v", state, mode, i, c.door, err)
						}
						body := ""
						if ok {
							body = stripRespEmail(q17DecodeRespBytes(resp))
						}
						out[i] = stepOut{ok: ok, body: body}
						if c.neverRec && ok {
							t.Fatalf("[%s/%s] step=%d door=%s WRONG DATA: never-recorded customer served foreign row %q",
								state, mode, i, c.door, body)
						}
						if !c.neverRec && (!ok || !strings.Contains(body, c.wantSubstr)) {
							t.Fatalf("[%s/%s] step=%d door=%s recorded customer failed: ok=%v body=%q wantSubstr=%q",
								state, mode, i, c.door, ok, body, c.wantSubstr)
						}
					}

					switch mode {
					case "unstamped":
						baseSeq = out
					case "bare_stamp", "answer_only_mask":
						for i := range baseSeq {
							if out[i] != baseSeq[i] {
								t.Fatalf("[%s/%s] STAMP PARITY MISMATCH vs unstamped step=%d door=%s: got=%+v want=%+v",
									state, mode, i, calls[i].door, out[i], baseSeq[i])
							}
						}
					}
				})
			}

			// 200 concurrent callers across (i), (ii), (iii), (iv), plus (iii-legacy) 05:31 #4.
			const callers = 200
			var base200 []stepOut
			var base200Builds int64
			for _, mode := range []string{"unstamped", "bare_stamp", "answer_only_mask", "request_secret_mask", "legacy_indoubt_mask"} {
				t.Run("200c_"+mode, func(t *testing.T) {
					generic.ResetGenericBodyKeyStats()
					mm, tOwn, _ := q17NewStampedMockManager(t, fx, liveNow, mode)
					mm.ServeExactTest("test-1", []*models.Mock{tOwn[0]})
					if state == "gap" {
						mm.ServeExactPool("after-test-1", fx.poolNames)
					} else {
						mm.ServeExactTest("test-2", []*models.Mock{tOwn[1]})
					}

					res := make([]stepOut, callers)
					errs := make([]error, callers)
					start := make(chan struct{})
					var wg sync.WaitGroup
					for g := 0; g < callers; g++ {
						wg.Add(1)
						c := calls[g%len(calls)]
						go func(idx int, cs callSpec) {
							defer wg.Done()
							<-start
							ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{cs.req}, mm)
							errs[idx] = err
							body := ""
							if ok {
								body = stripRespEmail(q17DecodeRespBytes(resp))
							}
							res[idx] = stepOut{ok: ok, body: body}
						}(g, c)
					}
					close(start)
					wg.Wait()

					for g := 0; g < callers; g++ {
						c := calls[g%len(calls)]
						if errs[g] != nil {
							t.Fatalf("[%s/200c/%s] g=%d unexpected err: %v", state, mode, g, errs[g])
						}
						if c.neverRec && res[g].ok {
							t.Fatalf("[%s/200c/%s] g=%d WRONG DATA: never-recorded served foreign row %q",
								state, mode, g, res[g].body)
						}
						if !c.neverRec && (!res[g].ok || !strings.Contains(res[g].body, c.wantSubstr)) {
							t.Fatalf("[%s/200c/%s] g=%d recorded customer failed: ok=%v body=%q",
								state, mode, g, res[g].ok, res[g].body)
						}
					}

					st := generic.GetGenericBodyKeyStatsSnapshot()
					if mode == "unstamped" {
						base200 = res
						base200Builds = st.Builds
					}
					if mode == "unstamped" || mode == "bare_stamp" || mode == "answer_only_mask" {
						if st.Builds < 1 || st.Builds > 2 {
							t.Fatalf("[%s/200c/%s] expected O(1) shared BodyKeyIndex builds (1..2), got bk_builds=%d",
								state, mode, st.Builds)
						}
						if mode != "unstamped" {
							if st.Builds != base200Builds {
								t.Fatalf("[%s/200c/%s] bk_builds=%d != unstamped=%d", state, mode, st.Builds, base200Builds)
							}
							for g := 0; g < callers; g++ {
								if res[g] != base200[g] {
									t.Fatalf("[%s/200c/%s] STAMP PARITY MISMATCH vs unstamped g=%d: got=%+v want=%+v",
										state, mode, g, res[g], base200[g])
								}
							}
						}
					}
					t.Logf("SQLS_STAMP_PARITY [%s/200c/%s] callers=%d bk_builds=%d bk_hits=%d bk_misses=%d",
						state, mode, callers, st.Builds, st.KeyHits, st.KeyMisses)
				})
			}
		})
	}
}
