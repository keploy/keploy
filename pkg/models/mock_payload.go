package models

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"sort"
	"strings"
	"time"
	"unsafe"
)

// A replay reads a test set's mocks before its first test: it sorts them into
// the agent's pools, works out what each test owns and how the reports name
// each mock, and sends them to the agent, which parks the per-test ones on its
// own disk (the agent's disk store) and reads back only what a test's window
// needs. Holding the whole set in memory on the way there is what ran the CLI
// out of memory on a large recording: the decoded set is about the size of
// its mock file, and the parse that builds it about doubles that at its peak.
//
// So a read of a yaml or json mock file leaves every mock's payload in the
// file. The mock it keeps (LeavePayloadOnDisk) is a small entry: its name,
// kind, lifetime and test-mode info, its connection, its metadata less the
// operation it records (the one value that grows with the call), its request
// and response times, its async block, and where in the file its document is.
// What a replay asks of a mock before it sends it, and of the payload only
// (the reports' summary and target, the registered predicates, a MySQL
// command's place in a statement's lifecycle), is answered while the payload
// is still in memory and kept with the entry. The payload is read back, one
// mock at a time, only to be sent (WithPayload), and dropped once it is.

// PayloadSource is a mock file a read left its mocks' payloads in.
type PayloadSource interface {
	// LoadPayload reads back the mock at at, as the read that left its
	// payload decoded it.
	LoadPayload(ctx context.Context, at PayloadAt) (*Mock, error)
	// SetPayloadMutator has mutate change every payload read back from
	// then on (Keploy Enterprise decrypts it), before WithPayload returns
	// it.
	SetPayloadMutator(mutate PayloadMutator)
	// PayloadMutator is the mutator set, nil when none is.
	PayloadMutator() PayloadMutator
}

// PayloadMutator changes one mock's payload before the mock is sent to the
// agent: a replay's hooks decrypt it. It is handed the mock whole, and may
// change its payload only (MutatePayload).
type PayloadMutator func(ctx context.Context, m *Mock) error

// DocumentSource is an optional PayloadSource capability: it hands back a
// mock's document as the file holds it, bytes and all, without decoding it.
type DocumentSource interface {
	// LoadDocument reads the document at at, as recorded.
	LoadDocument(ctx context.Context, at PayloadAt) ([]byte, error)
	// DocumentFormat is the documents' format: "yaml" or "json".
	DocumentFormat() string
}

// BatchPayloadSource is an optional PayloadSource capability that reads a
// batch of on-disk mock payloads with a single file open, stat, and SameFile
// check instead of opening and closing the file once per mock.
type BatchPayloadSource interface {
	LoadPayloadBatch(ctx context.Context, ats []PayloadAt) ([]*Mock, error)
}

// BatchPayloadMutator changes a batch of mocks' payloads before they are sent
// to the agent (for example, batching KMS decryption across a 500-mock batch).
// Like PayloadMutator, it may change each mock's payload only.
type BatchPayloadMutator func(ctx context.Context, mocks []*Mock) error

// BatchPayloadMutatorSource is an optional PayloadSource capability for
// registering a BatchPayloadMutator.
type BatchPayloadMutatorSource interface {
	SetBatchPayloadMutator(mutate BatchPayloadMutator)
	BatchPayloadMutator() BatchPayloadMutator
}

// PayloadAt is where a mock's document is in its file: the Length bytes from
// Offset, which decode to the mock named Name.
type PayloadAt struct {
	Offset int64
	Length int
	Name   string
}

// ErrPayloadFileReplaced is the error of reading back a payload whose mock
// file was replaced or removed since its mocks were read: the replay rewrites
// a test set's mock file once the set has run (it prunes the mocks no test
// consumed, folds learned noise in), so the mock is of a set that is over.
var ErrPayloadFileReplaced = errors.New("the mock file was rewritten after its mocks were read")

// ErrPayloadMutatorChangedMock is the error of a PayloadMutator that changed
// more than a mock's payload: what decides the mock's pool and its place in it
// was read before the payload was, and the agent is told the pools' sizes
// before it is sent any mock.
var ErrPayloadMutatorChangedMock = errors.New("a mock payload hook changed what decides the mock's pool")

// MockPayloadRefusal is the error of a PayloadMutator, StoreMocksPrelude, or
// agent admission hook that refused to hand a mock to the agent (Keploy
// Enterprise refuses a sealed value its key service did not open, or a keyed
// mock whose key is unavailable). Code is an optional machine-readable refusal
// code (such as the agent's 422 code). Err is the hook's reason. The replay
// fails the mock's test set, unrun, with it, and goes on to the next set.
type MockPayloadRefusal struct {
	Mock string
	Code string
	Err  error
}

func (e *MockPayloadRefusal) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("keploy's agent refused mock %q (%s): %v", e.Mock, e.Code, e.Err)
	}
	return fmt.Sprintf("the mock payload hook failed on mock %q: %v", e.Mock, e.Err)
}

func (e *MockPayloadRefusal) Unwrap() error { return e.Err }

