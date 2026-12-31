package integrations

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// Calendar-date zone-match ranks on OutsideWriteDiff. Zero (the unset default)
// preserves existing recorded-order behavior. Used strictly to ORDER candidates
// within the same pause/fit group (lowest rank first, then recorded order),
// never to refuse or move a candidate across groups.
const (
	OutsideDateZoneKnown       uint8 = dynamicval.DateZoneRankKnownZone
	OutsideDateZoneOtherOffset uint8 = dynamicval.DateZoneRankOtherOffset
	OutsideDateZoneMismatch    uint8 = dynamicval.DateZoneRankMismatch
)

// OutsideWriteDiff describes one difference observed between a live call and a
// candidate outside-of-test recording, carrying the dynamicval judge result so
// every protocol uses one shared definition of "changed".
type OutsideWriteDiff struct {
	Verdict        dynamicval.Verdict
	Kind           dynamicval.Kind
	MarkedOrMasked bool
	ListOrderOnly  bool
	// DateZoneRank orders date-bearing candidates within the same pause/fit
	// group: 0 = every changed date fits in a known zone (or unset), 1 = fits
	// only through another timezone offset, 2 = dates do not stand at the same
	// clock distance. Ordering only; never refuses and never moves groups.
	DateZoneRank uint8
}

// OutsideWriteDateZoneRank returns the worst (highest) DateZoneRank across
// diffs (clamped to 0..2), so a call with multiple changed dates ranks 0 only
// when every changed date fits in a known zone, 1 when at least one fits only
// through another offset (and none mismatches), and 2 when any date mismatches.
// Empty or unset diffs return 0.
func OutsideWriteDateZoneRank(diffs []OutsideWriteDiff) uint8 {
	var worst uint8
	for _, d := range diffs {
		r := d.DateZoneRank
		if r > OutsideDateZoneMismatch {
			r = OutsideDateZoneMismatch
		}
		if r > worst {
			worst = r
		}
	}
	return worst
}

// IsOutsideWriteDiffChanged reports whether diff counts as a real change for
// the shared outside-of-test write/pause guard.
//
// Rules:
//   - A moved clock timestamp (VerdictAppMinted with KindTimestamp), a marked
//     or masked field (MarkedOrMasked), and list-order-only differences
//     (ListOrderOnly) count as NOT changed when the shape's recorded answers
//     carry no data (heartbeats and plain acks answer as today, including N+1
//     calls), and enforce present-pause-only + no-reuse when recorded answers
//     carry data.
//   - VerdictDifferent, VerdictUnclear, and new app-made IDs/tokens
//     (VerdictAppMinted with Kind != KindTimestamp) always count as changed.
func IsOutsideWriteDiffChanged(diff OutsideWriteDiff, answerHasData bool) bool {
	if diff.MarkedOrMasked || diff.ListOrderOnly {
		return answerHasData
	}
	if diff.Verdict == dynamicval.VerdictAppMinted && diff.Kind == dynamicval.KindTimestamp {
		return answerHasData
	}
	return true
}

func hasAnyNonExemptDiff(diffs []OutsideWriteDiff) bool {
	for _, d := range diffs {
		if !d.MarkedOrMasked && !d.ListOrderOnly {
			return true
		}
	}
	return false
}

// OutsidePauseAction is the verdict returned by DecideOutsideChangedCall (and
// OutsidePauseCollector.Decide).
type OutsidePauseAction uint8

const (
	// OutsidePauseAsToday means the shared rule does not intervene: the call
	// is equal, differs only in marked/masked fields or list order, the
	// shape's recorded answers carry no data (all equal apart from times), or
	// outside-of-test strict guards are bypassed. Callers answer as today
	// (preserving repeat order "1 2 3 3 3" and N+1 heartbeats).
	OutsidePauseAsToday OutsidePauseAction = iota

	// OutsidePauseFallbackReleased means either fewer than two recorded answers
	// exist for this shape (so whether the answer carries data cannot be told)
	// or the caller omitted Fits on a multi-recording shape. Callers run their
	// released choice: answer what the released version answers and refuse what
	// the released version refuses.
	OutsidePauseFallbackReleased

	// OutsidePauseServe means the shared rule selected Mock (the next unused,
	// non-ticked-off recording in the present pause in recorded order).
	//
	// Caller contract: "serve" only counts once the store has marked the
	// recording as used; if another call was faster and claimed Mock first,
	// ask the function again (at most as often as there are candidates) and
	// never hand the same recording out twice. Every protocol wiring should
	// cover two equal-shaped concurrent calls under -race.
	OutsidePauseServe

	// OutsidePauseRefuse means the call must be refused (never reusing a used
	// recording and never guessing across pauses when an earlier pause still
	// has an unused recording or no unused recording exists in the present
	// pause). Reason names the cause and TickedOff names any earlier-pause
	// recording ticked off for changed calls only.
	OutsidePauseRefuse
)

// OutsidePauseRefuseReason names why DecideOutsideChangedCall refused a call
// so refused late/extra calls are counted and named, never hidden.
type OutsidePauseRefuseReason string

const (
	OutsidePauseRefuseNone                 OutsidePauseRefuseReason = ""
	OutsidePauseRefuseAllUsed              OutsidePauseRefuseReason = "all_recorded_used"
	OutsidePauseRefuseEarlierUnused        OutsidePauseRefuseReason = "earlier_pause_unused"
	OutsidePauseRefuseNoPresentPause       OutsidePauseRefuseReason = "no_present_pause_unused"
	OutsidePauseRefuseInOpenTestDisallowed OutsidePauseRefuseReason = "in_open_test_changed_value"
)

func isInOpenTestOutsideDiffAllowed(d OutsideWriteDiff) bool {
	return d.MarkedOrMasked || d.ListOrderOnly ||
		(d.Verdict == dynamicval.VerdictAppMinted && d.Kind == dynamicval.KindTimestamp)
}

func isInOpenTestOutsideAppMintedID(d OutsideWriteDiff) bool {
	return !d.MarkedOrMasked && !d.ListOrderOnly &&
		d.Verdict == dynamicval.VerdictAppMinted && d.Kind != dynamicval.KindTimestamp
}

// classifyInOpenTestDiffs categorizes an open-test outside write's diffs:
//   - hardRefuse: any VerdictDifferent or VerdictUnclear (not marked/masked
//     and not list-order-only) -- always refused immediately.
//   - hasAppMintedID: at least one new app-made ID/UUID/token (and no
//     hardRefuse) -- allowed as released when <2 recordings or recorded answers
//     carry no data (status-only writes), and refused when answers carry data.
//   - neither: time-only, marked/masked, and/or list-order-only -- obeys
//     present-pause-only serving for data-bearing shapes.
func classifyInOpenTestDiffs(diffs []OutsideWriteDiff) (hardRefuse bool, hasAppMintedID bool) {
	for _, d := range diffs {
		if isInOpenTestOutsideDiffAllowed(d) {
			continue
		}
		if isInOpenTestOutsideAppMintedID(d) {
			hasAppMintedID = true
			continue
		}
		return true, false
	}
	return false, hasAppMintedID
}

// OutsideAnswerKind identifies the protocol kind whose canonical server-receipt
// fields are ignored when deciding whether multiple recorded answers carry
// data. Protocol wirings name their kind (and fields via AnswerFields or
// AnswerBytes) here instead of writing protocol-local receipt comparisons.
type OutsideAnswerKind string

const (
	OutsideAnswerKindHTTP      OutsideAnswerKind = "http"
	OutsideAnswerKindHTTP2     OutsideAnswerKind = "http2"
	OutsideAnswerKindGRPC      OutsideAnswerKind = "grpc"
	OutsideAnswerKindMongo     OutsideAnswerKind = "mongo"
	OutsideAnswerKindMemcached OutsideAnswerKind = "memcached"
	OutsideAnswerKindCouchbase OutsideAnswerKind = "couchbase"
	OutsideAnswerKindZooKeeper OutsideAnswerKind = "zookeeper"
	OutsideAnswerKindAerospike OutsideAnswerKind = "aerospike"
	OutsideAnswerKindKafka     OutsideAnswerKind = "kafka"
	OutsideAnswerKindSQS       OutsideAnswerKind = "sqs"
	OutsideAnswerKindPulsar    OutsideAnswerKind = "pulsar"
	OutsideAnswerKindRedis     OutsideAnswerKind = "redis"
	OutsideAnswerKindMySQL     OutsideAnswerKind = "mysql"
	OutsideAnswerKindPostgres  OutsideAnswerKind = "postgres"
	OutsideAnswerKindSQLServer OutsideAnswerKind = "sqlserver"
	OutsideAnswerKindGeneric   OutsideAnswerKind = "generic"
)

func normalizeOutsideAnswerKind(kind OutsideAnswerKind) OutsideAnswerKind {
	k := strings.ToLower(strings.TrimSpace(string(kind)))
	switch k {
	case "http", "http1", "http/1.1":
		return OutsideAnswerKindHTTP
	case "http2", "http/2", "h2":
		return OutsideAnswerKindHTTP2
	case "grpc":
		return OutsideAnswerKindGRPC
	case "mongo", "mongodb":
		return OutsideAnswerKindMongo
	case "memcached":
		return OutsideAnswerKindMemcached
	case "couchbase":
		return OutsideAnswerKindCouchbase
	case "zookeeper", "zk":
		return OutsideAnswerKindZooKeeper
	case "aerospike":
		return OutsideAnswerKindAerospike
	case "kafka":
		return OutsideAnswerKindKafka
	case "sqs":
		return OutsideAnswerKindSQS
	case "pulsar":
		return OutsideAnswerKindPulsar
	case "redis":
		return OutsideAnswerKindRedis
	case "mysql":
		return OutsideAnswerKindMySQL
	case "postgres", "postgresv2", "postgresv3", "postgresql", "pg":
		return OutsideAnswerKindPostgres
	case "sqlserver", "mssql", "tds":
		return OutsideAnswerKindSQLServer
	case "generic":
		return OutsideAnswerKindGeneric
	default:
		return OutsideAnswerKind(k)
	}
}

// OutsideAnswerKindForMock infers the canonical OutsideAnswerKind from mk.Kind.
// Protocols stored under models.GENERIC (such as Memcached, Couchbase,
// ZooKeeper, Pulsar) or models.HTTP (such as SQS) pass req.AnswerKind
// explicitly so their per-kind server receipts are applied.
func OutsideAnswerKindForMock(mk *models.Mock) OutsideAnswerKind {
	if mk == nil {
		return ""
	}
	switch mk.Kind {
	case models.HTTP:
		return OutsideAnswerKindHTTP
	case models.HTTP2:
		return OutsideAnswerKindHTTP2
	case models.GRPC_EXPORT:
		return OutsideAnswerKindGRPC
	case models.Mongo:
		return OutsideAnswerKindMongo
	case models.KAFKA:
		return OutsideAnswerKindKafka
	case models.Aerospike:
		return OutsideAnswerKindAerospike
	case models.REDIS:
		return OutsideAnswerKindRedis
	case models.MySQL:
		return OutsideAnswerKindMySQL
	case models.Postgres, models.PostgresV2, models.PostgresV3:
		return OutsideAnswerKindPostgres
	case models.GENERIC:
		return OutsideAnswerKindGeneric
	default:
		return normalizeOutsideAnswerKind(OutsideAnswerKind(mk.Kind))
	}
}

func makeReceiptSet(groups ...[]string) map[string]struct{} {
	total := 0
	for _, g := range groups {
		total += len(g)
	}
	out := make(map[string]struct{}, total)
	for _, g := range groups {
		for _, k := range g {
			out[strings.ToLower(strings.TrimSpace(k))] = struct{}{}
		}
	}
	return out
}

// outsideHTTPReceiptHeaders is the closed canonical list of HTTP/HTTP2/gRPC
// transport and trace response headers ignored when deciding whether multiple
// recorded answers carry data.
var outsideHTTPReceiptHeaders = []string{
	"content-length",
	"date",
	"request-id",
	"x-request-id",
	"x-correlation-id",
	"x-trace-id",
	"traceparent",
	"tracestate",
	"x-amzn-requestid",
	"x-amz-request-id",
	"x-amz-id-2",
	"x-b3-traceid",
	"x-b3-spanid",
	"x-cloud-trace-context",
	"age",
	"x-served-by",
	"grpc-server-stats-bin",
	"x-runtime",
	"server-timing",
	"x-envoy-upstream-service-time",
	"cf-ray",
	"x-ratelimit-remaining",
	"x-ratelimit-reset",
}

// outsideHTTPWriteReceiptHeaders are additional HTTP response headers that are
// server write receipts on write methods (such as PUT) while remaining data on
// read methods (GET/HEAD).
var outsideHTTPWriteReceiptHeaders = []string{
	"etag",
	"last-modified",
}

var outsideHTTPReceiptHeaderSet = makeReceiptSet(outsideHTTPReceiptHeaders)
var outsideHTTPWriteReceiptHeaderSet = makeReceiptSet(outsideHTTPReceiptHeaders, outsideHTTPWriteReceiptHeaders)

// outsideServerReceiptFieldsByKind is the single canonical per-kind registry
// of server-generated write receipt fields that change on every write without
// carrying application data.
//
// Server receipts (ignored here):
//   - HTTP / HTTP2 / gRPC: transport/trace headers plus ETag and Last-Modified
//     on writes (headers only; HTTP JSON body fields like "age" are never
//     stripped)
//   - Memcached: CAS, opaque
//   - Couchbase: CAS, opaque, mutation token (vbucket_uuid, seqno)
//   - ZooKeeper: zxid, xid, and Stat version/time/zxid/ephemeral receipt fields
//   - Aerospike: generation and expiration/void_time receipt fields
//   - Kafka: produce offset, base_offset, log_append_time, log_start_offset,
//     throttle_time_ms, correlation_id
//   - SQS: MessageId, SequenceNumber, MD5OfMessageBody/Attributes, RequestId
//     (plus HTTP transport headers on HTTP responses)
//   - Pulsar: message_id, ledger_id, entry_id, sequence_id, publish_time,
//     request_id
//   - MongoDB: $clusterTime, operationTime, opTime, electionId, clusterTime
//
// Application data (NEVER listed here; always compared):
//   - SQL insert_id / RETURNING id / rows, ZooKeeper sequential node path/name,
//     Redis stream IDs and counters, response bodies, error codes, bins.
var outsideServerReceiptFieldsByKind = map[OutsideAnswerKind]map[string]struct{}{
	OutsideAnswerKindHTTP:  makeReceiptSet(outsideHTTPReceiptHeaders, outsideHTTPWriteReceiptHeaders),
	OutsideAnswerKindHTTP2: makeReceiptSet(outsideHTTPReceiptHeaders, outsideHTTPWriteReceiptHeaders),
	OutsideAnswerKindGRPC:  makeReceiptSet(outsideHTTPReceiptHeaders, outsideHTTPWriteReceiptHeaders),
	OutsideAnswerKindMemcached: makeReceiptSet([]string{
		"cas",
		"opaque",
	}),
	OutsideAnswerKindCouchbase: makeReceiptSet([]string{
		"cas",
		"opaque",
		"vbucket_uuid",
		"vbucketuuid",
		"seqno",
		"mutation_token",
		"mutationtoken",
	}),
	OutsideAnswerKindZooKeeper: makeReceiptSet([]string{
		"zxid",
		"xid",
		"czxid",
		"mzxid",
		"pzxid",
		"ctime",
		"mtime",
		"version",
		"cversion",
		"aversion",
		"ephemeralowner",
		"ephemeral_owner",
	}),
	OutsideAnswerKindAerospike: makeReceiptSet([]string{
		"generation",
		"gen",
		"expiration",
		"expiry",
		"void_time",
		"voidtime",
		"ttl",
	}),
	OutsideAnswerKindKafka: makeReceiptSet([]string{
		"offset",
		"base_offset",
		"baseoffset",
		"log_append_time",
		"logappendtime",
		"log_start_offset",
		"logstartoffset",
		"throttle_time_ms",
		"throttletimems",
		"correlation_id",
		"correlationid",
	}),
	OutsideAnswerKindSQS: makeReceiptSet([]string{
		"messageid",
		"message_id",
		"sequencenumber",
		"sequence_number",
		"md5ofmessagebody",
		"md5_of_message_body",
		"md5ofmessageattributes",
		"md5_of_message_attributes",
		"md5ofmessagesystemattributes",
		"md5_of_message_system_attributes",
		"requestid",
		"request_id",
	}),
	OutsideAnswerKindPulsar: makeReceiptSet([]string{
		"message_id",
		"messageid",
		"ledger_id",
		"ledgerid",
		"entry_id",
		"entryid",
		"sequence_id",
		"sequenceid",
		"publish_time",
		"publishtime",
		"request_id",
		"requestid",
	}),
	OutsideAnswerKindMongo: makeReceiptSet([]string{
		"$clustertime",
		"clustertime",
		"operationtime",
		"optime",
		"electionid",
	}),
	OutsideAnswerKindRedis:     {},
	OutsideAnswerKindMySQL:     {},
	OutsideAnswerKindPostgres:  {},
	OutsideAnswerKindSQLServer: {},
	OutsideAnswerKindGeneric:   {},
}

func isOutsideHTTPHeaderKind(kind OutsideAnswerKind) bool {
	switch normalizeOutsideAnswerKind(kind) {
	case OutsideAnswerKindHTTP, OutsideAnswerKindHTTP2, OutsideAnswerKindGRPC:
		return true
	default:
		return false
	}
}

func isOutsideReceiptResponseHeader(lowerKey string, includeWriteReceipts bool) bool {
	if includeWriteReceipts {
		_, ok := outsideHTTPWriteReceiptHeaderSet[lowerKey]
		return ok
	}
	_, ok := outsideHTTPReceiptHeaderSet[lowerKey]
	return ok
}

// IsOutsideServerReceiptField reports whether field is a server-generated write
// receipt for kind in the single canonical per-kind receipt registry.
func IsOutsideServerReceiptField(kind OutsideAnswerKind, field string) bool {
	if field == "" {
		return false
	}
	set, ok := outsideServerReceiptFieldsByKind[normalizeOutsideAnswerKind(kind)]
	if !ok || len(set) == 0 {
		return false
	}
	_, found := set[strings.ToLower(strings.TrimSpace(field))]
	return found
}

