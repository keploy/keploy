package replayer_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQL_SecretOnlyNoiseDoesNotCoverMaskedEmail verifies that a redacted
// request-side secret never counts as proof that a masked email place is
// covered:
//
// A legacy recording of `UPDATE users SET password_hash=? WHERE email=?`
// (>=16 recordings) has:
//   - keployPII + keployPIIFields="email: mysql.email"
//   - NO keployPIINoise and NO keployRedaction
//   - Mock.Noise containing ONLY the anchored redacted password_hash secret
//     (`^secret-hash-redacted-...$`)
//
// The redacted secret must NEVER count as proof that the email slot is covered:
// indexing email as Plain caused the live real email to miss and be refused as
// NeverRecorded between tests (where the released version answers).
func TestMySQL_SecretOnlyNoiseDoesNotCoverMaskedEmail(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	const sqlText = "UPDATE users SET password_hash=? WHERE email=?"
	// Use >256 recordings so ShapeBucketIndex is active and use a
	// format-preserving masked email matching Keploy's real PII redactor.
	const nRecs = 300
	allMocks := make([]*models.Mock, 0, nRecs)
	poolNames := make([]string, 0, nRecs)
	for i := 0; i < nRecs; i++ {
		name := fmt.Sprintf("secret-email-%03d", i)
		secretHash := fmt.Sprintf("sha256-redacted-hash-val-%03d", i)
		fakeEmail := fmt.Sprintf("zxcvbn-qwert-%03d@shop-mail.com", i)
		ts := t0.Add(20*time.Second + time.Duration(i)*10*time.Millisecond)
		m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: secretHash},
			{Type: uint16(mysql.FieldTypeVarString), Value: fakeEmail},
		}, ts, int64(i+1))
		m.Spec.Metadata["keployPII"] = "v1:261cb5b74abcc6972f6bdeda"
		m.Spec.Metadata["keployPIIFields"] = "email: mysql.email"
		// Secret-only Mock.Noise: anchored literal matching password_hash ONLY;
		// NO keployPIINoise and NO keployRedaction (legacy recording shape).
		m.Noise = []string{"^" + secretHash + "$"}
		allMocks = append(allMocks, m)
		poolNames = append(poolNames, name)
	}

	mm, _, _, _ := setupMySQLBodyKeyDiskEnv(t, allMocks, poolNames, windows, t0, liveNow, false, 64<<20)

	// Replay between tests with a real live email (same format-preserving form)
	// and a live password_hash.
	req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeVarString), Value: "sha256-live-hash-val-999"},
		{Type: uint16(mysql.FieldTypeVarString), Value: "actual-users-999@shop-mail.com"},
	})
	dc.Database = "shop"
	resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
	if err != nil || !ok || resp == nil {
		t.Fatalf("secret-only noise with masked email between tests must be answered (not refused as NeverRecorded), got ok=%v err=%v miss=%s", ok, err, miss)
	}
}

// TestMySQL_CaseE_NewID_AllEqualAnswersRead_StartGapOpen verifies that a read
// carrying a fresh request UUID in every call with identical recorded answers
// is answered in all states without consuming recordings:
//
// `SELECT COUNT(*) FROM information_schema.tables WHERE table_name = ?`
// recorded 20 times with 20 distinct request UUIDs (1 at app start, 18 across
// pauses, 1 inside open test 8) where ALL 20 recorded answers are identical
// (`0`). Replayed with brand-new UUIDs at app start, in every pause (including
// more calls than recorded mocks to prove nothing is consumed), and inside an
// open test: MUST be answered in ALL states.
//
// Negative controls verify strict refusal stays intact when:
//   - answers differ across recordings,
//   - recorded values repeat instead of being all distinct,
//   - live UUID is known from an inbound request, or
//   - values are plain business words instead of app-made IDs.
func TestMySQL_CaseE_NewID_AllEqualAnswersRead_StartGapOpen(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const sqlText = "SELECT COUNT(*) FROM information_schema.tables WHERE table_name = ?"

	windows := make([]models.TestWindow, 0, 9)
	for i := 1; i <= 9; i++ {
		base := t0.Add(time.Duration(i*10) * time.Second)
		windows = append(windows, models.TestWindow{
			TestCase: fmt.Sprintf("T%d", i),
			Start:    base,
			End:      base.Add(3 * time.Second),
		})
	}

	buildEnv := func(t *testing.T, state string, varyAnswer bool, repeatVal bool, useWords bool, inboundKnown string) *proxy.MockManager {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		var (
			sortOrd     int64 = 1
			startupList []*models.Mock
			workerNames []string
			t8Own       []*models.Mock
		)
		valFor := func(idx int) string {
			if useWords {
				return fmt.Sprintf("table_alpha_%02d", idx)
			}
			if repeatVal && idx <= 19 {
				return r11UUID(7100001)
			}
			return r11UUID(7100000 + idx)
		}
		ansFor := func(idx int) string {
			if varyAnswer && idx == 10 {
				return "1"
			}
			return "0"
		}
		add := func(name string, idx int, ts time.Time, ownT8 bool) {
			m := mkCountedSelectExecMock(name, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: valFor(idx)},
			}, ansFor(idx), ts, sortOrd)
			sortOrd++
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			if ownT8 {
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.IsFiltered = true
				t8Own = append(t8Own, m)
			} else {
				m.TestModeInfo.Lifetime = models.LifetimeSession
				m.TestModeInfo.IsFiltered = false
				if idx == 1 {
					startupList = append(startupList, m)
				}
				workerNames = append(workerNames, m.Name)
			}
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add(%s): %v", name, err)
			}
		}

		// 1 at app start (+1s).
		add("newid-start", 1, t0.Add(1*time.Second), false)
		// 2 in each of 9 pauses (+15s, +25s, ...).
		idx := 2
		for p := 1; p <= 9; p++ {
			base := t0.Add(time.Duration(p*10+5) * time.Second)
			add(fmt.Sprintf("newid-p%d-a", p), idx, base, false)
			idx++
			add(fmt.Sprintf("newid-p%d-b", p), idx, base.Add(200*time.Millisecond), false)
			idx++
		}
		// 1 inside Test 8 (+81s).
		add("newid-open8", idx, t0.Add(81*time.Second), true)

		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		pw, err := proxy.NewExactPoolWindow(disk, 64<<10, workerNames, false, t0, zap.NewNop())
		if err != nil {
			t.Fatalf("NewExactPoolWindow: %v", err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, startupList, models.BaseTime, t0.Add(2*time.Hour))

		switch state {
		case "start":
			// Before T1: app-start state.
			mm.ServeExactPool("boot", workerNames)
		case "gap":
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", windows[0].End)
			mm.ServeExactPool("gap1", workerNames)
		case "open8":
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", windows[0].End)
			mm.ServeExactWorker(workerNames)
			mm.ServeExactTest("T8", t8Own)
		case "open_no_own":
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", windows[0].End)
			mm.ServeExactWorker(workerNames)
			mm.ServeExactTest("T2", nil)
		default:
			t.Fatalf("unknown state %q", state)
		}

		ks := dynamicval.NewKnownSet()
		if inboundKnown != "" {
			ks.Add(inboundKnown)
		}
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	// Positive: ALL states answer with "0" and consume nothing (25 > 20 recs).
	for _, state := range []string{"start", "gap", "open8", "open_no_own"} {
		state := state
		t.Run("positive_"+state, func(t *testing.T) {
			mm := buildEnv(t, state, false, false, false, "")
			nCalls := 3
			if state == "gap" {
				nCalls = 25 // more than 20 recorded mocks -> proves nothing consumed
			}
			for c := 0; c < nCalls; c++ {
				req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(9200000 + c)},
				})
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("state=%s call=%d: want answered '0', got ok=%v err=%v miss=%s", state, c, ok, err, miss)
				}
				if got := firstRowString(resp); got != "0" {
					t.Fatalf("state=%s call=%d: want row '0', got %q", state, c, got)
				}
			}
		})
	}

	// Negative 1: differing answers -> MUST refuse in gap.
	t.Run("negative_differing_answers_refused", func(t *testing.T) {
		mm := buildEnv(t, "gap", true, false, false, "")
		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(9300001)},
		})
		dc.Database = "shop"
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || (ok && resp != nil) {
			t.Fatalf("differing answers in gap must refuse, got ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	// Negative 2: repeating recorded value (not all distinct) -> MUST refuse in gap.
	t.Run("negative_repeating_value_refused", func(t *testing.T) {
		mm := buildEnv(t, "gap", false, true, false, "")
		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(9300002)},
		})
		dc.Database = "shop"
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || (ok && resp != nil) {
			t.Fatalf("repeating recorded UUID in gap must refuse, got ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	// Negative 3: inbound-known live UUID -> MUST refuse in gap.
	t.Run("negative_inbound_known_uuid_refused", func(t *testing.T) {
		liveID := r11UUID(9300003)
		mm := buildEnv(t, "gap", false, false, false, liveID)
		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: liveID},
		})
		dc.Database = "shop"
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || (ok && resp != nil) {
			t.Fatalf("inbound-known UUID in gap must refuse, got ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	// Negative 4: plain business words (not app-made IDs) -> MUST refuse in gap.
	t.Run("negative_plain_words_refused", func(t *testing.T) {
		mm := buildEnv(t, "gap", false, false, true, "")
		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "payments_table"},
		})
		dc.Database = "shop"
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || (ok && resp != nil) {
			t.Fatalf("plain word table_name in gap must refuse, got ok=%v resp=%v err=%v", ok, resp, err)
		}
	})
}

