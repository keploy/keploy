package integrations

import (
	"context"
	"fmt"
	"regexp"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

// TestWhoServe_R5_MaskedPlaceAlwaysFindsAndRefusalNeedsCertainty proves every
// rule (e) contract in both Form A (JSON) and Form B (Fields):
//   - A masked WHO place ALWAYS takes part in FINDING (literal equal = 1 load),
//     including recordings masked via keployPII+Mock.Noise without
//     keployPIIFields, plain Mock.Noise without PII metadata, echoed
//     DeliveredPIIMaskedFakes stand-ins, and active non-deterministic remaskers.
//   - Only REFUSING (Half 1 Query and OutOfWindow) requires certainty (an active
//     deterministic remasker or an unmasked place); non-refusal find keys never
//     trigger Half 1 refusal.
//   - Scale kit row: 30,000 masked recordings, 200 sequential reads one after
//     the other, 1 index build total, <= 1 load each.
func TestWhoServe_R5_MaskedPlaceAlwaysFindsAndRefusalNeedsCertainty(t *testing.T) {
	forms := []string{"json", "fields"}

	t.Run("RuleE_1_MaskedPlaceAlwaysFindsLiteralStandin_NoPIIFieldsAndNoiseOnly", func(t *testing.T) {
		for _, form := range forms {
			for _, tc := range []struct {
				name       string
				withPIIMet bool
			}{
				{name: "keployPII_without_keployPIIFields", withPIIMet: true},
				{name: "plain_mock_noise_without_pii_meta", withPIIMet: false},
			} {
				standinA := "zx85e8um-0540-4a11-8b22-000000000001@shop-mail.com"
				standinB := "zx85e8um-0540-4a11-8b22-000000000002@shop-mail.com"
				recA := makeDualRec("m-a", map[string]string{"email": standinA}, true)
				recB := makeDualRec("m-b", map[string]string{"email": standinB}, true)
				for _, pair := range []struct {
					r *whoServeMockRec
					v string
				}{{recA, standinA}, {recB, standinB}} {
					pair.r.mock.Noise = []string{"^" + regexp.QuoteMeta(pair.v) + "$"}
					if tc.withPIIMet {
						pair.r.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:hmac-sha256:k1"
						pair.r.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
					}
				}

				db := newWhoServeTestDB()
				ad := newWhoServeTestAdapter(models.HTTP, "POST:/r5-e1-"+tc.name+"-"+form, form, []*whoServeMockRec{recA, recB})
				setAdapterLive(ad, map[string]string{"email": standinB})
				res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
				if res.Outcome != WhoServeFallthrough {
					t.Fatalf("form=%s case=%s empty keployPIIFields or plain non-PII Mock.Noise is not a request PII mark and must fallthrough, got out=%+v",
						form, tc.name, res)
				}

				// Unrecorded live email without remasker MUST NOT refuse (neither
				// between tests nor inside an open test).
				adStranger := newWhoServeTestAdapter(models.HTTP, "POST:/r5-e1-"+tc.name+"-"+form, form, []*whoServeMockRec{recA, recB})
				setAdapterLive(adStranger, map[string]string{"email": "stranger@evil.test"})
				if resS := WhoServe(context.Background(), db, adStranger, WhoServeOptions{}); resS.Outcome != WhoServeFallthrough {
					t.Fatalf("form=%s case=%s between-tests unrecorded masked email without remasker must fallthrough, got %v",
						form, tc.name, resS.Outcome)
				}

				dbOpen := newWhoServeTestDB()
				dbOpen.inboundSet = newWhoServeInbound("stranger@evil.test")
				adOpen := newWhoServeTestAdapter(models.HTTP, "POST:/r5-e1-open-"+tc.name+"-"+form, form, []*whoServeMockRec{recA, recB})
				setAdapterLive(adOpen, map[string]string{"email": "stranger@evil.test"})
				if resO := WhoServe(context.Background(), dbOpen, adOpen, WhoServeOptions{}); resO.Outcome != WhoServeFallthrough {
					t.Fatalf("form=%s case=%s open-test unrecorded masked email without remasker must fallthrough, got %v",
						form, tc.name, resO.Outcome)
				}
			}
		}
	})

	t.Run("RuleE_2_EchoedLiveFakeAndNonDetRemaskerStillFindLiteralStandin", func(t *testing.T) {
		for _, form := range forms {
			standin := "zx85e8um-0540-4a11-8b22-000000000010@shop-mail.com"
			rec := makeDualRec("m-echo", map[string]string{"email": standin}, true)
			rec.mock.Noise = []string{"^" + regexp.QuoteMeta(standin) + "$"}
			rec.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:hmac-sha256:k2"
			rec.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
			rec.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"

			// 2a: DeliveredPIIMaskedFakes carries the echoed stand-in -> still
			// finds in 1 load when literally equal, never refuses an unrecorded fake.
			dbFake := newWhoServeTestDB()
			df := mocknoise.NewDeliveredFakes()
			df.AddLiteral(standin)
			df.AddLiteral("echo-unknown@shop-mail.com")
			dbFake.fakes = df
			adEcho := newWhoServeTestAdapter(models.HTTP, "POST:/r5-e2-fake-"+form, form, []*whoServeMockRec{rec})
			setAdapterLive(adEcho, map[string]string{"email": standin})
			if res := WhoServe(context.Background(), dbFake, adEcho, WhoServeOptions{}); res.Outcome != WhoServeServe || res.Chosen == nil || res.Chosen.Name != "m-echo" || adEcho.loadCalls.Load() != 1 {
				t.Fatalf("form=%s echoed literal stand-in must still find in 1 load, got out=%+v loads=%d",
					form, res, adEcho.loadCalls.Load())
			}
			adUnknownFake := newWhoServeTestAdapter(models.HTTP, "POST:/r5-e2-fake-"+form, form, []*whoServeMockRec{rec})
			setAdapterLive(adUnknownFake, map[string]string{"email": "echo-unknown@shop-mail.com"})
			if res := WhoServe(context.Background(), dbFake, adUnknownFake, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
				t.Fatalf("form=%s unrecorded echoed fake must fallthrough, got %v", form, res.Outcome)
			}

			// 2b: Active non-deterministic remasker returning ("", true) -> still
			// finds literal stand-in in 1 load, never refuses unrecorded value.
			dbND := newWhoServeTestDB()
			adND := newWhoServeTestAdapter(models.HTTP, "POST:/r5-e2-nondet-"+form, form, []*whoServeMockRec{rec})
			setAdapterLive(adND, map[string]string{"email": standin})
			nonDet := func(field, val string) (string, bool) { return "", true }
			if res := WhoServe(context.Background(), dbND, adND, WhoServeOptions{RemaskValue: nonDet}); res.Outcome != WhoServeServe || res.Chosen == nil || res.Chosen.Name != "m-echo" || adND.loadCalls.Load() != 1 {
				t.Fatalf("form=%s non-det remasker with literal stand-in must find in 1 load, got out=%+v loads=%d",
					form, res, adND.loadCalls.Load())
			}
			adNDStranger := newWhoServeTestAdapter(models.HTTP, "POST:/r5-e2-nondet-"+form, form, []*whoServeMockRec{rec})
			setAdapterLive(adNDStranger, map[string]string{"email": "stranger@evil.test"})
			if res := WhoServe(context.Background(), dbND, adNDStranger, WhoServeOptions{RemaskValue: nonDet}); res.Outcome != WhoServeFallthrough {
				t.Fatalf("form=%s non-det remasker with unrecorded email must fallthrough, got %v", form, res.Outcome)
			}
		}
	})

	t.Run("RuleE_3_Half1AndOutOfWindowNeverRefuseWithoutCertainty", func(t *testing.T) {
		for _, form := range forms {
			maskA := "zx85e8um-0540-4a11-8b22-000000000101@shop-mail.com"
			maskB := "zx85e8um-0540-4a11-8b22-000000000102@shop-mail.com"
			recA := makeDualRec("m-a", map[string]string{
				"customer_id": "cust-alpha-1",
				"email":       maskA,
			}, true)
			recB := makeDualRec("m-b", map[string]string{
				"customer_id": "cust-beta-2",
				"email":       maskB,
			}, true)
			for _, pair := range []struct {
				r *whoServeMockRec
				v string
			}{{recA, maskA}, {recB, maskB}} {
				pair.r.mock.Noise = []string{"^" + regexp.QuoteMeta(pair.v) + "$"}
				pair.r.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:hmac-sha256:k3"
				pair.r.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
				pair.r.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
			}

			// 3a: Between tests without remasker, neither unmarked customer_id
			// nor un-remasked email is refusal-eligible. Cross-pair
			// (cust-alpha-1, maskB) MUST NOT trigger Half 1 refusal.
			db := newWhoServeTestDB()
			adCross := newWhoServeTestAdapter(models.HTTP, "POST:/r5-e3-cross-"+form, form, []*whoServeMockRec{recA, recB})
			setAdapterLive(adCross, map[string]string{
				"customer_id": "cust-alpha-1",
				"email":       maskB,
			})
			if res := WhoServe(context.Background(), db, adCross, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
				t.Fatalf("form=%s cross-pair of non-refusal find keys must NOT refuse, got %v", form, res.Outcome)
			}

			// Matching pair (cust-alpha-1, maskA) serves m-a in 1 load.
			adMatch := newWhoServeTestAdapter(models.HTTP, "POST:/r5-e3-cross-"+form, form, []*whoServeMockRec{recA, recB})
			setAdapterLive(adMatch, map[string]string{
				"customer_id": "cust-alpha-1",
				"email":       maskA,
			})
			if res := WhoServe(context.Background(), db, adMatch, WhoServeOptions{}); res.Outcome != WhoServeServe || res.Chosen == nil || res.Chosen.Name != "m-a" || adMatch.loadCalls.Load() != 1 {
				t.Fatalf("form=%s matching pair must serve m-a in 1 load, got out=%+v loads=%d",
					form, res, adMatch.loadCalls.Load())
			}

			// 3b: OutOfWindow on a masked place without remasker MUST NOT refuse
			// (lacks certainty); WITH active remasker it DOES refuse in 1 load.
			adOOWNoRem := newWhoServeTestAdapter(models.HTTP, "POST:/r5-e3-cross-"+form, form, []*whoServeMockRec{recA, recB})
			adOOWNoRem.compareFn = func(*models.Mock) WhoCompareVerdict { return WhoCompareOutOfWindow }
			setAdapterLive(adOOWNoRem, map[string]string{"email": maskA})
			if res := WhoServe(context.Background(), db, adOOWNoRem, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
				t.Fatalf("form=%s OutOfWindow on masked place without remasker must fallthrough, got %v", form, res.Outcome)
			}

			adOOWWithRem := newWhoServeTestAdapter(models.HTTP, "POST:/r5-e3-cross-"+form, form, []*whoServeMockRec{recA, recB})
			adOOWWithRem.compareFn = func(*models.Mock) WhoCompareVerdict { return WhoCompareOutOfWindow }
			setAdapterLive(adOOWWithRem, map[string]string{"email": "alice@real.example"})
			remask := func(field, val string) (string, bool) {
				if val == "alice@real.example" {
					return maskA, true
				}
				return "zx-other-" + val, true
			}
			if res := WhoServe(context.Background(), db, adOOWWithRem, WhoServeOptions{RemaskValue: remask}); res.Outcome != WhoServeRefuse || adOOWWithRem.loadCalls.Load() != 1 {
				t.Fatalf("form=%s OutOfWindow on masked place WITH active remasker must refuse in 1 load, got out=%+v loads=%d",
					form, res, adOOWWithRem.loadCalls.Load())
			}
		}
	})

	// Scale kit row: 30,000 masked recordings, 200 sequential reads one after
	// the other between tests with RemaskValue == nil -> 1 index build total,
	// every read served right in <= 1 load, 0 extra walks on unrecorded reads.
	t.Run("RuleE_4_KitRow_30kMasked_200SequentialReads_AtMostOneLoadEach", func(t *testing.T) {
		const (
			totalRecs = 30000
			seqReads  = 200
		)
		for _, tc := range []struct {
			name        string
			form        string
			withPIIFlds bool
		}{
			{name: "json_with_pii_fields", form: "json", withPIIFlds: true},
			{name: "fields_with_pii_fields", form: "fields", withPIIFlds: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				recs := make([]*whoServeMockRec, totalRecs)
				for i := 0; i < totalRecs; i++ {
					standin := fmt.Sprintf("zx85e8um-%04d-4a11-8b22-%012d@shop-mail.com", i/1000, i)
					r := makeDualRec(fmt.Sprintf("vmail-rec-%05d", i), map[string]string{
						"email": standin,
					}, true)
					r.mock.Noise = []string{"^" + regexp.QuoteMeta(standin) + "$"}
					r.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:hmac-sha256:k30k"
					r.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
					if tc.withPIIFlds {
						r.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
					}
					recs[i] = r
				}

				db := newWhoServeTestDB()
				var builds atomic.Int64
				shape := "POST:/r5-kit-30k-" + tc.name
				totalLoads := int64(0)

				// 200 sequential reads one after the other across the 30,000 set.
				for i := 0; i < seqReads; i++ {
					idx := (i * 149) % totalRecs
					standin := fmt.Sprintf("zx85e8um-%04d-4a11-8b22-%012d@shop-mail.com", idx/1000, idx)
					wantName := fmt.Sprintf("vmail-rec-%05d", idx)
					ad := newWhoServeTestAdapter(models.HTTP, shape, tc.form, recs)
					ad.onStreamStart = func() { builds.Add(1) }
					setAdapterLive(ad, map[string]string{"email": standin})

					res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
					loads := ad.loadCalls.Load()
					totalLoads += loads
					if res.Outcome != WhoServeServe || res.Chosen == nil || res.Chosen.Name != wantName || loads > 1 || loads != 1 {
						t.Fatalf("read=%d (idx=%d) got out=%+v loads=%d, want Serve %s in 1 load",
							i, idx, res, loads, wantName)
					}
				}
				if builds.Load() != 1 {
					t.Fatalf("want exactly 1 index build across %d sequential reads, got %d", seqReads, builds.Load())
				}
				if totalLoads != seqReads {
					t.Fatalf("want exactly %d total loads across %d sequential reads, got %d", seqReads, seqReads, totalLoads)
				}

				// 10 unrecorded stranger reads without remasker: 0 extra builds,
				// 0 loads, no false refusal (WhoServeFallthrough).
				for i := 0; i < 10; i++ {
					ad := newWhoServeTestAdapter(models.HTTP, shape, tc.form, recs)
					ad.onStreamStart = func() { builds.Add(1) }
					setAdapterLive(ad, map[string]string{
						"email": fmt.Sprintf("unrecorded-%d@real.example", i),
					})
					res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
					if res.Outcome != WhoServeFallthrough || ad.loadCalls.Load() != 0 {
						t.Fatalf("unrecorded=%d without remasker must fallthrough in 0 loads, got out=%+v loads=%d",
							i, res, ad.loadCalls.Load())
					}
				}
				if builds.Load() != 1 {
					t.Fatalf("unrecorded reads triggered extra build: builds=%d", builds.Load())
				}
			})
		}
	})
}
