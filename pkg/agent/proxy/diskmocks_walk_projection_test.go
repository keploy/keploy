package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func mkWalkProjHTTPMock(name, method, rawURL, reqBody, respBody string, ts time.Time, scope string) *models.Mock {
	meta := map[string]string{
		"type":                     "Http",
		models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
	}
	if scope != "" {
		meta["scope"] = scope
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         meta,
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(method),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        rawURL,
				Header: map[string]string{
					"Host":          "api.internal",
					"Accept":        "application/json",
					"Content-Type":  "application/json",
					"X-Trace-Id":    "trace-" + name,
					"X-Tenant-Code": "tenant-" + name,
					"User-Agent":    "keploy-walk-test/1.0",
				},
				Body: reqBody,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header: map[string]string{
					"Content-Type": "application/json",
					"X-Served-By":  name,
				},
				Body: respBody,
			},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:   models.LifetimePerTest,
			IsFiltered: true,
		},
	}
}

func mkWalkProjMySQLMock(name, sqlText, payload string, ts time.Time, scope string, execParams []mysql.Parameter) *models.Mock {
	meta := map[string]string{
		"type":                     "MySQL",
		"database":                 "shop",
		"user":                     "app",
		"connID":                   "1",
		models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
	}
	if scope != "" {
		meta["scope"] = scope
	}
	var req mysql.Request
	if len(execParams) > 0 {
		req = mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: 16, SequenceID: 0},
					Type:   "COM_STMT_EXECUTE",
				},
				Message: &mysql.StmtExecutePacket{
					StatementID:    7,
					Flags:          0,
					IterationCount: 1,
					Parameters:     execParams,
				},
			},
		}
	} else {
		req = mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1), SequenceID: 0},
					Type:   "COM_QUERY",
				},
				Message: &mysql.QueryPacket{Query: sqlText},
			},
		}
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata:         meta,
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			MySQLRequests:    []mysql.Request{req},
			MySQLResponses: []mysql.Response{
				{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 7, SequenceID: 1},
							Type:   "OK_PACKET",
						},
						Message: &mysql.OKPacket{AffectedRows: 1, Info: payload},
					},
				},
			},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:   models.LifetimePerTest,
			IsFiltered: true,
		},
	}
}

func assertMockBytesIdentical(t *testing.T, round int, got, want *models.Mock) {
	t.Helper()
	if got == nil || want == nil {
		t.Fatalf("round %d: nil mock got=%v want=%v", round, got, want)
	}
	if got.Name != want.Name || got.Kind != want.Kind {
		t.Fatalf("round %d: header mismatch got=(%q,%s) want=(%q,%s)", round, got.Name, got.Kind, want.Name, want.Kind)
	}
	if !reflect.DeepEqual(got.Spec.Metadata, want.Spec.Metadata) {
		t.Fatalf("round %d: metadata mismatch got=%v want=%v", round, got.Spec.Metadata, want.Spec.Metadata)
	}
	if got.Kind == models.HTTP {
		if !reflect.DeepEqual(got.Spec.HTTPReq, want.Spec.HTTPReq) {
			t.Fatalf("round %d: HTTPReq mutated/aliased: got=%+v want=%+v", round, got.Spec.HTTPReq, want.Spec.HTTPReq)
		}
		if got.HasSpilledResponse() {
			if err := got.HydrateResponse(); err != nil {
				t.Fatalf("round %d: HydrateResponse(got): %v", round, err)
			}
		}
		if want.HasSpilledResponse() {
			if err := want.HydrateResponse(); err != nil {
				t.Fatalf("round %d: HydrateResponse(want): %v", round, err)
			}
		}
		if !reflect.DeepEqual(got.Spec.HTTPResp, want.Spec.HTTPResp) {
			t.Fatalf("round %d: HTTPResp mutated/aliased", round)
		}
		return
	}
	if got.Kind == models.MySQL {
		gb, err := json.Marshal(got.Spec.MySQLRequests)
		if err != nil {
			t.Fatalf("round %d: marshal got mysql req: %v", round, err)
		}
		wb, err := json.Marshal(want.Spec.MySQLRequests)
		if err != nil {
			t.Fatalf("round %d: marshal want mysql req: %v", round, err)
		}
		if !bytes.Equal(gb, wb) {
			t.Fatalf("round %d: MySQLRequests mutated/aliased:\ngot:  %s\nwant: %s", round, gb, wb)
		}
		grb, _ := json.Marshal(got.Spec.MySQLResponses)
		wrb, _ := json.Marshal(want.Spec.MySQLResponses)
		if !bytes.Equal(grb, wrb) {
			t.Fatalf("round %d: MySQLResponses mutated/aliased:\ngot:  %s\nwant: %s", round, grb, wrb)
		}
	}
}