// TestCaseRefusal is the error of a TestCaseMutator's BeforeTestCaseRun that
// refuses to run a test case (for example, a declarative transform whose
// precondition failed at runtime). The replay fails the test case unsent with
// Err instead of sending an untransformed request, and goes on to the next
// test case.
//
// Refusal errors are logged and written verbatim to TemplateFailure.Why, so
// callers must never format recorded or live secret values into Err.
type TestCaseRefusal struct {
	TestCase string
	Err      error
}

func (e *TestCaseRefusal) Error() string {
	return fmt.Sprintf("the BeforeTestCaseRun hook refused test case %q: %v", e.TestCase, e.Err)
}

func (e *TestCaseRefusal) Unwrap() error { return e.Err }

// payloadOnDisk is where a mock's payload was left, and what the replay asks
// of the payload, answered before it was.
type payloadOnDisk struct {
	src PayloadSource
	at  PayloadAt
	// summary and target are MockSummaryFromSpec's and MockTargetFromSpec's,
	// when no longer than maxKeptDisplay. A longer one (a Mongo mock's carries
	// its whole recorded command) is not kept (longSummary, longTarget): it
	// is worked out again from the payload when it is asked for, which only
	// a report naming the mock does.
	summary, target         string
	longSummary, longTarget bool
	// fingerprint is RequestFingerprint's.
	fingerprint string
	// matched has the bit of each registry in onDiskPredicates that matched
	// the mock.
	matched uint8
	// mysqlStatementLifecycle and mysqlSessionReusable are
	// IsMySQLStatementLifecycle's and mysqlIsSessionReusableCommand's.
	mysqlStatementLifecycle bool
	mysqlSessionReusable    bool
	// authored is IsAuthored's: whether the mock's Spec.Authored was set.
	authored bool
	// messageDelivery is isBuiltInMessageDelivery's: whether the mock carries
	// a built-in broker message delivery (SQS ReceiveMessage with Messages,
	// Kafka Fetch with records), answered before the payload was dropped.
	messageDelivery bool
	// replaces is Replaces': the recording a derived mock replaces in its
	// own test.
	replaces string
	// fault is a copy of the mock's Spec.Fault (FaultOf), nil for none: what
	// a replay's summary names when the mock was served (FaultServed).
	fault *Fault
	// httpPassThrough keeps HTTP passthrough metadata ONLY when the parsed
	// host/method/path differ from httpHost/httpMethod/httpPath (or
	// hasHTTPCall is false). In the common case, AnsweredByPassThrough reuses
	// httpHost/httpMethod/httpPath with httpPassThroughPort and
	// httpPassThroughHdr (nil unless a header matches a telemetry fingerprint),
	// avoiding per-mock heap allocations for 30k-mock HTTP/SQS sets.
	httpPassThrough     *httpPassThroughMeta
	httpPassThroughHdr  map[string][]string
	httpPassThroughPort uint32
	hasHTTPPassThrough  bool
	// httpMethod, httpHost, httpPath retain httpCallOf(m) for HTTP and HTTP/2
	// mocks so sessionCalls predicates keep working after Spec is cleared.
	httpMethod  string
	httpHost    string
	httpPath    string
	hasHTTPCall bool
	// httpSequence is HTTPSequenceKey of an HTTP mock's request (method,
	// URL, body hash): the part of StatefulSequenceKey the payload gives. The
	// rest (whether the mock is a cursor recording, and its lifetime class)
	// is worked out from the mock's state when it is asked for, as a replay
	// can change that state either way (curation re-classing a mock as
	// background config). hasHTTPSequence is false for a mock with no HTTP
	// request.
	httpSequence    string
	hasHTTPSequence bool
	// overlapShape, overlapExact, and overlapCoarse are the compact 24-byte
	// overlap identity computed once while the payload is in memory
	// (LeavePayloadOnDiskForOverlap) ONLY for recordings inside an overlap
	// component. Zero extra heap allocations.
	overlapShape   uint64
	overlapExact   uint64
	overlapCoarse  uint64
	hasOverlapKeys bool
	overlapIsRead  bool
	overlapClass   OutsideCallClass
	// consumerLoop is ConsumerLoopOf's: a registered predicate (Kafka's
	// Fetch/OffsetCommit) reads the payload's requests.
	consumerLoop ConsumerLoopInfo
	// writeKind is WriteKindOf's, worked out before the payload is dropped so
	// CLI-side window derivation and background write accounting see the
	// registered write kind on slim mocks loaded from mocks.yaml.
	writeKind string
	// recordedCall caches RecordedCallOf's short shape string for HTTP and
	// MongoDB mocks before LeavePayloadOnDisk clears Spec, avoiding 30,000+
	// LoadPayload YAML re-decodes in the test process. recordedCallSealed is
	// true only when an ENC: seal prevented reading the shape at read time so
	// a later-registered Enterprise PayloadMutator still decrypts via LoadPayload.
	recordedCall       RecordedCall
	recordedCallSealed bool
	hasRecordedCall    bool
	// asRead is stateDigest of the mock when its payload was left on disk:
	// RecordedDocument tells by it whether the mock is still as recorded.
	asRead uint64
	// deps is DepsOf's for a kind other than HTTP whose kind registers a
	// MockDepsFunc (MySQL's prepared statements), worked out while the
	// payload was in memory: those read only the payload and the metadata
	// kept with the mock.
	deps MockDeps
}

