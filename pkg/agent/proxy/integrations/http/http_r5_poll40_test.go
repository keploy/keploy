package http_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTP_R5_Poll40_PresentPauseFirst verifies the 40-equal-poll cell:
// 20 x A recorded in pauses 1-2 (10 each) and 20 x B recorded in pauses 3-4
// (10 each), first called 5 times in pause 3 (between tests) and with test 4
// open. Right = B five times in both states, across small set (<=256), scalar
// shape bucket (>256), and array/list shape bucket (>256), while preserving
// within-pause saturation (repeating the last pause-3 answer when pause 3 has
// fewer recordings than calls).
func TestHTTP_R5_Poll40_PresentPauseFirst(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const (
		ansA = `{"value":"own-3000001"}`
		ansB = `{"value":"own-3000269"}`
	)

	makePoll40 := func(method, url, body string, extraCount int, makeExtra func(i int, ts time.Time) *models.Mock) []*models.Mock {
		outside := make([]*models.Mock, 0, 40+extraCount)
		for p := 1; p <= 4; p++ {
			pStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
			ans := ansA
			if p >= 3 {
				ans = ansB
			}
			for j := 0; j < 10; j++ {
				ts := pStart.Add(time.Duration(j) * 10 * time.Millisecond)
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("poll40-p%d-%02d", p, j),
					method, url, "", body, ans, ts, false,
				))
			}
		}
		for i := 0; i < extraCount; i++ {
			ts := base.Add(45*time.Second + 500*time.Millisecond + time.Duration(i)*2*time.Millisecond)
			outside = append(outside, makeExtra(i, ts))
		}
		return outside
	}

	runCase := func(t *testing.T, name string, method, url, body string, outside []*models.Mock) {
		t.Helper()
		for _, openTest := range []bool{false, true} {
			stateName := "gap_pause3"
			targetGap := 3
			if openTest {
				stateName = "open_test4"
				targetGap = 4
			}
			t.Run(name+"/"+stateName, func(t *testing.T) {
				mm := buildR5MultiPauseEnv(t, base, base.Add(time.Hour), 4, outside, nil, targetGap, openTest)
				h := httpparser.New(zap.NewNop())
				for call := 0; call < 5; call++ {
					code, mk, rb := sendR5HTTP(t, h, mm, method, url, "", body)
					if code != http.StatusOK || rb != ansB {
						t.Fatalf("[%s %s call %d] want 200 %s (pause 3), got code=%d mock=%q body=%q",
							name, stateName, call, ansB, code, mk, rb)
					}
				}
			})
		}
	}

	// 1. Small set (<=256 mocks total): 40 equal GET polls.
	runCase(t, "small_set_get_40", http.MethodGet, "http://127.0.0.1:8097/v1/poll?id=3000001", "",
		makePoll40(http.MethodGet, "http://127.0.0.1:8097/v1/poll?id=3000001", "", 0, nil))

	// 2. Small set (<=256 mocks total): 40 equal lookup POST polls.
	const scalarPollBody = `{"id":"550e8400-e29b-41d4-a716-446655440001","op":"poll"}`
	runCase(t, "small_set_post_lookup_40", http.MethodPost, "http://127.0.0.1:8097/v1/own/find", scalarPollBody,
		makePoll40(http.MethodPost, "http://127.0.0.1:8097/v1/own/find", scalarPollBody, 0, nil))

	// 3. Scalar shape bucket (>256 mocks on same shape): 40 equal GET polls + 300 distinct-id reads.
	runCase(t, "scalar_bucket_get_40", http.MethodGet, "http://127.0.0.1:8097/v1/poll?id=3000001", "",
		makePoll40(http.MethodGet, "http://127.0.0.1:8097/v1/poll?id=3000001", "", 300, func(i int, ts time.Time) *models.Mock {
			return makeR5ProdMock(
				fmt.Sprintf("extra-get-%03d", i),
				http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/v1/poll?id=%d", 4000000+i),
				"", "", fmt.Sprintf(`{"value":"extra-%03d"}`, i), ts, false,
			)
		}))

	// 4. Scalar shape bucket (>256 mocks on same shape): 40 equal lookup POST polls + 300 distinct-id lookups.
	runCase(t, "scalar_bucket_post_lookup_40", http.MethodPost, "http://127.0.0.1:8097/v1/own/find", scalarPollBody,
		makePoll40(http.MethodPost, "http://127.0.0.1:8097/v1/own/find", scalarPollBody, 300, func(i int, ts time.Time) *models.Mock {
			return makeR5ProdMock(
				fmt.Sprintf("extra-post-%03d", i),
				http.MethodPost, "http://127.0.0.1:8097/v1/own/find", "",
				fmt.Sprintf(`{"id":"550e8400-e29b-41d4-a716-44665545%04x","op":"poll"}`, i),
				fmt.Sprintf(`{"value":"extra-%03d"}`, i), ts, false,
			)
		}))

	// 5. Array/list shape bucket (>256 mocks on same route): 40 equal list lookup POST polls + 300 distinct-id list lookups.
	const listPollBody = `{"ids":["550e8400-e29b-41d4-a716-446655440001"],"op":"poll"}`
	runCase(t, "array_bucket_post_lookup_40", http.MethodPost, "http://127.0.0.1:8097/v1/own/find-list", listPollBody,
		makePoll40(http.MethodPost, "http://127.0.0.1:8097/v1/own/find-list", listPollBody, 300, func(i int, ts time.Time) *models.Mock {
			return makeR5ProdMock(
				fmt.Sprintf("extra-list-%03d", i),
				http.MethodPost, "http://127.0.0.1:8097/v1/own/find-list", "",
				fmt.Sprintf(`{"ids":["550e8400-e29b-41d4-a716-44665545%04x"],"op":"poll"}`, i),
				fmt.Sprintf(`{"value":"extra-%03d"}`, i), ts, false,
			)
		}))

	// 6. Within-pause saturation control: 20 x A in pauses 1-2, only 2 x (B1, B2)
	// in pause 3; 5 calls in pause 3 MUST return B1, B2, B2, B2, B2 (never fall
	// back to pause 1-2 A!).
	t.Run("within_pause_saturation_small_set", func(t *testing.T) {
		outside := make([]*models.Mock, 0, 22)
		for p := 1; p <= 2; p++ {
			pStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
			for j := 0; j < 10; j++ {
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("sat-p%d-%02d", p, j),
					http.MethodGet, "http://127.0.0.1:8097/v1/poll?id=3000099", "", "",
					ansA, pStart.Add(time.Duration(j)*10*time.Millisecond), false,
				))
			}
		}
		p3Start := base.Add(time.Duration(2*60+45) * time.Second)
		outside = append(outside,
			makeR5ProdMock("sat-p3-00", http.MethodGet, "http://127.0.0.1:8097/v1/poll?id=3000099", "", "", `{"value":"B1"}`, p3Start, false),
			makeR5ProdMock("sat-p3-01", http.MethodGet, "http://127.0.0.1:8097/v1/poll?id=3000099", "", "", `{"value":"B2"}`, p3Start.Add(10*time.Millisecond), false),
		)
		mm := buildR5MultiPauseEnv(t, base, base.Add(time.Hour), 4, outside, nil, 3, false)
		h := httpparser.New(zap.NewNop())
		wants := []string{`{"value":"B1"}`, `{"value":"B2"}`, `{"value":"B2"}`, `{"value":"B2"}`, `{"value":"B2"}`}
		for i, want := range wants {
			code, mk, rb := sendR5HTTP(t, h, mm, http.MethodGet, "http://127.0.0.1:8097/v1/poll?id=3000099", "", "")
			if code != http.StatusOK || rb != want {
				t.Fatalf("[within_pause_saturation call %d] want 200 %s, got code=%d mock=%q body=%q", i, want, code, mk, rb)
			}
		}
	})

	// 7. Byte-equal reads recorded ONLY in a later pause (pause 5) and ONLY in
	// an earlier pause (pause 1) MUST still be served in BOTH states (gap after
	// test 3 AND open test 2 / open test 4) across small set, scalar bucket
	// (>256), and array/list bucket (>256). "Present pause first" must never
	// become "present pause only".
	t.Run("byte_equal_only_in_later_or_earlier_pause_both_states", func(t *testing.T) {
		p1TS := base.Add(45 * time.Second)
		p5TS := base.Add(time.Duration(4*60+45) * time.Second)

		// (a) Small set GET
		smallMocks := []*models.Mock{
			makeR5ProdMock("only-early-get", http.MethodGet, "http://127.0.0.1:8097/v1/poll?id=3000101", "", "", `{"value":"early-get"}`, p1TS, false),
			makeR5ProdMock("only-late-get", http.MethodGet, "http://127.0.0.1:8097/v1/poll?id=3000501", "", "", `{"value":"late-get"}`, p5TS, false),
		}
		// (b) Array/list bucket (>256 mocks on same route, pauses 1..6) using
		// POST /own/find (exact lookup POST path used in gap & open checks).
		const (
			earlyListBody = `{"ids":["550e8400-e29b-41d4-a716-446655440101"],"date":"2026-12-27"}`
			lateListBody  = `{"ids":["550e8400-e29b-41d4-a716-446655440501"],"date":"2026-12-27"}`
		)
		arrMocks := make([]*models.Mock, 0, 302)
		arrMocks = append(arrMocks,
			makeR5ProdMock("only-early-list", http.MethodPost, "http://127.0.0.1:8097/own/find", "", earlyListBody, `{"value":"early-list"}`, p1TS, false),
			makeR5ProdMock("only-late-list", http.MethodPost, "http://127.0.0.1:8097/own/find", "", lateListBody, `{"value":"late-list"}`, p5TS, false),
		)
		for i := 0; i < 300; i++ {
			ts := base.Add(45*time.Second + 500*time.Millisecond + time.Duration(i)*2*time.Millisecond)
			arrMocks = append(arrMocks, makeR5ProdMock(
				fmt.Sprintf("arr-bg-%03d", i),
				http.MethodPost, "http://127.0.0.1:8097/own/find", "",
				fmt.Sprintf(`{"ids":["550e8400-e29b-41d4-a716-44665546%04x"],"date":"2026-12-27"}`, i),
				fmt.Sprintf(`{"value":"bg-%03d"}`, i), ts, false,
			))
		}
		// (c) Small set (<=256 mocks) POST /own/find byte-equal in pauses 1 & 5.
		const (
			earlySmallPost = `{"ids":["550e8400-e29b-41d4-a716-446655441101"],"date":"2026-12-27"}`
			lateSmallPost  = `{"ids":["550e8400-e29b-41d4-a716-446655441501"],"date":"2026-12-27"}`
		)
		smallPostMocks := []*models.Mock{
			makeR5ProdMock("small-early-find", http.MethodPost, "http://127.0.0.1:8097/small/find", "", earlySmallPost, `{"value":"small-early-find"}`, p1TS, false),
			makeR5ProdMock("small-late-find", http.MethodPost, "http://127.0.0.1:8097/small/find", "", lateSmallPost, `{"value":"small-late-find"}`, p5TS, false),
		}
		allMocks := append(append(smallMocks, smallPostMocks...), arrMocks...)

		for _, openTest := range []bool{false, true} {
			state := "gap_pause3"
			targetGap := 3
			if openTest {
				state = "open_test2"
				targetGap = 2
			}
			t.Run(state, func(t *testing.T) {
				mm := buildR5MultiPauseEnv(t, base, base.Add(24*time.Hour), 6, allMocks, nil, targetGap, openTest)
				h := httpparser.New(zap.NewNop())

				// Warm route index before probing later-pause byte-equal list read.
				c, _, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/find", "", earlyListBody)
				if c != http.StatusOK || rb != `{"value":"early-list"}` {
					t.Fatalf("[%s early-list] want 200 early-list, got code=%d body=%q", state, c, rb)
				}
				c, _, rb = sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/find", "", lateListBody)
				if c != http.StatusOK || rb != `{"value":"late-list"}` {
					t.Fatalf("[%s late-list] want 200 late-list, got code=%d body=%q", state, c, rb)
				}
				c, _, rb = sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/small/find", "", earlySmallPost)
				if c != http.StatusOK || rb != `{"value":"small-early-find"}` {
					t.Fatalf("[%s small-early-find] want 200 small-early-find, got code=%d body=%q", state, c, rb)
				}
				c, _, rb = sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/small/find", "", lateSmallPost)
				if c != http.StatusOK || rb != `{"value":"small-late-find"}` {
					t.Fatalf("[%s small-late-find] want 200 small-late-find, got code=%d body=%q", state, c, rb)
				}
				c, _, rb = sendR5HTTP(t, h, mm, http.MethodGet, "http://127.0.0.1:8097/v1/poll?id=3000101", "", "")
				if c != http.StatusOK || rb != `{"value":"early-get"}` {
					t.Fatalf("[%s early-get] want 200 early-get, got code=%d body=%q", state, c, rb)
				}
				c, _, rb = sendR5HTTP(t, h, mm, http.MethodGet, "http://127.0.0.1:8097/v1/poll?id=3000501", "", "")
				if c != http.StatusOK || rb != `{"value":"late-get"}` {
					t.Fatalf("[%s late-get] want 200 late-get, got code=%d body=%q", state, c, rb)
				}
			})
		}
	})

	// 8. Pause-1 marked recording on an array route MUST remain visible when an
	// open test has own rows on the same route, while unrelated never-recorded
	// tenants still do not leak the marked tenant's row.
	t.Run("open_with_own_rows_pause1_marked_tenant7_served_never_leaks", func(t *testing.T) {
		p1TS := base.Add(45 * time.Second)
		outside := make([]*models.Mock, 0, 270)
		marked := makeR5ProdMock(
			"mark-p1-tenant7", http.MethodPost, "http://127.0.0.1:8097/v1/own/find-list", "",
			`{"ids":["550e8400-e29b-41d4-a716-446655440707"],"tenant":"tenant-7"}`,
			`{"value":"tenant7-row"}`, p1TS, false,
		)
		marked.Spec.ReqBodyNoise = map[string][]string{"body.ids[]": {}}
		outside = append(outside, marked)
		for i := 0; i < 270; i++ {
			ts := p1TS.Add(time.Duration(i+1) * 5 * time.Millisecond)
			outside = append(outside, makeR5ProdMock(
				fmt.Sprintf("bg-arr-%03d", i), http.MethodPost, "http://127.0.0.1:8097/v1/own/find-list", "",
				fmt.Sprintf(`{"ids":["550e8400-e29b-41d4-a716-44665547%04x"],"tenant":"bg-%03d"}`, i, i),
				fmt.Sprintf(`{"value":"bg-%03d"}`, i), ts, false,
			))
		}
		openOwn := []*models.Mock{
			makeR5ProdMock(
				"own-tc2-0", http.MethodPost, "http://127.0.0.1:8097/v1/own/find-list", "",
				`{"ids":["550e8400-e29b-41d4-a716-446655480001"],"tenant":"own-tenant"}`,
				`{"value":"own-row"}`, base.Add(85*time.Second), true,
			),
		}
		mm := buildR5MultiPauseEnv(t, base, base.Add(time.Hour), 3, outside, openOwn, 2, true)
		h := httpparser.New(zap.NewNop())

		// Matching Pause-1 marked tenant-7 with a new UUID MUST be served.
		for call := 0; call < 3; call++ {
			body := fmt.Sprintf(`{"ids":["990e8400-e29b-41d4-a716-44665549%04x"],"tenant":"tenant-7"}`, call)
			c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/own/find-list", "", body)
			if c != http.StatusOK || rb != `{"value":"tenant7-row"}` || mk != "mark-p1-tenant7" {
				t.Fatalf("[open-with-own tenant-7 call %d] want 200 mark-p1-tenant7, got code=%d mock=%q body=%q", call, c, mk, rb)
			}
		}
		// Unrelated tenant-999 MUST NOT get mark-p1-tenant7.
		c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/own/find-list", "",
			`{"ids":["990e8400-e29b-41d4-a716-44665549ffff"],"tenant":"tenant-999"}`)
		if mk == "mark-p1-tenant7" || rb == `{"value":"tenant7-row"}` {
			t.Fatalf("[open-with-own tenant-999] leaked mark-p1-tenant7: code=%d mock=%q body=%q", c, mk, rb)
		}
	})
}

