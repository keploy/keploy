package replayer

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	mysqlUtils "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// MatchCommandForTest exports matchCommandWith to this package's external
// tests, which run it against the real mock manager. With fullScan every
// command scans the whole pool: the reference the first passes are checked
// against. The miss diagnostics come back as text.
func MatchCommandForTest(ctx context.Context, logger *zap.Logger, req mysql.Request, db integrations.MockMemDb, dctx *wire.DecodeContext, eng *mocknoise.Engine, fullScan bool) (*mysql.Response, bool, string, error) {
	resp, ok, miss, err := matchCommandWith(ctx, logger, req, db, dctx, eng, nil, matchOptions{fullScan: fullScan})
	missText := ""
	if miss != nil {
		missText = fmt.Sprintf("%+v", *miss)
	}
	return resp, ok, missText, err
}

// MatchExaminedForTest is MatchCommandForTest's match (no full scan) that
// also returns how many candidates the scan visited (matchOptions.examined).
func MatchExaminedForTest(ctx context.Context, logger *zap.Logger, req mysql.Request, db integrations.MockMemDb, dctx *wire.DecodeContext) (*mysql.Response, bool, int, error) {
	examined := 0
	resp, ok, _, err := matchCommandWith(ctx, logger, req, db, dctx, nil, nil, matchOptions{examined: &examined})
	return resp, ok, examined, err
}

// MatchForTest is the command phase's match of one command
// (matchCommand), as simulateCommandPhase runs it for each command it reads.
// The miss comes back as text.
func MatchForTest(ctx context.Context, logger *zap.Logger, req mysql.Request, db integrations.MockMemDb, dctx *wire.DecodeContext) (*mysql.Response, bool, string, error) {
	return MatchWithEngineForTest(ctx, logger, req, db, dctx, nil)
}

// MatchWithEngineForTest is MatchForTest with the schema-noise engine eng
// (StrictEngineForTest: strict enforcement).
func MatchWithEngineForTest(ctx context.Context, logger *zap.Logger, req mysql.Request, db integrations.MockMemDb, dctx *wire.DecodeContext, eng *mocknoise.Engine) (*mysql.Response, bool, string, error) {
	return MatchWithEngineAndUserNoiseForTest(ctx, logger, req, db, dctx, eng, nil)
}

// MatchWithEngineAndUserNoiseForTest is MatchWithEngineForTest with user
// request-body noise rules (as stripped of "body." by query.go:requestBodyNoise).
func MatchWithEngineAndUserNoiseForTest(ctx context.Context, logger *zap.Logger, req mysql.Request, db integrations.MockMemDb, dctx *wire.DecodeContext, eng *mocknoise.Engine, userNoise map[string][]string) (*mysql.Response, bool, string, error) {
	resp, ok, miss, err := matchCommand(ctx, logger, req, db, dctx, eng, userNoise)
	missText := ""
	if miss != nil {
		missText = fmt.Sprintf("%+v", *miss)
	}
	return resp, ok, missText, err
}

// MatchShownForTest is MatchForTest that also returns the live command as
// the miss's report shows it (mockMiss.liveCommand), "" with no miss.
func MatchShownForTest(ctx context.Context, logger *zap.Logger, req mysql.Request, db integrations.MockMemDb, dctx *wire.DecodeContext) (bool, string, string, error) {
	_, ok, miss, err := matchCommand(ctx, logger, req, db, dctx, nil, nil)
	if miss == nil {
		return ok, "", "", err
	}
	return ok, fmt.Sprintf("%+v", *miss), miss.liveCommand(req.Message, dctx), err
}

// MatchWithNoiseConfigForTest is MatchForTest with the user's noise
// configuration (test.globalNoise), its requestBody bucket read as the
// command phase reads it (requestBodyNoise).
func MatchWithNoiseConfigForTest(ctx context.Context, logger *zap.Logger, req mysql.Request, db integrations.MockMemDb, dctx *wire.DecodeContext, cfg map[string]map[string][]string) (*mysql.Response, bool, string, error) {
	resp, ok, miss, err := matchCommand(ctx, logger, req, db, dctx, nil, requestBodyNoise(cfg))
	missText := ""
	if miss != nil {
		missText = fmt.Sprintf("%+v", *miss)
	}
	return resp, ok, missText, err
}

// StrictEngineForTest is the schema-noise engine matchCommand runs with under
// strict enforcement.
func StrictEngineForTest() *mocknoise.Engine {
	return mocknoise.New(mysqlNoiseAdapter{}, false, true)
}

