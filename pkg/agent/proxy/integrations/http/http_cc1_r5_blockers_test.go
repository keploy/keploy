package http_test

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestHTTP_CC1_R5_B1_OpenDataWrite_PlainWordGuestPast64Served proves that an
// open-test data-bearing write whose ID column holds a plain word ("guest")
// recorded past the 64-look window (alongside UUIDs, with or without marked
// recordings) is served rather than refused by openDataWriteNoMatch.
func TestHTTP_CC1_R5_B1_OpenDataWrite_PlainWordGuestPast64Served(t *testing.T) {
	base := time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)
	liveMoved := time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC)
	const (
		recDay    = "2026-07-07"
		liveDay   = "2026-12-29"
		numPauses = 5
		poolSize  = 300
		guestSeq  = 150
		urlWrite  = "http://127.0.0.1:8097/api/b1/orders"
	)
	mkUUID := func(n int) string {
		return fmt.Sprintf("b1000001-0000-4000-8000-%012x", n)
	}
	pauseTS := func(p, j int) time.Time {
		return base.Add(time.Duration(p*60+1)*time.Second + time.Duration(j)*50*time.Millisecond)
	}
	mkBody := func(cust, day string) string {
		return fmt.Sprintf(`{"customer":%q,"day":%q}`, cust, day)
	}

	for _, withMarked := range []bool{false, true} {
		name := "unmarked_only"
		if withMarked {
			name = "with_marked_recordings"
		}
		t.Run(name, func(t *testing.T) {
			perPause := poolSize / numPauses
			out := make([]*models.Mock, 0, poolSize)
			var wantName string
			for p := 1; p <= numPauses; p++ {
				for j := 0; j < perPause; j++ {
					seq := (p-1)*perPause + j + 1
					cust := mkUUID(seq)
					if seq == guestSeq {
						cust = "guest"
					}
					nm := fmt.Sprintf("b1-out-p%d-%03d", p, j)
					if seq == guestSeq {
						wantName = nm
					}
					m := makeR5ProdMock(
						nm, http.MethodPost, urlWrite, "",
						mkBody(cust, recDay),
						fmt.Sprintf(`{"order":"rec-%d","customer":%q}`, seq, cust),
						pauseTS(p, j), false,
					)
					if withMarked && seq >= 2 && seq <= 11 {
						m.Spec.ReqBodyNoise = map[string][]string{"body.day": {}}
					}
					out = append(out, m)
				}
			}

			db, _ := buildAuditCountedEnv(t, base, liveMoved, numPauses, out, nil, 4, true)
			h := httpparser.New(zap.NewNop())

			code, mk, rb := sendR5HTTP(t, h, db, http.MethodPost, urlWrite, "", mkBody("guest", liveDay))
			if code != http.StatusOK || mk != wantName {
				t.Fatalf("%s: guest write past 64 got code=%d mock=%q body=%q, want 200 %q", name, code, mk, rb, wantName)
			}
		})
	}
}

// TestHTTP_CC1_R5_B2_ConcurrentWrites_DifferentRecordedIDsOnMarkedNotRefused
// proves that concurrent writes carrying distinct recorded IDs known only on
// marked recordings (70 marked + 230 unmarked) never collapse to one liveKey
// and all 20 callers receive their own recording in both open and gap states.
func TestHTTP_CC1_R5_B2_ConcurrentWrites_DifferentRecordedIDsOnMarkedNotRefused(t *testing.T) {
	base := time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)
	liveMoved := time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC)
	const (
		recDay      = "2026-07-07"
		liveDay     = "2026-12-29"
		numPauses   = 5
		poolSize    = 300
		markedCount = 70
		callers     = 20
		urlWrite    = "http://127.0.0.1:8097/api/b2/relay"
	)
	mkUUID := func(n int) string {
		return fmt.Sprintf("b2000001-0000-4000-8000-%012x", n)
	}
	pauseTS := func(p, j int) time.Time {
		return base.Add(time.Duration(p*60+1)*time.Second + time.Duration(j)*50*time.Millisecond)
	}
	mkBody := func(oid, day string) string {
		return fmt.Sprintf(`{"order_id":%q,"day":%q}`, oid, day)
	}

	for _, openTest := range []bool{true, false} {
		mode := "gap"
		if openTest {
			mode = "open"
		}
		t.Run(mode, func(t *testing.T) {
			perPause := poolSize / numPauses
			out := make([]*models.Mock, 0, poolSize)
			wantBySeq := make(map[int]string, callers)
			for p := 1; p <= numPauses; p++ {
				for j := 0; j < perPause; j++ {
					seq := (p-1)*perPause + j + 1
					oid := mkUUID(seq)
					nm := fmt.Sprintf("b2-out-%03d", seq)
					// Echo the order_id so both openDataWriteNoMatch (open) and
					// echoOnlyUndecided (gap) are exercised.
					resp := fmt.Sprintf(`{"echo":%q,"seq":%d}`, oid, seq)
					m := makeR5ProdMock(nm, http.MethodPost, urlWrite, "", mkBody(oid, recDay), resp, pauseTS(p, j), false)
					if seq <= markedCount {
						m.Spec.ReqBodyNoise = map[string][]string{"body.day": {}}
					}
					if seq <= callers {
						wantBySeq[seq] = nm
					}
					out = append(out, m)
				}
			}

			db, _ := buildAuditCountedEnv(t, base, liveMoved, numPauses, out, nil, 4, openTest)
			h := httpparser.New(zap.NewNop())

			// Warm up the index with one unrecorded call so all 20 callers race
			// straight into the batched fallback wave.
			_, _, _ = sendR5HTTP(t, h, db, http.MethodPost, urlWrite, "", mkBody(mkUUID(999000), liveDay))

			start := make(chan struct{})
			type res struct {
				seq  int
				code int
				mock string
				body string
			}
			results := make([]res, callers)
			var wg sync.WaitGroup
			for i := 0; i < callers; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					seq := idx + 1
					<-start
					c, mk, rb := sendR5HTTP(t, h, db, http.MethodPost, urlWrite, "", mkBody(mkUUID(seq), liveDay))
					results[idx] = res{seq: seq, code: c, mock: mk, body: rb}
				}(i)
			}
			close(start)
			wg.Wait()

			for _, r := range results {
				want := wantBySeq[r.seq]
				if r.code != http.StatusOK || r.mock != want {
					t.Fatalf("%s caller seq=%d got code=%d mock=%q body=%q, want 200 %q", mode, r.seq, r.code, r.mock, r.body, want)
				}
			}
		})
	}
}

