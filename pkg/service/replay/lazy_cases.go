package replay

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"io/fs"
	"iter"
	"reflect"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
	"go.keploy.io/server/v3/pkg/templates"
	"go.uber.org/zap"
)

// TestCaseIndexer reads a test set's test cases without their bodies, and
// one test case whole by its name (testdb.TestYaml implements it). Given to
// the replayer explicitly (LazyRun.Index), RunTestSet holds the index for the
// whole set and one test case whole at a time, the one it sends, instead of
// every request and response of the set at once.
//
// It is never taken from the TestDB by a type assertion: a TestDB that wraps
// testdb.TestYaml by embedding it and changes what GetTestCases returns (a
// filter, a decryption, noise it strips) would have the embedded store's
// index promoted, and the run would read the store's test cases, not the
// wrapper's. The caller that hands it over vouches that it gives the test
// cases the replayer's TestDB.GetTestCases gives.
type TestCaseIndexer interface {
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

// errTestCaseUnread is why a test case is not sent that keploy could not
// read again: an error reading its file (permissions, too many open files,
// an I/O error), not a change to it.
var errTestCaseUnread = errors.New("keploy could not read the test case's file again")

// readError is why a read of a test case's file whole failed: the file gone,
// or holding no test case keploy can decode, is a change to it
// (errTestCaseChanged); an error of the file system reading it (a
// fs.PathError, other than the file being gone) is a read error
// (errTestCaseUnread).
func readError(err error) error {
	var pathErr *fs.PathError
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%w: its file is gone: %w", errTestCaseChanged, err)
	case errors.As(err, &pathErr):
		return fmt.Errorf("%w: %w", errTestCaseUnread, err)
	}
	return fmt.Errorf("%w: its file no longer holds a test case keploy can read: %w", errTestCaseChanged, err)
}

// lazyCases reads a set's test cases one at a time, whole, as the set runs
// them, from the index RunTestSet holds (TestCaseIndexer). nil is a set read
// whole: every method then gives back the test case it is given.
type lazyCases struct {
	db        TestCaseIndexer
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
	// unreadAtLast is each test case lastSentOf could not read whole, with
	// why (readable): it was passed over for the run's last request, so the
	// run fails it unsent whatever a later read finds (read), and no request
	// goes after the one that carries KEPLOY-LAST-TESTCASE.
	unreadAtLast map[string]error
	// checkedBodies is, for each templated test case the template check read
	// whole, a hash of its bodies as the check read them (bodiesHash): the
	// run sends only what was checked (read).
	checkedBodies map[string]uint64
	seed          maphash.Seed
	// kept is the test case lastSentOf read whole to know it can be sent,
	// by its entry, for the run to send without reading it again (read).
	kept map[*models.TestCase]*models.TestCase
	// loads counts the test cases read whole, for tests.
	loads int
}

// errBodiesChanged is why a test case is not sent whose bodies are not those
// the template check judged: they changed after the set loaded.
var errBodiesChanged = errors.New("the test case's bodies changed after the template check read them")

// bodiesHash is bodiesHash under the run's seed.
func (l *lazyCases) bodiesHash(tc *models.TestCase) uint64 {
	if l.seed == (maphash.Seed{}) {
		l.seed = maphash.MakeSeed()
	}
	return bodiesHash(l.seed, tc)
}

// bodiesHash is a hash of what tc holds that the index leaves out and the
// template check reads (templates.BodiesHoldTemplateText): its request's
// body and form, its response's body and frames, each gRPC message's data.
func bodiesHash(seed maphash.Seed, tc *models.TestCase) uint64 {
	var h maphash.Hash
	h.SetSeed(seed)
	put := func(s string) {
		var n [8]byte
		binary.LittleEndian.PutUint64(n[:], uint64(len(s)))
		_, _ = h.Write(n[:])
		_, _ = h.WriteString(s)
	}
	put(tc.HTTPReq.Body)
	put(string(tc.HTTPReq.BodyRaw))
	for _, f := range tc.HTTPReq.Form {
		put(f.Key)
		for _, v := range f.Values {
			put(v)
		}
		for _, v := range f.Paths {
			put(v)
		}
	}
	put(tc.HTTPResp.Body)
	put(string(tc.HTTPResp.BodyRaw))
	for _, c := range tc.HTTPResp.StreamBody {
		put(c.TS.String())
		for _, f := range c.Data {
			put(f.Key)
			put(f.Value)
		}
	}
	for _, msgs := range [][]models.GrpcLengthPrefixedMessage{
		{tc.GrpcReq.Body}, tc.GrpcReq.AdditionalMessages,
		{tc.GrpcResp.Body}, tc.GrpcResp.AdditionalMessages,
	} {
		for _, m := range msgs {
			put(m.DecodedData)
		}
	}
	return h.Sum64()
}