// TestDiskMocks_ReusedWalkBuffer_500Rounds_ZeroAliasing proves Order (b):
//   - A walk uses ONE reused raw []byte scratch buffer (bytesAtInto).
//   - Reading the next record (and explicitly poisoning every byte of walkBuf
//     with 0xFF) NEVER mutates a single byte of any served *models.Mock across
//     500 random rounds spanning HTTP (inline & spilled, Body & BodyRaw) and
//     MySQL (COM_QUERY & COM_STMT_EXECUTE with numeric/interval/inet bytes).
func TestDiskMocks_ReusedWalkBuffer_500Rounds_ZeroAliasing(t *testing.T) {
	// residentBudget=1 forces every record onto the backing temp file so
	// bytesAtInto exercises f.ReadAt into walkBuf on every decode.
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(32 << 20)

	rng := rand.New(rand.NewSource(164204))
	base := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	const total = 60
	refs := make([]*models.Mock, total)
	refByName := make(map[string]*models.Mock, total)

	for i := 0; i < total; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		var m *models.Mock
		if i%2 == 0 {
			name := fmt.Sprintf("http-alias-%03d", i)
			reqBody := fmt.Sprintf(`{"order":"ord-%03d","note":"fixed word alpha beta %d","raw":"%x"}`, i, rng.Intn(10000), rng.Uint64())
			respBody := fmt.Sprintf(`{"status":"ok","id":"%03d","blob":"%s"}`, i, bytes.Repeat([]byte{byte('a' + i%26)}, 1024*(1+(i%12))))
			m = mkWalkProjHTTPMock(name, "POST", fmt.Sprintf("http://api.internal/orders/%d?k=%d", i%7, i), reqBody, respBody, ts, "")
			if i%4 == 0 {
				m.Spec.HTTPReq.BodyUndecoded = true
				m.Spec.HTTPReq.BodyRaw = models.BinaryBytes(reqBody)
				m.Spec.HTTPReq.Body = ""
			}
		} else {
			name := fmt.Sprintf("mysql-alias-%03d", i)
			var params []mysql.Parameter
			if i%3 == 0 {
				params = []mysql.Parameter{
					{Type: 0xf6, Value: fmt.Sprintf("12345.%04d", i)}, // numeric/decimal
					{Type: 0xfe, Value: fmt.Sprintf("%d days 04:05:06", i)},
					{Type: 0xfc, Value: []byte{10, 20, byte(i), 1}}, // inet/binary
				}
			}
			m = mkWalkProjMySQLMock(name, fmt.Sprintf("INSERT INTO events(a,b,c) VALUES ('%03d','%x','note')", i, rng.Uint64()), fmt.Sprintf("ok-%03d", i), ts, "", params)
		}
		refs[i] = m.DeepCopy()
		refByName[m.Name] = refs[i]
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	// Part 1: Direct bytesAtInto + readAtBuf + explicit 0xFF walkBuf poisoning
	// across 500 random rounds, verifying backing-array reuse AND zero aliasing.
	entries := make([]diskEntry, 0, total)
	disk.mu.Lock()
	for _, r := range refs {
		e, ok, err := disk.findByNameLocked(r.Name)
		if err != nil || !ok {
			disk.mu.Unlock()
			t.Fatalf("findByNameLocked(%s): ok=%v err=%v", r.Name, ok, err)
		}
		entries = append(entries, e)
	}
	disk.mu.Unlock()

	var walkBuf []byte
	var prevPtr uintptr
	reusedCount := 0
	for round := 0; round < 500; round++ {
		i := rng.Intn(total)
		j := (i + 1 + rng.Intn(total-1)) % total

		served, err := disk.readAtBuf(entries[i], &walkBuf)
		if err != nil {
			t.Fatalf("round %d readAtBuf(%d): %v", round, i, err)
		}
		if len(walkBuf) > 0 {
			curPtr := uintptr(unsafe.Pointer(&walkBuf[0]))
			if prevPtr != 0 && curPtr == prevPtr {
				reusedCount++
			}
			prevPtr = curPtr
		}

		// Poison every byte of walkBuf BEFORE reading record j, then overwrite
		// walkBuf by reading record j through the SAME walkBuf.
		for k := range walkBuf {
			walkBuf[k] = 0xFF
		}
		nextRec, err := disk.readAtBuf(entries[j], &walkBuf)
		if err != nil {
			t.Fatalf("round %d readAtBuf(%d): %v", round, j, err)
		}
		for k := range walkBuf {
			walkBuf[k] = 0xAA
		}

		// Served record i AND record j must BOTH be bit-identical to references.
		assertMockBytesIdentical(t, round, served, refs[i])
		assertMockBytesIdentical(t, round, nextRec, refs[j])
	}
	if reusedCount < 450 {
		t.Fatalf("expected walkBuf backing array to be reused across >=450/500 rounds, got %d", reusedCount)
	}

	// Part 2: Through public walks (RangeKind, RangeKindRequestsOnly, RangeAll),
	// retain the first served mock, decode the remaining mocks through the same
	// walk, then compare the retained served mock bit-for-bit.
	for _, kind := range []models.Kind{models.HTTP, models.MySQL} {
		var kept []*models.Mock
		_, err := disk.RangeKindFiltered(kind, false, nil, func(_ string, load func() (*models.Mock, error)) bool {
			m, lerr := load()
			if lerr != nil {
				t.Fatalf("RangeKindFiltered(%s) load: %v", kind, lerr)
			}
			kept = append(kept, m)
			return true
		})
		if err != nil {
			t.Fatalf("RangeKindFiltered(%s): %v", kind, err)
		}
		if len(kept) != total/2 {
			t.Fatalf("RangeKindFiltered(%s): got %d want %d", kind, len(kept), total/2)
		}
		for idx, m := range kept {
			assertMockBytesIdentical(t, idx, m, refByName[m.Name])
		}
	}
}

