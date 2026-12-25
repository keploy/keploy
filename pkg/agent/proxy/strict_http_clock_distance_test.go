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
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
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
								// Under Date Rule V3, inside a test call 1 consumes
								// the earlier unserved equal m1 (D0), leaving m2 (D-1)
								// for call 2.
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
								// Under Date Rule V3, outside-test reusable GET
								// serves the earlier unserved equal m1 (D0) on
								// call 1, and on call 2 (liveD0) prefers m1
								// (same clock distance) over m2 (clock mismatch).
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
