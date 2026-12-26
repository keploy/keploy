package proxy

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	connphase "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/conn"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

type mysqlTwoProcFake struct {
	parent  map[uint32]uint32
	birth   map[uint32]time.Time
	program map[uint32]string
}

func (f *mysqlTwoProcFake) Parent(pid uint32) (uint32, bool) {
	p, ok := f.parent[pid]
	return p, ok
}

func (f *mysqlTwoProcFake) Birth(pid uint32) (time.Time, bool) {
	b, ok := f.birth[pid]
	return b, ok
}

func (f *mysqlTwoProcFake) Program(pid uint32) string {
	return f.program[pid]
}

func (f *mysqlTwoProcFake) spawn(pid, ppid uint32, born time.Time, prog string) {
	f.parent[pid] = ppid
	f.birth[pid] = born
	f.program[pid] = prog
}

func mysqlWireSendPacket(t *testing.T, c net.Conn, seq uint8, payload []byte) {
	t.Helper()
	hdr := [4]byte{byte(len(payload)), byte(len(payload) >> 8), byte(len(payload) >> 16), seq}
	if _, err := c.Write(append(hdr[:], payload...)); err != nil {
		t.Fatalf("write mysql packet: %v", err)
	}
}

func mysqlWireReadPacket(t *testing.T, c net.Conn) []byte {
	t.Helper()
	var hdr [4]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		t.Fatalf("read mysql header: %v", err)
	}
	n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
	buf := make([]byte, n)
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatalf("read mysql payload (%d bytes): %v", n, err)
	}
	return buf
}

func mysqlWireHandshakeMock(name string, at time.Time) *models.Mock {
	caps := uint32(mysql.CLIENT_PROTOCOL_41 | mysql.CLIENT_SECURE_CONNECTION | mysql.CLIENT_PLUGIN_AUTH)
	hsV10 := &mysql.HandshakeV10Packet{
		ProtocolVersion: 10,
		ServerVersion:   "8.0.36",
		ConnectionID:    1,
		AuthPluginData:  []byte("12345678901234567890"),
		CapabilityFlags: caps,
		CharacterSet:    0x21,
		StatusFlags:     0x0002,
		AuthPluginName:  "mysql_native_password",
	}
	hr41 := &mysql.HandshakeResponse41Packet{
		CapabilityFlags: caps,
		MaxPacketSize:   16777216,
		CharacterSet:    0x21,
		Username:        "app",
		AuthResponse:    []byte{0x01, 0x02},
		AuthPluginName:  "mysql_native_password",
	}
	m := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "config", "connID": "c1", "destAddr": "127.0.0.1:3306"},
			MySQLRequests: []mysql.Request{
				{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: "HandshakeResponse41"}, Message: hr41}},
			},
			MySQLResponses: []mysql.Response{
				{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "HandshakeV10"}, Message: hsV10}},
				{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 2}, Type: "OK"}, Message: &mysql.OKPacket{Header: 0x00, StatusFlags: 0x0002}}},
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
	}
	m.TestModeInfo.Lifetime = models.LifetimeSession
	m.TestModeInfo.IsFiltered = false
	return m
}

func mysqlWireQueryMock(name, sqlText, info string, at time.Time) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "connID": "c1", "destAddr": "127.0.0.1:3306"},
			MySQLRequests: []mysql.Request{
				{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1), SequenceID: 0}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: sqlText},
				}},
			},
			MySQLResponses: []mysql.Response{
				{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: "OK"},
					Message: &mysql.OKPacket{Header: 0x00, AffectedRows: 1, StatusFlags: 0x0002, Info: info},
				}},
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
	}
	m.TestModeInfo.Lifetime = models.LifetimeSession
	m.TestModeInfo.IsFiltered = false
	return m
}