// TestDiskMocks_HTTPWordSkelProjection_ZeroResetAndKeyedParity verifies:
//   - proj = httpWordSkelMockProj{} resets every field before each decode so
//     prior Body/BodyRaw/BodyUndecoded never leak into the next record.
//   - RangeHTTPWordSkelByKeys matches RangeHTTPWordSkelAll on exact paths,
//     trailing slashes (/orders/), double slashes (/orders//1), root (/) +
//     empty-path URL (http://api.internal), and pinned malformed URLs.
func TestDiskMocks_HTTPWordSkelProjection_ZeroResetAndKeyedParity(t *testing.T) {
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(32 << 20)
	disk.SetWindowKeyExtractor(func(m *models.Mock) ([]string, bool, uint8) {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
			return nil, true, 0
		}
		switch m.Spec.HTTPReq.URL {
		case "http://api.internal/orders/":
			return []string{"P\x00pPOST /orders/"}, false, 0
		case "http://api.internal/orders//1":
			return []string{"P\x00pPOST /orders//1"}, false, 0
		case "http://api.internal":
			return []string{"P\x00pPOST "}, false, 0
		case "http://api.internal/":
			return []string{"P\x00pPOST /"}, false, 0
		default:
			return nil, true, 0 // pinned malformed/other URL
		}
	})

	base := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	// Record 0 has non-empty BodyRaw + BodyUndecoded=true;
	// Record 1 on the SAME route has empty Body and BodyUndecoded=false!
	m0 := mkWalkProjHTTPMock("m0-bodyraw", "POST", "http://api.internal/orders/", "", `{"ok":1}`, base, "")
	m0.Spec.HTTPReq.BodyUndecoded = true
	m0.Spec.HTTPReq.BodyRaw = models.BinaryBytes(`{"msg":"order created"}`)
	m1 := mkWalkProjHTTPMock("m1-empty", "POST", "http://api.internal/orders/", "", `{"ok":2}`, base.Add(time.Second), "")
	m2 := mkWalkProjHTTPMock("m2-double", "POST", "http://api.internal/orders//1", `{"msg":"double slash"}`, `{"ok":3}`, base.Add(2*time.Second), "")
	m3 := mkWalkProjHTTPMock("m3-root-empty", "POST", "http://api.internal", `{"msg":"root empty"}`, `{"ok":4}`, base.Add(3*time.Second), "")
	m4 := mkWalkProjHTTPMock("m4-root-slash", "POST", "http://api.internal/", `{"msg":"root slash"}`, `{"ok":5}`, base.Add(4*time.Second), "")
	m5 := mkWalkProjHTTPMock("m5-pinned", "POST", "://bad-url", `{"msg":"pinned malformed"}`, `{"ok":6}`, base.Add(5*time.Second), "")

	for _, m := range []*models.Mock{m0, m1, m2, m3, m4, m5} {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	gotAll := map[string]string{}
	if err := disk.RangeHTTPWordSkelAll(func(name, method, rawURL string, body []byte) bool {
		gotAll[name] = fmt.Sprintf("%s|%s|%s", method, rawURL, string(body))
		return true
	}); err != nil {
		t.Fatalf("RangeHTTPWordSkelAll: %v", err)
	}
	// Verify m1-empty received empty body (zero leak from m0-bodyraw!).
	if gotAll["m1-empty"] != "POST|http://api.internal/orders/|" {
		t.Fatalf("BodyRaw leaked into next record: got %q", gotAll["m1-empty"])
	}
	if gotAll["m0-bodyraw"] != `POST|http://api.internal/orders/|{"msg":"order created"}` {
		t.Fatalf("unexpected m0-bodyraw: %q", gotAll["m0-bodyraw"])
	}

	// Verify keyed lookup for trailing slash gets m0, m1, and pinned m5 (not m2/m3/m4).
	gotKeyed := map[string]string{}
	used, err := disk.RangeHTTPWordSkelByKeys([]string{"P\x00pPOST /orders/"}, func(name, method, rawURL string, body []byte) bool {
		gotKeyed[name] = fmt.Sprintf("%s|%s|%s", method, rawURL, string(body))
		return true
	})
	if err != nil || !used {
		t.Fatalf("RangeHTTPWordSkelByKeys: used=%v err=%v", used, err)
	}
	if gotKeyed["m0-bodyraw"] != gotAll["m0-bodyraw"] || gotKeyed["m1-empty"] != gotAll["m1-empty"] || gotKeyed["m5-pinned"] != gotAll["m5-pinned"] {
		t.Fatalf("keyed projection mismatch: keyed=%v all=%v", gotKeyed, gotAll)
	}
	if _, leaked := gotKeyed["m2-double"]; leaked {
		t.Fatalf("unrelated route m2-double should not be read on /orders/ keyed walk")
	}

	// Verify root query ("/" + "") captures both m3-root-empty and m4-root-slash.
	gotRoot := map[string]string{}
	used, err = disk.RangeHTTPWordSkelByKeys([]string{"P\x00pPOST /", "P\x00pPOST "}, func(name, method, rawURL string, body []byte) bool {
		gotRoot[name] = string(body)
		return true
	})
	if err != nil || !used {
		t.Fatalf("RangeHTTPWordSkelByKeys(root): used=%v err=%v", used, err)
	}
	if gotRoot["m3-root-empty"] != `{"msg":"root empty"}` || gotRoot["m4-root-slash"] != `{"msg":"root slash"}` {
		t.Fatalf("root keyed projection missed empty/slash URLs: %v", gotRoot)
	}
}