// OutsideServerReceiptFields returns a sorted copy of the canonical server
// receipt field names registered for kind.
func OutsideServerReceiptFields(kind OutsideAnswerKind) []string {
	set, ok := outsideServerReceiptFieldsByKind[normalizeOutsideAnswerKind(kind)]
	if !ok || len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func hasPayloadReceiptFields(kind OutsideAnswerKind) bool {
	nk := normalizeOutsideAnswerKind(kind)
	if isOutsideHTTPHeaderKind(nk) {
		return false
	}
	set, ok := outsideServerReceiptFieldsByKind[nk]
	return ok && len(set) > 0
}

// OutsidePauseDecision is the result of DecideOutsideChangedCall /
// OutsidePauseCollector.Decide.
type OutsidePauseDecision[T any] struct {
	Action         OutsidePauseAction
	Candidate      T
	Mock           *models.Mock
	Reason         OutsidePauseRefuseReason
	TickedOff      string
	AnswersHasData bool
	// SingleAnswerReceiptOnly is populated when decideInternal falls back
	// because only one recording of the shape was observed (effectiveTotal < 2).
	// It is true only when that sole recorded answer is proven to be a
	// status-only server receipt with no application data; false when it
	// carries data or cannot be classified as receipt-only (fail safe).
	// Callers that ignore this field keep identical behavior.
	SingleAnswerReceiptOnly bool
	CurrentPause            int
}

// OutsideChangedCallRequest configures DecideOutsideChangedCall and
// NewOutsidePauseCollector.
type OutsideChangedCallRequest[T any] struct {
	// ShapeKey uniquely identifies the request shape within the protocol
	// (for example "http:POST:/api/jobs" or "redis:SET:jobs:*"). The shared
	// function decides once per shape whether its recorded answers carry data
	// and caches the result for the staging so later calls do zero answer
	// comparisons. Empty ShapeKey disables caching for that call.
	ShapeKey string

	// Diffs holds the dynamicval-judged differences between the live call and
	// the recorded invocation. Empty means an EQUAL call (always
	// OutsidePauseAsToday).
	Diffs []OutsideWriteDiff

	// MockOf extracts the *models.Mock from a candidate. Required for
	// DecideOutsideChangedCall; defaults to identity for []*models.Mock when
	// omitted in NewOutsidePauseCollector.
	MockOf func(T) *models.Mock

	// IsUsed optionally reports parser-local usage (including any parser-local
	// concurrent claims) in addition to the store's IsRecordingUsed(db, mk)
	// check. Parsers using DecideOutsideChangedCallStreamWithFallback or
	// StreamWindowOutsideChangedCall must report parser-local claims here so a
	// lost claim race retries rather than being treated as a store refusal.
	// May be nil.
	IsUsed func(T) bool

	// Fits reports whether this specific recorded candidate fits the live call
	// under the parser's content/value rules. Every caller must populate Fits
	// so a genuinely different data-bearing recording in the same shape is
	// never served silently when the full shape is handed over.
	//
	// When Fits is nil and more than one recording exists in the shape, the
	// guard returns OutsidePauseFallbackReleased rather than silently serving
	// an unchecked recording. Fits applies only to shapes whose recorded
	// answers carry data (status-only / no-data shapes always return
	// OutsidePauseAsToday, both between tests and inside an open test). On
	// data-bearing shapes: with a test open, any candidate with Fits(c) ==
	// false is never served; between tests, Fits only changes the order
	// (unused fitting recordings in the present pause win first) and never
	// adds a refusal beyond the full-shape pause rules.
	Fits func(T) bool

	// CandidateDiffs optionally returns the per-candidate OutsideWriteDiff
	// slice for ordering candidates within the same pause/fit group by
	// OutsideWriteDiff.DateZoneRank (lowest first, then recorded order).
	// When nil, every candidate has rank 0 and selection is identical to today.
	CandidateDiffs func(T) []OutsideWriteDiff

	// AnswerKind optionally identifies the protocol kind so the shared guard
	// applies the canonical per-kind server-receipt field list when deciding
	// whether multiple recorded answers carry data. When empty, the kind is
	// inferred from mock.Kind when AnswerFields and AnswerBytes are nil.
	AnswerKind OutsideAnswerKind

	// AnswerFields optionally extracts a structured protocol answer map using
	// canonical field names from the per-kind receipt table (for example
	// "zxid", "version", "ctime", "mtime", "path", "err" for ZooKeeper;
	// "generation", "expiration", "result_code", "bins" for Aerospike;
	// "cas", "status", "body" for Memcached/Couchbase; "offset", "error_code"
	// for Kafka; "message_id", "ledger_id", "entry_id" for Pulsar). Returning
	// nil fails safe as carrying data. When non-nil, AnswerFields takes
	// precedence over AnswerBytes and the built-in mock comparator.
	AnswerFields func(T) map[string]any

	// AnswerBytes optionally extracts canonical answer bytes for the
	// once-per-shape "differs in more than times" classification. When nil
	// (and AnswerFields and AnswersEqual are nil), the built-in protocol-aware
	// mock answer comparator is used.
	AnswerBytes func(T) []byte

	// AnswersEqual optionally reports whether two candidates carry semantically
	// equal answers apart from timestamps and wire receipts without requiring
	// JSON serialization or byte-size caps. Takes precedence over AnswerBytes
	// when AnswerFields is nil.
	AnswersEqual func(a, b T) bool

	// PrepareAnswer optionally prepares the first candidate once before
	// repeated AnswersEqual comparisons inside a single collector pass (for
	// example, hydrating a spilled response onto a private shallow copy once).
	// Returning ok=false fails closed as data-bearing.
	PrepareAnswer func(cand T) (T, bool)

	// WholeShapeHasData optionally informs the collector that a staging-scoped
	// whole-shape index has already proven (via AnswersEqualApartFromTimesForKind
	// across >=2 same-login recordings of this shape) that the shape's recorded
	// answers carry distinct data. When true, the collector treats the shape as
	// data-bearing even when the narrowed candidate slice shares an identical
	// answer or an earlier call cached hasData=false on a smaller subset, and
	// upgrades the cached entry.
	WholeShapeHasData bool

	// State optionally supplies caller-owned per-staging state when db does
	// not implement ParserKeep (minimal unit-test stubs). Ignored whenever db
	// (or its unwrapped root) implements ParserKeep (MockManager, heldScope,
	// scopedMockDb).
	State *OutsidePauseState
}

// maxPauseUnwrapDepth bounds BaseMockDb/RootMockMemDb unwrapping so a cyclic
// test stub cannot loop forever.
const maxPauseUnwrapDepth = 16

func unwrapRunPlacer(db MockMemDb) RunPlacer {
	type baseProvider interface{ BaseMockDb() MockMemDb }
	for depth := 0; db != nil && depth < maxPauseUnwrapDepth; depth++ {
		if rp, ok := db.(RunPlacer); ok {
			return rp
		}
		var next MockMemDb
		if u, ok := db.(rootMockMemDbUnwrapper); ok {
			next = u.RootMockMemDb()
		}
		if next == nil || next == db {
			if bp, ok := db.(baseProvider); ok {
				next = bp.BaseMockDb()
			}
		}
		if next == nil || next == db {
			return nil
		}
		db = next
	}
	return nil
}

func unwrapPauseStoreRoot(db MockMemDb) MockMemDb {
	type baseProvider interface{ BaseMockDb() MockMemDb }
	cur := db
	for depth := 0; cur != nil && depth < maxPauseUnwrapDepth; depth++ {
		var next MockMemDb
		if u, ok := cur.(rootMockMemDbUnwrapper); ok {
			next = u.RootMockMemDb()
		}
		if next == nil || next == cur {
			if bp, ok := cur.(baseProvider); ok {
				next = bp.BaseMockDb()
			}
		}
		if next == nil || next == cur {
			break
		}
		cur = next
	}
	return cur
}

// CurrentPauseIndex returns the current pause index on db together with the
// store's WindowSchedule. Both in-memory stores and disk-backed
// ExactPoolWindow stores keep RunPlace's WindowSchedule and Reached anchor in
// RAM, so this works identically on memory and off-heap disk paths.
//
// Mapping (0 = start-up before Window(0); 1..N = pause after test 0..N-1):
//   - Start-up (Reached == 0): 0.
//   - Test i open (Reached == RunOpen(i) == 2*i+1): i (the pause just before
//     test i, so late calls arriving after test i opened resolve to the pause
//     immediately preceding it).
//   - Pause after test i (Reached == RunEnd(i) == 2*i+2): i+1.
//   - Set ended (SetEnd == true): N (after the last test).
//   - Non-exact fallback: when exact serving is off and the test window is
//     closed (CloseActiveTestWindow ran before EndRunTest, leaving an odd
//     Reached), returns (Reached+1)/2 (the pause after test i). This stays
//     stable even when TrackerAhead is set while announcing the next test.
//
// Returns ok=false when db is nil, exposes no RunPlacer, or has no seeded
// WindowSchedule (for example keploy mock replay without recorded windows).
func isNonExactWindowClosed(db MockMemDb) bool {
	if OutsideTestView(db) {
		return true
	}
	// In non-exact mode (KEPLOY_PROVEN off), OutsideTestView/IsOutsideTest
	// return false even after CloseActiveTestWindow (and also whenever
	// TrackerAhead is true while announcing the next test). Inspect the
	// unwrapped root store's IsTestWindowActive() when it is a real store
	// (implements ParserKeep) so the pause stays at (Reached+1)/2 instead of
	// jumping backwards by one pause.
	root := unwrapPauseStoreRoot(db)
	if root == nil {
		return false
	}
	if _, ok := root.(ParserKeep); ok {
		return !root.IsTestWindowActive()
	}
	return false
}

// nonExactActiveWindowPause resolves the active window's pause index from
// CurrentTestWindow() on a real root store (implements ParserKeep). This
// closes the brief window-opening gap in SetMocksWithWindow where the new
// window is already active before placeWindowAt advances RunPlace.Reached.
func nonExactActiveWindowPause(db MockMemDb, w *models.WindowSchedule) (int, bool) {
	root := unwrapPauseStoreRoot(db)
	if root == nil {
		return -1, false
	}
	if _, ok := root.(ParserKeep); !ok || !root.IsTestWindowActive() {
		return -1, false
	}
	winStart, _ := root.CurrentTestWindow()
	if winStart.IsZero() || winStart.Equal(models.BaseTime) {
		return -1, false
	}
	idx := w.CurrentIndex(winStart)
	if idx < 0 {
		return -1, false
	}
	return idx, true
}

func CurrentPauseIndex(db MockMemDb) (pause int, sched *models.WindowSchedule, ok bool) {
	if db == nil {
		return -1, nil, false
	}
	rp := unwrapRunPlacer(db)
	if rp == nil {
		return -1, nil, false
	}
	p := rp.RunPlace()
	w := p.Windows
	n := w.Len()
	if n == 0 {
		return -1, nil, false
	}
	if p.SetEnd {
		return n, w, true
	}
	cur := 0
	if p.Reached > 0 {
		cur = p.Reached / 2
	}
	if _, exact := SequenceViewOf(db); !exact {
		if p.Reached > 0 && p.Reached%2 == 1 && isNonExactWindowClosed(db) {
			cur = (p.Reached + 1) / 2
		} else if idx, hasWin := nonExactActiveWindowPause(db, w); hasWin && idx > cur {
			cur = idx
		}
	}
	if cur > n {
		cur = n
	}
	return cur, w, true
}

// RecordingPauseIndex maps a recorded outside-of-test mock mk to its pause
// index in sched using models.PlaceOf(mk):
//   - 0: start-up (before Window(0).Start)
//   - 1..sched.Len(): gap after test 0..sched.Len()-1
//
// Returns (-1, false) when sched is empty, mk is nil, or models.PlaceOf(mk) is
// zero.
func RecordingPauseIndex(sched *models.WindowSchedule, mk *models.Mock) (int, bool) {
	if sched.Len() == 0 || mk == nil {
		return -1, false
	}
	at := models.PlaceOf(mk)
	if at.IsZero() {
		return -1, false
	}
	return sched.CurrentIndex(at) + 1, true
}

func pauseMaxEnd(w *models.WindowSchedule, idx int) time.Time {
	var best time.Time
	for i := 0; i <= idx; i++ {
		if end := w.Window(i).End; end.After(best) {
			best = end
		}
	}
	return best
}

// CurrentPauseWindow returns the recorded time bounds (start, end) of the
// current pause on db (zero start = unbounded below at start-up; zero end =
// unbounded above after the last test). Uses CurrentPauseIndex so it works
// identically in memory and with ExactPoolWindow on disk.
func CurrentPauseWindow(db MockMemDb) (start, end time.Time, ok bool) {
	cur, w, ok := CurrentPauseIndex(db)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	n := w.Len()
	if cur == 0 {
		firstStart := w.Window(0).Start
		if firstStart.IsZero() {
			return time.Time{}, time.Time{}, false
		}
		return time.Time{}, firstStart, true
	}
	prevIdx := cur - 1
	if cur < n {
		nextStart := w.Window(cur).Start
		if nextStart.IsZero() {
			return time.Time{}, time.Time{}, false
		}
		if from, gapOK := w.GapBefore(nextStart); gapOK {
			return from, nextStart, true
		}
		tiedStart := w.Window(prevIdx).Start.Equal(nextStart) ||
			(cur+1 < n && w.Window(cur+1).Start.Equal(nextStart))
		if !tiedStart {
			return time.Time{}, time.Time{}, false
		}
		from := pauseMaxEnd(w, prevIdx)
		if from.IsZero() || !from.Before(nextStart) {
			return time.Time{}, time.Time{}, false
		}
		return from, nextStart, true
	}
	from := pauseMaxEnd(w, prevIdx)
	if from.IsZero() {
		return time.Time{}, time.Time{}, false
	}
	return from, time.Time{}, true
}

type outsidePauseSlot struct{}

type shapeAnswerCacheEntry struct {
	hasData      bool
	checkedCount int
}

// OutsidePauseState holds per-staging cached shape answer classifications
// (whether a shape's recorded answers differ in more than times) and the set
// of earlier-pause recording names ticked off for changed calls only.
//
// On real stores (MockManager, heldScope, scopedMockDb), this state is kept on
// the store root via ParserKeep and cleared automatically on restage or Close
// via WhenRestaged, so it is shared across every wrapper/path of the same
// store and never leaks across sets.
type OutsidePauseState struct {
	mu                  sync.Mutex
	epoch               uint64
	hasEpoch            bool
	shapes              map[string]shapeAnswerCacheEntry
	tickedOff           map[string]struct{}
	servedNonFitting    map[string]struct{}
	hasServedNonFitting atomic.Bool
}

// NewOutsidePauseState constructs standalone per-staging state for callers or
// unit-test stubs whose MockMemDb does not implement ParserKeep.
func NewOutsidePauseState() *OutsidePauseState {
	return &OutsidePauseState{}
}

func (s *OutsidePauseState) resetLocked(epoch uint64, hasEpoch bool) {
	s.epoch = epoch
	s.hasEpoch = hasEpoch
	s.shapes = nil
	s.tickedOff = nil
	s.servedNonFitting = nil
	s.hasServedNonFitting.Store(false)
}

func (s *OutsidePauseState) syncEpochLocked(epoch uint64, hasEpoch bool) {
	if !hasEpoch {
		return
	}
	if !s.hasEpoch || s.epoch != epoch {
		s.resetLocked(epoch, true)
	}
}

func (s *OutsidePauseState) arm(root MockMemDb) {
	var inArm atomic.Bool
	inArm.Store(true)
	WhenRestaged(root, outsidePauseSlot{}, func() {
		curEpoch, hasEpoch := StagingEpochOf(root)
		s.mu.Lock()
		cleared := !hasEpoch || !s.hasEpoch || curEpoch != s.epoch
		if cleared {
			s.resetLocked(curEpoch, hasEpoch)
		}
		s.mu.Unlock()
		if !inArm.Load() {
			s.arm(root)
		}
	})
	inArm.Store(false)
}

func resolveOutsidePauseState(db MockMemDb, fallback *OutsidePauseState) *OutsidePauseState {
	if db != nil {
		root := unwrapPauseStoreRoot(db)
		if root == nil {
			root = db
		}
		if raw, ok := Keep(root, outsidePauseSlot{}, func() any {
			st := &OutsidePauseState{}
			if ep, has := StagingEpochOf(root); has {
				st.epoch = ep
				st.hasEpoch = true
			}
			st.arm(root)
			return st
		}); ok {
			if st, ok := raw.(*OutsidePauseState); ok {
				st.mu.Lock()
				if ep, has := StagingEpochOf(root); has {
					st.syncEpochLocked(ep, true)
				}
				st.mu.Unlock()
				return st
			}
		}
	}
	return fallback
}

func (s *OutsidePauseState) lookupShape(shapeKey string) (shapeAnswerCacheEntry, bool) {
	if s == nil || shapeKey == "" {
		return shapeAnswerCacheEntry{}, false
	}
	s.mu.Lock()
	e, ok := s.shapes[shapeKey]
	s.mu.Unlock()
	return e, ok
}

func (s *OutsidePauseState) recordShape(shapeKey string, hasData bool, seenCount int) {
	if s == nil || shapeKey == "" || seenCount < 2 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shapes == nil {
		s.shapes = make(map[string]shapeAnswerCacheEntry)
	}
	cur := s.shapes[shapeKey]
	if cur.hasData {
		if seenCount > cur.checkedCount {
			cur.checkedCount = seenCount
			s.shapes[shapeKey] = cur
		}
		return
	}
	if hasData || seenCount > cur.checkedCount {
		s.shapes[shapeKey] = shapeAnswerCacheEntry{
			hasData:      hasData,
			checkedCount: max(cur.checkedCount, seenCount),
		}
	}
}

func (s *OutsidePauseState) isTickedOff(name string) bool {
	if s == nil || name == "" {
		return false
	}
	s.mu.Lock()
	_, ok := s.tickedOff[name]
	s.mu.Unlock()
	return ok
}

func (s *OutsidePauseState) markServedNonFitting(name string) {
	if s == nil || name == "" {
		return
	}
	s.mu.Lock()
	if s.servedNonFitting == nil {
		s.servedNonFitting = make(map[string]struct{})
	}
	s.servedNonFitting[name] = struct{}{}
	s.hasServedNonFitting.Store(true)
	s.mu.Unlock()
}

func (s *OutsidePauseState) wasServedNonFitting(name string) bool {
	if s == nil || name == "" || !s.hasServedNonFitting.Load() {
		return false
	}
	s.mu.Lock()
	_, ok := s.servedNonFitting[name]
	s.mu.Unlock()
	return ok
}

func (s *OutsidePauseState) tryTickOff(name string) bool {
	if s == nil || name == "" {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tickedOff == nil {
		s.tickedOff = make(map[string]struct{})
	}
	if _, already := s.tickedOff[name]; already {
		return false
	}
	s.tickedOff[name] = struct{}{}
	return true
}

// IsTickedOffForChangedOutsideCalls reports whether recording name was ticked
// off by Rule 3 (earlier pause still had an unused recording) for changed
// outside-of-test calls in the current staging. Equal calls ignore this set
// and may still receive the ticked-off recording.
func IsTickedOffForChangedOutsideCalls(db MockMemDb, state *OutsidePauseState, name string) bool {
	if name == "" {
		return false
	}
	return resolveOutsidePauseState(db, state).isTickedOff(name)
}

type outsidePauseClaimState struct {
	mu       sync.Mutex
	epoch    uint64
	hasEpoch bool
	claimed  map[string]struct{}
}

func (s *outsidePauseClaimState) resetLocked(epoch uint64, hasEpoch bool) {
	s.epoch = epoch
	s.hasEpoch = hasEpoch
	s.claimed = nil
}

func (s *outsidePauseClaimState) syncEpochLocked(epoch uint64, hasEpoch bool) {
	if !hasEpoch {
		return
	}
	if !s.hasEpoch || s.epoch != epoch {
		s.resetLocked(epoch, true)
	}
}

func (s *outsidePauseClaimState) arm(root MockMemDb, slot any) {
	var inArm atomic.Bool
	inArm.Store(true)
	// Never hold s.mu across WhenRestaged: a closed store runs the callback
	// synchronously on the calling goroutine (inArm is still true, stopping
	// re-arming with zero recursion and zero deadlock).
	//
	// Match OutsidePauseState.arm: reset only when the staging epoch advances
	// (a new test set) or no epoch is exposed, so mid-set CloseActiveTestWindow
	// and per-test window stagings never wipe active claims within the same set.
	WhenRestaged(root, slot, func() {
		curEpoch, hasEpoch := StagingEpochOf(root)
		s.mu.Lock()
		cleared := !hasEpoch || !s.hasEpoch || curEpoch != s.epoch
		if cleared {
			s.resetLocked(curEpoch, hasEpoch)
		}
		s.mu.Unlock()
		if !inArm.Load() {
			s.arm(root, slot)
		}
	})
	inArm.Store(false)
}

// OutsidePauseClaimSet tracks recording names claimed by a protocol wiring for
// the current test-set staging only.
//
// On real stores (MockManager, heldScope, scopedMockDb), claims are stored on
// the unwrapped store root via Keep, synced against StagingEpochOf on every
// operation, and cleared on every restage (each new test set, not only once
// per manager) and on Close without holding any lock across WhenRestaged.
// On minimal unit-test stubs without ParserKeep, claims fall back to local
// per-instance storage.
type OutsidePauseClaimSet struct {
	slot  any
	local outsidePauseClaimState
}

// NewOutsidePauseClaimSet returns a per-staging claim map keyed by slot on the
// store root. If slot is nil, the returned *OutsidePauseClaimSet pointer is
// used as the unique Keep key.
func NewOutsidePauseClaimSet(slot any) *OutsidePauseClaimSet {
	s := &OutsidePauseClaimSet{slot: slot}
	if s.slot == nil {
		s.slot = s
	}
	return s
}

func (s *OutsidePauseClaimSet) resolve(db MockMemDb) (*outsidePauseClaimState, MockMemDb) {
	if s == nil {
		return nil, nil
	}
	slot := s.slot
	if slot == nil {
		slot = s
	}
	if db != nil {
		root := unwrapPauseStoreRoot(db)
		if root == nil {
			root = db
		}
		if raw, ok := Keep(root, slot, func() any {
			st := &outsidePauseClaimState{}
			if ep, has := StagingEpochOf(root); has {
				st.epoch = ep
				st.hasEpoch = true
			}
			st.arm(root, slot)
			return st
		}); ok {
			if st, ok := raw.(*outsidePauseClaimState); ok {
				return st, root
			}
		}
	}
	return &s.local, nil
}

// TryClaim atomically marks name as claimed in the current staging. Returns
// true only for the first caller in the current staging; returns false when
// name is empty or already claimed in this staging.
func (s *OutsidePauseClaimSet) TryClaim(db MockMemDb, name string) bool {
	if s == nil || name == "" {
		return false
	}
	st, root := s.resolve(db)
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if root != nil {
		ep, hasEp := StagingEpochOf(root)
		st.syncEpochLocked(ep, hasEp)
	}
	if _, exists := st.claimed[name]; exists {
		return false
	}
	if st.claimed == nil {
		st.claimed = make(map[string]struct{})
	}
	st.claimed[name] = struct{}{}
	return true
}

// IsClaimed reports whether name is currently claimed in this staging.
func (s *OutsidePauseClaimSet) IsClaimed(db MockMemDb, name string) bool {
	if s == nil || name == "" {
		return false
	}
	st, root := s.resolve(db)
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if root != nil {
		ep, hasEp := StagingEpochOf(root)
		st.syncEpochLocked(ep, hasEp)
	}
	_, exists := st.claimed[name]
	return exists
}

// Release removes a previously acquired claim in the current staging (for
// example if marking the recording consumed in the store fails after TryClaim).
func (s *OutsidePauseClaimSet) Release(db MockMemDb, name string) {
	if s == nil || name == "" {
		return
	}
	st, root := s.resolve(db)
	if st == nil {
		return
	}
	st.mu.Lock()
	if root != nil {
		ep, hasEp := StagingEpochOf(root)
		st.syncEpochLocked(ep, hasEp)
	}
	_, existed := st.claimed[name]
	delete(st.claimed, name)
	st.mu.Unlock()
	if existed && root != nil {
		InvalidateStartHerdMiss(root)
	}
}

const (
	// maxTrackedEarlierUnused bounds the in-order earlier-pause candidates kept
	// inside OutsidePauseCollector so concurrent streaming callers resolve up
	// to 16 simultaneous tick-off races in a single O(1)-memory pass without
	// re-streaming.
	maxTrackedEarlierUnused = 16
	// maxStreamRacedTickRetries caps re-stream retries when >16 concurrent
	// streaming callers exhaust all tracked earlier-pause entries at once.
	maxStreamRacedTickRetries = 64
	// maxUnusedReleasedBuffer and maxUnusedReleasedBytes bound per-caller
	// buffered unused candidates in DecideOutsideChangedCallStreamWithFallback.
	// The first candidate is always kept; filling stops once held bytes reach
	// 1 MiB so concurrent callers with large answers stay bounded while the
	// bounded re-stream loop resolves any remaining claim losers.
	maxUnusedReleasedBuffer = 32
	maxUnusedReleasedBytes  = 1 << 20
)

var (
	outsideChangedCallStreamWalks atomic.Int64
	unusedReleasedPeakBytes       atomic.Int64
)

func recordUnusedReleasedPeakBytes(n int64) {
	for {
		cur := unusedReleasedPeakBytes.Load()
		if n <= cur {
			return
		}
		if unusedReleasedPeakBytes.CompareAndSwap(cur, n) {
			return
		}
	}
}

// OutsideChangedCallStreamWalks returns the cumulative number of streaming
// passes executed by DecideOutsideChangedCallStreamWithFallback /
// StreamWindowOutsideChangedCall (diagnostics/parity receipts).
func OutsideChangedCallStreamWalks() int64 {
	return outsideChangedCallStreamWalks.Load()
}

// OutsideReleasedFallback supplies a parser's own legacy mode selection
// and mark rules so streamed off-heap giant cohorts pick and mark the exact
// same recording as the in-memory path whenever OutsidePauseCollector returns
// OutsidePauseAsToday or OutsidePauseFallbackReleased, keeping at most ONE
// fallback candidate in RAM per pass (no whole-cohort slice allocation).
type OutsideReleasedFallback[T any] struct {
	// Eligible reports whether cand may be selected by the parser's released
	// the released version chooser (for example: matching login/tenant/database/visibility).
	// When nil, every candidate with a non-nil MockOf(cand) is eligible.
	Eligible func(cand T) bool
	// Better reports whether cand beats current best under the parser's own
	// legacy mode ordering (never an order invented by the store). When
	// nil, no released fallback pick is populated on AsToday/FallbackReleased.
	Better func(cand, best T) bool
	// AdmitAndMark (optional) atomically claims and marks dec.Mock as used
	// using the exact same mark rule as the parser's memory path. On
	// OutsidePauseAsToday and OutsidePauseFallbackReleased, the helper skips
	// AdmitAndMark whenever req.IsUsed(dec.Candidate) is already true; parsers
	// should still return true if AdmitAndMark is called on an already-used
	// recording. Returning false on an unused recording that became used
	// indicates a concurrent caller won that recording first and triggers a
	// bounded re-stream retry; returning false while the recording remains
	// unused (store refusal) stops without repeating the walk.
	AdmitAndMark func(dec OutsidePauseDecision[T]) bool
}

type trackedEarlierMock[T any] struct {
	cand T
	mk   *models.Mock
	at   time.Time
}

// OutsidePauseCollector evaluates the unified outside-write and pause guard in a
// single O(1)-memory streaming pass over a shape's recorded outside-of-test
// candidates (including off-heap giant cohorts streamed via
// StreamWindowOffHeapCohortStaged on disk so both used and unused mocks are
// observed).
type OutsidePauseCollector[T any] struct {
	db    MockMemDb
	req   OutsideChangedCallRequest[T]
	state *OutsidePauseState

	bypass           bool
	equalLikeOnly    bool
	inOpenTest       bool
	inTestRefuse     bool
	inTestRefuseIfD  bool
	curPause         int
	sched            *models.WindowSchedule
	hasSchedule      bool
	cachedShape      shapeAnswerCacheEntry
	hasCached        bool
	totalCount       int
	answersData      bool
	hasFirstAns      bool
	hasFirstBytes    bool
	hasFirstFields   bool
	hasFirstPrepared bool
	firstCand        T
	firstMock        *models.Mock
	firstAnsByte     []byte
	firstAnsFields   map[string]any
	firstAnsTime     time.Time

	earlier         []trackedEarlierMock[T]
	earlierOverflow bool
	earlierFit      []trackedEarlierMock[T]
	earlierFitOver  bool
	hasLater        bool
	racedTick       bool

	hasPresent        bool
	oldestPresent     T
	oldestPresentMk   *models.Mock
	oldestPresentAt   time.Time
	oldestPresentRank uint8

	hasPresentFit        bool
	oldestPresentFit     T
	oldestPresentFitMk   *models.Mock
	oldestPresentFitAt   time.Time
	oldestPresentFitRank uint8

	hasPresentEq        bool
	oldestPresentEq     T
	oldestPresentEqMk   *models.Mock
	oldestPresentEqAt   time.Time
	oldestPresentEqRank uint8

	hasPresentFitEq        bool
	oldestPresentFitEq     T
	oldestPresentFitEqMk   *models.Mock
	oldestPresentFitEqAt   time.Time
	oldestPresentFitEqRank uint8

	hasAnyUnused        bool
	oldestAnyUnused     T
	oldestAnyUnusedMk   *models.Mock
	oldestAnyUnusedAt   time.Time
	oldestAnyUnusedRank uint8

	hasAnyUnusedFit        bool
	oldestAnyUnusedFit     T
	oldestAnyUnusedFitMk   *models.Mock
	oldestAnyUnusedFitAt   time.Time
	oldestAnyUnusedFitRank uint8

	hasAnyUnusedEq        bool
	oldestAnyUnusedEq     T
	oldestAnyUnusedEqMk   *models.Mock
	oldestAnyUnusedEqAt   time.Time
	oldestAnyUnusedEqRank uint8

	hasAnyUnusedFitEq        bool
	oldestAnyUnusedFitEq     T
	oldestAnyUnusedFitEqMk   *models.Mock
	oldestAnyUnusedFitEqAt   time.Time
	oldestAnyUnusedFitEqRank uint8

	hasAnyFitInShape bool
	hasStart         bool
	hasStartFit      bool
	hasLaterFit      bool
}

// NewOutsidePauseCollector creates a streaming single-pass collector for
// DecideOutsideChangedCall. Feed every recorded outside-of-test candidate of
// the shape (both used and unused) via Add, then call Decide once.
func NewOutsidePauseCollector[T any](db MockMemDb, req OutsideChangedCallRequest[T]) *OutsidePauseCollector[T] {
	c := &OutsidePauseCollector[T]{
		db:       db,
		req:      req,
		curPause: -1,
	}
	if outsideGuardBypassed(db) || len(req.Diffs) == 0 {
		c.bypass = true
		return c
	}
	c.equalLikeOnly = !hasAnyNonExemptDiff(req.Diffs)
	c.state = resolveOutsidePauseState(db, req.State)
	if entry, ok := c.state.lookupShape(req.ShapeKey); ok {
		c.cachedShape = entry
		c.hasCached = true
		c.answersData = entry.hasData
	}
	if req.WholeShapeHasData {
		c.answersData = true
		if req.ShapeKey != "" {
			c.state.recordShape(req.ShapeKey, true, 2)
		}
	}
	c.curPause, c.sched, c.hasSchedule = CurrentPauseIndex(db)
	return c
}

// NewInOpenTestOutsidePauseCollector creates a streaming single-pass collector
// for a changed call arriving while test n+1 is already open against outside-
// of-test recordings of pause n (the pause immediately before the open test).
//
// Rules while a test is open (intended for writes only):
//   - Equal calls (len(Diffs) == 0), empty candidates, or bypassed guard:
//     OutsidePauseAsToday.
//   - Any VerdictDifferent or VerdictUnclear (not marked/masked and not
//     list-order-only): OutsidePauseRefuse
//     (OutsidePauseRefuseInOpenTestDisallowed), nothing ticked off.
//   - New app-made ID/UUID/token (VerdictAppMinted with Kind != KindTimestamp):
//   - Single recorded answer (<2): OutsidePauseFallbackReleased.
//   - Recorded answers carry no data (status-only write): OutsidePauseAsToday.
//   - Recorded answers carry data: OutsidePauseRefuse
//     (OutsidePauseRefuseInOpenTestDisallowed), nothing ticked off.
//   - Time-only, marked/masked, or list-order-only differences:
//   - Single recorded answer (<2): OutsidePauseFallbackReleased.
//   - Recorded answers carry no data: OutsidePauseAsToday.
//   - Recorded answers carry data: next UNUSED fitting recording of present
//     pause n (or an unowned worker recording inside open test n+1's own
//     window); none left -> OutsidePauseRefuse, never stealing a later pause,
//     never reusing a used recording, and never ticking off earlier pauses.
func NewInOpenTestOutsidePauseCollector[T any](db MockMemDb, req OutsideChangedCallRequest[T]) *OutsidePauseCollector[T] {
	c := &OutsidePauseCollector[T]{
		db:         db,
		req:        req,
		inOpenTest: true,
		curPause:   -1,
	}
	if outsideGuardBypassed(db) || len(req.Diffs) == 0 {
		c.bypass = true
		return c
	}
	c.curPause, c.sched, c.hasSchedule = CurrentPauseIndex(db)
	c.state = resolveOutsidePauseState(db, req.State)
	if req.WholeShapeHasData && req.ShapeKey != "" {
		c.state.recordShape(req.ShapeKey, true, 2)
	}
	hardRefuse, hasAppMintedID := classifyInOpenTestDiffs(req.Diffs)
	if hardRefuse {
		c.inTestRefuse = true
		return c
	}
	c.inTestRefuseIfD = hasAppMintedID
	c.equalLikeOnly = true
	if entry, ok := c.state.lookupShape(req.ShapeKey); ok {
		c.cachedShape = entry
		c.hasCached = true
		c.answersData = entry.hasData
	}
	if req.WholeShapeHasData {
		c.answersData = true
	}
	return c
}

func (c *OutsidePauseCollector[T]) resolveAnswerKind(first, cur *models.Mock) OutsideAnswerKind {
	if c.req.AnswerKind != "" {
		return normalizeOutsideAnswerKind(c.req.AnswerKind)
	}
	kFirst := OutsideAnswerKindForMock(first)
	kCur := OutsideAnswerKindForMock(cur)
	if kFirst != "" && kFirst == kCur {
		return kFirst
	}
	return ""
}

// Add observes one recorded outside-of-test candidate of the shape (used or
// unused). Keeps O(1) memory regardless of cohort size.
func (c *OutsidePauseCollector[T]) Add(cand T) {
	if c.bypass || c.req.MockOf == nil {
		return
	}
	mk := c.req.MockOf(cand)
	if mk == nil {
		return
	}
	c.totalCount++
	if c.inTestRefuse {
		return
	}
	// When Fits is omitted, decideInternal returns OutsidePauseFallbackReleased
	// for both single and multi-recording shapes (never silently serving an
	// unchecked candidate), so skip answer comparisons and eligibility tracking.
	if c.req.Fits == nil {
		return
	}

	// Determine whether the shape's recorded answers carry data (differ in
	// more than times and canonical per-kind server receipts). Once proven
	// true, skip all answer comparisons. Always capture candidate 1 while
	// !c.answersData so that if a later call observes a larger cohort than
	// cachedShape.checkedCount, we compare the extra candidate(s) against
	// candidate 1 (deferring AnswerFields/AnswerBytes(firstCand) until needed).
	if !c.answersData {
		if !c.hasFirstAns {
			c.hasFirstAns = true
			c.firstCand = cand
			c.firstMock = mk
			c.firstAnsTime = models.PlaceOf(mk)
		} else if !c.hasCached || c.totalCount > c.cachedShape.checkedCount {
			var equal bool
			kind := c.resolveAnswerKind(c.firstMock, mk)
			if c.req.AnswerFields != nil {
				if !c.hasFirstFields {
					c.hasFirstFields = true
					c.firstAnsFields = c.req.AnswerFields(c.firstCand)
				}
				ansFields := c.req.AnswerFields(cand)
				if c.firstAnsFields != nil && ansFields != nil {
					equal = ValuesEqualApartFromTimesForKind(kind, c.firstAnsFields, c.firstAnsTime, ansFields, models.PlaceOf(mk))
				}
			} else if c.req.AnswersEqual != nil {
				if !c.hasFirstPrepared && c.req.PrepareAnswer != nil {
					c.hasFirstPrepared = true
					prepared, ok := c.req.PrepareAnswer(c.firstCand)
					if !ok {
						equal = false
					} else {
						c.firstCand = prepared
						equal = c.req.AnswersEqual(c.firstCand, cand)
					}
				} else {
					equal = c.req.AnswersEqual(c.firstCand, cand)
				}
			} else if c.req.AnswerBytes != nil {
				if !c.hasFirstBytes {
					c.hasFirstBytes = true
					c.firstAnsByte = c.req.AnswerBytes(c.firstCand)
				}
				ans := c.req.AnswerBytes(cand)
				equal = AnswersEqualApartFromTimesForKind(kind, c.firstAnsByte, c.firstAnsTime, ans, models.PlaceOf(mk))
			} else {
				equal = mocksAnswerEqualApartFromTimesForKind(kind, c.firstMock, mk)
			}
			if !equal {
				c.answersData = true
				c.firstAnsByte = nil
				c.firstAnsFields = nil
				c.firstMock = nil
				var zero T
				c.firstCand = zero
			}
		}
	}

	// Rule 1: a used recording is NEVER given again,
	// whichever path used it. Unnamed recordings fail closed as used.
	if mk.Name == "" {
		return
	}
	if (c.req.IsUsed != nil && c.req.IsUsed(cand)) || IsRecordingUsed(c.db, mk) {
		if c.hasSchedule && c.curPause == 0 && !c.hasStart {
			if rp, ok := RecordingPauseIndex(c.sched, mk); ok && rp == 0 {
				c.hasStart = true
			}
		}
		needFit := !c.hasAnyFitInShape || (c.hasSchedule && c.curPause == 0 && (!c.hasStartFit || !c.hasLaterFit))
		if !c.inOpenTest && needFit && !c.state.wasServedNonFitting(mk.Name) && c.req.Fits(cand) {
			c.hasAnyFitInShape = true
			if c.hasSchedule {
				if rp, ok := RecordingPauseIndex(c.sched, mk); ok {
					if rp == 0 {
						c.hasStart = true
						c.hasStartFit = true
					} else if rp > 0 {
						c.hasLaterFit = true
					}
				}
			}
		}
		return
	}
	fits := c.req.Fits(cand)
	if fits {
		c.hasAnyFitInShape = true
	}
	if c.inOpenTest && !fits {
		return
	}

	var rank uint8
	if c.req.CandidateDiffs != nil {
		rank = OutsideWriteDateZoneRank(c.req.CandidateDiffs(cand))
	}

	at := models.PlaceOf(mk)
	recPause := -1
	placed := false
	if c.hasSchedule {
		recPause, placed = RecordingPauseIndex(c.sched, mk)
		if placed && recPause == 0 {
			c.hasStart = true
		}
		if fits && placed {
			if recPause == 0 {
				c.hasStartFit = true
			} else if recPause > 0 {
				c.hasLaterFit = true
			}
		}
	}

	// For equal-like calls (marked/masked or list-order-only) and open-test
	// outside writes, recordings ticked off ONLY for changed calls remain
	// eligible in the present pause (and overall when no WindowSchedule exists).
	// When a test window n+1 is open (inOpenTest), an unowned worker recording
	// captured inside open test n+1's own window [Start, End] also belongs to
	// the present moment rather than a later pause -- even if parallel recorded
	// tests overlapped and moved RecordingPauseIndex ahead of curPause+1.
	// Recordings strictly after Window(curPause).End remain later-pause and are
	// never stolen.
	isPresent := placed && recPause == c.curPause
	if !isPresent && c.inOpenTest && placed && c.curPause >= 0 && c.curPause < c.sched.Len() {
		win := c.sched.Window(c.curPause)
		if !win.Start.IsZero() && !win.End.IsZero() && !at.Before(win.Start) && !at.After(win.End) {
			isPresent = true
		}
	}
	if !c.hasAnyUnusedEq || betterPauseCandidate(rank, at, mk.Name, c.oldestAnyUnusedEqRank, c.oldestAnyUnusedEqAt, c.oldestAnyUnusedEqMk.Name) {
		c.hasAnyUnusedEq = true
		c.oldestAnyUnusedEq = cand
		c.oldestAnyUnusedEqMk = mk
		c.oldestAnyUnusedEqAt = at
		c.oldestAnyUnusedEqRank = rank
	}
	if isPresent {
		if !c.hasPresentEq || betterPauseCandidate(rank, at, mk.Name, c.oldestPresentEqRank, c.oldestPresentEqAt, c.oldestPresentEqMk.Name) {
			c.hasPresentEq = true
			c.oldestPresentEq = cand
			c.oldestPresentEqMk = mk
			c.oldestPresentEqAt = at
			c.oldestPresentEqRank = rank
		}
	}
	if fits {
		if !c.hasAnyUnusedFitEq || betterPauseCandidate(rank, at, mk.Name, c.oldestAnyUnusedFitEqRank, c.oldestAnyUnusedFitEqAt, c.oldestAnyUnusedFitEqMk.Name) {
			c.hasAnyUnusedFitEq = true
			c.oldestAnyUnusedFitEq = cand
			c.oldestAnyUnusedFitEqMk = mk
			c.oldestAnyUnusedFitEqAt = at
			c.oldestAnyUnusedFitEqRank = rank
		}
		if isPresent {
			if !c.hasPresentFitEq || betterPauseCandidate(rank, at, mk.Name, c.oldestPresentFitEqRank, c.oldestPresentFitEqAt, c.oldestPresentFitEqMk.Name) {
				c.hasPresentFitEq = true
				c.oldestPresentFitEq = cand
				c.oldestPresentFitEqMk = mk
				c.oldestPresentFitEqAt = at
				c.oldestPresentFitEqRank = rank
			}
		}
	}

	// Rule 3: skip recordings already ticked off for changed calls.
	if c.state.isTickedOff(mk.Name) {
		return
	}

	if !c.hasAnyUnused || betterPauseCandidate(rank, at, mk.Name, c.oldestAnyUnusedRank, c.oldestAnyUnusedAt, c.oldestAnyUnusedMk.Name) {
		c.hasAnyUnused = true
		c.oldestAnyUnused = cand
		c.oldestAnyUnusedMk = mk
		c.oldestAnyUnusedAt = at
		c.oldestAnyUnusedRank = rank
	}
	if fits {
		if !c.hasAnyUnusedFit || betterPauseCandidate(rank, at, mk.Name, c.oldestAnyUnusedFitRank, c.oldestAnyUnusedFitAt, c.oldestAnyUnusedFitMk.Name) {
			c.hasAnyUnusedFit = true
			c.oldestAnyUnusedFit = cand
			c.oldestAnyUnusedFitMk = mk
			c.oldestAnyUnusedFitAt = at
			c.oldestAnyUnusedFitRank = rank
		}
	}

	if !placed {
		return
	}
	switch {
	case recPause < c.curPause:
		entry := trackedEarlierMock[T]{cand: cand, mk: mk, at: at}
		recordTrackedEarlier(&c.earlier, &c.earlierOverflow, entry)
		if fits {
			recordTrackedEarlier(&c.earlierFit, &c.earlierFitOver, entry)
		}
	case recPause == c.curPause:
		if !c.hasPresent || betterPauseCandidate(rank, at, mk.Name, c.oldestPresentRank, c.oldestPresentAt, c.oldestPresentMk.Name) {
			c.hasPresent = true
			c.oldestPresent = cand
			c.oldestPresentMk = mk
			c.oldestPresentAt = at
			c.oldestPresentRank = rank
		}
		if fits {
			if !c.hasPresentFit || betterPauseCandidate(rank, at, mk.Name, c.oldestPresentFitRank, c.oldestPresentFitAt, c.oldestPresentFitMk.Name) {
				c.hasPresentFit = true
				c.oldestPresentFit = cand
				c.oldestPresentFitMk = mk
				c.oldestPresentFitAt = at
				c.oldestPresentFitRank = rank
			}
		}
	default:
		c.hasLater = true
	}
}

func recordTrackedEarlier[T any](dst *[]trackedEarlierMock[T], overflow *bool, entry trackedEarlierMock[T]) {
	// Deduplicate by recording name so repeated Add of the same mock never
	// consumes two slots in the bounded earlier-pause slice.
	list := *dst
	for i := range list {
		if list[i].mk.Name == entry.mk.Name {
			return
		}
	}
	pos := len(list)
	for i := range list {
		if earlierRecording(entry.at, entry.mk.Name, list[i].at, list[i].mk.Name) {
			pos = i
			break
		}
	}
	if len(list) < maxTrackedEarlierUnused {
		list = append(list, trackedEarlierMock[T]{})
		copy(list[pos+1:], list[pos:])
		list[pos] = entry
		*dst = list
		return
	}
	*overflow = true
	if pos >= maxTrackedEarlierUnused {
		return
	}
	copy(list[pos+1:], list[pos:maxTrackedEarlierUnused-1])
	list[pos] = entry
	*dst = list
}

// RacedTick reports whether Decide hit a concurrent tick-off race after all
// bounded tracked earlier-pause candidates were simultaneously claimed by
// other goroutines, signaling streaming callers to re-stream once.
func (c *OutsidePauseCollector[T]) RacedTick() bool {
	return c != nil && c.racedTick
}

func betterPauseCandidate(rankA uint8, atA time.Time, nameA string, rankB uint8, atB time.Time, nameB string) bool {
	if rankA != rankB {
		return rankA < rankB
	}
	return earlierRecording(atA, nameA, atB, nameB)
}

func earlierRecording(atA time.Time, nameA string, atB time.Time, nameB string) bool {
	if !atA.Equal(atB) {
		if atA.IsZero() {
			return false
		}
		if atB.IsZero() {
			return true
		}
		return atA.Before(atB)
	}
	return nameA < nameB
}

// Decide finalizes the verdict after all recorded candidates of the shape have
// been fed via Add.
//
// Caller contract: an OutsidePauseServe verdict only counts once the store has
// marked the recording as used; if another call was faster and claimed Mock
// first, ask the function again (at most as often as there are candidates) and
// never hand the same recording out twice. Every wiring should cover two
// equal-shaped concurrent calls under -race.
func (c *OutsidePauseCollector[T]) Decide() OutsidePauseDecision[T] {
	dec, _ := c.decideInternal()
	return dec
}

// atAppStart reports whether this collector is evaluating an outside-of-test
// call strictly before the first test (pause 0). Before the first test, the
// shared pause guard never issues a refusal of its own and instead returns
// OutsidePauseAsToday so the legacy mode path decides.
func (c *OutsidePauseCollector[T]) atAppStart() bool {
	if c.inOpenTest || inOpenTestForOutsideGuard(c.db) {
		return false
	}
	if c.hasSchedule {
		return c.curPause == 0
	}
	return beforeFirstTestForOutside(c.db)
}

// laterOnlyFitAtAppStart reports whether this call is strictly before the
// first test (pause 0), carries at least one non-timestamp diff (such as a
// job/instance ID recorded only in a later pause), and every fitting recording
// of the shape belongs to a later pause (pause > 0) with zero fitting
// recordings at pause 0.
func (c *OutsidePauseCollector[T]) laterOnlyFitAtAppStart() bool {
	if !c.atAppStart() || !c.hasSchedule || !c.hasStart || c.hasStartFit || !c.hasLaterFit {
		return false
	}
	for _, d := range c.req.Diffs {
		if d.Kind != dynamicval.KindTimestamp {
			return true
		}
	}
	return false
}

func (c *OutsidePauseCollector[T]) decideInternal() (OutsidePauseDecision[T], bool) {
	if c.bypass || c.totalCount == 0 {
		return OutsidePauseDecision[T]{
			Action:       OutsidePauseAsToday,
			CurrentPause: c.curPause,
		}, false
	}
	if c.inTestRefuse {
		return OutsidePauseDecision[T]{
			Action:       OutsidePauseRefuse,
			Reason:       OutsidePauseRefuseInOpenTestDisallowed,
			CurrentPause: c.curPause,
		}, false
	}

	// Single recorded answer (and no earlier observation of >=2 recordings of
	// this shape in the same staging): nobody can tell whether it carries
	// data, so delegate to legacy mode behavior.
	effectiveTotal := c.totalCount
	if c.hasCached && c.cachedShape.checkedCount > effectiveTotal {
		effectiveTotal = c.cachedShape.checkedCount
	}
	if c.req.WholeShapeHasData && effectiveTotal < 2 {
		effectiveTotal = 2
	}
	if effectiveTotal < 2 {
		return OutsidePauseDecision[T]{
			Action:                  OutsidePauseFallbackReleased,
			SingleAnswerReceiptOnly: c.singleAnswerIsReceiptOnly(),
			CurrentPause:            c.curPause,
		}, false
	}

	// Missing per-recording fit predicate on a multi-recording shape: fail safe
	// to the released choice rather than silently serving an unchecked recording.
	if c.req.Fits == nil {
		return OutsidePauseDecision[T]{
			Action:       OutsidePauseFallbackReleased,
			CurrentPause: c.curPause,
		}, false
	}

	// Cache shape classification once per shape per staging.
	hasData := c.answersData || (c.hasCached && c.cachedShape.hasData)
	c.state.recordShape(c.req.ShapeKey, hasData, effectiveTotal)

	// Rule 4: answers without data (all equal apart from times, such as
	// heartbeats and status-only writes) are always answered as today, both
	// between tests and inside an open test. Fits applies only to shapes whose
	// recorded answers carry data.
	if !hasData {
		return OutsidePauseDecision[T]{
			Action:         OutsidePauseAsToday,
			AnswersHasData: false,
			CurrentPause:   c.curPause,
		}, false
	}

	// Inside an open test, a new app-made ID/UUID/token on a data-bearing
	// write is always refused with nothing ticked off (status-only writes with
	// !hasData and single-recording shapes already returned above).
	if c.inTestRefuseIfD {
		return OutsidePauseDecision[T]{
			Action:         OutsidePauseRefuse,
			Reason:         OutsidePauseRefuseInOpenTestDisallowed,
			AnswersHasData: true,
			CurrentPause:   c.curPause,
		}, false
	}

	// Open-test path: non-fitting recordings were already excluded in Add, so
	// oldestAnyUnusedEq / oldestPresentEq hold strictly fitting unused mocks.
	if c.inOpenTest {
		if !c.hasAnyUnusedEq {
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseRefuse,
				Reason:         OutsidePauseRefuseAllUsed,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, false
		}
		if !c.hasSchedule {
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseServe,
				Candidate:      c.oldestAnyUnusedEq,
				Mock:           c.oldestAnyUnusedEqMk,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, false
		}
		if c.hasPresentEq {
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseServe,
				Candidate:      c.oldestPresentEq,
				Mock:           c.oldestPresentEqMk,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, false
		}
		return OutsidePauseDecision[T]{
			Action:         OutsidePauseRefuse,
			Reason:         OutsidePauseRefuseNoPresentPause,
			AnswersHasData: true,
			CurrentPause:   c.curPause,
		}, false
	}

	// Between-tests path: Fits only changes the order (an unused fitting
	// recording in the present pause, or anywhere without a WindowSchedule,
	// wins first); otherwise fall back to full-shape pause rules so anything
	// legacy mode answers between tests remains answered.
	hasEligibleFit := false
	if c.equalLikeOnly {
		hasEligibleFit = (!c.hasSchedule && c.hasAnyUnusedFitEq) || (c.hasSchedule && c.hasPresentFitEq)
	} else {
		hasEligibleFit = (!c.hasSchedule && c.hasAnyUnusedFit) || (c.hasSchedule && c.hasPresentFit)
	}

	if hasEligibleFit {
		if c.equalLikeOnly {
			if !c.hasSchedule {
				return OutsidePauseDecision[T]{
					Action:         OutsidePauseServe,
					Candidate:      c.oldestAnyUnusedFitEq,
					Mock:           c.oldestAnyUnusedFitEqMk,
					AnswersHasData: true,
					CurrentPause:   c.curPause,
				}, false
			}
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseServe,
				Candidate:      c.oldestPresentFitEq,
				Mock:           c.oldestPresentFitEqMk,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, false
		}

		// Verify at least one diff is actually changed under the data-bearing
		// rule (includes moved timestamps when hasData == true).
		changed := false
		for _, d := range c.req.Diffs {
			if IsOutsideWriteDiffChanged(d, true) {
				changed = true
				break
			}
		}
		if !changed {
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseAsToday,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, false
		}

		if !c.hasSchedule {
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseServe,
				Candidate:      c.oldestAnyUnusedFit,
				Mock:           c.oldestAnyUnusedFitMk,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, false
		}

		// Rule 3 over fitting earlier-pause unused recordings: refuse and tick
		// off the oldest one before serving present pause.
		if len(c.earlierFit) > 0 {
			for i := range c.earlierFit {
				name := c.earlierFit[i].mk.Name
				if c.state.tryTickOff(name) {
					return OutsidePauseDecision[T]{
						Action:         OutsidePauseRefuse,
						Reason:         OutsidePauseRefuseEarlierUnused,
						TickedOff:      name,
						AnswersHasData: true,
						CurrentPause:   c.curPause,
					}, false
				}
			}
			if c.earlierFitOver {
				c.racedTick = true
				return OutsidePauseDecision[T]{
					Action:         OutsidePauseRefuse,
					Reason:         OutsidePauseRefuseEarlierUnused,
					AnswersHasData: true,
					CurrentPause:   c.curPause,
				}, true
			}
		}

		// Rule 2: serve the oldest unused fitting recording in the present pause.
		return OutsidePauseDecision[T]{
			Action:         OutsidePauseServe,
			Candidate:      c.oldestPresentFit,
			Mock:           c.oldestPresentFitMk,
			AnswersHasData: true,
			CurrentPause:   c.curPause,
		}, false
	}

	// Between tests with data-carrying answers, when no unused fitting
	// recording stands in the present pause AND at least one recording of the
	// shape fits this call (used by a fitting caller or unused in another
	// pause), the caller has recordings of its own: never Serve a non-fitting
	// recording (another worker's/key's recording) and never tick off another
	// worker's earlier-pause recording. An earlier pause with an unused
	// fitting recording still refuses and ticks off as today; otherwise where
	// the full-shape path would Serve a non-fitting recording, return
	// OutsidePauseFallbackReleased so nothing is claimed and legacy mode
	// chooses.
	if c.hasAnyFitInShape {
		if c.laterOnlyFitAtAppStart() {
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseAsToday,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, false
		}
		if c.equalLikeOnly {
			if (!c.hasSchedule && c.hasAnyUnusedEq) || (c.hasSchedule && c.hasPresentEq) {
				return OutsidePauseDecision[T]{
					Action:         OutsidePauseFallbackReleased,
					AnswersHasData: true,
					CurrentPause:   c.curPause,
				}, false
			}
			if !c.hasAnyUnusedEq {
				return OutsidePauseDecision[T]{
					Action:         OutsidePauseRefuse,
					Reason:         OutsidePauseRefuseAllUsed,
					AnswersHasData: true,
					CurrentPause:   c.curPause,
				}, false
			}
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseRefuse,
				Reason:         OutsidePauseRefuseNoPresentPause,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, false
		}

		if c.hasSchedule && len(c.earlierFit) > 0 {
			for i := range c.earlierFit {
				name := c.earlierFit[i].mk.Name
				if c.state.tryTickOff(name) {
					return OutsidePauseDecision[T]{
						Action:         OutsidePauseRefuse,
						Reason:         OutsidePauseRefuseEarlierUnused,
						TickedOff:      name,
						AnswersHasData: true,
						CurrentPause:   c.curPause,
					}, false
				}
			}
			if c.earlierFitOver {
				c.racedTick = true
				return OutsidePauseDecision[T]{
					Action:         OutsidePauseRefuse,
					Reason:         OutsidePauseRefuseEarlierUnused,
					AnswersHasData: true,
					CurrentPause:   c.curPause,
				}, true
			}
		}

		if (!c.hasSchedule && c.hasAnyUnused) || (c.hasSchedule && c.hasPresent) {
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseFallbackReleased,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, false
		}
		if !c.hasAnyUnused || !c.hasSchedule || !c.hasLater {
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseRefuse,
				Reason:         OutsidePauseRefuseAllUsed,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, false
		}
		return OutsidePauseDecision[T]{
			Action:         OutsidePauseRefuse,
			Reason:         OutsidePauseRefuseNoPresentPause,
			AnswersHasData: true,
			CurrentPause:   c.curPause,
		}, false
	}

	// No recording of the shape fits this call (e.g. changed counter/number,
	// bare call, or mock replay): apply full-shape pause rules as before,
	// noting any recording served as a non-fitting fallback so a shifted
	// sequence (such as a counter running behind) never starves later calls.
	if c.equalLikeOnly {
		if !c.hasAnyUnusedEq {
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseRefuse,
				Reason:         OutsidePauseRefuseAllUsed,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, false
		}
		if !c.hasSchedule {
			c.state.markServedNonFitting(c.oldestAnyUnusedEqMk.Name)
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseServe,
				Candidate:      c.oldestAnyUnusedEq,
				Mock:           c.oldestAnyUnusedEqMk,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, false
		}
		if c.hasPresentEq {
			c.state.markServedNonFitting(c.oldestPresentEqMk.Name)
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseServe,
				Candidate:      c.oldestPresentEq,
				Mock:           c.oldestPresentEqMk,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, false
		}
		return OutsidePauseDecision[T]{
			Action:         OutsidePauseRefuse,
			Reason:         OutsidePauseRefuseNoPresentPause,
			AnswersHasData: true,
			CurrentPause:   c.curPause,
		}, false
	}

	// No unused fitting recording stands in the present pause -> treat as
	// Different over the full shape: Rule 1 (never reuse used), no-schedule
	// next unused in recorded order, Rule 3 (tick off earlier-pause unused),
	// Rule 2 (serve oldest unused in the present pause), else refuse so a
	// later pause is never stolen.
	if !c.hasAnyUnused {
		return OutsidePauseDecision[T]{
			Action:         OutsidePauseRefuse,
			Reason:         OutsidePauseRefuseAllUsed,
			AnswersHasData: true,
			CurrentPause:   c.curPause,
		}, false
	}
	if !c.hasSchedule {
		c.state.markServedNonFitting(c.oldestAnyUnusedMk.Name)
		return OutsidePauseDecision[T]{
			Action:         OutsidePauseServe,
			Candidate:      c.oldestAnyUnused,
			Mock:           c.oldestAnyUnusedMk,
			AnswersHasData: true,
			CurrentPause:   c.curPause,
		}, false
	}
	if len(c.earlier) > 0 {
		for i := range c.earlier {
			name := c.earlier[i].mk.Name
			if c.state.tryTickOff(name) {
				return OutsidePauseDecision[T]{
					Action:         OutsidePauseRefuse,
					Reason:         OutsidePauseRefuseEarlierUnused,
					TickedOff:      name,
					AnswersHasData: true,
					CurrentPause:   c.curPause,
				}, false
			}
		}
		if c.earlierOverflow {
			c.racedTick = true
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseRefuse,
				Reason:         OutsidePauseRefuseEarlierUnused,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, true
		}
		if !c.hasPresent && !c.hasLater {
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseRefuse,
				Reason:         OutsidePauseRefuseAllUsed,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, false
		}
	}
	if c.hasPresent {
		c.state.markServedNonFitting(c.oldestPresentMk.Name)
		return OutsidePauseDecision[T]{
			Action:         OutsidePauseServe,
			Candidate:      c.oldestPresent,
			Mock:           c.oldestPresentMk,
			AnswersHasData: true,
			CurrentPause:   c.curPause,
		}, false
	}
	return OutsidePauseDecision[T]{
		Action:         OutsidePauseRefuse,
		Reason:         OutsidePauseRefuseNoPresentPause,
		AnswersHasData: true,
		CurrentPause:   c.curPause,
	}, false
}

// DecideOutsideChangedCallStream runs OutsidePauseCollector over a streaming
// cohort (such as StreamWindowOffHeapCohortStaged on disk, including both used
// and unused recordings), automatically retrying if concurrent goroutines
// exhaust all bounded tracked earlier-pause candidates during a single pass.
//
// Caller contract: an OutsidePauseServe verdict only counts once the store has
// marked the recording as used; if another call was faster and claimed Mock
// first, ask the function again (at most as often as there are candidates) and
// never hand the same recording out twice. Every wiring should cover two
// equal-shaped concurrent calls under -race.
func DecideOutsideChangedCallStream[T any](
	db MockMemDb,
	req OutsideChangedCallRequest[T],
	stream func(add func(T)) error,
) (OutsidePauseDecision[T], error) {
	if stream == nil || req.MockOf == nil || outsideGuardBypassed(db) || len(req.Diffs) == 0 {
		return OutsidePauseDecision[T]{
			Action:       OutsidePauseAsToday,
			CurrentPause: -1,
		}, nil
	}
	for attempt := 0; attempt <= maxStreamRacedTickRetries; attempt++ {
		col := NewOutsidePauseCollector(db, req)
		if err := stream(col.Add); err != nil {
			return OutsidePauseDecision[T]{}, err
		}
		dec, racedTick := col.decideInternal()
		if !racedTick {
			return dec, nil
		}
	}
	col := NewOutsidePauseCollector(db, req)
	if err := stream(col.Add); err != nil {
		return OutsidePauseDecision[T]{}, err
	}
	return col.Decide(), nil
}

// DecideOutsideChangedCall is the single shared outside-write and pause decision
// function for outside-of-test calls (and late background calls arriving after
// the next test opened) after exact matching did not find an equal recording.
//
// Pass ALL recorded outside-of-test candidates of req.ShapeKey (both used and
// unused) without pre-filtering out used ones so the shape's recorded answers
// can be classified accurately. The candidates slice is never mutated in place.
//
// Caller contract: an OutsidePauseServe verdict only counts once the store has
// marked the recording as used; if another call was faster and claimed Mock
// first, ask the function again (at most as often as there are candidates) and
// never hand the same recording out twice. Every wiring should cover two
// equal-shaped concurrent calls under -race.
func DecideOutsideChangedCall[T any](
	db MockMemDb,
	req OutsideChangedCallRequest[T],
	candidates []T,
) OutsidePauseDecision[T] {
	if len(candidates) == 0 || req.MockOf == nil || outsideGuardBypassed(db) || len(req.Diffs) == 0 {
		return OutsidePauseDecision[T]{
			Action:       OutsidePauseAsToday,
			CurrentPause: -1,
		}
	}
	// Retry only if a concurrent goroutine ticked off the exact same oldest
	// earlier-pause recording between Add and tryTickOff, so concurrent calls
	// never double-tick one recording.
	for attempt := 0; attempt <= len(candidates); attempt++ {
		col := NewOutsidePauseCollector(db, req)
		for i := range candidates {
			col.Add(candidates[i])
		}
		dec, racedTick := col.decideInternal()
		if !racedTick {
			return dec
		}
	}
	col := NewOutsidePauseCollector(db, req)
	for i := range candidates {
		col.Add(candidates[i])
	}
	return col.Decide()
}

// DecideInOpenTestOutsideChangedCall evaluates a changed outside WRITE arriving
// while test n+1 is already open against outside-of-test recordings (after the
// open test's own recordings and exact outside-of-test recordings did not
// match). Intended for writes only; read-only polls keep their existing read
// path.
//
// Pass ALL recorded outside-of-test candidates of req.ShapeKey (both used and
// unused) without pre-filtering out used ones.
//
// Caller contract: an OutsidePauseServe verdict only counts once the store has
// marked the recording as used; if another call was faster and claimed Mock
// first, ask the function again (at most as often as there are candidates) and
// never hand the same recording out twice.
func DecideInOpenTestOutsideChangedCall[T any](
	db MockMemDb,
	req OutsideChangedCallRequest[T],
	candidates []T,
) OutsidePauseDecision[T] {
	if len(candidates) == 0 || req.MockOf == nil || outsideGuardBypassed(db) || len(req.Diffs) == 0 {
		return OutsidePauseDecision[T]{
			Action:       OutsidePauseAsToday,
			CurrentPause: -1,
		}
	}
	col := NewInOpenTestOutsidePauseCollector(db, req)
	for i := range candidates {
		col.Add(candidates[i])
		if col.inTestRefuse && col.totalCount > 0 {
			break
		}
	}
	return col.Decide()
}

// DecideInOpenTestOutsideChangedCallStream is the streaming companion to
// DecideInOpenTestOutsideChangedCall for off-heap cohorts streamed from disk
// (such as StreamWindowOffHeapCohortStaged, including both used and unused
// outside-of-test recordings). Intended for writes only.
func DecideInOpenTestOutsideChangedCallStream[T any](
	db MockMemDb,
	req OutsideChangedCallRequest[T],
	stream func(add func(T)) error,
) (OutsidePauseDecision[T], error) {
	if stream == nil || req.MockOf == nil || outsideGuardBypassed(db) || len(req.Diffs) == 0 {
		return OutsidePauseDecision[T]{
			Action:       OutsidePauseAsToday,
			CurrentPause: -1,
		}, nil
	}
	col := NewInOpenTestOutsidePauseCollector(db, req)
	if err := stream(col.Add); err != nil {
		return OutsidePauseDecision[T]{}, err
	}
	return col.Decide(), nil
}

// DecideOutsideChangedCallStreamWithFallback evaluates a changed outside write
// in a single O(1)-memory streaming pass over the whole cohort (gap or open
// test), applying the unified pause rules for data-carrying answers AND
// tracking the parser's own legacy mode winner (at most three O(1)
// candidate slots in memory) for OutsidePauseAsToday and
// OutsidePauseFallbackReleased. Intended for changed writes only; never use
// for polls (nothing here waits).
//
// On OutsidePauseFallbackReleased, whenever any recording in the shape fits
// (req.Fits), only fitting recordings may be chosen (preferring the present
// pause first) so a non-fitting sibling recording (e.g. worker B during A, A, B)
// is never claimed or marked. Recordings refused by the call's store
// (RefusesAnswer, e.g. hidden background via HideBackgroundWhen or another
// test's own recordings after a mid-call test open) are never offered.
//
// When a candidate is chosen (Serve, AsToday, or FallbackReleased) and
// dec.Mock != nil, admits dec.Mock into the resident window via AdmitWindowMock
// and, when unclaimed, marks it via fb.AdmitAndMark (retrying only on a lost
// race where another caller claimed it; never fabricating
// OutsidePauseRefuseAllUsed on retry exhaustion or looping on a store refusal).
func DecideOutsideChangedCallStreamWithFallback[T any](
	db MockMemDb,
	inOpenTest bool,
	req OutsideChangedCallRequest[T],
	fb OutsideReleasedFallback[T],
	stream func(add func(T)) error,
) (OutsidePauseDecision[T], error) {
	if stream == nil || req.MockOf == nil {
		return OutsidePauseDecision[T]{
			Action:       OutsidePauseAsToday,
			CurrentPause: -1,
		}, nil
	}
	bypass := outsideGuardBypassed(db) || len(req.Diffs) == 0
	isUsedCand := func(c T, mk *models.Mock) bool {
		return (req.IsUsed != nil && req.IsUsed(c)) || IsRecordingUsed(db, mk)
	}
	var (
		lostNames        map[string]struct{}
		lostFallback     T
		lostFallbackName string
		lostFallbackFits bool
		hasLostFallback  bool
	)
	recordLost := func(cand T, name string, fits bool) {
		if name == "" {
			return
		}
		if lostNames == nil {
			lostNames = make(map[string]struct{}, 4)
		}
		lostNames[name] = struct{}{}
		if !hasLostFallback ||
			(fits && !lostFallbackFits) ||
			(fits == lostFallbackFits && fb.Better != nil && fb.Better(cand, lostFallback)) {
			lostFallback = cand
			lostFallbackName = name
			lostFallbackFits = fits
			hasLostFallback = true
		}
	}
	for attempt := 0; attempt <= maxStreamRacedTickRetries; attempt++ {
		outsideChangedCallStreamWalks.Add(1)
		var (
			curFitsKnown bool
			curFitsVal   bool
		)
		evalFits := func(c T) bool {
			if !curFitsKnown {
				curFitsVal = req.Fits(c)
				curFitsKnown = true
			}
			return curFitsVal
		}
		colReq := req
		if req.Fits != nil {
			colReq.Fits = evalFits
		}
		var col *OutsidePauseCollector[T]
		if !bypass {
			if inOpenTest {
				col = NewInOpenTestOutsidePauseCollector(db, colReq)
			} else {
				col = NewOutsidePauseCollector(db, colReq)
			}
		}
		type unusedReleasedCand struct {
			cand         T
			fits         bool
			presentPause bool
			approxBytes  int64
		}
		var (
			bestReleased               T
			hasBestReleased            bool
			bestReleasedWasUnused      bool
			bestReleasedFits           bool
			bestLostUsedReleased       T
			hasBestLostUsedReleased    bool
			bestLostUsedFits           bool
			bestFittingReleased        T
			hasBestFittingReleased     bool
			bestFittingWasUnused       bool
			bestPresentFittingReleased T
			hasBestPresentFitting      bool
			bestPresentFittingUnused   bool
			bestStartReleased          T
			hasBestStartReleased       bool
			bestStartReleasedUnused    bool
			bestStartReleasedFits      bool
			anyFittingSeen             bool
			unusedReleased             []unusedReleasedCand
			unusedReleasedBytes        int64
		)
		trackReleased := fb.Better != nil
		curPause := -1
		var sched *models.WindowSchedule
		hasSchedule := false
		if col != nil && col.hasSchedule {
			curPause = col.curPause
			sched = col.sched
			hasSchedule = true
		}
		sawLostFallback := false
		feedCand := func(cand T) {
			mk := req.MockOf(cand)
			if mk == nil {
				return
			}
			// Never feed or select recordings refused by the call's store
			// (e.g. hidden background via HideBackgroundWhen / HideBackgroundForCall
			// or another test's own recordings after a mid-call test open).
			if RefusesAnswer(db, mk) {
				return
			}
			curFitsKnown = false
			curFitsVal = false
			isLost := false
			if lostNames != nil && mk.Name != "" {
				if _, tracked := lostNames[mk.Name]; tracked {
					isLost = true
					if hasLostFallback && mk.Name == lostFallbackName {
						sawLostFallback = true
					}
				}
			}
			if col != nil {
				col.Add(cand)
			}
			// Never re-select a candidate that already lost an atomic claim on
			// an earlier attempt for bestReleased (even if fb.Better does not
			// filter IsUsed), while keeping it in col.Add for shape classification.
			// For fitting fallback slots, allow an already-used lost candidate so
			// two concurrent callers racing on a worker's sole fitting recording
			// still let the second caller repeat it via skipMark without claiming
			// another worker's recording.
			if trackReleased && (fb.Eligible == nil || fb.Eligible(cand)) {
				candUsed := isUsedCand(cand, mk)
				candFits := col != nil && !col.inTestRefuse && req.Fits != nil && evalFits(cand)
				if !isLost {
					if !hasBestReleased {
						bestReleased = cand
						hasBestReleased = true
						bestReleasedWasUnused = !candUsed
						bestReleasedFits = candFits
					} else if ((!candUsed || !bestReleasedWasUnused) || (candFits && !bestReleasedFits)) && fb.Better(cand, bestReleased) {
						prevMk := req.MockOf(bestReleased)
						sameAsBest := mk.Name != "" && prevMk != nil && prevMk.Name == mk.Name
						bestReleased = cand
						bestReleasedFits = candFits
						if !sameAsBest {
							bestReleasedWasUnused = !candUsed
						} else if !candUsed {
							bestReleasedWasUnused = true
						}
					}
				} else if candUsed {
					// Fallback ONLY when no non-lost candidate exists (or when
					// the lost candidate fits and every remaining non-lost
					// candidate is non-fitting, or both are used and the lost
					// candidate ranks higher): lets losers repeat the now-used
					// fitting recording via skipMark instead of degrading to a
					// non-fitting filler or returning nil.
					if !hasBestLostUsedReleased || fb.Better(cand, bestLostUsedReleased) {
						bestLostUsedReleased = cand
						hasBestLostUsedReleased = true
						bestLostUsedFits = candFits
					}
				}
				if col != nil && col.atAppStart() && hasSchedule && sched != nil && (!isLost || candUsed) {
					if recPause, placed := RecordingPauseIndex(sched, mk); placed && recPause == 0 {
						if !hasBestStartReleased {
							bestStartReleased = cand
							hasBestStartReleased = true
							bestStartReleasedUnused = !candUsed
							bestStartReleasedFits = candFits
						} else if (!candUsed && !bestStartReleasedUnused) || (candUsed == !bestStartReleasedUnused && fb.Better(cand, bestStartReleased)) {
							prevMk := req.MockOf(bestStartReleased)
							sameAsBest := mk.Name != "" && prevMk != nil && prevMk.Name == mk.Name
							bestStartReleased = cand
							bestStartReleasedFits = candFits
							if !sameAsBest {
								bestStartReleasedUnused = !candUsed
							} else if !candUsed {
								bestStartReleasedUnused = true
							}
						}
					}
				}
				if candFits {
					anyFittingSeen = true
					if !isLost || candUsed {
						if !hasBestFittingReleased {
							bestFittingReleased = cand
							hasBestFittingReleased = true
							bestFittingWasUnused = !candUsed
						} else if (!candUsed || !bestFittingWasUnused) && fb.Better(cand, bestFittingReleased) {
							prevMk := req.MockOf(bestFittingReleased)
							sameAsBest := mk.Name != "" && prevMk != nil && prevMk.Name == mk.Name
							bestFittingReleased = cand
							if !sameAsBest {
								bestFittingWasUnused = !candUsed
							} else if !candUsed {
								bestFittingWasUnused = true
							}
						}
						if hasSchedule && sched != nil && curPause >= 0 {
							if recPause, placed := RecordingPauseIndex(sched, mk); placed && recPause == curPause {
								if !hasBestPresentFitting {
									bestPresentFittingReleased = cand
									hasBestPresentFitting = true
									bestPresentFittingUnused = !candUsed
								} else if (!candUsed || !bestPresentFittingUnused) && fb.Better(cand, bestPresentFittingReleased) {
									prevMk := req.MockOf(bestPresentFittingReleased)
									sameAsBest := mk.Name != "" && prevMk != nil && prevMk.Name == mk.Name
									bestPresentFittingReleased = cand
									if !sameAsBest {
										bestPresentFittingUnused = !candUsed
									} else if !candUsed {
										bestPresentFittingUnused = true
									}
								}
							}
						}
					}
				}
				// Buffer up to maxUnusedReleasedBuffer unused eligible candidates
				// within maxUnusedReleasedBytes (1 MiB per caller, first entry
				// always kept) so concurrent callers that lose the atomic claim
				// on #0 (or see #0 flip to used mid-stream) claim the next free
				// recording in O(1) without holding unbounded decoded payloads;
				// beyond that cap the bounded re-stream handles remaining callers.
				if !isLost && !candUsed {
					candPresent := false
					if hasSchedule && sched != nil && curPause >= 0 {
						if recPause, placed := RecordingPauseIndex(sched, mk); placed && recPause == curPause {
							candPresent = true
						}
					}
					candBytes := ApproxMockBytes(mk)
					entry := unusedReleasedCand{
						cand:         cand,
						fits:         candFits,
						presentPause: candPresent,
						approxBytes:  candBytes,
					}
					if len(unusedReleased) == 0 ||
						(len(unusedReleased) < maxUnusedReleasedBuffer && unusedReleasedBytes < maxUnusedReleasedBytes) {
						unusedReleased = append(unusedReleased, entry)
						unusedReleasedBytes += candBytes
						recordUnusedReleasedPeakBytes(unusedReleasedBytes)
					} else if candFits || candPresent {
						for i := range unusedReleased {
							if (!unusedReleased[i].fits && candFits) ||
								(unusedReleased[i].fits == candFits && !unusedReleased[i].presentPause && candPresent) {
								unusedReleasedBytes += candBytes - unusedReleased[i].approxBytes
								unusedReleased[i] = entry
								for len(unusedReleased) > 1 && unusedReleasedBytes > maxUnusedReleasedBytes {
									evict := -1
									for j := range unusedReleased {
										if j == i {
											continue
										}
										if evict < 0 ||
											(!unusedReleased[j].fits && unusedReleased[evict].fits) ||
											(unusedReleased[j].fits == unusedReleased[evict].fits && !unusedReleased[j].presentPause && unusedReleased[evict].presentPause) {
											evict = j
										}
									}
									if evict < 0 {
										break
									}
									unusedReleasedBytes -= unusedReleased[evict].approxBytes
									last := len(unusedReleased) - 1
									unusedReleased[evict] = unusedReleased[last]
									var zero unusedReleasedCand
									unusedReleased[last] = zero
									unusedReleased = unusedReleased[:last]
									if i == last {
										i = evict
									}
								}
								recordUnusedReleasedPeakBytes(unusedReleasedBytes)
								break
							}
						}
					}
				}
			}
		}
		err := stream(feedCand)
		if err != nil {
			return OutsidePauseDecision[T]{}, err
		}
		if hasLostFallback && !sawLostFallback {
			feedCand(lostFallback)
		}
		var dec OutsidePauseDecision[T]
		racedTick := false
		if col == nil {
			dec = OutsidePauseDecision[T]{
				Action:       OutsidePauseAsToday,
				CurrentPause: -1,
			}
		} else {
			dec, racedTick = col.decideInternal()
		}
		if racedTick && attempt < maxStreamRacedTickRetries {
			continue
		}
		pickedOtherPauseFit := false
		pickedWasUnused := false
		pickedFits := false
		pickReleased := func() {
			if hasBestReleased {
				if hasBestLostUsedReleased &&
					((anyFittingSeen && bestLostUsedFits && !bestReleasedFits) ||
						(!bestReleasedWasUnused && fb.Better(bestLostUsedReleased, bestReleased))) {
					dec.Candidate = bestLostUsedReleased
					dec.Mock = req.MockOf(bestLostUsedReleased)
					pickedFits = bestLostUsedFits
					return
				}
				dec.Candidate = bestReleased
				dec.Mock = req.MockOf(bestReleased)
				pickedWasUnused = bestReleasedWasUnused
				pickedFits = bestReleasedFits
			} else if hasBestLostUsedReleased {
				dec.Candidate = bestLostUsedReleased
				dec.Mock = req.MockOf(bestLostUsedReleased)
				pickedFits = bestLostUsedFits
			}
		}
		switch dec.Action {
		case OutsidePauseRefuse:
			return dec, nil
		case OutsidePauseAsToday:
			if col != nil && col.laterOnlyFitAtAppStart() && hasBestStartReleased {
				dec.Candidate = bestStartReleased
				dec.Mock = req.MockOf(bestStartReleased)
				pickedWasUnused = bestStartReleasedUnused
				pickedFits = bestStartReleasedFits
			} else {
				pickReleased()
			}
		case OutsidePauseFallbackReleased:
			if anyFittingSeen {
				// Fits-only choice: when any eligible recording in the shape
				// fits, never fall back to a non-fitting sibling (e.g. worker B
				// during A, A, B). Prefer a fitting recording from the present
				// pause first so later pauses retain their own unused recordings.
				if hasBestPresentFitting {
					dec.Candidate = bestPresentFittingReleased
					dec.Mock = req.MockOf(bestPresentFittingReleased)
					pickedWasUnused = bestPresentFittingUnused
					pickedFits = true
				} else if hasBestFittingReleased {
					dec.Candidate = bestFittingReleased
					dec.Mock = req.MockOf(bestFittingReleased)
					if col != nil && col.totalCount >= 2 && hasSchedule {
						pickedOtherPauseFit = true
					}
					pickedWasUnused = bestFittingWasUnused && !pickedOtherPauseFit
					pickedFits = true
				}
			} else {
				pickReleased()
			}
		}
		tryClaimBufferedUnused := func(skipName string) (OutsidePauseDecision[T], bool) {
			if fb.AdmitAndMark == nil || len(unusedReleased) == 0 {
				return OutsidePauseDecision[T]{}, false
			}
			cands := make([]T, 0, len(unusedReleased))
			for _, u := range unusedReleased {
				mk := req.MockOf(u.cand)
				if mk == nil || (skipName != "" && mk.Name == skipName) || isUsedCand(u.cand, mk) {
					continue
				}
				if anyFittingSeen {
					if !u.fits {
						continue
					}
					if dec.Action == OutsidePauseFallbackReleased && hasBestPresentFitting && !u.presentPause {
						continue
					}
				}
				cands = append(cands, u.cand)
			}
			if len(cands) == 0 {
				return OutsidePauseDecision[T]{}, false
			}
			sort.SliceStable(cands, func(i, j int) bool {
				return fb.Better(cands[i], cands[j])
			})
			for _, c := range cands {
				mk := req.MockOf(c)
				if mk == nil || (skipName != "" && mk.Name == skipName) || isUsedCand(c, mk) {
					continue
				}
				if admErr := AdmitWindowMock(db, mk); admErr != nil {
					continue
				}
				tryDec := dec
				tryDec.Candidate = c
				tryDec.Mock = mk
				if fb.AdmitAndMark(tryDec) {
					return tryDec, true
				}
			}
			return OutsidePauseDecision[T]{}, false
		}
		if dec.Mock != nil {
			if admErr := AdmitWindowMock(db, dec.Mock); admErr != nil {
				return OutsidePauseDecision[T]{}, admErr
			}
			// On AsToday and FallbackReleased, an already-used repeat (or a
			// cross-pause fitting repeat on a scheduled multi-recording shape)
			// answers directly without calling AdmitAndMark so nothing is
			// claimed or double-retried. However, if the chosen recording was
			// unused when scanned during this pass and flipped to used
			// mid-stream before AdmitAndMark, first try the remaining buffered
			// unused candidates from this pass, then fall back to a bounded
			// re-stream so losers never duplicate #0 while unused recordings
			// remain.
			alreadyUsed := isUsedCand(dec.Candidate, dec.Mock)
			if (dec.Action == OutsidePauseAsToday || dec.Action == OutsidePauseFallbackReleased) &&
				alreadyUsed && pickedWasUnused && !pickedOtherPauseFit {
				if won, ok := tryClaimBufferedUnused(dec.Mock.Name); ok {
					return won, nil
				}
				if attempt < maxStreamRacedTickRetries {
					recordLost(dec.Candidate, dec.Mock.Name, pickedFits)
					continue
				}
			}
			skipMark := (dec.Action == OutsidePauseAsToday || dec.Action == OutsidePauseFallbackReleased) &&
				(alreadyUsed || pickedOtherPauseFit)
			if !skipMark && fb.AdmitAndMark != nil && !fb.AdmitAndMark(dec) {
				// Distinguish a genuine lost race (another caller claimed/used
				// dec.Candidate via parser-local IsUsed or store IsRecordingUsed,
				// or req.IsUsed is nil) from a store refusal of an unused
				// recording (e.g. hidden background or settled mid-call test
				// open). Never loop 65 full walks on a refused unused mock.
				if req.IsUsed != nil && !isUsedCand(dec.Candidate, dec.Mock) {
					return OutsidePauseDecision[T]{
						Action:         OutsidePauseAsToday,
						AnswersHasData: dec.AnswersHasData,
						CurrentPause:   dec.CurrentPause,
					}, nil
				}
				if dec.Action == OutsidePauseAsToday || dec.Action == OutsidePauseFallbackReleased {
					if won, ok := tryClaimBufferedUnused(dec.Mock.Name); ok {
						return won, nil
					}
				}
				if attempt < maxStreamRacedTickRetries {
					recordLost(dec.Candidate, dec.Mock.Name, pickedFits)
					continue
				}
				// Retry limit exhausted: never fabricate OutsidePauseRefuseAllUsed
				// (not on the closed refusal list). Answer AsToday/FallbackReleased
				// without marking; fall back to empty AsToday on Serve.
				if dec.Action == OutsidePauseAsToday || dec.Action == OutsidePauseFallbackReleased {
					return dec, nil
				}
				return OutsidePauseDecision[T]{
					Action:         OutsidePauseAsToday,
					AnswersHasData: dec.AnswersHasData,
					CurrentPause:   dec.CurrentPause,
				}, nil
			}
		}
		return dec, nil
	}
	return OutsidePauseDecision[T]{
		Action:       OutsidePauseAsToday,
		CurrentPause: -1,
	}, nil
}

// ResidentOutsideStagedRanger visits all staged resident outside-pool
// recordings of kind (including already-used recordings, and including
// background-pool / worker recordings visible inside an open test) without
// promoting off-heap recordings into memory. StreamWindowOutsideChangedCall
// uses it so resident or previously admitted recordings that OutsideTestPool
// omits as spent are never lost from shape classification or fallback walks.
type ResidentOutsideStagedRanger interface {
	RangeResidentOutsideStaged(kind models.Kind, visit func(*models.Mock) bool)
}

func unwrapResidentOutsideStagedRanger(db MockMemDb) ResidentOutsideStagedRanger {
	type baseProvider interface{ BaseMockDb() MockMemDb }
	for depth := 0; db != nil && depth < maxPauseUnwrapDepth; depth++ {
		if r, ok := db.(ResidentOutsideStagedRanger); ok {
			return r
		}
		var next MockMemDb
		// Peel one wrapper layer at a time (BaseMockDb before RootMockMemDb)
		// so scopedMockDb and heldScope are never bypassed by jumping straight
		// to the root MockManager.
		if bp, ok := db.(baseProvider); ok {
			next = bp.BaseMockDb()
		}
		if next == nil || next == db {
			if u, ok := db.(rootMockMemDbUnwrapper); ok {
				next = u.RootMockMemDb()
			}
		}
		if next == nil || next == db {
			return nil
		}
		db = next
	}
	return nil
}

// RangeResidentOutsideStaged invokes ResidentOutsideStagedRanger on db (if
// implemented by db or an immediate wrapper) without promoting off-heap mocks.
func RangeResidentOutsideStaged(db MockMemDb, kind models.Kind, visit func(*models.Mock) bool) {
	if visit == nil {
		return
	}
	if ranger := unwrapResidentOutsideStagedRanger(db); ranger != nil {
		ranger.RangeResidentOutsideStaged(kind, visit)
	}
}

// StreamWindowOutsideChangedCall is the single shared off-heap fallback walk
// for all request-key-paged parsers when a changed write fits no exact
// recording on a giant (>4,096) differing cohort. Intended for changed writes
// only; never use for polls (nothing here waits).
//
// It feeds any already-resident candidates first (plus any staged resident
// recordings omitted as spent by OutsideTestPool via
// ResidentOutsideStagedRanger), then streams the remaining off-heap staged
// cohort via StreamWindowOffHeapCohortStaged in bounded chunks (keeping O(1)
// fallback memory: bounded released slots, O(resident) dedup map, plus
// OutsidePauseCollector's fixed slots), and finally re-runs
// ResidentOutsideStagedRanger once so any recording admitted concurrently by
// another caller mid-stream is never missed.
//
// Caller contract for wrap: RangeResidentOutsideStaged visits every resident
// staged recording of kind regardless of keys, so wrap MUST reject recordings
// belonging to other shapes/keys (returning zero, false).
func StreamWindowOutsideChangedCall[T any](
	db MockMemDb,
	kind models.Kind,
	keys []string,
	chunkSize int,
	inOpenTest bool,
	resident []T,
	req OutsideChangedCallRequest[T],
	fb OutsideReleasedFallback[T],
	wrap func(*models.Mock) (T, bool),
) (OutsidePauseDecision[T], error) {
	if req.MockOf == nil || wrap == nil {
		return OutsidePauseDecision[T]{
			Action:       OutsidePauseAsToday,
			CurrentPause: -1,
		}, nil
	}
	if chunkSize <= 0 {
		chunkSize = 256
	}
	ranger := unwrapResidentOutsideStagedRanger(db)
	return DecideOutsideChangedCallStreamWithFallback(db, inOpenTest, req, fb, func(add func(T)) error {
		// residentSeen tracks ONLY the small O(resident) set (resident +
		// RangeResidentOutsideStaged). Off-heap chunks only check membership
		// without inserting into residentSeen so giant 6,000-30,000 off-heap
		// cohorts keep strict O(1) extra memory (StreamWindowOffHeapCohortStaged
		// already deduplicates global indexes via slices.Compact).
		var residentSeen map[string]struct{}
		markResidentSeen := func(name string) bool {
			if name == "" {
				return false
			}
			if residentSeen == nil {
				residentSeen = make(map[string]struct{}, len(resident)+8)
			}
			if _, dup := residentSeen[name]; dup {
				return true
			}
			residentSeen[name] = struct{}{}
			return false
		}
		for i := range resident {
			if mk := req.MockOf(resident[i]); mk != nil && mk.Name != "" {
				markResidentSeen(mk.Name)
			}
			add(resident[i])
		}
		if ranger != nil {
			ranger.RangeResidentOutsideStaged(kind, func(mk *models.Mock) bool {
				if mk == nil || markResidentSeen(mk.Name) {
					return true
				}
				if cand, ok := wrap(mk); ok {
					add(cand)
				}
				return true
			})
		}
		if len(keys) == 0 {
			return nil
		}
		if err := StreamWindowOffHeapCohortStaged(db, kind, keys, chunkSize, func(chunk []*models.Mock) bool {
			for _, mk := range chunk {
				if mk == nil {
					continue
				}
				if residentSeen != nil && mk.Name != "" {
					if _, dup := residentSeen[mk.Name]; dup {
						continue
					}
				}
				if cand, ok := wrap(mk); ok {
					add(cand)
				}
			}
			return true
		}); err != nil {
			return err
		}
		// Re-run the resident ranger once after the off-heap stream so any
		// recording admitted by a concurrent caller during the stream (which
		// StreamWindowOffHeapCohortStaged skips once resident) is still seen.
		if ranger != nil {
			ranger.RangeResidentOutsideStaged(kind, func(mk *models.Mock) bool {
				if mk == nil || markResidentSeen(mk.Name) {
					return true
				}
				if cand, ok := wrap(mk); ok {
					add(cand)
				}
				return true
			})
		}
		return nil
	})
}

// maxAnswerCompareBytes caps structured parsing of huge answers so a 1 MB+
// payload never causes quadratic work; unequal payloads above this cap fail
// safe as carrying data.
const maxAnswerCompareBytes = 1 << 20

// AnswersEqualApartFromTimes reports whether two recorded answer payloads a
// (recorded at tA) and b (recorded at tB) are identical once clock timestamps
// are ignored.
func AnswersEqualApartFromTimes(a []byte, tA time.Time, b []byte, tB time.Time) bool {
	return AnswersEqualApartFromTimesForKind("", a, tA, b, tB)
}

// AnswersEqualApartFromTimesForKind reports whether two recorded answer
// payloads a (recorded at tA) and b (recorded at tB) are identical once clock
// timestamps and kind's canonical server-receipt fields (in JSON objects or
// leaf XML elements) are ignored.
func AnswersEqualApartFromTimesForKind(kind OutsideAnswerKind, a []byte, tA time.Time, b []byte, tB time.Time) bool {
	if bytes.Equal(a, b) {
		return true
	}
	if len(a) == 0 || len(b) == 0 || len(a) > maxAnswerCompareBytes || len(b) > maxAnswerCompareBytes {
		return false
	}
	if !utf8.Valid(a) || !utf8.Valid(b) || hasBinaryControlByte(a) || hasBinaryControlByte(b) {
		return false
	}
	normKind := normalizeOutsideAnswerKind(kind)
	ta, tb := bytes.TrimSpace(a), bytes.TrimSpace(b)
	if len(ta) > 0 && len(tb) > 0 && (ta[0] == '{' || ta[0] == '[') && ta[0] == tb[0] {
		if ja, okA := decodeJSONNumberValue(ta); okA {
			if jb, okB := decodeJSONNumberValue(tb); okB {
				if hasPayloadReceiptFields(normKind) {
					ja = stripServerReceiptFields(normKind, ja)
					jb = stripServerReceiptFields(normKind, jb)
				}
				return jsonValuesEqualApartFromTimes("", ja, tA, jb, tB)
			}
		}
	}
	sa, sb := string(a), string(b)
	if hasPayloadReceiptFields(normKind) && len(ta) > 0 && len(tb) > 0 && ta[0] == '<' && tb[0] == '<' {
		sa = stripXMLReceiptElements(normKind, sa)
		sb = stripXMLReceiptElements(normKind, sb)
		if sa == sb {
			return true
		}
	}
	return textEqualApartFromTimes(sa, tA, sb, tB)
}

// isOutsideUserDataContainerKey reports whether lowerKey names a user
// application data container inside a structured protocol answer map (for
// example Aerospike "bins", ZooKeeper "data", Memcached/Couchbase "body", SQL
// "rows"). Server-receipt stripping NEVER descends into these containers so
// application fields that happen to share a receipt name (such as an Aerospike
// bin named "ttl" or a ZooKeeper znode JSON field named "version") stay data.
func isOutsideUserDataContainerKey(lowerKey string) bool {
	switch lowerKey {
	case "bins",
		"body",
		"data",
		"value",
		"values",
		"payload",
		"row",
		"rows",
		"message",
		"result",
		"document",
		"documents",
		"ops",
		"fields":
		return true
	}
	return false
}

func stripServerReceiptFields(kind OutsideAnswerKind, v any) any {
	if !hasPayloadReceiptFields(kind) {
		return v
	}
	switch tv := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			if IsOutsideServerReceiptField(kind, k) {
				continue
			}
			if isOutsideUserDataContainerKey(strings.ToLower(strings.TrimSpace(k))) {
				out[k] = val
				continue
			}
			out[k] = stripServerReceiptFields(kind, val)
		}
		return out
	case []any:
		out := make([]any, len(tv))
		for i := range tv {
			out[i] = stripServerReceiptFields(kind, tv[i])
		}
		return out
	default:
		return v
	}
}

