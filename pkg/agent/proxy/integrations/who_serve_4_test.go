package integrations

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

type r4AbsentWrapperDB struct {
	MockMemDb
	base *r4IncompleteBaseDB
}

func (w *r4AbsentWrapperDB) RootMockMemDb() MockMemDb { return w.base }

func (w *r4AbsentWrapperDB) InboundOrigin() (*dynamicval.KnownSet, bool) {
	return w.base.InboundOrigin()
}

func (w *r4AbsentWrapperDB) Keep(key any, init func() any) (any, bool) {
	return w.base.Keep(key, init)
}

func (w *r4AbsentWrapperDB) WhenRestaged(key any, release func()) {
	w.base.WhenRestaged(key, release)
}

func (w *r4AbsentWrapperDB) RecordedSetGen() uint64 { return w.base.RecordedSetGen() }
func (w *r4AbsentWrapperDB) StagingEpoch() uint64   { return w.base.StagingEpoch() }

func (w *r4AbsentWrapperDB) PrebuiltOriginIndex() (*OriginIndexSnapshot, PrebuiltOriginIndexState) {
	return nil, PrebuiltOriginIndexAbsent
}

type r4IncompleteBaseDB struct {
	*whoServeTestDB
	calls atomic.Int64
	state PrebuiltOriginIndexState
	snap  *OriginIndexSnapshot
}

func (b *r4IncompleteBaseDB) PrebuiltOriginIndex() (*OriginIndexSnapshot, PrebuiltOriginIndexState) {
	b.calls.Add(1)
	return b.snap, b.state
}

