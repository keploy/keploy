package http_test

import (
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestHTTP_SmallSet_WeekdayMisfit_NoUUID_OpenAndGap proves INBOX 14:06 #1 and
// INBOX 14:16 #1 on a real small set (<= 256 mocks, where ShapeBucketIndex does
// not run): recorded on Sunday 2026-12-27 with day_of_week=5, replayed on
// Monday 2026-12-28 with day_of_week=6 (without a UUID). Both READ and WRITE
// must be refused in BOTH open-test and between-tests states, while a fitting
// weekday (day_of_week=7->1 on Sun->Mon) stays answered.
func TestHTTP_SmallSet_WeekdayMisfit_NoUUID_OpenAndGap(t *testing.T) {
	recAt := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	recDay := "2026-12-27"
	liveDay := "2026-12-28"
	liveNow := time.Date(2026, 12, 28, 13, 5, 0, 0, time.UTC)

	makeSmallGet := func(name string, id int, dowVal string, ts time.Time) *models.Mock {
		u := fmt.Sprintf("http://127.0.0.1:8097/own/%d?day_of_week=%s&before=%s", id, dowVal, recDay)
		resp := fmt.Sprintf("own-%d", id)
		m := makeHTTPWindowMock(name, http.MethodGet, u, resp, ts)
		m.Spec.HTTPReq.URLParams = map[string]string{"day_of_week": dowVal, "before": recDay}
		m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097"}
		m.Spec.HTTPResp.Header = map[string]string{
			"Content-Type":   "text/plain",
			"Content-Length": strconv.Itoa(len(resp)),
		}
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.IsFiltered = false
		return m
	}

	makeSmallPost := func(name string, id int, dowVal string, ts time.Time) *models.Mock {
		body := fmt.Sprintf(`{"id":%d,"day_of_week":%s,"made":"%s"}`, id, dowVal, recDay)
		resp := `{"ok":true}`
		m := makeHTTPWindowMock(name, http.MethodPost, "http://127.0.0.1:8097/own", resp, ts)
		m.Spec.HTTPReq.Body = body
		m.Spec.HTTPReq.Header = map[string]string{
			"Host":           "127.0.0.1:8097",
			"Content-Type":   "application/json",
			"Content-Length": strconv.Itoa(len(body)),
		}
		m.Spec.HTTPResp.Header = map[string]string{
			"Content-Type":   "application/json",
			"Content-Length": strconv.Itoa(len(resp)),
		}
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.IsFiltered = false
		return m
	}

	setupSmallMM := func(t *testing.T, mocks []*models.Mock, openTest bool) *proxy.MockManager {
		t.Helper()
		tc1 := makeHTTPWindowMock("tc1-own", http.MethodGet, "http://127.0.0.1:8097/tc1", "ok", recAt.Add(25*time.Second))
		tc1.TestModeInfo.IsFiltered = true
		tc1.TestModeInfo.Lifetime = models.LifetimePerTest
		tc1.TestModeInfo.LifetimeDerived = true
		tc2 := makeHTTPWindowMock("tc2-own", http.MethodGet, "http://127.0.0.1:8097/tc2", "ok", recAt.Add(125*time.Second))
		tc2.TestModeInfo.IsFiltered = true
		tc2.TestModeInfo.Lifetime = models.LifetimePerTest
		tc2.TestModeInfo.LifetimeDerived = true

		poolNames := make([]string, 0, len(mocks))
		for _, m := range mocks {
			poolNames = append(poolNames, m.Name)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.ResetForReplaySession()
		mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
			{TestCase: "tc-2", Start: recAt.Add(120 * time.Second), End: recAt.Add(140 * time.Second)},
		})
		allRecs := append([]*models.Mock{tc1, tc2}, mocks...)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allRecs {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{tc1}, mocks, models.BaseTime, recAt.Add(300*time.Second))
		mm.ServeExactTest("tc-1", []*models.Mock{tc1})
		if !openTest {
			mm.CloseActiveTestWindow()
			mm.ServeExactPool(models.PoolKeyNone, poolNames)
		} else {
			mm.ServeExactWorker(poolNames)
		}
		return mm
	}

	// Build a small set (12 read mocks + 12 write mocks = 24 total, well under 256).
	buildMisfitReads := func() []*models.Mock {
		out := make([]*models.Mock, 0, 12)
		for i := 0; i < 12; i++ {
			id := 1500001 + i
			out = append(out, makeSmallGet(fmt.Sprintf("dow-r-%02d", i), id, "5", recAt.Add(50*time.Second+time.Duration(i)*time.Millisecond)))
		}
		return out
	}
	buildMisfitWrites := func() []*models.Mock {
		out := make([]*models.Mock, 0, 12)
		for i := 0; i < 12; i++ {
			id := 1600001 + i
			out = append(out, makeSmallPost(fmt.Sprintf("dow-w-%02d", i), id, "5", recAt.Add(60*time.Second+time.Duration(i)*time.Millisecond)))
		}
		return out
	}

	// INBOX 14:16 #1 RED TEST 1: open test, no UUID, small set, READ with misfit weekday 5->6 MUST refuse.
	t.Run("open_test_no_uuid_small_set_read_misfit_refused", func(t *testing.T) {
		mm := setupSmallMM(t, buildMisfitReads(), true)
		h := httpparser.New(zap.NewNop())
		code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodGet,
			fmt.Sprintf("http://127.0.0.1:8097/own/1500001?day_of_week=6&before=%s", liveDay), "")
		if code == http.StatusOK {
			t.Fatalf("open-test no-UUID small-set misfit weekday READ must refuse, got 200 body=%q", body)
		}
	})

	// INBOX 14:16 #1 RED TEST 2: open test, no UUID, small set, WRITE with misfit weekday 5->6 MUST refuse.
	t.Run("open_test_no_uuid_small_set_write_misfit_refused", func(t *testing.T) {
		mm := setupSmallMM(t, buildMisfitWrites(), true)
		h := httpparser.New(zap.NewNop())
		liveBody := fmt.Sprintf(`{"id":1600001,"day_of_week":6,"made":"%s"}`, liveDay)
		code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own", liveBody)
		if code == http.StatusOK {
			t.Fatalf("open-test no-UUID small-set misfit weekday WRITE must refuse, got 200 body=%q", body)
		}
	})

	// Between tests, no UUID, small set: READ and WRITE with misfit weekday 5->6 MUST refuse.
	t.Run("gap_no_uuid_small_set_read_and_write_misfit_refused", func(t *testing.T) {
		mmR := setupSmallMM(t, buildMisfitReads(), false)
		h := httpparser.New(zap.NewNop())
		codeR, _, bodyR := sendRealDoorHTTP(t, h, mmR, http.MethodGet,
			fmt.Sprintf("http://127.0.0.1:8097/own/1500001?day_of_week=6&before=%s", liveDay), "")
		if codeR == http.StatusOK {
			t.Fatalf("gap no-UUID small-set misfit weekday READ must refuse, got 200 body=%q", bodyR)
		}

		mmW := setupSmallMM(t, buildMisfitWrites(), false)
		liveBody := fmt.Sprintf(`{"id":1600001,"day_of_week":6,"made":"%s"}`, liveDay)
		codeW, _, bodyW := sendRealDoorHTTP(t, h, mmW, http.MethodPost, "http://127.0.0.1:8097/own", liveBody)
		if codeW == http.StatusOK {
			t.Fatalf("gap no-UUID small-set misfit weekday WRITE must refuse, got 200 body=%q", bodyW)
		}
	})

	// INBOX 14:21 #3: WRITE with a new weekday, even when the weekday FITS (7->1 on Sun->Mon), MUST refuse in BOTH open and gap states.
	for _, openState := range []bool{false, true} {
		label := "gap"
		if openState {
			label = "open"
		}
		t.Run("small_set_fitting_weekday_write_refused_"+label, func(t *testing.T) {
			mocks := make([]*models.Mock, 0, 12)
			for i := 0; i < 12; i++ {
				id := 1600001 + i
				mocks = append(mocks, makeSmallPost(fmt.Sprintf("dowfit-w-%02d", i), id, "7", recAt.Add(60*time.Second+time.Duration(i)*time.Millisecond)))
			}
			mm := setupSmallMM(t, mocks, openState)
			h := httpparser.New(zap.NewNop())
			liveBody := fmt.Sprintf(`{"id":1600001,"day_of_week":1,"made":"%s"}`, liveDay)
			code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own", liveBody)
			if code == http.StatusOK {
				t.Fatalf("small-set fitting weekday WRITE (%s) must refuse, got 200 body=%q", label, body)
			}
		})
	}

	// Control: fitting weekday (ISO Sunday=7 -> Monday=1) READ on small set MUST stay answered in both gap and open.
	for _, openState := range []bool{false, true} {
		label := "gap"
		if openState {
			label = "open"
		}
		t.Run("small_set_fitting_weekday_read_answered_"+label, func(t *testing.T) {
			mocks := make([]*models.Mock, 0, 12)
			for i := 0; i < 12; i++ {
				id := 1500001 + i
				mocks = append(mocks, makeSmallGet(fmt.Sprintf("dowfit-r-%02d", i), id, "7", recAt.Add(50*time.Second+time.Duration(i)*time.Millisecond)))
			}
			mm := setupSmallMM(t, mocks, openState)
			h := httpparser.New(zap.NewNop())
			code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodGet,
				fmt.Sprintf("http://127.0.0.1:8097/own/1500001?day_of_week=1&before=%s", liveDay), "")
			if code != http.StatusOK || body != "own-1500001" {
				t.Fatalf("small-set fitting weekday (%s) = (%d, %q), want (200, own-1500001)", label, code, body)
			}
		})
	}
}
