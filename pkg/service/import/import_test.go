package postmanimport

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestItemsContainerUnmarshal_DoesNotTreatFoldersAsRequests(t *testing.T) {
	data := []byte(`[
		{
			"name": "Users",
			"item": [
				{
					"name": "List users",
					"request": {
						"method": "GET",
						"header": [],
						"url": "https://api.example.test/users"
					},
					"response": []
				}
			]
		}
	]`)

	var got ItemsContainer
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("UnmarshalJSON returned error: %v", err)
	}

	if len(got.PostmanItems) != 1 {
		t.Fatalf("PostmanItems length = %d, want 1", len(got.PostmanItems))
	}
	if got.PostmanItems[0].Name != "Users" {
		t.Fatalf("folder name = %q, want Users", got.PostmanItems[0].Name)
	}
	if len(got.TestDataItems) != 0 {
		t.Fatalf("TestDataItems length = %d, want 0; folder was classified as a request", len(got.TestDataItems))
	}
}

func TestItemsContainerUnmarshal_KeepsRootRequests(t *testing.T) {
	data := []byte(`[
		{
			"name": "Health check",
			"request": {
				"method": "GET",
				"header": [],
				"url": "https://api.example.test/health"
			},
			"response": []
		}
	]`)

	var got ItemsContainer
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("UnmarshalJSON returned error: %v", err)
	}

	if len(got.PostmanItems) != 0 {
		t.Fatalf("PostmanItems length = %d, want 0", len(got.PostmanItems))
	}
	if len(got.TestDataItems) != 1 {
		t.Fatalf("TestDataItems length = %d, want 1", len(got.TestDataItems))
	}
	if got.TestDataItems[0].Name != "Health check" {
		t.Fatalf("request name = %q, want Health check", got.TestDataItems[0].Name)
	}
}

func TestPostmanItem_CollectRequests_NestedFolders(t *testing.T) {
	data := []byte(`[
		{
			"name": "Users",
			"item": [
				{
					"name": "Admin Subfolder",
					"item": [
						{
							"name": "Get Admin",
							"request": {
								"method": "GET",
								"header": [],
								"url": "https://api.example.test/admin"
							},
							"response": []
						},
						{
							"name": "Super Admin Subfolder",
							"item": [
								{
									"name": "Delete Super Admin",
									"request": {
										"method": "DELETE",
										"header": [],
										"url": "https://api.example.test/superadmin"
									},
									"response": []
								}
							]
						}
					]
				},
				{
					"name": "List Users",
					"request": {
						"method": "GET",
						"header": [],
						"url": "https://api.example.test/users"
					},
					"response": []
				},
				{
					"name": "Empty Subfolder",
					"item": []
				}
			]
		}
	]`)

	var got ItemsContainer
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("UnmarshalJSON returned error: %v", err)
	}

	if len(got.PostmanItems) != 1 {
		t.Fatalf("PostmanItems length = %d, want 1", len(got.PostmanItems))
	}

	reqs := got.PostmanItems[0].CollectRequests()
	if len(reqs) != 3 {
		t.Fatalf("CollectRequests length = %d, want 3", len(reqs))
	}

	expectedNames := []string{"Get Admin", "Delete Super Admin", "List Users"}
	for i, name := range expectedNames {
		if reqs[i].Name != name {
			t.Errorf("reqs[%d].Name = %q, want %q", i, reqs[i].Name, name)
		}
	}
}

func TestPostmanItem_CollectRequests_NilAndHybridNode(t *testing.T) {
	var nilItem *PostmanItem
	assert.Empty(t, nilItem.CollectRequests())

	var nilNode *PostmanItemNode
	assert.Empty(t, nilNode.CollectRequests())

	hybrid := &PostmanItemNode{
		Name:    "Parent",
		Request: &PostmanRequest{Method: "GET", URL: "https://api.example.test/parent"},
		Item: []PostmanItemNode{
			{
				Name:    "Child",
				Request: &PostmanRequest{Method: "POST", URL: "https://api.example.test/child"},
			},
		},
	}
	reqs := hybrid.CollectRequests()
	require.Len(t, reqs, 2)
	assert.Equal(t, "Parent", reqs[0].Name)
	assert.Equal(t, "Child", reqs[1].Name)
}

