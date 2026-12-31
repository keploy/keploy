// Package whokit provides a shared black-box compliance test kit for Half 1+2
// WHO refusal and narrowing (WhoServe) across all protocol parsers.
//
// Every behavioral row runs in BOTH Form A and Form B (two-form parity) through
// a parser's real matching/serving adapter, plus a 200-caller concurrent cold
// wave under -race, and is verified RED against deliberately wrong adapters.
package whokit

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// Scope identifies the replay phase for one whokit scenario.
type Scope uint8

const (
	// ScopeBeforeFirstTest is app start before the first test opens (never refuses).
	ScopeBeforeFirstTest Scope = iota
	// ScopeOpenTest runs the call inside an active open test window.
	ScopeOpenTest
	// ScopeBetweenTests runs the call in a pause between tests (CurPause >= 1).
	ScopeBetweenTests
)

// Placement identifies where a recorded mock belongs in the recorded timeline.
type Placement uint8

const (
	PlacementStartup Placement = iota
	PlacementOwnTest
	PlacementEarlierTest
	PlacementOtherTest
	PlacementPresentPause
	PlacementLaterPause
)

// Door identifies which of the five production matcher doors a Scenario drives
// through Adapter.ExecuteRealEntry.
type Door uint8

const (
	DoorUnspecified Door = iota
	// DoorOpenSmall targets an open test with a small recorded set.
	DoorOpenSmall
	// DoorOpenLarge targets an open test with a large recorded set (crossing
	// shape-bucket / deferred-pool / exact-pool thresholds).
	DoorOpenLarge
	// DoorPauseBetween targets a pause between tests (ScopeBetweenTests, CurPause >= 1).
	DoorPauseBetween
	// DoorBeforeFirstTest targets app start before the first test opens
	// (ScopeBeforeFirstTest, CurPause == 0).
	DoorBeforeFirstTest
	// DoorClosestFallback targets the last fallback door that hands out
	// "the closest" mock when primary exact/fast paths do not serve directly.
	DoorClosestFallback
)

func (d Door) String() string {
	switch d {
	case DoorOpenSmall:
		return "open_small"
	case DoorOpenLarge:
		return "open_large"
	case DoorPauseBetween:
		return "pause_between"
	case DoorBeforeFirstTest:
		return "before_first_test"
	case DoorClosestFallback:
		return "closest_fallback"
	default:
		return "unspecified"
	}
}

// OperationKind distinguishes write calls from read calls.
type OperationKind uint8

const (
	OpWrite OperationKind = iota
	OpRead
)

// MockSpec describes one protocol-neutral recorded call to materialize into a
// protocol-native *models.Mock via Adapter.BuildMock.
type MockSpec struct {
	Name            string
	Form            string
	Op              OperationKind
	Placement       Placement
	Lifetime        models.Lifetime
	ShapeVariant    string
	Body            map[string]any
	RawBody         []byte
	BareReceipt     bool
	ResponseTag     string
	Used            bool
	Excluded        bool
	AppStartHidden  bool
	SpilledResponse bool
	LoadError       bool
	Metadata        map[string]string
	MockNoise       []string
	ReqBodyNoise    map[string][]string
	Variables       map[string]string
}

// LiveSpec describes one live call sent through the parser's real entry point.
type LiveSpec struct {
	Form            string
	Op              OperationKind
	ShapeVariant    string
	Body            map[string]any
	RawBody         []byte
	UnclearOption   bool
	CancelMidWalk   bool
	IgnoreMockNoise bool
}

// Scenario is one complete replay call driven by Run through Adapter.Execute.
type Scenario struct {
	Name  string
	Form  string
	Scope Scope
	Op    OperationKind
	// Door specifies which of the five production doors this scenario drives
	// (set by Rows 31 and 32 when invoking Adapter.ExecuteRealEntry).
	Door Door
	// ForceClosestFallback instructs Adapter.ExecuteRealEntry on
	// DoorClosestFallback to route the call into the parser's last "closest"
	// fallback door without bypassing WhoServe.
	ForceClosestFallback bool
	// DisableWhoServe instructs Adapter.Execute to run the parser's existing
	// decision path WITHOUT WhoServe (for Row 22 with-vs-without-driver parity).
	DisableWhoServe       bool
	ExactMatching         bool
	OwnRepeat             bool
	MockReplay            bool
	LearnActive           bool
	CurPause              int
	WholeStream           bool
	StreamLoadError       bool
	StopEarlyVisitor      bool
	ResidentOnlyStore     bool
	DropHydration         bool
	IndexIncomplete       bool
	IndexBudgetCapped     bool
	RestageMidBuild       bool
	BumpRulesGen          bool
	ResetSessionAfterCall bool
	CloseAfterCall        bool
	RestrictedCaller1View bool
	ForceOver256Shapes    bool
	ConcurrentCallers     int
	ScaleRecordings       int
	CacheNamespace        string
	UserBodyNoise         map[string][]string
	DeliveredFakes        []string
	InboundUnread         bool
	InboundTruncated      bool
	InboundValues         []string
	InboundPairs          [][2]string
	Mocks                 []*models.Mock
	Specs                 []MockSpec
	Live                  LiveSpec
	ColdWaveID            string
	SessionID             string
	StepIndex             int
}

