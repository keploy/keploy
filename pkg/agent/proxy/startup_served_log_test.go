package proxy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func sha256Prefixed(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// partialFailConn wraps a net.Conn and fails Write with failErr after
// accepting exactly maxWrite bytes, simulating a mid-stream client reset.
type partialFailConn struct {
	net.Conn
	mu       sync.Mutex
	maxWrite int
	written  int
	failErr  error
	captured bytes.Buffer
}

func (c *partialFailConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rem := c.maxWrite - c.written
	if rem <= 0 {
		return 0, c.failErr
	}
	if len(p) <= rem {
		n, err := c.Conn.Write(p)
		if n > 0 {
			c.written += n
			c.captured.Write(p[:n])
		}
		return n, err
	}
	n, err := c.Conn.Write(p[:rem])
	if n > 0 {
		c.written += n
		c.captured.Write(p[:n])
	}
	if err != nil {
		return n, err
	}
	return n, c.failErr
}

// readSingleHTTPWireResponse reads one complete HTTP/1 response from r and
// returns the exact raw wire bytes (status line + headers + body).
func readSingleHTTPWireResponse(t *testing.T, r io.Reader) []byte {
	t.Helper()
	br := bufio.NewReader(r)
	var wire bytes.Buffer
	contentLen := -1
	for {
		line, err := br.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read response header line: %v (read so far %q)", err, wire.String())
		}
		wire.Write(line)
		if bytes.Equal(line, []byte("\r\n")) {
			break
		}
		if k, v, ok := strings.Cut(string(line), ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Content-Length") {
			n, perr := strconv.Atoi(strings.TrimSpace(v))
			if perr != nil {
				t.Fatalf("parse Content-Length %q: %v", v, perr)
			}
			contentLen = n
		}
	}
	if contentLen > 0 {
		body := make([]byte, contentLen)
		if _, err := io.ReadFull(br, body); err != nil {
			t.Fatalf("read response body (%d bytes): %v", contentLen, err)
		}
		wire.Write(body)
	}
	return wire.Bytes()
}

// sendHTTPThroughMockOutgoing drives the real HTTP/1 parser against db over a
// net.Pipe and returns the exact raw wire bytes delivered to the client.
func sendHTTPThroughMockOutgoing(t *testing.T, logger *zap.Logger, db integrations.MockMemDb, rawReq string) []byte {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	h := httpint.New(logger)
	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "127.0.0.1:80"}, db, models.OutgoingOptions{})
	}()

	if _, err := io.WriteString(clientConn, rawReq); err != nil {
		t.Fatalf("write request: %v", err)
	}
	wire := readSingleHTTPWireResponse(t, clientConn)
	_ = clientConn.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("MockOutgoing did not exit after client close")
	}
	return wire
}

