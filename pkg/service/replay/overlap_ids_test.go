package replay

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestOverlapPlan_FiveIDsOfOneEndpoint: five overlapping requests of one
// endpoint, each with its own id. The first reads its row, changes it and reads
// it again; the others read their own row once. The two equal reads are offered
// to the first request in recorded order, and every other request is offered its
// own read. Which of its candidates a request takes is the parser's decision by
// the value it asks for, so requests with different ids never swap.
func TestOverlapPlan_FiveIDsOfOneEndpoint(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }
	read := func(name string, id string, at int) *models.Mock {
		return &models.Mock{Version: models.GetVersion(), Kind: models.MySQL, Name: name, Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "lifetime": "perTest"}, ReqTimestampMock: ms(at), ResTimestampMock: ms(at + 1),
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Query: "SELECT qty FROM stock WHERE id = " + id}}}}}}
	}
	uuid := func(i int) string { return fmt.Sprintf("'0b0c1f0e-7a52-4d1e-9c55-2f1f7a1f6e%02d'", i) }
	num := func(i int) string { return fmt.Sprint(i) }
	clockMS := func(i int) string { return fmt.Sprintf("%d", base.UnixMilli()+int64(i)*1000) }
	isoDT := func(i int) string { return fmt.Sprintf("'2026-12-25T10:00:%02dZ'", i) }
	for _, row := range []struct {
		name, path  string
		id          func(int) string
		oneShapeGrp bool
	}{
		{"number_in_query", "/item?id=%s", num, false},
		{"number_in_path", "/item/%s", num, false},
		{"uuid_in_query", "/item?id=%s", uuid, true},
		{"uuid_in_path", "/item/%s", uuid, true},
		{"clock_ms_in_query", "/item?id=%s", clockMS, true},
		{"iso_datetime_in_query", "/slots?at=%s", isoDT, true},
	} {
		for done := 0; done <= 5; done++ { // the other requests that have ended before the first one asks
			t.Run(fmt.Sprintf("%s/%d", row.name, done), func(t *testing.T) {
				var cases []*models.TestCase
				mocks := []*models.Mock{read("first", row.id(1), 20)}
				for i := 1; i <= 5; i++ {
					id := row.id(i)
					if id[0] == '\'' {
						id = id[1 : len(id)-1]
					}
					tc := tmplCase(i, "127.0.0.1:8080", http.MethodGet, fmt.Sprintf(row.path, id), nil, "", recorded(200, nil, "ok", nil))
					tc.HTTPReq.Timestamp, tc.HTTPResp.Timestamp = ms(2*i-2), ms(100-i)
					cases = append(cases, tc)
					if i > 1 {
						mocks = append(mocks, read(fmt.Sprintf("own-%d", i), row.id(i), 20+2*i))
					}
				}
				mocks = append(mocks, read("second", row.id(1), 80))
				r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("ids", cases, "no-mappings", nil, mocks)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks)
				r.exact = p
				r.planOverlapCandidates("ids", cases, nil, true, mocks)
				if row.oneShapeGrp && (p.overlap == nil || len(p.overlap.groups) != 1) {
					t.Fatalf("expected all 5 ids in 1 shape group, got %d groups", len(p.overlap.groups))
				}
				offered := func(i int) []string {
					return append(p.ownedServing(cases[i-1].Name), p.concurrentServing(cases[i-1].Name)...)
				}
				for i := 2; i <= 5; i++ {
					own := 0
					for _, n := range offered(i) {
						if n == fmt.Sprintf("own-%d", i) {
							own++
						}
					}
					if own != 1 {
						t.Errorf("request %d is offered its own read %d times: %v", i, own, offered(i))
					}
					if i <= done {
						p.noteShares(cases[i-1].Name, []models.MockState{{Name: fmt.Sprintf("own-%d", i)}}, nil)
					}
				}
				var got []string
				for _, n := range offered(1) {
					if n == "first" || n == "second" {
						got = append(got, n)
					}
				}
				if len(got) != 2 || got[0] != "first" {
					t.Errorf("the first request is offered its two reads as %v", got)
				}
			})
		}
	}
}

