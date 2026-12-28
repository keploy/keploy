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
					// via pure preference (without cutting base candidates).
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
							RefuseUnclear: ShapeBucketRefuseUnclearOff,
						}
						q := idx.Query(live, qopts)
						if q.Status != ShapeBucketQueryMatched {
							t.Fatalf("recorded num[%d]=%s want matched, got status=%v",
								pick, nums[pick], q.Status)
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
							t.Fatalf("recorded num[%d]=%s want first=%s, got first=%q (giant=%v cands=%d)",
								pick, nums[pick], wantName, first, q.GiantBucket, len(q.Candidates))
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
			qopts := ShapeBucketQueryOpts{
				Now:           nowTS,
				AppZone:       time.UTC,
				LoginHash:     1,
				RefuseUnclear: ShapeBucketRefuseUnclearOff,
			}
			q := idx.Query(live, qopts)
			if q.Status != ShapeBucketQueryMatched || !q.GiantBucket {
				t.Fatalf("300-rec mixed number want GiantBucket matched (pure preference, never cut), got status=%v giant=%v cands=%d",
					q.Status, q.GiantBucket, len(q.Candidates))
			}
			var got []string
			spent := make(map[string]bool)
			for call := 0; call < 2; call++ {
				won, _, claimErr := idx.ClaimNextOrdered(
					ctx,
					q.BucketSig,
					live,
					qopts,
					func(name string) bool { return spent[name] },
					func(_ uint32, recName string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
						got = append(got, recName)
						spent[recName] = true
						return ShapeBucketClaimWon, nil
					},
				)
				if claimErr != nil || !won {
					t.Fatalf("call %d claim failed: won=%v err=%v", call, won, claimErr)
				}
			}
			if got[0] != "rec-num-150" {
				t.Fatalf("call 0 want preferred rec-num-150 first, got %q", got[0])
			}
			if got[1] == "rec-num-150" || got[1] == "" {
				t.Fatalf("call 1 must fall through to remaining base recs after rec-num-150 is spent, got %q", got[1])
			}
		})
	}
}

