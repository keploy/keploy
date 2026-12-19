package http

import (
	"os"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	yamlv3 "gopkg.in/yaml.v3"
)

// TestMatch_DecodedFromYAML_SectionedNoise runs a recorded test-case file
// through the production YAML decoder and then through Match, so the whole
// path — decode, SplitNoise, compare — is covered rather than a hand-built
// TestCase. The fixture is a verbatim trim of a real recorded HTTP test case,
// including its indexed noise path.
func TestMatch_DecodedFromYAML_SectionedNoise(t *testing.T) {
	const fixture = `version: api.keploy.io/v1beta1
kind: Http
name: get-order-details
spec:
  metadata: {}
  req:
    method: GET
    proto_major: 1
    proto_minor: 1
    url: http://localhost:8080/api/v1/orders/5978a5ae/details
    header:
      Accept: '*/*'
    body: ""
    timestamp: 2026-08-05T08:22:51.125846719Z
  resp:
    status_code: 200
    header:
      Content-Type: application/json; charset=utf-8
    body: '{"created_at":"2026-08-05T08:22:51Z","items":[{"product":{"name":"Laptop","price":1200,"stock":99}}]}'
    status_message: OK
    proto_major: 0
    proto_minor: 0
    timestamp: 2026-08-05T08:22:51.131208762Z
  objects: []
  assertions:
    noise:
      body:
        - items.0.product.stock
      body.created_at: []
      header:
        - Content-Length
      header.Date: []
  created: 1785918171
  app_port: 8080
`
	path := t.TempDir() + "/tc.yaml"
	if err := os.WriteFile(path, []byte(fixture), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	var doc yaml.NetworkTrafficDoc
	if err := yamlv3.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	tc, err := testdb.Decode(&doc, zap.NewNop())
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	// Sanity-check that the decoder really produced the sectioned shape; if it
	// stops doing so, this test would silently stop covering the bug.
	if got := tc.Noise["body"]; len(got) != 1 || got[0] != "items.0.product.stock" {
		t.Fatalf("decoded noise[body] = %v, want the sectioned path list", got)
	}

	// An indexed path is what recordings made before the producer fix carry, and
	// it matches nothing: the JSON walker keys array elements without a position,
	// so the effective path is "items.product.stock".
	//
	// The matcher deliberately still does not rewrite it. Dropping numeric
	// segments from the STRING is unsafe — a string cannot tell an array position
	// from a genuinely numeric object key, so "data.2026.count" would be
	// corrupted into "data.count", which names a different field. See
	// TestJSONDiffWithNoiseControl_IndexedPathIsNotSupported.
	//
	// The fix therefore lives on the producing side: matcher.BodyNoiseFromJSONDiff
	// derives paths by walking the two documents in step with this walker, so it
	// distinguishes the two cases because it is looking at the document rather
	// than at a string. Such a field keeps failing loudly here instead of passing
	// silently, and matcher.WarnUnmatchableBodyNoise names the dead entry in the
	// log — which is the upgrade path for suites recorded before that fix.
	t.Run("indexed noise path does not silence its own field", func(t *testing.T) {
		actual := tc.HTTPResp
		actual.Body = strings.Replace(tc.HTTPResp.Body, `"stock":99`, `"stock":100`, 1)
		pass, _ := Match(tc, &actual, map[string]map[string][]string{}, false, false, zap.NewNop(), false)
		if pass {
			t.Errorf("if this now passes, indexed noise paths became supported; " +
				"update SplitNoise's docs and this test")
		}
	})

	t.Run("index-free path is honoured end to end", func(t *testing.T) {
		tc2, err := testdb.Decode(&doc, zap.NewNop())
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		tc2.Noise["body"] = []string{"items.product.stock"}
		actual := tc2.HTTPResp
		actual.Body = strings.Replace(tc2.HTTPResp.Body, `"stock":99`, `"stock":100`, 1)
		pass, _ := Match(tc2, &actual, map[string]map[string][]string{}, false, false, zap.NewNop(), false)
		if !pass {
			t.Errorf("expected pass: only the listed noisy path differs")
		}
	})

	t.Run("real regression is caught", func(t *testing.T) {
		tc2, err := testdb.Decode(&doc, zap.NewNop())
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		actual := tc2.HTTPResp
		actual.Body = strings.NewReplacer(
			`"stock":99`, `"stock":100`,
			`"name":"Laptop"`, `"name":"Tablet"`,
			`"price":1200`, `"price":1999`,
		).Replace(tc2.HTTPResp.Body)
		pass, _ := Match(tc2, &actual, map[string]map[string][]string{}, false, false, zap.NewNop(), false)
		if pass {
			t.Errorf("expected failure: name and price differ and are not noise")
		}
	})
}

// TestJsonContainsDecodedFromYAML_4607 decodes a test case through the
// production YAML decoder, so json_contains reaches AssertionMatch as a
// map[models.AssertionType]interface{} with YAML ints, strings and nested
// objects, and judges the JSON response body as recorded:
// {"id":1,"name":"om","meta":{"k":1,"other":"x"}}.
//
// The two ways a json_contains can fail are kept apart by their log: a value
// that is JSON but does not match says "json_contains assertion failed",
// while a string that is not JSON at all says it "cannot be read".
func TestJsonContainsDecodedFromYAML_4607(t *testing.T) {
	answer := &models.HTTPResp{StatusCode: 200, Body: `{"id":1,"name":"om","meta":{"k":1,"other":"x"}}`}
	for _, c := range []struct {
		name       string
		assertions string
		want       bool
		said       string
	}{
		{"all fields", "    json_contains:\n      name: om\n      id: 1\n", true, ""},
		{"string field", "    json_contains:\n      name: om\n", true, ""},
		{"int field", "    json_contains:\n      id: 1\n", true, ""},
		{"nested field", "    json_contains:\n      meta:\n        k: 1\n", true, ""},
		{"JSON string", "    json_contains: '{\"id\":1}'\n", true, ""},
		{"wrong value", "    json_contains:\n      id: 2\n", false, "json_contains assertion failed"},
		{"invalid JSON string", "    json_contains: 'not json'\n", false, "cannot be read"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fixture := `version: api.keploy.io/v1beta1
kind: Http
name: json-contains-4607
spec:
  metadata: {}
  req:
    method: GET
    proto_major: 1
    proto_minor: 1
    url: http://localhost:8080/json
    header: {}
    body: ""
  resp:
    status_code: 200
    header: {}
    body: '{"id":1,"name":"om"}'
  assertions:
` + c.assertions
			var doc yaml.NetworkTrafficDoc
			if err := yamlv3.Unmarshal([]byte(fixture), &doc); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			tc, err := testdb.Decode(&doc, zap.NewNop())
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if _, ok := tc.Assertions[models.JsonContains]; !ok {
				t.Fatalf("decoded assertions = %#v, want json_contains", tc.Assertions)
			}
			core, logs := observer.New(zap.ErrorLevel)
			pass, _ := AssertionMatch(tc, answer, zap.New(core))
			if pass != c.want {
				t.Fatalf("AssertionMatch = %v, want %v", pass, c.want)
			}
			if c.said == "" {
				if logs.Len() != 0 {
					t.Fatalf("logged %v, want nothing", logs.All())
				}
				return
			}
			if logs.Len() != 1 {
				t.Fatalf("logged %v, want exactly one message saying %q", logs.All(), c.said)
			}
			if msg := logs.All()[0].Message; !strings.Contains(msg, c.said) {
				t.Fatalf("logged %q, want it to say %q", msg, c.said)
			}
		})
	}
}
