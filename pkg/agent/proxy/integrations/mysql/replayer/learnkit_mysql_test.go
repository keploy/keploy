package replayer_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise/learnkit"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

var mysqlLearnKitCols = []string{
	"region",        // 0
	"email",         // 1
	"customer",      // 2
	"tier",          // 3
	"order_ref",     // 4
	"service",       // 5
	"status",        // 6
	"lane",          // 7
	"amount",        // 8
	"name",          // 9
	"meta_tag",      // 10
	"meta_tier",     // 11
	"customer_name", // 12
	"regions",       // 13
	"items",         // 14
	"customers",     // 15
	"payload",       // 16
	"other",         // 17
	"note",          // 18
	"tags",          // 19
	"request_id",    // 20
	"tag",           // 21
	"blob",          // 22
	"customer_id",   // 23
}

const (
	mysqlLearnKitInsertSQL = "INSERT INTO kit_events (region, email, customer, tier, order_ref, service, status, lane, amount, name, meta_tag, meta_tier, customer_name, regions, items, customers, payload, other, note, tags, request_id, tag, blob, customer_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"
	mysqlLearnKitSelectSQL = "SELECT tag FROM kit_events WHERE region = ? AND email = ? AND customer = ? AND tier = ? AND order_ref = ? AND service = ? AND status = ? AND lane = ? AND amount = ? AND name = ? AND meta_tag = ? AND meta_tier = ? AND customer_name = ? AND regions = ? AND items = ? AND customers = ? AND payload = ? AND other = ? AND note = ? AND tags = ? AND request_id = ? AND tag = ? AND blob = ? AND customer_id = ?"
)

func mysqlLearnKitColIndex(leaf string) int {
	switch strings.ToLower(strings.TrimSpace(leaf)) {
	case "region":
		return 0
	case "email":
		return 1
	case "customer":
		return 2
	case "tier":
		return 3
	case "order_ref":
		return 4
	case "service":
		return 5
	case "status":
		return 6
	case "lane":
		return 7
	case "amount":
		return 8
	case "name":
		return 9
	case "meta.tag", "meta_tag":
		return 10
	case "meta.tier", "meta_tier":
		return 11
	case "customer.name", "customer_name":
		return 12
	case "regions":
		return 13
	case "items":
		return 14
	case "customers":
		return 15
	case "payload":
		return 16
	case "other":
		return 17
	case "note":
		return 18
	case "tags":
		return 19
	case "request_id":
		return 20
	case "tag":
		return 21
	case "blob":
		return 22
	case "customer_id":
		return 23
	default:
		return -1
	}
}

func mysqlLearnKitValues(body map[string]any, raw []byte) []string {
	vals := make([]string, len(mysqlLearnKitCols))
	if len(raw) > 0 {
		vals[16] = string(raw)
	}
	for k, v := range body {
		switch k {
		case "meta":
			if sub, ok := v.(map[string]any); ok {
				if tv, ok := sub["tag"]; ok {
					vals[10] = fmt.Sprint(tv)
				}
				if tv, ok := sub["tier"]; ok {
					vals[11] = fmt.Sprint(tv)
				}
			}
		case "customer":
			if sub, ok := v.(map[string]any); ok {
				if nv, ok := sub["name"]; ok {
					vals[12] = fmt.Sprint(nv)
				}
			} else {
				vals[2] = fmt.Sprint(v)
			}
		case "regions", "items", "customers", "other", "tags":
			if idx := mysqlLearnKitColIndex(k); idx >= 0 {
				b, _ := json.Marshal(v)
				vals[idx] = string(b)
			}
		default:
			if idx := mysqlLearnKitColIndex(k); idx >= 0 {
				vals[idx] = fmt.Sprint(v)
			}
		}
	}
	return vals
}

