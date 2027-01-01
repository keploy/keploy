// Package testmap collects and writes test-case dependency metadata.
package testmap

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"gopkg.in/yaml.v3"
)

// Version is the current test-map format version.
const Version = 1

// EndpointMap maps an HTTP route to source files that handle it.
type EndpointMap map[string][]string

// Dep describes a dependency used by a test case.
type Dep struct {
	Type    string `yaml:"type" json:"type"`
	Target  string `yaml:"target" json:"target"`
	MockRef string `yaml:"mockRef,omitempty" json:"mockRef,omitempty"`
}

// TestEntry contains the endpoint and dependencies for one recorded test case.
type TestEntry struct {
	TestSet      string `yaml:"testSet" json:"testSet"`
	TestCaseID   string `yaml:"testCaseId" json:"testCaseId"`
	Method       string `yaml:"method,omitempty" json:"method,omitempty"`
	Path         string `yaml:"path,omitempty" json:"path,omitempty"`
	Kind         string `yaml:"kind,omitempty" json:"kind,omitempty"`
	Dependencies []Dep  `yaml:"dependencies,omitempty" json:"dependencies,omitempty"`
}

// TestMap is the versioned on-disk test metadata document.
type TestMap struct {
	Version     int         `yaml:"version" json:"version"`
	GeneratedAt time.Time   `yaml:"generatedAt" json:"generatedAt"`
	Endpoints   EndpointMap `yaml:"endpoints" json:"endpoints"`
	Tests       []TestEntry `yaml:"tests" json:"tests"`
}

// Collector safely accumulates test entries across test sets and retries.
type Collector struct {
	mu        sync.Mutex
	tests     map[string]TestEntry
	endpoints EndpointMap
}

// NewCollector creates an empty test-map collector.
func NewCollector() *Collector {
	return &Collector{tests: make(map[string]TestEntry)}
}

// SetEndpoints sets the route-to-source map included in the output.
func (c *Collector) SetEndpoints(ep EndpointMap) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.endpoints = ep
}

// Add records a test case, replacing an earlier entry for the same case.
func (c *Collector) Add(testSetID string, tc *models.TestCase) {
	if tc == nil || tc.Name == "" {
		return
	}
	entry := TestEntry{TestSet: testSetID, TestCaseID: tc.Name, Kind: string(tc.Kind)}
	if tc.Kind != models.GRPC_EXPORT {
		entry.Method = strings.ToUpper(string(tc.HTTPReq.Method))
		entry.Path = pathOf(tc.HTTPReq.URL)
	}
	entry.Dependencies = depsOf(tc.Mocks)

	c.mu.Lock()
	c.tests[testSetID+"\x00"+tc.Name] = entry
	c.mu.Unlock()
}

// Write merges collected entries with an existing map and writes it to path.
func (c *Collector) Write(path string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.tests) == 0 {
		return nil
	}

	existing := TestMap{}
	if b, err := os.ReadFile(path); err == nil {
		if err := yaml.Unmarshal(b, &existing); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	merged := make(map[string]TestEntry, len(existing.Tests)+len(c.tests))
	for _, entry := range existing.Tests {
		merged[entry.TestSet+"\x00"+entry.TestCaseID] = entry
	}
	for key, entry := range c.tests {
		merged[key] = entry
	}
	tests := make([]TestEntry, 0, len(merged))
	for _, entry := range merged {
		tests = append(tests, entry)
	}
	sort.Slice(tests, func(i, j int) bool {
		if tests[i].TestSet != tests[j].TestSet {
			return tests[i].TestSet < tests[j].TestSet
		}
		return tests[i].TestCaseID < tests[j].TestCaseID
	})

	endpoints := existing.Endpoints
	if c.endpoints != nil {
		endpoints = c.endpoints
	}
	if endpoints == nil {
		endpoints = EndpointMap{}
	}
	output := TestMap{Version: Version, GeneratedAt: time.Now().UTC(), Endpoints: endpoints, Tests: tests}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := yaml.Marshal(output)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

func pathOf(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Path == "" {
		return raw
	}
	return u.Path
}

func depsOf(mocks []*models.Mock) []Dep {
	if len(mocks) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(mocks))
	out := make([]Dep, 0, len(mocks))
	for _, mock := range mocks {
		if mock == nil {
			continue
		}
		typ := depType(mock.Kind)
		target := mock.Name
		if dest := mock.Spec.Metadata["destAddr"]; dest != "" {
			target = dest
		}
		key := typ + "|" + target
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, Dep{Type: typ, Target: target, MockRef: mock.Name})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Type != out[j].Type {
			return out[i].Type < out[j].Type
		}
		return out[i].Target < out[j].Target
	})
	return out
}

func depType(kind models.Kind) string {
	switch kind {
	case models.HTTP, models.HTTP2, models.GRPC_EXPORT:
		return "http"
	case models.Postgres, models.PostgresV2, models.PostgresV3, models.MySQL, models.Mongo:
		return "db"
	case models.REDIS, models.KAFKA:
		return "queue"
	default:
		return "generic"
	}
}
