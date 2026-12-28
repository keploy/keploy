package http

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/protocolbuffers/protoscope"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// message is the bytes of a protobuf message written as protoscope text.
func message(t *testing.T, text string) string {
	t.Helper()
	b, err := protoscope.NewScanner(text).Exec()
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func answer(contentType, body string) models.HTTPResp {
	return models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": contentType}, Body: body}
}

// cart is a cart's id, an item with its quantity, the time it was answered at,
// a price as a double and two tags. The quantity 200 takes a byte that is not
// UTF-8.
const (
	cart   = `1: {"cart-42"} 2: {1: {"ITEM-9"} 2: 200} 3: 1798114469 4: 9.5 5: {"a"} 5: {"b"}`
	pbType = "application/x-protobuf"
)

func TestMatch_Protobuf(t *testing.T) {
	type row struct {
		live     string // protoscope
		noise    map[string][]string
		off, on  bool // the verdict with compareAll off and on
		diff     *models.FieldDiff
		category models.FailureCategory // with compareAll on
	}
	for name, r := range map[string]row{
		"the same": {live: cart, off: true, on: true},
		"different fields in another order": {off: true, on: true,
			live: `5: {"a"} 5: {"b"} 4: 9.5 3: 1798114469 2: {2: 200 1: {"ITEM-9"}} 1: {"cart-42"}`},
		"a nested value": {off: true, live: strings.Replace(cart, "200", "201", 1),
			diff: &models.FieldDiff{Changed: []string{"2.2"}, Learnable: []string{"2.2"}}, category: models.SchemaUnchanged},
		"two values": {off: true, live: strings.NewReplacer("200", "201", "469", "470").Replace(cart),
			diff: &models.FieldDiff{Changed: []string{"2.2", "3"}, Learnable: []string{"2.2", "3"}}, category: models.SchemaUnchanged},
		"a field added": {off: true, live: cart + ` 6: 1`,
			diff: &models.FieldDiff{Added: []string{"6"}}, category: models.SchemaAdded},
		"a field removed": {off: true, live: strings.Replace(cart, "4: 9.5", "", 1),
			diff: &models.FieldDiff{Removed: []string{"4"}}, category: models.SchemaBroken},
		"a repeated field in another order": {off: true, live: strings.Replace(cart, `5: {"a"} 5: {"b"}`, `5: {"b"} 5: {"a"}`, 1),
			diff: &models.FieldDiff{Changed: []string{"5"}, Reordered: true}, category: models.SchemaUnchanged},
		"noise on the field that changed": {off: true, on: true, live: strings.Replace(cart, "469", "470", 1),
			noise: map[string][]string{"body": {"3"}}},
		"noise on a nested field": {off: true, on: true, live: strings.Replace(cart, "200", "201", 1),
			noise: map[string][]string{"body.2.2": {}}},
		"noise, and another field that changed": {off: true, live: strings.NewReplacer("200", "201", "469", "470").Replace(cart),
			noise: map[string][]string{"body": {"3"}},
			diff:  &models.FieldDiff{Changed: []string{"2.2"}, Learnable: []string{"2.2"}}, category: models.SchemaUnchanged},
		"a pattern the value matches": {off: true, on: true, live: strings.Replace(cart, "469", "470", 1),
			noise: map[string][]string{"body.3": {`^\d{10}$`}}},
		// Learning field 3 whole would overrule the pattern.
		"a pattern the value does not match": {off: true, live: strings.Replace(cart, "1798114469", "7", 1),
			noise: map[string][]string{"body.3": {`^\d{10}$`}},
			diff:  &models.FieldDiff{Changed: []string{"3"}}, category: models.SchemaUnchanged},
		// Which field a name means is not known without a schema, so field 3 may
		// be the one the pattern holds.
		"a pattern on a field by its name": {off: true, live: strings.Replace(cart, "469", "470", 1),
			noise: map[string][]string{"body.created_at": {`^\d{4}$`}},
			diff:  &models.FieldDiff{Changed: []string{"3"}}, category: models.SchemaUnchanged},
		"noise on the whole body": {off: true, on: true, live: `9: 9`, noise: map[string][]string{"body": {}}},
	} {
		for _, compareAll := range []bool{false, true} {
			want := r.off
			if compareAll {
				want = r.on
			}
			tc := &models.TestCase{Name: "post-cart-1", HTTPResp: answer(pbType, message(t, cart)), Noise: r.noise}
			live := answer(pbType, message(t, r.live))
			pass, res := Match(tc, &live, nil, false, compareAll, zap.NewNop(), false)
			b := res.BodyResult[0]
			if pass != want || b.Normal != want {
				t.Errorf("%s, compareAll %v: passed %v, body %v, want %v", name, compareAll, pass, b.Normal, want)
			}
			if !reflect.DeepEqual(b.FieldDiff, r.diff) {
				t.Errorf("%s, compareAll %v: difference %+v, want %+v", name, compareAll, b.FieldDiff, r.diff)
			}
			if name != "noise on the whole body" && name != "the same" && b.Type != models.Protobuf {
				t.Errorf("%s: read as %s", name, b.Type)
			}
			if b.Expected != tc.HTTPResp.Body || b.Actual != live.Body {
				t.Errorf("%s: the result does not hold the bodies as they came", name)
			}
			if d := b.FieldDiff; d != nil && d.Reordered && !pass && !strings.Contains(res.FailureInfo.Assessment.Reasons[0], "another order") {
				t.Errorf("%s: graded %v", name, res.FailureInfo.Assessment.Reasons)
			}
			if !pass && res.FailureInfo.Risk != map[models.FailureCategory]models.RiskLevel{models.SchemaAdded: models.Low, models.SchemaUnchanged: models.Medium, models.SchemaBroken: models.High}[r.category] {
				t.Errorf("%s: risk %s for %s", name, res.FailureInfo.Risk, r.category)
			}
			if !pass && (len(res.FailureInfo.Category) != 1 || res.FailureInfo.Category[0] != r.category || res.FailureInfo.Assessment == nil) {
				t.Errorf("%s: graded %v %v, want %s", name, res.FailureInfo.Category, res.FailureInfo.Assessment, r.category)
			}
			// Kept where values are masked, so it may name fields only.
			if d, _ := json.Marshal(b.FieldDiff); strings.Contains(string(d), "1798") || strings.Contains(string(d), "ITEM") {
				t.Errorf("%s: a value in %s", name, d)
			}
		}
	}
}

// ignoreOrdering ignores a repeated field's order, as it does a JSON array's.
func TestMatch_ProtobufIgnoreOrdering(t *testing.T) {
	tc := &models.TestCase{HTTPResp: answer(pbType, message(t, `5: {"a"} 5: {"b"}`))}
	live := answer(pbType, message(t, `5: {"b"} 5: {"a"}`))
	if pass, res := Match(tc, &live, nil, true, true, zap.NewNop(), false); !pass || res.BodyResult[0].FieldDiff != nil {
		t.Errorf("passed %v with %v", pass, res.BodyResult[0].FieldDiff)
	}
}

// The noise of a run or a test set applies as a test case's own does.
func TestMatch_ProtobufConfiguredNoise(t *testing.T) {
	tc := &models.TestCase{HTTPResp: answer(pbType, message(t, cart))}
	live := answer(pbType, message(t, strings.Replace(cart, "469", "470", 1)))
	noise := map[string]map[string][]string{"body": {"3": {}}}
	if pass, _ := Match(tc, &live, noise, false, true, zap.NewNop(), false); !pass {
		t.Error("failed on a field the run's noise names")
	}
}

func TestMatch_ProtobufUnderTheProvenSwitch(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	tc := &models.TestCase{HTTPResp: answer(pbType, message(t, cart))}
	live := answer(pbType, message(t, strings.Replace(cart, "200", "201", 1)))
	if pass, _ := Match(tc, &live, nil, false, false, zap.NewNop(), false); pass {
		t.Error("the proven switch asserts every body, and passed a changed one")
	}
}

// What is not one protobuf message on both sides is compared as before.
func TestMatch_NotProtobufIsAsBefore(t *testing.T) {
	rec, changed := message(t, cart), message(t, strings.Replace(cart, "200", "201", 1))
	encoded := answer(pbType, changed)
	encoded.Header["Content-Encoding"] = "snappy"
	for name, r := range map[string]struct {
		rec, live models.HTTPResp
		off, on   bool
	}{
		"bytes that are no message":         {rec: answer(pbType, rec), live: answer(pbType, "<html>error</html>"), off: true},
		"recorded bytes that are none":      {rec: answer(pbType, "<html>error</html>"), live: answer(pbType, rec), off: true},
		"an empty answer":                   {rec: answer(pbType, rec), live: answer(pbType, "")},
		"an empty recording":                {rec: answer(pbType, ""), live: answer(pbType, rec)},
		"a JSON answer":                     {rec: answer(pbType, rec), live: answer("application/json", `{"error":"x"}`)},
		"another type that reads as fields": {rec: answer("application/octet-stream", rec), live: answer("application/octet-stream", changed), off: true},
		"an answer of another type":         {rec: answer(pbType, rec), live: answer("application/octet-stream", changed), off: true},
		"a recording of another type":       {rec: answer("application/octet-stream", rec), live: answer(pbType, changed), off: true},
		"a stream of messages":              {rec: answer(pbType+"; delimited=true", rec), live: answer(pbType+"; delimited=true", changed), off: true},
		"an encoding keploy does not read":  {rec: encoded, live: encoded, off: true, on: true},
	} {
		for _, compareAll := range []bool{false, true} {
			want := r.off
			if compareAll {
				want = r.on
			}
			live := r.live
			_, res := Match(&models.TestCase{HTTPResp: r.rec}, &live, nil, false, compareAll, zap.NewNop(), false)
			if b := res.BodyResult[0]; b.Normal != want || b.FieldDiff != nil || b.Type == models.Protobuf {
				t.Errorf("%s, compareAll %v: body %v as %s with %v, want %v", name, compareAll, b.Normal, b.Type, b.FieldDiff, want)
			}
		}
	}
}

func TestCarriesProtobuf(t *testing.T) {
	for contentType, want := range map[string]bool{
		"application/x-protobuf": true, "Application/X-Protobuf; charset=utf-8": true, "application/protobuf": true,
		"application/vnd.google.protobuf": true, "application/proto": true, "application/vnd.acme.cart+proto": true,
		`application/x-protobuf; messageType="acme.Cart"`:     true,
		"application/x-protobuf; delimited=true":              false,
		"application/vnd.google.protobuf; encoding=delimited": false,
		"application/json": false, "application/octet-stream": false, "text/x+proto": false, "": false, ";": false,
	} {
		if got := carriesProtobuf(map[string]string{"content-type": contentType}); got != want {
			t.Errorf("%q: %v, want %v", contentType, got, want)
		}
	}
	for encoding, want := range map[string]bool{"": true, "gzip": true, "BR": true, "deflate": false, "gzip, snappy": false} {
		if got := carriesProtobuf(map[string]string{"Content-Type": pbType, "Content-Encoding": encoding}); got != want {
			t.Errorf("Content-Encoding %q: %v, want %v", encoding, got, want)
		}
	}
}

// throughJSON is a body as a JSON string held it (keploy/enterprise#4502).
func throughJSON(t *testing.T, body string) string {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var out string
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// A recording that lost bytes never fails its test: the report says to record
// again.
func TestMatch_ProtobufRecordingThatLostBytes(t *testing.T) {
	// 255 is FF 01: with FF replaced it still reads as a message, of another
	// number.
	number, double := `1: 255`, `4: 1.1 1: 2`
	for name, r := range map[string]struct {
		rec, live string
		damaged   bool
		pass      bool // with compareAll on
	}{
		"the same answer":                                    {throughJSON(t, message(t, cart)), message(t, cart), true, true},
		"another answer":                                     {throughJSON(t, message(t, cart)), message(t, strings.Replace(cart, "469", "470", 1)), true, true},
		"still a message, a number":                          {throughJSON(t, message(t, number)), message(t, `1: 254`), true, true},
		"a byte string's length is off":                      {throughJSON(t, message(t, "1: {`ff`}")), message(t, "1: {`fe`}"), true, true},
		"bytes that hold EF BF BD and one that is not UTF-8": {message(t, "1: {`efbfbdff`}"), message(t, "1: {`efbfbdfe`}"), false, false},
		"an answer that is no message":                       {throughJSON(t, message(t, number)), "<html>error</html>", false, false},
		"no message any more":                                {throughJSON(t, message(t, double)), message(t, `4: 1.2 1: 2`), true, true},
		"the app's own U+FFFD":                               {message(t, "1: {\"a\uFFFDb\"} 2: 3"), message(t, "1: {\"a\uFFFDb\"} 2: 4"), false, false},
		"the app's own U+FFFD, nested":                       {message(t, "2: {1: {\"a\uFFFDb\"} 2: 3}"), message(t, "2: {1: {\"a\uFFFDb\"} 2: 4}"), false, false},
		"the same, U+FFFD in a number":                       {"\x08\uFFFD\x01", "\x08\uFFFD\x01", false, true},
		"the app's own U+FFFD, the same":                     {message(t, "1: {\"a\uFFFDb\"}"), message(t, "1: {\"a\uFFFDb\"}"), false, true},
		"bytes that are not UTF-8, kept":                     {message(t, `1: 200 2: {"`+"\uFFFD"+`"}`), message(t, `1: 201 2: {"`+"\uFFFD"+`"}`), false, false},
	} {
		tc := &models.TestCase{HTTPResp: answer(pbType, r.rec)}
		live := answer(pbType, r.live)
		pass, res := Match(tc, &live, nil, false, true, zap.NewNop(), false)
		d := res.BodyResult[0].FieldDiff
		if damaged := d != nil && d.RecordingDamaged; damaged != r.damaged || pass != r.pass {
			t.Errorf("%s: damaged %v, passed %v, want %v %v", name, damaged, pass, r.damaged, r.pass)
		}
	}
}

// A digest of the body is forgiven when noise explains what changed in the
// body, never when the change is only reported: it is then a second sign of it.
func TestMatch_ProtobufDigestHeader(t *testing.T) {
	for name, r := range map[string]struct {
		noise map[string][]string
		pass  bool
	}{"noise": {map[string][]string{"body": {"3"}}, true}, "reported": {nil, false}} {
		tc := &models.TestCase{HTTPResp: answer(pbType, message(t, cart)), Noise: r.noise}
		tc.HTTPResp.Header["Etag"] = `"a"`
		live := answer(pbType, message(t, strings.Replace(cart, "469", "470", 1)))
		live.Header["Etag"] = `"b"`
		if pass, _ := Match(tc, &live, nil, false, false, zap.NewNop(), false, WithAutoHeaderNoise(true)); pass != r.pass {
			t.Errorf("%s: passed %v, want %v", name, pass, r.pass)
		}
	}
}

// A message that also reads as JSON (a string of ten digits is LF, LF, digits)
// failed on a changed value before protobuf was compared, and still does.
func TestMatch_ProtobufThatReadsAsJSON(t *testing.T) {
	tc := &models.TestCase{HTTPResp: answer(pbType, message(t, `1: {"9876543210"}`))}
	for _, text := range []string{`1: {"9876543211"}`, `1: {"abcdefghij"}`} {
		live := answer(pbType, message(t, text))
		if pass, _ := Match(tc, &live, nil, false, false, zap.NewNop(), false); pass {
			t.Errorf("%s passed for the recorded 9876543210", text)
		}
	}
}

// A large body is compared only when the test case fails on a difference.
func TestMatch_ProtobufTooLargeToReport(t *testing.T) {
	big := strings.Repeat("x", maxReportedBytes)
	rec, changed := message(t, `1: {"`+big+`"} 2: 200`), message(t, `1: {"`+big+`"} 2: 201`)
	for _, compareAll := range []bool{false, true} {
		live := answer(pbType, changed)
		pass, res := Match(&models.TestCase{HTTPResp: answer(pbType, rec)}, &live, nil, false, compareAll, zap.NewNop(), false)
		if d := res.BodyResult[0].FieldDiff; pass == compareAll || (d != nil) != compareAll {
			t.Errorf("compareAll %v: passed %v with %v", compareAll, pass, d)
		}
	}
}

// A report shows a protobuf body as text, on each side that has one.
func TestProtobufText(t *testing.T) {
	const cartText = "1: {\"cart-42\"}\n2: {\n  1: {\"ITEM-9\"}\n  2: 200\n}\n3: 1798114469\n4: 9.5  # 0x4023000000000000i64\n5: {\"a\"}\n5: {\"b\"}"
	rec := message(t, cart)
	ask := func(contentType, body string) models.HTTPReq {
		return models.HTTPReq{Header: map[string]string{"Content-Type": contentType}, Body: body}
	}
	kept := ask(pbType, "")
	kept.BodyUndecoded, kept.BodyRaw = true, []byte(message(t, `2: 200`))
	zipped := ask(pbType, "")
	zipped.Header["Content-Encoding"] = "gzip"
	gz, err := pkg.Compress(zap.NewNop(), "gzip", kept.BodyRaw)
	if err != nil {
		t.Fatal(err)
	}
	zipped.BodyUndecoded, zipped.BodyRaw = true, gz
	lowerCase := zipped
	lowerCase.Header = map[string]string{"content-type": pbType, "content-encoding": "gzip"}
	unzipped := ask(pbType, message(t, `2: 200`))
	unzipped.Header["Content-Encoding"] = "gzip"
	torn := zipped
	torn.BodyRaw = gz[:4]
	unread := ask(pbType, "")
	unread.Header["Content-Encoding"] = "snappy"
	unread.BodyUndecoded, unread.BodyRaw = true, kept.BodyRaw
	big := message(t, `1: {"`+strings.Repeat("x", maxReportedBytes)+`"}`)
	deep := message(t, strings.Repeat("1: {", 40)+strings.Repeat("1: 1 ", 20_000)+strings.Repeat("}", 40))
	jsonAnswer := answer("application/json", `{"error":"x"}`)

	for name, r := range map[string]struct {
		req       models.HTTPReq
		rec, live models.HTTPResp
		want      *models.ProtobufText
	}{
		"the same answer": {rec: answer(pbType, rec), live: answer(pbType, rec),
			want: &models.ProtobufText{Expected: cartText, Actual: cartText}},
		"the same answer, its fields in no order": {rec: answer(pbType, message(t, `5: 2 5: 1 1: 3`)), live: answer(pbType, message(t, `5: 2 5: 1 1: 3`)),
			want: &models.ProtobufText{Expected: "1: 3\n5: 2\n5: 1", Actual: "1: 3\n5: 2\n5: 1"}},
		"a changed value": {rec: answer(pbType, rec), live: answer(pbType, message(t, strings.Replace(cart, "200", "201", 1))),
			want: &models.ProtobufText{Expected: cartText, Actual: strings.Replace(cartText, "200", "201", 1)}},
		"fields in another order": {rec: answer(pbType, rec),
			live: answer(pbType, message(t, `5: {"a"} 5: {"b"} 4: 9.5 3: 1798114469 2: {2: 200 1: {"ITEM-9"}} 1: {"cart-42"}`)),
			want: &models.ProtobufText{Expected: cartText, Actual: cartText}},
		"a repeated field in another order": {rec: answer(pbType, message(t, `5: 1 5: 2`)), live: answer(pbType, message(t, `5: 2 5: 1`)),
			want: &models.ProtobufText{Expected: "5: 1\n5: 2", Actual: "5: 2\n5: 1"}},
		"the same bytes, of another type":               {rec: answer("application/octet-stream", rec), live: answer(pbType, rec), want: &models.ProtobufText{Actual: cartText}},
		"the same bytes, no longer said to be protobuf": {rec: answer(pbType, rec), live: answer("application/octet-stream", rec), want: &models.ProtobufText{Expected: cartText}},
		"an answer of another type":                     {rec: answer(pbType, rec), live: jsonAnswer, want: &models.ProtobufText{Expected: cartText}},
		"a recording of another type":                   {rec: jsonAnswer, live: answer(pbType, rec), want: &models.ProtobufText{Actual: cartText}},
		"U+FFFD in the app's own text": {rec: answer(pbType, message(t, "1: {\"\uFFFD\"} 2: 1")), live: answer(pbType, message(t, "1: {\"\uFFFD\"} 2: 2")),
			want: &models.ProtobufText{Expected: "1: {\"\uFFFD\"}\n2: 1", Actual: "1: {\"\uFFFD\"}\n2: 2"}},
		"a recording that lost bytes": {rec: answer(pbType, throughJSON(t, message(t, `1: 255`))), live: answer(pbType, message(t, `1: 255`)),
			want: &models.ProtobufText{Actual: "1: 255"}},
		"a request":                      {req: ask(pbType, message(t, `1: {"a"}`)), want: &models.ProtobufText{Request: `1: {"a"}`}},
		"a request kept as its bytes":    {req: kept, want: &models.ProtobufText{Request: "2: 200"}},
		"a compressed request":           {req: zipped, want: &models.ProtobufText{Request: "2: 200"}},
		"its headers in lower case":      {req: lowerCase, want: &models.ProtobufText{Request: "2: 200"}},
		"one keploy decompressed":        {req: unzipped, want: &models.ProtobufText{Request: "2: 200"}},
		"a compressed request, cut":      {req: torn},
		"an encoding keploy cannot read": {req: unread},
		"a request that is no message":   {req: ask(pbType, "<html>")},
		"a request of another type":      {req: ask("application/octet-stream", rec)},
		"a body too large to read":       {rec: answer(pbType, big), live: answer(pbType, big)},
		"a small body whose text is not": {rec: answer(pbType, deep), live: answer(pbType, message(t, `1: 1`)), want: &models.ProtobufText{Actual: "1: 1"}},
		"a request that lost bytes":      {req: ask(pbType, throughJSON(t, rec))},
		"no protobuf":                    {req: ask("application/json", "{}"), rec: jsonAnswer, live: jsonAnswer},
	} {
		if got := ProtobufText(&r.req, &r.rec, &r.live); !reflect.DeepEqual(got, r.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, r.want)
		}
	}
}
