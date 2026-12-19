package generic

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestGenericLearnJSONFieldAndExactReplay(t *testing.T) {
	recTime := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	recBody := `{"op":"quote","req_id":"1111aaaa-2222-48d1-8aaa-0123456789ab","item":"book"}`
	liveBody := `{"op":"quote","req_id":"9999cccc-7777-4c9e-9bbb-fedcba987654","item":"book"}`
	wrongItem := `{"op":"quote","req_id":"9999cccc-7777-4c9e-9bbb-fedcba987654","item":"pens"}`

	m := &models.Mock{
		Name: "mock-gen-json",
		Kind: models.GENERIC,
		Spec: models.MockSpec{
			ReqTimestampMock: recTime,
			ResTimestampMock: recTime.Add(time.Millisecond),
			GenericRequests: []models.Payload{{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: models.String, Data: recBody}},
			}},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: models.String, Data: `{"price":1250}`}},
			}},
		},
	}

	tracker := learn.NewTracker()
	tracker.NewSet()
	tracker.Begin()
	ctx := learn.WithTracker(context.Background(), tracker)

	idx, delta := tryGenericLearn(ctx, zap.NewNop(), []*models.Mock{m}, [][]byte{[]byte(liveBody)})
	if idx != 0 {
		t.Fatalf("expected JSON generic learner to pair index 0, got %d", idx)
	}
	if _, ok := delta.noise["req_id"]; !ok {
		t.Fatalf("expected learned noise on req_id, got %+v", delta.noise)
	}

	applyGenericLearnedDelta(&m.Spec, delta)
	if !matchesWithLearnedNoise(m, []byte(liveBody)) {
		t.Fatal("exact replay with learned JSON noise should match liveBody")
	}
	if matchesWithLearnedNoise(m, []byte(wrongItem)) {
		t.Fatal("exact replay with learned JSON noise must refuse changed non-noisy field 'item'")
	}
}

func TestGenericLearnByteSpanAndExactReplay(t *testing.T) {
	recTime := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	recFrame := []byte("PROTOv1|REQ=1111aaaa-2222-48d1-8aaa-0123456789ab|CMD=PRICE|ITEM=BOOK|END")
	liveFrame := []byte("PROTOv1|REQ=9999cccc-7777-4c9e-9bbb-fedcba987654|CMD=PRICE|ITEM=BOOK|END")
	wrongFrame := []byte("PROTOv1|REQ=9999cccc-7777-4c9e-9bbb-fedcba987654|CMD=PRICE|ITEM=PENS|END")

	m := &models.Mock{
		Name: "mock-gen-span",
		Kind: models.GENERIC,
		Spec: models.MockSpec{
			ReqTimestampMock: recTime,
			ResTimestampMock: recTime.Add(time.Millisecond),
			GenericRequests:  []models.Payload{encodePayload(recFrame, models.FromClient)},
			GenericResponses: []models.Payload{encodePayload([]byte("1250"), models.FromServer)},
		},
	}

	tracker := learn.NewTracker()
	tracker.NewSet()
	tracker.Begin()
	ctx := learn.WithTracker(context.Background(), tracker)

	idx, delta := tryGenericLearn(ctx, zap.NewNop(), []*models.Mock{m}, [][]byte{liveFrame})
	if idx != 0 || len(delta.noise) == 0 {
		t.Fatalf("expected byte-span learner to pair index 0 with learned span, got idx=%d delta=%+v", idx, delta)
	}
	applyGenericLearnedDelta(&m.Spec, delta)
	if !matchesWithLearnedNoise(m, liveFrame) {
		t.Fatal("exact replay with learned byte span should match liveFrame")
	}
	if matchesWithLearnedNoise(m, wrongFrame) {
		t.Fatal("exact replay with learned byte span must refuse changed fixed bytes 'PENS'")
	}
}

func TestGenericLearnStructurallyIncompatibleJSONNeverLearnsByteSpan(t *testing.T) {
	recTime := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		rec  string
		live string
	}{
		{
			name: "different_key_name_same_length",
			rec:  `{"op":"quote","item":"book","a":1}`,
			live: `{"op":"quote","item":"book","b":1}`,
		},
		{
			name: "string_vs_number_type_mismatch_same_length",
			rec:  `{"op":"quote","item":"book","a":"1"}`,
			live: `{"op":"quote","item":"book","a":123}`,
		},
		{
			name: "minimal_key_mismatch_same_length",
			rec:  `{"a":1}`,
			live: `{"b":1}`,
		},
		{
			name: "minimal_type_mismatch_same_length",
			rec:  `{"a":"1"}`,
			live: `{"a":123}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if len(tc.rec) != len(tc.live) {
				t.Fatalf("test setup error: rec len %d != live len %d", len(tc.rec), len(tc.live))
			}
			m := &models.Mock{
				Name: "mock-gen-json-mismatch",
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: recTime,
					ResTimestampMock: recTime.Add(time.Millisecond),
					GenericRequests: []models.Payload{{
						Origin:  models.FromClient,
						Message: []models.OutputBinary{{Type: models.String, Data: tc.rec}},
					}},
					GenericResponses: []models.Payload{{
						Origin:  models.FromServer,
						Message: []models.OutputBinary{{Type: models.String, Data: `{"ok":true}`}},
					}},
				},
			}
			tracker := learn.NewTracker()
			tracker.NewSet()
			tracker.Begin()
			ctx := learn.WithTracker(context.Background(), tracker)

			idx, delta := tryGenericLearn(ctx, zap.NewNop(), []*models.Mock{m}, [][]byte{[]byte(tc.live)})
			if idx != -1 || len(delta.noise) != 0 || len(delta.clocks) != 0 || len(delta.variables) != 0 {
				t.Fatalf("structurally incompatible JSON must not pair or learn a byte span: idx=%d delta=%+v", idx, delta)
			}
		})
	}
}