// SetMySQLNarrowProbeDisabledForTest toggles the app-start narrow param/literal
// sub-key probe so parity tests can compare probe-on vs probe-off directly.
func SetMySQLNarrowProbeDisabledForTest(disabled bool) func() {
	prev := mysqlNarrowProbeDisabled.Swap(disabled)
	return func() {
		mysqlNarrowProbeDisabled.Store(prev)
	}
}

// ExtractSQLLitColsForTest returns the literal column/unit hints extracted from
// sqlText by extractSQLValueFieldNames (used by Point 37 unit tests).
func ExtractSQLLitColsForTest(sqlText string) []string {
	return extractSQLValueFieldNames(sqlText).litCols
}

// MatchCommandExaminedForTest is MatchCommandForTest that also returns how
// many candidates the scan visited (matchOptions.examined).
func MatchCommandExaminedForTest(ctx context.Context, req mysql.Request, db integrations.MockMemDb, dctx *wire.DecodeContext, eng *mocknoise.Engine, fullScan bool) (*mysql.Response, bool, int, error) {
	examined := 0
	resp, ok, _, err := matchCommandWith(ctx, zap.NewNop(), req, db, dctx, eng, nil, matchOptions{fullScan: fullScan, examined: &examined})
	return resp, ok, examined, err
}

// MatchCommandWalkForTest is MatchCommandExaminedForTest with whole walking a
// COM_STMT_EXECUTE's candidates on past a definitive match no later candidate
// can outrank (matchOptions.wholeWalk), as the matcher did before it ended
// the walk there: the reference a row counts the ended walk against.
func MatchCommandWalkForTest(ctx context.Context, req mysql.Request, db integrations.MockMemDb, dctx *wire.DecodeContext, whole bool) (*mysql.Response, bool, int, error) {
	examined := 0
	resp, ok, _, err := matchCommandWith(ctx, zap.NewNop(), req, db, dctx, nil, nil, matchOptions{wholeWalk: whole, examined: &examined})
	return resp, ok, examined, err
}

// MatchCommandBodiesForTest is MatchCommandForTest that also returns how many
// live request bodies the command built (matchOptions.bodiesBuilt). With eager
// it builds the body before the scan, as the matcher did before it built the
// body on first read (matchOptions.eagerBody).
func MatchCommandBodiesForTest(ctx context.Context, logger *zap.Logger, req mysql.Request, db integrations.MockMemDb, dctx *wire.DecodeContext, eng *mocknoise.Engine, eager bool) (*mysql.Response, bool, string, int, error) {
	built := 0
	resp, ok, miss, err := matchCommandWith(ctx, logger, req, db, dctx, eng, nil, matchOptions{bodiesBuilt: &built, eagerBody: eager})
	missText := ""
	if miss != nil {
		missText = fmt.Sprintf("%+v", *miss)
	}
	return resp, ok, missText, built, err
}

// MatchCommandGateForTest is MatchCommandForTest that also returns how many
// candidates the strict gate compared with the live request
// (matchOptions.compared). With eager the gate decides on each fallback of a
// COM_STMT_EXECUTE as the walk meets it and walks on past a definitive match
// no later candidate can outrank, as the matcher did before it deferred the
// gate past the walk and ended the walk there (matchOptions.eagerGate,
// matchOptions.wholeWalk).
func MatchCommandGateForTest(ctx context.Context, logger *zap.Logger, req mysql.Request, db integrations.MockMemDb, dctx *wire.DecodeContext, eng *mocknoise.Engine, eager bool) (*mysql.Response, bool, string, int, error) {
	compared := 0
	resp, ok, miss, err := matchCommandWith(ctx, logger, req, db, dctx, eng, nil, matchOptions{compared: &compared, eagerGate: eager, wholeWalk: eager})
	missText := ""
	if miss != nil {
		missText = fmt.Sprintf("%+v", *miss)
	}
	return resp, ok, missText, compared, err
}

// MatchCommandDocsForTest is MatchCommandGateForTest that also returns how
// many live bodies the strict gate gave the engine to compare
// (matchOptions.docsMade), and how many times the engine validated or
// decoded them, summed (mocknoise.JSONBody.Reads).
func MatchCommandDocsForTest(ctx context.Context, logger *zap.Logger, req mysql.Request, db integrations.MockMemDb, dctx *wire.DecodeContext, eng *mocknoise.Engine, eager bool) (compared, docs, reads int, err error) {
	var made []*mocknoise.JSONBody
	_, _, _, err = matchCommandWith(ctx, logger, req, db, dctx, eng, nil, matchOptions{compared: &compared, docsMade: &made, eagerGate: eager, wholeWalk: eager})
	for _, d := range made {
		reads += d.Reads()
	}
	return compared, len(made), reads, err
}