// indexer is the index the caller gave (LazyRun.Index), or, in this
// package's tests only, testIndexerOf's.
func (r *Replayer) indexer() TestCaseIndexer {
	if r.lazyRun.Index != nil {
		return r.lazyRun.Index
	}
	if testIndexerOf != nil {
		return testIndexerOf(r.testDB)
	}
	return nil
}

// testIndexerOf is nil outside this package's tests, which set it to run
// every suite with its sets read one test case at a time
// (KEPLOY_TEST_LAZY_CASES=1).
var testIndexerOf func(TestDB) TestCaseIndexer

// LazyRun is how RunTestSet holds a test set while it runs, which a caller
// that built the replayer's TestDB, hooks and ReportDB sets explicitly
// (Replayer.SetLazyRun); the zero value is today's run, the set read whole
// and every result held whole until its report is written.
type LazyRun struct {
	// Index, when set, reads each set's test cases one at a time
	// (TestCaseIndexer): it must give the test cases the replayer's
	// TestDB.GetTestCases gives.
	Index TestCaseIndexer
	// SpillResultBodies keeps each test result's bodies (the request and
	// response sent and got, a body row's expected and actual) in a file
	// beside the test sets while its set runs, not in memory
	// (models.ResultBodySpill): the results the set holds until its report
	// is written hold none. The ReportDB puts them back as it writes each
	// result (models.TestResult.RestoreBodies; the yaml reportdb does).
	// The caller vouches that the hooks do not read a result's bodies after
	// it is reported live: BeforeTestResult, and AfterTestCaseRun for a
	// verdict reported only as the set ends, get results whose bodies are in
	// the file (TestResult.Bodies), which RestoreBodies reads back. Off under
	// RetryPassing.
	SpillResultBodies bool
}

// SetLazyRun sets how RunTestSet holds each test set (LazyRun). SetTestHooks
// and SetReportDB turn SpillResultBodies off: what the caller vouched for was
// the hooks and the ReportDB it had then.
func (r *Replayer) SetLazyRun(o LazyRun) {
	r.lazyRun = o
}

