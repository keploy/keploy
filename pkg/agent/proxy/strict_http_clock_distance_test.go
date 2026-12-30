package proxy

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	yamlPkg "go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func roundTripMocksYAML(t *testing.T, mocks []*models.Mock) []*models.Mock {
	t.Helper()
	dir := t.TempDir()
	const setID = "test-set-0"
	ys := mockdb.New(zap.NewNop(), dir, "")
	for _, m := range mocks {
		if err := ys.InsertMock(context.Background(), m, setID); err != nil {
			t.Fatalf("InsertMock(%s): %v", m.Name, err)
		}
	}
	if err := ys.Close(); err != nil {
		t.Fatalf("Close yaml store: %v", err)
	}
	reader, err := yamlPkg.NewMockReaderF(context.Background(), zap.NewNop(), filepath.Join(dir, setID), "mocks", yamlPkg.FormatYAML)
	if err != nil {
		t.Fatalf("NewMockReaderF: %v", err)
	}
	defer func() { _ = reader.Close() }()
	var docs []*yamlPkg.NetworkTrafficDoc
	for {
		doc, derr := reader.ReadNextDoc()
		if derr != nil {
			break
		}
		docs = append(docs, doc)
	}
	loaded, err := mockdb.DecodeMocks(docs, zap.NewNop())
	if err != nil {
		t.Fatalf("DecodeMocks: %v", err)
	}
	if len(loaded) != len(mocks) {
		t.Fatalf("roundTripMocksYAML: got %d mocks, want %d", len(loaded), len(mocks))
	}
	return loaded
}

func makeClockMock(name, method, urlPath, respBody string, ts time.Time, outside bool) *models.Mock {
	m := makeDynHTTPMock(name, method, "127.0.0.1:19090", urlPath, "", "", respBody, ts)
	m.Spec.HTTPReq.URL = urlPath
	m.Spec.HTTPReq.Header = map[string]string{
		"Accept-Encoding": "identity",
		"Host":            "127.0.0.1:19090",
	}
	if outside {
		m.TestModeInfo.IsFiltered = false
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.Consume = models.ConsumeReuse
		m.TestModeInfo.LifetimeDerived = true
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
	} else {
		m.TestModeInfo.IsFiltered = true
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.Consume = models.ConsumeCursorSaturate
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
	}
	return m
}

func makeClockRawReq(method, urlPath string) []byte {
	return []byte(method + " " + urlPath + " HTTP/1.1\r\nHost: 127.0.0.1:19090\r\nAccept-Encoding: identity\r\n\r\n")
}