// Outcome reports the exact observable result of running Scenario through the
// parser under test.
type Outcome struct {
	Served                 bool
	ServedMockName         string
	ResponseTag            string
	Refused                bool
	FastRefused            bool
	FallbackCalled         bool
	DecisionCandidateCount int
	Builds                 int64
	WarmDiskLoads          int64
	PerCallerListCopies    int64
	LiveDecodeBytes        int64
	ReStreamedAfterStop    bool
	CancelledUnblocked     bool
	Err                    error
}

// Adapter binds one protocol parser to whokit.Run.
// Kind, BuildMock, Execute, and Forms are mandatory.
type Adapter struct {
	// Kind is the protocol models.Kind under test.
	Kind models.Kind

	// Forms returns the protocol's two (or more) request forms for Row 29
	// two-form parity (e.g. ["COM_QUERY", "COM_STMT_EXECUTE"], ["SET", "EVAL_RO"],
	// ["proto", "json"], ["0x01", "0x03"]). Must return at least 2 forms for
	// dual-form protocols (or 1 for single-form protocols).
	Forms func() []string

	// BuildMock materializes one protocol-native *models.Mock from spec.
	BuildMock func(t *testing.T, spec MockSpec) *models.Mock

	// Execute runs one live call through the parser's real match/serve entry point.
	Execute func(t *testing.T, sc Scenario) Outcome

	// ExecuteRealEntry runs one live call through the parser's REAL production
	// entry point (MatchType / MockOutgoing over real wire framing or pipe) --
	// NEVER by calling integrations.WhoServe or an internal helper directly.
	// Required by Rows 31 and 32 across all five doors (DoorOpenSmall,
	// DoorOpenLarge, DoorPauseBetween, DoorBeforeFirstTest, DoorClosestFallback).
	// If nil, Rows 31 and 32 fail RED so a helper-only adapter cannot pass.
	ExecuteRealEntry func(t *testing.T, sc Scenario) Outcome

	// FieldPath optionally maps a logical leaf path (e.g. "email", "user.id")
	// to the parser's canonical noise/PII path for the given form.
	FieldPath func(form, leaf string) string

	// ColdWaveStats optionally returns (builds, warmDiskLoads) for waveID.
	ColdWaveStats func(waveID string) (builds int64, warmDiskLoads int64)

	// ScaleWaveStats optionally returns (builds, warmDiskLoads, perCallerListCopies)
	// for the 200-caller x 30,000-recording scale wave (Row 23).
	ScaleWaveStats func(waveID string) (builds int64, warmDiskLoads int64, perCallerListCopies int64)

	// SupportsReadRefusal indicates Half 1+2 also handles OpRead for this parser.
	SupportsReadRefusal bool

	// SupportsStartServe enables Rows 26-29 (StartServe app-start compliance
	// and 300-call count gate) inside Run; parsers can also invoke
	// RunStartServe directly.
	SupportsStartServe bool
}

func (a Adapter) fieldPath(form, leaf string) string {
	if a.FieldPath != nil {
		if p := strings.TrimSpace(a.FieldPath(form, leaf)); p != "" {
			return p
		}
	}
	return "body." + leaf
}

// testRunner abstracts *testing.T so whokit_self_test.go can run deliberately
// wrong mutant adapters through the exact same suite and assert RED failures.
type testRunner interface {
	Helper()
	Fatalf(format string, args ...any)
	Errorf(format string, args ...any)
	Skip(args ...any)
	Run(name string, f func(r testRunner)) bool
	TestingT() *testing.T
}

type testingRunner struct {
	t *testing.T
}

func (tr testingRunner) Helper()                           { tr.t.Helper() }
func (tr testingRunner) Fatalf(format string, args ...any) { tr.t.Fatalf(format, args...) }
func (tr testingRunner) Errorf(format string, args ...any) { tr.t.Errorf(format, args...) }
func (tr testingRunner) Skip(args ...any)                  { tr.t.Skip(args...) }
func (tr testingRunner) TestingT() *testing.T              { return tr.t }
func (tr testingRunner) Run(name string, f func(r testRunner)) bool {
	return tr.t.Run(name, func(sub *testing.T) {
		f(testingRunner{sub})
	})
}

