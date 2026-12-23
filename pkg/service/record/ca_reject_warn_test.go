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

// Standalone record warns once on a failed TLS handshake without failing the
// recording (matching v3.8.9 exit-0 behavior) and does not emit the legacy
// switch-off CA warning.
func TestWithTheSwitchOnTheCAWarnIsNotSaid(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	instr := &countingInstr{answers: []models.CaptureLosses{nil, tlsFailed(1, "to a:443")}}
	w := watchCaptureLosses(context.Background(), zap.New(core), instr)
	w.afterTestCase(context.Background(), "test-1")
	w.afterTestCases(context.Background())
	if w.finish("test-set-0", false) {
		t.Fatal("standalone record must keep exit 0 when a capture loss occurs")
	}
	if n := logs.FilterMessageSnippet(caWarn).Len(); n != 0 {
		t.Fatalf("the switch-off WARN was said %d times", n)
	}
	if logs.FilterLevelExact(zapcore.WarnLevel).Len() == 0 {
		t.Fatal("standalone record must log one warning line on a capture loss")
	}
}