// TestMySQL_CaseE_NewID_CacheInvalidatesAcrossMultipleRestages verifies that
// mysqlReadEqualAnswerCache clears and re-arms across repeated restages on a
// single MockManager so Set 3 (differing answers) never receives Set 2's stale
// equal-answer mock and Set 4 (equal "1") never receives Set 2's stale "0".
func TestMySQL_CaseE_NewID_CacheInvalidatesAcrossMultipleRestages(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const sqlText = "SELECT COUNT(*) FROM information_schema.tables WHERE table_name = ?"

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })

	stageSet := func(t *testing.T, setNum int, baseAnswer string, varyLast bool) {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("set %d NewDiskMocksWithBudget: %v", setNum, err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		var workerNames []string
		for i := 1; i <= 10; i++ {
			ans := baseAnswer
			if varyLast && i == 10 {
				ans = "9"
			}
			m := mkCountedSelectExecMock(
				fmt.Sprintf("set%d-m%02d", setNum, i),
				sqlText,
				[]mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(setNum*10000 + i)}},
				ans,
				t0.Add(20*time.Second+time.Duration(i)*10*time.Millisecond),
				int64(i),
			)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.IsFiltered = false
			if err := disk.Add(m); err != nil {
				t.Fatalf("set %d disk.Add: %v", setNum, err)
			}
			workerNames = append(workerNames, m.Name)
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("set %d disk.Flush: %v", setNum, err)
		}
		disk.Finalize()

		pw, err := proxy.NewExactPoolWindow(disk, 64<<10, workerNames, false, t0, zap.NewNop())
		if err != nil {
			t.Fatalf("set %d NewExactPoolWindow: %v", setNum, err)
		}
		mm.SeedRecordedWindows(windows)
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", windows[0].End)
		mm.ServeExactPool(fmt.Sprintf("gap-set%d", setNum), workerNames)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
	}

	callLive := func(idSeed int) (*mysql.Response, bool, string, error) {
		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(idSeed)},
		})
		dc.Database = "shop"
		return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
	}

	// Set 1: all equal "0" -> answered "0" (populates cache).
	stageSet(t, 1, "0", false)
	if resp, ok, miss, err := callLive(950001); err != nil || !ok || resp == nil || firstRowString(resp) != "0" {
		t.Fatalf("set 1: want '0', got ok=%v row=%q err=%v miss=%s", ok, firstRowString(resp), err, miss)
	}

	// Restage -> Set 2: all equal "0" -> answered "0" (populates Set 2 after
	// first restage consumed initial WhenRestaged hook).
	stageSet(t, 2, "0", false)
	if resp, ok, miss, err := callLive(950002); err != nil || !ok || resp == nil || firstRowString(resp) != "0" {
		t.Fatalf("set 2: want '0', got ok=%v row=%q err=%v miss=%s", ok, firstRowString(resp), err, miss)
	}

	// Restage -> Set 3: differing answers ("0" vs "9") -> MUST refuse (never
	// leak Set 2's stale cached "0").
	stageSet(t, 3, "0", true)
	if resp, ok, _, err := callLive(950003); err != nil || (ok && resp != nil) {
		t.Fatalf("set 3 (differing answers after 2nd restage) must refuse, got ok=%v row=%q err=%v", ok, firstRowString(resp), err)
	}

	// Restage -> Set 4: all equal "1" -> MUST answer "1" (never stale "0").
	stageSet(t, 4, "1", false)
	if resp, ok, miss, err := callLive(950004); err != nil || !ok || resp == nil || firstRowString(resp) != "1" {
		t.Fatalf("set 4 (all equal '1' after 3rd restage): want '1', got ok=%v row=%q err=%v miss=%s", ok, firstRowString(resp), err, miss)
	}
}

// TestMySQL_HBeatTwo_PartialPauseWindowUsesWholeShape verifies that when a
// two-pod heartbeat shape (podA x10, podB x10 across the whole set) enters p1
// with only {podA, podB, podA} visible in the local pause window, the repeat
// guard inspects the whole shape (zero singletons) and confirms a new boot ID.
func TestMySQL_HBeatTwo_PartialPauseWindowUsesWholeShape(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const sqlText = "INSERT INTO beats (instance_id, at) VALUES (?, ?)"
	podA := r11UUID(7700001)
	podB := r11UUID(7700002)

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
	}
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(64 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	var p1Subset []string
	for i := 0; i < 20; i++ {
		id := podA
		if i%2 == 1 {
			id = podB
		}
		ts := t0.Add(20*time.Second + time.Duration(i)*200*time.Millisecond)
		if i == 0 {
			ts = t0.Add(1 * time.Second)
		} else if i >= 3 {
			ts = t0.Add(50*time.Second + time.Duration(i)*200*time.Millisecond)
		}
		m := mkBareOKExecWriteMock(
			fmt.Sprintf("hb2-%02d", i),
			sqlText,
			[]mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: id},
				{Type: uint16(mysql.FieldTypeVarString), Value: ts.Format(time.RFC3339)},
			},
			ts,
			int64(i+1),
		)
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = "c1"
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add %d: %v", i, err)
		}
		// Only expose {podA, podB, podA} in gap1 pool window.
		if i < 3 {
			p1Subset = append(p1Subset, m.Name)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, 64<<10, p1Subset, false, t0, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SeedRecordedWindows(windows)
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedAll(disk.RangeAll)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetAppStartRecordingSource(disk.RangeKeys)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
	mm.ServeExactTest("T1", nil)
	mm.ReleaseExactTest("T1", windows[0].End)
	mm.ServeExactPool("gap1", p1Subset)
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)

	req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(8800001)},
		{Type: uint16(mysql.FieldTypeVarString), Value: liveNow.Format(time.RFC3339)},
	})
	dc.Database = "shop"
	resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
	if err != nil || !ok || resp == nil {
		t.Fatalf("two-pod-heartbeat p1 with partial window {A,B,A} must confirm using whole-shape summary, got ok=%v err=%v miss=%s", ok, err, miss)
	}
}

