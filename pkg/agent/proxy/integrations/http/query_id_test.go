package http

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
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
	ordHex16 := `^ord_` + digitCorePattern("0-9a-f", 16, 12) + `$`
	cusAlnum14 := `^cus_` + digitCorePattern("0-9A-Za-z", 14, 12) + `$`
	for _, tc := range []struct {
		name, rec, live string
		entries         []string
	}{
		{"a uuid query id", "/orders?id=" + queryUUID1 + "&keploy-run=1", "/orders?id=" + queryUUID2 + "&keploy-run=2", []string{uuid}},
		{"a 14-digit query id", "/orders?id=12345678901234", "/orders?id=98765432109876", []string{`^[0-9]{10,}$`}},
		{"a path id and a query uuid", "/users/1?v=" + queryUUID1, "/users/3?v=" + queryUUID2, []string{`^/users/[0-9]+$`, uuid}},
		{"a token id beside a page that is the same", "/orders?page=2&ref=ord_8ab071aa4d5a130a", "/orders?page=2&ref=ord_dcce109751713323", []string{ordHex16}},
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

// queryValueEntry masks a whole query value of its class: the values that
// differed, and no path (each begins with "/"), no short integer (a page),
// no shorter digit run than the class counts, no plain English words, and no
// snake_case enums. A token's entry confines to its common literal prefix and
// suffix (trimmed to separator boundaries) around a narrow id-shaped varying
// core; any token holding "/" or lacking a narrow id-shaped core returns ""
// so the next step names the record step alone.
func TestQueryValueEntryMasksAWholeValueOfItsShape(t *testing.T) {
	uuidCore := strings.TrimSuffix(strings.TrimPrefix(reSegUUID.String(), "^"), "$")
	for _, tc := range []struct {
		class   string
		members []string
		want    string
		masks   []string
		keeps   []string
	}{
		{"digits", []string{"12345678901234", "98765432109876"}, `^[0-9]{10,}$`, []string{"1234567890"}, []string{"/orders", "2", "123456789", "/12345678901234", "lovelaceadacountess"}},
		{"uuid", []string{queryUUID1, queryUUID2}, reSegUUID.String(), []string{strings.ToUpper(queryUUID1)}, []string{"/orders/" + queryUUID1, queryUUID1 + "x", "lovelaceadacountess"}},
		{"hex", []string{"8ab071aa4d5a130a", "dcce109751713323"}, reSegLongHex.String(), []string{"507f1f77bcf86cd799439011"}, []string{"/8ab071aa4d5a130a", "8ab071aa4d5a130", "lovelaceadacountess", "awaiting_shipment"}},
		{"token", []string{"ord_8ab071aa4d5a130a", "ord_dcce109751713323"}, `^ord_` + digitCorePattern("0-9a-f", 16, 12) + `$`, []string{"ord_0011223344556677", "ord_0aaaaaaaaaaaaaaa", "ord_aaaaaaaaaaaaaaa0"}, []string{"/orders/ord_8ab071aa4d5a130a", "/api/v1/invoices/latest", "lovelaceadacountess", "awaiting_shipment", "1234567890123456", "ord_short", "ord_12345678901", "ord_zzzzzzzzzzzzzzzz", "ord_deadbeefcafebabe", "ord_acceededfacade"}},
		{"token", []string{"ord_8ab071aa4d5a130a", "ord_8cce10975171332a"}, `^ord_` + digitCorePattern("0-9a-f", 16, 12) + `$`, []string{"ord_9fff000011112222"}, []string{"lovelaceadacountess", "awaiting_shipment", "ord_deadbeefcafebabe"}},
		{"token", []string{"ord_8AB071AA4D5A130A", "ord_DCCE109751713323"}, `^ord_` + digitCorePattern("0-9A-F", 16, 12) + `$`, []string{"ord_0011223344556677"}, []string{"ord_8ab071aa4d5a130a", "ord_DEADBEEFCAFEBABE", "lovelaceadacountess"}},
		{"token", []string{"ord_8ab071AA4d5a130a", "ord_dcce109751713323"}, `^ord_` + digitCorePattern("0-9a-fA-F", 16, 12) + `$`, []string{"ord_0011223344556677", "ord_ABCDEF0123456789"}, []string{"lovelaceadacountess", "ord_deadBEEFcafeBABE"}},
		{"token", []string{"cus_NffrFeUfNV2Hib", "cus_Qa1b2C3d4E5f6G"}, `^cus_` + digitCorePattern("0-9A-Za-z", 14, 12) + `$`, []string{"cus_Zz99Yy88Xx77Ww", "cus_0abcdefghijklm", "cus_abcdefghijklm0"}, []string{"/customers/cus_NffrFeUfNV2Hib", "/api/v1/invoices/latest", "lovelaceadacountess", "awaiting_shipment", "cancelled_by_customer", "1234567890123456", "cus_awaiting_ord", "cus_abcdefghijklmn", "cus_12345678901"}},
		{"token", []string{"cus_NffrFeUfNV2Hib", "cus_N9abCdEfGh1234"}, `^cus_` + digitCorePattern("0-9A-Za-z", 14, 12) + `$`, []string{"cus_Zz99Yy88Xx77Ww"}, []string{"lovelaceadacountess", "awaiting_shipment", "cus_abcdefghijklmn"}},
		{"token", []string{"tok_a1b2c3d4e5f6g7h8", "tok_z9y8x7w6v5u4t3s2"}, `^tok_` + digitCorePattern("0-9a-z", 16, 12) + `$`, []string{"tok_m5n6o7p8q9r0s1t2"}, []string{"lovelaceadacountess", "awaiting_shipment", "tok_abcdefghijklmnop"}},
		{"token", []string{"ulid_01ARZ3NDEKTSV4RR", "ulid_01BRZ9XYZKTSV4QQ"}, `^ulid_` + digitCorePattern("0-9A-Z", 16, 11) + `$`, []string{"ulid_01CRZ8ABCDE12345"}, []string{"lovelaceadacountess", "awaiting_shipment", "ulid_ABCDEFGHIJKLMNOP"}},
		{"token", []string{"v1.2.3-build.20261122abcdef", "v1.2.3-build.20261123fedcba"}, `^v1\.2\.3-build\.` + digitCorePattern("0-9a-f", 14, 8) + `$`, []string{"v1.2.3-build.20261124000000"}, []string{"v1.2.3-build.deadbeefcafeba", "v1.2.3-build.1234567"}},
		{"token", []string{"author:alice2024x", "author:bobby1999y"}, `^author:` + digitCorePattern("0-9a-z", 10, 9) + `$`, []string{"author:carol2025z"}, []string{"author:christophe", "author:alexandria", "author:alice202"}},
		{"token", []string{"8ab071aa4d5a130a.dat", "dcce109751713323.dat"}, `^` + digitCorePattern("0-9a-f", 16, 12) + `\.dat$`, []string{"0011223344556677.dat"}, []string{"deadbeefcafebabe.dat", "12345678901.dat"}},
		{"token", []string{"ord_12345678901234", "ord_98765432109876"}, `^ord_[0-9]{14}$`, []string{"ord_11112222333344"}, []string{"12345678901234", "ord_abcdefghijklmm"}},
		{"token", []string{"ord_123456789012", "ord_9876543210987"}, `^ord_[0-9]{12,}$`, []string{"ord_111122223333444"}, []string{"ord_12345678901", "123456789012"}},
		{"token", []string{"created-after-20261122", "created-after-20261123"}, `^created-after-[0-9]{8}$`, []string{"created-after-20261201"}, []string{"created-after-yesterday", "created-after-12345"}},
		{"token", []string{"user+1700000000@example.com", "user+1800000000@example.com"}, `^user\+[0-9]{10}@example\.com$`, []string{"user+1900000000@example.com"}, []string{"user+christophe@example.com", "christophe@example.com"}},
		{"token", []string{queryUUID1 + ".txt", queryUUID2 + ".txt"}, `^` + uuidCore + `\.txt$`, []string{strings.ToUpper(queryUUID1) + ".txt"}, []string{"/files/" + queryUUID1 + ".txt", "lovelaceadacountess.txt"}},
		{"token", []string{"item-" + queryUUID1 + ".json", "item-" + queryUUID2 + ".json"}, `^item-` + uuidCore + `\.json$`, []string{"item-" + queryUUID1 + ".json"}, []string{"/item-" + queryUUID1 + ".json", "item-lovelace.json"}},
		// Unconfinable tokens: must return "" so the next step names the record step alone.
		{"token", []string{"ab12cd34/ef56gh78", "zz99yy88/xx77ww66"}, "", nil, nil},
		{"token", []string{"cur_ab12cd34/ef56gh78", "cur_zz99yy88/xx77ww66"}, "", nil, nil},
		{"token", []string{"acme/" + queryUUID1, "acme/" + queryUUID2}, "", nil, nil},
		{"token", []string{"/orders/8ab071aa4d5a130a", "/orders/dcce109751713323"}, "", nil, nil},
		{"token", []string{"a1-b2.c3~d4e5f6g7h8", "z9-y8.x7~w6v5u4t3s2"}, "", nil, nil},
		{"token", []string{"AbCdEfGh12345678", "ZyXwVuTs87654321"}, "", nil, nil},
		{"token", []string{"ééééééééa1", "ééééééééb2", queryUUID1}, "", nil, nil},
		{"token", []string{"v1_lovelaceadacountess", "v1_turingalanmathematician"}, "", nil, nil},
		{"token", []string{"v1_deadbeefcafebabe", "v1_abcdefabcdefabcd"}, "", nil, nil},
		{"token", []string{"cus_awaiting_order_1", "cus_cancelled_order_2"}, "", nil, nil},
		{"token", []string{"long_prefix_name_a1", "long_prefix_name_b2"}, "", nil, nil},
		{"token", []string{"long_prefix_name_g1", "long_prefix_name_z2"}, "", nil, nil},
		{"token", []string{"section-introduction-2", "section-introduction-3"}, "", nil, nil},
		{"token", []string{"2026-11-22T10:15:00.123Z", "2026-11-22T10:15:00.456Z"}, "", nil, nil},
		{"token", []string{"alice2024x@example.com", "bobby1999y@example.com"}, "", nil, nil},
		{"token", []string{"alice2024@example.com", "bob77abcdefgh@example.com"}, "", nil, nil},
		{"token", []string{"report2024abc.pdf", "invoice99xyz1.pdf"}, "", nil, nil},
		{"token", []string{"ab12cd34ef.svc.local", "zz98yy76xx.svc.local"}, "", nil, nil},
		{"token", []string{"2026-a1b2c3d4e5f6", "2026-z9y8x7w6v5u4"}, "", nil, nil},
		{"token", []string{"2026-8ab071aa4d5a130a", "2026-dcce109751713323"}, "", nil, nil},
		{"token", []string{"+8ab071aa4d5a130a", "+dcce109751713323"}, "", nil, nil},
		{"token", []string{"ord_8ab071aa4d5a130a"}, "", nil, nil},
	} {
		got := queryValueEntry(tc.class, tc.members)
		if got != tc.want {
			t.Errorf("queryValueEntry(%s, %q) = %q, want %q", tc.class, tc.members, got, tc.want)
			continue
		}
		if got == "" {
			continue
		}
		re := regexp.MustCompile(got)
		if re.MatchString("/") || re.MatchString("/api/v1/invoices/latest") {
			t.Errorf("%s matched a path", got)
		}
		for _, v := range append(slices.Clone(tc.members[:2]), tc.masks...) {
			if !re.MatchString(v) {
				t.Errorf("%s does not mask %q", got, v)
			}
		}
		for _, v := range tc.keeps {
			if re.MatchString(v) {
				t.Errorf("%s masks %q", got, v)
			}
		}
	}
}

// digitCorePattern must match every string of length >= minLen containing a
// digit at any position 0..minLen-1, while never matching a letter-only
// string or a string shorter than minMatch, and must return "" without
// looping when minMatch < 1 or minMatch > minLen.
func TestDigitCorePatternCoversEveryDigitPositionAndRejectsLetterOnly(t *testing.T) {
	for _, tc := range []struct {
		prefix, charClass string
		minLen, minMatch  int
	}{
		{"ord_", "0-9a-f", 16, 12},
		{"cus_", "0-9A-Za-z", 14, 12},
		{"author:", "0-9a-z", 10, 9},
		{"v1.2.3-build.", "0-9a-f", 14, 8},
		{"id_", "0-9a-z", 13, 13},
	} {
		re := regexp.MustCompile("^" + regexp.QuoteMeta(tc.prefix) + digitCorePattern(tc.charClass, tc.minLen, tc.minMatch) + "$")
		for p := 0; p < tc.minLen; p++ {
			b := strings.Repeat("a", p) + "5" + strings.Repeat("a", tc.minLen-1-p)
			s := tc.prefix + b
			if !re.MatchString(s) {
				t.Errorf("%s digit at %d: %q did not match %s", tc.prefix, p, s, re)
			}
			if cls := queryValueTypeClass(s); cls != "token" {
				t.Errorf("%q classified as %q, want token", s, cls)
			}
		}
		letterOnly := tc.prefix + strings.Repeat("a", tc.minLen)
		if re.MatchString(letterOnly) {
			t.Errorf("%s matched letter-only %q", re, letterOnly)
		}
		tooShort := tc.prefix + "5" + strings.Repeat("a", tc.minMatch-2)
		if re.MatchString(tooShort) {
			t.Errorf("%s matched too-short %q", re, tooShort)
		}
	}
	for _, invalid := range []struct{ minLen, minMatch int }{
		{4, 8},
		{4, 5},
		{8, 0},
		{8, -1},
		{0, 0},
	} {
		if got := digitCorePattern("0-9a-f", invalid.minLen, invalid.minMatch); got != "" {
			t.Errorf("digitCorePattern(minLen=%d, minMatch=%d) = %q, want empty", invalid.minLen, invalid.minMatch, got)
		}
	}
}

// A confined token query-id entry (for prefixed hex ord_ or Stripe-like cus_)
// makes another id of that shape the call's own under exact serving, while
// never masking plain English words, snake_case enums, letter-only prefixed
// values, bare digits, or unrecorded paths.
func TestConfinedTokenQueryIDEntryNeverMasksWordsEnumsOrPaths(t *testing.T) {
	for _, tc := range []struct {
		name, rec, live, third string
		members                []string
		letterRec, letterLive  string
	}{
		{
			"prefixed hex order ref",
			"/orders?ref=ord_8ab071aa4d5a130a",
			"/orders?ref=ord_dcce109751713323",
			"/orders?ref=ord_0011223344556677",
			[]string{"ord_8ab071aa4d5a130a", "ord_dcce109751713323"},
			"/orders?ref=ord_deadbeefcafebabe",
			"/orders?ref=ord_acceededfacade",
		},
		{
			"Stripe-like customer id",
			"/customers?id=cus_NffrFeUfNV2Hib",
			"/customers?id=cus_Qa1b2C3d4E5f6G",
			"/customers?id=cus_Zz99Yy88Xx77Ww",
			[]string{"cus_NffrFeUfNV2Hib", "cus_Qa1b2C3d4E5f6G"},
			"/customers?id=cus_abcdefghijklmn",
			"/customers?id=cus_nopqrstuvwxyza",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := queryValueEntry("token", tc.members)
			if entry == "" {
				t.Fatalf("queryValueEntry(token, %q) returned empty", tc.members)
			}
			opts := models.OutgoingOptions{NoiseConfig: map[string]map[string][]string{"url": {entry: {}}}}
			dbA := func(t *testing.T, h *HTTP) *mockMemDb {
				return &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{
					recordedAs(t, h, "mock-a", 1, getTarget(tc.rec), jsonAnswer(200, `{"ok":true}`), nil),
				}}
			}

			// A third id of the exact same shape is answered as its own.
			h := newHTTP()
			own := serveReportedWith(t, h, dbA(t, h), opts, getTarget(tc.third))
			if own.status != 200 || len(own.reports) != 0 {
				t.Errorf("third id %s: got %d reports=%d; want 200 with no report", tc.third, own.status, len(own.reports))
			}

			// Plain English words, snake_case enums, letter-only prefixed values, and unrecorded paths must NOT match.
			for _, pair := range []struct{ rec, live string }{
				{"/search?q=lovelaceadacountess", "/search?q=turingalanmathematician"},
				{"/orders?status=awaiting_shipment", "/orders?status=cancelled_by_customer"},
				{"/api/v1/users/profile", "/api/v1/invoices/latest"},
				{tc.letterRec, tc.letterLive},
			} {
				h := newHTTP()
				dbOther := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{
					recordedAs(t, h, "mock-other", 1, getTarget(pair.rec), jsonAnswer(200, `{"hit":"other"}`), nil),
				}}
				got := serveReportedWith(t, h, dbOther, opts, getTarget(pair.live))
				if got.status == 200 {
					t.Errorf("noise %q falsely matched %s against %s (%d %q reports=%d)", entry, pair.live, pair.rec, got.status, got.body, len(got.reports))
				}
			}
		})
	}
}