// TestMySQL_RealMockManager_TwoProcessesMockReplayNoMix verifies per-process
// `keploy mock replay` isolation through the real MockManager, real
// starts.Default SetTable (Boots svc1#1 & svc2#1 + Runner), real scopedMockDb
// views, and real wire-level replayer.Replay:
//   - Both orders (svc1 then svc2, and svc2 then svc1),
//   - Same SQL query returning different answers per process,
//   - Repeated call on the same process,
//   - Test runner calling first before either service.
type mysqlNonKeptRevView struct {
	integrations.MockMemDb
	rev uint64
}

func (v *mysqlNonKeptRevView) OutsidePoolRevision(models.Kind) uint64 { return v.rev }

func (v *mysqlNonKeptRevView) OutsideTestPool(kind models.Kind) ([]*models.Mock, []*models.Mock, bool) {
	return integrations.OutsideTestPool(v.MockMemDb, kind)
}

func (v *mysqlNonKeptRevView) IsOutsideTest() bool { return integrations.IsOutsideTest(v.MockMemDb) }

func (v *mysqlNonKeptRevView) ExactServing() bool { return integrations.ExactServing(v.MockMemDb) }

func (v *mysqlNonKeptRevView) ExactMatchingArmed() bool {
	return integrations.ExactMatching(v.MockMemDb)
}

func (v *mysqlNonKeptRevView) HoldToRound(call integrations.CallRound) (integrations.MockMemDb, func() bool) {
	held, moved := integrations.HoldToRound(v.MockMemDb, call)
	return &mysqlNonKeptRevView{MockMemDb: held, rev: v.rev}, moved
}

func (v *mysqlNonKeptRevView) MarkCallRound() integrations.CallRound {
	return integrations.MarkCallRound(v.MockMemDb)
}

