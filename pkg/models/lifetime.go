package models

import (
	"os"
	"strings"
	"sync"
	"sync/atomic"
)

// Lifetime classifies how long a mock's usefulness extends and how the
// matcher should treat it. This is the single in-code source of truth for
// "is this mock per-test, reusable across tests, or scoped to one
// connection" — everything else (disk-layer kind-switch, Metadata["type"]
// reads inside matchers, IsConfigMock/IsReusable helpers) should eventually
// derive from this field.
//
// Lifetime is cached on TestModeInfo (not on Spec) so it stays a runtime
// concept and never touches the YAML wire format. Recorders continue to
// write Spec.Metadata["type"] verbatim; Lifetime is computed from that tag
// once at ingest and read at every match site.
//
// Migration contract (see docs/explanation/mock-lifetimes.md):
//
//   - zero value == LifetimePerTest is the correct default; a mock with no
//     tag and no kind-level legacy routing is per-test.
//   - LifetimeSession corresponds to Spec.Metadata["type"] == "config"
//     (the on-disk format is unchanged).
//   - LifetimeConnection corresponds to Spec.Metadata["type"] == "connection"
//     and requires Spec.Metadata["connID"] to be set. It is introduced to
//     make prepared-statement setup mocks (Postgres Parse, MySQL
//     COM_STMT_PREPARE) replay correctly under strict-window mode without
//     leaking across connections.
//
// Performance: the enum is a uint8, fits in an existing TestModeInfo cache
// line. Every `mock.TestModeInfo.Lifetime == LifetimeSession` compare is
// one instruction — materially cheaper than the `Spec.Metadata["type"]`
// map probe it replaces at hot-path read sites.
type Lifetime uint8

const (
	// LifetimePerTest: consumed on match; request-timestamp must fall
	// inside the outer test's window under strict-window mode. This is
	// the zero value and the safe default for any untagged mock.
	LifetimePerTest Lifetime = iota

	// LifetimeSession: reusable across every test in the session. Never
	// window-filtered. Produced by recorders for handshake/auth/SCRAM/
	// reflection/heartbeat traffic and session-affecting SQL like
	// SET/SHOW/RESET/DEALLOCATE.
	LifetimeSession

	// LifetimeConnection: reusable for the lifetime of a single client
	// connection (identified by Spec.Metadata["connID"]). Introduced to
	// let prepared-statement setup (Postgres Parse, MySQL
	// COM_STMT_PREPARE) replay correctly under strict-window mode —
	// the setup is neither per-test (executes reference it across test
	// boundaries) nor truly session (two connections may prepare
	// different SQL under colliding statement names). NOT window-
	// filtered; visibility is bounded by the connection's lifetime.
	LifetimeConnection
)

// String returns a human-readable label suitable for logs and telemetry.
func (l Lifetime) String() string {
	switch l {
	case LifetimeSession:
		return "session"
	case LifetimeConnection:
		return "connection"
	default:
		return "per-test"
	}
}

// ConsumeMode classifies how the matcher should consume a mock across repeated
// identical requests within one replay. Like Lifetime it is a runtime-only
// concept derived at ingest (see DeriveLifetime) and never touches the on-disk
// wire format, so changing it changes replay behaviour only — recorders and
// older replayers are unaffected.
type ConsumeMode uint8

const (
	// ConsumeReuse serves the same recorded response for every identical
	// request. This is the zero value and preserves the historical behaviour
	// for session/config/connection mocks (handshakes, auth, SET/SHOW,
	// prepared-statement setup) whose response does not advance across calls.
	ConsumeReuse ConsumeMode = iota

	// ConsumeCursorSaturate serves successive recorded responses in record
	// order for repeated identical requests (a per-key cursor), then saturates
	// on the last recorded response once the cursor passes the end. It makes a
	// stateful dependency sequence (a counter, a created-then-read row) replay
	// as 1,2,3 instead of 1,1,1 — closing a silent false pass — while a
	// fixture re-read past the recorded count keeps getting the last response
	// rather than a "no matching mock" miss. Applied to data-plane mocks
	// (DeriveLifetime rules #4/#5). At N=1 (a single recorded response, the
	// overwhelming case) it is byte-identical to ConsumeReuse.
	ConsumeCursorSaturate
)

// String returns a human-readable label suitable for logs and telemetry.
func (c ConsumeMode) String() string {
	switch c {
	case ConsumeCursorSaturate:
		return "cursor-saturate"
	default:
		return "reuse"
	}
}

