package integrations

import (
	"context"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

type shapeRefusalStructuralTestDB struct {
	*shapeRefusalTestDB
	stageGen      atomic.Uint64
	structGen     atomic.Uint64
	outsideRev    atomic.Uint64
	structOutRev  atomic.Uint64
	spentMockName atomic.Value
}

func newShapeRefusalStructuralTestDB() *shapeRefusalStructuralTestDB {
	d := &shapeRefusalStructuralTestDB{shapeRefusalTestDB: newShapeRefusalTestDB()}
	d.stageGen.Store(1)
	d.structGen.Store(1)
	d.outsideRev.Store(1)
	d.structOutRev.Store(1)
	return d
}

func (d *shapeRefusalStructuralTestDB) StagingGeneration() uint64 { return d.stageGen.Load() }
func (d *shapeRefusalStructuralTestDB) StagingGenerationByKind(models.Kind) uint64 {
	return d.stageGen.Load()
}
func (d *shapeRefusalStructuralTestDB) StructuralStagingGeneration() uint64 {
	return d.structGen.Load()
}
func (d *shapeRefusalStructuralTestDB) OutsidePoolRevision(models.Kind) uint64 {
	return d.outsideRev.Load()
}
func (d *shapeRefusalStructuralTestDB) OutsidePoolStructuralRevision(models.Kind) uint64 {
	return d.structOutRev.Load()
}
func (d *shapeRefusalStructuralTestDB) MockSpent(name string) bool {
	if v, ok := d.spentMockName.Load().(string); ok {
		return v == name
	}
	return false
}

// consumeOne simulates serving/consuming a recorded mock: non-structural
// OutsidePoolRevision and StagingGeneration advance while structural
// generations stay constant (the recorded set itself did not change).
func (d *shapeRefusalStructuralTestDB) consumeOne(name string) {
	d.spentMockName.Store(name)
	d.stageGen.Add(1)
	d.outsideRev.Add(1)
}

func TestShapeRefusalIndex_SurvivesConfirmedConsumeBuildsStayOne(t *testing.T) {
	db := newShapeRefusalStructuralTestDB()
	mocks := []*models.Mock{
		{Name: "zk-rec-1", Kind: models.HTTP},
		{Name: "zk-rec-2", Kind: models.HTTP},
	}
	var streamCalls atomic.Int64
	cfg := ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "ZK:SETDATA:/orders",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			streamCalls.Add(1)
			for _, m := range mocks {
				if !visit(m) {
					return nil
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
			return ShapeRefusalRecordingFacts{
				Name: m.Name,
				Keys: []ShapeRefusalKey{
					{Field: "body.email", Value: m.Name + "@recorded.example", Who: true},
				},
			}
		},
	}

	ResetShapeRefusalStatsForTest()

	// Step 1: Confirm one recorded write (builds index once) and consume it,
	// bumping OutsidePoolRevision + StagingGeneration as live replay does.
	res1 := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
	if res1.Err != nil || res1.Status != ShapeRefusalBuildComplete || res1.Index == nil {
		t.Fatalf("initial build failed: %+v", res1)
	}
	q1 := res1.Index.Query([]ShapeRefusalKey{{Field: "body.email", Value: "zk-rec-1@recorded.example", Who: true}}, true, nil)
	if q1.Outcome != ShapeRefusalHasCandidates || len(q1.CandidateNames) != 1 || q1.CandidateNames[0] != "zk-rec-1" {
		t.Fatalf("expected recorded WHO candidate zk-rec-1, got %+v", q1)
	}
	db.consumeOne("zk-rec-1")

	// Step 2: Refuse one never-recorded customer right after consuming a
	// recording. Because the recorded set itself did not change, builds MUST
	// stay 1 (0 rebuilds, 100% cache hit).
	res2 := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
	if res2.Err != nil || res2.Status != ShapeRefusalBuildComplete || res2.Index == nil {
		t.Fatalf("post-consume lookup failed: %+v", res2)
	}
	q2 := res2.Index.Query([]ShapeRefusalKey{{Field: "body.email", Value: "ghost@never-recorded.example", Who: true}}, true, nil)
	if q2.Outcome != ShapeRefusalDefinitelyNone {
		t.Fatalf("expected never-recorded WHO to refuse, got %+v", q2)
	}
	builds, hits := ShapeRefusalStatsForTest()
	if builds != 1 {
		t.Fatalf("shapeRefusalBuilds after confirm+consume+refuse = %d, want 1 (streamCalls=%d hits=%d)", builds, streamCalls.Load(), hits)
	}
	if hits < 1 {
		t.Fatalf("expected >=1 cache hit after consume, got builds=%d hits=%d", builds, hits)
	}
	if got := streamCalls.Load(); got != 1 {
		t.Fatalf("expected 1 stream pass across confirm+consume+refuse, got %d", got)
	}

	// Step 3: A genuine structural restage (OutsidePoolStructuralRevision /
	// StructuralStagingGeneration / WhenRestaged) must still invalidate and
	// rebuild cleanly.
	db.structGen.Add(1)
	db.structOutRev.Add(1)
	db.triggerRestage()
	res3 := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
	if res3.Err != nil || res3.Status != ShapeRefusalBuildComplete || res3.Index == nil {
		t.Fatalf("post-restage build failed: %+v", res3)
	}
	buildsAfter, _ := ShapeRefusalStatsForTest()
	if buildsAfter != 2 {
		t.Fatalf("expected rebuild after structural restage (builds=2), got %d", buildsAfter)
	}
}