func TestMySQL_RealMockManager_TwoProcessesMockReplayNoMix(t *testing.T) {
	const (
		sharedSQL = "SELECT val FROM boot_cfg WHERE k = 'service'"
		runnerSQL = "SELECT val FROM boot_cfg WHERE k = 'runner'"
	)
	base := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)

	runQuery := func(t *testing.T, db integrations.MockMemDb, connID string, queries []string) []string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ctx = context.WithValue(ctx, models.ClientConnectionIDKey, connID)

		app, agentEnd := net.Pipe()
		defer func() { _ = app.Close(); _ = agentEnd.Close() }()
		done := make(chan error, 1)
		go func() {
			done <- replayer.Replay(ctx, zap.NewNop(), agentEnd, &models.ConditionalDstCfg{Addr: "127.0.0.1:3306"}, db, models.OutgoingOptions{})
			_ = agentEnd.Close()
		}()

		// 1. Handshake
		if g := mysqlWireReadPacket(t, app); len(g) == 0 || g[0] != mysql.HandshakeV10 {
			t.Fatalf("expected HandshakeV10, got %x", g)
		}
		caps := uint32(mysql.CLIENT_PROTOCOL_41 | mysql.CLIENT_SECURE_CONNECTION | mysql.CLIENT_PLUGIN_AUTH)
		hr41 := &mysql.HandshakeResponse41Packet{
			CapabilityFlags: caps,
			MaxPacketSize:   16777216,
			CharacterSet:    0x21,
			Username:        "app",
			AuthResponse:    []byte{0x01, 0x02},
			AuthPluginName:  "mysql_native_password",
		}
		payload, err := connphase.EncodeHandshakeResponse41(ctx, zap.NewNop(), hr41)
		if err != nil {
			t.Fatalf("encode hr41: %v", err)
		}
		mysqlWireSendPacket(t, app, 1, payload)
		if okPkt := mysqlWireReadPacket(t, app); len(okPkt) == 0 || okPkt[0] != 0x00 {
			t.Fatalf("expected handshake OK, got %x", okPkt)
		}

		// 2. Queries
		var infos []string
		for _, q := range queries {
			reqPayload := append([]byte{mysql.COM_QUERY}, []byte(q)...)
			mysqlWireSendPacket(t, app, 0, reqPayload)
			pkt := mysqlWireReadPacket(t, app)
			if len(pkt) < 7 || pkt[0] != 0x00 {
				t.Fatalf("expected OK packet for %q, got %x", q, pkt)
			}
			// OK packet layout: [0x00][affected=1][last_insert=0][status:2][warnings:2][info...]
			_ = binary.LittleEndian.Uint16(pkt[3:5])
			infos = append(infos, string(pkt[7:]))
		}

		// 3. COM_QUIT
		mysqlWireSendPacket(t, app, 0, []byte{mysql.COM_QUIT})
		_ = app.Close()
		<-done
		return infos
	}

	for _, order := range []string{"svc1_then_svc2", "svc2_then_svc1", "runner_then_svc1_then_svc2", "distinct_non_kept_revs_both_orders"} {
		t.Run(order, func(t *testing.T) {
			fake := &mysqlTwoProcFake{
				parent:  map[uint32]uint32{},
				birth:   map[uint32]time.Time{},
				program: map[uint32]string{},
			}
			prevDefault := starts.Default
			starts.Default = starts.New(fake, 0)
			t.Cleanup(func() { starts.Default = prevDefault })

			const (
				runnerPID uint32 = 100
				svc1PID   uint32 = 101
				svc2PID   uint32 = 102
			)
			fake.spawn(runnerPID, 1, base, "suite.test")
			starts.Default.SetTable("/suite", map[string]models.SetTable{
				"e2e/main": {
					Boots: map[string][]string{
						"svc1#1": {"boot-svc1"},
						"svc2#1": {"boot-svc2"},
					},
					Runner: []string{"boot-runner"},
				},
			})
			starts.Default.Begin(runnerPID, "e2e/main", "/suite/e2e/main", true, base.Add(10*time.Millisecond))
			fake.spawn(svc1PID, runnerPID, base.Add(20*time.Millisecond), "svc1")
			fake.spawn(svc2PID, runnerPID, base.Add(30*time.Millisecond), "svc2")

			mm := NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			hs := mysqlWireHandshakeMock("hs-shared", base)
			mRunner := mysqlWireQueryMock("boot-runner", runnerSQL, "resp-runner", base.Add(time.Millisecond))
			mSvc1 := mysqlWireQueryMock("boot-svc1", sharedSQL, "resp-svc1", base.Add(2*time.Millisecond))
			mSvc2 := mysqlWireQueryMock("boot-svc2", sharedSQL, "resp-svc2", base.Add(3*time.Millisecond))
			mm.SetMocksWithWindow(nil, []*models.Mock{hs, mRunner, mSvc1, mSvc2}, models.BaseTime, base.Add(time.Hour))
			mm.SetExactMatching(true)

			runnerDB := &scopedMockDb{MockMemDb: mm, pid: runnerPID, live: true}
			svc1DB := &scopedMockDb{MockMemDb: mm, pid: svc1PID, live: true}
			svc2DB := &scopedMockDb{MockMemDb: mm, pid: svc2PID, live: true}

			assertGot := func(label string, db integrations.MockMemDb, query, want string) {
				// Run 2 identical calls (initial + repeat) to verify keeping-door repeat stays isolated per process.
				got := runQuery(t, db, label, []string{query, query})
				for i, g := range got {
					if !strings.Contains(g, want) {
						t.Fatalf("%s (%s) call %d got %q, want %q", order, label, i+1, g, want)
					}
				}
			}

			switch order {
			case "svc1_then_svc2":
				assertGot("svc1", svc1DB, sharedSQL, "resp-svc1")
				assertGot("svc2", svc2DB, sharedSQL, "resp-svc2")
			case "svc2_then_svc1":
				assertGot("svc2", svc2DB, sharedSQL, "resp-svc2")
				assertGot("svc1", svc1DB, sharedSQL, "resp-svc1")
			case "runner_then_svc1_then_svc2":
				assertGot("runner", runnerDB, runnerSQL, "resp-runner")
				assertGot("svc1", svc1DB, sharedSQL, "resp-svc1")
				assertGot("svc2", svc2DB, sharedSQL, "resp-svc2")
			case "distinct_non_kept_revs_both_orders":
				// Distinct non-kept ElsewhereGeneration values per view must
				// also bypass caching and stay isolated.
				nk1 := &mysqlNonKeptRevView{MockMemDb: svc1DB, rev: integrations.ElsewhereGeneration + 100}
				nk2 := &mysqlNonKeptRevView{MockMemDb: svc2DB, rev: integrations.ElsewhereGeneration + 200}
				assertGot("nk-svc1", nk1, sharedSQL, "resp-svc1")
				assertGot("nk-svc2", nk2, sharedSQL, "resp-svc2")
				assertGot("nk-svc2-again", nk2, sharedSQL, "resp-svc2")
				assertGot("nk-svc1-again", nk1, sharedSQL, "resp-svc1")
			}
		})
	}
}