// TestMySQL_WriteRepeatGuard_WholeShapeOnlyLoosens_RunAAndRunB verifies that
// whole-shape inspection only loosens false singletons (such as two-pod-heartbeat p1)
// and never adds refusals over the local pause/open-test candidates:
//   - Run A (audit/outbox table, <16 recs, no window): tests write repeating +
//     singleton request IDs while pause writes carry all-distinct run UUIDs ->
//     a new run UUID in the pause must confirm.
//   - Run B (cut job worker, <16 recs, no window): pause 1 holds completed jobs
//     {j1,j1,j2,j2} while a later pause holds a cut job {j9} -> a new job UUID
//     in pause 1 must confirm.
func TestMySQL_WriteRepeatGuard_WholeShapeOnlyLoosens_RunAAndRunB(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
	}

	// Run A: audit_log with repeating + singleton request_ids inside tests,
	// all-distinct run UUIDs in pause 1 (<16 recs, no memory window).
	t.Run("run_a_audit_table_distinct_in_pause_confirms", func(t *testing.T) {
		const sqlText = "INSERT INTO audit_log (request_id, action) VALUES (?, ?)"
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		// Test-owned recordings: req1 twice ("created", "paid"), req2 once.
		testMocks := []struct {
			name, id, action string
			at               time.Time
			ord              int64
		}{
			{"t1-r1-a", r11UUID(7810001), "created", t0.Add(11 * time.Second), 1},
			{"t1-r1-b", r11UUID(7810001), "paid", t0.Add(12 * time.Second), 2},
			{"t1-r2-a", r11UUID(7810002), "created", t0.Add(13 * time.Second), 3},
		}
		for _, tm := range testMocks {
			m := mkBareOKExecWriteMock(tm.name, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: tm.id},
				{Type: uint16(mysql.FieldTypeVarString), Value: tm.action},
			}, tm.at, tm.ord)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = true
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %s: %v", tm.name, err)
			}
		}
		// Pause 1 recordings: 2 distinct scheduled-job run UUIDs (all distinct).
		var p1Mocks []*models.Mock
		var p1Names []string
		for i := 0; i < 2; i++ {
			m := mkBareOKExecWriteMock(fmt.Sprintf("p1-job-%d", i), sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(7820001 + i)},
				{Type: uint16(mysql.FieldTypeVarString), Value: "tick"},
			}, t0.Add(20*time.Second+time.Duration(i)*time.Second), int64(10+i))
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.IsFiltered = false
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %s: %v", m.Name, err)
			}
			p1Mocks = append(p1Mocks, m)
			p1Names = append(p1Names, m.Name)
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, p1Mocks, models.BaseTime, t0.Add(2*time.Hour))
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", windows[0].End)
		mm.ServeExactPool("gap1", p1Names)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(7890001)},
			{Type: uint16(mysql.FieldTypeVarString), Value: "tick"},
		})
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("Run A: distinct scheduled-job UUID in pause 1 must confirm even when tests repeat request_id, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	// Run B: worker writes started/done for each job; pause 1 holds completed
	// jobs {j1,j1,j2,j2} while a later pause holds a cut job {j9} (<16 recs,
	// no memory window). A new job in pause 1 must confirm.
	t.Run("run_b_cut_job_in_later_pause_does_not_refuse_p1", func(t *testing.T) {
		const sqlText = "INSERT INTO job_events (job_id, phase) VALUES (?, ?)"
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		var p1Mocks []*models.Mock
		var p1Names []string
		recs := []struct {
			name, id, phase string
			at              time.Time
			ord             int64
			inP1            bool
		}{
			{"p1-j1-s", r11UUID(7910001), "started", t0.Add(20 * time.Second), 1, true},
			{"p1-j1-d", r11UUID(7910001), "done", t0.Add(21 * time.Second), 2, true},
			{"p1-j2-s", r11UUID(7910002), "started", t0.Add(22 * time.Second), 3, true},
			{"p1-j2-d", r11UUID(7910002), "done", t0.Add(23 * time.Second), 4, true},
			{"p2-j9-cut", r11UUID(7910009), "started", t0.Add(50 * time.Second), 5, false},
		}
		for _, r := range recs {
			m := mkBareOKExecWriteMock(r.name, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: r.id},
				{Type: uint16(mysql.FieldTypeVarString), Value: r.phase},
			}, r.at, r.ord)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.IsFiltered = false
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %s: %v", r.name, err)
			}
			if r.inP1 {
				p1Mocks = append(p1Mocks, m)
				p1Names = append(p1Names, m.Name)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, p1Mocks, models.BaseTime, t0.Add(2*time.Hour))
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", windows[0].End)
		mm.ServeExactPool("gap1", p1Names)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(7990001)},
			{Type: uint16(mysql.FieldTypeVarString), Value: "started"},
		})
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("Run B: cut job in later pause must not refuse new job in pause 1, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	// Run A (open test, BGW path): while test T2 is open (no own writes of
	// this shape), T1's repeating+singleton audit_log recordings must not cause
	// a distinct background job UUID in T2 to be refused.
	t.Run("run_a_open_test_bg_write_confirms", func(t *testing.T) {
		const sqlText = "INSERT INTO audit_log (request_id, action) VALUES (?, ?)"
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		testMocks := []struct {
			name, id, action string
			at               time.Time
			ord              int64
		}{
			{"t1-r1-a", r11UUID(7830001), "created", t0.Add(11 * time.Second), 1},
			{"t1-r1-b", r11UUID(7830001), "paid", t0.Add(12 * time.Second), 2},
			{"t1-r2-a", r11UUID(7830002), "created", t0.Add(13 * time.Second), 3},
		}
		for _, tm := range testMocks {
			m := mkBareOKExecWriteMock(tm.name, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: tm.id},
				{Type: uint16(mysql.FieldTypeVarString), Value: tm.action},
			}, tm.at, tm.ord)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = true
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %s: %v", tm.name, err)
			}
		}
		var bgMocks []*models.Mock
		var bgNames []string
		for i := 0; i < 2; i++ {
			m := mkBareOKExecWriteMock(fmt.Sprintf("bg-job-%d", i), sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(7840001 + i)},
				{Type: uint16(mysql.FieldTypeVarString), Value: "tick"},
			}, t0.Add(20*time.Second+time.Duration(i)*time.Second), int64(10+i))
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.IsFiltered = false
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %s: %v", m.Name, err)
			}
			bgMocks = append(bgMocks, m)
			bgNames = append(bgNames, m.Name)
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, bgMocks, models.BaseTime, t0.Add(2*time.Hour))
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", windows[0].End)
		mm.ServeExactWorker(bgNames)
		mm.ServeExactTest("T2", nil)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(7895001)},
			{Type: uint16(mysql.FieldTypeVarString), Value: "tick"},
		})
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("Run A (open test BGW): distinct background UUID in T2 must confirm even when T1 repeats request_id, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	// Negative control (onew-): when BOTH the pause and the whole shape have a
	// repeating customer UUID plus a singleton customer UUID, a never-recorded
	// UUID in pause 1 must stay refused.
	t.Run("onew_local_and_whole_both_refuse", func(t *testing.T) {
		const sqlText = "INSERT INTO customer_events (customer_id, kind) VALUES (?, ?)"
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		var p1Mocks []*models.Mock
		var p1Names []string
		recs := []struct {
			name, id, kind string
			at             time.Time
			ord            int64
		}{
			{"p1-c1-a", r11UUID(7950001), "signup", t0.Add(20 * time.Second), 1},
			{"p1-c1-b", r11UUID(7950001), "verify", t0.Add(21 * time.Second), 2},
			{"p1-c2-a", r11UUID(7950002), "signup", t0.Add(22 * time.Second), 3},
		}
		for _, r := range recs {
			m := mkBareOKExecWriteMock(r.name, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: r.id},
				{Type: uint16(mysql.FieldTypeVarString), Value: r.kind},
			}, r.at, r.ord)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.IsFiltered = false
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %s: %v", r.name, err)
			}
			p1Mocks = append(p1Mocks, m)
			p1Names = append(p1Names, m.Name)
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, p1Mocks, models.BaseTime, t0.Add(2*time.Hour))
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", windows[0].End)
		mm.ServeExactPool("gap1", p1Names)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(7959999)},
			{Type: uint16(mysql.FieldTypeVarString), Value: "signup"},
		})
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || ok || resp != nil {
			t.Fatalf("onew negative control must refuse never-recorded customer UUID, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}
	})

	// Cancelled-context non-poisoning: a cancelled ctx on the first call must
	// not cache an incomplete/empty summary that breaks the next live call on
	// the same MockManager.
	t.Run("cancelled_ctx_does_not_poison_whole_shape_cache", func(t *testing.T) {
		const sqlText = "INSERT INTO job_hb (pod_id, ts) VALUES (?, ?)"
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		podA := r11UUID(7960001)
		podB := r11UUID(7960002)
		var p1Mocks []*models.Mock
		var p1Names []string
		for i := 0; i < 6; i++ {
			id := podA
			if i%2 == 1 {
				id = podB
			}
			ts := t0.Add(20*time.Second + time.Duration(i)*time.Second)
			if i >= 3 {
				ts = t0.Add(50*time.Second + time.Duration(i)*time.Second)
			}
			m := mkBareOKExecWriteMock(fmt.Sprintf("hb-cancel-%d", i), sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: id},
				{Type: uint16(mysql.FieldTypeVarString), Value: ts.Format(time.RFC3339)},
			}, ts, int64(i+1))
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.IsFiltered = false
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %d: %v", i, err)
			}
			if i < 3 {
				p1Mocks = append(p1Mocks, m)
				p1Names = append(p1Names, m.Name)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, p1Mocks, models.BaseTime, t0.Add(2*time.Hour))
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", windows[0].End)
		mm.ServeExactPool("gap1", p1Names)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(7969999)},
			{Type: uint16(mysql.FieldTypeVarString), Value: liveNow.Format(time.RFC3339)},
		})
		dc.Database = "shop"

		cancelledCtx, cancel := context.WithCancel(ctx)
		cancel()
		_, _, _, _ = replayer.MatchForTest(cancelledCtx, zap.NewNop(), req, mm, dc)

		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("live call after cancelled ctx must still loosen via whole-shape summary, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})
}

