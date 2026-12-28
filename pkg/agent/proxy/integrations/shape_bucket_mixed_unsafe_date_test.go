package integrations

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func TestShapeBucketMixedUnsafeAndDate_KeepUUIDHashesBothOrders(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	uuids := make([]string, 39)
	for i := range uuids {
		uuids[i] = fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i+1)
	}
	newUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"

	type entry struct {
		name  string
		val   string
		class ShapeBucketSlotClass
	}

	oddCases := []struct {
		name  string
		entry entry
	}{
		{
			name:  "unsafe_svc_billing",
			entry: entry{name: "rec-odd-unsafe", val: "svc-billing-2", class: ShapeBucketSlotUnsafe},
		},
		{
			name:  "date_in_uuid_col",
			entry: entry{name: "rec-odd-date", val: "2026-12-27", class: ShapeBucketSlotDate},
		},
	}

	for _, odd := range oddCases {
		for _, oddFirst := range []bool{false, true} {
			for _, isWrite := range []bool{false, true} {
				orderName := "uuids_first"
				if oddFirst {
					orderName = "odd_first"
				}
				sub := fmt.Sprintf("%s/%s/write=%v", odd.name, orderName, isWrite)
				t.Run(sub, func(t *testing.T) {
					entries := make([]entry, 0, len(uuids)+1)
					if oddFirst {
						entries = append(entries, odd.entry)
					}
					for i, u := range uuids {
						entries = append(entries, entry{
							name:  fmt.Sprintf("rec-uuid-%02d", i),
							val:   u,
							class: ShapeBucketSlotPlain,
						})
					}
					if !oddFirst {
						entries = append(entries, odd.entry)
					}

					classByName := make(map[string]ShapeBucketSlotClass, len(entries))
					mocks := make([]*models.Mock, len(entries))
					for i, e := range entries {
						classByName[e.name] = e.class
						mocks[i] = makeTestRecMock(e.name, recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
							"id":  e.val,
							"day": "2026-12-27",
						})
					}
					db := newShapeBucketTestDB(mocks)
					idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
						Kind:           models.PostgresV3,
						IsWrite:        isWrite,
						UUIDSafeInView: true,
						Shape:          "mixed-uuid-" + sub,
						Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
							for _, m := range mocks {
								if !visit(m) {
									break
								}
							}
							return nil
						},
						Extract: func(m *models.Mock) ShapeBucketExtracted {
							return ShapeBucketExtracted{
								Slots: []ShapeBucketSlot{
									{FieldName: "entity_id", Value: m.Spec.Metadata["id"], Class: classByName[m.Name]},
									{FieldName: "biz_date", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
								},
								AnswerHasData: true,
								Flags:         ShapeBucketRecEchoesID,
								LoginHash:     1,
							}
						},
					})
					if err != nil || !idx.Complete {
						t.Fatalf("build err=%v complete=%v", err, idx != nil && idx.Complete)
					}
					if !idx.PosUnsafe(0) {
						t.Fatalf("mixed column must be non-refusable (posUnsafe[0]=true)")
					}
					if !idx.PosPreferUUID(0) {
						t.Fatalf("odd %s (%s) dropped posPreferUUID[0]", odd.name, orderName)
					}
					if idx.PosIsDate(0) {
						t.Fatalf("non-pure-date column must not stay posIsDate[0]=true")
					}
					if !idx.PosIsDate(1) {
						t.Fatalf("genuine date column at slot 1 must remain posIsDate[1]=true")
					}

					// First, middle, and last recorded UUIDs must own their exact single row on today's date.
					for _, pick := range []int{0, 19, 38} {
						wantName := fmt.Sprintf("rec-uuid-%02d", pick)
						q := idx.Query([]ShapeBucketSlot{
							{FieldName: "entity_id", Value: uuids[pick], Class: ShapeBucketSlotPlain},
							{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
						}, ShapeBucketQueryOpts{
							Now:               nowTS,
							AppZone:           time.UTC,
							LoginHash:         1,
							RefuseUnknownUUID: true,
							RefuseUnclear:     ShapeBucketRefuseUnclearAlways,
						})
						if q.Status != ShapeBucketQueryMatched || !q.OwnedByRecordedUUID || len(q.Candidates) != 1 || idx.RecName(q.Candidates[0]) != wantName {
							t.Fatalf("recorded uuid[%d] lost ownership: status=%v owned=%v cands=%d",
								pick, q.Status, q.OwnedByRecordedUUID, len(q.Candidates))
						}
					}

					// Column must NOT refuse unknown UUIDs or arbitrary values even under opt-in flags.
					for _, liveVal := range []string{newUUID, "svc-billing-99", "2026-12-28"} {
						q := idx.Query([]ShapeBucketSlot{
							{FieldName: "entity_id", Value: liveVal, Class: ShapeBucketSlotPlain},
							{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
						}, ShapeBucketQueryOpts{
							Now:               nowTS,
							AppZone:           time.UTC,
							LoginHash:         1,
							RefuseUnknownUUID: true,
							RefuseUnclear:     ShapeBucketRefuseUnclearAlways,
						})
						if q.NeverRecorded {
							t.Fatalf("mixed column must never refuse %q: %+v", liveVal, q)
						}
					}

					// Presence probe on this column must stay Unknown (never Absent).
					if isWrite {
						pr := idx.ProbeSlotValuePresence([]ShapeBucketSlot{
							{FieldName: "entity_id", Value: newUUID, Class: ShapeBucketSlotPlain},
							{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
						}, ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, LoginHash: 1})
						if pr.States[0] == ShapeBucketSlotPresenceAbsent {
							t.Fatalf("mixed column must never report PresenceAbsent on slot 0")
						}
					}
				})
			}
		}
	}
}

