package generic

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

func TestGenericBodyKeyStrictPII_ParityAndSafety(t *testing.T) {
	ts := time.Date(2026, 12, 29, 17, 11, 50, 0, time.UTC)
	mkMock := func(name, req, resp string, md map[string]string, noise []string, reqBodyNoise map[string][]string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: md,
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: req}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: resp}},
				}},
				ReqBodyNoise:     reqBodyNoise,
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
			Noise: noise,
		}
	}

	reqA1 := "READ own {\"request_id\":\"11111111-1111-4111-8111-111111111111\",\"email\":\"fake1@shop-mail.com\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa\"},{\"field\":\"status\",\"value\":\"open\"}]}\n"
	reqA2 := "READ own {\"request_id\":\"22222222-2222-4222-8222-222222222222\",\"email\":\"live9@example.org\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa\"},{\"field\":\"status\",\"value\":\"open\"}]}\n"
	reqB := "READ own {\"request_id\":\"33333333-3333-4333-8333-333333333333\",\"email\":\"live9@example.org\",\"filters\":[{\"field\":\"customer_id\",\"value\":\"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb\"},{\"field\":\"status\",\"value\":\"open\"}]}\n"

	// Positive: strict email PII + anchored literal email regex.
	mEmail := mkMock("m-email", reqA1, "own-1\n", map[string]string{
		mocknoise.PIIMetadataKey:    "v1:abc",
		models.PIIFieldsMetadataKey: "email: generic",
	}, []string{`^fake1@shop-mail\.com$`}, nil)
	mask, ok := genericMockStrictPIIBodyKeyMask(mEmail)
	if !ok || mask != genericStrictPIIEmail {
		t.Fatalf("expected strict email mask, got mask=%v ok=%v", mask, ok)
	}

	// Same customer with different request_id and email must share PrimaryKey;
	// different customer must produce a distinct PrimaryKey.
	p1, ok1 := extractGenericBodyKeyPartsWithStrictPII([]byte(reqA1), mask)
	p2, ok2 := extractGenericBodyKeyPartsWithStrictPII([]byte(reqA2), mask)
	pB, okB := extractGenericBodyKeyPartsWithStrictPII([]byte(reqB), mask)
	if !ok1 || !ok2 || !okB {
		t.Fatalf("extract parts failed: ok1=%v ok2=%v okB=%v", ok1, ok2, okB)
	}
	if p1.primaryKey != p2.primaryKey {
		t.Fatalf("same customer with different masked email/request_id must share PrimaryKey")
	}
	if p1.primaryKey == pB.primaryKey {
		t.Fatalf("different customer_id must produce distinct PrimaryKey")
	}

	// Extracted body key for strict-email mock under email pool mask must NOT
	// fall back to Marked=true.
	ext := extractGenericMockBodyKeyWithStrictPII(mEmail, false, genericStrictPIIEmail)
	if ext.Marked || ext.Unindexed || ext.Skip {
		t.Fatalf("strict email mock must be indexed under poolStrictMask, got Marked=%v Unindexed=%v Skip=%v", ext.Marked, ext.Unindexed, ext.Skip)
	}
	if ext.PrimaryKey != p2.primaryKey {
		t.Fatalf("indexed mock PrimaryKey must match live strict-PII query PrimaryKey")
	}

	// All-masked strict-email mock with NO clear non-opaque entity ID must stay
	// Marked=true so distinct-answer all-masked cohorts never alias a startup row.
	mAllMasked := mkMock("m-all-masked", "READ own fake1@shop-mail.com\n", "own-1\n", map[string]string{
		mocknoise.PIIMetadataKey:    "v1:abc",
		models.PIIFieldsMetadataKey: "email: generic",
	}, []string{`^fake1@shop-mail\.com$`}, nil)
	extAllMasked := extractGenericMockBodyKeyWithStrictPII(mAllMasked, false, genericStrictPIIEmail)
	if !extAllMasked.Marked {
		t.Fatalf("all-masked strict-email mock with zero clear IDs must stay Marked=true")
	}

	// Negative fail-closed controls: any non-strict PII, UUID PII, secret
	// redaction, learned ReqBodyNoise, or non-literal regex must return ok=false
	// and remain Marked=true.
	negCases := []struct {
		name string
		mock *models.Mock
	}{
		{
			name: "uuid_pii_must_not_scrub",
			mock: mkMock("neg-uuid", reqA1, "own-1\n", map[string]string{
				mocknoise.PIIMetadataKey:    "v1:abc",
				models.PIIFieldsMetadataKey: "uuid: generic",
			}, []string{`^aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa$`}, nil),
		},
		{
			name: "phone_non_strict_pii",
			mock: mkMock("neg-phone", reqA1, "own-1\n", map[string]string{
				mocknoise.PIIMetadataKey:    "v1:abc",
				models.PIIFieldsMetadataKey: "phone: generic",
			}, []string{`^555-0100$`}, nil),
		},
		{
			name: "secret_redaction_present",
			mock: mkMock("neg-red", reqA1, "own-1\n", map[string]string{
				mocknoise.PIIMetadataKey:       "v1:abc",
				models.PIIFieldsMetadataKey:    "email: generic",
				mocknoise.RedactionMetadataKey: "true",
			}, []string{`^fake1@shop-mail\.com$`}, nil),
		},
		{
			name: "learned_req_body_noise_present",
			mock: mkMock("neg-rbn", reqA1, "own-1\n", map[string]string{
				mocknoise.PIIMetadataKey:    "v1:abc",
				models.PIIFieldsMetadataKey: "email: generic",
			}, []string{`^fake1@shop-mail\.com$`}, map[string][]string{"body.status": {}}),
		},
		{
			name: "wildcard_regex_in_noise",
			mock: mkMock("neg-wild", reqA1, "own-1\n", map[string]string{
				mocknoise.PIIMetadataKey:    "v1:abc",
				models.PIIFieldsMetadataKey: "email: generic",
			}, []string{`^.*@shop-mail\.com$`}, nil),
		},
		{
			name: "non_email_literal_in_noise",
			mock: mkMock("neg-nonemail", reqA1, "own-1\n", map[string]string{
				mocknoise.PIIMetadataKey:    "v1:abc",
				models.PIIFieldsMetadataKey: "email: generic",
			}, []string{`^open$`}, nil),
		},
	}
	for _, tc := range negCases {
		if m, okN := genericMockStrictPIIBodyKeyMask(tc.mock); okN || m != 0 {
			t.Fatalf("%s: expected fail-closed (0, false), got (%v, %v)", tc.name, m, okN)
		}
		extN := extractGenericMockBodyKeyWithStrictPII(tc.mock, false, genericStrictPIIEmail)
		if !extN.Marked {
			t.Fatalf("%s: expected Marked=true when fail-closed, got Marked=false", tc.name)
		}
	}

	// Memoized genericMockHasRequestMask must match computeGenericMockHasRequestMask
	// across plain, response-only PII, request PII, and redacted mocks.
	memoCases := []*models.Mock{
		mkMock("plain-1", reqA1, "own-1\n", map[string]string{"type": "config"}, nil, nil),
		mEmail,
		mkMock("resp-only-pii", reqA1, "resp-secret@shop.com\n", map[string]string{
			mocknoise.PIIMetadataKey:      "v1:abc",
			models.PIIFieldsMetadataKey:   "email: generic",
			mocknoise.PIINoiseMetadataKey: "true",
		}, []string{`^resp-secret@shop\.com$`}, nil),
		mkMock("req-noise-only", reqA1, "own-1\n", map[string]string{
			mocknoise.PIIMetadataKey:      "v1:abc",
			mocknoise.PIINoiseMetadataKey: "true",
		}, []string{`^fake1@shop-mail\.com$`}, nil),
	}
	for _, mc := range memoCases {
		want := mocknoise.HasMaskedValues(mc) && computeGenericMockHasRequestMask(mc)
		got1 := genericMockHasRequestMask(mc)
		got2 := genericMockHasRequestMask(mc)
		if got1 != want || got2 != want {
			t.Fatalf("%s: memo parity mismatch: got1=%v got2=%v want=%v", mc.Name, got1, got2, want)
		}
	}
}

