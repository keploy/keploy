package report

import (
	"bufio"
	"bytes"
	"context"
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// byKindAnswer is a background write the agent answered by its kind inside
// the test's window (models.AnswerByKind).
func byKindAnswer() models.UnmatchedCall {
	return models.UnmatchedCall{Protocol: "MongoDB", ActualSummary: "insert keploy.events", Answer: models.AnswerByKind,
		WriteKind: "Mongo insert keploy.events", Kind: models.MissInTest}
}

const uncheckedWant = "  post-url-1: 1 background write answered inside its window, unchecked (Mongo insert keploy.events)\n"

// The text report says, under a test's status, the background writes its
// window answered by their kind, unchecked, whatever the
// test's status; a provisional answer (a pairing) says nothing, and a test
// with no answers prints what it printed before answers existed.
func TestPrintTests_SaysATestsUncheckedWrites(t *testing.T) {
	render := func(tests ...models.TestResult) string {
		r := New(zap.NewNop(), &config.Config{DisableANSI: true}, nil, nil)
		var buf bytes.Buffer
		r.out = bufio.NewWriter(&buf)
		if err := r.printTests(context.Background(), tests); err != nil {
			t.Fatalf("printTests: %v", err)
		}
		return buf.String()
	}
	passed := models.TestResult{TestCaseID: "post-url-1", Name: "test-set-0", Status: models.TestStatusPassed}
	bare := render(passed)
	if strings.Contains(bare, "unchecked") {
		t.Fatalf("a test with no answers has an unchecked line:\n%s", bare)
	}

	answered := passed
	answered.Answers = []models.UnmatchedCall{byKindAnswer()}
	got := render(answered)
	if strings.Count(got, uncheckedWant) != 1 {
		t.Fatalf("the report does not say the unchecked write once under the status:\n%s", got)
	}
	if status := strings.Index(got, "PASSED"); status < 0 || status > strings.Index(got, uncheckedWant) {
		t.Fatalf("the unchecked line is not under the test's status:\n%s", got)
	}
	// Without it, the bytes are the bare test's.
	if strings.Replace(got, uncheckedWant, "", 1) != bare {
		t.Fatalf("the line changed more than itself:\n%s\nvs\n%s", got, bare)
	}

	provisional := passed
	provisional.Answers = []models.UnmatchedCall{{Answer: models.AnswerProvisional, WriteKind: "Mongo insert keploy.events", Kind: models.MissInTest}}
	if got := render(provisional); got != bare {
		t.Fatalf("a provisional answer changed the report:\n%s", got)
	}
}

// A failed test's block says its unchecked writes too, after its misses.
func TestRenderSingleFailedTest_SaysATestsUncheckedWrites(t *testing.T) {
	r := New(zap.NewNop(), &config.Config{DisableANSI: true}, nil, nil)
	failed := models.TestResult{TestCaseID: "post-url-1", Name: "test-set-0", Status: models.TestStatusFailed,
		Answers:     []models.UnmatchedCall{byKindAnswer()},
		FailureInfo: models.FailureInfo{UnmatchedCalls: []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "POST /pay", Kind: models.MissInTest}}}}
	var sb strings.Builder
	if err := r.renderSingleFailedTest(context.Background(), &sb, failed); err != nil {
		t.Fatalf("renderSingleFailedTest: %v", err)
	}
	out := sb.String()
	miss := strings.Index(out, "POST /pay")
	line := strings.Index(out, uncheckedWant)
	if miss < 0 || line < 0 || line < miss || strings.Count(out, uncheckedWant) != 1 {
		t.Fatalf("the failed test's block does not say its unchecked write once, after its misses:\n%s", out)
	}
	failed.Answers = nil
	sb.Reset()
	if err := r.renderSingleFailedTest(context.Background(), &sb, failed); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sb.String(), "unchecked") {
		t.Fatalf("a failed test with no answers has an unchecked line:\n%s", sb.String())
	}
}

