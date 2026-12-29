package integrations

import (
	"crypto/sha256"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

type stubAllRecordedReqOnlyDB struct {
	MockMemDb
	mocks []*models.Mock
}

func (s *stubAllRecordedReqOnlyDB) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	for _, m := range s.mocks {
		mk := m
		if !visit(mk.Name, func() (*models.Mock, error) { return mk, nil }) {
			return false, nil
		}
	}
	return true, nil
}

func (s *stubAllRecordedReqOnlyDB) RangeAllRecordedSetRequestsOnly(_ MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return s.RangeAllRecordedSet(visit)
}

// TestBuildOriginIndex_LargeSpilledAnswersIndexListedIDsAllProtocols verifies
// that spilled answers larger than 1 MiB (2 MiB) across HTTP, MongoDB, MySQL,
// and gRPC are hydrated one ShallowCopy at a time so listed UUIDs stay known
// (UUID A recorded vs UUID B live is refused as VerdictDifferent, never
// silently served as VerdictAppMinted), skippedBodies stays empty (phrase
// matching stays active), and original spilled mocks are never mutated.
func TestBuildOriginIndex_LargeSpilledAnswersIndexListedIDsAllProtocols(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	pad := strings.Repeat("x", 2*1024*1024)

	cases := []struct {
		name  string
		uuidA string
		uuidB string
		make  func(uuidA, uuidB string, hydrates *atomic.Int32) *models.Mock
	}{
		{
			name:  "http_2mib",
			uuidA: "11111111-1111-4111-8111-111111111111",
			uuidB: "22222222-2222-4222-8222-222222222222",
			make: func(uuidA, uuidB string, hydrates *atomic.Int32) *models.Mock {
				body := `{"items":[{"id":"` + uuidA + `"},{"id":"` + uuidB + `"}],"pad":"` + pad + `"}`
				m := &models.Mock{
					Name: "http-2m",
					Kind: models.HTTP,
					Spec: models.MockSpec{
						HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/products"},
						ReqTimestampMock: base,
						ResTimestampMock: base.Add(time.Millisecond),
					},
				}
				m.SetSpilledPayload(func() (models.SpilledResponse, error) {
					hydrates.Add(1)
					return models.SpilledResponse{
						HTTP: &models.HTTPResp{StatusCode: 200, Body: body},
					}, nil
				}, int64(len(body)), sha256.Sum256([]byte(body)))
				return m
			},
		},
		{
			name:  "mongo_2mib",
			uuidA: "33333333-3333-4333-8333-333333333333",
			uuidB: "44444444-4444-4444-8444-444444444444",
			make: func(uuidA, uuidB string, hydrates *atomic.Int32) *models.Mock {
				doc := `{"items":["` + uuidA + `","` + uuidB + `"],"pad":"` + pad + `"}`
				m := &models.Mock{
					Name: "mongo-2m",
					Kind: models.Mongo,
					Spec: models.MockSpec{
						ReqTimestampMock: base,
						ResTimestampMock: base.Add(time.Millisecond),
					},
				}
				m.SetSpilledPayload(func() (models.SpilledResponse, error) {
					hydrates.Add(1)
					return models.SpilledResponse{
						Mongo: []models.MongoResponse{
							{
								Message: &models.MongoOpMessage{
									Sections: []string{doc},
								},
							},
						},
					}, nil
				}, int64(len(doc)), sha256.Sum256([]byte(doc)))
				return m
			},
		},
		{
			name:  "mysql_2mib",
			uuidA: "55555555-5555-4555-8555-555555555555",
			uuidB: "66666666-6666-4666-8666-666666666666",
			make: func(uuidA, uuidB string, hydrates *atomic.Int32) *models.Mock {
				m := &models.Mock{
					Name: "mysql-2m",
					Kind: models.MySQL,
					Spec: models.MockSpec{
						MySQLRequests: []mysql.Request{
							{
								PacketBundle: mysql.PacketBundle{
									Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
									Message: &mysql.QueryPacket{Query: "SELECT id, pad FROM products"},
								},
							},
						},
						ReqTimestampMock: base,
						ResTimestampMock: base.Add(time.Millisecond),
					},
				}
				m.SetSpilledPayload(func() (models.SpilledResponse, error) {
					hydrates.Add(1)
					return models.SpilledResponse{
						MySQL: []mysql.Response{
							{
								PacketBundle: mysql.PacketBundle{
									Header: &mysql.PacketInfo{Type: "MySQLTextResultSet"},
									Message: &mysql.TextResultSet{
										Columns: []*mysql.ColumnDefinition41{
											{Name: "id", Type: byte(mysql.FieldTypeString)},
											{Name: "pad", Type: byte(mysql.FieldTypeString)},
										},
										Rows: []*mysql.TextRow{
											{Values: []mysql.ColumnEntry{
												{Type: mysql.FieldTypeString, Name: "id", Value: uuidA},
												{Type: mysql.FieldTypeString, Name: "pad", Value: pad},
											}},
											{Values: []mysql.ColumnEntry{
												{Type: mysql.FieldTypeString, Name: "id", Value: uuidB},
												{Type: mysql.FieldTypeString, Name: "pad", Value: "ok"},
											}},
										},
									},
								},
							},
						},
					}, nil
				}, int64(len(pad)+128), sha256.Sum256([]byte("mysql-2m")))
				return m
			},
		},
		{
			name:  "grpc_2mib",
			uuidA: "77777777-7777-4777-8777-777777777777",
			uuidB: "88888888-8888-4888-8888-888888888888",
			make: func(uuidA, uuidB string, hydrates *atomic.Int32) *models.Mock {
				body := `1: {"` + uuidA + `"} 2: {"` + uuidB + `"} 3: {"` + pad + `"}`
				m := &models.Mock{
					Name: "grpc-2m",
					Kind: models.GRPC_EXPORT,
					Spec: models.MockSpec{
						GRPCReq: &models.GrpcReq{
							Headers: models.GrpcHeaders{
								PseudoHeaders: map[string]string{":path": "/svc.Catalog/List"},
							},
						},
						GRPCResp: &models.GrpcResp{
							Headers: models.GrpcHeaders{
								OrdinaryHeaders: map[string]string{"x-hdr-token": "hdr-inline-999"},
							},
						},
						ReqTimestampMock: base,
						ResTimestampMock: base.Add(time.Millisecond),
					},
				}
				m.SetSpilledPayload(func() (models.SpilledResponse, error) {
					hydrates.Add(1)
					return models.SpilledResponse{
						GRPC: &models.GrpcResp{
							Headers: models.GrpcHeaders{
								OrdinaryHeaders: map[string]string{"x-hdr-token": "hdr-inline-999"},
							},
							Body: models.GrpcLengthPrefixedMessage{DecodedData: body},
						},
					}, nil
				}, int64(len(body)), sha256.Sum256([]byte(body)))
				return m
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hydrates atomic.Int32
			mk := tc.make(tc.uuidA, tc.uuidB, &hydrates)
			res := buildOriginIndex(&stubAllRecordedReqOnlyDB{mocks: []*models.Mock{mk}})
			if res.incomplete || res.known == nil {
				t.Fatalf("buildOriginIndex returned incomplete=%v known=%v", res.incomplete, res.known != nil)
			}
			if got := hydrates.Load(); got != 1 {
				t.Fatalf("spilled 2 MiB mock hydrated %d times, want 1", got)
			}
			if len(res.skippedBodies) != 0 {
				t.Fatalf("skippedBodies = %v, want empty (must not disable phrase matching)", res.skippedBodies)
			}
			if !res.known.FromOutside(tc.uuidA) || !res.known.FromOutside(tc.uuidB) {
				t.Fatalf("listed UUIDs from 2 MiB spilled answer missing: A=%v B=%v",
					res.known.FromOutside(tc.uuidA), res.known.FromOutside(tc.uuidB))
			}
			if !mk.HasSpilledResponse() {
				t.Fatalf("buildOriginIndex mutated original spilled mock in place")
			}
			// Recorded uuidA vs live uuidB from the 2 MiB answer must be
			// judged VerdictDifferent (refused), never VerdictAppMinted.
			opts := dynamicval.Options{
				IsKnownValue: func(v string) bool { return res.known.FromOutside(v) },
			}
			v, _, _ := dynamicval.MatchFieldValueVerdict("product_id", tc.uuidA, tc.uuidB, opts)
			if v != dynamicval.VerdictDifferent {
				t.Fatalf("MatchFieldValueVerdict(uuidA, uuidB) = %v, want VerdictDifferent (refused)", v)
			}
		})
	}

	t.Run("hydrate_error_marks_index_incomplete", func(t *testing.T) {
		bad := &models.Mock{
			Name: "grpc-hydrate-err",
			Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(time.Millisecond),
			},
		}
		bad.SetSpilledPayload(func() (models.SpilledResponse, error) {
			return models.SpilledResponse{}, errors.New("corrupt spill blob")
		}, 2*1024*1024, sha256.Sum256([]byte("bad")))

		res := buildOriginIndex(&stubAllRecordedReqOnlyDB{mocks: []*models.Mock{bad}})
		if !res.incomplete {
			t.Fatalf("expected incomplete=true when spilled response hydration fails")
		}
	})
}