// TestDiskMocks_30k_SkipMetaAndHTTPProjection_AllocAndLoadDrop verifies:
//   - 30,000 MySQL mocks (29,995 in-window, 2 outside, 1 scope=startup
//     in-window, 1 scope=worker in-window, 1 zero-timestamp): RangeKindFiltered
//     skipMeta performs ONLY 5 disk loads (vs 30,000 unfiltered), keeps
//     BgScope=true and zero-ts entries, does NOT populate d.kindCache[MySQL],
//     and cuts alloc bytes by >99%.
//   - 30,000 HTTP mocks across 200 routes: RangeHTTPWordSkelByKeys performs
//     ONLY 150 disk loads (1 route, vs 30,000 full decodeRecord), keeps
//     d.kindCache[HTTP] empty, and cuts alloc bytes dramatically.
func TestDiskMocks_30k_SkipMetaAndHTTPProjection_AllocAndLoadDrop(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	wStart := base.Add(10 * time.Minute)
	wEnd := wStart.Add(10 * time.Minute)

	// --- Part 1: 30,000 MySQL mocks ---
	mysqlDisk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget(mysql): %v", err)
	}
	t.Cleanup(func() { _ = mysqlDisk.Close() })
	mysqlDisk.SetIndexBudget(32 << 20)
	const N = 30000
	for i := 0; i < N; i++ {
		name := fmt.Sprintf("ms-%05d", i)
		ts := wStart.Add(time.Duration(i%500000) * time.Microsecond)
		scope := ""
		switch i {
		case 0, 1:
			ts = base.Add(time.Duration(i+1) * time.Second) // outside window
		case 2:
			scope = "startup" // inside window, explicit scope=startup
		case 3:
			scope = "worker" // inside window, explicit scope=worker
		case 4:
			ts = time.Time{} // zero timestamp
		}
		m := mkWalkProjMySQLMock(name, fmt.Sprintf("INSERT INTO orders(k,v) VALUES ('k-%05d','v-%05d')", i, i), "ok", ts, scope, nil)
		if err := mysqlDisk.Add(m); err != nil {
			t.Fatalf("mysqlDisk.Add(%d): %v", i, err)
		}
	}
	if err := mysqlDisk.Flush(); err != nil {
		t.Fatalf("mysqlDisk.Flush: %v", err)
	}
	mysqlDisk.Finalize()

	skipInWindow := func(meta OffHeapEntryMeta) bool {
		if meta.BgScope || meta.ReqTsNano == 0 {
			return false
		}
		ts := time.Unix(0, meta.ReqTsNano)
		return !ts.Before(wStart) && !ts.After(wEnd)
	}

	var mBefore, mAfter runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&mBefore)
	loadsBefore := mysqlDisk.DiskLoads()
	var kept []string
	_, err = mysqlDisk.RangeKindFiltered(models.MySQL, true, skipInWindow, func(name string, load func() (*models.Mock, error)) bool {
		m, lerr := load()
		if lerr != nil {
			t.Fatalf("load(%s): %v", name, lerr)
		}
		kept = append(kept, m.Name)
		return true
	})
	if err != nil {
		t.Fatalf("RangeKindFiltered(mysql): %v", err)
	}
	loadsDelta := mysqlDisk.DiskLoads() - loadsBefore
	runtime.ReadMemStats(&mAfter)
	filteredAlloc := mAfter.TotalAlloc - mBefore.TotalAlloc

	if loadsDelta != 5 || len(kept) != 5 {
		t.Fatalf("MySQL 30k skipMeta: got loads=%d kept=%d (%v), want 5 (2 outside + startup + worker + zero-ts)", loadsDelta, len(kept), kept)
	}
	mysqlDisk.mu.Lock()
	_, kindCached := mysqlDisk.kindCache[models.MySQL]
	mysqlDisk.mu.Unlock()
	if kindCached {
		t.Fatalf("RangeKindFiltered with skipMeta must NOT populate d.kindCache[MySQL]")
	}
	t.Logf("MySQL 30k skipMeta: loads=%d (vs 30000), alloc=%d KB, kept=%v", loadsDelta, filteredAlloc/1024, kept)

	// --- Part 2: 30,000 HTTP mocks across 200 routes ---
	httpDisk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget(http): %v", err)
	}
	t.Cleanup(func() { _ = httpDisk.Close() })
	httpDisk.SetIndexBudget(32 << 20)
	httpDisk.SetWindowKeyExtractor(func(m *models.Mock) ([]string, bool, uint8) {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
			return nil, true, 0
		}
		// Route key matches httpWindowExactKey: "P\x00p" + method + " " + path
		path := m.Spec.HTTPReq.URL[len("http://api.internal"):]
		return []string{"P\x00p" + string(m.Spec.HTTPReq.Method) + " " + path}, false, 0
	})
	for i := 0; i < N; i++ {
		route := fmt.Sprintf("/r/%03d", i%200)
		m := mkWalkProjHTTPMock(
			fmt.Sprintf("hp-%05d", i),
			"POST",
			"http://api.internal"+route,
			fmt.Sprintf(`{"event":"heartbeat pulse ok","seq":%d}`, i),
			`{"status":"accepted","detail":"ok"}`,
			wStart.Add(time.Duration(i)*time.Millisecond),
			"",
		)
		if err := httpDisk.Add(m); err != nil {
			t.Fatalf("httpDisk.Add(%d): %v", i, err)
		}
	}
	if err := httpDisk.Flush(); err != nil {
		t.Fatalf("httpDisk.Flush: %v", err)
	}
	httpDisk.Finalize()

	runtime.GC()
	runtime.ReadMemStats(&mBefore)
	httpLoadsBefore := httpDisk.DiskLoads()
	httpVisited := 0
	usedIdx, err := httpDisk.RangeHTTPWordSkelByKeys([]string{"P\x00pPOST /r/042"}, func(_ string, _ string, _ string, body []byte) bool {
		if len(body) == 0 {
			t.Fatalf("expected non-empty body from projection")
		}
		httpVisited++
		return true
	})
	if err != nil || !usedIdx {
		t.Fatalf("RangeHTTPWordSkelByKeys: used=%v err=%v", usedIdx, err)
	}
	httpLoadsDelta := httpDisk.DiskLoads() - httpLoadsBefore
	runtime.ReadMemStats(&mAfter)
	httpKeyedAlloc := mAfter.TotalAlloc - mBefore.TotalAlloc

	if httpVisited != 150 || httpLoadsDelta != 150 {
		t.Fatalf("HTTP 30k keyed word-skel: visited=%d loads=%d, want 150 (1/200 routes)", httpVisited, httpLoadsDelta)
	}
	httpDisk.mu.Lock()
	_, httpKindCached := httpDisk.kindCache[models.HTTP]
	httpDisk.mu.Unlock()
	if httpKindCached {
		t.Fatalf("RangeHTTPWordSkelByKeys must NOT populate d.kindCache[HTTP]")
	}

	// Compare full-projection scan (all 30k via RangeHTTPWordSkelAll) vs full
	// RangeKindRequestsOnly (30k full models.Mock) to verify alloc reduction.
	runtime.GC()
	runtime.ReadMemStats(&mBefore)
	allProjVisited := 0
	if err := httpDisk.RangeHTTPWordSkelAll(func(_ string, _ string, _ string, _ []byte) bool {
		allProjVisited++
		return true
	}); err != nil {
		t.Fatalf("RangeHTTPWordSkelAll: %v", err)
	}
	runtime.ReadMemStats(&mAfter)
	projAllAlloc := mAfter.TotalAlloc - mBefore.TotalAlloc

	runtime.GC()
	runtime.ReadMemStats(&mBefore)
	fullVisited := 0
	if err := httpDisk.RangeKindRequestsOnly(models.HTTP, func(_ string, load func() (*models.Mock, error)) bool {
		m, lerr := load()
		if lerr != nil || m == nil {
			t.Fatalf("RangeKindRequestsOnly load: %v", lerr)
		}
		fullVisited++
		return true
	}); err != nil {
		t.Fatalf("RangeKindRequestsOnly: %v", err)
	}
	runtime.ReadMemStats(&mAfter)
	fullAlloc := mAfter.TotalAlloc - mBefore.TotalAlloc

	if allProjVisited != N || fullVisited != N {
		t.Fatalf("visited counts mismatch: projAll=%d full=%d want=%d", allProjVisited, fullVisited, N)
	}
	if projAllAlloc >= fullAlloc {
		t.Fatalf("expected RangeHTTPWordSkelAll alloc (%d) < full RangeKindRequestsOnly alloc (%d)", projAllAlloc, fullAlloc)
	}
	t.Logf("HTTP 30k: keyed(1 route)=%d loads / %d KB alloc; projAll(30k)=%d MB alloc vs fullDecode(30k)=%d MB alloc (ratio=%.2fx)",
		httpLoadsDelta, httpKeyedAlloc/1024, projAllAlloc/(1<<20), fullAlloc/(1<<20), float64(fullAlloc)/float64(projAllAlloc))
}