// TestWhoServe_R4_BetweenTestsStandin is a self-contained
// RED-BEFORE regression suite proving every R4 behavior and every R3 mirror [S]
// finding in BOTH Form A (JSON) and Form B (Fields).
func TestWhoServe_R4_BetweenTestsStandin(t *testing.T) {
	forms := []string{"json", "fields"}

	// R4.1: Between tests (inboundSet == nil, !MockReplay), the recorder's own
	// keployPIIFields mark decides (0 loads on never-recorded, 1 load on
	// recorded; works for both standard and non-standard fields like pan/iban
	// with zero field-name lists), while unmarked places give no opinion.
	t.Run("R4_1_BetweenTests_RecorderPIIFieldsDecides_UnmarkedNoOpinion", func(t *testing.T) {
		for _, form := range forms {
			for _, tc := range []struct {
				name     string
				field    string
				piiMeta  string
				recVal   string
				stranger string
			}{
				{"email", "email", "email: body.email", "alice@shop.test", "stranger@evil.test"},
				{"pan_no_list", "pan", "pan: body.pan", "ABCDE1234F", "ZZZZZ9999Z"},
				{"iban_no_list", "iban", "iban: body.iban", "DE89370400440532013000", "FR7630006000011234567890189"},
			} {
				db := newWhoServeTestDB()
				rec := makeDualRec("m-bt-"+tc.name, map[string]string{
					tc.field:     tc.recVal,
					"session_id": "11111111-1111-4111-8111-000000000001",
				}, true)
				rec.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = tc.piiMeta
				ad := newWhoServeTestAdapter(models.HTTP, "POST:/r4-bt-"+tc.name+"-"+form, form, []*whoServeMockRec{rec})

				// Never-recorded value on keployPIIFields place -> refuses in 0 loads!
				setAdapterLive(ad, map[string]string{
					tc.field:     tc.stranger,
					"session_id": "99999999-9999-4999-8999-000000000001",
				})
				res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
				if res.Outcome != WhoServeRefuse || ad.loadCalls.Load() != 0 {
					t.Fatalf("form=%s case=%s between-tests marked PII stranger must refuse in 0 loads, got out=%+v loads=%d",
						form, tc.name, res, ad.loadCalls.Load())
				}

				// Recorded value on keployPIIFields place + differing UNMARKED session_id
				// -> unmarked session_id gives no opinion, recorded customer serves in 1 load!
				setAdapterLive(ad, map[string]string{
					tc.field:     tc.recVal,
					"session_id": "99999999-9999-4999-8999-000000000002",
				})
				resServe := WhoServe(context.Background(), db, ad, WhoServeOptions{})
				if resServe.Outcome != WhoServeServe || resServe.Chosen == nil || resServe.Chosen.Name != "m-bt-"+tc.name || ad.loadCalls.Load() != 1 {
					t.Fatalf("form=%s case=%s between-tests recorded PII + unmarked sibling must serve in 1 load, got out=%+v loads=%d",
						form, tc.name, resServe, ad.loadCalls.Load())
				}
			}

			// Place WITHOUT keployPIIFields between tests -> no opinion (Fallthrough).
			dbUnm := newWhoServeTestDB()
			recUnm := makeDualRec("m-bt-unm", map[string]string{"customer_id": "cust-alice"}, true)
			adUnm := newWhoServeTestAdapter(models.HTTP, "POST:/r4-bt-unm-"+form, form, []*whoServeMockRec{recUnm})
			setAdapterLive(adUnm, map[string]string{"customer_id": "cust-stranger"})
			if res := WhoServe(context.Background(), dbUnm, adUnm, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
				t.Fatalf("form=%s between-tests unmarked place must give no opinion (Fallthrough), got %v", form, res.Outcome)
			}
		}
	})

	// R4.2: A PII-masked place ("email: generic" or "email: body.email" with
	// keployPIINoise + Mock.Noise) does NOT poison the whole shape as Undecided:
	// it compares via its recorded stand-in value (with RemaskValue), clear
	// siblings stay indexed, and uncomparable recordings still fall through.
	t.Run("R4_2_MaskedStandinAndClearSiblingsStayIndexed", func(t *testing.T) {
		for _, form := range forms {
			for _, piiMeta := range []string{"email: generic", "email: body.email"} {
				db := newWhoServeTestDB()
				recs := make([]*whoServeMockRec, 5)
				for i := 0; i < 5; i++ {
					fake := fmt.Sprintf("fake-%03d@example.invalid", i)
					r := makeDualRec(fmt.Sprintf("m-mail-%03d", i), map[string]string{
						"email":       fake,
						"customer_id": fmt.Sprintf("cust-%03d", i),
					}, true)
					r.mock.Kind = models.GENERIC
					r.mock.Noise = []string{fmt.Sprintf("^fake-%03d@example\\.invalid$", i)}
					r.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:test"
					r.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = piiMeta
					r.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
					recs[i] = r
				}
				remask := func(_, liveVal string) (string, bool) {
					if strings.HasPrefix(liveVal, "real-") && strings.HasSuffix(liveVal, "@shop.test") {
						id := strings.TrimSuffix(strings.TrimPrefix(liveVal, "real-"), "@shop.test")
						return "fake-" + id + "@example.invalid", true
					}
					return liveVal, false
				}

				// 1. Between tests WITH RemaskValue: stranger refuses in 0 loads, recorded serves in 1 load!
				ad := newWhoServeTestAdapter(models.GENERIC, "READ:/mail-"+form+"-"+piiMeta, form, recs)
				setAdapterLive(ad, map[string]string{"email": "real-999@shop.test", "customer_id": "cust-999"})
				resRef := WhoServe(context.Background(), db, ad, WhoServeOptions{RemaskValue: remask})
				if resRef.Outcome != WhoServeRefuse || ad.loadCalls.Load() != 0 || resRef.Summary.UndecidedCount != 0 {
					t.Fatalf("form=%s meta=%q between-tests masked stranger must refuse in 0 loads (Undecided=0), got out=%+v loads=%d",
						form, piiMeta, resRef, ad.loadCalls.Load())
				}

				setAdapterLive(ad, map[string]string{"email": "real-003@shop.test", "customer_id": "cust-003"})
				resSrv := WhoServe(context.Background(), db, ad, WhoServeOptions{RemaskValue: remask})
				if resSrv.Outcome != WhoServeServe || resSrv.Chosen == nil || resSrv.Chosen.Name != "m-mail-003" || ad.loadCalls.Load() != 1 {
					t.Fatalf("form=%s meta=%q between-tests masked recorded cust must serve in 1 load, got out=%+v loads=%d",
						form, piiMeta, resSrv, ad.loadCalls.Load())
				}

				// 2. WITHOUT RemaskValue: recorded customer NEVER falsely refuses; clear
				// sibling customer_id serves in 1 load, and open-test inbound stranger on
				// clear sibling refuses in 0 loads!
				adNoRem := newWhoServeTestAdapter(models.GENERIC, "READ:/mail-"+form+"-"+piiMeta, form, recs)
				setAdapterLive(adNoRem, map[string]string{"email": "real-003@shop.test", "customer_id": "cust-003"})
				resNoRem := WhoServe(context.Background(), db, adNoRem, WhoServeOptions{})
				if resNoRem.Outcome != WhoServeServe || resNoRem.Chosen == nil || resNoRem.Chosen.Name != "m-mail-003" || adNoRem.loadCalls.Load() != 1 {
					t.Fatalf("form=%s meta=%q clear sibling must serve in 1 load without RemaskValue, got out=%+v loads=%d",
						form, piiMeta, resNoRem, adNoRem.loadCalls.Load())
				}

				ksOpen := dynamicval.NewKnownSet()
				ksOpen.AddInbound("cust-stranger")
				ksOpen.Freeze()
				adSibRef := newWhoServeTestAdapter(models.GENERIC, "READ:/mail-"+form+"-"+piiMeta, form, recs)
				setAdapterLive(adSibRef, map[string]string{"email": "real-003@shop.test", "customer_id": "cust-stranger"})
				resSibRef := WhoServe(context.Background(), db, adSibRef, WhoServeOptions{
					Origin: dynamicval.Options{PhraseScopeOwner: ksOpen},
				})
				if resSibRef.Outcome != WhoServeRefuse || adSibRef.loadCalls.Load() != 0 {
					t.Fatalf("form=%s meta=%q open-test inbound stranger on clear sibling must refuse in 0 loads, got out=%+v loads=%d",
						form, piiMeta, resSibRef, adSibRef.loadCalls.Load())
				}
			}
		}
	})

	// R4.4 (S1): Real RootMockMemDb() wrapper returning PrebuiltOriginIndexAbsent
	// unwraps to rootDB and actually calls rootDB.PrebuiltOriginIndex().
	t.Run("R4_4_S1_RealRootMockMemDbWrapperCallsBasePrebuiltOriginIndex", func(t *testing.T) {
		base := &r4IncompleteBaseDB{
			whoServeTestDB: newWhoServeTestDB(),
			state:          PrebuiltOriginIndexIncomplete,
			snap:           &OriginIndexSnapshot{incomplete: true},
		}
		ks := dynamicval.NewKnownSet()
		ks.AddInbound("stranger@evil.test")
		ks.Freeze()
		base.inboundSet = ks
		wrapped := &r4AbsentWrapperDB{MockMemDb: base, base: base}
		rec := makeDualRec("m-r4-s1", map[string]string{"email": "alice@shop.test"}, true)
		ad := newWhoServeTestAdapter(models.HTTP, "POST:/r4-s1", "json", []*whoServeMockRec{rec})
		setAdapterLive(ad, map[string]string{"email": "stranger@evil.test"})
		if res := WhoServe(context.Background(), wrapped, ad, WhoServeOptions{}); res.Outcome == WhoServeRefuse {
			t.Fatalf("Absent wrapper over Incomplete rootDB must block Half 1 refusal")
		}
		if base.calls.Load() == 0 {
			t.Fatalf("rootDB.PrebuiltOriginIndex() was never called")
		}
	})

	// R4.5 (S2 + T1 + T2): No cross-field false refusal from HasAnyInboundFieldValue
	// (limit:1000 vs account_id:"1000"; ok:true vs authorized:"true"), using real
	// AddInboundTokensFromText ingestion, plus in-inbound vs non-inbound opaque token.
	t.Run("R4_5_S2_NoCrossFieldFalseRefusalFromInboundAnyValues", func(t *testing.T) {
		// Breaking run A: inbound JSON has limit:1000; live outbound has account_id:"1000".
		ksA := dynamicval.NewKnownSet()
		ksA.AddInboundTokensFromText(`{"email":"alice@shop.test","limit":1000}`)
		ksA.Freeze()
		dbA := newWhoServeTestDB()
		dbA.inboundSet = ksA
		recA := makeDualRec("m-s2a", map[string]string{"email": "alice@shop.test", "account_id": "1001"}, true)
		adA := newWhoServeTestAdapter(models.HTTP, "POST:/r4-s2a", "json", []*whoServeMockRec{recA})
		setAdapterLive(adA, map[string]string{"email": "alice@shop.test", "account_id": "1000"})
		resA := WhoServe(context.Background(), dbA, adA, WhoServeOptions{})
		if resA.Outcome != WhoServeServe || resA.Chosen == nil || resA.Chosen.Name != "m-s2a" {
			t.Fatalf("inbound limit:1000 must NOT falsely refuse outbound account_id:1000, got %+v", resA)
		}

		// Breaking run B: inbound JSON has ok:true; recording has authorized:false;
		// live Form A sends string authorized:"true".
		ksB := dynamicval.NewKnownSet()
		ksB.AddInboundTokensFromText(`{"email":"alice@shop.test","ok":true}`)
		ksB.Freeze()
		dbB := newWhoServeTestDB()
		dbB.inboundSet = ksB
		recB := &whoServeMockRec{
			mock:        &models.Mock{Name: "m-s2b", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{}}},
			jsonBody:    []byte(`{"email":"alice@shop.test","authorized":false}`),
			bareReceipt: true,
		}
		adB := newWhoServeTestAdapter(models.HTTP, "POST:/r4-s2b", "json", []*whoServeMockRec{recB})
		adB.liveBody = []byte(`{"email":"alice@shop.test","authorized":"true"}`)
		resB := WhoServe(context.Background(), dbB, adB, WhoServeOptions{})
		if resB.Outcome != WhoServeServe || resB.Chosen == nil || resB.Chosen.Name != "m-s2b" {
			t.Fatalf("inbound ok:true must NOT falsely refuse outbound authorized:\"true\", got %+v", resB)
		}

		// Paired T1/T2: real AddInboundTokensFromText with in-inbound single-case opaque
		// token refuses in 0 loads, while not-in-inbound opaque token serves via sibling email.
		ksTok := dynamicval.NewKnownSet()
		ksTok.AddInboundTokensFromText(`{"email":"alice@shop.test","customer_id":"tok_a7k9m3x8p2q5n4w6r1z9y3b7"}`)
		ksTok.Freeze()
		dbTok := newWhoServeTestDB()
		dbTok.inboundSet = ksTok
		recTok := makeDualRec("m-tok", map[string]string{"email": "alice@shop.test", "customer_id": "cust-alice-01"}, true)
		adTok := newWhoServeTestAdapter(models.HTTP, "POST:/r4-tok", "json", []*whoServeMockRec{recTok})
		setAdapterLive(adTok, map[string]string{"email": "alice@shop.test", "customer_id": "tok_a7k9m3x8p2q5n4w6r1z9y3b7"})
		if res := WhoServe(context.Background(), dbTok, adTok, WhoServeOptions{}); res.Outcome != WhoServeRefuse || adTok.loadCalls.Load() != 0 {
			t.Fatalf("in-inbound single-case opaque token must refuse in 0 loads, got out=%+v loads=%d", res, adTok.loadCalls.Load())
		}
	})

	// R4.6 (S3): Caller passing opts.Origin.IsInboundPair with nil
	// LookupInboundRecHashes alongside non-nil db.InboundOrigin() preserves
	// fail-open exemption.
	t.Run("R4_6_S3_IsInboundPairFailOpenWithNonNilInboundOrigin", func(t *testing.T) {
		ks := dynamicval.NewKnownSet()
		ks.AddInbound("live-tok-99999")
		ks.Freeze()
		db := newWhoServeTestDB()
		db.inboundSet = ks
		rec := makeDualRec("m-s3", map[string]string{"customer_id": "rec-tok-11111"}, true)
		ad := newWhoServeTestAdapter(models.HTTP, "POST:/r4-s3", "json", []*whoServeMockRec{rec})
		setAdapterLive(ad, map[string]string{"customer_id": "live-tok-99999"})
		res := WhoServe(context.Background(), db, ad, WhoServeOptions{
			Origin: dynamicval.Options{
				IsInboundPair: func(r, l string) bool {
					return r == "rec-tok-11111" && l == "live-tok-99999"
				},
			},
		})
		if res.Outcome == WhoServeRefuse {
			t.Fatalf("IsInboundPair with nil caller LookupInboundRecHashes must fail open even when db.InboundOrigin() is non-nil")
		}
	})

	// R4.7: When mocknoise.RegisterMaskedValueRemasker is installed and
	// opts.RemaskValue is nil, WhoServe automatically compares PII-masked
	// stand-ins via the registered remasker (including multi-recording shapes
	// with differing per-mock v1:<mac> HMACs; 0 loads refuse, 1 load serve,
	// even between tests), while mixed keployPII stamp versions fail open safely.
	t.Run("R4_7_AutoRegisteredRemaskerAndMixedSaltSafety", func(t *testing.T) {
		mocknoise.RegisterMaskedValueRemasker(func(m *models.Mock, _, kind, liveVal string) (string, bool) {
			if m == nil || !strings.HasPrefix(m.Spec.Metadata[mocknoise.PIIMetadataKey], "v1:") || kind != "email" {
				return "", false
			}
			if strings.HasPrefix(liveVal, "real-") && strings.HasSuffix(liveVal, "@shop.test") {
				id := strings.TrimSuffix(strings.TrimPrefix(liveVal, "real-"), "@shop.test")
				return "fake-" + id + "@example.invalid", true
			}
			return "", false
		})
		defer mocknoise.RegisterMaskedValueRemasker(nil)

		// 1. Multi-recording v1:<macA> + v1:<macB> shape + "email: generic",
		// opts.RemaskValue == nil: stranger refuses in 0 loads, recorded
		// customer serves in 1 load (between tests!).
		db := newWhoServeTestDB()
		rec := makeDualRec("m-auto-001", map[string]string{"email": "fake-001@example.invalid"}, true)
		rec.mock.Kind = models.GENERIC
		rec.mock.Noise = []string{"^fake-001@example\\.invalid$"}
		rec.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:macA0001"
		rec.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: generic"
		rec.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
		rec2 := makeDualRec("m-auto-002", map[string]string{"email": "fake-002@example.invalid"}, true)
		rec2.mock.Kind = models.GENERIC
		rec2.mock.Noise = []string{"^fake-002@example\\.invalid$"}
		rec2.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:macB0002"
		rec2.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: generic"
		rec2.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"

		ad := newWhoServeTestAdapter(models.GENERIC, "WRITE:/auto-remask", "json", []*whoServeMockRec{rec, rec2})
		setAdapterLive(ad, map[string]string{"email": "real-999@shop.test"})
		if res := WhoServe(context.Background(), db, ad, WhoServeOptions{}); res.Outcome != WhoServeRefuse || ad.loadCalls.Load() != 0 {
			t.Fatalf("auto-remasked stranger between tests must refuse in 0 loads, got out=%+v loads=%d", res, ad.loadCalls.Load())
		}
		setAdapterLive(ad, map[string]string{"email": "real-002@shop.test"})
		if res := WhoServe(context.Background(), db, ad, WhoServeOptions{}); res.Outcome != WhoServeServe || res.Chosen == nil || res.Chosen.Name != "m-auto-002" || ad.loadCalls.Load() != 1 {
			t.Fatalf("auto-remasked recorded cust between tests must serve in 1 load, got out=%+v loads=%d", res, ad.loadCalls.Load())
		}

		// 2. Mixed keployPII stamp versions ("v1:..." + "v2:...") in one shape ->
		// StandinMetaMock() == nil -> fails open to Fallthrough (never false refusal!).
		dbMix := newWhoServeTestDB()
		recV2 := makeDualRec("m-auto-v2", map[string]string{"email": "fake-003@example.invalid"}, true)
		recV2.mock.Kind = models.GENERIC
		recV2.mock.Noise = []string{"^fake-003@example\\.invalid$"}
		recV2.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v2:macC0003"
		recV2.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: generic"
		recV2.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
		adMix := newWhoServeTestAdapter(models.GENERIC, "WRITE:/auto-remask-mix", "json", []*whoServeMockRec{rec, recV2})
		setAdapterLive(adMix, map[string]string{"email": "real-003@shop.test"})
		if res := WhoServe(context.Background(), dbMix, adMix, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
			t.Fatalf("mixed keployPII stamp versions must fail open (Fallthrough), got %+v", res)
		}
	})
}
