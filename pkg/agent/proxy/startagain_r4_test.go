package proxy

import (
	"fmt"
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestAppStartDiskMissMemoDoesNotRescanWithHiddenLaterRecordings verifies that
// repeated unmatched app-start probes through FindExactAppStartDiskMock (when
// using the unkeyed RangeRecordedSet fallback with hidden later-pause
// recordings on disk) scan the disk set ONCE and memoize the miss instead of
// rescanning N recordings on every retry.
func TestAppStartDiskMissMemoDoesNotRescanWithHiddenLaterRecordings(t *testing.T) {
	const testKind = models.Kind("startagain-unkeyed-memo-test")
	const nMocks = 80

	diskMocks := make([]*models.Mock, 0, nMocks)
	for i := 0; i < nMocks; i++ {
		off := 100*time.Millisecond + time.Duration(i)*time.Millisecond
		if i >= nMocks/2 {
			off = 1700*time.Millisecond + time.Duration(i)*time.Millisecond
		}
		diskMocks = append(diskMocks, startAgainMock(
			fmt.Sprintf("memo-m-%03d", i),
			testKind,
			off,
			models.LifetimePerTest,
			nil,
		))
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
	})

	var loads atomic.Int64
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		if kind != testKind {
			return nil
		}
		for _, mk := range diskMocks {
			cur := mk
			if !visit(cur.Name, func() (*models.Mock, error) {
				loads.Add(1)
				return cur, nil
			}) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, nil)

	const probes = 25
	for i := 0; i < probes; i++ {
		call := mm.MarkCallRound()
		held, rel := mm.HoldToRound(call)
		hit, err := integrations.FindExactAppStartDiskMock(held, integrations.AppStartDiskLookup{
			Kind:       testKind,
			RequestKey: "version\r\n",
			Equal:      func(*models.Mock) bool { return false },
			IsRead:     true,
		})
		rel()
		if err != nil {
			t.Fatalf("probe %d: FindExactAppStartDiskMock err: %v", i, err)
		}
		if hit != nil {
			t.Fatalf("probe %d: unexpected hit %q", i, hit.Name)
		}
	}

	if got := loads.Load(); got > int64(nMocks) {
		t.Fatalf("unmatched app-start probe rescanned disk on retries: got %d loads across %d probes (want <= %d, i.e. 1 scan)", got, probes, nMocks)
	}
}

