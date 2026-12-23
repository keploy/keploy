package replay

import (
	"bytes"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// A failed gRPC test whose bodies were decoded shows the differing message
// with field names on the console too, after the protoscope diff the
// comparison printed: a CI log with protos read field numbers while triage and
// the report showed the change by name (keploy/enterprise#3689).
func TestPrintGrpcDecodedDiffShowsFieldNames(t *testing.T) {
	var out bytes.Buffer
	r := &Replayer{console: &out, logger: zap.NewNop()}
	bodyFailed := []models.BodyResult{{Type: models.GrpcData, Normal: false}}
	res := &models.Result{BodyResult: bodyFailed, GrpcDecode: &models.GrpcDecodeInfo{
		Expected: "release v1 upload", Actual: "--proto-dir",
		ExpectedJSON: `{"user":{"name":"Ada","age":36}}`, ActualJSON: `{"user":{"name":"Ada","age":37}}`, MessageIndex: 1,
	}}
	r.printGrpcDecodedDiff("test-3", res)
	got := out.String()
	for _, want := range []string{"The same difference with field names (message 2; recorded side read with release v1 upload, new side with --proto-dir)", "age"} {
		if !strings.Contains(got, want) {
			t.Errorf("console does not show %q:\n%s", want, got)
		}
	}

	for name, d := range map[string]*models.GrpcDecodeInfo{
		"not decoded":      {Note: "no schema for the new response: give the run its protos"},
		"same JSON":        {ExpectedJSON: `{"a":1,"b":2}`, ActualJSON: `{"b":2, "a":1}`},
		"one side decoded": {ExpectedJSON: `{"a":1}`},
		"no decode at all": nil,
	} {
		out.Reset()
		r.printGrpcDecodedDiff("test-3", &models.Result{BodyResult: bodyFailed, GrpcDecode: d})
		if out.Len() != 0 {
			t.Errorf("%s: printed %q", name, out.String())
		}
	}
}

// Through the comparison a replay runs (compareGRPCWithSchemas): a failed
// message prints its diff by name; a pass, a failure the run does not log,
// a failure on the status alone, the messages matching under noise while
// their decoded JSON differs, and an assertion's failure (assertions replace
// the comparison: no message was compared) print none. Mutation: drop the
// bodyFailed check (the status-only row prints), its NotCompared term (the
// assertion row prints), or the call after the compare (the failing row
// prints nothing).
func TestCompareGRPCWithSchemasPrintsTheDecodedDiffOnlyForAFailedMessage(t *testing.T) {
	const heading = "The same difference with field names"
	withStatus := func(tc *models.TestCase, status string) *models.TestCase {
		tc.GrpcResp.Trailers.OrdinaryHeaders["grpc-status"] = status
		return tc
	}
	for _, c := range []struct {
		name   string
		tc     *models.TestCase
		actual *models.GrpcResp
		logs   bool
		prints bool
	}{
		{"a failed message", ordersCase(`1: {"o-1"}`, nil), ordersResp(`1: {"o-2"}`), true, true},
		{"a pass", ordersCase(`1: {"o-1"}`, nil), ordersResp(`1: {"o-1"}`), true, false},
		{"a failure not logged", ordersCase(`1: {"o-1"}`, nil), ordersResp(`1: {"o-2"}`), false, false},
		{"a failure on the status alone", ordersCase(`1: {"o-1"}`, map[string][]string{"body": {"id"}}),
			&withStatus(ordersCase(`1: {"o-2"}`, nil), "5").GrpcResp, true, false},
		{"an assertion's failure, the messages differing", asserting(ordersCase(`1: {"o-1"}`, nil)),
			&withStatus(ordersCase(`1: {"o-2"}`, nil), "5").GrpcResp, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var out bytes.Buffer
			r := protoReplayer(t)
			r.console = &out
			pass, res := r.compareGRPCWithSchemas(c.tc, c.actual, "set-1", c.logs, false, false)
			if c.name != "a pass" && pass {
				t.Fatalf("the row passed: %+v", res)
			}
			if got := strings.Contains(out.String(), heading); got != c.prints {
				t.Fatalf("printed the decoded diff = %v, want %v:\n%s", got, c.prints, out.String())
			}
			if c.prints && !strings.Contains(out.String(), `"id"`) {
				t.Errorf("the decoded diff names no field:\n%s", out.String())
			}
		})
	}
}

// asserting makes tc judged by an assertion on its grpc-status (0) instead
// of a comparison.
func asserting(tc *models.TestCase) *models.TestCase {
	tc.Assertions = map[models.AssertionType]interface{}{models.StatusCode: 0}
	return tc
}