func mysqlLearnKitSQLStringLit(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func mysqlLearnKitQuerySQL(reusable bool, vals []string) string {
	if reusable {
		parts := make([]string, len(mysqlLearnKitCols))
		for i, col := range mysqlLearnKitCols {
			parts[i] = col + " = " + mysqlLearnKitSQLStringLit(vals[i])
		}
		return "SELECT tag FROM kit_events WHERE " + strings.Join(parts, " AND ")
	}
	lits := make([]string, len(vals))
	for i, v := range vals {
		lits[i] = mysqlLearnKitSQLStringLit(v)
	}
	return "INSERT INTO kit_events (" + strings.Join(mysqlLearnKitCols, ", ") + ") VALUES (" + strings.Join(lits, ", ") + ")"
}

func mysqlLearnKitParams(vals []string) []mysql.Parameter {
	params := make([]mysql.Parameter, len(vals))
	for i, v := range vals {
		params[i] = nbStrParam(v)
	}
	return params
}

func mysqlLearnKitDBName(variant string) string {
	if strings.TrimSpace(variant) == "" {
		return "kitdb"
	}
	return "kitdb_" + strings.TrimSpace(variant)
}

func mysqlLearnKitTimestamp(scope learnkit.Scope, placement learnkit.Placement, base time.Time, idx int) time.Time {
	offset := time.Duration(idx) * time.Millisecond
	switch scope {
	case learnkit.ScopePresentPause:
		switch placement {
		case learnkit.PlacementOwnScope:
			return base.Add(25*time.Second + offset) // pause-1
		case learnkit.PlacementOtherPause:
			return base.Add(55*time.Second + offset) // pause-2
		default:
			return base.Add(45*time.Second + offset) // tc-2
		}
	default:
		switch placement {
		case learnkit.PlacementOwnScope:
			return base.Add(15*time.Second + offset) // tc-1
		case learnkit.PlacementOtherPause:
			return base.Add(25*time.Second + offset) // pause-1
		default:
			return base.Add(45*time.Second + offset) // tc-2
		}
	}
}

func mysqlLearnKitBuildMock(spec learnkit.MockSpec, door string, scope learnkit.Scope, base time.Time, idx int) *models.Mock {
	vals := mysqlLearnKitValues(spec.Body, spec.RawBody)
	ts := mysqlLearnKitTimestamp(scope, spec.Placement, base, idx)
	dbName := mysqlLearnKitDBName(spec.IdentityVariant)
	stmtID := uint32(1)
	if spec.TransportSeq > 0 {
		stmtID = uint32(spec.TransportSeq)
	}

	var m *models.Mock
	if door == "com_query" {
		sqlText := mysqlLearnKitQuerySQL(spec.Reusable, vals)
		if spec.Reusable {
			m = nbSelectQueryMock(spec.Name, sqlText, "tag", spec.ResponseTag, ts)
		} else {
			m = mkAutoLearnQueryMock(spec.Name, sqlText, uint64(idx+1), ts)
			if okPkt, ok := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); ok && okPkt != nil {
				okPkt.LastInsertID = uint64(idx + 101)
				okPkt.Info = spec.ResponseTag
			}
		}
		if m.Spec.Metadata == nil {
			m.Spec.Metadata = map[string]string{}
		}
		m.Spec.Metadata["database"] = dbName
		m.Spec.Metadata["username"] = "root"
	} else {
		if spec.Reusable {
			m = nbSelectRowMock(spec.Name, mysqlLearnKitSelectSQL, mysqlLearnKitParams(vals), "tag", spec.ResponseTag, ts)
			if ep, ok := m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				ep.StatementID = stmtID
			}
			if m.Spec.Metadata == nil {
				m.Spec.Metadata = map[string]string{}
			}
			m.Spec.Metadata["database"] = dbName
			m.Spec.Metadata["username"] = "root"
		} else {
			m = mkAutoLearnExecMockWithAuth(spec.Name, mysqlLearnKitInsertSQL, mysqlLearnKitParams(vals), uint64(idx+1), ts, dbName, "root")
			if ep, ok := m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				ep.StatementID = stmtID
			}
			if okPkt, ok := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); ok && okPkt != nil {
				okPkt.LastInsertID = uint64(idx + 101)
				okPkt.Info = spec.ResponseTag
			}
		}
	}

	if m.Spec.Metadata == nil {
		m.Spec.Metadata = map[string]string{}
	}
	for k, v := range spec.Metadata {
		m.Spec.Metadata[k] = v
	}
	if len(spec.ManualNoise) > 0 {
		m.Spec.ReqBodyNoise = make(map[string][]string, len(spec.ManualNoise))
		for k, v := range spec.ManualNoise {
			if v == nil {
				m.Spec.ReqBodyNoise[k] = nil
			} else {
				cp := make([]string, len(v))
				copy(cp, v)
				m.Spec.ReqBodyNoise[k] = cp
			}
		}
	}
	if len(spec.MockNoise) > 0 {
		m.Noise = append([]string(nil), spec.MockNoise...)
	}
	m.TestModeInfo.Concurrent = spec.Concurrent
	m.TestModeInfo.LifetimeDerived = true
	m.TestModeInfo.Lifetime = models.LifetimePerTest
	if (spec.Reusable && scope == learnkit.ScopeOpenTest && spec.Placement == learnkit.PlacementOwnScope) ||
		spec.Placement == learnkit.PlacementOtherPause ||
		(scope == learnkit.ScopePresentPause && spec.Placement == learnkit.PlacementOwnScope) {
		m.TestModeInfo.IsFiltered = false
	} else {
		m.TestModeInfo.IsFiltered = true
	}
	return m
}

func nbSelectQueryMock(name, query, colName, cellVal string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "mocks",
				"connID":   "1",
				"database": "kitdb",
				"username": "root",
			},
			MySQLRequests: []mysql.Request{
				{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: uint32(len(query) + 1), SequenceID: 0},
							Type:   mysql.CommandStatusToString(mysql.COM_QUERY),
						},
						Message: &mysql.QueryPacket{Command: byte(mysql.COM_QUERY), Query: query},
					},
				},
			},
			MySQLResponses: []mysql.Response{
				{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 10, SequenceID: 1},
							Type:   "TextProtocolResultSet",
						},
						Message: &mysql.TextResultSet{
							Columns: []*mysql.ColumnDefinition41{{Name: colName, Type: byte(mysql.FieldTypeString)}},
							Rows:    []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: colName, Value: cellVal}}}},
						},
					},
				},
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
	}
}