// TestMySQL_RealMockManager_OutsidePoolNoIndexKeptOrder12333 verifies that
// when no outside-pool snapshot index is kept (rev == 0, non-kept generation
// rev == ElsewhereGeneration+42 over ServeExactPool, or scoped `keploy mock
// replay` where ExactServing is false), the MySQL replayer preserves the exact
// order returned by OutsideTestPool instead of re-sorting by ReqTimestampMock.
// With 3 recordings for the same read query and 5 consecutive reads:
//   - ServeExactPool with rev==0 or non-kept generation returns 1, 2, 3, 3, 3.
//   - Scoped mock replay advances past 1 through 1, 2, 3 matching OutsideTestPool.
func TestMySQL_RealMockManager_OutsidePoolNoIndexKeptOrder12333(t *testing.T) {
	const pollSQL = "SELECT status FROM jobs WHERE id = 1"
	base := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)

	runFiveReads := func(t *testing.T, db integrations.MockMemDb, connID string) []string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ctx = context.WithValue(ctx, models.ClientConnectionIDKey, connID)

		app, agentEnd := net.Pipe()
		defer func() { _ = app.Close(); _ = agentEnd.Close() }()
		done := make(chan error, 1)
		go func() {
			done <- replayer.Replay(ctx, zap.NewNop(), agentEnd, &models.ConditionalDstCfg{Addr: "127.0.0.1:3306"}, db, models.OutgoingOptions{})
			_ = agentEnd.Close()
		}()

		if g := mysqlWireReadPacket(t, app); len(g) == 0 || g[0] != mysql.HandshakeV10 {
			t.Fatalf("expected HandshakeV10, got %x", g)
		}
		caps := uint32(mysql.CLIENT_PROTOCOL_41 | mysql.CLIENT_SECURE_CONNECTION | mysql.CLIENT_PLUGIN_AUTH)
		hr41 := &mysql.HandshakeResponse41Packet{
			CapabilityFlags: caps,
			MaxPacketSize:   16777216,
			CharacterSet:    0x21,
			Username:        "app",
			AuthResponse:    []byte{0x01, 0x02},
			AuthPluginName:  "mysql_native_password",
		}
		payload, err := connphase.EncodeHandshakeResponse41(ctx, zap.NewNop(), hr41)
		if err != nil {
			t.Fatalf("encode hr41: %v", err)
		}
		mysqlWireSendPacket(t, app, 1, payload)
		if okPkt := mysqlWireReadPacket(t, app); len(okPkt) == 0 || okPkt[0] != 0x00 {
			t.Fatalf("expected handshake OK, got %x", okPkt)
		}

		var got []string
		for i := 0; i < 5; i++ {
			reqPayload := append([]byte{mysql.COM_QUERY}, []byte(pollSQL)...)
			mysqlWireSendPacket(t, app, 0, reqPayload)
			pkt := mysqlWireReadPacket(t, app)
			if len(pkt) < 7 || pkt[0] != 0x00 {
				t.Fatalf("read %d expected OK packet, got %x", i+1, pkt)
			}
			got = append(got, string(pkt[7:]))
		}
		mysqlWireSendPacket(t, app, 0, []byte{mysql.COM_QUIT})
		_ = app.Close()
		<-done
		return got
	}

	makeThreeMocks := func() []*models.Mock {
		hs := mysqlWireHandshakeMock("hs-poll", base)
		r1 := mysqlWireQueryMock("poll-1", pollSQL, "step-1", base.Add(1*time.Second))
		r2 := mysqlWireQueryMock("poll-2", pollSQL, "step-2", base.Add(2*time.Second))
		r3 := mysqlWireQueryMock("poll-3", pollSQL, "step-3", base.Add(3*time.Second))
		return []*models.Mock{hs, r1, r2, r3}
	}

	for _, tc := range []struct {
		name string
		rev  uint64
	}{
		{name: "exact_pool_rev_zero", rev: 0},
		{name: "exact_pool_non_kept_elsewhere_gen", rev: integrations.ElsewhereGeneration + 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mm := NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.ServeExactPool(models.PoolKeyNone, nil)
			mm.SetMocksWithWindow(nil, makeThreeMocks(), models.BaseTime, base.Add(time.Hour))
			mm.SetExactMatching(true)

			view := &mysqlNonKeptRevView{MockMemDb: mm, rev: tc.rev}
			got := runFiveReads(t, view, tc.name)
			want := []string{"step-1", "step-2", "step-3", "step-3", "step-3"}
			for i := range want {
				if !strings.Contains(got[i], want[i]) {
					t.Fatalf("%s: 5 reads got %v, want sequence %v", tc.name, got, want)
				}
			}
		})
	}

	t.Run("scoped_mock_replay_preserves_outside_pool_order_12333", func(t *testing.T) {
		fake := &mysqlTwoProcFake{
			parent:  map[uint32]uint32{},
			birth:   map[uint32]time.Time{},
			program: map[uint32]string{},
		}
		prevDefault := starts.Default
		starts.Default = starts.New(fake, 0)
		t.Cleanup(func() { starts.Default = prevDefault })

		const (
			runnerPID uint32 = 200
			svcPID    uint32 = 201
		)
		fake.spawn(runnerPID, 1, base, "suite.test")
		starts.Default.SetTable("/suite", map[string]models.SetTable{
			"e2e/poll": {
				Boots: map[string][]string{
					"svc#1": {"poll-1", "poll-2", "poll-3"},
				},
			},
		})
		starts.Default.Begin(runnerPID, "e2e/poll", "/suite/e2e/poll", true, base.Add(10*time.Millisecond))
		fake.spawn(svcPID, runnerPID, base.Add(20*time.Millisecond), "svc")

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, makeThreeMocks(), models.BaseTime, base.Add(time.Hour))
		mm.SetExactMatching(true)
		mm.SetScopedSuite(true)

		svcDB := &scopedMockDb{MockMemDb: mm, pid: svcPID, live: true}
		if integrations.ExactServing(svcDB) {
			t.Fatal("scopedMockDb must have ExactServing == false")
		}
		// Wrap svcDB to emit OutsideTestPool in unused-first then latest-used
		// order while preserving ReqTimestampMock (t1 < t2 < t3), verifying
		// that MySQL's uncached outside path never re-sorts by ReqTimestampMock.
		orderedView := &mysqlOrderedScopedView{
			MockMemDb: svcDB,
			state:     &mysqlOrderedScopedState{usedSeq: make(map[string]int)},
		}
		got := runFiveReads(t, orderedView, "scoped-poll")
		want := []string{"step-1", "step-2", "step-3", "step-3", "step-3"}
		for i := range want {
			if !strings.Contains(got[i], want[i]) {
				t.Fatalf("scoped_mock_replay: 5 reads got %v, want sequence %v", got, want)
			}
		}
	})
}

