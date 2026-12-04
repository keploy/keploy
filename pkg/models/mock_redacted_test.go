package models

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	yamlLib "gopkg.in/yaml.v3"
)

func TestMockRedactedHelpers(t *testing.T) {
	var nilMock *Mock
	if nilMock.HasRedactions() || nilMock.HasAnyRedactedHeader() || nilMock.HasRedactedBody() || nilMock.RedactedList() != nil {
		t.Fatal("nil mock must report no redactions")
	}

	empty := &Mock{Kind: HTTP, Name: "plain"}
	if empty.HasRedactions() || empty.HasAnyRedactedHeader() || empty.HasRedactedHeader("authorization") ||
		empty.HasRotatingHeader("authorization") || empty.HasRedactedURLPath() ||
		empty.HasAnyRedactedQuery() || empty.HasExactQuery("token") || empty.HasRedactedQuery("token") || empty.HasRedactedRawQuery() ||
		empty.HasRedactedBody() || empty.HasRedactedBodyPropagated() ||
		empty.HasRedactedBodyPath("password") || empty.HasRotatingBodyPath("token") ||
		empty.HasRedactedFormKey("otp") || empty.HasRotatingFormKey("otp") ||
		empty.HasRedactedMultipartPart("secret") {
		t.Fatal("unredacted mock must report false on every helper")
	}

	m := &Mock{Kind: HTTP, Name: "redacted"}
	m.SetRedacted([]string{
		"header.x-api-key",
		"rotating.header.x-amz-security-token",
		"url.path",
		"url.query.token",
		"body.password",
		"body.items[].secret",
		"body.nested[2].pin",
		"rotating.body.oauth[].token",
		"body.form.otp",
		"rotating.body.form.WebIdentityToken",
		"body.multipart.keyfile",
		"header.x-api-key", // duplicate
		"",                 // empty ignored
	})
	if !m.HasRedactions() {
		t.Fatal("HasRedactions = false, want true")
	}
	if !m.HasAnyRedactedHeader() {
		t.Fatal("HasAnyRedactedHeader = false, want true")
	}
	if !m.HasRedactedHeader("x-api-key") || m.HasRotatingHeader("x-api-key") {
		t.Fatal("static header x-api-key mismatch")
	}
	if !m.HasRedactedHeader("x-amz-security-token") || !m.HasRotatingHeader("x-amz-security-token") {
		t.Fatal("rotating header x-amz-security-token mismatch")
	}
	if m.HasRedactedHeader("content-type") {
		t.Fatal("unmarked header content-type should not match")
	}
	if !m.HasRedactedURLPath() {
		t.Fatal("HasRedactedURLPath = false, want true")
	}
	if !m.HasAnyRedactedQuery() || !m.HasExactQuery("token") || m.HasExactQuery("page") || m.HasExactQuery("") ||
		!m.HasRedactedQuery("token") || m.HasRedactedQuery("page") || m.HasRedactedRawQuery() {
		t.Fatal("query helper mismatch")
	}
	rotQ := &Mock{}
	rotQ.AddRedacted("rotating.url.query.token")
	if !rotQ.HasExactQuery("token") || !rotQ.HasRotatingQuery("token") || rotQ.HasExactQuery("page") || rotQ.HasExactQuery("") {
		t.Fatal("HasExactQuery must match rotating.url.query.token and reject unmarked or empty names")
	}
	if !m.HasRedactedBody() || m.HasRedactedBodyPropagated() {
		t.Fatal("body presence mismatch")
	}
	if !m.HasRedactedBodyPath("password") || m.HasRotatingBodyPath("password") {
		t.Fatal("static body.password mismatch")
	}
	if !m.HasRedactedBodyPath("items[0].secret") || !m.HasRedactedBodyPath("items[42].secret") || !m.HasRedactedBodyPath("items[].secret") {
		t.Fatal("array-normalized body.items[].secret should match indexed and wildcard paths")
	}
	if !m.HasRedactedBodyPath("nested[2].pin") || m.HasRedactedBodyPath("nested[1].pin") {
		t.Fatal("indexed body.nested[2].pin must match only index 2")
	}
	if !m.HasRedactedBodyPath("oauth[0].token") || !m.HasRotatingBodyPath("oauth[3].token") || m.HasRotatingBodyPath("items[0].secret") {
		t.Fatal("rotating body path mismatch")
	}
	if !m.HasRedactedFormKey("otp") || m.HasRotatingFormKey("otp") {
		t.Fatal("static form key mismatch")
	}
	if !m.HasRedactedFormKey("WebIdentityToken") || !m.HasRotatingFormKey("WebIdentityToken") {
		t.Fatal("rotating form key mismatch")
	}
	if !m.HasRedactedMultipartPart("keyfile") || m.HasRedactedMultipartPart("readme") {
		t.Fatal("multipart helper mismatch")
	}

	// Whole-body and rawquery wildcards, and propagated non-wildcarding.
	rawQ := &Mock{}
	rawQ.AddRedacted(RedactedURLRawQuery, RedactedBodyPropagated)
	if !rawQ.HasAnyRedactedQuery() || !rawQ.HasRedactedRawQuery() || !rawQ.HasRedactedQuery("anything") {
		t.Fatal("url.rawquery must cover any query parameter")
	}
	if rawQ.HasExactQuery("token") || rawQ.HasExactQuery("anything") {
		t.Fatal("url.rawquery must not satisfy HasExactQuery")
	}
	if !rawQ.HasRedactedBody() || !rawQ.HasRedactedBodyPropagated() {
		t.Fatal("body.propagated must report HasRedactedBody and HasRedactedBodyPropagated")
	}
	if rawQ.HasRedactedBodyPath("order") || rawQ.HasRedactedFormKey("order") || rawQ.HasRedactedMultipartPart("order") {
		t.Fatal("body.propagated alone must not wildcard sibling body paths, form keys, or multipart parts")
	}
	whole := &Mock{}
	whole.AddRedacted(RedactedBody)
	if !whole.HasRedactedBody() || !whole.HasRedactedBodyPath("any.path") || !whole.HasRedactedFormKey("any") || !whole.HasRedactedMultipartPart("any") {
		t.Fatal("whole-body mark must cover body paths, form keys, and multipart parts")
	}

	// Root-array body paths ("body[].token", "body[0].pin", "rotating.body[].assertion").
	rootArr := &Mock{}
	rootArr.SetRedacted([]string{"body[].token", "body[0].pin", "rotating.body[].assertion"})
	if !rootArr.HasRedactedBody() || !rootArr.HasAnyRotatingBody() {
		t.Fatal("root-array marks must report HasRedactedBody and HasAnyRotatingBody")
	}
	if !rootArr.HasRedactedBodyPath("[0].token") || !rootArr.HasRedactedBodyPath("[5].token") || rootArr.HasRedactedBodyPath("[0].order") {
		t.Fatal("root-array body[].token must match any element's token and not sibling order")
	}
	if !rootArr.HasRedactedBodyPath("[0].pin") || rootArr.HasRedactedBodyPath("[1].pin") {
		t.Fatal("root-array body[0].pin must match only index 0")
	}
	if !rootArr.HasRedactedBodyPath("[2].assertion") || !rootArr.HasRotatingBodyPath("[2].assertion") || rootArr.HasRotatingBodyPath("[2].token") {
		t.Fatal("root-array rotating.body[].assertion mismatch")
	}

	// Clearing via empty slice resets pointer to nil.
	rawQ.SetRedacted(nil)
	if rawQ.Redacted != nil || rawQ.HasRedactions() {
		t.Fatal("SetRedacted(nil) must clear Redacted to nil")
	}
}

