package replayer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"iter"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	mysqlutils "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/vitesslog" // vitesslog must load before any vitess code logs: see that package.
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/lru"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/utils"
	"go.keploy.io/server/v3/utils/textcut"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"vitess.io/vitess/go/vt/sqlparser"
)

// memoMaxBytes bounds by size what each of the replayer's caches of
// statements (stmtIdentityCache, querySigCache, queryShapeCache,
// sqlLiteralsCache) keeps of one statement: its text and what it is read
// into, together. Their keys are the statements' texts, and a statement's
// read grows with it, with its literals most: measured, a 1 MB bulk INSERT
// reads into a 4 MB signature, a 6 MB shape and 10 MB of literals, a 64 KB
// statement of one-digit literals into 1.1-2.2 MB. Bounded by its count of
// entries alone, each cache could so hold gigabytes. Now each holds at
// most its 2048 entries of at most memoMaxBytes, 128 MB, and in its 2Q
// ghost list the keys of up to 1024 statements it let go, 64 MB. The
// statements the caches are for are short: an ORM statement of 300 bytes
// and 4 literals reads into a few KB at most.
const memoMaxBytes = 64 << 10

// memoKeeps reports whether a cache of statements keeps sql, read into a
// value of about valueBytes (memoMaxBytes). One it does not keep is read
// again each time it is needed.
func memoKeeps(sql string, valueBytes int) bool {
	return len(sql)+valueBytes <= memoMaxBytes
}

// stmtIdentityCacheSize bounds stmtIdentityCache. Same reasoning as
// querySigCacheSize below: the key is the raw SQL text and that key space is not
// finite (a tracer mints a fresh traceparent per request), while the value is a
// pure function of the key, so an eviction costs one re-scan and can never
// change a match verdict. It keeps what memoKeeps keeps.
const stmtIdentityCacheSize = 2048

var stmtIdentityCache = newStmtIdentityCache()

// newStmtIdentityCache builds the memo as a 2Q cache, not a plain LRU, for the
// reason spelled out on newQuerySigCache: the COM_STMT_EXECUTE and
// COM_STMT_CLOSE comparisons re-derive the LIVE statement's identity once per
// candidate while scanning the pool, so under plain-LRU
// recency a pool holding more distinct texts than the cap would evict it between
// candidates and re-scan it N times per command.
func newStmtIdentityCache() *lru.TwoQueue[string, string] {
	c, err := lru.New2Q[string, string](stmtIdentityCacheSize)
	if err != nil {
		// New2Q only errors on a non-positive size and the const is > 0, so this
		// is unreachable — fail loudly rather than leave a nil cache.
		panic(fmt.Sprintf("mysql replayer: invalid stmtIdentityCacheSize %d: %v", stmtIdentityCacheSize, err))
	}
	return c
}

// querySigCacheSize bounds querySigCache.
//
// The cache is keyed by the RAW SQL text, and that key space is NOT finite:
// a client that inlines literals (`... WHERE id = 91827`) mints a brand new
// key for every request, so a sync.Map here grows for as long as the agent
// runs. The value, by contrast, is a pure memo — getQueryStructure builds a
// fresh parser, parses, and joins the AST node type names, with no package or
// closure state — so evicting an entry only costs one re-parse and can never
// change a match verdict.
//
// Entry cost, measured against the pinned vitess: the signature runs 3-13x the
// length of the SQL text (it is the joined reflect type name of every AST
// node), so a realistic entry is 0.5-1.8 KB and this cap is a few MB. Multi-KB
// ORM statements cost proportionally more. The cap is on entries; each entry
// is bounded by size too (querySigKey, querySigOf).
const querySigCacheSize = 2048

var querySigCache = newQuerySigCache()

// newQuerySigCache builds the memo as a 2Q cache rather than a plain LRU.
// matchCommand rescans the entire candidate mock pool for every live command
// and looks up the live query's signature once per candidate, so a pool with
// more distinct SQL texts than the cap would evict the live query between
// candidates under plain-LRU recency and re-parse it N times per command —
// strictly worse than the unbounded map this replaces. 2Q keeps the
// repeatedly-touched live query in its frequent list while the once-touched
// candidates churn through the smaller recent list.
func newQuerySigCache() *lru.TwoQueue[string, string] {
	c, err := lru.New2Q[string, string](querySigCacheSize)
	if err != nil {
		// New2Q only errors on a non-positive size and querySigCacheSize is a
		// const > 0, so this is unreachable — but fail loudly rather than
		// leave a nil cache that panics on the first match.
		panic(fmt.Sprintf("mysql replayer: invalid querySigCacheSize %d: %v", querySigCacheSize, err))
	}
	return c
}

// recorded PREP registry per recorded connection
type prepEntry struct { // minimal, enough for lookup
	statementID uint32
	query       string
	mockName    string // for debugging purpose
}

// truncate returns s cut to at most maxLen bytes, including the "..." it adds
// when it cuts. It never cuts inside a UTF-8 character: a cut that would land
// inside one moves back to its first byte, so a statement with non-English
// text or an emoji at the cut point still reads as valid text in the call
// summary, the report and the dashboard. What a reader sees as one character
// can be several UTF-8 characters (a letter and its vowel sign, an emoji and
// its skin tone); the cut can fall between those, and what it keeps is still
// valid text.
func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return textcut.Prefix(s, maxLen)
	}
	return textcut.Prefix(s, maxLen-3) + "..."
}

// case-insensitive prefix check without allocation
func hasPrefixFold(s, p string) bool {
	if len(s) < len(p) {
		return false
	}
	return strings.EqualFold(s[:len(p)], p)
}

// getQueryStructureCached is getQueryStructure memoized in querySigCache,
// the signature as querySigOf keeps it. A signature is only compared with
// another (and written by a debug line, a long one as its digest), so a
// statement of any size is read once, not once for each candidate it is
// compared with, and its entry still takes at most memoMaxBytes. A text
// over half of it is hashed for each lookup.
func getQueryStructureCached(sql string) (string, error) {
	key := querySigKey(sql)
	if v, ok := querySigCache.Get(key); ok {
		return v, nil
	}
	sig, err := getQueryStructure(sql)
	if err == nil {
		sig = querySigOf(sig)
		querySigCache.Add(key, sig)
	}
	return sig, err
}

// querySigKey is the key querySigCache keeps sql's signature by: sql
// itself, or, for a text longer than half of memoMaxBytes, a NUL and its
// SHA-256 digest.
func querySigKey(sql string) string {
	if len(sql) <= memoMaxBytes/2 {
		return sql
	}
	d := sha256.Sum256(unsafe.Slice(unsafe.StringData(sql), len(sql)))
	return "\x00" + string(d[:])
}

// querySigOf is the signature sig as querySigCache keeps and returns it:
// sig itself, or, for one longer than half of memoMaxBytes, "sha256:" and
// its digest in hex. It depends on sig alone, so two signatures are equal
// exactly when what it makes of them is. No signature begins with
// "sha256:": it is the names of a tree's node types.
func querySigOf(sig string) string {
	if len(sig) <= memoMaxBytes/2 {
		return sig
	}
	d := sha256.Sum256(unsafe.Slice(unsafe.StringData(sig), len(sig)))
	return "sha256:" + hex.EncodeToString(d[:])
}

// exactDriftNextSteps is what a miss says when, under exact serving,
// recordings of the command's statement were turned away because a parameter
// drifted outside known noise (strictGate.allowsDrift). It names the two ways
// to mark a field that work under exact serving, the field written as
// listed. First configured noise in keploy.yml
// (test.globalNoise.global.requestBody, requestBodyNoise): it covers every
// recording of the statement and survives a re-record. Every keploy build
// loads a dotted key there whole (loader.Files reads test.globalNoise as
// written; shipped builds built with -tags=viper_bind_struct also kept it
// whole in viper). Then the
// recording's own noise (the noise.req list of its document in mocks.yaml,
// MockSpec.ReqBodyNoise): one recording, which a re-record discards. Nothing
// learns MySQL noise there: the drifted recording is never served, so
// detect-on-serve never sees it, and the proven switch's learn round does
// not cover MySQL.
const exactDriftNextSteps = "Each recording of this statement was made with other parameters (the listed fields), which are not noise: keploy does not answer a call with another call's rows. If the application sends a value that changes on every run, first narrow noise to this recording by adding the listed field to the noise.req list of the recording's document in mocks.yaml (or use a value pattern such as a UUID regex). To ignore it globally, add it in keploy.yml, under test.globalNoise.global.requestBody: {\"body.parameters.0.value\": []} (note: global noise applies to every statement in every set). Otherwise the call changed since it was recorded: re-record the test."

// exactLiteralNextSteps is the same, for a COM_QUERY whose inline literals,
// or the query attributes its statement reads, drifted
// (strictGate.allowsLiterals).
const exactLiteralNextSteps = "Each recording of this statement was made with other inline literals or query attributes (the listed fields; literals by position), which are not noise: keploy does not answer a call with another call's rows. If the application sends a value that changes on every run, first narrow noise to this recording by adding the listed field to the noise.req list of the recording's document in mocks.yaml (or use a value pattern such as a UUID regex). To ignore it globally, add it in keploy.yml, under test.globalNoise.global.requestBody: {\"body.query.literals.0\": []} (note: global noise applies to every statement in every set). Otherwise the call changed since it was recorded: re-record the test."

// sameQueryStructure reports whether two statements parse to the same tree
// shape (getQueryStructure: identifier-blind). Neither parsing is no.
func sameQueryStructure(a, b string) bool {
	sigA, errA := getQueryStructureCached(a)
	if errA != nil {
		return false
	}
	sigB, errB := getQueryStructureCached(b)
	return errB == nil && sigA == sigB
}

func matchHeader(expected, actual mysql.Header) bool {

	// Match the payloadlength
	if actual.PayloadLength != expected.PayloadLength {
		return false
	}

	// Match the sequence number
	if actual.SequenceID != expected.SequenceID {
		return false
	}

	return true
}

func matchSSLRequest(_ context.Context, _ *zap.Logger, expected, actual mysql.PacketBundle) error {
	// Match the type
	if expected.Header.Type != actual.Header.Type {
		return fmt.Errorf("type mismatch for ssl request")
	}

	//Don't match the header, because the payload length can be different.

	// Match the payload
	expectedMessage, ok := expected.Message.(*mysql.SSLRequestPacket)
	if !ok {
		return fmt.Errorf("the recorded SSL request cannot be read: it holds a %T", expected.Message)
	}
	actualMessage, ok := actual.Message.(*mysql.SSLRequestPacket)
	if !ok {
		return fmt.Errorf("the client's SSL request cannot be read: it holds a %T", actual.Message)
	}

	// Match the MaxPacketSize
	if expectedMessage.MaxPacketSize != actualMessage.MaxPacketSize {
		return fmt.Errorf("max packet size mismatch for ssl request, expected: %d, actual: %d", expectedMessage.MaxPacketSize, actualMessage.MaxPacketSize)
	}

	// Match the CharacterSet
	if expectedMessage.CharacterSet != actualMessage.CharacterSet {
		return fmt.Errorf("character set mismatch for ssl request, expected: %d, actual: %d", expectedMessage.CharacterSet, actualMessage.CharacterSet)
	}

	// Match the Filler
	if expectedMessage.Filler != actualMessage.Filler {
		return fmt.Errorf("filler mismatch for ssl request, expected: %v, actual: %v", expectedMessage.Filler, actualMessage.Filler)
	}

	return nil
}

func matchHanshakeResponse41(ctx context.Context, logger *zap.Logger, expected, actual mysql.PacketBundle) error {
	_, err := matchHanshakeResponse41WithNoise(ctx, logger, expected, actual, nil)
	return err
}

func matchHanshakeResponse41WithNoise(_ context.Context, _ *zap.Logger, expected, actual mysql.PacketBundle, noise []string) (bool, error) {
	// Match the type
	if expected.Header.Type != actual.Header.Type {
		return false, fmt.Errorf("type mismatch for handshake response")
	}

	//Don't match the header, because the payload length can be different.

	// Match the payload

	// The header says HandshakeResponse41; a recorded message of another
	// type (a malformed recording) is no match, not a panic.
	exp, ok := expected.Message.(*mysql.HandshakeResponse41Packet)
	if !ok {
		return false, fmt.Errorf("the recorded handshake response cannot be read: it holds a %T", expected.Message)
	}
	act, ok := actual.Message.(*mysql.HandshakeResponse41Packet)
	if !ok {
		return false, fmt.Errorf("the client's handshake response cannot be read: it holds a %T", actual.Message)
	}

	// Match the MaxPacketSize
	if exp.MaxPacketSize != act.MaxPacketSize {
		return false, fmt.Errorf("max packet size mismatch for handshake response, expected: %d, actual: %d", exp.MaxPacketSize, act.MaxPacketSize)
	}

	// Match the CharacterSet
	if exp.CharacterSet != act.CharacterSet {
		return false, fmt.Errorf("character set mismatch for handshake response, expected: %d, actual: %d", exp.CharacterSet, act.CharacterSet)
	}

	// Match the Filler
	if exp.Filler != act.Filler {
		return false, fmt.Errorf("filler mismatch for handshake response, expected: %v, actual: %v", exp.Filler, act.Filler)
	}

	// Match the Username.
	// Synthetic config mocks (empty username) and usernames masked by secret
	// masking (e.g. "[REDACTED]", "***", or matching mock.Noise) are wildcards
	// and never refuse a login.
	usedMaskedUser := false
	if exp.Username != "" && exp.Username != act.Username {
		if isMaskedLoginUser(exp.Username, noise) {
			usedMaskedUser = true
		} else {
			// Both names, for the miss's report (newConnectionMiss puts this
			// text in its diff, not in the error it returns, which is logged).
			return false, fmt.Errorf("username mismatch for handshake response, expected: %s, actual: %s", exp.Username, act.Username)
		}
	}

	// DO NOT compare AuthResponse (salt-dependent)
	// if !bytes.Equal(exp.AuthResponse, act.AuthResponse) {
	// 	return fmt.Errorf("auth response mismatch for handshake response, expected: %v, actual: %v", exp.AuthResponse, act.AuthResponse)
	// }

	// Match the Database (backward-compatible: ignore old mocks with junk bytes / off-by-one)
	if !dbEqualCompat(exp.Database, act.Database) {
		return false, fmt.Errorf("database mismatch for handshake response, expected: %s, actual: %s", printable(exp.Database), printable(act.Database))
	}

	// Match the AuthPluginName (tolerate unknown/garbled plugin names in old mocks)
	if !pluginEqualCompat(exp.AuthPluginName, act.AuthPluginName) {
		return false, fmt.Errorf("auth plugin name mismatch for handshake response, expected: %s, actual: %s", printable(exp.AuthPluginName), printable(act.AuthPluginName))
	}

	// Match the ZstdCompressionLevel
	if exp.ZstdCompressionLevel != act.ZstdCompressionLevel {
		return false, fmt.Errorf("zstd compression level mismatch for handshake response")
	}

	return usedMaskedUser, nil
}

// hasConfigTag returns true when the mock's raw Spec.Metadata["type"]
// equals "config". Nil-map safe. Used as a defensive fallback
// alongside TestModeInfo.Lifetime so mocks that reached the matcher
// without DeriveLifetime having run still classify correctly.
func hasConfigTag(m *models.Mock) bool {
	if h := configTagReadHook.Load(); h != nil {
		(*h)()
	}
	return m != nil && m.Spec.Metadata != nil && m.Spec.Metadata["type"] == "config"
}

// configTagReadHook, when set, is called on every read of a mock's config tag
// (hasConfigTag), so a test can count them. Replay never sets it.
var configTagReadHook atomic.Pointer[func()]

// skippedAtCommandPhase reports whether the command phase skips mock: a
// session-tier or config mock (its handshake and auth were matched at the
// command prologue) that is not a session-reusable command. The shape check
// runs first: a candidate that is one COM_* command, as nearly every data
// mock is, is kept whatever its tier, so its tier is never read. The config
// tag is a map lookup on the mock's metadata, and was the costliest part of
// the filter for a command that walks thousands of candidates.
func skippedAtCommandPhase(mock *models.Mock) bool {
	return !isSessionReusableCommandMock(mock) &&
		(mock.TestModeInfo.Lifetime == models.LifetimeSession ||
			(mock.TestModeInfo.Lifetime == models.LifetimePerTest && hasConfigTag(mock)))
}

// isSessionReusableCommandMock reports whether a session/config-tagged
// mock is eligible for dispatch at command phase. Returns true for
// any single-request mock whose first packet header is a COM_*
// command type — this covers both the narrow input-independent
// allowlist (COM_PING/STATISTICS/DEBUG/RESET_CONNECTION, tagged as
// "config" by the recorder and routed to session pool for pre-first-
// test survival) AND lax-mode kind-fallback-promoted data queries
// (COM_QUERY etc., promoted to session under 9b18de8d's
// pre-Phase-2-compat branch so they stay reusable across tests).
//
// EXCLUDES multi-request handshake bundles (len > 1) — those are
// matched at handshake time and should not spuriously match at
// command phase.
//
// The Header.Type is whatever the recorder stamped; for command-
// phase packets it's always a COM_* string. Non-command packets
// (OK/ERR/EOF payloads, handshake response elements) never land
// here because they're embedded inside the bundle, not first-
// request headers.
func isSessionReusableCommandMock(mock *models.Mock) bool {
	if mock == nil || len(mock.Spec.MySQLRequests) != 1 {
		return false
	}
	hdr := mock.Spec.MySQLRequests[0].PacketBundle.Header
	if hdr == nil {
		return false
	}
	// Accept any COM_*-prefixed packet type at command phase. Using
	// the string prefix rather than an allowlist lets us cover new
	// commands introduced by the MySQL server without matcher edits,
	// and it keeps the check O(1).
	return strings.HasPrefix(hdr.Type, "COM_")
}

// matchOptions adjusts matchCommandWith for tests; the replay path uses the zero
// value, through matchCommand.
type matchOptions struct {
	// fullScan skips the in-window pass, so a test can check that both scans
	// serve, consume and report the same.
	fullScan bool
	// examined, when set, counts the candidates the scan visits, so a test can
	// check what a command costs without timing it.
	examined *int
	// placesRead, when set, counts the reads of the pool's places (logged),
	// so a test can check that a command whose lines and report show no
	// live statement reads none.
	placesRead *int
	// bodiesBuilt, when set, counts the live request bodies the command
	// builds (strictGate.liveRequestBody).
	bodiesBuilt *int
	// compared, when set, counts the candidates the strict gate compares
	// with the live request (strictGate.compare), so a test can check what
	// a command costs without timing it.
	compared *int
	// docsMade, when set, collects the live bodies the strict gate gives the
	// engine to compare (strictGate.bodyDocFor), each validated and decoded
	// once however many candidates it is compared with (JSONBody.Reads).
	docsMade *[]*mocknoise.JSONBody
	// eagerGate gates each fallback of a COM_STMT_EXECUTE as the walk meets
	// it, as the matcher did before it deferred the gate past the walk
	// (execFallbacks): the reference a test checks that the deferred gate
	// serves, reports and learns the same against.
	eagerGate bool
	// wholeWalk walks a COM_STMT_EXECUTE's candidates on past a definitive
	// match no later candidate can outrank (execDecided), as the matcher did
	// before it ended the walk there: the reference a test checks that the
	// ended walk serves the same recording against.
	wholeWalk bool
	// probed, when set, makes the match a dry one (ownRepeats): the scan picks
	// the recording that would answer the command, and the match stops there
	// and writes it to *probed (nil when no recording would), before any
	// synthesized answer, consume, noise learning, prepared-statement
	// bookkeeping or served event.
	probed **models.Mock
	// eagerBody builds the live request body before the scan, whether or not
	// strict enforcement or detection reads it, as the matcher did before it
	// built the body on first read: the reference a test checks that the
	// lazy build serves, reports and learns the same against.
	eagerBody bool
	// refused are the copies whose consume the store refused on this
	// command's earlier matches (matchCommand): the scan passes over them.
	refused map[*models.Mock]struct{}
	// restaged reports whether the replay staged a test set again after the
	// command's mark (integrations.HoldToRound): the store, held to the
	// mark, then reads nothing, and the pool the command was decided against
	// cannot be read for the places its logs show it by. Nil for a store
	// that marks no round.
	restaged func() bool
	// served, when set, is written with the recording the command was
	// answered with, for the connection rule (bindAfter).
	served *servedRecording
	// outsideSet / outsideTestView / useOutsidePool freeze the outside-of-test
	// decision once at matchCommand entry across refusedConsume retries so a
	// mid-match view close never reclassifies an in-test call. initOutsidePool
	// / initOutsideAhead carry the initial OutsideTestPool snapshot so the first
	// attempt avoids a second pool scan. isAhead identifies next-test ahead
	// recordings held by a pool view.
	outsideSet         bool
	outsideTestView    bool
	useOutsidePool     bool
	outsideSnap        *mysqlOutsideSnapshot
	outsideCache       *mysqlOutsideCache
	hasInitOutsideSnap bool
	isAhead            func(string) bool
	// exactOnly suppresses app-made / Unclear look-alike excusal paths so
	// ownExactRepeats finds only exact equal own recordings.
	exactOnly bool
	// appStartUnusedOnly skips already-used outside recordings during the
	// app-start unused-RAM exact check before consulting the disk lookup.
	appStartUnusedOnly bool
	// outsideSecondLook runs an outside-of-test second look with released-mode
	// selection after strict matching missed, keeping only DBUserViewProof and
	// known-other-recording value guards.
	// outsideSecondLookEval, when non-nil, shares the per-call outside-of-test
	// evaluator (hoisted dynamicval options, slot roles, known-value checks,
	// and per-mock allowed cache) between Pass 1 outside-write selection and
	// Pass 2 outsideSecondLook so neither recomputes per-candidate verdicts.
	outsideSecondLookEval **mysqlOutsideSecondLookEval
	outsideSecondLook     bool
	// outsideSecondLookRepeatLast runs after outsideSecondLook found no unused
	// match for a read, repeating the last (newest recorded) reusable match.
	outsideSecondLookRepeatLast bool
	// outsidePauseRefused is set to true when the shared outside-pause guard
	// explicitly refused a changed outside call so Pass 2 second-look and
	// gap-repeat fallbacks do not override the refusal.
	outsidePauseRefused *bool
	// shapeIndexNeverRecorded is set to true when the shared ShapeBucketIndex
	// proved zero visible recordings match a safe position, making refusal
	// final for this state without extra cold-cache or second-look walks.
	shapeIndexNeverRecorded *bool
	// whoServeRefused is set to true when shared integrations.WhoServe proved
	// zero recordings match the live WHO identity so no post-miss fallback can
	// override the refusal.
	whoServeRefused *bool
	// shapeWindowNarrowed is set to true when ShapeBucketIndex settled or
	// narrowed the shape from a complete, non-truncated index so matchCommandWith
	// skips the redundant coarse-key disk retry without blocking bare-receipt or
	// cold-cache fallbacks.
	shapeWindowNarrowed *bool
	// openTestName is the active exact test name (from call.Test()) so
	// per-test caches built from the open test's view stay scoped to that test.
	openTestName string
	// checkSpentExactOwn runs Door (a-paired) then Door (b) inside
	// matchCommandWith before Door (d) look-alikes. If this live call already
	// paired with recorded request x and an unused own recording of x remains
	// in cands, it returns pairedMock to consume; otherwise on a repeat it
	// returns (nil, resp, true, false) for reads or (nil, nil, true, true) for
	// writes.
	checkSpentExactOwn func(cands []*models.Mock, testsOwn func(*models.Mock) bool, liveSQL string) (pairedMock *models.Mock, resp *mysql.Response, found bool, isWrite bool)
	// checkSpentOwnClockRead checks whether this open test already answered a
	// read at the exact same clock distance as req (order: unused same clock
	// distance -> spent own read at same clock distance -> other dynamicval).
	checkSpentOwnClockRead func(liveSQL string) *models.Mock
	// coarseWindowTried / coarseWindowKey drive the one-shot coarse-key disk
	// fallback (QC/EC) when the primary exact/masked window keys found no
	// recording on disk.
	coarseWindowTried bool
	coarseWindowKey   string
	// missLog records miss debug metadata from matchCommandWithCore so
	// matchCommandWith emits the two registered "mock miss" debug lines only
	// when the final return is an actual miss.
	missLog *mysqlMissDebugLog
	// skipNarrowWindow / narrowWindowUsed / narrowSkipPass1Retry drive the
	// narrow param/literal sub-key fast path for giant off-heap cohorts: when
	// a narrow key matches 1..64 recordings, matchCommandWithCore streams only
	// that narrow key and retries once with skipNarrowWindow=true if no
	// recording matched. narrowSkipPass1Retry lets Pass 1 defer straight to
	// outsideSecondLook when an unused narrow candidate satisfied every present
	// key and uncovered field with zero rejections/refusals.
	skipNarrowWindow     bool
	narrowWindowUsed     *bool
	narrowSkipPass1Retry *bool
}

type mysqlMissDebugLog struct {
	set          bool
	actualQuery  string
	closestMock  string
	closestQuery string
}

// matchCommand matches one live command-phase request against the mock pool.
// noiseEngine carries the resolved schema-noise flags (nil-safe: a nil engine
// disables both detection and strict). userBodyNoise is the user's
// test.globalNoise.requestBody bucket (root-relative lowercased paths) so
// configured noise participates in strict gating with the same vocabulary as
// learned req_body_noise. miss is non-nil only when ok is false without error.
//
// Under exact serving the command's round is marked before the matcher reads
// the store (integrations.MarkCallRound), and the matcher and its miss read
// the store held to that mark (integrations.HoldToRound): once the replay
// stages a test set again, the command finds nothing of it to be answered
// with, nor compared with, and misses saying so (restagedCommandNote). A
// store that marks the command's round but cannot hold it reads nothing for
// it, and the miss says why (integrations.UnheldWhy).
func matchCommand(ctx context.Context, logger *zap.Logger, req mysql.Request, mockDb integrations.MockMemDb, decodeCtx *wire.DecodeContext, noiseEngine *mocknoise.Engine, userBodyNoise map[string][]string) (retResp *mysql.Response, retOK bool, retMiss *mockMiss, retErr error) {
	call := integrations.MarkCallRound(mockDb)
	db, restaged := integrations.HoldToRound(mockDb, call)
	// A command one of the open test's own recordings is, answered or not,
	// as the matcher judges it (ownRepeats), is matched with the set's
	// background hidden (integrations.OwnRepeatRead) once the background is
	// about to answer it: no pool or worker recording answers a command one
	// more than the test recorded, which then misses as such, its background
	// copy left unspent, even when two of them are run at once (the store
	// refuses the copy, and the retry below reads it hidden). A command the
	// test's own recordings answer never asks.
	var own []*models.Mock
	held := db
	defer func() {
		if retOK && retResp != nil {
			bumpMySQLInTestRefusalEpoch(held)
		}
	}()
	// Hide start-up/background copies on the primary pass ONLY when the open
	// test already answered this exact LIVE call (Door b) OR owns an unused
	// EXACTLY equal recording (Door a). A spent own recording taken by another
	// live call (look-alike) does NOT hide an equal start-up copy (Point 18).
	db = integrations.OwnRepeatCall(db, call, true, func() bool {
		if hasMySQLLiveAnswered(ctx, held, req, decodeCtx) {
			return true
		}
		cands, keyed := ownExactIndex.allForLive(held, req, decodeCtx)
		if !keyed {
			own = cands
		}
		if len(cands) == 0 {
			return false
		}
		sg, hasSG := held.(integrations.StagingGenerations)
		var single [1]*models.Mock
		for _, r := range cands {
			if r == nil || r.Name == "" {
				continue
			}
			if hasSG && sg.MockSpent(r.Name) && wasMySQLMockTakenByOtherLive(held, req, decodeCtx, r.Name) {
				continue
			}
			single[0] = r
			if len(ownExactRepeats(ctx, req, held, single[:], decodeCtx, noiseEngine, userBodyNoise, 1)) > 0 {
				return true
			}
		}
		return false
	})
	var served servedRecording
	initSnap, initCache, outside, useOutsidePool := mysqlOutsidePool(db)
	outsideAtAppStart := outside && isMySQLAtAppStart(held)
	canUseOutsideRefusalCache := outside && integrations.ExactServing(held) && mysqlExactMatching(held) &&
		!integrations.MockReplaySession(held) && !isMySQLLearnRound(ctx) &&
		(noiseEngine == nil || !noiseEngine.DetectionEnabled()) && len(userBodyNoise) == 0 &&
		(restaged == nil || !restaged())
	var refusalKey mysqlOutsideRefusalKey
	var hasRefusalKey bool
	if canUseOutsideRefusalCache {
		var cachedMiss *mockMiss
		var hit bool
		cachedMiss, hit, refusalKey, hasRefusalKey = lookupMySQLOutsideRefusal(held, req, decodeCtx, outsideAtAppStart)
		if hit {
			if cachedMiss != nil {
				cachedMiss.call = call
			}
			return nil, false, cachedMiss, nil
		}
	}
	noiseStrict := noiseEngine != nil && noiseEngine.StrictEnabled()
	canUseInTestRefusalCache := !outside && integrations.ExactServing(held) && mysqlExactMatching(held) &&
		!integrations.MockReplaySession(held) && !isMySQLLearnRound(ctx) &&
		(noiseEngine == nil || !noiseEngine.DetectionEnabled()) && len(userBodyNoise) == 0 &&
		(restaged == nil || !restaged())
	var inTestRefusalKey mysqlInTestRefusalKey
	var inTestRefusalView mysqlInTestViewKey
	var hasInTestRefusalKey bool
	if canUseInTestRefusalCache {
		if k, vk, okKey := buildMySQLInTestRefusalKey(held, call, req, decodeCtx, noiseStrict); okKey {
			inTestRefusalKey, inTestRefusalView, hasInTestRefusalKey = k, vk, true
			if cachedMiss, hit := lookupMySQLInTestRefusal(held, k, vk); hit {
				if cachedMiss != nil {
					cachedMiss.call = call
				}
				return nil, false, cachedMiss, nil
			}
		}
	}
	var isAheadFn func(string) bool
	if outside && !useOutsidePool && call.Read() {
		isAheadFn = call.Held
	}
	var checkSpentExactFn func(cands []*models.Mock, testsOwn func(*models.Mock) bool, liveSQL string) (*models.Mock, *mysql.Response, bool, bool)
	if integrations.ExactServing(held) && mysqlExactMatching(held) && !integrations.IsOutsideTest(held) {
		checkSpentExactFn = func(cands []*models.Mock, testsOwn func(*models.Mock) bool, liveSQL string) (*models.Mock, *mysql.Response, bool, bool) {
			entry, seen := lookupMySQLLiveAnsweredEntry(ctx, held, req, decodeCtx)
			if !seen || entry.resp == nil {
				return nil, nil, false, false
			}
			// If this drifted live call already paired with recorded request x,
			// and another unused own recording of that SAME recorded x remains,
			// serve the unused paired recording in recorded order (Door a)
			// before treating the call as a repeat (Door b).
			if entry.hasRec {
				if paired := findPairedUnusedOwnMock(held, orderMySQLCandsByOwnAuth(held, cands, decodeCtx), testsOwn, entry); paired != nil {
					return paired, nil, false, false
				}
			}
			// When the prior answer came from a moved date (recorded != live),
			// check whether another unused own recording fits at exact clock
			// distance or same calendar/billing period (e.g. today + this week
			// collapsing on a Monday, or today + this month on the 1st) before
			// short-circuiting as a repeat read or repeat write.
			if entry.moved && liveSQL != "" && mysqlReqHasClockDateOrTime(req, liveSQL) {
				sameAuthCands := make([]*models.Mock, 0, len(cands))
				for _, cm := range orderMySQLCandsByOwnAuth(held, cands, decodeCtx) {
					if cm != nil && !mysqlOwnAuthRefusalKnownForCall(held, cm, decodeCtx, &req, liveSQL) {
						sameAuthCands = append(sameAuthCands, cm)
					}
				}
				if next := pickMySQLUnusedOwnMovedDateMock(ctx, held, nil, sameAuthCands, testsOwn, liveSQL, req, !entry.movedPeriod); next != nil {
					return next, nil, false, false
				}
				if mysqlCommandIsWrite(req, decodeCtx) && mysqlRespIsPlainOKNoData(entry.resp) &&
					mysqlReqHasDateTimeWithSeconds(req, liveSQL) &&
					mysqlHasSameBareOKForRepeat(ctx, held, req, liveSQL, cands, testsOwn, entry.resp) {
					return nil, nil, false, false
				}
			}
			// After a masked answer, distinct recorded writes (e.g. two
			// phone_last4 values) can collapse onto the same live request
			// (e.g. SQL NULL or the same derived value). Callers always pass
			// same-shape filtered candidates in cands (same statement/query
			// shape), so unrelated own mocks cannot bypass repeat-write
			// refusal here. When the earlier answer was a drifted/masked serve
			// (entry.moved) and another unused own recording of this shape
			// remains, let the bounded masked own fallback decide (enforcing
			// the clear-ID guard and serving each own recording at most once).
			if entry.moved && integrations.DeliveredPIIMaskedFakes(held) != nil && mysqlCommandIsWrite(req, decodeCtx) {
				for _, cm := range cands {
					if cm != nil && (testsOwn == nil || testsOwn(cm)) &&
						!integrations.MappedToOtherTest(held, cm.Name) &&
						!isMySQLMockServedInReplay(held, cm.Name) {
						return nil, nil, false, false
					}
				}
			}
			if mysqlCommandIsWrite(req, decodeCtx) {
				if (mysqlHasRule2MarkedBareOKSibling(cands, entry.resp) || (entry.sawDiffBareOK && mysqlRespIsBareOKReceipt(entry.resp))) &&
					(noiseEngine == nil || !noiseEngine.DetectionEnabled()) {
					return nil, entry.resp, true, false
				}
				return nil, nil, true, true
			}
			return nil, entry.resp, true, false
		}
	}
	var checkSpentOwnClockReadFn func(liveSQL string) *models.Mock
	if integrations.ExactServing(held) && mysqlExactMatching(held) && !integrations.IsOutsideTest(held) && !mysqlCommandIsWrite(req, decodeCtx) {
		if sg, ok := held.(integrations.StagingGenerations); ok {
			checkSpentOwnClockReadFn = func(liveSQL string) *models.Mock {
				if liveSQL == "" || !mysqlReqHasClockDateOrTime(req, liveSQL) {
					return nil
				}
				own := ownCommands.Of(held, commandType(req.PacketBundle))
				if len(own) == 0 {
					return nil
				}
				liveDateKey, hasLiveDate := mysqlLiveDateSlotKey(req, liveSQL)
				var spentOwn []*models.Mock
				for _, r := range own {
					if r != nil && r.Name != "" && sg.MockSpent(r.Name) && len(r.Spec.MySQLResponses) > 0 && !mysqlMockAllRecordedParamsNull(r) {
						if hasLiveDate {
							if servedKey, hasServed := mysqlSpentMockServedDateKey(held, r); hasServed && servedKey != liveDateKey {
								if recKey, hasRec := mysqlMockRecordedDateSlotKey(r); !hasRec || servedKey != recKey {
									continue
								}
							}
						}
						spentOwn = append(spentOwn, r)
					}
				}
				if len(spentOwn) == 0 {
					return nil
				}
				return pickMySQLClockDistanceMockWithOutside(ctx, held, nil, spentOwn, nil, liveSQL, req, false, false)
			}
		}
	}
	var sharedSLEval *mysqlOutsideSecondLookEval
	outsidePauseRefused := false
	shapeIndexNeverRecorded := false
	whoServeRefused := false
	shapeWindowNarrowed := false
	opts := matchOptions{
		openTestName:            call.Test(),
		restaged:                restaged,
		served:                  &served,
		outsideSet:              true,
		outsideTestView:         outside,
		useOutsidePool:          useOutsidePool,
		outsideSnap:             initSnap,
		outsideCache:            initCache,
		hasInitOutsideSnap:      useOutsidePool,
		outsideSecondLookEval:   &sharedSLEval,
		outsidePauseRefused:     &outsidePauseRefused,
		shapeIndexNeverRecorded: &shapeIndexNeverRecorded,
		whoServeRefused:         &whoServeRefused,
		shapeWindowNarrowed:     &shapeWindowNarrowed,
		isAhead:                 isAheadFn,
		checkSpentExactOwn:      checkSpentExactFn,
		checkSpentOwnClockRead:  checkSpentOwnClockReadFn,
	}
	if outside && isMySQLAtAppStart(held) && integrations.ExactServing(held) && !integrations.MockReplaySession(held) &&
		(restaged == nil || !restaged()) &&
		(noiseEngine == nil || !noiseEngine.DetectionEnabled()) &&
		len(userBodyNoise) == 0 &&
		req.Header != nil && (req.Header.Type == comQuery || req.Header.Type == comStmtExecute) {
		// App-start lookup order:
		//  1. Unused equal recording already in memory
		//  2. Disk lookup via integrations.FindExactAppStartDiskMock
		//  3. Only then fall through to repeating a used recording or
		//     matching a similar one.
		ramExactOpts := opts
		ramExactOpts.exactOnly = true
		ramExactOpts.appStartUnusedOnly = true
		ramExactOpts.outsideSecondLookEval = nil
		if ramResp, ramOK, _, ramErr := matchCommandWith(ctx, logger, req, db, decodeCtx, noiseEngine, userBodyNoise, ramExactOpts); ramErr == nil && ramOK && ramResp != nil {
			bumpMySQLOutsideRefusalEpoch(held)
			bindAfter(decodeCtx, req, served)
			isWriteCmd := mysqlCommandIsWrite(req, decodeCtx)
			if served.mock != nil {
				if isWriteCmd && !mysqlOutsideWriteBelongsToAnyTest(held, served.mock) {
					noteMySQLOutsideWriteTaker(held, req, decodeCtx, ramResp)
				}
				if mysqlExactMatching(held) && mysqlOutsideMockRepeatableRead(held, req, decodeCtx, served.mock) {
					noteMySQLOutsideLastRead(held, req, decodeCtx, ramResp)
					noteMySQLReadHighWater(held, req, decodeCtx, served.mock, ramResp, true)
				}
			}
			decodeCtx.UpdateDatabaseFromCommand(&req.PacketBundle, &ramResp.PacketBundle)
			return ramResp, true, nil, nil
		}
		served = servedRecording{}
		if asResp, asOK := tryMySQLAppStartRecordedSetMiss(ctx, logger, req, held, decodeCtx, &served); asOK && asResp != nil {
			bumpMySQLOutsideRefusalEpoch(held)
			bindAfter(decodeCtx, req, served)
			isWriteCmd := mysqlCommandIsWrite(req, decodeCtx)
			if served.mock != nil {
				markMySQLMockServedInReplay(held, served.mock, isWriteCmd, true, true)
				if isWriteCmd && !mysqlOutsideWriteBelongsToAnyTest(held, served.mock) {
					noteMySQLOutsideWriteTaker(held, req, decodeCtx, asResp)
				}
				if mysqlExactMatching(held) && mysqlOutsideMockRepeatableRead(held, req, decodeCtx, served.mock) {
					noteMySQLOutsideLastRead(held, req, decodeCtx, asResp)
					noteMySQLReadHighWater(held, req, decodeCtx, served.mock, asResp, true)
				}
			}
			decodeCtx.UpdateDatabaseFromCommand(&req.PacketBundle, &asResp.PacketBundle)
			return asResp, true, nil, nil
		}
		served = servedRecording{}
	}
	resp, ok, miss, err := matchCommandWith(ctx, logger, req, db, decodeCtx, noiseEngine, userBodyNoise, opts)
	// A consume the store refused (integrations.ConsumeRefused: under exact
	// serving, a test mock that already answered, perhaps on another
	// connection, or one its view no longer shows) does not answer: the
	// command is matched again against what the store shows now, without the
	// copies it refused, and is answered or misses. N connections that run
	// one statement with the same parameters at once all read its first
	// recording; one of them is answered with it, and each of the others with
	// the next one it can take. Each match again passes over every copy the
	// store refused before, so no copy is asked twice: the matches end with
	// the copies the store lists. Without exact serving the refusal is failed
	// bookkeeping, and stays the error it was.
	var refusedNames map[string]struct{}
	for {
		var refused *refusedConsume
		if !errors.As(err, &refused) || !integrations.ConsumeRefused(db, refused.mock.Name) {
			break
		}
		if ctx != nil && ctx.Err() != nil {
			err = ctx.Err()
			break
		}
		if refusedNames == nil {
			refusedNames = make(map[string]struct{}, 4)
		}
		if refused.mock.Name != "" {
			if _, seen := refusedNames[refused.mock.Name]; seen {
				err = nil
				ok = false
				resp = nil
				if miss == nil {
					miss = &mockMiss{
						closestMock: refused.mock.Name,
						matchPhase:  models.MatchPhaseExhausted,
						why:         fmt.Sprintf("recording %s could not be consumed after retry", refused.mock.Name),
					}
				}
				break
			}
			refusedNames[refused.mock.Name] = struct{}{}
		}
		waitMySQLLiveConsume(ctx, held, refused.mock.Name)
		markMySQLOwnTestIndexConsumed(held, refused.mock.Name)
		if opts.refused == nil {
			opts.refused = make(map[*models.Mock]struct{})
		}
		opts.refused[refused.mock] = struct{}{}
		opts.hasInitOutsideSnap = false
		opts.outsideSnap = nil
		opts.outsideCache = nil
		resp, ok, miss, err = matchCommandWith(ctx, logger, req, db, decodeCtx, noiseEngine, userBodyNoise, opts)
	}
	// A command that missed before the background could answer it asks now
	// whether it is one of the open test's own (integrations.OwnRepeat): one
	// is matched again as it reads the store, with the background hidden, so
	// its miss is diagnosed as one command more than the test recorded, never
	// against the background.
	hidden := miss != nil && integrations.OwnRepeat(db)
	if hidden && err == nil {
		opts.hasInitOutsideSnap = false
		opts.outsideSnap = nil
		opts.outsideCache = nil
		resp, ok, miss, err = matchCommandWith(ctx, logger, req, db, decodeCtx, noiseEngine, userBodyNoise, opts)
	}
	// A store that marked the command's round but could not hold it read
	// nothing for it (integrations.HoldToRound fails closed): the miss says
	// why.
	unheld := integrations.UnheldWhy(db)
	if !ok && (err == nil || errors.Is(err, errConsumeRefused)) && (restaged() || unheld != "") {
		// A consume the hold refused is the restage's miss too.
		err = nil
		if miss == nil {
			miss = &mockMiss{matchPhase: models.MatchPhaseExhausted}
		}
		miss.restaged = true
		miss.nextSteps = restagedCommandNote
		if unheld != "" {
			miss.nextSteps = unheld
		}
		// The held store reads nothing once the staging moved, and an unheld
		// one reads nothing at all, so the pool the command was decided
		// against cannot be read: the report redacts the command whole.
		miss.places = miss.places.or(everyPlace)
		miss.fieldDiffs = miss.places.fieldDiffs(miss.fieldDiffs, "")
	}
	if !ok && err == nil && !restaged() && unheld == "" && !whoServeRefused {
		// Compute read/write classification lazily only on miss so normal
		// hits pay zero SQL-parsing cost.
		isWrite := mysqlCommandIsWrite(req, decodeCtx)
		// Repeated plain READ inside an open test (never a WRITE or locking
		// SELECT FOR UPDATE / FOR SHARE, allowed inside a transaction such as
		// autocommit=0 SQLAlchemy / Spring @Transactional): answer with this
		// test's own last ALREADY-SPENT matching recording (a1,a2,a3,a3 and
		// a1,a1 before start-up boot) before consulting cold-cache or
		// read-through. ownRepeats runs the full strict matcher against this
		// test's own recordings, so unrecorded keys still miss strictly.
		if !isWrite && integrations.ExactServing(held) && mysqlExactMatching(held) && !integrations.IsOutsideTest(held) {
			// Door (b): if this exact LIVE call was already answered by an own
			// recording in this open test, return its last live answer ahead of
			// any start-up copy or spent look-alike (Point 18).
			if liveResp, seen := lookupMySQLLiveAnswered(ctx, held, req, decodeCtx); seen && liveResp != nil {
				return bindPreparedStmtResponse(logger, logger != nil && logger.Core().Enabled(zap.DebugLevel), req, liveResp, decodeCtx), true, nil, nil
			}
			// Door (c): allow an equal start-up copy to answer a plain READ
			// before any spent look-alike (passing the real isWrite=false to
			// OwnRepeatCall so worker-scope recordings stay hidden).
			if hidden {
				startupDb := integrations.OwnRepeatCall(held, call, isWrite, func() bool { return true })
				startupOpts := opts
				startupOpts.refused = nil
				startupOpts.hasInitOutsideSnap = false
				startupOpts.outsideSnap = nil
				startupOpts.outsideCache = nil
				startupOpts.exactOnly = true
				startupOpts.checkSpentExactOwn = nil
				if sResp, sOK, _, sErr := matchCommandWith(ctx, logger, req, startupDb, decodeCtx, noiseEngine, userBodyNoise, startupOpts); sErr == nil && sOK {
					return sResp, true, nil, nil
				}
			}
			// Door (d) fallback: a repeated drifted plain READ with no exact
			// own or equal start-up copy answers with the last spent matching
			// own recording.
			if sg, hasSG := held.(integrations.StagingGenerations); hasSG && (miss == nil || !miss.ownAuthRefused) {
				if own == nil {
					own = ownCommands.Of(held, commandType(req.PacketBundle))
				}
				var clockReadSQL string
				switch req.Header.Type {
				case comQuery:
					if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
						clockReadSQL = sqlStatementIdentity(qp.Query)
					}
				case comStmtExecute:
					if ep, _ := req.Message.(*mysql.StmtExecutePacket); ep != nil && decodeCtx != nil {
						clockReadSQL = sqlStatementIdentity(decodeCtx.StmtIDToQuery[ep.StatementID])
					}
					if clockReadSQL == "" {
						clockReadSQL = sqlStatementIdentity(req.StoredQuery())
					}
				}
				liveDateKey, hasLiveDate := mysqlLiveDateSlotKey(req, clockReadSQL)
				spentDateAllowed := func(r *models.Mock) bool {
					if !hasLiveDate {
						return true
					}
					servedKey, hasServed := mysqlSpentMockServedDateKey(held, r)
					return !hasServed || servedKey == liveDateKey
				}
				spentParams := -1
				if req.Header.Type == comStmtExecute {
					if ep, _ := req.Message.(*mysql.StmtExecutePacket); ep != nil && decodeCtx != nil {
						if ps := decodeCtx.PreparedStatements[ep.StatementID]; ps != nil {
							spentParams = int(ps.NumParams)
						}
					}
				}
				spentGate := newMySQLMayServeGate(held, req, clockReadSQL, spentParams, userBodyNoise, own)
				if clockReadSQL != "" && mysqlReqHasClockDateOrTime(req, clockReadSQL) {
					var spentOwn []*models.Mock
					for _, r := range own {
						if r != nil && r.Name != "" && sg.MockSpent(r.Name) && len(r.Spec.MySQLResponses) > 0 && !mysqlMockAllRecordedParamsNull(r) && spentDateAllowed(r) {
							spentOwn = append(spentOwn, r)
						}
					}
					if m := pickMySQLSpentOwnClockWithNoise(ctx, held, spentOwn, clockReadSQL, req); m != nil && spentGate.Allow(m) {
						noticeMySQLSpentReadFallbackOnce(logger, held, m.Name, sqlLogShape(clockReadSQL))
						return bindPreparedStmtResponse(logger, logger != nil && logger.Core().Enabled(zap.DebugLevel), req, &m.Spec.MySQLResponses[0], decodeCtx), true, nil, nil
					}
				}
				exactCands, _ := ownExactIndex.allForLive(held, req, decodeCtx)
				repeats := ownRepeatsWithOpts(ctx, req, held, exactCands, decodeCtx, noiseEngine, userBodyNoise, 0, true)
				if len(repeats) == 0 {
					repeats = ownNoiseMarkedRepeats(req, own, decodeCtx, userBodyNoise)
				}
				if len(repeats) > 0 {
					for i := len(repeats) - 1; i >= 0; i-- {
						r := repeats[i]
						if r != nil && r.Name != "" && sg.MockSpent(r.Name) && len(r.Spec.MySQLResponses) > 0 && !mysqlMockAllRecordedParamsNull(r) && spentDateAllowed(r) {
							if !spentGate.Allow(r) {
								continue
							}
							var readSQL string
							switch req.Header.Type {
							case comQuery:
								if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
									readSQL = qp.Query
								}
							case comStmtExecute:
								if ep, _ := req.Message.(*mysql.StmtExecutePacket); ep != nil && decodeCtx != nil {
									readSQL = decodeCtx.StmtIDToQuery[ep.StatementID]
								}
								if readSQL == "" {
									readSQL = req.StoredQuery()
								}
							default:
								readSQL = req.Header.Type
							}
							noticeMySQLSpentReadFallbackOnce(logger, held, r.Name, sqlLogShape(readSQL))
							return bindPreparedStmtResponse(logger, logger != nil && logger.Core().Enabled(zap.DebugLevel), req, &r.Spec.MySQLResponses[0], decodeCtx), true, nil, nil
						}
					}
				}
			}
		}
		allNullLiveExec := req.Header != nil && req.Header.Type == comStmtExecute
		if allNullLiveExec {
			ep, _ := req.Message.(*mysql.StmtExecutePacket)
			allNullLiveExec = mysqlExecAllRecordedParamsNull(ep)
		}
		if !allNullLiveExec && (miss == nil || !miss.ownAuthRefused || miss.ownAuthRefusedField == "database") {
			if ccResp, hit := tryMySQLColdCacheRead(ctx, logger, req, held, decodeCtx, noiseEngine, userBodyNoise, restaged); hit {
				return ccResp, true, nil, nil
			}
			if outside || noiseEngine == nil || !noiseEngine.DetectionEnabled() {
				if brResp, hit := tryMySQLWholeSetExactBareReceiptWrite(ctx, logger, req, held, decodeCtx, outside, restaged); hit {
					return brResp, true, nil, nil
				}
			}
			if !outside && (!outsidePauseRefused || shapeIndexNeverRecorded) && (restaged == nil || !restaged()) && mysqlCommandIsWrite(req, decodeCtx) {
				if own == nil {
					own = ownCommands.Of(held, commandType(req.PacketBundle))
				}
				if gapResp, hit := tryMySQLInTestExactGapWrite(ctx, logger, req, held, decodeCtx, noiseEngine, userBodyNoise, own); hit {
					return gapResp, true, nil, nil
				}
			}
			if (miss == nil || !miss.ownAuthRefused) && !hidden && (miss == nil || (miss.matchPhase != models.MatchPhaseStrict && miss.strictRejected == 0)) {
				if rtResp, hit := tryReadThrough(logger, req, decodeCtx, held); hit {
					return rtResp, true, nil, nil
				}
			}
		}
		if !outside && !mysqlCommandIsWrite(req, decodeCtx) && (miss == nil || !miss.ownAuthRefused) &&
			integrations.ExactServing(held) && mysqlExactMatching(held) && !integrations.MockReplaySession(held) {
			if _, hwResp, hwFromOutside, hasHW := lookupMySQLReadHighWater(held, req, decodeCtx); hasHW && hwFromOutside && hwResp != nil {
				return bindPreparedStmtResponse(logger, logger != nil && logger.Core().Enabled(zap.DebugLevel), req, hwResp, decodeCtx), true, nil, nil
			}
		}
		if outside && integrations.ExactServing(held) && !integrations.MockReplaySession(held) && (restaged == nil || !restaged()) &&
			req.Header != nil && req.Header.Type != comQuery && req.Header.Type != comStmtExecute {
			if asResp, asOK := tryMySQLAppStartRecordedSetMiss(ctx, logger, req, held, decodeCtx, &served); asOK && asResp != nil {
				bindAfter(decodeCtx, req, served)
				if served.mock != nil {
					markMySQLMockServedInReplay(held, served.mock, mysqlCommandIsWrite(req, decodeCtx), true, true)
				}
				if mysqlExactMatching(held) && mysqlOutsideMockRepeatableRead(held, req, decodeCtx, served.mock) {
					noteMySQLOutsideLastRead(held, req, decodeCtx, asResp)
					noteMySQLReadHighWater(held, req, decodeCtx, served.mock, asResp, true)
				}
				decodeCtx.UpdateDatabaseFromCommand(&req.PacketBundle, &asResp.PacketBundle)
				return asResp, true, nil, nil
			}
		}
		if outside && !outsidePauseRefused && !shapeIndexNeverRecorded && mysqlExactMatching(held) && !integrations.MockReplaySession(held) {
			if noiseEngine == nil || !noiseEngine.StrictEnabled() {
				slOpts := opts
				slOpts.outsideSecondLook = true
				slOpts.refused = nil
				if restaged != nil && restaged() {
					slOpts.hasInitOutsideSnap = false
					slOpts.outsideSnap = nil
					slOpts.outsideCache = nil
				}
				slOpts.exactOnly = false
				slOpts.checkSpentExactOwn = nil
				slOpts.checkSpentOwnClockRead = nil
				if slResp, slOK, _, slErr := matchCommandWith(ctx, logger, req, db, decodeCtx, nil, userBodyNoise, slOpts); slErr == nil && slOK {
					bumpMySQLOutsideRefusalEpoch(held)
					bindAfter(decodeCtx, req, served)
					if mysqlCommandIsWrite(req, decodeCtx) {
						if served.mock != nil && !mysqlOutsideWriteBelongsToAnyTest(held, served.mock) {
							noteMySQLOutsideWriteTaker(held, req, decodeCtx, slResp)
						}
					} else if served.mock != nil && mysqlOutsideMockRepeatableRead(held, req, decodeCtx, served.mock) {
						noteMySQLOutsideLastRead(held, req, decodeCtx, slResp)
						if integrations.ExactServing(held) {
							noteMySQLReadHighWater(held, req, decodeCtx, served.mock, slResp, true)
						}
					}
					return slResp, true, nil, nil
				}
				if !mysqlCommandIsWrite(req, decodeCtx) {
					slOpts.outsideSecondLookRepeatLast = true
					if slResp, slOK, _, slErr := matchCommandWith(ctx, logger, req, db, decodeCtx, nil, userBodyNoise, slOpts); slErr == nil && slOK {
						bumpMySQLOutsideRefusalEpoch(held)
						bindAfter(decodeCtx, req, served)
						return slResp, true, nil, nil
					}
				}
			}
			if !mysqlCommandIsWrite(req, decodeCtx) {
				if integrations.ExactServing(held) {
					if _, hwResp, _, hasHW := lookupMySQLReadHighWater(held, req, decodeCtx); hasHW && hwResp != nil {
						return bindPreparedStmtResponse(logger, logger != nil && logger.Core().Enabled(zap.DebugLevel), req, hwResp, decodeCtx), true, nil, nil
					}
				}
				if lastResp := lookupMySQLOutsideLastRead(held, req, decodeCtx); lastResp != nil {
					return bindPreparedStmtResponse(logger, logger != nil && logger.Core().Enabled(zap.DebugLevel), req, lastResp, decodeCtx), true, nil, nil
				}
			}
		}
		if outside && !outsidePauseRefused && !shapeIndexNeverRecorded && integrations.ExactServing(held) && !integrations.MockReplaySession(held) &&
			mysqlCommandIsWrite(req, decodeCtx) && !isMySQLAtAppStart(held) {
			if gapResp := lookupMySQLOutsideWriteGapRepeat(held, req, decodeCtx); gapResp != nil {
				return bindPreparedStmtResponse(logger, logger != nil && logger.Core().Enabled(zap.DebugLevel), req, gapResp, decodeCtx), true, nil, nil
			}
		}
	}
	if miss != nil {
		miss.call = call
		// One command more than the open test recorded: its own recordings
		// of it answered, and the background was hidden from it.
		if !miss.restaged && hidden {
			if own == nil {
				own = ownCommands.Of(held, commandType(req.PacketBundle))
			}
			miss.extraCall = len(ownRepeats(ctx, req, held, own, decodeCtx, noiseEngine, userBodyNoise, 0))
		}
	}
	// Only a command matchCommandWith answered with a recording wrote served.
	bindAfter(decodeCtx, req, served)
	if ok && resp != nil {
		if outside {
			bumpMySQLOutsideRefusalEpoch(held)
		}
		if !outside && served.mock != nil && served.mock.Name != "" &&
			mysqlStoreIsWorkerScope(held, served.mock.Name) &&
			models.ClassifyOutsideCall(served.mock) != models.OutsideCallWrite {
			noteMySQLWorkerInTestServed(held, served.mock.Name)
		}
		if outside && !integrations.MockReplaySession(held) &&
			served.mock != nil && mysqlCommandIsWrite(req, decodeCtx) &&
			!mysqlOutsideWriteBelongsToAnyTest(held, served.mock) {
			noteMySQLOutsideWriteTaker(held, req, decodeCtx, resp)
		}
		if mysqlExactMatching(held) && !integrations.MockReplaySession(held) &&
			mysqlOutsideMockRepeatableRead(held, req, decodeCtx, served.mock) {
			if outside {
				noteMySQLOutsideLastRead(held, req, decodeCtx, resp)
			}
			if integrations.ExactServing(held) {
				noteMySQLReadHighWater(held, req, decodeCtx, served.mock, resp, outside)
			}
		}
		decodeCtx.UpdateDatabaseFromCommand(&req.PacketBundle, &resp.PacketBundle)
	} else if !ok && err == nil && canUseOutsideRefusalCache && hasRefusalKey && !hidden && (restaged == nil || !restaged()) && (miss == nil || !miss.restaged) {
		storeMySQLOutsideRefusal(held, req, decodeCtx, outsideAtAppStart, refusalKey, miss)
	} else if !ok && err == nil && hasInTestRefusalKey && (restaged == nil || !restaged()) && (miss == nil || !miss.restaged) {
		storeMySQLInTestRefusal(held, call, req, decodeCtx, noiseStrict, inTestRefusalKey, inTestRefusalView, miss)
	}
	return resp, ok, miss, err
}

// mysqlOutsideMockRepeatableRead reports whether an outside-of-test read mock
// may repeat its last answer once all copies have been served. Keeping-door
// (session/connection/config/worker) reads remain repeatable; consumable
// per-test delete-door mocks repeat only under exact serving when classified
// as pure read-only queries (never sequence generators like NEXTVAL or
// scoped mock-replay delete-door recordings).
func mysqlOutsideMockRepeatableRead(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext, mock *models.Mock) bool {
	if mock == nil {
		return false
	}
	return mysqlOutsideMockRepeatableReadKnown(mockDb, req, decodeCtx, mock, mysqlCommandIsWrite(req, decodeCtx))
}

func mysqlOutsideMockRepeatableReadKnown(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext, mock *models.Mock, isWrite bool) bool {
	if mock == nil || isWrite {
		return false
	}
	if !isConsumablePerTestMock(mock) || mysqlStoreIsWorkerScope(mockDb, mock.Name) {
		return true
	}
	if !integrations.ExactServing(mockDb) {
		return false
	}
	cls := models.ClassifyOutsideCall(mock)
	if cls == models.OutsideCallRead {
		return true
	}
	if cls == models.OutsideCallWrite || cls == models.OutsideCallCursor {
		return false
	}
	if req.Header != nil && req.Header.Type == comStmtExecute {
		if ep, _ := req.Message.(*mysql.StmtExecutePacket); ep != nil && decodeCtx != nil {
			if q := strings.TrimSpace(decodeCtx.StmtIDToQuery[ep.StatementID]); q != "" {
				probe := &models.Mock{
					Kind: models.MySQL,
					Spec: models.MockSpec{
						MySQLRequests: []mysql.Request{{
							PacketBundle: mysql.PacketBundle{
								Message: &mysql.QueryPacket{Query: q},
							},
						}},
					},
				}
				return models.ClassifyOutsideCall(probe) == models.OutsideCallRead
			}
		}
	}
	return false
}

// filterMySQLOutsideUnownedCands drops nil and test-owned candidates for an
// outside-of-test app-minted read check, placing unused-by-either-ledger
// candidates before already-used ones when multiple candidates exist.
func filterMySQLOutsideUnownedCands(mockDb integrations.MockMemDb, cands []*models.Mock) []*models.Mock {
	needFilter := false
	hasUsed := false
	for _, m := range cands {
		if m == nil || mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
			needFilter = true
			continue
		}
		if len(cands) > 1 && isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) {
			hasUsed = true
		}
	}
	if !needFilter && !hasUsed {
		return cands
	}
	unused := make([]*models.Mock, 0, len(cands))
	var used []*models.Mock
	for _, m := range cands {
		if m == nil || mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
			continue
		}
		if len(cands) > 1 && isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) {
			used = append(used, m)
		} else {
			unused = append(unused, m)
		}
	}
	for i := len(used) - 1; i >= 0; i-- {
		unused = append(unused, used[i])
	}
	return unused
}

// errConsumeRefused is the matcher's error when the store refused the
// consume of the mock it matched.
var errConsumeRefused = errors.New("failed to update matched mock")

// refusedConsume is errConsumeRefused for the copy of a mock whose consume
// the store refused.
type refusedConsume struct{ mock *models.Mock }

func (e *refusedConsume) Error() string { return errConsumeRefused.Error() }
func (e *refusedConsume) Unwrap() error { return errConsumeRefused }

// restagedCommandNote is what a miss says when the replay staged a test set
// again (the next set, or the same set for a replaced agent, which the store
// does not tell apart) after the command's first read of the round, and the
// matcher, held to that read, found nothing to answer it with.
const restagedCommandNote = "keploy replay staged a test set again while it decided this command, so keploy answered it with no recording: a command is never answered with, nor compared with, a recording of a staging made after it began."

type mysqlWindowRevReader interface {
	RevisionByKind(models.Kind) uint64
}

func mysqlWindowRevision(mockDb integrations.MockMemDb) [2]uint64 {
	view := unwrapMySQLViewMockDb(mockDb)
	if view == nil {
		view = mockDb
	}
	var rev, outRev uint64
	if rr, ok := view.(mysqlWindowRevReader); ok && rr != nil {
		rev = rr.RevisionByKind(models.MySQL)
	}
	if r, ok := integrations.OutsidePoolRevision(view, models.MySQL); ok {
		outRev = r
	}
	return [2]uint64{rev, outRev}
}

// matchCommandWith is matchCommand with test options. Primary exact/masked
// disk window keys are queried first; when no recording matched (including
// synthesized DDL OK fallbacks), one coarse key (QC/EC) is checked on disk.
func matchCommandWith(ctx context.Context, logger *zap.Logger, req mysql.Request, mockDb integrations.MockMemDb, decodeCtx *wire.DecodeContext, noiseEngine *mocknoise.Engine, userBodyNoise map[string][]string, opts matchOptions) (*mysql.Response, bool, *mockMiss, error) {
	var localServed servedRecording
	if opts.served == nil {
		opts.served = &localServed
	}
	var localMissLog mysqlMissDebugLog
	opts.missLog = &localMissLog
	emitMissDebug := func(ok bool, err error) {
		if ok || err != nil || !localMissLog.set || logger == nil || !logger.Core().Enabled(zap.DebugLevel) {
			return
		}
		reqType := ""
		if req.Header != nil {
			reqType = req.Header.Type
		}
		switch {
		case localMissLog.closestMock != "":
			logger.Debug("mock miss",
				zap.String("protocol", "MySQL"),
				zap.String("type", reqType),
				zap.String("actual_query", sqlLogShape(localMissLog.actualQuery)),
				zap.String("closest_mock", localMissLog.closestMock),
				zap.String("closest_query", sqlLogShape(localMissLog.closestQuery)))
		case localMissLog.actualQuery != "":
			logger.Debug("mock miss",
				zap.String("protocol", "MySQL"),
				zap.String("type", reqType),
				zap.String("actual_query", sqlLogShape(localMissLog.actualQuery)))
		}
	}
	narrowUsed := false
	narrowSkipPass1Retry := false
	if !opts.skipNarrowWindow {
		opts.narrowWindowUsed = &narrowUsed
		opts.narrowSkipPass1Retry = &narrowSkipPass1Retry
	}
	resp, ok, miss, err := matchCommandWithCore(ctx, logger, req, mockDb, decodeCtx, noiseEngine, userBodyNoise, opts)
	matchedRecording := ok && opts.served.mock != nil
	if !matchedRecording && err == nil && narrowUsed && !opts.skipNarrowWindow {
		// A refusal or miss from a narrowed sub-key list is never final:
		// clear any refusal/eval state set during the narrow pass and retry
		// against the full cohort. Only skip Pass-1 full retry when an unused
		// narrow candidate satisfied every present key & uncovered field with
		// zero rejections/refusals and outsideSecondLook will run next (Pass 2
		// still retries full on any miss).
		refused := (opts.outsidePauseRefused != nil && *opts.outsidePauseRefused) ||
			(opts.shapeIndexNeverRecorded != nil && *opts.shapeIndexNeverRecorded)
		if !narrowSkipPass1Retry || refused || opts.outsideSecondLook || (noiseEngine != nil && noiseEngine.StrictEnabled()) {
			if opts.outsidePauseRefused != nil {
				*opts.outsidePauseRefused = false
			}
			if opts.shapeIndexNeverRecorded != nil {
				*opts.shapeIndexNeverRecorded = false
			}
			if opts.outsideSecondLookEval != nil {
				*opts.outsideSecondLookEval = nil
			}
			*opts.served = servedRecording{}
			fullOpts := opts
			fullOpts.skipNarrowWindow = true
			fullOpts.narrowWindowUsed = nil
			fullOpts.narrowSkipPass1Retry = nil
			resp, ok, miss, err = matchCommandWithCore(ctx, logger, req, mockDb, decodeCtx, noiseEngine, userBodyNoise, fullOpts)
			matchedRecording = ok && fullOpts.served.mock != nil
		}
	}
	shapeFinal := (opts.shapeIndexNeverRecorded != nil && *opts.shapeIndexNeverRecorded) ||
		(opts.outsidePauseRefused != nil && *opts.outsidePauseRefused) ||
		(opts.shapeWindowNarrowed != nil && *opts.shapeWindowNarrowed)
	if matchedRecording || shapeFinal || err != nil || opts.coarseWindowTried || opts.exactOnly || !integrations.WindowKindActive(mockDb, models.MySQL) {
		emitMissDebug(ok, err)
		return resp, ok, miss, err
	}
	coarseKey := liveMySQLCoarseWindowKey(req, decodeCtx)
	if coarseKey == "" {
		emitMissDebug(ok, err)
		return resp, ok, miss, err
	}
	// Hold the open-call window guard across the coarse fallback cohort load
	// and retry so exact-view boundary eviction cannot race with the load or
	// evict the cohort before matchCommandWithCore reads it.
	defer integrations.BeginWindowCall(mockDb)()
	revBefore := mysqlWindowRevision(mockDb)
	if ensureErr := integrations.EnsureWindowCohort(mockDb, models.MySQL, coarseKey); ensureErr != nil {
		return nil, false, nil, ensureErr
	}
	revAfter := mysqlWindowRevision(mockDb)
	coarseGiant := integrations.HasDeferredGiantCohort(mockDb, models.MySQL, coarseKey)
	if revAfter == revBefore && (!coarseGiant || mysqlCoarseKeyHasNoExtraRecordedNames(mockDb, req, decodeCtx, coarseKey)) {
		emitMissDebug(ok, err)
		return resp, ok, miss, err
	}
	retryOpts := opts
	retryOpts.coarseWindowTried = true
	retryOpts.coarseWindowKey = coarseKey
	retryOpts.hasInitOutsideSnap = false
	retryOpts.outsideSnap = nil
	retryOpts.outsideCache = nil
	localMissLog = mysqlMissDebugLog{}
	retryOpts.missLog = &localMissLog
	resp, ok, miss, err = matchCommandWithCore(ctx, logger, req, mockDb, decodeCtx, noiseEngine, userBodyNoise, retryOpts)
	emitMissDebug(ok, err)
	return resp, ok, miss, err
}

func matchCommandWithCore(ctx context.Context, logger *zap.Logger, req mysql.Request, mockDb integrations.MockMemDb, decodeCtx *wire.DecodeContext, noiseEngine *mocknoise.Engine, userBodyNoise map[string][]string, opts matchOptions) (*mysql.Response, bool, *mockMiss, error) {
	// Precompute string constants once (avoid frequent map lookups)
	var (
		sCOM_QUIT       = mysql.CommandStatusToString(mysql.COM_QUIT)
		sCOM_QUERY      = mysql.CommandStatusToString(mysql.COM_QUERY)
		sCOM_STMT_PREP  = mysql.CommandStatusToString(mysql.COM_STMT_PREPARE)
		sCOM_STMT_EXEC  = mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)
		sCOM_STMT_CLOSE = mysql.CommandStatusToString(mysql.COM_STMT_CLOSE)
		sCOM_INIT_DB    = mysql.CommandStatusToString(mysql.COM_INIT_DB)
		sCOM_STATS      = mysql.CommandStatusToString(mysql.COM_STATISTICS)
		sCOM_DEBUG      = mysql.CommandStatusToString(mysql.COM_DEBUG)
		sCOM_PING       = mysql.CommandStatusToString(mysql.COM_PING)
		sCOM_RESET_CONN = mysql.CommandStatusToString(mysql.COM_RESET_CONNECTION)
		sCOM_STMT_RESET = mysql.CommandStatusToString(mysql.COM_STMT_RESET)
		sCOM_STMT_SLD   = mysql.CommandStatusToString(mysql.COM_STMT_SEND_LONG_DATA)
	)

	// Fast path: QUIT always ends the connection cleanly (even if ctx was
	// canceled during shutdown).
	if req.Header.Type == sCOM_QUIT {
		return nil, false, nil, io.EOF
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, false, nil, ctx.Err()
	}

	// Hold the in-flight window guard from before EnsureWindowCohort /
	// pool read until the consume settles or misses so boundary evictions
	// never race with this command.
	defer integrations.BeginWindowCall(mockDb)()

	// Pass-2 unfiltered window backstop: admit any off-heap cohort for this
	// command's {Q, QM, QS} or {E, EM, ES} keys (plus optional QC/EC fallback
	// key) before Pass-1/Pass-2 reads.
	var mysqlWinKeys []string
	var giantMySQL bool
	var exactGiantMySQL bool
	if integrations.WindowKindActive(mockDb, models.MySQL) {
		mysqlWinKeys = liveMySQLWindowKeys(req, decodeCtx)
		if opts.coarseWindowKey != "" {
			mysqlWinKeys = appendKey(mysqlWinKeys, opts.coarseWindowKey)
		} else if opts.exactOnly && len(mysqlWinKeys) > 1 {
			mysqlWinKeys = mysqlWinKeys[:1]
		}
		if len(mysqlWinKeys) > 0 {
			if err := integrations.EnsureWindowCohort(mockDb, models.MySQL, mysqlWinKeys...); err != nil {
				return nil, false, nil, err
			}
			giantMySQL = integrations.HasDeferredGiantCohort(mockDb, models.MySQL, mysqlWinKeys...)
			exactGiantMySQL = integrations.HasDeferredGiantCohort(mockDb, models.MySQL, mysqlWinKeys[0])
		}
	}

	connID := ""
	if v := ctx.Value(models.ClientConnectionIDKey); v != nil {
		if s, ok := v.(string); ok {
			connID = s
		}
	}

	// Current outer-test window. The enterprise agent lax-promotes per-test
	// MySQL data mocks into the SESSION pool (agentStrict is false for a
	// WindowedProxy) and relies on MockManager for strict windowing, so the
	// window-scoped per-test getter (GetPerTestMocksInWindow) typically
	// returns nothing for MySQL and the data mocks arrive via sessionMocks
	// with their ReqTimestampMock intact. To distinguish a mock recorded
	// INSIDE the current test from a stale earlier-test row, we compare each
	// candidate's ReqTimestampMock against [winStart, winEnd] directly.
	//
	// Under exact serving no window narrows a command: the test's mapping
	// says what it is served, no recorded time
	// (integrations.OwnedByOpenTest), and the store reports none
	// (MockManager.CurrentTestWindow). The window is read first and zeroed
	// when exact serving is on, and that order is what makes the pair one
	// state the store was in: exact serving, once on, stays on (MockManager
	// swaps its exact view in and never out), so a window read before it
	// went on, then exact serving read on, is zeroed like a window read
	// after. Read the other way round, a command matched in the instant
	// exact serving begins read it off and then no window, a state the store
	// never held: no recording was the test's own (testsOwn), the
	// transaction's command bound nothing (bindAfter), and its next read was
	// answered from another connection. A window the store still reports
	// under exact serving is zeroed too, so it narrows neither the first
	// pass nor the binding (boundRecording), and the first pass and the full
	// scan agree.
	winStart, winEnd := mockDb.CurrentTestWindow()
	rawExactServing := integrations.ExactServing(mockDb)
	outside := opts.outsideTestView
	useOutsidePool := opts.useOutsidePool
	var outsideSnap *mysqlOutsideSnapshot
	var outsideCache *mysqlOutsideCache
	var outsideAheadMocks []*models.Mock
	var outsideAheadSet map[string]struct{}
	if !opts.outsideSet {
		outsideSnap, outsideCache, outside, useOutsidePool = mysqlOutsidePool(mockDb)
	} else if useOutsidePool {
		if opts.hasInitOutsideSnap && len(mysqlWinKeys) == 0 {
			outsideSnap, outsideCache = opts.outsideSnap, opts.outsideCache
		} else {
			outsideSnap, _, outsideCache = getMySQLOutsideSnapshot(mockDb)
		}
	}
	if useOutsidePool {
		if outsideSnap != nil {
			outsideAheadMocks = outsideSnap.ahead
			outsideAheadSet = outsideSnap.aheadSet
		}
	}
	exactServing := rawExactServing && !outside
	if rawExactServing || useOutsidePool {
		winStart, winEnd = time.Time{}, time.Time{}
	}
	windowActive := !winStart.IsZero() && !winEnd.IsZero()
	windowOwner, _ := mockDb.(integrations.WindowOwnership)
	windowReclaim, _ := mockDb.(integrations.WindowReclaim)
	// edgeOwnedByOpenWindow reports whether the edge rule gives mk to the open
	// window (models.WindowSchedule.EdgeOwner): a plain per-test timed mock
	// placed just outside every recorded window, nearest the open window's
	// edge within models.MockWindowEdgeSkew, which no other rule places.
	edgeOwnedByOpenWindow := func(mk *models.Mock) bool {
		if windowOwner == nil || exactServing || !windowActive {
			return false
		}
		owner, owned := windowOwner.EdgeOwnerWindow(mk)
		return owned && owner.Start.Equal(winStart) && owner.End.Equal(winEnd)
	}
	// mockInCurrentWindow reports whether a mock's recorded request timestamp
	// lies within the active outer-test window, was in flight when the
	// window's test began (sent in the gap before it and answered inside it:
	// integrations.InFlightOwner), or lies just outside every recorded window
	// and belongs to this window by bounded edge skew (edgeOwnedByOpenWindow).
	// When no window is active (initial staging / between tests) every mock is
	// treated as in-window so behaviour matches the pre-fix path.
	mockInCurrentWindow := func(mk *models.Mock) bool {
		if !windowActive {
			return true
		}
		req := mk.Spec.ReqTimestampMock
		if req.IsZero() {
			return true
		}
		if !req.Before(winStart) && !req.After(winEnd) {
			return true
		}
		if integrations.InFlightIntoOpenTest(mockDb, mk) {
			return true
		}
		return edgeOwnedByOpenWindow(mk)
	}
	// pointOwnerRank ranks mk by its place alone (models.PlaceOf; for a
	// MySQL mock its request time): by the smallest recorded window that
	// holds it (models.WindowSchedule.OwnerOf), and outside every window by
	// the edge rule (EdgeOwnerWindow):
	//   0 — the open window owns it, no window owns it, it is undated, or no
	//       windows are seeded
	//   1 — outside every window, the edge rule gives it to the open window
	//   2 — another recorded window owns it
	// When pointOwnerRank returns 0 for a mock inside the open window, no
	// later-starting window contains its place.
	pointOwnerRank := func(mk *models.Mock) int {
		if windowOwner == nil || exactServing || !windowActive {
			return 0
		}
		place := models.PlaceOf(mk)
		if place.IsZero() {
			return 0
		}
		owner, inside, owned := windowOwner.OwnerTestWindow(place)
		if !owned {
			return 0
		}
		if !inside {
			// Outside every window only the edge rule owns a mock, and only
			// one of its shape that no other rule places.
			if owner, owned = windowOwner.EdgeOwnerWindow(mk); !owned {
				return 0
			}
			if owner.Start.Equal(winStart) && owner.End.Equal(winEnd) {
				return 1
			}
			return 2
		}
		if owner.Start.Equal(winStart) && owner.End.Equal(winEnd) {
			return 0
		}
		return 2
	}
	// txAgrees reports whether mk's recorded session status agrees with
	// whether the live connection is currently inside a transaction
	// (decodeCtx.InTx) for non-control commands when exact serving is off.
	// This prevents an in-transaction query (e.g. a transactional read before
	// the connection binds) from stealing a non-transactional read recorded
	// on another connection in the same window, and vice versa.
	liveTxKnown := !exactServing && decodeCtx != nil && txControlOf(req) == txNone
	txAgrees := func(mk *models.Mock) bool {
		if !liveTxKnown {
			return true
		}
		status, known := answeredStatus(mk)
		if !known {
			return true
		}
		return (status&serverStatusInTrans != 0) == decodeCtx.InTx
	}

	// sameStatementOnly is the rule of a fallback under exact serving: a
	// recording that is not a match on the command's statement and every
	// parameter answers it only when it ran the command's own statement.
	// For a COM_QUERY or COM_STMT_PREPARE that is the same text once inline
	// literals are masked (maskSQLLiterals: a COM_QUERY's literals are its
	// parameters), and a COM_QUERY's recording answers only when every
	// literal that differs, by position, and every query attribute the
	// statement reads, by name (readAttributes: the others it is sent with
	// are not compared), is configured or learned noise, comments aside
	// (strictGate.allowsLiterals): with another literal it is the rows of
	// another call. That holds for a recording of the same text too when
	// the statement reads its query attributes (liveReadsAttributes): the
	// text does not hold them, and with another value of one it is another
	// call's rows (another tenant's). A PREPARE's recording answers with
	// another literal: its answer is the statement's metadata, and each
	// EXECUTE of the statement is matched on the live text. For a
	// COM_STMT_EXECUTE it is the same prepared statement
	// (queryExact: sqlStatementIdentity, case-insensitive), which the FIFO
	// candidate is, so no EXECUTE is answered by score; and the FIFO
	// candidate answers only when every parameter that differs is
	// configured or learned noise (strictGate.allowsDrift): with another
	// parameter it is the rows of another call. A recording of another
	// statement of the same shape (getQueryStructure is identifier-blind:
	// another table, other columns), or, for an EXECUTE, of a statement
	// unknown on either side, never answers there: it was served by score,
	// and the app read rows its statement never returned. An EXECUTE
	// recorded without its statement answers with every parameter equal
	// (paramsOnlyMock) only when the command's statement is unknown too:
	// against a known one it may be another statement's rows. Without
	// exact serving those still answer, as before: keploy test's lenient
	// tier. A recording of another statement of another shape never
	// scores, in either mode (matchStmtExecutePacketQueryAware,
	// matchQueryLive).
	isMockReplay := integrations.MockReplaySession(mockDb)
	strictExact := mysqlExactMatching(mockDb) && !opts.outsideSecondLook
	sameStatementOnly := strictExact && (!outside || isMockReplay)
	outsideWriteStrict := strictExact && outside && !isMockReplay &&
		(req.Header.Type == sCOM_QUERY || req.Header.Type == sCOM_STMT_EXEC) &&
		mysqlCommandIsWrite(req, decodeCtx)
	outsideWriteClaimed := false
	outsideChangedPicked := false
	outsideFilterReadPicked := false
	openTestOutsidePauseRefused := false
	skipAutoLearnNoise := false
	autoLearnBorrowedRead := false
	autoLearnAlreadyConsumed := false
	var autoLearnedDrift map[string][]string
	var autoLearnedStampedClone *models.Mock
	var autoLearnEmitNotice func(*zap.Logger)
	var maskedOwnFallbackNotice *models.UncertainAnswerNotice
	var outsideWriteExecNoiseCands []*models.Mock
	var outsideUsedShapeCands []*models.Mock
	var deferredOpenOutQueryCands []*models.Mock
	var deferredOpenOutExecCands []*models.Mock
	var deferredMaskedQueryMock *models.Mock
	var deferredMaskedQueryResp *mysql.Response
	deferredMaskedQueryRefused := false
	deferredMaskedExecRefused := false
	var skippedOwnAuthMock *models.Mock
	var skippedOwnAuthField, skippedOwnAuthRec, skippedOwnAuthLive, skippedOwnAuthQuery string
	var skippedOtherAuthMock *models.Mock
	var skippedOtherAuthField, skippedOtherAuthRec, skippedOtherAuthLive, skippedOtherAuthQuery string
	if opts.probed == nil && decodeCtx != nil {
		if ldb, luser := mysqlLiveDBAndUser(decodeCtx); ldb != "" || luser != "" {
			noteMySQLLiveAuth(mockDb, ldb, luser)
		}
	}
	allowOutsideIdentityJSONStrict := !sameStatementOnly && !opts.exactOnly &&
		(req.Header.Type == sCOM_QUERY || req.Header.Type == sCOM_STMT_EXEC) &&
		mysqlCommandIsWrite(req, decodeCtx)
	isAhead := func(mk *models.Mock) bool {
		if !outside || mk == nil {
			return false
		}
		if useOutsidePool {
			_, hit := outsideAheadSet[mk.Name]
			return hit
		}
		return opts.isAhead != nil && opts.isAhead(mk.Name)
	}
	// testsOwn reports whether an EXECUTE candidate is the open test's own,
	// the one the EXECUTE ranking below prefers to every other recording.
	// While a window is active that is a recording inside it. Under exact
	// serving the window is zeroed (above: the test's mapping says what it is
	// served, no recorded time), and the test's own are its mapping's
	// (integrations.OwnedByOpenTest). Read by the window alone, no
	// recording was the test's own there, and the first recording of the
	// statement whose parameters differ (the FIFO fallback) outranked the one
	// recorded with the command's own parameters: a statement run twice with
	// different parameters was answered with each other's rows, and N
	// connections running it at once all picked the same recording, so all
	// but one were refused.
	testsOwn := func(mk *models.Mock) bool {
		if exactServing {
			return integrations.OwnedByOpenTest(mockDb, mk)
		}
		return windowActive && mockInCurrentWindow(mk)
	}
	// bound is, inside a live transaction, the recording that answered its
	// latest command (the connection rule: connbind.go). An exact match the
	// open test owns that was not recorded on bound's connection after it
	// waits (waitsForBound, read only of the test's own): it answers only
	// when the walk finds no exact match the test owns that was, and
	// outranks every exact match the test does not own, which is a fallback
	// (a COM_QUERY's queryExactMock; an EXECUTE's definitive match the test
	// does not own is one already).
	bound := boundRecording(decodeCtx, winStart, testsOwn)
	waitsForBound := func(mk *models.Mock) bool {
		return bound != nil && !onBound(bound, mk)
	}

	// recordedInATestsWindow reports whether a recording was made inside the
	// window of some recorded test of the set. One made at start-up or
	// between two tests is no test's; one made inside a test's window that
	// is not the open test's own is another test's, which that test's call
	// will want. With no recorded windows (the replay sent none) it reports
	// false, and no recording is told apart.
	// Without exact serving only: under exact serving the view shows no
	// other test's recordings, and what is not the open test's own ranks
	// in the view's order (#4940).
	testWindows, _ := mockDb.(integrations.TestWindows)
	recordedInATestsWindow := func(mk *models.Mock) bool {
		if testWindows == nil || exactServing {
			return false
		}
		inside, _ := testWindows.InRecordedTestWindow(mk.Spec.ReqTimestampMock)
		return inside
	}

	// outsideGapRank ranks a recording made outside every recorded test's
	// window by the gap it was made in, against the gaps the command may
	// fall in, without exact serving: 0 for ownGap, 1 for otherGap, 2 for
	// any other gap (or with no recorded windows). Gap -1 is the app's
	// start-up, gap i the time after test i's window. keploy test keeps a
	// test's window open until it stages the next test, and sends the next
	// test as soon as the previous one is answered, so a command the app
	// made between two tests is usually replayed inside the next test's
	// window: with a window open, ownGap is the gap before it and otherGap
	// the gap after it. With none open, before the first test, both are the
	// app's start-up. The session pool keeps such a recording after it
	// answers, so a request made between every two tests is answered with
	// its own gap's recording, not an earlier gap's, which may hold other
	// rows. A known limit: a command replayed while the window of the test
	// before it is still open (the replay had not yet sent the next test)
	// takes the recording of its request made in the gap before that
	// window when there is one, an earlier gap's; and a command replayed two
	// or more tests after the gap it was made in takes the gap before the
	// open window's, a later gap's, when there is one. The matcher has no
	// event telling these timings apart. When neither gap holds a recording of
	// the request, another gap's answers (the first in the pool's order),
	// still above another test's and the FIFO candidate.
	windowIndex, _ := mockDb.(integrations.RecordedWindowIndex)
	mockAtOrAfterFirstTest := func(mk *models.Mock) bool {
		if mk == nil || mk.Spec.ReqTimestampMock.IsZero() {
			return false
		}
		if testWindows != nil {
			if inside, _ := testWindows.InRecordedTestWindow(mk.Spec.ReqTimestampMock); inside {
				return true
			}
		}
		if windowIndex != nil {
			if gap, known := windowIndex.RecordedWindowIndex(mk.Spec.ReqTimestampMock); known && gap >= 0 {
				return true
			}
		}
		return false
	}
	ownGap, otherGap, gapsKnown := -1, -1, false
	if windowIndex != nil && !exactServing {
		var opened time.Time // zero, before every window: start-up
		if windowActive {
			opened = winStart
		}
		var open int
		open, gapsKnown = windowIndex.RecordedWindowIndex(opened)
		if windowActive {
			ownGap, otherGap = open-1, open
		}
	}
	outsideGapRank := func(mk *models.Mock) int {
		if !gapsKnown {
			return 2
		}
		gap, known := windowIndex.RecordedWindowIndex(mk.Spec.ReqTimestampMock)
		switch {
		case !known:
			return 2
		case gap == ownGap:
			return 0
		case gap == otherGap:
			return 1
		}
		return 2
	}
	pastFirstTest := false
	outsideWindowIdx := -1
	if outside && !windowActive && gapsKnown {
		placer, ok := mockDb.(integrations.RunPlacer)
		if (!ok || placer == nil) && unwrapMySQLRootMockDb(mockDb) != nil {
			placer, ok = unwrapMySQLRootMockDb(mockDb).(integrations.RunPlacer)
		}
		if ok && placer != nil {
			if reached := placer.RunPlace().Reached; reached > 0 {
				pastFirstTest = true
				outsideWindowIdx = (reached - 1) / 2
			}
		}
	}
	isReadCmd := (req.Header.Type == sCOM_QUERY || req.Header.Type == sCOM_STMT_EXEC) &&
		!mysqlCommandIsWrite(req, decodeCtx)
	isOutsideRead := outside && !windowActive && isReadCmd
	var outsideReadHWAt time.Time
	var outsideReadHWFromOutside bool
	var hasOutsideReadHW bool
	if isReadCmd && integrations.ExactServing(mockDb) && mysqlExactMatching(mockDb) && !isMockReplay {
		outsideReadHWAt, _, outsideReadHWFromOutside, hasOutsideReadHW = lookupMySQLReadHighWater(mockDb, req, decodeCtx)
	}
	curPauseIdx, curPauseSched, hasCurPause := integrations.CurrentPauseIndex(mockDb)
	exactReadPauseRank := func(mk *models.Mock) int {
		if !exactServing || !isReadCmd || !hasCurPause || curPauseIdx <= 0 || curPauseSched == nil || mk == nil {
			return 0
		}
		if rp, okRP := integrations.RecordingPauseIndex(curPauseSched, mk); okRP && rp == curPauseIdx {
			return 0
		}
		return 1
	}
	exactBareWritePauseRank := func(mk *models.Mock) int {
		if !rawExactServing || !outside || isReadCmd || !hasCurPause || curPauseSched == nil || mk == nil || len(mk.Spec.MySQLResponses) == 0 {
			return 0
		}
		if !mysqlRespIsBareOKReceipt(&mk.Spec.MySQLResponses[0]) {
			return 0
		}
		if rp, okRP := integrations.RecordingPauseIndex(curPauseSched, mk); okRP && rp == curPauseIdx {
			return 0
		}
		return 1
	}
	outsideGapEffRank := func(mk *models.Mock) int {
		used := outside && mk != nil && mk.Name != "" && isMySQLOutsideMockUsed(mockDb, mk.Name)
		if rawExactServing && outside && !isReadCmd && hasCurPause && curPauseSched != nil && mk != nil &&
			len(mk.Spec.MySQLResponses) > 0 && mysqlRespIsBareOKReceipt(&mk.Spec.MySQLResponses[0]) {
			pr := exactBareWritePauseRank(mk)
			if pr == 0 {
				if !used {
					return 0
				}
				return 2
			}
			if !used {
				return 1
			}
			return 3
		}
		if pastFirstTest && gapsKnown && mk != nil {
			gap, known := windowIndex.RecordedWindowIndex(mk.Spec.ReqTimestampMock)
			if !isReadCmd {
				if !used {
					if known && outsideWindowIdx > 0 && gap == outsideWindowIdx-1 {
						return 0
					}
					if known && gap == outsideWindowIdx {
						return 1
					}
					if known && gap >= 0 {
						return 2
					}
					return 3
				}
				if known && gap == outsideWindowIdx {
					return 4
				}
				if known && outsideWindowIdx > 0 && gap == outsideWindowIdx-1 {
					return 5
				}
				if known && gap >= 0 {
					return 6
				}
				return 7
			}
			if !used {
				if known && gap == outsideWindowIdx {
					return 0
				}
				if known && outsideWindowIdx > 0 && gap == outsideWindowIdx-1 {
					return 2
				}
				if known && gap >= 0 {
					return 4
				}
				return 6
			}
			if known && gap == outsideWindowIdx {
				return 1
			}
			if known && outsideWindowIdx > 0 && gap == outsideWindowIdx-1 {
				return 3
			}
			if known && gap >= 0 {
				return 5
			}
			return 7
		}
		if exactServing && isReadCmd && hasCurPause && curPauseSched != nil && mk != nil {
			pr := exactReadPauseRank(mk)
			if pr == 0 {
				if !used {
					return 0
				}
				return 1
			}
			if !used {
				return 2
			}
			return 3
		}
		if used {
			return 3
		}
		return outsideGapRank(mk)
	}
	isPresentExactRead := func(mk *models.Mock) bool {
		if !isReadCmd || mk == nil {
			return false
		}
		if pastFirstTest && gapsKnown && outside {
			gap, known := windowIndex.RecordedWindowIndex(mk.Spec.ReqTimestampMock)
			return known && gap == outsideWindowIdx
		}
		if exactServing && hasCurPause && curPauseIdx > 0 && curPauseSched != nil {
			rp, okRP := integrations.RecordingPauseIndex(curPauseSched, mk)
			return okRP && rp == curPauseIdx
		}
		return false
	}
	olderExactReadPauseRank := func(mk *models.Mock) int {
		if mk == nil {
			return 3
		}
		if pastFirstTest && gapsKnown && outside {
			gap, known := windowIndex.RecordedWindowIndex(mk.Spec.ReqTimestampMock)
			if known && outsideWindowIdx > 0 && gap == outsideWindowIdx-1 {
				return 0
			}
			if known && gap >= 0 {
				return 1
			}
			return 2
		}
		if exactServing && hasCurPause && curPauseIdx > 0 && curPauseSched != nil {
			if rp, okRP := integrations.RecordingPauseIndex(curPauseSched, mk); okRP && rp == curPauseIdx-1 {
				return 0
			}
			return 1
		}
		return outsideGapRank(mk)
	}
	betterOutsideGapPick := func(curBest *models.Mock, curRank int, cand *models.Mock, candRank int) bool {
		if curBest == nil {
			return true
		}
		if candRank != curRank {
			return candRank < curRank
		}
		if isOutsideRead && isMySQLOutsideMockUsed(mockDb, cand.Name) && isMySQLOutsideMockUsed(mockDb, curBest.Name) {
			return cand.Spec.ReqTimestampMock.After(curBest.Spec.ReqTimestampMock)
		}
		return false
	}
	betterUnownedExactPick := func(curBest *models.Mock, curUsed bool, cand *models.Mock, candUsed bool) bool {
		if curBest == nil {
			return true
		}
		if hasCurPause && curPauseSched != nil {
			if exactServing && isReadCmd {
				curPR := exactReadPauseRank(curBest)
				candPR := exactReadPauseRank(cand)
				if candPR != curPR {
					return candPR < curPR
				}
			} else if rawExactServing && outside && !isReadCmd {
				curPR := exactBareWritePauseRank(curBest)
				candPR := exactBareWritePauseRank(cand)
				if candPR != curPR {
					return candPR < curPR
				}
			}
		}
		if curUsed != candUsed {
			return curUsed && !candUsed
		}
		if curUsed && (isReadCmd || (rawExactServing && outside &&
			len(curBest.Spec.MySQLResponses) > 0 && len(cand.Spec.MySQLResponses) > 0 &&
			mysqlRespIsBareOKReceipt(&curBest.Spec.MySQLResponses[0]) &&
			mysqlRespIsBareOKReceipt(&cand.Spec.MySQLResponses[0]))) {
			if !cand.Spec.ReqTimestampMock.Equal(curBest.Spec.ReqTimestampMock) {
				return cand.Spec.ReqTimestampMock.After(curBest.Spec.ReqTimestampMock)
			}
			return cand.TestModeInfo.SortOrder > curBest.TestModeInfo.SortOrder
		}
		return false
	}

	// pool is the full merged pool, filled on first need. When the in-window
	// pass has read the per-test and connection tiers, they are kept in
	// perTestTier / connectionTier (tiersRead) and only the session tier is
	// read again.
	var pool, perTestTier, startupTier, resSessionTier, connectionTier, windowCandidates []*models.Mock
	tiersRead := false

	// fetchTiers reads the three pools the scan merges. sessionOf is the
	// session-tier read: the whole GetSessionMocks snapshot for the full scan,
	// or its in-window narrowing for the in-window pass.
	//
	// Fetch THREE pools and merge. Under strict-mode default and the
	// post-Phase-2 Lifetime routing, data mocks (tag="mocks" →
	// LifetimePerTest) land in the per-test pool rather than the
	// session pool — pre-unification the whole unfiltered tree
	// contained everything so GetSessionMocks was enough; now we need
	// to explicitly pull per-test mocks too or COM_PING/data queries
	// disappear from the matcher's view.
	//
	// Order: per-test FIRST, session, connection. Per-test mocks are
	// the most specific for the current test and should win ties;
	// session and connection follow as fallbacks for reusable traffic.
	//
	// With tiersRead set (the in-window pass already holds the per-test and
	// connection tiers), only the session tier is read.
	//
	// fetchConnectionTier is the connection tier's read.
	//
	// Unification Phase 2.5: prepared-statement setup mocks are tagged
	// type=connection by the recorder (see handleCommandsV2 in
	// pkg/agent/proxy/integrations/mysql/recorder/record_v2.go) and live in
	// their own per-connID pool. Fetch them explicitly here so
	// buildRecordedPrepIndex can include them; GetConnectionMocks
	// returns an empty slice when no connection-scoped mocks exist, so
	// this is a no-op for apps that don't use PREPARE.
	fetchConnectionTier := func() ([]*models.Mock, error) {
		if connID == "" {
			return nil, nil
		}
		cm, cerr := mockDb.GetConnectionMocks(connID)
		if cerr != nil {
			// Hard-fail for prepared-statement traffic: without the
			// connection pool we can't resolve PREPARE↔EXECUTE pairs
			// and the later "no matching mock" would mask the real
			// root cause. Other command types tolerate the failure
			// (connection pool is advisory for them) — log + continue.
			if req.Header.Type == sCOM_STMT_PREP || req.Header.Type == sCOM_STMT_EXEC {
				utils.LogError(logger, cerr, "failed to get mysql connection mocks", zap.String("connID", connID))
				return nil, fmt.Errorf("failed to get mysql connection mocks for connID %q: %w", connID, cerr)
			}
			logger.Debug("failed to get mysql connection mocks; proceeding without per-connID pool",
				zap.String("connID", connID),
				zap.Error(cerr))
			return nil, nil
		}
		return cm, nil
	}
	fetchTiers := func(sessionOf func() ([]*models.Mock, error)) (perTestMocks, sessionMocks, connectionMocks []*models.Mock, err error) {
		if !tiersRead {
			perTestMocks, err = mockDb.GetPerTestMocksInWindow()
			if err != nil {
				if ctx.Err() != nil {
					return nil, nil, nil, ctx.Err()
				}
				utils.LogError(logger, err, "failed to get per-test mocks")
				return nil, nil, nil, err
			}
		}
		sessionMocks, err = sessionOf()
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, nil, ctx.Err()
			}
			utils.LogError(logger, err, "failed to get session mocks")
			return nil, nil, nil, err
		}

		if !tiersRead {
			if connectionMocks, err = fetchConnectionTier(); err != nil {
				return nil, nil, nil, err
			}
		}
		return perTestMocks, sessionMocks, connectionMocks, nil
	}

	// Merge pools with per-test FIRST so a per-test data query wins over
	// a session-level catch-all when both happen to match. Connection-
	// scoped setups come last so buildRecordedPrepIndex / stmtMocks
	// naturally pick them up without needing a new priority order.
	merge := func(tiers ...[]*models.Mock) []*models.Mock {
		n := 0
		for _, t := range tiers {
			n += len(t)
		}
		out := make([]*models.Mock, 0, n)
		for _, t := range tiers {
			out = append(out, t...)
		}
		return out
	}

	// pool is the full merged pool; loadPool fills it on first need.
	loadPool := func() error {
		if useOutsidePool {
			if !tiersRead {
				var err error
				if connectionTier, err = fetchConnectionTier(); err != nil {
					return err
				}
				tiersRead = true
			}
			perTestTier = outsideAheadMocks
			var orderedPool []*models.Mock
			if sp := outsideSnap.sortedPool(); len(sp) > 0 {
				orderedPool = make([]*models.Mock, 0, len(sp))
				outsideCache.yieldOrdered(mockDb, sp, func(mk *models.Mock) bool {
					orderedPool = append(orderedPool, mk)
					return true
				})
			}
			var activeAhead []*models.Mock
			for _, am := range outsideAheadMocks {
				if am != nil && !outsideCache.isDeleted(am.Name) {
					activeAhead = append(activeAhead, am)
				}
			}
			pool = merge(activeAhead, orderedPool, connectionTier)
			if giantMySQL {
				perTestTier = activeAhead
				if st, sErr := mockDb.GetStartupMocks(); sErr == nil {
					startupTier = st
				}
				if rs, rErr := mockDb.GetSessionScopedMocks(); rErr == nil {
					resSessionTier = rs
				} else {
					resSessionTier = orderedPool
				}
			}
			if len(pool) == 0 && !giantMySQL {
				logger.Debug("the mysql mock pool is empty")
			}
			return nil
		}
		var sessionMocks []*models.Mock
		var err error
		if tiersRead {
			_, sessionMocks, _, err = fetchTiers(mockDb.GetSessionMocks)
		} else {
			perTestTier, sessionMocks, connectionTier, err = fetchTiers(mockDb.GetSessionMocks)
		}
		if err != nil {
			return err
		}
		tiersRead = true // recordedQuery reads these tiers, not a second snapshot
		if giantMySQL {
			if st, sErr := mockDb.GetStartupMocks(); sErr == nil {
				startupTier = st
			}
			if rs, rErr := mockDb.GetSessionScopedMocks(); rErr == nil {
				resSessionTier = rs
			} else {
				resSessionTier = sessionMocks
			}
		}
		pool = merge(perTestTier, sessionMocks, connectionTier)
		// An empty pool is no error: it is loaded (non-nil, so never read
		// again for this command), the scan below finds no candidate, and the
		// command is answered as it is against a pool holding only mocks it
		// cannot match: a control statement, a SEND_LONG_DATA, a STMT_RESET or
		// an unrecorded PREPARE by its synthesized answer, anything else by
		// the no_mocks miss. It was an error that did not wrap
		// models.ErrNoMockMatched: the connection was dropped, the proxy
		// dropped the error too, and the test that sent the command passed
		// with no miss. The pool is empty, for one, when a connection
		// outlives the mocks its handshake was served from: the pool was
		// replaced by one holding no mock at all.
		if len(pool) == 0 {
			logger.Debug("the mysql mock pool is empty")
		}
		return nil
	}
	// readTiers reads the per-test and connection tiers, once per command.
	readTiers := func() error {
		if tiersRead {
			return nil
		}
		var err error
		perTestTier, _, connectionTier, err = fetchTiers(func() ([]*models.Mock, error) { return nil, nil })
		if err != nil {
			return err
		}
		tiersRead = true
		return nil
	}
	inWindowOnly := func(mocks []*models.Mock) []*models.Mock {
		out := make([]*models.Mock, 0, 8)
		for _, mk := range mocks {
			if mockInCurrentWindow(mk) {
				out = append(out, mk)
			}
		}
		return out
	}

	// liveStatement is the incoming statement stripped of its inert leading
	// comment — the same identity matchQueryLive compares on. It is the
	// yardstick for nearestMock below, and a live PREPARE's key in
	// preparedIndex.
	// liveReadsAttributes is whether a live COM_QUERY's statement reads its
	// query attributes (readsQueryAttributes): then a recording of its very
	// text answers under exact serving only when they are equal, or noise
	// (sameStatementOnly).
	liveStatement, liveReadsAttributes := "", false
	switch m := req.Message.(type) {
	case *mysql.QueryPacket:
		liveStatement = sqlStatementIdentity(m.Query)
		liveReadsAttributes = readsQueryAttributes(m.Query)
	case *mysql.StmtPreparePacket:
		liveStatement = sqlStatementIdentity(m.Query)
	case *mysql.StmtExecutePacket:
		// Its prepared statement, for nearestMock only.
		if decodeCtx != nil {
			liveStatement = sqlStatementIdentity(decodeCtx.StmtIDToQuery[m.StatementID])
		}
	}

	// First pass. A scan can stop at a candidate it may serve without looking
	// further, and nothing it gathered before that candidate is used
	// afterwards. When a command can only stop on a candidate of a known part
	// of the pool, a scan of that part alone, in pool order, stops on the same
	// candidate, and the rest of the pool need not be read:
	//
	//   - COM_QUERY and COM_STMT_EXECUTE, while a test window is active, stop
	//     at the first exact match recorded INSIDE the window (queryMatched /
	//     stmtMatched). Their candidates come from the store's window index
	//     (integrations.SessionWindowReader). A COM_STMT_EXECUTE whose window
	//     holds no definitive match is settled by the window too when it holds
	//     a query-exact one: that one is the FIFO fallback ranked above every
	//     other, and the first in pool order is the window's first.
	//   - COM_STMT_PREPARE stops at the first exact match the strict gate
	//     allows, and a recorded PREPARE is exact only when its statement
	//     identity equals the live one; preparedIndex files the session tier's
	//     PREPAREs under their identity.
	//   - COM_STMT_CLOSE serves the best score, the first on a tie, and only
	//     a recorded CLOSE scores at all; preparedIndex files them. A score as
	//     high as a CLOSE can reach ends the scan.
	//
	// Both indexes come from the store (integrations.SessionKeyReader for the
	// second), so a command costs the same at the end of a set as at its
	// start. Lax mode keeps every test's MySQL data mocks in the session pool,
	// and a walk of it for each command made each test cost more than the one
	// before: the total grew with the square of the test count.
	//
	// When the first pass does not settle the command, the verdict is one of
	// the fallbacks, which rank the WHOLE pool in pool order; the scan then
	// runs over the whole pool from clean state, as it always did, reusing
	// what the first pass already computed for its candidates.
	//
	// While no test window is active, COM_QUERY and COM_STMT_EXECUTE are
	// matched through the store's index too, each through its own
	// (queryIndex, executeIndex). That is under exact serving (keploy
	// mock replay), whose store reports no window, and in keploy test only
	// before a set's first test: a test's window is opened as the test is
	// staged and stays open until the next test is staged. Then:
	//
	//   - a COM_QUERY stops at the first exact match the strict gate allows,
	//     and a recorded COM_QUERY is exact only when its statement identity
	//     equals the live one (matchQueryLive). A live COM_QUERY read as an
	//     older keploy read it (readsLegacy) is compared with some recordings
	//     on another identity, and is left to the full scan.
	//   - a COM_STMT_EXECUTE with no window serves, of the candidates whose
	//     query matches its own ignoring case, the first FIFO one (query-exact,
	//     parameters drifted inside noise), else the first definitive one
	//     (query and parameters exact); only a match on the parameters alone,
	//     or a score, can come from a candidate of another query, and they
	//     rank below both. So a pass over the candidates filed under the live
	//     query settles it when it finds either. A recorded EXECUTE's query is
	//     its own (mysql.PacketBundle.StoredQuery) or its PREPARE's in the
	//     pool, which no key of its own can say: while the staged mocks of
	//     the session tier hold an EXECUTE that recorded no query
	//     (keyExecuteUnnamed, looked up through unnamedExecIndex, which
	//     computes no statement identity), the full scan matches it.
	//
	// Under exact serving the per-test tier leads with every mock the open
	// test owns, and the keyed pass walks that tier before the session tier
	// (whole, or, through a store that hands it over one mock at a time,
	// until the command settles): every index here files the test's own mocks under no key (their
	// OwnedKeys), so the keyed walks of the session tier read the staged mocks
	// only, and no command computes a statement identity of the mocks the test
	// owns. An EXECUTE the test owns that recorded no query is read in that
	// tier too, ahead of every staged mock, as the full scan reads it. The
	// staged trees build each index on the first keyed walk that reaches the
	// session tier through it, so that walk computes the keys of its own kind
	// of command alone, once per staging.
	keyReader, _ := mockDb.(integrations.SessionKeyReader)
	origKeyReader := keyReader
	if opts.fullScan || exactGiantMySQL || useOutsidePool {
		keyReader = nil
	}
	windowPass := !opts.fullScan && !useOutsidePool && windowActive &&
		(req.Header.Type == sCOM_QUERY || req.Header.Type == sCOM_STMT_EXEC)
	// liveExec is a live COM_STMT_EXECUTE's statement, as every candidate is
	// compared with it.
	var liveExec liveExecStatement
	liveExecParams := -1
	if act, _ := req.Message.(*mysql.StmtExecutePacket); act != nil && decodeCtx != nil {
		if decodeCtx.StmtIDToQuery != nil {
			liveExec = newLiveExecStatement(strings.TrimSpace(decodeCtx.StmtIDToQuery[act.StatementID]))
		}
		if prep := decodeCtx.PreparedStatements[act.StatementID]; prep != nil {
			liveExecParams = int(prep.NumParams)
		}
	}
	if req.Header.Type == sCOM_QUERY || req.Header.Type == sCOM_STMT_EXEC {
		whoSQL := liveStatement
		whoParams := -1
		if req.Header.Type == sCOM_STMT_EXEC {
			whoSQL = liveExec.query
			if whoSQL == "" {
				whoSQL = strings.TrimSpace(req.StoredQuery())
			}
			whoParams = liveExecParams
		}
		whoOutcome, whoMock, whoErr := tryMySQLWhoServe(
			ctx, logger, req, whoSQL, whoParams, mockDb, decodeCtx,
			noiseEngine, userBodyNoise, testsOwn, outside, opts,
		)
		if whoErr != nil {
			return nil, false, nil, whoErr
		}
		switch whoOutcome {
		case integrations.WhoServeRefuse:
			if outside && opts.outsidePauseRefused != nil {
				*opts.outsidePauseRefused = true
			}
			if opts.shapeIndexNeverRecorded != nil {
				*opts.shapeIndexNeverRecorded = true
			}
			if opts.whoServeRefused != nil {
				*opts.whoServeRefused = true
			}
			return nil, false, &mockMiss{
				matchPhase: models.MatchPhaseStrict,
				why:        "no recording matched live WHO identifier",
			}, nil
		case integrations.WhoServeServe:
			if whoMock != nil && len(whoMock.Spec.MySQLResponses) > 0 {
				if opts.served != nil {
					*opts.served = servedRecording{mock: whoMock, own: !outside && testsOwn != nil && testsOwn(whoMock), window: winStart}
				}
				whoDebugOn := logger != nil && logger.Core().Enabled(zap.DebugLevel)
				return bindPreparedStmtResponse(logger, whoDebugOn, req, &whoMock.Spec.MySQLResponses[0], decodeCtx), true, nil, nil
			}
		}
	}
	// scanKey is the key the keyed pass reads the session tier under, and
	// scanIndex the index that files it.
	scanKey, scanIndex := "", preparedIndex
	execFallbackKey := ""
	execParamKey := ""
	execParamSkipKey := ""
	keyedExecParam := false
	switch req.Header.Type {
	case sCOM_STMT_PREP:
		scanKey = keyPrepare + liveStatement
	case sCOM_STMT_CLOSE:
		scanKey = keyClose
	case sCOM_QUERY:
		if qp, _ := req.Message.(*mysql.QueryPacket); !windowActive && qp != nil && !readsLegacy(qp) {
			scanKey, scanIndex = queryIndexKey(liveStatement), queryIndex
		}
	case sCOM_STMT_EXEC:
		if !windowActive && liveExec.identity != "" && keyReader != nil {
			unnamed := false
			if err := keyReader.RangeSessionMocksWithKey(unnamedExecIndex, keyExecuteUnnamed, func(*models.Mock) bool {
				unnamed = true
				return false
			}); err == nil && !unnamed {
				stmtFold := foldKey(liveExec.identity)
				execKey := keyExecute + stmtFold
				scanKey, scanIndex = execKey, executeIndex
				if act, _ := req.Message.(*mysql.StmtExecutePacket); act != nil && !liveExec.readsAttributes && len(userBodyNoise) == 0 {
					if pk, ok := executeParamKey(stmtFold, executeOwnParameters(act, liveExecParams)); ok {
						execParamKey = pk
						execParamSkipKey = executeParamSkipKey(stmtFold)
						execFallbackKey = execKey
					}
				}
			}
		}
	}
	keyedPass := keyReader != nil && scanKey != ""
	// outsideKeyedPass uses the OutsidePoolRevision-cached per-command index
	// so start-up and gap calls do not scan or merge a large pool per call.
	outsideScanKey, outsideIdxKind := "", mysqlOutsideIdxNone
	if useOutsidePool && !opts.fullScan && !exactGiantMySQL && (!giantMySQL || !opts.outsideSecondLook) && outsideSnap != nil {
		switch req.Header.Type {
		case sCOM_STMT_PREP:
			outsideScanKey, outsideIdxKind = keyPrepare+liveStatement, mysqlOutsideIdxPrepared
		case sCOM_STMT_CLOSE:
			outsideScanKey, outsideIdxKind = keyClose, mysqlOutsideIdxPrepared
		case sCOM_QUERY:
			if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil && !readsLegacy(qp) {
				outsideScanKey, outsideIdxKind = liveStatement, mysqlOutsideIdxQuery
			}
		case sCOM_STMT_EXEC:
			if liveExec.identity != "" && !outsideSnap.hasUnnamedExec(outsideCache) {
				outsideScanKey, outsideIdxKind = keyExecute+foldKey(liveExec.identity), mysqlOutsideIdxExecute
			}
		}
	}
	outsideKeyedPass := outsideScanKey != ""
	// keyedExec is the keyed pass of a COM_STMT_EXECUTE (no window is active).
	keyedExec := (keyedPass || outsideKeyedPass) && req.Header.Type == sCOM_STMT_EXEC
	firstPass := windowPass || keyedPass || outsideKeyedPass
	// walkErr is what the keyed walk of the session tier failed with, if it
	// failed.
	var walkErr error
	var candidates iter.Seq[*models.Mock]
	var sbPrepPreNeverRecorded bool
	var gate *strictGate
	var shapeBucketServed *models.Mock
	var shapeBucketNoConsume bool
	var narrowPlan *mysqlNarrowPlan
	var narrowUsedUnion bool
	var narrowPreUnused []*models.Mock
	var narrowPreUsed []*models.Mock
	var skipGiantExactForNarrow bool
	narrowGiantEligible := exactGiantMySQL || (req.Header != nil && req.Header.Type == sCOM_QUERY && giantMySQL)
	if !mysqlNarrowProbeDisabled.Load() && narrowGiantEligible && outside && isMySQLAtAppStart(mockDb) &&
		!opts.skipNarrowWindow && !opts.fullScan && !opts.wholeWalk &&
		opts.probed == nil && opts.examined == nil && len(userBodyNoise) == 0 && bound == nil {
		preVerifyNarrow := func() {
			plan := mysqlBuildNarrowPlan(mockDb, req, decodeCtx)
			if plan == nil {
				return
			}
			sg, hasSG := mockDb.(integrations.StagingGenerations)
			isUsedName := func(name string) bool {
				if !outside || name == "" {
					return false
				}
				return isMySQLOutsideUsedByEitherLedger(mockDb, name) || (hasSG && sg.MockSpent(name))
			}
			if u, d, isUnion, okAll := plan.loadVerified(mockDb, decodeCtx, startupTier, resSessionTier, isUsedName); okAll {
				narrowPlan = plan
				narrowUsedUnion = isUnion
				narrowPreUnused = u
				narrowPreUsed = d
				skipGiantExactForNarrow = true
			}
		}
		if opts.exactOnly {
			if req.Header.Type == sCOM_STMT_EXEC {
				if anyExact, _ := mysqlSetExactRecordedMatchForDB(mockDb, req, decodeCtx); !anyExact {
					skipGiantExactForNarrow = true
				} else {
					preVerifyNarrow()
				}
			}
		} else if strictExact || req.Header.Type == sCOM_QUERY {
			preVerifyNarrow()
		}
	}
	fullPoolCandidates := func() iter.Seq[*models.Mock] {
		if giantMySQL {
			return func(yield func(*models.Mock) bool) {
				if sbPrepPreNeverRecorded {
					if outside && opts.outsidePauseRefused != nil {
						*opts.outsidePauseRefused = true
					}
					if opts.shapeIndexNeverRecorded != nil {
						*opts.shapeIndexNeverRecorded = true
					}
					for _, mk := range perTestTier {
						if !yield(mk) {
							return
						}
					}
					for _, mk := range connectionTier {
						if !yield(mk) {
							return
						}
					}
					return
				}
				perTestYielded := false
				skipGiantShapeBucket := narrowPlan != nil && !opts.exactOnly
				if !skipGiantShapeBucket && !opts.fullScan && !opts.wholeWalk && opts.probed == nil && opts.examined == nil && (strictExact || opts.outsideSecondLook) {
					// Adapter Rule 4: always try own-test recordings before any
					// ShapeBucketIndex claim on the outside/worker cohort.
					for _, mk := range perTestTier {
						if !yield(mk) {
							return
						}
					}
					perTestYielded = true
					sbSQL := liveStatement
					sbParams := -1
					if req.Header.Type == sCOM_STMT_EXEC {
						sbSQL = liveExec.identity
						sbParams = liveExecParams
					}
					sbRes := tryMySQLShapeBucketGiant(
						ctx, logger, mockDb, gate, req, sbSQL, sbParams, liveReadsAttributes,
						decodeCtx, noiseEngine, userBodyNoise, opts, outside,
						startupTier, resSessionTier, mysqlWinKeys,
					)
					switch sbRes.outcome {
					case mysqlShapeBucketNeverRecorded:
						if outside && opts.outsidePauseRefused != nil {
							*opts.outsidePauseRefused = true
						}
						if opts.shapeIndexNeverRecorded != nil {
							*opts.shapeIndexNeverRecorded = true
						}
						for _, mk := range connectionTier {
							if !yield(mk) {
								return
							}
						}
						return
					case mysqlShapeBucketRefused:
						if opts.outsidePauseRefused != nil {
							*opts.outsidePauseRefused = true
						}
						for _, mk := range connectionTier {
							if !yield(mk) {
								return
							}
						}
						return
					case mysqlShapeBucketServed:
						if sbRes.served != nil {
							shapeBucketServed = sbRes.served
							shapeBucketNoConsume = sbRes.noConsume
							if opts.shapeWindowNarrowed != nil {
								*opts.shapeWindowNarrowed = true
							}
							return
						}
					case mysqlShapeBucketNarrowed:
						if opts.shapeWindowNarrowed != nil {
							*opts.shapeWindowNarrowed = true
						}
						for _, mk := range sbRes.candidates {
							if mk != nil && !yield(mk) {
								return
							}
						}
						for _, mk := range connectionTier {
							if !yield(mk) {
								return
							}
						}
						return
					}
				}
				skipGiantStream := false
				if req.Header.Type == sCOM_QUERY && !opts.fullScan && !opts.wholeWalk &&
					opts.probed == nil && opts.examined == nil && (strictExact || opts.outsideSecondLook) {
					var curSLEval *mysqlOutsideSecondLookEval
					if opts.outsideSecondLookEval != nil {
						curSLEval = *opts.outsideSecondLookEval
					}
					var tmpLive liveQuery
					skipGiantStream = canFastRejectGiantMySQLQuery(
						mockDb, req, liveStatement, &tmpLive, liveReadsAttributes,
						mysqlCommandIsWrite(req, decodeCtx), decodeCtx, userBodyNoise,
						opts.outsideSecondLook, curSLEval, mysqlWinKeys,
					)
				} else if req.Header.Type == sCOM_STMT_EXEC && !opts.fullScan && !opts.wholeWalk &&
					opts.probed == nil && opts.examined == nil {
					if opts.exactOnly {
						if anyExact, _ := mysqlSetExactRecordedMatchForDB(mockDb, req, decodeCtx); !anyExact {
							skipGiantStream = true
						}
					} else if strictExact || opts.outsideSecondLook {
						skipGiantStream = canFastRejectGiantMySQLExec(
							mockDb, req, liveExec.identity, liveExec.readsAttributes,
							liveExecParams, mysqlCommandIsWrite(req, decodeCtx),
							decodeCtx, userBodyNoise, opts.outsideSecondLook, mysqlWinKeys,
						)
					}
				}
				if !skipGiantStream && !opts.fullScan && !opts.wholeWalk &&
					opts.probed == nil && opts.examined == nil && (strictExact || opts.outsideSecondLook) {
					structSQL := liveStatement
					if req.Header.Type == sCOM_STMT_EXEC {
						structSQL = liveExec.identity
					}
					if mysqlGiantStructOnlyNoCandidate(mockDb, req, structSQL, decodeCtx, mysqlWinKeys, userBodyNoise) {
						skipGiantStream = true
						if opts.shapeIndexNeverRecorded != nil {
							*opts.shapeIndexNeverRecorded = true
						}
					}
				}
				sg, hasSG := mockDb.(integrations.StagingGenerations)
				isGiantOutsideUsedName := func(name string) bool {
					if !outside || name == "" {
						return false
					}
					return isMySQLOutsideUsedByEitherLedger(mockDb, name) || (hasSG && sg.MockSpent(name))
				}
				isGiantOutsideUsed := func(mk *models.Mock) bool {
					if mk == nil {
						return false
					}
					return isGiantOutsideUsedName(mk.Name)
				}
				if !perTestYielded {
					for _, mk := range perTestTier {
						if !yield(mk) {
							return
						}
					}
				}
				// Yield unused startup mocks strictly before session mocks
				// (exact parity with MockManager.GetSessionMocks, never
				// interleaving startup's independent SortOrder space with
				// m.unfiltered). Outside a test, defer already-used resident
				// mocks until after unused off-heap recordings (matching
				// OutsideTestPool unused-first order).
				seenStartup := make(map[*models.Mock]struct{}, len(startupTier))
				seenResident := make(map[string]struct{}, len(startupTier)+len(resSessionTier))
				var deferredUsed []*models.Mock
				for _, mk := range startupTier {
					if mk == nil {
						continue
					}
					seenStartup[mk] = struct{}{}
					if mk.Name != "" {
						seenResident[mk.Name] = struct{}{}
					}
					if narrowPlan != nil && ((narrowUsedUnion && !narrowPlan.matchesUnion(mk, decodeCtx)) || (!narrowUsedUnion && !narrowPlan.matches(mk, decodeCtx))) {
						continue
					}
					if isGiantOutsideUsed(mk) {
						deferredUsed = append(deferredUsed, mk)
						continue
					}
					if !yield(mk) {
						return
					}
				}
				if skipGiantStream {
					for _, rm := range resSessionTier {
						if rm == nil {
							continue
						}
						if _, dup := seenStartup[rm]; dup {
							continue
						}
						if !yield(rm) {
							return
						}
					}
					for _, mk := range connectionTier {
						if !yield(mk) {
							return
						}
					}
					for _, mk := range deferredUsed {
						if !yield(mk) {
							return
						}
					}
					return
				}
				unusedRes := make([]*models.Mock, 0, len(resSessionTier))
				for _, rm := range resSessionTier {
					if rm == nil {
						continue
					}
					if _, dup := seenStartup[rm]; dup {
						continue
					}
					if rm.Name != "" {
						seenResident[rm.Name] = struct{}{}
					}
					if narrowPlan != nil && ((narrowUsedUnion && !narrowPlan.matchesUnion(rm, decodeCtx)) || (!narrowUsedUnion && !narrowPlan.matches(rm, decodeCtx))) {
						continue
					}
					if isGiantOutsideUsed(rm) {
						deferredUsed = append(deferredUsed, rm)
						continue
					}
					unusedRes = append(unusedRes, rm)
				}
				si := 0
				stopped := false
				betweenRan := false
				orderLess := func(a, b *models.Mock) bool {
					if a == nil || b == nil {
						return a != nil
					}
					if a.TestModeInfo.SortOrder != b.TestModeInfo.SortOrder {
						return a.TestModeInfo.SortOrder < b.TestModeInfo.SortOrder
					}
					return a.TestModeInfo.ID < b.TestModeInfo.ID
				}
				yieldRemainingAndResidentUsed := func() bool {
					betweenRan = true
					for ; si < len(unusedRes); si++ {
						if !yield(unusedRes[si]) {
							stopped = true
							return false
						}
					}
					for _, dm := range deferredUsed {
						if !yield(dm) {
							stopped = true
							return false
						}
					}
					return true
				}
				// Partition off-heap streaming by metadata name before decode:
				// phase 1 decodes only unused off-heap mocks while saving the
				// exact uint32 global indexes of used off-heap entries (4 bytes
				// each, zero decoded mock buffering), then yields remaining
				// unused residents and resident used mocks, and phase 2 decodes
				// only those deferred indexes so each off-heap mock is decoded
				// at most once. When narrowPlan was pre-verified, yield directly
				// from the already-loaded slices with zero second disk read.
				if narrowPlan != nil {
					if opts.narrowWindowUsed != nil {
						*opts.narrowWindowUsed = true
					}
					for _, om := range narrowPreUnused {
						for si < len(unusedRes) && orderLess(unusedRes[si], om) {
							rm := unusedRes[si]
							si++
							if !yield(rm) {
								stopped = true
								break
							}
						}
						if stopped {
							break
						}
						if !yield(om) {
							stopped = true
							break
						}
					}
					if !stopped {
						if !yieldRemainingAndResidentUsed() {
							stopped = true
						}
					}
					if !stopped {
						for _, om := range narrowPreUsed {
							if !yield(om) {
								stopped = true
								break
							}
						}
					}
					if opts.narrowSkipPass1Retry != nil &&
						!narrowUsedUnion &&
						len(narrowPreUnused) > 0 &&
						!opts.outsideSecondLook && mysqlExactMatching(mockDb) && !integrations.MockReplaySession(mockDb) {
						*opts.narrowSkipPass1Retry = true
					}
				} else {
					fallbackChunkSize := 64
					relStreamSlot, slotOK := integrations.AcquireShapeScanStreamSlot(ctx, mockDb, models.MySQL, 4)
					if !slotOK {
						if ctx != nil && ctx.Err() != nil {
							walkErr = ctx.Err()
							return
						}
					} else {
						defer relStreamSlot()
					}
					if err := integrations.StreamWindowOffHeapCohortPartitioned(
						mockDb,
						models.MySQL,
						mysqlWinKeys,
						fallbackChunkSize,
						isGiantOutsideUsedName,
						func(chunk []*models.Mock) bool {
							for _, om := range chunk {
								if om == nil {
									continue
								}
								if om.Name != "" {
									if _, dup := seenResident[om.Name]; dup {
										continue
									}
								}
								for si < len(unusedRes) && orderLess(unusedRes[si], om) {
									rm := unusedRes[si]
									si++
									if !yield(rm) {
										stopped = true
										return false
									}
								}
								if !yield(om) {
									stopped = true
									return false
								}
							}
							return true
						},
						yieldRemainingAndResidentUsed,
						func(chunk []*models.Mock) bool {
							for _, om := range chunk {
								if om == nil {
									continue
								}
								if om.Name != "" {
									if _, dup := seenResident[om.Name]; dup {
										continue
									}
								}
								if !yield(om) {
									stopped = true
									return false
								}
							}
							return true
						},
					); err != nil {
						walkErr = err
						return
					}
				}
				if stopped {
					return
				}
				if !betweenRan && !yieldRemainingAndResidentUsed() {
					return
				}
				for _, mk := range connectionTier {
					if !yield(mk) {
						return
					}
				}
			}
		}
		return slices.Values(pool)
	}
	windowReader, hasWindowReader := mockDb.(integrations.SessionWindowReader)
	ranger, ranges := mockDb.(integrations.PerTestRanger)
	ptKeyRanger, hasPTKeyRanger := mockDb.(integrations.PerTestKeyRanger)
	pass1UsedExactOwnOnly := false
	pass1OwnMatchedFirst := false
	makeKeyedCandidates := func(index *integrations.MockIndex, key string, tryExecParam bool) iter.Seq[*models.Mock] {
		pass1UsedExactOwnOnly = false
		pass1OwnMatchedFirst = false
		return func(yield func(*models.Mock) bool) {
			stopped := false
			usedOwnedOnly := false
			if exactServing && !outside {
				var owned []*models.Mock
				var hasOwned bool
				if sr, okSR := mockDb.(integrations.SharedReads); okSR {
					owned, hasOwned = sr.OwnedUnanswered()
				}
				if strictExact && !opts.fullScan && !opts.wholeWalk && opts.probed == nil &&
					len(userBodyNoise) == 0 && (noiseEngine == nil || !noiseEngine.DetectionEnabled()) &&
					(req.Header.Type != sCOM_STMT_EXEC || tryExecParam) &&
					(!hasOwned || len(owned) > 3) {
					if exactOwn, okExact := ownExactIndex.unspentForLive(mockDb, req, decodeCtx); okExact &&
						(len(exactOwn) > 0 || len(owned) == 0) {
						usedOwnedOnly = true
						pass1UsedExactOwnOnly = len(exactOwn) > 0
						sg, hasSG := mockDb.(integrations.StagingGenerations)
						// When the live call matches the very next unanswered
						// own recording in recorded order and the store exposes
						// PerTestRanger, read that single next mock through the
						// ranger so PerTestRanger observers see the 1-mock read.
						if ranges && len(exactOwn) > 0 && hasOwned && len(owned) > 0 && exactOwn[0] == owned[0] {
							pass1OwnMatchedFirst = true
							var firstYielded *models.Mock
							if err := ranger.RangePerTestMocksInWindow(func(mk *models.Mock) bool {
								firstYielded = mk
								stopped = !yield(mk)
								return false
							}); err != nil {
								walkErr = err
								return
							}
							if !stopped {
								for _, mk := range exactOwn {
									if mk == nil || mk == firstYielded || (hasSG && mk.Name != "" && sg.MockSpent(mk.Name)) {
										continue
									}
									if stopped = !yield(mk); stopped {
										break
									}
								}
							}
						} else {
							for _, mk := range exactOwn {
								if mk == nil || (hasSG && mk.Name != "" && sg.MockSpent(mk.Name)) {
									continue
								}
								if stopped = !yield(mk); stopped {
									break
								}
							}
						}
					}
				}
				if !usedOwnedOnly && hasOwned {
					usedOwnedOnly = true
					if ranges {
						limit := len(owned)
						seen := 0
						if limit > 0 {
							if err := ranger.RangePerTestMocksInWindow(func(mk *models.Mock) bool {
								if !testsOwn(mk) {
									return false
								}
								seen++
								stopped = !yield(mk)
								return !stopped && seen < limit
							}); err != nil {
								walkErr = err
								return
							}
						}
					} else {
						for _, mk := range owned {
							if stopped = !yield(mk); stopped {
								break
							}
						}
					}
				}
			}
			if !usedOwnedOnly {
				if ranges {
					if err := ranger.RangePerTestMocksInWindow(func(mk *models.Mock) bool {
						stopped = !yield(mk)
						return !stopped
					}); err != nil {
						walkErr = err
						return
					}
				} else {
					for _, mk := range perTestTier {
						if stopped = !yield(mk); stopped {
							break
						}
					}
				}
			}
			if stopped {
				return
			}
			walkIndex, walkKey := index, key
			if tryExecParam && execParamKey != "" {
				hasExecHit := false
				if err := keyReader.RangeSessionMocksWithKey(executeIndex, execFallbackKey, func(*models.Mock) bool {
					hasExecHit = true
					return false
				}); err != nil {
					walkErr = err
					return
				}
				if !hasExecHit && usedOwnedOnly && hasPTKeyRanger {
					if err := ptKeyRanger.RangePerTestMocksWithKey(executeIndex, execFallbackKey, func(mk *models.Mock) bool {
						if testsOwn(mk) {
							return true
						}
						hasExecHit = true
						return false
					}); err != nil {
						walkErr = err
						return
					}
				}
				if !hasExecHit {
					// No session or worker mocks exist for this statement; skip straight
					// to connectionTier without building executeParamIndex.
					walkIndex = nil
				} else {
					hasSkip := false
					if err := keyReader.RangeSessionMocksWithKey(executeParamIndex, execParamSkipKey, func(*models.Mock) bool {
						hasSkip = true
						return false
					}); err != nil {
						hasSkip = true
					}
					if !hasSkip && usedOwnedOnly && hasPTKeyRanger {
						if err := ptKeyRanger.RangePerTestMocksWithKey(executeParamIndex, execParamSkipKey, func(mk *models.Mock) bool {
							if testsOwn(mk) {
								return true
							}
							hasSkip = true
							return false
						}); err != nil {
							hasSkip = true
						}
					}
					if !hasSkip {
						hasParamHit := false
						if err := keyReader.RangeSessionMocksWithKey(executeParamIndex, execParamKey, func(*models.Mock) bool {
							hasParamHit = true
							return false
						}); err == nil && hasParamHit {
							walkIndex, walkKey = executeParamIndex, execParamKey
							keyedExecParam = true
						} else if usedOwnedOnly && hasPTKeyRanger {
							if err := ptKeyRanger.RangePerTestMocksWithKey(executeParamIndex, execParamKey, func(mk *models.Mock) bool {
								if testsOwn(mk) {
									return true
								}
								hasParamHit = true
								return false
							}); err == nil && hasParamHit {
								walkIndex, walkKey = executeParamIndex, execParamKey
								keyedExecParam = true
							}
						}
					}
				}
			}
			if walkIndex != nil {
				var seenYielded map[*models.Mock]struct{}
				if err := keyReader.RangeSessionMocksWithKey(walkIndex, walkKey, func(mk *models.Mock) bool {
					if usedOwnedOnly && hasPTKeyRanger && mk != nil {
						if seenYielded == nil {
							seenYielded = make(map[*models.Mock]struct{}, 8)
						}
						seenYielded[mk] = struct{}{}
					}
					stopped = !yield(mk)
					return !stopped
				}); err != nil {
					walkErr = err
					return
				}
				if !stopped && usedOwnedOnly && hasPTKeyRanger {
					if err := ptKeyRanger.RangePerTestMocksWithKey(walkIndex, walkKey, func(mk *models.Mock) bool {
						if mk == nil || testsOwn(mk) {
							return true
						}
						if seenYielded != nil {
							if _, dup := seenYielded[mk]; dup {
								return true
							}
						}
						stopped = !yield(mk)
						return !stopped
					}); err != nil {
						walkErr = err
						return
					}
				}
			}
			if stopped {
				return
			}
			for _, mk := range connectionTier {
				if !yield(mk) {
					return
				}
			}
		}
	}
	live := liveQuery{identity: liveStatement}
	outsideKeyedExactMissed := false
	usedOutsideShapePass := false
	var sessionShapeSnap *mysqlOutsideSnapshot
	usedSessionShapePass := false
	var initKeyedPass func() error
	switch {
	case outsideKeyedPass:
		if !tiersRead {
			var err error
			if connectionTier, err = fetchConnectionTier(); err != nil {
				return nil, false, nil, err
			}
			perTestTier = outsideAheadMocks
			tiersRead = true
		}
		singleMock, bucket := outsideSnap.lookup(outsideIdxKind, outsideScanKey, outsideCache)
		outsideKeyedExactMissed = singleMock == nil && len(bucket) == 0
		if outsideKeyedExactMissed && opts.exactOnly && !giantMySQL && outsideSnap != nil && req.Header.Type == sCOM_QUERY &&
			!opts.fullScan && !opts.wholeWalk && opts.probed == nil && opts.examined == nil {
			// Exact-only app-start probe already proved via outsideSnap's O(1)
			// query index that no exact COM_QUERY match exists in RAM; skip
			// walking the full same-shape bucket.
			usedOutsideShapePass = true
			firstPass, windowPass = false, false
			candidates = func(yield func(*models.Mock) bool) {
				for _, mk := range outsideAheadMocks {
					if mk == nil || outsideCache.isDeleted(mk.Name) {
						continue
					}
					if !yield(mk) {
						return
					}
				}
				for _, mk := range connectionTier {
					if !yield(mk) {
						return
					}
				}
			}
			break
		}
		if outsideKeyedExactMissed && !giantMySQL && outsideSnap != nil && req.Header.Type == sCOM_QUERY &&
			!opts.fullScan && !opts.wholeWalk && opts.probed == nil && opts.examined == nil &&
			(strictExact || opts.outsideSecondLook) {
			isWriteCmd := mysqlCommandIsWrite(req, decodeCtx)
			if !live.ready {
				live.fill(liveStatement)
			}
			var shapeMocks []*models.Mock
			var useShape bool
			shapeMocks, useShape = outsideSnap.queryShapeCandidates(
				mockDb, liveStatement, &live, liveReadsAttributes, isWriteCmd,
				true, sameStatementOnly, outsideWriteStrict,
				opts.outsideSecondLook, decodeCtx, userBodyNoise, nil,
			)
			if useShape {
				if len(shapeMocks) > 0 {
					sbRes := tryMySQLShapeBucketRAM(ctx, logger, mockDb, gate, req, liveStatement, -1, liveReadsAttributes, decodeCtx, noiseEngine, userBodyNoise, opts, outside, shapeMocks)
					switch sbRes.outcome {
					case mysqlShapeBucketNeverRecorded:
						shapeMocks = nil
						if outside && opts.outsidePauseRefused != nil {
							*opts.outsidePauseRefused = true
						}
						if opts.shapeIndexNeverRecorded != nil {
							*opts.shapeIndexNeverRecorded = true
						}
					case mysqlShapeBucketRefused:
						shapeMocks = nil
						if opts.outsidePauseRefused != nil {
							*opts.outsidePauseRefused = true
						}
					case mysqlShapeBucketServed:
						if sbRes.served != nil {
							shapeMocks = nil
							shapeBucketServed = sbRes.served
							shapeBucketNoConsume = sbRes.noConsume
						}
					case mysqlShapeBucketNarrowed:
						shapeMocks = sbRes.candidates
					}
				}
				usedOutsideShapePass = true
				firstPass, windowPass = false, false
				candidates = func(yield func(*models.Mock) bool) {
					if shapeBucketServed != nil {
						return
					}
					for _, mk := range outsideAheadMocks {
						if mk == nil || outsideCache.isDeleted(mk.Name) {
							continue
						}
						if !yield(mk) {
							return
						}
					}
					if !outsideCache.yieldOrdered(mockDb, shapeMocks, yield) {
						return
					}
					for _, mk := range connectionTier {
						if !yield(mk) {
							return
						}
					}
				}
				break
			}
		}
		candidates = func(yield func(*models.Mock) bool) {
			for _, mk := range outsideAheadMocks {
				if mk == nil || outsideCache.isDeleted(mk.Name) {
					continue
				}
				if !yield(mk) {
					return
				}
			}
			if singleMock != nil {
				if !outsideCache.isDeleted(singleMock.Name) {
					if !yield(singleMock) {
						return
					}
				}
			} else {
				execBucket := bucket
				exactParamHit := false
				if req.Header.Type == sCOM_STMT_EXEC && len(execBucket) > 0 && outsideSnap != nil && liveExec.identity != "" && !liveExec.readsAttributes {
					if act, okA := req.Message.(*mysql.StmtExecutePacket); okA && act != nil {
						if pk, pkOK := executeParamKey(foldKey(liveExec.identity), executeOwnParameters(act, liveExecParams)); pkOK && pk != "" {
							pSingle, pList := outsideSnap.lookupExecParam(pk)
							if pSingle != nil && !outsideCache.isDeleted(pSingle.Name) {
								execBucket = []*models.Mock{pSingle}
								exactParamHit = true
							} else if len(pList) > 0 {
								execBucket = pList
								exactParamHit = true
							} else if opts.exactOnly && !outsideSnap.hasUnnamedExec(outsideCache) {
								// Exact-only app-start probe already proved in
								// O(1) that no exact (stmt, params) match
								// exists in RAM; avoid scanning the shape bucket.
								execBucket = nil
							}
						}
					}
				}
				if req.Header.Type == sCOM_STMT_EXEC && !exactParamHit && len(execBucket) > 0 && (strictExact || opts.outsideSecondLook) {
					sbRes := tryMySQLShapeBucketRAM(ctx, logger, mockDb, gate, req, liveExec.identity, liveExecParams, false, decodeCtx, noiseEngine, userBodyNoise, opts, outside, execBucket)
					switch sbRes.outcome {
					case mysqlShapeBucketNeverRecorded:
						execBucket = nil
						if outside && opts.outsidePauseRefused != nil {
							*opts.outsidePauseRefused = true
						}
						if opts.shapeIndexNeverRecorded != nil {
							*opts.shapeIndexNeverRecorded = true
						}
					case mysqlShapeBucketRefused:
						execBucket = nil
						if opts.outsidePauseRefused != nil {
							*opts.outsidePauseRefused = true
						}
					case mysqlShapeBucketServed:
						if sbRes.served != nil {
							shapeBucketServed = sbRes.served
							shapeBucketNoConsume = sbRes.noConsume
							return
						}
					case mysqlShapeBucketNarrowed:
						execBucket = sbRes.candidates
					}
				}
				if !outsideCache.yieldOrdered(mockDb, execBucket, yield) {
					return
				}
			}
			for _, mk := range connectionTier {
				if !yield(mk) {
					return
				}
			}
		}
	case keyedPass:
		runKeyedPass := func() error {
			if ranges {
				var err error
				if connectionTier, err = fetchConnectionTier(); err != nil {
					return err
				}
			} else if err := readTiers(); err != nil {
				return err
			}
			pass1ShapeUsed := false
			if exactServing && !isMockReplay && mysqlExactMatching(mockDb) && mockDb.IsTestWindowActive() && !outside && !giantMySQL &&
				strictExact && !opts.exactOnly && !opts.fullScan && !opts.wholeWalk &&
				opts.probed == nil && opts.examined == nil {
				switch req.Header.Type {
				case sCOM_QUERY:
					hasExactHit := ownExactIndex.hasUnspentExact(mockDb, req, decodeCtx)
					if !hasExactHit && scanIndex != nil {
						_ = keyReader.RangeSessionMocksWithKey(scanIndex, scanKey, func(*models.Mock) bool {
							hasExactHit = true
							return false
						})
					}
					if !hasExactHit {
						if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil && !readsLegacy(qp) {
							if sessSnap := getMySQLSessionShapeSnapshot(mockDb, opts.openTestName); sessSnap != nil {
								isWriteCmd := mysqlCommandIsWrite(req, decodeCtx)
								if !live.ready {
									live.fill(liveStatement)
								}
								shapeMocks, useShape := sessSnap.queryShapeCandidates(
									mockDb, liveStatement, &live, liveReadsAttributes, isWriteCmd,
									true, sameStatementOnly, false, false, decodeCtx, userBodyNoise, nil,
								)
								if useShape {
									sessionShapeSnap = sessSnap
									usedSessionShapePass = true
									firstPass, windowPass = false, false
									pass1ShapeUsed = true
									if len(shapeMocks) == 0 {
										mysqlSessionShapeFastRejectCount.Add(1)
									}
									sg, hasSG := mockDb.(integrations.StagingGenerations)
									candidates = func(yield func(*models.Mock) bool) {
										stopped := false
										usedOwnedOnly := false
										if sr, okSR := mockDb.(integrations.SharedReads); okSR {
											if owned, okOwn := sr.OwnedUnanswered(); okOwn {
												usedOwnedOnly = true
												for _, mk := range owned {
													if stopped = !yield(mk); stopped {
														break
													}
												}
											}
										}
										if !usedOwnedOnly {
											if ranges {
												if err := ranger.RangePerTestMocksInWindow(func(mk *models.Mock) bool {
													stopped = !yield(mk)
													return !stopped
												}); err != nil {
													walkErr = err
													return
												}
											} else {
												for _, mk := range perTestTier {
													if stopped = !yield(mk); stopped {
														break
													}
												}
											}
										}
										if stopped {
											return
										}
										ramCands := shapeMocks
										shapeNarrowed := false
										if len(ramCands) > 0 {
											sbRes := tryMySQLShapeBucketRAM(ctx, logger, mockDb, gate, req, liveStatement, -1, liveReadsAttributes, decodeCtx, noiseEngine, userBodyNoise, opts, false, ramCands)
											switch sbRes.outcome {
											case mysqlShapeBucketNeverRecorded:
												ramCands = nil
												if opts.shapeIndexNeverRecorded != nil {
													*opts.shapeIndexNeverRecorded = true
												}
											case mysqlShapeBucketRefused:
												ramCands = nil
												if opts.outsidePauseRefused != nil {
													*opts.outsidePauseRefused = true
												}
											case mysqlShapeBucketServed:
												if sbRes.served != nil {
													shapeBucketServed = sbRes.served
													shapeBucketNoConsume = sbRes.noConsume
													return
												}
											case mysqlShapeBucketNarrowed:
												ramCands = sbRes.candidates
												shapeNarrowed = true
											}
										}
										for _, mk := range ramCands {
											if mk == nil {
												continue
											}
											if hasSG && (!shapeNarrowed || isWriteCmd) && sg.MockSpent(mk.Name) {
												continue
											}
											if !yield(mk) {
												return
											}
										}
										for _, mk := range connectionTier {
											if !yield(mk) {
												return
											}
										}
									}
								}
							}
						}
					}
				case sCOM_STMT_EXEC:
					if liveExec.identity != "" {
						hasOwnExact := ownExactIndex.hasUnspentExact(mockDb, req, decodeCtx)
						hasExecHit := false
						if !hasOwnExact {
							_ = keyReader.RangeSessionMocksWithKey(executeIndex, execFallbackKey, func(*models.Mock) bool {
								hasExecHit = true
								return false
							})
							if !hasExecHit && hasPTKeyRanger {
								_ = ptKeyRanger.RangePerTestMocksWithKey(executeIndex, execFallbackKey, func(mk *models.Mock) bool {
									if testsOwn(mk) {
										return true
									}
									hasExecHit = true
									return false
								})
							}
						}
						if hasExecHit {
							hasExactParamHit := false
							if execParamKey != "" {
								hasSkip := false
								if err := keyReader.RangeSessionMocksWithKey(executeParamIndex, execParamSkipKey, func(*models.Mock) bool {
									hasSkip = true
									return false
								}); err != nil {
									hasSkip = true
								}
								if !hasSkip && hasPTKeyRanger {
									if err := ptKeyRanger.RangePerTestMocksWithKey(executeParamIndex, execParamSkipKey, func(mk *models.Mock) bool {
										if testsOwn(mk) {
											return true
										}
										hasSkip = true
										return false
									}); err != nil {
										hasSkip = true
									}
								}
								if !hasSkip {
									_ = keyReader.RangeSessionMocksWithKey(executeParamIndex, execParamKey, func(*models.Mock) bool {
										hasExactParamHit = true
										return false
									})
									if !hasExactParamHit && hasPTKeyRanger {
										_ = ptKeyRanger.RangePerTestMocksWithKey(executeParamIndex, execParamKey, func(mk *models.Mock) bool {
											if testsOwn(mk) {
												return true
											}
											hasExactParamHit = true
											return false
										})
									}
								}
							}
							if !hasExactParamHit {
								if sessSnap := getMySQLSessionShapeSnapshot(mockDb, opts.openTestName); sessSnap != nil && !sessSnap.hasUnnamedExec(nil) {
									execSingle, execBucket := sessSnap.lookup(mysqlOutsideIdxExecute, keyExecute+foldKey(liveExec.identity), nil)
									if execSingle != nil && len(execBucket) == 0 {
										execBucket = []*models.Mock{execSingle}
									}
									if integrations.WindowKindActive(mockDb, models.MySQL) || len(execBucket) >= int(mysqlShapeBucketMinRAMBucket.Load()) {
										sessionShapeSnap = sessSnap
										usedSessionShapePass = true
										firstPass, windowPass = false, false
										pass1ShapeUsed = true
										sg, hasSG := mockDb.(integrations.StagingGenerations)
										isExecWrite := mysqlCommandIsWrite(req, decodeCtx)
										candidates = func(yield func(*models.Mock) bool) {
											stopped := false
											usedOwnedOnly := false
											if sr, okSR := mockDb.(integrations.SharedReads); okSR {
												if owned, okOwn := sr.OwnedUnanswered(); okOwn {
													usedOwnedOnly = true
													for _, mk := range owned {
														if stopped = !yield(mk); stopped {
															break
														}
													}
												}
											}
											if !usedOwnedOnly {
												if ranges {
													if err := ranger.RangePerTestMocksInWindow(func(mk *models.Mock) bool {
														stopped = !yield(mk)
														return !stopped
													}); err != nil {
														walkErr = err
														return
													}
												} else {
													for _, mk := range perTestTier {
														if stopped = !yield(mk); stopped {
															break
														}
													}
												}
											}
											if stopped {
												return
											}
											ramCands := execBucket
											shapeNarrowed := false
											sbRes := tryMySQLShapeBucketRAM(ctx, logger, mockDb, gate, req, liveExec.identity, liveExecParams, false, decodeCtx, noiseEngine, userBodyNoise, opts, false, ramCands)
											switch sbRes.outcome {
											case mysqlShapeBucketNeverRecorded:
												ramCands = nil
												if opts.shapeIndexNeverRecorded != nil {
													*opts.shapeIndexNeverRecorded = true
												}
											case mysqlShapeBucketRefused:
												ramCands = nil
												if opts.outsidePauseRefused != nil {
													*opts.outsidePauseRefused = true
												}
											case mysqlShapeBucketServed:
												if sbRes.served != nil {
													shapeBucketServed = sbRes.served
													shapeBucketNoConsume = sbRes.noConsume
													return
												}
											case mysqlShapeBucketNarrowed:
												ramCands = sbRes.candidates
												shapeNarrowed = true
											}
											if sbRes.outcome == mysqlShapeBucketSlowPath && len(ramCands) == 0 && usedOwnedOnly && hasPTKeyRanger {
												if err := ptKeyRanger.RangePerTestMocksWithKey(executeIndex, execFallbackKey, func(mk *models.Mock) bool {
													if mk == nil || testsOwn(mk) {
														return true
													}
													if hasSG && isExecWrite && sg.MockSpent(mk.Name) {
														return true
													}
													stopped = !yield(mk)
													return !stopped
												}); err != nil {
													walkErr = err
													return
												}
												if stopped {
													return
												}
											}
											for _, mk := range ramCands {
												if mk == nil {
													continue
												}
												if hasSG && (!shapeNarrowed || isExecWrite) && sg.MockSpent(mk.Name) {
													continue
												}
												if !yield(mk) {
													return
												}
											}
											for _, mk := range connectionTier {
												if !yield(mk) {
													return
												}
											}
										}
									}
								}
							}
						}
					}
				}
			}
			if !pass1ShapeUsed {
				candidates = makeKeyedCandidates(scanIndex, scanKey, execParamKey != "")
			}
			return nil
		}
		if exactServing && sameStatementOnly && !outside && !opts.fullScan && !opts.wholeWalk && opts.probed == nil && !opts.exactOnly &&
			(noiseEngine == nil || !noiseEngine.DetectionEnabled()) &&
			(req.Header.Type == sCOM_STMT_PREP || req.Header.Type == sCOM_STMT_CLOSE ||
				(hasMySQLOwnTestIndex(mockDb) && (req.Header.Type == sCOM_QUERY || (req.Header.Type == sCOM_STMT_EXEC && liveExec.identity != "")))) {
			initKeyedPass = runKeyedPass
		} else if err := runKeyedPass(); err != nil {
			return nil, false, nil, err
		}
	case windowPass && hasWindowReader:
		readStart, readEnd := winStart, winEnd
		if windowOwner != nil && !exactServing {
			readStart = winStart.Add(-models.MockWindowEdgeSkew)
			readEnd = winEnd.Add(models.MockWindowEdgeSkew)
		}
		perTestMocks, sessionMocks, connectionMocks, err := fetchTiers(func() ([]*models.Mock, error) {
			return windowReader.GetSessionMocksInWindow(readStart, readEnd)
		})
		if err != nil {
			return nil, false, nil, err
		}
		perTestTier, connectionTier, tiersRead = perTestMocks, connectionMocks, true
		windowCandidates = merge(inWindowOnly(perTestMocks), inWindowOnly(sessionMocks), inWindowOnly(connectionMocks))
		candidates = slices.Values(windowCandidates)
	default:
		if err := loadPool(); err != nil {
			return nil, false, nil, err
		}
		if windowPass {
			windowCandidates = inWindowOnly(pool)
			candidates = slices.Values(windowCandidates)
		} else {
			candidates = fullPoolCandidates()
		}
	}

	getWindowCandidates := func() []*models.Mock {
		if windowCandidates != nil {
			return windowCandidates
		}
		if pool != nil && windowActive {
			windowCandidates = inWindowOnly(pool)
		}
		return windowCandidates
	}
	// ownerRank extends pointOwnerRank with span ownership (OwnerTestWindowSpan):
	// if another shorter concurrent window overlaps mk's request timestamp, check
	// whether the open window is the smallest window containing mk's full
	// transaction span (for unbound transactional commands) or [Req, Res] span.
	ownerRank := func(mk *models.Mock) int {
		r := pointOwnerRank(mk)
		if r != 2 || windowOwner == nil || exactServing || !windowActive {
			return r
		}
		reqTs := mk.Spec.ReqTimestampMock
		if reqTs.IsZero() {
			return 0
		}
		if liveTxKnown && decodeCtx.InTx && bound == nil {
			if txStart, txEnd, ok := txSpanOf(mk, getWindowCandidates(), winEnd); ok {
				if owner, owned := windowOwner.OwnerTestWindowSpan(txStart, txEnd); owned && owner.Start.Equal(winStart) && owner.End.Equal(winEnd) {
					return 0
				}
			}
		}
		if resTs := mk.Spec.ResTimestampMock; !resTs.IsZero() && resTs.After(reqTs) && !resTs.After(winEnd) {
			if owner, owned := windowOwner.OwnerTestWindowSpan(reqTs, resTs); owned && owner.Start.Equal(winStart) && owner.End.Equal(winEnd) {
				return 0
			}
		}
		return r
	}

	debugOn := logger.Core().Enabled(zapcore.DebugLevel)

	// logged reads the places the miss's report shows the live statement
	// by: every place any recording of the pool redacted (poolPlaces), and
	// any recording of the test that answered a call and so left the pool
	// (answeredPlaces), so a report that names one recording keeps hidden
	// what another recording hid. Read once, by the miss. A pool that
	// cannot be read redacts the command whole (everyPlace): one whose read
	// fails, one a store that could not hold the command to its mark reads
	// nothing of (integrations.UnheldWhy), and one read after the replay
	// staged a test set again under the mark, which the held store reads
	// nothing of (opts.restaged, checked after the read, as a staging moves
	// before it changes what a read shows). No log line reads it: a line
	// shows a statement by its shape alone (sqlLogShape).
	logged := &logPlaces{read: func() redactedPlaces {
		if opts.placesRead != nil {
			*opts.placesRead++
		}
		if useOutsidePool && outsideSnap != nil && pool == nil {
			answered := answeredPlaces(mockDb, winStart)
			if integrations.UnheldWhy(mockDb) != "" || opts.restaged != nil && opts.restaged() {
				return everyPlace
			}
			p := outsideSnap.redactedPlaces().or(answered)
			if len(outsideAheadMocks) > 0 {
				p = p.or(poolPlaces(outsideAheadMocks))
			}
			if len(connectionTier) > 0 {
				p = p.or(poolPlaces(connectionTier))
			}
			if gp, ok := integrations.WindowGlobalPoolMeta(mockDb, models.MySQL).(redactedPlaces); ok {
				p = p.or(gp)
			}
			return p
		}
		if usedSessionShapePass && sessionShapeSnap != nil && pool == nil {
			answered := answeredPlaces(mockDb, winStart)
			if integrations.UnheldWhy(mockDb) != "" || opts.restaged != nil && opts.restaged() {
				return everyPlace
			}
			p := sessionShapeSnap.redactedPlaces().or(answered)
			if len(perTestTier) > 0 {
				p = p.or(poolPlaces(perTestTier))
			} else if ranges {
				_ = ranger.RangePerTestMocksInWindow(func(mk *models.Mock) bool {
					p = p.or(placesOf(mk))
					return true
				})
			}
			if len(connectionTier) > 0 {
				p = p.or(poolPlaces(connectionTier))
			}
			if gp, ok := integrations.WindowGlobalPoolMeta(mockDb, models.MySQL).(redactedPlaces); ok {
				p = p.or(gp)
			}
			return p
		}
		if pool == nil && loadPool() != nil {
			return everyPlace
		}
		answered := answeredPlaces(mockDb, winStart)
		if integrations.UnheldWhy(mockDb) != "" || opts.restaged != nil && opts.restaged() {
			return everyPlace
		}
		p := poolPlaces(pool).or(answered)
		if gp, ok := integrations.WindowGlobalPoolMeta(mockDb, models.MySQL).(redactedPlaces); ok {
			p = p.or(gp)
		}
		return p
	}}
	// The names of every COM_STMT_EXECUTE mock, for the debug log only. It is a
	// pass over the whole pool, so it runs only when the line will be written,
	// and the line is written once per command, not once per candidate.
	if req.Header.Type == sCOM_STMT_EXEC && debugOn && pool == nil {
		if err := loadPool(); err != nil {
			return nil, false, nil, err
		}
	}
	if req.Header.Type == sCOM_STMT_EXEC && debugOn {
		stmtMocks := []string{}
		for idx, mock := range pool {
			if idx&0x3ff == 0 && ctx != nil && ctx.Err() != nil {
				return nil, false, nil, ctx.Err()
			}
			if mock.Kind != models.MySQL {
				continue
			}
			if opts.appStartUnusedOnly && (isMySQLOutsideUsedByEitherLedger(mockDb, mock.Name) ||
				isMySQLMockServedInReplay(mockDb, mock.Name) ||
				mysqlStoreOutsideUsed(mockDb, mock.Name)) {
				continue
			}
			// Skip session-tier config mocks at command-phase — they were
			// matched at handshake. Connection-scoped (prepared-statement
			// setup) mocks are KEPT here so the prepared-statement index
			// below picks them up and executes can match their setups
			// across test-window boundaries.
			if skippedAtCommandPhase(mock) {
				continue
			}
			for _, mockReq := range mock.Spec.MySQLRequests {
				if mockReq.PacketBundle.Header.Type == sCOM_STMT_EXEC {
					stmtMocks = append(stmtMocks, mock.Name)
				}
			}
		}
		logger.Debug("List of com-stmt-execute mocks to match", zap.Strings("mocks", stmtMocks))
	}

	// recordedQuery resolves a recorded statement (the connID its mock
	// recorded, a statement ID) to the query its PREPARE recorded: the first
	// such entry in pool order, what lookupRecordedQuery finds in
	// buildRecordedPrepIndex(pool). The full scan, and a store without the
	// key index, build that index from the pool. Otherwise the entry is found
	// through the tiers, the session tier's through preparedIndex, so no
	// command indexes the whole pool: the per-test and connection tiers are
	// read once, and each statement is looked up once. Under exact serving
	// the open test's own entries are the per-test tier's, which is read
	// first: preparedIndex files the test's mocks under no entry key.
	var (
		prepByConn         map[string][]prepEntry
		tierPrep, connPrep map[prepKey]string
		prepMemo           map[prepKey]string
	)
	recordedQuery := func(connID string, stmtID uint32) (string, error) {
		if useOutsidePool && outsideSnap != nil {
			k := prepKey{connID, stmtID}
			if q, ok := prepMemo[k]; ok {
				return q, nil
			}
			if prepMemo == nil {
				if !tiersRead {
					var err error
					if connectionTier, err = fetchConnectionTier(); err != nil {
						return "", err
					}
					perTestTier = outsideAheadMocks
					tiersRead = true
				}
				tierPrep, connPrep = firstPrepEntries(perTestTier), firstPrepEntries(connectionTier)
				prepMemo = map[prepKey]string{}
			}
			q, found := tierPrep[k]
			if !found {
				singlePrep, bucket := outsideSnap.lookup(mysqlOutsideIdxPrepared, prepEntryKey(connID, stmtID), outsideCache)
				checkPrep := func(mk *models.Mock) bool {
					if c, e, ok := recordedPrepEntry(mk); ok && c == connID && e.statementID == stmtID {
						q, found = e.query, true
						return false
					}
					return true
				}
				if singlePrep != nil {
					if !outsideCache.isDeleted(singlePrep.Name) {
						checkPrep(singlePrep)
					}
				} else {
					outsideCache.yieldOrdered(mockDb, bucket, checkPrep)
				}
				if !found {
					q = connPrep[k]
				}
			}
			prepMemo[k] = q
			return q, nil
		}
		if keyReader == nil {
			if prepByConn == nil {
				if pool == nil {
					if err := loadPool(); err != nil {
						return "", err
					}
				}
				prepByConn = buildRecordedPrepIndex(pool)
			}
			return lookupRecordedQuery(prepByConn, connID, stmtID), nil
		}
		k := prepKey{connID, stmtID}
		if q, ok := prepMemo[k]; ok {
			return q, nil
		}
		if prepMemo == nil {
			if err := readTiers(); err != nil {
				return "", err
			}
			tierPrep, connPrep = firstPrepEntries(perTestTier), firstPrepEntries(connectionTier)
			prepMemo = map[prepKey]string{}
		}
		q, found := tierPrep[k]
		if !found {
			if err := keyReader.RangeSessionMocksWithKey(preparedIndex, prepEntryKey(connID, stmtID), func(mk *models.Mock) bool {
				if c, e, ok := recordedPrepEntry(mk); ok && c == connID && e.statementID == stmtID {
					q, found = e.query, true
					return false
				}
				return true
			}); err != nil {
				return "", err
			}
			if !found {
				q = connPrep[k]
			}
		}
		prepMemo[k] = q
		return q, nil
	}
	// statementQuery is the query a recorded command that names a prepared
	// statement ran: the one the recorder kept on the command
	// (mysql.MetaQuery), or else the one its PREPARE recorded
	// (recordedQuery). "" when neither is in the set: the statement is
	// unknown (see unknownStatements).
	statementQuery := func(recorded *mysql.PacketBundle, connID string, stmtID uint32) (string, error) {
		if q := recorded.StoredQuery(); q != "" {
			return q, nil
		}
		return recordedQuery(connID, stmtID)
	}
	// lostStatements are those of unknown (recorded EXECUTEs whose statement
	// the pool cannot name) whose PREPARE the test set held and lost (keploy
	// #4810: an older keploy's mock prune deleted it). The recorder cannot
	// decode an EXECUTE of a statement whose COM_STMT_PREPARE_OK it did not
	// see on that connection, so every recorded EXECUTE had a PREPARE; the
	// question is whether this set held it. It did when the set holds:
	//   - the connection's handshake (its "config" mock, which no prune
	//     deletes): the connection was recorded from its start in this set,
	//     so every statement it ran was prepared in this set. This is the
	//     pooled connection that kept none of its PREPAREs, because another
	//     connection prepared each of its statements first and the old prune
	//     kept only that first one;
	//   - or a PREPARE of the connection with a lower statement ID: a server
	//     numbers a connection's statements in the order it prepares them, so
	//     this one was prepared after a PREPARE the set kept.
	// A statement prepared in an earlier test set, on a connection a long
	// recording kept open across sets, is neither, and is not counted.
	// Evidence holds only when recorded before the unknown EXECUTE: a
	// connection's handshake and its earlier PREPAREs come before its
	// EXECUTEs. A set that gathers several recordings (the k8s-proxy's smart
	// set) holds connections of different agent runs under the same connID,
	// numbered from 0 by each run, and a later run's handshake or PREPARE
	// says nothing of an earlier run's EXECUTE. A zero time says nothing and
	// is taken.
	var ev *prepEvidenceIndex
	lostStatements := func(unknown []*models.Mock) ([]*models.Mock, error) {
		if ev == nil {
			if pool == nil {
				if err := loadPool(); err != nil {
					return nil, err
				}
			}
			var err error
			if ev, err = buildPrepEvidenceIndex(ctx, pool); err != nil {
				return nil, err
			}
		}
		return ev.findLost(ctx, unknown)
	}

	// Log prepared-statement entry count in debug mode without forcing a full
	// pool load or formatting every prepared statement on each command.
	if (req.Header.Type == sCOM_STMT_PREP || req.Header.Type == sCOM_STMT_EXEC) && debugOn && pool != nil {
		prepCount := 0
		for _, prepEntries := range buildRecordedPrepIndex(pool) {
			prepCount += len(prepEntries)
		}
		logger.Debug("recorded prepEntries", zap.Int("count", prepCount))
	}

	// closeBest is the highest score a COM_STMT_CLOSE candidate can reach (see
	// matchCloseWithQuery): the header, and the statement when the live one is
	// known.
	closeBest := 0
	if req.Header.Type == sCOM_STMT_CLOSE {
		closeBest = 2
		if actClose, _ := req.PacketBundle.Message.(*mysql.StmtClosePacket); actClose != nil && decodeCtx != nil && decodeCtx.StmtIDToQuery != nil &&
			sqlStatementIdentity(strings.TrimSpace(decodeCtx.StmtIDToQuery[actClose.StatementID])) != "" {
			closeBest = 12
		}
	}

	// liveStatementParams is how many of a live COM_STMT_EXECUTE's
	// parameters are its statement's own (its PREPARE_OK's num_params), the
	// rest being query attributes (executeAttributesFrom); -1 when not known.
	// Its strict body holds its own and, when its statement (liveStmtQuery)
	// reads its attributes, the ones it reads, by name
	// (executeBodyParameters).
	liveStatementParams, liveStmtQuery := -1, ""
	if act, _ := req.Message.(*mysql.StmtExecutePacket); act != nil && decodeCtx != nil {
		if prep := decodeCtx.PreparedStatements[act.StatementID]; prep != nil {
			liveStatementParams = int(prep.NumParams)
		}
		liveStmtQuery = liveExec.query
	}

	// Strict-enforcement gate (see strictGate in schema_noise.go): consulted
	// before a mock may become a match candidate, and accumulates the
	// rejection diagnostics (count / closest mock / field-level diffs) the
	// mismatch report renders on a miss. It also holds the canonical JSON
	// body of the live request the schema-noise engine compares, built only
	// when strict enforcement, the rule of exact serving or detection first
	// reads it.
	gate = newStrictGate(noiseEngine, logger, req.Header.Type, &req.PacketBundle, liveStatementParams, liveStmtQuery, userBodyNoise)
	gate.bodiesBuilt, gate.compared, gate.docsMade = opts.bodiesBuilt, opts.compared, opts.docsMade
	if (sameStatementOnly || outside || opts.outsideSecondLook) && !opts.exactOnly && !isMySQLLearnRound(ctx) && mysqlExactMatching(mockDb) {
		gate.learnedMarkFn = func() *mysqlLearnedMarkContext {
			return newMySQLLearnedMarkContext(mockDb, req, liveStatement, liveStmtQuery, liveStatementParams, decodeCtx, userBodyNoise)
		}
	}
	if sameStatementOnly && !opts.exactOnly && !isMySQLLearnRound(ctx) {
		switch req.Header.Type {
		case sCOM_QUERY:
			if qp, ok := req.Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
				qText := qp.Query
				gate.shapeNoiseFn = func() map[string][]string {
					id := sqlStatementIdentity(qText)
					if id == "" {
						return nil
					}
					return lookupMySQLShapeReqBodyNoise(mockDb, comQuery, maskSQLLiterals(id), nil)
				}
			}
		case sCOM_STMT_EXEC:
			if liveExec.identity != "" {
				stmtKey := foldKey(liveExec.identity)
				gate.shapeNoiseFn = func() map[string][]string {
					return lookupMySQLShapeReqBodyNoise(mockDb, comStmtExecute, stmtKey, nil)
				}
			}
		}
	}
	if opts.eagerBody {
		gate.liveRequestBody()
	}
	// fallbacks are a COM_STMT_EXECUTE's FIFO and score candidates, gated
	// after the walk, in the selection's rank (execFallbacks).
	var strictExecFallback func(*models.Mock) bool
	if allowOutsideIdentityJSONStrict {
		strictExecFallback = func(m *models.Mock) bool {
			return gate.allowsOutsideIdentityJSONAppMinted(ctx, mockDb, m)
		}
	}
	fallbacksGiantCap := 0
	if giantMySQL {
		fallbacksGiantCap = 256
	}
	fallbacks := execFallbacks{gate: gate, sameStatementOnly: sameStatementOnly || outsideWriteStrict, testsOwn: testsOwn, ownerRank: ownerRank, strictAllowFallback: strictExecFallback, eager: opts.eagerGate, giantCap: fallbacksGiantCap}

	var (
		// Score-based candidate tracking. Every non-definitive matcher returns
		// a similarity score for its candidate; the trio below carries the best
		// one seen so far across the whole pool scan:
		//   maxMatchedCount — highest similarity score so far; a later
		//                     candidate replaces the pick only with a
		//                     STRICTLY higher score.
		//   matchedResp     — the response of that best-scoring candidate;
		//                     this is what gets served when no definitive
		//                     (exact) match is found anywhere in the pool.
		//   matchedMock     — the mock owning matchedResp; consumed/updated
		//                     via updateMock once selected.
		maxMatchedCount      int
		matchedResp          *mysql.Response
		matchedMock          *models.Mock
		queryMatched         bool
		stmtMatched          bool
		maskedQueryOwnCands  []maskedQueryCand
		maskedQueryPoolCands []maskedQueryCand
		matchedQueryUsedMask bool
		matchedExecUsedMask  bool
		maskedExecOwnCands   []maskedExecCand
		maskedExecPoolCands  []maskedExecCand
		closeExactMatch      bool
		initDbExactMatch     bool
		initDbKnownPair      bool
		initDbUnclearReason  string
		initDbRecSchema      string
		initDbLiveSchema     string
		initDbOptsReady      bool
		initDbOpts           dynamicval.Options
		initDbTableMem       *dynamicval.TableNamePairMemory
		bestPartialMock      *models.Mock // closest non-exact match for diff reporting
		bestPartialQuery     string       // query of the closest partial match

		// Reporting-only closeness, tracked SEPARATELY from the score above.
		// The score is a correctness signal — a candidate that is not the same
		// statement must score 0 and never be served — but the mismatch report
		// still has to name the nearest recorded query. Without this split, a
		// pool where every candidate scores 0 reports closest_mock="", which
		// query.go renders as "REPLAY-ORPHAN: mock NEVER RECORDED for this
		// query". That message sends the reader looking for a recording bug
		// when the recording is present and merely drifted.
		nearestMock   *models.Mock
		nearestQuery  string
		nearestPrefix int

		// COM_STMT_EXECUTE FIFO fallback: when the live bound parameters
		// match NO recorded mock for the same prepared query (e.g. an
		// INSERT-then-SELECT read-back of a replay-generated uuid that
		// exists in no recorded parameter), we must NOT serve an arbitrary
		// same-shape row by score/first-wins. Instead we serve the next
		// UNCONSUMED per-test mock for that exact query in RECORDED ORDER.
		// Because per-test data mocks are consumed via DeleteFilteredMock
		// and the pool is iterated in recorded SortOrder, the FIRST
		// query-exact per-test mock encountered here is exactly that next
		// unconsumed row. We track the in-window candidate (preferred) and
		// an any-tier candidate (used only if no in-window per-test mock
		// exists for the query, and no recording with the command's
		// parameters, defExecMock, either) separately so a stale
		// earlier-test read-back mock living in the startup/session tier
		// cannot win over the current test's own in-window row. The walk
		// lists them in fallbacks, which picks them after it
		// (fallbacks.windowPick, fallbacks.anyPick).

		// defExecResp/defExecMock hold a definitive (query+params exact)
		// COM_STMT_EXECUTE match that is NOT an in-window per-test mock
		// (i.e. it lives in the startup/session/connection tier). Used only
		// when no in-window definitive match exists, so a genuinely unique
		// reusable read still resolves while an in-window row always wins.
		// It ranks above the any-tier FIFO candidate (fallbacks.anyPick).
		// defExecMock is one recorded outside every recorded test's window
		// (at start-up or between two tests): the first of the best
		// outsideGapRank, so the one of the command's own gap. Under exact
		// serving, or with no recorded windows, it is the first one.
		// defExecMockTest is the first one recorded inside another test's
		// window (recordedInATestsWindow), which ranks below it: it is the
		// answer of that test's own call. The first, in recorded order,
		// is an earlier test's left over by its replay, where a later
		// test's is the one its own call, still to come, will want.
		defExecResp     *mysql.Response
		defExecMock     *models.Mock
		defExecRank     int
		defExecUsed     bool
		defExecRespTest *mysql.Response
		defExecMockTest *models.Mock
		defExecTestUsed bool

		// paramsOnly*: a definitive match on bound parameters alone, of a
		// recorded EXECUTE whose statement the set cannot name (its PREPARE
		// is not in the pool and it records no query; see
		// matchStmtExecutePacketQueryAware). Its statement is unknown, so it
		// ranks below a match on the query and every parameter: the in-window
		// one below an in-window exact match (which the scan goes on looking
		// for), the out-of-window one below defExecMock.
		paramsOnlyRespWindow *mysql.Response
		paramsOnlyMockWindow *models.Mock
		paramsOnlyResp       *mysql.Response
		paramsOnlyMock       *models.Mock

		// lostExactOwn*: under exact matching, an older recording whose
		// statement is lost (expectedQuery == "") is treated as unknown, not
		// different: if no recording of the live statement fits and exactly
		// one of the open test's own lost-statement recordings has equal
		// parameters, it answers with one per-set notice; if two fit, refuse.
		lostExactOwnResp  *mysql.Response
		lostExactOwnMock  *models.Mock
		lostExactOwnCount int

		// queryLiteralCands records same-statement COM_QUERY candidates
		// rejected by strictGate.allowsLiterals (or dynamic-table candidates)
		// during the walk so that if no exact or noise-excused candidate
		// matches under sameStatementOnly, JSON key-order or dynamicval
		// excusal can run.
		queryLiteralCands                []*models.Mock
		maskedNullQueryCands             []*models.Mock
		maskedExecOwnFallbackCands       []*models.Mock
		outsideWriteQueryCands           []*models.Mock
		outsideWriteQueryCandsCapped     bool
		outsideSecondLookQueryCands      []*models.Mock
		outsideExecMaskedCands           []*models.Mock
		noiseQueryFallbackMock           *models.Mock
		noiseQueryFallbackCands          []*models.Mock
		prepDynTableCands                []*models.Mock
		execDynTableCands                []*models.Mock
		queryReorderedCands              []*models.Mock
		prepReorderedCands               []*models.Mock
		execReorderedCands               []*models.Mock
		liveQueryLongTextChecked         bool
		liveQueryLongTextKeys            []mysqlLongTextKey
		mockMatchesQueryLongText         func(*models.Mock) bool
		mockMatchesQueryReorderedLongTxt func(*models.Mock) bool
		liveExecLongTextChecked          bool
		liveExecLongTextKeys             []mysqlLongTextKey
		mockMatchesExecReorderedLongTxt  func(*models.Mock) bool

		// COM_QUERY in-window preference (parity with the COM_STMT_EXECUTE
		// branch from #4235). A parameterless statement (Spring
		// JdbcTemplate without bind args → COM_QUERY, not a prepared
		// statement) that issues the SAME SQL text across tests but returns
		// a DIFFERENT row each time — e.g. an INSERT read-back
		// "SELECT v FROM kv ORDER BY id DESC LIMIT 1" — records one data
		// mock per call. The matcher used to take the FIRST exact-text
		// match in pool order and (because lax-promoted data mocks live in
		// the reusable session tier and are never consumed by updateMock)
		// served that same first row to every later test. We instead prefer
		// the exact-text match recorded INSIDE the current test window, and
		// keep the first out-of-window exact match only as a fallback for a
		// genuinely reusable single-recording query.
		queryExactResp *mysql.Response
		queryExactMock *models.Mock
		queryExactRank int
		queryExactUsed bool

		// queryUnowned is set at a COM_QUERY's first unused exact match the
		// open test does not own, under exact serving: the walk stops there.
		queryUnowned bool

		// unknownStatements are the COM_STMT_EXECUTE mocks recorded inside
		// the current test window whose statement the pool cannot name: the
		// recorder kept no query on them, and no PREPARE of theirs is in the
		// pool. Only those whose parameters have the live command's shape
		// (sameParameterShape): the others ran another statement. Which of
		// them lost a PREPARE the set once held is settled after the scan
		// (lostStatements).
		unknownStatements []*models.Mock
	)

	// trackNearest remembers the recorded statement closest to the live one.
	// Reporting only: it never makes a mock servable, it only gives the mismatch
	// report something truthful to name.
	//
	// Ranked by longest shared prefix of the comment-stripped statements. Weak
	// on its own (every SELECT shares "SELECT ") but it is the best available
	// ordering, and it only ever decides which query the report NAMES.
	// recordedIdentity is sqlStatementIdentity(recorded) when the comparison
	// already derived it, empty when it did not.
	trackNearest := func(mock *models.Mock, recorded, recordedIdentity string) {
		if liveStatement == "" || recorded == "" {
			return
		}
		if recordedIdentity == "" {
			recordedIdentity = sqlStatementIdentity(recorded)
		}
		if n := commonPrefixLen(liveStatement, recordedIdentity); n > nearestPrefix {
			nearestPrefix, nearestMock, nearestQuery = n, mock, recorded
		}
	}

	// mysqlCandidates counts the MySQL mocks the command phase had available to
	// compare — those that survived the lifetime filter below. It is a coarse
	// measure: a mock whose recorded command type does not match the live
	// request still counts. Incremented AFTER the filter, not before, because
	// counting pre-filter would pad the number shown to the user with
	// handshake/config mocks that were never candidates and would make the
	// "nothing to compare" phase unreachable (one handshake mock would keep the
	// count non-zero).
	mysqlCandidates := 0

	// The live statement's facts, derived on the first comparison and reused for
	// every other candidate (see liveQuery). The live identity is liveStatement.
	// liveLegacy is the same for the live statement as a keploy that did not
	// read query attributes' names read it (mysql.QueryPacket's LegacyQuery),
	// for the COM_QUERYs such a keploy recorded (legacyRecordedQuery).
	var liveLegacy liveQuery

	// evaluated keeps what each candidate's comparison returned during the
	// in-window pass, so the full scan that follows a fruitless one reuses it
	// instead of comparing (and logging) the same candidate twice. Only a scan
	// that can run twice keeps it.
	type evalKey struct {
		mock *models.Mock
		req  int
	}
	type evalResult struct {
		ok    bool
		score int
		// recorded is the recorded statement: its identity for COM_QUERY and
		// COM_STMT_PREPARE, the query its PREPARE recorded for COM_STMT_EXECUTE.
		recorded     string
		queryExact   bool // COM_STMT_EXECUTE's query-exact signal
		usedMask     bool // COM_STMT_EXECUTE matched via mock.Noise masked parameter
		rejectedMask bool // COM_STMT_EXECUTE rejected because a masked parameter was empty
	}
	var evaluated map[evalKey]evalResult
	if firstPass {
		evaluated = make(map[evalKey]evalResult)
	}
	compareQuery := func(mock *models.Mock, reqIdx int, recorded mysql.PacketBundle, getQuery func(mysql.PacketBundle) string) (bool, int, string) {
		key := evalKey{mock, reqIdx}
		if ev, seen := evaluated[key]; seen {
			return ev.ok, ev.score, ev.recorded
		}
		lq := &live
		// A COM_QUERY an older keploy recorded with its query attributes
		// read out of step is compared with the live one read the same way.
		if exp, _ := recorded.Message.(*mysql.QueryPacket); legacyRecordedQuery(exp) {
			if act, _ := req.Message.(*mysql.QueryPacket); readsLegacy(act) {
				if !liveLegacy.ready {
					liveLegacy.fill(act.LegacyQuery)
				}
				lq = &liveLegacy
			}
		}
		lq.noLengthTieBreak = strictExact
		ok, c, id := matchQueryLive(logger, recorded, req.PacketBundle, lq, getQuery)
		if (sameStatementOnly || isAhead(mock)) && !ok && c > 0 && c != scoreQueryLiteralDrift && c != scoreQueryLiteralDrift+1 && !maskedLiteralsEqual(id, lq.maskedLiterals()) {
			if !sameWriteParsedTemplate(id, lq.identity) {
				c = 0
			}
		}
		if firstPass && evaluated != nil {
			evaluated[key] = evalResult{ok: ok, score: c, recorded: id}
		}
		return ok, c, id
	}

	// Iterates the candidates in pool order (unfiltered + connection-scoped)
	// so prepared-statement executes find their setups even when the setup was
	// recorded in a different test's window. See firstPass above for the two
	// passes.
	closeSettled := false
	// execDecided ends a COM_STMT_EXECUTE's walk at a definitive match no
	// later candidate can outrank. With no window open and without exact
	// serving no recording is the open test's own (testsOwn), so no
	// candidate reaches the ranks above the out-of-window definitive match
	// (defExecMock): an own definitive one, an own match on the parameters
	// alone, an own FIFO one. A later definitive match replaces defExecMock
	// only on a strictly better gap rank, so once it holds the best rank
	// outsideGapRank gives (the start-up gap's, or, with no recorded
	// windows, the one rank every recording has) the selection below serves
	// it whatever the rest of the pool holds. That is keploy mock replay's
	// walk without exact serving, and keploy test's before its first test.
	execDecided := false
	decidedGapRank := 2
	if gapsKnown || (exactServing && isReadCmd && hasCurPause) || (rawExactServing && outside && !isReadCmd && hasCurPause) {
		decidedGapRank = 0
	}
	var (
		exactReadCands        []*models.Mock
		exactReadClaimRelease func(committed bool)
		exactReadClaimedMock  *models.Mock
		exactReadCommitted    bool
		exactReadRepeat       bool
	)
	defer func() {
		if exactReadClaimRelease != nil {
			exactReadClaimRelease(exactReadCommitted)
		}
	}()
	addExactReadCand := func(mk *models.Mock) {
		if mk == nil || !isReadCmd {
			return
		}
		if len(exactReadCands) < 256 || isPresentExactRead(mk) {
			exactReadCands = append(exactReadCands, mk)
		}
	}
	betterWaiting := func(curMock *models.Mock, curOnBound, curTxOk bool, curRank, curAuthRank int, candOnBound, candTxOk bool, candRank, candAuthRank int) bool {
		if curMock == nil {
			return true
		}
		if candOnBound != curOnBound {
			return candOnBound
		}
		if candTxOk != curTxOk {
			return candTxOk
		}
		if candRank != curRank {
			return candRank < curRank
		}
		return candAuthRank < curAuthRank
	}
	// commitReclaim commits the reclaim of the best candidate whose path the
	// store takes (integrations.WindowReclaim.CommitWindowReclaim), trying
	// them in betterWaiting's order, the first met first on a tie: a refused
	// path (one the open test holds a step of, or one gone since) leaves the
	// call to the next candidate. Nil when none commits.
	commitReclaim := func(cands []reclaimCand) *models.Mock {
		slices.SortStableFunc(cands, func(a, b reclaimCand) int {
			switch {
			case betterWaiting(b.mock, b.onBound, b.txOk, b.rank, 0, a.onBound, a.txOk, a.rank, 0):
				return -1
			case betterWaiting(a.mock, a.onBound, a.txOk, a.rank, 0, b.onBound, b.txOk, b.rank, 0):
				return 1
			}
			return 0
		})
		for _, c := range cands {
			if _, committed := windowReclaim.CommitWindowReclaim(c.mock, winStart, winEnd); committed {
				return c.mock
			}
		}
		return nil
	}
	decidesOnDefinitive := req.Header.Type == sCOM_STMT_EXEC && !windowActive && !exactServing && !opts.wholeWalk
	reclaimed := false
	// firstExact is the first exact match of the call the walk met in the
	// open window, and firstDeferred whether the ownership rules kept it from
	// answering at once (another window owns it, the edge rule alone gives it
	// the open window, or its recorded transaction status disagrees);
	// scoreTop is the highest score of a drifted candidate
	// the gate let through in the pass that answered. What the store counts of
	// them (integrations.OwnershipTally) says which rule decided the call.
	var (
		firstExact    *models.Mock
		firstDeferred bool
		scoreTop      int
	)
	var (
		exactWindowMatches []*models.Mock
		dmlWindowMatches   []*models.Mock
	)
	if exactServing && sameStatementOnly && !opts.fullScan && !opts.wholeWalk && opts.probed == nil && !opts.exactOnly &&
		(noiseEngine == nil || !noiseEngine.DetectionEnabled()) && len(userBodyNoise) == 0 && len(opts.refused) == 0 && decodeCtx != nil {
		if req.Header.Type == sCOM_STMT_PREP && !readsQueryAttributes(liveStatement) {
			if sp, ok := req.Message.(*mysql.StmtPreparePacket); ok && sp != nil && sp.Query != "" {
				liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
				if ent, hit := lookupMySQLPrepCache(mockDb, liveDB, liveUser, sp.Query); hit {
					if ctx != nil && ctx.Err() != nil {
						return nil, false, nil, ctx.Err()
					}
					if ent.mock.Name == "" || mockDb.MarkMockAsUsed(*ent.mock) {
						responseCopy := &mysql.Response{
							PacketBundle: ent.resp.PacketBundle,
							Payload:      ent.resp.Payload,
						}
						responseCopy = bindPreparedStmtResponse(logger, debugOn, req, responseCopy, decodeCtx)
						stateServed(ctx, ent.mock, &req.PacketBundle, &responseCopy.PacketBundle)
						if opts.served != nil {
							*opts.served = servedRecording{mock: ent.mock, own: false, window: winStart}
						}
						integrations.RecordCallOutcome(mockDb, integrations.CallOutcomeEvent{
							Kind:     models.MySQL,
							Matched:  true,
							MockName: ent.mock.Name,
						})
						return responseCopy, true, nil, nil
					}
				}
			}
		} else if req.Header.Type == sCOM_STMT_CLOSE {
			if ac, ok := req.Message.(*mysql.StmtClosePacket); ok && ac != nil && decodeCtx.StmtIDToQuery != nil {
				if cq := strings.TrimSpace(decodeCtx.StmtIDToQuery[ac.StatementID]); cq != "" {
					liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
					if cm, hit := lookupMySQLCloseCache(mockDb, liveDB, liveUser, cq); hit {
						if ctx != nil && ctx.Err() != nil {
							return nil, false, nil, ctx.Err()
						}
						if cm.Name == "" || mockDb.MarkMockAsUsed(*cm) {
							stateServed(ctx, cm, &req.PacketBundle, nil)
							if opts.served != nil {
								*opts.served = servedRecording{mock: cm, own: false, window: winStart}
							}
							integrations.RecordCallOutcome(mockDb, integrations.CallOutcomeEvent{
								Kind:     models.MySQL,
								Matched:  true,
								MockName: cm.Name,
							})
							return &mysql.Response{}, true, nil, nil
						}
					}
				}
			}
		}
	}
	if exactServing && sameStatementOnly && !opts.fullScan && !opts.wholeWalk && opts.probed == nil && !opts.exactOnly &&
		(noiseEngine == nil || !noiseEngine.DetectionEnabled()) &&
		(req.Header.Type == sCOM_QUERY || req.Header.Type == sCOM_STMT_EXEC) &&
		hasMySQLOwnTestIndex(mockDb) {
		fast := tryMySQLOwnTestIndexFastPath(
			ctx, logger, mockDb, keyReader, req, decodeCtx, gate, &live, liveExec, liveStatementParams,
			liveStatement, liveStmtQuery, execParamKey, execFallbackKey, userBodyNoise, noiseEngine,
			txAgrees, isAhead, opts.refused, bound,
		)
		if fast.repeatResp != nil {
			return fast.repeatResp, true, nil, nil
		}
		fastSQL := liveStatement
		if req.Header.Type == sCOM_STMT_EXEC {
			fastSQL = liveStmtQuery
		}
		if fast.matched && fast.mock != nil && fast.resp != nil &&
			(!sameStatementOnly || fast.exact || !func() bool {
				_, noTest := mysqlSetExactRecordedMatchForDB(mockDb, req, decodeCtx)
				return noTest && !mysqlReqHasClockDateOrTime(req, fastSQL)
			}()) &&
			(!sameStatementOnly || !fast.exact || !mysqlEqualMockNeedsClockCheck(mockDb, req, fastSQL, fast.mock)) {
			if ctx != nil && ctx.Err() != nil {
				return nil, false, nil, ctx.Err()
			}
			if len(mysqlWinKeys) > 0 && fast.mock != nil {
				admitCopy := *fast.mock
				_ = integrations.AdmitWindowMock(mockDb, &admitCopy)
			}
			if integrations.RefusesAnswer(mockDb, fast.mock) {
				return nil, false, nil, &refusedConsume{mock: fast.mock}
			}
			liveGuard := beginMySQLLiveConsume(mockDb, req, decodeCtx, fast.mock, fast.resp)
			liveConsumed := false
			defer func() {
				if liveGuard != nil {
					liveGuard(liveConsumed)
				}
			}()
			if !updateMockWithOutside(ctx, logger, fast.mock, mockDb, nil, nil, false) {
				if liveGuard != nil {
					liveGuard(false)
					liveGuard = nil
				}
				return nil, false, nil, &refusedConsume{mock: fast.mock}
			}
			liveConsumed = true
			if liveGuard != nil {
				liveGuard(true)
				liveGuard = nil
			}
			markMySQLMockServedInReplay(mockDb, fast.mock, fastSQL != "" && !sqlIsReadOnly(fastSQL), false, false)
			markMySQLMockServedByCtx(mockDb, fast.mock.Name, decodeCtx)
			noteMySQLOwnWriteServedWords(mockDb, req, fastSQL, liveStatementParams, fast.mock)
			if fast.usedMask {
				noteMySQLMaskedServe(logger, mockDb, fast.mock.Name)
			}
			if sameStatementOnly && mysqlMockAllRecordedParamsNull(fast.mock) {
				markMySQLOwnTestIndexConsumed(mockDb, fast.mock.Name)
				noticeMySQLAllNullParamsOnce(logger, mockDb, sqlLogShape(liveStmtQuery))
			}
			if len(fast.mock.Noise) > 0 {
				recordMySQLMaskedPairs(mockDb, req, fast.mock, liveExec, liveStatementParams, statementQuery)
			}
			if sameStatementOnly && decodeCtx != nil {
				liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
				qShape := ""
				shapeOnce := func() string {
					if qShape != "" {
						return qShape
					}
					if req.Header.Type == sCOM_QUERY {
						if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
							qShape = sqlLogShape(qp.Query)
						}
					} else {
						qShape = sqlLogShape(liveStmtQuery)
					}
					return qShape
				}
				if liveDB != "" && !strings.EqualFold(strings.TrimSpace(fast.mock.Spec.Metadata["databaseUnknown"]), "true") {
					if recDB := strings.TrimSpace(fast.mock.Spec.Metadata["database"]); recDB != "" && !strings.EqualFold(recDB, liveDB) {
						noticeMySQLSchemaDiffOnce(logger, mockDb, recDB, decodeCtx.Database, shapeOnce())
					}
				}
				if liveUser != "" {
					if _, recUser := mysqlRecordedDBAndUserWithConn(mockDb, fast.mock, true); recUser != "" && recUser != liveUser {
						noticeMySQLUserDiffOnce(logger, mockDb, recUser, liveUser, shapeOnce())
					}
				}
			}
			responseCopy := &mysql.Response{
				PacketBundle: fast.resp.PacketBundle,
				Payload:      fast.resp.Payload,
			}
			written := &responseCopy.PacketBundle
			if wire.IsNoResponseCommand(req.Header.Type) {
				written = nil
			}
			stateServed(ctx, fast.mock, &req.PacketBundle, written)
			if opts.served != nil {
				*opts.served = servedRecording{mock: fast.mock, own: true, window: winStart}
			}
			integrations.RecordCallOutcome(mockDb, integrations.CallOutcomeEvent{
				Kind:     models.MySQL,
				Matched:  true,
				MockName: fast.mock.Name,
			})
			return responseCopy, true, nil, nil
		}
	}
	if initKeyedPass != nil {
		if err := initKeyedPass(); err != nil {
			return nil, false, nil, err
		}
	}
	var giantExactPicked bool
	var giantExactCommitted bool
	if !skipGiantExactForNarrow && exactGiantMySQL && len(mysqlWinKeys) > 0 && !opts.fullScan && !opts.wholeWalk && !opts.outsideSecondLook &&
		opts.probed == nil && opts.examined == nil && !windowActive && (outside || exactServing) &&
		!liveReadsAttributes && len(userBodyNoise) == 0 && bound == nil &&
		(req.Header.Type == sCOM_QUERY || req.Header.Type == sCOM_STMT_EXEC) {
		if req.Header.Type == sCOM_QUERY && !live.ready {
			live.fill(liveStatement)
		}
		liveMasked := ""
		if req.Header.Type == sCOM_QUERY {
			liveMasked = live.maskedLiterals()
		}
		skipGiantExactExec := false
		if req.Header.Type == sCOM_STMT_EXEC && (strictExact || opts.outsideSecondLook) {
			if tryMySQLShapeBucketGiantPreparedNeverRecorded(
				ctx, logger, mockDb, req, liveExec.identity, liveExecParams, liveReadsAttributes,
				decodeCtx, noiseEngine, userBodyNoise, opts, outside,
				startupTier, resSessionTier, mysqlWinKeys,
			) {
				sbPrepPreNeverRecorded = true
			} else if strictExact && mysqlSetHasNoExactExecParamKey(mockDb, req, decodeCtx) {
				skipGiantExactExec = true
			}
		}
		if !sbPrepPreNeverRecorded && !skipGiantExactExec {
			if pickMock, pickResp, pickRelease, ok := tryMySQLGiantExactPick(mysqlGiantExactArgs{
				logger:              logger,
				mockDb:              mockDb,
				origKeyReader:       origKeyReader,
				outsideSnap:         outsideSnap,
				outsideCache:        outsideCache,
				req:                 req,
				decodeCtx:           decodeCtx,
				exactWinKey:         mysqlWinKeys[0],
				liveStatement:       liveStatement,
				liveStmtQuery:       liveStmtQuery,
				liveExec:            liveExec,
				liveExecParams:      liveExecParams,
				liveStatementParams: liveStatementParams,
				liveMasked:          liveMasked,
				outside:             outside,
				exactServing:        exactServing,
				strictExact:         strictExact,
				sameStatementOnly:   sameStatementOnly,
				liveTxKnown:         liveTxKnown,
				liveInTx:            decodeCtx != nil && decodeCtx.InTx,
				pastFirstTest:       pastFirstTest,
				gapsKnown:           gapsKnown,
				outsideWindowIdx:    outsideWindowIdx,
				ownGap:              ownGap,
				otherGap:            otherGap,
				appStartUnusedOnly:  opts.appStartUnusedOnly,
				refused:             opts.refused,
				perTestTier:         perTestTier,
				startupTier:         startupTier,
				resSessionTier:      resSessionTier,
				gate:                gate,
				testsOwn:            testsOwn,
				isAhead:             isAhead,
				txAgrees:            txAgrees,
				waitsForBound:       waitsForBound,
				skippedAtCmdPhase:   skippedAtCommandPhase,
				outsideGapEffRank:   outsideGapEffRank,
				exactReadPauseRank: func(mk *models.Mock) int {
					if r := exactReadPauseRank(mk); r != 0 {
						return r
					}
					return exactBareWritePauseRank(mk)
				},
				compareQuery: compareQuery,
			}); ok {
				defer func() {
					if pickRelease != nil {
						pickRelease(giantExactCommitted)
					}
				}()
				matchedMock = pickMock
				matchedResp = pickResp
				if pickRelease == nil && isReadCmd {
					exactReadRepeat = true
				}
				if req.Header.Type == sCOM_QUERY {
					queryMatched = true
				} else {
					stmtMatched = true
				}
				giantExactPicked = true
			} else if req.Header.Type == sCOM_STMT_EXEC {
				if sk, okSK := mysqlShapeBucketKeyForLive(req, liveExec.identity, liveExecParams, false, false); okSK {
					mysqlMarkShapeBucketPrepWanted(mockDb, sk)
				}
			}
		}
	}
	cmdIsWriteChecked := false
	cmdIsWriteCached := false
	cmdIsWrite := func() bool {
		if !cmdIsWriteChecked {
			cmdIsWriteCached = mysqlCommandIsWrite(req, decodeCtx)
			cmdIsWriteChecked = true
		}
		return cmdIsWriteCached
	}
	for !giantExactPicked {
		// Per-pass waiting and score-ranking state: scoped inside the loop so
		// a full-scan retry always starts clean by construction.
		var (
			queryWaitingResp, execWaitingResp           *mysql.Response
			queryWaitingMock, execWaitingMock           *models.Mock
			queryWaitingOnBound, execWaitingOnBound     bool
			queryWaitingTxOk, execWaitingTxOk           bool
			queryWaitingRank, execWaitingRank           int
			queryWaitingAuthRank, execWaitingAuthRank   int
			queryAuthFallbackResp, execAuthFallbackResp *mysql.Response
			queryAuthFallbackMock, execAuthFallbackMock *models.Mock
			queryAuthFallbackRank, execAuthFallbackRank int
			bestScoreOwn, bestScoreOnBound              bool
			bestScoreTxOk                               bool
			bestScoreRank, bestPartialScore             int
			pingOwnBound, pingOwnOther, pingShared      *models.Mock
		)
		var pingWinStart, pingWinEnd time.Time
		if exactServing {
			if sv, ok := integrations.SequenceViewOf(mockDb); ok && !sv.Start.IsZero() && !sv.End.IsZero() {
				pingWinStart, pingWinEnd = sv.Start, sv.End
			}
		} else if windowActive {
			pingWinStart, pingWinEnd = winStart, winEnd
		}
		pingHasWin := !pingWinStart.IsZero() && !pingWinEnd.IsZero()
		// Point 30: for a READ, when the only unused own recording belongs to
		// ANOTHER known login or database than the one that already answered
		// this live call, return the own repeat before serving the other
		// login's recording. For a WRITE step 3 does not exist, so the other
		// login's unused own recording is served with one notice before refusal.
		readOwnRepeatBeforeOtherAuth := func(cand *models.Mock) (*mysql.Response, bool) {
			if !exactServing || outside || opts.probed != nil || cand == nil || cmdIsWrite() {
				return nil, false
			}
			if !mysqlOwnAuthIsOtherKnown(mockDb, cand, decodeCtx) {
				return nil, false
			}
			entry, seen := lookupMySQLLiveAnsweredEntry(ctx, mockDb, req, decodeCtx)
			if !seen || entry.resp == nil {
				return nil, false
			}
			liveDB, _ := mysqlLiveDBAndUser(decodeCtx)
			candDB, _ := mysqlRecordedDBAndUserWithConn(mockDb, cand, false)
			callInfo := mysqlCallAuthInfo(mockDb, req, decodeCtx)
			diffDB := liveDB != "" && candDB != "" && candDB != liveDB && ((entry.recDB != "" && entry.recDB != candDB) || (entry.recDB == "" && callInfo.multiDB))
			if diffDB {
				return bindPreparedStmtResponse(logger, debugOn, req, entry.resp, decodeCtx), true
			}
			return nil, false
		}
		exactWindowMatches = exactWindowMatches[:0]
		dmlWindowMatches = dmlWindowMatches[:0]
		iterCandidates := candidates
		if opts.outsideSecondLookRepeatLast {
			var rev []*models.Mock
			for mk := range candidates {
				if giantMySQL && len(rev) >= 64 {
					copy(rev, rev[1:])
					rev[len(rev)-1] = mk
				} else {
					rev = append(rev, mk)
				}
			}
			for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
				rev[i], rev[j] = rev[j], rev[i]
			}
			iterCandidates = slices.Values(rev)
		}
		var slEval *mysqlOutsideSecondLookEval
		slIsWriteCmd := false
		if opts.outsideSecondLook && mysqlExactMatching(mockDb) &&
			(req.Header.Type == sCOM_QUERY || req.Header.Type == sCOM_STMT_EXEC) {
			slSQL := liveStatement
			if req.Header.Type == sCOM_STMT_EXEC {
				slSQL = liveStmtQuery
			}
			slIsWriteCmd = cmdIsWrite()
			if opts.outsideSecondLookEval != nil && *opts.outsideSecondLookEval != nil &&
				(*opts.outsideSecondLookEval).isWrite == slIsWriteCmd &&
				(*opts.outsideSecondLookEval).liveSQL == slSQL {
				slEval = *opts.outsideSecondLookEval
			} else {
				slEval = newMySQLOutsideSecondLookEval(mockDb, req, slSQL, liveStatementParams, decodeCtx, slIsWriteCmd)
				slEval.userBodyNoise = userBodyNoise
				if opts.outsideSecondLookEval != nil {
					*opts.outsideSecondLookEval = slEval
				}
			}
		}
		outsideUsedWriteSkip := outside && rawExactServing && !integrations.MockReplaySession(mockDb) &&
			!isMySQLOutsideStrictBypassed(mockDb) &&
			(req.Header.Type == sCOM_QUERY || req.Header.Type == sCOM_STMT_EXEC) &&
			cmdIsWrite()
		for mock := range iterCandidates {
			if opts.examined != nil {
				*opts.examined++
			}
			if _, no := opts.refused[mock]; no {
				continue
			}
			if mock.Kind != models.MySQL {
				continue
			}
			if opts.appStartUnusedOnly && (isMySQLOutsideUsedByEitherLedger(mockDb, mock.Name) ||
				isMySQLMockServedInReplay(mockDb, mock.Name) ||
				mysqlStoreOutsideUsed(mockDb, mock.Name)) {
				continue
			}
			if outsideUsedWriteSkip &&
				(isMySQLOutsideMockUsed(mockDb, mock.Name) ||
					isMySQLMockServedInReplay(mockDb, mock.Name) ||
					mysqlStoreOutsideUsed(mockDb, mock.Name)) &&
				mysqlRecordingIsWriteCached(mockDb, mock) {
				allowPureOKRepeat := false
				if _, isPureOK := mysqlPureOKReceipt(mock); isPureOK {
					isExplicitSession := mock.RecordedAsState() ||
						(mock.TestModeInfo.Lifetime == models.LifetimeSession && mock.Spec.Metadata["type"] != "mocks")
					allowPureOKRepeat = !mysqlStoreIsWorkerScope(mockDb, mock.Name) || isExplicitSession
				}
				if !allowPureOKRepeat {
					if len(mock.Spec.MySQLRequests) > 0 && len(outsideUsedShapeCands) < 4096 &&
						commandType(mock.Spec.MySQLRequests[0].PacketBundle) == req.Header.Type {
						outsideUsedShapeCands = append(outsideUsedShapeCands, mock)
					}
					continue
				}
			}
			if mock.HasSpilledResponse() {
				var herr error
				mock, herr = ensureMySQLMockHydrated(mock)
				if herr != nil {
					return nil, false, nil, herr
				}
			}
			// Session-tier handshake/auth mocks were matched at the
			// command prologue; skip them at command phase. Connection-
			// scoped (prepared-statement setup) mocks ARE retained —
			// they're how COM_STMT_EXEC finds its matching prepare.
			if skippedAtCommandPhase(mock) {
				continue // command-phase only wants data + connection mocks + session-reusable commands
			}
			// Point 44: never lend an incomplete exchange (open cursor,
			// more-results pending, or COM_STMT_FETCH) from startup, background,
			// or another test.
			if exactServing && !testsOwn(mock) && mysqlResponseHasIncompleteExchange(mock) {
				continue
			}
			// For an open test's own recording or a startup/outside recording
			// belonging to no test, a different login user refuses ONLY when
			// DBUserViewProof proves both users see different data (a username
			// alone never refuses; same user ranks first and serving another
			// user emits one notice). Another test's recording never answers
			// for another known login or database.
			if mysqlExactMatching(mockDb) &&
				(req.Header.Type == sCOM_QUERY || req.Header.Type == sCOM_STMT_EXEC) {
				cmdSQL := liveStatement
				if req.Header.Type == sCOM_STMT_EXEC {
					cmdSQL = liveStmtQuery
				}
				var f, rv, lv string
				if (!outside && testsOwn(mock)) || (outside && !mysqlOutsideWriteBelongsToAnyTest(mockDb, mock)) {
					f, rv, lv = mysqlOwnAuthRefusalDiffForCall(mockDb, mock, decodeCtx, &req, cmdSQL)
				} else {
					f, rv, lv = mysqlOtherAuthDiff(mockDb, mock, decodeCtx)
				}
				if f != "" {
					if recSQL, matchedCmd := mysqlMockMatchesLiveCommandIgnoringAuth(mock, req, liveStatement, liveExec, liveStatementParams, statementQuery); matchedCmd {
						if !outside && testsOwn(mock) {
							if skippedOwnAuthMock == nil {
								skippedOwnAuthMock = mock
								skippedOwnAuthField, skippedOwnAuthRec, skippedOwnAuthLive, skippedOwnAuthQuery = f, rv, lv, recSQL
							}
						} else if skippedOtherAuthMock == nil {
							skippedOtherAuthMock = mock
							skippedOtherAuthField, skippedOtherAuthRec, skippedOtherAuthLive, skippedOtherAuthQuery = f, rv, lv, recSQL
						}
					}
					continue
				}
				if !outside && testsOwn(mock) && mysqlForeignUserShadowLedgerApplies(mockDb, mock, decodeCtx) {
					_, liveUser := mysqlLiveDBAndUser(decodeCtx)
					if isMySQLForeignUserServed(mockDb, liveUser, mock.Name) {
						continue
					}
				}
				if !opts.outsideSecondLook && outside && mysqlOutsideAuthDiffers(mockDb, mock, decodeCtx) &&
					isMySQLOutsideUsedByEitherLedger(mockDb, mock.Name) {
					continue
				}
				if opts.outsideSecondLook {
					if mysqlOutsideWriteBelongsToAnyTest(mockDb, mock) {
						continue
					}
					if opts.outsideSecondLookRepeatLast {
						if slIsWriteCmd {
							continue
						}
						if slEval != nil {
							if okCached, hit := slEval.allowedCached(mock); hit && !okCached {
								continue
							}
						}
						if !mysqlOutsideMockRepeatableReadKnown(mockDb, req, decodeCtx, mock, slIsWriteCmd) {
							continue
						}
						if isConsumablePerTestMock(mock) && !mysqlStoreIsWorkerScope(mockDb, mock.Name) {
							if sg, ok := mockDb.(integrations.StagingGenerations); ok && sg.MockSpent(mock.Name) {
								continue
							}
						}
					} else if isMySQLOutsideUsedByEitherLedger(mockDb, mock.Name) {
						continue
					}
					if slEval != nil {
						if slEval.liveValueKnown(mock) {
							continue
						}
						if !slEval.allowed(ctx, mock) {
							continue
						}
					}
				}
			}
			if exactServing && !outside && testsOwn(mock) &&
				(req.Header.Type == sCOM_QUERY || req.Header.Type == sCOM_STMT_EXEC) &&
				cmdIsWrite() {
				bgCheckSQL := liveStatement
				if req.Header.Type == sCOM_STMT_EXEC {
					bgCheckSQL = liveStmtQuery
				}
				if mysqlNonTxWriteBlocksInTxOwn(ctx, mockDb, gate, decodeCtx, req, bgCheckSQL, liveStatementParams, mock) {
					continue
				}
				if mysqlBgWordSkeletonBlocksOwnWrite(ctx, mockDb, gate, req, bgCheckSQL, liveStatementParams, decodeCtx, mock) {
					continue
				}
			}
			// Never re-serve a used outside DML write carrying a non-zero
			// LastInsertID / non-OK answer (a used-up write with
			// something of its own in the answer is never answered again with
			// an id already given out). Exact calls check Ledger 1 only so a
			// changed outside call on Ledger 2 never hides an exact recording;
			// pure-OK LastInsertID==0 writes and reads stay visible.
			if ((sameStatementOnly && !testsOwn(mock)) || (outside && !isMockReplay)) &&
				!isMySQLOutsideStrictBypassed(mockDb) &&
				(req.Header.Type == sCOM_QUERY || req.Header.Type == sCOM_STMT_EXEC) &&
				isMySQLOutsideMockUsed(mockDb, mock.Name) &&
				mysqlRecordingIsWriteCached(mockDb, mock) {
				if _, isPureOK := mysqlPureOKReceipt(mock); !isPureOK {
					continue
				}
			}
			if hasOutsideReadHW &&
				!mock.Spec.ReqTimestampMock.IsZero() &&
				mock.Spec.ReqTimestampMock.Before(outsideReadHWAt) {
				if isOutsideRead && (outsideReadHWFromOutside ||
					mockAtOrAfterFirstTest(mock) ||
					isMySQLOutsideMockUsed(mockDb, mock.Name) ||
					isMySQLMockServedInReplay(mockDb, mock.Name) ||
					mysqlStoreOutsideUsed(mockDb, mock.Name)) {
					continue
				}
				if !isOutsideRead && outsideReadHWFromOutside && !testsOwn(mock) {
					continue
				}
			}
			mysqlCandidates++
			for reqIdx, mockReq := range mock.Spec.MySQLRequests {
				select {
				case <-ctx.Done():
					return nil, false, nil, ctx.Err()
				default:
				}
				switch req.Header.Type {
				case sCOM_STMT_CLOSE:
					// query-aware CLOSE matching via recordedPrepByConn + runtime map
					var expectedQuery, actualQuery string
					if expClose, _ := mockReq.PacketBundle.Message.(*mysql.StmtClosePacket); expClose != nil {
						q, err := statementQuery(&mockReq.PacketBundle, mock.Spec.Metadata["connID"], expClose.StatementID)
						if err != nil {
							return nil, false, nil, err
						}
						expectedQuery = q
					}
					if actClose, _ := req.PacketBundle.Message.(*mysql.StmtClosePacket); actClose != nil && decodeCtx != nil && decodeCtx.StmtIDToQuery != nil {
						actualQuery = strings.TrimSpace(decodeCtx.StmtIDToQuery[actClose.StatementID])
					}
					exactClose := false
					if expectedQuery != "" && actualQuery != "" {
						exactClose = strings.EqualFold(sqlStatementIdentity(expectedQuery), sqlStatementIdentity(actualQuery))
					} else if expectedQuery == "" && actualQuery == "" {
						if expClose, _ := mockReq.Message.(*mysql.StmtClosePacket); expClose != nil {
							if actClose, _ := req.Message.(*mysql.StmtClosePacket); actClose != nil {
								exactClose = expClose.StatementID == actClose.StatementID
							}
						}
					}
					if isAhead(mock) && !exactClose {
						continue
					}
					c := matchCloseWithQuery(mockReq.PacketBundle, req.PacketBundle, expectedQuery, actualQuery)
					if c > maxMatchedCount {
						maxMatchedCount, matchedResp, matchedMock, closeExactMatch = c, &mysql.Response{}, mock, exactClose
					}
					// Nothing later can beat the best score a CLOSE reaches.
					// Only the first pass stops on it: the full scan also
					// counts the candidates for a miss report.
					closeSettled = firstPass && maxMatchedCount >= closeBest

				case sCOM_QUERY:
					if ok, c, recordedIdentity := compareQuery(mock, reqIdx, mockReq.PacketBundle, queryPacketText); ok {
						// Exact query-text match. Prefer the candidate recorded
						// inside the current test window so a repeated stateful
						// read-back (same SQL, different row per call) resolves to
						// THIS test's row instead of the first one recorded. An
						// out-of-window exact match is kept only as a fallback for
						// a genuinely reusable single-recording query. When no
						// window is active (windowActive==false) this collapses to
						// the previous first-exact-match-wins behaviour.
						//
						// Even an exact-text match is strict-gated: the query
						// attributes (CLIENT_QUERY_ATTRIBUTES) live outside the
						// text and may still drift. Under exact serving, with
						// or without strict, a statement that reads them is
						// answered only by a recording made with the same
						// values of the ones it reads, by name (the others
						// are not in its body: readAttributes), or whose
						// differing ones are noise
						// (sameStatementOnly, allowsLiterals; the literals of
						// the same text are equal, its comments left out): it
						// read tenant a's rows for tenant b. One that does not
						// read them answers whatever they are (its rows do not
						// depend on them), so it is not compared: a statement
						// vitess cannot parse is compared whole, and a changed
						// leading comment would refuse it.
						if !gate.allows(mock) || ((sameStatementOnly || isAhead(mock)) && liveReadsAttributes && !gate.allowsLiterals(mock)) {
							if sameStatementOnly && !isAhead(mock) && liveReadsAttributes {
								queryLiteralCands = append(queryLiteralCands, mock)
							}
							// A strict-rejected exact-text candidate is still the
							// closest mock for the mismatch report (parity with
							// the EXECUTE branch) — without this the miss diff
							// renders an empty "closest" query.
							if bestPartialMock == nil || bestPartialQuery == "" {
								bestPartialMock = mock
								if qp, qok := mockReq.PacketBundle.Message.(*mysql.QueryPacket); qok {
									bestPartialQuery = qp.Query
								}
							}
							continue
						}
						switch {
						case windowActive && !mockInCurrentWindow(mock):
							if queryExactMock == nil {
								queryExactResp, queryExactMock = &mock.Spec.MySQLResponses[0], mock
							}
						case outside && !windowActive:
							if exactServing && queryAuthFallbackMock != nil {
								if repResp, repOK := readOwnRepeatBeforeOtherAuth(queryAuthFallbackMock); repOK {
									return repResp, true, nil, nil
								}
								matchedResp, matchedMock, queryMatched = queryAuthFallbackResp, queryAuthFallbackMock, true
								break
							}
							if isReadCmd && opts.probed == nil {
								addExactReadCand(mock)
								if exactReadClaimedMock == nil && isPresentExactRead(mock) {
									if claimed, alreadyUsed, rel := tryClaimMySQLExactRead(mockDb, req, decodeCtx, mock, true, hasCurPause, curPauseIdx, outsideWindowIdx, true); claimed {
										exactReadClaimRelease, exactReadClaimedMock = rel, mock
										queryExactResp, queryExactMock, queryExactRank = &mock.Spec.MySQLResponses[0], mock, 0
										matchedResp, matchedMock, queryMatched = &mock.Spec.MySQLResponses[0], mock, true
										break
									} else if alreadyUsed {
										if betterOutsideGapPick(queryExactMock, queryExactRank, mock, 1) {
											queryExactResp, queryExactMock, queryExactRank = &mock.Spec.MySQLResponses[0], mock, 1
										}
										break
									}
								}
							}
							if rank := outsideGapEffRank(mock); betterOutsideGapPick(queryExactMock, queryExactRank, mock, rank) {
								queryExactResp, queryExactMock, queryExactRank = &mock.Spec.MySQLResponses[0], mock, rank
							}
						case exactServing && !testsOwn(mock):
							if queryAuthFallbackMock != nil {
								if repResp, repOK := readOwnRepeatBeforeOtherAuth(queryAuthFallbackMock); repOK {
									return repResp, true, nil, nil
								}
								matchedResp, matchedMock, queryMatched = queryAuthFallbackResp, queryAuthFallbackMock, true
								break
							}
							// Under exact serving the store lists every mock
							// the open test owns and has not answered ahead
							// of every other (the exact view's per-test read
							// leads with them: proxy's exactView.perTest and
							// MockManager.rangeExactPerTest), so the walk has
							// compared each one by now, and the first exact
							// match the test does not own settles the
							// command, where the walk stopped before the
							// connection rule. It is the fallback: inside a
							// bound transaction the test's own exact match
							// that waited for the bound connection outranks
							// it (the connection rule).
							if isReadCmd && opts.probed == nil {
								addExactReadCand(mock)
								if exactReadClaimedMock == nil && isPresentExactRead(mock) && queryWaitingMock == nil {
									if claimed, alreadyUsed, rel := tryClaimMySQLExactRead(mockDb, req, decodeCtx, mock, false, hasCurPause, curPauseIdx, outsideWindowIdx, true); claimed {
										exactReadClaimRelease, exactReadClaimedMock = rel, mock
										queryExactResp, queryExactMock, queryExactUsed = &mock.Spec.MySQLResponses[0], mock, false
										queryUnowned = true
										break
									} else if alreadyUsed {
										if betterUnownedExactPick(queryExactMock, queryExactUsed, mock, true) {
											queryExactResp, queryExactMock, queryExactUsed = &mock.Spec.MySQLResponses[0], mock, true
										}
										break
									}
								}
							}
							if !isReadCmd && !outside && noiseEngine != nil && noiseEngine.DetectionEnabled() && !noiseEngine.StrictEnabled() &&
								integrations.IsOutsideEveryTestRecording(mockDb, mock) {
								continue
							}
							candUsed := mysqlOutsideSnapshotUsed(mockDb, mock.Name)
							if betterUnownedExactPick(queryExactMock, queryExactUsed, mock, candUsed) {
								queryExactResp, queryExactMock, queryExactUsed = &mock.Spec.MySQLResponses[0], mock, candUsed
							}
							if !candUsed && exactReadPauseRank(mock) == 0 && exactBareWritePauseRank(mock) == 0 {
								queryUnowned = true
							}
						default:
							candOnBound := !waitsForBound(mock)
							candTxOk := txAgrees(mock)
							candPointRank := pointOwnerRank(mock)
							candRank := ownerRank(mock)
							answersAtOnce := candTxOk && candRank == 0 && (candPointRank == 0 || windowReclaim == nil)
							if firstExact == nil {
								firstExact, firstDeferred = mock, candOnBound && !answersAtOnce
							}
							if candOnBound && answersAtOnce {
								authRank := 0
								if sameStatementOnly {
									authRank = mysqlOwnAuthRankForCall(mockDb, mock, req, decodeCtx)
								}
								if authRank == 0 || (exactServing && authRank <= mysqlCallMinAuthRank(mockDb, req, decodeCtx)) {
									if authRank > 0 {
										if repResp, repOK := readOwnRepeatBeforeOtherAuth(mock); repOK {
											return repResp, true, nil, nil
										}
									}
									matchedResp, matchedMock, queryMatched = &mock.Spec.MySQLResponses[0], mock, true
								} else if queryAuthFallbackMock == nil || authRank < queryAuthFallbackRank {
									queryAuthFallbackResp, queryAuthFallbackMock, queryAuthFallbackRank = &mock.Spec.MySQLResponses[0], mock, authRank
								}
							} else {
								if windowReclaim != nil && !exactServing && windowActive && candTxOk && isConsumablePerTestMock(mock) {
									exactWindowMatches = append(exactWindowMatches, mock)
								}
								candAuthRank := 0
								if sameStatementOnly {
									candAuthRank = mysqlOwnAuthRankForCall(mockDb, mock, req, decodeCtx)
								}
								if betterWaiting(queryWaitingMock, queryWaitingOnBound, queryWaitingTxOk, queryWaitingRank, queryWaitingAuthRank, candOnBound, candTxOk, candRank, candAuthRank) {
									queryWaitingResp, queryWaitingMock = &mock.Spec.MySQLResponses[0], mock
									queryWaitingOnBound, queryWaitingTxOk, queryWaitingRank, queryWaitingAuthRank = candOnBound, candTxOk, candRank, candAuthRank
								}
							}
						}
					} else {
						// Reporting only — see nearestMock. A score-0 candidate is
						// not servable, but it may still be the nearest recording.
						if qp, qok := mockReq.PacketBundle.Message.(*mysql.QueryPacket); qok {
							trackNearest(mock, qp.Query, recordedIdentity)
						}
						if c > 0 && !opts.exactOnly {
							// Track the highest-scoring candidate for the mismatch
							// report even when strict rejects it below (ties keep
							// the later candidate, matching pre-existing behavior).
							if c >= bestPartialScore {
								bestPartialScore = c
								bestPartialMock = mock
								if qp, qok := mockReq.Message.(*mysql.QueryPacket); qok {
									bestPartialQuery = qp.Query
								}
							}
							// Under exact serving a recording of the statement
							// made with other inline literals answers only when
							// every literal that differs is noise
							// (sameStatementOnly, allowsLiterals).
							if isAhead(mock) {
								continue
							}
							if (sameStatementOnly || (strictExact && outside && !outsideWriteStrict)) && !gate.allowsLiterals(mock) {
								ensureQueryLongText := func() {
									if liveQueryLongTextChecked {
										return
									}
									liveQueryLongTextChecked = true
									liveSQL := live.identity
									if liveSQL == "" {
										if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
											liveSQL = sqlStatementIdentity(qp.Query)
										}
									}
									liveQueryLongTextKeys = extractMySQLLongTextKeys(req, liveSQL, -1)
									if len(liveQueryLongTextKeys) > 0 {
										mockMatchesQueryLongText = func(cand *models.Mock) bool {
											return mysqlMockMatchesLongTextKeys(cand, liveQueryLongTextKeys, false)
										}
										mockMatchesQueryReorderedLongTxt = func(cand *models.Mock) bool {
											return mysqlMockMatchesLongTextKeys(cand, liveQueryLongTextKeys, true)
										}
									}
								}
								if !outside && cmdIsWrite() &&
									!mysqlChangedWriteAllowedBySharedGuard(mockDb, mock, true) {
									continue
								}
								if len(queryLiteralCands) < maxUniqueFitCandidates || testsOwn(mock) {
									queryLiteralCands = append(queryLiteralCands, mock)
								} else if len(queryLiteralCands) < maxUniqueFitCandidates*8 {
									ensureQueryLongText()
									if mockMatchesQueryLongText != nil && mockMatchesQueryLongText(mock) {
										queryLiteralCands = append(queryLiteralCands, mock)
									}
								}
								if !opts.exactOnly && sqlCouldDifferInReorderedWriteCols(recordedIdentity, live.identity) {
									if len(queryReorderedCands) < maxUniqueFitCandidates || testsOwn(mock) {
										queryReorderedCands = append(queryReorderedCands, mock)
									} else if len(queryReorderedCands) < maxUniqueFitCandidates*8 {
										ensureQueryLongText()
										if mockMatchesQueryReorderedLongTxt != nil && mockMatchesQueryReorderedLongTxt(mock) {
											queryReorderedCands = append(queryReorderedCands, mock)
										}
									}
								}
								continue
							}
							// Structure-matched-but-text-drifted candidate: under
							// strict it may only be served when the drift (body.query
							// / attribute values) is covered by learned/user noise, or
							// (for outside-test writes) when an unmarked JSON holding
							// an identity key drifted solely in app-minted leaves.
							if outsideWriteStrict && !opts.exactOnly {
								if isMySQLOutsideUsedByEitherLedger(mockDb, mock.Name) ||
									isMySQLMockServedInReplay(mockDb, mock.Name) ||
									mysqlStoreOutsideUsed(mockDb, mock.Name) {
									if len(outsideUsedShapeCands) < 4096 {
										outsideUsedShapeCands = append(outsideUsedShapeCands, mock)
									}
								} else if len(outsideWriteQueryCands) < 4096 {
									outsideWriteQueryCands = append(outsideWriteQueryCands, mock)
								} else {
									outsideWriteQueryCandsCapped = true
								}
								continue
							}
							if !gate.allows(mock) && (!allowOutsideIdentityJSONStrict || !gate.allowsOutsideIdentityJSONAppMinted(ctx, mockDb, mock)) {
								continue
							}
							usedMask := false
							if (sameStatementOnly || outside || opts.outsideSecondLook) && len(mock.Noise) > 0 && mysqlMockHasRequestMaskOrNoise(mock) {
								liveSQL := live.identity
								if !live.ready {
									if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
										liveSQL = sqlStatementIdentity(qp.Query)
									}
								}
								fit, reliedOnMask := queryMaskedLiteralsFit(recordedIdentity, liveSQL, util.NewNoiseChecker(mock.Noise))
								if !fit {
									continue
								}
								usedMask = reliedOnMask
							}
							if opts.outsideSecondLook {
								if len(outsideSecondLookQueryCands) < maxUniqueFitCandidates*8 {
									outsideSecondLookQueryCands = append(outsideSecondLookQueryCands, mock)
								}
							}
							// Noise marks only determine whether a candidate may fit: under exact
							// serving outside a learn round, noise marks only decide
							// whether a recording MAY fit; ranking runs as if no field
							// were marked, so route non-masked noise-admitted queries
							// into queryLiteralCands alongside unmarked candidates and
							// keep the first noise-admitted recording only as a
							// fallback if leaf-judged ranking yields no pick.
							if sameStatementOnly && !opts.exactOnly && !usedMask && !isMySQLLearnRound(ctx) {
								if !outside && cmdIsWrite() &&
									!mysqlChangedWriteAllowedBySharedGuard(mockDb, mock, true) {
									continue
								}
								if len(queryLiteralCands) < maxUniqueFitCandidates || testsOwn(mock) {
									queryLiteralCands = append(queryLiteralCands, mock)
								}
								if len(noiseQueryFallbackCands) < maxUniqueFitCandidates || testsOwn(mock) {
									noiseQueryFallbackCands = append(noiseQueryFallbackCands, mock)
								}
								if noiseQueryFallbackMock == nil || (testsOwn(mock) && !testsOwn(noiseQueryFallbackMock)) {
									noiseQueryFallbackMock = mock
								}
								continue
							}
							if !outside && cmdIsWrite() &&
								!mysqlChangedWriteAllowedBySharedGuard(mockDb, mock, true) {
								continue
							}
							scoreTop = max(scoreTop, c)
							candOwn := testsOwn(mock)
							if sameStatementOnly && usedMask {
								if candOwn {
									if len(maskedQueryOwnCands) == 0 || maskedQueryOwnCands[len(maskedQueryOwnCands)-1].mock != mock {
										maskedQueryOwnCands = append(maskedQueryOwnCands, maskedQueryCand{
											mock:   mock,
											resp:   &mock.Spec.MySQLResponses[0],
											recSQL: recordedIdentity,
										})
									}
								} else if len(maskedQueryPoolCands) == 0 || maskedQueryPoolCands[len(maskedQueryPoolCands)-1].mock != mock {
									maskedQueryPoolCands = append(maskedQueryPoolCands, maskedQueryCand{
										mock:   mock,
										resp:   &mock.Spec.MySQLResponses[0],
										recSQL: recordedIdentity,
									})
								}
							}
							candOnBound := candOwn && !waitsForBound(mock)
							candTxOk := candOwn && txAgrees(mock)
							candRank := 0
							if candOwn {
								candRank = ownerRank(mock)
								if windowReclaim != nil && !exactServing && windowActive && candTxOk && live.isDML && isConsumablePerTestMock(mock) && maskedLiteralsEqual(recordedIdentity, live.maskedLiterals()) {
									dmlWindowMatches = append(dmlWindowMatches, mock)
								}
							}
							// Under exact matching or outside second look, keep the first unused
							// recording in recorded order (non-masked before masked, test's own
							// before pool) without reordering by wire payload length (Points 25 & 28).
							deferMask := sameStatementOnly || outside || opts.outsideSecondLook
							if deferMask && matchedMock != nil && !matchedQueryUsedMask && usedMask {
								continue
							}
							outsideDriftedRead := outside && !windowActive && !live.isDML
							better := matchedMock == nil ||
								(deferMask && matchedQueryUsedMask && !usedMask) ||
								(candOwn && !bestScoreOwn) ||
								(candOwn && bestScoreOwn && candOnBound && !bestScoreOnBound) ||
								(candOwn == bestScoreOwn && candOnBound == bestScoreOnBound && candTxOk && !bestScoreTxOk) ||
								(candOwn == bestScoreOwn && candOnBound == bestScoreOnBound && candTxOk == bestScoreTxOk && candRank < bestScoreRank) ||
								(!sameStatementOnly && !opts.outsideSecondLook && candOwn == bestScoreOwn && candOnBound == bestScoreOnBound && candTxOk == bestScoreTxOk && candRank == bestScoreRank && c > maxMatchedCount)
							if outsideDriftedRead && matchedMock != nil && candOwn == bestScoreOwn && (!deferMask || usedMask == matchedQueryUsedMask) {
								curUsed := isMySQLOutsideUsedByEitherLedger(mockDb, matchedMock.Name)
								candUsed := isMySQLOutsideUsedByEitherLedger(mockDb, mock.Name)
								switch {
								case curUsed && !candUsed:
									better = true
								case !curUsed && candUsed:
									better = false
								case curUsed && candUsed:
									better = !mock.Spec.ReqTimestampMock.Before(matchedMock.Spec.ReqTimestampMock)
								}
							}
							if better {
								bestScoreOwn, bestScoreOnBound, bestScoreTxOk, bestScoreRank, maxMatchedCount = candOwn, candOnBound, candTxOk, candRank, c
								matchedResp, matchedMock = &mock.Spec.MySQLResponses[0], mock
								matchedQueryUsedMask = usedMask
							}
						} else if outsideWriteStrict && !opts.exactOnly && !isAhead(mock) &&
							(sqlCouldDifferInReorderedWriteCols(recordedIdentity, live.identity) ||
								sqlCouldDifferInDynamicTable(recordedIdentity, live.identity)) {
							if isMySQLOutsideUsedByEitherLedger(mockDb, mock.Name) ||
								isMySQLMockServedInReplay(mockDb, mock.Name) ||
								mysqlStoreOutsideUsed(mockDb, mock.Name) {
								if len(outsideUsedShapeCands) < 4096 {
									outsideUsedShapeCands = append(outsideUsedShapeCands, mock)
								}
							} else if len(outsideWriteQueryCands) < 4096 {
								outsideWriteQueryCands = append(outsideWriteQueryCands, mock)
							} else {
								outsideWriteQueryCandsCapped = true
							}
						} else if (sameStatementOnly || (strictExact && outside && !outsideWriteStrict)) && !opts.exactOnly && !isAhead(mock) && sqlCouldDifferInDynamicTable(recordedIdentity, live.identity) {
							if !outside && cmdIsWrite() &&
								!mysqlChangedWriteAllowedBySharedGuard(mockDb, mock, true) {
								continue
							}
							if len(queryLiteralCands) < maxUniqueFitCandidates || testsOwn(mock) {
								queryLiteralCands = append(queryLiteralCands, mock)
							}
						} else if sameStatementOnly && !opts.exactOnly && !isAhead(mock) && sqlCouldDifferInReorderedWriteCols(recordedIdentity, live.identity) {
							if !outside && cmdIsWrite() &&
								!mysqlChangedWriteAllowedBySharedGuard(mockDb, mock, true) {
								continue
							}
							if len(queryReorderedCands) < maxUniqueFitCandidates || testsOwn(mock) {
								queryReorderedCands = append(queryReorderedCands, mock)
							} else if len(queryReorderedCands) < maxUniqueFitCandidates*8 {
								if !liveQueryLongTextChecked {
									liveQueryLongTextChecked = true
									liveSQL := live.identity
									if liveSQL == "" {
										if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
											liveSQL = sqlStatementIdentity(qp.Query)
										}
									}
									liveQueryLongTextKeys = extractMySQLLongTextKeys(req, liveSQL, -1)
									if len(liveQueryLongTextKeys) > 0 {
										mockMatchesQueryLongText = func(cand *models.Mock) bool {
											return mysqlMockMatchesLongTextKeys(cand, liveQueryLongTextKeys, false)
										}
										mockMatchesQueryReorderedLongTxt = func(cand *models.Mock) bool {
											return mysqlMockMatchesLongTextKeys(cand, liveQueryLongTextKeys, true)
										}
									}
								}
								if mockMatchesQueryReorderedLongTxt != nil && mockMatchesQueryReorderedLongTxt(mock) {
									queryReorderedCands = append(queryReorderedCands, mock)
								}
							}
						}
						if c == 0 && !outside && sameStatementOnly && !opts.exactOnly && !isAhead(mock) &&
							integrations.DeliveredPIIMaskedFakes(mockDb) != nil &&
							sameQueryMaskIgnoringNullLiteral(recordedIdentity, live.identity) {
							if !cmdIsWrite() || mysqlChangedWriteAllowedBySharedGuard(mockDb, mock, true) {
								if len(maskedNullQueryCands) < maxUniqueFitCandidates || testsOwn(mock) {
									maskedNullQueryCands = append(maskedNullQueryCands, mock)
								}
							}
						}
					}

				case sCOM_STMT_PREP:
					if ok, c, recordedIdentity := compareQuery(mock, reqIdx, mockReq.PacketBundle, preparePacketText); ok {
						if !gate.allows(mock) {
							// Same as COM_QUERY above: keep the strict-rejected
							// exact-text PREPARE as the closest candidate so the
							// miss diff names the query instead of rendering empty.
							if bestPartialMock == nil || bestPartialQuery == "" {
								bestPartialMock = mock
								if sp, spOk := mockReq.PacketBundle.Message.(*mysql.StmtPreparePacket); spOk {
									bestPartialQuery = sp.Query
								}
							}
							continue
						}
						if sameStatementOnly && testsOwn(mock) {
							authRank := mysqlOwnAuthRankForCall(mockDb, mock, req, decodeCtx)
							if authRank > 0 && (!exactServing || authRank > mysqlCallMinAuthRank(mockDb, req, decodeCtx)) {
								if queryAuthFallbackMock == nil || authRank < queryAuthFallbackRank {
									queryAuthFallbackResp, queryAuthFallbackMock, queryAuthFallbackRank = &mock.Spec.MySQLResponses[0], mock, authRank
								}
								continue
							}
							if authRank > 0 && exactServing {
								if repResp, repOK := readOwnRepeatBeforeOtherAuth(mock); repOK {
									return repResp, true, nil, nil
								}
							}
						} else if queryAuthFallbackMock != nil {
							if exactServing {
								if repResp, repOK := readOwnRepeatBeforeOtherAuth(queryAuthFallbackMock); repOK {
									return repResp, true, nil, nil
								}
								matchedResp, matchedMock, queryMatched = queryAuthFallbackResp, queryAuthFallbackMock, true
								break
							}
							continue
						}
						matchedResp, matchedMock, queryMatched = &mock.Spec.MySQLResponses[0], mock, true
					} else {
						// Reporting only — see nearestMock.
						if sp, spOk := mockReq.PacketBundle.Message.(*mysql.StmtPreparePacket); spOk {
							trackNearest(mock, sp.Query, recordedIdentity)
						}
						if isAhead(mock) {
							continue
						}
						if (sameStatementOnly || (strictExact && outside)) && !opts.exactOnly && sqlCouldDifferInDynamicTable(recordedIdentity, live.identity) {
							if len(prepDynTableCands) < maxUniqueFitCandidates || testsOwn(mock) {
								prepDynTableCands = append(prepDynTableCands, mock)
							}
						} else if sameStatementOnly && !opts.exactOnly && sqlCouldDifferInReorderedWriteCols(recordedIdentity, live.identity) {
							if len(prepReorderedCands) < maxUniqueFitCandidates || testsOwn(mock) {
								prepReorderedCands = append(prepReorderedCands, mock)
							}
						}
						if c <= maxMatchedCount || opts.exactOnly {
							continue
						}
						// Track the closest candidate for the mismatch report even
						// when strict rejects it as a servable match below.
						bestPartialMock = mock
						if sp, spOk := mockReq.PacketBundle.Message.(*mysql.StmtPreparePacket); spOk {
							bestPartialQuery = sp.Query
						}
						// Structure-matched-but-text-drifted PREPARE (dynamic SQL:
						// trace comments, generated clauses): strict serves it only
						// when body.query is covered by learned/user noise.
						if !gate.allows(mock) {
							continue
						}
						maxMatchedCount, matchedResp, matchedMock = c, &mock.Spec.MySQLResponses[0], mock
					}

				case sCOM_STMT_EXEC:
					// query-aware EXEC matching via recordedPrepByConn + runtime map
					expMsg, eOk := mockReq.PacketBundle.Message.(*mysql.StmtExecutePacket)
					actMsg, aOk := req.PacketBundle.Message.(*mysql.StmtExecutePacket)

					if !eOk || !aOk {
						//  Either mock or actual request is not of type StmtExecutePacket
						continue
					}

					key := evalKey{mock, reqIdx}
					ev, seen := evaluated[key]
					if !seen {
						// remove this log and if block
						if ce := logger.Check(zap.DebugLevel, "Trying to match the mock with com-stmt-execute request"); ce != nil && actMsg != nil {
							// The statement and its parameters' count, never
							// their values: they are the application's data.
							ce.Write(zap.String("mock_name", mock.Name), zap.Uint32("statement_id", actMsg.StatementID), zap.Int("params", len(actMsg.Parameters)))
						}

						var expectedQuery, actualQuery string
						if expMsg != nil {
							q, err := statementQuery(&mockReq.PacketBundle, mock.Spec.Metadata["connID"], expMsg.StatementID)
							if err != nil {
								return nil, false, nil, err
							}
							expectedQuery = q
						}
						actualQuery = liveExec.query

						if debugOn {
							logger.Debug("queries comparison", zap.String("expected_query", sqlLogShape(expectedQuery)), zap.String("actual_query", sqlLogShape(actualQuery)), zap.Uint32("mock_statement_id", expMsg.StatementID), zap.Uint32("actual_statment_id", actMsg.StatementID), zap.Any("connID", mock.Spec.Metadata["connID"]), zap.String("mock_name", mock.Name))
						}

						ev.ok, ev.score, ev.queryExact, ev.usedMask, ev.rejectedMask = matchStmtExecuteLiveWithMask(logger, mockReq.PacketBundle, req.PacketBundle, expectedQuery, liveExec, liveStatementParams, mock.Name, mysqlRequestNoiseChecker(mock), sameStatementOnly, isAhead(mock))
						if sameStatementOnly && !ev.ok {
							ev.score = 0
						}
						ev.recorded = expectedQuery
						if firstPass && evaluated != nil {
							evaluated[key] = ev
						}
					}
					expectedQuery := ev.recorded
					if !giantMySQL || ev.ok || testsOwn(mock) || fallbacks.nonOwnCount < 256 {
						gate.recordedQuery(mock, expectedQuery)
					}
					if expectedQuery == "" && ((windowActive && mockInCurrentWindow(mock)) || (exactServing && testsOwn(mock))) &&
						sameParameterShape(expMsg, actMsg, liveStatementParams) && !slices.Contains(unknownStatements, mock) {
						unknownStatements = append(unknownStatements, mock)
					}

					if ok, c, queryExact := ev.ok, ev.score, ev.queryExact; ok {
						// Query-aware definitive match (query + params exact).
						//
						// Multiple mocks can be definitive matches for the same
						// (query, params) pair — e.g. a startup/session-tier
						// read recorded BEFORE the first test window (admin's
						// empty pre-seed lookup) and the current test's own
						// in-window read with the real row. The startup mock is
						// iterated first (lower SortOrder) and, pre-fix, won by
						// first-definitive-wins, serving a stale/empty row. We
						// must instead prefer the in-window per-test mock.
						//
						// So: if this definitive match is an in-window per-test
						// mock, take it and stop (best possible). Otherwise record
						// it as the out-of-window definitive fallback and keep
						// scanning for an in-window definitive match.
						// Among definitive (query+params exact) matches, prefer the
						// candidate whose recorded request timestamp lies INSIDE the
						// current outer-test window. The enterprise agent lax-
						// promotes per-test MySQL data mocks into the session tier
						// (Lifetime becomes Session by the time the matcher sees
						// them — verified empirically: an in-window type=mocks
						// COM_STMT_EXECUTE arrives with Lifetime==Session), so the
						// Lifetime tier is NOT a reliable "belongs to this test"
						// signal here — the recorded timestamp is. An in-window
						// definitive match is the row the app read at this position
						// during recording; take it and stop. An out-of-window
						// definitive match (e.g. admin's pre-seed empty username
						// lookup recorded before the first test window) is kept only
						// as a last-resort fallback so a genuinely unique reusable
						// read still resolves.
						//
						// A match on the parameters alone (the recorded
						// statement unknown) is weaker: it does not stop the
						// scan, see paramsOnlyMockWindow.
						if !outside && ev.usedMask && cmdIsWrite() &&
							!mysqlChangedWriteAllowedBySharedGuard(mockDb, mock, true) {
							continue
						}
						fallbacks.addDefinitive(mock)
						if !gate.allows(mock) {
							continue
						}
						if isAhead(mock) && ev.usedMask {
							// Ahead recordings only answer exact literal calls.
							continue
						}
						if outsideWriteStrict && ev.usedMask {
							if !opts.exactOnly && !isAhead(mock) && (expectedQuery != "" || liveStmtQuery == "") && (!giantMySQL || len(outsideWriteExecNoiseCands) < 64) {
								outsideWriteExecNoiseCands = append(outsideWriteExecNoiseCands, mock)
							}
							continue
						}
						if (outside || opts.outsideSecondLook) && !outsideWriteStrict && ev.usedMask {
							if !opts.exactOnly && !isAhead(mock) && (expectedQuery != "" || liveStmtQuery == "") && (!giantMySQL || len(outsideExecMaskedCands) < 64) {
								outsideExecMaskedCands = append(outsideExecMaskedCands, mock)
							}
							continue
						}
						inWindow := testsOwn(mock)
						if sameStatementOnly && ev.usedMask && (expectedQuery != "" || liveStmtQuery == "") {
							if opts.exactOnly {
								continue
							}
							if !outside && cmdIsWrite() &&
								!mysqlChangedWriteAllowedBySharedGuard(mockDb, mock, true) {
								continue
							}
							// Defer masked-parameter EXECUTE matches so literal
							// matches take priority across tiers; among multiple
							// masked look-alike recordings in the same ownership
							// tier, prefer a known pair from this test and
							// otherwise serve first unused in recorded order
							// with one per-set notice, including older
							// recordings without a recorded PREPARE.
							if inWindow {
								if len(maskedExecOwnCands) == 0 || maskedExecOwnCands[len(maskedExecOwnCands)-1].mock != mock {
									maskedExecOwnCands = append(maskedExecOwnCands, maskedExecCand{
										mock:          mock,
										resp:          &mock.Spec.MySQLResponses[0],
										expMsg:        expMsg,
										expectedQuery: expectedQuery,
									})
								}
							} else {
								if (!giantMySQL || len(maskedExecPoolCands) < 64) && (len(maskedExecPoolCands) == 0 || maskedExecPoolCands[len(maskedExecPoolCands)-1].mock != mock) {
									maskedExecPoolCands = append(maskedExecPoolCands, maskedExecCand{
										mock:          mock,
										resp:          &mock.Spec.MySQLResponses[0],
										expMsg:        expMsg,
										expectedQuery: expectedQuery,
									})
								}
							}
							continue
						}
						switch {
						case expectedQuery == "" && (sameStatementOnly || isAhead(mock)) && liveStmtQuery != "":
							// Older recording whose statement was lost: treat
							// as unknown rather than different. Track the open
							// test's own exact-parameter matches so the first
							// unused recording answers in recorded order with
							// one per-set notice if no known-statement match
							// fits. Ahead recordings never use lost-statement
							// fallback.
							if sameStatementOnly && !isAhead(mock) && inWindow {
								if lostExactOwnMock == nil {
									lostExactOwnResp, lostExactOwnMock = &mock.Spec.MySQLResponses[0], mock
									lostExactOwnCount = 1
								} else if mock != lostExactOwnMock && (mock.Name == "" || mock.Name != lostExactOwnMock.Name) {
									lostExactOwnCount++
								}
							}
							if bestPartialMock == nil {
								bestPartialMock, bestPartialQuery = mock, ""
							}
						case expectedQuery == "" && inWindow:
							if paramsOnlyMockWindow == nil {
								paramsOnlyRespWindow, paramsOnlyMockWindow = &mock.Spec.MySQLResponses[0], mock
							}
						case expectedQuery == "":
							if paramsOnlyMock == nil {
								paramsOnlyResp, paramsOnlyMock = &mock.Spec.MySQLResponses[0], mock
							}
						case inWindow:
							candOnBound := !waitsForBound(mock)
							candTxOk := txAgrees(mock)
							candPointRank := pointOwnerRank(mock)
							candRank := ownerRank(mock)
							answersAtOnce := candTxOk && candRank == 0 && (candPointRank == 0 || windowReclaim == nil)
							if firstExact == nil {
								firstExact, firstDeferred = mock, candOnBound && !answersAtOnce
							}
							if candOnBound && answersAtOnce {
								authRank := 0
								if sameStatementOnly {
									authRank = mysqlOwnAuthRankForCall(mockDb, mock, req, decodeCtx)
								}
								if authRank == 0 || (exactServing && authRank <= mysqlCallMinAuthRank(mockDb, req, decodeCtx)) {
									if authRank > 0 {
										if repResp, repOK := readOwnRepeatBeforeOtherAuth(mock); repOK {
											return repResp, true, nil, nil
										}
									}
									matchedResp, matchedMock, stmtMatched = &mock.Spec.MySQLResponses[0], mock, true
								} else if execAuthFallbackMock == nil || authRank < execAuthFallbackRank {
									execAuthFallbackResp, execAuthFallbackMock, execAuthFallbackRank = &mock.Spec.MySQLResponses[0], mock, authRank
								}
							} else {
								if windowReclaim != nil && !exactServing && windowActive && candTxOk && isConsumablePerTestMock(mock) {
									exactWindowMatches = append(exactWindowMatches, mock)
								}
								candAuthRank := 0
								if sameStatementOnly {
									candAuthRank = mysqlOwnAuthRankForCall(mockDb, mock, req, decodeCtx)
								}
								if betterWaiting(execWaitingMock, execWaitingOnBound, execWaitingTxOk, execWaitingRank, execWaitingAuthRank, candOnBound, candTxOk, candRank, candAuthRank) {
									execWaitingResp, execWaitingMock = &mock.Spec.MySQLResponses[0], mock
									execWaitingOnBound, execWaitingTxOk, execWaitingRank, execWaitingAuthRank = candOnBound, candTxOk, candRank, candAuthRank
								}
							}
						case recordedInATestsWindow(mock):
							if exactServing && execAuthFallbackMock != nil {
								if repResp, repOK := readOwnRepeatBeforeOtherAuth(execAuthFallbackMock); repOK {
									return repResp, true, nil, nil
								}
								matchedResp, matchedMock, stmtMatched = execAuthFallbackResp, execAuthFallbackMock, true
								break
							}
							if sameStatementOnly && mysqlExecAllRecordedParamsNull(expMsg) {
								continue
							}
							candUsed := (exactServing || outside) && mysqlOutsideSnapshotUsed(mockDb, mock.Name)
							if betterUnownedExactPick(defExecMockTest, defExecTestUsed, mock, candUsed) {
								defExecRespTest, defExecMockTest, defExecTestUsed = &mock.Spec.MySQLResponses[0], mock, candUsed
							}
						default:
							if exactServing && execAuthFallbackMock != nil {
								if repResp, repOK := readOwnRepeatBeforeOtherAuth(execAuthFallbackMock); repOK {
									return repResp, true, nil, nil
								}
								matchedResp, matchedMock, stmtMatched = execAuthFallbackResp, execAuthFallbackMock, true
								break
							}
							if sameStatementOnly && !outside && mysqlExecAllRecordedParamsNull(expMsg) {
								continue
							}
							if exactServing && !testsOwn(mock) {
								if isReadCmd && opts.probed == nil {
									addExactReadCand(mock)
									if exactReadClaimedMock == nil && isPresentExactRead(mock) && execWaitingMock == nil {
										if claimed, alreadyUsed, rel := tryClaimMySQLExactRead(mockDb, req, decodeCtx, mock, false, hasCurPause, curPauseIdx, outsideWindowIdx, true); claimed {
											exactReadClaimRelease, exactReadClaimedMock = rel, mock
											defExecResp, defExecMock, defExecUsed = &mock.Spec.MySQLResponses[0], mock, false
											execDecided = decidesOnDefinitive
											break
										} else if alreadyUsed {
											if betterUnownedExactPick(defExecMock, defExecUsed, mock, true) {
												defExecResp, defExecMock, defExecUsed = &mock.Spec.MySQLResponses[0], mock, true
											}
											break
										}
									}
								}
								if !isReadCmd && !outside && noiseEngine != nil && noiseEngine.DetectionEnabled() && !noiseEngine.StrictEnabled() &&
									integrations.IsOutsideEveryTestRecording(mockDb, mock) {
									continue
								}
								candUsed := mysqlOutsideSnapshotUsed(mockDb, mock.Name)
								if !candUsed {
									if sg, hasSG := mockDb.(integrations.StagingGenerations); hasSG && sg.MockSpent(mock.Name) {
										candUsed = true
									}
								}
								if betterUnownedExactPick(defExecMock, defExecUsed, mock, candUsed) {
									defExecResp, defExecMock, defExecUsed = &mock.Spec.MySQLResponses[0], mock, candUsed
								}
								execDecided = decidesOnDefinitive && !candUsed && exactReadPauseRank(mock) == 0 && exactBareWritePauseRank(mock) == 0
							} else {
								if isReadCmd && outside && opts.probed == nil {
									addExactReadCand(mock)
									if exactReadClaimedMock == nil && isPresentExactRead(mock) {
										if claimed, alreadyUsed, rel := tryClaimMySQLExactRead(mockDb, req, decodeCtx, mock, true, hasCurPause, curPauseIdx, outsideWindowIdx, true); claimed {
											exactReadClaimRelease, exactReadClaimedMock = rel, mock
											defExecResp, defExecMock, defExecRank, defExecUsed = &mock.Spec.MySQLResponses[0], mock, 0, false
											execDecided = decidesOnDefinitive
											break
										} else if alreadyUsed {
											if betterOutsideGapPick(defExecMock, defExecRank, mock, 1) {
												defExecResp, defExecMock, defExecRank = &mock.Spec.MySQLResponses[0], mock, 1
												defExecUsed = true
											}
											break
										}
									}
								}
								if rank := outsideGapEffRank(mock); betterOutsideGapPick(defExecMock, defExecRank, mock, rank) {
									defExecResp, defExecMock, defExecRank = &mock.Spec.MySQLResponses[0], mock, rank
									defExecUsed = outside && isMySQLOutsideMockUsed(mockDb, mock.Name)
									execDecided = decidesOnDefinitive && rank <= decidedGapRank
								}
							}
						}
					} else {
						// Not a definitive param-exact match. If the prepared
						// query text matches exactly AND this is a consumable
						// per-test data mock, remember the FIRST such mock in
						// recorded order as the FIFO fallback — used only if no
						// definitive match is found anywhere in the pool. This
						// makes a read-back of a replay-generated id (which
						// matches no recorded parameter) serve the row recorded
						// for that read-back position rather than an arbitrary
						// same-shape row chosen by score/first-wins.
						//
						// Track the closest candidate for the mismatch report even
						// when strict rejects it below — a query-exact candidate
						// beats a score-based one. Pre-strict, EXECUTE mismatches
						// reported an empty closest mock; this fills it.
						if queryExact && (bestPartialMock == nil || bestPartialQuery == "") {
							bestPartialMock, bestPartialQuery = mock, expectedQuery
						} else if bestPartialMock == nil && c > 0 {
							bestPartialMock, bestPartialQuery = mock, expectedQuery
						}
						// Reporting only: a recording of another statement
						// scores nothing, but may be the nearest recorded.
						if !queryExact {
							trackNearest(mock, expectedQuery, "")
						}
						// A query-exact candidate is a FIFO candidate, and
						// one that scored the score candidate's: a recording
						// of the statement's shape, or one whose statement
						// is unknown, without exact serving
						// (sameStatementOnly). The strict gate decides on
						// them after the walk, when the selection reads its
						// pick (execFallbacks).
						if !outside && cmdIsWrite() &&
							!mysqlChangedWriteAllowedBySharedGuard(mockDb, mock, true) {
							continue
						}
						if !opts.exactOnly && !isAhead(mock) && (!sameStatementOnly || !ev.rejectedMask) && (queryExact || c > 0) {
							fallbacks.add(mock, c, queryExact)
							if (outside || opts.outsideSecondLook) && !outsideWriteStrict &&
								queryExact && models.MockHasPIIMaskedValues(mock) &&
								mysqlMarkedExecFitsUnmarkedParamsAndClock(ctx, mockDb, mock, req, userBodyNoise) &&
								(!giantMySQL || len(outsideExecMaskedCands) < 64) {
								outsideExecMaskedCands = append(outsideExecMaskedCands, mock)
							}
						} else if !opts.exactOnly && !isAhead(mock) && sameStatementOnly && ev.rejectedMask && queryExact && !outside &&
							integrations.DeliveredPIIMaskedFakes(mockDb) != nil {
							if len(maskedExecOwnFallbackCands) < maxUniqueFitCandidates || testsOwn(mock) {
								maskedExecOwnFallbackCands = append(maskedExecOwnFallbackCands, mock)
							}
						}
						if (sameStatementOnly || (strictExact && outside)) && !opts.exactOnly && !isAhead(mock) && !ev.rejectedMask && !queryExact && sqlCouldDifferInDynamicTable(expectedQuery, liveStmtQuery) {
							if len(execDynTableCands) < maxUniqueFitCandidates || testsOwn(mock) {
								gate.recordedQuery(mock, expectedQuery)
								execDynTableCands = append(execDynTableCands, mock)
							}
						} else if sameStatementOnly && !opts.exactOnly && !isAhead(mock) && !queryExact && sqlCouldDifferInReorderedWriteCols(expectedQuery, liveStmtQuery) {
							if len(execReorderedCands) < maxUniqueFitCandidates || testsOwn(mock) {
								execReorderedCands = append(execReorderedCands, mock)
							} else if len(execReorderedCands) < maxUniqueFitCandidates*8 {
								if !liveExecLongTextChecked {
									liveExecLongTextChecked = true
									liveExecLongTextKeys = extractMySQLLongTextKeys(req, "", liveStatementParams)
									if len(liveExecLongTextKeys) > 0 {
										mockMatchesExecReorderedLongTxt = func(cand *models.Mock) bool {
											return mysqlMockMatchesLongTextKeys(cand, liveExecLongTextKeys, true)
										}
									}
								}
								if mockMatchesExecReorderedLongTxt != nil && mockMatchesExecReorderedLongTxt(mock) {
									execReorderedCands = append(execReorderedCands, mock)
								}
							}
						}
					}

				case sCOM_INIT_DB:
					exactSchema := false
					initExcused := false
					initUnclearReason := ""
					initRecSchema := ""
					initLiveSchema := ""
					initKnown := false
					if expInit, _ := mockReq.Message.(*mysql.InitDBPacket); expInit != nil {
						if actInit, _ := req.Message.(*mysql.InitDBPacket); actInit != nil {
							exactSchema = expInit.Schema == actInit.Schema
							if !exactSchema && sameStatementOnly && !opts.exactOnly && !isAhead(mock) {
								if !initDbOptsReady {
									initDbOpts = newMySQLDynamicValBaseOpts(logger, mockDb)
									initDbOpts.AppZone = mysqlAppZoneOf(ctx)
									initDbTableMem = getMySQLTablePairMemory(mockDb)
									initDbOptsReady = true
								}
								initOpts := initDbOpts
								initOpts.RecordedAt = mock.Spec.ReqTimestampMock
								var initTr mysqlUnclearTracker
								iv, ir := evaluateMySQLCompoundOrIdentPairWithMode(ctx, "schema", expInit.Schema, actInit.Schema, initOpts, true, false, &initTr, nil)
								switch iv {
								case dynamicval.VerdictAppMinted:
									if mysqlOutsideChangedAllowed(mockDb, mock, iv, initTr.outsideGuardKind(), false, false, integrations.OutsideRecordingWriteRefuse) {
										initExcused = true
										initRecSchema, initLiveSchema = expInit.Schema, actInit.Schema
									}
								case dynamicval.VerdictUnclear:
									if !integrations.BorrowedByChangedCall(mockDb, mock.Name, iv) &&
										mysqlOutsideChangedAllowed(mockDb, mock, iv, initTr.outsideGuardKind(), false, false, integrations.OutsideRecordingWriteRefuse) {
										initExcused = true
										initUnclearReason = ir
										initRecSchema, initLiveSchema = expInit.Schema, actInit.Schema
									}
								}
								if initExcused && initDbTableMem.HasAny() && initDbTableMem.Matches(expInit.Schema, actInit.Schema) {
									initKnown = true
								}
								if !initExcused && !testsOwn(mock) && actInit.Schema != "" && !mysqlSetHasRecordedDB(mockDb, actInit.Schema) {
									initExcused = true
									initRecSchema, initLiveSchema = expInit.Schema, actInit.Schema
									if !mysqlSetIsLiveDB(mockDb, expInit.Schema) {
										initKnown = true
									}
								}
							}
						}
					}
					if isAhead(mock) && !exactSchema {
						continue
					}
					if sameStatementOnly && !exactSchema && !initExcused {
						continue
					}
					c := matchInitDbPacket(ctx, logger, mockReq.PacketBundle, req.PacketBundle)
					if exactSchema {
						if !initDbExactMatch || c > maxMatchedCount {
							maxMatchedCount, matchedResp, matchedMock, initDbExactMatch = c, &mock.Spec.MySQLResponses[0], mock, true
							initDbKnownPair, initDbUnclearReason, initDbRecSchema, initDbLiveSchema = false, "", "", ""
						}
					} else if !initDbExactMatch && ((initKnown && !initDbKnownPair) || (initKnown == initDbKnownPair && c > maxMatchedCount)) {
						maxMatchedCount, matchedResp, matchedMock = c, &mock.Spec.MySQLResponses[0], mock
						initDbKnownPair = initKnown
						initDbUnclearReason = initUnclearReason
						initDbRecSchema = initRecSchema
						initDbLiveSchema = initLiveSchema
					}
				case sCOM_STATS:
					if c := matchStatisticsPacket(ctx, logger, mockReq.PacketBundle, req.PacketBundle); c > maxMatchedCount {
						maxMatchedCount, matchedResp, matchedMock = c, &mock.Spec.MySQLResponses[0], mock
					}
				case sCOM_DEBUG:
					if c := matchDebugPacket(ctx, logger, mockReq.PacketBundle, req.PacketBundle); c > maxMatchedCount {
						maxMatchedCount, matchedResp, matchedMock = c, &mock.Spec.MySQLResponses[0], mock
					}
				case sCOM_PING:
					if c := matchPingPacket(ctx, logger, mockReq.PacketBundle, req.PacketBundle); c > 0 {
						inOwnPingWin := testsOwn(mock) ||
							(pingHasWin && !mock.Spec.ReqTimestampMock.IsZero() &&
								!mock.Spec.ReqTimestampMock.Before(pingWinStart) &&
								!mock.Spec.ReqTimestampMock.After(pingWinEnd))
						if inOwnPingWin && !isMySQLMockServedInReplay(mockDb, mock.Name) {
							if bound != nil && onBound(bound, mock) {
								if pingOwnBound == nil || (!mock.Spec.ReqTimestampMock.IsZero() && !pingOwnBound.Spec.ReqTimestampMock.IsZero() && mock.Spec.ReqTimestampMock.Before(pingOwnBound.Spec.ReqTimestampMock)) {
									pingOwnBound = mock
								}
							} else if pingOwnOther == nil || (!mock.Spec.ReqTimestampMock.IsZero() && !pingOwnOther.Spec.ReqTimestampMock.IsZero() && mock.Spec.ReqTimestampMock.Before(pingOwnOther.Spec.ReqTimestampMock)) {
								pingOwnOther = mock
							}
						}
						if c > maxMatchedCount && len(mock.Spec.MySQLResponses) > 0 {
							maxMatchedCount, pingShared = c, mock
						}
					}
				case sCOM_RESET_CONN:
					if c := matchResetConnectionPacket(ctx, logger, mockReq.PacketBundle, req.PacketBundle); c > maxMatchedCount {
						maxMatchedCount, matchedResp, matchedMock = c, &mock.Spec.MySQLResponses[0], mock
					}
				}
				if queryMatched || stmtMatched {
					break
				}
			}
			if queryMatched || stmtMatched || closeSettled || execDecided || queryUnowned {
				break
			}
		}
		if walkErr != nil {
			return nil, false, nil, walkErr
		}
		if req.Header.Type == sCOM_PING {
			pick := pingOwnBound
			if pick == nil {
				pick = pingOwnOther
			}
			if pick == nil {
				pick = pingShared
			}
			if pick != nil && len(pick.Spec.MySQLResponses) > 0 {
				matchedMock, matchedResp = pick, &pick.Spec.MySQLResponses[0]
			}
		}
		// The walk found no exact match with matching login/db: prefer the
		// best own exact match ordered by login/db affinity (Point 21e), then
		// the first one that waited on the bound connection.
		if !queryMatched && queryAuthFallbackMock != nil {
			if repResp, repOK := readOwnRepeatBeforeOtherAuth(queryAuthFallbackMock); repOK {
				return repResp, true, nil, nil
			}
			matchedResp, matchedMock, queryMatched = queryAuthFallbackResp, queryAuthFallbackMock, true
		}
		if !stmtMatched && execAuthFallbackMock != nil {
			if repResp, repOK := readOwnRepeatBeforeOtherAuth(execAuthFallbackMock); repOK {
				return repResp, true, nil, nil
			}
			matchedResp, matchedMock, stmtMatched = execAuthFallbackResp, execAuthFallbackMock, true
		}
		if !queryMatched && queryWaitingMock != nil {
			matchedResp, matchedMock, queryMatched = queryWaitingResp, queryWaitingMock, true
		}
		if !stmtMatched && execWaitingMock != nil {
			matchedResp, matchedMock, stmtMatched = execWaitingResp, execWaitingMock, true
		}
		// Online augmenting-path reclaim: if no unconsumed in-window exact
		// match exists, check whether an earlier overlapping window consumed an
		// exact match inside [winStart, winEnd] while leaving an identical
		// alternative still unconsumed inside its own window.
		if windowActive && !exactServing && windowReclaim != nil && opts.probed == nil {
			if req.Header.Type == sCOM_QUERY && !queryMatched {
				var cands []reclaimCand
				for idx, cand := range windowReclaim.ReclaimableInWindow(winStart, winEnd) {
					if idx&0x3ff == 0 && ctx != nil && ctx.Err() != nil {
						return nil, false, nil, ctx.Err()
					}
					if cand == nil || cand.Kind != models.MySQL || len(cand.Spec.MySQLResponses) == 0 || skippedAtCommandPhase(cand) {
						continue
					}
					for _, mr := range cand.Spec.MySQLRequests {
						if ok, _, _ := matchQueryLive(logger, mr.PacketBundle, req.PacketBundle, &live, queryPacketText); ok {
							if !gate.allows(cand) || (sameStatementOnly && liveReadsAttributes && !gate.allowsLiterals(cand)) {
								continue
							}
							cands = append(cands, reclaimCand{cand, !waitsForBound(cand), txAgrees(cand), ownerRank(cand)})
							break
						}
					}
				}
				if rec := commitReclaim(cands); rec != nil {
					matchedResp, matchedMock, queryMatched, reclaimed = &rec.Spec.MySQLResponses[0], rec, true, true
				}
			} else if req.Header.Type == sCOM_STMT_EXEC && !stmtMatched {
				var cands []reclaimCand
				for idx, cand := range windowReclaim.ReclaimableInWindow(winStart, winEnd) {
					if idx&0x3ff == 0 && ctx != nil && ctx.Err() != nil {
						return nil, false, nil, ctx.Err()
					}
					if cand == nil || cand.Kind != models.MySQL || len(cand.Spec.MySQLResponses) == 0 || skippedAtCommandPhase(cand) {
						continue
					}
					for _, mr := range cand.Spec.MySQLRequests {
						expMsg, eOk := mr.Message.(*mysql.StmtExecutePacket)
						if !eOk || expMsg == nil {
							continue
						}
						expectedQuery, err := statementQuery(&mr.PacketBundle, cand.Spec.Metadata["connID"], expMsg.StatementID)
						if err != nil || expectedQuery == "" {
							continue
						}
						if ok, _, _ := matchStmtExecuteLive(logger, mr.PacketBundle, req.PacketBundle, expectedQuery, liveExec, liveStatementParams, cand.Name, mysqlRequestNoiseChecker(cand)); ok {
							gate.recordedQuery(cand, expectedQuery)
							if !gate.allows(cand) {
								continue
							}
							cands = append(cands, reclaimCand{cand, !waitsForBound(cand), txAgrees(cand), ownerRank(cand)})
							break
						}
					}
				}
				if rec := commitReclaim(cands); rec != nil {
					matchedResp, matchedMock, stmtMatched, reclaimed = &rec.Spec.MySQLResponses[0], rec, true, true
				}
			}
		}
		settled := queryMatched || stmtMatched ||
			// See firstPass: the window's FIFO candidate, and its match on the
			// parameters alone, outrank every other fallback, unless an exact
			// no-test recording exists in the staged set (which lives outside
			// the window pass and must outrank a marked own fallback).
			(windowPass && req.Header.Type == sCOM_STMT_EXEC && (paramsOnlyMockWindow != nil || (fallbacks.windowPick() != nil && !(sameStatementOnly && !mysqlReqHasClockDateOrTime(req, liveStmtQuery) && func() bool { _, nt := mysqlSetExactRecordedMatchForDB(mockDb, req, decodeCtx); return nt }())))) ||
			// When executeParamIndex ran, perTestTier was walked whole in Pass 1
			// so an owned Priority 1/2 fallback (paramsOnlyMockWindow or
			// fallbacks.windowPick) or an exact session match (defExecMock)
			// already settles the command without re-walking perTestTier.
			(keyedExecParam && (paramsOnlyMockWindow != nil || fallbacks.windowPick() != nil || (defExecMock != nil && !pass1UsedExactOwnOnly))) ||
			// With no window, the keyed pass has compared every candidate of
			// the live query and every mock the open test owns (exact
			// serving: the per-test tier is the open test's unanswered mocks,
			// walked whole). A fallback it found outranks every candidate
			// left unread, which can only be another statement's match on
			// its parameters or score, or one unowned: the open test's match
			// on the parameters alone and its FIFO candidate rank above
			// every unowned one, and the FIFO and definitive candidates of
			// the live query above the rest.
			(keyedExec && !keyedExecParam && !pass1UsedExactOwnOnly && (defExecMock != nil || paramsOnlyMockWindow != nil ||
				fallbacks.windowPick() != nil || (!outside && fallbacks.anyPick() != nil))) ||
			// A COM_QUERY's walk that stopped at an exact match the open test
			// does not own (queryUnowned: exact serving alone, which zeroes the
			// window, so no window pass runs) has compared every unanswered
			// mock the test owns: that match, or the test's own that waited,
			// outranks every candidate left unread.
			(queryUnowned && !pass1UsedExactOwnOnly) ||
			// An outside-of-test COM_QUERY exact hit on the indexed first pass
			// already visited every recording of this exact SQL text in the
			// outside pool; settle without falling back to a full pool scan.
			(firstPass && outside && !windowActive && req.Header.Type == sCOM_QUERY && queryExactMock != nil) ||
			// The CLOSE pass scored every recorded CLOSE.
			(req.Header.Type == sCOM_STMT_CLOSE && matchedMock != nil) ||
			// An outside-of-test keyed COM_STMT_EXECUTE pass already visited
			// every recording of this exact SQL statement; skip the full pool
			// scan when strict exact matching (or outside second look) disables
			// cross-statement score / params-only fallbacks and no other
			// recorded EXECUTE statement could match via dynamic table rename
			// or reordered write columns.
			((strictExact || opts.outsideSecondLook) && outsideKeyedPass && !giantMySQL && req.Header.Type == sCOM_STMT_EXEC && liveExec.identity != "" &&
				!outsideSnap.hasUnnamedExec(outsideCache) && (mysqlCandidates > 0 || opts.outsideSecondLook || shapeBucketServed != nil || (opts.outsidePauseRefused != nil && *opts.outsidePauseRefused) || (opts.shapeIndexNeverRecorded != nil && *opts.shapeIndexNeverRecorded)) &&
				!outsideSnap.hasOtherMatchingExecStmt(liveStmtQuery, outsideWriteStrict))
		if !firstPass || settled || (outside && shapeBucketServed != nil) {
			break
		}
		if keyedExecParam {
			// Step down from executeParamIndex to executeIndex before ever
			// scanning the full pool.
			keyedExecParam = false
			candidates = makeKeyedCandidates(executeIndex, execFallbackKey, false)
		} else {
			// The first pass did not settle the command: try the outside query
			// shape index before falling back to a full pool scan.
			firstPass, windowPass = false, false
			useShapeCands := false
			if outsideKeyedPass && !giantMySQL && outsideSnap != nil && req.Header.Type == sCOM_QUERY &&
				!opts.fullScan && !opts.wholeWalk && opts.probed == nil && opts.examined == nil &&
				(strictExact || opts.outsideSecondLook) {
				isWriteCmd := slIsWriteCmd
				if !opts.outsideSecondLook {
					isWriteCmd = mysqlCommandIsWrite(req, decodeCtx)
				}
				if !live.ready {
					live.fill(liveStatement)
				}
				var shapeMocks []*models.Mock
				shapeMocks, useShapeCands = outsideSnap.queryShapeCandidates(
					mockDb, liveStatement, &live, liveReadsAttributes, isWriteCmd,
					outsideKeyedExactMissed, sameStatementOnly, outsideWriteStrict,
					opts.outsideSecondLook, decodeCtx, userBodyNoise, slEval,
				)
				if useShapeCands {
					if len(shapeMocks) > 0 {
						sbRes := tryMySQLShapeBucketRAM(ctx, logger, mockDb, gate, req, liveStatement, -1, liveReadsAttributes, decodeCtx, noiseEngine, userBodyNoise, opts, outside, shapeMocks)
						switch sbRes.outcome {
						case mysqlShapeBucketNeverRecorded:
							shapeMocks = nil
							if outside && opts.outsidePauseRefused != nil {
								*opts.outsidePauseRefused = true
							}
							if opts.shapeIndexNeverRecorded != nil {
								*opts.shapeIndexNeverRecorded = true
							}
						case mysqlShapeBucketRefused:
							shapeMocks = nil
							if opts.outsidePauseRefused != nil {
								*opts.outsidePauseRefused = true
							}
						case mysqlShapeBucketServed:
							if sbRes.served != nil {
								shapeMocks = nil
								shapeBucketServed = sbRes.served
								shapeBucketNoConsume = sbRes.noConsume
							}
						case mysqlShapeBucketNarrowed:
							shapeMocks = sbRes.candidates
						}
					}
					usedOutsideShapePass = true
					candidates = func(yield func(*models.Mock) bool) {
						if shapeBucketServed != nil {
							return
						}
						for _, mk := range outsideAheadMocks {
							if mk == nil || outsideCache.isDeleted(mk.Name) {
								continue
							}
							if !yield(mk) {
								return
							}
						}
						if !outsideCache.yieldOrdered(mockDb, shapeMocks, yield) {
							return
						}
						for _, mk := range connectionTier {
							if !yield(mk) {
								return
							}
						}
					}
				}
			}
			if !useShapeCands && outsideKeyedPass && !giantMySQL && outsideSnap != nil && req.Header.Type == sCOM_STMT_PREP &&
				!opts.fullScan && !opts.wholeWalk && opts.probed == nil && opts.examined == nil &&
				(strictExact || opts.outsideSecondLook) {
				if prepMocks, okPrep := outsideSnap.prepareShapeCandidates(liveStatement, userBodyNoise); okPrep {
					useShapeCands = true
					usedOutsideShapePass = true
					if len(prepMocks) == 0 && opts.shapeIndexNeverRecorded != nil {
						*opts.shapeIndexNeverRecorded = true
					}
					candidates = func(yield func(*models.Mock) bool) {
						for _, mk := range outsideAheadMocks {
							if mk == nil || outsideCache.isDeleted(mk.Name) {
								continue
							}
							if !yield(mk) {
								return
							}
						}
						if !outsideCache.yieldOrdered(mockDb, prepMocks, yield) {
							return
						}
						for _, mk := range connectionTier {
							if !yield(mk) {
								return
							}
						}
					}
				}
			}
			if !useShapeCands && exactServing && !isMockReplay && mysqlExactMatching(mockDb) && keyedPass && mockDb.IsTestWindowActive() && !outsideKeyedPass && !outside && !giantMySQL &&
				req.Header.Type == sCOM_QUERY && !opts.fullScan && !opts.wholeWalk &&
				opts.probed == nil && opts.examined == nil && strictExact && !opts.exactOnly {
				if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil && !readsLegacy(qp) {
					if sessSnap := getMySQLSessionShapeSnapshot(mockDb, opts.openTestName); sessSnap != nil {
						isWriteCmd := mysqlCommandIsWrite(req, decodeCtx)
						if !live.ready {
							live.fill(liveStatement)
						}
						exactFirst, exactSlice := sessSnap.lookup(mysqlOutsideIdxQuery, liveStatement, nil)
						exactMissed := exactFirst == nil && len(exactSlice) == 0
						var shapeMocks []*models.Mock
						shapeMocks, useShapeCands = sessSnap.queryShapeCandidates(
							mockDb, liveStatement, &live, liveReadsAttributes, isWriteCmd,
							exactMissed, sameStatementOnly, false, false, decodeCtx, userBodyNoise, nil,
						)
						if useShapeCands {
							sessionShapeSnap = sessSnap
							usedSessionShapePass = true
							if len(shapeMocks) == 0 {
								mysqlSessionShapeFastRejectCount.Add(1)
							}
							sg, hasSG := mockDb.(integrations.StagingGenerations)
							candidates = func(yield func(*models.Mock) bool) {
								stopped := false
								usedOwnedOnly := false
								if sr, okSR := mockDb.(integrations.SharedReads); okSR {
									if owned, okOwn := sr.OwnedUnanswered(); okOwn {
										usedOwnedOnly = true
										for _, mk := range owned {
											if stopped = !yield(mk); stopped {
												break
											}
										}
									}
								}
								if !usedOwnedOnly {
									if ranges {
										if err := ranger.RangePerTestMocksInWindow(func(mk *models.Mock) bool {
											stopped = !yield(mk)
											return !stopped
										}); err != nil {
											walkErr = err
											return
										}
									} else {
										for _, mk := range perTestTier {
											if stopped = !yield(mk); stopped {
												break
											}
										}
									}
								}
								if stopped {
									return
								}
								ramCands := shapeMocks
								shapeNarrowed := false
								if len(ramCands) > 0 {
									sbRes := tryMySQLShapeBucketRAM(ctx, logger, mockDb, gate, req, liveStatement, -1, liveReadsAttributes, decodeCtx, noiseEngine, userBodyNoise, opts, false, ramCands)
									switch sbRes.outcome {
									case mysqlShapeBucketNeverRecorded:
										ramCands = nil
										if opts.shapeIndexNeverRecorded != nil {
											*opts.shapeIndexNeverRecorded = true
										}
									case mysqlShapeBucketRefused:
										ramCands = nil
										if opts.outsidePauseRefused != nil {
											*opts.outsidePauseRefused = true
										}
									case mysqlShapeBucketServed:
										if sbRes.served != nil {
											shapeBucketServed = sbRes.served
											shapeBucketNoConsume = sbRes.noConsume
											return
										}
									case mysqlShapeBucketNarrowed:
										ramCands = sbRes.candidates
										shapeNarrowed = true
									}
								}
								for _, mk := range ramCands {
									if mk == nil {
										continue
									}
									if hasSG && (!shapeNarrowed || isWriteCmd) && sg.MockSpent(mk.Name) {
										continue
									}
									if !yield(mk) {
										return
									}
								}
								for _, mk := range connectionTier {
									if !yield(mk) {
										return
									}
								}
							}
						}
					}
				}
			}
			if !useShapeCands && outsideKeyedPass && !giantMySQL && outsideSnap != nil && req.Header.Type == sCOM_STMT_PREP &&
				!opts.fullScan && !opts.wholeWalk && opts.probed == nil && opts.examined == nil &&
				(strictExact || opts.outsideSecondLook) {
				if prepMocks, okPrep := outsideSnap.prepareShapeCandidates(liveStatement, userBodyNoise); okPrep {
					useShapeCands = true
					usedOutsideShapePass = true
					if len(prepMocks) == 0 && opts.shapeIndexNeverRecorded != nil {
						*opts.shapeIndexNeverRecorded = true
					}
					candidates = func(yield func(*models.Mock) bool) {
						for _, mk := range outsideAheadMocks {
							if mk == nil || outsideCache.isDeleted(mk.Name) {
								continue
							}
							if !yield(mk) {
								return
							}
						}
						if !outsideCache.yieldOrdered(mockDb, prepMocks, yield) {
							return
						}
						for _, mk := range connectionTier {
							if !yield(mk) {
								return
							}
						}
					}
				}
			}
			if !useShapeCands && exactServing && !isMockReplay && mysqlExactMatching(mockDb) && keyedPass && mockDb.IsTestWindowActive() && !outsideKeyedPass && !outside && !giantMySQL &&
				req.Header.Type == sCOM_STMT_EXEC && liveExec.identity != "" && !opts.fullScan && !opts.wholeWalk &&
				opts.probed == nil && opts.examined == nil && strictExact && !opts.exactOnly {
				if sessSnap := getMySQLSessionShapeSnapshot(mockDb, opts.openTestName); sessSnap != nil && !sessSnap.hasUnnamedExec(nil) {
					execSingle, execBucket := sessSnap.lookup(mysqlOutsideIdxExecute, keyExecute+foldKey(liveExec.identity), nil)
					if execSingle != nil && len(execBucket) == 0 {
						execBucket = []*models.Mock{execSingle}
					}
					if integrations.WindowKindActive(mockDb, models.MySQL) || len(execBucket) >= int(mysqlShapeBucketMinRAMBucket.Load()) {
						sessionShapeSnap = sessSnap
						usedSessionShapePass = true
						useShapeCands = true
						sg, hasSG := mockDb.(integrations.StagingGenerations)
						candidates = func(yield func(*models.Mock) bool) {
							stopped := false
							usedOwnedOnly := false
							if sr, okSR := mockDb.(integrations.SharedReads); okSR {
								if owned, okOwn := sr.OwnedUnanswered(); okOwn {
									usedOwnedOnly = true
									for _, mk := range owned {
										if stopped = !yield(mk); stopped {
											break
										}
									}
								}
							}
							if !usedOwnedOnly {
								if ranges {
									if err := ranger.RangePerTestMocksInWindow(func(mk *models.Mock) bool {
										stopped = !yield(mk)
										return !stopped
									}); err != nil {
										walkErr = err
										return
									}
								} else {
									for _, mk := range perTestTier {
										if stopped = !yield(mk); stopped {
											break
										}
									}
								}
							}
							if stopped {
								return
							}
							ramCands := execBucket
							shapeNarrowed := false
							isExecWrite := mysqlCommandIsWrite(req, decodeCtx)
							sbRes := tryMySQLShapeBucketRAM(ctx, logger, mockDb, gate, req, liveExec.identity, liveExecParams, false, decodeCtx, noiseEngine, userBodyNoise, opts, false, ramCands)
							switch sbRes.outcome {
							case mysqlShapeBucketNeverRecorded:
								ramCands = nil
								if opts.shapeIndexNeverRecorded != nil {
									*opts.shapeIndexNeverRecorded = true
								}
							case mysqlShapeBucketRefused:
								ramCands = nil
								if opts.outsidePauseRefused != nil {
									*opts.outsidePauseRefused = true
								}
							case mysqlShapeBucketServed:
								if sbRes.served != nil {
									shapeBucketServed = sbRes.served
									shapeBucketNoConsume = sbRes.noConsume
									return
								}
							case mysqlShapeBucketNarrowed:
								ramCands = sbRes.candidates
								shapeNarrowed = true
							}
							for _, mk := range ramCands {
								if mk == nil {
									continue
								}
								if hasSG && (!shapeNarrowed || isExecWrite) && sg.MockSpent(mk.Name) {
									continue
								}
								if !yield(mk) {
									return
								}
							}
							for _, mk := range connectionTier {
								if !yield(mk) {
									return
								}
							}
						}
					}
				}
			}
			if !useShapeCands && exactServing && !isMockReplay && mysqlExactMatching(mockDb) && keyedPass && mockDb.IsTestWindowActive() && !outsideKeyedPass && !outside && !giantMySQL &&
				req.Header.Type == sCOM_STMT_PREP && !opts.fullScan && !opts.wholeWalk &&
				opts.probed == nil && opts.examined == nil && strictExact && !opts.exactOnly {
				if sessSnap := getMySQLSessionShapeSnapshot(mockDb, opts.openTestName); sessSnap != nil {
					if prepMocks, okPrep := sessSnap.prepareShapeCandidates(liveStatement, userBodyNoise); okPrep {
						sessionShapeSnap = sessSnap
						usedSessionShapePass = true
						useShapeCands = true
						candidates = func(yield func(*models.Mock) bool) {
							stopped := false
							usedOwnedOnly := false
							if sr, okSR := mockDb.(integrations.SharedReads); okSR {
								if owned, okOwn := sr.OwnedUnanswered(); okOwn {
									usedOwnedOnly = true
									for _, mk := range owned {
										if stopped = !yield(mk); stopped {
											break
										}
									}
								}
							}
							if !usedOwnedOnly {
								if ranges {
									if err := ranger.RangePerTestMocksInWindow(func(mk *models.Mock) bool {
										stopped = !yield(mk)
										return !stopped
									}); err != nil {
										walkErr = err
										return
									}
								} else {
									for _, mk := range perTestTier {
										if stopped = !yield(mk); stopped {
											break
										}
									}
								}
							}
							if stopped {
								return
							}
							for _, mk := range prepMocks {
								if mk == nil {
									continue
								}
								if !yield(mk) {
									return
								}
							}
							for _, mk := range connectionTier {
								if !yield(mk) {
									return
								}
							}
						}
					}
				}
			}
			if !useShapeCands {
				if pool == nil {
					if err := loadPool(); err != nil {
						return nil, false, nil, err
					}
				}
				candidates = fullPoolCandidates()
			}
		}
		maxMatchedCount, matchedResp, matchedMock, scoreTop = 0, nil, nil, 0
		queryMatched, stmtMatched, execDecided = false, false, false
		maskedQueryOwnCands, maskedQueryPoolCands = nil, nil
		matchedQueryUsedMask, matchedExecUsedMask = false, false
		maskedExecOwnCands, maskedExecPoolCands = nil, nil
		closeExactMatch, initDbExactMatch = false, false
		initDbKnownPair, initDbUnclearReason, initDbRecSchema, initDbLiveSchema = false, "", "", ""
		bestPartialMock, bestPartialQuery = nil, ""
		nearestMock, nearestQuery, nearestPrefix = nil, "", 0
		fallbacks.reset()
		defExecResp, defExecMock, defExecRank, defExecUsed = nil, nil, 0, false
		defExecRespTest, defExecMockTest, defExecTestUsed = nil, nil, false
		if exactReadClaimRelease != nil {
			exactReadClaimRelease(false)
			exactReadClaimRelease, exactReadClaimedMock = nil, nil
		}
		exactReadRepeat = false
		exactReadCands = exactReadCands[:0]
		paramsOnlyRespWindow, paramsOnlyMockWindow = nil, nil
		paramsOnlyResp, paramsOnlyMock = nil, nil
		lostExactOwnResp, lostExactOwnMock, lostExactOwnCount = nil, nil, 0
		queryLiteralCands = nil
		maskedNullQueryCands = nil
		maskedExecOwnFallbackCands = nil
		outsideWriteQueryCands = nil
		prepDynTableCands = nil
		execDynTableCands = nil
		queryReorderedCands = nil
		prepReorderedCands = nil
		execReorderedCands = nil
		queryExactResp, queryExactMock, queryExactRank, queryExactUsed = nil, nil, 0, false
		queryUnowned = false
		unknownStatements = nil
		mysqlCandidates = 0
		gate.resetDiagnostics()
	}

	// COM_QUERY in-window fallback. The scan above takes an in-window
	// exact-text match eagerly (queryMatched=true, loop broken). If it
	// found ONLY an out-of-window exact-text match (a reusable
	// single-recording query, or a stateful read whose matching row was
	// recorded in a different test's window), serve that recorded
	// candidate rather than dropping to the score-based partial pick.
	queryNoTestExactChecked := false
	queryNoTestExact := false
	isQueryNoTestExact := func() bool {
		if !queryNoTestExactChecked {
			queryNoTestExactChecked = true
			if sameStatementOnly && !mysqlReqHasClockDateOrTime(req, liveStatement) {
				_, queryNoTestExact = mysqlSetExactRecordedMatchForDB(mockDb, req, decodeCtx)
			}
		}
		return queryNoTestExact
	}
	var msGateSQL string
	msGateParams := -1
	if req.Header != nil && req.Header.Type == sCOM_STMT_EXEC {
		msGateSQL = liveStmtQuery
		msGateParams = liveStatementParams
	} else {
		msGateSQL = liveStatement
	}
	var msUserBodyNoise map[string][]string
	if gate != nil {
		msUserBodyNoise = gate.userBodyNoise
	}
	msGate := newMySQLMayServeGate(mockDb, req, msGateSQL, msGateParams, msUserBodyNoise, nil)

	if req.Header.Type == sCOM_QUERY && !queryMatched && queryExactMock != nil {
		// An open test's explicitly marked own recording outranks another
		// test's exact recording, but NEVER steals an exact recording that
		// belongs to NO test (gap/startup recording).
		ownMarkedBeatsOtherExact := sameStatementOnly && noiseQueryFallbackMock != nil &&
			testsOwn(noiseQueryFallbackMock) && !testsOwn(queryExactMock) &&
			!mysqlMockBelongsToNoTestSetWide(mockDb, queryExactMock) && !isQueryNoTestExact()
		if !ownMarkedBeatsOtherExact {
			if isReadCmd && opts.probed == nil && exactReadClaimedMock == nil && len(exactReadCands) > 0 && (outside || (exactServing && !testsOwn(queryExactMock))) {
				if resolved, rep, rel := resolveMySQLExactReadUnderLock(mockDb, req, decodeCtx, exactReadCands, outside, hasCurPause, curPauseIdx, outsideWindowIdx, isPresentExactRead, olderExactReadPauseRank, opts.refused); resolved != nil {
					exactReadClaimRelease, exactReadClaimedMock, exactReadRepeat = rel, resolved, rep
					queryExactMock, queryExactResp = resolved, &resolved.Spec.MySQLResponses[0]
				}
			}
			matchedResp, matchedMock, queryMatched = queryExactResp, queryExactMock, true
		}
	}
	if req.Header.Type == sCOM_QUERY && !queryMatched && matchedMock == nil && shapeBucketServed != nil && len(shapeBucketServed.Spec.MySQLResponses) > 0 {
		if shapeBucketNoConsume {
			return &shapeBucketServed.Spec.MySQLResponses[0], true, nil, nil
		}
		deferToOwn := false
		if !outside {
			if len(maskedQueryOwnCands) > 0 || len(queryReorderedCands) > 0 || (noiseQueryFallbackMock != nil && testsOwn(noiseQueryFallbackMock)) {
				deferToOwn = true
			} else {
				for _, qc := range queryLiteralCands {
					if qc != nil && testsOwn(qc) {
						deferToOwn = true
						break
					}
				}
				if !deferToOwn {
					for _, nc := range noiseQueryFallbackCands {
						if nc != nil && testsOwn(nc) {
							deferToOwn = true
							break
						}
					}
				}
			}
		}
		if !deferToOwn {
			matchedResp, matchedMock, queryMatched = &shapeBucketServed.Spec.MySQLResponses[0], shapeBucketServed, true
			outsideWriteClaimed = true
		}
	}
	if req.Header.Type == sCOM_QUERY && !queryMatched && opts.outsideSecondLook && len(outsideSecondLookQueryCands) > 0 {
		// Second-look order: Step 1 exact (above) -> Step 2 clock-moving dates
		// (date rule 3) -> Step 3 fits through a mark -> remaining allowed.
		knownQueryExact := mysqlSetHasExactRecordedCall(mockDb, req, decodeCtx)
		if m := pickMySQLClockDistanceMockWithOutside(ctx, mockDb, gate, outsideSecondLookQueryCands, nil, liveStatement, req, false, true); m != nil {
			matchedResp, matchedMock, queryMatched = &m.Spec.MySQLResponses[0], m, true
		} else if knownQueryExact {
			matchedResp, matchedMock = nil, nil
		} else {
			var markedCands []*models.Mock
			hasNonDateMarked := false
			for _, cand := range outsideSecondLookQueryCands {
				if cand != nil && len(cand.Spec.MySQLResponses) > 0 && mysqlMockHasRequestMaskOrNoise(cand) &&
					!mysqlMockBelongsToOtherTestForDB(mockDb, cand, outside) &&
					gate.allowsLiterals(cand) {
					markedCands = append(markedCands, cand)
					if !hasNonDateMarked && mysqlMockHasNonDateReqNoiseForReq(cand, req, liveStatement, decodeCtx) {
						hasNonDateMarked = true
					}
				}
			}
			if hasNonDateMarked && !live.isDML && mysqlSetHasUnmarkedMovedDateMatch(ctx, mockDb, req, liveStatement, decodeCtx) {
				dateOnly := make([]*models.Mock, 0, len(markedCands))
				for _, cand := range markedCands {
					if !mysqlMockHasNonDateReqNoiseForReq(cand, req, liveStatement, decodeCtx) {
						dateOnly = append(dateOnly, cand)
					}
				}
				markedCands = dateOnly
			}
			if markedQ := pickMySQLOutsideMaskedRead(mockDb, markedCands); markedQ != nil {
				matchedResp, matchedMock, queryMatched = &markedQ.Spec.MySQLResponses[0], markedQ, true
			}
		}
	}
	if req.Header.Type == sCOM_QUERY && !queryMatched && matchedMock == nil && outsideWriteStrict && !opts.exactOnly && (len(outsideWriteQueryCands) > 0 || len(outsideUsedShapeCands) > 0) &&
		(!mysqlSetHasExactRecordedCall(mockDb, req, decodeCtx) || mysqlReqHasClockDateOrTime(req, liveStatement)) {
		pauseQueryCands := outsideWriteQueryCands
		if len(outsideUsedShapeCands) > 0 {
			pauseQueryCands = append(append([]*models.Mock(nil), outsideWriteQueryCands...), outsideUsedShapeCands...)
		}
		if m, pauseRef := pickMySQLOutsideChangedWriteMockWithPause(ctx, mockDb, gate, pauseQueryCands, liveStatement, req, -1, decodeCtx, opts.outsideSecondLookEval); m != nil {
			matchedResp, matchedMock = &m.Spec.MySQLResponses[0], m
			outsideWriteClaimed = true
		} else if pauseRef && opts.outsidePauseRefused != nil && !outsideWriteQueryCandsCapped {
			*opts.outsidePauseRefused = true
		} else if isMySQLOutsideStrictBypassed(mockDb) && len(pauseQueryCands) > 0 {
			if picked := pickMySQLStrictBypassWriteCand(mockDb, pauseQueryCands, liveStatement, req, -1); picked != nil {
				matchedResp, matchedMock = &picked.Spec.MySQLResponses[0], picked
			}
		}
	}
	skipClockCand := func(m *models.Mock) bool {
		if skippedAtCommandPhase(m) || isAhead(m) {
			return true
		}
		if outside && mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
			return true
		}
		if outsideWriteStrict && (isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) || mysqlOwnAuthRefusalKnown(mockDb, m, decodeCtx)) {
			return true
		}
		if opts.refused != nil {
			if _, refused := opts.refused[m]; refused {
				return true
			}
		}
		return false
	}
	if req.Header.Type == sCOM_QUERY && strictExact && !opts.exactOnly && matchedMock != nil && !matchedQueryUsedMask &&
		mysqlEqualMockNeedsClockCheck(mockDb, req, liveStatement, matchedMock) {
		if pool == nil {
			_ = loadPool()
		}
		if alt := preferMySQLClockDistanceOverEqual(ctx, logger, mockDb, gate, pool, testsOwn, liveStatement, req, matchedMock, statementQuery, skipClockCand, opts.probed != nil); !outsideWriteClaimed && alt != nil {
			if outsideWriteStrict && alt != matchedMock {
				if claimMySQLOutsideChangedMock(mockDb, alt.Name) {
					if outsideWriteClaimed {
						unclaimMySQLOutsideChangedMock(mockDb, matchedMock.Name)
					}
					outsideWriteClaimed = true
					matchedResp, matchedMock, queryMatched = &alt.Spec.MySQLResponses[0], alt, true
				}
			} else {
				matchedResp, matchedMock, queryMatched = &alt.Spec.MySQLResponses[0], alt, true
			}
		}
	}
	// Under exact matching, when the winning ownership tier matched only via
	// mock.Noise-masked inline literals, prefer a candidate whose
	// (placeholder, liveValue) pair is already known in this test; otherwise
	// serve the first unused recording in recorded order with one per-set
	// notice (never refusing). noteMySQLMaskedServe below emits the single
	// per-set Info notice for any masked serve.
	if req.Header.Type == sCOM_QUERY && !queryMatched && sameStatementOnly && !outside && !isMockReplay && !opts.exactOnly &&
		len(maskedQueryOwnCands) == 0 && (matchedMock == nil || !testsOwn(matchedMock)) {
		hasOwnQueryCand := false
		for _, qc := range queryLiteralCands {
			if qc != nil && testsOwn(qc) {
				hasOwnQueryCand = true
				break
			}
		}
		if !hasOwnQueryCand {
			for _, nc := range noiseQueryFallbackCands {
				if nc != nil && testsOwn(nc) {
					hasOwnQueryCand = true
					break
				}
			}
		}
		if !hasOwnQueryCand {
			for _, mc := range maskedNullQueryCands {
				if mc != nil && testsOwn(mc) {
					hasOwnQueryCand = true
					break
				}
			}
		}
		if _, _, hasPauseSched := integrations.CurrentPauseIndex(mockDb); hasPauseSched || (mysqlCommandIsWrite(req, decodeCtx) && (len(queryLiteralCands) > 0 || len(outsideUsedShapeCands) > 0)) {
			spentExactOwn := false
			if opts.probed == nil && opts.checkSpentExactOwn != nil {
				_, _, spentExactOwn, _ = opts.checkSpentExactOwn(queryLiteralCands, testsOwn, liveStatement)
			}
			var openOutQueryCands []*models.Mock
			if !spentExactOwn {
				for _, mc := range maskedQueryPoolCands {
					if mc.mock != nil && !testsOwn(mc.mock) && !mysqlOutsideWriteBelongsToAnyTest(mockDb, mc.mock) {
						openOutQueryCands = append(openOutQueryCands, mc.mock)
					}
				}
				for _, qc := range queryLiteralCands {
					if qc != nil && !testsOwn(qc) && !mysqlOutsideWriteBelongsToAnyTest(mockDb, qc) {
						openOutQueryCands = append(openOutQueryCands, qc)
					}
				}
				for _, nc := range noiseQueryFallbackCands {
					if nc != nil && !testsOwn(nc) && !mysqlOutsideWriteBelongsToAnyTest(mockDb, nc) {
						openOutQueryCands = append(openOutQueryCands, nc)
					}
				}
				for _, um := range outsideUsedShapeCands {
					if um != nil && !testsOwn(um) && !mysqlOutsideWriteBelongsToAnyTest(mockDb, um) {
						openOutQueryCands = append(openOutQueryCands, um)
					}
				}
			}
			if len(openOutQueryCands) > 0 && (mysqlCommandIsWrite(req, decodeCtx) || len(maskedQueryPoolCands) > 0) &&
				(hasPauseSched || isSingleUsedMySQLOutsideCand(mockDb, openOutQueryCands)) {
				if hasOwnQueryCand {
					// Own test recordings always take precedence over outside
					// recordings; defer the outside decision until own matching
					// fails to find a fit.
					deferredOpenOutQueryCands = openOutQueryCands
					if matchedMock != nil && matchedQueryUsedMask && !testsOwn(matchedMock) {
						deferredMaskedQueryMock, deferredMaskedQueryResp = matchedMock, matchedResp
						matchedMock, matchedResp = nil, nil
					}
				} else if pm, outcome := decideMySQLOutsidePauseMock(ctx, mockDb, gate, openOutQueryCands, liveStatement, req, -1, decodeCtx, mysqlCommandIsWrite(req, decodeCtx), true, opts.outsideSecondLookEval); outcome == mysqlOutsidePauseServed && pm != nil {
					matchedResp, matchedMock, queryMatched = &pm.Spec.MySQLResponses[0], pm, true
					outsideWriteClaimed = true
				} else if outcome == mysqlOutsidePauseRefused && hasPauseSched {
					openTestOutsidePauseRefused = true
					if opts.outsidePauseRefused != nil {
						*opts.outsidePauseRefused = true
					}
					matchedMock, matchedResp = nil, nil
				}
			}
		}
	}
	if req.Header.Type == sCOM_QUERY && !queryMatched && !openTestOutsidePauseRefused && len(deferredOpenOutQueryCands) == 0 && sameStatementOnly && matchedMock != nil && matchedQueryUsedMask {
		cands := maskedQueryPoolCands
		if testsOwn(matchedMock) {
			cands = maskedQueryOwnCands
		}
		if len(cands) > 1 {
			liveSQL := live.identity
			if !live.ready {
				if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
					liveSQL = sqlStatementIdentity(qp.Query)
				}
			}
			fbResp, fbMock := matchedResp, matchedMock
			if testsOwn(matchedMock) {
				cands = orderSliceByOwnAuth(mockDb, cands, func(c maskedQueryCand) *models.Mock { return c.mock }, decodeCtx)
				fbResp, fbMock = cands[0].resp, cands[0].mock
				matchedResp, matchedMock = pickMaskedQueryCand(mockDb, msGate, cands, fbResp, fbMock, liveSQL)
			} else if outside && !windowActive && !live.isDML {
				mocks := make([]*models.Mock, 0, len(cands))
				for _, c := range cands {
					mocks = append(mocks, c.mock)
				}
				if picked := pickMySQLOutsideMaskedRead(mockDb, mocks); picked != nil {
					matchedResp, matchedMock = &picked.Spec.MySQLResponses[0], picked
				}
			} else {
				matchedResp, matchedMock = pickMaskedQueryCand(mockDb, msGate, cands, fbResp, fbMock, liveSQL)
			}
		}
	}
	// A noise-marked recording must never answer a read whose exact or
	// moved-date unmarked call is recorded elsewhere in the set (any pause,
	// test, or disk).
	if req.Header.Type == sCOM_QUERY && !queryMatched && matchedMock != nil && (outside || sameStatementOnly) &&
		!testsOwn(matchedMock) && !live.isDML &&
		(matchedQueryUsedMask || mysqlMockHasRequestMaskOrNoise(matchedMock)) &&
		(mysqlSetHasExactRecordedCall(mockDb, req, decodeCtx) ||
			(mysqlMockHasNonDateReqNoiseForReq(matchedMock, req, liveStatement, decodeCtx) &&
				mysqlSetHasUnmarkedMovedDateMatch(ctx, mockDb, req, liveStatement, decodeCtx))) {
		matchedResp, matchedMock = nil, nil
	}
	// Known-recorded-call guard: when an exact matching recording for req
	// exists anywhere in the staged set (used, unused, outside a test, or in
	// another test), the live value is known, not app-made:
	// - READ: never fit against another recording unless every differing
	//   literal/parameter/table is a calendar date/period at the exact same
	//   clock distance (pickMySQLClockDistanceMock / DynamicTableMock).
	// - WRITE: when not yet sent by this test (!writeRepeatRefused), check
	//   calendar clock-distance own twins first, then allow only own
	//   app-made/measured/order diffs (never VerdictUnclear or lending);
	//   same-test repeated writes stay refused.
	knownRecordedChecked := false
	knownRecordedCall := false
	isKnownRecordedCall := func() bool {
		if !knownRecordedChecked {
			knownRecordedChecked = true
			if sameStatementOnly {
				knownRecordedCall = mysqlSetHasExactRecordedCall(mockDb, req, decodeCtx)
			}
		}
		return knownRecordedCall
	}
	isKnownRecordedRead := func() bool {
		return !mysqlCommandIsWrite(req, decodeCtx) && isKnownRecordedCall()
	}
	isKnownRecordedWrite := func() bool {
		return mysqlCommandIsWrite(req, decodeCtx) && isKnownRecordedCall()
	}
	// Excused-drift matching for COM_QUERY inline literals & read attributes:
	// answered exact own recording runs BEFORE look-alikes so d1,d1,d2 returns
	// 1,1,2 for reads and 1,refused,2 for writes without stealing a look-alike.
	queryLiteralWriteRepeatRefused := false
	var deferredDetectUnclearQuery *models.Mock
	if req.Header.Type == sCOM_QUERY && !queryMatched && !openTestOutsidePauseRefused && (matchedMock == nil || (matchedQueryUsedMask && noiseQueryFallbackMock != nil)) && (sameStatementOnly || (strictExact && outside && !outsideWriteStrict)) && !opts.exactOnly && len(queryLiteralCands) > 0 {
		prevMaskedMock, prevMaskedResp := matchedMock, matchedResp
		matchedMock, matchedResp = nil, nil
		hasUnusedOwnNoiseQuery := noiseQueryFallbackMock != nil && testsOwn(noiseQueryFallbackMock)
		writeRepeatRefused := false
		var deferredQuerySpentResp *mysql.Response
		if opts.probed == nil && opts.checkSpentExactOwn != nil {
			if pairedMock, spentResp, found, isWrite := opts.checkSpentExactOwn(queryLiteralCands, testsOwn, liveStatement); pairedMock != nil {
				matchedResp, matchedMock, queryMatched = &pairedMock.Spec.MySQLResponses[0], pairedMock, true
			} else if found {
				if hasUnusedOwnNoiseQuery {
					if !isWrite && spentResp != nil {
						deferredQuerySpentResp = spentResp
					}
				} else {
					if !isWrite && spentResp != nil {
						return spentResp, true, nil, nil
					}
					writeRepeatRefused = true
				}
			}
		}
		// Equal-at-every-unmasked-place outside recording (deferred behind an
		// own/Concurrent candidate) runs AFTER exact-own and repeat doors and
		// BEFORE own look-alike pickers so an Unclear look-alike (e.g. worker-1
		// vs worker-2 with UUID tokens) never steals worker-1.
		hasDeferredMaskedQuery := deferredMaskedQueryMock != nil || len(maskedQueryPoolCands) > 0
		if !hasDeferredMaskedQuery && len(deferredOpenOutQueryCands) > 0 && mysqlCommandIsWrite(req, decodeCtx) {
			if !live.ready {
				if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
					live.fill(qp.Query)
				}
			}
			liveSQL := live.identity
			for _, cand := range deferredOpenOutQueryCands {
				if cand == nil || len(cand.Spec.MySQLRequests) == 0 {
					continue
				}
				recQP, _ := cand.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket)
				if recQP == nil {
					continue
				}
				if mysqlQueryEqualAtUnmaskedPlaces(sqlStatementIdentity(recQP.Query), liveSQL, live.maskedLiterals(), mysqlRequestNoiseChecker(cand)) {
					hasDeferredMaskedQuery = true
					break
				}
			}
		}
		if matchedMock == nil && !openTestOutsidePauseRefused && !writeRepeatRefused &&
			len(deferredOpenOutQueryCands) > 0 && sameStatementOnly && !opts.exactOnly &&
			hasDeferredMaskedQuery &&
			len(maskedQueryOwnCands) == 0 && !isQueryNoTestExact() {
			candsToDecide := deferredOpenOutQueryCands
			deferredOpenOutQueryCands = nil
			_, _, hasDeferredPauseSched := integrations.CurrentPauseIndex(mockDb)
			isDeferredWrite := mysqlCommandIsWrite(req, decodeCtx)
			if pm, outcome := decideMySQLOutsidePauseMock(ctx, mockDb, gate, candsToDecide, liveStatement, req, -1, decodeCtx, isDeferredWrite, true, opts.outsideSecondLookEval); outcome == mysqlOutsidePauseServed && pm != nil {
				matchedResp, matchedMock, queryMatched = &pm.Spec.MySQLResponses[0], pm, true
				outsideWriteClaimed = true
			} else if outcome == mysqlOutsidePauseRefused {
				deferredMaskedQueryRefused = true
				if hasDeferredPauseSched {
					openTestOutsidePauseRefused = true
					if opts.outsidePauseRefused != nil {
						*opts.outsidePauseRefused = true
					}
				}
			} else {
				cands := maskedQueryPoolCands
				var fbMock *models.Mock
				var fbResp *mysql.Response
				if !isDeferredWrite {
					fbMock, fbResp = deferredMaskedQueryMock, deferredMaskedQueryResp
				} else {
					if deferredMaskedQueryMock != nil &&
						!isMySQLMockServedInReplay(mockDb, deferredMaskedQueryMock.Name) &&
						!mysqlStoreOutsideUsed(mockDb, deferredMaskedQueryMock.Name) {
						if unused, _ := mysqlOutsideFilterChangedUsed(mockDb, []*models.Mock{deferredMaskedQueryMock}); len(unused) > 0 {
							fbMock, fbResp = deferredMaskedQueryMock, deferredMaskedQueryResp
						}
					}
					if len(cands) > 0 {
						unusedCands := make([]maskedQueryCand, 0, len(cands))
						for _, c := range cands {
							if c.mock == nil || isMySQLMockServedInReplay(mockDb, c.mock.Name) || mysqlStoreOutsideUsed(mockDb, c.mock.Name) {
								continue
							}
							if unused, _ := mysqlOutsideFilterChangedUsed(mockDb, []*models.Mock{c.mock}); len(unused) == 0 {
								continue
							}
							unusedCands = append(unusedCands, c)
						}
						cands = unusedCands
					}
				}
				if len(cands) > 1 {
					liveSQL := live.identity
					if !live.ready {
						if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
							liveSQL = sqlStatementIdentity(qp.Query)
						}
					}
					if fbMock == nil {
						fbResp, fbMock = cands[0].resp, cands[0].mock
					}
					fbResp, fbMock = pickMaskedQueryCand(mockDb, msGate, cands, fbResp, fbMock, liveSQL)
				} else if len(cands) == 1 && fbMock == nil {
					fbResp, fbMock = cands[0].resp, cands[0].mock
				}
				if fbMock != nil {
					if !isDeferredWrite || claimMySQLOutsideChangedMock(mockDb, fbMock.Name) {
						matchedResp, matchedMock = fbResp, fbMock
						if isDeferredWrite {
							queryMatched = true
							outsideWriteClaimed = true
						}
					} else {
						deferredMaskedQueryRefused = true
					}
				} else if isDeferredWrite {
					deferredMaskedQueryRefused = true
				}
			}
		}
		if matchedMock == nil && !openTestOutsidePauseRefused && !deferredMaskedQueryRefused {
			qp, _ := req.Message.(*mysql.QueryPacket)
			var sqlText string
			if qp != nil {
				sqlText = qp.Query
			}
			orderedCands := orderMySQLCandsByBoundTx(orderMySQLCandsByOwnAuth(mockDb, queryLiteralCands, decodeCtx), bound)
			detectOpenQ := !outside && noiseEngine != nil && noiseEngine.DetectionEnabled() && !noiseEngine.StrictEnabled() && !integrations.LearnEnded(mockDb)
			if isKnownRecordedRead() {
				if !detectOpenQ {
					if m := pickMySQLClockDistanceMockWithOutsideProbed(ctx, mockDb, gate, orderedCands, testsOwn, liveStatement, req, false, true, opts.probed != nil); m != nil {
						if opts.probed == nil {
							noticeMySQLClockDistanceOnce(logger, mockDb, sqlLogShape(liveStatement))
						}
						matchedResp, matchedMock, queryMatched = &m.Spec.MySQLResponses[0], m, true
					} else if m := pickMySQLOrderOnlyOwnMock(ctx, mockDb, gate, &gate.literalVerdicts, literalsLeftOut, orderedCands, testsOwn, liveStatement, req); m != nil {
						matchedResp, matchedMock, queryMatched = &m.Spec.MySQLResponses[0], m, true
					} else if calCands := filterOwnCalendarDateCands(ctx, gate, orderedCands, testsOwn, liveStatement, req, false, false); len(calCands) > 0 {
						if pick := pickExcusedMySQLMockWithOpts(ctx, logger, mockDb, gate, &gate.literalVerdicts, literalsLeftOut, calCands, testsOwn, sqlText, req, false, opts.probed != nil); pick.mock != nil {
							matchedResp, matchedMock, queryMatched = &pick.mock.Spec.MySQLResponses[0], pick.mock, true
						}
					} else if calDyn := filterOwnCalendarDateCands(ctx, gate, orderedCands, testsOwn, liveStatement, req, false, true); len(calDyn) > 0 {
						if pick := pickExcusedMySQLMockWithOpts(ctx, logger, mockDb, gate, &gate.literalVerdicts, literalsLeftOut, calDyn, testsOwn, sqlText, req, false, opts.probed != nil); pick.mock != nil {
							matchedResp, matchedMock, queryMatched = &pick.mock.Spec.MySQLResponses[0], pick.mock, true
						}
					}
				}
			} else {
				knownWrite := isKnownRecordedWrite()
				if !writeRepeatRefused && !detectOpenQ {
					if m := pickMySQLClockDistanceMockWithOutsideProbed(ctx, mockDb, gate, orderedCands, testsOwn, liveStatement, req, false, !knownWrite, opts.probed != nil); m != nil {
						if knownWrite && opts.probed == nil {
							noticeMySQLClockDistanceOnce(logger, mockDb, sqlLogShape(liveStatement))
						}
						matchedResp, matchedMock, queryMatched = &m.Spec.MySQLResponses[0], m, true
					} else if knownWrite {
						if calCands := filterOwnCalendarDateCands(ctx, gate, orderedCands, testsOwn, liveStatement, req, false, false); len(calCands) > 0 {
							if pick := pickExcusedMySQLMockWithOpts(ctx, logger, mockDb, gate, &gate.literalVerdicts, literalsLeftOut, calCands, testsOwn, sqlText, req, false, opts.probed != nil); pick.mock != nil {
								matchedResp, matchedMock, queryMatched = &pick.mock.Spec.MySQLResponses[0], pick.mock, true
							}
						} else if calDyn := filterOwnCalendarDateCands(ctx, gate, orderedCands, testsOwn, liveStatement, req, false, true); len(calDyn) > 0 {
							if pick := pickExcusedMySQLMockWithOpts(ctx, logger, mockDb, gate, &gate.literalVerdicts, literalsLeftOut, calDyn, testsOwn, sqlText, req, false, opts.probed != nil); pick.mock != nil {
								matchedResp, matchedMock, queryMatched = &pick.mock.Spec.MySQLResponses[0], pick.mock, true
							}
						}
					}
				}
				if matchedMock == nil && !detectOpenQ && opts.probed == nil && !writeRepeatRefused && !knownWrite && opts.checkSpentOwnClockRead != nil {
					if m := opts.checkSpentOwnClockRead(liveStatement); m != nil && msGate.Allow(m) {
						// Only repeat a spent own clock read when no unused own
						// recording is app-made to the judge (e.g. a slow-LLM
						// second read 25s after recording vs ~0s live).
						probe := pickExcusedMySQLMockWithOpts(ctx, logger, mockDb, gate, &gate.literalVerdicts, literalsLeftOut, orderedCands, testsOwn, sqlText, req, false, true)
						if probe.mock == nil || !testsOwn(probe.mock) || probe.verdict != dynamicval.VerdictAppMinted ||
							!mysqlCandidateWithinSlowClockWindow(mockDb, probe.mock, gate, liveStatement, req, newMySQLDynamicValBaseOpts(nil, mockDb), 5*time.Minute) {
							noticeMySQLSpentReadFallbackOnce(logger, mockDb, m.Name, sqlLogShape(liveStatement))
							return &m.Spec.MySQLResponses[0], true, nil, nil
						}
					}
				}
				if matchedMock == nil {
					excOwn := testsOwn
					excAppOnly := writeRepeatRefused || knownWrite
					excCands := orderedCands
					excLogger := logger
					allowAppStartOrdinary := outside && isMySQLAtAppStart(mockDb) && !isMySQLScopedMockReplayWithoutExactView(mockDb) && !isMySQLLockTableSQL(liveStatement)
					if outside {
						excOwn = nil
						excAppOnly = !allowAppStartOrdinary
						excCands = filterMySQLOutsideUnownedCands(mockDb, orderedCands)
						excLogger = nil
					}
					if !live.isDML && !knownWrite && len(excCands) > 0 {
						hasNonDateMarked := false
						for _, c := range excCands {
							if c != nil && mysqlMockHasRequestMaskOrNoise(c) &&
								!mysqlMockBelongsToOtherTestForDB(mockDb, c, outside) {
								if !hasNonDateMarked && mysqlMockHasNonDateReqNoiseForReq(c, req, liveStatement, decodeCtx) {
									hasNonDateMarked = true
								}
							}
						}
						if hasNonDateMarked && (mysqlSetHasExactRecordedCall(mockDb, req, decodeCtx) || mysqlSetHasUnmarkedMovedDateMatch(ctx, mockDb, req, liveStatement, decodeCtx)) {
							unmarkedOnly := make([]*models.Mock, 0, len(excCands))
							for _, c := range excCands {
								if c != nil && !mysqlMockHasNonDateReqNoiseForReq(c, req, liveStatement, decodeCtx) {
									unmarkedOnly = append(unmarkedOnly, c)
								}
							}
							excCands = unmarkedOnly
						}
					}
					if len(excCands) > 0 {
						// When open-test auto-learning is active, defer
						// pickExcusedMySQLMockWithOpts until after
						// pickAutoLearnMySQLDecision so CollectForLearn runs
						// first and transient recorded-set load errors never
						// poison DynamicValOriginIndex before a retry.
						if !detectOpenQ {
							if pick := pickExcusedMySQLMockWithOpts(ctx, excLogger, mockDb, gate, &gate.literalVerdicts, literalsLeftOut, excCands, excOwn, sqlText, req, excAppOnly, opts.probed != nil || outside); pick.mock != nil &&
								(!outside || pick.verdict == dynamicval.VerdictAppMinted || pick.measuredOnly || allowAppStartOrdinary || pick.unclearReason == dynamicval.ReasonAppStartCollidingValue) {
								matchedResp, matchedMock, queryMatched = &pick.mock.Spec.MySQLResponses[0], pick.mock, true
								if outside {
									outsideChangedPicked = true
									if pick.verdict != dynamicval.VerdictAppMinted && !pick.measuredOnly {
										noteMySQLOutsideServe(logger, mockDb, pick.mock.Name)
									}
								}
							}
						}
					}
					if matchedMock == nil && !outside && !mysqlCommandIsWrite(req, decodeCtx) {
						hasOwnQ := false
						for _, qc := range orderedCands {
							if qc != nil && testsOwn(qc) {
								hasOwnQ = true
								break
							}
						}
						if !hasOwnQ {
							if fm := pickMySQLOutsideFilterRead(mockDb, orderedCands, liveStatement, req, decodeCtx); fm != nil {
								matchedResp, matchedMock, queryMatched = &fm.Spec.MySQLResponses[0], fm, true
								outsideFilterReadPicked = true
							}
						}
					}
				}
			}
		}
		if matchedMock == nil && !openTestOutsidePauseRefused && !deferredMaskedQueryRefused && noiseQueryFallbackMock != nil && !writeRepeatRefused &&
			!isQueryNoTestExact() &&
			(mysqlCommandIsWrite(req, decodeCtx) ||
				!mysqlMockHasNonDateReqNoiseForReq(noiseQueryFallbackMock, req, liveStatement, decodeCtx) ||
				!mysqlSetHasUnmarkedMovedDateMatch(ctx, mockDb, req, liveStatement, decodeCtx)) {
			outsideWriteNoise := outside && mysqlCommandIsWrite(req, decodeCtx)
			var bestNoiseMock *models.Mock
			if outside && !outsideWriteNoise {
				orderedNoise := orderMySQLCandsByBoundTx(orderMySQLCandsByOwnAuth(mockDb, noiseQueryFallbackCands, decodeCtx), bound)
				bestNoiseMock = pickMySQLOutsideMaskedRead(mockDb, orderedNoise)
				if bestNoiseMock == nil {
					bestNoiseMock = noiseQueryFallbackMock
				}
			} else {
				if !outsideWriteNoise {
					bestNoiseMock = noiseQueryFallbackMock
				}
				if len(noiseQueryFallbackCands) > 1 || outsideWriteNoise {
					wantOwnNoise := testsOwn(noiseQueryFallbackMock)
					orderedNoise := orderMySQLCandsByBoundTx(orderMySQLCandsByOwnAuth(mockDb, noiseQueryFallbackCands, decodeCtx), bound)
					noiseOpts := newMySQLDynamicValBaseOpts(nil, mockDb)
					noiseOpts.AppZone = mysqlAppZoneOf(ctx)
					for {
						bestNoiseMock = nil
						if !outsideWriteNoise {
							bestNoiseMock = noiseQueryFallbackMock
						}
						var bestRank mysqlCandRank
						haveBest := false
						for idx, cand := range orderedNoise {
							if cand == nil || len(cand.Spec.MySQLResponses) == 0 {
								continue
							}
							if wantOwnNoise && !testsOwn(cand) {
								continue
							}
							if outsideWriteNoise && (isMySQLOutsideUsedByEitherLedger(mockDb, cand.Name) || mysqlOutsideWriteBelongsToAnyTest(mockDb, cand)) {
								continue
							}
							r := mysqlBuildNoiseAdmittedRank(mockDb, req, cand, liveStatement, -1, noiseOpts, idx)
							if outsideWriteNoise {
								if !haveBest {
									bestNoiseMock = cand
									bestRank = r
									haveBest = true
								} else if b, _ := r.outsideWriteBetter(bestRank); b {
									bestNoiseMock = cand
									bestRank = r
								}
							} else if !haveBest || r.betterThan(bestRank) {
								bestNoiseMock = cand
								bestRank = r
								haveBest = true
							}
						}
						if !outsideWriteNoise || bestNoiseMock == nil {
							break
						}
						if claimMySQLOutsideChangedMock(mockDb, bestNoiseMock.Name) {
							outsideWriteClaimed = true
							break
						}
					}
				}
			}
			if bestNoiseMock != nil &&
				!outside &&
				mysqlNoisePickHasEarlierMaskedOwnMock(mockDb, bestNoiseMock, queryLiteralCands, testsOwn, req, liveStatement, -1, userBodyNoise) {
				bestNoiseMock = nil
			}
			if bestNoiseMock != nil {
				matchedResp, matchedMock, queryMatched = &bestNoiseMock.Spec.MySQLResponses[0], bestNoiseMock, true
			}
		}
		if matchedMock != nil {
			matchedQueryUsedMask = false
			if outside {
				outsideChangedPicked = true
			}
		} else if prevMaskedMock != nil && !deferredMaskedQueryRefused && !isQueryNoTestExact() {
			matchedMock, matchedResp = prevMaskedMock, prevMaskedResp
		}
		queryLiteralWriteRepeatRefused = writeRepeatRefused
		if matchedMock == nil && deferredQuerySpentResp != nil {
			return deferredQuerySpentResp, true, nil, nil
		}
	}
	if req.Header.Type == sCOM_QUERY && !queryMatched && matchedMock == nil && !openTestOutsidePauseRefused && !deferredMaskedQueryRefused && sameStatementOnly && !opts.exactOnly && len(queryReorderedCands) > 0 {
		writeRepeatRefused := false
		if opts.probed == nil && opts.checkSpentExactOwn != nil {
			if pairedMock, spentResp, found, isWrite := opts.checkSpentExactOwn(queryReorderedCands, testsOwn, liveStatement); pairedMock != nil {
				matchedResp, matchedMock, queryMatched = &pairedMock.Spec.MySQLResponses[0], pairedMock, true
			} else if found {
				if !isWrite && spentResp != nil {
					return spentResp, true, nil, nil
				}
				writeRepeatRefused = true
			}
		}
		if matchedMock == nil {
			orderedCands := orderMySQLCandsByBoundTx(orderMySQLCandsByOwnAuth(mockDb, queryReorderedCands, decodeCtx), bound)
			if isKnownRecordedRead() {
				if m := pickMySQLClockDistanceMockProbed(ctx, mockDb, gate, orderedCands, testsOwn, liveStatement, req, true, opts.probed != nil); m != nil {
					matchedResp, matchedMock, queryMatched = &m.Spec.MySQLResponses[0], m, true
				} else if calCands := filterOwnCalendarDateCands(ctx, gate, orderedCands, testsOwn, liveStatement, req, true, false); len(calCands) > 0 {
					if pick := pickReorderedMySQLWriteMock(ctx, logger, mockDb, gate, calCands, testsOwn, liveStatement, req, false, opts.probed != nil); pick.mock != nil {
						matchedResp, matchedMock, queryMatched = &pick.mock.Spec.MySQLResponses[0], pick.mock, true
					}
				}
			} else {
				knownWrite := isKnownRecordedWrite()
				if !writeRepeatRefused && knownWrite {
					if m := pickMySQLClockDistanceMockProbed(ctx, mockDb, gate, orderedCands, testsOwn, liveStatement, req, true, opts.probed != nil); m != nil {
						matchedResp, matchedMock, queryMatched = &m.Spec.MySQLResponses[0], m, true
					} else if calCands := filterOwnCalendarDateCands(ctx, gate, orderedCands, testsOwn, liveStatement, req, true, false); len(calCands) > 0 {
						if pick := pickReorderedMySQLWriteMock(ctx, logger, mockDb, gate, calCands, testsOwn, liveStatement, req, false, opts.probed != nil); pick.mock != nil {
							matchedResp, matchedMock, queryMatched = &pick.mock.Spec.MySQLResponses[0], pick.mock, true
						}
					}
				}
				if matchedMock == nil {
					if pick := pickReorderedMySQLWriteMock(ctx, logger, mockDb, gate, orderedCands, testsOwn, liveStatement, req, writeRepeatRefused || knownWrite, opts.probed != nil); pick.mock != nil {
						matchedResp, matchedMock, queryMatched = &pick.mock.Spec.MySQLResponses[0], pick.mock, true
					}
				}
			}
		}
	}
	if req.Header.Type == sCOM_QUERY && !queryMatched && matchedMock == nil && !openTestOutsidePauseRefused && !deferredMaskedQueryRefused && !queryLiteralWriteRepeatRefused && !outside && sameStatementOnly && !opts.exactOnly && len(queryLiteralCands) > 0 && opts.probed == nil &&
		(noiseEngine == nil || (!noiseEngine.StrictEnabled() && !noiseEngine.DetectionEnabled())) && !isKnownRecordedRead() && !isQueryNoTestExact() {
		orderedCands := orderMySQLCandsByBoundTx(orderMySQLCandsByOwnAuth(mockDb, queryLiteralCands, decodeCtx), bound)
		if soleMock := pickMySQLSoleUnusedOwnCall(ctx, logger, mockDb, gate, orderedCands, testsOwn, isAhead, txAgrees, bound, liveStatement, -1, req, decodeCtx, isKnownRecordedWrite(), false); soleMock != nil {
			matchedResp, matchedMock, queryMatched = &soleMock.Spec.MySQLResponses[0], soleMock, true
			skipAutoLearnNoise = true
		}
	}
	if req.Header.Type == sCOM_QUERY && !queryMatched && matchedMock == nil && !openTestOutsidePauseRefused && !deferredMaskedQueryRefused && !queryLiteralWriteRepeatRefused && !outside && sameStatementOnly && !opts.exactOnly && (len(queryLiteralCands) > 0 || len(maskedNullQueryCands) > 0) && opts.probed == nil &&
		(noiseEngine == nil || !noiseEngine.StrictEnabled()) {
		fbCands := queryLiteralCands
		if len(maskedNullQueryCands) > 0 {
			if len(fbCands) == 0 {
				fbCands = maskedNullQueryCands
			} else {
				merged := make([]*models.Mock, 0, len(fbCands)+len(maskedNullQueryCands))
				merged = append(merged, fbCands...)
				merged = append(merged, maskedNullQueryCands...)
				fbCands = merged
			}
		}
		orderedCands := orderMySQLCandsByBoundTx(orderMySQLCandsByOwnAuth(mockDb, fbCands, decodeCtx), bound)
		if fbMock, fbNotice := pickMySQLMaskedOwnFallbackQuery(ctx, mockDb, orderedCands, sessionShapeSnap, testsOwn, liveStatement, &req); fbMock != nil {
			matchedResp, matchedMock, queryMatched = &fbMock.Spec.MySQLResponses[0], fbMock, true
			maskedOwnFallbackNotice = fbNotice
			skipAutoLearnNoise = true
		}
	}
	if req.Header.Type == sCOM_QUERY && !queryMatched && matchedMock == nil && len(deferredOpenOutQueryCands) > 0 && sameStatementOnly && !opts.exactOnly {
		_, _, hasDeferredPauseSched := integrations.CurrentPauseIndex(mockDb)
		isDeferredWrite := mysqlCommandIsWrite(req, decodeCtx)
		if pm, outcome := decideMySQLOutsidePauseMock(ctx, mockDb, gate, deferredOpenOutQueryCands, liveStatement, req, -1, decodeCtx, isDeferredWrite, true, opts.outsideSecondLookEval); outcome == mysqlOutsidePauseServed && pm != nil {
			matchedResp, matchedMock, queryMatched = &pm.Spec.MySQLResponses[0], pm, true
			outsideWriteClaimed = true
		} else if outcome == mysqlOutsidePauseRefused {
			if hasDeferredPauseSched {
				openTestOutsidePauseRefused = true
				if opts.outsidePauseRefused != nil {
					*opts.outsidePauseRefused = true
				}
			}
		} else if !isQueryNoTestExact() && (deferredMaskedQueryMock != nil || len(maskedQueryPoolCands) > 0) {
			cands := maskedQueryPoolCands
			var fbMock *models.Mock
			var fbResp *mysql.Response
			if !isDeferredWrite {
				fbMock, fbResp = deferredMaskedQueryMock, deferredMaskedQueryResp
			} else {
				if deferredMaskedQueryMock != nil &&
					!isMySQLMockServedInReplay(mockDb, deferredMaskedQueryMock.Name) &&
					!mysqlStoreOutsideUsed(mockDb, deferredMaskedQueryMock.Name) {
					if unused, _ := mysqlOutsideFilterChangedUsed(mockDb, []*models.Mock{deferredMaskedQueryMock}); len(unused) > 0 {
						fbMock, fbResp = deferredMaskedQueryMock, deferredMaskedQueryResp
					}
				}
				if len(cands) > 0 {
					unusedCands := make([]maskedQueryCand, 0, len(cands))
					for _, c := range cands {
						if c.mock == nil || isMySQLMockServedInReplay(mockDb, c.mock.Name) || mysqlStoreOutsideUsed(mockDb, c.mock.Name) {
							continue
						}
						if unused, _ := mysqlOutsideFilterChangedUsed(mockDb, []*models.Mock{c.mock}); len(unused) == 0 {
							continue
						}
						unusedCands = append(unusedCands, c)
					}
					cands = unusedCands
				}
			}
			if len(cands) > 1 {
				liveSQL := live.identity
				if !live.ready {
					if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
						liveSQL = sqlStatementIdentity(qp.Query)
					}
				}
				if fbMock == nil {
					fbResp, fbMock = cands[0].resp, cands[0].mock
				}
				fbResp, fbMock = pickMaskedQueryCand(mockDb, msGate, cands, fbResp, fbMock, liveSQL)
			} else if len(cands) == 1 && fbMock == nil {
				fbResp, fbMock = cands[0].resp, cands[0].mock
			}
			if fbMock != nil {
				if !isDeferredWrite || claimMySQLOutsideChangedMock(mockDb, fbMock.Name) {
					matchedResp, matchedMock = fbResp, fbMock
					if isDeferredWrite {
						queryMatched = true
						outsideWriteClaimed = true
					}
				}
			}
		}
	}
	if req.Header.Type == sCOM_QUERY && !queryMatched && matchedMock == nil && !openTestOutsidePauseRefused && !deferredMaskedQueryRefused && shapeBucketServed != nil && len(shapeBucketServed.Spec.MySQLResponses) > 0 {
		if shapeBucketNoConsume {
			if opts.served != nil {
				opts.served.mock = shapeBucketServed
			}
			return &shapeBucketServed.Spec.MySQLResponses[0], true, nil, nil
		}
		matchedResp, matchedMock, queryMatched = &shapeBucketServed.Spec.MySQLResponses[0], shapeBucketServed, true
		outsideWriteClaimed = true
	} else if req.Header.Type == sCOM_QUERY && shapeBucketServed != nil && !shapeBucketNoConsume && matchedMock != nil && matchedMock != shapeBucketServed {
		unclaimMySQLOutsideChangedMock(mockDb, shapeBucketServed.Name)
	}
	if req.Header.Type == sCOM_QUERY && !queryMatched && matchedMock == nil && !opts.exactOnly && opts.probed == nil && !mysqlCommandIsWrite(req, decodeCtx) && !isMySQLLearnRound(ctx) && !isMockReplay {
		if eaMock := pickMySQLAllDistinctEqualAnswerRead(ctx, mockDb, req, liveStatement, -1, decodeCtx, queryLiteralCands); eaMock != nil && len(eaMock.Spec.MySQLResponses) > 0 && msGate.Allow(eaMock) {
			return &eaMock.Spec.MySQLResponses[0], true, nil, nil
		}
	}
	if req.Header.Type == sCOM_QUERY && !queryMatched && matchedMock == nil && !openTestOutsidePauseRefused && !deferredMaskedQueryRefused && (opts.outsidePauseRefused == nil || !*opts.outsidePauseRefused) && (opts.shapeIndexNeverRecorded == nil || !*opts.shapeIndexNeverRecorded) && sameStatementOnly && !opts.exactOnly && opts.probed == nil && mysqlCommandIsWrite(req, decodeCtx) && !isMySQLLearnRound(ctx) && (noiseEngine == nil || !noiseEngine.DetectionEnabled()) {
		bgWriteRepeat := false
		if opts.checkSpentExactOwn != nil {
			if _, _, found, isW := opts.checkSpentExactOwn(queryLiteralCands, testsOwn, liveStatement); found && isW {
				bgWriteRepeat = true
			}
		}
		if bgMock, consume := pickMySQLInTestBackgroundWrite(ctx, logger, mockDb, gate, req, liveStatement, -1, decodeCtx, queryLiteralCands, testsOwn, bgWriteRepeat); bgMock != nil {
			if consume {
				matchedResp, matchedMock, queryMatched = &bgMock.Spec.MySQLResponses[0], bgMock, true
			} else {
				return &bgMock.Spec.MySQLResponses[0], true, nil, nil
			}
		}
	}
	if req.Header.Type == sCOM_QUERY && !queryMatched && matchedMock == nil && !openTestOutsidePauseRefused && !deferredMaskedQueryRefused && !queryLiteralWriteRepeatRefused && !opts.exactOnly && len(queryLiteralCands) > 0 && opts.probed == nil &&
		noiseEngine != nil && noiseEngine.DetectionEnabled() && !noiseEngine.StrictEnabled() {
		hasOpenTest := !outside && !integrations.OutsideTestView(mockDb) && (exactServing || windowActive) && sameStatementOnly
		learnScope := mocknoise.ScopeBeforeFirstTest
		if hasOpenTest {
			learnScope = mocknoise.ScopeOpenTest
		} else if outside && !isMockReplay && hasCurPause && curPauseSched != nil && curPauseIdx > 0 {
			learnScope = mocknoise.ScopePresentPause
		}
		if learnScope != mocknoise.ScopeBeforeFirstTest && !integrations.LearnEnded(mockDb) {
			orderedCands := orderMySQLCandsByBoundTx(orderMySQLCandsByOwnAuth(mockDb, queryLiteralCands, decodeCtx), bound)
			if res := pickAutoLearnMySQLDecision(ctx, logger, mockDb, gate, msGate, learnScope, curPauseSched, curPauseIdx, literalsLeftOut, orderedCands, testsOwn, liveStatement, req, decodeCtx, statementQuery); res.outcome == mocknoise.LearnServeServe && res.mock != nil {
				matchedResp, matchedMock, queryMatched = &res.mock.Spec.MySQLResponses[0], res.mock, true
				autoLearnAlreadyConsumed = res.consumed
				autoLearnBorrowedRead = !res.consumed || res.usedOtherTest || (res.usedOtherScope && isReadCmd)
				if res.answerWithoutLearning {
					skipAutoLearnNoise = true
				} else {
					autoLearnedDrift = res.drift
					autoLearnedStampedClone = res.stampedClone
					autoLearnEmitNotice = res.emitNotice
				}
			} else if res.outcome == mocknoise.LearnServeRefuse {
				deferredDetectUnclearQuery = nil
				if learnScope == mocknoise.ScopePresentPause && opts.outsidePauseRefused != nil {
					*opts.outsidePauseRefused = true
				}
			} else if res.denyReason == mocknoise.DenyIncompleteList {
				deferredDetectUnclearQuery = nil
				if learnScope == mocknoise.ScopePresentPause && opts.outsidePauseRefused != nil {
					*opts.outsidePauseRefused = true
				}
			} else if learnScope == mocknoise.ScopeOpenTest {
				isWriteOpen := mysqlCommandIsWrite(req, decodeCtx)
				if !queryLiteralWriteRepeatRefused {
					if m := pickMySQLClockDistanceMockWithOutsideProbed(ctx, mockDb, gate, orderedCands, testsOwn, liveStatement, req, false, !isKnownRecordedWrite(), opts.probed != nil); m != nil && (!isWriteOpen || testsOwn == nil || testsOwn(m)) {
						matchedResp, matchedMock, queryMatched = &m.Spec.MySQLResponses[0], m, true
					}
				}
				if matchedMock == nil {
					if pick := pickExcusedMySQLMockWithOpts(ctx, logger, mockDb, gate, &gate.literalVerdicts, literalsLeftOut, orderedCands, testsOwn, liveStatement, req, queryLiteralWriteRepeatRefused || isKnownRecordedWrite(), opts.probed != nil); pick.mock != nil && (!isWriteOpen || testsOwn == nil || testsOwn(pick.mock)) {
						if !pick.measuredOnly && len(pick.mock.Spec.ReqBodyNoise) == 0 && len(userBodyNoise) == 0 {
							if pick.verdict == dynamicval.VerdictAppMinted || !mysqlDetectUnclearIsScalarWHO(gate, pick.mock, pick.unclearPath, liveStatement) {
								deferredDetectUnclearQuery = pick.mock
							}
						} else {
							matchedResp, matchedMock, queryMatched = &pick.mock.Spec.MySQLResponses[0], pick.mock, true
						}
					}
				}
			} else if learnScope == mocknoise.ScopePresentPause &&
				res.denyReason == mocknoise.DenyOriginIncomplete &&
				opts.outsidePauseRefused != nil {
				*opts.outsidePauseRefused = true
			}
		}
	}
	if req.Header.Type == sCOM_QUERY && !queryMatched && matchedMock == nil && deferredDetectUnclearQuery != nil &&
		!deferredDetectUnclearQuery.TestModeInfo.Concurrent &&
		(outside || !mysqlCommandIsWrite(req, decodeCtx) || testsOwn == nil || testsOwn(deferredDetectUnclearQuery)) {
		matchedResp, matchedMock, queryMatched = &deferredDetectUnclearQuery.Spec.MySQLResponses[0], deferredDetectUnclearQuery, true
		skipAutoLearnNoise = true
	}
	if req.Header.Type == sCOM_STMT_PREP && !queryMatched && matchedMock == nil && (sameStatementOnly || (strictExact && outside)) && !opts.exactOnly && len(prepDynTableCands) > 0 {
		writeRepeatRefused := false
		if opts.probed == nil && opts.checkSpentExactOwn != nil {
			if pairedMock, spentResp, found, isWrite := opts.checkSpentExactOwn(prepDynTableCands, testsOwn, liveStatement); pairedMock != nil {
				matchedResp, matchedMock, queryMatched = &pairedMock.Spec.MySQLResponses[0], pairedMock, true
			} else if found {
				if !isWrite && spentResp != nil {
					return bindPreparedStmtResponse(logger, debugOn, req, spentResp, decodeCtx), true, nil, nil
				}
				writeRepeatRefused = true
			}
		}
		if matchedMock == nil {
			if pick := pickExcusedMySQLMockWithOpts(ctx, logger, mockDb, gate, &gate.literalVerdicts, nil, orderMySQLCandsByBoundTx(orderMySQLCandsByOwnAuth(mockDb, prepDynTableCands, decodeCtx), bound), testsOwn, liveStatement, req, writeRepeatRefused || isKnownRecordedWrite(), opts.probed != nil); pick.mock != nil {
				matchedResp, matchedMock, queryMatched = &pick.mock.Spec.MySQLResponses[0], pick.mock, true
				if outside {
					outsideChangedPicked = true
				}
			}
		}
	}
	if req.Header.Type == sCOM_STMT_PREP && !queryMatched && matchedMock == nil && sameStatementOnly && !opts.exactOnly && len(prepReorderedCands) > 0 {
		writeRepeatRefused := false
		if opts.probed == nil && opts.checkSpentExactOwn != nil {
			if pairedMock, spentResp, found, isWrite := opts.checkSpentExactOwn(prepReorderedCands, testsOwn, liveStatement); pairedMock != nil {
				matchedResp, matchedMock, queryMatched = &pairedMock.Spec.MySQLResponses[0], pairedMock, true
			} else if found {
				if !isWrite && spentResp != nil {
					return bindPreparedStmtResponse(logger, debugOn, req, spentResp, decodeCtx), true, nil, nil
				}
				writeRepeatRefused = true
			}
		}
		if matchedMock == nil {
			if pick := pickReorderedMySQLWriteMock(ctx, logger, mockDb, gate, orderMySQLCandsByBoundTx(orderMySQLCandsByOwnAuth(mockDb, prepReorderedCands, decodeCtx), bound), testsOwn, liveStatement, req, writeRepeatRefused || isKnownRecordedWrite(), opts.probed != nil); pick.mock != nil {
				matchedResp, matchedMock, queryMatched = &pick.mock.Spec.MySQLResponses[0], pick.mock, true
			}
		}
	}
	// Drifted DML reclaim: if a transactional/DML COM_QUERY (e.g. INSERT with a
	// replay-generated UUID) found no unconsumed in-window match, reclaim a
	// consumed same-masked-SQL DML mock in [winStart, winEnd] whose earlier
	// overlapping window still holds an unconsumed identical-response copy.
	if req.Header.Type == sCOM_QUERY && !queryMatched && (matchedMock == nil || !testsOwn(matchedMock)) &&
		windowActive && !exactServing && windowReclaim != nil && opts.probed == nil {
		if !live.ready {
			if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
				live.fill(qp.Query)
			}
		}
		if live.isDML {
			var cands []reclaimCand
			wantMask := live.maskedLiterals()
			for idx, cand := range windowReclaim.ReclaimableInWindow(winStart, winEnd) {
				if idx&0x3ff == 0 && ctx != nil && ctx.Err() != nil {
					return nil, false, nil, ctx.Err()
				}
				if cand == nil || cand.Kind != models.MySQL || len(cand.Spec.MySQLResponses) == 0 || skippedAtCommandPhase(cand) {
					continue
				}
				sqlText := queryMockSQL(cand)
				if sqlText == "" || !isDMLIdentity(sqlText) || !maskedLiteralsEqual(sqlText, wantMask) {
					continue
				}
				if !gate.allows(cand) || (sameStatementOnly && !gate.allowsLiterals(cand)) {
					continue
				}
				cands = append(cands, reclaimCand{cand, !waitsForBound(cand), txAgrees(cand), ownerRank(cand)})
			}
			if rec := commitReclaim(cands); rec != nil {
				matchedResp, matchedMock, reclaimed = &rec.Spec.MySQLResponses[0], rec, true
			}
		}
	}

	// COM_STMT_EXECUTE FIFO fallback. If the scan found no definitive
	// param-exact match (stmtMatched stays false) but did find a per-test
	// data mock whose prepared query matched exactly, prefer that
	// recorded-order candidate over any score-based same-shape pick. The
	// score path (maxMatchedCount) selects on header/flag/partial-param
	// similarity and is order-insensitive, so for repeated identical-shape
	// queries it can serve the wrong recorded row (e.g. admin's row for a
	// freshly-registered alice whose generated uuid matches no recorded
	// parameter). The FIFO candidate is the next UNCONSUMED mock for that
	// query in recorded order, giving a correct 1:1 mapping.
	if req.Header.Type == sCOM_STMT_EXEC && stmtMatched && sameStatementOnly && !opts.exactOnly && matchedMock != nil && !matchedExecUsedMask &&
		mysqlEqualMockNeedsClockCheck(mockDb, req, liveStmtQuery, matchedMock) {
		if pool == nil {
			_ = loadPool()
		}
		if alt := preferMySQLClockDistanceOverEqual(ctx, logger, mockDb, gate, pool, testsOwn, liveStmtQuery, req, matchedMock, statementQuery, skipClockCand, opts.probed != nil); alt != nil {
			matchedResp, matchedMock = recordedResponse(alt), alt
		}
	}
	if req.Header.Type == sCOM_STMT_EXEC && !stmtMatched {
		// Selection priority when no in-window definitive (query+params
		// exact) match was found during the scan:
		//   1. in-window match on the parameters alone, of a recorded
		//      EXECUTE whose statement is unknown (paramsOnlyMockWindow)
		//   2. in-window per-test FIFO candidate (query-exact, params not
		//      matched — the read-back-of-generated-id case)
		//   3. out-of-window definitive match (query+params exact): without
		//      exact serving one recorded outside every test's window, of
		//      the command's gap first, then one recorded in another test's
		//      window (defExecMock, then defExecMockTest); under exact
		//      serving the first in the view's order
		//   4. out-of-window FIFO candidate (query-exact, params not
		//      matched)
		//   5. out-of-window match on the parameters alone
		// "In-window" is the open test's own (testsOwn): a recording made
		// in the current test window, or under exact serving one of the
		// open test's mapping. The test's own recordings rank first, so its
		// own row wins over a stale exact match recorded elsewhere. Of the
		// rest, a recording with the command's query and parameters ranks
		// above the first one with its query and other parameters (3 above
		// 4), in every mode, whether or not a window is open: no candidate
		// there is the test's own, and an exact query+params match is
		// stronger evidence than one of other parameters. Ranked the other
		// way, a command made with no window open (at start-up, between
		// tests under exact serving, in keploy mock replay), or after a
		// test while its window was still open, was answered with the
		// rows of another call of its statement, perhaps a later test's,
		// which then lost its own. Without exact serving, of two
		// recordings with the command's query and parameters, one made
		// outside every test (at start-up, between tests: where such a
		// command's own was made) ranks above another test's, which that
		// test's own call will want, and of two made outside every test,
		// the one of the gap the command falls in (outsideGapRank). The
		// FIFO candidate answers a command with no recording of its
		// parameters, e.g. a read-back of a value the replay generated.
		//
		// Known limits without exact serving: the open test's FIFO
		// candidate (2) still outranks a recording with the command's
		// parameters made outside every test (3). Whenever the open window
		// holds an unanswered recording of the command's statement with
		// other parameters, a command made outside every test that is
		// replayed in that window takes it (another call's rows), whose own
		// call then takes another: one made between two tests that the
		// replay sends once the next test began, or one made after a test
		// whose window, still open, holds such a recording. And a command
		// replayed while the window of the test before it is still open
		// takes an earlier gap's recording of its request when the gap
		// before that window holds one, and a command replayed two or more
		// tests after its gap a later gap's (outsideGapRank).
		//
		// The FIFO candidates and the score candidate (6, when none of the
		// five is found) are gated here, in this rank, each when it is
		// read (execFallbacks): the walk only listed them.
		chosenResp, chosenMock := paramsOnlyRespWindow, paramsOnlyMockWindow
		inWindow := chosenMock != nil
		deferNoiseExecFallback := sameStatementOnly && !opts.exactOnly && !isMySQLLearnRound(ctx)
		rankExecNoiseTier := func(ownOnly bool, fb *models.Mock) *models.Mock {
			if fb == nil {
				return nil
			}
			var cands []*models.Mock
			for i := range fallbacks.list {
				e := &fallbacks.list[i]
				if !e.definitive && e.queryExact && e.mock != nil && (!ownOnly || testsOwn(e.mock)) {
					cands = append(cands, e.mock)
				}
			}
			if len(cands) == 0 {
				return fb
			}
			ordered := orderMySQLCandsByBoundTx(orderMySQLCandsByOwnAuth(mockDb, cands, decodeCtx), bound)
			if m := pickMySQLClockDistanceMockWithOutsideProbed(ctx, mockDb, gate, ordered, testsOwn, liveStmtQuery, req, false, !ownOnly, opts.probed != nil); m != nil {
				return m
			}
			if pick := pickExcusedMySQLMockWithOpts(ctx, logger, mockDb, gate, &gate.driftVerdicts, nil, ordered, testsOwn, liveStmtQuery, req, false, opts.probed != nil); pick.mock != nil && (!ownOnly || testsOwn(pick.mock)) {
				return pick.mock
			}
			outsideWriteNoise := outside && mysqlCommandIsWrite(req, decodeCtx)
			if len(ordered) > 1 || outsideWriteNoise {
				noiseOpts := newMySQLDynamicValBaseOpts(nil, mockDb)
				noiseOpts.AppZone = mysqlAppZoneOf(ctx)
				for {
					var bestCand *models.Mock
					if !outsideWriteNoise {
						bestCand = fb
					}
					var bestRank mysqlCandRank
					haveBest := false
					for idx, cand := range ordered {
						if cand == nil || len(cand.Spec.MySQLResponses) == 0 || (ownOnly && !testsOwn(cand)) {
							continue
						}
						if !gate.allows(cand) || !gate.allowsDrift(cand) {
							continue
						}
						if outsideWriteNoise && (isMySQLOutsideUsedByEitherLedger(mockDb, cand.Name) || mysqlOutsideWriteBelongsToAnyTest(mockDb, cand)) {
							continue
						}
						r := mysqlBuildNoiseAdmittedRank(mockDb, req, cand, liveStmtQuery, liveStatementParams, noiseOpts, idx)
						if outsideWriteNoise {
							if !haveBest {
								bestCand = cand
								bestRank = r
								haveBest = true
							} else if b, _ := r.outsideWriteBetter(bestRank); b {
								bestCand = cand
								bestRank = r
							}
						} else if !haveBest || r.betterThan(bestRank) {
							bestCand = cand
							bestRank = r
							haveBest = true
						}
					}
					if !outsideWriteNoise || bestCand == nil {
						return bestCand
					}
					if claimMySQLOutsideChangedMock(mockDb, bestCand.Name) {
						outsideWriteClaimed = true
						return bestCand
					}
				}
			}
			return fb
		}
		var blockNoiseForKnownExec, blockNoiseForInTestNoTestExec bool
		if sameStatementOnly || outside || opts.outsideSecondLook {
			execAnyExact, execNoTestExact := mysqlSetExactRecordedMatchForDB(mockDb, req, decodeCtx)
			if (outside || opts.outsideSecondLook) && execAnyExact {
				blockNoiseForKnownExec = true
			}
			if sameStatementOnly && execNoTestExact {
				blockNoiseForInTestNoTestExec = true
				blockNoiseForKnownExec = true
			}
			if !blockNoiseForKnownExec && !mysqlCommandIsWrite(req, decodeCtx) {
				hasNonDateMarkedExec := false
				for _, cand := range outsideExecMaskedCands {
					if mysqlMockHasNonDateReqNoiseForReq(cand, req, liveStmtQuery, decodeCtx) {
						hasNonDateMarkedExec = true
						break
					}
				}
				if !hasNonDateMarkedExec {
					for _, mc := range maskedExecPoolCands {
						if mysqlMockHasNonDateReqNoiseForReq(mc.mock, req, liveStmtQuery, decodeCtx) {
							hasNonDateMarkedExec = true
							break
						}
					}
				}
				if !hasNonDateMarkedExec && opts.outsideSecondLook {
					for i := range fallbacks.list {
						if mysqlMockHasNonDateReqNoiseForReq(fallbacks.list[i].mock, req, liveStmtQuery, decodeCtx) {
							hasNonDateMarkedExec = true
							break
						}
					}
				}
				if hasNonDateMarkedExec && mysqlSetHasUnmarkedMovedDateMatch(ctx, mockDb, req, liveStmtQuery, decodeCtx) {
					blockNoiseForKnownExec = true
				}
			}
		}
		if opts.outsideSecondLook || outside {
			if isReadCmd && opts.probed == nil && exactReadClaimedMock == nil && len(exactReadCands) > 0 && defExecMock != nil {
				if resolved, rep, rel := resolveMySQLExactReadUnderLock(mockDb, req, decodeCtx, exactReadCands, outside, hasCurPause, curPauseIdx, outsideWindowIdx, isPresentExactRead, olderExactReadPauseRank, opts.refused); resolved != nil {
					exactReadClaimRelease, exactReadClaimedMock, exactReadRepeat = rel, resolved, rep
					defExecMock, defExecResp = resolved, &resolved.Spec.MySQLResponses[0]
				}
			}
			if chosenMock == nil && defExecMock != nil && defExecUsed && defExecMockTest != nil && !defExecTestUsed &&
				(!isReadCmd || !isPresentExactRead(defExecMock) || isPresentExactRead(defExecMockTest)) {
				chosenResp, chosenMock = defExecRespTest, defExecMockTest
			}
			if chosenMock == nil && defExecMock != nil {
				chosenResp, chosenMock = defExecResp, defExecMock
			}
			if chosenMock == nil && defExecMockTest != nil {
				chosenResp, chosenMock = defExecRespTest, defExecMockTest
			}
		} else if sameStatementOnly && defExecMock != nil && mysqlMockBelongsToNoTestSetWide(mockDb, defExecMock) {
			if chosenMock == nil {
				if isReadCmd && opts.probed == nil && exactReadClaimedMock == nil && len(exactReadCands) > 0 {
					if resolved, rep, rel := resolveMySQLExactReadUnderLock(mockDb, req, decodeCtx, exactReadCands, false, hasCurPause, curPauseIdx, outsideWindowIdx, isPresentExactRead, olderExactReadPauseRank, opts.refused); resolved != nil {
						exactReadClaimRelease, exactReadClaimedMock, exactReadRepeat = rel, resolved, rep
						defExecMock, defExecResp = resolved, &resolved.Spec.MySQLResponses[0]
					}
				}
				chosenResp, chosenMock = defExecResp, defExecMock
			}
		}
		if chosenMock == nil && !blockNoiseForKnownExec && exactServing && sameStatementOnly && !opts.fullScan && !opts.wholeWalk &&
			opts.probed == nil && !opts.exactOnly && !isMySQLLearnRound(ctx) &&
			(noiseEngine == nil || !noiseEngine.DetectionEnabled()) &&
			!hasMySQLOwnTestIndex(mockDb) && len(fallbacks.list) >= mysqlOwnTestIndexMinMocks &&
			len(maskedExecOwnCands) == 0 {
			warmMySQLOwnTestIndex(mockDb)
			if hasMySQLOwnTestIndex(mockDb) {
				fast := tryMySQLOwnTestIndexFastPath(
					ctx, logger, mockDb, keyReader, req, decodeCtx, gate, &live, liveExec, liveStatementParams,
					liveStatement, liveStmtQuery, execParamKey, execFallbackKey, userBodyNoise, noiseEngine,
					txAgrees, isAhead, opts.refused, bound,
				)
				if fast.repeatResp != nil {
					return fast.repeatResp, true, nil, nil
				}
				if fast.matched && fast.mock != nil && fast.resp != nil {
					chosenResp, chosenMock = fast.resp, fast.mock
					inWindow = true
					matchedExecUsedMask = fast.usedMask
				}
			}
		}
		if chosenMock == nil && !blockNoiseForKnownExec && (!sameStatementOnly || len(maskedExecOwnCands) == 0) {
			if fbWin := fallbacks.windowPick(); fbWin != nil {
				if deferNoiseExecFallback {
					chosenMock = rankExecNoiseTier(true, fbWin)
				} else {
					chosenMock = fbWin
				}
				chosenResp, inWindow = recordedResponse(chosenMock), chosenMock != nil
			}
		}
		if chosenMock == nil && defExecMock != nil && isReadCmd && opts.probed == nil && exactReadClaimedMock == nil && len(exactReadCands) > 0 && (outside || (exactServing && !testsOwn(defExecMock))) {
			if resolved, rep, rel := resolveMySQLExactReadUnderLock(mockDb, req, decodeCtx, exactReadCands, outside, hasCurPause, curPauseIdx, outsideWindowIdx, isPresentExactRead, olderExactReadPauseRank, opts.refused); resolved != nil {
				exactReadClaimRelease, exactReadClaimedMock, exactReadRepeat = rel, resolved, rep
				defExecMock, defExecResp = resolved, &resolved.Spec.MySQLResponses[0]
			}
		}
		if chosenMock == nil && defExecMock != nil && defExecUsed && defExecMockTest != nil && !defExecTestUsed &&
			(!isReadCmd || !isPresentExactRead(defExecMock) || isPresentExactRead(defExecMockTest)) {
			chosenResp, chosenMock = defExecRespTest, defExecMockTest
		}
		if chosenMock == nil && defExecMock != nil {
			chosenResp, chosenMock = defExecResp, defExecMock
		}
		if chosenMock == nil && defExecMockTest != nil {
			chosenResp, chosenMock = defExecRespTest, defExecMockTest
		}
		if chosenMock == nil && !blockNoiseForKnownExec && sameStatementOnly && len(maskedExecOwnCands) >= 1 {
			// Literal matches above always take priority across tiers. Among
			// masked look-alike recordings owned by the open test, prefer a
			// known pair from this test and otherwise serve first unused in
			// recorded order with one per-set notice.
			actMsg, _ := req.Message.(*mysql.StmtExecutePacket)
			chosenResp, chosenMock = pickMaskedExecCand(mockDb, msGate, orderSliceByOwnAuth(mockDb, maskedExecOwnCands, func(c maskedExecCand) *models.Mock { return c.mock }, decodeCtx), actMsg, liveExec, liveStatementParams)
			inWindow = chosenMock != nil
			matchedExecUsedMask = chosenMock != nil
		}
		if chosenMock == nil && !blockNoiseForKnownExec && sameStatementOnly && len(maskedExecOwnCands) >= 1 {
			if fbWin := fallbacks.windowPick(); fbWin != nil {
				if deferNoiseExecFallback {
					chosenMock = rankExecNoiseTier(true, fbWin)
				} else {
					chosenMock = fbWin
				}
				chosenResp, inWindow = recordedResponse(chosenMock), chosenMock != nil
			}
		}
		if chosenMock == nil && !blockNoiseForKnownExec && sameStatementOnly && !outside && !isMockReplay && !opts.exactOnly && len(maskedExecOwnCands) == 0 && fallbacks.windowPick() == nil {
			hasOwnExecCand := defExecMockTest != nil
			if !hasOwnExecCand {
				for i := range fallbacks.list {
					if fallbacks.list[i].mock != nil && testsOwn(fallbacks.list[i].mock) {
						hasOwnExecCand = true
						break
					}
				}
			}
			if _, _, hasPauseSched := integrations.CurrentPauseIndex(mockDb); hasPauseSched || (mysqlCommandIsWrite(req, decodeCtx) && (len(fallbacks.list) > 0 || len(outsideUsedShapeCands) > 0)) {
				spentExactOwn := false
				if opts.probed == nil && opts.checkSpentExactOwn != nil {
					execCheckCands := make([]*models.Mock, 0, len(fallbacks.list))
					for i := range fallbacks.list {
						if fallbacks.list[i].mock != nil {
							execCheckCands = append(execCheckCands, fallbacks.list[i].mock)
						}
					}
					_, _, spentExactOwn, _ = opts.checkSpentExactOwn(execCheckCands, testsOwn, liveStmtQuery)
				}
				var openOutCands []*models.Mock
				if !spentExactOwn {
					for i := range fallbacks.list {
						e := &fallbacks.list[i]
						if !e.definitive && e.mock != nil && !testsOwn(e.mock) && !mysqlOutsideWriteBelongsToAnyTest(mockDb, e.mock) &&
							(e.queryExact || sqlCouldDifferInDynamicTable(gate.queries[e.mock], liveStmtQuery)) {
							openOutCands = append(openOutCands, e.mock)
						}
					}
					for _, mc := range maskedExecPoolCands {
						if mc.mock != nil && !testsOwn(mc.mock) && !mysqlOutsideWriteBelongsToAnyTest(mockDb, mc.mock) {
							openOutCands = append(openOutCands, mc.mock)
						}
					}
					for _, um := range outsideUsedShapeCands {
						if um != nil && !testsOwn(um) && !mysqlOutsideWriteBelongsToAnyTest(mockDb, um) {
							openOutCands = append(openOutCands, um)
						}
					}
				}
				if len(openOutCands) > 0 && (mysqlCommandIsWrite(req, decodeCtx) || len(maskedExecPoolCands) > 0) &&
					(hasPauseSched || isSingleUsedMySQLOutsideCand(mockDb, openOutCands)) {
					if hasOwnExecCand {
						// Own test recordings always take precedence over
						// outside recordings; defer the outside decision until
						// own matching fails to find a fit.
						deferredOpenOutExecCands = openOutCands
					} else if pm, outcome := decideMySQLOutsidePauseMock(ctx, mockDb, gate, openOutCands, liveStmtQuery, req, liveStatementParams, decodeCtx, mysqlCommandIsWrite(req, decodeCtx), true, opts.outsideSecondLookEval); outcome == mysqlOutsidePauseServed && pm != nil {
						chosenResp, chosenMock = recordedResponse(pm), pm
						outsideWriteClaimed = true
					} else if outcome == mysqlOutsidePauseRefused && hasPauseSched {
						openTestOutsidePauseRefused = true
						if opts.outsidePauseRefused != nil {
							*opts.outsidePauseRefused = true
						}
					}
				}
			}
		}
		if chosenMock == nil && len(execReorderedCands) == 0 && len(execDynTableCands) == 0 && shapeBucketServed != nil && len(shapeBucketServed.Spec.MySQLResponses) > 0 {
			if shapeBucketNoConsume {
				if opts.served != nil {
					opts.served.mock = shapeBucketServed
				}
				return bindPreparedStmtResponse(logger, debugOn, req, &shapeBucketServed.Spec.MySQLResponses[0], decodeCtx), true, nil, nil
			}
			chosenResp, chosenMock = recordedResponse(shapeBucketServed), shapeBucketServed
			outsideWriteClaimed = true
		} else if shapeBucketServed != nil && !shapeBucketNoConsume && chosenMock != nil && chosenMock != shapeBucketServed {
			unclaimMySQLOutsideChangedMock(mockDb, shapeBucketServed.Name)
		}
		if chosenMock == nil && !openTestOutsidePauseRefused && len(deferredOpenOutExecCands) == 0 && !blockNoiseForKnownExec && sameStatementOnly && len(maskedExecOwnCands) == 0 && len(maskedExecPoolCands) >= 1 {
			actMsg, _ := req.Message.(*mysql.StmtExecutePacket)
			chosenResp, chosenMock = pickMaskedExecCand(mockDb, msGate, maskedExecPoolCands, actMsg, liveExec, liveStatementParams)
			matchedExecUsedMask = chosenMock != nil
		}
		if chosenMock == nil && outsideWriteStrict && !opts.exactOnly && !blockNoiseForKnownExec {
			var execOutCands []*models.Mock
			for i := range fallbacks.list {
				e := &fallbacks.list[i]
				if !e.definitive && e.mock != nil &&
					(e.queryExact || sqlCouldDifferInDynamicTable(gate.queries[e.mock], liveStmtQuery)) {
					execOutCands = append(execOutCands, e.mock)
				}
			}
			for _, m := range execDynTableCands {
				if m != nil {
					execOutCands = append(execOutCands, m)
				}
			}
			if len(outsideWriteExecNoiseCands) > 0 {
				execOutCands = append(execOutCands, outsideWriteExecNoiseCands...)
			}
			if len(outsideUsedShapeCands) > 0 {
				execOutCands = append(execOutCands, outsideUsedShapeCands...)
			}
			pauseLearnBlocked := false
			if chosenMock == nil && !isMockReplay && hasCurPause && curPauseSched != nil && curPauseIdx > 0 &&
				!integrations.LearnEnded(mockDb) && !deferredMaskedExecRefused && opts.probed == nil &&
				noiseEngine != nil && noiseEngine.DetectionEnabled() && !noiseEngine.StrictEnabled() && len(execOutCands) > 0 {
				orderedPauseCands := orderMySQLCandsByBoundTx(orderMySQLCandsByOwnAuth(mockDb, execOutCands, decodeCtx), bound)
				if res := pickAutoLearnMySQLDecision(ctx, logger, mockDb, gate, msGate, mocknoise.ScopePresentPause, curPauseSched, curPauseIdx, nil, orderedPauseCands, testsOwn, liveStmtQuery, req, decodeCtx, statementQuery); res.outcome == mocknoise.LearnServeServe && res.mock != nil {
					chosenResp, chosenMock = recordedResponse(res.mock), res.mock
					autoLearnAlreadyConsumed = res.consumed
					autoLearnBorrowedRead = !res.consumed || res.usedOtherTest || (res.usedOtherScope && isReadCmd)
					if res.answerWithoutLearning {
						skipAutoLearnNoise = true
					} else {
						autoLearnedDrift = res.drift
						autoLearnedStampedClone = res.stampedClone
						autoLearnEmitNotice = res.emitNotice
					}
					if res.consumed {
						outsideWriteClaimed = true
					}
				} else if res.outcome == mocknoise.LearnServeRefuse ||
					res.denyReason == mocknoise.DenyIncompleteList ||
					res.denyReason == mocknoise.DenyOriginIncomplete {
					pauseLearnBlocked = true
					if opts.outsidePauseRefused != nil {
						*opts.outsidePauseRefused = true
					}
				}
			}
			if chosenMock == nil && !pauseLearnBlocked && shapeBucketServed != nil && len(shapeBucketServed.Spec.MySQLResponses) > 0 {
				if shapeBucketNoConsume {
					if opts.served != nil {
						opts.served.mock = shapeBucketServed
					}
					return bindPreparedStmtResponse(logger, debugOn, req, &shapeBucketServed.Spec.MySQLResponses[0], decodeCtx), true, nil, nil
				}
				chosenResp, chosenMock = recordedResponse(shapeBucketServed), shapeBucketServed
				outsideWriteClaimed = true
			} else if chosenMock == nil && !pauseLearnBlocked {
				if m, pauseRef := pickMySQLOutsideChangedWriteMockWithPause(ctx, mockDb, gate, execOutCands, liveStmtQuery, req, liveStatementParams, decodeCtx, opts.outsideSecondLookEval); m != nil {
					chosenResp, chosenMock = recordedResponse(m), m
					outsideWriteClaimed = true
				} else if pauseRef && opts.outsidePauseRefused != nil {
					*opts.outsidePauseRefused = true
				} else if isMySQLOutsideStrictBypassed(mockDb) {
					if picked := pickMySQLStrictBypassWriteCand(mockDb, execOutCands, liveStmtQuery, req, liveStatementParams); picked != nil {
						chosenResp, chosenMock = recordedResponse(picked), picked
					} else if fbAny := fallbacks.anyPick(); fbAny != nil {
						chosenResp, chosenMock = recordedResponse(fbAny), fbAny
					}
				}
			}
		} else if chosenMock == nil && opts.outsideSecondLook {
			// Second-look order: Step 1 exact (above) -> Step 2 clock-moving
			// dates (date rule 3) -> Step 3 fits through a mark -> remaining.
			var oslCands []*models.Mock
			for i := range fallbacks.list {
				e := &fallbacks.list[i]
				if !e.definitive && e.queryExact && e.mock != nil {
					oslCands = append(oslCands, e.mock)
				}
			}
			if len(oslCands) > 0 {
				if m := pickMySQLClockDistanceMockWithOutside(ctx, mockDb, gate, oslCands, nil, liveStmtQuery, req, false, true); m != nil {
					chosenResp, chosenMock = recordedResponse(m), m
				}
			}
			if chosenMock == nil && !blockNoiseForKnownExec {
				if len(outsideExecMaskedCands) > 0 {
					var scopedMasked []*models.Mock
					for _, cand := range outsideExecMaskedCands {
						if !mysqlMockBelongsToOtherTestForDB(mockDb, cand, outside) {
							scopedMasked = append(scopedMasked, cand)
						}
					}
					if picked := pickMySQLOutsideMaskedRead(mockDb, scopedMasked); picked != nil {
						chosenResp, chosenMock = recordedResponse(picked), picked
						matchedExecUsedMask = true
					}
				} else if len(oslCands) > 0 && !mysqlCommandIsWrite(req, decodeCtx) {
					var markedOsl []*models.Mock
					for _, cand := range oslCands {
						if cand != nil && len(cand.Spec.MySQLResponses) > 0 && mysqlMockHasRequestMaskOrNoise(cand) &&
							!mysqlMockBelongsToOtherTestForDB(mockDb, cand, outside) &&
							mysqlMarkedExecFitsUnmarkedParamsAndClock(ctx, mockDb, cand, req, userBodyNoise) {
							markedOsl = append(markedOsl, cand)
						}
					}
					if picked := pickMySQLOutsideMaskedRead(mockDb, markedOsl); picked != nil {
						chosenResp, chosenMock = recordedResponse(picked), picked
						matchedExecUsedMask = true
					}
				}
			}
			if chosenMock == nil && !blockNoiseForKnownExec {
				if fbAny := fallbacks.anyPick(); fbAny != nil {
					chosenResp, chosenMock = recordedResponse(fbAny), fbAny
				}
			}
		} else if chosenMock == nil && !openTestOutsidePauseRefused && !blockNoiseForKnownExec && (sameStatementOnly || !strictExact || !outside || outsideWriteStrict) {
			if fbAny := fallbacks.anyPick(); fbAny != nil {
				if deferNoiseExecFallback {
					chosenMock = rankExecNoiseTier(false, fbAny)
				} else {
					chosenMock = fbAny
				}
				chosenResp = recordedResponse(chosenMock)
			}
		}
		if chosenMock == nil && !blockNoiseForKnownExec && len(outsideExecMaskedCands) > 0 && outside && !outsideWriteStrict && !opts.outsideSecondLook {
			if picked := pickMySQLOutsideMaskedRead(mockDb, outsideExecMaskedCands); picked != nil {
				chosenResp, chosenMock = recordedResponse(picked), picked
				matchedExecUsedMask = true
			}
		}
		if chosenMock == nil && !outsideWriteStrict && (!strictExact || !outside) && paramsOnlyMock != nil {
			chosenResp, chosenMock = paramsOnlyResp, paramsOnlyMock
		}
		if chosenMock != nil {
			if debugOn {
				if scored := fallbacks.scorePick(); scored != chosenMock {
					name := "<none>"
					if scored != nil {
						name = scored.Name
					}
					logger.Debug("COM_STMT_EXECUTE FIFO fallback selected next unconsumed mock in recorded order",
						zap.String("mock_name", chosenMock.Name),
						zap.Bool("in_window", inWindow),
						zap.String("score_based_mock", name))
				}
			}
			matchedResp, matchedMock = chosenResp, chosenMock
			if strictExact && !opts.exactOnly && matchedMock != nil && !matchedExecUsedMask && !outsideWriteClaimed &&
				mysqlEqualMockNeedsClockCheck(mockDb, req, liveStmtQuery, matchedMock) {
				if pool == nil {
					_ = loadPool()
				}
				if alt := preferMySQLClockDistanceOverEqual(ctx, logger, mockDb, gate, pool, testsOwn, liveStmtQuery, req, matchedMock, statementQuery, skipClockCand, opts.probed != nil); alt != nil {
					if outsideWriteStrict && alt != matchedMock {
						if claimMySQLOutsideChangedMock(mockDb, alt.Name) {
							if outsideWriteClaimed {
								unclaimMySQLOutsideChangedMock(mockDb, matchedMock.Name)
							}
							outsideWriteClaimed = true
							matchedResp, matchedMock = recordedResponse(alt), alt
						}
					} else {
						matchedResp, matchedMock = recordedResponse(alt), alt
					}
				}
			}
		} else {
			if !openTestOutsidePauseRefused && !opts.outsideSecondLook && !blockNoiseForKnownExec && !deferNoiseExecFallback && !outsideWriteStrict && (!strictExact || !outside) {
				if matchedMock = fallbacks.scorePick(); matchedMock != nil {
					matchedResp = recordedResponse(matchedMock)
				}
			}
			if matchedMock == nil && !openTestOutsidePauseRefused && (sameStatementOnly || (strictExact && outside && !outsideWriteStrict)) && !opts.exactOnly {
				// Door (a) unused exact-parameter own recording whose PREPARE
				// was lost during recording always beats Door (b) repeat and
				// Door (d) look-alikes, EXCEPT when prepEvidenceIndex proves
				// the connection lost its PREPAREs (e.g. old-prune #4810
				// damage), in which case we must miss with "gone from the test
				// set".
				if lostExactOwnCount >= 1 && lostExactOwnMock != nil {
					lostCheck, lErr := lostStatements(unknownStatements)
					if lErr != nil {
						return nil, false, nil, lErr
					}
					if len(lostCheck) == 0 {
						matchedResp, matchedMock = lostExactOwnResp, lostExactOwnMock
						noticeLostStatementOnce(logger, mockDb, lostExactOwnMock.Name, liveStmtQuery)
					}
				} else {
					var execDriftCands []*models.Mock
					for i := range fallbacks.list {
						e := &fallbacks.list[i]
						if !e.definitive && e.queryExact && e.mock != nil {
							execDriftCands = append(execDriftCands, e.mock)
						}
					}
					execPairedCands := execDriftCands
					if len(execDynTableCands) > 0 {
						execPairedCands = append(append([]*models.Mock(nil), execPairedCands...), execDynTableCands...)
					}
					if len(execReorderedCands) > 0 {
						execPairedCands = append(append([]*models.Mock(nil), execPairedCands...), execReorderedCands...)
					}
					if len(maskedExecOwnFallbackCands) > 0 {
						execPairedCands = append(append([]*models.Mock(nil), execPairedCands...), maskedExecOwnFallbackCands...)
					}
					// Door (a-paired) then Door (b) (answered exact LIVE own call)
					// runs BEFORE Door (d) look-alikes so recorded x,x -> y,y serves
					// 1,2 while d1,d1,d2 returns 1,1,2 for reads and 1,refused,2 for
					// writes without stealing an unused look-alike.
					writeRepeatRefused := false
					var deferredDetectUnclearExec *models.Mock
					hasUnusedOwnNoiseExec := deferNoiseExecFallback && fallbacks.windowPick() != nil
					var deferredExecSpentResp *mysql.Response
					if opts.probed == nil && opts.checkSpentExactOwn != nil {
						if pairedMock, spentResp, found, isWrite := opts.checkSpentExactOwn(execPairedCands, testsOwn, liveStmtQuery); pairedMock != nil {
							matchedResp, matchedMock = recordedResponse(pairedMock), pairedMock
						} else if found {
							if hasUnusedOwnNoiseExec {
								if !isWrite && spentResp != nil {
									deferredExecSpentResp = spentResp
								}
							} else {
								if !isWrite && spentResp != nil {
									return spentResp, true, nil, nil
								}
								writeRepeatRefused = true
							}
						}
					}
					// Equal-at-every-unmasked-place outside recording (deferred
					// behind an own/Concurrent candidate) runs AFTER exact-own
					// and repeat doors and BEFORE own look-alike pickers so an
					// Unclear look-alike (e.g. worker-1 vs worker-2 with UUID
					// tokens) never steals worker-1's call.
					hasDeferredMaskedExec := len(maskedExecPoolCands) >= 1
					if !hasDeferredMaskedExec && len(deferredOpenOutExecCands) > 0 && mysqlCommandIsWrite(req, decodeCtx) {
						for _, cand := range deferredOpenOutExecCands {
							if cand == nil || len(cand.Spec.MySQLRequests) == 0 {
								continue
							}
							expMsg, _ := cand.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
							if expMsg == nil {
								continue
							}
							expectedQuery, qErr := statementQuery(&cand.Spec.MySQLRequests[0].PacketBundle, cand.Spec.Metadata["connID"], expMsg.StatementID)
							if qErr != nil {
								continue
							}
							if ok, _, _, _, _ := matchStmtExecuteLiveWithMask(logger, cand.Spec.MySQLRequests[0].PacketBundle, req.PacketBundle, expectedQuery, liveExec, liveStatementParams, cand.Name, mysqlRequestNoiseChecker(cand), sameStatementOnly, isAhead(cand)); ok {
								hasDeferredMaskedExec = true
								break
							}
						}
					}
					if matchedMock == nil && !openTestOutsidePauseRefused && !writeRepeatRefused &&
						len(deferredOpenOutExecCands) > 0 && sameStatementOnly && !opts.exactOnly &&
						!blockNoiseForKnownExec && len(maskedExecOwnCands) == 0 && hasDeferredMaskedExec {
						candsToDecide := deferredOpenOutExecCands
						deferredOpenOutExecCands = nil
						_, _, hasDeferredPauseSched := integrations.CurrentPauseIndex(mockDb)
						isDeferredWrite := mysqlCommandIsWrite(req, decodeCtx)
						if pm, outcome := decideMySQLOutsidePauseMock(ctx, mockDb, gate, candsToDecide, liveStmtQuery, req, liveStatementParams, decodeCtx, isDeferredWrite, true, opts.outsideSecondLookEval); outcome == mysqlOutsidePauseServed && pm != nil {
							matchedResp, matchedMock = recordedResponse(pm), pm
							outsideWriteClaimed = true
						} else if outcome == mysqlOutsidePauseRefused {
							deferredMaskedExecRefused = true
							if hasDeferredPauseSched {
								openTestOutsidePauseRefused = true
								if opts.outsidePauseRefused != nil {
									*opts.outsidePauseRefused = true
								}
							}
						} else {
							cands := maskedExecPoolCands
							if isDeferredWrite {
								avail := make([]maskedExecCand, 0, len(cands))
								for _, c := range cands {
									if c.mock == nil || isMySQLMockServedInReplay(mockDb, c.mock.Name) || mysqlStoreOutsideUsed(mockDb, c.mock.Name) {
										continue
									}
									if unused, _ := mysqlOutsideFilterChangedUsed(mockDb, []*models.Mock{c.mock}); len(unused) == 0 {
										continue
									}
									avail = append(avail, c)
								}
								cands = avail
							}
							if len(cands) >= 1 {
								actMsg, _ := req.Message.(*mysql.StmtExecutePacket)
								if candResp, candMock := pickMaskedExecCand(mockDb, msGate, cands, actMsg, liveExec, liveStatementParams); candMock != nil {
									if !isDeferredWrite || claimMySQLOutsideChangedMock(mockDb, candMock.Name) {
										matchedResp, matchedMock = candResp, candMock
										matchedExecUsedMask = true
										if isDeferredWrite {
											outsideWriteClaimed = true
										}
									} else {
										deferredMaskedExecRefused = true
									}
								}
							} else if isDeferredWrite {
								deferredMaskedExecRefused = true
							}
						}
					}
					if matchedMock == nil && !openTestOutsidePauseRefused && !deferredMaskedExecRefused && len(execDriftCands) > 0 {
						orderedCands := orderMySQLCandsByBoundTx(orderMySQLCandsByOwnAuth(mockDb, execDriftCands, decodeCtx), bound)
						detectOpenE := !outside && noiseEngine != nil && noiseEngine.DetectionEnabled() && !noiseEngine.StrictEnabled() && !integrations.LearnEnded(mockDb)
						if isKnownRecordedRead() {
							if !detectOpenE {
								if m := pickMySQLClockDistanceMockWithOutsideProbed(ctx, mockDb, gate, orderedCands, testsOwn, liveStmtQuery, req, false, true, opts.probed != nil); m != nil {
									if opts.probed == nil {
										noticeMySQLClockDistanceOnce(logger, mockDb, sqlLogShape(liveStmtQuery))
									}
									matchedResp, matchedMock = recordedResponse(m), m
								} else if m := pickMySQLOrderOnlyOwnMock(ctx, mockDb, gate, &gate.driftVerdicts, nil, orderedCands, testsOwn, liveStmtQuery, req); m != nil {
									matchedResp, matchedMock = recordedResponse(m), m
								} else if calCands := filterOwnCalendarDateCands(ctx, gate, orderedCands, testsOwn, liveStmtQuery, req, false, false); len(calCands) > 0 {
									if pick := pickExcusedMySQLMockWithOpts(ctx, logger, mockDb, gate, &gate.driftVerdicts, nil, calCands, testsOwn, liveStmtQuery, req, false, opts.probed != nil); pick.mock != nil {
										matchedResp, matchedMock = recordedResponse(pick.mock), pick.mock
									}
								}
							}
						} else {
							knownWrite := isKnownRecordedWrite()
							if !writeRepeatRefused && !detectOpenE {
								if m := pickMySQLClockDistanceMockWithOutsideProbed(ctx, mockDb, gate, orderedCands, testsOwn, liveStmtQuery, req, false, !knownWrite, opts.probed != nil); m != nil {
									if knownWrite && opts.probed == nil {
										noticeMySQLClockDistanceOnce(logger, mockDb, sqlLogShape(liveStmtQuery))
									}
									matchedResp, matchedMock = recordedResponse(m), m
								} else if knownWrite {
									if calCands := filterOwnCalendarDateCands(ctx, gate, orderedCands, testsOwn, liveStmtQuery, req, false, false); len(calCands) > 0 {
										if pick := pickExcusedMySQLMockWithOpts(ctx, logger, mockDb, gate, &gate.driftVerdicts, nil, calCands, testsOwn, liveStmtQuery, req, false, opts.probed != nil); pick.mock != nil {
											matchedResp, matchedMock = recordedResponse(pick.mock), pick.mock
										}
									}
								}
							}
							if matchedMock == nil && !detectOpenE && opts.probed == nil && !writeRepeatRefused && !knownWrite && opts.checkSpentOwnClockRead != nil {
								if m := opts.checkSpentOwnClockRead(liveStmtQuery); m != nil && msGate.Allow(m) {
									probe := pickExcusedMySQLMockWithOpts(ctx, logger, mockDb, gate, &gate.driftVerdicts, nil, orderedCands, testsOwn, liveStmtQuery, req, false, true)
									if probe.mock == nil || !testsOwn(probe.mock) || probe.verdict != dynamicval.VerdictAppMinted ||
										!mysqlCandidateWithinSlowClockWindow(mockDb, probe.mock, gate, liveStmtQuery, req, newMySQLDynamicValBaseOpts(nil, mockDb), 5*time.Minute) {
										noticeMySQLSpentReadFallbackOnce(logger, mockDb, m.Name, sqlLogShape(liveStmtQuery))
										return bindPreparedStmtResponse(logger, logger != nil && logger.Core().Enabled(zap.DebugLevel), req, &m.Spec.MySQLResponses[0], decodeCtx), true, nil, nil
									}
								}
							}
							if matchedMock == nil {
								excOwn := testsOwn
								excAppOnly := writeRepeatRefused || knownWrite
								excCands := orderedCands
								excLogger := logger
								allowAppStartOrdinary := outside && isMySQLAtAppStart(mockDb) && !isMySQLScopedMockReplayWithoutExactView(mockDb) && !isMySQLLockTableSQL(liveStmtQuery)
								if outside {
									excOwn = nil
									excAppOnly = !allowAppStartOrdinary
									excCands = filterMySQLOutsideUnownedCands(mockDb, orderedCands)
									excLogger = nil
								}
								if !knownWrite && !mysqlCommandIsWrite(req, decodeCtx) && len(excCands) > 0 {
									hasNonDateMarked := false
									for _, c := range excCands {
										if c != nil && mysqlMockHasRequestMaskOrNoise(c) &&
											!mysqlMockBelongsToOtherTestForDB(mockDb, c, outside) {
											if !hasNonDateMarked && mysqlMockHasNonDateReqNoiseForReq(c, req, liveStmtQuery, decodeCtx) {
												hasNonDateMarked = true
											}
										}
									}
									markedExecBlocked := blockNoiseForKnownExec
									if hasNonDateMarked && !markedExecBlocked &&
										(mysqlSetHasExactRecordedCall(mockDb, req, decodeCtx) || mysqlSetHasUnmarkedMovedDateMatch(ctx, mockDb, req, liveStmtQuery, decodeCtx)) {
										markedExecBlocked = true
									}
									if markedExecBlocked && hasNonDateMarked {
										unmarkedOnly := make([]*models.Mock, 0, len(excCands))
										for _, c := range excCands {
											if c != nil && !mysqlMockHasNonDateReqNoiseForReq(c, req, liveStmtQuery, decodeCtx) {
												unmarkedOnly = append(unmarkedOnly, c)
											}
										}
										excCands = unmarkedOnly
									}
								}
								if len(excCands) > 0 {
									// When open-test auto-learning is active, defer
									// pickExcusedMySQLMockWithOpts until after
									// pickAutoLearnMySQLDecision so CollectForLearn runs
									// first and transient recorded-set load errors never
									// poison DynamicValOriginIndex before a retry.
									if !detectOpenE {
										if pick := pickExcusedMySQLMockWithOpts(ctx, excLogger, mockDb, gate, &gate.driftVerdicts, nil, excCands, excOwn, liveStmtQuery, req, excAppOnly, opts.probed != nil || outside); pick.mock != nil &&
											(!outside || pick.verdict == dynamicval.VerdictAppMinted || pick.measuredOnly || allowAppStartOrdinary || pick.unclearReason == dynamicval.ReasonAppStartCollidingValue) {
											matchedResp, matchedMock = recordedResponse(pick.mock), pick.mock
											if outside && pick.verdict != dynamicval.VerdictAppMinted && !pick.measuredOnly {
												noteMySQLOutsideServe(logger, mockDb, pick.mock.Name)
											}
										}
									}
								}
								if matchedMock == nil && !outside && !mysqlCommandIsWrite(req, decodeCtx) && defExecMockTest == nil {
									hasOwnE := false
									for _, ec := range orderedCands {
										if ec != nil && testsOwn(ec) {
											hasOwnE = true
											break
										}
									}
									if !hasOwnE {
										if fm := pickMySQLOutsideFilterRead(mockDb, orderedCands, liveStmtQuery, req, decodeCtx); fm != nil {
											matchedResp, matchedMock = recordedResponse(fm), fm
											outsideFilterReadPicked = true
										}
									}
								}
							}
						}
					}
					if matchedMock == nil && !openTestOutsidePauseRefused && !deferredMaskedExecRefused && len(execDynTableCands) > 0 {
						orderedCands := orderMySQLCandsByBoundTx(orderMySQLCandsByOwnAuth(mockDb, execDynTableCands, decodeCtx), bound)
						if isKnownRecordedRead() {
							if calDyn := filterOwnCalendarDateCands(ctx, gate, orderedCands, testsOwn, liveStmtQuery, req, false, true); len(calDyn) > 0 {
								if pick := pickExcusedMySQLExecDynamicTableMock(ctx, logger, mockDb, gate, &gate.driftVerdicts, calDyn, testsOwn, liveStmtQuery, req, false, opts.probed != nil); pick.mock != nil {
									matchedResp, matchedMock = recordedResponse(pick.mock), pick.mock
								}
							}
						} else {
							knownWrite := isKnownRecordedWrite()
							if !writeRepeatRefused && knownWrite {
								if calDyn := filterOwnCalendarDateCands(ctx, gate, orderedCands, testsOwn, liveStmtQuery, req, false, true); len(calDyn) > 0 {
									if pick := pickExcusedMySQLExecDynamicTableMock(ctx, logger, mockDb, gate, &gate.driftVerdicts, calDyn, testsOwn, liveStmtQuery, req, false, opts.probed != nil); pick.mock != nil {
										matchedResp, matchedMock = recordedResponse(pick.mock), pick.mock
									}
								}
							}
							if matchedMock == nil {
								if pick := pickExcusedMySQLExecDynamicTableMock(ctx, logger, mockDb, gate, &gate.driftVerdicts, orderedCands, testsOwn, liveStmtQuery, req, writeRepeatRefused || knownWrite, opts.probed != nil); pick.mock != nil {
									matchedResp, matchedMock = recordedResponse(pick.mock), pick.mock
								}
							}
						}
					}
					if matchedMock == nil && !openTestOutsidePauseRefused && !deferredMaskedExecRefused && len(execReorderedCands) > 0 {
						orderedCands := orderMySQLCandsByBoundTx(orderMySQLCandsByOwnAuth(mockDb, execReorderedCands, decodeCtx), bound)
						if isKnownRecordedRead() {
							if m := pickMySQLClockDistanceMockProbed(ctx, mockDb, gate, orderedCands, testsOwn, liveStmtQuery, req, true, opts.probed != nil); m != nil {
								matchedResp, matchedMock = recordedResponse(m), m
							} else if calCands := filterOwnCalendarDateCands(ctx, gate, orderedCands, testsOwn, liveStmtQuery, req, true, false); len(calCands) > 0 {
								if pick := pickReorderedMySQLWriteMock(ctx, logger, mockDb, gate, calCands, testsOwn, liveStmtQuery, req, false, opts.probed != nil); pick.mock != nil {
									matchedResp, matchedMock = recordedResponse(pick.mock), pick.mock
								}
							}
						} else {
							knownWrite := isKnownRecordedWrite()
							if !writeRepeatRefused && knownWrite {
								if m := pickMySQLClockDistanceMockProbed(ctx, mockDb, gate, orderedCands, testsOwn, liveStmtQuery, req, true, opts.probed != nil); m != nil {
									matchedResp, matchedMock = recordedResponse(m), m
								} else if calCands := filterOwnCalendarDateCands(ctx, gate, orderedCands, testsOwn, liveStmtQuery, req, true, false); len(calCands) > 0 {
									if pick := pickReorderedMySQLWriteMock(ctx, logger, mockDb, gate, calCands, testsOwn, liveStmtQuery, req, false, opts.probed != nil); pick.mock != nil {
										matchedResp, matchedMock = recordedResponse(pick.mock), pick.mock
									}
								}
							}
							if matchedMock == nil {
								if pick := pickReorderedMySQLWriteMock(ctx, logger, mockDb, gate, orderedCands, testsOwn, liveStmtQuery, req, writeRepeatRefused || knownWrite, opts.probed != nil); pick.mock != nil {
									matchedResp, matchedMock = recordedResponse(pick.mock), pick.mock
								}
							}
						}
					}
					if matchedMock == nil && !openTestOutsidePauseRefused && !deferredMaskedExecRefused && deferNoiseExecFallback && !writeRepeatRefused && !blockNoiseForKnownExec {
						if fb := fallbacks.windowPick(); fb != nil {
							if fb = rankExecNoiseTier(true, fb); fb != nil {
								if outside || !mysqlNoisePickHasEarlierMaskedOwnMock(mockDb, fb, execDriftCands, testsOwn, req, liveStmtQuery, liveStatementParams, userBodyNoise) {
									matchedResp, matchedMock = recordedResponse(fb), fb
								}
							}
						} else if fb := fallbacks.anyPick(); fb != nil {
							if fb = rankExecNoiseTier(false, fb); fb != nil {
								if outside || !mysqlNoisePickHasEarlierMaskedOwnMock(mockDb, fb, execDriftCands, testsOwn, req, liveStmtQuery, liveStatementParams, userBodyNoise) {
									matchedResp, matchedMock = recordedResponse(fb), fb
								}
							}
						} else if !outside || !mysqlCommandIsWrite(req, decodeCtx) {
							if fb := fallbacks.scorePick(); fb != nil {
								matchedResp, matchedMock = recordedResponse(fb), fb
							}
						}
					}
					if outside && matchedMock != nil {
						outsideChangedPicked = true
					}
					if matchedMock == nil && deferredExecSpentResp != nil {
						return deferredExecSpentResp, true, nil, nil
					}
					if matchedMock == nil && !openTestOutsidePauseRefused && !deferredMaskedExecRefused && !writeRepeatRefused && !outside && !blockNoiseForInTestNoTestExec && len(execDriftCands) > 0 && opts.probed == nil &&
						(noiseEngine == nil || (!noiseEngine.StrictEnabled() && !noiseEngine.DetectionEnabled())) && !isKnownRecordedRead() {
						orderedCands := orderMySQLCandsByBoundTx(orderMySQLCandsByOwnAuth(mockDb, execDriftCands, decodeCtx), bound)
						if soleMock := pickMySQLSoleUnusedOwnCall(ctx, logger, mockDb, gate, orderedCands, testsOwn, isAhead, txAgrees, bound, liveStmtQuery, liveStatementParams, req, decodeCtx, isKnownRecordedWrite(), false); soleMock != nil {
							matchedResp, matchedMock = recordedResponse(soleMock), soleMock
							skipAutoLearnNoise = true
						}
					}
					if matchedMock == nil && !openTestOutsidePauseRefused && !deferredMaskedExecRefused && !writeRepeatRefused && !outside && (len(execDriftCands) > 0 || len(maskedExecOwnFallbackCands) > 0) && opts.probed == nil &&
						(noiseEngine == nil || !noiseEngine.StrictEnabled()) {
						fbCands := execDriftCands
						if len(maskedExecOwnFallbackCands) > 0 {
							if len(fbCands) == 0 {
								fbCands = maskedExecOwnFallbackCands
							} else {
								merged := make([]*models.Mock, 0, len(fbCands)+len(maskedExecOwnFallbackCands))
								merged = append(merged, fbCands...)
								merged = append(merged, maskedExecOwnFallbackCands...)
								fbCands = merged
							}
						}
						orderedCands := orderMySQLCandsByBoundTx(orderMySQLCandsByOwnAuth(mockDb, fbCands, decodeCtx), bound)
						if fbMock, fbNotice := pickMySQLMaskedOwnFallbackExec(ctx, mockDb, orderedCands, sessionShapeSnap, testsOwn, liveStmtQuery, liveStatementParams, &req); fbMock != nil {
							matchedResp, matchedMock = recordedResponse(fbMock), fbMock
							maskedOwnFallbackNotice = fbNotice
							skipAutoLearnNoise = true
						}
					}
					if matchedMock == nil && len(deferredOpenOutExecCands) > 0 && sameStatementOnly && !opts.exactOnly {
						_, _, hasDeferredPauseSched := integrations.CurrentPauseIndex(mockDb)
						isDeferredWrite := mysqlCommandIsWrite(req, decodeCtx)
						if pm, outcome := decideMySQLOutsidePauseMock(ctx, mockDb, gate, deferredOpenOutExecCands, liveStmtQuery, req, liveStatementParams, decodeCtx, isDeferredWrite, true, opts.outsideSecondLookEval); outcome == mysqlOutsidePauseServed && pm != nil {
							matchedResp, matchedMock = recordedResponse(pm), pm
							outsideWriteClaimed = true
						} else if outcome == mysqlOutsidePauseRefused {
							if hasDeferredPauseSched {
								openTestOutsidePauseRefused = true
								if opts.outsidePauseRefused != nil {
									*opts.outsidePauseRefused = true
								}
							}
						} else if !blockNoiseForKnownExec && len(maskedExecOwnCands) == 0 && len(maskedExecPoolCands) >= 1 {
							cands := maskedExecPoolCands
							if isDeferredWrite {
								avail := make([]maskedExecCand, 0, len(cands))
								for _, c := range cands {
									if c.mock == nil || isMySQLMockServedInReplay(mockDb, c.mock.Name) || mysqlStoreOutsideUsed(mockDb, c.mock.Name) {
										continue
									}
									if unused, _ := mysqlOutsideFilterChangedUsed(mockDb, []*models.Mock{c.mock}); len(unused) == 0 {
										continue
									}
									avail = append(avail, c)
								}
								cands = avail
							}
							if len(cands) >= 1 {
								actMsg, _ := req.Message.(*mysql.StmtExecutePacket)
								if candResp, candMock := pickMaskedExecCand(mockDb, msGate, cands, actMsg, liveExec, liveStatementParams); candMock != nil {
									if !isDeferredWrite || claimMySQLOutsideChangedMock(mockDb, candMock.Name) {
										matchedResp, matchedMock = candResp, candMock
										matchedExecUsedMask = true
										if isDeferredWrite {
											outsideWriteClaimed = true
										}
									}
								}
							}
						}
					}
					if matchedMock == nil && !openTestOutsidePauseRefused && !deferredMaskedExecRefused && shapeBucketServed != nil && len(shapeBucketServed.Spec.MySQLResponses) > 0 {
						if shapeBucketNoConsume {
							if opts.served != nil {
								opts.served.mock = shapeBucketServed
							}
							return bindPreparedStmtResponse(logger, debugOn, req, &shapeBucketServed.Spec.MySQLResponses[0], decodeCtx), true, nil, nil
						}
						matchedResp, matchedMock = recordedResponse(shapeBucketServed), shapeBucketServed
						outsideWriteClaimed = true
					} else if shapeBucketServed != nil && !shapeBucketNoConsume && matchedMock != nil && matchedMock != shapeBucketServed {
						unclaimMySQLOutsideChangedMock(mockDb, shapeBucketServed.Name)
					}
					if matchedMock == nil && !opts.exactOnly && opts.probed == nil && !mysqlCommandIsWrite(req, decodeCtx) && !isMySQLLearnRound(ctx) && !isMockReplay {
						if eaMock := pickMySQLAllDistinctEqualAnswerRead(ctx, mockDb, req, liveStmtQuery, liveStatementParams, decodeCtx, execDriftCands); eaMock != nil && len(eaMock.Spec.MySQLResponses) > 0 && msGate.Allow(eaMock) {
							return bindPreparedStmtResponse(logger, debugOn, req, &eaMock.Spec.MySQLResponses[0], decodeCtx), true, nil, nil
						}
					}
					if matchedMock == nil && !openTestOutsidePauseRefused && !deferredMaskedExecRefused && (opts.outsidePauseRefused == nil || !*opts.outsidePauseRefused) && (opts.shapeIndexNeverRecorded == nil || !*opts.shapeIndexNeverRecorded) && opts.probed == nil && mysqlCommandIsWrite(req, decodeCtx) && !isMySQLLearnRound(ctx) && (noiseEngine == nil || !noiseEngine.DetectionEnabled()) {
						if bgMock, consume := pickMySQLInTestBackgroundWrite(ctx, logger, mockDb, gate, req, liveStmtQuery, liveStatementParams, decodeCtx, execDriftCands, testsOwn, writeRepeatRefused); bgMock != nil {
							if consume {
								matchedResp, matchedMock = recordedResponse(bgMock), bgMock
							} else {
								return bindPreparedStmtResponse(logger, debugOn, req, &bgMock.Spec.MySQLResponses[0], decodeCtx), true, nil, nil
							}
						}
					}
					hasOpenTest := !outside && !integrations.OutsideTestView(mockDb) && (exactServing || windowActive)
					learnScope := mocknoise.ScopeBeforeFirstTest
					if hasOpenTest {
						learnScope = mocknoise.ScopeOpenTest
					} else if outside && !isMockReplay && hasCurPause && curPauseSched != nil && curPauseIdx > 0 {
						learnScope = mocknoise.ScopePresentPause
					}
					if learnScope != mocknoise.ScopeBeforeFirstTest && !integrations.LearnEnded(mockDb) && matchedMock == nil && !openTestOutsidePauseRefused && !deferredMaskedExecRefused && !writeRepeatRefused && opts.probed == nil &&
						noiseEngine != nil && noiseEngine.DetectionEnabled() && !noiseEngine.StrictEnabled() &&
						(len(execDriftCands) > 0 || (learnScope == mocknoise.ScopePresentPause && (len(outsideWriteExecNoiseCands) > 0 || len(outsideUsedShapeCands) > 0))) {
						learnPool := execDriftCands
						if learnScope == mocknoise.ScopePresentPause && (len(outsideWriteExecNoiseCands) > 0 || len(outsideUsedShapeCands) > 0) {
							merged := make([]*models.Mock, 0, len(execDriftCands)+len(outsideWriteExecNoiseCands)+len(outsideUsedShapeCands))
							merged = append(merged, execDriftCands...)
							merged = append(merged, outsideWriteExecNoiseCands...)
							merged = append(merged, outsideUsedShapeCands...)
							learnPool = merged
						}
						orderedCands := orderMySQLCandsByBoundTx(orderMySQLCandsByOwnAuth(mockDb, learnPool, decodeCtx), bound)
						if res := pickAutoLearnMySQLDecision(ctx, logger, mockDb, gate, msGate, learnScope, curPauseSched, curPauseIdx, nil, orderedCands, testsOwn, liveStmtQuery, req, decodeCtx, statementQuery); res.outcome == mocknoise.LearnServeServe && res.mock != nil {
							matchedResp, matchedMock = recordedResponse(res.mock), res.mock
							autoLearnAlreadyConsumed = res.consumed
							autoLearnBorrowedRead = !res.consumed || res.usedOtherTest || (res.usedOtherScope && isReadCmd)
							if res.answerWithoutLearning {
								skipAutoLearnNoise = true
							} else {
								autoLearnedDrift = res.drift
								autoLearnedStampedClone = res.stampedClone
								autoLearnEmitNotice = res.emitNotice
							}
						} else if res.outcome == mocknoise.LearnServeRefuse {
							deferredDetectUnclearExec = nil
							if learnScope == mocknoise.ScopePresentPause && opts.outsidePauseRefused != nil {
								*opts.outsidePauseRefused = true
							}
						} else if res.denyReason == mocknoise.DenyIncompleteList {
							deferredDetectUnclearExec = nil
							if learnScope == mocknoise.ScopePresentPause && opts.outsidePauseRefused != nil {
								*opts.outsidePauseRefused = true
							}
						} else if learnScope == mocknoise.ScopeOpenTest {
							isWriteOpenE := mysqlCommandIsWrite(req, decodeCtx)
							if !writeRepeatRefused {
								if m := pickMySQLClockDistanceMockWithOutsideProbed(ctx, mockDb, gate, orderedCands, testsOwn, liveStmtQuery, req, false, !isKnownRecordedWrite(), opts.probed != nil); m != nil && (!isWriteOpenE || testsOwn == nil || testsOwn(m)) {
									matchedResp, matchedMock = recordedResponse(m), m
								}
							}
							if matchedMock == nil {
								if pick := pickExcusedMySQLMockWithOpts(ctx, logger, mockDb, gate, &gate.driftVerdicts, nil, orderedCands, testsOwn, liveStmtQuery, req, writeRepeatRefused || isKnownRecordedWrite(), opts.probed != nil); pick.mock != nil && (!isWriteOpenE || testsOwn == nil || testsOwn(pick.mock)) {
									if !pick.measuredOnly && len(pick.mock.Spec.ReqBodyNoise) == 0 && len(userBodyNoise) == 0 {
										if pick.verdict == dynamicval.VerdictAppMinted || !mysqlDetectUnclearIsScalarWHO(gate, pick.mock, pick.unclearPath, liveStmtQuery) {
											deferredDetectUnclearExec = pick.mock
										}
									} else {
										matchedResp, matchedMock = recordedResponse(pick.mock), pick.mock
									}
								}
							}
						} else if learnScope == mocknoise.ScopePresentPause &&
							res.denyReason == mocknoise.DenyOriginIncomplete &&
							opts.outsidePauseRefused != nil {
							*opts.outsidePauseRefused = true
						}
					}
					if matchedMock == nil && deferredDetectUnclearExec != nil &&
						!deferredDetectUnclearExec.TestModeInfo.Concurrent &&
						(outside || isReadCmd || testsOwn == nil || testsOwn(deferredDetectUnclearExec)) {
						matchedResp, matchedMock = recordedResponse(deferredDetectUnclearExec), deferredDetectUnclearExec
						skipAutoLearnNoise = true
					}
				}
				if matchedMock == nil {
					// A miss: its report reads the gate's diagnostics as the walk
					// gave them.
					fallbacks.diagnose()
				}
			} else if matchedMock == nil {
				// A miss: its report reads the gate's diagnostics as the walk
				// gave them.
				fallbacks.diagnose()
			}
			if matchedMock == nil && outside && !isMockReplay && hasCurPause && curPauseSched != nil && curPauseIdx > 0 &&
				!integrations.LearnEnded(mockDb) && !deferredMaskedExecRefused && opts.probed == nil &&
				noiseEngine != nil && noiseEngine.DetectionEnabled() && !noiseEngine.StrictEnabled() {
				pauseLearnPool := make([]*models.Mock, 0, len(fallbacks.list)+len(outsideWriteExecNoiseCands)+len(outsideUsedShapeCands))
				for i := range fallbacks.list {
					e := &fallbacks.list[i]
					if !e.definitive && e.queryExact && e.mock != nil {
						pauseLearnPool = append(pauseLearnPool, e.mock)
					}
				}
				pauseLearnPool = append(pauseLearnPool, outsideWriteExecNoiseCands...)
				pauseLearnPool = append(pauseLearnPool, outsideUsedShapeCands...)
				if len(pauseLearnPool) > 0 {
					orderedCands := orderMySQLCandsByBoundTx(orderMySQLCandsByOwnAuth(mockDb, pauseLearnPool, decodeCtx), bound)
					if res := pickAutoLearnMySQLDecision(ctx, logger, mockDb, gate, msGate, mocknoise.ScopePresentPause, curPauseSched, curPauseIdx, nil, orderedCands, testsOwn, liveStmtQuery, req, decodeCtx, statementQuery); res.outcome == mocknoise.LearnServeServe && res.mock != nil {
						matchedResp, matchedMock = recordedResponse(res.mock), res.mock
						autoLearnAlreadyConsumed = res.consumed
						autoLearnBorrowedRead = !res.consumed || res.usedOtherTest || (res.usedOtherScope && isReadCmd)
						if res.answerWithoutLearning {
							skipAutoLearnNoise = true
						} else {
							autoLearnedDrift = res.drift
							autoLearnedStampedClone = res.stampedClone
							autoLearnEmitNotice = res.emitNotice
						}
					} else if (res.outcome == mocknoise.LearnServeRefuse ||
						res.denyReason == mocknoise.DenyIncompleteList ||
						res.denyReason == mocknoise.DenyOriginIncomplete) &&
						opts.outsidePauseRefused != nil {
						*opts.outsidePauseRefused = true
					}
				}
			}
		}
	}

	// A COM_STMT_EXECUTE that found no mock of its own test to serve, in a
	// test whose recording holds EXECUTEs that lost their statement (see
	// lostStatements). One of those may be this command's own: its query is
	// lost, and nothing left in the set says which statement it ran. Serving
	// another test's EXECUTE instead, picked by its query alone (FIFO), by
	// its parameters alone, or by score, answers the command with that
	// test's result (keploy #4810: another order's OK in place of this
	// order's duplicate-key error), which can pass the test when it should
	// fail. So the command is a miss that names the mocks it may have been,
	// and why. An exact match on the query and every parameter
	// (defExecMock, defExecMockTest) is still served: it is the answer the matcher gives a
	// genuinely reusable read, whatever else the window holds. (A command no
	// mock answers at all is the miss below, which names them too.)
	var lost []*models.Mock
	if req.Header.Type == sCOM_STMT_EXEC && !stmtMatched && len(unknownStatements) > 0 &&
		(matchedMock == nil || (!mockInCurrentWindow(matchedMock) && matchedMock != defExecMock && matchedMock != defExecMockTest && matchedMock != lostExactOwnMock)) {
		var err error
		if lost, err = lostStatements(unknownStatements); err != nil {
			return nil, false, nil, err
		}
	}
	if skippedOwnAuthMock != nil && matchedMock != nil && !testsOwn(matchedMock) {
		keepMatched := false
		liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
		recDB, recUser := mysqlRecordedDBAndUserWithConn(mockDb, matchedMock, liveUser != "")
		switch skippedOwnAuthField {
		case "database":
			cmdSQL := liveStatement
			if req.Header.Type == sCOM_STMT_EXEC {
				cmdSQL = liveStmtQuery
			}
			userOK := liveUser == "" || recUser == "" || recUser == liveUser ||
				!mysqlSetIsLiveUser(mockDb, recUser) ||
				!mysqlUsersSeeDifferentDataOn(mockDb, &req, decodeCtx, cmdSQL, matchedMock, liveUser, recUser)
			if liveDB != "" && recDB != "" && strings.EqualFold(recDB, liveDB) && userOK {
				keepMatched = true
			}
		case "user":
			cmdSQL := liveStatement
			if req.Header.Type == sCOM_STMT_EXEC {
				cmdSQL = liveStmtQuery
			}
			dbOK := liveDB == "" || recDB == "" || strings.EqualFold(recDB, liveDB) ||
				!mysqlSetHasRecordedDB(mockDb, liveDB) || mysqlSQLAllTablesSchemaQualified(cmdSQL)
			if liveUser != "" && recUser != "" && recUser == liveUser && dbOK {
				keepMatched = true
			}
		}
		if !keepMatched {
			if outsideWriteClaimed {
				unclaimMySQLOutsideChangedMock(mockDb, matchedMock.Name)
				outsideWriteClaimed = false
			}
			matchedMock = nil
			matchedResp = nil
		}
	}

	if len(lost) > 0 && matchedMock != nil {
		if outsideWriteClaimed {
			unclaimMySQLOutsideChangedMock(mockDb, matchedMock.Name)
		}
		miss := unknownStatementsMiss(lost, matchedMock, mysqlCandidates)
		miss.places = logged.places().or(miss.places)
		return nil, false, miss, nil
	}

	if matchedMock != nil {
		gateMock := matchedMock
		if len(autoLearnedDrift) > 0 {
			if autoLearnedStampedClone != nil {
				gateMock = autoLearnedStampedClone
			} else {
				gateMock = mocknoise.CloneWithLearnedNoise(matchedMock, autoLearnedDrift)
			}
		}
		if !msGate.Allow(gateMock) {
			if outsideWriteClaimed {
				unclaimMySQLOutsideChangedMock(mockDb, matchedMock.Name)
				outsideWriteClaimed = false
			}
			matchedMock = nil
			matchedResp = nil
			autoLearnedDrift = nil
			autoLearnEmitNotice = nil
			autoLearnBorrowedRead = false
			autoLearnAlreadyConsumed = false
		}
	}

	if opts.probed != nil {
		if matchedResp != nil {
			*opts.probed = matchedMock
		}
		return nil, false, nil, nil
	}

	if (matchedResp == nil || (matchedMock != nil && !testsOwn(matchedMock))) &&
		!deferredMaskedQueryRefused && !deferredMaskedExecRefused &&
		exactServing && !outside && !opts.exactOnly &&
		(noiseEngine == nil || !noiseEngine.StrictEnabled()) &&
		(req.Header.Type == sCOM_QUERY || req.Header.Type == sCOM_STMT_EXEC) &&
		mysqlCommandIsWrite(req, decodeCtx) {
		reclaimSQL := liveStatement
		if req.Header.Type == sCOM_STMT_EXEC {
			reclaimSQL = liveStmtQuery
		}
		if rm := tryReclaimMySQLStolenOwnWrite(ctx, logger, mockDb, gate, req, reclaimSQL, liveStatementParams, decodeCtx); rm != nil && msGate.Allow(rm) {
			if outsideWriteClaimed && matchedMock != nil {
				unclaimMySQLOutsideChangedMock(mockDb, matchedMock.Name)
				outsideWriteClaimed = false
			}
			matchedMock = rm
			matchedResp = &rm.Spec.MySQLResponses[0]
			reclaimed = true
		}
	}

	if matchedResp == nil {
		// System-variable read (SELECT @@[session.|global.]<var>) with no exact
		// mock. Connector/J issues these LIVE during connection setup
		// (useLocalSessionState=false) — e.g. getTransactionIsolation() →
		// "SELECT @@session.transaction_isolation" — and they are frequently
		// absent from the recording (read at replay, not at record). Their value
		// IS recorded, though: the connection-setup probe
		// "SELECT @@... AS <var>, ..." captured every session variable in one
		// result set. Serve <var>'s REAL recorded value as a correctly-framed
		// single-column result set, instead of cross-serving a different var's
		// mock (see rejectsCrossVariableRead). Same spirit as the graceful
		// control-statement OK just below — deterministic, recorded data, no
		// fabrication. Only runs when no exact mock matched, so recorded
		// system-var reads are unaffected.
		if req.Header.Type == sCOM_QUERY {
			if qp, ok := req.Message.(*mysql.QueryPacket); ok {
				// First: an unrecorded single system-variable read is resolved
				// from the connection-setup probe (see the block comment above
				// and rejectsCrossVariableRead). Ordered BEFORE the control-statement
				// OK so the read is answered with its REAL recorded value rather
				// than a bare OK.
				if varName, isVarRead := parseSingleSystemVarRead(qp.Query); isVarRead {
					if pool == nil {
						if err := loadPool(); err != nil {
							return nil, false, nil, err
						}
					}
					if resp := buildSessionVarResponse(logger, pool, varName, decodeCtx); resp != nil {
						logger.Debug("served system-variable read from recorded session probe",
							zap.String("var", varName))
						return resp, true, nil, nil
					}
				}

				// Graceful generic OK for common control statements (no mocks)
				// Match on the executable statement: a prologued
				// "/*dde=...*/ SET NAMES utf8mb4" is a SET, and testing the raw
				// text would classify it as an unknown statement and fall
				// through to the mismatch path.
				q := sqlStatementIdentity(qp.Query)
				switch {
				case strings.EqualFold(q, "BEGIN"),
					strings.EqualFold(q, "START TRANSACTION"),
					strings.EqualFold(q, "COMMIT"),
					strings.EqualFold(q, "ROLLBACK"),
					hasPrefixFold(q, "SET "),
					// DDL/control that only expects an OK from server
					hasPrefixFold(q, "ALTER "),
					hasPrefixFold(q, "CREATE "),
					hasPrefixFold(q, "DROP "),
					hasPrefixFold(q, "TRUNCATE "),
					hasPrefixFold(q, "RENAME "),
					hasPrefixFold(q, "LOCK TABLES"),
					hasPrefixFold(q, "UNLOCK TABLES"),
					hasPrefixFold(q, "SAVEPOINT "),
					hasPrefixFold(q, "RELEASE SAVEPOINT "),
					hasPrefixFold(q, "USE "):
					// Build a minimal OK; encoder will set length from payload.
					seq := byte(1)
					if req.PacketBundle.Header != nil && req.PacketBundle.Header.Header != nil {
						seq = req.PacketBundle.Header.Header.SequenceID + 1
					}
					statusFlags := uint16(serverStatusAutocommit)
					if off, isAC := mysqlSetAutocommitDirective(q); isAC {
						if off {
							statusFlags = serverStatusInTrans
						}
						if decodeCtx != nil {
							decodeCtx.AutocommitOff = off
							decodeCtx.InTx = off
							if !off {
								decodeCtx.Bound, decodeCtx.BoundWindow = nil, time.Time{}
							}
						}
					}
					generic := &mysql.Response{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 7, SequenceID: seq},
								Type:   mysql.StatusToString(mysql.OK),
							},
							Message: &mysql.OKPacket{
								Header:       mysql.OK,
								AffectedRows: 0,
								LastInsertID: 0,
								StatusFlags:  statusFlags,
								Warnings:     0,
								Info:         "",
							},
						},
					}
					if ce := logger.Check(zap.DebugLevel, "Returning synthetic OK for unmocked control/DDL"); ce != nil {
						ce.Write(zap.String("query", sqlLogShape(q)))
					}

					return generic, true, nil, nil
				}
			}
		}

		// Legacy recordings without an explicit lifetime metadata field did not
		// mark COM_INIT_DB as session-scoped, so under per-test scoping a
		// COM_INIT_DB captured in one test is hidden from later tests. Match
		// only an exact recorded schema from an untagged legacy COM_INIT_DB
		// recording (mismatched schemas stay refused).
		if req.Header.Type == sCOM_INIT_DB && !opts.exactOnly {
			if actInit, ok := req.Message.(*mysql.InitDBPacket); ok && actInit != nil {
				if legacyResp := findMySQLLegacyInitDBResponse(mockDb, actInit.Schema); legacyResp != nil {
					return legacyResp, true, nil, nil
				}
			}
		}

		// COM_STMT_SEND_LONG_DATA streams a single parameter value to the
		// server ahead of COM_STMT_EXECUTE and, per the MySQL protocol, has
		// NO server response. Connector/J emits it for stream-bound
		// parameters (setBinaryStream / setBlob / setCharacterStream / large
		// setBytes), so any Java app writing a BLOB/CLOB hits this path. The
		// matcher has no per-mock comparison for it (the payload is just the
		// streamed bytes, already reflected in the subsequent EXECUTE's
		// recorded response), and the record window may legitimately not hold
		// a mock for it. Without graceful handling matchCommand falls through
		// to matchedResp==nil and query.go drops the connection with
		// "no matching mock" BEFORE its IsNoResponseCommand check — surfacing
		// to the client as SQLSTATE 08S01. Acknowledge it here: query.go sees
		// ok==true, runs no prepared-stmt cleanup, then its
		// IsNoResponseCommand branch continues without sending anything.
		if req.Header.Type == sCOM_STMT_SLD {
			// Consume the first recorded SEND_LONG_DATA mock (in-window
			// preferred, recorded order otherwise) so the recorder's
			// no-response SLD mocks are marked used instead of being flagged
			// unused / pruned. Fall back to plain synthetic acceptance when
			// the record window captured none.
			//
			// Historically the streamed payload was never content-compared at
			// all. Under schemaNoiseStrict each candidate is now gated through
			// the engine: a chunk whose data drifted outside learned/user
			// noise (body.data) cannot be consumed, and when every recorded
			// candidate is rejected that way the command is a real mismatch
			// instead of a silent pass. Detection diffs the consumed chunk and
			// learns the drift, so a later strict replay tolerates it.
			var sldExact, sldExactWindow, sldFallback, sldFallbackWindow, sldClosest *models.Mock
			var sldFallbackNotice, sldFallbackWinNotice bool
			var sldFallbackReason, sldFallbackWinReason string
			var sldDynBaseOpts *dynamicval.Options
			for idx, mock := range pool {
				if idx&0x3ff == 0 && ctx != nil && ctx.Err() != nil {
					return nil, false, nil, ctx.Err()
				}
				if mock.Kind != models.MySQL {
					continue
				}
				isSLD := false
				for _, mr := range mock.Spec.MySQLRequests {
					if mr.PacketBundle.Header != nil && mr.PacketBundle.Header.Type == sCOM_STMT_SLD {
						isSLD = true
						break
					}
				}
				if !isSLD {
					continue
				}
				exactBytes := sldExactBytes(mock, &req.PacketBundle)
				if isAhead(mock) && !exactBytes {
					continue
				}
				if sldClosest == nil {
					sldClosest = mock
				}
				if exactBytes || !sameStatementOnly {
					if !gate.allows(mock) {
						continue
					}
					if windowActive && mockInCurrentWindow(mock) {
						if sldExactWindow == nil {
							sldExactWindow = mock
						}
					} else if sldExact == nil {
						sldExact = mock
					}
					continue
				}
				if opts.exactOnly {
					continue
				}
				if sldDynBaseOpts == nil {
					o := newMySQLDynamicValBaseOpts(logger, mockDb)
					o.AppZone = mysqlAppZoneOf(ctx)
					sldDynBaseOpts = &o
				}
				allowed, needsNotice, reason := sldAllowsExact(ctx, mock, &req.PacketBundle, gate, sldDynBaseOpts)
				if !allowed {
					continue
				}
				if windowActive && mockInCurrentWindow(mock) {
					if sldFallbackWindow == nil {
						sldFallbackWindow = mock
						sldFallbackWinNotice = needsNotice
						sldFallbackWinReason = reason
					}
				} else if sldFallback == nil {
					sldFallback = mock
					sldFallbackNotice = needsNotice
					sldFallbackReason = reason
				}
			}
			chosen := sldExactWindow
			chosenNotice, chosenReason := false, ""
			if chosen == nil {
				chosen = sldExact
			}
			if chosen == nil {
				chosen = sldFallbackWindow
				chosenNotice, chosenReason = sldFallbackWinNotice, sldFallbackWinReason
			}
			if chosen == nil {
				chosen = sldFallback
				chosenNotice, chosenReason = sldFallbackNotice, sldFallbackReason
			}
			if chosen != nil && chosenNotice {
				noticeMySQLUnclearOnce(logger, mockDb, chosen.Name, "body.data", chosenReason, "COM_STMT_SEND_LONG_DATA")
			}
			if chosen == nil && sldClosest != nil {
				// Recorded SLD mocks exist but strict rejected every one:
				// unmarked payload drift is a real mismatch, not a pass.
				logger.Debug("schema-noise strict: all recorded COM_STMT_SEND_LONG_DATA candidates rejected",
					zap.String("closest_mock", sldClosest.Name))
				// The chunk's diffs are shown by the pool's places and those of
				// the recordings the report names, the chunks they redacted
				// among them.
				places := logged.places().or(placesOf(sldClosest)).or(gate.closestPlaces)
				fieldDiffs := gate.reportDiffs(places)
				if len(fieldDiffs) == 0 {
					if actSLD, ok := req.PacketBundle.Message.(*mysql.StmtSendLongDataPacket); ok && actSLD != nil {
						for _, mr := range sldClosest.Spec.MySQLRequests {
							if expSLD, ok := mr.Message.(*mysql.StmtSendLongDataPacket); ok && expSLD != nil {
								if expSLD.ParameterID != actSLD.ParameterID {
									fieldDiffs = append(fieldDiffs, models.MockFieldDiff{
										Path:     "body.parameter_id",
										Kind:     models.DiffKindValueChanged,
										Expected: fmt.Sprintf("%d", expSLD.ParameterID),
										Actual:   fmt.Sprintf("%d", actSLD.ParameterID),
									})
								}
								break
							}
						}
					}
				}
				return nil, false, &mockMiss{
					closestMock:    sldClosest.Name,
					fieldDiffs:     fieldDiffs,
					places:         places,
					strictRejected: gate.rejected,
					// Candidates existed and strict rejected them; leaving the
					// count at zero would make query.go report this as a mock
					// that was never recorded.
					candidateCount: mysqlCandidates,
					matchPhase:     models.MatchPhaseStrict,
				}, nil
			}
			if chosen != nil {
				if err := ctx.Err(); err != nil {
					return nil, false, nil, err
				}
				var detected map[string][]string
				if noiseEngine.DetectionEnabled() {
					if liveBody, ok := gate.liveRequestBody(); ok && len(liveBody) <= defaultAutoLearnMaxRequestBodyBytes {
						if recBody, rOK := gate.recordedBody(chosen); !rOK || len(recBody) <= defaultAutoLearnMaxRequestBodyBytes {
							detected, _ = noiseEngine.Detect(chosen, liveBody, userBodyNoise)
						}
					}
				}
				if ctx != nil && ctx.Err() != nil {
					return nil, false, nil, ctx.Err()
				}
				// The server answers no SEND_LONG_DATA: F gave the
				// application nothing back (stateServed).
				var oc *mysqlOutsideCache
				if useOutsidePool {
					oc = outsideCache
				}
				if updateMockWithOutside(ctx, logger, chosen, mockDb, detected, oc, isAhead(chosen)) {
					stateServed(ctx, chosen, &req.PacketBundle, nil)
					if outside && !sldExactBytes(chosen, &req.PacketBundle) && opts.probed == nil {
						noteMySQLOutsideServe(logger, mockDb, chosen.Name)
					}
				}
			}
			logger.Debug("Accepting COM_STMT_SEND_LONG_DATA (no-response command)",
				zap.Bool("consumed_recorded_mock", chosen != nil))
			return &mysql.Response{}, true, nil, nil
		}

		// COM_STMT_RESET clears the cursor / long-data state of a server
		// prepared statement and is defined to return an OK packet on
		// success (ERR only if the statement ID is unknown). Connector/J
		// emits it opportunistically before re-executing a
		// ServerPreparedStatement when it suspects lingering state — a
		// path that the record run often does not exercise because the
		// recorded driver is single-tenant. Without a mock we used to
		// drop the connection here, which surfaces to the client as
		// SQLSTATE 08S01 (CommunicationsException). Since the packet is
		// stateless from the mock's perspective, synthesizing an OK is
		// correct protocol behavior.
		if req.Header.Type == sCOM_STMT_RESET {
			stmtID := uint32(0)
			if rp, ok := req.Message.(*mysql.StmtResetPacket); ok {
				stmtID = rp.StatementID
			}
			seq := byte(1)
			if req.PacketBundle.Header != nil && req.PacketBundle.Header.Header != nil {
				seq = req.PacketBundle.Header.Header.SequenceID + 1
			}
			generic := &mysql.Response{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 7, SequenceID: seq},
						Type:   mysql.StatusToString(mysql.OK),
					},
					Message: &mysql.OKPacket{
						Header:       mysql.OK,
						AffectedRows: 0,
						LastInsertID: 0,
						StatusFlags:  0x0002,
						Warnings:     0,
						Info:         "",
					},
				},
			}
			logger.Debug("Returning synthetic OK for unmocked COM_STMT_RESET",
				zap.Uint32("statement_id", stmtID))
			return generic, true, nil, nil
		}

		if req.Header.Type == sCOM_STMT_PREP {
			if sp, ok := req.Message.(*mysql.StmtPreparePacket); ok && sp != nil {
				// Count placeholders in the statement, not in the prologue —
				// a sqlcommenter comment can legitimately contain a "?".
				numParams := uint16(strings.Count(sqlStatementIdentity(sp.Query), "?"))
				newStmtID := decodeCtx.NextStmtID
				decodeCtx.NextStmtID++

				seq := byte(1)
				if req.Header != nil && req.Header.Header != nil {
					seq = req.Header.Header.SequenceID + 1
				}
				var paramDefs []*mysql.ColumnDefinition41
				// eofAfterParams ends the parameter definitions for a
				// connection that did not negotiate CLIENT_DEPRECATE_EOF:
				// such a client (go-sql-driver) reads them up to an EOF
				// packet. Without one it waited for the rest of the
				// PREPARE_OK forever, so the app hung in PREPARE and never
				// sent the EXECUTE that is the miss to report. A connection
				// that negotiated it reads no EOF there (its next packet is
				// the answer to its next command).
				eofAfterParams := []byte{}
				if numParams > 0 {
					paramDefs = make([]*mysql.ColumnDefinition41, 0, numParams)
					for i := uint16(0); i < numParams; i++ {
						paramDefs = append(paramDefs, &mysql.ColumnDefinition41{
							Header: mysql.Header{
								PayloadLength: 22,
								SequenceID:    seq + 1 + byte(i),
							},
							Catalog:      "def",
							FixedLength:  0x0c,
							CharacterSet: 0,
							ColumnLength: 0,
							Type:         252,
							Flags:        0,
							Decimals:     0,
							Filler:       []byte{0x00, 0x00},
						})
					}
					if !decodeCtx.DeprecateEOF() {
						// EOF: 0xfe, no warnings, SERVER_STATUS_AUTOCOMMIT.
						eofAfterParams = []byte{5, 0, 0, seq + 1 + byte(numParams), mysql.EOF, 0x00, 0x00, 0x02, 0x00}
					}
				}

				prepareOk := &mysql.StmtPrepareOkPacket{
					Status:             0,
					StatementID:        newStmtID,
					NumColumns:         0,
					NumParams:          numParams,
					Filler:             0,
					WarningAvailable:   true,
					WarningCount:       0,
					ParamDefs:          paramDefs,
					EOFAfterParamDefs:  eofAfterParams,
					ColumnDefs:         nil,
					EOFAfterColumnDefs: []byte{},
				}

				synthetic := &mysql.Response{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 12, SequenceID: seq},
							Type:   mysql.COM_STMT_PREPARE_OK,
						},
						Message: prepareOk,
					},
				}

				// Wire the synthetic stmtID into the runtime maps so
				// the subsequent EXECUTE can be resolved by query.
				if decodeCtx.PreparedStatements != nil {
					decodeCtx.PreparedStatements[newStmtID] = prepareOk
				}
				if decodeCtx.StmtIDToQuery != nil {
					decodeCtx.StmtIDToQuery[newStmtID] = sp.Query
				}

				logger.Info("Synthesized PREPARE_OK for unmocked statement (likely TiDB+JDBC cachePrepStmts caching pre-record stmtIDs)",
					zap.String("query", sqlLogShape(sp.Query)),
					zap.Uint32("synthetic_stmt_id", newStmtID),
					zap.Uint16("num_params", numParams))
				return synthetic, true, nil, nil
			}
		}

		actualQuery := ""
		if qp, qok := req.Message.(*mysql.QueryPacket); qok {
			actualQuery = qp.Query
		} else if sp, spOk := req.Message.(*mysql.StmtPreparePacket); spOk {
			actualQuery = sp.Query
		}
		if debugOn && opts.missLog != nil {
			switch {
			case bestPartialMock != nil:
				*opts.missLog = mysqlMissDebugLog{
					set:          true,
					actualQuery:  actualQuery,
					closestMock:  bestPartialMock.Name,
					closestQuery: bestPartialQuery,
				}
			case actualQuery != "":
				*opts.missLog = mysqlMissDebugLog{
					set:         true,
					actualQuery: actualQuery,
				}
			}
		}

		if usedOutsideShapePass && outsideSnap != nil {
			if mysqlCandidates == 0 {
				if n := outsideSnap.commandPhaseMySQLCount(); n > 0 {
					mysqlCandidates = n
				}
			}
			if bestPartialMock == nil && nearestMock == nil {
				if nm, nq, np := outsideSnap.nearestRepresentative(liveStatement); nm != nil && np > 0 {
					nearestMock, nearestQuery, nearestPrefix = nm, nq, np
				}
			}
		} else if usedSessionShapePass && sessionShapeSnap != nil {
			if mysqlCandidates == 0 {
				if n := sessionShapeSnap.commandPhaseMySQLCount(); n > 0 {
					mysqlCandidates = n
				}
			}
			if bestPartialMock == nil && nearestMock == nil {
				if nm, nq, np := sessionShapeSnap.nearestRepresentative(liveStatement); nm != nil && np > 0 {
					nearestMock, nearestQuery, nearestPrefix = nm, nq, np
				}
			}
		}
		bestPartialMockName := ""
		if bestPartialMock != nil {
			bestPartialMockName = bestPartialMock.Name
		}
		if bestPartialMockName == "" {
			bestPartialMockName = gate.closestMock
		}
		// Last resort: no candidate scored and strict rejected nothing, but the
		// pool is not necessarily empty. Name the nearest recorded statement so
		// the report reads "this query drifted from <that one>" instead of
		// claiming the mock was never recorded.
		closestQuery := bestPartialQuery
		if bestPartialMockName == "" && nearestMock != nil {
			bestPartialMockName, closestQuery = nearestMock.Name, nearestQuery
		}
		phase := models.MatchPhaseExhausted
		switch {
		case mysqlCandidates == 0:
			if integrations.WindowKindActive(mockDb, models.MySQL) && integrations.WindowTotalByKind(mockDb, models.MySQL) > 0 {
				phase = models.MatchPhaseExhausted
			} else {
				phase = models.MatchPhaseNoMocks
			}
		case gate.rejected > 0:
			phase = models.MatchPhaseStrict
		}
		// The report shows the live command by the pool's places, as the logs
		// do, and those of the recordings it names: a value any recording
		// of the pool redacted is redacted, whichever recording the report
		// names, the nearest one that redacted nothing included.
		closest := bestPartialMock
		if closest == nil && gate.closestMock == "" {
			closest = nearestMock
		}
		places := logged.places().or(placesOf(closest)).or(gate.closestPlaces)
		var unknown *mockMiss
		if len(lost) > 0 {
			// The test's own mock may be one whose statement is lost: say so,
			// and, when nothing else explains the miss, what to do about it.
			// The report names those recordings too: their places are its.
			unknown = unknownStatementsMiss(lost, nil, mysqlCandidates)
			places = places.or(unknown.places)
		}
		miss := &mockMiss{
			closestQuery:   closestQuery,
			closestMock:    bestPartialMockName,
			fieldDiffs:     gate.reportDiffs(places),
			strictRejected: gate.rejected,
			candidateCount: mysqlCandidates,
			matchPhase:     phase,
			places:         places,
		}
		if unknown != nil {
			miss.why = unknown.why
			if miss.strictRejected == 0 {
				miss.nextSteps = unknown.nextSteps
			}
		}
		authMock, authField, authRec, authLive, authQuery := skippedOwnAuthMock, skippedOwnAuthField, skippedOwnAuthRec, skippedOwnAuthLive, skippedOwnAuthQuery
		if authMock == nil {
			authMock, authField, authRec, authLive, authQuery = skippedOtherAuthMock, skippedOtherAuthField, skippedOtherAuthRec, skippedOtherAuthLive, skippedOtherAuthQuery
		}
		if authMock != nil && (skippedOwnAuthMock != nil || mysqlCandidates == 0 || miss.strictRejected == 0) {
			miss.ownAuthRefused = skippedOwnAuthMock != nil
			if skippedOwnAuthMock != nil {
				miss.ownAuthRefusedField = skippedOwnAuthField
			}
			if miss.matchPhase == models.MatchPhaseNoMocks {
				miss.matchPhase = models.MatchPhaseExhausted
			}
			if miss.candidateCount == 0 {
				miss.candidateCount = 1
			}
			if miss.closestMock == "" || skippedOwnAuthMock != nil {
				miss.closestMock = authMock.Name
			}
			if miss.closestQuery == "" && authQuery != "" {
				miss.closestQuery = authQuery
			}
			otherWhy := fmt.Sprintf("%s mismatch: recorded %q, live %q (recording %s)", authField, authRec, authLive, authMock.Name)
			if miss.why != "" {
				miss.why = otherWhy + "\n" + miss.why
			} else {
				miss.why = otherWhy
			}
			if miss.nextSteps == "" || skippedOwnAuthMock != nil {
				miss.nextSteps = fmt.Sprintf("%s mismatch (recorded %q, live %q): recording %s belongs to another recorded %s.", authField, authRec, authLive, authMock.Name, authField)
			}
		}
		if miss.nextSteps == "" && gate.exactRejected > 0 {
			miss.nextSteps = formatExactDriftNextSteps(req.Header.Type == sCOM_QUERY, noiseEngine.DetectionEnabled(), miss.fieldDiffs)
		}
		winAnn := integrations.WindowMissAnnotation(mockDb, models.MySQL)
		if winAnn != "" {
			if miss.why != "" {
				miss.why += "\n" + winAnn
			} else {
				miss.why = winAnn
			}
		}
		integrations.RecordCallOutcome(mockDb, integrations.CallOutcomeEvent{
			Kind:                models.MySQL,
			Matched:             false,
			ClosestMock:         bestPartialMockName,
			ClosestResidentOnly: winAnn != "",
		})
		return nil, false, miss, nil
	}

	// Schema-noise detection: diff the winning mock's recorded request body
	// against the live one and learn any NEW drifted field paths (beyond
	// user-configured noise and anything already learned) as req_body_noise.
	// A mock served via the lenient score/FIFO fallbacks is exactly a mock
	// whose request drifted — this is where that drift gets named. Detect
	// no-ops when detection is disabled or the winner has no diffable body
	// (utility commands). The learn is carried out on fresh copies inside
	// updateMock, never on the shared pooled mock.
	var detectedNoise map[string][]string
	if len(autoLearnedDrift) > 0 && !skipAutoLearnNoise {
		detectedNoise = autoLearnedDrift
	} else if !mysqlExactMatching(mockDb) && !skipAutoLearnNoise && noiseEngine.DetectionEnabled() && gate.hasLiveBody() && !integrations.LearnEnded(mockDb) {
		if body, ok := gate.bodyFor(matchedMock); ok && len(body) <= defaultAutoLearnMaxRequestBodyBytes {
			// The recording as strict compares it (strictGate.recordedBody),
			// so what is learned is what a strict replay then excuses.
			recorded, recordedOK := gate.recordedBody(matchedMock)
			if recordedOK && len(recorded) <= defaultAutoLearnMaxRequestBodyBytes {
				execNoise := executeBodyNoise(userBodyNoise, matchedMock, &req.PacketBundle)
				detectedNoise, _ = noiseEngine.DetectRecorded(matchedMock, recorded, recordedOK, body, execNoise)
				for p := range detectedNoise {
					if autoLearnPathHasRegexGuard(execNoise, p) || autoLearnPathHasRegexGuard(matchedMock.Spec.ReqBodyNoise, p) ||
						autoLearnDetectedPathHoldsIdentityJSON(gate, matchedMock, p) {
						delete(detectedNoise, p)
					}
				}
			}
		}
		if len(detectedNoise) > 0 {
			paths := make([]string, 0, len(detectedNoise))
			for p := range detectedNoise {
				paths = append(paths, p)
			}
			logger.Debug("schema-noise detection: learned request-body drift on matched mock",
				zap.String("mock", matchedMock.Name),
				zap.String("request_type", req.Header.Type),
				zap.Strings("fields", paths))
		}
	}

	// Update the mock in the database BEFORE modifying the response.
	// A reclaimed mock was already consumed by its earlier overlapping window
	// and CommitWindowReclaim just consumed its unconsumed replacement.
	// Two ledgers for changed calls outside every test: a changed call outside
	// a test only records itself in Ledger 2 (outsideChangedUsed) and does NOT
	// consume/delete the recording from mockDb, so the equal recorded call and
	// any test owning the recording still see it free.
	outsideChangedMatch := mysqlExactMatching(mockDb) && opts.probed == nil && matchedMock != nil &&
		(outsideWriteClaimed || outsideFilterReadPicked ||
			(outside && ((req.Header.Type == sCOM_STMT_PREP && outsideChangedPicked) ||
				((req.Header.Type == sCOM_QUERY || req.Header.Type == sCOM_STMT_EXEC) &&
					(opts.outsideSecondLook || outsideChangedPicked ||
						(req.Header.Type == sCOM_QUERY && !queryMatched) ||
						(req.Header.Type == sCOM_STMT_EXEC && !stmtMatched && matchedMock != defExecMock && matchedMock != defExecMockTest) ||
						mysqlOutsideAuthDiffers(mockDb, matchedMock, decodeCtx))))))
	foreignUserShadowMatch := mysqlExactMatching(mockDb) && !outside && opts.probed == nil && matchedMock != nil && testsOwn(matchedMock) &&
		(req.Header.Type == sCOM_QUERY || req.Header.Type == sCOM_STMT_EXEC) &&
		mysqlForeignUserShadowLedgerApplies(mockDb, matchedMock, decodeCtx)
	if !reclaimed && autoLearnAlreadyConsumed && matchedMock != nil {
		// LearnServe already invoked adapter.Consume(original, finished, learned)
		// atomically before returning LearnServeServe: do NOT consume again.
		if autoLearnEmitNotice != nil {
			autoLearnEmitNotice(logger)
		}
		if opts.probed == nil {
			servedSQL := liveStatement
			if req.Header.Type == sCOM_STMT_EXEC {
				servedSQL = liveStmtQuery
			}
			isServedWrite := servedSQL != "" && !sqlIsReadOnly(servedSQL)
			markMySQLMockServedInReplay(mockDb, matchedMock, isServedWrite, outside || !testsOwn(matchedMock), outside)
			if !isMockReplay && matchedMock.Name != "" {
				_ = integrations.RecordColdCacheRead(mockDb, models.MySQL, "", "", matchedMock.Name)
			}
		}
	} else if !reclaimed && outsideChangedMatch {
		if ctx != nil && ctx.Err() != nil {
			if outsideWriteClaimed && matchedMock != nil {
				unclaimMySQLOutsideChangedMock(mockDb, matchedMock.Name)
			}
			return nil, false, nil, ctx.Err()
		}
		if req.Header.Type != sCOM_STMT_PREP && !outsideWriteClaimed && !outsideFilterReadPicked {
			markMySQLOutsideChangedUsed(mockDb, matchedMock.Name)
		}
		if !isMockReplay && matchedMock != nil && matchedMock.Name != "" {
			if len(detectedNoise) > 0 {
				if dbUsed := integrations.ServingIn(ctx, mockDb); dbUsed != nil {
					_ = dbUsed.MarkMockAsUsed(*mocknoise.CloneWithLearnedNoise(matchedMock, detectedNoise))
				}
				if autoLearnEmitNotice != nil {
					autoLearnEmitNotice(logger)
				}
			} else if !mysqlCommandIsWrite(req, decodeCtx) && !outsideWriteClaimed && !mysqlOutsideAuthDiffers(mockDb, matchedMock, decodeCtx) {
				if len(mysqlWinKeys) > 0 {
					admitCopy := *matchedMock
					_ = integrations.AdmitWindowMock(mockDb, &admitCopy)
				}
				if dbUsed := integrations.ServingIn(ctx, mockDb); dbUsed != nil {
					_ = dbUsed.MarkMockAsUsed(*matchedMock)
				}
			}
			// Always record in the non-mutating prune keep-set (ColdCacheServed)
			// so Ledger-2 writes and renamed-auth serves are never deleted by
			// --remove-unused-mocks while preserving Ledger-1 exact/gap isolation.
			_ = integrations.RecordColdCacheRead(mockDb, models.MySQL, "", "", matchedMock.Name)
		}
	} else if !reclaimed && foreignUserShadowMatch {
		if ctx != nil && ctx.Err() != nil {
			return nil, false, nil, ctx.Err()
		}
		_, liveUser := mysqlLiveDBAndUser(decodeCtx)
		markMySQLForeignUserServed(mockDb, liveUser, matchedMock.Name)
		if maskedOwnFallbackNotice != nil {
			integrations.RecordUncertainAnswer(mockDb, *maskedOwnFallbackNotice)
		}
		if !isMockReplay && matchedMock != nil && matchedMock.Name != "" {
			_ = integrations.RecordColdCacheRead(mockDb, models.MySQL, "", "", matchedMock.Name)
		}
	} else if !reclaimed && autoLearnBorrowedRead && matchedMock != nil {
		// Step (b) borrowed exact read from another test: never consume the
		// owning test's mock; keep it in the prune keep-set only.
		if !isMockReplay && matchedMock.Name != "" {
			_ = integrations.RecordColdCacheRead(mockDb, models.MySQL, "", "", matchedMock.Name)
		}
	} else if !reclaimed && exactReadRepeat && isReadCmd && matchedMock != nil &&
		mysqlOutsideMockRepeatableReadKnown(mockDb, req, decodeCtx, matchedMock, false) {
		if !isMockReplay && matchedMock.Name != "" {
			_ = integrations.RecordColdCacheRead(mockDb, models.MySQL, "", "", matchedMock.Name)
		}
	} else if !reclaimed && outside && mysqlExactMatching(mockDb) && !isMockReplay && opts.probed == nil &&
		matchedMock != nil && !outsideWriteClaimed &&
		(req.Header.Type == sCOM_QUERY || req.Header.Type == sCOM_STMT_EXEC) &&
		mysqlCommandIsWrite(req, decodeCtx) &&
		hasCurPause && curPauseSched != nil &&
		mysqlRespIsBareOKReceipt(matchedResp) &&
		func() bool {
			if matchedMock.Name != "" && isMySQLOutsideMockUsed(mockDb, matchedMock.Name) {
				return true
			}
			rp, okRP := integrations.RecordingPauseIndex(curPauseSched, matchedMock)
			return okRP && rp != curPauseIdx
		}() {
		// A byte-equal write with a bare receipt recorded in another pause is
		// confirmed without consuming that pause's recording. When AffectedRows
		// counts differ across matching recordings (e.g. a batch cleanup loop
		// returning 1000, 1000, 0), serve the present pause's last receipt if
		// its own recordings are spent, or the borrowed pause's last receipt
		// (leaving that pause's recordings unspent).
		if resolvedResp, ok := resolveMySQLWholeSetExactBareReceiptWrite(ctx, logger, req, mockDb, decodeCtx, true, matchedMock, opts.restaged); ok && resolvedResp != nil {
			matchedResp = resolvedResp
		} else if matchedMock.Name != "" {
			_ = integrations.RecordColdCacheRead(mockDb, models.MySQL, "", "", matchedMock.Name)
		}
	} else if !reclaimed {
		if ctx != nil && ctx.Err() != nil {
			if outsideWriteClaimed && matchedMock != nil {
				unclaimMySQLOutsideChangedMock(mockDb, matchedMock.Name)
			}
			return nil, false, nil, ctx.Err()
		}
		if len(mysqlWinKeys) > 0 && matchedMock != nil {
			admitCopy := *matchedMock
			_ = integrations.AdmitWindowMock(mockDb, &admitCopy)
		}
		var oc *mysqlOutsideCache
		if useOutsidePool {
			oc = outsideCache
		}
		var liveGuard func(bool)
		liveConsumed := false
		if opts.probed == nil && exactServing && !outside && matchedMock != nil && testsOwn(matchedMock) && matchedResp != nil {
			if integrations.RefusesAnswer(mockDb, matchedMock) {
				if outsideWriteClaimed {
					unclaimMySQLOutsideChangedMock(mockDb, matchedMock.Name)
				}
				return nil, false, nil, &refusedConsume{mock: matchedMock}
			}
			liveGuard = beginMySQLLiveConsume(mockDb, req, decodeCtx, matchedMock, matchedResp)
			defer func() {
				if liveGuard != nil {
					liveGuard(liveConsumed)
				}
			}()
		}
		if okk := updateMockWithOutside(ctx, logger, matchedMock, mockDb, detectedNoise, oc, isAhead(matchedMock)); !okk {
			if outsideWriteClaimed && matchedMock != nil {
				unclaimMySQLOutsideChangedMock(mockDb, matchedMock.Name)
			}
			if liveGuard != nil {
				liveGuard(false)
				liveGuard = nil
			}
			logger.Debug("failed to update the matched mock")
			return nil, false, nil, &refusedConsume{mock: matchedMock}
		}
		if liveGuard != nil {
			liveConsumed = true
			liveGuard(true)
			liveGuard = nil
		}
		if autoLearnEmitNotice != nil {
			autoLearnEmitNotice(logger)
		}
		giantExactCommitted = true
		if maskedOwnFallbackNotice != nil {
			integrations.RecordUncertainAnswer(mockDb, *maskedOwnFallbackNotice)
		}
		if exactReadClaimedMock != nil && matchedMock == exactReadClaimedMock {
			exactReadCommitted = true
		}
		if opts.probed == nil && exactServing && sameStatementOnly && matchedMock != nil && testsOwn(matchedMock) {
			markMySQLOwnTestIndexConsumed(mockDb, matchedMock.Name)
		}
		if opts.probed == nil && matchedMock != nil {
			servedSQL := liveStatement
			if req.Header.Type == sCOM_STMT_EXEC {
				servedSQL = liveStmtQuery
			}
			isServedWrite := servedSQL != "" && !sqlIsReadOnly(servedSQL)
			markMySQLMockServedInReplay(mockDb, matchedMock, isServedWrite, outside || !testsOwn(matchedMock), outside)
			if !outside && !testsOwn(matchedMock) && isServedWrite {
				if _, pureOK := mysqlPureOKReceipt(matchedMock); !pureOK {
					markMySQLOutsideChangedUsed(mockDb, matchedMock.Name)
				}
			}
			markMySQLMockServedByCtx(mockDb, matchedMock.Name, decodeCtx)
			if exactServing && !outside && testsOwn(matchedMock) {
				noteMySQLOwnWriteServedWords(mockDb, req, servedSQL, liveStatementParams, matchedMock)
				if decodeCtx != nil && !decodeCtx.InTx && txControlOf(req) == txNone && mysqlCommandIsWrite(req, decodeCtx) {
					if st, known := answeredStatus(matchedMock); known && st != 0 && st&serverStatusInTrans != 0 {
						if markMySQLDynamicNoticeOnce(logger, mockDb, "nontx_served_intx_own:"+sqlLogShape(servedSQL)) && logger != nil {
							logger.Info("mysql replay notice: non-transactional live write served with in-transaction own recording",
								zap.String("mock", matchedMock.Name),
								zap.String("statement", sqlLogShape(servedSQL)))
						}
					}
				}
			}
		}
		if opts.probed == nil && exactServing && sameStatementOnly && !opts.fullScan && !opts.wholeWalk && !opts.exactOnly &&
			(noiseEngine == nil || !noiseEngine.DetectionEnabled()) && len(userBodyNoise) == 0 && decodeCtx != nil &&
			matchedMock != nil && !testsOwn(matchedMock) &&
			(matchedMock.TestModeInfo.Lifetime == models.LifetimeConnection || matchedMock.TestModeInfo.Lifetime == models.LifetimeSession) &&
			!mysqlMockHasRequestMaskOrNoise(matchedMock) {
			liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
			if req.Header.Type == sCOM_STMT_PREP && queryMatched && !readsQueryAttributes(liveStatement) && matchedResp != nil {
				if sp, ok := req.Message.(*mysql.StmtPreparePacket); ok && sp != nil && sp.Query != "" {
					if _, okResp := matchedResp.Message.(*mysql.StmtPrepareOkPacket); okResp {
						storeMySQLPrepCache(mockDb, liveDB, liveUser, sp.Query, matchedMock, matchedResp)
					}
				}
			} else if req.Header.Type == sCOM_STMT_CLOSE && closeExactMatch {
				if ac, ok := req.Message.(*mysql.StmtClosePacket); ok && ac != nil && decodeCtx.StmtIDToQuery != nil {
					if cq := strings.TrimSpace(decodeCtx.StmtIDToQuery[ac.StatementID]); cq != "" {
						storeMySQLCloseCache(mockDb, liveDB, liveUser, cq, matchedMock)
					}
				}
			}
		}
		if opts.probed == nil && sameStatementOnly && mysqlMockAllRecordedParamsNull(matchedMock) {
			noticeMySQLAllNullParamsOnce(logger, mockDb, sqlLogShape(liveStmtQuery))
		}
		matchedViaMask := (req.Header.Type == sCOM_QUERY && !queryMatched && matchedQueryUsedMask) ||
			(req.Header.Type == sCOM_STMT_EXEC && !stmtMatched && matchedExecUsedMask)
		if opts.probed == nil && exactServing && sameStatementOnly && !opts.fullScan && !opts.wholeWalk && !opts.exactOnly &&
			(req.Header.Type == sCOM_QUERY || req.Header.Type == sCOM_STMT_EXEC) &&
			matchedMock != nil && testsOwn(matchedMock) && !hasMySQLOwnTestIndex(mockDb) &&
			(matchedViaMask || len(queryLiteralCands) > 0 || (!queryMatched && !stmtMatched) || mysqlCandidates >= mysqlOwnTestIndexMinMocks ||
				(pass1UsedExactOwnOnly && (!pass1OwnMatchedFirst || (decodeCtx != nil && (decodeCtx.Database != "" || decodeCtx.Username != ""))) && ownExactIndex.totalOwn(mockDb) >= mysqlOwnTestIndexMinMocks)) {
			warmMySQLOwnTestIndex(mockDb)
		}
		if matchedViaMask && matchedMock != nil && opts.probed == nil {
			noteMySQLMaskedServe(logger, mockDb, matchedMock.Name)
		}
		if !exactServing && windowActive && windowReclaim != nil && opts.probed == nil && isConsumablePerTestMock(matchedMock) && pointOwnerRank(matchedMock) != 0 {
			var alts []*models.Mock
			addAlt := func(alt *models.Mock) {
				if alt != nil && alt != matchedMock && alt.Name != matchedMock.Name && sameRecordedResponse(matchedMock, alt) {
					alts = append(alts, alt)
				}
			}
			switch {
			case queryMatched || stmtMatched:
				for _, alt := range exactWindowMatches {
					addAlt(alt)
				}
				// Also link already-consumed reclaimable exact matches inside
				// this window so multi-hop augmenting paths remain connected.
				for idx, cand := range windowReclaim.ReclaimableInWindow(winStart, winEnd) {
					if idx&0x3ff == 0 && ctx != nil && ctx.Err() != nil {
						break
					}
					if cand == nil || cand == matchedMock || cand.Name == matchedMock.Name || cand.Kind != models.MySQL || !sameRecordedResponse(matchedMock, cand) {
						continue
					}
					if req.Header.Type == sCOM_QUERY {
						for _, mr := range cand.Spec.MySQLRequests {
							if ok, _, _ := matchQueryLive(logger, mr.PacketBundle, req.PacketBundle, &live, queryPacketText); ok {
								if !gate.allows(cand) || (sameStatementOnly && liveReadsAttributes && !gate.allowsLiterals(cand)) {
									continue
								}
								alts = append(alts, cand)
								break
							}
						}
					} else if req.Header.Type == sCOM_STMT_EXEC {
						for _, mr := range cand.Spec.MySQLRequests {
							expMsg, eOk := mr.Message.(*mysql.StmtExecutePacket)
							if !eOk || expMsg == nil {
								continue
							}
							expectedQuery, err := statementQuery(&mr.PacketBundle, cand.Spec.Metadata["connID"], expMsg.StatementID)
							if err != nil || expectedQuery == "" {
								continue
							}
							if ok, _, _ := matchStmtExecuteLive(logger, mr.PacketBundle, req.PacketBundle, expectedQuery, liveExec, liveStatementParams, cand.Name, mysqlRequestNoiseChecker(cand)); ok {
								gate.recordedQuery(cand, expectedQuery)
								if !gate.allows(cand) {
									continue
								}
								alts = append(alts, cand)
								break
							}
						}
					}
				}
			case req.Header.Type == sCOM_QUERY && !queryMatched && live.isDML:
				for _, alt := range dmlWindowMatches {
					addAlt(alt)
				}
				wantMask := live.maskedLiterals()
				for idx, cand := range windowReclaim.ReclaimableInWindow(winStart, winEnd) {
					if idx&0x3ff == 0 && ctx != nil && ctx.Err() != nil {
						break
					}
					if cand == nil || cand == matchedMock || cand.Name == matchedMock.Name || cand.Kind != models.MySQL || !sameRecordedResponse(matchedMock, cand) {
						continue
					}
					if sqlText := queryMockSQL(cand); sqlText != "" && isDMLIdentity(sqlText) && maskedLiteralsEqual(sqlText, wantMask) {
						if !gate.allows(cand) || (sameStatementOnly && !gate.allowsLiterals(cand)) {
							continue
						}
						alts = append(alts, cand)
					}
				}
			}
			if len(alts) > 0 {
				windowReclaim.RecordWindowAlternatives(matchedMock, winStart, winEnd, alts)
			}
		}
	}
	if !reclaimed && matchedMock != nil && opts.probed == nil {
		if outside {
			outsideMatchedViaMask := (req.Header.Type == sCOM_QUERY && !queryMatched && matchedQueryUsedMask) ||
				(req.Header.Type == sCOM_STMT_EXEC && !stmtMatched && matchedExecUsedMask)
			outsideExactMatch := !opts.outsideSecondLook
			if outsideExactMatch {
				switch req.Header.Type {
				case sCOM_QUERY, sCOM_STMT_PREP:
					outsideExactMatch = queryMatched || outsideMatchedViaMask
				case sCOM_STMT_EXEC:
					outsideExactMatch = stmtMatched || outsideMatchedViaMask || (matchedMock == defExecMock || matchedMock == defExecMockTest)
				case sCOM_STMT_CLOSE:
					outsideExactMatch = closeExactMatch
				case sCOM_INIT_DB:
					outsideExactMatch = initDbExactMatch
				}
			}
			if !outsideMatchedViaMask && !outsideExactMatch {
				noteMySQLOutsideServe(logger, mockDb, matchedMock.Name)
			}
		} else if outsideFilterReadPicked {
			if markMySQLDynamicNoticeOnce(logger, mockDb, "intest_filter_read:"+matchedMock.Name) && logger != nil {
				logger.Info("mysql replay notice: in-test inequality-filter read served from outside recording",
					zap.String("mock", matchedMock.Name))
			}
		} else if outsideWriteClaimed {
			servedSQL := liveStatement
			servedParams := -1
			if req.Header.Type == sCOM_STMT_EXEC {
				servedSQL = liveStmtQuery
				servedParams = liveStatementParams
			}
			liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
			noticeKey := req.Header.Type + ":" + sqlLogShape(servedSQL) + ":" + strconv.Itoa(servedParams) + ":" + liveDB + ":" + liveUser
			field := mysqlFirstDifferingFieldForBgNotice(req, servedSQL, servedParams, matchedMock)
			noticeMySQLBgWriteShapeOnce(logger, mockDb, noticeKey, field, sqlLogShape(servedSQL))
		}
	}

	if matchedMock != nil && req.Header.Type == sCOM_INIT_DB && !initDbExactMatch && opts.probed == nil {
		if initDbTableMem != nil && initDbRecSchema != "" && initDbLiveSchema != "" {
			initDbTableMem.Record(initDbRecSchema, initDbLiveSchema)
		}
		if initDbRecSchema != "" && initDbLiveSchema != "" && !mysqlSetHasRecordedDB(mockDb, initDbLiveSchema) {
			noticeMySQLAuthRenameOnce(logger, mockDb, "database", strings.ToLower(strings.TrimSpace(initDbRecSchema)), strings.ToLower(strings.TrimSpace(initDbLiveSchema)))
		}
		if initDbUnclearReason != "" {
			noticeMySQLUnclearOnce(logger, mockDb, matchedMock.Name, "body.schema", initDbUnclearReason, "COM_INIT_DB")
		}
	}
	if matchedMock != nil && !sameStatementOnly && opts.probed == nil {
		mysqlNoticeIfRenamedServed(logger, mockDb, matchedMock, decodeCtx)
	}
	if matchedMock != nil && len(matchedMock.Noise) > 0 && opts.probed == nil {
		recordMySQLMaskedPairs(mockDb, req, matchedMock, liveExec, liveStatementParams, statementQuery)
	}
	if matchedMock != nil && sameStatementOnly && decodeCtx != nil && opts.probed == nil {
		liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
		var qShape string
		shapeOnce := func() string {
			if qShape != "" {
				return qShape
			}
			switch req.Header.Type {
			case sCOM_QUERY:
				if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
					qShape = sqlLogShape(qp.Query)
				}
			case sCOM_STMT_EXEC:
				qShape = sqlLogShape(liveStmtQuery)
			default:
				qShape = req.Header.Type
			}
			return qShape
		}
		if liveDB != "" && !strings.EqualFold(strings.TrimSpace(matchedMock.Spec.Metadata["databaseUnknown"]), "true") {
			if recDB := strings.TrimSpace(matchedMock.Spec.Metadata["database"]); recDB != "" && !strings.EqualFold(recDB, liveDB) {
				noticeMySQLSchemaDiffOnce(logger, mockDb, recDB, decodeCtx.Database, shapeOnce())
			}
		}
		if liveUser != "" {
			if _, recUser := mysqlRecordedDBAndUserWithConn(mockDb, matchedMock, true); recUser != "" && recUser != liveUser {
				noticeMySQLUserDiffOnce(logger, mockDb, recUser, liveUser, shapeOnce())
			}
		}
	}

	if tally, ok := mockDb.(integrations.OwnershipTally); ok && windowActive && !exactServing && opts.probed == nil {
		tallyOwnership(tally, matchedMock, pointOwnerRank(matchedMock), firstExact, firstDeferred,
			req.Header.Type == sCOM_QUERY && !queryMatched && !reclaimed && maxMatchedCount > 0 && maxMatchedCount < scoreTop)
	}

	// Create a copy of the response to avoid modifying the original mock
	responseCopy := &mysql.Response{
		PacketBundle: matchedResp.PacketBundle,
		Payload:      matchedResp.Payload,
	}

	// Persist prepared-statement metadata
	if req.Header.Type == sCOM_STMT_PREP {
		responseCopy = bindPreparedStmtResponse(logger, debugOn, req, responseCopy, decodeCtx)
	}

	// Say what the serve gave the application: the command as it sent it,
	// and the answer the command phase writes for it (none to a command the
	// server does not answer: query.go). Without it a later call of the set
	// reads matchedMock as a serve no adapter stated, and refuses every
	// changed value that may stand there.
	written := &responseCopy.PacketBundle
	if wire.IsNoResponseCommand(req.Header.Type) {
		written = nil
	}
	stateServed(ctx, matchedMock, &req.PacketBundle, written)
	if opts.served != nil {
		*opts.served = servedRecording{mock: matchedMock, own: testsOwn(matchedMock), window: winStart}
	}
	integrations.RecordCallOutcome(mockDb, integrations.CallOutcomeEvent{
		Kind:     models.MySQL,
		Matched:  true,
		MockName: matchedMock.Name,
	})

	if debugOn {
		logger.Debug("matched command with the mock", zap.String("mock", matchedMock.Name))
	}
	return responseCopy, true, nil, nil
}

// func matchClosePacket(_ context.Context, _ *zap.Logger, expected, actual mysql.PacketBundle) int {
// 	matchCount := 0
// 	// Match the type and return zero if the types are not equal
// 	if expected.Header.Type != actual.Header.Type {
// 		return 0
// 	}
// 	// Match the header
// 	ok := matchHeader(*expected.Header.Header, *actual.Header.Header)
// 	if ok {
// 		matchCount += 2
// 	}
// 	expectedMessage, _ := expected.Message.(*mysql.StmtClosePacket)
// 	actualMessage, _ := actual.Message.(*mysql.StmtClosePacket)
// 	// Match the statementID
// 	if expectedMessage.StatementID == actualMessage.StatementID {
// 		matchCount++
// 	}
// 	return matchCount
// }

func getQueryStructure(sql string) (string, error) {

	opts := sqlparser.Options{}
	parser, err := sqlparser.New(opts)
	if err != nil {
		return "", fmt.Errorf("failed to create MYSQL query parser: %w", err)
	}

	stmt, err := parser.Parse(sql)
	if err != nil {
		return "", fmt.Errorf("failed to parse SQL: %w", err)
	}

	var structureParts []string
	// Walk the AST and collect the Go type of each grammatical node.
	err = sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
		structureParts = append(structureParts, reflect.TypeOf(node).String())
		return true, nil
	}, stmt)

	if err != nil {
		return "", fmt.Errorf("failed to walk the AST: %w", err)
	}

	return strings.Join(structureParts, "->"), nil
}

// Scores returned by matchQueryLive. Anything above zero makes the candidate
// servable in matchCommand, so only evidence that the two texts are the SAME
// STATEMENT may score.
const (
	// scoreQueryExact — the executable statements are identical. Returned with
	// ok=true, which makes the caller take the definitive path and ignore the
	// score entirely, so the value is informational only.
	scoreQueryExact = 2
	// scoreQueryLiteralDrift — same statement, drifted inline literal values.
	// Last resort, never definitive, and deliberately below scoreQueryStructure
	// so DML selection is unchanged.
	scoreQueryLiteralDrift = 3
	// scoreQueryStructure — both DML with an identical parse-tree shape.
	// Pre-existing tier, never definitive.
	scoreQueryStructure = 6
)

// liveQuery is what matchQueryLive derives from the LIVE statement. It is the
// same for every candidate one command is compared with, so matchCommand keeps
// one per command and fills it on the first comparison; the comparison used to
// derive it again for every candidate in the pool: the comment strip, the
// placeholder count, the system-variable parse, the DML check, the literal mask
// and the parse-tree signature, each a pass over the whole statement. For a
// large statement (an INSERT inlining a 1 MiB value) those passes were most of
// the cost of the scan.
type liveQuery struct {
	ready            bool
	noLengthTieBreak bool
	identity         string
	placeholders     int
	varName          string
	isVarRead        bool
	isDML            bool

	maskedReady bool
	masked      string

	sigReady bool
	sig      string
	sigErr   error
}

func (lq *liveQuery) fill(query string) {
	if lq.identity == "" {
		lq.identity = sqlStatementIdentity(query)
	}
	lq.placeholders = strings.Count(lq.identity, "?")
	lq.varName, lq.isVarRead = parseSingleSystemVarRead(lq.identity)
	lq.isDML = sqlparser.IsDML(lq.identity)
	lq.ready = true
}

func (lq *liveQuery) maskedLiterals() string {
	if !lq.maskedReady {
		lq.masked = maskSQLLiterals(lq.identity)
		lq.maskedReady = true
	}
	return lq.masked
}

func (lq *liveQuery) structure() (string, error) {
	if !lq.sigReady {
		lq.sig, lq.sigErr = getQueryStructureCached(lq.identity)
		lq.sigReady = true
	}
	return lq.sig, lq.sigErr
}

// matchQueryLive compares a recorded COM_QUERY or COM_STMT_PREPARE with the live
// one: (exact, score, the recorded statement's identity). The live statement's
// facts are kept in live, so a caller comparing one live statement with many
// candidates derives them once. The identity is empty only when the packet
// types differ, which returns before it is derived.
func matchQueryLive(log *zap.Logger, expected, actual mysql.PacketBundle, live *liveQuery, getQuery func(packet mysql.PacketBundle) string) (bool, int, string) {
	// Match the type and return zero if the types are not equal
	if expected.Header.Type != actual.Header.Type {
		return false, 0, ""
	}

	// Identity is the EXECUTABLE statement, not the bytes on the wire. An
	// observability prologue (Datadog DBM / sqlcommenter) is re-minted per
	// request with a fresh traceparent and names the endpoint that served the
	// call, so raw text is never twice equal for the same statement and its
	// length is not stable either. See stripInertSQLComments.
	if !live.ready {
		live.fill(getQuery(actual))
	}
	expectedQuery := sqlStatementIdentity(getQuery(expected))
	actualQuery := live.identity

	// Count placeholders in both queries - this is crucial for PREPARE statements
	// to ensure we match mocks with the same number of parameters
	expectedPlaceholders := strings.Count(expectedQuery, "?")
	actualPlaceholders := live.placeholders
	if expectedPlaceholders != actualPlaceholders {
		// log.Debug("placeholder count mismatch",
		// 	zap.String("expected_query", sqlLogShape(expectedQuery)),
		// 	zap.String("actual_query", actualQuery),
		// 	zap.Int("expected_placeholders", expectedPlaceholders),
		// 	zap.Int("actual_placeholders", actualPlaceholders))
		return false, 0, expectedQuery
	}

	// Exact match on the statement — deliberately NOT gated on equal
	// PayloadLength. The wire length includes the prologue, so gating on it
	// rejects the very statements this comparison exists to match.
	if expectedQuery == actualQuery {
		if ce := log.Check(zap.DebugLevel, "Query Exact matched"); ce != nil {
			ce.Write(zap.String("expected query", sqlLogShape(expectedQuery)), zap.String("actual query", sqlLogShape(actualQuery)))
		}
		return true, scoreQueryExact, expectedQuery
	}

	// PayloadLength equality is NOT evidence of anything and must never score.
	// It used to award a point, which made it the only surviving signal for a
	// non-DML statement once a trace comment defeated the text comparison — so
	// the first recorded mock of the same byte length won, whatever SQL it held.
	// With a couple of hundred bytes of tracer comment in front of every
	// statement, unrelated queries collide on total length constantly: every
	// "SHOW FULL FIELDS FROM <table>" with an equal-length table name measures
	// the same. Serving one table's column metadata in answer to another's is
	// silent, and downstream it looks like an application bug (an ORM model
	// built with the wrong columns), not a mock mismatch.

	// A PURE single system-variable read (SELECT @@[session.]<var>, no columns
	// list / FROM / expression) is matched by EXACT text ONLY: it is semantically
	// identified by WHICH variable it reads, so a different @@var must never be
	// served as a length/structure "fallback". This is the exact defect behind
	// "Could not map transaction isolation '0'": SELECT @@session.transaction_
	// isolation (unrecorded, issued live by Connector/J) was cross-served the
	// recorded SELECT @@session.transaction_read_only mock's value "0" purely
	// because both are 38-byte non-DML SELECTs (matchCount==1 on equal
	// PayloadLength). Returning score 0 keeps this candidate out of the
	// score-based fallback; an un-matched read is resolved from the recorded
	// session probe in matchCommand. Scoped via parseSingleSystemVarRead (NOT a
	// bare "SELECT @@" prefix) so a real DML query that merely projects a
	// variable — e.g. "SELECT @@version, u.name FROM users u WHERE ..." — keeps
	// its normal DML fuzzy-matching.
	//
	// The cheap string inequality is checked FIRST so parseSingleSystemVarRead
	// is not even called on an equal-query candidate. On non-equal candidates
	// the parse early-exits after a couple of prefix comparisons for anything
	// that is not "SELECT @@...", so it is strictly cheaper than the
	// sqlparser.IsDML parse that already runs per candidate just below.
	//
	// The rejection is narrowed to a DIFFERENT variable rather than applied to any
	// textual difference. matchQueryLive is the SHARED MySQL replay path, used by proxy
	// (MITM) and DaemonSet recordings as well as the proxyless capture this change
	// targets, and rejecting on text alone is subtractive: a recorded read of the
	// SAME variable whose text differs only cosmetically (extra whitespace, a
	// `session.` qualifier on one side, a stripped comment) previously reached the
	// score-based fallback and matched. Hard-rejecting it would make replay depend
	// on buildSessionVarResponse succeeding, which itself bails out when the
	// connection did not negotiate CLIENT_DEPRECATE_EOF or when no recorded result
	// set carries that column — i.e. it could fail an existing recording that
	// passes today, in modes this change is not meant to touch.
	//
	// Comparing the parsed variable NAMES keeps the defect fixed (a different @@var
	// is still never cross-served) while leaving same-variable candidates eligible
	// for normal matching.
	if rejectsCrossVariableRead(expectedQuery, actualQuery, live.varName, live.isVarRead) {
		return false, 0, expectedQuery
	}

	// sqlparser.IsDML parses the statement, so it is the most expensive check in
	// this function and it is deterministic for a given query. On the per-command
	// O(pool) match path the old code parsed each side 3-4x per candidate; compute
	// each side ONCE and reuse. (Profiled: IsDML re-parsing is a measurable slice
	// of replay agent CPU when the candidate pool is large.)
	expectedIsDML := isDMLIdentity(expectedQuery)
	actualIsDML := live.isDML

	// check if any of them the query is dml and other is not, then there is no match.
	if expectedIsDML && !actualIsDML {
		if ce := log.Check(zap.DebugLevel, "expected query is dml but actual is not"); ce != nil {
			ce.Write(zap.String("expected query", sqlLogShape(expectedQuery)), zap.String("actual query", sqlLogShape(actualQuery)))
		}
		return false, 0, expectedQuery
	} else if !expectedIsDML && actualIsDML {
		if ce := log.Check(zap.DebugLevel, "actual query is dml but expected is not"); ce != nil {
			ce.Write(zap.String("expected query", sqlLogShape(expectedQuery)), zap.String("actual query", sqlLogShape(actualQuery)))
		}
		return false, 0, expectedQuery
	}

	if !(expectedIsDML && actualIsDML) {
		// Non-DML. sqlparser.IsDML covers only INSERT/UPDATE/DELETE, so this is
		// where every SELECT and SHOW lands, and the parse-tree tier below never
		// sees them. Last resort: the same statement with a drifted inline
		// literal — a client that interpolates a freshly generated id instead of
		// binding it re-issues exactly this shape on every run, and refusing it
		// tears the connection down.
		//
		// Not definitive: the recorded response belongs to a different row, so it
		// only scores, and only wins when nothing matched exactly.
		if !isSessionControlStatement(expectedQuery) && !isSessionControlStatement(actualQuery) &&
			maskedLiteralsEqual(expectedQuery, live.maskedLiterals()) {
			if ce := log.Check(zap.DebugLevel, "query matched with drifted inline literals"); ce != nil {
				ce.Write(zap.String("expected query", sqlLogShape(expectedQuery)), zap.String("actual query", sqlLogShape(actualQuery)))
			}
			if live.noLengthTieBreak {
				return false, scoreQueryLiteralDrift, expectedQuery
			}
			return false, scoreQueryLiteralDrift + equalPayloadLength(expected, actual), expectedQuery
		}
		if ce := log.Check(zap.DebugLevel, "No Query is dml"); ce != nil {
			ce.Write(zap.String("expected query", sqlLogShape(expectedQuery)), zap.String("actual query", sqlLogShape(actualQuery)))
		}
		return false, 0, expectedQuery
	}

	// Both are DML: fall back to comparing their parse-tree shape, unchanged
	// from before. This tier is identifier-blind and is deliberately left as it
	// was — it is not what this change is about, and it never returns a
	// definitive match.
	actualSignature, err := live.structure()
	if err != nil {
		if ce := log.Check(zap.DebugLevel, "failed to get actual query structure"); ce != nil {
			// The statement's shape, never the parser's error: it quotes
			// the statement, literals and all.
			ce.Write(zap.String("actual Query", sqlLogShape(actualQuery)))
		}
		return false, 0, expectedQuery
	}

	expectedSignature, err := getQueryStructureCached(expectedQuery)
	if err != nil {
		// The parser's error quotes the statement: its shape only.
		log.Debug("failed to get expected query structure",
			zap.String("expected Query", sqlLogShape(expectedQuery)))
		return false, 0, expectedQuery
	}

	if expectedSignature == actualSignature {
		log.Debug("query structure matched",
			zap.String("expected signature", expectedSignature),
			zap.String("actual signature", actualSignature))
		if live.noLengthTieBreak {
			return false, scoreQueryStructure, expectedQuery
		}
		return false, scoreQueryStructure + equalPayloadLength(expected, actual), expectedQuery
	}

	// DML whose only AST difference is a unary sign on an inline numeric literal
	// (e.g. VALUES (4123...) vs VALUES (-8123...)) still shares the exact masked
	// template and must reach strictGate / dynamicval instead of dropping to 0.
	if maskedLiteralsEqual(expectedQuery, live.maskedLiterals()) {
		if live.noLengthTieBreak {
			return false, scoreQueryLiteralDrift, expectedQuery
		}
		return false, scoreQueryLiteralDrift + equalPayloadLength(expected, actual), expectedQuery
	}

	return false, 0, expectedQuery
}

func queryPacketText(packet mysql.PacketBundle) string {
	msg, _ := packet.Message.(*mysql.QueryPacket)
	return msg.Query
}

func preparePacketText(packet mysql.PacketBundle) string {
	msg, _ := packet.Message.(*mysql.StmtPreparePacket)
	return msg.Query
}

// maskedAttributeValue stands for a query attribute's value (a parameter
// sent with a name; a statement's own are sent unnamed) in the mismatch
// summary (formatExecParams) and a strict miss's field diffs
// (maskAttributeDiffs). The client names an attribute (a password, a
// tenant's token), and what redacts a report goes by what a value looks
// like, not by such a name.
const maskedAttributeValue = "[masked]"

// typesSentByBoth reports whether both COM_STMT_EXECUTEs carry their
// parameters' types, unsigned flags and names on the wire
// (new_params_bind_flag 1). A packet sent without them carries none: its
// decoded ones are filled in, the statement's last sent types (or
// FieldTypeString where none is known, see DecodeStmtExecute), and a released
// recorder stored FieldTypeString for every one. Filled-in types are no
// evidence either way, so they are compared only when both packets sent
// theirs. The ones a flag-0 packet stands for were compared on the
// statement's EXECUTE that sent them.
func typesSentByBoth(expected, actual *mysql.StmtExecutePacket) bool {
	return expected != nil && actual != nil && expected.NewParamsBindFlag == 1 && actual.NewParamsBindFlag == 1
}

// legacyRecorded reports whether a recorded COM_STMT_EXECUTE is one sent
// without its types that a keploy older than the one reading such a packet
// with its statement's types recorded: it typed every parameter
// FieldTypeString, and read every value as a string
// (mysql.StmtExecutePacket's LegacyParameters). One this keploy recorded
// carries the statement's types, so it is legacyRecorded only when every
// type was a string's, whose values both read alike.
func legacyRecorded(p *mysql.StmtExecutePacket) bool {
	if p == nil || p.NewParamsBindFlag == 1 || len(p.Parameters) == 0 {
		return false
	}
	for _, param := range p.Parameters {
		if param.Type != uint16(mysql.FieldTypeString) || param.Unsigned || param.Name != "" {
			return false
		}
	}
	return true
}

// legacyRecordedQuery reports whether a recorded COM_QUERY carrying query
// attributes is one a keploy older than the one reading their names recorded
// (mysql.QueryPacket's LegacyQuery): it read no name. The protocol sends one
// with every attribute, so this keploy records them.
func legacyRecordedQuery(p *mysql.QueryPacket) bool {
	if p == nil || len(p.Parameters) == 0 {
		return false
	}
	for _, param := range p.Parameters {
		if param.Name != "" {
			return false
		}
	}
	return true
}

// readsLegacy reports whether a live COM_QUERY is compared with a recording
// legacyRecordedQuery holds as an older keploy read it (its LegacyQuery): that
// keploy could read it, and it names an attribute, so this keploy would have
// recorded the name. A live one naming none (an attribute named "") is read as
// this keploy reads it: a recording of it holds no name either way.
func readsLegacy(act *mysql.QueryPacket) bool {
	if act == nil || act.LegacyQuery == "" {
		return false
	}
	for _, p := range act.Parameters {
		if p.Name != "" {
			return true
		}
	}
	return false
}

// legacyRecordedMock is legacyRecorded, or legacyRecordedQuery, for a mock's
// one request.
func legacyRecordedMock(m *models.Mock) bool {
	if m == nil || len(m.Spec.MySQLRequests) != 1 {
		return false
	}
	switch exp := m.Spec.MySQLRequests[0].Message.(type) {
	case *mysql.StmtExecutePacket:
		return legacyRecorded(exp)
	case *mysql.QueryPacket:
		return legacyRecordedQuery(exp)
	}
	return false
}

// executeAttributesFrom is the index of the first of a COM_STMT_EXECUTE's
// parameters that is a query attribute, not one of its statement's own: the
// server takes the first num_params (the statement's PREPARE_OK's) as the
// statement's and the rest as attributes, each sent with its name.
// statementParams is that count when known (a live packet's statement, or a
// recording of the same statement), -1 when not (a recording read back): a
// client sends its statement's own parameters unnamed (Connector/J), so such
// a packet's attributes are its trailing run of named parameters. A packet
// whose statement's own are named too is split before them: compared with a
// live one split by its count, its parameters differ, never match as fewer.
// A packet sent without types (new_params_bind_flag 0) sends no names, and of
// attributes only a NULL, the same on every call: it is not split.
func executeAttributesFrom(p *mysql.StmtExecutePacket, statementParams int) int {
	if p.NewParamsBindFlag != 1 {
		return len(p.Parameters)
	}
	if statementParams >= 0 {
		return min(statementParams, len(p.Parameters))
	}
	from := len(p.Parameters)
	for from > 0 && p.Parameters[from-1].Name != "" {
		from--
	}
	return from
}

// recordedAttributesFrom is executeAttributesFrom for a recorded
// COM_STMT_EXECUTE compared with a live one (live) whose statement has
// liveParams parameters of its own (-1 when not known). A recording of the
// same statement (sameStatement: the same query) has as many. Of another, or
// one whose query is not known, the trailing run of named parameters is
// taken for its attributes only when it leaves as many as the live
// statement's and is named as the live packet's attributes are: a client
// that names its statement's own too leaves fewer, or, for a live statement
// with none, leaves none and splits off its statement's own, named as no
// attribute the live packet sent. The recording is then not split at all
// (its attributes compared, so it matches no live EXECUTE whose attributes
// differ), never compared on fewer.
func recordedAttributesFrom(p, live *mysql.StmtExecutePacket, sameStatement bool, liveParams int) int {
	if p.NewParamsBindFlag != 1 {
		return len(p.Parameters)
	}
	if liveParams >= 0 && sameStatement {
		return min(liveParams, len(p.Parameters))
	}
	from := executeAttributesFrom(p, -1)
	if liveParams < 0 {
		return from
	}
	if from != liveParams || live == nil || !sameNames(p.Parameters[from:], live.Parameters[executeAttributesFrom(live, liveParams):]) {
		return len(p.Parameters)
	}
	return from
}

// sameNames reports whether a and b are as many parameters, named alike in
// order.
func sameNames(a, b []mysql.Parameter) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name {
			return false
		}
	}
	return true
}

// executeOwnParameters is p's parameters that are its statement's own, its
// query attributes left out (executeAttributesFrom).
func executeOwnParameters(p *mysql.StmtExecutePacket, statementParams int) []mysql.Parameter {
	return p.Parameters[:executeAttributesFrom(p, statementParams)]
}

// allNamed reports whether every one of params was sent with a name.
func allNamed(params []mysql.Parameter) bool {
	for _, p := range params {
		if p.Name == "" {
			return false
		}
	}
	return true
}

// sameParameterShape reports whether a recorded COM_STMT_EXECUTE (expected)
// may have run the live one's statement (actual), as far as their bound
// parameters show: as many of the statement's own (executeAttributesFrom;
// liveStatementParams is the live statement's count, -1 when not known), and
// each of the same type wherever both are bound to a value (a NULL is sent
// with a type of its own) and both packets sent their types
// (typesSentByBoth).
func sameParameterShape(expected, actual *mysql.StmtExecutePacket, liveStatementParams int) bool {
	if expected == nil || actual == nil {
		return false
	}
	exp := expected.Parameters[:recordedAttributesFrom(expected, actual, false, liveStatementParams)]
	act := executeOwnParameters(actual, liveStatementParams)
	if len(exp) > len(act) && allNamed(exp[len(act):]) {
		// Not split (recordedAttributesFrom), and its parameters past the
		// live statement's count all named: a client that names its
		// statement's own too may have sent the live statement's first,
		// its attributes after them.
		exp = exp[:len(act)]
	}
	if len(exp) != len(act) {
		return false
	}
	if !typesSentByBoth(expected, actual) {
		return true
	}
	for i := range exp {
		e, a := exp[i], act[i]
		if e.Value != nil && a.Value != nil && e.Type != a.Type {
			return false
		}
	}
	return true
}

// query-aware EXEC scoring.
//   - Keep the existing header/flags/params scoring.
//   - Do NOT reward raw StatementID equality.
//   - If both expectedQuery and actualQuery are present, require them to be
//     the same statement (definitive with every parameter equal) or of the
//     same shape (sameQueryStructure: scores, never definitive). Otherwise
//     return (false, 0, false): the recording ran another statement.
//   - If either query is missing, fall back to best-effort scoring (returns (false, score)).
//
// Under exact serving the caller serves by score only a recording of the
// same statement (see sameStatementOnly in matchCommandWith).
//
// Returns (definitive, score, queryExactMatched). queryExactMatched is true
// when the recorded prepared-statement query text equals the live query text
// (case-insensitive) regardless of whether the bound parameters matched. The
// caller uses this third value to drive a FIFO fallback: when no candidate is
// a definitive param-exact match, the next UNCONSUMED per-test mock for the
// same query (in recorded order) is served, so an INSERT-then-SELECT read-back
// of a replay-generated id returns the row that was read back at record time.
func matchStmtExecutePacketQueryAware(logger *zap.Logger, expected, actual mysql.PacketBundle, expectedQuery, actualQuery string, liveStatementParams int, mockName string, nc *util.NoiseChecker) (bool, int, bool) {
	return matchStmtExecuteLive(logger, expected, actual, expectedQuery, newLiveExecStatement(actualQuery), liveStatementParams, mockName, nc)
}

// liveExecStatement is what matchStmtExecuteLive derives from a live
// COM_STMT_EXECUTE's statement: the same for every candidate one command is
// compared with, so matchCommand derives it once per command.
type liveExecStatement struct {
	// query is the statement the live command runs, trimmed ("" unknown).
	query string
	// identity is sqlStatementIdentity(query).
	identity string
	// readsAttributes is readsQueryAttributes(query).
	readsAttributes bool
}

func newLiveExecStatement(query string) liveExecStatement {
	return liveExecStatement{query: query, identity: sqlStatementIdentity(query), readsAttributes: readsQueryAttributes(query)}
}

// matchStmtExecuteLive is matchStmtExecutePacketQueryAware with the live
// statement's facts derived once (liveExecStatement).
func matchStmtExecuteLive(logger *zap.Logger, expected, actual mysql.PacketBundle, expectedQuery string, live liveExecStatement, liveStatementParams int, mockName string, nc *util.NoiseChecker) (bool, int, bool) {
	ok, score, queryExact, _, _ := matchStmtExecuteLiveWithMask(logger, expected, actual, expectedQuery, live, liveStatementParams, mockName, nc, false, false)
	return ok, score, queryExact
}

func matchStmtExecuteLiveWithMask(logger *zap.Logger, expected, actual mysql.PacketBundle, expectedQuery string, live liveExecStatement, liveStatementParams int, mockName string, nc *util.NoiseChecker, strictMask, isAhead bool) (bool, int, bool, bool, bool) {
	matchCount := 0

	// Match the type and return zero if the types are not equal
	if expected.Header.Type != actual.Header.Type {
		return false, 0, false, false, false
	}
	// Match the header
	if expected.Header.Header != nil && actual.Header.Header != nil && matchHeader(*expected.Header.Header, *actual.Header.Header) {
		matchCount += 2
	}
	expectedMessage, _ := expected.Message.(*mysql.StmtExecutePacket)
	actualMessage, _ := actual.Message.(*mysql.StmtExecutePacket)

	// Match the status
	if expectedMessage.Status == actualMessage.Status {
		matchCount++
	}

	// DO NOT score StatementID equality (unstable across runs)
	// if expectedMessage.StatementID == actualMessage.StatementID { matchCount++ }

	// Match the flags
	if expectedMessage.Flags == actualMessage.Flags {
		matchCount++
	}
	// Match the iteration count
	if expectedMessage.IterationCount == actualMessage.IterationCount {
		matchCount++
	}
	// Match the parameter count
	if expectedMessage.ParameterCount == actualMessage.ParameterCount {
		matchCount++
	}

	// Match the newParamsBindFlag
	if expectedMessage.NewParamsBindFlag == actualMessage.NewParamsBindFlag {
		matchCount++
	}

	// Match the parameters: their types, unsigned flags and names only when
	// both packets sent them (typesSentByBoth). The statement's own: its
	// query attributes (executeAttributesFrom) are compared only when the
	// statement reads them (readsQueryAttributes), as a COM_QUERY's are
	// (mysqlRequestBodyJSON). A client sends ones that differ on every call
	// (Connector/J 8.1+, the caller's OpenTelemetry traceparent), so compared,
	// no EXECUTE of a traced statement ever matched its recording.
	// A recording is split as recordedAttributesFrom says: by the live
	// statement's count when it recorded the same statement (the same
	// query).
	// eq and aq are the statements' identities: the same identity rule as
	// matchQueryLive, see "Query logic" below.
	eq, aq := sqlStatementIdentity(expectedQuery), live.identity
	expParams, actParams := expectedMessage.Parameters, actualMessage.Parameters
	if !live.readsAttributes && !readsQueryAttributes(expectedQuery) {
		same := eq != "" && strings.EqualFold(eq, aq)
		expParams = expectedMessage.Parameters[:recordedAttributesFrom(expectedMessage, actualMessage, same, liveStatementParams)]
		actParams = executeOwnParameters(actualMessage, liveStatementParams)
	}
	typesSent := typesSentByBoth(expectedMessage, actualMessage)
	var totalMatchedParams int
	var allParamsMatched bool
	var usedMask bool
	var rejectedMask bool
	if len(expParams) == len(actParams) {
		for i := range expParams {
			ep := expParams[i]
			ap := actParams[i]

			typeEqual := !typesSent || ep.Type == ap.Type
			nameEqual := !typesSent || ep.Name == ap.Name
			unsignedEqual := !typesSent || ep.Unsigned == ap.Unsigned
			valueEqual := false
			if unsignedEqual { // initial check to avoid comparing signed vs unsigned values
				var paramMasked bool
				valueEqual, paramMasked = paramValueEqualWithMask(ep.Value, ap.Value, nc, strictMask, isAhead)
				if paramMasked {
					if valueEqual {
						usedMask = true
					} else {
						rejectedMask = true
					}
				}
			}
			if typeEqual && nameEqual && unsignedEqual && valueEqual {
				matchCount++
				totalMatchedParams++
			}
		}

		// All parameters matched
		if len(expParams) == totalMatchedParams {
			allParamsMatched = true
			if ce := logger.Check(zap.DebugLevel, "all parameters matched"); ce != nil {
				ce.Write(zap.String("mock-name", mockName))
			}
		}

		// An older keploy recorded a packet sent without types as it read
		// it: every value a string (legacyRecorded), a small integer's
		// bytes of garbage. Its replayer read the live packet the same way,
		// and so this one does for such a recording (LegacyParameters).
		if !allParamsMatched && legacyRecorded(expectedMessage) && len(actualMessage.LegacyParameters) == len(expectedMessage.Parameters) {
			legacy := 0
			legacyMasked := false
			for i, ep := range expectedMessage.Parameters {
				if eq, pm := paramValueEqualWithMask(ep.Value, actualMessage.LegacyParameters[i].Value, nc, strictMask, isAhead); eq {
					legacy++
					if pm {
						legacyMasked = true
					}
				}
			}
			if legacy > totalMatchedParams {
				matchCount += legacy - totalMatchedParams
				totalMatchedParams = legacy
				if legacy == len(expectedMessage.Parameters) {
					allParamsMatched = true
					usedMask = legacyMasked
					if ce := logger.Check(zap.DebugLevel, "all parameters matched as an older keploy read them"); ce != nil {
						ce.Write(zap.String("mock-name", mockName))
					}
				}
			}
		}
	}

	// Query logic:
	queryMatched := false
	queryExactMatched := false
	// Same identity rule as matchQueryLive: a leading observability prologue is not
	// part of the prepared statement. Without this an app that traces its
	// statements would never register a query-exact EXECUTE, and the read-back
	// FIFO in matchCommand — which keys off queryExactMatched — would fall back
	// to an arbitrary same-shape row. eq and aq are derived above.

	// If both queries are present, require them to match (exact or structural) for a definitive match.
	if eq != "" && aq != "" {
		// If both queries are available, require an exact or structural match to treat this as a definitive match.
		switch {
		case strings.EqualFold(eq, aq):
			matchCount += 10
			queryMatched = true
			queryExactMatched = true
			if ce := logger.Check(zap.DebugLevel, "query matched exactly"); ce != nil {
				ce.Write(zap.String("related stmt-exec mock-name", mockName))
			}
		case sameQueryStructure(eq, aq):
			matchCount += 6
			if ce := logger.Check(zap.DebugLevel, "query structure matched"); ce != nil {
				ce.Write(zap.String("related stmt-exec mock-name", mockName))
			}
		default:
			// The recording ran another statement, of another shape. It
			// never answers this one, in any mode. Scored on the header,
			// status, flags and parameters alone, it did: any recorded
			// EXECUTE answered an EXECUTE of a statement the recording
			// never ran ("SELECT code FROM other WHERE ref = ? AND live =
			// 1" with 5 got the rows of "SELECT id, name FROM small WHERE
			// id = ?" with 7).
			return false, 0, false, false, rejectedMask
		}
	}

	if allParamsMatched && eq == "" && aq == "" {
		return true, matchCount, queryExactMatched, usedMask, false
	}

	if allParamsMatched && eq == "" {
		if ce := logger.Check(zap.DebugLevel, "EXECUTE matched on params alone (mock has no recorded PREPARE)"); ce != nil {
			ce.Write(zap.String("mock-name", mockName), zap.String("actual_query", sqlLogShape(aq)))
		}
		return true, matchCount, queryExactMatched, usedMask, false
	}

	if !queryMatched || !allParamsMatched {
		return false, matchCount, queryExactMatched, false, rejectedMask
	}

	// Both queryMatched and allParamsMatched must be true for a definitive match. Otherwise, return the best-effort score.
	return (queryMatched && allParamsMatched), matchCount, queryExactMatched, usedMask, false
}

func paramValueEqualWithMask(a, b interface{}, nc *util.NoiseChecker, strictMask, isAhead bool) (bool, bool) {
	if paramValueEqual(a, b, nil) {
		return true, false
	}
	if nc == nil || !nc.IsNoisyValue(a) {
		return false, false
	}
	if isAhead {
		return false, false
	}
	if strictMask {
		return maskedMySQLParamMatch(a, b), true
	}
	return true, true
}

func paramNumericEqual(a, b interface{}) (equal bool, bothNumeric bool) {
	// Normalize signed/unsigned/float Go values cleanly so int8/int16/uint/
	// uint8/uint16/uint32/uint64/int/int32/int64/float32/float64 all compare
	// by numeric value, preserving float32 narrowing for MySQL FLOAT off-wire
	// vs YAML float64.
	toNum := func(v interface{}) (isInt, isUint, isF32, isF64 bool, iv int64, uv uint64, fv float64) {
		switch x := v.(type) {
		case int:
			return true, false, false, false, int64(x), 0, 0
		case int8:
			return true, false, false, false, int64(x), 0, 0
		case int16:
			return true, false, false, false, int64(x), 0, 0
		case int32:
			return true, false, false, false, int64(x), 0, 0
		case int64:
			return true, false, false, false, x, 0, 0
		case uint:
			return false, true, false, false, 0, uint64(x), 0
		case uint8:
			return false, true, false, false, 0, uint64(x), 0
		case uint16:
			return false, true, false, false, 0, uint64(x), 0
		case uint32:
			return false, true, false, false, 0, uint64(x), 0
		case uint64:
			return false, true, false, false, 0, x, 0
		case float32:
			return false, false, true, false, 0, 0, float64(x)
		case float64:
			return false, false, false, true, 0, 0, x
		default:
			return false, false, false, false, 0, 0, 0
		}
	}
	ai, au, af32, af64, aiv, auv, afv := toNum(a)
	if !ai && !au && !af32 && !af64 {
		return false, false
	}
	bi, bu, bf32, bf64, biv, buv, bfv := toNum(b)
	if !bi && !bu && !bf32 && !bf64 {
		return false, false
	}
	switch {
	case ai && bi:
		return aiv == biv, true
	case au && bu:
		return auv == buv, true
	case ai && bu:
		return aiv >= 0 && uint64(aiv) == buv, true
	case au && bi:
		return biv >= 0 && auv == uint64(biv), true
	case af32 || bf32:
		var fa, fb float32
		switch {
		case ai:
			fa = float32(aiv)
		case au:
			fa = float32(auv)
		default:
			fa = float32(afv)
		}
		switch {
		case bi:
			fb = float32(biv)
		case bu:
			fb = float32(buv)
		default:
			fb = float32(bfv)
		}
		return fa == fb, true
	default:
		var fa, fb float64
		switch {
		case ai:
			fa = float64(aiv)
		case au:
			fa = float64(auv)
		default:
			fa = afv
		}
		switch {
		case bi:
			fb = float64(biv)
		case bu:
			fb = float64(buv)
		default:
			fb = bfv
		}
		return fa == fb, true
	}
}

func paramValueEqual(a, b interface{}, nc *util.NoiseChecker) bool {
	if nc.IsNoisyValue(a) {
		return true
	}
	if eq, bothNum := paramNumericEqual(a, b); bothNum {
		return eq
	}
	switch av := a.(type) {
	case []byte:
		bv, ok := b.([]byte)
		return ok && bytes.Equal(av, bv)
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	}
	// Fallback (rare)
	return reflect.DeepEqual(a, b)
}

// matching for utility commands
func matchQuitPacket(_ context.Context, _ *zap.Logger, expected, actual mysql.PacketBundle) int {
	matchCount := 0
	// Match the type and return zero if the types are not equal
	if expected.Header.Type != actual.Header.Type {
		return 0
	}
	// Match the header
	if expected.Header.Header != nil && actual.Header.Header != nil && matchHeader(*expected.Header.Header, *actual.Header.Header) {
		matchCount += 2
	}
	expectedMessage, _ := expected.Message.(*mysql.QuitPacket)
	actualMessage, _ := actual.Message.(*mysql.QuitPacket)
	// Match the command for quit packet
	if expectedMessage.Command == actualMessage.Command {
		matchCount++
	}
	return matchCount
}

func matchInitDbPacket(_ context.Context, _ *zap.Logger, expected, actual mysql.PacketBundle) int {
	matchCount := 0
	// Match the type and return zero if the types are not equal
	if expected.Header.Type != actual.Header.Type {
		return 0
	}
	// Match the header
	if expected.Header.Header != nil && actual.Header.Header != nil && matchHeader(*expected.Header.Header, *actual.Header.Header) {
		matchCount += 2
	}
	expectedMessage, _ := expected.Message.(*mysql.InitDBPacket)
	actualMessage, _ := actual.Message.(*mysql.InitDBPacket)
	// Match the command for init db packet
	if expectedMessage.Command == actualMessage.Command {
		matchCount++
	}
	// Match the schema for init db packet
	if expectedMessage.Schema == actualMessage.Schema {
		matchCount++
	}
	return matchCount
}

func matchStatisticsPacket(_ context.Context, _ *zap.Logger, expected, actual mysql.PacketBundle) int {
	matchCount := 0
	// Match the type and return zero if the types are not equal
	if expected.Header.Type != actual.Header.Type {
		return 0
	}
	// Match the header
	if expected.Header.Header != nil && actual.Header.Header != nil && matchHeader(*expected.Header.Header, *actual.Header.Header) {
		matchCount += 2
	}
	expectedMessage, _ := expected.Message.(*mysql.StatisticsPacket)
	actualMessage, _ := actual.Message.(*mysql.StatisticsPacket)
	// Match the command for statistics packet
	if expectedMessage.Command == actualMessage.Command {
		matchCount++
	}
	return matchCount
}

func matchDebugPacket(_ context.Context, _ *zap.Logger, expected, actual mysql.PacketBundle) int {
	matchCount := 0
	// Match the type and return zero if the types are not equal
	if expected.Header.Type != actual.Header.Type {
		return 0
	}
	// Match the header
	if expected.Header.Header != nil && actual.Header.Header != nil && matchHeader(*expected.Header.Header, *actual.Header.Header) {
		matchCount += 2
	}
	expectedMessage, _ := expected.Message.(*mysql.DebugPacket)
	actualMessage, _ := actual.Message.(*mysql.DebugPacket)
	// Match the command for debug packet
	if expectedMessage.Command == actualMessage.Command {
		matchCount++
	}
	return matchCount
}

func matchPingPacket(_ context.Context, _ *zap.Logger, expected, actual mysql.PacketBundle) int {
	matchCount := 0
	// Match the type and return zero if the types are not equal
	if expected.Header.Type != actual.Header.Type {
		return 0
	}
	// Match the header
	if expected.Header.Header != nil && actual.Header.Header != nil && matchHeader(*expected.Header.Header, *actual.Header.Header) {
		matchCount += 2
	}
	expectedMessage, _ := expected.Message.(*mysql.PingPacket)
	actualMessage, _ := actual.Message.(*mysql.PingPacket)
	// Match the command for ping packet
	if expectedMessage.Command == actualMessage.Command {
		matchCount++
	}
	return matchCount
}

func matchResetConnectionPacket(_ context.Context, _ *zap.Logger, expected, actual mysql.PacketBundle) int {
	matchCount := 0
	// Match the type and return zero if the types are not equal
	if expected.Header.Type != actual.Header.Type {
		return 0
	}
	// Match the header
	if expected.Header.Header != nil && actual.Header.Header != nil && matchHeader(*expected.Header.Header, *actual.Header.Header) {
		matchCount += 2
	}
	expectedMessage, _ := expected.Message.(*mysql.ResetConnectionPacket)
	actualMessage, _ := actual.Message.(*mysql.ResetConnectionPacket)
	// Match the command for reset connection packet
	if expectedMessage.Command == actualMessage.Command {
		matchCount++
	}
	return matchCount
}

// updateMock processes the matched mock based on its Lifetime. Per-test
// mocks are CONSUMED on match (DeleteFilteredMock); session / connection
// mocks are RETAINED and updated in place (UpdateUnFilteredMock).
//
// Pre-Phase-2, every MySQL mock lived in the unfiltered/session tree
// (via the legacy kind-fallback) and update-in-place was the only
// correct path. Post-Phase-2, data mocks tagged "mocks" land in the
// per-test tree; calling UpdateUnFilteredMock on them returns false
// because the mock isn't in m.unfiltered — surfacing as a spurious
// "failed to update matched mock" error after a successful match.
//
// Defensive fallback: if Lifetime is still the zero value (a mock that
// somehow reached the matcher without DeriveLifetime having run) AND
// the raw tag says "config", treat as session. This mirrors the
// matcher's session-skip check for consistency.
// Concurrency note: matchedMock is a shared pointer from the mock
// pool. See the HTTP equivalent in pkg/agent/proxy/integrations/http/
// match.go for the rationale — we build a fresh copy and mutate the
// copy rather than the pool pointer, so concurrent goroutines that
// match the same session-lifetime mock don't race on TestModeInfo.
// updateMock processes the matched mock based on its Lifetime. detectedNoise
// carries any request-body drift the schema-noise engine detected this match;
// it is merged onto FRESH copies only (never the shared pooled mock's map —
// see the HTTP updateMock's concurrency note, the same pooled-pointer race
// applies here) and reaches persistence through the same
// DeleteFilteredMock/UpdateUnFilteredMock paths as HTTP's learned noise.
//
// What it consumes is told to the learn step as served in this connection's
// request (integrations.ServingIn), so a request aloft on another connection
// that reads no recording leaves this one's serve in its order.
func updateMock(ctx context.Context, logger *zap.Logger, matchedMock *models.Mock, mockDb integrations.MockMemDb, detectedNoise map[string][]string) bool {
	return updateMockWithOutside(ctx, logger, matchedMock, mockDb, detectedNoise, nil, false)
}

func updateMockWithOutside(ctx context.Context, logger *zap.Logger, matchedMock *models.Mock, mockDb integrations.MockMemDb, detectedNoise map[string][]string, outsideCache *mysqlOutsideCache, isAheadMatch bool) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	mockDb = integrations.ServingIn(ctx, mockDb)
	updatedMock := *mocknoise.CloneWithLearnedNoise(matchedMock, detectedNoise)
	updatedMock.TestModeInfo.IsFiltered = false
	updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()

	lifetime := updatedMock.TestModeInfo.Lifetime
	rawConfig := false
	if updatedMock.Spec.Metadata != nil {
		rawConfig = updatedMock.Spec.Metadata["type"] == "config"
	}
	isSessionOrConnection := lifetime == models.LifetimeSession ||
		lifetime == models.LifetimeConnection ||
		(lifetime == models.LifetimePerTest && rawConfig)

	// usedOrRefused settles a consume the update door turned down. Under
	// exact serving UpdateUnFilteredMock's false is no refusal on its own (a
	// mock the view shows that the tree it updates does not hold is one too),
	// and the view refuses at every door what it refuses: MarkMockAsUsed says
	// which it was, as integrations.ConsumeRefused reads it, so a refused
	// consume is matched again (matchCommand) and only a refused one.
	// Without exact serving the false stays failed bookkeeping.
	usedOrRefused := func() bool {
		if !integrations.ExactServing(mockDb) && outsideCache == nil && !integrations.IsOutsideTest(mockDb) {
			return false
		}
		used := *mocknoise.CloneWithLearnedNoise(matchedMock, detectedNoise)
		return mockDb.MarkMockAsUsed(used)
	}

	if isSessionOrConnection {
		if integrations.ExactServing(mockDb) && len(detectedNoise) == 0 && matchedMock.Name != "" && len(matchedMock.Spec.MySQLRequests) > 0 {
			cmdType := commandType(matchedMock.Spec.MySQLRequests[0].PacketBundle)
			if cmdType == comStmtPrepare || cmdType == comStmtClose {
				if usedOrRefused() {
					if outsideCache != nil {
						outsideCache.markUsed(matchedMock.Name)
					}
					return true
				}
			}
		}
		updated := mockDb.UpdateUnFilteredMock(matchedMock, &updatedMock) || usedOrRefused()
		if !updated {
			logger.Debug("failed to update matched session/connection mock",
				zap.String("mock", updatedMock.Name),
				zap.Stringer("lifetime", lifetime))
		} else if outsideCache != nil {
			outsideCache.markUsed(matchedMock.Name)
		}
		return updated
	}

	// Per-test: consume via DeleteFilteredMock. Fallback to
	// UpdateUnFilteredMock if the mock has been staged into the
	// session pool during the initial pre-first-test window (see
	// SetMocksWithWindow's isInitialStaging branch) — the mock is
	// still classified as LifetimePerTest but physically lives in
	// the session tree until the first real test's re-partition.
	//
	// DeleteFilteredMock keys the tree lookup on TestModeInfo, so the
	// delete-key mock keeps the original (unmutated) TestModeInfo but
	// carries the detected noise on a fresh ReqBodyNoise map — this is how
	// the noise gets reported on the consumed per-test mock (mirrors HTTP).
	deleteMock := *mocknoise.CloneWithLearnedNoise(matchedMock, detectedNoise)
	// Once taken out it is in no later read of the pool: a miss of the
	// test redacts what it redacted all the same (answeredPlaces). It is
	// noted before it is taken out, so a miss whose pool read no longer
	// holds it reads it in the note. When it is not taken out, it is still
	// in the pool, or another call took it out and noted it too, or it was
	// read from a pool a staging has since replaced: it is then noted in
	// the window the store tells now, which redacts more, never less.
	if !integrations.ExactServing(mockDb) {
		answeredNote(mockDb).add(mockDb, placesOf(matchedMock))
	}
	if mockDb.DeleteFilteredMock(deleteMock) {
		if outsideCache != nil {
			if !isAheadMatch && mysqlStoreIsWorkerScope(mockDb, matchedMock.Name) {
				// Worker-scope recordings served between tests settle via
				// consumeBetween (never spent); mark used so unused recordings
				// answer first in recorded order and the last answer repeats.
				outsideCache.markUsed(matchedMock.Name)
			} else {
				outsideCache.markDeleted(matchedMock.Name)
			}
		}
		return true
	}
	if mockDb.UpdateUnFilteredMock(matchedMock, &updatedMock) || usedOrRefused() {
		if outsideCache != nil {
			outsideCache.markUsed(matchedMock.Name)
		}
		return true
	}
	logger.Debug("failed to delete or update matched per-test mock",
		zap.String("mock", updatedMock.Name))
	return false
}

// consumeMySQLFinishedAutoLearnMock atomically consumes original from mockDb
// using finished (carrying any merged Spec.ReqBodyNoise + AutoLearnedNoise
// metadata stamp) without mutating original.
func consumeMySQLFinishedAutoLearnMock(ctx context.Context, logger *zap.Logger, original, finished *models.Mock, mockDb integrations.MockMemDb) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if original == nil {
		return false
	}
	if finished == nil {
		finished = original
	}
	mockDb = integrations.ServingIn(ctx, mockDb)
	updatedMock := *finished
	updatedMock.TestModeInfo.IsFiltered = false
	updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()

	lifetime := updatedMock.TestModeInfo.Lifetime
	rawConfig := false
	if updatedMock.Spec.Metadata != nil {
		rawConfig = updatedMock.Spec.Metadata["type"] == "config"
	}
	isSessionOrConnection := lifetime == models.LifetimeSession ||
		lifetime == models.LifetimeConnection ||
		(lifetime == models.LifetimePerTest && rawConfig)

	usedOrRefused := func() bool {
		if !integrations.ExactServing(mockDb) && !integrations.IsOutsideTest(mockDb) {
			return false
		}
		return mockDb.MarkMockAsUsed(*finished)
	}

	if isSessionOrConnection {
		return mockDb.UpdateUnFilteredMock(original, &updatedMock) || usedOrRefused()
	}

	deleteMock := *finished
	if !integrations.ExactServing(mockDb) {
		answeredNote(mockDb).add(mockDb, placesOf(original))
	}
	if mockDb.DeleteFilteredMock(deleteMock) {
		return true
	}
	if mockDb.UpdateUnFilteredMock(original, &updatedMock) || usedOrRefused() {
		return true
	}
	logger.Debug("failed to delete or update auto-learned per-test mock",
		zap.String("mock", updatedMock.Name))
	return false
}

// printable strips non-printable bytes (common in legacy mocks)
func printable(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 32 && r <= 126 {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Back-compat database compare:
// - Strip junk bytes
// - Treat empty on either side as OK
// - Allow suffix match (e.g., "...uss" vs "ss") to accommodate off-by-one legacy encodes
func dbEqualCompat(exp, act string) bool {
	ex := printable(strings.TrimSpace(exp))
	ac := printable(strings.TrimSpace(act))
	if ex == ac {
		return true
	}
	if ex == "" || ac == "" {
		return true
	}
	return strings.HasSuffix(ex, ac) || strings.HasSuffix(ac, ex)
}

var knownPlugins = map[string]struct{}{
	"caching_sha2_password": {},
	"mysql_native_password": {},
	"mysql_clear_password":  {},
}

// Back-compat plugin compare:
// - Strip junk
// - If both are known plugin names and differ -> mismatch
// - Otherwise (unknown/garbled on either side) -> tolerate
func pluginEqualCompat(exp, act string) bool {
	ex := printable(strings.TrimSpace(exp))
	ac := printable(strings.TrimSpace(act))
	if ex == ac {
		return true
	}
	_, exKnown := knownPlugins[ex]
	_, acKnown := knownPlugins[ac]
	if exKnown && acKnown {
		return false
	}
	return true
}

// Build recorded PREP index per connection from recorded mocks.
// We map each connID to the list of (stmtID,query) pairs found by pairing
// StmtPrepareOkPacket(stmtID) with the nearest COM_STMT_PREPARE query.
// Assumes each mock has exactly one MySQLRequest and one MySQLResponse.
func buildRecordedPrepIndex(unfiltered []*models.Mock) map[string][]prepEntry {
	out := make(map[string][]prepEntry)
	for _, m := range unfiltered {
		if connID, e, ok := recordedPrepEntry(m); ok {
			out[connID] = append(out[connID], e)
		}
	}
	return out
}

// Caveat: There can be a condition where for the same connId, for the same query there can be different statementIds,
// this can happen either when client closes the prepared statement and creates a new one for the same query
// or if the client prepares the same query multiple times without closing it.

//TODO: Conditions to handle

// 1. On connection conn-1
// -> preparedStatement with query-1 comes and returns statement-id=1
// -> closeStmt for stmt-id=1
// -> preparedStatement with query-1 comes and returns statement-id=2
// -> closeStmt for stmt-id=2
// -> preparedStatement with query-1 comes and returns statement-id=3
// -> stmtExecute on stmt-id=3

// 2. On connection conn-1
// -> preparedStatement with query-1 comes and returns statement-id=1
// -> preparedStatement with query-1 comes and returns statement-id=2
// -> preparedStatement with query-1 comes and returns statement-id=3
// -> Client will usually use stmt-id-3 but not necessary.

// lookup helper on recordedPrepByConn
func lookupRecordedQuery(index map[string][]prepEntry, connID string, stmtID uint32) string {
	list := index[connID]
	for _, e := range list {
		if e.statementID == stmtID {
			return e.query
		}
	}
	return ""
}

// Query-aware CLOSE scoring (header + query bonus; no raw stmt-id equality)
func matchCloseWithQuery(expected, actual mysql.PacketBundle, expectedQuery, actualQuery string) int {
	score := 0
	if expected.Header.Type != actual.Header.Type {
		return 0
	}
	if matchHeader(*expected.Header.Header, *actual.Header.Header) {
		score += 2
	}
	// Identity ignores inert comments — see stripInertSQLComments.
	eq := sqlStatementIdentity(expectedQuery)
	aq := sqlStatementIdentity(actualQuery)
	if eq == "" || aq == "" {
		return score
	}
	if strings.EqualFold(eq, aq) {
		return score + 10
	}
	if sigE, errE := getQueryStructureCached(eq); errE == nil {
		if sigA, errA := getQueryStructureCached(aq); errA == nil && sigE == sigA {
			return score + 6
		}
	}
	return score
}

// rejectsCrossVariableRead reports whether a candidate must be excluded from
// matching because it would serve one system variable's recorded value in answer
// to a read of a DIFFERENT variable.
//
// A pure single system-variable read is identified by WHICH variable it reads, so
// it may only be answered by a recorded read of that same variable. Without this,
// two equal-length non-DML SELECTs score as interchangeable and
// "SELECT @@session.transaction_isolation" gets served the recorded
// "SELECT @@session.transaction_read_only" value, which is the defect behind
// "Could not map transaction isolation '0'".
//
// It deliberately compares parsed variable NAMES rather than raw text. matchQueryLive
// is the shared MySQL replay path used by proxy (MITM) and DaemonSet recordings as
// well as proxyless capture, and rejecting on any textual difference would be
// subtractive: a recorded read of the SAME variable differing only cosmetically (a
// `session.` qualifier, extra whitespace, a stripped comment, a trailing
// semicolon) previously remained eligible and could match. Rejecting those would
// make replay depend on buildSessionVarResponse succeeding, and that bails out for
// a connection without CLIENT_DEPRECATE_EOF or a variable absent from every
// recorded result set, so an existing recording that passes today could start
// failing.
//
// actualVar and isPureVarRead are parseSingleSystemVarRead(actualQuery), which
// the caller derives once per command. Returns false for identical text, which is
// the common case and costs one string comparison.
func rejectsCrossVariableRead(expectedQuery, actualQuery, actualVar string, isPureVarRead bool) bool {
	if expectedQuery == actualQuery {
		return false
	}
	if !isPureVarRead {
		return false
	}
	expectedVar, expectedIsVarRead := parseSingleSystemVarRead(expectedQuery)
	return !expectedIsVarRead || !strings.EqualFold(expectedVar, actualVar)
}

// sqlWhitespace is the single definition of "whitespace" used by the
// system-variable parsing below. Keeping one set avoids the class of bug where the
// keyword check accepts \r but the trimming does not, leaving it attached to the
// parsed variable name.
const sqlWhitespace = " \t\r\n"

// stripInertSQLComments removes every comment the server DISCARDS, leaving the
// executable statement. It is the identity used to decide whether a live query
// is the same statement as a recorded one.
//
// Two sources put comments in a statement:
//
//   - Drivers. Connector/J prepends a version banner and a "/* ping */" marker.
//   - Client-side observability. Datadog DBM, Google sqlcommenter and
//     OpenTelemetry inject a "/* key='value',... */" comment carrying a
//     per-request W3C traceparent and the database endpoint that served the
//     call — usually in front of the statement, but a tracer is free to put it
//     anywhere.
//
// None of it reaches the server as SQL, so none of it is part of the
// statement's identity. The observability comment in particular is hostile to
// identity-by-raw-text: the traceparent makes the same statement a different
// byte string on every execution, and the endpoint name changes the comment's
// LENGTH when a cluster hands out its reader endpoint ("...cluster-ro-...")
// instead of its writer ("...cluster-...").
//
// Two comment forms ARE executable and are deliberately left in place, because
// removing them would equate statements the server treats differently:
//
//	/*! ... */   version-gated SQL — the server RUNS the contents
//	/*+ ... */   optimizer hints — they change how the server runs it
//
// The scan is quote-aware: a "/*" or "--" inside a string literal or a
// backquoted identifier is data, not a comment, and is preserved. Removing a
// comment leaves exactly one space so that "SELECT/*c*/1" cannot become
// "SELECT1"; an unterminated comment is left untouched, since guessing where it
// was meant to end could silently delete real SQL.
func stripInertSQLComments(sql string) string {
	// Fast path: nothing that could start a comment.
	if !strings.ContainsAny(sql, "/-#") {
		return strings.TrimSpace(sql)
	}

	// Lazily allocate the builder ONLY when an actual inert comment outside
	// quotes is encountered, so multi-MiB SQL payloads containing hyphens,
	// slashes, or hashes inside string literals allocate 0 bytes.
	var b strings.Builder
	started := false
	ensureBuilder := func(upTo int) {
		if !started {
			started = true
			b.Grow(len(sql))
			b.WriteString(sql[:upTo])
		}
	}

	// writeGap appends a single separating space unless one is already there.
	writeGap := func() {
		out := b.String()
		if len(out) > 0 && !strings.ContainsRune(sqlWhitespace, rune(out[len(out)-1])) {
			b.WriteByte(' ')
		}
	}

	for i := 0; i < len(sql); {
		c := sql[i]
		switch {
		// Quoted string or backquoted identifier: copy verbatim to its close.
		case c == '\'' || c == '"' || c == '`':
			j := i + 1
			for j < len(sql) {
				if sql[j] == '\\' && c != '`' {
					// Backslash escapes inside string literals (not identifiers).
					j += 2
					continue
				}
				if sql[j] == c {
					// A doubled quote is an escaped quote, not the close.
					if j+1 < len(sql) && sql[j+1] == c {
						j += 2
						continue
					}
					j++
					break
				}
				j++
			}
			if j > len(sql) {
				j = len(sql)
			}
			if started {
				b.WriteString(sql[i:j])
			}
			i = j

		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			// Executable comment forms are part of the statement. Copy the WHOLE
			// span verbatim — emitting just "/" and re-entering the scanner would
			// let the generic rules loose on the interior, and a "--" or "#" in
			// there would run past the closing "*/" and swallow the rest of the
			// statement.
			if i+2 < len(sql) && (sql[i+2] == '!' || sql[i+2] == '+') {
				if closeAt := strings.Index(sql[i+2:], "*/"); closeAt >= 0 {
					end := i + 2 + closeAt + 2
					if started {
						b.WriteString(sql[i:end])
					}
					i = end
					continue
				}
				// Unterminated: the rest is all statement.
				if started {
					b.WriteString(sql[i:])
				}
				i = len(sql)
				continue
			}
			// MySQL block comments do not nest: the first "*/" closes.
			closeAt := strings.Index(sql[i+2:], "*/")
			if closeAt < 0 {
				// Unterminated: copy the rest verbatim.
				if started {
					b.WriteString(sql[i:])
				}
				i = len(sql)
				continue
			}
			ensureBuilder(i)
			i = i + 2 + closeAt + 2
			writeGap()
			i = skipSQLWhitespace(sql, i)

		case isLineCommentAt(sql, i):
			ensureBuilder(i)
			if nl := strings.IndexByte(sql[i:], '\n'); nl >= 0 {
				i += nl + 1
			} else {
				i = len(sql)
			}
			writeGap()
			i = skipSQLWhitespace(sql, i)

		default:
			if started {
				b.WriteByte(c)
			}
			i++
		}
	}

	if !started {
		return strings.TrimSpace(sql)
	}
	return strings.TrimSpace(b.String())
}

// equalPayloadLength returns 1 when both packets declare the same wire payload
// length, else 0. Used only in legacy released mode (live.noLengthTieBreak ==
// false); under strict/exact serving length is never a tie-breaker.
func equalPayloadLength(expected, actual mysql.PacketBundle) int {
	if expected.Header == nil || expected.Header.Header == nil ||
		actual.Header == nil || actual.Header.Header == nil {
		return 0
	}
	if expected.Header.Header.PayloadLength == actual.Header.Header.PayloadLength {
		return 1
	}
	return 0
}

// isDMLIdentity reports whether a statement identity is a DML statement
// (INSERT, REPLACE, UPDATE, DELETE) with exact parity to vitess
// sqlparser.IsDML, avoiding per-candidate strings.ToLower allocations on the
// hot ASCII path.
func isDMLIdentity(sql string) bool {
	i := 0
	for i < len(sql) {
		c := sql[i]
		if c >= 0x80 || c == '/' || c == '-' {
			return sqlparser.IsDML(sql)
		}
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			break
		}
		i++
	}
	start := i
	for i < len(sql) {
		c := sql[i]
		if c >= 0x80 {
			return sqlparser.IsDML(sql)
		}
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' {
			break
		}
		i++
	}
	w := sql[start:i]
	switch len(w) {
	case 6:
		return strings.EqualFold(w, "insert") || strings.EqualFold(w, "update") || strings.EqualFold(w, "delete")
	case 7:
		return strings.EqualFold(w, "replace")
	default:
		return false
	}
}

// sameWriteParsedTemplate reports whether recSQL and liveSQL are both
// parseable DML write statements (INSERT, UPDATE, DELETE, REPLACE) with
// double-quoted string values whose vitess-parsed statement templates (keeping
// table and column names) are identical (M6). Double-quoted identifiers that
// name different tables or columns yield different templates or parse errors
// and return false.
func sameWriteParsedTemplate(recSQL, liveSQL string) bool {
	if strings.IndexByte(recSQL, '"') < 0 && strings.IndexByte(liveSQL, '"') < 0 {
		return false
	}
	trimmed := skipLeadingSQLSpaceAndComments(liveSQL)
	if !hasLeadingKeywordFold(trimmed, "INSERT") &&
		!hasLeadingKeywordFold(trimmed, "UPDATE") &&
		!hasLeadingKeywordFold(trimmed, "DELETE") &&
		!hasLeadingKeywordFold(trimmed, "REPLACE") {
		return false
	}
	rs := extractQueryShape(recSQL)
	if !rs.ok || rs.template == "" {
		return false
	}
	ls := extractQueryShape(liveSQL)
	if !ls.ok || ls.template == "" {
		return false
	}
	return rs.template == ls.template
}

// maskedLiteralsEqual reports whether maskSQLLiterals(sql) == targetMasked
// without allocating a masked string copy and exiting at the first differing
// byte.
func maskedLiteralsEqual(sql, targetMasked string) bool {
	pos := 0
	matchStr := func(s string) bool {
		if pos+len(s) > len(targetMasked) || targetMasked[pos:pos+len(s)] != s {
			return false
		}
		pos += len(s)
		return true
	}
	matchByte := func(c byte) bool {
		if pos >= len(targetMasked) || targetMasked[pos] != c {
			return false
		}
		pos++
		return true
	}

	for i := 0; i < len(sql); {
		c := sql[i]
		switch {
		case c == '`':
			j := scanQuoted(sql, i, '`')
			if !matchStr(sql[i:j]) {
				return false
			}
			i = j
		case c == '"':
			j := scanQuoted(sql, i, '"')
			if j >= i+2 && sql[j-1] == '"' && precededBySQLKeywordFold(sql[:i], "INFILE") {
				if !matchStr("?s") {
					return false
				}
				i = j
				continue
			}
			if !matchStr(sql[i:j]) {
				return false
			}
			i = j
		case c == '\'':
			i = scanQuoted(sql, i, c)
			if !matchStr("?s") {
				return false
			}
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			if closeAt := strings.Index(sql[i+2:], "*/"); closeAt >= 0 {
				end := i + 2 + closeAt + 2
				if !matchStr(sql[i:end]) {
					return false
				}
				i = end
				continue
			}
			if !matchStr(sql[i:]) {
				return false
			}
			i = len(sql)
		case isSignedNumericLiteralStart(sql, i):
			j := scanSignedNumericLiteral(sql, i)
			if j < len(sql) && isIdentByte(sql[j]) {
				if !matchByte(c) {
					return false
				}
				i++
				continue
			}
			if !matchStr("?n") {
				return false
			}
			i = j
		default:
			if !matchByte(c) {
				return false
			}
			i++
		}
	}
	return pos == len(targetMasked)
}

// maskSQLLiterals returns the statement with every inline literal VALUE replaced
// by a type-tagged placeholder, leaving keywords, identifiers and punctuation
// exactly as they were.
//
//	SELECT id FROM customers WHERE id = 'a3f...'   ->  SELECT id FROM customers WHERE id = ?s
//	SELECT id FROM customers WHERE id = 'b71...'   ->  SELECT id FROM customers WHERE id = ?s
//
// This is the last-resort tier for a client that inlines its literals instead of
// binding them: the same statement re-issued with a freshly generated id is the
// same statement, and refusing to serve it tears the connection down.
//
// It is emphatically NOT a general similarity measure, and the two things it
// keeps are what make it safe:
//
//   - IDENTIFIERS survive, so "SHOW FULL FIELDS FROM `invoices`" can never be
//     answered by "... FROM `couriers`". This is the failure that byte-length
//     scoring used to cause. Double-quoted tokens count as identifiers here
//     precisely to keep this true under ANSI_QUOTES — see the case below.
//   - The literal's TYPE survives (?s vs ?n), so "x = 1" and "x = '1'" stay
//     distinct — MySQL does not treat them alike.
//
// What it does NOT preserve is WHICH rows the statement selects: "LIMIT 10" and
// "LIMIT 20", "OFFSET 0" and "OFFSET 200", "status = 'active'" and
// "status = 'deleted'" all mask alike. That is inherent to the tier — its whole
// purpose is to serve a statement whose literal drifted — but it means a
// paginated read can be answered with a different page's rows when the exact
// recording is absent. It is why this tier is last, never definitive, and
// scored below every tier that identifies a statement outright.
//
// It is computed lexically, with no SQL parser, deliberately: a parser renders
// statements it does not model to a constant string, which would make unrelated
// statements compare equal. Anything this scanner is unsure of is copied
// verbatim, so ambiguity fails toward "no match" rather than a false one.
func maskSQLLiterals(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))

	for i := 0; i < len(sql); {
		c := sql[i]
		switch {
		// Backquoted identifier: a value's name, not a value. Keep it.
		case c == '`':
			j := scanQuoted(sql, i, '`')
			b.WriteString(sql[i:j])
			i = j

		// Double-quoted token: AMBIGUOUS, so it is kept verbatim rather than
		// masked. Under the default sql_mode it is a string literal, but under
		// ANSI_QUOTES it is an IDENTIFIER — and nothing on the wire says which
		// mode the session is in. Masking it would break the guarantee this
		// whole tier rests on: with `"users"` and `"orders"` both collapsing to
		// ?s, `SELECT id FROM "customers"` masks equal to `SELECT id FROM
		// "orders"` and one table's rows get served for another's — the exact
		// cross-serve this matcher exists to prevent, reached through a
		// different quoting style.
		//
		// Keeping it verbatim costs only that a client which BOTH quotes its
		// string literals with " AND interpolates them loses the drift tier for
		// those statements: they stop matching instead of matching wrongly.
		// That is this scanner's stated bias — ambiguity fails toward "no
		// match" — and single-quoted literals, which is what drivers and ORMs
		// actually emit, are unaffected.
		case c == '"':
			j := scanQuoted(sql, i, '"')
			if j >= i+2 && sql[j-1] == '"' && precededBySQLKeywordFold(sql[:i], "INFILE") {
				b.WriteString("?s")
				i = j
				continue
			}
			b.WriteString(sql[i:j])
			i = j

		// Single-quoted string literal: unambiguously a value.
		case c == '\'':
			i = scanQuoted(sql, i, c)
			b.WriteString("?s")

		// Executable comment ("/*!", "/*+") — the identity keeps these, so copy
		// the span through untouched rather than masking inside it.
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			if closeAt := strings.Index(sql[i+2:], "*/"); closeAt >= 0 {
				end := i + 2 + closeAt + 2
				b.WriteString(sql[i:end])
				i = end
				continue
			}
			b.WriteString(sql[i:])
			i = len(sql)

		case isSignedNumericLiteralStart(sql, i):
			j := scanSignedNumericLiteral(sql, i)
			// A digit run that runs straight into an identifier character was
			// never a literal (a quirky column name); copy it verbatim.
			if j < len(sql) && isIdentByte(sql[j]) {
				b.WriteByte(c)
				i++
				continue
			}
			b.WriteString("?n")
			i = j

		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// scanQuoted returns the index just past the token opened by quote q at sql[i],
// honouring backslash escapes (not inside backquotes) and doubled quotes. An
// unterminated token runs to the end of the input.
func scanQuoted(sql string, i int, q byte) int {
	j := i + 1
	for j < len(sql) {
		if sql[j] == '\\' && q != '`' {
			j += 2
			continue
		}
		if sql[j] == q {
			if j+1 < len(sql) && sql[j+1] == q {
				j += 2
				continue
			}
			return j + 1
		}
		j++
	}
	return len(sql)
}

func isIdentByte(c byte) bool {
	return c == '_' || c == '$' ||
		(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// isNumericLiteralStart reports whether a numeric literal begins at sql[i]. A
// digit that continues an identifier (the "8" in "utf8mb4") does not.
func isNumericLiteralStart(sql string, i int) bool {
	if sql[i] < '0' || sql[i] > '9' {
		return false
	}
	return i == 0 || !isIdentByte(sql[i-1])
}

// scanNumericLiteral returns the index just past the numeric literal at sql[i],
// covering hex (0x1F), decimals and exponents.
func scanNumericLiteral(sql string, i int) int {
	j := i
	if sql[j] == '0' && j+1 < len(sql) && (sql[j+1] == 'x' || sql[j+1] == 'X') {
		j += 2
		for j < len(sql) && isHexByte(sql[j]) {
			j++
		}
		return j
	}
	for j < len(sql) && sql[j] >= '0' && sql[j] <= '9' {
		j++
	}
	if j < len(sql) && sql[j] == '.' {
		j++
		for j < len(sql) && sql[j] >= '0' && sql[j] <= '9' {
			j++
		}
	}
	// Exponent, only when it is actually followed by digits.
	if j < len(sql) && (sql[j] == 'e' || sql[j] == 'E') {
		k := j + 1
		if k < len(sql) && (sql[k] == '+' || sql[k] == '-') {
			k++
		}
		if k < len(sql) && sql[k] >= '0' && sql[k] <= '9' {
			for k < len(sql) && sql[k] >= '0' && sql[k] <= '9' {
				k++
			}
			j = k
		}
	}
	return j
}

func isHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// isSessionControlStatement reports whether the statement configures the session
// rather than reading or writing rows. Its literal IS its meaning — "SET NAMES
// utf8mb4" and "SET NAMES latin1" do different things — so it is excluded from
// literal-drift matching.
func isSessionControlStatement(sql string) bool {
	s := strings.TrimLeft(sql, sqlWhitespace)
	return hasPrefixFold(s, "SET") && (len(s) == 3 || strings.ContainsRune(sqlWhitespace, rune(s[3])))
}

// isLineCommentAt reports whether a MySQL line comment starts at sql[i].
//
// "#" always starts one. "--" starts one only when followed by whitespace or
// end-of-input — bare "--x" is the double unary minus operator, so treating it
// as a comment would silently delete half an expression.
func isLineCommentAt(sql string, i int) bool {
	if sql[i] == '#' {
		return true
	}
	if sql[i] != '-' || i+1 >= len(sql) || sql[i+1] != '-' {
		return false
	}
	return i+2 >= len(sql) || strings.ContainsRune(sqlWhitespace, rune(sql[i+2]))
}

func skipSQLWhitespace(sql string, i int) int {
	for i < len(sql) && strings.ContainsRune(sqlWhitespace, rune(sql[i])) {
		i++
	}
	return i
}

// sqlStatementIdentity returns the text that identifies a statement for
// matching: the executable statement with every inert comment removed.
//
// A statement that is NOTHING but comments — Connector/J's "/* ping */" — has
// no executable body, and collapsing every such probe to the empty string would
// make them all interchangeable. Those keep their raw text.
func sqlStatementIdentity(query string) string {
	if query == "" {
		return ""
	}
	if query[0] > ' ' && query[0] < 0x80 && query[len(query)-1] > ' ' && query[len(query)-1] < 0x80 && !strings.ContainsAny(query, "/-#") {
		return query
	}
	if v, ok := stmtIdentityCache.Get(query); ok {
		return v
	}
	id := stripInertSQLComments(query)
	if id == "" {
		id = strings.TrimSpace(query)
	}
	if len(id) < len(query) && len(id) <= memoMaxBytes {
		// A part of the text, or a buffer the size of it (the strip's), would
		// hold the whole text for as long as the identity is kept: in this
		// cache, and as a key of the others. A longer identity is kept by
		// none (memoKeeps, querySigKey), so it is not copied.
		id = strings.Clone(id)
	}
	if memoKeeps(query, len(id)) {
		stmtIdentityCache.Add(query, id)
	}
	return id
}

// commonPrefixLen returns the length of the longest shared prefix of a and b.
// It is the closeness measure used to name the nearest recorded query in a
// mismatch report. It is a REPORTING signal only and never feeds the match
// score — two statements sharing a prefix are not thereby the same statement.
func commonPrefixLen(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

// parseSingleSystemVarRead parses "SELECT @@[session.|global.|local.]<var>" and
// returns the bare variable name (e.g. "transaction_isolation"). ok is false for
// anything that isn't a SINGLE bare variable read (multi-column, AS aliases,
// expressions, function calls) — so it only fires for the deterministic
// single-variable probes Connector/J issues at connection setup.
func parseSingleSystemVarRead(query string) (string, bool) {
	s := stripInertSQLComments(query)
	// Require the SELECT keyword followed by at least one whitespace character.
	// Match any whitespace (space, tab, CR, LF) rather than a single literal
	// space, so "SELECT\t@@x" is recognised too.
	const kw = "SELECT"
	if len(s) <= len(kw) || !strings.EqualFold(s[:len(kw)], kw) {
		return "", false
	}
	if !strings.ContainsRune(sqlWhitespace, rune(s[len(kw)])) {
		return "", false
	}
	rest := strings.TrimSpace(s[len(kw):])
	if !strings.HasPrefix(rest, "@@") {
		return "", false
	}
	rest = strings.TrimPrefix(rest, "@@")
	// Single variable only: reject multi-column / AS / expressions / calls.
	// The whitespace set matches sqlWhitespace used for the SELECT keyword check
	// above, \r included, so "SELECT @@a\r@@b" is rejected like its \n counterpart.
	if strings.ContainsAny(rest, ",()"+sqlWhitespace) {
		return "", false
	}
	if low := strings.ToLower(rest); strings.HasPrefix(low, "session.") {
		rest = rest[len("session."):]
	} else if strings.HasPrefix(low, "global.") {
		rest = rest[len("global."):]
	} else if strings.HasPrefix(low, "local.") {
		rest = rest[len("local."):]
	}
	// Trim the statement terminator plus ANY trailing whitespace, using the same
	// set as above: trimming only "; " left "\r" and "\t" attached to the returned
	// variable name, which then failed every lookup.
	rest = strings.TrimRight(rest, ";"+sqlWhitespace)
	if rest == "" {
		return "", false
	}
	return rest, true
}

// resolveVarFromProbe scans the mock pool for a recorded result set carrying a
// column whose label equals varName, returning the REAL recorded column
// definition, value, AND that result set's own terminator (so the caller can
// preserve the recorded server status flags rather than fabricating them).
//
// The connection-setup probe ("SELECT @@... AS <var>, ...") aliases every
// column to its bare variable name, so col.Name is normally the bare name; some
// probe forms omit the alias and leave the raw "@@<var>" label, so both are
// matched.
//
// Assumption: system variables read at connection setup (transaction_isolation,
// transaction_read_only, sql_mode, ...) are session-invariant, so the FIRST
// recorded result set carrying the column is authoritative. The pool is already
// ordered per-test, then session, then connection, so the most specific probe
// is consulted first. If a variable legitimately differed across connections
// this would return the first recorded value; that does not occur for the
// setup-probe variables this path serves.
func resolveVarFromProbe(pool []*models.Mock, varName string) (*mysql.ColumnDefinition41, mysql.ColumnEntry, *mysql.GenericResponse, bool) {
	for _, m := range pool {
		if m == nil {
			continue
		}
		for ri := range m.Spec.MySQLResponses {
			trs, ok := m.Spec.MySQLResponses[ri].PacketBundle.Message.(*mysql.TextResultSet)
			if !ok || len(trs.Rows) == 0 {
				continue
			}
			for ci, col := range trs.Columns {
				if col == nil || ci >= len(trs.Rows[0].Values) {
					continue
				}
				if strings.EqualFold(col.Name, varName) || strings.EqualFold(col.Name, "@@"+varName) {
					return col, trs.Rows[0].Values[ci], trs.FinalResponse, true
				}
			}
		}
	}
	return nil, mysql.ColumnEntry{}, nil, false
}

// fallbackOKReplacingEOFTerminator is the deprecate-EOF result-set terminator at
// sequence 4 used ONLY when the recorded probe carried no reusable terminator:
// 0xFE + affected_rows(0) + last_insert_id(0) +
// status_flags(SERVER_STATUS_AUTOCOMMIT=0x0002) + warnings(0).
var fallbackOKReplacingEOFTerminator = []byte{0x07, 0x00, 0x00, 0x04, 0xfe, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00}

// terminatorForSingleColumn returns the result-set terminator to emit for the
// synthesized single-column response. It PREFERS the probe's own recorded
// OK-replacing-EOF terminator (preserving the real recorded status flags,
// warnings and any session-state trailer), only rewriting its sequence-ID byte
// to 4 for the single-column framing — the terminator's structure is
// independent of column count, so this is valid. It falls back to a synthesized
// autocommit terminator only when the probe carried none or it was not an
// OK-replacing-EOF (e.g. a legacy plain EOF), so the status is honest when we
// have it and deterministic when we don't.
func terminatorForSingleColumn(probe *mysql.GenericResponse) *mysql.GenericResponse {
	if probe != nil && mysqlutils.IsOKReplacingEOF(probe.Data) {
		d := make([]byte, len(probe.Data))
		copy(d, probe.Data)
		d[3] = 0x04 // sequence ID of the terminator in a 1-column result set
		return &mysql.GenericResponse{Type: probe.Type, Data: d}
	}
	d := make([]byte, len(fallbackOKReplacingEOFTerminator))
	copy(d, fallbackOKReplacingEOFTerminator)
	return &mysql.GenericResponse{Type: "OK", Data: d}
}

// buildSessionVarResponse builds a single-column text result set carrying the
// recorded value of varName (from resolveVarFromProbe). It reuses the probe's
// real column definition (correct type/charset) and value, framed with the
// sequence IDs of a 1-column result set (col-count=1, column=2, row=3,
// OK-terminator=4). The wire encoder recomputes packet lengths from the encoded
// bodies, so only the sequence IDs must be set here. Returns nil when varName
// isn't present in any recorded result set (caller falls through to its normal
// no-match handling).
func buildSessionVarResponse(logger *zap.Logger, pool []*models.Mock, varName string, decodeCtx *wire.DecodeContext) *mysql.Response {
	// The single-column framing built below is the CLIENT_DEPRECATE_EOF form
	// (no intermediate EOF after the column; an OK-replacing-EOF terminator at
	// sequence 4). Every modern JVM MySQL driver (Connector/J 8.x, MariaDB
	// Connector/J) negotiates deprecate-EOF, which is the only case this
	// proxyless-JSSE path targets. If a connection did NOT negotiate it, DON'T
	// synthesize — fall through to normal no-match handling — rather than emit a
	// mis-sequenced result set. This keeps the fix from being wrong on a
	// non-deprecate-EOF driver instead of silently corrupting its framing.
	if decodeCtx == nil || !decodeCtx.DeprecateEOF() {
		if logger != nil {
			logger.Debug("session-variable resolver skipped: connection did not negotiate CLIENT_DEPRECATE_EOF",
				zap.String("var", varName))
		}
		return nil
	}
	col, val, probeTerminator, found := resolveVarFromProbe(pool, varName)
	if !found || col == nil {
		return nil
	}
	c := *col // copy; we only overwrite header/name, keeping the probe's type/charset/length
	c.Header = mysql.Header{SequenceID: 2}
	c.Name = varName
	c.OrgName = varName
	trs := &mysql.TextResultSet{
		ColumnCount:     1,
		Columns:         []*mysql.ColumnDefinition41{&c},
		EOFAfterColumns: nil, // CLIENT_DEPRECATE_EOF (Connector/J 8.x): no intermediate EOF
		Rows: []*mysql.TextRow{{
			Header: mysql.Header{SequenceID: 3},
			Values: []mysql.ColumnEntry{val},
		}},
		// Result-set terminator at sequence 4. Reuses the probe's own recorded
		// OK-replacing-EOF terminator (real status flags/warnings) when present,
		// falling back to a synthesized autocommit terminator otherwise.
		FinalResponse: terminatorForSingleColumn(probeTerminator),
	}
	if logger != nil {
		// The variable's name, not the value recorded for it.
		logger.Debug("built single-column session-variable result set",
			zap.String("var", varName))
	}
	return &mysql.Response{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{
				// Frames the FIRST sub-packet (column-count = 1 byte) at seq 1.
				Header: &mysql.Header{PayloadLength: 1, SequenceID: 1},
				Type:   mysql.StatusToString(mysql.OK), // cosmetic; encoder dispatches on Message type
			},
			Message: trs,
		},
	}
}

type preparedAt struct {
	id uint32
	at time.Time
}

type prepEvidenceIndex struct {
	handshakeAt map[string]time.Time
	preparedOn  map[string][]preparedAt
	prepMinAt   map[string][]time.Time
}

func precedesEvidence(evidence, exec time.Time) bool {
	return evidence.IsZero() || exec.IsZero() || !evidence.After(exec)
}

func earlierEvidence(a, b time.Time) time.Time {
	if a.IsZero() {
		return a
	}
	if b.IsZero() || b.Before(a) {
		return b
	}
	return a
}

// buildPrepEvidenceIndex indexes connection handshakes and prepared statement
// IDs with prefix-minimum timestamps for O(N log N) lost-statement queries.
func buildPrepEvidenceIndex(ctx context.Context, pool []*models.Mock) (*prepEvidenceIndex, error) {
	ev := &prepEvidenceIndex{
		handshakeAt: map[string]time.Time{},
		preparedOn:  map[string][]preparedAt{},
		prepMinAt:   map[string][]time.Time{},
	}
	for idx, m := range pool {
		if idx&0x3ff == 0 && ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if c, e, ok := recordedPrepEntry(m); ok {
			ev.preparedOn[c] = append(ev.preparedOn[c], preparedAt{e.statementID, m.Spec.ReqTimestampMock})
		}
		if c := m.Spec.Metadata["connID"]; m.Kind == models.MySQL && m.Spec.Metadata["type"] == "config" && c != "" {
			if at, seen := ev.handshakeAt[c]; !seen || m.Spec.ReqTimestampMock.Before(at) {
				ev.handshakeAt[c] = m.Spec.ReqTimestampMock
			}
		}
	}
	for c, ps := range ev.preparedOn {
		sort.Slice(ps, func(i, j int) bool { return ps[i].id < ps[j].id })
		mins := make([]time.Time, len(ps))
		cur := ps[0].at
		mins[0] = cur
		for i := 1; i < len(ps); i++ {
			cur = earlierEvidence(cur, ps[i].at)
			mins[i] = cur
		}
		ev.prepMinAt[c] = mins
	}
	return ev, nil
}

// findLost returns the subset of unknown COM_STMT_EXECUTE mocks whose
// connection holds a preceding handshake or a preceding PREPARE with a lower
// statement ID.
func (ev *prepEvidenceIndex) findLost(ctx context.Context, unknown []*models.Mock) ([]*models.Mock, error) {
	var out []*models.Mock
	for idx, m := range unknown {
		if idx&0x3ff == 0 && ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		c, x := m.Spec.Metadata["connID"], m.Spec.ReqTimestampMock
		if at, ok := ev.handshakeAt[c]; ok && precedesEvidence(at, x) {
			out = append(out, m)
			continue
		}
		ps := ev.preparedOn[c]
		if len(ps) == 0 {
			continue
		}
		mins := ev.prepMinAt[c]
		for _, r := range m.Spec.MySQLRequests {
			exec, _ := r.Message.(*mysql.StmtExecutePacket)
			if exec == nil {
				continue
			}
			pos := sort.Search(len(ps), func(i int) bool { return ps[i].id >= exec.StatementID }) - 1
			if pos >= 0 && precedesEvidence(mins[pos], x) {
				out = append(out, m)
				break
			}
		}
	}
	return out, nil
}

type lostStmtNoticeSlot struct{}

type mysqlPerSetNoticeState struct {
	noticed atomic.Bool
}

// noticeLostStatementOnce logs at most one Warn per test set when exact
// matching answers a COM_STMT_EXECUTE from a unique older recording whose
// prepared statement SQL was lost, and logs later serves at Debug.
func noticeLostStatementOnce(logger *zap.Logger, mockDb integrations.MockMemDb, mockName, liveQuery string) {
	if logger == nil {
		return
	}
	first := true
	if v, ok := integrations.Keep(mockDb, lostStmtNoticeSlot{}, func() any {
		return &mysqlPerSetNoticeState{}
	}); ok {
		if st, ok := v.(*mysqlPerSetNoticeState); ok {
			if st.noticed.CompareAndSwap(false, true) {
				integrations.WhenRestaged(mockDb, lostStmtNoticeSlot{}, func() {
					st.noticed.Store(false)
				})
				first = true
			} else {
				first = false
			}
		}
	}
	fields := []zap.Field{
		zap.String("mockName", mockName),
		zap.String("statement", sqlLogShape(liveQuery)),
	}
	if first {
		logger.Warn("mysql replay notice: served older recording whose prepared statement SQL was lost (unique exact-parameter fit in open test; reported once per test set)", fields...)
		return
	}
	if ce := logger.Check(zap.DebugLevel, "mysql replay: served older recording whose prepared statement SQL was lost"); ce != nil {
		ce.Write(fields...)
	}
}

// bindPreparedStmtResponse copies a StmtPrepareOkPacket response, assigns a
// fresh connection-local statement ID, and updates decodeCtx.PreparedStatements
// and decodeCtx.StmtIDToQuery so subsequent COM_STMT_EXECUTE / COM_STMT_CLOSE
// commands resolve the prepared SQL cleanly (including Door (b) repeats).
func bindPreparedStmtResponse(logger *zap.Logger, debugOn bool, req mysql.Request, resp *mysql.Response, decodeCtx *wire.DecodeContext) *mysql.Response {
	if resp == nil || req.Header == nil || req.Header.Type != mysql.CommandStatusToString(mysql.COM_STMT_PREPARE) {
		return resp
	}
	prepareOkResp, ok := resp.Message.(*mysql.StmtPrepareOkPacket)
	if !ok || prepareOkResp == nil || decodeCtx == nil {
		return resp
	}
	responseCopy := *resp
	originalStmtID := prepareOkResp.StatementID
	newStmtID := decodeCtx.NextStmtID
	decodeCtx.NextStmtID++

	prepareOkRespCopy := *prepareOkResp
	prepareOkRespCopy.StatementID = newStmtID
	responseCopy.Message = &prepareOkRespCopy

	if sp, ok := req.Message.(*mysql.StmtPreparePacket); ok && sp != nil {
		if decodeCtx.PreparedStatements == nil {
			decodeCtx.PreparedStatements = make(map[uint32]*mysql.StmtPrepareOkPacket)
		}
		if decodeCtx.StmtIDToQuery == nil {
			decodeCtx.StmtIDToQuery = make(map[uint32]string)
		}
		decodeCtx.PreparedStatements[prepareOkRespCopy.StatementID] = &prepareOkRespCopy
		decodeCtx.StmtIDToQuery[prepareOkRespCopy.StatementID] = sp.Query
		if debugOn && logger != nil {
			logger.Debug("Recorded runtime PREP mapping with new statement ID",
				zap.Uint32("original_stmt_id from mock ", originalStmtID),
				zap.Uint32("new_stmt_id", prepareOkRespCopy.StatementID),
				zap.String("query", sqlLogShape(sp.Query)))
		}
	}
	return &responseCopy
}

// mysqlSetAutocommitDirective parses a single-assignment SET statement turning
// autocommit off or on (such as "SET autocommit=0", "SET SESSION autocommit = 1",
// or "SET @@session.autocommit = OFF") so synthetic OK responses keep live
// connection transaction state accurate.
func mysqlSetAutocommitDirective(q string) (off bool, ok bool) {
	rest := strings.TrimSpace(strings.TrimRight(q, "; \t\r\n"))
	if !hasPrefixFold(rest, "SET ") {
		return false, false
	}
	rest = strings.TrimSpace(rest[4:])
	if strings.Contains(rest, ",") {
		return false, false
	}
	if hasPrefixFold(rest, "SESSION ") {
		rest = strings.TrimSpace(rest[8:])
	} else if hasPrefixFold(rest, "LOCAL ") {
		rest = strings.TrimSpace(rest[6:])
	}
	lhs, rhs, hasEq := strings.Cut(rest, "=")
	if !hasEq {
		return false, false
	}
	lhs = strings.ToLower(strings.TrimSpace(lhs))
	lhs = strings.TrimPrefix(lhs, "@@session.")
	lhs = strings.TrimPrefix(lhs, "@@local.")
	lhs = strings.TrimPrefix(lhs, "@@")
	lhs = strings.Trim(lhs, "`")
	if lhs != "autocommit" {
		return false, false
	}
	rhs = strings.ToLower(strings.Trim(strings.TrimSpace(rhs), "'\""))
	switch rhs {
	case "0", "off", "false":
		return true, true
	case "1", "on", "true":
		return false, true
	default:
		return false, false
	}
}

// findMySQLLegacyInitDBResponse scans the recorded MySQL set for an untagged-
// lifetime COM_INIT_DB recording whose recorded schema equals liveSchema.
func findMySQLLegacyInitDBResponse(mockDb integrations.MockMemDb, liveSchema string) *mysql.Response {
	if mockDb == nil {
		return nil
	}
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	var found *mysql.Response
	checkMock := func(m *models.Mock) bool {
		if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 {
			return false
		}
		if m.Spec.Metadata != nil && strings.TrimSpace(m.Spec.Metadata["lifetime"]) != "" {
			return false
		}
		for i := range m.Spec.MySQLRequests {
			if ep, ok := m.Spec.MySQLRequests[i].Message.(*mysql.InitDBPacket); ok && ep != nil {
				if ep.Schema == liveSchema {
					respCopy := m.Spec.MySQLResponses[0]
					found = &respCopy
					return true
				}
			}
		}
		return false
	}
	visitedSet := false
	if usedIdx, err := integrations.RangeRecordedSetByKeys(rootDb, models.MySQL, []string{mysqlConnInitDBKey}, func(_ string, load func() (*models.Mock, error)) bool {
		if m, err := load(); err == nil && checkMock(m) {
			return false
		}
		return true
	}); usedIdx && err == nil {
		visitedSet = true
	}
	if found == nil && !visitedSet {
		_, _ = integrations.RangeRecordedSet(rootDb, models.MySQL, func(_ string, load func() (*models.Mock, error)) bool {
			visitedSet = true
			if m, err := load(); err == nil && checkMock(m) {
				return false
			}
			return true
		})
	}
	if found == nil && !visitedSet {
		_, _ = integrations.RangeAllRecordedSet(rootDb, func(_ string, load func() (*models.Mock, error)) bool {
			if m, err := load(); err == nil && checkMock(m) {
				return false
			}
			return true
		})
	}
	return found
}

// isMySQLAtAppStart reports whether replay is strictly before the first test
// has started (RunPlace().Reached == 0) in an outside-of-test view. Note that
// ServeExactPool sets ExactServing()==true alongside OutsideTestView()==true,
// so we gate on OutsideTestView/IsOutsideTest and Reached==0 rather than
// !ExactServing.
func isMySQLAtAppStart(mockDb integrations.MockMemDb) bool {
	if mockDb == nil {
		return false
	}
	if !integrations.OutsideTestView(mockDb) && !integrations.IsOutsideTest(mockDb) {
		return false
	}
	if cr := integrations.MarkCallRound(mockDb); cr.Read() && !cr.BeforeFirstTest() {
		return false
	}
	if b, ok := mockDb.(integrations.BeforeFirstTestChecker); ok && !b.BeforeFirstTest() {
		return false
	}
	placer, ok := mockDb.(integrations.RunPlacer)
	if (!ok || placer == nil) && unwrapMySQLRootMockDb(mockDb) != nil {
		placer, ok = unwrapMySQLRootMockDb(mockDb).(integrations.RunPlacer)
	}
	if ok && placer != nil && placer.RunPlace().Reached > 0 {
		return false
	}
	return true
}

// tryMySQLAppStartRecordedSetMiss performs an exact app-start lookup across
// the staged set (including recordings kept on disk by exact staging) via the
// shared integrations.FindExactAppStartDiskMock helper, strictly following
// store recorded order before any RAM similarity or repeat-last fallback.
func tryMySQLAppStartRecordedSetMiss(
	ctx context.Context,
	logger *zap.Logger,
	req mysql.Request,
	mockDb integrations.MockMemDb,
	decodeCtx *wire.DecodeContext,
	served *servedRecording,
) (*mysql.Response, bool) {
	if req.Header == nil || !isMySQLAtAppStart(mockDb) {
		return nil, false
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, false
	}
	cmdType := req.Header.Type
	switch cmdType {
	case comQuery, comStmtPrepare, comStmtExecute,
		mysql.CommandStatusToString(mysql.COM_PING),
		mysql.CommandStatusToString(mysql.COM_STATISTICS),
		mysql.CommandStatusToString(mysql.COM_INIT_DB):
	default:
		return nil, false
	}

	var live liveQuery
	var livePrepNorm string
	var liveExec liveExecStatement
	liveStmtParams := -1
	var liveInitSchema string
	switch cmdType {
	case comQuery:
		if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
			live = liveQuery{identity: sqlStatementIdentity(qp.Query)}
		}
	case comStmtPrepare:
		if sp, _ := req.Message.(*mysql.StmtPreparePacket); sp != nil {
			livePrepNorm = sqlStatementIdentity(sp.Query)
		}
	case comStmtExecute:
		var liveStmtQuery string
		if ep, _ := req.Message.(*mysql.StmtExecutePacket); ep != nil && decodeCtx != nil {
			liveStmtQuery = decodeCtx.StmtIDToQuery[ep.StatementID]
			if prep := decodeCtx.PreparedStatements[ep.StatementID]; prep != nil {
				liveStmtParams = int(prep.NumParams)
			}
		}
		if liveStmtQuery == "" {
			liveStmtQuery = req.StoredQuery()
		}
		liveExec = liveExecStatement{
			query:           liveStmtQuery,
			identity:        sqlStatementIdentity(liveStmtQuery),
			readsAttributes: readsQueryAttributes(liveStmtQuery),
		}
	case mysql.CommandStatusToString(mysql.COM_INIT_DB):
		if ip, _ := req.Message.(*mysql.InitDBPacket); ip != nil {
			liveInitSchema = ip.Schema
		}
	}

	isWriteCmd := mysqlCommandIsWrite(req, decodeCtx)
	matchReqIdx := func(m *models.Mock) (int, bool) {
		if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 {
			return -1, false
		}
		if integrations.IsAppStartHidden(mockDb, m) {
			return -1, false
		}
		if m.TestModeInfo.Lifetime == models.LifetimePerTest && !m.TestModeInfo.LifetimeDerived {
			return -1, false
		}
		if isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) {
			return -1, false
		}
		if isWriteCmd && mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
			return -1, false
		}
		if (cmdType == comQuery || cmdType == comStmtExecute || cmdType == comStmtPrepare) &&
			mysqlOutsideAuthDiffers(mockDb, m, decodeCtx) {
			return -1, false
		}
		for i := range m.Spec.MySQLRequests {
			mr := &m.Spec.MySQLRequests[i]
			if mr.Header == nil || mr.Header.Type != cmdType {
				continue
			}
			switch cmdType {
			case comQuery:
				if ok, _, _ := matchQueryLive(logger, mr.PacketBundle, req.PacketBundle, &live, queryPacketText); ok {
					return i, true
				}
			case comStmtPrepare:
				if sp, _ := mr.Message.(*mysql.StmtPreparePacket); sp != nil && livePrepNorm != "" {
					if sqlStatementIdentity(sp.Query) == livePrepNorm {
						return i, true
					}
				}
			case comStmtExecute:
				expSQL := mr.StoredQuery()
				if expSQL == "" || liveExec.identity == "" {
					continue
				}
				if ok, _, _ := matchStmtExecuteLive(logger, mr.PacketBundle, req.PacketBundle, expSQL, liveExec, liveStmtParams, m.Name, nil); ok {
					return i, true
				}
			case mysql.CommandStatusToString(mysql.COM_INIT_DB):
				if ip, _ := mr.Message.(*mysql.InitDBPacket); ip != nil && ip.Schema == liveInitSchema {
					return i, true
				}
			default:
				return i, true
			}
		}
		return -1, false
	}

	if cmdType == comQuery || cmdType == comStmtExecute {
		startLiveID := live.identity
		if cmdType == comStmtExecute {
			startLiveID = liveExec.identity
		}
		if ssResp, ssOK := tryMySQLStartServe(ctx, logger, req, mockDb, decodeCtx, isWriteCmd, startLiveID, liveStmtParams, matchReqIdx, served); ssOK && ssResp != nil {
			return ssResp, true
		}
	}

	var keys []string
	if cmdType == comStmtExecute {
		keys, _, _ = mysqlColdCacheExactExecKeys(req, decodeCtx)
	} else {
		keys, _ = mysqlColdCacheRequestKeys(req, decodeCtx)
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	reqKey := ""
	if sum, keyOK := mysqlCommandKey(req, decodeCtx, liveDB, liveUser); keyOK {
		reqKey = hex.EncodeToString(sum[:])
	}

	matchedMock, err := integrations.FindExactAppStartDiskMock(mockDb, integrations.AppStartDiskLookup{
		Kind:               models.MySQL,
		Keys:               keys,
		RequestKey:         reqKey,
		Equal:              func(m *models.Mock) bool { _, ok := matchReqIdx(m); return ok },
		IsRead:             !isWriteCmd,
		RepeatWriteAtStart: false,
		RepeatWriteInGap:   true,
		Logger:             logger,
	})
	if err != nil {
		if logger != nil {
			logger.Debug("app-start disk lookup error ignored; falling back to in-memory matching", zap.Error(err))
		}
		return nil, false
	}
	if matchedMock == nil {
		return nil, false
	}
	reqIdx, _ := matchReqIdx(matchedMock)
	respIdx := 0
	if reqIdx >= 0 && reqIdx < len(matchedMock.Spec.MySQLResponses) {
		respIdx = reqIdx
	}
	respCopy := matchedMock.Spec.MySQLResponses[respIdx]
	if served != nil {
		*served = servedRecording{mock: matchedMock, own: false}
	}
	debugOn := logger != nil && logger.Core().Enabled(zap.DebugLevel)
	return bindPreparedStmtResponse(logger, debugOn, req, &respCopy, decodeCtx), true
}

// pickMySQLOutsideMaskedRead picks the first candidate not yet used in either
// outside ledger; when every candidate is used, it returns the latest used
// recording so outside polls advance 1, 2, 3, 3 instead of sticking on 1.
func pickMySQLOutsideMaskedRead(mockDb integrations.MockMemDb, cands []*models.Mock) *models.Mock {
	var lastUsed *models.Mock
	for _, c := range cands {
		if c == nil || len(c.Spec.MySQLResponses) == 0 {
			continue
		}
		if !isMySQLOutsideUsedByEitherLedger(mockDb, c.Name) {
			return c
		}
		if lastUsed == nil || !c.Spec.ReqTimestampMock.Before(lastUsed.Spec.ReqTimestampMock) {
			lastUsed = c
		}
	}
	return lastUsed
}

// mysqlQueryEqualAtUnmaskedPlaces reports whether recSQL and liveSQL have the
// same SQL skeleton and match at every literal that is not masked by nc.
func mysqlQueryEqualAtUnmaskedPlaces(recSQL, liveSQL, liveMasked string, nc *util.NoiseChecker) bool {
	if recSQL == liveSQL {
		return true
	}
	if nc == nil || liveMasked == "" || !maskedLiteralsEqual(recSQL, liveMasked) {
		return false
	}
	recLits, recOK := readSQLLiterals(recSQL)
	liveLits, liveOK := readSQLLiterals(liveSQL)
	if !recOK || !liveOK || len(recLits.parsed) != len(liveLits.parsed) {
		return false
	}
	for i, rl := range recLits.parsed {
		ll := liveLits.parsed[i]
		if rl == ll {
			continue
		}
		if nc.IsNoisy(rl) && maskedMySQLValueMatch(rl, ll) {
			continue
		}
		return false
	}
	return true
}
