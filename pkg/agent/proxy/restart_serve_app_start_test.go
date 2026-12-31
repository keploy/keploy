package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func startAgainMock(name string, kind models.Kind, offset time.Duration, lifetime models.Lifetime, meta map[string]string) *models.Mock {
	md := map[string]string{"type": "mocks"}
	for k, v := range meta {
		md[k] = v
	}
	var reqT, resT time.Time
	if offset >= 0 {
		reqT = exactT0.Add(offset)
		resT = reqT.Add(10 * time.Millisecond)
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    kind,
		Spec: models.MockSpec{
			Metadata:         md,
			ReqTimestampMock: reqT,
			ResTimestampMock: resT,
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        lifetime,
			LifetimeDerived: true,
		},
	}
}

func startAgainMySQLQueryMock(name, query string, offset time.Duration) *models.Mock {
	mk := startAgainMock(name, models.MySQL, offset, models.LifetimePerTest, map[string]string{
		models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
	})
	mk.Spec.MySQLRequests = []mysql.Request{{
		Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(query) + 1)}, Type: "COM_QUERY"},
		Message: &mysql.QueryPacket{Command: 0x03, Query: query},
	}}
	return mk
}

func assertContainsMock(t *testing.T, door string, list []*models.Mock, name string) {
	t.Helper()
	if !outsidePoolHasName(list, name) {
		t.Fatalf("%s missing expected mock %q; got %v", door, name, mockNamesOf(list))
	}
}

func assertExcludesMock(t *testing.T, door string, list []*models.Mock, name string) {
	t.Helper()
	if outsidePoolHasName(list, name) {
		t.Fatalf("%s leaked forbidden mock %q; got %v", door, name, mockNamesOf(list))
	}
}