func TestMockRedactedHelpersZeroAllocs(t *testing.T) {
	m := &Mock{Kind: HTTP}
	m.SetRedacted([]string{
		"header.authorization",
		"rotating.header.x-amz-security-token",
		"url.path",
		"url.query.token",
		"body.items[].secret",
		"rotating.body.oauth[].token",
		"body.form.otp",
		"rotating.body.form.WebIdentityToken",
		"body.multipart.key",
	})
	allocs := testing.AllocsPerRun(100, func() {
		_ = m.HasRedactions()
		_ = m.HasAnyRedactedHeader()
		_ = m.HasRedactedHeader("authorization")
		_ = m.HasRotatingHeader("x-amz-security-token")
		_ = m.HasRedactedURLPath()
		_ = m.HasAnyRedactedQuery()
		_ = m.HasExactQuery("token")
		_ = m.HasRedactedQuery("token")
		_ = m.HasRedactedRawQuery()
		_ = m.HasRedactedBody()
		_ = m.HasRedactedBodyPropagated()
		_ = m.HasRedactedBodyPath("items[12].secret")
		_ = m.HasRotatingBodyPath("oauth[7].token")
		_ = m.HasRedactedFormKey("otp")
		_ = m.HasRotatingFormKey("WebIdentityToken")
		_ = m.HasRedactedMultipartPart("key")
	})
	if allocs != 0 {
		t.Fatalf("redaction helpers allocated %v times per run, want 0", allocs)
	}
}