func TestShapeBucketMixedUnsafeAndDate_KeepNumberHashesBothOrders(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	nums := make([]string, 39)
	for i := range nums {
		nums[i] = fmt.Sprintf("%d", 1001+i)
	}

	type entry struct {
		name  string
		val   string
		class ShapeBucketSlotClass
	}

	oddCases := []struct {
		name  string
		entry entry
	}{
		{
			name:  "unsafe_svc_billing",
			entry: entry{name: "rec-odd-unsafe", val: "svc-billing-2", class: ShapeBucketSlotUnsafe},
		},
		{
			name:  "date_in_number_col",
			entry: entry{name: "rec-odd-date", val: "2026-12-27", class: ShapeBucketSlotDate},
		},
	}

	for _, odd := range oddCases {
		for _, oddFirst := range []bool{false, true} {
			for _, isWrite := range []bool{false, true} {
				orderName := "nums_first"
				if oddFirst {
					orderName = "odd_first"
				}
				sub := fmt.Sprintf("%s/%s/write=%v", odd.name, orderName, isWrite)
				t.Run(sub, func(t *testing.T) {
					entries := make([]entry, 0, len(nums)+1)
					if oddFirst {
						entries = append(entries, odd.entry)
					}
					for i, num := range nums {
						entries = append(entries, entry{
							name:  fmt.Sprintf("rec-num-%02d", i),
							val:   num,
							class: ShapeBucketSlotPlain,
						})
					}
					if !oddFirst {
						entries = append(entries, odd.entry)
					}

					classByName := make(map[string]ShapeBucketSlotClass, len(entries))
					mocks := make([]*models.Mock, len(entries))
					for i, e := range entries {
						classByName[e.name] = e.class
						mocks[i] = makeTestRecMock(e.name, recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
							"id":  e.val,
							"day": "2026-12-27",
						})
					}
					db := newShapeBucketTestDB(mocks)
					idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
						Kind:    models.PostgresV3,
						IsWrite: isWrite,
						Shape:   "mixed-num-" + sub,
						Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
							for _, m := range mocks {
								if !visit(m) {
									break
								}
							}
							return nil
						},
						Extract: func(m *models.Mock) ShapeBucketExtracted {
							return ShapeBucketExtracted{
								Slots: []ShapeBucketSlot{
									{FieldName: "order_id", Value: m.Spec.Metadata["id"], Class: classByName[m.Name]},
									{FieldName: "biz_date", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
								},
								AnswerHasData: true,
								LoginHash:     1,
							}
						},
					})
					if err != nil || !idx.Complete {
						t.Fatalf("build err=%v complete=%v", err, idx != nil && idx.Complete)
					}
					if !idx.PosUnsafe(0) {
						t.Fatalf("mixed column must be non-refusable (posUnsafe[0]=true)")
					}
					if idx.PosIsDate(0) {
						t.Fatalf("non-pure-date column must not stay posIsDate[0]=true")
					}
					if !idx.PosIsDate(1) {
						t.Fatalf("genuine date column at slot 1 must remain posIsDate[1]=true")
					}
					if len(idx.posIndexes[0].hashes) < len(nums) {
						t.Fatalf("odd %s (%s) dropped number hashes: got %d, want >= %d",
							odd.name, orderName, len(idx.posIndexes[0].hashes), len(nums))
					}

					// First, middle, and last recorded numbers must rank first on today's date
					// under both default and RefuseUnclearAlways modes (40 recs > 32 cutoff ->
					// GiantBucket ClaimNextOrdered claims the matching recording first).
					for _, refuseMode := range []ShapeBucketRefuseUnclearMode{
						ShapeBucketRefuseUnclearOff,
						ShapeBucketRefuseUnclearAlways,
					} {
						for _, pick := range []int{0, 19, 38} {
							wantName := fmt.Sprintf("rec-num-%02d", pick)
							live := []ShapeBucketSlot{
								{FieldName: "order_id", Value: nums[pick], Class: ShapeBucketSlotPlain},
								{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
							}
							qopts := ShapeBucketQueryOpts{
								Now:           nowTS,
								AppZone:       time.UTC,
								LoginHash:     1,
								RefuseUnclear: refuseMode,
							}
							q := idx.Query(live, qopts)
							if q.Status != ShapeBucketQueryMatched {
								t.Fatalf("recorded num[%d]=%s (refuseMode=%v) want matched, got status=%v",
									pick, nums[pick], refuseMode, q.Status)
							}
							var first string
							if q.GiantBucket {
								won, _, claimErr := idx.ClaimNextOrdered(
									ctx,
									q.BucketSig,
									live,
									qopts,
									func(string) bool { return false },
									func(_ uint32, recName string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
										first = recName
										return ShapeBucketClaimWon, nil
									},
								)
								if claimErr != nil || !won {
									t.Fatalf("recorded num[%d]=%s claim failed: won=%v err=%v", pick, nums[pick], won, claimErr)
								}
							} else if len(q.Candidates) > 0 {
								first = idx.RecName(q.Candidates[0])
							}
							if first != wantName {
								t.Fatalf("recorded num[%d]=%s (refuseMode=%v) want first=%s, got first=%q (giant=%v cands=%d)",
									pick, nums[pick], refuseMode, wantName, first, q.GiantBucket, len(q.Candidates))
							}
						}
					}

					// Column must NOT refuse new numbers or odd strings even under RefuseUnclearAlways.
					for _, liveVal := range []string{"999999", "svc-billing-99"} {
						q := idx.Query([]ShapeBucketSlot{
							{FieldName: "order_id", Value: liveVal, Class: ShapeBucketSlotPlain},
							{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
						}, ShapeBucketQueryOpts{
							Now:           nowTS,
							AppZone:       time.UTC,
							LoginHash:     1,
							RefuseUnclear: ShapeBucketRefuseUnclearAlways,
						})
						if q.NeverRecorded {
							t.Fatalf("mixed number column must never refuse %q: %+v", liveVal, q)
						}
					}
				})
			}
		}
	}
}

