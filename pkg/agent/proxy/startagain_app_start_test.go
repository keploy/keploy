package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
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
// start — and that once test-1 ends, Pause 1 recordings become visible cleanly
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
// refuses just like v3.13.23.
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
		t.Fatal("call 2 DeleteFilteredMock(p0-mysql-write) succeeded; want refuse as in v3.13.23")
	}
}

// TestAppStartSessionLifetimeStartAgainAndStartOnlyLater verifies that
// session-lifetime recordings (such as Generic TCP, SQL Server, Pulsar, and
// legacy HTTP) remain visible at app start for startonlylater parity with
// v3.13.23 while OutsideTestPool strictly orders Pause 0 (both unused and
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

	// startonlylater: session-lifetime only-p1-sess and t1-sess remain visible just like v3.13.23.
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

// TestAppStartPreservesReleased31323StartupAnswers verifies that hiding later-pause
// per-test recordings at app start never drops any startup answer that v3.13.23 gives:
// protocol-phase/config/connection mocks, declared sessionCalls, untimed legacy
// mocks, Pause 0 mocks, and sets with no recorded window schedule all stay visible.
func TestAppStartPreservesReleased31323StartupAnswers(t *testing.T) {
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
