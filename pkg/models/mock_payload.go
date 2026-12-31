package models

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"net/url"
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

// StreamPayloadSource is an optional PayloadSource capability that opens the
// backing mock file once and yields decoded mocks in order in chunks bounded
// by maxChunkBytes (0 or negative means one mock at a time). Callers must not
// retain the yielded slice across invocations so peak hydrated memory stays
// bounded inside a single batched-v1 wire frame.
type StreamPayloadSource interface {
	StreamPayloads(ctx context.Context, ats []PayloadAt, maxChunkBytes int, yield func(startIdx int, loaded []*Mock) error) error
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

// PayloadBatchPrefetcher prefetches external resources (for example, batched
// KMS plaintexts) across a whole wire batch of mocks before per-mock
// PayloadMutator calls run.
type PayloadBatchPrefetcher func(ctx context.Context, mocks []*Mock) error

// BatchPayloadPrefetchSource is an optional PayloadSource capability that
// registers a PayloadBatchPrefetcher separately from PayloadMutator so
// streaming hydration (ForEachPayload) can collect encrypted token carriers
// across an entire wire batch in one prefetch pass before streaming full
// bodies one mock at a time.
type BatchPayloadPrefetchSource interface {
	SetBatchPayloadPrefetcher(prefetch PayloadBatchPrefetcher)
	BatchPayloadPrefetcher() PayloadBatchPrefetcher
}

// RawPayloadStreamSource is an optional PayloadSource capability that opens
// the backing file once, streams each document's raw bytes sequentially via a
// reused buffer, and lazily decodes only documents for which decode is called.
type RawPayloadStreamSource interface {
	StreamRawPayloads(ctx context.Context, ats []PayloadAt, yield func(idx int, raw []byte, decode func() (*Mock, error)) error) error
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

type onDiskHTTPCall struct {
	method      string
	host        string
	path        string
	sequence    string
	hasCall     bool
	hasSequence bool
}

type onDiskOverlap struct {
	shape  uint64
	exact  uint64
	coarse uint64
	isRead bool
	class  OutsideCallClass
}

type onDiskRecordedCall struct {
	call   RecordedCall
	sealed bool
}

// internHTTPMethod returns a compile-time constant for standard HTTP methods
// so LeavePayloadOnDisk does not heap-allocate a cloned string per mock.
func internHTTPMethod(m string) string {
	switch m {
	case "GET":
		return "GET"
	case "POST":
		return "POST"
	case "PUT":
		return "PUT"
	case "DELETE":
		return "DELETE"
	case "PATCH":
		return "PATCH"
	case "HEAD":
		return "HEAD"
	case "OPTIONS":
		return "OPTIONS"
	case "CONNECT":
		return "CONNECT"
	case "TRACE":
		return "TRACE"
	default:
		return strings.Clone(m)
	}
}

// internWriteKind returns a compile-time constant for common static write-kind
// strings instead of heap-cloning them per mock.
func internWriteKind(wk string) string {
	switch wk {
	case "":
		return ""
	case "insert":
		return "insert"
	case "update":
		return "update"
	case "delete":
		return "delete"
	case "findAndModify":
		return "findAndModify"
	case "bulkWrite":
		return "bulkWrite"
	case "write":
		return "write"
	default:
		return strings.Clone(wk)
	}
}

// payloadOnDisk is where a mock's payload was left, and what the replay asks
// of the payload, answered before it was. Protocol-rare metadata lives in
// optional sub-structs (nil unless populated) so non-matching protocols pay
// only one pointer instead of hundreds of zero bytes.
type payloadOnDisk struct {
	src PayloadSource
	at  PayloadAt
	// summary and target are MockSummaryFromSpec's and MockTargetFromSpec's,
	// when no longer than maxKeptDisplay. A longer one (a Mongo mock's carries
	// its whole recorded command) is not kept (longSummary, longTarget): it
	// is worked out again from the payload when it is asked for, which only
	// a report naming the mock does.
	summary, target string
	bgShapeKey      string
	// fingerprint is RequestFingerprint's.
	fingerprint string
	// replaces is Replaces': the recording a derived mock replaces in its
	// own test.
	replaces string
	// writeKind is WriteKindOf's, worked out before the payload is dropped so
	// CLI-side window derivation and background write accounting see the
	// registered write kind on slim mocks loaded from mocks.yaml.
	writeKind string
	// asRead is stateDigest of the mock when its payload was left on disk:
	// RecordedDocument tells by it whether the mock is still as recorded.
	asRead uint64
	// fault is a copy of the mock's Spec.Fault (FaultOf), nil for none: what
	// a replay's summary names when the mock was served (FaultServed).
	fault *Fault
	// httpPassThrough keeps HTTP passthrough metadata ONLY when the parsed
	// host/method/path differ from httpCall (or httpCall is nil). In the common
	// case, AnsweredByPassThrough reuses httpCall's host/method/path with
	// httpPassThroughPort and httpPassThroughHdr (nil unless a header matches
	// a telemetry fingerprint), avoiding per-mock heap allocations for 30k-mock
	// HTTP/SQS sets.
	httpPassThrough    *httpPassThroughMeta
	httpPassThroughHdr map[string][]string
	// httpCall retains httpCallOf(m) and HTTPSequenceKey for HTTP/HTTP2 mocks
	// (nil for all non-HTTP protocols).
	httpCall *onDiskHTTPCall
	// overlap holds the compact 24-byte overlap identity computed ONLY when
	// computeShape is true (nil for all non-overlap mocks).
	overlap *onDiskOverlap
	// consumerLoop is ConsumerLoopOf's (nil when Role == 0).
	consumerLoop *ConsumerLoopInfo
	// recordedCall caches RecordedCallOf's short shape string for HTTP and
	// MongoDB mocks before LeavePayloadOnDisk clears Spec (nil for other kinds).
	recordedCall *onDiskRecordedCall
	// deps is DepsOf's for a kind other than HTTP whose kind registers a
	// MockDepsFunc (nil when empty).
	deps *MockDeps
	// httpPassThroughPort pairs with hasHTTPPassThrough.
	httpPassThroughPort uint32
	// matched has the bit of each registry in onDiskPredicates that matched
	// the mock.
	matched uint8
	// Packed boolean flags (zero padding waste).
	longSummary             bool
	longTarget              bool
	mysqlStatementLifecycle bool
	mysqlSessionReusable    bool
	authored                bool
	messageDelivery         bool
	hasHTTPPassThrough      bool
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
		shape, exact, coarse, isRead, cls, ok := computeOverlapKeysFull(m)
		if ok {
			d.overlap = &onDiskOverlap{
				shape:  shape,
				exact:  exact,
				coarse: coarse,
				isRead: isRead,
				class:  cls,
			}
		}
	}
	d.fingerprint = requestFingerprint(m)
	d.summary, d.longSummary = keptDisplay(MockSummaryFromSpec(m))
	d.target, d.longTarget = keptDisplay(MockTargetFromSpec(m))
	d.bgShapeKey = strings.Clone(MockBackgroundShapeKey(m))
	d.authored = m.Spec.Authored != nil
	d.messageDelivery, _ = isBuiltInMessageDelivery(m)
	d.replaces = m.Spec.Authored.replaces()
	if method, host, path, ok := httpCallOf(m); ok {
		d.httpCall = &onDiskHTTPCall{
			method:  internHTTPMethod(method),
			host:    strings.Clone(host),
			path:    strings.Clone(path),
			hasCall: true,
		}
	}
	if ptHost, ptPort, ptMethod, ptPath, ptHdr, ok := extractHTTPPassThroughFields(m); ok {
		if d.httpCall != nil && d.httpCall.hasCall && ptHost == d.httpCall.host && ptMethod == d.httpCall.method && ptPath == d.httpCall.path {
			d.httpPassThroughPort = ptPort
			d.httpPassThroughHdr = ptHdr
			d.hasHTTPPassThrough = true
		} else {
			d.httpPassThrough = &httpPassThroughMeta{
				host:   strings.Clone(ptHost),
				port:   ptPort,
				method: internHTTPMethod(ptMethod),
				path:   strings.Clone(ptPath),
				header: ptHdr,
			}
		}
	}
	if cl := consumerLoopHooks.lookup(m); cl.Role != 0 || cl.ClientID != "" {
		clCopy := cl
		d.consumerLoop = &clCopy
	}
	if wk, ok := WriteKindOf(m); ok {
		d.writeKind = internWriteKind(wk)
	}
	if m.Kind == HTTP || m.Kind == Mongo {
		rc, sealed := recordedCallFromSpec(m)
		d.recordedCall = &onDiskRecordedCall{call: rc, sealed: sealed}
	}
	if m.Kind == HTTP && m.Spec.HTTPReq != nil {
		// Kept for every HTTP mock, not only a cursor recording: a replay can
		// make a mock one later (curation's ReclassAsBackgroundConfig turns a
		// type: config mock into a "mocks" one and derives its lifetime
		// again, which the lax kind fallback makes a cursor recording), and
		// it must then answer StatefulSequenceKey and DepsOf as the mock
		// whole does. The cost is one body hash per HTTP mock on read.
		if d.httpCall == nil {
			d.httpCall = &onDiskHTTPCall{}
		}
		d.httpCall.sequence = HTTPSequenceKey(string(m.Spec.HTTPReq.Method), m.Spec.HTTPReq.URL, m.Spec.HTTPReq.Body)
		d.httpCall.hasSequence = true
	} else if fn := mockDepsFuncOf(m.Kind); fn != nil {
		if deps := fn(m); len(deps.Provides) > 0 || len(deps.Requires) > 0 {
			d.deps = &deps
		}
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
// left on disk (LeavePayloadOnDisk), kept without the mock or its
// *payloadOnDisk indexing state: its name and kind, when its request was
// recorded, its lifetime, its on-disk source/offset, and what the read kept to
// name it (its summary, target and request fingerprint), the payload read back
// for what it did not keep. Because OnDiskView holds no pointer to
// *payloadOnDisk, dropping the mock slices before Test 1 allows GC to reclaim
// every *Mock and *payloadOnDisk (and its protocol indexing sub-structs)
// before the test loop begins.
type OnDiskView struct {
	name        string
	kind        Kind
	recordedAt  time.Time
	lifetime    Lifetime
	src         PayloadSource
	at          PayloadAt
	summary     string
	target      string
	bgShapeKey  string
	fingerprint string
	longSummary bool
	longTarget  bool
}

// OnDiskView is m's view (above); nil when m's payload is in memory.
func (m *Mock) OnDiskView() *OnDiskView {
	if !m.PayloadOnDisk() {
		return nil
	}
	d := m.onDisk
	return &OnDiskView{
		name:        m.Name,
		kind:        m.Kind,
		recordedAt:  m.Spec.ReqTimestampMock,
		lifetime:    m.TestModeInfo.Lifetime,
		src:         d.src,
		at:          d.at,
		summary:     d.summary,
		target:      d.target,
		bgShapeKey:  d.bgShapeKey,
		fingerprint: d.fingerprint,
		longSummary: d.longSummary,
		longTarget:  d.longTarget,
	}
}

// skeleton is the mock the view is of, as display reads it: its name and
// kind, its payload on disk.
func (v *OnDiskView) skeleton() *Mock {
	return &Mock{Name: v.name, Kind: v.kind}
}

func (v *OnDiskView) display(of func(*Mock) string, unknown string) string {
	if v == nil || v.src == nil {
		return unknown
	}
	read, err := v.src.LoadPayload(context.Background(), v.at)
	if err != nil {
		return unknown
	}
	c := *v.skeleton()
	c.onDisk = nil
	c.Spec = read.Spec
	return of(&c)
}

// Summary is MockSummaryFromSpec of the mock.
func (v *OnDiskView) Summary() string {
	if v.longSummary {
		return v.display(MockSummaryFromSpec, string(v.kind))
	}
	return v.summary
}

// BackgroundShapeKey is MockBackgroundShapeKey of the mock computed before
// LeavePayloadOnDisk stripped its payload from memory.
func (v *OnDiskView) BackgroundShapeKey() string {
	if v == nil {
		return ""
	}
	return v.bgShapeKey
}

// Target is MockTargetFromSpec of the mock.
func (v *OnDiskView) Target() string {
	if v.longTarget {
		return v.display(MockTargetFromSpec, "")
	}
	return v.target
}

// Operation is MockOperation of the mock as recorded, its payload read back:
// a read keeps none of it.
func (v *OnDiskView) Operation() string {
	return v.display(MockOperation, "")
}

// CallKey is MockCallKey of the mock as recorded, reading its payload back on
// demand without retaining it in memory.
func (v *OnDiskView) CallKey() string {
	return v.display(MockCallKey, "")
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
	if v == nil || v.src == nil {
		return OnDiskCallKeyResult{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return OnDiskCallKeyResult{}, err
	}
	read, err := v.src.LoadPayload(ctx, v.at)
	if err != nil {
		if ctx.Err() != nil {
			return OnDiskCallKeyResult{}, ctx.Err()
		}
		return OnDiskCallKeyResult{}, err
	}
	if read == nil {
		return OnDiskCallKeyResult{}, fmt.Errorf("on-disk payload missing for %q", v.at.Name)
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
		if v == nil || v.src == nil {
			continue
		}
		gi := -1
		for k := range groups {
			if groups[k].src == v.src {
				gi = k
				break
			}
		}
		if gi < 0 {
			groups = append(groups, srcGroup{src: v.src})
			gi = len(groups) - 1
		}
		groups[gi].indices = append(groups[gi].indices, i)
		groups[gi].ats = append(groups[gi].ats, v.at)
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
		if v == nil || v.src == nil || v.kind != MySQL {
			continue
		}
		gi := -1
		for k := range groups {
			if groups[k].src == v.src {
				gi = k
				break
			}
		}
		if gi < 0 {
			groups = append(groups, srcGroup{src: v.src})
			gi = len(groups) - 1
		}
		groups[gi].indices = append(groups[gi].indices, i)
		groups[gi].ats = append(groups[gi].ats, v.at)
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
	if v == nil || v.src == nil || v.kind != MySQL {
		return "", 0, "", false, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	read, err := v.src.LoadPayload(ctx, v.at)
	if err != nil || read == nil {
		return "", 0, "", false, false
	}
	c := *v.skeleton()
	c.onDisk = nil
	c.Spec = read.Spec
	return MySQLPreparedStmtInfo(&c)
}

// RequestFingerprint is the mock's Mock.RequestFingerprint.
func (v *OnDiskView) RequestFingerprint() string { return v.fingerprint }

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
	n += str(d.summary) + str(d.target) + str(d.fingerprint) + str(d.writeKind)
	if hc := d.httpCall; hc != nil {
		n += int(unsafe.Sizeof(*hc)) + str(hc.method) + str(hc.host) + str(hc.path) + str(hc.sequence)
	}
	if ov := d.overlap; ov != nil {
		n += int(unsafe.Sizeof(*ov))
	}
	if cl := d.consumerLoop; cl != nil {
		n += int(unsafe.Sizeof(*cl)) + str(cl.ClientID)
	}
	if rc := d.recordedCall; rc != nil {
		n += int(unsafe.Sizeof(*rc)) + str(rc.call.Shape)
	}
	if dp := d.deps; dp != nil {
		n += int(unsafe.Sizeof(*dp))
		for _, k := range dp.Provides {
			n += int(unsafe.Sizeof(k)) + str(k)
		}
		for _, r := range dp.Requires {
			n += int(unsafe.Sizeof(r)) + str(r.Key)
		}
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

// ForEachPayload resolves mocks in exact order 0..len(mocks)-1 and passes each
// resolved mock to fn without retaining the entire batch's decoded payloads in
// memory at once.
//
// Contiguous runs of on-disk mocks sharing a PayloadSource are streamed using
// StreamPayloadSource when available (opening the backing file once per run):
//   - When no BatchPayloadMutator is registered, mocks are decoded and passed
//     to fn one at a time (peak 1 decoded mock).
//   - When a BatchPayloadMutator is registered, mocks are decoded in
//     byte-bounded sub-batches of at most maxBatchBytes raw on-disk bytes
//     (always at least 1 mock), mutated via BatchPayloadMutator with poolKey
//     validation, passed to fn, and cleared immediately before the next chunk.
//
// Returns the total number of mocks read back from disk and any error.
func ForEachPayload(ctx context.Context, mocks []*Mock, maxBatchBytes int, fn func(idx int, m *Mock) error) (int64, error) {
	if len(mocks) == 0 {
		return 0, nil
	}
	var readBack int64
	for pos := 0; pos < len(mocks); {
		m := mocks[pos]
		if !m.PayloadOnDisk() {
			if err := fn(pos, m); err != nil {
				return readBack, err
			}
			pos++
			continue
		}
		src := m.onDisk.src
		runEnd := pos + 1
		for runEnd < len(mocks) && mocks[runEnd].PayloadOnDisk() && mocks[runEnd].onDisk.src == src {
			runEnd++
		}
		runLen := runEnd - pos
		ats := make([]PayloadAt, runLen)
		for i := 0; i < runLen; i++ {
			ats[i] = mocks[pos+i].onDisk.at
		}

		var bm BatchPayloadMutator
		if bmSrc, ok := src.(BatchPayloadMutatorSource); ok {
			bm = bmSrc.BatchPayloadMutator()
		}
		var bp PayloadBatchPrefetcher
		if bpSrc, ok := src.(BatchPayloadPrefetchSource); ok {
			bp = bpSrc.BatchPayloadPrefetcher()
		}
		mut := src.PayloadMutator()

		// Whole-batch streaming prefetch path: when the source supports raw
		// scanning + single-mock streaming AND a separate batch prefetcher is
		// wired, collect lightweight token-bearing copies across the entire
		// wire batch in one pass (zero YAML decode on unencrypted mocks, compact
		// token-only bodies on encrypted mocks), invoke bp ONCE for the whole
		// wire batch, then stream full mock bodies one at a time through mut
		// and fn. This preserves 1-batch KMS round-trip count (~13/100 MB) while
		// keeping peak live hydrated structs bounded to one mock.
		if bp != nil && mut != nil {
			if rawSrc, okRaw := src.(RawPayloadStreamSource); okRaw {
				if streamer, okStream := src.(StreamPayloadSource); okStream {
					prefetchBatch := make([]*Mock, runLen)
					var squeezeScratch []byte
					if err := rawSrc.StreamRawPayloads(ctx, ats, func(rel int, raw []byte, decode func() (*Mock, error)) error {
						stub := mocks[pos+rel]
						// Binary/base64 protocols may hide ENC: inside base64 or
						// wrapped/escaped payloads; squeeze whitespace, breaks, and
						// splitting escapes in one linear pass and search markers on
						// the squeezed bytes, decoding the whole message on any hit.
						if isBase64EncProtocol(stub.Kind) {
							if rawNeedsDecodeForTokenPrefetch(raw, &squeezeScratch) {
								decoded, err := decode()
								if err != nil {
									return err
								}
								prefetchBatch[rel] = compactMockForTokenPrefetch(stub, decoded)
								return nil
							}
							prefetchBatch[rel] = &Mock{Name: stub.Name, Kind: stub.Kind}
							return nil
						}
						prefetchBatch[rel] = extractRawPrefetchCarrier(stub, raw)
						return nil
					}); err != nil {
						squeezeScratch = nil
						clear(prefetchBatch)
						return readBack, err
					}
					squeezeScratch = nil
					if err := bp(ctx, prefetchBatch); err != nil {
						clear(prefetchBatch)
						var refusal *MockPayloadRefusal
						if errors.As(err, &refusal) {
							return readBack, err
						}
						name := ""
						if runLen > 0 && mocks[pos] != nil {
							name = mocks[pos].Name
						}
						return readBack, &MockPayloadRefusal{Mock: name, Err: err}
					}
					clear(prefetchBatch)
					prefetchBatch = nil

					if err := streamer.StreamPayloads(ctx, ats, 0, func(startRel int, loaded []*Mock) error {
						readBack += int64(len(loaded))
						for j, raw := range loaded {
							loaded[j] = nil
							stub := mocks[pos+startRel+j]
							c := stub.ShallowCopy()
							c.onDisk = nil
							c.Spec = raw.Spec
							c.Noise = raw.Noise
							if err := MutatePayload(ctx, c, mut); err != nil {
								return err
							}
							if err := fn(pos+startRel+j, c); err != nil {
								return err
							}
						}
						return nil
					}); err != nil {
						return readBack, err
					}
					pos = runEnd
					continue
				}
			}
		}

		emitChunk := func(startRel int, loaded []*Mock) error {
			readBack += int64(len(loaded))
			if bm != nil {
				copies := make([]*Mock, len(loaded))
				before := make([]poolKey, len(loaded))
				for j, raw := range loaded {
					stub := mocks[pos+startRel+j]
					c := stub.ShallowCopy()
					c.onDisk = nil
					c.Spec = raw.Spec
					c.Noise = raw.Noise
					copies[j] = c
					before[j] = poolKeyOf(c)
					loaded[j] = nil
				}
				if err := bm(ctx, copies); err != nil {
					clear(copies)
					var refusal *MockPayloadRefusal
					if errors.As(err, &refusal) {
						return err
					}
					name := ""
					if len(before) > 0 {
						name = before[0].name
					}
					return &MockPayloadRefusal{Mock: name, Err: err}
				}
				for j, c := range copies {
					if after := poolKeyOf(c); after != before[j] {
						clear(copies)
						return fmt.Errorf("%w: mock %q, before %+v, after %+v", ErrPayloadMutatorChangedMock, before[j].name, before[j], after)
					}
				}
				for j, c := range copies {
					copies[j] = nil
					if err := fn(pos+startRel+j, c); err != nil {
						clear(copies[j:])
						return err
					}
				}
				return nil
			}
			for j, raw := range loaded {
				loaded[j] = nil
				stub := mocks[pos+startRel+j]
				c := stub.ShallowCopy()
				c.onDisk = nil
				c.Spec = raw.Spec
				c.Noise = raw.Noise
				if mut != nil {
					if err := MutatePayload(ctx, c, mut); err != nil {
						return err
					}
				}
				if err := fn(pos+startRel+j, c); err != nil {
					return err
				}
			}
			return nil
		}

		if streamer, ok := src.(StreamPayloadSource); ok {
			chunkLimit := 0
			if bm != nil {
				chunkLimit = maxBatchBytes
			}
			if err := streamer.StreamPayloads(ctx, ats, chunkLimit, emitChunk); err != nil {
				return readBack, err
			}
			pos = runEnd
			continue
		}

		if batcher, ok := src.(BatchPayloadSource); ok {
			for rel := 0; rel < runLen; {
				end := rel + 1
				if maxBatchBytes > 0 {
					bytes := ats[rel].Length
					for end < runLen && bytes+ats[end].Length <= maxBatchBytes {
						bytes += ats[end].Length
						end++
					}
				} else {
					end = runLen
				}
				loaded, err := batcher.LoadPayloadBatch(ctx, ats[rel:end])
				if err != nil {
					return readBack, err
				}
				if len(loaded) != end-rel {
					return readBack, fmt.Errorf("batch payload load returned %d mocks, want %d", len(loaded), end-rel)
				}
				if err := emitChunk(rel, loaded); err != nil {
					return readBack, err
				}
				rel = end
			}
			pos = runEnd
			continue
		}

		// Fallback for sources implementing only LoadPayload.
		for rel := 0; rel < runLen; {
			end := rel + 1
			if bm != nil {
				if maxBatchBytes > 0 {
					bytes := ats[rel].Length
					for end < runLen && bytes+ats[end].Length <= maxBatchBytes {
						bytes += ats[end].Length
						end++
					}
				} else {
					end = runLen
				}
			}
			loaded := make([]*Mock, end-rel)
			for j := 0; j < len(loaded); j++ {
				read, err := src.LoadPayload(ctx, ats[rel+j])
				if err != nil {
					return readBack, err
				}
				loaded[j] = read
			}
			if err := emitChunk(rel, loaded); err != nil {
				return readBack, err
			}
			rel = end
		}
		pos = runEnd
	}
	return readBack, nil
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

var (
	encPrefixPlainBytes   = []byte("ENC:")
	encPrefixPercentBytes = []byte("ENC%3A")
	// Base64 encodings of "ENC:" at all 3 byte alignments (mod 3):
	// offset 0 -> "RU5DO", offset 1 -> "VOQz", offset 2 -> "FTkM6".
	encPrefixB64A = []byte("RU5DO")
	encPrefixB64B = []byte("VOQz")
	encPrefixB64C = []byte("FTkM6")
)

func isBase64EncProtocol(k Kind) bool {
	switch k {
	case HTTP, HTTP2, GRPC_EXPORT, Mongo, DNS, ConnectionFailure:
		return false
	default:
		return true
	}
}

func rawHasBase64EncMarker(raw []byte) bool {
	return bytes.Contains(raw, encPrefixB64A) ||
		bytes.Contains(raw, encPrefixB64B) ||
		bytes.Contains(raw, encPrefixB64C)
}

// extractRawPrefetchCarrier scans raw YAML/JSON bytes for ENC: and ENC%3A
// token runs using the KMS token grammar (ENC:[typeTag:]keyID:payload) and
// returns a lightweight carrier mock holding only the distinct valid tokens in
// HTTPReq.Header (where replay_batch.collectMockTokens reads them via
// kms.IsEncrypted).
func extractRawPrefetchCarrier(stub *Mock, raw []byte) *Mock {
	out := &Mock{Name: stub.Name, Kind: stub.Kind}
	hasPlain := bytes.Contains(raw, encPrefixPlainBytes)
	hasPct := bytes.Contains(raw, encPrefixPercentBytes)
	if !hasPlain && !hasPct {
		return out
	}
	var hdr map[string]string
	seen := make(map[string]struct{}, 4)
	addTok := func(tok string) {
		if len(tok) <= 4 {
			return
		}
		if _, dup := seen[tok]; dup {
			return
		}
		seen[tok] = struct{}{}
		if hdr == nil {
			hdr = make(map[string]string, 4)
		}
		hdr[fmt.Sprintf("k%d", len(hdr))] = tok
	}
	if hasPlain {
		for i := 0; i < len(raw); {
			idx := bytes.Index(raw[i:], encPrefixPlainBytes)
			if idx < 0 {
				break
			}
			start := i + idx
			end, ok := matchRawEncTokenEnd(raw, start)
			if !ok {
				i = start + len(encPrefixPlainBytes)
				continue
			}
			// Skip JSON object keys shaped like "ENC:...": (both raw JSON and
			// JSON embedded inside a YAML double-quoted scalar \"ENC:...\":).
			isJSONKey := false
			quoteEnd := -1
			if end < len(raw) && raw[end] == '"' {
				quoteEnd = end + 1
			} else if end+1 < len(raw) && raw[end] == '\\' && raw[end+1] == '"' {
				quoteEnd = end + 2
			}
			if quoteEnd >= 0 {
				k := quoteEnd
				for k < len(raw) && (raw[k] == ' ' || raw[k] == '\t') {
					k++
				}
				if k < len(raw) && raw[k] == ':' {
					isJSONKey = true
				}
			}
			if !isJSONKey {
				addTok(string(raw[start:end]))
			}
			i = end
		}
	}
	if hasPct {
		for i := 0; i < len(raw); {
			idx := bytes.Index(raw[i:], encPrefixPercentBytes)
			if idx < 0 {
				break
			}
			start := i + idx
			end := start + len(encPrefixPercentBytes)
			for end < len(raw) && isPctEncScanByte(raw[end]) {
				if raw[end] == '%' && (end+2 >= len(raw) || !isHexDigitByte(raw[end+1]) || !isHexDigitByte(raw[end+2])) {
					break
				}
				end++
			}
			if decoded, err := url.QueryUnescape(string(raw[start:end])); err == nil {
				hasLeadingSlash := (start > 0 && raw[start-1] == '/') ||
					(start >= 3 && raw[start-3] == '%' && raw[start-2] == '2' && (raw[start-1] == 'F' || raw[start-1] == 'f'))
				decBytes := []byte(decoded)
				for j := 0; j < len(decBytes); {
					dIdx := bytes.Index(decBytes[j:], encPrefixPlainBytes)
					if dIdx < 0 {
						break
					}
					dStart := j + dIdx
					slashBefore := (dStart == 0 && hasLeadingSlash) || (dStart > 0 && decBytes[dStart-1] == '/')
					if tokEnd, ok := matchRawEncTokenEndWithPrefix(decBytes, dStart, slashBefore); ok {
						addTok(decoded[dStart:tokEnd])
						j = tokEnd
						continue
					}
					j = dStart + len(encPrefixPlainBytes)
				}
			}
			i = end
		}
	}
	if len(hdr) > 0 {
		out.Spec.HTTPReq = &HTTPReq{Header: hdr}
	}
	return out
}

const minEncEnvelopeBytes = 12 + 16 // AES-GCM 12-byte nonce + 16-byte tag

func isEncKeyIDByte(c byte) bool {
	return (c >= 'A' && c <= 'Z') ||
		(c >= 'a' && c <= 'z') ||
		(c >= '0' && c <= '9') ||
		c == '-' || c == '_'
}

func isEncPayloadStdByte(c byte) bool {
	return isEncKeyIDByte(c) || c == '+' || c == '/' || c == '='
}

func isPctEncScanByte(c byte) bool {
	return isEncKeyIDByte(c) || c == '%' || c == ':' || c == '+' || c == '='
}

func isHexDigitByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isEncTypeTagBytes(b []byte) bool {
	switch string(b) {
	case "string", "number", "boolean", "null":
		return true
	}
	return false
}

func isValidEncPayloadURL(b []byte) bool {
	if len(b) < 38 { // RawURLEncoding.EncodedLen(28) == 38
		return false
	}
	dec, err := base64.RawURLEncoding.DecodeString(string(b))
	return err == nil && len(dec) >= minEncEnvelopeBytes
}

func isValidEncPayloadStd(b []byte) bool {
	if len(b) < 40 { // StdEncoding.EncodedLen(28) == 40
		return false
	}
	dec, err := base64.StdEncoding.DecodeString(string(b))
	return err == nil && len(dec) >= minEncEnvelopeBytes
}

// matchRawEncTokenEnd parses a single KMS ENC: token starting at raw[start:]
// following the grammar ENC:[typeTag:]keyID:payload. It stops modern URL-safe
// payloads at the first byte outside [A-Za-z0-9_-] when the greedy StdEncoding
// run fails base64 validation or when the token sits inside a URL path segment
// (/ENC:.../...), while still recognizing legacy StdEncoding tokens containing
// +, /, or =.
func matchRawEncTokenEnd(raw []byte, start int) (int, bool) {
	return matchRawEncTokenEndWithPrefix(raw, start, start > 0 && raw[start-1] == '/')
}

func matchRawEncTokenEndWithPrefix(raw []byte, start int, precededBySlash bool) (int, bool) {
	p := start + len(encPrefixPlainBytes)
	if p >= len(raw) {
		return 0, false
	}
	j := p
	for j < len(raw) && isEncKeyIDByte(raw[j]) {
		j++
	}
	if j == p || j >= len(raw) || raw[j] != ':' {
		return 0, false
	}
	pStart := -1
	if isEncTypeTagBytes(raw[p:j]) {
		kStart := j + 1
		kEnd := kStart
		for kEnd < len(raw) && isEncKeyIDByte(raw[kEnd]) {
			kEnd++
		}
		if kEnd > kStart && kEnd < len(raw) && raw[kEnd] == ':' {
			pStart = kEnd + 1
		}
	}
	if pStart < 0 {
		pStart = j + 1
	}
	if pStart >= len(raw) {
		return 0, false
	}
	pEndURL := pStart
	for pEndURL < len(raw) && isEncKeyIDByte(raw[pEndURL]) {
		pEndURL++
	}
	pEndStd := pEndURL
	for pEndStd < len(raw) && isEncPayloadStdByte(raw[pEndStd]) {
		pEndStd++
	}
	if pEndStd == pEndURL {
		if isValidEncPayloadURL(raw[pStart:pEndURL]) {
			return pEndURL, true
		}
		return 0, false
	}
	// Cut at '/' when the URL-safe payload before '/' is already a valid token
	// and either:
	//   - it is preceded by '/' (URL path segment /v1/sessions/<tok>/orders), or
	//   - the text after '/' starts another "ENC:" token (e.g. ?q=<tok1>%2F<tok2>
	//     or ?q=<tok1>%2Ffoo%2F<tok2> where pEndStd stops at ':' right after "/ENC").
	if pEndURL > pStart && raw[pEndURL] == '/' && isValidEncPayloadURL(raw[pStart:pEndURL]) {
		if precededBySlash ||
			bytes.HasPrefix(raw[pEndURL+1:], encPrefixPlainBytes) ||
			(pEndStd < len(raw) && raw[pEndStd] == ':' && bytes.HasSuffix(raw[pEndURL:pEndStd], []byte("/ENC"))) {
			return pEndURL, true
		}
	}
	if isValidEncPayloadStd(raw[pStart:pEndStd]) {
		return pEndStd, true
	}
	if pEndURL > pStart && isValidEncPayloadURL(raw[pStart:pEndURL]) {
		return pEndURL, true
	}
	return 0, false
}

const maxKeptSqueezeScratchBytes = 1 << 20 // cap retained per-batch scratch at 1 MiB

var yamlCanonicalTagPrefixBytes = []byte("tag:yaml.org,2002:")

func rawHasAnyPrefetchMarker(b []byte) bool {
	return rawHasBase64EncMarker(b) ||
		bytes.Contains(b, encPrefixPlainBytes) ||
		bytes.Contains(b, encPrefixPercentBytes)
}

// rawNeedsDecodeForTokenPrefetch reports in one linear O(N) forward pass
// whether raw YAML/JSON bytes for a binary/base64 protocol could hold a KMS
// ENC: token (plain, percent-encoded, base64-encoded, or split/hidden across
// whitespace, line breaks, or escapes) and therefore require full Pass-1
// decoding.
//
// Principle: squeeze, then search.
//   - Bytes with no line break, whitespace, or backslash are searched directly.
//   - Otherwise, one forward pass squeezes raw into a reused scratch buffer
//     (capped at 1 MiB), dropping spaces, tabs, raw line breaks, and the
//     escapes \n, \r, \t, \", \<LF>, \<CR>, \<CR><LF>; pairing \\ first so
//     \\n/\\r/\\t/\\"/\\x never eat or misclassify the following byte;
//     unescaping \/ to '/'; and forcing decode on \x, \u, \U, or non-ASCII
//     escapes.
//   - Any marker hit in the squeezed bytes decodes the whole message so
//     multi-token mocks never drop a wrapped sibling token.
func rawNeedsDecodeForTokenPrefetch(raw []byte, scratch *[]byte) bool {
	if len(raw) == 0 {
		return false
	}
	if bytes.Contains(raw, yamlCanonicalTagPrefixBytes) {
		return true
	}
	if bytes.IndexByte(raw, '\n') < 0 &&
		bytes.IndexByte(raw, '\r') < 0 &&
		bytes.IndexByte(raw, '\\') < 0 &&
		bytes.IndexByte(raw, ' ') < 0 &&
		bytes.IndexByte(raw, '\t') < 0 &&
		bytes.IndexByte(raw, 0xC2) < 0 {
		return rawHasAnyPrefetchMarker(raw)
	}
	squeezed, forceDecode := squeezeRawForTokenSearch(raw, scratch)
	if forceDecode {
		return true
	}
	return rawHasAnyPrefetchMarker(squeezed)
}

// squeezeRawForTokenSearch writes raw into *scratch (reused up to 1 MiB) in a
// single linear forward pass, stripping whitespace, line breaks, and
// token-splitting escapes while pairing \\ first. Returns (nil, true) when a
// hex/unicode or non-ASCII escape requires full Pass-1 decode.
func squeezeRawForTokenSearch(raw []byte, scratch *[]byte) ([]byte, bool) {
	var buf []byte
	if len(raw) > maxKeptSqueezeScratchBytes || scratch == nil {
		buf = make([]byte, 0, len(raw))
	} else {
		if cap(*scratch) < len(raw) {
			*scratch = make([]byte, 0, len(raw))
		}
		buf = (*scratch)[:0]
	}
	n := len(raw)
	chunkStart := 0
	for i := 0; i < n; {
		c := raw[i]
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' && c != '\\' && (c != 0xC2 || i+1 >= n || raw[i+1] != 0x85) {
			i++
			continue
		}
		if i > chunkStart {
			buf = append(buf, raw[chunkStart:i]...)
		}
		if c == 0xC2 {
			i += 2
			chunkStart = i
			continue
		}
		if c != '\\' {
			i++
			chunkStart = i
			continue
		}
		if i+1 >= n {
			buf = append(buf, '\\')
			i++
			chunkStart = i
			continue
		}
		next := raw[i+1]
		switch next {
		case '\\':
			buf = append(buf, '\\', '\\')
			i += 2
		case 'x', 'u', 'U':
			return nil, true
		case '\n', '\r':
			i += 2
			if next == '\r' && i < n && raw[i] == '\n' {
				i++
			}
		case 'n', 'r', 't', '"':
			i += 2
		case '/':
			buf = append(buf, '/')
			i += 2
		default:
			if next >= 0x80 {
				return nil, true
			}
			buf = append(buf, '\\', next)
			i += 2
		}
		chunkStart = i
	}
	if chunkStart < n {
		buf = append(buf, raw[chunkStart:n]...)
	}
	return buf, false
}

// compactMockForTokenPrefetch preserves binary/base64 protocol payloads intact
// when raw bytes matched a base64-aligned ENC: signature.
func compactMockForTokenPrefetch(stub, raw *Mock) *Mock {
	out := &Mock{
		Name: stub.Name,
		Kind: stub.Kind,
	}
	if raw == nil {
		return out
	}
	out.Spec.Metadata = raw.Spec.Metadata
	out.Spec.MySQLRequests = raw.Spec.MySQLRequests
	out.Spec.MySQLResponses = raw.Spec.MySQLResponses
	out.Spec.PostgresRequestsV2 = raw.Spec.PostgresRequestsV2
	out.Spec.PostgresResponsesV2 = raw.Spec.PostgresResponsesV2
	out.Spec.PostgresV3 = raw.Spec.PostgresV3
	out.Spec.GenericRequests = raw.Spec.GenericRequests
	out.Spec.GenericResponses = raw.Spec.GenericResponses
	return out
}
