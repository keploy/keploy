package replay

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func piiReplayMock(name string, meta map[string]string) *models.Mock {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         meta,
			ReqTimestampMock: t0,
			ResTimestampMock: t0.Add(time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://upstream.test/" + name,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"ok":true}`,
			},
		},
		TestModeInfo: models.TestModeInfo{
			ID:         1,
			IsFiltered: true,
		},
	}
}

func countNotice(warnings []string, want string) int {
	n := 0
	for _, w := range warnings {
		if w == want {
			n++
		}
	}
	return n
}

// TestPIIMaskedRunTestSetReportNoticeOncePerSetAndNotForSecretsOrStartup verifies
// PII-masked fallback's report contract end-to-end through RunTestSet in both
// KEPLOY_PROVEN=0 and KEPLOY_PROVEN=1:
//   - Multiple tests serving PII-masked answers emit "not judged strictly after
//     a masked answer" ONCE per test set (non-fatal: PASSED stays PASSED).
//   - Secret-redacted mocks and unmasked mocks from a PII-enabled set
//     (keployPII without keployPIIFields) emit ZERO notice.
//   - A PII-masked mock consumed only at startup (before any test fires) or
//     never consumed by any test emits ZERO notice.
func TestPIIMaskedRunTestSetReportNoticeOncePerSetAndNotForSecretsOrStartup(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			t.Run("multiple tests serving PII-masked mocks emit notice once", func(t *testing.T) {
				h := newPartialRunHarness(t, 2, 0)
				h.replayer.config.Test.Mocking = true
				m1 := piiReplayMock("mock-pii-1", map[string]string{
					models.PIIMetadataKey:       "v1:deadbeef",
					models.PIIFieldsMetadataKey: "body.email",
				})
				m2 := piiReplayMock("mock-pii-2", map[string]string{
					models.PIIMetadataKey:       "v1:deadbeef",
					models.PIIFieldsMetadataKey: "body.phone",
				})
				h.mocks.filtered = []*models.Mock{m1, m2}
				h.replayer.mappingDB = &shMappingDB{
					prMappingDB: h.mappings,
					mapping: &models.Mapping{
						Version:   "api.keploy.io/v1beta1",
						Kind:      "TestMockMapping",
						TestSetID: "test-set-0",
						TestCases: []models.MappedTestCase{
							{ID: "test-1", Mocks: []models.MockEntry{{Name: m1.Name, Kind: string(models.HTTP)}}},
							{ID: "test-2", Mocks: []models.MockEntry{{Name: m2.Name, Kind: string(models.HTTP)}}},
						},
					},
				}

				var call atomic.Int32
				h.replayer.hookImpl = prHooks{
					consumedFor: func() []models.MockState {
						switch call.Add(1) {
						case 1:
							// Initial startup drain before first test.
							return nil
						case 2:
							return []models.MockState{{Name: m1.Name, Kind: models.HTTP, Usage: models.Deleted, IsFiltered: true, PIIMaskedRelaxed: true}}
						case 3:
							return []models.MockState{{Name: m2.Name, Kind: models.HTTP, Usage: models.Deleted, IsFiltered: true, PIIMaskedRelaxed: true}}
						default:
							return nil
						}
					},
				}

				status := h.run(t)
				if status != models.TestSetStatusPassed {
					t.Fatalf("status = %q, want PASSED (report=%+v)", status, h.report.report)
				}
				if got := countNotice(h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice); got != 1 {
					t.Fatalf("CaptureWarnings = %+v, want %q exactly once (got %d)", h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice, got)
				}
			})

			t.Run("secret redaction and unmasked PII-set mocks emit no notice", func(t *testing.T) {
				h := newPartialRunHarness(t, 2, 0)
				h.replayer.config.Test.Mocking = true
				mSecret := piiReplayMock("mock-secret", map[string]string{
					"type":           "HTTP_CLIENT",
					"keployRedacted": "true",
				})
				mUnchanged := piiReplayMock("mock-pii-unchanged", map[string]string{
					models.PIIMetadataKey: "v1:deadbeef",
				})
				h.mocks.filtered = []*models.Mock{mSecret, mUnchanged}
				h.replayer.mappingDB = &shMappingDB{
					prMappingDB: h.mappings,
					mapping: &models.Mapping{
						Version:   "api.keploy.io/v1beta1",
						Kind:      "TestMockMapping",
						TestSetID: "test-set-0",
						TestCases: []models.MappedTestCase{
							{ID: "test-1", Mocks: []models.MockEntry{{Name: mSecret.Name, Kind: string(models.HTTP)}}},
							{ID: "test-2", Mocks: []models.MockEntry{{Name: mUnchanged.Name, Kind: string(models.HTTP)}}},
						},
					},
				}

				var call atomic.Int32
				h.replayer.hookImpl = prHooks{
					consumedFor: func() []models.MockState {
						switch call.Add(1) {
						case 1:
							return nil
						case 2:
							return []models.MockState{{Name: mSecret.Name, Kind: models.HTTP, Usage: models.Deleted, IsFiltered: true}}
						case 3:
							return []models.MockState{{Name: mUnchanged.Name, Kind: models.HTTP, Usage: models.Deleted, IsFiltered: true}}
						default:
							return nil
						}
					},
				}

				status := h.run(t)
				if status != models.TestSetStatusPassed {
					t.Fatalf("status = %q, want PASSED", status)
				}
				if got := countNotice(h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice); got != 0 {
					t.Fatalf("CaptureWarnings = %+v, want 0 occurrences of %q", h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice)
				}
			})

			t.Run("startup-only PII-masked mock without test consumption emits no notice", func(t *testing.T) {
				h := newPartialRunHarness(t, 1, 0)
				h.replayer.config.Test.Mocking = true
				mStartupPII := piiReplayMock("mock-startup-pii", map[string]string{
					models.PIIMetadataKey:       "v1:deadbeef",
					models.PIIFieldsMetadataKey: "body.email",
				})
				mStartupPII.TestModeInfo.Lifetime = models.LifetimeSession
				mPlain := piiReplayMock("mock-plain", nil)
				h.mocks.filtered = []*models.Mock{mStartupPII, mPlain}
				h.replayer.mappingDB = &shMappingDB{
					prMappingDB: h.mappings,
					mapping: &models.Mapping{
						Version:   "api.keploy.io/v1beta1",
						Kind:      "TestMockMapping",
						TestSetID: "test-set-0",
						Startup:   []models.MockEntry{{Name: mStartupPII.Name, Kind: string(models.HTTP)}},
						TestCases: []models.MappedTestCase{
							{ID: "test-1", Mocks: []models.MockEntry{{Name: mPlain.Name, Kind: string(models.HTTP)}}},
						},
					},
				}

				var call atomic.Int32
				h.replayer.hookImpl = prHooks{
					consumedFor: func() []models.MockState {
						switch call.Add(1) {
						case 1:
							// Consumed during startup before any test fired.
							return []models.MockState{{Name: mStartupPII.Name, Kind: models.HTTP, Usage: models.Updated, Lifetime: models.LifetimeSession}}
						case 2:
							return []models.MockState{{Name: mPlain.Name, Kind: models.HTTP, Usage: models.Deleted, IsFiltered: true}}
						default:
							return nil
						}
					},
				}

				status := h.run(t)
				if status != models.TestSetStatusPassed {
					t.Fatalf("status = %q, want PASSED", status)
				}
				if got := countNotice(h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice); got != 0 {
					t.Fatalf("CaptureWarnings = %+v, want 0 occurrences of %q when only startup consumed PII mock", h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice)
				}
			})

			t.Run("between-tests pool PII-masked mock (PIIMaskedRelaxed=false) emits no notice", func(t *testing.T) {
				h := newPartialRunHarness(t, 1, 0)
				h.replayer.config.Test.Mocking = true
				mPoolPII := piiReplayMock("mock-pool-pii", map[string]string{
					models.PIIMetadataKey:       "v1:deadbeef",
					models.PIIFieldsMetadataKey: "body.email",
				})
				mPlain := piiReplayMock("mock-plain-gap", nil)
				h.mocks.filtered = []*models.Mock{mPlain, mPoolPII}
				h.replayer.mappingDB = &shMappingDB{
					prMappingDB: h.mappings,
					mapping: &models.Mapping{
						Version:   "api.keploy.io/v1beta1",
						Kind:      "TestMockMapping",
						TestSetID: "test-set-0",
						TestCases: []models.MappedTestCase{
							{ID: "test-1", Mocks: []models.MockEntry{{Name: mPlain.Name, Kind: string(models.HTTP)}}},
						},
					},
				}

				var call atomic.Int32
				h.replayer.hookImpl = prHooks{
					consumedFor: func() []models.MockState {
						if call.Add(1) == 2 {
							return []models.MockState{
								{Name: mPoolPII.Name, Kind: models.HTTP, Usage: models.Updated, PIIMaskedRelaxed: false},
								{Name: mPlain.Name, Kind: models.HTTP, Usage: models.Deleted, IsFiltered: true},
							}
						}
						return nil
					},
				}

				status := h.run(t)
				if status != models.TestSetStatusPassed {
					t.Fatalf("status = %q, want PASSED", status)
				}
				if got := countNotice(h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice); got != 0 {
					t.Fatalf("CaptureWarnings = %+v, want 0 occurrences of %q when PII mock did not relax an open test", h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice)
				}
			})

			t.Run("streaming error drain preserves PII-masked notice", func(t *testing.T) {
				h := newPartialRunHarness(t, 1, 0)
				h.replayer.config.Test.Mocking = true
				h.streaming("test-1")
				mPII := piiReplayMock("mock-pii-stream-err", map[string]string{
					models.PIIMetadataKey:       "v1:deadbeef",
					models.PIIFieldsMetadataKey: "body.email",
				})
				h.mocks.filtered = []*models.Mock{mPII}
				h.replayer.mappingDB = &shMappingDB{
					prMappingDB: h.mappings,
					mapping: &models.Mapping{
						Version:   "api.keploy.io/v1beta1",
						Kind:      "TestMockMapping",
						TestSetID: "test-set-0",
						TestCases: []models.MappedTestCase{
							{ID: "test-1", Mocks: []models.MockEntry{{Name: mPII.Name, Kind: string(models.HTTP)}}},
						},
					},
				}

				var call atomic.Int32
				h.replayer.hookImpl = prHooks{
					streamErr: map[string]error{"test-1": errors.New("stream broken")},
					consumedFor: func() []models.MockState {
						if call.Add(1) == 2 {
							return []models.MockState{{Name: mPII.Name, Kind: models.HTTP, Usage: models.Deleted, IsFiltered: true, PIIMaskedRelaxed: true}}
						}
						return nil
					},
				}

				_ = h.run(t)
				if got := countNotice(h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice); got != 1 {
					t.Fatalf("CaptureWarnings = %+v, want 1 occurrence of %q on streaming-error drain", h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice)
				}
			})

			t.Run("streaming test drain preserves PII-masked notice", func(t *testing.T) {
				h := newPartialRunHarness(t, 1, 0)
				h.replayer.config.Test.Mocking = true
				h.streaming("test-1")
				mPII := piiReplayMock("mock-pii-stream-ok", map[string]string{
					models.PIIMetadataKey:       "v1:deadbeef",
					models.PIIFieldsMetadataKey: "body.email",
				})
				h.mocks.filtered = []*models.Mock{mPII}
				h.replayer.mappingDB = &shMappingDB{
					prMappingDB: h.mappings,
					mapping: &models.Mapping{
						Version:   "api.keploy.io/v1beta1",
						Kind:      "TestMockMapping",
						TestSetID: "test-set-0",
						TestCases: []models.MappedTestCase{
							{ID: "test-1", Mocks: []models.MockEntry{{Name: mPII.Name, Kind: string(models.HTTP)}}},
						},
					},
				}

				var call atomic.Int32
				h.replayer.hookImpl = prHooks{
					consumedFor: func() []models.MockState {
						if call.Add(1) == 2 {
							return []models.MockState{{Name: mPII.Name, Kind: models.HTTP, Usage: models.Deleted, IsFiltered: true, PIIMaskedRelaxed: true}}
						}
						return nil
					},
				}

				_ = h.run(t)
				if got := countNotice(h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice); got != 1 {
					t.Fatalf("CaptureWarnings = %+v, want 1 occurrence of %q on streaming drain", h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice)
				}
			})
		})
	}
}

