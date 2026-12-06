package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	mysqlreplayer "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	mysqlphase "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase"
	mysqlconn "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/conn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

const (
	diffMySQLAddr       = "10.0.0.5:3306"
	diffMySQLServerCaps = uint32(mysql.CLIENT_PROTOCOL_41 | mysql.CLIENT_PLUGIN_AUTH | mysql.CLIENT_SECURE_CONNECTION)
)

func diffTestMySQLHandshakeMock(ts time.Time) *models.Mock {
	greeting := &mysql.HandshakeV10Packet{
		ProtocolVersion: 0x0a,
		ServerVersion:   "8.0.36",
		ConnectionID:    7,
		AuthPluginData:  bytes.Repeat([]byte{0x11}, 20),
		CapabilityFlags: diffMySQLServerCaps,
		CharacterSet:    0x21,
		StatusFlags:     0x02,
		AuthPluginName:  string(mysql.Native),
	}
	clientHS := &mysql.HandshakeResponse41Packet{
		CapabilityFlags: diffMySQLServerCaps,
		MaxPacketSize:   1 << 24,
		CharacterSet:    0x21,
		Username:        "app",
		AuthResponse:    bytes.Repeat([]byte{0xAB}, 20),
		AuthPluginName:  string(mysql.Native),
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    "u-hs-0",
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "config", "connID": "0", "destAddr": diffMySQLAddr},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: mysql.HandshakeResponse41},
					Message: clientHS,
				},
			}},
			MySQLResponses: []mysql.Response{
				{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: mysql.AuthStatusToString(mysql.HandshakeV10)},
						Message: greeting,
					},
				},
				{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 2}, Type: mysql.StatusToString(mysql.OK)},
						Message: &mysql.OKPacket{Header: mysql.OK, StatusFlags: 2},
					},
				},
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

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
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(7 + len(name)), SequenceID: 1}, Type: mysql.StatusToString(mysql.OK)},
					Message: &mysql.OKPacket{Header: mysql.OK, AffectedRows: 1, StatusFlags: 2, Info: name},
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
	respBody := `{"mock":"` + name + `","pad":"` + strings.Repeat("h", pad) + `"}`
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
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(respBody)),
				},
				Body: respBody,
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

type diffMySQLConn struct {
	t    *testing.T
	conn net.Conn
	done chan error
}

func openDiffMySQLConn(t *testing.T, mm *proxyPkg.MockManager) *diffMySQLConn {
	t.Helper()
	client, agentEnd := net.Pipe()
	ctx := models.WithMockMismatchReporter(context.Background(), func(error) {})
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "c1")
	done := make(chan error, 1)
	go func() {
		done <- mysqlreplayer.Replay(ctx, zap.NewNop(), agentEnd, &models.ConditionalDstCfg{Addr: diffMySQLAddr}, mm, models.OutgoingOptions{})
		_ = agentEnd.Close()
	}()
	c := &diffMySQLConn{t: t, conn: client, done: done}
	if err := client.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatalf("mysql deadline: %v", err)
	}
	greeting := c.readPacket()
	if len(greeting) == 0 || greeting[0] != mysql.HandshakeV10 {
		t.Fatalf("mysql greeting byte = %x, want HandshakeV10", greeting)
	}
	hsPayload, err := mysqlconn.EncodeHandshakeResponse41(context.Background(), zap.NewNop(), &mysql.HandshakeResponse41Packet{
		CapabilityFlags: diffMySQLServerCaps,
		MaxPacketSize:   1 << 24,
		CharacterSet:    0x21,
		Username:        "app",
		AuthResponse:    bytes.Repeat([]byte{0xAB}, 20),
		AuthPluginName:  string(mysql.Native),
	})
	if err != nil {
		t.Fatalf("encode handshake: %v", err)
	}
	c.writePacket(1, hsPayload)
	okPkt := c.readPacket()
	if len(okPkt) == 0 || okPkt[0] != mysql.OK {
		t.Fatalf("mysql login reply = %x, want OK", okPkt)
	}
	return c
}

func (c *diffMySQLConn) close() {
	if c == nil {
		return
	}
	_ = c.conn.Close()
	<-c.done
}