func TestMockRedactedSerializationRoundTrip(t *testing.T) {
	want := []string{"body.password", "header.authorization", "rotating.header.x-amz-security-token"}
	m := &Mock{Kind: HTTP, Name: "m1"}
	m.SetRedacted([]string{want[2], want[0], want[1]})

	// JSON round-trip emits flat sorted array.
	jb, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if !strings.Contains(string(jb), `"redacted":["body.password","header.authorization","rotating.header.x-amz-security-token"]`) {
		t.Fatalf("unexpected JSON output: %s", jb)
	}
	var fromJSON Mock
	if err := json.Unmarshal(jb, &fromJSON); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if !reflect.DeepEqual(fromJSON.RedactedList(), want) {
		t.Fatalf("JSON round-trip = %v, want %v", fromJSON.RedactedList(), want)
	}

	// YAML round-trip emits flat sorted sequence.
	yb, err := yamlLib.Marshal(m)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	if !strings.Contains(string(yb), "redacted:\n    - body.password\n") {
		t.Fatalf("unexpected YAML output:\n%s", yb)
	}
	var fromYAML Mock
	if err := yamlLib.Unmarshal(yb, &fromYAML); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if !reflect.DeepEqual(fromYAML.RedactedList(), want) {
		t.Fatalf("YAML round-trip = %v, want %v", fromYAML.RedactedList(), want)
	}

	// gob round-trip preserves Positions.
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(m); err != nil {
		t.Fatalf("gob.Encode: %v", err)
	}
	var fromGob Mock
	if err := gob.NewDecoder(&buf).Decode(&fromGob); err != nil {
		t.Fatalf("gob.Decode: %v", err)
	}
	if !reflect.DeepEqual(fromGob.RedactedList(), want) {
		t.Fatalf("gob round-trip = %v, want %v", fromGob.RedactedList(), want)
	}

	// Unredacted mock omits redacted key completely in JSON and YAML.
	plain := &Mock{Kind: HTTP, Name: "plain"}
	pjb, err := json.Marshal(plain)
	if err != nil {
		t.Fatalf("json.Marshal plain: %v", err)
	}
	if strings.Contains(string(pjb), "redacted") {
		t.Fatalf("unredacted mock emitted redacted in JSON: %s", pjb)
	}
	pyb, err := yamlLib.Marshal(plain)
	if err != nil {
		t.Fatalf("yaml.Marshal plain: %v", err)
	}
	if strings.Contains(string(pyb), "redacted") {
		t.Fatalf("unredacted mock emitted redacted in YAML:\n%s", pyb)
	}
}