// TestAppStartNeverOffersLaterPauseOrTestRecordingsAcrossAllDoors verifies that
// while no test has opened yet (atAppStart), no shared read or consume door
// (GetStartupMocks, GetStartupMocksByKind, GetUnFilteredMocks,
// GetUnFilteredMocksByKind, GetSessionMocks, RangeSessionMocksWithKey,
// OutsideTestPool, FilterWindowChunk, BackgroundRecordingsIn, heldScope,
// test-1 preSendPool, and exactConsumeIn bypass refusal) offers or consumes a
// timed per-test recording placed at or after the first recorded test window's
// start -- and that once test-1 ends, Pause 1 recordings become visible cleanly
// without cache poisoning.
func TestAppStartNeverOffersLaterPauseOrTestRecordingsAcrossAllDoors(t *testing.T) {
	for _, verify := range []bool{false, true} {
		name := "verify=off"
		if verify {
			name = "verify=on"
		}
		t.Run(name, func(t *testing.T) {
			prevVerify := exactViewVerify.Swap(verify)
			t.Cleanup(func() { exactViewVerify.Store(prevVerify) })

			p0Read := startAgainMock("p0-read", models.PostgresV3, 100*time.Millisecond, models.LifetimePerTest, nil)
			p0Write := startAgainMock("p0-write", models.MySQL, 140*time.Millisecond, models.LifetimePerTest, nil)

			t1Read := startAgainMock("t1-read", models.PostgresV3, 1100*time.Millisecond, models.LifetimePerTest, nil)

			p1Read := startAgainMock("p1-read", models.PostgresV3, 1700*time.Millisecond, models.LifetimePerTest, nil)
			p1Write := startAgainMock("p1-write", models.MySQL, 1740*time.Millisecond, models.LifetimePerTest, nil)

			t2Read := startAgainMock("t2-read", models.PostgresV3, 2100*time.Millisecond, models.LifetimePerTest, nil)

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SeedStartupCutoff(exactT0.Add(time.Second))
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
				{TestCase: "test-2", Start: exactT0.Add(2 * time.Second), End: exactT0.Add(2500 * time.Millisecond)},
			})
			mm.SeedBackgroundRecordings([]models.BackgroundRecording{
				{Mock: p0Read, Startup: true},
				{Mock: p1Read},
			})

			filtered := []*models.Mock{p0Read, p0Write, t1Read, p1Read, p1Write, t2Read}
			mm.SetMocksWithWindow(filtered, nil, models.BaseTime, time.Now())

			poolNames := []string{"p0-read", "p0-write", "p1-read", "p1-write"}
			mm.ServeExactPool(models.PoolKeyNone, poolNames)

			// 1. GetStartupMocks & GetStartupMocksByKind
			stAll, err := mm.GetStartupMocks()
			if err != nil {
				t.Fatalf("GetStartupMocks: %v", err)
			}
			for _, want := range []string{"p0-read", "p0-write"} {
				assertContainsMock(t, "GetStartupMocks", stAll, want)
			}
			for _, forbid := range []string{"t1-read", "p1-read", "p1-write", "t2-read"} {
				assertExcludesMock(t, "GetStartupMocks", stAll, forbid)
			}

			stPG, err := mm.GetStartupMocksByKind(models.PostgresV3)
			if err != nil {
				t.Fatalf("GetStartupMocksByKind(PostgresV3): %v", err)
			}
			assertContainsMock(t, "GetStartupMocksByKind(PG)", stPG, "p0-read")
			assertExcludesMock(t, "GetStartupMocksByKind(PG)", stPG, "p1-read")
			assertExcludesMock(t, "GetStartupMocksByKind(PG)", stPG, "t1-read")

			// 2. GetUnFilteredMocks, GetUnFilteredMocksByKind, GetSessionMocks
			unfAll, err := mm.GetUnFilteredMocks()
			if err != nil {
				t.Fatalf("GetUnFilteredMocks: %v", err)
			}
			assertContainsMock(t, "GetUnFilteredMocks", unfAll, "p0-read")
			assertExcludesMock(t, "GetUnFilteredMocks", unfAll, "p1-read")
			assertExcludesMock(t, "GetUnFilteredMocks", unfAll, "p1-write")

			unfPG, err := mm.GetUnFilteredMocksByKind(models.PostgresV3)
			if err != nil {
				t.Fatalf("GetUnFilteredMocksByKind(PG): %v", err)
			}
			assertContainsMock(t, "GetUnFilteredMocksByKind(PG)", unfPG, "p0-read")
			assertExcludesMock(t, "GetUnFilteredMocksByKind(PG)", unfPG, "p1-read")

			sessAll, err := mm.GetSessionMocks()
			if err != nil {
				t.Fatalf("GetSessionMocks: %v", err)
			}
			assertContainsMock(t, "GetSessionMocks", sessAll, "p0-read")
			assertExcludesMock(t, "GetSessionMocks", sessAll, "p1-read")
			assertExcludesMock(t, "GetSessionMocks", sessAll, "p1-write")

			// 3. RangeSessionMocksWithKey
			ix := &integrations.MockIndex{Keys: func(mk *models.Mock) []string {
				if mk == nil {
					return nil
				}
				return []string{"shared-key"}
			}}
			var keyed []*models.Mock
			if err := mm.RangeSessionMocksWithKey(ix, "shared-key", func(mk *models.Mock) bool {
				keyed = append(keyed, mk)
				return true
			}); err != nil {
				t.Fatalf("RangeSessionMocksWithKey: %v", err)
			}
			for _, want := range []string{"p0-read", "p0-write"} {
				assertContainsMock(t, "RangeSessionMocksWithKey", keyed, want)
			}
			for _, forbid := range []string{"t1-read", "p1-read", "p1-write", "t2-read"} {
				assertExcludesMock(t, "RangeSessionMocksWithKey", keyed, forbid)
			}

			// 4. OutsideTestPool, FilterWindowChunk, BackgroundRecordingsIn
			pgPool, _, ok := integrations.OutsideTestPool(mm, models.PostgresV3)
			if !ok {
				t.Fatal("OutsideTestPool(PostgresV3) ok=false at app start")
			}
			assertContainsMock(t, "OutsideTestPool(PG)", pgPool, "p0-read")
			assertExcludesMock(t, "OutsideTestPool(PG)", pgPool, "t1-read")
			assertExcludesMock(t, "OutsideTestPool(PG)", pgPool, "p1-read")
			assertExcludesMock(t, "OutsideTestPool(PG)", pgPool, "t2-read")

			myPool, _, ok := integrations.OutsideTestPool(mm, models.MySQL)
			if !ok {
				t.Fatal("OutsideTestPool(MySQL) ok=false at app start")
			}
			assertContainsMock(t, "OutsideTestPool(MySQL)", myPool, "p0-write")
			assertExcludesMock(t, "OutsideTestPool(MySQL)", myPool, "p1-write")

			chunk := mm.FilterWindowChunk([]*models.Mock{p0Read, t1Read, p1Read})
			assertContainsMock(t, "FilterWindowChunk", chunk, "p0-read")
			assertExcludesMock(t, "FilterWindowChunk", chunk, "t1-read")
			assertExcludesMock(t, "FilterWindowChunk", chunk, "p1-read")

			bgRecs := mm.BackgroundRecordingsIn(mm.MarkCallRound(), models.PostgresV3)
			var bgMocks []*models.Mock
			for _, rec := range bgRecs {
				bgMocks = append(bgMocks, rec.Mock)
			}
			assertContainsMock(t, "BackgroundRecordingsIn", bgMocks, "p0-read")
			assertExcludesMock(t, "BackgroundRecordingsIn", bgMocks, "p1-read")

			// Direct consume of Pause 1 or Test 1 recording via any bypass door must be refused at app start.
			if mm.DeleteFilteredMock(*p1Read) {
				t.Fatal("DeleteFilteredMock(p1-read) succeeded at app start; want refused")
			}
			if mm.MarkMockAsUsed(*p1Read) {
				t.Fatal("MarkMockAsUsed(p1-read) succeeded at app start; want refused")
			}
			if mm.DeleteFilteredMock(*t1Read) {
				t.Fatal("DeleteFilteredMock(t1-read) succeeded at app start; want refused")
			}

			// Pin heldScope at app start before test-1 opens.
			heldCall := mm.MarkCallRound()
			held, _ := mm.HoldToRound(heldCall)

			// 5. test-1 preSendPool (still before test-1 request is sent -> atAppStart == true)
			mm.ServeExactTestPreSend("test-1", []*models.Mock{t1Read}, nil, false, nil, nil)
			prePool, _, preOK := integrations.OutsideTestPool(mm, models.PostgresV3)
			if !preOK {
				t.Fatal("preSendPool OutsideTestPool(PG) ok=false")
			}
			assertContainsMock(t, "preSendPool OutsideTestPool(PG)", prePool, "p0-read")
			assertExcludesMock(t, "preSendPool OutsideTestPool(PG)", prePool, "p1-read")
			mm.ReleaseExactTest("test-1", time.Now())

			// Held view pinned at app start keeps excluding Pause 1 even while test-1 is open.
			heldPool, _, heldOK := integrations.OutsideTestPool(held, models.PostgresV3)
			if !heldOK {
				t.Fatal("heldScope OutsideTestPool(PG) ok=false")
			}
			assertContainsMock(t, "heldScope OutsideTestPool(PG)", heldPool, "p0-read")
			assertExcludesMock(t, "heldScope OutsideTestPool(PG)", heldPool, "p1-read")

			// 6. After test-1 ends (Pause 1, atAppStart == false): p1-* MUST now be visible!
			mm.ServeExactPool(models.PoolKeyNone, poolNames)

			gapSt, err := mm.GetStartupMocks()
			if err != nil {
				t.Fatalf("Pause 1 GetStartupMocks: %v", err)
			}
			assertContainsMock(t, "Pause 1 GetStartupMocks", gapSt, "p1-read")
			assertContainsMock(t, "Pause 1 GetStartupMocks", gapSt, "p1-write")

			gapPG, _, gapOK := integrations.OutsideTestPool(mm, models.PostgresV3)
			if !gapOK {
				t.Fatal("Pause 1 OutsideTestPool(PG) ok=false")
			}
			assertContainsMock(t, "Pause 1 OutsideTestPool(PG)", gapPG, "p1-read")
		})
	}
}

