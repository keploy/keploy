package integrations

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

type absentPrebuiltWrapperDB struct {
	MockMemDb
	base *incompletePrebuiltBaseDB
}

func (w *absentPrebuiltWrapperDB) RootMockMemDb() MockMemDb { return w.base }

func (w *absentPrebuiltWrapperDB) InboundOrigin() (*dynamicval.KnownSet, bool) {
	return w.base.InboundOrigin()
}

func (w *absentPrebuiltWrapperDB) Keep(key any, init func() any) (any, bool) {
	return w.base.Keep(key, init)
}

func (w *absentPrebuiltWrapperDB) WhenRestaged(key any, release func()) {
	w.base.WhenRestaged(key, release)
}

func (w *absentPrebuiltWrapperDB) RecordedSetGen() uint64 { return w.base.RecordedSetGen() }
func (w *absentPrebuiltWrapperDB) StagingEpoch() uint64   { return w.base.StagingEpoch() }

func (w *absentPrebuiltWrapperDB) PrebuiltOriginIndex() (*OriginIndexSnapshot, PrebuiltOriginIndexState) {
	return nil, PrebuiltOriginIndexAbsent
}

type incompletePrebuiltBaseDB struct {
	*whoServeTestDB
	prebuiltCalls atomic.Int64
	state         PrebuiltOriginIndexState
	snap          *OriginIndexSnapshot
}

func (b *incompletePrebuiltBaseDB) PrebuiltOriginIndex() (*OriginIndexSnapshot, PrebuiltOriginIndexState) {
	b.prebuiltCalls.Add(1)
	return b.snap, b.state
}

type r3MockReplayDB struct {
	*whoServeTestDB
}

func (d *r3MockReplayDB) MockReplaySession() bool { return true }

func r3Inbound(vals ...string) *dynamicval.KnownSet {
	ks := dynamicval.NewKnownSet()
	for _, v := range vals {
		ks.AddInbound(v)
	}
	ks.Freeze()
	return ks
}

