package integrations

import (
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

func TestLockNameSharedGuard_TwoTierAndFieldScoped(t *testing.T) {
	// 1. Real distributed locks:
	//    - Tier 1: ShedLock and Quartz count by name alone.
	//    - Tier 2: Any other lock/lease table, path, or key requires a second
	//      proof (known lock-owner or lock-time field, or Redis TTL+NX/XX) in
	//      the same recording.
	realLockMocks := []struct {
		name      string
		mk        *models.Mock
		nameField string
	}{
		{
			name: "tier1_pg_shedlock_by_name_alone",
			mk: &models.Mock{
				Name: "pg-shedlock-1",
				Kind: models.PostgresV3,
				Spec: models.MockSpec{
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							SQLNormalized: "DELETE FROM public.shedlock WHERE name = $1",
							Relations:     []string{"public.shedlock"},
						},
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			nameField: "shedlock.name",
		},
		{
			name: "tier1_mysql_qrtz_by_name_alone",
			mk: &models.Mock{
				Name: "mysql-qrtz-1",
				Kind: models.MySQL,
				Spec: models.MockSpec{
					MySQLRequests: []mysql.Request{
						{
							PacketBundle: mysql.PacketBundle{
								Message: &mysql.StmtPreparePacket{
									Query: "SELECT * FROM qrtz_locks WHERE lock_name = ? FOR UPDATE",
								},
							},
						},
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			nameField: "qrtz_locks.lock_name",
		},
		{
			name: "tier2_pg_job_locks_with_owner_and_time",
			mk: &models.Mock{
				Name: "pg-job-locks-1",
				Kind: models.PostgresV3,
				Spec: models.MockSpec{
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							SQLNormalized: `UPDATE "app"."job_locks" SET lock_until = $1, locked_by = $2 WHERE lock_name = $3`,
							Relations:     []string{"app.job_locks"},
						},
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			nameField: "lock_name",
		},
		{
			name: "tier2_http1_locks_with_query_proof",
			mk: &models.Mock{
				Name: "http1-lock-1",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: models.Method("POST"),
						URL:    "http://locks.local/locks/job1/renew?lock_until=2026-12-28T10:05:00Z&locked_by=pod-1",
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			nameField: "path.locks",
		},
		{
			name: "tier2_http2_locks_with_body_proof",
			mk: &models.Mock{
				Name: "http2-lock-1",
				Kind: models.HTTP2,
				Spec: models.MockSpec{
					HTTP2Req: &models.HTTP2Req{
						Method: models.Method("PUT"),
						URL:    "/locks/job1",
						Body:   `{"locked_by":"pod-1","lock_until":"2026-12-28T10:05:00Z"}`,
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			nameField: "path.locks",
		},
		{
			name: "tier2_http2_leases_with_holder_identity_proof",
			mk: &models.Mock{
				Name: "http2-lease-1",
				Kind: models.HTTP2,
				Spec: models.MockSpec{
					HTTP2Req: &models.HTTP2Req{
						Method: models.Method("PUT"),
						URL:    "/leases/job1",
						Body:   `{"holder_identity":"pod-1","renew_time":"2026-12-28T10:05:00Z"}`,
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			nameField: "path.leases",
		},
		{
			name: "tier2_grpc_lock_service_with_body_proof",
			mk: &models.Mock{
				Name: "grpc-lock-1",
				Kind: models.GRPC_EXPORT,
				Spec: models.MockSpec{
					GRPCReq: &models.GrpcReq{
						Headers: models.GrpcHeaders{
							PseudoHeaders: map[string]string{
								":path": "/locks.LockService/RenewLock",
							},
						},
						Body: models.GrpcLengthPrefixedMessage{
							DecodedData: `{"name":"job1","locked_by":"pod-1","lock_until":"2026-12-28T10:05:00Z"}`,
						},
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			nameField: "name",
		},
		{
			name: "tier2_mongo_distributed_locks_with_owner",
			mk: &models.Mock{
				Name: "mongo-lock-1",
				Kind: models.Mongo,
				Spec: models.MockSpec{
					MongoRequests: []models.MongoRequest{
						{
							Message: &models.MongoOpMessage{
								Sections: []string{`{ SectionSingle msg: {"update":"distributed_locks","updates":[{"q":{"_id":"job1"},"u":{"$set":{"locked_by":"pod-1","lock_until":"2026-12-28T10:05:00Z"}}}]}}`},
							},
						},
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			nameField: "_id",
		},
		{
			name: "tier2_redis_lock_key_with_px_nx",
			mk: &models.Mock{
				Name: "redis-lock-1",
				Kind: models.REDIS,
				Spec: models.MockSpec{
					GenericRequests: []models.Payload{
						{
							Origin: models.FromClient,
							Message: []models.OutputBinary{
								{Type: models.String, Data: "*6\r\n$3\r\nSET\r\n$9\r\nlock:job1\r\n$5\r\npod-1\r\n$2\r\nPX\r\n$5\r\n30000\r\n$2\r\nNX\r\n"},
							},
						},
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			nameField: "key",
		},
		{
			name: "tier2_metadata_lock_set_with_owner_proof",
			mk: &models.Mock{
				Name: "aero-lock-1",
				Kind: models.Aerospike,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"set":    "distributed_locks",
						"fields": "locked_by,lock_until",
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			nameField: "key",
		},
	}

	for _, tc := range realLockMocks {
		t.Run(tc.name, func(t *testing.T) {
			if !IsKnownLockRecording(tc.mk) {
				t.Fatalf("IsKnownLockRecording(%s) = false, want true", tc.name)
			}
			isLock := IsKnownLockRecording(tc.mk)
			namePol := LockNameRefusalPolicy(isLock, tc.nameField)
			if namePol != OutsideRecordingWriteRefuseLockName {
				t.Fatalf("LockNameRefusalPolicy(true, %q) = %v, want OutsideRecordingWriteRefuseLockName", tc.nameField, namePol)
			}

			ownDB := stubOutsideGuardDB{inTest: true, ownMock: map[string]bool{tc.mk.Name: true}}
			gapDB := stubOutsideGuardDB{outsideView: true, outsideMock: map[string]bool{tc.mk.Name: true}}
			bootDB := stubOutsideGuardDB{outsideView: true, beforeFirst: true, outsideMock: map[string]bool{tc.mk.Name: true}}

			// Lock NAME/KEY mismatch MUST be refused in EVERY state (own==true,
			// gap, app-start) for both isWrite=false and isWrite=true.
			for _, verdict := range []dynamicval.Verdict{dynamicval.VerdictUnclear, dynamicval.VerdictDifferent} {
				for _, isWrite := range []bool{false, true} {
					if AllowOutsideRecordingChangedValueWithKind(ownDB, tc.mk, verdict, dynamicval.KindNone, false, isWrite, namePol) {
						t.Errorf("own==true lock name (%v, isWrite=%v) must be refused", verdict, isWrite)
					}
					if AllowOutsideRecordingChangedValueWithKind(gapDB, tc.mk, verdict, dynamicval.KindNone, false, isWrite, namePol) {
						t.Errorf("gap lock name (%v, isWrite=%v) must be refused", verdict, isWrite)
					}
					if AllowOutsideRecordingChangedValueWithKind(bootDB, tc.mk, verdict, dynamicval.KindNone, false, isWrite, namePol) {
						t.Errorf("app-start lock name (%v, isWrite=%v) must be refused", verdict, isWrite)
					}
				}
			}

			// B2: Non-key fields on the SAME lock table (fencing_token, version,
			// counter, locked_by, lock_until, or empty/unspecified field) MUST
			// follow the normal v3.13.23 path: allowed on unused own==true and
			// app-start, refused in gap on VerdictUnclear.
			for _, nonKeyField := range []string{"fencing_token", "version", "counter", "retry_count", "locked_by", "lock_until", ""} {
				pol := LockNameRefusalPolicy(isLock, nonKeyField)
				if pol == OutsideRecordingWriteRefuseLockName {
					t.Fatalf("LockNameRefusalPolicy(true, %q) must not trigger lock-name refusal", nonKeyField)
				}
				for _, isWrite := range []bool{false, true} {
					if !AllowOutsideRecordingChangedValueWithKind(ownDB, tc.mk, dynamicval.VerdictUnclear, dynamicval.KindNone, false, isWrite, pol) {
						t.Errorf("own==true non-key field %q (isWrite=%v) must stay allowed as v3.13.23", nonKeyField, isWrite)
					}
					if !AllowOutsideRecordingChangedValueWithKind(bootDB, tc.mk, dynamicval.VerdictUnclear, dynamicval.KindNone, false, isWrite, pol) {
						t.Errorf("app-start non-key field %q (isWrite=%v) must stay allowed as v3.13.23", nonKeyField, isWrite)
					}
					if AllowOutsideRecordingChangedValueWithKind(gapDB, tc.mk, dynamicval.VerdictUnclear, dynamicval.KindNone, false, isWrite, pol) {
						t.Errorf("gap non-key field %q (isWrite=%v) with VerdictUnclear must stay refused", nonKeyField, isWrite)
					}
				}
			}

			// Callers that omit writePolicy completely (e.g. MySQL/Generic/TDS/HTTP
			// without specifying the differing field) MUST NOT suffer blind refusal
			// on own==true or app-start (B2).
			if !AllowOutsideRecordingChangedValueWithKind(ownDB, tc.mk, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
				t.Errorf("own==true caller omitting writePolicy must follow normal path (not blind-refuse)")
			}
			if !AllowOutsideRecordingChangedValueWithKind(bootDB, tc.mk, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
				t.Errorf("app-start caller omitting writePolicy must follow normal path (not blind-refuse)")
			}

			// App-minted UUID lock key, moved clock, and marked noise stay allowed.
			if !AllowOutsideRecordingChangedValueWithKind(ownDB, tc.mk, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false, namePol) {
				t.Errorf("own==true app-minted UUID lock key must stay allowed")
			}
			if !AllowOutsideRecordingChangedValueWithKind(bootDB, tc.mk, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, true, namePol) {
				t.Errorf("app-start app-minted UUID lock key must stay allowed")
			}
			if !AllowOutsideRecordingChangedValueWithKind(ownDB, tc.mk, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, false, namePol) {
				t.Errorf("own==true moved clock must stay allowed")
			}
			if !AllowOutsideRecordingChangedValueWithKind(ownDB, tc.mk, dynamicval.VerdictUnclear, dynamicval.KindNone, true, false, namePol) {
				t.Errorf("markedNoise must stay allowed")
			}
		})
	}

	// 2. B1 Business-data tables & paths whose names contain lock/lease words
	//    WITHOUT a lock-owner or lock-time second proof MUST NOT be classified
	//    as distributed locks, and MUST match v3.13.23 (allowed on unused
	//    own==true and app-start, refused between tests on VerdictUnclear).
	businessMocks := []struct {
		name  string
		mk    *models.Mock
		field string
	}{
		{
			name: "pg_leases_tenant_rent",
			mk: &models.Mock{
				Name: "pg-biz-leases",
				Kind: models.PostgresV3,
				Spec: models.MockSpec{
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							SQLNormalized: "UPDATE leases SET rent = $1 WHERE tenant = $2",
							Relations:     []string{"public.leases"},
						},
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			field: "name",
		},
		{
			name: "http2_put_leases_42",
			mk: &models.Mock{
				Name: "h2-biz-leases-42",
				Kind: models.HTTP2,
				Spec: models.MockSpec{
					HTTP2Req: &models.HTTP2Req{
						Method: models.Method("PUT"),
						URL:    "/leases/42",
						Body:   `{"tenant":"alice","rent":2500}`,
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			field: "path.leases",
		},
		{
			name: "http1_put_leases_42",
			mk: &models.Mock{
				Name: "h1-biz-leases-42",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: models.Method("PUT"),
						URL:    "http://rentals.local/leases/42",
						Body:   `{"tenant":"alice","rent":2500}`,
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			field: "path.leases",
		},
		{
			name: "mysql_door_lock",
			mk: &models.Mock{
				Name: "mysql-biz-door-lock",
				Kind: models.MySQL,
				Spec: models.MockSpec{
					MySQLRequests: []mysql.Request{
						{
							PacketBundle: mysql.PacketBundle{
								Message: &mysql.QueryPacket{
									Query: "UPDATE door_lock SET state = 'locked' WHERE name = 'front-door'",
								},
							},
						},
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			field: "name",
		},
		{
			name: "pg_account_locks",
			mk: &models.Mock{
				Name: "pg-biz-account-locks",
				Kind: models.PostgresV3,
				Spec: models.MockSpec{
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							SQLNormalized: "UPDATE account_locks SET reason = $1 WHERE id = $2",
							Relations:     []string{"account_locks"},
						},
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			field: "id",
		},
		{
			name: "grpc_lease_service_without_second_proof",
			mk: &models.Mock{
				Name: "grpc-biz-lease",
				Kind: models.GRPC_EXPORT,
				Spec: models.MockSpec{
					GRPCReq: &models.GrpcReq{
						Headers: models.GrpcHeaders{
							PseudoHeaders: map[string]string{":path": "/rentals.LeaseService/RenewLease"},
						},
						Body: models.GrpcLengthPrefixedMessage{
							DecodedData: `{"lease_id":"apt-42","tenant":"alice","rent":2500}`,
						},
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			field: "lease_id",
		},
		{
			name: "pg_ordinary_stock",
			mk: &models.Mock{
				Name: "pg-ord-stock",
				Kind: models.PostgresV3,
				Spec: models.MockSpec{
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							SQLNormalized: "UPDATE stock SET seen_at = $1 WHERE sku = $2",
							Relations:     []string{"public.stock"},
						},
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			field: "name",
		},
	}

	for _, tc := range businessMocks {
		t.Run("business_"+tc.name, func(t *testing.T) {
			if IsKnownLockRecording(tc.mk) {
				t.Fatalf("business mock %s must NOT be classified as a distributed lock", tc.name)
			}
			pol := LockNameRefusalPolicy(IsKnownLockRecording(tc.mk), tc.field)
			if pol == OutsideRecordingWriteRefuseLockName {
				t.Fatalf("business mock %s must not get OutsideRecordingWriteRefuseLockName", tc.name)
			}

			ownUnused := stubOutsideGuardDB{inTest: true, ownMock: map[string]bool{tc.mk.Name: true}}
			ownUsed := stubOutsideGuardDB{inTest: true, ownMock: map[string]bool{tc.mk.Name: true}, usedMock: map[string]bool{tc.mk.Name: true}}
			gapDB := stubOutsideGuardDB{outsideView: true, outsideMock: map[string]bool{tc.mk.Name: true}}
			bootDB := stubOutsideGuardDB{outsideView: true, beforeFirst: true, outsideMock: map[string]bool{tc.mk.Name: true}}

			// Matches v3.13.23: unused own==true and app-start allowed; used own
			// read and between-tests VerdictUnclear refused.
			if !AllowOutsideRecordingChangedValueWithKind(ownUnused, tc.mk, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, pol) {
				t.Errorf("business %s unused own==true must stay allowed (v3.13.23)", tc.name)
			}
			if !AllowOutsideRecordingChangedValueWithKind(bootDB, tc.mk, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, pol) {
				t.Errorf("business %s app-start must stay allowed (v3.13.23)", tc.name)
			}
			if AllowOutsideRecordingChangedValueWithKind(ownUsed, tc.mk, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, pol) {
				t.Errorf("business %s used own==true (isWrite=false) must stay refused", tc.name)
			}
			if AllowOutsideRecordingChangedValueWithKind(gapDB, tc.mk, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, pol) {
				t.Errorf("business %s between-tests VerdictUnclear must stay refused", tc.name)
			}
		})
	}
}

func TestLockNameSharedGuard_ZeroAllocHotPath(t *testing.T) {
	sqlShed := "UPDATE shedlock SET lock_until = $1, locked_by = $2, fencing_token = $3 WHERE name = $4"
	sqlLease := "UPDATE leases SET rent = $1 WHERE tenant = $2"
	httpLockURL := "/locks/job1/renew?lock_until=2026-12-28T10:05:00Z&locked_by=pod-1"
	httpBizURL := "/leases/42"
	httpBizBody := `{"tenant":"alice","rent":2500}`

	if !ClassifyLockShape(sqlShed, "") {
		t.Fatal("expected shedlock SQL to classify as lock")
	}
	if ClassifyLockShape(sqlLease, "") {
		t.Fatal("expected leases(tenant, rent) SQL not to classify as lock")
	}
	if !ClassifyLockShape(httpLockURL, "") {
		t.Fatal("expected /locks/job1/renew with lock_until+locked_by to classify as lock")
	}
	if ClassifyLockShape(httpBizURL, httpBizBody) {
		t.Fatal("expected PUT /leases/42 with tenant+rent not to classify as lock")
	}

	mk := &models.Mock{
		Name:         "pg-shed-alloc",
		Kind:         models.PostgresV3,
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
	ownDB := stubOutsideGuardDB{inTest: true, ownMock: map[string]bool{mk.Name: true}}

	// Verify 0 heap allocations on ClassifyLockShape, LockNameRefusalPolicy,
	// and AllowOutsideRecordingChangedValueWithKind.
	if allocs := testing.AllocsPerRun(100, func() {
		_ = ClassifyLockShape(sqlShed, "")
		_ = ClassifyLockShape(sqlLease, "")
		_ = ClassifyLockShape(httpLockURL, "")
		_ = ClassifyLockShape(httpBizURL, httpBizBody)
	}); allocs != 0 {
		t.Errorf("ClassifyLockShape allocated %.1f allocs/run, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		_ = LockNameRefusalPolicy(true, "shedlock.name")
		_ = LockNameRefusalPolicy(true, "fencing_token")
		_ = LockNameRefusalPolicy(false, "path.leases")
	}); allocs != 0 {
		t.Errorf("LockNameRefusalPolicy allocated %.1f allocs/run, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		_ = AllowOutsideRecordingChangedValueWithKind(ownDB, mk, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, OutsideRecordingWriteRefuseLockName)
		_ = AllowOutsideRecordingChangedValueWithKind(ownDB, mk, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false)
	}); allocs != 0 {
		t.Errorf("AllowOutsideRecordingChangedValueWithKind allocated %.1f allocs/run, want 0", allocs)
	}
}
