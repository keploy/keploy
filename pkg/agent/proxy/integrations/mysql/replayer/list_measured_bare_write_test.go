package replayer_test

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func setupMySQLMeasuredListMockManager(
	t *testing.T,
	mocks []*models.Mock,
	openTest bool,
	ownInOpenTest bool,
	useDisk bool,
	t0, liveNow time.Time,
) *proxy.MockManager {
	t.Helper()
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "T2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SeedRecordedWindows(windows)
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)

	workerNames := make([]string, 0, len(mocks))
	for _, m := range mocks {
		if m.Spec.Metadata == nil {
			m.Spec.Metadata = map[string]string{}
		}
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = "c1"
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		workerNames = append(workerNames, m.Name)
	}
	if useDisk {
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for _, m := range mocks {
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add(%s): %v", m.Name, err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()
		pw, err := proxy.NewExactPoolWindow(disk, 64<<10, workerNames, false, t0, zap.NewNop())
		if err != nil {
			t.Fatalf("NewExactPoolWindow: %v", err)
		}
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
	} else {
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range mocks {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, t0.Add(2*time.Hour))
	}

	mm.ServeExactTest("T1", nil)
	mm.ReleaseExactTest("T1", windows[0].End)
	if openTest {
		mm.ServeExactWorker(workerNames)
		if ownInOpenTest {
			mm.ServeExactTest("T2", mocks)
		} else {
			mm.ServeExactTest("T2", nil)
		}
	} else {
		mm.ServeExactPool("gap1", workerNames)
	}
	return mm
}

func makeBareOKMock(m *models.Mock) {
	if m == nil || len(m.Spec.MySQLResponses) == 0 {
		return
	}
	if okPkt, ok := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); ok && okPkt != nil {
		okPkt.LastInsertID = 0
		okPkt.AffectedRows = 1
		okPkt.Info = ""
	}
}

