// Package replay runs recorded test sets against an application.
package replay

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// The agent reports this exchange only after the last test's own read.
type genericEndHooks struct {
	prHooks
	late string
	err  error
}

func (h genericEndHooks) GetConsumedMocks(ctx context.Context) ([]models.MockState, error) {
	if models.SetEndRead(ctx) {
		if h.err != nil {
			return nil, h.err
		}
		return []models.MockState{{Name: h.late, Kind: models.GENERIC, Type: "config", Lifetime: models.LifetimeSession}}, nil
	}
	return nil, nil
}

// With no mappings.yaml, only a complete run can judge unused Generic
// exchanges. Even then a heartbeat recorded between tests has no owner.
func TestRunTestSetPruneGenericExchanges(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	const set = "test-set-0"
	const size = models.StartupMockTestCaseWindow + 2
	for _, tc := range []struct {
		name     string
		selected []string
		ignored  []string
		passed   int
		drainErr error
		prune    bool
	}{
		{name: "subset", selected: []string{"test-1"}, passed: 1},
		{name: "ignored last test", ignored: []string{fmt.Sprintf("test-%d", size)}, passed: size - 1},
		{name: "unread final consumption", passed: size, drainErr: errors.New("read failed")},
		{name: "full set", passed: size, prune: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, addr := t.TempDir(), prAppListener(t)
			store := mockdb.New(zap.NewNop(), dir, "mocks")
			// The per-test exchanges must be past the startup exemption.
			cases := make([]*models.TestCase, size)
			start := time.Now().UTC().Add(-time.Hour)
			for i := range cases {
				c := prTestCase(fmt.Sprintf("test-%d", i+1), addr)
				c.HTTPReq.Timestamp = start.Add(time.Duration(i) * time.Second)
				c.HTTPResp.Timestamp = c.HTTPReq.Timestamp.Add(100 * time.Millisecond)
				cases[i] = c
			}
			last := cases[len(cases)-1].HTTPReq.Timestamp
			preamble := insertGenericExchange(t, store, set, start.Add(-time.Second), models.MetadataLifetimeSession)
			heartbeat := insertGenericExchange(t, store, set, last.Add(-500*time.Millisecond), models.MetadataLifetimePerTest)
			owned := insertGenericExchange(t, store, set, last.Add(10*time.Millisecond), models.MetadataLifetimePerTest)
			late := insertGenericExchange(t, store, set, last.Add(20*time.Millisecond), models.MetadataLifetimePerTest)

			r := newDiskPruneRoundReplayer(t, dir, addr, set, &prTestDB{cases: cases}, store, cases, nil, zap.NewNop())
			r.config.Test.Mocking = true
			r.hookImpl = genericEndHooks{late: late, err: tc.drainErr}
			r.config.Test.SelectedTests = map[string][]string{set: tc.selected}
			if len(tc.ignored) > 0 {
				r.config.Test.IgnoredTests = map[string][]string{set: tc.ignored}
			}
			status, err := r.RunTestSet(t.Context(), set, "test-run-0", false)
			require.NoError(t, err)
			require.Equal(t, models.TestSetStatusPassed, status)
			require.Equal(t, tc.passed, r.reportDB.(*prReportDB).report.Success)
			got := readMockNamesFromDisk(t, dir, set)
			if tc.prune {
				require.Equal(t, []string{preamble, heartbeat, late}, got)
			} else {
				require.Equal(t, []string{preamble, heartbeat, owned, late}, got)
			}
		})
	}
}

func insertGenericExchange(t *testing.T, store *mockdb.MockYaml, set string, at time.Time, lifetime string) string {
	t.Helper()
	m := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "config", models.MetadataLifetimeKey: lifetime},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
			GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "utf-8", Data: "PING"}}}},
			GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "utf-8", Data: "PONG"}}}},
		},
	}
	require.NoError(t, store.InsertMock(t.Context(), m, set))
	return m.Name
}
