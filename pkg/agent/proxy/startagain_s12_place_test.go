package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestAppStartSQSDeleteMessageUnreachedPlaceHiddenAndRefused verifies that an
// AWS SQS DeleteMessage / ChangeMessageVisibility recording whose worker entry
// is placed at an unreached test (e.g. place: post-url-1 before post-url-1
// opens) or is owned by a test (excluded from ServeExactWorker and
// ServeExactPool) stays hidden and refused at app start across OutsideTestPool,
// RangeAppStartByKeys, RangeRecordedSet, IsAppStartHidden, InPool,
// appStartPreAdmit / ClaimAppStartDiskMock, and MarkMockAsUsed /
// DeleteFilteredMock -- while a reached worker or pool-shown DeleteMessage
// remains visible and repeatable at app start, and the placed worker becomes
// visible once its place test is reached.
func TestAppStartSQSDeleteMessageUnreachedPlaceHiddenAndRefused(t *testing.T) {
	cutoff := exactT0.Add(time.Second)

	makeSQSDelete := func(name string, off time.Duration, queryProto bool) *models.Mock {
		mk := startAgainMock(name, models.HTTP, off, models.LifetimePerTest, map[string]string{
			models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
		})
		if queryProto {
			mk.Spec.HTTPReq = &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://127.0.0.1:4566/000000000000/localstack-queue/",
				Header: map[string]string{"Host": "127.0.0.1:4566"},
				Body:   "Action=DeleteMessage&QueueUrl=http%3A%2F%2F127.0.0.1%3A4566%2F000000000000%2Flocalstack-queue&ReceiptHandle=rh-placed&Version=2012-11-05",
			}
			mk.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: `<DeleteMessageResponse/>`}
		} else {
			mk.Spec.HTTPReq = &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://127.0.0.1:4566/000000000000/localstack-queue/",
				Header: map[string]string{
					"Host":         "127.0.0.1:4566",
					"X-Amz-Target": "AmazonSQS.DeleteMessage",
				},
				Body: `{"QueueUrl":"http://127.0.0.1:4566/000000000000/localstack-queue","ReceiptHandle":"rh-placed"}`,
			}
			mk.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: `{}`}
		}
		return mk
	}

	makeBootPoll := func(name string, off time.Duration) *models.Mock {
		mk := startAgainMock(name, models.HTTP, off, models.LifetimePerTest, map[string]string{
			models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
		})
		mk.Spec.HTTPReq = &models.HTTPReq{
			Method: models.Method("POST"),
			URL:    "http://127.0.0.1:4566/000000000000/localstack-queue/",
			Header: map[string]string{
				"Host":         "127.0.0.1:4566",
				"X-Amz-Target": "AmazonSQS.ReceiveMessage",
			},
			Body: `{"QueueUrl":"http://127.0.0.1:4566/000000000000/localstack-queue"}`,
		}
		mk.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: `{"Messages":[{"MessageId":"m1","ReceiptHandle":"rh-placed"}]}`}
		return mk
	}

	for _, tc := range []struct {
		name       string
		queryProto bool
		hasReached bool
	}{
		{name: "json_with_reached_boot_worker", queryProto: false, hasReached: true},
		{name: "query_with_reached_boot_worker", queryProto: true, hasReached: true},
		{name: "json_no_reached_workers", queryProto: false, hasReached: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bootPoll := makeBootPoll("mock-2", 200*time.Millisecond)
			placedDel := makeSQSDelete("mock-6", 1500*time.Millisecond, tc.queryProto)
			reachedDel := makeSQSDelete("mock-6-reached", 1600*time.Millisecond, tc.queryProto)

			all := []*models.Mock{bootPoll, placedDel}
			reachedWorkers := []string{}
			if tc.hasReached {
				all = append(all, reachedDel)
				reachedWorkers = []string{bootPoll.Name, reachedDel.Name}
			}

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SetExactMatching(true)
			mm.SeedStartupCutoff(cutoff)
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "post-url-1", Start: cutoff, End: exactT0.Add(1400 * time.Millisecond)},
				{TestCase: "post-url-2", Start: exactT0.Add(2 * time.Second), End: exactT0.Add(2500 * time.Millisecond)},
			})
			mm.SetPoolNames(mockNamesOf(all))
			mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
				if kind != models.HTTP {
					return nil
				}
				for _, mk := range all {
					if isResident != nil && !isResident(mk.Name) {
						continue
					}
					cur := mk
					if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
						break
					}
				}
				return nil
			}, true)
			mm.SetMocksWithWindow(all, nil, models.BaseTime, exactT0.Add(time.Hour))
			// Emulate today's rules at app start: mock-6 has place: post-url-1
			// so ServeExactWorker omits mock-6, and ServeExactPool is empty.
			mm.ServeExactWorker(reachedWorkers)
			mm.ServeExactPool(models.PoolKeyNone, nil)

			// 1. OutsideTestPool must hide placedDel (and include reachedDel when reached).
			pool, _, ok := integrations.OutsideTestPool(mm, models.HTTP)
			if !ok {
				t.Fatal("OutsideTestPool(HTTP) ok=false at app start")
			}
			assertExcludesMock(t, "OutsideTestPool(HTTP)", pool, placedDel.Name)
			if tc.hasReached {
				assertContainsMock(t, "OutsideTestPool(HTTP)", pool, reachedDel.Name)
			}

			// 2. RangeAppStartByKeys must hide placedDel (and include reachedDel when reached).
			var diskSeen []*models.Mock
			used, err := integrations.RangeAppStartByKeys(mm, models.HTTP, []string{"http:post:/000000000000/localstack-queue/"}, func(_ string, load func() (*models.Mock, error)) bool {
				mk, lerr := load()
				if lerr == nil && mk != nil {
					diskSeen = append(diskSeen, mk)
				}
				return true
			})
			if err != nil || !used {
				t.Fatalf("RangeAppStartByKeys = (used=%v, err=%v); want (true, nil)", used, err)
			}
			assertExcludesMock(t, "RangeAppStartByKeys(HTTP)", diskSeen, placedDel.Name)
			if tc.hasReached {
				assertContainsMock(t, "RangeAppStartByKeys(HTTP)", diskSeen, reachedDel.Name)
			}

			// 3. IsAppStartHidden and InPool must hide placedDel.
			if !integrations.IsAppStartHidden(mm, placedDel) {
				t.Fatalf("IsAppStartHidden(%s) = false; want true for unreached placed DeleteMessage", placedDel.Name)
			}
			if inP, known := mm.InPool(&models.Mock{Name: placedDel.Name}); !known || inP {
				t.Fatalf("InPool(name-only %s) = (%v, %v); want (false, true) at app start", placedDel.Name, inP, known)
			}

			// 4. ClaimAppStartDiskMock, MarkMockAsUsed, and DeleteFilteredMock must refuse placedDel.
			if claimed, _, refused := mm.ClaimAppStartDiskMock(placedDel, false); claimed || !refused {
				t.Fatalf("ClaimAppStartDiskMock(%s) = (claimed=%v, refused=%v); want (false, true)", placedDel.Name, claimed, refused)
			}
			call := mm.MarkCallRound()
			held, rel := mm.HoldToRound(call)
			_, _, _ = integrations.OutsideTestPool(held, models.HTTP)
			if held.MarkMockAsUsed(*placedDel) {
				rel()
				t.Fatalf("MarkMockAsUsed(%s) succeeded at app start; want refused", placedDel.Name)
			}
			if held.DeleteFilteredMock(*placedDel) {
				rel()
				t.Fatalf("DeleteFilteredMock(%s) succeeded at app start; want refused", placedDel.Name)
			}
			rel()

			// 5. Reached DeleteMessage remains served and repeatable at app start.
			if tc.hasReached {
				if integrations.IsAppStartHidden(mm, reachedDel) {
					t.Fatalf("IsAppStartHidden(%s) = true; want false for reached DeleteMessage", reachedDel.Name)
				}
				for attempt := 1; attempt <= 2; attempt++ {
					c := mm.MarkCallRound()
					h, r := mm.HoldToRound(c)
					_, _, _ = integrations.OutsideTestPool(h, models.HTTP)
					served := h.DeleteFilteredMock(*reachedDel)
					r()
					if !served {
						t.Fatalf("reached DeleteMessage %s attempt %d refused at app start; want served", reachedDel.Name, attempt)
					}
				}
			}

			// 6. Installing a new app-start view that reaches placedDel must NOT
			// read stale bootCache or appStartDiskKeyCache entries from the old view.
			mm.ServeExactWorker(append(append([]string(nil), reachedWorkers...), placedDel.Name))
			mm.ServeExactPool(models.PoolKeyNone, nil)
			pool2, _, ok := integrations.OutsideTestPool(mm, models.HTTP)
			if !ok {
				t.Fatal("OutsideTestPool(HTTP) after reaching placedDel ok=false")
			}
			assertContainsMock(t, "OutsideTestPool(HTTP) after reach", pool2, placedDel.Name)

			var diskSeen2 []*models.Mock
			used2, err2 := integrations.RangeAppStartByKeys(mm, models.HTTP, []string{"http:post:/000000000000/localstack-queue/"}, func(_ string, load func() (*models.Mock, error)) bool {
				mk, lerr := load()
				if lerr == nil && mk != nil {
					diskSeen2 = append(diskSeen2, mk)
				}
				return true
			})
			if err2 != nil || !used2 {
				t.Fatalf("RangeAppStartByKeys after reach = (used=%v, err=%v); want (true, nil)", used2, err2)
			}
			assertContainsMock(t, "RangeAppStartByKeys(HTTP) after reach", diskSeen2, placedDel.Name)
		})
	}
}
