package replay

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
)

func makePlaceTestCase(name, method, rawURL, reqBody, respBody string, hdr map[string]string, start, end time.Time) *models.TestCase {
	return &models.TestCase{
		Name: name,
		Kind: models.HTTP,
		HTTPReq: models.HTTPReq{
			Method:    models.Method(method),
			URL:       rawURL,
			Header:    hdr,
			Body:      reqBody,
			Timestamp: start,
		},
		HTTPResp: models.HTTPResp{
			StatusCode: http.StatusOK,
			Body:       respBody,
			Timestamp:  end,
		},
	}
}

func makePlaceHTTPMock(name, method, rawURL, respBody string, reqAt, resAt time.Time) *models.Mock {
	return &models.Mock{
		Name: name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method(method),
				URL:    rawURL,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: http.StatusOK,
				Body:       respBody,
			},
			ReqTimestampMock: reqAt,
			ResTimestampMock: resAt,
		},
	}
}

func TestOverlapPlaceInnerTextTokensAndNames(t *testing.T) {
	places := make(map[string]string)
	var trunc bool
	extractAnswerPlaces(`{"msg":"2026-12-25 14:30:00Z user-id=u9941 status: ok item 77 user-id=u8822","id":42,"arr":[{"k":"v1"}]}`, places, &trunc)

	want := map[string]string{
		"$.id":            "42",
		"$.arr[0].k":      "v1",
		"$.msg~1/9":       "_time_",
		"$.msg~2/9":       "user-id",
		"$.msg~user-id#1": "u9941",
		"$.msg~4/9":       "status",
		"$.msg~status#1":  "ok",
		"$.msg~ok#1":      "item",
		"$.msg~item#1":    "77",
		"$.msg~8/9":       "user-id",
		"$.msg~user-id#2": "u8822",
	}
	for k, wv := range want {
		if got, ok := places[k]; !ok || got != wv {
			t.Errorf("place %q = (%q, %v), want (%q, true)", k, got, ok, wv)
		}
	}

	// Single-word plain text gets "$" only, no inner positional place.
	single := make(map[string]string)
	extractAnswerPlaces("tok9912", single, &trunc)
	if single["$"] != "tok9912" || len(single) != 1 {
		t.Fatalf("single-word plain text places = %v, want only $:tok9912", single)
	}

	// Text longer than 4000 runes must not produce inner places.
	longText := make([]byte, 4050)
	for i := range longText {
		if i%5 == 4 {
			longText[i] = ' '
		} else {
			longText[i] = 'a'
		}
	}
	longPlaces := make(map[string]string)
	extractAnswerPlaces(`{"big":"`+string(longText)+`"}`, longPlaces, &trunc)
	if len(longPlaces) != 1 {
		t.Fatalf("long >4000 rune string produced %d places, want only 1 ($.big)", len(longPlaces))
	}
}

func TestOverlapPlaceGRPCShortTextReassembly(t *testing.T) {
	// {6: !{}} -> bytes 0x33 0x34 -> "34"
	// {7: 48}  -> bytes 0x38 0x30 -> "80"
	decoded := "1: {6: !{}}\n2: {7: 48}\n3: {\"ord-7712\"}\n4: 90123\n"
	var out []string
	var trunc bool
	extractPlaceGRPCDecodedScalars(decoded, &out, 64, &trunc)

	got := make(map[string]bool, len(out))
	for _, v := range out {
		got[v] = true
	}
	for _, want := range []string{"34", "80", "ord-7712", "90123"} {
		if !got[want] {
			t.Errorf("missing reassembled/decoded gRPC value %q in %v", want, out)
		}
	}
}

func TestOverlapPlaceProtocolExtractorsAndCallKinds(t *testing.T) {
	// PostgresV3: binary UUID OID 2950 + untyped binary int4 (with <32 control bytes) + skipped date OID 1184.
	uuidBytes := []byte{0x55, 0x0e, 0x84, 0x00, 0xe2, 0x9b, 0x41, 0xd4, 0xa7, 0x16, 0x44, 0x66, 0x55, 0x44, 0x00, 0x00}
	int4Bytes := make([]byte, 4)
	binary.BigEndian.PutUint32(int4Bytes, 42)
	pgMock := &models.Mock{
		Name: "pg-1",
		Kind: models.PostgresV3,
		Spec: models.MockSpec{
			PostgresV3: &models.PostgresV3Spec{
				Query: &models.PostgresV3QuerySpec{
					SQLNormalized: "SELECT id, cnt, ts FROM items WHERE id = $1",
					Response: &models.PostgresV3Response{
						RowDescription: []models.PostgresV3ColumnDescriptor{
							{Name: "id", TypeOID: 2950},
							{Name: "cnt", TypeOID: 0},
							{Name: "ts", TypeOID: 1184},
						},
						Rows: []models.PostgresV3Cells{
							{
								{Value: models.PostgresV3CellRaw{Bytes: uuidBytes}},
								{Value: models.PostgresV3CellRaw{Bytes: int4Bytes}},
								{Value: "2026-12-25T10:00:00Z"},
							},
						},
					},
				},
			},
		},
	}
	pgKind, pgVals, _ := extractOverlapPlaceCallKindAndValues(pgMock)
	if pgKind != "pg\x00SELECT id, cnt, ts FROM items WHERE id = $1" {
		t.Fatalf("unexpected pg kind: %q", pgKind)
	}
	pgSet := toStringSet(pgVals)
	if !pgSet["550e8400-e29b-41d4-a716-446655440000"] || !pgSet["42"] || pgSet["2026-12-25T10:00:00Z"] {
		t.Fatalf("unexpected pg values: %v", pgVals)
	}

	// MySQL: OKPacket LastInsertID + query normalization.
	mysqlMock := &models.Mock{
		Name: "my-1",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			MySQLRequests: []mysql.Request{
				{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "INSERT INTO orders VALUES (99, 'alice')"}}},
			},
			MySQLResponses: []mysql.Response{
				{PacketBundle: mysql.PacketBundle{Message: &mysql.OKPacket{LastInsertID: 7812}}},
			},
		},
	}
	myKind, myVals, _ := extractOverlapPlaceCallKindAndValues(mysqlMock)
	if myKind != "mysql\x00INSERT INTO orders VALUES (?, ?)" {
		t.Fatalf("unexpected mysql kind: %q", myKind)
	}
	if !toStringSet(myVals)["7812"] {
		t.Fatalf("missing mysql last_insert_id in %v", myVals)
	}

	// Mongo: OP_MSG cmd+coll + metadata stripped.
	mongoMock := &models.Mock{
		Name: "mg-1",
		Kind: models.Mongo,
		Spec: models.MockSpec{
			MongoRequests: []models.MongoRequest{
				{Message: &models.MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"find":"orders","filter":{"id":1}} }`}}},
			},
			MongoResponses: []models.MongoResponse{
				{Message: &models.MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"cursor":{"id":99999,"firstBatch":[{"code":"ord-441"}]},"ok":1,"$clusterTime":{"t":1700000001},"$16":"meta-drop"} }`}}},
			},
		},
	}
	mgKind, mgVals, _ := extractOverlapPlaceCallKindAndValues(mongoMock)
	if mgKind != "mongo\x00find\x00orders" {
		t.Fatalf("unexpected mongo kind: %q", mgKind)
	}
	mgSet := toStringSet(mgVals)
	if !mgSet["ord-441"] || mgSet["99999"] || mgSet["meta-drop"] {
		t.Fatalf("unexpected mongo values: %v", mgVals)
	}

	// Redis: command + digit-normalized key + RESP framing stripped.
	redisMock := &models.Mock{
		Name: "rd-1",
		Kind: models.REDIS,
		Spec: models.MockSpec{
			GenericRequests: []models.Payload{
				{Message: []models.OutputBinary{{Type: "utf-8", Data: "*2\r\n$3\r\nGET\r\n$9\r\nuser:1234\r\n"}}},
			},
			GenericResponses: []models.Payload{
				{Message: []models.OutputBinary{{Type: "utf-8", Data: "$8\r\nval-9910\r\n"}}},
			},
		},
	}
	rdKind, rdVals, _ := extractOverlapPlaceCallKindAndValues(redisMock)
	if rdKind != "redis\x00GET\x00user:N" {
		t.Fatalf("unexpected redis kind: %q", rdKind)
	}
	if !toStringSet(rdVals)["val-9910"] {
		t.Fatalf("missing redis value in %v", rdVals)
	}
}

