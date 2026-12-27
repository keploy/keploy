package integrations

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// referenceIndexMockOriginSplit mirrors the unoptimized pre-change indexing
// path (separate Add*Scalar + Add*TokensFromText calls and strings.ToLower
// header checks, with no header memoization) to verify bit-for-bit equality of
// the frozen KnownSet.
func referenceIndexMockOriginSplit(reqKS, respKS *dynamicval.KnownSet, m *models.Mock) (bodySkipped bool) {
	if m == nil {
		return false
	}
	spec := &m.Spec
	if req := spec.HTTPReq; req != nil {
		reqKS.AddRequestTokensFromText(req.URL)
		for _, v := range req.URLParams {
			reqKS.AddRequestScalar(v)
			reqKS.AddRequestTokensFromText(v)
		}
		for _, v := range req.Header {
			reqKS.AddRequestScalar(v)
			reqKS.AddRequestTokensFromText(v)
		}
		for _, f := range req.Form {
			for _, v := range f.Values {
				reqKS.AddRequestScalar(v)
				reqKS.AddRequestTokensFromText(v)
			}
			for _, fc := range f.FileContents {
				if len(fc) > 0 {
					reqKS.AddRequestTokensFromText(string(fc))
				}
			}
		}
		if req.Binary != "" {
			indexMaybeBase64(reqKS, req.Binary, false)
		}
		if req.BodyRef.Path != "" {
			bodySkipped = true
		} else if req.BodyUndecoded && isNonIdentityContentEncoding(req.Header) {
			if isAWSChunkedOnly(req.Header) {
				raw := req.BodyRaw
				if len(raw) == 0 && req.Body != "" {
					raw = []byte(req.Body)
				}
				if decoded, ok := DecodeAWSChunked(raw); ok {
					if len(decoded) > 0 {
						reqKS.AddRequestTokensFromText(string(decoded))
					}
				} else {
					bodySkipped = true
				}
			} else {
				bodySkipped = true
			}
		} else {
			if req.Body != "" {
				reqKS.AddRequestTokensFromText(req.Body)
			}
			if len(req.BodyRaw) > 0 {
				reqKS.AddRequestTokensFromText(string(req.BodyRaw))
			}
		}
	}
	if resp := spec.HTTPResp; resp != nil {
		epKey := httpEndpointKey(spec.HTTPReq)
		for k, v := range resp.Header {
			if referenceIsTimeHeader(k) {
				continue
			}
			respKS.AddAnswerScalar(v)
			respKS.AddAnswerTokensFromText(v)
			referenceIndexResponseHeaderToken(respKS, epKey, k, v)
		}
		for _, chunk := range resp.StreamBody {
			for _, field := range chunk.Data {
				if field.Value != "" {
					respKS.AddAnswerScalar(field.Value)
					respKS.AddAnswerTokensFromText(field.Value)
					indexTokenAnswerJSON(respKS, epKey, field.Value)
				}
			}
		}
		if resp.Binary != "" {
			indexMaybeBase64(respKS, resp.Binary, true)
		}
		if resp.BodySkipped {
			bodySkipped = true
		} else if resp.BodyUndecoded && isNonIdentityContentEncoding(resp.Header) {
			if isAWSChunkedOnly(resp.Header) {
				raw := resp.BodyRaw
				if len(raw) == 0 && resp.Body != "" {
					raw = []byte(resp.Body)
				}
				if decoded, ok := DecodeAWSChunked(raw); ok {
					if len(decoded) > 0 {
						bodyStr := string(decoded)
						respKS.AddAnswerTokensFromText(bodyStr)
						indexTokenAnswerJSON(respKS, epKey, bodyStr)
					}
				} else {
					bodySkipped = true
				}
			} else {
				bodySkipped = true
			}
		} else {
			if resp.Body != "" {
				respKS.AddAnswerTokensFromText(resp.Body)
				indexTokenAnswerJSON(respKS, epKey, resp.Body)
			}
			if len(resp.BodyRaw) > 0 {
				bodyStr := string(resp.BodyRaw)
				respKS.AddAnswerTokensFromText(bodyStr)
				indexTokenAnswerJSON(respKS, epKey, bodyStr)
			}
		}
	}
	if req := spec.HTTP2Req; req != nil {
		reqKS.AddRequestTokensFromText(req.URL)
		if req.Authority != "" {
			reqKS.AddRequestScalar(req.Authority)
		}
		for _, v := range req.Headers {
			reqKS.AddRequestScalar(v)
			reqKS.AddRequestTokensFromText(v)
		}
		if req.Body != "" {
			reqKS.AddRequestTokensFromText(req.Body)
		}
	}
	if resp := spec.HTTP2Resp; resp != nil {
		epKey := http2EndpointKey(spec.HTTP2Req)
		for k, v := range resp.Headers {
			if referenceIsTimeHeader(k) {
				continue
			}
			respKS.AddAnswerScalar(v)
			respKS.AddAnswerTokensFromText(v)
			referenceIndexResponseHeaderToken(respKS, epKey, k, v)
		}
		for k, v := range resp.Trailers {
			if referenceIsTimeHeader(k) {
				continue
			}
			respKS.AddAnswerScalar(v)
			respKS.AddAnswerTokensFromText(v)
			referenceIndexResponseHeaderToken(respKS, epKey, k, v)
		}
		if resp.Body != "" {
			respKS.AddAnswerTokensFromText(resp.Body)
			indexTokenAnswerJSON(respKS, epKey, resp.Body)
		}
	}
	if req := spec.GRPCReq; req != nil {
		for _, v := range req.Headers.PseudoHeaders {
			reqKS.AddRequestScalar(v)
			reqKS.AddRequestTokensFromText(v)
		}
		for _, v := range req.Headers.OrdinaryHeaders {
			reqKS.AddRequestScalar(v)
			reqKS.AddRequestTokensFromText(v)
		}
		if req.Body.DecodedData != "" {
			reqKS.AddRequestTokensFromText(req.Body.DecodedData)
		}
		for i := range req.AdditionalMessages {
			if req.AdditionalMessages[i].DecodedData != "" {
				reqKS.AddRequestTokensFromText(req.AdditionalMessages[i].DecodedData)
			}
		}
	}
	if resp := spec.GRPCResp; resp != nil {
		epKey := grpcEndpointKey(spec.GRPCReq)
		for _, hdrs := range []map[string]string{
			resp.Headers.PseudoHeaders,
			resp.Headers.OrdinaryHeaders,
			resp.Trailers.PseudoHeaders,
			resp.Trailers.OrdinaryHeaders,
		} {
			for k, v := range hdrs {
				if referenceIsTimeHeader(k) {
					continue
				}
				respKS.AddAnswerScalar(v)
				respKS.AddAnswerTokensFromText(v)
				referenceIndexResponseHeaderToken(respKS, epKey, k, v)
			}
		}
		if resp.Body.DecodedData != "" {
			respKS.AddAnswerTokensFromText(resp.Body.DecodedData)
			indexTokenAnswerJSON(respKS, epKey, resp.Body.DecodedData)
		}
		for i := range resp.AdditionalMessages {
			if d := resp.AdditionalMessages[i].DecodedData; d != "" {
				respKS.AddAnswerTokensFromText(d)
				indexTokenAnswerJSON(respKS, epKey, d)
			}
		}
		if resp.BodySkipped || resp.OmittedMessages > 0 {
			bodySkipped = true
		}
	}
	for i := range spec.GenericRequests {
		indexGenericPayload(reqKS, &spec.GenericRequests[i], false)
	}
	for i := range spec.GenericResponses {
		indexGenericPayload(respKS, &spec.GenericResponses[i], true)
	}
	for i := range spec.MongoRequests {
		indexMongoMessage(reqKS, spec.MongoRequests[i].Message, false)
	}
	for i := range spec.MongoResponses {
		indexMongoMessage(respKS, spec.MongoResponses[i].Message, true)
	}
	for i := range spec.MySQLRequests {
		indexMySQLMessage(reqKS, spec.MySQLRequests[i].Message, false)
	}
	for i := range spec.MySQLResponses {
		if spec.MySQLResponses[i].Payload != "" {
			indexMaybeBase64(respKS, spec.MySQLResponses[i].Payload, true)
		}
		indexMySQLMessage(respKS, spec.MySQLResponses[i].Message, true)
	}
	for i := range spec.PostgresRequestsV2 {
		for j := range spec.PostgresRequestsV2[i].Packets {
			indexAnyDecoded(reqKS, spec.PostgresRequestsV2[i].Packets[j].Message, false, 0)
		}
	}
	for i := range spec.PostgresResponsesV2 {
		if spec.PostgresResponsesV2[i].Payload != "" {
			indexMaybeBase64(respKS, spec.PostgresResponsesV2[i].Payload, true)
		}
		for j := range spec.PostgresResponsesV2[i].Packets {
			indexAnyDecoded(respKS, spec.PostgresResponsesV2[i].Packets[j].Message, true, 0)
		}
	}
	if pg3 := spec.PostgresV3; pg3 != nil {
		indexPostgresV3(reqKS, respKS, pg3)
	}
	if req := spec.DNSReq; req != nil && req.Name != "" {
		reqKS.AddRequestScalar(req.Name)
		reqKS.AddRequestTokensFromText(req.Name)
	}
	if resp := spec.DNSResp; resp != nil {
		for _, a := range resp.Answers {
			respKS.AddAnswerScalar(a)
			respKS.AddAnswerTokensFromText(a)
		}
		for _, ns := range resp.Ns {
			respKS.AddAnswerScalar(ns)
			respKS.AddAnswerTokensFromText(ns)
		}
		for _, ex := range resp.Extra {
			respKS.AddAnswerScalar(ex)
			respKS.AddAnswerTokensFromText(ex)
		}
	}
	return bodySkipped
}