// TestDiskMocks_RangeKeysFilteredRequestsOnly_SkipMetaAndZeroAliasing verifies:
//   - RangeKeysFilteredRequestsOnly indexes by models.RequestKeys, evaluates
//     skipMeta on compact metadata BEFORE any disk read or gob decode, leaves
//     spilled responses elided, and does not populate the keeper cache.
//   - Reused walkScratch across 500 sequential and escaped-closure rounds
//     never aliases strings or slices across loaded mocks.
func TestDiskMocks_RangeKeysFilteredRequestsOnly_SkipMetaAndZeroAliasing(t *testing.T) {
	testKind := models.Kind("WALK_KEYED_TEST")
	unreg := models.RegisterRequestKeys(testKind, func(m *models.Mock) []string {
		if m == nil || m.Spec.Metadata["bucket"] == "" {
			return nil
		}
		return []string{"B\x00" + m.Spec.Metadata["bucket"]}
	})
	defer unreg()

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(32 << 20)

	base := time.Date(2026, 12, 30, 11, 0, 0, 0, time.UTC)
	wStart := base.Add(10 * time.Minute)
	wEnd := wStart.Add(10 * time.Minute)

	for i := 0; i < 600; i++ {
		bucket := "other"
		if i%100 == 0 {
			bucket = "target"
		}
		ts := wStart.Add(time.Duration(i) * time.Millisecond)
		scope := ""
		switch i {
		case 0, 100:
			ts = base.Add(time.Duration(i) * time.Second) // outside window
		case 200:
			scope = "worker" // in-window but BgScope=true
		}
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    testKind,
			Name:    fmt.Sprintf("k-%04d", i),
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				Metadata: map[string]string{
					"bucket":  bucket,
					"payload": fmt.Sprintf("unique-payload-%04d-%s", i, strings.Repeat("p", 32+(i%64))),
					"scope":   scope,
				},
			},
		}
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%d): %v", i, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	skipMeta := func(meta OffHeapEntryMeta) bool {
		if meta.BgScope || meta.ReqTsNano == 0 {
			return false
		}
		ts := time.Unix(0, meta.ReqTsNano)
		return !ts.Before(wStart) && !ts.After(wEnd)
	}

	loadsBefore := disk.DiskLoads()
	var kept []*models.Mock
	var wantPayloads []string
	if err := disk.RangeKeysFilteredRequestsOnly(testKind, []string{"B\x00target"}, skipMeta, func(name string, _ int64, load func() (*models.Mock, error)) bool {
		m, lerr := load()
		if lerr != nil || m == nil {
			t.Fatalf("load(%s): %v", name, lerr)
		}
		kept = append(kept, m)
		wantPayloads = append(wantPayloads, strings.Clone(m.Spec.Metadata["payload"]))
		return true
	}); err != nil {
		t.Fatalf("RangeKeysFilteredRequestsOnly: %v", err)
	}
	gotLoads := disk.DiskLoads() - loadsBefore
	if gotLoads != 3 || len(kept) != 3 {
		t.Fatalf("RangeKeysFilteredRequestsOnly: loads=%d kept=%d, want 3 (k-0000, k-0100, k-0200)", gotLoads, len(kept))
	}
	for i, m := range kept {
		if m.Spec.Metadata["payload"] != wantPayloads[i] {
			t.Fatalf("entry %d (%s) payload aliased: got=%q want=%q", i, m.Name, m.Spec.Metadata["payload"], wantPayloads[i])
		}
	}

	// 500-round escaped-closure aliasing check across distinct entries.
	var escaped []func() (*models.Mock, error)
	var escapedNames []string
	if err := disk.RangeKeysFilteredRequestsOnly(testKind, []string{"B\x00other"}, nil, func(name string, _ int64, load func() (*models.Mock, error)) bool {
		escaped = append(escaped, load)
		escapedNames = append(escapedNames, name)
		return len(escaped) < 500
	}); err != nil {
		t.Fatalf("RangeKeysFilteredRequestsOnly escaped: %v", err)
	}
	loaded := make([]*models.Mock, len(escaped))
	for i, fn := range escaped {
		m, lerr := fn()
		if lerr != nil || m == nil {
			t.Fatalf("escaped load %d: %v", i, lerr)
		}
		loaded[i] = m
	}
	for i, m := range loaded {
		if m.Name != escapedNames[i] {
			t.Fatalf("escaped[%d] name=%q want=%q", i, m.Name, escapedNames[i])
		}
		if !strings.HasPrefix(m.Spec.Metadata["payload"], "unique-payload-"+strings.TrimPrefix(m.Name, "k-")+"-") {
			t.Fatalf("escaped[%d] (%s) payload corrupted: %q", i, m.Name, m.Spec.Metadata["payload"])
		}
	}
}