// TestPIIMaskedRunTestSetNoticeResetsAcrossConsecutiveSets verifies that PII-masked notice tracking keeps
// zero per-set cached state on Replayer: a PII-masked test set emits the notice
// once, and the next plain test set on the same Replayer emits zero notice.
func TestPIIMaskedRunTestSetNoticeResetsAcrossConsecutiveSets(t *testing.T) {
	h := newPartialRunHarness(t, 1, 0)
	h.replayer.config.Test.Mocking = true
	if err := os.MkdirAll(filepath.Join(h.replayer.config.Path, "test-set-1"), 0o755); err != nil {
		t.Fatalf("mkdir test-set-1: %v", err)
	}

	mPII := piiReplayMock("mock-pii-set0", map[string]string{
		models.PIIMetadataKey:       "v1:deadbeef",
		models.PIIFieldsMetadataKey: "body.email",
	})
	h.mocks.filtered = []*models.Mock{mPII}
	h.replayer.mappingDB = &shMappingDB{
		prMappingDB: h.mappings,
		mapping: &models.Mapping{
			Version:   "api.keploy.io/v1beta1",
			Kind:      "TestMockMapping",
			TestSetID: "test-set-0",
			TestCases: []models.MappedTestCase{
				{ID: "test-1", Mocks: []models.MockEntry{{Name: mPII.Name, Kind: string(models.HTTP)}}},
			},
		},
	}

	var call atomic.Int32
	h.replayer.hookImpl = prHooks{
		consumedFor: func() []models.MockState {
			if call.Add(1) == 2 {
				return []models.MockState{{Name: mPII.Name, Kind: models.HTTP, Usage: models.Deleted, IsFiltered: true, PIIMaskedRelaxed: true}}
			}
			return nil
		},
	}

	h.set = "test-set-0"
	if status := h.runServing(t); status != models.TestSetStatusPassed {
		t.Fatalf("set 0 status = %q, want PASSED", status)
	}
	if got := countNotice(h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice); got != 1 {
		t.Fatalf("set 0 CaptureWarnings = %+v, want 1 occurrence of %q", h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice)
	}

	// Set 1: plain mock with same Replayer — must NOT inherit set 0's notice.
	mPlain := piiReplayMock("mock-plain-set1", nil)
	h.mocks.filtered = []*models.Mock{mPlain}
	h.replayer.mappingDB = &shMappingDB{
		prMappingDB: h.mappings,
		mapping: &models.Mapping{
			Version:   "api.keploy.io/v1beta1",
			Kind:      "TestMockMapping",
			TestSetID: "test-set-1",
			TestCases: []models.MappedTestCase{
				{ID: "test-1", Mocks: []models.MockEntry{{Name: mPlain.Name, Kind: string(models.HTTP)}}},
			},
		},
	}
	call.Store(0)
	h.replayer.hookImpl = prHooks{
		consumedFor: func() []models.MockState {
			if call.Add(1) == 2 {
				return []models.MockState{{Name: mPlain.Name, Kind: models.HTTP, Usage: models.Deleted, IsFiltered: true}}
			}
			return nil
		},
	}

	h.set = "test-set-1"
	if status := h.runServing(t); status != models.TestSetStatusPassed {
		t.Fatalf("set 1 status = %q, want PASSED", status)
	}
	if got := countNotice(h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice); got != 0 {
		t.Fatalf("set 1 CaptureWarnings = %+v, want 0 occurrences of %q (per-set state must reset)", h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice)
	}
}