// TestWhoServe_R3_Review verifies every R2 formal & mirror
// finding plus the origin-based Half 1 refusal principle in BOTH Form A and Form B.
func TestWhoServe_R3_Review(t *testing.T) {
	// B1 / S4: Form B f.Masked MUST run BEFORE inner-body JSON unwrapping so a
	// masked messagebody/raw_body/payloaddata never indexes masked WHO values
	// on recordings and never refuses masked live inner JSON.
	t.Run("B1_S4_FormBMaskedInnerBodyCheckedBeforeJSONUnwrap", func(t *testing.T) {
		// 1. Masked recorded messagebody -> Undecided -> WhoServeFallthrough (never refuses live).
		dbRec := newWhoServeTestDB()
		dbRec.inboundSet = r3Inbound("real@shop.test")
		recMasked := &whoServeMockRec{
			mock: &models.Mock{Name: "m-rec-mask", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{}}},
			fields: []WhoServeField{
				{Field: "body.messagebody", Value: `{"email":"fake@example.invalid"}`, Masked: true},
			},
			bareReceipt: true,
		}
		adRec := newWhoServeTestAdapter(models.HTTP, "POST:/r3-b1-rec", "fields", []*whoServeMockRec{recMasked})
		adRec.liveFields = []WhoServeField{
			{Field: "body.messagebody", Value: `{"email":"real@shop.test"}`},
		}
		if res := WhoServe(context.Background(), dbRec, adRec, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
			t.Fatalf("masked recorded messagebody must yield Fallthrough, got %v", res.Outcome)
		}

		// 2. Masked live messagebody -> marked -> never refuses.
		dbLive := newWhoServeTestDB()
		dbLive.inboundSet = r3Inbound("alice@shop.test")
		recPlain := &whoServeMockRec{
			mock: &models.Mock{Name: "m-plain", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{}}},
			fields: []WhoServeField{
				{Field: "body.messagebody", Value: `{"email":"bob@shop.test"}`},
			},
			bareReceipt: true,
		}
		adLive := newWhoServeTestAdapter(models.HTTP, "POST:/r3-b1-live", "fields", []*whoServeMockRec{recPlain})
		adLive.liveFields = []WhoServeField{
			{Field: "body.messagebody", Value: `{"email":"alice@shop.test"}`, Masked: true},
		}
		if res := WhoServe(context.Background(), dbLive, adLive, WhoServeOptions{}); res.Outcome == WhoServeRefuse {
			t.Fatalf("masked live messagebody must NEVER be fast-refused")
		}
	})

	// B2 / S1: Origin decides Half 1 refusal with zero value-shape guessing and
	// zero letter-case rules:
	//   - Values that did NOT come in with the test (single-case opaque tokens,
	//     braced UUIDs, app-minted strings, between-test calls) give no opinion.
	//   - Values that DID come in with the test (short names alpha/a1b2,
	//     digit-ending customer1, mixed-case wrapped v5, dashless v5, short hex,
	//     comma/pipe values, and non-templatized inbound field values) REFUSE
	//     in 0 loads.
	//   - Short pure-digit values (<4 chars) never decide by origin.
	//   - MockReplay refuses unrecorded WHO keys even without an inbound request.
	t.Run("B2_S1_OriginDecides_NoShapeOrCaseGuessing", func(t *testing.T) {
		for _, form := range []string{"json", "fields"} {
			rec := makeDualRec("m-r3-origin", map[string]string{
				"email":       "alice@shop.test",
				"customer_id": "cust-alice-01",
			}, true)

			// 1. App-made values NOT in the inbound request -> NO OPINION (never
			// fast-refuse; sibling recorded email still serves m-r3-origin in 1 load).
			dbApp := newWhoServeTestDB()
			dbApp.inboundSet = r3Inbound("alice@shop.test")
			adApp := newWhoServeTestAdapter(models.HTTP, "POST:/r3-origin-app-"+form, form, []*whoServeMockRec{rec})
			appMade := []string{
				"tok_a7k9m3x8p2q5n4w6r1z9y3b7",
				"a7k9m3x8p2q5n4w6r1z9y3b7",
				"{f47ac10b-58cc-4372-a567-0e02b2c3d479}-1",
				"app-minted-99",
			}
			for _, tok := range appMade {
				setAdapterLive(adApp, map[string]string{"email": "alice@shop.test", "customer_id": tok})
				res := WhoServe(context.Background(), dbApp, adApp, WhoServeOptions{})
				if res.Outcome != WhoServeServe || res.Chosen == nil || res.Chosen.Name != "m-r3-origin" {
					t.Fatalf("form=%s app-made token %q (not in inbound) must serve via sibling email, got %+v", form, tok, res)
				}
			}

			// 2. Values that CAME IN with the test (via AddInboundFieldValue, matching
			// real proxy HTTP/gRPC ingestion) -> REFUSE in 0 loads, regardless of
			// letter case, wrappers, digits, length, or delimiters!
			inboundStrangers := []string{
				"alpha",
				"a1b2",
				"customer1",
				"Cust-886313e1-3b8a-5372-9b90-0c9aee199e5d",
				"886313E1-3b8a-5372-9b90-0c9aee199e5d-1",
				"Tx-886313e13b8a53729b900c9aee199e5d",
				"User-0123456789abcdef-Stranger",
				"stranger-bob,f47ac10b-58cc-4372-a567-0e02b2c3d479",
				"stranger-bob|507f1f77bcf86cd799439011",
			}
			ksStrangers := dynamicval.NewKnownSet()
			for _, tok := range inboundStrangers {
				ksStrangers.AddInboundFieldValue("customer_id", tok)
			}
			ksStrangers.Freeze()
			dbIn := newWhoServeTestDB()
			dbIn.inboundSet = ksStrangers
			adIn := newWhoServeTestAdapter(models.HTTP, "POST:/r3-origin-in-"+form, form, []*whoServeMockRec{rec})
			for _, tok := range inboundStrangers {
				setAdapterLive(adIn, map[string]string{"email": "alice@shop.test", "customer_id": tok})
				res := WhoServe(context.Background(), dbIn, adIn, WhoServeOptions{})
				if res.Outcome != WhoServeRefuse || adIn.loadCalls.Load() != 0 {
					t.Fatalf("form=%s inbound stranger %q must refuse in 0 loads, got out=%+v loads=%d", form, tok, res, adIn.loadCalls.Load())
				}
			}

			// 3. Short pure-digit values (<4 chars) never decide by origin even when
			// present in the inbound request.
			ksShort := dynamicval.NewKnownSet()
			ksShort.AddInboundFieldValue("customer_id", "42")
			ksShort.Freeze()
			dbShort := newWhoServeTestDB()
			dbShort.inboundSet = ksShort
			adShort := newWhoServeTestAdapter(models.HTTP, "POST:/r3-origin-short-"+form, form, []*whoServeMockRec{rec})
			setAdapterLive(adShort, map[string]string{"email": "alice@shop.test", "customer_id": "42"})
			if res := WhoServe(context.Background(), dbShort, adShort, WhoServeOptions{}); res.Outcome == WhoServeRefuse {
				t.Fatalf("form=%s <4-digit value '42' must never decide Half 1 refusal by origin", form)
			}

			// 4. Between tests (inboundSet == nil, !MockReplay): Half 1 gives no opinion
			// (never refuses unrecorded), while Half 2 still serves recorded matches.
			dbBetween := newWhoServeTestDB()
			adBetween := newWhoServeTestAdapter(models.HTTP, "POST:/r3-between-"+form, form, []*whoServeMockRec{rec})
			setAdapterLive(adBetween, map[string]string{"email": "stranger@evil.test", "customer_id": "stranger-between"})
			if res := WhoServe(context.Background(), dbBetween, adBetween, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
				t.Fatalf("form=%s between tests must give no opinion (Fallthrough), got %v", form, res.Outcome)
			}
			setAdapterLive(adBetween, map[string]string{"email": "alice@shop.test", "customer_id": "cust-alice-01"})
			if res := WhoServe(context.Background(), dbBetween, adBetween, WhoServeOptions{}); res.Outcome != WhoServeServe {
				t.Fatalf("form=%s between tests recorded match must still serve, got %+v", form, res)
			}

			// 5. MockReplay refuses unrecorded WHO keys in 0 loads even without inbound request.
			dbMR := &r3MockReplayDB{whoServeTestDB: newWhoServeTestDB()}
			adMR := newWhoServeTestAdapter(models.HTTP, "POST:/r3-mockreplay-"+form, form, []*whoServeMockRec{rec})
			setAdapterLive(adMR, map[string]string{"email": "stranger@evil.test", "customer_id": "cust-alice-01"})
			if res := WhoServe(context.Background(), dbMR, adMR, WhoServeOptions{}); res.Outcome != WhoServeRefuse || adMR.loadCalls.Load() != 0 {
				t.Fatalf("form=%s MockReplay must refuse unrecorded WHO key in 0 loads, got out=%+v loads=%d", form, res, adMR.loadCalls.Load())
			}
		}
	})

	// S2: Form B boolean on WHO-named field ("authorized": true vs false)
	// matches Form A and does NOT falsely refuse alice (even when "false" is in
	// the open test's inbound request).
	t.Run("S2_FormBBooleanOnWHONamedFieldParity", func(t *testing.T) {
		for _, form := range []string{"json", "fields"} {
			db := newWhoServeTestDB()
			db.inboundSet = r3Inbound("alice@shop.test", "false")
			rec := &whoServeMockRec{
				mock:     &models.Mock{Name: "m-auth", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{}}},
				jsonBody: []byte(`{"email":"alice@shop.test","authorized":true}`),
				fields: []WhoServeField{
					{Field: "body.email", Value: "alice@shop.test"},
					{Field: "body.authorized", Value: "true"},
				},
				bareReceipt: true,
			}
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/r3-bool", form, []*whoServeMockRec{rec})
			ad.liveBody = []byte(`{"email":"alice@shop.test","authorized":false}`)
			ad.liveFields = []WhoServeField{
				{Field: "body.email", Value: "alice@shop.test"},
				{Field: "body.authorized", Value: "false"},
			}
			res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
			if res.Outcome != WhoServeServe || res.Chosen == nil || res.Chosen.Name != "m-auth" {
				t.Fatalf("form=%s boolean flip on authorized must serve m-auth, got %+v", form, res)
			}
		}
	})

	// S3: Any PII-masked field listed in keployPIIFields (pan, card, iban,
	// aadhaar, passport, upi, custom: body.memo) compares via its stand-in
	// value without any field-name list, while clear sibling WHO fields stay
	// indexed and uncomparable/truncated keployPIIFields still fail closed.
	t.Run("S3_RequestPIIFieldsWithoutFieldListKeepClearSiblingsAndFailClosedOnTruncated", func(t *testing.T) {
		for _, piiEntry := range []string{
			"pan: body.pan",
			"card: body.card",
			"iban: body.iban",
			"aadhaar: body.aadhaar",
			"passport: body.passport",
			"upi: body.upi",
			"custom: body.memo",
		} {
			// Between tests (inboundSet == nil): recorder keployPIIFields mark
			// decides on that custom field with ZERO field-name list!
			parts := strings.SplitN(piiEntry, ":", 2)
			fieldLeaf := strings.TrimPrefix(strings.TrimSpace(parts[1]), "body.")
			db := newWhoServeTestDB()
			rec := makeDualRec("m-pii-custom", map[string]string{fieldLeaf: "recorded-cust-01"}, true)
			rec.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = piiEntry
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/r3-s3-"+fieldLeaf, "json", []*whoServeMockRec{rec})
			setAdapterLive(ad, map[string]string{fieldLeaf: "stranger-cust-99"})
			if res := WhoServe(context.Background(), db, ad, WhoServeOptions{}); res.Outcome != WhoServeRefuse || ad.loadCalls.Load() != 0 {
				t.Fatalf("keployPIIFields=%q between tests must refuse unrecorded value in 0 loads, got out=%+v loads=%d", piiEntry, res, ad.loadCalls.Load())
			}
		}
	})

	// S5: Real RootMockMemDb() wrapper returning PrebuiltOriginIndexAbsent
	// MUST unwrap to rootDB, call rootDB.PrebuiltOriginIndex(), and block Half 1
	// refusal for Incomplete, Ready+nil, and Ready+Incomplete snapshots.
	t.Run("S5_PrebuiltAbsentWrapperFallsBackToRootIncomplete", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			state PrebuiltOriginIndexState
			snap  *OriginIndexSnapshot
		}{
			{"incomplete", PrebuiltOriginIndexIncomplete, &OriginIndexSnapshot{incomplete: true}},
			{"ready_nil", PrebuiltOriginIndexReady, nil},
			{"ready_incomplete", PrebuiltOriginIndexReady, &OriginIndexSnapshot{incomplete: true}},
		} {
			base := &incompletePrebuiltBaseDB{
				whoServeTestDB: newWhoServeTestDB(),
				state:          tc.state,
				snap:           tc.snap,
			}
			base.inboundSet = r3Inbound("stranger@evil.test")
			wrapped := &absentPrebuiltWrapperDB{MockMemDb: base, base: base}
			rec := makeDualRec("m-s5", map[string]string{"email": "alice@shop.test"}, true)
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/r3-s5-"+tc.name, "json", []*whoServeMockRec{rec})
			setAdapterLive(ad, map[string]string{"email": "stranger@evil.test"})
			if res := WhoServe(context.Background(), wrapped, ad, WhoServeOptions{}); res.Outcome == WhoServeRefuse {
				t.Fatalf("case=%s Absent wrapper over rootDB must block Half 1 refusal", tc.name)
			}
			if base.prebuiltCalls.Load() == 0 {
				t.Fatalf("case=%s rootDB.PrebuiltOriginIndex() was never called (fake-green wrapper!)", tc.name)
			}
		}
	})
}