// TestMySQL_CaseE_NewID_LegacyUnnamedExec_AndAutoReplayNoise verifies
// unnamed COM_STMT_EXECUTE and auto-replay noise handling on legacy recordings:
//   - COM_STMT_EXECUTE mocks have empty StoredQuery() (only COM_STMT_PREPARE
//     carries the SQL text for (connID, stmtID))
//   - legacy mocks omit database/user metadata
//   - auto-replay attaches ReqBodyNoise on body.parameters.0.value (no PII mask)
//
// Plus negative controls: cross-DB, differing answers, and PII-masked mocks
// must still refuse.
func TestMySQL_CaseE_NewID_LegacyUnnamedExec_AndAutoReplayNoise(t *testing.T) {
	ctx := context.Background()
	const sqlText = "SELECT COUNT(*) FROM information_schema.tables WHERE table_name = ?"
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
	}

	mkPrep := func(name string, stmtID uint32, at time.Time, ord int64) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":   "config",
					"connID": "c1",
				},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1), SequenceID: 0},
							Type:   mysql.CommandStatusToString(mysql.COM_STMT_PREPARE),
						},
						Message: &mysql.StmtPreparePacket{Command: 0x16, Query: sqlText},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 12, SequenceID: 1},
							Type:   "COM_STMT_PREPARE_OK",
						},
						Message: &mysql.StmtPrepareOkPacket{
							Status:      0,
							StatementID: stmtID,
							NumColumns:  1,
							NumParams:   1,
						},
					},
				}},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:  models.LifetimeSession,
				SortOrder: ord,
			},
		}
	}

	mkLegacyUnnamedExec := func(name string, stmtID uint32, val any, countVal int64, at time.Time, ord int64, recDB string, autoNoise, piiMasked bool) *models.Mock {
		meta := map[string]string{"connID": "c1"}
		if recDB != "" {
			meta["database"] = recDB
		}
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: meta,
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 64, SequenceID: 0},
							Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
						},
						// No Meta[MetaQuery]: legacy recording.
						Message: &mysql.StmtExecutePacket{
							Status:            0x17,
							StatementID:       stmtID,
							Flags:             0,
							IterationCount:    1,
							NewParamsBindFlag: 1,
							ParameterCount:    1,
							Parameters: []mysql.Parameter{{
								Type:  uint16(mysql.FieldTypeVarString),
								Value: val,
							}},
						},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 32, SequenceID: 1},
							Type:   "BinaryProtocolResultSet",
						},
						Message: &mysql.BinaryProtocolResultSet{
							ColumnCount: 1,
							Rows: []*mysql.BinaryRow{{
								Values: []mysql.ColumnEntry{{
									Type:  mysql.FieldTypeLongLong,
									Name:  "COUNT(*)",
									Value: countVal,
								}},
							}},
						},
					},
				}},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:  models.LifetimeSession,
				SortOrder: ord,
			},
		}
		if autoNoise {
			m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
		}
		if piiMasked {
			m.Noise = []string{"^" + fmt.Sprint(val) + "$"}
			m.Spec.Metadata["keployPII"] = "true"
		}
		return m
	}

	buildEnv := func(t *testing.T, recDB string, diffAns, autoNoise, piiMasked, byteParam bool) *proxy.MockManager {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		prep := mkPrep("prep-info-schema", 1, t0.Add(1*time.Second), 1)
		if err := disk.Add(prep); err != nil {
			t.Fatalf("disk.Add prep: %v", err)
		}
		var p1Mocks []*models.Mock
		var p1Names []string
		p1Mocks = append(p1Mocks, prep)
		p1Names = append(p1Names, prep.Name)
		for i := 0; i < 20; i++ {
			var v any = r11UUID(8500001 + i)
			if byteParam {
				v = []byte(r11UUID(8500001 + i))
			}
			cnt := int64(0)
			if diffAns && i == 7 {
				cnt = 1
			}
			at := t0.Add(20*time.Second + time.Duration(i)*100*time.Millisecond)
			m := mkLegacyUnnamedExec(fmt.Sprintf("newid-exec-%02d", i), 1, v, cnt, at, int64(10+i), recDB, autoNoise && i%2 == 0, piiMasked && i == 0)
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add exec %d: %v", i, err)
			}
			if i < 4 {
				p1Mocks = append(p1Mocks, m)
				p1Names = append(p1Names, m.Name)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, p1Mocks, models.BaseTime, t0.Add(2*time.Hour))
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", windows[0].End)
		mm.ServeExactPool("gap1", p1Names)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	t.Run("legacy_unnamed_exec_with_autoreplay_noise_and_empty_db_confirms_in_pause", func(t *testing.T) {
		mm := buildEnv(t, "", false, true, false, false)
		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(8590001)},
		})
		dc.Database = "shop"
		dc.Username = "root"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("legacy baseline unnamed COM_STMT_EXECUTE newid read must confirm in pause, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("legacy_unnamed_exec_byte_slice_param_confirms_in_pause", func(t *testing.T) {
		mm := buildEnv(t, "", false, false, false, true)
		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: []byte(r11UUID(8590002))},
		})
		dc.Database = "shop"
		dc.Username = "root"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("legacy unnamed COM_STMT_EXECUTE with []byte param must confirm in pause, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("negative_legacy_unnamed_cross_db_refused", func(t *testing.T) {
		mm := buildEnv(t, "other_db", false, false, false, false)
		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(8590003)},
		})
		dc.Database = "shop"
		dc.Username = "root"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || ok || resp != nil {
			t.Fatalf("cross-DB legacy unnamed exec must refuse, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}
	})

	t.Run("negative_legacy_unnamed_differing_answers_refused", func(t *testing.T) {
		mm := buildEnv(t, "", true, false, false, false)
		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(8590004)},
		})
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || ok || resp != nil {
			t.Fatalf("differing answers on legacy unnamed exec must refuse, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}
	})

	t.Run("negative_legacy_unnamed_pii_masked_refused", func(t *testing.T) {
		mm := buildEnv(t, "", false, false, true, false)
		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(8590005)},
		})
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || ok || resp != nil {
			t.Fatalf("PII-masked legacy unnamed exec must refuse, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}
	})

	// Giant prepared shape (>256 mocks on disk): probe-only NeverRecorded
	// pre-check (hydrateOne == nil) must let equal-answer Case e proceed rather
	// than setting outsidePauseRefused before matching.
	t.Run("giant_prepared_300_mocks_probe_only_confirms_in_pause", func(t *testing.T) {
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		var names []string
		for i := 0; i < 300; i++ {
			at := t0.Add(20*time.Second + time.Duration(i)*10*time.Millisecond)
			m := mkLegacyUnnamedExec(fmt.Sprintf("giant-newid-%03d", i), 1, r11UUID(8600001+i), 0, at, int64(i+1), "shop", false, false)
			m.Spec.MySQLRequests[0].SetStoredQuery(sqlText)
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %d: %v", i, err)
			}
			names = append(names, m.Name)
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		pw, err := proxy.NewExactPoolWindow(disk, 64<<10, names, false, t0, zap.NewNop())
		if err != nil {
			t.Fatalf("NewExactPoolWindow: %v", err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", windows[0].End)
		mm.ServeExactPool("gap1", names)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(8699999)},
		})
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("giant 300-mock prepared equal-answer read must confirm in pause, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	// StmtID collision guard: if a different COM_STMT_PREPARE reuses the same
	// (connID, stmtID) as the target query, unnamed COM_STMT_EXECUTE mocks on
	// that colliding (connID, stmtID) must be excluded (fail closed).
	t.Run("negative_legacy_unnamed_stmtid_collision_excluded", func(t *testing.T) {
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		prepTarget := mkPrep("prep-target", 1, t0.Add(1*time.Second), 1)
		prepOther := mkPrep("prep-other", 1, t0.Add(2*time.Second), 2)
		prepOther.Spec.MySQLRequests[0].Message = &mysql.StmtPreparePacket{
			Command: 0x16,
			Query:   "SELECT status FROM orders WHERE id = ?",
		}
		if err := disk.Add(prepTarget); err != nil {
			t.Fatalf("disk.Add prepTarget: %v", err)
		}
		if err := disk.Add(prepOther); err != nil {
			t.Fatalf("disk.Add prepOther: %v", err)
		}
		var p1Mocks []*models.Mock
		var p1Names []string
		p1Mocks = append(p1Mocks, prepTarget, prepOther)
		p1Names = append(p1Names, prepTarget.Name, prepOther.Name)
		for i := 0; i < 6; i++ {
			at := t0.Add(20*time.Second + time.Duration(i)*100*time.Millisecond)
			m := mkLegacyUnnamedExec(fmt.Sprintf("coll-exec-%02d", i), 1, r11UUID(8710001+i), 0, at, int64(10+i), "", false, false)
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %d: %v", i, err)
			}
			p1Mocks = append(p1Mocks, m)
			p1Names = append(p1Names, m.Name)
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, p1Mocks, models.BaseTime, t0.Add(2*time.Hour))
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", windows[0].End)
		mm.ServeExactPool("gap1", p1Names)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(8790001)},
		})
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || ok || resp != nil {
			t.Fatalf("colliding (connID, stmtID) across two PREPAREs must fail closed, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}
	})
}

