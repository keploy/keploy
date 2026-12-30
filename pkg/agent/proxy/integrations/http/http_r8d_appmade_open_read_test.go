package http_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTP_R8d_AppMadeOpenRead_B1 verifies open-test app-minted UUID reads on HTTP/1.1:
// When a test is OPEN on a shape with >256 outside recordings (300 outside +
// 1 or 5 own recordings) where the ID at that place is DIFFERENT in EVERY
// recording (app-made UUID, e.g. Hibernate SELECT/GET/POST lookup by
// randomUUID()), and live callers arrive with NEVER-RECORDED UUIDs:
//   - the open test's own recording(s) are served ONCE EACH, in order,
//   - the next call (after own recordings are spent) is REFUSED 502 (0 leaks).
//
// Covers scalar GET (query and path), scalar POST lookup (with and without
// date shift, 1 own and 5 own), array POST lookup, and outer account_id POST
// lookup with non-UUID filters, using field names like "account_id" so any
// name-based guard would be caught.
func TestHTTP_R8d_AppMadeOpenRead_B1(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveMoved := base.Add(24 * time.Hour)
	liveSameDay := base.Add(2 * time.Hour)
	const (
		recDay     = "2026-12-28"
		liveDay    = "2026-12-29"
		numPauses  = 5
		perPause   = 60 // 5 * 60 = 300 outside recordings (>256)
		numOwn     = 5
		numCall200 = 200
	)

	mkUUID := func(prefix string, i int) string {
		return fmt.Sprintf("%s-4444-4444-8444-%012x", prefix, i)
	}
	t4OwnTS := func(j int) time.Time {
		return base.Add(time.Duration(3*60+22)*time.Second + time.Duration(j)*5*time.Millisecond)
	}
	pauseTS := func(p, j int) time.Time {
		return base.Add(time.Duration((p-1)*60+45)*time.Second + time.Duration(j)*2*time.Millisecond)
	}

	assertSeqOwnThenRefuse := func(t *testing.T, label string, nOwn int, send func(callIdx int) (int, string, string)) {
		t.Helper()
		for j := 0; j < nOwn; j++ {
			code, mk, rb := send(j)
			wantBody := fmt.Sprintf(`{"value":"own-%d"}`, j)
			if code != http.StatusOK || rb != wantBody {
				t.Fatalf("[%s] call %d/%d: want 200 %s, got code=%d mk=%q rb=%q",
					label, j+1, nOwn, wantBody, code, mk, rb)
			}
		}
		// Next call after all own recordings are spent must be refused 502.
		code, mk, rb := send(nOwn)
		if code != http.StatusBadGateway {
			t.Fatalf("[%s] call %d (post-own): want 502 refused, got code=%d mk=%q rb=%q",
				label, nOwn+1, code, mk, rb)
		}
		t.Logf("[%s] PASS: %d/%d own served in order, call %d refused 502", label, nOwn, nOwn, nOwn+1)
	}

	assertBurst200OwnThenRefuse := func(t *testing.T, label string, nOwn int, send func(cid int) (int, string, string)) {
		t.Helper()
		var wg sync.WaitGroup
		var mu sync.Mutex
		seenOwn := make(map[string]int, nOwn)
		var refCnt, leakCnt, otherCnt atomic.Int32
		firstBad := make(chan string, 1)
		noteBad := func(msg string) {
			select {
			case firstBad <- msg:
			default:
			}
		}

		start := make(chan struct{})
		t0 := time.Now()
		for i := 0; i < numCall200; i++ {
			wg.Add(1)
			go func(cid int) {
				defer wg.Done()
				<-start
				code, mk, rb := send(cid)
				switch {
				case code == http.StatusBadGateway:
					refCnt.Add(1)
				case code == http.StatusOK && strings.HasPrefix(rb, `{"value":"own-`):
					mu.Lock()
					seenOwn[rb]++
					mu.Unlock()
				case code == http.StatusOK:
					leakCnt.Add(1)
					noteBad(fmt.Sprintf("LEAK cid=%d mk=%q rb=%q", cid, mk, rb))
				default:
					otherCnt.Add(1)
					noteBad(fmt.Sprintf("OTHER cid=%d code=%d mk=%q rb=%q", cid, code, mk, rb))
				}
			}(i)
		}
		close(start)
		wg.Wait()
		wall := time.Since(t0)

		totalOwn := 0
		dupOwn := 0
		for k, cnt := range seenOwn {
			totalOwn += cnt
			if cnt > 1 {
				dupOwn += cnt - 1
				noteBad(fmt.Sprintf("DUP own %s served %dx", k, cnt))
			}
		}
		wantRef := numCall200 - nOwn
		if totalOwn != nOwn || len(seenOwn) != nOwn || dupOwn != 0 ||
			int(refCnt.Load()) != wantRef || leakCnt.Load() != 0 || otherCnt.Load() != 0 {
			detail := ""
			select {
			case detail = <-firstBad:
			default:
			}
			t.Fatalf("[%s] want own=%d (distinct=%d dup=0) ref=%d leak=0 other=0; got own=%d (distinct=%d dup=%d) ref=%d leak=%d other=%d wall=%v detail=%s",
				label, nOwn, nOwn, wantRef, totalOwn, len(seenOwn), dupOwn, refCnt.Load(), leakCnt.Load(), otherCnt.Load(), wall, detail)
		}
		t.Logf("[%s] PASS: own=%d/%d distinct, ref=%d/%d, leak=0, wall=%v", label, len(seenOwn), nOwn, refCnt.Load(), wantRef, wall)
	}

	// 1. Scalar GET query read with account_id (all distinct UUIDs across 300 outside + 5 own).
	t.Run("scalar_get_query_account_id", func(t *testing.T) {
		mkURL := func(uid, day string) string {
			return fmt.Sprintf("http://127.0.0.1:8097/api/accounts?account_id=%s&day=%s", uid, day)
		}
		outside := make([]*models.Mock, 0, numPauses*perPause)
		for p := 1; p <= numPauses; p++ {
			for j := 0; j < perPause; j++ {
				seq := (p-1)*perPause + j + 1
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("getq-out-p%d-%03d", p, j), http.MethodGet,
					mkURL(mkUUID("10000001", seq), recDay), "", "",
					fmt.Sprintf(`{"value":"out-%d"}`, seq),
					pauseTS(p, j), false,
				))
			}
		}
		own := make([]*models.Mock, 0, numOwn)
		for j := 0; j < numOwn; j++ {
			own = append(own, makeR5ProdMock(
				fmt.Sprintf("getq-own-%d", j), http.MethodGet,
				mkURL(mkUUID("20000001", j+1), recDay), "", "",
				fmt.Sprintf(`{"value":"own-%d"}`, j),
				t4OwnTS(j), true,
			))
		}

		// Sequential (in order)
		mm := buildR5MultiPauseEnv(t, base, liveMoved, numPauses, outside, own, 4, true)
		h := httpparser.New(zap.NewNop())
		assertSeqOwnThenRefuse(t, "scalar_get_query_account_id_seq", numOwn, func(i int) (int, string, string) {
			return sendR5HTTP(t, h, mm, http.MethodGet, mkURL(mkUUID("90000001", i+1), liveDay), "", "")
		})

		// 200 concurrent callers
		mm2 := buildR5MultiPauseEnv(t, base, liveMoved, numPauses, outside, own, 4, true)
		h2 := httpparser.New(zap.NewNop())
		assertBurst200OwnThenRefuse(t, "scalar_get_query_account_id_200c", numOwn, func(cid int) (int, string, string) {
			return sendR5HTTP(t, h2, mm2, http.MethodGet, mkURL(mkUUID("91000001", cid+1), liveDay), "", "")
		})
	})

	// 2. Scalar GET path read: GET /api/accounts/<uuid> (no date, same day).
	t.Run("scalar_get_path_account_id", func(t *testing.T) {
		mkURL := func(uid string) string {
			return fmt.Sprintf("http://127.0.0.1:8097/api/accounts/%s", uid)
		}
		outside := make([]*models.Mock, 0, numPauses*perPause)
		for p := 1; p <= numPauses; p++ {
			for j := 0; j < perPause; j++ {
				seq := (p-1)*perPause + j + 1
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("getp-out-p%d-%03d", p, j), http.MethodGet,
					mkURL(mkUUID("10000002", seq)), "", "",
					fmt.Sprintf(`{"value":"out-%d"}`, seq),
					pauseTS(p, j), false,
				))
			}
		}
		own := make([]*models.Mock, 0, numOwn)
		for j := 0; j < numOwn; j++ {
			own = append(own, makeR5ProdMock(
				fmt.Sprintf("getp-own-%d", j), http.MethodGet,
				mkURL(mkUUID("20000002", j+1)), "", "",
				fmt.Sprintf(`{"value":"own-%d"}`, j),
				t4OwnTS(j), true,
			))
		}

		mm := buildR5MultiPauseEnv(t, base, liveSameDay, numPauses, outside, own, 4, true)
		h := httpparser.New(zap.NewNop())
		assertSeqOwnThenRefuse(t, "scalar_get_path_account_id_seq", numOwn, func(i int) (int, string, string) {
			return sendR5HTTP(t, h, mm, http.MethodGet, mkURL(mkUUID("90000002", i+1)), "", "")
		})

		mm2 := buildR5MultiPauseEnv(t, base, liveSameDay, numPauses, outside, own, 4, true)
		h2 := httpparser.New(zap.NewNop())
		assertBurst200OwnThenRefuse(t, "scalar_get_path_account_id_200c", numOwn, func(cid int) (int, string, string) {
			return sendR5HTTP(t, h2, mm2, http.MethodGet, mkURL(mkUUID("91000002", cid+1)), "", "")
		})
	})

	// 3. Scalar POST lookup read with account_id (1 own recording, no date shift - exact Hibernate SELECT shape).
	t.Run("scalar_post_lookup_single_own_account_id", func(t *testing.T) {
		const urlStr = "http://127.0.0.1:8097/api/accounts/lookup"
		mkBody := func(uid string) string {
			return fmt.Sprintf(`{"account_id":%q,"kind":"profile"}`, uid)
		}
		outside := make([]*models.Mock, 0, numPauses*perPause)
		for p := 1; p <= numPauses; p++ {
			for j := 0; j < perPause; j++ {
				seq := (p-1)*perPause + j + 1
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("post1-out-p%d-%03d", p, j), http.MethodPost,
					urlStr, "", mkBody(mkUUID("10000003", seq)),
					fmt.Sprintf(`{"value":"out-%d"}`, seq),
					pauseTS(p, j), false,
				))
			}
		}
		own := []*models.Mock{
			makeR5ProdMock(
				"post1-own-0", http.MethodPost,
				urlStr, "", mkBody(mkUUID("20000003", 1)),
				`{"value":"own-0"}`,
				t4OwnTS(0), true,
			),
		}

		mm := buildR5MultiPauseEnv(t, base, liveSameDay, numPauses, outside, own, 4, true)
		h := httpparser.New(zap.NewNop())
		assertSeqOwnThenRefuse(t, "scalar_post_lookup_single_own_account_id", 1, func(i int) (int, string, string) {
			return sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(mkUUID("90000003", i+1)))
		})
	})

	// 4. Scalar POST lookup read with account_id + moved date (5 own recordings, seq + 200c).
	t.Run("scalar_post_lookup_five_own_account_id", func(t *testing.T) {
		const urlStr = "http://127.0.0.1:8097/api/accounts/lookup"
		mkBody := func(uid, day string) string {
			return fmt.Sprintf(`{"account_id":%q,"day":%q,"kind":"profile"}`, uid, day)
		}
		outside := make([]*models.Mock, 0, numPauses*perPause)
		for p := 1; p <= numPauses; p++ {
			for j := 0; j < perPause; j++ {
				seq := (p-1)*perPause + j + 1
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("post5-out-p%d-%03d", p, j), http.MethodPost,
					urlStr, "", mkBody(mkUUID("10000004", seq), recDay),
					fmt.Sprintf(`{"value":"out-%d"}`, seq),
					pauseTS(p, j), false,
				))
			}
		}
		own := make([]*models.Mock, 0, numOwn)
		for j := 0; j < numOwn; j++ {
			own = append(own, makeR5ProdMock(
				fmt.Sprintf("post5-own-%d", j), http.MethodPost,
				urlStr, "", mkBody(mkUUID("20000004", j+1), recDay),
				fmt.Sprintf(`{"value":"own-%d"}`, j),
				t4OwnTS(j), true,
			))
		}

		mm := buildR5MultiPauseEnv(t, base, liveMoved, numPauses, outside, own, 4, true)
		h := httpparser.New(zap.NewNop())
		assertSeqOwnThenRefuse(t, "scalar_post_lookup_five_own_account_id_seq", numOwn, func(i int) (int, string, string) {
			return sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(mkUUID("90000004", i+1), liveDay))
		})

		mm2 := buildR5MultiPauseEnv(t, base, liveMoved, numPauses, outside, own, 4, true)
		h2 := httpparser.New(zap.NewNop())
		assertBurst200OwnThenRefuse(t, "scalar_post_lookup_five_own_account_id_200c", numOwn, func(cid int) (int, string, string) {
			return sendR5HTTP(t, h2, mm2, http.MethodPost, urlStr, "", mkBody(mkUUID("91000004", cid+1), liveDay))
		})
	})

	// 5. Array POST lookup read with account_ids list (all distinct UUIDs across 300 outside + 5 own).
	t.Run("array_post_lookup_account_ids", func(t *testing.T) {
		const urlStr = "http://127.0.0.1:8097/api/accounts/find"
		mkBody := func(uid, day string) string {
			return fmt.Sprintf(`{"account_ids":[%q],"before":%q,"tag":"accounts"}`, uid, day)
		}
		outside := make([]*models.Mock, 0, numPauses*perPause)
		for p := 1; p <= numPauses; p++ {
			for j := 0; j < perPause; j++ {
				seq := (p-1)*perPause + j + 1
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("arr-out-p%d-%03d", p, j), http.MethodPost,
					urlStr, "", mkBody(mkUUID("10000005", seq), recDay),
					fmt.Sprintf(`{"value":"out-%d"}`, seq),
					pauseTS(p, j), false,
				))
			}
		}
		own := make([]*models.Mock, 0, numOwn)
		for j := 0; j < numOwn; j++ {
			own = append(own, makeR5ProdMock(
				fmt.Sprintf("arr-own-%d", j), http.MethodPost,
				urlStr, "", mkBody(mkUUID("20000005", j+1), recDay),
				fmt.Sprintf(`{"value":"own-%d"}`, j),
				t4OwnTS(j), true,
			))
		}

		mm := buildR5MultiPauseEnv(t, base, liveMoved, numPauses, outside, own, 4, true)
		h := httpparser.New(zap.NewNop())
		assertSeqOwnThenRefuse(t, "array_post_lookup_account_ids_seq", numOwn, func(i int) (int, string, string) {
			return sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(mkUUID("90000005", i+1), liveDay))
		})

		mm2 := buildR5MultiPauseEnv(t, base, liveMoved, numPauses, outside, own, 4, true)
		h2 := httpparser.New(zap.NewNop())
		assertBurst200OwnThenRefuse(t, "array_post_lookup_account_ids_200c", numOwn, func(cid int) (int, string, string) {
			return sendR5HTTP(t, h2, mm2, http.MethodPost, urlStr, "", mkBody(mkUUID("91000005", cid+1), liveDay))
		})
	})

	// 6. Array-bearing POST lookup with outer account_id + request_id + non-UUID filters
	//    (all distinct account_id UUIDs across 300 outside + 5 own).
	t.Run("array_post_outer_account_id_with_filters", func(t *testing.T) {
		const urlStr = "http://127.0.0.1:8097/api/accounts/search"
		mkBody := func(reqID, acctID, day string) string {
			return fmt.Sprintf(
				`{"request_id":%q,"account_id":%q,"filters":[{"field":"created_at","op":"gte","value":%q},{"field":"status","op":"eq","value":"open"}]}`,
				reqID, acctID, day,
			)
		}
		outside := make([]*models.Mock, 0, numPauses*perPause)
		for p := 1; p <= numPauses; p++ {
			for j := 0; j < perPause; j++ {
				seq := (p-1)*perPause + j + 1
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("arrf-out-p%d-%03d", p, j), http.MethodPost,
					urlStr, "", mkBody(mkUUID("10000006", seq), mkUUID("11000006", seq), recDay),
					fmt.Sprintf(`{"value":"out-%d"}`, seq),
					pauseTS(p, j), false,
				))
			}
		}
		own := make([]*models.Mock, 0, numOwn)
		for j := 0; j < numOwn; j++ {
			own = append(own, makeR5ProdMock(
				fmt.Sprintf("arrf-own-%d", j), http.MethodPost,
				urlStr, "", mkBody(mkUUID("20000006", j+1), mkUUID("21000006", j+1), recDay),
				fmt.Sprintf(`{"value":"own-%d"}`, j),
				t4OwnTS(j), true,
			))
		}

		mm := buildR5MultiPauseEnv(t, base, liveMoved, numPauses, outside, own, 4, true)
		h := httpparser.New(zap.NewNop())
		assertSeqOwnThenRefuse(t, "array_post_outer_account_id_with_filters_seq", numOwn, func(i int) (int, string, string) {
			return sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(mkUUID("90000006", i+1), mkUUID("92000006", i+1), liveDay))
		})

		mm2 := buildR5MultiPauseEnv(t, base, liveMoved, numPauses, outside, own, 4, true)
		h2 := httpparser.New(zap.NewNop())
		assertBurst200OwnThenRefuse(t, "array_post_outer_account_id_with_filters_200c", numOwn, func(cid int) (int, string, string) {
			return sendR5HTTP(t, h2, mm2, http.MethodPost, urlStr, "", mkBody(mkUUID("91000006", cid+1), mkUUID("93000006", cid+1), liveDay))
		})
	})
}
