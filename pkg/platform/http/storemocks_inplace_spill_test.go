package http_test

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
	nethttp "net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	mysqlquery "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/query"
	"go.keploy.io/server/v3/pkg/agent/routes"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/models/postgres"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	agentsvc "go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
)

func buildInPlaceSpillCorpus(totalMocks, avgBody, configRatioPct int) (filtered, unfiltered []*models.Mock, rawBytes int64) {
	base := time.Date(2026, 12, 22, 10, 10, 0, 0, time.UTC)
	// Slice distinct windows from a single 4 MiB pseudo-random buffer so the
	// test client itself keeps fixture RAM tiny (~4 MiB) while gob+zstd still
	// transmits full uncompressible payloads to the agent over HTTP.
	buf := pseudoRandomBody(42, 4<<20)
	for i := 0; i < totalMocks; i++ {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		sz := avgBody
		if i%200 == 0 && i > 0 {
			sz = 1024 * 1024
		}
		off := (i * 137) % (len(buf) - sz)
		payload := buf[off : off+sz]
		rawBytes += int64(sz)
		isConfig := (i % 100) < configRatioPct
		var m *models.Mock
		if i%5 == 0 {
			m = &models.Mock{
				Name: fmt.Sprintf("mock-mongo-%05d", i),
				Kind: models.Mongo,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks"},
					MongoRequests: []models.MongoRequest{
						{
							Header:  &models.MongoHeader{Opcode: 2013},
							Message: &models.MongoOpMessage{Sections: []string{fmt.Sprintf(`{"find":"items","i":%d}`, i)}},
						},
					},
					MongoResponses: []models.MongoResponse{
						{
							Header:  &models.MongoHeader{Opcode: 2013},
							Message: &models.MongoOpMessage{Sections: []string{payload}},
						},
					},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(2 * time.Millisecond),
				},
			}
		} else {
			m = &models.Mock{
				Name: fmt.Sprintf("mock-http-%05d", i),
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks"},
					HTTPReq: &models.HTTPReq{
						Method:     "POST",
						URL:        fmt.Sprintf("http://svc/api/%d", i),
						Header:     map[string]string{"Host": "svc", "X-Mock-Idx": fmt.Sprintf("%d", i)},
						ProtoMajor: 1,
						ProtoMinor: 1,
					},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, ProtoMajor: 1, ProtoMinor: 1, Header: map[string]string{"Content-Type": "application/octet-stream", "Content-Length": fmt.Sprintf("%d", len(payload))}, Body: payload},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(2 * time.Millisecond),
				},
			}
		}
		if isConfig {
			m.Spec.Metadata["type"] = "config"
			unfiltered = append(unfiltered, m)
		} else {
			filtered = append(filtered, m)
		}
	}
	return filtered, unfiltered, rawBytes
}

func readProcMemStatus() string {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return "n/a"
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "VmHWM:") || strings.HasPrefix(line, "VmRSS:") {
			out = append(out, strings.Join(strings.Fields(line), " "))
		}
	}
	if len(out) == 0 {
		return "n/a"
	}
	return strings.Join(out, ", ")
}

func readCgroupMemSummary() string {
	const root = "/sys/fs/cgroup"
	readU64 := func(name string) (uint64, bool) {
		b, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			return 0, false
		}
		v, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
		if err != nil {
			return 0, false
		}
		return v, true
	}
	statBytes, err := os.ReadFile(filepath.Join(root, "memory.stat"))
	if err != nil {
		return "cgroup=n/a"
	}
	var anon, file uint64
	for _, line := range strings.Split(string(statBytes), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		switch f[0] {
		case "anon":
			anon, _ = strconv.ParseUint(f[1], 10, 64)
		case "file":
			file, _ = strconv.ParseUint(f[1], 10, 64)
		}
	}
	parts := []string{
		fmt.Sprintf("anon=%.1fMiB", float64(anon)/(1<<20)),
		fmt.Sprintf("file=%.1fMiB", float64(file)/(1<<20)),
	}
	if cur, ok := readU64("memory.current"); ok {
		parts = append(parts, fmt.Sprintf("cur=%.1fMiB", float64(cur)/(1<<20)))
	}
	if peak, ok := readU64("memory.peak"); ok {
		parts = append(parts, fmt.Sprintf("peak=%.1fMiB", float64(peak)/(1<<20)))
	}
	if maxVal, ok := readU64("memory.max"); ok && maxVal > 0 {
		parts = append(parts, fmt.Sprintf("max=%.1fMiB", float64(maxVal)/(1<<20)))
		if maxVal >= anon {
			parts = append(parts, fmt.Sprintf("anonHeadroom=%.1fMiB", float64(maxVal-anon)/(1<<20)))
		}
	}
	return strings.Join(parts, " ")
}

func measureDirBytes(root string) int64 {
	var total int64
	_ = filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
		if err == nil && info != nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}