// NoiseEngineForTest is the schema-noise engine matchCommand runs with, with
// detection (auto-replay learning request-body noise) and strict enforcement
// on or off.
func NoiseEngineForTest(detection, strict bool) *mocknoise.Engine {
	return mocknoise.New(mysqlNoiseAdapter{}, detection, strict)
}

// ConfigTagReadsForTest runs fn and returns how many times it read a mock's
// config tag (hasConfigTag), a map lookup on the mock's metadata.
func ConfigTagReadsForTest(fn func()) int {
	var n atomic.Int64
	h := func() { n.Add(1) }
	configTagReadHook.Store(&h)
	defer configTagReadHook.Store(nil)
	fn()
	return int(n.Load())
}

// CountStatementKeysForTest runs f and returns how many times a mock's
// statement keys (preparedIndex's, queryIndex's or executeIndex's) were
// computed meanwhile, by the store's indexes or by a walk, and how many keys
// of each kind they filed, by the key's first byte: P (a PREPARE), S (a
// PREPARE's entry), C (a CLOSE), Q (a COM_QUERY) or E (an EXECUTE). f must
// not run matches on other goroutines past its return.
func CountStatementKeysForTest(f func()) (int, map[string]int) {
	var (
		mu     sync.Mutex
		calls  int
		filed  = map[string]int{}
		counts = func(keys func(*models.Mock) []string) func(*models.Mock) []string {
			return func(m *models.Mock) []string {
				ks := keys(m)
				mu.Lock()
				calls++
				for _, k := range ks {
					filed[k[:1]]++
				}
				mu.Unlock()
				return ks
			}
		}
	)
	for _, ix := range []*integrations.MockIndex{preparedIndex, queryIndex, executeIndex, executeParamIndex} {
		keys := ix.Keys
		ix.Keys = counts(keys)
		defer func() { ix.Keys = keys }()
	}
	f()
	mu.Lock()
	defer mu.Unlock()
	return calls, filed
}

// OutsideCacheBuildsForTest returns the number of outside-pool index builds
// performed for db so tests can assert revision-keyed caching.
func OutsideCacheBuildsForTest(db integrations.MockMemDb) int64 {
	return mysqlOutsideCacheBuilds(db)
}

// CountUnnamedExecKeysForTest runs f and returns how many times a mock's
// unnamedExecIndex keys were computed meanwhile, by the store's indexes or by
// an exact view's index of the mocks it owns. f must not run matches on other
// goroutines past its return.
func CountUnnamedExecKeysForTest(f func()) int {
	var n atomic.Int64
	keys := unnamedExecIndex.Keys
	unnamedExecIndex.Keys = func(m *models.Mock) []string {
		n.Add(1)
		return keys(m)
	}
	defer func() { unnamedExecIndex.Keys = keys }()
	f()
	return int(n.Load())
}

// HandshakeDstForTest is the server the recorded handshakes of this
// package's tests were recorded for (their destAddr).
const HandshakeDstForTest = testDBAddr

// HandshakeMockForTest is a recorded native-password login that the server
// let in (nativeHandshake), named mock-0: the greeting, the client's
// HandshakeResponse41 and the OK.
func HandshakeMockForTest() *models.Mock { return nativeHandshake() }

// ClientHandshakeForTest is the client's HandshakeResponse41 the recorded
// handshakes of this package's tests hold (clientHandshake), by user app.
func ClientHandshakeForTest() *mysql.HandshakeResponse41Packet {
	return clientHandshake("app", mysql.Native)
}

// SwitchedHandshakeForTest is a recorded native-password login that the
// server let in after asking the client to switch (switchedHandshake), named
// mock-0: the client's AuthSwitchResponse is recorded by its length, n bytes,
// only (mysqlUtils.ClientAuthData), as the recorder holds it.
func SwitchedHandshakeForTest(n int) *models.Mock {
	m := switchedHandshake(okAnswer(4))
	m.Spec.MySQLRequests[1] = authData(3, n, mysql.AuthSwithResponse)
	return m
}

