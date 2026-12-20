package replay

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
)

// noAnswerSet is the recording the replay hold rows use: eight tests,
// each recorded in its own 2 s window 10 s apart, test-7 the one whose request
// gets no answer.
type noAnswerSet struct {
	passed                           *models.Mock
	inWindowSession, inWindowPerTest *models.Mock
	mapped                           *models.Mock
	orphan                           *models.Mock
	inFlight                         *models.Mock
	carriedOver                      *models.Mock
}

func (s noAnswerSet) all() []*models.Mock {
	return []*models.Mock{s.passed, s.inWindowSession, s.inWindowPerTest, s.mapped, s.orphan, s.inFlight, s.carriedOver}
}

const (
	noAnswerCarryOverOp = "CarryOver"
	noAnswerPushOp      = "Push"
)

func noAnswerOp(m *models.Mock) string {
	if m.Spec.HTTPReq != nil {
		return strings.TrimPrefix(m.Spec.HTTPReq.URL, "http://orders.internal/v1/")
	}
	return strings.TrimPrefix(m.Spec.Metadata["operation"], "/orders.Orders/")
}

func registerNoAnswerCarryOver(t *testing.T) {
	t.Helper()
	carry := func(m *models.Mock) bool { return noAnswerOp(m) == noAnswerCarryOverOp }
	t.Cleanup(models.RegisterCarryOver(models.GRPC_EXPORT, carry))
	t.Cleanup(models.RegisterCarryOver(models.HTTP, carry))
	t.Cleanup(models.RegisterStagingNeed(models.GRPC_EXPORT, models.StagingNeed{
		Use:   models.StagingWithStartup,
		Match: func(m *models.Mock) bool { return noAnswerOp(m) == noAnswerPushOp },
	}))
}

func statedPerTest(m *models.Mock) *models.Mock {
	m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
	return m
}

func noAnswerHoldMock(kind models.Kind, op string, at time.Time) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Kind:    kind,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
	}
	switch kind {
	case models.GRPC_EXPORT:
		m.Spec.Metadata["destAddr"], m.Spec.Metadata["operation"] = "orders.internal:50051", "/orders.Orders/"+op
		m.Spec.GRPCReq, m.Spec.GRPCResp = &models.GrpcReq{}, &models.GrpcResp{}
	default:
		m.Spec.HTTPReq = &models.HTTPReq{Method: "GET", URL: "http://orders.internal/v1/" + op, ProtoMajor: 1, ProtoMinor: 1}
		m.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, StatusMessage: "OK", Body: `{"ok":true}`}
	}
	return m
}

type failingReads struct {
	*mockdb.MockYaml
	fail *atomic.Bool
}

var errMockFileUnreadable = errors.New("the mock file is unreadable")

func (f failingReads) GetFilteredMocks(ctx context.Context, set string, after, before time.Time, have, need map[string]bool) ([]*models.Mock, error) {
	if f.fail.Load() {
		return nil, errMockFileUnreadable
	}
	return f.MockYaml.GetFilteredMocks(ctx, set, after, before, have, need)
}

func (f failingReads) GetUnFilteredMocks(ctx context.Context, set string, after, before time.Time, have, need map[string]bool) ([]*models.Mock, error) {
	if f.fail.Load() {
		return nil, errMockFileUnreadable
	}
	return f.MockYaml.GetUnFilteredMocks(ctx, set, after, before, have, need)
}

func (f failingReads) GetTestSetMocks(ctx context.Context, set string, after, before time.Time, have, need map[string]bool) (models.TestSetMocks, error) {
	if f.fail.Load() {
		return models.TestSetMocks{}, errMockFileUnreadable
	}
	return f.MockYaml.GetTestSetMocks(ctx, set, after, before, have, need)
}

func (f failingReads) WalkTestSetMocks(ctx context.Context, set string, visit func(m *models.Mock, perTest, session bool)) error {
	if f.fail.Load() {
		return errMockFileUnreadable
	}
	return f.MockYaml.WalkTestSetMocks(ctx, set, visit)
}

