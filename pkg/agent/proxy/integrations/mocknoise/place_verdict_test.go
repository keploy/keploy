package mocknoise

import (
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

func mkPlaceTestMock(name string, meta map[string]string, noise []string, reqBodyNoise map[string][]string, recCust, recMaskedVal string) *models.Mock {
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				StatementID: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: recCust},
					{Type: uint16(mysql.FieldTypeVarString), Value: recMaskedVal},
				},
			},
		},
	}
	req.SetStoredQuery("SELECT val FROM items WHERE customer = ? AND email = ?")
	m := &models.Mock{
		Kind:  models.MySQL,
		Name:  name,
		Noise: noise,
		Spec: models.MockSpec{
			Metadata:      meta,
			ReqBodyNoise:  reqBodyNoise,
			MySQLRequests: []mysql.Request{req},
		},
	}
	return m
}

func TestRequestPlaceMatcher_RulesAtoD_ModernRequestMasked(t *testing.T) {
	const (
		recCust     = "11111111-2222-4333-8444-000000000001"
		otherCust   = "99999999-8888-4777-8666-000000000099"
		maskedEmail = "zqxkw@example.com"
		liveEmail   = "alice@example.com"
	)

	// Realistic v3.13.25 request-masked email recording: explicit Noise +
	// keployPIIFields (without keployPIINoise).
	m := mkPlaceTestMock(
		"rec-mail-1",
		map[string]string{
			PIIMetadataKey:       "v1:deadbeef",
			PIIFieldsMetadataKey: "email: mysql.email",
		},
		[]string{`^zqxkw@example\.com$`},
		nil,
		recCust,
		maskedEmail,
	)

	rpm := NewRequestPlaceMatcher(m)
	if !rpm.HasRequestMask() {
		t.Fatal("expected HasRequestMask=true")
	}
	if !rpm.AllowsPerPlaceIndexing() {
		t.Fatal("expected AllowsPerPlaceIndexing=true for modern explicit-Noise recording")
	}
	if rpm.IsWholeRequestUnclear() {
		t.Fatal("expected IsWholeRequestUnclear=false")
	}
	if rpm.IsPlaceMasked("customer", recCust) {
		t.Fatal("clear customer slot must not be marked masked")
	}
	if !rpm.IsPlaceMasked("email", maskedEmail) {
		t.Fatal("masked email slot must be marked masked")
	}

	// Rule (a): clear customer differs while email is masked -> PlaceDifferent,
	// HasClearMismatch=true; masked email NEVER excuses customer mismatch.
	sumForeign := rpm.ComparePlaces([]RequestPlace{
		{Path: "customer", Recorded: recCust, Live: otherCust},
		{Path: "email", Recorded: maskedEmail, Live: liveEmail},
	})
	if len(sumForeign.Verdicts) != 2 {
		t.Fatalf("len(Verdicts)=%d, want 2", len(sumForeign.Verdicts))
	}
	if sumForeign.Verdicts[0].Verdict != PlaceDifferent {
		t.Fatalf("customer verdict = %s, want different", sumForeign.Verdicts[0].Verdict)
	}
	if sumForeign.Verdicts[1].Verdict != PlaceMasked || !sumForeign.Verdicts[1].FormCompatible {
		t.Fatalf("email verdict = %+v, want masked+FormCompatible", sumForeign.Verdicts[1])
	}
	if !sumForeign.HasClearMismatch || sumForeign.HasClearDecision {
		t.Fatalf("foreign summary = %+v, want HasClearMismatch=true HasClearDecision=false", sumForeign)
	}

	// Rule (c): clear customer matches while email is masked -> customer=equal,
	// email=masked (NEVER equal!), HasClearDecision=true.
	sumOwn := rpm.ComparePlaces([]RequestPlace{
		{Path: "customer", Recorded: recCust, Live: recCust},
		{Path: "email", Recorded: maskedEmail, Live: liveEmail},
	})
	if sumOwn.Verdicts[0].Verdict != PlaceEqual {
		t.Fatalf("customer verdict = %s, want equal", sumOwn.Verdicts[0].Verdict)
	}
	if sumOwn.Verdicts[1].Verdict != PlaceMasked {
		t.Fatalf("masked email must NEVER count as equal, got %s", sumOwn.Verdicts[1].Verdict)
	}
	if sumOwn.EqualCount != 1 || sumOwn.DifferentCount != 0 || sumOwn.MaskedCount != 1 {
		t.Fatalf("counts = (eq=%d diff=%d mask=%d), want (1,0,1)", sumOwn.EqualCount, sumOwn.DifferentCount, sumOwn.MaskedCount)
	}
	if !sumOwn.HasClearDecision || sumOwn.HasClearMismatch || sumOwn.AllMaskedOrEmpty {
		t.Fatalf("own summary = %+v, want HasClearDecision=true", sumOwn)
	}

	// Rule (b): even when recorded == live at a masked place (e.g. colliding
	// placeholder) with NO clear places, it must be PlaceMasked (AllMaskedOrEmpty),
	// never PlaceEqual.
	sumMaskedOnly := rpm.ComparePlaces([]RequestPlace{
		{Path: "email", Recorded: maskedEmail, Live: maskedEmail},
	})
	if sumMaskedOnly.Verdicts[0].Verdict != PlaceMasked {
		t.Fatalf("masked place with identical placeholder got %s, want masked", sumMaskedOnly.Verdicts[0].Verdict)
	}
	if !sumMaskedOnly.AllMaskedOrEmpty || sumMaskedOnly.HasClearDecision {
		t.Fatalf("masked-only summary = %+v, want AllMaskedOrEmpty=true", sumMaskedOnly)
	}
}

func TestRequestPlaceMatcher_MaskedPasswordHash_ClearID(t *testing.T) {
	const (
		recID      = "11111111-2222-4333-8444-000000000001"
		newID      = "99999999-8888-4777-8666-000000000001"
		maskedHash = "$2b$10$REDACTEDBCRYPTHASH00000000000000000000000000000000000"
		liveHash   = "$2b$10$LIVEBCRYPTHASH999999999999999999999999999999999999999"
	)
	m := mkPlaceTestMock(
		"masked-hash-1",
		map[string]string{
			PIIMetadataKey:       "v1:deadbeef",
			PIINoiseMetadataKey:  "1",
			PIIFieldsMetadataKey: "password: mysql.password",
		},
		[]string{`^\$2b\$10\$REDACTEDBCRYPTHASH00000000000000000000000000000000000$`},
		nil,
		recID,
		maskedHash,
	)

	rpm := NewRequestPlaceMatcher(m)
	if !rpm.AllowsPerPlaceIndexing() {
		t.Fatal("masked-hash modern recording must allow per-place indexing")
	}
	if rpm.IsPlaceMasked("id", recID) {
		t.Fatal("clear reference id must stay unmasked for write UUID repeat guard")
	}
	if !rpm.IsPlaceMasked("password_hash", maskedHash) {
		t.Fatal("masked password_hash must be marked masked")
	}

	// Never-recorded reference id -> PlaceDifferent (refused).
	s := rpm.ComparePlaces([]RequestPlace{
		{Path: "id", Recorded: recID, Live: newID},
		{Path: "password_hash", Recorded: maskedHash, Live: liveHash},
	})
	if !s.HasClearMismatch || s.Verdicts[0].Verdict != PlaceDifferent || s.Verdicts[1].Verdict != PlaceMasked {
		t.Fatalf("unexpected masked-hash mismatch summary: %+v", s)
	}
}

func TestRequestPlaceMatcher_DeterministicRemasker(t *testing.T) {
	const (
		maskedEmail = "hmac_9a8b7c6d@masked.invalid"
		goodLive    = "alice@acme.com"
		badLive     = "bob@acme.com"
	)
	m := mkPlaceTestMock(
		"remask-1",
		map[string]string{
			PIIMetadataKey:       "v1:keyed",
			PIINoiseMetadataKey:  "1",
			PIIFieldsMetadataKey: "email: body.email",
		},
		[]string{`^hmac_9a8b7c6d@masked\.invalid$`},
		nil,
		"cust-1",
		maskedEmail,
	)
	remask := func(_ *models.Mock, _, _, liveVal string) (string, bool) {
		if liveVal == goodLive {
			return maskedEmail, true
		}
		return "hmac_00000000@masked.invalid", true
	}

	rpm := NewRequestPlaceMatcherWithRemasker(m, remask)
	eqEv := rpm.EvalPlace("email", maskedEmail, goodLive)
	if eqEv.Verdict != PlaceEqual || !eqEv.UsedRemask {
		t.Fatalf("remask equal got %+v, want PlaceEqual+UsedRemask", eqEv)
	}
	diffEv := rpm.EvalPlace("email", maskedEmail, badLive)
	if diffEv.Verdict != PlaceDifferent || !diffEv.UsedRemask {
		t.Fatalf("remask different got %+v, want PlaceDifferent+UsedRemask", diffEv)
	}
}

func TestRequestPlaceMatcher_BlankedDroppedAndLegacyInDoubt(t *testing.T) {
	t.Run("blanked fails closed to PlaceMasked", func(t *testing.T) {
		m := mkPlaceTestMock("blank-1", map[string]string{PIIMetadataKey: PIIBlankedStamp}, nil, nil, "", "")
		rpm := NewRequestPlaceMatcher(m)
		if !rpm.IsWholeRequestUnclear() || rpm.AllowsPerPlaceIndexing() {
			t.Fatalf("blanked must be wholeReqUnclear=true allowPerPlaceIdx=false")
		}
		s := rpm.ComparePlaces([]RequestPlace{{Path: "customer", Recorded: "", Live: "cust-1"}})
		if !s.AllMaskedOrEmpty || s.HasClearDecision || s.HasClearMismatch {
			t.Fatalf("blanked summary = %+v, want AllMaskedOrEmpty", s)
		}
	})

	t.Run("keployPIIUnmasked dropped request fails closed to PlaceMasked", func(t *testing.T) {
		m := mkPlaceTestMock("drop-1", map[string]string{
			PIIMetadataKey:         "v1:deadbeef",
			piiUnmaskedMetadataKey: "kafka-bytes-dropped",
		}, nil, nil, "cust-1", "x")
		rpm := NewRequestPlaceMatcher(m)
		if !rpm.IsWholeRequestUnclear() || rpm.AllowsPerPlaceIndexing() {
			t.Fatalf("dropped request must be wholeReqUnclear=true allowPerPlaceIdx=false")
		}
		if ev := rpm.EvalPlace("customer", "cust-1", "cust-1"); ev.Verdict != PlaceMasked {
			t.Fatalf("dropped request must never return PlaceEqual, got %+v", ev)
		}
	})

	t.Run("legacy v3.13.23 without Noise disables per-place indexing but still rejects clear customer mismatch", func(t *testing.T) {
		m := mkPlaceTestMock("legacy-1", map[string]string{
			PIIMetadataKey:       "v1:legacy",
			PIIFieldsMetadataKey: "email: mysql.email",
		}, nil, nil, "cust-1", "masked@example.invalid")
		rpm := NewRequestPlaceMatcher(m)
		if rpm.AllowsPerPlaceIndexing() {
			t.Fatal("legacy unnoised recording must return AllowsPerPlaceIndexing=false")
		}
		s := rpm.ComparePlaces([]RequestPlace{
			{Path: "customer", Recorded: "cust-1", Live: "cust-2"},
			{Path: "email", Recorded: "masked@example.invalid", Live: "real@corp.com"},
		})
		if !s.HasClearMismatch || s.Verdicts[0].Verdict != PlaceDifferent || s.Verdicts[1].Verdict != PlaceMasked {
			t.Fatalf("legacy mismatch summary = %+v", s)
		}
	})

	t.Run("embedded substring mask inside compound value returns PlaceMasked", func(t *testing.T) {
		m := mkPlaceTestMock("embed-1", map[string]string{
			PIIMetadataKey:      "v1:deadbeef",
			PIINoiseMetadataKey: "1",
		}, []string{`^redacted@example\.invalid$`}, nil, "cust-1", `{"email":"redacted@example.invalid"}`)
		rpm := NewRequestPlaceMatcher(m)
		if !rpm.IsPlaceMasked("payload", `{"email":"redacted@example.invalid"}`) {
			t.Fatal("compound value embedding a noisy token must be marked masked")
		}
		evSameForm := rpm.EvalPlace("payload", `{"email":"redacted@example.invalid"}`, `{"email":"alicebob@example.invalid"}`)
		if evSameForm.Verdict != PlaceMasked || !evSameForm.FormCompatible {
			t.Fatalf("embedded mask same-form eval = %+v, want PlaceMasked+FormCompatible", evSameForm)
		}
		evDiffLen := rpm.EvalPlace("payload", `{"email":"redacted@example.invalid"}`, `{"email":"live@corp.com"}`)
		if evDiffLen.Verdict != PlaceMasked || evDiffLen.FormCompatible {
			t.Fatalf("embedded mask different-length eval = %+v, want PlaceMasked+FormCompatible=false", evDiffLen)
		}
	})

	t.Run("bare keployPII stamp and answer-only mask stay completely unmasked", func(t *testing.T) {
		bare := mkPlaceTestMock("bare-1", map[string]string{PIIMetadataKey: "v1:deadbeef"}, nil, nil, "cust-1", "plain")
		rpm := NewRequestPlaceMatcher(bare)
		if rpm.HasRequestMask() || !rpm.AllowsPerPlaceIndexing() {
			t.Fatalf("bare stamp must have HasRequestMask=false AllowsPerPlaceIndexing=true")
		}
		s := rpm.ComparePlaces([]RequestPlace{
			{Path: "customer", Recorded: "cust-1", Live: "cust-1"},
			{Path: "note", Recorded: "plain", Live: "plain"},
		})
		if s.EqualCount != 2 || s.MaskedCount != 0 || !s.HasClearDecision {
			t.Fatalf("bare stamp summary = %+v, want 2 equal", s)
		}
	})
}

func TestDecideMaskedRequestCandidates_RulesAtoD(t *testing.T) {
	eqClear := PlacesSummary{EqualCount: 1, MaskedCount: 1, HasClearDecision: true, AllMaskedFormOK: true}
	diffClear := PlacesSummary{DifferentCount: 1, MaskedCount: 1, HasClearMismatch: true, AllMaskedFormOK: true}
	allMasked := PlacesSummary{MaskedCount: 1, AllMaskedOrEmpty: true, AllMaskedFormOK: true}

	t.Run("Rule (a): all foreign clear mismatches refused in both between and open", func(t *testing.T) {
		cands := []MaskedCandidate{
			{Index: 0, Summary: diffClear, IsOpenTestOwn: true, AlreadyUsed: false},
			{Index: 1, Summary: diffClear, IsOpenTestOwn: false, AlreadyUsed: false},
		}
		for _, open := range []bool{false, true} {
			dec := DecideMaskedRequestCandidates(cands, open)
			if dec.Kind != MaskedDecisionRefuse || dec.ChosenIndex != -1 {
				t.Fatalf("open=%v: got %+v, want Refuse", open, dec)
			}
		}
	})

	t.Run("Rule (c): unique clear match wins even when another candidate is masked-only", func(t *testing.T) {
		cands := []MaskedCandidate{
			{Index: 10, Summary: diffClear, IsOpenTestOwn: true},
			{Index: 20, Summary: allMasked, IsOpenTestOwn: true},
			{Index: 30, Summary: eqClear, IsOpenTestOwn: false},
		}
		dec := DecideMaskedRequestCandidates(cands, true)
		if dec.Kind != MaskedDecisionUniqueClear || dec.ChosenIndex != 30 {
			t.Fatalf("got %+v, want UniqueClear(30)", dec)
		}
	})

	t.Run("Rule (c): multiple recordings of same clear customer return ClearSet excluding foreign", func(t *testing.T) {
		cands := []MaskedCandidate{
			{Index: 1, Summary: diffClear},
			{Index: 2, Summary: eqClear},
			{Index: 3, Summary: eqClear},
		}
		dec := DecideMaskedRequestCandidates(cands, false)
		if dec.Kind != MaskedDecisionClearSet || len(dec.MatchingIndices) != 2 || dec.MatchingIndices[0] != 2 || dec.MatchingIndices[1] != 3 {
			t.Fatalf("got %+v, want ClearSet([2,3])", dec)
		}
	})

	t.Run("Rule (d): nothing in clear decides -> open test own unused in order, else refuse (never foreign)", func(t *testing.T) {
		cands := []MaskedCandidate{
			{Index: 0, Summary: allMasked, IsOpenTestOwn: false, AlreadyUsed: false}, // outside/other customer -> NEVER
			{Index: 1, Summary: allMasked, IsOpenTestOwn: true, AlreadyUsed: true},   // own already spent -> skip
			{Index: 2, Summary: allMasked, IsOpenTestOwn: true, AlreadyUsed: false},  // own unused #1 -> pick
			{Index: 3, Summary: allMasked, IsOpenTestOwn: true, AlreadyUsed: false},  // own unused #2
		}
		// Between tests -> refuse (never another customer's row).
		if dec := DecideMaskedRequestCandidates(cands, false); dec.Kind != MaskedDecisionRefuse {
			t.Fatalf("between all-masked got %+v, want Refuse", dec)
		}
		// Open test -> pick own unused #1 (index 2).
		if dec := DecideMaskedRequestCandidates(cands, true); dec.Kind != MaskedDecisionOpenTestOwnNext || dec.ChosenIndex != 2 {
			t.Fatalf("open all-masked got %+v, want OpenTestOwnNext(2)", dec)
		}
		// Once all own recordings are spent -> refuse (never fall back to index 0).
		cands[2].AlreadyUsed = true
		cands[3].AlreadyUsed = true
		if dec := DecideMaskedRequestCandidates(cands, true); dec.Kind != MaskedDecisionRefuse {
			t.Fatalf("open all own spent got %+v, want Refuse", dec)
		}
	})
}

