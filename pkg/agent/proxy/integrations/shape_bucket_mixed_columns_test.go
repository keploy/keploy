package integrations

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func TestShapeBucketMixedColumns_F1_ForeignValuesKeepUUIDOwnership(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	v4A := "550e8400-e29b-41d4-a716-446655440001"
	v4B := "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	nilUUID := "00000000-0000-0000-0000-000000000000"
	v5UUID := "886313e1-3b8a-5372-9b90-0c9aee199e5d"
	v4New := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
	v5New := "6ba7b810-9dad-51d1-80b4-00c04fd430c8"

	type recEntry struct {
		name string
		val  string
	}
	uuidFirst := []recEntry{
		{name: "rec-v4-a", val: v4A},
		{name: "rec-v4-b", val: v4B},
		{name: "rec-nil", val: nilUUID},
		{name: "rec-v5", val: v5UUID},
		{name: "rec-na", val: "N/A"},
		{name: "rec-dash", val: "-"},
		{name: "rec-user1", val: "user-1"},
		{name: "rec-word", val: "alice"},
	}
	foreignFirst := []recEntry{
		{name: "rec-na", val: "N/A"},
		{name: "rec-dash", val: "-"},
		{name: "rec-user1", val: "user-1"},
		{name: "rec-word", val: "alice"},
		{name: "rec-nil", val: nilUUID},
		{name: "rec-v5", val: v5UUID},
		{name: "rec-v4-a", val: v4A},
		{name: "rec-v4-b", val: v4B},
	}

	orders := []struct {
		name    string
		entries []recEntry
	}{
		{name: "uuid_first", entries: uuidFirst},
		{name: "foreign_first", entries: foreignFirst},
	}

	for _, ord := range orders {
		for _, isWrite := range []bool{false, true} {
			for _, uuidSafeOpt := range []bool{false, true} {
				sub := fmt.Sprintf("%s/write=%v/uuidSafe=%v", ord.name, isWrite, uuidSafeOpt)
				t.Run(sub, func(t *testing.T) {
					mocks := make([]*models.Mock, len(ord.entries))
					for i, e := range ord.entries {
						mocks[i] = makeTestRecMock(e.name, recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
							"id":  e.val,
							"day": "2026-12-27",
						})
					}
					db := newShapeBucketTestDB(mocks)
					idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
						Kind:           models.PostgresV3,
						IsWrite:        isWrite,
						UUIDSafeInView: uuidSafeOpt,
						Shape:          "f1-foreign-" + sub,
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
									{FieldName: "entity_id", Value: m.Spec.Metadata["id"], Class: ShapeBucketSlotPlain},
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
					if !idx.PosPreferUUID(0) {
						t.Fatalf("foreign values must NOT drop posPreferUUID[0]")
					}
					if !idx.PosUnsafe(0) {
						t.Fatalf("mixed UUID + foreign column must forbid refusal (posUnsafe[0]=true)")
					}

					// Every recorded strong ID (v4, nil UUID, dashed v5 UUID) MUST
					// own its exact single row even on a moved date (today).
					for _, want := range []recEntry{
						{name: "rec-v4-a", val: v4A},
						{name: "rec-v4-b", val: v4B},
						{name: "rec-nil", val: nilUUID},
						{name: "rec-v5", val: v5UUID},
					} {
						q := idx.Query([]ShapeBucketSlot{
							{FieldName: "entity_id", Value: want.val, Class: ShapeBucketSlotPlain},
							{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
						}, ShapeBucketQueryOpts{
							Now:               nowTS,
							AppZone:           time.UTC,
							LoginHash:         1,
							RefuseUnknownUUID: uuidSafeOpt,
							RefuseUnclear:     ShapeBucketRefuseUnclearAlways,
						})
						if q.Status != ShapeBucketQueryMatched || !q.OwnedByRecordedUUID || len(q.Candidates) != 1 || idx.RecName(q.Candidates[0]) != want.name {
							t.Fatalf("recorded %s (%q) must own its single row on today's date, got status=%v owned=%v cands=%d first=%q",
								want.name, want.val, q.Status, q.OwnedByRecordedUUID, len(q.Candidates),
								func() string {
									if len(q.Candidates) == 0 {
										return ""
									}
									return idx.RecName(q.Candidates[0])
								}())
						}
					}

					// Refusal is strictly forbidden on this mixed position for new
					// UUIDs, new v5 UUIDs, and new foreign text even under opt-in flags.
					for _, newVal := range []string{v4New, v5New, "other-id", "N/A-2"} {
						q := idx.Query([]ShapeBucketSlot{
							{FieldName: "entity_id", Value: newVal, Class: ShapeBucketSlotPlain},
							{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
						}, ShapeBucketQueryOpts{
							Now:               nowTS,
							AppZone:           time.UTC,
							LoginHash:         1,
							RefuseUnknownUUID: true,
							RefuseUnclear:     ShapeBucketRefuseUnclearAlways,
						})
						if q.NeverRecorded {
							t.Fatalf("mixed UUID column must NEVER refuse %q even with RefuseUnknownUUID/RefuseUnclearAlways: %+v", newVal, q)
						}
					}
				})
			}
		}
	}
}

func TestShapeBucketMixedColumns_F1_Random32HexAnd16HexKeepOwnership(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	t.Run("random_1000_32hex_incl_v3v5_like", func(t *testing.T) {
		rng := rand.New(rand.NewSource(122801))
		const n = 1000
		vals := make([]string, n)
		v35Idxs := make([]int, 0, 64)
		var buf [16]byte
		for i := 0; i < n; i++ {
			for j := range buf {
				buf[j] = byte(rng.Intn(256))
			}
			h := hex.EncodeToString(buf[:])
			vals[i] = h
			ver := h[12]
			variant := h[16]
			if (ver == '3' || ver == '5') && (variant == '8' || variant == '9' || variant == 'a' || variant == 'b') {
				v35Idxs = append(v35Idxs, i)
			}
		}
		if len(v35Idxs) < 10 {
			t.Fatalf("expected >=10 v3/v5-like 32-hex tokens in 1,000 random draws, got %d", len(v35Idxs))
		}

		// Test both orders: natural order and v3/v5-like placed at index 0.
		for _, putV35First := range []bool{false, true} {
			orderVals := append([]string(nil), vals...)
			if putV35First {
				orderVals[0], orderVals[v35Idxs[0]] = orderVals[v35Idxs[0]], orderVals[0]
			}
			mocks := make([]*models.Mock, n)
			for i, v := range orderVals {
				mocks[i] = makeTestRecMock(fmt.Sprintf("h32-%04d", i), recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
					"id":  v,
					"day": "2026-12-27",
				})
			}
			db := newShapeBucketTestDB(mocks)
			idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
				Kind:    models.HTTP,
				IsWrite: true,
				Shape:   fmt.Sprintf("f1-rand-32hex-v35first=%v", putV35First),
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
							{FieldName: "token_id", Value: m.Spec.Metadata["id"], Class: ShapeBucketSlotPlain},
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
			if !idx.PosPreferUUID(0) || !idx.PosUnsafe(0) {
				t.Fatalf("32-hex cohort (v35First=%v) must keep posPreferUUID=true & posUnsafe=true, got prefer=%v unsafe=%v",
					putV35First, idx.PosPreferUUID(0), idx.PosUnsafe(0))
			}
			// Check first, middle, last, and every v3/v5-like 32-hex ID owns its own row.
			checkSet := []int{0, 1, n / 2, n - 1}
			for _, k := range v35Idxs[:5] {
				checkSet = append(checkSet, k)
			}
			for _, k := range checkSet {
				wantName := fmt.Sprintf("h32-%04d", k)
				q := idx.Query([]ShapeBucketSlot{
					{FieldName: "token_id", Value: orderVals[k], Class: ShapeBucketSlotPlain},
					{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
				}, ShapeBucketQueryOpts{
					Now:       nowTS,
					AppZone:   time.UTC,
					LoginHash: 1,
				})
				if q.Status != ShapeBucketQueryMatched || !q.OwnedByRecordedUUID || len(q.Candidates) != 1 || idx.RecName(q.Candidates[0]) != wantName {
					t.Fatalf("32-hex[%d]=%q (v35First=%v) lost ownership: status=%v owned=%v cands=%d",
						k, orderVals[k], putV35First, q.Status, q.OwnedByRecordedUUID, len(q.Candidates))
				}
			}
			// New 32-hex must NOT be refused.
			qNew := idx.Query([]ShapeBucketSlot{
				{FieldName: "token_id", Value: "deadbeefcafe51d4a716446655449999", Class: ShapeBucketSlotPlain},
				{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
			}, ShapeBucketQueryOpts{
				Now:               nowTS,
				AppZone:           time.UTC,
				LoginHash:         1,
				RefuseUnknownUUID: true,
			})
			if qNew.NeverRecorded {
				t.Fatalf("new 32-hex must not be refused on mixed-version 32-hex column: %+v", qNew)
			}
		}
	})

	t.Run("random_1000_16hex_incl_all_digit_both_orders", func(t *testing.T) {
		rng := rand.New(rand.NewSource(122802))
		const n = 1000
		baseVals := make([]string, n)
		var buf [8]byte
		for i := 0; i < n; i++ {
			for j := range buf {
				buf[j] = byte(rng.Intn(256))
			}
			baseVals[i] = hex.EncodeToString(buf[:])
		}
		allDigit16 := "1849201746391827" // 16 digits, starts with 18 (also looks like 16-digit epoch)

		for _, tc := range []struct {
			name string
			pos  int
		}{
			{name: "all_digit_first", pos: 0},
			{name: "all_digit_last", pos: n - 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				vals := append([]string(nil), baseVals...)
				vals[tc.pos] = allDigit16
				mocks := make([]*models.Mock, n)
				for i, v := range vals {
					mocks[i] = makeTestRecMock(fmt.Sprintf("h16-%04d", i), recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
						"id":  v,
						"day": "2026-12-27",
					})
				}
				db := newShapeBucketTestDB(mocks)
				idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
					Kind:    models.KAFKA,
					IsWrite: true,
					Shape:   "f1-rand-16hex-" + tc.name,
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
								{FieldName: "item_hex", Value: m.Spec.Metadata["id"], Class: ShapeBucketSlotPlain},
								{FieldName: "biz_date", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
							},
							AnswerHasData: false,
							LoginHash:     1,
						}
					},
				})
				if err != nil || !idx.Complete {
					t.Fatalf("build err=%v complete=%v", err, idx != nil && idx.Complete)
				}
				if !idx.PosPreferUUID(0) || !idx.PosUnsafe(0) {
					t.Fatalf("16-hex cohort (%s) must keep posPreferUUID=true & posUnsafe=true, got prefer=%v unsafe=%v",
						tc.name, idx.PosPreferUUID(0), idx.PosUnsafe(0))
				}
				// Verify mixed 16-hex entries still own their single exact row.
				checked := 0
				for i, v := range vals {
					if i == tc.pos || !isStrongOutsideFieldValue(v) {
						continue
					}
					wantName := fmt.Sprintf("h16-%04d", i)
					q := idx.Query([]ShapeBucketSlot{
						{FieldName: "item_hex", Value: v, Class: ShapeBucketSlotPlain},
						{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
					}, ShapeBucketQueryOpts{
						Now:       nowTS,
						AppZone:   time.UTC,
						LoginHash: 1,
					})
					if q.Status != ShapeBucketQueryMatched || !q.OwnedByRecordedUUID || len(q.Candidates) != 1 || idx.RecName(q.Candidates[0]) != wantName {
						t.Fatalf("16-hex[%d]=%q (%s) lost ownership: status=%v owned=%v cands=%d",
							i, v, tc.name, q.Status, q.OwnedByRecordedUUID, len(q.Candidates))
					}
					checked++
					if checked >= 20 {
						break
					}
				}
				if checked < 20 {
					t.Fatalf("checked only %d mixed 16-hex entries", checked)
				}
			})
		}
	})
}