// onDiskPredicates is every registry whose predicates read a mock's payload;
// a mock whose payload is on disk keeps each one's answer by its index.
var onDiskPredicates = [...]*mockPredicates{&carryOverHooks, &stagedHooks, &releaseHooks, &answerPlacedHooks, &idleHooks, &sessionReusableHooks, &messageDeliveryHooks}

// predicateBit is r's bit in payloadOnDisk.matched.
func predicateBit(r *mockPredicates) uint8 {
	for i, p := range onDiskPredicates {
		if p == r {
			return 1 << i
		}
	}
	panic("models: a mock predicate registry that is not in onDiskPredicates")
}

// LeavePayloadOnDisk drops m's payload from memory: src reads it back, from
// the document at at, when the mock is sent (WithPayload). m keeps what a
// replay reads of it before then (see above). It is for a mock just decoded
// whose lifetime is derived (DeriveLifetime), and nothing else holds its
// payload.
func (m *Mock) LeavePayloadOnDisk(src PayloadSource, at PayloadAt) {
	m.LeavePayloadOnDiskForOverlap(src, at, false)
}

// LeavePayloadOnDiskForOverlap is LeavePayloadOnDisk that, when computeShape
// is true (the recording lies in an overlap component), also computes and
// retains the 24-byte canonical call-shape key and read-only class before the
// payload is dropped from memory.
func (m *Mock) LeavePayloadOnDiskForOverlap(src PayloadSource, at PayloadAt, computeShape bool) {
	d := &payloadOnDisk{
		src:                     src,
		at:                      at,
		mysqlStatementLifecycle: m.IsMySQLStatementLifecycle(),
		mysqlSessionReusable:    mysqlIsSessionReusableCommand(m),
	}
	if computeShape {
		d.overlapShape, d.overlapExact, d.overlapCoarse, d.overlapIsRead, d.overlapClass, d.hasOverlapKeys = computeOverlapKeysFull(m)
	}
	d.fingerprint = requestFingerprint(m)
	d.summary, d.longSummary = keptDisplay(MockSummaryFromSpec(m))
	d.target, d.longTarget = keptDisplay(MockTargetFromSpec(m))
	d.authored = m.Spec.Authored != nil
	d.messageDelivery, _ = isBuiltInMessageDelivery(m)
	d.replaces = m.Spec.Authored.replaces()
	if method, host, path, ok := httpCallOf(m); ok {
		d.httpMethod = strings.Clone(method)
		d.httpHost = strings.Clone(host)
		d.httpPath = strings.Clone(path)
		d.hasHTTPCall = true
	}
	if ptHost, ptPort, ptMethod, ptPath, ptHdr, ok := extractHTTPPassThroughFields(m); ok {
		if d.hasHTTPCall && ptHost == d.httpHost && ptMethod == d.httpMethod && ptPath == d.httpPath {
			d.httpPassThroughPort = ptPort
			d.httpPassThroughHdr = ptHdr
			d.hasHTTPPassThrough = true
		} else {
			d.httpPassThrough = &httpPassThroughMeta{
				host:   strings.Clone(ptHost),
				port:   ptPort,
				method: strings.Clone(ptMethod),
				path:   strings.Clone(ptPath),
				header: ptHdr,
			}
		}
	}
	d.consumerLoop = consumerLoopHooks.lookup(m)
	if wk, ok := WriteKindOf(m); ok {
		d.writeKind = strings.Clone(wk)
	}
	if m.Kind == HTTP || m.Kind == Mongo {
		d.recordedCall, d.recordedCallSealed = recordedCallFromSpec(m)
		d.hasRecordedCall = true
	}
	if m.Kind == HTTP && m.Spec.HTTPReq != nil {
		// Kept for every HTTP mock, not only a cursor recording: a replay can
		// make a mock one later (curation's ReclassAsBackgroundConfig turns a
		// type: config mock into a "mocks" one and derives its lifetime
		// again, which the lax kind fallback makes a cursor recording), and
		// it must then answer StatefulSequenceKey and DepsOf as the mock
		// whole does. The cost is one body hash per HTTP mock on read.
		d.httpSequence = HTTPSequenceKey(string(m.Spec.HTTPReq.Method), m.Spec.HTTPReq.URL, m.Spec.HTTPReq.Body)
		d.hasHTTPSequence = true
	} else if fn := mockDepsFuncOf(m.Kind); fn != nil {
		d.deps = fn(m)
	}
	if f := m.Spec.Fault; f != nil {
		kept := *f
		kept.Observed = strings.Clone(f.Observed)
		d.fault = &kept
	}
	for i, r := range onDiskPredicates {
		if r.match(m) {
			d.matched |= 1 << i
		}
	}
	metadata := m.Spec.Metadata
	delete(metadata, "operation")
	m.Spec = MockSpec{
		Metadata:         metadata,
		Created:          m.Spec.Created,
		ReqTimestampMock: m.Spec.ReqTimestampMock,
		ResTimestampMock: m.Spec.ResTimestampMock,
		Async:            m.Spec.Async,
	}
	m.Noise = nil
	d.asRead = stateDigest(m)
	m.onDisk = d
}