func TestRequestPlaceMatcher_Concurrent200CallersSharedMatcher(t *testing.T) {
	const (
		recCust     = "11111111-2222-4333-8444-000000000001"
		maskedEmail = "redacted@example.invalid"
	)
	m := mkPlaceTestMock(
		"shared-1",
		map[string]string{
			PIIMetadataKey:       "v1:deadbeef",
			PIIFieldsMetadataKey: "email: grpc.email",
		},
		[]string{`^redacted@example\.invalid$`},
		nil,
		recCust,
		maskedEmail,
	)
	rpm := NewRequestPlaceMatcher(m)

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 200)
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(ci int) {
			defer wg.Done()
			<-start
			buf := make([]PlaceEval, 2)
			liveCust := fmt.Sprintf("99999999-8888-4777-8666-%012d", ci+1)
			if ci == 0 {
				liveCust = recCust
			}
			sum := rpm.ComparePlacesInto([]RequestPlace{
				{Path: "customer", Recorded: recCust, Live: liveCust},
				{Path: "email", Recorded: maskedEmail, Live: fmt.Sprintf("u%d@real.example", ci)},
			}, buf)
			if ci == 0 {
				if !sum.HasClearDecision || sum.HasClearMismatch {
					errs <- fmt.Errorf("own caller got %+v", sum)
				}
			} else {
				if !sum.HasClearMismatch || sum.HasClearDecision {
					errs <- fmt.Errorf("foreign caller %d got %+v", ci, sum)
				}
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestRequestPlaceMatcher_JSONInString_AndFalseRefusalPrevention(t *testing.T) {
	const (
		recCust     = "11111111-2222-4333-8444-000000000001"
		otherCust   = "99999999-8888-4777-8666-000000000099"
		maskedEmail = "zqxkw@example.com"
		recJSON     = `{"customer":"11111111-2222-4333-8444-000000000001","email":"zqxkw@example.com","tier":"gold"}`
	)
	m := mkPlaceTestMock(
		"json-mail-1",
		map[string]string{
			PIIMetadataKey:       "v1:deadbeef",
			PIIFieldsMetadataKey: "email: grpc",
		},
		[]string{`^zqxkw@example\.com$`},
		nil,
		recCust,
		recJSON,
	)
	rpm := NewRequestPlaceMatcher(m)

	// Foreign customer inside JSON-in-string (gRPC / TDS @p1 / HTTP): masked
	// email MUST NOT excuse differing clear customer.
	foreignJSON := fmt.Sprintf(`{"customer":"%s","email":"different-length-bob@other.org","tier":"gold"}`, otherCust)
	sumForeign, ok := rpm.CompareJSONPlace("payload", recJSON, foreignJSON)
	if !ok {
		t.Fatal("expected valid JSON expansion")
	}
	if !sumForeign.HasClearMismatch || sumForeign.HasClearDecision {
		t.Fatalf("foreign JSON summary = %+v, want HasClearMismatch=true", sumForeign)
	}
	if sumForeign.EqualCount != 1 || sumForeign.DifferentCount != 1 || sumForeign.MaskedCount != 1 {
		t.Fatalf("foreign JSON counts = (eq=%d diff=%d mask=%d), want (1,1,1)",
			sumForeign.EqualCount, sumForeign.DifferentCount, sumForeign.MaskedCount)
	}

	// Same customer inside JSON-in-string with a different-length live email
	// (prevents false refusal on recorded-customer masked-email replays):
	// masked email returns PlaceMasked (decides nothing in either direction),
	// so clear customer+tier decide cleanly (HasClearDecision=true, HasClearMismatch=false).
	ownJSON := fmt.Sprintf(`{"customer":"%s","email":"very-long-alice-address@corp.example.org","tier":"gold"}`, recCust)
	sumOwn, ok := rpm.CompareJSONPlace("payload", recJSON, ownJSON)
	if !ok {
		t.Fatal("expected valid JSON expansion")
	}
	if sumOwn.HasClearMismatch || !sumOwn.HasClearDecision {
		t.Fatalf("own JSON summary = %+v, want HasClearDecision=true HasClearMismatch=false", sumOwn)
	}
	if sumOwn.EqualCount != 2 || sumOwn.DifferentCount != 0 || sumOwn.MaskedCount != 1 {
		t.Fatalf("own JSON counts = (eq=%d diff=%d mask=%d), want (2,0,1)",
			sumOwn.EqualCount, sumOwn.DifferentCount, sumOwn.MaskedCount)
	}

	// Extra/missing clear key inside JSON must flag PlaceDifferent.
	extraKeyJSON := fmt.Sprintf(`{"customer":"%s","email":"alice@example.com","tier":"gold","admin":true}`, recCust)
	sumExtra, ok := rpm.CompareJSONPlace("payload", recJSON, extraKeyJSON)
	if !ok || !sumExtra.HasClearMismatch {
		t.Fatalf("extra clear key must trigger HasClearMismatch, got ok=%v sum=%+v", ok, sumExtra)
	}

	// Non-JSON scalar returns ok=false cleanly.
	if _, ok := rpm.CompareJSONPlace("payload", "not-json", recJSON); ok {
		t.Fatal("non-JSON input must return ok=false")
	}
}

// TestRequestPlaceMatcher_AllProtocolsTable verifies per-place request mask
// semantics (Rules a-d, per-place indexing, JSON-in-string, command arguments,
// and key+body forms) with one explicit row per protocol.
func TestRequestPlaceMatcher_AllProtocolsTable(t *testing.T) {
	const (
		recCust     = "11111111-2222-4333-8444-000000000001"
		foreignCust = "99999999-8888-4777-8666-000000000099"
		maskedEmail = "zqxkw@example.com"
		liveEmail   = "alice@example.com"
		longEmail   = "different-length-alice@corp.example.org"
		emailNoise  = `^zqxkw@example\.com$`
	)

	mkProtoMock := func(kind models.Kind, piiField, reqBody string) *models.Mock {
		return &models.Mock{
			Kind:  kind,
			Name:  "rec-" + string(kind),
			Noise: []string{emailNoise},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIMetadataKey:       "v1:deadbeef",
					PIIFieldsMetadataKey: piiField,
					PIINoiseMetadataKey:  "1",
				},
				GenericRequests: []models.Payload{{
					Message: []models.OutputBinary{{Type: "text", Data: reqBody}},
				}},
			},
		}
	}

	type protoRow struct {
		name           string
		mock           *models.Mock
		clearPath      string
		clearVal       string
		maskedPath     string
		maskedVal      string
		evalForeign    func(rpm *RequestPlaceMatcher) PlacesSummary
		evalOwn        func(rpm *RequestPlaceMatcher) PlacesSummary
		evalMaskedOnly func(rpm *RequestPlaceMatcher) PlacesSummary
	}

	recJSON := fmt.Sprintf(`{"customer":"%s","email":"%s"}`, recCust, maskedEmail)
	foreignJSON := fmt.Sprintf(`{"customer":"%s","email":"%s"}`, foreignCust, liveEmail)
	ownJSON := fmt.Sprintf(`{"customer":"%s","email":"%s"}`, recCust, longEmail)

	rows := []protoRow{
		{
			name:       "Redis_command_arg_scalar",
			mock:       mkProtoMock(models.Kind("Redis"), "email: redis.arg", "HSET acct:"+recCust+" email "+maskedEmail),
			clearPath:  "HSET.1",
			clearVal:   "acct:" + recCust,
			maskedPath: "HSET.3",
			maskedVal:  maskedEmail,
			evalForeign: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.CompareCommandArgs("HSET",
					[]string{"HSET", "acct:" + recCust, "email", maskedEmail},
					[]string{"HSET", "acct:" + foreignCust, "email", liveEmail},
				)
			},
			evalOwn: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.CompareCommandArgs("HSET",
					[]string{"HSET", "acct:" + recCust, "email", maskedEmail},
					[]string{"HSET", "acct:" + recCust, "email", longEmail},
				)
			},
			evalMaskedOnly: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{{Path: "HSET.3", Recorded: maskedEmail, Live: liveEmail}})
			},
		},
		{
			name:       "Redis_command_arg_json",
			mock:       mkProtoMock(models.Kind("Redis"), "email: redis.arg", "SET k1 "+recJSON),
			clearPath:  "SET.1",
			clearVal:   "k1",
			maskedPath: "SET.2.email",
			maskedVal:  maskedEmail,
			evalForeign: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.CompareCommandArgs("SET",
					[]string{"SET", "k1", recJSON},
					[]string{"SET", "k1", foreignJSON},
				)
			},
			evalOwn: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.CompareCommandArgs("SET",
					[]string{"SET", "k1", recJSON},
					[]string{"SET", "k1", ownJSON},
				)
			},
			evalMaskedOnly: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{{Path: "SET.2.email", Recorded: maskedEmail, Live: liveEmail}})
			},
		},
		{
			name:       "MongoDB_filter_doc",
			mock:       mkProtoMock(models.Mongo, "email: mongo.filter.email", recJSON),
			clearPath:  "cmd.filter.customer",
			clearVal:   recCust,
			maskedPath: "cmd.filter.email",
			maskedVal:  maskedEmail,
			evalForeign: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{
					{Path: "cmd.filter.customer", Recorded: recCust, Live: foreignCust},
					{Path: "cmd.filter.email", Recorded: maskedEmail, Live: liveEmail},
				})
			},
			evalOwn: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{
					{Path: "cmd.filter.customer", Recorded: recCust, Live: recCust},
					{Path: "cmd.filter.email", Recorded: maskedEmail, Live: longEmail},
				})
			},
			evalMaskedOnly: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{{Path: "cmd.filter.email", Recorded: maskedEmail, Live: liveEmail}})
			},
		},
		{
			name:       "Memcached_key_and_body_no_false_refusal",
			mock:       mkProtoMock(models.Kind("Memcached"), "email: memcached.body", "key:"+recCust+" "+recJSON),
			clearPath:  "key",
			clearVal:   "acct:" + recCust,
			maskedPath: "body.email",
			maskedVal:  maskedEmail,
			evalForeign: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.CompareKeyAndBody("key", "acct:"+recCust, "acct:"+foreignCust, "body", recJSON, foreignJSON)
			},
			evalOwn: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.CompareKeyAndBody("key", "acct:"+recCust, "acct:"+recCust, "body", recJSON, ownJSON)
			},
			evalMaskedOnly: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{{Path: "body.email", Recorded: maskedEmail, Live: longEmail}})
			},
		},
		{
			name:       "Couchbase_key_and_json_body",
			mock:       mkProtoMock(models.Kind("Couchbase"), "email: couchbase.body", "doc:"+recCust+" "+recJSON),
			clearPath:  "key",
			clearVal:   "doc:" + recCust,
			maskedPath: "body.email",
			maskedVal:  maskedEmail,
			evalForeign: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.CompareKeyAndBody("key", "doc:"+recCust, "doc:"+recCust, "body", recJSON, foreignJSON)
			},
			evalOwn: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.CompareKeyAndBody("key", "doc:"+recCust, "doc:"+recCust, "body", recJSON, ownJSON)
			},
			evalMaskedOnly: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{{Path: "body.email", Recorded: maskedEmail, Live: liveEmail}})
			},
		},
		{
			name:       "gRPC_proto_json_in_string",
			mock:       mkProtoMock(models.GRPC_EXPORT, "email: grpc", recJSON),
			clearPath:  "payload.customer",
			clearVal:   recCust,
			maskedPath: "payload.email",
			maskedVal:  maskedEmail,
			evalForeign: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{
					{Path: "method", Recorded: "/svc/Find", Live: "/svc/Find"},
					{Path: "payload", Recorded: recJSON, Live: foreignJSON, ExpandJSON: true},
				})
			},
			evalOwn: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{
					{Path: "method", Recorded: "/svc/Find", Live: "/svc/Find"},
					{Path: "payload", Recorded: recJSON, Live: ownJSON, ExpandJSON: true},
				})
			},
			evalMaskedOnly: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{{Path: "payload.email", Recorded: maskedEmail, Live: liveEmail}})
			},
		},
		{
			name:       "HTTP1_query_and_json_body",
			mock:       mkProtoMock(models.HTTP, "email: request.body.email", recJSON),
			clearPath:  "request.body.customer",
			clearVal:   recCust,
			maskedPath: "request.body.email",
			maskedVal:  maskedEmail,
			evalForeign: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{
					{Path: "request.url.path", Recorded: "/items", Live: "/items"},
					{Path: "request.body", Recorded: recJSON, Live: foreignJSON, ExpandJSON: true},
				})
			},
			evalOwn: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{
					{Path: "request.url.path", Recorded: "/items", Live: "/items"},
					{Path: "request.body", Recorded: recJSON, Live: ownJSON, ExpandJSON: true},
				})
			},
			evalMaskedOnly: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{{Path: "request.body.email", Recorded: maskedEmail, Live: liveEmail}})
			},
		},
		{
			name:       "HTTP2_header_and_json_body",
			mock:       mkProtoMock(models.HTTP2, "email: http2", recJSON),
			clearPath:  "request.body.customer",
			clearVal:   recCust,
			maskedPath: "request.body.email",
			maskedVal:  maskedEmail,
			evalForeign: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{
					{Path: "request.header.x-tenant", Recorded: "t1", Live: "t1"},
					{Path: "request.body", Recorded: recJSON, Live: foreignJSON, ExpandJSON: true},
				})
			},
			evalOwn: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{
					{Path: "request.header.x-tenant", Recorded: "t1", Live: "t1"},
					{Path: "request.body", Recorded: recJSON, Live: ownJSON, ExpandJSON: true},
				})
			},
			evalMaskedOnly: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{{Path: "request.body.email", Recorded: maskedEmail, Live: liveEmail}})
			},
		},
		{
			name:       "Generic_SQLServer_TDS_json_param",
			mock:       mkProtoMock(models.GENERIC, "email: generic.email", recJSON),
			clearPath:  "p1.customer",
			clearVal:   recCust,
			maskedPath: "p1.email",
			maskedVal:  maskedEmail,
			evalForeign: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{
					{Path: "p1", Recorded: recJSON, Live: foreignJSON, ExpandJSON: true},
				})
			},
			evalOwn: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{
					{Path: "p1", Recorded: recJSON, Live: ownJSON, ExpandJSON: true},
				})
			},
			evalMaskedOnly: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{{Path: "p1.email", Recorded: maskedEmail, Live: liveEmail}})
			},
		},
		{
			name:       "Kafka_key_and_json_value",
			mock:       mkProtoMock(models.Kind("Kafka"), "email: kafka.email", recJSON),
			clearPath:  "key",
			clearVal:   "orders",
			maskedPath: "value.email",
			maskedVal:  maskedEmail,
			evalForeign: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.CompareKeyAndBody("key", "orders", "orders", "value", recJSON, foreignJSON)
			},
			evalOwn: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.CompareKeyAndBody("key", "orders", "orders", "value", recJSON, ownJSON)
			},
			evalMaskedOnly: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{{Path: "value.email", Recorded: maskedEmail, Live: liveEmail}})
			},
		},
		{
			name:       "ZooKeeper_path_and_json_data",
			mock:       mkProtoMock(models.Kind("ZooKeeper"), "email: zk.email", recJSON),
			clearPath:  "path",
			clearVal:   "/items/" + recCust,
			maskedPath: "data.email",
			maskedVal:  maskedEmail,
			evalForeign: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.CompareKeyAndBody("path", "/items/"+recCust, "/items/"+foreignCust, "data", recJSON, foreignJSON)
			},
			evalOwn: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.CompareKeyAndBody("path", "/items/"+recCust, "/items/"+recCust, "data", recJSON, ownJSON)
			},
			evalMaskedOnly: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{{Path: "data.email", Recorded: maskedEmail, Live: liveEmail}})
			},
		},
		{
			name:       "MySQL_exec_params_and_json",
			mock:       mkProtoMock(models.MySQL, "email: mysql.email", recJSON),
			clearPath:  "body.parameters.0",
			clearVal:   recCust,
			maskedPath: "body.parameters.1",
			maskedVal:  maskedEmail,
			evalForeign: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{
					{Path: "body.parameters.0", Recorded: recCust, Live: foreignCust},
					{Path: "body.parameters.1", Recorded: maskedEmail, Live: liveEmail},
				})
			},
			evalOwn: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{
					{Path: "body.parameters.0", Recorded: recCust, Live: recCust},
					{Path: "body.parameters.1", Recorded: maskedEmail, Live: longEmail},
				})
			},
			evalMaskedOnly: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{{Path: "body.parameters.1", Recorded: maskedEmail, Live: liveEmail}})
			},
		},
		{
			name:       "PostgreSQL_bind_params",
			mock:       mkProtoMock(models.PostgresV2, "email: postgresv3.email", recJSON),
			clearPath:  "bind.0",
			clearVal:   recCust,
			maskedPath: "bind.1",
			maskedVal:  maskedEmail,
			evalForeign: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{
					{Path: "bind.0", Recorded: recCust, Live: foreignCust},
					{Path: "bind.1", Recorded: maskedEmail, Live: liveEmail},
				})
			},
			evalOwn: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{
					{Path: "bind.0", Recorded: recCust, Live: recCust},
					{Path: "bind.1", Recorded: maskedEmail, Live: longEmail},
				})
			},
			evalMaskedOnly: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{{Path: "bind.1", Recorded: maskedEmail, Live: liveEmail}})
			},
		},
		{
			name:       "Pulsar_key_and_json_payload",
			mock:       mkProtoMock(models.Kind("Pulsar"), "email: pulsar.email", recJSON),
			clearPath:  "key",
			clearVal:   recCust,
			maskedPath: "payload.email",
			maskedVal:  maskedEmail,
			evalForeign: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.CompareKeyAndBody("key", recCust, foreignCust, "payload", recJSON, foreignJSON)
			},
			evalOwn: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.CompareKeyAndBody("key", recCust, recCust, "payload", recJSON, ownJSON)
			},
			evalMaskedOnly: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{{Path: "payload.email", Recorded: maskedEmail, Live: liveEmail}})
			},
		},
		{
			name:       "SQS_attributes_and_json_body",
			mock:       mkProtoMock(models.Kind("SQS"), "email: sqs.email", recJSON),
			clearPath:  "body.customer",
			clearVal:   recCust,
			maskedPath: "body.email",
			maskedVal:  maskedEmail,
			evalForeign: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.CompareKeyAndBody("queue", "q-orders", "q-orders", "body", recJSON, foreignJSON)
			},
			evalOwn: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.CompareKeyAndBody("queue", "q-orders", "q-orders", "body", recJSON, ownJSON)
			},
			evalMaskedOnly: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{{Path: "body.email", Recorded: maskedEmail, Live: liveEmail}})
			},
		},
		{
			name:       "Aerospike_key_and_json_bins",
			mock:       mkProtoMock(models.Kind("Aerospike"), "email: aerospike.email", recJSON),
			clearPath:  "key",
			clearVal:   recCust,
			maskedPath: "bins.email",
			maskedVal:  maskedEmail,
			evalForeign: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.CompareKeyAndBody("key", recCust, foreignCust, "bins", recJSON, foreignJSON)
			},
			evalOwn: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.CompareKeyAndBody("key", recCust, recCust, "bins", recJSON, ownJSON)
			},
			evalMaskedOnly: func(rpm *RequestPlaceMatcher) PlacesSummary {
				return rpm.ComparePlaces([]RequestPlace{{Path: "bins.email", Recorded: maskedEmail, Live: liveEmail}})
			},
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			rpm := NewRequestPlaceMatcher(row.mock)
			if !rpm.AllowsPerPlaceIndexing() {
				t.Fatalf("%s: expected AllowsPerPlaceIndexing=true", row.name)
			}
			if rpm.IsPlaceMasked(row.clearPath, row.clearVal) {
				t.Fatalf("%s: clear place %q must not be marked masked", row.name, row.clearPath)
			}
			if !rpm.IsPlaceMasked(row.maskedPath, row.maskedVal) {
				t.Fatalf("%s: masked place %q must be marked masked", row.name, row.maskedPath)
			}

			// Rule (a): foreign clear value MUST be rejected.
			sForeign := row.evalForeign(rpm)
			if !sForeign.HasClearMismatch || sForeign.HasClearDecision {
				t.Fatalf("%s: foreign call must have HasClearMismatch=true, got %+v", row.name, sForeign)
			}
			decForeign := DecideMaskedRequestCandidates([]MaskedCandidate{
				{Index: 0, Summary: sForeign, IsOpenTestOwn: false},
			}, true)
			if decForeign.Kind != MaskedDecisionRefuse {
				t.Fatalf("%s: foreign candidate must be refused, got %+v", row.name, decForeign)
			}

			// Rule (b) & (c): own clear value with different live masked email
			// MUST match without false refusal.
			sOwn := row.evalOwn(rpm)
			if sOwn.HasClearMismatch || !sOwn.HasClearDecision || sOwn.MaskedCount == 0 {
				t.Fatalf("%s: own call must have HasClearDecision=true HasClearMismatch=false MaskedCount>0, got %+v", row.name, sOwn)
			}
			decOwn := DecideMaskedRequestCandidates([]MaskedCandidate{
				{Index: 0, Summary: sForeign, IsOpenTestOwn: false},
				{Index: 1, Summary: sOwn, IsOpenTestOwn: false},
			}, false)
			if decOwn.Kind != MaskedDecisionUniqueClear || decOwn.ChosenIndex != 1 {
				t.Fatalf("%s: own candidate must win UniqueClear(1), got %+v", row.name, decOwn)
			}

			// Rule (d): masked-only call -> open test own unused only, else refuse.
			sMaskOnly := row.evalMaskedOnly(rpm)
			if !sMaskOnly.AllMaskedOrEmpty || sMaskOnly.HasClearDecision {
				t.Fatalf("%s: masked-only call must have AllMaskedOrEmpty=true, got %+v", row.name, sMaskOnly)
			}
			candsD := []MaskedCandidate{
				{Index: 0, Summary: sMaskOnly, IsOpenTestOwn: false, AlreadyUsed: false},
				{Index: 1, Summary: sMaskOnly, IsOpenTestOwn: true, AlreadyUsed: false},
			}
			if decBetween := DecideMaskedRequestCandidates(candsD, false); decBetween.Kind != MaskedDecisionRefuse {
				t.Fatalf("%s: masked-only between must refuse, got %+v", row.name, decBetween)
			}
			if decOpen := DecideMaskedRequestCandidates(candsD, true); decOpen.Kind != MaskedDecisionOpenTestOwnNext || decOpen.ChosenIndex != 1 {
				t.Fatalf("%s: masked-only open must pick own unused (1), got %+v", row.name, decOpen)
			}
		})
	}
}