// FullAuthHandshakeForTest is a recorded caching_sha2_password login in full
// without TLS that the server let in (fullAuthHandshake), named mock-0: the
// client's encrypted password is recorded by its length, n bytes, only.
func FullAuthHandshakeForTest(n int) *models.Mock {
	m := fullAuthHandshake(okAnswer(6))
	m.Spec.MySQLRequests[2] = authData(5, n, mysql.EncryptedPassword)
	return m
}

// authData is a packet of n bytes of authentication data of type typ,
// numbered seq, as a recording holds it (mysqlUtils.ClientAuthData).
func authData(seq uint8, n int, typ string) mysql.Request {
	return mysqlUtils.ClientAuthData(mysql.Packet{Header: mysql.Header{PayloadLength: uint32(n), SequenceID: seq}, Payload: make([]byte, n)}, typ)
}

// NativeHandshakeForTest is the recorded handshake of a native-password
// login (nativeHandshake), for this package's external tests.
func NativeHandshakeForTest() *models.Mock { return nativeHandshake() }

// ReplayCommandsForTest serves one client connection from db as the proxy
// does (replay): the client logs in as NativeHandshakeForTest recorded, then
// sends each command payload and reads the first packet of its reply, but
// for the last command's, which it leaves unread. It returns those packets,
// and what Replay returns once it ends the connection.
func ReplayCommandsForTest(t *testing.T, db integrations.MockMemDb, commands ...[]byte) ([][]byte, <-chan error) {
	t.Helper()
	client, done := replay(t, db)
	client.greetAndAnswer("app", mysql.Native)
	if ok := client.read(); len(ok) == 0 || ok[0] != mysql.OK {
		t.Fatalf("the client read % x after its handshake; want the recorded OK", ok)
	}
	var replies [][]byte
	for i, cmd := range commands {
		client.send(0, cmd)
		if i < len(commands)-1 {
			replies = append(replies, client.read())
		}
	}
	return replies, done
}

// CheckDecodedBodies turns on, for the rest of the package's run, the check
// of every recorded request body the strict gate makes decoded
// (mysqlRequestJSONBody): it must be what json.Unmarshal makes of
// mysqlRequestBody's bytes, or the check panics. A message is checked once
// per reading (its statement parameter count and statement), as its body is
// the same for each.
func CheckDecodedBodies() {
	decodedBodyCheck = checkDecodedBody
}

// DecodedBodiesChecked is how many decoded bodies the check compared.
func DecodedBodiesChecked() int64 {
	return decodedBodiesChecked.Load()
}

type decodedBodyReading struct {
	message         any
	statementParams int
	query           string
}

var (
	decodedBodiesSeen    sync.Map
	decodedBodiesChecked atomic.Int64
)

func checkDecodedBody(message any, statementParams int, query string, doc map[string]any, decoded any) {
	if message != nil && reflect.TypeOf(message).Comparable() {
		if _, seen := decodedBodiesSeen.LoadOrStore(decodedBodyReading{message, statementParams, query}, struct{}{}); seen {
			return
		}
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		panic(fmt.Sprintf("a body made decoded does not encode: %v (decoded %#v)", err, decoded))
	}
	want, err := matcher.UnmarshallJSON(string(raw), nil)
	if err != nil {
		panic(fmt.Sprintf("a body made decoded encodes to %s, which does not decode: %v", raw, err))
	}
	if !reflect.DeepEqual(want, decoded) {
		panic(fmt.Sprintf("a body made decoded is not what its bytes decode to:\nbytes   %s\ndecoded %#v\nwant    %#v", raw, decoded, want))
	}
	decodedBodiesChecked.Add(1)
}

// ForgetAnsweredForTest drops the places the recordings answered in a test
// window of a store that keeps nothing left (unkeptAnswered), so a row
// starts with none; a store that keeps its note (integrations.Keep) starts
// with none of its own.
func ForgetAnsweredForTest() {
	unkeptAnswered.mu.Lock()
	defer unkeptAnswered.mu.Unlock()
	unkeptAnswered.held, unkeptAnswered.places = false, redactedPlaces{}
}

// AnswerForTest notes the places m redacted as answered in db's open test
// window, as an answer does before it takes m out of db's pool
// (updateMock).
func AnswerForTest(db integrations.MockMemDb, m *models.Mock) {
	answeredNote(db).add(db, placesOf(m))
}

// AnsweredShownForTest is the live statement sql as a command matched in
// the window of start is shown by the places of the recordings that
// answered there (answeredPlaces): redacted whole when db tells another
// window.
func AnsweredShownForTest(db integrations.MockMemDb, start time.Time, sql string) string {
	return answeredPlaces(db, start).liveStatement(sql)
}