func defaultScenario(name, form string, scope Scope, op OperationKind) Scenario {
	curPause := 0
	if scope == ScopeBetweenTests {
		curPause = 1
	}
	return Scenario{
		Name:          name,
		Form:          form,
		Scope:         scope,
		Op:            op,
		ExactMatching: true,
		WholeStream:   true,
		CurPause:      curPause,
	}
}

func (a Adapter) buildMocks(r testRunner, form string, specs []MockSpec) []*models.Mock {
	r.Helper()
	out := make([]*models.Mock, len(specs))
	for i, sp := range specs {
		if sp.Form == "" {
			sp.Form = form
		}
		m := a.BuildMock(r.TestingT(), sp)
		if m == nil {
			r.Fatalf("Adapter.BuildMock returned nil for %q (form=%q)", sp.Name, form)
		}
		if m.Name == "" && sp.Name != "" {
			m.Name = sp.Name
		}
		if m.Kind == "" {
			m.Kind = a.Kind
		}
		out[i] = m
	}
	return out
}

func (a Adapter) runScenario(r testRunner, sc Scenario) Outcome {
	r.Helper()
	if sc.Live.Form == "" {
		sc.Live.Form = sc.Form
	}
	if len(sc.Mocks) == 0 && len(sc.Specs) > 0 {
		sc.Mocks = a.buildMocks(r, sc.Form, sc.Specs)
	}
	return a.Execute(r.TestingT(), sc)
}

func (a Adapter) runRealEntryScenario(r testRunner, sc Scenario) Outcome {
	r.Helper()
	if a.ExecuteRealEntry == nil {
		r.Fatalf("whokit: %s (door=%s) requires Adapter.ExecuteRealEntry wired to the parser's real MatchType/MockOutgoing entry point (never a direct WhoServe helper call)",
			sc.Name, sc.Door)
	}
	if sc.Live.Form == "" {
		sc.Live.Form = sc.Form
	}
	if len(sc.Mocks) == 0 && len(sc.Specs) > 0 {
		sc.Mocks = a.buildMocks(r, sc.Form, sc.Specs)
	}
	return a.ExecuteRealEntry(r.TestingT(), sc)
}

// Run executes the complete 21-row Half 1+2 compliance suite (Groups A-D)
// across every form returned by adapter.Forms(), verifying cross-form parity
// and 200-caller concurrency under -race.
func Run(t *testing.T, adapter Adapter) {
	t.Helper()
	runWith(testingRunner{t}, adapter)
}

func runWith(r testRunner, adapter Adapter) {
	r.Helper()
	if adapter.Kind == "" {
		r.Fatalf("whokit: Adapter.Kind must be set")
	}
	if adapter.BuildMock == nil {
		r.Fatalf("whokit: Adapter.BuildMock must be set")
	}
	if adapter.Execute == nil {
		r.Fatalf("whokit: Adapter.Execute must be set")
	}
	if adapter.Forms == nil {
		r.Fatalf("whokit: Adapter.Forms must be set")
	}
	forms := adapter.Forms()
	if len(forms) == 0 {
		r.Fatalf("whokit: Adapter.Forms must return at least one form")
	}

	// Groups A (1-6) and B (7-11): Stream completeness, fail-closed, cache
	// lifecycle, 200-caller concurrency, cancellation, restage, >256 eviction.
	runGroupA(r, adapter, forms)
	runGroupB(r, adapter, forms)

	// Groups C (12-18) and D (19-24): Half 1 refusal/admission/masking/noise/
	// inbound/dup-JSON, Half 2 full-list decision/parity/order, Row 29 parity,
	// Row 22 non-regression, Row 23 200c x 30k scale, Row 24 app-made UUIDs.
	runGroupC(r, adapter, forms)
	runGroupD(r, adapter, forms)

	// Row 25: learned ReqBodyNoise mark on EVERY recording of a 30,000-recording
	// shape only removes ITS marked place from the index; other places stay
	// indexed (still <=1 build, <=1 load/answer, 0 copies).
	runRow25MarkedEveryRecordingScale(r, adapter, forms)

	// Row 30: "this customer was never recorded" may only be said when EVERY
	// recorded WHO value of the shape can be read; one masked or cut WHO value
	// in the shape means no opinion (falls back, preserving right-before answers).
	runRow30MaskedOrCutWHONoOpinion(r, adapter, forms)

	// Row 31: during an open test, a recorded masked WHO value (opt-in PII
	// masking: e-mail or custom customer-number pattern) that came in with
	// this test belongs to that customer alone, so never-recorded customer C
	// is refused; a recorded masked constant that did not come in with this
	// test stays answered.
	runRow31MaskedWHOInboundOrigin(r, adapter, forms)

	// Row 32: "equal first" -- an unused own recording in the open test that
	// equals the live call without consulting any mask/noise mark always wins
	// (3 customers, B before A, number/e-mail/phone, masked & clear, 1 & 200 callers).
	runRow32EqualFirstUnusedOwnRecordingAlwaysWins(r, adapter, forms)

	// Rows 26-29: StartServe app-start compliance and count gates.
	if adapter.SupportsStartServe {
		runStartServeRows(r, adapter, forms)
	}
}