// TestAppStartReadRepeatsAndWriteRefusesOnDeleteDoor verifies that when a
// delete-door parser consumes a Pause 0 per-test READ at app start, the READ
// remains available to repeat Pause 0's own last answer (never leaking Pause 1),
// while a Pause 0 per-test WRITE is spent once so an extra startup WRITE
// refuses just like the released version.
func TestAppStartReadRepeatsAndWriteRefusesOnDeleteDoor(t *testing.T) {
	p0Read := startAgainMySQLQueryMock("p0-mysql-read", "SELECT val FROM cfg WHERE k = 'shared'", 100*time.Millisecond)
	p1Read := startAgainMySQLQueryMock("p1-mysql-read", "SELECT val FROM cfg WHERE k = 'shared'", 1700*time.Millisecond)
	p0Write := startAgainMySQLQueryMock("p0-mysql-write", "INSERT INTO audit_log(v) VALUES('a')", 120*time.Millisecond)
	p1Write := startAgainMySQLQueryMock("p1-mysql-write", "INSERT INTO audit_log(v) VALUES('a')", 1720*time.Millisecond)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
	})
	mm.SetMocksWithWindow([]*models.Mock{p0Read, p1Read, p0Write, p1Write}, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, []string{"p0-mysql-read", "p1-mysql-read", "p0-mysql-write", "p1-mysql-write"})

	// READ call 1 & call 2: Pause 0 read repeats via delete door; Pause 1 is never offered.
	if !mm.DeleteFilteredMock(*p0Read) {
		t.Fatal("call 1 DeleteFilteredMock(p0-mysql-read) failed")
	}
	poolAfterRead, _, ok := integrations.OutsideTestPool(mm, models.MySQL)
	if !ok {
		t.Fatal("OutsideTestPool(MySQL) ok=false after read 1")
	}
	assertContainsMock(t, "OutsideTestPool after read 1", poolAfterRead, "p0-mysql-read")
	assertExcludesMock(t, "OutsideTestPool after read 1", poolAfterRead, "p1-mysql-read")
	if !mm.DeleteFilteredMock(*p0Read) {
		t.Fatal("call 2 DeleteFilteredMock(p0-mysql-read) refused; want repeat of start's own read")
	}

	// WRITE call 1 & call 2: Pause 0 write is consumed once; extra write refuses, never stealing Pause 1.
	if !mm.DeleteFilteredMock(*p0Write) {
		t.Fatal("call 1 DeleteFilteredMock(p0-mysql-write) failed")
	}
	poolAfterWrite, _, ok := integrations.OutsideTestPool(mm, models.MySQL)
	if !ok {
		t.Fatal("OutsideTestPool(MySQL) ok=false after write 1")
	}
	assertExcludesMock(t, "OutsideTestPool after write 1", poolAfterWrite, "p0-mysql-write")
	assertExcludesMock(t, "OutsideTestPool after write 1", poolAfterWrite, "p1-mysql-write")
	if mm.DeleteFilteredMock(*p0Write) {
		t.Fatal("call 2 DeleteFilteredMock(p0-mysql-write) succeeded; want refuse as in the released version")
	}
}

// TestAppStartSessionLifetimeStartAgainAndStartOnlyLater verifies that
// session-lifetime recordings (such as Generic TCP, SQL Server, Pulsar, and
// legacy HTTP) remain visible at app start for startonlylater parity with
// the released version while OutsideTestPool strictly orders Pause 0 (both unused and
// used) ahead of Test 1 and Pause 1+ recordings so startagain repeats Pause 0.
func TestAppStartSessionLifetimeStartAgainAndStartOnlyLater(t *testing.T) {
	p0Sess := startAgainMock("p0-sess", models.GENERIC, 100*time.Millisecond, models.LifetimeSession, nil)
	t1Sess := startAgainMock("t1-sess", models.GENERIC, 1100*time.Millisecond, models.LifetimeSession, nil)
	p1Sess := startAgainMock("p1-sess", models.GENERIC, 1700*time.Millisecond, models.LifetimeSession, nil)
	onlyP1 := startAgainMock("only-p1-sess", models.GENERIC, 1750*time.Millisecond, models.LifetimeSession, nil)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
	})
	mm.SetMocksWithWindow(nil, []*models.Mock{p0Sess, t1Sess, p1Sess, onlyP1}, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, []string{"p0-sess", "p1-sess", "only-p1-sess"})

	// startonlylater: session-lifetime only-p1-sess and t1-sess remain visible just like the released version.
	pool1, _, ok := integrations.OutsideTestPool(mm, models.GENERIC)
	if !ok {
		t.Fatal("OutsideTestPool(GENERIC) ok=false")
	}
	assertContainsMock(t, "startonlylater OutsideTestPool(GENERIC)", pool1, "only-p1-sess")
	assertContainsMock(t, "startonlylater OutsideTestPool(GENERIC)", pool1, "t1-sess")
	if len(pool1) == 0 || pool1[0].Name != "p0-sess" {
		t.Fatalf("call 1 OutsideTestPool(GENERIC) = %v; want p0-sess first", mockNamesOf(pool1))
	}

	// startagain: after p0-sess is used at app start, p0-sess MUST stay strictly ahead of unused t1-sess and p1-sess.
	if !mm.MarkMockAsUsed(*p0Sess) {
		t.Fatal("MarkMockAsUsed(p0-sess) refused")
	}
	pool2, _, ok := integrations.OutsideTestPool(mm, models.GENERIC)
	if !ok || len(pool2) == 0 || pool2[0].Name != "p0-sess" {
		t.Fatalf("call 2 after p0-sess used: OutsideTestPool(GENERIC) = %v; want p0-sess strictly before t1-sess/p1-sess", mockNamesOf(pool2))
	}
}

// TestAppStartPreservesReleasedStartupAnswers verifies that hiding later-pause
// per-test recordings at app start never drops any startup answer that the released version gives:
// protocol-phase/config/connection mocks, declared sessionCalls, untimed legacy
// mocks, Pause 0 mocks, and sets with no recorded window schedule all stay visible.
func TestAppStartPreservesReleasedStartupAnswers(t *testing.T) {
	t.Cleanup(func() { models.SetSessionCalls(nil) })
	models.SetSessionCalls([]models.SessionCallRule{{
		Host:   "cfg.internal",
		Method: "GET",
		Path:   "/boot-cfg",
	}})

	p0Data := startAgainMock("p0-data", models.HTTP, 100*time.Millisecond, models.LifetimePerTest, nil)
	p1Data := startAgainMock("p1-data", models.HTTP, 1700*time.Millisecond, models.LifetimePerTest, nil)
	p1Config := startAgainMock("p1-config", models.HTTP, 1710*time.Millisecond, models.LifetimeSession, map[string]string{"type": "config"})
	p1Conn := startAgainMock("p1-conn", models.MySQL, 1720*time.Millisecond, models.LifetimeConnection, map[string]string{"type": "connection"})
	p1Untimed := startAgainMock("p1-untimed", models.HTTP, -1, models.LifetimePerTest, nil)
	p1Declared := startAgainMock("p1-declared", models.HTTP, 1730*time.Millisecond, models.LifetimePerTest, map[string]string{
		models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
	})
	p1Declared.Spec.HTTPReq = &models.HTTPReq{
		Method: models.Method("GET"),
		URL:    "http://cfg.internal/boot-cfg",
		Header: map[string]string{"Host": "cfg.internal"},
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
	})
	mm.SetMocksWithWindow(
		[]*models.Mock{p0Data, p1Data, p1Untimed, p1Declared},
		[]*models.Mock{p1Config, p1Conn},
		models.BaseTime, time.Now(),
	)
	mm.ServeExactPool(models.PoolKeyNone, []string{"p0-data", "p1-data", "p1-config", "p1-conn", "p1-untimed", "p1-declared"})

	st, err := mm.GetStartupMocks()
	if err != nil {
		t.Fatalf("GetStartupMocks: %v", err)
	}
	for _, want := range []string{"p0-data", "p1-config", "p1-conn", "p1-untimed", "p1-declared"} {
		assertContainsMock(t, "GetStartupMocks", st, want)
	}
	assertExcludesMock(t, "GetStartupMocks", st, "p1-data")

	httpPool, _, ok := integrations.OutsideTestPool(mm, models.HTTP)
	if !ok {
		t.Fatal("OutsideTestPool(HTTP) ok=false")
	}
	for _, want := range []string{"p0-data", "p1-config", "p1-untimed", "p1-declared"} {
		assertContainsMock(t, "OutsideTestPool(HTTP)", httpPool, want)
	}
	assertExcludesMock(t, "OutsideTestPool(HTTP)", httpPool, "p1-data")

	myPool, _, ok := integrations.OutsideTestPool(mm, models.MySQL)
	if !ok {
		t.Fatal("OutsideTestPool(MySQL) ok=false")
	}
	assertContainsMock(t, "OutsideTestPool(MySQL)", myPool, "p1-conn")
}

