package http_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func makeHTTPCappedOriginSnapshot(t *testing.T, base time.Time) *integrations.OriginIndexSnapshot {
	t.Helper()
	b := integrations.NewOriginIndexBuilderWithLimit(1024)
	var sb strings.Builder
	sb.WriteString(`{"ids":[`)
	for j := 0; j < 200; j++ {
		if j > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `"httpcap%06d"`, j)
	}
	sb.WriteString(`]}`)
	b.AddMock(&models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "http-cap-prefix-known",
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://127.0.0.1/known",
				Body:   `{"took":"15.2ms","access_token":"tok_live_rotated_prefix_999999999999"}`,
			},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"known_id":"77777777-7777-4777-8777-777777777777","access_token":"tok_live_rotated_prefix_999999999999"}`},
			ReqTimestampMock: base,
			ResTimestampMock: base.Add(time.Microsecond),
		},
	}, "")
	for i := 0; i < 4; i++ {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		b.AddMock(&models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    fmt.Sprintf("http-cap-trip-%d", i),
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://127.0.0.1/c/%d", i)},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: sb.String()},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Microsecond),
			},
		}, "")
	}
	snap := b.Freeze()
	if !snap.Incomplete() || !snap.BudgetExceeded() {
		t.Fatalf("expected budget-exceeded incomplete snapshot, got incomplete=%v exceeded=%v", snap.Incomplete(), snap.BudgetExceeded())
	}
	return snap
}

// TestHTTP_OriginIndexBudgetCap_OutsideClockPollsAndUUIDReads verifies that
// once the set-wide origin index stops at its build-table limit
// (OriginIndexComplete == false):
//  1. Between-tests outbox timer polls with different recorded timestamps
//     advance r1 -> r2 -> r3 -> r3 instead of failing.
//  2. Outside GET reads keyed by a fresh UUID stay served.
//  3. Outside GET reads for an unrecorded opaque key stay refused.
//  4. Inside an open test, recorded reads and fresh-UUID writes keep answering.
func TestHTTP_OriginIndexBudgetCap_OutsideClockPollsAndUUIDReads(t *testing.T) {
	recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveNow := recBase.Add(24 * time.Hour)
	w1Start, w1End := recBase.Add(20*time.Second), recBase.Add(30*time.Second)
	cappedSnap := makeHTTPCappedOriginSnapshot(t, recBase)

	mkMock := func(name string, lifetime models.Lifetime, ts time.Time, method, rawURL, reqBody, respBody string) *models.Mock {
		hdr := map[string]string{"Host": "svc.internal:8080"}
		if reqBody != "" {
			hdr["Content-Type"] = "application/json"
			hdr["Content-Length"] = strconv.Itoa(len(reqBody))
		}
		var urlParams map[string]string
		if parsed, err := url.Parse(rawURL); err == nil && len(parsed.Query()) > 0 {
			urlParams = make(map[string]string, len(parsed.Query()))
			for k, vs := range parsed.Query() {
				if len(vs) > 0 {
					urlParams[k] = vs[0]
				}
			}
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "HTTP"},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method(method),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        rawURL,
					URLParams:  urlParams,
					Header:     hdr,
					Body:       reqBody,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type":   "application/json",
						"Content-Length": strconv.Itoa(len(respBody)),
					},
					Body: respBody,
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(5 * time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: lifetime,
			},
		}
	}

	sendWire := func(t *testing.T, mm *proxy.MockManager, rawReq string) (int, string, error) {
		t.Helper()
		clientConn, serverConn := net.Pipe()
		deadline := time.Now().Add(10 * time.Second)
		_ = clientConn.SetDeadline(deadline)
		_ = serverConn.SetDeadline(deadline)
		parser := httpparser.New(zap.NewNop())
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "cap-client")
		ctx = context.WithValue(ctx, models.DestConnectionIDKey, "cap-dest")
		done := make(chan error, 1)
		go func() {
			done <- parser.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "svc.internal:8080"}, mm, models.OutgoingOptions{})
			_ = serverConn.Close()
		}()
		if _, err := io.WriteString(clientConn, rawReq); err != nil {
			cancel()
			_ = clientConn.Close()
			_ = serverConn.Close()
			<-done
			return 0, "", err
		}
		resp, readErr := http.ReadResponse(bufio.NewReader(clientConn), nil)
		var code int
		var body string
		if readErr == nil && resp != nil {
			code = resp.StatusCode
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			body = string(b)
		}
		_ = clientConn.Close()
		cancel()
		<-done
		return code, body, readErr
	}

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven+"/outbox_timer_polls_advance_under_capped_index", func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			recTimes := []string{
				"2026-12-25T10:00:31Z",
				"2026-12-25T10:00:32Z",
				"2026-12-25T10:00:33Z",
			}
			liveTimes := []string{
				"2026-12-26T10:00:31Z",
				"2026-12-26T10:00:32Z",
				"2026-12-26T10:00:33Z",
				"2026-12-26T10:00:34Z",
			}
			wantBodies := []string{`{"poll":1}`, `{"poll":2}`, `{"poll":3}`, `{"poll":3}`}

			var mocks []*models.Mock
			var names []string
			for i, rt := range recTimes {
				ts := w1End.Add(time.Duration(i+1) * time.Second)
				m := mkMock(
					fmt.Sprintf("http-outbox-%d", i+1),
					models.LifetimeSession,
					ts,
					"GET",
					"http://svc.internal:8080/outbox?next_attempt_at="+url.QueryEscape(rt),
					"",
					wantBodies[i],
				)
				mocks = append(mocks, m)
				names = append(names, m.Name)
			}

			var curLiveNow atomic.Int64
			curLiveNow.Store(liveNow.Add(31 * time.Second).UnixNano())
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return time.Unix(0, curLiveNow.Load()).UTC(), true })
			mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}})
			mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
				return cappedSnap, integrations.PrebuiltOriginIndexIncomplete
			})
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recBase.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, names)

			if integrations.OriginIndexComplete(mm) {
				t.Fatal("expected OriginIndexComplete(mm)=false with capped snapshot")
			}
			if opts := integrations.DynamicValOptions(mm, recBase); opts.OriginIndexComplete() || opts.IndexIncomplete || !opts.IndexBudgetCapped {
				t.Fatalf("outside capped snapshot: want complete=false incomplete=false capped=true, got complete=%v incomplete=%v capped=%v",
					opts.OriginIndexComplete(), opts.IndexIncomplete, opts.IndexBudgetCapped)
			}

			for i, lt := range liveTimes {
				curLiveNow.Store(liveNow.Add(time.Duration(31+i) * time.Second).UnixNano())
				raw := fmt.Sprintf("GET /outbox?next_attempt_at=%s HTTP/1.1\r\nHost: svc.internal:8080\r\nConnection: close\r\n\r\n", url.QueryEscape(lt))
				code, body, err := sendWire(t, mm, raw)
				if err != nil || code != 200 {
					t.Fatalf("outbox poll %d (%s): want 200, got code=%d body=%q err=%v", i+1, lt, code, body, err)
				}
				if proven == "" && body != wantBodies[i] {
					t.Fatalf("outbox poll %d (%s): want %s, got body=%q", i+1, lt, wantBodies[i], body)
				}
				if proven == "1" && !strings.HasPrefix(body, `{"poll":`) {
					t.Fatalf("outbox poll %d (%s): want valid poll body, got body=%q", i+1, lt, body)
				}
			}
		})

		t.Run("proven="+proven+"/outside_uuid_served_unknown_key_refused", func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			mUUID := mkMock("http-cap-uuid", models.LifetimeSession, recBase, "GET",
				"http://svc.internal:8080/events?req_id=550e8400-e29b-41d4-a716-446655440000&kind=click",
				"", `{"hit":"uuid"}`)
			mKv1 := mkMock("http-cap-kv1", models.LifetimeSession, recBase.Add(time.Millisecond), "GET",
				"http://svc.internal:8080/kv?k=ol:motd", "", `{"val":"hi"}`)
			mKv2 := mkMock("http-cap-kv2", models.LifetimeSession, recBase.Add(2*time.Millisecond), "GET",
				"http://svc.internal:8080/kv?k=ol:theme", "", `{"val":"dark"}`)

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
				return cappedSnap, integrations.PrebuiltOriginIndexIncomplete
			})
			mocks := []*models.Mock{mUUID, mKv1, mKv2}
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recBase.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{mUUID.Name, mKv1.Name, mKv2.Name})

			for i := 0; i < 3; i++ {
				liveID := "6ba7b810-9dad-41d1-80b4-" + strconv.FormatInt(400000000000+int64(i), 10)
				raw := fmt.Sprintf("GET /events?req_id=%s&kind=click HTTP/1.1\r\nHost: svc.internal:8080\r\nConnection: close\r\n\r\n", liveID)
				code, body, err := sendWire(t, mm, raw)
				if err != nil || code != 200 || body != `{"hit":"uuid"}` {
					t.Fatalf("outside uuid %d: want 200 hit, got code=%d body=%q err=%v", i+1, code, body, err)
				}
			}

			// Known customer UUID found in the frozen partial prefix still counts as known.
			optsOut := integrations.DynamicValOptions(mm, recBase)
			if optsOut.IsKnownValue == nil || !optsOut.IsKnownValue("77777777-7777-4777-8777-777777777777") {
				t.Fatal("expected partial-prefix UUID 77777777-... to count as known under capped index")
			}
			if v, _, _ := dynamicval.MatchValueVerdict("550e8400-e29b-41d4-a716-446655440000", "77777777-7777-4777-8777-777777777777", optsOut); v != dynamicval.VerdictDifferent {
				t.Fatalf("partial-prefix known UUID verdict = %v, want VerdictDifferent", v)
			}

			rawMiss := "GET /kv?k=ol:never HTTP/1.1\r\nHost: svc.internal:8080\r\nConnection: close\r\n\r\n"
			if code, body, err := sendWire(t, mm, rawMiss); err == nil && code == 200 {
				t.Fatalf("outside unknown key ol:never must stay refused under capped index, got 200 %q", body)
			}
		})

		t.Run("proven="+proven+"/prbatch_four_rows_under_capped_index", func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			// Row (3): write with a new app-made UUID between tests -> served.
			betweenWrite := mkMock("http-cap-between-write", models.LifetimeSession, w1End.Add(5*time.Second), "POST",
				"http://svc.internal:8080/outbox_log",
				`{"req_id":"550e8400-e29b-41d4-a716-446655440010","kind":"tick"}`,
				`{"between":"ok"}`)
			mmOut := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mmOut.Close)
			mmOut.SetExactMatching(true)
			mmOut.SeedRecordedWindows([]models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}})
			mmOut.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
				return cappedSnap, integrations.PrebuiltOriginIndexIncomplete
			})
			mmOut.SetMocksWithWindow(nil, []*models.Mock{betweenWrite}, models.BaseTime, recBase.Add(time.Hour))
			mmOut.ServeExactPool(models.PoolKeyNone, []string{betweenWrite.Name})
			bwBody := `{"req_id":"6ba7b810-9dad-41d1-80b4-500000000010","kind":"tick"}`
			rawBW := fmt.Sprintf("POST /outbox_log HTTP/1.1\r\nHost: svc.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(bwBody), bwBody)
			if code, body, err := sendWire(t, mmOut, rawBW); err != nil || code != 200 || body != `{"between":"ok"}` {
				t.Fatalf("row 3 (between-tests fresh UUID write): want 200 between ok, got code=%d body=%q err=%v", code, body, err)
			}

			// Rows (1), (2), (4) inside an open test.
			ownRead := mkMock("http-cap-own-read", models.LifetimePerTest, w1Start.Add(time.Second), "GET",
				"http://svc.internal:8080/own/1000001", "", `{"own":1000001}`)
			ownOne := mkMock("http-cap-own-one", models.LifetimePerTest, w1Start.Add(2*time.Second), "POST",
				"http://svc.internal:8080/audit",
				`{"req_id":"550e8400-e29b-41d4-a716-446655440001","kind":"order"}`,
				`{"one":"ok"}`)
			ownTwoA := mkMock("http-cap-own-two-a", models.LifetimePerTest, w1Start.Add(3*time.Second), "POST",
				"http://svc.internal:8080/ledger",
				`{"req_id":"550e8400-e29b-41d4-a716-446655440002","kind":"debit"}`,
				`{"two":"a"}`)
			ownTwoB := mkMock("http-cap-own-two-b", models.LifetimePerTest, w1Start.Add(4*time.Second), "POST",
				"http://svc.internal:8080/ledger",
				`{"req_id":"550e8400-e29b-41d4-a716-446655440003","kind":"debit"}`,
				`{"two":"b"}`)
			ownDur := mkMock("http-cap-own-dur", models.LifetimePerTest, w1Start.Add(5*time.Second), "POST",
				"http://svc.internal:8080/sync",
				`{"job":"sync","took":"18.4ms"}`,
				`{"dur":"ok"}`)
			ownTok := mkMock("http-cap-own-tok", models.LifetimePerTest, w1Start.Add(6*time.Second), "POST",
				"http://svc.internal:8080/token-use",
				`{"access_token":"tok_rec_old_999999999999","op":"read"}`,
				`{"tok":"ok"}`)

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}})
			mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
				return cappedSnap, integrations.PrebuiltOriginIndexIncomplete
			})
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			ownMocks := []*models.Mock{ownRead, ownOne, ownTwoA, ownTwoB, ownDur, ownTok}
			mm.SetMocksWithWindow(ownMocks, nil, models.BaseTime, recBase.Add(time.Hour))
			mm.ServeExactTest("t1", ownMocks)

			if opts := integrations.DynamicValOptions(mm, w1Start); opts.OriginIndexComplete() || !opts.IndexIncomplete || !opts.IndexBudgetCapped {
				t.Fatalf("inside test capped snapshot: want complete=false incomplete=true capped=true, got complete=%v incomplete=%v capped=%v",
					opts.OriginIndexComplete(), opts.IndexIncomplete, opts.IndexBudgetCapped)
			}

			rawRead := "GET /own/1000001 HTTP/1.1\r\nHost: svc.internal:8080\r\nConnection: close\r\n\r\n"
			if code, body, err := sendWire(t, mm, rawRead); err != nil || code != 200 || body != `{"own":1000001}` {
				t.Fatalf("row 4 (own equal read): want 200 own, got code=%d body=%q err=%v", code, body, err)
			}
			liveOne := `{"req_id":"6ba7b810-9dad-41d1-80b4-500000000001","kind":"order"}`
			rawOne := fmt.Sprintf("POST /audit HTTP/1.1\r\nHost: svc.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(liveOne), liveOne)
			if code, body, err := sendWire(t, mm, rawOne); err != nil || code != 200 || body != `{"one":"ok"}` {
				t.Fatalf("row 1 (own 1-rec fresh UUID): want 200 one ok, got code=%d body=%q err=%v", code, body, err)
			}
			liveTwoA := `{"req_id":"6ba7b810-9dad-41d1-80b4-500000000002","kind":"debit"}`
			rawTwoA := fmt.Sprintf("POST /ledger HTTP/1.1\r\nHost: svc.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(liveTwoA), liveTwoA)
			if code, body, err := sendWire(t, mm, rawTwoA); err != nil || code != 200 || body != `{"two":"a"}` {
				t.Fatalf("row 2a (own 2-rec fresh UUID #1): want 200 two a, got code=%d body=%q err=%v", code, body, err)
			}
			liveTwoB := `{"req_id":"6ba7b810-9dad-41d1-80b4-500000000003","kind":"debit"}`
			rawTwoB := fmt.Sprintf("POST /ledger HTTP/1.1\r\nHost: svc.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(liveTwoB), liveTwoB)
			if code, body, err := sendWire(t, mm, rawTwoB); err != nil || code != 200 || body != `{"two":"b"}` {
				t.Fatalf("row 2b (own 2-rec fresh UUID #2): want 200 two b, got code=%d body=%q err=%v", code, body, err)
			}
			// Run A: measured duration present in partial prefix must stay served inside a test.
			liveDur := `{"job":"sync","took":"15.2ms"}`
			rawDur := fmt.Sprintf("POST /sync HTTP/1.1\r\nHost: svc.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(liveDur), liveDur)
			if code, body, err := sendWire(t, mm, rawDur); err != nil || code != 200 || body != `{"dur":"ok"}` {
				t.Fatalf("run A (in-test measured duration in partial prefix): want 200 dur ok, got code=%d body=%q err=%v", code, body, err)
			}
			// Run B: rotated token present in partial prefix must stay served inside a test.
			liveTok := `{"access_token":"tok_live_rotated_prefix_999999999999","op":"read"}`
			rawTok := fmt.Sprintf("POST /token-use HTTP/1.1\r\nHost: svc.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(liveTok), liveTok)
			if code, body, err := sendWire(t, mm, rawTok); err != nil || code != 200 || body != `{"tok":"ok"}` {
				t.Fatalf("run B (in-test rotated token in partial prefix): want 200 tok ok, got code=%d body=%q err=%v", code, body, err)
			}
		})
	}
}
