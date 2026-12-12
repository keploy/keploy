package contract

import (
	"reflect"
	"sort"
	"testing"
)

func TestGenerateHeaderIsSortedAndStable(t *testing.T) {
	headers := map[string]string{
		"X-Request-Id":    "abc",
		"Accept":          "application/json",
		"Authorization":   "Bearer token",
		"Content-Type":    "application/json",
		"Accept-Encoding": "gzip",
		"User-Agent":      "axios/1.6.0",
	}

	want := []string{"Accept", "Accept-Encoding", "Authorization", "Content-Type", "User-Agent", "X-Request-Id"}

	// Map iteration order is random, so a single call proves nothing. Repeat
	// enough times that an unsorted implementation would almost certainly
	// differ at least once.
	first := GenerateHeader(headers)
	for run := 0; run < 100; run++ {
		got := GenerateHeader(headers)
		if !reflect.DeepEqual(got, first) {
			t.Fatalf("run %d returned a different order", run)
		}
	}

	names := make([]string, 0, len(first))
	for _, p := range first {
		names = append(names, p.Name)
		if p.In != "header" || !p.Required || p.Schema.Type != "string" {
			t.Errorf("parameter %q lost its shape: %+v", p.Name, p)
		}
		if p.Example != headers[p.Name] {
			t.Errorf("parameter %q example = %q, want %q", p.Name, p.Example, headers[p.Name])
		}
	}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("names = %v, want %v", names, want)
	}
	if !sort.StringsAreSorted(names) {
		t.Errorf("names are not sorted: %v", names)
	}
}

func TestGenerateHeaderEmpty(t *testing.T) {
	if got := GenerateHeader(nil); len(got) != 0 {
		t.Errorf("nil headers produced %d parameters", len(got))
	}
	if got := GenerateHeader(map[string]string{}); len(got) != 0 {
		t.Errorf("empty headers produced %d parameters", len(got))
	}
}