func TestShapeBucketMixedColumns_F2_DateLikeNumbersIn12k8DigitColumn(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	const nRecs = 12000
	const nCallers = 200
	rng := rand.New(rand.NewSource(122803))
	seen := make(map[string]struct{}, nRecs+nCallers+8)
	baseNums := make([]string, nRecs)
	seen["20260714"] = struct{}{}
	seen["20260815"] = struct{}{}
	for i := 0; i < nRecs; i++ {
		for {
			v := fmt.Sprintf("%08d", 10000000+rng.Intn(89999999))
			if _, dup := seen[v]; dup {
				continue
			}
			seen[v] = struct{}{}
			baseNums[i] = v
			break
		}
	}
	// Pre-pick 200 unrecorded non-date 8-digit customer numbers.
	newNums := make([]string, 0, nCallers)
	for cand := 31000000; len(newNums) < nCallers; cand++ {
		v := fmt.Sprintf("%08d", cand)
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		newNums = append(newNums, v)
	}

	for _, tc := range []struct {
		name    string
		datePos int
		isWrite bool
	}{
		{name: "read_date_first", datePos: 0, isWrite: false},
		{name: "read_date_mid", datePos: 6000, isWrite: false},
		{name: "write_date_first", datePos: 0, isWrite: true},
		{name: "write_date_mid", datePos: 6000, isWrite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nums := append([]string(nil), baseNums...)
			nums[tc.datePos] = "20260714"

			mocks := make([]*models.Mock, nRecs)
			for i, num := range nums {
				mocks[i] = makeTestRecMock(fmt.Sprintf("cust-%05d", i), recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
					"customer_id": num,
					"biz_date":    "2026-12-27",
				})
			}
			db := newShapeBucketTestDB(mocks)
			idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
				Kind:    models.PostgresV3,
				IsWrite: tc.isWrite,
				Shape:   "f2-12k-8digit-" + tc.name,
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
							{FieldName: "customer_id", Value: m.Spec.Metadata["customer_id"], Class: ShapeBucketSlotPlain},
							{FieldName: "biz_date", Value: m.Spec.Metadata["biz_date"], Class: ShapeBucketSlotDate},
						},
						AnswerHasData: true,
						LoginHash:     1,
					}
				},
			})
			if err != nil || !idx.Complete {
				t.Fatalf("build err=%v complete=%v", err, idx != nil && idx.Complete)
			}
			if idx.PosUnsafe(0) {
				t.Fatalf("one date-like 8-digit number (20260714) must NOT switch off customer_id position")
			}

			// 1. 200 concurrent callers with recorded ordinary 8-digit customer numbers
			//    and today's date: each caller must visit ONLY 1 candidate (own row).
			var recVisits atomic.Int64
			var wg sync.WaitGroup
			errCh := make(chan error, nCallers)
			for c := 0; c < nCallers; c++ {
				targetIdx := 100 + c*10
				if targetIdx == tc.datePos {
					targetIdx++
				}
				wantName := fmt.Sprintf("cust-%05d", targetIdx)
				liveNum := nums[targetIdx]
				wg.Add(1)
				go func() {
					defer wg.Done()
					live := []ShapeBucketSlot{
						{FieldName: "customer_id", Value: liveNum, Class: ShapeBucketSlotPlain},
						{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
					}
					q := idx.Query(live, ShapeBucketQueryOpts{
						Now:       nowTS,
						AppZone:   time.UTC,
						LoginHash: 1,
					})
					if q.Status != ShapeBucketQueryMatched || len(q.Candidates) != 1 || idx.RecName(q.Candidates[0]) != wantName {
						errCh <- fmt.Errorf("recorded %q: want 1 cand %s, got status=%v cands=%d", liveNum, wantName, q.Status, len(q.Candidates))
						return
					}
					res, cerr := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, ShapeBucketQueryOpts{
						Now:       nowTS,
						AppZone:   time.UTC,
						LoginHash: 1,
					}, ShapeBucketClaimOpts{RepeatableRead: !tc.isWrite}, nil, func(recIdx uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
						recVisits.Add(1)
						if name == wantName {
							if !tc.isWrite {
								return ShapeBucketClaimWonKeepUnspent, nil
							}
							return ShapeBucketClaimWon, nil
						}
						return ShapeBucketClaimSkipCaller, nil
					})
					if cerr != nil || !res.Won || idx.RecName(res.RecIdx) != wantName {
						errCh <- fmt.Errorf("claim %q failed: err=%v res=%+v", liveNum, cerr, res)
					}
				}()
			}
			wg.Wait()
			close(errCh)
			for e := range errCh {
				t.Fatal(e)
			}
			if got := recVisits.Load(); got != nCallers {
				t.Fatalf("recorded 200 callers visits=%d, want exactly %d (1 per caller)", got, nCallers)
			}

			// 2. Recorded date-like number itself ("20260714") narrows directly to its 1 row.
			wantDateName := fmt.Sprintf("cust-%05d", tc.datePos)
			qDateHit := idx.Query([]ShapeBucketSlot{
				{FieldName: "customer_id", Value: "20260714", Class: ShapeBucketSlotPlain},
				{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
			}, ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, LoginHash: 1})
			if qDateHit.Status != ShapeBucketQueryMatched || len(qDateHit.Candidates) != 1 || idx.RecName(qDateHit.Candidates[0]) != wantDateName {
				t.Fatalf("recorded 20260714 must narrow to %s, got status=%v cands=%d", wantDateName, qDateHit.Status, len(qDateHit.Candidates))
			}

			// 3. 200 concurrent callers with NEW non-date 8-digit customer numbers
			//    and today's date: O(log N) NeverRecorded with 0 candidate visits.
			var newVisits atomic.Int64
			errCh2 := make(chan error, nCallers)
			for c := 0; c < nCallers; c++ {
				liveNum := newNums[c]
				wg.Add(1)
				go func() {
					defer wg.Done()
					q := idx.Query([]ShapeBucketSlot{
						{FieldName: "customer_id", Value: liveNum, Class: ShapeBucketSlotPlain},
						{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
					}, ShapeBucketQueryOpts{
						Now:       nowTS,
						AppZone:   time.UTC,
						LoginHash: 1,
					})
					if q.Status != ShapeBucketQueryNeverRecorded || !q.NeverRecorded {
						newVisits.Add(int64(len(q.Candidates)))
						errCh2 <- fmt.Errorf("new non-date %q: want NeverRecorded, got status=%v cands=%d", liveNum, q.Status, len(q.Candidates))
					}
				}()
			}
			wg.Wait()
			close(errCh2)
			for e := range errCh2 {
				t.Fatal(e)
			}
			if got := newVisits.Load(); got != 0 {
				t.Fatalf("new non-date 200 callers visits=%d, want 0", got)
			}

			// 4. New unrecorded date-like 8-digit number ("20260815"): MUST skip refusal
			//    because cohort holds date-like numbers AND live is date-like too.
			qDateMiss := idx.Query([]ShapeBucketSlot{
				{FieldName: "customer_id", Value: "20260815", Class: ShapeBucketSlotPlain},
				{FieldName: "biz_date", Value: "2026-12-28", Class: ShapeBucketSlotDate},
			}, ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, LoginHash: 1})
			if qDateMiss.NeverRecorded {
				t.Fatalf("new date-like number 20260815 must NOT be refused when cohort holds date-like numbers: %+v", qDateMiss)
			}
		})
	}

	// Also verify 6-digit YYYYMM / 4-digit year on generic field AND 10-digit US phones
	// (area codes 201..220 look like 10-digit Unix epochs) in BOTH recording orders.
	t.Run("period_year_and_us_phone_both_orders", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			field    string
			dateLike string
			other    string
			newSafe  string
			newDate  string
		}{
			{name: "6digit_yyyymm", field: "code_num", dateLike: "202607", other: "519823", newSafe: "619823", newDate: "202608"},
			{name: "4digit_year", field: "code_num", dateLike: "2026", other: "5198", newSafe: "6198", newDate: "2027"},
		} {
			for _, dateFirst := range []bool{false, true} {
				vals := []string{tc.other, tc.dateLike}
				if dateFirst {
					vals[0], vals[1] = vals[1], vals[0]
				}
				mocks := make([]*models.Mock, len(vals))
				for i, v := range vals {
					mocks[i] = makeTestRecMock(fmt.Sprintf("%s-%d", tc.name, i), recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
						tc.field: v,
					})
				}
				db := newShapeBucketTestDB(mocks)
				idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
					Kind:    models.PostgresV3,
					IsWrite: false,
					Shape:   fmt.Sprintf("f2-%s-first=%v", tc.name, dateFirst),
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
							Slots:         []ShapeBucketSlot{{FieldName: tc.field, Value: m.Spec.Metadata[tc.field], Class: ShapeBucketSlotPlain}},
							AnswerHasData: true,
							LoginHash:     1,
						}
					},
				})
				if err != nil || !idx.Complete || idx.PosUnsafe(0) {
					t.Fatalf("%s (dateFirst=%v): err=%v complete=%v posUnsafe=%v", tc.name, dateFirst, err, idx != nil && idx.Complete, idx != nil && idx.PosUnsafe(0))
				}
				qNewSafe := idx.Query([]ShapeBucketSlot{{FieldName: tc.field, Value: tc.newSafe, Class: ShapeBucketSlotPlain}}, ShapeBucketQueryOpts{Now: nowTS, LoginHash: 1})
				if !qNewSafe.NeverRecorded {
					t.Fatalf("%s (dateFirst=%v): expected NeverRecorded for non-date %q, got %+v", tc.name, dateFirst, tc.newSafe, qNewSafe)
				}
				qNewDate := idx.Query([]ShapeBucketSlot{{FieldName: tc.field, Value: tc.newDate, Class: ShapeBucketSlotPlain}}, ShapeBucketQueryOpts{Now: nowTS, LoginHash: 1})
				if qNewDate.NeverRecorded {
					t.Fatalf("%s (dateFirst=%v): must NOT refuse date-like %q: %+v", tc.name, dateFirst, tc.newDate, qNewDate)
				}
				qHitDate := idx.Query([]ShapeBucketSlot{{FieldName: tc.field, Value: tc.dateLike, Class: ShapeBucketSlotPlain}}, ShapeBucketQueryOpts{Now: nowTS, LoginHash: 1})
				if qHitDate.Status != ShapeBucketQueryMatched || len(qHitDate.Candidates) != 1 {
					t.Fatalf("%s (dateFirst=%v): hit on %q must narrow to 1 cand, got %+v", tc.name, dateFirst, tc.dateLike, qHitDate)
				}
			}
		}

		for _, reversed := range []bool{false, true} {
			phones := []string{"3125551234", "4155550199", "2015551234"}
			if reversed {
				phones[0], phones[2] = phones[2], phones[0]
			}
			mocks := make([]*models.Mock, len(phones))
			for i, ph := range phones {
				mocks[i] = makeTestRecMock(fmt.Sprintf("ph-%d", i), recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
					"phone": ph,
				})
			}
			db := newShapeBucketTestDB(mocks)
			idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
				Kind:    models.PostgresV3,
				IsWrite: false,
				Shape:   fmt.Sprintf("f2-us-phone-rev=%v", reversed),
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
						Slots:         []ShapeBucketSlot{{FieldName: "phone", Value: m.Spec.Metadata["phone"], Class: ShapeBucketSlotPlain}},
						AnswerHasData: true,
						LoginHash:     1,
					}
				},
			})
			if err != nil || !idx.Complete {
				t.Fatalf("build err=%v complete=%v", err, idx != nil && idx.Complete)
			}
			// 10-digit numbers stay PosUnsafe=true, but epoch-like 2015551234 must NOT
			// drop posUnclearRefusable hashes!
			if !idx.PosUnsafe(0) {
				t.Fatalf("10-digit phone column must keep PosUnsafe=true")
			}
			if idx.posUnclearRefusable == nil || !idx.posUnclearRefusable[0] {
				t.Fatalf("2015551234 (US area code 201) must NOT drop posUnclearRefusable (rev=%v)", reversed)
			}
			// RefuseUnclearAlways refuses new non-epoch phone 5105559999, but NEVER refuses
			// epoch-like 2025551234.
			qRef := idx.Query([]ShapeBucketSlot{{FieldName: "phone", Value: "5105559999", Class: ShapeBucketSlotPlain}}, ShapeBucketQueryOpts{
				Now:           nowTS,
				LoginHash:     1,
				RefuseUnclear: ShapeBucketRefuseUnclearAlways,
			})
			if !qRef.NeverRecorded {
				t.Fatalf("expected RefuseUnclearAlways to refuse non-epoch phone 5105559999 (rev=%v), got %+v", reversed, qRef)
			}
			qEpoch := idx.Query([]ShapeBucketSlot{{FieldName: "phone", Value: "2025551234", Class: ShapeBucketSlotPlain}}, ShapeBucketQueryOpts{
				Now:           nowTS,
				LoginHash:     1,
				RefuseUnclear: ShapeBucketRefuseUnclearAlways,
			})
			if qEpoch.NeverRecorded {
				t.Fatalf("epoch-like 2025551234 must NOT be refused (rev=%v): %+v", reversed, qEpoch)
			}
		}
	})
}

