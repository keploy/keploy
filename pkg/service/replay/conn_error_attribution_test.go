package replay

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// failedWith builds the result of tc failing with err, as RunTestSet does.
func failedWith(tc *models.TestCase, err error) *models.TestResult {
	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}}
	return r.CreateFailedTestResult(tc, "test-set-0", time.Now(), err)
}

// A test that failed because the app could not be connected to is labelled
// APP_CONNECTION_ERROR, so its synthetic status_code=0 does not masquerade as a
// STATUS_CODE_CHANGED content regression. The label comes from the error, by
// pkg.IsAppConnectionError, the rule the reset re-send and the unreachable-port
// check read the same error by: the docker-proxy drop at a port no app listens
// behind is labelled in both shapes net/http reports it in, where the old match
// on the error's text labelled only one. pkg's
// TestAFailedTestRequestIsClassifiedByTheErrorNotItsText provokes each real
// error.
func TestCreateFailedTestResultLabelsAnAppConnectionErrorByTheError(t *testing.T) {
	httpTC := &models.TestCase{Name: "post-echo-1", Kind: models.HTTP,
		HTTPReq: models.HTTPReq{Method: "POST", URL: "http://localhost:8097/echo"}}
	grpcTC := &models.TestCase{Name: "grpc-echo-1", Kind: models.GRPC_EXPORT}
	atUnreachablePort := func(cause error) error {
		return &pkg.UnreachableAppPortError{Port: 8097, Reason: "the app listens on port 8097 only on 127.0.0.1 inside the container",
			Err: &url.Error{Op: "Post", URL: "http://localhost:8097/echo", Err: cause}}
	}

	for _, tt := range []struct {
		name string
		tc   *models.TestCase
		err  error
		want bool
	}{
		{"a drop net/http reports as io.EOF", httpTC, atUnreachablePort(io.EOF), true},
		{"the same drop reported as errServerClosedIdle", httpTC, atUnreachablePort(errors.New("http: server closed idle connection")), true},
		{"a gRPC call that lost its connection", grpcTC,
			fmt.Errorf("failed to create stream: %w", status.Error(codes.Unavailable, `connection error: desc = "error reading server preface: EOF"`)), true},
		// No-answer failures stay out of APP_CONNECTION_ERROR: the prune gate
		// reads them through pkg.IsAppNoAnswer, and the report's category (which
		// k8s-proxy triages on) must not change. A stop's cancel is not the app
		// being unreachable.
		{"no answer in time", httpTC, prClientTimeoutErr(t), false},
		{"cancelled", httpTC, prCanceledErr(t), false},
		{"an internal error", httpTC, errors.New("invalid response type for HTTP test case"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res := failedWith(tt.tc, tt.err)
			if tt.want {
				assert.Contains(t, res.FailureInfo.Category, models.AppConnectionError, "a test that failed with %v", tt.err)
			} else {
				assert.NotContains(t, res.FailureInfo.Category, models.AppConnectionError, "a test that failed with %v", tt.err)
			}
			if tt.tc.Kind == models.HTTP {
				assert.Equal(t, 0, res.Res.StatusCode)
				assert.Equal(t, tt.err.Error(), res.Res.Body, "the error's text stands in for the response")
			}
		})
	}
}

func TestCreateFailedTestResultLabelsSendAbortedAsInternalFailure(t *testing.T) {
	addr := testnet.RefusedAddr(t, "tcp")
	c := &http.Client{Timeout: 2 * time.Second}
	_, err1 := c.Post("http://"+addr+"/agent/hooks/before-simulate", "application/json", strings.NewReader("{}"))
	assert.Error(t, err1)
	_, err2 := c.Post("http://"+addr+"/agent/clock/reanchor-disarm", "application/json", strings.NewReader("{}"))
	assert.Error(t, err2)
	agentPlain := &pkg.SendAbortedError{Err: errors.New("agent clock reanchor disarm failed")}
	agentRefused := &pkg.SendAbortedError{
		Err: fmt.Errorf("agent time-freeze re-anchor failed (%w) and disarm fence failed: %w",
			fmt.Errorf("keploy's agent did not answer %s: %w", "/hooks/before-simulate", err1),
			fmt.Errorf("disarm clock reanchor with agent: %w", err2)),
	}
	agentReset := &pkg.SendAbortedError{
		Err: fmt.Errorf("agent time-freeze re-anchor failed (%w)", syscall.ECONNRESET),
	}

	httpTC := &models.TestCase{Name: "post-abort-1", Kind: models.HTTP,
		HTTPReq: models.HTTPReq{Method: "POST", URL: "http://localhost:8097/echo"}}
	grpcTC := &models.TestCase{Name: "grpc-abort-1", Kind: models.GRPC_EXPORT}

	for _, tc := range []*models.TestCase{httpTC, grpcTC} {
		for _, abortErr := range []error{agentPlain, agentRefused, agentReset} {
			assert.True(t, pkg.IsSendAborted(abortErr))
			assert.True(t, pkg.IsAppNoAnswer(abortErr), "SendAbortedError must count as IsAppNoAnswer across all shapes")
			assert.False(t, pkg.IsAppConnectionError(abortErr))
			assert.False(t, pkg.IsTransportConnReset(abortErr))
			res := failedWith(tc, abortErr)
			assert.Equal(t, []models.FailureCategory{models.InternalFailure}, res.FailureInfo.Category)
			assert.Equal(t, []models.FailureCategory{models.InternalFailure}, res.Result.FailureInfo.Category)
			assert.NotContains(t, res.FailureInfo.Category, models.AppConnectionError)
			assert.False(t, anyAppConnectionError([]models.TestResult{passedResult("ok"), *res}),
				"send-aborted INTERNAL_FAILURE must not be classified as app_unreachable")
			prune, reason := shouldPrune(true, true, pruneRun{
				allTestsGotAVerdict: true,
				resultsComplete:     true,
				success:             1,
				failure:             1,
				sendAborted:         true,
			})
			assert.False(t, prune)
			assert.Equal(t, "send_aborted", reason)
		}
	}
}