func (f failingReads) IndexTestSetMocks(ctx context.Context, set string, after, before time.Time, have, need map[string]bool) (models.TestSetMocks, error) {
	if f.fail.Load() {
		return models.TestSetMocks{}, errMockFileUnreadable
	}
	return f.MockYaml.IndexTestSetMocks(ctx, set, after, before, have, need)
}

func noAnswerHoldRun(t *testing.T, format string, extra ...func(at noAnswerAt) *models.Mock) (*prRun, noAnswerSet, []*models.Mock, *atomic.Bool) {
	t.Helper()
	registerNoAnswerCarryOver(t)
	h := newPartialRunHarness(t, 8, 0)
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	at := func(s float64) time.Time { return base.Add(time.Duration(s * float64(time.Second))) }
	for i, tc := range h.cases {
		start := at(float64(10 * (i + 1)))
		tc.HTTPReq.Timestamp, tc.HTTPResp.Timestamp = start, start.Add(2*time.Second)
	}
	set := noAnswerSet{
		passed:          noAnswerHoldMock(models.HTTP, "passed", at(81)),
		inWindowSession: noAnswerHoldMock(models.HTTP, "window", at(71)),
		inWindowPerTest: noAnswerHoldMock(models.GRPC_EXPORT, "Window", at(71.5)),
		mapped:          noAnswerHoldMock(models.HTTP, "mapped", at(75)),
		orphan:          noAnswerHoldMock(models.HTTP, "orphan", at(65)),
		inFlight:        noAnswerHoldMock(models.GRPC_EXPORT, "InFlight", at(69.5)),
		carriedOver:     statedPerTest(noAnswerHoldMock(models.HTTP, noAnswerCarryOverOp, at(73))),
	}
	set.inFlight.Spec.ResTimestampMock = at(70.5)
	var extras []*models.Mock
	for _, mk := range extra {
		extras = append(extras, mk(at))
	}
	switch format {
	case "gob":
		t.Setenv("KEPLOY_MOCK_FORMAT", "gob")
	default:
		t.Setenv("KEPLOY_MOCK_FORMAT", "")
	}
	ys := mockdb.New(zap.NewNop(), h.replayer.config.Path, "mocks")
	for _, m := range append(set.all(), extras...) {
		if err := ys.InsertMock(context.Background(), m, "test-set-0"); err != nil {
			t.Fatalf("InsertMock: %v", err)
		}
	}
	if err := ys.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	fail := &atomic.Bool{}
	h.replayer.mockDB = failingReads{MockYaml: mockdb.New(zap.NewNop(), h.replayer.config.Path, "mocks"), fail: fail}
	h.mappings.onDisk = map[string][]models.MockEntry{"test-7": {{Name: set.mapped.Name, Kind: string(models.HTTP)}}}
	h.replayer.hookImpl = prHooks{consumed: []models.MockState{{Name: set.passed.Name, Kind: models.HTTP}}}
	h.replayer.config.Test.RemoveUnusedMocks = true
	h.replayer.config.Test.StrictMockWindow = true
	return h, set, extras, fail
}

type noAnswerAt = func(s float64) time.Time

func storedMockNames(t *testing.T, h *prRun) map[string]bool {
	t.Helper()
	set, err := mockdb.New(zap.NewNop(), h.replayer.config.Path, "mocks").GetTestSetMocks(context.Background(), "test-set-0", models.BaseTime, time.Now(), nil, nil)
	if err != nil {
		t.Fatalf("read the mock file back: %v", err)
	}
	names := map[string]bool{}
	for _, m := range append(set.AllPerTest, set.AllSession...) {
		names[m.Name] = true
	}
	return names
}

type sayingInstr struct {
	*prInstr
	said models.MockWindowsSaid
	ok   bool
}

func (s sayingInstr) AgentMockWindow() (models.MockWindowsSaid, bool) { return s.said, s.ok }