// setCasesOf reads testSetID's test cases: the index and a lazyCases to read
// each whole from when the caller gave an index (LazyRun.Index) and the run
// allows it, else every test case whole (GetTestCases) and a nil lazyCases.
//
// RetryPassing reads the set whole: a retry cycle sends again the test case
// the first cycle sent, which BeforeTestCaseRun changed in place and which
// must not run through it twice (TestCaseMutator); read again from its file,
// it would be sent without what the hook did.
func (r *Replayer) setCasesOf(ctx context.Context, testSetID string) ([]*models.TestCase, *lazyCases, error) {
	if db := r.indexer(); db != nil && !r.config.RetryPassing {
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
		return nil, readError(err)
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
	// Every other field the index holds (testdb.IndexCopy: URL, method,
	// status, protocol, headers, noise, assertions, gRPC headers, app port,
	// ...) must be as the index read it: the run judged the set by those
	// (the template check, the windows, readiness), and a set read whole
	// sends what it judged. Compared on the read as it is, before any hook
	// or the base path changes it.
	if !sameIndexFields(slim, tc) {
		return nil, fmt.Errorf("%w: its request, response line, headers, noise or assertions differ from what the test set loaded", errTestCaseChanged)
	}
	tc.IsLast = slim.IsLast
	return tc, nil
}

// sameIndexFields reports whether tc, a test case read whole, holds what
// entry, its index entry, holds: every field testdb.IndexCopy keeps, so a
// field the index comes to hold is compared too. IsLast is the run's mark,
// not the file's.
func sameIndexFields(entry, tc *models.TestCase) bool {
	want, got := *entry, *testdb.IndexCopy(tc)
	want.IsLast, got.IsLast = false, false
	return reflect.DeepEqual(want, got)
}

// read is the test case slim, an entry of the set's index, read whole for
// the run to send (whole), or why it cannot be:
//   - a test case the template check could not read, whatever a read now
//     finds, since it was not checked;
//   - one whose bodies are not those the check judged: a templated one's
//     differ from what the check read (checkedBodies), or an untemplated
//     one's hold template text now, which the check never saw. A set read
//     whole sends what it checked.
//
// The test case lastSentOf read for slim (kept) is given, not read again.
func (l *lazyCases) read(ctx context.Context, slim *models.TestCase) (*models.TestCase, error) {
	if l == nil {
		return slim, nil
	}
	if err := l.unreadAtCheck[slim.Name]; err != nil {
		return nil, err
	}
	if err := l.unreadAtLast[slim.Name]; err != nil {
		return nil, err
	}
	if tc, ok := l.kept[slim]; ok {
		delete(l.kept, slim)
		tc.IsLast = slim.IsLast
		return tc, nil
	}
	tc, err := l.whole(ctx, slim)
	if err != nil {
		return nil, err
	}
	if l.templated[slim.Name] {
		if want, ok := l.checkedBodies[slim.Name]; ok && l.bodiesHash(tc) != want {
			return nil, fmt.Errorf("%w: they differ from what it checked, and keploy sends only what it checked", errBodiesChanged)
		}
	} else if templates.BodiesHoldTemplateText(tc) {
		return nil, fmt.Errorf("%w: they hold template text now, which the check did not see", errBodiesChanged)
	}
	return tc, nil
}

// dropKept lets go of the test case lastSentOf read for entry, when its
// pass ended before sending it.
func (l *lazyCases) dropKept(entry *models.TestCase) {
	if l != nil {
		delete(l.kept, entry)
	}
}

// refusedAtLoad is why the template check refused the test case named name
// when the set loaded (refused), for a test case read lazily whose read
// failed: that refusal, not the read, is its verdict, as a set read whole
// gives it. A test case refused only because the check could not read it
// (refuseUnread, unreadAtCheck) has none here: the read is its reason. nil
// for a set read whole.
func (l *lazyCases) refusedAtLoad(name string, refused map[string][]templates.Refusal) []templates.Refusal {
	if l == nil || l.unreadAtCheck[name] != nil {
		return nil
	}
	return refused[name]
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
// it unsent, so the run's last request is one it sends. The test case it
// reads is kept for the run to send (kept). nil (every test case readable)
// for a set read whole.
func (l *lazyCases) readable(ctx context.Context) func(*models.TestCase) bool {
	if l == nil {
		return nil
	}
	return func(tc *models.TestCase) bool {
		whole, err := l.read(ctx, tc)
		if err != nil {
			// Remembered, so the run fails it unsent as lastSentOf passed
			// over it, even if a later read would succeed (unreadAtLast).
			if l.unreadAtLast == nil {
				l.unreadAtLast = map[string]error{}
			}
			l.unreadAtLast[tc.Name] = err
			return false
		}
		// Sent from this read (read), so the test case lastSentOf picks is
		// the one sent, and its file is read once.
		if l.kept == nil {
			l.kept = map[*models.TestCase]*models.TestCase{}
		}
		l.kept[tc] = whole
		return true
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
				if l.checkedBodies == nil {
					l.checkedBodies = map[string]uint64{}
				}
				l.checkedBodies[slim.Name] = l.bodiesHash(whole)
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

// resultSpillOf is the spill the running set keeps its results' bodies in
// (LazyRun.SpillResultBodies), a file in the temporary directory removed as
// soon as it is open (models.NewResultBodySpill): never in the keploy
// directory, which is committed with the tests. nil, and each result kept
// whole in memory, when the caller did not ask for one, under RetryPassing
// (whose drain reports each verdict as the set ends), or when the file cannot
// be made. A write to it that fails (a full disk) keeps that result whole
// (spilled).
func (r *Replayer) resultSpillOf(testSetID string) *models.ResultBodySpill {
	if !r.lazyRun.SpillResultBodies || r.config.RetryPassing {
		return nil
	}
	spill, err := models.NewResultBodySpill()
	if err != nil {
		r.logger.Warn("keploy keeps this test set's results whole in memory: it could not make the file it keeps their bodies in",
			zap.String("testset", testSetID), zap.Error(err),
			zap.String("next_step", "make the temporary directory ($TMPDIR) writable, with room for the set's request and response bodies, to keep them out of memory"))
		return nil
	}
	return spill
}

// spilled is res with its bodies in the running set's spill (r.spill), or
// res itself when there is none, or the spill fails (then res is kept whole,
// as without one).
func (r *Replayer) spilled(res *models.TestResult) *models.TestResult {
	if r.spill == nil || res == nil || res.Bodies != nil {
		return res
	}
	out, err := r.spill.Take(res)
	if err != nil {
		r.logger.Debug("a test result is kept whole in memory: its bodies could not be kept in the spill file",
			zap.String("testcase", res.TestCaseID), zap.Error(err))
		return res
	}
	return &out
}