// TestAppStartHTTP1RealParserNeverServesTest1OrPause1ViaSecondLook proves
// through the real HTTP/1 parser (MockOutgoing) that an app-start GET recorded
// only in Test 1 or Pause 1 -- both exact and with a moved since= date -- MUST
// NOT be answered via the outside second look (RangeAllRecordedSet fallback)
// while at app start, and MUST subsequently be answered cleanly inside Test 1.
func TestAppStartHTTP1RealParserNeverServesTest1OrPause1ViaSecondLook(t *testing.T) {
	t1Job := startAgainHTTPMock("t1-job-17", http.MethodGet, "/jobs/next?since=2026-01-01", "", `{"job":17}`, 1200*time.Millisecond, nil)
	p1Poll := startAgainHTTPMock("p1-poll-99", http.MethodGet, "/jobs/pause1", "", `{"job":99}`, 1800*time.Millisecond, nil)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
	})
	allDisk := []*models.Mock{t1Job, p1Poll}
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		if kind != models.HTTP {
			return nil
		}
		for _, mk := range allDisk {
			cur := mk
			if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range allDisk {
			cur := mk
			if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(allDisk, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, []string{p1Poll.Name})

	h := httpint.New(zap.NewNop())

	// 1. At app start: exact Test-1 poll MUST NOT serve job 17.
	code1, body1 := sendStartAgainHTTP(t, h, mm, http.MethodGet, "/jobs/next?since=2026-01-01", "")
	if code1 == http.StatusOK {
		t.Fatalf("app-start exact GET /jobs/next leaked Test 1 recording: status=%d body=%q", code1, body1)
	}

	// 2. At app start: moved-date Test-1 poll MUST NOT serve job 17.
	code2, body2 := sendStartAgainHTTP(t, h, mm, http.MethodGet, "/jobs/next?since=2026-12-27", "")
	if code2 == http.StatusOK {
		t.Fatalf("app-start moved-date GET /jobs/next leaked Test 1 recording: status=%d body=%q", code2, body2)
	}

	// 3. At app start: Pause-1 poll MUST NOT serve job 99.
	code3, body3 := sendStartAgainHTTP(t, h, mm, http.MethodGet, "/jobs/pause1", "")
	if code3 == http.StatusOK {
		t.Fatalf("app-start GET /jobs/pause1 leaked Pause 1 recording: status=%d body=%q", code3, body3)
	}

	// 4. Inside Test 1: Test 1 MUST receive its own job 17 cleanly.
	mm.ServeExactTest("test-1", []*models.Mock{t1Job})
	codeT1, bodyT1 := sendStartAgainHTTP(t, h, mm, http.MethodGet, "/jobs/next?since=2026-01-01", "")
	if codeT1 != http.StatusOK || bodyT1 != `{"job":17}` {
		t.Fatalf("Test 1 GET /jobs/next got status=%d body=%q, want 200 {\"job\":17}", codeT1, bodyT1)
	}
}

// TestAppStartDBUserProofFallsBackToAllRecordedWhenRangePartial proves that
// DBUserViewProofFor built at app start on a disk-kept set with hidden later
// recordings falls back to RangeAllRecordedSetRequestsOnly instead of marking
// the proof incomplete for the entire set.
func TestAppStartDBUserProofFallsBackToAllRecordedWhenRangePartial(t *testing.T) {
	p0 := startAgainMySQLQueryMock("proof-p0", "SELECT 1", 100*time.Millisecond)
	t2 := startAgainMySQLQueryMock("proof-t2", "SELECT 2", 2200*time.Millisecond)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
		{TestCase: "test-2", Start: exactT0.Add(2 * time.Second), End: exactT0.Add(2500 * time.Millisecond)},
	})
	all := []*models.Mock{p0, t2}
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		if kind != models.MySQL {
			return nil
		}
		for _, mk := range all {
			cur := mk
			if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range all {
			cur := mk
			if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(all, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, []string{p0.Name})

	proof := integrations.DBUserViewProofFor(mm, models.MySQL)
	if proof == nil {
		t.Fatal("DBUserViewProofFor returned nil")
	}
	if proof.Incomplete() {
		t.Fatal("DBUserViewProofFor at app start returned Incomplete=true; must fall back to RangeAllRecordedSetRequestsOnly when RangeRecordedSet hides later recordings")
	}
}

// TestAppStartMySQLPinnedIndexSkipsDataDecodesAndKeepsTest2Metadata proves
// that RangeRecordedSetPinned at app start visits pinned MySQL metadata across
// the entire set (including Test 2 StmtPrepare) with whole=true and decodes
// zero off-heap COM_QUERY data mocks.
func TestAppStartMySQLPinnedIndexSkipsDataDecodesAndKeepsTest2Metadata(t *testing.T) {
	p0Handshake := startAgainMock("mysql-p0-hs", models.MySQL, 100*time.Millisecond, models.LifetimeConnection, map[string]string{
		"type": "config",
	})
	p0Handshake.Spec.MySQLRequests = []mysql.Request{{
		Header:  &mysql.PacketInfo{Type: "HandshakeResponse41"},
		Message: &mysql.HandshakeResponse41Packet{Username: "app", Database: "shop"},
	}}
	t2Prep := startAgainMock("mysql-t2-prep", models.MySQL, 2200*time.Millisecond, models.LifetimePerTest, map[string]string{
		models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
	})
	t2Prep.Spec.MySQLRequests = []mysql.Request{{
		Header:  &mysql.PacketInfo{Type: "COM_STMT_PREPARE"},
		Message: &mysql.StmtPreparePacket{Query: "SELECT * FROM items WHERE id = ?"},
	}}

	var queryDecodes atomic.Int64
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
		{TestCase: "test-2", Start: exactT0.Add(2 * time.Second), End: exactT0.Add(2500 * time.Millisecond)},
	})
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		if kind != models.MySQL {
			return nil
		}
		for i := 0; i < 100; i++ {
			q := startAgainMySQLQueryMock(fmt.Sprintf("mysql-q-%03d", i), "SELECT 1", 2300*time.Millisecond)
			if !visit(q.Name, func() (*models.Mock, error) {
				queryDecodes.Add(1)
				return q, nil
			}) {
				break
			}
		}
		return nil
	})
	mm.SetRecordedOfKindPinned(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
		if kind != models.MySQL {
			return true, nil
		}
		for _, mk := range []*models.Mock{p0Handshake, t2Prep} {
			cur := mk
			if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
				break
			}
		}
		return true, nil
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, nil)

	var seen []string
	whole, err := integrations.RangeRecordedSetPinned(mm, models.MySQL, func(name string, load func() (*models.Mock, error)) bool {
		mk, lerr := load()
		if lerr != nil {
			t.Fatalf("load %s: %v", name, lerr)
		}
		if mk != nil {
			seen = append(seen, mk.Name)
		}
		return true
	})
	if err != nil || !whole {
		t.Fatalf("RangeRecordedSetPinned(MySQL) at app start: whole=%v err=%v; want whole=true err=nil", whole, err)
	}
	wantSeen := []string{"mysql-p0-hs", "mysql-t2-prep"}
	if !reflect.DeepEqual(seen, wantSeen) {
		t.Fatalf("RangeRecordedSetPinned(MySQL) visited %v; want %v", seen, wantSeen)
	}
	if dec := queryDecodes.Load(); dec != 0 {
		t.Fatalf("RangeRecordedSetPinned decoded %d COM_QUERY mocks; want 0", dec)
	}
}

