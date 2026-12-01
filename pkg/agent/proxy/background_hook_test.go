package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	yamlLib "gopkg.in/yaml.v3"
)

func TestDeclaredBackgroundMissClassifier_ZeroRecordingsAndGuards(t *testing.T) {
	core, logs := observer.New(zap.DebugLevel)
	p := &Proxy{logger: zap.New(core), errChannel: make(chan error, 32)}
	p.SetBackgroundMissClassifier(func(r *models.MockMismatchReport) string {
		if r.Protocol != "MongoDB" {
			return ""
		}
		switch r.ActualSummary {
		case "listIndexes on uiTestSetJoins":
			return "ui-join-backfill-list-indexes"
		case "find on e2eRecs":
			return "e2e-pack-sweep"
		default:
			return ""
		}
	})

	p.BeginTestErrorCapture()

	// 1. Declared background calls with 0 recordings -> Background=true, BackgroundRule=<id>, CountsAgainstTest=false.
	declaredOrig := make([]*models.MockMismatchReport, 0, 2)
	for _, summary := range []string{"listIndexes on uiTestSetJoins", "find on e2eRecs"} {
		rep := &models.MockMismatchReport{
			Protocol:      "MongoDB",
			ActualSummary: summary,
			MatchPhase:    models.MatchPhaseNoMocks,
		}
		declaredOrig = append(declaredOrig, rep)
		p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, summary), rep), 0, 0, nil)
	}

	// 2. Undeclared call with 0 recordings -> Background=false, BackgroundRule="", CountsAgainstTest=true.
	undeclared := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "find on users",
		MatchPhase:    models.MatchPhaseNoMocks,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: find on users", models.ErrNoMockMatched), undeclared), 0, 0, nil)

	// 3. Guards: TrailsOf, NotOwned, MissExtraCall, Answer, MatchPhaseNoRequest,
	// and already-Background must NEVER be overridden by the declared classifier.
	trails := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "find on e2eRecs",
		MatchPhase:    models.MatchPhaseNoMocks,
		TrailsOf:      "o::TestEarlier",
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: trails", models.ErrNoMockMatched), trails), 0, 0, nil)

	notOwned := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "find on e2eRecs",
		MatchPhase:    models.MatchPhaseBody,
		NotOwned:      true,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: notOwned", models.ErrNoMockMatched), notOwned), 0, 0, nil)

	extra := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "find on e2eRecs",
		MatchPhase:    models.MatchPhaseExhausted,
		MissKind:      models.MissExtraCall,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: extra", models.ErrNoMockMatched), extra), 0, 0, nil)

	answered := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "find on e2eRecs",
		MatchPhase:    models.MatchPhaseBody,
		Answer:        models.AnswerProvisional,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: answered", models.ErrNoMockMatched), answered), 0, 0, nil)

	noReq := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "find on e2eRecs",
		MatchPhase:    models.MatchPhaseNoRequest,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: noReq", models.ErrNoMockMatched), noReq), 0, 0, nil)

	alreadyBg := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "find on e2eRecs",
		MatchPhase:    models.MatchPhaseExhausted,
		Background:    true,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: alreadyBg", models.ErrNoMockMatched), alreadyBg), 0, 0, nil)

	got, err := p.GetMockErrors(context.Background())
	if err != nil {
		t.Fatalf("GetMockErrors: %v", err)
	}
	if len(got) != 9 {
		t.Fatalf("got %d misses, want 9: %+v", len(got), got)
	}

	// Declared zero-recording calls must be Background=true, carry their rule ID,
	// not count against the test, and never mutate the parser's original report.
	wantDeclared := []struct {
		summary string
		ruleID  string
	}{
		{"listIndexes on uiTestSetJoins", "ui-join-backfill-list-indexes"},
		{"find on e2eRecs", "e2e-pack-sweep"},
	}
	for i, w := range wantDeclared {
		if got[i].ActualSummary != w.summary {
			t.Fatalf("got[%d].ActualSummary = %q, want %q", i, got[i].ActualSummary, w.summary)
		}
		if !got[i].Background || got[i].BackgroundRule != w.ruleID || got[i].CountsAgainstTest() {
			t.Errorf("declared background %q: Background=%v BackgroundRule=%q CountsAgainstTest=%v; want true, %q, false",
				w.summary, got[i].Background, got[i].BackgroundRule, got[i].CountsAgainstTest(), w.ruleID)
		}
		if declaredOrig[i].Background || declaredOrig[i].BackgroundRule != "" {
			t.Errorf("parser original report %d was mutated: Background=%v BackgroundRule=%q", i, declaredOrig[i].Background, declaredOrig[i].BackgroundRule)
		}
	}

	// Verify the mismatch log line includes background_rule for declared hits.
	loggedRules := map[string]bool{}
	for _, entry := range logs.All() {
		if entry.Message != "mock mismatch: no matching mock for outgoing call" {
			continue
		}
		if v, ok := entry.ContextMap()["background_rule"].(string); ok && v != "" {
			loggedRules[v] = true
		}
	}
	for _, w := range wantDeclared {
		if !loggedRules[w.ruleID] {
			t.Errorf("mismatch log missing background_rule=%q; logged=%v", w.ruleID, loggedRules)
		}
	}

	// Undeclared call must stay Background=false and count against test.
	if got[2].Background || got[2].BackgroundRule != "" || !got[2].CountsAgainstTest() {
		t.Errorf("undeclared %q: Background=%v BackgroundRule=%q CountsAgainstTest=%v; want false, \"\", true",
			got[2].ActualSummary, got[2].Background, got[2].BackgroundRule, got[2].CountsAgainstTest())
	}

	// Guards must never be marked Background=true.
	for idx, label := range map[int]string{3: "TrailsOf", 4: "NotOwned", 5: "MissExtraCall"} {
		if got[idx].Background || got[idx].BackgroundRule != "" || !got[idx].CountsAgainstTest() {
			t.Errorf("guarded (%s): Background=%v BackgroundRule=%q CountsAgainstTest=%v; want false, \"\", true",
				label, got[idx].Background, got[idx].BackgroundRule, got[idx].CountsAgainstTest())
		}
	}
	// Answered call (idx 6) must never be stamped Background=true or BackgroundRule.
	if got[6].Background || got[6].BackgroundRule != "" || got[6].Answer != models.AnswerProvisional {
		t.Errorf("guarded (Answer): Background=%v BackgroundRule=%q Answer=%q; want false, \"\", %q",
			got[6].Background, got[6].BackgroundRule, got[6].Answer, models.AnswerProvisional)
	}
	// No-request close (idx 7) must never be stamped Background=true or BackgroundRule.
	if got[7].Background || got[7].BackgroundRule != "" || got[7].MatchPhase != models.MatchPhaseNoRequest {
		t.Errorf("guarded (MatchPhaseNoRequest): Background=%v BackgroundRule=%q MatchPhase=%q; want false, \"\", %q",
			got[7].Background, got[7].BackgroundRule, got[7].MatchPhase, models.MatchPhaseNoRequest)
	}
	// Already-Background (recording-matched, idx 8) keeps Background=true and BackgroundRule="".
	if !got[8].Background || got[8].BackgroundRule != "" {
		t.Errorf("already-Background: Background=%v BackgroundRule=%q; want true, \"\"",
			got[8].Background, got[8].BackgroundRule)
	}

	// Clearing the classifier restores default Background=false.
	p.SetBackgroundMissClassifier(nil)
	p.BeginTestErrorCapture()
	cleared := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "listIndexes on uiTestSetJoins",
		MatchPhase:    models.MatchPhaseNoMocks,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: cleared", models.ErrNoMockMatched), cleared), 0, 0, nil)
	afterClear, err := p.GetMockErrors(context.Background())
	if err != nil || len(afterClear) != 1 {
		t.Fatalf("after clear: got %+v, err=%v; want 1", afterClear, err)
	}
	if afterClear[0].Background || afterClear[0].BackgroundRule != "" || !afterClear[0].CountsAgainstTest() {
		t.Errorf("after clearing classifier: Background=%v BackgroundRule=%q CountsAgainstTest=%v; want false, \"\", true",
			afterClear[0].Background, afterClear[0].BackgroundRule, afterClear[0].CountsAgainstTest())
	}
}

