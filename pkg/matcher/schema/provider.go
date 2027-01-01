// Package schema compares OpenAPI contracts.
package schema

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
)

// MatchProvider returns the number of matching checks and the first incompatible
// field. A complete match always takes precedence over a partial match.
func MatchProvider(mock, test *openapi3.Operation, status string) (int, string) {
	m := providerMatch{seen: make(map[[2]*openapi3.Schema]bool)}
	if diff := m.parameters(mock.Parameters, test.Parameters); diff != "" {
		return m.score, diff
	}
	if diff := m.requestBody(mock.RequestBody, test.RequestBody); diff != "" {
		return m.score, diff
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

func findParameter(params openapi3.Parameters, p *openapi3.Parameter) *openapi3.Parameter {
	if p.In != openapi3.ParameterInHeader {
		return params.GetByInAndName(p.In, p.Name)
	}
	for _, ref := range params {
		if ref.Value.In == p.In && strings.EqualFold(ref.Value.Name, p.Name) {
			return ref.Value
		}
	}
	return nil
}

func (m *providerMatch) parameters(mock, test openapi3.Parameters) string {
	for _, ref := range test {
		p := ref.Value
		consumer := findParameter(mock, p)
		if p.Required && (consumer == nil || !consumer.Required) {
			return fmt.Sprintf("provider requires %s parameter %q but consumer may omit it", p.In, p.Name)
		}
		if consumer == nil {
			continue
		}
		path := p.In + "." + p.Name
		if diff := m.compare(consumer.Schema, p.Schema, path, true); diff != "" {
			return diff
		}
		if diff := m.content(consumer.Content, p.Content, path, true); diff != "" {
			return diff
		}
	}
	for _, ref := range mock {
		p := ref.Value
		if p.In != openapi3.ParameterInHeader && findParameter(test, p) == nil {
			return fmt.Sprintf("provider has no %s parameter %q", p.In, p.Name)
		}
	}
	return ""
}

func (m *providerMatch) requestBody(mock, test *openapi3.RequestBodyRef) string {
	if test != nil && test.Value.Required && (mock == nil || !mock.Value.Required) {
		return "request body is required by provider but consumer may omit it"
	}
	if mock == nil {
		return ""
	}
	if test == nil {
		return "provider does not accept a request body"
	}
	return m.content(mock.Value.Content, test.Value.Content, "request", true)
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
	m.seen[pair] = true
	defer delete(m.seen, pair)

	a, b := strings.Join(want.Type.Slice(), "|"), strings.Join(got.Type.Slice(), "|")
	if a != "" && !sameSchemaType(a, b) {
		return fmt.Sprintf("%s type differs (consumer %s, provider %s)", path, a, b)
	}
	sender, receiver := want, got
	if !request {
		sender, receiver = got, want
	}
	if sender.Nullable && !receiver.Nullable {
		return path + " has incompatible nullability"
	}
	if !enumSubset(sender.Enum, receiver.Enum) {
		return path + " allows values outside the receiver's enum"
	}
	for _, key := range receiver.Required {
		if !slices.Contains(sender.Required, key) {
			return path + "." + key + " is required but may be omitted"
		}
	}
	m.score++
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

func enumSubset(sent, accepted []any) bool {
	if len(accepted) == 0 {
		return true
	}
	if len(sent) == 0 {
		return false
	}
	for _, value := range sent {
		if !slices.ContainsFunc(accepted, func(candidate any) bool {
			return reflect.DeepEqual(value, candidate)
		}) {
			return false
		}
	}
	return true
}