func TestShapeBucketMixedNumberPurePreferenceNeverCuts(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	t.Run("stale_date_on_num_hit_never_false_refuses", func(t *testing.T) {
		mocks := []*models.Mock{
			makeTestRecMock("rec-0-stale", recTS, map[string]string{"id": "1001", "day": "2020-01-01"}),
		}
		for i := 1; i < 20; i++ {
			mocks = append(mocks, makeTestRecMock(fmt.Sprintf("rec-%02d-fit", i), recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
				"id":  "svc-billing-2",
				"day": "2026-12-27",
			}))
		}
		db := newShapeBucketTestDB(mocks)
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:  models.PostgresV3,
			Shape: "num-pref-stale-date",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				cls := ShapeBucketSlotUnsafe
				if m.Name == "rec-0-stale" {
					cls = ShapeBucketSlotPlain
				}
				return ShapeBucketExtracted{
					Slots: []ShapeBucketSlot{
						{FieldName: "order_id", Value: m.Spec.Metadata["id"], Class: cls},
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
			{FieldName: "order_id", Value: "1001", Class: ShapeBucketSlotPlain},
			{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}
		for _, mode := range []ShapeBucketRefuseUnclearMode{ShapeBucketRefuseUnclearOff, ShapeBucketRefuseUnclearAlways} {
			q := idx.Query(live, ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, LoginHash: 1, RefuseUnclear: mode})
			if q.NeverRecorded || q.Status != ShapeBucketQueryMatched {
				t.Fatalf("mode=%v: stale date on num hit must fall back to fitting base recs, got status=%v never=%v", mode, q.Status, q.NeverRecorded)
			}
			if len(q.Candidates) == 0 || idx.RecName(q.Candidates[0]) == "rec-0-stale" {
				t.Fatalf("mode=%v: expected fitting base rec ahead of stale rec-0-stale, got cands=%d first=%v", mode, len(q.Candidates), q.Candidates)
			}
		}
	})

	t.Run("cross_login_num_hit_never_starves_same_login", func(t *testing.T) {
		mocks := []*models.Mock{
			makeTestRecMock("rec-0-userA", recTS, map[string]string{"id": "1001", "day": "2026-12-27", "login": "10"}),
		}
		for i := 1; i < 20; i++ {
			mocks = append(mocks, makeTestRecMock(fmt.Sprintf("rec-%02d-userB", i), recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
				"id":    "svc-billing-2",
				"day":   "2026-12-27",
				"login": "20",
			}))
		}
		db := newShapeBucketTestDB(mocks)
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:  models.PostgresV3,
			Shape: "num-pref-cross-login",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				cls := ShapeBucketSlotUnsafe
				lh := uint64(20)
				if m.Name == "rec-0-userA" {
					cls = ShapeBucketSlotPlain
					lh = 10
				}
				return ShapeBucketExtracted{
					Slots: []ShapeBucketSlot{
						{FieldName: "order_id", Value: m.Spec.Metadata["id"], Class: cls},
						{FieldName: "biz_date", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
					},
					AnswerHasData: true,
					LoginHash:     lh,
				}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("build err=%v complete=%v", err, idx != nil && idx.Complete)
		}
		live := []ShapeBucketSlot{
			{FieldName: "order_id", Value: "1001", Class: ShapeBucketSlotPlain},
			{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}
		q := idx.Query(live, ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, LoginHash: 20})
		if q.Status != ShapeBucketQueryMatched || len(q.Candidates) != 20 {
			t.Fatalf("want all 20 candidates kept, got status=%v len=%d", q.Status, len(q.Candidates))
		}
		if idx.RecName(q.Candidates[0]) != "rec-01-userB" {
			t.Fatalf("same-login userB must rank ahead of cross-login num hit userA, got first=%s", idx.RecName(q.Candidates[0]))
		}
	})

	t.Run("spent_num_hit_falls_through_to_base_recs", func(t *testing.T) {
		mocks := []*models.Mock{
			makeTestRecMock("rec-0-num", recTS, map[string]string{"id": "1001", "day": "2026-12-27"}),
		}
		for i := 1; i < 40; i++ {
			mocks = append(mocks, makeTestRecMock(fmt.Sprintf("rec-%02d-unsafe", i), recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
				"id":  "svc-billing-2",
				"day": "2026-12-27",
			}))
		}
		db := newShapeBucketTestDB(mocks)
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:  models.PostgresV3,
			Shape: "num-pref-spent-fallthrough",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				cls := ShapeBucketSlotUnsafe
				if m.Name == "rec-0-num" {
					cls = ShapeBucketSlotPlain
				}
				return ShapeBucketExtracted{
					Slots: []ShapeBucketSlot{
						{FieldName: "order_id", Value: m.Spec.Metadata["id"], Class: cls},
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
			{FieldName: "order_id", Value: "1001", Class: ShapeBucketSlotPlain},
			{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}
		qopts := ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, LoginHash: 1}
		q := idx.Query(live, qopts)
		if q.Status != ShapeBucketQueryMatched || !q.GiantBucket {
			t.Fatalf("want GiantBucket matched, got status=%v giant=%v", q.Status, q.GiantBucket)
		}
		spent := make(map[string]bool)
		won1, ri1, err1 := idx.ClaimNextOrdered(ctx, q.BucketSig, live, qopts, func(name string) bool { return spent[name] },
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				spent[name] = true
				return ShapeBucketClaimWon, nil
			})
		if err1 != nil || !won1 || idx.RecName(ri1) != "rec-0-num" {
			t.Fatalf("caller 1 want rec-0-num, got won=%v name=%q err=%v", won1, idx.RecName(ri1), err1)
		}
		won2, ri2, err2 := idx.ClaimNextOrdered(ctx, q.BucketSig, live, qopts, func(name string) bool { return spent[name] },
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				spent[name] = true
				return ShapeBucketClaimWon, nil
			})
		if err2 != nil || !won2 || idx.RecName(ri2) != "rec-01-unsafe" {
			t.Fatalf("caller 2 must fall through to rec-01-unsafe after rec-0-num spent, got won=%v name=%q err=%v", won2, idx.RecName(ri2), err2)
		}
	})
}

