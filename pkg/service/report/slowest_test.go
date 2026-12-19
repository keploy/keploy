package report

import (
	"bufio"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func timedResults(durs ...time.Duration) []models.TestResult {
	var out []models.TestResult
	for i, d := range durs {
		out = append(out, models.TestResult{
			TestCaseID: fmt.Sprintf("t-%02d", i+1),
			Status:     models.TestStatusPassed,
			TimeTaken:  d.String(),
		})
	}
	return out
}

func TestSlowestTests_RankingCapAndP95(t *testing.T) {
	var durs []time.Duration
	for i := 1; i <= 20; i++ {
		durs = append(durs, time.Duration(i*100)*time.Millisecond)
	}
	top, p95, timed := slowestTests(timedResults(durs...), 3)
	assert.Equal(t, 20, timed)
	require.Len(t, top, 3)
	assert.Equal(t, "t-20", top[0].name)
	assert.Equal(t, "t-19", top[1].name)
	assert.Equal(t, "t-18", top[2].name)
	assert.Equal(t, 2*time.Second, top[0].dur)
	// Nearest-rank p95 over 20: rank ceil(0.95*20) = 19 -> 1900ms.
	assert.Equal(t, 1900*time.Millisecond, p95)

	// n larger than the timed population caps at the population.
	top, _, _ = slowestTests(timedResults(durs...), 99)
	assert.Len(t, top, 20)

	// n <= 0 yields no list, but the percentile still computes.
	top, p95, timed = slowestTests(timedResults(durs...), 0)
	assert.Empty(t, top)
	assert.Equal(t, 1900*time.Millisecond, p95)
	assert.Equal(t, 20, timed)
}

func TestSlowestTests_TiesAndUntimedExclusion(t *testing.T) {
	tests := []models.TestResult{
		{TestCaseID: "t-bravo", Status: models.TestStatusPassed, TimeTaken: "1s"},
		{TestCaseID: "t-alpha", Status: models.TestStatusFailed, TimeTaken: "1s"},
		{TestCaseID: "t-empty", Status: models.TestStatusPassed, TimeTaken: ""},
		{TestCaseID: "t-garbage", Status: models.TestStatusPassed, TimeTaken: "soon"},
		{TestCaseID: "t-charlie", Status: models.TestStatusPassed, TimeTaken: "500ms"},
	}
	top, p95, timed := slowestTests(tests, 5)
	assert.Equal(t, 3, timed, "empty and unparseable TimeTaken are excluded")
	require.Len(t, top, 3)
	// Equal durations break ties by test-case ID ascending.
	assert.Equal(t, "t-alpha", top[0].name)
	assert.Equal(t, "t-bravo", top[1].name)
	assert.Equal(t, "t-charlie", top[2].name)
	// p95 over [500ms, 1s, 1s]: rank ceil(0.95*3) = 3 -> 1s.
	assert.Equal(t, time.Second, p95)

	top, p95, timed = slowestTests(nil, 5)
	assert.Empty(t, top)
	assert.Zero(t, p95)
	assert.Zero(t, timed)
}

func TestPrintSummary_SlowestSection(t *testing.T) {
	reports := map[string]*models.TestReport{
		"test-set-0": {Total: 4, Success: 3, Failure: 1, Tests: []models.TestResult{
			{TestCaseID: "t-fast", Status: models.TestStatusPassed, TimeTaken: "100ms"},
			{TestCaseID: "t-slow", Status: models.TestStatusFailed, TimeTaken: "2s"},
			{TestCaseID: "t-mid", Status: models.TestStatusPassed, TimeTaken: "1s"},
			{TestCaseID: "t-untimed", Status: models.TestStatusPassed},
		}},
	}

	run := func(t *testing.T, slowest int) string {
		t.Helper()
		cfg := &config.Config{DisableANSI: true}
		cfg.Report.Slowest = slowest
		r := New(zap.NewNop(), cfg, nil, nil)
		var buf strings.Builder
		r.out = bufio.NewWriter(&buf)
		require.NoError(t, r.printSummary(reports))
		return buf.String()
	}

	out := run(t, 2)
	assert.Contains(t, out, "SLOWEST TESTS:")
	assert.Contains(t, out, "p95 test latency 2.00 s over 3 timed test(s)")
	slowIdx := strings.Index(out, "t-slow")
	midIdx := strings.Index(out, "t-mid")
	require.GreaterOrEqual(t, slowIdx, 0)
	require.Greater(t, midIdx, slowIdx, "slowest entry must print before the runner-up")
	assert.NotContains(t, out, "t-fast", "only the top 2 are listed")
	assert.NotContains(t, out, "t-untimed", "untimed tests never rank")

	out = run(t, 0)
	assert.NotContains(t, out, "SLOWEST TESTS:", "slowest=0 (default) prints nothing extra")
}