func TestRequestPlaceMatcher_CompoundValueClearSegmentMismatch(t *testing.T) {
	const (
		noiseEmail1 = `^zqxk@wmbp\.com$`
		noiseEmail2 = `^yvpr@wmbp\.com$`
	)
	m := mkPlaceTestMock(
		"compound-1",
		map[string]string{
			PIIMetadataKey:      "v1:deadbeef",
			PIINoiseMetadataKey: "1",
		},
		[]string{noiseEmail1, noiseEmail2},
		nil,
		"1500001",
		"customer=1500001&email=zqxk@wmbp.com",
	)
	rpm := NewRequestPlaceMatcher(m)

	cases := []struct {
		name string
		rec  string
		live string
		want PlaceVerdict
	}{
		{
			name: "query_string_foreign_customer_must_be_different",
			rec:  "customer=1500001&email=zqxk@wmbp.com",
			live: "customer=9999999&email=other@acme.com",
			want: PlaceDifferent,
		},
		{
			name: "query_string_same_customer_masked_email",
			rec:  "customer=1500001&email=zqxk@wmbp.com",
			live: "customer=1500001&email=alice@acme.com",
			want: PlaceMasked,
		},
		{
			name: "redis_compound_foreign_customer",
			rec:  "cust:1500001:zqxk@wmbp.com:v1",
			live: "cust:9999999:other@acme.com:v1",
			want: PlaceDifferent,
		},
		{
			name: "redis_compound_different_suffix",
			rec:  "cust:1500001:zqxk@wmbp.com:v1",
			live: "cust:1500001:alice@acme.com:v2",
			want: PlaceDifferent,
		},
		{
			name: "redis_compound_matching_clear_segments",
			rec:  "cust:1500001:zqxk@wmbp.com:v1",
			live: "cust:1500001:alice@acme.com:v1",
			want: PlaceMasked,
		},
		{
			name: "overlapping_short_live_must_be_different",
			rec:  "a:zqxk@wmbp.com:a",
			live: "a",
			want: PlaceDifferent,
		},
		{
			name: "multi_span_differing_middle_segment",
			rec:  "u=1&e1=zqxk@wmbp.com&mid=keep&e2=yvpr@wmbp.com&tail=ok",
			live: "u=1&e1=a@b.com&mid=CHANGED&e2=c@d.com&tail=ok",
			want: PlaceDifferent,
		},
		{
			name: "multi_span_matching_clear_segments",
			rec:  "u=1&e1=zqxk@wmbp.com&mid=keep&e2=yvpr@wmbp.com&tail=ok",
			live: "u=1&e1=a@b.com&mid=keep&e2=c@d.com&tail=ok",
			want: PlaceMasked,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := rpm.EvalPlace("raw", tc.rec, tc.live)
			if ev.Verdict != tc.want {
				t.Fatalf("%s: got %+v, want verdict %s", tc.name, ev, tc.want)
			}
		})
	}
}

func TestRequestPlaceMatcher_RemaskOnlyOnMaskedAndAfterDetector(t *testing.T) {
	t.Run("remask_never_called_on_unmasked_clear_customer_id", func(t *testing.T) {
		m := mkPlaceTestMock(
			"remask-guard-1",
			map[string]string{
				PIIMetadataKey:       "v1:keyed",
				PIINoiseMetadataKey:  "1",
				PIIFieldsMetadataKey: "email: mysql.email",
			},
			[]string{`^zqxkw@example\.com$`},
			nil,
			"cust-1",
			"zqxkw@example.com",
		)
		remaskCalls := 0
		remask := func(_ *models.Mock, _, _, liveVal string) (string, bool) {
			remaskCalls++
			if liveVal == "alice@example.com" {
				return "zqxkw@example.com", true
			}
			return "other@example.com", true
		}
		rpm := NewRequestPlaceMatcherWithRemasker(m, remask)

		evCust := rpm.EvalPlace("customer_id", "cust-1", "cust-2")
		if evCust.Verdict != PlaceDifferent || evCust.UsedRemask {
			t.Fatalf("unmasked customer_id got %+v, want PlaceDifferent without remask", evCust)
		}
		if remaskCalls != 0 {
			t.Fatalf("remask must NEVER be called on unmasked clear customer_id, called %d times", remaskCalls)
		}

		evEmail := rpm.EvalPlace("email", "zqxkw@example.com", "alice@example.com")
		if evEmail.Verdict != PlaceEqual || !evEmail.UsedRemask || remaskCalls != 1 {
			t.Fatalf("masked email got %+v remaskCalls=%d, want PlaceEqual+UsedRemask+1", evEmail, remaskCalls)
		}
	})

	t.Run("legacy_detector_sets_kind_before_remask", func(t *testing.T) {
		prevDet := registeredDetector.Load()
		RegisterMaskedValueDetector(func(_ *models.Mock, path, recVal, _ string) (string, bool) {
			if recVal == "zqxkw@example.com" {
				return "email", true
			}
			return "", false
		})
		defer func() {
			if prevDet == nil {
				RegisterMaskedValueDetector(nil)
			} else {
				RegisterMaskedValueDetector(*prevDet)
			}
		}()

		m := mkPlaceTestMock(
			"legacy-det-remask-1",
			map[string]string{
				PIIMetadataKey:       "v1:legacy",
				PIIFieldsMetadataKey: "email: mysql.email",
			},
			nil,
			nil,
			"cust-1",
			"zqxkw@example.com",
		)
		var seenKinds []string
		remask := func(_ *models.Mock, _, kind, liveVal string) (string, bool) {
			seenKinds = append(seenKinds, kind)
			if liveVal == "alice@example.com" {
				return "zqxkw@example.com", true
			}
			return "other@example.com", true
		}
		rpm := NewRequestPlaceMatcherWithRemasker(m, remask)

		// Unmasked clear positional param: detector declines -> remask NOT called.
		evClear := rpm.EvalPlace("body.parameters.0", "cust-1", "cust-2")
		if evClear.Verdict != PlaceDifferent || len(seenKinds) != 0 {
			t.Fatalf("clear positional param got %+v seenKinds=%v, want PlaceDifferent with 0 remask calls", evClear, seenKinds)
		}

		// Detector-discovered positional masked email -> detector sets kind="email" BEFORE remask runs.
		evMasked := rpm.EvalPlace("body.parameters.1", "zqxkw@example.com", "alice@example.com")
		if evMasked.Verdict != PlaceEqual || !evMasked.UsedRemask || evMasked.Kind != "email" {
			t.Fatalf("detector-discovered email got %+v, want PlaceEqual+UsedRemask kind=email", evMasked)
		}
		if len(seenKinds) != 1 || seenKinds[0] != "email" {
			t.Fatalf("remask received kinds=%v, want [email]", seenKinds)
		}
	})
}

func TestRequestPlaceMatcher_AllowsPerPlaceIndexing_LegacyMixedAndTruncated(t *testing.T) {
	t.Run("v3_13_23_mixed_secret_noise_and_unnoised_pii_field", func(t *testing.T) {
		m := mkPlaceTestMock(
			"mixed-legacy-1",
			map[string]string{
				PIIMetadataKey:       "v1:legacy",
				PIIFieldsMetadataKey: "email: mysql.email",
				RedactionMetadataKey: "v1",
			},
			[]string{`^resp-secret-tok-999$`},
			nil,
			"cust-1",
			"zqxkw@example.com",
		)
		rpm := NewRequestPlaceMatcher(m)
		if rpm.AllowsPerPlaceIndexing() {
			t.Fatal("v3.13.23 mixed recording (secret Noise + unnoised PII email) must return AllowsPerPlaceIndexing=false")
		}
	})

	t.Run("truncated_and_more_without_pii_noise_key", func(t *testing.T) {
		m := mkPlaceTestMock(
			"truncated-1",
			map[string]string{
				PIIMetadataKey:       "v1:deadbeef",
				PIIFieldsMetadataKey: "email: mysql.email, and more",
			},
			[]string{`^zqxkw@example\.com$`},
			nil,
			"cust-1",
			"zqxkw@example.com",
		)
		rpm := NewRequestPlaceMatcher(m)
		if rpm.AllowsPerPlaceIndexing() {
			t.Fatal("truncated 'and more' without keployPIINoise key must return AllowsPerPlaceIndexing=false")
		}
	})

	t.Run("with_pii_noise_key_even_with_and_more_allows_per_place_indexing", func(t *testing.T) {
		m := mkPlaceTestMock(
			"with-key-truncated-1",
			map[string]string{
				PIIMetadataKey:       "v1:deadbeef",
				PIINoiseMetadataKey:  "1",
				PIIFieldsMetadataKey: "email: mysql.email, and more",
			},
			[]string{`^zqxkw@example\.com$`},
			nil,
			"cust-1",
			"zqxkw@example.com",
		)
		rpm := NewRequestPlaceMatcher(m)
		if !rpm.AllowsPerPlaceIndexing() {
			t.Fatal("recording with keployPIINoise=1 must allow per-place indexing")
		}
	})

	t.Run("v3_13_25_compatible_email_noise_allows_per_place_indexing", func(t *testing.T) {
		m := mkPlaceTestMock(
			"v31325-email-1",
			map[string]string{
				PIIMetadataKey:       "v1:deadbeef",
				PIIFieldsMetadataKey: "email: mysql.email",
			},
			[]string{`^zqxkw@example\.com$`},
			nil,
			"cust-1",
			"zqxkw@example.com",
		)
		rpm := NewRequestPlaceMatcher(m)
		if !rpm.AllowsPerPlaceIndexing() {
			t.Fatal("v3.13.25 recording with 1-to-1 email Noise coverage must allow per-place indexing")
		}
	})

	t.Run("front_truncated_ellipsis_and_generic_a_field_without_key_fail_closed", func(t *testing.T) {
		for _, rawFields := range []string{
			"email: \u2026deep.email",
			"email: ...deep.email",
			"email: a field",
		} {
			m := mkPlaceTestMock(
				"dropped-field-1",
				map[string]string{
					PIIMetadataKey:       "v1:deadbeef",
					PIIFieldsMetadataKey: rawFields,
				},
				[]string{`^zqxkw@example\.com$`},
				nil,
				"cust-1",
				"zqxkw@example.com",
			)
			rpm := NewRequestPlaceMatcher(m)
			if rpm.AllowsPerPlaceIndexing() {
				t.Fatalf("keployPIIFields=%q without keployPIINoise must return AllowsPerPlaceIndexing=false", rawFields)
			}
		}
	})

	t.Run("ambiguous_kinds_without_key_fail_closed_even_without_redaction_stamp", func(t *testing.T) {
		failClosed := []struct {
			name   string
			fields string
			noise  []string
		}{
			{"custom_secret_noise", "custom: postgresv3.merchant_name", []string{`^redacted-api-key$`}},
			{"bank_account_secret_noise", "bank_account: mysql.acct", []string{`^redacted-api-key$`}},
			{"phone_digits_noise", "phone: mysql.phone", []string{`^1234567890$`}},
			{"name_secret_noise", "name: mysql.full_name", []string{`^redacted-api-key$`}},
			{"ip_dot_non_ip_noise", "ip: mysql.client_ip", []string{`^not-an-ip\.token$`}},
		}
		for _, tc := range failClosed {
			m := mkPlaceTestMock(
				tc.name,
				map[string]string{
					PIIMetadataKey:       "v1:legacy",
					PIIFieldsMetadataKey: tc.fields,
				},
				tc.noise,
				nil,
				"cust-1",
				"val",
			)
			if NewRequestPlaceMatcher(m).AllowsPerPlaceIndexing() {
				t.Fatalf("%s (%q with %v) must fail closed (AllowsPerPlaceIndexing=false)", tc.name, tc.fields, tc.noise)
			}
		}

		// Strictly validated IP and UUID literals without keployPIINoise still allow indexing.
		validCases := []struct {
			name   string
			fields string
			noise  []string
		}{
			{"valid_ipv4", "ip: mysql.client_ip", []string{`^192\.0\.2\.1$`}},
			{"valid_uuid", "uuid: mysql.token_id", []string{`^11111111-2222-4333-8444-555555555555$`}},
		}
		for _, tc := range validCases {
			m := mkPlaceTestMock(
				tc.name,
				map[string]string{
					PIIMetadataKey:       "v1:deadbeef",
					PIIFieldsMetadataKey: tc.fields,
				},
				tc.noise,
				nil,
				"cust-1",
				"val",
			)
			if !NewRequestPlaceMatcher(m).AllowsPerPlaceIndexing() {
				t.Fatalf("%s (%q with %v) should allow per-place indexing", tc.name, tc.fields, tc.noise)
			}
		}
	})

	t.Run("without_key_in_doubt_place_requires_exact_byte_equality", func(t *testing.T) {
		m := mkPlaceTestMock(
			"byte-eq-1",
			map[string]string{
				PIIMetadataKey:       "v1:deadbeef",
				PIIFieldsMetadataKey: "email: mysql.email",
			},
			nil,
			nil,
			"cust-1",
			"Alice@Example.com",
		)
		rpm := NewRequestPlaceMatcher(m)
		sumCaseDiff := rpm.ComparePlaces([]RequestPlace{
			{Path: "email", Recorded: "Alice@Example.com", Live: "alice@example.com", CaseInsensitive: true},
		})
		if sumCaseDiff.Verdicts[0].Verdict != PlaceMasked {
			t.Fatalf("case-differing in-doubt place without key must be PlaceMasked, got %+v", sumCaseDiff.Verdicts[0])
		}
		sumByteEq := rpm.ComparePlaces([]RequestPlace{
			{Path: "email", Recorded: "Alice@Example.com", Live: "Alice@Example.com", CaseInsensitive: true},
		})
		if sumByteEq.Verdicts[0].Verdict != PlaceEqual {
			t.Fatalf("byte-equal in-doubt place without key must be PlaceEqual, got %+v", sumByteEq.Verdicts[0])
		}
	})
}