func heapAllocMiB() float64 {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return float64(ms.HeapAlloc) / (1 << 20)
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func mockResponseDigest(m *models.Mock) (int, string, error) {
	if m == nil {
		return 0, "", fmt.Errorf("nil mock")
	}
	switch m.Kind {
	case models.HTTP:
		if m.Spec.HTTPResp == nil {
			return 0, "", fmt.Errorf("mock %q missing HTTPResp", m.Name)
		}
		return len(m.Spec.HTTPResp.Body), sha256Hex(m.Spec.HTTPResp.Body), nil
	case models.Mongo:
		if len(m.Spec.MongoResponses) == 0 {
			return 0, "", fmt.Errorf("mock %q missing MongoResponses", m.Name)
		}
		h := sha256.New()
		n := 0
		for _, r := range m.Spec.MongoResponses {
			switch v := r.Message.(type) {
			case *models.MongoOpMessage:
				for _, sec := range v.Sections {
					n += len(sec)
					_, _ = h.Write([]byte(sec))
				}
			case *models.MongoOpReply:
				for _, doc := range v.Documents {
					n += len(doc)
					_, _ = h.Write([]byte(doc))
				}
			}
		}
		return n, hex.EncodeToString(h.Sum(nil)), nil
	case models.HTTP2:
		if m.Spec.HTTP2Resp == nil {
			return 0, "", fmt.Errorf("mock %q missing HTTP2Resp", m.Name)
		}
		h := sha256.New()
		n := len(m.Spec.HTTP2Resp.Body)
		_, _ = h.Write([]byte(m.Spec.HTTP2Resp.Body))
		keys := make([]string, 0, len(m.Spec.HTTP2Resp.Headers))
		for k := range m.Spec.HTTP2Resp.Headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := m.Spec.HTTP2Resp.Headers[k]
			n += len(k) + len(v)
			_, _ = h.Write([]byte(k + ":" + v + "\n"))
		}
		return n, hex.EncodeToString(h.Sum(nil)), nil
	case models.PostgresV2:
		h := sha256.New()
		n := 0
		for _, r := range m.Spec.PostgresResponsesV2 {
			n += len(r.Payload)
			_, _ = h.Write([]byte(r.Payload))
		}
		return n, hex.EncodeToString(h.Sum(nil)), nil
	case models.PostgresV3:
		// Encode PostgresV3 DataRow ('D') + CommandComplete ('C') + CopyOut wire
		// framing so base-vs-head A/B hashes real wire bytes rather than empty structs.
		var wire bytes.Buffer
		if m.Spec.PostgresV3 != nil && m.Spec.PostgresV3.Query != nil {
			q := m.Spec.PostgresV3.Query
			if q.Response != nil {
				for _, row := range q.Response.Rows {
					var rowBody bytes.Buffer
					_ = binary.Write(&rowBody, binary.BigEndian, int16(len(row)))
					for _, cell := range row {
						if cell.Value == nil {
							_ = binary.Write(&rowBody, binary.BigEndian, int32(-1))
							continue
						}
						var cb []byte
						switch v := cell.Value.(type) {
						case string:
							cb = []byte(v)
						case []byte:
							cb = v
						default:
							b, _ := json.Marshal(v)
							cb = b
						}
						_ = binary.Write(&rowBody, binary.BigEndian, int32(len(cb)))
						rowBody.Write(cb)
					}
					wire.WriteByte('D')
					_ = binary.Write(&wire, binary.BigEndian, int32(4+rowBody.Len()))
					wire.Write(rowBody.Bytes())
				}
				if q.Response.CommandComplete != "" {
					wire.WriteByte('C')
					_ = binary.Write(&wire, binary.BigEndian, int32(4+len(q.Response.CommandComplete)+1))
					wire.WriteString(q.Response.CommandComplete)
					wire.WriteByte(0)
				}
				if q.Response.CopyOut != nil {
					for _, chunk := range q.Response.CopyOut.Data {
						wire.WriteByte('d')
						_ = binary.Write(&wire, binary.BigEndian, int32(4+len(chunk)))
						wire.Write(chunk)
					}
				}
			}
			for _, b := range q.BindValues {
				if raw, err := json.Marshal(b.Value); err == nil {
					wire.Write(raw)
				}
			}
			for _, lit := range q.Literals {
				if raw, err := json.Marshal(lit.Value); err == nil {
					wire.Write(raw)
				}
			}
		}
		sum := sha256.Sum256(wire.Bytes())
		return wire.Len(), hex.EncodeToString(sum[:]), nil
	case models.MySQL:
		// Encode real MySQL wire packets (TextResultSet / BinaryProtocolResultSet
		// via mysql/wire codec) so base-vs-head A/B verifies wire bytes, not empty Payload.
		var wire bytes.Buffer
		for _, r := range m.Spec.MySQLResponses {
			switch v := r.Message.(type) {
			case *mysql.TextResultSet:
				if v != nil {
					b, err := mysqlquery.EncodeTextResultSet(context.Background(), zap.NewNop(), v, 0)
					if err != nil {
						return 0, "", err
					}
					wire.Write(b)
				}
			case *mysql.BinaryProtocolResultSet:
				if v != nil {
					b, err := mysqlquery.EncodeBinaryResultSet(context.Background(), zap.NewNop(), v, 0)
					if err != nil {
						return 0, "", err
					}
					wire.Write(b)
				}
			case *mysql.GenericResponse:
				if v != nil {
					wire.Write(v.Data)
				}
			case *mysql.OKPacket:
				if v != nil {
					wire.WriteByte(v.Header)
					wire.WriteString(v.Info)
				}
			case *mysql.ERRPacket:
				if v != nil {
					wire.WriteByte(v.Header)
					wire.WriteString(v.ErrorMessage)
				}
			default:
				if r.Payload != "" {
					wire.WriteString(r.Payload)
				}
			}
		}
		sum := sha256.Sum256(wire.Bytes())
		return wire.Len(), hex.EncodeToString(sum[:]), nil
	case models.GENERIC:
		h := sha256.New()
		n := 0
		for _, r := range m.Spec.GenericResponses {
			for _, msg := range r.Message {
				n += len(msg.Data)
				_, _ = h.Write([]byte(msg.Data))
			}
		}
		return n, hex.EncodeToString(h.Sum(nil)), nil
	case models.GRPC_EXPORT:
		if m.Spec.GRPCResp == nil {
			return 0, sha256Hex(""), nil
		}
		return len(m.Spec.GRPCResp.Body.DecodedData), sha256Hex(m.Spec.GRPCResp.Body.DecodedData), nil
	case models.DNS:
		if m.Spec.DNSResp == nil {
			return 0, sha256Hex(""), nil
		}
		joined := strings.Join(m.Spec.DNSResp.Answers, "|")
		return len(joined), sha256Hex(joined), nil
	default:
		return 0, sha256Hex(m.Name), nil
	}
}

type inPlaceSpillMockManagerProxy struct {
	coreAgent.Proxy
	mm *proxyPkg.MockManager
}

func newInPlaceSpillMockManagerProxy() *inPlaceSpillMockManagerProxy {
	return &inPlaceSpillMockManagerProxy{mm: proxyPkg.NewMockManager(nil, nil, zap.NewNop())}
}

func (p *inPlaceSpillMockManagerProxy) SetMocks(_ context.Context, filtered []*models.Mock, unfiltered []*models.Mock) error {
	p.mm.SetFilteredMocks(filtered)
	p.mm.SetUnFilteredMocks(unfiltered)
	return nil
}

func (p *inPlaceSpillMockManagerProxy) SetMocksWithWindow(_ context.Context, filtered []*models.Mock, unfiltered []*models.Mock, s, e time.Time) error {
	p.mm.SetMocksWithWindow(filtered, unfiltered, s, e)
	return nil
}

func (p *inPlaceSpillMockManagerProxy) SetFilteredMocksWithWindow(_ context.Context, filtered []*models.Mock, s, e time.Time) error {
	if !p.mm.SetFilteredMocksWithWindow(filtered, s, e) {
		return coreAgent.ErrUnfilteredNotRetained
	}
	return nil
}

