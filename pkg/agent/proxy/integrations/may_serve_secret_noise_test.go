package integrations

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

func extractMayServeSecretNoiseEntries(m *models.Mock) []ClearIDEntry {
	if m == nil {
		return nil
	}
	keys := []string{"customer", "contact", "api_secret", "authorization", "tags[]"}
	var out []ClearIDEntry
	for _, k := range keys {
		if v, ok := m.Spec.Metadata["kv:"+k]; ok && v != "" {
			if k == "tags[]" {
				start := 0
				for i := 0; i <= len(v); i++ {
					if i == len(v) || v[i] == '|' {
						if i > start {
							out = append(out, ClearIDEntry{Field: k, Value: v[start:i]})
						}
						start = i + 1
					}
				}
			} else {
				out = append(out, ClearIDEntry{Field: k, Value: v})
			}
		}
	}
	return out
}

func makeMayServeKindMock(
	kind models.Kind,
	name string,
	ts time.Time,
	kv map[string]string,
	meta map[string]string,
	noise []string,
) *models.Mock {
	md := map[string]string{"op": "write"}
	for k, v := range meta {
		md[k] = v
	}
	for k, v := range kv {
		md["kv:"+k] = v
	}
	return &models.Mock{
		Kind:  kind,
		Name:  name,
		Noise: noise,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://svc/orders",
			},
			Metadata:         md,
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
	}
}