// stripXMLReceiptElements canonicalizes leaf XML elements whose local tag name
// is a registered server receipt for kind (for example SQS <MessageId> and
// <SequenceNumber>) from "<Tag>value</Tag>" to "<Tag/>".
func stripXMLReceiptElements(kind OutsideAnswerKind, s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		lt := strings.IndexByte(s[i:], '<')
		if lt < 0 {
			b.WriteString(s[i:])
			break
		}
		lt += i
		b.WriteString(s[i:lt])
		gt := strings.IndexByte(s[lt:], '>')
		if gt < 0 {
			b.WriteString(s[lt:])
			break
		}
		gt += lt
		tagContent := strings.TrimSpace(s[lt+1 : gt])
		if tagContent == "" || tagContent[0] == '/' || tagContent[0] == '?' || tagContent[0] == '!' || tagContent[len(tagContent)-1] == '/' {
			b.WriteString(s[lt : gt+1])
			i = gt + 1
			continue
		}
		fullTag := tagContent
		if sp := strings.IndexAny(fullTag, " \t\r\n"); sp >= 0 {
			fullTag = fullTag[:sp]
		}
		localTag := fullTag
		if colon := strings.LastIndexByte(localTag, ':'); colon >= 0 {
			localTag = localTag[colon+1:]
		}
		if !IsOutsideServerReceiptField(kind, localTag) {
			b.WriteString(s[lt : gt+1])
			i = gt + 1
			continue
		}
		closeTag := "</" + fullTag + ">"
		closeIdx := strings.Index(s[gt+1:], closeTag)
		if closeIdx < 0 {
			b.WriteString(s[lt : gt+1])
			i = gt + 1
			continue
		}
		inner := s[gt+1 : gt+1+closeIdx]
		if strings.IndexByte(inner, '<') >= 0 {
			b.WriteString(s[lt : gt+1])
			i = gt + 1
			continue
		}
		b.WriteByte('<')
		b.WriteString(fullTag)
		b.WriteString("/>")
		i = gt + 1 + closeIdx + len(closeTag)
	}
	return b.String()
}