func TestRequestPlaceMatcher_KeyAndVersionRuleTable(t *testing.T) {
	const (
		recCust     = "11111111-2222-4333-8444-000000000001"
		otherCust   = "99999999-8888-4777-8666-000000000099"
		realEmail   = "alice@example.com"
		otherEmail  = "bob@example.com"
		reqFakeMail = "zqxkw@example.com"
	)

	type ruleRow struct {
		name              string
		kind              models.Kind
		meta              map[string]string
		noise             []string
		recEmail          string
		wantEmailEqual    PlaceVerdict // live email byte-equal to recEmail
		wantEmailDiff     PlaceVerdict // live email different from recEmail
		wantCustMasked    bool         // clear customer ID beside it must stay clear
		wantEmailIsMasked bool         // IsPlaceMasked("email", recEmail)
	}

	rows := []ruleRow{
		{
			name: "with_key_answer_masked_req_clear",
			meta: map[string]string{
				PIIMetadataKey:       "v1:deadbeef",
				PIINoiseMetadataKey:  "1",
				PIIFieldsMetadataKey: "email: mysql.email",
			},
			noise:             []string{`^qwert@example\.com$`},
			recEmail:          realEmail,
			wantEmailEqual:    PlaceEqual,
			wantEmailDiff:     PlaceDifferent,
			wantCustMasked:    false,
			wantEmailIsMasked: false,
		},
		{
			name: "with_key_request_masked",
			meta: map[string]string{
				PIIMetadataKey:       "v1:deadbeef",
				PIINoiseMetadataKey:  "1",
				PIIFieldsMetadataKey: "email: mysql.email",
			},
			noise:             []string{`^zqxkw@example\.com$`},
			recEmail:          reqFakeMail,
			wantEmailEqual:    PlaceMasked,
			wantEmailDiff:     PlaceMasked,
			wantCustMasked:    false,
			wantEmailIsMasked: true,
		},
		{
			name: "without_key_response_side_field_named",
			kind: models.HTTP,
			meta: map[string]string{
				PIIMetadataKey:       "v1:deadbeef",
				PIIFieldsMetadataKey: "email: response.body.email",
			},
			noise:             []string{`^qwert@example\.com$`},
			recEmail:          realEmail,
			wantEmailEqual:    PlaceEqual,
			wantEmailDiff:     PlaceDifferent,
			wantCustMasked:    false,
			wantEmailIsMasked: false,
		},
		{
			name: "without_key_ambiguous_side_no_noise",
			meta: map[string]string{
				PIIMetadataKey:       "v1:deadbeef",
				PIIFieldsMetadataKey: "email: mysql.email",
			},
			noise:             nil,
			recEmail:          realEmail,
			wantEmailEqual:    PlaceEqual,
			wantEmailDiff:     PlaceMasked,
			wantCustMasked:    false,
			wantEmailIsMasked: true,
		},
		{
			name: "v3_13_23_no_noise_no_key",
			meta: map[string]string{
				PIIMetadataKey:       "v1:legacy",
				PIIFieldsMetadataKey: "email: mysql.email",
			},
			noise:             nil,
			recEmail:          realEmail,
			wantEmailEqual:    PlaceEqual,
			wantEmailDiff:     PlaceMasked,
			wantCustMasked:    false,
			wantEmailIsMasked: true,
		},
		{
			name: "v3_13_25_with_noise_no_key_answer_masked",
			meta: map[string]string{
				PIIMetadataKey:       "v1:deadbeef",
				PIIFieldsMetadataKey: "email: mysql.email",
			},
			noise:             []string{`^qwert@example\.com$`},
			recEmail:          realEmail,
			wantEmailEqual:    PlaceEqual,
			wantEmailDiff:     PlaceMasked,
			wantCustMasked:    false,
			wantEmailIsMasked: true,
		},
		{
			name: "v3_13_25_with_noise_no_key_request_masked",
			meta: map[string]string{
				PIIMetadataKey:       "v1:deadbeef",
				PIIFieldsMetadataKey: "email: mysql.email",
			},
			noise:             []string{`^zqxkw@example\.com$`},
			recEmail:          reqFakeMail,
			wantEmailEqual:    PlaceMasked,
			wantEmailDiff:     PlaceMasked,
			wantCustMasked:    false,
			wantEmailIsMasked: true,
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			m := mkPlaceTestMock("rule-"+row.name, row.meta, row.noise, nil, recCust, row.recEmail)
			if row.kind != "" {
				m.Kind = row.kind
			}
			rpm := NewRequestPlaceMatcher(m)

			if got := rpm.IsPlaceMasked("customer", recCust); got != row.wantCustMasked {
				t.Fatalf("IsPlaceMasked(customer)=%v, want %v", got, row.wantCustMasked)
			}
			if got := rpm.IsPlaceMasked("email", row.recEmail); got != row.wantEmailIsMasked {
				t.Fatalf("IsPlaceMasked(email)=%v, want %v", got, row.wantEmailIsMasked)
			}

			// 1. Live email byte-equal to recorded email.
			evEq := rpm.EvalPlace("email", row.recEmail, row.recEmail)
			if evEq.Verdict != row.wantEmailEqual {
				t.Fatalf("email equal verdict=%s, want %s (eval=%+v)", evEq.Verdict, row.wantEmailEqual, evEq)
			}

			// 2. Live email different from recorded email.
			evDiff := rpm.EvalPlace("email", row.recEmail, otherEmail)
			if evDiff.Verdict != row.wantEmailDiff {
				t.Fatalf("email diff verdict=%s, want %s (eval=%+v)", evDiff.Verdict, row.wantEmailDiff, evDiff)
			}

			// 3. Clear customer ID beside it: differing customer ALWAYS rejected,
			// matching customer decides cleanly (except when email itself was
			// proven clear and differed).
			sumForeign := rpm.ComparePlaces([]RequestPlace{
				{Path: "customer", Recorded: recCust, Live: otherCust},
				{Path: "email", Recorded: row.recEmail, Live: otherEmail},
			})
			if !sumForeign.HasClearMismatch || sumForeign.Verdicts[0].Verdict != PlaceDifferent {
				t.Fatalf("foreign customer beside email must fail with HasClearMismatch, got %+v", sumForeign)
			}

			sumOwn := rpm.ComparePlaces([]RequestPlace{
				{Path: "customer", Recorded: recCust, Live: recCust},
				{Path: "email", Recorded: row.recEmail, Live: otherEmail},
			})
			if sumOwn.Verdicts[0].Verdict != PlaceEqual {
				t.Fatalf("own customer must be PlaceEqual, got %+v", sumOwn.Verdicts[0])
			}
			if row.wantEmailDiff == PlaceMasked {
				if sumOwn.HasClearMismatch || !sumOwn.HasClearDecision {
					t.Fatalf("own customer + undecidable email must decide via clear customer, got %+v", sumOwn)
				}
			} else {
				if !sumOwn.HasClearMismatch {
					t.Fatalf("own customer + proven-clear differing email must have HasClearMismatch, got %+v", sumOwn)
				}
			}
		})
	}
}

func TestDecideMaskedRequestCandidates_SpentClearNeverReServed(t *testing.T) {
	eqClear := PlacesSummary{EqualCount: 1, MaskedCount: 1, HasClearDecision: true, AllMaskedFormOK: true}
	allMasked := PlacesSummary{MaskedCount: 1, AllMaskedOrEmpty: true, AllMaskedFormOK: true}

	// One spent clear match + one unused clear match -> pick only the unused one.
	dec1 := DecideMaskedRequestCandidates([]MaskedCandidate{
		{Index: 0, Summary: eqClear, AlreadyUsed: true},
		{Index: 1, Summary: eqClear, AlreadyUsed: false},
	}, true)
	if dec1.Kind != MaskedDecisionUniqueClear || dec1.ChosenIndex != 1 {
		t.Fatalf("got %+v, want UniqueClear(1)", dec1)
	}

	// All clear matches spent -> refuse (never fall through to unrelated all-masked own pool).
	dec2 := DecideMaskedRequestCandidates([]MaskedCandidate{
		{Index: 0, Summary: eqClear, AlreadyUsed: true},
		{Index: 1, Summary: allMasked, IsOpenTestOwn: true, AlreadyUsed: false},
	}, true)
	if dec2.Kind != MaskedDecisionRefuse || dec2.ChosenIndex != -1 {
		t.Fatalf("spent clear match must refuse rather than steal all-masked own pool, got %+v", dec2)
	}
}

func TestRequestPlaceMatcher_OversizedJSONFallbackAndPartialMaskKind(t *testing.T) {
	const noiseEmail = `^zqxk@wmbp\.com$`
	m := mkPlaceTestMock(
		"oversized-json-1",
		map[string]string{
			PIIMetadataKey:      "v1:deadbeef",
			PIINoiseMetadataKey: "1",
		},
		[]string{noiseEmail},
		nil,
		"1500001",
		"zqxk@wmbp.com",
	)
	rpm := NewRequestPlaceMatcher(m)

	// Oversized JSON (>256 KiB) falls back from ExpandJSONPlaces to compound
	// noise span checking: differing clear customer MUST return PlaceDifferent.
	pad := strings.Repeat("x", maxJSONPlaceBytes+64)
	recBig := fmt.Sprintf(`{"customer":"1500001","email":"zqxk@wmbp.com","pad":"%s"}`, pad)
	foreignBig := fmt.Sprintf(`{"customer":"9999999","email":"other@acme.com","pad":"%s"}`, pad)
	ownBig := fmt.Sprintf(`{"customer":"1500001","email":"alice@acme.com","pad":"%s"}`, pad)

	sForeign := rpm.ComparePlaces([]RequestPlace{
		{Path: "payload", Recorded: recBig, Live: foreignBig, ExpandJSON: true},
	})
	if !sForeign.HasClearMismatch || sForeign.Verdicts[0].Verdict != PlaceDifferent {
		t.Fatalf("oversized foreign JSON must be PlaceDifferent, got %+v", sForeign)
	}

	sOwn := rpm.ComparePlaces([]RequestPlace{
		{Path: "payload", Recorded: recBig, Live: ownBig, ExpandJSON: true},
	})
	if sOwn.HasClearMismatch || sOwn.Verdicts[0].Verdict != PlaceMasked {
		t.Fatalf("oversized own JSON must be PlaceMasked without clear mismatch, got %+v", sOwn)
	}

	// Mixed clear+masked ExpandJSON container carries Kind="json_partial_mask"
	// on the container verdict while MaskedCount records the masked leaf count.
	recSmall := `{"customer":"1500001","email":"zqxk@wmbp.com"}`
	ownSmall := `{"customer":"1500001","email":"alice@acme.com"}`
	sPartial := rpm.ComparePlaces([]RequestPlace{
		{Path: "payload", Recorded: recSmall, Live: ownSmall, ExpandJSON: true},
	})
	if !sPartial.HasClearDecision || sPartial.MaskedCount != 1 {
		t.Fatalf("partial JSON summary = %+v, want HasClearDecision=true MaskedCount=1", sPartial)
	}
	if sPartial.Verdicts[0].Verdict != PlaceEqual || sPartial.Verdicts[0].Kind != "json_partial_mask" {
		t.Fatalf("partial JSON container verdict = %+v, want PlaceEqual + json_partial_mask", sPartial.Verdicts[0])
	}
}

func TestRequestPlaceMatcher_ClearPlaceJudge_DynamicUUIDAndTimestamp(t *testing.T) {
	const (
		recCust = "11111111-2222-4333-8444-000000000001"
		altCust = "99999999-8888-4777-8666-000000000099"
	)
	m := mkPlaceTestMock(
		"audit-post-1",
		map[string]string{
			PIIMetadataKey:       "v1:deadbeef",
			PIINoiseMetadataKey:  "1",
			PIIFieldsMetadataKey: "email: request.body.email",
		},
		[]string{`^zqxk@wmbp\.com$`},
		nil,
		recCust,
		"zqxk@wmbp.com",
	)
	// Protocol clear-place judge: new request_id UUID and new created_at
	// timestamp are allowed dynamic values; a different customer is another call.
	protoJudge := func(path, _, _ string) PlaceVerdict {
		if strings.HasSuffix(path, ".request_id") || path == "request_id" ||
			strings.HasSuffix(path, ".created_at") || path == "created_at" {
			return PlaceDynamic
		}
		return PlaceDifferent
	}

	rpm := NewRequestPlaceMatcherWithOptions(m, RequestPlaceMatcherOptions{ClearJudge: protoJudge})

	recBody := `{"customer":"11111111-2222-4333-8444-000000000001","email":"zqxk@wmbp.com","created_at":"2026-12-28T10:00:00Z","request_id":"aaaaaaaa-bbbb-4ccc-8ddd-000000000001"}`
	liveSameCustNewDyn := `{"customer":"11111111-2222-4333-8444-000000000001","email":"alice@acme.com","created_at":"2026-12-29T19:20:00Z","request_id":"eeeeeeee-ffff-4aaa-8bbb-999999999999"}`
	liveOtherCust := fmt.Sprintf(`{"customer":"%s","email":"alice@acme.com","created_at":"2026-12-29T19:20:00Z","request_id":"eeeeeeee-ffff-4aaa-8bbb-999999999999"}`, altCust)

	// Same customer + masked email + new timestamp + new UUID -> Clear decision, 0 mismatch, NeedsNotice.
	sumOwn := rpm.CompareKeyAndBody("path", "/audit", "/audit", "body", recBody, liveSameCustNewDyn)
	if sumOwn.HasClearMismatch || !sumOwn.HasClearDecision {
		t.Fatalf("same customer with dynamic uuid/time must match, got %+v", sumOwn)
	}
	if sumOwn.DynamicCount != 2 || sumOwn.MaskedCount != 1 || sumOwn.EqualCount != 2 {
		t.Fatalf("counts = (eq=%d diff=%d mask=%d dyn=%d), want (2,0,1,2)",
			sumOwn.EqualCount, sumOwn.DifferentCount, sumOwn.MaskedCount, sumOwn.DynamicCount)
	}
	decOwn := DecideMaskedRequestCandidates([]MaskedCandidate{{Index: 7, Summary: sumOwn}}, false)
	if decOwn.Kind != MaskedDecisionUniqueClear || decOwn.ChosenIndex != 7 || !decOwn.NeedsNotice {
		t.Fatalf("expected UniqueClear(7)+NeedsNotice, got %+v", decOwn)
	}

	// Really different clear customer -> PlaceDifferent + FirstDifferentPath names body.customer -> Refuse.
	sumForeign := rpm.CompareKeyAndBody("path", "/audit", "/audit", "body", recBody, liveOtherCust)
	if !sumForeign.HasClearMismatch || sumForeign.FirstDifferentPath != "body.customer" {
		t.Fatalf("foreign customer must fail with FirstDifferentPath=body.customer, got %+v", sumForeign)
	}
	decForeign := DecideMaskedRequestCandidates([]MaskedCandidate{{Index: 7, Summary: sumForeign}}, true)
	if decForeign.Kind != MaskedDecisionRefuse {
		t.Fatalf("foreign customer must be refused, got %+v", decForeign)
	}
}