func TestShapeBucketMixedColumns_F5_ShortHexUncertainExponentDoesNotDrop(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	for _, reversed := range []bool{false, true} {
		vals := []string{"abcdef1", "dead123", "12e45", "123e456", "1e000123", "1e21"}
		if reversed {
			for i, j := 0, len(vals)-1; i < j; i, j = i+1, j-1 {
				vals[i], vals[j] = vals[j], vals[i]
			}
		}
		mocks := make([]*models.Mock, len(vals))
		for i, v := range vals {
			mocks[i] = makeTestRecMock(fmt.Sprintf("sh-%d", i), recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
				"short_hex": v,
			})
		}
		db := newShapeBucketTestDB(mocks)
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:    models.PostgresV3,
			IsWrite: true,
			Shape:   fmt.Sprintf("f5-short-hex-rev=%v", reversed),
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
					Slots:         []ShapeBucketSlot{{FieldName: "short_hex", Value: m.Spec.Metadata["short_hex"], Class: ShapeBucketSlotPlain}},
					AnswerHasData: true,
					LoginHash:     1,
				}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("build err=%v complete=%v", err, idx != nil && idx.Complete)
		}
		if idx.posUnclearRefusable == nil || !idx.posUnclearRefusable[0] {
			t.Fatalf("short hex like 12e45/123e456/1e000123/1e21 must NOT drop posUnclearRefusable (rev=%v)", reversed)
		}
		// Normal unrecorded 7-hex is refused under RefuseUnclearAlways; uncertain live 99e99 is NOT.
		qMiss := idx.Query([]ShapeBucketSlot{{FieldName: "short_hex", Value: "cafe999", Class: ShapeBucketSlotPlain}}, ShapeBucketQueryOpts{
			Now:           nowTS,
			LoginHash:     1,
			RefuseUnclear: ShapeBucketRefuseUnclearAlways,
		})
		if !qMiss.NeverRecorded {
			t.Fatalf("normal unrecorded 7-hex cafe999 must be refused under RefuseUnclearAlways (rev=%v), got %+v", reversed, qMiss)
		}
		qUnc := idx.Query([]ShapeBucketSlot{{FieldName: "short_hex", Value: "99e99", Class: ShapeBucketSlotPlain}}, ShapeBucketQueryOpts{
			Now:           nowTS,
			LoginHash:     1,
			RefuseUnclear: ShapeBucketRefuseUnclearAlways,
		})
		if qUnc.NeverRecorded {
			t.Fatalf("uncertain live 99e99 must NOT be refused (rev=%v): %+v", reversed, qUnc)
		}
		// ProbeSlotValuePresence: normal 7-hex -> Present / Absent; uncertain or >20-digit number -> Unknown.
		pHit := idx.ProbeSlotValuePresence([]ShapeBucketSlot{{FieldName: "short_hex", Value: "abcdef1", Class: ShapeBucketSlotPlain}}, ShapeBucketQueryOpts{})
		pMiss := idx.ProbeSlotValuePresence([]ShapeBucketSlot{{FieldName: "short_hex", Value: "cafe999", Class: ShapeBucketSlotPlain}}, ShapeBucketQueryOpts{})
		pUnc := idx.ProbeSlotValuePresence([]ShapeBucketSlot{{FieldName: "short_hex", Value: "99e99", Class: ShapeBucketSlotPlain}}, ShapeBucketQueryOpts{})
		pBigNum := idx.ProbeSlotValuePresence([]ShapeBucketSlot{{FieldName: "short_hex", Value: "1000000000000000000000", Class: ShapeBucketSlotPlain}}, ShapeBucketQueryOpts{})
		if !pHit.Usable || pHit.States[0] != ShapeBucketSlotPresencePresent {
			t.Fatalf("want Present for abcdef1 (rev=%v), got %+v", reversed, pHit)
		}
		if !pMiss.Usable || pMiss.States[0] != ShapeBucketSlotPresenceAbsent {
			t.Fatalf("want Absent for cafe999 (rev=%v), got %+v", reversed, pMiss)
		}
		if !pUnc.Usable || pUnc.States[0] != ShapeBucketSlotPresenceUnknown {
			t.Fatalf("want Unknown for uncertain 99e99 (rev=%v), got %+v", reversed, pUnc)
		}
		if !pBigNum.Usable || pBigNum.States[0] != ShapeBucketSlotPresenceUnknown {
			t.Fatalf("want Unknown for 22-digit number against 1e21 (rev=%v), got %+v", reversed, pBigNum)
		}
	}
}
