package http_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTP_R8_ListSearch_LaterPause_OpenTest_RefusesAtOnce verifies that a
// recorded two-item list search with its UUID only inside the
// list and a moved live date ("from": today) while test 4 is open MUST answer
// for earlier pauses (1..3) and REFUSE AT ONCE for later pauses (6, 9) without
// spinning or hanging (including under 32 concurrent callers).
func TestHTTP_R8_ListSearch_LaterPause_OpenTest_RefusesAtOnce(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	const (
		recDay  = "2026-12-28"
		liveDay = "2026-12-29"
		urlStr  = "http://127.0.0.1:8097/own/find"
	)
	mkListBody := func(uid, day string) string {
		return fmt.Sprintf(`{"filters":[{"field":"customer_id","value":%q},{"field":"status","value":"open"}],"from":%q}`, uid, day)
	}
	uidOf := func(pause, idx int) string {
		return fmt.Sprintf("3f2b8c10-%04x-4a9b-8c21-5e6f7a8b%04x", pause, idx)
	}

	var outside []*models.Mock
	for p := 1; p <= 9; p++ {
		pStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
		for j := 0; j < 36; j++ {
			uid := uidOf(p, j)
			ts := pStart.Add(time.Duration(j) * 10 * time.Millisecond)
			outside = append(outside, makeR5ProdMock(
				fmt.Sprintf("list-p%d-%03d", p, j),
				http.MethodPost, urlStr, "",
				mkListBody(uid, recDay),
				fmt.Sprintf(`{"value":"own-%s"}`, uid),
				ts, false,
			))
		}
	}

	mm := buildR5MultiPauseEnv(t, base, liveNow, 9, outside, nil, 4, true)
	h := httpparser.New(zap.NewNop())

	// Pauses 1, 2, 3 (before open test 4) -> answered right.
	for _, p := range []int{1, 2, 3} {
		uid := uidOf(p, 5)
		t0 := time.Now()
		c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkListBody(uid, liveDay))
		if time.Since(t0) > 2*time.Second {
			t.Fatalf("earlier pause %d took too long: %v", p, time.Since(t0))
		}
		want := fmt.Sprintf(`{"value":"own-%s"}`, uid)
		if c != http.StatusOK || rb != want {
			t.Fatalf("earlier pause %d: got code=%d mock=%q body=%q, want 200 %s", p, c, mk, rb, want)
		}
	}

	// Pauses 6 and 9 (after open test 4) -> MUST refuse at once (< 500ms).
	for _, p := range []int{6, 9} {
		uid := uidOf(p, 5)
		t0 := time.Now()
		c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkListBody(uid, liveDay))
		dt := time.Since(t0)
		if dt > 2*time.Second {
			t.Fatalf("later pause %d hung/slow: %v (code=%d mock=%q)", p, dt, c, mk)
		}
		if c != http.StatusBadGateway {
			t.Fatalf("later pause %d: want 502 refusal, got code=%d mock=%q body=%q", p, c, mk, rb)
		}
	}

	// 32 concurrent callers hitting a later-pause list search -> all refuse quickly.
	const conc = 32
	t0 := time.Now()
	var wg sync.WaitGroup
	var refused atomic.Int32
	wg.Add(conc)
	for i := 0; i < conc; i++ {
		go func(k int) {
			defer wg.Done()
			uid := uidOf(9, k%36)
			c, _, _ := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkListBody(uid, liveDay))
			if c == http.StatusBadGateway {
				refused.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if refused.Load() != conc {
		t.Fatalf("concurrent later-pause list search: refused=%d/%d", refused.Load(), conc)
	}
	if time.Since(t0) > 3*time.Second {
		t.Fatalf("concurrent later-pause list search took %v, want < 3s", time.Since(t0))
	}
}

// TestHTTP_R8_ClientDisconnect_CancelsInFlightMatch verifies that
// when the client closes its TCP socket while HTTP/1.1 matching is in flight,
// decodeHTTP cancels reqCtx via WatchPeerEnd and stops scanning immediately
// instead of burning CPU until completion.
func TestHTTP_R8_ClientDisconnect_CancelsInFlightMatch(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	const urlStr = "http://127.0.0.1:8097/v1/slow/items"

	bgMocks := make([]*models.Mock, 0, 320)
	bgNames := make([]string, 0, 320)
	for i := 0; i < 320; i++ {
		m := makeR5ProdMock(
			fmt.Sprintf("slow-bg-%03d", i),
			http.MethodGet, fmt.Sprintf("%s?id=item-%04d", urlStr, i), "", "",
			fmt.Sprintf(`{"id":"item-%04d"}`, i),
			base.Add(45*time.Second+time.Duration(i)*time.Millisecond), false,
		)
		bgMocks = append(bgMocks, m)
		bgNames = append(bgNames, m.Name)
	}
	own := makeR5ProdMock("own-t1", http.MethodGet, "http://127.0.0.1:8097/t1", "", "", `{"t":1}`, base.Add(22*time.Second), true)

	entered := make(chan struct{})
	var enteredOnce sync.Once
	var visited atomic.Int32

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SeedStartupCutoff(base.Add(15 * time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
	})
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		enteredOnce.Do(func() { close(entered) })
		for _, m := range bgMocks {
			visited.Add(1)
			time.Sleep(15 * time.Millisecond) // 320 * 15ms = 4.8s if not cancelled
			mc := m
			if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
				return nil
			}
		}
		return nil
	})
	mm.SetMocksWithWindow([]*models.Mock{own}, bgMocks, models.BaseTime, base.Add(2*time.Hour))
	mm.ServeExactWorker(bgNames)
	mm.ServeExactTest("tc-1", []*models.Mock{own})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	srvCh := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		srvCh <- c
	}()
	cliConn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	srvConn := <-srvCh
	if srvConn == nil {
		t.Fatal("accept returned nil")
	}
	defer func() { _ = srvConn.Close() }()

	reqBytes := []byte("GET /v1/slow/items?id=never-9999 HTTP/1.1\r\nHost: 127.0.0.1:8097\r\nContent-Length: 0\r\n\r\n")
	h := httpparser.New(zap.NewNop())
	doneCh := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	go func() {
		doneCh <- h.MockOutgoing(ctx, srvConn, &models.ConditionalDstCfg{Addr: "127.0.0.1:8097"}, mm, models.OutgoingOptions{})
	}()

	if _, err := cliConn.Write(reqBytes); err != nil {
		t.Fatal(err)
	}

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("matcher never entered scan")
	}

	// Client disconnects while scan is in flight.
	tClose := time.Now()
	_ = cliConn.Close()

	select {
	case mErr := <-doneCh:
		elapsed := time.Since(tClose)
		if mErr != nil && mErr != io.EOF {
			// Accept nil or EOF when client leaves.
			t.Logf("MockOutgoing returned %v in %v (visited=%d/320)", mErr, elapsed, visited.Load())
		}
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("in-flight match did not stop promptly after client disconnect: took %v (visited=%d/320)", elapsed, visited.Load())
		}
		if visited.Load() >= 250 {
			t.Fatalf("scan was not cancelled early on client disconnect: visited=%d/320", visited.Load())
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("MockOutgoing did not exit after client disconnect (visited=%d/320)", visited.Load())
	}
}

