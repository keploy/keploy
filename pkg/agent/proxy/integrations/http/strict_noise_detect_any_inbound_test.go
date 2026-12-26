package http

import (
	"fmt"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
)

func buildRealInboundKnownSet(queryOrJSON map[string]string) *dynamicval.KnownSet {
	ks := dynamicval.NewKnownSet()
	for k, v := range queryOrJSON {
		ks.AddInboundFieldValue(k, v)
	}
	return ks
}

func TestStrictNoiseDetect_AnyInboundFieldValueVeto(t *testing.T) {
	cases := []struct {
		name          string
		recBody       string
		liveBody      string
		detected      map[string][]string
		inboundFields map[string]string
		wantOK        bool
	}{
		{
			name:          "shortnum_recorded_from_inbound_refused",
			recBody:       `{"order_no":8307,"city":"Pune"}`,
			liveBody:      `{"order_no":8411,"city":"Pune"}`,
			detected:      map[string][]string{"body.order_no": nil},
			inboundFields: map[string]string{"num": "8307"},
			wantOK:        false,
		},
		{
			name:          "shortcity_recorded_from_inbound_refused",
			recBody:       `{"place":"Goa","city":"Pune"}`,
			liveBody:      `{"place":"Leh","city":"Pune"}`,
			detected:      map[string][]string{"body.place": nil},
			inboundFields: map[string]string{"from": "Goa"},
			wantOK:        false,
		},
		{
			name:          "shortword_recorded_from_inbound_refused",
			recBody:       `{"tier":"vip","city":"Pune"}`,
			liveBody:      `{"tier":"reg","city":"Pune"}`,
			detected:      map[string][]string{"body.tier": nil},
			inboundFields: map[string]string{"kind": "vip"},
			wantOK:        false,
		},
		{
			name:          "mixnum_live_from_other_inbound_field_refused",
			recBody:       `{"order_no":8529,"city":"Pune"}`,
			liveBody:      `{"order_no":8647,"city":"Pune"}`,
			detected:      map[string][]string{"body.order_no": nil},
			inboundFields: map[string]string{"a": "8529", "b": "8647"},
			wantOK:        false,
		},
		{
			name:          "mixcity_live_from_other_inbound_field_refused",
			recBody:       `{"origin":"Diu","city":"Pune"}`,
			liveBody:      `{"origin":"Ooty","city":"Pune"}`,
			detected:      map[string][]string{"body.origin": nil},
			inboundFields: map[string]string{"src": "Diu", "dst": "Ooty"},
			wantOK:        false,
		},
		{
			name:          "samenum_live_from_inbound_refused",
			recBody:       `{"order_no":8713,"city":"Pune"}`,
			liveBody:      `{"order_no":8836,"city":"Pune"}`,
			detected:      map[string][]string{"body.order_no": nil},
			inboundFields: map[string]string{"order_no": "8713", "alt": "8836"},
			wantOK:        false,
		},
		{
			name:          "samecity_live_from_inbound_refused",
			recBody:       `{"origin":"Agra","city":"Pune"}`,
			liveBody:      `{"origin":"Kota","city":"Pune"}`,
			detected:      map[string][]string{"body.origin": nil},
			inboundFields: map[string]string{"origin": "Agra", "next": "Kota"},
			wantOK:        false,
		},
		{
			name:          "unrelated_dynamic_amount_not_in_inbound_allowed",
			recBody:       `{"amount":4101,"city":"Pune"}`,
			liveBody:      `{"amount":8307,"city":"Pune"}`,
			detected:      map[string][]string{"body.amount": nil},
			inboundFields: map[string]string{"city": "Pune"},
			wantOK:        true,
		},
		{
			name:          "hyphenated_identity_key_user_id_blocked",
			recBody:       `{"user-id":"u-101","city":"Pune"}`,
			liveBody:      `{"user-id":"u-202","city":"Pune"}`,
			detected:      map[string][]string{"body.user-id": nil},
			inboundFields: map[string]string{"city": "Pune"},
			wantOK:        false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ks := buildRealInboundKnownSet(tc.inboundFields)
			changed := map[string][]changedScalarPair{}
			got := verifyJSONValueOnly(
				[]byte(tc.recBody),
				[]byte(tc.liveBody),
				nil,
				tc.detected,
				strictKnown{},
				nil,
				dynamicval.Options{},
				ks,
				changed,
			)
			if got != tc.wantOK {
				t.Fatalf("verifyJSONValueOnly(%s -> %s) = %v, want %v", tc.recBody, tc.liveBody, got, tc.wantOK)
			}
		})
	}

	t.Run("truncated_known_set_fails_closed_for_learning", func(t *testing.T) {
		ks := dynamicval.NewKnownSet()
		var sb strings.Builder
		sb.WriteByte('{')
		for i := 0; i < 6000; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `"k%d":"v%d"`, i, i)
		}
		sb.WriteByte('}')
		ks.AddInboundTokensFromText(sb.String())
		changed := map[string][]changedScalarPair{}
		if got := verifyJSONValueOnly(
			[]byte(`{"amount":4101,"city":"Pune"}`),
			[]byte(`{"amount":8307,"city":"Pune"}`),
			nil,
			map[string][]string{"body.amount": nil},
			strictKnown{},
			nil,
			dynamicval.Options{},
			ks,
			changed,
		); got {
			t.Fatalf("truncated KnownSet must fail closed for value-only learning, got true")
		}
	})

	t.Run("form_bool_flip_refused", func(t *testing.T) {
		ks := buildRealInboundKnownSet(map[string]string{"city": "Pune"})
		changed := map[string][]changedScalarPair{}
		if got := verifyFormValueOnly(
			"active=true&city=Pune",
			"active=false&city=Pune",
			nil,
			map[string][]string{"body.active": nil},
			strictKnown{},
			nil,
			dynamicval.Options{},
			ks,
			changed,
		); got {
			t.Fatalf("form boolean flip active=true -> false must be refused, got true")
		}
	})
}
