package replayer_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func buildMySQLCase2ItemsJSON(n int) string {
	var b strings.Builder
	b.WriteByte('[')
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"sku":"sku-%02d","qty":%d}`, i, (i%5)+1)
	}
	b.WriteByte(']')
	return b.String()
}

func buildMySQLCase2InListSQL(id, day string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "SELECT val FROM own WHERE made = '%s' AND id IN ('%s'", day, id)
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, ",'fixed-%02d'", i)
	}
	b.WriteString(")")
	return b.String()
}

// TestMySQL_Case2_20ElemList_200Callers_OpenAndGap checks INBOX 17:00 #4:
// 20-element list (IN-list read, JSON-array read, JSON-array write), 300
// background recordings + 5 open-test own recordings, 200 concurrent callers
// with new high-entropy UUIDv4 + today's date, in both open-test and
// between-tests states (M0 and M1).
func TestMySQL_Case2_20ElemList_200Callers_OpenAndGap(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 13, 30, 0, 0, time.UTC)
	liveBase := time.Date(2026, 12, 28, 13, 30, 0, 0, time.UTC)
	items20 := buildMySQLCase2ItemsJSON(20)

	type variant struct {
		name    string
		isWrite bool
		mkSQL   func(id, day string) string
	}
	variants := []variant{
		{
			name:    "read_in_list_20elem",
			isWrite: false,
			mkSQL:   func(id, day string) string { return buildMySQLCase2InListSQL(id, day, 20) },
		},
		{
			name:    "read_json_list_20elem",
			isWrite: false,
			mkSQL: func(id, day string) string {
				return fmt.Sprintf(`SELECT val FROM own WHERE made = '%s' AND payload = '{"id":"%s","items":%s}'`, day, id, items20)
			},
		},
		{
			name:    "write_json_list_20elem",
			isWrite: true,
			mkSQL: func(id, day string) string {
				return fmt.Sprintf(`INSERT INTO events(id, made, items_json) VALUES ('%s', '%s', '%s')`, id, day, items20)
			},
		},
	}

	const bgCount = 300
	const ownCount = 5
	const callers = 200

	for _, v := range variants {
		for _, openTest := range []bool{true, false} {
			state := "gap"
			if openTest {
				state = "open"
			}
			for _, proven := range []string{"", "1"} {
				mode := "M0"
				if proven == "1" {
					mode = "M1"
				}
				sub := fmt.Sprintf("%s_%s_%s_200c", v.name, state, mode)
				t.Run(sub, func(t *testing.T) {
					t.Setenv(provenswitch.Env, proven)
					pool := make([]*models.Mock, 0, bgCount)
					names := make([]string, 0, bgCount)
					for i := 0; i < bgCount; i++ {
						id := fmt.Sprintf("1a2b3c4d-5e6f-4a7b-8c9d-%012x", 0x102030400000+i)
						sql := v.mkSQL(id, "2026-12-27")
						ts := recBase.Add(15*time.Second + time.Duration(i)*time.Millisecond)
						var m *models.Mock
						if v.isWrite {
							m = mkPauseQueryMock(fmt.Sprintf("bg-%03d", i), sql, 0, 1, 0x0002, ts, nil)
							m.Spec.Metadata["type"] = "mocks"
							m.TestModeInfo.SortOrder = int64(i + 1)
						} else {
							m = mkCountedSelectQueryMock(fmt.Sprintf("bg-%03d", i), sql, fmt.Sprintf("bg-val-%03d", i), ts, int64(i+1))
						}
						m.TestModeInfo.Lifetime = models.LifetimeSession
						pool = append(pool, m)
						names = append(names, m.Name)
					}

					own := make([]*models.Mock, 0, ownCount)
					for i := 0; i < ownCount; i++ {
						id := fmt.Sprintf("2b3c4d5e-6f7a-4b8c-9d0e-%012x", 0x203040500000+i)
						sql := v.mkSQL(id, "2026-12-27")
						ts := recBase.Add(30*time.Second + time.Duration(i)*10*time.Millisecond)
						var m *models.Mock
						if v.isWrite {
							m = mkPauseQueryMock(fmt.Sprintf("own-%02d", i), sql, 0, 1, 0x0002, ts, nil)
							m.TestModeInfo.SortOrder = int64(bgCount + i + 1)
						} else {
							m = mkCountedSelectQueryMock(fmt.Sprintf("own-%02d", i), sql, fmt.Sprintf("own-val-%02d", i), ts, int64(bgCount+i+1))
						}
						m.TestModeInfo.Lifetime = models.LifetimePerTest
						m.TestModeInfo.IsFiltered = true
						own = append(own, m)
					}

					t1Anchor := mkAutoLearnQueryMock("t1-anchor", "SELECT 1", 1, recBase.Add(10*time.Second))
					t1Anchor.Spec.Metadata["database"] = "shop"
					t1Anchor.TestModeInfo.Lifetime = models.LifetimePerTest

					all := make([]*models.Mock, 0, 1+len(pool)+len(own))
					all = append(all, t1Anchor)
					all = append(all, pool...)
					all = append(all, own...)

					mm := proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
					mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
						for _, mk := range all {
							m := mk
							if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
								return nil
							}
						}
						return nil
					})
					mm.SetExactMatching(true)
					mm.SetMocksWithWindow(own, all, models.BaseTime, liveBase.Add(time.Hour))
					mm.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "T1", Start: recBase.Add(8 * time.Second), End: recBase.Add(12 * time.Second)},
						{TestCase: "T2", Start: recBase.Add(28 * time.Second), End: recBase.Add(35 * time.Second)},
					})
					mm.SetInboundOrigin(dynamicval.NewKnownSet(), false)
					if openTest {
						mm.ServeExactWorker(names)
						mm.ServeExactTest("T1", []*models.Mock{t1Anchor})
						mm.ServeExactTest("T2", own)
					} else {
						mm.ServeExactPool(models.PoolKeyNone, names)
						mm.ServeExactTest("T1", []*models.Mock{t1Anchor})
						mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
						mm.ServeExactPool("gap1", names)
					}

					var served atomic.Int64
					var wg sync.WaitGroup
					t0 := time.Now()
					for i := 0; i < callers; i++ {
						wg.Add(1)
						go func(idx int) {
							defer wg.Done()
							liveID := fmt.Sprintf("a1b2c3d4-e5f6-4a7b-8c9d-%012x", 0x90a0b0c00000+idx)
							req, dc := mkPauseQueryLive(v.mkSQL(liveID, "2026-12-28"))
							resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
							if err == nil && ok && resp != nil {
								served.Add(1)
							}
						}(i)
					}
					wg.Wait()
					wall := time.Since(t0)
					t.Logf("%s: served=%d/%d wall=%v", sub, served.Load(), callers, wall)
					if openTest && served.Load() < ownCount {
						t.Fatalf("%s: expected >=%d own recordings served, got served=%d (wall=%v)", sub, ownCount, served.Load(), wall)
					}
					if !openTest && !v.isWrite && served.Load() != 0 {
						t.Fatalf("%s: gap read with new UUID must be refused (0 served), got served=%d (wall=%v)", sub, served.Load(), wall)
					}
				})
			}
		}
	}
}
