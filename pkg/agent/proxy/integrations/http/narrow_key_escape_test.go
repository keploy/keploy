package http

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestHTTPMockHasNarrowKey_JSONEscapedResidentMock(t *testing.T) {
	exactKey := httpWindowExactKey("POST", "/v1/items")

	t.Run("escaped_slash_matches_narrow_key", func(t *testing.T) {
		liveKeys := httpWindowJSONFieldKeys(exactKey, []byte(`{"url":"https://api.example.com/v1"}`))
		if len(liveKeys) == 0 {
			t.Fatalf("expected narrow key from unescaped live JSON")
		}
		narrowKey := liveKeys[0]
		narrowVal := "https://api.example.com/v1"
		m := &models.Mock{
			Kind: models.HTTP,
			Name: "m-slash",
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://svc.internal/v1/items",
					Body:   `{"url":"https:\/\/api.example.com\/v1","op":"sync"}`,
				},
			},
		}
		if !httpMockHasNarrowKey(m, exactKey, narrowKey, narrowVal) {
			t.Fatalf("httpMockHasNarrowKey returned false for JSON-escaped slash body")
		}
		if !httpMockHasAnyNarrowKey(m, exactKey, []string{narrowKey}, []string{narrowVal}) {
			t.Fatalf("httpMockHasAnyNarrowKey returned false for JSON-escaped slash body")
		}
	})

	t.Run("unicode_escape_matches_narrow_key", func(t *testing.T) {
		liveKeys := httpWindowJSONFieldKeys(exactKey, []byte(`{"customer":"Alice-42"}`))
		if len(liveKeys) == 0 {
			t.Fatalf("expected narrow key from unescaped live JSON")
		}
		narrowKey := liveKeys[0]
		narrowVal := "Alice-42"
		m := &models.Mock{
			Kind: models.HTTP,
			Name: "m-unicode",
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://svc.internal/v1/items",
					Body:   `{"customer":"\u0041lice-42","op":"sync"}`,
				},
			},
		}
		if !httpMockHasNarrowKey(m, exactKey, narrowKey, narrowVal) {
			t.Fatalf("httpMockHasNarrowKey returned false for JSON \\uXXXX-escaped body")
		}
		if !httpMockHasAnyNarrowKey(m, exactKey, []string{narrowKey}, []string{narrowVal}) {
			t.Fatalf("httpMockHasAnyNarrowKey returned false for JSON \\uXXXX-escaped body")
		}
	})

	t.Run("mismatched_escaped_value_still_rejected", func(t *testing.T) {
		liveKeys := httpWindowJSONFieldKeys(exactKey, []byte(`{"customer":"Alice-42"}`))
		if len(liveKeys) == 0 {
			t.Fatalf("expected narrow key from unescaped live JSON")
		}
		narrowKey := liveKeys[0]
		narrowVal := "Alice-42"
		m := &models.Mock{
			Kind: models.HTTP,
			Name: "m-other",
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://svc.internal/v1/items",
					Body:   `{"customer":"\u0042ob-99","op":"sync"}`,
				},
			},
		}
		if httpMockHasNarrowKey(m, exactKey, narrowKey, narrowVal) {
			t.Fatalf("httpMockHasNarrowKey returned true for mismatched escaped value")
		}
		if httpMockHasAnyNarrowKey(m, exactKey, []string{narrowKey}, []string{narrowVal}) {
			t.Fatalf("httpMockHasAnyNarrowKey returned true for mismatched escaped value")
		}
	})
}
