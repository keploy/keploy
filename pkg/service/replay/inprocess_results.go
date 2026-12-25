package replay

import (
	"context"
	"sync"

	"go.keploy.io/server/v3/pkg/models"
)

// inProcessResults keeps, for the test results of a test set the run
// inserted, the fields a learner of noise reads that are in-process only
// (json:"-", bson:"-"): the recorded schema's walk of a gRPC body
// (GrpcDecodeInfo's OpaqueFields, OpaqueFieldsComplete, OpaqueFieldNumbers,
// FieldShapes) and the noise that held its fields (BodyResult's NoiseGuards,
// UnplacedNoise). A report store that stores the results (a program that
// embeds the replayer and keeps them in a database) hands them back without
// those fields, and the hooks that learn noise from them then read a gRPC
// body as one no schema walked, with no noise pattern holding any field: a
// field learned over the pattern its author wrote, or a value change read
// as a field removed. RunTestSet puts them back on the results it reads
// back (restore) before any hook sees them.
//
// Only a result a learner reads is kept: one that did not pass, with
// something in-process to keep. What is kept is the result's own walk and
// noise, by reference (nothing changes them once the result is inserted):
// the keeper holds them for the set's run, no copy of them.
//
// The zero value is ready to use.
type inProcessResults struct {
	mu sync.Mutex
	// sets: by testRunID and testSetID, the inserts of each test case from
	// its first insert with something kept on, in insert order.
	sets map[[2]string]map[string][]inProcessResult
	// staged: by testRunID and testSetID, the latest staged judged row's
	// in-process fields per test case until committed via commitStaged or
	// flushStaged.
	staged map[[2]string]map[string]inProcessResult
}

// inProcessResult is one inserted test result's in-process fields; the zero
// value for an insert with none.
type inProcessResult struct {
	decode *models.GrpcDecodeInfo // only its in-process fields set; nil: none
	bodies []inProcessBody        // by BodyResult index; nil: none
}

// inProcessBody is one body row's in-process fields, with its type, so they
// are put back only on the row they came from.
type inProcessBody struct {
	typ      models.BodyType
	guards   map[string]models.NoiseGuard
	unplaced []string
}

func extractInProcessResult(res *models.TestResult) inProcessResult {
	var kept inProcessResult
	if res == nil || res.Status == models.TestStatusPassed {
		return kept
	}
	if d := res.Result.GrpcDecode; d != nil && (d.OpaqueFields != nil || d.OpaqueFieldsComplete || d.OpaqueFieldNumbers != nil || d.FieldShapes != nil) {
		kept.decode = &models.GrpcDecodeInfo{
			OpaqueFields:         d.OpaqueFields,
			OpaqueFieldsComplete: d.OpaqueFieldsComplete,
			OpaqueFieldNumbers:   d.OpaqueFieldNumbers,
			FieldShapes:          d.FieldShapes,
		}
	}
	for _, b := range res.Result.BodyResult {
		if b.NoiseGuards != nil || b.UnplacedNoise != nil {
			kept.bodies = make([]inProcessBody, len(res.Result.BodyResult))
			for i, b := range res.Result.BodyResult {
				kept.bodies[i] = inProcessBody{typ: b.Type, guards: b.NoiseGuards, unplaced: b.UnplacedNoise}
			}
			break
		}
	}
	return kept
}

func (k *inProcessResults) appendLocked(key [2]string, testCaseID string, kept inProcessResult) {
	if kept.decode == nil && kept.bodies == nil {
		// Nothing to keep: an entry only when an earlier insert of the
		// test case kept something, to stand for this insert's row.
		if set := k.sets[key]; set[testCaseID] != nil {
			set[testCaseID] = append(set[testCaseID], kept)
		}
		return
	}
	if k.sets == nil {
		k.sets = map[[2]string]map[string][]inProcessResult{}
	}
	if k.sets[key] == nil {
		k.sets[key] = map[string][]inProcessResult{}
	}
	k.sets[key][testCaseID] = append(k.sets[key][testCaseID], kept)
}

// keep records the in-process fields of res, as its test case's next
// insert: a test case inserted more than once (an earlier retry cycle's row
// then its last; a row rewritten) has one entry for each insert from the
// first that kept something.
func (k *inProcessResults) keep(testRunID, testSetID string, res *models.TestResult) {
	if res == nil {
		return
	}
	kept := extractInProcessResult(res)
	key := [2]string{testRunID, testSetID}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.appendLocked(key, res.TestCaseID, kept)
}