func stageClockYAMLMM(t *testing.T, testID string, ownMocks, outsideMocks []*models.Mock, recAt, replayNow time.Time, inboundReq *models.TestRequest) *MockManager {
	t.Helper()
	allIn := make([]*models.Mock, 0, len(ownMocks)+len(outsideMocks))
	allIn = append(allIn, ownMocks...)
	allIn = append(allIn, outsideMocks...)
	loaded := roundTripMocksYAML(t, allIn)

	ownLoaded := loaded[:len(ownMocks)]
	outLoaded := loaded[len(ownMocks):]
	for _, m := range ownLoaded {
		m.TestModeInfo.IsFiltered = true
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		if m.Spec.HTTPReq != nil && (string(m.Spec.HTTPReq.Method) == http.MethodGet || string(m.Spec.HTTPReq.Method) == http.MethodHead) {
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
		} else {
			m.TestModeInfo.Consume = 0
		}
	}
	var filteredLoaded, unfilteredLoaded []*models.Mock
	filteredLoaded = append(filteredLoaded, ownLoaded...)
	for _, m := range outLoaded {
		if m.Spec.HTTPReq != nil && (string(m.Spec.HTTPReq.Method) == http.MethodGet || string(m.Spec.HTTPReq.Method) == http.MethodHead) {
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
			m.TestModeInfo.LifetimeDerived = true
			unfilteredLoaded = append(unfilteredLoaded, m)
		} else {
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.Consume = 0
			m.TestModeInfo.LifetimeDerived = true
			filteredLoaded = append(filteredLoaded, m)
		}
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range loaded {
			mc := m
			if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(filteredLoaded, unfilteredLoaded, models.BaseTime, recAt.Add(time.Hour))
	if len(outLoaded) > 0 {
		names := make([]string, 0, len(outLoaded))
		for _, m := range outLoaded {
			names = append(names, m.Name)
		}
		mm.ServeExactWorker(names)
	}
	mm.SeedRecordedWindows([]models.TestWindow{{TestCase: testID, Start: recAt.Add(-time.Second), End: recAt.Add(time.Hour)}})
	mm.ServeExactTest(testID, ownLoaded)
	if inboundReq != nil {
		p := &Proxy{logger: zap.NewNop()}
		p.setMockManager(mm)
		p.SetInboundTestRequest(inboundReq)
	}
	if opts := integrations.DynamicValOptions(mm, recAt); opts.IndexIncomplete {
		t.Fatalf("stageClockYAMLMM(%s): expected complete origin index", testID)
	}
	return mm
}

func TestStrictHTTP_ClockDistanceDatesAndTimes(t *testing.T) {
	replayNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	for _, shift := range []struct {
		name  string
		delta time.Duration
	}{
		{name: "plus_1d", delta: 24 * time.Hour},
		{name: "plus_3d", delta: 72 * time.Hour},
	} {
		t.Run(shift.name, func(t *testing.T) {
			recAt := replayNow.Add(-shift.delta)
			recD0 := recAt.Format("2006-01-02")
			recD1 := recAt.AddDate(0, 0, -1).Format("2006-01-02")
			liveD0 := replayNow.Format("2006-01-02")
			liveD1 := replayNow.AddDate(0, 0, -1).Format("2006-01-02")

			t.Run("writein_repeated_today_refused_yesterday_served", func(t *testing.T) {
				// Use realistic 30-minute time-of-day drift (06:57Z -> 07:27Z) where
				// UTC-7 midnight sits between record and replay time-of-day.
				recAtDrift := time.Date(recAt.Year(), recAt.Month(), recAt.Day(), 6, 57, 31, 0, time.UTC)
				nowDrift := time.Date(replayNow.Year(), replayNow.Month(), replayNow.Day(), 7, 27, 58, 0, time.UTC)
				core, _ := observer.New(zap.InfoLevel)
				h := httpint.New(zap.New(core))
				m1 := makeClockMock("w-d0", http.MethodDelete, "/t_writein/"+recD0, `{"row":"D0"}`, recAtDrift, false)
				m2 := makeClockMock("w-d1", http.MethodDelete, "/t_writein/"+recD1, `{"row":"D-1"}`, recAtDrift.Add(time.Millisecond), false)
				mm := stageClockYAMLMM(t, "tc-writein", []*models.Mock{m1, m2}, nil, recAtDrift, nowDrift, nil)

				if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodDelete, "/t_writein/"+liveD0)); st != http.StatusOK || b != `{"row":"D0"}` {
					t.Fatalf("call 1 (today): got %d %q, want 200 D0", st, b)
				}
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodDelete, "/t_writein/"+liveD0)); st != http.StatusBadGateway {
					t.Fatalf("call 2 (repeated today): got %d %q, want 502 refused", st, b)
				}
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodDelete, "/t_writein/"+liveD1)); st != http.StatusOK || b != `{"row":"D-1"}` {
					t.Fatalf("call 3 (yesterday): got %d %q, want 200 D-1", st, b)
				}
			})

			t.Run("inside_today_yesterday_XY_and_YX_path_and_query", func(t *testing.T) {
				for _, form := range []struct {
					name string
					mk   func(d string) string
				}{
					{"path", func(d string) string { return "/t_in/" + d }},
					{"query", func(d string) string { return "/t_in?day=" + d }},
				} {
					for _, order := range []string{"XY", "YX"} {
						core, logs := observer.New(zap.InfoLevel)
						h := httpint.New(zap.New(core))
						m1 := makeClockMock("in-d0", http.MethodGet, form.mk(recD0), `{"row":"D0"}`, recAt, false)
						m2 := makeClockMock("in-d1", http.MethodGet, form.mk(recD1), `{"row":"D-1"}`, recAt.Add(time.Millisecond), false)
						mm := stageClockYAMLMM(t, "tc-in-"+form.name+"-"+order, []*models.Mock{m1, m2}, nil, recAt, replayNow, nil)

						seq := [][2]string{{liveD0, `{"row":"D0"}`}, {liveD1, `{"row":"D-1"}`}}
						if order == "YX" {
							if shift.delta == 24*time.Hour {
								// Under Date Rule Version 3, equal date and same
								// clock distance both fit, so the earliest unused
								// recording (m1 = D0) wins on call 1 across both
								// path and query, leaving m2 (D-1) for call 2.
								seq = [][2]string{{liveD1, `{"row":"D0"}`}, {liveD0, `{"row":"D-1"}`}}
							} else {
								seq = [][2]string{{liveD1, `{"row":"D-1"}`}, {liveD0, `{"row":"D0"}`}}
							}
						}
						for idx, step := range seq {
							if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodGet, form.mk(step[0]))); st != http.StatusOK || b != step[1] {
								t.Fatalf("%s %s call %d (%s): got %d %q, want 200 %s", form.name, order, idx+1, step[0], st, b, step[1])
							}
						}
						if shift.delta == 24*time.Hour && order == "YX" {
							_ = logs
						}
					}
				}
			})

			t.Run("outside_today_yesterday_XY_and_YX_path_and_query", func(t *testing.T) {
				for _, form := range []struct {
					name string
					mk   func(d string) string
				}{
					{"path", func(d string) string { return "/t_out/" + d }},
					{"query", func(d string) string { return "/t_out?day=" + d }},
				} {
					for _, order := range []string{"XY", "YX"} {
						core, logs := observer.New(zap.InfoLevel)
						h := httpint.New(zap.New(core))
						m1 := makeClockMock("out-d0", http.MethodGet, form.mk(recD0), `{"row":"D0"}`, recAt, true)
						m2 := makeClockMock("out-d1", http.MethodGet, form.mk(recD1), `{"row":"D-1"}`, recAt.Add(time.Millisecond), true)
						mm := stageClockYAMLMM(t, "tc-out-"+form.name+"-"+order, nil, []*models.Mock{m1, m2}, recAt, replayNow, nil)

						seq := [][2]string{{liveD0, `{"row":"D0"}`}, {liveD1, `{"row":"D-1"}`}}
						if order == "YX" {
							if shift.delta == 24*time.Hour {
								// Under Date Rule Version 3, outside-test reusable
								// GET serves the earlier unused equal m1 (D0) on
								// call 1 across both path and query, and on call 2
								// (liveD0) prefers m1 (same clock distance) over m2.
								seq = [][2]string{{liveD1, `{"row":"D0"}`}, {liveD0, `{"row":"D0"}`}}
							} else {
								seq = [][2]string{{liveD1, `{"row":"D-1"}`}, {liveD0, `{"row":"D0"}`}}
							}
						}
						for idx, step := range seq {
							if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodGet, form.mk(step[0]))); st != http.StatusOK || b != step[1] {
								t.Fatalf("%s %s call %d (%s): got %d %q, want 200 %s", form.name, order, idx+1, step[0], st, b, step[1])
							}
						}
						if shift.delta == 24*time.Hour && order == "XY" {
							clockNotices := 0
							for _, e := range logs.All() {
								if strings.Contains(strings.ToLower(e.Message), "clock") {
									clockNotices++
								}
							}
							if clockNotices != 1 {
								t.Fatalf("%s %s (+1d): want 1 notice naming clock, got %d", form.name, order, clockNotices)
							}
						}
					}
				}
			})

			t.Run("fixed_date_from_test_request_wins_equal", func(t *testing.T) {
				if shift.delta != 24*time.Hour {
					return
				}
				for _, outside := range []bool{false, true} {
					for _, method := range []string{http.MethodGet, http.MethodDelete} {
						core, logs := observer.New(zap.InfoLevel)
						h := httpint.New(zap.New(core))
						m1 := makeClockMock("fix-d0", method, "/t_fix/"+recD0, `{"row":"EQUAL-D0"}`, recAt, outside)
						m2 := makeClockMock("fix-d1", method, "/t_fix/"+recD1, `{"row":"OTHER-D-1"}`, recAt.Add(time.Millisecond), outside)
						var ownM, outM []*models.Mock
						if outside {
							outM = []*models.Mock{m1, m2}
						} else {
							ownM = []*models.Mock{m1, m2}
						}
						inbound := &models.TestRequest{
							Test: "tc-fixed",
							Parts: []models.TestRequestPart{
								{
									Name:     "url",
									Recorded: "http://app.local/report?day=" + liveD1,
									Sent:     "http://app.local/report?day=" + liveD1,
								},
							},
						}
						mm := stageClockYAMLMM(t, "tc-fixed", ownM, outM, recAt, replayNow, inbound)
						if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(method, "/t_fix/"+liveD1)); st != http.StatusOK || b != `{"row":"EQUAL-D0"}` {
							t.Fatalf("outside=%v method=%s fixed date %s from inbound request: got %d %q, want 200 EQUAL-D0", outside, method, liveD1, st, b)
						}
						for _, e := range logs.All() {
							if strings.Contains(strings.ToLower(e.Message), "clock") {
								t.Fatalf("fixed date from inbound request must not ask the clock, got log %q", e.Message)
							}
						}
					}
				}
			})

			t.Run("since_now_vs_1h_ago_ISO_and_epoch_inside_and_outside_and_writein", func(t *testing.T) {
				recS0 := recAt.Format(time.RFC3339)
				recS1 := recAt.Add(-time.Hour).Format(time.RFC3339)
				liveS0 := replayNow.Format(time.RFC3339)
				liveS1 := replayNow.Add(-time.Hour).Format(time.RFC3339)

				recU0 := fmt.Sprintf("%d", recAt.Unix())
				recU1 := fmt.Sprintf("%d", recAt.Add(-time.Hour).Unix())
				liveU0 := fmt.Sprintf("%d", replayNow.Unix())
				liveU1 := fmt.Sprintf("%d", replayNow.Add(-time.Hour).Unix())

				for _, form := range []struct {
					name           string
					r0, r1, l0, l1 string
				}{
					{"iso", recS0, recS1, liveS0, liveS1},
					{"epoch", recU0, recU1, liveU0, liveU1},
				} {
					// Outside read XY and YX
					for _, order := range []string{"XY", "YX"} {
						core, _ := observer.New(zap.InfoLevel)
						h := httpint.New(zap.New(core))
						m1 := makeClockMock("ts-out-0", http.MethodGet, "/t_ts?since="+form.r0, `{"row":"S0"}`, recAt, true)
						m2 := makeClockMock("ts-out-1", http.MethodGet, "/t_ts?since="+form.r1, `{"row":"S-3600"}`, recAt.Add(time.Millisecond), true)
						mm := stageClockYAMLMM(t, "tc-ts-out-"+form.name+"-"+order, nil, []*models.Mock{m1, m2}, recAt, replayNow, nil)

						seq := [][2]string{{form.l0, `{"row":"S0"}`}, {form.l1, `{"row":"S-3600"}`}}
						if order == "YX" {
							seq = [][2]string{{form.l1, `{"row":"S-3600"}`}, {form.l0, `{"row":"S0"}`}}
						}
						for idx, step := range seq {
							if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodGet, "/t_ts?since="+step[0])); st != http.StatusOK || b != step[1] {
								t.Fatalf("out %s %s call %d: got %d %q, want 200 %s", form.name, order, idx+1, st, b, step[1])
							}
						}
					}
					// Inside read YX
					{
						core, _ := observer.New(zap.InfoLevel)
						h := httpint.New(zap.New(core))
						m1 := makeClockMock("ts-in-0", http.MethodGet, "/t_tsin?since="+form.r0, `{"row":"S0"}`, recAt, false)
						m2 := makeClockMock("ts-in-1", http.MethodGet, "/t_tsin?since="+form.r1, `{"row":"S-3600"}`, recAt.Add(time.Millisecond), false)
						mm := stageClockYAMLMM(t, "tc-ts-in-"+form.name, []*models.Mock{m1, m2}, nil, recAt, replayNow, nil)
						if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodGet, "/t_tsin?since="+form.l1)); st != http.StatusOK || b != `{"row":"S-3600"}` {
							t.Fatalf("in YX %s call 1 (1h ago): got %d %q, want 200 S-3600", form.name, st, b)
						}
						if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodGet, "/t_tsin?since="+form.l0)); st != http.StatusOK || b != `{"row":"S0"}` {
							t.Fatalf("in YX %s call 2 (now): got %d %q, want 200 S0", form.name, st, b)
						}
					}
					// Inside repeated write (now, now, 1h ago -> own, 502 refused, own)
					{
						core, _ := observer.New(zap.InfoLevel)
						h := httpint.New(zap.New(core))
						m1 := makeClockMock("ts-w-0", http.MethodDelete, "/t_tsw?since="+form.r0, `{"row":"S0"}`, recAt, false)
						m2 := makeClockMock("ts-w-1", http.MethodDelete, "/t_tsw?since="+form.r1, `{"row":"S-3600"}`, recAt.Add(time.Millisecond), false)
						mm := stageClockYAMLMM(t, "tc-ts-w-"+form.name, []*models.Mock{m1, m2}, nil, recAt, replayNow, nil)
						if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodDelete, "/t_tsw?since="+form.l0)); st != http.StatusOK || b != `{"row":"S0"}` {
							t.Fatalf("writein %s call 1 (now): got %d %q, want 200 S0", form.name, st, b)
						}
						if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodDelete, "/t_tsw?since="+form.l0)); st != http.StatusBadGateway {
							t.Fatalf("writein %s call 2 (repeated now): got %d %q, want 502 refused", form.name, st, b)
						}
						if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodDelete, "/t_tsw?since="+form.l1)); st != http.StatusOK || b != `{"row":"S-3600"}` {
							t.Fatalf("writein %s call 3 (1h ago): got %d %q, want 200 S-3600", form.name, st, b)
						}
					}
					// Outside repeated write (now, now, 1h ago -> own, 502 refused, own)
					{
						core, _ := observer.New(zap.InfoLevel)
						h := httpint.New(zap.New(core))
						m1 := makeClockMock("ts-wo-0", http.MethodDelete, "/t_tswo?since="+form.r0, `{"row":"S0"}`, recAt, true)
						m2 := makeClockMock("ts-wo-1", http.MethodDelete, "/t_tswo?since="+form.r1, `{"row":"S-3600"}`, recAt.Add(time.Millisecond), true)
						mm := stageClockYAMLMM(t, "tc-ts-wo-"+form.name, nil, []*models.Mock{m1, m2}, recAt, replayNow, nil)
						if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodDelete, "/t_tswo?since="+form.l0)); st != http.StatusOK || b != `{"row":"S0"}` {
							t.Fatalf("writeout %s call 1 (now): got %d %q, want 200 S0", form.name, st, b)
						}
						if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodDelete, "/t_tswo?since="+form.l0)); st != http.StatusBadGateway {
							t.Fatalf("writeout %s call 2 (repeated now): got %d %q, want 502 refused", form.name, st, b)
						}
						if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodDelete, "/t_tswo?since="+form.l1)); st != http.StatusOK || b != `{"row":"S-3600"}` {
							t.Fatalf("writeout %s call 3 (1h ago): got %d %q, want 200 S-3600", form.name, st, b)
						}
					}
				}
			})
		})
	}
}

