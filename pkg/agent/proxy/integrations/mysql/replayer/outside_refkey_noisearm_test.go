package replayer

import (
	"context"
	"fmt"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQL_OutsideRefusalKeyDistinguishesUnknownDBAndUser verifies that a
// connection whose database or user is unknown does not share a cached outside
// refusal with a connection that has no database or user selected.
func TestMySQL_OutsideRefusalKeyDistinguishesUnknownDBAndUser(t *testing.T) {
	db := &scaleGuardMockDb{gen: 1, rev: 1}
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: comQuery},
			Message: &mysql.QueryPacket{Query: "SELECT missing_col FROM missing_tbl WHERE id = 999"},
		},
	}
	dcUnknownDB := &wire.DecodeContext{DatabaseUnknown: true}
	dcEmptyDB := &wire.DecodeContext{DatabaseUnknown: false}
	kUnknownDB, okA := buildMySQLOutsideRefusalKey(db, req, dcUnknownDB, false)
	kEmptyDB, okB := buildMySQLOutsideRefusalKey(db, req, dcEmptyDB, false)
	if !okA || !okB {
		t.Fatalf("expected valid outside refusal keys, got okA=%v okB=%v", okA, okB)
	}
	if kUnknownDB == kEmptyDB {
		t.Fatalf("outside refusal key must distinguish DatabaseUnknown=true from DatabaseUnknown=false")
	}

	dcUnknownUser := &wire.DecodeContext{UsernameUnknown: true}
	dcEmptyUser := &wire.DecodeContext{UsernameUnknown: false}
	kUnknownUser, okC := buildMySQLOutsideRefusalKey(db, req, dcUnknownUser, false)
	kEmptyUser, okD := buildMySQLOutsideRefusalKey(db, req, dcEmptyUser, false)
	if !okC || !okD {
		t.Fatalf("expected valid outside refusal keys for user check, got okC=%v okD=%v", okC, okD)
	}
	if kUnknownUser == kEmptyUser {
		t.Fatalf("outside refusal key must distinguish UsernameUnknown=true from UsernameUnknown=false")
	}
}

// TestMySQL_ShapeNoiseStateRearmsAfterRestage verifies that
// mysqlShapeNoiseState clears its armed flag when a restage callback fires so
// subsequent sets also drop their cached shape-noise maps on restage.
func TestMySQL_ShapeNoiseStateRearmsAfterRestage(t *testing.T) {
	db := &scaleGuardMockDb{gen: 1, rev: 1}
	st := &mysqlShapeNoiseState{
		built:      true,
		builtKey:   1,
		shapeNoise: map[mysqlWriteShapeKey]map[string][]string{{}: {"body": {"x"}}},
	}
	st.armWhenRestaged(db)
	if !db.fireRestaged(mysqlShapeNoiseSlot{}) {
		t.Fatalf("expected first restage hook to be registered")
	}
	st.mu.Lock()
	armedAfterFirst := st.armed
	st.mu.Unlock()
	if armedAfterFirst {
		t.Fatalf("mysqlShapeNoiseState.armed must reset to false after restage callback")
	}

	// Second set populates and arms again; second restage must drop it too.
	st.mu.Lock()
	st.built = true
	st.builtKey = 2
	st.shapeNoise = map[mysqlWriteShapeKey]map[string][]string{{}: {"body": {"y"}}}
	st.mu.Unlock()
	st.armWhenRestaged(db)
	if !db.fireRestaged(mysqlShapeNoiseSlot{}) {
		t.Fatalf("expected second restage hook to be registered after re-arm")
	}
	st.mu.Lock()
	builtAfterSecond := st.built
	mapAfterSecond := st.shapeNoise
	st.mu.Unlock()
	if builtAfterSecond || mapAfterSecond != nil {
		t.Fatalf("second restage did not drop mysqlShapeNoiseState (built=%v len=%d)", builtAfterSecond, len(mapAfterSecond))
	}
}

type hiddenBgSharedReadsDb struct {
	*scaleGuardMockDb
	hiddenSession []*models.Mock
	fullSession   []*models.Mock
	sharedGen     integrations.SharedGen
}

func (d *hiddenBgSharedReadsDb) GetStartupMocks() ([]*models.Mock, error) {
	return d.hiddenSession, nil
}

func (d *hiddenBgSharedReadsDb) GetSessionScopedMocks() ([]*models.Mock, error) {
	return nil, nil
}

func (d *hiddenBgSharedReadsDb) StagingGeneration() uint64                  { return 1 }
func (d *hiddenBgSharedReadsDb) StagingGenerationByKind(models.Kind) uint64 { return 1 }
func (d *hiddenBgSharedReadsDb) MockSpent(string) bool                      { return false }

func (d *hiddenBgSharedReadsDb) SharedGeneration(models.Kind) (integrations.SharedGen, bool) {
	return d.sharedGen, true
}

func (d *hiddenBgSharedReadsDb) SharedMocks() ([]*models.Mock, []*models.Mock, bool) {
	return nil, d.fullSession, true
}

func (d *hiddenBgSharedReadsDb) OwnedUnanswered() ([]*models.Mock, bool) { return nil, false }

func (d *hiddenBgSharedReadsDb) OwnedRecordings() (uint64, []*models.Mock, bool) {
	return 0, nil, false
}

func (d *hiddenBgSharedReadsDb) OwnedUnansweredAt(uint64, []int) ([]int, bool) { return nil, false }