// The text report names, under a test's status, each read the agent
// answered from before a write the replay had not made yet, after the
// test's unchecked writes, and changes nothing else.
func TestPrintTests_NamesAReadAnsweredFromBeforeAWrite(t *testing.T) {
	render := func(tests ...models.TestResult) string {
		r := New(zap.NewNop(), &config.Config{DisableANSI: true}, nil, nil)
		var buf bytes.Buffer
		r.out = bufio.NewWriter(&buf)
		if err := r.printTests(context.Background(), tests); err != nil {
			t.Fatalf("printTests: %v", err)
		}
		return buf.String()
	}
	passed := models.TestResult{TestCaseID: "post-url-1", Name: "test-set-0", Status: models.TestStatusPassed}
	bare := render(passed)
	answered := passed
	answered.Answers = []models.UnmatchedCall{
		{Protocol: "MongoDB", ActualSummary: "find oauth.blocklist", Answer: models.AnswerBeforeUnmadeWrite, ClosestMock: "mock-3",
			NextSteps: "an extra read before mock-7, answered from mock-3", Kind: models.MissInTest},
		byKindAnswer(),
	}
	const want = "  post-url-1: MongoDB find oauth.blocklist: an extra read before mock-7, answered from mock-3\n"
	got := render(answered)
	if strings.Count(got, want) != 1 || strings.Index(got, want) < strings.Index(got, uncheckedWant) {
		t.Fatalf("the report does not name the read once, after the unchecked writes:\n%s", got)
	}
	if strings.Replace(strings.Replace(got, want, "", 1), uncheckedWant, "", 1) != bare {
		t.Fatalf("the lines changed more than themselves:\n%s\nvs\n%s", got, bare)
	}
}

func TestPrintTests_SurfacesHeaderExcusedAnswers(t *testing.T) {
	render := func(tests ...models.TestResult) string {
		r := New(zap.NewNop(), &config.Config{DisableANSI: true}, nil, nil)
		var buf bytes.Buffer
		r.out = bufio.NewWriter(&buf)
		if err := r.printTests(context.Background(), tests); err != nil {
			t.Fatalf("printTests: %v", err)
		}
		return buf.String()
	}
	passed := models.TestResult{TestCaseID: "post-url-1", Name: "test-set-0", Status: models.TestStatusPassed}
	bare := render(passed)
	answered := passed
	answered.Answers = []models.UnmatchedCall{{
		Protocol:      "HTTP",
		ActualSummary: "POST /v1/orders",
		Answer:        models.AnswerHeaderExcused,
		ClosestMock:   "mock-order-1",
		Differs:       []string{"header.x-pod-name"},
		Diff:          "header.x-pod-name (pod_identity_value: substituted by POD_NAME)",
		Kind:          models.MissInTest,
	}}
	const want = "  post-url-1: HTTP POST /v1/orders: matched mock-order-1 with excused headers: header.x-pod-name (pod_identity_value: substituted by POD_NAME)\n"
	got := render(answered)
	if strings.Count(got, want) != 1 {
		t.Fatalf("report did not print header_excused summary once:\n%s", got)
	}
	if strings.Replace(got, want, "", 1) != bare {
		t.Fatalf("header_excused line changed more than itself:\n%s\nvs\n%s", got, bare)
	}
}