// RunStartServe runs the StartServe app-start compliance rows (Rows 26-29)
// directly across all forms returned by adapter.Forms().
func RunStartServe(t *testing.T, adapter Adapter) {
	t.Helper()
	r := testingRunner{t}
	if adapter.Kind == "" || adapter.BuildMock == nil || adapter.Execute == nil || adapter.Forms == nil {
		r.Fatalf("whokit: Adapter Kind, BuildMock, Execute, and Forms must be set")
	}
	forms := adapter.Forms()
	if len(forms) == 0 {
		r.Fatalf("whokit: Adapter.Forms must return at least one form")
	}
	runStartServeRows(r, adapter, forms)
}

// forEachForm runs fn for every form in forms and asserts that all forms
// produce identical core outcomes (Row 29 two-form parity).
func forEachForm(r testRunner, forms []string, rowName string, fn func(sub testRunner, form string) Outcome) {
	r.Helper()
	r.Run(rowName, func(group testRunner) {
		var (
			firstForm string
			firstOut  Outcome
			haveFirst bool
		)
		for _, form := range forms {
			f := form
			var got Outcome
			group.Run("form="+f, func(sub testRunner) {
				got = fn(sub, f)
			})
			if !haveFirst {
				firstForm = f
				firstOut = got
				haveFirst = true
			} else if got.Served != firstOut.Served || got.Refused != firstOut.Refused || got.ServedMockName != firstOut.ServedMockName {
				group.Errorf("Row 29 two-form parity mismatch in %s: form=%q (served=%v refused=%v mock=%q) vs form=%q (served=%v refused=%v mock=%q)",
					rowName, firstForm, firstOut.Served, firstOut.Refused, firstOut.ServedMockName,
					f, got.Served, got.Refused, got.ServedMockName)
			}
		}
	})
}

// kitUUID returns a deterministic high-entropy RFC 4122 v4 UUID for (family, n)
// that passes real dynamic UUID detectors (Shannon entropy >= 2.8, distinct hex
// digits >= 10, max single hex digit count <= 8; well above dynamicval.IsUUID's
// (2.4, 6, 14) floor so real parsers never misclassify kit UUIDs as fixtures).
func kitUUID(family string, n int) string {
	var buf [64]byte
	b := append(buf[:0], "whokit-uuid:"...)
	b = append(b, family...)
	b = append(b, ':')
	b = binary.LittleEndian.AppendUint64(b, uint64(n))
	sum := sha256.Sum256(b)
	for {
		sum[6] = (sum[6] & 0x0f) | 0x40 // RFC 4122 version 4
		sum[8] = (sum[8] & 0x3f) | 0x80 // RFC 4122 variant 10
		u := fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
			sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
		if kitUUIDHasHighEntropy(u, 2.8, 10, 8) {
			return u
		}
		sum = sha256.Sum256(sum[:])
	}
}

// kitUUIDHasHighEntropy validates RFC 4122 v4 hyphenated UUID syntax and hex
// entropy thresholds matching dynamicval.IsUUID's high-entropy guard.
func kitUUIDHasHighEntropy(u string, minEntropy float64, minDistinct, maxFreq int) bool {
	if len(u) != 36 || u[8] != '-' || u[13] != '-' || u[18] != '-' || u[23] != '-' {
		return false
	}
	if u[14] != '4' {
		return false
	}
	switch u[19] {
	case '8', '9', 'a', 'b', 'A', 'B':
	default:
		return false
	}
	var counts [16]int
	for i := 0; i < len(u); i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		c := u[i]
		var nib int
		switch {
		case c >= '0' && c <= '9':
			nib = int(c - '0')
		case c >= 'a' && c <= 'f':
			nib = int(c-'a') + 10
		case c >= 'A' && c <= 'F':
			nib = int(c-'A') + 10
		default:
			return false
		}
		counts[nib]++
	}
	distinct := 0
	top := 0
	entropy := 0.0
	for _, cnt := range counts {
		if cnt == 0 {
			continue
		}
		distinct++
		if cnt > top {
			top = cnt
		}
		p := float64(cnt) / 32.0
		entropy -= p * math.Log2(p)
	}
	return distinct >= minDistinct && top <= maxFreq && entropy >= minEntropy
}
