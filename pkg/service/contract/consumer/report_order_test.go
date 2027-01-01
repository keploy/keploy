package consumer

import (
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// captureReport returns what the consumer report prints for scores.
func captureReport(t *testing.T, scores map[string]map[string]map[string]models.SchemaInfo) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	old := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = old }()

	// Read while the report is written, so a full pipe cannot block it.
	out := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		out <- string(b)
	}()

	s := &consumer{logger: zap.NewNop(), config: &config.Config{}}
	summary, err := s.ValidateMockAgainstTests(scores, nil)
	if err == nil {
		generateSummaryTable(summary)
	}
	_ = w.Close()
	report := <-out
	require.NoError(t, err)
	return report
}

// TestReport_IsPrintedInAStableOrder checks that identical input prints an
// identical report, sorted by service, then mock set, then mock name.
func TestReport_IsPrintedInAStableOrder(t *testing.T) {
	scores := map[string]map[string]map[string]models.SchemaInfo{}
	var want []string
	for _, service := range []string{"svc-a", "svc-b"} {
		scores[service] = map[string]map[string]models.SchemaInfo{}
		for _, set := range []string{"set-0", "set-1"} {
			scores[service][set] = map[string]models.SchemaInfo{}
			for _, name := range []string{"mock-a", "mock-b"} {
				var mock models.OpenAPI
				mock.Info.Title = name
				// Score 1.0 is a passed mock, so every mock prints a Validating line.
				scores[service][set][name] = models.SchemaInfo{
					Score:     1.0,
					TestSetID: "test-set-0",
					Name:      "test-" + name,
					Data:      mock,
				}
				want = append(want, "("+set+")/"+name+" for (test-set-0)/test-"+name)
			}
		}
	}

	first := captureReport(t, scores)

	rest := first
	for _, line := range want {
		i := strings.Index(rest, line)
		require.GreaterOrEqual(t, i, 0, "%s is missing or out of order in:\n%s", line, first)
		rest = rest[i+len(line):]
	}
	require.Less(t, strings.Index(first, "svc-a"), strings.Index(first, "svc-b"))

	for i := 0; i < 50; i++ {
		require.Equal(t, first, captureReport(t, scores), "run %d printed a different report", i)
	}
}
