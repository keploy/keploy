package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func sha256Prefixed(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestStartupMockServedInfoLog_BootAndStartupSection(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			core, logs := observer.New(zap.InfoLevel)
			logger := zap.New(core)

			t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
			tTest1 := t0.Add(2 * time.Minute)
			tTest1End := tTest1.Add(10 * time.Second)

			bootBody := `{"secret_token":"do-not-log-this-plaintext","version":12}`
			h2Body := `{"bucket":"cfg","version":6}`
			genBody := "PONG\r\n"
			perTestBody := `{"order":"ok"}`

			bootHTTP := &models.Mock{
				Name: "mock-boot-http",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "HTTP_CLIENT", "lifetime": "perTest"},
					ReqTimestampMock: t0.Add(1 * time.Second),
					ResTimestampMock: t0.Add(2 * time.Second),
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: "/v1/boot"},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: bootBody},
				},
			}
			bootHTTP.DeriveLifetime()

			bootHTTP2 := &models.Mock{
				Name: "mock-boot-h2",
				Kind: models.HTTP2,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "HTTP2_CLIENT", "lifetime": "perTest"},
					ReqTimestampMock: t0.Add(3 * time.Second),
					ResTimestampMock: t0.Add(4 * time.Second),
					HTTP2Req:         &models.HTTP2Req{Method: "GET", URL: "/api/v1/cfg"},
					HTTP2Resp:        &models.HTTP2Resp{StatusCode: 200, Body: h2Body},
				},
			}
			bootHTTP2.DeriveLifetime()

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

			perTestHTTP := &models.Mock{
				Name: "mock-test1-http",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "HTTP_CLIENT", "lifetime": "perTest"},
					ReqTimestampMock: tTest1.Add(1 * time.Second),
					ResTimestampMock: tTest1.Add(2 * time.Second),
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: "/v1/orders"},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: perTestBody},
				},
			}
			perTestHTTP.DeriveLifetime()

			mm := NewMockManager(nil, nil, logger)
			mm.SeedStartupCutoff(tTest1)
			mm.SetMocksWithWindow(
				[]*models.Mock{bootHTTP, bootHTTP2},
				[]*models.Mock{bootGeneric},
				models.BaseTime,
				tTest1.Add(time.Hour),
			)
			if proven == "1" {
				mm.ServeExactPool("boot", []string{bootHTTP.Name, bootHTTP2.Name, bootGeneric.Name})
			}

			// 1. Pre-first-test boot serves across MarkMockAsUsed, DeleteFilteredMock, UpdateUnFilteredMock.
			if !mm.MarkMockAsUsed(*bootHTTP) {
				t.Fatal("MarkMockAsUsed(bootHTTP) returned false")
			}
			if !mm.DeleteFilteredMock(*bootHTTP2) {
				t.Fatal("DeleteFilteredMock(bootHTTP2) returned false")
			}
			genCopy := *bootGeneric
			if !mm.UpdateUnFilteredMock(bootGeneric, &genCopy) {
				t.Fatal("UpdateUnFilteredMock(bootGeneric) returned false")
			}

			entries := logs.FilterMessage("startup mock served").All()
			if len(entries) != 3 {
				t.Fatalf("got %d startup-served INFO logs during boot, want 3: %+v", len(entries), entries)
			}
			wantBoot := []struct {
				name   string
				kind   string
				bytes  int64
				digest string
			}{
				{"mock-boot-http", string(models.HTTP), int64(len(bootBody)), sha256Prefixed([]byte(bootBody))},
				{"mock-boot-h2", string(models.HTTP2), int64(len(h2Body)), sha256Prefixed([]byte(h2Body))},
				{"mock-boot-gen", string(models.GENERIC), int64(len(genBody)), sha256Prefixed([]byte(genBody))},
			}
			for i, w := range wantBoot {
				ctx := entries[i].ContextMap()
				if ctx["name"] != w.name || ctx["kind"] != w.kind || ctx["served_bytes"] != w.bytes || ctx["digest"] != w.digest {
					t.Errorf("entry[%d] = %+v, want %+v", i, ctx, w)
				}
				for k, v := range ctx {
					if s, ok := v.(string); ok && strings.Contains(s, "do-not-log-this-plaintext") {
						t.Fatalf("field %q leaked response body plaintext: %q", k, s)
					}
				}
			}

			// 2. Open test 1 with explicit startup mocks + per-test mock.
			logs.TakeAll()
			mm.SetMocksWithWindowThreeTier(
				[]*models.Mock{perTestHTTP},
				[]*models.Mock{bootGeneric},
				[]*models.Mock{bootHTTP, bootGeneric},
				tTest1,
				tTest1End,
			)
			if proven == "1" {
				mm.OpenExactTest("test-1", []*models.Mock{perTestHTTP}, nil)
			}

			// Serving per-test mock during test 1 must NOT emit a startup-served INFO line.
			if !mm.DeleteFilteredMock(*perTestHTTP) {
				t.Fatal("DeleteFilteredMock(perTestHTTP) returned false")
			}
			if got := logs.FilterMessage("startup mock served").All(); len(got) != 0 {
				t.Fatalf("per-test serve emitted %d startup-served INFO logs, want 0: %+v", len(got), got)
			}

			// Serving a mock in the startup section during test 1 MUST still emit ONE INFO line
			// under both KEPLOY_PROVEN=0 and KEPLOY_PROVEN=1.
			genCopy2 := *bootGeneric
			if !mm.UpdateUnFilteredMock(bootGeneric, &genCopy2) {
				t.Fatal("UpdateUnFilteredMock(bootGeneric during test-1) returned false")
			}
			gotAfter := logs.FilterMessage("startup mock served").All()
			if len(gotAfter) != 1 {
				t.Fatalf("startup-section serve during test-1 emitted %d INFO logs, want 1: %+v", len(gotAfter), gotAfter)
			}
			ctx := gotAfter[0].ContextMap()
			if ctx["name"] != "mock-boot-gen" || ctx["kind"] != string(models.GENERIC) ||
				ctx["served_bytes"] != int64(len(genBody)) || ctx["digest"] != sha256Prefixed([]byte(genBody)) {
				t.Fatalf("unexpected startup-section log during test-1: %+v", ctx)
			}
			if proven == "0" {
				logs.TakeAll()
				if !mm.MarkMockAsUsed(*bootHTTP) {
					t.Fatal("MarkMockAsUsed(bootHTTP during test-1) returned false")
				}
				gotBootHTTP := logs.FilterMessage("startup mock served").All()
				if len(gotBootHTTP) != 1 {
					t.Fatalf("per-test startup-section serve during test-1 emitted %d INFO logs, want 1", len(gotBootHTTP))
				}
				hctx := gotBootHTTP[0].ContextMap()
				if hctx["name"] != "mock-boot-http" || hctx["served_bytes"] != int64(len(bootBody)) || hctx["digest"] != sha256Prefixed([]byte(bootBody)) {
					t.Fatalf("unexpected bootHTTP startup-section log during test-1: %+v", hctx)
				}
			}
		})
	}
}

