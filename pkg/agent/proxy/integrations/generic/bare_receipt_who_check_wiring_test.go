package generic

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func buildBareReceiptNamedRPC(stmt, paramDecl string, names, vals []string) []byte {
	allHdr := make([]byte, 22)
	binary.LittleEndian.PutUint32(allHdr[0:4], 22)
	binary.LittleEndian.PutUint32(allHdr[4:8], 18)
	binary.LittleEndian.PutUint16(allHdr[8:10], 2)
	binary.LittleEndian.PutUint32(allHdr[18:22], 1)

	encodeNamedNVarChar := func(name, val string) []byte {
		var b []byte
		nu := utf16.Encode([]rune(name))
		b = append(b, byte(len(nu)))
		for _, r := range nu {
			b = binary.LittleEndian.AppendUint16(b, r)
		}
		b = append(b, 0x00, 0xE7)
		vu := utf16.Encode([]rune(val))
		vBytes := make([]byte, len(vu)*2)
		for i, r := range vu {
			binary.LittleEndian.PutUint16(vBytes[i*2:], r)
		}
		maxLen := len(vBytes)
		if maxLen < 2 {
			maxLen = 2
		}
		b = binary.LittleEndian.AppendUint16(b, uint16(maxLen))
		b = append(b, 0x09, 0x04, 0xD0, 0x00, 0x34)
		b = binary.LittleEndian.AppendUint16(b, uint16(len(vBytes)))
		b = append(b, vBytes...)
		return b
	}

	var body []byte
	body = append(body, allHdr...)
	body = append(body, 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00)
	body = append(body, encodeNamedNVarChar("", stmt)...)
	body = append(body, encodeNamedNVarChar("", paramDecl)...)
	for i := range names {
		body = append(body, encodeNamedNVarChar(names[i], vals[i])...)
	}

	hdr := make([]byte, 8)
	hdr[0] = 0x03
	hdr[1] = 0x01
	binary.BigEndian.PutUint16(hdr[2:4], uint16(8+len(body)))
	hdr[6] = 1
	return append(hdr, body...)
}

type bareReceiptWiringDB struct {
	integrations.MockMemDb
	mu              sync.Mutex
	setGen          uint64
	allMocks        []*models.Mock
	filtered        []*models.Mock
	unfiltered      []*models.Mock
	owned           []*models.Mock
	ownMap          map[string]bool
	outsideMap      map[string]bool
	mappedMap       map[string]bool
	spentMap        map[string]bool
	claimed         map[string]bool
	outside         bool
	beforeFirstTest bool
	sched           *models.WindowSchedule
	curPause        int
	windowStart     time.Time
	windowEnd       time.Time
	now             time.Time
	slots           map[any]any
}

func (db *bareReceiptWiringDB) ExactServing() bool { return true }

func (db *bareReceiptWiringDB) SequenceView() (integrations.SequenceView, bool) {
	if db.outside {
		return integrations.SequenceView{Test: ""}, true
	}
	return integrations.SequenceView{Test: "open-test"}, true
}

func (db *bareReceiptWiringDB) GetSessionMocks() ([]*models.Mock, error) {
	return db.GetUnFilteredMocks()
}

func (db *bareReceiptWiringDB) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	return db.GetFilteredMocks()
}

func (db *bareReceiptWiringDB) GetConnectionMocks(_ string) ([]*models.Mock, error) {
	return nil, nil
}

func (db *bareReceiptWiringDB) MarkMockAsUsed(_ models.Mock) bool { return true }

func (db *bareReceiptWiringDB) DeleteStartupMock(_ models.Mock) bool { return false }

func (db *bareReceiptWiringDB) IsTestWindowActive() bool { return !db.outside }

func (db *bareReceiptWiringDB) ClaimOnce(key string) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.claimed == nil {
		db.claimed = make(map[string]bool)
	}
	if db.claimed[key] {
		return false
	}
	db.claimed[key] = true
	return true
}

func (db *bareReceiptWiringDB) GetFilteredMocks() ([]*models.Mock, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	out := make([]*models.Mock, len(db.filtered))
	copy(out, db.filtered)
	return out, nil
}

func (db *bareReceiptWiringDB) GetUnFilteredMocks() ([]*models.Mock, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	out := make([]*models.Mock, len(db.unfiltered))
	copy(out, db.unfiltered)
	return out, nil
}

func (db *bareReceiptWiringDB) UpdateUnFilteredMock(old, upd *models.Mock) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	for i, m := range db.unfiltered {
		if m == old {
			db.unfiltered[i] = upd
			if old != nil && old.Name != "" {
				db.spentMap[old.Name] = true
			}
			return true
		}
	}
	return false
}

func (db *bareReceiptWiringDB) DeleteFilteredMock(mock models.Mock) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	for i, m := range db.filtered {
		if m != nil && m.Name == mock.Name {
			db.filtered = append(db.filtered[:i], db.filtered[i+1:]...)
			db.spentMap[mock.Name] = true
			return true
		}
	}
	return false
}

func (db *bareReceiptWiringDB) DeleteUnFilteredMock(mock models.Mock) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	for i, m := range db.unfiltered {
		if m != nil && m.Name == mock.Name {
			db.unfiltered = append(db.unfiltered[:i], db.unfiltered[i+1:]...)
			db.spentMap[mock.Name] = true
			return true
		}
	}
	return false
}

func (db *bareReceiptWiringDB) GetMySQLCountsTotal() (int, int, int) { return 0, 0, 0 }

func (db *bareReceiptWiringDB) WindowSnapshot() models.WindowSnapshot {
	return models.WindowSnapshot{
		Active:         !db.outside,
		FirstTestFired: !db.beforeFirstTest,
	}
}

func (db *bareReceiptWiringDB) RecordedWindowSchedule() *models.WindowSchedule {
	return db.sched
}

func (db *bareReceiptWiringDB) RunPlace() models.RunPlace {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.sched == nil {
		return models.RunPlace{}
	}
	return models.RunPlace{
		Windows: db.sched,
		Reached: db.curPause * 2,
	}
}

