package mocknoise

import (
	"crypto/hmac"
	"crypto/sha256"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestMatchMaskedValue_OrderAndSoundness(t *testing.T) {
	t.Run("step a: equal values match without masked flag even when unlisted", func(t *testing.T) {
		m := &models.Mock{Name: "plain"}
		res := MatchMaskedValue(m, "cmd.filter.status", "active", "active")
		if !res.Matched || res.Masked || res.UsedRemask || res.UsedFormFallback {
			t.Fatalf("unexpected result for equal values: %+v", res)
		}
	})

	t.Run("rule 2: unlisted field is NEVER excused even if value looks obfuscated", func(t *testing.T) {
		m := &models.Mock{
			Name: "unlisted",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIMetadataKey:       "v1:abc",
					PIIFieldsMetadataKey: "custom: email",
				},
			},
		}
		// projection.name is NOT listed -> must refuse even though "2" vs "1" shares form.
		res := MatchMaskedValue(m, "cmd.projection.name.$numberInt", "2", "1")
		if res.Matched || res.Masked {
			t.Fatalf("unlisted field must be refused, got %+v", res)
		}
		// "and more" must never act as a wildcard for arbitrary unlisted fields
		// (even on legacy recordings without Mock.Noise), and on modern
		// recordings (with Mock.Noise) even domain-shaped unlisted fields refuse.
		m.Spec.Metadata[PIIFieldsMetadataKey] = "custom: email, and more"
		res = MatchMaskedValue(m, "cmd.filter.order_id", "ORD-1001", "ORD-1002")
		if res.Matched || res.Masked {
			t.Fatalf("'and more' must not wildcard unlisted order_id, got %+v", res)
		}
		modern := &models.Mock{
			Name:  "modern-truncated",
			Noise: []string{"^other$"},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIMetadataKey:       "v1:abc",
					PIIFieldsMetadataKey: "custom: email, and more",
				},
			},
		}
		res = MatchMaskedValue(modern, "cmd.filter.cid", "jhmjmi.io", "keploy.io")
		if res.Matched || res.Masked {
			t.Fatalf("modern recording must not use legacy 'and more' fallback, got %+v", res)
		}
	})

	t.Run("step b: deterministic remasker matches exact same input and refuses any other input", func(t *testing.T) {
		key := []byte("0123456789abcdef0123456789abcdef")
		fake := func(in string) string {
			mac := hmac.New(sha256.New, key)
			mac.Write([]byte(in))
			sum := mac.Sum(nil)
			out := make([]byte, len(in))
			for i := 0; i < len(in); i++ {
				if in[i] >= 'a' && in[i] <= 'z' {
					out[i] = 'a' + sum[i%len(sum)]%26
				} else {
					out[i] = in[i]
				}
			}
			return string(out)
		}
		recorded := fake("alpha-cluster")
		m := &models.Mock{
			Name: "remask-mock",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIMetadataKey:       "v1:deadbeef",
					PIIFieldsMetadataKey: "custom: q.name",
				},
			},
		}
		mm := NewMaskedValueMatcherWithRemasker(m, func(_ *models.Mock, _, _, live string) (string, bool) {
			return fake(live), true
		})

		// Same real input -> re-masks to exact recorded value -> MATCH.
		okRes := mm.Match("docs.msgs.0.q.name", recorded, "alpha-cluster")
		if !okRes.Matched || !okRes.Masked || !okRes.UsedRemask || okRes.UsedFormFallback {
			t.Fatalf("same input must match via step b remask, got %+v", okRes)
		}

		// Different real input with IDENTICAL length and dash skeleton -> HARD REFUSAL (never falls back to step c!).
		badRes := mm.Match("docs.msgs.0.q.name", recorded, "bravo-cluster")
		if badRes.Matched || !badRes.Masked || !badRes.UsedRemask {
			t.Fatalf("different input must be refused by step b remask, got %+v", badRes)
		}
	})

	t.Run("step c: form-strict fallback when remask unavailable checks length, classes, separators, and TLD", func(t *testing.T) {
		m := &models.Mock{
			Name:  "form-mock",
			Noise: []string{"^jhmjmi\\.io$", "^kzqtig-xybg7-ar$"},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIMetadataKey:       "v1:deadbeef",
					PIIFieldsMetadataKey: "custom: projection.name, custom: q.name",
				},
			},
		}

		// Listed in Mock.Noise: domain TLD preserved -> matches same length + ".io".
		if res := MatchMaskedValue(m, "cmd.filter.cid", "jhmjmi.io", "keploy.io"); !res.Matched || !res.UsedFormFallback {
			t.Fatalf("same domain form should match via step c, got %+v", res)
		}
		// Wrong TLD -> refused.
		if res := MatchMaskedValue(m, "cmd.filter.cid", "jhmjmi.io", "keploy.co"); res.Matched {
			t.Fatalf("different TLD must refuse, got %+v", res)
		}
		// Wrong length -> refused.
		if res := MatchMaskedValue(m, "cmd.filter.cid", "jhmjmi.io", "other.io"); res.Matched {
			t.Fatalf("different length must refuse, got %+v", res)
		}
		// Listed in Mock.Noise: dash + digit skeleton preserved.
		if res := MatchMaskedValue(m, "docs.msgs.0.q.name", "kzqtig-xybg7-ar", "europe-west3-ag"); !res.Matched || !res.UsedFormFallback {
			t.Fatalf("same dash+digit skeleton should match, got %+v", res)
		}
		// Shifted dash or digit-vs-letter mismatch -> refused.
		if res := MatchMaskedValue(m, "docs.msgs.0.q.name", "kzqtig-xybg7-ar", "europ-ewest3-ag"); res.Matched {
			t.Fatalf("shifted dash must refuse, got %+v", res)
		}
		if res := MatchMaskedValue(m, "docs.msgs.0.q.name", "kzqtig-xybg7-ar", "europe-westa-ag"); res.Matched {
			t.Fatalf("digit replaced by letter must refuse, got %+v", res)
		}
		// Listed in keployPIIFields: projection.name.$numberInt "2" vs "1".
		if res := MatchMaskedValue(m, "cmd.projection.name.$numberInt", "2", "1"); !res.Matched || !res.UsedFormFallback {
			t.Fatalf("listed projection.name should match via step c, got %+v", res)
		}
		// Different digit count -> refused.
		if res := MatchMaskedValue(m, "cmd.projection.name.$numberInt", "2", "10"); res.Matched {
			t.Fatalf("different length number must refuse, got %+v", res)
		}
		// Kind-1 MongoDB sequence path "[].q.name" matches "docs.msgs.0.q.name"
		// and does not excuse unrelated fields.
		seqMock := &models.Mock{
			Name: "seq-form-mock",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIMetadataKey:       "v1:deadbeef",
					PIIFieldsMetadataKey: "custom: [].q.name, email: request.body.user.email",
				},
			},
		}
		if res := MatchMaskedValue(seqMock, "docs.msgs.0.q.name", "ab-cd-ef", "xy-zw-uv"); !res.Matched || !res.UsedFormFallback {
			t.Fatalf("[].q.name sequence path should match docs.msgs.0.q.name, got %+v", res)
		}
		if res := MatchMaskedValue(seqMock, "body.user.email", "jhmjmi@keploy.io", "priyaa@keploy.io"); !res.Matched || !res.UsedFormFallback {
			t.Fatalf("request.body.user.email should match same @domain, got %+v", res)
		}
		if res := MatchMaskedValue(seqMock, "body.user.email", "jhmjmi@keploy.io", "priyaa@google.io"); res.Matched {
			t.Fatalf("email with different @domain must be refused, got %+v", res)
		}
		if res := MatchMaskedValue(seqMock, "cmd.projection.name", "2", "1"); res.Matched {
			t.Fatalf("unlisted cmd.projection.name must refuse against [].q.name, got %+v", res)
		}
	})

	t.Run("protocol prefix mongo., bare-name control guard, dotted non-domain, unlisted remask, and legacy PII", func(t *testing.T) {
		t.Cleanup(func() {
			RegisterMaskedValueRemasker(nil)
			RegisterMaskedValueDetector(nil)
		})

		// 1. Real enterprise keployPIIFields includes protocol prefix ("mongo.filter.name").
		oldMongo := &models.Mock{
			Name: "old-mongo-pii",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIFieldsMetadataKey: "custom: mongo.filter.name,email: mongo.filter.email",
				},
			},
		}
		if res := MatchMaskedValue(oldMongo, "cmd.filter.name", "zhjpl.lsgdmd", "priya.sharma"); !res.Matched || !res.UsedFormFallback || res.Kind != "custom" {
			t.Fatalf("mongo.filter.name with dotted non-domain fake must match, got %+v", res)
		}
		if res := MatchMaskedValue(oldMongo, "cmd.filter.email", "jhmjmi@keploy.io", "priyaa@keploy.io"); !res.Matched || !res.UsedFormFallback || res.Kind != "email" {
			t.Fatalf("mongo.filter.email must match, got %+v", res)
		}

		// 2. keployPIIFields takes precedence over Mock.Noise so concrete kind is preserved.
		bothListed := &models.Mock{
			Name:  "both-listed",
			Noise: []string{"^jhmjmi@keploy\\.io$"},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIFieldsMetadataKey: "email: mongo.filter.email",
				},
			},
		}
		if res := MatchMaskedValue(bothListed, "cmd.filter.email", "jhmjmi@keploy.io", "priyaa@keploy.io"); !res.Matched || res.Kind != "email" {
			t.Fatalf("keployPIIFields must take precedence over Mock.Noise for kind, got %+v", res)
		}

		// 3. Bare "custom: name" (without PII stamp) must NOT excuse cmd.projection.name 2 vs 1.
		bareName := &models.Mock{
			Name: "bare-name",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIFieldsMetadataKey: "custom: name",
				},
			},
		}
		if res := MatchMaskedValue(bareName, "cmd.projection.name.$numberInt", "2", "1"); res.Matched {
			t.Fatalf("bare custom:name must not excuse projection.name without PII stamp, got %+v", res)
		}

		// 4. Unlisted repeatable remask (Ruling 1): exact match with NO notice, mismatch refused.
		ResetMaskedValueWorkCount()
		RegisterMaskedValueRemasker(func(_ *models.Mock, fieldPath, _ string, liveVal string) (string, bool) {
			if strings.HasSuffix(fieldPath, ".name") && liveVal == "prod-cluster" {
				return "xxxx-xxxxxxx", true
			}
			return "", false
		})
		unlistedMock := &models.Mock{Name: "unlisted-remask"}
		if res := MatchMaskedValue(unlistedMock, "docs.msgs.0.q.name", "xxxx-xxxxxxx", "prod-cluster"); !res.Matched || !res.UsedRemask || res.UsedFormFallback {
			t.Fatalf("unlisted repeatable remask equal must be exact match with no notice, got %+v", res)
		}
		if res := MatchMaskedValue(unlistedMock, "docs.msgs.0.q.name", "xxxx-xxxxxxx", "other-clustr"); res.Matched {
			t.Fatalf("unlisted non-matching value must be refused, got %+v", res)
		}
		if MaskedValueWorkCount() < 2 {
			t.Fatalf("expected work counter >= 2, got %d", MaskedValueWorkCount())
		}
		RegisterMaskedValueRemasker(nil)

		// 5. Legacy PII-stamped mock (carries truncated keployPIIFields without
		// Mock.Noise): mutated projection.name 2 vs 1 matches via form fallback,
		// while BOTH an unmasked mock AND a bare keployPII stamp (no
		// keployPIIFields, no Mock.Noise) refuse 2 vs 1 and refuse differing
		// customer IDs.
		legacyPII := &models.Mock{
			Name: "legacy-pii-stamped",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIMetadataKey:       "v1-stamp",
					PIIFieldsMetadataKey: "custom: mongo.filter.name, and more",
				},
			},
		}
		if res := MatchMaskedValue(legacyPII, "cmd.projection.name.$numberInt", "2", "1"); !res.Matched || !res.UsedFormFallback {
			t.Fatalf("legacy PII-stamped projection.name 2 vs 1 must match via form fallback, got %+v", res)
		}
		if res := MatchMaskedValue(legacyPII, "cmd.sort.name.$numberInt", "-2", "-1"); !res.Matched || !res.UsedFormFallback {
			t.Fatalf("legacy PII-stamped sort.name -2 vs -1 must match via form fallback, got %+v", res)
		}
		bareStamp := &models.Mock{
			Name: "bare-pii-stamp",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIMetadataKey: "v1:9f86d081884c7d65",
				},
			},
		}
		if IsLegacyMaskedRecording(bareStamp) {
			t.Fatal("bare keployPII stamp without keployPIIFields must not be treated as legacy masked")
		}
		if res := MatchMaskedValue(bareStamp, "cmd.projection.name.$numberInt", "2", "1"); res.Matched {
			t.Fatalf("bare keployPII stamp must refuse projection.name 2 vs 1, got %+v", res)
		}
		if res := MatchMaskedValue(bareStamp, "cmd.filter.customer_id", "1500001", "1500002"); res.Matched {
			t.Fatalf("bare keployPII stamp must refuse differing customer_id, got %+v", res)
		}
		// Modern recording with an answer-only mask and a registered detector
		// must still refuse differing unlisted clear-text fields.
		RegisterMaskedValueDetector(func(_ *models.Mock, fieldPath, _, _ string) (string, bool) {
			return "custom", true
		})
		answerMasked := &models.Mock{
			Name:  "modern-answer-masked",
			Noise: []string{"^zqxk@wmbp\\.com$"},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIMetadataKey:       "v1:9f86d081884c7d65",
					PIIFieldsMetadataKey: "email: mysql.email",
				},
			},
		}
		if res := MatchMaskedValue(answerMasked, "cmd.filter.customer_id", "1500001", "1500002"); res.Matched {
			t.Fatalf("modern recording with mask elsewhere must refuse unlisted customer_id, got %+v", res)
		}
		// Older recordings without Mock.Noise (keployRedaction: "v1" / "keyed-v1"
		// / "sealed-v1", legacy keployPII+keployPIIFields, keployPIIFields-only)
		// must continue allowing the registered detector as before; bare keployPII
		// and blanked stamps must still refuse.
		for _, oldCase := range []struct {
			name string
			meta map[string]string
			want bool
		}{
			{
				name: "keployRedaction v1 without Noise",
				meta: map[string]string{RedactionMetadataKey: "v1"},
				want: true,
			},
			{
				name: "keployRedaction keyed-v1 without Noise",
				meta: map[string]string{RedactionMetadataKey: "keyed-v1 kid-1"},
				want: true,
			},
			{
				name: "keployRedaction sealed-v1 without Noise",
				meta: map[string]string{RedactionMetadataKey: "sealed-v1"},
				want: true,
			},
			{
				name: "legacy keployPII with keployPIIFields and no Noise",
				meta: map[string]string{PIIMetadataKey: "v1:legacy", PIIFieldsMetadataKey: "email: body.email"},
				want: true,
			},
			{
				name: "keployPIIFields only without Noise",
				meta: map[string]string{PIIFieldsMetadataKey: "email: body.email"},
				want: true,
			},
			{
				name: "bare keployPII stamp refuses even with detector registered",
				meta: map[string]string{PIIMetadataKey: "v1:9f86d081884c7d65"},
				want: false,
			},
			{
				name: "blanked keployPII stamp refuses detector fallback",
				meta: map[string]string{PIIMetadataKey: PIIBlankedStamp},
				want: false,
			},
		} {
			mOld := &models.Mock{
				Name: oldCase.name,
				Spec: models.MockSpec{Metadata: oldCase.meta},
			}
			res := MatchMaskedValue(mOld, "body.secret_field", "zqxk@wmbp.com", "user@acme.com")
			if res.Matched != oldCase.want {
				t.Fatalf("%s: Matched = %v, want %v (res=%+v)", oldCase.name, res.Matched, oldCase.want, res)
			}
		}
		RegisterMaskedValueDetector(nil)
		unmasked := &models.Mock{Name: "plain-unmasked"}
		if res := MatchMaskedValue(unmasked, "cmd.projection.name.$numberInt", "2", "1"); res.Matched {
			t.Fatalf("unmasked mock must refuse projection.name 2 vs 1, got %+v", res)
		}

		// 6. Legacy truncated "and more" PII recording: masked domain (jhmjmi.io
		// vs keploy.io), base64 blob, composite idempotency key, and non-_id $oid
		// match via strict form fallback; mismatched TLD, plain lowercase enum
		// words ("active" vs "closed"), and filter._id.$oid are refused.
		legacyTrunc := &models.Mock{
			Name: "legacy-pii-truncated",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIMetadataKey:       "v1:legacy",
					PIIFieldsMetadataKey: "custom: mongo.filter.name, and more",
				},
			},
		}
		if !IsLegacyMaskedRecording(legacyTrunc) {
			t.Fatal("expected IsLegacyMaskedRecording=true for legacy PII mock without Mock.Noise")
		}
		modernPII := &models.Mock{
			Name:  "modern-pii",
			Noise: []string{"^jhmjmi\\.io$"},
			Spec: models.MockSpec{
				Metadata: map[string]string{PIIMetadataKey: "v1:modern"},
			},
		}
		if IsLegacyMaskedRecording(modernPII) {
			t.Fatal("expected IsLegacyMaskedRecording=false for modern PII mock carrying Mock.Noise")
		}
		if res := MatchMaskedValue(legacyTrunc, "cmd.filter.cid", "jhmjmi.io", "keploy.io"); !res.Matched || !res.UsedFormFallback {
			t.Fatalf("legacy truncated .io domain must match, got %+v", res)
		}
		if res := MatchMaskedValue(legacyTrunc, "cmd.filter.cid", "jhmjmi.io", "keploy.co"); res.Matched {
			t.Fatalf("legacy truncated mismatched TLD .io vs .co must refuse, got %+v", res)
		}
		if res := MatchMaskedValue(legacyTrunc, "cmd.filter.status", "active", "closed"); res.Matched {
			t.Fatalf("plain lowercase enum word active vs closed must refuse, got %+v", res)
		}
		if res := MatchMaskedValue(legacyTrunc, "cmd.update.$set.mark_id.$oid", "507f1f77bcf86cd799439011", "65a1b2c3d4e5f6a7b8c9d0e1"); !res.Matched || !res.UsedFormFallback {
			t.Fatalf("legacy non-_id mark_id.$oid must match, got %+v", res)
		}
		if res := MatchMaskedValue(legacyTrunc, "cmd.filter._id.$oid", "507f1f77bcf86cd799439011", "65a1b2c3d4e5f6a7b8c9d0e1"); res.Matched {
			t.Fatalf("legacy filter._id.$oid must NOT be excused, got %+v", res)
		}

		// 7. Masked map-key 1:1 pairing helper (SameMaskedMapKey):
		if !SameMaskedMapKey("yeo_ys", "app_id") {
			t.Fatal("expected yeo_ys <-> app_id to pair")
		}
		if !SameMaskedMapKey("jkyiikh_hj", "session_id") {
			t.Fatal("expected jkyiikh_hj <-> session_id to pair")
		}
		for _, pair := range [][2]string{
			{"yeo_ys", "app-id"},  // 1-byte separator change
			{"yeo_ys", "app_i1"},  // 1-byte char-class change
			{"yeo_ys", "app_ids"}, // 1-byte length change
			{"yeo_ys", "App_id"},  // 1-byte case change
			{"$set", "$inc"},      // operator key forbidden
			{"_id", "_ab"},        // reserved _id forbidden
			{"a", "b"},            // too short
		} {
			if SameMaskedMapKey(pair[0], pair[1]) {
				t.Fatalf("SameMaskedMapKey(%q, %q) = true, want false", pair[0], pair[1])
			}
		}
	})
}