// DeriveLifetime resolves a mock's runtime Lifetime from its on-disk
// metadata tag, with a legacy-format fallback for recordings captured
// before the tag convention was universally applied.
//
// Idempotency: safe to call more than once on the same mock. The
// several ingest paths (disk loader, syncMock.AddMock, agent.StoreMocks)
// all call it defensively so no single site becomes load-bearing.
// Two guards make re-derivation side-effect-free:
//   - The LifetimeDerived bool short-circuits the entire function on
//     the first byte, preventing any reclassification work.
//   - The legacy-kind-fallback counter is only incremented when an
//     untagged mock (tag == "") actually falls through to the kind-
//     switch branch, so even if LifetimeDerived were bypassed the
//     counter can't double-count a mock that was already routed by
//     its Metadata["type"] tag.
//
// Precedence (applied top-to-bottom; first match wins):
//  0. A window-bound kind (a connection failure) → LifetimePerTest; a mock
//     whose recorder stated its lifetime (MetadataLifetimeKey) → as stated,
//     and none of the rules below applies to it.
//  1. Kind == MySQL AND first request is a connection-alive command
//     with an input-independent response (COM_PING, COM_STATISTICS,
//     COM_DEBUG, COM_RESET_CONNECTION) → LifetimeSession. Applied
//     BEFORE the tag switch so an explicitly-tagged "mocks" mock from
//     the recorder is still promoted to session when semantically
//     reusable — this is how HikariCP startup COM_PING mocks survive
//     strict-window pre-filtering.
//     1a. The same, for any Kind + metadata combination an out-of-tree
//     parser declared through RegisterSessionReusable, unless the mock
//     is tagged "connection".
//  2. Spec.Metadata["type"] == "config"       → LifetimeSession
//  3. Spec.Metadata["type"] == "connection"   → LifetimeConnection
//     (requires non-empty connID; falls back to Session if missing).
//     3a. Kind == MySQL AND the mock's one request is a prepared statement's
//     lifecycle (COM_STMT_PREPARE, COM_STMT_CLOSE, COM_STMT_RESET), tagged
//     anything else or untagged → LifetimeConnection (Session with no
//     connID), as its recorder states it now. An untagged one increments
//     legacyKindFallbackFires, as rule 4 would have.
//  4. Untagged (tag == "") + kind in the legacy always-session list →
//     LifetimeSession. Increments legacyKindFallbackFires ONCE per
//     mock so the Phase-4 deletion gate can be measured accurately.
//  5. Lax-mode + non-canonical tag ("mocks" / "HTTP_CLIENT" / etc.) +
//     kind in the legacy always-session list → LifetimeSession.
//     Preserves pre-Phase-2 implicit reusability for data-plane mocks
//     under lax. Gated off when KEPLOY_STRICT_MOCK_WINDOW is set to an
//     enabling value so strict containment stays intact. Does NOT
//     increment legacyKindFallbackFires (the counter measures pre-tag
//     recordings, not tagged-but-lax-promoted ones). A MySQL data mock
//     keeps LifetimePerTest instead (laxFallbackKeepsPerTest, #4818).
//  6. Anything else                            → LifetimePerTest
//
// The kind-fallback preserves behaviour for recordings produced before
// recorders began tagging explicitly. The counter is the operator-
// visible signal (surfaced at replay completion); per-call logging is
// deliberately avoided because DeriveLifetime runs on every mock load.
//
// Last, a call declared shared (SetSessionCalls, keploy.yaml sessionCalls)
// that its recorder stated per-test is session: every test may be served it.
// A mock recorded before lifetimes were stated keeps the lifetime the rules
// above give it, declared or not.
func (m *Mock) DeriveLifetime() {
	// Idempotent short-circuit. LifetimeDerived is distinct from the
	// Lifetime field itself because LifetimePerTest IS the zero value
	// — without the bool, a PerTest classification is
	// indistinguishable from "never derived", and the heavy switch +
	// kind-fallback path would re-run on every ingest site (disk →
	// StoreMocks → syncMock). The bool also guards
	// legacyKindFallbackFires from double-counting when a mock passes
	// through multiple ingest paths.
	// Cache read-through validation before the LifetimeDerived short-circuit:
	// mocks gob-streamed from CLI to agent arrive with LifetimeDerived=true
	// while the unexported readThroughState starts at readThroughUnknown.
	if m.TestModeInfo.readThroughState == readThroughUnknown {
		m.cacheReadThroughState()
	}
	if m.TestModeInfo.LifetimeDerived {
		if m.TestModeInfo.messageDeliveryState == deliveryUnknown {
			m.cacheMessageDeliveryState()
		}
		return
	}
	m.derive(true)
	if m.TestModeInfo.messageDeliveryState == deliveryUnknown {
		m.cacheMessageDeliveryState()
	}
}

// RecordedAsState reports whether m is session or connection state by what
// its recording says of it: its type tag, its stated lifetime, its command, a
// declared session call. It leaves out what DeriveLifetime gives a mock that
// says nothing of its lifetime by its kind alone (an untagged or "mocks" HTTP,
// MySQL, Postgres, generic or DNS mock is session-lifetime unless
// KEPLOY_STRICT_MOCK_WINDOW is set): a recorder asks which mocks a test set it
// rolls over to must start with (the state a later test of the same
// connections and session needs), and a recording's every exchange is not
// that. m is not changed, and no fallback is counted.
func (m *Mock) RecordedAsState() bool {
	c := *m
	c.TestModeInfo = TestModeInfo{}
	c.deriveLifetimeOf(false, false)
	if c.TestModeInfo.Lifetime == LifetimePerTest && c.StatesLifetime() && declaredSessionCall(&c) {
		return true
	}
	return c.TestModeInfo.Lifetime != LifetimePerTest
}

// lifetimeOf is m's lifetime as DeriveLifetime gives it, without deriving m: a
// mock not derived yet is derived through a copy, which no fallback count
// counts (derive). One derived already is read as it is.
func lifetimeOf(m *Mock) Lifetime {
	if m.TestModeInfo.LifetimeDerived {
		return m.TestModeInfo.Lifetime
	}
	c := *m
	c.derive(false)
	return c.TestModeInfo.Lifetime
}