func (db *bareReceiptWiringDB) RunPlaceChanged() <-chan struct{} { return nil }

func (db *bareReceiptWiringDB) OpenTestRecordings() []*models.Mock { return nil }

func (db *bareReceiptWiringDB) ClaimHold(string) bool { return false }

func (db *bareReceiptWiringDB) IdleUntilRunPlaceChanges(<-chan struct{}, func() func()) (func(), bool) {
	return nil, false
}

func (db *bareReceiptWiringDB) InTestWindow(t time.Time) bool {
	if db.outside || db.windowStart.IsZero() || db.windowEnd.IsZero() || t.IsZero() {
		return false
	}
	return !t.Before(db.windowStart) && !t.After(db.windowEnd)
}

func (db *bareReceiptWiringDB) InRecordedTestWindow(t time.Time) (bool, bool) {
	if db.sched == nil || db.sched.Len() == 0 {
		return false, false
	}
	_, _, owned := db.sched.OwnerOf(t, models.MockWindowEdgeSkew)
	return owned, true
}

func (db *bareReceiptWiringDB) SameRecordedTestWindow(a, b time.Time) (bool, bool) {
	if db.sched == nil || db.sched.Len() == 0 {
		return false, false
	}
	ia, _, oka := db.sched.OwnerOf(a, models.MockWindowEdgeSkew)
	ib, _, okb := db.sched.OwnerOf(b, models.MockWindowEdgeSkew)
	return oka && okb && ia == ib, true
}

func (db *bareReceiptWiringDB) AppClockNow(real time.Time) (time.Time, bool) {
	if db.now.IsZero() {
		return real, false
	}
	return db.now, true
}

func (db *bareReceiptWiringDB) CurrentTestWindow() (time.Time, time.Time) {
	return db.windowStart, db.windowEnd
}

func (db *bareReceiptWiringDB) InboundOrigin() (*dynamicval.KnownSet, bool) {
	return nil, false
}

func (db *bareReceiptWiringDB) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes {
	return nil
}

func (db *bareReceiptWiringDB) IsOutsideTest() bool {
	return db.outside
}

func (db *bareReceiptWiringDB) BeforeFirstTest() bool {
	return db.beforeFirstTest
}

func (db *bareReceiptWiringDB) MappedToOtherTest(name string) bool {
	return db.mappedMap[name]
}

func (db *bareReceiptWiringDB) IsOutsideEveryTestRecording(m *models.Mock) bool {
	return m != nil && db.outsideMap[m.Name]
}

func (db *bareReceiptWiringDB) OwnedByOpenTest(m *models.Mock) bool {
	return m != nil && db.ownMap[m.Name]
}

func (db *bareReceiptWiringDB) IsOutsidePoolUsed(name string) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.spentMap[name]
}

func (db *bareReceiptWiringDB) OwnedRecordings() (uint64, []*models.Mock, bool) {
	if db.outside {
		return db.setGen, nil, false
	}
	return db.setGen, db.owned, true
}

func (db *bareReceiptWiringDB) RecordedSetGen() uint64 {
	return db.setGen
}

func (db *bareReceiptWiringDB) Keep(slot any, mk func() any) (any, bool) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.slots == nil {
		db.slots = make(map[any]any)
	}
	if v, ok := db.slots[slot]; ok {
		return v, true
	}
	v := mk()
	db.slots[slot] = v
	return v, true
}

func (db *bareReceiptWiringDB) WhenRestaged(_ any, _ func()) {}

func (db *bareReceiptWiringDB) RangeRecordedSetRequestsOnly(
	_ integrations.MockMemDb,
	kind models.Kind,
	visit func(name string, load func() (*models.Mock, error)) bool,
) (bool, error) {
	for _, m := range db.allMocks {
		mc := m
		if mc == nil || (kind != "" && mc.Kind != kind) {
			continue
		}
		if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
			break
		}
	}
	return true, nil
}

func (db *bareReceiptWiringDB) RangeAllRecordedSetRequestsOnly(
	_ integrations.MockMemDb,
	visit func(name string, load func() (*models.Mock, error)) bool,
) (bool, error) {
	return db.RangeRecordedSetRequestsOnly(db, "", visit)
}

func makeBareReceiptWiringMock(
	name string,
	req, resp []byte,
	ts time.Time,
	isBinary bool,
	isFiltered bool,
	noise []string,
	reqBodyNoise map[string][]string,
) *models.Mock {
	msgType := models.String
	reqData := string(req)
	respData := string(resp)
	if isBinary {
		msgType = "binary"
		reqData = base64.StdEncoding.EncodeToString(req)
		respData = base64.StdEncoding.EncodeToString(resp)
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    name,
		Noise:   noise,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"connID": "0",
				"type":   "config",
			},
			GenericRequests: []models.Payload{
				{
					Origin: models.FromClient,
					Message: []models.OutputBinary{
						{Type: msgType, Data: reqData},
					},
				},
			},
			GenericResponses: []models.Payload{
				{
					Origin: models.FromServer,
					Message: []models.OutputBinary{
						{Type: msgType, Data: respData},
					},
				},
			},
			ReqBodyNoise:     reqBodyNoise,
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: isFiltered,
		},
	}
}

func buildWiringPauseSchedule(base time.Time, numTests int) (
	*models.WindowSchedule,
	func(pauseIdx int, offset time.Duration) time.Time,
) {
	windows := make([]models.TestWindow, 0, numTests)
	for i := 0; i < numTests; i++ {
		ws := base.Add(time.Duration(i*20) * time.Second)
		windows = append(windows, models.TestWindow{
			TestCase: fmt.Sprintf("test-%d", i+1),
			Start:    ws,
			End:      ws.Add(5 * time.Second),
		})
	}
	sched := models.NewWindowSchedule(windows)
	pauseTime := func(pauseIdx int, offset time.Duration) time.Time {
		return base.Add(time.Duration((pauseIdx-1)*20+10)*time.Second + offset)
	}
	return sched, pauseTime
}