func TestStartupMockMatchedInfoLog_NonHTTPAndOncePerEpoch(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			core, logs := observer.New(zap.InfoLevel)
			logger := zap.New(core)

			t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
			tTest1 := t0.Add(2 * time.Minute)
			tTest1End := tTest1.Add(10 * time.Second)

			smallH2Body := `{"secret_token":"do-not-log-this-plaintext","v":6}` // < 1 KiB
			largeH2Body := strings.Repeat("A", 2048)                            // >= 1 KiB, resident (no precomputed meta)
			genBody := "PONG\r\n"                                               // < 1 KiB
			startupOnlyBody := strings.Repeat("S", 1500)                        // >= 1 KiB, only served during test-1
			perTestBody := `{"order":"ok"}`

			bootHTTP := &models.Mock{
				Name: "mock-boot-http",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "HTTP_CLIENT", "lifetime": "perTest"},
					ReqTimestampMock: t0.Add(1 * time.Second),
					ResTimestampMock: t0.Add(2 * time.Second),
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: "/v1/boot"},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("H", 2048)},
				},
			}
			bootHTTP.DeriveLifetime()

			bootSmallH2 := &models.Mock{
				Name: "mock-boot-h2-small",
				Kind: models.HTTP2,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "HTTP2_CLIENT", "lifetime": "perTest"},
					ReqTimestampMock: t0.Add(3 * time.Second),
					ResTimestampMock: t0.Add(4 * time.Second),
					HTTP2Req:         &models.HTTP2Req{Method: "GET", URL: "/api/v1/cfg"},
					HTTP2Resp:        &models.HTTP2Resp{StatusCode: 200, Body: smallH2Body},
				},
			}
			bootSmallH2.DeriveLifetime()

			bootLargeH2 := &models.Mock{
				Name: "mock-boot-h2-large",
				Kind: models.HTTP2,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "HTTP2_CLIENT", "lifetime": "perTest"},
					ReqTimestampMock: t0.Add(4 * time.Second),
					ResTimestampMock: t0.Add(5 * time.Second),
					HTTP2Req:         &models.HTTP2Req{Method: "GET", URL: "/api/v1/big"},
					HTTP2Resp:        &models.HTTP2Resp{StatusCode: 200, Body: largeH2Body},
				},
			}
			bootLargeH2.DeriveLifetime()

			bootGeneric := &models.Mock{
				Name: "mock-boot-gen",
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "config"},
					ReqTimestampMock: t0.Add(5 * time.Second),
					ResTimestampMock: t0.Add(6 * time.Second),
					GenericResponses: []models.Payload{
						{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: genBody}}},
					},
				},
			}
			bootGeneric.DeriveLifetime()

			startupSectionOnly := &models.Mock{
				Name: "mock-startup-section-only",
				Kind: models.HTTP2,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "config"},
					ReqTimestampMock: t0.Add(7 * time.Second),
					ResTimestampMock: t0.Add(8 * time.Second),
					HTTP2Req:         &models.HTTP2Req{Method: "GET", URL: "/api/v1/section"},
					HTTP2Resp:        &models.HTTP2Resp{StatusCode: 200, Body: startupOnlyBody},
				},
			}
			startupSectionOnly.DeriveLifetime()
			startupSectionSum := sha256.Sum256([]byte(startupOnlyBody))
			startupSectionOnly.SetResponseDigest(int64(len(startupOnlyBody)), startupSectionSum)

			perTestH2 := &models.Mock{
				Name: "mock-test1-h2",
				Kind: models.HTTP2,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "HTTP2_CLIENT", "lifetime": "perTest"},
					ReqTimestampMock: tTest1.Add(1 * time.Second),
					ResTimestampMock: tTest1.Add(2 * time.Second),
					HTTP2Req:         &models.HTTP2Req{Method: "GET", URL: "/v1/orders"},
					HTTP2Resp:        &models.HTTP2Resp{StatusCode: 200, Body: perTestBody},
				},
			}
			perTestH2.DeriveLifetime()

			mm := NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SeedStartupCutoff(tTest1)
			mm.SetMocksWithWindow(
				[]*models.Mock{bootHTTP, bootSmallH2, bootLargeH2},
				[]*models.Mock{bootGeneric},
				models.BaseTime,
				tTest1.Add(time.Hour),
			)
			if proven == "1" {
				mm.ServeExactPool("boot", []string{bootHTTP.Name, bootSmallH2.Name, bootLargeH2.Name, bootGeneric.Name})
			}

			// 1. HTTP/1 consume must NOT emit "startup mock matched" (it logs at wire write completion via StartupServeTracker).
			if !mm.MarkMockAsUsed(*bootHTTP) {
				t.Fatal("MarkMockAsUsed(bootHTTP) returned false")
			}
			if got := logs.FilterMessage("startup mock matched").All(); len(got) != 0 {
				t.Fatalf("HTTP/1 consume emitted %d 'startup mock matched' logs, want 0: %+v", len(got), got)
			}

			// 2. Non-HTTP boot serves: small (< 1 KiB) omits digest, large resident emits digest_pending=true (no serve-time SHA).
			if !mm.DeleteFilteredMock(*bootSmallH2) {
				t.Fatal("DeleteFilteredMock(bootSmallH2) returned false")
			}
			if !mm.DeleteFilteredMock(*bootLargeH2) {
				t.Fatal("DeleteFilteredMock(bootLargeH2) returned false")
			}
			// Serve reusable bootGeneric N=5 times in epoch 1 -> MUST emit exactly 1 INFO line (B2).
			curGen := bootGeneric
			for i := 0; i < 5; i++ {
				nextGen := *curGen
				if !mm.UpdateUnFilteredMock(curGen, &nextGen) {
					t.Fatalf("UpdateUnFilteredMock(bootGeneric) iter %d returned false", i)
				}
				curGen = &nextGen
			}

			entries := logs.FilterMessage("startup mock matched").All()
			if len(entries) != 3 {
				t.Fatalf("got %d startup-matched INFO logs during boot (including 5 repeats of bootGeneric), want 3: %+v", len(entries), entries)
			}

			// Check bootSmallH2 (< 1 KiB: no digest, no digest_pending, phase=boot, no plaintext).
			c0 := entries[0].ContextMap()
			if c0["name"] != "mock-boot-h2-small" || c0["kind"] != string(models.HTTP2) || c0["phase"] != "boot" ||
				c0["recorded_body_bytes"] != int64(len(smallH2Body)) {
				t.Fatalf("entry[0] = %+v, unexpected fields", c0)
			}
			if _, hasDigest := c0["recorded_body_digest"]; hasDigest {
				t.Fatalf("entry[0] (< 1 KiB) unexpectedly logged recorded_body_digest: %+v", c0)
			}
			if _, hasPending := c0["digest_pending"]; hasPending {
				t.Fatalf("entry[0] (< 1 KiB) unexpectedly logged digest_pending: %+v", c0)
			}
			for k, v := range c0 {
				if s, ok := v.(string); ok && strings.Contains(s, "do-not-log-this-plaintext") {
					t.Fatalf("field %q leaked plaintext: %q", k, s)
				}
			}

			// Check bootLargeH2 (>= 1 KiB, resident without precomputed meta: digest_pending=true, no serve-time SHA).
			c1 := entries[1].ContextMap()
			if c1["name"] != "mock-boot-h2-large" || c1["kind"] != string(models.HTTP2) || c1["phase"] != "boot" ||
				c1["recorded_body_bytes"] != int64(len(largeH2Body)) || c1["digest_pending"] != true {
				t.Fatalf("entry[1] = %+v, want recorded_body_bytes=%d digest_pending=true", c1, len(largeH2Body))
			}
			if _, hasDigest := c1["recorded_body_digest"]; hasDigest {
				t.Fatalf("entry[1] (resident without precomputed meta) unexpectedly ran serve-time hash: %+v", c1)
			}

			// Check bootGeneric (< 1 KiB, served 5 times -> logged once).
			c2 := entries[2].ContextMap()
			if c2["name"] != "mock-boot-gen" || c2["kind"] != string(models.GENERIC) || c2["phase"] != "boot" ||
				c2["recorded_body_bytes"] != int64(len(genBody)) {
				t.Fatalf("entry[2] = %+v, unexpected fields", c2)
			}
			if _, hasDigest := c2["recorded_body_digest"]; hasDigest {
				t.Fatalf("entry[2] (< 1 KiB) unexpectedly logged recorded_body_digest: %+v", c2)
			}

			// 3. Open test 1 in the SAME staging epoch:
			//    - per-test mock emits 0 INFO lines.
			//    - already-logged bootGeneric emits 0 extra INFO lines (once per staging epoch!).
			//    - unlogged startupSectionOnly (with precomputed meta >= 1 KiB) emits 1 INFO line with phase="startup_section" and exact recorded_body_digest.
			logs.TakeAll()
			mm.SetMocksWithWindowThreeTier(
				[]*models.Mock{perTestH2},
				[]*models.Mock{bootGeneric, startupSectionOnly},
				[]*models.Mock{bootGeneric, startupSectionOnly},
				tTest1,
				tTest1End,
			)
			if proven == "1" {
				mm.OpenExactTest("test-1", []*models.Mock{perTestH2}, nil)
			}
			if !mm.DeleteFilteredMock(*perTestH2) {
				t.Fatal("DeleteFilteredMock(perTestH2) returned false")
			}
			genAfter := *bootGeneric
			if !mm.UpdateUnFilteredMock(bootGeneric, &genAfter) {
				t.Fatal("UpdateUnFilteredMock(bootGeneric during test-1) returned false")
			}
			secCopy := *startupSectionOnly
			if !mm.UpdateUnFilteredMock(startupSectionOnly, &secCopy) {
				t.Fatal("UpdateUnFilteredMock(startupSectionOnly during test-1) returned false")
			}
			gotTest1 := logs.FilterMessage("startup mock matched").All()
			if len(gotTest1) != 1 {
				t.Fatalf("during test-1 expected 1 INFO log (startupSectionOnly only), got %d: %+v", len(gotTest1), gotTest1)
			}
			sc := gotTest1[0].ContextMap()
			if sc["name"] != "mock-startup-section-only" || sc["phase"] != "startup_section" ||
				sc["recorded_body_bytes"] != int64(len(startupOnlyBody)) ||
				sc["recorded_body_digest"] != sha256Prefixed([]byte(startupOnlyBody)) {
				t.Fatalf("unexpected startup_section log: %+v", sc)
			}

			// 4. Reset for next replay set and restage epoch 2 (BaseTime staging) and serve bootGeneric 5 more times -> emits EXACTLY 1 more INFO line (B2).
			logs.TakeAll()
			mm.ResetForReplaySession()
			mm.SeedStartupCutoff(tTest1)
			mm.SetMocksWithWindow(
				nil,
				[]*models.Mock{bootGeneric},
				models.BaseTime,
				tTest1.Add(time.Hour),
			)
			if proven == "1" {
				mm.ServeExactPool("boot-epoch-2", []string{bootGeneric.Name})
			}
			curGen = bootGeneric
			for i := 0; i < 5; i++ {
				nextGen := *curGen
				if !mm.UpdateUnFilteredMock(curGen, &nextGen) {
					t.Fatalf("epoch-2 UpdateUnFilteredMock(bootGeneric) iter %d returned false", i)
				}
				curGen = &nextGen
			}
			gotEpoch2 := logs.FilterMessage("startup mock matched").All()
			if len(gotEpoch2) != 1 {
				t.Fatalf("epoch-2 repeated serve (N=5) emitted %d INFO logs, want 1: %+v", len(gotEpoch2), gotEpoch2)
			}
			if gotEpoch2[0].ContextMap()["name"] != "mock-boot-gen" {
				t.Fatalf("epoch-2 unexpected log: %+v", gotEpoch2[0].ContextMap())
			}
		})
	}
}