// LifetimeUnder is the lifetime DeriveLifetime gives m when rules are the
// declared session calls, whatever the process installed (SetSessionCalls):
// a tool that reads a set apart from any run (keploy's mock authoring) reads
// its lifetimes under that set's keploy.yaml. m itself is not derived, and
// no fallback count counts it.
func (m *Mock) LifetimeUnder(rules []SessionCallRule) Lifetime {
	c := *m
	c.deriveLifetime(false)
	if c.TestModeInfo.Lifetime == LifetimePerTest && c.StatesLifetime() && sessionCallsCover(rules, &c) {
		return LifetimeSession
	}
	return c.TestModeInfo.Lifetime
}

// derive is DeriveLifetime for a mock not derived yet. count says whether a
// pre-tag recording's kind fallback counts in legacyKindFallbackFires, which
// operators read as how many such mocks a replay loaded: false for a look at
// a mock that is not loaded to be served (StatefulSequenceKey).
func (m *Mock) derive(count bool) {
	m.deriveLifetime(count)
	if m.TestModeInfo.Lifetime == LifetimePerTest && m.StatesLifetime() && declaredSessionCall(m) {
		m.TestModeInfo.Lifetime = LifetimeSession
	}
}

// deriveLifetime is derive without the declared session calls.
func (m *Mock) deriveLifetime(count bool) { m.deriveLifetimeOf(count, true) }

