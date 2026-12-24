package testmap

import (
	"os"
	"path/filepath"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"gopkg.in/yaml.v3"
)

func TestCollectorWritesAndMerges(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test-map.yaml")

	c := NewCollector()
	c.Add("test-set-0", &models.TestCase{
		Name: "test-1",
		Kind: models.HTTP,
		HTTPReq: models.HTTPReq{
			Method: models.Method("POST"),
			URL:    "http://localhost:8080/orders?x=1",
		},
		Mocks: []*models.Mock{{Name: "mock-0", Kind: models.Postgres, Spec: models.MockSpec{
			Metadata: map[string]string{"destAddr": "192.0.2.10:5432"},
		}}},
	})
	c.Add("test-set-0", &models.TestCase{
		Name: "test-1", Kind: models.HTTP,
		HTTPReq: models.HTTPReq{
			Method: models.Method("POST"), URL: "http://localhost:8080/orders?x=1",
		},
		Mocks: []*models.Mock{{Name: "mock-0", Kind: models.Postgres, Spec: models.MockSpec{
			Metadata: map[string]string{"destAddr": "192.0.2.10:5432"},
		}}},
	})
	if err := c.Write(path); err != nil {
		t.Fatal(err)
	}

	c2 := NewCollector()
	c2.Add("test-set-0", &models.TestCase{
		Name: "test-2", Kind: models.HTTP,
		HTTPReq: models.HTTPReq{Method: models.Method("GET"), URL: "/orders/1"},
	})
	if err := c2.Write(path); err != nil {
		t.Fatal(err)
	}

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got TestMap
	if err := yaml.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Tests) != 2 {
		t.Fatalf("want 2 tests, got %d", len(got.Tests))
	}
	if got.Tests[0].Path != "/orders" {
		t.Fatalf("want path /orders, got %q", got.Tests[0].Path)
	}
	if len(got.Tests[0].Dependencies) != 1 || got.Tests[0].Dependencies[0].Type != "db" {
		t.Fatalf("want one db dependency, got %+v", got.Tests[0].Dependencies)
	}
}
