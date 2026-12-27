package http

import (
	"context"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

func TestEstimateMockBytes_MeasuresMongoAndHTTP2Payloads(t *testing.T) {
	const sixteenMB = 16 * 1024 * 1024

	bigMongoOpMsg := &models.Mock{
		Name: "mongo-getmore-16m",
		Kind: models.Mongo,
		Spec: models.MockSpec{
			MongoRequests: []models.MongoRequest{{
				Message: &models.MongoOpMessage{Sections: []string{`{"getMore":1}`}},
			}},
			MongoResponses: []models.MongoResponse{{
				Message: &models.MongoOpMessage{Sections: []string{strings.Repeat("x", sixteenMB)}},
			}},
		},
	}
	if got := estimateMockBytes(bigMongoOpMsg); got < sixteenMB {
		t.Fatalf("estimateMockBytes(MongoOpMessage 16MiB) = %d, want >= %d", got, sixteenMB)
	}

	bigMongoOpReply := &models.Mock{
		Name: "mongo-opreply-16m",
		Kind: models.Mongo,
		Spec: models.MockSpec{
			MongoResponses: []models.MongoResponse{{
				Message: &models.MongoOpReply{Documents: []string{strings.Repeat("y", sixteenMB)}},
			}},
		},
	}
	if got := estimateMockBytes(bigMongoOpReply); got < sixteenMB {
		t.Fatalf("estimateMockBytes(MongoOpReply 16MiB) = %d, want >= %d", got, sixteenMB)
	}

	bigMongoCompressed := &models.Mock{
		Name: "mongo-compressed-16m",
		Kind: models.Mongo,
		Spec: models.MockSpec{
			MongoResponses: []models.MongoResponse{{
				Message: &models.MongoOpCompressed{
					UncompressedSize: sixteenMB,
					CompressedData:   make([]byte, 1024),
				},
			}},
		},
	}
	if got := estimateMockBytes(bigMongoCompressed); got < sixteenMB {
		t.Fatalf("estimateMockBytes(MongoOpCompressed 16MiB) = %d, want >= %d", got, sixteenMB)
	}

	bigHTTP2 := &models.Mock{
		Name: "http2-10m",
		Kind: models.HTTP2,
		Spec: models.MockSpec{
			HTTP2Req:  &models.HTTP2Req{URL: "/v1/big", Body: "req"},
			HTTP2Resp: &models.HTTP2Resp{StatusCode: 200, Body: strings.Repeat("z", 10<<20)},
		},
	}
	if got := estimateMockBytes(bigHTTP2); got < 10<<20 {
		t.Fatalf("estimateMockBytes(HTTP2Resp 10MiB) = %d, want >= %d", got, 10<<20)
	}

	bigHTTP2Req := &models.Mock{
		Name: "http2-req-10m",
		Kind: models.HTTP2,
		Spec: models.MockSpec{
			HTTP2Req:  &models.HTTP2Req{URL: "/v1/upload", Body: strings.Repeat("q", 10<<20)},
			HTTP2Resp: &models.HTTP2Resp{StatusCode: 200, Body: "ok"},
		},
	}
	if got := estimateMockBytes(bigHTTP2Req); got < 10<<20 {
		t.Fatalf("estimateMockBytes(HTTP2Req 10MiB) = %d, want >= %d", got, 10<<20)
	}
	if b := nextStoreMocksBatch([]*models.Mock{bigHTTP2Req, bigHTTP2Req}); len(b) != 1 {
		t.Fatalf("nextStoreMocksBatch(2 x 10MiB HTTP2Req) packed %d mocks into one batch, want 1", len(b))
	}

	// Large MongoRequests across wire opcodes must also be measured so oversized
	// write/query batches never exceed the 8 MiB batch cap.
	mongoReqCases := []struct {
		name string
		msg  any
	}{
		{"MongoOpMessage", &models.MongoOpMessage{Sections: []string{strings.Repeat("a", sixteenMB)}}},
		{"MongoOpInsert", &models.MongoOpInsert{FullCollectionName: "db.coll", Documents: []string{strings.Repeat("b", sixteenMB)}}},
		{"MongoOpUpdate", &models.MongoOpUpdate{FullCollectionName: "db.coll", Selector: `{"_id":1}`, Update: strings.Repeat("c", sixteenMB)}},
		{"MongoOpQuery", &models.MongoOpQuery{FullCollectionName: "db.coll", Query: strings.Repeat("d", sixteenMB)}},
		{"MongoOpDelete", &models.MongoOpDelete{FullCollectionName: "db.coll", Selector: strings.Repeat("e", sixteenMB)}},
		{"MongoOpCompressed", &models.MongoOpCompressed{UncompressedSize: sixteenMB, CompressedData: make([]byte, 1024)}},
	}
	reqMocks := make([]*models.Mock, 0, len(mongoReqCases))
	for _, tc := range mongoReqCases {
		m := &models.Mock{
			Name: "mongo-req-" + tc.name,
			Kind: models.Mongo,
			Spec: models.MockSpec{
				MongoRequests: []models.MongoRequest{{Message: tc.msg}},
			},
		}
		if got := estimateMockBytes(m); got < sixteenMB {
			t.Fatalf("estimateMockBytes(MongoRequests/%s 16MiB) = %d, want >= %d", tc.name, got, sixteenMB)
		}
		reqMocks = append(reqMocks, m)
	}
	if b := nextStoreMocksBatch(reqMocks); len(b) != 1 {
		t.Fatalf("nextStoreMocksBatch(%d x 16MiB MongoRequests) packed %d mocks into one batch, want 1", len(reqMocks), len(b))
	}

	// Nil mock and nil / typed-nil Mongo wire messages must never panic.
	if got := estimateMockBytes(nil); got != 0 {
		t.Fatalf("estimateMockBytes(nil) = %d, want 0", got)
	}
	typedNilMock := &models.Mock{
		Name: "mongo-typed-nils",
		Kind: models.Mongo,
		Spec: models.MockSpec{
			MongoRequests: []models.MongoRequest{
				{Message: nil},
				{Message: (*models.MongoOpMessage)(nil)},
				{Message: (*models.MongoOpReply)(nil)},
				{Message: (*models.MongoOpQuery)(nil)},
				{Message: (*models.MongoOpInsert)(nil)},
				{Message: (*models.MongoOpUpdate)(nil)},
				{Message: (*models.MongoOpDelete)(nil)},
				{Message: (*models.MongoOpCompressed)(nil)},
			},
		},
	}
	if got := estimateMockBytes(typedNilMock); got <= 0 {
		t.Fatalf("estimateMockBytes(typed-nil MongoRequests) = %d, want > 0", got)
	}

	bigMySQL := &models.Mock{
		Name: "mysql-10m",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			MySQLResponses: []mysql.Response{{Payload: strings.Repeat("m", 10<<20)}},
		},
	}
	if got := estimateMockBytes(bigMySQL); got < 10<<20 {
		t.Fatalf("estimateMockBytes(MySQL 10MiB) = %d, want >= %d", got, 10<<20)
	}

	// nextStoreMocksBatch must put each 16 MiB Mongo mock in its own 1-mock
	// batch instead of packing hundreds together under the 8 MiB batch cap.
	many := []*models.Mock{bigMongoOpMsg, bigMongoOpReply, bigMongoCompressed}
	b := nextStoreMocksBatch(many)
	if len(b) != 1 {
		t.Fatalf("nextStoreMocksBatch(3 x 16MiB Mongo) packed %d mocks into one batch, want 1", len(b))
	}
}