// TestDeclaredBackgroundMissClassifier_RowAAndSiblingBackgroundClosestMock
// proves Row A protection:
//   - A miss whose ClosestMock is the open test's own recording (not a
//     background recording, and not ClosestOnAnotherRoute) MUST NOT be classified
//     as declared background (CountsAgainstTest() == true).
//   - A miss whose ClosestMock is a background recording (e.g. a sibling worker
//     recording or an exhausted background recording) IS classified, keeps its
//     ClosestMock intact on the stamped report, and receives BackgroundRule.
//   - A miss with ClosestOnAnotherRoute == true (e.g. HTTP Levenshtein closest
//     on an unrelated route) IS classified.
//   - When the classifier returns "" but records a diagnostic note in NextSteps
//     (e.g. no request body for a where rule), the note propagates onto a copy
//     without mutating the parser's original report.
func TestDeclaredBackgroundMissClassifier_RowAAndSiblingBackgroundClosestMock(t *testing.T) {
	mm := NewMockManager(nil, nil, zap.NewNop())
	ownMock := &models.Mock{Name: "mock-own-1", Kind: models.Mongo}
	workerMock := &models.Mock{Name: "mock-worker-pat", Kind: models.Mongo}
	mm.SeedBackgroundRecordings([]models.BackgroundRecording{
		{Mock: workerMock, Startup: false},
	})
	mm.exact.view.Store(&exactView{
		test:  "pkg::TestOwn",
		owned: []*models.Mock{ownMock},
		index: map[string]int{ownMock.Name: 0},
	})

	p := &Proxy{logger: zap.NewNop(), errChannel: make(chan error, 32), mockManager: mm}
	var sawClosest []string
	p.SetBackgroundMissClassifier(func(r *models.MockMismatchReport) string {
		sawClosest = append(sawClosest, r.ClosestMock)
		if r.ActualSummary == "insert on janitor_leases" && r.ReceivedReq == "" {
			r.NextSteps = "declared rule ui-data-sweep-lease could not be checked: no request body"
			return ""
		}
		if r.Protocol == "MongoDB" {
			return "e2e-pack-sweep"
		}
		if r.Protocol == "HTTP" {
			return "http-health-bg"
		}
		return ""
	})

	p.BeginTestErrorCapture()

	// Row A: test's own drifted recording -> MUST NOT be classified.
	rowA := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "find on e2eRecs",
		MatchPhase:    models.MatchPhaseBody,
		ClosestMock:   "mock-own-1",
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: rowA", models.ErrNoMockMatched), rowA), 0, 0, nil)

	// Sibling/exhausted background recording as ClosestMock -> allowed, keeps ClosestMock.
	siblingBg := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "insert on janitor_leases",
		MatchPhase:    models.MatchPhaseBody,
		ClosestMock:   "mock-worker-pat",
		ReceivedReq:   `{"cmd":{"insert":"janitor_leases","$db":"api-server"}}`,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: siblingBg", models.ErrNoMockMatched), siblingBg), 0, 0, nil)

	// HTTP miss with ClosestOnAnotherRoute=true -> allowed.
	httpOther := &models.MockMismatchReport{
		Protocol:              "HTTP",
		ActualSummary:         "GET /healthz",
		Destination:           "localhost:8200",
		MatchPhase:            models.MatchPhaseBody,
		ClosestMock:           "mock-own-http",
		ClosestOnAnotherRoute: true,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: httpOther", models.ErrNoMockMatched), httpOther), 0, 0, nil)

	// Unchecked where rule (no body): classifier returns "" and sets diagnostic NextSteps.
	noBody := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "insert on janitor_leases",
		MatchPhase:    models.MatchPhaseNoMocks,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: noBody", models.ErrNoMockMatched), noBody), 0, 0, nil)

	got, err := p.GetMockErrors(context.Background())
	if err != nil {
		t.Fatalf("GetMockErrors: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d misses, want 4: %+v", len(got), got)
	}

	// Row A must NOT be classified.
	if got[0].Background || got[0].BackgroundRule != "" || !got[0].CountsAgainstTest() {
		t.Errorf("Row A (own ClosestMock=%q): Background=%v BackgroundRule=%q CountsAgainstTest=%v; want false, \"\", true",
			got[0].ClosestMock, got[0].Background, got[0].BackgroundRule, got[0].CountsAgainstTest())
	}

	// Sibling background recording IS classified, keeps ClosestMock, and classifier saw ClosestMock="".
	if !got[1].Background || got[1].BackgroundRule != "e2e-pack-sweep" || got[1].ClosestMock != "mock-worker-pat" || got[1].CountsAgainstTest() {
		t.Errorf("sibling background ClosestMock: Background=%v BackgroundRule=%q ClosestMock=%q CountsAgainstTest=%v; want true, e2e-pack-sweep, mock-worker-pat, false",
			got[1].Background, got[1].BackgroundRule, got[1].ClosestMock, got[1].CountsAgainstTest())
	}
	if len(sawClosest) < 1 || sawClosest[0] != "" {
		t.Errorf("classifier for sibling background saw ClosestMock=%q, want cleared \"\"", sawClosest)
	}

	// HTTP ClosestOnAnotherRoute IS classified.
	if !got[2].Background || got[2].BackgroundRule != "http-health-bg" || got[2].CountsAgainstTest() {
		t.Errorf("HTTP ClosestOnAnotherRoute: Background=%v BackgroundRule=%q CountsAgainstTest=%v; want true, http-health-bg, false",
			got[2].Background, got[2].BackgroundRule, got[2].CountsAgainstTest())
	}

	// No-body diagnostic propagates onto the miss without mutating the parser's original report.
	if got[3].Background || got[3].BackgroundRule != "" || !strings.Contains(got[3].NextSteps, "declared rule ui-data-sweep-lease could not be checked: no request body") {
		t.Errorf("no-body diagnostic: Background=%v BackgroundRule=%q NextSteps=%q", got[3].Background, got[3].BackgroundRule, got[3].NextSteps)
	}
	if noBody.NextSteps != "" {
		t.Errorf("parser original report NextSteps was mutated to %q", noBody.NextSteps)
	}
}

func TestDeclaredBackgroundMissClassifier_ConcurrentRace(t *testing.T) {
	p := &Proxy{logger: zap.NewNop(), errChannel: make(chan error, 128)}
	p.BeginTestErrorCapture()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 32; i++ {
			if i%2 == 0 {
				p.SetBackgroundMissClassifier(func(r *models.MockMismatchReport) string {
					if r.ActualSummary == "listIndexes on uiTestSetJoins" {
						return "ui-join-backfill-list-indexes"
					}
					return ""
				})
			} else {
				p.SetBackgroundMissClassifier(nil)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 32; i++ {
			rep := &models.MockMismatchReport{
				Protocol:      "MongoDB",
				ActualSummary: "listIndexes on uiTestSetJoins",
				MatchPhase:    models.MatchPhaseNoMocks,
			}
			p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: race", models.ErrNoMockMatched), rep), 0, 0, nil)
		}
	}()
	wg.Wait()
	if _, err := p.GetMockErrors(context.Background()); err != nil {
		t.Fatalf("GetMockErrors: %v", err)
	}
}

// TestDeclaredBackgroundMissClassifier_MatchBodyDroppedAndNotPersisted proves:
//   - MatchBody is delivered to the in-process classifier when ReceivedReq is empty
//     on both shallow-copied and in-place report paths.
//   - The proxy immediately clears MatchBody on both the emitted report copy and
//     the parser's original report (reachable via ParserError.Err) on every path
//     (classified, unclassified, guarded, and no classifier).
//   - Neither UnmatchedCall nor marshaled JSON/YAML of MockMismatchReport or
//     UnmatchedCall ever persists a live value from MatchBody.
func TestDeclaredBackgroundMissClassifier_MatchBodyDroppedAndNotPersisted(t *testing.T) {
	const secret = "pod-S3CR3T-token"
	mm := NewMockManager(nil, nil, zap.NewNop())
	ownMock := &models.Mock{Name: "mock-own-1", Kind: models.Mongo}
	mm.exact.view.Store(&exactView{
		test:  "pkg::TestOwn",
		owned: []*models.Mock{ownMock},
		index: map[string]int{ownMock.Name: 0},
	})

	p := &Proxy{logger: zap.NewNop(), errChannel: make(chan error, 32), mockManager: mm}
	var classifierSaw []string
	p.SetBackgroundMissClassifier(func(r *models.MockMismatchReport) string {
		classifierSaw = append(classifierSaw, r.GetMatchBody())
		if strings.Contains(r.GetMatchBody(), `"ui-app-data-sweep:lease"`) {
			return "ui-data-sweep-lease"
		}
		return ""
	})

	p.BeginTestErrorCapture()

	mkRep := func(summary, closest, body string) *models.MockMismatchReport {
		r := &models.MockMismatchReport{
			Protocol:      "MongoDB",
			ActualSummary: summary,
			MatchPhase:    models.MatchPhaseNoMocks,
			ClosestMock:   closest,
		}
		r.SetMatchBody(body)
		return r
	}

	origClassified := mkRep(
		"insert on janitor_leases", "",
		`{"cmd":{"insert":"janitor_leases","$db":"api-server"},"docs":{"identifier":"documents","msgs":{"0":{"_id":"ui-app-data-sweep:lease","owner":"`+secret+`"}}}}`,
	)
	origUnclassified := mkRep(
		"insert on audit_logs", "",
		`{"cmd":{"insert":"audit_logs","$db":"api-server"},"docs":{"identifier":"documents","msgs":{"0":{"_id":"audit-1","owner":"`+secret+`"}}}}`,
	)
	origGuarded := mkRep(
		"insert on janitor_leases", "mock-own-1",
		`{"cmd":{"insert":"janitor_leases","$db":"api-server"},"docs":{"identifier":"documents","msgs":{"0":{"_id":"ui-app-data-sweep:lease","owner":"`+secret+`"}}}}`,
	)
	// In-place report: At, Destination, PathTag, and HostTag are already set
	// (with pid == 0) so no earlier shallow-copy stamping fires (origReport == r).
	origInPlaceClassified := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "insert on janitor_leases",
		MatchPhase:    models.MatchPhaseNoMocks,
		At:            time.Now(),
		Destination:   "127.0.0.1:27017",
		PathTag:       "mongo",
		HostTag:       "mongo",
	}
	origInPlaceClassified.SetMatchBody(`{"cmd":{"insert":"janitor_leases","$db":"api-server"},"docs":{"identifier":"documents","msgs":{"0":{"_id":"ui-app-data-sweep:lease","owner":"` + secret + `"}}}}`)
	for _, r := range []*models.MockMismatchReport{origClassified, origUnclassified, origGuarded, origInPlaceClassified} {
		p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, r.ActualSummary), r), 0, 0, nil)
	}

	// Also verify MatchBody is dropped when no classifier is installed.
	p.SetBackgroundMissClassifier(nil)
	origNoClassifier := mkRep(
		"insert on audit_logs", "",
		`{"cmd":{"insert":"audit_logs","$db":"api-server"},"docs":{"identifier":"documents","msgs":{"0":{"_id":"audit-2","owner":"`+secret+`"}}}}`,
	)
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: no classifier", models.ErrNoMockMatched), origNoClassifier), 0, 0, nil)

	// Drain errChannel before GetMockErrors checks captured misses? No: GetMockErrors
	// reads pendingMockErrors which is populated by draining errChannel; inspect
	// every ParserError on errChannel directly first, then push back for GetMockErrors.
	var emitted []models.ParserError
	for len(p.errChannel) > 0 {
		err := <-p.errChannel
		var pe models.ParserError
		if !errors.As(err, &pe) || pe.MismatchReport == nil {
			t.Fatalf("unexpected errChannel entry: %T %v", err, err)
		}
		if pe.MismatchReport.GetMatchBody() != "" {
			t.Errorf("emitted report %d still retains MatchBody=%q; proxy must clear it immediately", len(emitted), pe.MismatchReport.GetMatchBody())
		}
		var rep mismatchReporter
		if !errors.As(pe.Err, &rep) || rep == nil || rep.MismatchReport() == nil {
			t.Fatalf("emitted ParserError %d missing wrapped mismatchReporter", len(emitted))
		}
		if rep.MismatchReport().GetMatchBody() != "" {
			t.Errorf("emitted ParserError %d wrapped report still retains MatchBody=%q", len(emitted), rep.MismatchReport().GetMatchBody())
		}
		emitted = append(emitted, pe)
	}
	if len(emitted) != 5 {
		t.Fatalf("emitted %d errors, want 5", len(emitted))
	}
	// Re-enqueue so GetMockErrors produces UnmatchedCalls from the exact emitted reports.
	for _, pe := range emitted {
		p.errChannel <- pe
	}

	got, err := p.GetMockErrors(context.Background())
	if err != nil {
		t.Fatalf("GetMockErrors: %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("got %d misses, want 5", len(got))
	}
	if len(classifierSaw) != 3 || !strings.Contains(classifierSaw[0], secret) || !strings.Contains(classifierSaw[1], secret) || !strings.Contains(classifierSaw[2], secret) {
		t.Fatalf("classifier did not receive MatchBody on all 3 unguarded misses (incl. in-place): %v", classifierSaw)
	}
	for _, idx := range []int{0, 3} {
		if !got[idx].Background || got[idx].BackgroundRule != "ui-data-sweep-lease" {
			t.Errorf("classified miss[%d] = %+v; want Background=true BackgroundRule=ui-data-sweep-lease", idx, got[idx])
		}
	}
	for _, idx := range []int{1, 2, 4} {
		if got[idx].Background || got[idx].BackgroundRule != "" {
			t.Errorf("miss[%d] = %+v; want Background=false BackgroundRule=\"\"", idx, got[idx])
		}
	}

	// Verify MatchBody was cleared on the parser's original reports too so
	// ParserError.Err never retains live request bodies in miss accumulators.
	for i, orig := range []*models.MockMismatchReport{origClassified, origUnclassified, origGuarded, origInPlaceClassified, origNoClassifier} {
		if orig.GetMatchBody() != "" {
			t.Errorf("parser original report %d still retains MatchBody = %q, want empty", i, orig.GetMatchBody())
		}
	}
	// Verify marshaling a report carrying MatchBody (JSON or YAML) NEVER
	// serializes MatchBody.
	freshWithSecret := &models.MockMismatchReport{
		Protocol:  "mongo",
		Operation: "insert on janitor_leases",
		MatchBody: `{"insert":"janitor_leases","$db":"keploy-cloud","secret":"` + secret + `"}`,
	}
	jb, err := json.Marshal(freshWithSecret)
	if err != nil {
		t.Fatalf("json.Marshal(freshWithSecret): %v", err)
	}
	yb, err := yamlLib.Marshal(freshWithSecret)
	if err != nil {
		t.Fatalf("yaml.Marshal(freshWithSecret): %v", err)
	}
	if strings.Contains(string(jb), secret) || strings.Contains(string(yb), secret) {
		t.Errorf("MockMismatchReport serialized MatchBody secret:\njson=%s\nyaml=%s", jb, yb)
	}

	// Verify UnmatchedCalls carry no ReceivedReq and no live value in JSON/YAML.
	for i, uc := range got {
		if uc.ReceivedReq != "" {
			t.Errorf("UnmatchedCall[%d].ReceivedReq = %q, want empty", i, uc.ReceivedReq)
		}
		jb, err := json.Marshal(uc)
		if err != nil {
			t.Fatalf("json.Marshal(uc[%d]): %v", i, err)
		}
		yb, err := yamlLib.Marshal(uc)
		if err != nil {
			t.Fatalf("yaml.Marshal(uc[%d]): %v", i, err)
		}
		if strings.Contains(string(jb), secret) || strings.Contains(string(yb), secret) {
			t.Errorf("UnmatchedCall[%d] persisted live MatchBody secret:\njson=%s\nyaml=%s", i, jb, yb)
		}
	}
}