func TestDecideMaskedRequestCandidates_BetweenTests_RuleDAndFormRanking(t *testing.T) {
	allMaskedFormOK := PlacesSummary{MaskedCount: 1, AllMaskedOrEmpty: true, AllMaskedFormOK: true}
	allMaskedFormBad := PlacesSummary{MaskedCount: 1, AllMaskedOrEmpty: true, AllMaskedFormOK: false}
	eqFormOK := PlacesSummary{EqualCount: 1, MaskedCount: 1, HasClearDecision: true, AllMaskedFormOK: true}
	eqFormBad := PlacesSummary{EqualCount: 1, MaskedCount: 1, HasClearDecision: true, AllMaskedFormOK: false}

	t.Run("between_read_single_recording_in_shape_repeatable_with_notice", func(t *testing.T) {
		// Startup admin user query by masked email: exactly 1 recording in the whole shape.
		cands := []MaskedCandidate{
			{Index: 42, Summary: allMaskedFormOK, AlreadyUsed: true},
		}
		dec := DecideMaskedRequestCandidates(cands, false)
		if dec.Kind != MaskedDecisionBetweenSingleOrSameAnswer || dec.ChosenIndex != 42 || !dec.NeedsNotice {
			t.Fatalf("single recording between tests must answer repeatably with notice, got %+v", dec)
		}
	})

	t.Run("between_read_all_same_answer_repeatable_with_notice", func(t *testing.T) {
		cands := []MaskedCandidate{
			{Index: 1, Summary: allMaskedFormBad, AlreadyUsed: true, AnswerKey: "ans-same"},
			{Index: 2, Summary: allMaskedFormOK, AlreadyUsed: true, AnswerKey: "ans-same"},
		}
		dec := DecideMaskedRequestCandidates(cands, false)
		if dec.Kind != MaskedDecisionBetweenSingleOrSameAnswer || dec.ChosenIndex != 2 || !dec.NeedsNotice {
			t.Fatalf("all-same-answer shape must answer form-compatible candidate with notice, got %+v", dec)
		}
	})

	t.Run("between_read_multiple_different_answers_refused", func(t *testing.T) {
		cands := []MaskedCandidate{
			{Index: 1, Summary: allMaskedFormOK, AnswerKey: "row-alice"},
			{Index: 2, Summary: allMaskedFormOK, AnswerKey: "row-bob"},
		}
		dec := DecideMaskedRequestCandidates(cands, false)
		if dec.Kind != MaskedDecisionRefuse {
			t.Fatalf("multiple differing answers between tests must refuse, got %+v", dec)
		}
	})

	t.Run("between_read_present_pause_unused_each_once_in_order", func(t *testing.T) {
		cands := []MaskedCandidate{
			{Index: 0, Summary: allMaskedFormOK, IsPresentPause: false, AlreadyUsed: false, AnswerKey: "other"},
			{Index: 1, Summary: allMaskedFormOK, IsPresentPause: true, AlreadyUsed: true, AnswerKey: "p1"},
			{Index: 2, Summary: allMaskedFormBad, IsPresentPause: true, AlreadyUsed: false, AnswerKey: "p2"},
			{Index: 3, Summary: allMaskedFormOK, IsPresentPause: true, AlreadyUsed: false, AnswerKey: "p3"},
		}
		dec1 := DecideMaskedRequestCandidates(cands, false)
		if dec1.Kind != MaskedDecisionBetweenPauseNext || dec1.ChosenIndex != 3 || !dec1.NeedsNotice {
			t.Fatalf("present pause should pick form-compatible unused #3, got %+v", dec1)
		}
		cands[3].AlreadyUsed = true
		dec2 := DecideMaskedRequestCandidates(cands, false)
		if dec2.Kind != MaskedDecisionBetweenPauseNext || dec2.ChosenIndex != 2 || !dec2.NeedsNotice {
			t.Fatalf("present pause should next pick unused #2, got %+v", dec2)
		}
		cands[2].AlreadyUsed = true
		dec3 := DecideMaskedRequestCandidates(cands, false)
		if dec3.Kind != MaskedDecisionRefuse {
			t.Fatalf("present pause exhausted with differing answers must refuse, got %+v", dec3)
		}
	})

	t.Run("between_write_delegates_to_protocol_unmasked_write_policy", func(t *testing.T) {
		cands := []MaskedCandidate{
			{Index: 10, Summary: allMaskedFormOK, IsWrite: true, IsPresentPause: true},
		}
		dec := DecideMaskedRequestCandidates(cands, false)
		if dec.Kind != MaskedDecisionBetweenWriteFallback || dec.ChosenIndex != -1 {
			t.Fatalf("between write must return BetweenWriteFallback, got %+v", dec)
		}
	})

	t.Run("form_compatible_ranked_first_in_clear_set_and_zero_summary_ignored", func(t *testing.T) {
		dec := DecideMaskedRequestCandidates([]MaskedCandidate{
			{Index: 10, Summary: eqFormBad},
			{Index: 20, Summary: eqFormOK},
		}, false)
		if dec.Kind != MaskedDecisionClearSet || len(dec.MatchingIndices) != 2 || dec.MatchingIndices[0] != 20 || dec.MatchingIndices[1] != 10 {
			t.Fatalf("ClearSet must rank form-compatible first ([20,10]), got %+v", dec)
		}
		// Zero-value uncompared summary must NOT silently enter Rule (d).
		decZero := DecideMaskedRequestCandidates([]MaskedCandidate{
			{Index: 99, Summary: PlacesSummary{}, IsOpenTestOwn: true},
		}, true)
		if decZero.Kind != MaskedDecisionRefuse {
			t.Fatalf("uncompared zero PlacesSummary must refuse, got %+v", decZero)
		}
	})
}

func TestRequestPlaceMatcher_CompoundBoundaries_GapSeparators_EmptyJSON_AndHygiene(t *testing.T) {
	t.Run("redis_session_gap_separator_run1", func(t *testing.T) {
		mSess := mkPlaceTestMock(
			"redis-sess-only",
			map[string]string{PIIMetadataKey: "v1:deadbeef", PIINoiseMetadataKey: "1"},
			[]string{`^x9k2m7p4$`},
			nil,
			"session:x9k2m7p4",
			"x9k2m7p4",
		)
		mCart := mkPlaceTestMock(
			"redis-sess-cart",
			map[string]string{PIIMetadataKey: "v1:deadbeef", PIINoiseMetadataKey: "1"},
			[]string{`^x9k2m7p4$`},
			nil,
			"session:x9k2m7p4:cart",
			"x9k2m7p4",
		)
		rpmSess := NewRequestPlaceMatcher(mSess)
		rpmCart := NewRequestPlaceMatcher(mCart)

		// Live: GET session:<real>:cart -> must REJECT session:<fake> (gap has ':')
		// and match ONLY session:<fake>:cart!
		sumSess := rpmSess.CompareCommandArgs("GET", []string{"GET", "session:x9k2m7p4"}, []string{"GET", "session:a1b2c3d4:cart"})
		if !sumSess.HasClearMismatch || sumSess.Verdicts[1].Verdict != PlaceDifferent {
			t.Fatalf("session:<fake> vs session:<real>:cart must be PlaceDifferent, got %+v", sumSess)
		}
		sumCart := rpmCart.CompareCommandArgs("GET", []string{"GET", "session:x9k2m7p4:cart"}, []string{"GET", "session:a1b2c3d4:cart"})
		if sumCart.HasClearMismatch || !sumCart.HasClearDecision || !sumCart.AllMaskedFormOK {
			t.Fatalf("session:<fake>:cart vs session:<real>:cart must match with FormOK, got %+v", sumCart)
		}
		// A different-length gap still matches as PlaceMasked but with FormCompatible=false so it ranks last.
		sumCartDiffLen := rpmCart.CompareCommandArgs("GET", []string{"GET", "session:x9k2m7p4:cart"}, []string{"GET", "session:real12345678:cart"})
		if sumCartDiffLen.HasClearMismatch || !sumCartDiffLen.HasClearDecision || sumCartDiffLen.AllMaskedFormOK {
			t.Fatalf("different-length gap must have FormCompatible=false, got %+v", sumCartDiffLen)
		}
		dec := DecideMaskedRequestCandidates([]MaskedCandidate{
			{Index: 0, Summary: sumSess},
			{Index: 1, Summary: sumCart},
		}, false)
		if dec.Kind != MaskedDecisionUniqueClear || dec.ChosenIndex != 1 {
			t.Fatalf("must choose cart recording (1), not session (0), got %+v", dec)
		}
	})

	t.Run("cvv_inside_order_id_run2", func(t *testing.T) {
		m := mkPlaceTestMock(
			"pay-cvv-1",
			map[string]string{PIIMetadataKey: "v1:deadbeef", PIINoiseMetadataKey: "1"},
			[]string{`^482$`},
			nil,
			"1048213",
			"482",
		)
		rpm := NewRequestPlaceMatcher(m)
		if rpm.IsPlaceMasked("order_id", "1048213") {
			t.Fatal("order_id 1048213 must stay unmasked (482 touched by digits)")
		}
		if !rpm.IsPlaceMasked("cvv", "482") {
			t.Fatal("exact cvv 482 must be marked masked")
		}
		evOrder := rpm.EvalPlace("order_id", "1048213", "1099913")
		if evOrder.Verdict != PlaceDifferent {
			t.Fatalf("order_id 1048213 vs 1099913 must be PlaceDifferent, got %+v", evOrder)
		}
		evCVV := rpm.EvalPlace("cvv", "482", "999")
		if evCVV.Verdict != PlaceMasked || !evCVV.FormCompatible {
			t.Fatalf("exact cvv 482 vs 999 must be PlaceMasked+FormCompatible, got %+v", evCVV)
		}
	})

	t.Run("one_sided_empty_json_containers_and_equal_empty_containers", func(t *testing.T) {
		m := mkPlaceTestMock(
			"patch-roles-1",
			map[string]string{PIIMetadataKey: "v1:deadbeef", PIINoiseMetadataKey: "1"},
			[]string{`^zqxk@wmbp\.com$`},
			nil,
			"42",
			"zqxk@wmbp.com",
		)
		rpm := NewRequestPlaceMatcher(m)

		sRecArr, ok := rpm.CompareJSONPlace("body",
			`{"id":42,"email":"zqxk@wmbp.com","roles":[]}`,
			`{"id":42,"email":"alice@acme.com"}`,
		)
		if !ok || !sRecArr.HasClearMismatch || sRecArr.FirstDifferentPath != "body.roles" {
			t.Fatalf("recorded-only roles:[] must fail at body.roles, got ok=%v sum=%+v", ok, sRecArr)
		}
		sLiveArr, ok := rpm.CompareJSONPlace("body",
			`{"id":42,"email":"zqxk@wmbp.com"}`,
			`{"id":42,"email":"alice@acme.com","roles":[]}`,
		)
		if !ok || !sLiveArr.HasClearMismatch || sLiveArr.FirstDifferentPath != "body.roles" {
			t.Fatalf("live-only roles:[] must fail at body.roles, got ok=%v sum=%+v", ok, sLiveArr)
		}
		sRecObj, ok := rpm.CompareJSONPlace("body",
			`{"id":42,"email":"zqxk@wmbp.com","meta":{}}`,
			`{"id":42,"email":"alice@acme.com"}`,
		)
		if !ok || !sRecObj.HasClearMismatch || sRecObj.FirstDifferentPath != "body.meta" {
			t.Fatalf("recorded-only meta:{} must fail at body.meta, got ok=%v sum=%+v", ok, sRecObj)
		}
		sLiveObj, ok := rpm.CompareJSONPlace("body",
			`{"id":42,"email":"zqxk@wmbp.com"}`,
			`{"id":42,"email":"alice@acme.com","meta":{}}`,
		)
		if !ok || !sLiveObj.HasClearMismatch || sLiveObj.FirstDifferentPath != "body.meta" {
			t.Fatalf("live-only meta:{} must fail at body.meta, got ok=%v sum=%+v", ok, sLiveObj)
		}

		// Two equal empty {} or [] bodies count as PlaceEqual (HasClearDecision=true).
		sEmptyObj, ok := rpm.CompareJSONPlace("body", `{}`, `{}`)
		if !ok || !sEmptyObj.HasClearDecision || sEmptyObj.HasClearMismatch || sEmptyObj.EqualCount != 1 {
			t.Fatalf("equal {} bodies must be PlaceEqual, got ok=%v sum=%+v", ok, sEmptyObj)
		}
		sEmptyArr, ok := rpm.CompareJSONPlace("body", `[]`, `[]`)
		if !ok || !sEmptyArr.HasClearDecision || sEmptyArr.HasClearMismatch || sEmptyArr.EqualCount != 1 {
			t.Fatalf("equal [] bodies must be PlaceEqual, got ok=%v sum=%+v", ok, sEmptyArr)
		}
	})

	t.Run("json_scalar_type_distinction_null_number_bool_vs_string", func(t *testing.T) {
		rpm := NewRequestPlaceMatcher(&models.Mock{Kind: models.HTTP, Name: "plain"})
		for _, pair := range [][2]string{
			{`{"a":1}`, `{"a":"1"}`},
			{`{"a":null}`, `{"a":"null"}`},
			{`{"a":true}`, `{"a":"true"}`},
		} {
			s, ok := rpm.CompareJSONPlace("body", pair[0], pair[1])
			if !ok || !s.HasClearMismatch || s.FirstDifferentPath != "body.a" {
				t.Fatalf("%s vs %s must be PlaceDifferent at body.a, got ok=%v sum=%+v", pair[0], pair[1], ok, s)
			}
		}
	})

	t.Run("nil_matcher_expand_json_safe_and_zero_mock_body_retention", func(t *testing.T) {
		var nilRPM *RequestPlaceMatcher
		s := nilRPM.ComparePlaces([]RequestPlace{
			{Path: "p", Recorded: `{"a":1}`, Live: `{"a":1}`, ExpandJSON: true},
		})
		if !s.HasClearDecision || s.HasClearMismatch {
			t.Fatalf("nil matcher ExpandJSON must succeed cleanly, got %+v", s)
		}

		// Verify matcher retains zero request/response bodies from *models.Mock.
		bigMock := mkPlaceTestMock(
			"big-body-1",
			map[string]string{PIIMetadataKey: "v1:legacy", PIIFieldsMetadataKey: "email: mysql.email"},
			nil,
			nil,
			"cust-1",
			"zqxk@wmbp.com",
		)
		rpm := NewRequestPlaceMatcher(bigMock)
		if rpm.metaMock != nil && (len(rpm.metaMock.Spec.MySQLRequests) != 0 || len(rpm.metaMock.Spec.GenericRequests) != 0) {
			t.Fatalf("metaMock must retain zero request bodies, got %+v", rpm.metaMock.Spec)
		}
	})

	t.Run("no_unanchored_regex_cache_thrash_over_1500_distinct_fakes", func(t *testing.T) {
		before := util.UnanchoredCompiles()
		for i := 0; i < 1500; i++ {
			fake := fmt.Sprintf("fake%04d@example.invalid", i)
			pat := fmt.Sprintf(`^fake%04d@example\.invalid$`, i)
			m := mkPlaceTestMock(
				fmt.Sprintf("m-%d", i),
				map[string]string{PIIMetadataKey: "v1:deadbeef", PIINoiseMetadataKey: "1"},
				[]string{pat},
				nil,
				"cust-1",
				fake,
			)
			rpm := NewRequestPlaceMatcher(m)
			if !rpm.IsPlaceMasked("raw", "email="+fake) {
				t.Fatalf("iter %d: expected compound mask match", i)
			}
			ev := rpm.EvalPlace("raw", "email="+fake, "email=live@example.invalid")
			if ev.Verdict != PlaceMasked {
				t.Fatalf("iter %d: got %+v, want PlaceMasked", i, ev)
			}
		}
		if after := util.UnanchoredCompiles(); after != before {
			t.Fatalf("literal noise patterns must not touch util.UnanchoredCompiles: before=%d after=%d", before, after)
		}
	})

	t.Run("v3_13_23_positional_protocol_without_noise_via_detector", func(t *testing.T) {
		prevDet := registeredDetector.Load()
		RegisterMaskedValueDetector(func(_ *models.Mock, _, recVal, _ string) (string, bool) {
			if recVal == "zqxk@wmbp.com" {
				return "email", true
			}
			return "", false
		})
		defer func() {
			if prevDet == nil {
				RegisterMaskedValueDetector(nil)
			} else {
				RegisterMaskedValueDetector(*prevDet)
			}
		}()

		m := mkPlaceTestMock(
			"pg-positional-legacy",
			map[string]string{
				PIIMetadataKey:       "v1:legacy",
				PIIFieldsMetadataKey: "email: postgresv3.email",
			},
			nil,
			nil,
			"cust-1",
			"zqxk@wmbp.com",
		)
		rpm := NewRequestPlaceMatcher(m)
		if rpm.AllowsPerPlaceIndexing() {
			t.Fatal("v3.13.23 positional recording without Noise must fail closed on AllowsPerPlaceIndexing")
		}
		sumOwn := rpm.ComparePlaces([]RequestPlace{
			{Path: "bind.0", Recorded: "cust-1", Live: "cust-1"},
			{Path: "bind.1", Recorded: "zqxk@wmbp.com", Live: "alice@acme.com"},
		})
		if sumOwn.HasClearMismatch || !sumOwn.HasClearDecision || sumOwn.MaskedCount != 1 {
			t.Fatalf("v3.13.23 positional own call got %+v, want HasClearDecision+MaskedCount=1", sumOwn)
		}
		sumForeign := rpm.ComparePlaces([]RequestPlace{
			{Path: "bind.0", Recorded: "cust-1", Live: "cust-2"},
			{Path: "bind.1", Recorded: "zqxk@wmbp.com", Live: "alice@acme.com"},
		})
		if !sumForeign.HasClearMismatch || sumForeign.FirstDifferentPath != "bind.0" {
			t.Fatalf("v3.13.23 positional foreign call must reject at bind.0, got %+v", sumForeign)
		}
	})
}

