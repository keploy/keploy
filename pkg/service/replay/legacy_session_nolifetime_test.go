package replay

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	mysqlReplayer "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	mysqlConnPhase "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/conn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func makeUntaggedLegacyHTTPPostMock(name, host, path, reqBody, respBody string, reqAt, resAt time.Time, noiseBodyID bool) *models.Mock {
	m := makeTimedPOSTMock(name, host, path, reqBody, respBody, reqAt, resAt)
	m.Spec.Metadata = map[string]string{
		"type":      models.HTTPClient,
		"operation": "POST",
	}
	if noiseBodyID {
		m.Spec.ReqBodyNoise = map[string][]string{"body.id": {}}
	}
	m.TestModeInfo.IsFiltered = false
	m.TestModeInfo.LifetimeDerived = false
	m.TestModeInfo.Lifetime = 0
	m.DeriveLifetime()
	return m
}

func makeUntaggedLegacyHTTPGetMock(name, host, path, respBody string, reqAt, resAt time.Time) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      models.HTTPClient,
				"operation": "GET",
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("GET"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://" + host + path,
				Header: map[string]string{
					"Host": host,
				},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(respBody)),
				},
				Body: respBody,
			},
			ReqTimestampMock: reqAt,
			ResTimestampMock: resAt,
		},
	}
	m.DeriveLifetime()
	return m
}

type legacySplitMockDB struct {
	*prMockDB
	unfiltered []*models.Mock
}

func (m *legacySplitMockDB) GetUnFilteredMocks(context.Context, string, time.Time, time.Time, map[string]bool, map[string]bool) ([]*models.Mock, error) {
	return m.unfiltered, nil
}

// runLegacySessionScenario mirrors runInFlightScenario while routing mocks into
// filtered vs unfiltered by their derived lifetime, matching real mockdb load.
func runLegacySessionScenario(
	t *testing.T,
	proven string,
	cases []*models.TestCase,
	mocks []*models.Mock,
	mappingTests []models.MappedTestCase,
	mappingSource string,
	onAppReq func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string),
	onGapPool func(ctx context.Context, instr *inFlightExactInstr, gapIdx int),
) ([]models.TestResult, *inFlightExactInstr, *exactPlan) {
	t.Helper()
	t.Setenv(provenswitch.Env, proven)

	var instr *inFlightExactInstr
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code, body := onAppReq(r.Context(), instr, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()

	appHost := strings.TrimPrefix(srv.URL, "http://")
	for _, tc := range cases {
		u := tc.HTTPReq.URL
		if idx := strings.Index(u, "://"); idx >= 0 {
			rest := u[idx+3:]
			if slash := strings.Index(rest, "/"); slash >= 0 {
				tc.HTTPReq.URL = srv.URL + rest[slash:]
			}
		}
		tc.HTTPReq.Header["Host"] = appHost
	}

	var filtered, unfiltered []*models.Mock
	for _, mk := range mocks {
		if mk.TestModeInfo.Lifetime == models.LifetimeSession || mk.TestModeInfo.Lifetime == models.LifetimeConnection {
			unfiltered = append(unfiltered, mk)
		} else {
			filtered = append(filtered, mk)
		}
	}

	h := newTmplHarness(t, &tmplConf{}, cases, func(_ *config.Config) {})
	h.r.mockDB = &legacySplitMockDB{prMockDB: &prMockDB{filtered: filtered}, unfiltered: unfiltered}
	if mappingTests != nil {
		h.r.mappingDB = &shMappingDB{
			prMappingDB: &prMappingDB{},
			mapping: &models.Mapping{
				TestSetID: "test-set-0",
				Source:    mappingSource,
				TestCases: mappingTests,
			},
		}
	}

	instr = newInFlightExactInstr(h.r.instrumentation.(*prInstr), true)
	instr.cases = cases
	if onGapPool != nil {
		instr.onGapPool = func(ctx context.Context, gapIdx int, _ []string) {
			onGapPool(ctx, instr, gapIdx)
		}
	}
	h.r.instrumentation = instr
	h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, instr, false)}

	h.run(t)
	var out []models.TestResult
	for _, tc := range cases {
		out = append(out, h.result(t, tc.Name))
	}
	return out, instr, h.r.exact
}

