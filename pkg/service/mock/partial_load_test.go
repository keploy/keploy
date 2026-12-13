package mock

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type partialMockTestDB struct {
	cases []*models.TestCase
	err   error
}

func (db *partialMockTestDB) InsertTestCase(context.Context, *models.TestCase, string, bool) error {
	return nil
}

func (db *partialMockTestDB) GetTestCases(context.Context, string) ([]*models.TestCase, error) {
	return db.cases, db.err
}

func (db *partialMockTestDB) DeleteTests(context.Context, string, []string) error {
	return nil
}

// TestPartialTestCasesLoadErrorPreservesValidCasesInMockService verifies that a
// single undecodable test case file does not prevent mockService from listing
// case names for re-record cleanup or binding variables for the remaining valid
// test cases.
func TestPartialTestCasesLoadErrorPreservesValidCasesInMockService(t *testing.T) {
	t.Parallel()

	good := &models.TestCase{
		Kind: models.HTTP,
		Name: "test-1",
		HTTPReq: models.HTTPReq{
			Method: "GET",
			URL:    "http://localhost:8080/items/42",
		},
	}
	partialErr := &models.PartialTestCasesLoadError{
		TestSetID: "set-1",
		Failed: []models.TestCaseLoadFailure{{
			Name: "test-bad",
			Path: "/keploy/set-1/tests/test-bad.yaml",
			Err:  errors.New("line 5: bad yaml"),
		}},
	}
	svc := &mockService{
		logger: zap.NewNop(),
		testDB: &partialMockTestDB{cases: []*models.TestCase{good}, err: partialErr},
	}

	gotNames := svc.caseNames(context.Background(), "set-1")
	wantNames := []string{"test-1", "test-bad"}
	if !reflect.DeepEqual(gotNames, wantNames) {
		t.Fatalf("caseNames = %v, want %v", gotNames, wantNames)
	}

	mapping := &models.Mapping{
		TestCases: []models.MappedTestCase{{
			ID:    "flow-1",
			Cases: []string{"test-1"},
			Variables: models.MockVariables{
				"id": {Bind: models.CaseBind("test-1", "url.path.1")},
			},
		}},
	}
	gotCases := svc.testClientCases(context.Background(), "set-1", mapping)
	if len(gotCases["flow-1"]) != 1 || gotCases["flow-1"][0].Name != "test-1" {
		t.Fatalf("testClientCases dropped valid cases on partial load error: %+v", gotCases)
	}
}
