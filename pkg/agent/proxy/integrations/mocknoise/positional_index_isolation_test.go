package mocknoise

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestPositionalFieldIsolation_AllKindsAndRecorderArrays(t *testing.T) {
	// One row per models.Kind (all 19 kinds): place N is masked in
	// keployPIIFields while neighbour place N+1 (or N-1) carries an unmasked
	// clear customer value. Masking place N MUST NOT mark neighbour N+1 masked.
	rows := []struct {
		name         string
		kind         models.Kind
		piiFields    string
		maskedPath   string
		clearPath    string
		recMaskedVal string
		liveMasked   string
	}{
		{
			name:         "http_path_segments",
			kind:         models.HTTP,
			piiFields:    "phone: http.path.1",
			maskedPath:   "path.1",
			clearPath:    "path.2",
			recMaskedVal: "+1-555-0100",
			liveMasked:   "+1-555-9999",
		},
		{
			name:         "http2_path_segments",
			kind:         models.HTTP2,
			piiFields:    "phone: http2.path.1",
			maskedPath:   "path.1",
			clearPath:    "path.2",
			recMaskedVal: "+1-555-0100",
			liveMasked:   "+1-555-9999",
		},
		{
			name:         "grpc_wire_tag_top",
			kind:         models.GRPC_EXPORT,
			piiFields:    "email: grpc.body.2",
			maskedPath:   "2",
			clearPath:    "3",
			recMaskedVal: "aaaa@example.com",
			liveMasked:   "real@example.com",
		},
		{
			name:         "grpc_wire_tag_nested",
			kind:         models.GRPC_EXPORT,
			piiFields:    "email: grpc.body.2.3",
			maskedPath:   "2.3",
			clearPath:    "2.4",
			recMaskedVal: "aaaa@example.com",
			liveMasked:   "real@example.com",
		},
		{
			name:         "grpc_named_msg_wire_tag",
			kind:         models.GRPC_EXPORT,
			piiFields:    "email: grpc.msg.2",
			maskedPath:   "msg.2",
			clearPath:    "msg.3",
			recMaskedVal: "aaaa@example.com",
			liveMasked:   "real@example.com",
		},
		{
			name:         "generic_positional_param",
			kind:         models.GENERIC,
			piiFields:    "phone: generic.param.1",
			maskedPath:   "param.1",
			clearPath:    "param.2",
			recMaskedVal: "+1-555-0100",
			liveMasked:   "+1-555-9999",
		},
		{
			name:         "mysql_body_parameters_value",
			kind:         models.MySQL,
			piiFields:    "phone: mysql.body.parameters.1.value",
			maskedPath:   "body.parameters.1.value",
			clearPath:    "body.parameters.2.value",
			recMaskedVal: "+1-555-0100",
			liveMasked:   "+1-555-9999",
		},
		{
			name:         "mysql_body_parameters_direct",
			kind:         models.MySQL,
			piiFields:    "phone: mysql.body.parameters.0",
			maskedPath:   "body.parameters.0",
			clearPath:    "body.parameters.1",
			recMaskedVal: "+1-555-0100",
			liveMasked:   "+1-555-9999",
		},
		{
			name:         "mongo_positional_args",
			kind:         models.Mongo,
			piiFields:    "email: mongo.args.1",
			maskedPath:   "args.1",
			clearPath:    "args.2",
			recMaskedVal: "aaaa@example.com",
			liveMasked:   "real@example.com",
		},
		{
			name:         "postgres_bind",
			kind:         models.Postgres,
			piiFields:    "phone: postgres.bind.1",
			maskedPath:   "bind.1",
			clearPath:    "bind.2",
			recMaskedVal: "+1-555-0100",
			liveMasked:   "+1-555-9999",
		},
		{
			name:         "postgresv2_bind",
			kind:         models.PostgresV2,
			piiFields:    "phone: postgresv2.bind.1",
			maskedPath:   "bind.1",
			clearPath:    "bind.2",
			recMaskedVal: "+1-555-0100",
			liveMasked:   "+1-555-9999",
		},
		{
			name:         "postgresv3_bind",
			kind:         models.PostgresV3,
			piiFields:    "phone: postgresv3.bind.1",
			maskedPath:   "bind.1",
			clearPath:    "bind.2",
			recMaskedVal: "+1-555-0100",
			liveMasked:   "+1-555-9999",
		},
		{
			name:         "redis_key_seg",
			kind:         models.REDIS,
			piiFields:    "phone: key.seg.1",
			maskedPath:   "key.seg.1",
			clearPath:    "key.seg.0",
			recMaskedVal: "+1-555-0100",
			liveMasked:   "+1-555-9999",
		},
		{
			name:         "redis_args",
			kind:         models.REDIS,
			piiFields:    "phone: redis.args.1",
			maskedPath:   "args.1",
			clearPath:    "args.2",
			recMaskedVal: "+1-555-0100",
			liveMasked:   "+1-555-9999",
		},
		{
			name:         "redis_hset_slots",
			kind:         models.REDIS,
			piiFields:    "email: redis.HSET.3",
			maskedPath:   "HSET.3",
			clearPath:    "HSET.1",
			recMaskedVal: "aaaa@example.com",
			liveMasked:   "real@example.com",
		},
		{
			name:         "kafka_produce_envelope_inner_pos",
			kind:         models.KAFKA,
			piiFields:    "phone: kafka.body.topics[].partitions[].recordBatches[].records[].value.args.1",
			maskedPath:   "args.1",
			clearPath:    "args.2",
			recMaskedVal: "+1-555-0100",
			liveMasked:   "+1-555-9999",
		},
		{
			name:         "pulsar_payloadData_positional",
			kind:         models.Kind("Pulsar"),
			piiFields:    "phone: pulsar.payloadData.args.1",
			maskedPath:   "args.1",
			clearPath:    "args.2",
			recMaskedVal: "+1-555-0100",
			liveMasked:   "+1-555-9999",
		},
		{
			name:         "sqs_messageBody_positional",
			kind:         models.Kind("SQS"),
			piiFields:    "email: sqs.MessageBody.param.1",
			maskedPath:   "param.1",
			clearPath:    "param.2",
			recMaskedVal: "aaaa@example.com",
			liveMasked:   "real@example.com",
		},
		{
			name:         "memcached_key_seg",
			kind:         models.Kind("Memcached"),
			piiFields:    "phone: memcached.key.seg.1",
			maskedPath:   "key.seg.1",
			clearPath:    "key.seg.2",
			recMaskedVal: "+1-555-0100",
			liveMasked:   "+1-555-9999",
		},
		{
			name:         "couchbase_key_seg",
			kind:         models.Kind("Couchbase"),
			piiFields:    "phone: couchbase.key.seg.1",
			maskedPath:   "key.seg.1",
			clearPath:    "key.seg.2",
			recMaskedVal: "+1-555-0100",
			liveMasked:   "+1-555-9999",
		},
		{
			name:         "aerospike_bin_pos",
			kind:         models.Aerospike,
			piiFields:    "phone: aerospike.bin.1",
			maskedPath:   "bin.1",
			clearPath:    "bin.2",
			recMaskedVal: "+1-555-0100",
			liveMasked:   "+1-555-9999",
		},
		{
			name:         "zookeeper_path_seg",
			kind:         models.Kind("ZooKeeper"),
			piiFields:    "phone: zookeeper.path.1",
			maskedPath:   "path.1",
			clearPath:    "path.2",
			recMaskedVal: "+1-555-0100",
			liveMasked:   "+1-555-9999",
		},
		{
			name:         "hbase_col_pos",
			kind:         models.Kind("HBase"),
			piiFields:    "email: hbase.col.1",
			maskedPath:   "col.1",
			clearPath:    "col.2",
			recMaskedVal: "aaaa@example.com",
			liveMasked:   "real@example.com",
		},
		{
			name:         "dns_label_pos",
			kind:         models.DNS,
			piiFields:    "email: dns.label.1",
			maskedPath:   "label.1",
			clearPath:    "label.2",
			recMaskedVal: "aaaa@example.com",
			liveMasked:   "real@example.com",
		},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			m := &models.Mock{
				Kind: tc.kind,
				Name: "pos-" + tc.name,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1",
						PIIFieldsMetadataKey: tc.piiFields,
					},
				},
			}

			for _, ignoreNoise := range []bool{false, true} {
				rpm := NewRequestPlaceMatcherWithOptions(m, RequestPlaceMatcherOptions{
					IgnoreMockNoise: ignoreNoise,
				})
				if !rpm.IsPlaceMasked(tc.maskedPath, tc.recMaskedVal) {
					t.Fatalf("ignoreNoise=%v: masked place %q MUST be masked", ignoreNoise, tc.maskedPath)
				}
				if rpm.IsPlaceMasked(tc.clearPath, "cust-24567") {
					t.Fatalf("ignoreNoise=%v: clear neighbour %q MUST NOT be masked by %q", ignoreNoise, tc.clearPath, tc.piiFields)
				}
			}

			mm := NewMaskedValueMatcher(m)
			if mm == nil {
				t.Fatalf("NewMaskedValueMatcher returned nil")
			}
			if res := mm.Match(tc.maskedPath, tc.recMaskedVal, tc.liveMasked); !res.Masked {
				t.Fatalf("MaskedValueMatcher.Match(%q) Masked=false, want true", tc.maskedPath)
			}
			if sib := mm.Match(tc.clearPath, "cust-24567", "cust-99999"); sib.Masked || sib.Matched {
				t.Fatalf("MaskedValueMatcher.Match(%q) leaked mask onto neighbour: %+v", tc.clearPath, sib)
			}
		})
	}

	// Positive control: when the recorder ITSELF writes "[]" in keployPIIFields
	// (JSON/BSON array wildcard), indexed elements MUST still match while
	// sibling fields inside the same array element stay compared.
	t.Run("recorder_written_array_wildcard_still_matches_and_keeps_sibling_clear", func(t *testing.T) {
		m := &models.Mock{
			Kind: models.HTTP,
			Name: "arr-wildcard",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIMetadataKey:       "v1",
					PIIFieldsMetadataKey: "email: request.body.items[].contact",
				},
			},
		}
		rpm := NewRequestPlaceMatcherWithOptions(m, RequestPlaceMatcherOptions{IgnoreMockNoise: true})
		if !rpm.IsPlaceMasked("items[0].contact", "aaaa@example.com") {
			t.Fatalf("items[0].contact must match recorder-written items[].contact")
		}
		if !rpm.IsPlaceMasked("items.2.contact", "aaaa@example.com") {
			t.Fatalf("items.2.contact must match recorder-written items[].contact")
		}
		if rpm.IsPlaceMasked("items[0].customer", "cust-24567") {
			t.Fatalf("items[0].customer must NOT be masked by items[].contact")
		}
	})
}