func serveHTTPWireOverPipe(t *testing.T, mm *proxyPkg.MockManager, method, urlPath, host string, extraHeaders map[string]string) (int, []byte) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	defer func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	}()
	require.NoError(t, clientConn.SetDeadline(time.Now().Add(15*time.Second)))
	require.NoError(t, serverConn.SetDeadline(time.Now().Add(15*time.Second)))

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	h := httpparser.New(zap.NewNop())
	errCh := make(chan error, 1)
	go func() {
		defer func() { _ = serverConn.Close() }()
		errCh <- h.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: host + ":80"}, mm, models.OutgoingOptions{})
	}()

	var reqBuf strings.Builder
	fmt.Fprintf(&reqBuf, "%s %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n", method, urlPath, host)
	for k, v := range extraHeaders {
		fmt.Fprintf(&reqBuf, "%s: %s\r\n", k, v)
	}
	reqBuf.WriteString("\r\n")

	_, err := io.WriteString(clientConn, reqBuf.String())
	require.NoError(t, err)

	resp, err := nethttp.ReadResponse(bufio.NewReader(clientConn), nil)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	_ = clientConn.Close()
	if mockErr := <-errCh; mockErr != nil {
		t.Logf("MockOutgoing exit: %v", mockErr)
	}
	return resp.StatusCode, body
}

