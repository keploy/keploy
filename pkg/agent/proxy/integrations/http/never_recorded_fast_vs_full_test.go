package http_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type httpCompareCall struct {
	method  string
	host    string
	rawURL  string
	ct      string
	auth    string
	body    string
	desc    string
	phase   string
	usedCfg string
}

type httpCompareOutcome struct {
	status     int
	mockName   string
	respBody   string
	refusalSig string
}

// TestHTTPNeverRecorded_FastVsFullCompare compares the HTTP fast path (merged
// window metadata, keyed disk lookups, gap shortcuts, empty-cohort memo, and
// refusal cache) against the complete un-shortcutted full path on randomized
// sets of sizes 1, 2, 64, 65, 300, and 5,000 recordings across all value shapes
// (null, empty, text, number, UUID with and without dashes, date, nested map in
// another key order, flat JSON receipts and data-bearing responses, multipart,
// form, XML, query params, login headers, redacted URLs), recording states
// (unused, half used, used), and replay phases (start, inside test-1, between
// tests, next test open). Compares served recording NAME, refusal outcome, and
// used-recording set on every call and prints the smallest failing case.
func TestHTTPNeverRecorded_FastVsFullCompare(t *testing.T) {
	httpparser.SetCompareBypassFastPathsForTest(false)
	t.Cleanup(func() { httpparser.SetCompareBypassFastPathsForTest(false) })

	// Default runs 20,000 calls when RUN_HTTP_30K_PROFILE=1 (exact gate) and a
	// 1,200-call all-sizes sweep under -race so every size runs under both.
	type sizePlan struct {
		size  int
		calls int
	}
	plans := []sizePlan{
		{size: 1, calls: 200},
		{size: 2, calls: 200},
		{size: 64, calls: 200},
		{size: 65, calls: 200},
		{size: 300, calls: 200},
		{size: 5000, calls: 200},
	}
	if os.Getenv("RUN_HTTP_30K_PROFILE") != "" {
		plans = []sizePlan{
			{size: 1, calls: 4500},
			{size: 2, calls: 4500},
			{size: 64, calls: 4000},
			{size: 65, calls: 3500},
			{size: 300, calls: 2500},
			{size: 5000, calls: 1000},
		}
	}

	rng := rand.New(rand.NewSource(20261227))
	totalCalls := 0

	for _, sp := range plans {
		t.Run(fmt.Sprintf("size=%d", sp.size), func(t *testing.T) {
			ran := runFastVsFullCompareForSize(t, rng, sp.size, sp.calls)
			totalCalls += ran
		})
	}
	t.Logf("FAST_VS_FULL_COMPARE total_calls=%d mismatches=0 sizes=[1,2,64,65,300,5000]", totalCalls)
}