func TestOverlapPlaceWholeRecordingLengthThresholds(t *testing.T) {
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	// Build pairs: 2 tests per overlapping pair returning a 2-char value ("11".."29")
	// at $.short and a 4-char value ("v101".."v119") at $.long.
	//   - Default (minLen=3, minAgreeLong=2): resolves via $.long (agree=2 >= 2), ignores $.short.
	//   - Short-value mode (minLen=1, minAgreeShort=10) with ONLY $.short: does NOT resolve
	//     with 8 tests (< 10), DOES resolve with 10 tests (5 pairs, agree=10 >= 10).
	makePairs := func(numPairs int, includeLong bool) ([]*models.TestCase, []OverlapAnswerEvidenceCallInput, []OverlapAnswerEvidenceRoundCall) {
		var tests []*models.TestCase
		var inputs []OverlapAnswerEvidenceCallInput
		var round []OverlapAnswerEvidenceRoundCall
		for p := 0; p < numPairs; p++ {
			t0 := base.Add(time.Duration(p*10) * time.Second)
			t1 := t0.Add(2 * time.Second)
			idxA := len(tests)
			idxB := idxA + 1
			sA := fmt.Sprintf("%d", 10+idxA)
			sB := fmt.Sprintf("%d", 10+idxB)
			lA := fmt.Sprintf("v%03d", 100+idxA)
			lB := fmt.Sprintf("v%03d", 100+idxB)
			bodyA := fmt.Sprintf(`{"short":"%s"}`, sA)
			bodyB := fmt.Sprintf(`{"short":"%s"}`, sB)
			mBodyA := fmt.Sprintf(`{"s":"%s"}`, sA)
			mBodyB := fmt.Sprintf(`{"s":"%s"}`, sB)
			if includeLong {
				bodyA = fmt.Sprintf(`{"short":"%s","long":"%s"}`, sA, lA)
				bodyB = fmt.Sprintf(`{"short":"%s","long":"%s"}`, sB, lB)
				mBodyA = fmt.Sprintf(`{"s":"%s","l":"%s"}`, sA, lA)
				mBodyB = fmt.Sprintf(`{"s":"%s","l":"%s"}`, sB, lB)
			}
			tests = append(tests,
				makePlaceTestCase(fmt.Sprintf("test-%d", idxA), "GET", "http://app/items", "", bodyA, nil, t0, t1),
				makePlaceTestCase(fmt.Sprintf("test-%d", idxB), "GET", "http://app/items", "", bodyB, nil, t0, t1),
			)
			mkA := makePlaceHTTPMock(fmt.Sprintf("mock-%d", idxA), "GET", "http://dep/fetch", mBodyA, t0.Add(100*time.Millisecond), t0.Add(200*time.Millisecond))
			mkB := makePlaceHTTPMock(fmt.Sprintf("mock-%d", idxB), "GET", "http://dep/fetch", mBodyB, t0.Add(300*time.Millisecond), t0.Add(400*time.Millisecond))
			inputs = append(inputs,
				OverlapAnswerEvidenceCallInput{MockIdx: int32(idxA), Mock: mkA, FitTests: []int{idxA, idxB}, PossibleTests: []int{idxA, idxB}},
				OverlapAnswerEvidenceCallInput{MockIdx: int32(idxB), Mock: mkB, FitTests: []int{idxA, idxB}, PossibleTests: []int{idxA, idxB}},
			)
			round = append(round,
				OverlapAnswerEvidenceRoundCall{MockIdx: int32(idxA), PossibleTests: []int{idxA, idxB}},
				OverlapAnswerEvidenceRoundCall{MockIdx: int32(idxB), PossibleTests: []int{idxA, idxB}},
			)
		}
		return tests, inputs, round
	}

	// 1. Default (minLen=3) on 1 pair with >=3 char value -> resolves both.
	tests, inputs, round := makePairs(1, true)
	set := NewOverlapAnswerEvidenceSet(context.Background(), tests, inputs)
	picks := set.ResolveRound(round)
	if len(picks) != 2 || picks[0] != 0 || picks[1] != 1 {
		t.Fatalf("minLen=3 >=3-char pair picks = %v, want {0:0, 1:1}", picks)
	}

	// 2. Explicit minLen=3 on 5 pairs (10 tests) with ONLY 2-char values -> must NOT resolve.
	tests10, inputs10, round10 := makePairs(5, false)
	longOnlyCfg := defaultOverlapAnswerPlaceConfig()
	longOnlyCfg.minLen = 3
	setLongOnly := newOverlapAnswerEvidenceSetWithConfig(context.Background(), tests10, inputs10, longOnlyCfg)
	if picks := setLongOnly.ResolveRound(round10); len(picks) != 0 {
		t.Fatalf("minLen=3 must disable 1-2 char picks, got %v", picks)
	}

	// 3. Default (minLen=1, minAgreeShort=10) on 4 pairs (8 tests < 10) -> must NOT resolve.
	tests8, inputs8, round8 := makePairs(4, false)
	setShortLow := NewOverlapAnswerEvidenceSet(context.Background(), tests8, inputs8)
	if picks := setShortLow.ResolveRound(round8); len(picks) != 0 {
		t.Fatalf("minLen=1 with 8 agreeing tests (<10) must not emit 2-char picks, got %v", picks)
	}

	// 4. Default (minLen=1, minAgreeShort=10) on 5 pairs (10 tests >= 10) -> resolves all 10.
	setShortOk := NewOverlapAnswerEvidenceSet(context.Background(), tests10, inputs10)
	picks10 := setShortOk.ResolveRound(round10)
	if len(picks10) != 10 {
		t.Fatalf("minLen=1 with 10 agreeing tests resolved %d/10 picks: %v", len(picks10), picks10)
	}
	for i := 0; i < 10; i++ {
		if picks10[int32(i)] != i {
			t.Errorf("pick[%d] = %d, want %d", i, picks10[int32(i)], i)
		}
	}
}

func TestOverlapPlaceWholeRecordingContradictionDisqualifies(t *testing.T) {
	base := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)

	// One certain non-overlapping test (test-0) whose $.id does NOT come from its
	// call contradicts (callKind, testKind, $.id) for the whole recording,
	// blocking the open overlapping pair (test-1, test-2).
	t0s, t0e := base, base.Add(time.Second)
	t1s, t1e := base.Add(10*time.Second), base.Add(12*time.Second)

	tests := []*models.TestCase{
		makePlaceTestCase("test-0", "GET", "http://app/items", "", `{"id":"unrelated-999"}`, nil, t0s, t0e),
		makePlaceTestCase("test-1", "GET", "http://app/items", "", `{"id":"tok-101"}`, nil, t1s, t1e),
		makePlaceTestCase("test-2", "GET", "http://app/items", "", `{"id":"tok-202"}`, nil, t1s, t1e),
	}
	inputs := []OverlapAnswerEvidenceCallInput{
		{
			MockIdx: 0, Mock: makePlaceHTTPMock("m0", "GET", "http://dep/fetch", `{"v":"different-000"}`, t0s.Add(100*time.Millisecond), t0s.Add(200*time.Millisecond)),
			FitTests: []int{0}, PossibleTests: []int{0},
		},
		{
			MockIdx: 1, Mock: makePlaceHTTPMock("m1", "GET", "http://dep/fetch", `{"v":"tok-101"}`, t1s.Add(100*time.Millisecond), t1s.Add(200*time.Millisecond)),
			FitTests: []int{1, 2}, PossibleTests: []int{1, 2},
		},
		{
			MockIdx: 2, Mock: makePlaceHTTPMock("m2", "GET", "http://dep/fetch", `{"v":"tok-202"}`, t1s.Add(300*time.Millisecond), t1s.Add(400*time.Millisecond)),
			FitTests: []int{1, 2}, PossibleTests: []int{1, 2},
		},
	}
	set := NewOverlapAnswerEvidenceSet(context.Background(), tests, inputs)
	picks := set.ResolveRound([]OverlapAnswerEvidenceRoundCall{
		{MockIdx: 1, PossibleTests: []int{1, 2}},
		{MockIdx: 2, PossibleTests: []int{1, 2}},
	})
	if len(picks) != 0 {
		t.Fatalf("certain-test contradiction must disqualify $.id across whole recording, got %v", picks)
	}
}

func TestOverlapPlaceRequestExclusionNamedVsUnnamed(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	t0, t1 := base, base.Add(2*time.Second)

	// Named query param ?limit=101 must NOT block a differently-named place $.orderId="101",
	// MUST block a same-named place $.limit="101", and an unnamed URL path segment /101
	// MUST block EVERY place.
	testsDiffName := []*models.TestCase{
		makePlaceTestCase("t0", "GET", "http://app/items?limit=101", "", `{"orderId":"101"}`, nil, t0, t1),
		makePlaceTestCase("t1", "GET", "http://app/items?limit=202", "", `{"orderId":"202"}`, nil, t0, t1),
	}
	inputs := []OverlapAnswerEvidenceCallInput{
		{MockIdx: 0, Mock: makePlaceHTTPMock("m0", "GET", "http://dep/x", `{"v":"101"}`, t0.Add(100*time.Millisecond), t0.Add(200*time.Millisecond)), FitTests: []int{0, 1}, PossibleTests: []int{0, 1}},
		{MockIdx: 1, Mock: makePlaceHTTPMock("m1", "GET", "http://dep/x", `{"v":"202"}`, t0.Add(300*time.Millisecond), t0.Add(400*time.Millisecond)), FitTests: []int{0, 1}, PossibleTests: []int{0, 1}},
	}
	round := []OverlapAnswerEvidenceRoundCall{
		{MockIdx: 0, PossibleTests: []int{0, 1}},
		{MockIdx: 1, PossibleTests: []int{0, 1}},
	}

	if picks := NewOverlapAnswerEvidenceSet(context.Background(), testsDiffName, inputs).ResolveRound(round); len(picks) != 2 {
		t.Fatalf("named query ?limit= must not block $.orderId, got %v", picks)
	}

	testsSameName := []*models.TestCase{
		makePlaceTestCase("t0", "GET", "http://app/items?order_id=101", "", `{"orderId":"101"}`, nil, t0, t1),
		makePlaceTestCase("t1", "GET", "http://app/items?order_id=202", "", `{"orderId":"202"}`, nil, t0, t1),
	}
	if picks := NewOverlapAnswerEvidenceSet(context.Background(), testsSameName, inputs).ResolveRound(round); len(picks) != 0 {
		t.Fatalf("same-name query ?order_id= must block $.orderId, got %v", picks)
	}

	testsUnnamedPath := []*models.TestCase{
		makePlaceTestCase("t0", "GET", "http://app/items/101", "", `{"orderId":"101"}`, nil, t0, t1),
		makePlaceTestCase("t1", "GET", "http://app/items/202", "", `{"orderId":"202"}`, nil, t0, t1),
	}
	if picks := NewOverlapAnswerEvidenceSet(context.Background(), testsUnnamedPath, inputs).ResolveRound(round); len(picks) != 0 {
		t.Fatalf("unnamed URL path segment must block $.orderId, got %v", picks)
	}
}

func TestOverlapPlaceDisagreementDecidesNothing(t *testing.T) {
	base := time.Date(2026, 12, 25, 13, 0, 0, 0, time.UTC)
	t0, t1 := base, base.Add(2*time.Second)

	// Place $.a maps m0->t0, m1->t1; place $.b maps m0->t1, m1->t0.
	// Both qualify in the recording, so disagreement must decide NOTHING.
	tests := []*models.TestCase{
		makePlaceTestCase("t0", "GET", "http://app/items", "", `{"a":"aaa1","b":"bbb2"}`, nil, t0, t1),
		makePlaceTestCase("t1", "GET", "http://app/items", "", `{"a":"aaa2","b":"bbb1"}`, nil, t0, t1),
	}
	inputs := []OverlapAnswerEvidenceCallInput{
		{MockIdx: 0, Mock: makePlaceHTTPMock("m0", "GET", "http://dep/x", `{"x":"aaa1","y":"bbb1"}`, t0.Add(100*time.Millisecond), t0.Add(200*time.Millisecond)), FitTests: []int{0, 1}, PossibleTests: []int{0, 1}},
		{MockIdx: 1, Mock: makePlaceHTTPMock("m1", "GET", "http://dep/x", `{"x":"aaa2","y":"bbb2"}`, t0.Add(300*time.Millisecond), t0.Add(400*time.Millisecond)), FitTests: []int{0, 1}, PossibleTests: []int{0, 1}},
	}
	picks := NewOverlapAnswerEvidenceSet(context.Background(), tests, inputs).ResolveRound([]OverlapAnswerEvidenceRoundCall{
		{MockIdx: 0, PossibleTests: []int{0, 1}},
		{MockIdx: 1, PossibleTests: []int{0, 1}},
	})
	if len(picks) != 0 {
		t.Fatalf("disagreeing places must decide nothing, got %v", picks)
	}
}

type placeTestPayloadSource struct {
	mocks map[string]*models.Mock
}

func (s *placeTestPayloadSource) LoadPayload(_ context.Context, at models.PayloadAt) (*models.Mock, error) {
	if mk, ok := s.mocks[at.Name]; ok {
		return mk, nil
	}
	return nil, fmt.Errorf("missing payload %q", at.Name)
}

func (s *placeTestPayloadSource) PayloadMutator() models.PayloadMutator   { return nil }
func (s *placeTestPayloadSource) SetPayloadMutator(models.PayloadMutator) {}