// TestMySQL_R36_SplitJobBetweenPauseAndTest verifies R35 B1: when a
// background job starts in a pause and finishes inside a test (or starts
// inside a test and finishes in a pause), the pause's local singleton ID has a
// second occurrence in the whole set (tests included) and must NOT cause a new
// job UUID in that pause (or with a test open) to be refused. A true one-time
// customer UUID that occurs only once anywhere in the whole set stays refused.
func TestMySQL_R36_SplitJobBetweenPauseAndTest(t *testing.T) {
	ctx := context.Background()
	const sqlText = "INSERT INTO job_events (job_id, phase) VALUES (?, ?)"
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(30 * time.Second), End: t0.Add(35 * time.Second)},
	}

	type recSpec struct {
		name, id, phase string
		at              time.Time
		ord             int64
		inPause         bool
		perTest         bool
	}

	runCase := func(t *testing.T, recs []recSpec, openT2 bool, wantConfirm bool) {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		var p1Mocks []*models.Mock
		var p1Names []string
		for _, r := range recs {
			m := mkBareOKExecWriteMock(r.name, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: r.id},
				{Type: uint16(mysql.FieldTypeVarString), Value: r.phase},
			}, r.at, r.ord)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			if r.perTest {
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.IsFiltered = true
			} else {
				m.TestModeInfo.Lifetime = models.LifetimeSession
				m.TestModeInfo.IsFiltered = false
			}
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %s: %v", r.name, err)
			}
			if r.inPause {
				p1Mocks = append(p1Mocks, m)
				p1Names = append(p1Names, m.Name)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, p1Mocks, models.BaseTime, t0.Add(2*time.Hour))
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", windows[0].End)
		if openT2 {
			mm.ServeExactWorker(p1Names)
			mm.ServeExactTest("T2", nil)
		} else {
			mm.ServeExactPool("gap1", p1Names)
		}
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(9290001)},
			{Type: uint16(mysql.FieldTypeVarString), Value: "started"},
		})
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if wantConfirm && (!ok || resp == nil) {
			t.Fatalf("want confirm for new job UUID, got refused (miss=%s)", miss)
		}
		if !wantConfirm && (ok || resp != nil) {
			t.Fatalf("want refuse for true one-time customer UUID, got confirmed")
		}
	}

	// Job j2 starts in Pause 1 and finishes inside Test T2 (both between tests and with T2 open).
	splitPauseToTest := []recSpec{
		{"p1-j1-s", r11UUID(9210001), "started", t0.Add(20 * time.Second), 1, true, false},
		{"p1-j1-d", r11UUID(9210001), "done", t0.Add(21 * time.Second), 2, true, false},
		{"p1-j2-s", r11UUID(9210002), "started", t0.Add(22 * time.Second), 3, true, false},
		{"t2-j2-d", r11UUID(9210002), "done", t0.Add(31 * time.Second), 4, false, true},
	}
	t.Run("started_in_pause_done_in_test_between", func(t *testing.T) {
		runCase(t, splitPauseToTest, false, true)
	})
	t.Run("started_in_pause_done_in_test_open_bgw", func(t *testing.T) {
		runCase(t, splitPauseToTest, true, true)
	})

	// Mirror: job j2 starts inside Test T1 and finishes in Pause 1.
	splitTestToPause := []recSpec{
		{"t1-j2-s", r11UUID(9220002), "started", t0.Add(12 * time.Second), 1, false, true},
		{"p1-j1-s", r11UUID(9220001), "started", t0.Add(20 * time.Second), 2, true, false},
		{"p1-j1-d", r11UUID(9220001), "done", t0.Add(21 * time.Second), 3, true, false},
		{"p1-j2-d", r11UUID(9220002), "done", t0.Add(22 * time.Second), 4, true, false},
	}
	t.Run("started_in_test_done_in_pause_between", func(t *testing.T) {
		runCase(t, splitTestToPause, false, true)
	})
	t.Run("started_in_test_done_in_pause_open_bgw", func(t *testing.T) {
		runCase(t, splitTestToPause, true, true)
	})

	// Negative control: true one-time customer c2 occurs only once anywhere
	// in the whole set -> MUST stay refused even with unrelated test mocks.
	trueOneTime := []recSpec{
		{"p1-c1-1", r11UUID(9230001), "started", t0.Add(20 * time.Second), 1, true, false},
		{"p1-c1-2", r11UUID(9230001), "done", t0.Add(21 * time.Second), 2, true, false},
		{"p1-c2-once", r11UUID(9230002), "started", t0.Add(22 * time.Second), 3, true, false},
		{"t2-c9-once", r11UUID(9230009), "started", t0.Add(31 * time.Second), 4, false, true},
	}
	t.Run("negative_true_one_time_customer_still_refused", func(t *testing.T) {
		runCase(t, trueOneTime, false, false)
	})
}