func (c *diffMySQLConn) writePacket(seq uint8, payload []byte) {
	c.t.Helper()
	pkt := make([]byte, 4, 4+len(payload))
	binary.LittleEndian.PutUint32(pkt, uint32(len(payload)))
	pkt[3] = seq
	if _, err := c.conn.Write(append(pkt, payload...)); err != nil {
		c.t.Fatalf("mysql writePacket: %v", err)
	}
}

func (c *diffMySQLConn) readPacket() []byte {
	c.t.Helper()
	var hdr [4]byte
	if _, err := io.ReadFull(c.conn, hdr[:]); err != nil {
		c.t.Fatalf("mysql readPacket hdr: %v", err)
	}
	n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
	payload := make([]byte, n)
	if _, err := io.ReadFull(c.conn, payload); err != nil {
		c.t.Fatalf("mysql readPacket body: %v", err)
	}
	return payload
}

func (c *diffMySQLConn) query(sql string) (ok bool, name string, miss bool) {
	c.t.Helper()
	_ = c.conn.SetDeadline(time.Now().Add(30 * time.Second))
	c.writePacket(0, append([]byte{mysql.COM_QUERY}, sql...))
	pkt := c.readPacket()
	if len(pkt) == 0 {
		return false, "", true
	}
	if pkt[0] == mysql.ERR {
		return false, "", true
	}
	if pkt[0] == mysql.OK {
		okPkt, err := mysqlphase.DecodeOk(context.Background(), pkt, diffMySQLServerCaps)
		if err != nil {
			c.t.Fatalf("DecodeOk(%q): %v", sql, err)
		}
		return true, okPkt.Info, false
	}
	return true, fmt.Sprintf("pkt:%x", pkt[0]), false
}

func callDiffHTTP(t *testing.T, mm *proxyPkg.MockManager, method, path, body string) (ok bool, name string) {
	t.Helper()
	client, agentEnd := net.Pipe()
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	h := httpparser.New(zap.NewNop())
	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, agentEnd, &models.ConditionalDstCfg{Addr: "api.internal:80"}, mm, models.OutgoingOptions{})
		_ = agentEnd.Close()
	}()
	_ = client.SetDeadline(time.Now().Add(15 * time.Second))
	var reqBuf bytes.Buffer
	fmt.Fprintf(&reqBuf, "%s %s HTTP/1.1\r\nHost: api.internal\r\nConnection: close\r\n", method, path)
	if body != "" {
		fmt.Fprintf(&reqBuf, "Content-Type: application/json\r\nContent-Length: %d\r\n", len(body))
	}
	reqBuf.WriteString("\r\n")
	reqBuf.WriteString(body)
	if _, err := client.Write(reqBuf.Bytes()); err != nil {
		_ = client.Close()
		<-done
		return false, ""
	}
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		_ = client.Close()
		<-done
		return false, ""
	}
	rawBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = client.Close()
	<-done
	var parsed struct {
		Mock string `json:"mock"`
	}
	if err := json.Unmarshal(rawBody, &parsed); err != nil || parsed.Mock == "" {
		return false, ""
	}
	return true, parsed.Mock
}

type pass2DiffVariant struct {
	name         string
	withRestart  bool
	withFiltered bool
	withWorker   bool
	giantN       int
	exactEmpty   bool
}

