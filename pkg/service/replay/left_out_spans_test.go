package replay

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// leftOutTestDB is a TestDB that keeps the spans of the requests a set's
// recording left out (LeftOutWindowsReader). Any other TestDB call panics.
type leftOutTestDB struct {
	TestDB
	windows map[string][]models.TestWindow
	err     error
	asked   []string
}

func (d *leftOutTestDB) LeftOutWindows(_ context.Context, testSetID string) ([]models.TestWindow, error) {
	d.asked = append(d.asked, testSetID)
	return d.windows[testSetID], d.err
}

// A set with no mappings.yaml has its background recordings derived from the
// gaps between its test windows, and a request its recording left out leaves
// its calls in those gaps. The staging call hands the agent the spans the
// TestDB keeps of them (MockFilterParams.LeftOutWindows), so the derive leaves
// those calls out. A set with a mappings.yaml derives nothing, so they are not
// read for it; a TestDB that keeps none, or cannot read them, hands none.
// Mutation: drop the read, read it for a set with a mappings.yaml, or leave it
// out of the params, and a check fails.
func TestTheStagingCallHandsTheAgentTheLeftOutRequestsSpans(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	spans := []models.TestWindow{{Start: t0, End: t0.Add(21 * time.Millisecond)}}

	db := &leftOutTestDB{windows: map[string][]models.TestWindow{"s": spans}}
	r := newReplayerWithMappingDB(&shMappingDB{prMappingDB: &prMappingDB{}, mapping: nil})
	r.testDB = db
	shape := r.recordedSetShape(ctx, "s", nil)
	if !shape.deriveBackground {
		t.Fatalf("precondition: no mappings.yaml, yet the shape derives no background")
	}
	if !reflect.DeepEqual(shape.leftOut, spans) {
		t.Fatalf("no mappings.yaml: the shape holds left-out spans %v; want %v", shape.leftOut, spans)
	}
	f := &rearmInstr{}
	if err := newRearmReplayer(f).SendMockFilterParamsToAgent(ctx, []string{}, models.BaseTime, time.Now(), nil, nil, false, shape, nil); err != nil {
		t.Fatalf("send failed: %v", err)
	}
	f.mu.Lock()
	p := f.lastParams
	f.mu.Unlock()
	if !p.DeriveBackgroundFromWindows || !reflect.DeepEqual(p.LeftOutWindows, spans) {
		t.Fatalf("the staging call sent derive=%v left-out spans %v; want true, %v", p.DeriveBackgroundFromWindows, p.LeftOutWindows, spans)
	}

	withFile := newReplayerWithMappingDB(&shMappingDB{prMappingDB: &prMappingDB{}, mapping: &models.Mapping{}})
	fileDB := &leftOutTestDB{windows: map[string][]models.TestWindow{"s": spans}}
	withFile.testDB = fileDB
	if got := withFile.recordedSetShape(ctx, "s", nil).leftOut; got != nil || len(fileDB.asked) != 0 {
		t.Fatalf("a set with a mappings.yaml: shape left-out spans %v, reads %v; want none read", got, fileDB.asked)
	}

	unreadable := newReplayerWithMappingDB(&shMappingDB{prMappingDB: &prMappingDB{}, mapping: nil})
	unreadable.testDB = &leftOutTestDB{windows: map[string][]models.TestWindow{"s": spans}, err: errors.New("unreadable")}
	if got := unreadable.recordedSetShape(ctx, "s", nil).leftOut; got != nil {
		t.Fatalf("a TestDB that cannot read the spans handed %v; want none", got)
	}

	noReader := newReplayerWithMappingDB(&shMappingDB{prMappingDB: &prMappingDB{}, mapping: nil})
	noReader.testDB = &prTestDB{}
	if got := noReader.recordedSetShape(ctx, "s", nil).leftOut; got != nil {
		t.Fatalf("a TestDB that keeps no left-out spans handed %v; want none", got)
	}
}