func TestStartupMockMatchedInfoLog_SpilledLargeMongoMockAndHydrateRetainsMeta(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)

	disk, err := NewDiskMocks(logger)
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	defer func() { _ = disk.Close() }()

	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	tTest1 := t0.Add(2 * time.Minute)
	bigPayload := strings.Repeat("catalog-item-payload-", 800) // > 16 KiB so Mongo response spills
	mongoMock := &models.Mock{
		Name: "mock-mongo-375",
		Kind: models.Mongo,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"lifetime": "perTest"},
			ReqTimestampMock: t0.Add(10 * time.Second),
			ResTimestampMock: t0.Add(11 * time.Second),
			MongoResponses: []models.MongoResponse{
				{
					Header: &models.MongoHeader{Opcode: 2013},
					Message: &models.MongoOpMessage{
						Sections: []string{fmt.Sprintf(`{"ok":1,"data":%q}`, bigPayload)},
					},
				},
			},
		},
	}
	mongoMock.DeriveLifetime()
	wantBytes, wantSum := models.ResponsePayloadDigest(mongoMock)
	wantDigest := "sha256:" + hex.EncodeToString(wantSum[:])
	if wantBytes < 1024 {
		t.Fatalf("expected >= 1 KiB mongo response, got %d", wantBytes)
	}

	if err := disk.Add(mongoMock); err != nil {
		t.Fatalf("disk.Add: %v", err)
	}
	disk.Finalize()

	loaded, err := disk.LoadBefore(tTest1)
	if err != nil {
		t.Fatalf("disk.LoadBefore: %v", err)
	}
	if len(loaded) != 1 || !loaded[0].HasSpilledResponse() {
		t.Fatalf("expected 1 spilled mongo mock from DiskMocks, got %d (spilled=%v)", len(loaded), len(loaded) == 1 && loaded[0].HasSpilledResponse())
	}

	mm := NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SeedStartupCutoff(tTest1)
	mm.SetMocksWithWindow(loaded, nil, models.BaseTime, tTest1.Add(time.Hour))

	// Consume unhydrated copy -> logs precomputed meta without hydrating.
	if !mm.MarkMockAsUsed(*loaded[0]) {
		t.Fatal("MarkMockAsUsed(spilled mongo) returned false")
	}
	entries := logs.FilterMessage("startup mock matched").All()
	if len(entries) != 1 {
		t.Fatalf("got %d startup-matched INFO logs for spilled mongo mock, want 1", len(entries))
	}
	ctx := entries[0].ContextMap()
	if ctx["name"] != "mock-mongo-375" || ctx["kind"] != string(models.Mongo) || ctx["phase"] != "boot" ||
		ctx["recorded_body_bytes"] != wantBytes || ctx["recorded_body_digest"] != wantDigest {
		t.Fatalf("spilled mongo log mismatch: got %+v, want bytes=%d digest=%s", ctx, wantBytes, wantDigest)
	}

	// Hydrate a copy and verify S2: HydrateResponse preserves precomputed meta,
	// so consuming the hydrated copy in epoch 2 still reports the exact precomputed
	// digest without re-hashing or marshaling on the serve path.
	hydrated := loaded[0].ShallowCopy()
	if err := hydrated.HydrateResponse(); err != nil {
		t.Fatalf("HydrateResponse: %v", err)
	}
	if hydrated.HasSpilledResponse() {
		t.Fatal("expected HasSpilledResponse=false after HydrateResponse")
	}
	if b, sum, ok := hydrated.ResponseDigest(); !ok || b != wantBytes || sum != wantSum {
		t.Fatalf("hydrated copy ResponseDigest() = (%d, %x, %v), want (%d, %x, true)", b, sum, ok, wantBytes, wantSum)
	}
	logs.TakeAll()
	mm.SetMocksWithWindow([]*models.Mock{hydrated}, nil, models.BaseTime, tTest1.Add(time.Hour))
	if !mm.MarkMockAsUsed(*hydrated) {
		t.Fatal("MarkMockAsUsed(hydrated mongo) returned false")
	}
	entries2 := logs.FilterMessage("startup mock matched").All()
	if len(entries2) != 1 {
		t.Fatalf("epoch-2 hydrated mongo emitted %d logs, want 1", len(entries2))
	}
	ctx2 := entries2[0].ContextMap()
	if ctx2["recorded_body_bytes"] != wantBytes || ctx2["recorded_body_digest"] != wantDigest {
		t.Fatalf("hydrated mongo log mismatch: got %+v, want bytes=%d digest=%s", ctx2, wantBytes, wantDigest)
	}
}

func TestDiskMocks_SpilledOffsetsNeverReusedOnRewrite(t *testing.T) {
	disk, err := NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	defer func() { _ = disk.Close() }()

	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	bodyA := strings.Repeat("alpha-payload-", 800) // > 8 KiB
	bodyB := strings.Repeat("bravo-payload-", 900) // > 8 KiB, distinct len + digest

	mk := func(body string) *models.Mock {
		m := &models.Mock{
			Name: "mock-rewrite",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "HTTP_CLIENT", "lifetime": "perTest"},
				ReqTimestampMock: t0.Add(1 * time.Second),
				ResTimestampMock: t0.Add(2 * time.Second),
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "/v1/cfg"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
			},
		}
		m.DeriveLifetime()
		return m
	}

	if err := disk.Add(mk(bodyA)); err != nil {
		t.Fatalf("disk.Add(A): %v", err)
	}
	e1 := disk.byName["mock-rewrite"]
	if e1.respOff < 0 || e1.respMeta == nil {
		t.Fatalf("expected spilled entry with respMeta for A, got %+v", e1)
	}

	if err := disk.Add(mk(bodyB)); err != nil {
		t.Fatalf("disk.Add(B): %v", err)
	}
	e2 := disk.byName["mock-rewrite"]
	if e2.respOff <= e1.respOff || e2.off <= e1.off {
		t.Fatalf("DiskMocks reused offset on rewrite: e1=(off=%d,respOff=%d) e2=(off=%d,respOff=%d)",
			e1.off, e1.respOff, e2.off, e2.respOff)
	}
	if e2.respMeta == nil {
		t.Fatalf("expected respMeta for B, got nil")
	}

	// LoadByNames returns the latest rewrite (B) with B's digest and hydrated body.
	gotBs, err := disk.LoadByNames([]string{"mock-rewrite"})
	if err != nil || len(gotBs) != 1 {
		t.Fatalf("LoadByNames: err=%v len=%d", err, len(gotBs))
	}
	gotB := gotBs[0]
	bSize, bSum, bOK := gotB.ResponseDigest()
	if !bOK || bSize != int64(len(bodyB)) || bSum != sha256.Sum256([]byte(bodyB)) {
		t.Fatalf("LoadByName digest = (%d, %x, %v), want B (%d, %x, true)",
			bSize, bSum, bOK, len(bodyB), sha256.Sum256([]byte(bodyB)))
	}
	if err := gotB.HydrateResponse(); err != nil || gotB.Spec.HTTPResp.Body != bodyB {
		t.Fatalf("LoadByName hydrate mismatch: err=%v len=%d want=%d", err, len(gotB.Spec.HTTPResp.Body), len(bodyB))
	}

	// Reading the earlier append-only entry e1 still yields A's exact digest and body.
	gotA, err := disk.readAt(e1)
	if err != nil {
		t.Fatalf("readAt(e1): %v", err)
	}
	aSize, aSum, aOK := gotA.ResponseDigest()
	if !aOK || aSize != int64(len(bodyA)) || aSum != sha256.Sum256([]byte(bodyA)) {
		t.Fatalf("readAt(e1) digest = (%d, %x, %v), want A (%d, %x, true)",
			aSize, aSum, aOK, len(bodyA), sha256.Sum256([]byte(bodyA)))
	}
	if err := gotA.HydrateResponse(); err != nil || gotA.Spec.HTTPResp.Body != bodyA {
		t.Fatalf("readAt(e1) hydrate mismatch: err=%v", err)
	}
}