func TestHasMaskedValues(t *testing.T) {
	cases := []struct {
		name       string
		mock       *models.Mock
		wantMasked bool
		wantProven bool
	}{
		{
			name:       "nil mock",
			mock:       nil,
			wantMasked: false,
			wantProven: false,
		},
		{
			name:       "plain unmasked mock",
			mock:       &models.Mock{Name: "plain"},
			wantMasked: false,
			wantProven: false,
		},
		{
			name: "bare keployPII stamp only",
			mock: &models.Mock{
				Name: "bare-pii-stamp",
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey: "v1:9f86d081884c7d65",
					},
				},
			},
			wantMasked: false,
			wantProven: false,
		},
		{
			name: "bare keployPII stamp with empty keployPIIFields and whitespace noise",
			mock: &models.Mock{
				Name:  "bare-pii-empty-fields",
				Noise: []string{"", "   "},
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:9f86d081884c7d65",
						PIIFieldsMetadataKey: " ,  , ",
						"keployPIIUnmasked":  "body.id",
					},
				},
			},
			wantMasked: false,
			wantProven: false,
		},
		{
			name: "non-empty Mock.Noise",
			mock: &models.Mock{
				Name:  "noise-only",
				Noise: []string{"^fake-secret$"},
			},
			wantMasked: true,
			wantProven: true,
		},
		{
			name: "bare keployPII stamp plus non-empty Mock.Noise",
			mock: &models.Mock{
				Name:  "pii-and-noise",
				Noise: []string{"^fake@example\\.com$"},
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey: "v1:9f86d081884c7d65",
					},
				},
			},
			wantMasked: true,
			wantProven: true,
		},
		{
			name: "keployPIIFields naming masked fields",
			mock: &models.Mock{
				Name: "pii-fields",
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:9f86d081884c7d65",
						PIIFieldsMetadataKey: "email: body.email",
					},
				},
			},
			wantMasked: true,
			wantProven: true,
		},
		{
			name: "keployPIIFields without keployPII stamp",
			mock: &models.Mock{
				Name: "pii-fields-only",
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIFieldsMetadataKey: "custom: mongo.filter.name, and more",
					},
				},
			},
			wantMasked: true,
			wantProven: true,
		},
		{
			name: "blanked PII stamp",
			mock: &models.Mock{
				Name: "blanked-pii",
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey: PIIBlankedStamp,
					},
				},
			},
			wantMasked: true,
			wantProven: true,
		},
		{
			name: "blanked PII stamp trimmed and case-insensitive",
			mock: &models.Mock{
				Name: "blanked-pii-upper",
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey: " BLANKED ",
					},
				},
			},
			wantMasked: true,
			wantProven: true,
		},
		{
			name: "redaction stamp keyed-v1 with kid",
			mock: &models.Mock{
				Name: "redaction-keyed",
				Spec: models.MockSpec{
					Metadata: map[string]string{
						RedactionMetadataKey: "keyed-v1 kid-123",
					},
				},
			},
			wantMasked: true,
			wantProven: true,
		},
		{
			name: "redaction stamp sealed-v1",
			mock: &models.Mock{
				Name: "redaction-sealed",
				Spec: models.MockSpec{
					Metadata: map[string]string{
						RedactionMetadataKey: "sealed-v1",
					},
				},
			},
			wantMasked: true,
			wantProven: true,
		},
		{
			name: "empty or none redaction stamp",
			mock: &models.Mock{
				Name: "redaction-none",
				Spec: models.MockSpec{
					Metadata: map[string]string{
						RedactionMetadataKey: "none",
					},
				},
			},
			wantMasked: false,
			wantProven: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := HasMaskedValues(tc.mock); got != tc.wantMasked {
				t.Fatalf("HasMaskedValues() = %v, want %v", got, tc.wantMasked)
			}
			if got := HasProvenMasks(tc.mock); got != tc.wantProven {
				t.Fatalf("HasProvenMasks() = %v, want %v", got, tc.wantProven)
			}
		})
	}
}