func mysqlLearnKitResponseTag(resp *mysql.Response) string {
	if resp == nil || resp.Message == nil {
		return ""
	}
	switch m := resp.Message.(type) {
	case *mysql.OKPacket:
		return m.Info
	case *mysql.BinaryProtocolResultSet:
		if len(m.Rows) > 0 && len(m.Rows[0].Values) > 0 {
			return fmt.Sprint(m.Rows[0].Values[0].Value)
		}
	case *mysql.TextResultSet:
		if len(m.Rows) > 0 && len(m.Rows[0].Values) > 0 {
			return fmt.Sprint(m.Rows[0].Values[0].Value)
		}
	}
	return ""
}

func mysqlLearnKitMockResponseTag(m *models.Mock) string {
	if m == nil || len(m.Spec.MySQLResponses) == 0 {
		return ""
	}
	return mysqlLearnKitResponseTag(&m.Spec.MySQLResponses[0])
}

func mysqlLearnKitResolvePaths(door string, stamped []string) []string {
	if len(stamped) == 0 {
		return nil
	}
	out := make([]string, 0, len(stamped))
	for _, p := range stamped {
		out = append(out, p)
		if door == "com_query" {
			if rest, ok := strings.CutPrefix(p, "body.query.literals."); ok {
				idxStr, sub, hasSub := strings.Cut(rest, ".")
				if idx, err := strconv.Atoi(idxStr); err == nil && idx >= 0 && idx < len(mysqlLearnKitCols) {
					if hasSub {
						out = append(out, "body."+mysqlLearnKitCols[idx]+"."+sub)
					} else {
						out = append(out, "body."+mysqlLearnKitCols[idx])
					}
				}
			}
		}
	}
	return out
}

