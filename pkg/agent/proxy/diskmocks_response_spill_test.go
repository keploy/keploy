package proxy

import (
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func makeLargeMySQLResultSetMock(name string, rows int, ts time.Time) *models.Mock {
	rowList := make([]*mysql.TextRow, rows)
	payload := strings.Repeat("row-payload-0123456789abcdef-", 4)
	for i := range rowList {
		rowList[i] = &mysql.TextRow{
			Values: []mysql.ColumnEntry{
				{Type: mysql.FieldTypeString, Name: "val", Value: payload},
			},
		}
	}
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type": "data",
			},
			MySQLRequests: []mysql.Request{
				{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 20, SequenceID: 0},
							Type:   "COM_QUERY",
						},
						Message: &mysql.QueryPacket{Query: "SELECT val FROM big_tbl"},
					},
				},
			},
			MySQLResponses: []mysql.Response{
				{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 100, SequenceID: 1},
							Type:   "MySQLTextResultSet",
						},
						Message: &mysql.TextResultSet{
							Columns: []*mysql.ColumnDefinition41{
								{Name: "val", Type: byte(mysql.FieldTypeString)},
							},
							Rows: rowList,
						},
					},
				},
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(5 * time.Millisecond),
		},
	}
	m.DeriveLifetime()
	return m
}

func makeSmallMySQLOKMock(name string, ts time.Time) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type": "data",
			},
			MySQLRequests: []mysql.Request{
				{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 12, SequenceID: 0},
							Type:   "COM_QUERY",
						},
						Message: &mysql.QueryPacket{Query: "INSERT INTO t VALUES (1)"},
					},
				},
			},
			MySQLResponses: []mysql.Response{
				{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 7, SequenceID: 1},
							Type:   "OK_PACKET",
						},
						Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: 42},
					},
				},
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
	}
	m.DeriveLifetime()
	return m
}

func makeLargeGRPCMock(name string, bodyBytes int, ts time.Time) *models.Mock {
	body := `1: {"` + strings.Repeat("G", bodyBytes) + `"}`
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GRPC_EXPORT,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type": "data",
			},
			GRPCReq: &models.GrpcReq{
				Headers: models.GrpcHeaders{
					PseudoHeaders:   map[string]string{":path": "/svc.Big/Get", ":authority": "svc:50051"},
					OrdinaryHeaders: map[string]string{"content-type": "application/grpc"},
				},
				Body:      models.GrpcLengthPrefixedMessage{DecodedData: `1: {"req"}`},
				Timestamp: ts,
			},
			GRPCResp: &models.GrpcResp{
				Headers: models.GrpcHeaders{
					PseudoHeaders:   map[string]string{":status": "200"},
					OrdinaryHeaders: map[string]string{"content-type": "application/grpc", "x-trace": "t1"},
				},
				Trailers: models.GrpcHeaders{
					OrdinaryHeaders: map[string]string{"grpc-status": "0"},
				},
				Body:      models.GrpcLengthPrefixedMessage{DecodedData: body},
				Timestamp: ts.Add(5 * time.Millisecond),
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(5 * time.Millisecond),
		},
	}
	m.DeriveLifetime()
	return m
}