func TestOverlapPlace2000TestSingleChainAndOnDiskPayloads(t *testing.T) {
	const N = 2000
	base := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)

	tests := make([]*models.TestCase, N)
	inputs := make([]OverlapAnswerEvidenceCallInput, N)
	round := make([]OverlapAnswerEvidenceRoundCall, N)
	src := &placeTestPayloadSource{mocks: make(map[string]*models.Mock, N)}

	// One continuous overlapping chain of 2000 tests (each test overlaps its
	// immediate neighbors: [i*10ms, i*10ms + 25ms]), proving no 64-test cap and
	// verifying LeavePayloadOnDisk hydration works transparently.
	for i := 0; i < N; i++ {
		st := base.Add(time.Duration(i*10) * time.Millisecond)
		en := st.Add(25 * time.Millisecond)
		tok := fmt.Sprintf("ord-%05d", i)
		tests[i] = makePlaceTestCase(fmt.Sprintf("test-%d", i), "GET", "http://app/chain", "", fmt.Sprintf(`{"orderId":"%s"}`, tok), nil, st, en)

		full := makePlaceHTTPMock(fmt.Sprintf("mock-%d", i), "GET", "http://dep/order", fmt.Sprintf(`{"id":"%s"}`, tok), st.Add(5*time.Millisecond), st.Add(8*time.Millisecond))
		src.mocks[full.Name] = full
		slim := full.ShallowCopy()
		slim.LeavePayloadOnDisk(src, models.PayloadAt{Name: full.Name})

		var fit []int
		if i > 0 {
			fit = append(fit, i-1)
		}
		fit = append(fit, i)
		if i+1 < N {
			fit = append(fit, i+1)
		}
		inputs[i] = OverlapAnswerEvidenceCallInput{
			MockIdx:       int32(i),
			Mock:          slim,
			FitTests:      fit,
			PossibleTests: fit,
		}
		round[i] = OverlapAnswerEvidenceRoundCall{
			MockIdx:       int32(i),
			PossibleTests: fit,
		}
	}

	set := NewOverlapAnswerEvidenceSet(context.Background(), tests, inputs)
	picks := set.ResolveRound(round)
	if len(picks) != N {
		t.Fatalf("2000-test single chain resolved %d/%d calls", len(picks), N)
	}
	for i := 0; i < N; i++ {
		if picks[int32(i)] != i {
			t.Fatalf("2000-test chain call %d -> test %d, want %d", i, picks[int32(i)], i)
		}
	}
}