func runPass2ReplayDiffArm(t *testing.T, v pass2DiffVariant) ([]string, proxyPkg.UnfilteredWindowStats, int) {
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
	unf = append(unf, diffTestMySQLHandshakeMock(base.Add(500*time.Millisecond)))
	for k := 0; k < 10; k++ {
		for j := 0; j < 16; j++ {
			ts := first.Add(time.Duration(j)*span/16 + time.Duration(k)*7*time.Millisecond)
			unf = append(unf, diffTestMySQLMock(fmt.Sprintf("u-my-%02d-%02d", k, j), fmt.Sprintf("SELECT v FROM rvt WHERE k = %d", k), ts, models.LifetimeSession, 6000))
		}
	}
	giantN := v.giantN
	if giantN <= 0 {
		giantN = 200
	}
	for j := 0; j < giantN; j++ {
		ts := first.Add(time.Duration(j)*span/time.Duration(giantN) + 3*time.Millisecond)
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
	if v.withFiltered {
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

	var rvWins []models.TestWindow
	var rvBg, rvStartup []string
	if v.withWorker {
		for i := 0; i < numTests; i++ {
			s, e := win(i)
			rvWins = append(rvWins, models.TestWindow{TestCase: fmt.Sprintf("tc-%02d", i), Start: s, End: e})
		}
		for j := 0; j < 16; j++ {
			rvBg = append(rvBg, fmt.Sprintf("u-my-09-%02d", j))
		}
		for j := 0; j < 12; j++ {
			rvBg = append(rvBg, fmt.Sprintf("u-http-07-%02d", j))
		}
		rvStartup = []string{"u-boot-my-0", "u-boot-my-1", "u-boot-my-2", "u-boot-http-0", "u-boot-http-1"}
	}

	stageBase := func() {
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: models.BaseTime, BeforeTime: first.Add(span + time.Hour), FirstRecordedTestStart: first,
			UseMappingBased: true, StrictMockWindow: true, AgentOwnsConsumed: true,
			RecordedWindows: rvWins, BackgroundMocks: rvBg, StartupMocks: rvStartup,
		}); err != nil {
			t.Fatalf("BaseTime UpdateMockParams: %v", err)
		}
	}
	stageBase()

	myConn := openDiffMySQLConn(t, p.mm)
	defer myConn.close()

	var lines []string
	rec := func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	sql := func(tag, q string) {
		ok, name, miss := myConn.query(q)
		rec("%s mysql ok=%v name=%s miss=%v", tag, ok, name, miss)
	}
	hget := func(tag, method, path, body string) {
		ok, name := callDiffHTTP(t, p.mm, method, path, body)
		rec("%s http ok=%v name=%s", tag, ok, name)
	}
	dnsq := func(tag, host string) {
		f, u, err := p.mm.GetStatelessMocksWithErr(models.DNS, host)
		if err != nil {
			t.Fatalf("%s GetStatelessMocksWithErr(%s): %v", tag, host, err)
		}
		var fn, un []string
		for _, m := range f {
			fn = append(fn, m.Name)
		}
		for _, m := range u {
			un = append(un, m.Name)
		}
		rec("%s dns filtered=%v unfiltered=%v", tag, fn, un)
	}

	var peakStats proxyPkg.UnfilteredWindowStats
	activeTests := 0
	for i := 0; i < numTests; i++ {
		if v.withRestart && i == 8 {
			stageBase()
		}
		s, e := win(i)
		mapped := i%3 != 2
		var mapping []string
		if mapped {
			if v.withFiltered {
				mapping = []string{fmt.Sprintf("f-sel-%02d", i), fmt.Sprintf("f-upd-%02d", i), fmt.Sprintf("f-http-%02d", i)}
			}
			mapping = append(mapping, fmt.Sprintf("u-my-%02d-%02d", (i*3)%10, i), fmt.Sprintf("u-http-%02d-%02d", (i+5)%8, (i*12)/16))
		}
		if v.withWorker && mapped {
			mapping = append(mapping, rvStartup...)
		}
		exactEmpty := v.exactEmpty && !mapped
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: s, BeforeTime: e, ExactMapping: exactEmpty,
			UseMappingBased: true, MockMapping: mapping, StrictMockWindow: true, AgentOwnsConsumed: true,
		}); err != nil {
			t.Fatalf("test %d UpdateMockParams: %v", i, err)
		}
		if w := p.mm.ActiveUnfilteredWindow(); w != nil {
			activeTests++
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
	return lines, peakStats, activeTests
}