func TestStartupWireLog_HTTP1_GzipCompressionAndWireIntegrity(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)

	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	tTest1 := t0.Add(2 * time.Minute)

	// Build a high-entropy JSON body whose gzip-compressed wire form is still
	// > 1 KiB AND significantly smaller/different from the uncompressed body.
	var sb strings.Builder
	sb.WriteString(`{"entries":[`)
	for i := 0; i < 180; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		h := sha256.Sum256([]byte(fmt.Sprintf("item-%d-seed", i)))
		fmt.Fprintf(&sb, `"%x"`, h[:12])
	}
	sb.WriteString(`]}`)
	uncompressedBody := sb.String()

	gzipMock := &models.Mock{
		Name: "mock-boot-gzip",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "HTTP_CLIENT", "lifetime": "perTest"},
			ReqTimestampMock: t0.Add(1 * time.Second),
			ResTimestampMock: t0.Add(2 * time.Second),
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("GET"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://cfg.internal/v1/bootstrap",
				Header:     map[string]string{"Host": "cfg.internal", "Accept-Encoding": "gzip"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header: map[string]string{
					"Content-Type":     "application/json",
					"Content-Encoding": "gzip",
					"Content-Length":   strconv.Itoa(len(uncompressedBody)),
				},
				Body: uncompressedBody,
			},
		},
	}
	gzipMock.DeriveLifetime()

	mm := NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SeedStartupCutoff(tTest1)
	mm.SetMocksWithWindow([]*models.Mock{gzipMock}, nil, models.BaseTime, tTest1.Add(time.Hour))
	if provenswitch.On() {
		mm.ServeExactPool("boot", []string{gzipMock.Name})
	}

	wire := sendHTTPThroughMockOutgoing(t, logger, mm, "GET /v1/bootstrap HTTP/1.1\r\nHost: cfg.internal\r\nAccept-Encoding: gzip\r\n\r\n")

	// Sanity check: client really received valid gzipped wire bytes != uncompressedBody.
	sep := bytes.Index(wire, []byte("\r\n\r\n"))
	if sep < 0 {
		t.Fatalf("invalid HTTP response wire bytes: %q", wire)
	}
	gzr, err := gzip.NewReader(bytes.NewReader(wire[sep+4:]))
	if err != nil {
		t.Fatalf("gzip.NewReader on wire body: %v", err)
	}
	decoded, err := io.ReadAll(gzr)
	_ = gzr.Close()
	if err != nil || string(decoded) != uncompressedBody {
		t.Fatalf("gunzipped body mismatch: err=%v len=%d want=%d", err, len(decoded), len(uncompressedBody))
	}
	if len(wire) == len(uncompressedBody) || len(wire) < 1024 {
		t.Fatalf("expected compressed wire bytes >= 1024 and != uncompressed len: wire=%d raw=%d", len(wire), len(uncompressedBody))
	}

	entries := logs.FilterMessage("startup mock served").All()
	if len(entries) != 1 {
		t.Fatalf("got %d 'startup mock served' INFO logs, want 1: %+v", len(entries), entries)
	}
	c := entries[0].ContextMap()
	if c["name"] != "mock-boot-gzip" || c["kind"] != string(models.HTTP) || c["phase"] != "boot" ||
		c["complete"] != true || c["written_bytes"] != int64(len(wire)) || c["wire_digest"] != sha256Prefixed(wire) {
		t.Fatalf("gzip wire log mismatch:\n got:  %+v\n want: bytes=%d digest=%s (rawBodyDigest=%s)",
			c, len(wire), sha256Prefixed(wire), sha256Prefixed([]byte(uncompressedBody)))
	}
	if c["wire_digest"] == sha256Prefixed([]byte(uncompressedBody)) {
		t.Fatal("wire_digest erroneously matched uncompressed recorded body instead of actual compressed wire bytes")
	}
}

func TestStartupWireLog_HTTP1_CorrelationRewrittenBody(t *testing.T) {
	// Shape-detected correlations run with the proven switch off (see match_correlation_test.go).
	t.Setenv(provenswitch.Env, "0")
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)

	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	tTest1 := t0.Add(2 * time.Minute)
	recUUID := "11111111-2222-4333-8444-555555555555"
	liveUUID := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	pad := strings.Repeat("x", 1200)
	recRespBody := fmt.Sprintf(`{"status":"ok","idempotencyKey":%q,"pad":%q}`, recUUID, pad)

	corrMock := &models.Mock{
		Name: "mock-boot-corr",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "HTTP_CLIENT", "lifetime": "perTest"},
			ReqTimestampMock: t0.Add(1 * time.Second),
			ResTimestampMock: t0.Add(2 * time.Second),
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://api.internal/v1/init",
				Header:     map[string]string{"Host": "api.internal", "Content-Type": "application/json"},
				Body:       fmt.Sprintf(`{"amount":10,"idempotencyKey":%q}`, recUUID),
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": strconv.Itoa(len(recRespBody)),
				},
				Body: recRespBody,
			},
			Correlations: []models.FieldCorrelation{{
				RequestPath:   "body.idempotencyKey",
				ResponsePaths: []string{"body.idempotencyKey"},
				RecordedValue: recUUID,
				ValueClass:    "uuid",
			}},
		},
	}
	corrMock.DeriveLifetime()

	mm := NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SeedStartupCutoff(tTest1)
	mm.SetMocksWithWindow([]*models.Mock{corrMock}, nil, models.BaseTime, tTest1.Add(time.Hour))

	reqBody := fmt.Sprintf(`{"amount":10,"idempotencyKey":%q}`, liveUUID)
	rawReq := fmt.Sprintf("POST /v1/init HTTP/1.1\r\nHost: api.internal\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
		len(reqBody), reqBody)
	wire := sendHTTPThroughMockOutgoing(t, logger, mm, rawReq)
	if !bytes.Contains(wire, []byte(liveUUID)) || bytes.Contains(wire, []byte(recUUID)) {
		t.Fatalf("expected correlation-rewritten response containing %s, got %q", liveUUID, wire)
	}

	entries := logs.FilterMessage("startup mock served").All()
	if len(entries) != 1 {
		t.Fatalf("got %d 'startup mock served' INFO logs, want 1", len(entries))
	}
	c := entries[0].ContextMap()
	if c["name"] != "mock-boot-corr" || c["complete"] != true ||
		c["written_bytes"] != int64(len(wire)) || c["wire_digest"] != sha256Prefixed(wire) {
		t.Fatalf("correlation wire log mismatch: got %+v, want bytes=%d digest=%s", c, len(wire), sha256Prefixed(wire))
	}
	if c["wire_digest"] == sha256Prefixed([]byte(recRespBody)) {
		t.Fatal("wire_digest matched pre-correlation recorded body instead of rendered wire bytes")
	}
}

func TestStartupWireLog_HTTP1_PartialWriteResetLogsCompleteFalse(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)

	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	tTest1 := t0.Add(2 * time.Minute)
	bigBody := strings.Repeat("partial-stream-payload-", 400) // ~9.2 KiB

	m := &models.Mock{
		Name: "mock-boot-reset",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "HTTP_CLIENT", "lifetime": "perTest"},
			ReqTimestampMock: t0.Add(1 * time.Second),
			ResTimestampMock: t0.Add(2 * time.Second),
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("GET"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://cfg.internal/v1/large",
				Header:     map[string]string{"Host": "cfg.internal"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header:     map[string]string{"Content-Type": "text/plain"},
				Body:       bigBody,
			},
		},
	}
	m.DeriveLifetime()

	mm := NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SeedStartupCutoff(tTest1)
	mm.SetMocksWithWindow([]*models.Mock{m}, nil, models.BaseTime, tTest1.Add(time.Hour))
	if provenswitch.On() {
		mm.ServeExactPool("boot", []string{m.Name})
	}

	const cutAt = 2048
	clientConn, serverConn := net.Pipe()
	pfc := &partialFailConn{Conn: serverConn, maxWrite: cutAt, failErr: errors.New("connection reset by peer")}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	h := httpint.New(logger)
	done := make(chan error, 1)
	go func() {
		defer func() { _ = serverConn.Close() }()
		done <- h.MockOutgoing(ctx, pfc, &models.ConditionalDstCfg{Addr: "127.0.0.1:80"}, mm, models.OutgoingOptions{})
	}()

	if _, err := io.WriteString(clientConn, "GET /v1/large HTTP/1.1\r\nHost: cfg.internal\r\n\r\n"); err != nil {
		t.Fatalf("write request: %v", err)
	}
	gotPartial, _ := io.ReadAll(clientConn)
	_ = clientConn.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("MockOutgoing did not return after write error")
	}

	if len(gotPartial) != cutAt {
		t.Fatalf("client read %d partial bytes, want %d", len(gotPartial), cutAt)
	}
	entries := logs.FilterMessage("startup mock served").All()
	if len(entries) != 1 {
		t.Fatalf("got %d 'startup mock served' INFO logs on partial reset, want 1", len(entries))
	}
	c := entries[0].ContextMap()
	if c["name"] != "mock-boot-reset" || c["complete"] != false ||
		c["written_bytes"] != int64(cutAt) || c["wire_digest"] != sha256Prefixed(gotPartial) ||
		c["incomplete_attempts"] != int64(1) {
		t.Fatalf("partial reset log mismatch: got %+v, want complete=false written_bytes=%d wire_digest=%s incomplete_attempts=1",
			c, cutAt, sha256Prefixed(gotPartial))
	}
	if _, hasSuppressed := c["further_incomplete_suppressed"]; hasSuppressed {
		t.Fatalf("first incomplete write unexpectedly set further_incomplete_suppressed: %+v", c)
	}
}