func referenceIsTimeHeader(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "date", "expires", "last-modified", "if-modified-since", "if-unmodified-since":
		return true
	}
	return false
}

func referenceIndexResponseHeaderToken(ks *dynamicval.KnownSet, epKey, headerName, value string) {
	if epKey == "" || value == "" {
		return
	}
	switch strings.ToLower(strings.TrimSpace(headerName)) {
	case "set-cookie":
		part := value
		if semi := strings.IndexByte(part, ';'); semi >= 0 {
			part = part[:semi]
		}
		if eq := strings.IndexByte(part, '='); eq >= 0 {
			tok := strings.Trim(strings.TrimSpace(part[eq+1:]), `"`)
			if len(tok) >= 6 {
				ks.AddTokenAnswer(epKey, tok)
			}
		}
	case "authorization", "x-auth-token", "x-session-token", "x-access-token":
		tok := strings.TrimSpace(value)
		if sp := strings.IndexByte(tok, ' '); sp > 0 {
			tok = strings.TrimSpace(tok[sp+1:])
		}
		if len(tok) >= 6 {
			ks.AddTokenAnswer(epKey, tok)
		}
	}
}

func referenceBuildOriginIndex(mocks []*models.Mock) *OriginIndexSnapshot {
	ks := dynamicval.NewKnownSet()
	seen := make(map[[16]byte]struct{}, len(mocks))
	var skipped []string
	overflow := 0
	var seq int64
	for _, m := range mocks {
		if m == nil {
			continue
		}
		if m.Name != "" {
			key := originMockNameKey(m.Name)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
		}
		seq++
		reqOrd, respOrd := mockOriginOrders(m, seq)
		reqKS := dynamicval.NewKnownSet()
		respKS := dynamicval.NewKnownSet()
		bodySkipped := referenceIndexMockOriginSplit(reqKS, respKS, m)
		if bodySkipped {
			name := m.Name
			if name == "" {
				name = "(unnamed)"
			}
			if len(skipped) < maxSkippedBodyNames {
				skipped = append(skipped, name)
			} else {
				overflow++
			}
			ks.MarkPhraseCut("skipped or undecodable body")
		}
		ks.MergeMockOriginAtStream(reqKS, respKS, reqOrd, respOrd, isStreamingAnswerMock(m))
	}
	ks.Freeze()
	if overflow > 0 {
		skipped = append(skipped, fmt.Sprintf("... (+%d more)", overflow))
	}
	return &OriginIndexSnapshot{
		known:         ks,
		skippedBodies: skipped,
	}
}