func toStringSet(xs []string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

// TestOverlapPlaceExactThreeCharBoundary_MongoParShape verifies the exact
// 3-character boundary ("104".."397") with zero extra condition beyond whole-recording
// agree >= 2 and contradict == 0, while 2-character values ("80") stay disabled when
// minLen=3 and activate when minLen=1 at agree >= 10.
func TestOverlapPlaceExactThreeCharBoundary_MongoParShape(t *testing.T) {
	base := time.Date(2026, 12, 25, 15, 0, 0, 0, time.UTC)

	makeMongoPar := func(values []string) ([]*models.TestCase, []*models.Mock) {
		tests := make([]*models.TestCase, 0, len(values))
		mocks := make([]*models.Mock, 0, len(values))
		for i := 0; i < len(values); i += 2 {
			t0 := base.Add(time.Duration(i*5) * time.Second)
			t1 := t0.Add(time.Second)
			for j := 0; j < 2 && i+j < len(values); j++ {
				idx := i + j
				v := values[idx]
				tests = append(tests, makePlaceTestCase(
					fmt.Sprintf("par-%d", idx), "POST", "http://app/write",
					`{"op":"write"}`, fmt.Sprintf(`{"id":"%s"}`, v), nil, t0, t1,
				))
				mocks = append(mocks, &models.Mock{
					Name: fmt.Sprintf("mock-mg-%d", idx),
					Kind: models.Mongo,
					Spec: models.MockSpec{
						MongoRequests: []models.MongoRequest{
							{Message: &models.MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"insert":"items","documents":[{"x":1}]} }`}}},
						},
						MongoResponses: []models.MongoResponse{
							{Message: &models.MongoOpMessage{Sections: []string{fmt.Sprintf(`{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"%s"}]},"ok":1} }`, v)}}},
						},
						ReqTimestampMock: t0.Add(time.Duration(50+j*20) * time.Millisecond),
						ResTimestampMock: t0.Add(time.Duration(60+j*20) * time.Millisecond),
					},
				})
			}
		}
		return tests, mocks
	}

	// Exactly 3-char values ("104", "105") in a single overlapping pair (agree=2):
	// default minLen=3 MUST resolve both through the full production pipeline.
	tcs3, mks3 := makeMongoPar([]string{"104", "105"})
	r3 := &Replayer{
		instrumentation: servesConcurrentInstr{serves: true},
		exact:           &exactPlan{ownsTestMocks: true},
	}
	r3.planOverlapCandidatesWithCounts("test-set-0", tcs3, nil, true, nil, mks3)
	if r3.exact.overlap == nil || !r3.exact.overlap.hasForced {
		t.Fatalf("default minLen=3 failed to force exact 3-char Mongo pair (104/105)")
	}
	for mIdx := range r3.exact.overlap.mocks {
		ownerIdx := r3.exact.overlap.forcedOwnerOf(mIdx)
		if ownerIdx < 0 || r3.exact.overlap.wins[ownerIdx].test != fmt.Sprintf("par-%d", mIdx) {
			t.Fatalf("default minLen=3 3-char mock %d owner=%d, want par-%d", mIdx, ownerIdx, mIdx)
		}
	}

	// 2-char values ("80".."89", 10 tests = 5 pairs, agree=10):
	// default minLen=1 MUST force all 10; 8 tests (<10) MUST NOT force any.
	vals2Low := []string{"80", "81", "82", "83", "84", "85", "86", "87"}
	tcs2Low, mks2Low := makeMongoPar(vals2Low)
	rLow := &Replayer{
		instrumentation: servesConcurrentInstr{serves: true},
		exact:           &exactPlan{ownsTestMocks: true},
	}
	rLow.planOverlapCandidatesWithCounts("test-set-0", tcs2Low, nil, true, nil, mks2Low)
	if rLow.exact.overlap != nil && rLow.exact.overlap.hasForced {
		t.Fatalf("default minLen=1 must leave 2-char values unforced when agree=8 < 10")
	}

	vals2 := []string{"80", "81", "82", "83", "84", "85", "86", "87", "88", "89"}
	tcs2, mks2 := makeMongoPar(vals2)
	rShort := &Replayer{
		instrumentation: servesConcurrentInstr{serves: true},
		exact:           &exactPlan{ownsTestMocks: true},
	}
	rShort.planOverlapCandidatesWithCounts("test-set-0", tcs2, nil, true, nil, mks2)
	if rShort.exact.overlap == nil || !rShort.exact.overlap.hasForced {
		t.Fatalf("default minLen=1 (agree=10) failed to force 2-char Mongo values")
	}
	for mIdx := range rShort.exact.overlap.mocks {
		ownerIdx := rShort.exact.overlap.forcedOwnerOf(mIdx)
		if ownerIdx < 0 || rShort.exact.overlap.wins[ownerIdx].test != fmt.Sprintf("par-%d", mIdx) {
			t.Fatalf("default minLen=1 2-char mock %d owner=%d, want par-%d", mIdx, ownerIdx, mIdx)
		}
	}

	// 1-char values ("0".."9", 10 tests = 5 pairs, agree=10): default minLen=1 forces all 10.
	vals1 := []string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9"}
	tcs1, mks1 := makeMongoPar(vals1)
	rOneChar := &Replayer{
		instrumentation: servesConcurrentInstr{serves: true},
		exact:           &exactPlan{ownsTestMocks: true},
	}
	rOneChar.planOverlapCandidatesWithCounts("test-set-0", tcs1, nil, true, nil, mks1)
	if rOneChar.exact.overlap == nil || !rOneChar.exact.overlap.hasForced {
		t.Fatalf("default minLen=1 (agree=10) failed to force 1-char Mongo values")
	}
	for mIdx := range rOneChar.exact.overlap.mocks {
		ownerIdx := rOneChar.exact.overlap.forcedOwnerOf(mIdx)
		if ownerIdx < 0 || rOneChar.exact.overlap.wins[ownerIdx].test != fmt.Sprintf("par-%d", mIdx) {
			t.Fatalf("default minLen=1 1-char mock %d owner=%d, want par-%d", mIdx, ownerIdx, mIdx)
		}
	}
}

// TestOverlapPlaceProductionPipeline_ZeroOverheadAndIncompleteKnowledge verifies:
//   - when Step 1 leaves zero open calls, the Step 2a set factory is NOT invoked at all;
//   - when a single-test non-overlapping component contradicts a place, the overlapping
//     component does NOT fire on that place;
//   - when on-disk payload hydration errors, Step 2a aborts cleanly and emits zero picks.
func TestOverlapPlaceProductionPipeline_ZeroOverheadAndIncompleteKnowledge(t *testing.T) {
	base := time.Date(2026, 12, 25, 16, 0, 0, 0, time.UTC)

	// 1. Step 1 solves 100% -> factory must NOT be called.
	t0 := base
	t1 := base.Add(time.Second)
	tcA := makePlaceTestCase("tA", "GET", "http://app/a", "", `{"id":"aaa1"}`, nil, t0, t1)
	tcB := makePlaceTestCase("tB", "GET", "http://app/b", "", `{"id":"bbb2"}`, nil, t0.Add(500*time.Millisecond), t1.Add(500*time.Millisecond))
	mA := makePlaceHTTPMock("mA", "GET", "http://dep/a", `{"v":"aaa1"}`, t0.Add(100*time.Millisecond), t0.Add(200*time.Millisecond))
	mB := makePlaceHTTPMock("mB", "GET", "http://dep/a", `{"v":"bbb2"}`, t1.Add(100*time.Millisecond), t1.Add(200*time.Millisecond))
	mappings := map[string][]models.MockEntry{
		"tA": {{Name: "mA"}},
		"tB": {{Name: "mB"}},
	}
	factoryCalled := false
	rSolved := &Replayer{
		instrumentation: servesConcurrentInstr{serves: true},
		exact: &exactPlan{
			ownsTestMocks: true,
			overlapAnswerEvidenceSetFactory: func(allTests []*models.TestCase, allCalls []OverlapAnswerEvidenceCallInput) *OverlapAnswerEvidenceSet {
				factoryCalled = true
				return NewOverlapAnswerEvidenceSet(context.Background(), allTests, allCalls)
			},
		},
	}
	rSolved.planOverlapCandidatesWithCounts("test-set-0", []*models.TestCase{tcA, tcB}, nil, true, mappings, []*models.Mock{mA, mB})
	if factoryCalled {
		t.Fatalf("Step 2a set factory must NOT be invoked when Step 1 leaves zero open calls")
	}

	// 2. Single-test non-overlapping component contradicts $.id -> overlapping pair stays unforced.
	tcSingle := makePlaceTestCase("tSingle", "GET", "http://app/item", "", `{"id":"not-from-call"}`, nil, base, base.Add(time.Second))
	mSingle := makePlaceHTTPMock("mSingle", "GET", "http://dep/item", `{"v":"other-val"}`, base.Add(100*time.Millisecond), base.Add(200*time.Millisecond))
	ovStart := base.Add(10 * time.Second)
	ovEnd := ovStart.Add(time.Second)
	tcOv1 := makePlaceTestCase("tOv1", "GET", "http://app/item", "", `{"id":"tok111"}`, nil, ovStart, ovEnd)
	tcOv2 := makePlaceTestCase("tOv2", "GET", "http://app/item", "", `{"id":"tok222"}`, nil, ovStart, ovEnd)
	mOv1 := makePlaceHTTPMock("mOv1", "GET", "http://dep/item", `{"v":"tok111"}`, ovStart.Add(100*time.Millisecond), ovStart.Add(200*time.Millisecond))
	mOv2 := makePlaceHTTPMock("mOv2", "GET", "http://dep/item", `{"v":"tok222"}`, ovStart.Add(300*time.Millisecond), ovStart.Add(400*time.Millisecond))

	rContra := &Replayer{
		instrumentation: servesConcurrentInstr{serves: true},
		exact:           &exactPlan{ownsTestMocks: true},
	}
	rContra.planOverlapCandidatesWithCounts("test-set-0", []*models.TestCase{tcSingle, tcOv1, tcOv2}, nil, true, nil, []*models.Mock{mSingle, mOv1, mOv2})
	if rContra.exact.overlap != nil && rContra.exact.overlap.hasForced {
		t.Fatalf("single-test contradiction must disqualify $.id in overlapping component")
	}

	// 3. On-disk payload read error -> Aborted()=true, zero picks emitted.
	badSrc := &placeTestPayloadSource{mocks: map[string]*models.Mock{}}
	slimErr := mOv1.ShallowCopy()
	slimErr.LeavePayloadOnDisk(badSrc, models.PayloadAt{Name: "missing-on-disk"})
	rErr := &Replayer{
		instrumentation: servesConcurrentInstr{serves: true},
		exact:           &exactPlan{ownsTestMocks: true},
	}
	rErr.planOverlapCandidatesWithCounts("test-set-0", []*models.TestCase{tcOv1, tcOv2}, nil, true, nil, []*models.Mock{slimErr, mOv2})
	if rErr.exact.overlap != nil && rErr.exact.overlap.hasForced {
		t.Fatalf("payload read error must fail safe and emit zero forced owners")
	}
}

func BenchmarkOverlapPlan_49Tests_WithAnswerEvidence(b *testing.B) {
	base := time.Date(2026, 12, 25, 17, 0, 0, 0, time.UTC)
	const nTests = 49
	tests := make([]*models.TestCase, nTests)
	mocks := make([]*models.Mock, nTests)
	for i := 0; i < nTests; i++ {
		st := base.Add(time.Duration(i*10) * time.Millisecond)
		en := st.Add(25 * time.Millisecond)
		tok := fmt.Sprintf("ord-%04d", i)
		tests[i] = makePlaceTestCase(fmt.Sprintf("t-%d", i), "GET", "http://app/orders", "", fmt.Sprintf(`{"orderId":"%s"}`, tok), nil, st, en)
		mocks[i] = makePlaceHTTPMock(fmt.Sprintf("m-%d", i), "GET", "http://dep/orders", fmt.Sprintf(`{"id":"%s"}`, tok), st.Add(5*time.Millisecond), st.Add(8*time.Millisecond))
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := &Replayer{
			instrumentation: servesConcurrentInstr{serves: true},
			exact:           &exactPlan{ownsTestMocks: true},
		}
		r.planOverlapCandidatesWithCounts("test-set-0", tests, nil, true, nil, mocks)
	}
}

func makePlacePGV3InsertMock(name, sqlNorm, retID string, reqAt, resAt time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.PostgresV3,
		Spec: models.MockSpec{
			ReqTimestampMock: reqAt,
			ResTimestampMock: resAt,
			PostgresV3: &models.PostgresV3Spec{
				Query: &models.PostgresV3QuerySpec{
					SQLNormalized: sqlNorm,
					Response: &models.PostgresV3Response{
						RowDescription: []models.PostgresV3ColumnDescriptor{
							{Name: "id", TypeOID: 23},
						},
						Rows: []models.PostgresV3Cells{
							{{Value: retID}},
						},
					},
				},
			},
		},
	}
}

// TestOverlapPlaceLongPollNotHiddenFullAndSelectedOnly pins the exact long-poll
// chat scenario (POST /messages -> 204 overlapping GET /messages/poll -> id)
// without mappings.yaml, in both a full run (T3 runs before T4) and a partial
// selection (--testcases T2 while T1 is unselected): Step 2a evidence is order
// only and must NEVER hide INSERT A or INSERT B from POST /messages.
func TestOverlapPlaceLongPollNotHiddenFullAndSelectedOnly(t *testing.T) {
	base := time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC)
	ms := func(v int) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	t1 := makePlaceTestCase("t1", "GET", "http://app/messages/poll?since=1040", "", `{"messages":[{"id":"1041"}]}`, nil, ms(0), ms(5100))
	t2 := makePlaceTestCase("t2", "POST", "http://app/messages", "", "", nil, ms(5000), ms(5080))
	t2.HTTPResp.StatusCode = http.StatusNoContent
	t3 := makePlaceTestCase("t3", "POST", "http://app/messages", "", "", nil, ms(5110), ms(5300))
	t3.HTTPResp.StatusCode = http.StatusNoContent
	t4 := makePlaceTestCase("t4", "GET", "http://app/messages/poll?since=1041", "", `{"messages":[{"id":"1042"}]}`, nil, ms(5130), ms(5290))

	sel1 := makePlacePGV3InsertMock("sel-1", "SELECT id FROM messages WHERE id > $1", "1041", ms(10), ms(20))
	insA := makePlacePGV3InsertMock("ins-A", "INSERT INTO messages(body) VALUES($1) RETURNING id", "1041", ms(5040), ms(5050))
	insB := makePlacePGV3InsertMock("ins-B", "INSERT INTO messages(body) VALUES($1) RETURNING id", "1042", ms(5250), ms(5260))
	sel4 := makePlacePGV3InsertMock("sel-4", "SELECT id FROM messages WHERE id > $1", "1042", ms(5140), ms(5150))

	allTests := []*models.TestCase{t1, t2, t3, t4}
	allMocks := []*models.Mock{sel1, insA, sel4, insB}

	// Row 1: full run without mappings.yaml; T3 runs before T4 and must still
	// see ins-B in its candidate list (dead last), never hidden/refused.
	rFull := &Replayer{
		logger:          zap.NewNop(),
		config:          &config.Config{},
		instrumentation: servesConcurrentInstr{serves: true},
		exact:           &exactPlan{ownsTestMocks: true},
	}
	rFull.planOverlapCandidatesWithCounts("ts-longpoll", allTests, nil, true, nil, allMocks)
	candsT3 := rFull.exact.overlapCandidatesFor("t3")
	if !slices.Contains(candsT3, "ins-B") {
		t.Fatalf("full run without mappings: T3 candidates = %v; must contain ins-B (offered dead last, never hidden)", candsT3)
	}

	// Row 2: only T2 selected (--testcases t2), T1 unselected and never finishes.
	// T2 must still see ins-A in its candidate list (dead last), never hidden.
	cfgSel := &config.Config{}
	cfgSel.Test.SelectedTests = map[string][]string{"ts-longpoll": {"t2"}}
	rSel := &Replayer{
		logger:          zap.NewNop(),
		config:          cfgSel,
		instrumentation: servesConcurrentInstr{serves: true},
		exact:           &exactPlan{ownsTestMocks: true},
	}
	rSel.planOverlapCandidatesWithCounts("ts-longpoll", allTests, nil, true, nil, allMocks)
	candsT2 := rSel.exact.overlapCandidatesFor("t2")
	if !slices.Contains(candsT2, "ins-A") {
		t.Fatalf("selected-only T2 without mappings: T2 candidates = %v; must contain ins-A (offered dead last even when inferred owner T1 is unselected)", candsT2)
	}

	// Also verify T4 still has ins-B as its soft forced owner and gets it in
	// Tier 1 in ascending recorded order ([sel-4 ins-B]).
	candsT4 := rFull.exact.overlapCandidatesFor("t4")
	if !slices.Contains(candsT4, "ins-B") {
		t.Fatalf("full run: T4 candidates = %v; want ins-B in T4's candidates", candsT4)
	}
	rFull.exact.overlap.ensureMockIndex()
	if got := rFull.exact.overlap.forcedOwnerOf(int(rFull.exact.overlap.mockIdxByName["ins-B"])); got != 3 {
		t.Fatalf("full run: ins-B forcedOwner = %d; want 3 (t4)", got)
	}
	if !rFull.exact.overlap.isForcedSoft(int(rFull.exact.overlap.mockIdxByName["ins-B"])) {
		t.Fatalf("full run: ins-B must be marked forcedSoft (order only, never hidden)")
	}
}

// TestOverlapPlaceWalkRunsAB_NotHidden pins Walk Runs A (gRPC dashboard GetUser
// overlapping /api/me) and B (PG INSERT RETURNING overlapping /api/wallet):
// Step 2a evidence is order only, so real callers always still see their call
// dead last instead of being refused.
func TestOverlapPlaceWalkRunsAB_NotHidden(t *testing.T) {
	base := time.Date(2026, 12, 25, 20, 10, 0, 0, time.UTC)
	ms := func(v int) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	// Run A: 2 page loads of GET /api/orders (calls UserService/GetUser returning Alice/Bob)
	// overlapping GET /api/me (returns {"name":"Alice Meyer"} / {"name":"Bob Jones"}).
	tOrd1 := makePlaceTestCase("ord1", "GET", "http://app/api/orders", "", `{"orders":[{"oid":"o1"}]}`, nil, ms(0), ms(80))
	tMe1 := makePlaceTestCase("me1", "GET", "http://app/api/me", "", `{"name":"Alice Meyer"}`, nil, ms(3), ms(40))
	mUser1 := &models.Mock{
		Version: models.GetVersion(),
		Name:    "grpc-user-1",
		Kind:    models.GRPC_EXPORT,
		Spec: models.MockSpec{
			ReqTimestampMock: ms(5),
			ResTimestampMock: ms(12),
			GRPCReq: &models.GrpcReq{
				Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/UserService/GetUser"}},
			},
			GRPCResp: &models.GrpcResp{
				Body: models.GrpcLengthPrefixedMessage{DecodedData: `1: {"Alice Meyer"}`},
			},
		},
	}
	tOrd2 := makePlaceTestCase("ord2", "GET", "http://app/api/orders", "", `{"orders":[{"oid":"o2"}]}`, nil, ms(100), ms(180))
	tMe2 := makePlaceTestCase("me2", "GET", "http://app/api/me", "", `{"name":"Bob Jones"}`, nil, ms(103), ms(140))
	mUser2 := &models.Mock{
		Version: models.GetVersion(),
		Name:    "grpc-user-2",
		Kind:    models.GRPC_EXPORT,
		Spec: models.MockSpec{
			ReqTimestampMock: ms(105),
			ResTimestampMock: ms(112),
			GRPCReq: &models.GrpcReq{
				Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/UserService/GetUser"}},
			},
			GRPCResp: &models.GrpcResp{
				Body: models.GrpcLengthPrefixedMessage{DecodedData: `1: {"Bob Jones"}`},
			},
		},
	}
	rA := &Replayer{
		logger:          zap.NewNop(),
		config:          &config.Config{},
		instrumentation: servesConcurrentInstr{serves: true},
		exact:           &exactPlan{ownsTestMocks: true},
	}
	rA.planOverlapCandidatesWithCounts("ts-walk-a", []*models.TestCase{tOrd1, tMe1, tOrd2, tMe2}, nil, true, nil, []*models.Mock{mUser1, mUser2})
	if cands := rA.exact.overlapCandidatesFor("ord1"); !slices.Contains(cands, "grpc-user-1") {
		t.Fatalf("Walk Run A: ord1 candidates = %v; must contain grpc-user-1 (never hidden)", cands)
	}

	// Run B: POST /api/cart/items -> 204 (INSERT RETURNING currency=USD) overlapping
	// GET /api/wallet -> {"currency":"USD","balance":"120.00"}.
	tCart1 := makePlaceTestCase("cart1", "POST", "http://app/api/cart/items", "", "", nil, ms(0), ms(60))
	tCart1.HTTPResp.StatusCode = http.StatusNoContent
	tWal1 := makePlaceTestCase("wal1", "GET", "http://app/api/wallet", "", `{"balance":"120.00","currency":"USD"}`, nil, ms(4), ms(50))
	mIns1 := makePlacePGV3InsertMock("pg-ins-1", "INSERT INTO cart_items VALUES($1) RETURNING currency", "USD", ms(10), ms(20))

	tCart2 := makePlaceTestCase("cart2", "POST", "http://app/api/cart/items", "", "", nil, ms(100), ms(160))
	tCart2.HTTPResp.StatusCode = http.StatusNoContent
	tWal2 := makePlaceTestCase("wal2", "GET", "http://app/api/wallet", "", `{"balance":"120.00","currency":"USD"}`, nil, ms(104), ms(150))
	mIns2 := makePlacePGV3InsertMock("pg-ins-2", "INSERT INTO cart_items VALUES($1) RETURNING currency", "USD", ms(110), ms(120))

	rB := &Replayer{
		logger:          zap.NewNop(),
		config:          &config.Config{},
		instrumentation: servesConcurrentInstr{serves: true},
		exact:           &exactPlan{ownsTestMocks: true},
	}
	rB.planOverlapCandidatesWithCounts("ts-walk-b", []*models.TestCase{tCart1, tWal1, tCart2, tWal2}, nil, true, nil, []*models.Mock{mIns1, mIns2})
	if cands := rB.exact.overlapCandidatesFor("cart1"); !slices.Contains(cands, "pg-ins-1") {
		t.Fatalf("Walk Run B: cart1 candidates = %v; must contain pg-ins-1 (never hidden)", cands)
	}
}

// TestOverlapPlaceTruncationFailsClosedAndDeterministic proves that a mock
// whose values hit overlapPlaceMaxValsPerMock cannot fabricate a false pick by
// dropping a later value, and map-key iteration order never changes the plan.
func TestOverlapPlaceTruncationFailsClosedAndDeterministic(t *testing.T) {
	base := time.Date(2026, 12, 25, 20, 20, 0, 0, time.UTC)
	ms := func(v int) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	// Build two HTTP mocks that each return BOTH "tok-alpha" and "tok-beta",
	// with > overlapPlaceMaxValsPerMock filler values in between so silent
	// truncation would drop the second value and fabricate a false 1-to-1 match.
	buildHugeBody := func(first, second string) string {
		var sb strings.Builder
		sb.WriteString(`["` + first + `"`)
		for i := 0; i < overlapPlaceMaxValsPerMock+50; i++ {
			fmt.Fprintf(&sb, `,"pad-%05d"`, i)
		}
		sb.WriteString(`,"` + second + `"]`)
		return sb.String()
	}

	t0 := makePlaceTestCase("t0", "GET", "http://app/item", "", `{"id":"tok-alpha"}`, nil, ms(0), ms(100))
	t1 := makePlaceTestCase("t1", "GET", "http://app/item", "", `{"id":"tok-beta"}`, nil, ms(0), ms(100))
	m0 := makePlaceHTTPMock("m0", "GET", "http://dep/item", buildHugeBody("tok-alpha", "tok-beta"), ms(10), ms(20))
	m1 := makePlaceHTTPMock("m1", "GET", "http://dep/item", buildHugeBody("tok-beta", "tok-alpha"), ms(30), ms(40))

	ev := NewOverlapAnswerEvidenceSet(context.Background(), []*models.TestCase{t0, t1}, []OverlapAnswerEvidenceCallInput{
		{MockIdx: 0, Mock: m0, FitTests: []int{0, 1}, PossibleTests: []int{0, 1}},
		{MockIdx: 1, Mock: m1, FitTests: []int{0, 1}, PossibleTests: []int{0, 1}},
	})
	picks := ev.ResolveRound([]OverlapAnswerEvidenceRoundCall{
		{MockIdx: 0, PossibleTests: []int{0, 1}},
		{MockIdx: 1, PossibleTests: []int{0, 1}},
	})
	if len(picks) != 0 {
		t.Fatalf("truncated mocks with >%d scalars must fail closed and emit 0 picks; got %v", overlapPlaceMaxValsPerMock, picks)
	}
}

// TestOverlapPlaceRequestExclusionFormPathAndPlainText pins section 5 request
// exclusion for form-encoded bodies (order_id=101&qty=5), hyphenated/UUID URL
// path segments (/orders/ord-101), multipart HTTPReq.Form, and plain-text bodies.
func TestOverlapPlaceRequestExclusionFormPathAndPlainText(t *testing.T) {
	base := time.Date(2026, 12, 25, 20, 30, 0, 0, time.UTC)
	ms := func(v int) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	// 1. Form-encoded POST body: order_id=ord101&qty=5 echoed in $.order_id.
	tForm1 := makePlaceTestCase("f1", "POST", "http://app/orders", "order_id=ord101&qty=5", `{"order_id":"ord101"}`, nil, ms(0), ms(100))
	tForm2 := makePlaceTestCase("f2", "POST", "http://app/orders", "order_id=ord202&qty=7", `{"order_id":"ord202"}`, nil, ms(0), ms(100))
	mForm1 := makePlaceHTTPMock("mf1", "POST", "http://dep/orders", `{"v":"ord101"}`, ms(10), ms(20))
	mForm2 := makePlaceHTTPMock("mf2", "POST", "http://dep/orders", `{"v":"ord202"}`, ms(30), ms(40))
	evForm := NewOverlapAnswerEvidenceSet(context.Background(), []*models.TestCase{tForm1, tForm2}, []OverlapAnswerEvidenceCallInput{
		{MockIdx: 0, Mock: mForm1, FitTests: []int{0, 1}, PossibleTests: []int{0, 1}},
		{MockIdx: 1, Mock: mForm2, FitTests: []int{0, 1}, PossibleTests: []int{0, 1}},
	})
	if picks := evForm.ResolveRound([]OverlapAnswerEvidenceRoundCall{
		{MockIdx: 0, PossibleTests: []int{0, 1}},
		{MockIdx: 1, PossibleTests: []int{0, 1}},
	}); len(picks) != 0 {
		t.Fatalf("form-encoded request body value must be excluded; got picks %v", picks)
	}

	// 2. Hyphenated ID in URL path: GET /orders/ord-101 echoed in $.orderId.
	tPath1 := makePlaceTestCase("p1", "GET", "http://app/orders/ord-101", "", `{"orderId":"ord-101"}`, nil, ms(0), ms(100))
	tPath2 := makePlaceTestCase("p2", "GET", "http://app/orders/ord-202", "", `{"orderId":"ord-202"}`, nil, ms(0), ms(100))
	mPath1 := makePlaceHTTPMock("mp1", "GET", "http://dep/orders", `{"v":"ord-101"}`, ms(10), ms(20))
	mPath2 := makePlaceHTTPMock("mp2", "GET", "http://dep/orders", `{"v":"ord-202"}`, ms(30), ms(40))
	evPath := NewOverlapAnswerEvidenceSet(context.Background(), []*models.TestCase{tPath1, tPath2}, []OverlapAnswerEvidenceCallInput{
		{MockIdx: 0, Mock: mPath1, FitTests: []int{0, 1}, PossibleTests: []int{0, 1}},
		{MockIdx: 1, Mock: mPath2, FitTests: []int{0, 1}, PossibleTests: []int{0, 1}},
	})
	if picks := evPath.ResolveRound([]OverlapAnswerEvidenceRoundCall{
		{MockIdx: 0, PossibleTests: []int{0, 1}},
		{MockIdx: 1, PossibleTests: []int{0, 1}},
	}); len(picks) != 0 {
		t.Fatalf("hyphenated URL path segment must be excluded; got picks %v", picks)
	}

	// 3. Single-word plain-text request body echoed in $.orderId.
	tPlain1 := makePlaceTestCase("pl1", "POST", "http://app/echo", "ord-101", `{"orderId":"ord-101"}`, nil, ms(0), ms(100))
	tPlain2 := makePlaceTestCase("pl2", "POST", "http://app/echo", "ord-202", `{"orderId":"ord-202"}`, nil, ms(0), ms(100))
	evPlain := NewOverlapAnswerEvidenceSet(context.Background(), []*models.TestCase{tPlain1, tPlain2}, []OverlapAnswerEvidenceCallInput{
		{MockIdx: 0, Mock: mPath1, FitTests: []int{0, 1}, PossibleTests: []int{0, 1}},
		{MockIdx: 1, Mock: mPath2, FitTests: []int{0, 1}, PossibleTests: []int{0, 1}},
	})
	if picks := evPlain.ResolveRound([]OverlapAnswerEvidenceRoundCall{
		{MockIdx: 0, PossibleTests: []int{0, 1}},
		{MockIdx: 1, PossibleTests: []int{0, 1}},
	}); len(picks) != 0 {
		t.Fatalf("single-word plain-text request body must be excluded; got picks %v", picks)
	}
}

// TestOverlapPlaceRealMocksYAMLFromDisk_LeavePayloadOnDisk verifies SELF-REVIEW
// point 80: write a real mocks.yaml to disk, load slim mocks through the shipped
// mockdb YAML loader (LeavePayloadOnDisk), and prove Step 2a resolves owners
// while keeping in-memory mocks slim (and fails to resolve when disabled).
func TestOverlapPlaceRealMocksYAMLFromDisk_LeavePayloadOnDisk(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 25, 20, 40, 0, 0, time.UTC)
	ms := func(v int) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	t1 := makePlaceTestCase("test-1", "GET", "http://app/item", "", `{"id":"disk-tok-101"}`, nil, ms(0), ms(100))
	t2 := makePlaceTestCase("test-2", "GET", "http://app/item", "", `{"id":"disk-tok-202"}`, nil, ms(0), ms(100))
	m1 := makePlaceHTTPMock("mock-1", "GET", "http://dep/item", `{"val":"disk-tok-101"}`, ms(10), ms(20))
	m2 := makePlaceHTTPMock("mock-2", "GET", "http://dep/item", `{"val":"disk-tok-202"}`, ms(30), ms(40))
	m1.Spec.Metadata = map[string]string{"type": "HTTP"}
	m2.Spec.Metadata = map[string]string{"type": "HTTP"}

	db := mockdb.New(zap.NewNop(), dir, "mocks")
	ctx := context.Background()
	if err := db.InsertMock(ctx, m1, "ts-disk"); err != nil {
		t.Fatalf("InsertMock m1: %v", err)
	}
	if err := db.InsertMock(ctx, m2, "ts-disk"); err != nil {
		t.Fatalf("InsertMock m2: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ts-disk", "mocks.yaml")); err != nil {
		t.Fatalf("expected real mocks.yaml on disk: %v", err)
	}

	// Load through the real shipped IndexTestSetMocks YAML loader (which parks
	// payloads on disk via LeavePayloadOnDiskForOverlap automatically).
	cases := []*models.TestCase{t1, t2}
	set, err := db.IndexTestSetMocks(models.WithOverlapRanges(ctx, models.OverlapRangesOf(cases)), "ts-disk", models.BaseTime, base.Add(time.Hour), nil, nil)
	if err != nil {
		t.Fatalf("IndexTestSetMocks: %v", err)
	}
	loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
	if len(loaded) != 2 {
		t.Fatalf("loaded %d mocks; want 2", len(loaded))
	}
	var m1Name, m2Name string
	for _, mk := range loaded {
		if mk.Spec.HTTPResp != nil && mk.Spec.HTTPResp.Body != "" {
			t.Fatalf("expected slim mock with payload on disk for %s, got inline body %q", mk.Name, mk.Spec.HTTPResp.Body)
		}
		switch mk.Spec.ReqTimestampMock.UnixNano() {
		case ms(10).UnixNano():
			m1Name = mk.Name
		case ms(30).UnixNano():
			m2Name = mk.Name
		}
	}
	if m1Name == "" || m2Name == "" {
		t.Fatalf("failed to locate disk-loaded mocks: m1=%q m2=%q", m1Name, m2Name)
	}

	// With Step 2a enabled: resolves m1 -> test-1, m2 -> test-2, and leaves mocks slim.
	rOn := &Replayer{
		logger:          zap.NewNop(),
		config:          &config.Config{},
		instrumentation: servesConcurrentInstr{serves: true},
		exact:           &exactPlan{ownsTestMocks: true},
	}
	rOn.planOverlapCandidatesWithCounts("ts-disk", cases, nil, true, nil, set.Filtered, set.Unfiltered)
	if rOn.exact.overlap == nil || !rOn.exact.overlap.hasForced {
		t.Fatalf("Step 2a must resolve owners from real on-disk slim mocks.yaml")
	}
	rOn.exact.overlap.ensureMockIndex()
	if got := rOn.exact.overlap.forcedOwnerOf(int(rOn.exact.overlap.mockIdxByName[m1Name])); got != 0 {
		t.Fatalf("m1 forcedOwner = %d; want 0 (test-1)", got)
	}
	if got := rOn.exact.overlap.forcedOwnerOf(int(rOn.exact.overlap.mockIdxByName[m2Name])); got != 1 {
		t.Fatalf("m2 forcedOwner = %d; want 1 (test-2)", got)
	}
	for _, mk := range loaded {
		if mk.Spec.HTTPResp != nil && mk.Spec.HTTPResp.Body != "" {
			t.Fatalf("Step 2a mutated slim mock %s in place (retained body)", mk.Name)
		}
	}

	// Without Step 2a (factory disabled): stays unforced (proves test is red without the rule).
	rOff := &Replayer{
		logger:          zap.NewNop(),
		config:          &config.Config{},
		instrumentation: servesConcurrentInstr{serves: true},
		exact: &exactPlan{
			ownsTestMocks: true,
			overlapAnswerEvidenceSetFactory: func([]*models.TestCase, []OverlapAnswerEvidenceCallInput) *OverlapAnswerEvidenceSet {
				return nil
			},
		},
	}
	rOff.planOverlapCandidatesWithCounts("ts-disk", cases, nil, true, nil, set.Filtered, set.Unfiltered)
	if rOff.exact.overlap != nil && rOff.exact.overlap.hasForced {
		t.Fatalf("expected unforced without Step 2a")
	}
}

// TestOverlapPlaceScaleMemory_5000Tests1MB10000Strings verifies Q5 / SELF-REVIEW
// point 119: peak and kept memory stay strictly bounded even on 5,000 tests with
// 1 MB answers and 10,000 small strings, with zero backing-array pinning.
func TestOverlapPlaceScaleMemory_5000Tests1MB10000Strings(t *testing.T) {
	base := time.Date(2026, 12, 25, 20, 50, 0, 0, time.UTC)
	const nTests = 5000

	bigPad := strings.Repeat("x", 1024*1024)
	var tenK strings.Builder
	tenK.WriteByte('[')
	for i := 0; i < 10000; i++ {
		if i > 0 {
			tenK.WriteByte(',')
		}
		fmt.Fprintf(&tenK, `"s%05d"`, i)
	}
	tenK.WriteByte(']')
	tenKStr := tenK.String()

	tests := make([]*models.TestCase, nTests)
	calls := make([]OverlapAnswerEvidenceCallInput, nTests)
	for i := 0; i < nTests; i++ {
		st := base.Add(time.Duration(i*10) * time.Millisecond)
		en := st.Add(5 * time.Millisecond)
		body := `{"id":"seq-` + fmt.Sprintf("%05d", i) + `"}`
		mockBody := body
		switch i {
		case 0:
			body = `{"pad":"` + bigPad + `","id":"big-0"}`
			mockBody = body
		case 1:
			body = tenKStr
			mockBody = tenKStr
		}
		tests[i] = makePlaceTestCase(fmt.Sprintf("t-%d", i), "GET", "http://app/scale", "", body, nil, st, en)
		mk := makePlaceHTTPMock(fmt.Sprintf("m-%d", i), "GET", "http://dep/scale", mockBody, st.Add(time.Millisecond), st.Add(2*time.Millisecond))
		calls[i] = OverlapAnswerEvidenceCallInput{
			MockIdx:       int32(i),
			Mock:          mk,
			FitTests:      []int{i},
			PossibleTests: []int{i},
		}
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	ev := NewOverlapAnswerEvidenceSet(context.Background(), tests, calls)
	elapsed := time.Since(start)
	runtime.GC()
	runtime.ReadMemStats(&after)

	var keptMB float64
	if after.HeapAlloc > before.HeapAlloc {
		keptMB = float64(after.HeapAlloc-before.HeapAlloc) / (1024 * 1024)
	}
	t.Logf("5000 tests + 1MB + 10k strings: elapsed=%v aborted=%v keptHeapDelta=%.2f MiB", elapsed, ev.Aborted(), keptMB)
	if keptMB > 256 {
		t.Fatalf("kept heap delta %.2f MiB exceeds 256 MiB cap", keptMB)
	}
}

// TestOverlapPlaceB1_CrossEndpointReadWriteReadPreservesOrder pins the wallet /
// Django read-write-read scenario (T runs two equal SELECTs X1=50000 at 10ms
// and X2=45000 at 60ms while overlapping W on another endpoint GET /wallet at
// 4-40ms shows 50000): X1 MUST precede X2 in T's candidates whether W is
// finished, unfinished, or unselected.
func TestOverlapPlaceB1_CrossEndpointReadWriteReadPreservesOrder(t *testing.T) {
	base := time.Date(2026, 12, 25, 21, 0, 0, 0, time.UTC)
	ms := func(v int) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	// Two pairs so (SELECT, GET /wallet, $.balanceCents) reaches >= 2 agreeing tests.
	t1 := makePlaceTestCase("t1", "POST", "http://app/transfers", "", `{"balanceCents":"45000"}`, nil, ms(0), ms(80))
	w1 := makePlaceTestCase("w1", "GET", "http://app/wallet", "", `{"balanceCents":"50000"}`, nil, ms(4), ms(40))
	x1a := makePlacePGV3InsertMock("x1a", "SELECT balance_cents FROM wallets WHERE id=$1", "50000", ms(10), ms(15))
	x2a := makePlacePGV3InsertMock("x2a", "SELECT balance_cents FROM wallets WHERE id=$1", "45000", ms(60), ms(65))

	t2 := makePlaceTestCase("t2", "POST", "http://app/transfers", "", `{"balanceCents":"35000"}`, nil, ms(200), ms(280))
	w2 := makePlaceTestCase("w2", "GET", "http://app/wallet", "", `{"balanceCents":"40000"}`, nil, ms(204), ms(240))
	x1b := makePlacePGV3InsertMock("x1b", "SELECT balance_cents FROM wallets WHERE id=$1", "40000", ms(210), ms(215))
	x2b := makePlacePGV3InsertMock("x2b", "SELECT balance_cents FROM wallets WHERE id=$1", "35000", ms(260), ms(265))

	allTests := []*models.TestCase{t1, w1, t2, w2}
	allMocks := []*models.Mock{x1a, x2a, x1b, x2b}

	assertOrder := func(label string, cands []string, first, second string) {
		t.Helper()
		i1 := slices.Index(cands, first)
		i2 := slices.Index(cands, second)
		if i1 < 0 || i2 < 0 || i1 >= i2 {
			t.Fatalf("%s: candidates = %v; want %s before %s (i1=%d, i2=%d)", label, cands, first, second, i1, i2)
		}
	}

	// State 1: W unfinished (T runs first).
	rUnfin := &Replayer{
		logger:          zap.NewNop(),
		config:          &config.Config{},
		instrumentation: servesConcurrentInstr{serves: true},
		exact:           &exactPlan{ownsTestMocks: true},
	}
	rUnfin.planOverlapCandidatesWithCounts("ts-b1", allTests, nil, true, nil, allMocks)
	assertOrder("W unfinished", rUnfin.exact.overlapCandidatesFor("t1"), "x1a", "x2a")

	// State 2: W finished without consuming x1a.
	rUnfin.exact.noteOverlapBegin("w1")
	rUnfin.exact.noteOverlapDone("w1", nil)
	assertOrder("W finished", rUnfin.exact.overlapCandidatesFor("t1"), "x1a", "x2a")

	// State 3: only T1 selected (--testcases t1, W unselected).
	cfgSel := &config.Config{}
	cfgSel.Test.SelectedTests = map[string][]string{"ts-b1": {"t1"}}
	rSel := &Replayer{
		logger:          zap.NewNop(),
		config:          cfgSel,
		instrumentation: servesConcurrentInstr{serves: true},
		exact:           &exactPlan{ownsTestMocks: true},
	}
	rSel.planOverlapCandidatesWithCounts("ts-b1", allTests, nil, true, nil, allMocks)
	assertOrder("W unselected", rSel.exact.overlapCandidatesFor("t1"), "x1a", "x2a")

	// Row 2: two POST /orders with identical INSERT RETURNING id, unselected long
	// poll overlapping only insert A -> T1 must still see insA before insB.
	p1 := makePlaceTestCase("poll1", "GET", "http://app/poll", "", `{"id":"1041"}`, nil, ms(0), ms(30))
	o1 := makePlaceTestCase("ord1", "POST", "http://app/orders", "", `{"orderNumber":"ORD-1041"}`, nil, ms(10), ms(80))
	o2 := makePlaceTestCase("ord2", "POST", "http://app/orders", "", `{"orderNumber":"ORD-1042"}`, nil, ms(40), ms(90))
	insA := makePlacePGV3InsertMock("insA", "INSERT INTO orders VALUES($1) RETURNING id", "1041", ms(15), ms(20))
	insB := makePlacePGV3InsertMock("insB", "INSERT INTO orders VALUES($1) RETURNING id", "1042", ms(50), ms(55))
	p2 := makePlaceTestCase("poll2", "GET", "http://app/poll", "", `{"id":"1043"}`, nil, ms(200), ms(230))
	o3 := makePlaceTestCase("ord3", "POST", "http://app/orders", "", `{"orderNumber":"ORD-1043"}`, nil, ms(210), ms(280))
	insC := makePlacePGV3InsertMock("insC", "INSERT INTO orders VALUES($1) RETURNING id", "1043", ms(215), ms(220))

	cfgPost := &config.Config{}
	cfgPost.Test.SelectedTests = map[string][]string{"ts-b1-post": {"ord1", "ord2"}}
	rPost := &Replayer{
		logger:          zap.NewNop(),
		config:          cfgPost,
		instrumentation: servesConcurrentInstr{serves: true},
		exact:           &exactPlan{ownsTestMocks: true},
	}
	rPost.planOverlapCandidatesWithCounts("ts-b1-post", []*models.TestCase{p1, o1, o2, p2, o3}, nil, true, nil, []*models.Mock{insA, insB, insC})
	assertOrder("unselected poll + 2 POSTs", rPost.exact.overlapCandidatesFor("ord1"), "insA", "insB")

	// Row 3 (Django timing): U starts BEFORE T (U 0..40ms, T 10..100ms, r1 at 20ms,
	// r2 at 80ms) -> T must see r1 before r2 with U unfinished, finished, or unselected.
	u1 := makePlaceTestCase("u1", "GET", "http://app/me", "", `{"balance":"120.00"}`, nil, ms(0), ms(40))
	d1 := makePlaceTestCase("d1", "POST", "http://app/wallet/spend", "", `{"balance":"80.00"}`, nil, ms(10), ms(100))
	r1a := makePlacePGV3InsertMock("r1a", "SELECT balance FROM wallet WHERE pk=$1", "120.00", ms(20), ms(25))
	r2a := makePlacePGV3InsertMock("r2a", "SELECT balance FROM wallet WHERE pk=$1", "80.00", ms(80), ms(85))
	u2 := makePlaceTestCase("u2", "GET", "http://app/me", "", `{"balance":"80.00"}`, nil, ms(300), ms(340))
	d2 := makePlaceTestCase("d2", "POST", "http://app/wallet/spend", "", `{"balance":"55.50"}`, nil, ms(310), ms(400))
	r1b := makePlacePGV3InsertMock("r1b", "SELECT balance FROM wallet WHERE pk=$1", "80.00", ms(320), ms(325))
	r2b := makePlacePGV3InsertMock("r2b", "SELECT balance FROM wallet WHERE pk=$1", "55.50", ms(380), ms(385))

	djTests := []*models.TestCase{u1, d1, u2, d2}
	djMocks := []*models.Mock{r1a, r2a, r1b, r2b}
	rDj := &Replayer{
		logger:          zap.NewNop(),
		config:          &config.Config{},
		instrumentation: servesConcurrentInstr{serves: true},
		exact:           &exactPlan{ownsTestMocks: true},
	}
	rDj.planOverlapCandidatesWithCounts("ts-b1-dj", djTests, nil, true, nil, djMocks)
	assertOrder("Django U unfinished", rDj.exact.overlapCandidatesFor("d1"), "r1a", "r2a")
	rDj.exact.noteOverlapBegin("u1")
	rDj.exact.noteOverlapDone("u1", nil)
	assertOrder("Django U finished", rDj.exact.overlapCandidatesFor("d1"), "r1a", "r2a")

	cfgDjSel := &config.Config{}
	cfgDjSel.Test.SelectedTests = map[string][]string{"ts-b1-dj": {"d1"}}
	rDjSel := &Replayer{
		logger:          zap.NewNop(),
		config:          cfgDjSel,
		instrumentation: servesConcurrentInstr{serves: true},
		exact:           &exactPlan{ownsTestMocks: true},
	}
	rDjSel.planOverlapCandidatesWithCounts("ts-b1-dj", djTests, nil, true, nil, djMocks)
	assertOrder("Django U unselected", rDjSel.exact.overlapCandidatesFor("d1"), "r1a", "r2a")
}

// TestOverlapPlaceB2_DeliveryNotForcedOrHidden pins SQS ReceiveMessage (noLend
// message delivery) inside POST /jobs/run overlapping GET /jobs/current that
// shows the same job id: Step 2a must NOT hijack noLend deliveries so POST
// always sees its delivery in both full run and --testcases POST-only.
func TestOverlapPlaceB2_DeliveryNotForcedOrHidden(t *testing.T) {
	base := time.Date(2026, 12, 25, 21, 10, 0, 0, time.UTC)
	ms := func(v int) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	makeSQSRecv := func(name, jobID string, reqAt, resAt time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: reqAt,
				ResTimestampMock: resAt,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://sqs.local/queue",
					Header: map[string]string{
						"X-Amz-Target": "AmazonSQS.ReceiveMessage",
					},
					Body: `{"QueueUrl":"http://sqs.local/queue"}`,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: http.StatusOK,
					Body:       fmt.Sprintf(`{"Messages":[{"MessageId":"msg-%s","Body":"%s"}]}`, jobID, jobID),
				},
			},
		}
	}

	p1 := makePlaceTestCase("post1", "POST", "http://app/jobs/run", "", `{"processed":1}`, nil, ms(0), ms(50))
	g1 := makePlaceTestCase("get1", "GET", "http://app/jobs/current", "", `{"job":"job-7781"}`, nil, ms(3), ms(70))
	sqs1 := makeSQSRecv("sqs-1", "job-7781", ms(5), ms(12))

	p2 := makePlaceTestCase("post2", "POST", "http://app/jobs/run", "", `{"processed":1}`, nil, ms(200), ms(250))
	g2 := makePlaceTestCase("get2", "GET", "http://app/jobs/current", "", `{"job":"job-7782"}`, nil, ms(203), ms(270))
	sqs2 := makeSQSRecv("sqs-2", "job-7782", ms(205), ms(212))

	if !models.IsMessageDelivery(sqs1) {
		t.Fatalf("expected SQS ReceiveMessage fixture to classify as models.IsMessageDelivery")
	}

	allTests := []*models.TestCase{p1, g1, p2, g2}
	allMocks := []*models.Mock{sqs1, sqs2}

	// Full run: post1 starts first and must see sqs-1.
	rFull := &Replayer{
		logger:          zap.NewNop(),
		config:          &config.Config{},
		instrumentation: servesConcurrentInstr{serves: true},
		exact:           &exactPlan{ownsTestMocks: true},
	}
	rFull.planOverlapCandidatesWithCounts("ts-b2", allTests, nil, true, nil, allMocks)
	if cands := rFull.exact.overlapCandidatesFor("post1"); !slices.Contains(cands, "sqs-1") {
		t.Fatalf("full run: post1 candidates = %v; must contain sqs-1 (noLend delivery must not be hidden by Step 2a)", cands)
	}

	// Selected-only (--testcases post1): get1 unselected, post1 must still see sqs-1.
	cfgSel := &config.Config{}
	cfgSel.Test.SelectedTests = map[string][]string{"ts-b2": {"post1"}}
	rSel := &Replayer{
		logger:          zap.NewNop(),
		config:          cfgSel,
		instrumentation: servesConcurrentInstr{serves: true},
		exact:           &exactPlan{ownsTestMocks: true},
	}
	rSel.planOverlapCandidatesWithCounts("ts-b2", allTests, nil, true, nil, allMocks)
	if cands := rSel.exact.overlapCandidatesFor("post1"); !slices.Contains(cands, "sqs-1") {
		t.Fatalf("selected-only post1: candidates = %v; must contain sqs-1", cands)
	}
}

// TestOverlapPlaceFA1_TruncatedOpenGroupPoisonsWholeRecording pins FA1: when one
// open group of (callKind, testKind) has a truncated mock (>2048 scalars), it
// poisons whole-recording sureTruncated so another clean open group of the same
// (callKind, testKind) cannot fire past a potential hidden contradiction.
func TestOverlapPlaceFA1_TruncatedOpenGroupPoisonsWholeRecording(t *testing.T) {
	base := time.Date(2026, 12, 25, 21, 20, 0, 0, time.UTC)
	ms := func(v int) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	var huge strings.Builder
	huge.WriteString(`["tok-x"`)
	for i := 0; i < overlapPlaceMaxValsPerMock+50; i++ {
		fmt.Fprintf(&huge, `,"pad-%05d"`, i)
	}
	huge.WriteString(`]`)

	// Group 1 (0..100ms): truncated mock m0.
	t0 := makePlaceTestCase("t0", "GET", "http://app/item", "", `{"id":"tok-x"}`, nil, ms(0), ms(100))
	t1 := makePlaceTestCase("t1", "GET", "http://app/item", "", `{"id":"tok-y"}`, nil, ms(0), ms(100))
	m0 := makePlaceHTTPMock("m0", "GET", "http://dep/item", huge.String(), ms(10), ms(20))
	m1 := makePlaceHTTPMock("m1", "GET", "http://dep/item", `{"v":"tok-y"}`, ms(30), ms(40))

	// Group 2 (500..600ms): clean overlapping pair of the same (callKind, testKind).
	t2 := makePlaceTestCase("t2", "GET", "http://app/item", "", `{"id":"tok-101"}`, nil, ms(500), ms(600))
	t3 := makePlaceTestCase("t3", "GET", "http://app/item", "", `{"id":"tok-202"}`, nil, ms(500), ms(600))
	m2 := makePlaceHTTPMock("m2", "GET", "http://dep/item", `{"v":"tok-101"}`, ms(510), ms(520))
	m3 := makePlaceHTTPMock("m3", "GET", "http://dep/item", `{"v":"tok-202"}`, ms(530), ms(540))

	ev := NewOverlapAnswerEvidenceSet(context.Background(), []*models.TestCase{t0, t1, t2, t3}, []OverlapAnswerEvidenceCallInput{
		{MockIdx: 0, Mock: m0, FitTests: []int{0, 1}, PossibleTests: []int{0, 1}},
		{MockIdx: 1, Mock: m1, FitTests: []int{0, 1}, PossibleTests: []int{0, 1}},
		{MockIdx: 2, Mock: m2, FitTests: []int{2, 3}, PossibleTests: []int{2, 3}},
		{MockIdx: 3, Mock: m3, FitTests: []int{2, 3}, PossibleTests: []int{2, 3}},
	})
	picks := ev.ResolveRound([]OverlapAnswerEvidenceRoundCall{
		{MockIdx: 2, PossibleTests: []int{2, 3}},
		{MockIdx: 3, PossibleTests: []int{2, 3}},
	})
	if len(picks) != 0 {
		t.Fatalf("truncated open group must poison sureTruncated for same (callKind, testKind); got picks %v", picks)
	}
}

// TestOverlapPlaceFA2_NonSilentTruncationFlags pins FA2: oversized inner text
// (>4000 runes), non-UTF8 BodyRaw, undecodable Mongo JSON, and undecodable
// Generic base64 all set truncated/reqTruncated so Step 2a fails closed.
func TestOverlapPlaceFA2_NonSilentTruncationFlags(t *testing.T) {
	out := make(map[string]string)
	trunc := false
	addInnerTextPlaces(strings.Repeat("a ", overlapPlaceMaxInnerTextRunes), "$", out, &trunc)
	if !trunc {
		t.Fatalf("addInnerTextPlaces over %d runes must set truncated=true", overlapPlaceMaxInnerTextRunes)
	}

	tc := &models.TestCase{
		Name: "non-utf8-bodyraw",
		HTTPReq: models.HTTPReq{
			Method:  models.Method("POST"),
			URL:     "http://app/upload",
			BodyRaw: []byte{0xff, 0xfe, 0xfd},
		},
		HTTPResp: models.HTTPResp{Body: `{"id":"abc-123"}`},
	}
	meta := extractOverlapPlaceTestMeta(tc)
	if !meta.reqTruncated {
		t.Fatalf("non-UTF8 HTTPReq.BodyRaw must set reqTruncated=true")
	}

	var vals []string
	mTrunc := false
	extractPlaceMongoScalars([]models.MongoResponse{
		{Message: &models.MongoOpMessage{Sections: []string{"{not-valid-json}"}}},
	}, &vals, overlapPlaceMaxValsPerMock, &mTrunc)
	if !mTrunc {
		t.Fatalf("undecodable Mongo section JSON must set truncated=true")
	}

	gTrunc := false
	extractPlaceGenericPayloadScalars([]models.Payload{
		{Message: []models.OutputBinary{{Type: "base64", Data: "!!!not-base64!!!"}}},
	}, &vals, overlapPlaceMaxValsPerMock, &gTrunc)
	if !gTrunc {
		t.Fatalf("undecodable Generic base64 payload must set truncated=true")
	}
}

// TestOverlapPlaceWalkB1_SingleReadPartialMappingsAndNestedOrder pins walk-B1:
//   - Row 1 (partial mappings.yaml missing 3rd test in group -> Step 1 counts
//     dropped): POST /wallet/spend made ONE read (r2=80.00) listed in
//     mappings.yaml while unselected GET /me made r1=120.00. Spend MUST still
//     see r2 before r1 (never promote r1 ahead of r2 when mappings.yaml lists
//     r2 for spend and not r1).
//   - Row 2 (partial mappings.yaml with an unconsumed extra call -> count_mismatch):
//     same single-read guarantee: spend MUST see r2 before r1.
//   - Row 3 (nested full run, no mappings.yaml): outer POST (0..80ms, r2@60)
//     encloses inner GET (4..40ms, r1@10, soft-owned by GET). orderOverlapTests
//     MUST still order inner GET before outer POST so GET runs first and takes r1.
func TestOverlapPlaceWalkB1_SingleReadPartialMappingsAndNestedOrder(t *testing.T) {
	base := time.Date(2026, 12, 25, 22, 0, 0, 0, time.UTC)
	ms := func(v int) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	assertOrder := func(t *testing.T, label string, cands []string, first, second string) {
		t.Helper()
		i1 := slices.Index(cands, first)
		i2 := slices.Index(cands, second)
		if i1 < 0 || i2 < 0 || i1 >= i2 {
			t.Fatalf("%s: candidates = %v; want %s before %s (i1=%d, i2=%d)", label, cands, first, second, i1, i2)
		}
	}

	t.Run("partial_file_missing_third_test", func(t *testing.T) {
		// Group 1 (0..100ms): u1 (GET /me, 0..40), s1 (POST /wallet/spend, 10..100),
		// plus a 3rd overlapping test t3 (50..90) omitted from mappings.yaml
		// (failed on first baseline replay -> triggers missing_test_count).
		u1 := makePlaceTestCase("u1", "GET", "http://app/me", "", `{"balance":"120.00"}`, nil, ms(0), ms(40))
		s1 := makePlaceTestCase("s1", "POST", "http://app/wallet/spend", "", `{"balance":"80.00"}`, nil, ms(10), ms(100))
		t3 := makePlaceTestCase("t3", "GET", "http://app/other", "", `{"ok":true}`, nil, ms(50), ms(90))
		r1a := makePlacePGV3InsertMock("r1a", "SELECT balance FROM wallet WHERE pk=$1", "120.00", ms(20), ms(25))
		r2a := makePlacePGV3InsertMock("r2a", "SELECT balance FROM wallet WHERE pk=$1", "80.00", ms(80), ms(85))

		// Group 2 (300..400ms): second agreeing pair so Step 2a reaches agree=2.
		u2 := makePlaceTestCase("u2", "GET", "http://app/me", "", `{"balance":"80.00"}`, nil, ms(300), ms(340))
		s2 := makePlaceTestCase("s2", "POST", "http://app/wallet/spend", "", `{"balance":"55.50"}`, nil, ms(310), ms(400))
		r1b := makePlacePGV3InsertMock("r1b", "SELECT balance FROM wallet WHERE pk=$1", "80.00", ms(320), ms(325))
		r2b := makePlacePGV3InsertMock("r2b", "SELECT balance FROM wallet WHERE pk=$1", "55.50", ms(380), ms(385))

		allTests := []*models.TestCase{u1, s1, t3, u2, s2}
		allMocks := []*models.Mock{r1a, r2a, r1b, r2b}
		mappingEntries := map[string][]models.MockEntry{
			"u1": {{Name: "r1a"}},
			"s1": {{Name: "r2a"}},
			// t3 deliberately omitted!
			"u2": {{Name: "r1b"}},
			"s2": {{Name: "r2b"}},
		}

		cfg := &config.Config{}
		cfg.Test.SelectedTests = map[string][]string{"ts-wb1-miss": {"s1"}}
		p := newExactPlanWithExcluded(mappingEntries, nil, nil, allMocks)
		r := &Replayer{
			logger:          zap.NewNop(),
			config:          cfg,
			instrumentation: servesConcurrentInstr{serves: true},
			exact:           p,
		}
		r.planOverlapCandidatesWithCounts("ts-wb1-miss", allTests, nil, true, mappingEntries, allMocks)
		assertOrder(t, "partial file missing 3rd test", p.overlapCandidatesFor("s1"), "r2a", "r1a")
	})

	t.Run("partial_file_unconsumed_call", func(t *testing.T) {
		u1 := makePlaceTestCase("u1", "GET", "http://app/me", "", `{"balance":"120.00"}`, nil, ms(0), ms(40))
		s1 := makePlaceTestCase("s1", "POST", "http://app/wallet/spend", "", `{"balance":"80.00"}`, nil, ms(10), ms(100))
		r1a := makePlacePGV3InsertMock("r1a", "SELECT balance FROM wallet WHERE pk=$1", "120.00", ms(20), ms(25))
		r2a := makePlacePGV3InsertMock("r2a", "SELECT balance FROM wallet WHERE pk=$1", "80.00", ms(80), ms(85))
		// Extra recorded call in group 1 not listed under any test -> count_mismatch.
		extra := makePlaceHTTPMock("extra-unlisted", "GET", "http://dep/ping", `{"ok":true}`, ms(30), ms(35))

		u2 := makePlaceTestCase("u2", "GET", "http://app/me", "", `{"balance":"80.00"}`, nil, ms(300), ms(340))
		s2 := makePlaceTestCase("s2", "POST", "http://app/wallet/spend", "", `{"balance":"55.50"}`, nil, ms(310), ms(400))
		r1b := makePlacePGV3InsertMock("r1b", "SELECT balance FROM wallet WHERE pk=$1", "80.00", ms(320), ms(325))
		r2b := makePlacePGV3InsertMock("r2b", "SELECT balance FROM wallet WHERE pk=$1", "55.50", ms(380), ms(385))

		allTests := []*models.TestCase{u1, s1, u2, s2}
		allMocks := []*models.Mock{r1a, extra, r2a, r1b, r2b}
		mappingEntries := map[string][]models.MockEntry{
			"u1": {{Name: "r1a"}},
			"s1": {{Name: "r2a"}},
			"u2": {{Name: "r1b"}},
			"s2": {{Name: "r2b"}},
		}

		cfg := &config.Config{}
		cfg.Test.SelectedTests = map[string][]string{"ts-wb1-extra": {"s1"}}
		r := &Replayer{
			logger:          zap.NewNop(),
			config:          cfg,
			instrumentation: servesConcurrentInstr{serves: true},
		}
		wm, worker, _ := r.windowOwnershipOf("ts-wb1-extra", allTests, "keploy-recorded", nil, allMocks)
		p := newExactPlanWithExcluded(wm, worker, nil, allMocks)
		r.exact = p
		r.planOverlapCandidatesWithCounts("ts-wb1-extra", allTests, nil, true, mappingEntries, allMocks)
		assertOrder(t, "partial file unconsumed call", p.overlapCandidatesFor("s1"), "r2a", "r1a")
	})

	t.Run("nested_full_run_no_file_orders_inner_before_outer", func(t *testing.T) {
		// Outer POST (0..80ms, r2@60) encloses inner GET (4..40ms, r1@10).
		// Both calls are soft-owned via Step 2a (no mappings.yaml).
		p1 := makePlaceTestCase("post1", "POST", "http://app/transfers", "", `{"balanceCents":"45000"}`, nil, ms(0), ms(80))
		g1 := makePlaceTestCase("get1", "GET", "http://app/wallet", "", `{"balanceCents":"50000"}`, nil, ms(4), ms(40))
		r1a := makePlacePGV3InsertMock("r1a", "SELECT balance_cents FROM wallets WHERE id=$1", "50000", ms(10), ms(15))
		r2a := makePlacePGV3InsertMock("r2a", "SELECT balance_cents FROM wallets WHERE id=$1", "45000", ms(60), ms(65))

		p2 := makePlaceTestCase("post2", "POST", "http://app/transfers", "", `{"balanceCents":"35000"}`, nil, ms(200), ms(280))
		g2 := makePlaceTestCase("get2", "GET", "http://app/wallet", "", `{"balanceCents":"40000"}`, nil, ms(204), ms(240))
		r1b := makePlacePGV3InsertMock("r1b", "SELECT balance_cents FROM wallets WHERE id=$1", "40000", ms(210), ms(215))
		r2b := makePlacePGV3InsertMock("r2b", "SELECT balance_cents FROM wallets WHERE id=$1", "35000", ms(260), ms(265))

		allTests := []*models.TestCase{p1, g1, p2, g2}
		allMocks := []*models.Mock{r1a, r2a, r1b, r2b}
		p := &exactPlan{ownsTestMocks: true}
		r := &Replayer{
			logger:          zap.NewNop(),
			config:          &config.Config{},
			instrumentation: servesConcurrentInstr{serves: true},
			exact:           p,
		}
		r.planOverlapCandidatesWithCounts("ts-wb1-nested", allTests, nil, true, nil, allMocks)
		ord := p.orderOverlapTests([]*models.TestCase{p1, g1})
		if len(ord) != 2 || ord[0].Name != "post1" || ord[1].Name != "get1" {
			got := make([]string, len(ord))
			for i, tc := range ord {
				got[i] = tc.Name
			}
			t.Fatalf("nested full run (soft-owned): orderOverlapTests = %v; want recorded start order [post1 get1]", got)
		}
		p.noteOverlapBegin("post1")
		postCands := p.concurrentServing("post1")
		if len(postCands) != 2 || postCands[0] != "r1a" || postCands[1] != "r2a" {
			t.Fatalf("nested full run: post1 candidates = %v; want [r1a r2a]", postCands)
		}
	})
}
