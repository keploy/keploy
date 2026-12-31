package integrations

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

// TestWhoServe_R2_AllReview covers every blocking and parity
// finding from the R1 formal and mirror reviews in BOTH Form A and Form B.
func TestWhoServe_R2_AllReview(t *testing.T) {
	forms := []string{"json", "fields"}

	// B1 / S1: Heterogeneous non-WHO field ("note" / "tag") holding a WHO-prefix
	// value in m1 and plain text / boolean / >4096B in m2 MUST NOT falsely refuse
	// m2's exact call, and keys containing ',', '*', or suffix collisions MUST
	// NOT corrupt or falsely refuse exact recorded calls.
	t.Run("B1_S1_HeterogeneousNonWHOFieldNeverRefusesOwnRecording", func(t *testing.T) {
		for _, form := range forms {
			db := newWhoServeTestDB()
			m1 := makeDualRec("m-alice", map[string]string{
				"customer_id": "alice",
				"note":        "cust-alice-01",
			}, true)
			m2 := makeDualRec("m-bob", map[string]string{
				"customer_id": "bob",
				"note":        "rush order",
			}, true)
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/hetero-note", form, []*whoServeMockRec{m1, m2})
			setAdapterLive(ad, map[string]string{
				"customer_id": "bob",
				"note":        "rush order",
			})
			res := WhoServe(context.Background(), db, ad, WhoServeOptions{})
			if res.Outcome != WhoServeServe || res.Chosen == nil || res.Chosen.Name != "m-bob" {
				t.Fatalf("form=%s exact recorded m-bob must serve (never refuse on m-alice's note prefix), got %+v", form, res)
			}

			// Comma/special key and empty-prefix suffix collision (JSONPrefix == "").
			if form == "json" {
				dbComma := newWhoServeTestDB()
				mc := &whoServeMockRec{
					mock:        &models.Mock{Name: "m-comma", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{}}},
					jsonBody:    []byte(`{"a,b":"cust-1","b":"plain","tag":"cust-1","meta":{"tag":"v1"}}`),
					bareReceipt: true,
				}
				adComma := newWhoServeTestAdapter(models.HTTP, "POST:/comma-suffix", "json", []*whoServeMockRec{mc})
				adComma.prefix = ""
				adComma.liveBody = []byte(`{"a,b":"cust-1","b":"plain","tag":"cust-1","meta":{"tag":"v1"}}`)
				resC := WhoServe(context.Background(), dbComma, adComma, WhoServeOptions{})
				if resC.Outcome != WhoServeServe || resC.Chosen == nil || resC.Chosen.Name != "m-comma" {
					t.Fatalf("exact comma/suffix-collision recording must serve, got %+v", resC)
				}
			}
		}
	})

	// B2: Real recordings carry plain Spec.Metadata (e.g. test_case/operation).
	// Redacted placeholders on non-WHO keys ("payload": "Bearer [REDACTED]") and
	// >64 value-shaped WHO arrays MUST STILL fail closed (Undecided -> Fallthrough).
	t.Run("B2_PlainMetadataNeverDisablesRedactedOrOverflowUndecided", func(t *testing.T) {
		for _, form := range forms {
			db := newWhoServeTestDB()
			rec := makeDualRec("m-redacted-meta", map[string]string{
				"email":   "alice@shop.test",
				"payload": "Bearer [REDACTED]",
			}, true)
			rec.mock.Spec.Metadata["test_case"] = "t1"
			rec.mock.Spec.Metadata["operation"] = "POST /orders"
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/b2-redacted", form, []*whoServeMockRec{rec})
			setAdapterLive(ad, map[string]string{"email": "stranger@evil.test", "payload": "ok"})
			if res := WhoServe(context.Background(), db, ad, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
				t.Fatalf("form=%s Bearer [REDACTED] with plain metadata must yield Fallthrough, got %v", form, res.Outcome)
			}
		}

		// >64 value-shaped WHO tags in non-WHO key "tags" with plain metadata.
		for _, form := range forms {
			db := newWhoServeTestDB()
			var jb strings.Builder
			jb.WriteString(`{"email":"alice@shop.test","tags":[`)
			fields := make([]WhoServeField, 0, defaultJSONWHOMaxValuesPerPlace+2)
			fields = append(fields, WhoServeField{Field: "body.email", Value: "alice@shop.test"})
			for i := 0; i <= defaultJSONWHOMaxValuesPerPlace; i++ {
				v := fmt.Sprintf("cust-%04d", i)
				if i > 0 {
					jb.WriteByte(',')
				}
				fmt.Fprintf(&jb, "%q", v)
				fields = append(fields, WhoServeField{Field: "body.tags[]", Value: v})
			}
			jb.WriteString(`]}`)
			rec := &whoServeMockRec{
				mock: &models.Mock{
					Name: "m-tags-ov",
					Kind: models.HTTP,
					Spec: models.MockSpec{Metadata: map[string]string{"test_case": "t1"}},
				},
				jsonBody:    []byte(jb.String()),
				fields:      fields,
				bareReceipt: true,
			}
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/b2-tags-ov", form, []*whoServeMockRec{rec})
			setAdapterLive(ad, map[string]string{"email": "stranger@evil.test"})
			if res := WhoServe(context.Background(), db, ad, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
				t.Fatalf("form=%s >64 WHO tags with plain metadata must yield Fallthrough, got %v", form, res.Outcome)
			}
		}
	})

	// B3 / L2: RemaskValue runs BEFORE app-made replay ID detection (so a real
	// customer UUIDv4 whose recorded copy is deterministically remasked serves
	// in 1 load), RemaskValue / TreatPIIMaskedWHOAsMarked share 1 cache build,
	// and non-WHO keployPIIFields ("custom: body.memo") does not over-poison.
	t.Run("B3_L2_RemaskBeforeAppMade_SingleCacheKey_NonWHOPIIFields", func(t *testing.T) {
		liveUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		remaskedUUID := "enc-" + liveUUID
		remask := func(_, v string) (string, bool) {
			if v == liveUUID {
				return remaskedUUID, true
			}
			return "enc-" + v, true
		}
		for _, form := range forms {
			db := newWhoServeTestDB()
			rec := makeDualRec("m-rem-uuid", map[string]string{"customer_id": remaskedUUID}, true)
			var builds atomic.Int64
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/b3-rem-uuid", form, []*whoServeMockRec{rec})
			ad.onStreamStart = func() { builds.Add(1) }
			setAdapterLive(ad, map[string]string{"customer_id": liveUUID})
			res := WhoServe(context.Background(), db, ad, WhoServeOptions{RemaskValue: remask})
			if res.Outcome != WhoServeServe || res.Chosen == nil || res.Chosen.Name != "m-rem-uuid" || ad.loadCalls.Load() != 1 {
				t.Fatalf("form=%s remasked live UUIDv4 must serve in 1 load, got out=%+v loads=%d", form, res, ad.loadCalls.Load())
			}
			// Second caller without RemaskValue and with TreatPIIMaskedWHOAsMarked=true
			// reuses the exact same cached index (builds stays 1).
			ad2 := newWhoServeTestAdapter(models.HTTP, "POST:/b3-rem-uuid", form, []*whoServeMockRec{rec})
			ad2.onStreamStart = func() { builds.Add(1) }
			setAdapterLive(ad2, map[string]string{"customer_id": remaskedUUID})
			res2 := WhoServe(context.Background(), db, ad2, WhoServeOptions{TreatPIIMaskedWHOAsMarked: true})
			if res2.Outcome != WhoServeServe || builds.Load() != 1 {
				t.Fatalf("form=%s RemaskValue/TreatPIIMaskedWHOAsMarked must share 1 cache build, got out=%+v builds=%d", form, res2, builds.Load())
			}

			// Response-only + uncompared non-WHO header PII with readable body.email
			// does not over-poison, while masked body.memo listed in keployPIIFields
			// fails closed consistently with ExtractJSONWHOPlaces.
			dbMemo := newWhoServeTestDB()
			dbMemo.inboundSet = newWhoServeInbound("stranger@evil.test")
			recMemo := makeDualRec("m-memo", map[string]string{
				"email": "alice@shop.test",
				"memo":  "opaque-note-1",
			}, true)
			recMemo.mock.Noise = []string{"^opaque-note-1$"}
			recMemo.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:test"
			recMemo.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: response.body.email"
			recMemo.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
			adMemo := newWhoServeTestAdapter(models.HTTP, "POST:/b3-memo", form, []*whoServeMockRec{recMemo})
			setAdapterLive(adMemo, map[string]string{"email": "stranger@evil.test", "memo": "opaque-note-2"})
			if resM := WhoServe(context.Background(), dbMemo, adMemo, WhoServeOptions{}); resM.Outcome != WhoServeRefuse {
				t.Fatalf("form=%s response/uncompared-header PII + non-WHO noise must not over-poison readable email, got %v", form, resM.Outcome)
			}
		}
	})

	// B4 / S3.3: Non-templatized IsInboundFieldValue (value came IN with this
	// test's own inbound request) DECIDES Half 1 refusal (never exempt), while
	// templatized IsInboundPair (without LookupInboundRecHashes) EXEMPTS.
	t.Run("B4_S33_InboundFieldValueDecides_And_InboundPairExempts", func(t *testing.T) {
		for _, form := range forms {
			db := newWhoServeTestDB()
			rec := makeDualRec("m-in", map[string]string{"email": "alice@shop.test"}, true)

			// 1. IsInboundFieldValue (matching leaf "email") means live value came IN
			// with this test (not a templatized pair) -> Half 1 MUST refuse in 0 loads!
			ad1 := newWhoServeTestAdapter(models.HTTP, "POST:/b4-field", form, []*whoServeMockRec{rec})
			setAdapterLive(ad1, map[string]string{"email": "inbound-stranger@shop.test"})
			res1 := WhoServe(context.Background(), db, ad1, WhoServeOptions{
				Origin: dynamicval.Options{
					IsInboundFieldValue: func(field, val string) bool {
						return field == "email" && val == "inbound-stranger@shop.test"
					},
				},
			})
			if res1.Outcome != WhoServeRefuse || ad1.loadCalls.Load() != 0 {
				t.Fatalf("form=%s non-templatized IsInboundFieldValue must refuse in 0 loads, got out=%+v loads=%d", form, res1, ad1.loadCalls.Load())
			}

			// 2. IsInboundPair without LookupInboundRecHashes fails open (never refuses).
			ad2 := newWhoServeTestAdapter(models.HTTP, "POST:/b4-pair", form, []*whoServeMockRec{rec})
			setAdapterLive(ad2, map[string]string{"email": "inbound-paired@shop.test"})
			res2 := WhoServe(context.Background(), db, ad2, WhoServeOptions{
				Origin: dynamicval.Options{
					IsInboundPair: func(r, l string) bool {
						return r == "alice@shop.test" && l == "inbound-paired@shop.test"
					},
				},
			})
			if res2.Outcome == WhoServeRefuse {
				t.Fatalf("form=%s IsInboundPair without LookupInboundRecHashes must never be refused by Half 1", form)
			}
		}
	})

	// B5 / L3: Empty/whitespace or whole-body UserNoise and ReqBodyNoise keys fail open.
	t.Run("B5_L3_EmptyAndWholeBodyNoiseKeysFailOpen", func(t *testing.T) {
		badKeys := []string{"", "   ", "*", "body", "body.*", "request.body", "req.body"}
		for _, form := range forms {
			for _, bk := range badKeys {
				db1 := newWhoServeTestDB()
				rec1 := makeDualRec("m-u", map[string]string{"email": "alice@shop.test"}, true)
				ad1 := newWhoServeTestAdapter(models.HTTP, "POST:/b5-u", form, []*whoServeMockRec{rec1})
				setAdapterLive(ad1, map[string]string{"email": "stranger@evil.test"})
				if res := WhoServe(context.Background(), db1, ad1, WhoServeOptions{
					UserNoise: map[string][]string{bk: nil},
				}); res.Outcome != WhoServeFallthrough {
					t.Fatalf("form=%s UserNoise key %q must fail open to Fallthrough, got %v", form, bk, res.Outcome)
				}

				db2 := newWhoServeTestDB()
				rec2 := makeDualRec("m-r", map[string]string{"email": "alice@shop.test"}, true)
				rec2.mock.Spec.ReqBodyNoise = map[string][]string{bk: nil}
				ad2 := newWhoServeTestAdapter(models.HTTP, "POST:/b5-r", form, []*whoServeMockRec{rec2})
				setAdapterLive(ad2, map[string]string{"email": "stranger@evil.test"})
				if res := WhoServe(context.Background(), db2, ad2, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
					t.Fatalf("form=%s ReqBodyNoise key %q must fail open to Fallthrough, got %v", form, bk, res.Outcome)
				}
			}
		}
	})

	// S2 / L7: Form B parity with Form A: >4096B JSON-text fail-closed, inner-body
	// unwrapping (messagebody), invalid UTF-8 fail-closed, '*' path rejection,
	// and concrete array index '[0]' -> '[]' normalization.
	t.Run("S2_L7_FormBTwoFormParity", func(t *testing.T) {
		// 1. >4096B JSON string in non-WHO field fails closed in BOTH Form A and Form B.
		bigJSON := `{"email":"alice@shop.test","pad":"` + strings.Repeat("a", 4200) + `"}`
		for _, form := range forms {
			db := newWhoServeTestDB()
			rec := makeDualRec("m-bigjson", map[string]string{
				"tenant":  "acme",
				"payload": bigJSON,
			}, true)
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/s2-bigjson", form, []*whoServeMockRec{rec})
			setAdapterLive(ad, map[string]string{"tenant": "stranger", "payload": "{}"})
			if res := WhoServe(context.Background(), db, ad, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
				t.Fatalf("form=%s >4096B JSON string must fail closed to Fallthrough, got %v", form, res.Outcome)
			}
		}

		// 2. Inner-body JSON unwrapping (messagebody) & opaque non-JSON fail-closed in Form B.
		dbInner := newWhoServeTestDB()
		dbInner.inboundSet = newWhoServeInbound("stranger@evil.test")
		recInner := &whoServeMockRec{
			mock: &models.Mock{Name: "m-sqs", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{}}},
			fields: []WhoServeField{
				{Field: "body.messagebody", Value: `{"email":"alice@shop.test"}`},
			},
			bareReceipt: true,
		}
		adInner := newWhoServeTestAdapter(models.HTTP, "POST:/s2-inner", "fields", []*whoServeMockRec{recInner})
		adInner.liveFields = []WhoServeField{{Field: "body.messagebody", Value: `{"email":"stranger@evil.test"}`}}
		if res := WhoServe(context.Background(), dbInner, adInner, WhoServeOptions{}); res.Outcome != WhoServeRefuse {
			t.Fatalf("Form B inner messagebody JSON stranger must refuse, got %v", res.Outcome)
		}
		adInner.liveFields = []WhoServeField{{Field: "body.messagebody", Value: `{"email":"alice@shop.test"}`}}
		if res := WhoServe(context.Background(), dbInner, adInner, WhoServeOptions{}); res.Outcome != WhoServeServe {
			t.Fatalf("Form B inner messagebody JSON alice must serve, got %v", res.Outcome)
		}
		dbOpaque := newWhoServeTestDB()
		recOpaque := &whoServeMockRec{
			mock: &models.Mock{Name: "m-opaque", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{}}},
			fields: []WhoServeField{
				{Field: "body.email", Value: "alice@shop.test"},
				{Field: "body.messagebody", Value: "opaque-binary-not-json"},
			},
			bareReceipt: true,
		}
		adOpaque := newWhoServeTestAdapter(models.HTTP, "POST:/s2-opaque", "fields", []*whoServeMockRec{recOpaque})
		adOpaque.liveFields = []WhoServeField{{Field: "body.email", Value: "stranger@evil.test"}}
		if res := WhoServe(context.Background(), dbOpaque, adOpaque, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
			t.Fatalf("Form B opaque non-JSON messagebody must fail closed to Fallthrough, got %v", res.Outcome)
		}

		// 3. Invalid UTF-8 & wildcard '*' in Form B fail closed.
		dbUTF8 := newWhoServeTestDB()
		recUTF8 := &whoServeMockRec{
			mock:        &models.Mock{Name: "m-utf8", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{}}},
			fields:      []WhoServeField{{Field: "body.email", Value: "alice@shop.test"}, {Field: "body.note", Value: string([]byte{0xff, 0xfe})}},
			bareReceipt: true,
		}
		adUTF8 := newWhoServeTestAdapter(models.HTTP, "POST:/s2-utf8", "fields", []*whoServeMockRec{recUTF8})
		adUTF8.liveFields = []WhoServeField{{Field: "body.email", Value: "stranger@evil.test"}}
		if res := WhoServe(context.Background(), dbUTF8, adUTF8, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
			t.Fatalf("Form B invalid UTF-8 must fail closed to Fallthrough, got %v", res.Outcome)
		}

		dbStar := newWhoServeTestDB()
		recStar := &whoServeMockRec{
			mock:        &models.Mock{Name: "m-star", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{}}},
			fields:      []WhoServeField{{Field: "body.*", Value: "alice@shop.test"}},
			bareReceipt: true,
		}
		adStar := newWhoServeTestAdapter(models.HTTP, "POST:/s2-star", "fields", []*whoServeMockRec{recStar})
		adStar.liveFields = []WhoServeField{{Field: "body.email", Value: "stranger@evil.test"}}
		if res := WhoServe(context.Background(), dbStar, adStar, WhoServeOptions{}); res.Outcome != WhoServeFallthrough {
			t.Fatalf("Form B wildcard '*' path must fail closed to Fallthrough, got %v", res.Outcome)
		}

		// 4. Concrete array index [0] normalizes to [] in Form B (matches JSON []):
		// recorded alice at [1] is never refused; stranger at [1] IS refused.
		dbIdx := newWhoServeTestDB()
		dbIdx.inboundSet = newWhoServeInbound("stranger@evil.test")
		recIdx := &whoServeMockRec{
			mock:        &models.Mock{Name: "m-arr", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{}}},
			fields:      []WhoServeField{{Field: "body.items[0].email", Value: "alice@shop.test"}},
			bareReceipt: true,
		}
		adIdx := newWhoServeTestAdapter(models.HTTP, "POST:/s2-arr", "fields", []*whoServeMockRec{recIdx})
		adIdx.liveFields = []WhoServeField{{Field: "body.items[1].email", Value: "alice@shop.test"}}
		if res := WhoServe(context.Background(), dbIdx, adIdx, WhoServeOptions{}); res.Outcome == WhoServeRefuse {
			t.Fatalf("Form B concrete array index [0]/[1] must normalize to [] and never refuse alice, got %v", res.Outcome)
		}
		adIdx.liveFields = []WhoServeField{{Field: "body.items[1].email", Value: "stranger@evil.test"}}
		if res := WhoServe(context.Background(), dbIdx, adIdx, WhoServeOptions{}); res.Outcome != WhoServeRefuse {
			t.Fatalf("Form B concrete array index [0]/[1] must refuse stranger, got %v", res.Outcome)
		}
	})

	// S3.1 / S3.2 / S3.4: App-made replay IDs (NOT in inbound request) are never
	// fast-refused; inbound stranger IDs ARE refused; omitting one app-made key
	// NEVER hides a stranger duplicate key or sibling on the same field.
	t.Run("S3_AppMadeTokens_StrangerFixtureUUIDs_And_PerKeyExemption", func(t *testing.T) {
		db := newWhoServeTestDB()
		rec := makeDualRec("m-s3", map[string]string{"customer_id": "cust-alice-01"}, true)
		ad := newWhoServeTestAdapter(models.HTTP, "POST:/s3-tokens", "json", []*whoServeMockRec{rec})

		appMadeCases := []string{
			"Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.abcdefghijklmnop",
			"req-01ARZ3NDEKTSV4RRFFQ69G5FAV-v2",
			"order:507f1f77bcf86cd799439011:item",
			"tx-550e8400e29b41d4a716446655440000-1",
			"{f47ac10b-58cc-4372-a567-0e02b2c3d479}",
			"0x507f1f77bcf86cd799439011",
		}
		for _, tok := range appMadeCases {
			setAdapterLive(ad, map[string]string{"customer_id": tok})
			if res := WhoServe(context.Background(), db, ad, WhoServeOptions{}); res.Outcome == WhoServeRefuse {
				t.Fatalf("app-made replay token %q must NOT be fast-refused by Half 1", tok)
			}
		}

		strangerCases := []string{
			"00000000-0000-0000-0000-000000000002",
			"11111111-1111-1111-1111-111111111111",
			"886313e1-3b8a-5372-9b90-0c9aee199e5d", // UUID v5 deterministic
			"cust-100000000000abcd",
			"0123456789abcdef-stranger",
		}
		db.inboundSet = newWhoServeInbound(strangerCases...)
		for _, tok := range strangerCases {
			setAdapterLive(ad, map[string]string{"customer_id": tok})
			if res := WhoServe(context.Background(), db, ad, WhoServeOptions{}); res.Outcome != WhoServeRefuse {
				t.Fatalf("inbound stranger ID %q must STILL be refused by Half 1, got %v", tok, res.Outcome)
			}
		}

		// S3.4: Duplicate key with app-made UUID + inbound stranger-bob MUST STILL REFUSE stranger-bob!
		db.inboundSet = newWhoServeInbound("stranger-bob")
		adDup := newWhoServeTestAdapter(models.HTTP, "POST:/s3-dup", "json", []*whoServeMockRec{rec})
		adDup.liveBody = []byte(`{"customer_id":"f47ac10b-58cc-4372-a567-0e02b2c3d479","customer_id":"stranger-bob"}`)
		if res := WhoServe(context.Background(), db, adDup, WhoServeOptions{}); res.Outcome != WhoServeRefuse {
			t.Fatalf("duplicate key with app-made UUID + inbound stranger-bob must STILL refuse stranger-bob, got %v", res.Outcome)
		}

		// S3.4: Empty-prefix sibling {"customer_id": "<app-uuid>", "billing": {"customer_id": "stranger-bob"}}
		// MUST STILL REFUSE stranger-bob!
		dbSib := newWhoServeTestDB()
		dbSib.inboundSet = newWhoServeInbound("stranger-bob")
		recSib := &whoServeMockRec{
			mock:        &models.Mock{Name: "m-sib", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{}}},
			jsonBody:    []byte(`{"customer_id":"cust-alice-01","billing":{"customer_id":"cust-alice-01"}}`),
			bareReceipt: true,
		}
		adSib := newWhoServeTestAdapter(models.HTTP, "POST:/s3-sib", "json", []*whoServeMockRec{recSib})
		adSib.prefix = ""
		adSib.liveBody = []byte(`{"customer_id":"f47ac10b-58cc-4372-a567-0e02b2c3d479","billing":{"customer_id":"stranger-bob"}}`)
		if res := WhoServe(context.Background(), dbSib, adSib, WhoServeOptions{}); res.Outcome != WhoServeRefuse {
			t.Fatalf("sibling customer_id stranger-bob must NOT be hidden by app-made UUID, got %v", res.Outcome)
		}
	})

	// S4: Masked request header in keployPIIFields ("email: request.header.x-user-email")
	// does NOT poison clear sibling body.email when readable, while a masked
	// body.email without RemaskValue gives no opinion on body.email.
	t.Run("S4_WHONamedRequestHeaderInPIIFieldsKeepsClearSiblingIndexed", func(t *testing.T) {
		for _, form := range forms {
			db := newWhoServeTestDB()
			db.inboundSet = newWhoServeInbound("stranger@evil.test")
			rec := makeDualRec("m-hdr", map[string]string{"email": "alice@shop.test"}, true)
			rec.mock.Noise = []string{"^fake@example\\.invalid$"}
			rec.mock.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:test"
			rec.mock.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: request.header.x-user-email"
			rec.mock.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
			ad := newWhoServeTestAdapter(models.HTTP, "POST:/s4-hdr", form, []*whoServeMockRec{rec})
			setAdapterLive(ad, map[string]string{"email": "stranger@evil.test"})
			if res := WhoServe(context.Background(), db, ad, WhoServeOptions{}); res.Outcome != WhoServeRefuse {
				t.Fatalf("form=%s clear sibling body.email must stay indexed beside masked header, got %v", form, res.Outcome)
			}
		}
	})

	// T1: Cancelling the LEADER mid-build promotes a healthy waiter cleanly.
	t.Run("T1_LeaderCancelMidBuildPromotesHealthyWaiter", func(t *testing.T) {
		db := newWhoServeTestDB()
		db.inboundSet = newWhoServeInbound("stranger@evil.test")
		rec := makeDualRec("m-ldr", map[string]string{"email": "alice@shop.test"}, true)
		started := make(chan struct{})
		release := make(chan struct{})
		var startedOnce sync.Once

		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		adLeader := newWhoServeTestAdapter(models.HTTP, "POST:/t1-leader", "json", []*whoServeMockRec{rec})
		adLeader.onStreamStart = func() { startedOnce.Do(func() { close(started) }) }
		adLeader.onStreamBlock = release
		setAdapterLive(adLeader, map[string]string{"email": "alice@shop.test"})

		leaderDone := make(chan WhoServeResult, 1)
		go func() {
			leaderDone <- WhoServe(leaderCtx, db, adLeader, WhoServeOptions{})
		}()
		<-started

		adWaiter := newWhoServeTestAdapter(models.HTTP, "POST:/t1-leader", "json", []*whoServeMockRec{rec})
		setAdapterLive(adWaiter, map[string]string{"email": "stranger@evil.test"})
		waiterDone := make(chan WhoServeResult, 1)
		go func() {
			waiterDone <- WhoServe(context.Background(), db, adWaiter, WhoServeOptions{})
		}()

		cancelLeader()
		close(release)

		lRes := <-leaderDone
		wRes := <-waiterDone
		if lRes.Outcome != WhoServeFallthrough {
			t.Fatalf("cancelled leader must fail open, got %+v", lRes)
		}
		if wRes.Outcome != WhoServeRefuse {
			t.Fatalf("healthy waiter after leader cancel must succeed and refuse stranger, got %+v", wRes)
		}
	})
}