func TestBareKindPIIFields_AllKindsAndClearSiblingIsolation(t *testing.T) {
	// One row per models.Kind (all 19 kinds) plus a dynamic future kind:
	// the released version PII masking on binary/flat requests writes bare
	// "<pii_kind>: <mock_kind>" (e.g. "phone: zookeeper", "email: mysql") with
	// Noise=nil. The masked PII place MUST be recognized while clear sibling
	// fields (customer IDs, numeric IDs, ISO dates, paths) MUST stay compared.
	rows := []struct {
		name         string
		kind         models.Kind
		piiFields    string
		namedPath    string
		posPath      string
		recMaskedVal string
		liveMasked   string
	}{
		{
			name:         "http",
			kind:         models.HTTP,
			piiFields:    "phone: http",
			namedPath:    "body.phone",
			posPath:      "path.1",
			recMaskedVal: "+1-555-010-9876",
			liveMasked:   "+1-555-999-4444",
		},
		{
			name:         "http2",
			kind:         models.HTTP2,
			piiFields:    "phone: http2",
			namedPath:    "body.phone",
			posPath:      "path.1",
			recMaskedVal: "+1-555-010-9876",
			liveMasked:   "+1-555-999-4444",
		},
		{
			name:         "grpc",
			kind:         models.GRPC_EXPORT,
			piiFields:    "email: grpc",
			namedPath:    "body.email",
			posPath:      "2",
			recMaskedVal: "aaaa@example.com",
			liveMasked:   "real@example.com",
		},
		{
			name:         "generic",
			kind:         models.GENERIC,
			piiFields:    "phone: generic",
			namedPath:    "body.phone",
			posPath:      "param.1",
			recMaskedVal: "+1-555-010-9876",
			liveMasked:   "+1-555-999-4444",
		},
		{
			name:         "mysql",
			kind:         models.MySQL,
			piiFields:    "email: mysql",
			namedPath:    "body.email",
			posPath:      "body.parameters.1.value",
			recMaskedVal: "aaaa@example.com",
			liveMasked:   "real@example.com",
		},
		{
			name:         "mongo",
			kind:         models.Mongo,
			piiFields:    "email: mongo",
			namedPath:    "body.email",
			posPath:      "args.1",
			recMaskedVal: "aaaa@example.com",
			liveMasked:   "real@example.com",
		},
		{
			name:         "postgres",
			kind:         models.Postgres,
			piiFields:    "phone: postgres",
			namedPath:    "body.phone",
			posPath:      "bind.1",
			recMaskedVal: "+1-555-010-9876",
			liveMasked:   "+1-555-999-4444",
		},
		{
			name:         "postgresv2",
			kind:         models.PostgresV2,
			piiFields:    "phone: postgresv2",
			namedPath:    "body.phone",
			posPath:      "bind.1",
			recMaskedVal: "+1-555-010-9876",
			liveMasked:   "+1-555-999-4444",
		},
		{
			name:         "postgresv3",
			kind:         models.PostgresV3,
			piiFields:    "phone: postgresv3",
			namedPath:    "body.phone",
			posPath:      "bind.1",
			recMaskedVal: "+1-555-010-9876",
			liveMasked:   "+1-555-999-4444",
		},
		{
			name:         "redis",
			kind:         models.REDIS,
			piiFields:    "phone: redis",
			namedPath:    "body.phone",
			posPath:      "args.1",
			recMaskedVal: "+1-555-010-9876",
			liveMasked:   "+1-555-999-4444",
		},
		{
			name:         "kafka",
			kind:         models.KAFKA,
			piiFields:    "phone: kafka",
			namedPath:    "body.phone",
			posPath:      "args.1",
			recMaskedVal: "+1-555-010-9876",
			liveMasked:   "+1-555-999-4444",
		},
		{
			name:         "pulsar",
			kind:         models.Kind("Pulsar"),
			piiFields:    "phone: pulsar",
			namedPath:    "body.phone",
			posPath:      "args.1",
			recMaskedVal: "+1-555-010-9876",
			liveMasked:   "+1-555-999-4444",
		},
		{
			name:         "sqs",
			kind:         models.Kind("SQS"),
			piiFields:    "email: sqs",
			namedPath:    "body.email",
			posPath:      "param.1",
			recMaskedVal: "aaaa@example.com",
			liveMasked:   "real@example.com",
		},
		{
			name:         "memcached",
			kind:         models.Kind("Memcached"),
			piiFields:    "phone: memcached",
			namedPath:    "body.phone",
			posPath:      "key.seg.1",
			recMaskedVal: "+1-555-010-9876",
			liveMasked:   "+1-555-999-4444",
		},
		{
			name:         "couchbase",
			kind:         models.Kind("Couchbase"),
			piiFields:    "phone: couchbase",
			namedPath:    "body.phone",
			posPath:      "key.seg.1",
			recMaskedVal: "+1-555-010-9876",
			liveMasked:   "+1-555-999-4444",
		},
		{
			name:         "aerospike",
			kind:         models.Aerospike,
			piiFields:    "phone: aerospike",
			namedPath:    "body.phone",
			posPath:      "bin.1",
			recMaskedVal: "+1-555-010-9876",
			liveMasked:   "+1-555-999-4444",
		},
		{
			name:         "zookeeper",
			kind:         models.Kind("ZooKeeper"),
			piiFields:    "phone: zookeeper",
			namedPath:    "body.phone",
			posPath:      "contact",
			recMaskedVal: "+1-555-010-9876",
			liveMasked:   "+1-555-999-4444",
		},
		{
			name:         "hbase",
			kind:         models.Kind("HBase"),
			piiFields:    "email: hbase",
			namedPath:    "body.email",
			posPath:      "col.1",
			recMaskedVal: "aaaa@example.com",
			liveMasked:   "real@example.com",
		},
		{
			name:         "dns",
			kind:         models.DNS,
			piiFields:    "email: dns",
			namedPath:    "body.email",
			posPath:      "label.1",
			recMaskedVal: "aaaa@example.com",
			liveMasked:   "real@example.com",
		},
		{
			name:         "dynamic_future_kind",
			kind:         models.Kind("ClickHouse"),
			piiFields:    "email: clickhouse",
			namedPath:    "body.email",
			posPath:      "param.1",
			recMaskedVal: "aaaa@example.com",
			liveMasked:   "real@example.com",
		},
	}

	clearSiblings := []struct {
		path string
		rec  string
		live string
	}{
		{"body.customer", "cust-24567", "cust-99999"},
		{"body.customer", "cust-20261230-00017", "cust-20261230-00099"},
		{"body.customer", "cust-a1b2c3d4-e5f6-7890-abcd-ef1234567890", "cust-ffffffff-e5f6-7890-abcd-ef1234567890"},
		{"body.customer_id", "9876543210", "9876543219"},
		{"body.created_date", "2026-12-30", "2026-12-31"},
		{"path", "/orders/d2/cust-24567", "/orders/d2/cust-99999"},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			m := &models.Mock{
				Kind: tc.kind,
				Name: "bare-" + tc.name,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1",
						PIIFieldsMetadataKey: tc.piiFields,
					},
				},
			}

			for _, ignoreNoise := range []bool{false, true} {
				rpm := NewRequestPlaceMatcherWithOptions(m, RequestPlaceMatcherOptions{
					IgnoreMockNoise: ignoreNoise,
				})
				if !rpm.IsPlaceMasked(tc.namedPath, tc.recMaskedVal) {
					t.Fatalf("ignoreNoise=%v: named place %q MUST be masked under %q", ignoreNoise, tc.namedPath, tc.piiFields)
				}
				if !rpm.IsPlaceMasked(tc.posPath, tc.recMaskedVal) {
					t.Fatalf("ignoreNoise=%v: positional place %q with strict PII value MUST be masked under %q", ignoreNoise, tc.posPath, tc.piiFields)
				}
				if !rpm.IsPlaceMasked("", tc.recMaskedVal) {
					t.Fatalf("ignoreNoise=%v: unnamed place with strict PII value MUST be masked under %q", ignoreNoise, tc.piiFields)
				}
				if ev := rpm.EvalPlace(tc.namedPath, tc.recMaskedVal, tc.liveMasked); ev.Verdict != PlaceMasked || !ev.FormCompatible {
					t.Fatalf("ignoreNoise=%v: EvalPlace(%q) = %+v, want PlaceMasked+FormCompatible", ignoreNoise, tc.namedPath, ev)
				}
				if ev := rpm.EvalPlace(tc.namedPath, tc.recMaskedVal, tc.recMaskedVal); ev.Verdict != PlaceEqual {
					t.Fatalf("ignoreNoise=%v: EvalPlace equal(%q) = %+v, want PlaceEqual", ignoreNoise, tc.namedPath, ev)
				}

				for _, sib := range clearSiblings {
					if rpm.IsPlaceMasked(sib.path, sib.rec) {
						t.Fatalf("ignoreNoise=%v: clear sibling (%q=%q) MUST NOT be masked by %q", ignoreNoise, sib.path, sib.rec, tc.piiFields)
					}
					if ev := rpm.EvalPlace(sib.path, sib.rec, sib.live); ev.Verdict != PlaceDifferent {
						t.Fatalf("ignoreNoise=%v: clear sibling (%q: %q vs %q) = %+v, want PlaceDifferent", ignoreNoise, sib.path, sib.rec, sib.live, ev)
					}
				}

				sameCust := rpm.ComparePlaces([]RequestPlace{
					{Path: "body.customer", Recorded: "cust-24567", Live: "cust-24567"},
					{Path: tc.namedPath, Recorded: tc.recMaskedVal, Live: tc.liveMasked},
				})
				if sameCust.HasClearMismatch || !sameCust.HasClearDecision || sameCust.MaskedCount != 1 || !sameCust.AllMaskedFormOK {
					t.Fatalf("ignoreNoise=%v: ComparePlaces same customer = %+v, want ClearDecision+1 masked", ignoreNoise, sameCust)
				}

				otherCust := rpm.ComparePlaces([]RequestPlace{
					{Path: "body.customer", Recorded: "cust-24567", Live: "cust-99999"},
					{Path: tc.namedPath, Recorded: tc.recMaskedVal, Live: tc.liveMasked},
				})
				if !otherCust.HasClearMismatch || otherCust.FirstDifferentPath != "body.customer" {
					t.Fatalf("ignoreNoise=%v: ComparePlaces other customer = %+v, want ClearMismatch on body.customer", ignoreNoise, otherCust)
				}
			}

			mm := NewMaskedValueMatcher(m)
			if mm == nil {
				t.Fatalf("NewMaskedValueMatcher returned nil")
			}
			if res := mm.Match(tc.namedPath, tc.recMaskedVal, tc.liveMasked); !res.Masked || !res.Matched {
				t.Fatalf("MaskedValueMatcher.Match(%q) = %+v, want Masked+Matched", tc.namedPath, res)
			}
			if res := mm.Match(tc.posPath, tc.recMaskedVal, tc.liveMasked); !res.Masked || !res.Matched {
				t.Fatalf("MaskedValueMatcher.Match(%q) = %+v, want Masked+Matched", tc.posPath, res)
			}
			for _, sib := range clearSiblings {
				if res := mm.Match(sib.path, sib.rec, sib.live); res.Masked || res.Matched {
					t.Fatalf("MaskedValueMatcher.Match(%q=%q) leaked mask onto clear sibling: %+v", sib.path, sib.rec, res)
				}
			}
		})
	}

	t.Run("generic_custom_or_pii_bare_kind_never_wildcards_clear_fields", func(t *testing.T) {
		for _, label := range []string{"custom: zookeeper", "pii: zookeeper"} {
			m := &models.Mock{
				Kind: models.Kind("ZooKeeper"),
				Name: "generic-bare",
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1",
						PIIFieldsMetadataKey: label,
					},
				},
			}
			rpm := NewRequestPlaceMatcher(m)
			if rpm.IsPlaceMasked("body.customer", "cust-24567") {
				t.Fatalf("%q MUST NOT mask body.customer", label)
			}
			if rpm.IsPlaceMasked("body.phone", "+1-555-010-9876") {
				t.Fatalf("%q MUST NOT mask body.phone", label)
			}
		}
	})

	// Root-array body[0].email matches recorded [].email and nested
	// array a[0][1] / a.0.1 matches recorded a[][], while concrete recorded
	// positions (a[0][1] vs a[0][2]) and clear siblings stay isolated.
	t.Run("array_wildcard_root_and_nested_2d_match_while_concrete_stays_isolated", func(t *testing.T) {
		mRoot := &models.Mock{
			Kind: models.HTTP,
			Name: "root-array-email",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIMetadataKey:       "v1",
					PIIFieldsMetadataKey: "email: [].email",
				},
			},
		}
		rpmRoot := NewRequestPlaceMatcher(mRoot)
		if !rpmRoot.IsPlaceMasked("body[0].email", "fake@example.com") {
			t.Fatalf("body[0].email MUST match recorded [].email")
		}
		if !rpmRoot.IsPlaceMasked("body[3].email", "fake@example.com") {
			t.Fatalf("body[3].email MUST match recorded [].email")
		}
		if rpmRoot.IsPlaceMasked("body[0].customer", "cust-24567") {
			t.Fatalf("body[0].customer MUST NOT match recorded [].email")
		}

		m2D := &models.Mock{
			Kind: models.HTTP,
			Name: "nested-2d-array",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIMetadataKey:       "v1",
					PIIFieldsMetadataKey: "email: a[][]",
				},
			},
		}
		rpm2D := NewRequestPlaceMatcher(m2D)
		if !rpm2D.IsPlaceMasked("a[0][1]", "fake@example.com") {
			t.Fatalf("a[0][1] MUST match recorded a[][]")
		}
		if !rpm2D.IsPlaceMasked("a.0.1", "fake@example.com") {
			t.Fatalf("a.0.1 MUST match recorded a[][]")
		}
		if rpm2D.IsPlaceMasked("b[0][1]", "fake@example.com") {
			t.Fatalf("b[0][1] MUST NOT match recorded a[][]")
		}

		mConcrete := &models.Mock{
			Kind: models.HTTP,
			Name: "concrete-2d-array",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIMetadataKey:       "v1",
					PIIFieldsMetadataKey: "email: a[0][1]",
				},
			},
		}
		rpmConcrete := NewRequestPlaceMatcher(mConcrete)
		if !rpmConcrete.IsPlaceMasked("a[0][1]", "fake@example.com") {
			t.Fatalf("a[0][1] MUST match concrete a[0][1]")
		}
		if rpmConcrete.IsPlaceMasked("a[0][2]", "cust-99999") {
			t.Fatalf("a[0][2] MUST NOT match concrete a[0][1] (positional isolation)")
		}
	})

	// Bare kinds (card: zookeeper, email: mysql) MUST NOT mask
	// non-PII compound ID fields like card_id or email_template_id when the
	// recorded value lacks the PII form, while exact leaves and value-form
	// matches still work.
	t.Run("bare_kind_word_part_requires_value_form", func(t *testing.T) {
		mCard := &models.Mock{
			Kind: models.Kind("ZooKeeper"),
			Name: "bare-card-zk",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIMetadataKey:       "v1",
					PIIFieldsMetadataKey: "card: zookeeper",
				},
			},
		}
		rpmCard := NewRequestPlaceMatcher(mCard)
		if rpmCard.IsPlaceMasked("body.card_id", "card-001") {
			t.Fatalf("card: zookeeper MUST NOT mask card_id=card-001")
		}
		if !rpmCard.IsPlaceMasked("body.card", "4111-1111-1111-1111") {
			t.Fatalf("card: zookeeper MUST mask exact leaf body.card")
		}
		if !rpmCard.IsPlaceMasked("body.billing_card", "4111-1111-1111-1111") {
			t.Fatalf("card: zookeeper MUST mask billing_card with formatted card value")
		}

		mEmail := &models.Mock{
			Kind: models.MySQL,
			Name: "bare-email-mysql",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIMetadataKey:       "v1",
					PIIFieldsMetadataKey: "email: mysql",
				},
			},
		}
		rpmEmail := NewRequestPlaceMatcher(mEmail)
		if rpmEmail.IsPlaceMasked("body.email_template_id", "tpl-welcome-1") {
			t.Fatalf("email: mysql MUST NOT mask email_template_id=tpl-welcome-1")
		}
		if !rpmEmail.IsPlaceMasked("body.email", "fake@example.com") {
			t.Fatalf("email: mysql MUST mask exact leaf body.email")
		}
		if !rpmEmail.IsPlaceMasked("body.contact_email", "fake@example.com") {
			t.Fatalf("email: mysql MUST mask contact_email with email value")
		}
	})
}