func TestStartupMockServedInfoLog_SpilledLargeHTTPMock(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)

	disk, err := NewDiskMocks(logger)
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	defer func() { _ = disk.Close() }()

	// Exceed responseSpillMinBytes so DiskMocks spills HTTPResp to disk.
	bigBody := strings.Repeat("{\"widget\":\"ok\"},", 10000) // ~160 KB
	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	tTest1 := t0.Add(2 * time.Minute)
	bigMock := &models.Mock{
		Name: "mock-375",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "HTTP_CLIENT", "lifetime": "perTest"},
			ReqTimestampMock: t0.Add(10 * time.Second),
			ResTimestampMock: t0.Add(11 * time.Second),
			HTTPReq:          &models.HTTPReq{Method: "GET", URL: "/v1/bootstrap/catalog"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: bigBody},
		},
	}
	bigMock.DeriveLifetime()
	if err := disk.Add(bigMock); err != nil {
		t.Fatalf("disk.Add: %v", err)
	}
	disk.Finalize()

	loaded, err := disk.LoadBefore(tTest1)
	if err != nil {
		t.Fatalf("disk.LoadBefore: %v", err)
	}
	if len(loaded) != 1 || !loaded[0].HasSpilledResponse() {
		t.Fatalf("expected 1 spilled mock loaded from DiskMocks, got %d (spilled=%v)", len(loaded), len(loaded) == 1 && loaded[0].HasSpilledResponse())
	}

	mm := NewMockManager(nil, nil, logger)
	mm.SeedStartupCutoff(tTest1)
	mm.SetMocksWithWindow(loaded, nil, models.BaseTime, tTest1.Add(time.Hour))

	// Consume the unhydrated pooled copy (matching http/match.go's claim->updateMock flow).
	if !mm.MarkMockAsUsed(*loaded[0]) {
		t.Fatal("MarkMockAsUsed(spilled) returned false")
	}

	entries := logs.FilterMessage("startup mock served").All()
	if len(entries) != 1 {
		t.Fatalf("got %d startup-served INFO logs for spilled mock, want 1", len(entries))
	}
	ctx := entries[0].ContextMap()
	if ctx["name"] != "mock-375" || ctx["kind"] != string(models.HTTP) ||
		ctx["served_bytes"] != int64(len(bigBody)) || ctx["digest"] != sha256Prefixed([]byte(bigBody)) {
		t.Fatalf("spilled mock log mismatch: got %+v, want bytes=%d digest=%s",
			ctx, len(bigBody), sha256Prefixed([]byte(bigBody)))
	}
}

func TestStartupMockServedInfoLog_BareManagerAndRefusedConsumeSilent(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)

	m := &models.Mock{
		Name: "mock-bare",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "HTTP_CLIENT", "lifetime": "perTest"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "hello"},
		},
	}
	m.DeriveLifetime()

	// Bare MockManager without boot/startup staging must stay silent at INFO.
	mm := NewMockManager(nil, nil, logger)
	mm.SetFilteredMocks([]*models.Mock{m})
	if !mm.DeleteFilteredMock(*m) {
		t.Fatal("DeleteFilteredMock returned false")
	}
	if got := logs.FilterMessage("startup mock served").All(); len(got) != 0 {
		t.Fatalf("bare MockManager emitted %d INFO logs, want 0", len(got))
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
	if got := logs.FilterMessage("startup mock served").All(); len(got) != 1 {
		t.Fatalf("got %d INFO logs after 1 accepted + 1 refused consume, want 1", len(got))
	}
}