// TestLegacyNoLifetimeLateHTTPAndMySQLCallsGetExactOwnAnswer verifies that
// pre-lifetime-tag recordings (no metadata.lifetime key, deriving
// LifetimeSession in default mode) answer late post-answer calls with their
// own exact recording -- whether the recording landed in the ended test's
// window, in a later unstarted test's window, in an unreached later gap, or
// when the late call arrives inside a later test -- while recordings stating
// metadata.lifetime and PostgreSQL recordings remain completely unchanged.
func TestLegacyNoLifetimeLateHTTPAndMySQLCallsGetExactOwnAnswer(t *testing.T) {
	base := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

	t.Run("http_real_parser_all_late_shapes_exact_own_answer", func(t *testing.T) {
		const upHost = "metrics.local"
		t1 := recordedHTTPTestCase("test-1", "app.local", "/do/1", `{"ok":1}`, at(0), at(100))
		t2 := recordedHTTPTestCase("test-2", "app.local", "/do/2", `{"ok":2}`, at(200), at(300))
		t3 := recordedHTTPTestCase("test-3", "app.local", "/do/3", `{"ok":3}`, at(400), at(500))
		t4 := recordedHTTPTestCase("test-4", "app.local", "/do/4", `{"ok":4}`, at(600), at(700))
		t5 := recordedHTTPTestCase("test-5", "app.local", "/do/5", `{"ok":5}`, at(800), at(900))

		// Each test's own synchronous GET plus late POST /metrics recordings
		// with body.id noise marks, placed across every late-call bucket:
		//   - id:1 recorded inside test-1 (ended-test trailing)
		//   - id:2 recorded inside test-3 (unstarted later test when test-2 ends)
		//   - id:3 recorded in gap after test-4 (unreached Place when test-3 ends)
		//   - id:4 recorded inside test-4 (late call fired while test-5 is open)
		mGet1 := makeUntaggedLegacyHTTPGetMock("get-1", upHost, "/item/1", `{"item":1}`, at(20), at(40))
		mGet2 := makeUntaggedLegacyHTTPGetMock("get-2", upHost, "/item/2", `{"item":2}`, at(220), at(240))
		mGet3 := makeUntaggedLegacyHTTPGetMock("get-3", upHost, "/item/3", `{"item":3}`, at(420), at(440))
		mGet4 := makeUntaggedLegacyHTTPGetMock("get-4", upHost, "/item/4", `{"item":4}`, at(620), at(640))
		mGet5 := makeUntaggedLegacyHTTPGetMock("get-5", upHost, "/item/5", `{"item":5}`, at(820), at(840))

		mLate1 := makeUntaggedLegacyHTTPPostMock("late-1", upHost, "/metrics", `{"id":1}`, `{"served":1}`, at(80), at(90), true)
		mLate2 := makeUntaggedLegacyHTTPPostMock("late-2", upHost, "/metrics", `{"id":2}`, `{"served":2}`, at(450), at(460), true)
		mLate3 := makeUntaggedLegacyHTTPPostMock("late-3", upHost, "/metrics", `{"id":3}`, `{"served":3}`, at(750), at(760), true)
		mLate4 := makeUntaggedLegacyHTTPPostMock("late-4", upHost, "/metrics", `{"id":4}`, `{"served":4}`, at(650), at(660), true)

		var mu sync.Mutex
		lastDone := 0
		gotBodies := map[int]string{}
		gotErrs := map[int]error{}

		results, _, plan := runLegacySessionScenario(
			t, "",
			[]*models.TestCase{t1, t2, t3, t4, t5},
			[]*models.Mock{mGet1, mLate1, mGet2, mGet3, mLate2, mGet4, mLate4, mLate3, mGet5},
			nil, "",
			func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
				var idx int
				_, _ = fmt.Sscanf(path, "/do/%d", &idx)
				_, _, err := instr.callUpstreamThroughStrictHTTP(ctx, upHost, fmt.Sprintf("/item/%d", idx))
				if err != nil {
					return 502, err.Error()
				}
				if idx == 5 {
					// Simulate a 20ms-late call from an earlier test arriving
					// inside test-5's open window.
					_, body, lerr := instr.callPOSTThroughStrictHTTP(ctx, upHost, "/metrics", `{"id":4}`)
					mu.Lock()
					gotBodies[4] = body
					gotErrs[4] = lerr
					mu.Unlock()
				}
				mu.Lock()
				lastDone = idx
				mu.Unlock()
				return 200, fmt.Sprintf(`{"ok":%d}`, idx)
			},
			func(ctx context.Context, instr *inFlightExactInstr, _ int) {
				mu.Lock()
				done := lastDone
				_, already := gotBodies[done]
				mu.Unlock()
				if done < 1 || done > 3 || already {
					return
				}
				_, body, err := instr.callPOSTThroughStrictHTTP(ctx, upHost, "/metrics", fmt.Sprintf(`{"id":%d}`, done))
				mu.Lock()
				gotBodies[done] = body
				gotErrs[done] = err
				mu.Unlock()
			},
		)

		for _, res := range results {
			if res.Status != models.TestStatusPassed {
				t.Fatalf("test %s status = %v, want PASSED", res.TestCaseID, res.Status)
			}
		}
		for id := 1; id <= 4; id++ {
			want := fmt.Sprintf(`{"served":%d}`, id)
			if gotErrs[id] != nil || gotBodies[id] != want {
				t.Fatalf("late POST id=%d: got (%q, %v), want (%q, nil)", id, gotBodies[id], gotErrs[id], want)
			}
		}
		if len(plan.legacySession) == 0 {
			t.Fatal("expected legacySession entries staged once for pre-lifetime-tag HTTP recordings")
		}
	})

	t.Run("mysql_real_parser_late_write_in_gap_answered", func(t *testing.T) {
		const mysqlAddr = "mysql.local:3306"
		const serverCaps uint32 = mysql.CLIENT_PROTOCOL_41 | mysql.CLIENT_SECURE_CONNECTION | mysql.CLIENT_PLUGIN_AUTH | mysql.CLIENT_DEPRECATE_EOF | mysql.CLIENT_CONNECT_WITH_DB
		hr41 := &mysql.HandshakeResponse41Packet{
			CapabilityFlags: serverCaps,
			MaxPacketSize:   1 << 24,
			CharacterSet:    0x21,
			Username:        "app",
			AuthResponse:    bytes.Repeat([]byte{0xAB}, 20),
			Database:        "shop",
			AuthPluginName:  string(mysql.Native),
		}
		hsMock := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "mysql-hs",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":     "config",
					"connID":   "c1",
					"destAddr": mysqlAddr,
				},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: mysql.HandshakeResponse41},
						Message: hr41,
					},
				}},
				MySQLResponses: []mysql.Response{
					{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: mysql.AuthStatusToString(mysql.HandshakeV10)},
							Message: &mysql.HandshakeV10Packet{
								ProtocolVersion: 0x0a,
								ServerVersion:   "8.0.36",
								ConnectionID:    7,
								AuthPluginData:  bytes.Repeat([]byte{0x11}, 20),
								CapabilityFlags: serverCaps,
								CharacterSet:    0x21,
								StatusFlags:     0x02,
								AuthPluginName:  string(mysql.Native),
							},
						},
					},
					{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 2}, Type: mysql.StatusToString(mysql.OK)},
							Message: &mysql.OKPacket{Header: mysql.OK, StatusFlags: 2},
						},
					},
				},
				ReqTimestampMock: at(-100),
				ResTimestampMock: at(-90),
			},
		}
		hsMock.DeriveLifetime()

		mkUntaggedMySQL := func(name, sqlText string, insertID uint64, reqAt time.Time) *models.Mock {
			m := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":              "mocks",
						"connID":            "c1",
						"database":          "shop",
						"destAddr":          mysqlAddr,
						"requestOperation":  "COM_QUERY",
						"responseOperation": "OK",
					},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_QUERY"},
							Message: &mysql.QueryPacket{Command: 0x03, Query: sqlText},
						},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: mysql.StatusToString(mysql.OK)},
							Message: &mysql.OKPacket{
								Header:       mysql.OK,
								AffectedRows: 1,
								LastInsertID: insertID,
								StatusFlags:  2,
							},
						},
					}},
					ReqTimestampMock: reqAt,
					ResTimestampMock: reqAt.Add(2 * time.Millisecond),
				},
			}
			m.DeriveLifetime()
			return m
		}

		readMySQLPkt := func(c net.Conn) ([]byte, error) {
			var hdr [4]byte
			if _, err := io.ReadFull(c, hdr[:]); err != nil {
				return nil, err
			}
			n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
			buf := make([]byte, n)
			if _, err := io.ReadFull(c, buf); err != nil {
				return nil, err
			}
			return buf, nil
		}
		sendMySQLPkt := func(c net.Conn, seq uint8, payload []byte) error {
			pkt := make([]byte, 4, 4+len(payload))
			binary.LittleEndian.PutUint32(pkt, uint32(len(payload)))
			pkt[3] = seq
			_, err := c.Write(append(pkt, payload...))
			return err
		}
		runMySQLQuery := func(ctx context.Context, instr *inFlightExactInstr, sqlText string) (uint8, error) {
			clientConn, serverConn := net.Pipe()
			defer func() { _ = clientConn.Close() }()
			rctx := context.WithValue(ctx, models.ClientConnectionIDKey, "c1")
			done := make(chan error, 1)
			go func() {
				defer func() { _ = serverConn.Close() }()
				done <- mysqlReplayer.Replay(rctx, zap.NewNop(), serverConn, &models.ConditionalDstCfg{Addr: mysqlAddr}, instr.mm, models.OutgoingOptions{})
			}()
			_ = clientConn.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := readMySQLPkt(clientConn); err != nil {
				_ = clientConn.Close()
				<-done
				return 0, err
			}
			hrPayload, err := mysqlConnPhase.EncodeHandshakeResponse41(rctx, zap.NewNop(), hr41)
			if err != nil {
				_ = clientConn.Close()
				<-done
				return 0, err
			}
			if err := sendMySQLPkt(clientConn, 1, hrPayload); err != nil {
				_ = clientConn.Close()
				<-done
				return 0, err
			}
			if okPkt, err := readMySQLPkt(clientConn); err != nil || len(okPkt) == 0 || okPkt[0] != mysql.OK {
				_ = clientConn.Close()
				<-done
				return 0, fmt.Errorf("auth failed: %v", err)
			}
			if err := sendMySQLPkt(clientConn, 0, append([]byte{0x03}, []byte(sqlText)...)); err != nil {
				_ = clientConn.Close()
				<-done
				return 0, err
			}
			respPkt, err := readMySQLPkt(clientConn)
			_ = clientConn.Close()
			<-done
			if err != nil {
				return 0, err
			}
			if len(respPkt) < 3 || respPkt[0] != mysql.OK {
				return 0, fmt.Errorf("unexpected mysql response packet: %x", respPkt)
			}
			return respPkt[2], nil
		}

		t1 := recordedHTTPTestCase("test-1", "app.local", "/m/1", `{"ok":1}`, at(0), at(100))
		t2 := recordedHTTPTestCase("test-2", "app.local", "/m/2", `{"ok":2}`, at(200), at(300))
		t3 := recordedHTTPTestCase("test-3", "app.local", "/m/3", `{"ok":3}`, at(400), at(500))

		// mLate1 recorded inside test-2's window (unstarted when test-1 ends),
		// mLate2 recorded in an unreached gap after test-3.
		mLate1 := mkUntaggedMySQL("mysql-late-1", "INSERT INTO audit (id) VALUES (1)", 11, at(230))
		mLate2 := mkUntaggedMySQL("mysql-late-2", "INSERT INTO audit (id) VALUES (2)", 22, at(550))

		var mu sync.Mutex
		doneIdx := 0
		gotIDs := map[int]uint8{}
		gotErrs := map[int]error{}

		results, _, _ := runLegacySessionScenario(
			t, "",
			[]*models.TestCase{t1, t2, t3},
			[]*models.Mock{hsMock, mLate1, mLate2},
			nil, "",
			func(_ context.Context, _ *inFlightExactInstr, path string) (int, string) {
				var idx int
				_, _ = fmt.Sscanf(path, "/m/%d", &idx)
				mu.Lock()
				doneIdx = idx
				mu.Unlock()
				return 200, fmt.Sprintf(`{"ok":%d}`, idx)
			},
			func(ctx context.Context, instr *inFlightExactInstr, _ int) {
				mu.Lock()
				idx := doneIdx
				_, already := gotIDs[idx]
				mu.Unlock()
				if idx < 1 || idx > 2 || already {
					return
				}
				id, err := runMySQLQuery(ctx, instr, fmt.Sprintf("INSERT INTO audit (id) VALUES (%d)", idx))
				mu.Lock()
				gotIDs[idx] = id
				gotErrs[idx] = err
				mu.Unlock()
			},
		)

		for _, res := range results {
			if res.Status != models.TestStatusPassed {
				t.Fatalf("test %s status = %v, want PASSED", res.TestCaseID, res.Status)
			}
		}
		if gotErrs[1] != nil || gotIDs[1] != 11 {
			t.Fatalf("late MySQL INSERT 1 (recorded in unstarted test-2): got (%d, %v), want (11, nil)", gotIDs[1], gotErrs[1])
		}
		if gotErrs[2] != nil || gotIDs[2] != 22 {
			t.Fatalf("late MySQL INSERT 2 (recorded in unreached gap after test-3): got (%d, %v), want (22, nil)", gotIDs[2], gotErrs[2])
		}
	})

	t.Run("stated_lifetime_and_postgres_and_proven_mode_unchanged", func(t *testing.T) {
		taggedHTTP := makeTimedPOSTMock("tagged-http", "api.local", "/metrics", `{"id":1}`, `{"ok":1}`, at(20), at(30))
		pgNoLifetime := &models.Mock{
			Version: models.GetVersion(),
			Name:    "pg-nolife",
			Kind:    models.PostgresV3,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: at(40),
				ResTimestampMock: at(50),
			},
		}
		pgNoLifetime.DeriveLifetime()
		if isLegacyImplicitSessionMock(taggedHTTP) {
			t.Fatal("tagged metadata.lifetime HTTP mock must NOT be classified as legacy implicit session")
		}
		if isLegacyImplicitSessionMock(pgNoLifetime) {
			t.Fatal("PostgresV3 mock without metadata.lifetime must NOT be classified as legacy implicit session")
		}

		t.Setenv(provenswitch.Env, "")
		r := &Replayer{exact: newExactPlan(map[string][]models.MockEntry{
			"test-1": {{Name: taggedHTTP.Name}, {Name: pgNoLifetime.Name}},
		}, nil, []*models.Mock{taggedHTTP, pgNoLifetime})}
		r.planLegacyImplicitSessionWorker(nil, []*models.Mock{taggedHTTP, pgNoLifetime})
		if len(r.exact.legacySession) != 0 || len(r.exact.staged()) != 0 {
			t.Fatalf("stated lifetime / PostgresV3 must stay out of legacySession: got %+v", r.exact.staged())
		}

		// Under KEPLOY_PROVEN=1 even an untagged HTTP mock must stay out of legacySession.
		t.Setenv(provenswitch.Env, "1")
		untagged := makeUntaggedLegacyHTTPPostMock("untagged-http", "api.local", "/metrics", `{"id":1}`, `{"ok":1}`, at(20), at(30), false)
		rProven := &Replayer{exact: newExactPlan(map[string][]models.MockEntry{
			"test-1": {{Name: untagged.Name}},
		}, nil, []*models.Mock{untagged})}
		rProven.planLegacyImplicitSessionWorker(nil, []*models.Mock{untagged})
		if len(rProven.exact.legacySession) != 0 || len(rProven.exact.staged()) != 0 {
			t.Fatalf("KEPLOY_PROVEN=1 must not populate legacySession: got %+v", rProven.exact.staged())
		}
	})

	t.Run("deleted_owner_untagged_staged_once_not_reloaded_per_test", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		tok := makeUntaggedLegacyHTTPPostMock("mock-tok-orphan", "auth.local", "/oauth/token", `{"g":"cc"}`, `{"tok":"1"}`, at(20), at(30), false)
		own := makeUntaggedLegacyHTTPPostMock("mock-b", "auth.local", "/b", `{"k":"b"}`, `{"b":1}`, at(220), at(230), false)
		t2 := recordedHTTPTestCase("test-2", "app.local", "/b", `{"ok":2}`, at(200), at(300))
		mappings := map[string][]models.MockEntry{
			"test-1": {{Name: tok.Name, Kind: string(models.HTTP)}},
			"test-2": {{Name: own.Name, Kind: string(models.HTTP)}},
		}
		r := &Replayer{
			exact:           newExactPlan(mappings, nil, []*models.Mock{tok, own}),
			instrumentation: servesConcurrentInstr{serves: true},
		}
		r.planOmittedTestCandidates("test-set-0", []*models.TestCase{t2}, mappings, nil, false, nil, nil, []*models.Mock{tok, own})
		if len(r.exact.legacyUntaggedCands) != 0 {
			t.Fatalf("default mode must stage legacy orphan once via worker, not per-test Concurrent: legacyUntaggedCands=%v", r.exact.legacyUntaggedCands)
		}
		stagedNames := make([]string, 0, len(r.exact.staged()))
		for _, e := range r.exact.staged() {
			stagedNames = append(stagedNames, e.Name)
		}
		if !slices.Contains(stagedNames, tok.Name) {
			t.Fatalf("staged worker = %v; want deleted-owner %s staged once", stagedNames, tok.Name)
		}
	})

	t.Run("generic_dated_recording_keeps_trailing_ahead_door", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		gen := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    "mock-gen-1",
			Spec: models.MockSpec{
				ReqTimestampMock: at(105),
				ResTimestampMock: at(110),
				Metadata:         map[string]string{"type": "mocks"},
			},
		}
		gen.DeriveLifetime()
		if isLegacyImplicitSessionMock(gen) {
			t.Fatal("GENERIC mock must not be classified as legacy implicit-session")
		}
		t1 := recordedHTTPTestCase("test-1", "app.local", "/a", `{"ok":1}`, at(100), at(120))
		mappings := map[string][]models.MockEntry{
			"test-1": {{Name: gen.Name, Kind: string(models.GENERIC)}},
		}
		r := &Replayer{
			exact:           newExactPlan(mappings, nil, []*models.Mock{gen}),
			instrumentation: servesConcurrentInstr{serves: true},
		}
		r.planLegacyImplicitSessionWorker(nil, []*models.Mock{gen})
		r.planInFlightBackgroundCandidates([]*models.TestCase{t1}, mappings, []*models.Mock{gen})
		if len(r.exact.legacySession) != 0 {
			t.Fatalf("GENERIC mock must not enter legacySession: got %+v", r.exact.legacySession)
		}
		if !slices.Contains(r.exact.trailingAhead["test-1"], gen.Name) {
			t.Fatalf("GENERIC mock lost trailingAhead door: got %+v", r.exact.trailingAhead)
		}
	})
}