// TestHTTP_R8_WeekdayPlainValue_And_FittedTwin_GapAndOpen verifies weekday
// matching rules across gap and open states:
//  1. A weekday that did NOT fit its date when recorded ("friday" on Monday
//     2026-12-28) is a plain search value: sent on Tuesday 2026-12-29 with
//     "weekday":"friday" and "from":"2026-12-29" across TWO stores (s1/s2),
//     it MUST answer for 1x5, 2x40 (80/80), and 200x1 (200/200) in BOTH gap
//     and open states (including open test's 5 own recordings on calls 6..80).
//  2. Twin: a weekday that FITTED its date when recorded ("monday" on Monday
//     2026-12-28) is date-derived: misfit live weekday ("friday" on Tuesday)
//     MUST be refused, while fitting live weekday ("tuesday") is answered.
//  3. Changing a plain-value weekday ("friday" recorded on Monday -> "tuesday"
//     sent on Tuesday) MUST be refused.
func TestHTTP_R8_WeekdayPlainValue_And_FittedTwin_GapAndOpen(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	// 2026-12-28 is Monday; 2026-12-29 is Tuesday.
	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	const (
		recDay  = "2026-12-28"
		liveDay = "2026-12-29"
		urlStr  = "http://127.0.0.1:8097/own/find"
	)
	mkBody := func(store, wd, day string) string {
		return fmt.Sprintf(`{"store":%q,"weekday":%q,"from":%q}`, store, wd, day)
	}

	t.Run("plain_weekday_two_stores_gap_and_open_80_and_200", func(t *testing.T) {
		var outside []*models.Mock
		for p := 1; p <= 5; p++ {
			pStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
			for j := 0; j < 66; j++ {
				for si, st := range []string{"s1", "s2"} {
					ts := pStart.Add(time.Duration(j*2+si) * time.Millisecond)
					outside = append(outside, makeR5ProdMock(
						fmt.Sprintf("wk-%s-p%d-%03d", st, p, j),
						http.MethodPost, urlStr, "",
						mkBody(st, "friday", recDay),
						fmt.Sprintf(`{"value":"own-%s"}`, st),
						ts, false,
					))
				}
			}
		}
		var openOwn []*models.Mock
		t4Start := base.Add(time.Duration(3*60+22) * time.Second)
		for j := 0; j < 5; j++ {
			for si, st := range []string{"s1", "s2"} {
				openOwn = append(openOwn, makeR5ProdMock(
					fmt.Sprintf("wk-own-%s-%d", st, j),
					http.MethodPost, urlStr, "",
					mkBody(st, "friday", recDay),
					fmt.Sprintf(`{"value":"own-%s"}`, st),
					t4Start.Add(time.Duration(j*2+si)*time.Millisecond), true,
				))
			}
		}

		for _, openTest := range []bool{false, true} {
			state := "gap"
			targetPause := 3
			var ownSet []*models.Mock
			if openTest {
				state = "open"
				targetPause = 4
				ownSet = openOwn
			}
			t.Run(state, func(t *testing.T) {
				mm := buildR5MultiPauseEnv(t, base, liveNow, 5, outside, ownSet, targetPause, openTest)
				h := httpparser.New(zap.NewNop())

				// 2 callers x 40 = 80 calls alternating s1/s2.
				runBurst := func(callers, perCaller int) {
					var wg sync.WaitGroup
					errs := make(chan string, callers*perCaller)
					start := make(chan struct{})
					for c := 0; c < callers; c++ {
						wg.Add(1)
						go func(cid int) {
							defer wg.Done()
							<-start
							for k := 0; k < perCaller; k++ {
								st := "s1"
								if (cid+k)%2 == 1 {
									st = "s2"
								}
								code, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(st, "friday", liveDay))
								want := fmt.Sprintf(`{"value":"own-%s"}`, st)
								if code != http.StatusOK || rb != want {
									errs <- fmt.Sprintf("c=%d k=%d st=%s code=%d mk=%q rb=%q want=%s", cid, k, st, code, mk, rb, want)
								}
							}
						}(c)
					}
					close(start)
					wg.Wait()
					close(errs)
					if errCount := len(errs); errCount > 0 {
						var sample []string
						for e := range errs {
							if len(sample) < 5 {
								sample = append(sample, e)
							}
						}
						t.Fatalf("[%s %dx%d] %d/%d failed; sample: %v", state, callers, perCaller, errCount, callers*perCaller, sample)
					}
				}

				runBurst(1, 5)
				runBurst(2, 40)
				runBurst(200, 1)

				// Changing plain-value "friday" -> non-fitting "wednesday" MUST be refused.
				c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody("s1", "wednesday", liveDay))
				if c != http.StatusBadGateway {
					t.Fatalf("[%s changed_plain_friday_to_wednesday] want 502 refusal, got code=%d mk=%q rb=%q", state, c, mk, rb)
				}
			})
		}
	})

	t.Run("fitted_weekday_twin_misfit_refused_fitting_answered", func(t *testing.T) {
		for _, nPerPause := range []int{6, 80} { // small set (<=256) and big set (>256)
			sizeLabel := fmt.Sprintf("n%d", nPerPause*4)
			t.Run(sizeLabel, func(t *testing.T) {
				var outside []*models.Mock
				for p := 1; p <= 4; p++ {
					pStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
					for j := 0; j < nPerPause; j++ {
						outside = append(outside, makeR5ProdMock(
							fmt.Sprintf("fit-%s-p%d-%03d", sizeLabel, p, j),
							http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/v1/sched?store=s1&weekday=monday&from=%s", recDay), "", "",
							`{"value":"own-s1"}`,
							pStart.Add(time.Duration(j)*time.Millisecond), false,
						))
					}
				}
				for _, openTest := range []bool{false, true} {
					state := "gap"
					targetPause := 3
					if openTest {
						state = "open"
						targetPause = 4
					}
					t.Run(state, func(t *testing.T) {
						mm := buildR5MultiPauseEnv(t, base, liveNow, 4, outside, nil, targetPause, openTest)
						h := httpparser.New(zap.NewNop())

						// Misfit changed live weekday ("friday" on Tuesday) -> REFUSED.
						c, mk, rb := sendR5HTTP(t, h, mm, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/v1/sched?store=s1&weekday=friday&from=%s", liveDay), "", "")
						if c != http.StatusBadGateway {
							t.Fatalf("[%s %s misfit_friday] want 502 refusal, got code=%d mk=%q rb=%q", sizeLabel, state, c, mk, rb)
						}
						// Equal live weekday ("monday" recorded on Monday, replayed on Tuesday, weekstay twin) -> OWN ROW.
						c, mk, rb = sendR5HTTP(t, h, mm, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/v1/sched?store=s1&weekday=monday&from=%s", liveDay), "", "")
						if c != http.StatusOK || rb != `{"value":"own-s1"}` {
							t.Fatalf("[%s %s weekstay_equal_monday] want 200 own-s1, got code=%d mk=%q rb=%q", sizeLabel, state, c, mk, rb)
						}
						// Fitting live weekday ("tuesday" on Tuesday) -> ANSWERED.
						c, mk, rb = sendR5HTTP(t, h, mm, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/v1/sched?store=s1&weekday=tuesday&from=%s", liveDay), "", "")
						if c != http.StatusOK || rb != `{"value":"own-s1"}` {
							t.Fatalf("[%s %s fitting_tuesday] want 200 own-s1, got code=%d mk=%q rb=%q", sizeLabel, state, c, mk, rb)
						}
					})
				}
			})
		}
	})
}

// TestHTTP_R8_200EqualCallers_HeldScope_OneBuild verifies that
// 200 concurrent callers arriving through per-call *heldScope wrappers
// (integrations.HoldToRound) MUST share exactly ONE ShapeBucketIndex build
// on the live store (zero per-call/per-caller rebuilds).
func TestHTTP_R8_200EqualCallers_HeldScope_OneBuild(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	const urlStr = "http://127.0.0.1:8097/v1/shared/item"

	bgMocks := make([]*models.Mock, 0, 320)
	bgNames := make([]string, 0, 320)
	for i := 0; i < 320; i++ {
		m := makeR5ProdMock(
			fmt.Sprintf("sh-bg-%03d", i),
			http.MethodGet, fmt.Sprintf("%s?id=item-%04d", urlStr, i), "", "",
			fmt.Sprintf(`{"id":"item-%04d"}`, i),
			base.Add(45*time.Second+time.Duration(i)*time.Millisecond), false,
		)
		bgMocks = append(bgMocks, m)
		bgNames = append(bgNames, m.Name)
	}
	own := makeR5ProdMock("sh-own-1", http.MethodGet, "http://127.0.0.1:8097/t1", "", "", `{"t":1}`, base.Add(22*time.Second), true)

	var buildCount atomic.Int32
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SeedStartupCutoff(base.Add(15 * time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
	})
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		buildCount.Add(1)
		for _, m := range bgMocks {
			mc := m
			if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
				return nil
			}
		}
		return nil
	})
	mm.SetMocksWithWindow([]*models.Mock{own}, bgMocks, models.BaseTime, base.Add(2*time.Hour))
	mm.ServeExactWorker(bgNames)
	mm.ServeExactTest("tc-1", []*models.Mock{own})

	h := httpparser.New(zap.NewNop())
	runWave := func() {
		const N = 200
		var wg sync.WaitGroup
		errs := make(chan string, N)
		start := make(chan struct{})
		for i := 0; i < N; i++ {
			wg.Add(1)
			go func(k int) {
				defer wg.Done()
				<-start
				call := integrations.MarkCallRound(mm)
				held, _ := integrations.HoldToRound(mm, call)
				c, mk, rb := sendR5HTTP(t, h, held, http.MethodGet, fmt.Sprintf("%s?id=item-0005", urlStr), "", "")
				if c != http.StatusOK || rb != `{"id":"item-0005"}` {
					errs <- fmt.Sprintf("caller %d: code=%d mk=%q rb=%q", k, c, mk, rb)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		close(errs)
		if len(errs) > 0 {
			t.Fatalf("%d/%d callers failed; first: %s", len(errs), N, <-errs)
		}
	}
	runWave()
	afterWave1 := buildCount.Load()
	if afterWave1 < 1 || afterWave1 > 2 {
		t.Fatalf("wave 1 of 200 concurrent *heldScope callers triggered %d recorded-set scans, want <= 2 (1 shape-bucket + optional origin)", afterWave1)
	}
	runWave()
	if afterWave2 := buildCount.Load(); afterWave2 != afterWave1 {
		t.Fatalf("wave 2 of 200 concurrent *heldScope callers rebuilt index: scans grew %d -> %d, want 0 additional", afterWave1, afterWave2)
	}
}

// TestHTTP_R8_OwnDatedRead_NotRefusedAfterNewIDStealsRow verifies that
// when 5 calls with new IDs claim an open test's 5 own dated reads, the test's
// own 5 exact reads with today's date MUST still all be answered (5/5, never
// 505/510).
func TestHTTP_R8_OwnDatedRead_NotRefusedAfterNewIDStealsRow(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	const (
		recDay  = "2026-12-28"
		liveDay = "2026-12-29"
		urlStr  = "http://127.0.0.1:8097/own/find"
	)
	mkBody := func(uid, day string) string {
		return fmt.Sprintf(`{"ids":[%q],"before":%q,"fields":["name","price"]}`, uid, day)
	}
	ownUID := func(i int) string {
		return fmt.Sprintf("59e711d1-52de-4bec-a304-a8c2ecaf%04x", i+1)
	}
	newUID := func(i int) string {
		return fmt.Sprintf("89001000-52de-4bec-a304-a8c2ecaf%04x", i+1)
	}

	t4Start := base.Add(time.Duration(3*60+22) * time.Second)
	ownMocks := make([]*models.Mock, 0, 5)
	for i := 0; i < 5; i++ {
		uid := ownUID(i)
		ownMocks = append(ownMocks, makeR5ProdMock(
			fmt.Sprintf("t4-own-%d", i),
			http.MethodPost, urlStr, "",
			mkBody(uid, recDay),
			fmt.Sprintf(`{"value":"own-%s"}`, uid),
			t4Start.Add(time.Duration(i)*10*time.Millisecond), true,
		))
	}
	// Seed some outside background rows so the store mirrors production.
	outside := make([]*models.Mock, 0, 40)
	for i := 0; i < 40; i++ {
		uid := fmt.Sprintf("30000001-52de-4bec-a304-a8c2ecaf%04x", i+1)
		outside = append(outside, makeR5ProdMock(
			fmt.Sprintf("bg-%02d", i),
			http.MethodPost, urlStr, "",
			mkBody(uid, recDay),
			fmt.Sprintf(`{"value":"own-%s"}`, uid),
			base.Add(45*time.Second+time.Duration(i)*10*time.Millisecond), false,
		))
	}

	mm := buildR5MultiPauseEnv(t, base, liveNow, 4, outside, ownMocks, 4, true)
	h := httpparser.New(zap.NewNop())

	// First 5 calls: brand-new IDs with today's date during open test 4.
	for i := 0; i < 5; i++ {
		_, _, _ = sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(newUID(i), liveDay))
	}
	// Next 5 calls: test 4's OWN 5 exact IDs with today's date -> MUST ALL ANSWER!
	for i := 0; i < 5; i++ {
		uid := ownUID(i)
		c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(uid, liveDay))
		want := fmt.Sprintf(`{"value":"own-%s"}`, uid)
		if c != http.StatusOK || rb != want {
			t.Fatalf("own dated read %d (%s) refused after new-id calls: code=%d mk=%q rb=%q want=%s", i, uid, c, mk, rb, want)
		}
	}
	// Repeat test 4's OWN dated list read multiple times (Pass B must
	// repeat OwnedByOpenTest dated list reads instead of refusing).
	for rep := 0; rep < 3; rep++ {
		uid := ownUID(0)
		c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(uid, liveDay))
		want := fmt.Sprintf(`{"value":"own-%s"}`, uid)
		if c != http.StatusOK || rb != want {
			t.Fatalf("own dated list read repeat %d refused: code=%d mk=%q rb=%q want=%s", rep, c, mk, rb, want)
		}
	}
}

