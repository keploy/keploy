package integrations

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

func TestExtractJSONWHOPlaces_5(t *testing.T) {
	hasMark := func(res JSONWHOExtractResult, mark string) bool {
		for _, m := range res.MarkedFields {
			if m == mark {
				return true
			}
		}
		return false
	}
	hasFieldKey := func(res JSONWHOExtractResult, field string) bool {
		for _, k := range res.Keys {
			if k.Field == field {
				return true
			}
		}
		return false
	}

	// S1 (mirror prior revision S1 = B1): >4096B oversized redacted placeholders
	// on non-WHO fields must NEVER be counted as placed (Complete=false).
	t.Run("S1_oversized_redacted_placeholders_fail_closed", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			val  string
		}{
			{"stars_5000", strings.Repeat("*", 5000)},
			{"x_5000", strings.Repeat("x", 5000)},
			{"hash_5000", strings.Repeat("#", 5000)},
			{"bearer_redacted_5000", "Bearer [REDACTED] " + strings.Repeat("a", 5000)},
			{"tail_redacted_secret_5000", strings.Repeat("a", 5000) + " REDACTED_SECRET"},
			{"keploy_redacted_5000", strings.Repeat("a", 5000) + " [KEPLOY-REDACTED:auth]"},
		} {
			body := fmt.Sprintf(`{"note":%q,"customer_id":"cust-1"}`, tc.val)
			res := ExtractJSONWHOPlaces([]byte(body), JSONWHOExtractOptions{PathPrefix: "body"})
			if res.Complete {
				t.Fatalf("S1 %s: >4096B redacted placeholder must fail closed (Complete=false), got %+v", tc.name, res)
			}
		}

		// Plain >4096B non-WHO non-redacted value still stays Complete=true.
		plainBody := fmt.Sprintf(`{"note":%q,"customer_id":"cust-1"}`, strings.Repeat("a", 5000))
		resPlain := ExtractJSONWHOPlaces([]byte(plainBody), JSONWHOExtractOptions{PathPrefix: "body"})
		if !resPlain.Complete || !hasFieldKey(resPlain, "body.customer_id") {
			t.Fatalf("S1 control: plain >4096B non-WHO text must remain Complete=true with cust-1, got %+v", resPlain)
		}
	})

	// S2 (mirror prior revision S2): authid.IsMasked & Keploy redaction markers must
	// NEVER be emitted as clear WHO keys; WHO fields are marked, unmarked non-WHO
	// fields fail closed (Complete=false), and IncludePlainNonWHO marks non-WHO.
	t.Run("S2_authid_and_keploy_redaction_markers_never_clear_keys", func(t *testing.T) {
		markers := []struct {
			name string
			val  string
		}{
			{"bearer_bracket_redacted", "Bearer [REDACTED]"},
			{"bearer_bracket_redacted_lower", "Bearer [redacted]"},
			{"redacted_secret", "REDACTED_SECRET"},
			{"redacted_secret_lower", "redacted_secret"},
			{"bearer_redacted_token", "Bearer REDACTED_abc123"},
			{"redacted_dash", "REDACTED-7"},
			{"sigv4_redacted", "AWS4-HMAC-SHA256 Credential=[REDACTED]/20261224/us-east-1/s3/aws4_request"},
			{"keploy_dash_redacted", "[KEPLOY-REDACTED:auth]"},
			{"bearer_stars", "Bearer ***"},
			{"masked_email_stars", "alice***@shop.test"},
			{"bearer_bracket_masked", "Bearer [MASKED]"},
			{"bearer_angle_masked", "Bearer <MASKED>"},
		}
		for _, tc := range markers {
			// WHO field: must be in MarkedFields and NEVER emitted as a clear key.
			whoBody := fmt.Sprintf(`{"email":%q,"customer_id":"cust-1"}`, tc.val)
			resWho := ExtractJSONWHOPlaces([]byte(whoBody), JSONWHOExtractOptions{PathPrefix: "body"})
			if !resWho.Complete || !hasMark(resWho, "body.email") || hasFieldKey(resWho, "body.email") {
				t.Fatalf("S2 WHO %s (%q): want Complete=true + body.email marked + never clear key, got %+v", tc.name, tc.val, resWho)
			}

			// Non-WHO field without IncludePlainNonWHO: must fail closed (Complete=false).
			plainBody := fmt.Sprintf(`{"note":%q,"customer_id":"cust-1"}`, tc.val)
			resPlain := ExtractJSONWHOPlaces([]byte(plainBody), JSONWHOExtractOptions{PathPrefix: "body"})
			if resPlain.Complete {
				t.Fatalf("S2 non-WHO %s (%q): unmarked redacted placeholder must fail closed (Complete=false), got %+v", tc.name, tc.val, resPlain)
			}

			// Non-WHO field WITH IncludePlainNonWHO: must mark body.note, never emit clear key.
			resInc := ExtractJSONWHOPlaces([]byte(plainBody), JSONWHOExtractOptions{
				PathPrefix:         "body",
				IncludePlainNonWHO: true,
			})
			if !resInc.Complete || !hasMark(resInc, "body.note") || hasFieldKey(resInc, "body.note") {
				t.Fatalf("S2 IncludePlainNonWHO %s (%q): want Complete=true + body.note marked + never clear key, got %+v", tc.name, tc.val, resInc)
			}
		}
	})
}

