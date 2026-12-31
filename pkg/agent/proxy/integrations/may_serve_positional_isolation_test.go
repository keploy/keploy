package integrations

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

func TestMayServe_PositionalNeighbourIsolation_RefusesStranger(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	openStart := base.Add(10 * time.Minute)
	openEnd := base.Add(20 * time.Minute)

	cases := []struct {
		name      string
		kind      models.Kind
		piiFields string
		maskedKey string
		clearKey  string
		recMaskA  string
		recMaskB  string
		liveMask  string
	}{
		{
			name:      "redis_key_seg_1_masked_seg_0_customer",
			kind:      models.REDIS,
			piiFields: "phone: key.seg.1",
			maskedKey: "key.seg.1",
			clearKey:  "key.seg.0",
			recMaskA:  "+1-555-0100",
			recMaskB:  "+1-555-0200",
			liveMask:  "+1-555-9999",
		},
		{
			name:      "redis_args_1_masked_args_2_customer",
			kind:      models.REDIS,
			piiFields: "phone: redis.args.1",
			maskedKey: "args.1",
			clearKey:  "args.2",
			recMaskA:  "+1-555-0100",
			recMaskB:  "+1-555-0200",
			liveMask:  "+1-555-9999",
		},
		{
			name:      "mysql_parameters_1_masked_2_customer",
			kind:      models.MySQL,
			piiFields: "phone: mysql.body.parameters.1.value",
			maskedKey: "body.parameters.1.value",
			clearKey:  "body.parameters.2.value",
			recMaskA:  "+1-555-0100",
			recMaskB:  "+1-555-0200",
			liveMask:  "+1-555-9999",
		},
		{
			name:      "sqs_param_1_masked_2_customer",
			kind:      models.Kind("SQS"),
			piiFields: "email: sqs.MessageBody.param.1",
			maskedKey: "param.1",
			clearKey:  "param.2",
			recMaskA:  "aaaa@example.com",
			recMaskB:  "bbbb@example.com",
			liveMask:  "real@example.com",
		},
		{
			name:      "aerospike_bin_1_masked_2_customer",
			kind:      models.Aerospike,
			piiFields: "phone: aerospike.bin.1",
			maskedKey: "bin.1",
			clearKey:  "bin.2",
			recMaskA:  "+1-555-0100",
			recMaskB:  "+1-555-0200",
			liveMask:  "+1-555-9999",
		},
		{
			name:      "grpc_wire_2_masked_3_customer",
			kind:      models.GRPC_EXPORT,
			piiFields: "email: grpc.body.2",
			maskedKey: "2",
			clearKey:  "3",
			recMaskA:  "aaaa@example.com",
			recMaskB:  "bbbb@example.com",
			liveMask:  "real@example.com",
		},
	}

	var gen uint64 = 950
	for _, tc := range cases {
		gen++
		t.Run(tc.name, func(t *testing.T) {
			meta := map[string]string{
				mocknoise.PIIMetadataKey:       "v1",
				mocknoise.PIIFieldsMetadataKey: tc.piiFields,
			}
			extract := func(m *models.Mock) []ClearIDEntry {
				return []ClearIDEntry{
					{Field: tc.clearKey, Value: m.Spec.Metadata["kv:"+tc.clearKey]},
					{Field: tc.maskedKey, Value: m.Spec.Metadata["kv:"+tc.maskedKey]},
				}
			}
			mk := func(name string, ts time.Time, cust, maskVal string) *models.Mock {
				return makeMayServeKindMock(tc.kind, name, ts, map[string]string{
					tc.clearKey:  cust,
					tc.maskedKey: maskVal,
				}, meta, nil)
			}

			prevA := mk("prev-a", base.Add(1*time.Minute), "cust-24567", tc.recMaskA)
			prevB := mk("prev-b", base.Add(2*time.Minute), "cust-88888", tc.recMaskB)
			ownA1 := mk("own-a1", openStart.Add(1*time.Second), "cust-24567", tc.recMaskA)
			ownA2 := mk("own-a2", openStart.Add(2*time.Second), "cust-24567", tc.recMaskA)
			ownB1 := mk("own-b1", openStart.Add(3*time.Second), "cust-88888", tc.recMaskB)

			db := newMayServeTestStore(gen, []*models.Mock{prevA, prevB, ownA1, ownA2, ownB1}, []*models.Mock{ownA1, ownA2, ownB1}, openStart, openEnd, nil)
			cfg := MayServeConfig{DB: db, Kind: tc.kind, Extract: extract}

			liveFor := func(cust string) []ClearIDEntry {
				return []ClearIDEntry{
					{Field: tc.clearKey, Value: cust},
					{Field: tc.maskedKey, Value: tc.liveMask},
				}
			}

			if !MayServe(cfg, ownA1, liveFor("cust-24567")) {
				t.Fatalf("recorded cust-24567 at clear neighbour %q MUST be served", tc.clearKey)
			}
			if MayServe(cfg, ownA1, liveFor("cust-99999")) {
				t.Fatalf("unrecorded stranger cust-99999 at clear neighbour %q MUST be refused on ownA1 (mask on %q must NOT leak)", tc.clearKey, tc.maskedKey)
			}
			if MayServe(cfg, ownB1, liveFor("cust-99999")) {
				t.Fatalf("unrecorded stranger cust-99999 at clear neighbour %q MUST be refused on ownB1", tc.clearKey)
			}
			if MayServe(cfg, ownB1, liveFor("cust-24567")) {
				t.Fatalf("extra cust-24567 MUST NOT steal ownB1")
			}
		})
	}
}