// AnsweredSlotForTest is the slot a store keeps its answered note in.
func AnsweredSlotForTest() any { return answeredKey{} }

// AnsweredNoteFreeForTest reports whether db's answered note is free: no
// add, read or release holds it.
func AnsweredNoteFreeForTest(db integrations.MockMemDb) bool {
	w := answeredNote(db)
	if !w.mu.TryLock() {
		return false
	}
	w.mu.Unlock()
	return true
}

// ForgetPlacesForTest drops every recording's places kept (placesKept), so
// a row reads each recording of its pool again.
func ForgetPlacesForTest() {
	placesKept.mu.Lock()
	defer placesKept.mu.Unlock()
	placesKept.byKey, placesKept.bytes = map[placesDigest]keptEntry{}, 0
}

// PlacesReadsForTest is how many recordings were read for their places
// (placesReads) since the process started.
func PlacesReadsForTest() int64 { return placesReads.Load() }

// TxControlForTest is txControlOf's verdict on req: "begin", "end", "reset"
// or "none".
func TxControlForTest(req mysql.Request) string {
	switch txControlOf(req) {
	case txBegin:
		return "begin"
	case txEnd:
		return "end"
	case txReset:
		return "reset"
	}
	return "none"
}

// StartSessionForTest begins d's session as one the server greeted with the
// status flags status (startSession).
func StartSessionForTest(d *wire.DecodeContext, status uint16) {
	startSession(d, &mysql.HandshakeV10Packet{StatusFlags: status})
}

// MatchBoundExaminedForTest is MatchBoundForTest's match with no full scan
// asked for, that also returns how many candidates the scan visited
// (matchOptions.examined).
func MatchBoundExaminedForTest(ctx context.Context, req mysql.Request, db integrations.MockMemDb, dctx *wire.DecodeContext) (*mysql.Response, bool, int, error) {
	var served servedRecording
	examined := 0
	resp, ok, _, err := matchCommandWith(ctx, zap.NewNop(), req, db, dctx, nil, nil, matchOptions{served: &served, examined: &examined})
	bindAfter(dctx, req, served)
	return resp, ok, examined, err
}

// MatchBoundForTest is MatchCommandForTest that keeps the live connection's
// transaction and its binding as matchCommand does (bindAfter), so a test can
// check that the full scan answers a bound transaction as the first pass does.
func MatchBoundForTest(ctx context.Context, logger *zap.Logger, req mysql.Request, db integrations.MockMemDb, dctx *wire.DecodeContext, fullScan bool) (*mysql.Response, bool, string, error) {
	var served servedRecording
	resp, ok, miss, err := matchCommandWith(ctx, logger, req, db, dctx, nil, nil, matchOptions{fullScan: fullScan, served: &served})
	bindAfter(dctx, req, served)
	missText := ""
	if miss != nil {
		missText = fmt.Sprintf("%+v", *miss)
	}
	return resp, ok, missText, err
}

// WithLearnRoundForTest marks ctx as running inside an active learn round
// (mirroring simulateCommandPhase's opts.Learn && !integrations.LearnEnded).
func WithLearnRoundForTest(ctx context.Context, active bool) context.Context {
	return withMySQLLearnRound(ctx, active)
}

// MySQLOutsideCacheRetainedForTest reports how many cached outside-pool
// snapshots are currently retained on db so tests can assert WhenRestaged
// drops per-set caches immediately on restage and Close().
func MySQLOutsideCacheRetainedForTest(db integrations.MockMemDb) int {
	return mysqlOutsideCacheRetained(db)
}

// IsMySQLOutsideUsedForTest reports whether name is marked used in either
// MySQL outside-pool ledger on db.
func IsMySQLOutsideUsedForTest(db integrations.MockMemDb, name string) bool {
	return isMySQLOutsideUsedByEitherLedger(db, name)
}

// MySQLZeroNoiseQuickLiteralMismatchForTest exposes
// mysqlZeroNoiseQuickLiteralMismatch for unit testing its quote/escape/comment
// bail-out guards directly.
func MySQLZeroNoiseQuickLiteralMismatchForTest(recSQL, liveSQL string) bool {
	return mysqlZeroNoiseQuickLiteralMismatch(recSQL, liveSQL)
}