type mysqlOrderedScopedState struct {
	mu      sync.Mutex
	seq     int
	usedSeq map[string]int
}

// mysqlOrderedScopedView wraps a !ExactServing scopedMockDb and orders its
// OutsideTestPool result unused-first, then already-used newest-first (without
// altering ReqTimestampMock) to assert that MySQL preserves OutsideTestPool's
// order when no snapshot index is kept.
type mysqlOrderedScopedView struct {
	integrations.MockMemDb
	state *mysqlOrderedScopedState
}

func (v *mysqlOrderedScopedView) IsOutsideTest() bool { return integrations.IsOutsideTest(v.MockMemDb) }

func (v *mysqlOrderedScopedView) ExactServing() bool { return integrations.ExactServing(v.MockMemDb) }

func (v *mysqlOrderedScopedView) ExactMatchingArmed() bool {
	return integrations.ExactMatching(v.MockMemDb)
}

func (v *mysqlOrderedScopedView) OutsidePoolRevision(kind models.Kind) uint64 {
	rev, _ := integrations.OutsidePoolRevision(v.MockMemDb, kind)
	return rev
}

func (v *mysqlOrderedScopedView) UpdateUnFilteredMock(old *models.Mock, new *models.Mock) bool {
	ok := v.MockMemDb.UpdateUnFilteredMock(old, new)
	if ok && old != nil && old.Name != "" {
		v.state.mu.Lock()
		v.state.seq++
		v.state.usedSeq[old.Name] = v.state.seq
		v.state.mu.Unlock()
	}
	return ok
}