func assertSnapshotsBitEqual(t *testing.T, label string, got, want *OriginIndexSnapshot) {
	t.Helper()
	if got.Incomplete() != want.Incomplete() {
		t.Fatalf("%s: Incomplete mismatch: got=%v want=%v", label, got.Incomplete(), want.Incomplete())
	}
	if !slices.Equal(got.SkippedBodies(), want.SkippedBodies()) {
		t.Fatalf("%s: SkippedBodies mismatch: got=%v want=%v", label, got.SkippedBodies(), want.SkippedBodies())
	}
	if !got.KnownSet().EqualFrozen(want.KnownSet()) {
		gOut, gRec := got.KnownSet().HashCount()
		wOut, wRec := want.KnownSet().HashCount()
		t.Fatalf("%s: frozen KnownSet mismatch: got(outside=%d,recorded=%d) want(outside=%d,recorded=%d)",
			label, gOut, gRec, wOut, wRec)
	}
}

func buildWithOriginIndexBatches(mocks []*models.Mock, batchSize int) *OriginIndexSnapshot {
	b := NewOriginIndexBuilder()
	if batchSize <= 1 {
		for _, m := range mocks {
			b.AddMock(m, m.Name)
		}
		return b.Freeze()
	}
	for off := 0; off < len(mocks); off += batchSize {
		end := off + batchSize
		if end > len(mocks) {
			end = len(mocks)
		}
		b.AddBatch(mocks[off:end], nil)
	}
	return b.Freeze()
}

