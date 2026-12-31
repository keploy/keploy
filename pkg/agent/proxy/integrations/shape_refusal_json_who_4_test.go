package integrations

import (
	"fmt"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
)

func TestExtractJSONWHOPlaces_3(t *testing.T) {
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

	// S1: Filter value array [null, "c1"] and ["c1", null] must fail closed
	// (Complete=false), never silently skipping null.
	t.Run("S1_filter_array_with_null_fails_closed_both_orders", func(t *testing.T) {
		for _, body := range []string{
			`{"filters":[{"field":"customer_id","value":[null,"c1"]}]}`,
			`{"filters":[{"field":"customer_id","value":["c1",null]}]}`,
		} {
			res := ExtractJSONWHOPlaces([]byte(body), JSONWHOExtractOptions{PathPrefix: "body"})
			if res.Complete {
				t.Fatalf("S1: filter array %s must fail closed (Complete=false), got %+v", body, res)
			}
		}
	})

	// S2: A mark on filters[0].value or filters[0].field must never emit
	// derived filters[].customer_id unmarked.
	t.Run("S2_marked_filter_value_or_field_never_leaks_unmarked_who", func(t *testing.T) {
		body := []byte(`{"filters":[{"field":"customer_id","value":"c1"}]}`)

		resValMark := ExtractJSONWHOPlaces(body, JSONWHOExtractOptions{
			PathPrefix:   "body",
			MarkedFields: map[string]struct{}{"body.filters[0].value": {}},
		})
		if resValMark.Complete && (hasKey(resValMark, "body.filters[].customer_id", "c1", true) || !hasMark(resValMark, "body.filters[].customer_id")) {
			t.Fatalf("S2: mark on body.filters[0].value must cover derived customer_id or fail closed, got %+v", resValMark)
		}

		resFieldMark := ExtractJSONWHOPlaces(body, JSONWHOExtractOptions{
			PathPrefix:   "body",
			MarkedFields: map[string]struct{}{"body.filters[0].field": {}},
		})
		if resFieldMark.Complete && hasKey(resFieldMark, "body.filters[].customer_id", "c1", true) {
			t.Fatalf("S2: mark on body.filters[0].field must never emit unmarked customer_id, got %+v", resFieldMark)
		}

		resArrValMark := ExtractJSONWHOPlaces([]byte(`{"filters":[{"field":"customer_id","value":["c1","c2"]}]}`), JSONWHOExtractOptions{
			PathPrefix:   "body",
			MarkedFields: map[string]struct{}{"body.filters[0].value": {}},
		})
		if resArrValMark.Complete && hasKey(resArrValMark, "body.filters[].customer_id[]", "c1", true) {
			t.Fatalf("S2: mark on body.filters[0].value must cover derived array customer_id[], got %+v", resArrValMark)
		}
	})

	// S3: <=4KiB non-JSON MessageBody/raw_body/payloadData, JSON payloadData,
	// PII "email: data", and >64-space oversized JSON text must never silently
	// drop WHO with Complete=true.
	t.Run("S3_non_json_inner_envelopes_payloaddata_email_data_and_padded_json", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{"non_json_messagebody", `{"QueueUrl":"https://sqs/q","MessageBody":"email=alice@shop.test"}`},
			{"non_json_raw_body", `{"raw_body":"customer_id=cust-99"}`},
			{"non_json_payloaddata", `{"payloadData":"eyJlbWFpbCI6ImFsaWNlQHNob3AudGVzdCJ9"}`},
		} {
			res := ExtractJSONWHOPlaces([]byte(tc.body), JSONWHOExtractOptions{PathPrefix: "body"})
			if res.Complete {
				t.Fatalf("S3 %s: opaque non-JSON inner body must fail closed (Complete=false), got %+v", tc.name, res)
			}
		}

		// JSON payloadData must unwrap and extract inner WHO.
		resPD := ExtractJSONWHOPlaces([]byte(`{"payloadData":"{\"email\":\"alice@shop.test\"}"}`), JSONWHOExtractOptions{PathPrefix: "body"})
		if !resPD.Complete || !hasKey(resPD, "body.payloaddata.email", "alice@shop.test", true) {
			t.Fatalf("S3 payloadData JSON must unwrap email, got %+v", resPD)
		}

		// PIIFieldsRaw "email: data" must match literal JSON key "data" (not whole-body).
		resData := ExtractJSONWHOPlaces([]byte(`{"data":"alice@shop.test"}`), JSONWHOExtractOptions{
			PathPrefix:   "body",
			PIIFieldsRaw: "email: data",
		})
		if !resData.Complete || !hasKey(resData, "body.data", "alice@shop.test", true) {
			t.Fatalf("S3 PII email: data must extract body.data as WHO, got %+v", resData)
		}

		// Oversized JSON text preceded by >64 spaces must still fail closed.
		paddedJSON := strings.Repeat(" ", 80) + fmt.Sprintf(`{"email":"alice@shop.test","pad":%q}`, strings.Repeat("a", 5000))
		outer := fmt.Sprintf(`{"note":%q}`, paddedJSON)
		resPad := ExtractJSONWHOPlaces([]byte(outer), JSONWHOExtractOptions{PathPrefix: "body"})
		if resPad.Complete {
			t.Fatalf("S3 >64-space oversized JSON text must fail closed (Complete=false), got %+v", resPad)
		}
	})

	// S4: Braced UUIDs, 0x-hex, and digit-split non-WHO prefixes (job1acc2-)
	// must NOT match IsWHOValuePrefix; cust12345a must still match.
	t.Run("S4_braced_uuid_0x_hex_job1acc2_and_cust12345a", func(t *testing.T) {
		for _, val := range []string{
			"{2ef5acc8-0351-47b8-a812-b80ceb3a79c9}",
			"0x2ef5acc8-0351-47b8-a812-b80ceb3a79c9",
			"0xacc01234deadbeef",
			"job1acc2-order-99",
		} {
			if mocknoise.IsWHOValuePrefix(val) {
				t.Fatalf("S4: IsWHOValuePrefix(%q) = true, want false", val)
			}
		}
		for _, val := range []string{
			"cust12345a",
			"user99b",
			"acc-42",
			"acc_99",
		} {
			if !mocknoise.IsWHOValuePrefix(val) {
				t.Fatalf("S4: IsWHOValuePrefix(%q) = false, want true", val)
			}
		}
	})
}