func (v *mysqlOrderedScopedView) OutsideTestPool(kind models.Kind) ([]*models.Mock, []*models.Mock, bool) {
	pool, ahead, ok := integrations.OutsideTestPool(v.MockMemDb, kind)
	if !ok || len(pool) < 2 {
		return pool, ahead, ok
	}
	v.state.mu.Lock()
	defer v.state.mu.Unlock()
	var unused, used []*models.Mock
	for _, m := range pool {
		if m != nil && v.state.usedSeq[m.Name] > 0 {
			used = append(used, m)
		} else {
			unused = append(unused, m)
		}
	}
	// Latest-used first among already-used recordings.
	for i := 1; i < len(used); i++ {
		for j := i; j > 0 && v.state.usedSeq[used[j].Name] > v.state.usedSeq[used[j-1].Name]; j-- {
			used[j], used[j-1] = used[j-1], used[j]
		}
	}
	out := make([]*models.Mock, 0, len(pool))
	out = append(out, unused...)
	out = append(out, used...)
	return out, ahead, true
}

func (v *mysqlOrderedScopedView) HoldToRound(call integrations.CallRound) (integrations.MockMemDb, func() bool) {
	held, moved := integrations.HoldToRound(v.MockMemDb, call)
	return &mysqlOrderedScopedView{MockMemDb: held, state: v.state}, moved
}

func (v *mysqlOrderedScopedView) MarkCallRound() integrations.CallRound {
	return integrations.MarkCallRound(v.MockMemDb)
}