type bareReceiptProtoSpec struct {
	name          string
	isBinary      bool
	orderField    string
	ownerField    string
	customerField string
	writeOrderReq func(orderNo, stage string, attempt int) []byte
	readOrderReq  func(orderNo, stage string, attempt int) []byte
	writeOwnerReq func(owner, note string) []byte
	readOwnerReq  func(owner, note string) []byte
	writeCustReq  func(customer, note string) []byte
	bareResp      func() []byte
	dataResp      func(tag string) []byte
}

func bareReceiptProtoSpecs() []bareReceiptProtoSpec {
	return []bareReceiptProtoSpec{
		{
			name:          "generic_json",
			isBinary:      false,
			orderField:    "body.order_num",
			ownerField:    "body.locked_by",
			customerField: "body.customer",
			writeOrderReq: func(orderNo, stage string, attempt int) []byte {
				if attempt > 0 {
					return []byte(fmt.Sprintf(
						`{"op":"insert","table":"jobs","order_num":%q,"event":%q,"attempt":%d}`,
						orderNo, stage, attempt,
					))
				}
				return []byte(fmt.Sprintf(
					`{"op":"insert","table":"jobs","order_num":%q,"event":%q}`,
					orderNo, stage,
				))
			},
			readOrderReq: func(orderNo, stage string, attempt int) []byte {
				if attempt > 0 {
					return []byte(fmt.Sprintf(
						`{"op":"get","table":"jobs","order_num":%q,"event":%q,"attempt":%d}`,
						orderNo, stage, attempt,
					))
				}
				return []byte(fmt.Sprintf(
					`{"op":"get","table":"jobs","order_num":%q,"event":%q}`,
					orderNo, stage,
				))
			},
			writeOwnerReq: func(owner, note string) []byte {
				return []byte(fmt.Sprintf(
					`{"op":"update","table":"leases","locked_by":%q,"note":%q}`,
					owner, note,
				))
			},
			readOwnerReq: func(owner, note string) []byte {
				return []byte(fmt.Sprintf(
					`{"op":"get","table":"leases","locked_by":%q,"note":%q}`,
					owner, note,
				))
			},
			writeCustReq: func(customer, note string) []byte {
				return []byte(fmt.Sprintf(
					`{"op":"update","table":"orders","customer":%q,"note":%q}`,
					customer, note,
				))
			},
			bareResp: func() []byte { return []byte("OK\n") },
			dataResp: func(tag string) []byte { return []byte(fmt.Sprintf(`{"row":%q}`, tag)) },
		},
		{
			name:          "sqlserver_batch",
			isBinary:      true,
			orderField:    "sql.col.order_num",
			ownerField:    "sql.col.locked_by",
			customerField: "sql.col.customer",
			writeOrderReq: func(orderNo, stage string, attempt int) []byte {
				if attempt > 0 {
					return mk0937TDSBatch(fmt.Sprintf(
						"INSERT INTO jobs (order_num, event, attempt) VALUES ('%s', '%s', %d)",
						orderNo, stage, attempt,
					))
				}
				return mk0937TDSBatch(fmt.Sprintf(
					"INSERT INTO jobs (order_num, event) VALUES ('%s', '%s')",
					orderNo, stage,
				))
			},
			readOrderReq: func(orderNo, stage string, attempt int) []byte {
				if attempt > 0 {
					return mk0937TDSBatch(fmt.Sprintf(
						"SELECT id FROM jobs WHERE order_num = '%s' AND event = '%s' AND attempt = %d",
						orderNo, stage, attempt,
					))
				}
				return mk0937TDSBatch(fmt.Sprintf(
					"SELECT id FROM jobs WHERE order_num = '%s' AND event = '%s'",
					orderNo, stage,
				))
			},
			writeOwnerReq: func(owner, note string) []byte {
				return mk0937TDSBatch(fmt.Sprintf(
					"UPDATE leases SET locked_by = '%s', note = '%s' WHERE name = 'jobs'",
					owner, note,
				))
			},
			readOwnerReq: func(owner, note string) []byte {
				return mk0937TDSBatch(fmt.Sprintf(
					"SELECT name FROM leases WHERE locked_by = '%s' AND note = '%s'",
					owner, note,
				))
			},
			writeCustReq: func(customer, note string) []byte {
				return mk0937TDSBatch(fmt.Sprintf(
					"UPDATE orders SET customer = '%s', note = '%s' WHERE status = 'open'",
					customer, note,
				))
			},
			bareResp: buildTDSDoneResp,
			dataResp: buildTDSRowResp,
		},
		{
			name:          "sqlserver_rpc",
			isBinary:      true,
			orderField:    "tds.param.@p1",
			ownerField:    "tds.param.@locked_by",
			customerField: "tds.param.@p1",
			writeOrderReq: func(orderNo, stage string, attempt int) []byte {
				if attempt > 0 {
					return buildTDSSpExecuteSQLListWriteRPC(
						"INSERT INTO jobs (order_num, event, attempt) VALUES (@p1, @p2, @p3)",
						"@p1 nvarchar(32),@p2 nvarchar(32),@p3 nvarchar(8)",
						[]string{orderNo, stage, fmt.Sprintf("%d", attempt)},
					)
				}
				return buildTDSSpExecuteSQLListWriteRPC(
					"INSERT INTO jobs (order_num, event) VALUES (@p1, @p2)",
					"@p1 nvarchar(32),@p2 nvarchar(32)",
					[]string{orderNo, stage},
				)
			},
			readOrderReq: func(orderNo, stage string, attempt int) []byte {
				if attempt > 0 {
					return buildTDSSpExecuteSQLListWriteRPC(
						"SELECT id FROM jobs WHERE order_num = @p1 AND event = @p2 AND attempt = @p3",
						"@p1 nvarchar(32),@p2 nvarchar(32),@p3 nvarchar(8)",
						[]string{orderNo, stage, fmt.Sprintf("%d", attempt)},
					)
				}
				return buildTDSSpExecuteSQLListWriteRPC(
					"SELECT id FROM jobs WHERE order_num = @p1 AND event = @p2",
					"@p1 nvarchar(32),@p2 nvarchar(32)",
					[]string{orderNo, stage},
				)
			},
			writeOwnerReq: func(owner, note string) []byte {
				return buildBareReceiptNamedRPC(
					"UPDATE leases SET locked_by = @locked_by, note = @note WHERE name = 'jobs'",
					"@locked_by nvarchar(64),@note nvarchar(32)",
					[]string{"@locked_by", "@note"},
					[]string{owner, note},
				)
			},
			readOwnerReq: func(owner, note string) []byte {
				return buildBareReceiptNamedRPC(
					"SELECT name FROM leases WHERE locked_by = @locked_by AND note = @note",
					"@locked_by nvarchar(64),@note nvarchar(32)",
					[]string{"@locked_by", "@note"},
					[]string{owner, note},
				)
			},
			writeCustReq: func(customer, note string) []byte {
				return buildTDSSpExecuteSQLListWriteRPC(
					"UPDATE orders SET customer = @p1, note = @p2 WHERE status = 'open'",
					"@p1 nvarchar(64),@p2 nvarchar(32)",
					[]string{customer, note},
				)
			},
			bareResp: buildTDSDoneResp,
			dataResp: buildTDSRowResp,
		},
	}
}