func TestMySQL_LearnKitCompliance(t *testing.T) {
	recBase := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	type mysqlColdWave struct {
		once           sync.Once
		mm             *proxy.MockManager
		eng            *mocknoise.Engine
		mocks          []*models.Mock
		tagToName      map[string]string
		mockByName     map[string]*models.Mock
		buildsBefore   int64
		consumedMu     sync.Mutex
		consumedByName map[string]models.MockState
	}
	var coldWaves sync.Map

	type mysqlLearnSession struct {
		mu             sync.Mutex
		mm             *proxy.MockManager
		eng            *mocknoise.Engine
		setGen         int
		hadLoadErr     bool
		mocks          []*models.Mock
		tagToName      map[string]string
		mockByName     map[string]*models.Mock
		consumedByName map[string]models.MockState
		recordedAll    atomic.Pointer[func(func(name string, load func() (*models.Mock, error)) bool) error]
		slowWaveOnce   atomic.Bool
	}
	var sessions sync.Map

	buildScenarioMocks := func(sc learnkit.Scenario, door string) ([]*models.Mock, []*models.Mock, []*models.Mock, []string, map[string]string, map[string]*models.Mock) {
		mocks := make([]*models.Mock, 0, len(sc.Specs))
		if len(sc.Mocks) > 0 && len(sc.Mocks) == len(sc.Specs) {
			for i, m := range sc.Mocks {
				// learnkit's raw yaml.Unmarshal decodes PacketBundle.Message
				// (interface{}) as map[string]any; rebuild typed MySQL packets
				// when needed while keeping Spec.ReqBodyNoise, Spec.Metadata,
				// and Noise verbatim from the YAML-reloaded mock.
				var cp models.Mock
				isTyped := false
				if len(m.Spec.MySQLRequests) > 0 {
					if door == "com_query" {
						_, isTyped = m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket)
					} else {
						_, isTyped = m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
					}
				}
				if isTyped {
					cp = *m
				} else {
					rebuilt := mysqlLearnKitBuildMock(sc.Specs[i], door, sc.Scope, recBase, i)
					cp = *rebuilt
					cp.Name = m.Name
					cp.Spec.ReqBodyNoise = m.Spec.ReqBodyNoise
					cp.Noise = m.Noise
					if m.Spec.Metadata != nil {
						cp.Spec.Metadata = make(map[string]string, len(m.Spec.Metadata))
						for k, v := range m.Spec.Metadata {
							cp.Spec.Metadata[k] = v
						}
					}
				}
				ts := mysqlLearnKitTimestamp(sc.Scope, sc.Specs[i].Placement, recBase, i)
				cp.Spec.ReqTimestampMock = ts
				cp.Spec.ResTimestampMock = ts.Add(time.Millisecond)
				cp.TestModeInfo.Concurrent = sc.Specs[i].Concurrent
				cp.TestModeInfo.LifetimeDerived = true
				cp.TestModeInfo.Lifetime = models.LifetimePerTest
				if (sc.Specs[i].Reusable && sc.Scope == learnkit.ScopeOpenTest && sc.Specs[i].Placement == learnkit.PlacementOwnScope) ||
					sc.Specs[i].Placement == learnkit.PlacementOtherPause ||
					(sc.Scope == learnkit.ScopePresentPause && sc.Specs[i].Placement == learnkit.PlacementOwnScope) {
					cp.TestModeInfo.IsFiltered = false
				} else {
					cp.TestModeInfo.IsFiltered = true
				}
				mocks = append(mocks, &cp)
			}
		} else {
			for i, sp := range sc.Specs {
				mocks = append(mocks, mysqlLearnKitBuildMock(sp, door, sc.Scope, recBase, i))
			}
		}

		var (
			ownOpenMocks []*models.Mock
			sessionMocks []*models.Mock
			poolNames    []string
			tagToName    = make(map[string]string, len(mocks))
			mockByName   = make(map[string]*models.Mock, len(mocks))
		)
		for i, m := range mocks {
			mockByName[m.Name] = m
			if tag := mysqlLearnKitMockResponseTag(m); tag != "" {
				tagToName[tag] = m.Name
			}
			pl := learnkit.PlacementOwnScope
			if i < len(sc.Specs) {
				pl = sc.Specs[i].Placement
			}
			switch sc.Scope {
			case learnkit.ScopeOpenTest:
				switch pl {
				case learnkit.PlacementOwnScope:
					if i < len(sc.Specs) && sc.Specs[i].Reusable {
						sessionMocks = append(sessionMocks, m)
						poolNames = append(poolNames, m.Name)
					} else {
						ownOpenMocks = append(ownOpenMocks, m)
					}
				case learnkit.PlacementOtherPause:
					sessionMocks = append(sessionMocks, m)
					poolNames = append(poolNames, m.Name)
				}
			case learnkit.ScopePresentPause:
				if pl == learnkit.PlacementOwnScope || pl == learnkit.PlacementOtherPause {
					sessionMocks = append(sessionMocks, m)
					poolNames = append(poolNames, m.Name)
				}
			}
		}
		return mocks, ownOpenMocks, sessionMocks, poolNames, tagToName, mockByName
	}

	buildManager := func(t *testing.T, sc learnkit.Scenario, mocks, ownOpenMocks, sessionMocks []*models.Mock, poolNames []string, recordedAllOverride func(func(name string, load func() (*models.Mock, error)) bool) error) *proxy.MockManager {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		if sc.Scope == learnkit.ScopeOpenTest {
			mm.ServeExactPool(models.PoolKeyNone, nil)
		} else {
			mm.SetExactMatching(true)
		}
		mm.SeedStartupCutoff(recBase.Add(10 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)},
			{TestCase: "tc-2", Start: recBase.Add(40 * time.Second), End: recBase.Add(50 * time.Second)},
			{TestCase: "tc-3", Start: recBase.Add(70 * time.Second), End: recBase.Add(80 * time.Second)},
		})
		if recordedAllOverride != nil {
			mm.SetRecordedAll(recordedAllOverride)
		} else {
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				if !sc.ListComplete {
					return errors.New("incomplete recorded list")
				}
				for i, mk := range mocks {
					m := mk
					loadErr := i < len(sc.Specs) && sc.Specs[i].LoadError
					if !visit(m.Name, func() (*models.Mock, error) {
						if loadErr {
							return nil, errors.New("simulated mock load error")
						}
						return m, nil
					}) {
						return nil
					}
				}
				return nil
			})
		}

		if sc.Scope == learnkit.ScopeOpenTest {
			mm.SetMocksWithWindow(ownOpenMocks, sessionMocks, models.BaseTime, recBase.Add(20*time.Second))
			mm.SetMocksWithWindow(ownOpenMocks, sessionMocks, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
			if len(poolNames) > 0 {
				mm.ServeExactWorker(poolNames)
			}
			mm.ServeExactTest("tc-1", ownOpenMocks)
			for i, sp := range sc.Specs {
				if sp.Used && sp.Placement == learnkit.PlacementOwnScope {
					_ = mm.DeleteFilteredMock(*mocks[i])
				} else if sp.Used && sp.Placement == learnkit.PlacementOtherPause {
					replayer.ClaimMySQLOutsideChangedForTest(mm, mocks[i].Name)
				}
			}
		} else {
			mm.SetMocksWithWindow(nil, sessionMocks, models.BaseTime, recBase.Add(time.Hour))
			mm.ServeExactWorker(poolNames)
			mm.ServeExactTest("tc-1", nil)
			mm.ServeExactPool("gap1", poolNames)
			for i, sp := range sc.Specs {
				if sp.Used {
					replayer.ClaimMySQLOutsideChangedForTest(mm, mocks[i].Name)
				}
			}
		}

		ks := dynamicval.NewKnownSet()
		for _, iv := range sc.InboundValues {
			ks.AddInboundTokensFromText("val=" + iv)
		}
		ks.Freeze()
		mm.SetInboundOrigin(ks, sc.OriginIncomplete)

		for _, ev := range sc.BackgroundEvents {
			if ev.BackgroundHint && !ev.Refused && ev.ShapeKey == "" {
				continue
			}
			mm.NoteRefusedCallShape(ev.ShapeKey, ev.BackgroundHint)
		}
		if sc.TestDirty {
			mm.NoteLearnWindowDirty()
		}
		if sc.LearnEnded {
			mm.SetLearnEnded(true)
		}
		return mm
	}

	adapter := learnkit.Adapter{
		Kind:                     models.MySQL,
		SupportsTransportCounter: true,
		SupportsCompressedBody:   false,
		SupportsNestedJSONParam:  true,
		NestedJSONParamField:     "payload",
		ColdWaveScanCount: func(waveID string) int {
			if v, ok := coldWaves.Load(waveID); ok {
				wave := v.(*mysqlColdWave)
				return int(replayer.AutoLearnIndexBuildCountForTest() - wave.buildsBefore)
			}
			return 0
		},
		Doors: func() []string {
			return []string{"com_stmt_execute", "com_query"}
		},
		FieldPath: func(leaf string) string {
			if idx := mysqlLearnKitColIndex(leaf); idx >= 0 {
				return "body.parameters." + strconv.Itoa(idx) + ".value"
			}
			if dot := strings.IndexByte(leaf, '.'); dot > 0 {
				if idx := mysqlLearnKitColIndex(leaf[:dot]); idx >= 0 {
					return "body.parameters." + strconv.Itoa(idx) + ".value." + leaf[dot+1:]
				}
			}
			return "body." + leaf
		},
		BuildMock: func(_ *testing.T, spec learnkit.MockSpec) *models.Mock {
			return mysqlLearnKitBuildMock(spec, "com_stmt_execute", learnkit.ScopeOpenTest, recBase, 0)
		},
		Execute: func(t *testing.T, sc learnkit.Scenario) learnkit.Outcome {
			t.Helper()
			if sc.CapReached {
				restoreCap := replayer.SetAutoLearnIndexMaxMocksForTest(512)
				defer restoreCap()
			}
			door := sc.Door
			if door == "" {
				door = "com_stmt_execute"
			}

			// Determine whether scenario mocks are reusable SELECTs or exclusive INSERTs.
			reusable := false
			for _, sp := range sc.Specs {
				if sp.Reusable {
					reusable = true
					break
				}
			}

			var (
				mm         *proxy.MockManager
				eng        *mocknoise.Engine
				mocks      []*models.Mock
				tagToName  map[string]string
				mockByName map[string]*models.Mock
				sessRef    *mysqlLearnSession
				waveRef    *mysqlColdWave
			)
			if sc.SessionID != "" {
				actual, _ := sessions.LoadOrStore(sc.SessionID, &mysqlLearnSession{})
				sess := actual.(*mysqlLearnSession)
				sessRef = sess
				sess.mu.Lock()
				specsHaveLoadErr := false
				for _, sp := range sc.Specs {
					if sp.LoadError {
						specsHaveLoadErr = true
						break
					}
				}
				needInit := sess.mm == nil
				needRestage := !needInit && sc.SetGeneration > 0 && sc.SetGeneration != sess.setGen
				needSwapMocks := needInit || needRestage || (len(sc.Specs) > 0 && (specsHaveLoadErr || sess.hadLoadErr || func() bool {
					if len(sc.Specs) != len(sess.mocks) {
						return true
					}
					for i, sp := range sc.Specs {
						if sess.mocks[i] == nil || sess.mocks[i].Name != sp.Name {
							return true
						}
					}
					return false
				}()))
				if needSwapMocks {
					sess.hadLoadErr = specsHaveLoadErr
					var ownOpenMocks, sessionMocks []*models.Mock
					var poolNames []string
					builtMocks, ownM, sessM, pNames, t2n, mByName := buildScenarioMocks(sc, door)
					ownOpenMocks = ownM
					sessionMocks = sessM
					poolNames = pNames
					recAllFn := func(visit func(name string, load func() (*models.Mock, error)) bool) error {
						if !sc.ListComplete {
							return errors.New("incomplete recorded list")
						}
						if sc.ColdWaveID != "" && strings.Contains(sc.ColdWaveID, "cancel-leader") && sess.slowWaveOnce.CompareAndSwap(false, true) {
							time.Sleep(5 * time.Millisecond)
						}
						for i, mk := range builtMocks {
							m := mk
							loadErr := i < len(sc.Specs) && sc.Specs[i].LoadError
							if !visit(m.Name, func() (*models.Mock, error) {
								if loadErr {
									return nil, errors.New("simulated mock load error")
								}
								return m, nil
							}) {
								return nil
							}
						}
						return nil
					}
					sess.recordedAll.Store(&recAllFn)
					sess.mocks = builtMocks
					sess.tagToName = t2n
					sess.mockByName = mByName
					if needInit || needRestage {
						sess.consumedByName = make(map[string]models.MockState)
					}
					if needInit {
						sess.mm = buildManager(t, sc, builtMocks, ownOpenMocks, sessionMocks, poolNames, func(visit func(name string, load func() (*models.Mock, error)) bool) error {
							fn := sess.recordedAll.Load()
							if fn == nil || *fn == nil {
								return errors.New("missing recorded list")
							}
							return (*fn)(visit)
						})
						sess.eng = replayer.NoiseEngineForTest(sc.LearningOn, false)
						sess.setGen = sc.SetGeneration
						if sc.ColdWaveID != "" {
							actualW, _ := coldWaves.LoadOrStore(sc.ColdWaveID, &mysqlColdWave{})
							wave := actualW.(*mysqlColdWave)
							wave.once.Do(func() {
								wave.mm = sess.mm
								wave.eng = sess.eng
								wave.buildsBefore = replayer.AutoLearnIndexBuildCountForTest()
							})
						}
					} else if needRestage {
						sess.mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
							fn := sess.recordedAll.Load()
							if fn == nil || *fn == nil {
								return errors.New("missing recorded list")
							}
							return (*fn)(visit)
						})
						if sc.Scope == learnkit.ScopeOpenTest {
							sess.mm.SetMocksWithWindow(ownOpenMocks, sessionMocks, models.BaseTime, recBase.Add(20*time.Second))
							sess.mm.SetMocksWithWindow(ownOpenMocks, sessionMocks, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
							if len(poolNames) > 0 {
								sess.mm.ServeExactWorker(poolNames)
							}
							sess.mm.ServeExactTest("tc-1", ownOpenMocks)
						} else {
							sess.mm.SetMocksWithWindow(nil, sessionMocks, models.BaseTime, recBase.Add(time.Hour))
							sess.mm.ServeExactWorker(poolNames)
							sess.mm.ServeExactTest("tc-1", nil)
							sess.mm.ServeExactPool("gap1", poolNames)
						}
						sess.setGen = sc.SetGeneration
					}
				}
				mm = sess.mm
				eng = sess.eng
				mocks = sess.mocks
				tagToName = sess.tagToName
				mockByName = sess.mockByName
				sess.mu.Unlock()
			} else if sc.ColdWaveID != "" {
				actual, _ := coldWaves.LoadOrStore(sc.ColdWaveID, &mysqlColdWave{})
				wave := actual.(*mysqlColdWave)
				waveRef = wave
				wave.once.Do(func() {
					var ownOpenMocks, sessionMocks []*models.Mock
					var poolNames []string
					wave.mocks, ownOpenMocks, sessionMocks, poolNames, wave.tagToName, wave.mockByName = buildScenarioMocks(sc, door)
					wave.mm = buildManager(t, sc, wave.mocks, ownOpenMocks, sessionMocks, poolNames, nil)
					wave.eng = replayer.NoiseEngineForTest(sc.LearningOn, false)
					wave.buildsBefore = replayer.AutoLearnIndexBuildCountForTest()
					wave.consumedByName = make(map[string]models.MockState)
				})
				mm = wave.mm
				eng = wave.eng
				mocks = wave.mocks
				tagToName = wave.tagToName
				mockByName = wave.mockByName
			} else {
				var ownOpenMocks, sessionMocks []*models.Mock
				var poolNames []string
				mocks, ownOpenMocks, sessionMocks, poolNames, tagToName, mockByName = buildScenarioMocks(sc, door)
				mm = buildManager(t, sc, mocks, ownOpenMocks, sessionMocks, poolNames, nil)
				eng = replayer.NoiseEngineForTest(sc.LearningOn, false)
			}

			vals := mysqlLearnKitValues(sc.Live.Body, sc.Live.RawBody)
			dbName := mysqlLearnKitDBName(sc.Live.IdentityVariant)
			stmtID := uint32(1)
			if sc.Live.TransportSeq > 0 {
				stmtID = uint32(sc.Live.TransportSeq)
			}

			var (
				req  mysql.Request
				dctx *wire.DecodeContext
			)
			if door == "com_query" {
				req, dctx = mkAutoLearnQueryLive(mysqlLearnKitQuerySQL(reusable, vals))
				dctx.Database = dbName
				dctx.Username = "root"
			} else {
				sqlText := mysqlLearnKitInsertSQL
				if reusable {
					sqlText = mysqlLearnKitSelectSQL
				}
				req, dctx = mkAutoLearnExecLiveWithAuth(stmtID, sqlText, mysqlLearnKitParams(vals), dbName, "root")
			}

			callCtx := context.Background()
			if sc.CancelCaller {
				var cancel context.CancelFunc
				callCtx, cancel = context.WithCancel(callCtx)
				cancel()
			}
			resp, ok, miss, err := replayer.MatchWithEngineAndUserNoiseForTest(callCtx, zap.NewNop(), req, mm, dctx, eng, sc.UserNoise)
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Fatalf("MatchWithEngineAndUserNoiseForTest(%s): %v", sc.Name, err)
			}

			out := learnkit.Outcome{
				Served:      ok,
				Refused:     !ok,
				RefusalText: miss,
			}
			if ok {
				out.ResponseTag = mysqlLearnKitResponseTag(resp)
				out.ServedMockName = tagToName[out.ResponseTag]
				// Materialize the persisted YAML-reloaded mock state from MockManager
				// so learnkit's YAML round-trip and learning-off replay tests observe
				// the exact saved Spec.ReqBodyNoise & AutoLearnedNoise metadata stamp.
				// GetConsumedMocks drains consumedList, so concurrent session/wave
				// callers merge into a shared map preserving stamped noise entries.
				mergeConsumed := func(dst map[string]models.MockState, drained []models.MockState) []models.MockState {
					for _, st := range drained {
						if prev, exists := dst[st.Name]; exists && len(prev.ReqBodyNoise) > 0 && len(st.ReqBodyNoise) == 0 {
							continue
						}
						dst[st.Name] = st
					}
					merged := make([]models.MockState, 0, len(dst))
					for _, st := range dst {
						merged = append(merged, st)
					}
					return merged
				}
				var consumed []models.MockState
				if sessRef != nil {
					sessRef.mu.Lock()
					if sessRef.consumedByName == nil {
						sessRef.consumedByName = make(map[string]models.MockState)
					}
					consumed = mergeConsumed(sessRef.consumedByName, mm.GetConsumedMocks())
					sessRef.mu.Unlock()
				} else if waveRef != nil {
					waveRef.consumedMu.Lock()
					if waveRef.consumedByName == nil {
						waveRef.consumedByName = make(map[string]models.MockState)
					}
					consumed = mergeConsumed(waveRef.consumedByName, mm.GetConsumedMocks())
					waveRef.consumedMu.Unlock()
				} else {
					consumed = mm.GetConsumedMocks()
				}
				reloaded := persistAndReloadMySQLMocks(t, mocks, consumed)
				for _, rm := range reloaded {
					if rm != nil && (rm.Name == out.ServedMockName || (out.ServedMockName == "" && len(consumed) == 1 && rm.Name == consumed[0].Name)) {
						out.UpdatedMock = rm
						if out.ServedMockName == "" {
							out.ServedMockName = rm.Name
						}
						break
					}
				}
				if out.UpdatedMock == nil && out.ServedMockName != "" {
					out.UpdatedMock = mockByName[out.ServedMockName]
				}
				if out.UpdatedMock != nil && out.UpdatedMock.Spec.Metadata != nil {
					if rawStamp := out.UpdatedMock.Spec.Metadata[mocknoise.AutoLearnedNoiseMetaKey]; rawStamp != "" {
						origStamp := ""
						if orig := mockByName[out.ServedMockName]; orig != nil && orig.Spec.Metadata != nil {
							origStamp = orig.Spec.Metadata[mocknoise.AutoLearnedNoiseMetaKey]
						}
						if rawStamp != origStamp {
							origSet := make(map[string]struct{})
							for _, op := range models.SplitAutoLearnedNoiseStamp(origStamp) {
								origSet[op] = struct{}{}
							}
							var newlyLearned []string
							for _, np := range models.SplitAutoLearnedNoiseStamp(rawStamp) {
								if _, had := origSet[np]; !had {
									newlyLearned = append(newlyLearned, np)
								}
							}
							out.LearnedPaths = mysqlLearnKitResolvePaths(door, newlyLearned)
						}
					}
				}
			}
			return out
		},
	}

	learnkit.Run(t, adapter)
}

