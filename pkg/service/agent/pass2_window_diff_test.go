package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	mysqlreplayer "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func diffTestMySQLMock(name, sql string, ts time.Time, lt models.Lifetime, pad int) *models.Mock {
	meta := map[string]string{"type": "mocks", "connID": "c1", "pad": strings.Repeat("p", pad)}
	if lt == models.LifetimePerTest {
		meta[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: meta,
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Query: sql},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7}, Type: "OK"},
					Message: &mysql.OKPacket{AffectedRows: 1},
				},
				Payload: name,
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(2 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: lt},
	}
}

func diffTestHTTPMock(name, method, path, body string, ts time.Time, lt models.Lifetime, pad int) *models.Mock {
	hdr := map[string]string{"Host": "api.internal"}
	if body != "" {
		hdr["Content-Type"] = "application/json"
	}
	meta := map[string]string{"type": "mocks"}
	if lt == models.LifetimePerTest {
		meta[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: meta,
			HTTPReq: &models.HTTPReq{
				Method: models.Method(method),
				URL:    "http://api.internal" + path,
				Header: hdr,
				Body:   body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"mock":"` + name + `","pad":"` + strings.Repeat("h", pad) + `"}`,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(2 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: lt},
	}
}

func diffTestDNSMock(name, host string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.DNS,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			DNSReq:           &models.DNSReq{Name: host, Qtype: 1},
			DNSResp:          &models.DNSResp{Rcode: 0},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

func diffTestPinnedMock(name string, kind models.Kind, ts time.Time, pad int) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    kind,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", "pad": strings.Repeat("k", pad)},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

func runPass2ReplayDiffArm(t *testing.T, withRestart, withFiltered bool) ([]string, proxyPkg.UnfilteredWindowStats, bool) {
	t.Helper()
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	first := base.Add(10 * time.Second)
	const numTests = 16
	span := time.Duration(numTests) * 10 * time.Second
	win := func(i int) (time.Time, time.Time) {
		s := first.Add(time.Duration(i) * 10 * time.Second)
		return s, s.Add(2 * time.Second)
	}

	var unf []*models.Mock
	for k := 0; k < 10; k++ {
		for j := 0; j < 16; j++ {
			ts := first.Add(time.Duration(j)*span/16 + time.Duration(k)*7*time.Millisecond)
			unf = append(unf, diffTestMySQLMock(fmt.Sprintf("u-my-%02d-%02d", k, j), fmt.Sprintf("SELECT v FROM rvt WHERE k = %d", k), ts, models.LifetimeSession, 6000))
		}
	}
	for j := 0; j < 200; j++ {
		ts := first.Add(time.Duration(j)*span/200 + 3*time.Millisecond)
		unf = append(unf, diffTestMySQLMock(fmt.Sprintf("u-giant-%04d", j), "SELECT g FROM rvgiant WHERE x = 1", ts, models.LifetimeSession, 0))
	}
	for k := 0; k < 8; k++ {
		for j := 0; j < 12; j++ {
			ts := first.Add(time.Duration(j)*span/12 + time.Duration(k)*11*time.Millisecond)
			unf = append(unf, diffTestHTTPMock(fmt.Sprintf("u-http-%02d-%02d", k, j), "GET", fmt.Sprintf("/api/item/%d", k), "", ts, models.LifetimeSession, 6000))
		}
	}
	for k := 0; k < 5; k++ {
		for j := 0; j < 6; j++ {
			ts := first.Add(time.Duration(j)*span/6 + time.Duration(k)*13*time.Millisecond)
			unf = append(unf, diffTestHTTPMock(fmt.Sprintf("u-post-%02d-%02d", k, j), "POST", "/api/submit", fmt.Sprintf(`{"q":%d,"r":%d}`, k, j), ts, models.LifetimeSession, 100))
		}
	}
	for k := 0; k < 5; k++ {
		for j := 0; j < 6; j++ {
			ts := first.Add(time.Duration(j)*span/6 + time.Duration(k)*17*time.Millisecond)
			unf = append(unf, diffTestDNSMock(fmt.Sprintf("u-dns-%02d-%02d", k, j), fmt.Sprintf("host-%d.rv.local.", k), ts))
		}
	}
	for j := 0; j < 3; j++ {
		unf = append(unf, diffTestMySQLMock(fmt.Sprintf("u-boot-my-%d", j), "SELECT @@version", base.Add(time.Duration(j+1)*time.Second), models.LifetimeSession, 50))
		unf = append(unf, diffTestMySQLMock(fmt.Sprintf("u-undated-%d", j), "SELECT undated FROM rvu", time.Time{}, models.LifetimeSession, 50))
	}
	for j := 0; j < 2; j++ {
		unf = append(unf, diffTestHTTPMock(fmt.Sprintf("u-boot-http-%d", j), "GET", "/api/boot", "", base.Add(time.Duration(j+2)*time.Second), models.LifetimeSession, 50))
	}
	pinnedKinds := []models.Kind{models.PostgresV3, models.Mongo, models.REDIS, models.GENERIC, models.GRPC_EXPORT, models.KAFKA, models.HTTP2, models.Kind("Pulsar")}
	for _, k := range pinnedKinds {
		for j := 0; j < 8; j++ {
			ts := first.Add(time.Duration(j)*span/8 + 5*time.Millisecond)
			unf = append(unf, diffTestPinnedMock(fmt.Sprintf("u-pin-%s-%02d", k, j), k, ts, 100))
		}
	}

	var filt []*models.Mock
	if withFiltered {
		for i := 0; i < numTests; i++ {
			s, _ := win(i)
			filt = append(filt,
				diffTestMySQLMock(fmt.Sprintf("f-sel-%02d", i), fmt.Sprintf("SELECT p FROM rvpt WHERE id = %d", i), s.Add(100*time.Millisecond), models.LifetimePerTest, 100),
				diffTestMySQLMock(fmt.Sprintf("f-upd-%02d", i), fmt.Sprintf("UPDATE rvpt SET c = c + 1 WHERE id = %d", i), s.Add(200*time.Millisecond), models.LifetimePerTest, 100),
				diffTestHTTPMock(fmt.Sprintf("f-http-%02d", i), "GET", fmt.Sprintf("/api/item/%d", i%8), "", s.Add(300*time.Millisecond), models.LifetimePerTest, 100),
			)
		}
	}

	ctx := context.Background()
	p := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
	t.Cleanup(p.mm.Close)
	cfg := &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}, Test: config.Test{StrictMockWindow: true}}
	a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
	t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })

	streamMocksViaPipe(t, a, len(filt), len(unf),
		func(i int) *models.Mock { return filt[i] },
		func(i int) *models.Mock { return unf[i] },
	)

	var lines []string
	rec := func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	}

	stageBase := func() {
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: models.BaseTime, BeforeTime: first.Add(span + time.Hour), FirstRecordedTestStart: first,
			UseMappingBased: true, StrictMockWindow: true, AgentOwnsConsumed: true,
		}); err != nil {
			t.Fatalf("BaseTime UpdateMockParams: %v", err)
		}
	}
	stageBase()

	cctx := context.WithValue(ctx, models.ClientConnectionIDKey, "c1")
	sql := func(tag, q string) {
		ok, name, miss, err := mysqlreplayer.MatchQueryForReplayDiff(cctx, q, p.mm)
		rec("%s mysql ok=%v name=%s miss=%v err=%v", tag, ok, name, miss != "", err)
	}
	hget := func(tag, method, path, body string) {
		ok, name, err := httpparser.MatchForReplayDiff(cctx, method, "http://api.internal"+path, []byte(body), p.mm)
		rec("%s http ok=%v name=%s err=%v", tag, ok, name, err)
	}
	dnsq := func(tag, host string) {
		f, u, err := p.mm.GetStatelessMocksWithErr(models.DNS, host)
		var fn, un []string
		for _, m := range f {
			fn = append(fn, m.Name)
		}
		for _, m := range u {
			un = append(un, m.Name)
		}
		rec("%s dns filtered=%v unfiltered=%v err=%v", tag, fn, un, err)
	}

	var peakStats proxyPkg.UnfilteredWindowStats
	sawActive := false
	for i := 0; i < numTests; i++ {
		if withRestart && i == 8 {
			stageBase()
		}
		s, e := win(i)
		mapped := i%3 != 2
		var mapping []string
		if mapped {
			if withFiltered {
				mapping = []string{fmt.Sprintf("f-sel-%02d", i), fmt.Sprintf("f-upd-%02d", i), fmt.Sprintf("f-http-%02d", i)}
			}
			mapping = append(mapping, fmt.Sprintf("u-my-%02d-%02d", (i*3)%10, i), fmt.Sprintf("u-http-%02d-%02d", (i+5)%8, (i*12)/16))
		}
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: s, BeforeTime: e,
			UseMappingBased: true, MockMapping: mapping, StrictMockWindow: true, AgentOwnsConsumed: true,
		}); err != nil {
			t.Fatalf("test %d UpdateMockParams: %v", i, err)
		}
		if w := p.mm.ActiveUnfilteredWindow(); w != nil {
			sawActive = true
			st := w.Stats()
			if st.EvictCount > peakStats.EvictCount {
				peakStats = st
			}
		}

		tag := fmt.Sprintf("T%02d", i)
		k1, k2, k3 := (i*3)%10, (i*3+1)%10, (i*7)%10
		sql(tag+" s1", fmt.Sprintf("SELECT v FROM rvt WHERE k = %d", k1))
		sql(tag+" s2", fmt.Sprintf("SELECT v FROM rvt WHERE k = %d", k2))
		sql(tag+" s1b", fmt.Sprintf("SELECT v FROM rvt WHERE k = %d", k1))
		sql(tag+" s3", fmt.Sprintf("SELECT v FROM rvt WHERE k = %d", k3))
		sql(tag+" fuzzy", "SELECT v FROM rvt WHERE k = 999")
		sql(tag+" giant1", "SELECT g FROM rvgiant WHERE x = 1")
		sql(tag+" giant2", "SELECT g FROM rvgiant WHERE x = 1")
		sql(tag+" pt-sel", fmt.Sprintf("SELECT p FROM rvpt WHERE id = %d", i))
		sql(tag+" pt-upd", fmt.Sprintf("UPDATE rvpt SET c = c + 1 WHERE id = %d", i))
		sql(tag+" pt-other", fmt.Sprintf("SELECT p FROM rvpt WHERE id = %d", (i+1)%numTests))
		sql(tag+" boot", "SELECT @@version")
		sql(tag+" undated", "SELECT undated FROM rvu")
		sql(tag+" miss", "SELECT nothing FROM nowhere")
		hget(tag+" g1", "GET", fmt.Sprintf("/api/item/%d", i%8), "")
		hget(tag+" g2", "GET", fmt.Sprintf("/api/item/%d", (i+5)%8), "")
		hget(tag+" g1b", "GET", fmt.Sprintf("/api/item/%d", i%8), "")
		hget(tag+" gfuzzy", "GET", "/api/item/777", "")
		hget(tag+" post", "POST", "/api/submit", fmt.Sprintf(`{"q":%d,"r":%d}`, i%5, (i/5)%6))
		hget(tag+" postfuzzy", "POST", "/api/submit", fmt.Sprintf(`{"q":%d,"r":"zzz"}`, i%5))
		hget(tag+" boot", "GET", "/api/boot", "")
		hget(tag+" miss", "GET", "/nope/miss", "")
		dnsq(tag+" dns", fmt.Sprintf("host-%d.rv.local.", i%5))
		dnsq(tag+" dnsmiss", "host-missing.rv.local.")
		for _, k := range pinnedKinds {
			ms, err := p.mm.GetUnFilteredMocksByKind(k)
			var names []string
			for _, m := range ms {
				names = append(names, fmt.Sprintf("%s:%v", m.Name, m.TestModeInfo.IsFiltered))
			}
			head := ""
			if len(ms) > 0 {
				head = ms[0].Name
			}
			rec("%s pinned %s n=%d head=%s err=%v all=%s", tag, k, len(ms), head, err, strings.Join(names, ","))
			if len(ms) > 0 {
				old := ms[0]
				upd := *old
				upd.TestModeInfo.SortOrder = pkg.GetNextSortNum()
				_ = p.mm.UpdateUnFilteredMock(old, &upd)
			}
		}
	}
	return lines, peakStats, sawActive
}

// TestPass2Window_AgentEndToEndDifferential_TinyVsUnboundedVsOff is the §6.1
// replay-level differential gate: drives Agent.UpdateMockParams across 16
// interleaved mapped and timestamp-mode tests (496 outcomes per run) with real
// MySQL, HTTP/1, DNS, and all 8 pinned kinds, asserting byte-identical outcomes
// between window-tiny (1MiB), window-unbounded (8GiB), and window-off across
// plain, mid-run BaseTime restart, and per-test filtered mock legs in BOTH
// KEPLOY_PROVEN modes (closing B1 and B2).
func TestPass2Window_AgentEndToEndDifferential_TinyVsUnboundedVsOff(t *testing.T) {
	variants := []struct {
		name         string
		withRestart  bool
		withFiltered bool
	}{
		{name: "plain", withRestart: false, withFiltered: false},
		{name: "restart", withRestart: true, withFiltered: false},
		{name: "with_filtered", withRestart: false, withFiltered: true},
	}

	for _, mode := range []string{"", "1"} {
		for _, v := range variants {
			t.Run(fmt.Sprintf("PROVEN=%s/%s", mode, v.name), func(t *testing.T) {
				t.Setenv(provenswitch.Env, mode)

				// Arm 1: window off (v3.9.38 full-pool baseline).
				t.Setenv(proxyPkg.EnvMockWindow, "off")
				t.Setenv(proxyPkg.EnvMockResidentBudget, "")
				offLines, _, offActive := runPass2ReplayDiffArm(t, v.withRestart, v.withFiltered)
				if offActive {
					t.Fatal("window unexpectedly active with KEPLOY_MOCK_WINDOW=off")
				}

				// Arm 2: unbounded window (8GiB).
				t.Setenv(proxyPkg.EnvMockWindow, "")
				t.Setenv(proxyPkg.EnvMockResidentBudget, "8GiB")
				unbLines, _, _ := runPass2ReplayDiffArm(t, v.withRestart, v.withFiltered)

				// Arm 3: forced tiny window (1MiB) — must engage & evict!
				t.Setenv(proxyPkg.EnvMockWindow, "")
				t.Setenv(proxyPkg.EnvMockResidentBudget, "1MiB")
				tinyLines, tinyStats, tinyActive := runPass2ReplayDiffArm(t, v.withRestart, v.withFiltered)
				if !tinyActive {
					t.Fatal("window did not engage under 1MiB budget")
				}
				if tinyStats.EvictCount == 0 {
					t.Fatalf("expected forced eviction under 1MiB budget, got EvictCount=0 (stats=%+v)", tinyStats)
				}

				compare := func(label string, got []string) {
					t.Helper()
					if len(got) != len(offLines) {
						t.Fatalf("%s outcome count=%d != off count=%d", label, len(got), len(offLines))
					}
					diffs := 0
					for i := range offLines {
						if got[i] != offLines[i] {
							if diffs < 10 {
								t.Errorf("%s diff at outcome %d:\n  off: %s\n  got: %s", label, i, offLines[i], got[i])
							}
							diffs++
						}
					}
					if diffs > 0 {
						t.Fatalf("%s differed from window-off in %d/%d outcomes", label, diffs, len(offLines))
					}
				}
				compare("unbounded(8GiB)", unbLines)
				compare("window-tiny(1MiB)", tinyLines)
			})
		}
	}
}