// TestLegacyNoLifetimeRepeatedEqualHTTPCallsAdvancePastOwnUsed verifies that
// when the same HTTP GET is recorded in multiple tests with different answers
// (e.g. a cache refresh recorded in test-1 = 1.10, test-2 = 1.12, test-3 =
// 1.15) on a pre-lifetime-tag recording:
//   - test-1 calling in its window gets 1.10 and marks mock-1 used for
//     subsequent worker/gap cursor walks;
//   - a late refresh arriving in the gap after test-2 advances past mock-1 and
//     gets 1.12 (never stale 1.10);
//   - a late call arriving inside test-3 (when test-3 owns no copy of its own)
//     also advances past mock-1 via windowsCursor and gets 1.12 (never 1.10).
func TestLegacyNoLifetimeRepeatedEqualHTTPCallsAdvancePastOwnUsed(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

	m1 := makeUntaggedLegacyHTTPGetMock("mock-rate-1", "rates.local", "/rates", `{"rate":"1.10"}`, at(105), at(110))
	m2 := makeUntaggedLegacyHTTPGetMock("mock-rate-2", "rates.local", "/rates", `{"rate":"1.12"}`, at(205), at(210))
	m3 := makeUntaggedLegacyHTTPGetMock("mock-rate-3", "rates.local", "/rates", `{"rate":"1.15"}`, at(305), at(310))

	t.Run("t1_in_window_t2_late_in_gap_t3_late_inside_window_no_own", func(t *testing.T) {
		var t1Ans, gapAns, t3Ans string
		var t1Err, gapErr, t3Err error
		cases := []*models.TestCase{
			recordedHTTPTestCase("test-1", "app.local", "/t1", `{"rate":"1.10"}`, at(100), at(120)),
			recordedHTTPTestCase("test-2", "app.local", "/t2", `{"ok":2}`, at(200), at(220)),
			recordedHTTPTestCase("test-3", "app.local", "/t3", `{"rate":"1.12"}`, at(300), at(320)),
		}
		mappedTests := []models.MappedTestCase{
			{ID: "test-1", Mocks: []models.MockEntry{{Name: m1.Name, Kind: string(models.HTTP)}}},
			{ID: "test-2", Mocks: []models.MockEntry{{Name: m2.Name, Kind: string(models.HTTP)}}},
			{ID: "test-3", Mocks: nil},
		}
		results, _, _ := runLegacySessionScenario(
			t, "",
			cases,
			[]*models.Mock{m1, m2},
			mappedTests,
			"keploy test",
			func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
				switch path {
				case "/t1":
					_, t1Ans, t1Err = instr.callUpstreamThroughStrictHTTP(ctx, "rates.local", "/rates")
					if t1Err != nil {
						return 502, t1Err.Error()
					}
					return 200, t1Ans
				case "/t2":
					return 200, `{"ok":2}`
				case "/t3":
					_, t3Ans, t3Err = instr.callUpstreamThroughStrictHTTP(ctx, "rates.local", "/rates")
					if t3Err != nil {
						return 502, t3Err.Error()
					}
					return 200, t3Ans
				default:
					return 404, "not found"
				}
			},
			func(ctx context.Context, instr *inFlightExactInstr, gapIdx int) {
				if gapIdx == 2 {
					_, gapAns, gapErr = instr.callUpstreamThroughStrictHTTP(ctx, "rates.local", "/rates")
				}
			},
		)
		if t1Err != nil || t1Ans != `{"rate":"1.10"}` {
			t.Fatalf("test-1 in-window call = (%q, %v); want 1.10", t1Ans, t1Err)
		}
		if gapErr != nil || gapAns != `{"rate":"1.12"}` {
			t.Fatalf("late refresh in gap after test-2 = (%q, %v); want 1.12 (must advance past mock-rate-1 used by test-1)", gapAns, gapErr)
		}
		if t3Err != nil || t3Ans != `{"rate":"1.12"}` {
			t.Fatalf("late refresh inside test-3 = (%q, %v); want 1.12 (windowsCursor must advance past mock-rate-1)", t3Ans, t3Err)
		}
		for _, res := range results {
			if res.Status != models.TestStatusPassed {
				t.Fatalf("test %s status=%s body=%q", res.TestCaseID, res.Status, res.Res.Body)
			}
		}
	})

	t.Run("t1_t2_in_window_t3_late_inside_window_gets_r3", func(t *testing.T) {
		var t1Ans, t2Ans, t3Ans string
		var t1Err, t2Err, t3Err error
		cases := []*models.TestCase{
			recordedHTTPTestCase("test-1", "app.local", "/t1", `{"rate":"1.10"}`, at(100), at(120)),
			recordedHTTPTestCase("test-2", "app.local", "/t2", `{"rate":"1.12"}`, at(200), at(220)),
			recordedHTTPTestCase("test-3", "app.local", "/t3", `{"rate":"1.15"}`, at(300), at(320)),
		}
		mappedTests := []models.MappedTestCase{
			{ID: "test-1", Mocks: []models.MockEntry{{Name: m1.Name, Kind: string(models.HTTP)}}},
			{ID: "test-2", Mocks: []models.MockEntry{{Name: m2.Name, Kind: string(models.HTTP)}}},
			{ID: "test-3", Mocks: nil},
			{ID: "test-4", Mocks: []models.MockEntry{{Name: m3.Name, Kind: string(models.HTTP)}}},
		}
		results, _, _ := runLegacySessionScenario(
			t, "",
			cases,
			[]*models.Mock{m1, m2, m3},
			mappedTests,
			"keploy test",
			func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
				switch path {
				case "/t1":
					_, t1Ans, t1Err = instr.callUpstreamThroughStrictHTTP(ctx, "rates.local", "/rates")
					if t1Err != nil {
						return 502, t1Err.Error()
					}
					return 200, t1Ans
				case "/t2":
					_, t2Ans, t2Err = instr.callUpstreamThroughStrictHTTP(ctx, "rates.local", "/rates")
					if t2Err != nil {
						return 502, t2Err.Error()
					}
					return 200, t2Ans
				case "/t3":
					_, t3Ans, t3Err = instr.callUpstreamThroughStrictHTTP(ctx, "rates.local", "/rates")
					if t3Err != nil {
						return 502, t3Err.Error()
					}
					return 200, t3Ans
				default:
					return 404, "not found"
				}
			},
			nil,
		)
		if t1Err != nil || t1Ans != `{"rate":"1.10"}` {
			t.Fatalf("test-1 = (%q, %v); want 1.10", t1Ans, t1Err)
		}
		if t2Err != nil || t2Ans != `{"rate":"1.12"}` {
			t.Fatalf("test-2 = (%q, %v); want 1.12", t2Ans, t2Err)
		}
		if t3Err != nil || t3Ans != `{"rate":"1.15"}` {
			t.Fatalf("test-3 (no own copy) = (%q, %v); want 1.15 (windowsCursor must advance past mock-rate-1 and mock-rate-2)", t3Ans, t3Err)
		}
		for _, res := range results {
			if res.Status != models.TestStatusPassed {
				t.Fatalf("test %s status=%s body=%q", res.TestCaseID, res.Status, res.Res.Body)
			}
		}
	})
}
