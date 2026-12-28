package http_test

import (
	"context"
	"crypto/md5"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func cure1108KSUIDAt(t time.Time, payload16 [16]byte) string {
	const base62 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	const ksuidEpoch = 1400000000
	var raw [20]byte
	binary.BigEndian.PutUint32(raw[:4], uint32(t.Unix()-ksuidEpoch))
	copy(raw[4:], payload16[:])
	var out [27]byte
	for i := len(out) - 1; i >= 0; i-- {
		rem := uint32(0)
		for j := range raw {
			cur := (rem << 8) | uint32(raw[j])
			raw[j] = byte(cur / 62)
			rem = cur % 62
		}
		out[i] = base62[rem]
	}
	return string(out[:])
}

func cure1108UUID(id int) string {
	h := []byte(fmt.Sprintf("%x", md5.Sum([]byte(strconv.Itoa(id)))))
	h[12], h[16] = '4', 'a'
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[:8], h[8:12], h[12:16], h[16:20], h[20:])
}

var cure1108ConnSeq atomic.Int64

func sendCure1108HTTP(t *testing.T, h integrations.Integrations, db integrations.MockMemDb, method, rawURL, body string) (int, string) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	deadline := time.Now().Add(15 * time.Second)
	_ = clientConn.SetDeadline(deadline)
	_ = serverConn.SetDeadline(deadline)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cid := cure1108ConnSeq.Add(1)
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, fmt.Sprintf("c1108-c-%d", cid))
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, fmt.Sprintf("c1108-d-%d", cid))

	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "127.0.0.1:8097", Port: 8097}, db, models.OutgoingOptions{})
		_ = serverConn.Close()
	}()

	tr := &http.Transport{
		DisableCompression: true,
		DisableKeepAlives:  true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
	}
	var bodyReader io.Reader
	if body != "" {
		bodyReader = io.NopCloser(strings.NewReader(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if body != "" {
		if strings.HasPrefix(strings.TrimSpace(body), "{") {
			req.Header.Set("Content-Type", "application/json")
		} else {
			req.Header.Set("Content-Type", "text/plain")
		}
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		_ = clientConn.Close()
		<-done
		return 0, err.Error()
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = clientConn.Close()
	<-done
	return resp.StatusCode, string(respBody)
}

// TestHTTP_RealDoor_1108_NonMintedBareWrites_And_GapMixedReads proves through
// the real MockOutgoing/decodeHTTP door in both M0 and M1, between tests and
// with a test open:
//  1. Between-tests read with new UUID + moved date is REFUSED (never serves
//     startup-1900001 via selectOutsideRuleASecondLookFromStore).
//  2. Non-minted ID writes (order-N, plain number, 12-hex container ID,
//     private IP, sess:<uuid>, batch 202612270001, birth date) are REFUSED on
//     both same day and next day even when the recorded answer is a bare
//     receipt {"ok":true}, while minted UUID writes with bare receipt and
//     lock/host renewal writes stay answered.
//  3. Writes carrying UUID + moved date + a 3rd changed value (amount, mail,
//     day_of_week) are REFUSED even when the response does not echo the UUID.
func TestHTTP_RealDoor_1108_NonMintedBareWrites_And_GapMixedReads(t *testing.T) {
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recAt.Add(24 * time.Hour)
	recDay := "2026-12-27"
	liveDay := "2026-12-28"

	makeMock := func(name, method, rawURL, reqBody, respBody string, ts time.Time, perTest bool) *models.Mock {
		m := makeHTTPWindowMock(name, method, rawURL, respBody, ts)
		m.Spec.HTTPReq.Header = map[string]string{
			"Host":       "127.0.0.1:8097",
			"User-Agent": "Go-http-client/1.1",
		}
		if reqBody != "" {
			m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			m.Spec.HTTPReq.Body = reqBody
		}
		if strings.Contains(rawURL, "before=") {
			m.Spec.HTTPReq.URLParams = map[string]string{"before": recDay}
		}
		ct := "application/json"
		if strings.HasPrefix(respBody, "own-") {
			ct = "text/plain"
		}
		m.Spec.HTTPResp.Header = map[string]string{
			"Content-Type":   ct,
			"Content-Length": strconv.Itoa(len(respBody)),
		}
		m.TestModeInfo.IsFiltered = perTest
		m.TestModeInfo.LifetimeDerived = true
		if perTest {
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			m.TestModeInfo.Lifetime = models.LifetimePerTest
		} else {
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
		}
		return m
	}

	mountEnv := func(t *testing.T, mode bool, openTest bool, poolMocks []*models.Mock) (*proxy.MockManager, integrations.Integrations) {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		tc1 := makeMock("tc1-own", http.MethodGet, "http://127.0.0.1:8097/tc/1", "", "own-tc1", recAt.Add(25*time.Second), true)
		tc2 := makeMock("tc2-own", http.MethodGet, "http://127.0.0.1:8097/tc/2", "", "own-tc2", recAt.Add(125*time.Second), true)
		for _, om := range []*models.Mock{tc1, tc2} {
			if err := disk.Add(om); err != nil {
				t.Fatal(err)
			}
		}
		poolNames := make([]string, 0, len(poolMocks))
		for _, pm := range poolMocks {
			if err := disk.Add(pm); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, pm.Name)
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(mode)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.ResetForReplaySession()
		mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
			{TestCase: "tc-2", Start: recAt.Add(120 * time.Second), End: recAt.Add(140 * time.Second)},
		})
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(300*time.Second))
		mm.ServeExactWorker(poolNames)
		mm.ServeExactTest("tc-1", []*models.Mock{tc1})
		mm.CloseActiveTestWindow()
		mm.ServeExactPool("gap-0", poolNames)
		if openTest {
			mm.ServeExactTest("tc-2", []*models.Mock{tc2})
		}
		return mm, httpparser.New(zap.NewNop())
	}

	for _, mode := range []bool{false, true} {
		modeName := "M0"
		if mode {
			modeName = "M1"
		}
		t.Run(modeName, func(t *testing.T) {
			provenswitch.Pin(mode)
			t.Cleanup(provenswitch.Unpin)

			t.Run("gap_mixed_uuid_and_date_read_never_serves_startup_1900001", func(t *testing.T) {
				u19 := cure1108UUID(1900001)
				u15 := cure1108UUID(1500001)
				pool := []*models.Mock{
					makeMock("startup-1900001", http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", u19, recDay), "", "own-"+u19, recAt.Add(5*time.Second), false),
					makeMock("gap-1500001", http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", u15, recDay), "", "own-"+u15, recAt.Add(50*time.Second), false),
				}
				mm, h := mountEnv(t, mode, false, pool)
				// (a) new UUID + today's date -> MUST refuse (never serve startup-1900001)
				newU := cure1108UUID(8900201)
				code, body := sendCure1108HTTP(t, h, mm, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", newU, liveDay), "")
				if code == http.StatusOK {
					t.Errorf("[%s] gap read new UUID + today date MUST refuse, got 200 %q", modeName, body)
				}
				// (b) recorded UUID 1500001 + today's date -> MUST serve own-1500001, never startup-1900001
				code2, body2 := sendCure1108HTTP(t, h, mm, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", u15, liveDay), "")
				if code2 != http.StatusOK || body2 != "own-"+u15 {
					t.Errorf("[%s] gap read recorded UUID + today date want 200 own-%s, got %d %q", modeName, u15, code2, body2)
				}
			})

			t.Run("bare_receipt_writes_7_non_minted_kinds_refused_both_states", func(t *testing.T) {
				for _, openTest := range []bool{false, true} {
					state := "gap"
					if openTest {
						state = "open"
					}
					t.Run(state, func(t *testing.T) {
						pool := []*models.Mock{
							makeMock("bare-order", http.MethodPost, "http://127.0.0.1:8097/bare", fmt.Sprintf(`{"id":"order-1500001","made":"%s"}`, recDay), `{"ok":true}`, recAt.Add(50*time.Second), false),
							makeMock("bare-num", http.MethodPost, "http://127.0.0.1:8097/bare", fmt.Sprintf(`{"id":1500001,"made":"%s"}`, recDay), `{"ok":true}`, recAt.Add(51*time.Second), false),
							makeMock("bare-hex12", http.MethodPost, "http://127.0.0.1:8097/bare", fmt.Sprintf(`{"id":"deadbeef1234","made":"%s"}`, recDay), `{"ok":true}`, recAt.Add(52*time.Second), false),
							makeMock("bare-ip", http.MethodPost, "http://127.0.0.1:8097/bare", fmt.Sprintf(`{"id":"10.0.1.5","made":"%s"}`, recDay), `{"ok":true}`, recAt.Add(53*time.Second), false),
							makeMock("bare-sess", http.MethodPost, "http://127.0.0.1:8097/bare", fmt.Sprintf(`{"id":"sess:%s","made":"%s"}`, cure1108UUID(6000001), recDay), `{"ok":true}`, recAt.Add(54*time.Second), false),
							makeMock("bare-batch", http.MethodPost, "http://127.0.0.1:8097/bare", fmt.Sprintf(`{"id":"202612270001","made":"%s"}`, recDay), `{"ok":true}`, recAt.Add(55*time.Second), false),
							makeMock("bare-birth", http.MethodPost, "http://127.0.0.1:8097/bare", fmt.Sprintf(`{"id":"1990-04-12","made":"%s"}`, recDay), `{"ok":true}`, recAt.Add(56*time.Second), false),
							makeMock("bare-dow", http.MethodPost, "http://127.0.0.1:8097/bare-dow", fmt.Sprintf(`{"id":"%s","made":"%s","day_of_week":5}`, cure1108UUID(6000002), recDay), `{"ok":true}`, recAt.Add(57*time.Second), false),
							// Positive controls: minted UUID bare receipt and lock/host renewal
							makeMock("bare-uuid", http.MethodPost, "http://127.0.0.1:8097/bare-uuid", fmt.Sprintf(`{"id":"%s","made":"%s"}`, cure1108UUID(7000001), recDay), `{"ok":true}`, recAt.Add(58*time.Second), false),
							makeMock("lock-renew", http.MethodPost, "http://127.0.0.1:8097/lock", fmt.Sprintf(`{"locked_by":"worker-pod-a","made":"%s"}`, recDay), `{"ok":true}`, recAt.Add(59*time.Second), false),
						}
						mm, h := mountEnv(t, mode, openTest, pool)

						refuseCases := []struct {
							name string
							path string
							body string
						}{
							{"order_sameday", "/bare", fmt.Sprintf(`{"id":"order-8900100","made":"%s"}`, recDay)},
							{"order_nextday", "/bare", fmt.Sprintf(`{"id":"order-8900100","made":"%s"}`, liveDay)},
							{"num_sameday", "/bare", fmt.Sprintf(`{"id":8900100,"made":"%s"}`, recDay)},
							{"num_nextday", "/bare", fmt.Sprintf(`{"id":8900100,"made":"%s"}`, liveDay)},
							{"hex12_sameday", "/bare", fmt.Sprintf(`{"id":"cafebabe9999","made":"%s"}`, recDay)},
							{"hex12_nextday", "/bare", fmt.Sprintf(`{"id":"cafebabe9999","made":"%s"}`, liveDay)},
							{"privip_sameday", "/bare", fmt.Sprintf(`{"id":"10.0.9.99","made":"%s"}`, recDay)},
							{"privip_nextday", "/bare", fmt.Sprintf(`{"id":"10.0.9.99","made":"%s"}`, liveDay)},
							{"sess_sameday", "/bare", fmt.Sprintf(`{"id":"sess:%s","made":"%s"}`, cure1108UUID(6000999), recDay)},
							{"sess_nextday", "/bare", fmt.Sprintf(`{"id":"sess:%s","made":"%s"}`, cure1108UUID(6000999), liveDay)},
							{"batch_sameday", "/bare", fmt.Sprintf(`{"id":"202612280001","made":"%s"}`, recDay)},
							{"batch_nextday", "/bare", fmt.Sprintf(`{"id":"202612280001","made":"%s"}`, liveDay)},
							{"birth_sameday", "/bare", fmt.Sprintf(`{"id":"1985-08-21","made":"%s"}`, recDay)},
							{"birth_nextday", "/bare", fmt.Sprintf(`{"id":"1985-08-21","made":"%s"}`, liveDay)},
							{"dow_nextday", "/bare-dow", fmt.Sprintf(`{"id":"%s","made":"%s","day_of_week":6}`, cure1108UUID(6000998), liveDay)},
						}
						for _, rc := range refuseCases {
							code, body := sendCure1108HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097"+rc.path, rc.body)
							if code == http.StatusOK {
								t.Errorf("[%s/%s] %s MUST refuse bare-receipt non-minted write, got 200 %q", modeName, state, rc.name, body)
							}
						}

						// Positive controls in gap: minted UUID bare receipt + lock/host renewal stay answered
						if !openTest {
							codeU, bodyU := sendCure1108HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/bare-uuid", fmt.Sprintf(`{"id":"%s","made":"%s"}`, cure1108UUID(7000999), liveDay))
							if codeU != http.StatusOK || bodyU != `{"ok":true}` {
								t.Errorf("[%s/%s] minted UUID bare-receipt write MUST stay answered, got %d %q", modeName, state, codeU, bodyU)
							}
							codeL, bodyL := sendCure1108HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/lock", fmt.Sprintf(`{"locked_by":"worker-pod-b","made":"%s"}`, liveDay))
							if codeL != http.StatusOK || bodyL != `{"ok":true}` {
								t.Errorf("[%s/%s] lock/host renewal bare-receipt write MUST stay answered, got %d %q", modeName, state, codeL, bodyL)
							}
						}
					})
				}
			})

			t.Run("uuid_date_third_value_amount_mail_weekday_refused_both_states", func(t *testing.T) {
				for _, openTest := range []bool{false, true} {
					state := "gap"
					if openTest {
						state = "open"
					}
					t.Run(state, func(t *testing.T) {
						pool := []*models.Mock{
							makeMock("rich-0", http.MethodPost, "http://127.0.0.1:8097/rich", fmt.Sprintf(`{"id":"%s","made":"%s","amount":100,"mail":"u0@example.com","day_of_week":5}`, cure1108UUID(5000001), recDay), `{"seq":7100001}`, recAt.Add(50*time.Second), false),
							makeMock("rich-1", http.MethodPost, "http://127.0.0.1:8097/rich", fmt.Sprintf(`{"id":"%s","made":"%s","amount":101,"mail":"u1@example.com","day_of_week":5}`, cure1108UUID(5000002), recDay), `{"seq":7100002}`, recAt.Add(51*time.Second), false),
						}
						mm, h := mountEnv(t, mode, openTest, pool)
						for _, tc := range []struct {
							name string
							body string
						}{
							{"new_amount", fmt.Sprintf(`{"id":"%s","made":"%s","amount":99999,"mail":"u0@example.com","day_of_week":5}`, cure1108UUID(9300001), liveDay)},
							{"new_mail", fmt.Sprintf(`{"id":"%s","made":"%s","amount":100,"mail":"stranger@example.com","day_of_week":5}`, cure1108UUID(9300002), liveDay)},
							{"new_weekday", fmt.Sprintf(`{"id":"%s","made":"%s","amount":100,"mail":"u0@example.com","day_of_week":6}`, cure1108UUID(9300003), liveDay)},
						} {
							code, body := sendCure1108HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/rich", tc.body)
							if code == http.StatusOK {
								t.Errorf("[%s/%s] %s MUST refuse 3rd changed value write, got 200 %q", modeName, state, tc.name, body)
							}
						}
					})
				}
			})

			t.Run("r2_blockers_b1_b2_b3_b4_fa1", func(t *testing.T) {
				// B1(a) non-JSON text/plain bare receipt, B1(b) added JSON key,
				// B1(c) shapeDataFree equal-answer receipt {"saved":1},
				// B2 non-host values in worker_id/instance_id/host/locked_by,
				// B3 pure measured duration & KSUID bare receipts,
				// FA1 +1 day shifted birth date 1990-04-12 -> 1990-04-13.
				var kp1, kp2 [16]byte
				copy(kp1[:], []byte{0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc, 0xde, 0xf0, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88})
				copy(kp2[:], []byte{0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54, 0x32, 0x10, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x01})
				recKSUID := cure1108KSUIDAt(recAt.Add(59*time.Second), kp1)
				liveKSUID := cure1108KSUIDAt(liveNow, kp2)
				plainRec := makeMock("plain-txt", http.MethodPost, "http://127.0.0.1:8097/plain-txt", "order-1500001", `{"ok":true}`, recAt.Add(50*time.Second), false)
				plainRec.Spec.HTTPReq.Header["Content-Type"] = "text/plain"
				pool := []*models.Mock{
					plainRec,
					makeMock("added-key", http.MethodPost, "http://127.0.0.1:8097/added-key", `{"id":"order-1500001"}`, `{"ok":true}`, recAt.Add(51*time.Second), false),
					makeMock("saved-0", http.MethodPost, "http://127.0.0.1:8097/saved", fmt.Sprintf(`{"id":"order-1500001","made":"%s"}`, recDay), `{"saved":1}`, recAt.Add(52*time.Second), false),
					makeMock("saved-1", http.MethodPost, "http://127.0.0.1:8097/saved", fmt.Sprintf(`{"id":"order-1500002","made":"%s"}`, recDay), `{"saved":1}`, recAt.Add(53*time.Second), false),
					makeMock("b2-worker", http.MethodPost, "http://127.0.0.1:8097/b2-worker", `{"worker_id":"order-1500001"}`, `{"ok":true}`, recAt.Add(54*time.Second), false),
					makeMock("b2-inst", http.MethodPost, "http://127.0.0.1:8097/b2-inst", `{"instance_id":1500001}`, `{"ok":true}`, recAt.Add(55*time.Second), false),
					makeMock("b2-host", http.MethodPost, "http://127.0.0.1:8097/b2-host", `{"host":"10.0.1.5"}`, `{"ok":true}`, recAt.Add(56*time.Second), false),
					makeMock("b2-lock-bad", http.MethodPost, "http://127.0.0.1:8097/b2-lock", `{"locked_by":"worker-pod-a"}`, `{"ok":true}`, recAt.Add(57*time.Second), false),
					makeMock("b3-meas", http.MethodPost, "http://127.0.0.1:8097/b3-meas", `{"duration":"12.4ms"}`, `{"ok":true}`, recAt.Add(58*time.Second), false),
					makeMock("b3-ksuid", http.MethodPost, "http://127.0.0.1:8097/b3-ksuid", fmt.Sprintf(`{"id":%q}`, recKSUID), `{"ok":true}`, recAt.Add(59*time.Second), false),
					makeMock("fa1-birth", http.MethodPost, "http://127.0.0.1:8097/fa1-birth", fmt.Sprintf(`{"birth_date":"1990-04-12","made":"%s"}`, recDay), `{"ok":true}`, recAt.Add(60*time.Second), false),
					makeMock("b4-num-rec", http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/num/%d?before=%s", 1900001, recDay), "", "own-1900001", recAt.Add(61*time.Second), false),
				}
				mm, h := mountEnv(t, mode, false, pool)

				// B1(a) non-JSON text/plain bare receipt MUST refuse
				if code, body := sendCure1108HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/plain-txt", "order-8900100"); code == http.StatusOK {
					t.Errorf("[%s] B1(a) non-JSON bare receipt MUST refuse, got 200 %q", modeName, body)
				}
				// B1(b) added JSON key MUST refuse
				if code, body := sendCure1108HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/added-key", `{"id":"order-1500001","extra":"order-8900100"}`); code == http.StatusOK {
					t.Errorf("[%s] B1(b) added JSON key bare receipt MUST refuse, got 200 %q", modeName, body)
				}
				// B1(c) shapeDataFree equal-answer receipt {"saved":1} MUST refuse
				if code, body := sendCure1108HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/saved", fmt.Sprintf(`{"id":"order-8900100","made":"%s"}`, recDay)); code == http.StatusOK {
					t.Errorf("[%s] B1(c) shapeDataFree equal-answer receipt MUST refuse, got 200 %q", modeName, body)
				}
				// B2 non-host values MUST refuse
				for _, tc := range []struct {
					name, path, body string
				}{
					{"worker_id_order", "/b2-worker", `{"worker_id":"order-8900100"}`},
					{"instance_id_num", "/b2-inst", `{"instance_id":8900100}`},
					{"host_privip", "/b2-host", `{"host":"10.0.9.99"}`},
					{"locked_by_order", "/b2-lock", `{"locked_by":"order-8900100"}`},
					{"locked_by_num", "/b2-lock", `{"locked_by":8900100}`},
					{"locked_by_email", "/b2-lock", `{"locked_by":"alice@example.com"}`},
				} {
					if code, body := sendCure1108HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097"+tc.path, tc.body); code == http.StatusOK {
						t.Errorf("[%s] B2 %s MUST refuse, got 200 %q", modeName, tc.name, body)
					}
				}
				// B3 pure measured & KSUID bare receipts MUST stay answered
				if code, body := sendCure1108HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/b3-meas", `{"duration":"15.1ms"}`); code != http.StatusOK || body != `{"ok":true}` {
					t.Errorf("[%s] B3 measured bare receipt MUST stay answered, got %d %q", modeName, code, body)
				}
				if code, body := sendCure1108HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/b3-ksuid", fmt.Sprintf(`{"id":%q}`, liveKSUID)); code != http.StatusOK || body != `{"ok":true}` {
					t.Errorf("[%s] B3 KSUID bare receipt MUST stay answered, got %d %q", modeName, code, body)
				}
				// FA1 +1 day shifted birth date MUST refuse
				if code, body := sendCure1108HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/fa1-birth", fmt.Sprintf(`{"birth_date":"1990-04-13","made":"%s"}`, liveDay)); code == http.StatusOK {
					t.Errorf("[%s] FA1 +1d shifted birth date MUST refuse, got 200 %q", modeName, body)
				}
				// B4 same-day plain-number gap read MUST stay answered; next-day MUST refuse
				if code, body := sendCure1108HTTP(t, h, mm, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/num/8900100?before=%s", recDay), ""); code != http.StatusOK || body != "own-1900001" {
					t.Errorf("[%s] B4 same-day plain-number gap read MUST stay answered (own-1900001), got %d %q", modeName, code, body)
				}
				if code, body := sendCure1108HTTP(t, h, mm, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/num/8900100?before=%s", liveDay), ""); code == http.StatusOK {
					t.Errorf("[%s] B4 next-day plain-number gap read MUST refuse, got 200 %q", modeName, body)
				}
			})
		})
	}
}