func TestShapeBucketWriteColumnProbePresencePreservedOnUnclearAndExactOnly(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		v2   string
	}{
		{name: "number_plus_order_word", v2: "order-1002"},
		{name: "number_plus_datelike_num", v2: "2015551234"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mocks := []*models.Mock{
				makeTestRecMock("rec-0", recTS, map[string]string{"id": "1001"}),
				makeTestRecMock("rec-1", recTS.Add(time.Millisecond), map[string]string{"id": tc.v2}),
			}
			db := newShapeBucketTestDB(mocks)
			idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
				Kind:    models.PostgresV3,
				IsWrite: true,
				Shape:   "write-presence-" + tc.name,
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
							{FieldName: "order_id", Value: m.Spec.Metadata["id"], Class: ShapeBucketSlotPlain},
						},
						LoginHash: 1,
					}
				},
			})
			if err != nil || !idx.Complete {
				t.Fatalf("build err=%v complete=%v", err, idx != nil && idx.Complete)
			}
			if idx.posPreferNumber != nil && idx.posPreferNumber[0] {
				t.Fatalf("posPreferNumber must not leak onto posUnclearRefusable/posExactOnly write column")
			}
			probeOpts := ShapeBucketQueryOpts{LoginHash: 1}
			gotPresent := idx.ProbeSlotValuePresence([]ShapeBucketSlot{{FieldName: "order_id", Value: "1001", Class: ShapeBucketSlotPlain}}, probeOpts)
			if len(gotPresent.States) != 1 || gotPresent.States[0] != ShapeBucketSlotPresencePresent {
				t.Fatalf("recorded 1001 want PresencePresent, got %+v", gotPresent.States)
			}
			gotAbsent := idx.ProbeSlotValuePresence([]ShapeBucketSlot{{FieldName: "order_id", Value: "9999", Class: ShapeBucketSlotPlain}}, probeOpts)
			if len(gotAbsent.States) != 1 || gotAbsent.States[0] != ShapeBucketSlotPresenceAbsent {
				t.Fatalf("never-recorded 9999 want PresenceAbsent, got %+v", gotAbsent.States)
			}
		})
	}
}

func TestShapeBucketPureDateNullFirstReleasesNullHashes(t *testing.T) {
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	runBuilder := func(nullFirst bool) *shapeBucketBuilder {
		b := newShapeBucketBuilder(nil, false, true, DefaultShapeBucketMaxBytes)
		addNull := func(name string, off time.Duration) {
			b.add(makeTestRecMock(name, recTS.Add(off), nil), ShapeBucketExtracted{
				Slots:     []ShapeBucketSlot{{FieldName: "biz_date", IsNullOrAbsent: true, Class: ShapeBucketSlotPlain}},
				LoginHash: 1,
			})
		}
		addDate := func(name string, off time.Duration) {
			b.add(makeTestRecMock(name, recTS.Add(off), nil), ShapeBucketExtracted{
				Slots:     []ShapeBucketSlot{{FieldName: "biz_date", Value: "2026-12-27", Class: ShapeBucketSlotDate}},
				LoginHash: 1,
			})
		}
		if nullFirst {
			addNull("rec-n1", 0)
			addNull("rec-n2", time.Millisecond)
			addDate("rec-d1", 2*time.Millisecond)
			addDate("rec-d2", 3*time.Millisecond)
		} else {
			addDate("rec-d1", 0)
			addDate("rec-d2", time.Millisecond)
			addNull("rec-n1", 2*time.Millisecond)
			addNull("rec-n2", 3*time.Millisecond)
		}
		return b
	}

	bNullFirst := runBuilder(true)
	bDateFirst := runBuilder(false)
	if len(bNullFirst.posHashes[0]) != 0 {
		t.Fatalf("leading null hashes must be released on first Date, got len=%d", len(bNullFirst.posHashes[0]))
	}
	if bNullFirst.totalBytes != bDateFirst.totalBytes {
		t.Fatalf("builder totalBytes mismatch: nullFirst=%d dateFirst=%d", bNullFirst.totalBytes, bDateFirst.totalBytes)
	}
	idxNullFirst := bNullFirst.finalize(true, false)
	idxDateFirst := bDateFirst.finalize(true, false)
	if !idxNullFirst.PosIsDate(0) || !idxDateFirst.PosIsDate(0) {
		t.Fatalf("both orders must stay posIsDate[0]=true")
	}
	if idxNullFirst.estBytes != idxDateFirst.estBytes {
		t.Fatalf("finalized estBytes mismatch: nullFirst=%d dateFirst=%d", idxNullFirst.estBytes, idxDateFirst.estBytes)
	}
}