func TestShapeBucketPureDateWithNullRemainsDateColumn(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	mocks := []*models.Mock{
		makeTestRecMock("rec-null", recTS, map[string]string{"day": ""}),
		makeTestRecMock("rec-d1", recTS.Add(time.Millisecond), map[string]string{"day": "2026-12-27"}),
		makeTestRecMock("rec-d2", recTS.Add(2*time.Millisecond), map[string]string{"day": "2026-12-27"}),
	}
	db := newShapeBucketTestDB(mocks)
	idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
		Kind:  models.PostgresV3,
		Shape: "pure-date-nullable",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			d := m.Spec.Metadata["day"]
			if d == "" {
				return ShapeBucketExtracted{
					Slots:         []ShapeBucketSlot{{FieldName: "biz_date", IsNullOrAbsent: true, Class: ShapeBucketSlotPlain}},
					AnswerHasData: true,
					LoginHash:     1,
				}
			}
			return ShapeBucketExtracted{
				Slots:         []ShapeBucketSlot{{FieldName: "biz_date", Value: d, Class: ShapeBucketSlotDate}},
				AnswerHasData: true,
				LoginHash:     1,
			}
		},
	})
	if err != nil || !idx.Complete {
		t.Fatalf("build err=%v complete=%v", err, idx != nil && idx.Complete)
	}
	if !idx.PosIsDate(0) {
		t.Fatalf("nullable purely-date column must remain posIsDate[0]=true")
	}
}