// TestDecideMaskedRequestCandidates_SixRowContractAndStartup3000 verifies the
// six-row fallback contract across small (5) and large (300 / 3,000) shapes,
// including a start-up recording sitting beside 3,000 masked recordings under
// 200 callers with a test open.
func TestDecideMaskedRequestCandidates_SixRowContractAndStartup3000(t *testing.T) {
	const (
		maskedPhone = "555-0199"
		phoneNoise  = `^555-0199$`
		maskedMail  = "zqxk@wmbp.com"
		mailNoise   = `^zqxk@wmbp\.com$`
	)

	// Row 1: field left out by app (SQL NULL / empty) beside a masked recorded
	// value, called once and twice -> serves own #1 then own #2 in order.
	t.Run("row1_omitted_null_field_once_and_twice", func(t *testing.T) {
		m := mkPlaceTestMock(
			"null-write-1",
			map[string]string{PIIMetadataKey: "v1:deadbeef", PIINoiseMetadataKey: "1", PIIFieldsMetadataKey: "phone: mysql.phone"},
			[]string{phoneNoise},
			nil,
			"cust-1",
			maskedPhone,
		)
		rpm := NewRequestPlaceMatcher(m)
		sum := rpm.ComparePlaces([]RequestPlace{
			{Path: "phone", Recorded: maskedPhone, Live: ""},
		})
		if !sum.AllMaskedOrEmpty || sum.HasClearMismatch {
			t.Fatalf("omitted/NULL live against masked phone got %+v, want AllMaskedOrEmpty", sum)
		}
		cands := []MaskedCandidate{
			{Index: 101, Summary: sum, IsOpenTestOwn: true, IsWrite: true},
			{Index: 102, Summary: sum, IsOpenTestOwn: true, IsWrite: true},
		}
		d1 := DecideMaskedRequestCandidates(cands, true)
		if d1.Kind != MaskedDecisionOpenTestOwnNext || d1.ChosenIndex != 101 || !d1.NeedsNotice {
			t.Fatalf("call 1 got %+v, want OpenTestOwnNext(101)+NeedsNotice", d1)
		}
		cands[0].AlreadyUsed = true
		d2 := DecideMaskedRequestCandidates(cands, true)
		if d2.Kind != MaskedDecisionOpenTestOwnNext || d2.ChosenIndex != 102 || !d2.NeedsNotice {
			t.Fatalf("call 2 got %+v, want OpenTestOwnNext(102)+NeedsNotice", d2)
		}
	})

	// Row 2: same masked write twice -> both confirmed, each with its own recording.
	t.Run("row2_same_masked_write_twice_distinct_recordings", func(t *testing.T) {
		m := mkPlaceTestMock(
			"same-masked-write",
			map[string]string{PIIMetadataKey: "v1:deadbeef", PIINoiseMetadataKey: "1", PIIFieldsMetadataKey: "phone: mysql.phone"},
			[]string{phoneNoise},
			nil,
			"cust-1",
			maskedPhone,
		)
		rpm := NewRequestPlaceMatcher(m)
		sum := rpm.ComparePlaces([]RequestPlace{
			{Path: "phone", Recorded: maskedPhone, Live: "555-8241"},
		})
		cands := []MaskedCandidate{
			{Index: 201, Summary: sum, IsOpenTestOwn: true, IsWrite: true},
			{Index: 202, Summary: sum, IsOpenTestOwn: true, IsWrite: true},
		}
		d1 := DecideMaskedRequestCandidates(cands, true)
		if d1.Kind != MaskedDecisionOpenTestOwnNext || d1.ChosenIndex != 201 {
			t.Fatalf("write 1 got %+v, want 201", d1)
		}
		cands[0].AlreadyUsed = true
		d2 := DecideMaskedRequestCandidates(cands, true)
		if d2.Kind != MaskedDecisionOpenTestOwnNext || d2.ChosenIndex != 202 {
			t.Fatalf("write 2 got %+v, want 202", d2)
		}
	})

	// Row 3: two writes with a new UUID each -> 1st call = 1st recording,
	// 2nd call = 2nd recording, strictly in recorded order.
	t.Run("row3_two_writes_new_uuid_strict_recorded_order", func(t *testing.T) {
		uuidJudge := func(path, _, _ string) PlaceVerdict {
			if path == "id" {
				return PlaceDynamic
			}
			return PlaceDifferent
		}
		m := mkPlaceTestMock(
			"uuid-masked-write",
			map[string]string{PIIMetadataKey: "v1:deadbeef", PIINoiseMetadataKey: "1", PIIFieldsMetadataKey: "phone: mysql.phone"},
			[]string{phoneNoise},
			nil,
			"11111111-2222-4333-8444-000000000001",
			maskedPhone,
		)
		rpm := NewRequestPlaceMatcherWithOptions(m, RequestPlaceMatcherOptions{ClearJudge: uuidJudge})
		sum1 := rpm.ComparePlaces([]RequestPlace{
			{Path: "id", Recorded: "11111111-2222-4333-8444-000000000001", Live: "aaaaaaaa-bbbb-4ccc-8ddd-000000000001"},
			{Path: "phone", Recorded: maskedPhone, Live: "555-8241"},
		})
		sum2 := rpm.ComparePlaces([]RequestPlace{
			{Path: "id", Recorded: "11111111-2222-4333-8444-000000000002", Live: "aaaaaaaa-bbbb-4ccc-8ddd-000000000002"},
			{Path: "phone", Recorded: maskedPhone, Live: "555-8241"},
		})
		if !sum1.AllMaskedOrEmpty || sum1.DynamicCount != 1 || sum1.MaskedCount != 1 {
			t.Fatalf("expected DynamicCount=1 MaskedCount=1 AllMaskedOrEmpty=true, got %+v", sum1)
		}
		cands := []MaskedCandidate{
			{Index: 301, Summary: sum1, IsOpenTestOwn: true, IsWrite: true},
			{Index: 302, Summary: sum2, IsOpenTestOwn: true, IsWrite: true},
		}
		d1 := DecideMaskedRequestCandidates(cands, true)
		if d1.Kind != MaskedDecisionOpenTestOwnNext || d1.ChosenIndex != 301 {
			t.Fatalf("1st UUID write must pick 1st recording (301), got %+v", d1)
		}
		cands[0].AlreadyUsed = true
		d2 := DecideMaskedRequestCandidates(cands, true)
		if d2.Kind != MaskedDecisionOpenTestOwnNext || d2.ChosenIndex != 302 {
			t.Fatalf("2nd UUID write must pick 2nd recording (302), got %+v", d2)
		}

		// Row 4: one write too many -> refused.
		cands[1].AlreadyUsed = true
		d3 := DecideMaskedRequestCandidates(cands, true)
		if d3.Kind != MaskedDecisionRefuse || d3.ChosenIndex != -1 {
			t.Fatalf("one write too many must refuse, got %+v", d3)
		}
	})

	// Row 5: small set (5 recordings) and large set (300 recordings, >256)
	// produce the exact same verdict sequence.
	t.Run("row5_small_5_and_large_300_identical_verdicts", func(t *testing.T) {
		allMasked := PlacesSummary{MaskedCount: 1, AllMaskedOrEmpty: true, AllMaskedFormOK: true}
		for _, outsideCount := range []int{3, 300} {
			cands := make([]MaskedCandidate, 0, outsideCount+2)
			for i := 0; i < outsideCount; i++ {
				cands = append(cands, MaskedCandidate{
					Index:         i,
					Summary:       allMasked,
					IsOpenTestOwn: false,
					IsWrite:       true,
					AnswerKey:     fmt.Sprintf("out-%d", i),
				})
			}
			own1Idx := len(cands)
			cands = append(cands, MaskedCandidate{Index: 9001, Summary: allMasked, IsOpenTestOwn: true, IsWrite: true})
			own2Idx := len(cands)
			cands = append(cands, MaskedCandidate{Index: 9002, Summary: allMasked, IsOpenTestOwn: true, IsWrite: true})

			d1 := DecideMaskedRequestCandidates(cands, true)
			if d1.Kind != MaskedDecisionOpenTestOwnNext || d1.ChosenIndex != 9001 {
				t.Fatalf("outsideCount=%d call 1 got %+v, want 9001", outsideCount, d1)
			}
			cands[own1Idx].AlreadyUsed = true
			d2 := DecideMaskedRequestCandidates(cands, true)
			if d2.Kind != MaskedDecisionOpenTestOwnNext || d2.ChosenIndex != 9002 {
				t.Fatalf("outsideCount=%d call 2 got %+v, want 9002", outsideCount, d2)
			}
			cands[own2Idx].AlreadyUsed = true
			d3 := DecideMaskedRequestCandidates(cands, true)
			if d3.Kind != MaskedDecisionRefuse {
				t.Fatalf("outsideCount=%d call 3 got %+v, want Refuse", outsideCount, d3)
			}
		}
	})

	// Row 6: 3,000 masked recordings + 1 start-up recording beside them + 5
	// open-test own recordings, 200 callers with a test open: own 5 served once
	// each in order, remaining 195 refused, start-up recording served 0 times.
	t.Run("row6_startup_row_beside_3000_masked_200_callers_open_never_served", func(t *testing.T) {
		m := mkPlaceTestMock(
			"mail-only-rec",
			map[string]string{PIIMetadataKey: "v1:deadbeef", PIINoiseMetadataKey: "1", PIIFieldsMetadataKey: "email: mysql.email"},
			[]string{mailNoise},
			nil,
			"cust-1",
			maskedMail,
		)
		rpm := NewRequestPlaceMatcher(m)
		sumMasked := rpm.ComparePlaces([]RequestPlace{
			{Path: "email", Recorded: maskedMail, Live: "alice@real.example"},
		})
		if !sumMasked.AllMaskedOrEmpty || sumMasked.HasClearDecision || sumMasked.HasClearMismatch {
			t.Fatalf("expected AllMaskedOrEmpty for masked-only email, got %+v", sumMasked)
		}

		const (
			startupIndex = 1900001
			outsideTotal = 3000
			ownTotal     = 5
			totalCallers = 200
		)
		cands := make([]MaskedCandidate, 0, outsideTotal+ownTotal+1)
		// Start-up recording (pause 0, NOT the open test's own) sits FIRST.
		cands = append(cands, MaskedCandidate{
			Index:          startupIndex,
			Summary:        sumMasked,
			IsOpenTestOwn:  false,
			IsPresentPause: true,
			AlreadyUsed:    false,
			AnswerKey:      "startup-row",
		})
		for i := 0; i < outsideTotal; i++ {
			cands = append(cands, MaskedCandidate{
				Index:         1500001 + i,
				Summary:       sumMasked,
				IsOpenTestOwn: false,
				AnswerKey:     fmt.Sprintf("outside-%d", i),
			})
		}
		ownPos := make(map[int]int, ownTotal)
		for i := 0; i < ownTotal; i++ {
			idx := 1700040 + i
			ownPos[idx] = len(cands)
			cands = append(cands, MaskedCandidate{
				Index:         idx,
				Summary:       sumMasked,
				IsOpenTestOwn: true,
				AnswerKey:     fmt.Sprintf("own-%d", i),
			})
		}

		servedOwn := 0
		refused := 0
		servedStartup := 0
		servedOutside := 0
		for c := 0; c < totalCallers; c++ {
			dec := DecideMaskedRequestCandidates(cands, true)
			switch dec.Kind {
			case MaskedDecisionOpenTestOwnNext:
				if dec.ChosenIndex == startupIndex {
					servedStartup++
				} else if pos, ok := ownPos[dec.ChosenIndex]; ok {
					wantIdx := 1700040 + servedOwn
					if dec.ChosenIndex != wantIdx {
						t.Fatalf("caller %d got own %d, want %d in recorded order", c, dec.ChosenIndex, wantIdx)
					}
					cands[pos].AlreadyUsed = true
					servedOwn++
				} else {
					servedOutside++
				}
			case MaskedDecisionRefuse:
				refused++
			default:
				t.Fatalf("caller %d unexpected open-test decision %+v", c, dec)
			}
		}
		if servedStartup != 0 || servedOutside != 0 {
			t.Fatalf("open test leaked non-own rows: startup=%d outside=%d", servedStartup, servedOutside)
		}
		if servedOwn != ownTotal || refused != totalCallers-ownTotal {
			t.Fatalf("open test counts: servedOwn=%d refused=%d, want (%d, %d)",
				servedOwn, refused, ownTotal, totalCallers-ownTotal)
		}
	})
}

func allowsNamedIndexingCheck(rpm *RequestPlaceMatcher) (bool, bool) {
	type namedIndexer interface {
		AllowsNamedPlaceIndexing() bool
	}
	ni, ok := any(rpm).(namedIndexer)
	if !ok {
		return false, false
	}
	return ni.AllowsNamedPlaceIndexing(), true
}

func TestRequestPlaceMatcher_AllowsIndexing_SplitNamedAndPositional_B1ToB4(t *testing.T) {
	t.Run("B1_bare_protocol_envelope_and_kind_only_refuse_both", func(t *testing.T) {
		badFields := []struct {
			name   string
			fields string
			noise  []string
		}{
			{"bare_generic", "email: generic", nil},
			{"bare_redis", "email: redis", nil},
			{"bare_grpc", "email: grpc", nil},
			{"bare_postgresv3", "email: postgresv3", nil},
			{"bare_mysql", "email: mysql", nil},
			{"bare_mongo", "email: mongo", nil},
			{"bare_request_body", "email: request.body", nil},
			{"bare_request_url", "email: request.url", nil},
			{"bare_request_header", "email: request.header", nil},
			{"bare_request_body_dot", "email: request.body.", nil},
			{"bare_kind_email", "email", nil},
			{"bare_kind_phone", "phone", nil},
			{"bare_kind_ssn", "ssn", nil},
			{"bare_kind_name", "name", nil},
			{"bare_kind_custom", "custom", nil},
			{"bare_kind_with_noise", "email", []string{`^zqxkw@example\.com$`}},
			{"truncated_and_more", "email: mongo.email, and more", []string{`^zqxkw@example\.com$`}},
			{"response_plus_and_more", "email: response.email, and more", []string{`^zqxkw@example\.com$`}},
			{"ellipsis_ascii", "email: ...deep.email", []string{`^zqxkw@example\.com$`}},
			{"ellipsis_unicode", "email: \u2026deep.email", []string{`^zqxkw@example\.com$`}},
			{"generic_a_field", "email: a field", []string{`^zqxkw@example\.com$`}},
			{"wildcard_path", "email: body.*", nil},
			{"positional_only", "email: [0]", nil},
			{"comma_only_with_noise", ", ,", []string{`^zqxkw@example\.com$`}},
			{"empty_path", "email: ", nil},
			{"unknown_path", "email: unknown", nil},
			{"whitespace_path", "email: some field name", nil},
		}
		for _, tc := range badFields {
			t.Run(tc.name, func(t *testing.T) {
				m := mkPlaceTestMock("b1-"+tc.name, map[string]string{
					PIIMetadataKey:       "v1:deadbeef",
					PIIFieldsMetadataKey: tc.fields,
				}, tc.noise, nil, "cust-1001", "zqxkw@example.com")
				rpm := NewRequestPlaceMatcher(m)
				if rpm.AllowsPerPlaceIndexing() {
					t.Fatalf("%s (%q): AllowsPerPlaceIndexing()=true, want false", tc.name, tc.fields)
				}
				named, hasMethod := allowsNamedIndexingCheck(rpm)
				if !hasMethod {
					t.Fatalf("RequestPlaceMatcher missing AllowsNamedPlaceIndexing()")
				}
				if named {
					t.Fatalf("%s (%q): AllowsNamedPlaceIndexing()=true, want false", tc.name, tc.fields)
				}
			})
		}
	})

	t.Run("B2_redaction_plus_pii_without_pii_noise_key_refuses_both", func(t *testing.T) {
		cases := []struct {
			name  string
			meta  map[string]string
			noise []string
		}{
			{
				name: "redaction_and_named_pii_with_pii_only_noise",
				meta: map[string]string{
					PIIMetadataKey:       "v1:legacy",
					PIIFieldsMetadataKey: "email: mongo.email",
					RedactionMetadataKey: "v1",
				},
				noise: []string{`^zqxkw@example\.com$`},
			},
			{
				name: "redaction_and_named_pii_with_two_noise_entries_no_key",
				meta: map[string]string{
					PIIMetadataKey:       "v1:legacy",
					PIIFieldsMetadataKey: "email: mongo.email",
					RedactionMetadataKey: "v1",
				},
				noise: []string{`^zqxkw@example\.com$`, `^resp-secret-tok-999$`},
			},
			{
				name: "redaction_and_response_pii_with_pii_only_noise",
				meta: map[string]string{
					PIIMetadataKey:       "v1:legacy",
					PIIFieldsMetadataKey: "email: response.email",
					RedactionMetadataKey: "v1",
				},
				noise: []string{`^zqxkw@example\.com$`},
			},
			{
				name: "unnoised_redaction_only",
				meta: map[string]string{
					RedactionMetadataKey: "v1",
				},
				noise: nil,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m := mkPlaceTestMock("b2-"+tc.name, tc.meta, tc.noise, nil, "cust-1001", "zqxkw@example.com")
				rpm := NewRequestPlaceMatcher(m)
				if rpm.AllowsPerPlaceIndexing() {
					t.Fatalf("%s: AllowsPerPlaceIndexing()=true, want false", tc.name)
				}
				named, hasMethod := allowsNamedIndexingCheck(rpm)
				if !hasMethod {
					t.Fatalf("RequestPlaceMatcher missing AllowsNamedPlaceIndexing()")
				}
				if named {
					t.Fatalf("%s: AllowsNamedPlaceIndexing()=true, want false", tc.name)
				}
			})
		}
	})

	t.Run("B3_answer_only_keeps_clear_request_fields_strict", func(t *testing.T) {
		prevDet := registeredDetector.Load()
		RegisterMaskedValueDetector(func(_ *models.Mock, _, recVal, _ string) (string, bool) {
			if strings.Contains(recVal, "@") {
				return "email", true
			}
			return "", false
		})
		defer func() {
			if prevDet == nil {
				RegisterMaskedValueDetector(nil)
			} else {
				RegisterMaskedValueDetector(*prevDet)
			}
		}()

		answerOnlyCases := []struct {
			name   string
			fields string
			noise  []string
		}{
			{"response_email_no_noise", "email: response.email", nil},
			{"response_body_email_with_resp_noise", "email: response.body.email", []string{`^fake-resp@example\.invalid$`}},
			{"response_body_multiple_fields", "email: response.body.email, phone: response.body.phone", nil},
			{"response_envelope_only", "email: response.body", nil},
		}
		for _, tc := range answerOnlyCases {
			t.Run(tc.name, func(t *testing.T) {
				m := mkPlaceTestMock("b3-"+tc.name, map[string]string{
					PIIMetadataKey:       "v1:deadbeef",
					PIIFieldsMetadataKey: tc.fields,
				}, tc.noise, nil, "cust-1001", "alice@acme.com")
				m.Kind = models.HTTP
				rpm := NewRequestPlaceMatcher(m)
				if !rpm.AllowsPerPlaceIndexing() {
					t.Fatalf("%s: expected AllowsPerPlaceIndexing()=true for proven answer-only mask", tc.name)
				}
				named, hasMethod := allowsNamedIndexingCheck(rpm)
				if !hasMethod || !named {
					t.Fatalf("%s: expected AllowsNamedPlaceIndexing()=true (hasMethod=%v named=%v)", tc.name, hasMethod, named)
				}
				if rpm.IsPlaceMasked("email", "alice@acme.com") {
					t.Fatalf("%s: clear request email must NOT be marked masked when only response was masked", tc.name)
				}
				if rpm.IsPlaceMasked("customer_id", "cust-1001") {
					t.Fatalf("%s: clear request customer_id must NOT be marked masked", tc.name)
				}
				evDiff := rpm.EvalPlace("email", "alice@acme.com", "bob@acme.com")
				if evDiff.Verdict != PlaceDifferent {
					t.Fatalf("%s: clear request email diff must return PlaceDifferent, got %+v", tc.name, evDiff)
				}
				evEq := rpm.EvalPlace("email", "alice@acme.com", "alice@acme.com")
				if evEq.Verdict != PlaceEqual {
					t.Fatalf("%s: clear request email equal must return PlaceEqual, got %+v", tc.name, evEq)
				}
			})
		}

		// Protocol-prefixed "<proto>.response.<field>" / "<proto>.resp.<field>"
		// labels are emitted for request JSON keys named "response"/"resp" on
		// non-HTTP/1 protocols: they MUST NOT be declared answer-only.
		protoResponseKeyCases := []struct {
			name      string
			fields    string
			placePath string
			recVal    string
			liveVal   string
		}{
			{"http2_response_email", "email: http2.response.email", "response.email", "fake-a@example.invalid", "real-a@corp.org"},
			{"redis_response_user_email", "email: redis.response.user.email", "response.user.email", "fake-b@example.invalid", "real-b@corp.org"},
			{"kafka_resp_phone", "phone: kafka.resp.phone", "resp.phone", "555-019-8841", "555-019-1234"},
		}
		for _, tc := range protoResponseKeyCases {
			t.Run(tc.name, func(t *testing.T) {
				m := mkPlaceTestMock("b3-proto-"+tc.name, map[string]string{
					PIIMetadataKey:       "v1:legacy",
					PIIFieldsMetadataKey: tc.fields,
				}, nil, nil, "cust-1001", tc.recVal)
				rpm := NewRequestPlaceMatcher(m)
				if rpm.AllowsPerPlaceIndexing() {
					t.Fatalf("%s: positional AllowsPerPlaceIndexing() must stay false without Noise coverage", tc.name)
				}
				named, hasMethod := allowsNamedIndexingCheck(rpm)
				if !hasMethod || !named {
					t.Fatalf("%s: named-place AllowsNamedPlaceIndexing() must be true (hasMethod=%v named=%v)", tc.name, hasMethod, named)
				}
				if !rpm.IsPlaceMasked(tc.placePath, tc.recVal) {
					t.Fatalf("%s: request place %q must be masked (not declared answer-only)", tc.name, tc.placePath)
				}
				if ev := rpm.EvalPlace(tc.placePath, tc.recVal, tc.liveVal); ev.Verdict != PlaceMasked {
					t.Fatalf("%s: changed value on %q must return PlaceMasked, got %+v", tc.name, tc.placePath, ev)
				}
				if evClear := rpm.EvalPlace("customer_id", "cust-1001", "cust-2002"); evClear.Verdict != PlaceDifferent {
					t.Fatalf("%s: clear sibling mismatch must stay PlaceDifferent, got %+v", tc.name, evClear)
				}
			})
		}

		// Protocol-prefixed common-word fields (e.g. "custom: http2.message",
		// "email: mysql.data") stay fail-closed on BOTH indexing methods while
		// still keeping the entry in piiFields so IsPlaceMasked recognizes them.
		for _, tc := range []struct {
			name   string
			fields string
			place  string
		}{
			{"http2_message_kept_for_place_match", "custom: http2.message", "message"},
			{"mysql_data_kept_for_place_match", "email: mysql.data", "data"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m := mkPlaceTestMock("fa3-"+tc.name, map[string]string{
					PIIMetadataKey:       "v1:legacy",
					PIIFieldsMetadataKey: tc.fields,
				}, nil, nil, "cust-1001", "opaque-fake-val")
				rpm := NewRequestPlaceMatcher(m)
				if rpm.AllowsPerPlaceIndexing() {
					t.Fatalf("%s: expected AllowsPerPlaceIndexing()=false", tc.name)
				}
				if named, _ := allowsNamedIndexingCheck(rpm); named {
					t.Fatalf("%s: expected AllowsNamedPlaceIndexing()=false", tc.name)
				}
				if !rpm.IsPlaceMasked(tc.place, "opaque-fake-val") {
					t.Fatalf("%s: expected IsPlaceMasked(%q)=true", tc.name, tc.place)
				}
			})
		}
	})

	t.Run("B4_positional_v31323_stays_out_while_named_indexer_allows_clear_siblings", func(t *testing.T) {
		namedOnlyCases := []struct {
			name   string
			fields string
			noise  []string
			maskK  string
		}{
			{"v31323_name_no_noise", "name: postgresv3.full_name", nil, "full_name"},
			{"v31323_email_no_noise", "email: mongo.email", nil, "email"},
			{"multi_kinds_with_non_email_noise", "phone: sqs.phone, name: sqs.full_name, custom: sqs.merchant_name", []string{`^redacted-val$`}, "phone"},
		}
		for _, tc := range namedOnlyCases {
			t.Run(tc.name, func(t *testing.T) {
				m := mkPlaceTestMock("b4-"+tc.name, map[string]string{
					PIIMetadataKey:       "v1:legacy",
					PIIFieldsMetadataKey: tc.fields,
				}, tc.noise, nil, "cust-1001", "Jane Fake")
				rpm := NewRequestPlaceMatcher(m)
				if rpm.AllowsPerPlaceIndexing() {
					t.Fatalf("%s: positional AllowsPerPlaceIndexing() must stay false without Noise coverage", tc.name)
				}
				named, hasMethod := allowsNamedIndexingCheck(rpm)
				if !hasMethod || !named {
					t.Fatalf("%s: named-place AllowsNamedPlaceIndexing() must be true (hasMethod=%v named=%v)", tc.name, hasMethod, named)
				}
				if rpm.IsPlaceMasked("customer_id", "cust-1001") {
					t.Fatalf("%s: clear sibling customer_id must stay unmasked", tc.name)
				}
				if !rpm.IsPlaceMasked(tc.maskK, "Jane Fake") {
					t.Fatalf("%s: named masked field %q must be flagged masked", tc.name, tc.maskK)
				}
			})
		}
	})
}