func TestRunTestSetHoldsPruneAndMappingsOnSendAborted(t *testing.T) {
	addr := testnet.RefusedAddr(t, "tcp")
	c := &http.Client{Timeout: 2 * time.Second}
	_, dialErr := c.Post("http://"+addr+"/agent/hooks/before-simulate", "application/json", strings.NewReader("{}"))
	assert.Error(t, dialErr)

	shapes := []struct {
		name string
		err  error
	}{
		{"plain", &pkg.SendAbortedError{Err: errors.New("agent clock reanchor disarm failed")}},
		{"agent_refused", &pkg.SendAbortedError{Err: fmt.Errorf("agent disarm failed: %w", dialErr)}},
		{"agent_reset", &pkg.SendAbortedError{Err: fmt.Errorf("agent disarm reset: %w", syscall.ECONNRESET)}},
	}

	for _, proven := range []string{"", "1"} {
		mode := "unset"
		if proven == "1" {
			mode = "1"
		}
		for _, sh := range shapes {
			t.Run("proven="+mode+"/"+sh.name, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				h, set, _, _ := noAnswerHoldRun(t, "yaml")
				// Simulate a set with no existing mappings.yaml so the create-if-absent
				// mappings.yaml write path is exercised alongside whole-set pruning.
				h.mappings.exists = false
				h.mappings.onDisk = nil
				h.replayer.config.Test.PreserveFailedMocks = false
				h.replayer.config.Test.RemoveUnusedMocks = true
				h.replayer.instrumentation = sayingInstr{
					prInstr: h.instr,
					said:    models.MockWindowsSaid{Strict: true, Lookahead: true},
					ok:      true,
				}
				core, logs := observer.New(zap.InfoLevel)
				h.replayer.logger = zap.New(core)
				hooks := h.replayer.hookImpl.(prHooks)
				hooks.simErr = map[string]error{"test-7": sh.err}
				h.replayer.hookImpl = hooks
				_ = h.run(t)

				if rep := h.report.report; rep == nil || rep.Success != 7 || rep.Failure != 1 {
					t.Fatalf("precondition: want 7 passes and 1 send-aborted failure, got %+v", rep)
				}
				left := storedMockNames(t, h)
				assert.True(t, left[set.orphan.Name],
					"whole-set prune must be held when any test is send-aborted (orphan mock must survive)")

				h.mappings.mu.Lock()
				inserts := h.mappings.inserts
				h.mappings.mu.Unlock()
				assert.Equal(t, 0, inserts,
					"mappings.yaml must not be created from a run that hit a send abort")
				if proven == "" {
					skipEntries := logs.FilterMessageSnippet("skipping mock pruning").All()
					if assert.NotEmpty(t, skipEntries,
						"expected skipping mock pruning log on send-aborted run") {
						assert.Equal(t, "send_aborted", skipEntries[0].ContextMap()["reason"],
							"send-aborted run must refuse pruning with reason=send_aborted (not failed_unheld or app_unreachable)")
					}
					assert.NotEmpty(t, logs.FilterMessage("not writing mappings.yaml").All(),
						"expected not writing mappings.yaml hold log when mappings.yaml is absent")
				}
			})
		}
	}
}

// A gRPC test with no answer is reported as an answer with no status: under
// the proven switch, a recording that has its grpc-status differs from the
// stand-in's none (-1, a StatusCodeChanged), as an HTTP test with no answer
// reports status 0. With the switch off the stand-in's absent status is read
// as 0, as it was: the same as the recording's OK.
func TestCreateFailedTestResultReportsAGRPCTestWithNoAnswerAsNoStatus(t *testing.T) {
	tc := &models.TestCase{Name: "grpc-echo-1", Kind: models.GRPC_EXPORT}
	tc.GrpcResp.Trailers = models.GrpcHeaders{OrdinaryHeaders: map[string]string{"grpc-status": "0"}}
	noAnswer := errors.New("the app sent no answer")

	t.Setenv(provenswitch.Env, "")
	off := failedWith(tc, noAnswer)
	assert.Equal(t, models.IntResult{Normal: true, Expected: 0, Actual: 0}, off.Result.StatusCode, "switch off: unchanged")
	assert.NotContains(t, off.FailureInfo.Category, models.StatusCodeChanged, "switch off: unchanged")

	t.Setenv(provenswitch.Env, "1")
	on := failedWith(tc, noAnswer)
	assert.Equal(t, models.IntResult{Normal: false, Expected: 0, Actual: -1}, on.Result.StatusCode, "KEPLOY_PROVEN=1: no answer is no status")
	assert.Contains(t, on.FailureInfo.Category, models.StatusCodeChanged, "KEPLOY_PROVEN=1")
	assert.Empty(t, on.GrpcRes.Trailers.OrdinaryHeaders, "KEPLOY_PROVEN=1: the stand-in carries no status")
}

func TestAppendCategoryUnique(t *testing.T) {
	cats := []models.FailureCategory{models.StatusCodeChanged}
	cats = appendCategoryUnique(cats, models.AppConnectionError)
	cats = appendCategoryUnique(cats, models.AppConnectionError) // dup must be a no-op
	if len(cats) != 2 {
		t.Fatalf("expected 2 unique categories, got %d: %v", len(cats), cats)
	}
	found := false
	for _, c := range cats {
		if c == models.AppConnectionError {
			found = true
		}
	}
	if !found {
		t.Fatal("AppConnectionError category not appended")
	}
}