func TestDiskMocks_ScanDoesNotDecodeLargeMySQLOrGRPCAnswers(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	for _, compact := range []bool{false, true} {
		name := "flat"
		if compact {
			name = "compact"
		}
		t.Run(name, func(t *testing.T) {
			d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			defer func() { _ = d.Close() }()
			if compact {
				d.SetIndexBudget(1 << 20)
			}

			bigMySQL := makeLargeMySQLResultSetMock("mysql-big", 400, base)
			smallMySQL := makeSmallMySQLOKMock("mysql-small", base.Add(10*time.Millisecond))
			bigGRPC := makeLargeGRPCMock("grpc-big", 64*1024, base.Add(20*time.Millisecond))
			smallGRPC := makeLargeGRPCMock("grpc-small", 256, base.Add(30*time.Millisecond))

			wantMySQLBytes, wantMySQLDigest := models.ResponsePayloadDigest(bigMySQL)
			wantGRPCBytes, wantGRPCDigest := models.ResponsePayloadDigest(bigGRPC)

			for _, m := range []*models.Mock{bigMySQL, smallMySQL, bigGRPC, smallGRPC} {
				if err := d.Add(m); err != nil {
					t.Fatalf("Add(%s): %v", m.Name, err)
				}
			}

			if got := d.SpilledResponses(); got != 2 {
				t.Fatalf("SpilledResponses() = %d, want 2 (mysql-big + grpc-big)", got)
			}

			// 0. Explicit RequestsOnly scans over spilled MySQL+gRPC must decode 0 answer bytes.
			beforeScanBytes := d.DecodedAnswerBytes()
			var bigMySQLRef, bigGRPCRef *models.Mock
			if err := d.RangeKindRequestsOnly(models.MySQL, func(n string, load func() (*models.Mock, error)) bool {
				if n != "mysql-big" {
					return true
				}
				m, lerr := load()
				if lerr != nil {
					t.Fatalf("RangeKindRequestsOnly load(%s): %v", n, lerr)
				}
				bigMySQLRef = m
				return true
			}); err != nil {
				t.Fatalf("RangeKindRequestsOnly(big-only): %v", err)
			}
			if err := d.RangeAllRequestsOnly(func(n string, load func() (*models.Mock, error)) bool {
				if n != "grpc-big" {
					return true
				}
				m, lerr := load()
				if lerr != nil {
					t.Fatalf("RangeAllRequestsOnly load(%s): %v", n, lerr)
				}
				bigGRPCRef = m
				return true
			}); err != nil {
				t.Fatalf("RangeAllRequestsOnly(big-only): %v", err)
			}
			if got := d.DecodedAnswerBytes() - beforeScanBytes; got != 0 {
				t.Fatalf("DecodedAnswerBytes() after RequestsOnly scanning spilled MySQL+gRPC = %d, want 0", got)
			}
			if bigMySQLRef == nil || bigGRPCRef == nil {
				t.Fatalf("missing scanned refs: mysql=%v grpc=%v", bigMySQLRef != nil, bigGRPCRef != nil)
			}
			if err := bigMySQLRef.ShallowCopy().HydrateResponse(); err != nil {
				t.Fatalf("HydrateResponse(mysql-big): %v", err)
			}
			afterMySQLHydrate := d.DecodedAnswerBytes() - beforeScanBytes
			if afterMySQLHydrate < responseSpillMinBytes {
				t.Fatalf("DecodedAnswerBytes() after hydrating mysql-big = %d, want >= %d", afterMySQLHydrate, responseSpillMinBytes)
			}
			if err := bigGRPCRef.ShallowCopy().HydrateResponse(); err != nil {
				t.Fatalf("HydrateResponse(grpc-big): %v", err)
			}
			afterGRPCHydrate := d.DecodedAnswerBytes() - beforeScanBytes - afterMySQLHydrate
			if afterGRPCHydrate < 64*1024 {
				t.Fatalf("DecodedAnswerBytes() after hydrating grpc-big = %d, want >= 65536", afterGRPCHydrate)
			}

			// 1. RangeKindRequestsOnly(MySQL) keeps mysql-big spilled and mysql-small inline.
			seenKind := 0
			if err := d.RangeKindRequestsOnly(models.MySQL, func(n string, load func() (*models.Mock, error)) bool {
				m, lerr := load()
				if lerr != nil {
					t.Fatalf("RangeKindRequestsOnly load(%s): %v", n, lerr)
				}
				seenKind++
				switch n {
				case "mysql-big":
					if !m.HasSpilledResponse() || len(m.Spec.MySQLResponses) != 0 {
						t.Fatalf("RangeKindRequestsOnly(%s): spilled=%v respLen=%d, want spilled with 0", n, m.HasSpilledResponse(), len(m.Spec.MySQLResponses))
					}
					gotBytes, gotDigest, ok := m.ResponseDigest()
					if !ok || gotBytes != wantMySQLBytes || gotDigest != wantMySQLDigest {
						t.Fatalf("RangeKindRequestsOnly(%s): ResponseDigest = (%d, %x, %v), want (%d, %x, true)", n, gotBytes, gotDigest, ok, wantMySQLBytes, wantMySQLDigest)
					}
					cp := m.ShallowCopy()
					if err := cp.HydrateResponse(); err != nil {
						t.Fatalf("HydrateResponse(%s): %v", n, err)
					}
					rs, ok := cp.Spec.MySQLResponses[0].Message.(*mysql.TextResultSet)
					if !ok || rs == nil || len(rs.Rows) != 400 {
						t.Fatalf("hydrated %s: unexpected message %T rows=%v", n, cp.Spec.MySQLResponses[0].Message, rs)
					}
					if len(m.Spec.MySQLResponses) != 0 || !m.HasSpilledResponse() {
						t.Fatalf("hydrating ShallowCopy mutated original spilled mock %s", n)
					}
				case "mysql-small":
					if m.HasSpilledResponse() || len(m.Spec.MySQLResponses) != 1 {
						t.Fatalf("RangeKindRequestsOnly(%s): small MySQL mock must stay inline", n)
					}
				}
				return true
			}); err != nil {
				t.Fatalf("RangeKindRequestsOnly: %v", err)
			}
			if seenKind != 2 {
				t.Fatalf("RangeKindRequestsOnly visited %d mocks, want 2", seenKind)
			}

			// 2. RangeAllRequestsOnly keeps both spilled, preserving gRPC header shell.
			seenAll := map[string]bool{}
			if err := d.RangeAllRequestsOnly(func(n string, load func() (*models.Mock, error)) bool {
				m, lerr := load()
				if lerr != nil {
					t.Fatalf("RangeAllRequestsOnly load(%s): %v", n, lerr)
				}
				seenAll[n] = true
				switch n {
				case "mysql-big":
					if !m.HasSpilledResponse() || len(m.Spec.MySQLResponses) != 0 {
						t.Fatalf("RangeAllRequestsOnly(%s): spilled=%v respLen=%d", n, m.HasSpilledResponse(), len(m.Spec.MySQLResponses))
					}
				case "grpc-big":
					if !m.HasSpilledResponse() || m.Spec.GRPCResp == nil || m.Spec.GRPCResp.Body.DecodedData != "" {
						t.Fatalf("RangeAllRequestsOnly(%s): expected spilled shell with empty body", n)
					}
					if m.Spec.GRPCResp.Headers.OrdinaryHeaders["x-trace"] != "t1" || m.Spec.GRPCResp.Trailers.OrdinaryHeaders["grpc-status"] != "0" {
						t.Fatalf("RangeAllRequestsOnly(%s): shell headers/trailers lost", n)
					}
					gotBytes, gotDigest, ok := m.ResponseDigest()
					if !ok || gotBytes != wantGRPCBytes || gotDigest != wantGRPCDigest {
						t.Fatalf("RangeAllRequestsOnly(%s): ResponseDigest mismatch", n)
					}
					cp := m.ShallowCopy()
					if err := cp.HydrateResponse(); err != nil {
						t.Fatalf("HydrateResponse(%s): %v", n, err)
					}
					if cp.Spec.GRPCResp == nil || len(cp.Spec.GRPCResp.Body.DecodedData) < 64*1024 {
						t.Fatalf("hydrated %s: body len=%d, want >= 64KiB", n, len(cp.Spec.GRPCResp.Body.DecodedData))
					}
					if m.Spec.GRPCResp.Body.DecodedData != "" || !m.HasSpilledResponse() {
						t.Fatalf("hydrating ShallowCopy mutated original spilled gRPC mock")
					}
				case "grpc-small":
					if m.HasSpilledResponse() || m.Spec.GRPCResp == nil || len(m.Spec.GRPCResp.Body.DecodedData) < 256 {
						t.Fatalf("RangeAllRequestsOnly(%s): small gRPC mock must stay inline", n)
					}
				}
				return true
			}); err != nil {
				t.Fatalf("RangeAllRequestsOnly: %v", err)
			}
			if len(seenAll) != 4 {
				t.Fatalf("RangeAllRequestsOnly visited %d mocks, want 4", len(seenAll))
			}

			// 3. StreamRecordedRequestsOnly must keep mysql-big and grpc-big spilled.
			seenStream := 0
			if err := d.StreamRecordedRequestsOnly(func(m *models.Mock) bool {
				seenStream++
				if m.Name == "mysql-big" && (!m.HasSpilledResponse() || len(m.Spec.MySQLResponses) != 0) {
					t.Fatalf("StreamRecordedRequestsOnly(mysql-big): spilled=%v respLen=%d", m.HasSpilledResponse(), len(m.Spec.MySQLResponses))
				}
				if m.Name == "grpc-big" && (!m.HasSpilledResponse() || (m.Spec.GRPCResp != nil && m.Spec.GRPCResp.Body.DecodedData != "")) {
					t.Fatalf("StreamRecordedRequestsOnly(grpc-big): spilled=%v bodyLen=%d", m.HasSpilledResponse(), len(m.Spec.GRPCResp.Body.DecodedData))
				}
				return true
			}); err != nil {
				t.Fatalf("StreamRecordedRequestsOnly: %v", err)
			}
			if seenStream != 4 {
				t.Fatalf("StreamRecordedRequestsOnly visited %d mocks, want 4", seenStream)
			}

			// 4. DEFAULT readers (RangeKind, RangeAll, RangeRecordedBefore,
			//    StreamRecorded, LoadByNames) must ALL return WHOLE MySQL and
			//    gRPC recordings so no reader ever gets an empty answer.
			if err := d.RangeKind(models.MySQL, func(n string, load func() (*models.Mock, error)) bool {
				m, lerr := load()
				if lerr != nil {
					t.Fatalf("default RangeKind(%s): %v", n, lerr)
				}
				if n == "mysql-big" && (m.HasSpilledResponse() || len(m.Spec.MySQLResponses) != 1) {
					t.Fatalf("default RangeKind(mysql-big) must return full response, got spilled=%v len=%d", m.HasSpilledResponse(), len(m.Spec.MySQLResponses))
				}
				return true
			}); err != nil {
				t.Fatalf("default RangeKind: %v", err)
			}
			if err := d.RangeAll(func(n string, load func() (*models.Mock, error)) bool {
				m, lerr := load()
				if lerr != nil {
					t.Fatalf("default RangeAll(%s): %v", n, lerr)
				}
				if n == "mysql-big" && (m.HasSpilledResponse() || len(m.Spec.MySQLResponses) != 1) {
					t.Fatalf("default RangeAll(mysql-big) must return full response")
				}
				if n == "grpc-big" && (m.HasSpilledResponse() || m.Spec.GRPCResp == nil || len(m.Spec.GRPCResp.Body.DecodedData) < 64*1024) {
					t.Fatalf("default RangeAll(grpc-big) must return full response")
				}
				return true
			}); err != nil {
				t.Fatalf("default RangeAll: %v", err)
			}
			if err := d.RangeRecordedBefore(base.Add(time.Hour), func(m *models.Mock) bool {
				if m.Name == "mysql-big" && len(m.Spec.MySQLResponses) != 1 {
					t.Fatalf("default RangeRecordedBefore(mysql-big) must return full response")
				}
				if m.Name == "grpc-big" && (m.Spec.GRPCResp == nil || len(m.Spec.GRPCResp.Body.DecodedData) < 64*1024) {
					t.Fatalf("default RangeRecordedBefore(grpc-big) must return full response")
				}
				return true
			}); err != nil {
				t.Fatalf("default RangeRecordedBefore: %v", err)
			}
			loaded, err := d.LoadByNames([]string{"mysql-big", "grpc-big"})
			if err != nil {
				t.Fatalf("LoadByNames: %v", err)
			}
			if len(loaded) != 2 || len(loaded[0].Spec.MySQLResponses) != 1 || loaded[1].Spec.GRPCResp == nil || len(loaded[1].Spec.GRPCResp.Body.DecodedData) < 64*1024 {
				t.Fatalf("LoadByNames did not return full MySQL+gRPC responses")
			}
		})
	}
}

