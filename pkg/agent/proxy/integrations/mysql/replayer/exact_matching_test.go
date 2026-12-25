package replayer

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

type exactMatchingOnlyMySQLDb struct {
	*fakeMockDb
	exactMatching  bool
	deleteReturns  bool
	updateReturns  bool
	markUsedCalled int
}

func (d *exactMatchingOnlyMySQLDb) ExactMatchingArmed() bool { return d.exactMatching }

func (d *exactMatchingOnlyMySQLDb) DeleteFilteredMock(models.Mock) bool { return d.deleteReturns }

func (d *exactMatchingOnlyMySQLDb) UpdateUnFilteredMock(*models.Mock, *models.Mock) bool {
	return d.updateReturns
}

func (d *exactMatchingOnlyMySQLDb) MarkMockAsUsed(models.Mock) bool {
	d.markUsedCalled++
	return true
}

// TestExactMatchingWithoutExactViewRefusesDifferentStatementAndPreventsDoubleServe
// verifies that arming exact matching via ExactMatchingReader (without
// ExactServing / an exact view, as in keploy mock replay):
//  1. refuses a same-shape DML on another table that lenient scoring serves
//     when ExactMatching is off (verified by negative control);
//  2. refuses a SELECT with a drifted inline literal that lenient scoring
//     serves when ExactMatching is off (verified by negative control), while
//     serving the exact recorded query;
//  3. does NOT fall through to usedOrRefused/MarkMockAsUsed when DeleteFilteredMock
//     and UpdateUnFilteredMock both return false for an already-consumed per-test
//     mock (preventing concurrent double-serve);
//  4. blocks drifted-literal DML windowReclaim and RecordWindowAlternatives
//     multi-hop linking under ExactMatching (with lax negative control);
//  5. admits older-format COM_STMT_EXECUTE reclaimable recordings lacking
//     StoredQuery() via gate.recordedQuery(cand, expectedQuery) under strict
//     enforcement with query attributes.
func TestExactMatchingWithoutExactViewRefusesDifferentStatementAndPreventsDoubleServe(t *testing.T) {
	if !provenswitch.ExactMatchingFor(provenswitch.ProtocolMySQL) {
		t.Skip("mysql strict exact matching is currently off in provenswitch.ExactMatchingFor")
	}
	logger := zap.NewNop()
	base := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)

	t.Run("same_shape_dml_different_table_served_lax_refused_exact", func(t *testing.T) {
		const recordedSQL = "INSERT INTO accounts (slug) VALUES ('acme')"
		const differentSQL = "INSERT INTO invoices (slug) VALUES ('acme')"
		for _, exact := range []bool{false, true} {
			m := readbackMock("mock-dml-1", recordedSQL, "ok=1", base)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = true
			db := &exactMatchingOnlyMySQLDb{
				fakeMockDb:    &fakeMockDb{perTest: []*models.Mock{m}},
				exactMatching: exact,
				deleteReturns: true,
			}
			if integrations.ExactServing(db) {
				t.Fatal("exactMatchingOnlyMySQLDb must report ExactServing == false")
			}
			resp, ok, _, err := matchCommand(context.Background(), logger, comQueryReq(differentSQL), db, newDecodeCtx(), nil, nil)
			if exact {
				if err != nil || ok || resp != nil {
					t.Fatalf("exact=true: different-table DML must be refused, got ok=%v resp=%v err=%v", ok, resp, err)
				}
			} else {
				if err != nil || !ok || resp == nil || resp.Payload != "ok=1" {
					t.Fatalf("exact=false negative control: different-table DML must serve leniently, got ok=%v resp=%v err=%v", ok, resp, err)
				}
			}
		}
	})

	t.Run("select_drifted_literal_served_lax_refused_exact_and_exact_served", func(t *testing.T) {
		const recordedSQL = "SELECT id FROM accounts WHERE slug = 'acme'"
		const driftedSQL = "SELECT id FROM accounts WHERE slug = 'beta'"
		for _, exact := range []bool{false, true} {
			m := readbackMock("mock-sel-1", recordedSQL, "row=1", base)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = true
			db := &exactMatchingOnlyMySQLDb{
				fakeMockDb:    &fakeMockDb{perTest: []*models.Mock{m}},
				exactMatching: exact,
				deleteReturns: true,
			}
			resp, ok, _, err := matchCommand(context.Background(), logger, comQueryReq(driftedSQL), db, newDecodeCtx(), nil, nil)
			if exact {
				if err != nil || ok || resp != nil {
					t.Fatalf("exact=true: drifted-literal SELECT must be refused, got ok=%v resp=%v err=%v", ok, resp, err)
				}
				resp, ok, _, err = matchCommand(context.Background(), logger, comQueryReq(recordedSQL), db, newDecodeCtx(), nil, nil)
				if err != nil || !ok || resp == nil || resp.Payload != "row=1" {
					t.Fatalf("exact=true: identical SELECT must be served, got ok=%v resp=%v err=%v", ok, resp, err)
				}
			} else {
				if err != nil || !ok || resp == nil || resp.Payload != "row=1" {
					t.Fatalf("exact=false negative control: drifted-literal SELECT must serve leniently, got ok=%v resp=%v err=%v", ok, resp, err)
				}
			}
		}
	})

	t.Run("already_consumed_per_test_mock_is_not_double_served", func(t *testing.T) {
		m := readbackMock("mock-consumed-1", "SELECT id FROM accounts WHERE id = 1", "row=1", base)
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.IsFiltered = true

		// First consume succeeds through DeleteFilteredMock on an armed store
		// without an exact view; once deleted, a second consume fails closed
		// without calling MarkMockAsUsed (which would double-serve it).
		first := &exactMatchingOnlyMySQLDb{
			fakeMockDb:    &fakeMockDb{},
			exactMatching: true,
			deleteReturns: true,
			updateReturns: false,
		}
		if ok := updateMock(context.Background(), logger, m, first, nil); !ok {
			t.Fatal("first consume on armed store must succeed through DeleteFilteredMock")
		}
		if first.markUsedCalled != 0 {
			t.Fatalf("first consume called MarkMockAsUsed %d times; want 0", first.markUsedCalled)
		}

		second := &exactMatchingOnlyMySQLDb{
			fakeMockDb:    &fakeMockDb{},
			exactMatching: true,
			deleteReturns: false,
			updateReturns: false,
		}
		if ok := updateMock(context.Background(), logger, m, second, nil); ok {
			t.Fatal("second consume must fail closed when DeleteFilteredMock and UpdateUnFilteredMock fail without an exact view")
		}
		if second.markUsedCalled != 0 {
			t.Fatalf("MarkMockAsUsed called %d times; want 0 when ExactServing is false", second.markUsedCalled)
		}
	})

	t.Run("window_reclaim_drifted_dml_and_alts_served_lax_refused_exact", func(t *testing.T) {
		const recordedSQL = "INSERT INTO accounts (slug) VALUES ('acme')"
		const driftedSQL = "INSERT INTO accounts (slug) VALUES ('beta')"
		winStart := base.Add(-time.Second)
		winEnd := base.Add(10 * time.Second)
		for _, exact := range []bool{false, true} {
			reclaimable := readbackMock("mock-dml-reclaim", recordedSQL, "ok=1", base)
			reclaimable.TestModeInfo.Lifetime = models.LifetimePerTest
			reclaimable.TestModeInfo.IsFiltered = true

			db := &reclaimExactMatchingMySQLDb{
				exactMatchingOnlyMySQLDb: &exactMatchingOnlyMySQLDb{
					fakeMockDb:    &fakeMockDb{winStart: winStart, winEnd: winEnd},
					exactMatching: exact,
					deleteReturns: true,
				},
				reclaimable: []*models.Mock{reclaimable},
			}
			// 1. Direct drifted-literal DML reclaim check.
			resp, ok, _, err := matchCommand(context.Background(), logger, comQueryReq(driftedSQL), db, newDecodeCtx(), nil, nil)
			if exact {
				if err != nil || ok || resp != nil {
					t.Fatalf("exact=true: drifted-literal DML windowReclaim must be refused, got ok=%v resp=%v err=%v", ok, resp, err)
				}
			} else {
				if err != nil || !ok || resp == nil || resp.Payload != "ok=1" {
					t.Fatalf("exact=false negative control: drifted-literal DML windowReclaim must serve, got ok=%v resp=%v err=%v", ok, resp, err)
				}
			}

			// 2. RecordWindowAlternatives multi-hop linking check: with WindowOwnership
			// active (pointOwnerRank != 0), a drifted un-noised reclaimable copy must
			// NOT be linked under ExactMatching=true, and MUST be linked under ExactMatching=false.
			liveMatch := readbackMock("mock-dml-live", recordedSQL, "ok=1", base.Add(time.Second))
			liveMatch.TestModeInfo.Lifetime = models.LifetimePerTest
			liveMatch.TestModeInfo.IsFiltered = true
			liveMatch.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
			db2 := &reclaimExactMatchingMySQLDb{
				exactMatchingOnlyMySQLDb: &exactMatchingOnlyMySQLDb{
					fakeMockDb:    &fakeMockDb{perTest: []*models.Mock{liveMatch}, winStart: winStart, winEnd: winEnd},
					exactMatching: exact,
					deleteReturns: true,
				},
				reclaimable: []*models.Mock{reclaimable},
			}
			_, ok, _, err = matchCommand(context.Background(), logger, comQueryReq(driftedSQL), db2, newDecodeCtx(), nil, nil)
			if err != nil || !ok {
				t.Fatalf("exact=%v: noise-excused DML should match liveMatch, got ok=%v err=%v", exact, ok, err)
			}
			if exact && len(db2.recordedAlts) != 0 {
				t.Fatalf("exact=true: RecordWindowAlternatives must NOT link drifted un-noised reclaimable DML, got %d alts", len(db2.recordedAlts))
			}
			if !exact && len(db2.recordedAlts) != 1 {
				t.Fatalf("exact=false negative control: RecordWindowAlternatives must link reclaimable DML, got %d alts", len(db2.recordedAlts))
			}
		}
	})

	t.Run("older_stmt_execute_reclaim_and_alts_without_stored_query", func(t *testing.T) {
		const reads = "SELECT ? AS k, mysql_query_attribute_string('tenant') AS t"
		tenant := func(v string) mysql.Parameter {
			return mysql.Parameter{Type: uint16(mysql.FieldTypeString), Name: "tenant", Value: v}
		}
		winStart := base.Add(-time.Second)
		winEnd := base.Add(10 * time.Second)
		prep := preparedMock("mock-prep-old", "0", 1, reads, base.Add(-2*time.Second))
		prep.Spec.MySQLResponses[0].Message.(*mysql.StmtPrepareOkPacket).NumParams = 1

		// Older recording: StoredQuery() == "" (resolved via prep on connID "0").
		oldReclaim := executedMock("mock-old-reclaim", 1, base, "row=old", "", "k1")
		oldReclaim.TestModeInfo.Lifetime = models.LifetimePerTest
		oldReclaim.TestModeInfo.IsFiltered = true
		withAttrs(oldReclaim.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket), tenant("acme"))
		if got := oldReclaim.Spec.MySQLRequests[0].StoredQuery(); got != "" {
			t.Fatalf("fixture must have empty StoredQuery(), got %q", got)
		}

		req := liveExecute("k1")
		withAttrs(req.Message.(*mysql.StmtExecutePacket), tenant("acme"))
		dctx := newDecodeCtx()
		dctx.StmtIDToQuery[33] = reads
		dctx.PreparedStatements[33] = &mysql.StmtPrepareOkPacket{StatementID: 33, NumParams: 1}
		ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "0")
		strictEng := mocknoise.New(mysqlNoiseAdapter{}, false, true)

		// 1. Direct windowReclaim must admit the older StoredQuery()=="" recording.
		db := &reclaimExactMatchingMySQLDb{
			exactMatchingOnlyMySQLDb: &exactMatchingOnlyMySQLDb{
				fakeMockDb:    &fakeMockDb{session: []*models.Mock{prep}, winStart: winStart, winEnd: winEnd},
				exactMatching: true,
				deleteReturns: true,
			},
			reclaimable: []*models.Mock{oldReclaim},
		}
		resp, ok, _, err := matchCommand(ctx, logger, req, db, dctx, strictEng, nil)
		if err != nil || !ok || resp == nil || resp.Payload != "row=old" {
			t.Fatalf("older StoredQuery==\"\" COM_STMT_EXECUTE must be admitted by windowReclaim under strict gate, got ok=%v resp=%v err=%v", ok, resp, err)
		}

		// 2. RecordWindowAlternatives must link the older StoredQuery()=="" recording.
		liveExecMock := executedMock("mock-live-exec", 1, base.Add(time.Second), "row=old", reads, "k1")
		liveExecMock.TestModeInfo.Lifetime = models.LifetimePerTest
		liveExecMock.TestModeInfo.IsFiltered = true
		withAttrs(liveExecMock.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket), tenant("acme"))
		db2 := &reclaimExactMatchingMySQLDb{
			exactMatchingOnlyMySQLDb: &exactMatchingOnlyMySQLDb{
				fakeMockDb:    &fakeMockDb{perTest: []*models.Mock{liveExecMock}, session: []*models.Mock{prep}, winStart: winStart, winEnd: winEnd},
				exactMatching: true,
				deleteReturns: true,
			},
			reclaimable: []*models.Mock{oldReclaim},
		}
		resp, ok, _, err = matchCommand(ctx, logger, req, db2, dctx, strictEng, nil)
		if err != nil || !ok || resp == nil || resp.Payload != "row=old" {
			t.Fatalf("liveExecMock must match under strict gate, got ok=%v resp=%v err=%v", ok, resp, err)
		}
		if len(db2.recordedAlts) != 1 || db2.recordedAlts[0].Name != "mock-old-reclaim" {
			t.Fatalf("RecordWindowAlternatives must link older StoredQuery==\"\" recording, got %+v", db2.recordedAlts)
		}
	})
}