func TestStartupWireLog_HTTP1_SmallBodyOmitsDigestAndOncePerEpochBothModes(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			core, logs := observer.New(zap.InfoLevel)
			logger := zap.New(core)

			t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
			tTest1 := t0.Add(2 * time.Minute)
			tTest1End := tTest1.Add(10 * time.Second)

			smallBoot := &models.Mock{
				Name: "mock-boot-small-token",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "config"},
					ReqTimestampMock: t0.Add(1 * time.Second),
					ResTimestampMock: t0.Add(2 * time.Second),
					HTTPReq: &models.HTTPReq{
						Method:     models.Method("GET"),
						ProtoMajor: 1,
						ProtoMinor: 1,
						URL:        "http://auth.internal/token",
						Header:     map[string]string{"Host": "auth.internal"},
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						ProtoMajor: 1,
						ProtoMinor: 1,
						Header:     map[string]string{"Content-Type": "text/plain", "Content-Length": "15"},
						Body:       "short-otp-token", // total wire response < 1 KiB (N1)
					},
				},
			}
			smallBoot.DeriveLifetime()

			sectionMock := &models.Mock{
				Name: "mock-section-http",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "config"},
					ReqTimestampMock: t0.Add(3 * time.Second),
					ResTimestampMock: t0.Add(4 * time.Second),
					HTTPReq: &models.HTTPReq{
						Method:     models.Method("GET"),
						ProtoMajor: 1,
						ProtoMinor: 1,
						URL:        "http://cfg.internal/section",
						Header:     map[string]string{"Host": "cfg.internal"},
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						ProtoMajor: 1,
						ProtoMinor: 1,
						Header:     map[string]string{"Content-Type": "text/plain", "Content-Length": "1500"},
						Body:       strings.Repeat("Z", 1500),
					},
				},
			}
			sectionMock.DeriveLifetime()

			perTestMock := &models.Mock{
				Name: "mock-per-test-http",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "HTTP_CLIENT", "lifetime": "perTest"},
					ReqTimestampMock: tTest1.Add(1 * time.Second),
					ResTimestampMock: tTest1.Add(2 * time.Second),
					HTTPReq: &models.HTTPReq{
						Method:     models.Method("GET"),
						ProtoMajor: 1,
						ProtoMinor: 1,
						URL:        "http://orders.internal/v1/orders",
						Header:     map[string]string{"Host": "orders.internal"},
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						ProtoMajor: 1,
						ProtoMinor: 1,
						Header:     map[string]string{"Content-Type": "text/plain", "Content-Length": "1500"},
						Body:       strings.Repeat("O", 1500),
					},
				},
			}
			perTestMock.DeriveLifetime()

			mm := NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SeedStartupCutoff(tTest1)
			mm.SetMocksWithWindow(nil, []*models.Mock{smallBoot}, models.BaseTime, tTest1.Add(time.Hour))
			if proven == "1" {
				mm.ServeExactPool("boot", []string{smallBoot.Name})
			}

			// Wrap in scopedMockDb to verify StartupServeTracker forwarding too!
			scoped := &scopedMockDb{MockMemDb: mm}
			var firstWire []byte
			for i := 0; i < 5; i++ {
				db := integrations.MockMemDb(mm)
				if i%2 == 1 {
					db = scoped
				}
				w := sendHTTPThroughMockOutgoing(t, logger, db, "GET /token HTTP/1.1\r\nHost: auth.internal\r\n\r\n")
				if i == 0 {
					firstWire = w
				}
			}
			if len(firstWire) >= 1024 {
				t.Fatalf("expected small wire response < 1024 bytes, got %d", len(firstWire))
			}

			entries := logs.FilterMessage("startup mock served").All()
			if len(entries) != 1 {
				t.Fatalf("epoch-1 N=5 HTTP/1 serves emitted %d INFO logs, want 1: %+v", len(entries), entries)
			}
			c := entries[0].ContextMap()
			if c["name"] != "mock-boot-small-token" || c["phase"] != "boot" ||
				c["written_bytes"] != int64(len(firstWire)) || c["complete"] != true {
				t.Fatalf("small boot HTTP/1 log mismatch: %+v", c)
			}
			if _, hasDigest := c["wire_digest"]; hasDigest {
				t.Fatalf("small (< 1 KiB) HTTP/1 response unexpectedly logged wire_digest: %+v", c)
			}

			// Open test 1: per-test HTTP/1 mock emits 0 INFO lines; explicit startup_section HTTP/1 mock emits 1 with phase="startup_section".
			logs.TakeAll()
			mm.SetMocksWithWindowThreeTier(
				[]*models.Mock{perTestMock},
				[]*models.Mock{smallBoot, sectionMock},
				[]*models.Mock{smallBoot, sectionMock},
				tTest1,
				tTest1End,
			)
			if proven == "1" {
				mm.OpenExactTest("test-1", []*models.Mock{perTestMock}, nil)
			}
			_ = sendHTTPThroughMockOutgoing(t, logger, mm, "GET /v1/orders HTTP/1.1\r\nHost: orders.internal\r\n\r\n")
			sectionWire := sendHTTPThroughMockOutgoing(t, logger, scoped, "GET /section HTTP/1.1\r\nHost: cfg.internal\r\n\r\n")

			gotTest1 := logs.FilterMessage("startup mock served").All()
			if len(gotTest1) != 1 {
				t.Fatalf("test-1 expected 1 INFO log (sectionMock only), got %d: %+v", len(gotTest1), gotTest1)
			}
			sc := gotTest1[0].ContextMap()
			if sc["name"] != "mock-section-http" || sc["phase"] != "startup_section" ||
				sc["written_bytes"] != int64(len(sectionWire)) || sc["wire_digest"] != sha256Prefixed(sectionWire) || sc["complete"] != true {
				t.Fatalf("startup_section HTTP/1 log mismatch: %+v", sc)
			}

			// Reset for next set and restage epoch 2 -> serving smallBoot again emits 1 more INFO line (total 2 for smallBoot across epochs).
			logs.TakeAll()
			mm.ResetForReplaySession()
			mm.SeedStartupCutoff(tTest1)
			mm.SetMocksWithWindow(nil, []*models.Mock{smallBoot}, models.BaseTime, tTest1.Add(time.Hour))
			if proven == "1" {
				mm.ServeExactPool("boot-2", []string{smallBoot.Name})
			}
			_ = sendHTTPThroughMockOutgoing(t, logger, scoped, "GET /token HTTP/1.1\r\nHost: auth.internal\r\n\r\n")
			_ = sendHTTPThroughMockOutgoing(t, logger, mm, "GET /token HTTP/1.1\r\nHost: auth.internal\r\n\r\n")
			gotEpoch2 := logs.FilterMessage("startup mock served").All()
			if len(gotEpoch2) != 1 {
				t.Fatalf("epoch-2 HTTP/1 serves emitted %d INFO logs, want 1: %+v", len(gotEpoch2), gotEpoch2)
			}
			if gotEpoch2[0].ContextMap()["name"] != "mock-boot-small-token" {
				t.Fatalf("epoch-2 unexpected log: %+v", gotEpoch2[0].ContextMap())
			}
		})
	}
}

