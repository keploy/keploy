package http

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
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
				nil,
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
		var truncVeto bool
		if got := verifyJSONValueOnly(
			[]byte(`{"amount":4101,"city":"Pune"}`),
			[]byte(`{"amount":8307,"city":"Pune"}`),
			nil,
			map[string][]string{"body.amount": nil},
			strictKnown{},
			nil,
			dynamicval.Options{},
			ks,
			&truncVeto,
			changed,
		); got || !truncVeto {
			t.Fatalf("truncated KnownSet must fail closed with truncVeto=true, got=(%v, %v)", got, truncVeto)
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
			nil,
			changed,
		); got {
			t.Fatalf("form boolean flip active=true -> false must be refused, got true")
		}
	})
}

func TestStrictNoiseDetect_SameLeafPathVetoAndOutsideTestOrder(t *testing.T) {
	t.Run("same_leaf_path_and_list_index_veto_without_cross_field_word_or_small_number_veto", func(t *testing.T) {
		mSelf := &models.Mock{
			Name: "mock-self",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://svc.local/orders",
					Body:   `{"note":"morning","tries":1,"items":[{"customer":"alice"}]}`,
				},
			},
		}
		mOther := &models.Mock{
			Name: "mock-other",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://svc.local/orders",
					Body:   `{"shift":"evening","qty":3,"items":[{"customer":"charlie"},{"customer":"bob"}]}`,
				},
			},
		}
		mOversized := &models.Mock{
			Name: "mock-oversized",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://svc.local/orders",
					Body:   `{"blob":"` + strings.Repeat("a", maxNoiseDetectBodyBytes+64) + `"}`,
				},
			},
		}
		idx, complete, err := buildSameRouteFieldIndex(context.Background(), []*models.Mock{mSelf, mOther, mOversized})
		if err != nil || !complete {
			t.Fatalf("buildSameRouteFieldIndex failed: complete=%v err=%v", complete, err)
		}
		if idx.skippedOversized != 1 {
			t.Fatalf("skippedOversized = %d, want 1", idx.skippedOversized)
		}
		// A word ("evening") or small number (3) standing in ANOTHER field of
		// another recording must NOT veto learning at note / tries.
		if idx.hasKnownOtherValue(mSelf, map[string][]changedScalarPair{
			"note":  {{rec: "morning", live: "evening"}},
			"tries": {{rec: json.Number("1"), live: json.Number("3")}},
		}) {
			t.Fatalf("cross-field word/small-number ('evening', 3) from another recording must never veto")
		}
		// A known customer at the SAME leaf path inside a JSON list (different
		// array index: items[0].customer vs items[1].customer) MUST veto.
		if !idx.hasKnownOtherValue(mSelf, map[string][]changedScalarPair{
			"items[0].customer": {{rec: "alice", live: "bob"}},
		}) {
			t.Fatalf("known value at same leaf path across JSON list indices must veto")
		}
	})

	t.Run("outside_test_skips_closest_text_overlap_and_preserves_recorded_order", func(t *testing.T) {
		m1 := &models.Mock{
			Name: "mock-1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://svc.local/notes",
					Body:   `{"text":"alpha beta"}`,
				},
			},
		}
		m2 := &models.Mock{
			Name: "mock-2",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://svc.local/notes",
					Body:   `{"text":"gamma delta epsilon"}`,
				},
			},
		}
		input := &req{
			method: "POST",
			body:   []byte(`{"text":"gamma delta zeta"}`),
		}
		live := destination{host: "svc.local", port: "80"}
		// Inside a test: closest-text choice puts m2 (2 shared words) ahead of m1 (0).
		inside := preferHigherTextOverlapInTopTier(context.Background(), nil, input, live, []*models.Mock{m1, m2}, nil, strictNoise{})
		if len(inside) != 1 || inside[0] != m2 {
			t.Fatalf("inside test expected closest-text m2, got %v", inside)
		}
		// Outside a test: closest-text choice must not run; recorded order stays [m1, m2].
		outCtx := withOutsideTestPin(context.Background(), true)
		outside := preferHigherTextOverlapInTopTier(outCtx, nil, input, live, []*models.Mock{m1, m2}, nil, strictNoise{})
		if len(outside) != 2 || outside[0] != m1 || outside[1] != m2 {
			t.Fatalf("outside test must preserve recorded order [m1, m2], got %v", outside)
		}
	})
}