// TestPIIMaskedRunTestSetWithRealMockManager drives RunTestSet against a real
// *proxy.MockManager (via ServeExactPool, ServeExactTest, MarkMockAsUsed, and
// GetConsumedMocks) in both KEPLOY_PROVEN=0 and KEPLOY_PROVEN=1 to prove:
//   - A PII-masked pool mock consumed via MarkMockAsUsed outside any test emits
//     zero report notice.
//   - A reusable PII-masked mock served inside an open test and then reused in
//     the pool before GetConsumedMocks() drains still emits the report notice
//     once (sticky-OR survives the post-test pool reuse).
func TestPIIMaskedRunTestSetWithRealMockManager(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			t.Run("real MockManager pool-only MarkMockAsUsed emits zero notice", func(t *testing.T) {
				mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)

				poolPII := piiReplayMock("mock-real-pool-pii", map[string]string{
					models.PIIMetadataKey:       "v1:deadbeef",
					models.PIIFieldsMetadataKey: "body.email",
				})
				poolPII.TestModeInfo.IsFiltered = false
				ownPlain := piiReplayMock("mock-real-plain", nil)

				mm.SetFilteredMocks([]*models.Mock{ownPlain})
				mm.SetUnFilteredMocks([]*models.Mock{poolPII})
				mm.ServeExactWorker([]string{poolPII.Name})
				mm.ServeExactPool("test-set-0", []string{poolPII.Name})

				h := newPartialRunHarness(t, 1, 0)
				h.replayer.config.Test.Mocking = true
				h.mocks.filtered = []*models.Mock{ownPlain, poolPII}
				h.replayer.mappingDB = &shMappingDB{
					prMappingDB: h.mappings,
					mapping: &models.Mapping{
						Version:   "api.keploy.io/v1beta1",
						Kind:      "TestMockMapping",
						TestSetID: "test-set-0",
						TestCases: []models.MappedTestCase{
							{ID: "test-1", Mocks: []models.MockEntry{{Name: ownPlain.Name, Kind: string(models.HTTP)}}},
						},
					},
				}

				var drain atomic.Int32
				h.replayer.hookImpl = prHooks{
					consumedFor: func() []models.MockState {
						switch drain.Add(1) {
						case 1:
							return mm.GetConsumedMocks()
						case 2:
							// Pool-only reuse of PII-masked mock before opening test-1, then plain owned mock inside test-1.
							if !mm.MarkMockAsUsed(*poolPII) {
								t.Errorf("pool MarkMockAsUsed(poolPII) returned false")
							}
							mm.ServeExactTest("test-1", []*models.Mock{ownPlain})
							if !mm.DeleteFilteredMock(*ownPlain) {
								t.Errorf("DeleteFilteredMock(ownPlain) returned false")
							}
							return mm.GetConsumedMocks()
						default:
							return mm.GetConsumedMocks()
						}
					},
				}

				status := h.run(t)
				if status != models.TestSetStatusPassed {
					t.Fatalf("status = %q, want PASSED", status)
				}
				if got := countNotice(h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice); got != 0 {
					t.Fatalf("CaptureWarnings = %+v, want 0 occurrences of %q for real MockManager pool-only serve", h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice)
				}
			})

			t.Run("real MockManager in-test PII serve followed by post-test pool reuse emits notice once", func(t *testing.T) {
				mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)

				reusablePII := piiReplayMock("mock-real-reusable-pii", map[string]string{
					models.PIIMetadataKey:       "v1:deadbeef",
					models.PIIFieldsMetadataKey: "body.email",
				})
				reusablePII.TestModeInfo.IsFiltered = false
				ownPlain := piiReplayMock("mock-real-plain-2", nil)

				mm.SetFilteredMocks([]*models.Mock{ownPlain})
				mm.SetUnFilteredMocks([]*models.Mock{reusablePII})
				mm.ServeExactWorker([]string{reusablePII.Name})
				mm.ServeExactPool("test-set-0", []string{reusablePII.Name})

				h := newPartialRunHarness(t, 1, 0)
				h.replayer.config.Test.Mocking = true
				h.mocks.filtered = []*models.Mock{ownPlain, reusablePII}
				h.replayer.mappingDB = &shMappingDB{
					prMappingDB: h.mappings,
					mapping: &models.Mapping{
						Version:   "api.keploy.io/v1beta1",
						Kind:      "TestMockMapping",
						TestSetID: "test-set-0",
						TestCases: []models.MappedTestCase{
							{ID: "test-1", Mocks: []models.MockEntry{{Name: ownPlain.Name, Kind: string(models.HTTP)}}},
						},
					},
				}

				var drain atomic.Int32
				h.replayer.hookImpl = prHooks{
					consumedFor: func() []models.MockState {
						switch drain.Add(1) {
						case 1:
							return mm.GetConsumedMocks()
						case 2:
							// Open test-1, serve reusablePII inside test-1, return to pool,
							// and reuse reusablePII in the pool BEFORE GetConsumedMocks() drains.
							mm.ServeExactTest("test-1", []*models.Mock{ownPlain})
							if !mm.MarkMockAsUsed(*reusablePII) {
								t.Errorf("in-test MarkMockAsUsed(reusablePII) returned false")
							}
							if !mm.DeleteFilteredMock(*ownPlain) {
								t.Errorf("DeleteFilteredMock(ownPlain) returned false")
							}
							mm.ServeExactPool("test-set-0", []string{reusablePII.Name})
							if !mm.MarkMockAsUsed(*reusablePII) {
								t.Errorf("post-test pool MarkMockAsUsed(reusablePII) returned false")
							}
							return mm.GetConsumedMocks()
						default:
							return mm.GetConsumedMocks()
						}
					},
				}

				status := h.run(t)
				if status != models.TestSetStatusPassed {
					t.Fatalf("status = %q, want PASSED", status)
				}
				if got := countNotice(h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice); got != 1 {
					t.Fatalf("CaptureWarnings = %+v, want 1 occurrence of %q after in-test PII serve + post-test pool reuse", h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice)
				}
			})
		})
	}
}