// stateDigest digests what a mock whose payload is on disk holds of its
// document besides the payload: its identity, its metadata (as kept: without
// "operation") and its times and async block. A change to any of them since
// the read makes the mock no longer the document as recorded.
func stateDigest(m *Mock) uint64 {
	h := fnv.New64a()
	w := func(parts ...string) {
		for _, p := range parts {
			_, _ = h.Write([]byte(p))
			_, _ = h.Write([]byte{0})
		}
	}
	w(string(m.Version), m.Name, string(m.Kind), m.ConnectionID)
	keys := make([]string, 0, len(m.Spec.Metadata))
	for k := range m.Spec.Metadata {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		w(k, m.Spec.Metadata[k])
	}
	w(fmt.Sprint(m.Spec.Created), m.Spec.ReqTimestampMock.String(), m.Spec.ResTimestampMock.String())
	if a := m.Spec.Async; a != nil {
		w("async", fmt.Sprintf("%+v", *a))
	}
	return h.Sum64()
}

// RecordedDocument is m's document as its file holds it, and that file's
// format ("yaml" or "json"), when m's payload is on disk, m is still as it was
// read (its metadata, times and async block unchanged), and its source can
// hand documents back (DocumentSource). ok is false otherwise, and m is to be
// written from WithPayload. The document is the recorded one: the source's
// payload mutator does not change it.
func (m *Mock) RecordedDocument(ctx context.Context) (doc []byte, format string, ok bool, err error) {
	if !m.PayloadOnDisk() || stateDigest(m) != m.onDisk.asRead {
		return nil, "", false, nil
	}
	ds, isDoc := m.onDisk.src.(DocumentSource)
	if !isDoc {
		return nil, "", false, nil
	}
	doc, err = ds.LoadDocument(ctx, m.onDisk.at)
	if err != nil {
		return nil, "", false, err
	}
	return doc, ds.DocumentFormat(), true, nil
}

// maxKeptDisplay is the longest summary or target (MockSummaryFromSpec,
// MockTargetFromSpec) a mock whose payload is on disk keeps.
const maxKeptDisplay = 256

// keptDisplay is s as a mock whose payload is on disk keeps it: a copy of its
// own, which holds nothing of the payload, or none when s is longer than
// maxKeptDisplay (long).
func keptDisplay(s string) (kept string, long bool) {
	if len(s) > maxKeptDisplay {
		return "", true
	}
	return strings.Clone(s), false
}

// display works out of (MockSummaryFromSpec or MockTargetFromSpec) for m, a
// mock whose payload is on disk, from its payload read back as recorded:
// the source's mutator does not change it. A payload that cannot be read
// back (its file was rewritten once its set ran) has its kind's own, as a mock
// that carries nothing identifying does.
func (d *payloadOnDisk) display(m *Mock, of func(*Mock) string, unknown string) string {
	return d.displayCtx(context.Background(), m, of, unknown)
}

func (d *payloadOnDisk) displayCtx(ctx context.Context, m *Mock, of func(*Mock) string, unknown string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	read, err := d.src.LoadPayload(ctx, d.at)
	if err != nil {
		return unknown
	}
	c := *m
	c.onDisk = nil
	c.Spec = read.Spec
	return of(&c)
}

// OnDiskView is what a report reads of a mock whose payload a replay's read
// left on disk (LeavePayloadOnDisk), kept without the mock: its name and kind,
// when its request was recorded, its lifetime, and what the read kept to name
// it (its summary, target and request fingerprint), the payload read back
// for what it did not keep. A replay's lookup of a set's mocks holds a view
// of each, not the mock: the mock (the Mock, its metadata) is the set's read,
// about a kilobyte a mock, and goes once the mocks are on the agent, rather
// than for the rest of the set's run.
type OnDiskView struct {
	name       string
	kind       Kind
	recordedAt time.Time
	lifetime   Lifetime
	d          *payloadOnDisk
}

// OnDiskView is m's view (above); nil when m's payload is in memory.
func (m *Mock) OnDiskView() *OnDiskView {
	if !m.PayloadOnDisk() {
		return nil
	}
	return &OnDiskView{name: m.Name, kind: m.Kind, recordedAt: m.Spec.ReqTimestampMock, lifetime: m.TestModeInfo.Lifetime, d: m.onDisk}
}

// skeleton is the mock the view is of, as display reads it: its name and
// kind, its payload on disk.
func (v *OnDiskView) skeleton() *Mock {
	return &Mock{Name: v.name, Kind: v.kind}
}

// Summary is MockSummaryFromSpec of the mock.
func (v *OnDiskView) Summary() string {
	if v.d.longSummary {
		return v.d.display(v.skeleton(), MockSummaryFromSpec, string(v.kind))
	}
	return v.d.summary
}

// Target is MockTargetFromSpec of the mock.
func (v *OnDiskView) Target() string {
	if v.d.longTarget {
		return v.d.display(v.skeleton(), MockTargetFromSpec, "")
	}
	return v.d.target
}

