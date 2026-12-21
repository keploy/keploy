package replay

import (
	"context"
	"errors"
	"fmt"
	"iter"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
	"go.keploy.io/server/v3/pkg/templates"
	"go.uber.org/zap"
)

// testCaseIndexer is an optional capability on TestDB: a test set's test
// cases without their bodies, and one test case whole by its name
// (testdb.TestYaml). RunTestSet then holds the index for the whole set and
// one test case whole at a time, the one it sends, instead of every request
// and response of the set at once. It is asserted, never added to TestDB:
// other programs implement TestDB, and one that does not implement this runs
// every set as it always has (GetTestCases).
//
// A TestDB that wraps another and changes what GetTestCases returns (a
// filter, a decryption) must not let this capability through from the store
// it wraps, by embedding it: the run would read the store's test cases, not
// the wrapper's.
type testCaseIndexer interface {
	// TestCaseIndex is GetTestCases, in its order, with each test case's
	// bodies left out (testdb.IndexCopy): every field a set reads of all its
	// test cases at once is there, and a streamed response holds one empty
	// frame, so pkg.IsHTTPStreamingTestCase says of it what it says of the
	// whole case. note, when not nil, is given each test case whole, once,
	// as the index is read. ok false means the set cannot be read one test
	// case at a time (a file not named as its test case): the run reads it
	// whole.
	TestCaseIndex(ctx context.Context, testSetID string, note func(*models.TestCase)) (cases []*models.TestCase, ok bool, err error)
	// GetTestCase reads the test case named name whole.
	GetTestCase(ctx context.Context, testSetID string, name string) (*models.TestCase, error)
}

// errTestCaseChanged is why a test case read whole is not the one the set's
// index read: its file was removed, rewritten or replaced while the set ran.
var errTestCaseChanged = errors.New("the test case's file changed after the test set loaded")

// lazyCases reads a set's test cases one at a time, whole, as the set runs
// them, from the index RunTestSet holds (testCaseIndexer). nil is a set read
// whole: every method then gives back the test case it is given.
type lazyCases struct {
	db        testCaseIndexer
	testSetID string
	logger    *zap.Logger
	// templated names each test case a body of which holds template text
	// (templates.BodiesHoldTemplateText), noted as the index was read: the
	// only ones the template check reads whole (checkOrder).
	templated map[string]bool
	// unreadAtCheck is each test case the template check could not read
	// whole, with why (checkOrder): it is refused when the set loads
	// (refuseUnread), and fails unsent whatever a later read finds (read).
	unreadAtCheck map[string]error
	// loads counts the test cases read whole, for tests.
	loads int
}

// setCasesOf reads testSetID's test cases: the index and a lazyCases to read
// each whole from when the TestDB can (testCaseIndexer) and the run allows
// it, else every test case whole (GetTestCases) and a nil lazyCases.
//
// RetryPassing reads the set whole: a retry cycle sends again the test case
// the first cycle sent, which BeforeTestCaseRun changed in place and which
// must not run through it twice (TestCaseMutator); read again from its file,
// it would be sent without what the hook did.
func (r *Replayer) setCasesOf(ctx context.Context, testSetID string) ([]*models.TestCase, *lazyCases, error) {
	if db, ok := r.testDB.(testCaseIndexer); ok && !r.config.RetryPassing {
		templated := map[string]bool{}
		cases, indexed, err := db.TestCaseIndex(ctx, testSetID, func(tc *models.TestCase) {
			if templates.BodiesHoldTemplateText(tc) {
				templated[tc.Name] = true
			}
		})
		if err != nil {
			return nil, nil, err
		}
		if indexed {
			return cases, &lazyCases{db: db, testSetID: testSetID, logger: r.logger, templated: templated}, nil
		}
	}
	cases, err := r.testDB.GetTestCases(ctx, testSetID)
	return cases, nil, err
}

// whole is the test case slim, an entry of the set's index, read whole. It
// fails when the test case's file is gone or no longer holds the test case
// the index read (its name, kind or recorded times differ): the test case
// then fails alone, unsent, with the reason. slim's IsLast is carried over:
// the run sets it on the index entry before the read.
func (l *lazyCases) whole(ctx context.Context, slim *models.TestCase) (*models.TestCase, error) {
	if l == nil {
		return slim, nil
	}
	l.loads++
	tc, err := l.db.GetTestCase(ctx, l.testSetID, slim.Name)
	if err != nil {
		return nil, fmt.Errorf("%w: keploy could not read it again: %w", errTestCaseChanged, err)
	}
	if tc == nil {
		return nil, fmt.Errorf("%w: its file holds no test case now", errTestCaseChanged)
	}
	if tc.Name != slim.Name || tc.Kind != slim.Kind {
		return nil, fmt.Errorf("%w: it was %s test case %q, and is %s test case %q now", errTestCaseChanged, slim.Kind, slim.Name, tc.Kind, tc.Name)
	}
	slimReq, slimResp := recordReqResTimestamps(slim)
	req, resp := recordReqResTimestamps(tc)
	if !req.Equal(slimReq) || !resp.Equal(slimResp) {
		return nil, fmt.Errorf("%w: it was recorded from %s to %s, and its file says %s to %s now", errTestCaseChanged, slimReq, slimResp, req, resp)
	}
	tc.IsLast = slim.IsLast
	return tc, nil
}

// read is the test case slim, an entry of the set's index, read whole for
// the run to send (whole), or why it cannot be: also a test case the
// template check could not read, whatever a read now finds, since it was
// not checked.
func (l *lazyCases) read(ctx context.Context, slim *models.TestCase) (*models.TestCase, error) {
	if l != nil {
		if err := l.unreadAtCheck[slim.Name]; err != nil {
			return nil, err
		}
	}
	return l.whole(ctx, slim)
}