func TestDiskMocks_LargeSpilledResponseUsesStandaloneGobNoGiantLesson(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	defer func() { _ = d.Close() }()

	bigGRPC := makeLargeGRPCMock("grpc-512k", 512*1024, base)
	if err := d.Add(bigGRPC); err != nil {
		t.Fatalf("Add(grpc-512k): %v", err)
	}

	d.mu.Lock()
	for i, l := range d.records.lessons {
		if l.n > 64*1024 {
			d.mu.Unlock()
			t.Fatalf("lesson[%d] stored %d bytes (> 64 KiB) for large spilled response", i, l.n)
		}
	}
	encCap := d.records.encBuf.Cap()
	d.mu.Unlock()
	if encCap > maxPooledGobBufBytes {
		t.Fatalf("encBuf.Cap() = %d, want <= %d", encCap, maxPooledGobBufBytes)
	}

	var scanned *models.Mock
	if err := d.RangeAllRequestsOnly(func(n string, load func() (*models.Mock, error)) bool {
		if n == "grpc-512k" {
			m, lerr := load()
			if lerr != nil {
				t.Fatalf("RangeAllRequestsOnly load: %v", lerr)
			}
			scanned = m
		}
		return true
	}); err != nil {
		t.Fatalf("RangeAllRequestsOnly: %v", err)
	}
	if scanned == nil || !scanned.HasSpilledResponse() {
		t.Fatalf("expected spilled grpc-512k mock")
	}
	if got := d.DecodedAnswerBytes(); got != 0 {
		t.Fatalf("DecodedAnswerBytes after RequestsOnly scan = %d, want 0", got)
	}
	cp := scanned.ShallowCopy()
	if err := cp.HydrateResponse(); err != nil {
		t.Fatalf("HydrateResponse: %v", err)
	}
	if cp.Spec.GRPCResp == nil || len(cp.Spec.GRPCResp.Body.DecodedData) < 512*1024 {
		t.Fatalf("hydrated body len=%d, want >= 512 KiB", len(cp.Spec.GRPCResp.Body.DecodedData))
	}
	if got := d.DecodedAnswerBytes(); got < 512*1024 {
		t.Fatalf("DecodedAnswerBytes after hydrate = %d, want >= 512 KiB", got)
	}
}