// TestHTTP_R5_Poll4500_PresentPauseFirst_BothStates verifies the giant (>4,096)
// 4,500-equal-poll cell: 2,250 x A recorded in pauses 1-2 (1,125 each) and
// 2,250 x B recorded in pauses 3-4 (1,125 each), first asked 5 times in pause 3
// (between tests) AND with test 4 open. Right = B five times in BOTH states,
// across scalar GET, scalar POST lookup, and array/list POST lookup.
func TestHTTP_R5_Poll4500_PresentPauseFirst_BothStates(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const (
		ansA = `{"value":"own-3000001"}`
		ansB = `{"value":"own-3002225"}`
	)

	makePoll4500 := func(method, url, body string) []*models.Mock {
		outside := make([]*models.Mock, 0, 4500)
		for p := 1; p <= 4; p++ {
			pStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
			ans := ansA
			if p >= 3 {
				ans = ansB
			}
			for j := 0; j < 1125; j++ {
				ts := pStart.Add(time.Duration(j) * 10 * time.Millisecond)
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("poll4500-p%d-%04d", p, j),
					method, url, "", body, ans, ts, false,
				))
			}
		}
		return outside
	}

	cases := []struct {
		name   string
		method string
		url    string
		body   string
	}{
		{"giant_4500_get", http.MethodGet, "http://127.0.0.1:8097/v1/poll?id=3000001", ""},
		{"giant_4500_post_scalar", http.MethodPost, "http://127.0.0.1:8097/own/find", `{"id":"550e8400-e29b-41d4-a716-446655440001","op":"poll"}`},
		{"giant_4500_post_list", http.MethodPost, "http://127.0.0.1:8097/own/find", `{"ids":["550e8400-e29b-41d4-a716-446655440001"],"op":"poll"}`},
	}

	for _, tc := range cases {
		tc := tc
		outside := makePoll4500(tc.method, tc.url, tc.body)
		for _, openTest := range []bool{false, true} {
			stateName := "gap_pause3"
			targetGap := 3
			if openTest {
				stateName = "open_test4"
				targetGap = 4
			}
			t.Run(tc.name+"/"+stateName, func(t *testing.T) {
				mm := buildR5MultiPauseEnv(t, base, base.Add(time.Hour), 4, outside, nil, targetGap, openTest)
				h := httpparser.New(zap.NewNop())
				for call := 0; call < 5; call++ {
					code, mk, rb := sendR5HTTP(t, h, mm, tc.method, tc.url, "", tc.body)
					if code != http.StatusOK || rb != ansB {
						t.Fatalf("[%s %s call %d] want 200 %s (pause 3), got code=%d mock=%q body=%q",
							tc.name, stateName, call, ansB, code, mk, rb)
					}
				}
			})
		}
	}
}