// refuseUnread refuses, in check, each test case the template check could
// not read (unreadAtCheck), with why: whatever reads the check's refusals
// (lastSentOf, exact serving ahead) passes over it as a test case never
// sent, and the run fails it unsent (read).
func (l *lazyCases) refuseUnread(check *templates.CheckResult) {
	if l == nil {
		return
	}
	for name, err := range l.unreadAtCheck {
		if check.Refused == nil {
			check.Refused = map[string][]templates.Refusal{}
		}
		check.Refused[name] = append(check.Refused[name], templates.Refusal{TestCase: name, Where: "test case " + name, Why: err.Error()})
	}
}

// readable says, of a test case of the set, whether the run can read it
// whole (read): lastSentOf passes over one it cannot, as the run then fails
// it unsent, so the run's last request is one it sends. nil (every test case
// readable) for a set read whole.
func (l *lazyCases) readable(ctx context.Context) func(*models.TestCase) bool {
	if l == nil {
		return nil
	}
	return func(tc *models.TestCase) bool {
		_, err := l.read(ctx, tc)
		return err == nil
	}
}

// shareIndexMaps gives whole, a test case just read whole, its index entry's
// maps (headers, URL params, noise, assertions, keys, gRPC headers and
// trailers), which hold what whole's own do. A set read whole sends the
// test case the run keeps, so a change a hook makes in place to one of its
// maps (BeforeTestCaseRun, SimulateRequest) is in what the set reads of it
// after the test; whole's changes to them are then the entry's too. Its
// other fields are carried over by keepOnIndex.
func shareIndexMaps(entry, whole *models.TestCase) {
	if entry == nil || whole == nil || entry == whole {
		return
	}
	whole.HTTPReq.Header, whole.HTTPReq.URLParams, whole.HTTPReq.HeaderLineLengths = entry.HTTPReq.Header, entry.HTTPReq.URLParams, entry.HTTPReq.HeaderLineLengths
	whole.HTTPResp.Header, whole.HTTPResp.HeaderLineLengths = entry.HTTPResp.Header, entry.HTTPResp.HeaderLineLengths
	whole.AllKeys, whole.Anchors, whole.Noise, whole.Assertions = entry.AllKeys, entry.Anchors, entry.Noise, entry.Assertions
	whole.GrpcReq.Headers = entry.GrpcReq.Headers
	whole.GrpcResp.Headers, whole.GrpcResp.Trailers = entry.GrpcResp.Headers, entry.GrpcResp.Trailers
}

// keepOnIndex puts on entry, the index entry of the test case whole, what a
// change to whole in place left in the fields the index holds
// (testdb.IndexCopy): what BeforeTestCaseRun (a decryption) and the base
// path change. A set read whole runs its kept test case through them, and
// what reads the set after its tests (the startup cutoff, the mocks held for
// failed tests, repeats, real destinations, the settled verdicts) reads
// them changed; so does a set read lazily. A nil l, or entry whole itself
// (a set read whole), has nothing to carry.
func (l *lazyCases) keepOnIndex(entry, whole *models.TestCase) {
	if l == nil || entry == nil || whole == nil || entry == whole {
		return
	}
	*entry = *testdb.IndexCopy(whole)
}

// wholeOr is tc read whole, or tc itself when the set is read whole or the
// read fails: for a result that copies the request of a test case keploy
// refuses unsent (refusedResult), where the request without its body is the
// next best thing to report.
func (l *lazyCases) wholeOr(ctx context.Context, tc *models.TestCase) *models.TestCase {
	if l == nil {
		return tc
	}
	whole, err := l.whole(ctx, tc)
	if err != nil {
		l.logger.Debug("the result of a test case refused unsent holds its request without its body: the test case could not be read again",
			zap.String("testset", l.testSetID), zap.String("testcase", tc.Name), zap.Error(err))
		return tc
	}
	return whole
}

// checkOrder is cases, in the order the template check reads them
// (templates.RunOrder: streamed test cases after the others). A test case a
// body of which holds template text (templated) is read whole as it is
// reached, and dropped once the check has read it; any other is its index
// entry, which the check reads alike (templates.BodiesHoldTemplateText), so
// a set with no template text in its bodies is read whole only once per
// test, when it runs. A test case that cannot be read again is left out,
// and noted in unreadAtCheck: the run refuses it.
func (l *lazyCases) checkOrder(ctx context.Context, cases []*models.TestCase) iter.Seq[*models.TestCase] {
	order := templates.RunOrder(cases, pkg.IsHTTPStreamingTestCase)
	if l == nil {
		return order
	}
	return func(yield func(*models.TestCase) bool) {
		for slim := range order {
			tc := slim
			if l.templated[slim.Name] {
				whole, err := l.whole(ctx, slim)
				if err != nil {
					// Left out of the check, and refused (refuseUnread):
					// sent unchecked, it could pass a value the check
					// never saw, or capture one later test cases were
					// checked without.
					if l.unreadAtCheck == nil {
						l.unreadAtCheck = map[string]error{}
					}
					l.unreadAtCheck[slim.Name] = err
					continue
				}
				tc = whole
			}
			if !yield(tc) {
				return
			}
		}
	}
}

// indexed maps a test case the run read whole back to its entry in the
// set's index, by name: what the run keeps until the set ends
// (settledVerdicts) is the entry, never the whole test case.
func indexed(byName map[string]*models.TestCase, tc *models.TestCase) *models.TestCase {
	if byName == nil || tc == nil {
		return tc
	}
	if slim, ok := byName[tc.Name]; ok {
		return slim
	}
	return tc
}