// TestDiskMocks_2MiBRoundTrip_AllFourProtocols_StartTestGap verifies exact
// byte-for-byte response fidelity for 2 MiB HTTP, MongoDB, MySQL, and gRPC
// recordings across all three replay phases: app start (boot unfiltered
// RangeKind / LoadBefore), inside a test (LoadWindow / LoadByNames), and in
// the gap (MockManager.RangeRecordedSet / RangeAllRecordedSet).
func TestDiskMocks_2MiBRoundTrip_AllFourProtocols_StartTestGap(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	const twoMiB = 2 * 1024 * 1024
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	httpBody := "HTTP-START-" + strings.Repeat("H", twoMiB) + "-HTTP-END"
	mongoDoc := `{"start":"MONGO","pad":"` + strings.Repeat("M", twoMiB) + `","end":"DONE"}`
	mysqlVal := "MYSQL-START-" + strings.Repeat("S", twoMiB) + "-MYSQL-END"
	grpcBody := `1: {"GRPC-START-` + strings.Repeat("G", twoMiB) + `-GRPC-END"}`

	makeHTTP := func(name string, ts time.Time) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(), Name: name, Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/2m"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: httpBody},
				ReqTimestampMock: ts, ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
		m.DeriveLifetime()
		return m
	}
	makeMongo := func(name string, ts time.Time) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(), Name: name, Kind: models.Mongo,
			Spec: models.MockSpec{
				MongoResponses:   []models.MongoResponse{{Message: &models.MongoOpMessage{Sections: []string{mongoDoc}}}},
				ReqTimestampMock: ts, ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
		m.DeriveLifetime()
		return m
	}
	makeMySQL := func(name string, ts time.Time, session bool) *models.Mock {
		q := "SELECT v FROM big2m"
		meta := map[string]string{"type": "data"}
		if session {
			q = "SHOW VARIABLES"
			meta["type"] = "config"
		}
		m := &models.Mock{
			Version: models.GetVersion(), Name: name, Kind: models.MySQL,
			Spec: models.MockSpec{
				Metadata: meta,
				MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Query: q},
				}}},
				MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Type: "MySQLTextResultSet"},
					Message: &mysql.TextResultSet{
						Columns: []*mysql.ColumnDefinition41{{Name: "v", Type: byte(mysql.FieldTypeString)}},
						Rows:    []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeString, Name: "v", Value: mysqlVal}}}},
					},
				}}},
				ReqTimestampMock: ts, ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
		m.DeriveLifetime()
		return m
	}
	makeGRPC := func(name string, ts time.Time) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(), Name: name, Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "data"},
				GRPCReq: &models.GrpcReq{
					Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/svc.Big/Get"}},
				},
				GRPCResp: &models.GrpcResp{
					Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":status": "200"}},
					Body:    models.GrpcLengthPrefixedMessage{DecodedData: grpcBody},
				},
				ReqTimestampMock: ts, ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
		m.DeriveLifetime()
		return m
	}

	assertBytes := func(t *testing.T, phase string, m *models.Mock) {
		t.Helper()
		if m == nil {
			t.Fatalf("%s: nil mock", phase)
		}
		switch m.Kind {
		case models.HTTP:
			cp := m.ShallowCopy()
			if err := cp.HydrateResponse(); err != nil {
				t.Fatalf("%s HTTP hydrate: %v", phase, err)
			}
			if cp.Spec.HTTPResp == nil || cp.Spec.HTTPResp.Body != httpBody {
				t.Fatalf("%s HTTP body mismatch (len=%d)", phase, len(cp.Spec.HTTPResp.Body))
			}
		case models.Mongo:
			cp := m.ShallowCopy()
			if err := cp.HydrateResponse(); err != nil {
				t.Fatalf("%s Mongo hydrate: %v", phase, err)
			}
			if len(cp.Spec.MongoResponses) != 1 {
				t.Fatalf("%s Mongo len=%d", phase, len(cp.Spec.MongoResponses))
			}
			op, ok := cp.Spec.MongoResponses[0].Message.(*models.MongoOpMessage)
			if !ok || len(op.Sections) != 1 || op.Sections[0] != mongoDoc {
				t.Fatalf("%s Mongo doc mismatch", phase)
			}
		case models.MySQL:
			// Must arrive ALREADY hydrated by default (B1 guard).
			if m.HasSpilledResponse() || len(m.Spec.MySQLResponses) != 1 {
				t.Fatalf("%s MySQL must arrive hydrated by default (spilled=%v len=%d)", phase, m.HasSpilledResponse(), len(m.Spec.MySQLResponses))
			}
			rs, ok := m.Spec.MySQLResponses[0].Message.(*mysql.TextResultSet)
			if !ok || len(rs.Rows) != 1 || rs.Rows[0].Values[0].Value != mysqlVal {
				t.Fatalf("%s MySQL row bytes mismatch", phase)
			}
		case models.GRPC_EXPORT:
			// Must arrive ALREADY hydrated by default (B2 guard).
			if m.HasSpilledResponse() || m.Spec.GRPCResp == nil || m.Spec.GRPCResp.Body.DecodedData != grpcBody {
				t.Fatalf("%s gRPC must arrive hydrated by default (spilled=%v bodyLen=%d)", phase, m.HasSpilledResponse(), len(m.Spec.GRPCResp.Body.DecodedData))
			}
		}
	}

	unfDisk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("unfDisk: %v", err)
	}
	defer func() { _ = unfDisk.Close() }()
	// App-start 2 MiB MySQL session SHOW VARIABLES mock (B1 regression).
	if err := unfDisk.Add(makeMySQL("boot-mysql-show-vars", base, true)); err != nil {
		t.Fatalf("unfDisk.Add: %v", err)
	}

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("disk: %v", err)
	}
	defer func() { _ = disk.Close() }()
	// Startup band (t=1s), inside test window (t=10s..11s), and gap (t=20s).
	allMocks := []*models.Mock{
		makeHTTP("start-http", base.Add(1*time.Second)),
		makeMongo("start-mongo", base.Add(1*time.Second+time.Millisecond)),
		makeMySQL("start-mysql", base.Add(1*time.Second+2*time.Millisecond), false),
		makeGRPC("start-grpc", base.Add(1*time.Second+3*time.Millisecond)),

		makeHTTP("test-http", base.Add(10*time.Second)),
		makeMongo("test-mongo", base.Add(10*time.Second+time.Millisecond)),
		makeMySQL("test-mysql", base.Add(10*time.Second+2*time.Millisecond), false),
		makeGRPC("test-grpc", base.Add(10*time.Second+3*time.Millisecond)),

		makeHTTP("gap-http", base.Add(20*time.Second)),
		makeMongo("gap-mongo", base.Add(20*time.Second+time.Millisecond)),
		makeMySQL("gap-mysql", base.Add(20*time.Second+2*time.Millisecond), false),
		makeGRPC("gap-grpc", base.Add(20*time.Second+3*time.Millisecond)),
	}
	for _, m := range allMocks {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}

	// 1. App start: LoadBefore + MockManager boot unfiltered RangeKind (B1).
	before, err := disk.LoadBefore(base.Add(5 * time.Second))
	if err != nil || len(before) != 4 {
		t.Fatalf("LoadBefore = (%d, %v), want 4", len(before), err)
	}
	for _, m := range before {
		assertBytes(t, "app-start-LoadBefore", m)
	}
	mm := NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetRecordedOfKind(unfDisk.RangeKind)
	mm.SetMocksWithWindow(nil, nil, time.Time{}, time.Time{})
	bootStub := &models.Mock{
		Name:         "boot-mysql-show-vars",
		Kind:         models.MySQL,
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
	bootLoaded := mm.resolveAppStartDiskMock(&exactView{atAppStart: true}, nil, bootStub)
	if bootLoaded == nil {
		t.Fatalf("resolveAppStartDiskMock(MySQL) = nil, want boot-mysql-show-vars")
	}
	assertBytes(t, "app-start-bootUnfilteredMySQL", bootLoaded)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordedOfKindRequestsOnly(disk.RangeKindRequestsOnly)
	mm.SetRecordedAll(disk.RangeAll)
	mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
	mm.SetMocksWithWindow(nil, nil, time.Time{}, time.Time{})

	// 2. Inside a test: LoadWindow + LoadByNames.
	win, err := disk.LoadWindow(base.Add(9*time.Second), base.Add(12*time.Second))
	if err != nil || len(win) != 4 {
		t.Fatalf("LoadWindow = (%d, %v), want 4", len(win), err)
	}
	for _, m := range win {
		assertBytes(t, "in-test-LoadWindow", m)
	}
	byNames, err := disk.LoadByNames([]string{"test-http", "test-mongo", "test-mysql", "test-grpc"})
	if err != nil || len(byNames) != 4 {
		t.Fatalf("LoadByNames = (%d, %v), want 4", len(byNames), err)
	}
	for _, m := range byNames {
		assertBytes(t, "in-test-LoadByNames", m)
	}

	// 3. In the gap: MockManager.RangeRecordedSet (B2: gRPC whole-set exact serving)
	//    and RangeAllRecordedSet must deliver full 2 MiB answers by default.
	for _, kind := range []models.Kind{models.HTTP, models.Mongo, models.MySQL, models.GRPC_EXPORT} {
		seenGap := false
		whole, rerr := mm.RangeRecordedSet(kind, func(name string, load func() (*models.Mock, error)) bool {
			if !strings.HasPrefix(name, "gap-") {
				return true
			}
			m, lerr := load()
			if lerr != nil {
				t.Fatalf("RangeRecordedSet(%s) load %s: %v", kind, name, lerr)
			}
			assertBytes(t, "gap-RangeRecordedSet", m)
			seenGap = true
			return true
		})
		if !whole || rerr != nil || !seenGap {
			t.Fatalf("RangeRecordedSet(%s): whole=%v err=%v seenGap=%v", kind, whole, rerr, seenGap)
		}
	}
}