func newPauseSpanDB(
	gen uint64,
	sched *models.WindowSchedule,
	now time.Time,
	mocks []*models.Mock,
) *bareReceiptWiringDB {
	outsideMap := make(map[string]bool, len(mocks))
	for _, m := range mocks {
		if m != nil {
			outsideMap[m.Name] = true
		}
	}
	return &bareReceiptWiringDB{
		setGen:          gen,
		allMocks:        mocks,
		unfiltered:      append([]*models.Mock(nil), mocks...),
		outsideMap:      outsideMap,
		spentMap:        make(map[string]bool),
		outside:         true,
		beforeFirstTest: false,
		sched:           sched,
		curPause:        1,
		now:             now,
	}
}

// buildSpanningPauseMocks creates a pause recording set where job 1 spans
// pause 1 ("started") and pause 2 ("finished") across test 2, and job 2 runs
// in pause 3 ("started") and pause 4 ("finished") across test 4. When
// repeatSameRest is true, job 1 repeats the exact same "started" rest in both
// pauses (so it is a repeating business entity, not a single spanning job).
func buildSpanningPauseMocks(
	ps bareReceiptProtoSpec,
	pauseTime func(int, time.Duration) time.Time,
	reqFn func(orderNo, stage string, attempt int) []byte,
	respFn func(tag string) []byte,
	attempt int,
	noise []string,
	reqBodyNoise map[string][]string,
	repeatSameRest bool,
) []*models.Mock {
	stage2 := "finished"
	if repeatSameRest {
		stage2 = "started"
	}
	type item struct {
		name  string
		pause int
		off   time.Duration
		order string
		stage string
	}
	items := []item{
		{"m-j1-a", 1, 100 * time.Millisecond, "ORD-20261230-1701", "started"},
		{"m-j1-b", 2, 100 * time.Millisecond, "ORD-20261230-1701", stage2},
		{"m-j2-a", 3, 100 * time.Millisecond, "ORD-20261230-1702", "started"},
		{"m-j2-b", 4, 100 * time.Millisecond, "ORD-20261230-1702", stage2},
	}
	out := make([]*models.Mock, 0, len(items))
	for _, it := range items {
		out = append(out, makeBareReceiptWiringMock(
			it.name,
			reqFn(it.order, it.stage, attempt),
			respFn(it.name),
			pauseTime(it.pause, it.off),
			ps.isBinary,
			false,
			noise,
			reqBodyNoise,
		))
	}
	return out
}

