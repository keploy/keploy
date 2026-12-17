package testdb

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

// viaFile writes tc the way the store does and reads it back, through the
// file's bytes, in both formats.
func viaFile(t *testing.T, tc models.TestCase) map[string]*models.TestCase {
	t.Helper()
	logger := zap.NewNop()
	out := map[string]*models.TestCase{}

	doc, err := EncodeTestcase(tc, logger)
	if err != nil {
		t.Fatal(err)
	}
	b, err := yamlLib.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var back yaml.NetworkTrafficDoc
	if err := yamlLib.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if out["yaml"], err = Decode(&back, logger); err != nil {
		t.Fatal(err)
	}

	jdoc, err := EncodeTestcaseJSON(tc, logger)
	if err != nil {
		t.Fatal(err)
	}
	if b, err = json.Marshal(jdoc); err != nil {
		t.Fatal(err)
	}
	var jback yaml.NetworkTrafficDocJSON
	if err := json.Unmarshal(b, &jback); err != nil {
		t.Fatal(err)
	}
	if out["json"], err = DecodeJSON(&jback, logger); err != nil {
		t.Fatal(err)
	}
	return out
}

// What PII masking did to a test case is shown next to it, so the notes must
// survive the file, and a rewrite of the file, in every format and kind.
func TestPIINotesSurviveTheFile(t *testing.T) {
	notes := map[string][]string{
		"keploy_pii_fields":   {"email: request.body.user.email", `phone: response.body."a,b: [c]"`, "name: response.body.नाम"},
		"keploy_pii_unmasked": {"jwt-claim"},
	}
	for kind, tc := range map[string]models.TestCase{"http": httpTestCase(), "grpc": grpcTestCase()} {
		tc.Description = "orders of one user"
		tc.Anchors = map[string][]string{"keploy_pii_masked": {"v1:abc"}, "some_marker": {"true"}}
		for k, v := range notes {
			tc.Anchors[k] = v
		}
		for format, got := range viaFile(t, tc) {
			if !reflect.DeepEqual(got.Anchors, notes) {
				t.Errorf("%s %s: anchors = %v, want only the notes %v", kind, format, got.Anchors, notes)
			}
			if got.Description != tc.Description {
				t.Errorf("%s %s: description = %q", kind, format, got.Description)
			}
			for again, got := range viaFile(t, *got) {
				if !reflect.DeepEqual(got.Anchors, notes) {
					t.Errorf("%s %s rewritten as %s: anchors = %v", kind, format, again, got.Anchors)
				}
			}
		}
	}
}

// A test case masking did not touch is written as before, and its other
// anchors still stay out of the file.
func TestFileWithoutPIINotesIsUnchanged(t *testing.T) {
	plain := httpTestCase()
	marked := httpTestCase()
	marked.Anchors = map[string][]string{"keploy_pii_masked": {"v1:abc"}, "keploy_pii_fields": {}, "some_marker": {"true"}}
	var files []string
	for _, tc := range []models.TestCase{plain, marked} {
		doc, err := EncodeTestcase(tc, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		b, err := yamlLib.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, string(b))
		jdoc, err := EncodeTestcaseJSON(tc, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		if b, err = json.Marshal(jdoc); err != nil {
			t.Fatal(err)
		}
		files = append(files, string(b))
	}
	for i, format := range []string{"yaml", "json"} {
		if files[i] != files[i+2] || strings.Contains(files[i+2], "keploy_pii") {
			t.Errorf("%s file changed:\n%s", format, files[i+2])
		}
	}
	for format, got := range viaFile(t, marked) {
		if got.Anchors != nil {
			t.Errorf("%s: anchors = %v, want none", format, got.Anchors)
		}
	}
}

// A case masking emptied says so in its file; nothing else of the stamp does.
func TestEmptiedCaseKeepsItsNote(t *testing.T) {
	want := map[string][]string{"keploy_pii_masked": {"blanked"}}
	for kind, tc := range map[string]models.TestCase{"http": httpTestCase(), "grpc": grpcTestCase()} {
		tc.Anchors = want
		for format, got := range viaFile(t, tc) {
			if !reflect.DeepEqual(got.Anchors, want) {
				t.Errorf("%s %s: anchors = %v, want %v", kind, format, got.Anchors, want)
			}
		}
	}
}

// A field's name is written as it reads.
func TestPIINoteIsNotHTMLEscaped(t *testing.T) {
	md := specMetadata(models.TestCase{Anchors: map[string][]string{"keploy_pii_fields": {"email: request.body.<a&b>"}}})
	if got, want := md["keploy_pii_fields"], `["email: request.body.<a&b>"]`; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// A note edited by hand into something else neither fails the case nor is lost
// when the case is written again.
func TestUnreadablePIINoteIsKeptAsText(t *testing.T) {
	var tc models.TestCase
	readSpecMetadata(&tc, map[string]string{"description": "d", "keploy_pii_fields": "email: x", "keploy_pii_unmasked": `["jwt-claim"]`})
	want := map[string][]string{"keploy_pii_fields": {"email: x"}, "keploy_pii_unmasked": {"jwt-claim"}}
	if !reflect.DeepEqual(tc.Anchors, want) || tc.Description != "d" {
		t.Errorf("got %v, %q", tc.Anchors, tc.Description)
	}
	if got := specMetadata(tc)["keploy_pii_fields"]; got != `["email: x"]` {
		t.Errorf("written again as %s", got)
	}
}