// deriveLifetimeOf is deriveLifetime, with fallback false leaving out the
// lifetime a mock that says nothing of it is given by its kind alone
// (RecordedAsState).
func (m *Mock) deriveLifetimeOf(count, fallback bool) {
	defer func() { m.TestModeInfo.LifetimeDerived = true }()

	// A window-bound kind (a connection failure) is per-test whatever its tag,
	// kind or registered hook says: a failure recorded in one test must never
	// be served in another, and every reusable lifetime would do exactly that.
	// First, so no later rule can promote it.
	if WindowBound(m.Kind) {
		m.TestModeInfo.Lifetime = LifetimePerTest
		return
	}

	// A recorder that states each mock's lifetime itself (MetadataLifetimeKey)
	// is authoritative: none of the rules below, written for recordings that
	// predate it, applies. In particular the kind fallbacks (rules 4 and 5),
	// which make every HTTP, HTTP/2, MySQL and Generic data mock reusable
	// across tests, do not: a data mock it states per-test is served to its
	// own test only.
	//
	// A stated per-test HTTP mock is still the data of a stateful dependency
	// whose repeated identical requests advance through their recorded
	// responses (a counter, a created-then-read row): it keeps the
	// cursor+saturate consumption, within the pool of the test it was
	// recorded in. The lifetime decides which test may be served a
	// recording; the cursor decides how its repeats are served.
	if lt, ok := statedLifetime(m); ok {
		m.TestModeInfo.Lifetime = lt
		if lt == LifetimePerTest && m.Kind == HTTP {
			m.TestModeInfo.Consume = ConsumeCursorSaturate
		}
		return
	}

	// Protocol-specific override that runs BEFORE the tag-based
	// classification. A small allowlist of MySQL command-phase packet
	// types have input-independent responses (COM_PING → OK,
	// COM_STATISTICS → stats blob, COM_DEBUG → server-side no-op,
	// COM_RESET_CONNECTION → OK) and are typically recorded at app
	// startup (JDBC / HikariCP pool warm-up) BEFORE any test window
	// begins. Without this override they'd be tagged "mocks" (per-
	// test) by the recorder → strict-window pre-filter drops them →
	// replay fails at connection init with "no matching mock". The
	// promotion keeps the on-disk tag unchanged (backward compatible
	// with older replayers) but steers the in-memory routing so the
	// mock lands in the session pool here.
	//
	// Deliberately narrow: only the four commands whose response we
	// know is input-independent. COM_QUERY / COM_INIT_DB /
	// COM_CHANGE_USER / COM_SET_OPTION all depend on input and must
	// stay per-test.
	if m.Kind == MySQL && mysqlIsSessionReusableCommand(m) {
		m.TestModeInfo.Lifetime = LifetimeSession
		return
	}
	tag := ""
	if m.Spec.Metadata != nil {
		tag = m.Spec.Metadata["type"]
	}
	// The same promotion for out-of-tree kinds, declared through
	// RegisterSessionReusable. A "connection" tag is left to the switch below:
	// connection scope is already reusable, and session scope would serve the
	// mock to other connections.
	if tag != "connection" && sessionReusableHooks.match(m) {
		m.TestModeInfo.Lifetime = LifetimeSession
		return
	}
	switch tag {
	case "config":
		m.TestModeInfo.Lifetime = LifetimeSession
		return
	case "connection":
		// LifetimeConnection requires a non-empty connID so the
		// per-connID pool lookup (GetConnectionMocks) has a stable
		// key. A mock tagged "connection" without a connID is
		// malformed — fall through to session semantics (still
		// reusable, just not connection-scoped) rather than
		// promoting it to per-test (which would be consumed on
		// first match and break replay for the paired execute).
		if m.Spec.Metadata["connID"] != "" {
			m.TestModeInfo.Lifetime = LifetimeConnection
			return
		}
		m.TestModeInfo.Lifetime = LifetimeSession
		return
	}
	// A prepared statement's lifecycle (COM_STMT_PREPARE, COM_STMT_CLOSE,
	// COM_STMT_RESET) belongs to the connection it was recorded on, and a
	// statement the app prepares when it starts is executed in any test. The
	// MySQL recorder tags a PREPARE "connection" since #4073 (2026-04-19),
	// which the switch above reads, and since v3.6.128 states the lifetime
	// of all three as their connection's (statedLifetime, at the top). A
	// recording from before says neither for CLOSE and RESET, nor, before
	// #4073, for PREPARE: they are tagged "mocks", or untagged. The kind
	// fallbacks below made a PREPARE a session mock (untagged, or "mocks"
	// under lax), whose statement no EXECUTE can look up by its recorded
	// connection, or a per-test one ("mocks" under the strict window,
	// KEPLOY_STRICT_MOCK_WINDOW=1), on disk: one the app sends at start
	// but that was recorded at or after the first test was then staged
	// nowhere (#4819), and was answered with a synthesized PREPARE_OK (no
	// columns, every parameter a BLOB). Each takes the lifetime the
	// recorder states now: its recorded connection's, or the session's
	// when it names none (rule 3a).
	if m.IsMySQLStatementLifecycle() {
		if tag == "" && count {
			atomic.AddUint64(&legacyKindFallbackFires, 1)
		}
		if m.Spec.Metadata["connID"] != "" {
			m.TestModeInfo.Lifetime = LifetimeConnection
			return
		}
		m.TestModeInfo.Lifetime = LifetimeSession
		return
	}
	// Kind-based fallback for UN-TAGGED mocks only. Pre-tag recordings
	// relied on the kind-switch in pkg/platform/yaml/mockdb/db.go to
	// route everything HTTP/HTTP2/MySQL/Postgres/PostgresV2/Generic
	// /DNS to the "config" pool. Emulate that here so the Lifetime field
	// has a defensible value for those recordings.
	//
	// CRITICAL: this fallback fires ONLY when tag == "" (no type
	// metadata present). Explicit non-empty tags that aren't
	// "config"/"connection" — e.g. the Postgres/MySQL recorders emit
	// "mocks" for per-test captures — are authoritative and must be
	// honoured as LifetimePerTest. Treating an explicit "mocks" tag as
	// a fallthrough to kind-fallback would wrongly promote per-test
	// mocks to LifetimeSession for the listed kinds, breaking the
	// entire per-test routing story.
	//
	// Observability: the LegacyKindFallbackFires counter tracks this
	// branch — it is surfaced at replay completion so operators can
	// tell whether pre-tag recordings are still in the wild. Non-zero
	// is EXPECTED for HTTP/Generic where recorders don't classify
	// lifetime at record time; it's a diagnostic, not an alarm. We
	// deliberately avoid per-call logging because DeriveLifetime runs
	// on every mock load.
	if fallback && tag == "" && kindsWithImplicitSessionLifetime(m.Kind) {
		m.TestModeInfo.Lifetime = LifetimeSession
		// Data-plane mocks promoted to session here are the ones whose repeated
		// identical requests must advance through the recorded responses (a
		// counter, a created-then-read row) instead of replaying the first one
		// forever. Mark them for cursor+saturate consumption; the matcher acts
		// on this only when stateful mocks are enabled (the default).
		if kindSupportsCursor(m.Kind) {
			m.TestModeInfo.Consume = ConsumeCursorSaturate
		}
		if count {
			atomic.AddUint64(&legacyKindFallbackFires, 1)
		}
		return
	}

	// Lax-mode preservation of pre-Phase-2 behaviour. Pre-my-PR
	// keploy had NO distinction between tag="" and tag="mocks" for
	// kind-fallback — everything MySQL/Postgres/Generic/... got
	// promoted to session regardless of on-disk tag. That made
	// data-plane mocks reusable across tests, which apps like the
	// fuzzer (1000+ queries per session) and ORM-based apps
	// (fixture-row re-reads from every test) depended on.
	//
	// Under strict mode we correctly tightened the gate to tag==""
	// — tagged "mocks" mocks are honoured as per-test and get
	// consumed on match inside their window. Under lax mode that
	// tightening has no upside (no window filter to evade) and
	// causes mock depletion in long-session apps.
	//
	// Mirror the pre-PR byte-for-byte: under lax, also apply the
	// kind-based session fallback for any non-canonical tag when
	// the kind is in the implicit-session list. Strict mode takes
	// the narrow path above and returns before reaching here.
	if fallback && !laxKindFallbackDisabled() && kindsWithImplicitSessionLifetime(m.Kind) && !laxFallbackKeepsPerTest(m) {
		m.TestModeInfo.Lifetime = LifetimeSession
		// Same rationale as the untagged branch above: a non-canonical tag on a
		// data-plane kind under lax mode is still a data mock whose repeated
		// requests must advance, not reuse the first response.
		if kindSupportsCursor(m.Kind) {
			m.TestModeInfo.Consume = ConsumeCursorSaturate
		}
		return
	}
	m.TestModeInfo.Lifetime = LifetimePerTest
}