func TestGeneric_BareReceiptRule5Wiring_AllSites(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(15 * time.Minute)
	sched, pauseTime := buildWiringPauseSchedule(base, 6)

	var genSeq uint64 = 91000
	nextGen := func() uint64 {
		genSeq++
		return genSeq
	}

	protos := bareReceiptProtoSpecs()

	type contrastCase struct {
		name           string
		isRead         bool
		dataAnswer     bool
		repeatSameRest bool
		wantAllow      bool
	}
	pauseContrasts := []contrastCase{
		{name: "bare_receipt_write_admitted", wantAllow: true},
		{name: "data_returning_write_refused", dataAnswer: true, wantAllow: false},
		{name: "read_request_refused", isRead: true, wantAllow: false},
		{name: "bare_receipt_repeated_same_rest_refused", repeatSameRest: true, wantAllow: false},
	}

	for _, ps := range protos {
		ps := ps
		t.Run(ps.name, func(t *testing.T) {
			reqFnFor := func(isRead bool) func(string, string, int) []byte {
				if isRead {
					return ps.readOrderReq
				}
				return ps.writeOrderReq
			}
			respFnFor := func(dataAnswer bool) func(string) []byte {
				if dataAnswer {
					return ps.dataResp
				}
				return func(string) []byte { return ps.bareResp() }
			}

			// Site 1: genericLearnedMarkAllowsCandidate with len(marks) == 0
			// (secret/PII noise present, unmasked order_num differs).
			t.Run("site1_learned_mark_unmarked_noise", func(t *testing.T) {
				for _, tc := range pauseContrasts {
					t.Run(tc.name, func(t *testing.T) {
						reqFn := reqFnFor(tc.isRead)
						respFn := respFnFor(tc.dataAnswer)
						mocks := buildSpanningPauseMocks(
							ps, pauseTime, reqFn, respFn, 0,
							[]string{"^secret-noise$"}, nil, tc.repeatSameRest,
						)
						db := newPauseSpanDB(nextGen(), sched, liveNow, mocks)
						liveRaw := reqFn("ORD-20261230-9701", "started", 0)
						baseOpts := integrations.DynamicValOptions(db, mocks[0].Spec.ReqTimestampMock)
						got := genericLearnedMarkAllowsCandidate(ctx, db, nil, liveRaw, mocks[0], mocks, baseOpts)
						if got != tc.wantAllow {
							t.Fatalf("genericLearnedMarkAllowsCandidate(len(marks)==0) = %v, want %v", got, tc.wantAllow)
						}
					})
				}
			})

			// Site 2: genericLearnedMarkAllowsCandidate with len(marks) > 0
			// via FilterByLearnedMarkPrecedenceWithRule5BareReceipt.
			t.Run("site2_learned_mark_precedence", func(t *testing.T) {
				for _, tc := range pauseContrasts {
					t.Run(tc.name, func(t *testing.T) {
						reqFn := reqFnFor(tc.isRead)
						respFn := respFnFor(tc.dataAnswer)
						marks := map[string][]string{ps.orderField: {"learned"}}
						mocks := buildSpanningPauseMocks(
							ps, pauseTime, reqFn, respFn, 0,
							nil, marks, tc.repeatSameRest,
						)
						db := newPauseSpanDB(nextGen(), sched, liveNow, mocks)
						liveRaw := reqFn("ORD-20261230-9701", "started", 0)
						baseOpts := integrations.DynamicValOptions(db, mocks[0].Spec.ReqTimestampMock)
						got := genericLearnedMarkAllowsCandidate(ctx, db, [][]byte{liveRaw}, liveRaw, mocks[0], mocks, baseOpts)
						if got != tc.wantAllow {
							t.Fatalf("genericLearnedMarkAllowsCandidate(precedence) = %v, want %v", got, tc.wantAllow)
						}
					})
				}
			})

			// Site 3: genericLearnedMarkAllowsCandidate fallback after
			// len(winners) == 0 when an unmarked plain-number sibling field
			// also differs alongside the marked order field.
			t.Run("site3_learned_mark_sibling_fallback", func(t *testing.T) {
				for _, tc := range pauseContrasts {
					t.Run(tc.name, func(t *testing.T) {
						reqFn := reqFnFor(tc.isRead)
						respFn := respFnFor(tc.dataAnswer)
						marks := map[string][]string{ps.orderField: {"learned"}}
						mocks := buildSpanningPauseMocks(
							ps, pauseTime, reqFn, respFn, 1,
							nil, marks, tc.repeatSameRest,
						)
						db := newPauseSpanDB(nextGen(), sched, liveNow, mocks)
						liveRaw := reqFn("ORD-20261230-9701", "started", 2)
						baseOpts := integrations.DynamicValOptions(db, mocks[0].Spec.ReqTimestampMock)
						got := genericLearnedMarkAllowsCandidate(ctx, db, nil, liveRaw, mocks[0], mocks, baseOpts)
						if got != tc.wantAllow {
							t.Fatalf("genericLearnedMarkAllowsCandidate(fallback) = %v, want %v", got, tc.wantAllow)
						}
					})
				}
			})

			// Site 4: genericOpenOwnRule5Refuses in an open test with a
			// repeating app-made-per-start lock owner field (12-char container
			// ID shape), including cached-lookup isolation when a
			// data-returning candidate is judged right after a bare-receipt
			// candidate.
			t.Run("site4_open_own_rule5_and_cache_isolation", func(t *testing.T) {
				openStart := base.Add(10 * time.Minute)
				openEnd := openStart.Add(2 * time.Minute)
				podA := "3f2a9c1b7d4e"
				podB := "8b4e1d2a9c6f"
				podLive := "7d5c3a8e1b90"

				buildOpenDB := func(reqFn func(string, string) []byte, respFn func(string) []byte, vA, vB string) (*bareReceiptWiringDB, []*models.Mock, *models.Mock) {
					prevA := makeBareReceiptWiringMock("prev-a", reqFn(vA, "tick-prev"), respFn("prev-a"), base.Add(1*time.Minute), ps.isBinary, false, nil, nil)
					prevB := makeBareReceiptWiringMock("prev-b", reqFn(vB, "tick-prev"), respFn("prev-b"), base.Add(2*time.Minute), ps.isBinary, false, nil, nil)
					ownA1 := makeBareReceiptWiringMock("own-a1", reqFn(vA, "tick-1"), respFn("own-a1"), openStart.Add(1*time.Second), ps.isBinary, true, nil, nil)
					ownA2 := makeBareReceiptWiringMock("own-a2", reqFn(vA, "tick-2"), respFn("own-a2"), openStart.Add(2*time.Second), ps.isBinary, true, nil, nil)
					ownB1 := makeBareReceiptWiringMock("own-b1", reqFn(vB, "tick-1"), respFn("own-b1"), openStart.Add(3*time.Second), ps.isBinary, true, nil, nil)
					ownB2 := makeBareReceiptWiringMock("own-b2", reqFn(vB, "tick-2"), respFn("own-b2"), openStart.Add(4*time.Second), ps.isBinary, true, nil, nil)
					all := []*models.Mock{prevA, prevB, ownA1, ownA2, ownB1, ownB2}
					own := []*models.Mock{ownA1, ownA2, ownB1, ownB2}
					ownMap := map[string]bool{
						"own-a1": true, "own-a2": true, "own-b1": true, "own-b2": true,
					}
					mappedMap := map[string]bool{"prev-a": true, "prev-b": true}
					db := &bareReceiptWiringDB{
						setGen:          nextGen(),
						allMocks:        all,
						filtered:        append([]*models.Mock(nil), own...),
						owned:           own,
						ownMap:          ownMap,
						mappedMap:       mappedMap,
						spentMap:        make(map[string]bool),
						outside:         false,
						beforeFirstTest: false,
						windowStart:     openStart,
						windowEnd:       openEnd,
						now:             liveNow,
					}
					return db, all, ownA1
				}

				// Positive: bare-receipt write with repeating lock-owner container ID -> admitted.
				bareDB, bareAll, bareCand := buildOpenDB(ps.writeOwnerReq, func(string) []byte { return ps.bareResp() }, podA, podB)
				liveOwnerWrite := ps.writeOwnerReq(podLive, "tick-1")
				var cached *integrations.LearnedMarkRule5Lookup
				if genericOpenOwnRule5Refuses(bareDB, bareCand, liveOwnerWrite, nil, bareAll, &cached) {
					t.Fatalf("genericOpenOwnRule5Refuses refused bare-receipt repeating lock-owner write")
				}
				if cached == nil {
					t.Fatalf("expected cached LearnedMarkRule5Lookup to be populated")
				}

				// Negative (cache isolation): reuse the SAME cached lookup on a
				// data-returning own write candidate -> MUST refuse (flag must reset).
				dataCand := makeBareReceiptWiringMock("own-a1", ps.writeOwnerReq(podA, "tick-1"), ps.dataResp("row-1"), openStart.Add(1*time.Second), ps.isBinary, true, nil, nil)
				if !genericOpenOwnRule5Refuses(bareDB, dataCand, liveOwnerWrite, nil, bareAll, &cached) {
					t.Fatalf("genericOpenOwnRule5Refuses MUST refuse data-returning write even when reusing cached lookup")
				}

				// Negative: read request with identical repeating lock-owner field -> MUST refuse.
				readDB, readAll, readCand := buildOpenDB(ps.readOwnerReq, func(string) []byte { return ps.bareResp() }, podA, podB)
				liveOwnerRead := ps.readOwnerReq(podLive, "tick-1")
				var readCached *integrations.LearnedMarkRule5Lookup
				if !genericOpenOwnRule5Refuses(readDB, readCand, liveOwnerRead, nil, readAll, &readCached) {
					t.Fatalf("genericOpenOwnRule5Refuses MUST refuse read request")
				}

				// Negative: foreign business customer on a bare-receipt write -> MUST refuse.
				custDB, custAll, custCand := buildOpenDB(ps.writeCustReq, func(string) []byte { return ps.bareResp() }, "cust-alpha", "cust-beta")
				liveCustWrite := ps.writeCustReq("cust-stranger", "tick-1")
				var custCached *integrations.LearnedMarkRule5Lookup
				if !genericOpenOwnRule5Refuses(custDB, custCand, liveCustWrite, nil, custAll, &custCached) {
					t.Fatalf("genericOpenOwnRule5Refuses MUST refuse foreign business customer on bare-receipt write")
				}
			})

			// Site 5: genericPauseBareReceiptRule5Refuses in a pause where a job
			// spans pauses across a test, including cached-lookup isolation.
			t.Run("site5_pause_bare_receipt_rule5_and_cache_isolation", func(t *testing.T) {
				for _, tc := range pauseContrasts {
					t.Run(tc.name, func(t *testing.T) {
						reqFn := reqFnFor(tc.isRead)
						respFn := respFnFor(tc.dataAnswer)
						mocks := buildSpanningPauseMocks(
							ps, pauseTime, reqFn, respFn, 0,
							nil, nil, tc.repeatSameRest,
						)
						db := newPauseSpanDB(nextGen(), sched, liveNow, mocks)
						liveRaw := reqFn("ORD-20261230-9701", "started", 0)
						var cached *integrations.LearnedMarkRule5Lookup
						refused := genericPauseBareReceiptRule5Refuses(db, mocks[0], liveRaw, mocks, &cached)
						gotAllow := !refused
						if gotAllow != tc.wantAllow {
							t.Fatalf("genericPauseBareReceiptRule5Refuses allow=%v, want %v", gotAllow, tc.wantAllow)
						}
						// Verify cached lookup resets BareReceiptWrite when next
						// candidate carries a data-bearing answer.
						if tc.wantAllow && cached != nil {
							dataCand := makeBareReceiptWiringMock(
								"data-cand",
								reqFn("ORD-20261230-1701", "started", 0),
								ps.dataResp("row-1"),
								pauseTime(1, 200*time.Millisecond),
								ps.isBinary,
								false,
								nil,
								nil,
							)
							if !genericPauseBareReceiptRule5Refuses(db, dataCand, liveRaw, mocks, &cached) {
								t.Fatalf("genericPauseBareReceiptRule5Refuses MUST refuse data-returning candidate reusing cached lookup")
							}
						}
					})
				}
			})

			// Site 6: genericFinalMayServe (may_serve_generic.go).
			t.Run("site6_final_may_serve", func(t *testing.T) {
				for _, tc := range pauseContrasts {
					t.Run(tc.name, func(t *testing.T) {
						reqFn := reqFnFor(tc.isRead)
						respFn := respFnFor(tc.dataAnswer)
						mocks := buildSpanningPauseMocks(
							ps, pauseTime, reqFn, respFn, 0,
							nil, nil, tc.repeatSameRest,
						)
						db := newPauseSpanDB(nextGen(), sched, liveNow, mocks)
						liveRaw := reqFn("ORD-20261230-9701", "started", 0)
						got := genericFinalMayServe(db, mocks[0], [][]byte{liveRaw}, mocks)
						if got != tc.wantAllow {
							t.Fatalf("genericFinalMayServe = %v, want %v", got, tc.wantAllow)
						}
					})
				}
			})
		})
	}
}