// Operation is MockOperation of the mock as recorded, its payload read back:
// a read keeps none of it.
func (v *OnDiskView) Operation() string {
	return v.d.display(v.skeleton(), MockOperation, "")
}

// CallKey is MockCallKey of the mock as recorded, reading its payload back on
// demand without retaining it in memory.
func (v *OnDiskView) CallKey() string {
	return v.d.display(v.skeleton(), MockCallKey, "")
}

// OnDiskCallKeyResult holds the canonical call key computed from one on-disk
// mock payload without retaining the payload in memory. NeedsMySQLPrepared is
// true when the mock is a MySQL COM_STMT_EXECUTE packet whose SQL text must be
// resolved from the set's COM_STMT_PREPARE recordings.
type OnDiskCallKeyResult struct {
	Key                string
	NeedsMySQLPrepared bool
}

// CallKeyContext computes MockCallKey of the mock using ctx so cancellation
// stops disk reads promptly. It also reports whether a MySQL COM_STMT_EXECUTE
// recording requires prepared-statement resolution without a second disk read.
func (v *OnDiskView) CallKeyContext(ctx context.Context) (OnDiskCallKeyResult, error) {
	if v == nil || v.d == nil {
		return OnDiskCallKeyResult{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return OnDiskCallKeyResult{}, err
	}
	read, err := v.d.src.LoadPayload(ctx, v.d.at)
	if err != nil {
		if ctx.Err() != nil {
			return OnDiskCallKeyResult{}, ctx.Err()
		}
		return OnDiskCallKeyResult{}, err
	}
	if read == nil {
		return OnDiskCallKeyResult{}, fmt.Errorf("on-disk payload missing for %q", v.d.at.Name)
	}
	c := *v.skeleton()
	c.onDisk = nil
	c.Spec = read.Spec
	return onDiskCallKeyFromDecoded(&c), nil
}

func onDiskCallKeyFromDecoded(c *Mock) OnDiskCallKeyResult {
	key := MockCallKey(c)
	if key != "" {
		return OnDiskCallKeyResult{Key: key}
	}
	if c.Kind == MySQL {
		_, stmtID, _, _, isExec := MySQLPreparedStmtInfo(c)
		if isExec && stmtID != 0 {
			return OnDiskCallKeyResult{NeedsMySQLPrepared: true}
		}
	}
	return OnDiskCallKeyResult{}
}

// onDiskBatchChunk bounds how many full on-disk mock payloads are decoded into
// memory at once inside LoadOnDiskCallKeysBatch and
// LoadOnDiskMySQLPreparedInfoBatch so large sets never materialize all payloads
// simultaneously.
const onDiskBatchChunk = 64

// LoadOnDiskCallKeysBatch decodes a batch of on-disk views grouped by their
// PayloadSource in bounded chunks via BatchPayloadSource.LoadPayloadBatch when
// available, honoring ctx cancellation and returning an error if any payload
// cannot be read (so callers fail closed to notice rather than false red).
// Decoded payloads are discarded immediately after computing each call key.
func LoadOnDiskCallKeysBatch(ctx context.Context, views []*OnDiskView) ([]OnDiskCallKeyResult, error) {
	out := make([]OnDiskCallKeyResult, len(views))
	if len(views) == 0 {
		return out, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type srcGroup struct {
		src     PayloadSource
		indices []int
		ats     []PayloadAt
	}
	var groups []srcGroup
	for i, v := range views {
		if v == nil || v.d == nil {
			continue
		}
		gi := -1
		for k := range groups {
			if groups[k].src == v.d.src {
				gi = k
				break
			}
		}
		if gi < 0 {
			groups = append(groups, srcGroup{src: v.d.src})
			gi = len(groups) - 1
		}
		groups[gi].indices = append(groups[gi].indices, i)
		groups[gi].ats = append(groups[gi].ats, v.d.at)
	}
	for _, g := range groups {
		for start := 0; start < len(g.ats); start += onDiskBatchChunk {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			end := start + onDiskBatchChunk
			if end > len(g.ats) {
				end = len(g.ats)
			}
			chunkAts := g.ats[start:end]
			chunkIdx := g.indices[start:end]
			var loaded []*Mock
			var batchOK bool
			if batcher, ok := g.src.(BatchPayloadSource); ok {
				var err error
				loaded, err = batcher.LoadPayloadBatch(ctx, chunkAts)
				if err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if errors.Is(err, ErrPayloadFileReplaced) {
						return nil, err
					}
				} else if len(loaded) == len(chunkAts) {
					batchOK = true
				}
			}
			if !batchOK {
				loaded = make([]*Mock, len(chunkAts))
				for j, at := range chunkAts {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					read, err := g.src.LoadPayload(ctx, at)
					if err != nil {
						if ctx.Err() != nil {
							return nil, ctx.Err()
						}
						return nil, err
					}
					if read == nil {
						return nil, fmt.Errorf("on-disk payload missing for %q", at.Name)
					}
					loaded[j] = read
				}
			}
			for j, idx := range chunkIdx {
				if loaded[j] == nil {
					return nil, fmt.Errorf("on-disk payload missing for %q", chunkAts[j].Name)
				}
				c := *views[idx].skeleton()
				c.onDisk = nil
				c.Spec = loaded[j].Spec
				out[idx] = onDiskCallKeyFromDecoded(&c)
				loaded[j] = nil
			}
		}
	}
	return out, nil
}

// OnDiskMySQLPreparedInfo holds the prepared-statement metadata and direct call
// key extracted from one on-disk MySQL mock without retaining its payload.
type OnDiskMySQLPreparedInfo struct {
	CallKey   string
	ConnID    string
	StmtID    uint32
	SQLText   string
	IsPrepare bool
	IsExecute bool
}

// LoadOnDiskMySQLPreparedInfoBatch reads on-disk MySQL mock views in bounded
// chunks via BatchPayloadSource.LoadPayloadBatch when supported, honoring ctx
// cancellation, returning an error on unreadable payloads (fail closed), and
// discarding each payload immediately after extraction.
func LoadOnDiskMySQLPreparedInfoBatch(ctx context.Context, views []*OnDiskView) ([]OnDiskMySQLPreparedInfo, error) {
	out := make([]OnDiskMySQLPreparedInfo, len(views))
	if len(views) == 0 {
		return out, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type srcGroup struct {
		src     PayloadSource
		indices []int
		ats     []PayloadAt
	}
	var groups []srcGroup
	for i, v := range views {
		if v == nil || v.d == nil || v.kind != MySQL {
			continue
		}
		gi := -1
		for k := range groups {
			if groups[k].src == v.d.src {
				gi = k
				break
			}
		}
		if gi < 0 {
			groups = append(groups, srcGroup{src: v.d.src})
			gi = len(groups) - 1
		}
		groups[gi].indices = append(groups[gi].indices, i)
		groups[gi].ats = append(groups[gi].ats, v.d.at)
	}
	for _, g := range groups {
		for start := 0; start < len(g.ats); start += onDiskBatchChunk {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			end := start + onDiskBatchChunk
			if end > len(g.ats) {
				end = len(g.ats)
			}
			chunkAts := g.ats[start:end]
			chunkIdx := g.indices[start:end]
			var loaded []*Mock
			var batchOK bool
			if batcher, ok := g.src.(BatchPayloadSource); ok {
				var err error
				loaded, err = batcher.LoadPayloadBatch(ctx, chunkAts)
				if err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if errors.Is(err, ErrPayloadFileReplaced) {
						return nil, err
					}
				} else if len(loaded) == len(chunkAts) {
					batchOK = true
				}
			}
			if !batchOK {
				loaded = make([]*Mock, len(chunkAts))
				for j, at := range chunkAts {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					read, err := g.src.LoadPayload(ctx, at)
					if err != nil {
						if ctx.Err() != nil {
							return nil, ctx.Err()
						}
						return nil, err
					}
					if read == nil {
						return nil, fmt.Errorf("on-disk payload missing for %q", at.Name)
					}
					loaded[j] = read
				}
			}
			for j, idx := range chunkIdx {
				if loaded[j] == nil {
					return nil, fmt.Errorf("on-disk payload missing for %q", chunkAts[j].Name)
				}
				c := *views[idx].skeleton()
				c.onDisk = nil
				c.Spec = loaded[j].Spec
				connID, stmtID, sqlText, isPrep, isExec := MySQLPreparedStmtInfo(&c)
				out[idx] = OnDiskMySQLPreparedInfo{
					CallKey:   MockCallKey(&c),
					ConnID:    connID,
					StmtID:    stmtID,
					SQLText:   sqlText,
					IsPrepare: isPrep,
					IsExecute: isExec,
				}
				loaded[j] = nil
			}
		}
	}
	return out, nil
}

// MySQLPreparedStmtInfo returns MySQLPreparedStmtInfo of the mock as recorded,
// reading its payload back on demand without retaining it in memory.
func (v *OnDiskView) MySQLPreparedStmtInfo() (connID string, stmtID uint32, sqlText string, isPrepare, isExecute bool) {
	return v.MySQLPreparedStmtInfoContext(context.Background())
}

// MySQLPreparedStmtInfoContext returns MySQLPreparedStmtInfo of the mock as
// recorded using ctx so cancellation stops disk reads promptly.
func (v *OnDiskView) MySQLPreparedStmtInfoContext(ctx context.Context) (connID string, stmtID uint32, sqlText string, isPrepare, isExecute bool) {
	if v == nil || v.d == nil || v.kind != MySQL {
		return "", 0, "", false, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	read, err := v.d.src.LoadPayload(ctx, v.d.at)
	if err != nil || read == nil {
		return "", 0, "", false, false
	}
	c := *v.skeleton()
	c.onDisk = nil
	c.Spec = read.Spec
	return MySQLPreparedStmtInfo(&c)
}

// RequestFingerprint is the mock's Mock.RequestFingerprint.
func (v *OnDiskView) RequestFingerprint() string { return v.d.fingerprint }

// RecordedAt is when the mock's request was recorded (its
// Spec.ReqTimestampMock).
func (v *OnDiskView) RecordedAt() time.Time { return v.recordedAt }

// Lifetime is the mock's TestModeInfo.Lifetime.
func (v *OnDiskView) Lifetime() Lifetime { return v.lifetime }

// IndexEntryFrom is a copy of m, a mock whose payload is on disk
// (LeavePayloadOnDisk), whose payload src reads back from the same place in
// its file: the entry a read of a mock file left, reused for a later read of a
// file of the same content (mockdb's index cache). The copy is m as that read
// left it, unpooled, and shares nothing a replay changes in place with m: its
// metadata, async block and origin are its own. It is nil when m's payload is
// not on disk.
func (m *Mock) IndexEntryFrom(src PayloadSource) *Mock {
	if !m.PayloadOnDisk() {
		return nil
	}
	c := *m
	c.pooled = false
	c.spilled = nil
	d := *m.onDisk
	d.src = src
	c.onDisk = &d
	if m.Spec.Metadata != nil {
		c.Spec.Metadata = maps.Clone(m.Spec.Metadata)
	}
	if m.Spec.Async != nil {
		a := *m.Spec.Async
		c.Spec.Async = &a
	}
	c.Origin = m.Origin.clone()
	return &c
}

// IndexEntryBytes estimates the heap m, a mock whose payload is on disk, holds
// of its own: the Mock and what LeavePayloadOnDisk kept of it (its strings,
// metadata, async block and origin, and the payload's place and the answers
// read from it). It is what a kept entry costs a cache of entries, 0 when m's
// payload is not on disk.
func (m *Mock) IndexEntryBytes() int64 {
	if !m.PayloadOnDisk() {
		return 0
	}
	// A string's bytes are allocated in a size class, a little more than
	// its length; a map takes its header and groups of eight slots, each
	// slot a key's and a value's string header, filled to seven.
	const slot = 2 * int(unsafe.Sizeof(""))
	str := func(s string) int {
		if s == "" {
			return 0
		}
		return len(s) + 8
	}
	n := int(unsafe.Sizeof(*m)) + int(unsafe.Sizeof(*m.onDisk))
	n += str(string(m.Version)) + str(m.Name) + str(string(m.Kind)) + str(m.ConnectionID) + str(m.Start) + str(m.StartRef)
	if md := m.Spec.Metadata; md != nil {
		n += 48 + max(1, (len(md)+6)/7)*(8+8*slot)
		for k, v := range md {
			n += str(k) + str(v)
		}
	}
	if a := m.Spec.Async; a != nil {
		n += int(unsafe.Sizeof(*a)) + str(a.Lane) + str(a.AnchorAfter)
	}
	if o := m.Origin; o != nil {
		n += int(unsafe.Sizeof(*o)) + str(o.Clock) + str(o.Comm) + str(o.Exe)
	}
	d := m.onDisk
	// d.at.Name is m.Name's string, not a copy.
	n += str(d.summary) + str(d.target) + str(d.fingerprint) + str(d.httpSequence) + str(d.consumerLoop.ClientID) + str(d.writeKind)
	for _, k := range d.deps.Provides {
		n += int(unsafe.Sizeof(k)) + str(k)
	}
	for _, r := range d.deps.Requires {
		n += int(unsafe.Sizeof(r)) + str(r.Key)
	}
	if f := d.fault; f != nil {
		n += int(unsafe.Sizeof(*f)) + str(f.Observed)
	}
	if pt := d.httpPassThrough; pt != nil {
		n += int(unsafe.Sizeof(*pt)) + str(pt.host) + str(pt.method) + str(pt.path)
		if pt.header != nil {
			n += 48 + max(1, (len(pt.header)+6)/7)*(8+8*slot)
			for k, vs := range pt.header {
				n += str(k)
				for _, v := range vs {
					n += str(v)
				}
			}
		}
	} else if d.httpPassThroughHdr != nil {
		n += 48 + max(1, (len(d.httpPassThroughHdr)+6)/7)*(8+8*slot)
		for k, vs := range d.httpPassThroughHdr {
			n += str(k)
			for _, v := range vs {
				n += str(v)
			}
		}
	}
	return int64(n)
}

// PayloadOnDisk reports whether m's payload was left on disk
// (LeavePayloadOnDisk): m is not the mock as recorded until WithPayload reads
// it back.
func (m *Mock) PayloadOnDisk() bool { return m != nil && m.onDisk != nil }

// PayloadDiskBytes returns the on-disk document length in bytes when m's
// payload was left on disk, or 0 if m is already in memory.
func (m *Mock) PayloadDiskBytes() int {
	if !m.PayloadOnDisk() {
		return 0
	}
	return m.onDisk.at.Length
}

// WithPayload is the mock to send: m itself when its payload is in memory,
// else a copy of m with its payload read back from its file and changed by the
// source's mutator. The copy is to be sent and dropped: m keeps its payload on
// disk, so holding m holds no payload.
func (m *Mock) WithPayload(ctx context.Context) (*Mock, error) {
	if !m.PayloadOnDisk() {
		return m, nil
	}
	d := m.onDisk
	read, err := d.src.LoadPayload(ctx, d.at)
	if err != nil {
		return nil, err
	}
	c := m.ShallowCopy()
	c.onDisk = nil
	c.Spec = read.Spec
	c.Noise = read.Noise
	if err := MutatePayload(ctx, c, d.src.PayloadMutator()); err != nil {
		return nil, err
	}
	return c, nil
}

// WithPayloads resolves a batch of mocks for sending, preserving order without
// mutating caller slices. Mocks whose payloads were left on disk are grouped by
// their PayloadSource: sources implementing BatchPayloadSource read all mocks
// for that source in a single LoadPayloadBatch call, and sources with a
// BatchPayloadMutator mutate them in a single call (falling back to single-mock
// LoadPayload / PayloadMutator otherwise). Returns the resolved mocks and how
// many were read back from disk.
func WithPayloads(ctx context.Context, mocks []*Mock) ([]*Mock, int64, error) {
	out := make([]*Mock, len(mocks))
	if len(mocks) == 0 {
		return out, 0, nil
	}

	type srcGroup struct {
		src     PayloadSource
		indices []int
		ats     []PayloadAt
	}
	var groups []srcGroup
	var readBack int64

	for i, m := range mocks {
		if !m.PayloadOnDisk() {
			out[i] = m
			continue
		}
		readBack++
		d := m.onDisk
		gi := -1
		for k := range groups {
			if groups[k].src == d.src {
				gi = k
				break
			}
		}
		if gi < 0 {
			groups = append(groups, srcGroup{src: d.src})
			gi = len(groups) - 1
		}
		groups[gi].indices = append(groups[gi].indices, i)
		groups[gi].ats = append(groups[gi].ats, d.at)
	}

	for _, g := range groups {
		var loaded []*Mock
		if batcher, ok := g.src.(BatchPayloadSource); ok {
			var err error
			loaded, err = batcher.LoadPayloadBatch(ctx, g.ats)
			if err != nil {
				return nil, readBack, err
			}
			if len(loaded) != len(g.ats) {
				return nil, readBack, fmt.Errorf("batch payload load returned %d mocks, want %d", len(loaded), len(g.ats))
			}
		} else {
			loaded = make([]*Mock, len(g.ats))
			for j, at := range g.ats {
				read, err := g.src.LoadPayload(ctx, at)
				if err != nil {
					return nil, readBack, err
				}
				loaded[j] = read
			}
		}

		groupCopies := make([]*Mock, len(g.indices))
		for j, idx := range g.indices {
			c := mocks[idx].ShallowCopy()
			c.onDisk = nil
			c.Spec = loaded[j].Spec
			c.Noise = loaded[j].Noise
			groupCopies[j] = c
			out[idx] = c
		}

		if bmSrc, ok := g.src.(BatchPayloadMutatorSource); ok {
			if bm := bmSrc.BatchPayloadMutator(); bm != nil {
				before := make([]poolKey, len(groupCopies))
				for j, c := range groupCopies {
					before[j] = poolKeyOf(c)
				}
				if err := bm(ctx, groupCopies); err != nil {
					var refusal *MockPayloadRefusal
					if errors.As(err, &refusal) {
						return nil, readBack, err
					}
					name := ""
					if len(before) > 0 {
						name = before[0].name
					}
					return nil, readBack, &MockPayloadRefusal{Mock: name, Err: err}
				}
				for j, c := range groupCopies {
					if after := poolKeyOf(c); after != before[j] {
						return nil, readBack, fmt.Errorf("%w: mock %q, before %+v, after %+v", ErrPayloadMutatorChangedMock, before[j].name, before[j], after)
					}
				}
				continue
			}
		}

		if mut := g.src.PayloadMutator(); mut != nil {
			for _, c := range groupCopies {
				if err := MutatePayload(ctx, c, mut); err != nil {
					return nil, readBack, err
				}
			}
		}
	}

	return out, readBack, nil
}

// MutatePayload has mutate change m's payload, and fails when mutate fails
// (MockPayloadRefusal) or changed anything else that decides m's pool or its
// place in it (ErrPayloadMutatorChangedMock). A nil mutate changes nothing.
func MutatePayload(ctx context.Context, m *Mock, mutate PayloadMutator) error {
	if mutate == nil {
		return nil
	}
	before := poolKeyOf(m)
	if err := mutate(ctx, m); err != nil {
		return &MockPayloadRefusal{Mock: before.name, Err: err}
	}
	if after := poolKeyOf(m); after != before {
		return fmt.Errorf("%w: mock %q, before %+v, after %+v", ErrPayloadMutatorChangedMock, before.name, before, after)
	}
	return nil
}

// poolKey is what of a mock decides its pool and its place in it.
type poolKey struct {
	name, kind, typ, lifetime string
	info                      TestModeInfo
	req, res                  int64
}

func poolKeyOf(m *Mock) poolKey {
	return poolKey{
		name:     m.Name,
		kind:     string(m.Kind),
		typ:      m.Spec.Metadata["type"],
		lifetime: m.Spec.Metadata[MetadataLifetimeKey],
		info:     m.TestModeInfo,
		req:      m.Spec.ReqTimestampMock.UnixNano(),
		res:      m.Spec.ResTimestampMock.UnixNano(),
	}
}