func TestStartupMockServedInfoLog_BareManagerAndRefusedConsumeSilent(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)

	m := &models.Mock{
		Name: "mock-bare-h2",
		Kind: models.HTTP2,
		Spec: models.MockSpec{
			Metadata:  map[string]string{"type": "HTTP2_CLIENT", "lifetime": "perTest"},
			HTTP2Resp: &models.HTTP2Resp{StatusCode: 200, Body: "hello"},
		},
	}
	m.DeriveLifetime()

	// Bare MockManager without boot/startup staging must stay silent at INFO.
	mm := NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetFilteredMocks([]*models.Mock{m})
	if !mm.DeleteFilteredMock(*m) {
		t.Fatal("DeleteFilteredMock returned false")
	}
	if got := logs.FilterMessage("startup mock matched").All(); len(got) != 0 {
		t.Fatalf("bare MockManager emitted %d INFO logs, want 0", len(got))
	}
	if _, ok := mm.ClaimStartupWireLog("mock-bare-h2"); ok {
		t.Fatal("bare MockManager ClaimStartupWireLog unexpectedly returned true")
	}

	// Refused consume (deleting an already-deleted mock in boot phase) must NOT log.
	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	mm.SetMocksWithWindow([]*models.Mock{m}, nil, models.BaseTime, t0.Add(time.Hour))
	if !mm.DeleteFilteredMock(*m) {
		t.Fatal("first boot DeleteFilteredMock returned false")
	}
	if mm.DeleteFilteredMock(*m) {
		t.Fatal("second boot DeleteFilteredMock unexpectedly succeeded")
	}
	if got := logs.FilterMessage("startup mock matched").All(); len(got) != 1 {
		t.Fatalf("got %d INFO logs after 1 accepted + 1 refused consume, want 1", len(got))
	}

	// Verify heldScope forwards StartupServeTracker too.
	held, _ := mm.HoldToRound(mm.MarkCallRound())
	if _, ok := held.(integrations.StartupServeTracker); !ok {
		t.Fatal("HoldToRound wrapper does not implement integrations.StartupServeTracker")
	}
}

// sendHTTPThroughPartialFail drives one HTTP/1 serve against db through a
// partialFailConn that cuts the response at cutAt bytes with a reset error,
// returning the partial wire bytes delivered to the client.
func sendHTTPThroughPartialFail(t *testing.T, logger *zap.Logger, db integrations.MockMemDb, rawReq string, cutAt int) []byte {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	pfc := &partialFailConn{Conn: serverConn, maxWrite: cutAt, failErr: errors.New("connection reset by peer")}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	h := httpint.New(logger)
	done := make(chan error, 1)
	go func() {
		defer func() { _ = serverConn.Close() }()
		done <- h.MockOutgoing(ctx, pfc, &models.ConditionalDstCfg{Addr: "127.0.0.1:80"}, db, models.OutgoingOptions{})
	}()

	if _, err := io.WriteString(clientConn, rawReq); err != nil {
		t.Fatalf("write request: %v", err)
	}
	gotPartial, _ := io.ReadAll(clientConn)
	_ = clientConn.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("MockOutgoing did not return after write error")
	}
	if len(gotPartial) != cutAt {
		t.Fatalf("client read %d partial bytes, want %d", len(gotPartial), cutAt)
	}
	return gotPartial
}

func TestStartupWireLog_HTTP1_IncompleteDoesNotBurnEpochSlot(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	tTest1 := t0.Add(2 * time.Minute)
	bigBody := strings.Repeat("retry-boot-config-payload-", 400) // ~10.4 KiB
	const (
		cutAt  = 2048
		rawReq = "GET /v1/config HTTP/1.1\r\nHost: cfg.internal\r\n\r\n"
	)

	newBootMock := func(name string) *models.Mock {
		m := &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "config"},
				ReqTimestampMock: t0.Add(1 * time.Second),
				ResTimestampMock: t0.Add(2 * time.Second),
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("GET"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://cfg.internal/v1/config",
					Header:     map[string]string{"Host": "cfg.internal"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					ProtoMajor: 1,
					ProtoMinor: 1,
					Header: map[string]string{
						"Content-Type":   "text/plain",
						"Content-Length": strconv.Itoa(len(bigBody)),
					},
					Body: bigBody,
				},
			},
		}
		m.DeriveLifetime()
		return m
	}

	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			t.Run("reset_then_good_retry_then_third_silent", func(t *testing.T) {
				core, logs := observer.New(zap.InfoLevel)
				logger := zap.New(core)

				m := newBootMock("mock-boot-retry-once")
				mm := NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SeedStartupCutoff(tTest1)
				mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, tTest1.Add(time.Hour))
				if proven == "1" {
					mm.ServeExactPool("boot", []string{m.Name})
				}

				partialWire := sendHTTPThroughPartialFail(t, logger, mm, rawReq, cutAt)
				fullWire := sendHTTPThroughMockOutgoing(t, logger, mm, rawReq)
				_ = sendHTTPThroughMockOutgoing(t, logger, mm, rawReq)

				entries := logs.FilterMessage("startup mock served").All()
				if len(entries) != 2 {
					t.Fatalf("got %d 'startup mock served' INFO logs, want 2 (1 complete=false + 1 complete=true): %+v", len(entries), entries)
				}
				c0 := entries[0].ContextMap()
				if c0["name"] != m.Name || c0["phase"] != "boot" || c0["complete"] != false ||
					c0["written_bytes"] != int64(cutAt) || c0["wire_digest"] != sha256Prefixed(partialWire) ||
					c0["incomplete_attempts"] != int64(1) {
					t.Fatalf("first (reset) log mismatch: got %+v, want complete=false written_bytes=%d digest=%s incomplete_attempts=1",
						c0, cutAt, sha256Prefixed(partialWire))
				}
				if _, hasSuppressed := c0["further_incomplete_suppressed"]; hasSuppressed {
					t.Fatalf("first (reset) log unexpectedly set further_incomplete_suppressed: %+v", c0)
				}
				c1 := entries[1].ContextMap()
				if c1["name"] != m.Name || c1["phase"] != "boot" || c1["complete"] != true ||
					c1["written_bytes"] != int64(len(fullWire)) || c1["wire_digest"] != sha256Prefixed(fullWire) ||
					c1["incomplete_attempts"] != int64(1) {
					t.Fatalf("second (retry) log mismatch: got %+v, want complete=true written_bytes=%d digest=%s incomplete_attempts=1",
						c1, len(fullWire), sha256Prefixed(fullWire))
				}
			})

			t.Run("five_resets_bounded_to_three_then_good_retry_logs", func(t *testing.T) {
				core, logs := observer.New(zap.InfoLevel)
				logger := zap.New(core)

				m := newBootMock("mock-boot-reset-storm")
				mm := NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SeedStartupCutoff(tTest1)
				mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, tTest1.Add(time.Hour))
				if proven == "1" {
					mm.ServeExactPool("boot", []string{m.Name})
				}

				var partialWire []byte
				for i := 0; i < 5; i++ {
					partialWire = sendHTTPThroughPartialFail(t, logger, mm, rawReq, cutAt)
				}
				if got := logs.FilterMessage("startup mock served").All(); len(got) != 3 {
					t.Fatalf("5 consecutive resets emitted %d INFO logs, want 3 (bounded)", len(got))
				}

				fullWire := sendHTTPThroughMockOutgoing(t, logger, mm, rawReq)
				_ = sendHTTPThroughMockOutgoing(t, logger, mm, rawReq)

				entries := logs.FilterMessage("startup mock served").All()
				if len(entries) != 4 {
					t.Fatalf("got %d total 'startup mock served' INFO logs, want 4 (3 complete=false + 1 complete=true): %+v", len(entries), entries)
				}
				for i := 0; i < 3; i++ {
					c := entries[i].ContextMap()
					if c["name"] != m.Name || c["complete"] != false ||
						c["written_bytes"] != int64(cutAt) || c["wire_digest"] != sha256Prefixed(partialWire) ||
						c["incomplete_attempts"] != int64(i+1) {
						t.Fatalf("incomplete log[%d] mismatch: %+v", i, c)
					}
					if i == 2 {
						if c["further_incomplete_suppressed"] != true {
							t.Fatalf("cap incomplete log[%d] missing further_incomplete_suppressed=true: %+v", i, c)
						}
					} else if _, hasSuppressed := c["further_incomplete_suppressed"]; hasSuppressed {
						t.Fatalf("pre-cap incomplete log[%d] unexpectedly set further_incomplete_suppressed: %+v", i, c)
					}
				}
				cFinal := entries[3].ContextMap()
				if cFinal["name"] != m.Name || cFinal["phase"] != "boot" || cFinal["complete"] != true ||
					cFinal["written_bytes"] != int64(len(fullWire)) || cFinal["wire_digest"] != sha256Prefixed(fullWire) ||
					cFinal["incomplete_attempts"] != int64(5) {
					t.Fatalf("final complete log mismatch: got %+v, want complete=true written_bytes=%d digest=%s incomplete_attempts=5",
						cFinal, len(fullWire), sha256Prefixed(fullWire))
				}
			})
		})
	}

	t.Run("concurrent_unsealed_overlap_and_reset_clears_state", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)

		mm := NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.bootPhase.Store(true)

		phaseA, okA := mm.ClaimStartupWireLog("mock-conc")
		if !okA || phaseA != startupPhaseBoot {
			t.Fatalf("first ClaimStartupWireLog got (%q, %v), want (%q, true)", phaseA, okA, startupPhaseBoot)
		}
		// Second concurrent claim while first write is still in flight must also
		// tee so an overlapping good write is logged if the first resets.
		phaseB, okB := mm.ClaimStartupWireLog("mock-conc")
		if !okB || phaseB != startupPhaseBoot {
			t.Fatalf("concurrent ClaimStartupWireLog got (%q, %v), want (%q, true)", phaseB, okB, startupPhaseBoot)
		}
		// First write fails; second concurrent write succeeds and seals the slot.
		mm.LogStartupWireServed("mock-conc", string(models.HTTP), phaseA, 2048, "sha256:part", false)
		mm.LogStartupWireServed("mock-conc", string(models.HTTP), phaseB, 4096, "sha256:full", true)
		if _, okAfter := mm.ClaimStartupWireLog("mock-conc"); okAfter {
			t.Fatal("ClaimStartupWireLog succeeded after complete=true in same epoch")
		}
		got := logs.FilterMessage("startup mock served").All()
		if len(got) != 2 {
			t.Fatalf("got %d INFO logs, want 2", len(got))
		}
		if got[0].ContextMap()["complete"] != false || got[0].ContextMap()["incomplete_attempts"] != int64(1) {
			t.Fatalf("first log mismatch: %+v", got[0].ContextMap())
		}
		if got[1].ContextMap()["complete"] != true || got[1].ContextMap()["incomplete_attempts"] != int64(1) {
			t.Fatalf("second log mismatch: %+v", got[1].ContextMap())
		}

		// ResetForReplaySession clears completed and incompleteCount so the next
		// epoch starts clean with no stale incomplete_attempts.
		logs.TakeAll()
		mm.ResetForReplaySession()
		mm.bootPhase.Store(true)
		if _, okReset := mm.ClaimStartupWireLog("mock-conc"); !okReset {
			t.Fatal("ClaimStartupWireLog did not succeed after ResetForReplaySession")
		}
		mm.LogStartupWireServed("mock-conc", string(models.HTTP), startupPhaseBoot, 4096, "sha256:full2", true)
		postReset := logs.FilterMessage("startup mock served").All()
		if len(postReset) != 1 {
			t.Fatalf("post-reset got %d INFO logs, want 1", len(postReset))
		}
		if _, hasInc := postReset[0].ContextMap()["incomplete_attempts"]; hasInc {
			t.Fatalf("post-reset clean complete log carried stale incomplete_attempts: %+v", postReset[0].ContextMap())
		}
	})
}