func sendR8HTTPWithOpts(t *testing.T, h integrations.Integrations, mockDb integrations.MockMemDb, method, rawURL, body string, extraHdrs map[string]string, opts models.OutgoingOptions) (int, string, string) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	deadline := time.Now().Add(30 * time.Second)
	_ = clientConn.SetDeadline(deadline)
	_ = serverConn.SetDeadline(deadline)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "r8-c")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "r8-d")
	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "127.0.0.1:8097"}, mockDb, opts)
		_ = serverConn.Close()
	}()
	tr := &http.Transport{
		DisableCompression: true,
		DisableKeepAlives:  true,
		DialContext:        func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
	}
	var br io.Reader
	if body != "" {
		br = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, br)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range extraHdrs {
		req.Header.Set(k, v)
	}
	req.Header.Set("User-Agent", "")
	resp, _ := (&http.Client{Transport: tr, Timeout: 30 * time.Second}).Do(req)
	status := 0
	mockName := ""
	respBody := ""
	if resp != nil {
		status = resp.StatusCode
		mockName = resp.Header.Get("X-Keploy-Mock-Name")
		b, _ := io.ReadAll(resp.Body)
		respBody = string(b)
		_ = resp.Body.Close()
	}
	_ = clientConn.Close()
	<-done
	return status, mockName, respBody
}

// TestHTTP_R8_ExactOtherPauseBeatsMarkedOrNonExactPresentPause_BothStates pins
// the strict ordering rule: exact matches across ALL visible pauses (present
// pause first, then recorded order) ALWAYS beat marked or non-exact matches in
// the present pause; only when ZERO exact matches exist may a marked/non-exact
// match in the present pause win over an earlier pause.
func TestHTTP_R8_ExactOtherPauseBeatsMarkedOrNonExactPresentPause_BothStates(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	p1TS := base.Add(45 * time.Second)
	p3TS := base.Add(time.Duration(2*60+45) * time.Second)

	const (
		ansExactP1    = `{"value":"exact-p1"}`
		ansMarkedP1   = `{"value":"marked-p1"}`
		ansMarkedP3   = `{"value":"marked-p3"}`
		ansNonExactP3 = `{"value":"nonexact-p3"}`
	)

	// 1. Small set under MockNoiseStrict: Pause 1 has an exact unmasked row,
	// Pause 3 has a ReqBodyNoise-marked row on body.id -> live call with Pause
	// 1's exact id MUST receive exact-p1 in both gap (pause 3) and open (test 4).
	for _, openTest := range []bool{false, true} {
		stateName := "gap_pause3"
		targetGap := 3
		if openTest {
			stateName = "open_test4"
			targetGap = 4
		}
		t.Run("strict_noise_strict_marked_present_pause/"+stateName, func(t *testing.T) {
			const (
				exactBody  = `{"id":"550e8400-e29b-41d4-a716-446655440001","op":"find"}`
				markedBody = `{"id":"550e8400-e29b-41d4-a716-446655440003","op":"find"}`
			)
			mExact := makeR5ProdMock("exact-p1", http.MethodPost, "http://127.0.0.1:8097/v1/own/find", "", exactBody, ansExactP1, p1TS, false)
			mMarked := makeR5ProdMock("marked-p3", http.MethodPost, "http://127.0.0.1:8097/v1/own/find", "", markedBody, ansMarkedP3, p3TS, false)
			mMarked.Spec.ReqBodyNoise = map[string][]string{"body.id": {}}

			mm := buildR5MultiPauseEnv(t, base, base.Add(time.Hour), 4, []*models.Mock{mExact, mMarked}, nil, targetGap, openTest)
			h := httpparser.New(zap.NewNop())
			code, mk, rb := sendR8HTTPWithOpts(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/own/find", exactBody, nil, models.OutgoingOptions{MockNoiseStrict: true})
			if code != http.StatusOK || rb != ansExactP1 {
				t.Fatalf("[%s] exact pause-1 row beaten by marked pause-3 row: code=%d mock=%q body=%q (want %s)",
					stateName, code, mk, rb, ansExactP1)
			}
		})

		// 2. Small set header-exact in Pause 1 vs header-noise/different-header
		// in Pause 3 -> Pause 1 exact header MUST beat Pause 3 noisy header.
		t.Run("strict_header_exact_other_pause/"+stateName, func(t *testing.T) {
			const url = "http://127.0.0.1:8097/v1/poll?id=3000777"
			mExact := makeR5ProdMock("hdr-exact-p1", http.MethodGet, url, "", "", ansExactP1, p1TS, false)
			mExact.Spec.HTTPReq.Header["X-Custom-Tag"] = "exact-tag"
			mNoisy := makeR5ProdMock("hdr-noisy-p3", http.MethodGet, url, "", "", ansMarkedP3, p3TS, false)
			mNoisy.Spec.HTTPReq.Header["X-Custom-Tag"] = "other-tag"

			mm := buildR5MultiPauseEnv(t, base, base.Add(time.Hour), 4, []*models.Mock{mExact, mNoisy}, nil, targetGap, openTest)
			h := httpparser.New(zap.NewNop())
			opts := models.OutgoingOptions{
				NoiseConfig: map[string]map[string][]string{
					"header": {"X-Custom-Tag": {}},
				},
			}
			code, mk, rb := sendR8HTTPWithOpts(t, h, mm, http.MethodGet, url, "", map[string]string{"X-Custom-Tag": "exact-tag"}, opts)
			if code != http.StatusOK || rb != ansExactP1 {
				t.Fatalf("[%s] header-exact pause-1 row beaten by header-noisy pause-3 row: code=%d mock=%q body=%q (want %s)",
					stateName, code, mk, rb, ansExactP1)
			}
		})

		// 3. Scalar shape bucket (>256 mocks, narrowed path, replayed next day
		// so dateChanged=true): Pause 1 has exact date=2026-12-27 (allEq=true),
		// Pause 3 has non-exact date=2026-12-26 (allEq=false) -> live call with
		// date=2026-12-27 MUST receive exact-p1 in both gap and open.
		t.Run("scalar_bucket_narrowed_exact_other_pause/"+stateName, func(t *testing.T) {
			outside := make([]*models.Mock, 0, 302)
			outside = append(outside,
				makeR5ProdMock("sc-exact-p1", http.MethodGet, "http://127.0.0.1:8097/v1/report?id=3000001&date=2026-12-27", "", "", ansExactP1, p1TS, false),
				makeR5ProdMock("sc-nonexact-p3", http.MethodGet, "http://127.0.0.1:8097/v1/report?id=3000001&date=2026-12-26", "", "", ansNonExactP3, p3TS, false),
			)
			for i := 0; i < 300; i++ {
				ts := p1TS.Add(time.Duration(i+1) * 2 * time.Millisecond)
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("sc-bg-%03d", i),
					http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/v1/report?id=%d&date=2026-12-27", 4000000+i),
					"", "", fmt.Sprintf(`{"value":"bg-%03d"}`, i), ts, false,
				))
			}
			// Live replay on next day (2026-12-28) sets dateChanged=true while
			// the live query explicitly carries Pause 1's exact date 2026-12-27.
			mm := buildR5MultiPauseEnv(t, base, base.Add(24*time.Hour), 4, outside, nil, targetGap, openTest)
			h := httpparser.New(zap.NewNop())
			code, mk, rb := sendR5HTTP(t, h, mm, http.MethodGet, "http://127.0.0.1:8097/v1/report?id=3000001&date=2026-12-27", "", "")
			if code != http.StatusOK || rb != ansExactP1 {
				t.Fatalf("[%s] scalar narrowed exact pause-1 row beaten by non-exact pause-3 row: code=%d mock=%q body=%q (want %s)",
					stateName, code, mk, rb, ansExactP1)
			}
		})

		// 4. Scalar shape bucket giant (>256 candidates on same id, hitting
		// claimOrderedWindow): Pause 1 has exact date=2026-12-27 (allEq=true),
		// Pause 3 has 150 non-exact date=2026-12-26 (allEq=false) -> live call
		// with date=2026-12-27 MUST receive exact-p1 in both gap and open.
		t.Run("scalar_bucket_giant_exact_other_pause/"+stateName, func(t *testing.T) {
			outside := make([]*models.Mock, 0, 305)
			outside = append(outside,
				makeR5ProdMock("giant-exact-p1", http.MethodGet, "http://127.0.0.1:8097/v1/report?id=3000001&date=2026-12-27", "", "", ansExactP1, p1TS, false),
			)
			for i := 0; i < 150; i++ {
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("giant-p1-old-%03d", i),
					http.MethodGet, "http://127.0.0.1:8097/v1/report?id=3000001&date=2026-12-25",
					"", "", `{"value":"old-p1"}`, p1TS.Add(time.Duration(i+1)*2*time.Millisecond), false,
				))
			}
			for i := 0; i < 150; i++ {
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("giant-p3-nonexact-%03d", i),
					http.MethodGet, "http://127.0.0.1:8097/v1/report?id=3000001&date=2026-12-26",
					"", "", ansNonExactP3, p3TS.Add(time.Duration(i)*2*time.Millisecond), false,
				))
			}
			mm := buildR5MultiPauseEnv(t, base, base.Add(24*time.Hour), 4, outside, nil, targetGap, openTest)
			h := httpparser.New(zap.NewNop())
			code, mk, rb := sendR5HTTP(t, h, mm, http.MethodGet, "http://127.0.0.1:8097/v1/report?id=3000001&date=2026-12-27", "", "")
			if code != http.StatusOK || rb != ansExactP1 {
				t.Fatalf("[%s] scalar giant exact pause-1 row beaten by non-exact pause-3 row: code=%d mock=%q body=%q (want %s)",
					stateName, code, mk, rb, ansExactP1)
			}
		})

		// 5. Control (second half of rule): when ZERO exact rows exist in any
		// pause, the marked row in the present pause (pause 3) STILL wins over
		// an earlier marked row (pause 1).
		t.Run("control_zero_exact_marked_present_pause_wins/"+stateName, func(t *testing.T) {
			const (
				markedP1Body = `{"id":"550e8400-e29b-41d4-a716-446655440011","op":"find"}`
				markedP3Body = `{"id":"550e8400-e29b-41d4-a716-446655440033","op":"find"}`
				liveNewBody  = `{"id":"550e8400-e29b-41d4-a716-446655440099","op":"find"}`
			)
			mP1 := makeR5ProdMock("marked-p1", http.MethodPost, "http://127.0.0.1:8097/v1/own/find", "", markedP1Body, ansMarkedP1, p1TS, false)
			mP1.Spec.ReqBodyNoise = map[string][]string{"body.id": {}}
			mP3 := makeR5ProdMock("marked-p3", http.MethodPost, "http://127.0.0.1:8097/v1/own/find", "", markedP3Body, ansMarkedP3, p3TS, false)
			mP3.Spec.ReqBodyNoise = map[string][]string{"body.id": {}}

			mm := buildR5MultiPauseEnv(t, base, base.Add(time.Hour), 4, []*models.Mock{mP1, mP3}, nil, targetGap, openTest)
			h := httpparser.New(zap.NewNop())
			code, mk, rb := sendR8HTTPWithOpts(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/own/find", liveNewBody, nil, models.OutgoingOptions{MockNoiseStrict: true})
			if code != http.StatusOK || rb != ansMarkedP3 {
				t.Fatalf("[%s] control: when zero exact rows exist, marked pause-3 must win: code=%d mock=%q body=%q (want %s)",
					stateName, code, mk, rb, ansMarkedP3)
			}
		})
	}
}

