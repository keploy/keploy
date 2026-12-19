package http

import (
	"context"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
)

// With the switch off and strict enforcement on, keploy.yml's request-body
// entry with patterns decides a form key it names as the switch's comparison
// reads it: on the key decoded, without case, a field name at any depth. A
// key with an uppercase letter (an AWS query body's RoleSessionName, the
// IRSA WebIdentityToken), a dotted key under a field-name entry and an
// escaped key are each served while both values are inside the patterns and
// refused when the live one is outside, a recorded value the obfuscator
// redacted or not, with the switch on and off. Before, the switch-off form
// reader found an entry by its exact key: such a key both inside was refused,
// and a redacted one outside was served.
func TestAFormKeyIsHeldToTheEntryThatNamesItWithTheSwitchOnAndOff(t *testing.T) {
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	role := requestBodyNoise(map[string][]string{"RoleSessionName": {`^s-\d+$`}}).Body
	tok := requestBodyNoise(map[string][]string{"token": {`^t-\d$`}}).Body
	idEntry := requestBodyNoise(map[string][]string{"user[id]": {`^\d+$`}}).Body
	web := requestBodyNoise(map[string][]string{"WebIdentityToken": {`^eyJ`}}).Body
	webNoise := []string{`^REDACTED_abc$`, `^WebIdentityToken=[^&]+$`}
	for _, c := range []struct {
		name      string
		user      map[string][]string
		rec, live string
		noise     []string
		served    bool
	}{
		{"a CamelCase key, both inside", role, `Action=AssumeRole&RoleSessionName=s-1`, `Action=AssumeRole&RoleSessionName=s-2`, nil, true},
		{"a CamelCase key, the live value outside", role, `Action=AssumeRole&RoleSessionName=s-1`, `Action=AssumeRole&RoleSessionName=x`, nil, false},
		{"a dotted key a field-name entry names, both inside", tok, `a.token=t-1&x=a`, `a.token=t-2&x=a`, nil, true},
		{"a dotted key a field-name entry names, the live value outside", tok, `a.token=t-1&x=a`, `a.token=evil&x=a`, nil, false},
		{"an escaped key, both inside", idEntry, `user%5Bid%5D=1&x=a`, `user%5Bid%5D=2&x=a`, nil, true},
		{"an escaped key, the live value outside", idEntry, `user%5Bid%5D=1&x=a`, `user%5Bid%5D=evil&x=a`, nil, false},
		{"a redacted CamelCase key, the live value inside", web, `Action=AssumeRole&WebIdentityToken=REDACTED_abc`, `Action=AssumeRole&WebIdentityToken=eyJhbGc`, webNoise, true},
		{"a redacted CamelCase key, the live value outside", web, `Action=AssumeRole&WebIdentityToken=REDACTED_abc`, `Action=AssumeRole&WebIdentityToken=evil`, webNoise, false},
		{"a repeated key redacted second, the others inside", tok, `token=t-3&token=REDACTED_abc`, `token=t-1&token=t-2`, []string{`^REDACTED_abc$`, `^token=[^&]+$`}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Run("switch off", func(t *testing.T) {
				m := recorded("m", "/x", form, c.rec)
				m.Noise = c.noise
				db := &mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true}
				ok, _, diag, err := newHTTP().match(context.Background(), sent("/x", form, c.live), db, nil, c.user, nil, true, false, true, true, true)
				if err != nil {
					t.Fatal(err)
				}
				if ok != c.served {
					t.Errorf("served %v (miss %+v); want %v", ok, diag, c.served)
				}
				allowed, drift := mocknoise.New(httpNoiseAdapter{}, true, true).StrictReject(m, []byte(c.live), c.user)
				if allowed != c.served {
					t.Errorf("mock serving's body check allowed %v (drift %v); want %v", allowed, drift, c.served)
				}
			})
			t.Run("switch on", func(t *testing.T) {
				m := recorded("m", "/x", form, c.rec)
				m.Noise = c.noise
				if got, diag := strictMatch(t, sent("/x", form, c.live), nil, c.user, nil, m); (got != nil) != c.served {
					t.Errorf("served %v (differs %v); want %v", got != nil, differs(diag), c.served)
				}
			})
		})
	}
}