func TestStartupWireLog_StormPastCapReportsFullIncompleteCount(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)

	mm := NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.bootPhase.Store(true)

	const totalResets = 1000
	for i := 0; i < totalResets; i++ {
		ph, ok := mm.ClaimStartupWireLog("mock-storm")
		if !ok || ph != startupPhaseBoot {
			t.Fatalf("reset claim %d got (%q, %v), want (%q, true)", i+1, ph, ok, startupPhaseBoot)
		}
		mm.LogStartupWireServed("mock-storm", string(models.HTTP), ph, 512, "", false)
	}

	// Only the first startupWireIncompleteMax incomplete lines should be emitted.
	preComplete := logs.FilterMessage("startup mock served").All()
	if len(preComplete) != startupWireIncompleteMax {
		t.Fatalf("%d resets emitted %d INFO logs, want %d", totalResets, len(preComplete), startupWireIncompleteMax)
	}

	ph, ok := mm.ClaimStartupWireLog("mock-storm")
	if !ok || ph != startupPhaseBoot {
		t.Fatalf("complete claim after storm got (%q, %v), want (%q, true)", ph, ok, startupPhaseBoot)
	}
	mm.LogStartupWireServed("mock-storm", string(models.HTTP), ph, 4096, "sha256:good", true)

	// Post-seal claim must be refused.
	if _, okAfter := mm.ClaimStartupWireLog("mock-storm"); okAfter {
		t.Fatal("ClaimStartupWireLog succeeded after complete=true")
	}

	all := logs.FilterMessage("startup mock served").All()
	if len(all) != startupWireIncompleteMax+1 {
		t.Fatalf("got %d total INFO logs, want %d", len(all), startupWireIncompleteMax+1)
	}
	for i := 0; i < startupWireIncompleteMax; i++ {
		c := all[i].ContextMap()
		if c["complete"] != false || c["incomplete_attempts"] != int64(i+1) {
			t.Fatalf("incomplete line[%d] mismatch: got %+v, want complete=false incomplete_attempts=%d", i, c, i+1)
		}
		if i == startupWireIncompleteMax-1 {
			if c["further_incomplete_suppressed"] != true {
				t.Fatalf("cap line[%d] missing further_incomplete_suppressed=true: %+v", i, c)
			}
		} else if _, hasSup := c["further_incomplete_suppressed"]; hasSup {
			t.Fatalf("line[%d] before cap unexpectedly set further_incomplete_suppressed: %+v", i, c)
		}
	}
	last := all[len(all)-1].ContextMap()
	if last["complete"] != true || last["incomplete_attempts"] != int64(totalResets) {
		t.Fatalf("complete line mismatch: got %+v, want complete=true incomplete_attempts=%d", last, totalResets)
	}
	if _, hasSup := last["further_incomplete_suppressed"]; hasSup {
		t.Fatalf("complete line unexpectedly set further_incomplete_suppressed: %+v", last)
	}

	// A clean serve with zero prior failures omits incomplete_attempts.
	logs.TakeAll()
	phClean, okClean := mm.ClaimStartupWireLog("mock-clean")
	if !okClean {
		t.Fatal("clean mock claim failed")
	}
	mm.LogStartupWireServed("mock-clean", string(models.HTTP), phClean, 2048, "sha256:clean", true)
	cleanLogs := logs.FilterMessage("startup mock served").All()
	if len(cleanLogs) != 1 {
		t.Fatalf("clean serve emitted %d logs, want 1", len(cleanLogs))
	}
	if _, hasInc := cleanLogs[0].ContextMap()["incomplete_attempts"]; hasInc {
		t.Fatalf("clean serve unexpectedly emitted incomplete_attempts: %+v", cleanLogs[0].ContextMap())
	}
}