func hashDiffOutcomes(lines []string) string {
	h := sha256.New()
	for _, l := range lines {
		_, _ = io.WriteString(h, l)
		_, _ = io.WriteString(h, "\n")
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// windowOffGoldenSHAs records the exact served-outcome SHA-256 prefixes for
// the window-off baseline for each (KEPLOY_PROVEN, variant) pair so CI detects
// regressions on the window-off path as well as windowed arms.
var windowOffGoldenSHAs = map[string]string{
	"p0/plain":   "10d3f6a8c937cbff",
	"p0/restart": "10d3f6a8c937cbff",
	"p0/filt":    "3df90ed5e1691003",
	"p0/worker":  "10d3f6a8c937cbff",
	"p0/giant":   "d1926f4433069e52",
	"p0/exact":   "b2bfc71267588fac",
	"p0/combo":   "a98cccb2d00fa985",
	"p1/plain":   "69ce0dbe4dcdc568",
	"p1/restart": "69ce0dbe4dcdc568",
	"p1/filt":    "0a9f428fec0b836b",
	"p1/worker":  "69ce0dbe4dcdc568",
	"p1/giant":   "aaa76256d2beda26",
	"p1/exact":   "040230bb9c79083a",
	"p1/combo":   "8f632877a6f3751f",
}

// TestPass2Window_AgentEndToEndDifferential_TinyVsMidVsOff drives
// Agent.UpdateMockParams across 16 interleaved mapped and unmapped Pass-2 tests
// (496 outcomes per run) using real MySQL wire replay, HTTP MockOutgoing, DNS,
// and all 8 pinned kinds across all 7 variants (plain, restart, filt, worker,
// giant >4096, exact, combo) in BOTH KEPLOY_PROVEN modes. Asserts byte-identical
// outcomes across window-off, window-mid (2MiB), and window-tiny (1MiB),
// verifies the window stays engaged across all 16 tests including unmapped
// tests, and verifies window-off matches the window-off goldens.
func TestPass2Window_AgentEndToEndDifferential_TinyVsMidVsOff(t *testing.T) {
	variants := []pass2DiffVariant{
		{name: "plain"},
		{name: "restart", withRestart: true},
		{name: "filt", withFiltered: true},
		{name: "worker", withWorker: true},
		{name: "giant", giantN: 5000},
		{name: "exact", exactEmpty: true},
		{name: "combo", withRestart: true, withFiltered: true, withWorker: true, giantN: 5000, exactEmpty: true},
	}

	printGoldens := os.Getenv("KEPLOY_PRINT_DIFF_GOLDENS") == "1"
	for _, mode := range []string{"", "1"} {
		for _, v := range variants {
			key := fmt.Sprintf("p%s/%s", mode, v.name)
			if mode == "" {
				key = fmt.Sprintf("p0/%s", v.name)
			}
			t.Run(fmt.Sprintf("PROVEN=%s/%s", mode, v.name), func(t *testing.T) {
				t.Setenv(provenswitch.Env, mode)

				// Arm 1: window off (full-pool baseline).
				t.Setenv(proxyPkg.EnvMockWindow, "off")
				t.Setenv(proxyPkg.EnvMockResidentBudget, "")
				offLines, _, offActive := runPass2ReplayDiffArm(t, v)
				if offActive != 0 {
					t.Fatalf("window unexpectedly active on %d tests with KEPLOY_MOCK_WINDOW=off", offActive)
				}
				offSHA := hashDiffOutcomes(offLines)
				if printGoldens {
					t.Logf("GOLDEN %s %s", key, offSHA)
				}
				if wantSHA, ok := windowOffGoldenSHAs[key]; ok && offSHA != wantSHA {
					t.Fatalf("window-off SHA mismatch against window-off golden for %s: got %s, want %s", key, offSHA, wantSHA)
				}

				// Arm 2: mid window (2MiB) — engages on all 16 tests including unmapped.
				t.Setenv(proxyPkg.EnvMockWindow, "")
				t.Setenv(proxyPkg.EnvMockResidentBudget, "2MiB")
				midLines, _, midActive := runPass2ReplayDiffArm(t, v)
				if midActive != 16 {
					t.Fatalf("expected window engaged on all 16 tests under 2MiB budget, got %d", midActive)
				}

				// Arm 3: tiny window (1MiB) — engages on all 16 tests with forced eviction.
				t.Setenv(proxyPkg.EnvMockWindow, "")
				t.Setenv(proxyPkg.EnvMockResidentBudget, "1MiB")
				tinyLines, tinyStats, tinyActive := runPass2ReplayDiffArm(t, v)
				if tinyActive != 16 {
					t.Fatalf("expected window engaged on all 16 tests under 1MiB budget, got %d", tinyActive)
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
				compare("window-mid(2MiB)", midLines)
				compare("window-tiny(1MiB)", tinyLines)
			})
		}
	}
}

// TestPass2Window_GiantMySQLTimestampModeOrder verifies that a giant MySQL
// cohort (>4096) in an unmapped timestamp-mode Pass-2 test serves an off-heap
// filtered-partition mock (half-timed ResTimestampMock=0 at GlobalIdx 4199)
// ahead of earlier unfiltered-partition mocks, matching KEPLOY_MOCK_WINDOW=off
// in both KEPLOY_PROVEN modes.
func TestPass2Window_GiantMySQLTimestampModeOrder(t *testing.T) {
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	const total = 4200
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	first := base.Add(10 * time.Second)
	const q = "SELECT v FROM giant_ts WHERE x = 1"

	runArm := func(t *testing.T, mode, winEnv, budgetEnv string) (bool, string, bool, int) {
		t.Helper()
		t.Setenv(provenswitch.Env, mode)
		t.Setenv(proxyPkg.EnvMockWindow, winEnv)
		t.Setenv(proxyPkg.EnvMockResidentBudget, budgetEnv)

		ctx := context.Background()
		p := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
		t.Cleanup(p.mm.Close)
		cfg := &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}, Test: config.Test{StrictMockWindow: true}}
		a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
		t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })

		unf := make([]*models.Mock, 0, total+1)
		unf = append(unf, diffTestMySQLHandshakeMock(base.Add(500*time.Millisecond)))
		for j := 0; j < total; j++ {
			ts := first.Add(time.Duration(j) * 10 * time.Second)
			name := fmt.Sprintf("gmy-%04d", j)
			mk := diffTestMySQLMock(name, q, ts, models.LifetimeSession, 0)
			if j == total-1 {
				mk.Name = "gmy-4199-untimed"
				mk.Spec.MySQLResponses[0].PacketBundle.Message.(*mysql.OKPacket).Info = mk.Name
				mk.Spec.MySQLResponses[0].Payload = mk.Name
				mk.Spec.ResTimestampMock = time.Time{} // half-timed -> filteredPartition=true
			}
			unf = append(unf, mk)
		}
		streamMocksViaPipe(t, a, 0, len(unf), func(int) *models.Mock { return nil }, func(i int) *models.Mock { return unf[i] })
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: models.BaseTime, BeforeTime: first.Add(14 * time.Hour), FirstRecordedTestStart: first,
			UseMappingBased: true, StrictMockWindow: true, AgentOwnsConsumed: true,
		}); err != nil {
			t.Fatalf("base stage: %v", err)
		}
		// Unmapped timestamp-mode test in the gap [first+3s, first+5s] between
		// j=0 and j=1 so no timed mock is in-window and gmy-4199-untimed is off-heap.
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: first.Add(3 * time.Second), BeforeTime: first.Add(5 * time.Second),
			UseMappingBased: true, MockMapping: nil, StrictMockWindow: true, AgentOwnsConsumed: true,
		}); err != nil {
			t.Fatalf("test stage: %v", err)
		}
		win := p.mm.ActiveUnfilteredWindow()
		winActive := win != nil
		var residentCount int
		if win != nil {
			residentCount = win.Stats().ResidentMocks
		}
		conn := openDiffMySQLConn(t, p.mm)
		defer conn.close()
		ok, name, _ := conn.query(q)
		return ok, name, winActive, residentCount
	}

	for _, mode := range []string{"", "1"} {
		t.Run(fmt.Sprintf("PROVEN=%s", mode), func(t *testing.T) {
			offOK, offName, offWin, _ := runArm(t, mode, "off", "")
			winOK, winName, winActive, winRes := runArm(t, mode, "", "1MiB")
			if offWin {
				t.Fatal("window unexpectedly active with KEPLOY_MOCK_WINDOW=off")
			}
			if !winActive {
				t.Fatal("expected Pass-2 window active under 1MiB budget")
			}
			if winRes <= 100 {
				t.Fatalf("expected non-trivial resident timed mocks in giant MySQL cohort, got ResidentMocks=%d", winRes)
			}
			if !offOK || !winOK || offName != "gmy-4199-untimed" || winName != offName {
				t.Fatalf("giant MySQL timestamp order mismatch: off=(%v,%q) win=(%v,%q)", offOK, offName, winOK, winName)
			}
		})
	}
}