// TestMySQL_ListMeasuredDurationNotRefused verifies that
// when only a measured number (duration_ms) inside a JSON list differs, the
// real MySQL matcher answers the matching recording across 1/33/300 recordings,
// RAM & disk, gap & open, reads & bare-receipt writes, while still refusing a
// changed non-measured business value inside the list.
func TestMySQL_ListMeasuredDurationNotRefused(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	sqlRead := "SELECT payload FROM mlist_events WHERE body = ? AND made < ?"
	sqlWrite := "INSERT INTO mlist_events (body, made) VALUES (?, ?)"
	recDay := "2026-12-28"
	liveDay := "2026-12-29"

	for _, n := range []int{1, 33, 300} {
		for _, useDisk := range []bool{false, true} {
			for _, openTest := range []bool{false, true} {
				for _, isWrite := range []bool{false, true} {
					for _, withUUID := range []bool{true, false} {
						for _, nextDay := range []bool{false, true} {
							// Skip redundant matrix corners that duplicate coverage while
							// keeping every (n, disk, open, write, uuid) and nextDay covered.
							if nextDay && n == 33 {
								continue
							}
							name := fmt.Sprintf("n%d_disk%v_open%v_w%v_uuid%v_nextDay%v", n, useDisk, openTest, isWrite, withUUID, nextDay)
							t.Run(name, func(t *testing.T) {
								var mocks []*models.Mock
								for i := 1; i <= n; i++ {
									var body string
									if withUUID {
										body = fmt.Sprintf(`{"items":[{"id":"%s","duration_ms":%d},{"id":"%s","duration_ms":%d}]}`, r11UUID(10000+i), 10+i, r11UUID(20000+i), 20+i)
									} else {
										body = fmt.Sprintf(`{"items":[{"step":"s-%d","duration_ms":%d},{"step":"t-%d","duration_ms":%d}]}`, i, 10+i, i, 20+i)
									}
									ts := t0.Add(22*time.Second + time.Duration(i)*time.Millisecond)
									var m *models.Mock
									if isWrite {
										m = mkMySQLExecMock(fmt.Sprintf("a-w-%d", i), sqlWrite, []mysql.Parameter{
											{Type: 0xfd, Value: body},
											{Type: 0xfd, Value: recDay},
										}, 1, ts)
										m.TestModeInfo.SortOrder = int64(i)
										makeBareOKMock(m)
									} else {
										m = mkCountedSelectExecMock(fmt.Sprintf("a-r-%d", i), sqlRead, []mysql.Parameter{
											{Type: 0xfd, Value: body},
											{Type: 0xfd, Value: recDay},
										}, fmt.Sprintf("row-%d", i), ts, int64(i))
									}
									mocks = append(mocks, m)
								}
								mm := setupMySQLMeasuredListMockManager(t, mocks, openTest, false, useDisk, t0, liveNow)
								targetIdx := 1
								if n >= 33 {
									targetIdx = 17
								}
								var liveBody, badBody string
								if withUUID {
									liveBody = fmt.Sprintf(`{"items":[{"id":"%s","duration_ms":999},{"id":"%s","duration_ms":888}]}`, r11UUID(10000+targetIdx), r11UUID(20000+targetIdx))
									badBody = fmt.Sprintf(`{"items":[{"id":"%s","duration_ms":999,"amount":99999},{"id":"%s","duration_ms":888}]}`, r11UUID(10000+targetIdx), r11UUID(20000+targetIdx))
								} else {
									liveBody = fmt.Sprintf(`{"items":[{"step":"s-%d","duration_ms":999},{"step":"t-%d","duration_ms":888}]}`, targetIdx, targetIdx)
									badBody = fmt.Sprintf(`{"items":[{"step":"s-other","duration_ms":999},{"step":"t-%d","duration_ms":888}]}`, targetIdx)
								}
								sqlText := sqlRead
								if isWrite {
									sqlText = sqlWrite
								}
								day := recDay
								if nextDay {
									day = liveDay
								}
								req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
									{Type: 0xfd, Value: liveBody},
									{Type: 0xfd, Value: day},
								})
								dc.Database = "shop"
								resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
								if err != nil || !ok || resp == nil {
									t.Fatalf("want answered when only duration_ms differs: ok=%v err=%v", ok, err)
								}
								if !isWrite {
									wantRow := fmt.Sprintf("row-%d", targetIdx)
									if got := firstRowString(resp); got != wantRow {
										t.Fatalf("wrong row: got %q, want %q", got, wantRow)
									}
								}
								// Negative control: business value changed in the same list must stay refused.
								badReq, badDC := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
									{Type: 0xfd, Value: badBody},
									{Type: 0xfd, Value: day},
								})
								badDC.Database = "shop"
								if badResp, badOK, _, badErr := replayer.MatchForTest(ctx, zap.NewNop(), badReq, mm, badDC); badErr != nil || badOK || badResp != nil {
									t.Fatalf("negative control must refuse non-measured diff: ok=%v err=%v", badOK, badErr)
								}
							})
						}
					}
				}
			}
		}
	}
}