func runFullReplayPeak25k(t *testing.T, strictMockWindow bool, label string) {
	t.Helper()
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	if !strictMockWindow {
		t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "0")
	}

	logger := zaptest.NewLogger(t, zaptest.Level(zap.InfoLevel))
	cfg := config.New()
	cfg.Test.StrictMockWindow = strictMockWindow
	px := newInPlaceSpillMockManagerProxy()
	defer px.mm.Close()
	ag := agentsvc.New(logger, nil, px, nil, nil, cfg)
	r := chi.NewRouter()
	routes.DefaultRoutes{}.New(r, ag, zap.NewNop())

	var batchCount atomic.Int64
	var commitNanos atomic.Int64
	var stageDoneHeapMiB float64
	var stageDoneProcMem string
	var stageDoneCgroup string
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, req *nethttp.Request) {
		switch req.URL.Path {
		case "/agent/storemocks/batch":
			batchCount.Add(1)
			r.ServeHTTP(w, req)
		case "/agent/storemocks/commit":
			// Capture Phase A (post-staging, pre-commit) memory snapshot.
			stageDoneHeapMiB = heapAllocMiB()
			stageDoneProcMem = readProcMemStatus()
			stageDoneCgroup = readCgroupMemSummary()
			t0 := time.Now()
			r.ServeHTTP(w, req)
			commitNanos.Add(time.Since(t0).Nanoseconds())
		default:
			r.ServeHTTP(w, req)
		}
	}))
	defer srv.Close()

	beforeHeapMiB := heapAllocMiB()
	peakHeapMiB := beforeHeapMiB

	var rawBytes int64
	var stageElapsed time.Duration
	var storeErr error
	expectedDigest := make(map[string]string, 25620)
	sampleHTTPIdx := make([]int, 0, 8)

	func() {
		filtered, unfiltered, rb := buildInPlaceSpillCorpus(25620, 56*1024, 5)
		rawBytes = rb
		for _, m := range filtered {
			_, dig, err := mockResponseDigest(m)
			require.NoError(t, err)
			expectedDigest[m.Name] = dig
		}
		for _, m := range unfiltered {
			_, dig, err := mockResponseDigest(m)
			require.NoError(t, err)
			expectedDigest[m.Name] = dig
		}
		// Pick HTTP mocks spanning normal (56 KiB) and large (1 MiB) responses.
		sampleHTTPIdx = append(sampleHTTPIdx, 1, 201, 1001, 5001, 12001, 20001)
		client := newClient(t, srv.URL+"/agent")
		t0 := time.Now()
		storeErr = client.StoreMocks(context.Background(), filtered, unfiltered)
		stageElapsed = time.Since(t0)
	}()

	require.NoError(t, storeErr)
	require.Equal(t, 25620, readAgentLoadedMocks(t, srv.URL))

	commitHeapMiB := heapAllocMiB()
	commitProcMem := readProcMemStatus()
	if stageDoneHeapMiB > peakHeapMiB {
		peakHeapMiB = stageDoneHeapMiB
	}
	if commitHeapMiB > peakHeapMiB {
		peakHeapMiB = commitHeapMiB
	}
	tmpDiskPeak := measureDirBytes(tmpDir)

	// Phase C: Full serving + concurrent re-hydration across ALL 25,620 mocks
	// across 26 1-second test windows plus 2nd-pass repeated LifetimeSession serves.
	serveStart := time.Now()
	base := time.Date(2026, 12, 22, 10, 10, 0, 0, time.UTC)
	seenNames := make(map[string]struct{}, 25620)
	var hydratedTotal atomic.Int64
	var corruptions atomic.Int64
	var unspilledLeak atomic.Int64

	hydrateSlice := func(mocks []*models.Mock, recordSeen bool) {
		const workers = 4
		ch := make(chan *models.Mock, 64)
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for m := range ch {
					wasSpilled := m.HasSpilledResponse()
					cp := m.ShallowCopy()
					if err := cp.HydrateResponse(); err != nil {
						corruptions.Add(1)
						continue
					}
					_, gotDig, err := mockResponseDigest(cp)
					if err != nil || gotDig != expectedDigest[m.Name] {
						corruptions.Add(1)
					}
					if wasSpilled && (m.Spec.HTTPResp != nil || len(m.Spec.MongoResponses) != 0) {
						unspilledLeak.Add(1)
					}
					hydratedTotal.Add(1)
				}
			}()
		}
		for _, m := range mocks {
			if recordSeen {
				if _, ok := seenNames[m.Name]; ok {
					continue
				}
				seenNames[m.Name] = struct{}{}
			}
			ch <- m
		}
		close(ch)
		wg.Wait()
	}

	// Drive 26 1-second windows covering all 25,620 mocks (base..base+26s).
	for win := 0; win < 26; win++ {
		wStart := base.Add(time.Duration(win) * time.Second)
		wEnd := wStart.Add(time.Second)
		require.NoError(t, ag.UpdateMockParams(context.Background(), models.MockFilterParams{
			AfterTime:  wStart,
			BeforeTime: wEnd,
		}))
		fMocks, err := px.mm.GetFilteredMocks()
		require.NoError(t, err)
		uMocks, err := px.mm.GetUnFilteredMocks()
		require.NoError(t, err)
		hydrateSlice(fMocks, true)
		if win == 0 {
			hydrateSlice(uMocks, true)
		}
		if curHeap := heapAllocMiB(); curHeap > peakHeapMiB {
			peakHeapMiB = curHeap
		}
		if d := measureDirBytes(tmpDir); d > tmpDiskPeak {
			tmpDiskPeak = d
		}
	}

	// Real HTTP parser wire serving on sampled >8 KiB - 1 MiB mocks.
	require.NoError(t, ag.UpdateMockParams(context.Background(), models.MockFilterParams{
		AfterTime:  base.Add(-time.Second),
		BeforeTime: base.Add(30 * time.Second),
	}))
	for _, idx := range sampleHTTPIdx {
		name := fmt.Sprintf("mock-http-%05d", idx)
		wantDig := expectedDigest[name]
		status, body := serveHTTPWireOverPipe(t, px.mm, "POST", fmt.Sprintf("/api/%d", idx), "svc", map[string]string{
			"X-Mock-Idx": fmt.Sprintf("%d", idx),
		})
		require.Equal(t, 200, status, "wire serve status for %s", name)
		require.Equal(t, wantDig, sha256Hex(string(body)), "wire serve body SHA-256 mismatch for %s", name)
	}

	// 2nd-pass repeated LifetimeSession serves across unfiltered + session mocks.
	uPass2, err := px.mm.GetUnFilteredMocks()
	require.NoError(t, err)
	fPass2, err := px.mm.GetFilteredMocks()
	require.NoError(t, err)
	var sessionMocks []*models.Mock
	sessionMocks = append(sessionMocks, uPass2...)
	for _, m := range fPass2 {
		if m.TestModeInfo.Lifetime == models.LifetimeSession {
			sessionMocks = append(sessionMocks, m)
		}
	}
	hydrateSlice(sessionMocks, false)
	serveElapsed := time.Since(serveStart)

	steadyHeapMiB := heapAllocMiB()
	if steadyHeapMiB > peakHeapMiB {
		peakHeapMiB = steadyHeapMiB
	}
	steadyProcMem := readProcMemStatus()
	steadyCgroup := readCgroupMemSummary()

	retainedDeltaMiB := commitHeapMiB - beforeHeapMiB
	peakDeltaMiB := peakHeapMiB - beforeHeapMiB

	t.Logf("%s FULL-REPLAY RESULT: rawPayloads=%.1f MiB mocks=25620 batches=%d stageElapsed=%v commit=%v serveElapsed=%v uniqueVerified=%d totalHydrated=%d pass2Session=%d corruptions=%d unspilledLeak=%d | heapBefore=%.1fMiB phaseA_stage=%.1fMiB phaseB_commit=%.1fMiB(delta=%.1fMiB) phaseC_steady=%.1fMiB peakAllPhases=%.1fMiB(delta=%.1fMiB) | stageProc=[%s] commitProc=[%s] steadyProc=[%s] | stageCgroup=[%s] steadyCgroup=[%s] tmpDiskPeak=%.1fMiB",
		label, float64(rawBytes)/(1<<20), batchCount.Load(), stageElapsed, time.Duration(commitNanos.Load()),
		serveElapsed, len(seenNames), hydratedTotal.Load(), len(sessionMocks), corruptions.Load(), unspilledLeak.Load(),
		beforeHeapMiB, stageDoneHeapMiB, commitHeapMiB, retainedDeltaMiB, steadyHeapMiB, peakHeapMiB, peakDeltaMiB,
		stageDoneProcMem, commitProcMem, steadyProcMem, stageDoneCgroup, steadyCgroup, float64(tmpDiskPeak)/(1<<20))

	require.Equal(t, int64(0), corruptions.Load(), "every served/hydrated mock must match original SHA-256")
	require.Equal(t, int64(0), unspilledLeak.Load(), "stored mocks must stay unhydrated after serving copies")
	require.Equal(t, 25620, len(seenNames), "all 25,620 mocks must be served and verified across windows")
	require.LessOrEqual(t, retainedDeltaMiB, 250.0,
		"agent retained heap after commit for 1.5 GiB corpus must stay <= 250 MiB")
	require.LessOrEqual(t, peakDeltaMiB, 320.0,
		"agent peak heap across staging+commit+serving+re-hydration must stay bounded")

	if !strictMockWindow {
		// In explicit lax mode, retroactive spill must have spilled ALL spillable
		// mocks (none left unspilled from the initial budget/2 buffer).
		var unspilledHTTP int
		for _, m := range fPass2 {
			if m.Kind == models.HTTP && !m.HasSpilledResponse() {
				unspilledHTTP++
			}
		}
		require.Equal(t, 0, unspilledHTTP,
			"explicit lax mode retroactive spill must leave 0 unspilled >=8 KiB HTTP mocks")
	}

	runtime.KeepAlive(ag)
}

// TestStoreMocks_LaxHTTPFilteredSpillsInPlace_BoundedAgentHeap proves that
// 25,620 HTTP+Mongo mocks (~1.52 GiB) uploaded under default replay settings
// stay bounded across the ENTIRE replay lifecycle: Phase A (staging), Phase B
// (commit), and Phase C (serving + concurrent re-hydration across all 25,620
// mocks + 2nd-pass repeated LifetimeSession serves).
func TestStoreMocks_LaxHTTPFilteredSpillsInPlace_BoundedAgentHeap(t *testing.T) {
	t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", strconv.Itoa(1<<30))
	runFullReplayPeak25k(t, true, "INPLACE_SPILL_STRICT_DEFAULT")
}

// TestStoreMocks_ExplicitLaxRetroactiveSpill_25kCorpus proves that under
// explicit lax mode (StrictMockWindow=false, KEPLOY_STRICT_MOCK_WINDOW=0) on a
// bounded container, lazy DiskMocks creation retroactively spills the initial
// budget/2 HTTP/Mongo mocks so all 25,620 mocks stay bounded across staging,
// commit, and serving.
func TestStoreMocks_ExplicitLaxRetroactiveSpill_25kCorpus(t *testing.T) {
	t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", strconv.Itoa(1<<30))
	runFullReplayPeak25k(t, false, "INPLACE_SPILL_LAX_RETROACTIVE")
}

