package integrations

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

// TestWhoServe_RequestPIIMarkOnlyAndS2_StandinMemoryBudget proves:
//   - S1: A WHO place counts as PII-masked stand-in ONLY when the recorder
//     marked THIS field on the request side with a valid non-"none" keployPII
//     stamp and matching request keployPIIFields entry. Response-only
//     keployPIIFields, empty keployPIIFields, bare keployPII + keployRedaction,
//     and keployPII="none" NEVER classify Mock.Noise WHO places as PII stand-ins.
//   - S2: Any stand-in sample mock retained by ShapeRefusalIndex counts toward
//     shapeScanStore's 16 MiB cap (DefaultShapeScanMaxTotalBytes), using real
//     serialized byte length when StoredSize() == 0, and oversize mocks
//     (in-memory 20 MiB or disk-backed 3.9 MiB) are never retained untracked.
func TestWhoServe_RequestPIIMarkOnlyAndS2_StandinMemoryBudget(t *testing.T) {
	forms := []string{"json", "fields"}

	t.Run("S1a_ResponseOnlyPIIFields_NonPIINoiseSiblingNeverRefuses", func(t *testing.T) {
		for _, form := range forms {
			t.Run("form="+form, func(t *testing.T) {
				rec := makeDualRec("m-resp-pii", map[string]string{
					"session_id": "sess-rec-1",
				}, true)
				rec.mock.Noise = []string{"^sess-rec-1$"}
				rec.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:hmac-sha256:k1"
				rec.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: response.body.email"
				rec.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"

				db := newWhoServeTestDB()
				db.mockReplay = true
				ad := newWhoServeTestAdapter(models.HTTP, "POST:/r7-s1a-"+form, form, []*whoServeMockRec{rec})
				setAdapterLive(ad, map[string]string{"session_id": "sess-live-2"})
				remask := func(field, val string) (string, bool) {
					return "fake-" + val, true
				}
				res := WhoServe(context.Background(), db, ad, WhoServeOptions{RemaskValue: remask})
				if res.Outcome == WhoServeRefuse {
					t.Fatalf("form=%s response-only keployPIIFields + Mock.Noise WHO sibling must NOT false-refuse, got %+v", form, res)
				}
				if res.Outcome != WhoServeFallthrough {
					t.Fatalf("form=%s expected WhoServeFallthrough, got %+v", form, res)
				}
			})
		}
	})

	t.Run("S1b_BarePIIPlusRedactionOrRespOnly_RegexNoiseNeverHiddenBehindExact", func(t *testing.T) {
		for _, form := range forms {
			for _, tc := range []struct {
				name string
				meta map[string]string
			}{
				{
					name: "bare_pii_plus_redaction",
					meta: map[string]string{
						mocknoise.PIIMetadataKey:       "v1:mac1",
						mocknoise.RedactionMetadataKey: "v1:r1",
						mocknoise.PIINoiseMetadataKey:  "1",
					},
				},
				{
					name: "response_only_pii_fields",
					meta: map[string]string{
						mocknoise.PIIMetadataKey:       "v1:mac1",
						mocknoise.PIIFieldsMetadataKey: "email: response.body.email",
						mocknoise.PIINoiseMetadataKey:  "1",
					},
				},
				{
					name: "pii_stamp_none",
					meta: map[string]string{
						mocknoise.PIIMetadataKey:      "none",
						mocknoise.PIINoiseMetadataKey: "1",
					},
				},
				{
					name: "empty_pii_fields_list",
					meta: map[string]string{
						mocknoise.PIIMetadataKey:      "v1:mac1",
						mocknoise.PIINoiseMetadataKey: "1",
					},
				},
			} {
				t.Run(tc.name+"/form="+form, func(t *testing.T) {
					rec1 := makeDualRec("m-regex-1", map[string]string{"email": "user-1@shop.test"}, true)
					rec1.mock.Noise = []string{`^user-[0-9]+@shop\.test$`}
					for k, v := range tc.meta {
						rec1.mock.Spec.Metadata[k] = v
					}
					rec2 := makeDualRec("m-exact-2", map[string]string{"email": "user-2@shop.test"}, true)

					db := newWhoServeTestDB()
					ad := newWhoServeTestAdapter(models.HTTP, "POST:/r7-s1b-"+tc.name+"-"+form, form, []*whoServeMockRec{rec1, rec2})
					setAdapterLive(ad, map[string]string{"email": "user-2@shop.test"})
					res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
					if res.Outcome == WhoServeServe && res.Chosen != nil && res.Chosen.Name == "m-exact-2" {
						t.Fatalf("case=%s form=%s earlier regex Mock.Noise candidate m-regex-1 was hidden behind m-exact-2", tc.name, form)
					}
				})
			}
		}
	})

	t.Run("S2a_InMemoryOversizeMockZeroStoredSizeNeverRetained", func(t *testing.T) {
		standin := "fake-oversize@example.invalid"
		rec := makeDualRec("m-big-inmem", map[string]string{"email": standin}, true)
		rec.mock.Kind = models.HTTP
		rec.mock.Noise = []string{"^" + regexp.QuoteMeta(standin) + "$"}
		rec.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:macbig0001"
		rec.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
		rec.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
		// In-memory mock: StoredSize() == 0, yet HTTPResp.Body is 2 MiB (> 64 KiB cap).
		bigBody := strings.Repeat("x", 2<<20)
		rec.mock.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: bigBody}
		if rec.mock.StoredSize() != 0 {
			t.Fatalf("expected StoredSize() == 0 on in-memory mock, got %d", rec.mock.StoredSize())
		}

		db := newWhoServeTestDB()
		ad := newWhoServeTestAdapter(models.HTTP, "POST:/r7-s2a-big-inmem", "json", []*whoServeMockRec{rec})
		setAdapterLive(ad, map[string]string{"email": standin})
		res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
		if res.Outcome != WhoServeServe {
			t.Fatalf("literal stand-in must still serve, got %+v", res)
		}

		// Inspect the built ShapeRefusalIndex directly: StandinMetaMock must be nil
		// because the 2 MiB in-memory mock exceeds the stand-in sample cap.
		idxRes := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/r7-s2a-big-inmem-direct",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				visit(rec.mock)
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				return extractWhoServeMockFacts(m, ad, WhoServeOptions{})
			},
		})
		if idxRes.Index == nil {
			t.Fatal("expected non-nil ShapeRefusalIndex")
		}
		if idxRes.Index.StandinMetaMock() != nil {
			t.Fatalf("2 MiB in-memory mock with StoredSize()==0 MUST NOT be retained in StandinMetaMock")
		}
	})

	t.Run("S2b_LargeHydratedMockNeverRetainedInStandinResolvedAndStoreStaysWithin16MiB", func(t *testing.T) {
		standin := "fake-3mb@example.invalid"
		rec := makeDualRec("m-3mb-disk", map[string]string{"email": standin}, true)
		rec.mock.Kind = models.HTTP
		rec.mock.Noise = []string{"^" + regexp.QuoteMeta(standin) + "$"}
		rec.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:mac3mb0001"
		rec.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
		rec.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
		// Request-only stream copy (HTTPResp nil); LoadByName returns a 3 MiB mock.
		full := *rec.mock
		full.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("y", 3<<20)}
		rec.mock.Spec.HTTPResp = nil

		mocknoise.RegisterMaskedValueRemasker(func(m *models.Mock, _, kind, liveVal string) (string, bool) {
			if m == nil || m.Spec.HTTPResp == nil || kind != "email" {
				return "", false
			}
			if liveVal == "alice@real.test" {
				return standin, true
			}
			return "", false
		})
		defer mocknoise.RegisterMaskedValueRemasker(nil)

		db := newWhoServeTestDB()
		idxRes := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/r7-s2b-3mb",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				visit(rec.mock)
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				ad := newWhoServeTestAdapter(models.HTTP, "POST:/r7-s2b-3mb", "json", []*whoServeMockRec{rec})
				return extractWhoServeMockFacts(m, ad, WhoServeOptions{})
			},
		})
		if idxRes.Index == nil {
			t.Fatal("expected non-nil index")
		}
		var loads atomic.Int64
		masked, ok := idxRes.Index.RemaskStandinValue(context.Background(), "body.email", "alice@real.test", func(_ context.Context, name string) (*models.Mock, bool, error) {
			loads.Add(1)
			return &full, true, nil
		})
		if !ok || masked != standin || loads.Load() != 1 {
			t.Fatalf("3 MiB hydrated mock should still serve single remask call: ok=%v masked=%q loads=%d", ok, masked, loads.Load())
		}
		// Crucial S2 assertion: 3 MiB mock MUST NOT be pinned in standinResolved!
		if snap := idxRes.Index.standinResolved.Load(); snap != nil && snap.sampleMock != nil {
			t.Fatalf("3 MiB hydrated mock MUST NOT be retained untracked in idx.standinResolved")
		}
	})

	t.Run("S2c_RetainedStandinSampleCountsAgainst16MiBShapeScanBudget", func(t *testing.T) {
		db := newWhoServeTestDB()
		// Build 32 distinct shapes each retaining a ~10 KiB in-memory stand-in mock
		// (real heap est ~45 KiB each -> ~1.4 MiB total). TotalBytes in
		// shapeScanStore MUST reflect the stand-in sample bytes (>= 32 * 30 KiB),
		// not ~200 B/shape, and stay strictly <= DefaultShapeScanMaxTotalBytes.
		const nShapes = 32
		bodyPad := strings.Repeat("p", 10<<10)
		for i := 0; i < nShapes; i++ {
			standin := fmt.Sprintf("fake-%03d@example.invalid", i)
			rec := makeDualRec(fmt.Sprintf("m-acct-%03d", i), map[string]string{"email": standin}, true)
			rec.mock.Kind = models.HTTP
			rec.mock.Noise = []string{"^" + regexp.QuoteMeta(standin) + "$"}
			rec.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = fmt.Sprintf("v1:macacct%04d", i)
			rec.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
			rec.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
			rec.mock.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: bodyPad}

			shape := fmt.Sprintf("POST:/r7-s2c-acct-%03d", i)
			ad := newWhoServeTestAdapter(models.HTTP, shape, "json", []*whoServeMockRec{rec})
			setAdapterLive(ad, map[string]string{"email": standin})
			res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
			if res.Outcome != WhoServeServe {
				t.Fatalf("shape %d literal stand-in must serve, got %+v", i, res)
			}
		}
		stats := InspectShapeScanStoreStats(db)
		const minExpected = int64(nShapes) * (30 << 10)
		if stats.TotalBytes < minExpected {
			t.Fatalf("stand-in sample bytes MUST be charged to shapeScanStore: got TotalBytes=%d, want >= %d", stats.TotalBytes, minExpected)
		}
		if stats.TotalBytes > DefaultShapeScanMaxTotalBytes {
			t.Fatalf("shapeScanStore exceeded 16 MiB cap: TotalBytes=%d", stats.TotalBytes)
		}
	})
}