// TestHTTP_R8_MarkedRowNeverStealsLaterPauseOrTestID_BothStates pins the
// marked-door recorded-elsewhere guard across >256 rows of the shape (scalar
// and array/list) and small sets, for both UUID and non-UUID entity IDs, in
// both between-tests (gap pause 3) and open-test states:
//   - ID recorded once in Pause 4 + one marked row in Pause 3 -> NEVER returns
//     Pause 3's marked answer (byte-equal serves Pause 4 exact; non-byte-equal
//     refuses).
//   - ID recorded ONLY inside a future/other test (Test 5) + one marked row in
//     Pause 3 -> NEVER returns Pause 3's marked answer (refused).
//   - Counter-row: a truly NEW ID (recorded nowhere) STILL gets Pause 3's
//     marked row as before.
func TestHTTP_R8_MarkedRowNeverStealsLaterPauseOrTestID_BothStates(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	p1TS := base.Add(45 * time.Second)
	p3TS := base.Add(time.Duration(2*60+45) * time.Second)
	p4TS := base.Add(time.Duration(3*60+45) * time.Second)
	// Test 5 window in buildR5MultiPauseEnv(numPauses=5) is [260s, 280s].
	tc5TS := base.Add(time.Duration(4*60+25) * time.Second)

	const (
		ansMarkedP3 = `{"value":"marked-p3"}`
		ansExactP4  = `{"value":"exact-p4"}`
		ansTest5    = `{"value":"inside-tc5"}`
	)

	// Build a >256-row scalar POST shape with:
	//  - 1 marked row in Pause 3 (ReqBodyNoise: body.id)
	//  - 1 exact row in Pause 4 (non-UUID id="order-4004" + UUID variant)
	//  - 1 per-test row inside future Test 5 (non-UUID id="order-5005" + UUID variant)
	//  - 300 background rows in Pause 1 on the same shape (>256 threshold)
	buildScalar256Plus := func(useUUID bool) (outside []*models.Mock, p4Body, p4MovedDateBody, tc5Body, newBody string) {
		var idP3, idP4, idTC5, idNew string
		if useUUID {
			idP3 = "550e8400-e29b-41d4-a716-446655440003"
			idP4 = "550e8400-e29b-41d4-a716-446655440004"
			idTC5 = "550e8400-e29b-41d4-a716-446655440005"
			idNew = "550e8400-e29b-41d4-a716-446655449999"
		} else {
			idP3 = "order-3003"
			idP4 = "order-4004"
			idTC5 = "order-5005"
			idNew = "order-9999"
		}
		mkBody := func(id, date string) string {
			return fmt.Sprintf(`{"id":%q,"date":%q,"op":"find"}`, id, date)
		}
		mMarked := makeR5ProdMock("mark-p3", http.MethodPost, "http://127.0.0.1:8097/v1/own/find", "", mkBody(idP3, "2026-12-27"), ansMarkedP3, p3TS, false)
		mMarked.Spec.ReqBodyNoise = map[string][]string{"body.id": {}}
		mP4 := makeR5ProdMock("exact-p4", http.MethodPost, "http://127.0.0.1:8097/v1/own/find", "", mkBody(idP4, "2026-12-27"), ansExactP4, p4TS, false)
		mTC5 := makeR5ProdMock("tc5-only", http.MethodPost, "http://127.0.0.1:8097/v1/own/find", "", mkBody(idTC5, "2026-12-27"), ansTest5, tc5TS, true)

		outside = make([]*models.Mock, 0, 303)
		outside = append(outside, mMarked, mP4, mTC5)
		for i := 0; i < 300; i++ {
			bgID := fmt.Sprintf("order-1%03d", i)
			if useUUID {
				bgID = fmt.Sprintf("550e8400-e29b-41d4-a716-44665545%04x", i)
			}
			outside = append(outside, makeR5ProdMock(
				fmt.Sprintf("bg-sc-%03d", i), http.MethodPost, "http://127.0.0.1:8097/v1/own/find", "",
				mkBody(bgID, "2026-12-27"), fmt.Sprintf(`{"value":"bg-%03d"}`, i),
				p1TS.Add(time.Duration(i)*2*time.Millisecond), false,
			))
		}
		return outside, mkBody(idP4, "2026-12-27"), mkBody(idP4, "2026-12-28"), mkBody(idTC5, "2026-12-27"), mkBody(idNew, "2026-12-27")
	}

	// Build a >256-row array/list POST shape with the exact same Pause 3 marked,
	// Pause 4 exact, and Test 5 per-test IDs.
	buildArray256Plus := func(useUUID bool) (outside []*models.Mock, p4Body, tc5Body, newBody string) {
		var idP3, idP4, idTC5, idNew string
		if useUUID {
			idP3 = "550e8400-e29b-41d4-a716-446655440003"
			idP4 = "550e8400-e29b-41d4-a716-446655440004"
			idTC5 = "550e8400-e29b-41d4-a716-446655440005"
			idNew = "550e8400-e29b-41d4-a716-446655449999"
		} else {
			idP3 = "order-3003"
			idP4 = "order-4004"
			idTC5 = "order-5005"
			idNew = "order-9999"
		}
		mkBody := func(id string) string {
			return fmt.Sprintf(`{"ids":[%q],"op":"find"}`, id)
		}
		mMarked := makeR5ProdMock("arr-mark-p3", http.MethodPost, "http://127.0.0.1:8097/v1/own/find-list", "", mkBody(idP3), ansMarkedP3, p3TS, false)
		mMarked.Spec.ReqBodyNoise = map[string][]string{"body.ids[]": {}}
		mP4 := makeR5ProdMock("arr-exact-p4", http.MethodPost, "http://127.0.0.1:8097/v1/own/find-list", "", mkBody(idP4), ansExactP4, p4TS, false)
		mTC5 := makeR5ProdMock("arr-tc5-only", http.MethodPost, "http://127.0.0.1:8097/v1/own/find-list", "", mkBody(idTC5), ansTest5, tc5TS, true)

		outside = make([]*models.Mock, 0, 303)
		outside = append(outside, mMarked, mP4, mTC5)
		for i := 0; i < 300; i++ {
			bgID := fmt.Sprintf("order-1%03d", i)
			if useUUID {
				bgID = fmt.Sprintf("550e8400-e29b-41d4-a716-44665546%04x", i)
			}
			outside = append(outside, makeR5ProdMock(
				fmt.Sprintf("bg-arr-%03d", i), http.MethodPost, "http://127.0.0.1:8097/v1/own/find-list", "",
				mkBody(bgID), fmt.Sprintf(`{"value":"bg-%03d"}`, i),
				p1TS.Add(time.Duration(i)*2*time.Millisecond), false,
			))
		}
		return outside, mkBody(idP4), mkBody(idTC5), mkBody(idNew)
	}

	for _, openTest := range []bool{false, true} {
		stateName := "gap_pause3"
		targetGap := 3
		if openTest {
			stateName = "open_test3"
			targetGap = 3
		}

		for _, idKind := range []struct {
			name    string
			useUUID bool
		}{
			{"non_uuid", false},
			{"uuid", true},
		} {
			// Scalar >256 rows
			t.Run("scalar_256plus_"+idKind.name+"/"+stateName, func(t *testing.T) {
				outside, p4Body, p4MovedDate, tc5Body, newBody := buildScalar256Plus(idKind.useUUID)
				mm := buildR5MultiPauseEnv(t, base, base.Add(24*time.Hour), 5, outside, nil, targetGap, openTest)
				h := httpparser.New(zap.NewNop())

				// (a) Pause-4 exact byte-equal -> MUST serve exact-p4 (never marked-p3).
				c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/own/find", "", p4Body)
				if c != http.StatusOK || rb != ansExactP4 {
					t.Fatalf("[%s p4-exact] want 200 %s, got code=%d mock=%q body=%q", stateName, ansExactP4, c, mk, rb)
				}
				// (b) Pause-4 ID with moved date -> MUST NEVER get marked-p3.
				c, mk, rb = sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/own/find", "", p4MovedDate)
				if rb == ansMarkedP3 || mk == "mark-p3" {
					t.Fatalf("[%s p4-moved-date] pause-3 marked row stole pause-4 ID: code=%d mock=%q body=%q", stateName, c, mk, rb)
				}
				// (c) Test-5-only ID -> MUST NEVER get marked-p3 (must refuse).
				c, mk, rb = sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/own/find", "", tc5Body)
				if rb == ansMarkedP3 || mk == "mark-p3" {
					t.Fatalf("[%s tc5-only] pause-3 marked row stole inside-test ID: code=%d mock=%q body=%q", stateName, c, mk, rb)
				}
				// (d) Counter-row: truly NEW ID -> MUST still get marked-p3.
				c, mk, rb = sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/own/find", "", newBody)
				if c != http.StatusOK || rb != ansMarkedP3 {
					t.Fatalf("[%s counter-new-id] want 200 %s, got code=%d mock=%q body=%q", stateName, ansMarkedP3, c, mk, rb)
				}
			})

			// Array/list >256 rows
			t.Run("array_256plus_"+idKind.name+"/"+stateName, func(t *testing.T) {
				outside, p4Body, tc5Body, newBody := buildArray256Plus(idKind.useUUID)
				mm := buildR5MultiPauseEnv(t, base, base.Add(time.Hour), 5, outside, nil, targetGap, openTest)
				h := httpparser.New(zap.NewNop())

				// (a) Pause-4 exact byte-equal -> MUST serve exact-p4 (never marked-p3).
				c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/own/find-list", "", p4Body)
				if c != http.StatusOK || rb != ansExactP4 {
					t.Fatalf("[%s arr p4-exact] want 200 %s, got code=%d mock=%q body=%q", stateName, ansExactP4, c, mk, rb)
				}
				// (b) Test-5-only ID -> MUST NEVER get marked-p3.
				c, mk, rb = sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/own/find-list", "", tc5Body)
				if rb == ansMarkedP3 || mk == "arr-mark-p3" {
					t.Fatalf("[%s arr tc5-only] pause-3 marked row stole inside-test ID: code=%d mock=%q body=%q", stateName, c, mk, rb)
				}
				// (c) Counter-row: truly NEW ID -> MUST still get marked-p3.
				c, mk, rb = sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/own/find-list", "", newBody)
				if c != http.StatusOK || rb != ansMarkedP3 {
					t.Fatalf("[%s arr counter-new-id] want 200 %s, got code=%d mock=%q body=%q", stateName, ansMarkedP3, c, mk, rb)
				}
			})
		}
	}
}