// TestMySQL_LearnServe_TwoElementListRefused verifies that:
// mocknoise.LearnServe refuses learning a 2-element list change (both when
// both elements change rec=[a,b] vs live=[c,d] and when only the first
// element changes rec=[a,b] vs live=[c,b]) across COM_STMT_EXECUTE and
// COM_QUERY without writing any learned noise mark.
func TestMySQL_LearnServe_TwoElementListRefused(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	winStart, winEnd := t0.Add(-time.Second), t0.Add(time.Minute)
	detectEng := replayer.NoiseEngineForTest(true, false)

	cases := []struct {
		name string
		rec  string
		live string
	}{
		{
			name: "two_elements_both_changed_ab_vs_cd",
			rec:  `["a","b"]`,
			live: `["c","d"]`,
		},
		{
			name: "two_elements_first_changed_ab_vs_cb",
			rec:  `["a","b"]`,
			live: `["c","b"]`,
		},
	}

	for _, tc := range cases {
		t.Run("com_stmt_execute/"+tc.name, func(t *testing.T) {
			const q = "INSERT INTO list_events (items, tier) VALUES (?, ?)"
			m := mkAutoLearnExecMockWithAuth("m-list-exec-"+tc.name, q, []mysql.Parameter{
				nbStrParam(tc.rec),
				nbStrParam("gold"),
			}, 1, t0, "shop", "root")
			mm := makeFilledExactMySQLManager(t, "tc-list-exec-"+tc.name, []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)

			req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
				nbStrParam(tc.live),
				nbStrParam("gold"),
			}, "shop", "root")
			_, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
			if err != nil {
				t.Fatalf("MatchWithEngineForTest(%s): %v", tc.name, err)
			}
			if ok {
				t.Fatalf("expected LearnServe to refuse 2-element list change %s -> %s, but served", tc.rec, tc.live)
			}
			if consumed := mm.GetConsumedMocks(); len(consumed) > 0 {
				t.Fatalf("refused 2-element list change must consume/learn nothing, got %v", consumed)
			}
		})

		t.Run("com_query/"+tc.name, func(t *testing.T) {
			recSQL := "INSERT INTO list_events (items, tier) VALUES ('" + tc.rec + "', 'gold')"
			liveSQL := "INSERT INTO list_events (items, tier) VALUES ('" + tc.live + "', 'gold')"
			m := mkAutoLearnQueryMock("m-list-query-"+tc.name, recSQL, 1, t0)
			mm := makeFilledExactMySQLManager(t, "tc-list-query-"+tc.name, []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)

			req, dctx := mkAutoLearnQueryLive(liveSQL)
			_, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
			if err != nil {
				t.Fatalf("MatchWithEngineForTest(%s): %v", tc.name, err)
			}
			if ok {
				t.Fatalf("expected LearnServe to refuse inline 2-element list change %s -> %s, but served", tc.rec, tc.live)
			}
			if consumed := mm.GetConsumedMocks(); len(consumed) > 0 {
				t.Fatalf("refused inline 2-element list change must consume/learn nothing, got %v", consumed)
			}
		})
	}
}