// TestRequestPlaceMatcher_RandomGenerator_IndexVsFullComparisonZeroDiffs
// generates 1,000+ randomized recordings with masks at every place across all
// metadata styles and verifies that whenever AllowsNamedPlaceIndexing() or
// AllowsPerPlaceIndexing() returns true, the index's per-slot accept/reject
// verdict has ZERO differences against full ComparePlaces (and never exposes
// an uncovered masked place as a clear indexed slot).
func TestRequestPlaceMatcher_RandomGenerator_IndexVsFullComparisonZeroDiffs(t *testing.T) {
	rng := rand.New(rand.NewSource(20261229))
	fieldNames := []string{"customer_id", "email", "phone", "full_name", "tenant_id", "user.handle"}
	fakeEmails := []string{"zqxkw@example.invalid", "mnbvc@example.invalid", "plmok@example.invalid"}
	fakePhones := []string{"555-019-8841", "555-019-7732", "555-019-6623"}
	fakeNames := []string{"Zed Masked", "Qux Redacted", "Vex Alias"}
	badEntries := []string{
		"email: generic", "email: redis", "email: grpc", "email: postgresv3",
		"email: mysql", "email: request.body", "email: request.url", "email: request.header",
		"email", "phone", "email: mongo.email, and more", "email: response.email, and more",
		"email: ...deep.email", "email: \u2026deep.email", "email: a field",
		"email: body.*", "email: [0]", "email: unknown", ", ,",
	}

	// simulateIndexAccepts models a ShapeBucketIndex / BodyKeyIndex: every
	// non-masked slot (IsPlaceMasked == false) is indexed and requires exact
	// equality; masked slots are skipped by the index and verified by
	// ComparePlaces on the narrowed candidate.
	simulateIndexMatches := func(rpm *RequestPlaceMatcher, places []RequestPlace) bool {
		for _, p := range places {
			if rpm.IsPlaceMasked(p.Path, p.Recorded) {
				continue
			}
			if p.Recorded != p.Live {
				return false
			}
		}
		sum := rpm.ComparePlaces(places)
		return !sum.HasClearMismatch && (sum.HasClearDecision || sum.AllMaskedOrEmpty)
	}

	fullMatches := func(rpm *RequestPlaceMatcher, places []RequestPlace) bool {
		sum := rpm.ComparePlaces(places)
		return !sum.HasClearMismatch && (sum.HasClearDecision || sum.AllMaskedOrEmpty)
	}

	const iterations = 1200
	checkedNamed := 0
	checkedPositional := 0
	for iter := 0; iter < iterations; iter++ {
		numSlots := 2 + rng.Intn(4) // 2..5 slots
		perm := rng.Perm(len(fieldNames))[:numSlots]
		recVals := make([]string, numSlots)
		names := make([]string, numSlots)
		for i := 0; i < numSlots; i++ {
			names[i] = fieldNames[perm[i]]
			recVals[i] = fmt.Sprintf("clear-%d-%d", iter, i)
		}
		maskSlot := rng.Intn(numSlots)
		maskField := names[maskSlot]
		mode := iter % 11

		meta := map[string]string{}
		var noise []string
		var reqBodyNoise map[string][]string
		hasActualReqMask := false
		compoundMask := false

		switch mode {
		case 0: // Plain or bare keployPII stamp
			if rng.Intn(2) == 0 {
				meta[PIIMetadataKey] = "v1:deadbeef"
			}
		case 1: // Modern keployPIINoise=1 with exact Noise (with or without "and more")
			hasActualReqMask = true
			fk := fakeEmails[rng.Intn(len(fakeEmails))]
			recVals[maskSlot] = fk
			meta[PIIMetadataKey] = "v1:deadbeef"
			meta[PIINoiseMetadataKey] = "1"
			meta[PIIFieldsMetadataKey] = "email: mongo." + maskField
			if rng.Intn(2) == 0 {
				meta[PIIFieldsMetadataKey] += ", and more"
			}
			noise = []string{"^" + strings.ReplaceAll(fk, ".", `\.`) + "$"}
		case 2: // Modern keployPIINoise=1 with compound masked value
			hasActualReqMask = true
			compoundMask = true
			fk := fakeEmails[rng.Intn(len(fakeEmails))]
			recVals[maskSlot] = "user:" + fk + ":v1"
			meta[PIIMetadataKey] = "v1:deadbeef"
			meta[PIINoiseMetadataKey] = "1"
			meta[PIIFieldsMetadataKey] = "email: request.body." + maskField
			noise = []string{"^" + strings.ReplaceAll(fk, ".", `\.`) + "$"}
		case 3: // v3.13.25 email with 1-to-1 Noise (no keployPIINoise)
			hasActualReqMask = true
			fk := fakeEmails[rng.Intn(len(fakeEmails))]
			recVals[maskSlot] = fk
			meta[PIIMetadataKey] = "v1:deadbeef"
			meta[PIIFieldsMetadataKey] = "email: mysql." + maskField
			noise = []string{"^" + strings.ReplaceAll(fk, ".", `\.`) + "$"}
		case 4: // Named non-email / unnoised complete keployPIIFields (no keployPIINoise)
			hasActualReqMask = true
			kind := "name"
			fk := fakeNames[rng.Intn(len(fakeNames))]
			if rng.Intn(2) == 0 {
				kind = "phone"
				fk = fakePhones[rng.Intn(len(fakePhones))]
			}
			recVals[maskSlot] = fk
			meta[PIIMetadataKey] = "v1:legacy"
			meta[PIIFieldsMetadataKey] = kind + ": mongo." + maskField
		case 5: // Proven HTTP/1.1 answer-only mask (kind==Http + unprefixed response.*) while request has same field name with clear real value!
			recVals[maskSlot] = "real-" + fmt.Sprintf("%d", iter) + "@acme.com"
			meta[PIIMetadataKey] = "v1:deadbeef"
			if rng.Intn(2) == 0 {
				meta[PIIFieldsMetadataKey] = "email: response.body." + maskField
			} else {
				meta[PIIFieldsMetadataKey] = "email: response." + maskField
			}
			if rng.Intn(2) == 0 {
				noise = []string{`^resp-only-fake@example\.invalid$`}
			}
		case 6: // B1: bare protocol / envelope / kind-only / truncated / unreadable -> MUST refuse BOTH
			hasActualReqMask = true
			recVals[maskSlot] = fakeEmails[rng.Intn(len(fakeEmails))]
			meta[PIIMetadataKey] = "v1:legacy"
			meta[PIIFieldsMetadataKey] = badEntries[rng.Intn(len(badEntries))]
		case 7: // B2: keployRedaction + keployPIIFields + PII-only Noise (no keployPIINoise) -> MUST refuse BOTH
			hasActualReqMask = true
			fk := fakeEmails[rng.Intn(len(fakeEmails))]
			recVals[maskSlot] = fk
			meta[PIIMetadataKey] = "v1:legacy"
			meta[PIIFieldsMetadataKey] = "email: mongo." + maskField
			meta[RedactionMetadataKey] = "v1"
			noise = []string{"^" + strings.ReplaceAll(fk, ".", `\.`) + "$"}
		case 8: // Whole-request unclear (blanked / dropped / ReqBodyNoise) -> MUST refuse BOTH
			hasActualReqMask = true
			switch rng.Intn(3) {
			case 0:
				meta[PIIMetadataKey] = PIIBlankedStamp
			case 1:
				meta[PIIMetadataKey] = "v1:deadbeef"
				meta[piiUnmaskedMetadataKey] = "body-unreadable-dropped"
			default:
				meta[PIIMetadataKey] = "v1:deadbeef"
				meta[PIIFieldsMetadataKey] = "email: mongo." + maskField
				reqBodyNoise = map[string][]string{"body." + maskField: {}}
			}
		case 9: // Secret-only keployRedaction with Noise (no PII)
			hasActualReqMask = true
			fk := "tok-redacted-999111"
			recVals[maskSlot] = fk
			meta[RedactionMetadataKey] = "v1"
			noise = []string{"^" + fk + "$"}
		case 10: // Non-HTTP/1.1 bare "response.<field>" OR protocol-prefixed "<proto>.response.<field>" request JSON key -> MUST stay masked on request, positional=false, named=true
			hasActualReqMask = true
			fk := fakeEmails[rng.Intn(len(fakeEmails))]
			recVals[maskSlot] = fk
			protoPrefixes := []string{"http2", "grpc", "redis", "kafka", "mongo", "mysql", "postgresv3", "pulsar", "sqs", "generic"}
			pfx := protoPrefixes[rng.Intn(len(protoPrefixes))]
			switch rng.Intn(3) {
			case 0:
				names[maskSlot] = "response." + maskField
				meta[PIIFieldsMetadataKey] = "email: " + pfx + ".response." + maskField
			case 1:
				names[maskSlot] = "resp." + maskField
				meta[PIIFieldsMetadataKey] = "email: " + pfx + ".resp." + maskField
			default:
				// Bare response.<field> on a non-HTTP/1.1 (MySQL) mock must NOT take the HTTP/1.1 shortcut.
				names[maskSlot] = "response." + maskField
				meta[PIIFieldsMetadataKey] = "email: response." + maskField
			}
			meta[PIIMetadataKey] = "v1:legacy"
		}

		m := mkPlaceTestMock(fmt.Sprintf("rnd-%d", iter), meta, noise, reqBodyNoise, recVals[0], recVals[maskSlot])
		if mode == 5 {
			m.Kind = models.HTTP
		}
		rpm := NewRequestPlaceMatcher(m)
		allowPos := rpm.AllowsPerPlaceIndexing()
		allowNamed, hasNamed := allowsNamedIndexingCheck(rpm)
		if !hasNamed {
			t.Fatalf("iter %d: RequestPlaceMatcher missing AllowsNamedPlaceIndexing()", iter)
		}

		// Modes 6, 7, 8 MUST fail closed on BOTH positional and named indexers.
		if mode == 6 || mode == 7 || mode == 8 {
			if allowPos || allowNamed {
				t.Fatalf("iter %d mode %d (meta=%v): must fail closed, got pos=%v named=%v", iter, mode, meta, allowPos, allowNamed)
			}
			continue
		}
		// Mode 10 (protocol-prefixed "<proto>.response.<field>" without Noise)
		// MUST keep positional indexing off and named indexing on.
		if mode == 10 {
			if allowPos || !allowNamed {
				t.Fatalf("iter %d mode 10 (meta=%v): want pos=false named=true, got pos=%v named=%v", iter, meta, allowPos, allowNamed)
			}
		}

		// Build 3 live probes: (a) own call (masked slot changed if masked),
		// (b) foreign call (a clear slot changed), (c) masked-slot-changed on
		// answer-only (must be REJECTED because request slot is clear!).
		clearSlot := (maskSlot + 1) % numSlots
		buildPlaces := func(positional bool, mutateSlot int, newVal string) []RequestPlace {
			ps := make([]RequestPlace, numSlots)
			for i := 0; i < numSlots; i++ {
				path := names[i]
				if positional {
					path = fmt.Sprintf("bind.%d", i)
				}
				lv := recVals[i]
				if i == mutateSlot {
					lv = newVal
				}
				ps[i] = RequestPlace{Path: path, Recorded: recVals[i], Live: lv}
			}
			return ps
		}

		liveMaskedVal := "live-other@corp.org"
		if compoundMask {
			liveMaskedVal = "user:live-other@corp.org:v1"
		}
		liveForeignVal := fmt.Sprintf("foreign-cust-%d", iter)

		if allowNamed {
			checkedNamed++
			if hasActualReqMask && !rpm.IsPlaceMasked(names[maskSlot], recVals[maskSlot]) {
				t.Fatalf("iter %d mode %d: AllowsNamedPlaceIndexing=true but IsPlaceMasked(%q, %q)=false!",
					iter, mode, names[maskSlot], recVals[maskSlot])
			}
			if rpm.IsPlaceMasked(names[clearSlot], recVals[clearSlot]) {
				t.Fatalf("iter %d mode %d: clear slot %q falsely marked masked!", iter, mode, names[clearSlot])
			}
			probes := []struct {
				label     string
				places    []RequestPlace
				wantMatch bool
			}{
				{"mask_slot_changed", buildPlaces(false, maskSlot, liveMaskedVal), hasActualReqMask},
				{"clear_slot_changed", buildPlaces(false, clearSlot, liveForeignVal), false},
				{"exact_same", buildPlaces(false, -1, ""), true},
			}
			for _, pr := range probes {
				gotIdx := simulateIndexMatches(rpm, pr.places)
				gotFull := fullMatches(rpm, pr.places)
				if gotIdx != gotFull || gotIdx != pr.wantMatch {
					t.Fatalf("iter %d mode %d NAMED %s: index=%v full=%v want=%v (meta=%v places=%+v)",
						iter, mode, pr.label, gotIdx, gotFull, pr.wantMatch, meta, pr.places)
				}
			}
		}

		if allowPos {
			checkedPositional++
			if hasActualReqMask && !rpm.IsPlaceMasked(fmt.Sprintf("bind.%d", maskSlot), recVals[maskSlot]) {
				t.Fatalf("iter %d mode %d: AllowsPerPlaceIndexing=true but positional IsPlaceMasked(bind.%d, %q)=false!",
					iter, mode, maskSlot, recVals[maskSlot])
			}
			probes := []struct {
				label     string
				places    []RequestPlace
				wantMatch bool
			}{
				{"mask_slot_changed", buildPlaces(true, maskSlot, liveMaskedVal), hasActualReqMask},
				{"clear_slot_changed", buildPlaces(true, clearSlot, liveForeignVal), false},
				{"exact_same", buildPlaces(true, -1, ""), true},
			}
			for _, pr := range probes {
				gotIdx := simulateIndexMatches(rpm, pr.places)
				gotFull := fullMatches(rpm, pr.places)
				if gotIdx != gotFull || gotIdx != pr.wantMatch {
					t.Fatalf("iter %d mode %d POSITIONAL %s: index=%v full=%v want=%v (meta=%v places=%+v)",
						iter, mode, pr.label, gotIdx, gotFull, pr.wantMatch, meta, pr.places)
				}
			}
		}
	}
	if checkedNamed < 500 || checkedPositional < 400 {
		t.Fatalf("insufficient coverage: checkedNamed=%d checkedPositional=%d", checkedNamed, checkedPositional)
	}
}