// laxFallbackKeepsPerTest reports whether m keeps the per-test lifetime the
// tag switch left it, instead of being promoted to the session pool by the lax
// kind fallback (rule 5). It is true for MySQL data mocks: session mocks are
// resident for the whole replay (they travel in the stream's unfiltered
// section), so promoting every legacy result set there makes the agent's
// memory grow with the length of the recording, and a long one can OOM it
// before the app starts (#4818). As per-test mocks, they are parked on the
// agent's on-disk store and loaded for their own test window.
//
// What is safe to reuse is decided before this: an input-independent command
// (COM_PING, COM_STATISTICS, COM_DEBUG, COM_RESET_CONNECTION) is session, a
// prepared statement's lifecycle is its connection's, and a config/connection
// tag returned at the switch above. An untagged mock takes rule 4 first and
// keeps the older fallback, so recordings made before the tag convention
// derive as they did.
//
// HTTP and HTTP/2 data mocks are not demoted here: HTTP's large response
// bodies already spill out of the resident pool (DiskMocks), and HTTP/2's
// matcher lives outside this repository and reads only the session tier, so a
// per-test HTTP/2 mock would be unreachable until that matcher reads the
// per-test tier first.
func laxFallbackKeepsPerTest(m *Mock) bool {
	return m.Kind == MySQL
}

// kindSupportsCursor reports whether a data-plane kind's repeated identical
// requests should be served as a record-ordered cursor (ConsumeCursorSaturate)
// rather than reused. It is the cursor-eligible subset of
// kindsWithImplicitSessionLifetime: DNS is excluded because resolution order is
// non-deterministic, so cursoring it would make replay depend on an ordering
// the application never guarantees (the AssertDependencies path excludes DNS for
// the same reason).
func kindSupportsCursor(k Kind) bool {
	return k != DNS && kindsWithImplicitSessionLifetime(k)
}

// laxKindFallbackDisabled reports whether strict mode is forcing the
// DeriveLifetime kind-fallback to stay narrow (tag=="" only). When
// this returns false (no KEPLOY_STRICT_MOCK_WINDOW env override set),
// any non-canonical tag on a kind in kindsWithImplicitSessionLifetime
// also falls through to session — preserving pre-Phase-2 byte-for-
// byte behaviour for older recordings.
//
// Scope: this env-only gate controls ONE specific behaviour — the
// lax-mode promotion of explicitly-tagged non-canonical mocks (e.g.
// MySQL "mocks" tag on COM_INIT_DB) to LifetimeSession. It is
// intentionally NOT tied to config.Test.StrictMockWindow because:
//
//  1. pkg/models cannot import pkg (would create a cycle); reading the
//     env var is the only process-wide signal available here without
//     an upward dependency flip.
//  2. DeriveLifetime runs at disk-load time — often before the agent
//     has parsed keploy.yaml into runnable form — so a config value
//     isn't yet available at the call site.
//  3. The env var's enabling values (1/true/on/yes) already short-
//     circuit strictWindowEnabled() ahead of the per-call flag, so
//     honouring the env here is consistent with the process-wide
//     precedence declared in pkg/util.go's strictWindowEnabled.
//
// Users who enable strict mode via config alone (strictMockWindow:
// true, no env var) still get strict filtering at the agent-level
// filter (filterByTimeStamp / FilterPerTestAndLaxPromoted), which
// runs after config parse and honours StrictMockWindow. They do NOT
// additionally disable this disk-load lax-kind-fallback — which is a
// deliberate no-op: without the fallback, legitimately untagged
// pre-Phase-2 recordings would route to LifetimePerTest and be
// strict-filtered twice in a row, double-penalising users who ship
// strict=true before their recordings are re-captured under the new
// classification coverage. Set KEPLOY_STRICT_MOCK_WINDOW=1 in env to
// disable the fallback if you need the stricter behaviour from
// disk-load time onwards.
//
// The env parse is cached at package init (laxKindFallbackDisabledCache)
// since DeriveLifetime runs once per mock on large pools and re-
// parsing os.Getenv every call is avoidable overhead.
func laxKindFallbackDisabled() bool {
	return laxKindFallbackDisabledCache
}

// laxKindFallbackDisabledCache snapshots KEPLOY_STRICT_MOCK_WINDOW at
// package init. Processes that change the env after startup will not
// see the update; none of keploy's callers rely on that dynamic, and
// matching strictWindowEnvOverride's startup-read semantics keeps the
// two gates in sync.
var laxKindFallbackDisabledCache = func() bool {
	v := os.Getenv("KEPLOY_STRICT_MOCK_WINDOW")
	if v == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}()

// legacyKindFallbackFires counts how many times DeriveLifetime has fallen
// back to kind-based inference because a recording lacked an explicit
// Metadata["type"] tag: rule 4's session inference, and rule 3a's
// connection inference for an untagged MySQL statement's lifecycle. Exposed
// via LegacyKindFallbackFires() for telemetry — when this stays at zero for
// a full release cycle, the kind fallback (and the compat branch that reads
// it) can be deleted.
var legacyKindFallbackFires uint64

