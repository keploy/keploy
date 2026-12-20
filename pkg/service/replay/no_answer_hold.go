package replay

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
)

// eachSetMock hands visit every mock of the set's mock file before the mapping
// prune and the window filter, with its pool (session: the session pool, else
// the per-test one): TestSetMocks.AllPerTest, then AllSession. A mock in both,
// which the gob store's PostgresV2 mocks of session lifetime are, comes once
// for each.
//
// With stream, a store that can hands them over one at a time as it decodes
// them, in file order (pkg.TestSetMockWalker), so that a reader that keeps a
// few fields of each never holds the set's mocks; visit must not keep m. Else
// the set is read in one read when the store can, the index read
// (pkg.TestSetMockIndexReader, each payload left in the file) unless stream,
// whose reader places mocks by what their payloads say, then GetTestSetMocks;
// else in one read per pool, the per-test one with no window, so that it
// filters nothing out.
//
// The error says which read failed; a pool read before it was visited.
func (r *Replayer) eachSetMock(ctx context.Context, testSetID string, stream bool, visit func(m *models.Mock, session bool)) error {
	if r.mockDB == nil {
		return fmt.Errorf("no mock store")
	}
	visitPool := func(mocks []*models.Mock, session bool) {
		for _, m := range mocks {
			visit(m, session)
		}
	}
	if stream {
		if walker, ok := r.mockDB.(pkg.TestSetMockWalker); ok {
			return walker.WalkTestSetMocks(ctx, testSetID, func(m *models.Mock, perTest, session bool) {
				if perTest {
					visit(m, false)
				}
				if session {
					visit(m, true)
				}
			})
		}
	} else if reader, ok := r.mockDB.(pkg.TestSetMockIndexReader); ok {
		set, err := reader.IndexTestSetMocks(ctx, testSetID, models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			return fmt.Errorf("read the per-test and session mocks: %w", err)
		}
		visitPool(set.AllPerTest, false)
		visitPool(set.AllSession, true)
		return nil
	}
	if reader, ok := r.mockDB.(pkg.TestSetMocksReader); ok {
		set, err := reader.GetTestSetMocks(ctx, testSetID, models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			return fmt.Errorf("read the per-test and session mocks: %w", err)
		}
		visitPool(set.AllPerTest, false)
		visitPool(set.AllSession, true)
		return nil
	}
	var errs []error
	if perTest, err := r.mockDB.GetFilteredMocks(ctx, testSetID, time.Time{}, time.Time{}, nil, nil); err != nil {
		errs = append(errs, fmt.Errorf("read the per-test mocks: %w", err))
	} else {
		visitPool(perTest, false)
	}
	if session, err := r.mockDB.GetUnFilteredMocks(ctx, testSetID, models.BaseTime, time.Now(), nil, nil); err != nil {
		errs = append(errs, fmt.Errorf("read the session mocks: %w", err))
	} else {
		visitPool(session, true)
	}
	return errors.Join(errs...)
}