// TestMySQL_BareReceiptListWrite_NewUUID_Gap_33And300 verifies that
// between tests on a bare-receipt write across 33 and 300 recordings (RAM &
// disk, 1 and 200 callers, same-day and next-day):
//   - a brand-new UUID inside a JSON list (obj_array, uuid_array, flat_list)
//     is refused even when recorded UUIDs never repeated,
//   - a brand-new UUID in a top-level non-list JSON object field
//     (single_uuid_obj) with distinct recorded UUIDs stays answered, and
//   - a changed business text/amount is always refused.
func TestMySQL_BareReceiptListWrite_NewUUID_Gap_33And300(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	sqlWrite := "INSERT INTO mlist_events (body, made) VALUES (?, ?)"
	recDay := "2026-12-28"
	liveDay := "2026-12-29"

	shapes := []struct {
		name     string
		inList   bool
		recBody  func(i int) string
		liveBody func(c int) string
		badBody  string
	}{
		{
			name:   "obj_array",
			inList: true,
			recBody: func(i int) string {
				return fmt.Sprintf(`{"items":[{"id":"%s","k":"a"},{"id":"%s","k":"b"}]}`, r11UUID(30000+i), r11UUID(40000+i))
			},
			liveBody: func(c int) string {
				return fmt.Sprintf(`{"items":[{"id":"%s","k":"a"},{"id":"%s","k":"b"}]}`, r11UUID(900000+c), r11UUID(950000+c))
			},
			badBody: fmt.Sprintf(`{"items":[{"id":"%s","k":"WRONG"},{"id":"%s","k":"b"}]}`, r11UUID(990001), r11UUID(990002)),
		},
		{
			name:   "uuid_array",
			inList: true,
			recBody: func(i int) string {
				return fmt.Sprintf(`{"ids":["%s","%s"],"kind":"evt"}`, r11UUID(30000+i), r11UUID(40000+i))
			},
			liveBody: func(c int) string {
				return fmt.Sprintf(`{"ids":["%s","%s"],"kind":"evt"}`, r11UUID(900000+c), r11UUID(950000+c))
			},
			badBody: fmt.Sprintf(`{"ids":["%s","%s"],"kind":"DIFFERENT"}`, r11UUID(990001), r11UUID(990002)),
		},
		{
			name:   "flat_list",
			inList: true,
			recBody: func(i int) string {
				return fmt.Sprintf(`[{"id":"%s","k":"a"},{"id":"%s","k":"b"}]`, r11UUID(30000+i), r11UUID(40000+i))
			},
			liveBody: func(c int) string {
				return fmt.Sprintf(`[{"id":"%s","k":"a"},{"id":"%s","k":"b"}]`, r11UUID(900000+c), r11UUID(950000+c))
			},
			badBody: fmt.Sprintf(`[{"id":"%s","k":"TAMPERED"},{"id":"%s","k":"b"}]`, r11UUID(990001), r11UUID(990002)),
		},
		{
			name:   "single_uuid_obj",
			inList: false,
			recBody: func(i int) string {
				return fmt.Sprintf(`{"id":"%s","kind":"evt"}`, r11UUID(30000+i))
			},
			liveBody: func(c int) string {
				return fmt.Sprintf(`{"id":"%s","kind":"evt"}`, r11UUID(900000+c))
			},
			badBody: fmt.Sprintf(`{"id":"%s","kind":"OTHER"}`, r11UUID(990001)),
		},
	}

	for _, n := range []int{33, 300} {
		for _, useDisk := range []bool{false, true} {
			for _, sh := range shapes {
				for _, sameDay := range []bool{true, false} {
					name := fmt.Sprintf("n%d_disk%v_%s_sameDay%v", n, useDisk, sh.name, sameDay)
					t.Run(name, func(t *testing.T) {
						var mocks []*models.Mock
						for i := 1; i <= n; i++ {
							ts := t0.Add(22*time.Second + time.Duration(i)*time.Millisecond)
							m := mkMySQLExecMock(fmt.Sprintf("b-w-%d", i), sqlWrite, []mysql.Parameter{
								{Type: 0xfd, Value: sh.recBody(i)},
								{Type: 0xfd, Value: recDay},
							}, 1, ts)
							m.TestModeInfo.SortOrder = int64(i)
							makeBareOKMock(m)
							mocks = append(mocks, m)
						}
						mm := setupMySQLMeasuredListMockManager(t, mocks, false, false, useDisk, t0, liveNow)
						day := liveDay
						if sameDay {
							day = recDay
						}

						// 1-caller and 200-caller check (200c on disk+n=300+nextDay).
						callers := 1
						if n == 300 && useDisk && !sameDay && sh.name == "obj_array" {
							callers = 200
						}
						if callers == 1 {
							req, dc := mkMySQLExecLive(1, sqlWrite, []mysql.Parameter{
								{Type: 0xfd, Value: sh.liveBody(0)},
								{Type: 0xfd, Value: day},
							})
							dc.Database = "shop"
							resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
							if err != nil {
								t.Fatalf("bare-receipt write err: %v", err)
							}
							if sh.inList {
								if ok || resp != nil {
									t.Fatalf("want bare-receipt in-list new UUID refused between tests: ok=%v", ok)
								}
							} else if !ok || resp == nil {
								t.Fatalf("want bare-receipt non-list distinct UUID answered between tests: ok=%v", ok)
							}
						} else {
							start := time.Now()
							var wg sync.WaitGroup
							gate := make(chan struct{})
							errs := make([]error, callers)
							oks := make([]bool, callers)
							for c := 0; c < callers; c++ {
								c := c
								wg.Add(1)
								go func() {
									defer wg.Done()
									req, dc := mkMySQLExecLive(1, sqlWrite, []mysql.Parameter{
										{Type: 0xfd, Value: sh.liveBody(c)},
										{Type: 0xfd, Value: day},
									})
									dc.Database = "shop"
									<-gate
									_, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
									oks[c] = ok
									errs[c] = err
								}()
							}
							close(gate)
							wg.Wait()
							if wall := time.Since(start); wall > 3*time.Second {
								t.Fatalf("200c bare-receipt list write too slow: %v", wall)
							}
							for c := 0; c < callers; c++ {
								if errs[c] != nil {
									t.Fatalf("caller %d: err=%v", c, errs[c])
								}
								if sh.inList && oks[c] {
									t.Fatalf("caller %d: in-list new UUID must be refused", c)
								}
								if !sh.inList && !oks[c] {
									t.Fatalf("caller %d: non-list distinct UUID must be answered", c)
								}
							}
						}

						// Negative control: business text changed in the same list must stay refused.
						badReq, badDC := mkMySQLExecLive(1, sqlWrite, []mysql.Parameter{
							{Type: 0xfd, Value: sh.badBody},
							{Type: 0xfd, Value: day},
						})
						badDC.Database = "shop"
						if badResp, badOK, _, badErr := replayer.MatchForTest(ctx, zap.NewNop(), badReq, mm, badDC); badErr != nil || badOK || badResp != nil {
							t.Fatalf("negative control must refuse tampered business field: ok=%v err=%v", badOK, badErr)
						}
					})
				}
			}
		}
	}
}