func startAgainHTTPMock(name, method, path, body, respBody string, offset time.Duration, hdr map[string]string) *models.Mock {
	reqHdr := map[string]string{"Host": "api.local"}
	for k, v := range hdr {
		reqHdr[k] = v
	}
	mk := startAgainMock(name, models.HTTP, offset, models.LifetimePerTest, map[string]string{
		"type":                     models.HTTPClient,
		models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
	})
	mk.TestModeInfo.IsFiltered = true
	mk.Spec.HTTPReq = &models.HTTPReq{
		Method:     models.Method(method),
		ProtoMajor: 1,
		ProtoMinor: 1,
		URL:        "http://api.local" + path,
		Header:     reqHdr,
		Body:       body,
	}
	mk.Spec.HTTPResp = &models.HTTPResp{
		StatusCode: 200,
		Header: map[string]string{
			"Content-Type":   "application/json",
			"Content-Length": fmt.Sprintf("%d", len(respBody)),
		},
		Body: respBody,
	}
	return mk
}

func sendStartAgainHTTP(t *testing.T, h integrations.Integrations, mm integrations.MockMemDb, method, path, body string) (int, string) {
	t.Helper()
	app, agent := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, agent, &models.ConditionalDstCfg{}, mm, models.OutgoingOptions{})
		_ = agent.Close()
	}()
	var raw strings.Builder
	fmt.Fprintf(&raw, "%s %s HTTP/1.1\r\nHost: api.local\r\n", method, path)
	if body != "" {
		fmt.Fprintf(&raw, "Content-Type: application/json\r\nContent-Length: %d\r\n", len(body))
	}
	raw.WriteString("\r\n" + body)
	go func() { _, _ = app.Write([]byte(raw.String())) }()
	resp, err := http.ReadResponse(bufio.NewReader(app), nil)
	if err != nil {
		_ = app.Close()
		<-done
		return 0, err.Error()
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = app.Close()
	<-done
	return resp.StatusCode, string(b)
}

// TestAppStartConcurrentEqualReadsServeDistinctThenRepeat proves that two
// parallel equal app-start reads racing on the same Pause 0 pool get distinct
// recordings {r1, r2} (the race loser is refused and advances to r2), and only
// a later call after all Pause 0 recordings are used repeats r2.
func TestAppStartConcurrentEqualReadsServeDistinctThenRepeat(t *testing.T) {
	t.Run("http1_two_parallel_callers_then_repeat", func(t *testing.T) {
		r1 := startAgainHTTPMock("p0-get-1", http.MethodGet, "/boot/cfg", "", `{"v":1}`, 100*time.Millisecond, nil)
		r2 := startAgainHTTPMock("p0-get-2", http.MethodGet, "/boot/cfg", "", `{"v":2}`, 200*time.Millisecond, nil)
		p1 := startAgainHTTPMock("p1-get-3", http.MethodGet, "/boot/cfg", "", `{"v":3}`, 1700*time.Millisecond, nil)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
		})
		mm.SetPoolNames([]string{"p0-get-1", "p0-get-2", "p1-get-3"})
		mm.SetMocksWithWindow([]*models.Mock{r1, r2, p1}, nil, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, []string{"p0-get-1", "p0-get-2", "p1-get-3"})

		// Hold the first two callers at OnConsume so both have already read the
		// pool and chosen p0-get-1 before either enters DeleteFilteredMock.
		var arrived atomic.Int32
		bothReady := make(chan struct{})
		var closeOnce sync.Once
		mm.OnConsume(func(string) {
			if arrived.Add(1) <= 2 {
				if arrived.Load() >= 2 {
					closeOnce.Do(func() { close(bothReady) })
				}
				select {
				case <-bothReady:
				case <-time.After(3 * time.Second):
				}
			}
		})
		t.Cleanup(func() { mm.OnConsume(nil) })

		h := httpint.New(zap.NewNop())
		bodies := make([]string, 2)
		codes := make([]int, 2)
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				codes[idx], bodies[idx] = sendStartAgainHTTP(t, h, mm, http.MethodGet, "/boot/cfg", "")
			}(i)
		}
		wg.Wait()
		mm.OnConsume(nil)

		for i := range codes {
			if codes[i] != http.StatusOK {
				t.Fatalf("parallel caller %d status=%d body=%q, want 200", i, codes[i], bodies[i])
			}
		}
		sort.Strings(bodies)
		if bodies[0] != `{"v":1}` || bodies[1] != `{"v":2}` {
			t.Fatalf("two parallel equal start HTTP/1.1 reads got %v; want [{\"v\":1} {\"v\":2}]", bodies)
		}

		// 3rd call (no unused Pause 0 recording left): repeats Pause 0's last answer.
		st3, body3 := sendStartAgainHTTP(t, h, mm, http.MethodGet, "/boot/cfg", "")
		if st3 != http.StatusOK || body3 != `{"v":2}` {
			t.Fatalf("3rd start HTTP/1.1 read got (%d, %q); want (200, {\"v\":2})", st3, body3)
		}
	})

	t.Run("mongo_two_parallel_callers_then_repeat", func(t *testing.T) {
		m1 := startAgainMock("p0-mongo-find-1", models.Mongo, 100*time.Millisecond, models.LifetimePerTest, map[string]string{
			"operation":                "find",
			models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
		})
		m2 := startAgainMock("p0-mongo-find-2", models.Mongo, 200*time.Millisecond, models.LifetimePerTest, map[string]string{
			"operation":                "find",
			models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
		})
		mP1 := startAgainMock("p1-mongo-find-3", models.Mongo, 1700*time.Millisecond, models.LifetimePerTest, map[string]string{
			"operation":                "find",
			models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
		})

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
		})
		mm.SetPoolNames([]string{"p0-mongo-find-1", "p0-mongo-find-2", "p1-mongo-find-3"})
		mm.SetMocksWithWindow([]*models.Mock{m1, m2, mP1}, nil, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, []string{"p0-mongo-find-1", "p0-mongo-find-2", "p1-mongo-find-3"})

		// Two parallel MongoDB callers read the pool at the same barrier, both
		// pick m1, race on DeleteFilteredMock, loser retries and claims m2.
		var readDone sync.WaitGroup
		readDone.Add(2)
		goClaim := make(chan struct{})
		got := make([]string, 2)
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				call := integrations.MarkCallRound(mm)
				held, _ := integrations.HoldToRound(mm, call)
				pool, _, ok := integrations.OutsideTestPool(held, models.Mongo)
				if !ok || len(pool) != 2 {
					readDone.Done()
					t.Errorf("caller %d initial OutsideTestPool = %v (ok=%v); want 2", idx, mockNamesOf(pool), ok)
					return
				}
				pick := pool[0]
				readDone.Done()
				<-goClaim
				for attempt := 0; attempt < 4; attempt++ {
					if held.DeleteFilteredMock(*pick) {
						got[idx] = pick.Name
						return
					}
					pool, _, _ = integrations.OutsideTestPool(held, models.Mongo)
					if len(pool) == 0 {
						return
					}
					pick = pool[0]
				}
			}(i)
		}
		readDone.Wait()
		close(goClaim)
		wg.Wait()

		sort.Strings(got)
		if got[0] != "p0-mongo-find-1" || got[1] != "p0-mongo-find-2" {
			t.Fatalf("two parallel MongoDB start reads claimed %v; want [p0-mongo-find-1 p0-mongo-find-2]", got)
		}

		// 3rd caller after both used: repeats m2 (last Pause 0 answer).
		call3 := integrations.MarkCallRound(mm)
		held3, _ := integrations.HoldToRound(mm, call3)
		pool3, _, ok := integrations.OutsideTestPool(held3, models.Mongo)
		if !ok || len(pool3) == 0 || pool3[0].Name != "p0-mongo-find-2" {
			t.Fatalf("3rd caller OutsideTestPool = %v; want p0-mongo-find-2 first", mockNamesOf(pool3))
		}
		if !held3.DeleteFilteredMock(*pool3[0]) {
			t.Fatal("3rd caller DeleteFilteredMock(p0-mongo-find-2) refused; want repeat of last Pause 0 read")
		}
	})

	t.Run("mongo_door7_inpool_guard_hides_later_pause", func(t *testing.T) {
		m1 := startAgainMock("p0-mongo-find-1", models.Mongo, 100*time.Millisecond, models.LifetimePerTest, map[string]string{
			"operation":                "find",
			models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
		})
		mP1 := startAgainMock("p1-mongo-find-3", models.Mongo, 1700*time.Millisecond, models.LifetimePerTest, map[string]string{
			"operation":                "find",
			models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
		})

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
		})
		mm.SetPoolNames([]string{"p0-mongo-find-1", "p1-mongo-find-3"})
		mm.SetMocksWithWindow([]*models.Mock{m1, mP1}, nil, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, []string{"p0-mongo-find-1", "p1-mongo-find-3"})

		call0 := integrations.MarkCallRound(mm)
		held0, _ := integrations.HoldToRound(mm, call0)
		if inPool, known := integrations.InPool(held0, mP1); !known || inPool {
			t.Fatalf("held.InPool(p1-mongo-find-3) = (%v, %v); want (false, true) at app start", inPool, known)
		}
		if inPool, known := integrations.InPool(held0, m1); !known || !inPool {
			t.Fatalf("held.InPool(p0-mongo-find-1) = (%v, %v); want (true, true) at app start", inPool, known)
		}
	})
}

