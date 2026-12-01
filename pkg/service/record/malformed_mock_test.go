package record

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// A malformed mock arriving on the recorder's outgoing stream (such as an HTTP
// mock with nil HTTPReq, an HTTP mock with nil HTTPResp, a gRPC mock with nil
// GRPCReq, or a nil mock pointer) must never panic the recorder goroutine. It
// is refused with a counted, visible capture warning (warningCode + count), its
// owning test is revoked rather than recorded with a short mock pool, and valid
// mocks and tests continue recording cleanly across all formats and both modes.
func TestRecorderRefusesMalformedMockWithCountedWarning(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			for _, fmtCase := range []struct {
				name   string
				format yaml.Format
				env    string
			}{
				{name: "yaml", format: yaml.FormatYAML, env: "yaml"},
				{name: "json", format: yaml.FormatJSON, env: "json"},
				{name: "gob", format: yaml.FormatYAML, env: "gob"},
			} {
				t.Run(fmtCase.name, func(t *testing.T) {
					t.Setenv("KEPLOY_MOCK_FORMAT", fmtCase.env)
					keepExitCode(t)

					core, logs := observer.New(zapcore.WarnLevel)
					logger := zap.New(core)
					dir := t.TempDir()
					mdb := mockdb.NewWithFormat(logger, dir, "mocks", fmtCase.format)
					t.Cleanup(func() { _ = mdb.Close() })

					f := &fakeInstr{
						mappings: make(chan models.TestMockMapping, 4),
						incoming: make(chan *models.TestCase, 4),
						outgoing: make(chan *models.Mock, 8),
					}
					tdb := &recTestDB{}
					mapDB := &recMappingDB{}
					tele := &recTelemetry{}
					r := &Recorder{
						logger:          logger,
						testDB:          tdb,
						mockDB:          mdb,
						mappingDb:       mapDB,
						telemetry:       tele,
						instrumentation: &blockingInstr{f},
						testSetConf:     recTestSetConf{},
						hooks:           BaseRecordHooks{},
						config:          &config.Config{},
						frameQuiet:      50 * time.Millisecond,
					}
					ctx, cancel := context.WithCancel(context.Background())
					done := make(chan error, 1)
					go func() { done <- r.Start(ctx) }()

					validBefore := &models.Mock{
						Version: models.GetVersion(),
						Name:    "temp-good-1",
						Kind:    models.HTTP,
						Spec: models.MockSpec{
							Metadata:         map[string]string{"type": "mocks"},
							HTTPReq:          &models.HTTPReq{Method: "GET", ProtoMajor: 1, ProtoMinor: 1, URL: "http://dep/before"},
							HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
							ReqTimestampMock: winAt(1010),
							ResTimestampMock: winAt(1020),
						},
					}
					badHTTPNilReq := &models.Mock{
						Version: models.GetVersion(),
						Name:    "temp-bad-http-req",
						Kind:    models.HTTP,
						Spec: models.MockSpec{
							HTTPResp:         &models.HTTPResp{StatusCode: 200},
							ReqTimestampMock: winAt(2010),
							ResTimestampMock: winAt(2020),
						},
					}
					badGRPCNilReq := &models.Mock{
						Version: models.GetVersion(),
						Name:    "temp-bad-grpc-req",
						Kind:    models.GRPC_EXPORT,
						Spec: models.MockSpec{
							GRPCResp:         &models.GrpcResp{},
							ReqTimestampMock: winAt(2030),
							ResTimestampMock: winAt(2040),
						},
					}
					validAfter := &models.Mock{
						Version: models.GetVersion(),
						Name:    "temp-good-2",
						Kind:    models.HTTP,
						Spec: models.MockSpec{
							Metadata:         map[string]string{"type": "mocks"},
							HTTPReq:          &models.HTTPReq{Method: "GET", ProtoMajor: 1, ProtoMinor: 1, URL: "http://dep/after"},
							HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok-after"},
							ReqTimestampMock: winAt(3010),
							ResTimestampMock: winAt(3020),
						},
					}

					// Send valid mock, three malformed mocks (HTTP nil req, gRPC nil req, nil ptr),
					// and a trailing valid mock, alongside tests mapped to the valid and bad mocks.
					f.outgoing <- validBefore
					f.outgoing <- badHTTPNilReq
					f.outgoing <- badGRPCNilReq
					f.outgoing <- nil
					f.outgoing <- validAfter

					f.incoming <- winTest("test-good-1", 1000, 1100)
					f.incoming <- winTest("test-bad-owner", 2000, 2100)
					f.incoming <- winTest("test-good-2", 3000, 3100)
					f.mappings <- models.TestMockMapping{TestName: "test-good-1", MockIDs: []string{"temp-good-1"}}
					f.mappings <- models.TestMockMapping{TestName: "test-bad-owner", MockIDs: []string{"temp-bad-http-req"}}
					f.mappings <- models.TestMockMapping{TestName: "test-good-2", MockIDs: []string{"temp-good-2"}}

					// Wait for all 3 malformed frames and both healthy test cases to be processed.
					// Note: test-bad-owner may be revoked either before insert (never inserted)
					// or after insert (deleted via DeleteTests), depending on goroutine ordering.
					deadline := time.Now().Add(10 * time.Second)
					for time.Now().Before(deadline) {
						tdb.mu.Lock()
						var sawGood1, sawGood2 bool
						for _, n := range tdb.inserted {
							if n == "test-good-1" {
								sawGood1 = true
							}
							if n == "test-good-2" {
								sawGood2 = true
							}
						}
						tdb.mu.Unlock()
						if r.MalformedMockCount() >= 3 && sawGood1 && sawGood2 {
							break
						}
						time.Sleep(10 * time.Millisecond)
					}
					cancel()
					close(f.incoming)
					close(f.outgoing)
					close(f.mappings)

					select {
					case err := <-done:
						if err != nil {
							t.Fatalf("Recorder.Start returned error: %v", err)
						}
					case <-time.After(15 * time.Second):
						t.Fatal("Recorder.Start did not finish")
					}
					if err := mdb.Close(); err != nil {
						t.Fatalf("mockdb Close: %v", err)
					}

					const wantMalformed = 3
					if got := r.MalformedMockCount(); got != wantMalformed {
						t.Fatalf("MalformedMockCount() = %d, want %d", got, wantMalformed)
					}

					// Owning test of the malformed HTTP mock must not survive in the recorded set
					// (either suppressed before insert or deleted via DeleteTests); valid tests remain.
					tdb.mu.Lock()
					inserted := append([]string(nil), tdb.inserted...)
					deleted := append([]string(nil), tdb.deleted...)
					tdb.mu.Unlock()
					deletedSet := make(map[string]bool, len(deleted))
					for _, n := range deleted {
						deletedSet[n] = true
					}
					var kept []string
					for _, n := range inserted {
						if !deletedSet[n] {
							kept = append(kept, n)
						}
					}
					for _, n := range kept {
						if n == "test-bad-owner" {
							t.Fatalf("test owning malformed mock survived in recorded set: inserted=%v deleted=%v kept=%v", inserted, deleted, kept)
						}
					}
					if len(kept) != 2 {
						t.Fatalf("kept tests = %v (inserted=%v deleted=%v), want the 2 healthy tests", kept, inserted, deleted)
					}

					// Only the 2 valid mocks should be persisted on disk.
					stored, err := mdb.GetUnFilteredMocks(context.Background(), "test-set-0", time.Time{}, time.Time{}, nil, nil)
					if err != nil {
						t.Fatalf("GetUnFilteredMocks: %v", err)
					}
					if len(stored) != 2 {
						t.Fatalf("stored %d mocks on disk, want 2", len(stored))
					}

					// Verify counted capture warning summary log carries warningCode + exact count.
					var sawSummary bool
					for _, entry := range logs.All() {
						fields := entry.ContextMap()
						if fields["warningCode"] != models.CaptureWarningMalformedMock {
							continue
						}
						if c, ok := fields["count"].(int64); ok && c == wantMalformed && entry.Message == "recording refused malformed mocks; the tests that owned them were revoked" {
							sawSummary = true
						}
					}
					if !sawSummary {
						t.Fatalf("missing teardown capture warning summary with warningCode=%q count=%d; logs=%+v",
							models.CaptureWarningMalformedMock, wantMalformed, logs.All())
					}

					// Verify telemetry suite metadata carries the capture warning count.
					tele.mu.Lock()
					metaCount := tele.suite["capture-warning-"+models.CaptureWarningMalformedMock]
					tele.mu.Unlock()
					if metaCount != wantMalformed {
						t.Fatalf("telemetry capture-warning-%s = %v, want %d", models.CaptureWarningMalformedMock, metaCount, wantMalformed)
					}
				})
			}
		})
	}
}

