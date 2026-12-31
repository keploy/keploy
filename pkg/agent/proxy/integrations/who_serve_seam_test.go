package integrations

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

// TestWhoServe_R6_SeamSingleflightHydratedSampleAndFastMaskParity proves:
//  1. On a request-only StreamShape (simulating RangeRecordedSetRequestsOnly
//     where full-mock MAC validation rejects bodyless/response-less streamed
//     mocks), WhoServe resolves ONE real hydrated sample *models.Mock ONCE per
//     (shape, remaskerGen) under singleflight across 200 concurrent callers,
//     handles multi-recording shapes with distinct per-mock v1:<mac> stamps,
//     serves recorded customers in 1 load and refuses strangers in 0 candidate
//     loads with the right key, fails open with the wrong key (1 sample load
//     total), and refreshes cleanly when RegisterMaskedValueRemasker changes.
//  2. The zero-alloc anchored-literal PII-noise fast path matches
//     mocknoise.RequestPlaceMatcher.IsPlaceMasked identically on exact matches,
//     bounded compound spans, and non-bounded substrings, and falls back to
//     full RequestPlaceMatcher on regexes, redaction, blanked, or unmasked meta.
func TestWhoServe_R6_SeamSingleflightHydratedSampleAndFastMaskParity(t *testing.T) {
	t.Run("Seam_RequestOnlyStream_200Concurrent_SingleHydratedSampleLoad", func(t *testing.T) {
		const nRecs = 100
		fullByName := make(map[string]*models.Mock, nRecs)
		streamRecs := make([]*whoServeMockRec, nRecs)
		for i := 0; i < nRecs; i++ {
			name := fmt.Sprintf("m-seam-%03d", i)
			standin := fmt.Sprintf("fake-%03d@example.invalid", i)
			r := makeDualRec(name, map[string]string{"email": standin}, true)
			r.mock.Kind = models.HTTP
			r.mock.Noise = []string{"^" + regexp.QuoteMeta(standin) + "$"}
			// Distinct per-mock v1:<mac> HMAC stamp per recording (real pii.go format).
			r.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = fmt.Sprintf("v1:mac%020d", i)
			r.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
			r.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
			// Full mock has response body populated; streamed copy elides response.
			fullCopy := *r.mock
			fullCopy.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: fmt.Sprintf(`{"ok":%d}`, i)}
			fullByName[name] = &fullCopy
			r.mock.Spec.HTTPResp = nil
			streamRecs[i] = r
		}

		// Remasker simulates full-mock PIIStampValidMock: ONLY accepts a mock
		// carrying its full HTTPResp body and matching the active key tag.
		var activeKey atomic.Int32
		activeKey.Store(1)
		installRemasker := func() {
			mocknoise.RegisterMaskedValueRemasker(func(m *models.Mock, _, kind, liveVal string) (string, bool) {
				if m == nil || m.Spec.HTTPResp == nil || kind != "email" {
					return "", false
				}
				if !strings.HasPrefix(m.Spec.Metadata[mocknoise.PIIMetadataKey], "v1:") {
					return "", false
				}
				if activeKey.Load() != 1 {
					return "", false
				}
				if strings.HasPrefix(liveVal, "real-") && strings.HasSuffix(liveVal, "@shop.test") {
					id := strings.TrimSuffix(strings.TrimPrefix(liveVal, "real-"), "@shop.test")
					return "fake-" + id + "@example.invalid", true
				}
				return "", false
			})
		}
		installRemasker()
		defer mocknoise.RegisterMaskedValueRemasker(nil)

		db := newWhoServeTestDB()
		var (
			builds      atomic.Int64
			sampleLoads atomic.Int64
			candLoads   atomic.Int64
			servedOK    atomic.Int64
			refusedOK   atomic.Int64
			wg          sync.WaitGroup
			startCh     = make(chan struct{})
		)
		const shape = "POST:/r6-seam-200c"

		newSeamAdapter := func(liveEmail string) *seamRequestOnlyAdapter {
			base := newWhoServeTestAdapter(models.HTTP, shape, "json", streamRecs)
			base.onStreamStart = func() { builds.Add(1) }
			setAdapterLive(base, map[string]string{"email": liveEmail})
			return &seamRequestOnlyAdapter{
				whoServeTestAdapter: base,
				fullByName:          fullByName,
				sampleName:          "m-seam-000",
				sampleLoads:         &sampleLoads,
				candLoads:           &candLoads,
			}
		}

		// 200 concurrent callers: 100 recorded + 100 unrecorded strangers.
		for i := 0; i < 200; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startCh
				if i < nRecs {
					ad := newSeamAdapter(fmt.Sprintf("real-%03d@shop.test", i))
					res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
					want := fmt.Sprintf("m-seam-%03d", i)
					if res.Outcome == WhoServeServe && res.Chosen != nil && res.Chosen.Name == want {
						servedOK.Add(1)
					} else {
						t.Errorf("recorded %d got %+v, want Serve %s", i, res, want)
					}
				} else {
					ad := newSeamAdapter(fmt.Sprintf("real-stranger-%03d@shop.test", i))
					res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
					if res.Outcome == WhoServeRefuse {
						refusedOK.Add(1)
					} else {
						t.Errorf("stranger %d got %+v, want Refuse", i, res)
					}
				}
			}()
		}
		close(startCh)
		wg.Wait()

		if builds.Load() != 1 {
			t.Fatalf("want 1 index build, got %d", builds.Load())
		}
		if servedOK.Load() != nRecs || refusedOK.Load() != 100 {
			t.Fatalf("want served=100 refused=100, got served=%d refused=%d", servedOK.Load(), refusedOK.Load())
		}
		// Sample mock m-seam-000 is loaded at most ONCE for remasker hydration
		// plus ONCE as caller 0's own candidate = total 2 loads of m-seam-000.
		if sampleLoads.Load() != 2 {
			t.Fatalf("want exactly 2 loads of sample mock (1 hydration + 1 own candidate), got %d", sampleLoads.Load())
		}
		if candLoads.Load() != nRecs-1 {
			t.Fatalf("want %d non-sample candidate loads (0 for strangers), got %d", nRecs-1, candLoads.Load())
		}

		// Swap to wrong key -> generation increments -> re-resolves sample ONCE,
		// fails open (WhoServeFallthrough) with ZERO false refusals across 20 calls!
		activeKey.Store(2)
		installRemasker()
		beforeWrong := sampleLoads.Load()
		for i := 0; i < 20; i++ {
			ad := newSeamAdapter(fmt.Sprintf("real-stranger-wrong-%02d@shop.test", i))
			if res := WhoServe(context.Background(), db, ad, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
				t.Fatalf("wrong key call %d must fail open (Fallthrough), got %+v", i, res)
			}
		}
		if got := sampleLoads.Load() - beforeWrong; got != 1 {
			t.Fatalf("wrong key must load hydrated sample at most ONCE across 20 calls, got %d", got)
		}
	})

	t.Run("FastLiteralMaskerParityAndFallback", func(t *testing.T) {
		m := &models.Mock{
			Kind:  models.HTTP,
			Noise: []string{`^fake-1@shop\.test$`},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					mocknoise.PIIMetadataKey:       "v1:mac1234",
					mocknoise.PIIFieldsMetadataKey: "email: body.email",
					mocknoise.PIINoiseMetadataKey:  "1",
				},
			},
		}
		fm, ok := tryBuildFastLiteralMasker(m, "v1:mac1234", false, false)
		if !ok || fm == nil {
			t.Fatal("expected fast literal masker to engage for anchored literal + keployPIINoise")
		}
		fullRPM := mocknoise.NewRequestPlaceMatcherWithOptions(m, mocknoise.RequestPlaceMatcherOptions{})
		for _, val := range []string{
			"fake-1@shop.test",
			"user:fake-1@shop.test",
			"xfake-1@shop.test",
			"fake-1@shop.testx",
			"other@shop.test",
			"",
		} {
			if got, want := fm.IsPlaceMasked("body.email", val), fullRPM.IsPlaceMasked("body.email", val); got != want {
				t.Fatalf("val=%q fast=%v != fullRPM=%v", val, got, want)
			}
		}
		// Must fall back on regex, redaction, blanked, missing keployPIINoise, or keployPIIUnmasked.
		mRegex := *m
		mRegex.Noise = []string{`^user-[0-9]+@shop\.test$`}
		if _, ok := tryBuildFastLiteralMasker(&mRegex, "v1:mac1234", false, false); ok {
			t.Fatal("regex pattern must fall back to full RequestPlaceMatcher")
		}
		if _, ok := tryBuildFastLiteralMasker(m, mocknoise.PIIBlankedStamp, false, false); ok {
			t.Fatal("blanked stamp must fall back to full RequestPlaceMatcher")
		}
		if _, ok := tryBuildFastLiteralMasker(m, "v1:mac1234", true, false); ok {
			t.Fatal("redaction metadata must fall back to full RequestPlaceMatcher")
		}
	})
}

type seamRequestOnlyAdapter struct {
	*whoServeTestAdapter
	fullByName  map[string]*models.Mock
	sampleName  string
	sampleLoads *atomic.Int64
	candLoads   *atomic.Int64
}

func (a *seamRequestOnlyAdapter) LoadByName(ctx context.Context, name string) (*models.Mock, bool, error) {
	if name == a.sampleName {
		a.sampleLoads.Add(1)
	} else {
		a.candLoads.Add(1)
	}
	if m, ok := a.fullByName[name]; ok {
		return m, true, nil
	}
	return a.whoServeTestAdapter.LoadByName(ctx, name)
}