func generate10KHTTPMocks(base time.Time) []*models.Mock {
	const n = 10000
	mocks := make([]*models.Mock, n)
	timeHdrs := []string{"Date", "date", "  Expires  ", "Last-Modified", "IF-MODIFIED-SINCE", "if-unmodified-since"}
	tokenHdrs := []string{"Set-Cookie", "Authorization", "X-Auth-Token", "X-Session-Token", "X-Access-Token"}
	for i := 0; i < n; i++ {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		reqHdr := map[string]string{
			"Host":            "127.0.0.1:8080",
			"User-Agent":      "Go-http-client/1.1",
			"Accept-Encoding": "gzip",
			"Content-Type":    "application/json",
		}
		respHdr := map[string]string{
			"Content-Type":  "application/json; charset=utf-8",
			"Cache-Control": "no-cache, max-age=0",
			"Connection":    "keep-alive",
			timeHdrs[i%len(timeHdrs)]: "Sun, 27 Dec 2026 05:00:00 GMT",
		}
		// Exceed 256 distinct header values across the corpus while keeping
		// common transport headers repeated across all 10,000 recordings.
		if i < 300 {
			reqHdr["X-Distinct-Req"] = fmt.Sprintf("  ReqHdrVal-%04d  ", i)
			respHdr["X-Distinct-Resp"] = fmt.Sprintf("RespHdrVal-%04d", i)
		}
		if i%10 == 0 {
			reqHdr["X-Trace-Shared"] = fmt.Sprintf("shared-tok-%06d", i)
		}
		if i%17 == 0 {
			th := tokenHdrs[(i/17)%len(tokenHdrs)]
			if th == "Set-Cookie" {
				respHdr[th] = fmt.Sprintf("sid=cookieval%06d; Path=/; HttpOnly", i)
			} else {
				respHdr[th] = fmt.Sprintf("Bearer authtok%06d", i)
			}
		}
		// Put a value first in a request and later in a response, and vice versa.
		reqBody := fmt.Sprintf(`{"id":"req-%06d","shared":"shared-tok-%06d","date":"2026-12-27"}`, i, (i/10)*10)
		respBody := fmt.Sprintf(`{"item":"resp-%06d","owner":"Alice Smith"}`, i)
		if i == 100 {
			reqHdr["X-Order-Test"] = "order-req-first-999999"
		}
		if i == 200 {
			respHdr["X-Order-Test"] = "order-req-first-999999"
			respHdr["X-Resp-First"] = "order-resp-first-888888"
		}
		if i == 300 {
			reqHdr["X-Resp-First"] = "order-resp-first-888888"
		}
		mocks[i] = &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    fmt.Sprintf("http-mock-%05d", i),
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method:    models.Method("POST"),
					URL:       fmt.Sprintf("http://127.0.0.1:8080/api/v1/items/%d?tag=alpha", i),
					URLParams: map[string]string{"tag": "alpha", "page": fmt.Sprintf("%d", i%5)},
					Header:    reqHdr,
					Body:      reqBody,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     respHdr,
					Body:       respBody,
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(300 * time.Microsecond),
			},
		}
	}
	return mocks
}

func generate10KMySQLMocks(base time.Time) []*models.Mock {
	const n = 10000
	mocks := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		mocks[i] = &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    fmt.Sprintf("mysql-mock-%05d", i),
			Spec: models.MockSpec{
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Message: &mysql.QueryPacket{
							Query: fmt.Sprintf("SELECT id, name FROM items WHERE ref = 'myreq-%06d' AND dt = '2026-12-27'", i),
						},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Message: &mysql.TextResultSet{
							Rows: []*mysql.TextRow{{
								Values: []mysql.ColumnEntry{
									{Name: "id", Value: fmt.Sprintf("myresp-%06d", i)},
									{Name: "name", Value: "Widget Order"},
								},
							}},
						},
					},
				}},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(300 * time.Microsecond),
			},
		}
	}
	return mocks
}

func generate10KPostgresMocks(base time.Time) []*models.Mock {
	const n = 10000
	mocks := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		mocks[i] = &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.PostgresV3,
			Name:    fmt.Sprintf("pg-mock-%05d", i),
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "SELECT id, label FROM ledger WHERE trace_id = $1",
						BindValues:    models.PostgresV3Cells{{Value: fmt.Sprintf("pgreq-%06d", i)}},
						Response: &models.PostgresV3Response{
							Rows: []models.PostgresV3Cells{{
								{Value: fmt.Sprintf("pgresp-%06d", i)},
								{Value: "2026-12-27"},
							}},
						},
					},
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(300 * time.Microsecond),
			},
		}
	}
	return mocks
}