var _ integrations.SharedReads = (*hiddenBgSharedReadsDb)(nil)

// TestMySQL_SessionShapeSnapshotUsesSharedMocksNotHiddenReads verifies that
// getMySQLSessionShapeSnapshot builds and caches the open test's session shape
// index from SharedMocks (unhidden) rather than GetStartupMocks /
// GetSessionScopedMocks (which drop background mocks when a repeated own call
// hides the background).
func TestMySQL_SessionShapeSnapshotUsesSharedMocksNotHiddenReads(t *testing.T) {
	mkQuery := func(name, q string) *models.Mock {
		return &models.Mock{
			Kind: models.MySQL,
			Name: name,
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimeSession,
			},
			Spec: models.MockSpec{
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: comQuery},
						Message: &mysql.QueryPacket{Query: q},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: "OK"},
						Message: &mysql.OKPacket{AffectedRows: 1},
					},
				}},
			},
		}
	}
	const pollSQL = "SELECT id FROM jobs WHERE run_at <= '2026-12-25 12:00:00'"
	bgPoll := mkQuery("bg-poll", pollSQL)
	hidden := make([]*models.Mock, 0, 20)
	for i := 0; i < 20; i++ {
		hidden = append(hidden, mkQuery(fmt.Sprintf("sess-%02d", i), fmt.Sprintf("SELECT %d", i+1)))
	}
	full := append(append([]*models.Mock(nil), hidden...), bgPoll)

	db := &hiddenBgSharedReadsDb{
		scaleGuardMockDb: &scaleGuardMockDb{gen: 1, rev: 1},
		hiddenSession:    hidden,
		fullSession:      full,
		sharedGen:        integrations.SharedGen{View: 7, Store: 3},
	}

	snap := getMySQLSessionShapeSnapshot(db, "T1")
	if snap == nil {
		t.Fatalf("expected non-nil session shape snapshot")
	}
	first, list := snap.lookup(mysqlOutsideIdxQuery, pollSQL, nil)
	if first == nil && len(list) == 0 {
		t.Fatalf("session shape snapshot omitted bg-poll (built from hidden reads instead of SharedMocks)")
	}
}

type secondLookProbeDb struct {
	*scaleGuardMockDb
	mocks []*models.Mock
}

func (d *secondLookProbeDb) GetSessionMocks() ([]*models.Mock, error)       { return d.mocks, nil }
func (d *secondLookProbeDb) GetStartupMocks() ([]*models.Mock, error)       { return d.mocks, nil }
func (d *secondLookProbeDb) GetSessionScopedMocks() ([]*models.Mock, error) { return nil, nil }
func (d *secondLookProbeDb) OutsideTestPool(models.Kind) ([]*models.Mock, bool) {
	return d.mocks, true
}
func (d *secondLookProbeDb) IsOutsideTestWindow() bool { return true }
func (d *secondLookProbeDb) ExactMatching() bool       { return true }
func (d *secondLookProbeDb) ExactServing() bool        { return true }

// TestMySQL_UnrecordedSingleSysVarReadFromProbe_SecondLook verifies that when
// an outside-of-test second look runs through the query-shape fast path without
// loading the full pool, an unrecorded single system-variable read loads the
// pool and resolves the value from the recorded connection-setup probe.
func TestMySQL_UnrecordedSingleSysVarReadFromProbe_SecondLook(t *testing.T) {
	probe := probeMockPool()[0]
	probe.Name = "conn-probe-sl"
	probe.TestModeInfo.Lifetime = models.LifetimeSession
	probe.Spec.MySQLRequests = []mysql.Request{{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: comQuery},
			Message: &mysql.QueryPacket{Query: "SELECT @@session.auto_increment_increment AS auto_increment_increment, @@transaction_isolation AS transaction_isolation, @@sql_mode AS sql_mode"},
		},
	}}
	mocks := []*models.Mock{probe}
	for i := 0; i < 10; i++ {
		mocks = append(mocks, &models.Mock{
			Kind: models.MySQL,
			Name: fmt.Sprintf("sl-filler-%02d", i),
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimeSession,
			},
			Spec: models.MockSpec{
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: comQuery},
						Message: &mysql.QueryPacket{Query: fmt.Sprintf("SELECT v_%d FROM cfg_%d WHERE id = %d", i, i, i+1)},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: "OK"},
						Message: &mysql.OKPacket{AffectedRows: 1},
					},
				}},
			},
		})
	}
	db := &secondLookProbeDb{
		scaleGuardMockDb: &scaleGuardMockDb{gen: 1, rev: 1},
		mocks:            mocks,
	}
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: comQuery},
			Message: &mysql.QueryPacket{Query: "SELECT @@session.transaction_isolation"},
		},
	}
	resp, ok, miss, err := matchCommandWith(context.Background(), zap.NewNop(), req, db, deprecateEOFContext(), nil, nil, matchOptions{
		outsideSecondLook: true,
	})
	if err != nil || !ok || resp == nil {
		t.Fatalf("second look single sysvar read failed: ok=%v resp=%v err=%v miss=%+v", ok, resp, err, miss)
	}
	trs, okTRS := resp.Message.(*mysql.TextResultSet)
	if !okTRS || trs == nil || len(trs.Rows) == 0 || len(trs.Rows[0].Values) == 0 || trs.Rows[0].Values[0].Value != "REPEATABLE-READ" {
		t.Fatalf("second look single sysvar read returned wrong value: %+v", resp.Message)
	}
}
