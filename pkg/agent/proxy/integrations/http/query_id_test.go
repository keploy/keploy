package http

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func getTarget(target string) string {
	return "GET " + target + " HTTP/1.1\r\nHost: users.local\r\n\r\n"
}

const (
	queryUUID1 = "550e8400-e29b-41d4-a716-446655440000"
	queryUUID2 = "6ba7b810-9dad-11d1-80b4-00c04fd430c8"
)

// A call whose URL differs from the one recording's only at query/path values
// that look like ids is a miss without url noise, and once keploy.yml holds
// those url-noise entries it is served the recording as its own with no report.
func TestAnotherIDInTheQueryIsNamedAndItsNoiseMakesTheRecordingItsOwn(t *testing.T) {
	uuid := reSegUUID.String()
	ordHex16 := `^ord_(?:[0-9a-f]*[0-9][0-9a-f]{11,}|[0-9a-f]{5,}[0-9][0-9a-f]{6,}|[0-9a-f]{10,}[0-9][0-9a-f]+|[0-9a-f]{11,}[0-9][0-9a-f]*)$`
	cusAlnum14 := `^cus_(?:[0-9A-Za-z]*[0-9][0-9A-Za-z]{11,}|[0-9A-Za-z]{3,}[0-9][0-9A-Za-z]{8,}|[0-9A-Za-z]{6,}[0-9][0-9A-Za-z]{5,}|[0-9A-Za-z]{9,}[0-9][0-9A-Za-z]{2,}|[0-9A-Za-z]{11,}[0-9][0-9A-Za-z]*)$`
	for _, tc := range []struct {
		name, rec, live string
		entries         []string
	}{
		{"a uuid query id", "/orders?id=" + queryUUID1 + "&keploy-run=1", "/orders?id=" + queryUUID2 + "&keploy-run=2", []string{uuid}},
		{"a 14-digit query id", "/orders?id=12345678901234", "/orders?id=98765432109876", []string{`^[0-9]{10,}$`}},
		{"a path id and a query uuid", "/users/1?v=" + queryUUID1, "/users/3?v=" + queryUUID2, []string{`^/users/[0-9]+$`, uuid}},
		{"a token id beside a page that is the same", "/orders?page=2&ref=ord_00000000000000a1", "/orders?page=2&ref=ord_00000000000000a2", []string{ordHex16}},
		{"a Stripe-like customer query id", "/customers?id=cus_NffrFeUfNV2Hib", "/customers?id=cus_Qa1b2C3d4E5f6G", []string{cusAlnum14}},
		{"two uuid ids, one entry", "/orders?a=" + queryUUID1 + "&b=" + queryUUID1, "/orders?a=" + queryUUID2 + "&b=" + queryUUID2, []string{uuid}},
		{"a repeated parameter, one member differs", "/orders?tag=a&tag=" + queryUUID1, "/orders?tag=" + queryUUID2 + "&tag=a", []string{uuid}},
		{"a uuid query id beside a Keploy parameter in capitals", "/orders?id=" + queryUUID1 + "&Keploy-Run=1", "/orders?id=" + queryUUID2 + "&Keploy-Run=2", []string{uuid}},
		{"a repeated parameter, a long number the same in both", "/orders?tag=12345678901234&tag=" + queryUUID1, "/orders?tag=" + queryUUID2 + "&tag=12345678901234", []string{uuid}},
		{"a repeated parameter of a uuid and a token", "/orders?tag=ord_8ab071aa4d5a130a&tag=" + queryUUID1, "/orders?tag=" + queryUUID2 + "&tag=ord_dcce109751713323", []string{uuid, ordHex16}},
		{"a path id alone", "/users/1", "/users/3", []string{`^/users/[0-9]+$`}},
		{"a value that holds a comma, the same in both", "/orders?id=" + queryUUID1 + "&tag=a%2C%20b", "/orders?id=" + queryUUID2 + "&tag=a%2C%20b", []string{uuid}},
		{"a query parameter named as a path place", "/users/1?a=" + queryUUID1 + "&url.path.1=12345678901234", "/users/3?a=" + queryUUID2 + "&url.path.1=98765432109876", []string{`^/users/[0-9]+$`, uuid, `^[0-9]{10,}$`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := func(t *testing.T, h *HTTP) *mockMemDb {
				return &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{
					recordedAs(t, h, "mock-a", 1, getTarget(tc.rec), jsonAnswer(200, `{"order":"A"}`), nil),
				}}
			}
			noise := make(map[string][]string, len(tc.entries))
			for _, e := range tc.entries {
				noise[e] = nil
			}
			h := newHTTP()
			own := serveReportedWith(t, h, db(t, h), models.OutgoingOptions{NoiseConfig: map[string]map[string][]string{"url": noise}}, getTarget(tc.live))
			if own.status != 200 || own.body != `{"order":"A"}` || len(own.reports) != 0 {
				t.Errorf("with keploy.yml's url %v, %s got %d %q with reports %+v, want the recording as its own and none", noise, tc.live, own.status, own.body, own.reports)
			}
			h = newHTTP()
			if miss := serveReported(t, h, db(t, h), getTarget(tc.live)); miss.status == 200 || len(miss.answers()) != 0 {
				t.Errorf("without url noise %s got %d %q with answer reports %+v, want a miss", tc.live, miss.status, miss.body, miss.answers())
			}
		})
	}
}

// With only the user's partial url noise entry, an unmasked query uuid still
// misses; with both entries in keploy.yml the call is answered as its own.
func TestAnotherIDInTheQueryIsNamedOutsideTheURLNoiseKeployYmlHolds(t *testing.T) {
	user := map[string][]string{"^t[0-9]+$": {}}
	both := map[string][]string{"^t[0-9]+$": {}, reSegUUID.String(): {}}
	rec, live := "/orders?at=t1&id="+queryUUID1, "/orders?at=t2&id="+queryUUID2
	db := func(t *testing.T, h *HTTP) *mockMemDb {
		return &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{
			recordedAs(t, h, "mock-a", 1, getTarget(rec), jsonAnswer(200, `{"order":"A"}`), nil),
		}}
	}
	with := func(noise map[string][]string) models.OutgoingOptions {
		return models.OutgoingOptions{NoiseConfig: map[string]map[string][]string{"url": noise}}
	}
	h := newHTTP()
	if own := serveReportedWith(t, h, db(t, h), with(both), getTarget(live)); own.status != 200 || len(own.reports) != 0 {
		t.Errorf("with keploy.yml's url %v, %s got %d with reports %+v, want the recording as its own and none", both, live, own.status, own.reports)
	}
	h = newHTTP()
	if miss := serveReportedWith(t, h, db(t, h), with(user), getTarget(live)); miss.status == 200 || len(miss.answers()) != 0 {
		t.Errorf("with only user url noise %s got %d with answer reports %+v, want a miss", live, miss.status, miss.answers())
	}
}