// TestStoreMocks_HealthyTmpNonSpillableOverBudget_FailsFastWith507 proves
// that even with a healthy writable /tmp, non-spillable resident corpora
// (PostgresV2, PostgresV3, MySQL, Generic, DNS, HTTP2) and large resident
// HTTPReq payloads fail fast with HTTP 507, 0 client retries, and 0 staging
// restarts instead of growing unboundedly in RAM.
func TestStoreMocks_HealthyTmpNonSpillableOverBudget_FailsFastWith507(t *testing.T) {
	base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	blob := strings.Repeat("N", 64*1024)
	const count = 40 // ~2.5 MiB > 2 MiB budget

	cases := []struct {
		name  string
		build func() []*models.Mock
	}{
		{
			name: "PostgresV2",
			build: func() []*models.Mock {
				out := make([]*models.Mock, count)
				for i := range out {
					ts := base.Add(time.Duration(i) * time.Millisecond)
					out[i] = &models.Mock{
						Name: fmt.Sprintf("http507-pg2-%02d", i),
						Kind: models.PostgresV2,
						Spec: models.MockSpec{
							Metadata:            map[string]string{"type": "mocks"},
							PostgresResponsesV2: []postgres.Response{{Payload: blob}},
							ReqTimestampMock:    ts,
							ResTimestampMock:    ts.Add(time.Millisecond),
						},
					}
				}
				return out
			},
		},
		{
			name: "PostgresV3",
			build: func() []*models.Mock {
				out := make([]*models.Mock, count)
				for i := range out {
					ts := base.Add(time.Duration(i) * time.Millisecond)
					out[i] = &models.Mock{
						Name: fmt.Sprintf("http507-pg3-%02d", i),
						Kind: models.PostgresV3,
						Spec: models.MockSpec{
							Metadata: map[string]string{"type": "mocks"},
							PostgresV3: &models.PostgresV3Spec{
								Type: "query",
								Query: &models.PostgresV3QuerySpec{
									SQLNormalized: "SELECT data FROM t",
									Response: &models.PostgresV3Response{
										Rows: []models.PostgresV3Cells{{{Value: blob}}},
									},
								},
							},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
					}
				}
				return out
			},
		},
		{
			name: "PostgresV3_BindsJSONBArray",
			build: func() []*models.Mock {
				out := make([]*models.Mock, count)
				for i := range out {
					ts := base.Add(time.Duration(i) * time.Millisecond)
					out[i] = &models.Mock{
						Name: fmt.Sprintf("http507-pg3bind-%02d", i),
						Kind: models.PostgresV3,
						Spec: models.MockSpec{
							Metadata: map[string]string{"type": "mocks"},
							PostgresV3: &models.PostgresV3Spec{
								Type: "query",
								Query: &models.PostgresV3QuerySpec{
									SQLNormalized: "INSERT INTO docs (meta, tags) VALUES ($1, $2)",
									BindValues: models.PostgresV3Cells{
										{Value: map[string]any{"payload": blob[:32*1024]}},
										{Value: []any{blob[32*1024 : 48*1024]}},
									},
									Literals: models.PostgresV3Cells{
										{Value: blob[48*1024:]},
									},
								},
							},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
					}
				}
				return out
			},
		},
		{
			name: "MySQL_RealTextResultSetRows",
			build: func() []*models.Mock {
				out := make([]*models.Mock, count)
				for i := range out {
					ts := base.Add(time.Duration(i) * time.Millisecond)
					out[i] = &models.Mock{
						Name: fmt.Sprintf("http507-mysql-%02d", i),
						Kind: models.MySQL,
						Spec: models.MockSpec{
							Metadata: map[string]string{"type": "mocks"},
							MySQLResponses: []mysql.Response{{
								PacketBundle: mysql.PacketBundle{
									Message: &mysql.TextResultSet{
										ColumnCount: 1,
										Columns: []*mysql.ColumnDefinition41{
											{Table: "items", Name: "data", Type: byte(mysql.FieldTypeString)},
										},
										Rows: []*mysql.TextRow{{
											Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeString, Name: "data", Value: blob}},
										}},
									},
								},
							}},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
					}
				}
				return out
			},
		},
		{
			name: "Generic",
			build: func() []*models.Mock {
				out := make([]*models.Mock, count)
				for i := range out {
					ts := base.Add(time.Duration(i) * time.Millisecond)
					out[i] = &models.Mock{
						Name: fmt.Sprintf("http507-generic-%02d", i),
						Kind: models.GENERIC,
						Spec: models.MockSpec{
							Metadata: map[string]string{"type": "mocks"},
							GenericResponses: []models.Payload{
								{Message: []models.OutputBinary{{Data: blob}}},
							},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
					}
				}
				return out
			},
		},
		{
			name: "DNS",
			build: func() []*models.Mock {
				out := make([]*models.Mock, count)
				for i := range out {
					ts := base.Add(time.Duration(i) * time.Millisecond)
					out[i] = &models.Mock{
						Name: fmt.Sprintf("http507-dns-%02d", i),
						Kind: models.DNS,
						Spec: models.MockSpec{
							Metadata:         map[string]string{"type": "mocks"},
							DNSReq:           &models.DNSReq{Name: "svc.internal."},
							DNSResp:          &models.DNSResp{Answers: []string{blob}},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
					}
				}
				return out
			},
		},
		{
			name: "HTTP2",
			build: func() []*models.Mock {
				out := make([]*models.Mock, count)
				for i := range out {
					ts := base.Add(time.Duration(i) * time.Millisecond)
					out[i] = &models.Mock{
						Name: fmt.Sprintf("http507-http2-%02d", i),
						Kind: models.HTTP2,
						Spec: models.MockSpec{
							Metadata:         map[string]string{"type": "mocks"},
							HTTP2Req:         &models.HTTP2Req{Method: "GET", URL: "/v2/x", Authority: "svc"},
							HTTP2Resp:        &models.HTTP2Resp{StatusCode: 200, Body: blob},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
					}
				}
				return out
			},
		},
		{
			name: "LargeHTTPReq",
			build: func() []*models.Mock {
				out := make([]*models.Mock, count)
				for i := range out {
					ts := base.Add(time.Duration(i) * time.Millisecond)
					out[i] = &models.Mock{
						Name: fmt.Sprintf("http507-bigreq-%02d", i),
						Kind: models.HTTP,
						Spec: models.MockSpec{
							Metadata:         map[string]string{"type": "mocks"},
							HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://svc/up", Body: blob},
							HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: blob},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
					}
				}
				return out
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "0")
			t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", strconv.Itoa(2<<20))
			t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "2MiB")

			cfg := config.New()
			cfg.Test.StrictMockWindow = false
			ag := agentsvc.New(zap.NewNop(), nil, nil, nil, nil, cfg)
			r := chi.NewRouter()
			routes.DefaultRoutes{}.New(r, ag, zap.NewNop())

			var beginHits, status507Hits atomic.Int32
			srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, req *nethttp.Request) {
				if req.URL.Path == "/agent/storemocks/begin" {
					beginHits.Add(1)
				}
				rw := &statusCaptureWriter{ResponseWriter: w, status: nethttp.StatusOK}
				r.ServeHTTP(rw, req)
				if rw.status == nethttp.StatusInsufficientStorage {
					status507Hits.Add(1)
				}
			}))
			defer srv.Close()

			err := newClient(t, srv.URL+"/agent").StoreMocks(context.Background(), tc.build(), nil)
			require.Error(t, err)
			require.Contains(t, err.Error(), "status 507", "expected HTTP 507 for %s, got: %v", tc.name, err)
			require.Contains(t, err.Error(), "container ceiling", "expected container ceiling in 507 error for %s, got: %v", tc.name, err)
			require.Equal(t, int32(1), beginHits.Load(), "%s: HTTP 507 must not restart staging", tc.name)
			require.Equal(t, int32(1), status507Hits.Load(), "%s: HTTP 507 must not retry batch", tc.name)
		})
	}
}