// TestDiskMocks_EstimatedDecodedBytesIncludesSpilledMySQLAndGRPC verifies that
// DiskMocks.EstimatedDecodedBytes and UnfilteredWindow.estimateAvgMockBytes
// include the spilled response bytes for MySQL and gRPC (which default readers
// hydrate into Go heap), while keeping HTTP and Mongo elided-record estimates
// unchanged.
func TestDiskMocks_EstimatedDecodedBytesIncludesSpilledMySQLAndGRPC(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	const exactStageWindowBudget = int64(32 << 20)

	t.Run("mysql_15MiB_trips_window_budget", func(t *testing.T) {
		const fifteenMiB = 15 << 20
		d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		defer func() { _ = d.Close() }()

		m := &models.Mock{
			Version: models.GetVersion(), Name: "mysql-15m", Kind: models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "data"},
				MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Query: "SELECT big FROM t"},
				}}},
				MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Type: "MySQLTextResultSet"},
					Message: &mysql.TextResultSet{
						Columns: []*mysql.ColumnDefinition41{{Name: "big", Type: byte(mysql.FieldTypeString)}},
						Rows: []*mysql.TextRow{{Values: []mysql.ColumnEntry{
							{Type: mysql.FieldTypeString, Name: "big", Value: strings.Repeat("M", fifteenMiB)},
						}}},
					},
				}}},
				ReqTimestampMock: base, ResTimestampMock: base.Add(time.Millisecond),
			},
		}
		m.DeriveLifetime()
		if err := d.Add(m); err != nil {
			t.Fatalf("Add(mysql-15m): %v", err)
		}

		wantMin := (int64(fifteenMiB) * 9) / 2
		est := d.EstimatedDecodedBytes()
		if est < wantMin || est <= exactStageWindowBudget {
			t.Fatalf("MySQL 15MiB EstimatedDecodedBytes = %d, want >= %d (> %d window threshold)", est, wantMin, exactStageWindowBudget)
		}
		win, err := NewUnfilteredWindow(d, exactStageWindowBudget, nil, zap.NewNop())
		if err != nil {
			t.Fatalf("NewUnfilteredWindow: %v", err)
		}
		if avg := win.estimateAvgMockBytes(); avg < wantMin {
			t.Fatalf("MySQL 15MiB UnfilteredWindow.estimateAvgMockBytes = %d, want >= %d", avg, wantMin)
		}
	})

	t.Run("grpc_16MiB_trips_window_budget", func(t *testing.T) {
		const sixteenMiB = 16 << 20
		d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		defer func() { _ = d.Close() }()

		if err := d.Add(makeLargeGRPCMock("grpc-16m", sixteenMiB, base)); err != nil {
			t.Fatalf("Add(grpc-16m): %v", err)
		}

		wantMin := (int64(sixteenMiB) * 9) / 2
		est := d.EstimatedDecodedBytes()
		if est < wantMin || est <= exactStageWindowBudget {
			t.Fatalf("gRPC 16MiB EstimatedDecodedBytes = %d, want >= %d (> %d window threshold)", est, wantMin, exactStageWindowBudget)
		}
		win, err := NewUnfilteredWindow(d, exactStageWindowBudget, nil, zap.NewNop())
		if err != nil {
			t.Fatalf("NewUnfilteredWindow: %v", err)
		}
		if avg := win.estimateAvgMockBytes(); avg < wantMin {
			t.Fatalf("gRPC 16MiB UnfilteredWindow.estimateAvgMockBytes = %d, want >= %d", avg, wantMin)
		}
	})

	t.Run("http_and_mongo_remain_elided_in_estimate", func(t *testing.T) {
		const twoMiB = 2 << 20
		d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		defer func() { _ = d.Close() }()

		hm := &models.Mock{
			Version: models.GetVersion(), Name: "http-2m", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/2m"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("H", twoMiB)},
				ReqTimestampMock: base, ResTimestampMock: base.Add(time.Millisecond),
			},
		}
		hm.DeriveLifetime()
		mm := &models.Mock{
			Version: models.GetVersion(), Name: "mongo-2m", Kind: models.Mongo,
			Spec: models.MockSpec{
				MongoResponses:   []models.MongoResponse{{Message: &models.MongoOpMessage{Sections: []string{strings.Repeat("M", twoMiB)}}}},
				ReqTimestampMock: base.Add(time.Second), ResTimestampMock: base.Add(time.Second + time.Millisecond),
			},
		}
		mm.DeriveLifetime()
		if err := d.Add(hm); err != nil {
			t.Fatalf("Add(http-2m): %v", err)
		}
		if err := d.Add(mm); err != nil {
			t.Fatalf("Add(mongo-2m): %v", err)
		}
		if est := d.EstimatedDecodedBytes(); est >= 1<<20 {
			t.Fatalf("HTTP+Mongo elided EstimatedDecodedBytes = %d, want < 1MiB", est)
		}
	})
}

