package record

import (
	"context"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// caKeys is the agent's session the failed handshakes' hosts are tagged in.
var caKeys = models.NewLogKeySession()

// tlsFailed is the agent's count of n failed handshakes, the last to the
// destination to names ("to api.example:443"), its host listed with its tag
// (models.CaptureLoss.Hosts), as the agent counts it.
func tlsFailed(n uint64, to string) models.CaptureLosses {
	w := caKeys.LossText().Say("to ").Host(strings.TrimPrefix(to, "to "))
	return models.CaptureLosses{{Kind: models.CaptureLossTLSAbort, Count: n, What: w.String(), Hosts: w.Hosts(), HostsListed: true}}
}

const caWarn = "TLS handshake(s) with keploy's proxy failed while this recording ran (a client that does not trust keploy's CA rejects keploy's certificate); those calls are not recorded"

// In proven mode (now the sole default), the legacy switch-off WARN is not
// said: a failed handshake fails the recording directly (captureWatch).
func TestWithTheSwitchOnTheCAWarnIsNotSaid(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	instr := &countingInstr{answers: []models.CaptureLosses{nil, tlsFailed(1, "to a:443")}}
	w := watchCaptureLosses(context.Background(), zap.New(core), instr)
	w.afterTestCase(context.Background(), "test-1")
	w.afterTestCases(context.Background())
	if !w.finish("test-set-0", false) {
		t.Fatal("a failed handshake must fail the recording")
	}
	if n := logs.FilterMessageSnippet(caWarn).Len(); n != 0 {
		t.Fatalf("the switch-off WARN was said %d times", n)
	}
}