func TestShapeBucketDateColumnWithOddWordKeepsDateRankingBothOrders(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	const totalDates = 300
	const rightPos = 200
	recUUID := "550e8400-e29b-41d4-a716-446655440001"

	for _, wordFirst := range []bool{true, false} {
		orderName := "date_first"
		if wordFirst {
			orderName = "word_first"
		}
		t.Run(orderName+"/odd_word_ranks_right_date_first_gt256", func(t *testing.T) {
			mocks := make([]*models.Mock, 0, totalDates+1)
			classByName := make(map[string]ShapeBucketSlotClass, totalDates+1)
			addOdd := func(off int) {
				name := "rec-odd-word"
				classByName[name] = ShapeBucketSlotPlain
				mocks = append(mocks, makeTestRecMock(name, recTS.Add(time.Duration(off)*time.Millisecond), map[string]string{
					"day": "today",
				}))
			}
			if wordFirst {
				addOdd(0)
			}
			for i := 0; i < totalDates; i++ {
				name := fmt.Sprintf("rec-d-%03d", i)
				day := "2020-01-01"
				if i == rightPos {
					day = "2026-12-27"
				}
				classByName[name] = ShapeBucketSlotDate
				mocks = append(mocks, makeTestRecMock(name, recTS.Add(time.Duration(i+1)*time.Millisecond), map[string]string{
					"day": day,
				}))
			}
			if !wordFirst {
				addOdd(totalDates + 2)
			}
			db := newShapeBucketTestDB(mocks)
			idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
				Kind:  models.PostgresV3,
				Shape: "b1-odd-word-" + orderName,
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
							{FieldName: "biz_date", Value: m.Spec.Metadata["day"], Class: classByName[m.Name]},
						},
						AnswerHasData: true,
						LoginHash:     1,
					}
				},
			})
			if err != nil || !idx.Complete {
				t.Fatalf("build err=%v complete=%v", err, idx != nil && idx.Complete)
			}
			if idx.datePosOrdinals[0] < 0 {
				t.Fatalf("mixed date+word column must retain datePosOrdinals[0] for ranking")
			}
			if !idx.dateHasRaw[idx.datePosOrdinals[0]] {
				t.Fatalf("mixed date+word column must mark dateHasRaw=true so refusal is off")
			}
			// Refusal must stay OFF even on an off-clock date or odd word.
			for _, liveVal := range []string{"2026-12-28", "2019-03-04", "today", "all"} {
				q := idx.Query([]ShapeBucketSlot{
					{FieldName: "biz_date", Value: liveVal, Class: ShapeBucketSlotDate},
				}, ShapeBucketQueryOpts{
					Now:           nowTS,
					AppZone:       time.UTC,
					LoginHash:     1,
					RefuseUnclear: ShapeBucketRefuseUnclearAlways,
				})
				if q.NeverRecorded {
					t.Fatalf("mixed date+word column must never refuse %q: %+v", liveVal, q)
				}
			}
			// Fitting date rec-d-200 must be offered FIRST on look #1 in >256 set.
			live := []ShapeBucketSlot{{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate}}
			qopts := ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, LoginHash: 1}
			q := idx.Query(live, qopts)
			if q.Status != ShapeBucketQueryMatched || !q.GiantBucket {
				t.Fatalf("want GiantBucket matched, got status=%v giant=%v", q.Status, q.GiantBucket)
			}
			var first string
			res, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, qopts, ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: 64}, nil,
				func(_ uint32, recName string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					first = recName
					return ShapeBucketClaimWonKeepUnspent, nil
				})
			if err != nil || !res.Won || first != "rec-d-200" {
				t.Fatalf("%s: want right date rec-d-200 offered first, got won=%v first=%q err=%v", orderName, res.Won, first, err)
			}
		})

		t.Run(orderName+"/uuid_and_dates_same_column_gt256", func(t *testing.T) {
			mocks := make([]*models.Mock, 0, totalDates+1)
			classByName := make(map[string]ShapeBucketSlotClass, totalDates+1)
			addUUID := func(off int) {
				name := "rec-uuid"
				classByName[name] = ShapeBucketSlotPlain
				mocks = append(mocks, makeTestRecMock(name, recTS.Add(time.Duration(off)*time.Millisecond), map[string]string{
					"val": recUUID,
				}))
			}
			if wordFirst {
				addUUID(0)
			}
			for i := 0; i < totalDates; i++ {
				name := fmt.Sprintf("rec-d-%03d", i)
				day := "2020-01-01"
				if i == rightPos {
					day = "2026-12-27"
				}
				classByName[name] = ShapeBucketSlotDate
				mocks = append(mocks, makeTestRecMock(name, recTS.Add(time.Duration(i+1)*time.Millisecond), map[string]string{
					"val": day,
				}))
			}
			if !wordFirst {
				addUUID(totalDates + 2)
			}
			db := newShapeBucketTestDB(mocks)
			idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
				Kind:           models.PostgresV3,
				UUIDSafeInView: true,
				Shape:          "b1-uuid-dates-" + orderName,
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
							{FieldName: "ref", Value: m.Spec.Metadata["val"], Class: classByName[m.Name]},
						},
						AnswerHasData: true,
						LoginHash:     1,
					}
				},
			})
			if err != nil || !idx.Complete {
				t.Fatalf("build err=%v complete=%v", err, idx != nil && idx.Complete)
			}
			// Recorded UUID in the same column must still be found directly.
			qUUID := idx.Query([]ShapeBucketSlot{
				{FieldName: "ref", Value: recUUID, Class: ShapeBucketSlotPlain},
			}, ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, LoginHash: 1, RefuseUnknownUUID: true})
			if qUUID.Status != ShapeBucketQueryMatched || !qUUID.OwnedByRecordedUUID || len(qUUID.Candidates) != 1 || idx.RecName(qUUID.Candidates[0]) != "rec-uuid" {
				t.Fatalf("%s: UUID in mixed date column lost: status=%v owned=%v cands=%d", orderName, qUUID.Status, qUUID.OwnedByRecordedUUID, len(qUUID.Candidates))
			}
			// Fitting date rec-d-200 must still be offered first for live date.
			live := []ShapeBucketSlot{{FieldName: "ref", Value: "2026-12-28", Class: ShapeBucketSlotDate}}
			qopts := ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, LoginHash: 1}
			qDate := idx.Query(live, qopts)
			if qDate.Status != ShapeBucketQueryMatched || !qDate.GiantBucket {
				t.Fatalf("%s: want GiantBucket matched for live date, got %+v", orderName, qDate)
			}
			var first string
			res, err := idx.ClaimNextOrderedDetailed(ctx, qDate.BucketSig, live, qopts, ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: 64}, nil,
				func(_ uint32, recName string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					first = recName
					return ShapeBucketClaimWonKeepUnspent, nil
				})
			if err != nil || !res.Won || first != "rec-d-200" {
				t.Fatalf("%s: want rec-d-200 offered first, got won=%v first=%q err=%v", orderName, res.Won, first, err)
			}
		})
	}

	t.Run("preferred_equal_number_keeps_date_order_gt256", func(t *testing.T) {
		mocks := make([]*models.Mock, 0, totalDates+2)
		classByName := make(map[string]ShapeBucketSlotClass, totalDates+2)
		// rec-0..199 hold matching number "1001" with STALE date 2020-01-01;
		// rec-200 holds matching number "1001" with FITTING date 2026-12-27;
		// rec-201..299 hold odd word "svc-billing-2" with FITTING date 2026-12-27.
		for i := 0; i < totalDates; i++ {
			name := fmt.Sprintf("rec-p-%03d", i)
			idVal := "1001"
			dayVal := "2020-01-01"
			cls := ShapeBucketSlotPlain
			if i == rightPos {
				dayVal = "2026-12-27"
			} else if i > rightPos {
				idVal = "svc-billing-2"
				dayVal = "2026-12-27"
				cls = ShapeBucketSlotUnsafe
			}
			classByName[name] = cls
			mocks = append(mocks, makeTestRecMock(name, recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
				"id":  idVal,
				"day": dayVal,
			}))
		}
		db := newShapeBucketTestDB(mocks)
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:  models.PostgresV3,
			Shape: "b1-pref-num-date-order",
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
			{FieldName: "order_id", Value: "1001", Class: ShapeBucketSlotPlain},
			{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}
		qopts := ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, LoginHash: 1}
		q := idx.Query(live, qopts)
		if q.Status != ShapeBucketQueryMatched || !q.GiantBucket {
			t.Fatalf("want GiantBucket matched, got %+v", q)
		}
		var first string
		res, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, qopts, ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: 64}, nil,
			func(_ uint32, recName string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				first = recName
				return ShapeBucketClaimWonKeepUnspent, nil
			})
		if err != nil || !res.Won || first != "rec-p-200" {
			t.Fatalf("preferred equal number must keep date order: want rec-p-200 (fitting date + 1001) first, got won=%v first=%q err=%v", res.Won, first, err)
		}
	})
}