// A form key keploy.yml's patterns guard is one key however the call escapes
// it: a client that starts or stops escaping brackets, or writes a space as
// "+" or "%20", on replay, a recording that spells the key both ways, and a
// call that adds a second spelling. Both values inside the patterns are
// served and a live value outside them is refused, with the switch on and
// off, and the switch-off miss names the field. Before, with the switch off,
// the live values were looked up by the recorded key's raw text, so such a
// key counted as dropped on replay and was refused, its miss saying nothing
// differed, and a live value outside the patterns under a second spelling
// was not read, so the call was served.
func TestAGuardedFormKeyIsOneKeyHoweverItIsEscaped(t *testing.T) {
	for _, c := range []struct {
		name, entry, pat, rec, live string
		served                      bool
	}{
		{"brackets escaped at record, raw on replay, both inside", "user[id]", `^\d+$`, `user%5Bid%5D=1&x=a`, `user[id]=2&x=a`, true},
		{"brackets escaped at record, raw on replay, the live value outside", "user[id]", `^\d+$`, `user%5Bid%5D=1&x=a`, `user[id]=evil&x=a`, false},
		{"brackets raw at record, escaped on replay, both inside", "user[id]", `^\d+$`, `user[id]=1&x=a`, `user%5Bid%5D=2&x=a`, true},
		{"brackets raw at record, escaped on replay, the live value outside", "user[id]", `^\d+$`, `user[id]=1&x=a`, `user%5Bid%5D=evil&x=a`, false},
		{"a space as + at record, %20 on replay, both inside", "first name", `^[a-z]+$`, `first+name=ann&x=a`, `first%20name=bob&x=a`, true},
		{"a space as + at record, %20 on replay, the live value outside", "first name", `^[a-z]+$`, `first+name=ann&x=a`, `first%20name=Bob1&x=a`, false},
		{"a key spelled both ways at record, both inside", "user[id]", `^\d+$`, `user%5Bid%5D=1&user[id]=2&x=a`, `user[id]=3&user[id]=4&x=a`, true},
		{"a key spelled both ways at record, a live value outside", "user[id]", `^\d+$`, `user%5Bid%5D=1&user[id]=2&x=a`, `user[id]=3&user%5Bid%5D=evil&x=a`, false},
		{"a key spelled both ways at record, outside the patterns, once on replay", "user[id]", `^\d+$`, `user%5Bid%5D=abcd&user[id]=abcd&x=a`, `user[id]=abcd&x=a`, false},
		{"a second spelling on replay, the live value outside", "id", `^\d+$`, `id=1&x=a`, `id=1&%69d=evil&x=a`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			holdsGuardedFormKey(t, c.entry, c.pat, c.rec, c.live, c.served, true)
		})
	}
}

// A form key keploy.yml's patterns guard keeps its values however the call
// escapes or orders them: they are compared as the application sent them
// (URL-decoded), in any order, as the switch compares them, so a repeated
// key's values reordered on replay, or a space in a value written as "%20"
// and then "+", are the same values, even outside the patterns. A changed
// value is refused, with the switch on and off, and the switch-off miss
// names the field. Before, with the switch off, the raw values were compared
// in order, so such a call was refused, its miss saying nothing differed.
func TestAGuardedFormKeyKeepsItsValuesHoweverTheyAreEscapedOrOrdered(t *testing.T) {
	for _, c := range []struct {
		name, rec, live string
		served, named   bool
	}{
		{"a key spelled both ways at record, its values reordered on replay", `user%5Bid%5D=a&user[id]=b&x=1`, `user[id]=b&user[id]=a&x=1`, true, false},
		{"a key spelled both ways at record, a value changed on replay", `user%5Bid%5D=a&user[id]=b&x=1`, `user[id]=evil&user[id]=a&x=1`, false, true},
		{"a repeated key's values reordered on replay", `user[id]=a&user[id]=b&x=1`, `user[id]=b&user[id]=a&x=1`, true, false},
		{"a space as %20 at record, + on replay", `user[id]=a%20b&x=1`, `user[id]=a+b&x=1`, true, false},
		{"a space as %20 at record, + on replay, the value changed", `user[id]=a%20b&x=1`, `user[id]=a+bc&x=1`, false, true},
		// In a body url.ParseQuery does not read (a value or a key that
		// does not decode, or a ';'), values are the same only as written,
		// in order: the switch reads such a body, changed, as changed
		// whole, and names no field.
		{"a value that does not decode, the same on replay", `user[id]=%zz&x=1`, `user[id]=%zz&x=1`, true, false},
		{"a value that does not decode, changed on replay", `user[id]=%zz&x=1`, `user[id]=%zy&x=1`, false, false},
		{"values that do not decode, reordered on replay", `user[id]=%zz&user[id]=a&x=1`, `user[id]=a&user[id]=%zz&x=1`, false, false},
		{"values reordered beside a value that does not decode", `user[id]=a&user[id]=b&y=%zz`, `user[id]=b&user[id]=a&y=%zz`, false, false},
		{"a ';' escaped at record only", `user[id]=a%3Bb&x=1`, `user[id]=a;b&x=1`, false, false},
		{"a ';' escaped on replay only", `user[id]=a;b&x=1`, `user[id]=a%3Bb&x=1`, false, false},
		{"values holding a ';' reordered on replay", `user[id]=a;b&user[id]=c&x=1`, `user[id]=c&user[id]=a;b&x=1`, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			holdsGuardedFormKey(t, "user[id]", `^\d+$`, c.rec, c.live, c.served, c.named)
		})
	}
}

