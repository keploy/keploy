package contract

import (
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

// TestSchemaForBody_JSONNull distinguishes decoded JSON null from an object.
func TestSchemaForBody_JSONNull(t *testing.T) {
	schema := SchemaForBody(nil, nil)
	require.Equal(t, "string", schema.Type)
	require.True(t, schema.Nullable)
	require.Nil(t, schema.Properties)

	inferred := schemaForValue(nil)
	finalizeSchema(inferred)
	require.Equal(t, schemaFromMap(inferred), schema)
}

// TestHTTPDocToOpenAPI_JSONNull checks root nulls and non-null controls in both
// directions. Document validation alone skips nil examples, so each recorded
// value must also pass explicit schema validation.
func TestHTTPDocToOpenAPI_JSONNull(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		wantType string
		nullable bool
	}{
		{name: "null", body: `null`, wantType: "string", nullable: true},
		{name: "padded null", body: "  null \n", wantType: "string", nullable: true},
		{name: "empty body", body: "", wantType: "object"},
		{name: "whitespace body", body: "   ", wantType: "object"},
		{name: "JSON whitespace body", body: " \n\t\r ", wantType: "object"},
		{name: "empty object", body: `{}`, wantType: "object"},
		{name: "non-empty object", body: `{"ok":true}`, wantType: "object"},
		{name: "scalar", body: `"ok"`, wantType: "string"},
		{name: "null string", body: `"null"`, wantType: "string"},
		{name: "array", body: `[1,2]`, wantType: "array"},
	}
	for _, method := range []string{"GET", "POST"} {
		t.Run(method, func(t *testing.T) {
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					reqBody, respBody := "", tt.body
					if method == "POST" {
						reqBody, respBody = tt.body, `{"ok":true}`
					}
					doc := jsonNullContract(t, method, reqBody, respBody)
					op := doc.Paths.Value("/users").GetOperation(method)
					if op == nil {
						t.Fatalf("generated document has no %s operation", method)
					}
					media := op.Responses.Status(200).Value.Content["application/json"]
					if method == "POST" {
						if op.RequestBody == nil {
							t.Fatal("generated POST operation has no request body")
						}
						media = op.RequestBody.Value.Content["application/json"]
					}
					if media == nil || media.Schema == nil || media.Schema.Value == nil {
						t.Fatal("generated body has no application/json schema")
					}
					schema := media.Schema.Value
					if !schema.Type.Is(tt.wantType) || schema.Nullable != tt.nullable {
						t.Fatalf("schema type=%v nullable=%t, want type=%s nullable=%t", schema.Type, schema.Nullable, tt.wantType, tt.nullable)
					}
					if tt.nullable {
						if media.Example != nil {
							t.Fatalf("JSON null example = %#v, want nil", media.Example)
						}
						if err := schema.VisitJSON(nil); err != nil {
							t.Fatalf("recorded JSON null violates generated schema: %v", err)
						}
					} else {
						if err := schema.VisitJSON(media.Example); err != nil {
							t.Fatalf("recorded example violates generated schema: %v", err)
						}
						if err := schema.VisitJSON(nil); err == nil {
							t.Fatal("non-nullable control schema accepts JSON null")
						}
					}
				})
			}
		})
	}
}

func jsonNullContract(t *testing.T, method, reqBody, respBody string) *openapi3.T {
	t.Helper()
	generated, err := (&contract{}).HTTPDocToOpenAPI(zap.NewNop(), httpDocWith(method, reqBody, respBody))
	if err != nil {
		t.Fatalf("HTTPDocToOpenAPI failed: %v", err)
	}
	encoded, err := yamlLib.Marshal(generated)
	if err != nil {
		t.Fatalf("marshal generated OpenAPI: %v", err)
	}
	doc, err := openapi3.NewLoader().LoadFromData(encoded)
	if err != nil {
		t.Fatalf("load generated OpenAPI: %v", err)
	}
	if err := doc.Validate(t.Context()); err != nil {
		t.Fatalf("generated OpenAPI is invalid: %v", err)
	}
	return doc
}

// TestHTTPDocToOpenAPI_NullValuesProduceValidSchemas covers bodies containing
// JSON nulls. getType mapped a null to "string" while the generated example
// kept the null, so kin-openapi rejected the document with `Value is not
// nullable` and contract generation aborted. A list endpoint returning
// [{"id":1,"deleted_at":null}] is the canonical case, and it failed even after
// top-level arrays were supported.
func TestHTTPDocToOpenAPI_NullValuesProduceValidSchemas(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "null field in array of objects", body: `[{"id":1,"deleted_at":null}]`},
		{name: "array of nulls", body: `[null]`},
		{name: "null before a real element", body: `[null,{"id":1}]`},
		{name: "null field in object", body: `{"a":null}`},
		{name: "null in nested object", body: `{"a":{"b":null}}`},
		{name: "null inside a nested array", body: `{"tags":[null,"x"]}`},
		{name: "null field in nested array of objects", body: `{"rows":[{"v":null}]}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := &contract{}
			oapi, err := svc.HTTPDocToOpenAPI(zap.NewNop(), httpDocWith("GET", "", tt.body))
			if err != nil {
				t.Fatalf("HTTPDocToOpenAPI failed on %s: %v", tt.body, err)
			}
			if err := validateSchema(oapi); err != nil {
				t.Fatalf("generated OpenAPI for %s is invalid: %v", tt.body, err)
			}
		})
	}
}

// TestHTTPDocToOpenAPI_NullItemsInferFromRealElement pins that a null does not
// poison item-type inference: the type comes from the first non-null element
// and the null only makes the items nullable.
func TestHTTPDocToOpenAPI_NullItemsInferFromRealElement(t *testing.T) {
	svc := &contract{}
	oapi, err := svc.HTTPDocToOpenAPI(zap.NewNop(), httpDocWith("GET", "", `[null,{"id":1}]`))
	if err != nil {
		t.Fatalf("HTTPDocToOpenAPI failed: %v", err)
	}

	got := oapi.Paths["/users"].Get.Responses["200"].Content["application/json"].Schema
	if got.Type != "array" {
		t.Fatalf("schema type = %q, want \"array\"", got.Type)
	}
	if got.Items == nil {
		t.Fatal("array schema has nil Items")
	}
	if got.Items.Type != "object" {
		t.Errorf("items type = %q, want \"object\" inferred from the non-null element", got.Items.Type)
	}
	if !got.Items.Nullable {
		t.Error("items should be marked nullable because the array contains a null")
	}
	if _, ok := got.Items.Properties["id"]; !ok {
		t.Errorf("items schema missing property \"id\": %+v", got.Items.Properties)
	}
}

// TestHTTPDocToOpenAPI_NoNullsStayNonNullable guards against marking everything
// nullable: a body without nulls must not gain the flag.
func TestHTTPDocToOpenAPI_NoNullsStayNonNullable(t *testing.T) {
	svc := &contract{}
	oapi, err := svc.HTTPDocToOpenAPI(zap.NewNop(), httpDocWith("GET", "", `[{"id":1}]`))
	if err != nil {
		t.Fatalf("HTTPDocToOpenAPI failed: %v", err)
	}
	got := oapi.Paths["/users"].Get.Responses["200"].Content["application/json"].Schema
	if got.Items == nil {
		t.Fatal("array schema has nil Items")
	}
	if got.Items.Nullable {
		t.Error("items marked nullable for an array with no nulls")
	}
	if _, ok := got.Items.Properties["id"]["nullable"]; ok {
		t.Error("non-null property gained a nullable flag")
	}
}