func TestGeneric_BareReceiptRule5Wiring_EndToEndFuzzyMatch(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(15 * time.Minute)
	sched, pauseTime := buildWiringPauseSchedule(base, 6)

	var genSeq uint64 = 95000
	nextGen := func() uint64 {
		genSeq++
		return genSeq
	}

	type modeCase struct {
		name           string
		poolSizeJobs   int
		isRead         bool
		dataAnswer     bool
		repeatSameRest bool
		wantMatch      bool
	}
	modes := []modeCase{
		{name: "bare_receipt_write_served", poolSizeJobs: 2, wantMatch: true},
		{name: "bare_receipt_write_shape_bucket_16plus_served", poolSizeJobs: 8, wantMatch: true},
		{name: "data_returning_write_refused", poolSizeJobs: 2, dataAnswer: true, wantMatch: false},
		{name: "read_request_refused", poolSizeJobs: 2, isRead: true, wantMatch: false},
		{name: "bare_receipt_repeated_same_rest_refused", poolSizeJobs: 2, repeatSameRest: true, wantMatch: false},
		{name: "bare_receipt_repeated_same_rest_shape_bucket_refused", poolSizeJobs: 8, repeatSameRest: true, wantMatch: false},
	}

	schedLarge, pauseTimeLarge := buildWiringPauseSchedule(base, 18)

	for _, ps := range bareReceiptProtoSpecs() {
		ps := ps
		t.Run(ps.name, func(t *testing.T) {
			for _, mc := range modes {
				t.Run(mc.name, func(t *testing.T) {
					reqWithTS := func(orderNo, stage string, ts time.Time) []byte {
						if ps.name == "generic_json" {
							op := "insert"
							if mc.isRead {
								op = "get"
							}
							return []byte(fmt.Sprintf(
								`{"op":%q,"table":"jobs","at":%q,"order_num":%q,"event":%q}`,
								op, ts.UTC().Format(time.RFC3339), orderNo, stage,
							))
						}
						if mc.isRead {
							return ps.readOrderReq(orderNo, stage, 0)
						}
						return ps.writeOrderReq(orderNo, stage, 0)
					}
					respFn := func(string) []byte { return ps.bareResp() }
					if mc.dataAnswer {
						respFn = ps.dataResp
					}
					var mocks []*models.Mock
					useSched := sched
					usePauseTime := pauseTime
					if mc.poolSizeJobs > 2 {
						useSched = schedLarge
						usePauseTime = pauseTimeLarge
					}
					stage2 := "finished"
					if mc.repeatSameRest {
						stage2 = "started"
					}
					for j := 0; j < mc.poolSizeJobs; j++ {
						ord := fmt.Sprintf("ORD-20261230-%04d", 1701+j)
						t1 := usePauseTime(j*2+1, 100*time.Millisecond)
						t2 := usePauseTime(j*2+2, 100*time.Millisecond)
						n1 := fmt.Sprintf("e2e-j%d-a", j+1)
						n2 := fmt.Sprintf("e2e-j%d-b", j+1)
						mocks = append(mocks,
							makeBareReceiptWiringMock(
								n1, reqWithTS(ord, "started", t1), respFn(n1),
								t1, ps.isBinary, false, nil, nil,
							),
							makeBareReceiptWiringMock(
								n2, reqWithTS(ord, stage2, t2), respFn(n2),
								t2, ps.isBinary, false, nil, nil,
							),
						)
					}
					db := newPauseSpanDB(nextGen(), useSched, liveNow, mocks)
					liveStart := reqWithTS("ORD-20261230-9801", "started", liveNow)
					matched, _, err := FuzzyMatchForTest(ctx, logger, [][]byte{liveStart}, db)
					if err != nil {
						t.Fatalf("FuzzyMatch(started) unexpected error: %v", err)
					}
					if matched != mc.wantMatch {
						t.Fatalf("FuzzyMatch(started) = %v, want %v", matched, mc.wantMatch)
					}
					if mc.wantMatch {
						db.mu.Lock()
						db.curPause = 2
						db.mu.Unlock()
						liveFinish := reqWithTS("ORD-20261230-9801", "finished", liveNow.Add(time.Second))
						matched2, _, err2 := FuzzyMatchForTest(ctx, logger, [][]byte{liveFinish}, db)
						if err2 != nil {
							t.Fatalf("FuzzyMatch(finished) unexpected error: %v", err2)
						}
						if !matched2 {
							t.Fatalf("FuzzyMatch(finished) = false, want true")
						}
					}
				})
			}
		})
	}
}

