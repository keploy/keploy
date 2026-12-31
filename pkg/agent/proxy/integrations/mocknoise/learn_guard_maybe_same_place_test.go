package mocknoise

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// TestLearnGuard_WrapperPathAndNoFalsePositive verifies wrapper-path matching:
//   - S1: Kafka Produce records[].headers[].value.* and inner *.body.* wrappers
//     (value.body.*, payloadData.body.*, MessageBody.body.*) must still match
//     body.items[].v via MaybeSamePlace and block PII leaks into ReqBodyNoise.
//   - S2: Unrooted JSON array fields named headers/query (headers[0].value,
//     headers.1.value, query[0].v) must not be misclassified as HTTP
//     header/query envelopes and must block body.headers[].value / body.query[].v.
func TestLearnGuard_WrapperPathAndNoFalsePositive(t *testing.T) {
	eng := New(testJSONAdapter{}, true, false)

	cases := []struct {
		name      string
		kind      models.Kind
		piiField  string
		recBody   string
		liveBody  string
		emitPath  string
		wantMatch bool
	}{
		{
			name:      "S1a_KafkaHeadersValue_BlocksWildcardLeak",
			kind:      models.KAFKA,
			piiField:  "phone: kafka.body.topics[].partitions[].recordBatches[].records[].headers[].value.items[0].v",
			recBody:   `{"items":[{"v":"REDACTED"}]}`,
			liveBody:  `{"items":[{"v":"NEWTOK"}]}`,
			emitPath:  "body.items[].v",
			wantMatch: true,
		},
		{
			name:      "S1b_KafkaValueBody_BlocksWildcardLeak",
			kind:      models.KAFKA,
			piiField:  "email: kafka.body.topics[].partitions[].recordBatches[].records[].value.body.items[0].v",
			recBody:   `{"items":[{"v":"REDACTED"}]}`,
			liveBody:  `{"items":[{"v":"NEWTOK"}]}`,
			emitPath:  "body.items[].v",
			wantMatch: true,
		},
		{
			name:      "S1b_PulsarPayloadDataBody_BlocksWildcardLeak",
			kind:      models.GENERIC,
			piiField:  "email: pulsar.payloadData.body.items[0].v",
			recBody:   `{"items":[{"v":"REDACTED"}]}`,
			liveBody:  `{"items":[{"v":"NEWTOK"}]}`,
			emitPath:  "body.items[].v",
			wantMatch: true,
		},
		{
			name:      "S1b_SQSMessageBodyBody_BlocksWildcardLeak",
			kind:      models.HTTP,
			piiField:  "email: sqs.MessageBody.body.items[0].v",
			recBody:   `{"items":[{"v":"REDACTED"}]}`,
			liveBody:  `{"items":[{"v":"NEWTOK"}]}`,
			emitPath:  "body.items[].v",
			wantMatch: true,
		},
		{
			name:      "S2_UnrootedHeadersBracketArray_BlocksBodyHeaders",
			kind:      models.HTTP,
			piiField:  "email: headers[0].value",
			recBody:   `{"headers":[{"value":"REDACTED"}]}`,
			liveBody:  `{"headers":[{"value":"NEWTOK"}]}`,
			emitPath:  "body.headers[].value",
			wantMatch: true,
		},
		{
			name:      "S2_UnrootedHeadersDotIndex_BlocksBodyHeaders",
			kind:      models.HTTP,
			piiField:  "email: headers.1.value",
			recBody:   `{"headers":[{"value":"REDACTED"}]}`,
			liveBody:  `{"headers":[{"value":"NEWTOK"}]}`,
			emitPath:  "body.headers[].value",
			wantMatch: true,
		},
		{
			name:      "S2_UnrootedQueryBracketArray_BlocksBodyQuery",
			kind:      models.HTTP,
			piiField:  "email: query[0].v",
			recBody:   `{"query":[{"v":"REDACTED"}]}`,
			liveBody:  `{"query":[{"v":"NEWTOK"}]}`,
			emitPath:  "body.query[].v",
			wantMatch: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &models.Mock{
				Name: "r6-rec",
				Kind: tc.kind,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIFieldsMetadataKey: tc.piiField,
					},
				},
			}
			req := baseGuardReq(eng, ScopeOpenTest, tc.liveBody, LearnCandidate{
				Mock:         rec,
				RecordedBody: []byte(tc.recBody),
			})
			req.Kind = tc.kind
			dec := EvaluateLearnGuard(req)
			if dec.Allowed {
				t.Fatalf("expected PII-masked field %q to be refused (not learned into %v); got Allowed=true", tc.piiField, dec.Drift)
			}
		})
	}
}
