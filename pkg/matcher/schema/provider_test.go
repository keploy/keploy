// Package schema compares OpenAPI contracts.
package schema

import (
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/stretchr/testify/require"
)

func TestProviderRequestCompatibility(t *testing.T) {
	param := func(p *openapi3.Parameter) *openapi3.Operation {
		return &openapi3.Operation{Parameters: openapi3.Parameters{{Value: p.WithSchema(openapi3.NewStringSchema())}}}
	}
	body := func(required bool, schema *openapi3.Schema) *openapi3.Operation {
		return &openapi3.Operation{RequestBody: &openapi3.RequestBodyRef{
			Value: openapi3.NewRequestBody().WithRequired(required).WithJSONSchema(schema),
		}}
	}
	empty := &openapi3.Operation{}
	header := param(openapi3.NewHeaderParameter("X-Region").WithRequired(true))
	optional := param(openapi3.NewQueryParameter("lang"))
	required := param(openapi3.NewQueryParameter("lang").WithRequired(true))
	optionalBody := body(false, openapi3.NewStringSchema())
	requiredBody := body(true, openapi3.NewStringSchema())
	withID := openapi3.NewObjectSchema().WithProperty("id", openapi3.NewIntegerSchema())
	requiredID := openapi3.NewObjectSchema().WithProperty("id", openapi3.NewIntegerSchema()).WithRequired([]string{"id"})

	for _, tt := range []struct {
		name       string
		mock, test *openapi3.Operation
		reason     string
	}{
		{"new required header", empty, header, "X-Region"},
		{"case insensitive header", param(openapi3.NewHeaderParameter("x-region").WithRequired(true)), header, ""},
		{"extra client header", header, empty, ""},
		{"query becomes required", optional, required, "lang"},
		{"query becomes optional", required, optional, ""},
		{"optional body added", empty, optionalBody, ""},
		{"required body added", empty, requiredBody, "required"},
		{"body becomes required", optionalBody, requiredBody, "required"},
		{"body becomes optional", requiredBody, optionalBody, ""},
		{"body removed", requiredBody, empty, "request body"},
		{"field becomes required", body(true, withID), body(true, requiredID), "request.id"},
		{"field becomes optional", body(true, requiredID), body(true, withID), ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checkProviderMatch(t, tt.mock, tt.test, nil, nil, tt.reason)
		})
	}
}

func TestProviderSchemaCompatibility(t *testing.T) {
	id := func(required bool) *openapi3.Schema {
		item := openapi3.NewObjectSchema().WithProperty("id", openapi3.NewIntegerSchema())
		if required {
			item.WithRequired([]string{"id"})
		}
		return openapi3.NewArraySchema().WithItems(item)
	}
	enum := func(values ...any) *openapi3.Schema {
		return openapi3.NewStringSchema().WithEnum(values...)
	}
	for _, tt := range []struct {
		name                      string
		mock, test                *openapi3.Schema
		requestDiff, responseDiff string
	}{
		{"required guarantee removed", id(true), id(false), "", "response[].id"},
		{"required guarantee added", id(false), id(true), "request[].id", ""},
		{"enum narrowed", enum("open", "closed"), enum("open"), "request", ""},
		{"enum widened", enum("open"), enum("open", "closed"), "", "response"},
		{"enum reordered", enum("open", "closed"), enum("closed", "open"), "", ""},
		{"enum added", enum(), enum("open"), "request", ""},
		{"enum removed", enum("open"), enum(), "", "response"},
		{"non-string enum", openapi3.NewIntegerSchema().WithEnum(1, 2), openapi3.NewIntegerSchema().WithEnum(2, 3), "request", "response"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request := func(s *openapi3.Schema) *openapi3.Operation {
				return &openapi3.Operation{RequestBody: &openapi3.RequestBodyRef{
					Value: openapi3.NewRequestBody().WithJSONSchema(s),
				}}
			}
			checkProviderMatch(t, request(tt.mock), request(tt.test), nil, nil, tt.requestDiff)
			checkProviderMatch(t, &openapi3.Operation{}, &openapi3.Operation{}, tt.mock, tt.test, tt.responseDiff)
		})
	}
}

func checkProviderMatch(t *testing.T, mock, test *openapi3.Operation, expected, actual *openapi3.Schema, reason string) {
	t.Helper()
	responses := func(s *openapi3.Schema) *openapi3.Responses {
		response := openapi3.NewResponse().WithDescription("OK")
		if s != nil {
			response.WithJSONSchema(s)
		}
		return openapi3.NewResponses(openapi3.WithName("200", response))
	}
	m, p := *mock, *test
	m.Responses, p.Responses = responses(expected), responses(actual)
	_, diff := MatchProvider(&m, &p, "200")
	if reason == "" {
		require.Empty(t, diff)
	} else {
		require.Contains(t, diff, reason)
	}
}
