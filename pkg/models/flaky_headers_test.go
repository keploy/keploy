package models

import (
	"slices"
	"strings"
	"testing"
)

func TestFlakyHeaders_ValueOnlySplitInvariants(t *testing.T) {
	allFlaky := make(map[string]struct{}, len(FlakyHeaders))
	for _, h := range FlakyHeaders {
		if h != strings.ToLower(h) {
			t.Errorf("FlakyHeaders entry %q must be lowercase", h)
		}
		allFlaky[h] = struct{}{}
	}

	// Pin the exact 14-name FlakyValueOnlyHeaders list as a literal so
	// accidentally moving any non-credential header (e.g. x-request-id,
	// x-slack-request-timestamp, webhook-id, x-amz-security-token) into
	// value-only noise fails immediately.
	wantValueOnly := []string{
		"authorization",
		"x-amz-credential",
		"x-amz-signature",
		"stripe-signature",
		"x-hub-signature-256",
		"x-hub-signature",
		"x-twilio-signature",
		"x-shopify-hmac-sha256",
		"x-slack-signature",
		"webhook-signature",
		"idempotency-key",
		"x-idempotency-key",
		"x-csrf-token",
		"x-xsrf-token",
	}
	if !slices.Equal(FlakyValueOnlyHeaders, wantValueOnly) {
		t.Fatalf("FlakyValueOnlyHeaders = %v, want exact 14-entry list %v", FlakyValueOnlyHeaders, wantValueOnly)
	}
	wantValueOnlySet := make(map[string]struct{}, len(wantValueOnly))
	for _, h := range wantValueOnly {
		if h != strings.ToLower(h) {
			t.Errorf("FlakyValueOnlyHeaders entry %q must be lowercase", h)
		}
		if _, ok := allFlaky[h]; !ok {
			t.Errorf("FlakyValueOnlyHeaders entry %q is not in FlakyHeaders", h)
		}
		wantValueOnlySet[h] = struct{}{}
	}

	// Every CredentialHeaders entry must be in FlakyValueOnlyHeaders.
	for _, h := range CredentialHeaders {
		if _, ok := wantValueOnlySet[h]; !ok {
			t.Errorf("CredentialHeaders entry %q must be in FlakyValueOnlyHeaders", h)
		}
	}

	// FlakyPresenceExcusedHeaderNoise and FlakyValueOnlyHeaderNoise must be
	// disjoint and partition FlakyHeaders: every non-credential entry in
	// FlakyHeaders (all 38 remaining names) must stay in
	// FlakyPresenceExcusedHeaderNoise.
	presence := FlakyPresenceExcusedHeaderNoise()
	valueOnly := FlakyValueOnlyHeaderNoise()
	for h := range valueOnly {
		if _, dup := presence[h]; dup {
			t.Errorf("%q appears in both FlakyPresenceExcusedHeaderNoise and FlakyValueOnlyHeaderNoise", h)
		}
	}
	if len(presence)+len(valueOnly) != len(allFlaky) {
		t.Errorf("partition mismatch: len(presence)=%d + len(valueOnly)=%d != len(FlakyHeaders)=%d",
			len(presence), len(valueOnly), len(allFlaky))
	}
	for h := range allFlaky {
		_, isValOnly := wantValueOnlySet[h]
		_, inP := presence[h]
		_, inV := valueOnly[h]
		if isValOnly {
			if inP || !inV {
				t.Errorf("value-only header %q: inPresence=%v inValueOnly=%v, want false/true", h, inP, inV)
			}
		} else {
			if !inP || inV {
				t.Errorf("non-credential flaky header %q: inPresence=%v inValueOnly=%v, want true/false", h, inP, inV)
			}
		}
	}

	// Proven presence-aware maps must be disjoint, exclude CredentialHeaders
	// and PayloadHashHeaders, and keep ProvenOnlyFlakyHeaders in
	// ProvenFlakyPresenceExcusedHeaderNoise.
	provenPresence := ProvenFlakyPresenceExcusedHeaderNoise()
	provenValueOnly := ProvenFlakyValueOnlyHeaderNoise()
	for h := range provenValueOnly {
		if _, dup := provenPresence[h]; dup {
			t.Errorf("%q appears in both ProvenFlakyPresenceExcusedHeaderNoise and ProvenFlakyValueOnlyHeaderNoise", h)
		}
	}
	for _, h := range CredentialHeaders {
		if _, ok := provenPresence[h]; ok {
			t.Errorf("CredentialHeaders entry %q must not be in ProvenFlakyPresenceExcusedHeaderNoise", h)
		}
		if _, ok := provenValueOnly[h]; ok {
			t.Errorf("CredentialHeaders entry %q must not be in ProvenFlakyValueOnlyHeaderNoise", h)
		}
	}
	for _, h := range PayloadHashHeaders {
		if _, ok := provenPresence[h]; ok {
			t.Errorf("PayloadHashHeaders entry %q must not be in ProvenFlakyPresenceExcusedHeaderNoise", h)
		}
		if _, ok := provenValueOnly[h]; ok {
			t.Errorf("PayloadHashHeaders entry %q must not be in ProvenFlakyValueOnlyHeaderNoise", h)
		}
	}
	for _, h := range ProvenOnlyFlakyHeaders {
		if _, ok := provenPresence[h]; !ok {
			t.Errorf("ProvenOnlyFlakyHeaders entry %q missing from ProvenFlakyPresenceExcusedHeaderNoise", h)
		}
	}

	// Backward-compatibility contract for external callers (keploy/integrations
	// HTTP/2 and gRPC exact serving):
	// - FlakyHeaderNoise() must continue to return every entry in FlakyHeaders.
	// - ProvenFlakyHeaderNoise() must continue to include all 9 non-credential
	//   signature headers (so rotated signatures on HTTP/2 and gRPC exact
	//   serving do not flake), exclude CredentialHeaders and PayloadHashHeaders,
	//   and include ProvenOnlyFlakyHeaders.
	legacyAll := FlakyHeaderNoise()
	if len(legacyAll) != len(allFlaky) {
		t.Errorf("FlakyHeaderNoise() len = %d, want %d (full legacy FlakyHeaders)", len(legacyAll), len(allFlaky))
	}
	for h := range allFlaky {
		if _, ok := legacyAll[h]; !ok {
			t.Errorf("legacy FlakyHeaderNoise() missing %q", h)
		}
	}
	legacyProven := ProvenFlakyHeaderNoise()
	wantLegacyProven := make(map[string]struct{}, len(allFlaky)+len(ProvenOnlyFlakyHeaders))
	for h := range allFlaky {
		wantLegacyProven[h] = struct{}{}
	}
	for _, h := range CredentialHeaders {
		delete(wantLegacyProven, h)
	}
	for _, h := range PayloadHashHeaders {
		delete(wantLegacyProven, h)
	}
	for _, h := range ProvenOnlyFlakyHeaders {
		wantLegacyProven[h] = struct{}{}
	}
	if len(legacyProven) != len(wantLegacyProven) {
		t.Errorf("legacy ProvenFlakyHeaderNoise() len = %d, want %d (exact FlakyHeaderNoise - Credential - PayloadHash + ProvenOnly)", len(legacyProven), len(wantLegacyProven))
	}
	for h := range wantLegacyProven {
		if _, ok := legacyProven[h]; !ok {
			t.Errorf("legacy ProvenFlakyHeaderNoise() missing expected entry %q", h)
		}
	}
	for h := range legacyProven {
		if _, ok := wantLegacyProven[h]; !ok {
			t.Errorf("legacy ProvenFlakyHeaderNoise() has unexpected extra entry %q", h)
		}
	}
	for _, h := range []string{
		"x-amz-credential",
		"x-amz-signature",
		"stripe-signature",
		"x-hub-signature-256",
		"x-hub-signature",
		"x-twilio-signature",
		"x-shopify-hmac-sha256",
		"x-slack-signature",
		"webhook-signature",
	} {
		if _, ok := legacyProven[h]; !ok {
			t.Errorf("legacy ProvenFlakyHeaderNoise() missing signature header %q required by HTTP/2 & gRPC exact serving", h)
		}
		if _, ok := provenValueOnly[h]; !ok {
			t.Errorf("ProvenFlakyValueOnlyHeaderNoise() missing signature header %q", h)
		}
	}

	// Ensure defensive fresh maps are returned each time.
	p1 := FlakyPresenceExcusedHeaderNoise()
	p1["custom"] = []string{}
	if _, leaked := FlakyPresenceExcusedHeaderNoise()["custom"]; leaked {
		t.Fatal("FlakyPresenceExcusedHeaderNoise returned a shared map")
	}
	pp1 := ProvenFlakyPresenceExcusedHeaderNoise()
	pp1["custom"] = []string{}
	if _, leaked := ProvenFlakyPresenceExcusedHeaderNoise()["custom"]; leaked {
		t.Fatal("ProvenFlakyPresenceExcusedHeaderNoise returned a shared map")
	}
	m1 := FlakyValueOnlyHeaderNoise()
	m1["custom"] = []string{}
	if _, leaked := FlakyValueOnlyHeaderNoise()["custom"]; leaked {
		t.Fatal("FlakyValueOnlyHeaderNoise returned a shared map")
	}
	pm1 := ProvenFlakyValueOnlyHeaderNoise()
	pm1["custom"] = []string{}
	if _, leaked := ProvenFlakyValueOnlyHeaderNoise()["custom"]; leaked {
		t.Fatal("ProvenFlakyValueOnlyHeaderNoise returned a shared map")
	}
}