func generate10KGRPCMocks(base time.Time) []*models.Mock {
	const n = 10000
	mocks := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		reqOrd := map[string]string{
			"content-type": "application/grpc",
			"user-agent":   "grpc-go/1.60.0",
		}
		respOrd := map[string]string{
			"content-type": "application/grpc",
			"Date":         "Sun, 27 Dec 2026 05:00:00 GMT",
		}
		if i < 300 {
			reqOrd["x-grpc-dist"] = fmt.Sprintf("grpc-hdr-%04d", i)
		}
		mocks[i] = &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GRPC_EXPORT,
			Name:    fmt.Sprintf("grpc-mock-%05d", i),
			Spec: models.MockSpec{
				GRPCReq: &models.GrpcReq{
					Headers: models.GrpcHeaders{
						PseudoHeaders:   map[string]string{":path": "/svc.Orders/Get"},
						OrdinaryHeaders: reqOrd,
					},
					Body: models.GrpcLengthPrefixedMessage{
						DecodedData: fmt.Sprintf(`{"req_id":"grpcreq-%06d"}`, i),
					},
				},
				GRPCResp: &models.GrpcResp{
					Headers: models.GrpcHeaders{
						PseudoHeaders:   map[string]string{":status": "200"},
						OrdinaryHeaders: respOrd,
					},
					Body: models.GrpcLengthPrefixedMessage{
						DecodedData: fmt.Sprintf(`{"resp_id":"grpcresp-%06d"}`, i),
					},
					Trailers: models.GrpcHeaders{
						OrdinaryHeaders: map[string]string{"grpc-status": "0"},
					},
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(300 * time.Microsecond),
			},
		}
	}
	return mocks
}

func generate10KMongoMocks(base time.Time) []*models.Mock {
	const n = 10000
	mocks := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		mocks[i] = &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.Mongo,
			Name:    fmt.Sprintf("mongo-mock-%05d", i),
			Spec: models.MockSpec{
				MongoRequests: []models.MongoRequest{{
					Message: &models.MongoOpMessage{
						Sections: []string{fmt.Sprintf(`{ SectionSingle msg: {"find":"items","filter":{"ref":"507f1f77bcf86c%010d"},"$db":"app"} }`, i)},
					},
				}},
				MongoResponses: []models.MongoResponse{{
					Message: &models.MongoOpMessage{
						Sections: []string{fmt.Sprintf(`{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"607f1f77bcf86c%010d","day":"2026-12-27"}]},"ok":1} }`, i)},
					},
				}},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(300 * time.Microsecond),
			},
		}
	}
	return mocks
}

func TestOriginIndexBuilder_BitExactParity_10000PerProtocol(t *testing.T) {
	base := time.Date(2026, 12, 27, 5, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		gen  func(time.Time) []*models.Mock
	}{
		{name: "HTTP_10000", gen: generate10KHTTPMocks},
		{name: "MySQL_10000", gen: generate10KMySQLMocks},
		{name: "PostgreSQL_10000", gen: generate10KPostgresMocks},
		{name: "gRPC_10000", gen: generate10KGRPCMocks},
		{name: "MongoDB_10000", gen: generate10KMongoMocks},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mocks := tc.gen(base)
			want := referenceBuildOriginIndex(mocks)
			got := buildWithOriginIndexBatches(mocks, 500)
			assertSnapshotsBitEqual(t, tc.name, got, want)
		})
	}
}

