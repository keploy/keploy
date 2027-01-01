// Package contract manages OpenAPI contracts for recorded HTTP traffic.
package contract

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/openapidb"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gopkg.in/yaml.v3"
)

func providerConfig(base string) *config.Config {
	return &config.Config{
		Path: filepath.Join(base, "catalog", "keploy"),
		Contract: config.Contract{
			Driven:   models.ProviderMode.String(),
			Mappings: config.Mappings{Self: "catalog"},
		},
	}
}

func contractYAML(t *testing.T, doc models.HTTPDoc) string {
	t.Helper()
	api, err := (&contract{}).HTTPDocToOpenAPI(zap.NewNop(), doc)
	require.NoError(t, err)
	data, err := yaml.Marshal(api)
	require.NoError(t, err)
	return string(data)
}

func TestProviderWorkflow(t *testing.T) {
	base := t.TempDir()
	cfg := providerConfig(base)
	cfg.Contract.Generate, cfg.Contract.Download = true, true
	cfg.Contract.Services = []string{"shop"}
	ctx := t.Context()
	logger := zap.NewNop()
	db := testdb.New(logger, cfg.Path)
	service := New(logger, db, nil, openapidb.New(logger, ""), cfg)

	record := func(name, body string) {
		t.Helper()
		doc := httpDocWith("GET", "", body)
		tc := &models.TestCase{
			Name: name, Version: models.GetVersion(), Kind: models.HTTP,
			HTTPReq: doc.Spec.Request, HTTPResp: doc.Spec.Response,
		}
		require.NoError(t, db.InsertTestCase(ctx, tc, "test-set-0", false))
	}
	record("test-1", `{"id":"wrong type"}`)
	record("test-2", `{"id":1,"extra":true}`)
	source := filepath.Join(base, "VirtualCPR", "checkout", "keploy", "schema")
	mkfile(t, filepath.Join(source, "serviceMappings.yaml"), "self: shop\nservicesMapping:\n  catalog: [http://example.com/users]\n")
	mkfile(t, filepath.Join(base, "VirtualCPR", "other", "keploy", "schema", "serviceMappings.yaml"), "self: other\nservicesMapping:\n  catalog: []\n")
	mock := contractYAML(t, httpDocWith("GET", "", `{"id":2}`))
	mkfile(t, filepath.Join(source, "mocks", "catalog", "orders", "mocks.yaml"), mock+"---\n"+mock)

	require.NoError(t, service.Validate(ctx))
	root := filepath.Join(base, "catalog", "tests", "contracts")
	require.FileExists(t, filepath.Join(root, "provider", "test-set-0", "test-2.yaml"))
	require.FileExists(t, filepath.Join(root, "consumer", "shop", "orders", "mocks.yaml"))
	require.NoDirExists(t, filepath.Join(root, "consumer", "other"))
	require.NoDirExists(t, filepath.Join(cfg.Path, "schema"))

	cfg.Contract.Generate, cfg.Contract.Download = false, false
	require.NoError(t, service.Validate(ctx))
	cfg.Contract.Services = []string{"absent"}
	require.ErrorContains(t, service.Validate(ctx), "absent")
	cfg.Contract.Services = []string{"shop"}
	cfg.Contract.Tests = []string{"absent"}
	require.ErrorContains(t, service.Validate(ctx), "absent")

	cfg.Contract.Tests = nil
	cfg.Contract.Generate = true
	require.NoError(t, os.Remove(filepath.Join(cfg.Path, "test-set-0", "tests", "test-2.yaml")))
	require.ErrorContains(t, service.Validate(ctx), "2 failed")
}

func TestProviderCompatibility(t *testing.T) {
	for _, tt := range []struct {
		name, request, response, reason string
	}{
		{"additional response fields", `{"q":2}`, `{"users":[{"id":2,"extra":true}]}`, ""},
		{"numeric version skew", `{"q":1.5}`, `{"users":[{"id":2.5}]}`, ""},
		{"missing nested field", `{"q":2}`, `{"users":[{"name":"example"}]}`, "response.users[].id"},
		{"changed nested type", `{"q":2}`, `{"users":[{"id":false}]}`, "response.users[].id"},
		{"changed root", `{"q":2}`, `[]`, "response type"},
		{"changed request", `{"q":"two"}`, `{"users":[{"id":2}]}`, "request.q"},
		{"missing request field", `{}`, `{"users":[{"id":2}]}`, "request.q"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "catalog", "tests", "contracts")
			mock := httpDocWith("POST", `{"q":1}`, `{"users":[{"id":1}]}`)
			test := httpDocWith("POST", tt.request, tt.response)
			mkfile(t, filepath.Join(root, "provider", "test.yaml"), contractYAML(t, test))
			mkfile(t, filepath.Join(root, "consumer", "mock.yaml"), contractYAML(t, mock))
			core, logs := observer.New(zap.WarnLevel)
			err := New(zap.New(core), nil, nil, nil, providerConfig(base)).Validate(t.Context())
			if tt.reason == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "1 failed")
			require.Equal(t, 1, logs.Len())
			require.Contains(t, logs.All()[0].ContextMap()["reason"], tt.reason)
		})
	}
}