// TestHTTP_CC1_R5_B3_MixedWave_OnlyUndecidedLeaderDoesNotStarveUnmarkedRec200
// proves that an onlyUndecided wave leader (shortened stream over marked names
// only) cannot share a wave viewTag with a concurrent caller whose recorded ID
// sits on an unmarked recording past index 64.
func TestHTTP_CC1_R5_B3_MixedWave_OnlyUndecidedLeaderDoesNotStarveUnmarkedRec200(t *testing.T) {
	base := time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)
	liveMoved := time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC)
	const (
		recDay      = "2026-07-07"
		liveDay     = "2026-12-29"
		numPauses   = 5
		poolSize    = 300
		markedCount = 70
		targetSeq   = 200
		urlWrite    = "http://127.0.0.1:8097/api/b3/relay"
	)
	mkUUID := func(n int) string {
		return fmt.Sprintf("b3000001-0000-4000-8000-%012x", n)
	}
	pauseTS := func(p, j int) time.Time {
		return base.Add(time.Duration(p*60+1)*time.Second + time.Duration(j)*50*time.Millisecond)
	}
	mkBody := func(oid, day string) string {
		return fmt.Sprintf(`{"order_id":%q,"day":%q}`, oid, day)
	}

	for _, usePlainWord := range []bool{false, true} {
		subName := "recorded_uuid_on_unmarked_rec200"
		if usePlainWord {
			subName = "plain_word_on_unmarked_rec200"
		}
		t.Run(subName, func(t *testing.T) {
			perPause := poolSize / numPauses
			out := make([]*models.Mock, 0, poolSize)
			wantTarget := ""
			targetID := mkUUID(targetSeq)
			if usePlainWord {
				targetID = "guest-unmarked-120"
			}
			for p := 1; p <= numPauses; p++ {
				for j := 0; j < perPause; j++ {
					seq := (p-1)*perPause + j + 1
					oid := mkUUID(seq)
					if seq == targetSeq {
						oid = targetID
					}
					nm := fmt.Sprintf("b3-out-%03d", seq)
					if seq == targetSeq {
						wantTarget = nm
					}
					resp := fmt.Sprintf(`{"echo":%q,"seq":%d}`, oid, seq)
					m := makeR5ProdMock(nm, http.MethodPost, urlWrite, "", mkBody(oid, recDay), resp, pauseTS(p, j), false)
					if seq <= markedCount {
						m.Spec.ReqBodyNoise = map[string][]string{"body.day": {}}
					}
					out = append(out, m)
				}
			}

			db, _ := buildAuditCountedEnv(t, base, liveMoved, numPauses, out, nil, 5, true)
			h := httpparser.New(zap.NewNop())

			// Warm up index & undecided cache.
			_, _, _ = sendR5HTTP(t, h, db, http.MethodPost, urlWrite, "", mkBody(mkUUID(999000), liveDay))

			for round := 0; round < 5; round++ {
				start := make(chan struct{})
				var (
					wg         sync.WaitGroup
					targetCode int
					targetMock string
					targetBody string
				)
				const unrecCallers = 16
				for i := 0; i < unrecCallers; i++ {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						<-start
						_, _, _ = sendR5HTTP(t, h, db, http.MethodPost, urlWrite, "", mkBody(mkUUID(800000+round*100+idx), liveDay))
					}(i)
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					targetCode, targetMock, targetBody = sendR5HTTP(t, h, db, http.MethodPost, urlWrite, "", mkBody(targetID, liveDay))
				}()
				close(start)
				wg.Wait()

				if targetCode != http.StatusOK || targetMock != wantTarget {
					t.Fatalf("%s round %d: unmarked rec #%d starved by mixed wave: got code=%d mock=%q body=%q, want 200 %q",
						subName, round, targetSeq, targetCode, targetMock, targetBody, wantTarget)
				}
			}
		})
	}
}
