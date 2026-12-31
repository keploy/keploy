package integrations

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

func TestExtractJSONWHOPlaces_4(t *testing.T) {
	hasMark := func(res JSONWHOExtractResult, mark string) bool {
		for _, m := range res.MarkedFields {
			if m == mark {
				return true
			}
		}
		return false
	}

	// S1a: Redacted placeholder inside MessageBody/raw_body/payloadData when not
	// explicitly marked must fail closed (Complete=false), never returning
	// Complete=true with empty MarkedFields.
	t.Run("S1a_redacted_inner_body_envelopes_fail_closed", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{"messagebody_redacted", `{"MessageBody":"[REDACTED]","customer_id":"cust-1"}`},
			{"raw_body_stars", `{"raw_body":"***","customer_id":"cust-1"}`},
			{"payloaddata_keploy_redacted", `{"payloadData":"KEPLOY_REDACTED","customer_id":"cust-1"}`},
		} {
			res := ExtractJSONWHOPlaces([]byte(tc.body), JSONWHOExtractOptions{PathPrefix: "body"})
			if res.Complete {
				t.Fatalf("S1a %s: redacted inner body must fail closed (Complete=false), got %+v", tc.name, res)
			}
		}
	})

	// S1b: PlaceMatcher-masked non-WHO leaf carrying a redacted placeholder must
	// still emit MarkedFields (never silently dropped by early redacted return).
	t.Run("S1b_place_matcher_masked_redacted_non_who_leaf_is_marked", func(t *testing.T) {
		mNoise := &models.Mock{
			Name:  "m-noise",
			Kind:  models.HTTP,
			Noise: []string{"^\\[REDACTED\\]$"},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployPII":       "v1:test",
					"keployPIIFields": "note: body.note",
					"keployPIINoise":  "1",
				},
			},
		}
		pm := mocknoise.NewRequestPlaceMatcher(mNoise)
		res := ExtractJSONWHOPlaces(
			[]byte(`{"note":"[REDACTED]","customer_id":"cust-1"}`),
			JSONWHOExtractOptions{
				PathPrefix:   "body",
				PlaceMatcher: pm,
			},
		)
		if !res.Complete || !hasMark(res, "body.note") {
			t.Fatalf("S1b: PlaceMatcher-masked redacted non-WHO leaf must be marked in MarkedFields, got %+v", res)
		}
	})

	// S1c: A redacted placeholder on ANY non-WHO leaf passed over without a mark
	// must NOT count as placed, so Complete stays false.
	t.Run("S1c_unmarked_non_who_placeholder_stays_incomplete", func(t *testing.T) {
		for _, body := range []string{
			`{"note":"[REDACTED]","customer_id":"cust-1"}`,
			`{"region":"KEPLOY_REDACTED","email":"alice@shop.test"}`,
			`{"tags":["ok","***"],"email":"alice@shop.test"}`,
		} {
			res := ExtractJSONWHOPlaces([]byte(body), JSONWHOExtractOptions{PathPrefix: "body"})
			if res.Complete {
				t.Fatalf("S1c: unmarked non-WHO placeholder in %s must stay Complete=false, got %+v", body, res)
			}
		}
	})
}

