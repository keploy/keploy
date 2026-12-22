package testdb

import (
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func goldenTestCases() []*models.TestCase {
	at := time.Date(2026, 10, 22, 9, 0, 1, 500000000, time.UTC)
	httpTc := &models.TestCase{
		Version: models.GetVersion(), Kind: models.HTTP, Name: "post-url-1", Created: at.Unix(),
		HTTPReq: models.HTTPReq{Method: "POST", ProtoMajor: 1, ProtoMinor: 1, URL: "http://localhost:8080/url",
			Header: map[string]string{"Content-Type": "application/json"}, Body: `{"url":"https://example.com"}`, Timestamp: at},
		HTTPResp: models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json"},
			Body: `{"ts":1,"url":"http://localhost:8080/Lhr4BWAi"}`, Timestamp: at.Add(20 * time.Millisecond)},
		Curl:  "curl --request POST --url http://localhost:8080/url",
		Noise: map[string][]string{"body.ts": {}},
	}
	grpcTc := &models.TestCase{
		Version: models.GetVersion(), Kind: models.GRPC_EXPORT, Name: "test-2", Created: at.Unix(),
		GrpcReq: models.GrpcReq{
			Headers:   models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/orders.Orders/Get", ":method": "POST"}, OrdinaryHeaders: map[string]string{"content-type": "application/grpc"}},
			Body:      models.GrpcLengthPrefixedMessage{MessageLength: 4, DecodedData: "1: 42\n"},
			Timestamp: at.Add(time.Second),
		},
		GrpcResp: models.GrpcResp{
			Headers:   models.GrpcHeaders{PseudoHeaders: map[string]string{":status": "200"}, OrdinaryHeaders: map[string]string{"grpc-status": "0"}},
			Body:      models.GrpcLengthPrefixedMessage{MessageLength: 6, DecodedData: "1: \"ok\"\n"},
			Timestamp: at.Add(time.Second + 5*time.Millisecond),
		},
	}
	return []*models.TestCase{httpTc, grpcTc}
}