// TestMySQL_R36_DamagedPruneLostPrepareMustMiss verifies that when a recording
// set suffered old-prune damage (#4810: handshake + first PREPARE kept on c1,
// later PREPAREs deleted, StoredQuery and lifetime stripped), an open test's
// COM_STMT_EXECUTE MUST miss with "gone from the test set" instead of being
// silently answered by lostExactOwnMock.
func TestMySQL_R36_DamagedPruneLostPrepareMustMiss(t *testing.T) {
	ctx := context.Background()
	const stmt = "INSERT INTO orders (idem_key, item, qty) VALUES (?, ?, ?)"
	base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	winStart, winEnd := base.Add(10*time.Second), base.Add(20*time.Second)

	// Handshake + first PREPARE (stmtID=1) on c1 before the damaged EXECUTE (stmtID=2).
	hs := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    "c1-handshake",
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "config", "connID": "c1", "database": "orders"},
			ReqTimestampMock: base.Add(1 * time.Second),
			ResTimestampMock: base.Add(1*time.Second + time.Millisecond),
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: "HandshakeResponse41"},
					Message: &mysql.HandshakeResponse41Packet{Database: "orders"},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 2}, Type: "OK"},
					Message: &mysql.OKPacket{Header: 0x00},
				},
			}},
		},
	}
	hs.TestModeInfo.Lifetime = models.LifetimeSession

	prep1 := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    "c1-prep-1",
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", "connID": "c1", "database": "orders"},
			ReqTimestampMock: base.Add(2 * time.Second),
			ResTimestampMock: base.Add(2*time.Second + time.Millisecond),
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_STMT_PREPARE"},
					Message: &mysql.StmtPreparePacket{Command: 0x16, Query: stmt},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: "COM_STMT_PREPARE_OK"},
					Message: &mysql.StmtPrepareOkPacket{StatementID: 1, NumParams: 3},
				},
			}},
		},
	}
	prep1.TestModeInfo.Lifetime = models.LifetimeSession

	params := []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeVarString), Value: "a1"},
		{Type: uint16(mysql.FieldTypeVarString), Value: "widget-a1"},
		{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
	}
	damagedExec := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    "c1-exec-damaged-stmt2",
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", "connID": "c1", "database": "orders"},
			ReqTimestampMock: winStart.Add(1 * time.Second),
			ResTimestampMock: winStart.Add(1*time.Second + time.Millisecond),
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
					Message: &mysql.StmtExecutePacket{
						StatementID: 2,
						Parameters:  params,
					},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: "OK"},
					Message: &mysql.OKPacket{Header: 0x00, AffectedRows: 1, Info: "damaged-ok"},
				},
			}},
		},
	}
	damagedExec.TestModeInfo.Lifetime = models.LifetimePerTest

	mm := makeExactTestMySQLManager(
		t, "damaged-prune-test",
		[]*models.Mock{damagedExec},
		[]*models.Mock{hs, prep1},
		[]*models.Mock{hs, prep1, damagedExec},
		winStart, winEnd, base.Add(time.Minute),
	)
	dc := &wire.DecodeContext{
		Database: "orders",
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
			1: {StatementID: 1, NumParams: 3},
		},
		StmtIDToQuery: map[uint32]string{1: stmt},
	}
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				StatementID: 1,
				Parameters:  params,
			},
		},
	}
	resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if ok || resp != nil {
		t.Fatalf("damaged pruned set must miss, got served ok=%v resp=%v", ok, resp)
	}
	if !strings.Contains(miss, "gone from the test set") {
		t.Fatalf("damaged pruned set miss = %q, want mention of \"gone from the test set\"", miss)
	}
}

// TestMySQL_R36_CollidingUnnamedExecDisqualifiesEqualAnswer verifies R35
// Later 1: if a set holds two clean equal-answer legacy unnamed EXECUTEs plus
// one unnamed EXECUTE whose (connID, stmtID) collided with another PREPARE and
// carries a differing answer, Case e must fail closed instead of skipping the
// colliding recording and caching "all equal".
func TestMySQL_R36_CollidingUnnamedExecDisqualifiesEqualAnswer(t *testing.T) {
	ctx := context.Background()
	const sqlText = "SELECT status FROM jobs WHERE req_id = ?"
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
	}

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(64 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	mkPrep := func(name, connID, q string, stmtID uint32, at time.Time, ord int64) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "database": "shop", "connID": connID},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_STMT_PREPARE"},
						Message: &mysql.StmtPreparePacket{Command: 0x16, Query: q},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: "COM_STMT_PREPARE_OK"},
						Message: &mysql.StmtPrepareOkPacket{StatementID: stmtID, NumParams: 1},
					},
				}},
			},
		}
		m.TestModeInfo.SortOrder = ord
		m.TestModeInfo.Lifetime = models.LifetimeSession
		return m
	}
	mkExec := func(name, connID string, stmtID uint32, idVal, rowVal string, at time.Time, ord int64) *models.Mock {
		m := mkCountedSelectExecMock(name, "", []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: idVal},
		}, rowVal, at, ord)
		m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = stmtID
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = connID
		m.TestModeInfo.Lifetime = models.LifetimeSession
		return m
	}

	mocks := []*models.Mock{
		mkPrep("prep-clean-c1", "c1", sqlText, 1, t0.Add(1*time.Second), 1),
		mkPrep("prep-coll-c2-a", "c2", sqlText, 7, t0.Add(2*time.Second), 2),
		mkPrep("prep-coll-c2-b", "c2", "SELECT status FROM other_tbl WHERE id = ?", 7, t0.Add(3*time.Second), 3),
		mkExec("exec-clean-1", "c1", 1, r11UUID(9310001), "same-row", t0.Add(20*time.Second), 10),
		mkExec("exec-clean-2", "c1", 1, r11UUID(9310002), "same-row", t0.Add(21*time.Second), 11),
		mkExec("exec-coll-diff", "c2", 7, r11UUID(9310003), "DIFFERENT-ROW", t0.Add(22*time.Second), 12),
	}
	var names []string
	for _, m := range mocks {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add %s: %v", m.Name, err)
		}
		names = append(names, m.Name)
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SeedRecordedWindows(windows)
	mm.SetRecordedAll(disk.RangeAll)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetAppStartRecordingSource(disk.RangeKeys)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetMocksWithWindow(nil, mocks, models.BaseTime, t0.Add(2*time.Hour))
	mm.ServeExactTest("T1", nil)
	mm.ReleaseExactTest("T1", windows[0].End)
	mm.ServeExactPool("gap1", names)
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)

	req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(9390001)},
	})
	dc.Database = "shop"
	resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
	if err != nil || ok || resp != nil {
		t.Fatalf("colliding unnamed EXECUTE with differing answer must fail closed, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
	}
}

