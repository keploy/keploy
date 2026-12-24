package models

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestPIIMaskingMarkers(t *testing.T) {
	cases := []struct {
		name     string
		mock     *Mock
		wantMade bool
		wantVals bool
	}{
		{
			name:     "nil mock",
			mock:     nil,
			wantMade: false,
			wantVals: false,
		},
		{
			name:     "no metadata",
			mock:     &Mock{Name: "m-empty"},
			wantMade: false,
			wantVals: false,
		},
		{
			name: "secret redaction metadata only (not PII)",
			mock: &Mock{
				Name: "m-secret",
				Spec: MockSpec{
					Metadata: map[string]string{
						"type":            "HTTP_CLIENT",
						"keployRedacted":  "true",
						"secretRedaction": "authorization",
					},
				},
			},
			wantMade: false,
			wantVals: false,
		},
		{
			name: "PII masking enabled but zero values changed",
			mock: &Mock{
				Name: "m-pii-unchanged",
				Spec: MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey: "v1:deadbeef",
					},
				},
			},
			wantMade: true,
			wantVals: false,
		},
		{
			name: "PII masking enabled with empty or whitespace fields",
			mock: &Mock{
				Name: "m-pii-blank-fields",
				Spec: MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:deadbeef",
						PIIFieldsMetadataKey: " ,  , ",
					},
				},
			},
			wantMade: true,
			wantVals: false,
		},
		{
			name: "PII masking bare v1 prefix without digest is not made with PII masking",
			mock: &Mock{
				Name: "m-pii-bare-v1",
				Spec: MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey: "v1:",
					},
				},
			},
			wantMade: false,
			wantVals: false,
		},
		{
			name: "PII masking whitespace-only digest after v1 prefix",
			mock: &Mock{
				Name: "m-pii-blank-digest",
				Spec: MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey: "v1:   ",
					},
				},
			},
			wantMade: false,
			wantVals: false,
		},
		{
			name: "PII masking whitespace-padded valid metadata values",
			mock: &Mock{
				Name: "m-pii-padded",
				Spec: MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "  v1:deadbeef  ",
						PIIFieldsMetadataKey: " body.email , ",
					},
				},
			},
			wantMade: true,
			wantVals: true,
		},
		{
			name: "PII masking enabled with masked values",
			mock: &Mock{
				Name: "m-pii-masked",
				Spec: MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:deadbeef",
						PIIFieldsMetadataKey: "body.email,body.phone",
					},
				},
			},
			wantMade: true,
			wantVals: true,
		},
		{
			name: "PII fields alone without HMAC tag",
			mock: &Mock{
				Name: "m-pii-fields-only",
				Spec: MockSpec{
					Metadata: map[string]string{
						PIIFieldsMetadataKey: "resp.user.email",
					},
				},
			},
			wantMade: true,
			wantVals: true,
		},
		{
			name: "malformed keployPII tag without v1 prefix",
			mock: &Mock{
				Name: "m-pii-bad-tag",
				Spec: MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey: "disabled",
					},
				},
			},
			wantMade: false,
			wantVals: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := MockMadeWithPIIMasking(tc.mock); got != tc.wantMade {
				t.Fatalf("MockMadeWithPIIMasking() = %v, want %v", got, tc.wantMade)
			}
			if got := MockHasPIIMaskedValues(tc.mock); got != tc.wantVals {
				t.Fatalf("MockHasPIIMaskedValues() = %v, want %v", got, tc.wantVals)
			}
		})
	}
}

// TestPIIMaskingMarkersFromYAML parses realistic YAML mock documents produced
// by the recorder (via yaml.Unmarshal into models.Mock) so the marker helpers
// are verified against real on-disk metadata types and values.
func TestPIIMaskingMarkersFromYAML(t *testing.T) {
	cases := []struct {
		name     string
		doc      string
		wantMade bool
		wantVals bool
	}{
		{
			name: "recorded HTTP mock with PII-masked fields",
			doc: `version: api.keploy.io/v1beta1
kind: Http
name: mock-yaml-pii-masked
spec:
  metadata:
    type: HTTP_CLIENT
    keployPII: "v1:9f86d081884c7d65"
    keployPIIFields: "resp.body.email,resp.body.phone"
  req:
    method: GET
    url: http://users.internal/v1/profile
  resp:
    status_code: 200
    body: '{"email":"masked_a1b2@example.invalid"}'
`,
			wantMade: true,
			wantVals: true,
		},
		{
			name: "recorded HTTP mock from PII set with zero values masked",
			doc: `version: api.keploy.io/v1beta1
kind: Http
name: mock-yaml-pii-unchanged
spec:
  metadata:
    type: HTTP_CLIENT
    keployPII: "v1:9f86d081884c7d65"
  req:
    method: GET
    url: http://catalog.internal/v1/items
  resp:
    status_code: 200
    body: '{"count":4}'
`,
			wantMade: true,
			wantVals: false,
		},
		{
			name: "recorded HTTP mock with secret redaction only",
			doc: `version: api.keploy.io/v1beta1
kind: Http
name: mock-yaml-secret-only
spec:
  metadata:
    type: HTTP_CLIENT
    keployRedacted: "true"
    secretRedaction: "authorization"
  req:
    method: GET
    url: http://auth.internal/v1/token
  resp:
    status_code: 200
    body: '{"ok":true}'
`,
			wantMade: false,
			wantVals: false,
		},
		{
			name: "recorded mock with empty keployPIIFields and bare v1 tag",
			doc: `version: api.keploy.io/v1beta1
kind: Http
name: mock-yaml-empty-pii
spec:
  metadata:
    keployPII: "v1:"
    keployPIIFields: " , "
`,
			wantMade: false,
			wantVals: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mk Mock
			if err := yaml.Unmarshal([]byte(tc.doc), &mk); err != nil {
				t.Fatalf("yaml.Unmarshal failed: %v", err)
			}
			if got := MockMadeWithPIIMasking(&mk); got != tc.wantMade {
				t.Fatalf("MockMadeWithPIIMasking(YAML %s) = %v, want %v", mk.Name, got, tc.wantMade)
			}
			if got := MockHasPIIMaskedValues(&mk); got != tc.wantVals {
				t.Fatalf("MockHasPIIMaskedValues(YAML %s) = %v, want %v", mk.Name, got, tc.wantVals)
			}
		})
	}
}