func hasBinaryControlByte(b []byte) bool {
	for _, c := range b {
		if c < 0x09 || (c > 0x0d && c < 0x20) {
			return true
		}
	}
	return false
}

func decodeJSONNumberValue(b []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, false
	}
	return v, true
}

func jsonValuesEqualApartFromTimes(field string, a any, tA time.Time, b any, tB time.Time) bool {
	switch va := a.(type) {
	case nil:
		return b == nil
	case bool:
		vb, ok := b.(bool)
		return ok && va == vb
	case string:
		vb, ok := b.(string)
		if !ok {
			return false
		}
		return stringValuesEqualApartFromTimes(field, va, tA, vb, tB)
	case json.Number:
		vb, ok := b.(json.Number)
		if !ok {
			return false
		}
		sa, sb := va.String(), vb.String()
		if sa == sb {
			return true
		}
		return isClockTimestampDiff(field, sa, tA, sb, tB)
	case []any:
		vb, ok := b.([]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !jsonValuesEqualApartFromTimes(field, va[i], tA, vb[i], tB) {
				return false
			}
		}
		return true
	case map[string]any:
		vb, ok := b.(map[string]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for k, aval := range va {
			bval, exists := vb[k]
			if !exists {
				return false
			}
			if !jsonValuesEqualApartFromTimes(k, aval, tA, bval, tB) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a, b)
	}
}

func stringValuesEqualApartFromTimes(field, a string, tA time.Time, b string, tB time.Time) bool {
	if a == b {
		return true
	}
	if isClockTimestampDiff(field, a, tA, b, tB) {
		return true
	}
	if decA, okA := decodePrintableBase64(a); okA {
		if decB, okB := decodePrintableBase64(b); okB {
			if AnswersEqualApartFromTimes(decA, tA, decB, tB) {
				return true
			}
		}
	}
	return textEqualApartFromTimes(a, tA, b, tB)
}

// decodePrintableBase64 decodes s when it is canonical standard base64 of
// non-empty printable UTF-8 bytes (for example JSON-marshaled Go []byte column
// values such as Postgres DataRow timestamptz payloads).
func decodePrintableBase64(s string) ([]byte, bool) {
	if len(s) < 8 || len(s)%4 != 0 || len(s) > maxAnswerCompareBytes {
		return nil, false
	}
	dec, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(dec) == 0 || !utf8.Valid(dec) || hasBinaryControlByte(dec) {
		return nil, false
	}
	if base64.StdEncoding.EncodeToString(dec) != s {
		return nil, false
	}
	return dec, true
}

// ValuesEqualApartFromTimes compares two structured protocol answer values a
// (recorded at tA) and b (recorded at tB) ignoring wall-clock timestamps.
// Handles time.Time / *time.Time, []byte, signed/unsigned/float/json.Number
// numeric epochs, strings (including Postgres timestamptz +00 offsets and
// base64-encoded []byte values), booleans, slices, and maps.
func ValuesEqualApartFromTimes(a any, tA time.Time, b any, tB time.Time) bool {
	return ValuesEqualApartFromTimesForKind("", a, tA, b, tB)
}

// ValuesEqualApartFromTimesForKind compares two structured protocol answer
// values ignoring wall-clock timestamps and kind's canonical server-receipt
// fields (recursively across nested map[string]any and []any).
func ValuesEqualApartFromTimesForKind(kind OutsideAnswerKind, a any, tA time.Time, b any, tB time.Time) bool {
	normKind := normalizeOutsideAnswerKind(kind)
	if hasPayloadReceiptFields(normKind) {
		a = stripServerReceiptFields(normKind, a)
		b = stripServerReceiptFields(normKind, b)
	}
	return typedValuesEqualApartFromTimesForKind(normKind, "", a, tA, b, tB)
}

func typedValuesEqualApartFromTimesForKind(kind OutsideAnswerKind, field string, a any, tA time.Time, b any, tB time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if ta, okA := unwrapTimeValue(a); okA {
		if tb, okB := unwrapTimeValue(b); okB {
			if ta.Equal(tb) {
				return true
			}
			return isClockTimestampDiff(field, ta.Format(time.RFC3339Nano), tA, tb.Format(time.RFC3339Nano), tB)
		}
		return false
	}
	if ba, okA := a.([]byte); okA {
		bb, okB := b.([]byte)
		if !okB {
			return false
		}
		// Compare embedded user []byte payloads apart from clock times only
		// (never stripping protocol server-receipt keys from user JSON bytes).
		return AnswersEqualApartFromTimes(ba, tA, bb, tB)
	}
	if na, okA := formatNumericValue(a); okA {
		nb, okB := formatNumericValue(b)
		if !okB {
			return false
		}
		if na == nb {
			return true
		}
		return isClockTimestampDiff(field, na, tA, nb, tB)
	}
	switch va := a.(type) {
	case bool:
		vb, ok := b.(bool)
		return ok && va == vb
	case string:
		vb, ok := b.(string)
		if !ok {
			return false
		}
		return stringValuesEqualApartFromTimes(field, va, tA, vb, tB)
	case []any:
		vb, ok := b.([]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !typedValuesEqualApartFromTimesForKind(kind, field, va[i], tA, vb[i], tB) {
				return false
			}
		}
		return true
	case map[string]any:
		vb, ok := b.(map[string]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for k, aval := range va {
			bval, exists := vb[k]
			if !exists {
				return false
			}
			if !typedValuesEqualApartFromTimesForKind(kind, k, aval, tA, bval, tB) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a, b)
	}
}

func unwrapTimeValue(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		return t, true
	case *time.Time:
		if t == nil {
			return time.Time{}, false
		}
		return *t, true
	default:
		return time.Time{}, false
	}
}

func formatNumericValue(v any) (string, bool) {
	switch n := v.(type) {
	case json.Number:
		return n.String(), true
	case int:
		return strconv.FormatInt(int64(n), 10), true
	case int8:
		return strconv.FormatInt(int64(n), 10), true
	case int16:
		return strconv.FormatInt(int64(n), 10), true
	case int32:
		return strconv.FormatInt(int64(n), 10), true
	case int64:
		return strconv.FormatInt(n, 10), true
	case uint:
		return strconv.FormatUint(uint64(n), 10), true
	case uint8:
		return strconv.FormatUint(uint64(n), 10), true
	case uint16:
		return strconv.FormatUint(uint64(n), 10), true
	case uint32:
		return strconv.FormatUint(uint64(n), 10), true
	case uint64:
		return strconv.FormatUint(n, 10), true
	case float32:
		return strconv.FormatFloat(float64(n), 'f', -1, 32), true
	case float64:
		return strconv.FormatFloat(n, 'f', -1, 64), true
	default:
		return "", false
	}
}

// normalizeShortTZOffset turns Postgres-style two-digit timezone offsets
// (for example "2026-12-27 10:00:18.123456+00" or "-05") into RFC3339-compatible
// "+00:00" / "-05:00" so dynamicval.MatchTimestamp recognizes them.
func normalizeShortTZOffset(s string) string {
	n := len(s)
	if n < 22 || n > 40 {
		return s
	}
	if (s[n-3] == '+' || s[n-3] == '-') &&
		s[n-2] >= '0' && s[n-2] <= '9' &&
		s[n-1] >= '0' && s[n-1] <= '9' &&
		s[4] == '-' && s[7] == '-' && (s[10] == ' ' || s[10] == 'T') &&
		s[13] == ':' && s[16] == ':' {
		return s + ":00"
	}
	return s
}

func isClockTimestampDiff(field, a string, tA time.Time, b string, tB time.Time) bool {
	if a == b || a == "" || b == "" {
		return false
	}
	na, nb := normalizeShortTZOffset(a), normalizeShortTZOffset(b)
	if !tA.IsZero() && !tB.IsZero() {
		opts := dynamicval.Options{
			RecordedAt: tA,
			Now:        tB,
			FieldName:  field,
		}
		if dynamicval.MatchTimestamp(na, nb, opts) {
			return true
		}
		// MatchTimestamp compares replay >= recorded; check reversed order in
		// case candidates were passed out of chronological order.
		rev := dynamicval.Options{
			RecordedAt: tB,
			Now:        tA,
			FieldName:  field,
		}
		if dynamicval.MatchTimestamp(nb, na, rev) {
			return true
		}
		if dynamicval.SameClockDistanceAcrossZones(na, tA, nb, tB) ||
			dynamicval.SameClockDistanceAcrossZones(nb, tB, na, tA) {
			return true
		}
		return false
	}
	// Without mock timestamps, accept only explicit formatted date-time
	// layouts (never bare integers) so numeric IDs are never mistaken for
	// timestamps.
	return isExplicitFormattedTimestamp(na) && isExplicitFormattedTimestamp(nb)
}

var explicitTimestampLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	time.RFC1123,
	time.RFC1123Z,
	time.RFC822,
	time.RFC822Z,
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999-0700",
	"2006-01-02 15:04:05.999999999-07",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05-0700",
	"2006-01-02 15:04:05-07",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04:05",
}

