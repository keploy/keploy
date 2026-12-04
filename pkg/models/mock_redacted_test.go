package models

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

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
		empty.HasAnyRedactedQuery() || empty.HasRedactedQuery("token") || empty.HasRedactedRawQuery() ||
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
	if !m.HasAnyRedactedQuery() || !m.HasRedactedQuery("token") || m.HasRedactedQuery("page") || m.HasRedactedRawQuery() {
		t.Fatal("query helper mismatch")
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

	// Whole-body, propagated, and rawquery wildcards.
	rawQ := &Mock{}
	rawQ.AddRedacted(RedactedURLRawQuery, RedactedBodyPropagated)
	if !rawQ.HasAnyRedactedQuery() || !rawQ.HasRedactedRawQuery() || !rawQ.HasRedactedQuery("anything") {
		t.Fatal("url.rawquery must cover any query parameter")
	}
	if !rawQ.HasRedactedBody() || !rawQ.HasRedactedBodyPropagated() ||
		!rawQ.HasRedactedBodyPath("any.path") || !rawQ.HasRedactedFormKey("any") || !rawQ.HasRedactedMultipartPart("any") {
		t.Fatal("body.propagated must cover body paths, form keys, and multipart parts")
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