// TestHTTP_R8_RealRecording_Poll40And4448_EmptyBodyGetPathUUID reproduces the
// exact real-recording shape from the live poll40 / poll4448 cells:
// GET http://127.0.0.1:8097/own/<UUID> with empty query, empty body, and plain
// text responses (own-A in pauses 1-2, own-B in pauses 3-4), asked 5 times in
// pause 3 (gap) and test 4 open.
func TestHTTP_R8_RealRecording_Poll40And4448_EmptyBodyGetPathUUID(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 29, 0, 40, 0, 0, time.UTC)
	const (
		pollURL = "http://127.0.0.1:8097/own/ced3789a-a51f-4fb8-a3c9-5fe1e901eac3"
		ansA    = "own-ced3789a-a51f-4fb8-a3c9-5fe1e901eac3"
		ansB    = "own-b601f651-ce1c-4b26-a779-7e07985f9aed"
	)

	makeRealPolls := func(perPause int, extraDistinct int) []*models.Mock {
		outside := make([]*models.Mock, 0, 4*perPause+extraDistinct)
		for p := 1; p <= 4; p++ {
			pStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
			ans := ansA
			if p >= 3 {
				ans = ansB
			}
			for j := 0; j < perPause; j++ {
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("real-poll-p%d-%04d", p, j),
					http.MethodGet, pollURL, "", "", ans,
					pStart.Add(time.Duration(j)*2*time.Millisecond), false,
				))
			}
		}
		for i := 0; i < extraDistinct; i++ {
			u := fmt.Sprintf("http://127.0.0.1:8097/own/550e8400-e29b-41d4-a716-44665548%04x", i)
			outside = append(outside, makeR5ProdMock(
				fmt.Sprintf("real-bg-%04d", i),
				http.MethodGet, u, "", "", fmt.Sprintf("own-bg-%04d", i),
				base.Add(45*time.Second+500*time.Millisecond+time.Duration(i)*time.Millisecond), false,
			))
		}
		return outside
	}

	for _, tc := range []struct {
		name     string
		perPause int
		extra    int
	}{
		{"poll40_real_get_path_uuid", 10, 300},
		{"poll4448_real_get_path_uuid", 1112, 300},
	} {
		outside := makeRealPolls(tc.perPause, tc.extra)
		for _, openTest := range []bool{false, true} {
			state := "gap_pause3"
			targetGap := 3
			if openTest {
				state = "open_test4"
				targetGap = 4
			}
			t.Run(tc.name+"/"+state, func(t *testing.T) {
				mm := buildR5MultiPauseEnv(t, base, base.Add(time.Hour), 4, outside, nil, targetGap, openTest)
				h := httpparser.New(zap.NewNop())
				for call := 0; call < 5; call++ {
					code, mk, rb := sendR5HTTP(t, h, mm, http.MethodGet, pollURL, "", "")
					if code != http.StatusOK || rb != ansB {
						t.Fatalf("[%s %s call %d] want 200 %s, got code=%d mock=%q body=%q",
							tc.name, state, call, ansB, code, mk, rb)
					}
				}
			})
		}
	}
}

