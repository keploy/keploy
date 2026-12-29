package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func TestMockManager_SharedLockNameTwoTierAndFencingTokenM0AndM1(t *testing.T) {
	for _, proven := range []bool{false, true} {
		mode := "M0_nonexact"
		if proven {
			mode = "M1_exact"
		}
		t.Run(mode, func(t *testing.T) {
			provenswitch.Pin(proven)
			t.Cleanup(provenswitch.Unpin)

			base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
			w1 := models.TestWindow{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(12 * time.Second)}
			w2 := models.TestWindow{TestCase: "test-2", Start: base.Add(20 * time.Second), End: base.Add(22 * time.Second)}

			mkPG := func(name, sql, rel string, ts time.Time, lt models.Lifetime, filt bool) *models.Mock {
				return &models.Mock{
					Version: models.GetVersion(),
					Name:    name,
					Kind:    models.PostgresV3,
					Spec: models.MockSpec{
						PostgresV3: &models.PostgresV3Spec{
							Type: models.PostgresV3TypeQuery,
							Query: &models.PostgresV3QuerySpec{
								SQLNormalized: sql,
								Relations:     []string{rel},
							},
						},
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(2 * time.Millisecond),
					},
					TestModeInfo: models.TestModeInfo{Lifetime: lt, IsFiltered: filt},
				}
			}

			shedSQL := "UPDATE shedlock SET lock_until = $1, locked_by = $2, fencing_token = $3 WHERE name = $4"
			leaseSQL := "UPDATE leases SET rent = $1 WHERE tenant = $2"

			// Boot/outside recordings.
			shedBoot := mkPG("shed-boot", shedSQL, "public.shedlock", base.Add(1*time.Second), models.LifetimeSession, false)
			leaseBoot := mkPG("lease-boot", leaseSQL, "public.leases", base.Add(1500*time.Millisecond), models.LifetimeSession, false)
			doorBoot := &models.Mock{
				Version: models.GetVersion(),
				Name:    "door-boot",
				Kind:    models.MySQL,
				Spec: models.MockSpec{
					MySQLRequests: []mysql.Request{
						{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "UPDATE door_lock SET state = 'open' WHERE name = 'front'"}}},
					},
					ReqTimestampMock: base.Add(2 * time.Second),
					ResTimestampMock: base.Add(2*time.Second + 2*time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			}
			putLease42Boot := &models.Mock{
				Version: models.GetVersion(),
				Name:    "put-lease42-boot",
				Kind:    models.HTTP2,
				Spec: models.MockSpec{
					HTTP2Req:         &models.HTTP2Req{Method: models.Method("PUT"), URL: "/leases/42", Body: `{"tenant":"alice","rent":2500}`},
					ReqTimestampMock: base.Add(2500 * time.Millisecond),
					ResTimestampMock: base.Add(2502 * time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			}

			// Own recordings inside test-1's window.
			shedOwn := mkPG("shed-t1-own", shedSQL, "public.shedlock", w1.Start.Add(40*time.Millisecond), models.LifetimePerTest, true)
			leaseOwn := mkPG("lease-t1-own", leaseSQL, "public.leases", w1.Start.Add(50*time.Millisecond), models.LifetimePerTest, true)
			doorOwn := &models.Mock{
				Version: models.GetVersion(),
				Name:    "door-t1-own",
				Kind:    models.MySQL,
				Spec: models.MockSpec{
					MySQLRequests: []mysql.Request{
						{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "UPDATE door_lock SET state = 'open' WHERE name = 'front'"}}},
					},
					ReqTimestampMock: w1.Start.Add(60 * time.Millisecond),
					ResTimestampMock: w1.Start.Add(62 * time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
			}
			putLease42Own := &models.Mock{
				Version: models.GetVersion(),
				Name:    "put-lease42-t1-own",
				Kind:    models.HTTP2,
				Spec: models.MockSpec{
					HTTP2Req:         &models.HTTP2Req{Method: models.Method("PUT"), URL: "/leases/42", Body: `{"tenant":"alice","rent":2500}`},
					ReqTimestampMock: w1.Start.Add(70 * time.Millisecond),
					ResTimestampMock: w1.Start.Add(72 * time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
			}
			h2LockOwn := &models.Mock{
				Version: models.GetVersion(),
				Name:    "h2-lock-t1-own",
				Kind:    models.HTTP2,
				Spec: models.MockSpec{
					HTTP2Req: &models.HTTP2Req{
						Method: models.Method("PUT"),
						URL:    "/locks/job1",
						Body:   `{"locked_by":"pod-1","lock_until":"2026-12-28T12:05:00Z","fencing_token":"41"}`,
					},
					ReqTimestampMock: w1.Start.Add(80 * time.Millisecond),
					ResTimestampMock: w1.Start.Add(82 * time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
			}

			bootPool := []*models.Mock{shedBoot, leaseBoot, doorBoot, putLease42Boot}
			ownPool := []*models.Mock{shedOwn, leaseOwn, doorOwn, putLease42Own, h2LockOwn}

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SeedRecordedWindows([]models.TestWindow{w1, w2})
			mm.SeedStartupCutoff(w1.Start)

			mm.SetMocksWithWindow(ownPool, bootPool, models.BaseTime, base.Add(time.Hour))
			if proven {
				mm.ServeExactPool(models.PoolKeyNone, []string{shedBoot.Name, leaseBoot.Name, doorBoot.Name, putLease42Boot.Name})
			}

			// Decide lock-call classification ONCE per call/shape.
			isShedLock := integrations.ClassifyLockShape(shedSQL, "")
			isLeaseLock := integrations.ClassifyLockShape(leaseSQL, "")
			isDoorLock := integrations.ClassifyLockShape("UPDATE door_lock SET state = 'open' WHERE name = 'front'", "")
			isPutLease42Lock := integrations.ClassifyLockShape("/leases/42", `{"tenant":"alice","rent":2500}`)
			isH2Lock := integrations.ClassifyLockShape("/locks/job1", `{"locked_by":"pod-1","lock_until":"2026-12-28T12:05:00Z","fencing_token":"41"}`)

			if !isShedLock || !isH2Lock {
				t.Fatalf("real locks must classify true: shed=%v h2Lock=%v", isShedLock, isH2Lock)
			}
			if isLeaseLock || isDoorLock || isPutLease42Lock {
				t.Fatalf("business tables/paths must classify false: leases=%v door=%v putLease42=%v", isLeaseLock, isDoorLock, isPutLease42Lock)
			}

			// 1. App start:
			bootHeld, _ := integrations.HoldToRound(mm, mm.MarkCallRound())
			if integrations.AllowOutsideRecordingChangedValueWithKind(bootHeld, shedBoot, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, integrations.LockNameRefusalPolicy(isShedLock, "name")) {
				t.Fatalf("app-start shedlock lock name must be refused")
			}
			if !integrations.AllowOutsideRecordingChangedValueWithKind(bootHeld, shedBoot, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, integrations.LockNameRefusalPolicy(isShedLock, "fencing_token")) {
				t.Fatalf("app-start shedlock fencing_token must stay allowed (v3.13.23)")
			}
			if !integrations.AllowOutsideRecordingChangedValueWithKind(bootHeld, leaseBoot, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, integrations.LockNameRefusalPolicy(isLeaseLock, "tenant")) {
				t.Fatalf("app-start leases(tenant, rent) must stay allowed (v3.13.23)")
			}
			if !integrations.AllowOutsideRecordingChangedValueWithKind(bootHeld, doorBoot, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, integrations.LockNameRefusalPolicy(isDoorLock, "name")) {
				t.Fatalf("app-start door_lock must stay allowed (v3.13.23)")
			}
			if !integrations.AllowOutsideRecordingChangedValueWithKind(bootHeld, putLease42Boot, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, integrations.LockNameRefusalPolicy(isPutLease42Lock, "path.leases")) {
				t.Fatalf("app-start PUT /leases/42 must stay allowed (v3.13.23)")
			}

			// 2. Open test-1 (own == true):
			if proven {
				mm.ServeExactTest("test-1", ownPool)
			} else {
				mm.SetMocksWithWindow(ownPool, bootPool, w1.Start, w1.End)
			}
			openHeld, _ := integrations.HoldToRound(mm, mm.MarkCallRound())
			stagedOpen, err := openHeld.GetPerTestMocksInWindow()
			if err != nil {
				t.Fatalf("GetPerTestMocksInWindow: %v", err)
			}
			byName := make(map[string]*models.Mock, len(stagedOpen))
			for _, mk := range stagedOpen {
				if mk != nil {
					byName[mk.Name] = mk
				}
			}
			if integrations.AllowOutsideRecordingChangedValueWithKind(openHeld, byName[shedOwn.Name], dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, integrations.LockNameRefusalPolicy(isShedLock, "name")) {
				t.Fatalf("open-test own shedlock lock name must be refused")
			}
			if !integrations.AllowOutsideRecordingChangedValueWithKind(openHeld, byName[shedOwn.Name], dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, integrations.LockNameRefusalPolicy(isShedLock, "fencing_token")) {
				t.Fatalf("open-test own shedlock fencing_token must stay allowed (v3.13.23)")
			}
			if integrations.AllowOutsideRecordingChangedValueWithKind(openHeld, byName[h2LockOwn.Name], dynamicval.VerdictUnclear, dynamicval.KindNone, false, true, integrations.LockNameRefusalPolicy(isH2Lock, "path.locks")) {
				t.Fatalf("open-test own PUT /locks/job1 lock name must be refused")
			}
			if !integrations.AllowOutsideRecordingChangedValueWithKind(openHeld, byName[h2LockOwn.Name], dynamicval.VerdictUnclear, dynamicval.KindNone, false, true, integrations.LockNameRefusalPolicy(isH2Lock, "body.fencing_token")) {
				t.Fatalf("open-test own PUT /locks/job1 fencing_token must stay allowed (v3.13.23)")
			}
			if !integrations.AllowOutsideRecordingChangedValueWithKind(openHeld, byName[leaseOwn.Name], dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, integrations.LockNameRefusalPolicy(isLeaseLock, "tenant")) {
				t.Fatalf("open-test own leases(tenant, rent) must stay allowed (v3.13.23)")
			}
			if !integrations.AllowOutsideRecordingChangedValueWithKind(openHeld, byName[doorOwn.Name], dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, integrations.LockNameRefusalPolicy(isDoorLock, "name")) {
				t.Fatalf("open-test own door_lock must stay allowed (v3.13.23)")
			}
			if !integrations.AllowOutsideRecordingChangedValueWithKind(openHeld, byName[putLease42Own.Name], dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, integrations.LockNameRefusalPolicy(isPutLease42Lock, "path.leases")) {
				t.Fatalf("open-test own PUT /leases/42 must stay allowed (v3.13.23)")
			}

			// 3. Gap after test-1 (between tests):
			if proven {
				mm.ServeExactPool(models.PoolKeyNone, []string{shedBoot.Name, leaseBoot.Name, doorBoot.Name, putLease42Boot.Name})
				mm.EndRunTest("test-1")
			} else {
				mm.CloseActiveTestWindow()
				mm.EndRunTest("test-1")
			}
			gapHeld, _ := integrations.HoldToRound(mm, mm.MarkCallRound())
			if integrations.AllowOutsideRecordingChangedValueWithKind(gapHeld, shedBoot, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, integrations.LockNameRefusalPolicy(isShedLock, "name")) {
				t.Fatalf("gap shedlock lock name must be refused")
			}
			if integrations.AllowOutsideRecordingChangedValueWithKind(gapHeld, leaseBoot, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, integrations.LockNameRefusalPolicy(isLeaseLock, "tenant")) {
				t.Fatalf("gap leases(tenant, rent) VerdictUnclear must stay refused (v3.13.23)")
			}
			if integrations.AllowOutsideRecordingChangedValueWithKind(gapHeld, doorBoot, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, integrations.LockNameRefusalPolicy(isDoorLock, "name")) {
				t.Fatalf("gap door_lock VerdictUnclear must stay refused (v3.13.23)")
			}
			if integrations.AllowOutsideRecordingChangedValueWithKind(gapHeld, putLease42Boot, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false, integrations.LockNameRefusalPolicy(isPutLease42Lock, "path.leases")) {
				t.Fatalf("gap PUT /leases/42 VerdictUnclear must stay refused (v3.13.23)")
			}
		})
	}
}