func isExplicitFormattedTimestamp(s string) bool {
	if len(s) < 19 || len(s) > 40 {
		return false
	}
	for _, layout := range explicitTimestampLayouts {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}

func isTextDelimiter(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', ',', ';', '=', '"', '\'', '(', ')', '[', ']', '{', '}', '<', '>':
		return true
	}
	return false
}

func textEqualApartFromTimes(a string, tA time.Time, b string, tB time.Time) bool {
	if a == b {
		return true
	}
	if isClockTimestampDiff("", strings.TrimSpace(a), tA, strings.TrimSpace(b), tB) {
		return true
	}
	// Compare line-by-line first so header/value lines like
	// "Date: Sun, 27 Dec 2026 05:00:00 GMT" keep spaces inside RFC1123 dates.
	linesA := strings.Split(a, "\n")
	linesB := strings.Split(b, "\n")
	if len(linesA) != len(linesB) {
		return false
	}
	for i := range linesA {
		la, lb := strings.TrimSuffix(linesA[i], "\r"), strings.TrimSuffix(linesB[i], "\r")
		if la == lb {
			continue
		}
		if ka, va, okA := strings.Cut(la, ":"); okA {
			if kb, vb, okB := strings.Cut(lb, ":"); okB && ka == kb {
				if isClockTimestampDiff(strings.TrimSpace(ka), strings.TrimSpace(va), tA, strings.TrimSpace(vb), tB) {
					continue
				}
			}
		}
		if !lineTokensEqualApartFromTimes(la, tA, lb, tB) {
			return false
		}
	}
	return true
}