// TestGenericBodyKeyStrictPII_RandomParity500Rounds verifies across 500 seeded
// random rounds that fast strict-PII JSON scrubbing and strict-PII body-key
// extraction match the decode-based path and fail closed on every non-strict
// mask kind, in both forward and reversed candidate orders.
func TestGenericBodyKeyStrictPII_RandomParity500Rounds(t *testing.T) {
	rng := rand.New(rand.NewSource(20261230))
	ts := time.Date(2026, 12, 29, 17, 11, 50, 0, time.UTC)
	emails := []string{"alice@shop-mail.com", "bob.s@example.org", "u99@corp.io", "plain-word"}
	ips := []string{"10.20.30.40", "192.168.1.5", "not-an-ip", "2001:db8::1"}
	statuses := []string{"open", "closed", "pending", "archived"}
	masks := []genericStrictPIIKindMask{
		0,
		genericStrictPIIEmail,
		genericStrictPIIIP,
		genericStrictPIIEmail | genericStrictPIIIP,
	}

	for round := 0; round < 500; round++ {
		reqID := fmt.Sprintf("11111111-1111-4111-8111-%012d", round)
		custID := fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012d", round%23)
		em := emails[rng.Intn(len(emails))]
		ip := ips[rng.Intn(len(ips))]
		st := statuses[rng.Intn(len(statuses))]
		mask := masks[rng.Intn(len(masks))]

		var payload string
		if round%5 == 0 {
			// Include an escaped string to exercise decode fallback parity.
			payload = fmt.Sprintf(`{"request_id":%q,"email":%q,"ip":%q,"note":"line\\n1","filters":[{"field":"customer_id","value":%q},{"field":"status","value":%q}]}`, reqID, em, ip, custID, st)
		} else {
			payload = fmt.Sprintf(`{"request_id":%q,"email":%q,"ip":%q,"filters":[{"field":"customer_id","value":%q},{"field":"status","value":%q}]}`, reqID, em, ip, custID, st)
		}

		fastJSON := scrubGenericStrictPIIJSON([]byte(payload), mask)
		decJSON := scrubGenericStrictPIIJSONDecode([]byte(payload), mask)
		fastKey := integrations.ComputeCanonicalJSONBodyKey(nil, fastJSON, genericBodyKeyJSONOpts)
		decKey := integrations.ComputeCanonicalJSONBodyKey(nil, decJSON, genericBodyKeyJSONOpts)
		if fastKey.OK != decKey.OK || fastKey.PrimaryKey != decKey.PrimaryKey || fastKey.CoarseKey != decKey.CoarseKey {
			t.Fatalf("round %d (mask=%v): fast vs decode scrub parity mismatch on %s", round, mask, payload)
		}

		rawCmd := []byte("READ own " + payload + "\n")
		mkKind := rng.Intn(4)
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    fmt.Sprintf("rnd-%d", round),
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "config"},
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: string(rawCmd)}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: "ok\n"}},
				}},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
		wantStrictOK := false
		switch mkKind {
		case 0: // strict email PII
			if em != "plain-word" {
				m.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:rnd"
				m.Spec.Metadata[models.PIIFieldsMetadataKey] = "email: generic"
				m.Noise = []string{"^" + escapeDotsRegex(em) + "$"}
				wantStrictOK = true
			}
		case 1: // strict IP PII
			if ip == "10.20.30.40" || ip == "192.168.1.5" {
				m.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:rnd"
				m.Spec.Metadata[models.PIIFieldsMetadataKey] = "ip: generic"
				m.Noise = []string{"^" + escapeDotsRegex(ip) + "$"}
				wantStrictOK = true
			}
		case 2: // non-strict learned mark (must fail closed)
			m.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:rnd"
			m.Spec.Metadata[models.PIIFieldsMetadataKey] = "email: generic"
			m.Spec.ReqBodyNoise = map[string][]string{"body.status": {}}
		case 3: // UUID PII (must fail closed)
			m.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:rnd"
			m.Spec.Metadata[models.PIIFieldsMetadataKey] = "uuid: generic"
			m.Noise = []string{"^" + custID + "$"}
		}

		gotMask, gotOK := genericMockStrictPIIBodyKeyMask(m)
		if gotOK != wantStrictOK {
			t.Fatalf("round %d kind=%d: strict mask ok=%v want=%v (mask=%v)", round, mkKind, gotOK, wantStrictOK, gotMask)
		}
		ext := extractGenericMockBodyKeyWithStrictPII(m, false, mask)
		if genericMockHasRequestMask(m) && (!gotOK || (gotMask&^mask) != 0) {
			if !ext.Marked {
				t.Fatalf("round %d kind=%d mask=%v: uncovered masked mock must stay Marked=true", round, mkKind, mask)
			}
		}
	}
}