func TestStartupWireLog_OverlapFailThenConcurrentSuccess(t *testing.T) {
	t.Run("overlapping_A_fails_B_succeeds_C_D_suppressed", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)

		mm := NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.bootPhase.Store(true)

		const name = "mock-overlap"
		phA, okA := mm.ClaimStartupWireLog(name)
		phB, okB := mm.ClaimStartupWireLog(name)
		phC, okC := mm.ClaimStartupWireLog(name)
		phD, okD := mm.ClaimStartupWireLog(name)
		if !okA || !okB || !okC || !okD {
			t.Fatalf("expected all overlapping unsealed claims to succeed: A=%v B=%v C=%v D=%v", okA, okB, okC, okD)
		}

		// A resets; B completes concurrently and seals; C (complete) and D (fail)
		// finish after B sealed and must emit zero extra lines.
		mm.LogStartupWireServed(name, string(models.HTTP), phA, 512, "", false)
		mm.LogStartupWireServed(name, string(models.HTTP), phB, 2048, "sha256:b", true)
		mm.LogStartupWireServed(name, string(models.HTTP), phC, 2048, "sha256:c", true)
		mm.LogStartupWireServed(name, string(models.HTTP), phD, 128, "", false)

		if _, okAfter := mm.ClaimStartupWireLog(name); okAfter {
			t.Fatal("ClaimStartupWireLog succeeded after concurrent serve sealed epoch")
		}

		all := logs.FilterMessage("startup mock served").All()
		if len(all) != 2 {
			t.Fatalf("got %d logs, want 2 (A incomplete + B complete): %+v", len(all), all)
		}
		c0 := all[0].ContextMap()
		if c0["complete"] != false || c0["written_bytes"] != int64(512) || c0["incomplete_attempts"] != int64(1) {
			t.Fatalf("log[0] mismatch: %+v", c0)
		}
		c1 := all[1].ContextMap()
		if c1["complete"] != true || c1["written_bytes"] != int64(2048) ||
			c1["wire_digest"] != "sha256:b" || c1["incomplete_attempts"] != int64(1) {
			t.Fatalf("log[1] mismatch: %+v", c1)
		}
	})

	t.Run("high_concurrency_mixed_outcomes_single_seal_no_race", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)

		mm := NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.bootPhase.Store(true)

		const name = "mock-race-overlap"
		var wg sync.WaitGroup
		for i := 0; i < 64; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				for j := 0; j < 50; j++ {
					if ph, ok := mm.ClaimStartupWireLog(name); ok {
						mm.LogStartupWireServed(name, string(models.HTTP), ph, 256, "", (i+j)%7 == 0)
					}
				}
			}(i)
		}
		wg.Wait()

		var completeCount, incompleteCount int
		var completeFields map[string]any
		for _, e := range logs.FilterMessage("startup mock served").All() {
			c := e.ContextMap()
			if c["complete"] == true {
				completeCount++
				completeFields = c
			} else {
				incompleteCount++
			}
		}
		if completeCount != 1 || incompleteCount > startupWireIncompleteMax {
			t.Fatalf("got complete=%d incomplete=%d, want complete=1 incomplete<=%d",
				completeCount, incompleteCount, startupWireIncompleteMax)
		}
		if incompleteCount > 0 {
			gotInc, ok := completeFields["incomplete_attempts"].(int64)
			if !ok || gotInc < int64(incompleteCount) {
				t.Fatalf("complete line incomplete_attempts=%v (ok=%v), want >= %d", completeFields["incomplete_attempts"], ok, incompleteCount)
			}
		}
		if _, ok := mm.ClaimStartupWireLog(name); ok {
			t.Fatal("ClaimStartupWireLog succeeded after concurrent completion")
		}
	})
}

func TestStartupMockMatched_ResidentBigBodyNeverHashesOnServe(t *testing.T) {
	// Allocate one 64 MiB resident payload and reuse it across 20 emitting
	// serves for both HTTP/2 and Generic mocks. Without serve-time hashing,
	// 20 emitting serves take <1 ms (<< 100 ms even under -race); hashing
	// 20 x 64 MiB = 1.28 GiB of SHA-256 takes >400 ms (>2 s under -race),
	// killing any hash-on-serve regression deterministically.
	const (
		bodySize = 64 * 1024 * 1024
		serves   = 20
		maxDur   = 100 * time.Millisecond
	)
	bigBody := strings.Repeat("X", bodySize)

	cases := []struct {
		name string
		mock *models.Mock
	}{
		{
			name: "HTTP2",
			mock: &models.Mock{
				Name: "mock-resident-big-http2",
				Kind: models.HTTP2,
				Spec: models.MockSpec{
					HTTP2Resp: &models.HTTP2Resp{
						StatusCode: 200,
						Body:       bigBody,
					},
				},
			},
		},
		{
			name: "Generic",
			mock: &models.Mock{
				Name: "mock-resident-big-generic",
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					GenericResponses: []models.Payload{{
						Origin: models.FromServer,
						Message: []models.OutputBinary{{
							Type: models.String,
							Data: bigBody,
						}},
					}},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.InfoLevel)
			logger := zap.New(core)

			mm := NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.bootPhase.Store(true)

			start := time.Now()
			for i := 0; i < serves; i++ {
				mm.stagingEpoch.Add(1)
				mm.observeServed(tc.mock, nil)
			}
			elapsed := time.Since(start)

			entries := logs.FilterMessage("startup mock matched").All()
			if len(entries) != serves {
				t.Fatalf("got %d 'startup mock matched' INFO logs, want %d", len(entries), serves)
			}
			for i, e := range entries {
				c := e.ContextMap()
				if c["recorded_body_bytes"] != int64(bodySize) || c["digest_pending"] != true {
					t.Fatalf("entry[%d] mismatch: %+v", i, c)
				}
				if _, hasDigest := c["recorded_body_digest"]; hasDigest {
					t.Fatalf("entry[%d] unexpectedly emitted recorded_body_digest on resident mock: %+v", i, c)
				}
			}
			t.Logf("PERF resident 64MiB %s: %d emitting serves in %v (%v/serve)", tc.name, serves, elapsed, elapsed/serves)
			if elapsed > maxDur {
				t.Fatalf("resident 64 MiB %s serve logging took %v for %d serves (> %v): serve path must never hash or copy payload",
					tc.name, elapsed, serves, maxDur)
			}
		})
	}
}

func TestStartupServedLog_RetainStartupClearsBootPhase(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)

	mm := NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)

	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	bootMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "boot-retain-0",
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: models.String, Data: "ok"}},
			}},
			ReqTimestampMock: base.Add(-10 * time.Second),
			ResTimestampMock: base.Add(-9 * time.Second),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
			IsFiltered:      true,
		},
	}

	mm.SeedStartupCutoff(base)
	mm.SetMocksWithWindow([]*models.Mock{bootMock}, nil, models.BaseTime, base.Add(time.Hour))
	if !mm.bootPhase.Load() {
		t.Fatal("initial staging must enter bootPhase")
	}

	if !mm.CanRetainStartup(base, true, nil) {
		t.Fatal("expected CanRetainStartup=true after initial staging with SeedStartupCutoff")
	}
	testMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "per-test-mock-1",
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: models.String, Data: "test-ok"}},
			}},
			ReqTimestampMock: base.Add(time.Second),
			ResTimestampMock: base.Add(2 * time.Second),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
			IsFiltered:      true,
		},
	}
	if err := mm.SetMocksWithWindowRetainingStartup([]*models.Mock{testMock}, nil, base, base.Add(5*time.Second), false); err != nil {
		t.Fatalf("SetMocksWithWindowRetainingStartup: %v", err)
	}

	// Intent 1 (startup retention): bootMock remains staged in m.startup and
	// m.startupNames in place.
	st, _ := mm.GetStartupMocks()
	found := false
	for _, m := range st {
		if m.Name == bootMock.Name {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("startup tier lost %q after SetMocksWithWindowRetainingStartup", bootMock.Name)
	}
	if phase, ok := mm.startupServePhase(bootMock.Name); !ok || phase != startupPhaseSection {
		t.Fatalf("retained boot mock phase=(%q,%v), want (%q,true)", phase, ok, startupPhaseSection)
	}

	// Intent 2 (startup serve logging): retaining startup in place for a per-test
	// window must still clear bootPhase so subsequent per-test mocks are not
	// misclassified as boot-phase startup serves.
	if mm.bootPhase.Load() {
		t.Fatal("bootPhase must be false after SetMocksWithWindowRetainingStartup opens a test window")
	}
	if phase, ok := mm.startupServePhase(testMock.Name); ok {
		t.Fatalf("per-test mock %q misclassified as startup phase=%q", testMock.Name, phase)
	}
	mm.observeServed(testMock, nil)
	if got := logs.FilterMessage("startup mock matched").Len(); got != 0 {
		t.Fatalf("got %d boot-phase 'startup mock matched' logs for per-test mock, want 0", got)
	}
}
