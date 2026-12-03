package contract

import (
	"testing"

)

// A recorded request must always produce the same contract: the same
// parameters, in the same order, byte for byte. Map iteration order is
// random in Go, so anything built by ranging over a map needs explicit
// sorting before it lands in the document.
func TestGenerateHeaderIsDeterministicAndDropsConnectionHeaders(t *testing.T) {
	header := map[string]string{
		"accept-encoding": "gzip",
		"content-length":  "512",
		"connection":      "keep-alive",
		"authorization":    "Bearer x",
		"content-type":    "application/json",
		"x-trace-id":      "trace",
	}

	want := []string{"authorization", "content-type", "x-trace-id"}
	for i := 0; i < 200; i++ { // 200 tries: map order is random per iteration
		got := GenerateHeader(header)
		if len(got) != len(want) {
			t.Fatalf("run %d: got %d parameters, want %d", i, len(got), len(want))
		}
		for j, p := range got {
			if p.Name != want[j] {
				t.Fatalf("run %d: parameter %d is %q, want %q", i, j, p.Name, want[j])
			}
			if p.In != "header" {
				t.Fatalf("run %d: parameter %q has In=%q", i, p.Name, p.In)
			}
		}
	}
}

func TestGenerateHeaderDropsHTTPTwoPseudoHeaders(t *testing.T) {
	header := map[string]string{
		":authority": "example.com",
		":method":    "POST",
		":scheme":    "https",
		":path":      "/users",
		"content-type": "application/json",
	}
	got := GenerateHeader(header)
	if len(got) != 1 || got[0].Name != "content-type" {
		t.Fatalf("pseudo-headers leaked into the contract: %+v", got)
	}
}

func TestAppendInParametersIsDeterministic(t *testing.T) {
	in := map[string]string{"userId": "42", "expand": "history", "page": "1"}
	var first string
	for i := 0; i < 200; i++ {
		got := AppendInParameters(nil, in, "query")
		var names []string
		for _, p := range got {
			names = append(names, p.Name)
		}
		joined := names[0] + "," + names[1] + "," + names[2]
		if i == 0 {
			first = joined
			continue
		}
		if joined != first {
			t.Fatalf("run %d: order changed: %q vs %q", i, joined, first)
		}
	}
}

func TestExtractQueryParamsKeepsFirstValueAndSkipsEmptyKeys(t *testing.T) {
	params, err := ExtractQueryParams("https://example.com/users?page=1&page=2&expand=history&flag")
	if err != nil {
		t.Fatal(err)
	}
	if params["page"] != "1" {
		t.Fatalf("page = %q, want first value %q", params["page"], "1")
	}
	// A valueless flag (?flag) is a legitimate empty parameter: kept with an
	// empty example rather than dropped.
	if v, ok := params["flag"]; !ok || v != "" {
		t.Fatalf("flag = %q, %v; want an empty-value parameter", v, ok)
	}
	if _, ok := params[""]; ok {
		t.Fatal("an empty key leaked into the parameters")
	}
}