// Non-id token classes (emails, filenames, field labels, hostnames) must never
// silently match a non-id word pair under exact serving: either no url-noise
// entry is emitted, or the emitted digit-requiring entry leaves the word pair
// a 502.
func TestTokenQueryIDEntryNeverMasksNonIDValuesInEitherMode(t *testing.T) {
	for _, tc := range []struct {
		name, idRec, idLive, wordRec, wordLive string
	}{
		{"email fixed length", "alice2024x@example.com", "bobby1999y@example.com", "christophe@example.com", "alexandria@example.com"},
		{"email varying length", "alice2024@example.com", "bob77abcdefgh@example.com", "christopher@example.com", "margaretha@example.com"},
		{"file name", "report2024abc.pdf", "invoice99xyz1.pdf", "annualsummary.pdf", "quarterlyplan.pdf"},
		{"field label", "author:alice2024x", "author:bobby1999y", "author:christophe", "author:alexandria"},
		{"hostname", "ab12cd34ef.svc.local", "zz98yy76xx.svc.local", "frontendxy.svc.local", "backendabc.svc.local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var noise map[string][]string
			if entry := queryValueEntry("token", []string{tc.idRec, tc.idLive}); entry != "" {
				noise = map[string][]string{entry: {}}
			}
			h := newHTTP()
			dbW := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{
				recordedAs(t, h, "mock-w", 1, getTarget("/users?v="+url.QueryEscape(tc.wordRec)), jsonAnswer(200, `{"who":"`+tc.wordRec+`"}`), nil),
			}}
			got := serveReportedWith(t, h, dbW, models.OutgoingOptions{NoiseConfig: map[string]map[string][]string{"url": noise}}, getTarget("/users?v="+url.QueryEscape(tc.wordLive)))
			if got.status == 200 {
				t.Errorf("%s falsely answered with %s under entry %v (%d %q reports=%d)", tc.wordLive, tc.wordRec, noise, got.status, got.body, len(got.reports))
			}
		})
	}
}