// TestMySQL_R37_SplitJobBetweenPauseAndTest_Over64ShapeBucketParity verifies
// that write shapes with >64 outside recordings (hitting ShapeBucketIndex)
// apply the exact same whole-set split-job loosen check as <=64 shapes:
// a pause singleton whose second occurrence sits inside a test is confirmed,
// while a true one-time customer UUID still refuses.
func TestMySQL_R37_SplitJobBetweenPauseAndTest_Over64ShapeBucketParity(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
	}
	const sqlText = "INSERT INTO job_runs_r37 (job_id, step) VALUES (?, ?)"

	mkWrite := func(name, jobID, step string, ts time.Time, sortOrd int64) *models.Mock {
		m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: jobID},
			{Type: uint16(mysql.FieldTypeVarString), Value: step},
		}, ts, sortOrd)
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = "c1"
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		return m
	}

	for _, tc := range []struct {
		name          string
		splitHasTest2 bool
		wantConfirmed bool
	}{
		{name: "over64_split_job_pause_and_test_confirmed", splitHasTest2: true, wantConfirmed: true},
		{name: "over64_true_onetime_singleton_refused", splitHasTest2: false, wantConfirmed: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			var allMocks []*models.Mock
			var poolNames []string
			ord := int64(1)
			// 34 jobs x 2 steps in pause 1 = 68 pause recordings (>64 ShapeBucket threshold).
			for i := 0; i < 34; i++ {
				jid := r11UUID(9410000 + i)
				for s, step := range []string{"start", "done"} {
					m := mkWrite(fmt.Sprintf("p1-j%02d-%s", i, step), jid, step, t0.Add(20*time.Second+time.Duration(i*2+s)*time.Millisecond), ord)
					ord++
					allMocks = append(allMocks, m)
					poolNames = append(poolNames, m.Name)
				}
			}
			// One job started in pause 1 (singleton in pause 1 -> 69 pause recordings).
			splitID := r11UUID(9420001)
			mSplitPause := mkWrite("p1-split-start", splitID, "start", t0.Add(25*time.Second), ord)
			ord++
			allMocks = append(allMocks, mSplitPause)
			poolNames = append(poolNames, mSplitPause.Name)

			// When splitHasTest2 is true, its second occurrence sits inside T2;
			// otherwise it is a true one-time UUID (must refuse new UUIDs).
			if tc.splitHasTest2 {
				mSplitTest := mkWrite("t2-split-done", splitID, "done", t0.Add(42*time.Second), ord)
				allMocks = append(allMocks, mSplitTest)
			}

			for _, m := range allMocks {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add %s: %v", m.Name, err)
				}
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()

			pw, err := proxy.NewExactPoolWindow(disk, 256<<10, poolNames, false, t0, zap.NewNop())
			if err != nil {
				t.Fatalf("NewExactPoolWindow: %v", err)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows(windows)
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedAll(disk.RangeAll)
			mm.SetRecordingSource(disk.RangeKeys)
			mm.SetAppStartRecordingSource(disk.RangeKeys)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", windows[0].End)
			mm.ServeExactPool("gap1", poolNames)
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)

			req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(9499999)},
				{Type: uint16(mysql.FieldTypeVarString), Value: "start"},
			})
			dc.Database = "shop"
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if tc.wantConfirmed {
				if err != nil || !ok || resp == nil {
					t.Fatalf("over-64 split job (pause+test) must confirm new UUID, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
				}
			} else if err != nil || ok || resp != nil {
				t.Fatalf("over-64 true one-time singleton must refuse new UUID, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
			}
		})
	}
}

