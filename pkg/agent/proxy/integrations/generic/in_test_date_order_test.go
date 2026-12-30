package generic_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestGeneric_InTestReadDateOrder_KnownZoneFirst verifies that Generic reads
// inside an open test prefer calendar-date recordings matching in a known
// timezone (UTC, Local, RecordedAt, Now, learned AppZone) ahead of phantom
// offset matches (e.g. UTC+13:45 / UTC+01:00 straddling midnight), never
// serve the same recording twice while another fitting own recording remains
// unused, and still answer an unlearned cross-midnight timezone (+05:30 app
// beside a UTC agent) rather than refusing it.
func TestGeneric_InTestReadDateOrder_KnownZoneFirst(t *testing.T) {
	ctx := learn.WithProcZone(context.Background(), learn.ProcZone{Loc: time.UTC})

	mkReadMock := func(name, req, resp string, at time.Time, asConfig bool) *models.Mock {
		metaType := "mocks"
		filtered := true
		lifetime := models.LifetimePerTest
		if asConfig {
			metaType = "config"
			filtered = false
			lifetime = models.LifetimeSession
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": metaType},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: req}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: resp}},
				}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: filtered,
				Lifetime:   lifetime,
			},
		}
	}

	setupOpenTest := func(t *testing.T, proven string, recAt, liveNow time.Time, ownMocks []*models.Mock, asConfig bool) *proxy.MockManager {
		t.Helper()
		t.Setenv("KEPLOY_PROVEN", proven)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		if proven == "1" {
			mm.SetExactMatching(true)
		}
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		winStart := recAt.Add(-time.Second)
		winEnd := recAt.Add(10 * time.Second)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: winStart, End: winEnd},
		})
		if asConfig {
			mm.SetMocksWithWindow(nil, ownMocks, winStart, winEnd)
		} else {
			mm.SetMocksWithWindow(ownMocks, nil, winStart, winEnd)
		}
		mm.ServeExactTest("test-1", ownMocks)
		return mm
	}

	callRead := func(t *testing.T, mm *proxy.MockManager, req string) string {
		t.Helper()
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(req)}, mm)
		if err != nil {
			t.Fatalf("match(%q) unexpected err: %v", req, err)
		}
		if !ok || len(resp) == 0 || len(resp[0].Message) == 0 {
			return "REFUSED"
		}
		return strings.TrimSpace(resp[0].Message[0].Data)
	}

	// Phantom-TZ straddle: recorded Dec 24 10:00 UTC, replayed Dec 26 10:30 UTC.
	// In UTC: +2 days (Dec 23 -> Dec 25, Dec 24 -> Dec 26).
	// In UTC+13:45: Dec 24 23:45 -> Dec 27 00:15 (+3 days, so Dec 23 -> Dec 26 fits via phantom offset).
	recAtStraddle := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	liveNowStraddle := time.Date(2026, 12, 26, 10, 30, 0, 0, time.UTC)

	// Non-straddle baseline: Dec 24 10:00 UTC -> Dec 26 10:00 UTC (+2 days in every offset).
	liveNowNoStraddle := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	type payloadCase struct {
		name     string
		recYest  string
		recToday string
		liveYest string
		liveTod  string
	}
	payloads := []payloadCase{
		{
			name:     "tcp_line_iso",
			recYest:  "READ 2026-12-23\n",
			recToday: "READ 2026-12-24\n",
			liveYest: "READ 2026-12-25\n",
			liveTod:  "READ 2026-12-26\n",
		},
		{
			name:     "json_iso",
			recYest:  `{"op":"read","day":"2026-12-23"}` + "\n",
			recToday: `{"op":"read","day":"2026-12-24"}` + "\n",
			liveYest: `{"op":"read","day":"2026-12-25"}` + "\n",
			liveTod:  `{"op":"read","day":"2026-12-26"}` + "\n",
		},
		{
			name:     "json_extra_ns",
			recYest:  `{"op":"read","day":"Dec 23, 2026"}` + "\n",
			recToday: `{"op":"read","day":"Dec 24, 2026"}` + "\n",
			liveYest: `{"op":"read","day":"Dec 25, 2026"}` + "\n",
			liveTod:  `{"op":"read","day":"Dec 26, 2026"}` + "\n",
		},
	}

	for _, proven := range []string{"", "1"} {
		modeName := "M0"
		if proven == "1" {
			modeName = "M1"
		}
		t.Run(modeName, func(t *testing.T) {
			for _, tc := range payloads {
				for _, straddle := range []bool{true, false} {
					liveNow := liveNowNoStraddle
					strTag := "no_straddle"
					if straddle {
						liveNow = liveNowStraddle
						strTag = "phantom_straddle"
					}
					for _, asConfig := range []bool{false, true} {
						tierTag := "mocks"
						if asConfig {
							tierTag = "config"
						}
						for _, order := range []string{"yest_then_today", "today_then_yest"} {
							t.Run(tc.name+"/"+strTag+"/"+tierTag+"/"+order, func(t *testing.T) {
								mYest := mkReadMock("read-yest", tc.recYest, "ANS YEST\n", recAtStraddle, asConfig)
								mToday := mkReadMock("read-today", tc.recToday, "ANS TODAY\n", recAtStraddle.Add(time.Second), asConfig)
								mm := setupOpenTest(t, proven, recAtStraddle, liveNow, []*models.Mock{mYest, mToday}, asConfig)

								if order == "yest_then_today" {
									g1 := callRead(t, mm, tc.liveYest)
									g2 := callRead(t, mm, tc.liveTod)
									if g1 != "ANS YEST" || g2 != "ANS TODAY" {
										t.Fatalf("got (%q, %q), want (ANS YEST, ANS TODAY)", g1, g2)
									}
								} else {
									g1 := callRead(t, mm, tc.liveTod)
									g2 := callRead(t, mm, tc.liveYest)
									if g1 != "ANS TODAY" || g2 != "ANS YEST" {
										t.Fatalf("got (%q, %q), want (ANS TODAY, ANS YEST)", g1, g2)
									}
								}
							})
						}
					}
				}
			}

			// Unlearned +05:30 app beside UTC agent across midnight MUST still
			// answer as TODAY (ordering never refuses when no known-zone match exists).
			// Recorded 18:00 UTC (= 23:30 +05:30, Dec 24), replayed 2 days later
			// 19:00 UTC (= 00:30 +05:30, Dec 27 -> +3 days in +05:30, +2 days in UTC).
			t.Run("unlearned_plus0530_across_midnight_still_answers", func(t *testing.T) {
				recIndia := time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC)
				liveIndia := time.Date(2026, 12, 26, 19, 0, 0, 0, time.UTC)
				mToday := mkReadMock("india-today", "READ 2026-12-24\n", "ANS TODAY\n", recIndia, false)
				mm := setupOpenTest(t, proven, recIndia, liveIndia, []*models.Mock{mToday}, false)
				okU, respU, errU := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{[]byte("READ 2026-12-27\n")}, mm)
				if errU != nil || !okU || len(respU) == 0 || len(respU[0].Message) == 0 {
					t.Fatalf("unlearned +05:30 across midnight must still answer ANS TODAY, got ok=%v err=%v", okU, errU)
				}
				if got := strings.TrimSpace(respU[0].Message[0].Data); got != "ANS TODAY" {
					t.Fatalf("unlearned +05:30 across midnight must still answer ANS TODAY, got %q", got)
				}
			})

			// Outside/gap writes recorded in Pause 1: known-zone match MUST rank
			// ahead of phantom-offset match (today_then_yest -> TODAY, YEST;
			// yest_then_today -> YEST, TODAY).
			for _, order := range []string{"yest_then_today", "today_then_yest"} {
				t.Run("outside_gap_write_phantom_straddle/"+order, func(t *testing.T) {
					t.Setenv("KEPLOY_PROVEN", proven)
					mm := proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.ResetForReplaySession()
					mm.ArmSetFence()
					if proven == "1" {
						mm.SetExactMatching(true)
					}
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNowStraddle, true })
					w1Start := recAtStraddle.Add(-20 * time.Second)
					w1End := recAtStraddle.Add(-10 * time.Second)
					w2Start := recAtStraddle.Add(20 * time.Second)
					w2End := recAtStraddle.Add(30 * time.Second)
					mm.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "test-1", Start: w1Start, End: w1End},
						{TestCase: "test-2", Start: w2Start, End: w2End},
					})
					putDay := func(day string) string {
						return `PUT {"day":"` + day + `","op":"write"}`
					}
					t1Own := mkReadMock("gap-t1-own", "GET /t1\n", "t1\n", w1Start.Add(time.Second), false)
					mYest := mkReadMock("gap-write-yest", putDay("2026-12-23"), `{"ans":"YEST"}`, recAtStraddle, true)
					mToday := mkReadMock("gap-write-today", putDay("2026-12-24"), `{"ans":"TODAY"}`, recAtStraddle.Add(time.Second), true)
					mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{mYest, mToday}, models.BaseTime, w2End)
					mm.ServeExactBackground(models.RecordedWithS12Routing, []string{mYest.Name, mToday.Name}, []string{mYest.Name, mToday.Name})
					mm.SetFilteredMocksWithWindow([]*models.Mock{t1Own}, w1Start, w1End)
					mm.CloseActiveTestWindow()

					if order == "yest_then_today" {
						g1 := callRead(t, mm, putDay("2026-12-25"))
						g2 := callRead(t, mm, putDay("2026-12-26"))
						if g1 != `{"ans":"YEST"}` || g2 != `{"ans":"TODAY"}` {
							t.Fatalf("got (%q, %q), want (YEST, TODAY)", g1, g2)
						}
					} else {
						g1 := callRead(t, mm, putDay("2026-12-26"))
						g2 := callRead(t, mm, putDay("2026-12-25"))
						if g1 != `{"ans":"TODAY"}` || g2 != `{"ans":"YEST"}` {
							t.Fatalf("got (%q, %q), want (TODAY, YEST)", g1, g2)
						}
					}
				})
			}

			// Multi-page/batch in-memory walk (>32 candidates triggers
			// largeCandSet + canStopOrdered + leaf_index): yest at index 0,
			// 38 filler mocks in between, today at index 39. Walk must NOT
			// stop at rank 1 (yest); it must continue and pick rank 0 (today).
			for _, order := range []string{"yest_then_today", "today_then_yest"} {
				t.Run("multi_page_in_memory_phantom_straddle/"+order, func(t *testing.T) {
					ownMocks := make([]*models.Mock, 0, 40)
					ownMocks = append(ownMocks, mkReadMock("mem-yest", "READ 2026-12-23\n", "ANS YEST\n", recAtStraddle, false))
					for i := 1; i <= 38; i++ {
						ownMocks = append(ownMocks, mkReadMock(
							fmt.Sprintf("mem-filler-%02d", i),
							fmt.Sprintf("OTHER item-%02d\n", i),
							fmt.Sprintf("FILLER %02d\n", i),
							recAtStraddle.Add(time.Duration(i)*10*time.Millisecond),
							false,
						))
					}
					ownMocks = append(ownMocks, mkReadMock("mem-today", "READ 2026-12-24\n", "ANS TODAY\n", recAtStraddle.Add(time.Second), false))
					mm := setupOpenTest(t, proven, recAtStraddle, liveNowStraddle, ownMocks, false)

					if order == "yest_then_today" {
						g1 := callRead(t, mm, "READ 2026-12-25\n")
						g2 := callRead(t, mm, "READ 2026-12-26\n")
						if g1 != "ANS YEST" || g2 != "ANS TODAY" {
							t.Fatalf("got (%q, %q), want (ANS YEST, ANS TODAY)", g1, g2)
						}
					} else {
						g1 := callRead(t, mm, "READ 2026-12-26\n")
						g2 := callRead(t, mm, "READ 2026-12-25\n")
						if g1 != "ANS TODAY" || g2 != "ANS YEST" {
							t.Fatalf("got (%q, %q), want (ANS TODAY, ANS YEST)", g1, g2)
						}
					}
				})
			}

			// Multi-page/batch disk stream walk (RangeRecordedSetForAppStart
			// over real DiskMocks, staged empty): yest at index 0, 38 filler
			// mocks in between, today at index 39. Stream must NOT keep rank 1
			// (yest) on tied similarity; it must continue and pick rank 0 (today).
			for _, order := range []string{"yest_then_today", "today_then_yest"} {
				t.Run("multi_page_disk_stream_phantom_straddle/"+order, func(t *testing.T) {
					t.Setenv("KEPLOY_PROVEN", proven)
					dm, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 0)
					if err != nil {
						t.Fatalf("NewDiskMocksWithBudget: %v", err)
					}
					t.Cleanup(func() { _ = dm.Close() })
					diskSQL := func(day string) string {
						return "SELECT * FROM reports WHERE day = '" + day + "'\r\n"
					}
					mkDiskMock := func(name, req, resp string, at time.Time) *models.Mock {
						m := mkReadMock(name, req, resp, at, true)
						m.Spec.GenericRequests[0].Message[0] = models.OutputBinary{
							Type: "binary",
							Data: base64.StdEncoding.EncodeToString([]byte(req)),
						}
						m.Spec.GenericResponses[0].Message[0] = models.OutputBinary{
							Type: "binary",
							Data: base64.StdEncoding.EncodeToString([]byte(resp)),
						}
						return m
					}
					ramBoot := mkDiskMock("ram-boot-hdr", "HELLO_BOOT\r\n", "HELLO_OK\r\n", recAtStraddle.Add(-time.Second))
					diskMocks := make([]*models.Mock, 0, 41)
					diskMocks = append(diskMocks, ramBoot)
					diskMocks = append(diskMocks, mkDiskMock("disk-yest", diskSQL("2026-12-23"), "ANS YEST\r\n", recAtStraddle))
					for i := 1; i <= 38; i++ {
						diskMocks = append(diskMocks, mkDiskMock(
							fmt.Sprintf("disk-filler-%02d", i),
							fmt.Sprintf("SELECT * FROM other_tbl WHERE id = %d\r\n", i),
							fmt.Sprintf("FILLER %02d\r\n", i),
							recAtStraddle.Add(time.Duration(i)*10*time.Millisecond),
						))
					}
					diskMocks = append(diskMocks, mkDiskMock("disk-today", diskSQL("2026-12-24"), "ANS TODAY\r\n", recAtStraddle.Add(time.Second)))
					for _, m := range diskMocks {
						if err := dm.Add(m); err != nil {
							t.Fatalf("dm.Add(%s): %v", m.Name, err)
						}
					}
					dm.Finalize()

					mm := proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.ResetForReplaySession()
					mm.ArmSetFence()
					mm.SetExactMatching(true)
					mm.SeedStartupCutoff(recAtStraddle.Add(10 * time.Second))
					mm.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "test-1", Start: recAtStraddle.Add(10 * time.Second), End: recAtStraddle.Add(20 * time.Second)},
					})
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNowStraddle, true })
					mm.SetRecordedOfKind(dm.RangeKind)
					mm.SetRecordingSource(dm.RangeKeys)
					mm.SetMocksWithWindow(nil, []*models.Mock{ramBoot}, models.BaseTime, recAtStraddle.Add(time.Hour))
					mm.ServeExactPool(models.PoolKeyNone, []string{ramBoot.Name})

					callDisk := func(req string) string {
						call := mm.MarkCallRound()
						held, rel := mm.HoldToRound(call)
						defer rel()
						ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(req)}, held)
						if err != nil {
							t.Fatalf("match(%q) unexpected err: %v", req, err)
						}
						if !ok || len(resp) == 0 || len(resp[0].Message) == 0 {
							return "REFUSED"
						}
						if resp[0].Message[0].Type == "binary" {
							raw, derr := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
							if derr != nil {
								t.Fatalf("decode binary resp: %v", derr)
							}
							return strings.TrimSpace(string(raw))
						}
						return strings.TrimSpace(resp[0].Message[0].Data)
					}

					if order == "yest_then_today" {
						g1 := callDisk(diskSQL("2026-12-25"))
						g2 := callDisk(diskSQL("2026-12-26"))
						if g1 != "ANS YEST" || g2 != "ANS TODAY" {
							t.Fatalf("got (%q, %q), want (ANS YEST, ANS TODAY)", g1, g2)
						}
					} else {
						g1 := callDisk(diskSQL("2026-12-26"))
						g2 := callDisk(diskSQL("2026-12-25"))
						if g1 != "ANS TODAY" || g2 != "ANS YEST" {
							t.Fatalf("got (%q, %q), want (ANS TODAY, ANS YEST)", g1, g2)
						}
					}
				})
			}
		})
	}
}
