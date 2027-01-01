package http

import (
	"context"
	"encoding/json"
	nethttp "net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/models/postgres"
	"go.uber.org/zap"
)

func TestEstimateMockBytes_HeadersMetadataAndProtocols(t *testing.T) {
	t.Run("HTTP headers and metadata are counted so batches split below 8 MiB", func(t *testing.T) {
		mk := func(i int) *models.Mock {
			return &models.Mock{
				Name: "http-big-headers",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{"big_meta": strings.Repeat("M", 256*1024)},
					HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/x", Header: map[string]string{"X-Req": strings.Repeat("H", 256*1024)}},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Header: map[string]string{"X-Resp": strings.Repeat("R", 256*1024)}, Body: "ok"},
				},
			}
		}
		est := estimateMockBytes(mk(0))
		require.GreaterOrEqual(t, est, 768*1024, "must include HTTP request/response headers and metadata")

		mocks := make([]*models.Mock, 20) // ~15 MiB total
		for i := range mocks {
			mocks[i] = mk(i)
		}
		chunk := nextStoreMocksBatch(mocks)
		require.Less(t, len(chunk), len(mocks), "15 MiB of header-heavy mocks must split across multiple batches")
		require.LessOrEqual(t, len(chunk), 11)
	})

	t.Run("PostgresV2, PostgresV3, HTTP2, gRPC streaming, Generic, MySQL, and DNS payloads are counted", func(t *testing.T) {
		pg2 := &models.Mock{
			Name: "pg2-big",
			Kind: models.PostgresV2,
			Spec: models.MockSpec{
				PostgresResponsesV2: []postgres.Response{{Payload: strings.Repeat("P", 512*1024)}},
			},
		}
		require.GreaterOrEqual(t, estimateMockBytes(pg2), 512*1024)

		pg3 := &models.Mock{
			Name: "pg3-big",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Type: "query",
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "SELECT * FROM big",
						Response: &models.PostgresV3Response{
							Rows: []models.PostgresV3Cells{
								{{Value: strings.Repeat("Q", 256*1024)}},
								{{Value: []byte(strings.Repeat("B", 256*1024))}},
							},
						},
					},
				},
			},
		}
		require.GreaterOrEqual(t, estimateMockBytes(pg3), 512*1024)

		grpcStream := &models.Mock{
			Name: "grpc-stream",
			Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				GRPCResp: &models.GrpcResp{
					Headers: models.GrpcHeaders{
						OrdinaryHeaders: map[string]string{"x-meta": strings.Repeat("G", 128*1024)},
					},
					AdditionalMessages: []models.GrpcLengthPrefixedMessage{
						{DecodedData: strings.Repeat("S", 256*1024)},
					},
				},
			},
		}
		require.GreaterOrEqual(t, estimateMockBytes(grpcStream), 384*1024)

		genericRedis := &models.Mock{
			Name: "redis-generic",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				GenericResponses: []models.Payload{
					{Message: []models.OutputBinary{{Data: strings.Repeat("R", 256*1024)}}},
				},
			},
		}
		require.GreaterOrEqual(t, estimateMockBytes(genericRedis), 256*1024)

		mysqlMock := &models.Mock{
			Name: "mysql-big",
			Kind: models.MySQL,
			Spec: models.MockSpec{
				MySQLResponses: []mysql.Response{
					{Payload: strings.Repeat("Y", 128*1024)},
				},
			},
		}
		require.GreaterOrEqual(t, estimateMockBytes(mysqlMock), 128*1024)

		dnsMock := &models.Mock{
			Name: "dns-answers",
			Kind: models.DNS,
			Spec: models.MockSpec{
				DNSReq:  &models.DNSReq{Name: "svc.internal."},
				DNSResp: &models.DNSResp{Answers: []string{strings.Repeat("A", 16*1024)}},
			},
		}
		require.GreaterOrEqual(t, estimateMockBytes(dnsMock), 16*1024)

		// Nil and empty partial mocks must not panic.
		require.Equal(t, 0, estimateMockBytes(nil))
		require.Greater(t, estimateMockBytes(&models.Mock{
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{},
				MongoRequests: []models.MongoRequest{
					{Message: (*models.MongoOpMessage)(nil)},
				},
			},
		}), 0)
	})
}