func lineTokensEqualApartFromTimes(a string, tA time.Time, b string, tB time.Time) bool {
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		if isTextDelimiter(a[ia]) || isTextDelimiter(b[ib]) {
			if a[ia] != b[ib] {
				return false
			}
			ia++
			ib++
			continue
		}
		sa, sb := ia, ib
		for ia < len(a) && !isTextDelimiter(a[ia]) {
			ia++
		}
		for ib < len(b) && !isTextDelimiter(b[ib]) {
			ib++
		}
		tokA, tokB := a[sa:ia], b[sb:ib]
		if tokA == tokB {
			continue
		}
		if isClockTimestampDiff("", tokA, tA, tokB, tB) {
			continue
		}
		// Check two-token SQL datetime "YYYY-MM-DD HH:MM:SS..." separated by a single space.
		if ia < len(a) && ib < len(b) && a[ia] == ' ' && b[ib] == ' ' {
			ia2, ib2 := ia+1, ib+1
			for ia2 < len(a) && !isTextDelimiter(a[ia2]) {
				ia2++
			}
			for ib2 < len(b) && !isTextDelimiter(b[ib2]) {
				ib2++
			}
			if isClockTimestampDiff("", a[sa:ia2], tA, b[sb:ib2], tB) {
				ia, ib = ia2, ib2
				continue
			}
		}
		return false
	}
	return ia == len(a) && ib == len(b)
}