func TestOriginIndexBuilder_BitExactParity_2000RandomSets(t *testing.T) {
	rng := rand.New(rand.NewSource(20261227))
	base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)

	headerNames := []string{
		"Content-Type", "content-type", "CONTENT-TYPE",
		"X-Request-Id", "  X-Custom-Val  ", "Accept-Encoding",
		"Date", "date", "  DATE  ", "Expires", "Last-Modified",
		"If-Modified-Since", "if-unmodified-since",
		"Set-Cookie", "SET-COOKIE", "Authorization", "  authorization  ",
		"X-Auth-Token", "X-Session-Token", "X-Access-Token",
		"Cache-Control", "User-Agent",
	}
	valuePool := []string{
		"", "   ", "gzip", "  gzip  ", "GZIP",
		"application/json", "APPLICATION/JSON", "  application/json; charset=utf-8  ",
		"text/event-stream", "TEXT/EVENT-STREAM",
		"550e8400-e29b-41d4-a716-446655440000",
		"  550E8400-E29B-41D4-A716-446655440000  ",
		"550e8400e29b41d4a716446655440000",
		"2026-12-27", "  2026-12-27  ", "2026-12-27T06:00:00Z",
		"Sun, 27 Dec 2026 06:00:00 GMT", "20261227", "202612", "19990101",
		"Alice Smith", "  Alice Smith  ", "ALICE SMITH",
		"sid=tokval123456; Path=/; HttpOnly",
		"Bearer jwtlikeval987654",
		"a=foo123456&b=bar654321",
		`{"nested":"val777777","k":"v"}`,
		"https://example.com/path/seg123456?q=queryval888",
		"SELECT * FROM t WHERE x = 'sqllit999999'",
		"shared-header-and-body-111111",
		"req-then-resp-222222",
		"resp-then-req-333333",
	}

	const numSets = 2000
	for setIdx := 0; setIdx < numSets; setIdx++ {
		var mocks []*models.Mock
		if setIdx%250 == 0 {
			// Explicitly exercise >256 distinct header values in a single set
			// (257+ distinct values plus repeats, upper/lower, spaces, dates,
			// header+body overlap, and req-then-resp / resp-then-req ordering).
			nMocks := 270
			mocks = make([]*models.Mock, nMocks)
			for i := 0; i < nMocks; i++ {
				ts := base.Add(time.Duration(i) * time.Millisecond)
				distVal := fmt.Sprintf("distinct-val-%03d-%04d", setIdx%10, i)
				if i%3 == 0 {
					distVal = "  " + strings.ToUpper(distVal) + "  "
				}
				reqHdr := map[string]string{
					"X-Dist":     distVal,
					"User-Agent": "Go-http-client/1.1",
				}
				respHdr := map[string]string{
					"Date":         "Sun, 27 Dec 2026 06:00:00 GMT",
					"X-Resp-Dist":  fmt.Sprintf("resp-dist-%04d", i),
					"Content-Type": "application/json",
				}
				if i == 5 {
					reqHdr["X-Seq"] = "req-first-seq-token-777"
				}
				if i == 260 {
					respHdr["X-Seq"] = "req-first-seq-token-777"
					respHdr["X-Rev"] = "resp-first-seq-token-888"
				}
				if i == 265 {
					reqHdr["X-Rev"] = "resp-first-seq-token-888"
				}
				mocks[i] = &models.Mock{
					Version: models.GetVersion(),
					Kind:    models.HTTP,
					Name:    fmt.Sprintf("set-%d-m-%d", setIdx, i),
					Spec: models.MockSpec{
						HTTPReq: &models.HTTPReq{
							Method: models.Method("POST"),
							URL:    fmt.Sprintf("http://127.0.0.1:8080/r/%d", i),
							Header: reqHdr,
							Body:   fmt.Sprintf(`{"v":"%s"}`, distVal),
						},
						HTTPResp: &models.HTTPResp{
							StatusCode: 200,
							Header:     respHdr,
							Body:       fmt.Sprintf(`{"out":"resp-dist-%04d"}`, i),
						},
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(time.Millisecond),
					},
				}
			}
		} else {
			nMocks := 1 + rng.Intn(8)
			mocks = make([]*models.Mock, nMocks)
			for i := 0; i < nMocks; i++ {
				ts := base.Add(time.Duration(rng.Intn(5000)) * time.Millisecond)
				reqHdr := make(map[string]string, 4)
				respHdr := make(map[string]string, 4)
				for h := 0; h < 1+rng.Intn(4); h++ {
					reqHdr[headerNames[rng.Intn(len(headerNames))]] = valuePool[rng.Intn(len(valuePool))]
					respHdr[headerNames[rng.Intn(len(headerNames))]] = valuePool[rng.Intn(len(valuePool))]
				}
				bodyVal := valuePool[rng.Intn(len(valuePool))]
				respBodyVal := valuePool[rng.Intn(len(valuePool))]
				// Occasionally force identical value in header and body.
				if rng.Intn(3) == 0 {
					reqHdr["X-Same-As-Body"] = bodyVal
					respHdr["X-Same-As-Body"] = respBodyVal
				}
				// Occasionally put a value in request of mock 0 and answer of last mock.
				if i == 0 && rng.Intn(2) == 0 {
					reqHdr["X-Cross"] = "req-then-resp-222222"
					respHdr["X-Cross-Rev"] = "resp-then-req-333333"
				}
				if i == nMocks-1 && nMocks > 1 && rng.Intn(2) == 0 {
					respHdr["X-Cross"] = "req-then-resp-222222"
					reqHdr["X-Cross-Rev"] = "resp-then-req-333333"
				}
				switch rng.Intn(4) {
				case 0, 1:
					var form []models.FormData
					if rng.Intn(3) == 0 {
						form = []models.FormData{{
							Key:    "f",
							Values: []string{valuePool[rng.Intn(len(valuePool))]},
						}}
					}
					mocks[i] = &models.Mock{
						Version: models.GetVersion(),
						Kind:    models.HTTP,
						Name:    fmt.Sprintf("r-%d-%d", setIdx, i),
						Spec: models.MockSpec{
							HTTPReq: &models.HTTPReq{
								Method:    models.Method("POST"),
								URL:       fmt.Sprintf("http://127.0.0.1:8080/items/%d", i),
								URLParams: map[string]string{"p": valuePool[rng.Intn(len(valuePool))]},
								Header:    reqHdr,
								Form:      form,
								Body:      fmt.Sprintf(`{"b":%q}`, bodyVal),
							},
							HTTPResp: &models.HTTPResp{
								StatusCode: 200,
								Header:     respHdr,
								Body:       fmt.Sprintf(`{"r":%q}`, respBodyVal),
							},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Duration(1+rng.Intn(10)) * time.Millisecond),
						},
					}
				case 2:
					mocks[i] = &models.Mock{
						Version: models.GetVersion(),
						Kind:    models.HTTP2,
						Name:    fmt.Sprintf("r-%d-%d", setIdx, i),
						Spec: models.MockSpec{
							HTTP2Req: &models.HTTP2Req{
								Method:    "POST",
								Authority: "api.local",
								URL:       "/h2",
								Headers:   reqHdr,
								Body:      fmt.Sprintf(`{"b":%q}`, bodyVal),
							},
							HTTP2Resp: &models.HTTP2Resp{
								StatusCode: 200,
								Headers:    respHdr,
								Trailers:   map[string]string{"Date": "Sun, 27 Dec 2026 06:00:00 GMT", "x-tr": bodyVal},
								Body:       fmt.Sprintf(`{"r":%q}`, respBodyVal),
							},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
					}
				default:
					mocks[i] = &models.Mock{
						Version: models.GetVersion(),
						Kind:    models.GRPC_EXPORT,
						Name:    fmt.Sprintf("r-%d-%d", setIdx, i),
						Spec: models.MockSpec{
							GRPCReq: &models.GrpcReq{
								Headers: models.GrpcHeaders{
									PseudoHeaders:   map[string]string{":path": "/svc/Call"},
									OrdinaryHeaders: reqHdr,
								},
								Body: models.GrpcLengthPrefixedMessage{DecodedData: fmt.Sprintf(`{"b":%q}`, bodyVal)},
							},
							GRPCResp: &models.GrpcResp{
								Headers: models.GrpcHeaders{
									PseudoHeaders:   map[string]string{":status": "200"},
									OrdinaryHeaders: respHdr,
								},
								Body: models.GrpcLengthPrefixedMessage{DecodedData: fmt.Sprintf(`{"r":%q}`, respBodyVal)},
							},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
					}
				}
			}
		}

		want := referenceBuildOriginIndex(mocks)
		batchSize := 500
		if setIdx%2 == 1 {
			batchSize = 1 // alternate AddMock and AddBatch
		}
		got := buildWithOriginIndexBatches(mocks, batchSize)
		assertSnapshotsBitEqual(t, fmt.Sprintf("randomSet[%d](n=%d,batch=%d)", setIdx, len(mocks), batchSize), got, want)
	}
}

