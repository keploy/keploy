package mocknoise

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestPIIFieldsKindPrefixesAndWrappers_AllKinds(t *testing.T) {
	// One row per models.Kind (all 19 kinds emitted by the released version pkg/secret/pii.go
	// plus HTTP r.where prefixes, protocol wrappers, and an unknown future kind).
	rows := []struct {
		name      string
		kind      models.Kind
		piiFields string
		queryPath string
		recVal    string
		liveVal   string
	}{
		{
			name:      "http_request_body",
			kind:      models.HTTP,
			piiFields: "email: request.body.contact",
			queryPath: "body.contact",
			recVal:    "aaaa@example.com",
			liveVal:   "real@example.com",
		},
		{
			name:      "http_request_url",
			kind:      models.HTTP,
			piiFields: "phone: request.url.contact",
			queryPath: "url.contact",
			recVal:    "+1-555-0100",
			liveVal:   "+1-555-9999",
		},
		{
			name:      "http_request_query",
			kind:      models.HTTP,
			piiFields: "email: request.query.contact",
			queryPath: "query.contact",
			recVal:    "aaaa@example.com",
			liveVal:   "real@example.com",
		},
		{
			name:      "http_request_header",
			kind:      models.HTTP,
			piiFields: "phone: request.header.x-contact",
			queryPath: "header.x-contact",
			recVal:    "+1-555-0100",
			liveVal:   "+1-555-9999",
		},
		{
			name:      "http_request_form",
			kind:      models.HTTP,
			piiFields: "email: request.form.contact",
			queryPath: "form.contact",
			recVal:    "aaaa@example.com",
			liveVal:   "real@example.com",
		},
		{
			name:      "http_response_header",
			kind:      models.HTTP,
			piiFields: "phone: response.header.x-contact",
			queryPath: "x-contact",
			recVal:    "+1-555-0100",
			liveVal:   "+1-555-9999",
		},
		{
			name:      "http_response_body",
			kind:      models.HTTP,
			piiFields: "email: response.body.contact",
			queryPath: "contact",
			recVal:    "aaaa@example.com",
			liveVal:   "real@example.com",
		},
		{
			name:      "http2",
			kind:      models.HTTP2,
			piiFields: "phone: http2.contact",
			queryPath: "contact",
			recVal:    "+1-555-0100",
			liveVal:   "+1-555-9999",
		},
		{
			name:      "http_leading_array_index",
			kind:      models.HTTP,
			piiFields: "email: 0.email",
			queryPath: "email",
			recVal:    "aaaa@example.com",
			liveVal:   "real@example.com",
		},
		{
			name:      "grpc",
			kind:      models.GRPC_EXPORT,
			piiFields: "email: grpc.contact",
			queryPath: "contact",
			recVal:    "aaaa@example.com",
			liveVal:   "real@example.com",
		},
		{
			name:      "grpc_protobuf_wire_tag",
			kind:      models.GRPC_EXPORT,
			piiFields: "email: grpc.body.2",
			queryPath: "2",
			recVal:    "aaaa@example.com",
			liveVal:   "real@example.com",
		},
		{
			name:      "grpc_protobuf_nested_wire_tag",
			kind:      models.GRPC_EXPORT,
			piiFields: "email: grpc.body.2.3",
			queryPath: "2.3",
			recVal:    "aaaa@example.com",
			liveVal:   "real@example.com",
		},
		{
			name:      "generic",
			kind:      models.GENERIC,
			piiFields: "email: generic.contact",
			queryPath: "contact",
			recVal:    "aaaa@example.com",
			liveVal:   "real@example.com",
		},
		{
			name:      "mysql",
			kind:      models.MySQL,
			piiFields: "phone: mysql.contact",
			queryPath: "contact",
			recVal:    "+1-555-0100",
			liveVal:   "+1-555-9999",
		},
		{
			name:      "mongo",
			kind:      models.Mongo,
			piiFields: "email: mongo.contact",
			queryPath: "contact",
			recVal:    "aaaa@example.com",
			liveVal:   "real@example.com",
		},
		{
			name:      "postgres",
			kind:      models.Postgres,
			piiFields: "phone: postgres.contact",
			queryPath: "contact",
			recVal:    "+1-555-0100",
			liveVal:   "+1-555-9999",
		},
		{
			name:      "postgresv2",
			kind:      models.PostgresV2,
			piiFields: "phone: postgresv2.contact",
			queryPath: "contact",
			recVal:    "+1-555-0100",
			liveVal:   "+1-555-9999",
		},
		{
			name:      "postgresv3",
			kind:      models.PostgresV3,
			piiFields: "phone: postgresv3.contact",
			queryPath: "contact",
			recVal:    "+1-555-0100",
			liveVal:   "+1-555-9999",
		},
		{
			name:      "redis",
			kind:      models.REDIS,
			piiFields: "phone: redis.contact",
			queryPath: "contact",
			recVal:    "+1-555-0100",
			liveVal:   "+1-555-9999",
		},
		{
			name:      "kafka_produce_value",
			kind:      models.KAFKA,
			piiFields: "phone: kafka.body.topics[].partitions[].recordBatches[].records[].value.contact",
			queryPath: "contact",
			recVal:    "+1-555-0100",
			liveVal:   "+1-555-9999",
		},
		{
			name:      "kafka_produce_value_indexed",
			kind:      models.KAFKA,
			piiFields: "phone: kafka.body.topics[0].partitions[2].recordBatches[1].records[0].value.contact",
			queryPath: "contact",
			recVal:    "+1-555-0100",
			liveVal:   "+1-555-9999",
		},
		{
			name:      "kafka_produce_key",
			kind:      models.KAFKA,
			piiFields: "email: kafka.body.topics[].partitions[].recordBatches[].records[].key.contact",
			queryPath: "contact",
			recVal:    "aaaa@example.com",
			liveVal:   "real@example.com",
		},
		{
			name:      "kafka_produce_headers_value",
			kind:      models.KAFKA,
			piiFields: "phone: kafka.body.topics[].partitions[].recordBatches[].records[].headers[].value.contact",
			queryPath: "contact",
			recVal:    "+1-555-0100",
			liveVal:   "+1-555-9999",
		},
		{
			name:      "pulsar_payloaddata",
			kind:      models.Kind("Pulsar"),
			piiFields: "phone: pulsar.payloadData.contact",
			queryPath: "contact",
			recVal:    "+1-555-0100",
			liveVal:   "+1-555-9999",
		},
		{
			name:      "sqs_http_messagebody",
			kind:      models.HTTP,
			piiFields: "email: request.body.MessageBody.contact",
			queryPath: "contact",
			recVal:    "aaaa@example.com",
			liveVal:   "real@example.com",
		},
		{
			name:      "sqs_kind_messagebody",
			kind:      models.Kind("SQS"),
			piiFields: "email: sqs.MessageBody.contact",
			queryPath: "contact",
			recVal:    "aaaa@example.com",
			liveVal:   "real@example.com",
		},
		{
			name:      "memcached",
			kind:      models.Kind("Memcached"),
			piiFields: "phone: memcached.contact",
			queryPath: "contact",
			recVal:    "+1-555-0100",
			liveVal:   "+1-555-9999",
		},
		{
			name:      "couchbase",
			kind:      models.Kind("Couchbase"),
			piiFields: "phone: couchbase.contact",
			queryPath: "contact",
			recVal:    "+1-555-0100",
			liveVal:   "+1-555-9999",
		},
		{
			name:      "aerospike",
			kind:      models.Aerospike,
			piiFields: "phone: aerospike.contact",
			queryPath: "contact",
			recVal:    "+1-555-0100",
			liveVal:   "+1-555-9999",
		},
		{
			name:      "zookeeper",
			kind:      models.Kind("ZooKeeper"),
			piiFields: "phone: zookeeper.contact",
			queryPath: "contact",
			recVal:    "+1-555-0100",
			liveVal:   "+1-555-9999",
		},
		{
			name:      "hbase",
			kind:      models.Kind("HBase"),
			piiFields: "email: hbase.contact",
			queryPath: "contact",
			recVal:    "aaaa@example.com",
			liveVal:   "real@example.com",
		},
		{
			name:      "dns",
			kind:      models.DNS,
			piiFields: "email: dns.contact",
			queryPath: "contact",
			recVal:    "aaaa@example.com",
			liveVal:   "real@example.com",
		},
		{
			name:      "dynamic_future_kind",
			kind:      models.Kind("ClickHouse"),
			piiFields: "email: clickhouse.contact",
			queryPath: "contact",
			recVal:    "aaaa@example.com",
			liveVal:   "real@example.com",
		},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			m := &models.Mock{
				Kind: tc.kind,
				Name: "m-" + tc.name,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1",
						PIIFieldsMetadataKey: tc.piiFields,
					},
				},
			}

			// 1. RequestPlaceMatcher (default AND IgnoreMockNoise=true).
			for _, ignoreNoise := range []bool{false, true} {
				rpm := NewRequestPlaceMatcherWithOptions(m, RequestPlaceMatcherOptions{
					IgnoreMockNoise: ignoreNoise,
				})
				if !rpm.IsPlaceMasked(tc.queryPath, tc.recVal) {
					t.Fatalf("ignoreNoise=%v: IsPlaceMasked(%q, %q) = false, want true (kind=%q piiFields=%q)",
						ignoreNoise, tc.queryPath, tc.recVal, tc.kind, tc.piiFields)
				}
				if rpm.IsPlaceMasked("customer", "cust-24567") {
					t.Fatalf("ignoreNoise=%v: sibling unmasked customer must NOT be reported masked", ignoreNoise)
				}
			}

			// 2. MaskedValueMatcher.Match (same prefix stripping).
			mm := NewMaskedValueMatcher(m)
			if mm == nil {
				t.Fatalf("NewMaskedValueMatcher returned nil for kind=%q piiFields=%q", tc.kind, tc.piiFields)
			}
			res := mm.Match(tc.queryPath, tc.recVal, tc.liveVal)
			if !res.Masked {
				t.Fatalf("MaskedValueMatcher.Match(%q) Masked=false, want true (kind=%q piiFields=%q)",
					tc.queryPath, tc.kind, tc.piiFields)
			}
			sibRes := mm.Match("customer", "cust-24567", "cust-99999")
			if sibRes.Masked || sibRes.Matched {
				t.Fatalf("sibling unmasked customer got %+v, want Masked=false Matched=false", sibRes)
			}
			if tc.name == "grpc_protobuf_nested_wire_tag" {
				rpm := NewRequestPlaceMatcherWithOptions(m, RequestPlaceMatcherOptions{IgnoreMockNoise: true})
				if rpm.IsPlaceMasked("2.4", "cust-24567") {
					t.Fatalf("nested protobuf wire tag 2.3 must NOT match sibling wire tag 2.4")
				}
			}
		})
	}
}