func TestShapeBucketMixedUnsafe_GiantBucketNumberPreferenceClaim(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	const numCount = 300
	for _, oddFirst := range []bool{false, true} {
		orderName := "nums_first"
		if oddFirst {
			orderName = "odd_first"
		}
		t.Run(orderName, func(t *testing.T) {
			mocks := make([]*models.Mock, 0, numCount+1)
			classByName := make(map[string]ShapeBucketSlotClass, numCount+1)
			if oddFirst {
				classByName["rec-odd-unsafe"] = ShapeBucketSlotUnsafe
				mocks = append(mocks, makeTestRecMock("rec-odd-unsafe", recTS, map[string]string{
					"id":  "svc-billing-2",
					"day": "2026-12-27",
				}))
			}
			for i := 0; i < numCount; i++ {
				name := fmt.Sprintf("rec-num-%03d", i)
				classByName[name] = ShapeBucketSlotPlain
				mocks = append(mocks, makeTestRecMock(name, recTS.Add(time.Duration(i+1)*time.Millisecond), map[string]string{
					"id":  fmt.Sprintf("%d", 2000+i),
					"day": "2026-12-27",
				}))
			}
			if !oddFirst {
				classByName["rec-odd-unsafe"] = ShapeBucketSlotUnsafe
				mocks = append(mocks, makeTestRecMock("rec-odd-unsafe", recTS.Add(time.Duration(numCount+1)*time.Millisecond), map[string]string{
					"id":  "svc-billing-2",
					"day": "2026-12-27",
				}))
			}
			db := newShapeBucketTestDB(mocks)
			idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
				Kind:  models.PostgresV3,
				Shape: "giant-num-unsafe-" + orderName,
				Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
					for _, m := range mocks {
						if !visit(m) {
							break
						}
					}
					return nil
				},
				Extract: func(m *models.Mock) ShapeBucketExtracted {
					return ShapeBucketExtracted{
						Slots: []ShapeBucketSlot{
							{FieldName: "order_id", Value: m.Spec.Metadata["id"], Class: classByName[m.Name]},
							{FieldName: "biz_date", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
						},
						AnswerHasData: true,
						LoginHash:     1,
					}
				},
			})
			if err != nil || !idx.Complete {
				t.Fatalf("build err=%v complete=%v", err, idx != nil && idx.Complete)
			}
			live := []ShapeBucketSlot{
				{FieldName: "order_id", Value: "2150", Class: ShapeBucketSlotPlain},
				{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
			}
			for _, refuseMode := range []ShapeBucketRefuseUnclearMode{
				ShapeBucketRefuseUnclearOff,
				ShapeBucketRefuseUnclearAlways,
			} {
				qopts := ShapeBucketQueryOpts{
					Now:           nowTS,
					AppZone:       time.UTC,
					LoginHash:     1,
					RefuseUnclear: refuseMode,
				}
				q := idx.Query(live, qopts)
				if q.Status != ShapeBucketQueryMatched || q.GiantBucket || len(q.Candidates) != 1 || idx.RecName(q.Candidates[0]) != "rec-num-150" {
					t.Fatalf("300-rec mixed number (refuseMode=%v) want direct narrow to rec-num-150, got status=%v giant=%v cands=%d",
						refuseMode, q.Status, q.GiantBucket, len(q.Candidates))
				}
			}
		})
	}
}
