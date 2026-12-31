package integrations

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

func TestExtractJSONWHOPlaces_2(t *testing.T) {
	hasKey := func(res JSONWHOExtractResult, field, val string, who bool) bool {
		for _, k := range res.Keys {
			if k.Field == field && k.Value == val && k.Who == who {
				return true
			}
		}
		return false
	}
	hasMark := func(res JSONWHOExtractResult, mark string) bool {
		for _, m := range res.MarkedFields {
			if m == mark {
				return true
			}
		}
		return false
	}

	// S1a: ExtractJSONWHOPlaces uses mocknoise.MaybeSamePlace so a concrete mark
	// on items[0].email marks items[1].email even when element 0 lacks email,
	// without over-broadening to items[] (sibling phone/customer_id stay clear).
	t.Run("S1_index_free_array_mark_and_pii_without_sibling_poison", func(t *testing.T) {
		resMark := ExtractJSONWHOPlaces(
			[]byte(`{"items":[{"note":"x"},{"email":"alice@shop.test","customer_id":"cust-1"}]}`),
			JSONWHOExtractOptions{
				PathPrefix:   "body",
				MarkedFields: map[string]struct{}{"body.items[0].email": {}},
			},
		)
		if !resMark.Complete || !hasMark(resMark, "body.items[].email") || hasKey(resMark, "body.items[].email", "alice@shop.test", true) {
			t.Fatalf("S1: items[0].email mark must cover element 1 email: %+v", resMark)
		}
		if hasMark(resMark, "body.items[]") || !hasKey(resMark, "body.items[].customer_id", "cust-1", true) {
			t.Fatalf("S1: items[0].email mark must NOT poison sibling customer_id via body.items[]: %+v", resMark)
		}

		// S1b: PIIFieldsRaw on items[0].mail matches element 1 mail when element 0 lacks mail.
		resPII := ExtractJSONWHOPlaces(
			[]byte(`{"items":[{"note":"x"},{"mail":"alice@shop.test"}]}`),
			JSONWHOExtractOptions{
				PathPrefix:   "body",
				PIIFieldsRaw: "email: body.items[0].mail",
			},
		)
		if !resPII.Complete || !hasKey(resPII, "body.items[].mail", "alice@shop.test", true) {
			t.Fatalf("S1: PII body.items[0].mail must match element 1 mail: %+v", resPII)
		}

		// S1c: ShapeRefusalIndex with MarkedFields: ["body.items[0].email"] queried with
		// unindexed "body.items[].email" must return Undecided (no false refusal).
		db := newShapeRefusalStructuralTestDB()
		rec := &models.Mock{Name: "r0", Kind: models.HTTP}
		built := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/s1-index-unindexed-query",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				visit(rec)
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				return ShapeRefusalRecordingFacts{
					Name:         m.Name,
					MarkedFields: []string{"body.items[0].email"},
					Keys:         []ShapeRefusalKey{{Field: "body.items[].email", Value: "alice@shop.test", Who: true}},
				}
			},
		})
		q := built.Index.Query([]ShapeRefusalKey{{Field: "body.items[].email", Value: "bob@shop.test", Who: true}}, true, nil)
		if q.Outcome != ShapeRefusalUndecided {
			t.Fatalf("S1: MarkedFields[body.items[0].email] queried with body.items[].email must return Undecided, got %+v", q)
		}
	})

	// S2: Marked filter array body.filters[0].customer_id must cover value:["c1","c2"].
	t.Run("S2_marked_filter_array_value_not_emitted_unmarked", func(t *testing.T) {
		res := ExtractJSONWHOPlaces(
			[]byte(`{"filters":[{"field":"customer_id","value":["c1","c2"]}]}`),
			JSONWHOExtractOptions{
				PathPrefix:   "body",
				MarkedFields: map[string]struct{}{"body.filters[0].customer_id": {}},
			},
		)
		if !res.Complete || !hasMark(res, "body.filters[].customer_id[]") || hasKey(res, "body.filters[].customer_id[]", "c1", true) {
			t.Fatalf("S2: body.filters[0].customer_id mark must cover value:[c1,c2]: %+v", res)
		}
		if !mocknoise.MatchNoiseFieldPath("body.filters[0].customer_id", "body.filters[0].customer_id[]") {
			t.Fatalf("S2: MatchNoiseFieldPath(body.filters[0].customer_id, body.filters[0].customer_id[]) must be true")
		}
	})

	// S3: Oversized (>4 KiB) SQS MessageBody / Aerospike raw_body must NEVER be
	// silently dropped with Complete=true & empty Keys/MarkedFields.
	t.Run("S3_oversized_messagebody_and_raw_body_never_silently_dropped", func(t *testing.T) {
		bigInner := fmt.Sprintf(`{"email":"alice@shop.test","pad":%q}`, strings.Repeat("a", 5000))
		sqsBody := fmt.Sprintf(`{"QueueUrl":"https://sqs/q","MessageBody":%q}`, bigInner)
		res := ExtractJSONWHOPlaces([]byte(sqsBody), JSONWHOExtractOptions{
			PathPrefix:   "body",
			PIIFieldsRaw: "email: request.body.MessageBody",
		})
		if !res.Complete {
			t.Fatalf("S3: >4KiB valid JSON MessageBody should stay Complete=true (unwrapped), got %+v", res)
		}
		if !hasKey(res, "body.messagebody.email", "alice@shop.test", true) && !hasMark(res, "body.messagebody") {
			t.Fatalf("S3: >4KiB MessageBody must extract email or mark body.messagebody, got %+v", res)
		}

		// Non-JSON >4 KiB raw_body must be marked (never silently dropped).
		rawBody := fmt.Sprintf(`{"raw_body":%q}`, strings.Repeat("z", 5000))
		resRaw := ExtractJSONWHOPlaces([]byte(rawBody), JSONWHOExtractOptions{PathPrefix: "body"})
		if resRaw.Complete && !hasMark(resRaw, "body.raw_body") {
			t.Fatalf("S3: >4KiB non-JSON raw_body must mark body.raw_body or fail closed, got %+v", resRaw)
		}
	})

	// S4: Nested MessageBody/raw_body at innerDepth == 2 must fail closed via leftOut
	// (Complete=false) rather than silently dropping.
	t.Run("S4_nested_messagebody_at_depth_limit_fails_closed_via_leftOut", func(t *testing.T) {
		nested := `{"MessageBody":"{\"MessageBody\":\"{\\\"MessageBody\\\":\\\"{\\\\\\\"email\\\\\\\":\\\\\\\"alice@shop.test\\\\\\\"}\\\"}\"}"}`
		res := ExtractJSONWHOPlaces([]byte(nested), JSONWHOExtractOptions{
			PathPrefix:   "body",
			PIIFieldsRaw: "email: request.body.MessageBody",
		})
		if res.Complete {
			t.Fatalf("S4: nested MessageBody past innerDepth cap must call leftOut (Complete=false), got %+v", res)
		}
	})

	// S5: Generic whole-body PII kinds ("pii: memcached", "custom: memcached")
	// must fail closed (Complete=false) rather than silently returning Complete=true.
	t.Run("S5_generic_whole_body_pii_kind_fails_closed", func(t *testing.T) {
		for _, rawPII := range []string{"pii: memcached", "custom: memcached", "secret: couchbase"} {
			r := ExtractJSONWHOPlaces([]byte(`{"secret_id":"s-123"}`), JSONWHOExtractOptions{
				PathPrefix:   "body",
				PIIFieldsRaw: rawPII,
			})
			if r.Complete {
				t.Fatalf("S5: generic whole-body PII %q must return Complete=false, got %+v", rawPII, r)
			}
		}
	})

	// S6: Filter object value:null + value:"c-live" or value:["c-live"] in EITHER
	// order must go through leftOut (Complete=false), never order-dependent.
	t.Run("S6_filter_null_conflict_fails_closed_both_orders_via_leftOut", func(t *testing.T) {
		for _, body := range []string{
			`{"filters":[{"field":"customer_id","value":"c-stale","value":null}]}`,
			`{"filters":[{"field":"customer_id","value":null,"value":"c-live"}]}`,
			`{"filters":[{"field":"customer_id","value":null,"value":["c-live"]}]}`,
		} {
			res := ExtractJSONWHOPlaces([]byte(body), JSONWHOExtractOptions{PathPrefix: "body"})
			if res.Complete {
				t.Fatalf("S6: conflicting null+value in %s must fail closed (Complete=false) via leftOut, got %+v", body, res)
			}
		}
	})

	// S7: >8 duplicate WHO field keys in one filter object must go through leftOut
	// (Complete=false) instead of silently dropping the 9th field.
	t.Run("S7_ninth_filter_field_fails_closed_via_leftOut", func(t *testing.T) {
		body := `{"field":"customer_id","field":"tenant_id","field":"org_id","field":"account_id","field":"merchant_id","field":"client_id","field":"user_id","field":"owner_id","field":"email","value":"alice@shop.test"}`
		res := ExtractJSONWHOPlaces([]byte(body), JSONWHOExtractOptions{PathPrefix: "body"})
		if res.Complete {
			t.Fatalf("S7: 9th WHO filter field must fail closed (Complete=false) via leftOut, got %+v", res)
		}
	})

	// L4: MaybeSamePlace must NOT conflate protobuf field 1 and field 2.
	t.Run("L4_maybe_same_place_keeps_protobuf_field_numbers_distinct", func(t *testing.T) {
		if mocknoise.MaybeSamePlace("body.1.email", "body.2.email") {
			t.Fatalf("L4: MaybeSamePlace(body.1.email, body.2.email) must be false")
		}
	})
}