// TestGeneric_AllRule5AndMayServeSitesWireBareReceiptWrite statically verifies
// every non-test file in pkg/agent/proxy/integrations/generic/ so no new or
// existing LearnedMarkRule5Lookup, MayServeConfig, or
// FilterByLearnedMarkPrecedenceWithRule5 site can omit BareReceiptWrite wiring.
func TestGeneric_AllRule5AndMayServeSitesWireBareReceiptWrite(t *testing.T) {
	// Any site that intentionally skips BareReceiptWrite must be listed here
	// with a concrete justification (for example, an auto-learn-only guard).
	exemptSites := map[string]string{}

	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatalf("runtime.Caller(0) failed")
	}
	pkgDir := filepath.Dir(thisFile)
	entries, err := os.ReadDir(pkgDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", pkgDir, err)
	}
	fset := token.NewFileSet()
	var (
		rule5LookupSites int
		mayServeCfgSites int
		precedenceSites  int
	)

	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(pkgDir, name), nil, 0)
		if err != nil {
			t.Fatalf("ParseFile(%s): %v", name, err)
		}

		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			fnName := fn.Name.Name

			// Count SetBareReceiptWrite calls per receiver variable in fn so
			// multi-site functions (e.g. genericLearnedMarkAllowsCandidate)
			// must wire every NewLearnedMarkRule5Lookup site, not just one.
			bareWiredCount := make(map[string]int)
			lookupAssignCount := make(map[string]int)
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "SetBareReceiptWrite" {
					return true
				}
				if id, ok := sel.X.(*ast.Ident); ok {
					bareWiredCount[id.Name]++
				}
				return true
			})

			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.AssignStmt:
					for i, rhs := range node.Rhs {
						call, ok := rhs.(*ast.CallExpr)
						if !ok || !isPkgSelector(call.Fun, "integrations", "NewLearnedMarkRule5Lookup") {
							continue
						}
						rule5LookupSites++
						pos := fset.Position(call.Pos())
						key := fmt.Sprintf("%s:%s", name, fnName)
						if reason, exempt := exemptSites[key]; exempt && reason != "" {
							continue
						}
						if i >= len(node.Lhs) {
							t.Errorf("%s:%d (%s): NewLearnedMarkRule5Lookup missing LHS variable", name, pos.Line, fnName)
							continue
						}
						lhsID, ok := node.Lhs[i].(*ast.Ident)
						if !ok {
							t.Errorf("%s:%d (%s): NewLearnedMarkRule5Lookup assigned to non-ident %v", name, pos.Line, fnName, node.Lhs[i])
							continue
						}
						lookupAssignCount[lhsID.Name]++
						if bareWiredCount[lhsID.Name] < lookupAssignCount[lhsID.Name] {
							t.Errorf("%s:%d (%s): NewLearnedMarkRule5Lookup #%d on %s missing matching SetBareReceiptWrite call (have %d)",
								name, pos.Line, fnName, lookupAssignCount[lhsID.Name], lhsID.Name, bareWiredCount[lhsID.Name])
						}
					}
				case *ast.CompositeLit:
					if !isPkgSelector(node.Type, "integrations", "MayServeConfig") {
						return true
					}
					mayServeCfgSites++
					pos := fset.Position(node.Pos())
					key := fmt.Sprintf("%s:%s", name, fnName)
					if reason, exempt := exemptSites[key]; exempt && reason != "" {
						return true
					}
					hasBareField := false
					for _, elt := range node.Elts {
						kv, ok := elt.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "BareReceiptWrite" {
							hasBareField = true
							break
						}
					}
					if !hasBareField {
						t.Errorf("%s:%d (%s): integrations.MayServeConfig missing BareReceiptWrite field", name, pos.Line, fnName)
					}
				case *ast.CallExpr:
					if isPkgSelector(node.Fun, "integrations", "FilterByLearnedMarkPrecedenceWithRule5") {
						pos := fset.Position(node.Pos())
						key := fmt.Sprintf("%s:%s", name, fnName)
						if reason, exempt := exemptSites[key]; exempt && reason != "" {
							return true
						}
						t.Errorf("%s:%d (%s): use FilterByLearnedMarkPrecedenceWithRule5BareReceipt instead of FilterByLearnedMarkPrecedenceWithRule5", name, pos.Line, fnName)
					}
					if isPkgSelector(node.Fun, "integrations", "FilterByLearnedMarkPrecedenceWithRule5BareReceipt") {
						precedenceSites++
					}
				}
				return true
			})
		}
	}

	if rule5LookupSites < 4 {
		t.Fatalf("expected >=4 NewLearnedMarkRule5Lookup sites in generic/, found %d", rule5LookupSites)
	}
	if mayServeCfgSites < 1 {
		t.Fatalf("expected >=1 MayServeConfig site in generic/, found %d", mayServeCfgSites)
	}
	if precedenceSites < 1 {
		t.Fatalf("expected >=1 FilterByLearnedMarkPrecedenceWithRule5BareReceipt site in generic/, found %d", precedenceSites)
	}
}