// TestStoreMocks_UnwritableTmpOverBudget_FailsFastWith507 proves that when
// /tmp cannot hold on-disk spills, StoreMocks fails fast with HTTP 507 once
// resident fallback exceeds the memory budget instead of silently OOM-looping,
// while tiny corpora well below budget still degrade gracefully.
func TestStoreMocks_UnwritableTmpOverBudget_FailsFastWith507(t *testing.T) {
	// Point TMPDIR at a regular file so os.CreateTemp fails with ENOTDIR even
	// when tests run as root (CAP_DAC_OVERRIDE bypasses 0555 dir perms).
	notADir := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(notADir, []byte("file"), 0o644))
	t.Setenv("TMPDIR", notADir)

	t.Run("small corpus under budget still succeeds gracefully", func(t *testing.T) {
		cfg := config.New()
		cfg.Test.StrictMockWindow = true
		ag := agentsvc.New(zap.NewNop(), nil, nil, nil, nil, cfg)
		r := chi.NewRouter()
		routes.DefaultRoutes{}.New(r, ag, zap.NewNop())
		srv := httptest.NewServer(r)
		defer srv.Close()

		filtered, unfiltered, _ := buildInPlaceSpillCorpus(20, 32*1024, 5)
		err := newClient(t, srv.URL+"/agent").StoreMocks(context.Background(), filtered, unfiltered)
		require.NoError(t, err)
		require.Equal(t, 20, readAgentLoadedMocks(t, srv.URL))
	})

	t.Run("large corpus over budget fails fast with HTTP 507 and zero retries", func(t *testing.T) {
		t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", strconv.Itoa(64<<20))
		t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "")
		cfg := config.New()
		cfg.Test.StrictMockWindow = true
		ag := agentsvc.New(zap.NewNop(), nil, nil, nil, nil, cfg)
		r := chi.NewRouter()
		routes.DefaultRoutes{}.New(r, ag, zap.NewNop())

		var beginHits, status507Hits atomic.Int32
		srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, req *nethttp.Request) {
			if req.URL.Path == "/agent/storemocks/begin" {
				beginHits.Add(1)
			}
			rw := &statusCaptureWriter{ResponseWriter: w, status: nethttp.StatusOK}
			r.ServeHTTP(rw, req)
			if rw.status == nethttp.StatusInsufficientStorage {
				status507Hits.Add(1)
			}
		}))
		defer srv.Close()

		filtered, unfiltered, _ := buildInPlaceSpillCorpus(2000, 60*1024, 5)
		err := newClient(t, srv.URL+"/agent").StoreMocks(context.Background(), filtered, unfiltered)
		require.Error(t, err)
		require.True(t, strings.Contains(err.Error(), "status 507"),
			"expected HTTP 507 Insufficient Storage fail-fast error, got: %v", err)
		require.True(t, strings.Contains(err.Error(), "on-disk mock spill failed"),
			"expected spill budget error message, got: %v", err)
		require.Equal(t, int32(1), beginHits.Load(), "HTTP 507 must not trigger staging restarts")
		require.Equal(t, int32(1), status507Hits.Load(), "HTTP 507 must not retry failing batch")
	})

	t.Run("lax mode unwritable tmp at 1.15x budget fails fast with HTTP 507", func(t *testing.T) {
		t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "0")
		t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", strconv.Itoa(1<<20))
		t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "1MiB")

		cfg := config.New()
		cfg.Test.StrictMockWindow = false
		ag := agentsvc.New(zap.NewNop(), nil, nil, nil, nil, cfg)
		r := chi.NewRouter()
		routes.DefaultRoutes{}.New(r, ag, zap.NewNop())

		var status507Hits atomic.Int32
		srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, req *nethttp.Request) {
			rw := &statusCaptureWriter{ResponseWriter: w, status: nethttp.StatusOK}
			r.ServeHTTP(rw, req)
			if rw.status == nethttp.StatusInsufficientStorage {
				status507Hits.Add(1)
			}
		}))
		defer srv.Close()

		base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		body := strings.Repeat("L", 64*1024)
		filtered := make([]*models.Mock, 18) // ~1.15 MiB > 1 MiB budget
		for i := range filtered {
			ts := base.Add(time.Duration(i) * time.Millisecond)
			filtered[i] = &models.Mock{
				Name: fmt.Sprintf("http-lax-115-%02d", i),
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/lax"},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
			}
		}

		err := newClient(t, srv.URL+"/agent").StoreMocks(context.Background(), filtered, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "status 507", "lax mode 1.15x budget must return HTTP 507, got: %v", err)
		require.Equal(t, int32(1), status507Hits.Load(), "HTTP 507 must not retry failing batch")
	})
}

