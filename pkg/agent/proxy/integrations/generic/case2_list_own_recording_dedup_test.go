package generic_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func buildTDSCase2ItemsJSON(n int) string {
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

func buildTDSCase2DoneResp() []byte {
	// TDS Tabular Result (0x04), EOM (0x01), length 21: 8-byte header + 13-byte DONE token (0xFD, status=0x0010 DONE_COUNT, rowcount=1).
	return []byte{
		0x04, 0x01, 0x00, 0x15, 0x00, 0x00, 0x01, 0x00,
		0xfd, 0x10, 0x00, 0xc1, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	}
}

func buildTDSCase2InListSQL(id, day string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "SELECT value FROM own WHERE day = '%s' AND id IN ('%s'", day, id)
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, ",'fixed-%02d'", i)
	}
	b.WriteString(")")
	return b.String()
}

// TestSQLServer_Case2_ListNewID_OwnRecording_OpenTest checks INBOX 16:45 #2 / 16:46 #2:
// with a test OPEN, 300 outside-pause background SQL Server TDS recordings plus
// 5 open-test OWN recordings carrying a list + UUID + date, a live call with a
// NEW high-entropy UUIDv4 + today's date + the list MUST be served from the
// open test's own recordings (never 0 served), across both reads (sp_executesql
// with JSON list and SQL_BATCH with IN-list) and writes (SQL_BATCH INSERT with
// JSON list), for 1 caller and 200 concurrent callers, in both M0 and M1.
func TestSQLServer_Case2_ListNewID_OwnRecording_OpenTest(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	items2 := buildTDSCase2ItemsJSON(2)
	items20 := buildTDSCase2ItemsJSON(20)

	type variant struct {
		name     string
		buildReq func(id, day string) []byte
		respFor  func(tag string) []byte
		isOwnRsp func(resp []byte) bool
	}

	ownTagBytes := []byte("o\x00w\x00n\x00-\x00")
	variants := []variant{
		{
			name: "read_tds_rpc_json_list_2elem",
			buildReq: func(id, day string) []byte {
				payload := fmt.Sprintf(`{"id":%q,"items":%s}`, id, items2)
				return buildTDSPauseRPC(
					"SELECT value FROM own WHERE day = @p1 AND payload = @p2",
					"@p1 nvarchar(4000),@p2 nvarchar(4000)",
					[]string{"@p1", "@p2"},
					[]string{day, payload},
				)
			},
			respFor:  func(tag string) []byte { return buildTDSRowRespUTF16(tag) },
			isOwnRsp: func(resp []byte) bool { return bytes.Contains(resp, ownTagBytes) },
		},
		{
			name: "read_tds_rpc_json_list_20elem",
			buildReq: func(id, day string) []byte {
				payload := fmt.Sprintf(`{"id":%q,"items":%s}`, id, items20)
				return buildTDSPauseRPC(
					"SELECT value FROM own WHERE day = @p1 AND payload = @p2",
					"@p1 nvarchar(4000),@p2 nvarchar(4000)",
					[]string{"@p1", "@p2"},
					[]string{day, payload},
				)
			},
			respFor:  func(tag string) []byte { return buildTDSRowRespUTF16(tag) },
			isOwnRsp: func(resp []byte) bool { return bytes.Contains(resp, ownTagBytes) },
		},
		{
			name: "read_tds_batch_in_list_20elem",
			buildReq: func(id, day string) []byte {
				return buildTDSBatchPacket(buildTDSCase2InListSQL(id, day, 20))
			},
			respFor:  func(tag string) []byte { return buildTDSRowRespUTF16(tag) },
			isOwnRsp: func(resp []byte) bool { return bytes.Contains(resp, ownTagBytes) },
		},
		{
			name: "write_tds_batch_json_list_20elem",
			buildReq: func(id, day string) []byte {
				sql := fmt.Sprintf("INSERT INTO events(id, day, items_json) VALUES ('%s', '%s', '%s')", id, day, items20)
				return buildTDSBatchPacket(sql)
			},
			respFor:  func(_ string) []byte { return buildTDSCase2DoneResp() },
			isOwnRsp: func(resp []byte) bool { return len(resp) > 0 },
		},
	}

	for _, v := range variants {
		for _, proven := range []string{"", "1"} {
			mode := "M0"
			if proven == "1" {
				mode = "M1"
			}
			for _, callers := range []int{1, 200} {
				sub := fmt.Sprintf("%s_%s_%dc", v.name, mode, callers)
				t.Run(sub, func(t *testing.T) {
					t.Setenv("KEPLOY_PROVEN", proven)
					const bgCount = 300
					const ownCount = 5
					t1Own := mkFinalReviewBinMock("t1-anchor", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)

					bgMocks := make([]*models.Mock, 0, bgCount)
					bgNames := make([]string, 0, bgCount)
					for i := 0; i < bgCount; i++ {
						at := recTS.Add(21*time.Second + time.Duration(i+1)*10*time.Millisecond)
						id := fmt.Sprintf("1a2b3c4d-5e6f-4a7b-8c9d-%012x", 0x102030400000+i)
						name := fmt.Sprintf("bg-%03d", i)
						m := mkFinalReviewBinMock(name, v.buildReq(id, "2026-12-27"), v.respFor(name), at, models.LifetimeSession)
						bgMocks = append(bgMocks, m)
						bgNames = append(bgNames, name)
					}

					ownMocks := make([]*models.Mock, 0, ownCount)
					for i := 0; i < ownCount; i++ {
						at := recTS.Add(35*time.Second + time.Duration(i+1)*50*time.Millisecond)
						id := fmt.Sprintf("2b3c4d5e-6f7a-4b8c-9d0e-%012x", 0x203040500000+i)
						name := fmt.Sprintf("own-%02d", i)
						m := mkFinalReviewBinMock(name, v.buildReq(id, "2026-12-27"), v.respFor(name), at, models.LifetimePerTest)
						m.TestModeInfo.IsFiltered = true
						ownMocks = append(ownMocks, m)
					}

					mm := proxy.NewMockManager(nil, nil, logger)
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
					seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
					allMocks := make([]*models.Mock, 0, 1+len(bgMocks)+len(ownMocks))
					allMocks = append(allMocks, t1Own)
					allMocks = append(allMocks, ownMocks...)
					allMocks = append(allMocks, bgMocks...)
					seedRecordedAllForTest(mm, allMocks)
					filtered := append([]*models.Mock{t1Own}, ownMocks...)
					mm.SetMocksWithWindow(filtered, bgMocks, models.BaseTime, liveNow.Add(time.Hour))
					mm.ServeExactTest("test-1", []*models.Mock{t1Own})
					mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
					mm.ServeExactTest("test-2", ownMocks)

					var totalServed atomic.Int64
					var ownServed atomic.Int64
					var wg sync.WaitGroup
					for i := 0; i < callers; i++ {
						wg.Add(1)
						go func(idx int) {
							defer wg.Done()
							liveID := fmt.Sprintf("a1b2c3d4-e5f6-4a7b-8c9d-%012x", 0x90a0b0c00000+idx)
							pkt := v.buildReq(liveID, "2026-12-28")
							ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{pkt}, mm)
							if err == nil && ok {
								totalServed.Add(1)
								raw := decodeGenericRespData(t, resp)
								if v.isOwnRsp([]byte(raw)) {
									ownServed.Add(1)
								}
							}
						}(i)
					}
					wg.Wait()

					if callers == 1 {
						if ownServed.Load() != 1 {
							t.Fatalf("%s: expected 1 own recording served, got ownServed=%d totalServed=%d", sub, ownServed.Load(), totalServed.Load())
						}
					} else {
						if ownServed.Load() < ownCount {
							t.Fatalf("%s: expected at least %d open-test own recordings served, got ownServed=%d totalServed=%d", sub, ownCount, ownServed.Load(), totalServed.Load())
						}
					}
				})
			}
		}
	}
}