func TestGeneric_BatchChecker_BareReceiptWriteWiredAndCacheKeySeparated(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(15 * time.Minute)
	sched, pauseTime := buildWiringPauseSchedule(base, 6)

	ps := bareReceiptProtoSpecs()[0] // Generic JSON write/read
	attachStrictPIIMask := func(ms []*models.Mock) {
		for _, m := range ms {
			if m.Spec.Metadata == nil {
				m.Spec.Metadata = make(map[string]string, 3)
			}
			m.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:abc"
			m.Spec.Metadata[models.PIIFieldsMetadataKey] = "email: generic"
			m.Noise = []string{"^u1@example\\.com$"}
		}
	}

	bareMocks := buildSpanningPauseMocks(
		ps, pauseTime, ps.writeOrderReq, func(string) []byte { return ps.bareResp() }, 0,
		nil, nil, false,
	)
	attachStrictPIIMask(bareMocks)

	dataCand := makeBareReceiptWiringMock(
		"data-cand",
		ps.writeOrderReq("ORD-20261230-1701", "started", 0),
		ps.dataResp("data-cand"),
		pauseTime(1, 100*time.Millisecond),
		ps.isBinary,
		false,
		nil,
		nil,
	)
	attachStrictPIIMask([]*models.Mock{dataCand})

	db := newPauseSpanDB(92001, sched, liveNow, bareMocks)
	liveRaw := ps.writeOrderReq("ORD-20261230-9801", "started", 0)
	baseOpts := integrations.DynamicValOptions(db, bareMocks[0].Spec.ReqTimestampMock)

	// One batch checker evaluates BOTH a data-carrying candidate (BareReceiptWrite=false)
	// and a bare-receipt candidate (BareReceiptWrite=true) sharing the same strict-PII
	// maskKey: data-carrying must be refused, bare-receipt must be admitted, and
	// rule5ByKey must hold two distinct entries keyed by bareReceipt.
	var batch genericLearnedMarkBatchChecker
	if got := batch.allows(ctx, db, [][]byte{liveRaw}, liveRaw, dataCand, bareMocks, baseOpts); got {
		t.Fatalf("batch checker admitted data-carrying write on first candidate, want false")
	}
	if got := batch.allows(ctx, db, [][]byte{liveRaw}, liveRaw, bareMocks[0], bareMocks, baseOpts); !got {
		t.Fatalf("batch checker refused bare-receipt write after caching data-carrying rule5, want true")
	}
	if len(batch.rule5ByKey) != 2 {
		t.Fatalf("batch.rule5ByKey len = %d, want 2 (separate cache keys for br=0 and br=1)", len(batch.rule5ByKey))
	}

	// Reverse order: bare-receipt cached first must NOT poison data-carrying candidate.
	var batchRev genericLearnedMarkBatchChecker
	if got := batchRev.allows(ctx, db, [][]byte{liveRaw}, liveRaw, bareMocks[0], bareMocks, baseOpts); !got {
		t.Fatalf("reverse batch checker refused bare-receipt write, want true")
	}
	if got := batchRev.allows(ctx, db, [][]byte{liveRaw}, liveRaw, dataCand, bareMocks, baseOpts); got {
		t.Fatalf("reverse batch checker admitted data-carrying write after caching br=1 rule5, want false")
	}
	if len(batchRev.rule5ByKey) != 2 {
		t.Fatalf("reverse batchRev.rule5ByKey len = %d, want 2 (separate cache keys for br=1 and br=0)", len(batchRev.rule5ByKey))
	}
}

func isPkgSelector(expr ast.Expr, pkgName, selName string) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != selName {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == pkgName
}