func TestPositionalIndexIsolation_2DRootArrayAndBareKindCompoundLeaves(t *testing.T) {
	t.Run("2d_root_array_rows_stay_isolated", func(t *testing.T) {
		cases := []struct {
			name     string
			meta     string
			path     string
			wantMask bool
		}{
			{"body_0_1_self", "email: body[0][1]", "body[0][1]", true},
			{"body_0_1_vs_1_1_isolated", "email: body[0][1]", "body[1][1]", false},
			{"bracket_0_1_self", "email: [0][1]", "[0][1]", true},
			{"bracket_0_1_vs_1_1_isolated", "email: [0][1]", "[1][1]", false},
			{"body_0_1_email_vs_1_1_email_isolated", "email: body[0][1].email", "body[1][1].email", false},
			{"body_0_1_email_self", "email: body[0][1].email", "body[0][1].email", true},
			{"body_0_items_1_email_vs_body_1_items_1_email_isolated", "email: body[0].items[1].email", "body[1].items[1].email", false},
			{"body_0_items_1_email_self", "email: body[0].items[1].email", "body[0].items[1].email", true},
			{"2d_wildcard_matches_body_0_1", "email: [][]", "body[0][1]", true},
			{"2d_wildcard_rejects_1d_body_0", "email: [][]", "body[0]", false},
			{"2d_wildcard_rejects_named_orders_0_1", "email: [][]", "orders[0][1]", false},
			{"2d_wildcard_rejects_3d_body_0_1_2", "email: [][]", "body[0][1][2]", false},
			{"2d_wildcard_email_rejects_3d_body_0_1_2_email", "email: [][].email", "body[0][1][2].email", false},
			{"2d_wildcard_email_rejects_named_items_0_1_email", "email: [][].email", "items.0.1.email", false},
			{"named_2d_wildcard_email_matches_items_0_1_email", "email: items[][].email", "items.0.1.email", true},
			{"named_2d_wildcard_email_rejects_3d_items_0_1_2_email", "email: items[][].email", "items.0.1.2.email", false},
			{"2d_wildcard_email_matches_root_2d_object", "email: [][].email", "body[0][1].email", true},
			{"1d_root_array_object_still_matches", "email: [].email", "body[0].email", true},
			{"1d_root_array_object_rejects_2d_root_array", "email: [].email", "body[0][1].email", false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m := &models.Mock{Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{PIIFieldsMetadataKey: tc.meta}}}
				rpm := NewRequestPlaceMatcher(m)
				if got := rpm.IsPlaceMasked(tc.path, "clear@example.com"); got != tc.wantMask {
					t.Fatalf("meta=%q path=%q: got %v, want %v", tc.meta, tc.path, got, tc.wantMask)
				}
			})
		}
	})

	t.Run("bare_kind_compound_pii_leaves_vs_non_pii_suffixes", func(t *testing.T) {
		cases := []struct {
			name     string
			meta     string
			path     string
			val      string
			wantMask bool
		}{
			{"work_phone_digits", "phone: mysql", "body.work_phone", "9876543210", true},
			{"home_phone_empty", "phone: mysql", "body.home_phone", "", true},
			{"ref_phone_empty", "phone: mysql", "body.ref_phone", "", true},
			{"user_email_redacted", "email: mysql", "body.user_email", "REDACTED", true},
			{"user_email_empty", "email: mysql", "body.user_email", "", true},
			{"verified_email_redacted", "email: mysql", "body.verified_email", "REDACTED", true},
			{"verified_email_empty", "email: mysql", "body.verified_email", "", true},
			{"provider_email_redacted", "email: mysql", "body.provider_email", "[REDACTED]", true},
			{"network_ip_redacted", "ip: mysql", "body.network_ip", "REDACTED", true},
			{"billing_card_digits", "card: mysql", "body.billing_card", "4111111111111111", true},
			{"user_ssn_digits", "ssn: mysql", "body.user_ssn", "123456789", true},
			{"card_last4_stays_clear", "card: mysql", "body.card_last4", "4242", false},
			{"card_customer_stays_clear", "card: mysql", "body.card_customer", "cust-24567", false},
			{"email_subject_stays_clear", "email: mysql", "body.email_subject", "Welcome", false},
			{"email_opt_in_stays_clear", "email: mysql", "body.email_opt_in", "true", false},
			{"phone_country_stays_clear", "phone: mysql", "body.phone_country", "US", false},
			{"ip_version_stays_clear", "ip: mysql", "body.ip_version", "4", false},
			{"card_id_stays_clear", "card: mysql", "body.card_id", "card-100", false},
			{"email_template_id_stays_clear", "email: mysql", "body.email_template_id", "tpl-1", false},
			{"email_verified_stays_clear", "email: mysql", "body.email_verified", "true", false},
			{"phone_status_stays_clear", "phone: mysql", "body.phone_status", "active", false},
			{"card_brand_stays_clear", "card: mysql", "body.card_brand", "visa", false},
			{"card_token_stays_clear", "card: mysql", "body.card_token", "tok-1", false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m := &models.Mock{Kind: models.MySQL, Spec: models.MockSpec{Metadata: map[string]string{PIIFieldsMetadataKey: tc.meta}}}
				rpm := NewRequestPlaceMatcher(m)
				if got := rpm.IsPlaceMasked(tc.path, tc.val); got != tc.wantMask {
					t.Fatalf("meta=%q path=%q val=%q: got %v, want %v", tc.meta, tc.path, tc.val, got, tc.wantMask)
				}
			})
		}
	})
}