type piiExactPoolErrInstr struct {
	*prInstr
	failPool atomic.Bool
}

func (p *piiExactPoolErrInstr) UpdateMockParams(ctx context.Context, params models.MockFilterParams) error {
	if params.Exact != nil && !params.Exact.Stage && params.Exact.Test == "" && p.failPool.Load() {
		return errors.New("serveExactPool failed")
	}
	if params.Exact != nil && params.Exact.Test != "" {
		p.failPool.Store(true)
	}
	return p.prInstr.UpdateMockParams(ctx, params)
}

// TestPIIMaskedRunTestSetPreservesNoticeOnExactEndErr verifies that when
// GetConsumedMocks succeeds and returns PIIMaskedRelaxed=true alongside a
// serveExactPool failure (exactEndErr != nil), RunTestSet still preserves the
// set-level PII-masked notice instead of dropping consumedMocks before noting it.
func TestPIIMaskedRunTestSetPreservesNoticeOnExactEndErr(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			h := newPartialRunHarness(t, 1, 0)
			h.replayer.config.Test.Mocking = true
			h.replayer.instrumentation = &piiExactPoolErrInstr{prInstr: h.instr}

			mPII := piiReplayMock("mock-pii-exact-end-err", map[string]string{
				models.PIIMetadataKey:       "v1:deadbeef",
				models.PIIFieldsMetadataKey: "body.email",
			})
			h.mocks.filtered = []*models.Mock{mPII}
			h.replayer.mappingDB = &shMappingDB{
				prMappingDB: h.mappings,
				mapping: &models.Mapping{
					Version:   "api.keploy.io/v1beta1",
					Kind:      "TestMockMapping",
					TestSetID: "test-set-0",
					TestCases: []models.MappedTestCase{
						{ID: "test-1", Mocks: []models.MockEntry{{Name: mPII.Name, Kind: string(models.HTTP)}}},
					},
				},
			}

			var call atomic.Int32
			h.replayer.hookImpl = prHooks{
				consumedFor: func() []models.MockState {
					if call.Add(1) == 2 {
						return []models.MockState{{Name: mPII.Name, Kind: models.HTTP, Usage: models.Deleted, IsFiltered: true, PIIMaskedRelaxed: true}}
					}
					return nil
				},
			}

			_ = h.run(t)
			if got := countNotice(h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice); got != 1 {
				t.Fatalf("CaptureWarnings = %+v, want 1 occurrence of %q even when serveExactPool returns error", h.report.report.CaptureWarnings, models.PIIMaskedStrictNotice)
			}
		})
	}
}
