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

// TestHTTP_OpenOwnCustomerWithNewListRequestID verifies that when a test is
// open on a >256-recording JSON-array route and live calls ask for the open
// test's own recorded customer UUIDs while carrying a new request UUID inside a
// JSON array ("request_ids":["<new>"]), each of the open test's own recordings
// is served once for its matching customer (never hard-refused 0/5 and never
// handed to another customer), both when the disk-loaded per-test mock carries
// IsFiltered=false (as on YAML unmarshal) and when the same customer UUID also
// appears in an outside recording. Meanwhile, a recorded outside-only customer
// with a new list request UUID is still refused and never steals an open test's
// own recording.
func TestHTTP_OpenOwnCustomerWithNewListRequestID(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveSameDay := base.Add(2 * time.Hour)
	const (
		urlFind   = "http://127.0.0.1:8097/own/find"
		recDay    = "2026-12-29"
		numPauses = 5
		perPause  = 60 // 300 outside recordings (>256)
		numOwn    = 5
		burstN    = 200
	)

	mkUUID := func(prefix string, i int) string {
		return fmt.Sprintf("%s-4444-4444-8444-%012x", prefix, i)
	}
	mkBody := func(reqUUID, custUUID string) string {
		return fmt.Sprintf(
			`{"request_ids":[%q],"customer":%q,"filters":[{"field":"created_at","op":"gte","value":%q},{"field":"status","op":"eq","value":"open"}]}`,
			reqUUID, custUUID, recDay,
		)
	}
	t4OwnTS := func(j int) time.Time {
		return base.Add(time.Duration(3*60+22)*time.Second + time.Duration(j)*5*time.Millisecond)
	}
	pauseTS := func(p, j int) time.Time {
		return base.Add(time.Duration((p-1)*60+45)*time.Second + time.Duration(j)*2*time.Millisecond)
	}

	ownCusts := make([]string, numOwn)
	for j := 0; j < numOwn; j++ {
		ownCusts[j] = mkUUID("f68ec4f0", j+1)
	}

	buildMocks := func(clearDiskIsFiltered bool, duplicateOwnInOutside bool) (outside, own []*models.Mock) {
		outside = make([]*models.Mock, 0, numPauses*perPause+numOwn)
		for p := 1; p <= numPauses; p++ {
			for j := 0; j < perPause; j++ {
				seq := (p-1)*perPause + j + 1
				cust := mkUUID("15000001", seq)
				reqU := mkUUID("60000001", seq)
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("out-p%d-%03d", p, j), http.MethodPost,
					urlFind, "", mkBody(reqU, cust), "own-"+cust,
					pauseTS(p, j), false,
				))
			}
		}
		if duplicateOwnInOutside {
			for j := 0; j < numOwn; j++ {
				cust := ownCusts[j]
				reqU := mkUUID("60009999", j+1)
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("out-dup-own-%d", j), http.MethodPost,
					urlFind, "", mkBody(reqU, cust), "out-dup-"+cust,
					pauseTS(1, perPause+j), false,
				))
			}
		}
		own = make([]*models.Mock, 0, numOwn)
		for j := 0; j < numOwn; j++ {
			cust := ownCusts[j]
			reqU := mkUUID("994947c5", j+1)
			m := makeR5ProdMock(
				fmt.Sprintf("own-%d", j), http.MethodPost,
				urlFind, "", mkBody(reqU, cust), "own-"+cust,
				t4OwnTS(j), true,
			)
			if clearDiskIsFiltered {
				// Simulate YAML-unmarshaled perTest recordings on DiskMocks where
				// TestModeInfo.IsFiltered is false while lifetime is perTest and the
				// mock lies inside the test's recorded window.
				m.TestModeInfo.IsFiltered = false
				m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			}
			own = append(own, m)
		}
		return outside, own
	}

	assertSeqOwn40 := func(t *testing.T, label string, send func(seq int) (int, string, string)) {
		t.Helper()
		okCnt := 0
		refCnt := 0
		wrongCnt := 0
		seen := make(map[string]int, numOwn)
		for seq := 0; seq < 40; seq++ {
			wantCust := ownCusts[seq%numOwn]
			wantBody := "own-" + wantCust
			code, mk, rb := send(seq)
			rb = strings.TrimSpace(rb)
			switch {
			case code == http.StatusOK && rb == wantBody:
				okCnt++
				seen[wantCust]++
			case code == http.StatusBadGateway:
				refCnt++
			default:
				wrongCnt++
				t.Errorf("[%s] seq=%d want 200 %q or 502, got code=%d mk=%q rb=%q", label, seq, wantBody, code, mk, rb)
			}
		}
		if okCnt != numOwn || len(seen) != numOwn || refCnt != 40-numOwn || wrongCnt != 0 {
			t.Fatalf("[%s] 1x40 want ok=%d distinct=%d ref=%d wrong=0; got ok=%d distinct=%d ref=%d wrong=%d",
				label, numOwn, numOwn, 40-numOwn, okCnt, len(seen), refCnt, wrongCnt)
		}
	}

	assertBurstOwn200 := func(t *testing.T, label string, send func(cid int) (int, string, string)) {
		t.Helper()
		var wg sync.WaitGroup
		var mu sync.Mutex
		seen := make(map[string]int, numOwn)
		var okCnt, refCnt, wrongCnt atomic.Int32
		firstErr := make(chan string, 1)
		note := func(s string) {
			select {
			case firstErr <- s:
			default:
			}
		}
		start := make(chan struct{})
		for cid := 0; cid < burstN; cid++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				wantCust := ownCusts[id%numOwn]
				wantBody := "own-" + wantCust
				code, mk, rb := send(id)
				rb = strings.TrimSpace(rb)
				switch {
				case code == http.StatusOK && rb == wantBody:
					okCnt.Add(1)
					mu.Lock()
					seen[wantCust]++
					mu.Unlock()
				case code == http.StatusBadGateway:
					refCnt.Add(1)
				default:
					wrongCnt.Add(1)
					note(fmt.Sprintf("cid=%d want %q got code=%d mk=%q rb=%q", id, wantBody, code, mk, rb))
				}
			}(cid)
		}
		close(start)
		wg.Wait()
		dup := 0
		for _, c := range seen {
			if c > 1 {
				dup += c - 1
			}
		}
		if int(okCnt.Load()) != numOwn || len(seen) != numOwn || dup != 0 ||
			int(refCnt.Load()) != burstN-numOwn || wrongCnt.Load() != 0 {
			detail := ""
			select {
			case detail = <-firstErr:
			default:
			}
			t.Fatalf("[%s] 200x1 want ok=%d distinct=%d dup=0 ref=%d wrong=0; got ok=%d distinct=%d dup=%d ref=%d wrong=%d detail=%s",
				label, numOwn, numOwn, burstN-numOwn, okCnt.Load(), len(seen), dup, refCnt.Load(), wrongCnt.Load(), detail)
		}
	}

	t.Run("disk_unfiltered_open_and_gap", func(t *testing.T) {
		outside, own := buildMocks(true, false)

		// Open test, sequential 1x40.
		mmSeq := buildR5MultiPauseEnv(t, base, liveSameDay, numPauses, outside, own, 4, true)
		hSeq := httpparser.New(zap.NewNop())
		assertSeqOwn40(t, "disk_unfiltered_open_1x40", func(seq int) (int, string, string) {
			cust := ownCusts[seq%numOwn]
			return sendR5HTTP(t, hSeq, mmSeq, http.MethodPost, urlFind, "", mkBody(mkUUID("65000001", seq+1), cust))
		})

		// Open test, concurrent 200x1.
		outside2, own2 := buildMocks(true, false)
		mm200 := buildR5MultiPauseEnv(t, base, liveSameDay, numPauses, outside2, own2, 4, true)
		h200 := httpparser.New(zap.NewNop())
		assertBurstOwn200(t, "disk_unfiltered_open_200x1", func(cid int) (int, string, string) {
			cust := ownCusts[cid%numOwn]
			return sendR5HTTP(t, h200, mm200, http.MethodPost, urlFind, "", mkBody(mkUUID("65000002", cid+1), cust))
		})

		// Between tests (gap): Test 4 is NOT open; all calls for Test 4's customers must refuse 502.
		outside3, own3 := buildMocks(true, false)
		mmGap := buildR5MultiPauseEnv(t, base, liveSameDay, numPauses, outside3, own3, 4, false)
		hGap := httpparser.New(zap.NewNop())
		for seq := 0; seq < 10; seq++ {
			cust := ownCusts[seq%numOwn]
			code, mk, rb := sendR5HTTP(t, hGap, mmGap, http.MethodPost, urlFind, "", mkBody(mkUUID("65000003", seq+1), cust))
			if code != http.StatusBadGateway {
				t.Fatalf("[disk_unfiltered_gap] seq=%d want 502, got code=%d mk=%q rb=%q", seq, code, mk, strings.TrimSpace(rb))
			}
		}
	})

	t.Run("own_customer_also_recorded_outside", func(t *testing.T) {
		outside, own := buildMocks(true, true)
		mmSeq := buildR5MultiPauseEnv(t, base, liveSameDay, numPauses, outside, own, 4, true)
		hSeq := httpparser.New(zap.NewNop())
		assertSeqOwn40(t, "dup_outside_open_1x40", func(seq int) (int, string, string) {
			cust := ownCusts[seq%numOwn]
			return sendR5HTTP(t, hSeq, mmSeq, http.MethodPost, urlFind, "", mkBody(mkUUID("65000004", seq+1), cust))
		})

		outside2, own2 := buildMocks(true, true)
		mm200 := buildR5MultiPauseEnv(t, base, liveSameDay, numPauses, outside2, own2, 4, true)
		h200 := httpparser.New(zap.NewNop())
		assertBurstOwn200(t, "dup_outside_open_200x1", func(cid int) (int, string, string) {
			cust := ownCusts[cid%numOwn]
			return sendR5HTTP(t, h200, mm200, http.MethodPost, urlFind, "", mkBody(mkUUID("65000005", cid+1), cust))
		})
	})

	t.Run("outside_only_customer_cannot_steal_open_own", func(t *testing.T) {
		outside, own := buildMocks(true, false)
		mm := buildR5MultiPauseEnv(t, base, liveSameDay, numPauses, outside, own, 4, true)
		h := httpparser.New(zap.NewNop())

		// 10 calls for recorded outside-only customers with a new list request_id
		// must all refuse 502 and must never consume any of Test 4's own recordings.
		for i := 1; i <= 10; i++ {
			outCust := mkUUID("15000001", i)
			code, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlFind, "", mkBody(mkUUID("65000006", i), outCust))
			if code != http.StatusBadGateway {
				t.Fatalf("[outside_only_cust] i=%d cust=%s want 502, got code=%d mk=%q rb=%q",
					i, outCust, code, mk, strings.TrimSpace(rb))
			}
		}
		// All 5 of Test 4's own recordings must still be intact and served once each.
		for j := 0; j < numOwn; j++ {
			cust := ownCusts[j]
			want := "own-" + cust
			code, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlFind, "", mkBody(mkUUID("65000007", j+1), cust))
			if code != http.StatusOK || strings.TrimSpace(rb) != want {
				t.Fatalf("[outside_only_cust/own_intact] j=%d want 200 %q, got code=%d mk=%q rb=%q",
					j, want, code, mk, strings.TrimSpace(rb))
			}
		}
	})

	t.Run("disk_all_on_disk_isfiltered_false_open_1x40_and_200x1", func(t *testing.T) {
		// Reproduce production stagedAllOnDisk where RangeAllRecordedSetByKeys
		// loads perTest recordings directly from DiskMocks with IsFiltered=false
		// while MockManager knows they belong to Test 4's recorded window.
		// Without checking OutsideEveryTestRecordingChecker before IsFiltered in
		// httpMockIsOutsideForBucket, Test 4's own customer UUIDs are dumped into
		// routeIdx.knownNonSpecialUUIDs instead of otherTestSingleUUIDOwners.
		runCase := func(t *testing.T, concurrent bool) {
			t.Helper()
			outside, own := buildMocks(true, false)
			mm := buildR5MultiPauseEnv(t, base, liveSameDay, numPauses, outside, own, 4, true)
			// Build a fresh disk-only recording source where every returned mock
			// copy has IsFiltered=false (exact YAML-unmarshal shape on disk).
			diskAll := make([]*models.Mock, 0, len(outside)+len(own))
			diskAll = append(diskAll, outside...)
			diskAll = append(diskAll, own...)
			mm.SetRecordingSource(func(kind models.Kind, _ []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
				if kind != models.HTTP {
					return nil
				}
				for _, src := range diskAll {
					cp := *src
					cp.TestModeInfo.IsFiltered = false
					if !visit(cp.Name, func() (*models.Mock, error) { return &cp, nil }) {
						break
					}
				}
				return nil
			})
			// Ensure httpMockIsOutsideForBucket (exercised via route index build)
			// keeps own-0..own-4 out of outside knownNonSpecialUUIDs even when
			// IsFiltered=false on disk.
			if _, ok := any(mm).(integrations.OutsideEveryTestRecordingChecker); !ok {
				t.Fatalf("expected *proxy.MockManager to implement OutsideEveryTestRecordingChecker")
			}
			h := httpparser.New(zap.NewNop())
			if !concurrent {
				assertSeqOwn40(t, "disk_all_on_disk_1x40", func(seq int) (int, string, string) {
					cust := ownCusts[seq%numOwn]
					return sendR5HTTP(t, h, mm, http.MethodPost, urlFind, "", mkBody(mkUUID("65000011", seq+1), cust))
				})
			} else {
				assertBurstOwn200(t, "disk_all_on_disk_200x1", func(cid int) (int, string, string) {
					cust := ownCusts[cid%numOwn]
					return sendR5HTTP(t, h, mm, http.MethodPost, urlFind, "", mkBody(mkUUID("65000012", cid+1), cust))
				})
			}
		}
		runCase(t, false)
		runCase(t, true)
	})

	t.Run("single_own_customer_burst_does_not_steal_siblings", func(t *testing.T) {
		outside, own := buildMocks(true, false)
		mm := buildR5MultiPauseEnv(t, base, liveSameDay, numPauses, outside, own, 4, true)
		h := httpparser.New(zap.NewNop())

		// 20 sequential calls for ownCusts[0] only: 1st succeeds, 2..20 refuse
		// without stealing own-1..own-4.
		want0 := "own-" + ownCusts[0]
		for i := 0; i < 20; i++ {
			code, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlFind, "", mkBody(mkUUID("65000008", i+1), ownCusts[0]))
			if i == 0 {
				if code != http.StatusOK || strings.TrimSpace(rb) != want0 {
					t.Fatalf("[single_cust_burst] call 0 want 200 %q, got code=%d mk=%q rb=%q", want0, code, mk, strings.TrimSpace(rb))
				}
			} else if code != http.StatusBadGateway {
				t.Fatalf("[single_cust_burst] call %d want 502 (must not steal sibling own rows), got code=%d mk=%q rb=%q",
					i, code, mk, strings.TrimSpace(rb))
			}
		}
		// Remaining 4 sibling own customers must each still get their own row.
		for j := 1; j < numOwn; j++ {
			cust := ownCusts[j]
			want := "own-" + cust
			code, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlFind, "", mkBody(mkUUID("65000009", j), cust))
			if code != http.StatusOK || strings.TrimSpace(rb) != want {
				t.Fatalf("[single_cust_burst/sibling] j=%d want 200 %q, got code=%d mk=%q rb=%q",
					j, want, code, mk, strings.TrimSpace(rb))
			}
		}
	})
}