func TestPrintTests_SurfacesResponseEnvNoiseExcusals(t *testing.T) {
	render := func(tests ...models.TestResult) string {
		r := New(zap.NewNop(), &config.Config{DisableANSI: true}, nil, nil)
		var buf bytes.Buffer
		r.out = bufio.NewWriter(&buf)
		if err := r.printTests(context.Background(), tests); err != nil {
			t.Fatalf("printTests: %v", err)
		}
		return buf.String()
	}

	// Empty EnvNoise MUST keep console output byte-identical.
	passed := models.TestResult{TestCaseID: "post-url-1", Name: "test-set-0", Status: models.TestStatusPassed}
	bare := render(passed)
	if strings.Contains(bare, "response fields excused") {
		t.Fatalf("empty EnvNoise must not print response env-rewrite line:\n%s", bare)
	}
	emptySlice := passed
	emptySlice.Result.EnvNoise = []models.EnvNoiseHit{}
	if got := render(emptySlice); got != bare {
		t.Fatalf("empty EnvNoise slice altered console output:\n%s\nvs\n%s", got, bare)
	}

	// Non-empty EnvNoise prints a single value-free line naming test case,
	// fields, and env keys under the test's status, changing nothing else.
	withEnv := passed
	withEnv.Result.EnvNoise = []models.EnvNoiseHit{
		{Field: "header.x-served-by", EnvKey: "HOSTNAME"},
		{Field: "body", EnvKey: "CLUSTER_NAME"},
	}
	const want = "  post-url-1: response fields excused by env rewrite: body (CLUSTER_NAME), header.x-served-by (HOSTNAME)\n"
	got := render(withEnv)
	if strings.Count(got, want) != 1 {
		t.Fatalf("report did not print response EnvNoise line once:\n%s", got)
	}
	if status := strings.Index(got, "PASSED"); status < 0 || status > strings.Index(got, want) {
		t.Fatalf("response EnvNoise line is not under PASSED status:\n%s", got)
	}
	if strings.Replace(got, want, "", 1) != bare {
		t.Fatalf("response EnvNoise line changed more than itself:\n%s\nvs\n%s", got, bare)
	}

	// Failed tests with EnvNoise also print the value-free line; without it, nothing extra is printed.
	r := New(zap.NewNop(), &config.Config{DisableANSI: true}, nil, nil)
	failedBare := models.TestResult{
		TestCaseID:  "post-url-1",
		Name:        "test-set-0",
		Status:      models.TestStatusFailed,
		FailureInfo: models.FailureInfo{UnmatchedCalls: []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "POST /pay", Kind: models.MissInTest}}},
	}
	var sbBare strings.Builder
	if err := r.renderSingleFailedTest(context.Background(), &sbBare, failedBare); err != nil {
		t.Fatalf("renderSingleFailedTest(bare): %v", err)
	}
	failedWithEnv := failedBare
	failedWithEnv.Result.EnvNoise = withEnv.Result.EnvNoise
	var sbEnv strings.Builder
	if err := r.renderSingleFailedTest(context.Background(), &sbEnv, failedWithEnv); err != nil {
		t.Fatalf("renderSingleFailedTest(env): %v", err)
	}
	if strings.Count(sbEnv.String(), want) != 1 {
		t.Fatalf("failed test block did not print response EnvNoise line once:\n%s", sbEnv.String())
	}
	if strings.Replace(sbEnv.String(), want, "", 1) != sbBare.String() {
		t.Fatalf("failed test response EnvNoise line changed more than itself:\n%s\nvs\n%s", sbEnv.String(), sbBare.String())
	}
}

func TestPrintTests_SurfacesMatchNotices(t *testing.T) {
	render := func(tests ...models.TestResult) string {
		r := New(zap.NewNop(), &config.Config{DisableANSI: true}, nil, nil)
		var buf bytes.Buffer
		r.out = bufio.NewWriter(&buf)
		if err := r.printTests(context.Background(), tests); err != nil {
			t.Fatalf("printTests: %v", err)
		}
		return buf.String()
	}

	passed := models.TestResult{TestCaseID: "post-cluster-login-1", Name: "test-set-0", Status: models.TestStatusPassed}
	bare := render(passed)
	if strings.Contains(bare, "same token, signed again") {
		t.Fatalf("empty MatchNotices must not print notice line:\n%s", bare)
	}

	withNotice := passed
	withNotice.Result.MatchNotices = []string{"same token, signed again (body.token)"}
	const want = "  post-cluster-login-1: match notice: same token, signed again (body.token)\n"
	got := render(withNotice)
	if strings.Count(got, want) != 1 {
		t.Fatalf("report did not print MatchNotices line once:\n%s", got)
	}
	if status := strings.Index(got, "PASSED"); status < 0 || status > strings.Index(got, want) {
		t.Fatalf("MatchNotices line is not under PASSED status:\n%s", got)
	}
	if strings.Replace(got, want, "", 1) != bare {
		t.Fatalf("MatchNotices line changed more than itself:\n%s\nvs\n%s", got, bare)
	}
}