func TestOriginIndexBuilder_ZeroAllocHeaderChecks(t *testing.T) {
	names := []string{
		"Date", "date", "  DATE  ", "\tExpires\t", "Last-Modified",
		"IF-MODIFIED-SINCE", "if-unmodified-since",
		"Content-Type", "Content-Length", "Cache-Control", "Server", "X-Request-Id", "",
	}
	for _, name := range names {
		if got, want := isTimeResponseHeader(name), referenceIsTimeHeader(name); got != want {
			t.Fatalf("isTimeResponseHeader(%q) = %v, want %v", name, got, want)
		}
	}
	tokCases := []struct {
		name string
		val  string
	}{
		{"Set-Cookie", "sid=abcdef123456; Path=/; HttpOnly"},
		{"  SET-COOKIE  ", `token="quoted987654"; Secure`},
		{"Authorization", "Bearer tok999888777"},
		{"  x-auth-token  ", "rawtoken123456"},
		{"X-Session-Token", "Session sess123456"},
		{"X-Access-Token", "acc123456789"},
		{"Content-Type", "application/json"},
	}
	gotKS := dynamicval.NewKnownSet()
	wantKS := dynamicval.NewKnownSet()
	for _, tc := range tokCases {
		indexResponseHeaderToken(gotKS, "POST /login", tc.name, tc.val)
		referenceIndexResponseHeaderToken(wantKS, "POST /login", tc.name, tc.val)
	}
	gotKS.Freeze()
	wantKS.Freeze()
	if !gotKS.EqualFrozen(wantKS) {
		t.Fatalf("indexResponseHeaderToken frozen KnownSet mismatch against reference")
	}
	noTokKS := dynamicval.NewKnownSet()
	if allocs := testing.AllocsPerRun(100, func() {
		_ = isTimeResponseHeader("Content-Type")
		_ = isTimeResponseHeader("Date")
		_ = isTimeResponseHeader("  Last-Modified  ")
		_ = isStreamingContentType("application/json; charset=utf-8")
		_ = isStreamingContentType("TEXT/EVENT-STREAM")
		indexResponseHeaderToken(noTokKS, "POST /api", "Content-Type", "application/json")
		indexResponseHeaderToken(noTokKS, "POST /api", "Cache-Control", "no-cache")
	}); allocs != 0 {
		t.Fatalf("expected 0 allocs for header/content-type checks, got %v", allocs)
	}
}