// TestDiskMocks_SmallMySQLResultSetSkipsSpillAndDigest verifies that small
// MySQL result sets are rejected by size before encoding or hashing a separate
// spill blob, while large single-row and multi-row result sets still spill.
func TestDiskMocks_SmallMySQLResultSetSkipsSpillAndDigest(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	smallText := &models.Mock{
		Version: models.GetVersion(), Name: "mysql-small-text", Kind: models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "data"},
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Query: "SELECT id, name FROM users WHERE id = 1"},
			}}},
			MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Type: "MySQLTextResultSet"},
				Message: &mysql.TextResultSet{
					Columns: []*mysql.ColumnDefinition41{
						{Name: "id", Type: byte(mysql.FieldTypeLong)},
						{Name: "name", Type: byte(mysql.FieldTypeString)},
					},
					Rows: []*mysql.TextRow{{Values: []mysql.ColumnEntry{
						{Type: mysql.FieldTypeLong, Name: "id", Value: int64(1)},
						{Type: mysql.FieldTypeString, Name: "name", Value: "alice"},
					}}},
				},
			}}},
			ReqTimestampMock: base, ResTimestampMock: base.Add(time.Millisecond),
		},
	}
	smallText.DeriveLifetime()

	smallBin := &models.Mock{
		Version: models.GetVersion(), Name: "mysql-small-bin", Kind: models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "data"},
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{StatementID: 1},
			}}},
			MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Type: "MySQLBinaryProtocolResultSet"},
				Message: &mysql.BinaryProtocolResultSet{
					Columns: []*mysql.ColumnDefinition41{
						{Name: "id", Type: byte(mysql.FieldTypeLong)},
					},
					Rows: []*mysql.BinaryRow{{Values: []mysql.ColumnEntry{
						{Type: mysql.FieldTypeLong, Name: "id", Value: int64(7)},
					}}},
				},
			}}},
			ReqTimestampMock: base.Add(time.Second), ResTimestampMock: base.Add(time.Second + time.Millisecond),
		},
	}
	smallBin.DeriveLifetime()

	if mysqlResponseMayExceedSpillMin(smallText.Spec.MySQLResponses) {
		t.Fatalf("small TextResultSet should not trigger spill/digest pre-check")
	}
	if mysqlResponseMayExceedSpillMin(smallBin.Spec.MySQLResponses) {
		t.Fatalf("small BinaryProtocolResultSet should not trigger spill/digest pre-check")
	}

	largeText := makeLargeMySQLResultSetMock("mysql-large-text", 200, base.Add(2*time.Second))
	if !mysqlResponseMayExceedSpillMin(largeText.Spec.MySQLResponses) {
		t.Fatalf("large 200-row TextResultSet should trigger spill pre-check")
	}

	largeOneRow := &models.Mock{
		Version: models.GetVersion(), Name: "mysql-large-1row", Kind: models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "data"},
			MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Type: "MySQLBinaryProtocolResultSet"},
				Message: &mysql.BinaryProtocolResultSet{
					Columns: []*mysql.ColumnDefinition41{{Name: "blob", Type: byte(mysql.FieldTypeBLOB)}},
					Rows: []*mysql.BinaryRow{{Values: []mysql.ColumnEntry{
						{Type: mysql.FieldTypeBLOB, Name: "blob", Value: []byte(strings.Repeat("B", 16*1024))},
					}}},
				},
			}}},
			ReqTimestampMock: base.Add(3 * time.Second), ResTimestampMock: base.Add(3*time.Second + time.Millisecond),
		},
	}
	largeOneRow.DeriveLifetime()
	if !mysqlResponseMayExceedSpillMin(largeOneRow.Spec.MySQLResponses) {
		t.Fatalf("large 16KiB BinaryProtocolResultSet should trigger spill pre-check")
	}

	d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	defer func() { _ = d.Close() }()
	for _, m := range []*models.Mock{smallText, smallBin, largeText, largeOneRow} {
		if err := d.Add(m); err != nil {
			t.Fatalf("Add(%s): %v", m.Name, err)
		}
	}
	d.mu.Lock()
	smallTextOff := d.byName["mysql-small-text"].respOff
	smallBinOff := d.byName["mysql-small-bin"].respOff
	largeTextOff := d.byName["mysql-large-text"].respOff
	largeOneRowOff := d.byName["mysql-large-1row"].respOff
	d.mu.Unlock()
	if smallTextOff >= 0 || smallBinOff >= 0 {
		t.Fatalf("small MySQL result sets must stay inline, got respOff text=%d bin=%d", smallTextOff, smallBinOff)
	}
	if largeTextOff < 0 || largeOneRowOff < 0 {
		t.Fatalf("large MySQL result sets must spill, got respOff text=%d oneRow=%d", largeTextOff, largeOneRowOff)
	}
}