const providerSpec = `openapi: 3.0.0
info: {title: users, version: v1}
paths:
  /users:
    get:
      responses:
        "200": {description: OK}
        "404": {description: Missing}
    delete:
      responses:
        "204": {description: Deleted}
`

func TestProviderReportsEveryExpectation(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "catalog", "tests", "contracts")
	test := strings.Replace(providerSpec, "404", "403", 1)
	test = strings.Replace(test, "delete:", "put:", 1)
	mkfile(t, filepath.Join(root, "provider", "test.yaml"), test)
	mkfile(t, filepath.Join(root, "consumer", "one", "mocks.yaml"), providerSpec+"---\n"+providerSpec)
	mkfile(t, filepath.Join(root, "consumer", "two", "mocks.yaml"), test)
	s := New(zap.NewNop(), nil, nil, nil, providerConfig(base))
	require.ErrorContains(t, s.Validate(t.Context()), "5 passed, 2 failed, 2 missed")
}

func TestProviderRefusesInvalidInputs(t *testing.T) {
	base := t.TempDir()
	cfg := providerConfig(base)
	root := filepath.Join(base, "catalog", "tests", "contracts")
	s := New(zap.NewNop(), nil, nil, nil, cfg)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, s.Validate(ctx), context.Canceled)
	require.ErrorContains(t, s.Validate(t.Context()), "load provider contracts")
	mkfile(t, filepath.Join(root, "provider", "test.yaml"), providerSpec)
	require.ErrorContains(t, s.Validate(t.Context()), "load consumer contracts")
	for _, data := range []string{"", "null", "paths: [", "openapi: 3.0.0", providerSpec + "---\ninvalid"} {
		mkfile(t, filepath.Join(root, "consumer", "mock.yaml"), data)
		require.ErrorContains(t, s.Validate(t.Context()), "mock.yaml")
	}
	cfg.Contract.Mappings.Self = ""
	require.ErrorContains(t, s.Validate(t.Context()), "self")
}

func TestProviderChecksRequestParameters(t *testing.T) {
	for _, tt := range []struct {
		name, provider, consumer string
		pass                     bool
	}{
		{"different values", "/users/1?page=2", "/users/3?page=1", true},
		{"required parameter added", "/users?page=1", "/users", false},
		{"parameter removed", "/users", "/users?page=1", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "catalog", "tests", "contracts")
			doc := httpDocWith("GET", "", `{"id":1}`)
			doc.Spec.Request.URL = "http://example.com" + tt.provider
			mkfile(t, filepath.Join(root, "provider", "test.yaml"), contractYAML(t, doc))
			doc.Spec.Request.URL = "http://example.com" + tt.consumer
			mkfile(t, filepath.Join(root, "consumer", "mock.yaml"), contractYAML(t, doc))
			err := New(zap.NewNop(), nil, nil, nil, providerConfig(base)).Validate(t.Context())
			if tt.pass {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "1 failed")
			}
		})
	}
}

func TestProviderDownloadScope(t *testing.T) {
	base := t.TempDir()
	cfg := providerConfig(base)
	service := New(zap.NewNop(), nil, nil, nil, cfg)
	source := filepath.Join(base, "VirtualCPR", "checkout", "keploy", "schema")
	mappings := filepath.Join(source, "serviceMappings.yaml")
	mkfile(t, mappings, "self: shop\nservicesMapping:\n  other: [http://example.com/users]\n")
	require.ErrorContains(t, service.Download(t.Context(), true), "no consumer expectations")
	mkfile(t, mappings, "self: ../outside\nservicesMapping:\n  catalog: [http://example.com/users]\n")
	require.ErrorContains(t, service.Download(t.Context(), true), "must name one folder")
	require.NoDirExists(t, filepath.Join(base, "catalog", "tests"))
}

func TestProviderContractsStayInsideTheirRole(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "catalog", "tests", "contracts")
	mkfile(t, filepath.Join(dir, "provider", "test.yaml"), providerSpec)
	mklink(t, filepath.Join("..", "provider", "test.yaml"), filepath.Join(dir, "consumer", "mock.yaml"))
	service := New(zap.NewNop(), nil, nil, nil, providerConfig(base))
	require.ErrorContains(t, service.Validate(t.Context()), "mock.yaml")
}