// TestMySQL_LiveScopedMockDb_TwoTestsOneConnection_NoCrossTestLeak proves that
// when two tests run sequentially on ONE persistent MySQL connection through a
// real live *scopedMockDb (starts.Default.Begin/End, non-kept generation),
// per-test caches never leak test 1's answer into test 2, and a test-2-only
// query is answered cleanly on the same connection.
func TestMySQL_LiveScopedMockDb_TwoTestsOneConnection_NoCrossTestLeak(t *testing.T) {
	const (
		sharedSQL = "SELECT val FROM items WHERE k = 'same'"
		onlyBSQL  = "SELECT val FROM items WHERE k = 'only-b'"
	)
	base := time.Date(2026, 12, 26, 8, 0, 0, 0, time.UTC)

	fake := &mysqlTwoProcFake{
		parent:  map[uint32]uint32{},
		birth:   map[uint32]time.Time{},
		program: map[uint32]string{},
	}
	prevDefault := starts.Default
	starts.Default = starts.New(fake, 0)
	t.Cleanup(func() { starts.Default = prevDefault })

	const workerPID uint32 = 201
	fake.spawn(workerPID, 1, base, "worker.test")
	starts.Default.SetTable("/suite", map[string]models.SetTable{
		"pkg/testA": {Runner: []string{"m-testA-shared"}},
		"pkg/testB": {Runner: []string{"m-testB-shared", "m-testB-only"}},
	})

	mm := NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	hs := mysqlWireHandshakeMock("hs-scoped-conn", base)
	mA := mysqlWireQueryMock("m-testA-shared", sharedSQL, "ans-testA", base.Add(1*time.Millisecond))
	mB := mysqlWireQueryMock("m-testB-shared", sharedSQL, "ans-testB", base.Add(2*time.Millisecond))
	mBOnly := mysqlWireQueryMock("m-testB-only", onlyBSQL, "ans-onlyB", base.Add(3*time.Millisecond))
	mm.SetMocksWithWindow(nil, []*models.Mock{hs, mA, mB, mBOnly}, models.BaseTime, base.Add(time.Hour))
	mm.SetExactMatching(true)
	mm.SetMockReplaySession(true)

	liveDB := &scopedMockDb{MockMemDb: mm, pid: workerPID, live: true}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "one-conn-two-tests")

	app, agentEnd := net.Pipe()
	defer func() { _ = app.Close(); _ = agentEnd.Close() }()
	done := make(chan error, 1)
	go func() {
		done <- replayer.Replay(ctx, zap.NewNop(), agentEnd, &models.ConditionalDstCfg{Addr: "127.0.0.1:3306"}, liveDB, models.OutgoingOptions{})
		_ = agentEnd.Close()
	}()

	// Handshake once on the persistent connection.
	if g := mysqlWireReadPacket(t, app); len(g) == 0 || g[0] != mysql.HandshakeV10 {
		t.Fatalf("expected HandshakeV10, got %x", g)
	}
	caps := uint32(mysql.CLIENT_PROTOCOL_41 | mysql.CLIENT_SECURE_CONNECTION | mysql.CLIENT_PLUGIN_AUTH)
	hr41 := &mysql.HandshakeResponse41Packet{
		CapabilityFlags: caps,
		MaxPacketSize:   16777216,
		CharacterSet:    0x21,
		Username:        "app",
		AuthResponse:    []byte{0x01, 0x02},
		AuthPluginName:  "mysql_native_password",
	}
	payload, err := connphase.EncodeHandshakeResponse41(ctx, zap.NewNop(), hr41)
	if err != nil {
		t.Fatalf("encode hr41: %v", err)
	}
	mysqlWireSendPacket(t, app, 1, payload)
	if okPkt := mysqlWireReadPacket(t, app); len(okPkt) == 0 || okPkt[0] != 0x00 {
		t.Fatalf("expected handshake OK, got %x", okPkt)
	}

	sendQuery := func(q string) string {
		t.Helper()
		mysqlWireSendPacket(t, app, 0, append([]byte{mysql.COM_QUERY}, []byte(q)...))
		pkt := mysqlWireReadPacket(t, app)
		if len(pkt) < 7 || pkt[0] != 0x00 {
			t.Fatalf("expected OK packet for %q, got %x", q, pkt)
		}
		return string(pkt[7:])
	}

	// Test A on the persistent connection.
	starts.Default.Begin(workerPID, "pkg/testA", "/suite/pkg/testA", true, base.Add(10*time.Millisecond))
	if got := sendQuery(sharedSQL); !strings.Contains(got, "ans-testA") {
		t.Fatalf("testA shared query got %q, want ans-testA", got)
	}
	starts.Default.End(workerPID, "pkg/testA", true, base.Add(15*time.Millisecond))

	// Test B on the SAME persistent connection: must get ans-testB (never cached ans-testA) + ans-onlyB.
	starts.Default.Begin(workerPID, "pkg/testB", "/suite/pkg/testB", true, base.Add(20*time.Millisecond))
	if got := sendQuery(sharedSQL); !strings.Contains(got, "ans-testB") {
		t.Fatalf("testB shared query got %q, want ans-testB (cross-test leak!)", got)
	}
	if got := sendQuery(onlyBSQL); !strings.Contains(got, "ans-onlyB") {
		t.Fatalf("testB only-B query got %q, want ans-onlyB", got)
	}
	starts.Default.End(workerPID, "pkg/testB", true, base.Add(25*time.Millisecond))

	mysqlWireSendPacket(t, app, 0, []byte{mysql.COM_QUIT})
	_ = app.Close()
	<-done
}