// LegacyKindFallbackFires returns the number of times DeriveLifetime
// inferred a lifetime from mock.Kind because Spec.Metadata["type"] was
// missing/empty, not because an explicit tag resolved it: LifetimeSession
// by kind (rule 4), or LifetimeConnection for an untagged MySQL statement's
// lifecycle (rule 3a). Non-zero values mean untagged mocks reached the
// kind-based inference branch. Interpretation:
//   - For Kinds whose recorder does NOT yet classify lifetime at
//     record time (currently HTTP and Generic), non-zero is EXPECTED
//     even for newly recorded sessions — those recorders do not emit
//     a type tag for per-test mocks.
//   - For Kinds whose recorder DOES classify (MySQL, Postgres, etc.),
//     non-zero implies recordings predating the tag convention. Once
//     every remaining Kind classifies at record time, this counter
//     becoming zero for a release cycle is the signal to delete the
//     fallback.
func LegacyKindFallbackFires() uint64 {
	return atomic.LoadUint64(&legacyKindFallbackFires)
}

// kindsWithImplicitSessionLifetime returns true for Kinds whose
// un-tagged mocks should be treated as session-lifetime. This is NOT
// a legacy/compat shim that's going away soon — HTTP and Generic
// recorders do not (and cannot, generically) classify each mock's
// lifetime at record time, so un-tagged mocks from those protocols
// have always been implicitly session-reusable. The fallback here
// preserves that semantic explicitly.
//
// The set matches the pre-unification disk-layer kind-switch
// byte-for-byte so every pre-tag recording replays identically.
// Additions need per-protocol justification: "un-tagged mocks of
// this kind should always be session"; the right fix for a
// newly-observed per-test use case of a listed kind is to tag at
// record time (via a protocol-specific classifier like
// the MySQL recorder's type=mocks/config/connection tags).
//
// Out-of-tree parsers (Enterprise Redis / Kafka / HBase) do NOT get
// added here. Their recorders already stamp type=config / mocks /
// connection at record time, so DeriveLifetime's tag-based switch
// routes them correctly without a kind-fallback. Listing them here
// would additionally fire the lax-mode promotion below for their
// explicitly-tagged "mocks" captures and wrongly route those to
// the session pool — which breaks the per-test consumption the
// matcher depends on (observed in the kafka-ecommerce e2e as
// dataMocksConsumed=0 when tagged Kafka Produce mocks were force-
// promoted to session).
//
// The LegacyKindFallbackFires counter still tracks uses for
// observability, but non-zero fires are EXPECTED for HTTP/Generic
// recordings.
func kindsWithImplicitSessionLifetime(k Kind) bool {
	switch k {
	case HTTP, HTTP2, MySQL, Postgres, PostgresV2, GENERIC, DNS:
		return true
	}
	return false
}

// mysqlIsSessionReusableCommand returns true when a MySQL mock
// represents a single connection-alive command whose response is
// input-independent. These are safe to route into the session pool
// regardless of the recorder's on-disk tag because the recorded
// response matches any client's same-command invocation.
//
// The set is deliberately narrow — matches the matcher-side
// isSessionReusableCommandMock helper. Commands NOT listed here
// (COM_QUERY, COM_INIT_DB, COM_CHANGE_USER, COM_SET_OPTION) depend
// on input and must stay per-test.
//
// The check uses the packet Header.Type string so the models package
// doesn't need to import the mysql wire package.
func mysqlIsSessionReusableCommand(m *Mock) bool {
	if m != nil && m.onDisk != nil {
		return m.onDisk.mysqlSessionReusable
	}
	if m == nil || len(m.Spec.MySQLRequests) != 1 {
		return false
	}
	hdr := m.Spec.MySQLRequests[0].PacketBundle.Header
	if hdr == nil {
		return false
	}
	return IsMySQLSessionReusableCommandType(hdr.Type)
}

// IsMySQLStatementLifecycle reports whether m is a MySQL mock of one command
// of a prepared statement's lifecycle (IsMySQLStatementLifecycleCommandType),
// recorded alone.
func (m *Mock) IsMySQLStatementLifecycle() bool {
	if m != nil && m.onDisk != nil {
		return m.onDisk.mysqlStatementLifecycle
	}
	if m == nil || m.Kind != MySQL || len(m.Spec.MySQLRequests) != 1 {
		return false
	}
	hdr := m.Spec.MySQLRequests[0].PacketBundle.Header
	return hdr != nil && IsMySQLStatementLifecycleCommandType(hdr.Type)
}

// IsMySQLStatementLifecycleCommandType reports whether a MySQL command type is
// one of a prepared statement's lifecycle: COM_STMT_PREPARE, COM_STMT_CLOSE or
// COM_STMT_RESET, whose mocks are their connection's.
func IsMySQLStatementLifecycleCommandType(cmdType string) bool {
	switch cmdType {
	case "COM_STMT_PREPARE", "COM_STMT_CLOSE", "COM_STMT_RESET":
		return true
	}
	return false
}

// MetadataLifetimeKey is the Spec.Metadata key in which a recorder states the
// lifetime of each mock it records, with one of the MetadataLifetime* values.
// A mock that carries it was recorded by a recorder that classifies every mock
// it records, and DeriveLifetime takes its value as given (statedLifetime);
// a mock without it predates that recorder, and keeps the classification it
// always had. The key is additive: Spec.Metadata["type"] keeps the value
// older replayers read.
const MetadataLifetimeKey = "lifetime"

