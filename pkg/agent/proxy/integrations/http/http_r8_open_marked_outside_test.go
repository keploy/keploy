package http_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTP_R8_OpenTest_MarkedOutsideAfterOwn_200c verifies that while a test
// is open and 200 concurrent callers arrive with never-recorded IDs alongside
// a noise-marked outside recording:
//   - the open test's 5 own unspent recordings are answered FIRST (once each,
//     0 duplicates),
//   - once the open test's own recordings are spent, the remaining 195 callers
//     all receive the noise-marked outside recording without consuming it
//     (0 refusals, 0 unmarked outside leaks), for reads/lookups AND writes with
//     a bare receipt,
//   - without a noise mark, callers 6..200 are refused 502 (unmarked control).
func TestHTTP_R8_OpenTest_MarkedOutsideAfterOwn_200c(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	const (
		recDay  = "2026-12-28"
		liveDay = "2026-12-29"
		numOwn  = 5
		numCall = 200
	)
	mkUID := func(prefix string, i int) string {
		return fmt.Sprintf("%s-4444-4444-8444-%012x", prefix, i)
	}

	assertOpenBurst := func(t *testing.T, label string,
		send func(cid int) (int, string, string),
		wantMarked int, wantRefused int,
	) {
		t.Helper()
		var wg sync.WaitGroup
		var mu sync.Mutex
		ownCounts := make(map[string]int, numOwn)
		var markedCnt, refCnt, leakCnt, otherCnt atomic.Int32
		firstBad := make(chan string, 1)
		noteBad := func(msg string) {
			select {
			case firstBad <- msg:
			default:
			}
		}

		start := make(chan struct{})
		t0 := time.Now()
		for i := 0; i < numCall; i++ {
			wg.Add(1)
			go func(cid int) {
				defer wg.Done()
				<-start
				code, mk, rb := send(cid)
				if code == http.StatusBadGateway {
					refCnt.Add(1)
					return
				}
				if code != http.StatusOK {
					otherCnt.Add(1)
					noteBad(fmt.Sprintf("cid=%d code=%d mk=%q rb=%q", cid, code, mk, rb))
					return
				}
				switch {
				case strings.HasPrefix(rb, `{"value":"own-`):
					mu.Lock()
					ownCounts[rb]++
					mu.Unlock()
				case rb == `{"value":"marked-startup"}` || rb == `{"value":"marked-p3"}` || rb == `{"ok":true}`:
					if strings.HasPrefix(mk, "own-") {
						mu.Lock()
						ownCounts[mk]++
						mu.Unlock()
					} else if strings.HasPrefix(mk, "marked-") {
						markedCnt.Add(1)
					} else {
						leakCnt.Add(1)
						noteBad(fmt.Sprintf("cid=%d LEAKED unmarked mock mk=%q rb=%q", cid, mk, rb))
					}
				default:
					leakCnt.Add(1)
					noteBad(fmt.Sprintf("cid=%d UNEXPECTED mk=%q rb=%q", cid, mk, rb))
				}
			}(i)
		}
		close(start)
		wg.Wait()
		wall := time.Since(t0)

		totalOwn := 0
		dupOwn := 0
		for k, cnt := range ownCounts {
			totalOwn += cnt
			if cnt > 1 {
				dupOwn += cnt - 1
				noteBad(fmt.Sprintf("DUPLICATE own %s served %dx", k, cnt))
			}
		}
		if totalOwn != numOwn || len(ownCounts) != numOwn || dupOwn > 0 ||
			int(markedCnt.Load()) != wantMarked || int(refCnt.Load()) != wantRefused ||
			leakCnt.Load() > 0 || otherCnt.Load() > 0 {
			detail := ""
			select {
			case detail = <-firstBad:
			default:
			}
			t.Fatalf("[%s] want own=%d (distinct=%d dup=0) marked=%d ref=%d leak=0; got own=%d (distinct=%d dup=%d) marked=%d ref=%d leak=%d other=%d wall=%v detail=%s",
				label, numOwn, numOwn, wantMarked, wantRefused,
				totalOwn, len(ownCounts), dupOwn, markedCnt.Load(), refCnt.Load(), leakCnt.Load(), otherCnt.Load(), wall, detail)
		}
		if !httpTestRaceOn && wall > 3*time.Second {
			t.Fatalf("[%s] too slow: wall=%v > 3s", label, wall)
		}
		t.Logf("[%s] PASS: own=%d marked=%d ref=%d wall=%v", label, len(ownCounts), markedCnt.Load(), refCnt.Load(), wall)
	}

	// 1. Array dated-list lookup POST (body.ids[] marked on startup + pause 3,
	//    300 unmarked outside mocks, 5 open-test own mocks).
	t.Run("array_dated_list_body_ids_marked", func(t *testing.T) {
		const urlStr = "http://127.0.0.1:8097/own/find"
		mkBody := func(uid, day string) string {
			return fmt.Sprintf(`{"ids":[%q],"before":%q,"tag":"orders"}`, uid, day)
		}
		outside := make([]*models.Mock, 0, 302)
		mStart := makeR5ProdMock("marked-startup", http.MethodPost, urlStr, "",
			mkBody(mkUID("19000001", 1), recDay), `{"value":"marked-startup"}`,
			base.Add(5*time.Second), false)
		mStart.Spec.ReqBodyNoise = map[string][]string{"body.ids[]": nil}
		outside = append(outside, mStart)

		for p := 1; p <= 5; p++ {
			pStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
			for j := 0; j < 60; j++ {
				seq := (p-1)*60 + j + 1
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("out-p%d-%03d", p, j), http.MethodPost, urlStr, "",
					mkBody(mkUID("30000001", seq), recDay), fmt.Sprintf(`{"value":"out-%d"}`, seq),
					pStart.Add(time.Duration(j)*2*time.Millisecond), false,
				))
			}
		}
		mP3 := makeR5ProdMock("marked-p3", http.MethodPost, urlStr, "",
			mkBody(mkUID("30003336", 1), recDay), `{"value":"marked-p3"}`,
			base.Add(time.Duration(2*60+46)*time.Second), false)
		mP3.Spec.ReqBodyNoise = map[string][]string{"body.ids[]": nil}
		outside = append(outside, mP3)

		t4Start := base.Add(time.Duration(3*60+22) * time.Second)
		own := make([]*models.Mock, 0, numOwn)
		for j := 0; j < numOwn; j++ {
			own = append(own, makeR5ProdMock(
				fmt.Sprintf("own-%d", j), http.MethodPost, urlStr, "",
				mkBody(mkUID("50000001", j+1), recDay), fmt.Sprintf(`{"value":"own-%d"}`, j),
				t4Start.Add(time.Duration(j)*2*time.Millisecond), true,
			))
		}
		mm := buildR5MultiPauseEnv(t, base, liveNow, 5, outside, own, 4, true)
		h := httpparser.New(zap.NewNop())
		assertOpenBurst(t, "array_dated_list_body_ids_marked", func(cid int) (int, string, string) {
			return sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(mkUID("89000001", cid+1), liveDay))
		}, numCall-numOwn, 0)
	})

	// 2. Plannable GET read (url.query.id marked on startup, 300 outside, 5 own).
	t.Run("plannable_get_query_marked", func(t *testing.T) {
		mkURL := func(uid, day string) string {
			return fmt.Sprintf("http://127.0.0.1:8097/own/item?id=%s&day=%s", uid, day)
		}
		outside := make([]*models.Mock, 0, 301)
		mStart := makeR5ProdMock("marked-startup", http.MethodGet, mkURL(mkUID("19000002", 1), recDay), "", "",
			`{"value":"marked-startup"}`, base.Add(5*time.Second), false)
		mStart.Spec.ReqBodyNoise = map[string][]string{"url.query.id": nil}
		outside = append(outside, mStart)

		for p := 1; p <= 5; p++ {
			pStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
			for j := 0; j < 60; j++ {
				seq := (p-1)*60 + j + 1
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("get-out-p%d-%03d", p, j), http.MethodGet,
					mkURL(mkUID("30000002", seq), recDay), "", "", fmt.Sprintf(`{"value":"out-%d"}`, seq),
					pStart.Add(time.Duration(j)*2*time.Millisecond), false,
				))
			}
		}
		t4Start := base.Add(time.Duration(3*60+22) * time.Second)
		own := make([]*models.Mock, 0, numOwn)
		for j := 0; j < numOwn; j++ {
			own = append(own, makeR5ProdMock(
				fmt.Sprintf("own-%d", j), http.MethodGet,
				mkURL(mkUID("50000002", j+1), recDay), "", "", fmt.Sprintf(`{"value":"own-%d"}`, j),
				t4Start.Add(time.Duration(j)*2*time.Millisecond), true,
			))
		}
		mm := buildR5MultiPauseEnv(t, base, liveNow, 5, outside, own, 4, true)
		h := httpparser.New(zap.NewNop())
		assertOpenBurst(t, "plannable_get_query_marked", func(cid int) (int, string, string) {
			return sendR5HTTP(t, h, mm, http.MethodGet, mkURL(mkUID("89000002", cid+1), liveDay), "", "")
		}, numCall-numOwn, 0)
	})

	// 3. Plannable POST bare-receipt write ({"ok":true}, body.id marked on startup,
	//    300 outside, 5 own).
	t.Run("plannable_post_bare_receipt_marked", func(t *testing.T) {
		const urlStr = "http://127.0.0.1:8097/v1/events"
		mkBody := func(uid, day string) string {
			return fmt.Sprintf(`{"id":%q,"day":%q,"kind":"ping"}`, uid, day)
		}
		outside := make([]*models.Mock, 0, 301)
		mStart := makeR5ProdMock("marked-startup", http.MethodPost, urlStr, "",
			mkBody(mkUID("19000003", 1), recDay), `{"ok":true}`,
			base.Add(5*time.Second), false)
		mStart.Spec.ReqBodyNoise = map[string][]string{"body.id": nil}
		outside = append(outside, mStart)

		for p := 1; p <= 5; p++ {
			pStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
			for j := 0; j < 60; j++ {
				seq := (p-1)*60 + j + 1
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("wr-out-p%d-%03d", p, j), http.MethodPost, urlStr, "",
					mkBody(mkUID("30000003", seq), recDay), `{"ok":true}`,
					pStart.Add(time.Duration(j)*2*time.Millisecond), false,
				))
			}
		}
		t4Start := base.Add(time.Duration(3*60+22) * time.Second)
		own := make([]*models.Mock, 0, numOwn)
		for j := 0; j < numOwn; j++ {
			own = append(own, makeR5ProdMock(
				fmt.Sprintf("own-%d", j), http.MethodPost, urlStr, "",
				mkBody(mkUID("50000003", j+1), recDay), `{"ok":true}`,
				t4Start.Add(time.Duration(j)*2*time.Millisecond), true,
			))
		}
		mm := buildR5MultiPauseEnv(t, base, liveNow, 5, outside, own, 4, true)
		h := httpparser.New(zap.NewNop())
		assertOpenBurst(t, "plannable_post_bare_receipt_marked", func(cid int) (int, string, string) {
			return sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(mkUID("89000003", cid+1), liveDay))
		}, numCall-numOwn, 0)
	})

	// 4. Small non-bucket (<=256 outside) POST lookup with 1 marked startup row.
	t.Run("small_non_bucket_post_marked", func(t *testing.T) {
		const urlStr = "http://127.0.0.1:8097/own/find"
		mkBody := func(uid, day string) string {
			return fmt.Sprintf(`{"ids":[%q],"before":%q,"tag":"small"}`, uid, day)
		}
		outside := make([]*models.Mock, 0, 11)
		mStart := makeR5ProdMock("marked-startup", http.MethodPost, urlStr, "",
			mkBody(mkUID("19000004", 1), recDay), `{"value":"marked-startup"}`,
			base.Add(5*time.Second), false)
		mStart.Spec.ReqBodyNoise = map[string][]string{"body.ids[]": nil}
		outside = append(outside, mStart)
		for j := 0; j < 10; j++ {
			outside = append(outside, makeR5ProdMock(
				fmt.Sprintf("sm-out-%02d", j), http.MethodPost, urlStr, "",
				mkBody(mkUID("30000004", j+1), recDay), fmt.Sprintf(`{"value":"out-%d"}`, j),
				base.Add(45*time.Second+time.Duration(j)*2*time.Millisecond), false,
			))
		}
		t4Start := base.Add(time.Duration(3*60+22) * time.Second)
		own := make([]*models.Mock, 0, numOwn)
		for j := 0; j < numOwn; j++ {
			own = append(own, makeR5ProdMock(
				fmt.Sprintf("own-%d", j), http.MethodPost, urlStr, "",
				mkBody(mkUID("50000004", j+1), recDay), fmt.Sprintf(`{"value":"own-%d"}`, j),
				t4Start.Add(time.Duration(j)*2*time.Millisecond), true,
			))
		}
		mm := buildR5MultiPauseEnv(t, base, liveNow, 5, outside, own, 4, true)
		h := httpparser.New(zap.NewNop())
		assertOpenBurst(t, "small_non_bucket_post_marked", func(cid int) (int, string, string) {
			return sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(mkUID("89000004", cid+1), liveDay))
		}, numCall-numOwn, 0)
	})

	// 5. Unmarked control: 0 marked rows -> 5 distinct own + 195 REFUSED.
	t.Run("unmarked_control_refuses_195", func(t *testing.T) {
		const urlStr = "http://127.0.0.1:8097/own/find"
		mkBody := func(uid, day string) string {
			return fmt.Sprintf(`{"ids":[%q],"before":%q,"tag":"unmarked"}`, uid, day)
		}
		outside := make([]*models.Mock, 0, 300)
		for p := 1; p <= 5; p++ {
			pStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
			for j := 0; j < 60; j++ {
				seq := (p-1)*60 + j + 1
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("unm-p%d-%03d", p, j), http.MethodPost, urlStr, "",
					mkBody(mkUID("30000005", seq), recDay), fmt.Sprintf(`{"value":"out-%d"}`, seq),
					pStart.Add(time.Duration(j)*2*time.Millisecond), false,
				))
			}
		}
		t4Start := base.Add(time.Duration(3*60+22) * time.Second)
		own := make([]*models.Mock, 0, numOwn)
		for j := 0; j < numOwn; j++ {
			own = append(own, makeR5ProdMock(
				fmt.Sprintf("own-%d", j), http.MethodPost, urlStr, "",
				mkBody(mkUID("50000005", j+1), recDay), fmt.Sprintf(`{"value":"own-%d"}`, j),
				t4Start.Add(time.Duration(j)*2*time.Millisecond), true,
			))
		}
		mm := buildR5MultiPauseEnv(t, base, liveNow, 5, outside, own, 4, true)
		h := httpparser.New(zap.NewNop())
		assertOpenBurst(t, "unmarked_control_refuses_195", func(cid int) (int, string, string) {
			return sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(mkUID("89000005", cid+1), liveDay))
		}, 0, numCall-numOwn)
	})

	// 6. Recorded-body preservation (01:41 #1): exact same6000 `many` shape
	//    with real RFC4122 UUIDv4s where every recorded response body carries
	//    "own-" + recorded_uuid. In both open (1x5 and 200x1) and gap states,
	//    and in an unmarked own-row control, every response body MUST match the
	//    recorded body byte-for-byte and NEVER be rewritten to "own-" + live_uuid.
	t.Run("many_echoed_uuid_body_never_rewritten", func(t *testing.T) {
		const urlStr = "http://127.0.0.1:8097/own/find"
		mkBody := func(uid, day string) string {
			return fmt.Sprintf(`{"ids":[%q],"before":%q,"fields":["name","price"]}`, uid, day)
		}
		mkManyEnv := func(t *testing.T, withMarks bool, openTest bool) (integrations.Integrations, integrations.MockMemDb, map[string]bool, map[string]bool) {
			t.Helper()
			outside := make([]*models.Mock, 0, 302)
			markedBodies := make(map[string]bool, 2)
			startUID := "679ca37c-dcf8-4c78-a3e0-fb675dad0b83"
			mStart := makeR5ProdMock("marked-startup", http.MethodPost, urlStr, "",
				mkBody(startUID, recDay), "own-"+startUID,
				base.Add(5*time.Second), false)
			if withMarks {
				mStart.Spec.ReqBodyNoise = map[string][]string{"body.ids[]": nil}
				markedBodies["own-"+startUID] = true
			}
			outside = append(outside, mStart)

			for p := 1; p <= 5; p++ {
				pStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
				for j := 0; j < 60; j++ {
					seq := (p-1)*60 + j + 1
					uid := fmt.Sprintf("3b4e91c2-7a1d-4e85-9b30-2c4d6e8f%04x", seq)
					outside = append(outside, makeR5ProdMock(
						fmt.Sprintf("out-p%d-%03d", p, j), http.MethodPost, urlStr, "",
						mkBody(uid, recDay), "own-"+uid,
						pStart.Add(time.Duration(j)*2*time.Millisecond), false,
					))
				}
			}
			p3UID := "7528bb37-3ef5-4f94-ab17-1560a7c4592a"
			mP3 := makeR5ProdMock("marked-p3", http.MethodPost, urlStr, "",
				mkBody(p3UID, recDay), "own-"+p3UID,
				base.Add(time.Duration(2*60+46)*time.Second), false)
			if withMarks {
				mP3.Spec.ReqBodyNoise = map[string][]string{"body.ids[]": nil}
				markedBodies["own-"+p3UID] = true
			}
			outside = append(outside, mP3)

			t4Start := base.Add(time.Duration(3*60+22) * time.Second)
			own := make([]*models.Mock, 0, numOwn)
			ownBodies := make(map[string]bool, numOwn)
			for j := 0; j < numOwn; j++ {
				uid := fmt.Sprintf("5be46b0c-eb52-41d0-aba2-0af9e88f%04x", j+1)
				ownBodies["own-"+uid] = true
				own = append(own, makeR5ProdMock(
					fmt.Sprintf("own-%d", j), http.MethodPost, urlStr, "",
					mkBody(uid, recDay), "own-"+uid,
					t4Start.Add(time.Duration(j)*2*time.Millisecond), true,
				))
			}
			gapArg := 3
			if openTest {
				gapArg = 4
			}
			mm := buildR5MultiPauseEnv(t, base, liveNow, 5, outside, own, gapArg, openTest)
			return httpparser.New(zap.NewNop()), mm, ownBodies, markedBodies
		}

		// Open test 200x1 with marks: 5 distinct recorded own bodies + 195 recorded marked bodies, 0 rewritten.
		h, mm, ownBodies, markedBodies := mkManyEnv(t, true, true)
		var wg sync.WaitGroup
		var mu sync.Mutex
		seenOwn := make(map[string]int, numOwn)
		var markedCnt, rewrittenCnt, badCnt atomic.Int32
		firstBad := make(chan string, 1)
		start := make(chan struct{})
		for i := 0; i < numCall; i++ {
			wg.Add(1)
			go func(cid int) {
				defer wg.Done()
				<-start
				liveUID := fmt.Sprintf("fe94b605-86be-49b3-a8e2-9c9d32e9%04x", cid+1)
				code, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(liveUID, liveDay))
				got := strings.TrimSpace(rb)
				if code == http.StatusOK && got == "own-"+liveUID {
					rewrittenCnt.Add(1)
					select {
					case firstBad <- fmt.Sprintf("REWRITTEN cid=%d mk=%q got=%q", cid, mk, got):
					default:
					}
					return
				}
				if code == http.StatusOK && ownBodies[got] {
					mu.Lock()
					seenOwn[got]++
					mu.Unlock()
				} else if code == http.StatusOK && markedBodies[got] {
					markedCnt.Add(1)
				} else {
					badCnt.Add(1)
					select {
					case firstBad <- fmt.Sprintf("BAD cid=%d code=%d mk=%q got=%q", cid, code, mk, got):
					default:
					}
				}
			}(i)
		}
		close(start)
		wg.Wait()
		if len(seenOwn) != numOwn || int(markedCnt.Load()) != numCall-numOwn || rewrittenCnt.Load() != 0 || badCnt.Load() != 0 {
			detail := ""
			select {
			case detail = <-firstBad:
			default:
			}
			t.Fatalf("[many open 200x1] want own=%d marked=%d rewritten=0 bad=0; got own=%d marked=%d rewritten=%d bad=%d detail=%s",
				numOwn, numCall-numOwn, len(seenOwn), markedCnt.Load(), rewrittenCnt.Load(), badCnt.Load(), detail)
		}

		// Open test 1x5 with marks: 5 distinct recorded own bodies, 0 rewritten.
		h1, mm1, ownBodies1, _ := mkManyEnv(t, true, true)
		seen1x5 := make(map[string]int, numOwn)
		for i := 0; i < numOwn; i++ {
			liveUID := fmt.Sprintf("be42625b-9ac2-4f0d-ae32-322bfdb2%04x", i+1)
			code, mk, rb := sendR5HTTP(t, h1, mm1, http.MethodPost, urlStr, "", mkBody(liveUID, liveDay))
			got := strings.TrimSpace(rb)
			if code != http.StatusOK || got == "own-"+liveUID || !ownBodies1[got] {
				t.Fatalf("[many open 1x5 call %d] want recorded own body, got code=%d mk=%q body=%q (liveUID=%s)", i, code, mk, got, liveUID)
			}
			seen1x5[got]++
		}
		if len(seen1x5) != numOwn {
			t.Fatalf("[many open 1x5] want %d distinct own bodies, got %d", numOwn, len(seen1x5))
		}

		// Unmarked open test 1x5 control: own rows MUST still return exact recorded bodies, 0 rewritten.
		hU, mmU, ownBodiesU, _ := mkManyEnv(t, false, true)
		for i := 0; i < numOwn; i++ {
			liveUID := fmt.Sprintf("9c893c56-8ac8-4f1b-ae7f-5b3b3002%04x", i+1)
			code, mk, rb := sendR5HTTP(t, hU, mmU, http.MethodPost, urlStr, "", mkBody(liveUID, liveDay))
			got := strings.TrimSpace(rb)
			if code != http.StatusOK || got == "own-"+liveUID || !ownBodiesU[got] {
				t.Fatalf("[unmarked open 1x5 call %d] want recorded own body, got code=%d mk=%q body=%q (liveUID=%s)", i, code, mk, got, liveUID)
			}
		}

		// Gap 1x5 with marks: exact recorded marked body, 0 rewritten.
		hG, mmG, _, markedBodiesG := mkManyEnv(t, true, false)
		for i := 0; i < numOwn; i++ {
			liveUID := fmt.Sprintf("95c1fe27-e132-415f-aa34-ff9f3575%04x", i+1)
			code, mk, rb := sendR5HTTP(t, hG, mmG, http.MethodPost, urlStr, "", mkBody(liveUID, liveDay))
			got := strings.TrimSpace(rb)
			if code != http.StatusOK || got == "own-"+liveUID || !markedBodiesG[got] {
				t.Fatalf("[many gap 1x5 call %d] want recorded marked body, got code=%d mk=%q body=%q (liveUID=%s)", i, code, mk, got, liveUID)
			}
		}
	})
}