// TestAppStartS12WritePolicyOpenAtStopLaxAndBoundary covers the R1/audit
// findings: S12-armed Pause 0 read repeat, 15:10 write repeat vs refuse matrix
// (HTTP/1.1 login & PUT, HTTP/2 PUT, Redis write repeat vs MySQL/Mongo/PG/gRPC/ZK/SQS
// write refuse), OpenAtStop HTTP/2 boot watches, lax strictMockWindow=0,
// Set 1 -> ResetForReplaySession -> Set 2 boundaryPending, heldScope pinned
// background/consume views, and keploy mock replay (non-empty poolKey).
func TestAppStartS12WritePolicyOpenAtStopLaxAndBoundary(t *testing.T) {
	t.Run("s12_armed_pause0_read_repeats_and_http_writes_repeat_while_6_kinds_refuse", func(t *testing.T) {
		p0MySQLRead := startAgainMySQLQueryMock("p0-s12-read", "SELECT 1", 100*time.Millisecond)
		p0HTTPLogin := startAgainHTTPMock("p0-http-login", http.MethodPost, "/login", `{"u":"a"}`, `{"tok":"x"}`, 110*time.Millisecond, nil)
		p0HTTPPut := startAgainHTTPMock("p0-http-put", http.MethodPut, "/cfg", `{"k":1}`, `{"ok":true}`, 120*time.Millisecond, nil)
		p0H2Put := startAgainMock("p0-h2-put", models.HTTP2, 130*time.Millisecond, models.LifetimePerTest, nil)
		p0H2Put.Spec.HTTP2Req = &models.HTTP2Req{Method: models.Method("PUT"), URL: "https://svc.local/cfg"}
		p0SQSSend := startAgainHTTPMock("p0-sqs-send", http.MethodPost, "/123/orders", `{"QueueUrl":"https://sqs.us-east-1.amazonaws.com/123/orders","MessageBody":"hi"}`, `{"MessageId":"1"}`, 140*time.Millisecond, map[string]string{
			"X-Amz-Target": "AmazonSQS.SendMessage",
		})
		p0SQSDel := startAgainHTTPMock("p0-sqs-del", http.MethodPost, "/123/orders", `{"QueueUrl":"https://sqs.us-east-1.amazonaws.com/123/orders","ReceiptHandle":"r1"}`, `{}`, 145*time.Millisecond, map[string]string{
			"X-Amz-Target": "AmazonSQS.DeleteMessage",
		})
		p0SQSPurge := startAgainHTTPMock("p0-sqs-purge", http.MethodPost, "/123/orders", `{"QueueUrl":"https://sqs.us-east-1.amazonaws.com/123/orders"}`, `{}`, 148*time.Millisecond, map[string]string{
			"X-Amz-Target": "AmazonSQS.PurgeQueue",
		})
		p0GRPCWrite := startAgainMock("p0-grpc-write", models.GRPC_EXPORT, 150*time.Millisecond, models.LifetimePerTest, nil)
		p0GRPCWrite.Spec.GRPCReq = &models.GrpcReq{
			Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/svc.Orders/CreateOrder"}},
		}

		all := []*models.Mock{p0MySQLRead, p0HTTPLogin, p0HTTPPut, p0H2Put, p0SQSSend, p0SQSDel, p0SQSPurge, p0GRPCWrite}
		names := mockNamesOf(all)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
		})
		mm.SetMocksWithWindow(all, nil, models.BaseTime, time.Now())
		mm.ServeExactBackground(models.RecordedWithS12Routing, names, nil)
		mm.ServeExactPool(models.PoolKeyNone, names)

		// S12-armed Pause 0 READ repeats on call 2 (after re-reading pool as parsers do).
		if !mm.DeleteFilteredMock(*p0MySQLRead) {
			t.Fatal("S12-armed Pause 0 MySQL READ call 1 failed")
		}
		if _, _, ok := integrations.OutsideTestPool(mm, models.MySQL); !ok {
			t.Fatal("OutsideTestPool(MySQL) ok=false before repeat")
		}
		if !mm.DeleteFilteredMock(*p0MySQLRead) {
			t.Fatal("S12-armed Pause 0 MySQL READ must repeat on call 2")
		}
		// HTTP/1.1 POST /login (Unknown), HTTP/1.1 PUT, HTTP/2 PUT, SQS SendMessage,
		// and data-free SQS DeleteMessage ack repeat on call 2.
		for _, mk := range []*models.Mock{p0HTTPLogin, p0HTTPPut, p0H2Put, p0SQSSend, p0SQSDel} {
			if !mm.DeleteFilteredMock(*mk) {
				t.Fatalf("Pause 0 %s call 1 failed", mk.Name)
			}
			if _, _, ok := integrations.OutsideTestPool(mm, mk.Kind); !ok {
				t.Fatalf("OutsideTestPool(%s) ok=false before repeat", mk.Kind)
			}
			if !mm.DeleteFilteredMock(*mk) {
				t.Fatalf("Pause 0 %s must repeat on call 2", mk.Name)
			}
		}
		// Queue-mutating SQS write (PurgeQueue) & gRPC write refuse on call 2.
		for _, mk := range []*models.Mock{p0SQSPurge, p0GRPCWrite} {
			if !mm.DeleteFilteredMock(*mk) {
				t.Fatalf("Pause 0 %s call 1 failed", mk.Name)
			}
			if mm.DeleteFilteredMock(*mk) {
				t.Fatalf("Pause 0 %s call 2 succeeded; want refuse", mk.Name)
			}
		}
	})

	t.Run("boot_open_at_stop_watch_not_refused_with_recorded_windows", func(t *testing.T) {
		watch := startAgainMock("boot-h2-watch", models.HTTP2, 1800*time.Millisecond, models.LifetimePerTest, map[string]string{
			"type": "HTTP2",
		})
		watch.Spec.Fault = &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true}
		watch.Spec.HTTP2Req = &models.HTTP2Req{Method: models.Method("GET"), URL: "https://k8s.local/api/v1/watch"}

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
		})
		mm.SetMocksWithWindow([]*models.Mock{watch}, nil, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-h2-watch"})

		if !mm.MarkMockAsUsed(*watch) {
			t.Fatal("MarkMockAsUsed(boot-h2-watch) refused; OpenAtStop boot watch must stay servable")
		}
		if !mm.DeleteFilteredMock(*watch) {
			t.Fatal("DeleteFilteredMock(boot-h2-watch) refused; OpenAtStop boot watch must stay servable")
		}
	})

	t.Run("lax_strict_mock_window_opt_out_keeps_later_recordings_at_start", func(t *testing.T) {
		p1 := startAgainMock("p1-lax", models.MySQL, 1700*time.Millisecond, models.LifetimePerTest, nil)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.SetStrictMockWindowOptedOut(true)
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
		})
		mm.SetMocksWithWindow([]*models.Mock{p1}, nil, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, []string{"p1-lax"})

		pool, _, ok := integrations.OutsideTestPool(mm, models.MySQL)
		if !ok {
			t.Fatal("OutsideTestPool(MySQL) ok=false in lax mode")
		}
		assertContainsMock(t, "lax OutsideTestPool(MySQL)", pool, "p1-lax")
		if !mm.DeleteFilteredMock(*p1) {
			t.Fatal("lax mode DeleteFilteredMock(p1-lax) refused; want served as in the released version")
		}
	})

	t.Run("set2_boundary_pending_does_not_inherit_set1_schedule", func(t *testing.T) {
		p0 := startAgainMock("s1-p0", models.MySQL, 100*time.Millisecond, models.LifetimePerTest, nil)
		s2Later := startAgainMock("s2-later", models.MySQL, 1700*time.Millisecond, models.LifetimePerTest, nil)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		// Set 1 with windows starting at +1s.
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "s1-t1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
		})
		mm.SetMocksWithWindow([]*models.Mock{p0}, nil, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, []string{"s1-p0"})

		// Set 2 resets (boundaryPending=true) with NO recorded windows, calling
		// ServeExactPool before SetMocksWithWindow.
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.ServeExactPool(models.PoolKeyNone, []string{"s2-later"})
		mm.SetMocksWithWindow([]*models.Mock{s2Later}, nil, models.BaseTime, time.Now())

		pool, _, ok := integrations.OutsideTestPool(mm, models.MySQL)
		if !ok {
			t.Fatal("Set 2 OutsideTestPool(MySQL) ok=false")
		}
		assertContainsMock(t, "Set 2 windowless OutsideTestPool", pool, "s2-later")
	})

	t.Run("held_scope_background_and_consume_stay_pinned_across_test1_open", func(t *testing.T) {
		p0 := startAgainMock("p0-bg", models.MySQL, 100*time.Millisecond, models.LifetimePerTest, nil)
		p1 := startAgainMock("p1-bg", models.MySQL, 1700*time.Millisecond, models.LifetimePerTest, nil)
		t1 := startAgainMock("t1-own", models.MySQL, 1200*time.Millisecond, models.LifetimePerTest, nil)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
		})
		mm.SeedBackgroundRecordings([]models.BackgroundRecording{
			{Mock: p0, Startup: true},
			{Mock: p1, Startup: true},
		})
		mm.SetMocksWithWindow([]*models.Mock{p0, t1, p1}, nil, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, []string{"p0-bg", "p1-bg"})

		call := integrations.MarkCallRound(mm)
		held, _ := integrations.HoldToRound(mm, call)

		// Open Test 1 while held call is still in flight.
		mm.ServeExactTest("test-1", []*models.Mock{t1})

		// Pinned heldScope must STILL hide p1-bg in BackgroundRecordingsIn and
		// refuse p1-bg consume even though active view is now test-1.
		bg := integrations.BackgroundRecordingsAt(held, call, models.MySQL)
		for _, r := range bg {
			if r.Mock != nil && r.Mock.Name == "p1-bg" {
				t.Fatal("heldScope.BackgroundRecordingsIn leaked p1-bg after test-1 opened")
			}
		}
		if held.DeleteFilteredMock(*p1) {
			t.Fatal("heldScope.DeleteFilteredMock(p1-bg) succeeded after test-1 opened; want pinned refusal")
		}
	})

	t.Run("mock_replay_non_empty_pool_key_keeps_single_consume_and_visibility", func(t *testing.T) {
		r1 := startAgainHTTPMock("mr-r1", http.MethodGet, "/item", "", `{"ok":1}`, 100*time.Millisecond, nil)
		r2 := startAgainHTTPMock("mr-r2", http.MethodGet, "/item", "", `{"ok":2}`, 1700*time.Millisecond, nil)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRunPlaceWindows([]models.TestWindow{
			{TestCase: "t1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
		})
		mm.SetMocksWithWindow([]*models.Mock{r1, r2}, nil, models.BaseTime, time.Now())
		mm.ServeExactPool("svc-key", []string{"mr-r1", "mr-r2"})

		pool, _, ok := integrations.OutsideTestPool(mm, models.HTTP)
		if !ok {
			t.Fatal("mock replay OutsideTestPool ok=false")
		}
		assertContainsMock(t, "mock replay OutsideTestPool", pool, "mr-r2")
		if !mm.DeleteFilteredMock(*r1) {
			t.Fatal("mock replay first DeleteFilteredMock(mr-r1) failed")
		}
		if mm.DeleteFilteredMock(*r1) {
			t.Fatal("mock replay second DeleteFilteredMock(mr-r1) succeeded; want single-consume")
		}
	})

	t.Run("range_recorded_set_filters_later_pause_at_start_while_requests_only_stays_complete", func(t *testing.T) {
		p0 := startAgainHTTPMock("rrs-p0", http.MethodGet, "/cfg", "", `{"v":0}`, 100*time.Millisecond, nil)
		t1 := startAgainHTTPMock("rrs-t1", http.MethodGet, "/cfg", "", `{"v":1}`, 1200*time.Millisecond, nil)
		p1 := startAgainHTTPMock("rrs-p1", http.MethodGet, "/cfg", "", `{"v":2}`, 1700*time.Millisecond, nil)
		diskP1 := startAgainHTTPMock("rrs-disk-p1", http.MethodGet, "/cfg", "", `{"v":3}`, 1800*time.Millisecond, nil)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
		})
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.HTTP {
				return nil
			}
			for _, mk := range []*models.Mock{p0, t1, p1, diskP1} {
				cur := mk
				if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{p0, t1, p1}, nil, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, []string{"rrs-p0", "rrs-p1", "rrs-disk-p1"})

		call := integrations.MarkCallRound(mm)
		held, _ := integrations.HoldToRound(mm, call)

		// Serving RangeRecordedSet at app start hides t1, p1, and disk-p1,
		// and reports whole=false so set-wide indexes never cache a partial set.
		var servingGot []string
		whole, err := integrations.RangeRecordedSet(held, models.HTTP, func(_ string, load func() (*models.Mock, error)) bool {
			mk, lerr := load()
			if lerr == nil && mk != nil {
				servingGot = append(servingGot, mk.Name)
			}
			return true
		})
		if whole || err != nil {
			t.Fatalf("RangeRecordedSet(held): whole=%v err=%v (want whole=false)", whole, err)
		}
		if len(servingGot) != 1 || servingGot[0] != "rrs-p0" {
			t.Fatalf("RangeRecordedSet(held) at app start = %v; want [rrs-p0]", servingGot)
		}

		// Request-only RangeRecordedSetRequestsOnly also hides later-pause recordings
		// at app start and reports whole=false.
		var reqOnlyGot []string
		wholeReq, errReq := integrations.RangeRecordedSetRequestsOnly(held, models.HTTP, func(_ string, load func() (*models.Mock, error)) bool {
			mk, lerr := load()
			if lerr == nil && mk != nil {
				reqOnlyGot = append(reqOnlyGot, mk.Name)
			}
			return true
		})
		if wholeReq || errReq != nil {
			t.Fatalf("RangeRecordedSetRequestsOnly(held): whole=%v err=%v (want whole=false)", wholeReq, errReq)
		}
		if len(reqOnlyGot) != 1 || reqOnlyGot[0] != "rrs-p0" {
			t.Fatalf("RangeRecordedSetRequestsOnly(held) at app start = %v; want [rrs-p0]", reqOnlyGot)
		}

		// Once Test 1 opens, RangeRecordedSet on mm sees all 4 again with whole=true,
		// while the pinned heldScope stays filtered to Pause 0 with whole=false.
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		var openGot []string
		wholeOpen, errOpen := integrations.RangeRecordedSet(mm, models.HTTP, func(_ string, load func() (*models.Mock, error)) bool {
			mk, lerr := load()
			if lerr == nil && mk != nil {
				openGot = append(openGot, mk.Name)
			}
			return true
		})
		if !wholeOpen || errOpen != nil || len(openGot) != 4 {
			t.Fatalf("RangeRecordedSet(mm) after test-1 opened: whole=%v err=%v got=%v; want whole=true and all 4 mocks", wholeOpen, errOpen, openGot)
		}
		var stillPinned []string
		_, _ = integrations.RangeRecordedSet(held, models.HTTP, func(_ string, load func() (*models.Mock, error)) bool {
			mk, lerr := load()
			if lerr == nil && mk != nil {
				stillPinned = append(stillPinned, mk.Name)
			}
			return true
		})
		if len(stillPinned) != 1 || stillPinned[0] != "rrs-p0" {
			t.Fatalf("pinned held.RangeRecordedSet after test-1 opened = %v; want [rrs-p0]", stillPinned)
		}
	})
}