// A malformed mock arriving after context cancellation (during shutdown drain)
// must still be classified as malformed in MalformedMockCount, teardown
// summary logs, and telemetry rather than counted only as a generic shutdown drop.
func TestRecorderCountsMalformedMockArrivingDuringShutdown(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			t.Setenv("KEPLOY_MOCK_FORMAT", "yaml")
			keepExitCode(t)

			core, logs := observer.New(zapcore.WarnLevel)
			logger := zap.New(core)
			dir := t.TempDir()
			mdb := mockdb.NewWithFormat(logger, dir, "mocks", yaml.FormatYAML)
			t.Cleanup(func() { _ = mdb.Close() })

			f := &fakeInstr{
				mappings: make(chan models.TestMockMapping, 4),
				incoming: make(chan *models.TestCase, 4),
				outgoing: make(chan *models.Mock, 8),
			}
			tdb := &recTestDB{}
			mapDB := &recMappingDB{}
			tele := &recTelemetry{}
			r := &Recorder{
				logger:          logger,
				testDB:          tdb,
				mockDB:          mdb,
				mappingDb:       mapDB,
				telemetry:       tele,
				instrumentation: &blockingInstr{f},
				testSetConf:     recTestSetConf{},
				hooks:           BaseRecordHooks{},
				config:          &config.Config{},
				frameQuiet:      100 * time.Millisecond,
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- r.Start(ctx) }()

			// Wait until Start has wired the recording loop by sending a healthy mock + test first.
			f.outgoing <- &models.Mock{
				Version: models.GetVersion(),
				Name:    "temp-good-before-cancel",
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					HTTPReq:          &models.HTTPReq{Method: "GET", ProtoMajor: 1, ProtoMinor: 1, URL: "http://dep/ok"},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
					ReqTimestampMock: winAt(1010),
					ResTimestampMock: winAt(1020),
				},
			}
			f.incoming <- winTest("test-good-before-cancel", 1000, 1100)
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				tdb.mu.Lock()
				n := len(tdb.inserted)
				tdb.mu.Unlock()
				if n >= 1 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}

			// Cancel context so ctx.Err() != nil, then deliver a malformed mock during shutdown drain.
			cancel()
			f.outgoing <- &models.Mock{
				Version: models.GetVersion(),
				Name:    "temp-bad-after-cancel",
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					HTTPResp:         &models.HTTPResp{StatusCode: 200},
					ReqTimestampMock: winAt(2010),
					ResTimestampMock: winAt(2020),
				},
			}
			close(f.incoming)
			close(f.outgoing)
			close(f.mappings)

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Recorder.Start returned error: %v", err)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("Recorder.Start did not finish")
			}

			if got := r.MalformedMockCount(); got != 1 {
				t.Fatalf("MalformedMockCount() after shutdown malformed mock = %d, want 1", got)
			}
			var sawShutdownWarn, sawSummary, sawDroppedSummary bool
			for _, entry := range logs.All() {
				fields := entry.ContextMap()
				if entry.Message == "recording finished with mocks dropped; the tests that owned them were revoked rather than recorded with a short mock pool" {
					dropped, okDropped := fields["mocksDropped"].(int64)
					ofWhich, okOfWhich := fields["ofWhichMalformed"].(int64)
					if okDropped && okOfWhich && dropped == 1 && ofWhich == 1 {
						sawDroppedSummary = true
					}
				}
				if fields["warningCode"] == models.CaptureWarningMalformedMock {
					if c, ok := fields["count"].(int64); ok && c == 1 {
						switch entry.Message {
						case "refusing malformed mock during shutdown; the test that owns it is revoked":
							sawShutdownWarn = true
						case "recording refused malformed mocks; the tests that owned them were revoked":
							sawSummary = true
						}
					}
				}
			}
			if !sawShutdownWarn || !sawSummary || !sawDroppedSummary {
				t.Fatalf("missing shutdown warn (%v), malformed summary (%v), or dropped summary with mocksDropped=1 & ofWhichMalformed=1 (%v); logs=%+v", sawShutdownWarn, sawSummary, sawDroppedSummary, logs.All())
			}
			tele.mu.Lock()
			metaCount := tele.suite["capture-warning-"+models.CaptureWarningMalformedMock]
			droppedMeta := tele.suite["mocks-dropped"]
			tele.mu.Unlock()
			if metaCount != 1 {
				t.Fatalf("telemetry capture-warning-%s = %v, want 1", models.CaptureWarningMalformedMock, metaCount)
			}
			if droppedMeta != 1 {
				t.Fatalf("telemetry mocks-dropped = %v, want 1", droppedMeta)
			}
		})
	}
}