type reclaimExactMatchingMySQLDb struct {
	*exactMatchingOnlyMySQLDb
	reclaimable  []*models.Mock
	recordedAlts []*models.Mock
}

var (
	_ integrations.WindowReclaim   = (*reclaimExactMatchingMySQLDb)(nil)
	_ integrations.WindowOwnership = (*reclaimExactMatchingMySQLDb)(nil)
)

func (d *reclaimExactMatchingMySQLDb) RecordWindowAlternatives(_ *models.Mock, _, _ time.Time, alts []*models.Mock) {
	d.recordedAlts = append(d.recordedAlts, alts...)
}

func (d *reclaimExactMatchingMySQLDb) ReclaimableInWindow(_, _ time.Time) []*models.Mock {
	return d.reclaimable
}

func (d *reclaimExactMatchingMySQLDb) CommitWindowReclaim(reclaimed *models.Mock, _, _ time.Time) (*models.Mock, bool) {
	return reclaimed, reclaimed != nil
}

func (d *reclaimExactMatchingMySQLDb) OwnerTestWindow(t time.Time) (models.TestWindow, bool, bool) {
	// Return a narrower overlapping recorded window so pointOwnerRank returns 2
	// (owned by another overlapping window), exercising RecordWindowAlternatives.
	w := models.TestWindow{Start: d.winStart.Add(500 * time.Millisecond), End: d.winEnd}
	if !t.Before(d.winStart) && !t.After(d.winEnd) {
		return w, true, true
	}
	return models.TestWindow{}, false, false
}

func (d *reclaimExactMatchingMySQLDb) OwnerTestWindowSpan(start, end time.Time) (models.TestWindow, bool) {
	w := models.TestWindow{Start: d.winStart, End: d.winEnd}
	if !start.Before(d.winStart) && !end.After(d.winEnd) {
		return w, true
	}
	return models.TestWindow{}, false
}

func (d *reclaimExactMatchingMySQLDb) EdgeOwnerWindow(*models.Mock) (models.TestWindow, bool) {
	return models.TestWindow{}, false
}