// TestReplayAB_MultiProtocolLargeBodiesAndRealFixtures replays real recorded
// YAML fixtures plus >8 KiB (16 KiB, 64 KiB, 256 KiB) HTTP & Mongo responses,
// PostgresV2, PostgresV3, MySQL, Generic, gRPC, DNS, and repeated
// LifetimeSession serves through the real Agent + StoreMocks + MockManager +
// UpdateMockParams + HTTP parser wire path, emitting canonical per-item digests
// for base-vs-head differential comparison.
func TestReplayAB_MultiProtocolLargeBodiesAndRealFixtures(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())

	// 1. Load real recorded YAML fixtures from the repository via mockdb.
	fixtureSrc := filepath.Join("..", "yaml", "mockdb", "testdata", "no_connfailure_golden", "recorded.yaml")
	fixtureBytes, err := os.ReadFile(fixtureSrc)
	require.NoError(t, err)

	yamlDir := t.TempDir()
	setDir := filepath.Join(yamlDir, "test-set-ab")
	require.NoError(t, os.MkdirAll(setDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(setDir, "mocks.yaml"), fixtureBytes, 0o644))

	ys := mockdb.New(zap.NewNop(), yamlDir, "mocks")
	realSet, err := ys.GetTestSetMocks(context.Background(), "test-set-ab", models.BaseTime, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), nil, nil)
	require.NoError(t, err)
	require.NotEmpty(t, realSet.Filtered, "expected real YAML filtered fixtures")
	require.NotEmpty(t, realSet.Unfiltered, "expected real YAML unfiltered fixtures")

	base := time.Date(2026, 12, 22, 11, 0, 0, 0, time.UTC)
	buf := pseudoRandomBody(99, 512*1024)

	var filtered []*models.Mock
	var unfiltered []*models.Mock
	filtered = append(filtered, realSet.Filtered...)
	unfiltered = append(unfiltered, realSet.Unfiltered...)

	// 2. Add >8 KiB (16 KiB, 64 KiB, 256 KiB) + small (<8 KiB) HTTP mocks
	//    (both filtered/session-promoted and config/unfiltered) + Mongo + DB/RPC kinds.
	httpSizes := []int{512, 16 * 1024, 64 * 1024, 256 * 1024}
	type httpProbe struct {
		name    string
		path    string
		wantDig string
		wantLen int
	}
	var httpProbes []httpProbe
	for i, sz := range httpSizes {
		ts := base.Add(time.Duration(i*10) * time.Millisecond)
		body := buf[i*1024 : i*1024+sz]
		name := fmt.Sprintf("ab-http-filt-%d", sz)
		path := fmt.Sprintf("/ab/filt/%d", sz)
		filtered = append(filtered, &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://absvc" + path, Header: map[string]string{"Host": "absvc"}, ProtoMajor: 1, ProtoMinor: 1},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, ProtoMajor: 1, ProtoMinor: 1, Header: map[string]string{"Content-Type": "text/plain", "Content-Length": fmt.Sprintf("%d", len(body))}, Body: body},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		})
		httpProbes = append(httpProbes, httpProbe{name: name, path: path, wantDig: sha256Hex(body), wantLen: len(body)})

		uName := fmt.Sprintf("ab-http-sess-%d", sz)
		uPath := fmt.Sprintf("/ab/sess/%d", sz)
		uBody := buf[(i+4)*1024 : (i+4)*1024+sz]
		unfiltered = append(unfiltered, &models.Mock{
			Name: uName,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "config"},
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://absvc" + uPath, Header: map[string]string{"Host": "absvc"}, ProtoMajor: 1, ProtoMinor: 1},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, ProtoMajor: 1, ProtoMinor: 1, Header: map[string]string{"Content-Type": "text/plain", "Content-Length": fmt.Sprintf("%d", len(uBody))}, Body: uBody},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		})
		httpProbes = append(httpProbes, httpProbe{name: uName, path: uPath, wantDig: sha256Hex(uBody), wantLen: len(uBody)})
	}

	for i, sz := range []int{16 * 1024, 64 * 1024, 256 * 1024} {
		ts := base.Add(time.Duration(100+i*10) * time.Millisecond)
		sec := buf[(i+8)*1024 : (i+8)*1024+sz]
		filtered = append(filtered, &models.Mock{
			Name: fmt.Sprintf("ab-mongo-%d", sz),
			Kind: models.Mongo,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks"},
				MongoRequests: []models.MongoRequest{
					{Header: &models.MongoHeader{Opcode: 2013}, Message: &models.MongoOpMessage{Sections: []string{fmt.Sprintf(`{"find":"ab","sz":%d}`, sz)}}},
				},
				MongoResponses: []models.MongoResponse{
					{Header: &models.MongoHeader{Opcode: 2013}, Message: &models.MongoOpMessage{Sections: []string{sec}}},
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		})
	}

	// PostgresV2, PostgresV3, MySQL, Generic, gRPC mocks with >8 KiB payloads.
	tsExtra := base.Add(200 * time.Millisecond)
	filtered = append(filtered,
		&models.Mock{
			Name: "ab-pg2-32k",
			Kind: models.PostgresV2,
			Spec: models.MockSpec{
				Metadata:            map[string]string{"type": "mocks"},
				PostgresResponsesV2: []postgres.Response{{Payload: buf[:32*1024]}},
				ReqTimestampMock:    tsExtra,
				ResTimestampMock:    tsExtra.Add(time.Millisecond),
			},
		},
		&models.Mock{
			Name: "ab-pg3-32k",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks"},
				PostgresV3: &models.PostgresV3Spec{
					Type: "query",
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "SELECT ab FROM items WHERE meta = $1",
						BindValues: models.PostgresV3Cells{
							{Value: map[string]any{"k": buf[512 : 512+8*1024]}},
							{Value: []any{"tag-1", "tag-2"}},
						},
						Literals: models.PostgresV3Cells{{Value: "active"}},
						Response: &models.PostgresV3Response{
							RowDescription:  []models.PostgresV3ColumnDescriptor{{Name: "ab", TypeOID: 25}},
							Rows:            []models.PostgresV3Cells{{{Value: buf[1024 : 1024+32*1024]}}},
							CommandComplete: "SELECT 1",
						},
					},
				},
				ReqTimestampMock: tsExtra.Add(2 * time.Millisecond),
				ResTimestampMock: tsExtra.Add(3 * time.Millisecond),
			},
		},
		&models.Mock{
			Name: "ab-mysql-32k",
			Kind: models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks"},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Message: &mysql.TextResultSet{
							ColumnCount: 1,
							Columns: []*mysql.ColumnDefinition41{
								{Header: mysql.Header{SequenceID: 2}, Catalog: "def", Schema: "app", Table: "items", OrgTable: "items", Name: "payload", OrgName: "payload", CharacterSet: 33, ColumnLength: 65535, Type: byte(mysql.FieldTypeString)},
							},
							Rows: []*mysql.TextRow{
								{Header: mysql.Header{SequenceID: 4}, Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeString, Name: "payload", Value: buf[2048 : 2048+16*1024]}}},
								{Header: mysql.Header{SequenceID: 5}, Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeString, Name: "payload", Value: buf[2048+16*1024 : 2048+32*1024]}}},
							},
						},
					},
				}},
				ReqTimestampMock: tsExtra.Add(4 * time.Millisecond),
				ResTimestampMock: tsExtra.Add(5 * time.Millisecond),
			},
		},
		&models.Mock{
			Name: "ab-http2-32k",
			Kind: models.HTTP2,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTP2Req:         &models.HTTP2Req{Method: "GET", URL: "/ab/h2/32k", Scheme: "https", Authority: "absvc"},
				HTTP2Resp:        &models.HTTP2Resp{StatusCode: 200, Headers: map[string]string{"content-type": "application/octet-stream"}, Body: buf[5120 : 5120+32*1024]},
				ReqTimestampMock: tsExtra.Add(5 * time.Millisecond),
				ResTimestampMock: tsExtra.Add(6 * time.Millisecond),
			},
		},
		&models.Mock{
			Name: "ab-generic-32k",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				GenericResponses: []models.Payload{{Message: []models.OutputBinary{{Data: buf[3072 : 3072+32*1024]}}}},
				ReqTimestampMock: tsExtra.Add(6 * time.Millisecond),
				ResTimestampMock: tsExtra.Add(7 * time.Millisecond),
			},
		},
		&models.Mock{
			Name: "ab-grpc-32k",
			Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				GRPCReq:          &models.GrpcReq{Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/ab.Svc/Get"}}},
				GRPCResp:         &models.GrpcResp{Body: models.GrpcLengthPrefixedMessage{DecodedData: buf[4096 : 4096+32*1024]}},
				ReqTimestampMock: tsExtra.Add(8 * time.Millisecond),
				ResTimestampMock: tsExtra.Add(9 * time.Millisecond),
			},
		},
	)

	cfg := config.New()
	cfg.Test.StrictMockWindow = true
	px := newInPlaceSpillMockManagerProxy()
	defer px.mm.Close()
	ag := agentsvc.New(zap.NewNop(), nil, px, nil, nil, cfg)
	r := chi.NewRouter()
	routes.DefaultRoutes{}.New(r, ag, zap.NewNop())
	srv := httptest.NewServer(r)
	defer srv.Close()

	require.NoError(t, newClient(t, srv.URL+"/agent").StoreMocks(context.Background(), filtered, unfiltered))
	require.Equal(t, len(filtered)+len(unfiltered), readAgentLoadedMocks(t, srv.URL))

	require.NoError(t, ag.UpdateMockParams(context.Background(), models.MockFilterParams{
		AfterTime:  models.BaseTime,
		BeforeTime: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
	}))

	var lines []string

	// Real HTTP parser wire replay (pass 1 + pass 2 repeated LifetimeSession serves).
	for pass := 1; pass <= 2; pass++ {
		for _, p := range httpProbes {
			status, body := serveHTTPWireOverPipe(t, px.mm, "GET", p.path, "absvc", nil)
			require.Equal(t, 200, status, "pass %d HTTP wire status for %s", pass, p.name)
			gotDig := sha256Hex(string(body))
			require.Equal(t, p.wantLen, len(body), "pass %d HTTP wire len for %s", pass, p.name)
			require.Equal(t, p.wantDig, gotDig, "pass %d HTTP wire digest for %s", pass, p.name)
			lines = append(lines, fmt.Sprintf("AB_HTTP_WIRE pass=%d name=%s status=%d bytes=%d sha256=%s",
				pass, p.name, status, len(body), gotDig))
		}
	}

	// Real MockManager retrieval + HydrateResponse across BOTH startup band
	// (BaseTime) and per-test window (base-1s..base+1s, plus real YAML window)
	// so every per-test (Mongo/gRPC/PG3) and session/config mock is verified.
	seenAB := make(map[string]struct{})
	collectWindow := func(winLabel string, after, before time.Time) {
		require.NoError(t, ag.UpdateMockParams(context.Background(), models.MockFilterParams{
			AfterTime:  after,
			BeforeTime: before,
		}))
		stagedF, gErr := px.mm.GetFilteredMocks()
		require.NoError(t, gErr)
		stagedU, gErr := px.mm.GetUnFilteredMocks()
		require.NoError(t, gErr)
		allStaged := append(append([]*models.Mock(nil), stagedF...), stagedU...)
		sort.Slice(allStaged, func(i, j int) bool { return allStaged[i].Name < allStaged[j].Name })
		for _, m := range allStaged {
			if _, dup := seenAB[m.Name]; dup {
				continue
			}
			seenAB[m.Name] = struct{}{}
			cp := m.ShallowCopy()
			require.NoError(t, cp.HydrateResponse())
			sz, dig, dErr := mockResponseDigest(cp)
			require.NoError(t, dErr)
			if strings.HasPrefix(m.Name, "ab-") {
				require.Greater(t, sz, 0, "multi-protocol wire A/B item %s (%s) must emit non-zero wire bytes", m.Name, m.Kind)
			}
			lines = append(lines, fmt.Sprintf("AB_ITEM win=%s name=%s kind=%s lifetime=%s bytes=%d sha256=%s",
				winLabel, m.Name, m.Kind, m.TestModeInfo.Lifetime, sz, dig))
		}
	}
	collectWindow("startup", models.BaseTime, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	collectWindow("pertest", base.Add(-time.Second), base.Add(time.Second))
	collectWindow("yamltest", time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	require.Equal(t, len(filtered)+len(unfiltered), len(seenAB),
		"every single mock across real YAML + synthetic multi-protocol corpus must be staged and verified")

	sort.Strings(lines)
	canonical := strings.Join(lines, "\n")
	digest := sha256Hex(canonical)
	for _, l := range lines {
		t.Log(l)
	}
	t.Logf("AB_TOTAL_ITEMS=%d AB_DIGEST=%s", len(lines), digest)
}

type statusCaptureWriter struct {
	nethttp.ResponseWriter
	status int
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}
