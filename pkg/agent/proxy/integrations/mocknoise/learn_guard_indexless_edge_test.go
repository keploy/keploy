package mocknoise

import (
	"bytes"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestLearnGuard_R5IndexlessEdgeCases verifies that all indexless PII-mask
// edge forms fail closed (never learned into Spec.ReqBodyNoise) across both
// built-in JSON extraction and custom ExtractLeafVals callbacks:
//   - protocol/envelope-prefixed numeric protobuf tags (grpc.body.2, grpc.body.2.3,
//     grpc.body.1[0].2[0], kafka...records[].value.1[0].2[0])
//   - dot-flattened non-zero indices (body.headers.1.value, body.1.1.3,
//     body.1.2 vs body[0][0], body.1.2.a.v vs body[0][0].a.v)
//   - literal JSON property named "body" (body.body vs body.body[] / body.body[0])
//     without conflation with root arrays (body[0][0])
//   - multi-segment unrooted relative keployPIIFields (items[0].v vs body.wrapper.items[].v)
func TestLearnGuard_R5IndexlessEdgeCases(t *testing.T) {
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	runCustomBlocked := func(t *testing.T, name string, kind models.Kind, piiFields, rec, live, emitPath, recVal, liveVal string) {
		t.Helper()
		eng := New(fixedDiffAdapter{path: emitPath}, true, false)
		m := newTestMock(name, rec, ts)
		m.Kind = kind
		m.Spec.Metadata = map[string]string{PIIFieldsMetadataKey: piiFields}
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		req.Kind = kind
		req.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
			if bytes.Equal(body, []byte(live)) {
				add(emitPath, liveVal)
			} else {
				add(emitPath, recVal)
			}
			return true
		}
		dec := EvaluateLearnGuard(req)
		if dec.Allowed || len(dec.Drift) != 0 {
			t.Fatalf("%s: emit=%q with keployPIIFields=%q must NEVER learn; got allowed=%v drift=%v",
				name, emitPath, piiFields, dec.Allowed, dec.Drift)
		}
	}

	t.Run("S1_GRPCBodyNumericTag_PureJSON", func(t *testing.T) {
		eng := New(testJSONAdapter{}, true, false)
		rec := `{"2":["REDACTED"]}`
		live := `{"2":["NEWTOK"]}`
		m := newTestMock("r5-s1-grpc-2", rec, ts)
		m.Kind = models.GRPC_EXPORT
		m.Spec.Metadata = map[string]string{PIIFieldsMetadataKey: "email: grpc.body.2"}
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		req.Kind = models.GRPC_EXPORT
		if dec := EvaluateLearnGuard(req); dec.Allowed || len(dec.Drift) != 0 {
			t.Fatalf("grpc.body.2 must block body.2[]; got allowed=%v drift=%v", dec.Allowed, dec.Drift)
		}
	})

	t.Run("S1_GRPCBodyNestedNumericTags_Custom", func(t *testing.T) {
		runCustomBlocked(t, "r5-s1-grpc-1-2", models.GRPC_EXPORT,
			"email: grpc.body.1[0].2[0]",
			`{"1":[{"2":["REDACTED"]}]}`,
			`{"1":[{"2":["NEWTOK"]}]}`,
			"body.1[].2[]", "REDACTED", "NEWTOK")
	})

	t.Run("S1_KafkaEnvelopeNumericTags_Custom", func(t *testing.T) {
		runCustomBlocked(t, "r5-s1-kafka-1-2", models.KAFKA,
			"email: kafka.body.topics[].partitions[].recordBatches[].records[].value.1[0].2[0]",
			`{"1":[{"2":["REDACTED"]}]}`,
			`{"1":[{"2":["NEWTOK"]}]}`,
			"body.1[].2[]", "REDACTED", "NEWTOK")
	})

	t.Run("S2_DotFlattenedHeadersIndexOne", func(t *testing.T) {
		runCustomBlocked(t, "r5-s2-headers-1", models.HTTP,
			"email: body.headers.1.value",
			`{"headers":[{},{"value":"REDACTED"}]}`,
			`{"headers":[{},{"value":"NEWTOK"}]}`,
			"body.headers[].value", "REDACTED", "NEWTOK")
	})

	t.Run("S2_DotFlattenedProtoAndRoot2D", func(t *testing.T) {
		runCustomBlocked(t, "r5-s2-1-1-3", models.GRPC_EXPORT,
			"email: body.1.1.3",
			`{"1":[{},{"3":"REDACTED"}]}`,
			`{"1":[{},{"3":"NEWTOK"}]}`,
			"body.1[].3", "REDACTED", "NEWTOK")
		runCustomBlocked(t, "r5-s2-root-1-2-to-wild", models.HTTP,
			"email: body.1.2",
			`[[],["a","b","REDACTED"]]`,
			`[[],["a","b","NEWTOK"]]`,
			"body.[][]", "REDACTED", "NEWTOK")
		runCustomBlocked(t, "r5-s2-root-0-0-av-to-wild", models.HTTP,
			"email: body[0][0].a.v",
			`[[[{"a":{"v":"REDACTED"}}]]]`,
			`[[[{"a":{"v":"NEWTOK"}}]]]`,
			"body.[][].a.v", "REDACTED", "NEWTOK")
	})

	t.Run("S3_LiteralBodyArrayField_NotConflatedWithRootArray", func(t *testing.T) {
		eng := New(testJSONAdapter{}, true, false)
		rec := `{"body":["REDACTED"]}`
		live := `{"body":["NEWTOK"]}`
		m := newTestMock("r5-s3-body-body-arr", rec, ts)
		m.Spec.Metadata = map[string]string{PIIFieldsMetadataKey: "email: body.body"}
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		if dec := EvaluateLearnGuard(req); dec.Allowed || len(dec.Drift) != 0 {
			t.Fatalf("keployPIIFields=body.body must block body.body[]; got allowed=%v drift=%v", dec.Allowed, dec.Drift)
		}
		runCustomBlocked(t, "r5-s3-body-body0-to-body", models.HTTP,
			"email: body.body[0]",
			`{"body":"REDACTED"}`,
			`{"body":"NEWTOK"}`,
			"body.body", "REDACTED", "NEWTOK")
	})

	t.Run("S4_UnrootedMultiSegmentSuffix", func(t *testing.T) {
		runCustomBlocked(t, "r5-s4-unrooted-suffix", models.HTTP,
			"email: items[0].v",
			`{"wrapper":{"items":[{"v":"REDACTED"}]}}`,
			`{"wrapper":{"items":[{"v":"NEWTOK"}]}}`,
			"body.wrapper.items[].v", "REDACTED", "NEWTOK")
	})
}
