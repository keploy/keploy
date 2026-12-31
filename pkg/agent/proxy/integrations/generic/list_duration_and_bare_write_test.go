package generic_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestListGuard_MeasuredDurationInList_And_GapBareReceiptWrite verifies:
// - (a) A list read or write where only a measured duration field (e.g.
// duration_ms) inside a JSON array differs is answered (never refused by
// the list guard) for both Generic and SQL Server across small and big
// shapes, while a brand-new UUID inside the same list on a data-bearing
// shape still refuses.
// - (b) A bare-receipt write carrying a brand-new UUID inside a JSON list
// between tests is answered at both 33 and 300 recordings of the shape
// for both Generic and SQL Server (matching baseline bare-receipt
// admission).
func TestListGuard_MeasuredDurationInList_And_GapBareReceiptWrite(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recMon := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveTue := recMon.Add(24 * time.Hour)

	mkUUID := func(tag string, n int) string {
		h := sha256.Sum256([]byte(fmt.Sprintf("listdur-%s-%d", tag, n)))
		h[6] = (h[6] & 0x0f) | 0x40
		h[8] = (h[8] & 0x3f) | 0x80
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
			h[0:4], h[4:6], h[6:8], h[8:10], h[10:16])
	}

	mkGenericRead := func(id string, dur int, day string) []byte {
		return []byte(fmt.Sprintf("FETCH metrics {\"day\":%q,\"items\":[{\"id\":%q,\"duration_ms\":%d}]}\n", day, id, dur))
	}
	mkGenericWrite := func(id string, dur int, day string) []byte {
		return []byte(fmt.Sprintf("WRITE metrics {\"day\":%q,\"items\":[{\"id\":%q,\"duration_ms\":%d}]}\n", day, id, dur))
	}
	mkTDSRead := func(id string, dur int, day string) []byte {
		body := fmt.Sprintf(`{"day":%q,"items":[{"id":%q,"duration_ms":%d}]}`, day, id, dur)
		return buildTDSPauseRPC(
			"SELECT value FROM metrics WHERE payload = @p1",
			"@p1 nvarchar(4000)",
			[]string{"@p1"},
			[]string{body},
		)
	}
	mkTDSWrite := func(id string, dur int, day string) []byte {
		body := fmt.Sprintf(`{"day":%q,"items":[{"id":%q,"duration_ms":%d}]}`, day, id, dur)
		return buildTDSPauseRPC(
			"INSERT INTO metrics(payload) VALUES (@p1)",
			"@p1 nvarchar(4000)",
			[]string{"@p1"},
			[]string{body},
		)
	}

	t.Run("a_measured_duration_in_list_not_refused", func(t *testing.T) {
		for _, proto := range []string{"generic", "mssql"} {
			for _, op := range []string{"read", "write"} {
				for _, openTest := range []bool{false, true} {
					state := "gap"
					if openTest {
						state = "open"
					}
					t.Run(fmt.Sprintf("%s/%s/%s", proto, op, state), func(t *testing.T) {
						mkReq := func(id string, dur int, day string) []byte {
							switch {
							case proto == "generic" && op == "read":
								return mkGenericRead(id, dur, day)
							case proto == "generic" && op == "write":
								return mkGenericWrite(id, dur, day)
							case proto == "mssql" && op == "read":
								return mkTDSRead(id, dur, day)
							default:
								return mkTDSWrite(id, dur, day)
							}
						}
						const poolN = 33
						pool := make([]*models.Mock, 0, poolN)
						targetID := mkUUID("dur-"+proto+"-"+op, 17)
						for i := 0; i < poolN; i++ {
							id := mkUUID("dur-"+proto+"-"+op, i)
							resp := fmt.Sprintf("ans-%s-%s-%02d", proto, op, i)
							pool = append(pool, mkFinalReviewBinMock(
								fmt.Sprintf("dur-%02d", i),
								mkReq(id, 10+i, "2026-12-28"),
								[]byte(resp),
								recMon.Add(21*time.Second+time.Duration(i)*10*time.Millisecond),
								models.LifetimeSession,
							))
						}
						mm := setupGenericBareReceiptEnv(t, recMon, liveTue, pool, openTest)

						// Only duration_ms inside the list (plus calendar day) differs -> MUST answer ans-*-17.
						liveOK := mkReq(targetID, 987, "2026-12-29")
						ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveOK}, mm)
						want := fmt.Sprintf("ans-%s-%s-17", proto, op)
						if err != nil || !ok || decodeGenericRespData(t, resp) != want {
							t.Fatalf("%s/%s/%s duration_ms diff in list MUST answer %q, got ok=%v resp=%q err=%v",
								proto, op, state, want, ok, decodeGenericRespData(t, resp), err)
						}

						// Control: brand-new UUID inside the list on a distinct data-bearing shape MUST refuse.
						liveBad := mkReq(mkUUID("dur-brandnew", 999), 987, "2026-12-29")
						okBad, respBad, errBad := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveBad}, mm)
						if errBad != nil || okBad {
							t.Fatalf("%s/%s/%s brand-new UUID in list MUST refuse, got ok=%v resp=%q err=%v",
								proto, op, state, okBad, decodeGenericRespData(t, respBad), errBad)
						}
					})
				}
			}
		}
	})

	t.Run("b_gap_bare_receipt_new_uuid_in_list_write_33_and_300", func(t *testing.T) {
		tdsBareResp := []byte{0x04, 0x01, 0x00, 0x15, 0x00, 0x33, 0x01, 0x00, 0xFD, 0x10, 0x00, 0xC3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
		for _, proto := range []string{"generic", "mssql"} {
			for _, poolN := range []int{33, 300} {
				t.Run(fmt.Sprintf("%s/n=%d", proto, poolN), func(t *testing.T) {
					pool := make([]*models.Mock, 0, poolN)
					for i := 0; i < poolN; i++ {
						id := mkUUID(fmt.Sprintf("bare-%s-%d", proto, poolN), i)
						var req, resp []byte
						if proto == "generic" {
							req = mkGenericWrite(id, 15, "2026-12-28")
							resp = []byte("OK\n")
						} else {
							req = mkTDSWrite(id, 15, "2026-12-28")
							resp = tdsBareResp
						}
						pool = append(pool, mkFinalReviewBinMock(
							fmt.Sprintf("bare-%03d", i),
							req,
							resp,
							recMon.Add(21*time.Second+time.Duration(i)*time.Millisecond),
							models.LifetimeSession,
						))
					}
					mm := setupGenericBareReceiptEnv(t, recMon, liveTue, pool, false)
					var live []byte
					if proto == "generic" {
						live = mkGenericWrite(mkUUID("bare-live-new", poolN), 42, "2026-12-29")
					} else {
						live = mkTDSWrite(mkUUID("bare-live-new", poolN), 42, "2026-12-29")
					}
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
					if err != nil || !ok || len(resp) == 0 {
						t.Fatalf("%s n=%d gap bare-receipt write with new UUID in list MUST answer, got ok=%v len=%d err=%v",
							proto, poolN, ok, len(resp), err)
					}
				})
			}
		}
	})
}