// TestHTTP_R8_RealRecording_LaterOpen_And_MarkedRows_2139_2146 reproduces the
// exact real-recording POST /own/find array shape with a date in the body
// (>256 rows of the shape) and verifies:
//  1. Exact byte-equal POST /own/find reads in pauses 5..9 are served in BOTH
//     gap after test 3 AND open test 4 (even when test 4 has own /own/find rows).
//  2. App-start read (pause 0) marked on body.ids[] with recorded day 1 day
//     older answers 5/5 truly NEW UUIDs with today's date, while a recorded
//     Pause-4 UUID beside it never receives the marked app-start row.
//  3. Marked row rule:
//     (a) id 42 marked in pause 3, id 43 recorded in pause 4, live 43 with
//     today's date -> marked row steps aside (never returns 42's row).
//     (b) id 77 equal, host marked (worker-1), id 78 recorded with worker-2,
//     live id 77 + worker-2 -> marked row ANSWERS in both gap and open.
func TestHTTP_R8_RealRecording_LaterOpen_And_MarkedRows_2139_2146(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNextDay := base.Add(24 * time.Hour)

	// Part 1 & 2: real POST /own/find array shape with "before" day in body +
	// >256 rows + app-start marked row (pause 0) + pauses 1..9 exact rows +
	// open test 4 own /own/find row.
	t.Run("real_own_find_pauses5to9_and_appstart_marked_new_ids", func(t *testing.T) {
		mkFind := func(id, day string) string {
			return fmt.Sprintf(`{"ids":[%q],"before":%q,"fields":["name","price"]}`, id, day)
		}
		outside := make([]*models.Mock, 0, 320)
		// App-start (pause 0: before tc-1 start base+20s) marked on body.ids[].
		appStartMarked := makeR5ProdMock(
			"appstart-mark-find", http.MethodPost, "http://127.0.0.1:8097/own/find", "",
			mkFind("679ca37c-dcf8-4c78-a3e0-fb675dad0b83", "2026-12-28"),
			"own-1900001", base.Add(5*time.Second), false,
		)
		appStartMarked.Spec.ReqBodyNoise = map[string][]string{"body.ids[]": {}}
		outside = append(outside, appStartMarked)

		// One exact recording per pause 1..9.
		pauseUIDs := make([]string, 10)
		for p := 1; p <= 9; p++ {
			uid := fmt.Sprintf("1500000%d-e29b-41d4-a716-44665544000%d", p, p)
			pauseUIDs[p] = uid
			pTS := base.Add(time.Duration((p-1)*60+45) * time.Second)
			outside = append(outside, makeR5ProdMock(
				fmt.Sprintf("exact-find-p%d", p), http.MethodPost, "http://127.0.0.1:8097/own/find", "",
				mkFind(uid, "2026-12-28"), fmt.Sprintf("own-p%d", p), pTS, false,
			))
		}
		// 300 extra background rows (>256 threshold).
		for i := 0; i < 300; i++ {
			uid := fmt.Sprintf("30000000-e29b-41d4-a716-44665549%04x", i)
			outside = append(outside, makeR5ProdMock(
				fmt.Sprintf("bg-find-%03d", i), http.MethodPost, "http://127.0.0.1:8097/own/find", "",
				mkFind(uid, "2026-12-28"), fmt.Sprintf("own-bg-%03d", i),
				base.Add(46*time.Second+time.Duration(i)*2*time.Millisecond), false,
			))
		}
		// Real get-t-by-id-4 has its own GET /own/... recording (not POST
		// /own/find). Exact pauses 1..9 + app-start marked 5/5 new IDs must
		// both pass in gap_pause3 and open_test4.
		openOwn := []*models.Mock{
			makeR5ProdMock(
				"tc4-own-get", http.MethodGet, "http://127.0.0.1:8097/own/44444444-e29b-41d4-a716-446655440004", "", "",
				"own-tc4", base.Add(time.Duration(3*60+25)*time.Second), true,
			),
		}

		for _, openTest := range []bool{false, true} {
			state := "gap_pause3"
			targetGap := 3
			if openTest {
				state = "open_test4"
				targetGap = 4
			}
			t.Run(state, func(t *testing.T) {
				mm := buildR5MultiPauseEnv(t, base, liveNextDay, 9, outside, openOwn, targetGap, openTest)
				h := httpparser.New(zap.NewNop())

				// (1) Exact byte-equal reads in ALL pauses 1..9 (including 5..9!)
				// MUST return their own pause's answer.
				for p := 1; p <= 9; p++ {
					c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/find", "", mkFind(pauseUIDs[p], "2026-12-28"))
					want := fmt.Sprintf("own-p%d", p)
					if c != http.StatusOK || rb != want {
						t.Fatalf("[%s exact pause %d] want 200 %s, got code=%d mock=%q body=%q", state, p, want, c, mk, rb)
					}
				}
				// (2) Pause-4 recorded UUID asked with moved day ("2026-12-29")
				// MUST NEVER get the marked app-start row own-1900001.
				c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/find", "", mkFind(pauseUIDs[4], "2026-12-29"))
				if rb == "own-1900001" || mk == "appstart-mark-find" {
					t.Fatalf("[%s pause4-moved-day] app-start marked row stole pause-4 UUID: code=%d mock=%q body=%q", state, c, mk, rb)
				}
				// (3) Five truly NEW UUIDs asked with moved day ("2026-12-29")
				// MUST all be answered 5/5 by the marked app-start row.
				for i := 0; i < 5; i++ {
					newUID := fmt.Sprintf("99999999-e29b-41d4-a716-44665544%04x", i)
					c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/find", "", mkFind(newUID, "2026-12-29"))
					if c != http.StatusOK || rb != "own-1900001" {
						t.Fatalf("[%s new-id #%d moved-day] want 200 own-1900001, got code=%d mock=%q body=%q", state, i, c, mk, rb)
					}
				}
			})
		}

		// Also verify exact pauses 1..9 pass when test 4 DOES have its own
		// POST /own/find recording.
		t.Run("open_test4_with_own_post_find", func(t *testing.T) {
			ownFind := []*models.Mock{
				makeR5ProdMock(
					"tc4-own-find", http.MethodPost, "http://127.0.0.1:8097/own/find", "",
					mkFind("44444444-e29b-41d4-a716-446655440004", "2026-12-28"),
					"own-tc4", base.Add(time.Duration(3*60+25)*time.Second), true,
				),
			}
			mm := buildR5MultiPauseEnv(t, base, liveNextDay, 9, outside, ownFind, 4, true)
			h := httpparser.New(zap.NewNop())
			for p := 1; p <= 9; p++ {
				c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/find", "", mkFind(pauseUIDs[p], "2026-12-28"))
				want := fmt.Sprintf("own-p%d", p)
				if c != http.StatusOK || rb != want {
					t.Fatalf("[open_test4_with_own_post_find pause %d] want 200 %s, got code=%d mock=%q body=%q", p, want, c, mk, rb)
				}
			}
		})
	})

	// Part 3: Marked-row rules (a) short ID 42/43 with today's date, and
	// (b) id 77 equal + marked host worker-1 vs live worker-2 (recorded on id 78),
	// over >256 rows of the shape with a day in the body, in BOTH states.
	t.Run("short_id_42_43_and_marked_host_77_78_over_256", func(t *testing.T) {
		p1TS := base.Add(45 * time.Second)
		p3TS := base.Add(time.Duration(2*60+45) * time.Second)
		p4TS := base.Add(time.Duration(3*60+45) * time.Second)

		mkRow := func(id int, host, day string) string {
			return fmt.Sprintf(`{"id":%d,"host":%q,"before":%q,"fields":["name","price"]}`, id, host, day)
		}
		outside := make([]*models.Mock, 0, 310)
		// Row (a): id 42 marked on body.id in pause 3; id 43 recorded in pause 4.
		m42 := makeR5ProdMock("mark-id-42", http.MethodPost, "http://127.0.0.1:8097/v1/short/find", "",
			mkRow(42, "worker-1", "2026-12-28"), `{"value":"row-42"}`, p3TS, false)
		m42.Spec.ReqBodyNoise = map[string][]string{"body.id": {}}
		m43 := makeR5ProdMock("exact-id-43", http.MethodPost, "http://127.0.0.1:8097/v1/short/find", "",
			mkRow(43, "worker-1", "2026-12-28"), `{"value":"row-43"}`, p4TS, false)
		// Row (b): id 77 with host marked (worker-1); id 78 with worker-2.
		m77 := makeR5ProdMock("mark-host-77", http.MethodPost, "http://127.0.0.1:8097/v1/short/find", "",
			mkRow(77, "worker-1", "2026-12-28"), `{"value":"row-77"}`, p3TS, false)
		m77.Spec.ReqBodyNoise = map[string][]string{"body.host": {}}
		m78 := makeR5ProdMock("exact-id-78", http.MethodPost, "http://127.0.0.1:8097/v1/short/find", "",
			mkRow(78, "worker-2", "2026-12-28"), `{"value":"row-78"}`, p4TS, false)
		outside = append(outside, m42, m43, m77, m78)
		for i := 0; i < 300; i++ {
			outside = append(outside, makeR5ProdMock(
				fmt.Sprintf("bg-short-%03d", i), http.MethodPost, "http://127.0.0.1:8097/v1/short/find", "",
				mkRow(1000+i, "worker-bg", "2026-12-28"), fmt.Sprintf(`{"value":"bg-%03d"}`, i),
				p1TS.Add(time.Duration(i)*2*time.Millisecond), false,
			))
		}

		for _, openTest := range []bool{false, true} {
			state := "gap_pause3"
			targetGap := 3
			if openTest {
				state = "open_test4"
				targetGap = 4
			}
			t.Run(state, func(t *testing.T) {
				mm := buildR5MultiPauseEnv(t, base, liveNextDay, 5, outside, nil, targetGap, openTest)
				h := httpparser.New(zap.NewNop())

				// (a) live id 43 with today's date -> NEVER returns 42's marked row!
				c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/short/find", "", mkRow(43, "worker-1", "2026-12-29"))
				if rb == `{"value":"row-42"}` || mk == "mark-id-42" {
					t.Fatalf("[%s row-a id=43] marked row-42 stole id=43: code=%d mock=%q body=%q", state, c, mk, rb)
				}
				// (b) live id 77 + host worker-2 (recorded on id 78) -> marked row-77 MUST ANSWER!
				c, mk, rb = sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/short/find", "", mkRow(77, "worker-2", "2026-12-29"))
				if c != http.StatusOK || rb != `{"value":"row-77"}` {
					t.Fatalf("[%s row-b id=77 host=worker-2] want 200 row-77, got code=%d mock=%q body=%q", state, c, mk, rb)
				}
				// (d) truly new id 9999 with worker-1 -> marked row-42 MUST ANSWER!
				c, mk, rb = sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/short/find", "", mkRow(9999, "worker-1", "2026-12-29"))
				if c != http.StatusOK || rb != `{"value":"row-42"}` {
					t.Fatalf("[%s row-d new id=9999] want 200 row-42, got code=%d mock=%q body=%q", state, c, mk, rb)
				}
			})
		}
	})

	// Part 4 (21:57 #2): A mark on the DATE field ONLY ("body.before") must
	// NEVER free an unmarked ID field: a new ID recorded nowhere must be
	// refused (not answered by the date-marked row) in both gap and open.
	t.Run("mark_on_date_only_refuses_new_id_over_256", func(t *testing.T) {
		p1TS := base.Add(45 * time.Second)
		p3TS := base.Add(time.Duration(2*60+45) * time.Second)
		mkRow := func(id int, day string) string {
			return fmt.Sprintf(`{"id":%d,"before":%q,"fields":["name","price"]}`, id, day)
		}
		outside := make([]*models.Mock, 0, 305)
		mDate := makeR5ProdMock("mark-date-88", http.MethodPost, "http://127.0.0.1:8097/v1/dateonly/find", "",
			mkRow(88, "2026-12-28"), `{"value":"row-88"}`, p3TS, false)
		mDate.Spec.ReqBodyNoise = map[string][]string{"body.before": {}}
		outside = append(outside, mDate)
		for i := 0; i < 300; i++ {
			outside = append(outside, makeR5ProdMock(
				fmt.Sprintf("bg-date-%03d", i), http.MethodPost, "http://127.0.0.1:8097/v1/dateonly/find", "",
				mkRow(1000+i, "2026-12-28"), fmt.Sprintf(`{"value":"bg-%03d"}`, i),
				p1TS.Add(time.Duration(i)*2*time.Millisecond), false,
			))
		}
		for _, openTest := range []bool{false, true} {
			state := "gap_pause3"
			targetGap := 3
			if openTest {
				state = "open_test4"
				targetGap = 4
			}
			t.Run(state, func(t *testing.T) {
				mm := buildR5MultiPauseEnv(t, base, liveNextDay, 5, outside, nil, targetGap, openTest)
				h := httpparser.New(zap.NewNop())
				// Same ID (88) with moved date -> answered by mark-date-88.
				c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/dateonly/find", "", mkRow(88, "2026-12-29"))
				if c != http.StatusOK || rb != `{"value":"row-88"}` {
					t.Fatalf("[%s same-id=88] want 200 row-88, got code=%d mock=%q body=%q", state, c, mk, rb)
				}
				// Unrecorded ID (8888) with moved date -> MUST be refused!
				c, mk, rb = sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/dateonly/find", "", mkRow(8888, "2026-12-29"))
				if c == http.StatusOK || rb == `{"value":"row-88"}` || mk == "mark-date-88" {
					t.Fatalf("[%s new-id=8888] date-only mark wrongly answered unrecorded ID: code=%d mock=%q body=%q", state, c, mk, rb)
				}
			})
		}
	})
}

