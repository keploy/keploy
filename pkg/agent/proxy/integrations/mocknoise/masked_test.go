package mocknoise

import (
	"crypto/hmac"
	"crypto/sha256"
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
		// "and more" must never act as a wildcard.
		m.Spec.Metadata[PIIFieldsMetadataKey] = "custom: email, and more"
		res = MatchMaskedValue(m, "cmd.filter.cid", "jhmjmi.io", "keploy.io")
		if res.Matched || res.Masked {
			t.Fatalf("'and more' must not wildcard unlisted field, got %+v", res)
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
		if res := MatchMaskedValue(seqMock, "body.user.email", "jhmjmi@ekpq.io", "priyaa@acme.io"); !res.Matched || !res.UsedFormFallback {
			t.Fatalf("request.body.user.email should match body.user.email, got %+v", res)
		}
		if res := MatchMaskedValue(seqMock, "cmd.projection.name", "2", "1"); res.Matched {
			t.Fatalf("unlisted cmd.projection.name must refuse against [].q.name, got %+v", res)
		}
	})
}