func TestMayServe_BareKindPIIFields_ServesRecordedAndRefusesStranger(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	openStart := base.Add(10 * time.Minute)
	openEnd := base.Add(20 * time.Minute)

	cases := []struct {
		name      string
		kind      models.Kind
		piiFields string
		maskedKey string
		clearKey  string
		custA     string
		custB     string
		custC     string
		recMaskA  string
		recMaskB  string
		liveMask  string
	}{
		{
			name:      "zookeeper_json_phone_bare_kind",
			kind:      models.Kind("ZooKeeper"),
			piiFields: "phone: zookeeper",
			maskedKey: "body.phone",
			clearKey:  "body.customer",
			custA:     "cust-24567",
			custB:     "cust-88888",
			custC:     "cust-99999",
			recMaskA:  "+1-555-010-9876",
			recMaskB:  "+1-555-020-1234",
			liveMask:  "+1-555-999-4444",
		},
		{
			name:      "zookeeper_form_phone_bare_kind",
			kind:      models.Kind("ZooKeeper"),
			piiFields: "phone: zookeeper",
			maskedKey: "body.phone",
			clearKey:  "body.customer",
			custA:     "cust-20261230-00017",
			custB:     "cust-20261230-00088",
			custC:     "cust-20261230-00099",
			recMaskA:  "555-010-9876",
			recMaskB:  "555-020-1234",
			liveMask:  "555-999-4444",
		},
		{
			name:      "zookeeper_numeric_cust_id_phone_bare_kind",
			kind:      models.Kind("ZooKeeper"),
			piiFields: "phone: zookeeper",
			maskedKey: "body.phone",
			clearKey:  "body.customer_id",
			custA:     "9876543210",
			custB:     "9876543211",
			custC:     "9876543219",
			recMaskA:  "+1-555-010-9876",
			recMaskB:  "+1-555-020-1234",
			liveMask:  "+1-555-999-4444",
		},
		{
			name:      "zookeeper_path_cust_phone_bare_kind",
			kind:      models.Kind("ZooKeeper"),
			piiFields: "phone: zookeeper",
			maskedKey: "body.phone",
			clearKey:  "path",
			custA:     "/orders/d2/cust-24567",
			custB:     "/orders/d2/cust-88888",
			custC:     "/orders/d2/cust-99999",
			recMaskA:  "+1-555-010-9876",
			recMaskB:  "+1-555-020-1234",
			liveMask:  "+1-555-999-4444",
		},
		{
			name:      "mysql_email_bare_kind",
			kind:      models.MySQL,
			piiFields: "email: mysql",
			maskedKey: "body.parameters.1.value",
			clearKey:  "body.parameters.2.value",
			custA:     "cust-24567",
			custB:     "cust-88888",
			custC:     "cust-99999",
			recMaskA:  "aaaa@example.com",
			recMaskB:  "bbbb@example.com",
			liveMask:  "real@example.com",
		},
		{
			name:      "redis_phone_bare_kind",
			kind:      models.REDIS,
			piiFields: "phone: redis",
			maskedKey: "args.1",
			clearKey:  "args.2",
			custA:     "cust-24567",
			custB:     "cust-88888",
			custC:     "cust-99999",
			recMaskA:  "+1-555-010-9876",
			recMaskB:  "+1-555-020-1234",
			liveMask:  "+1-555-999-4444",
		},
		{
			name:      "grpc_email_bare_kind",
			kind:      models.GRPC_EXPORT,
			piiFields: "email: grpc",
			maskedKey: "2",
			clearKey:  "3",
			custA:     "cust-24567",
			custB:     "cust-88888",
			custC:     "cust-99999",
			recMaskA:  "aaaa@example.com",
			recMaskB:  "bbbb@example.com",
			liveMask:  "real@example.com",
		},
	}

	var gen uint64 = 980
	for _, tc := range cases {
		gen++
		t.Run(tc.name, func(t *testing.T) {
			meta := map[string]string{
				mocknoise.PIIMetadataKey:       "v1",
				mocknoise.PIIFieldsMetadataKey: tc.piiFields,
			}
			extract := func(m *models.Mock) []ClearIDEntry {
				return []ClearIDEntry{
					{Field: tc.clearKey, Value: m.Spec.Metadata["kv:"+tc.clearKey]},
					{Field: tc.maskedKey, Value: m.Spec.Metadata["kv:"+tc.maskedKey]},
				}
			}
			mk := func(name string, ts time.Time, cust, maskVal string) *models.Mock {
				return makeMayServeKindMock(tc.kind, name, ts, map[string]string{
					tc.clearKey:  cust,
					tc.maskedKey: maskVal,
				}, meta, nil)
			}

			prevA := mk("prev-a", base.Add(1*time.Minute), tc.custA, tc.recMaskA)
			prevB := mk("prev-b", base.Add(2*time.Minute), tc.custB, tc.recMaskB)
			ownA1 := mk("own-a1", openStart.Add(1*time.Second), tc.custA, tc.recMaskA)
			ownA2 := mk("own-a2", openStart.Add(2*time.Second), tc.custA, tc.recMaskA)
			ownB1 := mk("own-b1", openStart.Add(3*time.Second), tc.custB, tc.recMaskB)

			db := newMayServeTestStore(gen, []*models.Mock{prevA, prevB, ownA1, ownA2, ownB1}, []*models.Mock{ownA1, ownA2, ownB1}, openStart, openEnd, nil)
			cfg := MayServeConfig{DB: db, Kind: tc.kind, Extract: extract}

			liveFor := func(cust string) []ClearIDEntry {
				return []ClearIDEntry{
					{Field: tc.clearKey, Value: cust},
					{Field: tc.maskedKey, Value: tc.liveMask},
				}
			}

			if !MayServe(cfg, ownA1, liveFor(tc.custA)) {
				t.Fatalf("recorded %q with rotated masked value under %q MUST be served", tc.custA, tc.piiFields)
			}
			if MayServe(cfg, ownA1, liveFor(tc.custC)) {
				t.Fatalf("unrecorded stranger %q MUST be refused on ownA1 under %q", tc.custC, tc.piiFields)
			}
			if MayServe(cfg, ownB1, liveFor(tc.custC)) {
				t.Fatalf("unrecorded stranger %q MUST be refused on ownB1 under %q", tc.custC, tc.piiFields)
			}
			if MayServe(cfg, ownB1, liveFor(tc.custA)) {
				t.Fatalf("extra %q MUST NOT steal ownB1 under %q", tc.custA, tc.piiFields)
			}
		})
	}
}