// AutoLearnIndexBuildCountForTest returns the cumulative number of per-set
// MySQL auto-learn known-value index builds performed across the process.
func AutoLearnIndexBuildCountForTest() int64 {
	return mysqlAutoLearnIndexBuildCount.Load()
}

// SetAutoLearnIndexMaxMocksForTest overrides the per-set mock cap for tests
// verifying fail-closed caching on incomplete sets, returning a restore func.
func SetAutoLearnIndexMaxMocksForTest(limit int) func() {
	prev := autoLearnIndexMaxMocks.Swap(int64(limit))
	return func() {
		autoLearnIndexMaxMocks.Store(prev)
	}
}

// SetMySQLUserViewProofForTest installs a test hook for the per-question user
// view proof and returns a restore function.
func SetMySQLUserViewProofForTest(fn func(mockDb integrations.MockMemDb, question, liveUser, recUser string) bool) func() {
	prev := mysqlUserViewProofFn
	mysqlUserViewProofFn = fn
	return func() {
		mysqlUserViewProofFn = prev
	}
}

// SessionShapeFastRejectCountForTest returns the cumulative number of in-test
// COM_QUERY calls handled by the session-shape fast-reject path.
func SessionShapeFastRejectCountForTest() uint64 {
	return mysqlSessionShapeFastRejectCount.Load()
}

// InTestRefusalCacheStatsForTest returns the current cached entry count and
// cumulative hit count of the per-test MySQL refusal cache kept on db.
func InTestRefusalCacheStatsForTest(db integrations.MockMemDb) (entries int, hits int64) {
	c := getMySQLInTestRefusalCache(db)
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	entries = c.total
	c.mu.Unlock()
	return entries, c.hits.Load()
}

// ClaimMySQLOutsideChangedForTest marks mockName as claimed in MySQL's
// changed-outside-call ledger (the same ledger updated on every changed outside
// write claim).
func ClaimMySQLOutsideChangedForTest(db integrations.MockMemDb, mockName string) bool {
	return claimMySQLOutsideChangedMock(db, mockName)
}

// LearnedMarkOpenIdxParityForTest runs filterLearnedNoise on cand using BOTH
// the cached openIdx path and a fresh uncached Rule 5 lookup, returning whether
// openIdx was cached and both filtered key sets.
func LearnedMarkOpenIdxParityForTest(
	db integrations.MockMemDb,
	req mysql.Request,
	liveStmtQuery string,
	liveParams int,
	dc *wire.DecodeContext,
	cand *models.Mock,
	allMocks []*models.Mock,
	learned map[string][]string,
) (cachedOK bool, cached map[string][]string, uncached map[string][]string) {
	cachedCtx := newMySQLLearnedMarkContext(db, req, "", liveStmtQuery, liveParams, dc, nil)
	if cachedCtx == nil {
		return false, nil, nil
	}
	cachedOK = cachedCtx.openIdx != nil && len(cachedCtx.openIdx.mocks) > 0
	uncachedRule5 := integrations.NewLearnedMarkRule5Lookup(
		db, models.MySQL, allMocks, extractMySQLClearEntriesFromMock, cachedCtx.fakes, nil,
	)
	if ep, _ := req.Message.(*mysql.StmtExecutePacket); ep != nil {
		uncachedRule5.SetLiveEntries(extractMySQLExecClearEntries(ep, liveParams))
	} else if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
		uncachedRule5.SetLiveEntries(extractMySQLQueryClearEntries(sqlStatementIdentity(qp.Query)))
	}
	var uncachedOpenIdx *mysqlLearnedMarkOpenShapeIdx
	if cachedCtx.openIdx != nil {
		cp := *cachedCtx.openIdx
		uncachedOpenIdx = &cp
	}
	uncachedCtx := &mysqlLearnedMarkContext{
		mockDb:        db,
		req:           req,
		decodeCtx:     dc,
		reqType:       cachedCtx.reqType,
		liveSQL:       cachedCtx.liveSQL,
		userBodyNoise: nil,
		liveByField:   cachedCtx.liveByField,
		fakes:         cachedCtx.fakes,
		rule5:         uncachedRule5,
		openIdx:       uncachedOpenIdx,
	}
	return cachedOK, cachedCtx.filterLearnedNoise(cand, learned), uncachedCtx.filterLearnedNoise(cand, learned)
}

// MySQLRecBodyDecodeCountForTest returns the cumulative number of recorded
// JSON body decodes performed by strictGate.recBodyMapFor.
func MySQLRecBodyDecodeCountForTest() int64 {
	return mysqlRecBodyDecodeCount.Load()
}
