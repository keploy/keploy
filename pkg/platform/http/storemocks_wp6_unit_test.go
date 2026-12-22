package http

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/postgres"
)

func TestEstimateMockBytes_HeadersMetadataAndPostgres(t *testing.T) {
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

	t.Run("PostgresV2, PostgresV3, HTTP2, and gRPC streaming payloads are counted", func(t *testing.T) {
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
	})
}

func TestStoreMocksCommitTimeoutFor_ScalesWithCorpusSize(t *testing.T) {
	require.Equal(t, storeMocksBatchTimeout, storeMocksCommitTimeoutFor(10, 1024))

	// 25,620 mocks / 1.58 GiB should scale comfortably past 120s.
	large := storeMocksCommitTimeoutFor(25620, 1580<<20)
	require.Greater(t, large, 5*time.Minute)
	require.LessOrEqual(t, large, storeMocksCommitMaxWait)

	// Extreme corpus caps cleanly at storeMocksCommitMaxWait (10m).
	huge := storeMocksCommitTimeoutFor(500000, 32<<30)
	require.Equal(t, storeMocksCommitMaxWait, huge)
}