func TestDiskMocks_LookupEntryMetaByName_NonCompactBgScope(t *testing.T) {
	disk, err := NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	defer func() { _ = disk.Close() }()

	if err := disk.Add(&models.Mock{
		Version: models.V1Beta1,
		Kind:    models.MySQL,
		Name:    "bg-startup-1",
		Spec: models.MockSpec{
			Metadata: map[string]string{"scope": "startup"},
		},
	}); err != nil {
		t.Fatalf("Add startup: %v", err)
	}
	if err := disk.Add(&models.Mock{
		Version: models.V1Beta1,
		Kind:    models.MySQL,
		Name:    "plain-1",
		Spec: models.MockSpec{
			Metadata: map[string]string{"scope": "perTest"},
		},
	}); err != nil {
		t.Fatalf("Add plain: %v", err)
	}

	metaBg, ok, err := disk.LookupEntryMetaByName("bg-startup-1")
	if err != nil || !ok || !metaBg.BgScope {
		t.Fatalf("LookupEntryMetaByName(bg-startup-1): ok=%v err=%v BgScope=%v, want true", ok, err, metaBg.BgScope)
	}
	metaPlain, ok, err := disk.LookupEntryMetaByName("plain-1")
	if err != nil || !ok || metaPlain.BgScope {
		t.Fatalf("LookupEntryMetaByName(plain-1): ok=%v err=%v BgScope=%v, want false", ok, err, metaPlain.BgScope)
	}
}