func mocksAnswerEqualApartFromTimes(a, b *models.Mock) bool {
	kind := OutsideAnswerKindForMock(a)
	if kind != OutsideAnswerKindForMock(b) {
		kind = ""
	}
	return mocksAnswerEqualApartFromTimesForKind(kind, a, b)
}

// isReceiptOnlyWriteMock reports whether mk's recorded write response carries
// ONLY a server acknowledgement/receipt (no application data such as an ID,
// counter, sequential path, or payload). Fails closed (returns false) on
// spilled responses, faults, non-2xx statuses, unknown binary payloads, or any
// non-receipt field.
func isReceiptOnlyWriteMock(mk *models.Mock) bool {
	if mk == nil || mk.HasSpilledResponse() || mk.Spec.Fault != nil {
		return false
	}
	at := models.PlaceOf(mk)
	kind := OutsideAnswerKindForMock(mk)
	if mk.Spec.HTTPResp != nil {
		resp := mk.Spec.HTTPResp
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return false
		}
		return isReceiptOnlyTextBody(kind, []byte(resp.Body), at)
	}
	if mk.Spec.HTTP2Resp != nil {
		resp := mk.Spec.HTTP2Resp
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return false
		}
		return isReceiptOnlyTextBody(kind, []byte(resp.Body), at)
	}
	if mk.Spec.GRPCResp != nil {
		resp := mk.Spec.GRPCResp
		if st := strings.TrimSpace(resp.Headers.PseudoHeaders["grpc-status"]); st != "" && st != "0" {
			return false
		}
		if st := strings.TrimSpace(resp.Headers.OrdinaryHeaders["grpc-status"]); st != "" && st != "0" {
			return false
		}
		return isReceiptOnlyTextBody(kind, []byte(resp.Body.DecodedData), at)
	}
	if len(mk.Spec.MySQLResponses) == 1 {
		switch pkt := mk.Spec.MySQLResponses[0].Message.(type) {
		case *mysql.OKPacket:
			return pkt != nil && pkt.LastInsertID == 0
		case mysql.OKPacket:
			return pkt.LastInsertID == 0
		}
		return false
	}
	if mk.Spec.PostgresV3 != nil && mk.Spec.PostgresV3.Query != nil && mk.Spec.PostgresV3.Query.Response != nil {
		resp := mk.Spec.PostgresV3.Query.Response
		return resp.CommandComplete != "" && resp.Error == nil && resp.CopyOut == nil &&
			len(resp.RowDescription) == 0 && len(resp.Rows) == 0
	}
	if len(mk.Spec.MongoResponses) == 1 {
		if opMsg, ok := mongoOpMessageValue(mk.Spec.MongoResponses[0].Message); ok && len(opMsg.Sections) == 1 {
			return isMongoReceiptOnlySection(opMsg.Sections[0], at)
		}
		return false
	}
	if len(mk.Spec.GenericResponses) == 1 && len(mk.Spec.GenericResponses[0].Message) == 1 {
		msg := mk.Spec.GenericResponses[0].Message[0]
		if msg.Type == models.String {
			switch kind {
			case OutsideAnswerKindRedis:
				return msg.Data == "+OK\r\n"
			case OutsideAnswerKindMemcached:
				return msg.Data == "STORED\r\n" || msg.Data == "DELETED\r\n" || msg.Data == "TOUCHED\r\n"
			}
		}
	}
	return false
}

func isMongoReceiptOnlySection(sec string, at time.Time) bool {
	i := strings.Index(sec, "{")
	j := strings.LastIndex(sec, "}")
	if i < 0 || j <= i {
		return false
	}
	inner := sec[i : j+1]
	// Unwrap "{ SectionSingle msg: { ... } }" wrapper if present.
	if strings.Contains(inner, "SectionSingle msg:") {
		if k := strings.Index(inner, "SectionSingle msg:"); k >= 0 {
			sub := strings.TrimSpace(inner[k+len("SectionSingle msg:"):])
			sub = strings.TrimSuffix(strings.TrimSpace(sub), "}")
			inner = strings.TrimSpace(sub)
		}
	}
	if len(inner) == 0 || len(inner) > maxAnswerCompareBytes || inner[0] != '{' {
		return false
	}
	jv, ok := decodeJSONNumberValue([]byte(inner))
	if !ok {
		return false
	}
	obj, ok := jv.(map[string]any)
	if !ok || len(obj) == 0 {
		return false
	}
	if hasPayloadReceiptFields(OutsideAnswerKindMongo) {
		if stripped, okMap := stripServerReceiptFields(OutsideAnswerKindMongo, obj).(map[string]any); okMap {
			obj = stripped
		}
	}
	hasAck := false
	for k, val := range obj {
		lk := strings.ToLower(strings.TrimSpace(k))
		switch lk {
		case "ok", "acknowledged":
			hasAck = true
		case "n", "nmodified", "updatedexisting":
			// Plain row-count / modified flag receipt fields.
		default:
			if !jsonValueCarriesOnlyReceipt(val, at, 1) {
				return false
			}
		}
	}
	return hasAck
}

func isReceiptOnlyTextBody(kind OutsideAnswerKind, body []byte, at time.Time) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return true
	}
	if len(trimmed) > maxAnswerCompareBytes || !utf8.Valid(trimmed) || hasBinaryControlByte(trimmed) {
		return false
	}
	s := string(trimmed)
	lower := strings.ToLower(s)
	switch lower {
	case "ok", "accepted", "created", "true", "{}", "null":
		return true
	}
	if strings.HasPrefix(lower, "ok ") {
		rest := strings.TrimSpace(s[3:])
		if rest != "" && isReceiptTimestampString(rest, at) {
			return true
		}
	}
	if trimmed[0] == '{' {
		if jv, ok := decodeJSONNumberValue(trimmed); ok {
			if hasPayloadReceiptFields(kind) {
				jv = stripServerReceiptFields(kind, jv)
			}
			return jsonValueCarriesOnlyReceipt(jv, at, 0)
		}
	}
	if kind == OutsideAnswerKindSQS && trimmed[0] == '<' {
		stripped := stripXMLReceiptElements(kind, s)
		if strings.Contains(stripped, "<SendMessageResponse") || strings.Contains(stripped, "<DeleteMessageResponse") {
			return !strings.Contains(stripped, "<Error")
		}
	}
	return false
}

func jsonValueCarriesOnlyReceipt(v any, at time.Time, depth int) bool {
	if depth > 8 {
		return false
	}
	switch tv := v.(type) {
	case map[string]any:
		for k, val := range tv {
			lk := strings.ToLower(strings.TrimSpace(k))
			if isOutsideUserDataContainerKey(lk) {
				return false
			}
			switch sv := val.(type) {
			case string:
				lsv := strings.ToLower(strings.TrimSpace(sv))
				if lsv == "" || lsv == "ok" || lsv == "accepted" || lsv == "created" || lsv == "success" {
					if lk == "status" || lk == "ok" || lk == "result" || lk == "state" || lk == "message" {
						continue
					}
				}
				if isReceiptTimestampString(sv, at) {
					continue
				}
				return false
			case bool:
				if lk == "ok" || lk == "success" || lk == "accepted" {
					continue
				}
				return false
			case map[string]any:
				if !jsonValueCarriesOnlyReceipt(sv, at, depth+1) {
					return false
				}
			default:
				return false
			}
		}
		return true
	default:
		return false
	}
}

func isReceiptTimestampString(s string, at time.Time) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	if isExplicitFormattedTimestamp(s) {
		return true
	}
	if !at.IsZero() && isClockTimestampDiff("", s, at, at.UTC().Format(time.RFC3339Nano), at) {
		return true
	}
	return false
}

func mocksAnswerEqualApartFromTimesForKind(kind OutsideAnswerKind, a, b *models.Mock) bool {
	if a == nil || b == nil {
		return a == b
	}
	// Disk-spilled responses elide inline payload fields; fail safe as
	// carrying data rather than comparing empty inline fields as equal.
	if a.HasSpilledResponse() || b.HasSpilledResponse() {
		return false
	}
	// Compare injected Fault specs ignoring the human-readable Observed text
	// so identical connection-reset/timeout endpoints stay equal while
	// differing faults count as data.
	if a.Spec.Fault != nil || b.Spec.Fault != nil {
		if !faultEqualApartFromObserved(a.Spec.Fault, b.Spec.Fault) {
			return false
		}
	}
	tA, tB := models.PlaceOf(a), models.PlaceOf(b)
	normKind := normalizeOutsideAnswerKind(kind)

	// HTTP/1.1 (including SQS over HTTP when AnswerKind == OutsideAnswerKindSQS)
	if a.Spec.HTTPResp != nil || b.Spec.HTTPResp != nil {
		hk := normKind
		if hk == "" {
			hk = OutsideAnswerKindHTTP
		}
		writeReceipts := httpMethodAllowsWriteReceipts(a.Spec.HTTPReq, b.Spec.HTTPReq)
		return httpRespEqualApartFromTimes(hk, writeReceipts, a.Spec.HTTPResp, tA, b.Spec.HTTPResp, tB)
	}
	// HTTP/2
	if a.Spec.HTTP2Resp != nil || b.Spec.HTTP2Resp != nil {
		hk := normKind
		if hk == "" {
			hk = OutsideAnswerKindHTTP2
		}
		writeReceipts := http2MethodAllowsWriteReceipts(a.Spec.HTTP2Req, b.Spec.HTTP2Req)
		return http2RespEqualApartFromTimes(hk, writeReceipts, a.Spec.HTTP2Resp, tA, b.Spec.HTTP2Resp, tB)
	}
	// gRPC
	if a.Spec.GRPCResp != nil || b.Spec.GRPCResp != nil {
		hk := normKind
		if hk == "" {
			hk = OutsideAnswerKindGRPC
		}
		return grpcRespEqualApartFromTimes(hk, a.Spec.GRPCResp, tA, b.Spec.GRPCResp, tB)
	}
	// Generic / Redis / Kafka / Pulsar / Aerospike / Memcached / Couchbase / ZooKeeper
	if len(a.Spec.GenericResponses) > 0 || len(b.Spec.GenericResponses) > 0 {
		return genericRespEqualApartFromTimes(normKind, a.Spec.GenericResponses, tA, b.Spec.GenericResponses, tB)
	}
	// PostgresV3 (compare Response only, ignoring request-side InvocationID/BindValues).
	if a.Spec.PostgresV3 != nil || b.Spec.PostgresV3 != nil {
		return postgresV3EqualApartFromTimes(a.Spec.PostgresV3, tA, b.Spec.PostgresV3, tB)
	}
	// MongoDB (compare Message only, ignoring wire Header IDs, ReadDelay, and
	// replica-set volatile metadata keys from the canonical receipt table).
	if len(a.Spec.MongoResponses) > 0 || len(b.Spec.MongoResponses) > 0 {
		return mongoRespEqualApartFromTimes(a.Spec.MongoResponses, tA, b.Spec.MongoResponses, tB)
	}
	// Structured fallback for MySQL, PostgresV2, DNS.
	ba, errA := marshalRemainingMockAnswer(a)
	bb, errB := marshalRemainingMockAnswer(b)
	if errA != nil || errB != nil {
		return false
	}
	return AnswersEqualApartFromTimesForKind(normKind, ba, tA, bb, tB)
}

func faultEqualApartFromObserved(a, b *models.Fault) bool {
	if a == nil || b == nil {
		return a == b
	}
	ca, cb := *a, *b
	ca.Observed = ""
	cb.Observed = ""
	return ca == cb
}

func stripMongoVolatileKeys(v any) any {
	return stripServerReceiptFields(OutsideAnswerKindMongo, v)
}

func unwrapMongoSectionEnvelope(sec string) (string, []byte, bool) {
	s := strings.TrimSpace(sec)
	if len(s) >= 2 && s[0] == '{' && s[len(s)-1] == '}' {
		inner := strings.TrimSpace(s[1 : len(s)-1])
		for _, prefix := range []string{"SectionSingle msg:", `"SectionSingle msg":`} {
			if strings.HasPrefix(inner, prefix) {
				body := strings.TrimSpace(inner[len(prefix):])
				return "SectionSingle msg", []byte(body), true
			}
		}
	}
	return "", []byte(s), false
}

func mongoSectionEqualApartFromTimes(a string, tA time.Time, b string, tB time.Time) bool {
	if a == b {
		return true
	}
	pa, ba, okA := unwrapMongoSectionEnvelope(a)
	pb, bb, okB := unwrapMongoSectionEnvelope(b)
	if okA != okB || pa != pb {
		return false
	}
	if ja, okJA := decodeJSONNumberValue(ba); okJA {
		if jb, okJB := decodeJSONNumberValue(bb); okJB {
			return jsonValuesEqualApartFromTimes("", stripMongoVolatileKeys(ja), tA, stripMongoVolatileKeys(jb), tB)
		}
	}
	return AnswersEqualApartFromTimes(ba, tA, bb, tB)
}

func mongoOpMessageValue(m any) (models.MongoOpMessage, bool) {
	switch v := m.(type) {
	case *models.MongoOpMessage:
		if v == nil {
			return models.MongoOpMessage{}, false
		}
		return *v, true
	case models.MongoOpMessage:
		return v, true
	default:
		return models.MongoOpMessage{}, false
	}
}

func mongoOpReplyValue(m any) (models.MongoOpReply, bool) {
	switch v := m.(type) {
	case *models.MongoOpReply:
		if v == nil {
			return models.MongoOpReply{}, false
		}
		return *v, true
	case models.MongoOpReply:
		return v, true
	default:
		return models.MongoOpReply{}, false
	}
}

func mongoRespEqualApartFromTimes(a []models.MongoResponse, tA time.Time, b []models.MongoResponse, tB time.Time) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if ma, okA := mongoOpMessageValue(a[i].Message); okA {
			mb, okB := mongoOpMessageValue(b[i].Message)
			if !okB || ma.FlagBits != mb.FlagBits || len(ma.Sections) != len(mb.Sections) {
				return false
			}
			for j := range ma.Sections {
				if !mongoSectionEqualApartFromTimes(ma.Sections[j], tA, mb.Sections[j], tB) {
					return false
				}
			}
			continue
		}
		if ra, okA := mongoOpReplyValue(a[i].Message); okA {
			rb, okB := mongoOpReplyValue(b[i].Message)
			if !okB || ra.ResponseFlags != rb.ResponseFlags || ra.CursorID != rb.CursorID ||
				ra.StartingFrom != rb.StartingFrom || ra.NumberReturned != rb.NumberReturned ||
				len(ra.Documents) != len(rb.Documents) {
				return false
			}
			for j := range ra.Documents {
				if !mongoSectionEqualApartFromTimes(ra.Documents[j], tA, rb.Documents[j], tB) {
					return false
				}
			}
			continue
		}
		ba, errA := json.Marshal(a[i].Message)
		bb, errB := json.Marshal(b[i].Message)
		if errA != nil || errB != nil {
			return false
		}
		if ja, okJA := decodeJSONNumberValue(ba); okJA {
			if jb, okJB := decodeJSONNumberValue(bb); okJB {
				if !jsonValuesEqualApartFromTimes("", stripMongoVolatileKeys(ja), tA, stripMongoVolatileKeys(jb), tB) {
					return false
				}
				continue
			}
		}
		if !AnswersEqualApartFromTimes(ba, tA, bb, tB) {
			return false
		}
	}
	return true
}

func postgresV3EqualApartFromTimes(a *models.PostgresV3Spec, tA time.Time, b *models.PostgresV3Spec, tB time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Type != b.Type {
		return false
	}
	if a.Query != nil || b.Query != nil {
		if a.Query == nil || b.Query == nil {
			return false
		}
		return postgresV3RespEqualApartFromTimes(a.Query.Response, tA, b.Query.Response, tB)
	}
	ba, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return AnswersEqualApartFromTimes(ba, tA, bb, tB)
}

func postgresV3RespEqualApartFromTimes(a *models.PostgresV3Response, tA time.Time, b *models.PostgresV3Response, tB time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.CommandComplete != b.CommandComplete {
		return false
	}
	if (a.Error == nil) != (b.Error == nil) {
		return false
	}
	if a.Error != nil {
		ea, errA := json.Marshal(a.Error)
		eb, errB := json.Marshal(b.Error)
		if errA != nil || errB != nil || !AnswersEqualApartFromTimes(ea, tA, eb, tB) {
			return false
		}
	}
	if (a.CopyOut == nil) != (b.CopyOut == nil) || (a.CopyIn == nil) != (b.CopyIn == nil) {
		return false
	}
	if a.CopyOut != nil {
		ca, errA := json.Marshal(a.CopyOut)
		cb, errB := json.Marshal(b.CopyOut)
		if errA != nil || errB != nil || !AnswersEqualApartFromTimes(ca, tA, cb, tB) {
			return false
		}
	}
	if len(a.RowDescription) != len(b.RowDescription) {
		return false
	}
	for i := range a.RowDescription {
		if a.RowDescription[i].Name != b.RowDescription[i].Name || a.RowDescription[i].TypeOID != b.RowDescription[i].TypeOID {
			return false
		}
	}
	if len(a.Rows) != len(b.Rows) {
		return false
	}
	for r := range a.Rows {
		if len(a.Rows[r]) != len(b.Rows[r]) {
			return false
		}
		for c := range a.Rows[r] {
			colName := ""
			if c < len(a.RowDescription) {
				colName = a.RowDescription[c].Name
			}
			if !typedValuesEqualApartFromTimesForKind(OutsideAnswerKindPostgres, colName, a.Rows[r][c].Value, tA, b.Rows[r][c].Value, tB) {
				return false
			}
		}
	}
	return true
}

func isReadOnlyHTTPMethod(method string) bool {
	m := strings.ToUpper(strings.TrimSpace(method))
	return m == "GET" || m == "HEAD" || m == "OPTIONS"
}

func httpMethodAllowsWriteReceipts(a, b *models.HTTPReq) bool {
	if a == nil || b == nil {
		return false
	}
	ma := strings.TrimSpace(string(a.Method))
	mb := strings.TrimSpace(string(b.Method))
	if ma == "" || mb == "" {
		return false
	}
	return !isReadOnlyHTTPMethod(ma) && !isReadOnlyHTTPMethod(mb)
}

func http2MethodAllowsWriteReceipts(a, b *models.HTTP2Req) bool {
	if a == nil || b == nil {
		return false
	}
	ma := strings.TrimSpace(string(a.Method))
	mb := strings.TrimSpace(string(b.Method))
	if ma == "" || mb == "" {
		return false
	}
	return !isReadOnlyHTTPMethod(ma) && !isReadOnlyHTTPMethod(mb)
}

func httpHeadersEqualApartFromTimes(includeWriteReceipts bool, a map[string]string, tA time.Time, b map[string]string, tB time.Time) bool {
	norm := func(m map[string]string) map[string]string {
		out := make(map[string]string, len(m))
		for k, v := range m {
			lk := strings.ToLower(strings.TrimSpace(k))
			if isOutsideReceiptResponseHeader(lk, includeWriteReceipts) {
				continue
			}
			out[lk] = strings.TrimSpace(v)
		}
		return out
	}
	na, nb := norm(a), norm(b)
	if len(na) != len(nb) {
		return false
	}
	for k, va := range na {
		vb, ok := nb[k]
		if !ok {
			return false
		}
		if !stringValuesEqualApartFromTimes(k, va, tA, vb, tB) {
			return false
		}
	}
	return true
}

func httpRespEqualApartFromTimes(kind OutsideAnswerKind, includeWriteReceipts bool, a *models.HTTPResp, tA time.Time, b *models.HTTPResp, tB time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.StatusCode != b.StatusCode {
		return false
	}
	// Unread >1 MiB bodies cannot be proven equal apart from times.
	if a.BodySkipped || b.BodySkipped {
		return false
	}
	if !httpHeadersEqualApartFromTimes(includeWriteReceipts, a.Header, tA, b.Header, tB) {
		return false
	}
	bodyA := []byte(a.Body)
	if len(a.BodyRaw) > 0 {
		bodyA = a.BodyRaw
	}
	bodyB := []byte(b.Body)
	if len(b.BodyRaw) > 0 {
		bodyB = b.BodyRaw
	}
	return AnswersEqualApartFromTimesForKind(kind, bodyA, tA, bodyB, tB)
}