func TestExtractJSONWHOPlaces_R5Random10kWithPlaceholdersEverywhere(t *testing.T) {
	const seed int64 = 202612302111
	const totalBodies = 10000
	rng := rand.New(rand.NewSource(seed))
	placeholders := []string{"[REDACTED]", "KEPLOY_REDACTED", "***", "XXXX", "<REDACTED>"}
	whoKeys := []string{"email", "customer_id", "phone", "tenant_id", "user_id"}
	plainKeys := []string{"note", "status", "region", "tag", "title", "MessageBody", "raw_body", "payloadData"}
	normalVals := []string{"alice@shop.test", "cust-101", "ok", "eu-west", "acc-42", "2ef5acc8-0351-47b8-a812-b80ceb3a79c9"}

	var (
		completeCount   int
		incompleteCount int
		failCount       int
	)
	for i := 0; i < totalBodies; i++ {
		var parts []string
		used := make(map[string]bool, 6)
		// Track places where a redacted placeholder was injected.
		var placeholderPaths []string
		includePlain := rng.Intn(3) == 0
		prefix := "body"
		if rng.Intn(4) == 0 {
			prefix = ""
		}
		var explicitMarks map[string]struct{}
		if rng.Intn(3) == 0 {
			explicitMarks = map[string]struct{}{
				"body.note":  {},
				"body.email": {},
			}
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

			switch rng.Intn(5) {
			case 0:
				// Direct placeholder at this key (WHO, plain, or inner envelope).
				ph := placeholders[rng.Intn(len(placeholders))]
				parts = append(parts, fmt.Sprintf("%q:%q", k, ph))
				placeholderPaths = append(placeholderPaths, p)
			case 1:
				// Array containing a placeholder (except inner-body keys).
				if lk == "messagebody" || lk == "raw_body" || lk == "payloaddata" {
					ph := placeholders[rng.Intn(len(placeholders))]
					parts = append(parts, fmt.Sprintf("%q:%q", k, ph))
					placeholderPaths = append(placeholderPaths, p)
				} else {
					ph := placeholders[rng.Intn(len(placeholders))]
					nv := normalVals[rng.Intn(len(normalVals))]
					parts = append(parts, fmt.Sprintf("%q:[%q,%q]", k, nv, ph))
					placeholderPaths = append(placeholderPaths, p+"[]")
				}
			case 2:
				// Nested object with placeholder leaf (for non-envelope keys).
				if lk == "messagebody" || lk == "raw_body" || lk == "payloaddata" {
					ph := placeholders[rng.Intn(len(placeholders))]
					inner := fmt.Sprintf(`{"email":%q,"note":"ok"}`, ph)
					parts = append(parts, fmt.Sprintf("%q:%q", k, inner))
					placeholderPaths = append(placeholderPaths, joinJSONWHOPath(p, "email"))
				} else {
					subK := plainKeys[rng.Intn(5)]
					if rng.Intn(2) == 0 {
						subK = whoKeys[rng.Intn(len(whoKeys))]
					}
					ph := placeholders[rng.Intn(len(placeholders))]
					parts = append(parts, fmt.Sprintf("%q:{%q:%q}", k, subK, ph))
					placeholderPaths = append(placeholderPaths, joinJSONWHOPath(p, strings.ToLower(subK)))
				}
			default:
				if lk == "messagebody" || lk == "raw_body" || lk == "payloaddata" {
					parts = append(parts, fmt.Sprintf("%q:%q", k, `{"email":"alice@shop.test","customer_id":"cust-1"}`))
				} else {
					nv := normalVals[rng.Intn(len(normalVals))]
					parts = append(parts, fmt.Sprintf("%q:%q", k, nv))
				}
			}
		}
		body := []byte("{" + strings.Join(parts, ",") + "}")
		opts := JSONWHOExtractOptions{
			PathPrefix:         prefix,
			MarkedFields:       explicitMarks,
			IncludePlainNonWHO: includePlain,
		}
		res := ExtractJSONWHOPlaces(body, opts)
		if !res.Complete {
			incompleteCount++
			continue
		}
		completeCount++
		// Invariant: if Complete=true, EVERY injected redacted placeholder MUST
		// have a mark handed out in res.MarkedFields covering its path.
		for _, phPath := range placeholderPaths {
			covered := false
			for _, m := range res.MarkedFields {
				if m == phPath || mocknoise.MaybeSamePlace(m, phPath) {
					covered = true
					break
				}
			}
			if !covered {
				failCount++
				if failCount <= 8 {
					t.Errorf("seed=%d iter=%d: Complete=true dropped redacted placeholder at %q without handing out a mark (marks=%v keys=%v plainNonWHO=%v body=%s)",
						seed, i, phPath, res.MarkedFields, res.Keys, includePlain, string(body))
				}
			}
		}
	}
	t.Logf("seed=%d total=%d complete=%d incomplete=%d failures=%d", seed, totalBodies, completeCount, incompleteCount, failCount)
	if failCount > 0 {
		t.Fatalf("seed=%d: %d/%d bodies returned Complete=true while passing over a redacted placeholder without a mark", seed, failCount, totalBodies)
	}
	if completeCount == 0 || incompleteCount == 0 {
		t.Fatalf("seed=%d: degenerate distribution complete=%d incomplete=%d", seed, completeCount, incompleteCount)
	}
}
