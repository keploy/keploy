package variables

import "testing"

func TestUUIDStepParseDecodeReplaceAndOverlaps(t *testing.T) {
	const (
		u1 = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
		u2 = "1b4e28ba-2fa1-11d2-883f-0016d3cca427"
		u3 = "aaaa1111-2222-3333-4444-555555555555"
	)

	addr, err := ParseAddress("body.data.name|uuid.0")
	if err != nil {
		t.Fatalf("ParseAddress(body.data.name|uuid.0): %v", err)
	}
	if addr.String() != "body.data.name|uuid.0" || addr.Word != -1 || len(addr.Steps) != 1 || addr.Steps[0] != UUID(0) {
		t.Fatalf("parsed = %+v (string=%q)", addr, addr.String())
	}

	leaf := "ci-api-" + u1 + "-a1b2c3d4"
	if got, ok := addr.WordOf(leaf); !ok || got != u1 {
		t.Fatalf("WordOf(%q) = (%q, %v); want (%q, true)", leaf, got, ok, u1)
	}
	replaced, ok := addr.ReplaceWord(leaf, u2)
	if !ok || replaced != "ci-api-"+u2+"-a1b2c3d4" {
		t.Fatalf("ReplaceWord = (%q, %v); want (%q, true)", replaced, ok, "ci-api-"+u2+"-a1b2c3d4")
	}

	// Fail closed if replacement is not a hyphenated UUID, has trailing text/UUIDs,
	// or glues adjacent word bytes.
	for _, bad := range []string{"not-a-uuid", u2 + "-extra", u2 + "-" + u3, "a" + u2, u2 + "z"} {
		if out, ok := addr.ReplaceWord(leaf, bad); ok {
			t.Fatalf("ReplaceWord accepted invalid value %q -> %q", bad, out)
		}
	}

	// Negative parseAddress rows and out-of-range uuid index.
	for _, badAddr := range []string{
		"body.x|uuid.",
		"body.x|uuid.x",
		"body.x|uuid.01",
		"body.x|uuid.-1",
		"body.x|uuid.+1",
	} {
		if a, err := parseAddress(badAddr); err == nil {
			t.Fatalf("parseAddress(%q) unexpectedly succeeded: %+v", badAddr, a)
		}
	}
	oor, err := ParseAddress("body.data.name|uuid.9")
	if err != nil {
		t.Fatalf("ParseAddress(|uuid.9): %v", err)
	}
	if got, ok := oor.WordOf(leaf); ok {
		t.Fatalf("out-of-range uuid.9 unexpectedly matched %q", got)
	}

	// Glued mid-word without non-word boundary is not matched.
	if got, ok := addr.WordOf("app" + u1); ok {
		t.Fatalf("WordOf matched mid-word glued UUID: %q", got)
	}
	if got, ok := addr.WordOf(u1 + "tail"); ok {
		t.Fatalf("WordOf matched mid-word trailing UUID: %q", got)
	}

	// A uuid step does not overlap a word before it and overlaps a word inside it;
	// PutWords commutes for two distinct uuid spans in one leaf.
	a0, _ := ParseAddress("body.pair|uuid.0")
	a1, _ := ParseAddress("body.pair|uuid.1")
	pair := "src-" + u1 + ":dst-" + u2
	if a0.Overlaps(Address{Word: 0}, pair) {
		t.Fatalf("uuid.0 unexpectedly overlaps preceding word 0 in %q", pair)
	}
	if !a0.Overlaps(Address{Word: 1}, pair) {
		t.Fatalf("uuid.0 should overlap word 1 inside it in %q", pair)
	}
	out, i, j, ok := PutWords(pair, []WordPut{
		{At: a0, From: u1, To: u3},
		{At: a1, From: u2, To: u1},
	})
	if !ok || out != "src-"+u3+":dst-"+u1 {
		t.Fatalf("PutWords = (%q, %d, %d, %v); want (%q, -1, -1, true)", out, i, j, ok, "src-"+u3+":dst-"+u1)
	}

	// Percent-encoded leaf with |pct|uuid.0 preserves surrounding escapes.
	pctAddr, err := ParseAddress("url.query.prefix|pct|uuid.0")
	if err != nil {
		t.Fatalf("ParseAddress(|pct|uuid.0): %v", err)
	}
	pctLeaf := "keploy.io%2Fci-api-" + u1 + "-a1b2c3d4%2F"
	if got, ok := pctAddr.WordOf(pctLeaf); !ok || got != u1 {
		t.Fatalf("pct WordOf = (%q, %v); want (%q, true)", got, ok, u1)
	}
	if got, ok := pctAddr.ReplaceWord(pctLeaf, u2); !ok || got != "keploy.io%2Fci-api-"+u2+"-a1b2c3d4%2F" {
		t.Fatalf("pct ReplaceWord = (%q, %v); want exact preserved escapes", got, ok)
	}
}
