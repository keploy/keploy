package integrations

import (
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestMayServe_GapHbeatTwo_TwoPodsConfirmed_CustUUIDAndMixRefused covers both
// directions for the pause heartbeat gap (two repeating bare-UUID pods must
// stay confirmed in a pause via repeat_value_rule / IsAppMadePerStartValue on
// bare-receipt writes, while repeating cust-UUID customers, repeating+singleton
// mixes, and data-bearing answers stay refused).
func TestMayServe_GapHbeatTwo_TwoPodsConfirmed_CustUUIDAndMixRefused(t *testing.T) {
	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "t1", Start: base.Add(10 * time.Second), End: base.Add(20 * time.Second)},
		{TestCase: "t2", Start: base.Add(50 * time.Second), End: base.Add(60 * time.Second)},
	}

	const (
		pod1UUID = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
		pod2UUID = "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"
		liveUUID = "c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e7f"
	)

	t.Run("two-pod-heartbeat_two_repeating_bare_uuid_pods_confirmed_in_pause", func(t *testing.T) {
		all := make([]*models.Mock, 0, 20)
		for i := 0; i < 20; i++ {
			id := pod1UUID
			if i%2 == 1 {
				id = pod2UUID
			}
			var ts time.Time
			switch {
			case i < 5:
				ts = base.Add(time.Duration(i) * time.Second)
			case i < 15:
				ts = base.Add(31*time.Second + time.Duration(i-5)*time.Second)
			default:
				ts = base.Add(51*time.Second + time.Duration(i-15)*time.Second)
			}
			m := makeMayServeMock(
				fmt.Sprintf("two-pod-heartbeat-%02d", i),
				ts,
				map[string]string{
					"body.pod":    id,
					"body.req_id": fmt.Sprintf("d4e5f6a7-b8c9-4d0e-8f1a-%012x", 0x10a2b3c4d500+i+1),
				},
				nil,
				nil,
			)
			all = append(all, m)
		}

		pauseDB := newMayServeTestStore(601, all, nil, time.Time{}, time.Time{}, nil)
		pauseDB.outside = true
		pauseDB.sched = models.NewWindowSchedule(windows)

		liveEntries := []ClearIDEntry{
			{Field: "body.pod", Value: liveUUID},
			{Field: "body.req_id", Value: "e5f6a7b8-c9d0-4e1f-9a2b-3c4d5e6f7a8b"},
		}
		if !MayServe(MayServeConfig{
			DB:               pauseDB,
			Kind:             models.HTTP,
			Extract:          extractMayServeTestEntries,
			BareReceiptWrite: true,
		}, all[5], liveEntries) {
			t.Fatalf("two-pod-heartbeat pause: two pods each repeating their own bare UUID must stay confirmed (MayServe=true), got false")
		}
		if MayServe(MayServeConfig{
			DB:               pauseDB,
			Kind:             models.HTTP,
			Extract:          extractMayServeTestEntries,
			BareReceiptWrite: false,
		}, all[5], liveEntries) {
			t.Fatalf("two-pod-heartbeat data-bearing answer (BareReceiptWrite=false) must stay refused")
		}
	})

	t.Run("cust_uuid_repeating_across_pauses_refused", func(t *testing.T) {
		const (
			custA = "cust-a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
			custB = "cust-b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"
			custC = "cust-c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e7f"
		)
		mA0 := makeMayServeMock("cust-a0", base.Add(12*time.Second), map[string]string{"body.customer": custA, "body.req_id": "cccccccc-cccc-4ccc-8ccc-000000000001"}, nil, nil)
		mA1 := makeMayServeMock("cust-a1", base.Add(31*time.Second), map[string]string{"body.customer": custA, "body.req_id": "cccccccc-cccc-4ccc-8ccc-000000000002"}, nil, nil)
		mA2 := makeMayServeMock("cust-a2", base.Add(32*time.Second), map[string]string{"body.customer": custA, "body.req_id": "cccccccc-cccc-4ccc-8ccc-000000000003"}, nil, nil)
		mB := makeMayServeMock("cust-b1", base.Add(33*time.Second), map[string]string{"body.customer": custB, "body.req_id": "cccccccc-cccc-4ccc-8ccc-000000000004"}, nil, nil)

		pauseDB := newMayServeTestStore(602, []*models.Mock{mA0, mA1, mA2, mB}, nil, time.Time{}, time.Time{}, nil)
		pauseDB.outside = true
		pauseDB.sched = models.NewWindowSchedule(windows)

		liveEntries := []ClearIDEntry{
			{Field: "body.customer", Value: custC},
			{Field: "body.req_id", Value: "cccccccc-cccc-4ccc-8ccc-000000000099"},
		}
		if MayServe(MayServeConfig{
			DB:               pauseDB,
			Kind:             models.HTTP,
			Extract:          extractMayServeTestEntries,
			BareReceiptWrite: true,
		}, mA1, liveEntries) {
			t.Fatalf("pause cust-UUID: unseen customer C must be refused (MayServe=false), got true")
		}
	})

	t.Run("hbeatmix_repeating_plus_singletons_refused_in_pause", func(t *testing.T) {
		all := make([]*models.Mock, 0, 20)
		for i := 0; i < 20; i++ {
			id := pod1UUID
			if i >= 10 {
				id = fmt.Sprintf("f6a7b8c9-d0e1-4f2a-9b3c-%012x", 0x20a3b4c5d600+i)
			}
			ts := base.Add(31*time.Second + time.Duration(i)*time.Second)
			if i < 5 {
				ts = base.Add(time.Duration(i) * time.Second)
			}
			m := makeMayServeMock(
				fmt.Sprintf("hbeatmix-%02d", i),
				ts,
				map[string]string{
					"body.pod":    id,
					"body.req_id": fmt.Sprintf("a7b8c9d0-e1f2-4a3b-8c4d-%012x", 0x30a4b5c6d700+i+1),
				},
				nil,
				nil,
			)
			all = append(all, m)
		}

		pauseDB := newMayServeTestStore(603, all, nil, time.Time{}, time.Time{}, nil)
		pauseDB.outside = true
		pauseDB.sched = models.NewWindowSchedule(windows)

		liveEntries := []ClearIDEntry{
			{Field: "body.pod", Value: liveUUID},
			{Field: "body.req_id", Value: "b8c9d0e1-f2a3-4b4c-9d5e-6f7a8b9c0d1e"},
		}
		if MayServe(MayServeConfig{
			DB:               pauseDB,
			Kind:             models.HTTP,
			Extract:          extractMayServeTestEntries,
			BareReceiptWrite: true,
		}, all[5], liveEntries) {
			t.Fatalf("hbeatmix pause: repeating pod plus singleton IDs must refuse unseen live ID (MayServe=false), got true")
		}
	})
}