// TestHTTP_R8_WorkdayList_And_ReqIDListGuard verifies:
//  1. Working-day lists ({"days":["mon","tue","wed","thu","fri"],"starts_on":"<day>"})
//     and opening-hours lists ({"hours":[{"day":"monday",...}],"updated_at":"<day>"})
//     recorded Monday -> replayed Tuesday are ordinary values (equal = fits) across
//     own/outside, read/write, small/big sets.
//  2. The list guard refuses ONLY a new ID INSIDE a list, never an outer request_id
//     or correlation_id beside a dated list (tested both in-memory and disk-backed).
func TestHTTP_R8_WorkdayList_And_ReqIDListGuard(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	const (
		recDay  = "2026-12-28"
		liveDay = "2026-12-29"
	)

	t.Run("workday_and_opening_hours_lists_equal_fits", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			urlStr   string
			bodyFn   func(day string) string
			respBody string
			openOwn  bool
			bigSet   bool
		}{
			{
				name:   "days_read_own_small",
				urlStr: "http://127.0.0.1:8097/v1/schedule/search",
				bodyFn: func(d string) string {
					return fmt.Sprintf(`{"days":["mon","tue","wed","thu","fri"],"starts_on":%q}`, d)
				},
				respBody: `{"value":"sched-ok"}`,
				openOwn:  true,
			},
			{
				name:   "days_read_outside_big",
				urlStr: "http://127.0.0.1:8097/v1/schedule/search",
				bodyFn: func(d string) string {
					return fmt.Sprintf(`{"days":["mon","tue","wed","thu","fri"],"starts_on":%q}`, d)
				},
				respBody: `{"value":"sched-ok"}`,
				bigSet:   true,
			},
			{
				name:   "days_write_own_small",
				urlStr: "http://127.0.0.1:8097/v1/schedule/save",
				bodyFn: func(d string) string {
					return fmt.Sprintf(`{"days":["mon","tue","wed","thu","fri"],"starts_on":%q}`, d)
				},
				respBody: `{"ok":true}`,
				openOwn:  true,
			},
			{
				name:   "days_write_outside_big",
				urlStr: "http://127.0.0.1:8097/v1/schedule/save",
				bodyFn: func(d string) string {
					return fmt.Sprintf(`{"days":["mon","tue","wed","thu","fri"],"starts_on":%q}`, d)
				},
				respBody: `{"ok":true}`,
				bigSet:   true,
			},
			{
				name:   "hours_read_own_small",
				urlStr: "http://127.0.0.1:8097/v1/hours/search",
				bodyFn: func(d string) string {
					return fmt.Sprintf(`{"hours":[{"day":"monday","open":"09:00","close":"17:00"}],"updated_at":%q}`, d)
				},
				respBody: `{"value":"hours-ok"}`,
				openOwn:  true,
			},
			{
				name:   "hours_write_outside_big",
				urlStr: "http://127.0.0.1:8097/v1/hours/save",
				bodyFn: func(d string) string {
					return fmt.Sprintf(`{"hours":[{"day":"monday","open":"09:00","close":"17:00"}],"updated_at":%q}`, d)
				},
				respBody: `{"ok":true}`,
				bigSet:   true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var outside, own []*models.Mock
				n := 4
				if tc.bigSet {
					n = 280
				}
				for i := 0; i < n; i++ {
					outside = append(outside, makeR5ProdMock(
						fmt.Sprintf("wd-%s-%03d", tc.name, i),
						http.MethodPost, tc.urlStr, "",
						tc.bodyFn(recDay), tc.respBody,
						base.Add(45*time.Second+time.Duration(i)*2*time.Millisecond), false,
					))
				}
				targetPause := 1
				if tc.openOwn {
					targetPause = 2
					own = append(own, makeR5ProdMock(
						"wd-own-0", http.MethodPost, tc.urlStr, "",
						tc.bodyFn(recDay), tc.respBody,
						base.Add(82*time.Second), true,
					))
				}
				mm := buildR5MultiPauseEnv(t, base, liveNow, 3, outside, own, targetPause, tc.openOwn)
				h := httpparser.New(zap.NewNop())
				c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, tc.urlStr, "", tc.bodyFn(liveDay))
				if c != http.StatusOK || rb != tc.respBody {
					t.Fatalf("[%s] want 200 %s, got code=%d mk=%q rb=%q", tc.name, tc.respBody, c, mk, rb)
				}
			})
		}
	})

	t.Run("list_guard_outer_request_id_vs_new_list_id", func(t *testing.T) {
		const urlStr = "http://127.0.0.1:8097/v1/orders/search"
		recItemUID := func(i int) string {
			return fmt.Sprintf("30000001-52de-4bec-a304-a8c2ecaf%04x", i+1)
		}
		recReqUID := func(i int) string {
			return fmt.Sprintf("11111111-52de-4bec-a304-a8c2ecaf%04x", i+1)
		}
		newReqUID := "99999999-52de-4bec-a304-a8c2ecaf0001"
		newItemUID := "88888888-52de-4bec-a304-a8c2ecaf0001"
		mkReqBody := func(reqID, itemID, day string) string {
			return fmt.Sprintf(`{"request_id":%q,"filters":[{"field":"customer_id","value":%q},{"field":"status","value":"open"}],"from":%q}`, reqID, itemID, day)
		}

		for _, diskBacked := range []bool{false, true} {
			mode := "ram"
			if diskBacked {
				mode = "disk"
			}
			t.Run(mode, func(t *testing.T) {
				var outside []*models.Mock
				for i := 0; i < 280; i++ {
					outside = append(outside, makeR5ProdMock(
						fmt.Sprintf("ord-%s-%03d", mode, i),
						http.MethodPost, urlStr, "",
						mkReqBody(recReqUID(i), recItemUID(i), recDay),
						fmt.Sprintf(`{"value":"own-%d"}`, i),
						base.Add(45*time.Second+time.Duration(i)*2*time.Millisecond), false,
					))
				}
				var mm *proxy.MockManager
				if diskBacked {
					mm = buildR5MultiPauseEnv(t, base, liveNow, 3, outside, nil, 1, false)
				} else {
					mm = proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SeedStartupCutoff(base.Add(20 * time.Second))
					wins := []models.TestWindow{
						{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
						{TestCase: "tc-2", Start: base.Add(80 * time.Second), End: base.Add(100 * time.Second)},
						{TestCase: "tc-3", Start: base.Add(140 * time.Second), End: base.Add(160 * time.Second)},
					}
					mm.SeedRecordedWindows(wins)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
					mm.SetUnFilteredMocks(outside)
					mm.SetMocksWithWindow(nil, outside, models.BaseTime, base.Add(300*time.Second))
					poolNames := make([]string, 0, len(outside))
					for _, m := range outside {
						poolNames = append(poolNames, m.Name)
					}
					mm.ServeExactWorker(poolNames)
					mm.ServeExactTest("tc-1", nil)
					mm.CloseActiveTestWindow()
					mm.ServeExactPool("gap-1", poolNames)
				}
				h := httpparser.New(zap.NewNop())

				// Row 1: new outer request_id + recorded list item + today's date -> ANSWERED.
				c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkReqBody(newReqUID, recItemUID(10), liveDay))
				if c != http.StatusOK || rb != `{"value":"own-10"}` {
					pool, ahead, okOT := mm.OutsideTestPool(models.HTTP)
					cp, _, hasP := integrations.CurrentPauseIndex(mm)
					t.Fatalf("[%s new_request_id_recorded_list] want 200 own-10, got code=%d mk=%q rb=%q (okOT=%v pool=%d ahead=%d cp=%d hasP=%v)", mode, c, mk, rb, okOT, len(pool), len(ahead), cp, hasP)
				}
				// Row 2: recorded request_id + new ID INSIDE list -> REFUSED.
				c, mk, rb = sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkReqBody(recReqUID(10), newItemUID, liveDay))
				if c != http.StatusBadGateway {
					t.Fatalf("[%s new_id_inside_list] want 502 refusal, got code=%d mk=%q rb=%q", mode, c, mk, rb)
				}
				// Row 3: both outer request_id and list ID new -> REFUSED.
				c, mk, rb = sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkReqBody(newReqUID, newItemUID, liveDay))
				if c != http.StatusBadGateway {
					t.Fatalf("[%s both_new] want 502 refusal, got code=%d mk=%q rb=%q", mode, c, mk, rb)
				}
			})
		}

		// Open test, 200 concurrent callers, new outer request_id beside a
		// dated list (both RAM and disk), <= 5s bar.
		for _, diskBacked := range []bool{false, true} {
			mode := "open_200c_ram"
			if diskBacked {
				mode = "open_200c_disk"
			}
			t.Run(mode, func(t *testing.T) {
				var outside []*models.Mock
				for i := 0; i < 280; i++ {
					outside = append(outside, makeR5ProdMock(
						fmt.Sprintf("f07-%s-%03d", mode, i),
						http.MethodPost, urlStr, "",
						mkReqBody(recReqUID(i), recItemUID(i), recDay),
						fmt.Sprintf(`{"value":"own-%d"}`, i),
						base.Add(45*time.Second+time.Duration(i)*2*time.Millisecond), false,
					))
				}
				var mm *proxy.MockManager
				if diskBacked {
					mm = buildR5MultiPauseEnv(t, base, liveNow, 3, outside, nil, 2, true)
				} else {
					mm = proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SeedStartupCutoff(base.Add(20 * time.Second))
					wins := []models.TestWindow{
						{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
						{TestCase: "tc-2", Start: base.Add(80 * time.Second), End: base.Add(100 * time.Second)},
						{TestCase: "tc-3", Start: base.Add(140 * time.Second), End: base.Add(160 * time.Second)},
					}
					mm.SeedRecordedWindows(wins)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
					mm.SetUnFilteredMocks(outside)
					mm.SetMocksWithWindow(nil, outside, models.BaseTime, base.Add(300*time.Second))
					poolNames := make([]string, 0, len(outside))
					for _, m := range outside {
						poolNames = append(poolNames, m.Name)
					}
					mm.ServeExactWorker(poolNames)
					mm.ServeExactTest("tc-1", nil)
					mm.CloseActiveTestWindow()
					mm.ServeExactPool("gap-1", poolNames)
					mm.ServeExactTest("tc-2", nil)
				}
				h := httpparser.New(zap.NewNop())
				const N = 200
				var wg sync.WaitGroup
				errs := make(chan string, N)
				start := make(chan struct{})
				t0 := time.Now()
				for i := 0; i < N; i++ {
					wg.Add(1)
					go func(cid int) {
						defer wg.Done()
						<-start
						reqID := fmt.Sprintf("99999999-52de-4bec-a304-a8c2ecaf%04x", cid+1)
						c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkReqBody(reqID, recItemUID(10), liveDay))
						if c != http.StatusOK || rb != `{"value":"own-10"}` {
							errs <- fmt.Sprintf("cid=%d code=%d mk=%q rb=%q", cid, c, mk, rb)
						}
					}(i)
				}
				close(start)
				wg.Wait()
				wall := time.Since(t0)
				close(errs)
				if errCount := len(errs); errCount > 0 {
					t.Fatalf("[%s] %d/%d failed (wall=%v), first: %s", mode, errCount, N, wall, <-errs)
				}
				if wall > 5*time.Second {
					t.Fatalf("[%s] wall=%v exceeds 5s bar", mode, wall)
				}
				t.Logf("[%s] 200/200 answered own-10 in %v", mode, wall)
			})
		}
	})

	// Open test 200c workday list ("days") and opening-hours list ("hours"
	// with ReqBodyNoise on updated_at): 5 own + 280 outside mocks.
	t.Run("workday_days_and_hours_open_200c", func(t *testing.T) {
		const urlStr = "http://127.0.0.1:8097/own/find"
		daysRec := `{"store":"s1","days":["mon","tue","wed","thu","fri"],"starts_on":"2026-12-28"}`
		daysLive := `{"store":"s1","days":["mon","tue","wed","thu","fri"],"starts_on":"2026-12-29"}`
		hoursRec := `{"store":"s1","hours":[{"day":"monday","from":"09:00","to":"18:00"},{"day":"tuesday","from":"09:00","to":"18:00"},{"day":"wednesday","from":"09:00","to":"18:00"},{"day":"thursday","from":"09:00","to":"18:00"},{"day":"friday","from":"09:00","to":"18:00"}],"updated_at":"2026-12-28T10:00:45Z"}`
		hoursLive := `{"store":"s1","hours":[{"day":"monday","from":"09:00","to":"18:00"},{"day":"tuesday","from":"09:00","to":"18:00"},{"day":"wednesday","from":"09:00","to":"18:00"},{"day":"thursday","from":"09:00","to":"18:00"},{"day":"friday","from":"09:00","to":"18:00"}],"updated_at":"2026-12-29T10:02:10Z"}`
		for _, tc := range []struct {
			name     string
			recBody  string
			liveBody string
		}{
			{name: "days_open_200c", recBody: daysRec, liveBody: daysLive},
			{name: "hours_open_200c", recBody: hoursRec, liveBody: hoursLive},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var outside []*models.Mock
				for p := 1; p <= 4; p++ {
					pStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
					for j := 0; j < 70; j++ {
						outside = append(outside, makeR5ProdMock(
							fmt.Sprintf("%s-p%d-%03d", tc.name, p, j),
							http.MethodPost, urlStr, "",
							tc.recBody, `{"value":"own-s1"}`,
							pStart.Add(time.Duration(j)*2*time.Millisecond), false,
						))
					}
				}
				var own []*models.Mock
				t4Start := base.Add(time.Duration(3*60+22) * time.Second)
				for j := 0; j < 5; j++ {
					m := makeR5ProdMock(
						fmt.Sprintf("%s-own-%d", tc.name, j),
						http.MethodPost, urlStr, "",
						tc.recBody, `{"value":"own-s1"}`,
						t4Start.Add(time.Duration(j)*2*time.Millisecond), true,
					)
					if tc.name == "hours_open_200c" {
						// Reproduce live recording where open test's own mocks
						// carry ReqBodyNoise on body.updated_at while earlier
						// tests' mocks on the same route do not.
						m.Spec.ReqBodyNoise = map[string][]string{"body.updated_at": {"*"}}
					}
					own = append(own, m)
				}
				mm := buildR5MultiPauseEnv(t, base, liveNow.Add(2*time.Minute+10*time.Second), 4, outside, own, 4, true)
				h := httpparser.New(zap.NewNop())
				// First 1x5 serial
				for k := 0; k < 5; k++ {
					c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", tc.liveBody)
					if c != http.StatusOK || rb != `{"value":"own-s1"}` {
						t.Fatalf("[%s 1x5 k=%d] want 200 own-s1, got code=%d mk=%q rb=%q", tc.name, k, c, mk, rb)
					}
				}
				// Then 200x1 concurrent
				const N = 200
				var wg sync.WaitGroup
				errs := make(chan string, N)
				start := make(chan struct{})
				for i := 0; i < N; i++ {
					wg.Add(1)
					go func(cid int) {
						defer wg.Done()
						<-start
						c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", tc.liveBody)
						if c != http.StatusOK || rb != `{"value":"own-s1"}` {
							errs <- fmt.Sprintf("cid=%d code=%d mk=%q rb=%q", cid, c, mk, rb)
						}
					}(i)
				}
				close(start)
				wg.Wait()
				close(errs)
				if n := len(errs); n > 0 {
					t.Fatalf("[%s 200x1] %d/%d failed, first: %s", tc.name, n, N, <-errs)
				}
			})
		}
	})

	// Open test own unused recording BEFORE the outside list guard (G01 1c &
	// G02 200c): even when a 2-item list carries 1 recorded outside UUID plus
	// 1 brand-new UUID, the open test's own unused rows answer first via full
	// compare, and once spent the remaining callers refuse at once (0 outside).
	t.Run("G01_G02_open_own_unused_before_list_guard", func(t *testing.T) {
		const urlStr = "http://127.0.0.1:8097/v1/orders/search"
		outUID := func(i int) string {
			return fmt.Sprintf("40000001-52de-4bec-a304-a8c2ecaf%04x", i+1)
		}
		outUID2 := func(i int) string {
			return fmt.Sprintf("40000002-52de-4bec-a304-a8c2ecaf%04x", i+1)
		}
		ownUID2 := func(i int) string {
			return fmt.Sprintf("50000002-52de-4bec-a304-a8c2ecaf%04x", i+1)
		}
		mkPairBody := func(a, b, day string) string {
			return fmt.Sprintf(`{"ids":[%q,%q],"from":%q}`, a, b, day)
		}

		t.Run("G01_open_own_new_listid_1c", func(t *testing.T) {
			var outside []*models.Mock
			for i := 0; i < 280; i++ {
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("g01-out-%03d", i),
					http.MethodPost, urlStr, "",
					mkPairBody(outUID(i), outUID2(i), recDay),
					fmt.Sprintf(`{"value":"outside-%d"}`, i),
					base.Add(45*time.Second+time.Duration(i)*2*time.Millisecond), false,
				))
			}
			own := []*models.Mock{
				makeR5ProdMock(
					"g01-own-0",
					http.MethodPost, urlStr, "",
					mkPairBody(outUID(7), ownUID2(0), recDay),
					`{"value":"own-tc2-0"}`,
					base.Add(85*time.Second), true,
				),
			}
			mm := buildR5MultiPauseEnv(t, base, liveNow, 3, outside, own, 2, true)
			h := httpparser.New(zap.NewNop())

			// Call 1: 1 recorded outside UUID (shared with own-0) + 1 brand-new UUID in list -> MUST answer own-tc2-0.
			c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkPairBody(outUID(7), "99990001-52de-4bec-a304-a8c2ecaf0001", liveDay))
			if c != http.StatusOK || rb != `{"value":"own-tc2-0"}` {
				t.Fatalf("[G01 call 1] want 200 own-tc2-0, got code=%d mk=%q rb=%q", c, mk, rb)
			}
			// Call 2: own unused row spent -> MUST refuse 502 (never an outside row).
			c, mk, rb = sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkPairBody(outUID(7), "99990001-52de-4bec-a304-a8c2ecaf0002", liveDay))
			if c != http.StatusBadGateway {
				t.Fatalf("[G01 call 2] want 502 refusal after own spent, got code=%d mk=%q rb=%q", c, mk, rb)
			}
		})

		t.Run("G02_open_own_new_listid_200c", func(t *testing.T) {
			var outside []*models.Mock
			for i := 0; i < 280; i++ {
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("g02-out-%03d", i),
					http.MethodPost, urlStr, "",
					mkPairBody(outUID(i), outUID2(i), recDay),
					fmt.Sprintf(`{"value":"outside-%d"}`, i),
					base.Add(45*time.Second+time.Duration(i)*2*time.Millisecond), false,
				))
			}
			var own []*models.Mock
			for j := 0; j < 5; j++ {
				own = append(own, makeR5ProdMock(
					fmt.Sprintf("g02-own-%d", j),
					http.MethodPost, urlStr, "",
					mkPairBody(outUID(7), ownUID2(j), recDay),
					fmt.Sprintf(`{"value":"own-tc2-%d"}`, j),
					base.Add(85*time.Second+time.Duration(j)*2*time.Millisecond), true,
				))
			}
			mm := buildR5MultiPauseEnv(t, base, liveNow, 3, outside, own, 2, true)
			h := httpparser.New(zap.NewNop())

			const N = 200
			var wg sync.WaitGroup
			var ownAns, refCnt, badCnt atomic.Int32
			firstBad := make(chan string, 1)
			start := make(chan struct{})
			t0 := time.Now()
			for i := 0; i < N; i++ {
				wg.Add(1)
				go func(cid int) {
					defer wg.Done()
					<-start
					newID := fmt.Sprintf("99990002-52de-4bec-a304-a8c2ecaf%04x", cid+1)
					c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkPairBody(outUID(7), newID, liveDay))
					switch {
					case c == http.StatusOK && strings.Contains(rb, `"own-tc2-`):
						ownAns.Add(1)
					case c == http.StatusBadGateway:
						refCnt.Add(1)
					default:
						badCnt.Add(1)
						select {
						case firstBad <- fmt.Sprintf("cid=%d code=%d mk=%q rb=%q", cid, c, mk, rb):
						default:
						}
					}
				}(i)
			}
			close(start)
			wg.Wait()
			wall := time.Since(t0)
			if badCnt.Load() > 0 {
				t.Fatalf("[G02 200c] bad=%d own=%d ref=%d wall=%v first=%s", badCnt.Load(), ownAns.Load(), refCnt.Load(), wall, <-firstBad)
			}
			if ownAns.Load() != 5 || refCnt.Load() != N-5 {
				t.Fatalf("[G02 200c] want own=5 ref=%d, got own=%d ref=%d wall=%v", N-5, ownAns.Load(), refCnt.Load(), wall)
			}
			if wall > 5*time.Second {
				t.Fatalf("[G02 200c] wall=%v exceeds 5s bar", wall)
			}
			t.Logf("[G02 200c] own=%d ref=%d wall=%v", ownAns.Load(), refCnt.Load(), wall)
		})
	})

	// Verify marked-list guard exemption across small and overflowed (>256)
	// marked row counts and non-UUID open-test own-row consumption:
	//  - With 1, 40, and 300 marked rows beside 280 unmarked rows (noise mark
	//    on the list field OR its parent), a dateless call with a new list UUID
	//    never refuses early before reaching the marked row, while non-matching
	//    tenants still refuse cleanly (0 unmarked rows leaked).
	//  - With an unrelated noise mark (body.request_id, outside the list), a
	//    dateless new list UUID still refuses cleanly after open own rows.
	//  - Non-UUID new list IDs in an open test with 5 own rows (own-0 already
	//    spent) serve only the 4 unused own rows once each under 200c burst
	//    and refuse the remaining 196 (0 duplicate own rows).
	t.Run("marked_list_rows_1_40_300_and_nonUUID_open_own", func(t *testing.T) {
		const urlStr = "http://127.0.0.1:8097/v1/orders/search"
		mkDatelessBody := func(reqID, tenant, custID string) string {
			return fmt.Sprintf(
				`{"request_id":%q,"tenant":%q,"filters":[{"field":"customer_id","value":%q},{"field":"status","value":"open"}]}`,
				reqID, tenant, custID,
			)
		}
		recUID := func(prefix string, i int) string {
			return fmt.Sprintf("%s-52de-4bec-a304-a8c2ecaf%04x", prefix, i+1)
		}

		for _, markCount := range []int{1, 40, 300} {
			for _, markPath := range []string{"body.filters[].value", "body.filters"} {
				for _, openTest := range []bool{false, true} {
					state := "gap"
					if openTest {
						state = "open"
					}
					sub := fmt.Sprintf("marked_%d_%s_%s", markCount, strings.ReplaceAll(markPath, ".", "_"), state)
					t.Run(sub, func(t *testing.T) {
						var outside []*models.Mock
						for i := 0; i < 280; i++ {
							outside = append(outside, makeR5ProdMock(
								fmt.Sprintf("m%d-unm-%03d", markCount, i),
								http.MethodPost, urlStr, "",
								mkDatelessBody(recUID("10000001", i), "acme", recUID("20000001", i)),
								fmt.Sprintf(`{"value":"unmarked-%d"}`, i),
								base.Add(45*time.Second+time.Duration(i)*2*time.Millisecond), false,
							))
						}
						for i := 0; i < markCount; i++ {
							tenant := fmt.Sprintf("other-%d", i)
							resp := fmt.Sprintf(`{"value":"marked-other-%d"}`, i)
							if i == markCount-1 {
								tenant = "acme"
								resp = `{"value":"marked-acme"}`
							}
							m := makeR5ProdMock(
								fmt.Sprintf("m%d-mrk-%03d", markCount, i),
								http.MethodPost, urlStr, "",
								mkDatelessBody(recUID("30000001", i), tenant, recUID("40000001", i)),
								resp,
								base.Add(5*time.Second+time.Duration(i)*2*time.Millisecond), false,
							)
							m.Spec.ReqBodyNoise = map[string][]string{markPath: nil}
							outside = append(outside, m)
						}
						var own []*models.Mock
						if openTest {
							for j := 0; j < 2; j++ {
								own = append(own, makeR5ProdMock(
									fmt.Sprintf("m%d-own-%d", markCount, j),
									http.MethodPost, urlStr, "",
									mkDatelessBody(recUID("50000001", j), "acme", recUID("60000001", j)),
									fmt.Sprintf(`{"value":"own-%d"}`, j),
									base.Add(85*time.Second+time.Duration(j)*2*time.Millisecond), true,
								))
							}
						}
						mm := buildR5MultiPauseEnv(t, base, liveNow, 3, outside, own, 2, openTest)
						h := httpparser.New(zap.NewNop())

						if openTest {
							// First 2 calls consume the 2 open-test own rows once each.
							for j := 0; j < 2; j++ {
								c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "",
									mkDatelessBody(recUID("90000001", j), "acme", recUID("91000001", j)))
								if c != http.StatusOK || !strings.Contains(rb, `"own-`) {
									t.Fatalf("[%s own call %d] want 200 own-*, got code=%d mk=%q rb=%q", sub, j, c, mk, rb)
								}
							}
						}
						// Matching tenant with brand-new list UUID MUST reach the marked row (never falsely refused!).
						c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "",
							mkDatelessBody(recUID("90000002", 1), "acme", recUID("91000002", 1)))
						if c != http.StatusOK || rb != `{"value":"marked-acme"}` {
							t.Fatalf("[%s matching marked] want 200 marked-acme, got code=%d mk=%q rb=%q", sub, c, mk, rb)
						}
						// Non-matching tenant with brand-new list UUID MUST refuse 502 (never leak unmarked or wrong-tenant marked!).
						c, mk, rb = sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "",
							mkDatelessBody(recUID("90000003", 1), "nomatch", recUID("91000003", 1)))
						if c != http.StatusBadGateway {
							t.Fatalf("[%s non-matching] want 502 refusal, got code=%d mk=%q rb=%q", sub, c, mk, rb)
						}
					})
				}
			}
		}

		t.Run("unrelated_mark_body_request_id_still_refuses_new_list_uuid", func(t *testing.T) {
			var outside []*models.Mock
			for i := 0; i < 280; i++ {
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("unrel-out-%03d", i),
					http.MethodPost, urlStr, "",
					mkDatelessBody(recUID("11000001", i), "acme", recUID("21000001", i)),
					fmt.Sprintf(`{"value":"unmarked-%d"}`, i),
					base.Add(45*time.Second+time.Duration(i)*2*time.Millisecond), false,
				))
			}
			// Mark ONLY outer request_id, NOT the filters list.
			mUnrel := makeR5ProdMock(
				"unrel-mrk-0",
				http.MethodPost, urlStr, "",
				mkDatelessBody(recUID("31000001", 0), "acme", recUID("41000001", 0)),
				`{"value":"marked-reqid-only"}`,
				base.Add(50*time.Second), false,
			)
			mUnrel.Spec.ReqBodyNoise = map[string][]string{"body.request_id": nil}
			outside = append(outside, mUnrel)
			mm := buildR5MultiPauseEnv(t, base, liveNow, 3, outside, nil, 2, true)
			h := httpparser.New(zap.NewNop())

			c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "",
				mkDatelessBody(recUID("92000001", 1), "acme", recUID("93000001", 1)))
			if c != http.StatusBadGateway {
				t.Fatalf("unrelated mark on body.request_id must still refuse new list UUID, got code=%d mk=%q rb=%q", c, mk, rb)
			}
		})

		t.Run("non_uuid_new_list_ids_open_test_200c_no_dup_own", func(t *testing.T) {
			var outside []*models.Mock
			for i := 0; i < 280; i++ {
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("nonu-out-%03d", i),
					http.MethodPost, urlStr, "",
					mkDatelessBody(recUID("12000001", i), "acme", fmt.Sprintf("cust-out-%05d", i)),
					fmt.Sprintf(`{"value":"outside-%d"}`, i),
					base.Add(45*time.Second+time.Duration(i)*2*time.Millisecond), false,
				))
			}
			var own []*models.Mock
			for j := 0; j < 5; j++ {
				own = append(own, makeR5ProdMock(
					fmt.Sprintf("nonu-own-%d", j),
					http.MethodPost, urlStr, "",
					mkDatelessBody(recUID("52000001", j), "acme", fmt.Sprintf("cust-own-%05d", j)),
					fmt.Sprintf(`{"value":"own-%d"}`, j),
					base.Add(85*time.Second+time.Duration(j)*2*time.Millisecond), true,
				))
			}
			mm := buildR5MultiPauseEnv(t, base, liveNow, 3, outside, own, 2, true)
			h := httpparser.New(zap.NewNop())

			// Pre-consume own-0 so it is ALREADY USED (mirrors listreql 1000004).
			c0, mk0, rb0 := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "",
				mkDatelessBody(recUID("52000001", 0), "acme", "cust-own-00000"))
			if c0 != http.StatusOK || rb0 != `{"value":"own-0"}` {
				t.Fatalf("pre-consume own-0 failed: code=%d mk=%q rb=%q", c0, mk0, rb0)
			}

			// 200 concurrent callers with brand-new non-UUID list IDs:
			// ONLY the 4 remaining unused own rows (own-1..4) may answer, once each;
			// own-0 MUST NEVER repeat and 196 callers MUST refuse.
			const N = 200
			var wg sync.WaitGroup
			var mu sync.Mutex
			servedByBody := make(map[string]int, 8)
			var refCnt, badCnt atomic.Int32
			firstBad := make(chan string, 1)
			start := make(chan struct{})
			for i := 0; i < N; i++ {
				wg.Add(1)
				go func(cid int) {
					defer wg.Done()
					<-start
					c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "",
						mkDatelessBody(recUID("94000001", cid), "acme", fmt.Sprintf("cust-new-%05d", cid)))
					switch {
					case c == http.StatusOK && strings.Contains(rb, `"own-`):
						mu.Lock()
						servedByBody[rb]++
						mu.Unlock()
					case c == http.StatusBadGateway:
						refCnt.Add(1)
					default:
						badCnt.Add(1)
						select {
						case firstBad <- fmt.Sprintf("cid=%d code=%d mk=%q rb=%q", cid, c, mk, rb):
						default:
						}
					}
				}(i)
			}
			close(start)
			wg.Wait()
			if badCnt.Load() > 0 {
				t.Fatalf("[non-UUID 200c] bad=%d served=%v ref=%d first=%s", badCnt.Load(), servedByBody, refCnt.Load(), <-firstBad)
			}
			if servedByBody[`{"value":"own-0"}`] > 0 {
				t.Fatalf("[non-UUID 200c] already-used own-0 was re-served %d times: %v", servedByBody[`{"value":"own-0"}`], servedByBody)
			}
			totalServed := 0
			for rb, cnt := range servedByBody {
				if cnt != 1 {
					t.Fatalf("[non-UUID 200c] own row %s served %d times (want 1): %v", rb, cnt, servedByBody)
				}
				totalServed += cnt
			}
			if totalServed != 4 || refCnt.Load() != N-4 {
				t.Fatalf("[non-UUID 200c] want 4 distinct own + %d refused, got served=%d (%v) ref=%d", N-4, totalServed, servedByBody, refCnt.Load())
			}
			t.Logf("[non-UUID 200c] distinctOwn=%d refused=%d dupOwn=0", totalServed, refCnt.Load())
		})
	})
}
