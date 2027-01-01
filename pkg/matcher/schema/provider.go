// Package schema compares OpenAPI contracts.
package schema

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
)

// MatchProvider returns the number of matching checks and the first incompatible
// field. A complete match always takes precedence over a partial match.
func MatchProvider(mock, test *openapi3.Operation, status string) (int, string) {
	m := providerMatch{}
	for _, ref := range mock.Parameters {
		p := ref.Value
		if p.In == "header" {
			continue
		}
		actual := test.Parameters.GetByInAndName(p.In, p.Name)
		if actual == nil {
			return m.score, fmt.Sprintf("provider has no %s parameter %q", p.In, p.Name)
		}
		if diff := m.compare(p.Schema, actual.Schema, p.In+"."+p.Name, true); diff != "" {
			return m.score, diff
		}
	}
	for _, ref := range test.Parameters {
		p := ref.Value
		if p.In != "header" && p.Required && mock.Parameters.GetByInAndName(p.In, p.Name) == nil {
			return m.score, fmt.Sprintf("consumer omits required %s parameter %q", p.In, p.Name)
		}
	}
	if (mock.RequestBody == nil) != (test.RequestBody == nil) {
		return m.score, "request body presence differs"
	}
	if mock.RequestBody != nil {
		if diff := m.content(mock.RequestBody.Value.Content, test.RequestBody.Value.Content, "request", true); diff != "" {
			return m.score, diff
		}
	}
	m.score++
	response := test.Responses.Value(status)
	if response == nil {
		return m.score, "provider has no response for status " + status
	}
	m.score++
	diff := m.content(mock.Responses.Value(status).Value.Content, response.Value.Content, "response", false)
	return m.score, diff
}

type providerMatch struct {
	score int
	seen  map[[2]*openapi3.Schema]bool
}

func (m *providerMatch) content(expected, actual openapi3.Content, path string, request bool) string {
	for _, key := range slices.Sorted(maps.Keys(expected)) {
		if actual[key] == nil {
			return path + " is missing media type " + key
		}
		if diff := m.compare(expected[key].Schema, actual[key].Schema, path, request); diff != "" {
			return diff
		}
	}
	return ""
}

func (m *providerMatch) compare(expected, actual *openapi3.SchemaRef, path string, request bool) string {
	if expected == nil {
		return ""
	}
	if actual == nil {
		return path + " is missing from provider"
	}
	want, got := expected.Value, actual.Value
	pair := [2]*openapi3.Schema{want, got}
	if m.seen[pair] {
		return ""
	}
	if m.seen == nil {
		m.seen = make(map[[2]*openapi3.Schema]bool)
	}
	m.seen[pair] = true
	defer delete(m.seen, pair)

	a, b := strings.Join(want.Type.Slice(), "|"), strings.Join(got.Type.Slice(), "|")
	if a != "" && !sameSchemaType(a, b) {
		return fmt.Sprintf("%s type differs (consumer %s, provider %s)", path, a, b)
	}
	if request && want.Nullable && !got.Nullable || !request && !want.Nullable && got.Nullable {
		return path + " has incompatible nullability"
	}
	m.score++
	if request {
		for _, key := range got.Required {
			if want.Properties[key] == nil {
				return path + "." + key + " is required by provider"
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(want.Properties)) {
		if diff := m.compare(want.Properties[key], got.Properties[key], path+"."+key, request); diff != "" {
			return diff
		}
	}
	if want.Items != nil {
		return m.compare(want.Items, got.Items, path+"[]", request)
	}
	return ""
}