// TestHTTP_Audit9_TwoWorkerViews_IsolatedReadWriteRead_StartupAndOpen proves
// with two real proxy.Proxy WorkerViewForTest(101/102, mm) scoped views over
// the same MockManager that per-connection caches/cursors never bleed across
// views: worker 101 reads a miss (not found), writes, worker 102 calls the
// same route on its own view, and worker 101's follow-up read still returns
// worker 101's written value (not worker 102's), in both startup and open-test.
func TestHTTP_Audit9_TwoWorkerViews_IsolatedReadWriteRead_StartupAndOpen(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	const (
		readURL  = "http://127.0.0.1:8097/v1/worker/item?id=shared-key"
		writeURL = "http://127.0.0.1:8097/v1/worker/item"
	)

	for _, openTest := range []bool{false, true} {
		mode := "startup"
		if openTest {
			mode = "open_test"
		}
		t.Run(mode, func(t *testing.T) {
			w1ReadMiss := makeR5ProdMock("w1-read-miss", http.MethodGet, readURL, "", "", `{"found":false}`, base.Add(1*time.Second), openTest)
			w1ReadMiss.TestModeInfo.Consume = models.ConsumeCursorSaturate
			w1Write := makeR5ProdMock("w1-write", http.MethodPost, writeURL, "", `{"id":"shared-key","val":"from-w1"}`, `{"ok":true,"writer":"w1"}`, base.Add(2*time.Second), openTest)
			w1ReadHit := makeR5ProdMock("w1-read-hit", http.MethodGet, readURL, "", "", `{"found":true,"val":"from-w1"}`, base.Add(3*time.Second), openTest)
			w1ReadHit.TestModeInfo.Consume = models.ConsumeCursorSaturate

			w2Read := makeR5ProdMock("w2-read", http.MethodGet, readURL, "", "", `{"found":true,"val":"from-w2"}`, base.Add(4*time.Second), openTest)
			w2Read.TestModeInfo.Consume = models.ConsumeCursorSaturate
			onlyW2URL := "http://svc.local/only-w2/item"
			w2Only := makeR5ProdMock("w2-only", http.MethodGet, onlyW2URL, "", "", `{"only":"w2"}`, base.Add(5*time.Second), openTest)
			w2Only.TestModeInfo.Consume = models.ConsumeReuse

			allMocks := []*models.Mock{w1ReadMiss, w1Write, w1ReadHit, w2Read, w2Only}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			if openTest {
				mm.SetMocksWithWindow(allMocks, nil, base, base.Add(10*time.Minute))
			} else {
				mm.SetMocksWithWindow(nil, allMocks, models.BaseTime, base.Add(10*time.Minute))
			}

			p := &proxy.Proxy{}
			p.SetMappedUniverse([]string{"w1-read-miss", "w1-write", "w1-read-hit", "w2-read", "w2-only"})
			p.SetWorkerScope(101, []string{"w1-read-miss", "w1-write", "w1-read-hit"})
			p.SetWorkerScope(102, []string{"w2-read", "w2-only"})
			v1 := p.WorkerViewForTest(101, mm)
			v2 := p.WorkerViewForTest(102, mm)

			h := httpparser.New(zap.NewNop())

			// 1. Worker 101: read miss.
			c, mk, rb := sendR5HTTP(t, h, v1, http.MethodGet, readURL, "", "")
			if c != http.StatusOK || rb != `{"found":false}` {
				t.Fatalf("[%s v1 read1] want 200 found:false, got code=%d mock=%q body=%q", mode, c, mk, rb)
			}
			// 2. Worker 101: write.
			c, mk, rb = sendR5HTTP(t, h, v1, http.MethodPost, writeURL, "", `{"id":"shared-key","val":"from-w1"}`)
			if c != http.StatusOK || rb != `{"ok":true,"writer":"w1"}` {
				t.Fatalf("[%s v1 write] want 200 writer:w1, got code=%d mock=%q body=%q", mode, c, mk, rb)
			}
			// 3. Worker 102: call on view 2 -> gets w2's own answer (never poisons v1's cursor/cache).
			c, mk, rb = sendR5HTTP(t, h, v2, http.MethodGet, readURL, "", "")
			if c != http.StatusOK || rb != `{"found":true,"val":"from-w2"}` {
				t.Fatalf("[%s v2 read] want 200 from-w2, got code=%d mock=%q body=%q", mode, c, mk, rb)
			}
			// 4. Worker 101: follow-up read -> returns w1's written value!
			c, mk, rb = sendR5HTTP(t, h, v1, http.MethodGet, readURL, "", "")
			if c != http.StatusOK || rb != `{"found":true,"val":"from-w1"}` {
				t.Fatalf("[%s v1 read2] want 200 from-w1, got code=%d mock=%q body=%q", mode, c, mk, rb)
			}
			// 5. Cross-worker refusal isolation (httpRefusalCacheSlot): Worker 101
			// misses a route owned ONLY by Worker 102 -> refused, must NOT poison
			// Worker 102's subsequent call on the exact same route.
			c, _, _ = sendR5HTTP(t, h, v1, http.MethodGet, onlyW2URL, "", "")
			if c == http.StatusOK {
				t.Fatalf("[%s v1 only-w2] want refusal, got 200", mode)
			}
			c, mk, rb = sendR5HTTP(t, h, v2, http.MethodGet, onlyW2URL, "", "")
			if c != http.StatusOK || rb != `{"only":"w2"}` {
				t.Fatalf("[%s v2 only-w2] want 200 only:w2 after v1 refusal, got code=%d mock=%q body=%q", mode, c, mk, rb)
			}
		})
	}
}