func TestStoreMocksBatched_HTTP507_FailsFastWithZeroRetriesAndZeroRestarts(t *testing.T) {
	prevBase := storeMocksRetryBaseDelay
	storeMocksRetryBaseDelay = time.Millisecond
	t.Cleanup(func() { storeMocksRetryBaseDelay = prevBase })

	for _, tc := range []struct {
		name     string
		failStep string
	}{
		{name: "begin returns 507", failStep: "begin"},
		{name: "batch returns 507", failStep: "batch"},
		{name: "commit returns 507", failStep: "commit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var beginHits, batchHits, commitHits atomic.Int32
			srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
				w.Header().Set(models.StoreMocksProtocolHeader, models.StoreMocksProtocolBatchedV1)
				w.Header().Set(models.AgentInstanceHeader, "inst-507")
				switch r.URL.Path {
				case "/agent/health":
					w.Header().Set("Accept-Encoding", models.MockStreamEncodingZstd)
					w.WriteHeader(nethttp.StatusOK)
				case "/agent/storemocks/begin":
					beginHits.Add(1)
					w.Header().Set("Content-Type", "application/json")
					if tc.failStep == "begin" {
						w.WriteHeader(nethttp.StatusInsufficientStorage)
						_ = json.NewEncoder(w).Encode(models.StoreMocksBeginResp{
							IsSuccess: false,
							ErrorMsg:  "storemocks begin: insufficient storage",
						})
						return
					}
					_ = json.NewEncoder(w).Encode(models.StoreMocksBeginResp{IsSuccess: true, StagingID: "stg-507"})
				case "/agent/storemocks/batch":
					batchHits.Add(1)
					w.Header().Set("Content-Type", "application/json")
					if tc.failStep == "batch" {
						w.WriteHeader(nethttp.StatusInsufficientStorage)
						_ = json.NewEncoder(w).Encode(models.StoreMocksBatchResp{
							IsSuccess: false,
							ErrorMsg:  "storemocks: on-disk mock spill failed and resident fallback exceeds memory budget",
						})
						return
					}
					_ = json.NewEncoder(w).Encode(models.StoreMocksBatchResp{IsSuccess: true, StagingID: "stg-507", Seq: 0, ExpectedSeq: 1, Ingested: 1})
				case "/agent/storemocks/commit":
					commitHits.Add(1)
					w.Header().Set("Content-Type", "application/json")
					if tc.failStep == "commit" {
						w.WriteHeader(nethttp.StatusInsufficientStorage)
						_ = json.NewEncoder(w).Encode(models.AgentResp{
							IsSuccess: false,
							ErrorMsg:  "storemocks commit: flush: no space left on device",
						})
						return
					}
					_ = json.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})
				case "/agent/storemocks/abort":
					w.WriteHeader(nethttp.StatusOK)
				default:
					w.WriteHeader(nethttp.StatusNotFound)
				}
			}))
			defer srv.Close()

			cfg := config.New()
			cfg.Agent.AgentURI = srv.URL + "/agent"
			client := &AgentClient{
				logger: zap.NewNop(),
				conf:   cfg,
				client: *srv.Client(),
			}
			mocks := []*models.Mock{{
				Name: "m-1",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/a"},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "ok"},
				},
			}}

			err := client.StoreMocks(context.Background(), mocks, nil)
			require.Error(t, err)
			require.Contains(t, err.Error(), "status 507")
			require.Equal(t, int32(1), beginHits.Load(), "HTTP 507 must not trigger staging restarts")
			switch tc.failStep {
			case "begin":
				require.Equal(t, int32(0), batchHits.Load(), "HTTP 507 on begin must not send batches")
				require.Equal(t, int32(0), commitHits.Load(), "HTTP 507 on begin must not call commit")
			case "batch":
				require.Equal(t, int32(1), batchHits.Load(), "HTTP 507 must not retry batches")
				require.Equal(t, int32(0), commitHits.Load())
			case "commit":
				require.Equal(t, int32(1), batchHits.Load(), "HTTP 507 must not retry batches")
				require.Equal(t, int32(1), commitHits.Load(), "HTTP 507 must not retry commit")
			}
		})
	}
}