// TestAppStartAllProtocolsMemoryVsDiskParity runs EVERY protocol of the
// app-start table ONCE with all recordings in memory and ONCE with all
// recordings on disk (real DiskMocks + ExactPoolWindow + SetRecordedOfKind +
// SetRecordedAll, zero mocks staged in memory), asserting 100% identical
// answers for reads, writes, S12 SingleConsume, later-pause hiding, and
// post-Test-1 Pause-1 unlock.
func TestAppStartAllProtocolsMemoryVsDiskParity(t *testing.T) {
	const kindZooKeeper models.Kind = "ZooKeeper"

	type protoSpec struct {
		name             string
		kind             models.Kind
		refuseExtraWrite bool
		makeMock         func(name string, off time.Duration, isWrite bool) *models.Mock
	}

	makeSimple := func(kind models.Kind, readOp, writeOp string) func(string, time.Duration, bool) *models.Mock {
		return func(name string, off time.Duration, isWrite bool) *models.Mock {
			meta := map[string]string{
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				"operation":                readOp,
			}
			if isWrite {
				meta["operation"] = writeOp
			}
			mk := startAgainMock(name, kind, off, models.LifetimePerTest, meta)
			if kind == models.HTTP {
				method := http.MethodGet
				if isWrite {
					method = http.MethodPost
				}
				mk.Spec.HTTPReq = &models.HTTPReq{
					Method: models.Method(method),
					URL:    "http://svc.local/item",
					Header: map[string]string{"Host": "svc.local"},
				}
				mk.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: "ok"}
			}
			if kind == models.HTTP2 {
				method := http.MethodGet
				if isWrite {
					method = http.MethodPost
				}
				mk.Spec.HTTP2Req = &models.HTTP2Req{
					Method: models.Method(method),
					URL:    "https://svc.local/item",
					Headers: map[string]string{
						":authority": "svc.local",
					},
				}
			}
			if kind == models.MySQL {
				q := "SELECT 1"
				if isWrite {
					q = "INSERT INTO items VALUES (1)"
				}
				mk.Spec.MySQLRequests = []mysql.Request{{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Command: 0x03, Query: q},
				}}
			}
			return mk
		}
	}

	makeSQS := func(target string) func(string, time.Duration, bool) *models.Mock {
		return func(name string, off time.Duration, isWrite bool) *models.Mock {
			method := http.MethodGet
			hdr := map[string]string{"Host": "sqs.us-east-1.amazonaws.com"}
			if isWrite {
				method = http.MethodPost
				hdr["X-Amz-Target"] = target
			}
			mk := startAgainMock(name, models.HTTP, off, models.LifetimePerTest, map[string]string{
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				"operation":                target,
			})
			mk.Spec.HTTPReq = &models.HTTPReq{
				Method: models.Method(method),
				URL:    "https://sqs.us-east-1.amazonaws.com/",
				Header: hdr,
				Body:   `{"QueueUrl":"https://sqs.us-east-1.amazonaws.com/1/q"}`,
			}
			mk.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: `{"MessageId":"m-1"}`}
			return mk
		}
	}

	protos := []protoSpec{
		{name: "http1", kind: models.HTTP, refuseExtraWrite: false, makeMock: makeSimple(models.HTTP, "GET", "POST")},
		{name: "http2", kind: models.HTTP2, refuseExtraWrite: false, makeMock: makeSimple(models.HTTP2, "GET", "POST")},
		{name: "grpc", kind: models.GRPC_EXPORT, refuseExtraWrite: true, makeMock: makeSimple(models.GRPC_EXPORT, "GetItem", "CreateItem")},
		{name: "mysql", kind: models.MySQL, refuseExtraWrite: true, makeMock: makeSimple(models.MySQL, "SELECT", "INSERT")},
		{name: "postgres", kind: models.PostgresV3, refuseExtraWrite: true, makeMock: makeSimple(models.PostgresV3, "SELECT", "INSERT")},
		{name: "mongodb", kind: models.Mongo, refuseExtraWrite: true, makeMock: makeSimple(models.Mongo, "find", "insert")},
		{name: "redis", kind: models.REDIS, refuseExtraWrite: false, makeMock: makeSimple(models.REDIS, "GET", "SET")},
		{name: "memcached", kind: models.GENERIC, refuseExtraWrite: false, makeMock: makeSimple(models.GENERIC, "mc_get", "mc_set")},
		{name: "couchbase", kind: models.GENERIC, refuseExtraWrite: false, makeMock: makeSimple(models.GENERIC, "cb_get", "cb_upsert")},
		{name: "aerospike", kind: models.GENERIC, refuseExtraWrite: false, makeMock: makeSimple(models.GENERIC, "as_get", "as_put")},
		{name: "zookeeper", kind: kindZooKeeper, refuseExtraWrite: true, makeMock: makeSimple(kindZooKeeper, "getData", "create")},
		{name: "sqs_send", kind: models.HTTP, refuseExtraWrite: false, makeMock: makeSQS("AmazonSQS.SendMessage")},
		{name: "sqs_delete", kind: models.HTTP, refuseExtraWrite: false, makeMock: makeSQS("AmazonSQS.DeleteMessage")},
		{name: "sqs_purge", kind: models.HTTP, refuseExtraWrite: true, makeMock: makeSQS("AmazonSQS.PurgeQueue")},
		{name: "generic", kind: models.GENERIC, refuseExtraWrite: false, makeMock: makeSimple(models.GENERIC, "gen_read", "gen_write")},
		{name: "kafka", kind: models.KAFKA, refuseExtraWrite: false, makeMock: makeSimple(models.KAFKA, "Fetch", "Produce")},
	}

	// Register deterministic write/read/carry-over classifiers for every
	// protocol in the start table so reads classify as OutsideCallRead,
	// writes classify as OutsideCallWrite, and single-consume carry-over
	// mocks classify identically in both memory and disk modes.
	registeredKinds := map[models.Kind]bool{}
	for _, p := range protos {
		if registeredKinds[p.kind] {
			continue
		}
		registeredKinds[p.kind] = true
		kind := p.kind
		t.Cleanup(models.RegisterWriteKind(kind, func(mk *models.Mock) (string, bool) {
			if mk != nil && mk.Spec.Metadata != nil && mk.Spec.Metadata["parity_class"] == "write" {
				return "parity_write", true
			}
			return "", false
		}))
		t.Cleanup(models.RegisterReadKind(kind, func(mk *models.Mock) bool {
			return mk != nil && mk.Spec.Metadata != nil && mk.Spec.Metadata["parity_class"] == "read"
		}))
		t.Cleanup(models.RegisterCarryOver(kind, func(mk *models.Mock) bool {
			return mk != nil && mk.Spec.Metadata != nil && mk.Spec.Metadata["parity_carry"] == "true"
		}))
	}

	type parityTrace struct {
		visibleAtStart  []string
		hiddenAtStart   []bool
		readConsumes    []bool
		writeConsumes   []bool
		s12Consumes     []bool
		laterRefused    []bool
		pause1AfterTest bool
	}

	runMode := func(t *testing.T, p protoSpec, onDisk bool) parityTrace {
		t.Helper()
		const sharedKey = "parity-key"
		if !ExactPoolWindowKeyKind(p.kind) {
			t.Cleanup(models.RegisterRequestKeys(p.kind, func(m *models.Mock) []string {
				if m == nil || m.Kind != p.kind {
					return nil
				}
				return []string{sharedKey}
			}))
			t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(p.kind))
		}

		cutoff := exactT0.Add(time.Second)
		r1 := p.makeMock(p.name+"-p0-r1", 100*time.Millisecond, false)
		r1.Spec.Metadata["parity_class"] = "read"
		r2 := p.makeMock(p.name+"-p0-r2", 120*time.Millisecond, false)
		r2.Spec.Metadata["parity_class"] = "read"
		w1 := p.makeMock(p.name+"-p0-w1", 140*time.Millisecond, true)
		w1.Spec.Metadata["parity_class"] = "write"
		w2 := p.makeMock(p.name+"-p0-w2", 160*time.Millisecond, true)
		w2.Spec.Metadata["parity_class"] = "write"
		s1 := p.makeMock(p.name+"-p0-s12", 180*time.Millisecond, false)
		s1.Spec.Metadata["parity_class"] = "read"
		s1.Spec.Metadata["parity_carry"] = "true"
		t1 := p.makeMock(p.name+"-t1-own", 1200*time.Millisecond, false)
		t1.Spec.Metadata["parity_class"] = "read"
		p1 := p.makeMock(p.name+"-p1-later", 1700*time.Millisecond, false)
		p1.Spec.Metadata["parity_class"] = "read"

		all := []*models.Mock{r1, r2, w1, w2, s1, t1, p1}
		poolNames := []string{r1.Name, r2.Name, w1.Name, w2.Name, s1.Name, p1.Name}

		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetExactMatching(true)
		mm.SeedStartupCutoff(cutoff)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: cutoff, End: exactT0.Add(1500 * time.Millisecond)},
			{TestCase: "test-2", Start: exactT0.Add(2 * time.Second), End: exactT0.Add(2500 * time.Millisecond)},
		})

		if onDisk {
			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(8 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, mk := range all {
				if err := disk.Add(mk); err != nil {
					t.Fatalf("disk.Add(%s): %v", mk.Name, err)
				}
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()
			pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, true, cutoff, zap.NewNop())
			if err != nil {
				t.Fatalf("NewExactPoolWindow: %v", err)
			}
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetRecordedAll(disk.RangeAll)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, exactT0.Add(time.Hour))
		} else {
			mm.SetMocksWithWindow(all, nil, models.BaseTime, exactT0.Add(time.Hour))
		}
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		// Collect visible pool names at app start (for ExactPoolWindow kinds,
		// materialize cohort through the real pool-window admission door first).
		if onDisk {
			var keys []string
			if ExactPoolWindowKeyKind(p.kind) {
				rKeys, _, _ := integrations.ExtractWindowKeys(r1)
				wKeys, _, _ := integrations.ExtractWindowKeys(w1)
				keys = append(append(keys, rKeys...), wKeys...)
			} else {
				keys = []string{sharedKey}
			}
			if pw := mm.activeExactPoolWindow(); pw != nil && len(keys) > 0 {
				if err := pw.EnsureCohort(mm, p.kind, keys...); err != nil {
					t.Fatalf("EnsureCohort(%s): %v", p.name, err)
				}
			}
		}

		pool, _, ok := integrations.OutsideTestPool(mm, p.kind)
		if !ok {
			t.Fatalf("%s (onDisk=%v): OutsideTestPool ok=false", p.name, onDisk)
		}
		var vis []string
		for _, mk := range pool {
			vis = append(vis, mk.Name)
		}

		readAndConsume := func(mk *models.Mock) bool {
			call := mm.MarkCallRound()
			held, rel := mm.HoldToRound(call)
			defer rel()
			_, _, _ = integrations.OutsideTestPool(held, p.kind)
			return held.DeleteFilteredMock(*mk)
		}

		tr := parityTrace{
			visibleAtStart: vis,
			hiddenAtStart: []bool{
				integrations.IsAppStartHidden(mm, r1),
				integrations.IsAppStartHidden(mm, t1),
				integrations.IsAppStartHidden(mm, p1),
			},
			// Read: r1 -> r2 -> r2 -> r2 (repeats last Pause 0 read).
			readConsumes: []bool{
				readAndConsume(r1),
				readAndConsume(r2),
				readAndConsume(r2),
				readAndConsume(r2),
			},
			// Write: w1 -> w2 -> repeat or refuse depending on protocol rule.
			writeConsumes: []bool{
				readAndConsume(w1),
				readAndConsume(w2),
				readAndConsume(w2),
				readAndConsume(w2),
			},
			// S12 SingleConsume armed: serves once, refuses second.
			s12Consumes: []bool{
				readAndConsume(s1),
				readAndConsume(s1),
			},
			// Test 1 & Pause 1 direct consume attempts at app start: refused.
			laterRefused: []bool{
				readAndConsume(t1),
				readAndConsume(p1),
			},
		}

		// After Test 1 runs and closes (Pause 1), p1 becomes servable cleanly.
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ReleaseExactTest("test-1", time.Now())
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		tr.pause1AfterTest = readAndConsume(p1)
		return tr
	}

	for _, p := range protos {
		p := p
		t.Run(p.name, func(t *testing.T) {
			mem := runMode(t, p, false)
			disk := runMode(t, p, true)

			if !reflect.DeepEqual(mem, disk) {
				t.Fatalf("%s memory vs disk parity mismatch:\n  memory = %+v\n  disk   = %+v", p.name, mem, disk)
			}

			// Also assert the expected policy semantics directly so both sides
			// cannot agree on a wrong answer.
			wantHidden := []bool{false, true, true}
			if !reflect.DeepEqual(mem.hiddenAtStart, wantHidden) {
				t.Fatalf("%s hiddenAtStart = %v; want %v", p.name, mem.hiddenAtStart, wantHidden)
			}
			wantReads := []bool{true, true, true, true}
			if !reflect.DeepEqual(mem.readConsumes, wantReads) {
				t.Fatalf("%s readConsumes = %v; want %v", p.name, mem.readConsumes, wantReads)
			}
			wantWrites := []bool{true, true, !p.refuseExtraWrite, !p.refuseExtraWrite}
			if !reflect.DeepEqual(mem.writeConsumes, wantWrites) {
				t.Fatalf("%s writeConsumes = %v; want %v", p.name, mem.writeConsumes, wantWrites)
			}
			wantS12 := []bool{true, false}
			if !reflect.DeepEqual(mem.s12Consumes, wantS12) {
				t.Fatalf("%s s12Consumes = %v; want %v", p.name, mem.s12Consumes, wantS12)
			}
			wantLater := []bool{false, false}
			if !reflect.DeepEqual(mem.laterRefused, wantLater) {
				t.Fatalf("%s laterRefused = %v; want %v", p.name, mem.laterRefused, wantLater)
			}
			if !mem.pause1AfterTest {
				t.Fatalf("%s pause1AfterTest = false; want true after Test 1 ends", p.name)
			}
		})
	}
}
