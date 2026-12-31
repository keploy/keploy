package replayer

import (
	"context"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
)

// TestMySQLWireBase64_B4_PreservesDecTrackerShortCode verifies that when
// rLikely != lLikely and both raw and decoded readings return VerdictUnclear,
// the tracker does not silently drop decTr.sawShortUnrecognizedCode (needed by
// outside-test dynamic writes to refuse short unrecognized codes).
func TestMySQLWireBase64_B4_PreservesDecTrackerShortCode(t *testing.T) {
	ctx := context.Background()
	var tr mysqlUnclearTracker
	// "TcO8bjEyMw==" is canonical base64 of "M\u00fcn123" (raw len=12 > 8,
	// decoded len=7 <= 8); live "X9Y8Z7W6" has len=8 and is not a hex token.
	v, _ := evaluateMySQLCompoundOrIdentPairWithMode(
		ctx,
		"code",
		"TcO8bjEyMw==",
		"X9Y8Z7W6",
		dynamicval.Options{},
		false,
		false,
		&tr,
		nil,
	)
	if v != dynamicval.VerdictUnclear {
		t.Fatalf("want VerdictUnclear for TcO8bjEyMw== vs X9Y8Z7W6, got %v", v)
	}
	if !tr.sawShortUnrecognizedCode {
		t.Fatalf("decTr.sawShortUnrecognizedCode was silently dropped when rLikely != lLikely (raw len=12, dec len=7 vs live len=8)")
	}
}