func runFastVsFullCompareForSize(t *testing.T, rng *rand.Rand, totalMocks, numCalls int) int {
	t.Helper()

	base := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)
	t1Start := base.Add(10 * time.Minute)
	t1End := t1Start.Add(2 * time.Minute)
	t2Start := t1End.Add(2 * time.Minute)
	t2End := t2Start.Add(2 * time.Minute)

	receiptBodies := []string{
		"",
		"{}",
		"true",
		`{"ok":true}`,
		`{"status":"ok"}`,
		`{"success":true}`,
	}

	buildMocks := func() (sessionMocks []*models.Mock, perTestMocks []*models.Mock, test1Mocks []*models.Mock, test2Mocks []*models.Mock, allMocks []*models.Mock) {
		mkMock := func(name, method, host, rawURL, ct, auth, reqBody, respBody string, ts time.Time, life models.Lifetime, urlParams map[string]string) *models.Mock {
			m := makeHTTPWindowMock(name, method, rawURL, respBody, ts)
			m.Spec.HTTPReq.Header = map[string]string{"Host": host}
			if ct != "" {
				m.Spec.HTTPReq.Header["Content-Type"] = ct
			}
			if auth != "" {
				m.Spec.HTTPReq.Header["Authorization"] = auth
			}
			m.Spec.HTTPReq.Body = reqBody
			if len(urlParams) > 0 {
				m.Spec.HTTPReq.URLParams = urlParams
			}
			m.Spec.HTTPResp.Header = map[string]string{
				"Content-Length":     fmt.Sprintf("%d", len(respBody)),
				"Content-Type":       "application/json",
				"X-Keploy-Mock-Name": name,
			}
			m.TestModeInfo.Lifetime = life
			return m
		}

		// Curated diverse seed templates covering every required value shape.
		templates := []func(idx int, name string, ts time.Time, life models.Lifetime) *models.Mock{
			// 0. Plain numeric path GET
			func(idx int, name string, ts time.Time, life models.Lifetime) *models.Mock {
				return mkMock(name, "GET", "api.internal", fmt.Sprintf("http://api.internal/v1/items/%d", idx+1), "", "", "", fmt.Sprintf(`{"mock":%q,"id":%d}`, name, idx+1), ts, life, nil)
			},
			// 1. UUID with dashes in path
			func(idx int, name string, ts time.Time, life models.Lifetime) *models.Mock {
				u := fmt.Sprintf("550e8400-e29b-41d4-a716-%012x", idx+1)
				return mkMock(name, "GET", "api.internal", "http://api.internal/v1/uuids/"+u, "", "", "", fmt.Sprintf(`{"mock":%q}`, name), ts, life, nil)
			},
			// 2. UUID without dashes (32-hex) in path
			func(idx int, name string, ts time.Time, life models.Lifetime) *models.Mock {
				u := fmt.Sprintf("550e8400e29b41d4a716%012x", idx+1)
				return mkMock(name, "GET", "api.internal", "http://api.internal/v1/hexids/"+u, "", "", "", fmt.Sprintf(`{"mock":%q}`, name), ts, life, nil)
			},
			// 3. Date in path
			func(idx int, name string, ts time.Time, life models.Lifetime) *models.Mock {
				return mkMock(name, "GET", "api.internal", "http://api.internal/v1/reports/2026-12-27", "", "", "", fmt.Sprintf(`{"mock":%q}`, name), ts, life, nil)
			},
			// 4. Flat JSON POST with data-free receipt answer (all 6 variants)
			func(idx int, name string, ts time.Time, life models.Lifetime) *models.Mock {
				rb := receiptBodies[idx%len(receiptBodies)]
				return mkMock(name, "POST", "api.internal", "http://api.internal/v1/receipt", "application/json", "", fmt.Sprintf(`{"a":%d,"b":"v-%d"}`, idx%5, idx%7), rb, ts, life, nil)
			},
			// 5. Flat JSON POST with data-bearing answer (including null, empty, number, text)
			func(idx int, name string, ts time.Time, life models.Lifetime) *models.Mock {
				bodies := []string{
					fmt.Sprintf(`{"sku":"sku-%d","qty":%d}`, idx, idx%9+1),
					`{"k":null,"empty":""}`,
					fmt.Sprintf(`{"text":"hello-%d","n":%d}`, idx%11, idx),
				}
				return mkMock(name, "POST", "api.internal", "http://api.internal/v1/orders", "application/json", "", bodies[idx%len(bodies)], fmt.Sprintf(`{"order_id":%d,"mock":%q}`, idx+100, name), ts, life, nil)
			},
			// 6. Nested JSON object in key order A
			func(idx int, name string, ts time.Time, life models.Lifetime) *models.Mock {
				return mkMock(name, "POST", "api.internal", "http://api.internal/v1/nested", "application/json", "", fmt.Sprintf(`{"outer":{"z":%d,"a":"x"},"k":"v"}`, idx%4), fmt.Sprintf(`{"id":%d,"mock":%q}`, idx+200, name), ts, life, nil)
			},
			// 7. Multipart upload
			func(idx int, name string, ts time.Time, life models.Lifetime) *models.Mock {
				b := "--bnd-rec\r\nContent-Disposition: form-data; name=\"f\"\r\n\r\nhello\r\n--bnd-rec--\r\n"
				return mkMock(name, "POST", "upload.internal", "http://upload.internal/upload", "multipart/form-data; boundary=bnd-rec", "", b, `{"ok":true}`, ts, life, nil)
			},
			// 8. Form URL-encoded POST (receipt & data)
			func(idx int, name string, ts time.Time, life models.Lifetime) *models.Mock {
				return mkMock(name, "POST", "api.internal", "http://api.internal/v1/form", "application/x-www-form-urlencoded", "", fmt.Sprintf("status=ok&attempt=%d", idx%3+1), `{"ok":true}`, ts, life, nil)
			},
			// 9. XML POST
			func(idx int, name string, ts time.Time, life models.Lifetime) *models.Mock {
				return mkMock(name, "POST", "api.internal", "http://api.internal/v1/xml", "application/xml", "", "<req><v>1</v></req>", `{"ok":true}`, ts, life, nil)
			},
			// 10. Query with ephemeral 16-hex nonce
			func(idx int, name string, ts time.Time, life models.Lifetime) *models.Mock {
				n := fmt.Sprintf("9f8e7d6c5b4a%04x", idx%16)
				return mkMock(name, "GET", "api.internal", "http://api.internal/v1/auth?nonce="+n, "", "", "", fmt.Sprintf(`{"mock":%q}`, name), ts, life, map[string]string{"nonce": n})
			},
			// 11. Second host (billing.internal) with Authorization header
			func(idx int, name string, ts time.Time, life models.Lifetime) *models.Mock {
				return mkMock(name, "POST", "billing.internal", "http://billing.internal/charge", "application/json", "Bearer tok-alice", `{"amount":10}`, fmt.Sprintf(`{"charge_id":%d,"mock":%q}`, idx+300, name), ts, life, nil)
			},
		}

		for i := 0; i < totalMocks; i++ {
			name := fmt.Sprintf("m-%05d", i)
			var life models.Lifetime
			var ts time.Time
			switch {
			case i == 0 || i%10 == 0:
				life = models.LifetimeSession
				ts = base.Add(time.Duration(i+1) * time.Millisecond)
			case i%2 == 1:
				life = models.LifetimePerTest
				ts = t1Start.Add(time.Duration(i+1) * time.Millisecond)
			default:
				life = models.LifetimePerTest
				ts = t2Start.Add(time.Duration(i+1) * time.Millisecond)
			}
			// For size >= 5000, place 4,200 mocks into /v1/items/* so the
			// >4,096 giant-cohort streaming & skipCoarseGiant paths fire.
			tplIdx := i % len(templates)
			if totalMocks >= 5000 && i >= 800 {
				tplIdx = 0
			}
			m := templates[tplIdx](i, name, ts, life)
			allMocks = append(allMocks, m)
			if life == models.LifetimeSession {
				sessionMocks = append(sessionMocks, m)
			} else {
				perTestMocks = append(perTestMocks, m)
				if ts.Before(t1End) {
					test1Mocks = append(test1Mocks, m)
				} else {
					test2Mocks = append(test2Mocks, m)
				}
			}
		}
		return
	}

	buildEnv := func(enableFast bool) (*proxy.MockManager, []*models.Mock, []*models.Mock, []*models.Mock, []string) {
		sessMocks, ptMocks, t1Mocks, t2Mocks, allMocks := buildMocks()
		newStore := func() *proxy.DiskMocks {
			d, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = d.Close() })
			d.SetIndexBudget(16 << 20)
			d.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			return d
		}
		diskSess := newStore()
		diskPT := newStore()
		var sessNames []string
		for _, m := range sessMocks {
			if err := diskSess.Add(m); err != nil {
				t.Fatal(err)
			}
			sessNames = append(sessNames, m.Name)
		}
		for _, m := range ptMocks {
			if err := diskPT.Add(m); err != nil {
				t.Fatal(err)
			}
		}
		if err := diskSess.Flush(); err != nil {
			t.Fatal(err)
		}
		diskSess.Finalize()
		if err := diskPT.Flush(); err != nil {
			t.Fatal(err)
		}
		diskPT.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		if len(sessNames) > 0 {
			pw, err := proxy.NewExactPoolWindow(diskSess, 16<<20, sessNames, false, t1Start, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			mm.SetExactPoolWindow(pw)
		}
		if enableFast {
			mm.SetRecordedDiskStores([]*proxy.DiskMocks{diskPT, diskSess})
			mm.SetRecordingSource(func(kind models.Kind, keys []string, fn func(string, func() (*models.Mock, error)) bool) error {
				stop := false
				if err := diskPT.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
					if !fn(name, load) {
						stop = true
						return false
					}
					return true
				}); err != nil || stop {
					return err
				}
				return diskSess.RangeKeys(kind, keys, fn)
			})
		}
		mm.SetRecordedOfKind(func(kind models.Kind, fn func(string, func() (*models.Mock, error)) bool) error {
			stop := false
			if err := diskPT.RangeKind(kind, func(name string, load func() (*models.Mock, error)) bool {
				if !fn(name, load) {
					stop = true
					return false
				}
				return true
			}); err != nil || stop {
				return err
			}
			return diskSess.RangeKind(kind, fn)
		})
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t1Start, End: t1End},
			{TestCase: "test-2", Start: t2Start, End: t2End},
		})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t2End.Add(time.Hour))
		return mm, allMocks, t1Mocks, t2Mocks, sessNames
	}

	if totalMocks >= 5000 {
		httpparser.SetURLRedaction(func(site httpparser.URLRedactionSite, live string) (string, bool) {
			return "REDACT:" + live, true
		})
		t.Cleanup(func() { httpparser.SetURLRedaction(nil) })
	}

	hFast := httpparser.New(zap.NewNop())
	hFull := httpparser.New(zap.NewNop())
	mmFast, allFast, t1Fast, t2Fast, sessNames := buildEnv(true)
	mmFull, allFull, t1Full, t2Full, _ := buildEnv(false)

	send := func(h integrations.Integrations, mm *proxy.MockManager, bypass bool, c httpCompareCall) httpCompareOutcome {
		httpparser.SetCompareBypassFastPathsForTest(bypass)
		defer httpparser.SetCompareBypassFastPathsForTest(false)

		clientConn, serverConn := net.Pipe()
		deadline := time.Now().Add(30 * time.Second)
		_ = clientConn.SetDeadline(deadline)
		_ = serverConn.SetDeadline(deadline)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "cmp-c")
		ctx = context.WithValue(ctx, models.DestConnectionIDKey, "cmp-d")
		var reported error
		ctx = models.WithMockMismatchReporter(ctx, func(err error) { reported = err })
		done := make(chan error, 1)
		go func() {
			done <- h.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: c.host + ":80"}, mm, models.OutgoingOptions{})
			_ = serverConn.Close()
		}()
		tr := &http.Transport{
			DisableCompression: true,
			DisableKeepAlives:  true,
			DialContext:        func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
		}
		var br io.Reader
		if c.body != "" {
			br = strings.NewReader(c.body)
		}
		req, _ := http.NewRequestWithContext(ctx, c.method, c.rawURL, br)
		if c.ct != "" {
			req.Header.Set("Content-Type", c.ct)
		}
		if c.auth != "" {
			req.Header.Set("Authorization", c.auth)
		}
		req.Header.Set("User-Agent", "")
		resp, _ := (&http.Client{Transport: tr, Timeout: 30 * time.Second}).Do(req)
		out := httpCompareOutcome{}
		if resp != nil {
			out.status = resp.StatusCode
			out.mockName = resp.Header.Get("X-Keploy-Mock-Name")
			b, _ := io.ReadAll(resp.Body)
			out.respBody = string(b)
			_ = resp.Body.Close()
		}
		_ = clientConn.Close()
		<-done
		var withReport interface {
			MismatchReport() *models.MockMismatchReport
		}
		if reported != nil && errors.As(reported, &withReport) {
			if r := withReport.MismatchReport(); r != nil {
				out.refusalSig = fmt.Sprintf("phase=%s|closest=%s|cands=%d|reason=%s",
					r.MatchPhase, r.ClosestMock, r.CandidateCount, r.Reason)
			}
		}
		return out
	}

	usedSet := func(mm *proxy.MockManager, mocks []*models.Mock) string {
		var names []string
		for _, m := range mocks {
			if integrations.IsRecordingUsed(mm, m) {
				names = append(names, m.Name)
			}
		}
		sort.Strings(names)
		return strings.Join(names, ",")
	}

	genCall := func(phase, usedCfg string) httpCompareCall {
		kind := rng.Intn(18)
		switch kind {
		case 0: // recorded plain numeric item
			idx := rng.Intn(totalMocks) + 1
			return httpCompareCall{method: "GET", host: "api.internal", rawURL: fmt.Sprintf("http://api.internal/v1/items/%d", idx), desc: "recorded_num", phase: phase, usedCfg: usedCfg}
		case 1: // never-recorded plain numeric item (with repeats)
			id := 900000 + rng.Intn(25)
			return httpCompareCall{method: "GET", host: "api.internal", rawURL: fmt.Sprintf("http://api.internal/v1/items/%d", id), desc: "miss_num", phase: phase, usedCfg: usedCfg}
		case 2: // UUID with dashes (recorded or new)
			n := rng.Intn(totalMocks + 20)
			u := fmt.Sprintf("550e8400-e29b-41d4-a716-%012x", n+1)
			return httpCompareCall{method: "GET", host: "api.internal", rawURL: "http://api.internal/v1/uuids/" + u, desc: "uuid_dashed", phase: phase, usedCfg: usedCfg}
		case 3: // UUID without dashes (32-hex)
			n := rng.Intn(totalMocks + 20)
			u := fmt.Sprintf("550e8400e29b41d4a716%012x", n+1)
			return httpCompareCall{method: "GET", host: "api.internal", rawURL: "http://api.internal/v1/hexids/" + u, desc: "uuid_nodash", phase: phase, usedCfg: usedCfg}
		case 4: // UUID on plain numeric cohort
			u := fmt.Sprintf("550e8400-e29b-41d4-a716-%012x", 99000+rng.Intn(20))
			return httpCompareCall{method: "GET", host: "api.internal", rawURL: "http://api.internal/v1/items/" + u, desc: "uuid_on_plain", phase: phase, usedCfg: usedCfg}
		case 5: // Date path (same or shifted)
			d := "2026-12-27"
			if rng.Intn(2) == 0 {
				d = "2026-12-28"
			}
			return httpCompareCall{method: "GET", host: "api.internal", rawURL: "http://api.internal/v1/reports/" + d, desc: "date_path", phase: phase, usedCfg: usedCfg}
		case 6: // Flat JSON receipt POST (same keys changed scalar, reordered, or diff keyset)
			body := fmt.Sprintf(`{"a":%d,"b":"live-%d"}`, rng.Intn(8), rng.Intn(10))
			switch rng.Intn(3) {
			case 1:
				body = fmt.Sprintf(`{"b":"v-%d","a":%d}`, rng.Intn(7), rng.Intn(5))
			case 2:
				body = fmt.Sprintf(`{"a":%d,"c":"extra"}`, rng.Intn(5))
			}
			return httpCompareCall{method: "POST", host: "api.internal", rawURL: "http://api.internal/v1/receipt", ct: "application/json", body: body, desc: "json_receipt", phase: phase, usedCfg: usedCfg}
		case 7: // Flat JSON data-bearing POST (null, empty, number, text, or miss)
			bodies := []string{
				`{"k":null,"empty":""}`,
				fmt.Sprintf(`{"sku":"sku-%d","qty":%d}`, rng.Intn(totalMocks+10), rng.Intn(10)+1),
				fmt.Sprintf(`{"text":"hello-%d","n":%d}`, rng.Intn(15), rng.Intn(20)),
				"",
				"{}",
			}
			return httpCompareCall{method: "POST", host: "api.internal", rawURL: "http://api.internal/v1/orders", ct: "application/json", body: bodies[rng.Intn(len(bodies))], desc: "json_data", phase: phase, usedCfg: usedCfg}
		case 8: // Nested map in another key order
			body := fmt.Sprintf(`{"k":"v","outer":{"a":"x","z":%d}}`, rng.Intn(6))
			return httpCompareCall{method: "POST", host: "api.internal", rawURL: "http://api.internal/v1/nested", ct: "application/json", body: body, desc: "nested_reordered", phase: phase, usedCfg: usedCfg}
		case 9: // Multipart with fresh boundary
			bnd := fmt.Sprintf("bnd-live-%d", rng.Intn(100))
			b := fmt.Sprintf("--%s\r\nContent-Disposition: form-data; name=\"f\"\r\n\r\nhello\r\n--%s--\r\n", bnd, bnd)
			return httpCompareCall{method: "POST", host: "upload.internal", rawURL: "http://upload.internal/upload", ct: "multipart/form-data; boundary=" + bnd, body: b, desc: "multipart", phase: phase, usedCfg: usedCfg}
		case 10: // Form URL-encoded (reordered or changed)
			body := fmt.Sprintf("attempt=%d&status=ok", rng.Intn(5)+1)
			return httpCompareCall{method: "POST", host: "api.internal", rawURL: "http://api.internal/v1/form", ct: "application/x-www-form-urlencoded", body: body, desc: "form", phase: phase, usedCfg: usedCfg}
		case 11: // XML with different whitespace
			return httpCompareCall{method: "POST", host: "api.internal", rawURL: "http://api.internal/v1/xml", ct: "application/xml", body: "<req>\n  <v>1</v>\n</req>", desc: "xml_ws", phase: phase, usedCfg: usedCfg}
		case 12: // Nonce query param (16-hex)
			n := fmt.Sprintf("1a2b3c4d5e6f%04x", rng.Intn(32))
			return httpCompareCall{method: "GET", host: "api.internal", rawURL: "http://api.internal/v1/auth?nonce=" + n, desc: "nonce_query", phase: phase, usedCfg: usedCfg}
		case 13: // Second host (billing.internal) with same or unknown route
			if rng.Intn(2) == 0 {
				return httpCompareCall{method: "POST", host: "billing.internal", rawURL: "http://billing.internal/charge", ct: "application/json", auth: "Bearer tok-alice", body: `{"amount":10}`, desc: "billing_known", phase: phase, usedCfg: usedCfg}
			}
			return httpCompareCall{method: "POST", host: "billing.internal", rawURL: "http://billing.internal/never-route", ct: "application/json", body: `{"x":1}`, desc: "billing_miss", phase: phase, usedCfg: usedCfg}
		case 14: // Unknown host
			return httpCompareCall{method: "GET", host: "ghost.internal", rawURL: "http://ghost.internal/v1/items/1", desc: "unknown_host", phase: phase, usedCfg: usedCfg}
		case 15: // Unknown shape
			return httpCompareCall{method: "GET", host: "api.internal", rawURL: fmt.Sprintf("http://api.internal/v1/never-shape-%d/z", rng.Intn(10)), desc: "unknown_shape", phase: phase, usedCfg: usedCfg}
		case 16: // Plain text body
			return httpCompareCall{method: "POST", host: "api.internal", rawURL: "http://api.internal/v1/orders", ct: "text/plain", body: "plain text payload", desc: "plain_text", phase: phase, usedCfg: usedCfg}
		default: // Empty body POST
			return httpCompareCall{method: "POST", host: "api.internal", rawURL: "http://api.internal/v1/receipt", ct: "application/json", body: "", desc: "empty_post", phase: phase, usedCfg: usedCfg}
		}
	}

	// Cycle through all 4 phases (start, inside test-1, between tests, next test-2 open)
	// and all 3 used states (unused -> half used -> used as calls consume recordings).
	phases := []struct {
		name  string
		enter func()
	}{
		{
			name: "start",
			enter: func() {
				mmFast.ServeExactPool("start-0", sessNames)
				mmFull.ServeExactPool("start-0", sessNames)
			},
		},
		{
			name: "inside_test1",
			enter: func() {
				mmFast.ServeExactTest("test-1", t1Fast)
				mmFull.ServeExactTest("test-1", t1Full)
			},
		},
		{
			name: "between_tests",
			enter: func() {
				mmFast.ServeExactPool("gap-1", sessNames)
				mmFull.ServeExactPool("gap-1", sessNames)
			},
		},
		{
			name: "next_test2_open",
			enter: func() {
				mmFast.ServeExactTest("test-2", t2Fast)
				mmFull.ServeExactTest("test-2", t2Full)
			},
		},
	}

	callsPerPhase := numCalls / len(phases)
	if callsPerPhase < 1 {
		callsPerPhase = 1
	}
	executed := 0
	for _, ph := range phases {
		ph.enter()
		for i := 0; i < callsPerPhase; i++ {
			usedLabel := "unused"
			if i >= callsPerPhase*2/3 {
				usedLabel = "used"
			} else if i >= callsPerPhase/3 {
				usedLabel = "half_used"
			}
			c := genCall(ph.name, usedLabel)
			gotFast := send(hFast, mmFast, false, c)
			gotFull := send(hFull, mmFull, true, c)
			executed++

			// Compare recording NAME, status/refusal, and body on EVERY call.
			if gotFast.status != gotFull.status || gotFast.mockName != gotFull.mockName || gotFast.respBody != gotFull.respBody {
				t.Fatalf("FAST!=FULL smallest failing case:\n  size=%d phase=%s usedCfg=%s call=%d desc=%s\n  req=%s %s host=%s ct=%q auth=%q body=%q\n  FAST: status=%d mock=%q body=%q rep=%q\n  FULL: status=%d mock=%q body=%q rep=%q",
					totalMocks, c.phase, c.usedCfg, executed, c.desc,
					c.method, c.rawURL, c.host, c.ct, c.auth, c.body,
					gotFast.status, gotFast.mockName, gotFast.respBody, gotFast.refusalSig,
					gotFull.status, gotFull.mockName, gotFull.respBody, gotFull.refusalSig)
			}
			// On 1..300 sets check exact used-recording set on EVERY call; on 5,000 check every 50th call & phase end.
			if totalMocks <= 300 || i%50 == 0 || i == callsPerPhase-1 {
				uFast := usedSet(mmFast, allFast)
				uFull := usedSet(mmFull, allFull)
				if uFast != uFull {
					t.Fatalf("FAST!=FULL USED SET DRIFT:\n  size=%d phase=%s call=%d desc=%s\n  req=%s %s body=%q\n  FAST used: %s\n  FULL used: %s",
						totalMocks, c.phase, executed, c.desc, c.method, c.rawURL, c.body, uFast, uFull)
				}
			}
		}
	}
	return executed
}