// TestOverlapInboundRouteKeys_IDsStayDifferent: two requests of one endpoint
// that differ only in an id have one base route and two exact routes, wherever
// the id is and whatever it looks like. One UUID in several spellings is one id,
// and pure spelling differences (query field order, JSON key order) share one exactRoute.
func TestOverlapInboundRouteKeys_IDsStayDifferent(t *testing.T) {
	at := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	places := map[string]func(id string) *models.TestCase{
		"query": func(id string) *models.TestCase {
			return &models.TestCase{HTTPReq: models.HTTPReq{Method: "GET", URL: "http://h/item?id=" + url.QueryEscape(id), Timestamp: at}}
		},
		"json_body": func(id string) *models.TestCase {
			return &models.TestCase{HTTPReq: models.HTTPReq{Method: "POST", URL: "http://h/item", Body: fmt.Sprintf(`{"id":%q,"full":true}`, id), Timestamp: at}}
		},
		"grpc_message": func(id string) *models.TestCase {
			return &models.TestCase{Kind: models.GRPC_EXPORT, GrpcReq: models.GrpcReq{Timestamp: at,
				Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/shop.Items/Get"}},
				Body:    models.GrpcLengthPrefixedMessage{DecodedData: fmt.Sprintf("1: {%q}\n2: 1\n", id)}}}
		},
	}
	const uuid = "5b0c1f0e-7a52-4d1e-9c55-2f1f7a1f6e01"
	for _, row := range []struct {
		name, a, b string
		same       bool
	}{
		{name: "number", a: "1", b: "2"},
		{name: "uuid", a: uuid, b: "9e4d2a7c-13b8-4f60-a2d7-c05b8e93fa02"},
		{name: "uuid_last_digit", a: uuid, b: "5b0c1f0e-7a52-4d1e-9c55-2f1f7a1f6e02"},
		{name: "uuid_without_hyphens", a: "5b0c1f0e7a524d1e9c552f1f7a1f6e01", b: "9e4d2a7c13b84f60a2d7c05b8e93fa02"},
		{name: "24_hex_digits", a: "507f1f77bcf86cd799439011", b: "507f191e810c19729de860ea"},
		{name: "ulid", a: "01KDABCDEFGHJKMNPQRSTVWXYZ", b: "01KDABCDEFGHJKMNPQRSTVWXZ0"},
		{name: "email", a: "ann@example.com", b: "bob@example.com"},
		{name: "sha256", a: strings.Repeat("ab", 32), b: strings.Repeat("ab", 31) + "ac"},
		{name: "milliseconds_of_the_recording_day", a: "1798200000123", b: "1798200000456"},
		{name: "seconds_of_the_recording_day", a: "1798200000", b: "1798200007"},
		{name: "date_time", a: "2026-12-25T10:00:00Z", b: "2026-12-25T11:00:00Z"},
		{name: "same_uuid_upper_case", a: uuid, b: strings.ToUpper(uuid), same: true},
		{name: "same_uuid_without_hyphens", a: uuid, b: strings.ReplaceAll(uuid, "-", ""), same: true},
	} {
		for place, request := range places {
			baseA, exactA := overlapInboundRouteKeys(request(row.a))
			baseB, exactB := overlapInboundRouteKeys(request(row.b))
			if baseA != baseB {
				t.Errorf("%s in %s: two base routes, %s and %s", row.name, place, baseA, baseB)
			}
			if (exactA == exactB) != row.same {
				t.Errorf("%s in %s: exact routes %s and %s, want the same: %v", row.name, place, exactA, exactB, row.same)
			}
		}
	}
	_, plain := overlapInboundRouteKeys(places["json_body"](uuid))
	if _, braces := overlapInboundRouteKeys(places["json_body"]("{" + uuid + "}")); braces != plain {
		t.Errorf("a UUID in braces is another id: %s and %s", braces, plain)
	}
	// Pure spelling rules: query field order and JSON key order yield the same exactRoute.
	_, q1 := overlapInboundRouteKeys(&models.TestCase{HTTPReq: models.HTTPReq{Method: "GET", URL: "http://h/item?b=2&a=1", Timestamp: at}})
	_, q2 := overlapInboundRouteKeys(&models.TestCase{HTTPReq: models.HTTPReq{Method: "GET", URL: "http://h/item?a=1&b=2", Timestamp: at}})
	if q1 != q2 {
		t.Errorf("reordered query fields gave different exactRoutes: %s vs %s", q1, q2)
	}
	_, j1 := overlapInboundRouteKeys(&models.TestCase{HTTPReq: models.HTTPReq{Method: "POST", URL: "http://h/item", Body: `{"full":true,"id":"` + strings.ToUpper(uuid) + `"}`, Timestamp: at}})
	_, j2 := overlapInboundRouteKeys(&models.TestCase{HTTPReq: models.HTTPReq{Method: "POST", URL: "http://h/item", Body: `{"id":"` + uuid + `","full":true}`, Timestamp: at}})
	if j1 != j2 {
		t.Errorf("reordered JSON keys / UUID case gave different exactRoutes: %s vs %s", j1, j2)
	}
}