// TestHTTP_R8_ListMeasuredNumberAndBareReceiptWrite_33And300 verifies on the
// real HTTP/1.1 matcher path across both small (33, non-bucket) and large
// (300, array-bucket) shapes:
//   - a list call where only a measured timing number (duration_ms) differs is
//     NOT refused by the list guard (both gap and open states),
//   - a bare-receipt write with a new UUID inside a JSON list between tests
//     (gap) is answered cleanly (while changing a static business field inside
//     the list is still refused).
func TestHTTP_R8_ListMeasuredNumberAndBareReceiptWrite_33And300(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	const (
		recDay  = "2026-12-28"
		liveDay = "2026-12-29"
	)
	mkRecUID := func(i int) string {
		return fmt.Sprintf("3b4e91c2-7a1d-4e85-9b30-2c4d6e8f%04x", i)
	}
	mkLiveUID := func(i int) string {
		return fmt.Sprintf("fe94b605-86be-49b3-a8e2-9c9d32e9%04x", i)
	}

	for _, nRecs := range []int{33, 300} {
		for _, openTest := range []bool{false, true} {
			state := "gap"
			gapArg := 2
			if openTest {
				state = "open"
				gapArg = 3
			}
			t.Run(fmt.Sprintf("duration_ms_in_list_%d_%s", nRecs, state), func(t *testing.T) {
				const urlStr = "http://127.0.0.1:8097/v1/spans/query"
				mkBody := func(dur int) string {
					return fmt.Sprintf(`{"service":"checkout","spans":[{"op":"db.query","duration_ms":%d},{"op":"cache.get","duration_ms":%d}]}`, dur, dur+5)
				}
				outside := make([]*models.Mock, 0, nRecs)
				for i := 0; i < nRecs; i++ {
					p := (i % 5) + 1
					pStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
					m := makeR5ProdMock(
						fmt.Sprintf("dur-out-%03d", i), http.MethodPost, urlStr, "",
						mkBody(100+i), `{"ok":true}`,
						pStart.Add(time.Duration(i)*2*time.Millisecond), false,
					)
					delete(m.Spec.HTTPResp.Header, "X-Keploy-Mock-Name")
					outside = append(outside, m)
				}
				mm := buildR5MultiPauseEnv(t, base, liveNow, 5, outside, nil, gapArg, openTest)
				h := httpparser.New(zap.NewNop())
				c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(9876))
				if c != http.StatusOK || rb != `{"ok":true}` {
					t.Fatalf("duration_ms in list (%d %s): want 200 ok, got code=%d mk=%q rb=%q", nRecs, state, c, mk, rb)
				}
			})
		}

		t.Run(fmt.Sprintf("bare_write_new_list_uuid_gap_%d", nRecs), func(t *testing.T) {
			const urlStr = "http://127.0.0.1:8097/v1/events/batch"
			mkBody := func(uid, kind, day string) string {
				return fmt.Sprintf(`{"service":"checkout","events":[{"event_id":%q,"kind":%q,"day":%q}]}`, uid, kind, day)
			}
			outside := make([]*models.Mock, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				p := (i % 5) + 1
				pStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
				m := makeR5ProdMock(
					fmt.Sprintf("bw-out-%03d", i), http.MethodPost, urlStr, "",
					mkBody(mkRecUID(i+1), "click", recDay), `{"ok":true}`,
					pStart.Add(time.Duration(i)*2*time.Millisecond), false,
				)
				delete(m.Spec.HTTPResp.Header, "X-Keploy-Mock-Name")
				outside = append(outside, m)
			}
			mm := buildR5MultiPauseEnv(t, base, liveNow, 5, outside, nil, 2, false)
			h := httpparser.New(zap.NewNop())
			c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(mkLiveUID(1), "click", liveDay))
			if c != http.StatusOK || rb != `{"ok":true}` {
				t.Fatalf("bare write new list UUID gap (%d): want 200 ok, got code=%d mk=%q rb=%q", nRecs, c, mk, rb)
			}
			// Negative control 1: changing a static business field ("click" -> "purchase")
			// alongside a new list UUID must still be refused.
			cBad, mkBad, rbBad := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(mkLiveUID(2), "purchase", liveDay))
			if cBad != http.StatusBadGateway {
				t.Fatalf("bare write changed static kind (%d): want 502 refused, got code=%d mk=%q rb=%q", nRecs, cBad, mkBad, rbBad)
			}
			// Negative control 2: with a test open and 0 own recordings, a bare
			// write with a new list UUID must NOT steal outside recordings.
			mmOpen := buildR5MultiPauseEnv(t, base, liveNow, 5, outside, nil, 3, true)
			cOpen, mkOpen, rbOpen := sendR5HTTP(t, h, mmOpen, http.MethodPost, urlStr, "", mkBody(mkLiveUID(3), "click", liveDay))
			if cOpen != http.StatusBadGateway {
				t.Fatalf("bare write new list UUID open (%d): want 502 refused, got code=%d mk=%q rb=%q", nRecs, cOpen, mkOpen, rbOpen)
			}
		})
	}
}