func TestRedactedLookupParityAndEdgeCases(t *testing.T) {
	// Nil receiver and nil/empty mocks must all return false safely with nil lookup.
	var nilLookup *RedactedLookup
	for _, l := range []*RedactedLookup{nilLookup, NewRedactedLookup(nil), NewRedactedLookup(&Mock{Kind: HTTP})} {
		if l != nil {
			t.Fatalf("expected nil RedactedLookup for nil/unmarked mock, got %+v", l)
		}
		if l.HasMarks() || l.HasWholeBodyMark() || l.HasBodyPropagated() ||
			l.HasRedactedBody() || l.HasAnyRotatingBody() ||
			l.HasExactBodyPath("password") || l.HasRedactedBodyPath("password") || l.HasRotatingBodyPath("password") ||
			l.HasExactFormKey("otp") || l.HasRedactedFormKey("otp") || l.HasRotatingFormKey("otp") ||
			l.HasExactMultipartPart("key") || l.HasRedactedMultipartPart("key") ||
			l.HasAnyRedactedHeader() || l.HasRedactedHeader("authorization") || l.HasRotatingHeader("authorization") ||
			l.HasAnyRedactedQuery() || l.HasExactQuery("token") || l.HasRedactedQuery("token") || l.HasRotatingQuery("token") ||
			l.HasRedactedURLPath() || l.HasRedactedRawQuery() {
			t.Fatal("nil RedactedLookup must report false on every method")
		}
	}

	// Rich fixture covering every prefix, root-array, nested array, mixed
	// exact+wildcard array, rotating query/header/body/form, and multipart.
	rich := &Mock{Kind: HTTP, Name: "rich"}
	rich.SetRedacted([]string{
		"header.x-api-key",
		"rotating.header.x-amz-security-token",
		"url.path",
		"url.query.token",
		"rotating.url.query.sig",
		"body.password",
		"body.items[].secret",
		"body.nested[2].pin",
		"body.matrix[0].rows[].code",
		"body[].elem_tok",
		"body[0].first_pin",
		"rotating.body.oauth[].token",
		"rotating.body[].assertion",
		"body.form.otp",
		"rotating.body.form.WebIdentityToken",
		"body.multipart.keyfile",
	})

	whole := &Mock{Kind: HTTP, Name: "whole"}
	whole.SetRedacted([]string{RedactedBody, RedactedURLRawQuery})

	prop := &Mock{Kind: HTTP, Name: "propagated"}
	prop.SetRedacted([]string{RedactedBodyPropagated})

	headers := []string{"", "x-api-key", "x-amz-security-token", "content-type"}
	queries := []string{"", "token", "sig", "page"}
	bodyPaths := []string{
		"",
		"password",
		"propagated",
		"order",
		"items[0].secret",
		"items[42].secret",
		"items[].secret",
		"items[0].public",
		"nested[2].pin",
		"nested[1].pin",
		"nested[].pin",
		"matrix[0].rows[5].code",
		"matrix[1].rows[5].code",
		"[0].elem_tok",
		"[7].elem_tok",
		"[].elem_tok",
		"[0].first_pin",
		"[1].first_pin",
		"[0].other",
		"oauth[0].token",
		"oauth[9].token",
		"[3].assertion",
		"form.otp",
		"form.WebIdentityToken",
		"multipart.keyfile",
	}
	formKeys := []string{"", "otp", "WebIdentityToken", "grant_type", "propagated"}
	mpParts := []string{"", "keyfile", "readme", "propagated"}

	for _, m := range []*Mock{rich, whole, prop} {
		l := NewRedactedLookup(m)
		if l.HasMarks() != m.HasRedactions() {
			t.Fatalf("%s: HasMarks=%v want %v", m.Name, l.HasMarks(), m.HasRedactions())
		}
		if l.HasBodyPropagated() != m.HasRedactedBodyPropagated() {
			t.Fatalf("%s: HasBodyPropagated=%v want %v", m.Name, l.HasBodyPropagated(), m.HasRedactedBodyPropagated())
		}
		if l.HasRedactedBody() != m.HasRedactedBody() {
			t.Fatalf("%s: HasRedactedBody=%v want %v", m.Name, l.HasRedactedBody(), m.HasRedactedBody())
		}
		if l.HasAnyRotatingBody() != m.HasAnyRotatingBody() {
			t.Fatalf("%s: HasAnyRotatingBody=%v want %v", m.Name, l.HasAnyRotatingBody(), m.HasAnyRotatingBody())
		}
		if l.HasAnyRedactedHeader() != m.HasAnyRedactedHeader() {
			t.Fatalf("%s: HasAnyRedactedHeader=%v want %v", m.Name, l.HasAnyRedactedHeader(), m.HasAnyRedactedHeader())
		}
		if l.HasAnyRedactedQuery() != m.HasAnyRedactedQuery() {
			t.Fatalf("%s: HasAnyRedactedQuery=%v want %v", m.Name, l.HasAnyRedactedQuery(), m.HasAnyRedactedQuery())
		}
		if l.HasRedactedURLPath() != m.HasRedactedURLPath() {
			t.Fatalf("%s: HasRedactedURLPath=%v want %v", m.Name, l.HasRedactedURLPath(), m.HasRedactedURLPath())
		}
		if l.HasRedactedRawQuery() != m.HasRedactedRawQuery() {
			t.Fatalf("%s: HasRedactedRawQuery=%v want %v", m.Name, l.HasRedactedRawQuery(), m.HasRedactedRawQuery())
		}
		for _, h := range headers {
			if got, want := l.HasRedactedHeader(h), m.HasRedactedHeader(h); got != want {
				t.Fatalf("%s: HasRedactedHeader(%q)=%v want %v", m.Name, h, got, want)
			}
			if got, want := l.HasRotatingHeader(h), m.HasRotatingHeader(h); got != want {
				t.Fatalf("%s: HasRotatingHeader(%q)=%v want %v", m.Name, h, got, want)
			}
		}
		for _, q := range queries {
			if got, want := l.HasExactQuery(q), m.HasExactQuery(q); got != want {
				t.Fatalf("%s: HasExactQuery(%q)=%v want %v", m.Name, q, got, want)
			}
			if got, want := l.HasRedactedQuery(q), m.HasRedactedQuery(q); got != want {
				t.Fatalf("%s: HasRedactedQuery(%q)=%v want %v", m.Name, q, got, want)
			}
			if got, want := l.HasRotatingQuery(q), m.HasRotatingQuery(q); got != want {
				t.Fatalf("%s: HasRotatingQuery(%q)=%v want %v", m.Name, q, got, want)
			}
		}
		for _, p := range bodyPaths {
			if got, want := l.HasRedactedBodyPath(p), m.HasRedactedBodyPath(p); got != want {
				t.Fatalf("%s: HasRedactedBodyPath(%q)=%v want %v", m.Name, p, got, want)
			}
			if got, want := l.HasRotatingBodyPath(p), m.HasRotatingBodyPath(p); got != want {
				t.Fatalf("%s: HasRotatingBodyPath(%q)=%v want %v", m.Name, p, got, want)
			}
		}
		for _, k := range formKeys {
			if got, want := l.HasRedactedFormKey(k), m.HasRedactedFormKey(k); got != want {
				t.Fatalf("%s: HasRedactedFormKey(%q)=%v want %v", m.Name, k, got, want)
			}
			if got, want := l.HasRotatingFormKey(k), m.HasRotatingFormKey(k); got != want {
				t.Fatalf("%s: HasRotatingFormKey(%q)=%v want %v", m.Name, k, got, want)
			}
		}
		for _, p := range mpParts {
			if got, want := l.HasRedactedMultipartPart(p), m.HasRedactedMultipartPart(p); got != want {
				t.Fatalf("%s: HasRedactedMultipartPart(%q)=%v want %v", m.Name, p, got, want)
			}
		}
	}

	// Verify exact-vs-wildcard distinctions.
	wl := NewRedactedLookup(whole)
	if !wl.HasWholeBodyMark() || !wl.HasRedactedRawQuery() {
		t.Fatal("whole lookup must report HasWholeBodyMark and HasRedactedRawQuery")
	}
	if wl.HasExactBodyPath("password") || wl.HasExactFormKey("otp") || wl.HasExactMultipartPart("keyfile") || wl.HasExactQuery("token") {
		t.Fatal("whole-body / rawquery wildcards must not satisfy HasExact* methods")
	}
	if !wl.HasRedactedBodyPath("password") || !wl.HasRedactedFormKey("otp") || !wl.HasRedactedMultipartPart("keyfile") || !wl.HasRedactedQuery("token") {
		t.Fatal("whole-body / rawquery wildcards must satisfy HasRedacted* methods")
	}

	// Verify body.propagated is NEVER a wildcard and never matches path "propagated".
	pl := NewRedactedLookup(prop)
	if !pl.HasBodyPropagated() || pl.HasWholeBodyMark() {
		t.Fatal("propagated lookup flags mismatch")
	}
	if pl.HasExactBodyPath("propagated") || pl.HasRedactedBodyPath("propagated") ||
		pl.HasExactBodyPath("order") || pl.HasRedactedBodyPath("order") ||
		pl.HasExactFormKey("order") || pl.HasRedactedFormKey("order") ||
		pl.HasExactMultipartPart("order") || pl.HasRedactedMultipartPart("order") {
		t.Fatal("body.propagated must never wildcard any body path, form key, or multipart part")
	}

	// Case-insensitive ASCII header lookup on RedactedLookup.
	rl := NewRedactedLookup(rich)
	if !rl.HasRedactedHeader("X-Api-Key") || !rl.HasRotatingHeader("X-Amz-Security-Token") {
		t.Fatal("RedactedLookup header lookups must handle mixed-case ASCII names")
	}
	if !rl.HasExactBodyPath("items[5].secret") || !rl.HasExactFormKey("otp") || !rl.HasExactMultipartPart("keyfile") || !rl.HasExactQuery("token") || !rl.HasExactQuery("sig") {
		t.Fatal("RedactedLookup HasExact* failed on explicitly marked positions")
	}
}

