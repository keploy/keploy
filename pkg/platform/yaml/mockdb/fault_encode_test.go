package mockdb

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.uber.org/zap"
)

// EncodeMock, EncodeMockJSON, encodeMockInPlace, and InsertMock validate faults
// on HTTP, HTTP/2, and gRPC mocks (refusing unknown kinds such as "bogus" and
// invalid combinations such as open_at_stop on reset) and return typed
// sentinels (ErrFaultUnsupported, ErrFaultInvalid, ErrMockInvalidKind) so API
// routes can answer 400 rather than 500.
func TestEncodeMockValidatesFaultsAndTagsInvalidKinds(t *testing.T) {
	at := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)
	mkHTTP := func(name string, f *models.Fault) *models.Mock {
		m := validHTTPMock(name, at)
		m.Spec.Fault = f
		return m
	}

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			// Exercise without a gRPC/HTTP2 enactor registered, matching api-server,
			// k8s-proxy, and plain OSS builds.
			withoutGRPCEnactor(t)
			models.UnregisterFaultEnactor(models.HTTP2)
			models.UnregisterHTTP2AfterHeadFaultEnactor()
			t.Cleanup(func() {
				models.UnregisterFaultEnactor(models.HTTP2)
				models.UnregisterHTTP2AfterHeadFaultEnactor()
			})

			t.Run("valid_grpc_fault_encodes_without_enactor", func(t *testing.T) {
				m := grpcFaultMock("g-valid", &models.Fault{Kind: models.FaultReset})
				doc, err := EncodeMock(m, zap.NewNop())
				if err != nil || doc.Kind != models.GRPCFault {
					t.Fatalf("EncodeMock(valid gRPC fault) = %+v, %v; want kind GrpcFault", doc, err)
				}
				jdoc, ok, err := EncodeMockJSON(m, zap.NewNop())
				if err != nil || !ok || jdoc.Kind != models.GRPCFault {
					t.Fatalf("EncodeMockJSON(valid gRPC fault) = %+v, ok=%v, err=%v; want kind GrpcFault", jdoc, ok, err)
				}
				ip, ok, err := encodeMockInPlace(m)
				if err != nil || !ok || ip.(*inPlaceDoc).Kind != models.GRPCFault {
					t.Fatalf("encodeMockInPlace(valid gRPC fault) = %+v, ok=%v, err=%v; want kind GrpcFault", ip, ok, err)
				}
			})

			t.Run("valid_http2_fault_encodes_without_enactor", func(t *testing.T) {
				cases := []struct {
					name string
					mock *models.Mock
				}{
					{
						name: "no_head_open_at_stop",
						mock: http2FaultMock("h2-oas", &models.Fault{
							Kind:       models.FaultTimeout,
							OpenAtStop: true,
							Observed:   "no answer by the recording's end",
						}),
					},
					{
						name: "after_head_head_only",
						mock: func() *models.Mock {
							m := http2FaultMock("h2-oas-ah", &models.Fault{
								Kind:       models.FaultTimeout,
								OpenAtStop: true,
								AfterHead:  true,
							})
							m.Spec.HTTP2Resp = &models.HTTP2Resp{
								StatusCode: 200,
								Headers:    map[string]string{"content-type": "text/event-stream"},
							}
							return m
						}(),
					},
					{
						name: "after_head_partial_body",
						mock: func() *models.Mock {
							m := http2FaultMock("h2-oas-ah-body", &models.Fault{
								Kind:       models.FaultTimeout,
								OpenAtStop: true,
								AfterHead:  true,
								BodyBytes:  15,
							})
							m.Spec.HTTP2Resp = &models.HTTP2Resp{
								StatusCode: 200,
								Headers:    map[string]string{"content-type": "text/event-stream", "content-length": "100"},
								Body:       "data: initial\n\n",
							}
							return m
						}(),
					},
				}
				for _, tc := range cases {
					t.Run(tc.name, func(t *testing.T) {
						doc, err := EncodeMock(tc.mock, zap.NewNop())
						if err != nil || doc.Kind != models.HTTP2Fault {
							t.Fatalf("EncodeMock(%s) = %+v, %v; want kind Http2Fault", tc.name, doc, err)
						}
						jdoc, ok, err := EncodeMockJSON(tc.mock, zap.NewNop())
						if err != nil || !ok || jdoc.Kind != models.HTTP2Fault {
							t.Fatalf("EncodeMockJSON(%s) = %+v, ok=%v, err=%v; want kind Http2Fault", tc.name, jdoc, ok, err)
						}
						ip, ok, err := encodeMockInPlace(tc.mock)
						if err != nil || !ok || ip.(*inPlaceDoc).Kind != models.HTTP2Fault {
							t.Fatalf("encodeMockInPlace(%s) = %+v, ok=%v, err=%v; want kind Http2Fault", tc.name, ip, ok, err)
						}
						for _, format := range []struct {
							name string
							f    yaml.Format
							env  string
						}{
							{"yaml", yaml.FormatYAML, "yaml"},
							{"json", yaml.FormatJSON, "json"},
							{"gob", yaml.FormatYAML, "gob"},
						} {
							t.Run("InsertMock_"+format.name, func(t *testing.T) {
								t.Setenv("KEPLOY_MOCK_FORMAT", format.env)
								ys := NewWithFormat(zap.NewNop(), t.TempDir(), "mocks", format.f)
								t.Cleanup(func() { _ = ys.Close() })
								cp := *tc.mock
								if err := ys.InsertMock(context.Background(), &cp, "ts-0"); err != nil {
									t.Fatalf("InsertMock(%s, %s) without enactor = %v, want nil", format.name, tc.name, err)
								}
							})
						}
					})
				}
			})

			faultCases := []struct {
				name string
				mock *models.Mock
				want error
			}{
				{"http_bogus_fault_kind", mkHTTP("h-bogus", &models.Fault{Kind: "bogus"}), models.ErrFaultUnsupported},
				{"http_reset_open_at_stop", mkHTTP("h-oas", &models.Fault{Kind: models.FaultReset, OpenAtStop: true}), models.ErrFaultInvalid},
				{"http_empty_fault_kind", mkHTTP("h-empty", &models.Fault{}), models.ErrFaultInvalid},
				{"http_messages_rejected", mkHTTP("h-msgs", &models.Fault{Kind: models.FaultReset, AfterHead: true, Messages: 1}), models.ErrFaultInvalid},
				{"grpc_bogus_fault_kind", grpcFaultMock("g-bogus", &models.Fault{Kind: "bogus"}), models.ErrFaultUnsupported},
				{"grpc_reset_open_at_stop", grpcFaultMock("g-oas", &models.Fault{Kind: models.FaultReset, OpenAtStop: true}), models.ErrFaultInvalid},
				{"grpc_eof_rejected", grpcFaultMock("g-eof", &models.Fault{Kind: models.FaultEOF}), models.ErrFaultInvalid},
				{"http2_bogus_fault_kind", http2FaultMock("h2-bogus", &models.Fault{Kind: "bogus"}), models.ErrFaultUnsupported},
				{"http2_empty_fault_kind", http2FaultMock("h2-empty", &models.Fault{}), models.ErrFaultInvalid},
				{"http2_reset_open_at_stop", http2FaultMock("h2-reset-oas", &models.Fault{Kind: models.FaultReset, OpenAtStop: true}), models.ErrFaultInvalid},
				{"http2_non_open_at_stop_timeout", http2FaultMock("h2-to", &models.Fault{Kind: models.FaultTimeout}), models.ErrFaultUnsupported},
				{"http2_messages_rejected", http2FaultMock("h2-msgs", &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true, Messages: 1}), models.ErrFaultInvalid},
				{"http2_after_head_chunked", func() *models.Mock {
					m := http2FaultMock("h2-ah-chunked", &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true, AfterHead: true, Chunked: true})
					m.Spec.HTTP2Resp = &models.HTTP2Resp{StatusCode: 200}
					return m
				}(), models.ErrFaultUnsupported},
				{"http2_after_head_trailers", func() *models.Mock {
					m := http2FaultMock("h2-ah-trailers", &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true, AfterHead: true})
					m.Spec.HTTP2Resp = &models.HTTP2Resp{StatusCode: 200, Trailers: map[string]string{"x-t": "1"}}
					return m
				}(), models.ErrFaultInvalid},
				{"disk_only_Http2Fault_with_fault", func() *models.Mock {
					m := http2FaultMock("disk-h2f", &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true})
					m.Kind = models.HTTP2Fault
					return m
				}(), models.ErrFaultUnsupported},
				{"mongo_fault_rejected", func() *models.Mock {
					m := pruneMongoMock(0)
					m.Spec.Fault = &models.Fault{Kind: models.FaultEOF}
					return m
				}(), models.ErrFaultUnsupported},
				{"disk_only_HttpFault_with_fault", func() *models.Mock {
					m := mkHTTP("disk-hf", &models.Fault{Kind: models.FaultTimeout})
					m.Kind = models.HTTPFault
					return m
				}(), models.ErrFaultUnsupported},
			}

			for _, tc := range faultCases {
				t.Run(tc.name, func(t *testing.T) {
					if _, err := EncodeMock(tc.mock, zap.NewNop()); !errors.Is(err, tc.want) {
						t.Fatalf("EncodeMock(%s) = %v, want errors.Is(_, %v)", tc.name, err, tc.want)
					}
					if _, _, err := EncodeMockJSON(tc.mock, zap.NewNop()); !errors.Is(err, tc.want) {
						t.Fatalf("EncodeMockJSON(%s) = %v, want errors.Is(_, %v)", tc.name, err, tc.want)
					}
					if _, _, err := encodeMockInPlace(tc.mock); !errors.Is(err, tc.want) {
						t.Fatalf("encodeMockInPlace(%s) = %v, want errors.Is(_, %v)", tc.name, err, tc.want)
					}
					for _, format := range []struct {
						name string
						f    yaml.Format
						env  string
					}{
						{"yaml", yaml.FormatYAML, "yaml"},
						{"json", yaml.FormatJSON, "json"},
						{"gob", yaml.FormatYAML, "gob"},
					} {
						t.Run("InsertMock_"+format.name, func(t *testing.T) {
							t.Setenv("KEPLOY_MOCK_FORMAT", format.env)
							ys := NewWithFormat(zap.NewNop(), t.TempDir(), "mocks", format.f)
							t.Cleanup(func() { _ = ys.Close() })
							cp := *tc.mock
							err := ys.InsertMock(context.Background(), &cp, "ts-0")
							if !errors.Is(err, models.ErrMockEncode) || !errors.Is(err, tc.want) {
								t.Fatalf("InsertMock(%s, %s) = %v, want ErrMockEncode + %v", format.name, tc.name, err, tc.want)
							}
						})
					}
				})
			}

			kindCases := []struct {
				name string
				mock *models.Mock
			}{
				{"unknown_kind_Bogus", &models.Mock{Version: models.GetVersion(), Kind: "Bogus", Name: "bad-kind"}},
				{"disk_only_HttpFault_no_fault", func() *models.Mock {
					m := mkHTTP("disk-hf-nil", nil)
					m.Kind = models.HTTPFault
					return m
				}()},
				{"disk_only_GrpcFault_no_fault", func() *models.Mock {
					m := grpcFaultMock("disk-gf-nil", nil)
					m.Kind = models.GRPCFault
					return m
				}()},
				{"disk_only_Http2Fault_no_fault", func() *models.Mock {
					m := http2FaultMock("disk-h2f-nil", nil)
					m.Kind = models.HTTP2Fault
					return m
				}()},
			}

			for _, tc := range kindCases {
				t.Run(tc.name, func(t *testing.T) {
					_, err := EncodeMock(tc.mock, zap.NewNop())
					if !errors.Is(err, models.ErrMockInvalidKind) {
						t.Fatalf("EncodeMock(%s) = %v, want ErrMockInvalidKind", tc.name, err)
					}
					if !strings.Contains(err.Error(), "type of mock is invalid") {
						t.Fatalf("EncodeMock(%s) = %q, want legacy substring \"type of mock is invalid\"", tc.name, err.Error())
					}
					for _, format := range []struct {
						name string
						f    yaml.Format
						env  string
					}{
						{"yaml", yaml.FormatYAML, "yaml"},
						{"json", yaml.FormatJSON, "json"},
					} {
						t.Run("InsertMock_"+format.name, func(t *testing.T) {
							t.Setenv("KEPLOY_MOCK_FORMAT", format.env)
							ys := NewWithFormat(zap.NewNop(), t.TempDir(), "mocks", format.f)
							t.Cleanup(func() { _ = ys.Close() })
							cp := *tc.mock
							err := ys.InsertMock(context.Background(), &cp, "ts-0")
							if !errors.Is(err, models.ErrMockEncode) || !errors.Is(err, models.ErrMockInvalidKind) {
								t.Fatalf("InsertMock(%s, %s) = %v, want ErrMockEncode + ErrMockInvalidKind", format.name, tc.name, err)
							}
						})
					}
				})
			}
		})
	}
}