// keepStaged records or replaces the in-process fields of a staged judged
// row for res.TestCaseID without retaining any body strings.
func (k *inProcessResults) keepStaged(testRunID, testSetID string, res *models.TestResult) {
	if res == nil {
		return
	}
	kept := extractInProcessResult(res)
	key := [2]string{testRunID, testSetID}
	k.mu.Lock()
	defer k.mu.Unlock()
	if kept.decode == nil && kept.bodies == nil && k.sets[key][res.TestCaseID] == nil {
		if st := k.staged[key]; st != nil {
			delete(st, res.TestCaseID)
		}
		return
	}
	if k.staged == nil {
		k.staged = map[[2]string]map[string]inProcessResult{}
	}
	if k.staged[key] == nil {
		k.staged[key] = map[string]inProcessResult{}
	}
	k.staged[key][res.TestCaseID] = kept
}

// commitStaged moves a single staged test case's in-process fields into the
// committed set when its staged row is taken and committed in-place.
func (k *inProcessResults) commitStaged(testRunID, testSetID, testCaseID string) {
	key := [2]string{testRunID, testSetID}
	k.mu.Lock()
	defer k.mu.Unlock()
	st := k.staged[key]
	if st == nil {
		return
	}
	kept, ok := st[testCaseID]
	if !ok {
		return
	}
	delete(st, testCaseID)
	k.appendLocked(key, testCaseID, kept)
}

// flushStaged moves all remaining staged test cases' in-process fields into
// the committed set when staged rows are flushed after the retry loop.
func (k *inProcessResults) flushStaged(testRunID, testSetID string) {
	key := [2]string{testRunID, testSetID}
	k.mu.Lock()
	defer k.mu.Unlock()
	st := k.staged[key]
	if len(st) == 0 {
		delete(k.staged, key)
		return
	}
	for id, kept := range st {
		k.appendLocked(key, id, kept)
	}
	delete(k.staged, key)
}

// restore puts the kept in-process fields back on results read back from
// the report store, each on the row of the insert it was kept for: a store
// hands a test case's rows back in the order they were inserted, all of
// them or only its last, so a test case's rows and its entries are matched
// from the last back. On a row, they go on its gRPC decode, when it has
// one, and on each body row of the same index and type. A field the store
// did hand back is left as it is.
func (k *inProcessResults) restore(testRunID, testSetID string, results []models.TestResult) {
	k.mu.Lock()
	defer k.mu.Unlock()
	set := k.sets[[2]string{testRunID, testSetID}]
	if len(set) == 0 {
		return
	}
	// left: of each test case, its entries not yet matched to a row.
	left := make(map[string]int, len(set))
	for id, entries := range set {
		left[id] = len(entries)
	}
	for i := len(results) - 1; i >= 0; i-- {
		id := results[i].TestCaseID
		if left[id] == 0 {
			continue
		}
		left[id]--
		restoreResult(&results[i].Result, set[id][left[id]])
	}
}

// restoreResult puts kept back on res (restore).
func restoreResult(res *models.Result, kept inProcessResult) {
	if d := res.GrpcDecode; d != nil && kept.decode != nil &&
		d.OpaqueFields == nil && !d.OpaqueFieldsComplete && d.OpaqueFieldNumbers == nil && d.FieldShapes == nil {
		d.OpaqueFields = kept.decode.OpaqueFields
		d.OpaqueFieldsComplete = kept.decode.OpaqueFieldsComplete
		d.OpaqueFieldNumbers = kept.decode.OpaqueFieldNumbers
		d.FieldShapes = kept.decode.FieldShapes
	}
	if len(kept.bodies) != len(res.BodyResult) {
		return
	}
	for j := range res.BodyResult {
		b := &res.BodyResult[j]
		if b.Type != kept.bodies[j].typ {
			continue
		}
		if b.NoiseGuards == nil {
			b.NoiseGuards = kept.bodies[j].guards
		}
		if b.UnplacedNoise == nil {
			b.UnplacedNoise = kept.bodies[j].unplaced
		}
	}
}

// forget drops what is kept for a test set of a run: its run of the set is
// over (RunTestSet), so nothing reads its results back for it again.
func (k *inProcessResults) forget(testRunID, testSetID string) {
	key := [2]string{testRunID, testSetID}
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.sets, key)
	delete(k.staged, key)
}

// insertTestCaseResult inserts res into the report store, keeping its
// in-process fields to put back on it when it is read back
// (inProcessResults). Every insert of a test result goes through it.
func (r *Replayer) insertTestCaseResult(ctx context.Context, testRunID, testSetID string, res *models.TestResult) error {
	if err := r.reportDB.InsertTestCaseResult(ctx, testRunID, testSetID, res); err != nil {
		// No row stored, so none read back for it: nothing to keep.
		return err
	}
	r.inProcess.keep(testRunID, testSetID, res)
	return nil
}