// TestHTTP_R8_WrongDayDateOnMarkedRowRefused pins B1 (21:39c): a noise mark on
// body.ids[] admits today's clock-moved calendar date, but strictly refuses an
// arbitrary wrong-day date (e.g. 2026-01-01 when clock moved 2026-12-28 ->
// 2026-12-29) on both array and scalar POST lookup paths.
func TestHTTP_R8_WrongDayDateOnMarkedRowRefused(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	recDay := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveDay := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name      string
		url       string
		recBody   string
		noiseKey  string
		rightBody string
		wrongBody string
	}{
		{
			name:      "array_marked_date_clock_rule",
			url:       "http://127.0.0.1:8097/own/find",
			recBody:   `{"ids":["e3000001-7f3a-4b9c-8d12-901234567890"],"before":"2026-12-28","tenant":"t1"}`,
			noiseKey:  "body.ids[]",
			rightBody: `{"ids":["f3000002-7f3a-4b9c-8d12-901234567890"],"before":"2026-12-29","tenant":"t1"}`,
			wrongBody: `{"ids":["f3000003-7f3a-4b9c-8d12-901234567890"],"before":"2026-01-01","tenant":"t1"}`,
		},
		{
			name:      "scalar_marked_date_clock_rule",
			url:       "http://127.0.0.1:8097/own/lookup",
			recBody:   `{"id":"e4000001-7f3a-4b9c-8d12-901234567890","before":"2026-12-28","tenant":"t1"}`,
			noiseKey:  "body.id",
			rightBody: `{"id":"f4000002-7f3a-4b9c-8d12-901234567890","before":"2026-12-29","tenant":"t1"}`,
			wrongBody: `{"id":"f4000003-7f3a-4b9c-8d12-901234567890","before":"2026-01-01","tenant":"t1"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marked := makeR5ProdMock("marked-p1", http.MethodPost, tc.url, "", tc.recBody, `{"ans":"marked-ok"}`, recDay.Add(45*time.Second), false)
			marked.Spec.ReqBodyNoise = map[string][]string{tc.noiseKey: {}}
			marked.TestModeInfo.Consume = models.ConsumeCursorSaturate

			mm := buildR5MultiPauseEnv(t, recDay, liveDay, 3, []*models.Mock{marked}, nil, 1, false)
			h := httpparser.New(zap.NewNop())
			// Right clock-moved day (2026-12-28 -> 2026-12-29) must answer 200.
			c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, tc.url, "", tc.rightBody)
			if c != http.StatusOK || rb != `{"ans":"marked-ok"}` {
				t.Fatalf("%s right-day: want 200 marked-ok, got code=%d mock=%q body=%q", tc.name, c, mk, rb)
			}
			// Wrong arbitrary day (2026-01-01) must be strictly refused (502).
			c, mk, rb = sendR5HTTP(t, h, mm, http.MethodPost, tc.url, "", tc.wrongBody)
			if c == http.StatusOK {
				t.Fatalf("%s wrong-day (2026-01-01): unexpectedly answered 200 mock=%q body=%q, want refusal", tc.name, mk, rb)
			}
		})
	}
}

// TestHTTP_R8_PollK1AndK3_PresentPauseLastAnswerRepeats_AllPaths verifies
// POLLK=1 and POLLK=3: with 40 equal polls in pauses 1-2
// answering A and only K=1 or K=3 equal polls in pause 3 answering B1..BK
// (last = BK), calls 1..5 AND 200 concurrent callers in pause 3 (both gap and
// open) must repeat pause 3's LAST answer BK on every call K+1..N, never older
// pause A, across small (<=256), scalar ShapeBucket (>256), and array (>256)
// paths.
func TestHTTP_R8_PollK1AndK3_PresentPauseLastAnswerRepeats_AllPaths(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 29, 4, 0, 0, 0, time.UTC)

	for _, kind := range []struct {
		name      string
		fillerN   int
		method    string
		url       string
		body      string
		fillerURL func(i int) string
		fillerB   func(i int) string
	}{
		{
			name:    "small_get",
			fillerN: 0,
			method:  http.MethodGet,
			url:     "http://127.0.0.1:8097/own/ced3789a-a51f-4fb8-a3c9-5fe1e901eac3",
			fillerURL: func(i int) string {
				return fmt.Sprintf("http://127.0.0.1:8097/own/%08x-a51f-4fb8-a3c9-5fe1e901%04x", 0x10000000+i, i)
			},
			fillerB: func(int) string { return "" },
		},
		{
			name:    "bucket_get_300",
			fillerN: 300,
			method:  http.MethodGet,
			url:     "http://127.0.0.1:8097/own/ced3789a-a51f-4fb8-a3c9-5fe1e901eac3",
			fillerURL: func(i int) string {
				return fmt.Sprintf("http://127.0.0.1:8097/own/%08x-a51f-4fb8-a3c9-5fe1e901%04x", 0x20000000+i, i)
			},
			fillerB: func(int) string { return "" },
		},
		{
			name:      "array_post_300",
			fillerN:   300,
			method:    http.MethodPost,
			url:       "http://127.0.0.1:8097/own/find",
			body:      `{"ids":["ced3789a-a51f-4fb8-a3c9-5fe1e901eac3"]}`,
			fillerURL: func(int) string { return "http://127.0.0.1:8097/own/find" },
			fillerB: func(i int) string {
				return fmt.Sprintf(`{"ids":["%08x-a51f-4fb8-a3c9-5fe1e901%04x"]}`, 0x30000000+i, i)
			},
		},
	} {
		for _, K := range []int{1, 3} {
			for _, openTest := range []bool{false, true} {
				state := "gap"
				targetGap := 3
				if openTest {
					state = "open"
					targetGap = 4
				}
				t.Run(fmt.Sprintf("%s_K%d_%s", kind.name, K, state), func(t *testing.T) {
					var pool []*models.Mock
					// Pause 1: base+45s, Pause 2: base+105s, Pause 3: base+165s (matches buildR5MultiPauseEnv).
					for i := 0; i < 20; i++ {
						m := makeR5ProdMock(fmt.Sprintf("p1-a-%d", i), kind.method, kind.url, "", kind.body, `{"v":"OLD-A"}`, base.Add(45*time.Second+time.Duration(i)*10*time.Millisecond), false)
						m.TestModeInfo.Consume = models.ConsumeCursorSaturate
						pool = append(pool, m)
					}
					for i := 0; i < 20; i++ {
						m := makeR5ProdMock(fmt.Sprintf("p2-a-%d", i), kind.method, kind.url, "", kind.body, `{"v":"OLD-A"}`, base.Add(105*time.Second+time.Duration(i)*10*time.Millisecond), false)
						m.TestModeInfo.Consume = models.ConsumeCursorSaturate
						pool = append(pool, m)
					}
					for i := 0; i < K; i++ {
						ans := fmt.Sprintf(`{"v":"NEW-B-%d"}`, i+1)
						if i == K-1 {
							ans = `{"v":"NEW-B-LAST"}`
						}
						m := makeR5ProdMock(fmt.Sprintf("p3-b-%d", i), kind.method, kind.url, "", kind.body, ans, base.Add(165*time.Second+time.Duration(i)*10*time.Millisecond), false)
						m.TestModeInfo.Consume = models.ConsumeCursorSaturate
						pool = append(pool, m)
					}
					for i := 0; i < kind.fillerN; i++ {
						m := makeR5ProdMock(fmt.Sprintf("filler-%d", i), kind.method, kind.fillerURL(i), "", kind.fillerB(i), fmt.Sprintf(`{"v":"filler-%d"}`, i), base.Add(46*time.Second+time.Duration(i)*2*time.Millisecond), false)
						pool = append(pool, m)
					}
					mm := buildR5MultiPauseEnv(t, base, base.Add(time.Hour), 4, pool, nil, targetGap, openTest)

					h := httpparser.New(zap.NewNop())
					// 5 serial calls: calls 1..K walk B-1..B-LAST, calls K+1..5 MUST repeat NEW-B-LAST (never OLD-A).
					for call := 1; call <= 5; call++ {
						c, mk, rb := sendR5HTTP(t, h, mm, kind.method, kind.url, "", kind.body)
						if c != http.StatusOK || strings.Contains(rb, "OLD-A") {
							t.Fatalf("serial call %d: got code=%d mock=%q body=%q (OLD-A leaked!)", call, c, mk, rb)
						}
						if call >= K && rb != `{"v":"NEW-B-LAST"}` {
							t.Fatalf("serial call %d (>=K=%d): want NEW-B-LAST, got mock=%q body=%q", call, K, mk, rb)
						}
					}
					// 200 concurrent callers after K exhausted: ALL 200 must get NEW-B-LAST, 0 OLD-A.
					const N = 200
					var wg sync.WaitGroup
					errs := make(chan string, N)
					start := make(chan struct{})
					for i := 0; i < N; i++ {
						wg.Add(1)
						go func(idx int) {
							defer wg.Done()
							<-start
							c, mk, rb := sendR5HTTP(t, h, mm, kind.method, kind.url, "", kind.body)
							if c != http.StatusOK || rb != `{"v":"NEW-B-LAST"}` {
								errs <- fmt.Sprintf("caller %d: code=%d mock=%q body=%q", idx, c, mk, rb)
							}
						}(i)
					}
					close(start)
					wg.Wait()
					close(errs)
					if len(errs) > 0 {
						t.Fatalf("200 concurrent callers: %d/%d failed, first: %s", len(errs), N, <-errs)
					}
				})
			}
		}
	}
}

// TestHTTP_R8_MarkedReadBetweenTests_200ConcurrentNewIDs_NeverUsedUp verifies
// 200 concurrent callers sending 200 brand-new UUIDs
// against ONE marked outside read between tests must all 200/200 be served
// without exhausting or deleting the marked recording (both array POST lookup
// and non-array POST lookup).
func TestHTTP_R8_MarkedReadBetweenTests_200ConcurrentNewIDs_NeverUsedUp(t *testing.T) {
	base := time.Date(2026, 12, 29, 4, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(20 * time.Second), End: base.Add(30 * time.Second)},
		{TestCase: "test-2", Start: base.Add(60 * time.Second), End: base.Add(70 * time.Second)},
	}
	t1 := makeR5ProdMock("t1-own", http.MethodGet, "http://svc.local/t1", "", "", `{"t":1}`, base.Add(22*time.Second), true)
	t2 := makeR5ProdMock("t2-own", http.MethodGet, "http://svc.local/t2", "", "", `{"t":2}`, base.Add(62*time.Second), true)

	for _, tc := range []struct {
		name     string
		url      string
		recBody  string
		noiseKey string
		liveBody func(i int) string
	}{
		{
			name:     "array_find_marked",
			url:      "http://svc.local/own/find",
			recBody:  `{"ids":["e1000001-7f3a-4b9c-8d12-901234567890"],"tenant":"t-marked"}`,
			noiseKey: "body.ids[]",
			liveBody: func(i int) string {
				return fmt.Sprintf(`{"ids":["%08x-7f3a-4b9c-8d12-90123456%04x"],"tenant":"t-marked"}`, 0xa2000000+i, i+1)
			},
		},
		{
			name:     "scalar_lookup_marked",
			url:      "http://svc.local/own/lookup",
			recBody:  `{"id":"e2000001-7f3a-4b9c-8d12-901234567890","tenant":"t-marked"}`,
			noiseKey: "body.id",
			liveBody: func(i int) string {
				return fmt.Sprintf(`{"id":"%08x-7f3a-4b9c-8d12-90123456%04x","tenant":"t-marked"}`, 0xb2000000+i, i+1)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marked := makeR5ProdMock("marked-p1", http.MethodPost, tc.url, "", tc.recBody, `{"ans":"marked-ok"}`, base.Add(40*time.Second), false)
			marked.Spec.ReqBodyNoise = map[string][]string{tc.noiseKey: {"string"}}
			marked.TestModeInfo.Consume = models.ConsumeCursorSaturate

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SeedRecordedWindows(windows)
			all := []*models.Mock{t1, t2, marked}
			mm.SetMocksWithWindow([]*models.Mock{t1, t2}, []*models.Mock{marked}, models.BaseTime, base.Add(2*time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{marked.Name})
			mm.ServeExactTest("test-1", []*models.Mock{t1})
			mm.ServeExactPoolWithTrailing("p1", []string{marked.Name}, nil, nil)
			_ = all

			h := httpparser.New(zap.NewNop())
			const N = 200
			var wg sync.WaitGroup
			errs := make(chan string, N)
			start := make(chan struct{})
			for i := 0; i < N; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, tc.url, "", tc.liveBody(idx))
					if c != http.StatusOK || rb != `{"ans":"marked-ok"}` {
						errs <- fmt.Sprintf("caller %d: code=%d mock=%q body=%q", idx, c, mk, rb)
					}
				}(i)
			}
			close(start)
			wg.Wait()
			close(errs)
			if len(errs) > 0 {
				var sample []string
				for e := range errs {
					if len(sample) < 5 {
						sample = append(sample, e)
					}
				}
				t.Fatalf("%s: %d/%d callers failed; sample: %v", tc.name, len(errs), N, sample)
			}
		})
	}
}