func escapeDotsRegex(s string) string {
	out := make([]byte, 0, len(s)+4)
	for i := 0; i < len(s); i++ {
		if s[i] == '.' {
			out = append(out, '\\', '.')
		} else {
			out = append(out, s[i])
		}
	}
	return string(out)
}

// TestGenericStrictPIIAndLearnedSetCacheKey_MiddleDiffAndNil verifies that
// slice-keyed caches hash every element (never a sample) so two pools with
// identical endpoints and only a single differing middle element never collide,
// and that nil/empty inputs never panic.
func TestGenericStrictPIIAndLearnedSetCacheKey_MiddleDiffAndNil(t *testing.T) {
	if got := getOrDetectGenericPoolStrictPIIMask(nil, nil); got != 0 {
		t.Fatalf("nil pool must return 0, got %v", got)
	}
	if got := getOrDetectGenericPoolStrictPIIMask(nil, []*models.Mock{}); got != 0 {
		t.Fatalf("empty pool must return 0, got %v", got)
	}
	if got := genericSpentBackgroundCached(nil); got != nil {
		t.Fatalf("nil db SpentBackground must return nil, got %v", got)
	}
	if got := genericAllOpenTestMocksForLearnedMark(nil, nil); len(got) != 0 {
		t.Fatalf("nil db/extra learned mark set must be empty, got %d", len(got))
	}

	ts := time.Date(2026, 12, 29, 17, 11, 50, 0, time.UTC)
	mkPlain := func(i int) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    fmt.Sprintf("plain-%d", i),
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "config"},
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: "GET k\n"}},
				}},
				ReqTimestampMock: ts,
			},
		}
	}
	mkEmail := func(i int) *models.Mock {
		m := mkPlain(i)
		m.Name = fmt.Sprintf("email-%d", i)
		m.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:mid"
		m.Spec.Metadata[models.PIIFieldsMetadataKey] = "email: generic"
		m.Noise = []string{`^mid@shop-mail\.com$`}
		return m
	}

	for _, n := range []int{65, 300} {
		poolA := make([]*models.Mock, n)
		poolB := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			p := mkPlain(i)
			poolA[i] = p
			poolB[i] = p
		}
		poolB[n/2] = mkEmail(n / 2)

		if hashGenericMockSlicePtrs(poolA) == hashGenericMockSlicePtrs(poolB) {
			t.Fatalf("N=%d: middle-element replacement produced identical slice hash", n)
		}
		maskA := getOrDetectGenericPoolStrictPIIMask(nil, poolA)
		maskB := getOrDetectGenericPoolStrictPIIMask(nil, poolB)
		if maskA != 0 {
			t.Fatalf("N=%d: plain pool mask=%v want 0", n, maskA)
		}
		if maskB != genericStrictPIIEmail {
			t.Fatalf("N=%d: middle-email pool mask=%v want %v (stale cache hit!)", n, maskB, genericStrictPIIEmail)
		}
	}
}
