package replayer

import (
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

func TestSetRedactedValueEqual_ParamAndStrictLiteralDiff(t *testing.T) {
	t.Cleanup(func() { SetRedactedValueEqual(nil) })

	// Default nil hook: byte-inequal values do not match.
	if paramValueEqual("redacted-A", "raw-A", nil) {
		t.Fatal("nil hook must not match distinct string params")
	}
	if paramValueEqual([]byte("redacted-A"), []byte("raw-A"), nil) {
		t.Fatal("nil hook must not match distinct byte params")
	}

	SetRedactedValueEqual(func(live, recorded string) bool {
		return live == "raw-A" && recorded == "redacted-A"
	})

	// Matching live->recorded passes; wrong live or empty live still fails.
	if !paramValueEqual("redacted-A", "raw-A", nil) {
		t.Fatal("hook must match own string param")
	}
	if !paramValueEqual([]byte("redacted-A"), []byte("raw-A"), nil) {
		t.Fatal("hook must match own byte param")
	}
	if paramValueEqual("redacted-A", "wrong-B", nil) {
		t.Fatal("hook must reject wrong string param")
	}
	if paramValueEqual("redacted-A", "", nil) {
		t.Fatal("hook must reject empty string param")
	}

	// Strict DiffJSONBodies drops ONLY the leaf matched by the hook and preserves
	// unrelated drifted leaves (no wildcard behavior).
	adapter := mysqlNoiseAdapter{}
	rec := mocknoise.NewJSONBody([]byte(`{"query":{"template":"SELECT * FROM t WHERE u = :v1 AND code = :v2","literals":{"0":"alice","1":"redacted-A"}}}`))
	liveOwn := mocknoise.NewJSONBody([]byte(`{"query":{"template":"SELECT * FROM t WHERE u = :v1 AND code = :v2","literals":{"0":"alice","1":"raw-A"}}}`))
	liveWrong := mocknoise.NewJSONBody([]byte(`{"query":{"template":"SELECT * FROM t WHERE u = :v1 AND code = :v2","literals":{"0":"alice","1":"wrong-B"}}}`))
	liveOtherUser := mocknoise.NewJSONBody([]byte(`{"query":{"template":"SELECT * FROM t WHERE u = :v1 AND code = :v2","literals":{"0":"bob","1":"raw-A"}}}`))

	if drift, ok := adapter.DiffJSONBodies(&models.Mock{}, rec, liveOwn, nil, nil, false, nil); !ok || len(drift) != 0 {
		t.Fatalf("own live literal should produce zero drift, got ok=%v drift=%v", ok, drift)
	}
	if drift, ok := adapter.DiffJSONBodies(&models.Mock{}, rec, liveWrong, nil, nil, false, nil); !ok || len(drift) == 0 {
		t.Fatalf("wrong live literal must still drift, got ok=%v drift=%v", ok, drift)
	}
	if drift, ok := adapter.DiffJSONBodies(&models.Mock{}, rec, liveOtherUser, nil, nil, false, nil); !ok || len(drift) == 0 {
		t.Fatalf("unrelated drifted literal must still be reported, got ok=%v drift=%v", ok, drift)
	}
}
