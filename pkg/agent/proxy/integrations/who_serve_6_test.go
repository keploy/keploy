package integrations

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

// TestWhoServe_R6_PlaceKindSeparationAndStandinMix proves the three
// blocking contracts for R6 across both Form A (JSON) and Form B (Fields):
//  1. A non-PII Mock.Noise-masked sibling WHO place on a keployPII recording
//     is never promoted into RecorderPIIFields and never triggers false
//     WhoServeRefuse between tests.
//  2. A plain non-PII Mock.Noise-masked WHO place (no keployPII metadata) is
//     classified as marked/noise rather than personal-data masked stand-in: it
//     never triggers false WhoServeRefuse under an active RemaskValue, and a
//     regex Mock.Noise candidate is never hidden behind a later exact candidate
//     by NarrowByWho.
//  3. A shape mixing differing keployPIIFields metadata or mixing clear and
//     masked recordings never returns a partial or leaking StandinMetaMock.
func TestWhoServe_R6_PlaceKindSeparationAndStandinMix(t *testing.T) {
	forms := []string{"json", "fields"}

	t.Run("S1_NonPIINoiseSiblingOnPIIRecordingNeverPromotedToRecorderPII", func(t *testing.T) {
		for _, form := range forms {
			form := form
			t.Run("form="+form, func(t *testing.T) {
				standinEmail := "zx85e8um-0540-4a11-8b22-000000000021@shop-mail.com"
				rec := makeDualRec("m-pii-sibling", map[string]string{
					"email":      standinEmail,
					"session_id": "sess-recorded-1",
				}, true)
				rec.mock.Noise = []string{
					"^" + regexp.QuoteMeta(standinEmail) + "$",
					"^" + regexp.QuoteMeta("sess-recorded-1") + "$",
				}
				// Recorder declared ONLY email in keployPIIFields; session_id is a
				// non-PII Mock.Noise-masked sibling WHO place.
				rec.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:hmac-sha256:k-s1"
				rec.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
				rec.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"

				db := newWhoServeTestDB()
				ad := newWhoServeTestAdapter(models.HTTP, "POST:/r6-s1-sibling-"+form, form, []*whoServeMockRec{rec})
				setAdapterLive(ad, map[string]string{
					"email":      standinEmail,
					"session_id": "sess-live-different",
				})
				remask := func(field, val string) (string, bool) {
					if val == standinEmail {
						return standinEmail, true
					}
					return "zx-other-" + val, true
				}
				res := WhoServe(context.Background(), db, ad, WhoServeOptions{RemaskValue: remask})
				if res.Outcome == WhoServeRefuse {
					t.Fatalf("form=%s non-PII Mock.Noise sibling session_id (absent from keployPIIFields) must NOT trigger WhoServeRefuse, got %+v", form, res)
				}
			})
		}
	})

	t.Run("S2a_PlainMockNoiseWHO_NoPIIMeta_NeverRefusesUnderRemaskValue", func(t *testing.T) {
		for _, form := range forms {
			form := form
			t.Run("form="+form, func(t *testing.T) {
				rec := makeDualRec("m-noise-only", map[string]string{
					"email": "alice@shop.test",
				}, true)
				// Plain Mock.Noise only: no keployPII / keployPIIFields / keployPIINoise metadata.
				rec.mock.Noise = []string{"^" + regexp.QuoteMeta("alice@shop.test") + "$"}

				dbOpen := newWhoServeTestDB()
				dbOpen.inboundSet = newWhoServeInbound("bob@shop.test")
				ad := newWhoServeTestAdapter(models.HTTP, "POST:/r6-s2a-noise-"+form, form, []*whoServeMockRec{rec})
				setAdapterLive(ad, map[string]string{
					"email": "bob@shop.test",
				})
				remask := func(field, val string) (string, bool) {
					return "fake-" + val, true
				}
				res := WhoServe(context.Background(), dbOpen, ad, WhoServeOptions{RemaskValue: remask})
				if res.Outcome == WhoServeRefuse {
					t.Fatalf("form=%s plain non-PII Mock.Noise WHO place must NOT be refused under RemaskValue, got %+v", form, res)
				}
			})
		}
	})

	t.Run("S2b_PlainRegexMockNoiseWHO_NeverHiddenBehindLaterExactCandidate", func(t *testing.T) {
		for _, form := range forms {
			form := form
			t.Run("form="+form, func(t *testing.T) {
				// Earlier recording m-1 masks email via plain non-PII regex Mock.Noise
				// matching both user-1@shop.test and user-2@shop.test.
				rec1 := makeDualRec("m-regex-earlier", map[string]string{
					"email": "user-1@shop.test",
				}, true)
				rec1.mock.Noise = []string{`^user-[0-9]+@shop\.test$`}

				// Later recording m-2 carries literal user-2@shop.test with no noise.
				rec2 := makeDualRec("m-exact-later", map[string]string{
					"email": "user-2@shop.test",
				}, true)

				db := newWhoServeTestDB()
				ad := newWhoServeTestAdapter(models.HTTP, "POST:/r6-s2b-regex-"+form, form, []*whoServeMockRec{rec1, rec2})
				setAdapterLive(ad, map[string]string{
					"email": "user-2@shop.test",
				})
				res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
				if res.Outcome == WhoServeRefuse {
					t.Fatalf("form=%s regex Mock.Noise candidate must not trigger refusal, got %+v", form, res)
				}
				if res.Outcome == WhoServeServe && res.Chosen != nil && res.Chosen.Name == "m-exact-later" {
					t.Fatalf("form=%s NarrowByWho omitted earlier regex Mock.Noise candidate m-regex-earlier and served later m-exact-later directly", form)
				}
			})
		}
	})

	t.Run("S3a_DifferingStandinPIIFieldsNotSilentlyDropped", func(t *testing.T) {
		for _, form := range forms {
			form := form
			t.Run("form="+form, func(t *testing.T) {
				rec1 := makeDualRec("m-fields-email-only", map[string]string{
					"email": "zx85e8um-0540-4a11-8b22-000000000031@shop-mail.com",
					"phone": "+1-555-0101",
				}, true)
				rec1.mock.Noise = []string{"^" + regexp.QuoteMeta("zx85e8um-0540-4a11-8b22-000000000031@shop-mail.com") + "$"}
				rec1.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:hmac-sha256:k-s3a"
				rec1.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
				rec1.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"

				rec2 := makeDualRec("m-fields-email-and-phone", map[string]string{
					"email": "zx85e8um-0540-4a11-8b22-000000000032@shop-mail.com",
					"phone": "+1-555-0199",
				}, true)
				rec2.mock.Noise = []string{
					"^" + regexp.QuoteMeta("zx85e8um-0540-4a11-8b22-000000000032@shop-mail.com") + "$",
					"^" + regexp.QuoteMeta("+1-555-0199") + "$",
				}
				rec2.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:hmac-sha256:k-s3a"
				rec2.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email, phone: body.phone"
				rec2.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"

				db := newWhoServeTestDB()
				ad := newWhoServeTestAdapter(models.HTTP, "POST:/r6-s3a-fields-"+form, form, []*whoServeMockRec{rec1, rec2})
				cfg := ShapeRefusalConfig{
					Kind:  models.HTTP,
					Shape: "POST:/r6-s3a-fields-" + form,
					Stream: func(bctx context.Context, visit func(*models.Mock) bool) error {
						_, err := ad.StreamShape(bctx, visit)
						return err
					},
					Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
						return extractWhoServeMockFacts(m, ad, WhoServeOptions{})
					},
				}
				buildRes := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
				if buildRes.Err != nil || buildRes.Index == nil {
					t.Fatalf("form=%s build index failed: %+v", form, buildRes)
				}
				if sm := buildRes.Index.StandinMetaMock(); sm != nil {
					fields := sm.Spec.Metadata[mocknoise.PIIFieldsMetadataKey]
					if !strings.Contains(fields, "phone") {
						t.Fatalf("form=%s StandinMetaMock silently dropped differing PIIFields from second recording: got %q", form, fields)
					}
				}
			})
		}
	})

	t.Run("S3b_MixedClearAndMaskedRecordingsNeverReturnNonNilStandinMetaMock", func(t *testing.T) {
		for _, form := range forms {
			form := form
			t.Run("form="+form, func(t *testing.T) {
				recMasked := makeDualRec("m-masked", map[string]string{
					"email": "zx85e8um-0540-4a11-8b22-000000000041@shop-mail.com",
				}, true)
				recMasked.mock.Noise = []string{"^" + regexp.QuoteMeta("zx85e8um-0540-4a11-8b22-000000000041@shop-mail.com") + "$"}
				recMasked.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:hmac-sha256:k-s3b"
				recMasked.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
				recMasked.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"

				recClear := makeDualRec("m-clear", map[string]string{
					"email": "clear-customer@shop.test",
				}, true)

				db := newWhoServeTestDB()
				ad := newWhoServeTestAdapter(models.HTTP, "POST:/r6-s3b-mix-"+form, form, []*whoServeMockRec{recMasked, recClear})
				cfg := ShapeRefusalConfig{
					Kind:  models.HTTP,
					Shape: "POST:/r6-s3b-mix-" + form,
					Stream: func(bctx context.Context, visit func(*models.Mock) bool) error {
						_, err := ad.StreamShape(bctx, visit)
						return err
					},
					Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
						return extractWhoServeMockFacts(m, ad, WhoServeOptions{})
					},
				}
				buildRes := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
				if buildRes.Err != nil || buildRes.Index == nil {
					t.Fatalf("form=%s build index failed: %+v", form, buildRes)
				}
				if sm := buildRes.Index.StandinMetaMock(); sm != nil {
					t.Fatalf("form=%s mixed clear+masked shape must return nil StandinMetaMock, got %+v", form, sm.Spec.Metadata)
				}
			})
		}
	})
}