// MetadataCuratedReadOnlyKey is the lasting Spec.Metadata marker written by
// two-pass auto-replay curation when a read-only mock is re-classed for
// session-wide sharing (CuratedBackgroundRule). Preserved verbatim on disk by
// YAML/JSON mock writers so DiskMocks WindowKeyExtractors can identify
// evictable read-only curated data mocks while keeping handshakes, auth, and
// non-curated session mocks unconditionally pinned resident.
const MetadataCuratedReadOnlyKey = "keploy_curated_readonly"

// IsCuratedReadOnlyMock reports whether m carries the lasting read-only
// curated-background marker written at curation time (exact value "true").
func IsCuratedReadOnlyMock(m *Mock) bool {
	if m == nil || len(m.Spec.Metadata) == 0 {
		return false
	}
	return m.Spec.Metadata[MetadataCuratedReadOnlyKey] == "true"
}

// CanServeCuratedAsSession reports whether a curated-background mock is safe
// to promote to session-wide sharing or reuse across test windows: it must
// carry the read-only curation marker (IsCuratedReadOnlyMock) and must not be
// a broker message delivery (IsMessageDelivery). Fails closed otherwise.
func CanServeCuratedAsSession(m *Mock) bool {
	return IsCuratedReadOnlyMock(m) && !IsMessageDelivery(m)
}

// The values of MetadataLifetimeKey.
const (
	// MetadataLifetimePerTest: data of the test it was recorded in.
	MetadataLifetimePerTest = "perTest"
	// MetadataLifetimeSession: reusable in every test (handshakes, auth,
	// connection-independent shared traffic).
	MetadataLifetimeSession = "session"
	// MetadataLifetimeConnection: reusable on the connection it was recorded
	// on (Spec.Metadata["connID"]), as a prepared statement is.
	MetadataLifetimeConnection = "connection"
)

// MetadataBodyDigestsKey is the Spec.Metadata key under which the HTTP
// recorder notes which of a response's digest headers (an ETag, Content-MD5,
// a Digest, an AWS checksum) its body matched as the server sent it
// (bodydigest.Note). A replay recomputes exactly those over the body it sends
// (bodydigest.Apply): a body obfuscation or encryption rewrote, or keploy
// compresses again, is not the one the server computed them over, and a
// client that checks one refuses the response.
const MetadataBodyDigestsKey = "bodyDigests"

// StatesLifetime reports whether m's recorder stated its lifetime
// (MetadataLifetimeKey) with a value DeriveLifetime takes as given.
func (m *Mock) StatesLifetime() bool {
	_, ok := statedLifetime(m)
	return ok
}

// ReusableByStatementOnly reports whether m is session or connection lifetime
// only because its recorder stated so (MetadataLifetimeKey), where its type
// tag and its command would make it per-test: a MySQL SET, BEGIN or COMMIT,
// or a prepared statement's CLOSE or RESET, tagged "mocks". A recording
// attributes such a mock as it did before lifetimes were stated (owned by the
// test whose window holds it, mapped to that test, pruned with a duplicate
// request's); the statement decides how a replay serves it.
func (m *Mock) ReusableByStatementOnly() bool {
	lt, ok := statedLifetime(m)
	if !ok || lt == LifetimePerTest {
		return false
	}
	switch m.Spec.Metadata["type"] {
	case "config", "connection":
		return false
	}
	return !(m.Kind == MySQL && mysqlIsSessionReusableCommand(m))
}

// statedLifetime is the lifetime m's recorder stated (MetadataLifetimeKey),
// and whether it stated a known one. A connection lifetime with no connID to
// scope it to is served as session, as a "connection" type tag is, and a
// per-test one on a mock tagged "config" as session, as the tag is.
//
// Only the kinds whose recorders state it this way are read: HTTP, HTTP/2 and
// MySQL. The Postgres v3 recorder writes the same key for its own replayer,
// which reads it to build its tiers, and DeriveLifetime derives a Postgres
// mock from its type tag, as it always did.
func statedLifetime(m *Mock) (Lifetime, bool) {
	if m.Spec.Metadata == nil {
		return LifetimePerTest, false
	}
	switch m.Kind {
	case HTTP, HTTP2, MySQL:
	default:
		return LifetimePerTest, false
	}
	switch m.Spec.Metadata[MetadataLifetimeKey] {
	case MetadataLifetimePerTest:
		// A config mock is reusable, whatever the recorder stated. No HTTP,
		// HTTP/2 or MySQL recorder states one per-test (each states its
		// config mocks session), so for these kinds the pair comes only from
		// a post-record hook that tagged a recorded exchange config after its
		// recorder stated it per-test: enterprise's SQS hook did so to its
		// GetQueueUrl, GetQueueAttributes, ListQueues and
		// ChangeMessageVisibility calls, whose recordings were then served to
		// no test but their own. The Generic recorder does state its config
		// exchanges per-test (generic.exchangeLifetime), one reason GENERIC
		// is not read here.
		if m.Spec.Metadata["type"] == "config" {
			return LifetimeSession, true
		}
		return LifetimePerTest, true
	case MetadataLifetimeSession:
		return LifetimeSession, true
	case MetadataLifetimeConnection:
		if m.Spec.Metadata["connID"] != "" {
			return LifetimeConnection, true
		}
		return LifetimeSession, true
	}
	return LifetimePerTest, false
}