func TestImport_NestedFoldersAndDuplicateFolderNames(t *testing.T) {
	tmp := t.TempDir()
	origWD, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(tmp))
	t.Cleanup(func() {
		_ = os.Chdir(origWD)
	})

	collection := `{
		"info": {
			"name": "Nested Collection",
			"schema": "https://schema.getpostman.com/json/collection/v2.0.0/collection.json"
		},
		"item": [
			{
				"name": "Users",
				"item": [
					{
						"name": "Admin",
						"item": [
							{
								"name": "Get Admin",
								"request": {
									"method": "GET",
									"header": [],
									"url": "https://api.example.test/admin"
								},
								"response": [
									{
										"name": "ok",
										"status": "OK",
										"code": 200,
										"body": "{\"role\":\"admin\"}",
										"header": []
									}
								]
							}
						]
					},
					{
						"name": "Empty Subfolder",
						"item": []
					}
				]
			},
			{
				"name": "Users",
				"item": [
					{
						"name": "Nested Again",
						"item": [
							{
								"name": "List Users",
								"request": {
									"method": "GET",
									"header": [],
									"url": "https://api.example.test/users"
								},
								"response": [
									{
										"name": "ok",
										"status": "OK",
										"code": 200,
										"body": "[]",
										"header": []
									}
								]
							}
						]
					}
				]
			},
			{
				"name": "EmptyTopLevel",
				"item": [
					{
						"name": "OnlyEmptyChild",
						"item": []
					}
				]
			}
		]
	}`

	colPath := filepath.Join(tmp, "collection.json")
	require.NoError(t, os.WriteFile(colPath, []byte(collection), 0o600))

	pi := NewPostmanImporter(context.Background(), zap.NewNop())
	require.NoError(t, pi.Import(colPath, ""))

	testsDir := filepath.Join(tmp, "keploy", "Users", "tests")
	entries, err := os.ReadDir(testsDir)
	require.NoError(t, err)
	require.Len(t, entries, 2, "duplicate top-level folder names should continue test numbering without overwriting")

	test1, err := os.ReadFile(filepath.Join(testsDir, "test-1.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(test1), "https://api.example.test/admin")
	assert.Contains(t, string(test1), `{"role":"admin"}`)

	test2, err := os.ReadFile(filepath.Join(testsDir, "test-2.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(test2), "https://api.example.test/users")

	_, err = os.Stat(filepath.Join(tmp, "keploy", "EmptyTopLevel"))
	assert.True(t, os.IsNotExist(err), "folder containing only empty subfolders should be skipped")
}

func TestValidateCollectionTestSetNames_NestedFolders(t *testing.T) {
	colWithInvalidNonEmpty := &PostmanCollectionStruct{
		Items: ItemsContainer{
			PostmanItems: []PostmanItem{
				{
					Name: "../escape",
					Item: []PostmanItemNode{
						{
							Name: "Level1",
							Item: []PostmanItemNode{
								{
									Name:    "Leaf",
									Request: &PostmanRequest{Method: "GET", URL: "https://api.example.test/leaf"},
								},
							},
						},
					},
				},
			},
		},
	}
	err := validateCollectionTestSetNames(colWithInvalidNonEmpty)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid test set name")

	colWithInvalidEmpty := &PostmanCollectionStruct{
		Items: ItemsContainer{
			PostmanItems: []PostmanItem{
				{
					Name: "../escape",
					Item: []PostmanItemNode{
						{
							Name: "EmptyChild",
							Item: []PostmanItemNode{},
						},
					},
				},
			},
		},
	}
	require.NoError(t, validateCollectionTestSetNames(colWithInvalidEmpty))
}

func TestScanForEmptyResponses_NestedFolders(t *testing.T) {
	pi := NewPostmanImporter(context.Background(), zap.NewNop())

	withEmpty := &PostmanCollectionStruct{
		Items: ItemsContainer{
			PostmanItems: []PostmanItem{
				{
					Name: "Users",
					Item: []PostmanItemNode{
						{
							Name: "Admin",
							Item: []PostmanItemNode{
								{
									Name:     "Missing Response",
									Request:  &PostmanRequest{Method: "GET", URL: "https://api.example.test/admin"},
									Response: nil,
								},
							},
						},
					},
				},
			},
		},
	}
	assert.True(t, pi.scanForEmptyResponses(withEmpty))

	withoutEmpty := &PostmanCollectionStruct{
		Items: ItemsContainer{
			PostmanItems: []PostmanItem{
				{
					Name: "Users",
					Item: []PostmanItemNode{
						{
							Name: "Admin",
							Item: []PostmanItemNode{
								{
									Name:     "Has Response",
									Request:  &PostmanRequest{Method: "GET", URL: "https://api.example.test/admin"},
									Response: []PostmanResponse{{Code: 200, Status: "OK"}},
								},
							},
						},
					},
				},
			},
		},
	}
	assert.False(t, pi.scanForEmptyResponses(withoutEmpty))
}

func TestItemsContainer_MarshalJSON_RoundTripMixed(t *testing.T) {
	orig := ItemsContainer{
		PostmanItems: []PostmanItem{
			{
				Name: "Users",
				Item: []PostmanItemNode{
					{
						Name: "Sub",
						Item: []PostmanItemNode{
							{
								Name:    "Deep",
								Request: &PostmanRequest{Method: "GET", URL: "https://api.example.test/deep"},
							},
						},
					},
				},
			},
		},
		TestDataItems: []TestData{
			{
				Name:    "Root Health",
				Request: PostmanRequest{Method: "GET", URL: "https://api.example.test/health"},
			},
		},
	}

	raw, err := json.Marshal(orig)
	require.NoError(t, err)

	var roundTripped ItemsContainer
	require.NoError(t, json.Unmarshal(raw, &roundTripped))
	require.Len(t, roundTripped.PostmanItems, 1)
	require.Len(t, roundTripped.TestDataItems, 1)
	assert.Equal(t, "Root Health", roundTripped.TestDataItems[0].Name)

	reqs := roundTripped.PostmanItems[0].CollectRequests()
	require.Len(t, reqs, 1)
	assert.Equal(t, "Deep", reqs[0].Name)
}

func TestExtractHeaders_SafeTypeAssertions(t *testing.T) {
	cases := []struct {
		name    string
		headers []map[string]interface{}
		want    map[string]string
	}{
		{
			name: "valid string headers",
			headers: []map[string]interface{}{
				{"key": "Content-Type", "value": "application/json"},
				{"key": "Authorization", "value": "Bearer token"},
			},
			want: map[string]string{
				"Content-Type":  "application/json",
				"Authorization": "Bearer token",
			},
		},
		{
			name: "handles non-string or nil keys/values gracefully without panicking",
			headers: []map[string]interface{}{
				{"key": "Valid", "value": "ok"},
				{"key": nil, "value": "missing-key"},
				{"key": "MissingVal", "value": nil},
				{"key": 123, "value": "int-key"},
				{"key": "IntVal", "value": 456},
			},
			want: map[string]string{
				"Valid": "ok",
			},
		},
		{
			name:    "empty headers",
			headers: nil,
			want:    map[string]string{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractHeaders(tc.headers)
			if len(got) != len(tc.want) {
				t.Fatalf("extractHeaders() returned %d items, want %d", len(got), len(tc.want))
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Errorf("extractHeaders()[%q] = %q, want %q", k, got[k], v)
				}
			}
		})
	}
}

func TestExtractURL_SafeTypeAssertions(t *testing.T) {
	cases := []struct {
		name  string
		input interface{}
		want  string
	}{
		{
			name:  "plain string url",
			input: "https://api.example.com/v1",
			want:  "https://api.example.com/v1",
		},
		{
			name: "map with raw string",
			input: map[string]interface{}{
				"raw": "https://api.example.com/v2",
			},
			want: "https://api.example.com/v2",
		},
		{
			name: "map with non-string raw value",
			input: map[string]interface{}{
				"raw": 12345,
			},
			want: "",
		},
		{
			name: "map without raw key assembles parts",
			input: map[string]interface{}{
				"host": "api.example.com",
			},
			want: "api.example.com",
		},
		{
			name: "map with empty raw key falls back to parts",
			input: map[string]interface{}{
				"raw":      "",
				"protocol": "https",
				"host":     []interface{}{"api", "example", "com"},
				"path":     []interface{}{"v1", "users"},
			},
			want: "https://api.example.com/v1/users",
		},
		{
			name: "raw string takes precedence over parts",
			input: map[string]interface{}{
				"raw":  "https://raw.example.test/health",
				"host": []interface{}{"ignored", "example", "com"},
			},
			want: "https://raw.example.test/health",
		},
		{
			name: "full url object with port query and hash",
			input: map[string]interface{}{
				"protocol": "https",
				"host":     []interface{}{"api", "example", "com"},
				"port":     "8443",
				"path":     []interface{}{"v1", "users", map[string]interface{}{"type": "string", "value": ":id"}},
				"query": []interface{}{
					map[string]interface{}{"key": "active", "value": "true"},
					map[string]interface{}{"key": "debug", "value": "1", "disabled": true},
					map[string]interface{}{"key": "flag", "value": nil},
				},
				"hash": "section",
			},
			want: "https://api.example.com:8443/v1/users/:id?active=true&flag#section",
		},
		{
			name: "string path gets a leading slash",
			input: map[string]interface{}{
				"protocol": "http",
				"host":     "localhost:8080",
				"path":     "health",
			},
			want: "http://localhost:8080/health",
		},
		{
			name: "query params encode reserved characters",
			input: map[string]interface{}{
				"protocol": "https",
				"host":     "api.example.com",
				"query": []interface{}{
					map[string]interface{}{"key": "a=b", "value": "x&y#z"},
				},
			},
			want: "https://api.example.com?a%3Db=x%26y%23z",
		},
		{
			name:  "unsupported type (int/nil)",
			input: 42,
			want:  "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractURL(tc.input); got != tc.want {
				t.Errorf("extractURL(%v) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestProcessUrlencodedBody_SafeTypeAssertions(t *testing.T) {
	cases := []struct {
		name string
		body []map[string]interface{}
		want string
	}{
		{
			name: "valid urlencoded items",
			body: []map[string]interface{}{
				{"key": "user", "value": "alice"},
				{"key": "role", "value": "admin"},
			},
			want: "user=alice&role=admin",
		},
		{
			name: "skips malformed items without panicking",
			body: []map[string]interface{}{
				{"key": "a", "value": "1"},
				{"key": "b", "value": nil},
				{"key": nil, "value": "2"},
				{"key": "c", "value": "3"},
			},
			want: "a=1&c=3",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := processUrlencodedBody(tc.body); got != tc.want {
				t.Errorf("processUrlencodedBody() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProcessFormdataBody_SafeTypeAssertions(t *testing.T) {
	cases := []struct {
		name string
		body []map[string]interface{}
		want []models.FormData
	}{
		{
			name: "valid formdata items",
			body: []map[string]interface{}{
				{"key": "field1", "value": "val1"},
				{"key": "field2", "value": "val2"},
			},
			want: []models.FormData{
				{Key: "field1", Values: []string{"val1"}},
				{Key: "field2", Values: []string{"val2"}},
			},
		},
		{
			name: "skips malformed items without panicking",
			body: []map[string]interface{}{
				{"key": "field1", "value": "val1"},
				{"key": nil, "value": "val2"},
				{"key": "field3", "value": nil},
			},
			want: []models.FormData{
				{Key: "field1", Values: []string{"val1"}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := processFormdataBody(tc.body)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestExtractGlobalVariables_SafeTypeAssertions(t *testing.T) {
	pi := NewPostmanImporter(context.Background(), zap.NewNop())

	vars := []map[string]interface{}{
		{"key": "baseUrl", "value": "https://api.example.com"},
		{"key": "apiVersion", "value": "v1"},
		{"key": "fullUrl", "value": "{{baseUrl}}/{{apiVersion}}"},
		{"key": "disabledVar", "value": "shouldBeSkipped", "disabled": true},
		{"key": "weirdDisabled", "value": "notABool", "disabled": "true"},
		{"key": nil, "value": "badKey"},
		{"key": "badValue", "value": 123},
	}

	got := pi.extractGlobalVariables(vars)
	if got["baseUrl"] != "https://api.example.com" {
		t.Errorf("baseUrl = %q, want https://api.example.com", got["baseUrl"])
	}
	if got["apiVersion"] != "v1" {
		t.Errorf("apiVersion = %q, want v1", got["apiVersion"])
	}
	if got["fullUrl"] != "https://api.example.com/v1" {
		t.Errorf("fullUrl = %q, want https://api.example.com/v1", got["fullUrl"])
	}
	if _, exists := got["disabledVar"]; exists {
		t.Errorf("disabledVar was not skipped")
	}
	if _, exists := got["badValue"]; exists {
		t.Errorf("badValue with non-string value should not be included")
	}
	if got["weirdDisabled"] != "notABool" {
		t.Errorf("weirdDisabled with non-bool disabled flag should be included")
	}
	if len(got) != 4 {
		t.Errorf("extractGlobalVariables() returned %d entries, want 4: %v", len(got), got)
	}
}

// An imported test case is written only inside the recording: a tests folder
// that links out is refused, with why, and nothing is written there.
func TestAnImportedTestIsWrittenOnlyInsideTheRecording(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "keploy")
	out := filepath.Join(base, "outside")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	testsPath := filepath.Join(root, "set", "tests")
	if err := os.MkdirAll(filepath.Dir(testsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "..", "outside"), testsPath); err != nil {
		t.Skipf("cannot make a symbolic link here: %v", err)
	}
	pi := NewPostmanImporter(context.Background(), zap.NewNop())
	item := TestData{Name: "x", Request: PostmanRequest{Method: "GET", URL: "http://127.0.0.1:9/x"}, Response: []PostmanResponse{{}}}
	counter := 0
	err := pi.writeTestData(item, root, testsPath, map[string]string{}, &counter)
	if err == nil || !strings.Contains(err.Error(), "only inside its recording") {
		t.Fatalf("writeTestData: %v, want it refused as outside the recording", err)
	}
	if entries, err := os.ReadDir(out); err != nil || len(entries) != 0 {
		t.Fatalf("the import left %v (%v) outside the recording", entries, err)
	}
}

func TestProcessFormdataBody_FileAndExportedEntries(t *testing.T) {
	var body []map[string]interface{}
	err := json.Unmarshal([]byte(`[
		{"key": "name", "value": "om", "type": "text"},
		{"key": "avatar", "type": "file", "src": "/tmp/avatar.png"},
		{"key": "docs", "type": "file", "src": ["a.pdf", "b.pdf"]},
		{"key": "tags", "values": ["x", "y"]},
		{"key": "empty_arr", "values": []},
		{"key": "mixed_arr", "values": ["x", 123, null, "y"]},
		{"key": "all_non_str", "values": [123, null]},
		{"key": "empty_str_arr", "values": [""]},
		{"key": "bad_values", "values": 42},
		{"key": "disabled_vals", "values": ["skip"], "disabled": true},
		{"key": "both_keys", "value": "", "values": ["a", "b"]},
		{"key": "fallback_to_value", "value": "only", "values": []}
	]`), &body)
	require.NoError(t, err)
	body = append(body, map[string]interface{}{
		"key":    "in_memory_slice",
		"values": []string{"m1", "m2"},
	})

	got := processFormdataBody(body)

	want := []models.FormData{
		{Key: "name", Values: []string{"om"}},
		{Key: "avatar", Paths: []string{"/tmp/avatar.png"}},
		{Key: "docs", Paths: []string{"a.pdf", "b.pdf"}},
		{Key: "tags", Values: []string{"x", "y"}},
		{Key: "mixed_arr", Values: []string{"x", "y"}},
		{Key: "empty_str_arr", Values: []string{""}},
		{Key: "both_keys", Values: []string{"a", "b"}},
		{Key: "fallback_to_value", Values: []string{"only"}},
		{Key: "in_memory_slice", Values: []string{"m1", "m2"}},
	}
	assert.Equal(t, want, got)
}

func TestProcessFormdataBody_HandlesFileAndText(t *testing.T) {
	tests := []struct {
		name  string
		input []map[string]interface{}
		want  []models.FormData
	}{
		{
			name: "text and file fields including omitted src",
			input: []map[string]interface{}{
				{"key": "username", "value": "aditya", "type": "text"},
				{"key": "role", "value": "admin"},
				{"key": "empty_val", "value": "", "type": "text"},
				{"key": "avatar", "type": "file", "src": "/path/to/avatar.png"},
				{"key": "document", "type": "file"},
			},
			want: []models.FormData{
				{Key: "username", Values: []string{"aditya"}},
				{Key: "role", Values: []string{"admin"}},
				{Key: "empty_val", Values: []string{""}},
				{Key: "avatar", Paths: []string{"/path/to/avatar.png"}},
				{Key: "document", Paths: nil},
			},
		},
		{
			name: "postman v2.1 multi-file src array filters empty and non-string entries",
			input: []map[string]interface{}{
				{
					"key":  "attachments",
					"type": "file",
					"src":  []interface{}{"files/a.pdf", "", 123, nil, "files/b.png"},
				},
				{
					"key":  "empty_array",
					"type": "file",
					"src":  []interface{}{"", 42},
				},
			},
			want: []models.FormData{
				{Key: "attachments", Paths: []string{"files/a.pdf", "files/b.png"}},
				{Key: "empty_array", Paths: nil},
			},
		},
		{
			name: "file fields with nil, empty, or non-string src omit empty paths",
			input: []map[string]interface{}{
				{"key": "nil_src", "type": "file", "src": nil},
				{"key": "empty_src", "type": "file", "src": ""},
				{"key": "int_src", "type": "file", "src": 99},
			},
			want: []models.FormData{
				{Key: "nil_src", Paths: nil},
				{Key: "empty_src", Paths: nil},
				{Key: "int_src", Paths: nil},
			},
		},
		{
			name: "skips disabled, malformed keys, and non-string values",
			input: []map[string]interface{}{
				{"key": "disabled_text", "value": "skip", "disabled": true},
				{"key": "disabled_file", "type": "file", "src": "a.bin", "disabled": true},
				{"key": "non_bool_disabled", "value": "keep", "disabled": "true"},
				{"key": "", "value": "empty-key"},
				{"key": nil, "value": "nil-key"},
				{"key": 123, "value": "int-key"},
				{"key": "nil_val", "value": nil},
				{"key": "int_val", "value": 456},
				{"key": "non_string_type", "type": 7, "value": "fallback-text"},
			},
			want: []models.FormData{
				{Key: "non_bool_disabled", Values: []string{"keep"}},
				{Key: "non_string_type", Values: []string{"fallback-text"}},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := processFormdataBody(tc.input)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestProcessUrlencodedBody_PreservesFieldBoundaries(t *testing.T) {
	tests := []struct {
		name     string
		body     []map[string]interface{}
		wantBody string
		want     url.Values
	}{
		{
			name: "reserved characters in values stay inside their own field",
			body: []map[string]interface{}{
				{"key": "name", "value": "A&B+C"},
				{"key": "email", "value": "dev+test@example.com"},
			},
			wantBody: "name=A%26B%2BC&email=dev%2Btest%40example.com",
			want: url.Values{
				"name":  {"A&B+C"},
				"email": {"dev+test@example.com"},
			},
		},
		{
			name: "reserved characters in keys stay inside their own field",
			body: []map[string]interface{}{
				{"key": "a&b=c", "value": "1#2"},
			},
			wantBody: "a%26b%3Dc=1%232",
			want: url.Values{
				"a&b=c": {"1#2"},
			},
		},
		{
			name: "plain fields are left readable",
			body: []map[string]interface{}{
				{"key": "name", "value": "Alice"},
			},
			wantBody: "name=Alice",
			want:     url.Values{"name": {"Alice"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := processUrlencodedBody(tt.body)
			assert.Equal(t, tt.wantBody, got)

			parsed, err := url.ParseQuery(got)
			require.NoError(t, err)
			assert.Equal(t, tt.want, parsed)
		})
	}
}

func TestConstructRequest_UrlencodedBodyReachesTheTestcaseEncoded(t *testing.T) {
	req := &PostmanRequest{
		Method: "POST",
		URL:    "https://api.example.test/form",
		Body: PostmanRequestBody{
			Mode: "urlencoded",
			Urlencoded: []map[string]interface{}{
				{"key": "name", "value": "A&B+C"},
				{"key": "email", "value": "dev+test@example.com"},
			},
		},
	}

	got := constructRequest(req, nil)

	assert.Equal(t, "name=A%26B%2BC&email=dev%2Btest%40example.com", got.Body)
	parsed, err := url.ParseQuery(got.Body)
	require.NoError(t, err)
	assert.Equal(t, url.Values{
		"name":  {"A&B+C"},
		"email": {"dev+test@example.com"},
	}, parsed)
}

func TestReplaceTemplateVarsResolvesPostmanVariableNames(t *testing.T) {
	tests := []struct {
		name  string
		input string
		vars  map[string]string
		want  string
	}{
		{
			name:  "hyphenated key",
			input: "{{base-url}}/users",
			vars:  map[string]string{"base-url": "https://example.test"},
			want:  "https://example.test/users",
		},
		{
			name:  "dotted key",
			input: "{{api.base}}/users",
			vars:  map[string]string{"api.base": "https://example.test"},
			want:  "https://example.test/users",
		},
		{
			name:  "underscore key",
			input: "{{base_url}}/users",
			vars:  map[string]string{"base_url": "https://example.test"},
			want:  "https://example.test/users",
		},
		{
			name:  "padded hyphenated key",
			input: "{{ base-url }}/users",
			vars:  map[string]string{"base-url": "https://example.test"},
			want:  "https://example.test/users",
		},
		{
			name:  "unknown hyphenated key stays verbatim",
			input: "{{base-url}}/users",
			vars:  map[string]string{"other-key": "https://example.test"},
			want:  "{{base-url}}/users",
		},
		{
			name:  "name with a space stays verbatim",
			input: "{{base url}}/users",
			vars:  map[string]string{"base url": "https://example.test"},
			want:  "{{base url}}/users",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := replaceTemplateVars(tt.input, tt.vars)
			if got != tt.want {
				t.Fatalf("replaceTemplateVars(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestImportBuildsURLFromPartsWithoutRaw(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	collection := `{
		"info": {"name": "Health", "schema": "https://schema.getpostman.com/json/collection/v2.1.0/collection.json"},
		"item": [{
			"name": "Status",
			"request": {
				"method": "GET",
				"url": {
					"protocol": "https",
					"host": ["api", "example", "com"],
					"path": ["health"],
					"query": [{"key": "verbose", "value": "true"}]
				}
			},
			"response": [{"name": "OK", "code": 200, "status": "OK", "body": "ok", "header": []}]
		}]
	}`
	collectionPath := filepath.Join(dir, "collection.json")
	require.NoError(t, os.WriteFile(collectionPath, []byte(collection), 0o600))

	pi := NewPostmanImporter(context.Background(), zap.NewNop())
	require.NoError(t, pi.Import(collectionPath, ""))

	written, err := os.ReadFile(filepath.Join(dir, "keploy", "test-set-1", "tests", "test-1.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(written), "https://api.example.com/health?verbose=true")
}

func TestConstructRequestResolvesHyphenatedVariableInURLAndCurl(t *testing.T) {
	req := &PostmanRequest{
		Method: "GET",
		URL:    map[string]interface{}{"raw": "{{base-url}}/users"},
	}

	got := constructRequest(req, map[string]string{"base-url": "https://example.test"})

	if got.URL != "https://example.test/users" {
		t.Fatalf("URL = %q, want %q", got.URL, "https://example.test/users")
	}

	curl := pkg.MakeCurlCommand(got)
	if strings.Contains(curl, "{{base-url}}") {
		t.Fatalf("curl command still carries the unresolved placeholder: %q", curl)
	}
	if !strings.Contains(curl, "https://example.test/users") {
		t.Fatalf("curl command does not carry the resolved url: %q", curl)
	}
}

func TestConstructRequestResolvesVariablesInHeadersAndBodies(t *testing.T) {
	variables := map[string]string{"token": "abc123", "name": "a b&c", "id": "42"}
	req := &PostmanRequest{
		Method: "POST",
		URL:    map[string]interface{}{"raw": "https://example.test/users"},
		Header: []map[string]interface{}{
			{"key": "Authorization", "value": "Bearer {{token}}"},
			{"key": "X-Missing", "value": "{{undefined}}"},
		},
	}

	t.Run("headers", func(t *testing.T) {
		got := constructRequest(req, variables)
		if got.Header["Authorization"] != "Bearer abc123" {
			t.Fatalf("Authorization = %q, want %q", got.Header["Authorization"], "Bearer abc123")
		}
		if got.Header["X-Missing"] != "{{undefined}}" {
			t.Fatalf("an unknown variable must stay as written, got %q", got.Header["X-Missing"])
		}
	})

	t.Run("raw body", func(t *testing.T) {
		r := *req
		r.Body.Mode = "raw"
		r.Body.Raw = `{"id": {{id}}, "token": "{{token}}"}`
		got := constructRequest(&r, variables)
		if want := `{"id": 42, "token": "abc123"}`; got.Body != want {
			t.Fatalf("Body = %q, want %q", got.Body, want)
		}
	})

	t.Run("urlencoded body is resolved before it is encoded", func(t *testing.T) {
		r := *req
		r.Body.Mode = "urlencoded"
		r.Body.Urlencoded = []map[string]interface{}{{"key": "name", "value": "{{name}}"}}
		got := constructRequest(&r, variables)
		if want := "name=a+b%26c"; got.Body != want {
			t.Fatalf("Body = %q, want %q", got.Body, want)
		}
	})

	t.Run("form-data text values", func(t *testing.T) {
		r := *req
		r.Body.Mode = "formdata"
		src := []map[string]interface{}{
			{"key": "name", "value": "{{name}}"},
			{"key": "ids", "values": []interface{}{"{{id}}", "7"}},
		}
		r.Body.Formdata = src
		got := constructRequest(&r, variables)
		if len(got.Form) != 2 || got.Form[0].Values[0] != "a b&c" || got.Form[1].Values[0] != "42" || got.Form[1].Values[1] != "7" {
			t.Fatalf("Form = %+v", got.Form)
		}
		if src[0]["value"] != "{{name}}" {
			t.Fatalf("the collection's own item was modified: %v", src[0]["value"])
		}
	})
}