func TestPrepareStoreMocksBatch_PrefetchCutoff2MiB(t *testing.T) {
	ctx := context.Background()
	var zw *zstd.Encoder
	release := func() {
		if zw != nil {
			_ = zw.Close()
			zw.Reset(nil)
			zw = nil
		}
	}
	defer release()

	makeMock := func(name string, bodyBytes int) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/x"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("a", bodyBytes)},
			},
		}
	}

	// <= 2 MiB: eligible for 1-batch-ahead prefetch and zstd encoder reuse.
	small := prepareStoreMocksBatch(ctx, 0, []*models.Mock{makeMock("small-1m", 1<<20)}, true, models.MockStreamEncodingZstd, &zw, release)
	if small.err != nil {
		t.Fatalf("small batch err: %v", small.err)
	}
	if small.noPrefetch || small.largeBatch {
		t.Fatalf("1 MiB batch got noPrefetch=%v largeBatch=%v, want false, false", small.noPrefetch, small.largeBatch)
	}
	if zw == nil {
		t.Fatalf("expected reusable zstd encoder for 1 MiB batch")
	}

	// > 2 MiB and <= 8 MiB: disables prefetch (noPrefetch=true) while still
	// under the 8 MiB largeBatch zstd-drop cutoff.
	med := prepareStoreMocksBatch(ctx, 1, []*models.Mock{makeMock("med-3m", (3<<20)+1024)}, true, models.MockStreamEncodingZstd, &zw, release)
	if med.err != nil {
		t.Fatalf("3 MiB batch err: %v", med.err)
	}
	if !med.noPrefetch || med.largeBatch {
		t.Fatalf("3 MiB batch got noPrefetch=%v largeBatch=%v, want true, false", med.noPrefetch, med.largeBatch)
	}

	// Low-estimate batch whose encoded gob size exceeds 2 MiB must still flip
	// noPrefetch=true via rawBytes check.
	hdrMock := makeMock("hdr-3m", 16)
	hdrMock.Spec.HTTPResp.Header = map[string]string{"X-Big": strings.Repeat("h", (3<<20)+1024)}
	hdr := prepareStoreMocksBatch(ctx, 2, []*models.Mock{hdrMock}, true, models.MockStreamEncodingZstd, &zw, release)
	if hdr.err != nil {
		t.Fatalf("3 MiB header batch err: %v", hdr.err)
	}
	if !hdr.noPrefetch || hdr.largeBatch {
		t.Fatalf("3 MiB header batch got noPrefetch=%v largeBatch=%v, want true, false", hdr.noPrefetch, hdr.largeBatch)
	}

	// > 8 MiB: sets both noPrefetch=true and largeBatch=true, dropping zw.
	big := prepareStoreMocksBatch(ctx, 3, []*models.Mock{makeMock("big-9m", (9<<20)+1024)}, true, models.MockStreamEncodingZstd, &zw, release)
	if big.err != nil {
		t.Fatalf("9 MiB batch err: %v", big.err)
	}
	if !big.noPrefetch || !big.largeBatch {
		t.Fatalf("9 MiB batch got noPrefetch=%v largeBatch=%v, want true, true", big.noPrefetch, big.largeBatch)
	}
	if zw != nil {
		t.Fatalf("expected reusable zstd encoder to be released on > 8 MiB batch")
	}
}