// IsMySQLSessionReusableCommandType reports whether a MySQL command
// packet type (the wire Header.Type string, e.g. "COM_PING") is a
// connection-alive command whose response is input-independent and
// therefore safe to treat as session-scoped regardless of the on-disk
// "mocks" tag. It is the single source of truth shared by
// DeriveLifetime's rule #1 (replay/disk-load ingest) and the MySQL
// recorders (record.go / record_v2.go), which must stamp
// LifetimeSession for these at emit time — otherwise, with
// LifetimeDerived=true pinning the per-test classification, a keepalive
// fired between test windows is window-filtered and stale-dropped
// during recording and never makes it to disk.
//
// Deliberately narrow — COM_QUERY/COM_INIT_DB/COM_CHANGE_USER/
// COM_SET_OPTION depend on input and must stay per-test.
func IsMySQLSessionReusableCommandType(cmdType string) bool {
	switch cmdType {
	case "COM_PING", "COM_STATISTICS", "COM_DEBUG", "COM_RESET_CONNECTION":
		return true
	}
	return false
}

// RegisterSessionReusable declares that the mocks of kind for which isReusable
// returns true are session-reusable, even though their recorder tagged them
// "mocks" (or left them untagged). DeriveLifetime then classifies them as
// LifetimeSession, exactly as it already does for MySQL's connection-alive
// commands. The on-disk tag is not changed, so older replayers keep reading the
// recording as they always did.
//
// This is the hook for out-of-tree parsers, which cannot add their commands to
// mysqlIsSessionReusableCommand. Its typical use is a protocol whose setup
// exchange is answered the same way for any caller and is replayed by a cursor
// over the recorded answers, not consumed once per test — for example a
// message-broker PRODUCER or SUBSCRIBE handshake, which a client re-sends on
// every reconnect.
//
// isReusable is called on every mock of kind at ingest, so it must be cheap,
// must look at the mock alone (its Kind and Spec.Metadata), and must not keep
// the pointer. Call RegisterSessionReusable from an init function: a mock
// derived before the registration keeps the lifetime it was derived with.
// Several registrations for one kind are OR-ed. A nil isReusable is ignored.
//
// A mock the recorder tagged "connection" keeps LifetimeConnection: a
// connection-scoped mock is already reusable, and promoting it would let it be
// served to other connections.
func RegisterSessionReusable(kind Kind, isReusable func(*Mock) bool) {
	sessionReusableHooks.add(kind, isReusable)
}

// sessionReusableHooks holds the RegisterSessionReusable predicates.
var sessionReusableHooks mockPredicates

// mockPredicates is a per-kind registry of predicates on a single mock. Reads
// are lock-free (DeriveLifetime runs once per mock on every ingest path);
// registration copies the map, which is fine because it happens at init.
type mockPredicates struct {
	mu     sync.Mutex // serialises writers only
	nextID uint64
	byKnd  atomic.Pointer[map[Kind][]mockPredicate]
}

type mockPredicate struct {
	id uint64
	fn func(*Mock) bool
}

// add registers fn for kind and returns a function that removes exactly this
// registration.
func (r *mockPredicates) add(kind Kind, fn func(*Mock) bool) (remove func()) {
	if fn == nil {
		return func() {}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextID++
	id := r.nextID
	r.storeLocked(func(next map[Kind][]mockPredicate) {
		next[kind] = append(next[kind], mockPredicate{id: id, fn: fn})
	})
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.storeLocked(func(next map[Kind][]mockPredicate) {
			kept := next[kind][:0]
			for _, p := range next[kind] {
				if p.id != id {
					kept = append(kept, p)
				}
			}
			if len(kept) == 0 {
				delete(next, kind)
				return
			}
			next[kind] = kept
		})
	}
}

// storeLocked publishes a modified copy of the map. Caller holds mu.
func (r *mockPredicates) storeLocked(edit func(map[Kind][]mockPredicate)) {
	next := make(map[Kind][]mockPredicate)
	if cur := r.byKnd.Load(); cur != nil {
		for k, ps := range *cur {
			next[k] = append([]mockPredicate(nil), ps...)
		}
	}
	edit(next)
	r.byKnd.Store(&next)
	mockRulesChanged()
}

// match reports whether any predicate registered for m.Kind accepts m.
func (r *mockPredicates) match(m *Mock) bool {
	if m == nil {
		return false
	}
	if m.onDisk != nil {
		return m.onDisk.matched&predicateBit(r) != 0
	}
	cur := r.byKnd.Load()
	if cur == nil {
		return false
	}
	for _, p := range (*cur)[m.Kind] {
		if p.fn(m) {
			return true
		}
	}
	return false
}

// hasKind reports whether any predicate is registered for kind.
func (r *mockPredicates) hasKind(kind Kind) bool {
	cur := r.byKnd.Load()
	return cur != nil && len((*cur)[kind]) > 0
}

// any reports whether any predicate is registered at all.
func (r *mockPredicates) any() bool {
	cur := r.byKnd.Load()
	return cur != nil && len(*cur) > 0
}

// reset drops every registration. Tests only.
func (r *mockPredicates) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byKnd.Store(nil)
}