// TestAppStartRefusalListMatrix_NewUUIDMovedTimeAndExtraCall verifies every
// added app-start refusal/filter path against ordinary non-equal replay calls
// (new UUID, moved wall clock +24h, and one call more than recorded) across all
// three replay phases (at app start, in an open test, and between tests).
func TestAppStartRefusalListMatrix_NewUUIDMovedTimeAndExtraCall(t *testing.T) {
	recClock := exactT0
	movedClock := exactT0.Add(24 * time.Hour)
	recDate := recClock.UTC().Format("2006-01-02")
	movedDate := movedClock.UTC().Format("2006-01-02")

	p0UUID := startAgainHTTPMock("p0-uuid", http.MethodGet, "/items?req=11111111-1111-4111-8111-111111111111", "", `{"phase":"p0-uuid"}`, 100*time.Millisecond, nil)
	p0Date := startAgainHTTPMock("p0-date", http.MethodGet, "/reports?date="+recDate, "", `{"phase":"p0-date"}`, 120*time.Millisecond, nil)
	t1UUID := startAgainHTTPMock("t1-uuid", http.MethodGet, "/items?req=22222222-2222-4222-8222-222222222222", "", `{"phase":"t1-uuid"}`, 1100*time.Millisecond, nil)
	t1Date := startAgainHTTPMock("t1-date", http.MethodGet, "/reports?date="+recDate, "", `{"phase":"t1-date"}`, 1120*time.Millisecond, nil)
	p1UUID := startAgainHTTPMock("p1-uuid", http.MethodGet, "/items?req=33333333-3333-4333-8333-333333333333", "", `{"phase":"p1-uuid"}`, 1700*time.Millisecond, nil)
	p1Date := startAgainHTTPMock("p1-date", http.MethodGet, "/reports?date="+recDate, "", `{"phase":"p1-date"}`, 1720*time.Millisecond, nil)

	all := []*models.Mock{p0UUID, p0Date, t1UUID, t1Date, p1UUID, p1Date}
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return movedClock, true })
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
	})
	mm.SetPoolNames([]string{"p0-uuid", "p0-date", "p1-uuid", "p1-date"})
	mm.SetMocksWithWindow(all, nil, models.BaseTime, exactT0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{"p0-uuid", "p0-date", "p1-uuid", "p1-date"})
	h := httpint.New(zap.NewNop())

	// Phase 1 (app start): new UUID, moved date, and one extra call all answer
	// from Pause 0 without leaking Test 1 or Pause 1.
	st, body := sendStartAgainHTTP(t, h, mm, http.MethodGet, "/items?req=aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "")
	if st != http.StatusOK || body != `{"phase":"p0-uuid"}` {
		t.Fatalf("app-start new UUID: got (%d, %q), want (200, p0-uuid)", st, body)
	}
	st, body = sendStartAgainHTTP(t, h, mm, http.MethodGet, "/items?req=bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "")
	if st != http.StatusOK || body != `{"phase":"p0-uuid"}` {
		t.Fatalf("app-start extra new-UUID read: got (%d, %q), want (200, p0-uuid)", st, body)
	}
	st, body = sendStartAgainHTTP(t, h, mm, http.MethodGet, "/reports?date="+movedDate, "")
	if st != http.StatusOK || body != `{"phase":"p0-date"}` {
		t.Fatalf("app-start moved date: got (%d, %q), want (200, p0-date)", st, body)
	}
	st, body = sendStartAgainHTTP(t, h, mm, http.MethodGet, "/reports?date="+movedDate, "")
	if st != http.StatusOK || body != `{"phase":"p0-date"}` {
		t.Fatalf("app-start extra moved-date read: got (%d, %q), want (200, p0-date)", st, body)
	}

	// Phase 2 (open test-1): atAppStart is false; test-1's own UUID & moved-date
	// recordings answer cleanly without interference from app-start filtering.
	mm.ServeExactTest("test-1", []*models.Mock{t1UUID, t1Date})
	st, body = sendStartAgainHTTP(t, h, mm, http.MethodGet, "/items?req=cccccccc-cccc-4ccc-8ccc-cccccccccccc", "")
	if st != http.StatusOK || body != `{"phase":"t1-uuid"}` {
		t.Fatalf("open test-1 new UUID: got (%d, %q), want (200, t1-uuid)", st, body)
	}
	st, body = sendStartAgainHTTP(t, h, mm, http.MethodGet, "/reports?date="+movedDate, "")
	if st != http.StatusOK || body != `{"phase":"t1-date"}` {
		t.Fatalf("open test-1 moved date: got (%d, %q), want (200, t1-date)", st, body)
	}
	mm.ReleaseExactTest("test-1", time.Now())

	// Phase 3 (between tests, Pause 1): atAppStart is false; Pause 1's UUID &
	// moved-date recordings become visible and answer cleanly.
	mm.ServeExactPool(models.PoolKeyNone, []string{"p0-uuid", "p0-date", "p1-uuid", "p1-date"})
	st, body = sendStartAgainHTTP(t, h, mm, http.MethodGet, "/items?req=dddddddd-dddd-4ddd-8ddd-dddddddddddd", "")
	if st != http.StatusOK || body != `{"phase":"p1-uuid"}` {
		t.Fatalf("between-tests Pause 1 new UUID: got (%d, %q), want (200, p1-uuid)", st, body)
	}
	st, body = sendStartAgainHTTP(t, h, mm, http.MethodGet, "/reports?date="+movedDate, "")
	if st != http.StatusOK || body != `{"phase":"p1-date"}` {
		t.Fatalf("between-tests Pause 1 moved date: got (%d, %q), want (200, p1-date)", st, body)
	}
}

// BenchmarkAppStart100kPoolReads measures app-start OutsideTestPool wall time
// and allocations over a 100,000-recording set across 1,000 start reads for
// both per-test and session-lifetime pools (bar 3 / 1.10x proof vs base).
func BenchmarkAppStart100kPoolReads(b *testing.B) {
	for _, tc := range []struct {
		name     string
		lifetime models.Lifetime
	}{
		{"per_test_100k", models.LifetimePerTest},
		{"session_100k", models.LifetimeSession},
	} {
		b.Run(tc.name, func(b *testing.B) {
			const total = 100_000
			const p0Count = 1_000
			mocks := make([]*models.Mock, total)
			names := make([]string, total)
			for i := 0; i < total; i++ {
				off := 100*time.Millisecond + time.Duration(i)*time.Microsecond
				if i >= p0Count {
					off = 2*time.Second + time.Duration(i)*time.Microsecond
				}
				name := fmt.Sprintf("m-%06d", i)
				names[i] = name
				mocks[i] = startAgainMock(name, models.MySQL, off, tc.lifetime, nil)
			}

			mm := NewMockManager(nil, nil, zap.NewNop())
			b.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SeedStartupCutoff(exactT0.Add(time.Second))
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
			})
			if tc.lifetime == models.LifetimeSession {
				mm.SetMocksWithWindow(nil, mocks, models.BaseTime, time.Now())
			} else {
				mm.SetMocksWithWindow(mocks, nil, models.BaseTime, time.Now())
			}
			mm.ServeExactPool(models.PoolKeyNone, names)

			// Warm up sharedShown cache once, then measure 1,000 start reads per iter.
			if _, _, ok := integrations.OutsideTestPool(mm, models.MySQL); !ok {
				b.Fatal("warmup OutsideTestPool failed")
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for k := 0; k < 1000; k++ {
					pool, _, ok := integrations.OutsideTestPool(mm, models.MySQL)
					if !ok || len(pool) == 0 {
						b.Fatalf("OutsideTestPool failed at k=%d len=%d", k, len(pool))
					}
				}
			}
		})
	}
}