func TestRequestPlaceMatcher_IgnoreMockNoise_AnchoredSecretOnlyAndGuards(t *testing.T) {
	t.Run("secret_only_anchored_noise_no_metadata", func(t *testing.T) {
		m := &models.Mock{
			Kind:  models.HTTP,
			Name:  "sec-only-1",
			Noise: []string{`^sk_live_fake_a$`},
		}
		rpm := NewRequestPlaceMatcherWithOptions(m, RequestPlaceMatcherOptions{IgnoreMockNoise: true})
		if !rpm.IsPlaceMasked("body.api_secret", "sk_live_fake_a") {
			t.Fatalf("anchored ^...$ secret in Mock.Noise must be masked even with no metadata")
		}
		if !rpm.IsPlaceMasked("header.authorization", "Bearer sk_live_fake_a") {
			t.Fatalf("compound value containing anchored ^...$ secret must be masked")
		}
		if rpm.IsPlaceMasked("body.customer", "cust-24567") {
			t.Fatalf("unmasked sibling customer must NOT be masked")
		}
	})

	t.Run("secret_only_case_insensitive_anchored_noise_no_metadata", func(t *testing.T) {
		m := &models.Mock{
			Kind:  models.Kind("Couchbase"),
			Name:  "sec-only-ci",
			Noise: []string{`(?i)^bearer fake\.tok\+1$`},
		}
		rpm := NewRequestPlaceMatcherWithOptions(m, RequestPlaceMatcherOptions{IgnoreMockNoise: true})
		if !rpm.IsPlaceMasked("authorization", "Bearer fake.tok+1") {
			t.Fatalf("anchored (?i)^...$ secret in Mock.Noise must be masked even with no metadata")
		}
		if rpm.IsPlaceMasked("customer", "cust-24567") {
			t.Fatalf("unmasked sibling customer must NOT be masked")
		}
	})

	t.Run("keploy_redaction_with_anchored_noise_no_pii_fields", func(t *testing.T) {
		m := &models.Mock{
			Kind:  models.HTTP,
			Name:  "red-1",
			Noise: []string{`^sk_live_fake_a$`},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					RedactionMetadataKey: "v1",
				},
			},
		}
		rpm := NewRequestPlaceMatcherWithOptions(m, RequestPlaceMatcherOptions{IgnoreMockNoise: true})
		if !rpm.IsPlaceMasked("body.api_key", "sk_live_fake_a") {
			t.Fatalf("keployRedaction + anchored Mock.Noise must be masked")
		}
		if rpm.IsPlaceMasked("body.customer", "cust-24567") {
			t.Fatalf("unmasked sibling customer must NOT be masked")
		}
	})

	t.Run("unanchored_and_wildcard_noise_and_reqbodynoise_stay_ignored", func(t *testing.T) {
		m := &models.Mock{
			Kind:  models.HTTP,
			Name:  "learned-1",
			Noise: []string{"cust-24567", `^.*$`, `^[0-9]+$`},
			Spec: models.MockSpec{
				ReqBodyNoise: map[string][]string{"body.customer": nil},
			},
		}
		rpm := NewRequestPlaceMatcherWithOptions(m, RequestPlaceMatcherOptions{IgnoreMockNoise: true})
		if rpm.IsPlaceMasked("body.customer", "cust-24567") {
			t.Fatalf("unanchored/wildcard Mock.Noise and ReqBodyNoise must NOT be treated as masked")
		}
		if rpm.IsPlaceMasked("body.qty", "12345") {
			t.Fatalf("wildcard regex ^[0-9]+$ must NOT be treated as an anchored literal mask")
		}
	})
}