func TestExtractJSONWHOPlaces_R6Random10kWithOversizedAndAuthidPlaceholders(t *testing.T) {
	const seed int64 = 202612302138
	const totalBodies = 10000
	rng := rand.New(rand.NewSource(seed))
	placeholders := []string{
		"[REDACTED]",
		"KEPLOY_REDACTED",
		"[KEPLOY-REDACTED:session]",
		"Bearer [REDACTED]",
		"REDACTED_SECRET",
		"Bearer REDACTED_abc123",
		"REDACTED-7",
		"Bearer ***",
		"alice***@shop.test",
		"Bearer [MASKED]",
		strings.Repeat("*", 4500),
		strings.Repeat("x", 4500),
		"Bearer [REDACTED] " + strings.Repeat("a", 4500),
	}
	whoKeys := []string{"email", "customer_id", "phone", "tenant_id", "user_id"}
	plainKeys := []string{"note", "status", "region", "tag", "title"}
	normalVals := []string{"alice@shop.test", "cust-101", "ok", "eu-west", "acc-42"}

	var (
		completeCount   int
		incompleteCount int
		failCount       int
	)
	for i := 0; i < totalBodies; i++ {
		var parts []string
		used := make(map[string]bool, 6)
		var placeholderPaths []string
		includePlain := rng.Intn(3) == 0
		prefix := "body"
		if rng.Intn(4) == 0 {
			prefix = ""
		}

		nFields := 2 + rng.Intn(4)
		for f := 0; f < nFields; f++ {
			var k string
			if rng.Intn(2) == 0 {
				k = whoKeys[rng.Intn(len(whoKeys))]
			} else {
				k = plainKeys[rng.Intn(len(plainKeys))]
			}
			if used[k] {
				continue
			}
			used[k] = true
			lk := strings.ToLower(k)
			p := joinJSONWHOPath(prefix, lk)
			if rng.Intn(2) == 0 {
				ph := placeholders[rng.Intn(len(placeholders))]
				parts = append(parts, fmt.Sprintf("%q:%q", k, ph))
				placeholderPaths = append(placeholderPaths, p)
			} else {
				nv := normalVals[rng.Intn(len(normalVals))]
				parts = append(parts, fmt.Sprintf("%q:%q", k, nv))
			}
		}
		body := "{" + strings.Join(parts, ",") + "}"
		res := ExtractJSONWHOPlaces([]byte(body), JSONWHOExtractOptions{
			PathPrefix:         prefix,
			IncludePlainNonWHO: includePlain,
		})
		if !res.Complete {
			incompleteCount++
			continue
		}
		completeCount++
		markSet := make(map[string]struct{}, len(res.MarkedFields))
		for _, m := range res.MarkedFields {
			markSet[m] = struct{}{}
		}
		keyFields := make(map[string]struct{}, len(res.Keys))
		for _, k := range res.Keys {
			keyFields[k.Field] = struct{}{}
		}
		for _, pp := range placeholderPaths {
			if _, marked := markSet[pp]; !marked {
				failCount++
				if failCount <= 5 {
					t.Errorf("case %d: Complete=true dropped placeholder at %q without mark (marks=%v, keys=%v)", i, pp, res.MarkedFields, res.Keys)
				}
				break
			}
			if _, leaked := keyFields[pp]; leaked {
				failCount++
				if failCount <= 5 {
					t.Errorf("case %d: Complete=true emitted placeholder at %q as clear key (keys=%v)", i, pp, res.Keys)
				}
				break
			}
		}
	}
	if failCount > 0 {
		t.Fatalf("R6 random 10k failed: %d/%d cases leaked or dropped placeholder (complete=%d incomplete=%d)", failCount, totalBodies, completeCount, incompleteCount)
	}
	t.Logf("R6 random 10k PASS: %d/%d (complete=%d incomplete=%d)", totalBodies, totalBodies, completeCount, incompleteCount)
}