// holdsGuardedFormKey checks that a call with the form body live is served
// (served) by a recording of the form body rec, a keploy.yml request-body
// entry holding entry to the pattern pat: with the switch off by the match
// and by mock serving's body check, and with it on. Where it is refused and
// named, the switch-off miss names the field: the reason by the key's shape,
// as the switch's does (a key like these may carry a value), the live value
// outside the pattern, a string of 4 bytes among them, and the recorded
// ones beside them where rec's values of the key are outside it too, each
// side's shapes once, and the diff by its name.
func holdsGuardedFormKey(t *testing.T, entry, pat, rec, live string, served, named bool) {
	t.Helper()
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	user := requestBodyNoise(map[string][]string{entry: {pat}}).Body
	t.Run("switch off", func(t *testing.T) {
		m := recorded("m", "/x", form, rec)
		db := &mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true}
		ok, _, diag, err := newHTTP().match(context.Background(), sent("/x", form, live), db, nil, user, nil, true, false, true, true, true)
		if err != nil {
			t.Fatal(err)
		}
		if ok != served {
			t.Errorf("served %v (miss %+v); want %v", ok, diag, served)
		}
		if allowed, drift := mocknoise.New(httpNoiseAdapter{}, true, true).StrictReject(m, []byte(live), user); allowed != served {
			t.Errorf("mock serving's body check allowed %v (drift %v); want %v", allowed, drift, served)
		}
		if ok || served || !named {
			return
		}
		request, _ := http.NewRequest("POST", "http://api.example/x", strings.NewReader(live))
		request.Header.Set("Content-Type", form["Content-Type"])
		r := newHTTP().buildHTTPMismatchReport(context.Background(), request, []byte(live), &mockMemDb{mocks: []*models.Mock{m}}, nil, nil, user, diag)
		if r == nil {
			t.Fatal("no miss report")
		}
		field := "body." + models.KeyShape(entry)
		// Each side's values outside the pattern, by their lengths, each
		// length once: "the live value (...)", "the recorded values (...)".
		outside := func(side, body string) (string, int) {
			values, _ := url.ParseQuery(body)
			var shapes []string
			n := 0
			for _, v := range values[entry] {
				if shape := matcher.StringShape(len(v)); !regexp.MustCompile(pat).MatchString(v) {
					n++
					if !slices.Contains(shapes, shape) {
						shapes = append(shapes, shape)
					}
				}
			}
			switch n {
			case 0:
				return "", 0
			case 1:
				return "the " + side + " value (" + shapes[0] + ")", 1
			}
			return "the " + side + " values (" + strings.Join(shapes, ", ") + ")", n
		}
		liveValues, nLive := outside("live", live)
		recValues, nRec := outside("recorded", rec)
		if nLive == 0 || !strings.Contains(liveValues, matcher.StringShape(4)) {
			t.Fatalf("live %q holds %q outside %q; want a string of 4 bytes among them", live, liveValues, pat)
		}
		values := liveValues
		if nRec > 0 {
			values += " and " + recValues
		}
		why := matcher.PatternValuesWhy(field, []string{pat}, values, nLive+nRec > 1)
		want := []models.FieldReason{{Field: field, Why: why}}
		if !reflect.DeepEqual(r.FieldReasons, want) || !strings.Contains(r.Diff, "body."+entry+":") {
			t.Errorf("reasons %v, diff %q; want %v and body.%s named", r.FieldReasons, r.Diff, want, entry)
		}
	})
	t.Run("switch on", func(t *testing.T) {
		m := recorded("m", "/x", form, rec)
		if got, diag := strictMatch(t, sent("/x", form, live), nil, user, nil, m); (got != nil) != served {
			t.Errorf("served %v (differs %v); want %v", got != nil, differs(diag), served)
		}
	})
}