func TestMayServe_SecretOnlyAnchoredNoise_And_KindWrappers(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	openStart := base.Add(10 * time.Minute)
	openEnd := base.Add(20 * time.Minute)

	cases := []struct {
		name      string
		kind      models.Kind
		meta      map[string]string
		noiseA    []string
		noiseB    []string
		maskedKey string
		recMaskA  string
		recMaskB  string
		liveMask  string
		extraKey  string
		recExtraA string
		recExtraB string
		liveExtra string
	}{
		{
			name:      "secret_only_anchored_no_metadata",
			kind:      models.HTTP,
			meta:      nil,
			noiseA:    []string{`^sk_live_fake_a$`},
			noiseB:    []string{`^sk_live_fake_b$`},
			maskedKey: "api_secret",
			recMaskA:  "sk_live_fake_a",
			recMaskB:  "sk_live_fake_b",
			liveMask:  "sk_live_real_live",
		},
		{
			name:      "secret_only_case_insensitive_anchored_no_metadata",
			kind:      models.Kind("Couchbase"),
			meta:      nil,
			noiseA:    []string{`(?i)^bearer fake\.tok_a$`},
			noiseB:    []string{`(?i)^bearer fake\.tok_b$`},
			maskedKey: "authorization",
			recMaskA:  "Bearer fake.tok_a",
			recMaskB:  "Bearer fake.tok_b",
			liveMask:  "Bearer live.tok",
		},
		{
			name:      "keploy_redaction_with_anchored_noise",
			kind:      models.HTTP,
			meta:      map[string]string{mocknoise.RedactionMetadataKey: "v1"},
			noiseA:    []string{`^sk_live_fake_a$`},
			noiseB:    []string{`^sk_live_fake_b$`},
			maskedKey: "api_secret",
			recMaskA:  "sk_live_fake_a",
			recMaskB:  "sk_live_fake_b",
			liveMask:  "sk_live_real_live",
		},
		{
			name: "both_pii_and_secret_noise",
			kind: models.Kind("Memcached"),
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1",
				mocknoise.PIIFieldsMetadataKey: "phone: memcached.contact",
			},
			noiseA:    []string{`^sk_live_fake_a$`},
			noiseB:    []string{`^sk_live_fake_b$`},
			maskedKey: "contact",
			recMaskA:  "+1-555-0100",
			recMaskB:  "+1-555-0200",
			liveMask:  "+1-555-9999",
			extraKey:  "api_secret",
			recExtraA: "sk_live_fake_a",
			recExtraB: "sk_live_fake_b",
			liveExtra: "sk_live_real_live",
		},
		{
			name: "postgresv3_prefix",
			kind: models.PostgresV3,
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1",
				mocknoise.PIIFieldsMetadataKey: "phone: postgresv3.contact",
			},
			maskedKey: "contact",
			recMaskA:  "+1-555-0100",
			recMaskB:  "+1-555-0200",
			liveMask:  "+1-555-9999",
		},
		{
			name: "pulsar_payloadData_wrapper",
			kind: models.Kind("Pulsar"),
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1",
				mocknoise.PIIFieldsMetadataKey: "phone: pulsar.payloadData.contact",
			},
			maskedKey: "contact",
			recMaskA:  "+1-555-0100",
			recMaskB:  "+1-555-0200",
			liveMask:  "+1-555-9999",
		},
		{
			name: "sqs_messageBody_wrapper",
			kind: models.HTTP,
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1",
				mocknoise.PIIFieldsMetadataKey: "email: request.body.MessageBody.contact",
			},
			maskedKey: "contact",
			recMaskA:  "aaaa@example.com",
			recMaskB:  "bbbb@example.com",
			liveMask:  "real@example.com",
		},
		{
			name: "kafka_recordBatches_value_wrapper",
			kind: models.KAFKA,
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1",
				mocknoise.PIIFieldsMetadataKey: "phone: kafka.body.topics[].partitions[].recordBatches[].records[].value.contact",
			},
			maskedKey: "contact",
			recMaskA:  "+1-555-0100",
			recMaskB:  "+1-555-0200",
			liveMask:  "+1-555-9999",
		},
		{
			name: "zookeeper_prefix",
			kind: models.Kind("ZooKeeper"),
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1",
				mocknoise.PIIFieldsMetadataKey: "phone: zookeeper.contact",
			},
			maskedKey: "contact",
			recMaskA:  "+1-555-0100",
			recMaskB:  "+1-555-0200",
			liveMask:  "+1-555-9999",
		},
	}

	var gen uint64 = 700
	for _, tc := range cases {
		gen++
		t.Run(tc.name, func(t *testing.T) {
			mkKV := func(cust, recMask, recExtra string) map[string]string {
				kv := map[string]string{
					"customer":   cust,
					tc.maskedKey: recMask,
				}
				if tc.extraKey != "" {
					kv[tc.extraKey] = recExtra
				}
				return kv
			}
			prevA := makeMayServeKindMock(tc.kind, "prev-a", base.Add(1*time.Minute), mkKV("cust-24567", tc.recMaskA, tc.recExtraA), tc.meta, tc.noiseA)
			prevB := makeMayServeKindMock(tc.kind, "prev-b", base.Add(2*time.Minute), mkKV("cust-88888", tc.recMaskB, tc.recExtraB), tc.meta, tc.noiseB)
			ownA1 := makeMayServeKindMock(tc.kind, "own-a1", openStart.Add(1*time.Second), mkKV("cust-24567", tc.recMaskA, tc.recExtraA), tc.meta, tc.noiseA)
			ownA2 := makeMayServeKindMock(tc.kind, "own-a2", openStart.Add(2*time.Second), mkKV("cust-24567", tc.recMaskA, tc.recExtraA), tc.meta, tc.noiseA)
			ownB1 := makeMayServeKindMock(tc.kind, "own-b1", openStart.Add(3*time.Second), mkKV("cust-88888", tc.recMaskB, tc.recExtraB), tc.meta, tc.noiseB)

			all := []*models.Mock{prevA, prevB, ownA1, ownA2, ownB1}
			own := []*models.Mock{ownA1, ownA2, ownB1}
			db := newMayServeTestStore(gen, all, own, openStart, openEnd, nil)
			cfg := MayServeConfig{DB: db, Kind: tc.kind, Extract: extractMayServeSecretNoiseEntries}

			liveFor := func(cust string) []ClearIDEntry {
				ents := []ClearIDEntry{
					{Field: "customer", Value: cust},
					{Field: tc.maskedKey, Value: tc.liveMask},
				}
				if tc.extraKey != "" {
					ents = append(ents, ClearIDEntry{Field: tc.extraKey, Value: tc.liveExtra})
				}
				return ents
			}

			if !MayServe(cfg, ownA1, liveFor("cust-24567")) {
				t.Fatalf("recorded cust-24567 with rotated masked %s MUST be served", tc.maskedKey)
			}
			if !MayServe(cfg, ownB1, liveFor("cust-88888")) {
				t.Fatalf("recorded cust-88888 with rotated masked %s MUST be served", tc.maskedKey)
			}
			if MayServe(cfg, ownA1, liveFor("cust-99999")) {
				t.Fatalf("unrecorded stranger cust-99999 MUST be refused on ownA1")
			}
			if MayServe(cfg, ownB1, liveFor("cust-99999")) {
				t.Fatalf("unrecorded stranger cust-99999 MUST be refused on ownB1")
			}
			if MayServe(cfg, ownB1, liveFor("cust-24567")) {
				t.Fatalf("extra cust-24567 MUST NOT steal ownB1")
			}
		})
	}

	t.Run("longer_live_list_masked_first_element_never_hides_stranger", func(t *testing.T) {
		prevA := makeMayServeKindMock(models.HTTP, "prev-a", base.Add(1*time.Minute), map[string]string{"tags[]": "KEPLOY_REDACTED|cust-24567"}, nil, nil)
		prevB := makeMayServeKindMock(models.HTTP, "prev-b", base.Add(2*time.Minute), map[string]string{"tags[]": "KEPLOY_REDACTED|cust-88888"}, nil, nil)
		ownA1 := makeMayServeKindMock(models.HTTP, "own-a1", openStart.Add(1*time.Second), map[string]string{"tags[]": "KEPLOY_REDACTED|cust-24567"}, nil, nil)
		ownA2 := makeMayServeKindMock(models.HTTP, "own-a2", openStart.Add(2*time.Second), map[string]string{"tags[]": "KEPLOY_REDACTED|cust-24567"}, nil, nil)
		ownB1 := makeMayServeKindMock(models.HTTP, "own-b1", openStart.Add(3*time.Second), map[string]string{"tags[]": "KEPLOY_REDACTED|cust-88888"}, nil, nil)

		db := newMayServeTestStore(799, []*models.Mock{prevA, prevB, ownA1, ownA2, ownB1}, []*models.Mock{ownA1, ownA2, ownB1}, openStart, openEnd, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractMayServeSecretNoiseEntries}
		liveSuperset := []ClearIDEntry{
			{Field: "tags[]", Value: "KEPLOY_REDACTED"},
			{Field: "tags[]", Value: "cust-24567"},
			{Field: "tags[]", Value: "cust-99999"},
		}
		if MayServe(cfg, ownA1, liveSuperset) {
			t.Fatalf("masked first list element must NOT hide extra stranger cust-99999 in longer live list")
		}
	})
}
