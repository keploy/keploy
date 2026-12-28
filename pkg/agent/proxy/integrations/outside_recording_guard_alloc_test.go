//go:build !race

package integrations

import (
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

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
	var ownDB MockMemDb = &stubOutsideGuardDB{inTest: true, ownMock: map[string]bool{mk.Name: true}}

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