func TestOriginIndexBuilder_ParallelBatchBitExactParity(t *testing.T) {
	base := time.Date(2026, 12, 27, 7, 0, 0, 0, time.UTC)
	pad := strings.Repeat("payload-segment-", 64) // ~1 KiB/mock -> 100 mocks > 64 KiB parallel threshold
	mocks := make([]*models.Mock, 120)
	for i := range mocks {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		mocks[i] = &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    fmt.Sprintf("par-mock-%04d", i),
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    fmt.Sprintf("http://127.0.0.1:8080/bulk/%d", i),
					Header: map[string]string{
						"Host":            "127.0.0.1:8080",
						"User-Agent":      "Go-http-client/1.1",
						"Accept-Encoding": "gzip",
						"X-Item":          fmt.Sprintf("  par-req-%04d  ", i),
					},
					Body: fmt.Sprintf(`{"id":"par-req-%04d","pad":%q}`, i, pad),
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type": "application/json",
						"Date":         "Sun, 27 Dec 2026 07:00:00 GMT",
						"X-Resp":       fmt.Sprintf("par-resp-%04d", i),
					},
					Body: fmt.Sprintf(`{"out":"par-resp-%04d","pad":%q}`, i, pad),
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
	}
	want := referenceBuildOriginIndex(mocks)
	got := buildWithOriginIndexBatches(mocks, len(mocks))
	assertSnapshotsBitEqual(t, "parallel_batch_120", got, want)
}

func TestOriginIndexBuilder_HeaderMemoCapReleaseAndRace(t *testing.T) {
	base := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)
	mocks := make([]*models.Mock, 300)
	for i := range mocks {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		mocks[i] = &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    fmt.Sprintf("memo-mock-%04d", i),
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    fmt.Sprintf("http://127.0.0.1:8080/m/%d", i),
					Header: map[string]string{
						"Host":       "127.0.0.1:8080",
						"User-Agent": "Go-http-client/1.1",
						"X-Unique":   fmt.Sprintf("unique-req-hdr-%04d", i),
					},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type": "application/json",
						"X-Resp-Uniq":  fmt.Sprintf("unique-resp-hdr-%04d", i),
					},
					Body: fmt.Sprintf(`{"id":"body-%04d"}`, i),
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
	}

	b := NewOriginIndexBuilder()
	var wg sync.WaitGroup
	// Concurrent Snapshot and Wait readers exercising lock-free visibility
	// while AddBatch runs and Freeze releases the header memo (Q9 -race).
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = b.Snapshot()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			snap, ok := b.Wait(ctx)
			if !ok || snap == nil || !snap.Ready() {
				t.Errorf("Wait returned ok=%v snap=%v", ok, snap)
			}
		}()
	}
	b.AddBatch(mocks[:150], nil)
	b.AddBatch(mocks[150:], nil)
	b.mu.Lock()
	memoLen := b.headerMemo.Len()
	b.mu.Unlock()
	if memoLen != dynamicval.MaxScalarTokenMemoEntries {
		t.Fatalf("headerMemo.Len() = %d, want cap %d", memoLen, dynamicval.MaxScalarTokenMemoEntries)
	}
	snap := b.Freeze()
	wg.Wait()

	b.mu.Lock()
	memoAfterFreeze := b.headerMemo
	b.mu.Unlock()
	if memoAfterFreeze != nil {
		t.Fatalf("headerMemo must be nil after Freeze")
	}
	if est := b.EstimatedBuildBytes(); est != 0 {
		t.Fatalf("EstimatedBuildBytes() after Freeze = %d, want 0", est)
	}
	want := referenceBuildOriginIndex(mocks)
	assertSnapshotsBitEqual(t, "memo_cap_300", snap, want)

	// Abort must also release headerMemo.
	bAbort := NewOriginIndexBuilder()
	bAbort.AddMock(mocks[0], mocks[0].Name)
	bAbort.Abort()
	bAbort.mu.Lock()
	memoAfterAbort := bAbort.headerMemo
	bAbort.mu.Unlock()
	if memoAfterAbort != nil {
		t.Fatalf("headerMemo must be nil after Abort")
	}

	// BudgetExceeded must also release headerMemo.
	bCap := NewOriginIndexBuilderWithLimit(1 << 20)
	for i := 0; i < 60 && !bCap.Failed(); i++ {
		m := makeOriginBudgetTestMock(i, 1000, base)
		bCap.AddMock(m, m.Name)
	}
	bCap.mu.Lock()
	memoAfterCap := bCap.headerMemo
	bCap.mu.Unlock()
	if !bCap.BudgetExceeded() || memoAfterCap != nil {
		t.Fatalf("expected BudgetExceeded && headerMemo==nil, got exceeded=%v memo=%v", bCap.BudgetExceeded(), memoAfterCap != nil)
	}
	bCap.Freeze()
}

func BenchmarkOriginIndexBuilder_HTTP10K(b *testing.B) {
	base := time.Date(2026, 12, 27, 5, 0, 0, 0, time.UTC)
	mocks := generate10KHTTPMocks(base)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ob := NewOriginIndexBuilder()
		for off := 0; off < len(mocks); off += 500 {
			ob.AddBatch(mocks[off:off+500], nil)
		}
		snap := ob.Freeze()
		if snap.Incomplete() {
			b.Fatal("unexpected incomplete snapshot")
		}
	}
}