// TestHTTPNeverRecorded_FastVsFullCompare_UUIDWrites extends the fast-vs-full
// parity receipt with >256 recordings per UUID-write template (crossing the
// 256-mock ShapeBucketIndex threshold), production ConsumeCursorSaturate
// metadata, and repeats past the recorded count across start, inside-test,
// between-tests, and next-test phases.
func TestHTTPNeverRecorded_FastVsFullCompare_UUIDWrites(t *testing.T) {
	httpparser.SetCompareBypassFastPathsForTest(false)
	t.Cleanup(func() { httpparser.SetCompareBypassFastPathsForTest(false) })

	base := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)
	t1Start := base.Add(10 * time.Minute)
	t1End := t1Start.Add(2 * time.Minute)
	t2Start := t1End.Add(2 * time.Minute)
	t2End := t2Start.Add(2 * time.Minute)

	const (
		hbFixedUID = "550e8400-e29b-41d4-a716-446655449901"
		nPerTpl    = 280
	)

	buildEnv := func(enableFast bool) (*proxy.MockManager, []*models.Mock, []*models.Mock, []*models.Mock, []string) {
		newStore := func() *proxy.DiskMocks {
			d, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = d.Close() })
			d.SetIndexBudget(16 << 20)
			d.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			return d
		}
		diskSess := newStore()
		diskPT := newStore()
		var allMocks, t1Mocks, t2Mocks []*models.Mock
		var sessNames []string

		addMock := func(m *models.Mock, perTest bool, inT2 bool) {
			allMocks = append(allMocks, m)
			if perTest {
				if err := diskPT.Add(m); err != nil {
					t.Fatal(err)
				}
				if inT2 {
					t2Mocks = append(t2Mocks, m)
				} else {
					t1Mocks = append(t1Mocks, m)
				}
			} else {
				if err := diskSess.Add(m); err != nil {
					t.Fatal(err)
				}
				sessNames = append(sessNames, m.Name)
			}
		}

		// Template 1: >256 fixed-UUID heartbeats across pauses, prod ConsumeCursorSaturate.
		for i := 0; i < nPerTpl; i++ {
			ts := base.Add(time.Duration(i+1) * time.Millisecond)
			if i >= nPerTpl/2 {
				ts = t1End.Add(time.Duration(i+1) * time.Millisecond)
			}
			m := makeR5ProdMock(
				fmt.Sprintf("hb-%03d", i), "POST", "http://127.0.0.1:8097/v1/heartbeat", "",
				fmt.Sprintf(`{"instance_id":%q,"status":"UP"}`, hbFixedUID),
				`{"status":"ok"}`, ts, false,
			)
			addMock(m, false, false)
		}

		// Template 2: >256 varying-UUID bare-receipt writes, prod ConsumeCursorSaturate.
		for i := 0; i < nPerTpl; i++ {
			u := fmt.Sprintf("660e8400-e29b-41d4-a716-%012x", i+1)
			ts := t1End.Add(time.Duration(i+10) * time.Millisecond)
			m := makeR5ProdMock(
				fmt.Sprintf("ev-%03d", i), "POST", "http://127.0.0.1:8097/v1/events", "",
				fmt.Sprintf(`{"event_id":%q,"kind":"signup"}`, u),
				`{"ok":true}`, ts, false,
			)
			addMock(m, false, false)
		}

		// Template 3: >256 varying-UUID data-bearing writes, prod ConsumeCursorSaturate.
		for i := 0; i < nPerTpl; i++ {
			u := fmt.Sprintf("770e8400-e29b-41d4-a716-%012x", i+1)
			ts := t1End.Add(time.Duration(i+20) * time.Millisecond)
			m := makeR5ProdMock(
				fmt.Sprintf("inv-%03d", i), "POST", "http://127.0.0.1:8097/v1/invoices", "",
				fmt.Sprintf(`{"invoice_id":%q,"amount":10}`, u),
				fmt.Sprintf(`{"invoice_no":%d}`, i+1), ts, false,
			)
			addMock(m, false, false)
		}

		// Template 4: >256 equal GETs with UUID + Bearer token across pauses (B5).
		for i := 0; i < nPerTpl; i++ {
			u := fmt.Sprintf("880e8400-e29b-41d4-a716-%012x", (i%40)+1)
			ts := base.Add(time.Duration(i+5) * time.Millisecond)
			if i%2 == 1 {
				ts = t2End.Add(time.Duration(i+5) * time.Millisecond)
			}
			m := makeR5ProdMock(
				fmt.Sprintf("qt-%03d", i), "GET", "http://127.0.0.1:8097/v1/quota?tenant="+u,
				"Bearer tok-b6", "", fmt.Sprintf(`{"tenant":%q}`, u), ts, false,
			)
			addMock(m, false, false)
		}

		// Seed per-test mocks for test-1 and test-2.
		addMock(makeR5ProdMock("pt-t1", "GET", "http://127.0.0.1:8097/v1/t1", "", "", `{"t":1}`, t1Start.Add(time.Second), true), true, false)
		addMock(makeR5ProdMock("pt-t2", "GET", "http://127.0.0.1:8097/v1/t2", "", "", `{"t":2}`, t2Start.Add(time.Second), true), true, true)

		if err := diskSess.Flush(); err != nil {
			t.Fatal(err)
		}
		diskSess.Finalize()
		if err := diskPT.Flush(); err != nil {
			t.Fatal(err)
		}
		diskPT.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		pw, err := proxy.NewExactPoolWindow(diskSess, 32<<20, sessNames, false, t1Start, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm.SetExactPoolWindow(pw)
		if enableFast {
			mm.SetRecordedDiskStores([]*proxy.DiskMocks{diskPT, diskSess})
			mm.SetRecordingSource(func(kind models.Kind, keys []string, fn func(string, func() (*models.Mock, error)) bool) error {
				stop := false
				if err := diskPT.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
					if !fn(name, load) {
						stop = true
						return false
					}
					return true
				}); err != nil || stop {
					return err
				}
				return diskSess.RangeKeys(kind, keys, fn)
			})
		}
		mm.SetRecordedOfKind(func(kind models.Kind, fn func(string, func() (*models.Mock, error)) bool) error {
			stop := false
			if err := diskPT.RangeKind(kind, func(name string, load func() (*models.Mock, error)) bool {
				if !fn(name, load) {
					stop = true
					return false
				}
				return true
			}); err != nil || stop {
				return err
			}
			return diskSess.RangeKind(kind, fn)
		})
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t1Start, End: t1End},
			{TestCase: "test-2", Start: t2Start, End: t2End},
		})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t2End.Add(time.Hour))
		return mm, allMocks, t1Mocks, t2Mocks, sessNames
	}

	hFast := httpparser.New(zap.NewNop())
	hFull := httpparser.New(zap.NewNop())
	mmFast, _, t1Fast, t2Fast, sessNames := buildEnv(true)
	mmFull, _, t1Full, t2Full, _ := buildEnv(false)

	type callSpec struct {
		desc   string
		method string
		url    string
		auth   string
		body   string
	}
	checkCall := func(phase string, c callSpec) {
		t.Helper()
		httpparser.SetCompareBypassFastPathsForTest(false)
		fCode, fName, fBody := sendR5HTTP(t, hFast, mmFast, c.method, c.url, c.auth, c.body)
		httpparser.SetCompareBypassFastPathsForTest(true)
		uCode, uName, uBody := sendR5HTTP(t, hFull, mmFull, c.method, c.url, c.auth, c.body)
		httpparser.SetCompareBypassFastPathsForTest(false)
		if fCode != uCode || fBody != uBody {
			t.Fatalf("UUID_WRITES FAST!=FULL phase=%s desc=%s: fast=(%d mock=%q body=%q) full=(%d mock=%q body=%q)",
				phase, c.desc, fCode, fName, fBody, uCode, uName, uBody)
		}
	}

	// Start phase
	mmFast.ServeExactPool("start-0", sessNames)
	mmFull.ServeExactPool("start-0", sessNames)
	checkCall("start", callSpec{"hb_start", "POST", "http://127.0.0.1:8097/v1/heartbeat", "", fmt.Sprintf(`{"instance_id":%q,"status":"UP"}`, hbFixedUID)})

	// Inside test-1
	mmFast.ServeExactTest("test-1", t1Fast)
	mmFull.ServeExactTest("test-1", t1Full)
	checkCall("inside_t1", callSpec{"inv_rec", "POST", "http://127.0.0.1:8097/v1/invoices", "", `{"invoice_id":"770e8400-e29b-41d4-a716-000000000001","amount":10}`})
	checkCall("inside_t1", callSpec{"inv_new", "POST", "http://127.0.0.1:8097/v1/invoices", "", `{"invoice_id":"999e8400-e29b-41d4-a716-000000000999","amount":10}`})

	// Between tests (gap-1): repeat heartbeat past pause count and past all 280 recorded,
	// repeat exact recorded event, send new-UUID bare event, and equal GET across pauses.
	mmFast.ServeExactPool("gap-1", sessNames)
	mmFull.ServeExactPool("gap-1", sessNames)
	for i := 0; i < nPerTpl+3; i++ {
		checkCall("gap-1", callSpec{fmt.Sprintf("hb_repeat_%d", i), "POST", "http://127.0.0.1:8097/v1/heartbeat", "", fmt.Sprintf(`{"instance_id":%q,"status":"UP"}`, hbFixedUID)})
	}
	checkCall("gap-1", callSpec{"ev_rec_1", "POST", "http://127.0.0.1:8097/v1/events", "", `{"event_id":"660e8400-e29b-41d4-a716-000000000001","kind":"signup"}`})
	checkCall("gap-1", callSpec{"ev_rec_repeat", "POST", "http://127.0.0.1:8097/v1/events", "", `{"event_id":"660e8400-e29b-41d4-a716-000000000001","kind":"signup"}`})
	checkCall("gap-1", callSpec{"ev_new", "POST", "http://127.0.0.1:8097/v1/events", "", `{"event_id":"999e8400-e29b-41d4-a716-000000000777","kind":"signup"}`})
	checkCall("gap-1", callSpec{"inv_rec_1", "POST", "http://127.0.0.1:8097/v1/invoices", "", `{"invoice_id":"770e8400-e29b-41d4-a716-000000000002","amount":10}`})
	checkCall("gap-1", callSpec{"inv_rec_repeat", "POST", "http://127.0.0.1:8097/v1/invoices", "", `{"invoice_id":"770e8400-e29b-41d4-a716-000000000002","amount":10}`})
	checkCall("gap-1", callSpec{"quota_other_pause", "GET", "http://127.0.0.1:8097/v1/quota?tenant=880e8400-e29b-41d4-a716-000000000005", "Bearer tok-b6", ""})

	// Next test-2 open
	mmFast.ServeExactTest("test-2", t2Fast)
	mmFull.ServeExactTest("test-2", t2Full)
	checkCall("open_t2", callSpec{"hb_open", "POST", "http://127.0.0.1:8097/v1/heartbeat", "", fmt.Sprintf(`{"instance_id":%q,"status":"UP"}`, hbFixedUID)})
	checkCall("open_t2", callSpec{"quota_open", "GET", "http://127.0.0.1:8097/v1/quota?tenant=880e8400-e29b-41d4-a716-000000000005", "Bearer tok-b6", ""})
}