func http2RespEqualApartFromTimes(kind OutsideAnswerKind, includeWriteReceipts bool, a *models.HTTP2Resp, tA time.Time, b *models.HTTP2Resp, tB time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.StatusCode != b.StatusCode {
		return false
	}
	if !httpHeadersEqualApartFromTimes(includeWriteReceipts, a.Headers, tA, b.Headers, tB) {
		return false
	}
	if !httpHeadersEqualApartFromTimes(includeWriteReceipts, a.Trailers, tA, b.Trailers, tB) {
		return false
	}
	return AnswersEqualApartFromTimesForKind(kind, []byte(a.Body), tA, []byte(b.Body), tB)
}

func grpcRespEqualApartFromTimes(kind OutsideAnswerKind, a *models.GrpcResp, tA time.Time, b *models.GrpcResp, tB time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.NoMessages != b.NoMessages {
		return false
	}
	if !httpHeadersEqualApartFromTimes(true, a.Headers.PseudoHeaders, tA, b.Headers.PseudoHeaders, tB) {
		return false
	}
	if !httpHeadersEqualApartFromTimes(true, a.Headers.OrdinaryHeaders, tA, b.Headers.OrdinaryHeaders, tB) {
		return false
	}
	ta, tb := a.TrailersAsRead(), b.TrailersAsRead()
	if !httpHeadersEqualApartFromTimes(true, ta.PseudoHeaders, tA, tb.PseudoHeaders, tB) {
		return false
	}
	if !httpHeadersEqualApartFromTimes(true, ta.OrdinaryHeaders, tA, tb.OrdinaryHeaders, tB) {
		return false
	}
	if a.Body.CompressionFlag != b.Body.CompressionFlag {
		return false
	}
	if !AnswersEqualApartFromTimesForKind(kind, []byte(a.Body.DecodedData), tA, []byte(b.Body.DecodedData), tB) {
		return false
	}
	if len(a.AdditionalMessages) != len(b.AdditionalMessages) {
		return false
	}
	for i := range a.AdditionalMessages {
		ma, mb := a.AdditionalMessages[i], b.AdditionalMessages[i]
		if ma.CompressionFlag != mb.CompressionFlag {
			return false
		}
		if !AnswersEqualApartFromTimesForKind(kind, []byte(ma.DecodedData), tA, []byte(mb.DecodedData), tB) {
			return false
		}
	}
	return true
}

func decodePayloadBytes(m models.OutputBinary) []byte {
	if strings.EqualFold(m.Type, "binary") {
		if dec, err := base64.StdEncoding.DecodeString(m.Data); err == nil {
			return dec
		}
	}
	return []byte(m.Data)
}

func genericRespEqualApartFromTimes(kind OutsideAnswerKind, a []models.Payload, tA time.Time, b []models.Payload, tB time.Time) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if len(a[i].Message) != len(b[i].Message) {
			return false
		}
		for j := range a[i].Message {
			if !AnswersEqualApartFromTimesForKind(kind, decodePayloadBytes(a[i].Message[j]), tA, decodePayloadBytes(b[i].Message[j]), tB) {
				return false
			}
		}
	}
	return true
}

type remainingMockAnswer struct {
	MySQL      any `json:"mysql,omitempty"`
	PostgresV2 any `json:"pgv2,omitempty"`
	DNS        any `json:"dns,omitempty"`
}

func marshalRemainingMockAnswer(m *models.Mock) ([]byte, error) {
	w := remainingMockAnswer{}
	if len(m.Spec.MySQLResponses) > 0 {
		w.MySQL = m.Spec.MySQLResponses
	}
	if len(m.Spec.PostgresResponsesV2) > 0 {
		w.PostgresV2 = m.Spec.PostgresResponsesV2
	}
	if m.Spec.DNSResp != nil {
		w.DNS = m.Spec.DNSResp
	}
	return json.Marshal(w)
}

func (c *OutsidePauseCollector[T]) singleAnswerIsReceiptOnly() bool {
	if !c.hasFirstAns || c.firstMock == nil || c.totalCount != 1 {
		return false
	}
	kind := c.resolveAnswerKind(c.firstMock, c.firstMock)
	if c.req.AnswerFields != nil {
		if !c.hasFirstFields {
			c.hasFirstFields = true
			c.firstAnsFields = c.req.AnswerFields(c.firstCand)
		}
		return isSingleAnswerFieldsReceiptOnly(kind, c.firstAnsFields)
	}
	if c.req.AnswerBytes != nil {
		if !c.hasFirstBytes {
			c.hasFirstBytes = true
			c.firstAnsByte = c.req.AnswerBytes(c.firstCand)
		}
		return IsSingleAnswerBytesReceiptOnly(kind, c.firstAnsByte)
	}
	return isSingleMockAnswerReceiptOnly(kind, c.firstMock)
}

func isZeroNumeric(v any) bool {
	switch tv := v.(type) {
	case nil:
		return true
	case int:
		return tv == 0
	case int8:
		return tv == 0
	case int16:
		return tv == 0
	case int32:
		return tv == 0
	case int64:
		return tv == 0
	case uint:
		return tv == 0
	case uint8:
		return tv == 0
	case uint16:
		return tv == 0
	case uint32:
		return tv == 0
	case uint64:
		return tv == 0
	case float32:
		return tv == 0
	case float64:
		return tv == 0
	case json.Number:
		if n, err := tv.Int64(); err == nil {
			return n == 0
		}
		if f, err := tv.Float64(); err == nil {
			return f == 0
		}
		return false
	default:
		return false
	}
}

func isEmptyValue(v any) bool {
	switch tv := v.(type) {
	case nil:
		return true
	case string:
		return tv == ""
	case []byte:
		return len(tv) == 0
	case []any:
		return len(tv) == 0
	case map[string]any:
		return len(tv) == 0
	default:
		rv := reflect.ValueOf(v)
		switch rv.Kind() {
		case reflect.Slice, reflect.Map, reflect.Array:
			return rv.Len() == 0
		}
		return false
	}
}

func valueAsBytes(v any) ([]byte, bool) {
	switch tv := v.(type) {
	case nil:
		return nil, true
	case []byte:
		return tv, true
	case string:
		return []byte(tv), true
	default:
		return nil, false
	}
}

func isMemcachedTextStatusReceipt(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	if bytes.IndexByte(b, '\n') >= 0 {
		trimmed := bytes.TrimRight(b, "\r\n")
		if bytes.ContainsAny(trimmed, "\r\n") {
			return false
		}
		b = trimmed
	}
	s := strings.TrimSpace(string(b))
	switch s {
	case "STORED", "DELETED", "TOUCHED", "OK", "END", "HD":
		return true
	}
	return false
}

func isSingleAnswerFieldsReceiptOnly(kind OutsideAnswerKind, fields map[string]any) bool {
	if fields == nil {
		return false
	}
	if len(fields) == 0 {
		return true
	}
	nk := normalizeOutsideAnswerKind(kind)
	switch nk {
	case OutsideAnswerKindCouchbase, OutsideAnswerKindMemcached:
		for k, v := range fields {
			lk := strings.ToLower(strings.TrimSpace(k))
			switch lk {
			case "magic", "opcode", "datatype":
				continue
			case "status":
				if !isZeroNumeric(v) {
					return false
				}
			case "key", "extras":
				if !isEmptyValue(v) {
					return false
				}
			case "body":
				b, ok := valueAsBytes(v)
				if !ok {
					return false
				}
				if len(b) > 0 {
					if nk != OutsideAnswerKindMemcached || !isMemcachedTextStatusReceipt(b) {
						return false
					}
				}
			case "raw", "tail", "framing_extras":
				if !isEmptyValue(v) {
					return false
				}
			default:
				if IsOutsideServerReceiptField(nk, lk) {
					continue
				}
				if !isEmptyValue(v) {
					return false
				}
			}
		}
		return true
	case OutsideAnswerKindKafka:
		if nr, ok := fields["no_response"].(bool); ok && nr && len(fields) == 1 {
			return true
		}
		sawSignal := false
		if !kafkaSingleValueReceiptOnly(fields, &sawSignal) {
			return false
		}
		return sawSignal
	case OutsideAnswerKindPulsar:
		if nr, ok := fields["no_response"].(bool); ok && nr && len(fields) == 1 {
			return true
		}
		if _, hasPayload := fields["payload"]; hasPayload {
			return false
		}
		if cmdTypeRaw, hasCmd := fields["command_type"]; hasCmd {
			cmdType, ok := cmdTypeRaw.(string)
			if !ok {
				return false
			}
			switch cmdType {
			case "SEND_RECEIPT", "SUCCESS", "PONG", "ACK_RESPONSE":
			default:
				return false
			}
			if cmdVal, okC := fields["command"]; okC && cmdVal != nil {
				if !pulsarSingleCommandReceiptOnly(cmdVal) {
					return false
				}
			}
			return true
		}
		sawReceipt := false
		for k, v := range fields {
			lk := strings.ToLower(strings.TrimSpace(k))
			if IsOutsideServerReceiptField(OutsideAnswerKindPulsar, lk) {
				sawReceipt = true
				continue
			}
			if lk == "error" || lk == "error_code" || lk == "status" {
				if !isZeroNumeric(v) && !isEmptyValue(v) {
					return false
				}
				continue
			}
			if !isEmptyValue(v) {
				return false
			}
		}
		return sawReceipt
	default:
		sawSignal := false
		for k, v := range fields {
			lk := strings.ToLower(strings.TrimSpace(k))
			if IsOutsideServerReceiptField(nk, lk) {
				sawSignal = true
				continue
			}
			switch lk {
			case "err", "error", "error_code", "result_code", "status":
				if !isZeroNumeric(v) && !isEmptyValue(v) {
					return false
				}
				sawSignal = true
			case "stat":
				m, ok := v.(map[string]any)
				if !ok {
					return false
				}
				for sk, sv := range m {
					if IsOutsideServerReceiptField(nk, sk) {
						sawSignal = true
						continue
					}
					if !isEmptyValue(sv) {
						return false
					}
				}
			default:
				if !isEmptyValue(v) {
					return false
				}
			}
		}
		return sawSignal
	}
}

func kafkaSingleValueReceiptOnly(v any, sawSignal *bool) bool {
	switch tv := v.(type) {
	case map[string]any:
		for k, val := range tv {
			lk := strings.ToLower(strings.TrimSpace(k))
			switch lk {
			case "no_response":
				if b, ok := val.(bool); ok && b {
					*sawSignal = true
					continue
				}
				return false
			case "error_code", "errorcode":
				if !isZeroNumeric(val) {
					return false
				}
				*sawSignal = true
			case "error_message", "errormessage":
				if !isEmptyValue(val) {
					return false
				}
			case "record_errors", "recorderrors":
				if !isEmptyValue(val) {
					return false
				}
			case "response", "responses", "topics", "partitions":
				if !kafkaSingleValueReceiptOnly(val, sawSignal) {
					return false
				}
			case "name", "topic", "index", "partition", "partition_index", "partitionindex":
				continue
			default:
				if IsOutsideServerReceiptField(OutsideAnswerKindKafka, lk) {
					*sawSignal = true
					continue
				}
				if !isEmptyValue(val) {
					return false
				}
			}
		}
		return true
	case []any:
		for _, elem := range tv {
			if !kafkaSingleValueReceiptOnly(elem, sawSignal) {
				return false
			}
		}
		return true
	default:
		return isEmptyValue(v)
	}
}

func pulsarSingleCommandReceiptOnly(v any) bool {
	switch tv := v.(type) {
	case map[string]any:
		for k, val := range tv {
			lk := strings.ToLower(strings.TrimSpace(k))
			switch lk {
			case "error", "error_code", "message":
				if !isZeroNumeric(val) && !isEmptyValue(val) {
					return false
				}
			case "producer_id", "producerid", "consumer_id", "consumerid",
				"highest_sequence_id", "highestsequenceid", "partition", "batch_index", "batchindex",
				"txnid_least_bits", "txnid_most_bits":
				continue
			case "message_id", "messageid":
				if m, ok := val.(map[string]any); ok {
					if !pulsarSingleCommandReceiptOnly(m) {
						return false
					}
				}
			default:
				if IsOutsideServerReceiptField(OutsideAnswerKindPulsar, lk) {
					continue
				}
				if !isEmptyValue(val) {
					return false
				}
			}
		}
		return true
	default:
		return isEmptyValue(v)
	}
}

// IsSingleAnswerBytesReceiptOnly reports whether canonical single-recording
// answer bytes represent a pure status-only server receipt (no application
// data). Unknown formats fail safe and return false.
func IsSingleAnswerBytesReceiptOnly(kind OutsideAnswerKind, ans []byte) bool {
	if len(ans) == 0 {
		return true
	}
	if len(ans) >= 8 && ans[0] == 0x04 {
		return tdsAnswerIsReceiptOnly(ans)
	}
	// MQTT PUBACK / PUBREC / PUBREL / PUBCOMP (4-byte or properties ack).
	if len(ans) >= 4 && int(ans[1]) == len(ans)-2 && ans[1] >= 2 {
		switch ans[0] {
		case 0x40, 0x50, 0x62, 0x70:
			return true
		}
	}
	// AMQP 0-9-1 Basic.Ack / Tx.Commit-Ok / Confirm.Select-Ok frames.
	if amqpFramesAreReceiptOnly(ans) {
		return true
	}
	// CQL v3..v5 RESULT:VOID (opcode 0x08, body length 4, kind 1).
	if len(ans) == 13 && ans[0] >= 0x83 && ans[0] <= 0x85 && ans[4] == 0x08 &&
		binary.BigEndian.Uint32(ans[5:9]) == 4 && binary.BigEndian.Uint32(ans[9:13]) == 1 {
		return true
	}
	// Bolt PackStream SUCCESS {} with empty metadata map.
	if len(ans) == 7 && ans[0] == 0x00 && ans[1] == 0x03 && ans[2] == 0xb1 &&
		ans[3] == 0x70 && ans[4] == 0xa0 && ans[5] == 0x00 && ans[6] == 0x00 {
		return true
	}
	// STOMP RECEIPT frame with empty body.
	if bytes.HasPrefix(ans, []byte("RECEIPT\n")) || bytes.HasPrefix(ans, []byte("RECEIPT\r\n")) {
		if idx := bytes.Index(ans, []byte("\n\n")); idx >= 0 {
			rest := bytes.TrimRight(ans[idx+2:], "\x00\r\n")
			return len(rest) == 0
		}
		if idx := bytes.Index(ans, []byte("\r\n\r\n")); idx >= 0 {
			rest := bytes.TrimRight(ans[idx+4:], "\x00\r\n")
			return len(rest) == 0
		}
	}
	// Single-line plain ASCII/UTF-8 status-only acks (never carrying a value
	// or echoed request identifier).
	if utf8.Valid(ans) && len(ans) <= 64 {
		trimmed := bytes.TrimRight(ans, "\r\n")
		if !bytes.ContainsAny(trimmed, "\r\n") {
			switch strings.ToLower(strings.TrimSpace(string(trimmed))) {
			case "ok", "+ok", "stored", "deleted", "touched", "queued", "+queued",
				"accepted", "ack", "pong", "+pong", "end", "committed":
				return true
			}
		}
	}
	_ = kind
	return false
}

func amqpFramesAreReceiptOnly(b []byte) bool {
	if len(b) < 8 || (b[0] != 1 && b[0] != 8) {
		return false
	}
	off := 0
	sawReceipt := false
	for off < len(b) {
		if off+8 > len(b) {
			return false
		}
		ft := b[off]
		sz := int(binary.BigEndian.Uint32(b[off+3 : off+7]))
		if sz < 0 || off+7+sz+1 > len(b) || b[off+7+sz] != 0xce {
			return false
		}
		if ft == 8 && sz == 0 {
			off += 7 + sz + 1
			continue
		}
		if ft != 1 || sz < 4 {
			return false
		}
		classID := binary.BigEndian.Uint16(b[off+7 : off+9])
		methodID := binary.BigEndian.Uint16(b[off+9 : off+11])
		switch {
		case classID == 60 && methodID == 80: // Basic.Ack
			sawReceipt = true
		case classID == 85 && methodID == 11: // Confirm.Select-Ok
			sawReceipt = true
		case classID == 90 && (methodID == 11 || methodID == 21): // Tx.Select-Ok / Commit-Ok
			sawReceipt = true
		default:
			return false
		}
		off += 7 + sz + 1
	}
	return off == len(b) && sawReceipt
}

func tdsAnswerIsReceiptOnly(ans []byte) bool {
	if len(ans) < 8 || ans[0] != 0x04 {
		return false
	}
	var payload []byte
	off := 0
	for off < len(ans) {
		if off+8 > len(ans) || ans[off] != 0x04 {
			return false
		}
		pktLen := int(binary.BigEndian.Uint16(ans[off+2 : off+4]))
		if pktLen < 8 || off+pktLen > len(ans) {
			return false
		}
		payload = append(payload, ans[off+8:off+pktLen]...)
		off += pktLen
	}
	if off != len(ans) || len(payload) == 0 {
		return false
	}
	pos := 0
	sawDone := false
	for pos < len(payload) {
		tok := payload[pos]
		switch tok {
		case 0xe3, 0xab, 0xad, 0xe5, 0xed: // ENVCHANGE, INFO, LOGINACK, EED, SSPI
			if pos+3 > len(payload) {
				return false
			}
			tlen := int(binary.LittleEndian.Uint16(payload[pos+1 : pos+3]))
			if pos+3+tlen > len(payload) {
				return false
			}
			pos += 3 + tlen
		case 0x79: // RETURNSTATUS (4-byte int32)
			if pos+5 > len(payload) {
				return false
			}
			pos += 5
		case 0x81: // COLMETADATA
			if pos+3 > len(payload) {
				return false
			}
			colCnt := binary.LittleEndian.Uint16(payload[pos+1 : pos+3])
			if colCnt != 0xffff {
				return false
			}
			pos += 3
		case 0xac: // RETURNVALUE (only zeroed sp_prepare/sp_prepexec handle receipt)
			nextPos, okH := tdsSkipZeroedHandleReturnValue(payload, pos)
			if !okH {
				return false
			}
			pos = nextPos
		case 0xfd, 0xfe, 0xff: // DONE, DONEPROC, DONEINPROC
			if pos+3 > len(payload) {
				return false
			}
			status := binary.LittleEndian.Uint16(payload[pos+1 : pos+3])
			if status&0x0002 != 0 { // DONE_ERROR
				return false
			}
			if pos+13 <= len(payload) {
				pos += 13
			} else if pos+9 == len(payload) {
				pos += 9
			} else {
				return false
			}
			sawDone = true
		default:
			// ROW (0xD1), NBCROW (0xD2), ERROR (0xAA), or any unknown token
			// fails safe as carrying data.
			return false
		}
	}
	return pos == len(payload) && sawDone
}

func tdsSkipZeroedHandleReturnValue(body []byte, i int) (int, bool) {
	if i+12 > len(body) || body[i] != 0xac {
		return 0, false
	}
	hdrVal := int(binary.LittleEndian.Uint16(body[i+1 : i+3]))
	isTDS72 := hdrVal == 0
	isTDS71Len := hdrVal >= 10 && i+3+hdrVal <= len(body)
	if !isTDS72 && !isTDS71Len {
		return 0, false
	}
	nameLen := int(body[i+3])
	if nameLen > 32 {
		return 0, false
	}
	base := i + 4 + nameLen*2
	if base+1 >= len(body) || (body[base] != 0x01 && body[base] != 0x02) {
		return 0, false
	}
	metaLens := []int{5}
	if isTDS72 {
		metaLens = []int{7, 5}
	}
	for _, metaLen := range metaLens {
		tPos := base + metaLen
		if tPos >= len(body) {
			continue
		}
		var valStart, endPos int
		switch body[tPos] {
		case 0x38: // INT4TYPE
			if tPos+5 > len(body) {
				continue
			}
			valStart, endPos = tPos+1, tPos+5
		case 0x26: // INTNTYPE
			if tPos+7 > len(body) || body[tPos+1] != 0x04 || body[tPos+2] != 0x04 {
				continue
			}
			valStart, endPos = tPos+3, tPos+7
		default:
			continue
		}
		if isTDS71Len && !isTDS72 && endPos != i+3+hdrVal {
			continue
		}
		if body[valStart] == 0 && body[valStart+1] == 0 && body[valStart+2] == 0 && body[valStart+3] == 0 {
			return endPos, true
		}
	}
	return 0, false
}

func isSingleMockAnswerReceiptOnly(kind OutsideAnswerKind, m *models.Mock) bool {
	if m == nil {
		return false
	}
	if len(m.Spec.GenericResponses) > 0 {
		var raw bytes.Buffer
		for _, p := range m.Spec.GenericResponses {
			for _, msg := range p.Message {
				if msg.Data == "" {
					continue
				}
				raw.Write(decodePayloadBytes(msg))
			}
		}
		return IsSingleAnswerBytesReceiptOnly(kind, raw.Bytes())
	}
	return false
}