// TestMySQL_R38_WriteUUIDRepeatWholeSetKnownAndIncomplete verifies that the
// write UUID repeat guard always consults the whole-set summary before
// refusing:
//   - a UUID recorded in an earlier pause or a later pause is never "new"
//     (confirmed in both gap and open, for both COM_QUERY Exec and prepared),
//   - a UUID recorded nowhere refuses when whole-set counts are complete,
//   - an incomplete/capped (>4,096 distinct IDs) or masked/noise-marked
//     whole-set count never refuses (gap and open, Exec and prepared),
//   - a JSON list UUID recorded only in another pause confirms while an
//     unrecorded JSON list UUID still refuses,
//   - 15 vs 16 visible recordings give identical answers in gap and open.
func TestMySQL_R38_WriteUUIDRepeatWholeSetKnownAndIncomplete(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
	}
	const auditPreparedSQL = "INSERT INTO audit_log_r38 (customer_id, created_at) VALUES (?, ?)"
	const jsonListPreparedSQL = "INSERT INTO batch_items_r38 (payload, created_at) VALUES (?, ?)"

	mkAudit := func(prepared bool, name, custID, tsStr string, ts time.Time, sortOrd int64) *models.Mock {
		if prepared {
			m := mkBareOKExecWriteMock(name, auditPreparedSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: custID},
				{Type: uint16(mysql.FieldTypeVarString), Value: tsStr},
			}, ts, sortOrd)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			return m
		}
		q := fmt.Sprintf("INSERT INTO audit_log_r38 (customer_id, created_at) VALUES ('%s', '%s')", custID, tsStr)
		m := mkMySQLNeverWriteQueryMock(name, q, ts)
		m.Spec.Metadata["connID"] = "c1"
		m.TestModeInfo.SortOrder = sortOrd
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		makeBareOKMock(m)
		return m
	}

	mkJSONList := func(prepared bool, name, itemID, tsStr string, ts time.Time, sortOrd int64) *models.Mock {
		payload := fmt.Sprintf(`{"items":[{"id":"%s"}]}`, itemID)
		if prepared {
			m := mkBareOKExecWriteMock(name, jsonListPreparedSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: payload},
				{Type: uint16(mysql.FieldTypeVarString), Value: tsStr},
			}, ts, sortOrd)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			return m
		}
		q := fmt.Sprintf("INSERT INTO batch_items_r38 (payload, created_at) VALUES ('%s', '%s')", payload, tsStr)
		m := mkMySQLNeverWriteQueryMock(name, q, ts)
		m.Spec.Metadata["connID"] = "c1"
		m.TestModeInfo.SortOrder = sortOrd
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		makeBareOKMock(m)
		return m
	}

	mkLive := func(prepared, isJSONList bool, p0, p1 string) (mysql.Request, *wire.DecodeContext) {
		if prepared {
			sqlText := auditPreparedSQL
			if isJSONList {
				sqlText = jsonListPreparedSQL
			}
			req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: p0},
				{Type: uint16(mysql.FieldTypeVarString), Value: p1},
			})
			dc.Database = "shop"
			return req, dc
		}
		var q string
		if isJSONList {
			q = fmt.Sprintf("INSERT INTO batch_items_r38 (payload, created_at) VALUES ('%s', '%s')", p0, p1)
		} else {
			q = fmt.Sprintf("INSERT INTO audit_log_r38 (customer_id, created_at) VALUES ('%s', '%s')", p0, p1)
		}
		return mkMySQLNeverWriteQueryLive(q)
	}

	stageAndCheck := func(
		t *testing.T,
		allMocks []*models.Mock,
		windowMocks []*models.Mock,
		p1Names []string,
		openT2 bool,
		prepared, isJSONList bool,
		checks []struct {
			label       string
			p0          string
			wantConfirm bool
		},
	) {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 8<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(32 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for _, m := range allMocks {
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %s: %v", m.Name, err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		for _, chk := range checks {
			t.Run(chk.label, func(t *testing.T) {
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(func() { mm.Close() })
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SeedRecordedWindows(windows)
				mm.SetRecordedAll(disk.RangeAll)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SetAppStartRecordingSource(disk.RangeKeys)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetMocksWithWindow(nil, windowMocks, models.BaseTime, t0.Add(2*time.Hour))
				mm.ServeExactTest("T1", nil)
				mm.ReleaseExactTest("T1", windows[0].End)
				if openT2 {
					mm.ServeExactWorker(p1Names)
					mm.ServeExactTest("T2", nil)
				} else {
					mm.ServeExactPool("gap1", p1Names)
				}
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				req, dc := mkLive(prepared, isJSONList, chk.p0, "2026-12-29T12:00:00Z")
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil {
					t.Fatalf("%s: unexpected err: %v", chk.label, err)
				}
				if chk.wantConfirm && (!ok || resp == nil) {
					t.Fatalf("%s (openT2=%v prepared=%v): want confirm, got refused (miss=%s)", chk.label, openT2, prepared, miss)
				}
				if !chk.wantConfirm && (ok || resp != nil) {
					t.Fatalf("%s (openT2=%v prepared=%v): want refuse, got confirmed", chk.label, openT2, prepared)
				}
			})
		}
	}

	// Matrix 1: complete / capped (>4096) / marked x (earlier pause, later pause, nowhere)
	// x (Exec COM_QUERY, prepared COM_STMT_EXECUTE) x (gap, open).
	for _, prepared := range []bool{false, true} {
		proto := "exec_query"
		if prepared {
			proto = "prepared"
		}
		for _, openT2 := range []bool{false, true} {
			mode := "gap"
			if openT2 {
				mode = "open"
			}
			for _, countMode := range []string{"complete", "capped_over_4096", "marked_elsewhere"} {
				t.Run(fmt.Sprintf("%s_%s_%s", proto, mode, countMode), func(t *testing.T) {
					cEarly := r11UUID(9510000)
					c1 := r11UUID(9510001)
					c2 := r11UUID(9510002)
					cLate := r11UUID(9510003)
					cNowhere := r11UUID(9519999)

					// Pause 0 (before T1): holds cEarly.
					mEarly := mkAudit(prepared, "p0-early", cEarly, "2026-12-28T12:00:05Z", t0.Add(5*time.Second), 1)
					// Pause 1 (between T1 and T2): holds {c1, c1, c2} (< 16 visible).
					p1 := []*models.Mock{
						mkAudit(prepared, "p1-c1-1", c1, "2026-12-28T12:00:20Z", t0.Add(20*time.Second), 2),
						mkAudit(prepared, "p1-c1-2", c1, "2026-12-28T12:00:21Z", t0.Add(21*time.Second), 3),
						mkAudit(prepared, "p1-c2-1", c2, "2026-12-28T12:00:22Z", t0.Add(22*time.Second), 4),
					}
					// Pause 2 (after T2): holds cLate.
					mLate := mkAudit(prepared, "p2-late", cLate, "2026-12-28T12:00:55Z", t0.Add(55*time.Second), 5)

					all := make([]*models.Mock, 0, 16)
					all = append(all, mEarly)
					all = append(all, p1...)
					all = append(all, mLate)
					p1Names := []string{"p1-c1-1", "p1-c1-2", "p1-c2-1"}

					wantNowhereConfirm := false
					switch countMode {
					case "capped_over_4096":
						wantNowhereConfirm = true
						for i := 0; i < 4100; i++ {
							id := r11UUID(9530000 + i)
							all = append(all, mkAudit(
								prepared,
								fmt.Sprintf("p2-cap-%04d", i),
								id,
								fmt.Sprintf("2026-12-28T12:00:56.%04dZ", i),
								t0.Add(56*time.Second+time.Duration(i)*time.Microsecond),
								int64(10+i),
							))
						}
					case "marked_elsewhere":
						wantNowhereConfirm = true
						mMarked := mkAudit(prepared, "p2-marked", r11UUID(9540009), "2026-12-28T12:00:57Z", t0.Add(57*time.Second), 10)
						if prepared {
							mMarked.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
						} else {
							mMarked.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
						}
						all = append(all, mMarked)
					}

					stageAndCheck(t, all, p1, p1Names, openT2, prepared, false, []struct {
						label       string
						p0          string
						wantConfirm bool
					}{
						{"earlier_pause_id", cEarly, true},
						{"later_pause_id", cLate, true},
						{"nowhere_id", cNowhere, wantNowhereConfirm},
					})
				})
			}

			// Matrix 2: JSON list ID known in earlier/later pause vs nowhere.
			t.Run(fmt.Sprintf("%s_%s_json_list_other_pause", proto, mode), func(t *testing.T) {
				uEarly := r11UUID(9550000)
				uLocal := r11UUID(9550001)
				uLate := r11UUID(9550002)
				uNowhere := r11UUID(9559999)

				mEarly := mkJSONList(prepared, "p0-list-early", uEarly, "2026-12-28T12:00:05Z", t0.Add(5*time.Second), 1)
				p1 := []*models.Mock{
					mkJSONList(prepared, "p1-list-1", uLocal, "2026-12-28T12:00:20Z", t0.Add(20*time.Second), 2),
				}
				mLate := mkJSONList(prepared, "p2-list-late", uLate, "2026-12-28T12:00:55Z", t0.Add(55*time.Second), 3)
				all := []*models.Mock{mEarly, p1[0], mLate}
				p1Names := []string{"p1-list-1"}

				stageAndCheck(t, all, p1, p1Names, openT2, prepared, true, []struct {
					label       string
					p0          string
					wantConfirm bool
				}{
					{"json_list_earlier_pause", fmt.Sprintf(`{"items":[{"id":"%s"}]}`, uEarly), true},
					{"json_list_later_pause", fmt.Sprintf(`{"items":[{"id":"%s"}]}`, uLate), true},
					{"json_list_nowhere", fmt.Sprintf(`{"items":[{"id":"%s"}]}`, uNowhere), false},
				})
			})
		}
	}

	// Matrix 3: 15 vs 16 visible recordings parity (both gap and open).
	for _, openT2 := range []bool{false, true} {
		mode := "gap"
		if openT2 {
			mode = "open"
		}
		for _, count := range []int{15, 16} {
			t.Run(fmt.Sprintf("parity_%d_recordings_%s", count, mode), func(t *testing.T) {
				c1 := r11UUID(9560001)
				c2 := r11UUID(9560002)
				cLate := r11UUID(9560003)
				cNowhere := r11UUID(9569999)

				p1 := make([]*models.Mock, 0, count)
				p1Names := make([]string, 0, count)
				for i := 0; i < count-1; i++ {
					name := fmt.Sprintf("p1-c1-%02d", i)
					m := mkAudit(true, name, c1, fmt.Sprintf("2026-12-28T12:00:%02dZ", 16+i), t0.Add(time.Duration(16+i)*time.Second), int64(i+1))
					p1 = append(p1, m)
					p1Names = append(p1Names, name)
				}
				mSingle := mkAudit(true, "p1-c2-single", c2, "2026-12-28T12:00:35Z", t0.Add(35*time.Second), int64(count))
				p1 = append(p1, mSingle)
				p1Names = append(p1Names, mSingle.Name)
				mLate := mkAudit(true, "p2-c3-late", cLate, "2026-12-28T12:00:55Z", t0.Add(55*time.Second), int64(count+1))
				all := append(append([]*models.Mock{}, p1...), mLate)

				windowMocks := p1
				if count >= 16 {
					windowMocks = all
				}
				stageAndCheck(t, all, windowMocks, p1Names, openT2, true, false, []struct {
					label       string
					p0          string
					wantConfirm bool
				}{
					{"later_pause_id", cLate, true},
					{"nowhere_id", cNowhere, false},
				})
			})
		}
	}

	// Matrix 4: an aborted/errored whole-set scan must NEVER cause
	// a refusal and must NEVER be cached as a refusal.
	t.Run("aborted_whole_set_scan_never_refuses", func(t *testing.T) {
		c1 := r11UUID(9570001)
		c2 := r11UUID(9570002)
		cNowhere := r11UUID(9579999)
		p1 := []*models.Mock{
			mkAudit(true, "p1-ab-1", c1, "2026-12-28T12:00:20Z", t0.Add(20*time.Second), 1),
			mkAudit(true, "p1-ab-2", c1, "2026-12-28T12:00:21Z", t0.Add(21*time.Second), 2),
			mkAudit(true, "p1-ab-3", c2, "2026-12-28T12:00:22Z", t0.Add(22*time.Second), 3),
		}
		p1Names := []string{"p1-ab-1", "p1-ab-2", "p1-ab-3"}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		// Simulate an aborted/errored whole-set scan on the indexed recording source.
		mm.SetRecordingSource(func(kind models.Kind, keys []string, fn func(name string, load func() (*models.Mock, error)) bool) error {
			return errors.New("simulated whole-set read abort")
		})
		mm.SetMocksWithWindow(nil, p1, models.BaseTime, t0.Add(2*time.Hour))
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", windows[0].End)
		mm.ServeExactPool("gap1", p1Names)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		req, dc := mkLive(true, false, cNowhere, "2026-12-29T12:00:00Z")
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("aborted whole-set scan must NOT refuse via WRB, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}
	})
}
