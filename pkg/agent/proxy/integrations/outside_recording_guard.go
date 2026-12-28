package integrations

import (
	"bytes"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// OutsideEveryTestRecordingChecker is an optional MockMemDb capability
// reporting whether a candidate recording mk was recorded outside every test
// (startup, pool, worker scope, between-test gap, or unowned by any test)
// rather than belonging to the open test or another test in the recording.
type OutsideEveryTestRecordingChecker interface {
	IsOutsideEveryTestRecording(mk *models.Mock) bool
}

// OpenTestChecker is an optional MockMemDb capability reporting whether the
// call's view is currently inside an open test (including per-PID worker
// scopes in scoped mock replay where the underlying manager's global window
// flag is false).
type OpenTestChecker interface {
	InOpenTest() bool
}

// BeforeFirstTestChecker is an optional MockMemDb capability reporting whether
// the call's view is strictly before the first test (or test scope) has begun
// in the current test set (app-start phase only -- never inside a test and
// never in a gap after any test has started).
type BeforeFirstTestChecker interface {
	BeforeFirstTest() bool
}

// RecordingUsedChecker is an optional MockMemDb capability reporting whether
// candidate recording mk has already been used in the current view/scope
// (through a delete door, a keeping door, or an outside-pool consume).
type RecordingUsedChecker interface {
	IsRecordingUsed(mk *models.Mock) bool
}

// StrictMockWindowOptOutChecker is an optional MockMemDb capability reporting
// whether the current test set opted out of strict mock-window containment
// (test.strictMockWindow: false or KEPLOY_STRICT_MOCK_WINDOW=0). Such a set
// keeps the legacy matching completely and bypasses this guard entrance.
type StrictMockWindowOptOutChecker interface {
	StrictMockWindowOptedOut() bool
}

// OpenTestConcurrentCandidateChecker is an optional MockMemDb capability
// reporting whether mk is present in the currently open test's view solely as a
// shared Concurrent candidate (ExactServing.Concurrent, not directly owned by
// the open test). Implemented by MockManager, heldScope, and scopedMockDb.
type OpenTestConcurrentCandidateChecker interface {
	IsOpenTestConcurrentCandidate(mk *models.Mock) bool
}

// OpenTestWindowIndexChecker is an optional MockMemDb capability reporting the
// open test's recorded window index (equal to its present pause index) and
// recorded window end time pinned to the call's read view.
type OpenTestWindowIndexChecker interface {
	OpenTestPauseContext() (pauseIdx int, winEnd time.Time, ok bool)
}

// IsOpenTestConcurrentCandidate reports whether mk is present in db's open test
// view solely as a shared Concurrent candidate (not directly owned by the open
// test). Unwraps BaseMockDb wrappers when needed.
func IsOpenTestConcurrentCandidate(db MockMemDb, mk *models.Mock) bool {
	if db == nil || mk == nil {
		return false
	}
	for cur := db; cur != nil; {
		if c, ok := cur.(OpenTestConcurrentCandidateChecker); ok {
			return c.IsOpenTestConcurrentCandidate(mk)
		}
		b, ok := cur.(interface{ BaseMockDb() MockMemDb })
		if !ok {
			break
		}
		next := b.BaseMockDb()
		if next == cur {
			break
		}
		cur = next
	}
	return mk.TestModeInfo.Concurrent && inOpenTestForOutsideGuard(db)
}

func openTestPauseContextOf(db MockMemDb) (pauseIdx int, winEnd time.Time, sched *models.WindowSchedule, ok bool) {
	if db == nil {
		return -1, time.Time{}, nil, false
	}
	_, sched, hasSched := CurrentPauseIndex(db)
	if !hasSched || sched == nil || sched.Len() == 0 {
		return -1, time.Time{}, nil, false
	}
	for cur := db; cur != nil; {
		if c, has := cur.(OpenTestWindowIndexChecker); has {
			if idx, end, okCtx := c.OpenTestPauseContext(); okCtx {
				return idx, end, sched, true
			}
			break
		}
		b, hasBase := cur.(interface{ BaseMockDb() MockMemDb })
		if !hasBase {
			break
		}
		next := b.BaseMockDb()
		if next == cur {
			break
		}
		cur = next
	}
	curPause, _, okCur := CurrentPauseIndex(db)
	if !okCur {
		return -1, time.Time{}, nil, false
	}
	var end time.Time
	if curPause >= 0 && curPause < sched.Len() {
		end = sched.Window(curPause).End
	}
	return curPause, end, sched, true
}

// IsLaterPauseConcurrentCandidate reports whether mk is present in db's open
// test view solely as a shared Concurrent candidate (not directly owned by the
// open test) AND its recorded place lies in a pause strictly later than the
// open test's recorded window.
func IsLaterPauseConcurrentCandidate(db MockMemDb, mk *models.Mock) bool {
	if db == nil || mk == nil {
		return false
	}
	if !inOpenTestForOutsideGuard(db) || !IsOpenTestConcurrentCandidate(db, mk) {
		return false
	}
	curPause, winEnd, sched, ok := openTestPauseContextOf(db)
	if !ok {
		return false
	}
	recPause, placed := RecordingPauseIndex(sched, mk)
	if !placed || recPause <= curPause {
		return false
	}
	if !winEnd.IsZero() && !models.PlaceOf(mk).After(winEnd) {
		return false
	}
	return true
}

// RefuseLaterPauseConcurrentChangedWrite reports whether a CHANGED WRITE
// arriving inside an open test must skip candidate mk because mk is only staged
// in the open test via ExactServing.Concurrent (not directly owned), belongs to
// a pause strictly later than the present one, and carries data rather than
// only a server receipt. Callers skip mk and continue searching other
// candidates; this never refuses the live call on its own.
func RefuseLaterPauseConcurrentChangedWrite(db MockMemDb, mk *models.Mock) bool {
	if mk == nil || db == nil || outsideGuardBypassed(db) {
		return false
	}
	if !IsLaterPauseConcurrentCandidate(db, mk) {
		return false
	}
	return !isReceiptOnlyWriteMock(mk)
}

func outsideGuardBypassed(db MockMemDb) bool {
	if db == nil {
		return false
	}
	if c, ok := db.(StrictMockWindowOptOutChecker); ok && c.StrictMockWindowOptedOut() {
		return true
	}
	if sup, ok := db.(ExactMatchingSuppressedReader); ok && sup.ExactMatchingSuppressed() {
		return true
	}
	return false
}

// IsOutsideEveryTestRecording reports whether mk is a recording from outside
// every test on db (startup, pool, worker scope, between-test gap, or mapped
// to no test). When db implements OutsideEveryTestRecordingChecker (such as
// MockManager, heldScope, and scopedMockDb), it asks the store authoritatively
// using the staged owner tables, background/pool/worker sets, and recorded
// test windows. Otherwise it falls back to the portable store signals
// (OwnedByOpenTest, InPool, InBackground, IsWorkerScopeMock, and derived
// lifetime).
func IsOutsideEveryTestRecording(db MockMemDb, mk *models.Mock) bool {
	if mk == nil {
		return false
	}
	if db != nil {
		if r, ok := db.(OutsideEveryTestRecordingChecker); ok {
			return r.IsOutsideEveryTestRecording(mk)
		}
		if OwnedByOpenTest(db, mk) {
			return false
		}
		if pool, known := InPool(db, mk); known {
			return pool
		}
		if InBackground(db, mk.Name) || IsWorkerScopeMock(db, mk.Name) {
			return true
		}
	}
	return outsideRecordingByLifetime(mk)
}

func outsideRecordingByLifetime(mk *models.Mock) bool {
	if mk == nil {
		return false
	}
	lt := mk.TestModeInfo.Lifetime
	return lt == models.LifetimeSession || lt == models.LifetimeConnection
}

func ownedByOpenTestForOutsideGuard(db MockMemDb, mk *models.Mock) bool {
	if db == nil || mk == nil {
		return false
	}
	if o, ok := db.(TestOwner); ok {
		return o.OwnedByOpenTest(mk)
	}
	if r, ok := db.(OutsideEveryTestRecordingChecker); ok {
		return !r.IsOutsideEveryTestRecording(mk)
	}
	return false
}

func inOpenTestForOutsideGuard(db MockMemDb) bool {
	if db == nil {
		return false
	}
	if OutsideTestView(db) {
		return false
	}
	if t, ok := db.(TrackerAheadTeller); ok && t.TrackerAhead() {
		return true
	}
	if c, ok := db.(OpenTestChecker); ok {
		return c.InOpenTest()
	}
	if v, ok := db.(OutsideTestViewer); ok {
		if outside, decided := v.OutsideTestView(); decided {
			return !outside
		}
	}
	if sv, exact := SequenceViewOf(db); exact {
		return sv.Test != ""
	}
	return db.WindowSnapshot().Active
}

// OutsideRecordingWritePolicy controls how
// AllowOutsideRecordingChangedValueWithKind handles a status-only write call
// (isWrite == true) inside an open test or ordinary gap after the first test
// against a recording from outside every test when the changed value is
// neither markedNoise nor dynamicval.VerdictAppMinted.
//
// Reads (isWrite == false) -- and writes whose answer carries another record's
// data (returned id, row, or counter value, which callers pass as
// isWrite == false) -- are always refused on VerdictUnclear / VerdictDifferent.
type OutsideRecordingWritePolicy uint8

const (
	// OutsideRecordingWriteAllow permits a status-only write call inside a test
	// against an outside-every-test recording unless the protocol's write table
	// requires refusal.
	OutsideRecordingWriteAllow OutsideRecordingWritePolicy = iota

	// OutsideRecordingWriteRefuse refuses a write call inside a test against an
	// outside-every-test recording on VerdictUnclear / VerdictDifferent,
	// identical to reads.
	OutsideRecordingWriteRefuse

	// OutsideRecordingWriteRefuseLockName refuses a non-app-minted
	// (VerdictUnclear / VerdictDifferent) lock-name or lock-key predicate
	// mismatch in EVERY state -- including against an open test's own
	// recordings (own == true) and at app start (BeforeFirstTest == true) --
	// while still allowing markedNoise and VerdictAppMinted (clock timestamps
	// and app-minted UUID/ULID/16+ hex lock keys).
	//
	// Callers compute whether the call/shape targets a distributed lock ONCE
	// per call or per cached shape (ClassifyLockShape or IsKnownLockRecording)
	// and pass OutsideRecordingWriteRefuseLockName ONLY when the differing
	// field is a lock name or key (IsLockNameField), so non-key fields such as
	// fencing tokens, versions, counters, and lock owners follow normal rules.
	OutsideRecordingWriteRefuseLockName
)

// outsideRecordingWritePolicyFor returns the default per-protocol write policy
// for kind when the caller does not pass an explicit override.
//
// All protocols default to OutsideRecordingWriteRefuse for non-app-minted
// changed writes against outside-every-test recordings inside an open test or
// in an ordinary gap after the first test (while VerdictAppMinted and
// markedNoise always stay allowed).
func outsideRecordingWritePolicyFor(_ models.Kind) OutsideRecordingWritePolicy {
	return OutsideRecordingWriteRefuse
}

const outsideGuardKindZooKeeper models.Kind = "ZooKeeper"

// outsideGuardAllowsBootUsedRead reports whether kind preserves v3.13.23's
// behavior of allowing a changed-value read against an already-used recording
// strictly before the first test begins.
func outsideGuardAllowsBootUsedRead(kind models.Kind) bool {
	switch kind {
	case models.REDIS, models.HTTP, models.HTTP2, models.GENERIC:
		return true
	default:
		return false
	}
}

// IsRecordingUsed reports whether candidate recording mk has already been used
// on db (spent through a delete door, kept for repeats, marked used through a
// keeping door, or consumed in the outside-of-test pool). Safe on nil-embedded
// MockMemDb test stubs: invokes only optional capability interfaces that are
// not part of MockMemDb. An unnamed recording (mk.Name == "") cannot be
// tracked safely and is treated as used (fail closed).
func IsRecordingUsed(db MockMemDb, mk *models.Mock) bool {
	if db == nil || mk == nil {
		return false
	}
	if mk.Name == "" {
		return true
	}
	if r, ok := db.(RecordingUsedChecker); ok {
		return r.IsRecordingUsed(mk)
	}
	if sg, ok := db.(StagingGenerations); ok && sg.MockSpent(mk.Name) {
		return true
	}
	if sr, ok := db.(SpentReader); ok && sr.Spent(mk) {
		return true
	}
	if rk, ok := db.(RepeatKeeper); ok {
		if kept := rk.KeptForRepeats(); kept != nil && kept(mk.Name) {
			return true
		}
	}
	if IsOutsidePoolUsed(db, mk.Name) {
		return true
	}
	if OutsideUsedBetween(db, mk.Name) {
		return true
	}
	return false
}

// toLowerASCIIBytes writes the ASCII-lowercased form of s into dst and returns
// the resulting subslice with zero heap allocations when len(s) <= len(dst).
func toLowerASCIIBytes(dst []byte, s string) ([]byte, bool) {
	if len(s) == 0 || len(s) > len(dst) {
		return nil, false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		dst[i] = c
	}
	return dst[:len(s)], true
}

func trimSQLTableIdent(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if idx := strings.IndexByte(s, '('); idx >= 0 {
		s = s[:idx]
	}
	s = strings.TrimRight(s, ";,)")
	if dot := strings.LastIndexByte(s, '.'); dot >= 0 && dot+1 < len(s) {
		s = s[dot+1:]
	}
	return strings.Trim(s, "\"`';()[] ")
}

// IsUnambiguousLockTableName reports whether table names a dedicated
// distributed-lock framework table (ShedLock or Quartz) that identifies a
// distributed lock by name alone without requiring a second field proof.
func IsUnambiguousLockTableName(table string) bool {
	trimmed := trimSQLTableIdent(table)
	var buf [64]byte
	t, ok := toLowerASCIIBytes(buf[:], trimmed)
	if !ok {
		return false
	}
	switch string(t) {
	case "shedlock", "shedlocks", "shed_lock", "shed_locks":
		return true
	}
	return bytes.HasPrefix(t, []byte("qrtz_")) ||
		bytes.HasPrefix(t, []byte("quartz_")) ||
		bytes.Contains(t, []byte("shedlock"))
}

// IsCandidateLockTableName reports whether table is a candidate distributed
// lock or lease table/collection/set name. Non-ShedLock/non-Quartz names
// (such as "locks", "leases", "door_lock", or "account_locks") MUST be paired
// with a second proof (HasLockOwnerOrTimeField) in the same recording/call
// before being treated as a distributed lock.
func IsCandidateLockTableName(table string) bool {
	if IsUnambiguousLockTableName(table) {
		return true
	}
	trimmed := trimSQLTableIdent(table)
	var buf [64]byte
	t, ok := toLowerASCIIBytes(buf[:], trimmed)
	if !ok {
		return false
	}
	switch string(t) {
	case "distributed_lock", "distributed_locks",
		"job_lock", "job_locks",
		"scheduler_lock", "scheduler_locks",
		"leader_lock", "leader_locks",
		"lease_lock", "lease_locks",
		"cron_lock", "cron_locks",
		"task_lock", "task_locks",
		"locks", "leases":
		return true
	}
	return bytes.HasSuffix(t, []byte("_locks")) ||
		bytes.HasSuffix(t, []byte("_lock")) ||
		bytes.HasSuffix(t, []byte("_leases")) ||
		bytes.HasSuffix(t, []byte("_lease"))
}

func isASCIIIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

func isLockOwnerOrTimeToken(tok []byte) bool {
	switch string(tok) {
	// Unambiguous distributed-lock / lease owner fields.
	case "locked_by", "lockedby",
		"lock_owner", "lockowner",
		"lock_holder", "lockholder",
		"lock_host", "lockhost",
		"lease_holder", "leaseholder",
		"lease_owner", "leaseowner",
		"holder_identity", "holderidentity",
		"scheduler_instance_id", "sched_instance_id",
		"quartz_instance_name", "shedlock_locked_by",
		"lock_instance_name":
		return true
	// Unambiguous distributed-lock / lease time and heartbeat fields.
	case "locked_at", "lockedat",
		"lock_until", "lockuntil",
		"lock_time", "locktime",
		"lock_expires_at", "lockexpiresat",
		"lock_expiry", "lockexpiry",
		"last_checkin_time", "lastcheckintime",
		"checkin_time", "checkintime",
		"checked_in_at", "checkedinat",
		"acquire_time", "acquiretime",
		"acquired_at", "acquiredat",
		"renew_time", "renewtime",
		"renewed_at", "renewedat",
		"lease_until", "leaseuntil",
		"leased_at", "leasedat",
		"lease_expires_at", "leaseexpiresat",
		"lease_expiry", "leaseexpiry",
		"heartbeat_at", "heartbeatat",
		"heartbeat_time", "heartbeattime",
		"last_heartbeat", "lastheartbeat",
		"last_heartbeat_at", "lastheartbeatat",
		"last_heartbeat_time", "lastheartbeattime":
		return true
	}
	return false
}

// HasLockOwnerOrTimeField reports whether text contains an unambiguous
// distributed-lock owner or lock-time field token (such as locked_by,
// lock_until, holder_identity, or renew_time) using zero-allocation ASCII
// token scanning. Business fields such as tenant, rent, state, reason,
// fencing_token, or generic expires_at/created_at return false.
func HasLockOwnerOrTimeField(text string) bool {
	if text == "" {
		return false
	}
	n := len(text)
	if n > 2048 {
		n = 2048
	}
	var buf [40]byte
	for i := 0; i < n; {
		if !isASCIIIdentChar(text[i]) {
			i++
			continue
		}
		start := i
		for i < n && isASCIIIdentChar(text[i]) {
			i++
		}
		l := i - start
		if l < 7 || l > len(buf) {
			continue
		}
		for j := 0; j < l; j++ {
			c := text[start+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			buf[j] = c
		}
		if isLockOwnerOrTimeToken(buf[:l]) {
			return true
		}
	}
	return false
}

// IsLockNameField reports whether field names a lock identity NAME or KEY
// (such as "name", "lock_name", "lock_key", "lease_name", "path.locks",
// "path.leases", or "key"). Non-key fields -- including fencing_token,
// version, counter, locked_by, lock_until, and empty "" -- return false so
// they follow normal rules rather than lock-name refusal.
func IsLockNameField(field string) bool {
	s := strings.TrimSpace(field)
	if s == "" {
		return false
	}
	if idx := strings.IndexByte(s, '['); idx > 0 {
		s = s[:idx]
	}
	s = strings.Trim(s, "\"`' ")
	if s == "" {
		return false
	}
	var buf [64]byte
	low, ok := toLowerASCIIBytes(buf[:], s)
	if !ok {
		return false
	}
	// Path-segment form produced by HTTP/HTTP2 path matchers (e.g. "path.locks").
	switch string(low) {
	case "path.locks", "path.lock", "path.leases", "path.lease", "path.shedlock", "path.shedlocks":
		return true
	}
	leaf := low
	if dot := bytes.LastIndexAny(low, "./"); dot >= 0 && dot+1 < len(low) {
		leaf = low[dot+1:]
	}
	leaf = bytes.Trim(leaf, "\"`' ")
	switch string(leaf) {
	case "name",
		"lock_name", "lockname",
		"lock_id", "lockid",
		"lock_key", "lockkey",
		"lease_name", "leasename",
		"lease_id", "leaseid",
		"lease_key", "leasekey",
		"job_name", "jobname",
		"job_id", "jobid",
		"job_key", "jobkey",
		"resource_name", "resourcename",
		"resource_key", "resourcekey",
		"key", "_id", "id":
		return true
	}
	return false
}

// LockNameRefusalPolicy returns OutsideRecordingWriteRefuseLockName when
// isLockCall is true (computed once per call or shape) and field is a lock
// name/key (IsLockNameField), else OutsideRecordingWriteRefuse.
func LockNameRefusalPolicy(isLockCall bool, field string) OutsideRecordingWritePolicy {
	if isLockCall && IsLockNameField(field) {
		return OutsideRecordingWriteRefuseLockName
	}
	return OutsideRecordingWriteRefuse
}

func nextASCIIWord(s string, pos int) (word string, next int) {
	n := len(s)
	for pos < n && (s[pos] == ' ' || s[pos] == '\t' || s[pos] == '\n' || s[pos] == '\r') {
		pos++
	}
	if pos >= n {
		return "", n
	}
	start := pos
	for pos < n && s[pos] != ' ' && s[pos] != '\t' && s[pos] != '\n' && s[pos] != '\r' {
		pos++
	}
	return s[start:pos], pos
}

// sqlTargetTableZeroAlloc extracts the primary target table from a SQL
// statement (UPDATE, INSERT INTO, REPLACE INTO, DELETE FROM, SELECT ... FROM)
// with zero heap allocations.
func sqlTargetTableZeroAlloc(sqlText string) string {
	n := len(sqlText)
	if n == 0 {
		return ""
	}
	if n > 512 {
		sqlText = sqlText[:512]
	}
	w0, pos := nextASCIIWord(sqlText, 0)
	if w0 == "" {
		return ""
	}
	switch {
	case strings.EqualFold(w0, "update"):
		w1, p1 := nextASCIIWord(sqlText, pos)
		if strings.EqualFold(w1, "only") || strings.EqualFold(w1, "ignore") {
			w1, _ = nextASCIIWord(sqlText, p1)
		}
		return trimSQLTableIdent(w1)
	case strings.EqualFold(w0, "insert"), strings.EqualFold(w0, "replace"):
		w1, p1 := nextASCIIWord(sqlText, pos)
		cur, p := w1, p1
		for step := 0; step < 3 && cur != ""; step++ {
			if strings.EqualFold(cur, "into") {
				wNext, _ := nextASCIIWord(sqlText, p)
				return trimSQLTableIdent(wNext)
			}
			cur, p = nextASCIIWord(sqlText, p)
		}
		return trimSQLTableIdent(w1)
	case strings.EqualFold(w0, "delete"):
		cur, p := nextASCIIWord(sqlText, pos)
		for step := 0; step < 3 && cur != ""; step++ {
			if strings.EqualFold(cur, "from") {
				wNext, _ := nextASCIIWord(sqlText, p)
				return trimSQLTableIdent(wNext)
			}
			cur, p = nextASCIIWord(sqlText, p)
		}
	case strings.EqualFold(w0, "select"):
		cur, p := nextASCIIWord(sqlText, pos)
		for cur != "" {
			if strings.EqualFold(cur, "from") {
				wNext, _ := nextASCIIWord(sqlText, p)
				return trimSQLTableIdent(wNext)
			}
			cur, p = nextASCIIWord(sqlText, p)
		}
	}
	return ""
}

// httpPathLockTier scans rawURL's path component with zero heap allocations:
// returns 2 for unambiguous /shedlock/<name>, 1 for candidate /locks/<name> or
// /leases/<name> (requiring a second proof), and 0 otherwise.
func httpPathLockTier(rawURL string) uint8 {
	if rawURL == "" {
		return 0
	}
	path := rawURL
	if scheme := strings.Index(path, "://"); scheme >= 0 {
		rest := path[scheme+3:]
		slash := strings.IndexByte(rest, '/')
		if slash < 0 {
			return 0
		}
		path = rest[slash:]
	}
	if q := strings.IndexByte(path, '?'); q >= 0 {
		path = path[:q]
	}
	var segBuf [32]byte
	best := uint8(0)
	for i := 0; i < len(path); {
		for i < len(path) && path[i] == '/' {
			i++
		}
		if i >= len(path) {
			break
		}
		start := i
		for i < len(path) && path[i] != '/' {
			i++
		}
		seg := path[start:i]
		// Require a non-empty child segment after the lock collection segment.
		j := i
		for j < len(path) && path[j] == '/' {
			j++
		}
		if j >= len(path) {
			break
		}
		low, ok := toLowerASCIIBytes(segBuf[:], seg)
		if !ok {
			continue
		}
		switch string(low) {
		case "shedlock", "shedlocks":
			return 2
		case "locks", "lock", "leases", "lease":
			best = 1
		}
	}
	return best
}

func grpcPathLockTier(p string) uint8 {
	if p == "" {
		return 0
	}
	if t := httpPathLockTier(p); t > 0 {
		return t
	}
	var buf [128]byte
	low, ok := toLowerASCIIBytes(buf[:], p)
	if !ok {
		if len(p) > len(buf) {
			low, ok = toLowerASCIIBytes(buf[:], p[:len(buf)])
		}
		if !ok {
			return 0
		}
	}
	if bytes.Contains(low, []byte("shedlock")) {
		return 2
	}
	if bytes.Contains(low, []byte("lockservice")) ||
		bytes.Contains(low, []byte("leaseservice")) ||
		bytes.Contains(low, []byte("/acquirelock")) ||
		bytes.Contains(low, []byte("/renewlock")) ||
		bytes.Contains(low, []byte("/releaselock")) ||
		bytes.Contains(low, []byte("/heartbeatlock")) ||
		bytes.Contains(low, []byte("/acquirelease")) ||
		bytes.Contains(low, []byte("/renewlease")) ||
		bytes.Contains(low, []byte("/releaselease")) {
		return 1
	}
	return 0
}

func mongoSectionLockTier(sec string) uint8 {
	if sec == "" {
		return 0
	}
	for _, op := range []string{`"update"`, `"findAndModify"`, `"findandmodify"`, `"insert"`, `"delete"`, `"find"`} {
		idx := strings.Index(sec, op)
		if idx < 0 {
			continue
		}
		rest := sec[idx+len(op):]
		colon := strings.IndexByte(rest, ':')
		if colon < 0 {
			continue
		}
		rest = strings.TrimSpace(rest[colon+1:])
		if len(rest) < 2 || rest[0] != '"' {
			continue
		}
		end := strings.IndexByte(rest[1:], '"')
		if end <= 0 {
			continue
		}
		coll := rest[1 : 1+end]
		if IsUnambiguousLockTableName(coll) {
			return 2
		}
		if IsCandidateLockTableName(coll) {
			if HasLockOwnerOrTimeField(sec) {
				return 2
			}
			return 1
		}
	}
	return 0
}

func hasRedisLockKeyPrefix(data string) (tier uint8) {
	if data == "" {
		return 0
	}
	if len(data) > 512 {
		data = data[:512]
	}
	var buf [512]byte
	low, ok := toLowerASCIIBytes(buf[:], data)
	if !ok {
		return 0
	}
	if idx := bytes.Index(low, []byte("shedlock:")); idx >= 0 && isKeyPrefixBoundaryBytes(low, idx) {
		return 2
	}
	for _, m := range [][]byte{[]byte("lock:"), []byte("locks:"), []byte("lease:"), []byte("leases:"), []byte("/locks/"), []byte("/leases/")} {
		if idx := bytes.Index(low, m); idx >= 0 && isKeyPrefixBoundaryBytes(low, idx) {
			return 1
		}
	}
	return 0
}

func isKeyPrefixBoundaryBytes(s []byte, idx int) bool {
	if idx == 0 {
		return true
	}
	prev := s[idx-1]
	return prev == '\n' || prev == '\r' || prev == ' ' || prev == '\t' || prev == '"' || prev == '\'' || prev == '$' || prev == 0
}

func hasRedisTTLOrNXArgs(data string) bool {
	if data == "" {
		return false
	}
	if len(data) > 512 {
		data = data[:512]
	}
	hasTTL := false
	hasCond := false
	for i := 0; i < len(data); {
		if !isASCIIIdentChar(data[i]) {
			i++
			continue
		}
		start := i
		for i < len(data) && isASCIIIdentChar(data[i]) {
			i++
		}
		tok := data[start:i]
		if strings.EqualFold(tok, "px") || strings.EqualFold(tok, "ex") || strings.EqualFold(tok, "pxat") || strings.EqualFold(tok, "exat") || strings.EqualFold(tok, "pexpire") || strings.EqualFold(tok, "setex") {
			hasTTL = true
		} else if strings.EqualFold(tok, "nx") || strings.EqualFold(tok, "xx") {
			hasCond = true
		}
		if hasTTL && hasCond {
			return true
		}
	}
	return false
}

// ClassifyLockShape decides ONCE per call or per cached shape (with zero heap
// allocations) whether target + payloadHint represents a distributed lock
// call:
//   - Tier 1: ShedLock or Quartz (qrtz_ / quartz_) counts by name alone.
//   - Tier 2: Any other candidate lock/lease name (e.g. locks, leases,
//     job_locks, /locks/<k>, /leases/<k>, LockService) requires a second proof
//     in the same call/recording (a known lock-owner or lock-time field via
//     HasLockOwnerOrTimeField, or Redis TTL+NX/XX lock flags).
//
// Ordinary business shapes such as leases(tenant, rent), PUT /leases/42,
// door_lock, and account_locks return false.
func ClassifyLockShape(target, payloadHint string) bool {
	if target == "" {
		return false
	}
	if IsUnambiguousLockTableName(target) {
		return true
	}
	if tbl := sqlTargetTableZeroAlloc(target); tbl != "" {
		if IsUnambiguousLockTableName(tbl) {
			return true
		}
		if IsCandidateLockTableName(tbl) {
			return HasLockOwnerOrTimeField(target) || HasLockOwnerOrTimeField(payloadHint)
		}
		return false
	}
	if t := httpPathLockTier(target); t == 2 {
		return true
	} else if t == 1 {
		return HasLockOwnerOrTimeField(target) || HasLockOwnerOrTimeField(payloadHint)
	}
	if t := grpcPathLockTier(target); t == 2 {
		return true
	} else if t == 1 {
		return HasLockOwnerOrTimeField(target) || HasLockOwnerOrTimeField(payloadHint)
	}
	if IsCandidateLockTableName(target) {
		return HasLockOwnerOrTimeField(payloadHint)
	}
	if t := hasRedisLockKeyPrefix(target); t == 2 {
		return true
	} else if t == 1 {
		return HasLockOwnerOrTimeField(target) || HasLockOwnerOrTimeField(payloadHint) || hasRedisTTLOrNXArgs(target) || hasRedisTTLOrNXArgs(payloadHint)
	}
	return false
}

// IsKnownLockRecording reports whether mk records a distributed lock call
// using the two-tier rule of ClassifyLockShape (ShedLock/Quartz by name alone;
// any other candidate lock/lease table, collection, path, or key requires a
// second proof -- a known lock-owner or lock-time field -- in the SAME
// recording). Prefer calling ClassifyLockShape once per call/shape in hot
// candidate loops rather than calling IsKnownLockRecording per candidate.
func IsKnownLockRecording(mk *models.Mock) bool {
	if mk == nil {
		return false
	}
	if mk.Spec.PostgresV3 != nil && mk.Spec.PostgresV3.Query != nil {
		q := mk.Spec.PostgresV3.Query
		candidate := false
		for _, rel := range q.Relations {
			if IsUnambiguousLockTableName(rel) {
				return true
			}
			if IsCandidateLockTableName(rel) {
				candidate = true
			}
		}
		if tbl := sqlTargetTableZeroAlloc(q.SQLNormalized); tbl != "" {
			if IsUnambiguousLockTableName(tbl) {
				return true
			}
			if IsCandidateLockTableName(tbl) {
				candidate = true
			}
		}
		if candidate {
			return HasLockOwnerOrTimeField(q.SQLNormalized)
		}
		return false
	}
	if len(mk.Spec.MySQLRequests) > 0 {
		for i := range mk.Spec.MySQLRequests {
			var sqlText string
			switch msg := mk.Spec.MySQLRequests[i].Message.(type) {
			case *mysql.QueryPacket:
				if msg != nil {
					sqlText = msg.Query
				}
			case *mysql.StmtPreparePacket:
				if msg != nil {
					sqlText = msg.Query
				}
			}
			if sqlText != "" && ClassifyLockShape(sqlText, "") {
				return true
			}
		}
	}
	if mk.Spec.HTTPReq != nil {
		return ClassifyLockShape(mk.Spec.HTTPReq.URL, mk.Spec.HTTPReq.Body)
	}
	if mk.Spec.HTTP2Req != nil {
		return ClassifyLockShape(mk.Spec.HTTP2Req.URL, mk.Spec.HTTP2Req.Body)
	}
	if mk.Spec.GRPCReq != nil {
		p := mk.Spec.GRPCReq.Headers.PseudoHeaders[":path"]
		if t := grpcPathLockTier(p); t == 2 {
			return true
		} else if t == 1 {
			if HasLockOwnerOrTimeField(mk.Spec.GRPCReq.Body.DecodedData) {
				return true
			}
			for _, extra := range mk.Spec.GRPCReq.AdditionalMessages {
				if HasLockOwnerOrTimeField(extra.DecodedData) {
					return true
				}
			}
			for k := range mk.Spec.Metadata {
				if HasLockOwnerOrTimeField(k) || HasLockOwnerOrTimeField(mk.Spec.Metadata[k]) {
					return true
				}
			}
		}
		return false
	}
	if len(mk.Spec.MongoRequests) > 0 {
		for i := range mk.Spec.MongoRequests {
			switch msg := mk.Spec.MongoRequests[i].Message.(type) {
			case *models.MongoOpMessage:
				if msg != nil {
					for _, sec := range msg.Sections {
						if mongoSectionLockTier(sec) == 2 {
							return true
						}
					}
				}
			case *models.MongoOpUpdate:
				if msg != nil {
					if IsUnambiguousLockTableName(msg.FullCollectionName) {
						return true
					}
					if IsCandidateLockTableName(msg.FullCollectionName) &&
						(HasLockOwnerOrTimeField(msg.Update) || HasLockOwnerOrTimeField(msg.Selector)) {
						return true
					}
				}
			case *models.MongoOpInsert:
				if msg != nil {
					if IsUnambiguousLockTableName(msg.FullCollectionName) {
						return true
					}
					if IsCandidateLockTableName(msg.FullCollectionName) {
						for _, doc := range msg.Documents {
							if HasLockOwnerOrTimeField(doc) {
								return true
							}
						}
					}
				}
			case *models.MongoOpQuery:
				if msg != nil {
					if IsUnambiguousLockTableName(msg.FullCollectionName) {
						return true
					}
					if IsCandidateLockTableName(msg.FullCollectionName) && HasLockOwnerOrTimeField(msg.Query) {
						return true
					}
				}
			}
		}
	}
	if len(mk.Spec.Metadata) > 0 {
		candidate := false
		for _, k := range []string{"table", "collection", "set", "lock_table"} {
			if v := mk.Spec.Metadata[k]; v != "" {
				if IsUnambiguousLockTableName(v) {
					return true
				}
				if IsCandidateLockTableName(v) {
					candidate = true
				}
			}
		}
		for _, k := range []string{"query", "sql"} {
			if v := mk.Spec.Metadata[k]; v != "" && ClassifyLockShape(v, "") {
				return true
			}
		}
		if p := mk.Spec.Metadata["path"]; p != "" {
			if t := httpPathLockTier(p); t == 2 {
				return true
			} else if t == 1 {
				candidate = true
			}
		}
		if candidate {
			for k, v := range mk.Spec.Metadata {
				if HasLockOwnerOrTimeField(k) || HasLockOwnerOrTimeField(v) {
					return true
				}
			}
			for i := range mk.Spec.GenericRequests {
				for j := range mk.Spec.GenericRequests[i].Message {
					if HasLockOwnerOrTimeField(mk.Spec.GenericRequests[i].Message[j].Data) {
						return true
					}
				}
			}
		}
	}
	for i := range mk.Spec.GenericRequests {
		for j := range mk.Spec.GenericRequests[i].Message {
			if ClassifyLockShape(mk.Spec.GenericRequests[i].Message[j].Data, "") {
				return true
			}
		}
	}
	return false
}

// AllowOutsideRecordingChangedValueWithKind is the single shared entrance for
// changed (non-equal) request value checks across all replay phases (before
// the first test, inside an open test, and in gaps between tests) and all
// three recording classes:
//
//	A. Recording owned by ANOTHER test (!own && !outside, where
//	   own = inOpenTest && OwnedByOpenTest and
//	   outside = IsOutsideEveryTestRecording):
//	   Only a marked field (markedNoise == true), a moved timestamp
//	   (verdict == dynamicval.VerdictAppMinted && kind == dynamicval.KindTimestamp),
//	   or an app-made value in a status-only write (isWrite && VerdictAppMinted)
//	   is allowed. Every other changed read or write is REFUSED (whether
//	   reached in a gap, before the first test, or inside a different test).
//
//	B. Recording owned by the RUNNING open test (own == true):
//	   - Reads (isWrite == false): markedNoise and moved KindTimestamp stay
//	     allowed; ZooKeeper own unused changed reads are refused (matching
//	     v3.13.23); other kinds are allowed while UNUSED (!IsRecordingUsed);
//	     once USED, only HTTP/1.1 with VerdictAppMinted stays allowed (non-app-
//	     minted changed reads on used own HTTP/1.1 recordings are refused).
//	   - Status-only writes (isWrite == true): markedNoise, VerdictAppMinted,
//	     and own changed writes stay allowed across all protocols (including
//	     ZooKeeper content changes; path/key mismatches are passed as reads or
//	     refused by the protocol parser).
//
//	C. Recording from OUTSIDE every test (outside == true):
//	   - Reads (isWrite == false): markedNoise and moved KindTimestamp stay
//	     allowed; strictly before the first test (!inOpenTest && BeforeFirstTest),
//	     allowed only while UNUSED (!IsRecordingUsed), except Redis, HTTP/1.1,
//	     HTTP/2, and Generic (preserved as v3.13.23); everywhere else (ordinary
//	     gap, mocks set, or inside an open test) REFUSED regardless of verdict.
//	   - Status-only writes (isWrite == true): markedNoise, VerdictAppMinted,
//	     and calls strictly before the first test stay allowed; VerdictUnclear
//	     and VerdictDifferent inside an open test or in an ordinary gap after
//	     the first test follow writePolicy or outsideRecordingWritePolicyFor
//	     (default OutsideRecordingWriteRefuse across all protocols).
//
// Equal requests never reach this guard. Correlation/request headers (such as
// X-Request-Id) are not request values and should not be passed through this
// guard. Call holding no parser lock and not from inside a store walk.
//
// When db or mk is nil, returns true as a nil-safe fallback for minimal test
// stubs; production callers must pass the held store and candidate mock.
// When the active test set opted out of strict mock-window containment
// (StrictMockWindowOptOutChecker) or relaxed exact matching after a PII-masked
// answer (ExactMatchingSuppressedReader), returns true so legacy matching runs
// untouched.
func AllowOutsideRecordingChangedValueWithKind(
	db MockMemDb,
	mk *models.Mock,
	verdict dynamicval.Verdict,
	kind dynamicval.Kind,
	markedNoise bool,
	isWrite bool,
	writePolicy ...OutsideRecordingWritePolicy,
) bool {
	if mk == nil || db == nil {
		return true
	}
	if outsideGuardBypassed(db) {
		return true
	}
	if isWrite && RefuseLaterPauseConcurrentChangedWrite(db, mk) {
		return false
	}
	if markedNoise {
		return true
	}
	explicitLockName := len(writePolicy) > 0 && writePolicy[0] == OutsideRecordingWriteRefuseLockName
	inTest := inOpenTestForOutsideGuard(db)
	own := inTest && ownedByOpenTestForOutsideGuard(db, mk)
	outside := IsOutsideEveryTestRecording(db, mk)
	if !own && !outside {
		return verdict == dynamicval.VerdictAppMinted &&
			(isWrite || kind == dynamicval.KindTimestamp)
	}
	if !isWrite {
		if verdict == dynamicval.VerdictAppMinted && kind == dynamicval.KindTimestamp {
			return true
		}
		if explicitLockName && verdict != dynamicval.VerdictAppMinted {
			return false
		}
		if own {
			if mk.Kind == outsideGuardKindZooKeeper {
				return false
			}
			if !IsRecordingUsed(db, mk) {
				return true
			}
			return mk.Kind == models.HTTP && verdict == dynamicval.VerdictAppMinted
		}
		if !inTest && beforeFirstTestForOutside(db) {
			if outsideGuardAllowsBootUsedRead(mk.Kind) {
				return true
			}
			return !IsRecordingUsed(db, mk)
		}
		return false
	}
	if verdict == dynamicval.VerdictAppMinted {
		return true
	}
	if explicitLockName {
		return false
	}
	if own {
		return true
	}
	if !inTest && beforeFirstTestForOutside(db) {
		return true
	}
	policy := outsideRecordingWritePolicyFor(mk.Kind)
	if len(writePolicy) > 0 {
		policy = writePolicy[0]
	}
	return policy != OutsideRecordingWriteRefuse
}

func beforeFirstTestForOutside(db MockMemDb) bool {
	if db == nil {
		return false
	}
	if t, ok := db.(TrackerAheadTeller); ok && t.TrackerAhead() {
		return false
	}
	if b, ok := db.(BeforeFirstTestChecker); ok {
		return b.BeforeFirstTest()
	}
	return false
}

// AllowSingleRecordedOutsideValue answers whether an outside-of-test "only one
// recorded value" fallback may serve candidate recording mk for a changed live
// value on db:
//
// Allowed ONLY when ALL THREE conditions hold:
//  1. The call is strictly before the first test (or test scope) has started
//     in the current test set (never inside a test and never in an ordinary
//     gap after a test has started);
//  2. Candidate recording mk is from outside every test on db
//     (IsOutsideEveryTestRecording(db, mk) == true -- never another test's
//     recording); AND
//  3. Candidate recording mk is still unused (neither spent through a delete
//     door nor marked used through an outside-pool keeping door).
//
// Call holding no parser lock and not from inside a store walk. Fails closed
// (false) when db or mk is nil, when the staging moved, once any test has
// started, when mk belongs to a test, or once mk has been used (unless the set
// opted out of strict mock-window containment or relaxed exact matching after
// a PII-masked answer).
func AllowSingleRecordedOutsideValue(db MockMemDb, mk *models.Mock) bool {
	if db == nil || mk == nil {
		return false
	}
	if outsideGuardBypassed(db) {
		return true
	}
	if !beforeFirstTestForOutside(db) {
		return false
	}
	if !IsOutsideEveryTestRecording(db, mk) {
		return false
	}
	return !IsRecordingUsed(db, mk)
}