// A form key no keploy.yml entry with patterns guards is read by its raw
// text, its raw values compared in order, as before: an escaped key whose
// recorded value the obfuscator redacted, writing a pattern for the key's
// raw key=value segment beside one for the value, stays excused, with no
// entry and beside a key an entry guards, with the switch on and off; and
// with the switch off, mock serving's body check under strict enforcement
// still refuses such a key's values reordered or escaped another way.
func TestAFormKeyNoEntryGuardsIsReadByItsRawText(t *testing.T) {
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	noise := []string{`^REDACTED_abc$`, `^user%5Bsecret%5D=[^&]+$`}
	rec := `user%5Bsecret%5D=REDACTED_abc&token=t-1`
	for _, c := range []struct {
		name, live string
		user       map[string][]string
	}{
		{"no entry", `user%5Bsecret%5D=s3cr3t&token=t-1`, nil},
		{"beside a key an entry guards", `user%5Bsecret%5D=s3cr3t&token=t-2`, requestBodyNoise(map[string][]string{"token": {`^t-\d$`}}).Body},
	} {
		t.Run(c.name, func(t *testing.T) {
			live := c.live
			t.Run("switch off", func(t *testing.T) {
				m := recorded("m", "/x", form, rec)
				m.Noise = noise
				db := &mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true}
				ok, _, diag, err := newHTTP().match(context.Background(), sent("/x", form, live), db, nil, c.user, nil, true, false, true, true, true)
				if err != nil {
					t.Fatal(err)
				}
				if !ok {
					t.Errorf("refused (miss %+v)", diag)
				}
				if allowed, drift := mocknoise.New(httpNoiseAdapter{}, true, true).StrictReject(m, []byte(live), c.user); !allowed {
					t.Errorf("mock serving's body check refused it (drift %v)", drift)
				}
			})
			t.Run("switch on", func(t *testing.T) {
				m := recorded("m", "/x", form, rec)
				m.Noise = noise
				if got, diag := strictMatch(t, sent("/x", form, live), nil, c.user, nil, m); got == nil {
					t.Errorf("refused (differs %v)", differs(diag))
				}
			})
		})
	}
	tok := requestBodyNoise(map[string][]string{"token": {`^t-\d$`}}).Body
	for _, c := range []struct{ name, rec, live string }{
		{"its values reordered", `x=a&x=b&token=t-1`, `x=b&x=a&token=t-1`},
		{"a value escaped another way", `x=a+b&token=t-1`, `x=a%20b&token=t-1`},
	} {
		t.Run(c.name, func(t *testing.T) {
			if allowed, _ := mocknoise.New(httpNoiseAdapter{}, true, true).StrictReject(recorded("m", "/x", form, c.rec), []byte(c.live), tok); allowed {
				t.Error("mock serving's body check allowed it")
			}
		})
	}
}

// Every recorded value of a JSON array's guarded field that the obfuscator
// did not redact is held to keploy.yml's patterns, wherever it stands: one
// outside them is refused beside a redacted one, in either order, with the
// switch on and off. Before, with the switch off, only the last recorded
// value decided whether the field was redacted, so the redacted one last
// excused an unredacted one outside the patterns.
func TestEveryUnredactedRecordedValueOfAnArrayIsHeldWithTheSwitchOnAndOff(t *testing.T) {
	ct := map[string]string{"Content-Type": "application/json"}
	tok := requestBodyNoise(map[string][]string{"token": {`^t-\d$`}}).Body
	live := `{"items":[{"token":"t-1"},{"token":"t-2"}]}`
	for _, c := range []struct {
		rec    string
		served bool
	}{
		{`{"items":[{"token":"bbbbbb"},{"token":"REDACTED_abc"}]}`, false},
		{`{"items":[{"token":"REDACTED_abc"},{"token":"bbbbbb"}]}`, false},
		{`{"items":[{"token":"t-3"},{"token":"REDACTED_abc"}]}`, true},
		{`{"items":[{"token":"REDACTED_abc"},{"token":"t-3"}]}`, true},
	} {
		t.Run(c.rec, func(t *testing.T) {
			t.Run("switch off", func(t *testing.T) {
				m := recorded("m", "/x", ct, c.rec)
				m.Noise = []string{`^REDACTED_abc$`}
				db := &mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true}
				ok, _, _, err := newHTTP().match(context.Background(), sent("/x", ct, live), db, nil, tok, nil, true, false, true, true, true)
				if err != nil {
					t.Fatal(err)
				}
				if ok != c.served {
					t.Errorf("served %v; want %v", ok, c.served)
				}
			})
			t.Run("switch on", func(t *testing.T) {
				m := recorded("m", "/x", ct, c.rec)
				m.Noise = []string{`^REDACTED_abc$`}
				if got, diag := strictMatch(t, sent("/x", ct, live), nil, tok, nil, m); (got != nil) != c.served {
					t.Errorf("served %v (differs %v); want %v", got != nil, differs(diag), c.served)
				}
			})
		})
	}
}