func TestExtractJSONWHOPlaces_R4CountInvariant(t *testing.T) {
	// Verify countRawJSONValues matches exact scalar counts on valid containers
	// and rejects non-container, truncated, and trailing JSON.
	for _, tc := range []struct {
		body    string
		wantN   int
		wantOK  bool
		wantCmp bool
	}{
		{`{}`, 0, true, true},
		{`[]`, 0, true, true},
		{`{"email":"a@b.test","n":null,"arr":[1,true,"x"]}`, 5, true, true},
		{`{"email":"a@b.test"} trailing`, 0, false, false},
		{`{"email":"a@b.test"`, 0, false, false},
		{`"plain-scalar"`, 0, false, false},
		{`not-json`, 0, false, false},
	} {
		n, ok := countRawJSONValues([]byte(tc.body), defaultJSONWHOMaxDepth, defaultJSONWHOMaxTokens)
		if ok != tc.wantOK || n != tc.wantN {
			t.Fatalf("countRawJSONValues(%q) = (%d, %v), want (%d, %v)", tc.body, n, ok, tc.wantN, tc.wantOK)
		}
		res := ExtractJSONWHOPlaces([]byte(tc.body), JSONWHOExtractOptions{PathPrefix: "body"})
		if res.Complete != tc.wantCmp {
			t.Fatalf("ExtractJSONWHOPlaces(%q).Complete = %v, want %v", tc.body, res.Complete, tc.wantCmp)
		}
	}
}
