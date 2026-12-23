package learn

import (
	"testing"
	"time"
)

func TestBcryptHashClassifiedAsMintedToken(t *testing.T) {
	recHash := "$2y$10$N9qo8uLOickgx2ZMRZoMye.IjZAgcfl7p92ldGxad68LJZdL17lhWy"[:60]
	liveHash := "$2y$10$7EqJtq98hPqEX7fNZaFWoO/Hi5G4M9q6k8r5v3w2x1y0z9a8b7c6dE"[:60]
	if len(recHash) != 60 || len(liveHash) != 60 {
		t.Fatalf("fixture lengths = (%d, %d), want 60", len(recHash), len(liveHash))
	}

	if !randomToken(recHash, liveHash) {
		t.Fatalf("randomToken(%q, %q) = false, want true", recHash, liveHash)
	}

	// Negative cases: different cost/version prefix, short string, non-bcrypt.
	negatives := []struct {
		name      string
		rec, live string
	}{
		{"different_cost", "$2y$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy", "$2y$12$7EqJtq98hPqEX7fNZaFWoOHi5G4M9q6k8r5v3w2x1y0z9a8b7c6dE"},
		{"different_version", "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy", "$2b$10$7EqJtq98hPqEX7fNZaFWoOHi5G4M9q6k8r5v3w2x1y0z9a8b7c6dE"},
		{"wrong_length", "$2y$10$short", "$2y$10$other"},
		{"invalid_char", "$2y$10$N9qo8uLOickgx2ZMRZoMye!jZAgcfl7p92ldGxad68LJZdL17lhWy", "$2y$10$7EqJtq98hPqEX7fNZaFWoO!i5G4M9q6k8r5v3w2x1y0z9a8b7c6dE"},
		{"invalid_version", "$2z$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy", "$2z$10$7EqJtq98hPqEX7fNZaFWoOHi5G4M9q6k8r5v3w2x1y0z9a8b7c6dE"},
		{"non_bcrypt_with_dots", "foo.bar/baz.qux.1234567890abcdefghijklmnopqrstuvwxyz12345678", "abc.def/ghi.jkl.9876543210zyxwvutsrqponmlkjihgfedcba87654321"},
	}
	for _, tc := range negatives {
		t.Run(tc.name, func(t *testing.T) {
			if randomToken(tc.rec, tc.live) {
				t.Fatalf("randomToken(%q, %q) = true, want false", tc.rec, tc.live)
			}
		})
	}

	// End-to-end Decide: _hashed_password with differing '.' and '/' positions
	// is learned as OutcomeFresh, never refused as RefusalChangedShape.
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	const p = "body.documents[0]._hashed_password"
	decisions := Decide(Input{
		Mock:     "mock-22",
		At:       t0,
		Rec:      Shape{Leaves: map[string]Leaf{p: {Path: p, Type: String, Value: recHash}}},
		Live:     Shape{Leaves: map[string]Leaf{p: {Path: p, Type: String, Value: liveHash}}},
		Drift:    []string{p},
		TimeForm: true,
		PlaceOf:  func(l Leaf, _ bool) (string, bool) { return l.Path, true },
	})
	if len(decisions) != 1 {
		t.Fatalf("len(decisions) = %d, want 1: %+v", len(decisions), decisions)
	}
	if decisions[0].Outcome != OutcomeFresh || decisions[0].Refusal != nil {
		t.Fatalf("decision[0] = {Outcome:%v Refusal:%+v Line:%q}, want OutcomeFresh", decisions[0].Outcome, decisions[0].Refusal, decisions[0].Line)
	}
}