func TestRedactedLookupO1LargeMarkSet(t *testing.T) {
	const n = 10000
	positions := make([]string, 0, n+2)
	for i := 0; i < n; i++ {
		positions = append(positions, "body.field_"+strconv.Itoa(i))
	}
	positions = append(positions, "body.items[].token", "rotating.body[].assertion")
	m := &Mock{Kind: HTTP, Name: "large-redacted"}
	m.SetRedacted(positions)

	l := NewRedactedLookup(m)
	if !l.HasMarks() {
		t.Fatal("expected HasMarks=true")
	}

	// Run 10,000 hits + 10,000 misses + 10,000 array-normalized lookups.
	// With O(1) lookup this finishes in single-digit milliseconds even under -race
	// (an O(N) linear scan would perform 300M comparisons and take many seconds).
	start := time.Now()
	for i := 0; i < n; i++ {
		hit := "field_" + strconv.Itoa(i)
		if !l.HasExactBodyPath(hit) || !l.HasRedactedBodyPath(hit) {
			t.Fatalf("missing marked path %q", hit)
		}
		miss := "unmarked_" + strconv.Itoa(i)
		if l.HasExactBodyPath(miss) || l.HasRedactedBodyPath(miss) {
			t.Fatalf("unexpected hit for unmarked path %q", miss)
		}
	}
	for i := 0; i < n; i++ {
		arr := "items[" + strconv.Itoa(i) + "].token"
		if !l.HasExactBodyPath(arr) || !l.HasRedactedBodyPath(arr) {
			t.Fatalf("missing array-normalized path %q", arr)
		}
		rot := "[" + strconv.Itoa(i) + "].assertion"
		if !l.HasRotatingBodyPath(rot) {
			t.Fatalf("missing root-array rotating path %q", rot)
		}
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("30,000 RedactedLookup queries across %d marks took %v (expected O(1) sub-second)", n, elapsed)
	}

	// Steady-state lookup allocates 0 bytes on both plain and indexed paths.
	allocs := testing.AllocsPerRun(100, func() {
		_ = l.HasExactBodyPath("field_9999")
		_ = l.HasRedactedBodyPath("field_9999")
		_ = l.HasRedactedBodyPath("items[42].token")
		_ = l.HasRotatingBodyPath("[7].assertion")
		_ = l.HasRedactedBodyPath("unmarked_9999")
	})
	if allocs != 0 {
		t.Fatalf("RedactedLookup steady-state queries allocated %v times per run, want 0", allocs)
	}
}