// TestRequestPlaceMatcher_ProtocolPrefixedResponseKey_AllKinds verifies that
// across every protocol kind, a masked request JSON body containing a
// "response" or "resp" object (recorded as "<kind>.response.email" or
// "<kind>.resp.email" without keployPIINoise) is NEVER declared answer-only:
// positional indexing stays off, IsPlaceMasked and EvalPlace treat the place
// as masked (serving changed live values for the same customer), and clear
// sibling customer IDs stay strictly enforced.
func TestRequestPlaceMatcher_ProtocolPrefixedResponseKey_AllKinds(t *testing.T) {
	const (
		recCust     = "cust-1001"
		foreignCust = "cust-9999"
		fakeEmail   = "zqxkw@example.invalid"
		liveEmail   = "alice@corp.org"
	)
	recBody := fmt.Sprintf(`{"customer":"%s","response":{"email":"%s"}}`, recCust, fakeEmail)
	liveOwnBody := fmt.Sprintf(`{"customer":"%s","response":{"email":"%s"}}`, recCust, liveEmail)
	liveForeignBody := fmt.Sprintf(`{"customer":"%s","response":{"email":"%s"}}`, foreignCust, liveEmail)

	rows := []struct {
		name   string
		kind   models.Kind
		prefix string
	}{
		{"HTTP2", models.HTTP2, "http2"},
		{"gRPC", models.GRPC_EXPORT, "grpc"},
		{"Redis", models.Kind("Redis"), "redis"},
		{"Kafka", models.Kind("Kafka"), "kafka"},
		{"MongoDB", models.Mongo, "mongo"},
		{"MySQL", models.MySQL, "mysql"},
		{"PostgreSQL", models.PostgresV2, "postgres"},
		{"PostgreSQLv3", models.PostgresV2, "postgresv3"},
		{"Pulsar", models.Kind("Pulsar"), "pulsar"},
		{"SQS", models.Kind("SQS"), "sqs"},
		{"Generic", models.GENERIC, "generic"},
		{"Memcached", models.Kind("Memcached"), "memcached"},
		{"Couchbase", models.Kind("Couchbase"), "couchbase"},
		{"Aerospike", models.Kind("Aerospike"), "aerospike"},
		{"ZooKeeper_zk", models.Kind("ZooKeeper"), "zk"},
		{"ZooKeeper_full", models.Kind("ZooKeeper"), "zookeeper"},
	}

	for _, row := range rows {
		for _, subKey := range []string{"response", "resp"} {
			subName := row.name + "_" + subKey
			t.Run(subName, func(t *testing.T) {
				bodyRec := strings.Replace(recBody, `"response":`, `"`+subKey+`":`, 1)
				bodyOwn := strings.Replace(liveOwnBody, `"response":`, `"`+subKey+`":`, 1)
				bodyForeign := strings.Replace(liveForeignBody, `"response":`, `"`+subKey+`":`, 1)

				m := &models.Mock{
					Kind: row.kind,
					Name: "rec-" + subName,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							PIIMetadataKey:       "v1:legacy",
							PIIFieldsMetadataKey: "email: " + row.prefix + "." + subKey + ".email",
						},
						GenericRequests: []models.Payload{{
							Message: []models.OutputBinary{{Type: "text", Data: bodyRec}},
						}},
					},
				}
				rpm := NewRequestPlaceMatcher(m)
				if rpm.AllowsPerPlaceIndexing() {
					t.Fatalf("%s: positional AllowsPerPlaceIndexing() must be false for %s.%s.email", subName, row.prefix, subKey)
				}
				placePath := subKey + ".email"
				if !rpm.IsPlaceMasked(placePath, fakeEmail) {
					t.Fatalf("%s: IsPlaceMasked(%q) must be true", subName, placePath)
				}
				if ev := rpm.EvalPlace(placePath, fakeEmail, liveEmail); ev.Verdict != PlaceMasked {
					t.Fatalf("%s: EvalPlace(%q) got %+v, want PlaceMasked", subName, placePath, ev)
				}
				sumOwn := rpm.ComparePlaces([]RequestPlace{{
					Path:       "body",
					Recorded:   bodyRec,
					Live:       bodyOwn,
					ExpandJSON: true,
				}})
				if sumOwn.HasClearMismatch || !sumOwn.HasClearDecision || sumOwn.MaskedCount == 0 {
					t.Fatalf("%s: own call with changed %s.email must match, got %+v", subName, subKey, sumOwn)
				}
				sumForeign := rpm.ComparePlaces([]RequestPlace{{
					Path:       "body",
					Recorded:   bodyRec,
					Live:       bodyForeign,
					ExpandJSON: true,
				}})
				if !sumForeign.HasClearMismatch || sumForeign.HasClearDecision {
					t.Fatalf("%s: foreign customer must mismatch, got %+v", subName, sumForeign)
				}
			})
		}
	}
}

// TestRequestPlaceMatcher_ProtocolPrefixedUncomparedHeader_NotAnswerOnly
// verifies that protocol-prefixed "<kind>.request.header.<hdr>" labels (which
// non-HTTP/1 recorders emit for request JSON bodies containing a "request"
// object) are NEVER treated as uncompared HTTP/1 headers: positional indexing
// stays false, the detector/legacy safety net stays enabled, and changed live
// values evaluate to PlaceMasked, while unprefixed HTTP/1
// "request.header.authorization" still qualifies as an uncompared header.
func TestRequestPlaceMatcher_ProtocolPrefixedUncomparedHeader_NotAnswerOnly(t *testing.T) {
	prevDet := registeredDetector.Load()
	RegisterMaskedValueDetector(func(_ *models.Mock, _, recVal, _ string) (string, bool) {
		if strings.Contains(recVal, "@example.invalid") {
			return "email", true
		}
		return "", false
	})
	defer func() {
		if prevDet == nil {
			RegisterMaskedValueDetector(nil)
		} else {
			RegisterMaskedValueDetector(*prevDet)
		}
	}()

	const (
		fakeEmail = "fake-hdr@example.invalid"
		liveEmail = "real@acme.com"
	)

	for _, tc := range []struct {
		name   string
		kind   models.Kind
		fields string
		path   string
	}{
		{"redis_request_header_authorization", models.Kind("Redis"), "email: redis.request.header.authorization", "request.header.authorization"},
		{"http2_request_header_authorization", models.HTTP2, "email: http2.request.header.authorization", "request.header.authorization"},
		{"kafka_request_header_user_agent", models.Kind("Kafka"), "email: kafka.request.header.user-agent", "request.header.user-agent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &models.Mock{
				Kind: tc.kind,
				Name: "rec-" + tc.name,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:legacy",
						PIIFieldsMetadataKey: tc.fields,
					},
				},
			}
			rpm := NewRequestPlaceMatcher(m)
			if rpm.AllowsPerPlaceIndexing() {
				t.Fatalf("%s: positional AllowsPerPlaceIndexing() must be false", tc.name)
			}
			if ev := rpm.EvalPlace(tc.path, fakeEmail, liveEmail); ev.Verdict != PlaceMasked {
				t.Fatalf("%s: EvalPlace(%q) got %+v, want PlaceMasked", tc.name, tc.path, ev)
			}
			// Positional fallback detector must remain active (not disabled as answer-only).
			if evPos := rpm.EvalPlace("arg.1", fakeEmail, liveEmail); evPos.Verdict != PlaceMasked {
				t.Fatalf("%s: positional EvalPlace(arg.1) got %+v, want PlaceMasked via detector", tc.name, evPos)
			}
		})
	}

	// Positive control: unprefixed HTTP/1.1 "request.header.authorization" with
	// Kind==models.HTTP stays an uncompared header (body fields remain strict clear).
	t.Run("http1_unprefixed_request_header_authorization", func(t *testing.T) {
		m := mkPlaceTestMock("http1-hdr-auth", map[string]string{
			PIIMetadataKey:       "v1:legacy",
			PIIFieldsMetadataKey: "email: request.header.authorization",
		}, nil, nil, "cust-1001", "alice@acme.com")
		m.Kind = models.HTTP
		rpm := NewRequestPlaceMatcher(m)
		if !rpm.AllowsPerPlaceIndexing() {
			t.Fatalf("unprefixed HTTP/1.1 request.header.authorization should allow per-place indexing")
		}
		if ev := rpm.EvalPlace("email", "alice@acme.com", "bob@acme.com"); ev.Verdict != PlaceDifferent {
			t.Fatalf("clear body email must stay PlaceDifferent, got %+v", ev)
		}
	})
}

// TestRequestPlaceMatcher_KindPrefixSideMatrix exhaustively verifies the matrix
// kind x {bare, own_prefix, foreign_prefix} x {request_body, answer, header}:
// ONLY recordings whose Kind is explicitly models.HTTP ("Http") with a bare
// unprefixed "response.*" or "request.header.<uncompared>" label qualify for
// the answer-only / uncompared-header shortcut. Every other kind (including
// empty/missing kind "") and every prefixed label stays request-side.
func TestRequestPlaceMatcher_KindPrefixSideMatrix(t *testing.T) {
	prevDet := registeredDetector.Load()
	RegisterMaskedValueDetector(func(_ *models.Mock, _, recVal, _ string) (string, bool) {
		if strings.Contains(recVal, "@example.invalid") {
			return "email", true
		}
		return "", false
	})
	defer func() {
		if prevDet == nil {
			RegisterMaskedValueDetector(nil)
		} else {
			RegisterMaskedValueDetector(*prevDet)
		}
	}()

	const (
		recCust     = "cust-1001"
		foreignCust = "cust-9999"
		fakeEmail   = "fake-mx@example.invalid"
		liveEmail   = "real-mx@corp.org"
	)

	type kindRow struct {
		name       string
		kind       models.Kind
		ownPrefix  string
		foreignPfx string
		isHTTP1    bool
	}
	kinds := []kindRow{
		{"HTTP1", models.HTTP, "http", "redis", true},
		{"EmptyKind", "", "generic", "http2", false},
		{"HTTP2", models.HTTP2, "http2", "redis", false},
		{"gRPC", models.GRPC_EXPORT, "grpc", "http2", false},
		{"MySQL", models.MySQL, "mysql", "http2", false},
		{"MongoDB", models.Mongo, "mongo", "redis", false},
		{"PostgreSQL", models.PostgresV2, "postgresv3", "http2", false},
		{"Redis", models.Kind("Redis"), "redis", "http2", false},
		{"Kafka", models.Kind("Kafka"), "kafka", "redis", false},
		{"Generic", models.GENERIC, "generic", "http2", false},
	}

	prefixModes := []string{"bare", "own_prefix", "foreign_prefix"}
	sideModes := []string{"request_body", "answer", "header"}

	for _, kr := range kinds {
		for _, pMode := range prefixModes {
			for _, sMode := range sideModes {
				sub := kr.name + "/" + pMode + "/" + sMode
				t.Run(sub, func(t *testing.T) {
					var pfx string
					switch pMode {
					case "own_prefix":
						pfx = kr.ownPrefix + "."
					case "foreign_prefix":
						pfx = kr.foreignPfx + "."
					}

					var fieldSpec string
					switch sMode {
					case "request_body", "answer":
						fieldSpec = "email: " + pfx + "response.email"
					case "header":
						fieldSpec = "email: " + pfx + "request.header.authorization"
					}

					m := &models.Mock{
						Kind: kr.kind,
						Name: "mx-" + sub,
						Spec: models.MockSpec{
							Metadata: map[string]string{
								PIIMetadataKey:       "v1:legacy",
								PIIFieldsMetadataKey: fieldSpec,
							},
						},
					}
					rpm := NewRequestPlaceMatcher(m)

					// Shortcut fires ONLY when Kind==models.HTTP AND label is bare (unprefixed).
					wantShortcut := kr.isHTTP1 && pMode == "bare"

					if rpm.AllowsPerPlaceIndexing() != wantShortcut {
						t.Fatalf("%s (%q): AllowsPerPlaceIndexing()=%v, want %v", sub, fieldSpec, rpm.AllowsPerPlaceIndexing(), wantShortcut)
					}

					switch sMode {
					case "request_body":
						// Request body {"customer":..., "response":{"email":...}}:
						// on non-shortcut kinds/prefixes it MUST evaluate as masked (served for own, refused for foreign).
						if !wantShortcut {
							recBody := fmt.Sprintf(`{"customer":"%s","response":{"email":"%s"}}`, recCust, fakeEmail)
							ownBody := fmt.Sprintf(`{"customer":"%s","response":{"email":"%s"}}`, recCust, liveEmail)
							forBody := fmt.Sprintf(`{"customer":"%s","response":{"email":"%s"}}`, foreignCust, liveEmail)
							sumOwn := rpm.ComparePlaces([]RequestPlace{{Path: "body", Recorded: recBody, Live: ownBody, ExpandJSON: true}})
							if sumOwn.HasClearMismatch || !sumOwn.HasClearDecision || sumOwn.MaskedCount == 0 {
								t.Fatalf("%s: own request_body must match via masked response.email, got %+v", sub, sumOwn)
							}
							sumFor := rpm.ComparePlaces([]RequestPlace{{Path: "body", Recorded: recBody, Live: forBody, ExpandJSON: true}})
							if !sumFor.HasClearMismatch || sumFor.HasClearDecision {
								t.Fatalf("%s: foreign request_body must mismatch, got %+v", sub, sumFor)
							}
						}
					case "answer":
						if wantShortcut {
							// HTTP/1.1 bare response.email: clear request email stays strict PlaceDifferent.
							if ev := rpm.EvalPlace("email", "alice@acme.com", "bob@acme.com"); ev.Verdict != PlaceDifferent {
								t.Fatalf("%s: HTTP/1.1 answer-only must keep clear request email PlaceDifferent, got %+v", sub, ev)
							}
						} else {
							// Non-HTTP/1.1 or prefixed: stays request-side (PlaceMasked).
							if ev := rpm.EvalPlace("response.email", fakeEmail, liveEmail); ev.Verdict != PlaceMasked {
								t.Fatalf("%s: non-shortcut response.email must return PlaceMasked, got %+v", sub, ev)
							}
						}
					case "header":
						if wantShortcut {
							// HTTP/1.1 bare request.header.authorization: body email stays strict PlaceDifferent.
							if ev := rpm.EvalPlace("email", "alice@acme.com", "bob@acme.com"); ev.Verdict != PlaceDifferent {
								t.Fatalf("%s: HTTP/1.1 uncompared header must keep clear body email PlaceDifferent, got %+v", sub, ev)
							}
						} else {
							// Non-HTTP/1.1 or prefixed: header path stays request-side AND positional detector stays active.
							if ev := rpm.EvalPlace("request.header.authorization", fakeEmail, liveEmail); ev.Verdict != PlaceMasked {
								t.Fatalf("%s: non-shortcut header path must return PlaceMasked, got %+v", sub, ev)
							}
							if evPos := rpm.EvalPlace("arg.1", fakeEmail, liveEmail); evPos.Verdict != PlaceMasked {
								t.Fatalf("%s: positional detector must stay active, got %+v", sub, evPos)
							}
						}
					}
				})
			}
		}
	}
}