func TestStrictHTTP_ClockDistanceVersion3NewYorkAndCrossZone(t *testing.T) {
	nyLoc, err := time.LoadLocation("America/New_York")
	if err != nil {
		nyLoc = time.FixedZone("EST", -5*3600)
	}
	istLoc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		istLoc = time.FixedZone("IST", 5*3600+30*60)
	}
	aheadLoc := time.FixedZone("P2350", 23*3600+50*60)

	// New York evening: recorded 2026-12-25 18:09 NY (23:09 UTC Dec 25),
	// replayed 2026-12-25 19:25 NY (00:25 UTC Dec 26). Local day unchanged,
	// UTC day moved +1d.
	t.Run("ny_evening_local_and_utc_recorded_order_and_write_repeat", func(t *testing.T) {
		recAt := time.Date(2026, 12, 25, 18, 9, 1, 0, nyLoc)
		now := time.Date(2026, 12, 25, 19, 25, 15, 0, nyLoc)
		forms := []struct {
			name string
			mk   func(d string) string
		}{
			{"path", func(d string) string { return "/t_ny/" + d }},
			{"query", func(d string) string { return "/t_ny?day=" + d }},
		}
		for _, form := range forms {
			for _, outside := range []bool{false, true} {
				where := "in"
				if outside {
					where = "out"
				}
				// Local-day app: recorded [2026-12-25, 2026-12-24], asks [2026-12-25, 2026-12-24].
				t.Run("loc_"+form.name+"_"+where+"_ty", func(t *testing.T) {
					h := httpint.New(zap.NewNop())
					m1 := makeClockMock("m1", http.MethodGet, form.mk("2026-12-25"), `{"row":"D0"}`, recAt, outside)
					m2 := makeClockMock("m2", http.MethodGet, form.mk("2026-12-24"), `{"row":"D-1"}`, recAt.Add(time.Millisecond), outside)
					var filt, sess []*models.Mock
					if outside {
						sess = []*models.Mock{m1, m2}
					} else {
						filt = []*models.Mock{m1, m2}
					}
					mm := stageClockYAMLMM(t, "ny-loc-"+form.name+"-"+where, filt, sess, recAt, now, nil)
					if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodGet, form.mk("2026-12-25"))); st != http.StatusOK || b != `{"row":"D0"}` {
						t.Fatalf("call 1 (today): got %d %q, want 200 D0", st, b)
					}
					if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodGet, form.mk("2026-12-24"))); st != http.StatusOK || b != `{"row":"D-1"}` {
						t.Fatalf("call 2 (yesterday): got %d %q, want 200 D-1", st, b)
					}
				})

				// Local-day DELETE: recorded [2026-12-25, 2026-12-24], asks [2026-12-25, 2026-12-25, 2026-12-24].
				// Call 1 gets D0, duplicate write call 2 is refused without stealing D-1, call 3 gets D-1.
				t.Run("loc_"+form.name+"_write"+where, func(t *testing.T) {
					h := httpint.New(zap.NewNop())
					m1 := makeClockMock("w1", http.MethodDelete, form.mk("2026-12-25"), `{"row":"D0"}`, recAt, outside)
					m2 := makeClockMock("w2", http.MethodDelete, form.mk("2026-12-24"), `{"row":"D-1"}`, recAt.Add(time.Millisecond), outside)
					var filt, sess []*models.Mock
					if outside {
						sess = []*models.Mock{m1, m2}
					} else {
						filt = []*models.Mock{m1, m2}
					}
					mm := stageClockYAMLMM(t, "ny-loc-w-"+form.name+"-"+where, filt, sess, recAt, now, nil)
					if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodDelete, form.mk("2026-12-25"))); st != http.StatusOK || b != `{"row":"D0"}` {
						t.Fatalf("call 1 (today): got %d %q, want 200 D0", st, b)
					}
					if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodDelete, form.mk("2026-12-25"))); st != http.StatusBadGateway {
						t.Fatalf("call 2 (repeat today): got %d %q, want 502 refused (must not steal D-1)", st, b)
					}
					if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodDelete, form.mk("2026-12-24"))); st != http.StatusOK || b != `{"row":"D-1"}` {
						t.Fatalf("call 3 (yesterday): got %d %q, want 200 D-1", st, b)
					}
				})

				// UTC-day app: recorded [2026-12-24, 2026-12-25], asks [2026-12-25, 2026-12-26].
				t.Run("utc_"+form.name+"_"+where+"_yt", func(t *testing.T) {
					h := httpint.New(zap.NewNop())
					m1 := makeClockMock("u1", http.MethodGet, form.mk("2026-12-24"), `{"row":"D-1"}`, recAt, outside)
					m2 := makeClockMock("u2", http.MethodGet, form.mk("2026-12-25"), `{"row":"D0"}`, recAt.Add(time.Millisecond), outside)
					var filt, sess []*models.Mock
					if outside {
						sess = []*models.Mock{m1, m2}
					} else {
						filt = []*models.Mock{m1, m2}
					}
					mm := stageClockYAMLMM(t, "ny-utc-"+form.name+"-"+where, filt, sess, recAt, now, nil)
					if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodGet, form.mk("2026-12-25"))); st != http.StatusOK || b != `{"row":"D-1"}` {
						t.Fatalf("call 1 (UTC yesterday=25): got %d %q, want 200 D-1", st, b)
					}
					if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodGet, form.mk("2026-12-26"))); st != http.StatusOK || b != `{"row":"D0"}` {
						t.Fatalf("call 2 (UTC today=26): got %d %q, want 200 D0", st, b)
					}
				})
			}
		}
	})

	// Cross-zone six-day sequences in recorded order without UUIDs:
	// (a) Recorded in UTC Dec 25, replayed in NY Dec 25 19:27 (= UTC Dec 26 00:27), UTC app asks 26..31.
	// (b) Recorded in UTC Dec 26, replayed in +23:50 Dec 27 00:16 (= UTC Dec 26 00:26), local app asks 27..01.
	t.Run("cross_zone_six_days_plain_read_and_write", func(t *testing.T) {
		cases := []struct {
			name     string
			recAt    time.Time
			now      time.Time
			recStart time.Time
			askStart time.Time
		}{
			{
				name:     "ny_utc_six_same_plain",
				recAt:    time.Date(2026, 12, 25, 0, 27, 21, 0, time.UTC),
				now:      time.Date(2026, 12, 25, 19, 27, 21, 0, nyLoc),
				recStart: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC),
				askStart: time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC),
			},
			{
				name:     "ahead_loc_six_same_plain",
				recAt:    time.Date(2026, 12, 26, 0, 26, 35, 0, time.UTC),
				now:      time.Date(2026, 12, 27, 0, 16, 35, 0, aheadLoc),
				recStart: time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC),
				askStart: time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC),
			},
		}
		for _, tc := range cases {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				t.Run(tc.name+"_"+method, func(t *testing.T) {
					h := httpint.New(zap.NewNop())
					var mocks []*models.Mock
					for i := 0; i < 6; i++ {
						d := tc.recStart.AddDate(0, 0, i).Format("2006-01-02")
						var m *models.Mock
						if method == http.MethodGet {
							m = makeClockMock(fmt.Sprintf("six-%d", i), method, "/t_six?day="+d, fmt.Sprintf(`{"row":"n%d"}`, i), tc.recAt.Add(time.Duration(i)*time.Millisecond), false)
						} else {
							m = makeDynHTTPMock(fmt.Sprintf("six-%d", i), method, "clock.local", "/t_six", "application/json", fmt.Sprintf(`{"day":"%s"}`, d), fmt.Sprintf(`{"row":"n%d"}`, i), tc.recAt.Add(time.Duration(i)*time.Millisecond))
							m.TestModeInfo.IsFiltered = true
							m.TestModeInfo.Lifetime = models.LifetimePerTest
							m.TestModeInfo.Consume = models.ConsumeCursorSaturate
							m.TestModeInfo.LifetimeDerived = true
							m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
						}
						mocks = append(mocks, m)
					}
					mm := stageClockYAMLMM(t, tc.name+"-"+method, mocks, nil, tc.recAt, tc.now, nil)
					for i := 0; i < 6; i++ {
						d := tc.askStart.AddDate(0, 0, i).Format("2006-01-02")
						var raw []byte
						if method == http.MethodGet {
							raw = makeClockRawReq(method, "/t_six?day="+d)
						} else {
							raw = makeRawReq(method, "clock.local", "/t_six", "application/json", fmt.Sprintf(`{"day":"%s"}`, d), nil)
						}
						want := fmt.Sprintf(`{"row":"n%d"}`, i)
						if st, b, _ := sendDynamicRawHTTP(t, h, mm, raw); st != http.StatusOK || b != want {
							t.Fatalf("call %d (%s): got %d %q, want 200 %s", i, d, st, b, want)
						}
					}
				})
			}
		}
	})

	// IST same-UTC-day rollover guard (row 37b): 25 Dec 06:30 IST -> 26 Dec 02:27 IST.
	t.Run("ist_rollover_same_utc_day_both_loc_and_utc", func(t *testing.T) {
		recAt := time.Date(2026, 12, 25, 6, 30, 0, 0, istLoc)
		now := time.Date(2026, 12, 26, 2, 27, 0, 0, istLoc)
		// Local-day app: recorded [2026-12-24, 2026-12-25], asks [2026-12-25, 2026-12-26].
		h := httpint.New(zap.NewNop())
		m1 := makeClockMock("ist-1", http.MethodGet, "/t_ist/2026-12-24", `{"row":"D-1"}`, recAt, false)
		m2 := makeClockMock("ist-2", http.MethodGet, "/t_ist/2026-12-25", `{"row":"D0"}`, recAt.Add(time.Millisecond), false)
		mm := stageClockYAMLMM(t, "ist-37b-loc", []*models.Mock{m1, m2}, nil, recAt, now, nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodGet, "/t_ist/2026-12-25")); st != http.StatusOK || b != `{"row":"D-1"}` {
			t.Fatalf("loc call 1: got %d %q, want 200 D-1", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodGet, "/t_ist/2026-12-26")); st != http.StatusOK || b != `{"row":"D0"}` {
			t.Fatalf("loc call 2: got %d %q, want 200 D0", st, b)
		}
		// UTC-day app: recorded [2026-12-25, 2026-12-24], asks [2026-12-25, 2026-12-24].
		m3 := makeClockMock("ist-u1", http.MethodGet, "/t_ist_u/2026-12-25", `{"row":"D0"}`, recAt, false)
		m4 := makeClockMock("ist-u2", http.MethodGet, "/t_ist_u/2026-12-24", `{"row":"D-1"}`, recAt.Add(time.Millisecond), false)
		mmU := stageClockYAMLMM(t, "ist-37b-utc", []*models.Mock{m3, m4}, nil, recAt, now, nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmU, makeClockRawReq(http.MethodGet, "/t_ist_u/2026-12-25")); st != http.StatusOK || b != `{"row":"D0"}` {
			t.Fatalf("utc call 1: got %d %q, want 200 D0", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmU, makeClockRawReq(http.MethodGet, "/t_ist_u/2026-12-24")); st != http.StatusOK || b != `{"row":"D-1"}` {
			t.Fatalf("utc call 2: got %d %q, want 200 D-1", st, b)
		}
	})

	// Repeated outside/worker dated write with keploy.yml body noise on seq
	// must still serve the remaining same-day noise-matched recording (w2)
	// while refusing a different-day recording.
	t.Run("outside_dated_write_repeat_preserves_marked_same_day_fit", func(t *testing.T) {
		recAt := time.Date(2026, 12, 25, 18, 9, 1, 0, nyLoc)
		now := time.Date(2026, 12, 25, 19, 25, 15, 0, nyLoc)
		h := httpint.New(zap.NewNop())
		w1 := makeDynHTTPMock("w-marked-1", http.MethodPut, "127.0.0.1:19090", "/t_sync/2026-12-25", "application/json", `{"date":"2026-12-25","seq":1}`, `{"served":"w1"}`, recAt)
		w2 := makeDynHTTPMock("w-marked-2", http.MethodPut, "127.0.0.1:19090", "/t_sync/2026-12-25", "application/json", `{"date":"2026-12-25","seq":2}`, `{"served":"w2"}`, recAt.Add(time.Millisecond))
		w2.Spec.ReqBodyNoise = map[string][]string{"body.seq": {}}
		mm := stageClockYAMLMM(t, "ny-marked-writeout", nil, []*models.Mock{w1, w2}, recAt, now, nil)
		raw := makeRawReq(http.MethodPut, "127.0.0.1:19090", "/t_sync/2026-12-25", "application/json", `{"date":"2026-12-25","seq":1}`, nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, raw); st != http.StatusOK || b != `{"served":"w1"}` {
			t.Fatalf("call 1: got %d %q, want 200 w1", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, raw); st != http.StatusOK || b != `{"served":"w2"}` {
			t.Fatalf("call 2 (marked same-day w2): got %d %q, want 200 w2", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, raw); st != http.StatusBadGateway {
			t.Fatalf("call 3 (exhausted): got %d %q, want 502 refused", st, b)
		}
	})

	// Year-month (YYYY-MM) replayed a month later across query, JSON body, and
	// path segments, both inside and outside a test, for reads and writes.
	t.Run("year_month_one_month_later_inside_and_outside", func(t *testing.T) {
		recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		now := time.Date(2027, 1, 25, 10, 0, 0, 0, time.UTC)

		type ymCase struct {
			name    string
			outside bool
			method  string
			place   string // "query", "body", "path"
			recOrdr [2]string
			recResp [2]string
			askOrdr [2]string
			want    [2]string
		}
		cases := []ymCase{
			{"query_tm_same_read_in", false, http.MethodGet, "query", [2]string{"2026-12", "2026-11"}, [2]string{`{"m":"n0"}`, `{"m":"n-1"}`}, [2]string{"2027-01", "2026-12"}, [2]string{`{"m":"n0"}`, `{"m":"n-1"}`}},
			{"query_tm_same_read_out", true, http.MethodGet, "query", [2]string{"2026-12", "2026-11"}, [2]string{`{"m":"n0"}`, `{"m":"n-1"}`}, [2]string{"2027-01", "2026-12"}, [2]string{`{"m":"n0"}`, `{"m":"n-1"}`}},
			{"query_mt_same_read_in", false, http.MethodGet, "query", [2]string{"2026-11", "2026-12"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}, [2]string{"2026-12", "2027-01"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}},
			{"query_mt_same_read_out", true, http.MethodGet, "query", [2]string{"2026-11", "2026-12"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}, [2]string{"2026-12", "2027-01"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}},
			{"query_mt_rev_read_in", false, http.MethodGet, "query", [2]string{"2026-11", "2026-12"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}, [2]string{"2027-01", "2026-12"}, [2]string{`{"m":"n0"}`, `{"m":"n-1"}`}},
			{"body_tm_same_write_in", false, http.MethodPost, "body", [2]string{"2026-12", "2026-11"}, [2]string{`{"m":"n0"}`, `{"m":"n-1"}`}, [2]string{"2027-01", "2026-12"}, [2]string{`{"m":"n0"}`, `{"m":"n-1"}`}},
			{"body_tm_same_write_out", true, http.MethodPost, "body", [2]string{"2026-12", "2026-11"}, [2]string{`{"m":"n0"}`, `{"m":"n-1"}`}, [2]string{"2027-01", "2026-12"}, [2]string{`{"m":"n0"}`, `{"m":"n-1"}`}},
			{"body_mt_same_write_in", false, http.MethodPost, "body", [2]string{"2026-11", "2026-12"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}, [2]string{"2026-12", "2027-01"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}},
			{"body_mt_same_write_out", true, http.MethodPost, "body", [2]string{"2026-11", "2026-12"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}, [2]string{"2026-12", "2027-01"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}},
			{"body_mt_rev_write_in", false, http.MethodPost, "body", [2]string{"2026-11", "2026-12"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}, [2]string{"2027-01", "2026-12"}, [2]string{`{"m":"n0"}`, `{"m":"n-1"}`}},
			{"path_tm_same_read_out", true, http.MethodGet, "path", [2]string{"2026-12", "2026-11"}, [2]string{`{"m":"n0"}`, `{"m":"n-1"}`}, [2]string{"2027-01", "2026-12"}, [2]string{`{"m":"n0"}`, `{"m":"n-1"}`}},
			{"path_tm_same_write_out", true, http.MethodPost, "path", [2]string{"2026-12", "2026-11"}, [2]string{`{"m":"n0"}`, `{"m":"n-1"}`}, [2]string{"2027-01", "2026-12"}, [2]string{`{"m":"n0"}`, `{"m":"n-1"}`}},
			{"path_mt_same_read_in", false, http.MethodGet, "path", [2]string{"2026-11", "2026-12"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}, [2]string{"2026-12", "2027-01"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}},
			{"path_mt_same_write_in", false, http.MethodPost, "path", [2]string{"2026-11", "2026-12"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}, [2]string{"2026-12", "2027-01"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}},
			{"path_mt_same_read_out", true, http.MethodGet, "path", [2]string{"2026-11", "2026-12"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}, [2]string{"2026-12", "2027-01"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}},
			{"path_mt_same_write_out", true, http.MethodPost, "path", [2]string{"2026-11", "2026-12"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}, [2]string{"2026-12", "2027-01"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}},
			{"path_mt_rev_read_in", false, http.MethodGet, "path", [2]string{"2026-11", "2026-12"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}, [2]string{"2027-01", "2026-12"}, [2]string{`{"m":"n0"}`, `{"m":"n-1"}`}},
			{"path_mt_rev_write_in", false, http.MethodPost, "path", [2]string{"2026-11", "2026-12"}, [2]string{`{"m":"n-1"}`, `{"m":"n0"}`}, [2]string{"2027-01", "2026-12"}, [2]string{`{"m":"n0"}`, `{"m":"n-1"}`}},
		}
		makeYMMock := func(name, method, place, ym, resp string, ts time.Time, outside bool) *models.Mock {
			var m *models.Mock
			switch place {
			case "query":
				m = makeClockMock(name, method, "/t_ym?ym="+ym, resp, ts, outside)
			case "path":
				m = makeClockMock(name, method, "/t_ym/"+ym, resp, ts, outside)
			default:
				m = makeDynHTTPMock(name, method, "127.0.0.1:19090", "/t_ym", "application/json", fmt.Sprintf(`{"ym":%q}`, ym), resp, ts)
				if !outside {
					m.TestModeInfo.IsFiltered = true
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.Consume = models.ConsumeCursorSaturate
					m.TestModeInfo.LifetimeDerived = true
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
				}
			}
			return m
		}
		makeYMReq := func(method, place, ym string) []byte {
			switch place {
			case "query":
				return makeClockRawReq(method, "/t_ym?ym="+ym)
			case "path":
				return makeClockRawReq(method, "/t_ym/"+ym)
			default:
				return makeRawReq(method, "127.0.0.1:19090", "/t_ym", "application/json", fmt.Sprintf(`{"ym":%q}`, ym), nil)
			}
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := httpint.New(zap.NewNop())
				m0 := makeYMMock("ym-0", tc.method, tc.place, tc.recOrdr[0], tc.recResp[0], recAt, tc.outside)
				m1 := makeYMMock("ym-1", tc.method, tc.place, tc.recOrdr[1], tc.recResp[1], recAt.Add(time.Millisecond), tc.outside)
				var ownMocks, outMocks []*models.Mock
				if tc.outside {
					outMocks = []*models.Mock{m0, m1}
				} else {
					ownMocks = []*models.Mock{m0, m1}
				}
				mm := stageClockYAMLMM(t, tc.name, ownMocks, outMocks, recAt, now, nil)
				for i := 0; i < 2; i++ {
					if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeYMReq(tc.method, tc.place, tc.askOrdr[i])); st != http.StatusOK || b != tc.want[i] {
						t.Fatalf("call %d (%s): got %d %q, want 200 %s", i, tc.askOrdr[i], st, b, tc.want[i])
					}
				}
			})
		}

		// Guard: inbound year-month keeps equal recording (including normalized
		// forms like 2026-12% and 2026/12); far fixed year-month keeps equal.
		t.Run("inbound_and_far_fixed_year_month_keep_equal", func(t *testing.T) {
			h := httpint.New(zap.NewNop())
			m0 := makeYMMock("ym-in-0", http.MethodGet, "query", "2026-11", `{"m":"n-1"}`, recAt, false)
			m1 := makeYMMock("ym-in-1", http.MethodGet, "query", "2026-12", `{"m":"n0"}`, recAt.Add(time.Millisecond), false)
			inboundYM := &models.TestRequest{
				Test: "ym-inbound",
				Parts: []models.TestRequestPart{
					{
						Name:     "url",
						Recorded: "http://app.local/inbound?ym=2026-12",
						Sent:     "http://app.local/inbound?ym=2026-12",
					},
				},
			}
			mm := stageClockYAMLMM(t, "ym-inbound", []*models.Mock{m0, m1}, nil, recAt, now, inboundYM)
			if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeYMReq(http.MethodGet, "query", "2026-12")); st != http.StatusOK || b != `{"m":"n0"}` {
				t.Fatalf("inbound 2026-12 must keep equal n0, got %d %q", st, b)
			}
			s0 := makeYMMock("ym-sl-0", http.MethodGet, "query", "2026/11", `{"m":"n-1"}`, recAt, false)
			s1 := makeYMMock("ym-sl-1", http.MethodGet, "query", "2026/12", `{"m":"n0"}`, recAt.Add(time.Millisecond), false)
			mmSl := stageClockYAMLMM(t, "ym-inbound-slash", []*models.Mock{s0, s1}, nil, recAt, now, inboundYM)
			if st, b, _ := sendDynamicRawHTTP(t, h, mmSl, makeYMReq(http.MethodGet, "query", "2026/12")); st != http.StatusOK || b != `{"m":"n0"}` {
				t.Fatalf("inbound 2026-12 must also protect 2026/12, got %d %q", st, b)
			}
			f0 := makeYMMock("ym-far-0", http.MethodGet, "query", "2023-11", `{"m":"f0"}`, recAt, false)
			f1 := makeYMMock("ym-far-1", http.MethodGet, "query", "2023-12", `{"m":"f1"}`, recAt.Add(time.Millisecond), false)
			mmFar := stageClockYAMLMM(t, "ym-far", []*models.Mock{f0, f1}, nil, recAt, now, nil)
			if st, b, _ := sendDynamicRawHTTP(t, h, mmFar, makeYMReq(http.MethodGet, "query", "2023-12")); st != http.StatusOK || b != `{"m":"f1"}` {
				t.Fatalf("far fixed 2023-12 must keep equal f1, got %d %q", st, b)
			}
		})

		// Requests carrying BOTH a fresh app-minted UUID AND a calendar
		// year-month (mt_same_id_read_in in query and multi-segment path):
		// year-month must be indexed as a date leaf so equal-leaf tie-breaking
		// never lets later n0 jump ahead of earlier n-1.
		t.Run("mt_same_with_new_id_query_and_path", func(t *testing.T) {
			h := httpint.New(zap.NewNop())
			q0 := makeClockMock("ym-qid-0", http.MethodGet, "/t_ymid?id=11111111-1111-4111-8111-111111111111&ym=2026-11", `{"m":"n-1"}`, recAt, false)
			q1 := makeClockMock("ym-qid-1", http.MethodGet, "/t_ymid?id=22222222-2222-4222-8222-222222222222&ym=2026-12", `{"m":"n0"}`, recAt.Add(time.Millisecond), false)
			mmQ := stageClockYAMLMM(t, "ym-qid", []*models.Mock{q0, q1}, nil, recAt, now, nil)
			if st, b, _ := sendDynamicRawHTTP(t, h, mmQ, makeClockRawReq(http.MethodGet, "/t_ymid?id=33333333-3333-4333-8333-333333333333&ym=2026-12")); st != http.StatusOK || b != `{"m":"n-1"}` {
				t.Fatalf("query mt_same_id call 1: got %d %q, want 200 n-1", st, b)
			}
			if st, b, _ := sendDynamicRawHTTP(t, h, mmQ, makeClockRawReq(http.MethodGet, "/t_ymid?id=44444444-4444-4444-8444-444444444444&ym=2027-01")); st != http.StatusOK || b != `{"m":"n0"}` {
				t.Fatalf("query mt_same_id call 2: got %d %q, want 200 n0", st, b)
			}

			p0 := makeClockMock("ym-pid-0", http.MethodGet, "/orders/11111111-1111-4111-8111-111111111111/2026-11", `{"m":"n-1"}`, recAt, false)
			p1 := makeClockMock("ym-pid-1", http.MethodGet, "/orders/22222222-2222-4222-8222-222222222222/2026-12", `{"m":"n0"}`, recAt.Add(time.Millisecond), false)
			mmP := stageClockYAMLMM(t, "ym-pid", []*models.Mock{p0, p1}, nil, recAt, now, nil)
			if st, b, _ := sendDynamicRawHTTP(t, h, mmP, makeClockRawReq(http.MethodGet, "/orders/33333333-3333-4333-8333-333333333333/2026-12")); st != http.StatusOK || b != `{"m":"n-1"}` {
				t.Fatalf("path mt_same_id call 1: got %d %q, want 200 n-1", st, b)
			}
			if st, b, _ := sendDynamicRawHTTP(t, h, mmP, makeClockRawReq(http.MethodGet, "/orders/44444444-4444-4444-8444-444444444444/2027-01")); st != http.StatusOK || b != `{"m":"n0"}` {
				t.Fatalf("path mt_same_id call 2: got %d %q, want 200 n0", st, b)
			}
		})
	})
}