// TestMySQL_RandomSeedListParity_UUIDAndDuration exercises a fixed-seed
// mix of recorded UUIDs, brand-new UUIDs, varying duration_ms, and tampered
// business fields inside JSON lists across 1/33/300 recordings, RAM & disk,
// gap & open, asserting exact verdicts with zero wrong answers.
func TestMySQL_RandomSeedListParity_UUIDAndDuration(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(20261229))
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	sqlRead := "SELECT payload FROM mlist_rand WHERE body = ? AND made < ?"
	sqlWrite := "INSERT INTO mlist_rand (body, made) VALUES (?, ?)"
	recDay := "2026-12-28"
	liveDay := "2026-12-29"

	for _, n := range []int{1, 33, 300} {
		for _, useDisk := range []bool{false, true} {
			for _, openTest := range []bool{false, true} {
				name := fmt.Sprintf("n%d_disk%v_open%v", n, useDisk, openTest)
				t.Run(name, func(t *testing.T) {
					var readMocks, writeMocks []*models.Mock
					for i := 1; i <= n; i++ {
						u1 := r11UUID(50000 + i)
						u2 := r11UUID(60000 + i)
						dur := 10 + rng.Intn(500)
						body := fmt.Sprintf(`{"items":[{"id":"%s","duration_ms":%d,"tag":"ok"},{"id":"%s","duration_ms":%d,"tag":"ok"}]}`, u1, dur, u2, dur+5)
						ts := t0.Add(22*time.Second + time.Duration(i)*time.Millisecond)
						readMocks = append(readMocks, mkCountedSelectExecMock(fmt.Sprintf("rr-%d", i), sqlRead, []mysql.Parameter{
							{Type: 0xfd, Value: body},
							{Type: 0xfd, Value: recDay},
						}, fmt.Sprintf("rrow-%d", i), ts, int64(i)))
						wm := mkMySQLExecMock(fmt.Sprintf("rw-%d", i), sqlWrite, []mysql.Parameter{
							{Type: 0xfd, Value: body},
							{Type: 0xfd, Value: recDay},
						}, 1, ts)
						wm.TestModeInfo.SortOrder = int64(n + i)
						makeBareOKMock(wm)
						writeMocks = append(writeMocks, wm)
					}
					allMocks := append(append([]*models.Mock(nil), readMocks...), writeMocks...)
					mm := setupMySQLMeasuredListMockManager(t, allMocks, openTest, false, useDisk, t0, liveNow)

					for trial := 0; trial < 12; trial++ {
						idx := 1 + rng.Intn(n)
						u1 := r11UUID(50000 + idx)
						u2 := r11UUID(60000 + idx)
						newDur := 1000 + rng.Intn(5000)
						day := recDay
						if trial%2 == 1 {
							day = liveDay
						}
						switch trial % 4 {
						case 0: // Read, same UUIDs, different duration_ms -> MUST ANSWER exact row
							body := fmt.Sprintf(`{"items":[{"id":"%s","duration_ms":%d,"tag":"ok"},{"id":"%s","duration_ms":%d,"tag":"ok"}]}`, u1, newDur, u2, newDur+7)
							req, dc := mkMySQLExecLive(1, sqlRead, []mysql.Parameter{{Type: 0xfd, Value: body}, {Type: 0xfd, Value: day}})
							dc.Database = "shop"
							resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
							if err != nil || !ok || resp == nil {
								t.Fatalf("trial %d read duration_ms: ok=%v err=%v", trial, ok, err)
							}
							if got, want := firstRowString(resp), fmt.Sprintf("rrow-%d", idx); got != want {
								t.Fatalf("trial %d read duration_ms wrong row: got %q want %q", trial, got, want)
							}
						case 1: // Read, brand-new UUID in list -> MUST REFUSE
							newU := r11UUID(700000 + trial)
							body := fmt.Sprintf(`{"items":[{"id":"%s","duration_ms":%d,"tag":"ok"},{"id":"%s","duration_ms":%d,"tag":"ok"}]}`, u1, newDur, newU, newDur+7)
							req, dc := mkMySQLExecLive(1, sqlRead, []mysql.Parameter{{Type: 0xfd, Value: body}, {Type: 0xfd, Value: day}})
							dc.Database = "shop"
							if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || ok {
								t.Fatalf("trial %d read new UUID must refuse: ok=%v err=%v", trial, ok, err)
							}
						case 2: // Bare write: never-recorded UUID in list -> MUST REFUSE (both states); recorded UUID + new duration_ms -> MUST ANSWER
							newU1 := r11UUID(800000 + trial)
							newU2 := r11UUID(850000 + trial)
							body := fmt.Sprintf(`{"items":[{"id":"%s","duration_ms":%d,"tag":"ok"},{"id":"%s","duration_ms":%d,"tag":"ok"}]}`, newU1, newDur, newU2, newDur+7)
							req, dc := mkMySQLExecLive(1, sqlWrite, []mysql.Parameter{{Type: 0xfd, Value: body}, {Type: 0xfd, Value: day}})
							dc.Database = "shop"
							if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || ok {
								t.Fatalf("trial %d bare write new in-list UUID must refuse: ok=%v err=%v", trial, ok, err)
							}
							recBody := fmt.Sprintf(`{"items":[{"id":"%s","duration_ms":%d,"tag":"ok"},{"id":"%s","duration_ms":%d,"tag":"ok"}]}`, u1, newDur, u2, newDur+7)
							recReq, recDC := mkMySQLExecLive(1, sqlWrite, []mysql.Parameter{{Type: 0xfd, Value: recBody}, {Type: 0xfd, Value: day}})
							recDC.Database = "shop"
							if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), recReq, mm, recDC); err != nil || !ok {
								t.Fatalf("trial %d bare write recorded in-list UUID + new duration_ms must answer: ok=%v err=%v", trial, ok, err)
							}
						case 3: // Bare write, tampered business tag -> MUST REFUSE
							body := fmt.Sprintf(`{"items":[{"id":"%s","duration_ms":%d,"tag":"TAMPERED"},{"id":"%s","duration_ms":%d,"tag":"ok"}]}`, u1, newDur, u2, newDur+7)
							req, dc := mkMySQLExecLive(1, sqlWrite, []mysql.Parameter{{Type: 0xfd, Value: body}, {Type: 0xfd, Value: day}})
							dc.Database = "shop"
							if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || ok {
								t.Fatalf("trial %d tampered write must refuse: ok=%v err=%v", trial, ok, err)
							}
						}
					}
				})
			}
		}
	}
}
