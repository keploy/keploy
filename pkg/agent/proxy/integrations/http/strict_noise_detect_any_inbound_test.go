package http

import (
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
)

type fakeAnyInbound map[string]struct{}

func (f fakeAnyInbound) HasAnyInboundFieldValue(val string) bool {
	_, ok := f[val]
	return ok
}

func TestStrictNoiseDetect_AnyInboundFieldValueVeto(t *testing.T) {
	cases := []struct {
		name     string
		recBody  string
		liveBody string
		detected map[string][]string
		inbound  fakeAnyInbound
		wantOK   bool
	}{
		{
			name:     "shortnum_recorded_from_inbound_refused",
			recBody:  `{"order_no":8307,"city":"Pune"}`,
			liveBody: `{"order_no":8411,"city":"Pune"}`,
			detected: map[string][]string{"body.order_no": nil},
			inbound:  fakeAnyInbound{"8307": {}},
			wantOK:   false,
		},
		{
			name:     "shortcity_recorded_from_inbound_refused",
			recBody:  `{"place":"Goa","city":"Pune"}`,
			liveBody: `{"place":"Leh","city":"Pune"}`,
			detected: map[string][]string{"body.place": nil},
			inbound:  fakeAnyInbound{"Goa": {}},
			wantOK:   false,
		},
		{
			name:     "shortword_recorded_from_inbound_refused",
			recBody:  `{"tier":"vip","city":"Pune"}`,
			liveBody: `{"tier":"reg","city":"Pune"}`,
			detected: map[string][]string{"body.tier": nil},
			inbound:  fakeAnyInbound{"vip": {}},
			wantOK:   false,
		},
		{
			name:     "mixnum_live_from_other_inbound_field_refused",
			recBody:  `{"order_no":8529,"city":"Pune"}`,
			liveBody: `{"order_no":8647,"city":"Pune"}`,
			detected: map[string][]string{"body.order_no": nil},
			inbound:  fakeAnyInbound{"8529": {}, "8647": {}},
			wantOK:   false,
		},
		{
			name:     "mixcity_live_from_other_inbound_field_refused",
			recBody:  `{"origin":"Diu","city":"Pune"}`,
			liveBody: `{"origin":"Ooty","city":"Pune"}`,
			detected: map[string][]string{"body.origin": nil},
			inbound:  fakeAnyInbound{"Diu": {}, "Ooty": {}},
			wantOK:   false,
		},
		{
			name:     "samenum_live_from_inbound_refused",
			recBody:  `{"order_no":8713,"city":"Pune"}`,
			liveBody: `{"order_no":8836,"city":"Pune"}`,
			detected: map[string][]string{"body.order_no": nil},
			inbound:  fakeAnyInbound{"8713": {}, "8836": {}},
			wantOK:   false,
		},
		{
			name:     "samecity_live_from_inbound_refused",
			recBody:  `{"origin":"Agra","city":"Pune"}`,
			liveBody: `{"origin":"Kota","city":"Pune"}`,
			detected: map[string][]string{"body.origin": nil},
			inbound:  fakeAnyInbound{"Agra": {}, "Kota": {}},
			wantOK:   false,
		},
		{
			name:     "unrelated_dynamic_amount_not_in_inbound_allowed",
			recBody:  `{"amount":4101,"city":"Pune"}`,
			liveBody: `{"amount":8307,"city":"Pune"}`,
			detected: map[string][]string{"body.amount": nil},
			inbound:  fakeAnyInbound{"Pune": {}},
			wantOK:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			changed := map[string][]changedScalarPair{}
			got := verifyJSONValueOnly(
				[]byte(tc.recBody),
				[]byte(tc.liveBody),
				nil,
				tc.detected,
				strictKnown{},
				nil,
				dynamicval.Options{},
				tc.inbound,
				changed,
			)
			if got != tc.wantOK {
				t.Fatalf("verifyJSONValueOnly(%s -> %s) = %v, want %v", tc.recBody, tc.liveBody, got, tc.wantOK)
			}
		})
	}
}