// TestMySQL_LearnServe_TestDirtyRefusesLearning verifies that:
// when the active open test window is marked dirty (testDirty=true via
// NoteLearnWindowDirty), LearnServe refuses to learn even a benign plain-word
// drift that learns cleanly when testDirty=false.
func TestMySQL_LearnServe_TestDirtyRefusesLearning(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	winStart, winEnd := t0.Add(-time.Second), t0.Add(time.Minute)
	detectEng := replayer.NoiseEngineForTest(true, false)

	const q = "INSERT INTO dirty_events (region, tier) VALUES (?, ?)"

	// Control: clean open test (testDirty=false) learns benign plain-word drift.
	mClean := mkAutoLearnExecMockWithAuth("m-clean-window", q, []mysql.Parameter{
		nbStrParam("frankfurt"),
		nbStrParam("gold"),
	}, 1, t0, "shop", "root")
	mmClean := makeFilledExactMySQLManager(t, "tc-clean-window", []*models.Mock{mClean}, []*models.Mock{mClean}, winStart, winEnd)
	reqClean, dctxClean := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
		nbStrParam("virginia"),
		nbStrParam("gold"),
	}, "shop", "root")
	if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqClean, mmClean, dctxClean, detectEng); err != nil || !ok {
		t.Fatalf("clean window control must learn benign drift (ok=%v err=%v miss=%s)", ok, err, miss)
	}
	reloadedClean := persistAndReloadMySQLMocks(t, []*models.Mock{mClean}, mmClean.GetConsumedMocks())
	if _, has := reloadedClean[0].Spec.ReqBodyNoise["body.parameters.0.value"]; !has {
		t.Fatalf("clean window control must persist learned noise on body.parameters.0.value, got %v", reloadedClean[0].Spec.ReqBodyNoise)
	}

	// Dirty open test (testDirty=true): identical benign drift MUST be refused
	// with zero learned noise across both COM_STMT_EXECUTE and COM_QUERY.
	t.Run("com_stmt_execute_dirty_refused", func(t *testing.T) {
		mDirty := mkAutoLearnExecMockWithAuth("m-dirty-exec", q, []mysql.Parameter{
			nbStrParam("frankfurt"),
			nbStrParam("gold"),
		}, 1, t0, "shop", "root")
		mmDirty := makeFilledExactMySQLManager(t, "tc-dirty-exec", []*models.Mock{mDirty}, []*models.Mock{mDirty}, winStart, winEnd)
		mmDirty.NoteLearnWindowDirty()

		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			nbStrParam("virginia"),
			nbStrParam("gold"),
		}, "shop", "root")
		_, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mmDirty, dctx, detectEng)
		if err != nil {
			t.Fatalf("MatchWithEngineForTest(dirty exec): %v", err)
		}
		if ok {
			t.Fatalf("testDirty=true must refuse learning benign plain-word drift on COM_STMT_EXECUTE")
		}
		if consumed := mmDirty.GetConsumedMocks(); len(consumed) > 0 {
			t.Fatalf("testDirty=true must consume/learn nothing, got %v", consumed)
		}
	})

	t.Run("com_query_dirty_refused", func(t *testing.T) {
		mDirtyQ := mkAutoLearnQueryMock("m-dirty-query", "INSERT INTO dirty_events (region, tier) VALUES ('frankfurt', 'gold')", 1, t0)
		mmDirtyQ := makeFilledExactMySQLManager(t, "tc-dirty-query", []*models.Mock{mDirtyQ}, []*models.Mock{mDirtyQ}, winStart, winEnd)
		mmDirtyQ.NoteLearnWindowDirty()

		reqQ, dctxQ := mkAutoLearnQueryLive("INSERT INTO dirty_events (region, tier) VALUES ('virginia', 'gold')")
		_, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqQ, mmDirtyQ, dctxQ, detectEng)
		if err != nil {
			t.Fatalf("MatchWithEngineForTest(dirty query): %v", err)
		}
		if ok {
			t.Fatalf("testDirty=true must refuse learning benign plain-word drift on COM_QUERY")
		}
		if consumed := mmDirtyQ.GetConsumedMocks(); len(consumed) > 0 {
			t.Fatalf("testDirty=true must consume/learn nothing on COM_QUERY, got %v", consumed)
		}
	})
}
